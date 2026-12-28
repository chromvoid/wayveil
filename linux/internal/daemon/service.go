package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"reflect"
	"sync"
	"time"

	"wayveil/linux/internal/access"
	"wayveil/linux/internal/nodechoice"
	"wayveil/linux/internal/profile"
	"wayveil/linux/internal/routing"
	"wayveil/linux/internal/tunnel"
)

type AccessManager interface {
	Snapshot() access.State
	Activate(context.Context, string) (access.Catalog, error)
	Refresh(context.Context) (access.Catalog, error)
	// Select pins a node; an empty id returns to the automatic choice.
	Select(context.Context, string) error
	// Candidates lists the nodes a managed connection may use; SaveCurrent records the node in use without a pin.
	Candidates(context.Context) (access.Candidates, error)
	SaveCurrent(string) error
	Remove(context.Context) error
}

type Options struct {
	Store   *access.Store
	Access  AccessManager
	Tunnel  tunnel.Tunnel
	Now     func() time.Time
	Wait    func(context.Context, time.Duration) error
	Version string
	// Latency times a TCP connection to a node's address (IP:443) outside the tunnel, and Resolve resolves a node's
	// server name there; by default both go through the physical network as the controller client does.
	Latency func(context.Context, string) (time.Duration, error)
	Resolve func(context.Context, string) ([]net.IP, error)
	// SkipDirect is how long connections and failovers skip the direct pass after one that found the direct
	// transports of every node closed, see nodechoice.DirectPass.
	SkipDirect time.Duration
}

type Service struct {
	mu           sync.Mutex
	commands     sync.Mutex
	store        *access.Store
	access       AccessManager
	tunnel       tunnel.Tunnel
	now          func() time.Time
	wait         func(context.Context, time.Duration) error
	ctx          context.Context
	cancel       context.CancelFunc
	state        State
	subscribers  map[chan State]struct{}
	pollWake     chan struct{}
	monitorWake  chan struct{}
	activeCancel context.CancelFunc
	activeDone   chan struct{}
	connectedAt  *int64
	restarting   bool
	latency      func(context.Context, string) (time.Duration, error)
	resolve      func(context.Context, string) ([]net.IP, error)
	// penalties hold the pauses of failed nodes across connections and passes remembers a network whose direct
	// transports are closed; only the connection goroutine uses them.
	penalties  nodechoice.Penalties
	passes     nodechoice.DirectPass
	skipDirect time.Duration
}

func NewService(options Options) (*Service, error) {
	if options.Store == nil {
		options.Store = access.NewStore("")
	}
	if options.Tunnel == nil {
		var err error
		options.Tunnel, err = newServiceTunnel(options.Store.Directory())
		if err != nil {
			return nil, err
		}
	}
	if options.Access == nil {
		options.Access = access.NewManager(options.Store, nil)
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	if options.Wait == nil {
		options.Wait = waitContext
	}
	if options.Version == "" {
		options.Version = access.AppVersion
	}
	if options.Latency == nil {
		options.Latency = nodechoice.DialLatency(access.ProtectSocket)
	}
	if options.SkipDirect == 0 {
		options.SkipDirect = nodechoice.SkipDirect
	}
	if options.Resolve == nil {
		resolver := access.Resolver(options.Store)
		options.Resolve = func(ctx context.Context, host string) ([]net.IP, error) { return resolver.LookupIP(ctx, "ip", host) }
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{store: options.Store, access: options.Access, tunnel: options.Tunnel, now: options.Now, wait: options.Wait, ctx: ctx, cancel: cancel, subscribers: map[chan State]struct{}{}, pollWake: make(chan struct{}, 1), monitorWake: make(chan struct{}, 1), state: State{Phase: "disconnected", Version: options.Version},
		latency: options.Latency, resolve: options.Resolve, penalties: nodechoice.Penalties{}, skipDirect: options.SkipDirect}
	if err := s.syncState(); err != nil {
		cancel()
		return nil, err
	}
	return s, nil
}

func waitContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

var errWake = errors.New("Service state changed.")

func wake(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// A cancellable wait keeps the clock replaceable in state-machine tests.
func (s *Service) sleep(ctx context.Context, d time.Duration, ch <-chan struct{}) error {
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.wait(child, d) }()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-done:
		return err
	case <-ch:
		return errWake
	}
}

func (s *Service) Snapshot() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := s.state
	// The public state contains summaries only; copy slices and pointers for callers.
	if state.Catalog != nil {
		c := *state.Catalog
		c.Nodes = append([]NodeSummary{}, c.Nodes...)
		state.Catalog = &c
	}
	if state.Profile != nil {
		p := *state.Profile
		state.Profile = &p
	}
	state.Stats = s.statsLocked()
	return state
}

func (s *Service) statsLocked() tunnel.Stats {
	if s.state.Phase != "connected" && s.state.Phase != "reconnecting" {
		return tunnel.Stats{}
	}
	stats := s.tunnel.Stats()
	if s.connectedAt != nil {
		value := *s.connectedAt
		stats.ConnectedAt = &value
	}
	return stats
}

func (s *Service) publishLocked() {
	state := s.state
	state.Stats = s.statsLocked()
	for ch := range s.subscribers {
		select {
		case ch <- state:
		default:
			close(ch)
			delete(s.subscribers, ch)
		}
	}
}

func (s *Service) Subscribe() (<-chan State, func()) {
	s.mu.Lock()
	ch := make(chan State, 64)
	s.subscribers[ch] = struct{}{}
	state := s.state
	state.Stats = s.statsLocked()
	ch <- state
	s.mu.Unlock()
	wake(s.pollWake)
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			s.mu.Lock()
			if _, ok := s.subscribers[ch]; ok {
				delete(s.subscribers, ch)
				close(ch)
			}
			s.mu.Unlock()
			wake(s.pollWake)
		})
	}
}

func (s *Service) syncState() error {
	saved, err := s.store.ReadAccess()
	if err != nil {
		return err
	}
	static, err := s.store.ReadProfile()
	if err != nil {
		return err
	}
	manager := s.access.Snapshot()
	s.mu.Lock()
	defer s.mu.Unlock()
	before := s.state
	s.state.Mode = "none"
	s.state.Access = AccessSummary{}
	s.state.Profile = nil
	s.state.SelectedNode = ""
	s.state.NodeSelection = "auto"
	if static != nil {
		s.state.Mode = "static"
		s.state.Profile = &ProfileSummary{Name: static.Name, Server: static.Server}
	}
	if saved != nil {
		s.state.Mode = "managed"
		s.state.Access = AccessSummary{Pending: saved.Device == "", Activated: saved.Device != ""}
		s.state.SelectedNode = saved.Node
		if saved.Pinned {
			s.state.NodeSelection = "pinned"
		}
	}
	s.state.Catalog = nil
	if manager.Catalog != nil && saved != nil {
		catalog := manager.Catalog
		summary := &CatalogSummary{Label: catalog.Label, ExpiresAt: catalog.ExpiresAt, Nodes: []NodeSummary{}}
		for _, n := range catalog.Nodes {
			summary.Nodes = append(summary.Nodes, NodeSummary{ID: n.ID, Name: n.Name, Location: n.Location, PortMbps: n.PortMbps, Ready: n.Ready(), TicketExpiresAt: n.ExpiresAt})
		}
		s.state.Catalog = summary
		// A pinned node stays the selected one while it is missing from the catalog.
		if node := catalog.Selected(s.state.SelectedNode); node != nil && !saved.Pinned {
			s.state.SelectedNode = node.ID
		}
	}
	s.state.AccessError = nil
	if manager.Error != "" {
		code := ErrorCode(access.Failure{Code: manager.Error})
		s.state.AccessError = &code
	}
	if !reflect.DeepEqual(before, s.state) {
		s.publishLocked()
	}
	return nil
}

func (s *Service) loading(value bool) {
	s.mu.Lock()
	if s.state.Loading != value {
		s.state.Loading = value
		s.publishLocked()
	}
	s.mu.Unlock()
}
func (s *Service) phase(ctx context.Context, value string, err error) {
	s.mu.Lock()
	if ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	s.state.Phase = value
	s.state.Error = nil
	if err != nil {
		code := ErrorCode(err)
		s.state.Error = &code
	}
	s.publishLocked()
	s.mu.Unlock()
}
func (s *Service) active() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.activeDone != nil }

func (s *Service) Handle(ctx context.Context, method string, raw json.RawMessage) (any, error) {
	var text struct {
		Text *string `json:"text"`
	}
	var node struct {
		Node *string `json:"node"`
	}
	var overrides struct {
		Direct []string `json:"direct"`
		Proxy  []string `json:"proxy"`
	}
	switch method {
	case "activate", "import_profile":
		if err := DecodeParams(raw, &text); err != nil {
			return nil, err
		}
		if text.Text == nil {
			return nil, rpcError("invalid_request")
		}
	case "select":
		if err := DecodeParams(raw, &node); err != nil {
			return nil, err
		}
		if node.Node == nil {
			return nil, rpcError("invalid_request")
		}
	case "set_overrides":
		if err := DecodeParams(raw, &overrides); err != nil {
			return nil, err
		}
		if overrides.Direct == nil || overrides.Proxy == nil {
			return nil, rpcError("invalid_request")
		}
	case "status", "remove_profile", "refresh", "remove_access", "connect", "disconnect", "routing":
		if err := DecodeParams(raw, &struct{}{}); err != nil {
			return nil, err
		}
	default:
		return nil, rpcError("unknown_method")
	}
	if method == "status" {
		return s.Snapshot(), nil
	}
	if method == "disconnect" {
		if err := s.disconnect(ctx); err != nil {
			return nil, err
		}
		return s.Snapshot(), nil
	}
	s.commands.Lock()
	defer s.commands.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	switch method {
	case "activate", "import_profile", "remove_profile", "remove_access":
		if s.active() {
			return nil, rpcError("disconnect_first")
		}
	}
	var err error
	switch method {
	case "activate":
		s.loading(true)
		_, err = s.access.Activate(ctx, *text.Text)
		s.loading(false)
	case "import_profile":
		var p profile.Profile
		p, err = profile.Parse(*text.Text)
		if err == nil {
			err = s.store.SaveProfile(p)
		}
	case "remove_profile":
		err = s.store.RemoveProfile()
	case "refresh":
		s.loading(true)
		_, err = s.access.Refresh(ctx)
		s.loading(false)
	case "select":
		err = s.access.Select(ctx, *node.Node)
	case "remove_access":
		s.loading(true)
		err = s.access.Remove(ctx)
		s.loading(false)
	case "set_overrides":
		err = s.store.SaveExclusions(routing.Exclusions{Format: 1, Direct: overrides.Direct, Proxy: overrides.Proxy})
	case "routing":
		document, e := s.store.ReadRoutingDocument()
		if e != nil {
			return nil, e
		}
		exclusions, e := s.store.ReadExclusions()
		if e != nil {
			return nil, e
		}
		return struct {
			Categories []routing.Category `json:"categories"`
			Direct     []string           `json:"direct"`
			Proxy      []string           `json:"proxy"`
		}{document.Categories, exclusions.Direct, exclusions.Proxy}, nil
	case "connect":
		return s.connect()
	}
	if syncErr := s.syncState(); err == nil {
		err = syncErr
	}
	if err != nil {
		if method == "refresh" {
			s.failTerminal(err)
		}
		return nil, err
	}
	if (method == "select" || method == "set_overrides" || method == "refresh") && s.active() {
		wake(s.monitorWake)
	}
	wake(s.pollWake)
	return s.Snapshot(), nil
}

func (s *Service) connect() (any, error) {
	s.mu.Lock()
	if s.activeDone != nil {
		s.mu.Unlock()
		return s.Snapshot(), nil
	}
	if s.ctx.Err() != nil {
		s.mu.Unlock()
		return nil, rpcError("unavailable")
	}
	if s.state.Mode == "none" {
		s.mu.Unlock()
		return nil, rpcError("profile_required")
	}
	if checked, ok := s.tunnel.(interface{ CheckPermissions() error }); ok {
		if err := checked.CheckPermissions(); err != nil {
			s.mu.Unlock()
			return nil, err
		}
	}
	managed := s.state.Mode == "managed"
	ctx, cancel := context.WithCancel(s.ctx)
	done := make(chan struct{})
	s.activeCancel, s.activeDone = cancel, done
	s.state.Phase = "connecting"
	s.state.Error = nil
	s.publishLocked()
	s.mu.Unlock()
	go s.connection(ctx, done, managed)
	return s.Snapshot(), nil
}

func (s *Service) disconnect(ctx context.Context) error {
	s.mu.Lock()
	cancel, done := s.activeCancel, s.activeDone
	if done == nil {
		s.state.Phase = "disconnected"
		s.state.Error = nil
		s.publishLocked()
		s.mu.Unlock()
		return nil
	}
	s.state.Phase = "disconnecting"
	s.state.Error = nil
	s.publishLocked()
	cancel()
	s.mu.Unlock()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-done:
		return nil
	}
}

func (s *Service) connection(ctx context.Context, done chan struct{}, managed bool) {
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.tunnel.Stop(stopCtx)
		s.mu.Lock()
		s.activeCancel = nil
		s.activeDone = nil
		s.connectedAt = nil
		if s.state.Phase != "error" {
			s.state.Phase = "disconnected"
			s.state.Error = nil
		}
		s.publishLocked()
		close(done)
		s.mu.Unlock()
		wake(s.pollWake)
	}()
	if managed {
		s.managed(ctx)
		return
	}
	s.static(ctx)
}

// connected records when the tunnel came up.
func (s *Service) connected() {
	s.mu.Lock()
	now := s.now().Unix()
	s.connectedAt = &now
	s.mu.Unlock()
}

// static keeps the imported profile connected and restarts the tunnel when its routing rules change.
func (s *Service) static(ctx context.Context) {
	config, rules, err := s.configuration(nil)
	if err == nil {
		err = s.launch(ctx, nil, config, false)
	}
	if err != nil {
		if ctx.Err() == nil {
			s.phase(ctx, "error", startError(err))
		}
		return
	}
	s.connected()
	activeRules := rules
	s.phase(ctx, s.connectionPhase(), nil)
	for {
		if err := s.sleep(ctx, 30*time.Second, s.monitorWake); err != nil && !errors.Is(err, errWake) {
			return
		}
		config, rules, err = s.configuration(nil)
		if err != nil {
			s.phase(ctx, "error", startError(err))
			return
		}
		if !bytes.Equal(activeRules, rules) {
			// New routing rules restart the tunnel while the connection runs.
			if _, err = s.restart(ctx, nil, config, nil, func() bool { return ctx.Err() == nil }); err != nil {
				if ctx.Err() == nil {
					s.phase(ctx, "error", startError(err))
				}
				return
			}
			activeRules = rules
			s.phase(ctx, s.connectionPhase(), nil)
		}
	}
}

// restart restarts the tunnel on config once due holds, and reports whether it restarted. The blocking preparation
// comes first: the phase it publishes under the service's lock, then prepare. due, which reads only memory and the
// tunnel's state, decides right before the restart, with no call between that could block; when it does not hold,
// the caller publishes the tunnel's phase again.
func (s *Service) restart(ctx context.Context, node *access.CatalogNode, config []byte, prepare func(), due func() bool) (bool, error) {
	s.mu.Lock()
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return false, err
	}
	s.restarting = true
	s.state.Phase = "reconnecting"
	s.state.Error = nil
	s.publishLocked()
	s.mu.Unlock()
	if prepare != nil {
		prepare()
	}
	restarted := due()
	var err error
	if restarted {
		err = s.launch(ctx, node, config, true)
	}
	s.mu.Lock()
	s.restarting = false
	s.mu.Unlock()
	return restarted, err
}

// launch is the common path for starts and restarts, including renewals. A successful direct connection
// ends the remembered skip before a reconnect can begin, without waiting for a healthy monitor cycle.
func (s *Service) launch(ctx context.Context, node *access.CatalogNode, config []byte, restart bool) error {
	var err error
	if restart {
		err = s.tunnel.Restart(ctx, config)
	} else {
		err = s.tunnel.Start(ctx, config)
	}
	if err == nil {
		if node == nil {
			// An imported profile has no indirect endpoints.
			s.passes = nodechoice.DirectPass{}
		} else {
			s.passes.Track(ctx, s.now(), *node, func() *string { return s.tunnel.Stats().ActiveEndpoint }, s.resolve)
		}
	}
	return err
}

func (s *Service) configuration(node *access.CatalogNode) ([]byte, []byte, error) {
	var p *profile.Profile
	var endpoints []json.RawMessage
	var preferred *string
	if node != nil {
		p = node.Profile
		endpoints = node.Endpoints
		var err error
		preferred, err = s.managedConnection().Preferred(node.ID)
		if err != nil {
			return nil, nil, err
		}
	} else {
		var err error
		p, err = s.store.ReadProfile()
		if err != nil {
			return nil, nil, err
		}
	}
	if p == nil {
		return nil, nil, rpcError("profile_required")
	}
	document, err := s.store.ReadRoutingDocument()
	if err != nil {
		return nil, nil, err
	}
	exclusions, err := s.store.ReadExclusions()
	if err != nil {
		return nil, nil, err
	}
	rules, err := json.Marshal(routing.Merge(document, exclusions))
	if err != nil {
		return nil, nil, err
	}
	config, err := tunnel.Create(*p, rules, endpoints, preferred)
	return config, rules, err
}

func (s *Service) managedConnection() ManagedConnection {
	return ManagedConnection{Store: s.store, Tunnel: s.tunnel, Now: s.now}
}

func (s *Service) rememberEndpoint(node *access.CatalogNode) { s.managedConnection().Remember(node) }

func (s *Service) connectionPhase() string { return ConnectionPhase(s.tunnel) }

func startError(err error) error {
	if errors.Is(err, tunnel.ErrPermissionDenied) || errors.Is(err, tunnel.ErrRoutingConflict) || errors.Is(err, tunnel.ErrDNSConflict) || errors.Is(err, tunnel.ErrRPFilterStrict) || errors.Is(err, tunnel.ErrIPv6Disabled) {
		return err
	}
	return rpcError("start_failed")
}

func (s *Service) retryUDP(ctx context.Context, node *access.CatalogNode) {
	_, _ = s.managedConnection().RetryUDP(ctx, node)
}

func (s *Service) failTerminal(err error) {
	var failure access.Failure
	if !errors.As(err, &failure) || !failure.Terminal() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activeCancel == nil || s.state.Mode != "managed" {
		return
	}
	code := ErrorCode(err)
	s.state.Phase = "error"
	s.state.Error = &code
	s.publishLocked()
	s.activeCancel()
}

func (s *Service) Run(ctx context.Context) {
	child, cancel := context.WithCancel(s.ctx)
	pollDone := make(chan struct{})
	defer func() { cancel(); <-pollDone }()
	go func() { defer close(pollDone); s.poll(child) }()
	failures := s.tunnel.Failures()
	var changes <-chan struct{}
	if observed, ok := s.tunnel.(interface{ Changes() <-chan struct{} }); ok {
		changes = observed.Changes()
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.ctx.Done():
			return
		case _, ok := <-changes:
			if !ok {
				changes = nil
				continue
			}
			phase := s.connectionPhase()
			s.mu.Lock()
			if !s.restarting && s.activeCancel != nil && (s.state.Phase == "connected" || s.state.Phase == "reconnecting") && s.state.Phase != phase {
				s.state.Phase = phase
				s.state.Error = nil
				s.publishLocked()
			}
			s.mu.Unlock()
			wake(s.monitorWake)
		case _, ok := <-failures:
			if !ok {
				failures = nil
				continue
			}
			s.mu.Lock()
			active := s.activeCancel
			if active != nil {
				s.state.Phase = "error"
				code := "tunnel_failed"
				s.state.Error = &code
				s.publishLocked()
				active()
			}
			s.mu.Unlock()
		}
	}
}

func (s *Service) poll(ctx context.Context) {
	for {
		s.mu.Lock()
		enabled := len(s.subscribers) > 0 && s.state.Mode == "managed" && s.activeDone == nil
		ready := false
		if s.state.Catalog != nil {
			for _, n := range s.state.Catalog.Nodes {
				ready = ready || n.Ready
			}
		}
		s.mu.Unlock()
		if !enabled {
			select {
			case <-ctx.Done():
				return
			case <-s.pollWake:
				continue
			}
		}
		delay := 5 * time.Second
		if ready {
			delay = 60 * time.Second
		}
		if err := s.sleep(ctx, delay, s.pollWake); err != nil {
			if errors.Is(err, errWake) {
				continue
			}
			return
		}
		if ctx.Err() != nil {
			return
		}
		s.mu.Lock()
		enabled = len(s.subscribers) > 0 && s.state.Mode == "managed" && s.activeDone == nil
		s.mu.Unlock()
		if !enabled {
			continue
		}
		s.commands.Lock()
		s.loading(true)
		_, _ = s.access.Refresh(ctx)
		s.loading(false)
		_ = s.syncState()
		s.commands.Unlock()
	}
}

func (s *Service) Close(ctx context.Context) error { s.cancel(); return s.disconnect(ctx) }
