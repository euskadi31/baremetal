package container

import (
	"context"
	"io"
	"os/exec"
	"time"
)

// commander abstracts the container CLI so tests need no Docker daemon.
type commander interface {
	// Output runs the command to completion, returning combined stdout+stderr.
	Output(ctx context.Context, env []string, args ...string) ([]byte, error)
	// Start launches a long-running attached client whose output goes to out.
	Start(env []string, out io.Writer, args ...string) (client, error)
}

// client is a running attached CLI process (`docker run ...`).
type client interface {
	Wait() error
	Kill() error
	PID() int
}

type execCommander struct{ bin string }

func (c execCommander) Output(ctx context.Context, env []string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, c.bin, args...) //nolint:gosec // argv array, no shell
	if env != nil {
		cmd.Env = env
	}

	return cmd.CombinedOutput()
}

func (c execCommander) Start(env []string, out io.Writer, args ...string) (client, error) {
	cmd := exec.Command(c.bin, args...) //nolint:gosec // argv array, no shell
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = out, out
	cmd.WaitDelay = 5 * time.Second

	if err := cmd.Start(); err != nil {
		return nil, err
	}

	return &execClient{cmd: cmd}, nil
}

type execClient struct{ cmd *exec.Cmd }

func (c *execClient) Wait() error { return c.cmd.Wait() }
func (c *execClient) Kill() error { return c.cmd.Process.Kill() }
func (c *execClient) PID() int    { return c.cmd.Process.Pid }
