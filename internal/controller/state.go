package controller

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"strings"
	"time"

	"github.com/euskadi31/baremetal/internal/runner"
	"github.com/euskadi31/baremetal/internal/storage"
)

func newID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b) // crypto/rand.Read never fails on supported platforms

	return hex.EncodeToString(b)
}

// lifecyclePath is the canonical forward order of runner states. Events are
// applied monotonically along it, so duplicated or reordered notifications
// (reconnects, redelivery) can never move a runner backwards.
var lifecyclePath = []runner.State{
	runner.Reserved, runner.Preparing, runner.Starting, runner.Ready, runner.Running,
	runner.Stopping, runner.Cleaning, runner.Finished,
}

func pathIndex(s runner.State) int {
	for i, p := range lifecyclePath {
		if p == s {
			return i
		}
	}

	return -1
}

// advance moves inst forward to target, walking every intermediate state and
// validating each edge. It is a no-op when inst is already at or past target.
// Callers must hold c.mu.
func (c *Controller) advance(inst *runner.Instance, target runner.State, note string) error {
	now := c.clock.Now()
	ti := pathIndex(target)

	cur := pathIndex(inst.State)
	if cur < 0 {
		// Recovery states (Failed, CleanupFailed, Lost) rejoin the path at Cleaning.
		if ti < pathIndex(runner.Cleaning) {
			return nil
		}

		if err := c.step(inst, runner.Cleaning, now, note); err != nil {
			return err
		}

		cur = pathIndex(runner.Cleaning)
	}

	for cur < ti {
		next := lifecyclePath[cur+1]
		if err := c.step(inst, next, now, note); err != nil {
			return err
		}

		cur++
	}

	return nil
}

func (c *Controller) step(inst *runner.Instance, to runner.State, now time.Time, note string) error {
	from := inst.State
	if err := inst.Transition(to, now); err != nil {
		return err
	}

	// Local SQLite writes: fast, bounded, no network.
	ctx := context.Background()
	if err := c.store.AddTransition(ctx, storage.Transition{RunnerID: inst.ID, From: from, To: to, At: now, Note: note}); err != nil {
		c.log.Error("persist transition", "runner", inst.ID, "error", err)
	}

	return nil
}

func (c *Controller) persist(inst *runner.Instance) {
	if err := c.store.PutRunner(context.Background(), inst); err != nil {
		c.log.Error("persist runner", "runner", inst.ID, "state", inst.State, "error", err)
	}
}

// restore reloads active runners and their reservations after a restart so
// the controller counts capacity that already exists instead of creating
// duplicates.
func (c *Controller) restore(ctx context.Context) error {
	insts, err := c.store.ListRunners(ctx, true)
	if err != nil {
		return err
	}

	sets, err := c.store.ListScaleSets(ctx)
	if err != nil {
		return err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.clock.Now()

	var deregs []ghRunner

	for _, inst := range insts {
		if c.pools[inst.PoolID] == nil {
			if id := c.remapPoolLocked(inst.PoolID, sets); id != "" {
				// The configuration moved from a single target to the targets
				// list: same scale set, new pool ID. Keep counting the runner
				// (and its reservation) under the pool that now owns it.
				c.log.Info("runner adopted by renamed pool", "runner", inst.ID, "from", inst.PoolID, "to", id)
				inst.PoolID = id
				c.persist(inst)
			} else {
				c.log.Warn("restored runner belongs to a pool that is no longer configured", "runner", inst.ID, "pool", inst.PoolID)
			}
		}

		rs := &runnerState{inst: inst}
		c.runners[inst.ID] = rs

		if inst.State == runner.Reserved {
			// The start command was never sent (the controller stopped while the
			// JIT configuration was being generated). Nothing ran anywhere.
			inst.Fail("controller restarted before the runner was started", now)
			inst.Exec = runner.ExecFailed
			_ = c.store.FinishAttempt(ctx, inst.AttemptID, now, false, "controller restarted")
			deregs = append(deregs, c.finalize(rs, true))

			continue
		}

		// Everything else may or may not still exist on its node; the node's
		// first report decides. Reset the clock so the missing-grace window
		// starts now rather than at the original timestamp.
		inst.StateSince = now
	}

	for _, id := range deregs {
		c.deregister(id)
	}

	c.log.Info("restored state", "active_runners", len(insts))

	return nil
}

// remapPoolLocked finds the configured pool that now owns the scale set
// recorded for the unknown pool ID old: same scale set name on the same GitHub
// target. It returns "" when there is no unambiguous match. Callers hold c.mu.
func (c *Controller) remapPoolLocked(old string, sets []storage.ScaleSet) string {
	for _, ss := range sets {
		if ss.PoolID != old {
			continue
		}

		for id, p := range c.pools {
			if p.ssName == ss.Name && strings.EqualFold(p.target.URL, ss.GitHubURL) {
				return id
			}
		}
	}

	return ""
}

// finalize completes an instance whose cleanup has succeeded (or that never
// reached a node): releases its reservation and drops it from the active set.
// Callers must hold c.mu. It returns the GitHub runner registration to remove.
func (c *Controller) finalize(rs *runnerState, ok bool) ghRunner {
	inst := rs.inst

	if ok {
		inst.Cleanup = runner.CleanupOK
	}

	if err := c.advance(inst, runner.Finished, "cleanup complete"); err != nil {
		c.log.Error("finalize", "runner", inst.ID, "error", err)
	}

	if n := c.nodes[inst.NodeID]; n != nil {
		n.ledger.Release(inst.ReservationID)
	}

	if err := c.store.DeleteReservation(context.Background(), inst.ReservationID); err != nil {
		c.log.Error("delete reservation", "id", inst.ReservationID, "error", err)
	}

	c.persist(inst)
	delete(c.runners, inst.ID)

	if rs.ranJob && !rs.completedMsg {
		// The runner is gone but GitHub may still count its job as assigned
		// until the JobCompleted message arrives (see plan).
		c.awaiting[inst.RunnerName] = awaitingJob{pool: inst.PoolID, at: c.clock.Now()}
	}

	c.log.Info("runner finished", "runner", inst.ID, "pool", inst.PoolID, "node", inst.NodeID,
		"exec", inst.Exec, "cleanup", inst.Cleanup, "error", inst.Error)

	return ghRunner{pool: inst.PoolID, id: inst.GitHubRunner}
}

// activeStates are the states that count as existing runner capacity.
func countsAsCapacity(s runner.State) bool {
	switch s {
	case runner.Reserved, runner.Preparing, runner.Starting, runner.Ready, runner.Running:
		return true
	}

	return false
}

func reservationID(runnerID string) string { return "res-" + runnerID }

func (c *Controller) resKey(poolID, nodeID string) string { return poolID + "\x00" + nodeID }
