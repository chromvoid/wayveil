package access

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"wayveil/linux/internal/routing"
)

const managerTestNow int64 = 2_000_000_000

func managerTestNode(id string, ready bool, expiry int64) map[string]any {
	if !ready {
		return map[string]any{"id": id, "name": "Pending", "ready": false}
	}
	ticket := "header." + base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil, `{"exp":%d}`, expiry)) + ".signature"
	return map[string]any{"id": id, "name": "Ready", "ready": true, "server": "vpn.example.com",
		"server_port": 443, "ticket": ticket, "obfs_password": "mask", "server_name": "tls.example.com",
		"certificate": "", "endpoints": []any{map[string]any{"id": "hy2", "password": "endpoint-secret"}}}
}

func managerTestCatalog(t *testing.T, device string, expiry int64) []byte {
	t.Helper()
	data, err := json.Marshal(map[string]any{"device_id": device, "grant": map[string]any{"label": "Access", "expires_at": 0},
		"nodes": []any{managerTestNode("pending", false, 0), managerTestNode("ready", true, expiry)}})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func managerTestSetup(t *testing.T, transport http.RoundTripper) (*Manager, *Store) {
	t.Helper()
	store := NewStore(filepath.Join(t.TempDir(), "state"))
	manager := NewManager(store, NewHTTPClient(transport))
	manager.now = func() time.Time { return time.Unix(managerTestNow, 0) }
	manager.productNamePath = filepath.Join(t.TempDir(), "missing-model")
	return manager, store
}

func managerTestSave(t *testing.T, store *Store, device string, expiry int64) {
	t.Helper()
	if err := store.SaveAccess(DeviceAccess{Installation: "installation", Token: "secret", Device: device, Node: "ready"}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveCatalog(managerTestCatalog(t, device, expiry)); err != nil {
		t.Fatal(err)
	}
}

func managerTestFailure(t *testing.T, err error, code string) {
	t.Helper()
	var failure Failure
	if !errors.As(err, &failure) || failure.Code != code {
		t.Fatalf("failure = %v, want %s", err, code)
	}
}

func managerTestResponse(data []byte) *http.Response {
	return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(data)))}
}

func TestManagerEnrollmentSelectionAndSnapshot(t *testing.T) {
	var paths []string
	var enrollment map[string]string
	ready := managerTestNode("ready", true, managerTestNow+600)
	ready["online"], ready["online_devices"] = false, 7
	ready["relays"] = json.RawMessage(`[{"id":"ru-01","server":"relay.example.com","server_port":24000}]`)
	pending := managerTestNode("pending", false, 0)
	pending["online"], pending["online_devices"] = true, nil
	data := accessTestCatalogJSON(t, pending, ready)
	transport := httpRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		paths = append(paths, request.Method+" "+request.URL.Path)
		if request.URL.Path == "/v1/devices/enroll" {
			if err := json.NewDecoder(request.Body).Decode(&enrollment); err != nil {
				t.Error(err)
			}
			return managerTestResponse([]byte(`{"device_id":"device-one"}`)), nil
		}
		return managerTestResponse(data), nil
	})
	m, store := managerTestSetup(t, transport)
	m.productNamePath = filepath.Join(t.TempDir(), "product_name")
	if err := os.WriteFile(m.productNamePath, []byte("  ThinkPad\x00\n"), 0600); err != nil {
		t.Fatal(err)
	}
	token := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	catalog, err := m.Activate(context.Background(), "wayveil://invite#"+token)
	if err != nil || catalog.Device != "device-one" {
		t.Fatalf("activate = %v, %v", catalog, err)
	}
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if want := []string{"POST /v1/devices/enroll", "GET /v1/catalog", "GET /v1/catalog"}; !reflect.DeepEqual(paths, want) {
		t.Fatalf("requests = %v", paths)
	}
	saved, err := store.ReadAccess()
	if err != nil || saved == nil || saved.Node != "ready" || saved.Invitation != "" {
		t.Fatalf("saved access = %v, %v", saved, err)
	}
	if enrollment["platform"] != "linux" || enrollment["name"] != "Linux ThinkPad" || enrollment["app_version"] != AppVersion ||
		enrollment["invite_token"] != token || enrollment["api_token"] != saved.Token || enrollment["installation_id"] != saved.Installation || len(enrollment) != 6 {
		t.Fatalf("invalid enrollment fields: platform=%q name=%q field_count=%d", enrollment["platform"], enrollment["name"], len(enrollment))
	}
	for _, id := range []string{"missing", "pending"} {
		managerTestFailure(t, m.Select(context.Background(), id), "node_unavailable")
	}
	if err := m.Select(context.Background(), "ready"); err != nil {
		t.Fatal(err)
	}
	if saved, err := store.ReadAccess(); err != nil || saved.Node != "ready" || !saved.Pinned {
		t.Fatalf("select did not pin the node: %+v, %v", saved, err)
	}
	if err := m.Select(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if saved, err := store.ReadAccess(); err != nil || saved.Node != "ready" || saved.Pinned {
		t.Fatalf("an empty selection did not return to the automatic choice: %+v, %v", saved, err)
	}
	snapshot := m.Snapshot()
	if snapshot.Loading || snapshot.Error != "" || snapshot.Catalog == nil {
		t.Fatalf("snapshot = %#v", snapshot)
	}
	cached := NewManager(store, nil).Snapshot().Catalog
	if cached == nil || cached.Nodes[1].Online == nil || *cached.Nodes[1].Online ||
		cached.Nodes[1].OnlineDevices == nil || *cached.Nodes[1].OnlineDevices != 7 ||
		cached.Nodes[0].Online == nil || !*cached.Nodes[0].Online || cached.Nodes[0].OnlineDevices != nil {
		t.Fatalf("cached catalog lost liveness: %+v", cached)
	}
	if !reflect.DeepEqual(cached.Nodes[1].Relays, []Relay{{ID: "ru-01", Server: "relay.example.com", Port: 24000}}) {
		t.Fatalf("cached relay addresses = %+v", cached.Nodes[1].Relays)
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil || strings.Contains(string(encoded), "signature") || strings.Contains(string(encoded), "endpoint-secret") ||
		strings.Contains(string(encoded), "mask") || strings.Contains(string(encoded), "online") {
		t.Fatalf("snapshot must encode public status only: %v", err)
	}
	snapshot.Catalog.Nodes[1].Profile.Password = "changed"
	snapshot.Catalog.Nodes[1].Endpoints[0][0] = '!'
	snapshot.Catalog.Nodes[1].Relays[0].Server = "changed"
	snapshot.Catalog.Nodes[1].Name = "changed"
	*snapshot.Catalog.Nodes[1].Online = true
	*snapshot.Catalog.Nodes[1].OnlineDevices = 99
	fresh := m.Snapshot().Catalog.Nodes[1]
	if fresh.Name != "Ready" || fresh.Profile.Password == "changed" || fresh.Endpoints[0][0] != '{' ||
		fresh.Relays[0].Server != "relay.example.com" || *fresh.Online || *fresh.OnlineDevices != 7 {
		t.Fatal("snapshot shares mutable catalog data")
	}
}

func TestManagerLostEnrollmentResponseReusesPendingIdentity(t *testing.T) {
	var enrollments []map[string]string
	transport := httpRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.Path != "/v1/devices/enroll" {
			return managerTestResponse(managerTestCatalog(t, "device-one", managerTestNow+600)), nil
		}
		var body map[string]string
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		enrollments = append(enrollments, body)
		if len(enrollments) == 1 {
			return nil, errors.New("lost response")
		}
		return managerTestResponse([]byte(`{"device_id":"device-one"}`)), nil
	})
	m, store := managerTestSetup(t, transport)
	token := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	link := "wayveil://invite#" + token
	_, err := m.Activate(context.Background(), link)
	managerTestFailure(t, err, "network_error")
	pending, err := store.ReadAccess()
	if err != nil || pending == nil || pending.Device != "" || pending.Invitation != token {
		t.Fatalf("pending not preserved: %v", err)
	}
	if _, err := m.Activate(context.Background(), link); err != nil {
		t.Fatal(err)
	}
	if len(enrollments) != 2 || !reflect.DeepEqual(enrollments[0], enrollments[1]) {
		t.Fatalf("enrollment identities changed, calls=%d", len(enrollments))
	}
}

func TestManagerRejectsAlreadyActivated(t *testing.T) {
	for _, saved := range []DeviceAccess{{Installation: "installation", Token: "token", Device: "device-one"},
		{Installation: "installation", Token: "token", Invitation: "different"}} {
		m, store := managerTestSetup(t, httpRoundTripFunc(func(*http.Request) (*http.Response, error) {
			t.Error("already activated must not send a request")
			return nil, errors.New("unexpected request")
		}))
		if err := store.SaveAccess(saved); err != nil {
			t.Fatal(err)
		}
		_, err := m.Activate(context.Background(), "wayveil://invite#"+base64.RawURLEncoding.EncodeToString(make([]byte, 32)))
		managerTestFailure(t, err, "already_activated")
	}
}

func TestManagerTerminalFailureClearsCatalog(t *testing.T) {
	for _, code := range []string{"unauthorized", "access_expired", "access_revoked", "access_inactive"} {
		t.Run(code, func(t *testing.T) {
			transport := httpRoundTripFunc(func(*http.Request) (*http.Response, error) {
				return httpResponse(403, `{"error":"`+code+`"}`), nil
			})
			_, store := managerTestSetup(t, transport)
			managerTestSave(t, store, "device-one", managerTestNow+600)
			m := NewManager(store, NewHTTPClient(transport))
			if m.Snapshot().Catalog == nil {
				t.Fatal("stored catalog not loaded")
			}
			_, err := m.Refresh(context.Background())
			managerTestFailure(t, err, code)
			data, err := store.ReadCatalog()
			if err != nil || data != nil || m.Snapshot().Catalog != nil || m.Snapshot().Loading || m.Snapshot().Error != code {
				t.Fatalf("terminal state not cleared: %v", err)
			}
			if saved, err := store.ReadAccess(); err != nil || saved == nil {
				t.Fatalf("terminal error removed access: %v", err)
			}
			if err := store.SaveCatalog(managerTestCatalog(t, "foreign-device", managerTestNow+600)); err != nil {
				t.Fatal(err)
			}
			if NewManager(store, NewHTTPClient(transport)).Snapshot().Catalog != nil {
				t.Fatal("foreign stored catalog accepted")
			}
		})
	}
}

func TestManagerConnectionCacheAndActivating(t *testing.T) {
	for _, expiry := range []int64{managerTestNow + 60, managerTestNow + 61} {
		transport := httpRoundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("offline") })
		_, store := managerTestSetup(t, transport)
		managerTestSave(t, store, "device-one", expiry)
		m := NewManager(store, NewHTTPClient(transport))
		m.now = func() time.Time { return time.Unix(managerTestNow, 0) }
		node, err := m.Connection(context.Background())
		if expiry == managerTestNow+60 {
			managerTestFailure(t, err, "network_error")
		} else if err != nil || node.ID != "ready" {
			t.Fatalf("fresh cached connection = %q, %v", node.ID, err)
		}
		if m.Snapshot().Error != "network_error" || m.Snapshot().Catalog == nil {
			t.Fatal("transient failure should retain catalog and error")
		}
	}
	for _, expiry := range []int64{managerTestNow, managerTestNow + 1} {
		transport := httpRoundTripFunc(func(*http.Request) (*http.Response, error) {
			return managerTestResponse(managerTestCatalog(t, "device-one", expiry)), nil
		})
		m, store := managerTestSetup(t, transport)
		managerTestSave(t, store, "device-one", expiry)
		if expiry > managerTestNow {
			access, _ := store.ReadAccess()
			if err := store.SaveAccess(access.Select("pending")); err != nil {
				t.Fatal(err)
			}
		}
		_, err := m.Connection(context.Background())
		managerTestFailure(t, err, "activating")
	}
}

func TestManagerCandidatesAndCurrentNode(t *testing.T) {
	data, err := json.Marshal(map[string]any{"device_id": "device-one", "grant": map[string]any{"label": "Access", "expires_at": 0},
		"nodes": []any{managerTestNode("pending", false, 0), managerTestNode("expired", true, managerTestNow),
			managerTestNode("first", true, managerTestNow+60), managerTestNode("saved", true, managerTestNow+600), managerTestNode("last", true, managerTestNow+600)}})
	if err != nil {
		t.Fatal(err)
	}
	var offline atomic.Bool
	m, store := managerTestSetup(t, httpRoundTripFunc(func(*http.Request) (*http.Response, error) {
		if offline.Load() {
			return nil, errors.New("offline")
		}
		return managerTestResponse(data), nil
	}))
	enrolled := DeviceAccess{Installation: "installation", Token: "secret", Device: "device-one"}
	candidates := func(saved DeviceAccess) (Candidates, DeviceAccess) {
		t.Helper()
		if err := store.SaveAccess(saved); err != nil {
			t.Fatal(err)
		}
		found, err := m.Candidates(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		after, err := store.ReadAccess()
		if err != nil {
			t.Fatal(err)
		}
		return found, *after
	}
	ids := func(found Candidates) []string {
		result := []string{}
		for _, node := range found.Nodes {
			result = append(result, node.ID)
		}
		return result
	}
	for _, test := range []struct {
		saved DeviceAccess
		want  []string
	}{
		{enrolled.Current("saved"), []string{"saved", "first", "last"}},
		{enrolled.Select("last"), []string{"last", "first", "saved"}},
		{enrolled.Current("pending"), []string{"first", "saved", "last"}},
		{enrolled.Current("expired"), []string{"first", "saved", "last"}},
	} {
		found, after := candidates(test.saved)
		if !reflect.DeepEqual(ids(found), test.want) || found.Node != test.saved.Node || found.Pinned != test.saved.Pinned || found.Cached || after != test.saved {
			t.Fatalf("candidates for %+v = %v %+v, saved %+v", test.saved, ids(found), found, after)
		}
	}
	// The first ready node replaces a missing saved node without pinning it; a missing pinned node stays.
	if found, after := candidates(enrolled.Current("removed")); after != enrolled.Current("expired") || found.Node != "expired" || found.Pinned {
		t.Fatalf("missing current node: %+v saved %+v", found, after)
	}
	if found, after := candidates(enrolled.Select("removed")); after != enrolled.Select("removed") || !found.Pinned || len(found.Nodes) != 3 {
		t.Fatalf("missing pinned node: %+v saved %+v", found, after)
	}
	for _, saved := range []DeviceAccess{enrolled.Current("saved"), enrolled.Select("saved")} {
		if err := store.SaveAccess(saved); err != nil {
			t.Fatal(err)
		}
		if err := m.SaveCurrent("last"); err != nil {
			t.Fatal(err)
		}
		want := enrolled.Current("last")
		if saved.Pinned {
			want = saved
		}
		if after, err := store.ReadAccess(); err != nil || *after != want {
			t.Fatalf("save current over %+v = %+v, %v", saved, after, err)
		}
	}
	offline.Store(true)
	if found, _ := candidates(enrolled.Current("saved")); !reflect.DeepEqual(ids(found), []string{"saved", "last"}) || !found.Cached || found.Node != "saved" || found.Pinned {
		t.Fatalf("cached candidates = %v %+v", ids(found), found)
	}
	if err := m.Select(context.Background(), "last"); err != nil {
		t.Fatal(err)
	}
	if found, err := m.Candidates(context.Background()); err != nil || !reflect.DeepEqual(ids(found), []string{"last", "saved"}) || !found.Cached || !found.Pinned || found.Node != "last" {
		t.Fatalf("cached candidates after select = %v %+v, %v", ids(found), found, err)
	}
}

func TestManagerRemove(t *testing.T) {
	for _, code := range []string{"unauthorized", "", "network_error"} {
		t.Run(code, func(t *testing.T) {
			requests := 0
			transport := httpRoundTripFunc(func(request *http.Request) (*http.Response, error) {
				requests++
				if request.Method != "DELETE" || request.URL.Path != "/v1/devices/self" || request.Header.Get("Authorization") != "Bearer secret" {
					t.Error("invalid removal request")
				}
				switch code {
				case "unauthorized":
					return httpResponse(401, `{"error":"unauthorized"}`), nil
				case "network_error":
					return nil, errors.New("offline")
				default:
					return httpResponse(204, ""), nil
				}
			})
			_, store := managerTestSetup(t, transport)
			managerTestSave(t, store, "device-one", managerTestNow+600)
			m := NewManager(store, NewHTTPClient(transport))
			err := m.Remove(context.Background())
			saved, readErr := store.ReadAccess()
			if readErr != nil || requests != 1 {
				t.Fatalf("removal requests=%d, storage=%v", requests, readErr)
			}
			if code == "network_error" {
				managerTestFailure(t, err, code)
				if saved == nil || m.Snapshot().Catalog == nil {
					t.Fatal("failed removal lost access")
				}
			} else {
				if err != nil || saved != nil || m.Snapshot().Catalog != nil {
					t.Fatalf("removal failed: %v", err)
				}
				if err := m.Remove(context.Background()); err != nil || requests != 1 {
					t.Fatal("empty access should not send DELETE")
				}
				if _, err := os.Stat(filepath.Join(store.directory, "catalog.json")); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("catalog file remains after removal")
				}
			}
		})
	}
}

func TestManagerSerializesOperationsAndExposesLoading(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	var mu sync.Mutex
	var paths []string
	transport := httpRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		mu.Lock()
		paths = append(paths, request.URL.Path)
		mu.Unlock()
		if request.URL.Path == "/v1/devices/enroll" {
			close(entered)
			<-release
			return managerTestResponse([]byte(`{"device_id":"device-one"}`)), nil
		}
		return managerTestResponse(managerTestCatalog(t, "device-one", managerTestNow+600)), nil
	})
	m, _ := managerTestSetup(t, transport)
	results := make(chan error, 2)
	go func() {
		_, err := m.Activate(context.Background(), "wayveil://invite#"+base64.RawURLEncoding.EncodeToString(make([]byte, 32)))
		results <- err
	}()
	<-entered
	if !m.Snapshot().Loading {
		t.Error("loading snapshot unavailable during enrollment")
	}
	go func() { _, err := m.Refresh(context.Background()); results <- err }()
	close(release)
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"/v1/devices/enroll", "/v1/catalog", "/v1/catalog"}; !reflect.DeepEqual(paths, want) {
		t.Fatalf("serialized requests = %v", paths)
	}
}

func TestManagerStaleRefreshCannotRestoreOrEraseReplacement(t *testing.T) {
	for _, replacement := range []*DeviceAccess{nil,
		{Installation: "replacement", Token: "secret", Device: "device-two"},
		{Installation: "installation", Token: "new-secret", Device: "device-two"}} {
		var store *Store
		transport := httpRoundTripFunc(func(*http.Request) (*http.Response, error) {
			if err := store.RemoveAccess(); err != nil {
				t.Error(err)
			}
			if replacement != nil {
				if err := store.SaveAccess(*replacement); err != nil {
					t.Error(err)
				}
				if err := store.SaveCatalog(managerTestCatalog(t, replacement.Device, managerTestNow+600)); err != nil {
					t.Error(err)
				}
			}
			return managerTestResponse(managerTestCatalog(t, "device-one", managerTestNow+600)), nil
		})
		_, store = managerTestSetup(t, transport)
		managerTestSave(t, store, "device-one", managerTestNow+600)
		m := NewManager(store, NewHTTPClient(transport))
		_, err := m.Refresh(context.Background())
		managerTestFailure(t, err, "unauthorized")
		if m.Snapshot().Catalog != nil {
			t.Fatal("stale catalog retained")
		}
		saved, err := store.ReadAccess()
		if err != nil || !reflect.DeepEqual(saved, replacement) {
			t.Fatalf("replacement access changed: %v", err)
		}
		data, err := store.ReadCatalog()
		if err != nil || (replacement == nil) != (data == nil) {
			t.Fatalf("replacement catalog changed: %v", err)
		}
	}
}

func TestManagerRefreshRoutingRulesBestEffort(t *testing.T) {
	for _, update := range []string{"valid", "invalid", "older", "network_error"} {
		t.Run(update, func(t *testing.T) {
			base := routing.Bundled()
			var candidate map[string]any
			if err := json.Unmarshal(routing.BundledJSON(), &candidate); err != nil {
				t.Fatal(err)
			}
			candidate["version"] = base.Version + 1
			if update == "older" {
				candidate["version"] = base.Version
			}
			if update == "invalid" {
				candidate["format"] = 2
			}
			rules, err := json.Marshal(candidate)
			if err != nil {
				t.Fatal(err)
			}
			requests := 0
			transport := httpRoundTripFunc(func(request *http.Request) (*http.Response, error) {
				requests++
				if request.URL.Path == "/v1/routing-rules" {
					if request.Header.Get("Authorization") != "Bearer secret" {
						t.Error("missing routing authorization")
					}
					if update == "network_error" {
						return nil, errors.New("offline")
					}
					return managerTestResponse(rules), nil
				}
				var catalog map[string]any
				if err := json.Unmarshal(managerTestCatalog(t, "device-one", managerTestNow+600), &catalog); err != nil {
					t.Error(err)
				}
				catalog["routing_rules_version"] = base.Version + 1
				encoded, _ := json.Marshal(catalog)
				return managerTestResponse(encoded), nil
			})
			m, store := managerTestSetup(t, transport)
			managerTestSave(t, store, "device-one", managerTestNow+600)
			if _, err := m.Refresh(context.Background()); err != nil {
				t.Fatal(err)
			}
			current, err := store.ReadRoutingDocument()
			want := base.Version
			if update == "valid" {
				want++
			}
			if err != nil || current.Version != want || requests != 2 {
				t.Fatalf("rules version=%d, want=%d, requests=%d, err=%v", current.Version, want, requests, err)
			}
		})
	}
}

func TestDeviceNameUsesOnlyPrintableProductName(t *testing.T) {
	path := filepath.Join(t.TempDir(), "product_name")
	if got := deviceName(path); got != "Linux" {
		t.Fatalf("missing model = %q", got)
	}
	for _, item := range []struct{ input, want string }{
		{"\t\n\x00", "Linux"}, {"  ThinkPad\x00\r\n", "Linux ThinkPad"},
		{strings.Repeat("界", 100), "Linux " + strings.Repeat("界", 24)},
	} {
		if err := os.WriteFile(path, []byte(item.input), 0600); err != nil {
			t.Fatal(err)
		}
		if got := deviceName(path); got != item.want {
			t.Fatalf("model name = %q, want %q", got, item.want)
		}
	}
}
