package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"wayveil/linux/internal/access"
	"wayveil/linux/internal/daemon"
	"wayveil/linux/internal/nodechoice"
	"wayveil/linux/internal/profile"
	"wayveil/linux/internal/testutil"
	"wayveil/linux/internal/tunnel"
)

type gatewayAccess struct {
	mu     sync.Mutex
	store  *access.Store
	nodes  []access.CatalogNode
	err    error
	cached bool
	calls  int
	saves  []string
	// saveErrors fails that many saves; during runs inside each catalog request, as a slow controller does.
	saveErrors int
	during     func()
}

// Candidates lists the nodes in the order given, with the saved node and its pin read from the store.
func (a *gatewayAccess) Candidates(context.Context) (access.Candidates, error) {
	a.mu.Lock()
	during := a.during
	a.mu.Unlock()
	if during != nil {
		during()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls++
	if a.err != nil {
		return access.Candidates{}, a.err
	}
	found := access.Candidates{Nodes: append([]access.CatalogNode{}, a.nodes...), Cached: a.cached}
	if a.store != nil {
		if saved, _ := a.store.ReadAccess(); saved != nil {
			found.Node, found.Pinned = saved.Node, saved.Pinned
		}
	}
	return found, nil
}
func (a *gatewayAccess) SaveCurrent(id string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.saves = append(a.saves, id)
	if a.saveErrors > 0 {
		a.saveErrors--
		return access.Failure{Code: "network_error"}
	}
	saved, err := a.store.ReadAccess()
	if err != nil || saved == nil || saved.Pinned {
		return err
	}
	return a.store.SaveAccess(saved.Current(id))
}
func (a *gatewayAccess) Snapshot() access.State {
	a.mu.Lock()
	defer a.mu.Unlock()
	code := ""
	if a.err != nil {
		code = daemon.ErrorCode(a.err)
	} else if a.cached {
		code = "network_error"
	}
	return access.State{Error: code}
}
func (a *gatewayAccess) set(node access.CatalogNode, err error) {
	a.mu.Lock()
	a.nodes, a.err = []access.CatalogNode{node}, err
	a.mu.Unlock()
}

type gatewayTunnel struct {
	mu                                sync.Mutex
	endpoint                          string
	reconnecting                      bool
	starts, stops, restarts, attempts int
	refreshes                         int
	startErrors, restartErrors        int
	refreshErrors                     int
	restartFailure                    error
	changes                           chan struct{}
	failures                          chan error
	startEntered, startRelease        chan struct{}
	restartEntered, restartRelease    chan struct{}
	configs                           [][]byte
	report                            json.RawMessage
	// down lists node servers whose tunnels do not come up, unless the configuration also offers the relay server,
	// whose endpoint R then becomes the active one; now times the last reconnect that change starts.
	down  []string
	relay string
	now   func() time.Time
	since time.Time
	// refreshing runs once inside the next Refresh, as a refresh that waits for the core, and restarting once inside
	// the next Restart.
	refreshing, restarting func()
	// traffic is the count of bytes the tunnel carried, half each way.
	traffic uint64
}

func newGatewayTunnel() *gatewayTunnel {
	return &gatewayTunnel{changes: make(chan struct{}, 8), failures: make(chan error, 1)}
}
func (f *gatewayTunnel) Start(ctx context.Context, config []byte) error {
	if f.startEntered != nil {
		f.startEntered <- struct{}{}
		select {
		case <-f.startRelease:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts++
	f.configs = append(f.configs, append([]byte{}, config...))
	if f.startErrors > 0 {
		f.startErrors--
		return errors.New("handshake failed with a secret")
	}
	if f.isDown(config) {
		return errors.New("node is down")
	}
	f.endpoint = "A"
	if f.ownDown(config) {
		f.endpoint = "R"
	}
	return nil
}
func (f *gatewayTunnel) isDown(config []byte) bool {
	if f.relay != "" && strings.Contains(string(config), `"server":"`+f.relay+`"`) {
		return false
	}
	return f.ownDown(config)
}

// ownDown reports a configuration whose node servers do not answer, whatever its relay does.
func (f *gatewayTunnel) ownDown(config []byte) bool {
	for _, server := range f.down {
		if strings.Contains(string(config), `"server":"`+server+`"`) {
			return true
		}
	}
	return false
}
func (f *gatewayTunnel) Stop(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stops++
	f.endpoint = ""
	return nil
}
func (f *gatewayTunnel) Restart(ctx context.Context, config []byte) error {
	f.mu.Lock()
	restarting := f.restarting
	f.restarting = nil
	f.mu.Unlock()
	if restarting != nil {
		restarting()
	}
	if f.restartEntered != nil {
		f.restartEntered <- struct{}{}
		select {
		case <-f.restartRelease:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.restarts++
	f.configs = append(f.configs, append([]byte{}, config...))
	if f.restartFailure != nil {
		f.endpoint = ""
		return f.restartFailure
	}
	if f.restartErrors > 0 {
		f.restartErrors--
		return errors.New("replacement check failed with a secret")
	}
	if f.isDown(config) {
		return errors.New("replacement node is down")
	}
	f.endpoint, f.reconnecting = "A", false
	if strings.Contains(string(config), `"id":"C"`) {
		f.endpoint = "C"
	}
	if f.ownDown(config) {
		f.endpoint = "R"
	}
	return nil
}
func (f *gatewayTunnel) Refresh(ctx context.Context, config []byte) error {
	f.mu.Lock()
	refreshing := f.refreshing
	f.refreshing = nil
	f.mu.Unlock()
	if refreshing != nil {
		refreshing()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	f.refreshes++
	f.configs = append(f.configs, append([]byte{}, config...))
	if f.refreshErrors > 0 {
		f.refreshErrors--
		return errors.New("refresh failed with a secret")
	}
	return nil
}
func (f *gatewayTunnel) Stats() tunnel.Stats {
	f.mu.Lock()
	defer f.mu.Unlock()
	// The counters outlast a reconnect, as in the real tunnel.
	stats := tunnel.Stats{TX: f.traffic / 2, RX: f.traffic - f.traffic/2}
	if f.endpoint != "" {
		id := f.endpoint
		stats.ActiveEndpoint = &id
	}
	return stats
}
func (f *gatewayTunnel) Reconnecting() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.reconnecting }
func (f *gatewayTunnel) LastReconnect() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.since
}
func (f *gatewayTunnel) Failures() <-chan error   { return f.failures }
func (f *gatewayTunnel) Changes() <-chan struct{} { return f.changes }
func (f *gatewayTunnel) NetworkKey() string       { return "gateway" }
func (f *gatewayTunnel) LastStartReport() json.RawMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.report) > 0 {
		return append(json.RawMessage{}, f.report...)
	}
	return json.RawMessage(`[{"id":"A","kind":"hysteria2","stage":"handshake","ms":10}]`)
}
func (f *gatewayTunnel) TryUDP(context.Context, string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attempts++
	// A tunnel on the relay stays there: the node's own server does not answer.
	if f.endpoint == "R" {
		return false, nil
	}
	f.endpoint = "A"
	return true, nil
}
func (f *gatewayTunnel) change(endpoint string, reconnecting bool) {
	f.mu.Lock()
	if reconnecting && !f.reconnecting && f.now != nil {
		f.since = f.now()
	}
	f.endpoint, f.reconnecting = endpoint, reconnecting
	f.mu.Unlock()
	f.changes <- struct{}{}
}

type gatewayWait struct {
	duration time.Duration
	fire     chan struct{}
	ctx      context.Context
}
type gatewayClock struct {
	mu    sync.Mutex
	now   time.Time
	waits chan gatewayWait
}

func newGatewayClock() *gatewayClock {
	return &gatewayClock{now: time.Unix(2_000_000_000, 0), waits: make(chan gatewayWait, 16)}
}
func (c *gatewayClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *gatewayClock) Wait(ctx context.Context, d time.Duration) error {
	w := gatewayWait{duration: d, fire: make(chan struct{}), ctx: ctx}
	select {
	case c.waits <- w:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-w.fire:
		c.mu.Lock()
		c.now = c.now.Add(d)
		c.mu.Unlock()
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (c *gatewayClock) next(t *testing.T) gatewayWait {
	t.Helper()
	for {
		select {
		case w := <-c.waits:
			if w.ctx.Err() == nil {
				return w
			}
		case <-time.After(3 * time.Second):
			t.Fatal("gateway did not wait")
			return gatewayWait{}
		}
	}
}

// plannedTunnel reports the core's endpoint history and one planned move.
type plannedTunnel struct {
	*gatewayTunnel
	history string
	reason  string
}

func (p *plannedTunnel) EndpointHistory() json.RawMessage { return json.RawMessage(p.history) }
func (p *plannedTunnel) TakeSwitchReason() string {
	reason := p.reason
	p.reason = ""
	return reason
}

func TestStatusShowsEndpointHistoryAndPlannedMoves(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.json")
	status, err := newStatus(path, "test", 30*time.Minute, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	fake := &plannedTunnel{gatewayTunnel: newGatewayTunnel(), history: "[]"}
	read := func() (State, map[string]json.RawMessage) {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var state State
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &state) != nil || json.Unmarshal(raw, &fields) != nil {
			t.Fatalf("status file: %s", raw)
		}
		return state, fields
	}
	fake.endpoint = "B"
	if err = observe(status, fake, nil, daemon.ManagedConnection{}, "connect"); err != nil {
		t.Fatal(err)
	}
	if _, fields := read(); fields["endpoint_history"] != nil {
		t.Fatalf("an empty history must be left out: %s", fields["endpoint_history"])
	}
	// A planned move replaces only the reconnect reason and is reported once.
	history := `[{"id":"B","penalty_until":1794932000,"strikes":2,"start_failed_at":0}]`
	fake.endpoint, fake.history, fake.reason = "A", history, "better"
	if err = observe(status, fake, nil, daemon.ManagedConnection{}, "reconnect"); err != nil {
		t.Fatal(err)
	}
	state, _ := read()
	if string(state.EndpointHistory) != history || len(state.Transitions) != 2 || state.Transitions[1].Reason != "better" || state.Transitions[1].To.ID != "A" {
		t.Fatalf("after a planned move: history=%s transitions=%+v", state.EndpointHistory, state.Transitions)
	}
	fake.endpoint, fake.reason = "B", "better"
	if err = observe(status, fake, nil, daemon.ManagedConnection{}, "udp_retry"); err != nil {
		t.Fatal(err)
	}
	fake.endpoint = "A"
	if err = observe(status, fake, nil, daemon.ManagedConnection{}, "reconnect"); err != nil {
		t.Fatal(err)
	}
	state, _ = read()
	// A planned move reported with another reason is dropped, not kept for a later reconnect.
	if len(state.Transitions) != 4 || state.Transitions[2].Reason != "udp_retry" || state.Transitions[3].Reason != "reconnect" {
		t.Fatalf("reasons after other moves: %+v", state.Transitions)
	}
}

func gatewayNode() access.CatalogNode {
	return access.CatalogNode{ID: "node", Profile: &profile.Profile{Name: "Node", Server: "192.0.2.10", Port: 443, Password: "secret-ticket"}, ExpiresAt: 2_000_010_000, Endpoints: []json.RawMessage{json.RawMessage(`{"id":"A","kind":"hysteria2","server":"192.0.2.10"}`), json.RawMessage(`{"id":"B","kind":"vless_reality","server":"192.0.2.11","uuid":"secret-uuid"}`)}}
}

// gatewayNodes returns ready nodes that differ in ID and server; gatewayServer gives the server of the i-th node.
func gatewayNodes(ids ...string) []access.CatalogNode {
	nodes := []access.CatalogNode{}
	for i, id := range ids {
		node := gatewayNode()
		server := gatewayServer(i)
		p := *node.Profile
		p.Server = server
		node.ID, node.Profile = id, &p
		node.Endpoints = []json.RawMessage{json.RawMessage(`{"id":"A","kind":"hysteria2","server":"` + server + `"}`),
			json.RawMessage(`{"id":"B","kind":"vless_reality","server":"` + server + `","uuid":"secret-uuid"}`)}
		nodes = append(nodes, node)
	}
	return nodes
}
func gatewayServer(i int) string { return fmt.Sprintf("198.51.100.%d", 10+i) }
func gatewaySaveAccess(t *testing.T, store *access.Store, node string, pinned bool) {
	t.Helper()
	if err := store.SaveAccess(access.DeviceAccess{Installation: "installation", Token: "secret-token", Device: "device", Node: node, Pinned: pinned}); err != nil {
		t.Fatal(err)
	}
}
func gatewaySetClock(clock *gatewayClock, now time.Time) {
	clock.mu.Lock()
	clock.now = now
	clock.mu.Unlock()
}
func gatewayCounts(tun *gatewayTunnel) (starts, stops, restarts int) {
	tun.mu.Lock()
	defer tun.mu.Unlock()
	return tun.starts, tun.stops, tun.restarts
}
func gatewayOptions(t *testing.T) (Options, *gatewayAccess, *gatewayTunnel, *gatewayClock) {
	t.Helper()
	store := access.NewStore(filepath.Join(t.TempDir(), "state"))
	if err := store.SaveAccess(access.DeviceAccess{Installation: "installation", Token: "secret-token", Device: "device", Node: "node"}); err != nil {
		t.Fatal(err)
	}
	manager := &gatewayAccess{store: store, nodes: []access.CatalogNode{gatewayNode()}}
	tun := newGatewayTunnel()
	clock := newGatewayClock()
	tun.now = clock.Now
	return Options{Store: store, Access: manager, Tunnel: tun, StatusPath: filepath.Join(t.TempDir(), "status.json"), Version: "test", Now: clock.Now, Wait: clock.Wait}, manager, tun, clock
}
func gatewayState(t *testing.T, path string, want func(State) bool) State {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var state State
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(path)
		if err == nil && json.Unmarshal(data, &state) == nil && want(state) {
			return state
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("gateway state did not match: %+v", state)
	return state
}
func runGateway(t *testing.T, options Options) (context.CancelFunc, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, options) }()
	t.Cleanup(cancel)
	return cancel, done
}
func awaitGateway(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("gateway did not stop within 5 seconds")
		return nil
	}
}

func TestGatewayPhasesRecoveryAndRenewal(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr := os.Stderr
	os.Stderr = writer
	defer func() { os.Stderr = stderr; _ = writer.Close(); _ = reader.Close() }()
	options, manager, tun, clock := gatewayOptions(t)
	options.UDPRetry = 30 * time.Second
	tun.startEntered, tun.startRelease = make(chan struct{}, 1), make(chan struct{})
	tun.restartEntered, tun.restartRelease = make(chan struct{}, 1), make(chan struct{})
	var ready atomic.Int32
	options.Notify = func() error { ready.Add(1); return nil }
	cancel, done := runGateway(t, options)
	<-tun.startEntered
	gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connecting" })
	close(tun.startRelease)
	state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
	if state.Endpoint == nil || state.Endpoint.ID != "A" || len(state.Transitions) != 1 || state.Transitions[0].Reason != "connect" {
		t.Fatalf("first connection = %+v", state)
	}
	pending := clock.next(t)
	tun.change("", true)
	state = gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "reconnecting" })
	if state.Endpoint != nil || state.EndpointSince != nil || state.ConnectedAt != nil {
		t.Fatalf("inactive transport retained timestamps: %+v", state)
	}
	tun.change("B", false)
	state = gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" && s.Endpoint != nil && s.Endpoint.ID == "B" })
	if len(state.Transitions) != 2 || state.Transitions[1].Reason != "reconnect" {
		t.Fatalf("reconnect transitions = %+v", state.Transitions)
	}
	manager.set(gatewayNode(), access.Failure{Code: "network_error"})
	close(pending.fire)
	pending = clock.next(t)
	state = gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
	if state.Endpoint == nil || state.Endpoint.ID != "A" || state.Transitions[len(state.Transitions)-1].Reason != "udp_retry" {
		t.Fatalf("UDP return transition = %+v", state)
	}
	tun.mu.Lock()
	starts, stops := tun.starts, tun.stops
	tun.mu.Unlock()
	if starts != 1 || stops != 0 {
		t.Fatalf("controller outage recreated tunnel: starts=%d stops=%d", starts, stops)
	}
	replacement := gatewayNode()
	replacement.Endpoints = append(replacement.Endpoints, json.RawMessage(`{"id":"C","kind":"hysteria2","server":"192.0.2.12"}`))
	replacement.ExpiresAt = clock.Now().Add(240 * time.Second).Unix()
	manager.set(replacement, nil)
	close(pending.fire)
	<-tun.restartEntered
	gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "reconnecting" })
	close(tun.restartRelease)
	state = gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" && s.Endpoint != nil && s.Endpoint.ID == "C" })
	if state.Transitions[len(state.Transitions)-1].Reason != "restart" {
		t.Fatalf("replacement transition = %+v", state.Transitions)
	}
	pending = clock.next(t)
	renewed := replacement
	renewedProfile := *replacement.Profile
	renewedProfile.Password = "renewed-secret-ticket"
	renewed.Profile = &renewedProfile
	renewed.Endpoints = append([]json.RawMessage{}, replacement.Endpoints...)
	renewed.Endpoints[0] = json.RawMessage(`{"id":"A","kind":"hysteria2","server":"192.0.2.10","password":"renewed-endpoint-ticket"}`)
	renewed.ExpiresAt = clock.Now().Add(time.Hour).Unix()
	manager.set(renewed, nil)
	close(pending.fire)
	pending = clock.next(t)
	state = gatewayState(t, options.StatusPath, func(s State) bool {
		return s.Phase == "connected" && s.TicketExpiresAt != nil && *s.TicketExpiresAt == renewed.ExpiresAt
	})
	tun.mu.Lock()
	restarts, refreshes, stops := tun.restarts, tun.refreshes, tun.stops
	config := append([]byte{}, tun.configs[len(tun.configs)-1]...)
	tun.mu.Unlock()
	if restarts != 1 || refreshes != 1 || stops != 0 || len(state.Transitions) != 4 || state.Endpoint == nil || state.Endpoint.ID != "C" || !strings.Contains(string(config), "renewed-secret-ticket") || !strings.Contains(string(config), "renewed-endpoint-ticket") {
		t.Fatalf("ticket refresh changed the active connection: restarts=%d refreshes=%d stops=%d state=%+v", restarts, refreshes, stops, state)
	}
	second := renewed
	secondProfile := *renewed.Profile
	secondProfile.Password = "second-secret-ticket"
	second.Profile = &secondProfile
	second.ExpiresAt = renewed.ExpiresAt + 3600
	manager.set(second, nil)
	tun.mu.Lock()
	tun.refreshErrors, tun.restartErrors = 2, 1
	tun.mu.Unlock()
	close(pending.fire)
	pending = clock.next(t)
	tun.mu.Lock()
	restarts, refreshes = tun.restarts, tun.refreshes
	tun.mu.Unlock()
	if restarts != 1 || refreshes != 2 {
		t.Fatalf("early refresh failure restarted the core: restarts=%d refreshes=%d", restarts, refreshes)
	}
	clock.mu.Lock()
	clock.now = time.Unix(renewed.ExpiresAt-330, 0)
	clock.mu.Unlock()
	close(pending.fire)
	<-tun.restartEntered
	pending = clock.next(t)
	state = gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
	if state.Endpoint == nil || state.Endpoint.ID != "C" || state.TicketExpiresAt == nil || *state.TicketExpiresAt != renewed.ExpiresAt || state.Error != nil {
		t.Fatalf("failed renewal did not retain the active tunnel: %+v", state)
	}
	tun.mu.Lock()
	restarts, refreshes, stops = tun.restarts, tun.refreshes, tun.stops
	tun.mu.Unlock()
	if restarts != 2 || refreshes != 3 || stops != 0 || len(state.Transitions) != 4 {
		t.Fatalf("failed renewal: restarts=%d refreshes=%d stops=%d transitions=%+v", restarts, refreshes, stops, state.Transitions)
	}
	close(pending.fire)
	_ = clock.next(t)
	state = gatewayState(t, options.StatusPath, func(s State) bool {
		return s.Phase == "connected" && s.TicketExpiresAt != nil && *s.TicketExpiresAt == second.ExpiresAt
	})
	tun.mu.Lock()
	restarts, refreshes = tun.restarts, tun.refreshes
	tun.mu.Unlock()
	if restarts != 2 || refreshes != 4 || len(state.Transitions) != 4 {
		t.Fatalf("renewal retry: restarts=%d refreshes=%d transitions=%+v", restarts, refreshes, state.Transitions)
	}
	if ready.Load() != 1 {
		t.Fatalf("READY count = %d", ready.Load())
	}
	cancel()
	if err := awaitGateway(t, done); err != nil {
		t.Fatal(err)
	}
	gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "stopped" && s.Endpoint == nil })
	os.Stderr = stderr
	_ = writer.Close()
	logs, err := io.ReadAll(reader)
	if err != nil || strings.Count(string(logs), "\n") != 2 || strings.Count(string(logs), "refresh_failed:") != 2 || strings.Contains(string(logs), "secret") {
		t.Fatalf("refresh failure warnings = %q, error=%v", logs, err)
	}
}

func TestGatewayStartupBackoffAndReadiness(t *testing.T) {
	options, _, tun, clock := gatewayOptions(t)
	tun.startErrors = 6
	var ready atomic.Int32
	options.Notify = func() error { ready.Add(1); return nil }
	cancel, done := runGateway(t, options)
	for _, delay := range []time.Duration{5, 10, 20, 40, 60, 60} {
		pending := clock.next(t)
		if pending.duration != delay*time.Second {
			t.Fatalf("retry wait=%v want=%vs", pending.duration, delay)
		}
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connecting" && s.Error != nil })
		if *state.Error != "start_failed" {
			t.Fatalf("unsanitized startup error = %q", *state.Error)
		}
		if ready.Load() != 0 {
			t.Fatal("READY sent before startup succeeded")
		}
		close(pending.fire)
	}
	gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
	_ = clock.next(t)
	tun.mu.Lock()
	starts, stops := tun.starts, tun.stops
	tun.mu.Unlock()
	if starts != 7 || stops != 6 || ready.Load() != 1 {
		t.Fatalf("startup attempts=%d cleanup=%d READY=%d", starts, stops, ready.Load())
	}
	cancel()
	if err := awaitGateway(t, done); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayFatalFailures(t *testing.T) {
	for _, kind := range []string{"hev", "restart-hev", "access"} {
		t.Run(kind, func(t *testing.T) {
			options, manager, tun, clock := gatewayOptions(t)
			options.Notify = func() error { return nil }
			_, done := runGateway(t, options)
			gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
			pending := clock.next(t)
			want := "tunnel_failed"
			freshReport := json.RawMessage(`[{"id":"B","kind":"hysteria2","stage":"handshake","ms":10003}]`)
			if kind == "hev" {
				tun.mu.Lock()
				tun.report = freshReport
				tun.mu.Unlock()
				tun.failures <- errors.New("HEV stopped with a secret")
			} else if kind == "restart-hev" {
				tun.mu.Lock()
				tun.restartFailure = tunnel.ErrPacketWorkerStopped
				tun.mu.Unlock()
				replacement := gatewayNode()
				replacement.Endpoints = append(replacement.Endpoints, json.RawMessage(`{"id":"C","kind":"hysteria2","server":"192.0.2.12"}`))
				manager.set(replacement, nil)
				close(pending.fire)
			} else {
				want = "access_revoked"
				manager.set(gatewayNode(), access.Failure{Code: want})
				close(pending.fire)
			}
			if got := daemon.ErrorCode(awaitGateway(t, done)); got != want {
				t.Fatalf("fatal error=%q want=%q", got, want)
			}
			state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "error" })
			if state.Error == nil || *state.Error != want || state.Endpoint != nil {
				t.Fatalf("fatal state=%+v", state)
			}
			if kind == "hev" && string(state.LastStart) != string(freshReport) {
				t.Fatalf("final report = %s, want %s", state.LastStart, freshReport)
			}
		})
	}
}

func TestGatewayRequiresEnrolledAccess(t *testing.T) {
	for _, missing := range []bool{true, false} {
		t.Run(fmt.Sprint(missing), func(t *testing.T) {
			options, manager, tun, _ := gatewayOptions(t)
			if missing {
				if err := options.Store.RemoveAccess(); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := options.Store.SaveAccess(access.DeviceAccess{}); err != nil {
					t.Fatal(err)
				}
			}
			if got := daemon.ErrorCode(Run(context.Background(), options)); got != "unauthorized" {
				t.Fatalf("missing enrollment error=%q", got)
			}
			gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "error" })
			if manager.calls != 0 || tun.starts != 0 {
				t.Fatal("gateway tried enrolling or connecting without a device")
			}
		})
	}
}

type gatewayRoundTrip func(*http.Request) (*http.Response, error)

func (f gatewayRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestGatewayCachedCatalog(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		remaining             time.Duration
		pinRelay, cachedRelay bool
		wantStart             bool
		nextCatalog           string
		writeFailure          bool
	}{
		{"direct", time.Hour, false, false, true, "", false},
		{"expiring direct ticket", 30 * time.Second, false, false, false, "", false},
		{"cached pair then exit removed", time.Hour, true, true, true, "removed", false},
		{"cached pair then exit pending", time.Hour, true, true, true, "pending", false},
		{"revoked pair with unwritable cache", time.Hour, true, true, true, "pending", true},
		{"unchanged pair with unwritable cache", time.Hour, true, true, true, "unchanged", true},
		{"direct with unwritable cache", time.Hour, false, true, true, "pending", true},
		{"legacy cache without relay", time.Hour, true, false, false, "", false},
		{"expiring relay ticket", 30 * time.Second, true, true, false, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options, _, tun, clock := gatewayOptions(t)
			relay := access.Relay{ID: "ru-01", Server: "relay.example.com", Port: 24000}
			if tc.pinRelay {
				options.Node, options.Relay = "node", relay.ID
			}
			expires := time.Now().Add(tc.remaining).Unix()
			ticket := "header." + base64.RawURLEncoding.EncodeToString(fmt.Appendf(nil, `{"exp":%d}`, expires)) + ".signature"
			node := map[string]any{"id": "node", "name": "Node", "ready": true, "server": "192.0.2.10", "server_port": 443, "server_name": "vpn.example.com", "ticket": ticket, "obfs_password": "exit-mask", "certificate": "", "endpoints": []any{map[string]any{"id": "A", "kind": "hysteria2", "server": "192.0.2.10"}}}
			if tc.cachedRelay {
				node["relays"] = []any{map[string]any{"id": relay.ID, "server": relay.Server, "server_port": relay.Port}}
			}
			catalog := map[string]any{"device_id": "device", "grant": map[string]any{"label": "Access", "expires_at": 0}, "nodes": []any{node}}
			data, err := json.Marshal(catalog)
			if err != nil {
				t.Fatal(err)
			}
			if err = options.Store.SaveCatalog(data); err != nil {
				t.Fatal(err)
			}
			var fresh []byte
			client := access.NewHTTPClient(gatewayRoundTrip(func(*http.Request) (*http.Response, error) {
				if fresh == nil {
					return nil, errors.New("controller unreachable")
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(fresh)))}, nil
			}))
			options.Access = access.NewGatewayManager(options.Store, client, options.Node, options.Relay)
			options.Notify = func() error { return nil }
			cancel, done := runGateway(t, options)
			pending := clock.next(t)
			if tc.wantStart {
				state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
				if tc.pinRelay {
					checkRelayConfig(t, gatewayConfig(tun, 0), relay, profile.Profile{Password: ticket, ServerName: "vpn.example.com", ObfsPassword: "exit-mask"})
				}
				if state.Catalog == nil || *state.Catalog != "cached" || pending.duration != 30*time.Second {
					t.Fatalf("cached startup=%+v wait=%v", state, pending.duration)
				}
			} else {
				state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connecting" && s.Error != nil })
				tun.mu.Lock()
				starts := tun.starts
				tun.mu.Unlock()
				if starts != 0 || pending.duration != 5*time.Second || *state.Error != "network_error" {
					t.Fatalf("unusable cache: attempts=%d wait=%v state=%+v", starts, pending.duration, state)
				}
			}
			if tc.nextCatalog != "" {
				// A transient outage keeps the cached pair through the next refresh.
				close(pending.fire)
				pending = clock.next(t)
				if starts, stops, restarts := gatewayCounts(tun); starts != 1 || stops != 0 || restarts != 0 {
					t.Fatalf("cached pair: starts=%d stops=%d restarts=%d", starts, stops, restarts)
				}
				wantError := "node_unavailable"
				switch tc.nextCatalog {
				case "removed":
					// A different ready exit still offers the same relay.
					node["id"] = "other"
				case "pending":
					catalog["nodes"] = []any{map[string]any{"id": "node", "ready": false}}
					wantError = "activating"
				case "unchanged":
					node["relays"] = []access.Relay{relay, {ID: "other", Server: "relay2.example.com", Port: 24001}}
				}
				catalogPath := filepath.Join(options.Store.Directory(), "catalog.json")
				if tc.writeFailure {
					// Renaming the fresh catalog over a directory fails even as root.
					if err := os.Remove(catalogPath); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(catalogPath, 0700); err != nil {
						t.Fatal(err)
					}
					wantError = "network_error"
				}
				fresh, err = json.Marshal(catalog)
				if err != nil {
					t.Fatal(err)
				}
				close(pending.fire)
				if tc.pinRelay {
					if code := daemon.ErrorCode(awaitGateway(t, done)); code != wantError {
						t.Fatalf("pinned gateway returned %q, want %q", code, wantError)
					}
					if starts, stops, restarts := gatewayCounts(tun); starts != 1 || stops != 1 || restarts != 0 {
						t.Fatalf("pinned gateway: starts=%d stops=%d restarts=%d", starts, stops, restarts)
					}
					if tc.writeFailure {
						_, err := os.Stat(catalogPath)
						if tc.nextCatalog == "unchanged" && err != nil || tc.nextCatalog == "pending" && !os.IsNotExist(err) {
							t.Fatalf("%s pair after failed catalog write: stat = %v", tc.nextCatalog, err)
						}
					}
					return
				}
				clock.next(t)
				fresh = nil
				cached, err := options.Access.Candidates(context.Background())
				if err != nil || !cached.Cached || len(cached.Nodes) != 1 || cached.Nodes[0].ID != "node" {
					t.Fatalf("direct fallback after write failure: cached=%t nodes=%d err=%v", cached.Cached, len(cached.Nodes), err)
				}
				if _, err := os.Stat(catalogPath); err != nil {
					t.Fatalf("direct gateway removed the cache path: %v", err)
				}
			}
			cancel()
			if err := awaitGateway(t, done); err != nil {
				t.Fatal(err)
			}
		})
	}
	t.Run("cached pair expires during outage", func(t *testing.T) {
		options, manager, tun, clock := gatewayOptions(t)
		node := gatewayNode()
		node.ExpiresAt = clock.Now().Add(90 * time.Second).Unix()
		node.Profile.ServerName = "vpn.example.com"
		node.Relays = []access.Relay{{ID: "relay", Server: "192.0.2.20", Port: 24000}}
		options.Node, options.Relay = node.ID, node.Relays[0].ID
		manager.nodes, manager.cached = []access.CatalogNode{node}, true
		_, done := runGateway(t, options)
		pending := clock.next(t)
		if starts, _, _ := gatewayCounts(tun); starts != 1 {
			t.Fatalf("cached relay starts = %d", starts)
		}
		// At the next poll the ticket has 60 seconds left. Candidates can no longer use the cache.
		manager.set(access.CatalogNode{}, access.Failure{Code: "network_error"})
		close(pending.fire)
		if code := daemon.ErrorCode(awaitGateway(t, done)); code != "network_error" {
			t.Fatalf("lost cache returned %q", code)
		}
		if starts, stops, restarts := gatewayCounts(tun); starts != 1 || stops != 1 || restarts != 0 {
			t.Fatalf("lost cache: starts=%d stops=%d restarts=%d", starts, stops, restarts)
		}
	})
}

func TestGatewayEndpointFilterAndUDPInterval(t *testing.T) {
	t.Run("ready exit without an eligible relay", func(t *testing.T) {
		for _, relays := range [][]access.Relay{
			nil,
			{{ID: "relay", Server: "relay.example:443", Port: 24000}},
			{{ID: "relay", Server: "relay.example/path", Port: 24000}},
			{{ID: "relay", Server: "2001:db8::1", Port: 24000}},
			{{ID: "relay", Server: "relay.example", Port: 65536}},
		} {
			options, manager, tun, _ := gatewayOptions(t)
			node := gatewayNode()
			node.Profile.ServerName = "vpn.example.com"
			node.Relays = relays
			manager.set(node, nil)
			options.Node, options.Relay = node.ID, "relay"
			options.Wait = func(context.Context, time.Duration) error {
				t.Error("unexpected retry for a ready exit")
				return context.Canceled
			}
			_, done := runGateway(t, options)
			if err := awaitGateway(t, done); !errors.Is(err, ErrInvalidEndpoints) || tun.starts != 0 {
				t.Fatalf("relays %v: starts=%d error=%v", relays, tun.starts, err)
			}
		}
	})
	t.Run("catalog loses an allowed endpoint", func(t *testing.T) {
		options, manager, tun, clock := gatewayOptions(t)
		options.Endpoints = []string{"A", "B"}
		options.Notify = func() error { return nil }
		initial := gatewayNode()
		initial.ExpiresAt = clock.Now().Add(240 * time.Second).Unix()
		manager.set(initial, nil)
		cancel, done := runGateway(t, options)
		pending := clock.next(t)
		replacement := initial
		replacement.Endpoints = replacement.Endpoints[:1]
		manager.set(replacement, nil)
		close(pending.fire)
		pending = clock.next(t)
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
		tun.mu.Lock()
		starts, stops, restarts := tun.starts, tun.stops, tun.restarts
		tun.mu.Unlock()
		if state.Endpoint == nil || state.Endpoint.ID != "A" || state.Error != nil || starts != 1 || stops != 0 || restarts != 1 {
			t.Fatalf("catalog removal interrupted the active tunnel: state=%+v starts=%d stops=%d restarts=%d", state, starts, stops, restarts)
		}
		renewedProfile := *replacement.Profile
		renewedProfile.Password = "renewed-secret-ticket"
		replacement.Profile = &renewedProfile
		replacement.ExpiresAt = clock.Now().Add(time.Hour).Unix()
		manager.set(replacement, nil)
		close(pending.fire)
		pending = clock.next(t)
		state = gatewayState(t, options.StatusPath, func(s State) bool {
			return s.Phase == "connected" && s.TicketExpiresAt != nil && *s.TicketExpiresAt == replacement.ExpiresAt
		})
		tun.mu.Lock()
		starts, stops, restarts = tun.starts, tun.stops, tun.restarts
		refreshes := tun.refreshes
		config := append([]byte{}, tun.configs[len(tun.configs)-1]...)
		tun.mu.Unlock()
		var applied struct {
			Profile struct {
				Password string `json:"password"`
			} `json:"profile"`
			Endpoints []struct {
				ID string `json:"id"`
			} `json:"endpoints"`
		}
		if err := json.Unmarshal(config, &applied); err != nil {
			t.Fatal(err)
		}
		if starts != 1 || stops != 0 || restarts != 1 || refreshes != 1 || state.Endpoint == nil || state.Endpoint.ID != "A" || applied.Profile.Password != renewedProfile.Password || len(applied.Endpoints) != 1 || applied.Endpoints[0].ID != "A" {
			t.Fatalf("ticket renewal with missing B failed: state=%+v starts=%d stops=%d restarts=%d", state, starts, stops, restarts)
		}
		replacement.Endpoints = nil
		manager.set(replacement, nil)
		close(pending.fire)
		if code := daemon.ErrorCode(awaitGateway(t, done)); code != "start_failed" {
			t.Fatalf("empty endpoint selection error = %q, want start_failed", code)
		}
		gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "error" })
		cancel()
	})
	t.Run("nodes without allowed transports are skipped", func(t *testing.T) {
		options, manager, tun, clock := gatewayOptions(t)
		nodes := gatewayNodes("first", "second", "third")
		nodes[0].Endpoints = nodes[0].Endpoints[1:]
		manager.nodes = nodes
		gatewaySaveAccess(t, options.Store, "first", false)
		options.Endpoints = []string{"A"}
		options.Notify = func() error { return nil }
		cancel, done := runGateway(t, options)
		pending := clock.next(t)
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
		tun.mu.Lock()
		starts, config := tun.starts, append([]byte{}, tun.configs[len(tun.configs)-1]...)
		tun.mu.Unlock()
		var applied struct {
			Endpoints []struct {
				ID     string `json:"id"`
				Server string `json:"server"`
			} `json:"endpoints"`
		}
		if err := json.Unmarshal(config, &applied); err != nil {
			t.Fatal(err)
		}
		if starts != 1 || state.Node != "second" || len(applied.Endpoints) != 1 || applied.Endpoints[0].ID != "A" || applied.Endpoints[0].Server != gatewayServer(1) {
			t.Fatalf("filtered start: starts=%d endpoints=%+v state=%+v", starts, applied.Endpoints, state)
		}
		// The failover restarts the third node with the allowed transport only.
		tun.change("", true)
		gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "reconnecting" })
		gatewaySetClock(clock, clock.Now().Add(15*time.Second))
		close(pending.fire)
		_ = clock.next(t)
		gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" && s.Node == "third" })
		tun.mu.Lock()
		config = append([]byte{}, tun.configs[len(tun.configs)-1]...)
		tun.mu.Unlock()
		applied.Endpoints = nil
		if err := json.Unmarshal(config, &applied); err != nil {
			t.Fatal(err)
		}
		if len(applied.Endpoints) != 1 || applied.Endpoints[0].ID != "A" || applied.Endpoints[0].Server != gatewayServer(2) {
			t.Fatalf("filtered failover endpoints=%+v", applied.Endpoints)
		}
		cancel()
		if err := awaitGateway(t, done); err != nil {
			t.Fatal(err)
		}
		options.Endpoints = []string{"A", "unknown"}
		if err := Run(context.Background(), options); !errors.Is(err, ErrInvalidEndpoints) {
			t.Fatalf("an endpoint no node offers: %v", err)
		}
	})
	node := gatewayNode()
	filtered, err := filterEndpoints(node, []string{"B", "A"})
	if err != nil || !reflect.DeepEqual(filtered.Endpoints, node.Endpoints) {
		t.Fatalf("filter changed catalog order: %s %v", filtered.Endpoints, err)
	}
	filtered, err = filterEndpoints(node, []string{"B"})
	if err != nil || len(filtered.Endpoints) != 1 || !strings.Contains(string(filtered.Endpoints[0]), `"B"`) {
		t.Fatalf("endpoint filter=%s %v", filtered.Endpoints, err)
	}
	if _, err = filterEndpoints(node, []string{"unknown"}); !errors.Is(err, ErrInvalidEndpoints) {
		t.Fatalf("unknown endpoint error=%v", err)
	}
	options, _, tun, clock := gatewayOptions(t)
	tun.endpoint = "B"
	policy := daemon.ManagedConnection{Store: options.Store, Tunnel: tun, Now: clock.Now, UDPRetry: 2 * time.Minute}
	policy.Remember(&node)
	clock.mu.Lock()
	clock.now = clock.now.Add(119 * time.Second)
	clock.mu.Unlock()
	if switched, err := policy.RetryUDP(context.Background(), &node); switched || err != nil {
		t.Fatalf("early UDP attempt=%v %v", switched, err)
	}
	clock.mu.Lock()
	clock.now = clock.now.Add(time.Second)
	clock.mu.Unlock()
	if switched, err := policy.RetryUDP(context.Background(), &node); !switched || err != nil {
		t.Fatalf("scheduled UDP attempt=%v %v", switched, err)
	}
	restarted := daemon.ManagedConnection{Store: options.Store, Tunnel: tun, Now: clock.Now, UDPRetry: 2 * time.Minute}
	if attempt := restarted.LastUDPAttempt(node.ID); attempt == nil || *attempt != clock.Now().UnixMilli() {
		t.Fatalf("UDP attempt was not persisted: %v", attempt)
	}
	preferred, err := restarted.Preferred(node.ID)
	if err != nil || preferred == nil || *preferred != "A" {
		t.Fatalf("gateway preference=%v %v", preferred, err)
	}
}

func TestGatewayStatusSchemaAtomicityAndTransitions(t *testing.T) {
	t.Run("status_write_recovery", func(t *testing.T) {
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		stderr := os.Stderr
		os.Stderr = writer
		defer func() { os.Stderr = stderr; _ = writer.Close(); _ = reader.Close() }()
		options, _, tun, clock := gatewayOptions(t)
		options.Notify = func() error { return nil }
		cancel, done := runGateway(t, options)
		finished := false
		defer func() {
			cancel()
			if !finished {
				_ = awaitGateway(t, done)
			}
		}()
		pending := clock.next(t)
		before, err := os.ReadFile(options.StatusPath)
		if err != nil {
			t.Fatal(err)
		}
		directory := filepath.Dir(options.StatusPath)
		backup := directory + "-saved"
		if err = os.Rename(directory, backup); err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(backup)
		if err = os.WriteFile(directory, nil, 0600); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ {
			close(pending.fire)
			pending = clock.next(t)
		}
		after, err := os.ReadFile(filepath.Join(backup, filepath.Base(options.StatusPath)))
		if err != nil || string(after) != string(before) {
			t.Fatalf("unwritable status changed: error=%v", err)
		}
		tun.mu.Lock()
		starts, stops := tun.starts, tun.stops
		tun.mu.Unlock()
		if starts != 1 || stops != 0 {
			t.Fatalf("status write failure interrupted the tunnel: starts=%d stops=%d", starts, stops)
		}
		if err = os.Remove(directory); err != nil {
			t.Fatal(err)
		}
		if err = os.Rename(backup, directory); err != nil {
			t.Fatal(err)
		}
		tun.change("B", false)
		gatewayState(t, options.StatusPath, func(s State) bool {
			return s.Phase == "connected" && s.Endpoint != nil && s.Endpoint.ID == "B" && s.UpdatedAt == clock.Now().Unix()
		})
		cancel()
		err = awaitGateway(t, done)
		finished = true
		if err != nil {
			t.Fatal(err)
		}
		os.Stderr = stderr
		_ = writer.Close()
		logs, err := io.ReadAll(reader)
		if err != nil || strings.Count(string(logs), "\n") != 1 || !strings.Contains(string(logs), "status_write_failed:") {
			t.Fatalf("status write warnings = %q, error=%v", logs, err)
		}
	})
	path := filepath.Join(t.TempDir(), "status.json")
	now := time.Unix(2_000_000_000, 0)
	// Every status write reads the clock once, so the clock counts the written versions.
	writes := 0
	status, err := newStatus(path, "version", 30*time.Minute, func() time.Time { writes++; return now })
	if err != nil {
		t.Fatal(err)
	}
	if err = status.update(func(*State) {}); err != nil {
		t.Fatal(err)
	}
	initial, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer initial.Close()
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(original, &fields); err != nil {
		t.Fatal(err)
	}
	want := []string{"schema", "instance", "pid", "version", "updated_at", "phase", "phase_since", "error", "node", "catalog", "ticket_expires_at", "endpoint", "endpoint_since", "connected_at", "servers", "udp_retry", "last_start", "transitions", "node_selection", "node_transitions"}
	if len(fields) != len(want) {
		t.Fatalf("status fields=%v", fields)
	}
	for _, key := range want {
		if _, ok := fields[key]; !ok {
			t.Fatalf("missing field %q", key)
		}
	}
	state := gatewayState(t, path, func(State) bool { return true })
	if len(state.Instance) != 16 || state.Schema != 1 || state.PID != os.Getpid() || state.UpdatedAt != now.Unix() || state.UDPRetry.IntervalSeconds != 1800 {
		t.Fatalf("status contract=%+v", state)
	}
	for _, key := range []string{"error", "catalog", "ticket_expires_at", "endpoint", "endpoint_since", "connected_at"} {
		if string(fields[key]) != "null" {
			t.Fatalf("%s=%s want null", key, fields[key])
		}
	}
	if string(fields["servers"]) != "[]" || string(fields["transitions"]) != "[]" || string(fields["last_start"]) != "[]" || string(fields["node_transitions"]) != "[]" {
		t.Fatal("empty collections must be arrays")
	}
	if string(fields["node_selection"]) != `"auto"` {
		t.Fatalf("node_selection=%s", fields["node_selection"])
	}
	report := json.RawMessage(`[{"id":"A","kind":"hysteria2","stage":"handshake","ms":10}]`)
	attempt := now.UnixMilli()
	for i := 0; i < 25; i++ {
		now = now.Add(time.Second)
		endpoint := &Endpoint{ID: fmt.Sprint(i), Kind: "hysteria2"}
		if err = status.active(endpoint, "reconnect", report, nil, &attempt); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(time.Second)
	if err = status.active(&Endpoint{ID: "24", Kind: "hysteria2"}, "reconnect", report, nil, &attempt); err != nil {
		t.Fatal(err)
	}
	if err = status.active(nil, "reconnect", report, nil, &attempt); err != nil {
		t.Fatal(err)
	}
	if err = status.active(&Endpoint{ID: "24", Kind: "hysteria2"}, "reconnect", report, nil, &attempt); err != nil {
		t.Fatal(err)
	}
	node := gatewayNode()
	node.Endpoints = append(node.Endpoints, json.RawMessage(`{"id":"C","kind":"hysteria2","server":"vpn.example.com"}`), json.RawMessage(`{"id":"D","kind":"hysteria2","server":"unresolved.example.com"}`))
	options := Options{Access: &gatewayAccess{}, Resolve: func(_ context.Context, host string) ([]net.IP, error) {
		if host != "vpn.example.com" {
			return nil, errors.New("unresolved")
		}
		return []net.IP{net.ParseIP("192.0.2.2"), net.ParseIP("192.0.2.10"), net.ParseIP("2001:db8::1")}, nil
	}}
	if before := writes; describeNode(context.Background(), status, node, options) != nil || writes != before+1 {
		t.Fatalf("describeNode wrote %d versions; node and servers must change in one", writes-before)
	}
	for i := 0; i < 20; i++ {
		reason := []string{"start_failed", "unreachable"}[i%2]
		if err = status.nodeTransition(fmt.Sprint("node-", i), fmt.Sprint("node-", i+1), reason); err != nil {
			t.Fatal(err)
		}
	}
	if err = status.selection("pinned"); err != nil {
		t.Fatal(err)
	}
	state = gatewayState(t, path, func(State) bool { return true })
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var shape struct {
		NodeSelection   any              `json:"node_selection"`
		NodeTransitions []map[string]any `json:"node_transitions"`
	}
	if err = json.Unmarshal(data, &shape); err != nil || shape.NodeSelection != "pinned" {
		t.Fatalf("node fields: %s %v", data, err)
	}
	for i, transition := range shape.NodeTransitions {
		_, from := transition["from"].(string)
		_, to := transition["to"].(string)
		seq, _ := transition["seq"].(float64)
		at, _ := transition["at"].(float64)
		if len(transition) != 5 || !from || !to || seq != float64(i+5) || at != float64(now.Unix()) ||
			(transition["reason"] != "start_failed" && transition["reason"] != "unreachable") {
			t.Fatalf("node transition %d = %v", i, transition)
		}
	}
	if last := state.NodeTransitions[len(state.NodeTransitions)-1]; len(state.NodeTransitions) != 16 || state.NodeTransitions[0].Seq != 5 ||
		last != (NodeTransition{Seq: 20, At: now.Unix(), From: "node-19", To: "node-20", Reason: "unreachable"}) || state.NodeSelection != "pinned" {
		t.Fatalf("bounded node transitions=%+v selection=%q", state.NodeTransitions, state.NodeSelection)
	}
	if len(state.Transitions) != 20 || state.Transitions[0].Seq != 6 || state.Transitions[19].Seq != 25 {
		t.Fatalf("bounded transitions=%+v", state.Transitions)
	}
	if state.UDPRetry.LastAttemptAt == nil || *state.UDPRetry.LastAttemptAt != attempt/1000 || !reflect.DeepEqual(state.LastStart, report) {
		t.Fatalf("report/retry modified: %+v", state)
	}
	if !reflect.DeepEqual(state.Servers, []string{"192.0.2.2", "192.0.2.10", "192.0.2.11"}) {
		t.Fatalf("resolved servers=%v", state.Servers)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("status mode=%o", info.Mode().Perm())
	}
	oldInfo, err := initial.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(oldInfo, info) {
		t.Fatal("status overwritten in place instead of atomic rename")
	}
	remaining, err := filepath.Glob(filepath.Join(filepath.Dir(path), ".status.json-*"))
	if err != nil || len(remaining) != 0 {
		t.Fatalf("temporary status files=%v %v", remaining, err)
	}
}

func TestGatewayReadyNotification(t *testing.T) {
	addresses := []string{filepath.Join(t.TempDir(), "notify")}
	if runtime.GOOS == "linux" {
		addresses = append(addresses, fmt.Sprintf("@wayveil-gateway-test-%d-%d", os.Getpid(), time.Now().UnixNano()))
	}
	for _, address := range addresses {
		t.Run(address, func(t *testing.T) {
			listener, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: address, Net: "unixgram"})
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			t.Setenv("NOTIFY_SOCKET", address)
			if err = notifyReady(); err != nil {
				t.Fatal(err)
			}
			if err = listener.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			packet := make([]byte, 128)
			count, _, err := listener.ReadFromUnix(packet)
			if err != nil || string(packet[:count]) != "READY=1" {
				t.Fatalf("notification=%q %v", packet[:count], err)
			}
		})
	}
}

func TestGatewayStartMovesToTheNextNode(t *testing.T) {
	options, manager, tun, clock := gatewayOptions(t)
	manager.nodes = gatewayNodes("first", "second")
	gatewaySaveAccess(t, options.Store, "first", false)
	tun.down = []string{gatewayServer(0)}
	manager.saveErrors = 1
	options.Notify = func() error { return nil }
	cancel, done := runGateway(t, options)
	pending := clock.next(t)
	state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
	starts, stops, _ := gatewayCounts(tun)
	want := []NodeTransition{{Seq: 1, At: clock.Now().Unix(), From: "first", To: "second", Reason: "start_failed"}}
	if pending.duration != 30*time.Second || starts != 2 || stops != 1 || state.Node != "second" || state.Error != nil ||
		state.NodeSelection != "auto" || !reflect.DeepEqual(state.NodeTransitions, want) || !reflect.DeepEqual(state.Servers, []string{gatewayServer(1)}) {
		t.Fatalf("start on the next node: wait=%v starts=%d stops=%d state=%+v", pending.duration, starts, stops, state)
	}
	// The first save fails; the next cycle saves the node again.
	close(pending.fire)
	_ = clock.next(t)
	manager.mu.Lock()
	saves := append([]string{}, manager.saves...)
	manager.mu.Unlock()
	if saved, err := options.Store.ReadAccess(); err != nil || saved.Node != "second" || saved.Pinned || !reflect.DeepEqual(saves, []string{"second", "second"}) {
		t.Fatalf("current node = %+v, %v after saves %v", saved, err, saves)
	}
	cancel()
	if err := awaitGateway(t, done); err != nil {
		t.Fatal(err)
	}
}

func TestGatewayStartPausesAfterARoundWithoutANode(t *testing.T) {
	options, manager, tun, clock := gatewayOptions(t)
	manager.nodes = gatewayNodes("first", "second")
	tun.down = []string{gatewayServer(0), gatewayServer(1)}
	_, done := runGateway(t, options)
	for round, delay := range []time.Duration{5 * time.Second, 10 * time.Second} {
		pending := clock.next(t)
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connecting" && s.Error != nil })
		starts, stops, _ := gatewayCounts(tun)
		if pending.duration != delay || starts != 4*(round+1) || stops != starts || *state.Error != "start_failed" {
			t.Fatalf("round %d: wait=%v starts=%d stops=%d state=%+v", round, pending.duration, starts, stops, state)
		}
		if round == 1 {
			manager.set(gatewayNodes("first")[0], access.Failure{Code: "access_revoked"})
		}
		close(pending.fire)
	}
	if code := daemon.ErrorCode(awaitGateway(t, done)); code != "access_revoked" {
		t.Fatalf("terminal access failure = %q", code)
	}
}

func TestGatewayFailoverAfterReconnecting(t *testing.T) {
	setup := func(t *testing.T, nodes []access.CatalogNode) (Options, *gatewayAccess, *gatewayTunnel, *gatewayClock, gatewayWait, time.Time) {
		options, manager, tun, clock := gatewayOptions(t)
		manager.nodes = nodes
		gatewaySaveAccess(t, options.Store, nodes[0].ID, false)
		options.Notify = func() error { return nil }
		cancel, done := runGateway(t, options)
		t.Cleanup(func() {
			cancel()
			if err := awaitGateway(t, done); err != nil {
				t.Error(err)
			}
		})
		pending := clock.next(t)
		tun.change("", true)
		gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "reconnecting" })
		return options, manager, tun, clock, pending, clock.Now()
	}
	t.Run("threshold", func(t *testing.T) {
		options, _, tun, clock, pending, since := setup(t, gatewayNodes("first", "second"))
		close(pending.fire)
		pending = clock.next(t)
		if pending.duration != 15*time.Second {
			t.Fatalf("30s of reconnecting: wait=%v", pending.duration)
		}
		gatewaySetClock(clock, since.Add(29*time.Second))
		close(pending.fire)
		pending = clock.next(t)
		if _, _, restarts := gatewayCounts(tun); restarts != 0 || pending.duration != time.Second {
			t.Fatalf("44s of reconnecting: restarts=%d wait=%v", restarts, pending.duration)
		}
		close(pending.fire)
		pending = clock.next(t)
		// The first status version that names the new node already lists only its servers.
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Node == "second" })
		if !reflect.DeepEqual(state.Servers, []string{gatewayServer(1)}) {
			t.Fatalf("servers with the new node = %v", state.Servers)
		}
		state = gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
		starts, stops, restarts := gatewayCounts(tun)
		want := []NodeTransition{{Seq: 1, At: since.Add(45 * time.Second).Unix(), From: "first", To: "second", Reason: "unreachable"}}
		if starts != 1 || stops != 0 || restarts != 1 || state.Node != "second" || !reflect.DeepEqual(state.NodeTransitions, want) || pending.duration != 30*time.Second {
			t.Fatalf("failover: starts=%d stops=%d restarts=%d wait=%v state=%+v", starts, stops, restarts, pending.duration, state)
		}
		if saved, err := options.Store.ReadAccess(); err != nil || saved.Node != "second" || saved.Pinned {
			t.Fatalf("current node = %+v, %v", saved, err)
		}
	})
	t.Run("recovered", func(t *testing.T) {
		options, _, tun, clock, pending, since := setup(t, gatewayNodes("first", "second"))
		close(pending.fire)
		pending = clock.next(t)
		tun.change("A", false)
		gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
		tun.change("", true)
		gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "reconnecting" })
		close(pending.fire)
		pending = clock.next(t)
		gatewaySetClock(clock, since.Add(74*time.Second-pending.duration))
		close(pending.fire)
		_ = clock.next(t)
		if _, _, restarts := gatewayCounts(tun); restarts != 0 {
			t.Fatalf("recovery did not restart the count: restarts=%d", restarts)
		}
	})
	t.Run("slow catalog", func(t *testing.T) {
		options, manager, tun, clock, pending, since := setup(t, gatewayNodes("first", "second"))
		// Each request takes 9s and brings new tickets, as the controller issues them.
		manager.mu.Lock()
		manager.during = func() {
			gatewaySetClock(clock, clock.Now().Add(9*time.Second))
			manager.mu.Lock()
			for i := range manager.nodes {
				manager.nodes[i].ExpiresAt++
			}
			manager.mu.Unlock()
		}
		manager.mu.Unlock()
		close(pending.fire)
		pending = clock.next(t)
		tun.mu.Lock()
		refreshes := tun.refreshes
		tun.mu.Unlock()
		if _, _, restarts := gatewayCounts(tun); restarts != 0 || refreshes != 0 || pending.duration != 6*time.Second {
			t.Fatalf("39s of reconnecting: restarts=%d refreshes=%d wait=%v", restarts, refreshes, pending.duration)
		}
		close(pending.fire)
		_ = clock.next(t)
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" && len(s.NodeTransitions) == 1 })
		if state.NodeTransitions[0].At != since.Add(45*time.Second).Unix() || state.Node != "second" {
			t.Fatalf("the catalog request delayed the failover: %+v", state)
		}
	})
	t.Run("requests close to the threshold", func(t *testing.T) {
		options, manager, tun, clock := gatewayOptions(t)
		manager.nodes = gatewayNodes("first", "second")
		options.Notify = func() error { return nil }
		cancel, done := runGateway(t, options)
		t.Cleanup(func() {
			cancel()
			if err := awaitGateway(t, done); err != nil {
				t.Error(err)
			}
		})
		pending := clock.next(t)
		// The tunnel starts reconnecting as a 13s request begins; the next request ends 16s before the threshold,
		// and the one after it takes 19s, as a catalog and a routing update near their timeouts.
		var began time.Time
		durations := []time.Duration{13 * time.Second, time.Second, 19 * time.Second}
		manager.mu.Lock()
		manager.during = func() {
			if began.IsZero() {
				began = clock.Now()
				tun.change("", true)
			}
			if len(durations) > 0 {
				gatewaySetClock(clock, clock.Now().Add(durations[0]))
				durations = durations[1:]
			}
		}
		manager.mu.Unlock()
		for range 4 {
			close(pending.fire)
			pending = clock.next(t)
			if _, _, restarts := gatewayCounts(tun); restarts > 0 {
				break
			}
		}
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" && len(s.NodeTransitions) == 1 })
		if state.NodeTransitions[0].At != began.Add(45*time.Second).Unix() {
			t.Fatalf("failover %ds after a reconnect that began at %d", state.NodeTransitions[0].At-began.Unix(), began.Unix())
		}
	})
	t.Run("failed during a refresh", func(t *testing.T) {
		options, manager, tun, clock := gatewayOptions(t)
		manager.nodes = gatewayNodes("first", "second")
		options.Notify = func() error { return nil }
		cancel, done := runGateway(t, options)
		t.Cleanup(func() {
			cancel()
			if err := awaitGateway(t, done); err != nil {
				t.Error(err)
			}
		})
		pending := clock.next(t)
		// A new ticket is refreshed in place; the refresh waits 40s while the core tries its transports,
		// and the tunnel starts reconnecting 1s into it.
		manager.mu.Lock()
		manager.nodes[0].ExpiresAt++
		manager.mu.Unlock()
		var began time.Time
		tun.mu.Lock()
		tun.refreshing = func() {
			gatewaySetClock(clock, clock.Now().Add(time.Second))
			began = clock.Now()
			tun.change("", true)
			gatewaySetClock(clock, clock.Now().Add(39*time.Second))
		}
		tun.mu.Unlock()
		for range 4 {
			close(pending.fire)
			pending = clock.next(t)
			if _, _, restarts := gatewayCounts(tun); restarts > 0 {
				break
			}
		}
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" && len(s.NodeTransitions) == 1 })
		if after := state.NodeTransitions[0].At - began.Unix(); after < 45 || after > 60 {
			t.Fatalf("failover %ds after a reconnect that began during a refresh", after)
		}
	})
	t.Run("failed during a refresh that fails", func(t *testing.T) {
		options, manager, tun, clock := gatewayOptions(t)
		manager.nodes = gatewayNodes("first", "second")
		options.Notify = func() error { return nil }
		cancel, done := runGateway(t, options)
		t.Cleanup(func() {
			cancel()
			if err := awaitGateway(t, done); err != nil {
				t.Error(err)
			}
		})
		pending := clock.next(t)
		// The ticket is due for renewal; its refresh fails after the tunnel started reconnecting in it. Neither
		// a restart of the node nor another refresh comes before the failover.
		gatewaySetClock(clock, time.Unix(manager.nodes[0].ExpiresAt-200, 0))
		manager.mu.Lock()
		manager.nodes[0].ExpiresAt += 3600
		manager.mu.Unlock()
		var began time.Time
		tun.mu.Lock()
		tun.refreshErrors = 1
		tun.refreshing = func() {
			gatewaySetClock(clock, clock.Now().Add(time.Second))
			began = clock.Now()
			tun.change("", true)
			gatewaySetClock(clock, clock.Now().Add(39*time.Second))
		}
		tun.mu.Unlock()
		gatewayDrive(t, clock, tun, &pending, 0, 2*time.Minute, func() bool { _, _, restarts := gatewayCounts(tun); return restarts > 0 })
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" && len(s.NodeTransitions) == 1 })
		tun.mu.Lock()
		refreshes := tun.refreshes
		tun.mu.Unlock()
		if _, _, restarts := gatewayCounts(tun); restarts != 1 || refreshes != 1 || state.Node != "second" || state.NodeTransitions[0].At != began.Add(45*time.Second).Unix() {
			t.Fatalf("a failed refresh during a reconnect: %d restarts, %d refreshes, state %+v", restarts, refreshes, state)
		}
	})
	t.Run("failed during a request", func(t *testing.T) {
		options, manager, tun, clock := gatewayOptions(t)
		manager.nodes = gatewayNodes("first", "second")
		options.Notify = func() error { return nil }
		cancel, done := runGateway(t, options)
		t.Cleanup(func() {
			cancel()
			if err := awaitGateway(t, done); err != nil {
				t.Error(err)
			}
		})
		pending := clock.next(t)
		// The tunnel starts reconnecting 1s into a catalog request that lasts 19s.
		var began time.Time
		manager.mu.Lock()
		manager.during = func() {
			manager.mu.Lock()
			manager.during = nil
			manager.mu.Unlock()
			gatewaySetClock(clock, clock.Now().Add(time.Second))
			began = clock.Now()
			tun.change("", true)
			gatewaySetClock(clock, clock.Now().Add(18*time.Second))
		}
		manager.mu.Unlock()
		for range 4 {
			close(pending.fire)
			pending = clock.next(t)
			if _, _, restarts := gatewayCounts(tun); restarts > 0 {
				break
			}
		}
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" && len(s.NodeTransitions) == 1 })
		if state.NodeTransitions[0].At != began.Add(45*time.Second).Unix() {
			t.Fatalf("failover at %d for a reconnect that began at %d", state.NodeTransitions[0].At, began.Unix())
		}
	})
	t.Run("recovered during a request", func(t *testing.T) {
		options, manager, tun, clock, pending, _ := setup(t, gatewayNodes("first", "second"))
		manager.mu.Lock()
		manager.during = func() {
			manager.mu.Lock()
			manager.during = nil
			manager.mu.Unlock()
			gatewaySetClock(clock, clock.Now().Add(16*time.Second))
			tun.change("A", false)
			tun.change("", true)
		}
		manager.mu.Unlock()
		close(pending.fire)
		pending = clock.next(t)
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "reconnecting" })
		if _, _, restarts := gatewayCounts(tun); restarts != 0 || pending.duration != 15*time.Second || state.Node != "first" {
			t.Fatalf("a recovery during the request kept the count: restarts=%d wait=%v state=%+v", restarts, pending.duration, state)
		}
	})
	t.Run("controller unreachable", func(t *testing.T) {
		options, manager, tun, clock, pending, since := setup(t, gatewayNodes("first", "second"))
		manager.mu.Lock()
		manager.cached = true
		manager.mu.Unlock()
		for _, elapsed := range []time.Duration{30 * time.Second, 45 * time.Second, 179 * time.Second} {
			gatewaySetClock(clock, since.Add(elapsed-pending.duration))
			close(pending.fire)
			pending = clock.next(t)
			if _, _, restarts := gatewayCounts(tun); restarts != 0 {
				t.Fatalf("offline failover after %v", elapsed)
			}
		}
		if pending.duration != time.Second {
			t.Fatalf("the check after 179s waits %v, not until the threshold", pending.duration)
		}
		gatewaySetClock(clock, since.Add(180*time.Second-pending.duration))
		close(pending.fire)
		_ = clock.next(t)
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
		if _, _, restarts := gatewayCounts(tun); restarts != 1 || state.Node != "second" || len(state.NodeTransitions) != 1 {
			t.Fatalf("offline failover after 3m: restarts=%d state=%+v", restarts, state)
		}
	})
	for _, recovers := range []bool{true, false} {
		t.Run(fmt.Sprint("uplink back, recovers=", recovers), func(t *testing.T) {
			options, manager, tun, clock, pending, since := setup(t, gatewayNodes("first", "second"))
			manager.mu.Lock()
			manager.cached = true
			manager.mu.Unlock()
			tun.mu.Lock()
			tun.down = []string{gatewayServer(1)}
			tun.mu.Unlock()
			for clock.Now().Before(since.Add(4 * time.Minute)) {
				close(pending.fire)
				pending = clock.next(t)
			}
			_, _, offline := gatewayCounts(tun)
			if state := gatewayState(t, options.StatusPath, func(State) bool { return true }); offline == 0 || state.Node != "first" {
				t.Fatalf("offline failover attempts=%d state=%+v", offline, state)
			}
			// The controller answers again and the second node works, but the first one gets 45s from now.
			manager.mu.Lock()
			manager.cached = false
			manager.mu.Unlock()
			tun.mu.Lock()
			tun.down = nil
			tun.mu.Unlock()
			close(pending.fire)
			pending = clock.next(t)
			back := clock.Now()
			gatewaySetClock(clock, back.Add(14*time.Second))
			close(pending.fire)
			pending = clock.next(t)
			// The next check is at the threshold, so nothing is tried in the first 44s.
			if _, _, restarts := gatewayCounts(tun); restarts != offline || !clock.Now().Add(pending.duration).Equal(back.Add(45*time.Second)) {
				t.Fatalf("after the controller came back: restarts=%d, before=%d, next check at %v", restarts, offline, clock.Now().Add(pending.duration).Sub(back))
			}
			if recovers {
				tun.change("A", false)
				gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
			}
			close(pending.fire)
			_ = clock.next(t)
			state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
			_, _, restarts := gatewayCounts(tun)
			if recovers && (restarts != offline || state.Node != "first" || len(state.NodeTransitions) != 0) ||
				!recovers && (restarts != offline+1 || state.Node != "second" || state.NodeTransitions[0].At != back.Add(45*time.Second).Unix()) {
				t.Fatalf("45s after the controller came back: restarts=%d before=%d state=%+v", restarts, offline, state)
			}
		})
	}
	t.Run("single node", func(t *testing.T) {
		_, _, tun, clock, pending, since := setup(t, gatewayNodes("first"))
		gatewaySetClock(clock, since.Add(time.Hour))
		close(pending.fire)
		pending = clock.next(t)
		if _, _, restarts := gatewayCounts(tun); restarts != 0 || pending.duration != 30*time.Second {
			t.Fatalf("single node: restarts=%d wait=%v", restarts, pending.duration)
		}
	})
}

func TestGatewayFailoverRestartFailures(t *testing.T) {
	setup := func(t *testing.T, down ...int) (Options, *gatewayTunnel, *gatewayClock) {
		options, manager, tun, clock := gatewayOptions(t)
		manager.nodes = gatewayNodes("first", "second", "third")
		options.Notify = func() error { return nil }
		cancel, done := runGateway(t, options)
		t.Cleanup(func() {
			cancel()
			if err := awaitGateway(t, done); err != nil {
				t.Error(err)
			}
		})
		pending := clock.next(t)
		tun.mu.Lock()
		for _, i := range down {
			tun.down = append(tun.down, gatewayServer(i))
		}
		tun.mu.Unlock()
		tun.change("", true)
		gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "reconnecting" })
		gatewaySetClock(clock, clock.Now().Add(15*time.Second))
		close(pending.fire)
		return options, tun, clock
	}
	servers := func(tun *gatewayTunnel) []string {
		tun.mu.Lock()
		defer tun.mu.Unlock()
		result := []string{}
		for _, config := range tun.configs[1:] {
			for i := 0; i < 3; i++ {
				if strings.Contains(string(config), gatewayServer(i)) {
					result = append(result, fmt.Sprint(i))
				}
			}
		}
		return result
	}
	t.Run("next node", func(t *testing.T) {
		options, tun, clock := setup(t, 1)
		_ = clock.next(t)
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
		if got := servers(tun); !reflect.DeepEqual(got, []string{"1", "2"}) || state.Node != "third" || state.NodeTransitions[0].From != "first" {
			t.Fatalf("failover order=%v state=%+v", got, state)
		}
	})
	t.Run("no node comes up", func(t *testing.T) {
		options, tun, clock := setup(t, 1, 2)
		pending := clock.next(t)
		state := gatewayState(t, options.StatusPath, func(s State) bool { return true })
		if got := servers(tun); !reflect.DeepEqual(got, []string{"1", "2", "1", "2"}) || state.Phase != "reconnecting" || state.Node != "first" || pending.duration != 15*time.Second {
			t.Fatalf("failed failover: order=%v wait=%v state=%+v", got, pending.duration, state)
		}
		tun.mu.Lock()
		tun.down = []string{gatewayServer(1)}
		tun.mu.Unlock()
		close(pending.fire)
		_ = clock.next(t)
		state = gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
		if got := servers(tun); !reflect.DeepEqual(got, []string{"1", "2", "1", "2", "1", "2"}) || state.Node != "third" {
			t.Fatalf("failover retry: order=%v state=%+v", got, state)
		}
	})
	t.Run("packet worker", func(t *testing.T) {
		options, manager, tun, clock := gatewayOptions(t)
		manager.nodes = gatewayNodes("first", "second")
		options.Notify = func() error { return nil }
		_, done := runGateway(t, options)
		pending := clock.next(t)
		tun.mu.Lock()
		tun.restartFailure = tunnel.ErrPacketWorkerStopped
		tun.mu.Unlock()
		tun.change("", true)
		gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "reconnecting" })
		gatewaySetClock(clock, clock.Now().Add(15*time.Second))
		close(pending.fire)
		if code := daemon.ErrorCode(awaitGateway(t, done)); code != "tunnel_failed" {
			t.Fatalf("packet worker failure = %q", code)
		}
	})
}

func TestGatewayNodePauses(t *testing.T) {
	t.Run("in run", func(t *testing.T) {
		options, manager, tun, clock := gatewayOptions(t)
		manager.nodes = gatewayNodes("first", "second", "third")
		gatewaySaveAccess(t, options.Store, "first", false)
		options.Notify = func() error { return nil }
		cancel, done := runGateway(t, options)
		pending := clock.next(t)
		// The second node fails while the first is still paused, so the third one follows.
		for _, want := range []string{"second", "third"} {
			tun.change("", true)
			gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "reconnecting" })
			gatewaySetClock(clock, clock.Now().Add(15*time.Second))
			close(pending.fire)
			pending = clock.next(t)
			gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" && s.Node == want })
		}
		state := gatewayState(t, options.StatusPath, func(State) bool { return true })
		if len(state.NodeTransitions) != 2 || state.NodeTransitions[1].From != "second" || state.NodeTransitions[1].To != "third" {
			t.Fatalf("node transitions = %+v", state.NodeTransitions)
		}
		cancel()
		if err := awaitGateway(t, done); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("start rounds double", func(t *testing.T) {
		options, manager, tun, clock := gatewayOptions(t)
		manager.nodes = gatewayNodes("a", "b", "c")
		manager.nodes[1] = gatewayWithRelay(manager.nodes[1])
		gatewaySaveAccess(t, options.Store, "a", false)
		tun.down = []string{gatewayServer(0), gatewayServer(1), gatewayServer(2)}
		options.Notify = func() error { return nil }
		cancel, done := runGateway(t, options)
		pending := clock.next(t)
		tun.mu.Lock()
		// All direct attempts fail; b alone has a working relay, so a fails its full pass too.
		tun.relay = gatewayRelay
		tun.mu.Unlock()
		close(pending.fire)
		pending = clock.next(t)
		gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" && s.Node == "b" })
		tun.mu.Lock()
		tun.down = nil
		tun.mu.Unlock()
		// a failed in both rounds, so its pause ends after c's, which failed once.
		tun.change("", true)
		gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "reconnecting" })
		gatewaySetClock(clock, clock.Now().Add(15*time.Second))
		close(pending.fire)
		_ = clock.next(t)
		if state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" }); state.Node != "c" {
			t.Fatalf("failover after two failed start rounds went to %s", state.Node)
		}
		cancel()
		if err := awaitGateway(t, done); err != nil {
			t.Fatal(err)
		}
	})
	for _, interrupted := range []bool{false, true} {
		t.Run(fmt.Sprint("ten healthy minutes in run, interrupted=", interrupted), func(t *testing.T) {
			options, manager, tun, clock := gatewayOptions(t)
			nodes := gatewayNodes("x", "z", "y")
			nodes[2] = gatewayWithRelay(nodes[2])
			tun.relay = gatewayRelay
			manager.nodes = nodes[:1]
			gatewaySaveAccess(t, options.Store, "x", false)
			tun.down = []string{gatewayServer(0)}
			options.Notify = func() error { return nil }
			cancel, done := runGateway(t, options)
			pending := clock.next(t)
			tun.mu.Lock()
			tun.down = nil
			tun.mu.Unlock()
			close(pending.fire)
			pending = clock.next(t)
			manager.mu.Lock()
			manager.nodes = nodes
			if interrupted {
				// x reconnects 9m51s into its healthy period and recovers during the same catalog request.
				healthy := clock.Now()
				manager.during = func() {
					manager.mu.Lock()
					manager.during = nil
					manager.mu.Unlock()
					gatewaySetClock(clock, healthy.Add(9*time.Minute+51*time.Second))
					tun.change("", true)
					gatewaySetClock(clock, healthy.Add(10*time.Minute+time.Second))
					tun.change("A", false)
				}
			}
			manager.mu.Unlock()
			// x, paused by its failed start, stays healthy for ten minutes without tunnel events.
			if !interrupted {
				gatewaySetClock(clock, clock.Now().Add(10*time.Minute))
			}
			close(pending.fire)
			pending = clock.next(t)
			// x fails and so does z; y takes over. When y fails, x and z have equal fresh pauses only if
			// the healthy period cleared x's, and then x comes first in the catalog; otherwise x's pause doubled.
			tun.mu.Lock()
			// y answers only through its relay: z fails the full pass before y takes over.
			tun.down = []string{gatewayServer(1), gatewayServer(2)}
			tun.mu.Unlock()
			wants := []string{"y", "x"}
			if interrupted {
				wants = []string{"y", "z"}
			}
			for _, want := range wants {
				tun.change("", true)
				gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "reconnecting" })
				gatewaySetClock(clock, clock.Now().Add(15*time.Second))
				close(pending.fire)
				pending = clock.next(t)
				if state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" }); state.Node != want {
					t.Fatalf("failover went to %s, want %s", state.Node, want)
				}
				tun.mu.Lock()
				tun.down = nil
				tun.mu.Unlock()
			}
			cancel()
			if err := awaitGateway(t, done); err != nil {
				t.Fatal(err)
			}
		})
	}
	// Ten failed rounds in one reconnect pause each node once in Run as well.
	t.Run("once per reconnect in run", func(t *testing.T) {
		options, manager, tun, clock := gatewayOptions(t)
		nodes := gatewayNodes("x", "y", "z", "w")
		manager.nodes = nodes[:3]
		gatewaySaveAccess(t, options.Store, "x", false)
		options.Notify = func() error { return nil }
		cancel, done := runGateway(t, options)
		pending := clock.next(t)
		tun.mu.Lock()
		tun.down = []string{gatewayServer(1), gatewayServer(2)}
		tun.mu.Unlock()
		tun.change("", true)
		gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "reconnecting" })
		gatewaySetClock(clock, clock.Now().Add(15*time.Second))
		// z leaves the catalog after the first rounds, so only x and y fail in all ten.
		for round := 0; round < 10; round++ {
			close(pending.fire)
			pending = clock.next(t)
			if round == 0 {
				manager.mu.Lock()
				manager.nodes = nodes[:2]
				manager.mu.Unlock()
			}
		}
		// w joins and takes over; when it fails, x, y and z share one ten-minute pause and x comes first.
		manager.mu.Lock()
		manager.nodes = nodes
		manager.mu.Unlock()
		for range 2 {
			close(pending.fire)
			pending = clock.next(t)
		}
		if state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" }); state.Node != "w" {
			t.Fatalf("w did not take over: %+v", state)
		}
		tun.mu.Lock()
		tun.down = nil
		tun.mu.Unlock()
		tun.change("", true)
		gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "reconnecting" })
		gatewaySetClock(clock, clock.Now().Add(15*time.Second))
		close(pending.fire)
		_ = clock.next(t)
		if state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" }); state.Node != "x" {
			t.Fatalf("after ten failed rounds the failover went to %s", state.Node)
		}
		cancel()
		if err := awaitGateway(t, done); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("once per reconnect", func(t *testing.T) {
		options, _, tun, clock := gatewayOptions(t)
		options.FailoverAfter = 45 * time.Second
		nodes := gatewayNodes("first", "second", "third")
		status, err := newStatus(options.StatusPath, "test", time.Minute, clock.Now)
		if err != nil {
			t.Fatal(err)
		}
		r := &runner{options: options, status: status, lifetime: context.Background(), choice: nodechoice.Failover{Penalties: nodechoice.Penalties{}},
			policy: daemon.ManagedConnection{Store: options.Store, Tunnel: tun, Now: clock.Now}, node: nodes[0], found: access.Candidates{Nodes: nodes}}
		tun.down = []string{gatewayServer(1), gatewayServer(2)}
		for _, want := range []time.Duration{10 * time.Minute, 20 * time.Minute} {
			tun.mu.Lock()
			tun.reconnecting, tun.configs = true, nil
			tun.mu.Unlock()
			r.track(false)
			gatewaySetClock(clock, clock.Now().Add(45*time.Second))
			for round := 0; round < 10; round++ {
				if tried, err := r.failover(); !tried || err != nil {
					t.Fatalf("round %d: tried=%v %v", round, tried, err)
				}
				gatewaySetClock(clock, clock.Now().Add(15*time.Second))
			}
			tun.mu.Lock()
			first, second := string(tun.configs[0]), string(tun.configs[1])
			tun.reconnecting = false
			tun.mu.Unlock()
			r.track(false)
			for _, node := range nodes {
				if r.choice.Penalties[node.ID].Length != want {
					t.Fatalf("%s paused %v after a reconnect of 10 failed rounds, want %v", node.ID, r.choice.Penalties[node.ID].Length, want)
				}
			}
			if !strings.Contains(first, gatewayServer(1)) || !strings.Contains(second, gatewayServer(2)) {
				t.Fatal("failover order changed within the reconnect")
			}
		}
	})
	t.Run("catalog liveness", func(t *testing.T) {
		now := time.Unix(2_000_000_000, 0)
		offline := false
		nodes := gatewayNodes("first", "second", "third")
		nodes[0].Online = &offline
		p := nodechoice.Penalties{}
		p.Fail("third", now)
		for _, c := range []struct {
			name  string
			found access.Candidates
			pin   string
			want  []string
		}{
			{"live before offline before paused", access.Candidates{Nodes: nodes}, "", []string{"second", "first", "third"}},
			{"offline before paused without live", access.Candidates{Nodes: []access.CatalogNode{nodes[0], nodes[2]}}, "", []string{"first", "third"}},
			{"pinned offline", access.Candidates{Nodes: nodes}, "first", []string{"first"}},
			{"cached liveness is ignored", access.Candidates{Nodes: nodes, Cached: true}, "", []string{"first", "second", "third"}},
		} {
			t.Run(c.name, func(t *testing.T) {
				ids := []string{}
				for _, node := range nodechoice.Plan(c.found, c.pin, "", p, now) {
					ids = append(ids, node.ID)
				}
				if !reflect.DeepEqual(ids, c.want) {
					t.Fatalf("plan %v, want %v", ids, c.want)
				}
			})
		}
		// Reused startup measurements cannot turn an offline node into a latency winner.
		nodes[0].Online, nodes[1].Online = nil, &offline
		plan := nodechoice.Plan(access.Candidates{Nodes: nodes[:2]}, "", "", nil, now)
		won := nodechoice.Prefer(plan, nodechoice.NodeID, nodechoice.Online, "first",
			map[string]time.Duration{"first": 220 * time.Millisecond, "second": 50 * time.Millisecond}, nil, now,
			func(access.CatalogNode) bool { return true })
		if won || plan[0].ID != "first" {
			t.Fatalf("offline node won a reused measurement: won=%v plan=%v", won, plan)
		}
		// Replacing an offline saved node is not a latency win, even with two live alternatives.
		nodes[0].Online, nodes[1].Online = &offline, nil
		plan = nodechoice.Plan(access.Candidates{Nodes: nodes}, "", "", nil, now)
		won = nodechoice.Prefer(plan, nodechoice.NodeID, nodechoice.Online, "first",
			map[string]time.Duration{"second": 220 * time.Millisecond, "third": 50 * time.Millisecond}, nil, now,
			func(access.CatalogNode) bool { return true })
		if won || plan[0].ID != "second" {
			t.Fatalf("offline saved node caused a latency win: won=%v plan=%v", won, plan)
		}
	})
	now := time.Unix(2_000_000_000, 0)
	order := func(p nodechoice.Penalties, at time.Duration) []string {
		plan := []candidate{}
		for _, node := range gatewayNodes("first", "second", "third") {
			plan = append(plan, candidate{full: node, node: node})
		}
		nodechoice.Order(p, plan, candidateID, candidateOnline, now.Add(at))
		ids := []string{}
		for _, next := range plan {
			ids = append(ids, next.full.ID)
		}
		return ids
	}
	p := nodechoice.Penalties{}
	p.Fail("first", now)
	if got := order(p, 0); !reflect.DeepEqual(got, []string{"second", "third", "first"}) {
		t.Fatalf("a failed node goes last: %v", got)
	}
	p.Fail("third", now.Add(time.Minute))
	p.Fail("second", now.Add(2*time.Minute))
	if got := order(p, 3*time.Minute); !reflect.DeepEqual(got, []string{"first", "third", "second"}) {
		t.Fatalf("all paused: %v", got)
	}
	if got := order(p, 10*time.Minute+30*time.Second); !reflect.DeepEqual(got, []string{"first", "third", "second"}) {
		t.Fatalf("an expired pause goes first: %v", got)
	}
	p.Fail("first", now.Add(time.Hour))
	if p["first"].Length != 20*time.Minute || !p["first"].Until.Equal(now.Add(80*time.Minute)) {
		t.Fatalf("a repeated failure doubles the pause: %+v", p["first"])
	}
	for i := 0; i < 8; i++ {
		p.Fail("first", now)
	}
	if p["first"].Length != 6*time.Hour {
		t.Fatalf("pause cap = %v", p["first"].Length)
	}
	tun := newGatewayTunnel()
	clock := newGatewayClock()
	r := &runner{options: Options{Tunnel: tun, Now: clock.Now}, choice: nodechoice.Failover{Penalties: p}, node: access.CatalogNode{ID: "first"}}
	advance := func(d time.Duration) { gatewaySetClock(clock, clock.Now().Add(d)); r.track(false) }
	advance(0)
	advance(9 * time.Minute)
	tun.reconnecting = true
	advance(time.Minute)
	tun.reconnecting = false
	advance(time.Second)
	advance(10*time.Minute - time.Second)
	if _, ok := p["first"]; !ok {
		t.Fatal("an interrupted healthy period cleared the pause")
	}
	advance(time.Second)
	if _, ok := p["first"]; ok || len(p) != 2 {
		t.Fatalf("ten healthy minutes kept the pause: %+v", p)
	}
}

func TestGatewayPinnedNodeNeverMoves(t *testing.T) {
	for _, pin := range []string{"flag", "store"} {
		t.Run(pin, func(t *testing.T) {
			options, manager, tun, clock := gatewayOptions(t)
			manager.nodes = gatewayNodes("first", "second")
			if pin == "flag" {
				options.Node = "first"
				gatewaySaveAccess(t, options.Store, "second", false)
			} else {
				gatewaySaveAccess(t, options.Store, "first", true)
			}
			tun.down = []string{gatewayServer(0)}
			options.Notify = func() error { return nil }
			cancel, done := runGateway(t, options)
			pending := clock.next(t)
			state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connecting" && s.Error != nil })
			if starts, _, _ := gatewayCounts(tun); starts != 1 || pending.duration != 5*time.Second || state.NodeSelection != "pinned" {
				t.Fatalf("pinned start: starts=%d wait=%v state=%+v", starts, pending.duration, state)
			}
			tun.mu.Lock()
			tun.down = nil
			tun.mu.Unlock()
			close(pending.fire)
			pending = clock.next(t)
			tun.change("", true)
			gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "reconnecting" && s.Node == "first" })
			gatewaySetClock(clock, clock.Now().Add(time.Hour))
			close(pending.fire)
			pending = clock.next(t)
			state = gatewayState(t, options.StatusPath, func(State) bool { return true })
			starts, stops, restarts := gatewayCounts(tun)
			if starts != 2 || stops != 1 || restarts != 0 || pending.duration != 30*time.Second || state.Node != "first" || len(state.NodeTransitions) != 0 {
				t.Fatalf("pinned failure moved: starts=%d stops=%d restarts=%d wait=%v state=%+v", starts, stops, restarts, pending.duration, state)
			}
			saved, err := options.Store.ReadAccess()
			if err != nil || len(manager.saves) != 0 || (pin == "flag" && (saved.Node != "second" || saved.Pinned)) || (pin == "store" && (saved.Node != "first" || !saved.Pinned)) {
				t.Fatalf("pinned run saved %v: %+v %v", manager.saves, saved, err)
			}
			cancel()
			if err := awaitGateway(t, done); err != nil {
				t.Fatal(err)
			}
		})
	}
	t.Run("missing", func(t *testing.T) {
		options, manager, tun, clock := gatewayOptions(t)
		manager.nodes = gatewayNodes("first", "second")
		options.Node = "missing"
		cancel, done := runGateway(t, options)
		pending := clock.next(t)
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connecting" && s.Error != nil })
		if starts, _, _ := gatewayCounts(tun); starts != 0 || pending.duration != 5*time.Second || *state.Error != "activating" {
			t.Fatalf("missing pinned node: starts=%d wait=%v state=%+v", starts, pending.duration, state)
		}
		cancel()
		if err := awaitGateway(t, done); err != nil {
			t.Fatal(err)
		}
	})
}

// checkRelayConfig checks both ways the core can obtain Hysteria2 settings from a gateway config.
func checkRelayConfig(t *testing.T, config string, relay access.Relay, exit profile.Profile) {
	t.Helper()
	var applied struct {
		Profile   profile.Profile
		Endpoints []struct {
			profile.Profile
			ID, Kind string
		}
	}
	if err := json.Unmarshal([]byte(config), &applied); err != nil {
		t.Fatal(err)
	}
	if len(applied.Endpoints) != 1 || applied.Endpoints[0].Kind != "hysteria2" || applied.Endpoints[0].ID != relay.ID {
		t.Fatalf("expected only relay %s, got %s", relay.ID, config)
	}
	for _, p := range []profile.Profile{applied.Profile, applied.Endpoints[0].Profile} {
		if p.Server != relay.Server || p.Port != relay.Port || p.Password != exit.Password ||
			p.ServerName != exit.ServerName || p.Certificate != exit.Certificate || p.ObfsPassword != exit.ObfsPassword {
			t.Fatalf("wrong relay or exit credentials: %+v", p)
		}
	}
}

func TestGatewayLocalFallback(t *testing.T) {
	options, manager, tun, clock := gatewayOptions(t)
	node := gatewayNode()
	node.Endpoints = []json.RawMessage{
		json.RawMessage(`{"id":"v6","kind":"hysteria2","route_tier":1}`),
		json.RawMessage(`{"id":"A","kind":"hysteria2","route_tier":3,"server":"192.0.2.10","server_port":443,"server_name":"exit.example","password":"ticket","obfs_password":"mask"}`),
		json.RawMessage(`{"id":"B","kind":"vless_reality","route_tier":3,"server":"192.0.2.10"}`),
	}
	manager.nodes = []access.CatalogNode{node}
	options.Node = node.ID
	options.Fallback = access.Relay{ID: "R", Server: "192.0.2.31", Port: 24002}
	options.UDPRetry = time.Minute
	tun.down, tun.relay = []string{node.Profile.Server}, options.Fallback.Server
	cancel, done := runGateway(t, options)
	pending := clock.next(t)
	var cfg struct {
		Endpoints []struct {
			Endpoint
			profile.Profile
		}
	}
	if json.Unmarshal([]byte(gatewayConfig(tun, 0)), &cfg) != nil || len(cfg.Endpoints) != 3 ||
		cfg.Endpoints[0].ID != "A" || cfg.Endpoints[1].ID != "B" || cfg.Endpoints[2].ID != "R" {
		t.Fatal("expected the direct IPv4 endpoints and relay in one core")
	}
	want := cfg.Endpoints[0].Profile
	want.Server, want.Port = tun.relay, options.Fallback.Port
	if cfg.Endpoints[2].Profile != want || endpointID(node.Endpoints[0]) != "v6" {
		t.Fatal("fallback changed exit credentials or mutated the catalog")
	}
	gatewaySetClock(clock, clock.Now().Add(time.Minute))
	close(pending.fire)
	clock.next(t)
	cancel()
	if err := awaitGateway(t, done); err != nil || tun.attempts != 1 || tun.starts != 1 || tun.restarts != 0 {
		t.Fatalf("direct retry: %v attempts=%d starts=%d restarts=%d", err, tun.attempts, tun.starts, tun.restarts)
	}
}

func TestGatewayPinsRelayThroughTicketRenewal(t *testing.T) {
	relays := []access.Relay{{ID: "ru-01", Server: "relay.2lab", Port: 24000}, {ID: "nl-01", Server: "203.0.113.28", Port: 24100}}
	for i, relay := range relays {
		exitID := relays[1-i].ID
		t.Run(relay.ID+" to "+exitID, func(t *testing.T) {
			options, manager, tun, clock := gatewayOptions(t)
			options.Node, options.Relay = exitID, relay.ID
			nodes := gatewayNodes("us-01", exitID)
			nodes[0].Relays = []access.Relay{{ID: relay.ID, Server: relay.Server, Port: relay.Port + 1}}
			exit := nodes[1]
			exit.Profile.Password = exitID + "-ticket"
			exit.Profile.ObfsPassword = exitID + "-mask"
			exit.Profile.ServerName = exitID + ".example.com"
			exit.Profile.Certificate = exitID + "-certificate"
			exit.ExpiresAt = clock.Now().Add(4 * time.Minute).Unix()
			exit.Relays = []access.Relay{{ID: "other", Server: "203.0.113.99", Port: relay.Port}, relay}
			nodes[1] = exit
			manager.nodes = []access.CatalogNode{nodes[0], {ID: exitID}}
			gatewaySaveAccess(t, options.Store, nodes[0].ID, true)
			cancel, done := runGateway(t, options)
			pending := clock.next(t)
			if starts, _, _ := gatewayCounts(tun); starts != 0 {
				t.Fatalf("pending exit started %d transports", starts)
			}
			manager.mu.Lock()
			manager.nodes = nodes
			manager.mu.Unlock()
			close(pending.fire)
			pending = clock.next(t)
			checkRelayConfig(t, gatewayConfig(tun, 0), relay, *exit.Profile)

			// Reconnect past the failover threshold with the exit reported offline, a fresh ticket
			// and no direct endpoints. Even a failed in-place refresh can only restart this pair.
			tun.change("", true)
			gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "reconnecting" })
			gatewaySetClock(clock, clock.Now().Add(time.Minute))
			renewed := *exit.Profile
			renewed.Password += "-renewed"
			offline := false
			exit.Online, exit.Profile, exit.ExpiresAt, exit.Endpoints = &offline, &renewed, exit.ExpiresAt+3600, nil
			manager.mu.Lock()
			manager.nodes = []access.CatalogNode{nodes[0], exit}
			manager.mu.Unlock()
			tun.mu.Lock()
			tun.refreshErrors = 1
			tun.mu.Unlock()
			close(pending.fire)
			pending = clock.next(t)
			checkRelayConfig(t, gatewayConfig(tun, 1), relay, renewed)
			checkRelayConfig(t, gatewayConfig(tun, 2), relay, renewed)

			// Neither another relay nor a direct endpoint with the requested ID can replace this pair.
			exit.Relays = exit.Relays[:1]
			exit.Endpoints = []json.RawMessage{json.RawMessage(fmt.Sprintf(`{"id":%q,"kind":"hysteria2","server":%q}`, relay.ID, exit.Profile.Server))}
			manager.mu.Lock()
			manager.nodes = []access.CatalogNode{nodes[0], exit}
			manager.mu.Unlock()
			close(pending.fire)
			if err := awaitGateway(t, done); err == nil {
				t.Fatal("gateway kept running after the relay was removed")
			}
			cancel()
			if tun.starts != 1 || tun.refreshes != 1 || tun.restarts != 1 || tun.stops != 1 {
				t.Fatalf("starts=%d refreshes=%d restarts=%d stops=%d", tun.starts, tun.refreshes, tun.restarts, tun.stops)
			}
			if prefs, err := options.Store.ReadEndpointPreferences(); err != nil || len(prefs) != 0 {
				t.Fatalf("relay pin changed automatic transport preferences: %v, %v", prefs, err)
			}
		})
	}
	relay := access.Relay{ID: "ru-01", Server: "relay.example.com", Port: 24000}
	for _, replacement := range []access.Relay{
		{ID: relay.ID, Server: "new-relay.example.com", Port: relay.Port},
		{ID: relay.ID, Server: relay.Server, Port: relay.Port + 1},
	} {
		t.Run(fmt.Sprintf("relay moved to %s:%d", replacement.Server, replacement.Port), func(t *testing.T) {
			options, manager, tun, clock := gatewayOptions(t)
			exit := gatewayNode()
			exit.Profile.ServerName = "exit.example.com"
			options.Node, options.Relay = exit.ID, relay.ID
			exit.Relays = []access.Relay{relay}
			manager.set(exit, nil)
			_, done := runGateway(t, options)
			pending := clock.next(t)
			checkRelayConfig(t, gatewayConfig(tun, 0), relay, *exit.Profile)

			exit.Relays = []access.Relay{replacement}
			manager.set(exit, nil)
			close(pending.fire)
			if got := daemon.ErrorCode(awaitGateway(t, done)); got != "start_failed" {
				t.Fatalf("withdrawn relay address returned %q", got)
			}
			if tun.starts != 1 || tun.stops != 1 || tun.restarts != 0 || tun.refreshes != 0 {
				t.Fatalf("after address change: starts=%d stops=%d restarts=%d refreshes=%d", tun.starts, tun.stops, tun.restarts, tun.refreshes)
			}
		})
	}
}

func TestGatewayRenewalAndUDPRetryFollowTheNewNode(t *testing.T) {
	options, manager, tun, clock := gatewayOptions(t)
	options.UDPRetry = 10 * time.Minute
	manager.nodes = gatewayNodes("first", "second")
	gatewaySaveAccess(t, options.Store, "first", false)
	options.Notify = func() error { return nil }
	cancel, done := runGateway(t, options)
	pending := clock.next(t)
	tun.change("B", false)
	gatewayState(t, options.StatusPath, func(s State) bool { return s.Endpoint != nil && s.Endpoint.ID == "B" })
	since := clock.Now()
	tun.change("", true)
	gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "reconnecting" })
	gatewaySetClock(clock, since.Add(15*time.Second))
	close(pending.fire)
	pending = clock.next(t)
	gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" && s.Node == "second" })
	tun.change("B", false)
	switched := clock.Now()
	gatewayState(t, options.StatusPath, func(s State) bool { return s.Endpoint != nil && s.Endpoint.ID == "B" })
	renewed := gatewayNodes("first", "second")
	for i, node := range renewed {
		p := *node.Profile
		p.Password = fmt.Sprintf("renewed-ticket-%d", i)
		renewed[i].Profile, renewed[i].ExpiresAt = &p, node.ExpiresAt+3600
	}
	manager.mu.Lock()
	manager.nodes = renewed
	manager.mu.Unlock()
	close(pending.fire)
	pending = clock.next(t)
	state := gatewayState(t, options.StatusPath, func(s State) bool { return s.TicketExpiresAt != nil && *s.TicketExpiresAt == renewed[1].ExpiresAt })
	tun.mu.Lock()
	refreshes, config := tun.refreshes, string(tun.configs[len(tun.configs)-1])
	tun.mu.Unlock()
	if refreshes != 1 || !strings.Contains(config, "renewed-ticket-1") || !strings.Contains(config, gatewayServer(1)) || state.Node != "second" {
		t.Fatalf("renewal after failover: refreshes=%d state=%+v", refreshes, state)
	}
	gatewaySetClock(clock, switched.Add(options.UDPRetry-pending.duration))
	close(pending.fire)
	pending = clock.next(t)
	state = gatewayState(t, options.StatusPath, func(s State) bool {
		return len(s.Transitions) > 0 && s.Transitions[len(s.Transitions)-1].Reason == "udp_retry"
	})
	tun.mu.Lock()
	attempts := tun.attempts
	tun.mu.Unlock()
	if attempts != 1 || state.UDPRetry.LastAttemptAt == nil || *state.UDPRetry.LastAttemptAt != switched.Add(options.UDPRetry).Unix() {
		t.Fatalf("UDP retry after failover: attempts=%d state=%+v", attempts, state)
	}
	reasons := []string{}
	for _, transition := range state.Transitions {
		reasons = append(reasons, transition.Reason)
	}
	if !reflect.DeepEqual(reasons, []string{"connect", "reconnect", "restart", "reconnect", "udp_retry"}) {
		t.Fatalf("transport transitions = %v", reasons)
	}
	preferences, err := options.Store.ReadEndpointPreferences()
	if err != nil || preferences["first/gateway"] != "B" || preferences["first/gateway/udp_attempt"] != fmt.Sprint(since.UnixMilli()) ||
		preferences["second/gateway"] != "A" || preferences["second/gateway/udp_attempt"] != fmt.Sprint(switched.Add(options.UDPRetry).UnixMilli()) {
		t.Fatalf("endpoint preferences = %v, %v", preferences, err)
	}
	// Back on the first node, the gateway prefers the transport it remembered there.
	tun.change("", true)
	gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "reconnecting" })
	gatewaySetClock(clock, clock.Now().Add(15*time.Second))
	close(pending.fire)
	_ = clock.next(t)
	gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" && s.Node == "first" })
	tun.mu.Lock()
	config = string(tun.configs[len(tun.configs)-1])
	tun.mu.Unlock()
	if !strings.Contains(config, gatewayServer(0)) || !strings.Contains(config, `"preferred_endpoint":"B"`) {
		t.Fatalf("return to the first node ignored its transport: %s", config)
	}
	cancel()
	if err := awaitGateway(t, done); err != nil {
		t.Fatal(err)
	}
}

// gatewayLatency answers a measurement of port 443 of the i-th node's server with its latency; a node without one
// fails. It records the gateway's time of every measurement; hang, while open, keeps measurements from answering,
// and during runs once inside the next measurement.
type gatewayLatency struct {
	mu        sync.Mutex
	now       func() time.Time
	latencies map[string]time.Duration
	calls     map[string][]time.Time
	hang      chan struct{}
	during    func()
}

func newGatewayLatency(now func() time.Time) *gatewayLatency {
	return &gatewayLatency{now: now, latencies: map[string]time.Duration{}, calls: map[string][]time.Time{}}
}
func (l *gatewayLatency) measure(_ context.Context, address string) (time.Duration, error) {
	host, port, err := net.SplitHostPort(address)
	l.mu.Lock()
	l.calls[host] = append(l.calls[host], l.now())
	latency, ok := l.latencies[host]
	hang, during := l.hang, l.during
	l.during = nil
	l.mu.Unlock()
	if during != nil {
		during()
	}
	if hang != nil {
		<-hang
	}
	if err != nil || port != "443" || !ok {
		return 0, errors.New("connection refused")
	}
	return latency, nil
}

// set gives the i-th node a latency in milliseconds; a negative one fails its measurements.
func (l *gatewayLatency) set(milliseconds ...int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	clear(l.latencies)
	for i, ms := range milliseconds {
		if ms >= 0 {
			l.latencies[gatewayServer(i)] = time.Duration(ms) * time.Millisecond
		}
	}
}

// count reports how often the i-th node was measured.
func (l *gatewayLatency) count(i int) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.calls[gatewayServer(i)])
}

// gatewayConfigs lists the node of every configuration the tunnel received, by the index of its server.
func gatewayConfigs(tun *gatewayTunnel) []int {
	tun.mu.Lock()
	defer tun.mu.Unlock()
	result := []int{}
	for _, config := range tun.configs {
		for i := 0; i < 3; i++ {
			if strings.Contains(string(config), `"server":"`+gatewayServer(i)+`"`) {
				result = append(result, i)
				break
			}
		}
	}
	return result
}

// gatewayDrive ends the gateway's waits, while the tunnel carries rate bytes per second, until done reports true
// or limit of the gateway's time has passed; it reports whether done did.
func gatewayDrive(t *testing.T, clock *gatewayClock, tun *gatewayTunnel, pending *gatewayWait, rate uint64, limit time.Duration, done func() bool) bool {
	t.Helper()
	end := clock.Now().Add(limit)
	for !done() {
		if !clock.Now().Before(end) {
			return false
		}
		tun.mu.Lock()
		tun.traffic += rate * uint64(pending.duration.Milliseconds()) / 1000
		tun.mu.Unlock()
		close(pending.fire)
		*pending = clock.next(t)
	}
	return true
}

func TestGatewayStartPrefersAFasterNode(t *testing.T) {
	t.Run("catalog liveness", func(t *testing.T) {
		// Without a pin the first node starts on its direct transports, which come up, whether or not it won.
		for _, c := range []struct {
			name    string
			offline []int
			cached  bool
			pinned  bool
			want    int
			calls   [2]int
			relay   bool
		}{
			{"offline faster node", []int{1}, false, false, 0, [2]int{1, 0}, false},
			{"offline saved node", []int{0}, false, false, 1, [2]int{0, 1}, false},
			{"all offline", []int{0, 1}, false, false, 0, [2]int{0, 0}, false},
			{"pinned offline node", []int{0}, false, true, 0, [2]int{0, 0}, true},
			{"cached offline faster node", []int{1}, true, false, 1, [2]int{1, 1}, false},
		} {
			t.Run(c.name, func(t *testing.T) {
				options, manager, tun, clock := gatewayOptions(t)
				manager.nodes = gatewayNodes("first", "second")
				for i := range manager.nodes {
					manager.nodes[i] = gatewayWithRelay(manager.nodes[i])
				}
				offline := false
				for _, i := range c.offline {
					manager.nodes[i].Online = &offline
				}
				manager.cached = c.cached
				gatewaySaveAccess(t, options.Store, "first", c.pinned)
				latency := newGatewayLatency(clock.Now)
				latency.set(220, 50)
				options.Latency = latency.measure
				options.Notify = func() error { return nil }
				cancel, done := runGateway(t, options)
				_ = clock.next(t)
				state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
				hasRelay := strings.Contains(gatewayConfig(tun, 0), `"server":"`+gatewayRelay+`"`)
				if got := gatewayConfigs(tun); !reflect.DeepEqual(got, []int{c.want}) ||
					latency.count(0) != c.calls[0] || latency.count(1) != c.calls[1] || hasRelay != c.relay || len(state.NodeTransitions) != 0 {
					t.Fatalf("start order %v, measurements %d,%d, relay=%v, state=%+v", got, latency.count(0), latency.count(1), hasRelay, state)
				}
				cancel()
				if err := awaitGateway(t, done); err != nil {
					t.Fatal(err)
				}
			})
		}
	})
	for _, c := range []struct {
		name      string
		latencies []int
		want      []int
	}{
		{"notably faster", []int{220, 50}, []int{1}},
		// Both nodes fail in the first round; the second round neither measures again nor changes the order.
		{"close", []int{60, 50}, []int{0, 1, 0, 1, 0}},
		{"measurement failed", []int{220, -1}, []int{0}},
		{"saved measurement failed", []int{-1, 50}, []int{0}},
		{"by 40% and 50ms", []int{125, 75}, []int{1}},
		{"by 45% but 45ms", []int{100, 55}, []int{0}},
		{"by 100ms but 33%", []int{300, 200}, []int{0}},
	} {
		t.Run(c.name, func(t *testing.T) {
			options, manager, tun, clock := gatewayOptions(t)
			manager.nodes = gatewayNodes("first", "second")
			gatewaySaveAccess(t, options.Store, "first", false)
			latency := newGatewayLatency(clock.Now)
			latency.set(c.latencies...)
			options.Latency = latency.measure
			options.Notify = func() error { return nil }
			if len(c.want) > 1 {
				tun.down = []string{gatewayServer(0), gatewayServer(1)}
			}
			cancel, done := runGateway(t, options)
			pending := clock.next(t)
			if len(c.want) > 1 {
				tun.mu.Lock()
				tun.down = nil
				tun.mu.Unlock()
				close(pending.fire)
				_ = clock.next(t)
			}
			gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
			if got := gatewayConfigs(tun); !reflect.DeepEqual(got, c.want) || latency.count(0) != 1 || latency.count(1) != 1 {
				t.Fatalf("start order %v, want %v; measurements %d, %d", got, c.want, latency.count(0), latency.count(1))
			}
			cancel()
			if err := awaitGateway(t, done); err != nil {
				t.Fatal(err)
			}
		})
	}
	t.Run("faster node paused", func(t *testing.T) {
		options, manager, tun, clock := gatewayOptions(t)
		nodes := gatewayNodes("first", "second")
		// The first round offers only the second node, which fails; the next one offers a choice and measures it.
		manager.nodes = nodes[1:]
		gatewaySaveAccess(t, options.Store, "first", false)
		tun.down = []string{gatewayServer(1)}
		latency := newGatewayLatency(clock.Now)
		latency.set(220, 50)
		options.Latency = latency.measure
		options.Notify = func() error { return nil }
		cancel, done := runGateway(t, options)
		pending := clock.next(t)
		manager.mu.Lock()
		manager.nodes = nodes
		manager.mu.Unlock()
		tun.mu.Lock()
		tun.down = nil
		tun.mu.Unlock()
		close(pending.fire)
		_ = clock.next(t)
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
		if got := gatewayConfigs(tun); !reflect.DeepEqual(got, []int{1, 0}) || state.Node != "first" || latency.count(0) != 1 || latency.count(1) != 1 {
			t.Fatalf("start order %v with the faster node paused, measurements %d, %d: %+v", got, latency.count(0), latency.count(1), state)
		}
		cancel()
		if err := awaitGateway(t, done); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("unanswered", func(t *testing.T) {
		options, manager, tun, clock := gatewayOptions(t)
		manager.nodes = gatewayNodes("first", "second")
		gatewaySaveAccess(t, options.Store, "first", false)
		// The measurements never answer, even when the gateway stops waiting for them.
		latency := newGatewayLatency(clock.Now)
		latency.hang = make(chan struct{})
		defer close(latency.hang)
		options.Latency = latency.measure
		options.Notify = func() error { return nil }
		tun.startEntered, tun.startRelease = make(chan struct{}, 1), make(chan struct{})
		close(tun.startRelease)
		began := time.Now()
		cancel, done := runGateway(t, options)
		defer func() {
			cancel()
			if err := awaitGateway(t, done); err != nil {
				t.Error(err)
			}
		}()
		select {
		case <-tun.startEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("the gateway did not start")
		}
		if elapsed := time.Since(began); elapsed > 2*time.Second+500*time.Millisecond {
			t.Fatalf("the measurements delayed the first start by %v", elapsed)
		}
		_ = clock.next(t)
		if got := gatewayConfigs(tun); !reflect.DeepEqual(got, []int{0}) || latency.count(0) != 1 || latency.count(1) != 1 {
			t.Fatalf("start order %v after unanswered measurements", got)
		}
	})
}

func TestGatewayMovesToAFasterNode(t *testing.T) {
	t.Run("offline nodes cannot win or keep a planned move", func(t *testing.T) {
		options, _, tun, clock := gatewayOptions(t)
		latency := newGatewayLatency(clock.Now)
		latency.set(220, 50)
		options.Latency, options.LatencyWins = latency.measure, 6
		options.LatencyInterval, options.QuietWindow = 5*time.Minute, time.Minute
		status, err := newStatus(options.StatusPath, "test", time.Minute, clock.Now)
		if err != nil {
			t.Fatal(err)
		}
		nodes := gatewayNodes("first", "second")
		offline := false
		nodes[1].Online = &offline
		tun.endpoint = "A"
		r := &runner{options: options, status: status, lifetime: context.Background(),
			choice: nodechoice.Failover{Penalties: nodechoice.Penalties{}},
			policy: daemon.ManagedConnection{Store: options.Store, Tunnel: tun, Now: clock.Now},
			node:   nodes[0], found: access.Candidates{Nodes: nodes},
			move: move{node: "first", due: clock.Now().Add(5 * time.Minute), wins: map[string]int{"second": 6},
				target: "second", sampled: clock.Now().Add(-time.Minute)}}
		// The target went offline after its sixth win, before the next measurement and on a quiet tunnel.
		if err := r.faster(); err != nil {
			t.Fatal(err)
		}
		if r.move.target != "" || len(r.move.wins) != 0 {
			t.Fatalf("offline target kept its plan: %+v", r.move)
		}
		r.move.wins = map[string]int{"second": 5}
		r.compare()
		if r.move.target != "" || len(r.move.wins) != 0 || latency.count(1) != 0 {
			t.Fatalf("offline node won or was measured: move=%+v measurements=%d", r.move, latency.count(1))
		}
		if err := r.moveTo("second"); err != nil {
			t.Fatal(err)
		}
		if _, _, restarts := gatewayCounts(tun); restarts != 0 {
			t.Fatalf("offline target moved the tunnel: restarts=%d", restarts)
		}
		// A node used while offline can become live again without changing its tunnel configuration.
		r.node.Online, nodes[1].Online = &offline, nil
		if err := r.renew(); err != nil {
			t.Fatal(err)
		}
		r.compare()
		if latency.count(0) != 1 || latency.count(1) != 1 || r.move.wins["second"] != 1 {
			t.Fatalf("fresh liveness did not resume measurements: move=%+v measurements=%d,%d", r.move, latency.count(0), latency.count(1))
		}
	})
	t.Run("current node goes offline with a working tunnel", func(t *testing.T) {
		options, manager, tun, clock := gatewayOptions(t)
		manager.nodes = gatewayNodes("first", "second")
		gatewaySaveAccess(t, options.Store, "first", false)
		latency := newGatewayLatency(clock.Now)
		latency.set(220, -1)
		options.Latency = latency.measure
		options.Notify = func() error { return nil }
		cancel, done := runGateway(t, options)
		pending := clock.next(t)
		latency.set(220, 50)
		offline := false
		manager.mu.Lock()
		manager.nodes[0].Online = &offline
		manager.mu.Unlock()
		gatewayDrive(t, clock, tun, &pending, 0, 45*time.Minute, func() bool { return false })
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
		if starts, _, restarts := gatewayCounts(tun); starts != 1 || restarts != 0 || state.Node != "first" || len(state.NodeTransitions) != 0 {
			t.Fatalf("working offline node moved: starts=%d restarts=%d state=%+v", starts, restarts, state)
		}
		cancel()
		if err := awaitGateway(t, done); err != nil {
			t.Fatal(err)
		}
	})
	// setup connects to the saved first node, which measures 220ms; the second one then measures 50ms.
	setup := func(t *testing.T, configure func(*Options, *gatewayAccess)) (Options, *gatewayAccess, *gatewayTunnel, *gatewayClock, *gatewayLatency, *gatewayWait, func()) {
		options, manager, tun, clock := gatewayOptions(t)
		manager.nodes = gatewayNodes("first", "second")
		gatewaySaveAccess(t, options.Store, "first", false)
		latency := newGatewayLatency(clock.Now)
		latency.set(220, -1)
		options.Latency = latency.measure
		options.Notify = func() error { return nil }
		if configure != nil {
			configure(&options, manager)
		}
		cancel, done := runGateway(t, options)
		stopped := false
		stop := func() {
			if !stopped {
				stopped = true
				cancel()
				if err := awaitGateway(t, done); err != nil {
					t.Error(err)
				}
			}
		}
		t.Cleanup(stop)
		pending := clock.next(t)
		latency.set(220, 50)
		return options, manager, tun, clock, latency, &pending, stop
	}
	// rounds counts the measurements since the start, which measured the first node once.
	rounds := func(latency *gatewayLatency) func(int) func() bool {
		return func(n int) func() bool { return func() bool { return latency.count(0)-1 >= n } }
	}
	restarted := func(tun *gatewayTunnel, n int) func() bool {
		return func() bool { _, _, restarts := gatewayCounts(tun); return restarts >= n }
	}
	t.Run("six measurements", func(t *testing.T) {
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		stderr := os.Stderr
		os.Stderr = writer
		defer func() { os.Stderr = stderr; _ = writer.Close(); _ = reader.Close() }()
		options, _, tun, clock, latency, pending, stop := setup(t, nil)
		connected := clock.Now()
		after := rounds(latency)
		// 19 kB/s in both directions together is under the limit of 20 KiB/s.
		if !gatewayDrive(t, clock, tun, pending, 19_000, time.Hour, after(5)) {
			t.Fatal("five measurements did not follow")
		}
		if _, _, restarts := gatewayCounts(tun); restarts != 0 {
			t.Fatalf("five measurements moved the tunnel: restarts=%d", restarts)
		}
		if !gatewayDrive(t, clock, tun, pending, 19_000, 10*time.Minute, after(6)) {
			t.Fatal("the sixth measurement did not follow")
		}
		// The measurements follow the connection by 5, 10, ... 30 minutes.
		latency.mu.Lock()
		measured := append([]time.Time{}, latency.calls[gatewayServer(0)][1:]...)
		latency.mu.Unlock()
		for i, at := range measured {
			if !at.Equal(connected.Add(time.Duration(i+1) * 5 * time.Minute)) {
				t.Fatalf("measurements %v after the connection at %v", measured, connected)
			}
		}
		if !gatewayDrive(t, clock, tun, pending, 19_000, 2*time.Minute, restarted(tun, 1)) {
			t.Fatal("the planned move did not follow on a quiet tunnel")
		}
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
		starts, stops, restarts := gatewayCounts(tun)
		want := []NodeTransition{{Seq: 1, At: connected.Add(31 * time.Minute).Unix(), From: "first", To: "second", Reason: "faster"}}
		if starts != 1 || stops != 0 || restarts != 1 || state.Node != "second" || !reflect.DeepEqual(state.NodeTransitions, want) ||
			!reflect.DeepEqual(state.Servers, []string{gatewayServer(1)}) || !reflect.DeepEqual(gatewayConfigs(tun), []int{0, 1}) {
			t.Fatalf("planned move: starts=%d stops=%d restarts=%d state=%+v", starts, stops, restarts, state)
		}
		if saved, err := options.Store.ReadAccess(); err != nil || saved.Node != "second" || saved.Pinned {
			t.Fatalf("current node = %+v, %v", saved, err)
		}
		stop()
		os.Stderr = stderr
		_ = writer.Close()
		logs, err := io.ReadAll(reader)
		if err != nil || strings.Count(string(logs), "\n") != 2 || !strings.HasPrefix(string(logs), "faster_node_planned: ") ||
			!strings.Contains(string(logs), "\nfaster_node: ") || strings.Contains(string(logs), "198.51.100") || strings.Contains(string(logs), "secret") {
			t.Fatalf("planned move logs = %q, error=%v", logs, err)
		}
	})
	t.Run("series interrupted", func(t *testing.T) {
		_, _, tun, clock, latency, pending, _ := setup(t, nil)
		after := rounds(latency)
		// Six measurements plan the move, which waits while the tunnel is busy.
		gatewayDrive(t, clock, tun, pending, 50_000, time.Hour, after(6))
		// 200ms is not notably faster than 220ms: the planned move is dropped and the count starts again.
		latency.set(220, 200)
		gatewayDrive(t, clock, tun, pending, 50_000, 10*time.Minute, after(7))
		latency.set(220, 50)
		if !gatewayDrive(t, clock, tun, pending, 0, time.Hour, after(13)) {
			t.Fatal("measurements did not follow")
		}
		if _, _, restarts := gatewayCounts(tun); restarts != 0 {
			t.Fatalf("an interrupted series moved the tunnel: restarts=%d", restarts)
		}
		planned := clock.Now()
		if !gatewayDrive(t, clock, tun, pending, 0, 2*time.Minute, restarted(tun, 1)) || !clock.Now().Equal(planned.Add(time.Minute)) {
			t.Fatalf("six measurements after the interruption did not move the tunnel a minute later")
		}
	})
	t.Run("two nodes take turns", func(t *testing.T) {
		_, _, tun, clock, latency, pending, _ := setup(t, func(_ *Options, manager *gatewayAccess) {
			manager.nodes = gatewayNodes("first", "second", "third")
		})
		after := rounds(latency)
		// The second and the third node are notably faster in turns, so neither wins six measurements in a row.
		for round := 1; round <= 12; round++ {
			if round%2 == 1 {
				latency.set(220, 50, 200)
			} else {
				latency.set(220, 200, 50)
			}
			gatewayDrive(t, clock, tun, pending, 0, 10*time.Minute, after(round))
		}
		gatewayDrive(t, clock, tun, pending, 0, 2*time.Minute, func() bool { return false })
		if _, _, restarts := gatewayCounts(tun); restarts != 0 {
			t.Fatalf("measurements won in turns moved the tunnel: restarts=%d", restarts)
		}
	})
	t.Run("busy tunnel", func(t *testing.T) {
		options, _, tun, clock, latency, pending, _ := setup(t, nil)
		// 20 KiB/s in both directions together is not under the limit of 20 KiB/s.
		const busy = 20 << 10
		gatewayDrive(t, clock, tun, pending, busy, time.Hour, rounds(latency)(6))
		// The tunnel's traffic is read every minute from the sixth measurement on.
		read := clock.Now().Add(5 * time.Minute)
		if gatewayDrive(t, clock, tun, pending, busy, 5*time.Minute, restarted(tun, 1)) || !clock.Now().Equal(read) {
			t.Fatal("the tunnel moved while it carried 20 KiB/s")
		}
		if !gatewayDrive(t, clock, tun, pending, 0, time.Minute, restarted(tun, 1)) {
			t.Fatal("the tunnel did not move within a minute after its traffic stopped")
		}
		if state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" }); state.Node != "second" {
			t.Fatalf("after the traffic stopped: %+v", state)
		}
	})
	t.Run("slow catalog requests", func(t *testing.T) {
		_, manager, tun, clock, latency, pending, _ := setup(t, nil)
		// Every catalog request takes 10s, through which the tunnel keeps carrying 19 kB/s, so readings lie 70s apart.
		const quiet = 19_000
		manager.mu.Lock()
		manager.during = func() {
			gatewaySetClock(clock, clock.Now().Add(10*time.Second))
			tun.mu.Lock()
			tun.traffic += 10 * quiet
			tun.mu.Unlock()
		}
		manager.mu.Unlock()
		gatewayDrive(t, clock, tun, pending, quiet, time.Hour, rounds(latency)(6))
		planned := clock.Now()
		if !gatewayDrive(t, clock, tun, pending, quiet, 2*time.Minute, restarted(tun, 1)) {
			t.Fatalf("no move in the first window after the planned one, %v later", clock.Now().Sub(planned))
		}
	})
	t.Run("slow measurement", func(t *testing.T) {
		_, _, tun, clock, latency, pending, _ := setup(t, nil)
		// 21 kB/s is over the limit; the sixth measurement takes 1.9s, through which the traffic goes on.
		const busy = 21_000
		gatewayDrive(t, clock, tun, pending, busy, time.Hour, rounds(latency)(5))
		latency.mu.Lock()
		latency.during = func() {
			gatewaySetClock(clock, clock.Now().Add(1900*time.Millisecond))
			tun.mu.Lock()
			tun.traffic += busy * 19 / 10
			tun.mu.Unlock()
		}
		latency.mu.Unlock()
		gatewayDrive(t, clock, tun, pending, busy, 10*time.Minute, rounds(latency)(6))
		if gatewayDrive(t, clock, tun, pending, busy, 5*time.Minute, restarted(tun, 1)) {
			t.Fatalf("the tunnel moved at 21 kB/s, %v after the slow measurement", clock.Now())
		}
	})
	t.Run("an hour between moves", func(t *testing.T) {
		options, _, tun, clock, latency, pending, _ := setup(t, nil)
		gatewayDrive(t, clock, tun, pending, 0, time.Hour, restarted(tun, 1))
		latency.set(50, 220)
		if !gatewayDrive(t, clock, tun, pending, 0, 2*time.Hour, restarted(tun, 2)) {
			t.Fatal("the second move did not follow")
		}
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
		if len(state.NodeTransitions) != 2 || state.Node != "first" || state.NodeTransitions[1].Reason != "faster" ||
			state.NodeTransitions[1].At != state.NodeTransitions[0].At+3600 {
			t.Fatalf("moves an hour apart: %+v", state)
		}
	})
	for _, kind := range []string{"pinned by flag", "pinned in the store", "reconnecting", "cached catalog"} {
		t.Run(kind, func(t *testing.T) {
			options, _, tun, clock, _, pending, _ := setup(t, func(options *Options, manager *gatewayAccess) {
				switch kind {
				case "pinned by flag":
					options.Node = "first"
				case "pinned in the store":
					gatewaySaveAccess(t, options.Store, "first", true)
				case "reconnecting":
					options.FailoverAfter, options.FailoverOfflineAfter = 24*time.Hour, 24*time.Hour
				case "cached catalog":
					manager.cached = true
				}
			})
			if kind == "reconnecting" {
				tun.change("", true)
				gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "reconnecting" })
			}
			gatewayDrive(t, clock, tun, pending, 0, 45*time.Minute, func() bool { return false })
			state := gatewayState(t, options.StatusPath, func(State) bool { return true })
			if starts, _, restarts := gatewayCounts(tun); starts != 1 || restarts != 0 || state.Node != "first" || len(state.NodeTransitions) != 0 {
				t.Fatalf("%s: starts=%d restarts=%d state=%+v", kind, starts, restarts, state)
			}
		})
	}
	for _, kind := range []string{"pinned during the measurement", "controller lost"} {
		t.Run(kind+" while the move waits", func(t *testing.T) {
			options, manager, tun, clock, latency, pending, _ := setup(t, nil)
			gatewayDrive(t, clock, tun, pending, 50_000, time.Hour, rounds(latency)(6))
			gatewayDrive(t, clock, tun, pending, 50_000, 4*time.Minute, func() bool { return false })
			// The traffic stops, so the next measurement comes with a quiet minute.
			var pinned error
			if kind == "controller lost" {
				manager.mu.Lock()
				manager.cached = true
				manager.mu.Unlock()
			} else {
				latency.mu.Lock()
				latency.during = func() {
					pinned = options.Store.SaveAccess(access.DeviceAccess{Installation: "installation", Token: "secret-token", Device: "device", Node: "first", Pinned: true})
				}
				latency.mu.Unlock()
			}
			gatewayDrive(t, clock, tun, pending, 0, 10*time.Minute, func() bool { return false })
			state := gatewayState(t, options.StatusPath, func(State) bool { return true })
			if _, _, restarts := gatewayCounts(tun); pinned != nil || restarts != 0 || state.Node != "first" || len(state.NodeTransitions) != 0 {
				t.Fatalf("%s: restarts=%d pin=%v state=%+v", kind, restarts, pinned, state)
			}
		})
	}
	t.Run("restart failed", func(t *testing.T) {
		options, _, tun, clock, latency, pending, _ := setup(t, nil)
		tun.mu.Lock()
		tun.restartErrors = 1
		tun.mu.Unlock()
		gatewayDrive(t, clock, tun, pending, 0, time.Hour, restarted(tun, 1))
		failed, measured := clock.Now(), latency.count(1)
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
		if state.Node != "first" || len(state.NodeTransitions) != 0 || !reflect.DeepEqual(state.Servers, []string{gatewayServer(0)}) {
			t.Fatalf("failed planned move: %+v", state)
		}
		// The move is dropped and the second node paused for ten minutes, so the measurements 4m and 9m later skip it.
		// It wins the six from 14m on, and the move follows a minute after the sixth.
		gatewayDrive(t, clock, tun, pending, 0, 9*time.Minute+30*time.Second, func() bool { return false })
		if latency.count(1) != measured {
			t.Fatalf("the paused node was measured %d times", latency.count(1)-measured)
		}
		if !gatewayDrive(t, clock, tun, pending, 0, time.Hour, restarted(tun, 2)) || !clock.Now().Equal(failed.Add(40*time.Minute)) {
			t.Fatalf("the move followed %v after the failed one", clock.Now().Sub(failed))
		}
		if state = gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" }); state.Node != "second" {
			t.Fatalf("after the failed move: %+v", state)
		}
	})
	for _, offline := range []bool{false, true} {
		t.Run(fmt.Sprint("node fails while the move waits, offline=", offline), func(t *testing.T) {
			options, manager, tun, clock, latency, pending, _ := setup(t, nil)
			gatewayDrive(t, clock, tun, pending, 50_000, time.Hour, rounds(latency)(6))
			gatewayDrive(t, clock, tun, pending, 50_000, 4*time.Minute, func() bool { return false })
			// The node fails during the next measurement, which comes with a quiet minute.
			var since time.Time
			latency.mu.Lock()
			latency.during = func() {
				if offline {
					manager.mu.Lock()
					manager.cached = true
					manager.mu.Unlock()
				}
				since = clock.Now()
				tun.change("", true)
			}
			latency.mu.Unlock()
			threshold := 45 * time.Second
			if offline {
				threshold = 3 * time.Minute
			}
			if !gatewayDrive(t, clock, tun, pending, 0, time.Minute+threshold+30*time.Second, restarted(tun, 1)) {
				t.Fatal("the failover did not follow")
			}
			gatewayDrive(t, clock, tun, pending, 0, 10*time.Minute, func() bool { return false })
			state := gatewayState(t, options.StatusPath, func(State) bool { return true })
			want := []NodeTransition{{Seq: 1, At: since.Add(threshold).Unix(), From: "first", To: "second", Reason: "unreachable"}}
			if _, _, restarts := gatewayCounts(tun); restarts != 1 || state.Node != "second" || !reflect.DeepEqual(state.NodeTransitions, want) {
				t.Fatalf("failover during a planned move: restarts=%d state=%+v", restarts, state)
			}
		})
	}
}

func TestGatewayDialLatency(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	measure := nodechoice.DialLatency(nil)
	if latency, err := measure(context.Background(), listener.Addr().String()); err != nil || latency <= 0 {
		t.Fatalf("local listener: %v, %v", latency, err)
	}
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := closed.Addr().String()
	_ = closed.Close()
	if _, err := measure(context.Background(), address); err == nil {
		t.Fatal("a closed port answered")
	}
	// The socket is ready only after the deadline, as a connection that takes too long.
	slow := nodechoice.DialLatency(func(string, string, syscall.RawConn) error { time.Sleep(100 * time.Millisecond); return nil })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := slow(ctx, listener.Addr().String()); err == nil {
		t.Fatal("a connection past its deadline answered")
	}
}

// gatewayRelay is the server of a relay endpoint, which reaches a node through another host.
const gatewayRelay = "203.0.113.50"

func gatewayWithRelay(node access.CatalogNode) access.CatalogNode {
	node.Endpoints = append(append([]json.RawMessage{}, node.Endpoints...), json.RawMessage(`{"id":"R","kind":"vless_reality","server":"`+gatewayRelay+`","uuid":"secret-uuid"}`))
	return node
}

func gatewayConfig(tun *gatewayTunnel, i int) string {
	tun.mu.Lock()
	defer tun.mu.Unlock()
	if i < 0 {
		i += len(tun.configs)
	}
	if i < 0 || i >= len(tun.configs) {
		return ""
	}
	return string(tun.configs[i])
}

func TestGatewayLatencyWinsOnlyOnDirectTransports(t *testing.T) {
	relayed := func(config string) bool { return strings.Contains(config, `"server":"`+gatewayRelay+`"`) }
	restarted := func(tun *gatewayTunnel, n int) func() bool {
		return func() bool { _, _, restarts := gatewayCounts(tun); return restarts >= n }
	}
	// resolving runs inside the next name lookup.
	var hooks sync.Mutex
	var resolving func()
	// run starts the gateway on the nodes, the first one saved, with the given latencies and down servers.
	run := func(t *testing.T, nodes []access.CatalogNode, down []string, latencies ...int) (Options, *gatewayTunnel, *gatewayClock, *gatewayLatency, *gatewayWait) {
		options, manager, tun, clock := gatewayOptions(t)
		manager.nodes = nodes
		gatewaySaveAccess(t, options.Store, "first", false)
		latency := newGatewayLatency(clock.Now)
		latency.set(latencies...)
		options.Latency = latency.measure
		options.Resolve = func(_ context.Context, host string) ([]net.IP, error) {
			hooks.Lock()
			hook := resolving
			resolving = nil
			hooks.Unlock()
			if hook != nil {
				hook()
			}
			if host == "second.example" {
				return []net.IP{net.ParseIP(gatewayServer(1))}, nil
			}
			return nil, errors.New("unknown host")
		}
		options.Notify = func() error { return nil }
		tun.down, tun.relay = down, gatewayRelay
		cancel, done := runGateway(t, options)
		t.Cleanup(func() {
			cancel()
			if err := awaitGateway(t, done); err != nil {
				t.Error(err)
			}
		})
		pending := clock.next(t)
		return options, tun, clock, latency, &pending
	}
	t.Run("start", func(t *testing.T) {
		nodes := gatewayNodes("first", "second", "third")
		nodes[0], nodes[1] = gatewayWithRelay(nodes[0]), gatewayWithRelay(nodes[1])
		// The second node's own server does not answer, but its relay would; the saved node comes up next, on its
		// direct transports too.
		options, tun, clock, _, pending := run(t, nodes, []string{gatewayServer(1)}, 220, 50)
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
		want := []NodeTransition{{Seq: 1, At: clock.Now().Unix(), From: "second", To: "first", Reason: "start_failed"}}
		if relayed(gatewayConfig(tun, 0)) || !reflect.DeepEqual(gatewayConfigs(tun), []int{1, 0}) || relayed(gatewayConfig(tun, 1)) ||
			state.Node != "first" || !reflect.DeepEqual(state.NodeTransitions, want) {
			t.Fatalf("start: configs %v, relay in the first %v, state %+v", gatewayConfigs(tun), relayed(gatewayConfig(tun, 0)), state)
		}
		// The second node is paused, so the failover from the first one goes to the third.
		tun.change("", true)
		if !gatewayDrive(t, clock, tun, pending, 0, 2*time.Minute, restarted(tun, 1)) || gatewayConfigs(tun)[2] != 2 {
			t.Fatalf("failover after the start went to %v", gatewayConfigs(tun))
		}
	})
	t.Run("relay and CDN only", func(t *testing.T) {
		nodes := gatewayNodes("first", "second")
		nodes[1].Endpoints = []json.RawMessage{json.RawMessage(`{"id":"R","kind":"vless_reality","server":"` + gatewayRelay + `","uuid":"secret-uuid"}`),
			json.RawMessage(`{"id":"cdn","kind":"vless_xhttp_cdn","server":"` + gatewayServer(1) + `","uuid":"secret-uuid"}`)}
		options, tun, _, _, _ := run(t, nodes, nil, 220, 50)
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
		if !reflect.DeepEqual(gatewayConfigs(tun), []int{0}) || state.Node != "first" || len(state.NodeTransitions) != 0 {
			t.Fatalf("a node without direct transports won: configs %v, state %+v", gatewayConfigs(tun), state)
		}
	})
	// The second node becomes notably faster after the start; its transport A names its server, which resolves.
	moving := func(t *testing.T, down []string) (Options, *gatewayTunnel, *gatewayClock, *gatewayLatency, *gatewayWait) {
		nodes := gatewayNodes("first", "second")
		nodes[1] = gatewayWithRelay(nodes[1])
		nodes[1].Endpoints[0] = json.RawMessage(`{"id":"A","kind":"hysteria2","server":"second.example"}`)
		options, tun, clock, latency, pending := run(t, nodes, down, 220, -1)
		latency.set(220, 50)
		return options, tun, clock, latency, pending
	}
	t.Run("planned move fails on direct transports", func(t *testing.T) {
		options, tun, clock, latency, pending := moving(t, []string{gatewayServer(1)})
		gatewayDrive(t, clock, tun, pending, 0, time.Hour, restarted(tun, 1))
		measured := latency.count(1)
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
		if config := gatewayConfig(tun, -1); relayed(config) || !strings.Contains(config, `"server":"`+gatewayServer(1)+`"`) || state.Node != "first" || len(state.NodeTransitions) != 0 {
			t.Fatalf("failed planned move: relay %v, state %+v", relayed(config), state)
		}
		// The second node is paused for ten minutes, so the next measurements skip it.
		gatewayDrive(t, clock, tun, pending, 0, 9*time.Minute+30*time.Second, func() bool { return false })
		if latency.count(1) != measured {
			t.Fatalf("the paused node was measured %d times", latency.count(1)-measured)
		}
	})
	t.Run("planned move", func(t *testing.T) {
		options, tun, clock, _, pending := moving(t, nil)
		gatewayDrive(t, clock, tun, pending, 0, time.Hour, restarted(tun, 1))
		// The next catalog requests keep the direct transports: no restart only to bring the relay back.
		gatewayDrive(t, clock, tun, pending, 0, time.Minute, func() bool { return false })
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
		config := gatewayConfig(tun, -1)
		if _, _, restarts := gatewayCounts(tun); restarts != 1 || relayed(config) || !strings.Contains(config, `"id":"A"`) || !strings.Contains(config, `"id":"B"`) ||
			state.Node != "second" || len(state.NodeTransitions) != 1 || state.NodeTransitions[0].Reason != "faster" {
			t.Fatalf("planned move: %d restarts, relay %v, state %+v", restarts, relayed(config), state)
		}
		// A normal configuration change restarts with the full catalog version, including the relay.
		manager := options.Access.(*gatewayAccess)
		manager.mu.Lock()
		updated := *manager.nodes[1].Profile
		updated.Port++
		manager.nodes[1].Profile = &updated
		manager.mu.Unlock()
		gatewayDrive(t, clock, tun, pending, 0, time.Minute, restarted(tun, 2))
		if _, _, restarts := gatewayCounts(tun); restarts != 2 || gatewayConfigs(tun)[2] != 1 || !relayed(gatewayConfig(tun, -1)) {
			t.Fatalf("renewal: %d restarts, configs %v, relay %v", restarts, gatewayConfigs(tun), relayed(gatewayConfig(tun, -1)))
		}
	})
	t.Run("reconnect during the name lookups", func(t *testing.T) {
		options, tun, clock, latency, pending := moving(t, nil)
		gatewayDrive(t, clock, tun, pending, 0, time.Hour, func() bool { return latency.count(0)-1 >= 6 })
		// The next lookup is the planned move's; the tunnel starts reconnecting meanwhile.
		hooks.Lock()
		resolving = func() { tun.change("", true) }
		hooks.Unlock()
		gatewayDrive(t, clock, tun, pending, 0, 2*time.Minute, func() bool { hooks.Lock(); defer hooks.Unlock(); return resolving == nil })
		state := gatewayState(t, options.StatusPath, func(State) bool { return true })
		if _, _, restarts := gatewayCounts(tun); restarts != 0 || len(state.NodeTransitions) != 0 {
			t.Fatalf("a reconnecting tunnel moved for speed: %d restarts, state %+v", restarts, state)
		}
	})
	t.Run("failover", func(t *testing.T) {
		nodes := gatewayNodes("first", "second")
		nodes[1] = gatewayWithRelay(nodes[1])
		options, tun, clock, _, pending := run(t, nodes, nil, -1, -1)
		gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
		// The only other node goes on its direct transports first, although the core would prefer its relay.
		if err := options.Store.SaveEndpointPreferences(map[string]string{"second/gateway": "R"}); err != nil {
			t.Fatal(err)
		}
		tun.change("", true)
		gatewayDrive(t, clock, tun, pending, 0, 2*time.Minute, restarted(tun, 1))
		if _, _, restarts := gatewayCounts(tun); restarts != 1 || relayed(gatewayConfig(tun, 1)) || !strings.Contains(gatewayConfig(tun, 1), `"preferred_endpoint":"R"`) {
			t.Fatalf("the failover gave the second node %q in %d restarts", gatewayConfig(tun, 1), restarts)
		}
	})
}

// A direct transport of any node is better than a relay: the gateway tries every node on its direct transports
// before any on its full set, and leaves a tunnel through a relay for a node with direct transports.
func TestGatewayDirectTransportsFirst(t *testing.T) {
	relayed := func(config string) bool { return strings.Contains(config, `"server":"`+gatewayRelay+`"`) }
	restarted := func(tun *gatewayTunnel, n int) func() bool {
		return func() bool { _, _, restarts := gatewayCounts(tun); return restarts >= n }
	}
	never := func() bool { return false }
	// resolving runs inside the next lookup of resolvingHost; first.example and second.example are the servers of
	// the first and the second node.
	var hooks sync.Mutex
	var resolving func()
	var resolvingHost string
	resolve := func(_ context.Context, host string) ([]net.IP, error) {
		hooks.Lock()
		var hook func()
		if host == resolvingHost {
			hook, resolving, resolvingHost = resolving, nil, ""
		}
		hooks.Unlock()
		if hook != nil {
			hook()
		}
		switch host {
		case "first.example":
			return []net.IP{net.ParseIP(gatewayServer(0))}, nil
		case "second.example":
			return []net.IP{net.ParseIP(gatewayServer(1))}, nil
		}
		return nil, errors.New("unknown host")
	}
	resolveNext := func(host string, hook func()) { hooks.Lock(); resolving, resolvingHost = hook, host; hooks.Unlock() }
	// setup offers the nodes of ids, each with a relay that comes up, and saves the first one. The second node's
	// transport A names its server, so whether it is direct takes a lookup.
	setup := func(t *testing.T, ids ...string) (Options, *gatewayAccess, *gatewayTunnel, *gatewayClock) {
		options, manager, tun, clock := gatewayOptions(t)
		manager.nodes = gatewayNodes(ids...)
		for i := range manager.nodes {
			manager.nodes[i] = gatewayWithRelay(manager.nodes[i])
		}
		if len(ids) > 1 {
			manager.nodes[1].Endpoints[0] = json.RawMessage(`{"id":"A","kind":"hysteria2","server":"second.example"}`)
		}
		gatewaySaveAccess(t, options.Store, ids[0], false)
		options.Notify = func() error { return nil }
		options.Resolve = resolve
		tun.relay = gatewayRelay
		return options, manager, tun, clock
	}
	// down makes the own servers of the nodes of indexes stop answering, and only those.
	down := func(tun *gatewayTunnel, indexes ...int) {
		servers := []string{}
		for _, i := range indexes {
			servers = append(servers, gatewayServer(i))
		}
		tun.mu.Lock()
		tun.down = servers
		tun.mu.Unlock()
	}
	start := func(t *testing.T, options Options, clock *gatewayClock) *gatewayWait {
		cancel, done := runGateway(t, options)
		t.Cleanup(func() {
			cancel()
			if err := awaitGateway(t, done); err != nil {
				t.Error(err)
			}
		})
		pending := clock.next(t)
		gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
		return &pending
	}
	t.Run("IPv6 relay precedes working direct IPv4", func(t *testing.T) {
		for _, failed := range []int{2, 3} {
			options, manager, tun, clock := setup(t, "first", "second")
			manager.nodes[0].Endpoints = []json.RawMessage{
				json.RawMessage(`{"id":"A","kind":"hysteria2","server":"2001:db8::1","route_tier":1}`),
				json.RawMessage(`{"id":"R","kind":"hysteria2","server":"2001:db8::7","route_tier":2}`),
				json.RawMessage(`{"id":"B","kind":"hysteria2","server":"192.0.2.1","route_tier":3}`),
			}
			manager.nodes[1].Endpoints = []json.RawMessage{
				json.RawMessage(`{"id":"A","kind":"hysteria2","server":"2001:db8::2","route_tier":1}`),
			}
			tun.startErrors = failed
			start(t, options, clock)
			want := "2001:db8::7"
			if failed == 3 {
				want = "192.0.2.1"
			}
			for i, address := range []string{"2001:db8::1", "2001:db8::2", want} {
				configIndex := i
				if i == 2 {
					configIndex = failed
				}
				if got := gatewayConfig(tun, configIndex); !strings.Contains(got, `"server":"`+address+`"`) {
					t.Fatalf("attempt %d did not contain %s", configIndex, address)
				}
			}
		}
	})
	t.Run("saved node only through a relay", func(t *testing.T) {
		options, _, tun, clock := setup(t, "first", "second", "third")
		down(tun, 0)
		pending := start(t, options, clock)
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
		if !reflect.DeepEqual(gatewayConfigs(tun), []int{0, 1}) || relayed(gatewayConfig(tun, 0)) || relayed(gatewayConfig(tun, 1)) || state.Node != "second" {
			t.Fatalf("start: configs %v, relay in the saved node's %v, state %+v", gatewayConfigs(tun), relayed(gatewayConfig(tun, 0)), state)
		}
		if saved, err := options.Store.ReadAccess(); err != nil || saved.Node != "second" || saved.Pinned {
			t.Fatalf("current node = %+v, %v", saved, err)
		}
		// The saved node is not paused, so the failover from the second node tries it before the third one,
		// on its direct transports again.
		tun.change("", true)
		gatewayDrive(t, clock, tun, pending, 0, 2*time.Minute, restarted(tun, 1))
		if !reflect.DeepEqual(gatewayConfigs(tun), []int{0, 1, 0, 2}) || relayed(gatewayConfig(tun, 2)) || relayed(gatewayConfig(tun, 3)) {
			t.Fatalf("failover: configs %v", gatewayConfigs(tun))
		}
	})
	t.Run("no direct transport anywhere", func(t *testing.T) {
		options, _, tun, clock := setup(t, "first", "second", "third")
		down(tun, 0, 1, 2)
		began := clock.Now()
		pending := start(t, options, clock)
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
		if starts, _, _ := gatewayCounts(tun); starts != 4 || !reflect.DeepEqual(gatewayConfigs(tun), []int{0, 1, 2, 0}) || relayed(gatewayConfig(tun, 2)) ||
			!relayed(gatewayConfig(tun, 3)) || state.Node != "first" || state.Endpoint == nil || state.Endpoint.ID != "R" {
			t.Fatalf("start: %d starts, configs %v, state %+v", starts, gatewayConfigs(tun), state)
		}
		// The checks of a healthy tunnel on the relay keep the skip: a failover just before 30 minutes skips the
		// direct pass.
		gatewayDrive(t, clock, tun, pending, 0, time.Hour, func() bool { return !clock.Now().Before(began.Add(29 * time.Minute)) })
		tun.change("", true)
		gatewayDrive(t, clock, tun, pending, 0, 2*time.Minute, restarted(tun, 1))
		state = gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
		if _, _, restarts := gatewayCounts(tun); restarts != 1 || gatewayConfigs(tun)[4] != 1 || !relayed(gatewayConfig(tun, 4)) ||
			len(state.NodeTransitions) != 1 || state.NodeTransitions[0].At >= began.Add(30*time.Minute).Unix() {
			t.Fatalf("failover within 30 minutes: %d restarts, configs %v, state %+v", restarts, gatewayConfigs(tun), state)
		}
		// Then it tries the direct transports again; the first node, which the failover left, is paused.
		gatewayDrive(t, clock, tun, pending, 0, time.Hour, func() bool { return !clock.Now().Before(began.Add(30 * time.Minute)) })
		tun.change("", true)
		gatewayDrive(t, clock, tun, pending, 0, 2*time.Minute, restarted(tun, 2))
		if _, _, restarts := gatewayCounts(tun); restarts != 4 || !reflect.DeepEqual(gatewayConfigs(tun)[5:], []int{2, 0, 2}) ||
			relayed(gatewayConfig(tun, 5)) || relayed(gatewayConfig(tun, 6)) || !relayed(gatewayConfig(tun, 7)) {
			t.Fatalf("failover after 30 minutes: %d restarts, configs %v", restarts, gatewayConfigs(tun))
		}
	})
	t.Run("the skip ends on a direct transport", func(t *testing.T) {
		options, _, tun, clock := setup(t, "first", "second", "third")
		down(tun, 0, 1, 2)
		pending := start(t, options, clock)
		// The core finds the first node's direct transport again, and loses it before the next check.
		down(tun)
		tun.change("A", false)
		gatewayState(t, options.StatusPath, func(s State) bool { return s.Endpoint != nil && s.Endpoint.ID == "A" })
		tun.change("", true)
		gatewayDrive(t, clock, tun, pending, 0, 2*time.Minute, restarted(tun, 1))
		if _, _, restarts := gatewayCounts(tun); restarts != 1 || gatewayConfigs(tun)[4] != 1 || relayed(gatewayConfig(tun, 4)) {
			t.Fatalf("failover after a direct transport: %d restarts, configs %v", restarts, gatewayConfigs(tun))
		}
	})
	t.Run("latency winner without direct transports", func(t *testing.T) {
		options, _, tun, clock := setup(t, "first", "second")
		latency := newGatewayLatency(clock.Now)
		latency.set(220, 50)
		options.Latency = latency.measure
		down(tun, 0, 1)
		pending := start(t, options, clock)
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
		if !reflect.DeepEqual(gatewayConfigs(tun), []int{1, 0, 0}) || relayed(gatewayConfig(tun, 0)) || relayed(gatewayConfig(tun, 1)) ||
			!relayed(gatewayConfig(tun, 2)) || state.Node != "first" {
			t.Fatalf("start: configs %v, state %+v", gatewayConfigs(tun), state)
		}
		// The winner is paused for ten minutes, so the measurements skip it.
		gatewayDrive(t, clock, tun, pending, 0, 9*time.Minute+30*time.Second, never)
		if latency.count(1) != 1 {
			t.Fatalf("the paused winner was measured %d times", latency.count(1)-1)
		}
	})
	t.Run("failover", func(t *testing.T) {
		for _, c := range []struct {
			name   string
			cached bool
			after  time.Duration
		}{{"fresh catalog", false, 45 * time.Second}, {"saved catalog", true, 3 * time.Minute}} {
			t.Run(c.name, func(t *testing.T) {
				options, manager, tun, clock := setup(t, "first", "second", "third")
				pending := start(t, options, clock)
				down(tun, 1, 2)
				manager.mu.Lock()
				manager.cached = c.cached
				manager.mu.Unlock()
				began := clock.Now()
				tun.change("", true)
				gatewayDrive(t, clock, tun, pending, 0, 5*time.Minute, restarted(tun, 1))
				state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
				if _, _, restarts := gatewayCounts(tun); restarts != 3 || !reflect.DeepEqual(gatewayConfigs(tun), []int{0, 1, 2, 1}) ||
					relayed(gatewayConfig(tun, 1)) || relayed(gatewayConfig(tun, 2)) || !relayed(gatewayConfig(tun, 3)) ||
					state.Node != "second" || len(state.NodeTransitions) != 1 || state.NodeTransitions[0].At != began.Add(c.after).Unix() {
					t.Fatalf("failover: %d restarts, configs %v, state %+v", restarts, gatewayConfigs(tun), state)
				}
			})
		}
	})
	// moving starts on the first node through its relay, the second node's direct transports answering only
	// when direct is set; the second node is slower.
	moving := func(t *testing.T, direct bool) (Options, *gatewayTunnel, *gatewayClock, *gatewayLatency, *gatewayWait) {
		options, manager, tun, clock := setup(t, "first", "second")
		// The first node's server is a name as well, so whether its tunnel runs on a direct transport takes a lookup;
		// the skip of the direct pass ends at once, so that no check of the tunnel looks it up meanwhile.
		named := *manager.nodes[0].Profile
		named.Server = "first.example"
		manager.nodes[0].Profile = &named
		options.SkipDirect = time.Second
		latency := newGatewayLatency(clock.Now)
		latency.set(50, 220)
		options.Latency = latency.measure
		down(tun, 0, 1)
		pending := start(t, options, clock)
		if direct {
			down(tun, 0)
		}
		return options, tun, clock, latency, pending
	}
	// The move is planned once the seventh measurement is taken; the lookups of the target's server (by Direct) and
	// of the node in use (by OnDirect) follow, and something changes during one of them.
	for _, c := range []struct{ name, host, change string }{
		{"pinned during the target's lookup", "second.example", "pin"},
		{"pinned during the lookup of the node in use", "first.example", "pin"},
		{"reconnect during the target's lookup", "second.example", "reconnect"},
		{"reconnect during the lookup of the node in use", "first.example", "reconnect"},
		{"direct transport during the lookup of the node in use", "first.example", "direct"},
	} {
		t.Run("planned move: "+c.name, func(t *testing.T) {
			options, tun, clock, latency, pending := moving(t, true)
			gatewayDrive(t, clock, tun, pending, 0, time.Hour, func() bool { return latency.count(0) == 7 })
			var began time.Time
			resolveNext(c.host, func() {
				began = clock.Now()
				switch c.change {
				case "pin":
					gatewaySaveAccess(t, options.Store, "first", true)
				case "reconnect":
					tun.change("", true)
				case "direct":
					tun.change("A", false)
				}
			})
			if c.change == "reconnect" {
				// The failover follows at its own threshold, on the second node's direct transports.
				gatewayDrive(t, clock, tun, pending, 0, 5*time.Minute, restarted(tun, 1))
				state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
				if _, _, restarts := gatewayCounts(tun); restarts != 1 || relayed(gatewayConfig(tun, -1)) || state.Node != "second" ||
					len(state.NodeTransitions) != 1 || state.NodeTransitions[0].Reason != "unreachable" || state.NodeTransitions[0].At != began.Add(45*time.Second).Unix() {
					t.Fatalf("a reconnect during the lookups: %d restarts, state %+v", restarts, state)
				}
				return
			}
			gatewayDrive(t, clock, tun, pending, 0, 10*time.Minute, never)
			state := gatewayState(t, options.StatusPath, func(s State) bool { return c.change != "pin" || s.NodeSelection == "pinned" })
			if _, _, restarts := gatewayCounts(tun); began.IsZero() || restarts != 0 || state.Node != "first" || len(state.NodeTransitions) != 0 {
				t.Fatalf("the tunnel moved: lookup seen %v, %d restarts, state %+v", !began.IsZero(), restarts, state)
			}
		})
	}
	t.Run("planned move from a relay goes to the first node in the catalog", func(t *testing.T) {
		options, _, tun, clock := setup(t, "first", "second", "third")
		latency := newGatewayLatency(clock.Now)
		latency.set(50, 220, 100)
		options.Latency = latency.measure
		down(tun, 0, 1, 2)
		pending := start(t, options, clock)
		// The second and the third node answer directly; the third is faster, the second comes first.
		down(tun, 0)
		gatewayDrive(t, clock, tun, pending, 0, time.Hour, restarted(tun, 1))
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
		if got := gatewayConfigs(tun); len(got) != 5 || got[4] != 1 || state.Node != "second" {
			t.Fatalf("planned move from a relay: configs %v, state %+v", got, state)
		}
	})
	t.Run("recovered during the failover's direct attempt", func(t *testing.T) {
		options, _, tun, clock := setup(t, "first", "second")
		pending := start(t, options, clock)
		// The second node answers only through its relay; the tunnel recovers during its failed direct attempt.
		down(tun, 1)
		tun.change("", true)
		tun.mu.Lock()
		tun.restarting = func() { tun.change("A", false) }
		tun.mu.Unlock()
		gatewayDrive(t, clock, tun, pending, 0, 3*time.Minute, never)
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
		if _, _, restarts := gatewayCounts(tun); restarts != 1 || relayed(gatewayConfig(tun, -1)) || state.Node != "first" || len(state.NodeTransitions) != 0 {
			t.Fatalf("a recovered tunnel moved on its full set: %d restarts, state %+v", restarts, state)
		}
	})
	t.Run("a failover remembers closed direct transports", func(t *testing.T) {
		options, _, tun, clock := setup(t, "first", "second", "third")
		pending := start(t, options, clock)
		// The direct transports of every node close; the failover comes up only on the second node's relay.
		down(tun, 0, 1, 2)
		tun.change("", true)
		gatewayDrive(t, clock, tun, pending, 0, 2*time.Minute, restarted(tun, 1))
		if _, _, restarts := gatewayCounts(tun); restarts != 3 || !reflect.DeepEqual(gatewayConfigs(tun)[1:], []int{1, 2, 1}) || !relayed(gatewayConfig(tun, -1)) {
			t.Fatalf("first failover: %d restarts, configs %v", restarts, gatewayConfigs(tun))
		}
		// The next failover skips the direct pass. The direct transports are back, so its full set comes up on one.
		down(tun)
		tun.change("", true)
		gatewayDrive(t, clock, tun, pending, 0, 2*time.Minute, restarted(tun, 4))
		if _, _, restarts := gatewayCounts(tun); restarts != 4 || gatewayConfigs(tun)[4] != 2 || !relayed(gatewayConfig(tun, 4)) {
			t.Fatalf("next failover: %d restarts, configs %v", restarts, gatewayConfigs(tun))
		}
		// That ends the skip at once: the failover after an immediate reconnect, with no healthy check between,
		// starts with the direct transports.
		tun.change("", true)
		gatewayDrive(t, clock, tun, pending, 0, 2*time.Minute, restarted(tun, 5))
		if _, _, restarts := gatewayCounts(tun); restarts != 5 || gatewayConfigs(tun)[5] != 0 || relayed(gatewayConfig(tun, 5)) {
			t.Fatalf("failover after a direct transport: %d restarts, configs %v", restarts, gatewayConfigs(tun))
		}
	})
	t.Run("pin while failover waits for status selection", func(t *testing.T) {
		options, _, tun, clock := setup(t, "first", "second")
		pin := testutil.HookRead(t, filepath.Join(options.Store.Directory(), "access.json"))
		var armed atomic.Bool
		held, release := make(chan struct{}), make(chan struct{})
		var holdOnce, releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		options.Now = func() time.Time {
			if armed.Load() {
				var stack [4096]byte
				trace := string(stack[:runtime.Stack(stack[:], false)])
				// The real heartbeat holds status.mu inside update while it asks for the time.
				if strings.Contains(trace, "(*statusFile).update(") {
					holdOnce.Do(func() { close(held); <-release })
				}
			}
			return clock.Now()
		}
		pending := start(t, options, clock)
		t.Cleanup(unblock)
		tun.change("", true)
		began := clock.Now()
		gatewayDrive(t, clock, tun, pending, 0, 30*time.Second, never)
		// Hold the heartbeat's lock after the failover reads the old pin, before selection can acquire it.
		resolveNext("second.example", func() {
			pin.Arm(func() {
				armed.Store(true)
				select {
				case <-held:
				case <-time.After(35 * time.Second):
					t.Error("heartbeat did not enter its status write")
				}
			})
		})
		clock.mu.Lock()
		clock.now = began.Add(45*time.Second - pending.duration)
		clock.mu.Unlock()
		close(pending.fire)
		select {
		case <-held:
		case <-time.After(35 * time.Second):
			t.Fatalf("heartbeat did not hold the status lock: pin read %v, time %v", pin.Read(), clock.Now())
		}
		deadline := time.Now().Add(3 * time.Second)
		for {
			stack := make([]byte, 1<<20)
			trace := string(stack[:runtime.Stack(stack, true)])
			if strings.Contains(trace, "(*statusFile).selection(") {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("failover did not wait inside status.selection")
			}
			time.Sleep(time.Millisecond)
		}
		gatewaySaveAccess(t, options.Store, "first", true)
		unblock()
		clock.next(t)
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.NodeSelection == "pinned" })
		if _, _, restarts := gatewayCounts(tun); !pin.Read() || restarts != 0 || state.Node != "first" || len(state.NodeTransitions) != 0 {
			t.Fatalf("pin during status publication: read %v, %d restarts, state %+v", pin.Read(), restarts, state)
		}
	})
	t.Run("recovered inside the failover's last read of the pin", func(t *testing.T) {
		options, _, tun, clock := setup(t, "first", "second")
		pin := testutil.HookRead(t, filepath.Join(options.Store.Directory(), "access.json"))
		pending := start(t, options, clock)
		tun.change("", true)
		// At the threshold the lookup of the second node's server arms the hook, and the tunnel recovers inside the
		// read of the pin, the last preparation before the restart.
		resolveNext("second.example", func() { pin.Arm(func() { tun.change("A", false) }) })
		gatewayDrive(t, clock, tun, pending, 0, 3*time.Minute, never)
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
		saved, err := options.Store.ReadAccess()
		if _, _, restarts := gatewayCounts(tun); !pin.Read() || restarts != 0 || state.Node != "first" || len(state.NodeTransitions) != 0 || err != nil || saved.Node != "first" {
			t.Fatalf("a tunnel that recovered inside the read moved: read %v, %d restarts, saved %+v, state %+v", pin.Read(), restarts, saved, state)
		}
	})
	t.Run("planned move: direct transport inside the read of the transport preferences", func(t *testing.T) {
		options, tun, clock, latency, pending := moving(t, true)
		preferences := testutil.HookRead(t, filepath.Join(options.Store.Directory(), "endpoint-preferences.json"))
		gatewayDrive(t, clock, tun, pending, 0, time.Hour, func() bool { return latency.count(0) == 7 })
		// The lookup of the node in use arms the hook, and the tunnel takes its direct transport inside the read
		// of the transport preferences for the target's configuration.
		resolveNext("first.example", func() { preferences.Arm(func() { tun.change("A", false) }) })
		gatewayDrive(t, clock, tun, pending, 0, 10*time.Minute, never)
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
		if _, _, restarts := gatewayCounts(tun); !preferences.Read() || restarts != 0 || state.Node != "first" || len(state.NodeTransitions) != 0 {
			t.Fatalf("a tunnel back on its direct transport moved: read %v, %d restarts, state %+v", preferences.Read(), restarts, state)
		}
	})
	t.Run("pinned during the start's name lookups", func(t *testing.T) {
		options, _, tun, clock := setup(t, "first", "second")
		// The second node's lookup comes after the plan; the saved node is pinned meanwhile and starts on its full set.
		resolveNext("second.example", func() { gatewaySaveAccess(t, options.Store, "first", true) })
		start(t, options, clock)
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.NodeSelection == "pinned" })
		if starts, _, _ := gatewayCounts(tun); starts != 1 || !relayed(gatewayConfig(tun, 0)) || state.Node != "first" {
			t.Fatalf("a node pinned during the lookups: %d starts, relay %v, state %+v", starts, relayed(gatewayConfig(tun, 0)), state)
		}
	})
	t.Run("recovered during the failover's name lookups", func(t *testing.T) {
		options, _, tun, clock := setup(t, "first", "second")
		pending := start(t, options, clock)
		tun.change("", true)
		// The tunnel recovers at the threshold, during the lookup of the second node's server.
		resolveNext("second.example", func() { tun.change("A", false) })
		gatewayDrive(t, clock, tun, pending, 0, 3*time.Minute, never)
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
		saved, err := options.Store.ReadAccess()
		if _, _, restarts := gatewayCounts(tun); restarts != 0 || state.Node != "first" || len(state.NodeTransitions) != 0 || err != nil || saved.Node != "first" {
			t.Fatalf("a recovered tunnel moved: %d restarts, saved %+v, state %+v", restarts, saved, state)
		}
	})
	t.Run("planned move from a relay", func(t *testing.T) {
		options, tun, clock, latency, pending := moving(t, true)
		began := clock.Now()
		gatewayDrive(t, clock, tun, pending, 0, time.Hour, func() bool { return latency.count(0) == 7 })
		// Six measurements plan the move, but a minute at 20 KiB/s keeps the busy tunnel on its relay.
		gatewayDrive(t, clock, tun, pending, 20*1024, time.Minute, never)
		if _, _, restarts := gatewayCounts(tun); restarts != 0 {
			t.Fatalf("a busy tunnel left its relay: %d restarts", restarts)
		}
		gatewayDrive(t, clock, tun, pending, 0, time.Minute, restarted(tun, 1))
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
		config := gatewayConfig(tun, -1)
		// Six measurements 5 minutes apart, the busy minute and a quiet minute.
		if _, _, restarts := gatewayCounts(tun); restarts != 1 || gatewayConfigs(tun)[3] != 1 || relayed(config) || state.Node != "second" ||
			len(state.NodeTransitions) != 1 || state.NodeTransitions[0].Reason != "faster" || state.NodeTransitions[0].At != began.Add(32*time.Minute).Unix() ||
			latency.count(0) != 7 {
			t.Fatalf("planned move: %d restarts, relay %v, %d measurements, state %+v", restarts, relayed(config), latency.count(0), state)
		}
		moved := clock.Now()
		// A configuration renewal restores the relay; the second node loses its direct transports, while the
		// first node recovers. Another move is planned, but must wait an hour after the first one.
		manager := options.Access.(*gatewayAccess)
		manager.mu.Lock()
		updated := *manager.nodes[1].Profile
		updated.Port++
		manager.nodes[1].Profile = &updated
		manager.mu.Unlock()
		down(tun, 1)
		gatewayDrive(t, clock, tun, pending, 0, time.Minute, restarted(tun, 2))
		gatewayDrive(t, clock, tun, pending, 0, moved.Add(time.Hour-30*time.Second).Sub(clock.Now()), never)
		state = gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
		if _, _, restarts := gatewayCounts(tun); restarts != 2 || state.Node != "second" || state.Endpoint == nil || state.Endpoint.ID != "R" || len(state.NodeTransitions) != 1 {
			t.Fatalf("another move before an hour: %d restarts, state %+v", restarts, state)
		}
		gatewayDrive(t, clock, tun, pending, 0, 2*time.Minute, restarted(tun, 3))
		state = gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
		if _, _, restarts := gatewayCounts(tun); restarts != 3 || state.Node != "first" || len(state.NodeTransitions) != 2 ||
			state.NodeTransitions[1].Reason != "faster" || state.NodeTransitions[1].At < moved.Add(time.Hour).Unix() || relayed(gatewayConfig(tun, -1)) {
			t.Fatalf("another move after an hour: %d restarts, state %+v", restarts, state)
		}
	})
	t.Run("planned move from a relay dropped on a direct transport", func(t *testing.T) {
		_, tun, clock, latency, pending := moving(t, true)
		gatewayDrive(t, clock, tun, pending, 0, time.Hour, func() bool { return latency.count(0) == 7 })
		// The sixth measurement planned the move; the tunnel finds its direct transport within the quiet minute.
		down(tun)
		tun.change("A", false)
		gatewayDrive(t, clock, tun, pending, 0, 10*time.Minute, never)
		if _, _, restarts := gatewayCounts(tun); restarts != 0 {
			t.Fatalf("a tunnel back on its direct transport moved: %d restarts", restarts)
		}
	})
	t.Run("measurements on a relay and wins by latency count apart", func(t *testing.T) {
		_, tun, clock, latency, pending := moving(t, true)
		gatewayDrive(t, clock, tun, pending, 0, time.Hour, func() bool { return latency.count(0) == 6 })
		// After five measurements on the relay the tunnel finds its direct transport and the second node becomes
		// notably faster: its wins start anew.
		down(tun)
		tun.change("A", false)
		latency.set(220, 50)
		gatewayDrive(t, clock, tun, pending, 0, 10*time.Minute, never)
		if _, _, restarts := gatewayCounts(tun); restarts != 0 {
			t.Fatalf("five measurements on a relay and two wins moved the tunnel: %d restarts", restarts)
		}
	})
	t.Run("planned move from a relay fails", func(t *testing.T) {
		options, tun, clock, latency, pending := moving(t, false)
		gatewayDrive(t, clock, tun, pending, 0, time.Hour, restarted(tun, 1))
		measured := latency.count(1)
		state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
		if config := gatewayConfig(tun, -1); relayed(config) || gatewayConfigs(tun)[3] != 1 || state.Node != "first" || len(state.NodeTransitions) != 0 {
			t.Fatalf("failed planned move: relay %v, state %+v", relayed(config), state)
		}
		// The second node is paused for ten minutes, so the next measurements skip it.
		gatewayDrive(t, clock, tun, pending, 0, 9*time.Minute+30*time.Second, never)
		if _, _, restarts := gatewayCounts(tun); latency.count(1) != measured || restarts != 1 {
			t.Fatalf("the paused node was measured %d times, %d restarts", latency.count(1)-measured, restarts)
		}
	})
	t.Run("no planned move from a direct transport", func(t *testing.T) {
		options, _, tun, clock := setup(t, "first", "second")
		latency := newGatewayLatency(clock.Now)
		latency.set(50, 220)
		options.Latency = latency.measure
		pending := start(t, options, clock)
		gatewayDrive(t, clock, tun, pending, 0, time.Hour, never)
		if _, _, restarts := gatewayCounts(tun); restarts != 0 || latency.count(1) < 7 {
			t.Fatalf("a direct tunnel moved: %d restarts after %d measurements", restarts, latency.count(1))
		}
	})
	for _, c := range []struct {
		name       string
		pinned     bool
		selectNode string
		want       []int
		selected   string
		relay      bool
	}{
		{"pin latency winner during configuration", false, "second", []int{1}, "second", true},
		{"change pin during configuration", true, "second", []int{1}, "second", true},
		{"unpin during configuration", true, "", []int{0, 1}, "second", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			options, _, tun, clock := setup(t, "first", "second")
			gatewaySaveAccess(t, options.Store, "first", c.pinned)
			if !c.pinned {
				latency := newGatewayLatency(clock.Now)
				latency.set(220, 50)
				options.Latency = latency.measure
			}
			down(tun, 0)
			if err := options.Store.SaveEndpointPreferences(map[string]string{}); err != nil {
				t.Fatal(err)
			}
			preferences := testutil.HookRead(t, filepath.Join(options.Store.Directory(), "endpoint-preferences.json"))
			preferences.Arm(func() { gatewaySaveAccess(t, options.Store, c.selectNode, c.selectNode != "") })
			start(t, options, clock)
			state := gatewayState(t, options.StatusPath, func(s State) bool { return s.Phase == "connected" })
			if got := gatewayConfigs(tun); !preferences.Read() || !reflect.DeepEqual(got, c.want) || state.Node != c.selected || relayed(gatewayConfig(tun, -1)) != c.relay {
				t.Fatalf("pin changed in configuration: read %v, configs %v, state %+v", preferences.Read(), got, state)
			}
		})
	}
	t.Run("renewal ends the skip before an immediate reconnect", func(t *testing.T) {
		options, manager, tun, clock := setup(t, "first", "second", "third")
		down(tun, 0, 1, 2)
		pending := start(t, options, clock)
		manager.mu.Lock()
		updated := *manager.nodes[0].Profile
		updated.Port++
		manager.nodes[0].Profile = &updated
		manager.mu.Unlock()
		preferences := testutil.HookRead(t, filepath.Join(options.Store.Directory(), "endpoint-preferences.json"))
		// Recover inside the renewal's configuration read, after the monitor checked the old relay.
		preferences.Arm(func() { down(tun) })
		gatewayDrive(t, clock, tun, pending, 0, time.Minute, restarted(tun, 1))
		if _, _, restarts := gatewayCounts(tun); !preferences.Read() || restarts != 1 || !relayed(gatewayConfig(tun, -1)) {
			t.Fatalf("renewal: read %v, %d restarts, configs %v", preferences.Read(), restarts, gatewayConfigs(tun))
		}
		tun.change("", true)
		gatewayDrive(t, clock, tun, pending, 0, 2*time.Minute, restarted(tun, 2))
		if _, _, restarts := gatewayCounts(tun); restarts != 2 || gatewayConfigs(tun)[5] != 1 || relayed(gatewayConfig(tun, 5)) {
			t.Fatalf("immediate failover after direct renewal: %d restarts, configs %v", restarts, gatewayConfigs(tun))
		}
	})
	t.Run("pinned", func(t *testing.T) {
		options, _, tun, clock := setup(t, "first", "second")
		gatewaySaveAccess(t, options.Store, "first", true)
		down(tun, 0)
		start(t, options, clock)
		if starts, _, _ := gatewayCounts(tun); starts != 1 || !relayed(gatewayConfig(tun, 0)) {
			t.Fatalf("a pinned node: %d starts, relay %v", starts, relayed(gatewayConfig(tun, 0)))
		}
	})
	t.Run("single node", func(t *testing.T) {
		options, _, tun, clock := setup(t, "first")
		down(tun, 0)
		start(t, options, clock)
		if starts, _, _ := gatewayCounts(tun); starts != 1 || !relayed(gatewayConfig(tun, 0)) {
			t.Fatalf("a single node: %d starts, relay %v", starts, relayed(gatewayConfig(tun, 0)))
		}
	})
}
