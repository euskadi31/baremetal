package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/euskadi31/baremetal/internal/executor"
	"github.com/euskadi31/baremetal/internal/fleet"
	"github.com/euskadi31/baremetal/internal/resources"
	"github.com/euskadi31/baremetal/internal/runner"
	"github.com/euskadi31/baremetal/internal/storage"
)

// AddNode registers a connected node and starts consuming its events. It may
// be called before or after Run, and again when a node reconnects: the ledger
// is rebuilt from the controller's own records of runners placed on the node,
// so reservations survive reconnects and controller restarts.
func (c *Controller) AddNode(ctx context.Context, link fleet.Link) error {
	info := link.Info()
	if !executor.ValidID(info.ID) || info.OS == "" || info.Arch == "" {
		return fmt.Errorf("invalid node registration: id=%q os=%q arch=%q", info.ID, info.OS, info.Arch)
	}

	now := c.clock.Now()

	// The stored flag is the operator's decision: it must survive a controller
	// restart, after which the node reconnects with no state in memory.
	stored, storedErr := c.store.GetNode(ctx, info.ID)
	if storedErr != nil && !errors.Is(storedErr, storage.ErrNotFound) {
		c.log.Warn("read node flags", "node", info.ID, "error", storedErr)
	}

	c.mu.Lock()

	prev := c.nodes[info.ID]
	ns := &nodeState{info: info, link: link, connected: true, lastSeen: now}
	ns.ledger = resources.NewLedger(resources.LedgerConfig{
		Capacity: info.Capacity, MaxRunners: info.MaxRunners, CPUOvercommit: info.CPUOvercommit, Clock: c.clock,
	})

	switch {
	case storedErr == nil:
		ns.draining = stored.Draining
	case prev != nil:
		ns.draining = prev.draining
	}

	// Rebuild reservations for every active runner placed on this node.
	for _, rs := range c.runners {
		inst := rs.inst
		if inst.NodeID != info.ID {
			continue
		}

		spec := resources.Spec{}
		if p := c.pools[inst.PoolID]; p != nil {
			spec = p.cfg.Runner
		}

		err := ns.ledger.Restore(resources.Reservation{ID: inst.ReservationID, Owner: inst.ID, PoolID: inst.PoolID, Spec: spec})
		if err != nil {
			c.log.Error("restore reservation", "runner", inst.ID, "node", info.ID, "error", err)
		}
	}

	ns.ledger.SetDraining(ns.draining)
	c.nodes[info.ID] = ns
	c.mu.Unlock()

	if err := c.store.PutNode(ctx, storage.Node{
		ID: info.ID, Name: info.Name, OS: info.OS, Arch: info.Arch, Executors: info.Executors, Labels: info.Labels,
		Capacity: info.Capacity, MaxRunners: info.MaxRunners, Draining: ns.draining, EnrolledAt: now, LastSeen: now,
	}); err != nil {
		return fmt.Errorf("persist node: %w", err)
	}

	c.log.Info("node connected", "node", info.ID, "name", info.Name, "os", info.OS, "arch", info.Arch,
		"executors", info.Executors, "cpu", info.Capacity.CPU, "memory", info.Capacity.Memory, "disk", info.Capacity.Disk)

	unfit := c.warnUnusableNode(info)

	c.mu.Lock()
	ns.unfit = unfit
	c.mu.Unlock()

	c.wg.Add(1)

	go func() {
		defer c.wg.Done()
		c.pump(ctx, ns)
	}()

	c.reconcileAll(ctx)

	return nil
}

// pump consumes one node link until it ends.
func (c *Controller) pump(ctx context.Context, ns *nodeState) {
	for {
		select {
		case ev := <-ns.link.Events():
			c.onEvent(ctx, ns, ev)
		case rep := <-ns.link.Reports():
			c.onReport(ctx, ns, rep)
		case <-ns.link.Done():
			c.onDisconnect(ctx, ns)

			return
		case <-ctx.Done():
			return
		}
	}
}

func (c *Controller) onDisconnect(ctx context.Context, ns *nodeState) {
	c.mu.Lock()
	// A newer link for the same node may already have replaced this one.
	if cur := c.nodes[ns.info.ID]; cur == ns {
		ns.connected = false
		ns.disconnectedAt = c.clock.Now()
	}
	c.mu.Unlock()

	c.log.Warn("node disconnected", "node", ns.info.ID, "name", ns.info.Name)
	// The node stops contributing capacity immediately; running jobs keep
	// being supervised by the node itself.
	c.reconcileAll(ctx)
}

func eventTarget(k fleet.EventKind) (runner.State, bool) {
	switch k {
	case fleet.EvPreparing:
		return runner.Preparing, true
	case fleet.EvStarted:
		return runner.Starting, true
	case fleet.EvReady:
		return runner.Ready, true
	case fleet.EvRunning:
		return runner.Running, true
	}

	return "", false
}

// onEvent applies one node notification. It is idempotent: duplicates and
// stale events are harmless because advance is monotonic.
func (c *Controller) onEvent(ctx context.Context, ns *nodeState, ev fleet.Event) {
	c.mu.Lock()

	now := c.clock.Now()
	ns.lastSeen = now

	rs := c.runners[ev.RunnerID]
	if rs == nil || rs.inst.NodeID != ns.info.ID {
		c.mu.Unlock()

		if alive(ev.Kind) {
			// A runner we do not track is running on the node: orphan. Terminal
			// events (also replayed after a reconnect) describe runners that
			// are already gone and need no stop.
			c.log.Warn("event for unknown runner; stopping orphan", "runner", ev.RunnerID, "node", ns.info.ID, "kind", ev.Kind)
			c.sendStop(ctx, stop{node: ns, runnerID: ev.RunnerID})
		}

		return
	}

	inst := rs.inst
	pool := c.pools[inst.PoolID]

	var (
		ghID      ghRunner
		reconcile bool
	)

	switch ev.Kind {
	case fleet.EvPreparing, fleet.EvStarted:
		t, _ := eventTarget(ev.Kind)
		_ = c.advance(inst, t, string(ev.Kind))
	case fleet.EvReady:
		_ = c.advance(inst, runner.Ready, "ready")
		_ = c.store.FinishAttempt(context.Background(), inst.AttemptID, now, true, "")

		c.clearFailureLocked(inst.PoolID, ns.info.ID)
	case fleet.EvRunning:
		rs.ranJob = true
		_ = c.advance(inst, runner.Running, "running")
	case fleet.EvExited:
		c.onExitedLocked(rs, ev, now)
	case fleet.EvCleaned:
		ghID = c.finalize(rs, true)
		reconcile = true
	case fleet.EvCleanupFail:
		inst.Cleanup, inst.Error = runner.CleanupError, ev.Error

		_ = c.advance(inst, runner.Cleaning, "cleanup")
		if inst.State == runner.Cleaning {
			_ = inst.Transition(runner.CleanupFailed, now)
		}

		c.log.Error("runner cleanup failed; node will retry", "runner", inst.ID, "node", ns.info.ID, "error", ev.Error)
	case fleet.EvStartFailed:
		inst.Fail(ev.Error, now)
		inst.Exec = runner.ExecFailed
		c.recordFailureLocked(inst.PoolID, ns.info.ID, now)
		_ = c.store.FinishAttempt(context.Background(), inst.AttemptID, now, false, ev.Error)
		c.log.Warn("runner failed to start", "runner", inst.ID, "node", ns.info.ID, "error", ev.Error)
	}

	if ev.Kind != fleet.EvCleaned {
		c.persist(inst)
	}

	c.mu.Unlock()

	c.deregister(ghID)

	if reconcile && pool != nil {
		c.reconcilePool(ctx, pool)
	}
}

// onExitedLocked records how a runner process ended. Callers hold c.mu.
func (c *Controller) onExitedLocked(rs *runnerState, ev fleet.Event, now time.Time) {
	if rs.exited {
		return // a replayed event (agents resend recent events after reconnecting)
	}

	inst := rs.inst
	rs.exited, rs.exitedAt = true, now

	code := ev.ExitCode
	inst.ExitCode = &code

	neverReady := inst.State == runner.Preparing || inst.State == runner.Starting || inst.State == runner.Reserved
	requested := rs.stopRequested

	switch {
	case inst.Exec == runner.ExecTimeout: // already classified by the start-timeout path
	case ev.Forced || requested:
		inst.Exec = runner.ExecKilled
	case code == 0:
		inst.Exec = runner.ExecCompleted
	default:
		inst.Exec = runner.ExecFailed
	}

	if ev.Error != "" {
		inst.Error = ev.Error
	}

	if neverReady && !requested {
		// Crashing before registering is a node/runner fault: feed the breaker.
		inst.Exec = runner.ExecFailed
		c.recordFailureLocked(inst.PoolID, inst.NodeID, now)
		_ = c.store.FinishAttempt(context.Background(), inst.AttemptID, now, false, fmt.Sprintf("runner exited with code %d before becoming ready", code))
	}

	// Exiting is not completing: execution and cleanup are tracked separately.
	_ = c.advance(inst, runner.Stopping, "process exited")
}

// onReport reconciles controller records against a node's actual inventory.
func (c *Controller) onReport(ctx context.Context, ns *nodeState, rep fleet.Report) {
	c.mu.Lock()

	now := c.clock.Now()
	ns.lastSeen = now

	grew, newlyUnfit, fitAgain := c.applyCapacityLocked(ns, rep.Capacity)

	present := map[string]fleet.EventKind{}
	for _, r := range rep.Runners {
		present[r.RunnerID] = r.Phase
	}

	var (
		orphans []string
		deregs  []ghRunner
	)

	for _, rs := range c.runners {
		inst := rs.inst
		if inst.NodeID != ns.info.ID {
			continue
		}

		phase, here := present[inst.ID]
		if here {
			c.syncFromReportLocked(rs, phase, now)

			continue
		}

		// The node does not know this runner. Young runners may simply have a
		// start command in flight.
		if inst.State == runner.Reserved || now.Sub(inst.StateSince) < c.cfg.MissingGrace {
			continue
		}

		c.log.Warn("runner missing from node report; treating as lost", "runner", inst.ID, "node", ns.info.ID, "state", inst.State)

		if inst.State != runner.Lost {
			inst.Error = "runner disappeared from node"
			if inst.Exec == runner.ExecUnknown {
				inst.Exec = runner.ExecFailed
			}
		}

		rs.exited = true
		if rs.exitedAt.IsZero() {
			rs.exitedAt = now
		}

		deregs = append(deregs, c.finalize(rs, true))
	}

	for id := range present {
		if rs := c.runners[id]; rs == nil || rs.inst.NodeID != ns.info.ID {
			orphans = append(orphans, id)
		}
	}

	c.mu.Unlock()

	for _, id := range deregs {
		c.deregister(id)
	}

	for _, id := range orphans {
		c.log.Warn("node reports a runner the controller does not track; stopping it", "runner", id, "node", ns.info.ID)
		c.sendStop(ctx, stop{node: ns, runnerID: id})
	}

	for _, p := range newlyUnfit {
		c.log.Warn("node no longer has room for a runner of this pool: free disk space on it, or lower the pool's per-runner reservation",
			"node", ns.info.Name, "pool", p.cfg.Name, "needs", p.cfg.Runner.Human(), "offers", ns.info.Capacity.Human())
	}

	for _, p := range fitAgain {
		c.log.Info("node has room again for a runner of this pool", "node", ns.info.Name, "pool", p.cfg.Name, "offers", ns.info.Capacity.Human())
	}

	if len(deregs) > 0 || grew {
		c.reconcileAll(ctx)
	}
}

// capacityStep is the smallest disk change worth acting on: free space moves
// by a few KiB between two reports on any live machine.
const capacityStep = 256 * resources.MiB

// applyCapacityLocked follows the disk capacity a node reports. It returns
// whether the capacity grew enough to place more runners, and the pools a
// runner of which stopped (or started again) fitting on the node.
func (c *Controller) applyCapacityLocked(ns *nodeState, cur *resources.Spec) (grew bool, newlyUnfit, fitAgain []*poolState) {
	if cur == nil {
		return false, nil, nil
	}

	delta := cur.Disk - ns.info.Capacity.Disk
	if delta > -capacityStep && delta < capacityStep {
		return false, nil, nil
	}

	ns.ledger.SetDisk(cur.Disk)
	ns.info.Capacity.Disk = cur.Disk

	unfit := c.unfitPools(ns.info)
	for id, p := range unfit {
		if !ns.unfit[id] {
			newlyUnfit = append(newlyUnfit, p)
		}
	}

	for id := range ns.unfit {
		if _, still := unfit[id]; !still {
			if p := c.pools[id]; p != nil {
				fitAgain = append(fitAgain, p)
			}
		}
	}

	ns.unfit = map[string]bool{}
	for id := range unfit {
		ns.unfit[id] = true
	}

	sortPools(newlyUnfit)
	sortPools(fitAgain)

	return delta > 0, newlyUnfit, fitAgain
}

func sortPools(ps []*poolState) {
	sort.Slice(ps, func(i, j int) bool { return ps[i].cfg.Name < ps[j].cfg.Name })
}

// syncFromReportLocked brings a runner's state up to what the node reports,
// reviving runners previously marked Lost.
func (c *Controller) syncFromReportLocked(rs *runnerState, phase fleet.EventKind, now time.Time) {
	inst := rs.inst

	if t, ok := eventTarget(phase); ok {
		if inst.State == runner.Lost {
			if err := inst.Transition(t, now); err != nil {
				_ = inst.Transition(runner.Running, now)
			}

			c.log.Info("lost runner recovered after node reconnect", "runner", inst.ID)
		} else {
			_ = c.advance(inst, t, "node report")
		}

		if phase == fleet.EvRunning {
			rs.ranJob = true
		}

		c.persist(inst)

		return
	}

	if phase == fleet.EvExited {
		_ = c.advance(inst, runner.Stopping, "node report")
		c.persist(inst)
	}
}

// Tick performs periodic maintenance. Run calls it on a timer; tests call it
// directly after advancing a fake clock.
func (c *Controller) Tick(ctx context.Context) {
	c.syncDrain(ctx)

	stops := c.maintain()

	for _, s := range stops {
		c.sendStop(ctx, s)
	}

	c.reconcileAll(ctx)
	c.writeStatus(ctx)
}

// syncDrain applies drain flags set through the CLI (stored in SQLite).
func (c *Controller) syncDrain(ctx context.Context) {
	nodes, err := c.store.ListNodes(ctx)
	if err != nil {
		c.log.Warn("read node flags", "error", err)

		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	for _, n := range nodes {
		if ns := c.nodes[n.ID]; ns != nil && ns.draining != n.Draining {
			ns.draining = n.Draining
			ns.ledger.SetDraining(n.Draining)
			c.log.Info("node drain flag changed", "node", n.ID, "draining", n.Draining)
		}
	}
}

// maintain handles timeouts, expiry and lost nodes under the lock and returns
// stop commands to send afterwards.
func (c *Controller) maintain() []stop {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.clock.Now()

	var stops []stop

	var deregs []ghRunner

	for _, ns := range c.nodes {
		for _, id := range ns.ledger.Expire() {
			// A held reservation expired: the start command never completed.
			if rs := c.runners[id[len("res-"):]]; rs != nil && rs.inst.State == runner.Reserved {
				rs.inst.Fail("reservation expired before the runner was started", now)
				rs.inst.Exec = runner.ExecFailed
				_ = c.store.FinishAttempt(context.Background(), rs.inst.AttemptID, now, false, "reservation expired")
				deregs = append(deregs, c.finalize(rs, true))
			}
		}
	}

	for _, rs := range c.runners {
		inst := rs.inst
		ns := c.nodes[inst.NodeID]

		switch {
		case ns != nil && !ns.connected && now.Sub(ns.disconnectedAt) >= c.cfg.NodeLostAfter &&
			inst.State != runner.Lost && inst.State != runner.Reserved:
			// The node has been gone too long. Stop counting its runners and
			// reconcile GitHub, but keep the reservation until the node returns.
			if err := inst.Transition(runner.Lost, now); err == nil {
				inst.Error = "node disconnected"
				c.persist(inst)
				c.log.Warn("runner marked lost: node unreachable", "runner", inst.ID, "node", inst.NodeID)

				deregs = append(deregs, ghRunner{pool: inst.PoolID, id: inst.GitHubRunner})
			}
		case (inst.State == runner.Preparing || inst.State == runner.Starting) && now.Sub(inst.StateSince) > c.cfg.StartTimeout:
			inst.Exec = runner.ExecTimeout
			inst.Error = fmt.Sprintf("runner did not become ready within %s", c.cfg.StartTimeout)

			if err := c.advance(inst, runner.Stopping, "start timeout"); err == nil {
				rs.stopRequested = true
				c.recordFailureLocked(inst.PoolID, inst.NodeID, now)
				_ = c.store.FinishAttempt(context.Background(), inst.AttemptID, now, false, inst.Error)
				c.persist(inst)

				stops = append(stops, stop{node: ns, runnerID: inst.ID})

				c.log.Warn("runner start timed out", "runner", inst.ID, "node", inst.NodeID)
			}
		}
	}

	for _, id := range deregs {
		c.deregister(id)
	}

	return stops
}

func (c *Controller) reconcileAll(ctx context.Context) {
	for _, p := range c.poolList() {
		c.reconcilePool(ctx, p)
	}
}

// ErrUnknownNode is returned for operations on a node that is not registered.
var ErrUnknownNode = errors.New("unknown node")

// Drain marks a node as draining in memory and storage. Active jobs continue;
// no new runners are placed on it.
func (c *Controller) Drain(ctx context.Context, nodeID string, v bool) error {
	c.mu.Lock()
	ns := c.nodes[nodeID]

	if ns != nil {
		ns.draining = v
		ns.ledger.SetDraining(v)
	}
	c.mu.Unlock()

	if err := c.store.SetDraining(ctx, nodeID, v); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return fmt.Errorf("%w: %s", ErrUnknownNode, nodeID)
		}

		return err
	}

	c.reconcileAll(ctx)

	return nil
}

// alive reports whether an event kind describes a runner that still exists on
// the node (as opposed to one that exited, failed to start or was cleaned).
func alive(k fleet.EventKind) bool {
	switch k {
	case fleet.EvPreparing, fleet.EvStarted, fleet.EvReady, fleet.EvRunning:
		return true
	}

	return false
}

// warnUnusableNode logs, for every pool this node could serve (same OS and
// architecture, executor available), whether one runner fits in what the node
// offers. A node offering too little (often a disk smaller than the host
// reserve) would otherwise silently never receive work.
func (c *Controller) warnUnusableNode(info fleet.NodeInfo) map[string]bool {
	unfit := c.unfitPools(info)
	ids := make([]string, 0, len(unfit))

	for id := range unfit {
		ids = append(ids, id)
	}

	sort.Strings(ids)

	out := map[string]bool{}

	for _, id := range ids {
		p := unfit[id]
		out[id] = true
		c.log.Warn("node cannot host a single runner of this pool: lower the pool's per-runner reservation or the node's reserve (node.reserve), or free resources",
			"node", info.Name, "pool", p.cfg.Name, "needs", p.cfg.Runner.Human(), "offers", info.Capacity.Human())
	}

	return out
}

// unfitPools returns the pools this node could serve (platform and executor
// match) but whose per-runner reservation exceeds the node's capacity.
func (c *Controller) unfitPools(info fleet.NodeInfo) map[string]*poolState {
	out := map[string]*poolState{}

	for id, p := range c.pools {
		if p.cfg.OS != info.OS || p.cfg.Arch != info.Arch || !slices.Contains(info.Executors, p.cfg.Executor) {
			continue
		}

		if !info.Capacity.Fits(p.cfg.Runner) {
			out[id] = p
		}
	}

	return out
}
