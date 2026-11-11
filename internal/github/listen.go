package github

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"

	"github.com/euskadi31/baremetal/internal/backoff"
)

// Stats are the scale set statistics from GitHub. TotalAssignedJobs is the
// authoritative demand signal; Baremetal never derives queue size from
// individual job messages.
type Stats struct {
	TotalAvailableJobs     int
	TotalAcquiredJobs      int
	TotalAssignedJobs      int
	TotalRunningJobs       int
	TotalRegisteredRunners int
	TotalBusyRunners       int
	TotalIdleRunners       int
}

// JobEvent describes a job lifecycle message, used for diagnostics and to mark
// runners busy/done. It is not used for scaling.
type JobEvent struct {
	RunnerName string
	RunnerID   int
	Repository string
	Workflow   string
	JobID      string
	Result     string // completed jobs only
}

// Message is what the controller sees for each poll.
type Message struct {
	// Initial is the synthetic message delivered once per session with the
	// session statistics.
	Initial bool
	// Idle is true for a poll that returned nothing (long-poll timeout). Stats
	// then carries the last known statistics so the controller can keep
	// converging.
	Idle      bool
	Stats     Stats
	Started   []JobEvent
	Completed []JobEvent
}

// Handler consumes messages. Returning an error stops the session without
// acknowledging the message, so it will be redelivered: handlers must be
// idempotent. Handle is never called concurrently.
type Handler interface {
	Handle(ctx context.Context, msg Message) error
}

// sessionClient is the listener-facing surface of a message session.
type sessionClient interface {
	listener.Client
	Close(ctx context.Context) error
}

type sessionOpener interface {
	open(ctx context.Context, scaleSetID int, owner string) (sessionClient, error)
}

type sdkSessions struct {
	client *scaleset.Client
	opts   []scaleset.HTTPOption
	log    *slog.Logger
}

func (s *sdkSessions) open(ctx context.Context, id int, owner string) (sessionClient, error) {
	return s.client.MessageSessionClient(ctx, id, owner, s.opts...)
}

// ListenConfig configures Listen.
type ListenConfig struct {
	ScaleSetID int
	// Owner identifies this controller in the message session.
	Owner string
	// MaxRunners is the initial advertised capacity; update it with
	// Listener.SetMaxRunners as the fleet changes.
	MaxRunners int
	Backoff    backoff.Policy
	// OnState reports connection state changes (nil error = connected).
	OnState func(err error)
	// Sleep waits between reconnect attempts; defaults to a context-aware timer.
	Sleep func(ctx context.Context, d time.Duration) error
}

// Listener runs the GitHub message loop with automatic reconnect.
type Listener struct {
	cfg      ListenConfig
	sessions sessionOpener
	log      *slog.Logger

	max     atomic.Int64
	current atomic.Pointer[listener.Listener]
}

// NewListener creates a Listener for the scale set.
func (c *Client) NewListener(cfg ListenConfig) *Listener {
	return newListener(cfg, c.sessions, c.log)
}

func newListener(cfg ListenConfig, s sessionOpener, log *slog.Logger) *Listener {
	if cfg.Sleep == nil {
		cfg.Sleep = sleepCtx
	}

	if cfg.Backoff.Base == 0 {
		cfg.Backoff = backoff.Default()
	}

	l := &Listener{cfg: cfg, sessions: s, log: log}
	l.max.Store(int64(cfg.MaxRunners))

	return l
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// SetMaxRunners updates the capacity advertised to GitHub. Safe to call
// concurrently with Run; takes effect on the next poll.
func (l *Listener) SetMaxRunners(n int) {
	n = max(n, 0)
	l.max.Store(int64(n))

	if cur := l.current.Load(); cur != nil {
		cur.SetMaxRunners(n)
	}
}

// Run processes messages until ctx is cancelled. Session or poll failures
// trigger a reconnect with exponential backoff and jitter; the handler's
// errors do too, because the message is then redelivered by GitHub. Run
// returns only when ctx ends.
func (l *Listener) Run(ctx context.Context, h Handler) error {
	attempt := 0

	for {
		progressed, err := l.runSession(ctx, h)
		if ctx.Err() != nil {
			return ctx.Err()
		}

		if progressed {
			attempt = 0 // we were healthy for a while; restart the backoff ramp
		}

		if l.cfg.OnState != nil {
			l.cfg.OnState(err)
		}

		delay := l.cfg.Backoff.Delay(attempt)
		attempt++

		l.log.Warn("github session ended; reconnecting", "error", err, "retry_in", delay, "attempt", attempt)

		if serr := l.cfg.Sleep(ctx, delay); serr != nil {
			return serr
		}
	}
}

// runSession opens a session and polls until failure. progressed reports
// whether at least one message round-trip succeeded.
func (l *Listener) runSession(ctx context.Context, h Handler) (progressed bool, err error) {
	sess, err := l.sessions.open(ctx, l.cfg.ScaleSetID, l.cfg.Owner)
	if err != nil {
		return false, fmt.Errorf("open message session: %w", classify(err))
	}

	defer func() {
		// Close with a fresh context so the session is released on shutdown.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()

		if cerr := sess.Close(cctx); cerr != nil {
			l.log.Warn("close message session", "error", cerr)
		}
	}()

	ls, err := listener.New(sess, listener.Config{
		ScaleSetID: l.cfg.ScaleSetID, MaxRunners: int(l.max.Load()), Logger: l.log.WithGroup("listener"),
	})
	if err != nil {
		return false, err
	}

	l.current.Store(ls)
	defer l.current.Store(nil)

	// A SetMaxRunners racing with session setup must not be lost.
	ls.SetMaxRunners(int(l.max.Load()))

	if l.cfg.OnState != nil {
		l.cfg.OnState(nil)
	}

	sc := &scaler{sess: sess, h: h, onProgress: func() { progressed = true }}

	err = ls.Run(ctx, sc)
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) && ctx.Err() != nil {
		return progressed, ctx.Err()
	}

	return progressed, classify(err)
}

// scaler adapts the SDK's listener.Scaler to Handler: it acquires every
// available job, then forwards statistics and lifecycle events.
type scaler struct {
	sess       sessionClient
	h          Handler
	last       Stats
	haveLast   bool
	onProgress func()
}

func (s *scaler) Scale(ctx context.Context, m *scaleset.RunnerScaleSetMessage) error {
	if m == nil {
		// Long poll timed out. The SDK does not remember statistics, so replay ours.
		if !s.haveLast {
			return nil
		}

		err := s.h.Handle(ctx, Message{Idle: true, Stats: s.last})
		if err == nil {
			s.onProgress()
		}

		return err
	}

	// Acquire first so jobs are assigned as early as possible. If a later step
	// fails the message is redelivered; acquiring an acquired job is a no-op.
	if len(m.JobAvailableMessages) > 0 {
		ids := make([]int64, 0, len(m.JobAvailableMessages))
		for _, j := range m.JobAvailableMessages {
			ids = append(ids, j.RunnerRequestID)
		}

		if _, err := s.sess.AcquireJobs(ctx, ids); err != nil {
			return fmt.Errorf("acquire jobs: %w", err)
		}
	}

	msg := Message{Initial: m.MessageID == listener.InitialMessageID, Stats: s.last}

	if m.Statistics != nil {
		s.last, s.haveLast = toStats(m.Statistics), true
		msg.Stats = s.last
	}

	for _, j := range m.JobStartedMessages {
		msg.Started = append(msg.Started, JobEvent{RunnerName: j.RunnerName, RunnerID: j.RunnerID, Repository: j.OwnerName + "/" + j.RepositoryName, Workflow: j.JobWorkflowRef, JobID: j.JobID})
	}

	for _, j := range m.JobCompletedMessages {
		msg.Completed = append(msg.Completed, JobEvent{RunnerName: j.RunnerName, RunnerID: j.RunnerID, Repository: j.OwnerName + "/" + j.RepositoryName, Workflow: j.JobWorkflowRef, JobID: j.JobID, Result: j.Result})
	}

	if err := s.h.Handle(ctx, msg); err != nil {
		return err
	}

	s.onProgress()

	return nil
}

func toStats(s *scaleset.RunnerScaleSetStatistic) Stats {
	return Stats{
		TotalAvailableJobs: s.TotalAvailableJobs, TotalAcquiredJobs: s.TotalAcquiredJobs,
		TotalAssignedJobs: s.TotalAssignedJobs, TotalRunningJobs: s.TotalRunningJobs,
		TotalRegisteredRunners: s.TotalRegisteredRunners, TotalBusyRunners: s.TotalBusyRunners,
		TotalIdleRunners: s.TotalIdleRunners,
	}
}
