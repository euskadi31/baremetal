// Package github is the only place that imports the official
// github.com/actions/scaleset SDK (public preview, pinned in go.mod). Everything
// else in Baremetal talks to the small, SDK-independent API defined here, so an
// SDK upgrade only touches this package.
package github

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/actions/scaleset"

	"github.com/euskadi31/baremetal/internal/executor"
)

// Errors surfaced to callers.
var (
	// ErrAuth means GitHub rejected the credentials or they lack permissions.
	ErrAuth = errors.New("github authentication failed")
	// ErrNotFound means the requested object does not exist.
	ErrNotFound = errors.New("not found on github")
)

// AppAuth are GitHub App credentials.
type AppAuth struct {
	ClientID       string
	InstallationID int64
	PrivateKey     executor.Secret // PEM
}

// Config configures a Client. Exactly one of Token or App must be set.
type Config struct {
	// URL is the repository or organization registration URL.
	URL         string
	Token       executor.Secret
	App         *AppAuth
	RunnerGroup string
	// Version and Commit identify Baremetal in the SDK user agent.
	Version string
	Commit  string
	Logger  *slog.Logger
	// Options are extra SDK HTTP options (retry policy, custom HTTP client).
	Options []scaleset.HTTPOption
}

// ScaleSet is the subset of scale set data Baremetal uses.
type ScaleSet struct {
	ID     int
	Name   string
	Labels []string
}

// JIT is a just-in-time runner registration. The encoded configuration is a
// credential: it is wrapped in executor.Secret and must never be logged.
type JIT struct {
	RunnerID   int64
	RunnerName string
	Config     executor.Secret
}

// RunnerRef identifies a registered runner on GitHub.
type RunnerRef struct {
	ID   int64
	Name string
}

// scaleAPI is the subset of *scaleset.Client the adapter uses; the narrow
// interface lets tests substitute a fake without duplicating the SDK.
type scaleAPI interface {
	GetRunnerGroupByName(ctx context.Context, name string) (*scaleset.RunnerGroup, error)
	GetRunnerScaleSet(ctx context.Context, groupID int, name string) (*scaleset.RunnerScaleSet, error)
	CreateRunnerScaleSet(ctx context.Context, rs *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error)
	UpdateRunnerScaleSet(ctx context.Context, id int, rs *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error)
	DeleteRunnerScaleSet(ctx context.Context, id int) error
	GenerateJitRunnerConfig(ctx context.Context, s *scaleset.RunnerScaleSetJitRunnerSetting, scaleSetID int) (*scaleset.RunnerScaleSetJitRunnerConfig, error)
	GetRunnerByName(ctx context.Context, name string) (*scaleset.RunnerReference, error)
	RemoveRunner(ctx context.Context, id int64) error
	SetSystemInfo(info scaleset.SystemInfo)
}

// Client wraps the official scale set client.
type Client struct {
	api         scaleAPI
	raw         *scaleset.Client // nil in tests using a fake scaleAPI
	runnerGroup string
	log         *slog.Logger
	sessions    sessionOpener
}

// New creates a Client. It performs no network I/O.
func New(cfg Config) (*Client, error) {
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}

	info := scaleset.SystemInfo{System: "baremetal", Version: cfg.Version, CommitSHA: cfg.Commit, Subsystem: "controller"}
	opts := append([]scaleset.HTTPOption{scaleset.WithLogger(log.WithGroup("scaleset"))}, cfg.Options...)

	var (
		raw *scaleset.Client
		err error
	)

	switch {
	case cfg.App != nil && cfg.Token != "":
		return nil, errors.New("github: configure either a token or a GitHub App, not both")
	case cfg.App != nil:
		raw, err = scaleset.NewClientWithGitHubApp(scaleset.ClientWithGitHubAppConfig{
			GitHubConfigURL: cfg.URL,
			GitHubAppAuth: scaleset.GitHubAppAuth{
				ClientID: cfg.App.ClientID, InstallationID: cfg.App.InstallationID, PrivateKey: cfg.App.PrivateKey.Reveal(),
			},
			SystemInfo: info,
		}, opts...)
	case cfg.Token != "":
		raw, err = scaleset.NewClientWithPersonalAccessToken(scaleset.NewClientWithPersonalAccessTokenConfig{
			GitHubConfigURL: cfg.URL, PersonalAccessToken: cfg.Token.Reveal(), SystemInfo: info,
		}, opts...)
	default:
		return nil, fmt.Errorf("%w: no credentials configured", ErrAuth)
	}

	if err != nil {
		return nil, fmt.Errorf("create github client: %w", classify(err))
	}

	group := cfg.RunnerGroup
	if group == "" {
		group = scaleset.DefaultRunnerGroup
	}

	c := &Client{api: raw, raw: raw, runnerGroup: group, log: log}
	c.sessions = &sdkSessions{client: raw, opts: cfg.Options, log: log}

	return c, nil
}

// classify maps SDK errors to this package's sentinel errors while keeping the
// original in the chain.
func classify(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, scaleset.UnauthorizedError):
		return fmt.Errorf("%w: %w", ErrAuth, err)
	case errors.Is(err, scaleset.NotFoundError), errors.Is(err, scaleset.RunnerNotFoundError):
		return fmt.Errorf("%w: %w", ErrNotFound, err)
	}

	return err
}

func (c *Client) groupID(ctx context.Context) (int, error) {
	if c.runnerGroup == scaleset.DefaultRunnerGroup {
		return 1, nil // the default group always has ID 1
	}

	g, err := c.api.GetRunnerGroupByName(ctx, c.runnerGroup)
	if err != nil {
		return 0, fmt.Errorf("resolve runner group %q: %w", c.runnerGroup, classify(err))
	}

	return g.ID, nil
}

// EnsureScaleSet creates the scale set when missing, or reconciles its labels
// when it exists. The call is idempotent: repeated invocations never create
// duplicates because lookup is by (runner group, name).
func (c *Client) EnsureScaleSet(ctx context.Context, name string, labels []string) (ScaleSet, error) {
	if len(labels) == 0 {
		labels = []string{name}
	}

	gid, err := c.groupID(ctx)
	if err != nil {
		return ScaleSet{}, err
	}

	existing, err := c.api.GetRunnerScaleSet(ctx, gid, name)
	if err != nil {
		return ScaleSet{}, fmt.Errorf("look up scale set %q: %w", name, classify(err))
	}

	want := make([]scaleset.Label, 0, len(labels))
	for _, l := range labels {
		want = append(want, scaleset.Label{Name: l, Type: "System"})
	}

	if existing == nil {
		created, err := c.api.CreateRunnerScaleSet(ctx, &scaleset.RunnerScaleSet{
			Name: name, RunnerGroupID: gid, Labels: want,
			// Runner self-update is disabled: Baremetal pins and verifies the
			// distribution it launches.
			RunnerSetting: scaleset.RunnerSetting{DisableUpdate: true},
		})
		if err != nil {
			return ScaleSet{}, fmt.Errorf("create scale set %q: %w", name, classify(err))
		}

		c.log.Info("created scale set", "name", name, "id", created.ID)

		return toScaleSet(created), nil
	}

	if !sameLabels(existing.Labels, want) {
		upd := *existing
		upd.Labels = want

		updated, err := c.api.UpdateRunnerScaleSet(ctx, existing.ID, &upd)
		if err != nil {
			return ScaleSet{}, fmt.Errorf("update scale set %q: %w", name, classify(err))
		}

		c.log.Info("updated scale set labels", "name", name, "id", updated.ID)

		return toScaleSet(updated), nil
	}

	return toScaleSet(existing), nil
}

func toScaleSet(s *scaleset.RunnerScaleSet) ScaleSet {
	out := ScaleSet{ID: s.ID, Name: s.Name}
	for _, l := range s.Labels {
		out.Labels = append(out.Labels, l.Name)
	}

	return out
}

func sameLabels(have, want []scaleset.Label) bool {
	if len(have) != len(want) {
		return false
	}

	set := map[string]bool{}
	for _, l := range have {
		set[l.Name] = true
	}

	for _, l := range want {
		if !set[l.Name] {
			return false
		}
	}

	return true
}

// SetScaleSetID tags subsequent requests with the scale set ID in the SDK user agent.
func (c *Client) SetScaleSetID(id int) {
	c.api.SetSystemInfo(scaleset.SystemInfo{System: "baremetal", ScaleSetID: id, Subsystem: "controller"})
}

// DeleteScaleSet removes a scale set. Only used by explicit uninstall.
func (c *Client) DeleteScaleSet(ctx context.Context, id int) error {
	return classify(c.api.DeleteRunnerScaleSet(ctx, id))
}

// NewJIT generates a single-use JIT runner configuration. The runner it
// describes is ephemeral: it accepts exactly one job and then deregisters.
func (c *Client) NewJIT(ctx context.Context, scaleSetID int, runnerName string) (JIT, error) {
	cfg, err := c.api.GenerateJitRunnerConfig(ctx, &scaleset.RunnerScaleSetJitRunnerSetting{Name: runnerName}, scaleSetID)
	if err != nil {
		return JIT{}, fmt.Errorf("generate jit config for %q: %w", runnerName, classify(err))
	}

	if cfg == nil || cfg.Runner == nil || cfg.EncodedJITConfig == "" {
		return JIT{}, fmt.Errorf("generate jit config for %q: empty response", runnerName)
	}

	return JIT{RunnerID: int64(cfg.Runner.ID), RunnerName: cfg.Runner.Name, Config: executor.Secret(cfg.EncodedJITConfig)}, nil
}

// RunnerByName returns the registered runner with that name, or nil.
func (c *Client) RunnerByName(ctx context.Context, name string) (*RunnerRef, error) {
	r, err := c.api.GetRunnerByName(ctx, name)
	if err != nil {
		return nil, classify(err)
	}

	if r == nil {
		return nil, nil
	}

	return &RunnerRef{ID: int64(r.ID), Name: r.Name}, nil
}

// RemoveRunner deletes a runner registration. A runner that is already gone
// is not an error, so reconciliation can be retried safely.
func (c *Client) RemoveRunner(ctx context.Context, id int64) error {
	err := c.api.RemoveRunner(ctx, id)
	if err == nil || errors.Is(err, scaleset.RunnerNotFoundError) || errors.Is(err, scaleset.NotFoundError) {
		return nil
	}

	return classify(err)
}

// Check verifies the credentials and their permissions with read-only calls:
// it resolves the runner group and looks up each named scale set. It creates
// nothing, so it is safe for `doctor`.
func (c *Client) Check(ctx context.Context, scaleSetNames []string) error {
	gid, err := c.groupID(ctx)
	if err != nil {
		return err
	}

	for _, n := range scaleSetNames {
		if _, err := c.api.GetRunnerScaleSet(ctx, gid, n); err != nil {
			return fmt.Errorf("look up scale set %q: %w", n, classify(err))
		}
	}

	if len(scaleSetNames) == 0 {
		// Still exercise authentication.
		if _, err := c.api.GetRunnerScaleSet(ctx, gid, "baremetal-doctor-probe"); err != nil {
			return fmt.Errorf("authentication probe: %w", classify(err))
		}
	}

	return nil
}
