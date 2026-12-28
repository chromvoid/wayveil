package daemon

import (
	"bytes"
	"context"
	"errors"
	"time"

	"wayveil/linux/internal/access"
	"wayveil/linux/internal/nodechoice"
	"wayveil/linux/internal/tunnel"
)

// managedRun is one managed connection. A node the user pinned is the only one it uses, on its full set of transports.
// Otherwise it follows the rules of nodechoice: it connects to the first candidate that comes up, on its direct
// transports before any candidate's full set, the saved node first unless another one is notably faster, and moves
// a tunnel that keeps reconnecting to the next candidate in the same way. It never leaves a working node for a faster
// one or for a direct transport: these are taken at the next connection.
type managedRun struct {
	s   *Service
	ctx context.Context
	// node is the node in use and rules the routing rules of its tunnel; found is the last catalog result.
	node  access.CatalogNode
	rules []byte
	found access.Candidates
	// pin is the node the user chose; choice times the node's failures and holds the pauses of failed nodes.
	pin    string
	choice nodechoice.Failover
	// unsaved is set while the node in use could not be saved as the current one.
	unsaved bool
	// direct is set while the node in use runs on its direct transports alone, fewer than it offers.
	direct bool
}

func (s *Service) managed(ctx context.Context) {
	r := &managedRun{s: s, ctx: ctx, choice: nodechoice.Failover{Penalties: s.penalties}}
	found, err := access.AwaitManagedConnection(ctx, r.candidates, s.now, s.wait)
	if err != nil {
		if ctx.Err() == nil {
			s.phase(ctx, "error", err)
		}
		return
	}
	if ctx.Err() != nil || !r.start(found) {
		return
	}
	r.monitor()
}

// candidates requests the catalog for a connection. A pinned node that is not offered is awaited like a node that
// is still activating.
func (r *managedRun) candidates(ctx context.Context) (access.Candidates, error) {
	s := r.s
	s.loading(true)
	found, err := s.access.Candidates(ctx)
	s.loading(false)
	_ = s.syncState()
	if err == nil {
		r.selection(found)
		if len(r.plan(found, "")) == 0 {
			err = access.Failure{Code: "activating"}
			if found.Cached {
				err = access.Failure{Code: "network_error"}
			}
		}
	}
	return found, err
}

// selection follows the user's choice: the pinned node, or the automatic choice.
func (r *managedRun) selection(found access.Candidates) {
	r.pin = ""
	if found.Pinned {
		r.pin = found.Node
	}
}

// repin reads the user's choice again: a select may have changed it since the last catalog request.
func (r *managedRun) repin() {
	if saved, err := r.s.store.ReadAccess(); err == nil && saved != nil {
		r.selection(access.Candidates{Node: saved.Node, Pinned: saved.Pinned})
	}
}

func (r *managedRun) plan(found access.Candidates, exclude string) []access.CatalogNode {
	return nodechoice.Plan(found, r.pin, exclude, r.choice.Penalties, r.s.now())
}

// start connects to the first node of the plan that comes up. Without a pin the nodes are measured when there is
// a choice and tried on their direct transports before their full sets (see nodechoice.Attempts), and a node that
// fails is paused and the next attempt follows at once; only when none comes up is the error shown.
func (r *managedRun) start(found access.Candidates) bool {
	s := r.s
	r.selection(found)
	var err error
	// failed is set while a failed attempt has not been stopped yet.
	failed := false
	// Rebuild once per observed pin change, bounded by the catalog's choices so repeated selects cannot
	// keep startup in preparation forever.
rebuild:
	for changes := 0; changes <= len(found.Nodes)+1; changes++ {
		pin := r.pin
		plan := r.plan(found, "")
		// A latency win only puts the node first, and counts only on direct transports.
		skip, won := s.passes.Skipped(s.now()), false
		if pin == "" && len(plan) > 1 && !skip {
			latencies := nodechoice.Measure(r.ctx, plan, s.latency, s.resolve)
			won = nodechoice.Prefer(plan, nodechoice.NodeID, nodechoice.Online, found.Node, latencies, r.choice.Penalties, s.now(), r.hasDirect)
		}
		// A pinned node and the catalog's single node start on their full sets.
		attempts := nodechoice.Attempts(r.ctx, plan, won, skip || pin != "" || len(found.Nodes) < 2, s.resolve)
		for i, attempt := range attempts {
			next := attempt.Node
			if failed {
				stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_ = s.tunnel.Stop(stopCtx)
				cancel()
				failed = false
			}
			// The preparation: the stop of a failed attempt, the configuration and, last, the pin.
			config, rules, configured := s.configuration(&next)
			r.repin()
			if r.pin != pin {
				continue rebuild
			}
			if !r.startDue(next.ID, attempt.Narrowed && !attempt.Ranked) {
				continue
			}
			err, failed = configured, true
			if err == nil {
				err = s.launch(r.ctx, &next, config, false)
			}
			if r.ctx.Err() != nil {
				return false
			}
			if err == nil {
				r.node, r.rules, r.found, r.direct = next, rules, found, attempt.Narrowed
				r.choice.Catalog(s.now(), found.Cached)
				if r.pin == "" {
					s.passes.Connected(attempts, i, s.now(), s.skipDirect, r.onDirect)
				}
				if r.pin == "" && next.ID != found.Node {
					r.saveCurrent()
				}
				s.connected()
				s.rememberEndpoint(&r.node)
				s.phase(r.ctx, s.connectionPhase(), nil)
				return true
			}
			if errors.Is(err, tunnel.ErrRoutingConflict) || errors.Is(err, tunnel.ErrPermissionDenied) {
				break rebuild
			}
			if r.pin == "" && attempt.Last {
				r.choice.Penalties.Fail(next.ID, s.now())
			}
		}
		break
	}
	s.phase(r.ctx, "error", startError(err))
	return false
}

// monitor keeps the tunnel on its node: it renews the node's ticket and the routing rules from the catalog, follows
// the user's choice and, without a pin, moves a tunnel that keeps reconnecting to the next candidate.
func (r *managedRun) monitor() {
	s := r.s
	for {
		r.track()
		if err := s.sleep(r.ctx, r.nextCheck(), s.monitorWake); err != nil && !errors.Is(err, errWake) {
			return
		}
		s.rememberEndpoint(&r.node)
		s.retryUDP(r.ctx, &r.node)
		r.track()
		r.trackDirect()
		// The failover is decided before the catalog request, with the last one's result, and again after it,
		// so the request does not delay it. While the controller was unreachable, the request first tells
		// whether it is back.
		attempted, ok := false, true
		if !r.choice.Offline() {
			attempted, ok = r.failover()
		}
		if !ok || r.ctx.Err() != nil {
			return
		}
		s.loading(true)
		found, err := s.access.Candidates(r.ctx)
		s.loading(false)
		_ = s.syncState()
		if r.ctx.Err() != nil {
			return
		}
		// The tunnel may have recovered during the request.
		r.track()
		r.choice.Catalog(s.now(), err != nil || found.Cached)
		if err != nil {
			var failure access.Failure
			if errors.As(err, &failure) && failure.Terminal() {
				s.phase(r.ctx, "error", err)
				return
			}
			continue
		}
		r.found = found
		r.selection(found)
		if r.unsaved {
			r.saveCurrent()
		}
		if !attempted {
			if _, ok = r.failover(); !ok {
				return
			}
		}
		if !r.renew() {
			return
		}
	}
}

// Every start and restart follows one order, as in the gateway. First comes all the blocking preparation: the stop
// of a failed attempt, name lookups, the configuration with the stored transport preferences and the network key,
// the phase published under the service's lock, and last repin, which reads the pin that a select may have saved
// since the catalog request. Then one check of the action's grounds, startDue, failoverDue or renewDue, which reads
// only memory and the tunnel's state, so nothing it reads can change unseen before the action, which follows it with
// no call between that could block. A check that fails leaves the tunnel as it is; the next check applies what
// changed.

// startDue is the ground for a start: with a pin, only the pinned node starts, on its full set.
func (r *managedRun) startDue(id string, narrowed bool) bool {
	return r.pin == "" || id == r.pin && !narrowed
}

// failoverDue is the ground for a failover: no pin, and a tunnel that still keeps reconnecting past its threshold.
// A tunnel that has recovered ends its reconnect, as any recovery does.
func (r *managedRun) failoverDue() bool {
	r.track()
	return (r.pin == "" || r.pin == r.node.ID && r.failoverExclude() == "") &&
		r.choice.Due(r.s.now(), nodechoice.FailoverAfter, nodechoice.FailoverOfflineAfter)
}

// renewDue is the ground for applying the catalog to target: it is still the node the tunnel belongs on, and the
// tunnel is not awaiting a failover, which a restart would delay.
func (r *managedRun) renewDue(target string) bool {
	r.track()
	next, ok := r.target()
	return ok && next.ID == target && !r.awaitingFailover()
}

// hasDirect reports a node that may win by its latency: one with direct transports, see nodechoice.Direct.
func (r *managedRun) hasDirect(node access.CatalogNode) bool {
	_, direct := nodechoice.Direct(r.ctx, node, r.s.resolve)
	return direct
}

// onDirect reports a tunnel on a direct transport of the node in use, see nodechoice.OnDirect.
func (r *managedRun) onDirect() bool {
	return nodechoice.OnDirect(r.ctx, r.node, r.active, r.s.resolve)
}

// active is the tunnel's active transport now.
func (r *managedRun) active() *string { return r.s.tunnel.Stats().ActiveEndpoint }

// trackDirect ends a skipped direct pass once the connected tunnel runs on a direct transport.
func (r *managedRun) trackDirect() {
	s := r.s
	if s.connectionPhase() == "connected" {
		s.passes.Track(r.ctx, s.now(), r.node, r.active, s.resolve)
	}
}

// track times the tunnel's state. The service sees the tunnel's changes only as wakes of the monitor, so they do
// not restart a reconnect; the real tunnel times its reconnects itself.
func (r *managedRun) track() {
	s := r.s
	r.choice.Track(s.now(), r.node.ID, s.connectionPhase() == "reconnecting", nodechoice.LastReconnect(s.tunnel), false)
}

// canFailover reports a reconnecting tunnel that another node could take over.
func (r *managedRun) canFailover() bool {
	return (r.pin == "" || r.pin == r.node.ID && r.failoverExclude() == "") && r.choice.Reconnecting() &&
		len(r.plan(r.found, r.failoverExclude())) > 0
}

func (r *managedRun) failoverExclude() string {
	if r.direct && access.RankedEndpoints(r.node.Endpoints) {
		return ""
	}
	return r.node.ID
}

// awaitingFailover reports a tunnel that may still move before the failover is tried in this reconnect.
func (r *managedRun) awaitingFailover() bool { return !r.choice.Tried() && r.canFailover() }

// nextCheck is the monitor's wait: every 30s, and more often while another node could take over the tunnel.
func (r *managedRun) nextCheck() time.Duration {
	if !r.canFailover() {
		return 30 * time.Second
	}
	return r.choice.Wait(r.s.now(), nodechoice.FailoverAfter, nodechoice.FailoverOfflineAfter)
}

// failover moves a tunnel that has kept reconnecting past its threshold to the next candidate through a restart,
// trying the candidates on their direct transports before their full sets (see nodechoice.Attempts). The node it
// leaves and every node that fails to come up are paused; when none comes up, the tunnel stays on its node and
// the next check tries again. It reports whether it tried another node, and false in ok once the
// connection has ended.
func (r *managedRun) failover() (tried, ok bool) {
	s := r.s
	if !r.failoverDue() {
		return false, true
	}
	plan := r.plan(r.found, r.failoverExclude())
	if len(plan) == 0 {
		r.choice.Pause(r.node.ID, s.now())
		return false, true
	}
	attempts := nodechoice.Attempts(r.ctx, plan, false, s.passes.Skipped(s.now()), s.resolve)
	for i, attempt := range attempts {
		next := attempt.Node
		// The preparation: the configuration, then in restart the phase it publishes and, last, the pin.
		config, rules, err := s.configuration(&next)
		if err != nil {
			continue
		}
		var restarted bool
		restarted, err = s.restart(r.ctx, &next, config, r.repin, func() bool {
			if !r.failoverDue() || r.pin != "" && next.ID != r.pin {
				return false
			}
			// The node the tunnel leaves is paused once it is left.
			if next.ID != r.node.ID {
				r.choice.Pause(r.node.ID, s.now())
			}
			return true
		})
		if r.ctx.Err() != nil {
			return true, false
		}
		if !restarted {
			break
		}
		if err != nil {
			// A restart that failed leaves the tunnel on its node, unless it stopped the tunnel's packet worker.
			if errors.Is(err, tunnel.ErrPacketWorkerStopped) {
				s.phase(r.ctx, "error", access.Failure{Code: "tunnel_failed"})
				return true, false
			}
			if attempt.Last {
				r.choice.Pause(next.ID, s.now())
			}
			continue
		}
		r.node, r.rules, r.direct = next, rules, attempt.Narrowed
		s.passes.Connected(attempts, i, s.now(), s.skipDirect, r.onDirect)
		if r.pin == "" {
			r.saveCurrent()
		}
		s.rememberEndpoint(&r.node)
		break
	}
	r.track()
	s.phase(r.ctx, s.connectionPhase(), nil)
	return true, true
}

// renew applies the catalog to the tunnel. It restarts the tunnel when the node's configuration or the routing
// rules change or the ticket is due for renewal, and moves it to the pinned node, or to the first candidate once
// the node in use is no longer offered. A pinned node that is not offered leaves the tunnel as it is.
// It reports false once the connection has ended.
func (r *managedRun) renew() bool {
	s := r.s
	target, ok := r.target()
	if !ok {
		return true
	}
	config, rules, err := s.configuration(&target)
	// The decision; the restart checks it again after its own preparation.
	if !r.renewDue(target.ID) {
		return true
	}
	if err != nil {
		s.phase(r.ctx, "error", startError(err))
		return false
	}
	// A node started on its direct transports keeps them until its tunnel restarts, which brings back the full set.
	current := target
	if r.direct && target.ID == r.node.ID {
		current = nodechoice.Within(target, r.node)
	}
	changed, err := ManagedRestart(r.node, current, s.now().Unix())
	if err != nil {
		s.phase(r.ctx, "error", startError(err))
		return false
	}
	// A renewed password alone does not restart a healthy tunnel until renewal is due.
	if !changed && bytes.Equal(r.rules, rules) {
		return true
	}
	// The preparation: in restart the phase it publishes and, last, the pin.
	restarted, err := s.restart(r.ctx, &target, config, r.repin, func() bool { return r.renewDue(target.ID) })
	if err != nil {
		if r.ctx.Err() == nil {
			s.phase(r.ctx, "error", startError(err))
		}
		return false
	}
	if !restarted {
		s.phase(r.ctx, s.connectionPhase(), nil)
		return true
	}
	moved := target.ID != r.node.ID
	r.node, r.rules, r.direct = target, rules, false
	if moved && r.pin == "" {
		r.saveCurrent()
	}
	s.rememberEndpoint(&r.node)
	s.phase(r.ctx, s.connectionPhase(), nil)
	return true
}

// target is the node the tunnel belongs on: the pinned node, the node in use, or the first candidate once the node
// in use is no longer offered.
func (r *managedRun) target() (access.CatalogNode, bool) {
	id := r.pin
	if id == "" {
		id = r.node.ID
	}
	for _, node := range r.found.Nodes {
		if node.ID == id {
			return node, true
		}
	}
	if plan := r.plan(r.found, ""); r.pin == "" && len(plan) > 0 {
		return plan[0], true
	}
	return access.CatalogNode{}, false
}

// saveCurrent records the node in use as the current one without pinning it; a failed write is retried on the
// next check.
func (r *managedRun) saveCurrent() {
	r.unsaved = r.s.access.SaveCurrent(r.node.ID) != nil
	_ = r.s.syncState()
}
