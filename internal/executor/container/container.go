// Package container runs the official GitHub runner inside an OCI container
// through the Docker (or Podman) command line. It provides resource limits and
// a separate filesystem and process namespace per runner, which is a stronger
// boundary than the native or user executors, but it is NOT a VM: containers
// share the host kernel. See docs/executors.md for the security comparison.
//
// Defaults are conservative: the container is unprivileged, all Linux
// capabilities are dropped, new privileges are disabled, and the host Docker
// socket is never mounted unless explicitly enabled.
package container

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/euskadi31/baremetal/internal/executor"
)

// DefaultImage is the official runner image published by GitHub.
const DefaultImage = "ghcr.io/actions/actions-runner:latest"

const (
	labelInstance = "baremetal.instance"
	labelManaged  = "baremetal.managed"
	runnerHome    = "/home/runner"
	listenerPath  = runnerHome + "/bin/Runner.Listener"
	jitEnv        = "ACTIONS_RUNNER_INPUT_JITCONFIG"

	// DefaultPidsLimit bounds the processes in one runner container. CI builds
	// spawn many short-lived processes, so the default is generous.
	DefaultPidsLimit = 4096
)

// Pull policies.
const (
	PullMissing = "missing"
	PullAlways  = "always"
	PullNever   = "never"
)

// Options configures the container executor.
type Options struct {
	// Runtime is "auto", "docker" or "podman".
	Runtime string
	// DefaultImage is used when a runner Spec does not carry an image.
	DefaultImage string
	PullPolicy   string
	PidsLimit    int
	// Privileged and MountDockerSocket are explicit opt-ins for workflows that
	// need nested Docker. They are never enabled implicitly.
	Privileged        bool
	MountDockerSocket bool
	// DockerSocket is the host socket mounted when MountDockerSocket is set.
	DockerSocket string
	Logger       *slog.Logger

	// Test seams.
	Commander func(bin string) commander
	LookPath  func(string) (string, error)
	GOOS      string
	GOARCH    string
}

// Executor implements executor.Executor for OCI containers.
type Executor struct {
	opts Options
	log  *slog.Logger
}

// New returns a container executor.
func New(opts Options) *Executor {
	if opts.Runtime == "" {
		opts.Runtime = "auto"
	}

	if opts.DefaultImage == "" {
		opts.DefaultImage = DefaultImage
	}

	if opts.PullPolicy == "" {
		opts.PullPolicy = PullMissing
	}

	if opts.PidsLimit <= 0 {
		opts.PidsLimit = DefaultPidsLimit
	}

	if opts.DockerSocket == "" {
		opts.DockerSocket = "/var/run/docker.sock"
	}

	if opts.Commander == nil {
		opts.Commander = func(bin string) commander { return execCommander{bin: bin} }
	}

	if opts.LookPath == nil {
		opts.LookPath = exec.LookPath
	}

	if opts.GOOS == "" {
		opts.GOOS = runtime.GOOS
	}

	if opts.GOARCH == "" {
		opts.GOARCH = runtime.GOARCH
	}

	log := opts.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}

	return &Executor{opts: opts, log: log}
}

// Name implements executor.Executor.
func (*Executor) Name() string { return "container" }

func unavailable(format string, args ...any) error {
	return fmt.Errorf("%w: container executor: %s", executor.ErrUnavailable, fmt.Sprintf(format, args...))
}

// resolve finds the container engine binary honoring the configured runtime.
func (e *Executor) resolve() (string, error) {
	var candidates []string

	switch e.opts.Runtime {
	case "docker", "podman":
		candidates = []string{e.opts.Runtime}
	default:
		candidates = []string{"docker", "podman"}
	}

	for _, c := range candidates {
		if p, err := e.opts.LookPath(c); err == nil {
			return p, nil
		}
	}

	return "", unavailable("no %s binary found in PATH; install Docker Engine (https://docs.docker.com/engine/install/) or Podman, or choose the native executor", strings.Join(candidates, " or "))
}

func (e *Executor) engine() (commander, string, error) {
	bin, err := e.resolve()
	if err != nil {
		return nil, "", err
	}

	return e.opts.Commander(bin), bin, nil
}

// Check implements executor.Executor: Linux only, engine installed, daemon
// reachable. A rootless engine is reported in the log, not as an error.
func (e *Executor) Check(ctx context.Context) error {
	if e.opts.GOOS != "linux" {
		return unavailable("only supported on Linux hosts (this host is %s); use the native executor", e.opts.GOOS)
	}

	cmdr, bin, err := e.engine()
	if err != nil {
		return err
	}

	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	out, err := cmdr.Output(cctx, nil, "info")
	if err != nil {
		return unavailable("%s is installed but the daemon is not reachable (%s): start it, or add the agent's user to the docker group / set DOCKER_HOST. Details: %s",
			bin, err, firstLine(string(out)))
	}

	if isRootless(string(out)) {
		e.log.Info("container engine is rootless: this is the preferred setup; note that jobs see UID mapping and cannot bind low ports", "engine", bin)
	}

	return nil
}

var rootlessRe = regexp.MustCompile(`(?i)(name=rootless|rootless:\s*true)`)

func isRootless(info string) bool { return rootlessRe.MatchString(info) }

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}

	return s
}

var imageRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]*$`)

// validImage rejects anything that could be parsed as an option or contains
// whitespace; the image reference is passed as a single argv element.
func validImage(img string) bool { return imageRe.MatchString(img) }

// Start implements executor.Executor.
func (e *Executor) Start(ctx context.Context, spec executor.Spec) (executor.Process, error) {
	if !executor.ValidID(spec.InstanceID) {
		return nil, fmt.Errorf("invalid instance id %q", spec.InstanceID)
	}

	if e.opts.GOOS != "linux" {
		return nil, unavailable("only supported on Linux hosts")
	}

	img := spec.Image
	if img == "" {
		img = e.opts.DefaultImage
	}

	if !validImage(img) {
		return nil, fmt.Errorf("invalid container image reference %q", img)
	}

	cmdr, _, err := e.engine()
	if err != nil {
		return nil, err
	}

	if err := e.ensureImage(ctx, cmdr, img); err != nil {
		return nil, err
	}

	name := containerName(spec.InstanceID)
	vol := volumeName(spec.InstanceID)

	// A leftover from a crashed previous run with the same ID must not block us.
	_ = e.removeContainer(ctx, cmdr, name)

	if err := e.prepareVolume(ctx, cmdr, spec.InstanceID, vol, img); err != nil {
		_ = e.removeVolume(context.WithoutCancel(ctx), cmdr, vol)

		return nil, err
	}

	if e.opts.Privileged {
		e.log.Warn("SECURITY: container runner started in privileged mode; jobs have near-root control of the host", "runner", spec.InstanceID)
	}

	if e.opts.MountDockerSocket {
		e.log.Warn("SECURITY: host Docker socket mounted into the runner container; jobs can control the host Docker daemon (equivalent to root on the host)", "runner", spec.InstanceID)
	}

	// The workspace volume is mounted at the runner's work folder. With the host Docker socket,
	// jobs start containers through the HOST daemon (container:, services:, docker run -v,
	// compose bind mounts), which resolves every path on the host: the volume is then mounted
	// at its own host path and the runner works there, so the workspace has the same path for
	// the runner and for the daemon.
	workspace := runnerHome + "/_work"
	jit := spec.JITConfig.Reveal()

	if e.opts.MountDockerSocket {
		mountpoint, err := e.volumeMountpoint(ctx, cmdr, vol)
		if err == nil {
			jit, err = withWorkFolder(jit, mountpoint)
		}

		if err != nil {
			_ = e.removeVolume(context.WithoutCancel(ctx), cmdr, vol)

			return nil, err
		}

		workspace = mountpoint
	}

	args := e.runArgs(spec, img, name, vol, workspace)
	env := append(os.Environ(), jitEnv+"="+jit) //nolint:gocritic // intentional new slice

	out := spec.Output
	if out == nil {
		out = io.Discard
	}

	if err := ctx.Err(); err != nil {
		_ = e.removeVolume(context.WithoutCancel(ctx), cmdr, vol)

		return nil, err
	}

	cl, err := cmdr.Start(env, out, args...)
	if err != nil {
		_ = e.removeVolume(context.WithoutCancel(ctx), cmdr, vol)

		return nil, fmt.Errorf("start container client: %w", err)
	}

	p := &process{cmdr: cmdr, client: cl, name: name, log: e.log, done: make(chan struct{})}
	go p.wait() //nolint:gosec,contextcheck // G118: the container outlives the Start request context; lifetime is managed through Stop/Kill

	return p, nil
}

func containerName(id string) string { return "baremetal-" + id }
func volumeName(id string) string    { return "baremetal-" + id }

// ensureImage applies the pull policy and verifies the image matches the host.
func (e *Executor) ensureImage(ctx context.Context, c commander, img string) error {
	if e.opts.PullPolicy == PullAlways {
		if out, err := c.Output(ctx, nil, "pull", "--quiet", img); err != nil {
			return fmt.Errorf("pull image %s: %w: %s", img, err, firstLine(string(out)))
		}
	}

	platform, err := e.inspectPlatform(ctx, c, img)
	if err != nil {
		if e.opts.PullPolicy == PullNever {
			return fmt.Errorf("image %s is not present locally and pull_policy is %q: pull it first (`docker pull %s`)", img, PullNever, img)
		}

		if e.opts.PullPolicy == PullMissing {
			if out, perr := c.Output(ctx, nil, "pull", "--quiet", img); perr != nil {
				return fmt.Errorf("pull image %s: %w: %s", img, perr, firstLine(string(out)))
			}

			platform, err = e.inspectPlatform(ctx, c, img)
		}

		if err != nil {
			return fmt.Errorf("inspect image %s: %w", img, err)
		}
	}

	want := "linux/" + e.opts.GOARCH
	if platform != want {
		return fmt.Errorf("image %s is built for %s but this node is %s: use an image for the node's architecture (the official runner image is multi-arch for amd64 and arm64)", img, platform, want)
	}

	return nil
}

func (e *Executor) inspectPlatform(ctx context.Context, c commander, img string) (string, error) {
	out, err := c.Output(ctx, nil, "image", "inspect", "--format", "{{.Os}}/{{.Architecture}}", img)
	if err != nil {
		return "", fmt.Errorf("%w: %s", err, firstLine(string(out)))
	}

	return strings.TrimSpace(string(out)), nil
}

// prepareVolume creates the per-instance workspace volume and makes it
// writable by the runner user inside the image. A named volume (rather than a
// host bind mount) keeps files owned by the container's UID out of the
// agent's work directory, so cleanup never depends on host file ownership.
func (e *Executor) prepareVolume(ctx context.Context, c commander, id, vol, img string) error {
	if out, err := c.Output(ctx, nil, "volume", "create", "--label", labelInstance+"="+id, "--label", labelManaged+"=true", vol); err != nil {
		return fmt.Errorf("create workspace volume: %w: %s", err, firstLine(string(out)))
	}

	// New volumes are root-owned; the runner user (uid 1001) needs to write.
	args := []string{
		"run", "--rm", "--user", "0:0", "--network", "none", "--cap-drop", "ALL",
		"--security-opt", "no-new-privileges", "--entrypoint", "chmod",
		"-v", vol + ":/w", img, "0777", "/w",
	}
	if out, err := c.Output(ctx, nil, args...); err != nil {
		return fmt.Errorf("initialize workspace volume: %w: %s", err, firstLine(string(out)))
	}

	return nil
}

// volumeMountpoint returns the host path of a volume's data, as the engine resolves it.
func (e *Executor) volumeMountpoint(ctx context.Context, c commander, vol string) (string, error) {
	out, err := c.Output(ctx, nil, "volume", "inspect", "--format", "{{.Mountpoint}}", vol)
	if err != nil {
		return "", fmt.Errorf("inspect workspace volume: %w: %s", err, firstLine(string(out)))
	}

	mountpoint := strings.TrimSpace(string(out))
	if !strings.HasPrefix(mountpoint, "/") || strings.ContainsAny(mountpoint, ":\n") {
		return "", fmt.Errorf("inspect workspace volume: unexpected mountpoint %q", mountpoint)
	}

	return mountpoint, nil
}

// withWorkFolder returns the encoded JIT configuration with the runner's work folder set to
// folder. The configuration is base64 JSON mapping the runner's settings files to their
// base64 contents; `.runner` holds `workFolder` (relative to the runner's directory by default,
// absolute here). Errors never include the configuration, which holds credentials.
func withWorkFolder(encoded, folder string) (string, error) {
	files := map[string]string{}

	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err == nil {
		err = json.Unmarshal(raw, &files)
	}

	if err != nil {
		return "", errors.New("set the runner's work folder: the JIT configuration is not base64 JSON")
	}

	settings := map[string]any{}

	runner, err := base64.StdEncoding.DecodeString(files[".runner"])
	if err == nil {
		err = json.Unmarshal(runner, &settings)
	}

	if err != nil || files[".runner"] == "" {
		return "", errors.New("set the runner's work folder: the JIT configuration has no readable .runner settings")
	}

	settings["workFolder"] = folder

	runner, err = json.Marshal(settings)
	if err != nil {
		return "", fmt.Errorf("set the runner's work folder: %w", err)
	}

	files[".runner"] = base64.StdEncoding.EncodeToString(runner)

	raw, err = json.Marshal(files)
	if err != nil {
		return "", fmt.Errorf("set the runner's work folder: %w", err)
	}

	return base64.StdEncoding.EncodeToString(raw), nil
}

// runArgs builds the `docker run` argument vector. The JIT configuration is
// passed by NAME only (`-e ACTIONS_RUNNER_INPUT_JITCONFIG`); its value lives in
// the client's environment, so it never appears in argv, `ps` or logs.
func (e *Executor) runArgs(spec executor.Spec, img, name, vol, workspace string) []string {
	args := []string{
		"run", "--name", name,
		"--label", labelInstance + "=" + spec.InstanceID, "--label", labelManaged + "=true",
		"--init", // forward SIGTERM to the listener and reap children
		"--security-opt", "no-new-privileges",
		"--pids-limit", fmt.Sprint(e.opts.PidsLimit),
		"-v", vol + ":" + workspace,
		"-e", jitEnv,
		"-e", "ACTIONS_RUNNER_PRINT_LOG_TO_STDOUT=1",
	}

	if !e.opts.Privileged {
		args = append(args, "--cap-drop", "ALL")
	} else {
		args = append(args, "--privileged")
	}

	if spec.CPUMilli > 0 {
		args = append(args, "--cpus", fmt.Sprintf("%.3f", float64(spec.CPUMilli)/1000))
	}

	if spec.Memory > 0 {
		// Setting swap equal to memory disables swap, so the limit is real.
		args = append(args, "--memory", fmt.Sprint(spec.Memory), "--memory-swap", fmt.Sprint(spec.Memory))
	}

	if e.opts.MountDockerSocket {
		args = append(args, "-v", e.opts.DockerSocket+":/var/run/docker.sock")

		if gid, ok := socketGID(e.opts.DockerSocket); ok {
			args = append(args, "--group-add", fmt.Sprint(gid))
		}
	}

	// Run the listener directly: run.sh maps most failures to exit status 0,
	// which would hide crashes, and adds nothing for ephemeral JIT runners.
	return append(args, "--entrypoint", listenerPath, img, "run")
}

// removeContainer force-removes a container, treating "not found" as success.
func (e *Executor) removeContainer(ctx context.Context, c commander, name string) error {
	out, err := c.Output(ctx, nil, "rm", "-f", "-v", name)

	return ignoreNotFound(err, out)
}

func (e *Executor) removeVolume(ctx context.Context, c commander, vol string) error {
	out, err := c.Output(ctx, nil, "volume", "rm", "-f", vol)

	return ignoreNotFound(err, out)
}

func ignoreNotFound(err error, out []byte) error {
	if err == nil {
		return nil
	}

	if s := strings.ToLower(string(out)); strings.Contains(s, "no such") || strings.Contains(s, "not found") {
		return nil
	}

	return fmt.Errorf("%w: %s", err, firstLine(string(out)))
}

// Cleanup implements executor.Executor: removes the container and workspace
// volume of an instance. It is idempotent and safe for instances that never
// started. When the engine is unavailable there is nothing to clean.
func (e *Executor) Cleanup(ctx context.Context, instanceID string) error {
	if !executor.ValidID(instanceID) {
		return nil
	}

	c, _, err := e.engine()
	if err != nil {
		return nil //nolint:nilerr // no engine installed means no containers of ours exist
	}

	return errors.Join(
		e.removeContainer(ctx, c, containerName(instanceID)),
		e.removeVolume(ctx, c, volumeName(instanceID)),
	)
}

// Orphans lists instance IDs of Baremetal containers currently present on the
// engine (running or stopped), for recovery after an agent crash.
func (e *Executor) Orphans(ctx context.Context) ([]string, error) {
	c, _, err := e.engine()
	if err != nil {
		return nil, err
	}

	out, err := c.Output(ctx, nil, "ps", "-a", "--filter", "label="+labelManaged+"=true", "--format", `{{.Label "`+labelInstance+`"}}`)
	if err != nil {
		return nil, fmt.Errorf("list containers: %w: %s", err, firstLine(string(out)))
	}

	var ids []string

	for _, l := range strings.Fields(string(out)) {
		if executor.ValidID(l) {
			ids = append(ids, l)
		}
	}

	return ids, nil
}
