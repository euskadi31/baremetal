package e2e

import (
	"context"
	"testing"

	"github.com/euskadi31/baremetal/internal/runner"
)

// Three jobs run concurrently on one host, each on its own ephemeral runner;
// afterwards every registration, reservation and directory is gone.
func TestThreeConcurrentJobsOnOneHost(t *testing.T) {
	r := newRig(t, pool("baremetal-linux", 10))
	r.start()

	eventually(t, "scale set registered", func() bool { _, ok := r.gh.Snapshot().ScaleSets["baremetal-linux"]; return ok })

	reqs := []int64{r.gh.QueueJob("baremetal-linux"), r.gh.QueueJob("baremetal-linux"), r.gh.QueueJob("baremetal-linux")}

	// GitHub's statistics drive scaling: 3 assigned jobs → 3 runners, all up at once.
	eventually(t, "3 runners ready concurrently", func() bool { return len(r.readyRunners()) == 3 })

	if got := r.gh.Snapshot().JITCalls; got != 3 {
		t.Fatalf("JIT configs generated: %d, want 3", got)
	}

	names := r.readyRunners()
	for i, name := range names {
		r.gh.StartJob("baremetal-linux", reqs[i], name)
		r.gate(name, "start")
	}

	eventually(t, "3 jobs running at the same time", func() bool { return r.states()[runner.Running] == 3 })

	for i, name := range names {
		r.gate(name, "done")
		r.gh.CompleteJob("baremetal-linux", reqs[i], "succeeded")
	}

	eventually(t, "all runners finished and cleaned", func() bool { return r.states()[runner.Finished] == 3 && len(r.states()) == 1 })

	// Scale to zero, nothing left behind, nothing extra created.
	snap := r.gh.Snapshot()
	if snap.JITCalls != 3 || snap.Assigned["baremetal-linux"] != 0 || len(snap.Registered) != 0 {
		t.Fatalf("leftover state: %+v", snap)
	}

	eventually(t, "reservations released", func() bool {
		res, _ := r.store.ListReservations(context.Background(), "")

		return len(res) == 0
	})

	all, _ := r.store.ListRunners(context.Background(), false)
	for _, x := range all {
		if x.Exec != runner.ExecCompleted || x.Cleanup != runner.CleanupOK {
			t.Fatalf("runner %s: exec=%s cleanup=%s", x.ID, x.Exec, x.Cleanup)
		}
	}

	if snap.OpenSessions["baremetal-linux"] != 1 {
		t.Fatalf("expected exactly one open message session while running, got %d", snap.OpenSessions["baremetal-linux"])
	}

	// Stopping the controller closes its session.
	r.stop()
	eventually(t, "session closed on shutdown", func() bool { return r.gh.Snapshot().OpenSessions["baremetal-linux"] == 0 })
}

// More queued jobs than the host can run: the extra jobs stay queued and
// start as capacity frees up.
func TestQueuedJobsWaitForCapacity(t *testing.T) {
	r := newRig(t, pool("baremetal-linux", 10)) // host fits 4 runners (8 CPUs / 2)
	r.start()

	eventually(t, "scale set registered", func() bool { _, ok := r.gh.Snapshot().ScaleSets["baremetal-linux"]; return ok })

	var reqs []int64
	for range 6 {
		reqs = append(reqs, r.gh.QueueJob("baremetal-linux"))
	}

	eventually(t, "4 runners up", func() bool { return len(r.readyRunners()) == 4 })

	// Capacity is exhausted: it stays at 4 even though 6 jobs are assigned.
	for range 20 {
		if len(r.readyRunners()) > 4 || r.gh.Snapshot().JITCalls > 4 {
			t.Fatal("scheduler oversubscribed the host")
		}
	}

	// Finish one job: a slot frees and the next runner starts.
	first := r.readyRunners()[0]
	r.gh.StartJob("baremetal-linux", reqs[0], first)
	r.gate(first, "start")
	r.gate(first, "done")
	r.gh.CompleteJob("baremetal-linux", reqs[0], "succeeded")

	eventually(t, "a queued job gets a runner", func() bool { return r.gh.Snapshot().JITCalls == 5 })
}

// Transient GitHub failures and an expired session token are survived.
func TestSurvivesTransientFailuresAndTokenExpiry(t *testing.T) {
	r := newRig(t, pool("baremetal-linux", 10))
	r.start()

	eventually(t, "scale set registered", func() bool { _, ok := r.gh.Snapshot().ScaleSets["baremetal-linux"]; return ok })

	// The SDK retries 503s itself; the controller's own backoff covers longer outages.
	r.gh.FailNext("generatejitconfig", 3)
	r.gh.ExpireQueueToken(1)

	r.gh.QueueJob("baremetal-linux")

	eventually(t, "runner provisioned despite failures", func() bool { return len(r.readyRunners()) == 1 })
}

// A controller restart (same database, agent keeps supervising) must not create
// duplicate runners for jobs that already have one.
func TestControllerRestartDoesNotDuplicateRunners(t *testing.T) {
	r := newRig(t, pool("baremetal-linux", 10))
	r.start()

	eventually(t, "scale set registered", func() bool { _, ok := r.gh.Snapshot().ScaleSets["baremetal-linux"]; return ok })

	r.gh.QueueJob("baremetal-linux")
	r.gh.QueueJob("baremetal-linux")
	eventually(t, "2 runners ready", func() bool { return len(r.readyRunners()) == 2 })

	before := r.gh.Snapshot().JITCalls

	r.stop()
	r.start()

	// The new controller restores its records, re-attaches the node, resumes
	// the session and sees 2 assigned jobs it already serves.
	eventually(t, "new session opened", func() bool { return r.gh.Snapshot().OpenSessions["baremetal-linux"] == 1 })
	eventually(t, "runners still counted", func() bool { return r.states()[runner.Ready] == 2 })

	// Give reconciliation several ticks.
	for range 15 {
		if r.gh.Snapshot().JITCalls != before {
			t.Fatalf("restart created duplicate runners: JIT %d → %d", before, r.gh.Snapshot().JITCalls)
		}
	}
}
