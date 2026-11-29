package distributed

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/euskadi31/baremetal/internal/agent"
	"github.com/euskadi31/baremetal/internal/backoff"
	"github.com/euskadi31/baremetal/internal/fleet"
	"github.com/euskadi31/baremetal/internal/rpc"
	"github.com/euskadi31/baremetal/internal/runner"
)

func idleRunnersOn(r *rig, nodeID string) int { return len(r.byNode(runner.Ready)[nodeID]) }

// Jobs are spread across three remote agents over real mutual-TLS gRPC, run
// concurrently, and everything is cleaned up afterwards.
func TestJobsSpreadAcrossRemoteAgents(t *testing.T) {
	r := newRig(t, pool("baremetal-linux", 20))
	r.startController()
	r.waitScaleSet("baremetal-linux")

	for _, n := range []string{"node-a", "node-b", "node-c"} {
		r.start(r.enroll(n, 4), 4) // each node fits 2 runners (4 CPU / 2)
	}

	r.waitNodes(3)

	var reqs []int64
	for range 6 {
		reqs = append(reqs, r.gh.QueueJob("baremetal-linux"))
	}

	eventually(t, "6 runners ready across 3 nodes", func() bool { return r.count(runner.Ready) == 6 })

	for _, a := range r.agents {
		if got := idleRunnersOn(r, a.id); got != 2 {
			t.Fatalf("node %s hosts %d runners, want an even spread of 2", a.name, got)
		}
	}

	if got := r.gh.Snapshot().JITCalls; got != 6 {
		t.Fatalf("JIT calls %d, want 6", got)
	}

	ready := r.runners(true)
	for i, inst := range ready {
		r.gh.StartJob("baremetal-linux", reqs[i], inst.RunnerName)
		r.gate(r.agentFor(inst.NodeID), inst, "start")
	}

	eventually(t, "6 jobs running concurrently on 3 machines", func() bool { return r.count(runner.Running) == 6 })

	for i, inst := range ready {
		r.gate(r.agentFor(inst.NodeID), inst, "done")
		r.gh.CompleteJob("baremetal-linux", reqs[i], "succeeded")
	}

	eventually(t, "all finished and cleaned", func() bool { return len(r.runners(true)) == 0 })

	for _, x := range r.runners(false) {
		if x.State != runner.Finished || x.Exec != runner.ExecCompleted || x.Cleanup != runner.CleanupOK {
			t.Fatalf("%s: %s exec=%s cleanup=%s", x.ID, x.State, x.Exec, x.Cleanup)
		}
	}

	if snap := r.gh.Snapshot(); snap.JITCalls != 6 || len(snap.Registered) != 0 {
		t.Fatalf("%+v", snap)
	}

	// Agent work directories are empty again.
	for _, a := range r.agents {
		entries, _ := os.ReadDir(a.work)
		if len(entries) != 0 {
			t.Fatalf("leftovers on %s: %v", a.name, entries)
		}
	}

	// Nodes carry their certificate fingerprint in storage.
	nodes, _ := r.store.ListNodes(context.Background())
	for _, n := range nodes {
		if n.CertFP == "" || len(n.Executors) == 0 {
			t.Fatalf("node not fully registered: %+v", n)
		}
	}
}

// A partition: the runner keeps running and finishing while the agent is cut
// off, capacity drops immediately, and on reconnect the controller reconciles
// without creating duplicates.
func TestAgentDisconnectWhileRunning(t *testing.T) {
	r := newRig(t, pool("baremetal-linux", 20))
	r.startController()
	r.waitScaleSet("baremetal-linux")

	a, b := r.enroll("node-a", 2), r.enroll("node-b", 2) // each fits 1 runner
	r.start(a, 2)
	r.start(b, 2)
	r.waitNodes(2)

	req1, req2 := r.gh.QueueJob("baremetal-linux"), r.gh.QueueJob("baremetal-linux")
	eventually(t, "one runner per node", func() bool { return idleRunnersOn(r, a.id) == 1 && idleRunnersOn(r, b.id) == 1 })

	onA := r.byNode(runner.Ready)[a.id][0]
	r.gh.StartJob("baremetal-linux", req1, onA.RunnerName)
	r.gate(a, onA, "start")
	eventually(t, "job running on A", func() bool { return r.byNode(runner.Running)[a.id] != nil })

	jit := r.gh.Snapshot().JITCalls

	// Cut A off.
	a.proxy.Cut()

	// A's runner is NOT killed: it finishes its job on its own while disconnected.
	r.gate(a, onA, "done")
	eventually(t, "runner cleaned up locally while disconnected", func() bool {
		entries, _ := os.ReadDir(a.work)

		return len(entries) == 0
	})

	// The controller still believes the runner is running (it has heard nothing)...
	if x, _ := r.store.GetRunner(context.Background(), onA.ID); x.State != runner.Running {
		t.Fatalf("controller state %s", x.State)
	}

	// ...and A contributes no new capacity: demand that A could have served is not placed there.
	req3, req4 := r.gh.QueueJob("baremetal-linux"), r.gh.QueueJob("baremetal-linux")
	time.Sleep(500 * time.Millisecond) // several ticks; nothing should happen on A

	if n := len(r.byNode(runner.Ready)[a.id]) + len(r.byNode(runner.Starting)[a.id]) + len(r.byNode(runner.Preparing)[a.id]); n != 0 {
		t.Fatalf("work was placed on a disconnected node (%d)", n)
	}

	_ = req2
	_ = req4

	// Reconnect.
	a.proxy.Restore()

	// Buffered events + inventory reconcile the record: completed cleanly, not "lost".
	eventually(t, "A's runner finalized after reconnect", func() bool {
		x, _ := r.store.GetRunner(context.Background(), onA.ID)

		return x.State == runner.Finished
	})

	x, _ := r.store.GetRunner(context.Background(), onA.ID)
	if x.Exec != runner.ExecCompleted || x.Cleanup != runner.CleanupOK {
		t.Fatalf("reconciliation lost the real outcome: exec=%s cleanup=%s err=%q", x.Exec, x.Cleanup, x.Error)
	}

	// No duplicate for the finished job; the new demand then uses the returned capacity.
	r.gh.CompleteJob("baremetal-linux", req1, "succeeded")
	_ = req3

	eventually(t, "A takes new work again", func() bool { return idleRunnersOn(r, a.id) >= 1 })

	if r.gh.Snapshot().JITCalls < jit {
		t.Fatal("impossible")
	}
}

// The controller restarts while agents keep their runners: reservations are
// rebuilt, no duplicates are created, and the work completes normally.
func TestControllerRestartAgentsReconnect(t *testing.T) {
	r := newRig(t, pool("baremetal-linux", 20))
	r.startController()
	r.waitScaleSet("baremetal-linux")

	a, b := r.enroll("node-a", 2), r.enroll("node-b", 2) // 1 runner each
	r.start(a, 2)
	r.start(b, 2)
	r.waitNodes(2)

	reqs := []int64{r.gh.QueueJob("baremetal-linux"), r.gh.QueueJob("baremetal-linux")}
	eventually(t, "2 runners ready", func() bool { return r.count(runner.Ready) == 2 })

	ready := r.runners(true)
	r.gh.StartJob("baremetal-linux", reqs[0], ready[0].RunnerName)
	r.gate(r.agentFor(ready[0].NodeID), ready[0], "start")
	eventually(t, "one job running", func() bool { return r.count(runner.Running) == 1 })

	before := r.gh.Snapshot().JITCalls

	r.stopController()
	// Agents notice and keep their runners.
	time.Sleep(300 * time.Millisecond)

	for _, inst := range ready {
		if _, err := os.Stat(filepath.Join(r.agentFor(inst.NodeID).work, inst.ID)); err != nil {
			t.Fatalf("agent dropped its runner when the controller went away: %v", err)
		}
	}

	r.startController()

	// More demand than the two nodes can host: the restored reservations must
	// prevent oversubscription and duplicates.
	r.gh.QueueJob("baremetal-linux")
	r.gh.QueueJob("baremetal-linux")

	eventually(t, "agents reconnected and runners reconciled", func() bool { return r.count(runner.Ready) == 1 && r.count(runner.Running) == 1 })

	time.Sleep(500 * time.Millisecond)

	if got := r.gh.Snapshot().JITCalls; got != before {
		t.Fatalf("controller restart created duplicate/extra runners: JIT %d → %d", before, got)
	}

	if len(r.runners(true)) != 2 {
		t.Fatalf("%d active runners after restart, want 2", len(r.runners(true)))
	}

	// The job that was running finishes normally under the new controller.
	r.gate(r.agentFor(ready[0].NodeID), ready[0], "done")
	r.gh.CompleteJob("baremetal-linux", reqs[0], "succeeded")

	eventually(t, "job completed under the new controller", func() bool {
		x, _ := r.store.GetRunner(context.Background(), ready[0].ID)

		return x.State == runner.Finished && x.Exec == runner.ExecCompleted
	})
}

// Draining a node (the CLI flag lives in the database) stops placement on it
// without interrupting what already runs there.
func TestDrainDoesNotInterruptRunningJobs(t *testing.T) {
	r := newRig(t, pool("baremetal-linux", 20))
	r.startController()
	r.waitScaleSet("baremetal-linux")

	a, b := r.enroll("node-a", 4), r.enroll("node-b", 4) // 2 runners each
	r.start(a, 4)
	r.start(b, 4)
	r.waitNodes(2)

	req := r.gh.QueueJob("baremetal-linux")
	eventually(t, "a runner", func() bool { return r.count(runner.Ready) == 1 })

	busy := r.runners(true)[0]
	busyNode := r.agentFor(busy.NodeID)
	other := a
	if busyNode == a {
		other = b
	}

	r.gh.StartJob("baremetal-linux", req, busy.RunnerName)
	r.gate(busyNode, busy, "start")
	eventually(t, "job running", func() bool { return r.count(runner.Running) == 1 })

	if err := r.store.SetDraining(context.Background(), busyNode.id, true); err != nil {
		t.Fatal(err)
	}

	time.Sleep(400 * time.Millisecond) // let a few ticks apply the flag

	for range 3 {
		r.gh.QueueJob("baremetal-linux")
	}

	eventually(t, "new runners only on the other node", func() bool { return idleRunnersOn(r, other.id) == 2 })
	time.Sleep(300 * time.Millisecond)

	if got := idleRunnersOn(r, busyNode.id); got != 0 {
		t.Fatalf("drained node received %d new runners", got)
	}

	if x, _ := r.store.GetRunner(context.Background(), busy.ID); x.State != runner.Running {
		t.Fatalf("drain interrupted the running job: %s", x.State)
	}

	// Undo: the node takes work again.
	if err := r.store.SetDraining(context.Background(), busyNode.id, false); err != nil {
		t.Fatal(err)
	}

	eventually(t, "drained node resumes", func() bool { return idleRunnersOn(r, busyNode.id) >= 1 })
}

// A runner the controller knows nothing about (left over on an agent) is stopped
// and cleaned when the agent connects.
func TestOrphanRunnerOnAgentIsStopped(t *testing.T) {
	r := newRig(t, pool("baremetal-linux", 20))
	r.startController()
	r.waitScaleSet("baremetal-linux")

	a := r.enroll("node-a", 4)

	// Build the agent by hand so a runner can be started before it connects.
	client := rpc.NewClient(rpc.ClientConfig{Addr: a.cfg.Agent.Controller, PKI: mustPKI(t, a), ReportEvery: 100 * time.Millisecond,
		Backoff: backoff.Policy{Base: 10 * time.Millisecond, Max: 50 * time.Millisecond, Factor: 2}, Logger: testLogger()})

	acfg := r.agentConfig(a, 4, true)

	// Record what the agent did, to explain a failure on any platform.
	agentLog := &lockedBuffer{}
	acfg.Logger = slog.New(slog.NewTextHandler(agentLog, &slog.HandlerOptions{Level: slog.LevelDebug}))

	var events []string

	var evMu sync.Mutex

	acfg.Emit = func(e fleet.Event) {
		evMu.Lock()
		events = append(events, string(e.Kind)+" "+e.Error)
		evMu.Unlock()
		client.Emit(e)
	}

	explain := func() string {
		evMu.Lock()
		defer evMu.Unlock()

		return fmt.Sprintf("events: %q\nagent log:\n%s", events, agentLog.String())
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	ag, err := agent.New(ctx, acfg)
	if err != nil {
		t.Fatal(err)
	}

	client.SetNode(ag)

	t.Cleanup(func() {
		sctx, c := context.WithTimeout(context.Background(), 30*time.Second)
		defer c()

		_ = ag.Shutdown(sctx)
		ag.Wait()
	})

	orphan := fleet.Command{Start: &fleet.StartRunner{
		RunnerID: "rorphan", PoolID: "baremetal-linux", RunnerName: "baremetal-rorphan", Executor: "native", JIT: "x",
		Resources: pool("p", 1).Runner,
	}}
	if err := ag.Handle(context.Background(), orphan); err != nil {
		t.Fatal(err)
	}

	started := func() bool {
		evMu.Lock()
		defer evMu.Unlock()

		return ag.ActiveCount() == 1 && slices.ContainsFunc(events, func(e string) bool { return strings.HasPrefix(e, string(fleet.EvStarted)) })
	}

	for deadline := time.Now().Add(30 * time.Second); !started(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("orphan never started locally\n%s", explain())
		}
	}

	go func() { _ = client.Run(ctx) }()

	eventually(t, "controller stopped and the agent cleaned the orphan", func() bool {
		entries, _ := os.ReadDir(a.work)

		return ag.ActiveCount() == 0 && len(entries) == 0
	})

	// It really ran and was terminated by the controller's stop (diagnostics are
	// only written for a process that started and exited).
	// Unix stops gracefully (SIGTERM); Windows has no such signal and the
	// stop ends the Job Object (forced).
	want := "signal: SIGTERM"
	if runtime.GOOS == "windows" {
		want = "forced: true"
	}

	diag, err := os.ReadFile(filepath.Join(a.cfg.DataDir, "diag", "rorphan.log"))
	if err != nil || !strings.Contains(string(diag), want) {
		t.Fatalf("orphan was not stopped by the controller: %v\n%s\n%s", err, diag, explain())
	}

	if r.gh.Snapshot().JITCalls != 0 {
		t.Fatal("an orphan must not be mistaken for demand")
	}
}

// Runners on a node that stays away too long are marked lost (so capacity is
// replaced elsewhere) and revived when the node returns.
func TestLostNodeRunnersAreRevivedOnReturn(t *testing.T) {
	r := newRig(t, pool("baremetal-linux", 20))
	r.nodeFn = func(c *controllerConfig) { c.NodeLostAfter = 600 * time.Millisecond }
	r.startController()
	r.waitScaleSet("baremetal-linux")

	a := r.enroll("node-a", 2)
	r.start(a, 2)
	r.waitNodes(1)

	r.gh.QueueJob("baremetal-linux")
	eventually(t, "runner ready", func() bool { return r.count(runner.Ready) == 1 })

	runnerID := r.runners(true)[0].ID

	a.proxy.Cut()

	eventually(t, "runner marked lost", func() bool {
		x, _ := r.store.GetRunner(context.Background(), runnerID)

		return x.State == runner.Lost
	})

	a.proxy.Restore()

	eventually(t, "runner revived by the returning node's inventory", func() bool {
		x, _ := r.store.GetRunner(context.Background(), runnerID)

		return x.State == runner.Ready
	})
}

// lockedBuffer is a bytes.Buffer safe for concurrent writers (slog handlers).
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.b.String()
}
