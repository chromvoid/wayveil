package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"wayveil/linux/internal/access"
	"wayveil/linux/internal/nodechoice"
	"wayveil/linux/internal/profile"
	"wayveil/linux/internal/testutil"
	"wayveil/linux/internal/tunnel"
)

type serviceClock struct {
	mu    sync.Mutex
	now   time.Time
	waits chan serviceWait
}
type serviceWait struct {
	ctx      context.Context
	duration time.Duration
	fire     chan struct{}
}

func (c *serviceClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *serviceClock) Wait(ctx context.Context, d time.Duration) error {
	w := serviceWait{ctx, d, make(chan struct{})}
	select {
	case c.waits <- w:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-w.fire:
		c.mu.Lock()
		c.now = c.now.Add(d)
		c.mu.Unlock()
		return nil
	}
}
func (c *serviceClock) tick(t *testing.T, d time.Duration) {
	t.Helper()
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	for {
		select {
		case w := <-c.waits:
			if w.ctx.Err() != nil {
				continue
			}
			if w.duration != d {
				continue
			}
			close(w.fire)
			return
		case <-timer.C:
			t.Fatalf("no pending %v clock wait", d)
		}
	}
}

type serviceAccess struct {
	mu        sync.Mutex
	store     *access.Store
	node      access.CatalogNode
	failure   error
	pending   int
	calls     int
	refreshes int
	state     access.State
	called    chan struct{}
	// nodes, when set, is the catalog instead of node alone; cached serves it as the saved catalog.
	nodes  []access.CatalogNode
	cached bool
	saves  []string
	// during runs inside the next catalog request, as a slow controller does.
	during func()
}

func (m *serviceAccess) Snapshot() access.State { m.mu.Lock(); defer m.mu.Unlock(); return m.state }
func (m *serviceAccess) set(node access.CatalogNode, err error) {
	m.mu.Lock()
	m.node = node
	m.failure = err
	m.mu.Unlock()
}
func (m *serviceAccess) Connection(ctx context.Context) (access.CatalogNode, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	if m.called != nil {
		select {
		case m.called <- struct{}{}:
		default:
		}
	}
	if ctx.Err() != nil {
		return access.CatalogNode{}, ctx.Err()
	}
	if m.pending > 0 {
		m.pending--
		return access.CatalogNode{}, access.Failure{Code: "activating"}
	}
	if m.failure != nil {
		m.state.Error = ErrorCode(m.failure)
		return access.CatalogNode{}, m.failure
	}
	nodes := []access.CatalogNode{m.node}
	if m.nodes != nil {
		nodes = append([]access.CatalogNode{}, m.nodes...)
	}
	m.state = access.State{Catalog: &access.Catalog{Label: "Test access", Nodes: nodes}}
	if m.cached {
		m.state.Error = "network_error"
	}
	return m.node, nil
}

// Candidates lists the catalog with the saved node first, as the access manager does.
func (m *serviceAccess) Candidates(ctx context.Context) (access.Candidates, error) {
	m.mu.Lock()
	during := m.during
	m.during = nil
	m.mu.Unlock()
	if during != nil {
		during()
	}
	if _, err := m.Connection(ctx); err != nil {
		return access.Candidates{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	found := access.Candidates{Nodes: []access.CatalogNode{}, Cached: m.cached}
	if saved, _ := m.store.ReadAccess(); saved != nil {
		found.Node, found.Pinned = saved.Node, saved.Pinned
	}
	for _, node := range m.state.Catalog.Nodes {
		if node.ID == found.Node {
			found.Nodes = append([]access.CatalogNode{node}, found.Nodes...)
		} else {
			found.Nodes = append(found.Nodes, node)
		}
	}
	return found, nil
}
func (m *serviceAccess) SaveCurrent(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.saves = append(m.saves, id)
	saved, err := m.store.ReadAccess()
	if err != nil || saved == nil || saved.Pinned {
		return err
	}
	return m.store.SaveAccess(saved.Current(id))
}
func (m *serviceAccess) Refresh(ctx context.Context) (access.Catalog, error) {
	m.mu.Lock()
	m.refreshes++
	m.mu.Unlock()
	_, err := m.Connection(ctx)
	state := m.Snapshot()
	if state.Catalog == nil {
		return access.Catalog{}, err
	}
	return *state.Catalog, err
}
func (m *serviceAccess) Activate(ctx context.Context, _ string) (access.Catalog, error) {
	return m.Refresh(ctx)
}
func (m *serviceAccess) Select(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	saved, _ := m.store.ReadAccess()
	if id == "" {
		return m.store.SaveAccess(saved.Current(saved.Node))
	}
	known := id == m.node.ID
	for _, node := range m.nodes {
		known = known || node.ID == id
	}
	if !known {
		return access.Failure{Code: "node_unavailable"}
	}
	return m.store.SaveAccess(saved.Select(id))
}
func (m *serviceAccess) Remove(context.Context) error { return m.store.RemoveAccess() }

type serviceTunnel struct {
	*tunnel.Fake
	mu            sync.Mutex
	configs       [][]byte
	starts, stops int
	restarts      int
	// down lists node servers whose tunnels do not come up, unless the configuration also offers the relay; with
	// a relay, active is the transport a tunnel that came up runs on: the relay endpoint when only the relay answers.
	down   []string
	relay  string
	active string
	// during runs inside the next start or restart, and stopping inside the next stop; failure fails the starts and
	// restarts while it is set.
	during, stopping func()
	failure          error
	permissions      error
	network          string
	udpAttempts      int
	reconnecting     bool
	changes          chan struct{}
	operations       sync.Mutex
	restartEntered   chan struct{}
}

func (t *serviceTunnel) isDown(config []byte) bool {
	if t.relay != "" && bytes.Contains(config, []byte(t.relay)) {
		return false
	}
	return t.ownDown(config)
}

// ownDown reports a configuration whose node servers do not answer, whatever its relay does.
func (t *serviceTunnel) ownDown(config []byte) bool {
	for _, server := range t.down {
		if bytes.Contains(config, []byte(server)) {
			return true
		}
	}
	return false
}

// came records the transport of a tunnel that came up on config: the relay endpoint when the node's servers do not
// answer, otherwise the first other one.
func (t *serviceTunnel) came(config []byte) {
	if t.relay == "" {
		return
	}
	var value struct {
		Endpoints []struct{ ID, Server string } `json:"endpoints"`
	}
	_ = json.Unmarshal(config, &value)
	relayed := t.ownDown(config)
	t.active = ""
	for _, endpoint := range value.Endpoints {
		if (endpoint.Server == t.relay) == relayed {
			t.active = endpoint.ID
			break
		}
	}
}

// use moves the tunnel to the transport id, as the core does within its node.
func (t *serviceTunnel) use(id string) { t.mu.Lock(); t.active = id; t.mu.Unlock() }

func (t *serviceTunnel) Stats() tunnel.Stats {
	stats := t.Fake.Stats()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.active != "" {
		id := t.active
		stats.ActiveEndpoint = &id
	}
	return stats
}
func (t *serviceTunnel) Start(ctx context.Context, config []byte) error {
	t.mu.Lock()
	t.starts++
	t.configs = append(t.configs, append([]byte{}, config...))
	down, failure := t.isDown(config), t.failure
	during := t.during
	t.during = nil
	t.mu.Unlock()
	if during != nil {
		during()
	}
	if failure != nil {
		return failure
	}
	if down {
		return errors.New("The node did not answer.")
	}
	t.mu.Lock()
	t.came(config)
	t.mu.Unlock()
	return t.Fake.Start(ctx, config)
}
func (t *serviceTunnel) Stop(ctx context.Context) error {
	t.mu.Lock()
	t.stops++
	t.active = ""
	stopping := t.stopping
	t.stopping = nil
	t.mu.Unlock()
	if stopping != nil {
		stopping()
	}
	return t.Fake.Stop(ctx)
}
func (t *serviceTunnel) Restart(ctx context.Context, config []byte) error {
	t.mu.Lock()
	entered := t.restartEntered
	t.mu.Unlock()
	if entered != nil {
		entered <- struct{}{}
	}
	t.operations.Lock()
	defer t.operations.Unlock()
	t.mu.Lock()
	t.restarts++
	t.configs = append(t.configs, append([]byte{}, config...))
	down, failure := t.isDown(config), t.failure
	during := t.during
	t.during = nil
	t.mu.Unlock()
	if during != nil {
		during()
	}
	if failure != nil {
		return failure
	}
	if down {
		return errors.New("The node did not answer.")
	}
	// A restart replaces the transport, so the tunnel no longer reconnects.
	err := t.Fake.Restart(ctx, config)
	if err == nil {
		t.mu.Lock()
		t.reconnecting = false
		t.came(config)
		t.mu.Unlock()
	}
	return err
}
func (t *serviceTunnel) CheckPermissions() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.permissions
}
func (t *serviceTunnel) NetworkKey() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.network == "" {
		return "other"
	}
	return t.network
}
func (t *serviceTunnel) Reconnecting() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.reconnecting
}
func (t *serviceTunnel) Changes() <-chan struct{} { return t.changes }
func (t *serviceTunnel) TryUDP(context.Context, string) (bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.udpAttempts++
	return false, nil
}
func (t *serviceTunnel) count() int { t.mu.Lock(); defer t.mu.Unlock(); return t.restarts }

func managedNode(now time.Time) access.CatalogNode {
	return access.CatalogNode{ID: "test-node", Name: "Test node", Profile: &profile.Profile{Name: "Test node", Server: "vpn.example", Port: 443, ServerName: "vpn.example", Password: "secret-ticket", ObfsPassword: "secret-obfs"}, ExpiresAt: now.Unix() + 240, Endpoints: []json.RawMessage{json.RawMessage(`{"id":"udp","kind":"hysteria2","server":"vpn.example","password":"secret-ticket"}`), json.RawMessage(`{"id":"tcp","kind":"websocket","server":"vpn.example","password":"secret-ticket"}`)}}
}

func stateService(t *testing.T, pending int) (*Service, *serviceAccess, *serviceTunnel, *serviceClock, string) {
	t.Helper()
	return newStateService(t, pending, nil)
}

// newStateService lets configure change the options and the access before the service starts.
func newStateService(t *testing.T, pending int, configure func(*Options, *serviceAccess)) (*Service, *serviceAccess, *serviceTunnel, *serviceClock, string) {
	t.Helper()
	store := access.NewStore(filepath.Join(t.TempDir(), "state"))
	if err := store.SaveAccess(access.DeviceAccess{Installation: "installation-secret", Token: "token-secret", Device: "test-device", Node: "test-node"}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveEndpointPreferences(map[string]string{"test-node/other": "tcp"}); err != nil {
		t.Fatal(err)
	}
	clock := &serviceClock{now: time.Unix(1700000000, 0), waits: make(chan serviceWait, 64)}
	manager := &serviceAccess{store: store, node: managedNode(clock.Now()), pending: pending}
	fake := &serviceTunnel{Fake: tunnel.NewFake(), changes: make(chan struct{})}
	options := Options{Store: store, Access: manager, Tunnel: fake, Now: clock.Now, Wait: clock.Wait}
	if configure != nil {
		configure(&options, manager)
	}
	service, err := NewService(options)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(testutil.SocketDirectory(t), "wayveil.sock")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	ready := make(chan error, 1)
	go func() {
		done <- Serve(ctx, service, path, ServerOptions{
			Peer:  func(*net.UnixConn) (Peer, error) { return Peer{UID: 0, LocalSystem: true}, nil },
			Ready: func() { ready <- testutil.AllowSocketUser(path) },
		})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Error("service shutdown exceeded 5 seconds")
		}
	})
	select {
	case err := <-ready:
		if err != nil {
			t.Fatalf("prepare test socket: %v", err)
		}
	case err := <-done:
		done <- err
		t.Fatalf("service stopped before listening: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("socket did not start")
	}
	return service, manager, fake, clock, path
}
func stateCall(t *testing.T, path, method string, params any) State {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var state State
	if err := Call(ctx, path, method, params, &state); err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	return state
}
func waitState(t *testing.T, path, phase string) State {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		state := stateCall(t, path, "status", nil)
		if state.Phase == phase {
			return state
		}
		if time.Now().After(deadline) {
			t.Fatalf("phase=%s, want %s", state.Phase, phase)
		}
		time.Sleep(time.Millisecond)
	}
}
func waitRestarts(t *testing.T, fake *serviceTunnel, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for fake.count() != want {
		if time.Now().After(deadline) {
			t.Fatalf("restarts=%d, want %d", fake.count(), want)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestManagedSocketLifecycle(t *testing.T) {
	_, manager, fake, clock, path := stateService(t, 1)
	stateCall(t, path, "connect", nil)
	waitState(t, path, "connecting")
	for _, method := range []string{"activate", "import_profile", "remove_profile", "remove_access"} {
		params := any(nil)
		if method == "activate" || method == "import_profile" {
			params = map[string]string{"text": "secret-input"}
		}
		err := Call(context.Background(), path, method, params, nil)
		if ErrorCode(err) != "disconnect_first" {
			t.Fatalf("%s: %v", method, err)
		}
	}
	clock.tick(t, 3*time.Second)
	state := waitState(t, path, "connected")
	if state.Stats.ActiveEndpoint == nil || *state.Stats.ActiveEndpoint != "tcp" {
		t.Fatalf("preferred endpoint: %+v", state.Stats)
	}
	manager.mu.Lock()
	calls := manager.calls
	called := make(chan struct{}, 1)
	manager.called = called
	manager.mu.Unlock()
	for i := 0; i < 3; i++ {
		stateCall(t, path, "status", nil)
	}
	manager.mu.Lock()
	unchanged := manager.calls == calls
	manager.mu.Unlock()
	if !unchanged {
		t.Fatal("access refreshed without a tunnel change or the 30-second timer")
	}
	fake.mu.Lock()
	var endpointConfig map[string]json.RawMessage
	err := json.Unmarshal(fake.configs[0], &endpointConfig)
	fake.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	endpointConfig["preferred_endpoint"] = json.RawMessage(`"udp"`)
	encoded, err := json.Marshal(endpointConfig)
	if err != nil {
		t.Fatal(err)
	}
	if err := fake.Fake.Restart(context.Background(), encoded); err != nil {
		t.Fatal(err)
	}
	fake.changes <- struct{}{}
	select {
	case <-called:
	case <-time.After(time.Second):
		t.Fatal("endpoint change did not wake access before the 30-second timer")
	}
	fake.mu.Lock()
	fake.reconnecting = true
	fake.mu.Unlock()
	fake.changes <- struct{}{}
	waitState(t, path, "reconnecting")
	fake.mu.Lock()
	fake.reconnecting = false
	fake.mu.Unlock()
	fake.changes <- struct{}{}
	waitState(t, path, "connected")
	manager.mu.Lock()
	replacement := manager.node
	manager.mu.Unlock()
	replacement.ExpiresAt += 1200
	renewedProfile := *replacement.Profile
	renewedProfile.Password = "renewed-secret-ticket"
	replacement.Profile = &renewedProfile
	manager.set(replacement, nil)
	clock.tick(t, 30*time.Second)
	waitRestarts(t, fake, 1)
	waitState(t, path, "connected")
	fake.mu.Lock()
	var renewed struct {
		Profile struct {
			Password string `json:"password"`
		} `json:"profile"`
	}
	decodeErr := json.Unmarshal(fake.configs[len(fake.configs)-1], &renewed)
	fake.mu.Unlock()
	if decodeErr != nil || renewed.Profile.Password != "renewed-secret-ticket" {
		t.Fatal("renewed ticket did not reach the tunnel configuration")
	}
	replacement.Endpoints = []json.RawMessage{json.RawMessage(`{"id":"udp-new","kind":"hysteria2","server":"new.example","password":"secret-new-ticket"}`)}
	manager.set(replacement, nil)
	clock.tick(t, 30*time.Second)
	waitRestarts(t, fake, 2)
	waitState(t, path, "connected")
	replacement.ID = "replacement-node"
	manager.set(replacement, nil)
	clock.tick(t, 30*time.Second)
	waitRestarts(t, fake, 3)
	waitState(t, path, "connected")
	// A transport outage preserves the running tunnel and its phase.
	manager.set(replacement, access.Failure{Code: "network_error"})
	clock.tick(t, 30*time.Second)
	deadline := time.Now().Add(3 * time.Second)
	for {
		state = stateCall(t, path, "status", nil)
		if state.AccessError != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("network error was not published")
		}
		time.Sleep(time.Millisecond)
	}
	if state.Phase != "connected" || fake.count() != 3 {
		t.Fatalf("network outage: phase=%s restarts=%d", state.Phase, fake.count())
	}
	manager.set(replacement, access.Failure{Code: "access_revoked"})
	clock.tick(t, 30*time.Second)
	state = waitState(t, path, "error")
	if state.Error == nil || *state.Error != "access_revoked" {
		t.Fatalf("terminal error: %+v", state)
	}
	if state.Stats.ConnectedAt != nil {
		t.Fatal("terminal error retained connected stats")
	}
	stateCall(t, path, "disconnect", nil)
	waitState(t, path, "disconnected")
}

func TestManagedSocketRefreshAndTunnelFailures(t *testing.T) {
	_, manager, fake, _, path := stateService(t, 0)
	stateCall(t, path, "connect", nil)
	waitState(t, path, "connected")
	manager.mu.Lock()
	node := manager.node
	manager.mu.Unlock()
	manager.set(node, access.Failure{Code: "access_expired"})
	err := Call(context.Background(), path, "refresh", nil, nil)
	if ErrorCode(err) != "access_expired" {
		t.Fatal(err)
	}
	state := waitState(t, path, "error")
	if state.Error == nil || *state.Error != "access_expired" {
		t.Fatalf("explicit refresh: %+v", state)
	}
	stateCall(t, path, "disconnect", nil)
	manager.set(node, nil)
	stateCall(t, path, "connect", nil)
	waitState(t, path, "connected")
	fake.Fail(errors.New("secret-core-diagnostic"))
	state = waitState(t, path, "error")
	if state.Error == nil || *state.Error != "tunnel_failed" {
		t.Fatalf("tunnel error: %+v", state)
	}
}

func TestDisconnectCancelsManagedWait(t *testing.T) {
	_, _, _, _, path := stateService(t, 100)
	stateCall(t, path, "connect", nil)
	waitState(t, path, "connecting")
	stateCall(t, path, "disconnect", nil)
	waitState(t, path, "disconnected")
}

func TestStaticConfigUpdatesRouting(t *testing.T) {
	store := access.NewStore(t.TempDir())
	p := profile.Profile{Name: "Static", Server: "static.example", Port: 443, ServerName: "static.example", Password: "static-secret"}
	if err := store.SaveProfile(p); err != nil {
		t.Fatal(err)
	}
	fake := &serviceTunnel{Fake: tunnel.NewFake()}
	service, err := NewService(Options{Store: store, Tunnel: fake})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := service.Close(ctx); err != nil {
			t.Error(err)
		}
	})
	// A direct imported profile also ends a skip left by an earlier managed connection.
	service.passes.Connected([]nodechoice.Attempt{{Direct: true}, {}}, 1, time.Now(), 30*time.Minute, func() bool { return false })
	events, unsubscribe := service.Subscribe()
	defer unsubscribe()
	if _, err := service.Handle(context.Background(), "connect", json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	connected := false
	for !connected {
		select {
		case state := <-events:
			connected = state.Phase == "connected"
		case <-timer.C:
			t.Fatal("static tunnel did not connect")
		}
	}
	if service.passes.Skipped(time.Now()) {
		t.Fatal("a direct imported profile kept the managed direct-pass skip")
	}
	if _, err := service.Handle(context.Background(), "set_overrides", json.RawMessage(`{"direct":[],"proxy":["proxy.example"]}`)); err != nil {
		t.Fatal(err)
	}
	waitRestarts(t, fake, 1)
	fake.mu.Lock()
	var config struct {
		Profile profile.Profile `json:"profile"`
		Rules   struct {
			ProxySuffix []string `json:"proxy_suffix"`
		} `json:"rules"`
	}
	err = json.Unmarshal(fake.configs[len(fake.configs)-1], &config)
	fake.mu.Unlock()
	if err != nil || config.Profile.Password != p.Password || len(config.Rules.ProxySuffix) != 1 || config.Rules.ProxySuffix[0] != "proxy.example" {
		t.Fatal("static configuration did not include the profile and updated routing")
	}
}

func TestConnectPermissionDeniedKeepsDaemonAvailable(t *testing.T) {
	_, _, fake, _, path := stateService(t, 0)
	for _, test := range []struct {
		failure error
		code    string
	}{
		{tunnel.ErrPermissionDenied, "permission_denied"},
		{tunnel.ErrWindowsNotReady, "tunnel_unavailable"},
	} {
		fake.mu.Lock()
		fake.permissions = test.failure
		fake.mu.Unlock()
		err := Call(context.Background(), path, "connect", struct{}{}, nil)
		if ErrorCode(err) != test.code {
			t.Fatalf("connect error = %v, want %s", err, test.code)
		}
		if test.failure == tunnel.ErrWindowsNotReady {
			var reply *RPCError
			if !errors.As(err, &reply) || reply.Message != test.failure.Error() {
				t.Fatalf("unsupported tunnel error = %v", err)
			}
		}
		state := stateCall(t, path, "status", nil)
		if state.Phase != "disconnected" {
			t.Fatalf("daemon phase = %s, want disconnected", state.Phase)
		}
	}
	for _, failure := range []error{tunnel.ErrRoutingConflict, tunnel.ErrDNSConflict, tunnel.ErrRPFilterStrict, tunnel.ErrIPv6Disabled} {
		if ErrorCode(startError(failure)) != failure.Error() {
			t.Fatalf("specific tunnel error was hidden by start_failed: %v", failure)
		}
	}
	fake.mu.Lock()
	fake.permissions = nil
	fake.mu.Unlock()
	stateCall(t, path, "connect", nil)
	waitState(t, path, "connected")
}

func TestEndpointPreferenceNetworkAndUDPRetry(t *testing.T) {
	s, manager, fake, clock, path := stateService(t, 0)
	stateCall(t, path, "connect", nil)
	waitState(t, path, "connected")
	fake.mu.Lock()
	fake.network = "wifi"
	fake.reconnecting = true
	fake.mu.Unlock()
	manager.mu.Lock()
	node := manager.node
	manager.mu.Unlock()
	s.rememberEndpoint(&node)
	values, err := s.store.ReadEndpointPreferences()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := values["test-node/wifi"]; ok {
		t.Fatal("persisted an endpoint before reconnect verification")
	}
	fake.mu.Lock()
	fake.reconnecting = false
	fake.mu.Unlock()
	s.rememberEndpoint(&node)
	values, err = s.store.ReadEndpointPreferences()
	if err != nil {
		t.Fatal(err)
	}
	if values["test-node/wifi"] != "tcp" || values["test-node/other"] != "tcp" {
		t.Fatalf("network preferences = %#v", values)
	}
	clock.mu.Lock()
	clock.now = clock.now.Add(6 * time.Hour)
	clock.mu.Unlock()
	s.retryUDP(context.Background(), &node)
	s.retryUDP(context.Background(), &node)
	fake.mu.Lock()
	attempts := fake.udpAttempts
	fake.mu.Unlock()
	if attempts != 1 {
		t.Fatalf("UDP retries = %d, want 1 after six hours", attempts)
	}
}

func TestManagedRestartKeepsPhaseUntilCompletion(t *testing.T) {
	_, manager, fake, clock, path := stateService(t, 0)
	stateCall(t, path, "connect", nil)
	waitState(t, path, "connected")
	// A health check can own the core's operation lock while ticket renewal queues.
	fake.operations.Lock()
	held := true
	t.Cleanup(func() {
		if held {
			fake.operations.Unlock()
		}
	})
	entered := make(chan struct{}, 1)
	fake.mu.Lock()
	fake.restartEntered = entered
	fake.mu.Unlock()
	manager.mu.Lock()
	replacement := manager.node
	manager.mu.Unlock()
	replacement.ExpiresAt += 1200
	manager.set(replacement, nil)
	clock.tick(t, 30*time.Second)
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("ticket restart did not queue behind the health check")
	}
	waitState(t, path, "reconnecting")
	// The second unbuffered notification confirms the first was fully processed.
	fake.changes <- struct{}{}
	fake.changes <- struct{}{}
	if state := stateCall(t, path, "status", nil); state.Phase != "reconnecting" {
		t.Fatalf("queued restart phase = %s, want reconnecting", state.Phase)
	}
	fake.operations.Unlock()
	held = false
	waitRestarts(t, fake, 1)
	waitState(t, path, "connected")
	if err := fake.Fake.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	replacement.ID = "replacement-node"
	manager.set(replacement, nil)
	clock.tick(t, 30*time.Second)
	state := waitState(t, path, "error")
	if state.Error == nil || *state.Error != "start_failed" {
		t.Fatalf("failed daemon restart error = %v, want start_failed", state.Error)
	}
}

// serviceNodes are ready nodes with a server address each, saved under clock start time.
func serviceNodes(ids ...string) []access.CatalogNode {
	now := time.Unix(1700000000, 0)
	nodes := []access.CatalogNode{}
	for i, id := range ids {
		node := managedNode(now)
		p := *node.Profile
		p.Name, p.Server = id, serviceServer(i)
		node.ID, node.Name, node.Profile, node.ExpiresAt = id, id, &p, now.Unix()+3600
		node.Endpoints = []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"id":"tcp","kind":"websocket","server":%q,"password":"secret-ticket"}`, p.Server))}
		nodes = append(nodes, node)
	}
	return nodes
}
func serviceServer(i int) string { return fmt.Sprintf("198.51.100.%d", 11+i) }

// serviceLatency answers measurements of the nodes' servers; a node without a value does not answer.
type serviceLatency struct {
	mu     sync.Mutex
	values map[string]time.Duration
	calls  int
	// during runs inside the next measurement; names resolve to addresses, and resolving runs inside the next lookup.
	during    func()
	names     map[string]string
	resolving func()
}

func (l *serviceLatency) resolve(_ context.Context, host string) ([]net.IP, error) {
	l.mu.Lock()
	hook, address := l.resolving, l.names[host]
	l.resolving = nil
	l.mu.Unlock()
	if hook != nil {
		hook()
	}
	if address == "" {
		return nil, errors.New("Unknown host.")
	}
	return []net.IP{net.ParseIP(address)}, nil
}

func (l *serviceLatency) dial(_ context.Context, address string) (time.Duration, error) {
	l.mu.Lock()
	during := l.during
	l.during = nil
	l.mu.Unlock()
	if during != nil {
		during()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls++
	if value, ok := l.values[address]; ok {
		return value, nil
	}
	return 0, errors.New("The node did not answer.")
}
func (l *serviceLatency) set(node int, value time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.values[serviceServer(node)+":443"] = value
}
func (l *serviceLatency) count() int { l.mu.Lock(); defer l.mu.Unlock(); return l.calls }

// nodeService offers the nodes of ids, saves the node saved with its pin and measures through the returned latency.
func nodeService(t *testing.T, saved string, pinned bool, ids ...string) (*Service, *serviceAccess, *serviceTunnel, *serviceClock, string, *serviceLatency) {
	t.Helper()
	latency := &serviceLatency{values: map[string]time.Duration{}}
	service, manager, fake, clock, path := newStateService(t, 0, func(options *Options, manager *serviceAccess) {
		options.Latency, options.Resolve = latency.dial, latency.resolve
		manager.nodes = serviceNodes(ids...)
		if err := manager.store.SaveAccess(access.DeviceAccess{Installation: "installation-secret", Token: "token-secret", Device: "test-device", Node: saved, Pinned: pinned}); err != nil {
			t.Fatal(err)
		}
	})
	return service, manager, fake, clock, path, latency
}

// pending is the service's next wait that is still waiting; the caller may fire it.
func (c *serviceClock) pending(t *testing.T) serviceWait {
	t.Helper()
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	for {
		select {
		case w := <-c.waits:
			// A wait cut short by a wake is cancelled right after it began.
			time.Sleep(5 * time.Millisecond)
			if w.ctx.Err() == nil {
				return w
			}
		case <-timer.C:
			t.Fatal("no pending clock wait")
		}
	}
}

// nudge moves the clock on by d, sets whether the tunnel reconnects and reports it as a change, and returns the
// monitor's next wait once its check has run.
func nudge(t *testing.T, fake *serviceTunnel, clock *serviceClock, d time.Duration, reconnecting bool) serviceWait {
	t.Helper()
	clock.mu.Lock()
	clock.now = clock.now.Add(d)
	clock.mu.Unlock()
	fake.mu.Lock()
	fake.reconnecting = reconnecting
	fake.mu.Unlock()
	fake.changes <- struct{}{}
	return clock.pending(t)
}

func (t *serviceTunnel) setDown(servers ...string) { t.mu.Lock(); t.down = servers; t.mu.Unlock() }

// counts reports the starts, stops and restarts, and whether the last configuration went to the server.
func (t *serviceTunnel) counts(server string) (int, int, int, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.starts, t.stops, t.restarts, len(t.configs) > 0 && bytes.Contains(t.configs[len(t.configs)-1], []byte(server))
}

func checkSaved(t *testing.T, store *access.Store, node string, pinned bool) {
	t.Helper()
	saved, err := store.ReadAccess()
	if err != nil || saved == nil || saved.Node != node || saved.Pinned != pinned {
		t.Fatalf("saved access = %+v, %v; want %s pinned=%v", saved, err, node, pinned)
	}
}

func TestManagedConnectMovesToTheNextNode(t *testing.T) {
	t.Run("the second node", func(t *testing.T) {
		s, manager, fake, clock, path, _ := nodeService(t, "first", false, "first", "second")
		fake.setDown(serviceServer(0))
		events, unsubscribe := s.Subscribe()
		defer unsubscribe()
		stateCall(t, path, "connect", nil)
		// The first node's failure is not shown while the second one comes up.
		for event := range events {
			if event.Phase == "error" {
				t.Fatalf("error %v shown before the second node came up", event.Error)
			}
			if event.Phase == "connected" {
				break
			}
		}
		// Without subscribers the catalog poll stops, and its wait with it.
		unsubscribe()
		state := waitState(t, path, "connected")
		// The second node follows at once: the next wait is the monitor's.
		if w := clock.pending(t); w.duration != 30*time.Second {
			t.Fatalf("wait after connecting = %v", w.duration)
		}
		if starts, _, _, second := fake.counts(serviceServer(1)); starts != 2 || !second {
			t.Fatalf("starts = %d, second node = %v", starts, second)
		}
		if state.SelectedNode != "second" || state.NodeSelection != "auto" {
			t.Fatalf("state shows %q in %q selection", state.SelectedNode, state.NodeSelection)
		}
		checkSaved(t, manager.store, "second", false)
	})
	// A conflict with the host's routing or missing permissions are not the node's failures.
	for _, failure := range []error{tunnel.ErrRoutingConflict, tunnel.ErrPermissionDenied} {
		t.Run(failure.Error(), func(t *testing.T) {
			_, _, fake, _, path, _ := nodeService(t, "first", false, "first", "second")
			fake.mu.Lock()
			fake.failure = failure
			fake.mu.Unlock()
			stateCall(t, path, "connect", nil)
			state := waitState(t, path, "error")
			if starts, _, _, _ := fake.counts(""); state.Error == nil || *state.Error != ErrorCode(failure) || starts != 1 {
				t.Fatalf("error = %v after %d starts", state.Error, starts)
			}
		})
	}
	t.Run("no node", func(t *testing.T) {
		_, _, fake, _, path, _ := nodeService(t, "first", false, "first", "second")
		fake.setDown(serviceServer(0), serviceServer(1))
		stateCall(t, path, "connect", nil)
		state := waitState(t, path, "error")
		if starts, _, _, _ := fake.counts(""); state.Error == nil || *state.Error != "start_failed" || starts != 4 {
			t.Fatalf("error = %v after %d starts", state.Error, starts)
		}
	})
}

func TestManagedConnectPrefersANotablyFasterNode(t *testing.T) {
	for _, test := range []struct {
		name          string
		first, second time.Duration
		want          int
	}{
		{"notably faster", 220 * time.Millisecond, 50 * time.Millisecond, 1},
		{"slightly faster", 60 * time.Millisecond, 50 * time.Millisecond, 0},
		{"unknown", 0, 0, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, _, fake, _, path, latency := nodeService(t, "first", false, "first", "second")
			if test.first > 0 {
				latency.set(0, test.first)
				latency.set(1, test.second)
			}
			stateCall(t, path, "connect", nil)
			state := waitState(t, path, "connected")
			if starts, _, _, chosen := fake.counts(serviceServer(test.want)); starts != 1 || !chosen || latency.count() != 2 {
				t.Fatalf("starts = %d, node %d first = %v, measurements = %d", starts, test.want, chosen, latency.count())
			}
			if want := serviceNodes("first", "second")[test.want].ID; state.SelectedNode != want {
				t.Fatalf("selected %q, want %q", state.SelectedNode, want)
			}
		})
	}
	t.Run("offline faster node", func(t *testing.T) {
		s, manager, fake, _, path, latency := nodeService(t, "first", false, "first", "second")
		online := false
		manager.mu.Lock()
		manager.nodes[1].Online = &online
		manager.mu.Unlock()
		latency.set(0, 220*time.Millisecond)
		latency.set(1, 50*time.Millisecond)
		s.latency = func(ctx context.Context, address string) (time.Duration, error) {
			if address == serviceServer(1)+":443" {
				t.Error("measured the offline candidate")
			}
			return latency.dial(ctx, address)
		}
		stateCall(t, path, "connect", nil)
		state := waitState(t, path, "connected")
		if starts, _, _, first := fake.counts(serviceServer(0)); starts != 1 || !first || state.SelectedNode != "first" || latency.count() != 1 {
			t.Fatalf("offline candidate: %d starts, saved node %v, selected %q, measurements %d", starts, first, state.SelectedNode, latency.count())
		}
	})
	t.Run("pinned during the name lookups", func(t *testing.T) {
		s, manager, fake, clock, path, latency := nodeService(t, "first", false, "first", "second")
		// The second node's only transport names its server, so whether it is direct takes a lookup.
		manager.mu.Lock()
		manager.nodes[1].Endpoints = []json.RawMessage{json.RawMessage(`{"id":"tcp","kind":"websocket","server":"second.example","password":"secret-ticket"}`)}
		manager.mu.Unlock()
		latency.set(0, 220*time.Millisecond)
		latency.set(1, 50*time.Millisecond)
		selected := make(chan error, 1)
		latency.mu.Lock()
		latency.names = map[string]string{"second.example": serviceServer(1)}
		latency.resolving = func() {
			_, err := s.Handle(context.Background(), "select", json.RawMessage(`{"node":"first"}`))
			selected <- err
		}
		latency.mu.Unlock()
		stateCall(t, path, "connect", nil)
		state := waitState(t, path, "connected")
		if err := <-selected; err != nil {
			t.Fatal(err)
		}
		clock.pending(t)
		if starts, _, restarts, first := fake.counts(serviceServer(0)); starts != 1 || restarts != 0 || !first || state.SelectedNode != "first" || state.NodeSelection != "pinned" {
			t.Fatalf("starts=%d restarts=%d first=%v, state shows %q in %q selection", starts, restarts, first, state.SelectedNode, state.NodeSelection)
		}
	})
	t.Run("pinned during the measurement", func(t *testing.T) {
		s, _, fake, clock, path, latency := nodeService(t, "first", false, "first", "second")
		latency.set(0, 220*time.Millisecond)
		latency.set(1, 50*time.Millisecond)
		selected := make(chan error, 1)
		latency.mu.Lock()
		latency.during = func() {
			_, err := s.Handle(context.Background(), "select", json.RawMessage(`{"node":"first"}`))
			selected <- err
		}
		latency.mu.Unlock()
		stateCall(t, path, "connect", nil)
		state := waitState(t, path, "connected")
		if err := <-selected; err != nil {
			t.Fatal(err)
		}
		// The select woke the monitor; its check has run once it waits again.
		clock.pending(t)
		if starts, _, restarts, first := fake.counts(serviceServer(0)); starts != 1 || restarts != 0 || !first || state.SelectedNode != "first" || state.NodeSelection != "pinned" {
			t.Fatalf("starts=%d restarts=%d first=%v, state shows %q in %q selection", starts, restarts, first, state.SelectedNode, state.NodeSelection)
		}
	})
}

func TestManagedFailoverAfterReconnecting(t *testing.T) {
	t.Run("threshold", func(t *testing.T) {
		_, manager, fake, clock, path, _ := nodeService(t, "first", false, "first", "second")
		stateCall(t, path, "connect", nil)
		waitState(t, path, "connected")
		clock.pending(t)
		// A reconnect that recovers before the threshold starts the count anew.
		for _, step := range []struct {
			after        time.Duration
			reconnecting bool
			wait         time.Duration
		}{{0, true, 15 * time.Second}, {30 * time.Second, false, 30 * time.Second}, {10 * time.Second, true, 15 * time.Second}} {
			if w := nudge(t, fake, clock, step.after, step.reconnecting); w.duration != step.wait {
				t.Fatalf("wait = %v, want %v", w.duration, step.wait)
			}
		}
		w := nudge(t, fake, clock, 44*time.Second, true)
		if _, _, restarts, _ := fake.counts(""); restarts != 0 || w.duration != time.Second {
			t.Fatalf("after 44s: %d restarts, wait %v", restarts, w.duration)
		}
		close(w.fire)
		if w = clock.pending(t); w.duration != 30*time.Second {
			t.Fatalf("wait after the failover = %v", w.duration)
		}
		if starts, stops, restarts, second := fake.counts(serviceServer(1)); starts != 1 || stops != 0 || restarts != 1 || !second {
			t.Fatalf("starts=%d stops=%d restarts=%d second=%v", starts, stops, restarts, second)
		}
		if state := stateCall(t, path, "status", nil); state.Phase != "connected" || state.SelectedNode != "second" || state.NodeSelection != "auto" {
			t.Fatalf("state after the failover: %s on %q (%s)", state.Phase, state.SelectedNode, state.NodeSelection)
		}
		checkSaved(t, manager.store, "second", false)
	})
	t.Run("recovery during the catalog request", func(t *testing.T) {
		_, manager, fake, clock, path, _ := nodeService(t, "first", false, "first", "second")
		stateCall(t, path, "connect", nil)
		waitState(t, path, "connected")
		clock.pending(t)
		nudge(t, fake, clock, 0, true)
		// The request at 30s takes 16s, and the tunnel recovers meanwhile.
		manager.mu.Lock()
		manager.during = func() {
			clock.mu.Lock()
			clock.now = clock.now.Add(16 * time.Second)
			clock.mu.Unlock()
			fake.mu.Lock()
			fake.reconnecting = false
			fake.mu.Unlock()
		}
		manager.mu.Unlock()
		nudge(t, fake, clock, 30*time.Second, true)
		if _, _, restarts, _ := fake.counts(""); restarts != 0 {
			t.Fatalf("a tunnel that recovered during the request moved: %d restarts", restarts)
		}
	})
	t.Run("recovery during the name lookups", func(t *testing.T) {
		_, manager, fake, clock, path, latency := nodeService(t, "first", false, "first", "second")
		// The second node's transport names its server, so the failover's direct pass looks it up.
		manager.mu.Lock()
		manager.nodes[1].Endpoints = []json.RawMessage{json.RawMessage(`{"id":"tcp","kind":"websocket","server":"second.example","password":"secret-ticket"}`)}
		manager.mu.Unlock()
		latency.mu.Lock()
		latency.names = map[string]string{"second.example": serviceServer(1)}
		latency.mu.Unlock()
		stateCall(t, path, "connect", nil)
		waitState(t, path, "connected")
		clock.pending(t)
		nudge(t, fake, clock, 0, true)
		// The tunnel recovers at the threshold, during the lookup.
		latency.mu.Lock()
		latency.resolving = func() { fake.mu.Lock(); fake.reconnecting = false; fake.mu.Unlock() }
		latency.mu.Unlock()
		nudge(t, fake, clock, 45*time.Second, true)
		if _, _, restarts, _ := fake.counts(""); restarts != 0 {
			t.Fatalf("a recovered tunnel moved: %d restarts", restarts)
		}
		if state := stateCall(t, path, "status", nil); state.SelectedNode != "first" {
			t.Fatalf("selected %q", state.SelectedNode)
		}
		checkSaved(t, manager.store, "first", false)
	})
	t.Run("recovery inside the last read of the pin", func(t *testing.T) {
		_, manager, fake, clock, path, latency := nodeService(t, "first", false, "first", "second")
		pin := testutil.HookRead(t, filepath.Join(manager.store.Directory(), "access.json"))
		// The second node's transport names its server, so the failover's direct pass looks it up.
		manager.mu.Lock()
		manager.nodes[1].Endpoints = []json.RawMessage{json.RawMessage(`{"id":"tcp","kind":"websocket","server":"second.example","password":"secret-ticket"}`)}
		manager.mu.Unlock()
		latency.mu.Lock()
		latency.names = map[string]string{"second.example": serviceServer(1)}
		latency.mu.Unlock()
		stateCall(t, path, "connect", nil)
		waitState(t, path, "connected")
		clock.pending(t)
		nudge(t, fake, clock, 0, true)
		// At the threshold the lookup arms the hook, and the tunnel recovers inside the read of the pin, the last
		// preparation before the restart.
		latency.mu.Lock()
		latency.resolving = func() {
			pin.Arm(func() { fake.mu.Lock(); fake.reconnecting = false; fake.mu.Unlock() })
		}
		latency.mu.Unlock()
		nudge(t, fake, clock, 45*time.Second, true)
		if _, _, restarts, _ := fake.counts(""); !pin.Read() || restarts != 0 {
			t.Fatalf("a tunnel that recovered inside the read moved: read %v, %d restarts", pin.Read(), restarts)
		}
		if state := stateCall(t, path, "status", nil); state.SelectedNode != "first" || state.Phase != "connected" {
			t.Fatalf("state: %s on %q", state.Phase, state.SelectedNode)
		}
		checkSaved(t, manager.store, "first", false)
	})
	t.Run("renewal waits for the failover", func(t *testing.T) {
		_, manager, fake, clock, path, _ := nodeService(t, "first", false, "first", "second")
		stateCall(t, path, "connect", nil)
		waitState(t, path, "connected")
		clock.pending(t)
		nudge(t, fake, clock, 0, true)
		// The catalog changes the node's transports while the tunnel reconnects; the restart waits for the failover.
		manager.mu.Lock()
		manager.nodes[0].Endpoints = append(manager.nodes[0].Endpoints[:1:1], json.RawMessage(`{"id":"udp","kind":"hysteria2","server":"`+serviceServer(0)+`","password":"secret-ticket"}`))
		manager.mu.Unlock()
		nudge(t, fake, clock, 15*time.Second, true)
		if _, _, restarts, _ := fake.counts(""); restarts != 0 {
			t.Fatalf("a reconnecting tunnel restarted for the catalog: %d restarts", restarts)
		}
		nudge(t, fake, clock, 30*time.Second, true)
		if _, _, restarts, second := fake.counts(serviceServer(1)); restarts != 1 || !second {
			t.Fatalf("failover after the catalog change: %d restarts, second %v", restarts, second)
		}
	})
	t.Run("cached catalog", func(t *testing.T) {
		_, manager, fake, clock, path, _ := nodeService(t, "first", false, "first", "second")
		stateCall(t, path, "connect", nil)
		waitState(t, path, "connected")
		clock.pending(t)
		manager.mu.Lock()
		manager.cached = true
		manager.mu.Unlock()
		nudge(t, fake, clock, 0, true)
		w := nudge(t, fake, clock, 179*time.Second, true)
		if _, _, restarts, _ := fake.counts(""); restarts != 0 || w.duration != time.Second {
			t.Fatalf("after 179s with the saved catalog: %d restarts, wait %v", restarts, w.duration)
		}
		close(w.fire)
		clock.pending(t)
		if _, _, restarts, second := fake.counts(serviceServer(1)); restarts != 1 || !second {
			t.Fatalf("after 180s with the saved catalog: restarts=%d second=%v", restarts, second)
		}
		// The second node reconnects too; the controller answers again after 100s, and the node gets the full 45s
		// from then on.
		nudge(t, fake, clock, 0, true)
		nudge(t, fake, clock, 100*time.Second, true)
		manager.mu.Lock()
		manager.cached = false
		manager.mu.Unlock()
		nudge(t, fake, clock, 0, true)
		w = nudge(t, fake, clock, 44*time.Second, true)
		if _, _, restarts, _ := fake.counts(""); restarts != 1 || w.duration != time.Second {
			t.Fatalf("44s after the controller answered: %d restarts, wait %v", restarts, w.duration)
		}
		close(w.fire)
		clock.pending(t)
		if _, _, restarts, first := fake.counts(serviceServer(0)); restarts != 2 || !first {
			t.Fatalf("restarts=%d first=%v", restarts, first)
		}
	})
}

func TestManagedFailoverRestartFailures(t *testing.T) {
	t.Run("stays on its node", func(t *testing.T) {
		s, manager, fake, clock, path, _ := nodeService(t, "first", false, "first", "second")
		stateCall(t, path, "connect", nil)
		waitState(t, path, "connected")
		clock.pending(t)
		fake.setDown(serviceServer(1))
		nudge(t, fake, clock, 0, true)
		nudge(t, fake, clock, 45*time.Second, true)
		if starts, stops, restarts, second := fake.counts(serviceServer(1)); starts != 1 || stops != 0 || restarts != 2 || !second {
			t.Fatalf("starts=%d stops=%d restarts=%d second=%v", starts, stops, restarts, second)
		}
		if state := stateCall(t, path, "status", nil); state.Phase != "reconnecting" || state.SelectedNode != "first" || state.Stats.ConnectedAt == nil {
			t.Fatalf("state after a failed restart: %s on %q", state.Phase, state.SelectedNode)
		}
		checkSaved(t, manager.store, "first", false)
		// The service waits in its monitor, after the failover.
		until := clock.Now().Add(10 * time.Minute)
		if !s.penalties["second"].Until.Equal(until) || !s.penalties["first"].Until.Equal(until) {
			t.Fatalf("pauses = %+v", s.penalties)
		}
		// The next check tries again in the same reconnect without extending the pauses.
		nudge(t, fake, clock, 15*time.Second, true)
		if _, _, restarts, _ := fake.counts(""); restarts != 4 {
			t.Fatalf("restarts = %d, want 4", restarts)
		}
		for _, id := range []string{"first", "second"} {
			if p := s.penalties[id]; !p.Until.Equal(until) || p.Length != 10*time.Minute {
				t.Fatalf("%s paused again in the same reconnect: %+v", id, p)
			}
		}
	})
	t.Run("packet worker stopped", func(t *testing.T) {
		_, _, fake, clock, path, _ := nodeService(t, "first", false, "first", "second", "third")
		stateCall(t, path, "connect", nil)
		waitState(t, path, "connected")
		clock.pending(t)
		fake.mu.Lock()
		fake.failure = tunnel.ErrPacketWorkerStopped
		fake.mu.Unlock()
		nudge(t, fake, clock, 0, true)
		clock.mu.Lock()
		clock.now = clock.now.Add(45 * time.Second)
		clock.mu.Unlock()
		fake.changes <- struct{}{}
		state := waitState(t, path, "error")
		if _, _, restarts, _ := fake.counts(""); state.Error == nil || *state.Error != "tunnel_failed" || restarts != 1 {
			t.Fatalf("a stopped packet worker: %d restarts, state %+v", restarts, state)
		}
	})
	t.Run("pauses order the candidates", func(t *testing.T) {
		_, manager, fake, clock, path, _ := nodeService(t, "first", false, "first", "second", "third")
		// The first node must fail its full pass to be paused; the second comes up on its relay.
		manager.mu.Lock()
		manager.nodes[1] = serviceWithRelay(manager.nodes[1])
		manager.mu.Unlock()
		fake.mu.Lock()
		fake.relay = serviceRelay
		fake.mu.Unlock()
		fake.setDown(serviceServer(0), serviceServer(1), serviceServer(2))
		stateCall(t, path, "connect", nil)
		if state := waitState(t, path, "connected"); state.SelectedNode != "second" {
			t.Fatalf("connected to %q", state.SelectedNode)
		}
		clock.pending(t)
		// The first node failed to start and stays paused after the others although it is up again.
		fake.setDown()
		nudge(t, fake, clock, 0, true)
		nudge(t, fake, clock, 45*time.Second, true)
		if _, _, restarts, third := fake.counts(serviceServer(2)); restarts != 1 || !third {
			t.Fatalf("restarts=%d third=%v", restarts, third)
		}
	})
}

func TestManagedPinnedNodeNeverMoves(t *testing.T) {
	_, manager, fake, clock, path, latency := nodeService(t, "first", true, "first", "second")
	fake.setDown(serviceServer(0))
	stateCall(t, path, "connect", nil)
	if state := waitState(t, path, "error"); state.Error == nil || *state.Error != "start_failed" {
		t.Fatalf("error = %v", state.Error)
	}
	if starts, _, _, _ := fake.counts(""); starts != 1 || latency.count() != 0 {
		t.Fatalf("a pinned connection started %d times after %d measurements", starts, latency.count())
	}
	stateCall(t, path, "disconnect", nil)
	fake.setDown()
	stateCall(t, path, "connect", nil)
	if state := waitState(t, path, "connected"); state.SelectedNode != "first" || state.NodeSelection != "pinned" {
		t.Fatalf("state shows %q in %q selection", state.SelectedNode, state.NodeSelection)
	}
	clock.pending(t)
	for _, after := range []time.Duration{0, 45 * time.Second, 60 * time.Second} {
		if w := nudge(t, fake, clock, after, true); w.duration != 30*time.Second {
			t.Fatalf("wait of a pinned connection = %v", w.duration)
		}
	}
	if _, _, restarts, _ := fake.counts(""); restarts != 0 {
		t.Fatalf("a pinned node moved: %d restarts", restarts)
	}
	nudge(t, fake, clock, 0, false)
	if state := stateCall(t, path, "select", map[string]string{"node": ""}); state.NodeSelection != "auto" || state.SelectedNode != "first" {
		t.Fatalf("after select \"\": %q in %q selection", state.SelectedNode, state.NodeSelection)
	}
	checkSaved(t, manager.store, "first", false)
	// Back in the automatic choice, the connection leaves a failing node.
	clock.pending(t)
	nudge(t, fake, clock, 0, true)
	nudge(t, fake, clock, 45*time.Second, true)
	if _, _, restarts, second := fake.counts(serviceServer(1)); restarts != 1 || !second {
		t.Fatalf("after select \"\": restarts=%d second=%v", restarts, second)
	}
	// A node pinned when the threshold has just passed keeps the tunnel.
	nudge(t, fake, clock, 0, false)
	nudge(t, fake, clock, 0, true)
	clock.mu.Lock()
	clock.now = clock.now.Add(45 * time.Second)
	clock.mu.Unlock()
	if state := stateCall(t, path, "select", map[string]string{"node": "second"}); state.NodeSelection != "pinned" {
		t.Fatalf("select second: %q selection", state.NodeSelection)
	}
	clock.pending(t)
	if _, _, restarts, _ := fake.counts(""); restarts != 1 {
		t.Fatalf("a node pinned at the threshold moved: %d restarts", restarts)
	}
	// A pinned node missing from the catalog keeps the tunnel and stays the selected one.
	manager.mu.Lock()
	manager.nodes = manager.nodes[:1]
	manager.mu.Unlock()
	nudge(t, fake, clock, 0, false)
	if state := stateCall(t, path, "status", nil); state.SelectedNode != "second" || state.NodeSelection != "pinned" {
		t.Fatalf("a missing pinned node: state shows %q in %q selection", state.SelectedNode, state.NodeSelection)
	}
	if _, _, restarts, _ := fake.counts(""); restarts != 1 {
		t.Fatalf("a missing pinned node moved: %d restarts", restarts)
	}
}

// A select during an attempt that fails keeps the service from trying another node.
func TestManagedPinDuringAnAttempt(t *testing.T) {
	pin := func(t *testing.T, s *Service, fake *serviceTunnel, node string) <-chan error {
		selected := make(chan error, 1)
		fake.mu.Lock()
		fake.during = func() {
			_, err := s.Handle(context.Background(), "select", json.RawMessage(`{"node":"`+node+`"}`))
			selected <- err
		}
		fake.mu.Unlock()
		return selected
	}
	t.Run("start", func(t *testing.T) {
		s, _, fake, _, path, _ := nodeService(t, "first", false, "first", "second")
		fake.setDown(serviceServer(0))
		selected := pin(t, s, fake, "first")
		stateCall(t, path, "connect", nil)
		state := waitState(t, path, "error")
		if err := <-selected; err != nil {
			t.Fatal(err)
		}
		if starts, _, _, _ := fake.counts(""); starts != 2 || state.NodeSelection != "pinned" {
			t.Fatalf("%d starts after the first node was pinned, state %+v", starts, state)
		}
	})
	t.Run("start, during the stop of a failed attempt", func(t *testing.T) {
		s, manager, fake, _, path, _ := nodeService(t, "first", false, "first", "second")
		manager.mu.Lock()
		for i := range manager.nodes {
			manager.nodes[i] = serviceWithRelay(manager.nodes[i])
		}
		manager.mu.Unlock()
		// The first node answers only through its relay; it is pinned while its failed direct attempt stops.
		selected := make(chan error, 1)
		fake.mu.Lock()
		fake.relay, fake.down = serviceRelay, []string{serviceServer(0)}
		fake.stopping = func() {
			_, err := s.Handle(context.Background(), "select", json.RawMessage(`{"node":"first"}`))
			selected <- err
		}
		fake.mu.Unlock()
		stateCall(t, path, "connect", nil)
		state := waitState(t, path, "connected")
		if err := <-selected; err != nil {
			t.Fatal(err)
		}
		last := fake.config(-1)
		if starts, _, restarts, _ := fake.counts(""); starts != 2 || restarts != 0 || !bytes.Contains(last, []byte(serviceServer(0))) ||
			!bytes.Contains(last, []byte(serviceRelay)) || state.SelectedNode != "first" || state.NodeSelection != "pinned" {
			t.Fatalf("%d starts, %d restarts, last %s, state %+v", starts, restarts, last, state)
		}
	})
	t.Run("failover name lookups", func(t *testing.T) {
		s, manager, fake, clock, path, latency := nodeService(t, "first", false, "first", "second", "third")
		// The second node's transport names its server, so the failover's direct pass looks it up.
		manager.mu.Lock()
		manager.nodes[1].Endpoints = []json.RawMessage{json.RawMessage(`{"id":"tcp","kind":"websocket","server":"second.example","password":"secret-ticket"}`)}
		manager.mu.Unlock()
		latency.mu.Lock()
		latency.names = map[string]string{"second.example": serviceServer(1)}
		latency.mu.Unlock()
		stateCall(t, path, "connect", nil)
		waitState(t, path, "connected")
		clock.pending(t)
		nudge(t, fake, clock, 0, true)
		selected := make(chan error, 1)
		latency.mu.Lock()
		latency.resolving = func() {
			_, err := s.Handle(context.Background(), "select", json.RawMessage(`{"node":"first"}`))
			selected <- err
		}
		latency.mu.Unlock()
		nudge(t, fake, clock, 45*time.Second, true)
		if err := <-selected; err != nil {
			t.Fatal(err)
		}
		if _, _, restarts, _ := fake.counts(""); restarts != 0 {
			t.Fatalf("%d restarts after the node in use was pinned", restarts)
		}
	})
	t.Run("failover", func(t *testing.T) {
		s, _, fake, clock, path, _ := nodeService(t, "first", false, "first", "second", "third")
		stateCall(t, path, "connect", nil)
		waitState(t, path, "connected")
		clock.pending(t)
		fake.setDown(serviceServer(1))
		nudge(t, fake, clock, 0, true)
		selected := pin(t, s, fake, "first")
		nudge(t, fake, clock, 45*time.Second, true)
		if err := <-selected; err != nil {
			t.Fatal(err)
		}
		if _, _, restarts, _ := fake.counts(""); restarts != 1 {
			t.Fatalf("%d restarts after the node in use was pinned", restarts)
		}
		if state := stateCall(t, path, "status", nil); state.SelectedNode != "first" || state.NodeSelection != "pinned" {
			t.Fatalf("state shows %q in %q selection", state.SelectedNode, state.NodeSelection)
		}
	})
}

func TestManagedConnectionTakesNoMeasurements(t *testing.T) {
	_, manager, fake, clock, path, latency := nodeService(t, "first", false, "first", "second")
	latency.set(0, 220*time.Millisecond)
	latency.set(1, 220*time.Millisecond)
	stateCall(t, path, "connect", nil)
	waitState(t, path, "connected")
	latency.set(1, 10*time.Millisecond)
	// Half an hour of checks: longer than the gateway's measurement interval and its six measurements in a row.
	for i := 0; i < 61; i++ {
		if i == 30 {
			// Catalog liveness alone does not disturb a working tunnel.
			online := false
			manager.mu.Lock()
			manager.nodes[0].Online = &online
			manager.mu.Unlock()
		}
		w := clock.pending(t)
		if w.duration != 30*time.Second {
			t.Fatalf("wait = %v", w.duration)
		}
		close(w.fire)
	}
	clock.pending(t)
	if _, _, restarts, _ := fake.counts(""); restarts != 0 || latency.count() != 2 {
		t.Fatalf("a live connection made %d measurements and %d restarts", latency.count()-2, restarts)
	}
	if state := stateCall(t, path, "status", nil); state.SelectedNode != "first" {
		t.Fatalf("selected %q", state.SelectedNode)
	}
}

// serviceRelay is the server of a relay endpoint, which reaches a node through another host.
const serviceRelay = "203.0.113.50"

func serviceWithRelay(node access.CatalogNode) access.CatalogNode {
	node.Endpoints = append(append([]json.RawMessage{}, node.Endpoints...), json.RawMessage(`{"id":"relay","kind":"vless_reality","server":"`+serviceRelay+`","password":"secret-ticket"}`))
	return node
}

// config is the i-th configuration the tunnel received, counted from the end when negative.
func (t *serviceTunnel) config(i int) []byte {
	t.mu.Lock()
	defer t.mu.Unlock()
	if i < 0 {
		i += len(t.configs)
	}
	if i < 0 || i >= len(t.configs) {
		return nil
	}
	return t.configs[i]
}

func TestManagedLatencyWinsOnlyOnDirectTransports(t *testing.T) {
	relayed := func(config []byte) bool { return bytes.Contains(config, []byte(serviceRelay)) }
	// run serves the nodes of ids, the first one saved, through a tunnel whose relay comes up.
	run := func(t *testing.T, ids ...string) (*Service, *serviceAccess, *serviceTunnel, *serviceClock, string, *serviceLatency) {
		s, manager, fake, clock, path, latency := nodeService(t, "first", false, ids...)
		fake.mu.Lock()
		fake.relay = serviceRelay
		fake.mu.Unlock()
		return s, manager, fake, clock, path, latency
	}
	t.Run("offline saved node", func(t *testing.T) {
		_, manager, fake, _, path, latency := run(t, "first", "second")
		online := false
		manager.mu.Lock()
		manager.nodes[0].Online = &online
		manager.nodes[1] = serviceWithRelay(manager.nodes[1])
		manager.mu.Unlock()
		latency.set(0, 220*time.Millisecond)
		latency.set(1, 50*time.Millisecond)
		stateCall(t, path, "connect", nil)
		state := waitState(t, path, "connected")
		// The live node comes up on its direct transports.
		if starts, _, _, second := fake.counts(serviceServer(1)); starts != 1 || !second || relayed(fake.config(0)) || state.SelectedNode != "second" || latency.count() != 1 {
			t.Fatalf("offline saved node: %d starts, live node %v, relay %v, selected %q, measurements %d", starts, second, relayed(fake.config(0)), state.SelectedNode, latency.count())
		}
	})
	t.Run("start", func(t *testing.T) {
		s, manager, fake, clock, path, latency := run(t, "first", "second")
		manager.mu.Lock()
		manager.nodes[0] = serviceWithRelay(manager.nodes[0])
		manager.nodes[1] = serviceWithRelay(manager.nodes[1])
		manager.mu.Unlock()
		latency.set(0, 220*time.Millisecond)
		latency.set(1, 50*time.Millisecond)
		// The second node's own server does not answer, but its relay would; the saved node comes up next, on its
		// direct transports too.
		fake.setDown(serviceServer(1))
		stateCall(t, path, "connect", nil)
		state := waitState(t, path, "connected")
		clock.pending(t)
		second, first := fake.config(0), fake.config(1)
		if starts, _, _, _ := fake.counts(""); starts != 2 || !bytes.Contains(second, []byte(serviceServer(1))) || relayed(second) ||
			!bytes.Contains(first, []byte(serviceServer(0))) || relayed(first) || state.SelectedNode != "first" {
			t.Fatalf("start: %d starts, relay in the second node's %v, state shows %q", starts, relayed(second), state.SelectedNode)
		}
		if !s.penalties.Paused("second", clock.Now()) {
			t.Fatalf("pauses = %+v", s.penalties)
		}
	})
	t.Run("won", func(t *testing.T) {
		_, manager, fake, clock, path, latency := run(t, "first", "second")
		manager.mu.Lock()
		manager.nodes[1] = serviceWithRelay(manager.nodes[1])
		manager.mu.Unlock()
		latency.set(0, 220*time.Millisecond)
		latency.set(1, 50*time.Millisecond)
		stateCall(t, path, "connect", nil)
		if state := waitState(t, path, "connected"); state.SelectedNode != "second" {
			t.Fatalf("connected to %q", state.SelectedNode)
		}
		// The catalog's checks keep the direct transports: no restart only to bring the relay back.
		for i := 0; i < 2; i++ {
			close(clock.pending(t).fire)
		}
		clock.pending(t)
		if _, _, restarts, _ := fake.counts(""); restarts != 0 || relayed(fake.config(-1)) {
			t.Fatalf("%d restarts, relay %v", restarts, relayed(fake.config(-1)))
		}
		// A normal configuration change restarts with the full catalog version, including the relay.
		manager.mu.Lock()
		updated := *manager.nodes[1].Profile
		updated.Port++
		manager.nodes[1].Profile = &updated
		manager.mu.Unlock()
		nudge(t, fake, clock, 0, false)
		if _, _, restarts, second := fake.counts(serviceServer(1)); restarts != 1 || !second || !relayed(fake.config(-1)) {
			t.Fatalf("renewal: %d restarts, second %v, relay %v", restarts, second, relayed(fake.config(-1)))
		}
	})
	t.Run("relay and CDN only", func(t *testing.T) {
		_, manager, fake, _, path, latency := run(t, "first", "second")
		manager.mu.Lock()
		manager.nodes[1].Endpoints = []json.RawMessage{json.RawMessage(`{"id":"relay","kind":"vless_reality","server":"` + serviceRelay + `","password":"secret-ticket"}`),
			json.RawMessage(`{"id":"cdn","kind":"vless_xhttp_cdn","server":"` + serviceServer(1) + `","password":"secret-ticket"}`)}
		manager.mu.Unlock()
		latency.set(0, 220*time.Millisecond)
		latency.set(1, 50*time.Millisecond)
		stateCall(t, path, "connect", nil)
		state := waitState(t, path, "connected")
		if starts, _, _, first := fake.counts(serviceServer(0)); starts != 1 || !first || state.SelectedNode != "first" {
			t.Fatalf("a node without direct transports won: %d starts, first %v, state shows %q", starts, first, state.SelectedNode)
		}
	})
	t.Run("failover", func(t *testing.T) {
		_, manager, fake, clock, path, _ := run(t, "first", "second")
		manager.mu.Lock()
		manager.nodes[1] = serviceWithRelay(manager.nodes[1])
		manager.mu.Unlock()
		stateCall(t, path, "connect", nil)
		waitState(t, path, "connected")
		clock.pending(t)
		// The only other node goes on its direct transports first, although the core would prefer its relay.
		if err := manager.store.SaveEndpointPreferences(map[string]string{"second/other": "relay"}); err != nil {
			t.Fatal(err)
		}
		nudge(t, fake, clock, 0, true)
		nudge(t, fake, clock, 45*time.Second, true)
		if _, _, restarts, second := fake.counts(serviceServer(1)); restarts != 1 || !second || relayed(fake.config(1)) || !bytes.Contains(fake.config(1), []byte(`"preferred_endpoint":"relay"`)) {
			t.Fatalf("the failover gave the second node %s in %d restarts", fake.config(1), restarts)
		}
	})
}

// A direct transport of any node is better than a relay: the service tries every node on its direct transports
// before any on its full set.
func TestManagedDirectTransportsFirst(t *testing.T) {
	relayed := func(config []byte) bool { return bytes.Contains(config, []byte(serviceRelay)) }
	// run offers the nodes of ids, each with a relay that comes up, the first one saved, pinned if asked.
	run := func(t *testing.T, pinned bool, ids ...string) (*Service, *serviceTunnel, *serviceClock, string, *serviceLatency) {
		s, manager, fake, clock, path, latency := nodeService(t, "first", pinned, ids...)
		manager.mu.Lock()
		for i := range manager.nodes {
			manager.nodes[i] = serviceWithRelay(manager.nodes[i])
		}
		manager.mu.Unlock()
		fake.mu.Lock()
		fake.relay = serviceRelay
		fake.mu.Unlock()
		return s, fake, clock, path, latency
	}
	down := func(fake *serviceTunnel, indexes ...int) {
		servers := []string{}
		for _, i := range indexes {
			servers = append(servers, serviceServer(i))
		}
		fake.setDown(servers...)
	}
	// connect connects and reports the state once the monitor waits.
	connect := func(t *testing.T, path string, clock *serviceClock) State {
		stateCall(t, path, "connect", nil)
		state := waitState(t, path, "connected")
		clock.pending(t)
		return state
	}
	// configs lists the configurations from the i-th one on: the index of the node's server, or -1, and whether
	// it offers the relay.
	type config struct {
		node  int
		relay bool
	}
	configs := func(fake *serviceTunnel, from int) []config {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		result := []config{}
		for _, value := range fake.configs[from:] {
			next := config{node: -1, relay: relayed(value)}
			for i := 0; i < 3; i++ {
				if bytes.Contains(value, []byte(serviceServer(i))) {
					next.node = i
					break
				}
			}
			result = append(result, next)
		}
		return result
	}
	t.Run("saved node only through a relay", func(t *testing.T) {
		s, fake, clock, path, _ := run(t, false, "first", "second", "third")
		down(fake, 0)
		state := connect(t, path, clock)
		if got := configs(fake, 0); !reflect.DeepEqual(got, []config{{0, false}, {1, false}}) || state.SelectedNode != "second" ||
			s.penalties.Paused("first", clock.Now()) {
			t.Fatalf("configs %v, selected %q, pauses %+v", got, state.SelectedNode, s.penalties)
		}
		checkSaved(t, s.store, "second", false)
	})
	t.Run("no direct transport anywhere", func(t *testing.T) {
		_, fake, clock, path, latency := run(t, false, "first", "second", "third")
		down(fake, 0, 1, 2)
		began := clock.Now()
		state := connect(t, path, clock)
		want := []config{{0, false}, {1, false}, {2, false}, {0, true}}
		if got := configs(fake, 0); !reflect.DeepEqual(got, want) || state.SelectedNode != "first" || latency.count() != 3 {
			t.Fatalf("configs %v, selected %q, %d measurements", got, state.SelectedNode, latency.count())
		}
		// A check of the healthy tunnel on the relay keeps the skip: for 30 minutes the next connections skip
		// the direct pass and the measurements.
		nudge(t, fake, clock, 0, false)
		stateCall(t, path, "disconnect", nil)
		clock.mu.Lock()
		clock.now = began.Add(29 * time.Minute)
		clock.mu.Unlock()
		connect(t, path, clock)
		if got := configs(fake, 4); !reflect.DeepEqual(got, []config{{0, true}}) || latency.count() != 3 {
			t.Fatalf("within 30 minutes: configs %v, %d measurements", got, latency.count())
		}
		// Then they try the direct transports again.
		stateCall(t, path, "disconnect", nil)
		clock.mu.Lock()
		clock.now = began.Add(30 * time.Minute)
		clock.mu.Unlock()
		connect(t, path, clock)
		if got := configs(fake, 5); !reflect.DeepEqual(got, want) {
			t.Fatalf("after 30 minutes: configs %v", got)
		}
	})
	t.Run("the skip ends on a direct transport", func(t *testing.T) {
		_, fake, clock, path, _ := run(t, false, "first", "second", "third")
		down(fake, 0, 1, 2)
		connect(t, path, clock)
		// The core finds the first node's direct transport again.
		down(fake)
		fake.use("tcp")
		nudge(t, fake, clock, 0, false)
		stateCall(t, path, "disconnect", nil)
		connect(t, path, clock)
		if got := configs(fake, 4); !reflect.DeepEqual(got, []config{{0, false}}) {
			t.Fatalf("after a direct transport: configs %v", got)
		}
	})
	t.Run("the skip ends on a direct start", func(t *testing.T) {
		_, fake, clock, path, _ := run(t, false, "first", "second", "third")
		down(fake, 0, 1, 2)
		connect(t, path, clock)
		// The next connection skips the direct pass, but its full set comes up on the direct transport.
		stateCall(t, path, "disconnect", nil)
		down(fake)
		connect(t, path, clock)
		// The one after it, without a check in between, tries the direct transports again.
		stateCall(t, path, "disconnect", nil)
		connect(t, path, clock)
		if got := configs(fake, 4); !reflect.DeepEqual(got, []config{{0, true}, {0, false}}) {
			t.Fatalf("after a direct start: configs %v", got)
		}
	})
	t.Run("latency winner without direct transports", func(t *testing.T) {
		s, fake, clock, path, latency := run(t, false, "first", "second")
		latency.set(0, 220*time.Millisecond)
		latency.set(1, 50*time.Millisecond)
		down(fake, 0, 1)
		state := connect(t, path, clock)
		if got := configs(fake, 0); !reflect.DeepEqual(got, []config{{1, false}, {0, false}, {0, true}}) || state.SelectedNode != "first" ||
			!s.penalties.Paused("second", clock.Now()) || s.penalties.Paused("first", clock.Now()) {
			t.Fatalf("configs %v, selected %q, pauses %+v", got, state.SelectedNode, s.penalties)
		}
		if !s.penalties.Paused("second", clock.Now().Add(10*time.Minute-time.Nanosecond)) ||
			s.penalties.Paused("second", clock.Now().Add(10*time.Minute)) {
			t.Fatalf("winner's pause must last exactly ten minutes: %+v", s.penalties["second"])
		}
	})
	t.Run("failover", func(t *testing.T) {
		for _, c := range []struct {
			name   string
			cached bool
			after  time.Duration
		}{{"fresh catalog", false, 45 * time.Second}, {"saved catalog", true, 3 * time.Minute}} {
			t.Run(c.name, func(t *testing.T) {
				s, fake, clock, path, _ := run(t, false, "first", "second", "third")
				connect(t, path, clock)
				down(fake, 1, 2)
				manager := s.access.(*serviceAccess)
				manager.mu.Lock()
				manager.cached = c.cached
				manager.mu.Unlock()
				nudge(t, fake, clock, 0, true)
				w := nudge(t, fake, clock, c.after-time.Second, true)
				if _, _, restarts, _ := fake.counts(""); restarts != 0 || w.duration != time.Second {
					t.Fatalf("a second before the threshold: %d restarts, wait %v", restarts, w.duration)
				}
				close(w.fire)
				clock.pending(t)
				want := []config{{1, false}, {2, false}, {1, true}}
				if got := configs(fake, 1); !reflect.DeepEqual(got, want) || s.penalties.Paused("second", clock.Now()) || s.penalties.Paused("third", clock.Now()) {
					t.Fatalf("failover: configs %v, pauses %+v", got, s.penalties)
				}
				if state := stateCall(t, path, "status", nil); state.SelectedNode != "second" {
					t.Fatalf("selected %q", state.SelectedNode)
				}
			})
		}
	})
	t.Run("recovered during the failover's direct attempt", func(t *testing.T) {
		_, fake, clock, path, _ := run(t, false, "first", "second")
		connect(t, path, clock)
		// The second node answers only through its relay; the tunnel recovers during its failed direct attempt.
		down(fake, 1)
		nudge(t, fake, clock, 0, true)
		fake.mu.Lock()
		fake.during = func() { fake.mu.Lock(); fake.reconnecting = false; fake.mu.Unlock() }
		fake.mu.Unlock()
		nudge(t, fake, clock, 45*time.Second, true)
		if got := configs(fake, 1); !reflect.DeepEqual(got, []config{{1, false}}) {
			t.Fatalf("a recovered tunnel moved on its full set: configs %v", got)
		}
		if state := stateCall(t, path, "status", nil); state.SelectedNode != "first" {
			t.Fatalf("selected %q", state.SelectedNode)
		}
	})
	t.Run("a failover remembers closed direct transports", func(t *testing.T) {
		_, fake, clock, path, _ := run(t, false, "first", "second", "third")
		connect(t, path, clock)
		// The direct transports of every node close; the failover comes up only on the second node's relay.
		down(fake, 0, 1, 2)
		nudge(t, fake, clock, 0, true)
		nudge(t, fake, clock, 45*time.Second, true)
		if got := configs(fake, 1); !reflect.DeepEqual(got, []config{{1, false}, {2, false}, {1, true}}) {
			t.Fatalf("first failover: configs %v", got)
		}
		// The next failover skips the direct pass. The direct transports are back, so its full set comes up on one.
		down(fake)
		nudge(t, fake, clock, 0, true)
		nudge(t, fake, clock, 45*time.Second, true)
		if got := configs(fake, 4); !reflect.DeepEqual(got, []config{{2, true}}) {
			t.Fatalf("next failover: configs %v", got)
		}
		// That ends the skip at once: the failover after an immediate reconnect, with no healthy check between,
		// starts with the direct transports.
		nudge(t, fake, clock, 0, true)
		nudge(t, fake, clock, 45*time.Second, true)
		if got := configs(fake, 5); !reflect.DeepEqual(got, []config{{0, false}}) {
			t.Fatalf("failover after a direct transport: configs %v", got)
		}
	})
	for _, c := range []struct {
		name       string
		pinned     bool
		selectNode string
		want       []config
		selected   string
	}{
		{"pin latency winner during configuration", false, "second", []config{{1, true}}, "second"},
		{"change pin during configuration", true, "second", []config{{1, true}}, "second"},
		{"unpin during configuration", true, "", []config{{0, false}, {1, false}}, "second"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, fake, clock, path, latency := run(t, c.pinned, "first", "second")
			if !c.pinned {
				latency.set(0, 220*time.Millisecond)
				latency.set(1, 50*time.Millisecond)
			}
			down(fake, 0)
			preferences := testutil.HookRead(t, filepath.Join(s.store.Directory(), "endpoint-preferences.json"))
			selected := make(chan error, 1)
			preferences.Arm(func() {
				_, err := s.Handle(context.Background(), "select", json.RawMessage(`{"node":"`+c.selectNode+`"}`))
				selected <- err
			})
			state := connect(t, path, clock)
			if err := <-selected; err != nil {
				t.Fatal(err)
			}
			if got := configs(fake, 0); !preferences.Read() || !reflect.DeepEqual(got, c.want) || state.SelectedNode != c.selected {
				t.Fatalf("pin changed in configuration: read %v, configs %v, state %+v", preferences.Read(), got, state)
			}
		})
	}
	t.Run("direct-only failure does not pause an ordinary node", func(t *testing.T) {
		s, fake, clock, path, _ := run(t, false, "first", "second", "third")
		manager := s.access.(*serviceAccess)
		manager.mu.Lock()
		for i := range manager.nodes {
			manager.nodes[i].Endpoints = manager.nodes[i].Endpoints[:1]
		}
		manager.mu.Unlock()
		preferences := testutil.HookRead(t, filepath.Join(s.store.Directory(), "endpoint-preferences.json"))
		preferences.Arm(func() { down(fake, 0) })
		state := connect(t, path, clock)
		if got := configs(fake, 0); !preferences.Read() || !reflect.DeepEqual(got, []config{{0, false}, {1, false}}) ||
			state.SelectedNode != "second" || s.penalties.Paused("first", clock.Now()) {
			t.Fatalf("ordinary direct failure: configs %v, state %+v, pauses %+v", got, state, s.penalties)
		}
		down(fake)
		nudge(t, fake, clock, 0, true)
		nudge(t, fake, clock, 45*time.Second, true)
		if got := configs(fake, 2); !reflect.DeepEqual(got, []config{{0, false}}) {
			t.Fatalf("recovered first node must precede third: configs %v", got)
		}
	})
	t.Run("renewal ends the skip before an immediate reconnect", func(t *testing.T) {
		s, fake, clock, path, _ := run(t, false, "first", "second", "third")
		down(fake, 0, 1, 2)
		connect(t, path, clock)
		manager := s.access.(*serviceAccess)
		manager.mu.Lock()
		updated := *manager.nodes[0].Profile
		updated.Port++
		manager.nodes[0].Profile = &updated
		manager.mu.Unlock()
		preferences := testutil.HookRead(t, filepath.Join(s.store.Directory(), "endpoint-preferences.json"))
		// Recover inside the renewal's configuration read, after the monitor checked the old relay.
		preferences.Arm(func() { down(fake) })
		nudge(t, fake, clock, 0, false)
		if got := configs(fake, 4); !preferences.Read() || !reflect.DeepEqual(got, []config{{0, true}}) {
			t.Fatalf("renewal: read %v, configs %v", preferences.Read(), got)
		}
		nudge(t, fake, clock, 0, true)
		nudge(t, fake, clock, 45*time.Second, true)
		if got := configs(fake, 5); !reflect.DeepEqual(got, []config{{1, false}}) {
			t.Fatalf("immediate failover after direct renewal: configs %v", got)
		}
	})
	for _, failover := range []bool{false, true} {
		name := "start"
		if failover {
			name = "failover"
		}
		t.Run("full pass failure pauses the target/"+name, func(t *testing.T) {
			s, fake, clock, path, _ := run(t, false, "first", "second", "third")
			from, target, selected := 0, "first", "second"
			attempts := 3
			want := []config{{0, false}, {1, false}, {2, false}, {0, true}, {1, true}}
			if failover {
				connect(t, path, clock)
				from, target, selected, attempts = 1, "second", "third", 2
				want = []config{{1, false}, {2, false}, {1, true}, {2, true}}
			}
			down(fake, 0, 1, 2)
			// Fail the first full attempt only, then let the next node's relay answer.
			var during func()
			during = func() {
				fake.mu.Lock()
				defer fake.mu.Unlock()
				attempts--
				if attempts == 0 {
					fake.failure = errors.New("full set is down")
				}
				if attempts < 0 {
					fake.failure = nil
				} else {
					fake.during = during
				}
			}
			fake.mu.Lock()
			fake.during = during
			fake.mu.Unlock()
			if failover {
				nudge(t, fake, clock, 0, true)
				nudge(t, fake, clock, 45*time.Second, true)
			} else {
				connect(t, path, clock)
			}
			state := stateCall(t, path, "status", nil)
			if got := configs(fake, from); !reflect.DeepEqual(got, want) || state.SelectedNode != selected || !s.penalties.Paused(target, clock.Now()) {
				t.Fatalf("full failure: configs %v, selected %q, pauses %+v", got, state.SelectedNode, s.penalties)
			}
		})
	}
	t.Run("pinned", func(t *testing.T) {
		_, fake, clock, path, _ := run(t, true, "first", "second")
		down(fake, 0)
		connect(t, path, clock)
		if got := configs(fake, 0); !reflect.DeepEqual(got, []config{{0, true}}) {
			t.Fatalf("a pinned node: configs %v", got)
		}
	})
	t.Run("single node", func(t *testing.T) {
		_, fake, clock, path, _ := run(t, false, "first")
		down(fake, 0)
		connect(t, path, clock)
		if got := configs(fake, 0); !reflect.DeepEqual(got, []config{{0, true}}) {
			t.Fatalf("a single node: configs %v", got)
		}
	})
}
