package access

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"wayveil/linux/internal/profile"
)

func accessTestToken(size int) string {
	return base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{17}, size))
}

func accessTestFailure(t *testing.T, err error, code string) {
	t.Helper()
	var failure Failure
	if !errors.As(err, &failure) || failure.Code != code {
		t.Fatalf("error = %v, want %s", err, code)
	}
}

func accessTestProfile() *profile.Profile {
	return &profile.Profile{Name: "Ready", Server: "vpn.example.com", Port: 443,
		Password: "ticket", ObfsPassword: "mask", ServerName: "tls.example.com"}
}

func accessTestNode(id string, ready bool, expiry int64) map[string]any {
	if !ready {
		return map[string]any{"id": id, "name": "Pending", "ready": false,
			"endpoints": "ignored", "ticket": 17, "server_port": "ignored"}
	}
	claims := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"exp":%d}`, expiry)))
	return map[string]any{"id": id, "name": "Ready", "ready": true,
		"server": "vpn.example.com", "server_port": 443, "server_name": "tls.example.com",
		"ticket": "header." + claims + ".signature", "obfs_password": "mask", "certificate": "",
		"location": "Amsterdam", "port_mbps": 10000,
		"endpoints": []json.RawMessage{
			json.RawMessage(`{"id":"hy2","extra":{"enabled":true,"integer":9007199254740993,"fraction":1.234567890123456789}}`),
			json.RawMessage(`null`), json.RawMessage(`9007199254740993`),
		}}
}

func accessTestCatalogJSON(t *testing.T, nodes ...map[string]any) []byte {
	t.Helper()
	data, err := json.Marshal(map[string]any{"grant": map[string]any{"label": "Access", "expires_at": 0},
		"device_id": "device-one", "nodes": nodes})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestInvitationAndFailures(t *testing.T) {
	token := accessTestToken(32)
	for _, prefix := range []string{"https://link.chromvoid.com/#", "https://link.chromvoid.com#", "wayveil://invite#"} {
		got, err := ParseInvitation(" \n" + prefix + token + "\n ")
		if err != nil || got != token {
			t.Fatalf("invitation prefix %s: %v", prefix, err)
		}
	}
	invalid := []string{
		"http://link.chromvoid.com/#" + token,
		"HTTPS://link.chromvoid.com/#" + token,
		"Wayveil://invite#" + token,
		"https://other.example/#" + token,
		"https://link.chromvoid.com.evil.test/#" + token,
		"https://link.chromvoid.com@evil.test/#" + token,
		"https://user@link.chromvoid.com/#" + token,
		"https://link.chromvoid.com:443/#" + token,
		"https://link.chromvoid.com/admin#" + token,
		"https://link.chromvoid.com/?query#" + token,
		"https://link.chromvoid.com/?#" + token,
		"wayveil://invite/#" + token,
		"wayveil://invite?query#" + token,
		"https://link.chromvoid.com/#short",
		"https://link.chromvoid.com/#" + token + "A",
		"https://link.chromvoid.com/#" + accessTestToken(31),
		"https://link.chromvoid.com/#" + accessTestToken(33),
		"https://link.chromvoid.com/#" + strings.Repeat("!", 43),
		"https://link.chromvoid.com/#%45" + token[1:],
		strings.Repeat(" ", 2049) + "https://link.chromvoid.com/#" + token,
	}
	for i, text := range invalid {
		_, err := ParseInvitation(text)
		var failure Failure
		if !errors.As(err, &failure) || failure.Code != "invalid_invitation" {
			t.Fatalf("invalid invitation %d: error = %v", i, err)
		}
		if strings.Contains(err.Error(), token) {
			t.Fatalf("invalid invitation %d leaked its token", i)
		}
	}
	if !IsInvitationLink(" https://other.example/ ") || !IsInvitationLink(" wayveil://invite#invalid ") ||
		IsInvitationLink("wayveil://profile?data=value") {
		t.Fatal("invitation link detection differs from the import dispatcher")
	}
	for _, code := range []string{"unauthorized", "access_expired", "access_revoked", "access_inactive"} {
		if !(Failure{Code: code}).Terminal() {
			t.Fatalf("%s should be terminal", code)
		}
	}
	for _, code := range []string{"network_error", "try_again_later", "activating", "invalid_invitation"} {
		if (Failure{Code: code}).Terminal() {
			t.Fatalf("%s should be transient", code)
		}
	}
}

func TestDeviceAccessIdentityAndJSON(t *testing.T) {
	pending, err := Pending(accessTestToken(32))
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(pending)
	if err != nil {
		t.Fatal(err)
	}
	var restored DeviceAccess
	if err := json.Unmarshal(data, &restored); err != nil || restored != pending {
		t.Fatalf("pending round trip: %v", err)
	}
	for _, secret := range []string{restored.Installation, restored.Token} {
		decoded, err := base64.RawURLEncoding.DecodeString(secret)
		if len(secret) != 43 || strings.ContainsAny(secret, "+/=") || err != nil || len(decoded) != 32 {
			t.Fatal("the generated credential is not 32 raw base64url bytes")
		}
	}
	if restored.Installation == restored.Token || restored.Device != "" || restored.Node != "" || restored.Invitation != accessTestToken(32) {
		t.Fatal("unexpected pending identity")
	}
	enrolled := restored.Select("before-enrollment").Enrolled("device-one").Select("node-one")
	data, err = json.Marshal(enrolled)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &restored); err != nil || restored != enrolled {
		t.Fatalf("enrolled round trip: %v", err)
	}
	if restored.Invitation != "" || restored.Device != "device-one" || restored.Node != "node-one" ||
		restored.Installation != pending.Installation || restored.Token != pending.Token || pending.Invitation == "" {
		t.Fatal("enrollment changed identity or retained the invitation")
	}
}

func TestCatalogReadyPendingAndRawEndpoints(t *testing.T) {
	ready := accessTestNode("ready", true, 2_000_000_600)
	ready["online"], ready["online_devices"] = false, 7
	pendingFields := accessTestNode("pending", false, 0)
	pendingFields["online"], pendingFields["online_devices"] = true, nil
	catalog, err := ParseCatalog(accessTestCatalogJSON(t, pendingFields, ready))
	if err != nil {
		t.Fatal(err)
	}
	if catalog.Label != "Access" || catalog.ExpiresAt != 0 || catalog.Device != "device-one" {
		t.Fatalf("catalog metadata = %+v", catalog)
	}
	for _, id := range []string{"", "removed", "ready"} {
		if selected := catalog.Selected(id); selected == nil || selected.ID != "ready" {
			t.Fatalf("selected %q = %+v", id, selected)
		}
	}
	node := catalog.Selected("ready")
	if !node.Ready() || node.ExpiresAt != 2_000_000_600 || node.Location != "Amsterdam" || node.PortMbps != 10000 ||
		node.Profile.Server != "vpn.example.com" || node.Profile.Password != ready["ticket"] ||
		node.Online == nil || *node.Online || node.OnlineDevices == nil || *node.OnlineDevices != 7 {
		t.Fatalf("ready node metadata = %+v", node)
	}
	if !reflect.DeepEqual(node.Endpoints, ready["endpoints"]) {
		t.Fatalf("endpoint JSON was changed: %s", node.Endpoints)
	}
	pending := catalog.Selected("pending")
	if pending == nil || pending.Ready() || pending.Profile != nil || pending.ExpiresAt != 0 || len(pending.Endpoints) != 0 ||
		pending.Online == nil || !*pending.Online || pending.OnlineDevices != nil {
		t.Fatalf("pending node = %+v", pending)
	}
	catalog, err = ParseCatalog(accessTestCatalogJSON(t, accessTestNode("pending", false, 0)))
	if err != nil || catalog.Selected("") != nil {
		t.Fatalf("pending-only catalog = %+v, %v", catalog, err)
	}
	for _, key := range []string{"location", "port_mbps", "endpoints", "online", "online_devices"} {
		delete(ready, key)
	}
	catalog, err = ParseCatalog(accessTestCatalogJSON(t, ready))
	if err != nil {
		t.Fatal(err)
	}
	node = catalog.Selected("ready")
	if node.Location != "" || node.PortMbps != 0 || len(node.Endpoints) != 0 || node.Online != nil || node.OnlineDevices != nil {
		t.Fatalf("optional defaults = %+v", node)
	}
}

func TestCatalogRejectsMalformedDocumentsAndDuplicateNodes(t *testing.T) {
	ready := accessTestNode("ready", true, 2_000_000_600)
	_, err := ParseCatalog(accessTestCatalogJSON(t, ready, ready))
	accessTestFailure(t, err, "network_error")
	for _, malformed := range []string{`{}`, `{"device_id":"device","grant":{"label":"Access","expires_at":0}}`,
		`{"device_id":"device","grant":{"label":"Access","expires_at":0},"nodes":null}`,
		`{"device_id":"device","grant":{"label":"Access"},"nodes":[]}`} {
		_, err := ParseCatalog([]byte(malformed))
		accessTestFailure(t, err, "network_error")
	}
	for _, mutation := range []func(map[string]any){
		func(node map[string]any) { delete(node, "ready") },
		func(node map[string]any) { delete(node, "server_port") },
		func(node map[string]any) { node["server_port"] = 0 },
		func(node map[string]any) { node["ticket"] = "malformed" },
		func(node map[string]any) { node["ticket"] = "header.!.signature" },
		func(node map[string]any) {
			node["ticket"] = "header." + base64.RawURLEncoding.EncodeToString([]byte(`{"exp":"late"}`)) + ".signature"
		},
		func(node map[string]any) { node["endpoints"] = "not-an-array" },
	} {
		node := accessTestNode("ready", true, 2_000_000_600)
		mutation(node)
		_, err := ParseCatalog(accessTestCatalogJSON(t, node))
		accessTestFailure(t, err, "network_error")
	}
}

func TestCachedConnectionIdentityFailuresAndExpiry(t *testing.T) {
	const now int64 = 2_000_000_000
	// On these caches CachedCandidates agrees with CachedConnection: it accepts the same ones and lists that node first.
	cached := func(access *DeviceAccess, catalog *Catalog, failure Failure, now int64) *CatalogNode {
		t.Helper()
		node := CachedConnection(access, catalog, failure, now)
		found := CachedCandidates(access, catalog, failure, now)
		if (node == nil) != (len(found.Nodes) == 0) || (node != nil && (found.Nodes[0].ID != node.ID || !found.Cached)) {
			t.Fatalf("cached candidates %+v differ from cached connection %+v", found, node)
		}
		return node
	}
	access := DeviceAccess{Installation: "installation", Token: "token", Device: "device-one", Node: "ready"}
	node := CatalogNode{ID: "ready", Profile: accessTestProfile(), ExpiresAt: now + 61}
	catalog := Catalog{Device: "device-one", Nodes: []CatalogNode{node}}
	for _, code := range []string{"network_error", "try_again_later"} {
		if got := cached(&access, &catalog, Failure{Code: code}, now); got == nil || got.ID != "ready" {
			t.Fatalf("transient error %s did not use the cache", code)
		}
	}
	for _, code := range []string{"unauthorized", "access_expired", "access_revoked", "access_inactive", "activating", "invalid_invitation"} {
		if cached(&access, &catalog, Failure{Code: code}, now) != nil {
			t.Fatalf("%s used the cache", code)
		}
	}
	failure := Failure{Code: "network_error"}
	foreign := catalog
	foreign.Device = "other-device"
	pending := DeviceAccess{Installation: "pending", Token: "token"}
	if cached(&access, &foreign, failure, now) != nil || cached(nil, &catalog, failure, now) != nil ||
		cached(&access, nil, failure, now) != nil || cached(&pending, &catalog, failure, now) != nil {
		t.Fatal("cache accepted missing or mismatched access")
	}
	for _, test := range []struct {
		ticket, grant int64
		valid         bool
	}{
		{now - 1, 0, false}, {now, 0, false}, {now + 59, 0, false}, {now + 60, 0, false},
		{now + 61, 0, true}, {now + 61, now + 1, true}, {now + 61, now - 1, false}, {now + 61, now, false},
	} {
		catalog.Nodes[0].ExpiresAt, catalog.ExpiresAt = test.ticket, test.grant
		if got := cached(&access, &catalog, failure, now) != nil; got != test.valid {
			t.Fatalf("cache ticket=%d grant=%d: valid=%v", test.ticket, test.grant, got)
		}
	}
	catalog.ExpiresAt = 0
	catalog.Nodes = []CatalogNode{{ID: "pending"}, {ID: "first", Profile: accessTestProfile(), ExpiresAt: now + 600},
		{ID: "second", Profile: accessTestProfile(), ExpiresAt: now + 600}}
	for id, want := range map[string]string{"pending": "first", "removed": "first", "second": "second"} {
		selected := access.Select(id)
		if got := cached(&selected, &catalog, failure, now); got == nil || got.ID != want {
			t.Fatalf("cache selection %s = %+v, want %s", id, got, want)
		}
	}
	catalog.Nodes = catalog.Nodes[:1]
	if cached(&access, &catalog, failure, now) != nil {
		t.Fatal("cache accepted a pending-only catalog")
	}
}

func TestShouldRenewTicket(t *testing.T) {
	const now int64 = 2_000_000_000
	for _, test := range []struct {
		ticket, grant int64
		want          bool
	}{
		{now + 300, now + 300, false}, {now + 300, now + 299, false}, {now + 300, now + 301, true},
		{now - 1, now + 600, true}, {now + 301, now + 600, false},
	} {
		if got := ShouldRenewTicket(test.ticket, test.grant, now); got != test.want {
			t.Fatalf("renew ticket=%d grant=%d: %v", test.ticket, test.grant, got)
		}
	}
}

func TestManagedConnectionRetryAndDeadline(t *testing.T) {
	for _, code := range []string{"activating", "network_error"} {
		t.Run(code, func(t *testing.T) {
			for _, succeeds := range []bool{true, false} {
				attempts := 0
				elapsed := time.Duration(0)
				waits := []time.Duration{}
				result, err := AwaitManagedConnection(context.Background(), func(context.Context) (CatalogNode, error) {
					attempts++
					if succeeds && attempts == 2 {
						return CatalogNode{ID: "ready"}, nil
					}
					return CatalogNode{}, Failure{Code: code}
				}, func() time.Time { return time.Unix(0, 0).Add(elapsed) }, func(_ context.Context, duration time.Duration) error {
					if duration <= 0 || duration > 3*time.Second {
						t.Fatalf("retry duration = %s", duration)
					}
					waits = append(waits, duration)
					elapsed += duration
					return nil
				})
				if succeeds {
					if err != nil || result.ID != "ready" || attempts != 2 || !reflect.DeepEqual(waits, []time.Duration{3 * time.Second}) {
						t.Fatalf("retry success: node=%s attempts=%d waits=%v error=%v", result.ID, attempts, waits, err)
					}
				} else {
					want := code
					if code == "activating" {
						want = "server_not_ready"
					}
					accessTestFailure(t, err, want)
					if attempts != 30 || elapsed != 90*time.Second || len(waits) != 30 {
						t.Fatalf("deadline: attempts=%d elapsed=%s waits=%d", attempts, elapsed, len(waits))
					}
				}
			}
		})
	}
	for _, code := range []string{"access_revoked", "node_unavailable", "try_again_later"} {
		attempts := 0
		_, err := AwaitManagedConnection(context.Background(), func(context.Context) (CatalogNode, error) {
			attempts++
			return CatalogNode{}, Failure{Code: code}
		}, func() time.Time { return time.Unix(0, 0) }, func(context.Context, time.Duration) error {
			t.Fatal("an immediate failure must not be retried")
			return nil
		})
		accessTestFailure(t, err, code)
		if attempts != 1 {
			t.Fatalf("immediate failure attempts = %d", attempts)
		}
	}
}

func TestManagedConnectionRejectsLateSuccessAndCancelsInFlight(t *testing.T) {
	elapsed := time.Duration(0)
	_, err := AwaitManagedConnection(context.Background(), func(context.Context) (CatalogNode, error) {
		elapsed = 90 * time.Second
		return CatalogNode{ID: "late"}, nil
	}, func() time.Time { return time.Unix(0, 0).Add(elapsed) }, func(context.Context, time.Duration) error {
		t.Fatal("a late result must not schedule another attempt")
		return nil
	})
	accessTestFailure(t, err, "server_not_ready")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entered, finished := make(chan struct{}), make(chan error, 1)
	go func() {
		_, err := AwaitManagedConnection(ctx, func(ctx context.Context) (CatalogNode, error) {
			close(entered)
			<-ctx.Done()
			return CatalogNode{}, ctx.Err()
		}, nil, nil)
		finished <- err
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("connection did not start")
	}
	cancel()
	select {
	case err := <-finished:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("in-flight cancellation = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancellation did not interrupt the connection")
	}
}
