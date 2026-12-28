// Package nodechoice holds the rules by which a managed client without a pinned node chooses its node and leaves
// one that fails: the order of the candidates, the direct pass before the full one, the pauses of failed nodes,
// the failover thresholds and the comparison of latencies. The Linux gateway and the desktop service share them.
package nodechoice

import (
	"context"
	"encoding/json"
	"net"
	"net/netip"
	"slices"
	"syscall"
	"time"

	"wayveil/linux/internal/access"
)

const (
	// FailoverAfter is how long a tunnel may keep reconnecting before the client moves to another node.
	// FailoverOfflineAfter applies instead while the controller is unreachable too, which points at the uplink.
	FailoverAfter        = 45 * time.Second
	FailoverOfflineAfter = 3 * time.Minute
	// CheckInterval is how often a monitor checks a reconnecting tunnel that another node could take over.
	CheckInterval = 15 * time.Second
	// A measurement takes at most LatencyTimeout and times a TCP connection to LatencyPort of the node's server.
	LatencyTimeout = 2 * time.Second
	LatencyPort    = 443

	// SkipDirect is how long a client skips the direct pass after a connection that found the direct transports
	// of every node closed; see DirectPass.
	SkipDirect = 30 * time.Minute

	pause        = 10 * time.Minute
	pauseMax     = 6 * time.Hour
	healthyReset = 10 * time.Minute
	// A node is notably faster than another when its latency is lower by at least fasterShare percent
	// and by at least fasterBy.
	fasterShare = 40
	fasterBy    = 50 * time.Millisecond
)

// Penalties order nodes after their failures; they never keep a client from connecting.
type Penalties map[string]Penalty

type Penalty struct {
	Until  time.Time
	Length time.Duration
}

// Fail pauses a node for ten minutes, doubling up to six hours while it keeps failing.
func (p Penalties) Fail(id string, now time.Time) {
	length := pause
	if previous, ok := p[id]; ok {
		length = min(previous.Length*2, pauseMax)
	}
	p[id] = Penalty{Until: now.Add(length), Length: length}
}

func (p Penalties) Paused(id string, now time.Time) bool { return p[id].Until.After(now) }

// Order keeps live nodes without a pause first, then offline nodes in their order, then paused nodes by the end
// of their pause.
func Order[T any](p Penalties, nodes []T, id func(T) string, online func(T) bool, now time.Time) {
	slices.SortStableFunc(nodes, func(a, b T) int {
		x, y := p[id(a)].Until, p[id(b)].Until
		switch xPaused, yPaused := x.After(now), y.After(now); {
		case !xPaused && !yPaused:
			switch {
			case online(a) == online(b):
				return 0
			case online(a):
				return -1
			default:
				return 1
			}
		case !xPaused:
			return -1
		case !yPaused:
			return 1
		}
		return x.Compare(y)
	})
}

// Plan lists the nodes to try in order, without the excluded one: only the pinned node when there is a pin,
// otherwise live candidates first, offline ones next and paused ones last. Cached liveness is too old to use.
func Plan(found access.Candidates, pin, exclude string, p Penalties, now time.Time) []access.CatalogNode {
	nodes := []access.CatalogNode{}
	for _, node := range found.Nodes {
		if node.ID != exclude && (pin == "" || node.ID == pin) {
			if found.Cached {
				node.Online = nil
			}
			nodes = append(nodes, node)
		}
	}
	if pin == "" {
		Order(p, nodes, NodeID, Online, now)
	}
	return nodes
}

func NodeID(node access.CatalogNode) string { return node.ID }

// Online treats missing liveness from an older controller or cache as live.
func Online(node access.CatalogNode) bool { return node.Online == nil || *node.Online }

// NotablyFaster reports a latency lower than the current one by at least 40% and at least 50ms.
func NotablyFaster(latency, current time.Duration) bool {
	gain := current - latency
	return gain >= fasterBy && gain*100 >= current*fasterShare
}

// Prefer puts first, among the live nodes without a pause, the fastest one if it is notably faster than the saved node,
// and the saved node otherwise; without the saved node the first one stands for it. A node of unknown latency,
// or one that eligible rejects, neither wins nor loses. The nodes come ordered by Order: paused nodes stay after
// the others and the rest keep their order. With an offline saved node the order stays as planned, without a
// latency winner. It reports whether a node won by its latency; the win only puts the node first, see Attempts.
func Prefer[T any](nodes []T, id func(T) string, online func(T) bool, saved string, latencies map[string]time.Duration, p Penalties, now time.Time, eligible func(T) bool) bool {
	if slices.ContainsFunc(nodes, func(node T) bool { return id(node) == saved && !online(node) }) {
		return false
	}
	open := nodes
	if unavailable := slices.IndexFunc(nodes, func(node T) bool { return !online(node) || p.Paused(id(node), now) }); unavailable >= 0 {
		open = nodes[:unavailable]
	}
	if len(open) == 0 {
		return false
	}
	first := max(0, slices.IndexFunc(open, func(node T) bool { return id(node) == saved }))
	standIn := first
	if current, ok := latencies[id(open[first])]; ok {
		best := current
		for i, next := range open {
			if latency, ok := latencies[id(next)]; ok && latency < best && NotablyFaster(latency, current) && eligible(next) {
				first, best = i, latency
			}
		}
	}
	chosen := open[first]
	copy(open[1:first+1], open[:first])
	open[0] = chosen
	return first != standIn
}

// Direct narrows a node to its direct transports: the endpoints whose server is the node's measured server, by name
// or by address, apart from CDN endpoints, so not through a relay or a CDN. A node without endpoints runs on its
// profile, which is direct. It reports false for a node without direct transports.
func Direct(ctx context.Context, node access.CatalogNode, resolve func(context.Context, string) ([]net.IP, error)) (access.CatalogNode, bool) {
	if node.Profile == nil {
		return node, false
	}
	if len(node.Endpoints) == 0 {
		return node, true
	}
	ctx, cancel := context.WithTimeout(ctx, LatencyTimeout)
	defer cancel()
	own := addresses(ctx, node.Profile.Server, resolve)
	direct := []json.RawMessage{}
	for _, raw := range node.Endpoints {
		if tier := access.RouteTier(raw); tier != 0 {
			if tier == 1 || tier == 3 {
				direct = append(direct, raw)
			}
			continue
		}
		var endpoint struct {
			Kind   string `json:"kind"`
			Server string `json:"server"`
		}
		if json.Unmarshal(raw, &endpoint) != nil || endpoint.Kind == "vless_xhttp_cdn" || endpoint.Server == "" {
			continue
		}
		if endpoint.Server == node.Profile.Server || slices.ContainsFunc(addresses(ctx, endpoint.Server, resolve), func(a netip.Addr) bool { return slices.Contains(own, a) }) {
			direct = append(direct, raw)
		}
	}
	node.Endpoints = direct
	return node, len(direct) > 0
}

// Transports are a node's direct transports, see Direct, looked up once, so that checking an active transport
// against them takes no lookups.
type Transports struct {
	// profile marks a node without endpoints, which runs on its profile, which is direct.
	profile bool
	ids     map[string]bool
}

// DirectTransports looks up the direct transports of node.
func DirectTransports(ctx context.Context, node access.CatalogNode, resolve func(context.Context, string) ([]net.IP, error)) Transports {
	if node.Profile != nil && len(node.Endpoints) == 0 {
		return Transports{profile: true}
	}
	direct, _ := Direct(ctx, node, resolve)
	ids := map[string]bool{}
	for _, raw := range direct.Endpoints {
		ids[endpointID(raw)] = true
	}
	return Transports{ids: ids}
}

// Carry reports an active transport among them; without an active transport only a profile counts.
func (t Transports) Carry(active *string) bool { return t.profile || active != nil && t.ids[*active] }

// OnDirect reports a tunnel on node whose active transport is one of the node's direct transports. active reads
// the active transport after the name lookups, so that a transport the tunnel took meanwhile counts.
func OnDirect(ctx context.Context, node access.CatalogNode, active func() *string, resolve func(context.Context, string) ([]net.IP, error)) bool {
	return DirectTransports(ctx, node, resolve).Carry(active())
}

// Attempt is one start of a candidate in a connection or a failover.
type Attempt struct {
	// Index is the candidate's place in the order and Node the candidate with the transports this attempt starts.
	Index int
	Node  access.CatalogNode
	// Direct marks an attempt of the direct pass, and Narrowed one on fewer transports than the candidate offers.
	Direct, Narrowed bool
	// Last marks the candidate's last attempt, whose failure pauses the node.
	Last bool
	// Ranked permits an explicitly selected node to start on just the current route tier.
	Ranked bool
}

// Attempts lists ranked routes tier by tier across the candidates. Catalogs without ranks use the legacy
// direct and full passes. In the direct pass every candidate with direct
// transports starts on them alone, and one without them is passed over; when none comes up, the full pass starts
// every candidate on its full set. A failure in the direct pass does not pause the node, which may still come up
// through a relay, except for the node that went first by its latency (won), which counts as failed at once, as it
// always did, and is not tried again. With skip, set for a network that has shown its direct transports closed (see
// DirectPass) and for a connection to the catalog's single node, every candidate starts once, on its full set.
func Attempts(ctx context.Context, nodes []access.CatalogNode, won, skip bool, resolve func(context.Context, string) ([]net.IP, error)) []Attempt {
	if slices.ContainsFunc(nodes, func(node access.CatalogNode) bool { return access.RankedEndpoints(node.Endpoints) }) {
		return rankedAttempts(nodes)
	}
	attempts := []Attempt{}
	settled := map[int]bool{}
	if !skip {
		for i, node := range nodes {
			direct, ok := Direct(ctx, node, resolve)
			if !ok {
				continue
			}
			narrowed := len(direct.Endpoints) < len(node.Endpoints)
			settled[i] = won && i == 0
			attempts = append(attempts, Attempt{Index: i, Node: direct, Direct: true, Narrowed: narrowed, Last: settled[i]})
		}
	}
	for i, node := range nodes {
		if !settled[i] {
			attempts = append(attempts, Attempt{Index: i, Node: node, Last: true})
		}
	}
	return attempts
}

func rankedAttempts(nodes []access.CatalogNode) []Attempt {
	var groups [5][]Attempt
	for index, node := range nodes {
		if !access.RankedEndpoints(node.Endpoints) {
			groups[0] = append(groups[0], Attempt{Index: index, Node: node, Ranked: true})
			continue
		}
		var points [5][]json.RawMessage
		for _, raw := range node.Endpoints {
			tier := access.RouteTier(raw)
			points[tier] = append(points[tier], raw)
		}
		for tier, endpoints := range points {
			if len(endpoints) == 0 {
				continue
			}
			filtered := node
			filtered.Endpoints = endpoints
			groups[tier] = append(groups[tier], Attempt{Index: index, Node: filtered,
				Direct: tier == 1 || tier == 3, Narrowed: len(endpoints) < len(node.Endpoints), Ranked: true})
		}
	}
	attempts := slices.Concat(groups[1], groups[2], groups[3], groups[4], groups[0])
	seen := make([]bool, len(nodes))
	for i := len(attempts) - 1; i >= 0; i-- {
		index := attempts[i].Index
		attempts[i].Last = !seen[index]
		seen[index] = true
	}
	return attempts
}

// DirectPass remembers, for as long as the client's process runs, a network in which no node came up on its direct
// transports: the connections and failovers that follow skip the direct pass for a while, so that they do not wait
// for the direct transports to time out every time. Only the client's connection goroutine uses it.
type DirectPass struct{ skipUntil time.Time }

// Skipped reports whether the direct pass is skipped at now.
func (d *DirectPass) Skipped(now time.Time) bool { return now.Before(d.skipUntil) }

// Connected follows the attempt i of attempts, which came up. A tunnel on a direct transport, which onDirect reports
// for an attempt of the full pass, ends the skip; a node that came up only in the full pass, after a direct pass
// in which no node did, starts it for skip.
func (d *DirectPass) Connected(attempts []Attempt, i int, now time.Time, skip time.Duration, onDirect func() bool) {
	passed := attempts[0].Direct
	direct := attempts[i].Direct
	if !direct && (passed || d.Skipped(now)) {
		direct = onDirect()
	}
	switch {
	case direct:
		d.skipUntil = time.Time{}
	case passed:
		d.skipUntil = now.Add(skip)
	}
}

// Track ends the skip once the tunnel runs on a direct transport, see OnDirect; it looks only while the skip lasts.
func (d *DirectPass) Track(ctx context.Context, now time.Time, node access.CatalogNode, active func() *string, resolve func(context.Context, string) ([]net.IP, error)) {
	if d.Skipped(now) && OnDirect(ctx, node, active, resolve) {
		d.skipUntil = time.Time{}
	}
}

// addresses are the addresses of a server given as an address or a name.
func addresses(ctx context.Context, server string, resolve func(context.Context, string) ([]net.IP, error)) []netip.Addr {
	if address, err := netip.ParseAddr(server); err == nil {
		return []netip.Addr{address.Unmap()}
	}
	if resolve == nil {
		return nil
	}
	ips, _ := resolve(ctx, server)
	result := []netip.Addr{}
	for _, ip := range ips {
		if address, ok := netip.AddrFromSlice(ip); ok {
			result = append(result, address.Unmap())
		}
	}
	return result
}

// Within narrows node to the endpoints that model runs on, by their ID: a node started on its direct transports
// compares the catalog's version of itself with the same transports.
func Within(node, model access.CatalogNode) access.CatalogNode {
	ids := map[string]bool{}
	for _, raw := range model.Endpoints {
		ids[endpointID(raw)] = true
	}
	endpoints := []json.RawMessage{}
	for _, raw := range node.Endpoints {
		if ids[endpointID(raw)] {
			endpoints = append(endpoints, raw)
		}
	}
	node.Endpoints = endpoints
	return node
}

func endpointID(raw json.RawMessage) string {
	var endpoint struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(raw, &endpoint)
	return endpoint.ID
}

// Measure times live nodes in parallel for at most two seconds; a node missing from the result is unknown.
// dial times a TCP connection to the node's server at port 443, whose name resolve resolves; without resolve
// only a server given as an address is measured.
func Measure(ctx context.Context, nodes []access.CatalogNode, dial func(context.Context, string) (time.Duration, error),
	resolve func(context.Context, string) ([]net.IP, error)) map[string]time.Duration {
	ctx, cancel := context.WithTimeout(ctx, LatencyTimeout)
	defer cancel()
	type result struct {
		id      string
		latency time.Duration
		ok      bool
	}
	// The buffer lets a measurement that ignores its context finish after the client stopped waiting for it.
	results := make(chan result, len(nodes))
	for _, node := range nodes {
		go func() {
			latency, ok := measure(ctx, node, dial, resolve)
			results <- result{id: node.ID, latency: latency, ok: ok}
		}()
	}
	measured := map[string]time.Duration{}
	for range nodes {
		select {
		case <-ctx.Done():
			return measured
		case next := <-results:
			if next.ok {
				measured[next.id] = next.latency
			}
		}
	}
	return measured
}

func measure(ctx context.Context, node access.CatalogNode, dial func(context.Context, string) (time.Duration, error),
	resolve func(context.Context, string) ([]net.IP, error)) (time.Duration, bool) {
	if !Online(node) || node.Profile == nil || node.Profile.Server == "" {
		return 0, false
	}
	address, err := netip.ParseAddr(node.Profile.Server)
	if err != nil {
		if resolve == nil {
			return 0, false
		}
		ips, err := resolve(ctx, node.Profile.Server)
		if err != nil || len(ips) == 0 {
			return 0, false
		}
		// Timing is advisory. Race both families so a broken route cannot hide a working one.
		return measureAddresses(ctx, ips, dial)
	}
	latency, err := dial(ctx, netip.AddrPortFrom(address, LatencyPort).String())
	return latency, err == nil && latency > 0
}

func measureAddresses(ctx context.Context, ips []net.IP, dial func(context.Context, string) (time.Duration, error)) (time.Duration, bool) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan time.Duration, 2)
	var seen [2]bool
	count := 0
	for _, ip := range ips {
		address, ok := netip.AddrFromSlice(ip)
		if !ok {
			continue
		}
		address = address.Unmap()
		family := 0
		if address.Is6() {
			family = 1
		}
		if seen[family] {
			continue
		}
		seen[family] = true
		count++
		go func() {
			latency, err := dial(ctx, netip.AddrPortFrom(address, LatencyPort).String())
			if err != nil {
				latency = 0
			}
			results <- latency
		}()
	}
	for range count {
		select {
		case <-ctx.Done():
			return 0, false
		case latency := <-results:
			if latency > 0 {
				return latency, true
			}
		}
	}
	return 0, false
}

// DialLatency times TCP connections; control prepares each socket before it connects, as for the controller client.
func DialLatency(control func(network, address string, connection syscall.RawConn) error) func(context.Context, string) (time.Duration, error) {
	dialer := &net.Dialer{Timeout: LatencyTimeout, Control: control}
	return func(ctx context.Context, address string) (time.Duration, error) {
		began := time.Now()
		connection, err := dialer.DialContext(ctx, "tcp", address)
		if err != nil {
			return 0, err
		}
		elapsed := time.Since(began)
		_ = connection.Close()
		return elapsed, nil
	}
}

// Failover follows the node in use of a run that may leave it: how long its tunnel has kept reconnecting, whether
// the controller answered the last catalog request and how long the node has stayed healthy. Penalties holds the
// pauses of failed nodes and must not be nil.
type Failover struct {
	Penalties Penalties
	// reconnectingSince starts the failover threshold; healthySince clears the node's pause after ten minutes.
	reconnectingSince time.Time
	healthySince      time.Time
	healthyID         string
	// episode is when the current reconnect began, and paused lists the nodes paused during it, each once.
	// tried is set once a failover has been tried since reconnectingSince; offline marks an unanswered last request.
	episode time.Time
	paused  map[string]bool
	tried   bool
	offline bool
}

// LastReconnect is when a tunnel that times its reconnects last started reconnecting, and zero for other tunnels.
func LastReconnect(t any) time.Time {
	if timed, ok := t.(interface{ LastReconnect() time.Time }); ok {
		return timed.LastReconnect()
	}
	return time.Time{}
}

// Track times the tunnel on node: how long it has kept reconnecting, and how long the node has stayed healthy.
// A tunnel that times its reconnects tells when the last one began (last), even if the client was busy then:
// a reconnect the client did not see still restarts the healthy period. Otherwise the reconnect is timed from when
// the client sees it; a tunnel reports a change only when it enters or leaves reconnecting or its transport changes,
// so a change seen while it reconnects starts a new one.
func (f *Failover) Track(now time.Time, node string, reconnecting bool, last time.Time, changed bool) {
	if reconnecting {
		began := last
		if began.IsZero() {
			began = f.episode
			if began.IsZero() || changed {
				began = now
			}
		}
		if !began.Equal(f.episode) {
			f.episode, f.reconnectingSince, f.tried = began, began, false
			clear(f.paused)
		}
		f.healthySince = time.Time{}
		return
	}
	f.episode, f.reconnectingSince, f.tried = time.Time{}, time.Time{}, false
	clear(f.paused)
	if f.healthySince.IsZero() || f.healthyID != node || last.After(f.healthySince) {
		f.healthySince, f.healthyID = now, node
	}
	if now.Sub(f.healthySince) >= healthyReset {
		delete(f.Penalties, node)
	}
}

// Catalog keeps whether the controller answered a catalog request with a fresh catalog. When it answers again
// while the tunnel reconnects, the uplink was probably down, so the node in use gets the full threshold from then on.
func (f *Failover) Catalog(now time.Time, offline bool) {
	if f.offline && !offline && !f.reconnectingSince.IsZero() {
		f.reconnectingSince, f.tried = now, false
	}
	f.offline = offline
}

// Offline reports that the last catalog request went unanswered or gave the saved catalog.
func (f *Failover) Offline() bool { return f.offline }

// Reconnecting reports a tunnel that kept reconnecting when last tracked.
func (f *Failover) Reconnecting() bool { return !f.reconnectingSince.IsZero() }

// Tried reports a failover tried since the tunnel started reconnecting.
func (f *Failover) Tried() bool { return f.tried }

// Due reports a tunnel that has kept reconnecting for after, or for offlineAfter while the controller is
// unreachable, and records the failover as tried.
func (f *Failover) Due(now time.Time, after, offlineAfter time.Duration) bool {
	if f.reconnectingSince.IsZero() {
		return false
	}
	if f.offline {
		after = offlineAfter
	}
	if now.Sub(f.reconnectingSince) < after {
		return false
	}
	f.tried = true
	return true
}

// Pause pauses a node that failed, at most once in a reconnect, however often it is retried there.
func (f *Failover) Pause(id string, now time.Time) {
	if f.paused == nil {
		f.paused = map[string]bool{}
	}
	if !f.paused[id] {
		f.Penalties.Fail(id, now)
		f.paused[id] = true
	}
}

// Wait is the monitor's wait while another node could take over the reconnecting tunnel: CheckInterval, or until
// a threshold due within two intervals. A check then never starts in the CheckInterval before a threshold, so its
// catalog requests, of up to 10s each, end at most 5s after the threshold and the failover follows them.
func (f *Failover) Wait(now time.Time, after, offlineAfter time.Duration) time.Duration {
	elapsed := now.Sub(f.reconnectingSince)
	due := time.Duration(0)
	for _, threshold := range []time.Duration{after, offlineAfter} {
		if remaining := threshold - elapsed; remaining > 0 && remaining <= 2*CheckInterval && (due == 0 || remaining < due) {
			due = remaining
		}
	}
	if due > 0 {
		return due
	}
	return CheckInterval
}
