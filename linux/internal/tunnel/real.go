//go:build linux || windows

package tunnel

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"wayveil/linux/internal/engine"
)

type hostNetwork interface {
	Open(context.Context) (*os.File, error)
	Cleanup(context.Context) error
	NetworkKey() string
	Changes(context.Context) (<-chan struct{}, error)
	ReversePathDrops() (uint64, error)
	StrictRPFilter() (bool, error)
}

// packetHostNetwork applies routes after the packet worker creates its adapter.
type packetHostNetwork interface {
	AfterPackets(context.Context) error
	RestoreDNS() error
}

type packetWorker interface {
	Stop() error
	Stats() (uint64, uint64)
	Done() <-chan error
}

// Real owns the shared core, HEV and the host's VPN configuration.
type Real struct {
	operations   sync.Mutex
	mu           sync.Mutex
	network      hostNetwork
	startCore    func([]byte, engine.Platform) (engine.Engine, error)
	packetsFor   func(string, int) (packetWorker, error)
	permission   func() error
	protect      func(int) error
	physicalDNS  string
	policySocks  bool
	policyUDP    func(engine.Engine, *os.File) (packetWorker, error)
	startReport  func() string
	core         engine.Engine
	packets      packetWorker
	tun          *os.File
	cancel       context.CancelFunc
	key          string
	endpoint     string
	baseTX       uint64
	baseRX       uint64
	connected    *int64
	reconnecting bool
	// reconnectingAt is when reconnecting last became true.
	reconnectingAt time.Time
	// switchReason names a planned endpoint change until the client reads it.
	switchReason string
	// Tests shorten the monitor's intervals; zero checkEvery keeps both defaults.
	checkEvery, betterEvery time.Duration
	failures                chan error
	changes                 chan struct{}
}

func New(stateDir string) (*Real, error) {
	r := &Real{
		network: newSystemNetwork(stateDir), startCore: engine.Start,
		packetsFor: startPacketWorker,
		permission: checkPermissions, failures: make(chan error, 1), changes: make(chan struct{}, 1),
	}
	// An unprivileged daemon still serves status and reports the missing capability on connect.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.network.Cleanup(ctx); err != nil && !errors.Is(err, ErrPermissionDenied) && !errors.Is(err, ErrRoutingConflict) {
		return nil, err
	}
	return r, nil
}

func (r *Real) CheckPermissions() error { return r.permission() }

func (r *Real) PhysicalDNSServers() string { return r.physicalDNS }

func (r *Real) LastStartReport() json.RawMessage {
	if r.startReport != nil {
		return json.RawMessage(r.startReport())
	}
	return json.RawMessage("[]")
}

// The fork owns its startup timeout; cancellation closes a late result instead of leaking it.
func (r *Real) newCore(ctx context.Context, config []byte) (engine.Engine, error) {
	type result struct {
		core engine.Engine
		err  error
	}
	done := make(chan result)
	go func() {
		core, err := r.startCore(config, r)
		select {
		case done <- result{core, err}:
		case <-ctx.Done():
			if core != nil {
				_ = core.Close()
			}
		}
	}()
	select {
	case value := <-done:
		return value.core, value.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func coreCall(ctx context.Context, call func() error, interrupt func() error) error {
	done := make(chan error, 1)
	go func() { done <- call() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		if err := interrupt(); err != nil {
			return errors.Join(ctx.Err(), err)
		}
		return ctx.Err()
	}
}

func (r *Real) coreCall(ctx context.Context, core engine.Engine, call func() error) error {
	return coreCall(ctx, call, func() error {
		var err error
		if network, ok := r.network.(packetHostNetwork); ok {
			err = network.RestoreDNS()
		}
		_ = core.Close()
		return err
	})
}

func policyPort(core engine.Engine) int {
	if listener, ok := core.(interface{ SocksPort() int64 }); ok {
		if port := listener.SocksPort(); port > 0 && port <= 65535 {
			return int(port)
		}
	}
	return 0
}

func (r *Real) startAdapter(core engine.Engine) (packetWorker, error) {
	if r.policySocks {
		if policyPort(core) == 0 {
			return nil, errors.New("missing gateway SOCKS listener")
		}
		if r.policyUDP != nil {
			return r.policyUDP(core, r.tun)
		}
		return nil, nil
	}
	fd := -1
	if r.tun != nil {
		fd = int(r.tun.Fd())
	}
	return r.packetsFor(core.HEVConfig(), fd)
}

func (r *Real) Start(ctx context.Context, config []byte) (result error) {
	r.operations.Lock()
	defer r.operations.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := r.CheckPermissions(); err != nil {
		return err
	}
	r.mu.Lock()
	running := r.cancel != nil
	r.mu.Unlock()
	if running {
		return errors.New("The tunnel is already running")
	}
	if err := r.network.Cleanup(ctx); err != nil {
		return err
	}
	lifetime, cancel := context.WithCancel(ctx)
	r.mu.Lock()
	r.cancel = cancel
	r.reconnecting = false
	r.baseTX, r.baseRX = 0, 0
	r.mu.Unlock()
	defer func() {
		if result != nil {
			result = errors.Join(result, r.stopLocked())
		}
	}()
	select {
	case <-r.failures:
	default:
	}
	key := r.network.NetworkKey()
	fd, err := r.network.Open(lifetime)
	if err != nil {
		return err
	}
	r.tun = fd
	drops, err := r.network.ReversePathDrops()
	if err != nil {
		return err
	}
	core, err := r.newCore(lifetime, config)
	if err != nil {
		return r.transportError(err, drops)
	}
	r.mu.Lock()
	r.core = core
	r.mu.Unlock()
	packets, err := r.startAdapter(core)
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.packets = packets
	r.mu.Unlock()
	if network, ok := r.network.(packetHostNetwork); ok {
		if err := network.AfterPackets(lifetime); err != nil {
			return err
		}
	}
	if err := r.coreCall(lifetime, core, core.Check); err != nil {
		return r.transportError(err, drops)
	}
	events, err := r.network.Changes(lifetime)
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	r.mu.Lock()
	r.connected, r.key, r.endpoint = &now, key, core.ActiveEndpoint()
	r.mu.Unlock()
	go r.monitor(lifetime, events)
	return nil
}

func (r *Real) transportError(err error, previousDrops uint64) error {
	drops, readErr := r.network.ReversePathDrops()
	if readErr == nil && drops > previousDrops {
		strict, strictErr := r.network.StrictRPFilter()
		if strictErr == nil && strict {
			return errors.Join(ErrRPFilterStrict, err)
		}
		return errors.Join(err, strictErr)
	}
	return errors.Join(err, readErr)
}

func (r *Real) Stop(context.Context) error {
	// A connected packet adapter can restore DNS before interrupting its engine.
	if _, packetAdapter := r.network.(packetHostNetwork); packetAdapter && r.operations.TryLock() {
		defer r.operations.Unlock()
		return r.stopLocked()
	}
	r.mu.Lock()
	cancel, core := r.cancel, r.core
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	var err error
	if network, ok := r.network.(packetHostNetwork); ok {
		err = network.RestoreDNS()
	}
	// Interrupt a check/reconnect before waiting for the operation lock.
	if core != nil {
		_ = core.Close()
	}
	r.operations.Lock()
	defer r.operations.Unlock()
	return errors.Join(err, r.stopLocked())
}

func (r *Real) stopLocked() error {
	r.mu.Lock()
	core, packets, cancel := r.core, r.packets, r.cancel
	r.core, r.packets, r.cancel, r.connected = nil, nil, nil, nil
	r.key, r.endpoint = "", ""
	r.reconnecting = false
	r.mu.Unlock()
	cleanup := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return r.network.Cleanup(ctx)
	}
	_, packetAdapter := r.network.(packetHostNetwork)
	var err error
	if packetAdapter {
		err = cleanup()
	}
	if cancel != nil {
		cancel()
	}
	if packets != nil {
		err = errors.Join(err, packets.Stop())
	}
	if core != nil {
		err = errors.Join(err, core.Close())
	}
	if !packetAdapter {
		err = errors.Join(err, cleanup())
	}
	r.tun = nil
	return err
}

// Restart prepares the replacement while the old core still carries traffic.
// Linux retains its TUN and host configuration; packet-owned adapters are recreated.
func (r *Real) Restart(ctx context.Context, config []byte) (result error) {
	r.operations.Lock()
	defer r.operations.Unlock()
	// A failure that left the tunnel without its packet worker cannot keep the old node.
	defer func() {
		if result == nil {
			return
		}
		r.mu.Lock()
		stopped := (!r.policySocks || r.policyUDP != nil) && r.packets == nil
		r.mu.Unlock()
		if stopped {
			result = errors.Join(ErrPacketWorkerStopped, result)
		}
	}()
	r.mu.Lock()
	old, packets := r.core, r.packets
	r.mu.Unlock()
	network, packetAdapter := r.network.(packetHostNetwork)
	if old == nil || (r.tun == nil && !packetAdapter && !r.policySocks) {
		return errors.New("The tunnel is not running")
	}
	key := r.network.NetworkKey()
	replacement, err := r.newCore(ctx, config)
	if err != nil {
		return err
	}
	if err = coreCall(ctx, replacement.Check, func() error { _ = replacement.Close(); return nil }); err != nil {
		_ = replacement.Close()
		return err
	}
	var next packetWorker
	if packetAdapter {
		// Once the adapter exchange starts, failure must roll back both engines.
		defer func() {
			if result == nil {
				return
			}
			r.mu.Lock()
			cancel := r.cancel
			r.mu.Unlock()
			if cancel != nil {
				cancel()
			}
			r.mu.Lock()
			r.packets = next
			if next == nil {
				r.packets = packets
			}
			r.mu.Unlock()
			result = errors.Join(result, r.stopLocked(), replacement.Close())
		}()
		if err := r.network.Cleanup(ctx); err != nil {
			return err
		}
	}
	r.mu.Lock()
	tx, rx := traffic(old, packets)
	r.packets = nil
	r.mu.Unlock()
	if packets != nil {
		if err = packets.Stop(); err != nil {
			if !packetAdapter {
				_ = replacement.Close()
			}
			return err
		}
	}
	next, err = r.startAdapter(replacement)
	if err != nil {
		if !packetAdapter {
			_ = replacement.Close()
		}
		return err
	}
	if packetAdapter {
		if err = network.AfterPackets(ctx); err == nil {
			err = r.coreCall(ctx, replacement, replacement.Check)
		}
		if err != nil {
			return err
		}
	}
	r.mu.Lock()
	r.baseTX += tx
	r.baseRX += rx
	r.core, r.packets = replacement, next
	r.key = key
	r.endpoint = replacement.ActiveEndpoint()
	r.reconnecting = false
	r.mu.Unlock()
	_ = old.Close()
	r.changed()
	return nil
}

func traffic(core engine.Engine, packets packetWorker) (uint64, uint64) {
	var tx, rx uint64
	if core != nil {
		tx, rx = uint64(max(0, core.TxBytes())), uint64(max(0, core.RxBytes()))
	}
	if packets != nil {
		packetTX, packetRX := packets.Stats()
		// The counters overlap: retain packet overhead without counting each flow twice.
		tx, rx = max(tx, packetTX), max(rx, packetRX)
	}
	return tx, rx
}

func (r *Real) Stats() Stats {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.connected == nil || r.core == nil {
		return Stats{}
	}
	tx, rx := traffic(r.core, r.packets)
	at, endpoint := *r.connected, r.core.ActiveEndpoint()
	stats := Stats{TX: r.baseTX + tx, RX: r.baseRX + rx, ConnectedAt: &at}
	if endpoint != "" {
		stats.ActiveEndpoint = &endpoint
	}
	return stats
}

func (r *Real) NetworkKey() string {
	r.mu.Lock()
	key := r.key
	r.mu.Unlock()
	if key == "" {
		return r.network.NetworkKey()
	}
	return key
}

// Refresh updates credentials used by future transport connections in place.
func (r *Real) Refresh(ctx context.Context, config []byte) error {
	r.operations.Lock()
	defer r.operations.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	core := r.core
	r.mu.Unlock()
	if core == nil {
		return errors.New("The tunnel is not running")
	}
	return core.Refresh(string(config))
}

func (r *Real) TryUDP(ctx context.Context, endpoint string) (bool, error) {
	r.operations.Lock()
	defer r.operations.Unlock()
	r.mu.Lock()
	core := r.core
	r.mu.Unlock()
	if core == nil {
		return false, errors.New("The tunnel is not running")
	}
	var switched atomic.Bool
	err := r.coreCall(ctx, core, func() error {
		switched.Store(core.TrySwitch(endpoint))
		if switched.Load() {
			return core.Check()
		}
		return nil
	})
	if switched.Load() {
		if err != nil {
			r.setReconnecting(true)
		} else {
			r.mu.Lock()
			r.endpoint = core.ActiveEndpoint()
			r.mu.Unlock()
			r.changed()
		}
	}
	return switched.Load(), err
}

// The monitor checks the tunnel every checkInterval. Every betterInterval a healthy tunnel
// looks for an endpoint ahead of the active one; a candidate that fails its probe is left
// alone for ten minutes by the core.
const (
	checkInterval  = 15 * time.Second
	betterInterval = 5 * time.Minute
)

// TakeSwitchReason returns the reason of a planned endpoint change made since the last call:
// "better" after a move to an endpoint ahead of the active one, otherwise an empty string.
func (r *Real) TakeSwitchReason() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	reason := r.switchReason
	r.switchReason = ""
	return reason
}

// EndpointHistory reports the core's penalties and failed starts per endpoint as a JSON array.
func (r *Real) EndpointHistory() json.RawMessage {
	r.mu.Lock()
	core := r.core
	r.mu.Unlock()
	if core == nil {
		return json.RawMessage("[]")
	}
	return json.RawMessage(core.EndpointHistory())
}

func (r *Real) Reconnecting() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reconnecting
}

// LastReconnect reports when the tunnel last started reconnecting, also after it recovered; zero if it never has.
func (r *Real) LastReconnect() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reconnectingAt
}

func (r *Real) setReconnecting(value bool) {
	r.mu.Lock()
	changed := r.reconnecting != value
	r.reconnecting = value
	if changed && value {
		r.reconnectingAt = time.Now()
	}
	r.mu.Unlock()
	if changed {
		r.changed()
	}
}

func (r *Real) Failures() <-chan error   { return r.failures }
func (r *Real) Changes() <-chan struct{} { return r.changes }

func (r *Real) changed() {
	select {
	case r.changes <- struct{}{}:
	default:
	}
}

func (r *Real) monitor(ctx context.Context, events <-chan struct{}) {
	checkEvery, betterEvery := checkInterval, betterInterval
	if r.checkEvery > 0 {
		checkEvery, betterEvery = r.checkEvery, r.betterEvery
	}
	ticker := time.NewTicker(checkEvery)
	defer ticker.Stop()
	nextBetter := time.Now().Add(betterEvery)
	var debounce *time.Timer
	var changed <-chan time.Time
	defer func() {
		if debounce != nil {
			debounce.Stop()
		}
	}()
	for {
		r.mu.Lock()
		packets := r.packets
		r.mu.Unlock()
		var packetDone <-chan error
		if packets != nil {
			packetDone = packets.Done()
		}
		reconnect, networkChanged := false, false
		select {
		case <-ctx.Done():
			return
		case _, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			if debounce == nil {
				debounce = time.NewTimer(time.Second)
			} else {
				debounce.Reset(time.Second)
			}
			changed = debounce.C
			continue
		case <-changed:
			changed = nil
			reconnect, networkChanged = true, true
		case <-ticker.C:
		case err := <-packetDone:
			r.mu.Lock()
			current := r.packets == packets
			r.mu.Unlock()
			if !current {
				// Wait for a replacement to be installed before subscribing to its exit.
				r.operations.Lock()
				r.operations.Unlock()
				continue
			}
			if ctx.Err() == nil {
				if err == nil {
					err = errors.New("The packet adapter stopped unexpectedly")
				}
				r.fail(err)
			}
			return
		}
		r.operations.Lock()
		if ctx.Err() != nil {
			r.operations.Unlock()
			return
		}
		r.mu.Lock()
		core := r.core
		reconnect = reconnect || r.reconnecting
		r.mu.Unlock()
		key := r.network.NetworkKey()
		var err error
		if !reconnect {
			err = r.coreCall(ctx, core, core.Check)
			reconnect = err != nil
		}
		if reconnect && ctx.Err() == nil {
			r.setReconnecting(true)
			err = r.coreCall(ctx, core, func() error {
				// The history describes the previous network, and this reconnect is not a drop.
				if networkChanged {
					core.ResetEndpointHistory()
				}
				if err := core.Reconnect(); err != nil {
					return err
				}
				return core.Check()
			})
			nextBetter = time.Now().Add(betterEvery)
		} else if err == nil && ctx.Err() == nil && !time.Now().Before(nextBetter) {
			nextBetter = time.Now().Add(betterEvery)
			// Hysteria2 is left out: the return to UDP has its own schedule.
			var better atomic.Bool
			err = r.coreCall(ctx, core, func() error {
				if core.TryBetter("hysteria2") == "" {
					return nil
				}
				better.Store(true)
				return core.Check()
			})
			if better.Load() && err == nil {
				r.mu.Lock()
				r.switchReason = "better"
				r.mu.Unlock()
			}
		}
		if err == nil && ctx.Err() == nil {
			r.mu.Lock()
			endpoint := core.ActiveEndpoint()
			changed := r.reconnecting || r.key != key || r.endpoint != endpoint
			r.key = key
			r.endpoint = endpoint
			r.reconnecting = false
			r.mu.Unlock()
			if changed {
				r.changed()
			}
		} else if ctx.Err() == nil {
			r.setReconnecting(true)
		}
		r.operations.Unlock()
		if ctx.Err() != nil {
			return
		}
	}
}

func (r *Real) fail(err error) {
	select {
	case r.failures <- err:
	default:
	}
}
