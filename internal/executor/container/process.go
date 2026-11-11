package container

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/euskadi31/baremetal/internal/executor"
)

// exitCoder is satisfied by *exec.ExitError.
type exitCoder interface{ ExitCode() int }

// process supervises one container through its attached `docker run` client.
type process struct {
	cmdr   commander
	client client
	name   string
	log    *slog.Logger

	done chan struct{}

	mu      sync.Mutex
	exit    executor.Exit
	stopReq bool
	forced  bool
}

func (p *process) PID() int { return p.client.PID() }

func (p *process) Done() <-chan struct{} { return p.done }

func (p *process) Exit() executor.Exit {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.exit
}

// wait blocks until the client exits, then makes sure the container itself is
// stopped and removed before closing Done, so Done means "the container is gone".
func (p *process) wait() {
	clientErr := p.client.Wait()

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	state := p.inspect(ctx)

	// The client can die (killed, daemon hiccup) while the container keeps
	// running. Never leave it behind.
	if state.status == "running" || state.status == "restarting" || state.status == "paused" {
		p.log.Warn("container client exited while the container is still running; killing it", "container", p.name)
		_, _ = p.cmdr.Output(ctx, nil, "kill", p.name)
		_, _ = p.cmdr.Output(ctx, nil, "wait", p.name)

		state = p.inspect(ctx)

		p.mu.Lock()
		p.forced = true
		p.mu.Unlock()
	}

	if out, err := p.cmdr.Output(ctx, nil, "rm", "-f", "-v", p.name); ignoreNotFound(err, out) != nil { //nolint:gocritic // ignoreNotFound deliberately inspects the command output too
		// Cleanup retries removal; do not block the lifecycle on it.
		p.log.Warn("remove container", "container", p.name, "error", err)
	}

	p.mu.Lock()
	p.exit = p.buildExit(state, clientErr)
	p.mu.Unlock()

	close(p.done)
}

type containerState struct {
	known  bool
	status string
	code   int
	oom    bool
}

// inspect reads the container state; unknown when the container is gone.
func (p *process) inspect(ctx context.Context) containerState {
	out, err := p.cmdr.Output(ctx, nil, "inspect", "--format", "{{.State.Status}} {{.State.ExitCode}} {{.State.OOMKilled}}", p.name)
	if err != nil {
		return containerState{}
	}

	f := strings.Fields(string(out))
	if len(f) != 3 {
		return containerState{}
	}

	code, err := strconv.Atoi(f[1])
	if err != nil {
		return containerState{}
	}

	return containerState{known: true, status: f[0], code: code, oom: f[2] == "true"}
}

// buildExit derives the exit from the container's own state; the client's exit
// status is only a fallback (125-127 mean the CLI failed, not the job).
func (p *process) buildExit(st containerState, clientErr error) executor.Exit {
	ex := executor.Exit{Forced: p.forced}

	switch {
	case st.known:
		ex.Code = st.code
	case clientErr == nil:
		ex.Code = 0
	default:
		var ec exitCoder
		if errors.As(clientErr, &ec) {
			ex.Code = ec.ExitCode()
		} else {
			ex.Code, ex.Err = -1, clientErr
		}
	}

	switch {
	case st.oom:
		ex.Signal = "OOM"
		ex.Err = errors.New("container was killed because it exceeded its memory limit")
	case ex.Code == 137:
		ex.Signal = "SIGKILL"
		// Killed with SIGKILL after a stop request means the grace period lapsed.
		if p.stopReq {
			ex.Forced = true
		}
	case ex.Code == 143:
		ex.Signal = "SIGTERM"
	}

	return ex
}

// Stop requests a graceful stop (`docker stop -t grace`, SIGTERM then SIGKILL)
// and escalates to `docker kill` if the engine does not finish in time.
func (p *process) Stop(ctx context.Context, grace time.Duration) error {
	select {
	case <-p.done:
		return nil
	default:
	}

	p.mu.Lock()
	p.stopReq = true
	p.mu.Unlock()

	secs := int(math.Ceil(max(grace, 0).Seconds()))

	go func() {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), grace+30*time.Second)
		defer cancel()

		if out, err := p.cmdr.Output(sctx, nil, "stop", "-t", fmt.Sprint(secs), p.name); err != nil && ignoreNotFound(err, out) != nil {
			p.log.Warn("docker stop failed", "container", p.name, "error", err)
		}
	}()

	t := time.NewTimer(grace + 5*time.Second)
	defer t.Stop()

	select {
	case <-p.done:
		return nil
	case <-t.C:
	case <-ctx.Done():
		return ctx.Err()
	}

	if err := p.Kill(); err != nil { //nolint:contextcheck // Kill is deliberately context-free so it works after ctx is cancelled
		return err
	}

	select {
	case <-p.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Kill terminates the container immediately.
func (p *process) Kill() error {
	p.mu.Lock()
	p.forced = true
	p.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	out, err := p.cmdr.Output(ctx, nil, "kill", p.name)
	if err == nil {
		return nil
	}

	// "is not running" / "no such container" mean it is already gone.
	if s := strings.ToLower(string(out)); strings.Contains(s, "not running") || strings.Contains(s, "no such") {
		return nil
	}

	// Last resort: kill the attached client; wait() then finds and kills the container.
	_ = p.client.Kill()

	return fmt.Errorf("docker kill %s: %w: %s", p.name, err, firstLine(string(out)))
}
