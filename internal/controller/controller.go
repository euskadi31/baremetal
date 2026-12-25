// Package controller is the brain of Baremetal. It owns the GitHub scale set
// sessions, turns GitHub's demand signal into runner capacity, places runners
// on nodes with the scheduler, tracks every runner through its lifecycle,
// persists state for crash recovery, and reconciles with what nodes actually
// report.
//
// Concurrency model: all in-memory state is guarded by one mutex (mu) that is
// held only for short, non-blocking critical sections: planning, reservation,
// state transitions and local SQLite writes. Network calls (GitHub, node
// commands) and process startup never happen under mu; they run in bounded
// goroutines that re-enter through the same small, idempotent state functions.
package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/euskadi31/baremetal/internal/backoff"
	"github.com/euskadi31/baremetal/internal/config"
	"github.com/euskadi31/baremetal/internal/fleet"
	"github.com/euskadi31/baremetal/internal/github"
	"github.com/euskadi31/baremetal/internal/resources"
	"github.com/euskadi31/baremetal/internal/runner"
	"github.com/euskadi31/baremetal/internal/scheduler"
	"github.com/euskadi31/baremetal/internal/storage"
)

// GitHub is the controller's consumer-owned view of the GitHub adapter.
type GitHub interface {
	EnsureScaleSet(ctx context.Context, name string, labels []string) (github.ScaleSet, error)
	NewJIT(ctx context.Context, scaleSetID int, runnerName string) (github.JIT, error)
	RemoveRunner(ctx context.Context, id int64) error
	NewListener(cfg github.ListenConfig) Listener
}

// FromClient adapts the GitHub adapter to the controller's GitHub interface.
func FromClient(c *github.Client) GitHub { return clientAdapter{c} }

type clientAdapter struct{ *github.Client }

func (a clientAdapter) NewListener(cfg github.ListenConfig) Listener {
	return a.Client.NewListener(cfg)
}

// Listener is the message loop for one scale set.
type Listener interface {
	Run(ctx context.Context, h github.Handler) error
	SetMaxRunners(n int)
}

// Target binds pools to one GitHub registration target and its client. Every
// pool of every target registers its own scale set, but all of them draw on the
// same nodes and the same per-node reservation ledgers, so several
// organizations can share one fleet without oversubscribing it.
type Target struct {
	// Name identifies the target; its pools get IDs "<name>/<pool>". The
	// single unnamed target keeps plain pool names as IDs.
	Name   string
	Target config.Target
	GitHub GitHub
	Pools  []config.Pool
}

// Config configures a Controller.
type Config struct {
	// Target and Pools describe a single target served by the GitHub passed
	// to New. They are ignored when Targets is set.
	Target config.Target
	Pools  []config.Pool
	// Targets lists several GitHub targets, each with its own client.
	Targets []Target

	Runner  config.RunnerConfig
	Version string

	Strategy scheduler.Strategy
	// ReservationTTL bounds how long a reservation may stay Held while the JIT
	// configuration is generated and the start command is delivered.
	ReservationTTL time.Duration
	// StartTimeout fails runners stuck before Ready (download hung, node wedged).
	StartTimeout time.Duration
	// MissingGrace is how long a runner may be absent from a node report before
	// it is considered lost (covers in-flight start commands).
	MissingGrace time.Duration
	// NodeLostAfter marks runners on a node Lost after it has been disconnected
	// this long.
	NodeLostAfter time.Duration
	// CompletionGrace bounds how long an exited runner's job is assumed to be
	// still counted in GitHub statistics.
	CompletionGrace  time.Duration
	HeartbeatTimeout time.Duration
	TickInterval     time.Duration
	MaxProvisioning  int
	// FailureBackoff controls the cool-down applied to a (pool,node) pair, or
	// to GitHub provisioning, after repeated failures.
	FailureBackoff backoff.Policy
	Backoff        backoff.Policy // GitHub session reconnects
}

func (c *Config) defaults() {
	setDur := func(d *time.Duration, v time.Duration) {
		if *d == 0 {
			*d = v
		}
	}

	setDur(&c.ReservationTTL, 2*time.Minute)
	setDur(&c.StartTimeout, c.Runner.RegistrationTimeout.Std())
	setDur(&c.StartTimeout, 2*time.Minute)
	setDur(&c.MissingGrace, 30*time.Second)
	setDur(&c.NodeLostAfter, 5*time.Minute)
	setDur(&c.CompletionGrace, 2*time.Minute)
	setDur(&c.HeartbeatTimeout, 45*time.Second)
	setDur(&c.TickInterval, 5*time.Second)

	if c.MaxProvisioning == 0 {
		c.MaxProvisioning = 4
	}

	if c.Strategy == "" {
		c.Strategy = scheduler.LeastLoaded
	}

	if c.FailureBackoff.Base == 0 {
		c.FailureBackoff = backoff.Policy{Base: 5 * time.Second, Max: 5 * time.Minute, Factor: 2, Jitter: 0.2}
	}
}

type nodeState struct {
	info           fleet.NodeInfo
	link           fleet.Link
	ledger         *resources.Ledger
	connected      bool
	lastSeen       time.Time
	disconnectedAt time.Time
	draining       bool
	// unfit holds the pools (by ID) a runner of which does not fit the node's
	// current capacity, to report only changes as reported capacity moves.
	unfit map[string]bool
}

func (n *nodeState) healthy(now time.Time, timeout time.Duration) bool {
	return n.connected && now.Sub(n.lastSeen) <= timeout
}

// poolState is one pool serving one target. cfg.Name holds the pool ID
// (config.PoolID); ssName is the configured pool name, which is also the scale
// set name and is the same for every target the pool serves.
type poolState struct {
	cfg        config.Pool
	ssName     string
	targetName string
	target     config.Target
	gh         GitHub
	sp         scheduler.Pool
	scaleSetID int
	listener   Listener
	stats      github.Stats
	haveStats  bool
	desired    int
	// capacity is the runner count last advertised to GitHub: what the
	// eligible nodes accept right now.
	capacity int
	// ghFail throttles provisioning when GitHub itself is failing.
	ghFail failState
	// connected/lastErr describe the GitHub session for status output.
	ghConnected bool
	ghLastErr   string
}

type failState struct {
	n     int
	until time.Time
}

type awaitingJob struct {
	pool string
	at   time.Time
}

type runnerState struct {
	inst         *runner.Instance
	ranJob       bool
	exited       bool
	completedMsg bool
	// stopRequested is set when the controller itself asks the node to stop
	// the runner (scale-down, start timeout). The state alone cannot tell: a
	// node report can move a runner that exited on its own to Stopping before
	// its exit event arrives.
	stopRequested bool
	exitedAt      time.Time
}

// Controller coordinates a fleet.
type Controller struct {
	cfg   Config
	store *storage.Store
	clock resources.Clock
	log   *slog.Logger

	mu       sync.Mutex
	nodes    map[string]*nodeState
	pools    map[string]*poolState
	runners  map[string]*runnerState // non-finished instances by ID
	nodeFail map[string]*failState   // key: pool + "\x00" + node
	// awaiting tracks jobs whose runner already exited but whose JobCompleted
	// message has not arrived yet; GitHub's statistics may still count them.
	awaiting map[string]awaitingJob // key: runner name
	started  time.Time

	provSem chan struct{}
	wg      sync.WaitGroup
	seq     func() string // ID generator, replaceable in tests

	runCtx context.Context //nolint:containedctx // lifetime of background work started by Run
}

// New creates a Controller. gh serves cfg.Target/cfg.Pools; it is unused when
// cfg.Targets is set, since each target carries its own client.
func New(cfg Config, store *storage.Store, gh GitHub, clock resources.Clock, log *slog.Logger) (*Controller, error) {
	cfg.defaults()

	if len(cfg.Targets) == 0 {
		cfg.Targets = []Target{{Target: cfg.Target, GitHub: gh, Pools: cfg.Pools}}
	}

	pools := map[string]*poolState{}

	for _, t := range cfg.Targets {
		for _, p := range t.Pools {
			id := config.PoolID(t.Name, p.Name)
			if _, dup := pools[id]; dup {
				return nil, fmt.Errorf("controller: duplicate pool %q", id)
			}

			if t.GitHub == nil {
				return nil, fmt.Errorf("controller: pool %q has no GitHub client", id)
			}

			ss := p.Name
			p.Name = id
			pools[id] = &poolState{cfg: p, ssName: ss, targetName: t.Name, target: t.Target, gh: t.GitHub, sp: schedulerPool(p)}
		}
	}

	if len(pools) == 0 {
		return nil, errors.New("controller: at least one pool is required")
	}

	if clock == nil {
		clock = resources.SystemClock()
	}

	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}

	c := &Controller{
		cfg: cfg, store: store, clock: clock, log: log,
		nodes: map[string]*nodeState{}, pools: pools, runners: map[string]*runnerState{},
		nodeFail: map[string]*failState{}, awaiting: map[string]awaitingJob{}, provSem: make(chan struct{}, cfg.MaxProvisioning), seq: newID,
	}

	return c, nil
}

func schedulerPool(p config.Pool) scheduler.Pool {
	return scheduler.Pool{
		ID: p.Name, OS: p.OS, Arch: p.Arch, Executor: p.Executor, Runner: p.Runner,
		MinIdle: p.MinIdle, Selector: p.NodeSelector,
	}
}

// Run restores state, registers scale sets and runs until ctx is cancelled.
// It returns after all background work has stopped. Runners already started
// are not killed: nodes keep supervising them.
func (c *Controller) Run(ctx context.Context) error {
	c.mu.Lock()
	c.runCtx = ctx
	c.started = c.clock.Now()
	c.mu.Unlock()

	if err := c.restore(ctx); err != nil {
		return fmt.Errorf("restore state: %w", err)
	}

	if err := c.registerScaleSets(ctx); err != nil {
		return err
	}

	for _, p := range c.poolList() {
		c.wg.Add(1)

		go func() {
			defer c.wg.Done()
			c.listen(ctx, p)
		}()
	}

	t := time.NewTicker(c.cfg.TickInterval)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			c.wg.Wait()

			return nil
		case <-t.C:
			c.Tick(ctx)
		}
	}
}

func (c *Controller) poolList() []*poolState {
	c.mu.Lock()
	defer c.mu.Unlock()

	out := make([]*poolState, 0, len(c.pools))
	for _, p := range c.pools {
		out = append(out, p)
	}

	return out
}

// registerScaleSets creates or reuses one scale set per pool (idempotent).
func (c *Controller) registerScaleSets(ctx context.Context) error {
	for _, p := range c.poolList() {
		ss, err := p.gh.EnsureScaleSet(ctx, p.ssName, p.cfg.Labels)
		if err != nil {
			return fmt.Errorf("pool %q (%s): %w", p.cfg.Name, p.target.URL, err)
		}

		if err := c.store.PutScaleSet(ctx, storage.ScaleSet{
			PoolID: p.cfg.Name, ScaleSetID: ss.ID, Name: ss.Name, Labels: ss.Labels, GitHubURL: p.target.URL, UpdatedAt: c.clock.Now(),
		}); err != nil {
			return fmt.Errorf("persist scale set: %w", err)
		}

		c.mu.Lock()
		p.scaleSetID = ss.ID
		c.mu.Unlock()

		c.log.Info("scale set ready", "pool", p.cfg.Name, "github", p.target.URL, "scale_set_id", ss.ID, "labels", ss.Labels)
	}

	return nil
}

// listen runs the GitHub message loop for a pool.
func (c *Controller) listen(ctx context.Context, p *poolState) {
	c.mu.Lock()
	l := p.gh.NewListener(github.ListenConfig{
		ScaleSetID: p.scaleSetID, Owner: ownerName(c.cfg.Version), MaxRunners: 0, Backoff: c.cfg.Backoff,
		OnState: func(err error) {
			c.mu.Lock()
			p.ghConnected = err == nil

			if err != nil {
				p.ghLastErr = err.Error()
			} else {
				p.ghLastErr = ""
			}
			c.mu.Unlock()
		},
	})
	p.listener = l
	c.mu.Unlock()

	// Advertise real capacity from the very first poll.
	c.reconcilePool(ctx, p)

	if err := l.Run(ctx, &poolHandler{c: c, p: p}); err != nil && !errors.Is(err, context.Canceled) {
		c.log.Error("github listener stopped", "pool", p.cfg.Name, "error", err)
	}
}

func ownerName(version string) string { return "baremetal-" + version }

// poolHandler feeds GitHub messages into the controller.
type poolHandler struct {
	c *Controller
	p *poolState
}

// Handle implements github.Handler. It never returns an error for scheduling
// problems: provisioning is asynchronous and retried by reconciliation, and
// returning an error would tear down the GitHub session.
func (h *poolHandler) Handle(ctx context.Context, m github.Message) error {
	h.c.onMessage(h.p, m)
	h.c.reconcilePool(ctx, h.p)

	return nil
}
