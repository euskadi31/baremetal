package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// fakeLaunchd answers launchctl like launchd does: bootout returns at once,
// but the job stays visible for a few more probes while it exits, and
// bootstrap fails while it is still there.
type fakeLaunchd struct {
	loaded    bool
	lag       int // probes that still see the job after a bootout
	unloading int
	calls     []string
	restarts  int
}

var errBootstrap = errors.New("exit status 5: Bootstrap failed: 5: Input/output error")

func (f *fakeLaunchd) Run(_ context.Context, argv []string) ([]byte, error) {
	cmd := strings.Join(argv, " ")
	f.calls = append(f.calls, cmd)

	switch {
	case strings.HasPrefix(cmd, "launchctl print "):
		if f.loaded {
			return nil, nil
		}

		if f.unloading > 0 {
			f.unloading--

			return nil, nil
		}

		return nil, errors.New("could not find service")
	case strings.HasPrefix(cmd, "launchctl bootout "):
		if !f.loaded {
			return nil, errors.New("no such process")
		}

		f.loaded, f.unloading = false, f.lag

		return nil, nil
	case strings.HasPrefix(cmd, "launchctl bootstrap "):
		if f.loaded || f.unloading > 0 {
			return nil, errBootstrap
		}

		f.loaded = true

		return nil, nil
	case strings.HasPrefix(cmd, "launchctl kickstart -k "):
		if !f.loaded {
			return nil, errors.New("could not find service")
		}

		f.restarts++

		return nil, nil
	case strings.HasPrefix(cmd, "launchctl kickstart "):
		return nil, nil
	}

	return nil, errors.New("unexpected command: " + cmd)
}

func (f *fakeLaunchd) ran(prefix string) int {
	n := 0

	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}

	return n
}

func applyLaunchd(t *testing.T, op Op, f *fakeLaunchd) error {
	t.Helper()

	m, err := New("darwin", Options{Home: t.TempDir(), UID: 501})
	if err != nil {
		t.Fatal(err)
	}

	sp := baseSpec()
	sp.UserMode = true

	acts, err := m.Plan(op, sp)
	if err != nil {
		t.Fatal(err)
	}

	return Apply(context.Background(), acts, ApplyOptions{Runner: f})
}

// Reinstalling a loaded agent reloads it even though launchd is still
// unloading the old instance when bootout returns.
func TestLaunchdReinstallWaitsForTheUnload(t *testing.T) {
	t.Parallel()

	f := &fakeLaunchd{loaded: true, lag: 3}
	if err := applyLaunchd(t, OpInstall, f); err != nil {
		t.Fatalf("%v\n%s", err, strings.Join(f.calls, "\n"))
	}

	if !f.loaded || f.ran("launchctl bootout ") != 1 || f.ran("launchctl bootstrap ") != 1 {
		t.Fatalf("the agent must be loaded again with the new definition:\n%s", strings.Join(f.calls, "\n"))
	}
}

// Installing an agent that is not loaded only writes its definition.
func TestLaunchdInstallDoesNotLoadAnUnloadedAgent(t *testing.T) {
	t.Parallel()

	f := &fakeLaunchd{}
	if err := applyLaunchd(t, OpInstall, f); err != nil {
		t.Fatal(err)
	}

	if f.loaded || f.ran("launchctl bootout ") != 0 || f.ran("launchctl bootstrap ") != 0 {
		t.Fatalf("install must not start the agent:\n%s", strings.Join(f.calls, "\n"))
	}
}

// A restart never leaves the agent unloaded: it restarts the loaded job in
// place, and loads it only when it was not loaded.
func TestLaunchdRestart(t *testing.T) {
	t.Parallel()

	f := &fakeLaunchd{loaded: true, lag: 3}
	if err := applyLaunchd(t, OpRestart, f); err != nil {
		t.Fatalf("%v\n%s", err, strings.Join(f.calls, "\n"))
	}

	if !f.loaded || f.restarts != 1 || f.ran("launchctl bootout ") != 0 || f.ran("launchctl bootstrap ") != 0 {
		t.Fatalf("restart of a loaded agent:\n%s", strings.Join(f.calls, "\n"))
	}

	f = &fakeLaunchd{}
	if err := applyLaunchd(t, OpRestart, f); err != nil {
		t.Fatal(err)
	}

	if !f.loaded || f.restarts != 0 {
		t.Fatalf("restart of an unloaded agent must load it:\n%s", strings.Join(f.calls, "\n"))
	}
}

// Stop returns once launchd no longer knows the job, so a following start
// does not race the exiting instance.
func TestLaunchdStopWaitsForTheUnload(t *testing.T) {
	t.Parallel()

	f := &fakeLaunchd{loaded: true, lag: 2}
	if err := applyLaunchd(t, OpStop, f); err != nil {
		t.Fatal(err)
	}

	if f.unloading != 0 {
		t.Fatalf("stop returned while launchd still had the job:\n%s", strings.Join(f.calls, "\n"))
	}

	if err := applyLaunchd(t, OpStart, f); err != nil || !f.loaded {
		t.Fatalf("start after stop: %v\n%s", err, strings.Join(f.calls, "\n"))
	}
}

func TestWaitActionTimesOut(t *testing.T) {
	t.Parallel()

	f := &fakeLaunchd{loaded: true}
	acts := []Action{{Kind: KindWait, Desc: "wait", Argv: []string{"launchctl", "print", "gui/501/x"}, Timeout: 300 * time.Millisecond}}

	err := Apply(context.Background(), acts, ApplyOptions{Runner: f})
	if err == nil || !strings.Contains(err.Error(), "still succeeds after 300ms") {
		t.Fatalf("got %v", err)
	}
}
