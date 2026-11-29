//go:build unix

package user

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	osuser "os/user"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/euskadi31/baremetal/internal/executor"
	"github.com/euskadi31/baremetal/internal/runner"
	"github.com/euskadi31/baremetal/internal/testutil"
)

type chownRec struct {
	mu    sync.Mutex
	paths []string
	uid   int
	gid   int
}

func (c *chownRec) chown(p string, uid, gid int) error {
	c.mu.Lock()
	c.paths = append(c.paths, p)
	c.uid, c.gid = uid, gid
	c.mu.Unlock()

	return nil
}

func rootOpts(c *chownRec, mutate func(*Options)) Options {
	o := Options{
		Account: "ci", Geteuid: func() int { return 0 },
		Lookup: func(string) (identity, error) { return identity{UID: 1234, GID: 5678, Groups: []uint32{5678, 99}}, nil },
		Chown:  c.chown,
		// Real setuid needs root; tests record the credential instead of applying it.
		Credential: setCredential,
		// The fake account does not exist, so the real search check cannot apply.
		Reachable: func(string, identity) (string, bool) { return "", true },
	}
	if mutate != nil {
		mutate(&o)
	}

	return o
}

func TestCheck(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		mutate func(*Options)
		want   string
	}{
		{"ok", nil, ""},
		{"no account", func(o *Options) { o.Account = "" }, "no account configured"},
		{"not root", func(o *Options) { o.Geteuid = func() int { return 501 } }, `requires the agent to run as root to drop privileges to "ci"`},
		{"unknown account", func(o *Options) {
			o.Lookup = func(string) (identity, error) { return identity{}, errors.New("no such user") }
		}, "create it first"},
		{"root account", func(o *Options) { o.Lookup = func(string) (identity, error) { return identity{UID: 0, GID: 5}, nil } }, "refusing to run jobs as root"},
		{"root group", func(o *Options) { o.Lookup = func(string) (identity, error) { return identity{UID: 5, GID: 0}, nil } }, "refusing to run jobs as root"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := New(rootOpts(&chownRec{}, tt.mutate)).Check(context.Background())
			if tt.want == "" {
				if err != nil {
					t.Fatal(err)
				}

				return
			}

			if !errors.Is(err, executor.ErrUnavailable) || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got %v, want ErrUnavailable containing %q", err, tt.want)
			}
		})
	}
}

func TestNameAndCaching(t *testing.T) {
	t.Parallel()

	calls := 0
	o := rootOpts(&chownRec{}, func(o *Options) {
		o.Lookup = func(string) (identity, error) { calls++; return identity{UID: 1, GID: 2}, nil }
	})
	e := New(o)

	if e.Name() != "user" {
		t.Fatal("name")
	}

	for range 3 {
		if err := e.Check(context.Background()); err != nil {
			t.Fatal(err)
		}
	}

	if calls != 1 {
		t.Fatalf("lookup called %d times; successful resolution must be cached", calls)
	}
}

func TestWrapSetsCredentialAndScrubsIdentityEnv(t *testing.T) {
	t.Parallel()

	e := New(rootOpts(&chownRec{}, nil))

	cmd := exec.Command("true")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // as set by the native executor
	cmd.Env = []string{"PATH=/bin", "USER=root", "LOGNAME=root", "HOME=/x"}

	if err := e.wrap(cmd); err != nil {
		t.Fatal(err)
	}

	cr := cmd.SysProcAttr.Credential
	if cr == nil || cr.Uid != 1234 || cr.Gid != 5678 || len(cr.Groups) != 2 {
		t.Fatalf("credential %+v", cr)
	}

	if !cmd.SysProcAttr.Setpgid {
		t.Fatal("process-group supervision must be preserved")
	}

	env := strings.Join(cmd.Env, " ")
	if strings.Contains(env, "USER=root") || strings.Contains(env, "LOGNAME=root") || !strings.Contains(env, "USER=ci") || !strings.Contains(env, "HOME=/x") {
		t.Fatalf("env %q", env)
	}

	// A nil SysProcAttr is tolerated.
	c2 := exec.Command("true")
	if err := setCredential(c2, identity{UID: 1, GID: 1}); err != nil || c2.SysProcAttr.Credential == nil {
		t.Fatal("setCredential on nil attr")
	}
}

// If the account cannot be validated the process must never start as the agent.
func TestWrapNeverFallsBackToAgentIdentity(t *testing.T) {
	t.Parallel()

	e := New(rootOpts(&chownRec{}, func(o *Options) { o.Geteuid = func() int { return 1000 } }))
	cmd := exec.Command("true")

	if err := e.wrap(cmd); !errors.Is(err, executor.ErrUnavailable) {
		t.Fatalf("got %v", err)
	}

	if cmd.SysProcAttr != nil && cmd.SysProcAttr.Credential != nil {
		t.Fatal("credential set despite failed validation")
	}

	cmd2 := exec.Command("true")

	e2 := New(rootOpts(&chownRec{}, func(o *Options) {
		o.Credential = func(*exec.Cmd, identity) error { return errors.New("setuid denied") }
	}))
	if err := e2.wrap(cmd2); err == nil {
		t.Fatal("credential failure must abort the start")
	}
}

func TestStartPreparesOwnershipAndRuns(t *testing.T) {
	t.Parallel()

	root := filepath.Join(t.TempDir(), "work")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}

	work := filepath.Join(root, "r1")
	if err := runner.CloneTree(testutil.FakeRunnerDir(t), filepath.Join(work, "runner")); err != nil {
		t.Fatal(err)
	}

	rec := &chownRec{}
	o := rootOpts(rec, func(o *Options) {
		o.WorkRoot = root
		o.HostEnv = append(os.Environ(), "FAKE_RUNNER_MODE=ok")
		o.EnvPassthrough = []string{"FAKE_RUNNER_MODE"}
		// Run as the current user so the process can actually start without root.
		o.Credential = func(*exec.Cmd, identity) error { return nil }
	})

	out := &bytes.Buffer{}

	p, err := New(o).Start(context.Background(), executor.Spec{
		InstanceID: "r1", RunnerDir: filepath.Join(work, "runner"), WorkDir: work, JITConfig: "jit", Output: out,
	})
	if err != nil {
		t.Fatal(err)
	}

	select {
	case <-p.Done():
	case <-time.After(30 * time.Second):
		_ = p.Kill()

		t.Fatal("did not finish")
	}

	if ex := p.Exit(); ex.Code != 0 {
		t.Fatalf("%+v", ex)
	}

	// The whole instance tree, including HOME and TMP created beforehand, was handed over.
	rec.mu.Lock()
	defer rec.mu.Unlock()

	if rec.uid != 1234 || rec.gid != 5678 {
		t.Fatalf("chown to %d:%d", rec.uid, rec.gid)
	}

	have := map[string]bool{}
	for _, p := range rec.paths {
		have[p] = true
	}

	for _, want := range []string{work, filepath.Join(work, "home"), filepath.Join(work, "tmp"), filepath.Join(work, "runner", "bin", "Runner.Listener")} {
		if !have[want] {
			t.Errorf("not chowned: %s", want)
		}
	}

	// The work root became traversable by the account (search only).
	fi, _ := os.Stat(root)
	if fi.Mode().Perm() != 0o701 {
		t.Fatalf("work root mode %v, want 0701", fi.Mode().Perm())
	}
}

func TestStartRejections(t *testing.T) {
	t.Parallel()

	e := New(rootOpts(&chownRec{}, nil))

	if _, err := e.Start(context.Background(), executor.Spec{InstanceID: "../x"}); err == nil {
		t.Fatal("bad id")
	}

	bad := New(rootOpts(&chownRec{}, func(o *Options) { o.Geteuid = func() int { return 7 } }))
	if _, err := bad.Start(context.Background(), executor.Spec{InstanceID: "ok", WorkDir: t.TempDir()}); !errors.Is(err, executor.ErrUnavailable) {
		t.Fatalf("got %v", err)
	}

	failing := New(rootOpts(&chownRec{}, func(o *Options) {
		o.Chown = func(string, int, int) error { return errors.New("operation not permitted") }
	}))
	if _, err := failing.Start(context.Background(), executor.Spec{InstanceID: "ok", WorkDir: t.TempDir()}); err == nil || !strings.Contains(err.Error(), "prepare instance") {
		t.Fatalf("got %v", err)
	}

	if err := e.Cleanup(context.Background(), "nothing"); err != nil {
		t.Fatal(err)
	}
}

func TestLookupViaID(t *testing.T) {
	t.Parallel()

	run := func(args ...string) ([]byte, error) {
		switch args[0] {
		case "-u":
			return []byte("501\n"), nil
		case "-g":
			return []byte("20\n"), nil
		case "-G":
			return []byte("20 12 61\n"), nil
		}

		return nil, errors.New("bad")
	}

	id, err := lookupViaID("runner", run)
	if err != nil || id.UID != 501 || id.GID != 20 || len(id.Groups) != 3 {
		t.Fatalf("%+v %v", id, err)
	}

	if _, err := lookupViaID("ghost", func(...string) ([]byte, error) { return nil, errors.New("no such user") }); err == nil {
		t.Fatal("want error")
	}

	if _, err := lookupViaID("x", func(...string) ([]byte, error) { return []byte("notanumber"), nil }); err == nil {
		t.Fatal("want error on garbage output")
	}

	if _, err := lookupViaID("x", func(a ...string) ([]byte, error) {
		if a[0] == "-g" {
			return nil, errors.New("fail")
		}

		return []byte("5"), nil
	}); err == nil {
		t.Fatal("want error without primary group")
	}
}

func TestLookupAccountReal(t *testing.T) {
	t.Parallel()

	cur, err := osuser.Current()
	if err != nil {
		t.Skip("cannot determine current user")
	}

	id, err := lookupAccount(cur.Username)
	if err != nil || id.Name == "" {
		t.Fatalf("%+v %v", id, err)
	}

	if _, err := lookupAccount("definitely-not-a-user-xyz"); err == nil {
		t.Fatal("unknown account must fail")
	}

	if _, err := identityFromUser(&osuser.User{Uid: "x", Gid: "1"}); err == nil {
		t.Fatal("non-numeric uid")
	}

	if _, err := identityFromUser(&osuser.User{Uid: "1", Gid: "y"}); err == nil {
		t.Fatal("non-numeric gid")
	}
}

// Real privilege drop: runs the fake runner as `nobody` and checks the process
// identity. Needs root, so it is skipped (with the reason) for normal users.
func TestRealPrivilegeDrop(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("skipped: requires root to switch users (run `sudo go test ./internal/executor/user/`)")
	}

	acct := "nobody"
	if _, err := osuser.Lookup(acct); err != nil {
		t.Skipf("skipped: account %q not found", acct)
	}

	// The work root's parents must be searchable by the account (as in a real
	// installation, see docs/executors.md); t.TempDir is created 0700.
	base := t.TempDir()
	for _, d := range []string{base, filepath.Dir(base)} { // t.TempDir and its parent are 0700
		if err := os.Chmod(d, 0o711); err != nil {
			t.Fatal(err)
		}
	}

	root := filepath.Join(base, "work")
	_ = os.MkdirAll(root, 0o700)

	work := filepath.Join(root, "r1")
	if err := runner.CloneTree(testutil.FakeRunnerDir(t), filepath.Join(work, "runner")); err != nil {
		t.Fatal(err)
	}

	out := &bytes.Buffer{}
	e := New(Options{Account: acct, WorkRoot: root, HostEnv: append(os.Environ(), "FAKE_RUNNER_MODE=env"), EnvPassthrough: []string{"FAKE_RUNNER_MODE"}})

	p, err := e.Start(context.Background(), executor.Spec{InstanceID: "r1", RunnerDir: filepath.Join(work, "runner"), WorkDir: work, JITConfig: "j", Output: out})
	if err != nil {
		t.Fatal(err)
	}

	<-p.Done()

	if ex := p.Exit(); ex.Code != 0 {
		t.Fatalf("%+v\n%s", ex, out)
	}

	if !strings.Contains(out.String(), "USER="+acct) {
		t.Fatalf("env %s", out)
	}
}

func TestUntraversableParent(t *testing.T) {
	base := t.TempDir() // 0700, owned by the test user
	if err := os.Chmod(base, 0o700); err != nil {
		t.Fatal(err)
	}

	me := identity{Name: "me", UID: uint32(os.Getuid()), GID: uint32(os.Getgid())}
	if dir, ok := untraversableParent(base, me); !ok {
		t.Fatalf("the owner can search its own directories, refused at %s", dir)
	}

	stranger := identity{Name: "stranger", UID: 4242424, GID: 4242424}
	if dir, ok := untraversableParent(base, stranger); ok || dir != base {
		t.Fatalf("a 0700 directory must block other accounts: got %q ok=%v", dir, ok)
	}

	if dir, ok := untraversableParent(filepath.Join(base, "missing"), me); ok || dir == "" {
		t.Fatalf("a missing directory must be reported: %q %v", dir, ok)
	}

	// The executor refuses up front, naming the directory to fix.
	root := filepath.Join(base, "work")
	_ = os.MkdirAll(filepath.Join(root, "r1"), 0o700)

	e := New(Options{Account: "x", WorkRoot: root, Chown: func(string, int, int) error { return nil }})

	err := e.prepare(stranger, executor.Spec{InstanceID: "r1", WorkDir: filepath.Join(root, "r1")})
	if err == nil || !strings.Contains(err.Error(), base) || !strings.Contains(err.Error(), "node.work_dir") {
		t.Fatalf("got %v", err)
	}
}
