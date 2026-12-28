package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"reflect"
	"slices"
	"time"

	"wayveil/linux/internal/access"
	"wayveil/linux/internal/daemon"
	"wayveil/linux/internal/nodechoice"
	"wayveil/linux/internal/profile"
	"wayveil/linux/internal/tunnel"
)

var ErrInvalidEndpoints = errors.New("Unknown endpoint ID")

// errStopped ends Run without an error once its context is cancelled.
var errStopped = errors.New("The gateway was stopped")

type Access interface {
	Candidates(context.Context) (access.Candidates, error)
	SaveCurrent(string) error
	Snapshot() access.State
}

type Options struct {
	Store      *access.Store
	Access     Access
	Tunnel     tunnel.Tunnel
	StatusPath string
	Version    string
	// Node pins this run to one node; otherwise the gateway moves to another node when its node fails.
	Node      string
	Relay     string
	Fallback  access.Relay
	Endpoints []string
	UDPRetry  time.Duration
	// FailoverAfter is how long the tunnel may keep reconnecting before the gateway moves to another node.
	// FailoverOfflineAfter applies instead while the controller is unreachable too, which points at the uplink.
	FailoverAfter        time.Duration
	FailoverOfflineAfter time.Duration
	// Latency times a TCP connection to a node's address (IP:443) over the uplink. With it a run without a pin
	// tries a notably faster node than the saved one first and later moves, on the target's direct transports
	// alone, to a node that stays notably faster or, from a tunnel through a relay or a CDN endpoint, to a node with
	// direct transports; without it nodes are taken in the catalog's order and the tunnel never moves while it works.
	Latency func(context.Context, string) (time.Duration, error)
	// The tunnel moves to a node notably faster in LatencyWins measurements in a row, taken every LatencyInterval,
	// once it carries less than QuietTraffic bytes per second over QuietWindow, and then not again for MoveHold.
	LatencyInterval time.Duration
	LatencyWins     int
	QuietTraffic    uint64
	QuietWindow     time.Duration
	MoveHold        time.Duration
	// SkipDirect is how long connections and failovers skip the direct pass after one that found the direct
	// transports of every node closed, see nodechoice.DirectPass.
	SkipDirect time.Duration
	Resolve    func(context.Context, string) ([]net.IP, error)
	Notify     func() error
	Now        func() time.Time
	Wait       func(context.Context, time.Duration) error
}

func wait(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Run retains the TUN after readiness: the shared core exchanges transports within a node,
// and the gateway moves the tunnel to another node through a restart.
func Run(ctx context.Context, options Options) (result error) {
	if options.Fallback.ID != "" && (options.Node == "" || options.Relay != "" || len(options.Endpoints) != 0) {
		return ErrInvalidEndpoints
	}
	if options.Relay != "" {
		if options.Node == "" || len(options.Endpoints) > 0 {
			return ErrInvalidEndpoints
		}
		options.Endpoints = []string{options.Relay}
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	if options.Wait == nil {
		options.Wait = wait
	}
	if options.Notify == nil {
		options.Notify = notifyReady
	}
	if options.UDPRetry == 0 {
		options.UDPRetry = 30 * time.Minute
	}
	if options.FailoverAfter == 0 {
		options.FailoverAfter = nodechoice.FailoverAfter
	}
	if options.FailoverOfflineAfter == 0 {
		options.FailoverOfflineAfter = nodechoice.FailoverOfflineAfter
	}
	if options.LatencyInterval == 0 {
		options.LatencyInterval = 5 * time.Minute
	}
	if options.LatencyWins == 0 {
		options.LatencyWins = 6
	}
	if options.QuietTraffic == 0 {
		options.QuietTraffic = 20 << 10
	}
	if options.QuietWindow == 0 {
		options.QuietWindow = time.Minute
	}
	if options.MoveHold == 0 {
		options.MoveHold = time.Hour
	}
	if options.SkipDirect == 0 {
		options.SkipDirect = nodechoice.SkipDirect
	}
	status, err := newStatus(options.StatusPath, options.Version, options.UDPRetry, options.Now)
	if err != nil {
		return access.Failure{Code: "network_error"}
	}
	if policy, ok := options.Tunnel.(interface{ PolicySocksPort() int }); ok {
		status.policyPort = policy.PolicySocksPort
	}
	if options.Node != "" {
		status.state.NodeSelection = "pinned"
	}
	if err = status.update(func(*State) {}); err != nil {
		return access.Failure{Code: "network_error"}
	}
	lifetime, cancel := context.WithCancel(ctx)
	defer cancel()
	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-lifetime.Done():
				return
			case <-ticker.C:
				_ = status.update(func(*State) {})
			}
		}
	}()
	defer func() { cancel(); <-heartbeatDone }()
	defer func() {
		if options.Tunnel != nil {
			if reporter, ok := options.Tunnel.(interface{ LastStartReport() json.RawMessage }); ok {
				if report := reporter.LastStartReport(); len(report) > 0 {
					_ = status.update(func(state *State) { state.LastStart = append(json.RawMessage{}, report...) })
				}
			}
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer stopCancel()
			done := make(chan struct{})
			go func() { _ = options.Tunnel.Stop(stopCtx); close(done) }()
			select {
			case <-done:
			case <-stopCtx.Done():
			}
		}
		if result != nil {
			code := daemon.ErrorCode(result)
			_ = status.phase("error", &code)
		} else {
			_ = status.phase("stopped", nil)
		}
	}()
	if options.Store == nil || options.Access == nil || options.Tunnel == nil {
		return access.Failure{Code: "start_failed"}
	}
	saved, err := options.Store.ReadAccess()
	if err != nil || saved == nil || saved.Device == "" {
		return access.Failure{Code: "unauthorized"}
	}
	if checked, ok := options.Tunnel.(interface{ CheckPermissions() error }); ok {
		if err := checked.CheckPermissions(); err != nil {
			return err
		}
	}
	r := &runner{options: options, status: status, lifetime: lifetime, choice: nodechoice.Failover{Penalties: nodechoice.Penalties{}},
		policy: daemon.ManagedConnection{Store: options.Store, Tunnel: options.Tunnel, Now: options.Now,
			UDPRetry: options.UDPRetry, FallbackRelay: options.Fallback.ID}}
	if options.Relay != "" {
		// A forced relay has no transport choice to remember for an automatic run.
		r.policy.Store = nil
	}
	if err = r.selection(access.Candidates{Node: saved.Node, Pinned: saved.Pinned}); err != nil {
		return access.Failure{Code: "network_error"}
	}
	if err = r.start(); err != nil {
		if errors.Is(err, errStopped) || ctx.Err() != nil {
			return nil
		}
		return err
	}
	// The planned measurements count from the connection.
	r.move.node, r.move.due = r.node.ID, options.Now().Add(options.LatencyInterval)
	r.policy.Remember(&r.node)
	if err = observe(status, options.Tunnel, &r.node, r.policy, "connect"); err != nil {
		return access.Failure{Code: "network_error"}
	}
	if err = status.phase(daemon.ConnectionPhase(options.Tunnel), nil); err != nil {
		return access.Failure{Code: "network_error"}
	}
	if err = options.Notify(); err != nil {
		return access.Failure{Code: "start_failed"}
	}
	status.mu.Lock()
	status.ready = true
	status.mu.Unlock()
	var changes <-chan struct{}
	if observed, ok := options.Tunnel.(interface{ Changes() <-chan struct{} }); ok {
		changes = observed.Changes()
	}
	failures := options.Tunnel.Failures()
	changed := func() error {
		r.policy.Remember(&r.node)
		r.trackDirect()
		if err := observe(status, options.Tunnel, &r.node, r.policy, "reconnect"); err != nil {
			return err
		}
		r.track(true)
		return status.phase(daemon.ConnectionPhase(options.Tunnel), nil)
	}
	// failover first applies the changes the tunnel reported during a blocking call, so a recovery restarts the count.
	failover := func() (bool, error) {
		for pending := true; pending; {
			select {
			case _, ok := <-changes:
				if !ok {
					changes = nil
				} else if err := changed(); err != nil {
					return false, access.Failure{Code: "network_error"}
				}
			default:
				pending = false
			}
		}
		return r.failover()
	}
	for {
		// The tunnel may have started reconnecting during a blocking call, so the wait follows its state now.
		r.track(false)
		err = monitorWait(lifetime, options.Wait, r.nextCheck(), changes, failures, changed)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return access.Failure{Code: "tunnel_failed"}
		}
		r.policy.Remember(&r.node)
		switched, _ := r.policy.RetryUDP(lifetime, &r.node)
		reason := "reconnect"
		if switched {
			reason = "udp_retry"
		}
		if err = observe(status, options.Tunnel, &r.node, r.policy, reason); err != nil {
			return access.Failure{Code: "network_error"}
		}
		r.track(false)
		r.trackDirect()
		if err = status.phase(daemon.ConnectionPhase(options.Tunnel), nil); err != nil {
			return access.Failure{Code: "network_error"}
		}
		// The failover is decided before the catalog request, with the last one's result, and again after it,
		// so the request does not delay it. While the controller was unreachable, the request first tells
		// whether it is back.
		attempted := false
		if !r.choice.Offline() {
			attempted, err = failover()
		}
		if errors.Is(err, errStopped) || ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		found, err := r.candidates()
		if ctx.Err() != nil {
			return nil
		}
		r.catalog(found, err)
		if err != nil {
			var failure access.Failure
			// Candidates already tries the allowed cache. A relay pin needs a catalog
			// that still offers its pair before it can keep carrying traffic.
			if options.Relay != "" || (errors.As(err, &failure) && failure.Terminal()) {
				return err
			}
			r.move.reset()
			continue
		}
		if err = r.selection(found); err != nil {
			return access.Failure{Code: "network_error"}
		}
		if r.unsaved {
			r.saveCurrent()
		}
		if !attempted {
			_, err = failover()
		}
		if err == nil {
			err = r.renew()
		}
		if err == nil {
			err = r.faster()
		}
		if errors.Is(err, errStopped) || ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// candidate is a catalog node with its transports narrowed by --endpoints.
type candidate struct{ full, node access.CatalogNode }

func candidateID(c candidate) string { return c.full.ID }

func candidateOnline(c candidate) bool { return nodechoice.Online(c.full) }

type runner struct {
	options  Options
	status   *statusFile
	lifetime context.Context
	policy   daemon.ManagedConnection
	// node is the node in use with its transports narrowed; pin is the node this run must not leave.
	node  access.CatalogNode
	pin   string
	found access.Candidates
	// choice times the node's failures and holds the pauses of failed nodes; passes remembers a network whose direct
	// transports are closed.
	choice nodechoice.Failover
	passes nodechoice.DirectPass
	// unsaved is set while the node in use could not be saved as the current one.
	unsaved bool
	// direct is set while the node in use runs on its direct transports alone, fewer than it offers.
	direct bool
	// latencies are the measurements taken before the first connection, nil until then; move plans a move
	// to a notably faster node or away from a relay.
	latencies map[string]time.Duration
	move      move
}

// move follows the measurements that may move the tunnel to a notably faster node.
type move struct {
	// node is the node the measurements compare with; due is when the next measurement is taken.
	node string
	due  time.Time
	// wins counts the measurements in a row in which each node was notably faster, or had direct transports while
	// the tunnel ran through a relay or a CDN endpoint; relayed tells which of the two the last measurement found.
	// target is the node the tunnel moves to once it is quiet.
	wins    map[string]int
	target  string
	relayed bool
	// sampled and traffic are when the tunnel's traffic was last read for a planned move and its count then.
	sampled time.Time
	traffic uint64
	// hold is when the next planned move may follow the last one.
	hold time.Time
}

// reset starts the measurements anew once the run may move again.
func (m *move) reset() { *m = move{hold: m.hold} }

// cancel drops the planned move and the count of measurements in a row.
func (m *move) cancel() {
	m.wins, m.target, m.relayed, m.sampled, m.traffic = nil, "", false, time.Time{}, 0
}

func (r *runner) now() time.Time { return r.options.Now() }

// Narrow each fresh or cached catalog before it reaches the startup and renewal paths.
// The endpoint filter then applies its usual missing-ID and endpoint-removal rules.
func (r *runner) candidates() (access.Candidates, error) {
	found, err := r.options.Access.Candidates(r.lifetime)
	if err != nil || r.options.Relay == "" && r.options.Fallback.ID == "" {
		return found, err
	}
	nodes := found.Nodes
	found.Nodes = nil
	for _, node := range nodes {
		if node.ID != r.options.Node || !node.Ready() {
			continue
		}
		if r.options.Fallback.ID != "" {
			node, err = withFallback(node, r.options.Fallback)
			if err == nil {
				found.Nodes = []access.CatalogNode{node}
			}
			return found, err
		}
		node, err := relayNode(node, r.options.Relay)
		if err != nil {
			return found, err
		}
		// A cached catalog without the pair cannot establish whether the controller offers it now.
		if !found.Cached || len(node.Endpoints) > 0 {
			found.Nodes = []access.CatalogNode{node}
		}
		break
	}
	return found, nil
}

// Build a private dial list from each catalog, including ticket renewals.
// The relay changes only the destination, never the exit's identity or credentials.
func withFallback(node access.CatalogNode, relay access.Relay) (access.CatalogNode, error) {
	var direct []json.RawMessage
	var fallback json.RawMessage
	for _, raw := range node.Endpoints {
		if endpointID(raw) == relay.ID {
			return node, ErrInvalidEndpoints
		}
		if access.RouteTier(raw) != 3 {
			continue
		}
		direct = append(direct, raw)
		var point struct {
			Endpoint
			profile.Profile
			Tier int `json:"route_tier"`
		}
		if err := json.Unmarshal(raw, &point); err != nil {
			return node, err
		}
		if point.Kind == "hysteria2" && fallback == nil {
			if point.Server == relay.Server || point.ServerName == "" || point.Port != 443 {
				return node, ErrInvalidEndpoints
			}
			point.ID, point.Server, point.Port, point.Tier = relay.ID, relay.Server, relay.Port, 4
			var err error
			fallback, err = json.Marshal(point)
			if err != nil {
				return node, err
			}
		}
	}
	if fallback == nil {
		return node, ErrInvalidEndpoints
	}
	node.Endpoints = append(direct, fallback)
	return node, nil
}

func relayNode(node access.CatalogNode, id string) (access.CatalogNode, error) {
	node.Endpoints = nil
	relay := node.Relay(id)
	if relay.ID == "" {
		return node, nil
	}
	p := *node.Profile
	p.Server, p.Port = relay.Server, relay.Port
	raw, err := json.Marshal(struct {
		Endpoint
		profile.Profile
	}{Endpoint{id, "hysteria2"}, p})
	if err != nil {
		return node, err
	}
	node.Profile, node.Endpoints = &p, []json.RawMessage{raw}
	return node, nil
}

// selection pins the run to --node or to a node the user chose; otherwise the gateway selects nodes itself.
func (r *runner) selection(found access.Candidates) error {
	r.pin = r.options.Node
	if r.pin == "" && found.Pinned {
		r.pin = found.Node
	}
	mode := "auto"
	if r.pin != "" {
		mode = "pinned"
	}
	return r.status.selection(mode)
}

// trackDirect ends a skipped direct pass once the connected tunnel runs on a direct transport.
func (r *runner) trackDirect() {
	if daemon.ConnectionPhase(r.options.Tunnel) == "connected" {
		r.passes.Track(r.lifetime, r.now(), r.node, r.active, r.options.Resolve)
	}
}

// track times the tunnel's state; changed reports a change the tunnel has just reported.
func (r *runner) track(changed bool) {
	reconnecting := daemon.ConnectionPhase(r.options.Tunnel) == "reconnecting"
	r.choice.Track(r.now(), r.node.ID, reconnecting, nodechoice.LastReconnect(r.options.Tunnel), changed)
}

// plan lists the nodes to try in order, without the excluded one. A pinned run tries only its node.
// With strict set, an endpoint ID that none of the nodes offers is an invalid argument, as with a single node.
func (r *runner) plan(found access.Candidates, exclude string, strict bool) ([]candidate, error) {
	nodes := nodechoice.Plan(found, r.pin, exclude, r.choice.Penalties, r.now())
	if len(nodes) == 0 {
		return nil, nil
	}
	plan := []candidate{}
	seen := map[string]bool{}
	var failure error
	for _, full := range nodes {
		node, err := filterEndpoints(full, r.options.Endpoints)
		if err != nil && !errors.Is(err, ErrInvalidEndpoints) {
			failure = err
			continue
		}
		for _, raw := range node.Endpoints {
			seen[endpointID(raw)] = true
		}
		// A node left without transports is not ready for this gateway.
		if len(r.options.Endpoints) == 0 || len(node.Endpoints) > 0 {
			plan = append(plan, candidate{full: full, node: node})
		}
	}
	if strict && len(plan) == 0 && failure != nil {
		return nil, failure
	}
	for _, id := range r.options.Endpoints {
		if strict && !seen[id] {
			return nil, ErrInvalidEndpoints
		}
	}
	return plan, nil
}

// start connects to the first node that comes up. Without a pin the candidates are tried on their direct transports
// before their full sets (see nodechoice.Attempts), a node that fails is paused and the next attempt follows at once;
// the retry delay applies only after a round in which no node came up.
func (r *runner) start() error {
	delay := 5 * time.Second
	first := ""
	for {
		if r.lifetime.Err() != nil {
			return errStopped
		}
		found, err := r.candidates()
		if r.lifetime.Err() != nil {
			return errStopped
		}
		if err == nil {
			if err = r.selection(found); err != nil {
				return access.Failure{Code: "network_error"}
			}
			// Rebuild once per observed pin change; repeated selects have a bounded preparation budget.
		rebuild:
			for changes := 0; changes <= len(found.Nodes)+1; changes++ {
				pin := r.pin
				var plan []candidate
				if plan, err = r.plan(found, "", true); err != nil {
					return err
				}
				// The nodes are measured once, in the first round that offers a choice; later rounds reuse it.
				// A latency win only puts the node first, and counts only on direct transports.
				skip, won := r.passes.Skipped(r.now()), false
				if r.pin == "" && r.options.Latency != nil && len(plan) > 1 && !skip {
					if r.latencies == nil {
						nodes := []access.CatalogNode{}
						for _, next := range plan {
							nodes = append(nodes, next.full)
						}
						r.latencies = nodechoice.Measure(r.lifetime, nodes, r.options.Latency, r.options.Resolve)
					}
					won = nodechoice.Prefer(plan, candidateID, candidateOnline, found.Node, r.latencies, r.choice.Penalties, r.now(), r.hasDirect)
				}
				// A single node starts once, on its full set, as it always did.
				attempts := r.attempts(plan, won, skip || pin != "" || len(found.Nodes) < 2)
				// A pinned node that is missing or not ready is awaited like a node that is still activating.
				err = access.Failure{Code: "activating"}
				if found.Cached {
					err = access.Failure{Code: "network_error"}
				}
				for i, attempt := range attempts {
					next := plan[attempt.Index]
					// The preparation: the node's servers, its configuration and, last, the pin.
					if err = describeNode(r.lifetime, r.status, next.full, r.options); err != nil {
						return access.Failure{Code: "network_error"}
					}
					config, configured := configuration(attempt.Node, r.policy)
					r.repin()
					if r.pin != pin {
						continue rebuild
					}
					if !r.startDue(next.full.ID, attempt.Narrowed && !attempt.Ranked) {
						continue
					}
					if first == "" {
						first = next.full.ID
					}
					err = configured
					if err == nil {
						err = r.launch(attempt.Node, config, false)
					}
					if r.lifetime.Err() != nil {
						return errStopped
					}
					if err == nil {
						r.node, r.found, r.direct = attempt.Node, found, attempt.Narrowed
						r.choice.Catalog(r.now(), found.Cached)
						if r.pin == "" {
							r.passes.Connected(attempts, i, r.now(), r.options.SkipDirect, r.onDirect)
						}
						return r.started(found, first)
					}
					_ = observe(r.status, r.options.Tunnel, &next.node, r.policy, "connect")
					stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
					_ = r.options.Tunnel.Stop(stopCtx)
					stopCancel()
					if errors.Is(err, tunnel.ErrRoutingConflict) || errors.Is(err, tunnel.ErrPermissionDenied) {
						return err
					}
					err = access.Failure{Code: "start_failed"}
					if r.pin == "" && attempt.Last {
						r.choice.Penalties.Fail(next.full.ID, r.now())
					}
				}
				break
			}
		}
		var failure access.Failure
		if errors.As(err, &failure) && failure.Terminal() {
			return err
		}
		code := daemon.ErrorCode(err)
		if err = r.status.phase("connecting", &code); err != nil {
			return access.Failure{Code: "network_error"}
		}
		if r.options.Wait(r.lifetime, delay) != nil {
			return errStopped
		}
		delay = min(delay*2, 60*time.Second)
	}
}

// started keeps the node that came up as the current one and records the move from the node tried first.
func (r *runner) started(found access.Candidates, first string) error {
	if r.pin == "" && r.node.ID != found.Node {
		r.saveCurrent()
	}
	if first != r.node.ID {
		if err := r.status.nodeTransition(first, r.node.ID, "start_failed"); err != nil {
			return access.Failure{Code: "network_error"}
		}
	}
	return nil
}

// renew applies catalog changes for the node in use: a new ticket in place, other changes through a restart.
// A node that is no longer offered keeps its working tunnel unless this run requires a relay pair.
func (r *runner) renew() error {
	found := r.found
	target := r.node.ID
	if r.pin != "" {
		target = r.pin
	}
	index := slices.IndexFunc(found.Nodes, func(node access.CatalogNode) bool { return node.ID == target })
	if index < 0 {
		if r.options.Relay != "" {
			return access.Failure{Code: "node_unavailable"}
		}
		return nil
	}
	full := found.Nodes[index]
	replacement, err := filterEndpoints(full, r.options.Endpoints)
	if errors.Is(err, ErrInvalidEndpoints) {
		if len(replacement.Endpoints) == 0 {
			if others, _ := r.plan(found, target, false); r.pin == "" && len(others) > 0 {
				return nil
			}
			return access.Failure{Code: "start_failed"}
		}
	} else if err != nil {
		return nil
	}
	// Restart probes the replacement while the old transport still carries traffic.
	// End a pinned run as soon as its dial address is withdrawn.
	if r.options.Relay != "" &&
		(r.node.Profile.Server != replacement.Profile.Server || r.node.Profile.Port != replacement.Profile.Port) {
		return access.Failure{Code: "start_failed"}
	}
	// A node started on its direct transports keeps them until its tunnel restarts.
	current := replacement
	if r.direct && replacement.ID == r.node.ID {
		current = nodechoice.Within(replacement, r.node)
	}
	changed, err := daemon.ManagedConfigurationChanged(r.node, current)
	if err != nil {
		return nil
	}
	ticketChanged := r.node.ExpiresAt != current.ExpiresAt || r.node.Profile.Password != current.Profile.Password || !reflect.DeepEqual(r.node.Endpoints, current.Endpoints)
	if !changed && !ticketChanged {
		r.node = current
		if err = describeNode(r.lifetime, r.status, full, r.options); err != nil {
			return access.Failure{Code: "network_error"}
		}
		return nil
	}
	config, err := configuration(current, r.policy)
	if err != nil {
		return nil
	}
	r.repin()
	if !r.renewDue(target) {
		return nil
	}
	if !changed {
		err = r.options.Tunnel.Refresh(r.lifetime, config)
		if r.lifetime.Err() != nil {
			return errStopped
		}
		if err == nil {
			r.node = current
			if err = describeNode(r.lifetime, r.status, full, r.options); err != nil {
				return access.Failure{Code: "network_error"}
			}
			return nil
		}
		fmt.Fprintln(os.Stderr, "refresh_failed: Could not refresh the gateway ticket.")
		if !access.ShouldRenewTicket(r.node.ExpiresAt, replacement.ExpiresAt, r.now().Unix()) {
			return nil
		}
	}
	// The restart brings back the node's full set of transports.
	if config, err = configuration(replacement, r.policy); err != nil {
		return nil
	}
	if err = r.status.phase("reconnecting", nil); err != nil {
		return access.Failure{Code: "network_error"}
	}
	r.repin()
	if r.renewDue(target) {
		err = r.launch(replacement, config, true)
		if r.lifetime.Err() != nil {
			return errStopped
		}
		if errors.Is(err, tunnel.ErrPacketWorkerStopped) {
			return access.Failure{Code: "tunnel_failed"}
		}
		if err == nil {
			r.node, r.direct = replacement, false
			if err = describeNode(r.lifetime, r.status, full, r.options); err != nil {
				return access.Failure{Code: "network_error"}
			}
			r.policy.Remember(&r.node)
		}
	}
	// The phase follows the tunnel also when the check kept the tunnel as it is.
	if err = observe(r.status, r.options.Tunnel, &r.node, r.policy, "restart"); err != nil {
		return access.Failure{Code: "network_error"}
	}
	if err = r.status.phase(daemon.ConnectionPhase(r.options.Tunnel), nil); err != nil {
		return access.Failure{Code: "network_error"}
	}
	return nil
}

// saveCurrent records the node in use as the current one; a failed write is retried on the next cycle.
func (r *runner) saveCurrent() {
	r.unsaved = r.options.Access.SaveCurrent(r.node.ID) != nil
}

// Every start, refresh and restart follows one order. First comes all the blocking preparation: name lookups, the
// configuration with the stored transport preferences and the network key, status writes, and last repin, which
// reads the pin that a select may have saved since the catalog request. Then one check of the action's grounds,
// startDue, failoverDue, moveDue or renewDue, which reads only memory and the tunnel's state, so nothing it reads
// can change unseen before the action, which follows it with no call between that could block. A check that fails
// leaves the tunnel as it is, and the next cycle applies what changed.

// repin applies the pin saved in the store; it reports false when the store cannot be read.
func (r *runner) repin() bool {
	saved, err := r.options.Store.ReadAccess()
	if err != nil || saved == nil {
		return false
	}
	// Publishing the selection can wait for a heartbeat's status write. Finish it before the final read.
	// A status that cannot be written now is written at the next catalog request.
	_ = r.selection(access.Candidates{Node: saved.Node, Pinned: saved.Pinned})
	saved, err = r.options.Store.ReadAccess()
	if err != nil || saved == nil {
		return false
	}
	r.pin = r.options.Node
	if r.pin == "" && saved.Pinned {
		r.pin = saved.Node
	}
	return true
}

// launch is the common path for starts and restarts, including renewals. A successful direct connection
// ends the remembered skip before a reconnect can begin, without waiting for a healthy monitor cycle.
func (r *runner) launch(node access.CatalogNode, config []byte, restart bool) error {
	var err error
	if restart {
		err = r.options.Tunnel.Restart(r.lifetime, config)
	} else {
		err = r.options.Tunnel.Start(r.lifetime, config)
	}
	if err == nil {
		r.passes.Track(r.lifetime, r.now(), node, r.active, r.options.Resolve)
	}
	return err
}

// startDue is the ground for a start: with a pin, only the pinned node starts, on its full set.
func (r *runner) startDue(id string, narrowed bool) bool {
	return r.pin == "" || id == r.pin && !narrowed
}

// failoverDue is the ground for a failover: no pin, and a tunnel that still keeps reconnecting past its threshold.
// A tunnel that has recovered ends its reconnect, as any recovery does.
func (r *runner) failoverDue() bool {
	r.track(false)
	return (r.pin == "" || r.pin == r.node.ID && r.failoverExclude() == "") &&
		r.choice.Due(r.now(), r.options.FailoverAfter, r.options.FailoverOfflineAfter)
}

// moveDue is the ground for a planned move: canMove, and for a move away from a relay a tunnel that is not on one of
// here, the direct transports of the node in use; a tunnel back on one of them drops that move.
func (r *runner) moveDue(here nodechoice.Transports) bool {
	if r.move.relayed && here.Carry(r.active()) {
		r.move.cancel()
		return false
	}
	return r.canMove()
}

// renewDue is the ground for applying the catalog to target: it is still the pinned node or the node in use, and
// the tunnel is not awaiting a failover, since a refresh waits for the core's reconnect and a restart would delay
// the failover.
func (r *runner) renewDue(target string) bool {
	r.track(false)
	want := r.node.ID
	if r.pin != "" {
		want = r.pin
	}
	return target == want && !r.awaitingFailover()
}

// canFailover reports a reconnecting tunnel that another node could take over.
func (r *runner) canFailover() bool {
	if !r.choice.Reconnecting() || r.pin != "" && (r.pin != r.node.ID || r.failoverExclude() != "") {
		return false
	}
	plan, _ := r.plan(r.found, r.failoverExclude(), false)
	return len(plan) > 0
}

func (r *runner) failoverExclude() string {
	if r.direct && access.RankedEndpoints(r.node.Endpoints) {
		// A start narrowed to a tier can still recover on another tier of the same exit.
		return ""
	}
	return r.node.ID
}

// awaitingFailover reports a tunnel that may still move before the failover is tried in this reconnect.
func (r *runner) awaitingFailover() bool { return !r.choice.Tried() && r.canFailover() }

// pause pauses a node that failed, at most once in a reconnect, however often it is retried there.
func (r *runner) pause(id string) { r.choice.Pause(id, r.now()) }

// catalog keeps the result of a catalog request; see nodechoice.Failover.Catalog.
func (r *runner) catalog(found access.Candidates, err error) {
	r.choice.Catalog(r.now(), err != nil || found.Cached)
	if err == nil {
		r.found = found
	}
}

// nextCheck is the monitor's wait: see nodechoice.Failover.Wait for a reconnecting tunnel that another node
// could take over.
func (r *runner) nextCheck() time.Duration {
	if !r.canFailover() {
		return r.moveWait(30 * time.Second)
	}
	return r.choice.Wait(r.now(), r.options.FailoverAfter, r.options.FailoverOfflineAfter)
}

// failover moves a tunnel that has kept reconnecting past its threshold to another node and keeps the TUN, trying
// the candidates on their direct transports before their full sets (see nodechoice.Attempts). The node it leaves and
// every node that fails to come up are paused; when none comes up, the next cycle tries again.
// It reports whether it tried another node.
func (r *runner) failover() (bool, error) {
	found := r.found
	if !r.failoverDue() {
		return false, nil
	}
	plan, _ := r.plan(found, r.failoverExclude(), false)
	if len(plan) == 0 {
		r.pause(r.node.ID)
		return false, nil
	}
	attempts := r.attempts(plan, false, r.passes.Skipped(r.now()))
	for i, attempt := range attempts {
		next := plan[attempt.Index]
		// The preparation: the configuration, the status and, last, the pin.
		config, err := configuration(attempt.Node, r.policy)
		if err != nil {
			continue
		}
		if err = r.status.phase("reconnecting", nil); err != nil {
			return true, access.Failure{Code: "network_error"}
		}
		r.repin()
		if !r.failoverDue() || r.pin != "" && next.full.ID != r.pin {
			break
		}
		if next.full.ID != r.node.ID {
			r.pause(r.node.ID)
		}
		err = r.launch(attempt.Node, config, true)
		if r.lifetime.Err() != nil {
			return true, errStopped
		}
		if errors.Is(err, tunnel.ErrPacketWorkerStopped) {
			return true, access.Failure{Code: "tunnel_failed"}
		}
		if err != nil {
			if attempt.Last {
				r.pause(next.full.ID)
			}
			continue
		}
		from := r.node.ID
		r.node, r.direct = attempt.Node, attempt.Narrowed
		r.passes.Connected(attempts, i, r.now(), r.options.SkipDirect, r.onDirect)
		if from != r.node.ID {
			r.saveCurrent()
			if err = r.status.nodeTransition(from, r.node.ID, "unreachable"); err != nil {
				return true, access.Failure{Code: "network_error"}
			}
		}
		if err = describeNode(r.lifetime, r.status, next.full, r.options); err != nil {
			return true, access.Failure{Code: "network_error"}
		}
		r.policy.Remember(&r.node)
		break
	}
	if err := observe(r.status, r.options.Tunnel, &r.node, r.policy, "restart"); err != nil {
		return true, access.Failure{Code: "network_error"}
	}
	r.track(false)
	if err := r.status.phase(daemon.ConnectionPhase(r.options.Tunnel), nil); err != nil {
		return true, access.Failure{Code: "network_error"}
	}
	return true, nil
}

// hasDirect reports a node that may win by its latency: one with direct transports, see nodechoice.Direct.
func (r *runner) hasDirect(c candidate) bool {
	_, direct := nodechoice.Direct(r.lifetime, c.node, r.options.Resolve)
	return direct
}

// attempts lists the starts of the planned candidates, see nodechoice.Attempts.
func (r *runner) attempts(plan []candidate, won, skip bool) []nodechoice.Attempt {
	// Keep both paths in one core so a reconnect can try the other path
	// without replacing the TUN or the policy listener.
	if r.options.Fallback.ID != "" && len(plan) == 1 {
		return []nodechoice.Attempt{{Node: plan[0].node, Ranked: true, Last: true}}
	}
	nodes := make([]access.CatalogNode, 0, len(plan))
	for _, next := range plan {
		nodes = append(nodes, next.node)
	}
	return nodechoice.Attempts(r.lifetime, nodes, won, skip, r.options.Resolve)
}

// onDirect reports a tunnel on a direct transport of the node in use, see nodechoice.OnDirect.
func (r *runner) onDirect() bool {
	return nodechoice.OnDirect(r.lifetime, r.node, r.active, r.options.Resolve)
}

// active is the tunnel's active transport now.
func (r *runner) active() *string { return r.options.Tunnel.Stats().ActiveEndpoint }

// canMove reports a run that may plan a move: unpinned, with a working tunnel and a fresh catalog.
// A node that fails is left to the failover.
func (r *runner) canMove() bool {
	return r.options.Latency != nil && r.pin == "" && !r.choice.Offline() && daemon.ConnectionPhase(r.options.Tunnel) == "connected" &&
		!access.RankedEndpoints(r.node.Endpoints) &&
		!slices.ContainsFunc(r.found.Nodes, func(node access.CatalogNode) bool { return node.ID == r.node.ID && !nodechoice.Online(node) })
}

// moveWait shortens the monitor's wait to the next measurement or traffic check of a planned move.
func (r *runner) moveWait(wait time.Duration) time.Duration {
	m := r.move
	if !r.canMove() || m.due.IsZero() {
		return wait
	}
	due := m.due
	if m.target != "" && !m.sampled.IsZero() && m.sampled.Add(r.options.QuietWindow).Before(due) {
		due = m.sampled.Add(r.options.QuietWindow)
	}
	return min(wait, max(due.Sub(r.now()), time.Second))
}

// faster measures the node in use and the others without a pause every LatencyInterval. A node notably faster
// in LatencyWins measurements in a row is the target of a planned move, and so is, after LatencyWins measurements
// in a row in which the tunnel ran through a relay or a CDN endpoint, the first node with direct transports in
// the catalog's order, faster or not. The move waits until the tunnel has carried
// less than QuietTraffic bytes per second over the last QuietWindow, checked every QuietWindow, and until MoveHold
// has passed since the last planned move. Anything that keeps the run from moving starts the measurements anew.
func (r *runner) faster() error {
	m := &r.move
	if !r.canMove() || (m.node != "" && m.node != r.node.ID) {
		m.reset()
		return nil
	}
	// Fresh liveness invalidates a candidate's wins and any pending move before the next measurement is due.
	for _, node := range r.found.Nodes {
		if !nodechoice.Online(node) {
			delete(m.wins, node.ID)
			if m.target == node.ID {
				m.cancel()
			}
		}
	}
	now := r.now()
	if m.due.IsZero() {
		m.node, m.due = r.node.ID, now.Add(r.options.LatencyInterval)
	}
	if !now.Before(m.due) {
		m.due = now.Add(r.options.LatencyInterval)
		r.compare()
	}
	// The measurement takes up to two seconds, in which the tunnel may have started reconnecting.
	if m.target == "" || !r.canMove() {
		return nil
	}
	// The traffic is timed when it is read, after the measurement.
	stats := r.options.Tunnel.Stats()
	traffic, read := stats.TX+stats.RX, r.now()
	elapsed := read.Sub(m.sampled)
	if !m.sampled.IsZero() && elapsed < r.options.QuietWindow && traffic >= m.traffic {
		return nil
	}
	// Two readings at least a window and less than two windows apart give the tunnel's rate; any other pair,
	// or a count that went down, only starts a new window.
	if !m.sampled.IsZero() && elapsed < 2*r.options.QuietWindow && traffic >= m.traffic && !read.Before(m.hold) &&
		float64(traffic-m.traffic) < float64(r.options.QuietTraffic)*elapsed.Seconds() {
		return r.moveTo(m.target)
	}
	m.sampled, m.traffic = read, traffic
	return nil
}

// compare takes one measurement and counts, for every other node with direct transports, the measurements in a row
// in which it was notably faster than the node in use or the tunnel ran through a relay or a CDN endpoint. Of the
// nodes that reached LatencyWins the fastest becomes the target, or the first in the catalog's order while the
// tunnel runs through a relay: a direct transport of any node is better than a relay.
func (r *runner) compare() {
	m := &r.move
	now := r.now()
	others, _ := r.plan(r.found, r.node.ID, false)
	others = slices.DeleteFunc(others, func(c candidate) bool { return !candidateOnline(c) || r.choice.Penalties.Paused(c.full.ID, now) })
	if len(others) == 0 {
		m.cancel()
		return
	}
	nodes := []access.CatalogNode{r.node}
	for _, next := range others {
		nodes = append(nodes, next.full)
	}
	latencies := nodechoice.Measure(r.lifetime, nodes, r.options.Latency, r.options.Resolve)
	current, known := latencies[r.node.ID]
	relayed := r.active() != nil && !r.onDirect()
	// The measurements in a row count for one reason: a tunnel that leaves or reaches a relay starts them anew.
	previous := m.wins
	if relayed != m.relayed {
		previous = nil
	}
	wins := map[string]int{}
	target := ""
	for _, next := range others {
		id := next.full.ID
		latency, ok := latencies[id]
		if !relayed && (!known || !ok || !nodechoice.NotablyFaster(latency, current)) || !r.hasDirect(next) {
			continue
		}
		wins[id] = previous[id] + 1
		if wins[id] >= r.options.LatencyWins && (target == "" || !relayed && latency < latencies[target]) {
			target = id
		}
	}
	if target != "" && target != m.target {
		if relayed {
			fmt.Fprintf(os.Stderr, "faster_node_planned: The tunnel on node %q runs through a relay or a CDN endpoint; the gateway moves to node %q, which has direct transports, once the tunnel is quiet.\n", r.node.ID, target)
		} else {
			fmt.Fprintf(os.Stderr, "faster_node_planned: Node %q is notably faster than %q; the gateway moves to it once the tunnel is quiet.\n", target, r.node.ID)
		}
	}
	if target == "" {
		m.sampled, m.traffic = time.Time{}, 0
	}
	m.wins, m.target, m.relayed = wins, target, relayed
}

// moveTo moves the tunnel to the target of a planned move, on the target's direct transports alone, and keeps the TUN.
// When the target does not come up, the tunnel stays on its node, the target is paused and the move is dropped.
func (r *runner) moveTo(target string) error {
	m := &r.move
	plan, _ := r.plan(r.found, r.node.ID, false)
	index := slices.IndexFunc(plan, func(c candidate) bool { return c.full.ID == target })
	if index < 0 || !candidateOnline(plan[index]) || r.choice.Penalties.Paused(target, r.now()) {
		m.cancel()
		return nil
	}
	next := plan[index]
	// The preparation: the target's direct transports, which it runs on alone since it won by its latency or by
	// them; for a move away from a relay the direct transports of the node in use; the configuration; the status;
	// and, last, the pin. A store that cannot be read keeps the tunnel on its node.
	node, direct := nodechoice.Direct(r.lifetime, next.node, r.options.Resolve)
	if !direct {
		m.cancel()
		return nil
	}
	var here nodechoice.Transports
	if m.relayed {
		here = nodechoice.DirectTransports(r.lifetime, r.node, r.options.Resolve)
	}
	config, err := configuration(node, r.policy)
	if err != nil {
		m.cancel()
		return nil
	}
	if err = r.status.phase("reconnecting", nil); err != nil {
		return access.Failure{Code: "network_error"}
	}
	if r.repin() && r.moveDue(here) {
		err = r.launch(node, config, true)
		if r.lifetime.Err() != nil {
			return errStopped
		}
		if errors.Is(err, tunnel.ErrPacketWorkerStopped) {
			return access.Failure{Code: "tunnel_failed"}
		}
		relayed := m.relayed
		m.cancel()
		if err != nil {
			r.choice.Penalties.Fail(target, r.now())
		} else {
			from := r.node.ID
			r.node, r.direct = node, len(node.Endpoints) < len(next.node.Endpoints)
			r.saveCurrent()
			if err = r.status.nodeTransition(from, r.node.ID, "faster"); err != nil {
				return access.Failure{Code: "network_error"}
			}
			if err = describeNode(r.lifetime, r.status, next.full, r.options); err != nil {
				return access.Failure{Code: "network_error"}
			}
			r.policy.Remember(&r.node)
			now := r.now()
			m.node, m.due, m.hold = r.node.ID, now.Add(r.options.LatencyInterval), now.Add(r.options.MoveHold)
			if relayed {
				fmt.Fprintf(os.Stderr, "faster_node: The gateway moved from node %q, reached through a relay or a CDN endpoint, to node %q on its direct transports.\n", from, r.node.ID)
			} else {
				fmt.Fprintf(os.Stderr, "faster_node: The gateway moved from node %q to the notably faster node %q.\n", from, r.node.ID)
			}
		}
	}
	// The phase follows the tunnel also when the check kept the tunnel as it is.
	if err = observe(r.status, r.options.Tunnel, &r.node, r.policy, "restart"); err != nil {
		return access.Failure{Code: "network_error"}
	}
	r.track(false)
	if err = r.status.phase(daemon.ConnectionPhase(r.options.Tunnel), nil); err != nil {
		return access.Failure{Code: "network_error"}
	}
	return nil
}

func monitorWait(ctx context.Context, waiter func(context.Context, time.Duration) error, d time.Duration, changes <-chan struct{}, failures <-chan error, changed func() error) error {
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- waiter(child, d) }()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-done:
			return err
		case _, ok := <-failures:
			if !ok {
				failures = nil
				continue
			}
			return errors.New("Packet adapter stopped")
		case _, ok := <-changes:
			if !ok {
				changes = nil
				continue
			}
			if err := changed(); err != nil {
				return err
			}
		}
	}
}

func configuration(node access.CatalogNode, policy daemon.ManagedConnection) ([]byte, error) {
	if node.Profile == nil {
		return nil, access.Failure{Code: "start_failed"}
	}
	preferred, err := policy.Preferred(node.ID)
	if err != nil {
		return nil, err
	}
	return tunnel.CreateGateway(*node.Profile, node.Endpoints, preferred, policy.FallbackRelay)
}

func endpointID(raw json.RawMessage) string {
	var endpoint struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(raw, &endpoint)
	return endpoint.ID
}

func filterEndpoints(node access.CatalogNode, ids []string) (access.CatalogNode, error) {
	if len(ids) == 0 {
		return node, nil
	}
	wanted := map[string]bool{}
	for _, id := range ids {
		wanted[id] = true
	}
	endpoints := node.Endpoints
	node.Endpoints = []json.RawMessage{}
	for _, raw := range endpoints {
		var endpoint struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &endpoint) != nil {
			return node, access.Failure{Code: "network_error"}
		}
		if _, ok := wanted[endpoint.ID]; ok {
			node.Endpoints = append(node.Endpoints, raw)
			wanted[endpoint.ID] = false
		} else if _, ok := wanted["hysteria2"]; ok && (endpoint.ID == "hysteria2.v6" || endpoint.ID == "hysteria2.v4") {
			node.Endpoints = append(node.Endpoints, raw)
			wanted["hysteria2"] = false
		}
	}
	for _, missing := range wanted {
		if missing {
			return node, ErrInvalidEndpoints
		}
	}
	return node, nil
}

func observe(status *statusFile, t tunnel.Tunnel, node *access.CatalogNode, policy daemon.ManagedConnection, reason string) error {
	var endpoint *Endpoint
	if id := t.Stats().ActiveEndpoint; id != nil {
		endpoint = &Endpoint{ID: *id, Kind: daemon.EndpointKind(node, *id)}
	}
	var report json.RawMessage
	if reporter, ok := t.(interface{ LastStartReport() json.RawMessage }); ok {
		report = reporter.LastStartReport()
	}
	var history json.RawMessage
	if reporter, ok := t.(interface{ EndpointHistory() json.RawMessage }); ok {
		history = reporter.EndpointHistory()
	}
	// A planned move to an endpoint ahead of the active one is not a reconnect.
	if planned, ok := t.(interface{ TakeSwitchReason() string }); ok {
		if taken := planned.TakeSwitchReason(); taken != "" && reason == "reconnect" {
			reason = taken
		}
	}
	var last *int64
	if node != nil {
		last = policy.LastUDPAttempt(node.ID)
	}
	return status.active(endpoint, reason, report, history, last)
}

func describeNode(ctx context.Context, status *statusFile, node access.CatalogNode, options Options) error {
	source := "controller"
	if options.Access.Snapshot().Error != "" {
		source = "cached"
	}
	servers := []netip.Addr{}
	for _, raw := range node.Endpoints {
		var endpoint struct {
			Server string `json:"server"`
		}
		if json.Unmarshal(raw, &endpoint) != nil || endpoint.Server == "" {
			continue
		}
		host := endpoint.Server
		if parsed, _, err := net.SplitHostPort(host); err == nil {
			host = parsed
		}
		if address, err := netip.ParseAddr(host); err == nil {
			if address.Is4() {
				servers = append(servers, address)
			}
			continue
		}
		if options.Resolve == nil {
			continue
		}
		addresses, err := options.Resolve(ctx, host)
		if err != nil {
			continue
		}
		for _, ip := range addresses {
			if address, ok := netip.AddrFromSlice(ip.To4()); ok {
				servers = append(servers, address)
			}
		}
	}
	slices.SortFunc(servers, func(a, b netip.Addr) int { return a.Compare(b) })
	servers = slices.Compact(servers)
	values := make([]string, 0, len(servers))
	for _, server := range servers {
		values = append(values, server.String())
	}
	return status.update(func(state *State) {
		state.Node = node.ID
		state.Catalog = &source
		expires := node.ExpiresAt
		state.TicketExpiresAt = &expires
		state.Servers = values
	})
}
