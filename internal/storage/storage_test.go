package storage

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/euskadi31/baremetal/internal/resources"
	"github.com/euskadi31/baremetal/internal/runner"
)

var t0 = time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

func open(t *testing.T) (*Store, string) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "state.db")

	s, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = s.Close() })

	return s, path
}

func TestMigrationsAndReopen(t *testing.T) {
	t.Parallel()

	s, path := open(t)
	ctx := context.Background()

	if v, err := s.SchemaVersion(ctx); err != nil || v != len(migrations) {
		t.Fatalf("version %d %v", v, err)
	}

	if err := s.SetMeta(ctx, "config_version", "1"); err != nil {
		t.Fatal(err)
	}

	_ = s.Close()

	// Reopening is idempotent and keeps data.
	s2, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()

	if v, err := s2.GetMeta(ctx, "config_version"); err != nil || v != "1" {
		t.Fatalf("%q %v", v, err)
	}

	if _, err := s2.GetMeta(ctx, "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v", err)
	}

	// A database from a newer binary is refused rather than corrupted.
	if _, err := s2.db.ExecContext(ctx, `PRAGMA user_version = 999`); err != nil {
		t.Fatal(err)
	}

	_ = s2.Close()

	if _, err := Open(ctx, path); err == nil {
		t.Fatal("newer schema must be rejected")
	}
}

func TestRunnerRoundTripAndTransitions(t *testing.T) {
	t.Parallel()

	s, _ := open(t)
	ctx := context.Background()

	exit := 3
	r := &runner.Instance{
		ID: "r1", PoolID: "p", NodeID: "n", ReservationID: "res1", AttemptID: "a1", ScaleSetID: 9, RunnerName: "baremetal-r1",
		GitHubRunner: 77, State: runner.Running, Exec: runner.ExecFailed, ExitCode: &exit, Cleanup: runner.CleanupError, Error: "boom",
		CreatedAt: t0, UpdatedAt: t0.Add(time.Second), StateSince: t0.Add(time.Second),
	}

	if err := s.PutRunner(ctx, r); err != nil {
		t.Fatal(err)
	}

	got, err := s.GetRunner(ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}

	if got.ExitCode == nil || *got.ExitCode != 3 || got.State != runner.Running || got.GitHubRunner != 77 || got.Error != "boom" || !got.StateSince.Equal(t0.Add(time.Second)) {
		t.Fatalf("round trip mismatch: %+v", got)
	}

	// Upsert changes state but preserves creation time.
	r.State, r.UpdatedAt = runner.Stopping, t0.Add(time.Minute)
	if err := s.PutRunner(ctx, r); err != nil {
		t.Fatal(err)
	}

	got, _ = s.GetRunner(ctx, "r1")
	if got.State != runner.Stopping || !got.CreatedAt.Equal(t0) {
		t.Fatalf("%+v", got)
	}

	if _, err := s.GetRunner(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v", err)
	}

	for i, st := range []runner.State{runner.Starting, runner.Ready, runner.Running} {
		if err := s.AddTransition(ctx, Transition{RunnerID: "r1", From: runner.Reserved, To: st, At: t0.Add(time.Duration(i) * time.Second), Note: "n"}); err != nil {
			t.Fatal(err)
		}
	}

	tr, err := s.ListTransitions(ctx, "r1")
	if err != nil || len(tr) != 3 || tr[0].To != runner.Starting || tr[2].To != runner.Running {
		t.Fatalf("%+v %v", tr, err)
	}
}

func TestListAndPruneRunners(t *testing.T) {
	t.Parallel()

	s, _ := open(t)
	ctx := context.Background()

	for i, st := range []runner.State{runner.Running, runner.Finished, runner.Cleaning, runner.Pending} {
		id := string(rune('a' + i))
		if err := s.PutRunner(ctx, &runner.Instance{ID: id, State: st, CreatedAt: t0.Add(time.Duration(i) * time.Second), UpdatedAt: t0, StateSince: t0}); err != nil {
			t.Fatal(err)
		}
	}

	if err := s.AddTransition(ctx, Transition{RunnerID: "b", From: runner.Cleaning, To: runner.Finished, At: t0}); err != nil {
		t.Fatal(err)
	}

	all, _ := s.ListRunners(ctx, false)
	active, _ := s.ListRunners(ctx, true)

	if len(all) != 4 || len(active) != 2 || active[0].ID != "a" || active[1].ID != "c" {
		t.Fatalf("all=%d active=%v", len(all), active)
	}

	n, err := s.PruneFinished(ctx, t0.Add(time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("pruned %d %v", n, err)
	}

	if tr, _ := s.ListTransitions(ctx, "b"); len(tr) != 0 {
		t.Fatal("transitions of pruned runner must be deleted")
	}
}

func TestReservationsPersist(t *testing.T) {
	t.Parallel()

	s, _ := open(t)
	ctx := context.Background()

	spec := resources.Spec{CPU: resources.Cores(2), Memory: 4 * resources.GiB, Disk: 20 * resources.GiB}
	res := resources.Reservation{ID: "x", Owner: "r1", PoolID: "p", Spec: spec, State: resources.Held, Expires: t0.Add(time.Minute)}

	if err := s.SaveReservation(ctx, "n1", res); err != nil {
		t.Fatal(err)
	}

	if err := s.SaveReservation(ctx, "n2", resources.Reservation{ID: "y", Spec: spec, State: resources.Active}); err != nil {
		t.Fatal(err)
	}

	// Confirm by re-saving.
	res.State, res.Expires = resources.Active, time.Time{}
	if err := s.SaveReservation(ctx, "n1", res); err != nil {
		t.Fatal(err)
	}

	got, err := s.ListReservations(ctx, "n1")
	if err != nil || len(got["n1"]) != 1 || got["n1"][0].State != resources.Active || got["n1"][0].Spec != spec || !got["n1"][0].Expires.IsZero() {
		t.Fatalf("%+v %v", got, err)
	}

	all, _ := s.ListReservations(ctx, "")
	if len(all) != 2 {
		t.Fatalf("%+v", all)
	}

	_ = s.DeleteReservation(ctx, "x")
	_ = s.DeleteReservation(ctx, "x") // idempotent

	if got, _ := s.ListReservations(ctx, "n1"); len(got) != 0 {
		t.Fatalf("%+v", got)
	}
}

func TestScaleSetsNodesAndAttempts(t *testing.T) {
	t.Parallel()

	s, _ := open(t)
	ctx := context.Background()

	for i := range 2 { // second Put must update, not duplicate
		if err := s.PutScaleSet(ctx, ScaleSet{PoolID: "p", ScaleSetID: 5 + i, Name: "bm", Labels: []string{"bm"}, GitHubURL: "https://github.com/o/r", UpdatedAt: t0}); err != nil {
			t.Fatal(err)
		}
	}

	ss, _ := s.ListScaleSets(ctx)
	if len(ss) != 1 || ss[0].ScaleSetID != 6 || ss[0].Labels[0] != "bm" {
		t.Fatalf("%+v", ss)
	}

	n := Node{ID: "n1", Name: "mini", OS: "darwin", Arch: "arm64", Executors: []string{"native"}, Labels: map[string]string{"a": "b"},
		Capacity: resources.Spec{CPU: 8000, Memory: 8 * resources.GiB, Disk: 100 * resources.GiB}, MaxRunners: 2, CertFP: "fp1", EnrolledAt: t0, LastSeen: t0}
	if err := s.PutNode(ctx, n); err != nil {
		t.Fatal(err)
	}

	// Heartbeat update without cert must keep the stored fingerprint.
	n.CertFP, n.LastSeen = "", t0.Add(time.Minute)
	if err := s.PutNode(ctx, n); err != nil {
		t.Fatal(err)
	}

	got, err := s.GetNode(ctx, "n1")
	if err != nil || got.CertFP != "fp1" || got.Labels["a"] != "b" || got.Capacity.Memory != 8*resources.GiB || !got.LastSeen.Equal(t0.Add(time.Minute)) {
		t.Fatalf("%+v %v", got, err)
	}

	if err := s.SetDraining(ctx, "n1", true); err != nil {
		t.Fatal(err)
	}

	if got, _ = s.GetNode(ctx, "n1"); !got.Draining {
		t.Fatal("draining not stored")
	}

	// A later registration (reconnect, re-enrollment) must not undo the drain.
	if err := s.PutNode(ctx, n); err != nil {
		t.Fatal(err)
	}

	if got, _ = s.GetNode(ctx, "n1"); !got.Draining {
		t.Fatal("a node registration cleared the stored drain flag")
	}

	if err := s.SetDraining(ctx, "ghost", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v", err)
	}

	if _, err := s.GetNode(ctx, "ghost"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v", err)
	}

	if nodes, _ := s.ListNodes(ctx); len(nodes) != 1 {
		t.Fatalf("%v", nodes)
	}

	// Attempts feed the failure-circuit-breaker.
	for i, ok := range []bool{false, false, true, false} {
		id := string(rune('a' + i))
		at := t0.Add(time.Duration(i) * time.Minute)

		if err := s.StartAttempt(ctx, Attempt{ID: id, RunnerID: "r", PoolID: "p", NodeID: "n1", StartedAt: at}); err != nil {
			t.Fatal(err)
		}

		if err := s.FinishAttempt(ctx, id, at.Add(time.Second), ok, "e"); err != nil {
			t.Fatal(err)
		}
	}

	// An unfinished attempt is not counted as a failure.
	_ = s.StartAttempt(ctx, Attempt{ID: "pending", RunnerID: "r", PoolID: "p", NodeID: "n1", StartedAt: t0.Add(time.Hour)})

	if c, _ := s.RecentFailures(ctx, "p", "n1", t0); c != 3 {
		t.Fatalf("failures=%d want 3", c)
	}

	if c, _ := s.RecentFailures(ctx, "p", "n1", t0.Add(150*time.Second)); c != 1 {
		t.Fatalf("windowed failures=%d want 1", c)
	}

	if c, _ := s.RecentFailures(ctx, "p", "other", t0); c != 0 {
		t.Fatal("failures are per node")
	}

	if a, _ := s.RecentAttempts(ctx, 10, true); len(a) != 3 || a[0].ID != "d" {
		t.Fatalf("%+v", a)
	}

	if a, _ := s.RecentAttempts(ctx, 2, false); len(a) != 2 {
		t.Fatalf("%+v", a)
	}
}

func TestEnrollmentTokenLifecycle(t *testing.T) {
	t.Parallel()

	s, _ := open(t)
	ctx := context.Background()
	h := HashToken("secret-1")

	if h == "secret-1" || len(h) != 64 {
		t.Fatal("token must be stored hashed")
	}

	if err := s.CreateToken(ctx, h, t0, t0.Add(time.Hour), "mac"); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		hash string
		at   time.Time
		want error
	}{
		{"unknown", HashToken("nope"), t0, ErrTokenInvalid},
		{"expired", h, t0.Add(2 * time.Hour), ErrTokenExpired},
		{"ok", h, t0.Add(time.Minute), nil},
		{"replay", h, t0.Add(2 * time.Minute), ErrTokenUsed},
	}

	for _, tt := range tests {
		if err := s.ConsumeToken(ctx, tt.hash, tt.at); !errors.Is(err, tt.want) {
			t.Errorf("%s: got %v want %v", tt.name, err, tt.want)
		}
	}

	h2 := HashToken("secret-2")
	_ = s.CreateToken(ctx, h2, t0, t0.Add(time.Hour), "")

	if err := s.RevokeToken(ctx, h2); err != nil {
		t.Fatal(err)
	}

	if err := s.ConsumeToken(ctx, h2, t0); !errors.Is(err, ErrTokenRevoked) {
		t.Fatalf("got %v", err)
	}

	if err := s.RevokeToken(ctx, HashToken("ghost")); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("got %v", err)
	}
}

// Many concurrent redemptions: exactly one may win (single-use guarantee).
func TestTokenSingleUseUnderRace(t *testing.T) {
	t.Parallel()

	s, _ := open(t)
	ctx := context.Background()
	h := HashToken("race")

	if err := s.CreateToken(ctx, h, t0, t0.Add(time.Hour), ""); err != nil {
		t.Fatal(err)
	}

	var wins atomic.Int32

	var wg sync.WaitGroup

	for range 40 {
		wg.Add(1)

		go func() {
			defer wg.Done()

			if s.ConsumeToken(ctx, h, t0.Add(time.Second)) == nil {
				wins.Add(1)
			}
		}()
	}

	wg.Wait()

	if wins.Load() != 1 {
		t.Fatalf("token redeemed %d times, want exactly 1", wins.Load())
	}
}
