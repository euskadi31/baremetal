//go:build unix

package user

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	osuser "os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/euskadi31/baremetal/internal/executor"
	"github.com/euskadi31/baremetal/internal/executor/native"
)

// Executor implements executor.Executor for the dedicated-user executor.
type Executor struct {
	opts  Options
	inner *native.Executor

	mu  sync.Mutex
	ids *identity // resolved account, cached after the first success
}

// New returns a user executor.
func New(opts Options) *Executor {
	if opts.Geteuid == nil {
		opts.Geteuid = os.Geteuid
	}

	if opts.Lookup == nil {
		opts.Lookup = lookupAccount
	}

	if opts.Chown == nil {
		opts.Chown = os.Lchown
	}

	if opts.Reachable == nil {
		opts.Reachable = untraversableParent
	}

	if opts.Credential == nil {
		opts.Credential = setCredential
	}

	e := &Executor{opts: opts}
	e.inner = native.New(native.Options{
		WorkRoot: opts.WorkRoot, EnvPassthrough: opts.EnvPassthrough, ExtraPath: opts.ExtraPath, HostEnv: opts.HostEnv,
		ExecName: "user", Wrap: e.wrap,
	})

	return e
}

// Name implements executor.Executor.
func (*Executor) Name() string { return "user" }

func unavailable(format string, args ...any) error {
	return fmt.Errorf("%w: user executor: %s", executor.ErrUnavailable, fmt.Sprintf(format, args...))
}

// identity resolves and validates the configured account.
func (e *Executor) identity() (identity, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.ids != nil {
		return *e.ids, nil
	}

	name := e.opts.Account
	if name == "" {
		return identity{}, unavailable("no account configured: set executors.user.account to an existing unprivileged account")
	}

	if e.opts.Geteuid() != 0 {
		return identity{}, unavailable("requires the agent to run as root to drop privileges to %q (the agent runs as uid %d). "+
			"Run the Baremetal service as root and let it start jobs as %q, or use the native or container executor. "+
			"Baremetal never runs jobs with the agent's privileges when the user executor is configured", name, e.opts.Geteuid(), name)
	}

	id, err := e.opts.Lookup(name)
	if err != nil {
		return identity{}, unavailable("account %q cannot be resolved (%v); create it first, for example on Linux: "+
			"`useradd --system --create-home --shell /usr/sbin/nologin %s`", name, err, name)
	}

	if id.UID == 0 || id.GID == 0 {
		return identity{}, unavailable("account %q resolves to uid %d gid %d: refusing to run jobs as root; choose an unprivileged account", name, id.UID, id.GID)
	}

	id.Name = name
	e.ids = &id

	return id, nil
}

// Check implements executor.Executor.
func (e *Executor) Check(context.Context) error {
	_, err := e.identity()

	return err
}

// wrap is invoked by the native executor just before the process starts.
func (e *Executor) wrap(cmd *exec.Cmd) error {
	id, err := e.identity()
	if err != nil {
		return err // never fall through to running as the agent
	}

	if err := e.opts.Credential(cmd, id); err != nil {
		return err
	}

	// The filtered host environment may still carry the agent's identity.
	env := cmd.Env[:0:0]

	for _, kv := range cmd.Env {
		if strings.HasPrefix(kv, "USER=") || strings.HasPrefix(kv, "LOGNAME=") {
			continue
		}

		env = append(env, kv)
	}

	env = append(env, "USER="+id.Name, "LOGNAME="+id.Name)
	cmd.Env = env

	return nil
}

// setCredential makes the child run with the account's uid, gid and groups.
func setCredential(cmd *exec.Cmd, id identity) error {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}

	cmd.SysProcAttr.Credential = &syscall.Credential{Uid: id.UID, Gid: id.GID, Groups: id.Groups}

	return nil
}

// Start implements executor.Executor. The instance directory (runner clone,
// HOME, TMP, workspace) is handed to the account before the process starts;
// the agent (root) can still remove it afterwards regardless of what the job
// created inside.
func (e *Executor) Start(ctx context.Context, spec executor.Spec) (executor.Process, error) {
	if !executor.ValidID(spec.InstanceID) {
		return nil, fmt.Errorf("invalid instance id %q", spec.InstanceID)
	}

	id, err := e.identity()
	if err != nil {
		return nil, err
	}

	if err := e.prepare(id, spec); err != nil {
		return nil, fmt.Errorf("prepare instance for %q: %w", id.Name, err)
	}

	return e.inner.Start(ctx, spec)
}

func (e *Executor) prepare(id identity, spec executor.Spec) error {
	// Create HOME and TMP first so they are included in the ownership change.
	for _, d := range []string{filepath.Join(spec.WorkDir, "home"), filepath.Join(spec.WorkDir, "tmp")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}

	if err := e.chownTree(spec.WorkDir, int(id.UID), int(id.GID)); err != nil {
		return err
	}

	// The account must be able to traverse the work root to reach its instance
	// directory: add search (x) permission for others, nothing more. Parents
	// above the work root must already be traversable (see docs/executors.md).
	if e.opts.WorkRoot != "" {
		fi, err := os.Stat(e.opts.WorkRoot)
		if err != nil {
			return err
		}

		if fi.Mode().Perm()&0o001 == 0 {
			if err := os.Chmod(e.opts.WorkRoot, fi.Mode().Perm()|0o001); err != nil {
				return err
			}
		}

		// Baremetal never widens the parents (the default work root sits in the
		// private data directory, next to the state and configuration): fail
		// with the fix instead of a bare "permission denied" from exec.
		if dir, ok := e.opts.Reachable(filepath.Dir(e.opts.WorkRoot), id); !ok {
			return fmt.Errorf("account %q cannot reach node.work_dir %s: %s is not searchable by it. "+
				"Set node.work_dir to a directory whose parents are searchable (for example /var/lib/baremetal-work, with / and /var/lib mode 0755), "+
				"or add search permission to %s (chmod o+x); see docs/executors.md", id.Name, e.opts.WorkRoot, dir, dir)
		}
	}

	return nil
}

// untraversableParent walks from dir up to the root and returns the first
// directory id cannot search (execute permission for its uid, one of its
// groups, or others). ok is true when every directory is searchable.
func untraversableParent(dir string, id identity) (string, bool) {
	for {
		fi, err := os.Stat(dir)
		if err != nil {
			return dir, false
		}

		if !searchable(fi, id) {
			return dir, false
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return "", true
		}

		dir = parent
	}
}

func searchable(fi fs.FileInfo, id identity) bool {
	perm := fi.Mode().Perm()

	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return perm&0o001 != 0
	}

	switch {
	case st.Uid == id.UID:
		return perm&0o100 != 0
	case st.Gid == id.GID || slices.Contains(id.Groups, st.Gid):
		return perm&0o010 != 0
	default:
		return perm&0o001 != 0
	}
}

// chownTree changes ownership of every entry under root without following symlinks.
func (e *Executor) chownTree(root string, uid, gid int) error {
	return filepath.WalkDir(root, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		return e.opts.Chown(p, uid, gid)
	})
}

// Cleanup implements executor.Executor (kills an orphaned runner left by a
// previous agent run; the instance directory itself is removed by the agent).
func (e *Executor) Cleanup(ctx context.Context, instanceID string) error {
	return e.inner.Cleanup(ctx, instanceID)
}

// lookupAccount resolves an account with os/user, falling back to the `id`
// command when the pure-Go resolver is unavailable (CGO disabled on macOS).
func lookupAccount(name string) (identity, error) {
	u, err := osuser.Lookup(name)
	if err == nil {
		return identityFromUser(u)
	}

	var unknown osuser.UnknownUserError
	if errors.As(err, &unknown) {
		return identity{}, err
	}

	return lookupViaID(name, func(args ...string) ([]byte, error) {
		return exec.Command("id", args...).Output() //nolint:gosec // fixed binary, account passed as one argv element
	})
}

func identityFromUser(u *osuser.User) (identity, error) {
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return identity{}, fmt.Errorf("non-numeric uid %q", u.Uid)
	}

	gid, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil {
		return identity{}, fmt.Errorf("non-numeric gid %q", u.Gid)
	}

	id := identity{Name: u.Username, UID: uint32(uid), GID: uint32(gid)}

	if gids, err := u.GroupIds(); err == nil {
		for _, g := range gids {
			if n, err := strconv.ParseUint(g, 10, 32); err == nil {
				id.Groups = append(id.Groups, uint32(n))
			}
		}
	}

	return id, nil
}

// lookupViaID resolves an account by running `id -u|-g|-G <name>`.
func lookupViaID(name string, run func(args ...string) ([]byte, error)) (identity, error) {
	num := func(flag string) ([]uint32, error) {
		out, err := run(flag, name)
		if err != nil {
			return nil, fmt.Errorf("id %s %s: %w", flag, name, err)
		}

		var vals []uint32

		for _, f := range strings.Fields(string(bytes.TrimSpace(out))) {
			n, err := strconv.ParseUint(f, 10, 32)
			if err != nil {
				return nil, fmt.Errorf("unexpected output of id: %q", f)
			}

			vals = append(vals, uint32(n))
		}

		return vals, nil
	}

	uids, err := num("-u")
	if err != nil || len(uids) != 1 {
		return identity{}, fmt.Errorf("account %q not found", name)
	}

	gids, err := num("-g")
	if err != nil || len(gids) != 1 {
		return identity{}, fmt.Errorf("account %q has no primary group", name)
	}

	groups, _ := num("-G")

	return identity{Name: name, UID: uids[0], GID: gids[0], Groups: groups}, nil
}
