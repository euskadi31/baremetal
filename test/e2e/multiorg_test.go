package e2e

import (
	"context"
	"testing"
	"time"

	"github.com/euskadi31/baremetal/internal/backoff"
	"github.com/euskadi31/baremetal/internal/config"
	"github.com/euskadi31/baremetal/internal/controller"
	"github.com/euskadi31/baremetal/internal/executor"
	"github.com/euskadi31/baremetal/internal/github"
	"github.com/euskadi31/baremetal/internal/runner"
	"github.com/euskadi31/baremetal/test/fakegithub"
)

// startTargets launches one controller serving several organizations, each
// behind its own fake GitHub (its own SDK client, session and scale set), with
// the rig's single host shared by all of them.
func (r *rig) startTargets(orgs map[string]*fakegithub.Server) {
	r.t.Helper()

	var targets []controller.Target

	for _, name := range []string{"org-a", "org-b"} {
		srv := orgs[name]

		cl, err := github.New(github.Config{URL: srv.ConfigURL(), Token: executor.Secret("pat-for-" + name), Logger: testLogger()})
		if err != nil {
			r.t.Fatal(err)
		}

		targets = append(targets, controller.Target{
			Name: name, Target: config.Target{URL: srv.ConfigURL(), Owner: name, Scope: config.ScopeOrganization},
			GitHub: controller.FromClient(cl), Pools: r.pools,
		})
	}

	r.ctx, r.cancel = context.WithCancel(context.Background())

	c, err := controller.New(controller.Config{
		Targets: targets, Version: "e2e",
		Runner:         config.RunnerConfig{Version: "v0.0.0", IdleGrace: config.Duration(time.Hour)},
		TickInterval:   100 * time.Millisecond,
		FailureBackoff: backoff.Policy{Base: 50 * time.Millisecond, Max: 200 * time.Millisecond, Factor: 2},
		Backoff:        backoff.Policy{Base: 20 * time.Millisecond, Max: 100 * time.Millisecond, Factor: 2},
	}, r.store, nil, nil, testLogger())
	if err != nil {
		r.t.Fatal(err)
	}

	r.ctrl, r.done = c, make(chan struct{})

	go func() { _ = c.Run(r.ctx); close(r.done) }()

	pipe := newPipe(r.agent)
	r.agent.SetEmit(pipe.Emit)

	if err := c.AddNode(r.ctx, pipe); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) runnersOf(pool string, state runner.State) []string {
	rs, _ := r.store.ListRunners(context.Background(), true)

	var out []string

	for _, x := range rs {
		if x.PoolID == pool && x.State == state {
			out = append(out, x.RunnerName)
		}
	}

	return out
}

func (r *rig) activeReservations() int {
	res, _ := r.store.ListReservations(context.Background(), "")

	return len(res)
}

// Two organizations share one host through the same pool definition: the
// host's capacity is never exceeded, each runner is registered with its own
// organization, and when a job finishes the freed slot goes to the
// organization that has been waiting rather than back to the busy one.
func TestTwoOrganizationsShareOneHost(t *testing.T) {
	const ss = "baremetal-linux"

	orgA, orgB := fakegithub.New("org-a", ""), fakegithub.New("org-b", "")
	t.Cleanup(orgA.Close)
	t.Cleanup(orgB.Close)

	r := newRig(t, pool(ss, 10)) // the host fits 4 runners (8 CPUs / 2)
	r.startTargets(map[string]*fakegithub.Server{"org-a": orgA, "org-b": orgB})

	eventually(t, "scale set registered in both organizations", func() bool {
		_, a := orgA.Snapshot().ScaleSets[ss]
		_, b := orgB.Snapshot().ScaleSets[ss]

		return a && b
	})

	// org-a bursts: 6 jobs, the host takes 4.
	var reqA []int64
	for range 6 {
		reqA = append(reqA, orgA.QueueJob(ss))
	}

	eventually(t, "org-a fills the host", func() bool { return len(r.runnersOf("org-a/"+ss, runner.Ready)) == 4 })

	// org-b queues 2 jobs: nothing is free, so nothing starts.
	reqB := []int64{orgB.QueueJob(ss), orgB.QueueJob(ss)}

	for range 20 {
		if r.activeReservations() > 4 || orgB.Snapshot().JITCalls != 0 {
			t.Fatalf("host oversubscribed: %d reservations, org-b JIT calls %d", r.activeReservations(), orgB.Snapshot().JITCalls)
		}

		time.Sleep(20 * time.Millisecond)
	}

	// One org-a job runs and completes.
	name := r.runnersOf("org-a/"+ss, runner.Ready)[0]
	orgA.StartJob(ss, reqA[0], name)
	r.gate(name, "start")
	eventually(t, "org-a job running", func() bool { return len(r.runnersOf("org-a/"+ss, runner.Running)) == 1 })
	r.gate(name, "done")
	orgA.CompleteJob(ss, reqA[0], "succeeded")

	// org-a still has 5 queued jobs, but org-b, with nothing running, gets the slot.
	eventually(t, "org-b gets the freed slot", func() bool { return len(r.runnersOf("org-b/"+ss, runner.Ready)) == 1 })

	if a, b := orgA.Snapshot().JITCalls, orgB.Snapshot().JITCalls; a != 4 || b != 1 {
		t.Fatalf("JIT calls org-a=%d org-b=%d, want 4/1 (runners are registered with their own organization)", a, b)
	}

	if n := r.activeReservations(); n > 4 {
		t.Fatalf("host oversubscribed: %d reservations", n)
	}

	// The org-b runner really serves org-b's queue.
	nb := r.runnersOf("org-b/"+ss, runner.Ready)[0]
	orgB.StartJob(ss, reqB[0], nb)
	r.gate(nb, "start")
	eventually(t, "org-b job running", func() bool { return len(r.runnersOf("org-b/"+ss, runner.Running)) == 1 })
	r.gate(nb, "done")
	orgB.CompleteJob(ss, reqB[0], "succeeded")

	eventually(t, "org-b runner cleaned", func() bool {
		rs, _ := r.store.ListRunners(context.Background(), false)
		for _, x := range rs {
			if x.RunnerName == nb {
				return x.State == runner.Finished && x.Exec == runner.ExecCompleted && x.Cleanup == runner.CleanupOK
			}
		}

		return false
	})

	st := r.ctrl.Status()
	if len(st.Pools) != 2 || len(st.Targets) != 2 {
		t.Fatalf("status: %+v", st)
	}

	for _, p := range st.Pools {
		if !p.GitHubConnected {
			t.Fatalf("pool %s not connected: %s", p.Name, p.GitHubError)
		}
	}

	r.stop()
	eventually(t, "both sessions closed", func() bool {
		return orgA.Snapshot().OpenSessions[ss] == 0 && orgB.Snapshot().OpenSessions[ss] == 0
	})
}
