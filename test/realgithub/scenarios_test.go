//go:build realgithub

package realgithub

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/euskadi31/baremetal/internal/executor"
	"github.com/euskadi31/baremetal/internal/github"
)

// small is a per-runner reservation that lets a modest machine host three runners.
func small(name string, max int) poolSpec {
	return poolSpec{name: name, cpu: "1", memory: "1GiB", disk: "2GiB", maxRunner: max}
}

// workflowYAML builds a dispatchable workflow with one job per entry in steps.
// Each job runs `script` after announcing itself.
func workflowYAML(name, pool string, jobs map[string]string) string {
	var b strings.Builder

	fmt.Fprintf(&b, "name: %s\non: workflow_dispatch\njobs:\n", name)

	for id, script := range jobs {
		fmt.Fprintf(&b, "  %s:\n    runs-on: %s\n    steps:\n      - run: %s\n", id, pool, script)
	}

	return b.String()
}

// deleteScaleSet removes the scale set the test created so repeated runs do not
// accumulate garbage. Failures are logged, not fatal.
func (tg *target) deleteScaleSet(t *testing.T, name string) {
	t.Helper()

	cl, err := github.New(github.Config{URL: fmt.Sprintf("https://github.com/%s/%s", tg.owner, tg.repo), Token: executor.Secret(tg.token)})
	if err != nil {
		t.Logf("cleanup: %v", err)

		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	ss, err := cl.EnsureScaleSet(ctx, name, []string{name})
	if err != nil {
		t.Logf("cleanup: look up scale set %s: %v", name, err)

		return
	}

	if err := cl.DeleteScaleSet(ctx, ss.ID); err != nil {
		t.Logf("cleanup: delete scale set %s (id %d): %v", name, ss.ID, err)
	}
}

func (in *instance) activeRunners() int {
	st, err := in.status()
	if err != nil {
		return -1
	}

	return len(st.ActiveRunners)
}

// assertScaledToZero waits for the pool to hold no runners at all.
func (in *instance) assertScaledToZero(t *testing.T) {
	t.Helper()
	eventually(t, 3*time.Minute, "scale to zero (no active runners)", func() bool { return in.activeRunners() == 0 })
}

// Scenario 1: one GitHub workflow executes successfully on a Baremetal runner.
// Scenario 7: afterwards the pool scales back to zero.
func TestReal01And07_OneWorkflowSucceedsThenScaleToZero(t *testing.T) {
	tg := requireTarget(t)
	pool := uniquePool("bm-e2e-one")
	in := tg.startInstance(t, small(pool, 2))
	in.waitConnected(t)

	wf := tg.pushWorkflow(t, "e2e-"+pool, workflowYAML("e2e one", pool, map[string]string{"hello": "echo hello from baremetal"}))
	r := tg.waitRun(t, tg.dispatch(t, wf).ID, 10*time.Minute)

	if r.Conclusion != "success" {
		t.Fatalf("scenario 1: run concluded %q, want success", r.Conclusion)
	}

	jobs := tg.jobs(t, r.ID)
	if len(jobs) != 1 || !strings.HasPrefix(jobs[0].RunnerName, "baremetal-") {
		t.Fatalf("scenario 1: job did not run on a Baremetal runner: %+v", jobs)
	}

	in.assertScaledToZero(t) // scenario 7
}

// Scenarios 2, 3 and 4: three independent jobs run concurrently on one node,
// each on its own ephemeral runner, and the registrations disappear afterwards.
func TestReal02To04_ConcurrentEphemeralRunners(t *testing.T) {
	tg := requireTarget(t)
	pool := uniquePool("bm-e2e-par")
	in := tg.startInstance(t, small(pool, 3))
	in.waitConnected(t)

	hold := "echo start && sleep 45 && echo done"
	wf := tg.pushWorkflow(t, "e2e-"+pool, workflowYAML("e2e parallel", pool, map[string]string{"a": hold, "b": hold, "c": hold}))
	r := tg.waitRun(t, tg.dispatch(t, wf).ID, 15*time.Minute)

	if r.Conclusion != "success" {
		t.Fatalf("run concluded %q", r.Conclusion)
	}

	jobs := tg.jobs(t, r.ID)
	if len(jobs) != 3 {
		t.Fatalf("want 3 jobs, got %d", len(jobs))
	}

	// Scenario 2: the three jobs overlapped in time (all started before any completed).
	var latestStart, earliestEnd time.Time

	runners := map[string]bool{}

	for _, j := range jobs {
		s, err1 := time.Parse(time.RFC3339, j.StartedAt)
		e, err2 := time.Parse(time.RFC3339, j.CompletedAt)

		if err1 != nil || err2 != nil {
			t.Fatalf("job %s has no timestamps: %+v", j.Name, j)
		}

		if latestStart.IsZero() || s.After(latestStart) {
			latestStart = s
		}

		if earliestEnd.IsZero() || e.Before(earliestEnd) {
			earliestEnd = e
		}

		runners[j.RunnerName] = true
	}

	if !latestStart.Before(earliestEnd) {
		t.Errorf("scenario 2: jobs did not run concurrently (latest start %s, earliest end %s). Does the machine have free resources for 3 runners (1 CPU + 1 GiB each beyond the reserve)?", latestStart, earliestEnd)
	}

	// Scenario 3: every job ran on a different runner (a runner serves one job).
	if len(runners) != 3 {
		t.Errorf("scenario 3: expected 3 distinct runners, got %v", runners)
	}

	// Scenario 4: registrations are gone and nothing is left running.
	eventually(t, 3*time.Minute, "runner registrations removed from GitHub", func() bool {
		return len(tg.registeredRunners(t, "baremetal-")) == 0
	})
	in.assertScaledToZero(t)

	// A second run must use fresh runners: a registration is never reused.
	r2 := tg.waitRun(t, tg.dispatch(t, wf).ID, 15*time.Minute)
	for _, j := range tg.jobs(t, r2.ID) {
		if runners[j.RunnerName] {
			t.Errorf("scenario 3: runner %s was reused by a second run", j.RunnerName)
		}
	}
}

// Scenario 5: a failed job does not prevent subsequent jobs from running.
func TestReal05_FailedJobDoesNotBlockLaterJobs(t *testing.T) {
	tg := requireTarget(t)
	pool := uniquePool("bm-e2e-fail")
	in := tg.startInstance(t, small(pool, 2))
	in.waitConnected(t)

	bad := tg.pushWorkflow(t, "e2e-bad-"+pool, workflowYAML("e2e failing", pool, map[string]string{"boom": "exit 1"}))
	good := tg.pushWorkflow(t, "e2e-good-"+pool, workflowYAML("e2e good", pool, map[string]string{"ok": "echo fine"}))

	if r := tg.waitRun(t, tg.dispatch(t, bad).ID, 10*time.Minute); r.Conclusion != "failure" {
		t.Fatalf("failing workflow concluded %q, want failure", r.Conclusion)
	}

	if r := tg.waitRun(t, tg.dispatch(t, good).ID, 10*time.Minute); r.Conclusion != "success" {
		t.Fatalf("job after a failed one concluded %q, want success", r.Conclusion)
	}

	in.assertScaledToZero(t)
}

// Scenario 10: with no resources available, jobs stay queued safely: nothing is
// started, nothing is oversubscribed, and the job is still queued on GitHub.
func TestReal10_JobsStayQueuedWithoutCapacity(t *testing.T) {
	tg := requireTarget(t)
	pool := uniquePool("bm-e2e-cap")
	// A per-runner reservation no machine can satisfy.
	in := tg.startInstance(t, poolSpec{name: pool, cpu: "1", memory: "1024GiB", disk: "2GiB", maxRunner: 1})
	in.waitConnected(t)

	wf := tg.pushWorkflow(t, "e2e-"+pool, workflowYAML("e2e capacity", pool, map[string]string{"x": "echo never"}))
	r := tg.dispatch(t, wf)

	t.Cleanup(func() {
		_, _ = tg.api(context.Background(), http.MethodPost, fmt.Sprintf("/actions/runs/%d/cancel", r.ID), nil, nil)
	})

	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		if got := tg.getRun(t, r.ID); got.Status != "queued" && got.Status != "waiting" && got.Status != "pending" {
			t.Fatalf("run left the queue without capacity: status %q", got.Status)
		}

		if n := in.activeRunners(); n != 0 {
			t.Fatalf("a runner was started although no node can host it (%d active)", n)
		}

		time.Sleep(5 * time.Second)
	}
}
