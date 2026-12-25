package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/euskadi31/baremetal/internal/fleet"
	"github.com/euskadi31/baremetal/internal/github"
	"github.com/euskadi31/baremetal/internal/resources"
	"github.com/euskadi31/baremetal/internal/runner"
	"github.com/euskadi31/baremetal/internal/scheduler"
	"github.com/euskadi31/baremetal/internal/storage"
)

type launch struct {
	rs   *runnerState
	node *nodeState
	pool *poolState
}

type stop struct {
	node     *nodeState
	runnerID string
}

// onMessage folds a GitHub message into controller state: statistics (the
// demand signal) and job lifecycle events (used only to know when an exited
// runner's job is no longer counted by GitHub).
func (c *Controller) onMessage(p *poolState, m github.Message) {
	c.mu.Lock()
	defer c.mu.Unlock()

	p.stats, p.haveStats = m.Stats, true
	p.ghConnected = true

	byName := map[string]*runnerState{}

	for _, rs := range c.runners {
		if rs.inst.PoolID == p.cfg.Name {
			byName[rs.inst.RunnerName] = rs
		}
	}

	for _, j := range m.Started {
		if rs := byName[j.RunnerName]; rs != nil {
			rs.ranJob = true

			if err := c.advance(rs.inst, runner.Running, "job started"); err == nil {
				c.persist(rs.inst)
			}
		}
	}

	for _, j := range m.Completed {
		delete(c.awaiting, j.RunnerName)

		if rs := byName[j.RunnerName]; rs != nil {
			rs.completedMsg = true
			c.log.Info("job completed", "runner", rs.inst.ID, "pool", p.cfg.Name, "result", j.Result, "repo", j.Repository)
		}
	}
}

// reconcilePool plans scale-up/scale-down for a pool (and the pools that share
// its definition on other targets) and launches the resulting work. Planning
// and reservation happen atomically under mu; provisioning runs asynchronously
// outside it.
func (c *Controller) reconcilePool(ctx context.Context, p *poolState) {
	launches, stops, capacity := c.plan(p)

	for _, l := range launches {
		c.wg.Add(1)

		go func() {
			defer c.wg.Done()
			c.provision(ctx, l)
		}()
	}

	for _, s := range stops {
		c.sendStop(ctx, s)
	}

	for _, pc := range capacity {
		c.mu.Lock()
		pc.pool.capacity = pc.max
		l := pc.pool.listener
		c.mu.Unlock()

		if l != nil {
			l.SetMaxRunners(pc.max)
		}
	}
}

// poolCapacity is the runner count a pool advertises to GitHub.
type poolCapacity struct {
	pool *poolState
	max  int
}

// poolDemand is one pool's planning input: its active runners and how many
// more it wants.
type poolDemand struct {
	p       *poolState
	current int
	up      int
}

// plan computes decisions for p and its siblings (the same pool serving other
// targets) and performs all reservations. Siblings compete for exactly the same
// nodes, so free capacity is handed out one runner at a time to the sibling
// with the fewest active runners: one organization's burst cannot starve the
// others, and capacity freed by a finished job goes to whoever has least. With
// a single target a pool has no siblings and this is plain per-pool planning.
// It does no I/O other than local SQLite writes.
func (c *Controller) plan(p *poolState) ([]launch, []stop, []poolCapacity) {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.clock.Now()

	var (
		launches []launch
		stops    []stop
		demands  []*poolDemand
	)

	for _, g := range c.siblingsLocked(p) {
		d, s := c.demandLocked(g, now)
		demands = append(demands, d)
		stops = append(stops, s...)
	}

	for {
		var next *poolDemand

		for _, d := range demands {
			if d.up > 0 && (next == nil || d.current < next.current) {
				next = d
			}
		}

		if next == nil {
			break
		}

		nodeID, ok := scheduler.Place(c.views(next.p, now), c.poolForPlacement(next.p), c.cfg.Strategy)
		if !ok {
			next.up = 0 // nothing fits for this pool right now; reconciliation retries

			continue
		}

		l, ok := c.reserve(next.p, c.nodes[nodeID], now)
		if !ok {
			next.up = 0

			continue
		}

		launches = append(launches, l)
		next.current++
		next.up--
	}

	capacity := make([]poolCapacity, 0, len(demands))
	for _, d := range demands {
		capacity = append(capacity, poolCapacity{pool: d.p, max: scheduler.Capacity(c.views(d.p, now), c.poolForPlacement(d.p), d.current, c.cfg.Strategy)})
	}

	return launches, stops, capacity
}

// siblingsLocked returns p and the pools built from the same pool definition
// for other targets, ordered by ID. Callers must hold c.mu.
func (c *Controller) siblingsLocked(p *poolState) []*poolState {
	out := []*poolState{p}

	for _, o := range c.pools {
		if o != p && o.ssName == p.ssName {
			out = append(out, o)
		}
	}

	sort.Slice(out, func(i, j int) bool { return out[i].cfg.Name < out[j].cfg.Name })

	return out
}

// demandLocked derives p's desired runner count from GitHub's statistics and
// decides scale-down. Scale-up is only computed (d.up): plan places it, so that
// siblings share free capacity fairly. Callers must hold c.mu.
func (c *Controller) demandLocked(p *poolState, now time.Time) (*poolDemand, []stop) {
	current, pending := 0, 0

	var runners []scheduler.Runner

	for _, rs := range c.runners {
		if rs.inst.PoolID != p.cfg.Name {
			continue
		}

		if countsAsCapacity(rs.inst.State) {
			current++

			runners = append(runners, scheduler.Runner{
				ID: rs.inst.ID, Idle: rs.inst.SafeToRemoveIdle(now, c.cfg.Runner.IdleGrace.Std()),
				NodeID: rs.inst.NodeID, Age: int64(now.Sub(rs.inst.CreatedAt) / time.Second),
			})
		} else if rs.ranJob && rs.exited && !rs.completedMsg && now.Sub(rs.exitedAt) < c.cfg.CompletionGrace {
			pending++
		}
	}

	// Runners that already finished but whose job GitHub may still count:
	// do not replace them until the completion message arrives (or the grace
	// period lapses, which bounds the effect of a lost message).
	for name, a := range c.awaiting {
		if now.Sub(a.at) >= c.cfg.CompletionGrace {
			delete(c.awaiting, name)

			continue
		}

		if a.pool == p.cfg.Name {
			pending++
		}
	}

	d := &poolDemand{p: p, current: current}

	if !p.haveStats {
		return d, nil
	}

	assigned := max(p.stats.TotalAssignedJobs-pending, 0)
	p.desired = scheduler.Desired(p.sp, assigned)

	d.up = scheduler.ScaleUp(p.sp, assigned, current)
	if now.Before(p.ghFail.until) {
		d.up = 0 // GitHub provisioning is backing off
	}

	var stops []stop

	for _, id := range scheduler.ScaleDown(p.sp, assigned, runners) {
		rs := c.runners[id]
		if rs == nil || !rs.inst.SafeToRemoveIdle(now, c.cfg.Runner.IdleGrace.Std()) {
			continue
		}

		if err := c.advance(rs.inst, runner.Stopping, "scale down: idle"); err == nil {
			rs.stopRequested = true
			c.persist(rs.inst)
			stops = append(stops, stop{node: c.nodes[rs.inst.NodeID], runnerID: id})
			d.current--
		}
	}

	return d, stops
}

// poolForPlacement resolves the pool's node-name allow list to node IDs. A
// non-empty list that matches nothing must stay restrictive, never "any".
func (c *Controller) poolForPlacement(p *poolState) scheduler.Pool {
	sp := p.sp
	if len(p.cfg.Nodes) == 0 {
		return sp
	}

	sp.Nodes = []string{"\x00no-eligible-node"}

	for id, n := range c.nodes {
		if slices.Contains(p.cfg.Nodes, n.info.Name) || slices.Contains(p.cfg.Nodes, id) {
			sp.Nodes = append(sp.Nodes, id)
		}
	}

	return sp
}

// views builds scheduler node views, treating nodes that are failing for this
// pool as unhealthy so a broken node cannot cause an endless provisioning loop.
func (c *Controller) views(p *poolState, now time.Time) []scheduler.Node {
	ids := make([]string, 0, len(c.nodes))
	for id := range c.nodes {
		ids = append(ids, id)
	}

	sort.Strings(ids)

	out := make([]scheduler.Node, 0, len(ids))

	for _, id := range ids {
		n := c.nodes[id]
		snap := n.ledger.Snapshot()

		slots := -1
		if snap.Slots > 0 {
			slots = snap.FreeSlots
		}

		healthy := n.healthy(now, c.cfg.HeartbeatTimeout)
		if f := c.nodeFail[c.resKey(p.cfg.Name, id)]; f != nil && now.Before(f.until) {
			healthy = false
		}

		out = append(out, scheduler.Node{
			ID: id, OS: n.info.OS, Arch: n.info.Arch, Executors: n.info.Executors, Labels: n.info.Labels,
			Healthy: healthy, Draining: n.draining, Capacity: snap.Capacity, Free: snap.Free, FreeSlots: slots,
		})
	}

	return out
}

// reserve atomically claims resources on node and creates the runner record.
// Callers must hold c.mu.
func (c *Controller) reserve(p *poolState, n *nodeState, now time.Time) (launch, bool) {
	if n == nil {
		return launch{}, false
	}

	id := "r" + c.seq()
	resID := reservationID(id)

	res, err := n.ledger.Reserve(resID, id, p.cfg.Name, p.cfg.Runner, c.cfg.ReservationTTL)
	if err != nil {
		// Lost a race for the last slot: the next reconciliation retries.
		c.log.Debug("reservation refused", "node", n.info.ID, "pool", p.cfg.Name, "error", err)

		return launch{}, false
	}

	inst := &runner.Instance{
		ID: id, PoolID: p.cfg.Name, NodeID: n.info.ID, ReservationID: resID, AttemptID: "a" + c.seq(),
		ScaleSetID: p.scaleSetID, RunnerName: "baremetal-" + id, State: runner.Pending, CreatedAt: now, UpdatedAt: now, StateSince: now,
	}

	if err := inst.Transition(runner.Reserved, now); err != nil {
		n.ledger.Release(resID)

		return launch{}, false
	}

	ctx := context.Background()
	if err := c.store.SaveReservation(ctx, n.info.ID, res); err != nil {
		c.log.Error("persist reservation", "error", err)
	}

	if err := c.store.StartAttempt(ctx, storage.Attempt{ID: inst.AttemptID, RunnerID: id, PoolID: p.cfg.Name, NodeID: n.info.ID, StartedAt: now}); err != nil {
		c.log.Error("persist attempt", "error", err)
	}

	_ = c.store.AddTransition(ctx, storage.Transition{RunnerID: id, From: runner.Pending, To: runner.Reserved, At: now})
	c.persist(inst)

	rs := &runnerState{inst: inst}
	c.runners[id] = rs

	c.log.Info("reserved runner", "runner", id, "pool", p.cfg.Name, "node", n.info.ID, "attempt", inst.AttemptID)

	return launch{rs: rs, node: n, pool: p}, true
}

// provision generates the JIT configuration (network) and asks the node to
// start the runner. It runs outside mu and is bounded by a semaphore.
func (c *Controller) provision(ctx context.Context, l launch) {
	select {
	case c.provSem <- struct{}{}:
		defer func() { <-c.provSem }()
	case <-ctx.Done():
		c.failProvision(l, ctx.Err(), 0, false)

		return
	}

	inst := l.rs.inst

	jit, err := l.pool.gh.NewJIT(ctx, l.pool.scaleSetID, inst.RunnerName)
	if err != nil {
		c.failProvision(l, fmt.Errorf("generate jit config: %w", err), 0, false)

		return
	}

	c.mu.Lock()
	inst.GitHubRunner = jit.RunnerID
	c.persist(inst)
	c.mu.Unlock()

	// Nodes get the configured pool name, not the controller's pool ID: with
	// several targets that ID is "<target>/<pool>", which agents refuse (they
	// only use the name in their logs).
	err = l.node.link.Send(ctx, fleet.Command{Start: &fleet.StartRunner{
		RunnerID: inst.ID, PoolID: l.pool.ssName, RunnerName: inst.RunnerName, Executor: l.pool.cfg.Executor,
		Image: l.pool.cfg.Image, RunnerVersion: c.cfg.Runner.Version, Resources: l.pool.cfg.Runner, JIT: jit.Config,
	}})
	if err != nil {
		c.failProvision(l, fmt.Errorf("send start to node %s: %w", l.node.info.Name, err), jit.RunnerID, true)

		return
	}

	c.mu.Lock()
	if err := l.node.ledger.Confirm(inst.ReservationID); err != nil {
		// The reservation expired (and the runner was finalized) while the start
		// command was in flight, so the node may now hold an untracked runner.
		c.mu.Unlock()
		c.log.Warn("start accepted after reservation expired; stopping runner", "runner", inst.ID)
		c.sendStop(ctx, stop{node: l.node, runnerID: inst.ID})
		c.deregister(ghRunner{pool: l.pool.cfg.Name, id: jit.RunnerID})

		return
	}

	_ = c.store.SaveReservation(context.Background(), l.node.info.ID, mustReservation(l.node, inst.ReservationID))

	// The node may already have reported progress; advance is monotonic.
	_ = c.advance(inst, runner.Preparing, "start sent")
	c.persist(inst)
	c.mu.Unlock()
}

func mustReservation(n *nodeState, id string) resources.Reservation {
	for _, r := range n.ledger.Snapshot().Reservations {
		if r.ID == id {
			return r
		}
	}

	return resources.Reservation{ID: id}
}

// failProvision handles a provisioning failure before the node took over.
// nodeFault marks failures attributable to the node (counted by the circuit
// breaker) as opposed to GitHub-side problems.
func (c *Controller) failProvision(l launch, cause error, githubRunnerID int64, nodeFault bool) {
	c.mu.Lock()
	now := c.clock.Now()
	inst := l.rs.inst

	inst.Fail(cause.Error(), now)
	inst.Exec = runner.ExecFailed
	c.persist(inst)

	if nodeFault {
		c.recordFailureLocked(l.pool.cfg.Name, l.node.info.ID, now)
	} else {
		c.backoffGitHubLocked(l.pool, now, cause)
	}

	_ = c.store.FinishAttempt(context.Background(), inst.AttemptID, now, false, cause.Error())
	// Nothing ever ran on the node: finalize directly.
	ghID := c.finalize(l.rs, true)
	c.mu.Unlock()

	c.log.Warn("provisioning failed", "runner", inst.ID, "pool", l.pool.cfg.Name, "node", l.node.info.Name, "error", cause)

	if githubRunnerID != 0 {
		ghID.id = githubRunnerID
	}

	c.deregister(ghID)
}

func (c *Controller) recordFailureLocked(poolID, nodeID string, now time.Time) {
	key := c.resKey(poolID, nodeID)

	f := c.nodeFail[key]
	if f == nil {
		f = &failState{}
		c.nodeFail[key] = f
	}

	f.until = now.Add(c.cfg.FailureBackoff.Delay(f.n))
	f.n++

	c.log.Warn("node provisioning backoff", "pool", poolID, "node", nodeID, "failures", f.n, "until", f.until)
}

func (c *Controller) backoffGitHubLocked(p *poolState, now time.Time, cause error) {
	p.ghFail.until = now.Add(c.cfg.FailureBackoff.Delay(p.ghFail.n))
	p.ghFail.n++

	if errors.Is(cause, github.ErrAuth) {
		p.ghLastErr = cause.Error()
		c.log.Error("github authentication failed while provisioning; check credentials and permissions", "pool", p.cfg.Name)
	}
}

func (c *Controller) clearFailureLocked(poolID, nodeID string) {
	delete(c.nodeFail, c.resKey(poolID, nodeID))

	if p := c.pools[poolID]; p != nil {
		p.ghFail = failState{}
	}
}

// sendStop asks a node to stop a runner. The stop is best effort here: if the
// node is unreachable the periodic reconciliation retries via node reports.
func (c *Controller) sendStop(ctx context.Context, s stop) {
	if s.node == nil {
		return
	}

	if err := s.node.link.Send(ctx, fleet.Command{Stop: &fleet.StopRunner{RunnerID: s.runnerID}}); err != nil {
		c.log.Warn("stop command failed", "runner", s.runnerID, "node", s.node.info.Name, "error", err)
	}
}

// ghRunner identifies a runner registration on the GitHub target of its pool.
type ghRunner struct {
	pool string
	id   int64
}

// deregister removes a runner registration from GitHub (idempotent).
// Registrations of ephemeral runners normally disappear on their own; this
// reconciles stale ones left by crashes or failed starts. The registration
// lives on the pool's target, so a runner whose pool is no longer configured
// (the configuration changed across a restart) is left for GitHub to expire.
func (c *Controller) deregister(r ghRunner) {
	if r.id == 0 {
		return
	}

	// c.pools is fixed after New, so it can be read without c.mu.
	p := c.pools[r.pool]
	if p == nil {
		c.log.Warn("cannot remove runner registration: its pool is no longer configured; GitHub removes ephemeral runners on its own",
			"github_runner_id", r.id, "pool", r.pool)

		return
	}

	c.wg.Add(1)

	go func() {
		defer c.wg.Done()

		ctx, cancel := context.WithTimeout(context.WithoutCancel(c.baseCtx()), 30*time.Second)
		defer cancel()

		if err := p.gh.RemoveRunner(ctx, r.id); err != nil {
			c.log.Warn("remove runner registration", "github_runner_id", r.id, "pool", r.pool, "github", p.target.URL, "error", err)
		}
	}()
}

func (c *Controller) baseCtx() context.Context {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.runCtx == nil {
		return context.Background()
	}

	return c.runCtx
}
