package github

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
	"github.com/google/uuid"

	"github.com/euskadi31/baremetal/internal/backoff"
)

type fakeAPI struct {
	mu        sync.Mutex
	sets      map[string]*scaleset.RunnerScaleSet
	nextID    int
	creates   int
	updates   int
	groupErr  error
	jitErr    error
	removed   []int64
	removeErr error
	runners   map[string]*scaleset.RunnerReference
}

func newFakeAPI() *fakeAPI {
	return &fakeAPI{sets: map[string]*scaleset.RunnerScaleSet{}, nextID: 10, runners: map[string]*scaleset.RunnerReference{}}
}

func (f *fakeAPI) GetRunnerGroupByName(_ context.Context, name string) (*scaleset.RunnerGroup, error) {
	if f.groupErr != nil {
		return nil, f.groupErr
	}

	return &scaleset.RunnerGroup{ID: 7, Name: name}, nil
}

func (f *fakeAPI) GetRunnerScaleSet(_ context.Context, _ int, name string) (*scaleset.RunnerScaleSet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.sets[name], nil
}

func (f *fakeAPI) CreateRunnerScaleSet(_ context.Context, rs *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.creates++
	f.nextID++
	c := *rs
	c.ID = f.nextID
	f.sets[rs.Name] = &c

	return &c, nil
}

func (f *fakeAPI) UpdateRunnerScaleSet(_ context.Context, id int, rs *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.updates++
	c := *rs
	c.ID = id
	f.sets[rs.Name] = &c

	return &c, nil
}

func (f *fakeAPI) DeleteRunnerScaleSet(context.Context, int) error { return nil }

func (f *fakeAPI) GenerateJitRunnerConfig(_ context.Context, s *scaleset.RunnerScaleSetJitRunnerSetting, _ int) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
	if f.jitErr != nil {
		return nil, f.jitErr
	}

	return &scaleset.RunnerScaleSetJitRunnerConfig{Runner: &scaleset.RunnerReference{ID: 99, Name: s.Name}, EncodedJITConfig: "ENCODED"}, nil
}

func (f *fakeAPI) GetRunnerByName(_ context.Context, name string) (*scaleset.RunnerReference, error) {
	return f.runners[name], nil
}

func (f *fakeAPI) RemoveRunner(_ context.Context, id int64) error {
	f.removed = append(f.removed, id)

	return f.removeErr
}

func (f *fakeAPI) SetSystemInfo(scaleset.SystemInfo) {}

func newClient(api scaleAPI, group string) *Client {
	return &Client{api: api, runnerGroup: group, log: discard()}
}

func TestEnsureScaleSetIdempotent(t *testing.T) {
	t.Parallel()

	api := newFakeAPI()
	c := newClient(api, "default")

	a, err := c.EnsureScaleSet(context.Background(), "baremetal-linux", nil)
	if err != nil || a.ID == 0 || len(a.Labels) != 1 || a.Labels[0] != "baremetal-linux" {
		t.Fatalf("%+v %v", a, err)
	}

	b, err := c.EnsureScaleSet(context.Background(), "baremetal-linux", []string{"baremetal-linux"})
	if err != nil || b.ID != a.ID {
		t.Fatalf("second call must reuse: %+v %v", b, err)
	}

	if api.creates != 1 || api.updates != 0 {
		t.Fatalf("creates=%d updates=%d", api.creates, api.updates)
	}

	// Changed labels reconcile via update rather than creating a duplicate.
	d, err := c.EnsureScaleSet(context.Background(), "baremetal-linux", []string{"baremetal-linux", "gpu"})
	if err != nil || d.ID != a.ID || len(d.Labels) != 2 || api.updates != 1 || api.creates != 1 {
		t.Fatalf("%+v creates=%d updates=%d %v", d, api.creates, api.updates, err)
	}
}

func TestEnsureScaleSetCustomGroupAndErrors(t *testing.T) {
	t.Parallel()

	api := newFakeAPI()
	if _, err := newClient(api, "ci").EnsureScaleSet(context.Background(), "x", nil); err != nil {
		t.Fatal(err)
	}

	api.groupErr = scaleset.UnauthorizedError
	if _, err := newClient(api, "ci").EnsureScaleSet(context.Background(), "x", nil); !errors.Is(err, ErrAuth) {
		t.Fatalf("want ErrAuth, got %v", err)
	}
}

func TestNewJIT(t *testing.T) {
	t.Parallel()

	api := newFakeAPI()
	c := newClient(api, "default")

	j, err := c.NewJIT(context.Background(), 5, "runner-1")
	if err != nil || j.RunnerID != 99 || j.RunnerName != "runner-1" || j.Config.Reveal() != "ENCODED" {
		t.Fatalf("%+v %v", j, err)
	}

	if s := fmt.Sprintf("%v %+v %#v", j.Config, j, j); contains(s, "ENCODED") {
		t.Fatalf("JIT config leaked through formatting: %s", s)
	}

	api.jitErr = scaleset.UnauthorizedError
	if _, err := c.NewJIT(context.Background(), 5, "r"); !errors.Is(err, ErrAuth) {
		t.Fatalf("got %v", err)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}

	return false
}

func TestRemoveRunnerToleratesMissing(t *testing.T) {
	t.Parallel()

	api := newFakeAPI()
	c := newClient(api, "default")

	api.removeErr = scaleset.NotFoundError
	if err := c.RemoveRunner(context.Background(), 1); err != nil {
		t.Fatalf("already-removed runner must not be an error: %v", err)
	}

	api.removeErr = errors.New("boom")
	if err := c.RemoveRunner(context.Background(), 1); err == nil {
		t.Fatal("real errors must propagate")
	}

	api.runners["a"] = &scaleset.RunnerReference{ID: 4, Name: "a"}

	if r, _ := c.RunnerByName(context.Background(), "a"); r == nil || r.ID != 4 {
		t.Fatalf("%+v", r)
	}

	if r, _ := c.RunnerByName(context.Background(), "zzz"); r != nil {
		t.Fatal("unknown runner must be nil")
	}
}

func TestNewValidation(t *testing.T) {
	t.Parallel()

	if _, err := New(Config{URL: "https://github.com/o/r"}); !errors.Is(err, ErrAuth) {
		t.Fatalf("no creds: %v", err)
	}

	if _, err := New(Config{URL: "https://github.com/o/r", Token: "x", App: &AppAuth{}}); err == nil {
		t.Fatal("both creds must be rejected")
	}

	if _, err := New(Config{URL: "https://github.com/", Token: "x"}); err == nil {
		t.Fatal("bad url must be rejected")
	}

	c, err := New(Config{URL: "https://github.com/o/r", Token: "tok", RunnerGroup: "g"})
	if err != nil || c == nil {
		t.Fatalf("%v", err)
	}

	c.SetScaleSetID(3)
}

// ---- listener ----

type fakeSession struct {
	mu       sync.Mutex
	messages []*scaleset.RunnerScaleSetMessage // returned in order; then blocks
	acquired [][]int64
	deleted  []int
	maxSeen  []int
	closed   atomic.Bool
	failGet  error
	stats    *scaleset.RunnerScaleSetStatistic
	block    chan struct{}
}

func (f *fakeSession) GetMessage(ctx context.Context, _ int, maxCap int) (*scaleset.RunnerScaleSetMessage, error) {
	f.mu.Lock()
	f.maxSeen = append(f.maxSeen, maxCap)

	if f.failGet != nil {
		err := f.failGet
		f.failGet = nil
		f.mu.Unlock()

		return nil, err
	}

	if len(f.messages) > 0 {
		m := f.messages[0]
		f.messages = f.messages[1:]
		f.mu.Unlock()

		return m, nil
	}

	f.mu.Unlock()

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-f.block:
		return nil, nil
	}
}

func (f *fakeSession) DeleteMessage(_ context.Context, id int) error {
	f.mu.Lock()
	f.deleted = append(f.deleted, id)
	f.mu.Unlock()

	return nil
}

func (f *fakeSession) AcquireJobs(_ context.Context, ids []int64) ([]int64, error) {
	f.mu.Lock()
	f.acquired = append(f.acquired, ids)
	f.mu.Unlock()

	return ids, nil
}

func (f *fakeSession) Session() scaleset.RunnerScaleSetSession {
	return scaleset.RunnerScaleSetSession{SessionID: uuid.New(), Statistics: f.stats}
}

func (f *fakeSession) Close(context.Context) error { f.closed.Store(true); return nil }

var _ listener.Client = (*fakeSession)(nil)

type fakeOpener struct {
	mu       sync.Mutex
	sessions []*fakeSession
	opens    int
	openErr  []error
}

func (o *fakeOpener) open(context.Context, int, string) (sessionClient, error) {
	o.mu.Lock()
	defer o.mu.Unlock()

	o.opens++

	if len(o.openErr) > 0 {
		err := o.openErr[0]
		o.openErr = o.openErr[1:]

		if err != nil {
			return nil, err
		}
	}

	s := o.sessions[0]
	if len(o.sessions) > 1 {
		o.sessions = o.sessions[1:]
	}

	return s, nil
}

type recorder struct {
	mu   sync.Mutex
	msgs []Message
	err  error // returned once
	got  chan Message
}

func newRecorder() *recorder { return &recorder{got: make(chan Message, 64)} }

func (r *recorder) Handle(_ context.Context, m Message) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.err != nil {
		err := r.err
		r.err = nil

		return err
	}

	r.msgs = append(r.msgs, m)

	// Non-blocking: once the fake's long poll is released it returns "no
	// message" in a tight loop, which must not wedge the handler.
	select {
	case r.got <- m:
	default:
	}

	return nil
}

func (r *recorder) next(t *testing.T) Message {
	t.Helper()

	select {
	case m := <-r.got:
		return m
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for handler")
	}

	return Message{}
}

func noSleep(context.Context, time.Duration) error { return nil }

func TestListenerDeliversAcquiresAndAcks(t *testing.T) {
	t.Parallel()

	sess := &fakeSession{
		block: make(chan struct{}),
		stats: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 2},
		messages: []*scaleset.RunnerScaleSetMessage{{
			MessageID:            1,
			Statistics:           &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 5, TotalRunningJobs: 1},
			JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 11}}, {JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 12}}},
			JobStartedMessages:   []*scaleset.JobStarted{{RunnerName: "r1", JobMessageBase: scaleset.JobMessageBase{OwnerName: "o", RepositoryName: "r"}}},
			JobCompletedMessages: []*scaleset.JobCompleted{{RunnerName: "r0", Result: "succeeded"}},
		}},
	}

	l := newListener(ListenConfig{ScaleSetID: 3, Owner: "me", MaxRunners: 4, Sleep: noSleep}, &fakeOpener{sessions: []*fakeSession{sess}}, discard())
	rec := newRecorder()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)

	go func() { done <- l.Run(ctx, rec) }()

	initial := rec.next(t)
	if !initial.Initial || initial.Stats.TotalAssignedJobs != 2 {
		t.Fatalf("initial message wrong: %+v", initial)
	}

	m := rec.next(t)
	if m.Stats.TotalAssignedJobs != 5 || len(m.Started) != 1 || m.Started[0].RunnerName != "r1" || m.Started[0].Repository != "o/r" || len(m.Completed) != 1 || m.Completed[0].Result != "succeeded" {
		t.Fatalf("message wrong: %+v", m)
	}

	// Long-poll timeout replays the last statistics so the controller keeps converging.
	close(sess.block)

	idle := rec.next(t)
	if !idle.Idle || idle.Stats.TotalAssignedJobs != 5 {
		t.Fatalf("idle replay wrong: %+v", idle)
	}

	cancel()

	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}

	sess.mu.Lock()
	defer sess.mu.Unlock()

	if len(sess.acquired) != 1 || len(sess.acquired[0]) != 2 {
		t.Fatalf("both available jobs must be acquired: %v", sess.acquired)
	}

	if len(sess.deleted) == 0 || sess.deleted[0] != 1 {
		t.Fatalf("message must be acked after handling: %v", sess.deleted)
	}

	if !sess.closed.Load() {
		t.Fatal("session must be closed on shutdown")
	}
}

func TestListenerHandlerErrorRedelivers(t *testing.T) {
	t.Parallel()

	msg := func() *scaleset.RunnerScaleSetMessage {
		return &scaleset.RunnerScaleSetMessage{MessageID: 1, Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}}
	}

	// Two sessions: the first fails on its message, the second redelivers it.
	s1 := &fakeSession{block: make(chan struct{}), stats: &scaleset.RunnerScaleSetStatistic{}, messages: []*scaleset.RunnerScaleSetMessage{msg()}}
	s2 := &fakeSession{block: make(chan struct{}), stats: &scaleset.RunnerScaleSetStatistic{}, messages: []*scaleset.RunnerScaleSetMessage{msg()}}

	rec := newRecorder()
	rec.err = nil

	h := &failOnce{inner: rec, failAt: 2} // fail the 2nd call: first is the initial stats message

	var states []error

	var stMu sync.Mutex

	l := newListener(ListenConfig{
		ScaleSetID: 1, Sleep: noSleep, Backoff: backoff.Policy{Base: time.Millisecond},
		OnState: func(err error) { stMu.Lock(); states = append(states, err); stMu.Unlock() },
	}, &fakeOpener{sessions: []*fakeSession{s1, s2}}, discard())

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)

	go func() { done <- l.Run(ctx, h) }()

	// initial(s1) ok; msg fails (not acked); reconnect; initial(s2); msg again ok.
	var assigned int

	for range 3 {
		m := rec.next(t)
		assigned += m.Stats.TotalAssignedJobs
	}

	cancel()
	<-done //nolint:errcheck // shutdown result is not under test here

	s1.mu.Lock()
	if len(s1.deleted) != 0 {
		t.Fatalf("failed message must NOT be acked: %v", s1.deleted)
	}
	s1.mu.Unlock()

	s2.mu.Lock()
	if len(s2.deleted) != 1 {
		t.Fatalf("redelivered message must be acked once: %v", s2.deleted)
	}
	s2.mu.Unlock()

	stMu.Lock()
	defer stMu.Unlock()

	var sawErr bool

	for _, e := range states {
		if e != nil {
			sawErr = true
		}
	}

	if !sawErr {
		t.Fatal("OnState should have reported the failure")
	}
}

type failOnce struct {
	inner  Handler
	n      int
	failAt int
}

func (f *failOnce) Handle(ctx context.Context, m Message) error {
	f.n++
	if f.n == f.failAt {
		return errors.New("transient handler failure")
	}

	return f.inner.Handle(ctx, m)
}

func TestListenerReconnectsAfterOpenAndPollFailures(t *testing.T) {
	t.Parallel()

	sess := &fakeSession{block: make(chan struct{}), stats: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 3}, failGet: errors.New("network down")}
	opener := &fakeOpener{sessions: []*fakeSession{sess}, openErr: []error{errors.New("503"), scaleset.UnauthorizedError, nil}}

	var sleeps []time.Duration

	var mu sync.Mutex

	l := newListener(ListenConfig{
		ScaleSetID: 1, Backoff: backoff.Policy{Base: time.Second, Max: 8 * time.Second, Factor: 2},
		Sleep: func(_ context.Context, d time.Duration) error {
			mu.Lock()
			sleeps = append(sleeps, d)
			mu.Unlock()
			return nil
		},
	}, opener, discard())

	rec := newRecorder()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)

	go func() { done <- l.Run(ctx, rec) }()

	// 2 open failures, then a session whose first poll fails, then success.
	m := rec.next(t)
	if !m.Initial {
		t.Fatalf("expected initial message after reconnect, got %+v", m)
	}

	cancel()
	<-done //nolint:errcheck // shutdown result is not under test here

	mu.Lock()
	defer mu.Unlock()

	if len(sleeps) < 2 || sleeps[0] != time.Second || sleeps[1] != 2*time.Second {
		t.Fatalf("backoff must grow exponentially: %v", sleeps)
	}
}

func TestListenerSetMaxRunnersPropagates(t *testing.T) {
	t.Parallel()

	sess := &fakeSession{block: make(chan struct{}), stats: &scaleset.RunnerScaleSetStatistic{}}
	l := newListener(ListenConfig{ScaleSetID: 1, MaxRunners: 2, Sleep: noSleep}, &fakeOpener{sessions: []*fakeSession{sess}}, discard())

	l.SetMaxRunners(-5) // clamps to 0 rather than going negative
	l.SetMaxRunners(6)

	rec := newRecorder()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)

	go func() { done <- l.Run(ctx, rec) }()

	rec.next(t) // initial

	// Wait until the listener has polled with the updated capacity.
	deadline := time.Now().Add(10 * time.Second)

	for time.Now().Before(deadline) {
		sess.mu.Lock()
		n := len(sess.maxSeen)
		sess.mu.Unlock()

		if n > 0 {
			break
		}

		time.Sleep(5 * time.Millisecond)
	}

	l.SetMaxRunners(1) // live update while polling

	cancel()
	<-done //nolint:errcheck // shutdown result is not under test here

	sess.mu.Lock()
	defer sess.mu.Unlock()

	if len(sess.maxSeen) == 0 || sess.maxSeen[0] != 6 {
		t.Fatalf("poll should use updated capacity 6, saw %v", sess.maxSeen)
	}
}

func TestListenerStopsWhileBackingOff(t *testing.T) {
	t.Parallel()

	opener := &fakeOpener{sessions: []*fakeSession{{}}, openErr: []error{errors.New("down"), errors.New("down"), errors.New("down")}}
	l := newListener(ListenConfig{ScaleSetID: 1, Backoff: backoff.Policy{Base: time.Hour}}, opener, discard())

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)

	go func() { done <- l.Run(ctx, newRecorder()) }()

	// Let it fail once and enter the hour-long backoff, then cancel.
	for {
		opener.mu.Lock()
		n := opener.opens
		opener.mu.Unlock()

		if n >= 1 {
			break
		}

		time.Sleep(time.Millisecond)
	}

	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not stop on cancellation during backoff")
	}
}

func TestClassify(t *testing.T) {
	t.Parallel()

	if classify(nil) != nil {
		t.Fatal("nil")
	}

	if !errors.Is(classify(fmt.Errorf("x: %w", scaleset.UnauthorizedError)), ErrAuth) {
		t.Fatal("auth")
	}

	if !errors.Is(classify(scaleset.NotFoundError), ErrNotFound) {
		t.Fatal("notfound")
	}

	plain := errors.New("plain")
	if !errors.Is(classify(plain), plain) || classify(plain).Error() != plain.Error() {
		t.Fatal("unrelated errors pass through")
	}
}

func TestCheck(t *testing.T) {
	t.Parallel()

	api := newFakeAPI()
	c := newClient(api, "default")

	if err := c.Check(context.Background(), []string{"a", "b"}); err != nil {
		t.Fatal(err)
	}

	if err := c.Check(context.Background(), nil); err != nil {
		t.Fatal(err)
	}

	if api.creates != 0 {
		t.Fatal("Check must never create anything")
	}

	api.groupErr = scaleset.UnauthorizedError
	if err := newClient(api, "ci").Check(context.Background(), nil); !errors.Is(err, ErrAuth) {
		t.Fatalf("got %v", err)
	}
}
