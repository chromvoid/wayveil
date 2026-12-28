//go:build linux || windows

package tunnel

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"wayveil/linux/internal/engine"
)

type lifecycleLog struct {
	mu    sync.Mutex
	steps []string
	fail  string
}

func (l *lifecycleLog) step(name string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.steps = append(l.steps, name)
	if l.fail == name {
		return errors.New("injected " + name + " failure")
	}
	return nil
}

func (l *lifecycleLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.steps...)
}

type lifecycleNetwork struct {
	log       *lifecycleLog
	directory string
	file      *os.File
	events    chan struct{}
	mu        sync.Mutex
	key       string
	opens     int
	cleanups  int
	drops     uint64
	strict    bool
}

func (n *lifecycleNetwork) Open(context.Context) (*os.File, error) {
	if err := n.log.step("open"); err != nil {
		return nil, err
	}
	file, err := os.CreateTemp(n.directory, "tun")
	if err == nil {
		n.file = file
		n.opens++
	}
	return file, err
}

func (n *lifecycleNetwork) Cleanup(context.Context) error {
	n.cleanups++
	if n.file != nil {
		_ = n.file.Close()
		n.file = nil
	}
	return n.log.step("cleanup")
}

func (n *lifecycleNetwork) NetworkKey() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.key
}

func (n *lifecycleNetwork) Changes(context.Context) (<-chan struct{}, error) {
	return n.events, n.log.step("watch")
}

func (n *lifecycleNetwork) ReversePathDrops() (uint64, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.drops, nil
}

func (n *lifecycleNetwork) StrictRPFilter() (bool, error) { return n.strict, nil }

func TestRealReportsReversePathFilterDrops(t *testing.T) {
	for _, test := range []struct{ dropped, strict bool }{{false, true}, {true, true}, {true, false}} {
		t.Run(fmt.Sprintf("dropped=%t/strict=%t", test.dropped, test.strict), func(t *testing.T) {
			r, network, _, _ := testReal(t, "")
			network.strict = test.strict
			failure := errors.New("transport failed")
			r.startCore = func([]byte, engine.Platform) (engine.Engine, error) {
				if test.dropped {
					network.mu.Lock()
					network.drops++
					network.mu.Unlock()
				}
				return nil, failure
			}
			err := r.Start(context.Background(), []byte(`{"profile":{}}`))
			if !errors.Is(err, failure) || errors.Is(err, ErrRPFilterStrict) != (test.dropped && test.strict) {
				t.Fatalf("transport failure = %v, case=%+v", err, test)
			}
			if network.file != nil || network.cleanups != 2 {
				t.Fatalf("reverse-path failure leaked network state: %+v", network)
			}
		})
	}
}

type lifecycleCore struct {
	mu           sync.Mutex
	log          *lifecycleLog
	checkEntered chan struct{}
	checkRelease <-chan struct{}
	reconnected  chan struct{}
	endpoint     string
	refreshed    string
	// better is the endpoint the next TryBetter moves to.
	better string
}

func (c *lifecycleCore) Check() error {
	c.mu.Lock()
	entered, release := c.checkEntered, c.checkRelease
	c.mu.Unlock()
	if entered != nil {
		entered <- struct{}{}
	}
	if release != nil {
		<-release
	}
	return c.log.step("check")
}
func (c *lifecycleCore) Reconnect() error {
	err := c.log.step("reconnect")
	if c.reconnected != nil {
		c.reconnected <- struct{}{}
	}
	return err
}
func (*lifecycleCore) TrySwitch(string) bool { return false }
func (c *lifecycleCore) TryBetter(skipKind string) string {
	_ = c.log.step("better:" + skipKind)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.better != "" {
		c.endpoint, c.better = c.better, ""
		return c.endpoint
	}
	return ""
}
func (c *lifecycleCore) ResetEndpointHistory() { _ = c.log.step("reset-history") }
func (*lifecycleCore) EndpointHistory() string { return `[{"id":"relay","strikes":1}]` }
func (c *lifecycleCore) Refresh(config string) error {
	c.mu.Lock()
	c.refreshed = config
	c.mu.Unlock()
	return c.log.step("refresh")
}
func (c *lifecycleCore) HEVConfig() string {
	_ = c.log.step("hev-config")
	return "tunnel:\n  name: wayveil0\n"
}
func (c *lifecycleCore) ActiveEndpoint() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.endpoint != "" {
		return c.endpoint
	}
	return "hysteria2"
}
func (*lifecycleCore) TxBytes() int64 { return 100 }
func (*lifecycleCore) RxBytes() int64 { return 200 }
func (c *lifecycleCore) Close() error { return c.log.step("close-core") }

type lifecyclePackets struct {
	log  *lifecycleLog
	done chan error
}

func (p *lifecyclePackets) Stop() error           { return p.log.step("stop-packets") }
func (*lifecyclePackets) Stats() (uint64, uint64) { return 110, 210 }
func (p *lifecyclePackets) Done() <-chan error    { return p.done }

func testReal(t *testing.T, fail string) (*Real, *lifecycleNetwork, *lifecycleCore, *lifecycleLog) {
	t.Helper()
	log := &lifecycleLog{fail: fail}
	network := &lifecycleNetwork{log: log, directory: t.TempDir(), events: make(chan struct{}), key: "wifi"}
	core := &lifecycleCore{log: log}
	r := &Real{
		network:    network,
		permission: func() error { return log.step("permission") },
		startCore: func([]byte, engine.Platform) (engine.Engine, error) {
			if err := log.step("start-core"); err != nil {
				return nil, err
			}
			return core, nil
		},
		packetsFor: func(config string, fd int) (packetWorker, error) {
			if config != "tunnel:\n  name: wayveil0\n" || network.file == nil || fd != int(network.file.Fd()) {
				t.Error("HEV did not receive the core configuration and TUN descriptor")
			}
			if err := log.step("start-packets"); err != nil {
				return nil, err
			}
			return &lifecyclePackets{log: log, done: make(chan error)}, nil
		},
		failures: make(chan error, 1), changes: make(chan struct{}, 1),
	}
	return r, network, core, log
}

func TestRealStartOrderAndRollback(t *testing.T) {
	setup := []string{"permission", "cleanup", "open", "start-core", "hev-config", "start-packets", "check", "watch"}
	for _, fail := range []string{"start-core", "start-packets", "check", "watch", ""} {
		t.Run(fail, func(t *testing.T) {
			r, network, _, log := testReal(t, fail)
			err := r.Start(context.Background(), []byte(`{"profile":{}}`))
			if fail == "" {
				if err != nil {
					t.Fatal(err)
				}
				if got := log.snapshot(); !reflect.DeepEqual(got, setup) {
					t.Fatalf("start order = %v, want %v", got, setup)
				}
				if err := r.Stop(context.Background()); err != nil {
					t.Fatal(err)
				}
			} else if err == nil {
				t.Fatal("missing injected startup failure")
			}
			if network.file != nil || network.cleanups != 2 || r.Stats().ConnectedAt != nil {
				t.Fatalf("startup/stop leaked state: fd=%v cleanups=%d stats=%+v", network.file, network.cleanups, r.Stats())
			}
			steps := log.snapshot()
			if steps[len(steps)-1] != "cleanup" {
				t.Fatalf("host cleanup did not run last: %v", steps)
			}
		})
	}
}

func TestRealConnectedOnlyAfterCoreCheck(t *testing.T) {
	r, _, core, _ := testReal(t, "")
	core.checkEntered = make(chan struct{}, 1)
	release := make(chan struct{})
	core.checkRelease = release
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
		_ = r.Stop(context.Background())
	})
	done := make(chan error, 1)
	go func() { done <- r.Start(context.Background(), []byte(`{"profile":{}}`)) }()
	select {
	case <-core.checkEntered:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("core check was not called")
	}
	if stats := r.Stats(); stats.ConnectedAt != nil || stats.TX != 0 || stats.RX != 0 {
		t.Fatalf("tunnel became connected before HTTPS check: %+v", stats)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if stats := r.Stats(); stats.ConnectedAt == nil || stats.TX != 110 || stats.RX != 210 || stats.ActiveEndpoint == nil {
		t.Fatalf("checked tunnel stats = %+v", stats)
	}
}

func TestRealRestartKeepsHostNetwork(t *testing.T) {
	r, network, _, log := testReal(t, "")
	if err := r.Start(context.Background(), []byte(`{"profile":{}}`)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Stop(context.Background()) })
	file, connected := network.file, *r.Stats().ConnectedAt
	if err := r.Restart(context.Background(), []byte(`{"profile":{"password":"renewed"}}`)); err != nil {
		t.Fatal(err)
	}
	if network.file != file || network.opens != 1 || network.cleanups != 1 {
		t.Fatalf("ticket renewal recreated host network: opens=%d cleanups=%d fd=%v", network.opens, network.cleanups, network.file)
	}
	stats := r.Stats()
	if stats.ConnectedAt == nil || *stats.ConnectedAt != connected || stats.TX != 220 || stats.RX != 420 {
		t.Fatalf("renewal lost connection time or traffic: %+v", stats)
	}
	want := []string{"permission", "cleanup", "open", "start-core", "hev-config", "start-packets", "check", "watch", "start-core", "check", "stop-packets", "hev-config", "start-packets", "close-core"}
	if got := log.snapshot(); !reflect.DeepEqual(got, want) {
		t.Fatalf("renewal order = %v, want %v", got, want)
	}
	t.Run("refresh", func(t *testing.T) {
		r, network, core, log := testReal(t, "")
		if err := r.Start(context.Background(), []byte(`{"profile":{}}`)); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = r.Stop(context.Background()) })
		file, packets, stats := network.file, r.packets, r.Stats()
		key, endpoint := r.key, r.endpoint
		before := log.snapshot()
		config := []byte(`{"profile":{"password":"renewed"}}`)
		if err := r.Refresh(context.Background(), config); err != nil {
			t.Fatal(err)
		}
		if core.refreshed != string(config) || r.core != core || r.packets != packets || network.file != file || network.opens != 1 || network.cleanups != 1 || r.key != key || r.endpoint != endpoint || !reflect.DeepEqual(r.Stats(), stats) {
			t.Fatal("credential refresh changed the active tunnel or statistics")
		}
		if got := log.snapshot(); !reflect.DeepEqual(got, append(before, "refresh")) {
			t.Fatalf("credential refresh lifecycle = %v", got)
		}
		log.mu.Lock()
		log.fail = "refresh"
		log.mu.Unlock()
		if err := r.Refresh(context.Background(), config); err == nil {
			t.Fatal("missing injected refresh failure")
		}
		before = log.snapshot()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := r.Refresh(ctx, config); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled credential refresh = %v", err)
		}
		if !reflect.DeepEqual(log.snapshot(), before) || r.core != core || r.packets != packets || network.file != file || !reflect.DeepEqual(r.Stats(), stats) {
			t.Fatal("failed or cancelled credential refresh disturbed the active tunnel")
		}
	})
	for _, failure := range []string{"check", "stop-packets", "start-packets"} {
		t.Run(failure, func(t *testing.T) {
			r, network, old, log := testReal(t, "")
			if err := r.Start(context.Background(), []byte(`{"profile":{}}`)); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = r.Stop(context.Background()) })
			file, packets := network.file, r.packets
			before := log.snapshot()
			nextLog := &lifecycleLog{}
			if failure == "check" {
				nextLog.fail = failure
			} else {
				log.mu.Lock()
				log.fail = failure
				log.mu.Unlock()
			}
			r.startCore = func([]byte, engine.Platform) (engine.Engine, error) {
				return &lifecycleCore{log: nextLog}, nil
			}
			err := r.Restart(context.Background(), []byte(`{"profile":{"password":"renewed"}}`))
			if err == nil {
				t.Fatal("missing injected replacement failure")
			}
			if network.file != file || network.opens != 1 || network.cleanups != 1 || r.core != old {
				t.Fatal("failed replacement changed the old core or TUN")
			}
			if failure == "check" {
				if r.packets != packets || !reflect.DeepEqual(log.snapshot(), before) {
					t.Fatal("replacement check failure disturbed the old worker")
				}
			}
			select {
			case failure := <-r.Failures():
				t.Fatalf("shared restart reported an asynchronous failure: %v", failure)
			default:
			}
		})
	}
}

func TestRealMovesToBetterEndpoint(t *testing.T) {
	r, _, core, log := testReal(t, "")
	r.checkEvery = 10 * time.Millisecond
	core.endpoint, core.better = "relay", "reality"
	if err := r.Start(context.Background(), []byte(`{"profile":{}}`)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Stop(context.Background()) })
	deadline := time.After(3 * time.Second)
	for moved := false; !moved; {
		select {
		case <-r.Changes():
			if id := r.Stats().ActiveEndpoint; id != nil && *id == "reality" {
				moved = true
			}
		case <-deadline:
			t.Fatalf("the tunnel did not move to the better endpoint: %v", log.snapshot())
		}
	}
	if reason := r.TakeSwitchReason(); reason != "better" || r.TakeSwitchReason() != "" || r.Reconnecting() {
		t.Fatalf("switch reason=%q reconnecting=%v; the reason is reported once", reason, r.Reconnecting())
	}
	// Hysteria2 is left to the UDP retry schedule, and the move is checked like any other.
	steps := log.snapshot()
	better := slices.Index(steps, "better:hysteria2")
	if better < 1 || steps[better-1] != "check" || steps[better+1] != "check" || slices.Contains(steps, "reconnect") {
		t.Fatalf("steps around the move: %v", steps)
	}
	if string(r.EndpointHistory()) != `[{"id":"relay","strikes":1}]` {
		t.Fatalf("endpoint history=%s", r.EndpointHistory())
	}
}

func TestRealNetworkChangesDebounceAndRecheck(t *testing.T) {
	r, network, core, log := testReal(t, "")
	core.reconnected = make(chan struct{}, 8)
	if err := r.Start(context.Background(), []byte(`{"profile":{}}`)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Stop(context.Background()) })
	file := network.file
	network.mu.Lock()
	network.key = "wired"
	network.mu.Unlock()
	for i := 0; i < 3; i++ {
		network.events <- struct{}{}
		if i < 2 {
			time.Sleep(30 * time.Millisecond)
		}
	}
	select {
	case <-core.reconnected:
		t.Fatal("network change reconnected before the one-second debounce")
	case <-time.After(850 * time.Millisecond):
	}
	select {
	case <-core.reconnected:
	case <-time.After(time.Second):
		t.Fatal("debounced reconnect did not complete")
	}
	r.operations.Lock()
	r.operations.Unlock()
	if key := r.NetworkKey(); key != "wired" || r.Reconnecting() {
		t.Fatalf("network after reconnect: key=%q reconnecting=%v", key, r.Reconnecting())
	}
	var reconnects, checks int
	for _, step := range log.snapshot() {
		if step == "reconnect" {
			reconnects++
		}
		if step == "check" {
			checks++
		}
	}
	if reconnects != 1 || checks != 2 {
		t.Fatalf("network event burst: reconnects=%d checks=%d, want 1 and 2", reconnects, checks)
	}
	// The endpoint history belongs to the previous network and is dropped before the reconnect.
	steps := log.snapshot()
	if reset := slices.Index(steps, "reset-history"); reset < 0 || reset+1 != slices.Index(steps, "reconnect") {
		t.Fatalf("a network change must reset the endpoint history right before reconnecting: %v", steps)
	}

	// A failed network reconnect keeps the packet worker and host configuration alive.
	log.mu.Lock()
	log.fail = "reconnect"
	log.mu.Unlock()
	network.mu.Lock()
	network.key = "cellular"
	network.mu.Unlock()
	before := time.Now()
	network.events <- struct{}{}
	select {
	case <-core.reconnected:
	case <-time.After(2 * time.Second):
		t.Fatal("failing reconnect was not attempted")
	}
	r.operations.Lock()
	r.operations.Unlock()
	began := r.LastReconnect()
	if began.Before(before) || began.After(time.Now()) {
		t.Fatalf("reconnect began %v, outside its attempt after %v", began, before)
	}
	if !r.Reconnecting() || r.NetworkKey() != "wired" || network.file != file || network.cleanups != 1 {
		t.Fatalf("failed reconnect changed host state: retry=%v key=%q fd=%v cleanups=%d", r.Reconnecting(), r.NetworkKey(), network.file, network.cleanups)
	}
	select {
	case err := <-r.Failures():
		t.Fatalf("transient reconnect became fatal: %v", err)
	default:
	}

	// The existing health ticker must reconnect before checking a disconnected core.
	log.mu.Lock()
	log.fail = ""
	log.mu.Unlock()
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	core.mu.Lock()
	core.checkEntered, core.checkRelease = entered, release
	core.mu.Unlock()
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	select {
	case <-core.reconnected:
	case <-time.After(15 * time.Second):
		t.Fatal("failed reconnect was not retried automatically")
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("automatic reconnect was not followed by an HTTPS check")
	}
	if !r.Reconnecting() || !r.LastReconnect().Equal(began) {
		t.Fatalf("a retry moved the start of the reconnect: %v, began %v", r.LastReconnect(), began)
	}
	close(release)
	r.operations.Lock()
	r.operations.Unlock()
	if r.Reconnecting() || !r.LastReconnect().Equal(began) || r.NetworkKey() != "cellular" || network.file != file || network.opens != 1 || network.cleanups != 1 {
		t.Fatalf("automatic recovery changed host state: retry=%v key=%q opens=%d cleanups=%d", r.Reconnecting(), r.NetworkKey(), network.opens, network.cleanups)
	}
	select {
	case err := <-r.Failures():
		t.Fatalf("recovery published a fatal failure: %v", err)
	default:
	}
	// Successful health checks with unchanged visible state must not wake managed access.
	select {
	case <-r.Changes():
	default:
	}
	for i := 0; i < 3; i++ {
		if i == 2 {
			core.mu.Lock()
			core.endpoint = "tcp"
			core.mu.Unlock()
		}
		select {
		case <-entered:
		case <-time.After(16 * time.Second):
			t.Fatal("periodic health check was not attempted")
		}
		r.operations.Lock()
		r.operations.Unlock()
		select {
		case <-r.Changes():
			if i != 2 {
				t.Fatal("unchanged successful health check published a change")
			}
		default:
			if i == 2 {
				t.Fatal("active endpoint change did not publish a change")
			}
		}
	}
}

func TestRealPermissionFailureLeavesDaemonUsable(t *testing.T) {
	r, network, _, log := testReal(t, "")
	r.permission = func() error { return ErrPermissionDenied }
	if err := r.Start(context.Background(), nil); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("connect error = %v, want permission_denied", err)
	}
	if len(log.snapshot()) != 0 || network.opens != 0 || network.cleanups != 0 || r.Stats().ConnectedAt != nil {
		t.Fatal("permission failure touched host state")
	}
	// The same daemon can connect once capabilities become available.
	r.permission = func() error { return nil }
	if err := r.Start(context.Background(), []byte(`{"profile":{}}`)); err != nil {
		t.Fatal(err)
	}
	if err := r.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// The Windows packet worker owns the adapter; routes precede DNS and DNS is restored first.
type packetLifecycleNetwork struct {
	*lifecycleNetwork
	applied bool
	dns     bool
	dnsMu   sync.Mutex
}

func (n *packetLifecycleNetwork) Open(context.Context) (*os.File, error) {
	return nil, n.log.step("open")
}

func (n *packetLifecycleNetwork) AfterPackets(ctx context.Context) error {
	n.applied = true
	if err := n.log.step("routes"); err != nil {
		return err
	}
	n.dnsMu.Lock()
	defer n.dnsMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	n.dns = true
	return n.log.step("dns")
}

func (n *packetLifecycleNetwork) RestoreDNS() error {
	n.dnsMu.Lock()
	defer n.dnsMu.Unlock()
	n.dns = false
	return n.log.step("restore-dns")
}

func (n *packetLifecycleNetwork) Cleanup(ctx context.Context) error {
	err := n.RestoreDNS()
	n.applied = false
	return errors.Join(err, n.lifecycleNetwork.Cleanup(ctx))
}

func testPacketAdapterReal(t *testing.T, fail string) (*Real, *packetLifecycleNetwork, *lifecycleLog) {
	t.Helper()
	r, network, _, log := testReal(t, fail)
	host := &packetLifecycleNetwork{lifecycleNetwork: network}
	r.network = host
	r.packetsFor = func(config string, fd int) (packetWorker, error) {
		if fd != -1 {
			t.Errorf("packet-owned adapter received TUN descriptor %d", fd)
		}
		if err := log.step("start-packets"); err != nil {
			return nil, err
		}
		return &lifecyclePackets{log: log, done: make(chan error)}, nil
	}
	return r, host, log
}

func TestRealPacketAdapterStartOrderAndRollback(t *testing.T) {
	setup := []string{"permission", "restore-dns", "cleanup", "open", "start-core", "hev-config", "start-packets", "routes", "dns", "check", "watch"}
	for _, fail := range []string{"permission", "cleanup", "open", "start-core", "start-packets", "routes", "dns", "check", "watch", ""} {
		t.Run(fail, func(t *testing.T) {
			r, network, log := testPacketAdapterReal(t, fail)
			err := r.Start(context.Background(), []byte(`{"profile":{}}`))
			want := setup
			if fail != "" {
				if err == nil {
					t.Fatal("missing injected startup failure")
				}
				var failedAt int
				for i, step := range setup {
					if step == fail {
						failedAt = i
						break
					}
				}
				want = append([]string(nil), setup[:failedAt+1]...)
				if failedAt > 2 {
					want = append(want, "restore-dns", "cleanup")
					if failedAt > 6 {
						want = append(want, "stop-packets")
					}
					if failedAt > 4 {
						want = append(want, "close-core")
					}
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if got := log.snapshot(); !reflect.DeepEqual(got, want) {
				t.Fatalf("startup/rollback order = %v, want %v", got, want)
			}
			if fail == "" {
				if !network.applied || !network.dns {
					t.Fatal("connected without host routes or DNS")
				}
				if err := r.Stop(context.Background()); err != nil {
					t.Fatal(err)
				}
				want = append(append([]string(nil), setup...), "restore-dns", "cleanup", "stop-packets", "close-core")
				if got := log.snapshot(); !reflect.DeepEqual(got, want) {
					t.Fatalf("stop order = %v, want %v", got, want)
				}
			}
			if network.applied || network.dns || r.core != nil || r.packets != nil || r.Stats().ConnectedAt != nil {
				t.Fatalf("startup/stop leaked state: routes=%t dns=%t core=%v packets=%v stats=%+v", network.applied, network.dns, r.core, r.packets, r.Stats())
			}
		})
	}
	for _, stop := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel-check/stop=%t", stop), func(t *testing.T) {
			r, network, log := testPacketAdapterReal(t, "")
			entered, release := make(chan struct{}, 1), make(chan struct{})
			core := &lifecycleCore{log: log, checkEntered: entered, checkRelease: release}
			r.startCore = func([]byte, engine.Platform) (engine.Engine, error) {
				return core, log.step("start-core")
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			defer close(release)
			started := make(chan error, 1)
			go func() { started <- r.Start(ctx, []byte(`{"profile":{}}`)) }()
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("startup check did not begin")
			}
			if stop {
				stopped := make(chan error, 1)
				go func() { stopped <- r.Stop(context.Background()) }()
				select {
				case err := <-stopped:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(time.Second):
					t.Fatal("stop did not interrupt startup check")
				}
			} else {
				cancel()
			}
			select {
			case err := <-started:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("startup cancellation = %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("startup check was not interrupted")
			}
			restored := false
			for _, step := range log.snapshot() {
				switch step {
				case "dns":
					restored = false
				case "restore-dns":
					restored = true
				case "close-core":
					if !restored {
						t.Fatalf("engine closed before restoring DNS: %v", log.snapshot())
					}
				}
			}
			if network.applied || network.dns || r.core != nil || r.packets != nil {
				t.Fatal("cancelled startup leaked host state")
			}
		})
	}
}

func TestRealPacketAdapterRestartReappliesRoutes(t *testing.T) {
	r, network, log := testPacketAdapterReal(t, "")
	if err := r.Start(context.Background(), []byte(`{"profile":{}}`)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Stop(context.Background()) })
	before := r.Stats()
	started := len(log.snapshot())
	if err := r.Restart(context.Background(), []byte(`{"profile":{}}`)); err != nil {
		t.Fatal(err)
	}
	want := []string{"start-core", "check", "restore-dns", "cleanup", "stop-packets", "hev-config", "start-packets", "routes", "dns", "check", "close-core"}
	if got := log.snapshot()[started:]; !reflect.DeepEqual(got, want) {
		t.Fatalf("replacement order = %v, want %v", got, want)
	}
	after := r.Stats()
	if !network.applied || !network.dns || network.cleanups != 2 || after.TX != 2*before.TX || after.RX != 2*before.RX || *after.ConnectedAt != *before.ConnectedAt {
		t.Fatalf("replacement lost host state or traffic: routes=%t cleanups=%d before=%+v after=%+v", network.applied, network.cleanups, before, after)
	}
}

func TestRealPacketAdapterRestartFailureRollsBack(t *testing.T) {
	for _, fail := range []string{"cleanup", "stop-packets", "start-packets", "routes", "dns"} {
		t.Run(fail, func(t *testing.T) {
			r, network, log := testPacketAdapterReal(t, "")
			if err := r.Start(context.Background(), []byte(`{"profile":{}}`)); err != nil {
				t.Fatal(err)
			}
			log.mu.Lock()
			log.fail = fail
			log.mu.Unlock()
			if err := r.Restart(context.Background(), []byte(`{"profile":{}}`)); err == nil {
				t.Fatal("missing injected replacement failure")
			}
			if network.applied || network.dns || r.core != nil || r.packets != nil || r.cancel != nil || r.Stats().ConnectedAt != nil {
				t.Fatalf("failed replacement leaked state: routes=%t dns=%t core=%v packets=%v stats=%+v", network.applied, network.dns, r.core, r.packets, r.Stats())
			}
			steps := log.snapshot()
			if got := steps[len(steps)-5:]; !reflect.DeepEqual(got, []string{"restore-dns", "cleanup", "stop-packets", "close-core", "close-core"}) {
				t.Fatalf("replacement rollback order = %v", steps)
			}
		})
	}
}
