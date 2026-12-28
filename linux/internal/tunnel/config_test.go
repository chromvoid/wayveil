package tunnel

import (
	"encoding/json"
	"reflect"
	"testing"

	"wayveil/linux/internal/profile"
)

func TestCoreConfigurationMatchesAndroid(t *testing.T) {
	p := profile.Profile{Name: "Personal server", Server: "vpn.example.com", Port: 46219, Password: "secret@+:/", ObfsPassword: "obfs-secret", ServerName: "vpn.example.com"}
	rules := json.RawMessage(`{"direct_suffix":["ru","bank.example"],"direct_domain":[],"proxy_suffix":["news.example.ru"],"proxy_domain":[]}`)
	plain, err := Create(p, rules, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	profileJSON, _ := p.ToJSON()
	var got map[string]json.RawMessage
	if json.Unmarshal(plain, &got) != nil || len(got) != 3 || string(got["routing"]) != `"RUSSIAN_DIRECT"` {
		t.Fatal("incorrect core configuration fields")
	}
	if !equalJSON(got["profile"], profileJSON) || !equalJSON(got["rules"], rules) {
		t.Fatal("configuration changed profile or rules")
	}
	preferred := "tcp"
	empty, err := Create(p, rules, []json.RawMessage{}, &preferred)
	if err != nil || string(empty) != string(plain) {
		t.Fatal("empty endpoints must omit endpoints and preference")
	}
	withEndpoints, err := Create(p, rules, testEndpoints, &preferred)
	if err != nil {
		t.Fatal(err)
	}
	// Endpoints turn on the core's adaptive order, which Android does not use yet.
	if json.Unmarshal(withEndpoints, &got) != nil || len(got) != 6 || string(got["adaptive_endpoints"]) != "true" {
		t.Fatal("missing endpoint configuration")
	}
	endpointsJSON, _ := json.Marshal(testEndpoints)
	if !equalJSON(got["endpoints"], endpointsJSON) || string(got["preferred_endpoint"]) != `"tcp"` {
		t.Fatal("configuration changed endpoints or preference")
	}
	withoutPreference, err := Create(p, rules, testEndpoints, nil)
	if err != nil {
		t.Fatal(err)
	}
	got = nil
	if json.Unmarshal(withoutPreference, &got) != nil || len(got) != 5 {
		t.Fatal("nil preference must be omitted")
	}
}

func TestEndpointChangesIgnoreOnlyTicketsAndPreserveOrder(t *testing.T) {
	renewed := replaceEndpoint(t, testEndpoints, 0, "password", json.RawMessage(`"new-ticket"`))
	assertChange(t, testEndpoints, renewed, false)
	for index, raw := range testEndpoints {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		for key := range fields {
			if key != "password" {
				assertChange(t, testEndpoints, replaceEndpoint(t, testEndpoints, index, key, json.RawMessage(`"changed"`)), true)
			}
		}
	}
	assertChange(t, testEndpoints, testEndpoints[:1], true)
	assertChange(t, testEndpoints, append(append([]json.RawMessage{}, testEndpoints...), testEndpoints[0]), true)
	assertChange(t, testEndpoints, []json.RawMessage{testEndpoints[1], testEndpoints[0]}, true)
	assertChange(t, testEndpoints, replaceEndpoint(t, testEndpoints, 0, "extra", json.RawMessage(`true`)), true)
	assertChange(t, nil, []json.RawMessage{}, false)
}

func TestEndpointPreferencesUseCapturedNetworkAndOnlyWriteChanges(t *testing.T) {
	network := "wifi"
	saved := map[string]string{"node/wifi": "hysteria"}
	writes := 0
	p := NewEndpointPreferences(func() string { return network }, func(key string) (string, bool) { value, ok := saved[key]; return value, ok }, func(key, value string) error { saved[key] = value; writes++; return nil })
	captured := p.CaptureNetworkKey()
	network = "cellular:25001"
	if err := p.Remember("node", captured, "tcp", "vless_reality", 1000); err != nil {
		t.Fatal(err)
	}
	if err := p.Remember("node", captured, "tcp", "vless_reality", 2000); err != nil {
		t.Fatal(err)
	}
	if value, ok := p.Preferred("node", captured); !ok || value != "tcp" {
		t.Fatal("captured network preference missing")
	}
	if _, ok := p.Preferred("node", p.CaptureNetworkKey()); ok {
		t.Fatal("preference leaked into the new network")
	}
	if writes != 2 || !reflect.DeepEqual(saved, map[string]string{"node/wifi": "tcp", "node/wifi/udp_attempt": "1000"}) {
		t.Fatalf("unexpected preference writes: %d %#v", writes, saved)
	}
	if p.LastUDPAttempt("node-two", "wifi") != nil {
		t.Fatal("unexpected UDP attempt")
	}
	if err := p.Remember("node-two", "wifi", "hysteria", "hysteria2", 3000); err != nil {
		t.Fatal(err)
	}
	if p.LastUDPAttempt("node-two", "wifi") != nil {
		t.Fatal("Hysteria success should not record fallback attempt")
	}
	for _, entry := range []struct {
		node, network string
		now           int64
	}{{"node", "wifi", 1000}, {"node", "cellular:25001", 2000}, {"node-two", "wifi", 3000}} {
		if err := p.RecordUDPAttempt(entry.node, entry.network, entry.now); err != nil {
			t.Fatal(err)
		}
		if got := p.LastUDPAttempt(entry.node, entry.network); got == nil || *got != entry.now {
			t.Fatal("attempt not stored per node/network")
		}
	}
	if value, _ := p.Preferred("node", "wifi"); value != "tcp" {
		t.Fatal("attempt overwrote preferred endpoint")
	}
	saved["node/wifi/udp_attempt"] = "not-a-number"
	if p.LastUDPAttempt("node", "wifi") != nil {
		t.Fatal("invalid attempt time accepted")
	}
}

func TestUDPRetryRequiresFallbackHysteriaAndSixHours(t *testing.T) {
	if UDPRetryInterval != 6*60*60*1000 {
		t.Fatal("desktop UDP retry interval must remain six hours")
	}
	const now int64 = 50_000_000
	for _, test := range []struct {
		kind string
		has  bool
		last *int64
		want bool
	}{
		{"hysteria2", true, nil, false}, {"vless_reality", false, nil, false},
		{"vless_reality", true, int64Pointer(now - UDPRetryInterval + 1), false},
		{"vless_reality", true, int64Pointer(now - UDPRetryInterval - 1), true},
		{"vless_xhttp", true, nil, true}, {"vless_xhttp", true, int64Pointer(now - UDPRetryInterval), true},
	} {
		if got := ShouldRetryUDP(test.kind, test.has, test.last, now); got != test.want {
			t.Errorf("wrong UDP retry decision for %s", test.kind)
		}
	}
}

func TestGatewayConfigurationAndUDPRetryInterval(t *testing.T) {
	preferred := "tcp"
	config, err := CreateGateway(profile.Profile{Server: "vpn.example.com", Port: 443, Password: "ticket"}, testEndpoints, &preferred, "")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Routing   string            `json:"routing"`
		Rules     map[string]any    `json:"rules"`
		Endpoints []json.RawMessage `json:"endpoints"`
		Preferred string            `json:"preferred_endpoint"`
	}
	if err := json.Unmarshal(config, &got); err != nil || got.Routing != "ALL" || len(got.Rules) != 0 || len(got.Endpoints) != len(testEndpoints) || got.Preferred != preferred {
		t.Fatalf("gateway configuration = %s, error = %v", config, err)
	}
	const interval int64 = 30 * 60 * 1000
	last := int64(1000)
	if ShouldRetryUDPWithInterval("vless_reality", true, &last, last+interval-1, interval) || !ShouldRetryUDPWithInterval("vless_reality", true, &last, last+interval, interval) {
		t.Fatal("gateway retry did not use the configured interval")
	}
}

func equalJSON(a, b []byte) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}
func int64Pointer(value int64) *int64 { return &value }
func assertChange(t *testing.T, a, b []json.RawMessage, want bool) {
	t.Helper()
	got, err := EndpointsChanged(a, b)
	if err != nil || got != want {
		t.Fatalf("endpoint change: got %t want %t, error %v", got, want, err)
	}
}
func replaceEndpoint(t *testing.T, values []json.RawMessage, index int, key string, value json.RawMessage) []json.RawMessage {
	t.Helper()
	result := append([]json.RawMessage{}, values...)
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(result[index], &fields); err != nil {
		t.Fatal(err)
	}
	fields[key] = value
	raw, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	result[index] = raw
	return result
}

var testEndpoints = []json.RawMessage{
	json.RawMessage(`{"id":"hysteria2","kind":"hysteria2","server":"vpn.example.com","server_port":46219,"server_name":"vpn.example.com","password":"ticket","obfs_password":"obfs-secret","certificate":""}`),
	json.RawMessage(`{"id":"tcp","kind":"vless_xhttp","server":"vpn.example.com","server_port":443,"server_name":"vpn.example.com","public_key":"key","short_id":"01","fingerprint":"firefox","flow":"","mux":true,"uuid":"device-uuid","path":"/connect","mode":"auto"}`),
}
