package app

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/euskadi31/baremetal/internal/config"
	"github.com/euskadi31/baremetal/internal/controller"
	"github.com/euskadi31/baremetal/internal/github"
	"github.com/euskadi31/baremetal/internal/resources"
	"github.com/euskadi31/baremetal/internal/service"
	"github.com/euskadi31/baremetal/internal/storage"
)

type fakeChecker struct{ err error }

func (f fakeChecker) Check(context.Context, []string) error { return f.err }

type dirEntry struct {
	name string
	dir  bool
}

func (d dirEntry) Name() string               { return d.name }
func (d dirEntry) IsDir() bool                { return d.dir }
func (d dirEntry) Type() fs.FileMode          { return 0 }
func (d dirEntry) Info() (fs.FileInfo, error) { return nil, errors.New("unused") }

var fixedNow = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

// goodEnv returns an environment in which every check passes on linux/amd64.
func goodEnv(t *testing.T) DoctorEnv {
	t.Helper()

	cfg, err := config.Parse([]byte(`
version: 1
github: {url: "https://github.com/o/r"}
data_dir: /data
pools:
  - {name: p1, os: linux, arch: amd64, executor: native, runner: {cpu: "2", memory: 4GiB, disk: 20GiB}}
`))
	if err != nil {
		t.Fatal(err)
	}

	files := map[string]bool{filepath.FromSlash("/data/cache/runner/v2.1.0/linux-amd64/.verified"): true}

	return DoctorEnv{
		GOOS: "linux", GOARCH: "amd64", Cfg: cfg, CfgPath: "/data/config.yaml",
		Now: func() time.Time { return fixedNow }, Getenv: func(string) string { return "" },
		Run: func(_ context.Context, argv ...string) (string, error) {
			if argv[0] == "ldconfig" {
				return "libicuuc.so.72 (libc6,x86-64) => /lib/libicuuc.so.72", nil
			}

			return "", fmt.Errorf("unexpected command %v", argv)
		},
		LookPath:    func(string) (string, error) { return "/bin/x", nil },
		WritableDir: func(string) error { return nil },
		DiskFree:    func(string) (resources.Bytes, error) { return 500 * resources.GiB, nil },
		ReadDir: func(p string) ([]os.DirEntry, error) {
			if p == filepath.FromSlash("/data/cache/runner") {
				return []os.DirEntry{dirEntry{name: "v2.1.0", dir: true}}, nil
			}

			return nil, os.ErrNotExist
		},
		ReadFile: func(string) ([]byte, error) { return nil, os.ErrNotExist },
		Exists:   func(p string) bool { return files[p] },
		GitHub:   func(*config.Config) (DoctorChecker, error) { return fakeChecker{}, nil },
		Reach:    func(context.Context) error { return nil },
		Dial:     func(context.Context, string) error { return nil },
		Executors: func(context.Context, *config.Config) map[string]error {
			return map[string]error{"native": nil}
		},
		ServiceStatus: func(context.Context) (service.Status, error) { return service.Status{State: service.StateRunning}, nil },
	}
}

func byName(rs []CheckResult, name string) *CheckResult {
	for i := range rs {
		if rs[i].Name == name {
			return &rs[i]
		}
	}

	return nil
}

func TestDoctorAllGood(t *testing.T) {
	t.Parallel()

	// Credentials come from a real file so secrets.Load passes.
	env := goodEnv(t)
	tok := filepath.Join(t.TempDir(), "tok")
	_ = os.WriteFile(tok, []byte("x"), 0o600)
	env.Cfg.GitHub.Auth.TokenFile = tok

	rs := RunDoctor(context.Background(), env)
	if DoctorFailed(rs) {
		t.Fatalf("%+v", rs)
	}

	for _, r := range rs {
		if r.Status != StatusOK {
			t.Errorf("unexpected non-ok: %+v", r)
		}
	}

	for _, n := range []string{"configuration", "platform", "data directory", "disk space", "github credentials", "github connectivity", "runner distribution", "executor native", "runner dependencies", "systemd", "controller exposure", "service"} {
		if byName(rs, n) == nil {
			t.Errorf("missing check %q", n)
		}
	}
}

func TestDoctorConfigProblems(t *testing.T) {
	t.Parallel()

	env := goodEnv(t)
	env.Cfg, env.CfgErr = nil, fmt.Errorf("read config: %w", os.ErrNotExist)

	rs := RunDoctor(context.Background(), env)
	if r := byName(rs, "configuration"); r == nil || r.Status != StatusFail || !strings.Contains(r.Fix, "baremetal init") {
		t.Fatalf("%+v", rs)
	}

	// Platform checks still run without a config.
	if byName(rs, "platform") == nil || byName(rs, "github credentials") != nil {
		t.Fatalf("%+v", rs)
	}

	env = goodEnv(t)
	env.Cfg, env.CfgErr = nil, errors.New("yaml: unknown field bogus")

	if r := byName(RunDoctor(context.Background(), env), "configuration"); r.Status != StatusFail || !strings.Contains(r.Detail, "bogus") {
		t.Fatalf("%+v", r)
	}

	env = goodEnv(t)
	env.Cfg.Node.MaxRunners = -1

	r := byName(RunDoctor(context.Background(), env), "configuration")
	if r.Status != StatusFail || !strings.Contains(r.Detail, "node.max_runners") {
		t.Fatalf("%+v", r)
	}

	// A pools[].max_runners from an earlier release is ignored: a warning,
	// not a failure.
	env = goodEnv(t)
	env.Cfg.Pools[0].LegacyMaxRunners = 2

	var warned bool

	for _, r := range RunDoctor(context.Background(), env) {
		if r.Name == "configuration" && r.Status == StatusFail {
			t.Fatalf("legacy max_runners must not fail: %+v", r)
		}

		warned = warned || (r.Name == "configuration" && r.Status == StatusWarn && strings.Contains(r.Detail, "pools[0].max_runners"))
	}

	if !warned {
		t.Fatal("legacy max_runners must be reported")
	}
}

func TestDoctorPlatformUnsupported(t *testing.T) {
	t.Parallel()

	env := goodEnv(t)
	env.GOOS, env.GOARCH = "freebsd", "amd64"

	if r := byName(RunDoctor(context.Background(), env), "platform"); r.Status != StatusFail {
		t.Fatalf("%+v", r)
	}
}

func TestDoctorDataDirAndDisk(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		mutate func(*DoctorEnv)
		check  string
		want   CheckStatus
	}{
		{"not writable", func(e *DoctorEnv) { e.WritableDir = func(string) error { return errors.New("read-only file system") } }, "data directory", StatusFail},
		{"disk nearly full", func(e *DoctorEnv) {
			e.DiskFree = func(string) (resources.Bytes, error) { return resources.MiB * 100, nil }
		}, "disk space", StatusFail},
		{"disk below reserve", func(e *DoctorEnv) {
			// A 20GiB runner plus the automatic reserve (a fifth of 22GiB) does not fit.
			e.DiskFree = func(string) (resources.Bytes, error) { return 22 * resources.GiB, nil }
		}, "disk space", StatusWarn},
		{"disk probe error", func(e *DoctorEnv) {
			e.DiskFree = func(string) (resources.Bytes, error) { return 0, errors.New("statfs") }
		}, "disk space", StatusWarn},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			env := goodEnv(t)
			tt.mutate(&env)

			r := byName(RunDoctor(context.Background(), env), tt.check)
			if r == nil || r.Status != tt.want || (r.Status != StatusOK && r.Fix == "") {
				t.Fatalf("%+v", r)
			}
		})
	}
}

func TestDoctorGitHub(t *testing.T) {
	t.Parallel()

	tokDir := t.TempDir()
	good := filepath.Join(tokDir, "tok")
	_ = os.WriteFile(good, []byte("x"), 0o600)

	t.Run("missing token", func(t *testing.T) {
		t.Parallel()

		env := goodEnv(t)
		env.Cfg.GitHub.Auth.TokenFile = filepath.Join(tokDir, "nope")

		if r := byName(RunDoctor(context.Background(), env), "github credentials"); r.Status != StatusFail || !strings.Contains(r.Fix, "baremetal init") {
			t.Fatalf("%+v", r)
		}
	})

	t.Run("insecure token file", func(t *testing.T) {
		t.Parallel()

		if runtime.GOOS == "windows" {
			t.Skip("file mode bits are not enforced on Windows (ACLs are not checked)")
		}

		env := goodEnv(t)
		open := filepath.Join(tokDir, "open")
		_ = os.WriteFile(open, []byte("x"), 0o644) //nolint:gosec // intentionally insecure fixture

		env.Cfg.GitHub.Auth.TokenFile = open

		if r := byName(RunDoctor(context.Background(), env), "github credentials"); r.Status != StatusFail || !strings.Contains(r.Fix, "chmod 600") {
			t.Fatalf("%+v", r)
		}
	})

	t.Run("rejected token explains permissions", func(t *testing.T) {
		t.Parallel()

		env := goodEnv(t)
		env.Cfg.GitHub.Auth.TokenFile = good
		env.GitHub = func(*config.Config) (DoctorChecker, error) {
			return fakeChecker{fmt.Errorf("x: %w", github.ErrAuth)}, nil
		}

		r := byName(RunDoctor(context.Background(), env), "github credentials")
		if r.Status != StatusFail || !strings.Contains(r.Fix, "Administration") || !strings.Contains(r.Fix, "admin:org") {
			t.Fatalf("%+v", r)
		}
	})

	t.Run("transient error only warns", func(t *testing.T) {
		t.Parallel()

		env := goodEnv(t)
		env.Cfg.GitHub.Auth.TokenFile = good
		env.GitHub = func(*config.Config) (DoctorChecker, error) { return fakeChecker{errors.New("timeout")}, nil }

		if r := byName(RunDoctor(context.Background(), env), "github credentials"); r.Status != StatusWarn {
			t.Fatalf("%+v", r)
		}
	})

	t.Run("client construction failure", func(t *testing.T) {
		t.Parallel()

		env := goodEnv(t)
		env.Cfg.GitHub.Auth.TokenFile = good
		env.GitHub = func(*config.Config) (DoctorChecker, error) { return nil, errors.New("bad creds") }

		if r := byName(RunDoctor(context.Background(), env), "github credentials"); r.Status != StatusFail {
			t.Fatalf("%+v", r)
		}
	})

	t.Run("unreachable api", func(t *testing.T) {
		t.Parallel()

		env := goodEnv(t)
		env.Cfg.GitHub.Auth.TokenFile = good
		env.Reach = func(context.Context) error { return errors.New("no route") }

		if r := byName(RunDoctor(context.Background(), env), "github connectivity"); r.Status != StatusWarn || r.Fix == "" {
			t.Fatalf("%+v", r)
		}
	})

	t.Run("app auth key", func(t *testing.T) {
		t.Parallel()

		env := goodEnv(t)
		env.Cfg.GitHub.Auth = config.AuthConfig{Type: "app", App: config.GitHubAppAuth{PrivateKeyFile: filepath.Join(tokDir, "missing.pem")}}

		if r := byName(RunDoctor(context.Background(), env), "github credentials"); r.Status != StatusFail {
			t.Fatalf("%+v", r)
		}
	})

	t.Run("api check can be skipped", func(t *testing.T) {
		t.Parallel()

		env := goodEnv(t)
		env.Cfg.GitHub.Auth.TokenFile = good
		env.GitHub, env.Reach = nil, nil

		if r := byName(RunDoctor(context.Background(), env), "github credentials"); r.Status != StatusOK {
			t.Fatalf("%+v", r)
		}
	})
}

func TestDoctorRunnerDistAndExecutors(t *testing.T) {
	t.Parallel()

	env := goodEnv(t)
	env.Exists = func(string) bool { return false }

	if r := byName(RunDoctor(context.Background(), env), "runner distribution"); r.Status != StatusWarn || r.Fix == "" {
		t.Fatalf("%+v", r)
	}

	env = goodEnv(t)
	env.Cfg.Pools = append(env.Cfg.Pools, config.Pool{Name: "c", OS: "linux", Arch: "amd64", Executor: "container", Image: "x", Runner: env.Cfg.Pools[0].Runner})
	env.Executors = func(context.Context, *config.Config) map[string]error {
		return map[string]error{"native": nil, "container": errors.New("cannot connect to the Docker daemon")}
	}

	rs := RunDoctor(context.Background(), env)
	if r := byName(rs, "executor container"); r.Status != StatusFail || !strings.Contains(r.Fix, "Docker") || !strings.Contains(r.Detail, "Docker daemon") {
		t.Fatalf("%+v", r)
	}

	if r := byName(rs, "executor native"); r.Status != StatusOK {
		t.Fatalf("%+v", r)
	}

	// Not built into this binary.
	env.Executors = func(context.Context, *config.Config) map[string]error { return map[string]error{"native": nil} }

	if r := byName(RunDoctor(context.Background(), env), "executor container"); r.Status != StatusFail || !strings.Contains(r.Detail, "not available in this build") {
		t.Fatalf("%+v", r)
	}
}

func TestDoctorOSSpecific(t *testing.T) {
	t.Parallel()

	t.Run("linux without libicu", func(t *testing.T) {
		t.Parallel()

		env := goodEnv(t)
		env.Run = func(context.Context, ...string) (string, error) { return "libc.so.6", nil }
		env.LookPath = func(string) (string, error) { return "", errors.New("not found") }

		rs := RunDoctor(context.Background(), env)
		if r := byName(rs, "runner dependencies"); r.Status != StatusFail || !strings.Contains(r.Fix, "apt-get") {
			t.Fatalf("%+v", r)
		}

		if r := byName(rs, "systemd"); r.Status != StatusWarn {
			t.Fatalf("%+v", r)
		}
	})

	t.Run("linux ldconfig missing", func(t *testing.T) {
		t.Parallel()

		env := goodEnv(t)
		env.Run = func(context.Context, ...string) (string, error) { return "", errors.New("no such file") }

		if r := byName(RunDoctor(context.Background(), env), "runner dependencies"); r.Status != StatusWarn {
			t.Fatalf("%+v", r)
		}
	})

	t.Run("macOS", func(t *testing.T) {
		t.Parallel()

		env := goodEnv(t)
		env.GOOS, env.GOARCH = "darwin", "arm64"

		var responses = map[string]struct {
			out string
			err error
		}{
			"xcode-select": {"/Library/Developer/CommandLineTools", nil},
			"launchctl":    {"Background", nil},
		}

		env.Run = func(_ context.Context, argv ...string) (string, error) { r := responses[argv[0]]; return r.out, r.err }

		rs := RunDoctor(context.Background(), env)
		if r := byName(rs, "xcode command line tools"); r.Status != StatusOK {
			t.Fatalf("%+v", r)
		}

		if r := byName(rs, "gui session"); r.Status != StatusWarn || !strings.Contains(r.Fix, "LaunchAgent") {
			t.Fatalf("a non-Aqua session must explain the Simulator/Xcode caveat: %+v", r)
		}

		responses["launchctl"] = struct {
			out string
			err error
		}{"Aqua\n", nil}
		responses["xcode-select"] = struct {
			out string
			err error
		}{"", errors.New("exit 2")}
		env.LookPath = func(string) (string, error) { return "", errors.New("missing") }

		rs = RunDoctor(context.Background(), env)
		if byName(rs, "gui session").Status != StatusOK || byName(rs, "xcode command line tools").Status != StatusWarn || byName(rs, "caffeinate").Status != StatusWarn {
			t.Fatalf("%+v", rs)
		}

		responses["launchctl"] = struct {
			out string
			err error
		}{"", errors.New("x")}

		if byName(RunDoctor(context.Background(), env), "gui session").Status != StatusWarn {
			t.Fatal("launchctl failure")
		}
	})

	t.Run("windows", func(t *testing.T) {
		t.Parallel()

		env := goodEnv(t)
		env.GOOS = "windows"

		rs := RunDoctor(context.Background(), env)
		if r := byName(rs, "administrator rights"); r.Status != StatusWarn || !strings.Contains(r.Fix, "Administrator") {
			t.Fatalf("%+v", r)
		}

		if r := byName(rs, "interactive desktop"); r == nil || !strings.Contains(r.Detail, "session 0") {
			t.Fatalf("%+v", r)
		}

		env.Elevated = true

		if byName(RunDoctor(context.Background(), env), "administrator rights").Status != StatusOK {
			t.Fatal("elevated shell is ok")
		}
	})
}

func TestDoctorControllerExposure(t *testing.T) {
	t.Parallel()

	tests := []struct {
		listen, mode string
		want         CheckStatus
	}{
		{"127.0.0.1:7443", "controller", StatusOK},
		{"localhost:7443", "controller", StatusOK},
		{"[::1]:7443", "controller", StatusOK},
		{"0.0.0.0:7443", "controller", StatusWarn},
		{"10.0.0.5:7443", "standalone", StatusWarn},
	}

	for _, tt := range tests {
		env := goodEnv(t)
		env.Cfg.Controller.Listen, env.Cfg.Mode = tt.listen, tt.mode

		r := byName(RunDoctor(context.Background(), env), "controller exposure")
		if r == nil || r.Status != tt.want {
			t.Errorf("%s/%s: %+v", tt.listen, tt.mode, r)
		}
	}
}

func makeCert(t *testing.T, notBefore, notAfter time.Time) []byte {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "node"}, NotBefore: notBefore, NotAfter: notAfter,
	}, &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "node"}}, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}

	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestDoctorNodeCertificates(t *testing.T) {
	t.Parallel()

	setup := func(certs map[string][]byte, mode string) DoctorEnv {
		env := goodEnv(t)
		env.Cfg.Mode = mode

		if mode == config.ModeAgent {
			env.Cfg.Agent.Controller = "10.0.0.1:7443"
		}

		var entries []os.DirEntry
		for n := range certs {
			entries = append(entries, dirEntry{name: n})
		}

		entries = append(entries, dirEntry{name: "key.pem.d", dir: true}, dirEntry{name: "notes.txt"})
		prev := env.ReadDir
		env.ReadDir = func(p string) ([]os.DirEntry, error) {
			if p == filepath.FromSlash("/data/pki") {
				return entries, nil
			}

			return prev(p)
		}
		env.ReadFile = func(p string) ([]byte, error) {
			if b, ok := certs[filepath.Base(p)]; ok {
				return b, nil
			}

			return nil, errors.New("denied")
		}

		return env
	}

	valid := makeCert(t, fixedNow.Add(-time.Hour), fixedNow.Add(200*24*time.Hour))
	soon := makeCert(t, fixedNow.Add(-time.Hour), fixedNow.Add(10*24*time.Hour))
	expired := makeCert(t, fixedNow.Add(-48*time.Hour), fixedNow.Add(-time.Hour))
	future := makeCert(t, fixedNow.Add(time.Hour), fixedNow.Add(24*time.Hour))

	tests := []struct {
		name  string
		certs map[string][]byte
		want  CheckStatus
		match string
	}{
		{"valid", map[string][]byte{"node.crt": valid}, StatusOK, "valid until"},
		{"expiring soon", map[string][]byte{"node.crt": soon}, StatusWarn, "expires on"},
		{"expired", map[string][]byte{"node.crt": expired}, StatusFail, "expired on"},
		{"not yet valid", map[string][]byte{"node.crt": future}, StatusFail, "not valid before"},
		{"garbage", map[string][]byte{"node.crt": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("junk")})}, StatusFail, "unparseable"},
	}

	for _, tt := range tests {
		rs := RunDoctor(context.Background(), setup(tt.certs, config.ModeController))
		r := byName(rs, "certificate node.crt")

		if r == nil || r.Status != tt.want || !strings.Contains(r.Detail, tt.match) {
			t.Errorf("%s: %+v", tt.name, r)
		}
	}

	// Agent mode: no pki dir, no certs, unreachable controller.
	env := goodEnv(t)
	env.Cfg.Mode, env.Cfg.Agent.Controller = config.ModeAgent, "10.0.0.1:7443"

	if r := byName(RunDoctor(context.Background(), env), "node certificate"); r == nil || r.Status != StatusFail || !strings.Contains(r.Fix, "baremetal join") {
		t.Fatalf("%+v", r)
	}

	env = setup(map[string][]byte{"other.pem": []byte("not pem")}, config.ModeAgent)
	env.Dial = func(context.Context, string) error { return errors.New("connection refused") }
	rs := RunDoctor(context.Background(), env)

	if r := byName(rs, "node certificate"); r == nil || r.Status != StatusFail {
		t.Fatalf("%+v", rs)
	}

	if r := byName(rs, "controller reachability"); r == nil || r.Status != StatusFail || !strings.Contains(r.Fix, "firewalls") {
		t.Fatalf("%+v", rs)
	}

	env = setup(map[string][]byte{"node.crt": valid}, config.ModeAgent)
	if r := byName(RunDoctor(context.Background(), env), "controller reachability"); r == nil || r.Status != StatusOK {
		t.Fatalf("%+v", r)
	}

	// Distributed mode not in use: no pki dir is fine.
	if byName(RunDoctor(context.Background(), goodEnv(t)), "node certificate") != nil {
		t.Fatal("no pki check expected in standalone mode without certificates")
	}

	// Unreadable file is reported.
	env = setup(map[string][]byte{"node.crt": valid}, config.ModeController)
	env.ReadFile = func(string) ([]byte, error) { return nil, errors.New("permission denied") }

	if r := byName(RunDoctor(context.Background(), env), "certificate node.crt"); r == nil || r.Status != StatusFail {
		t.Fatalf("%+v", r)
	}
}

func TestDoctorService(t *testing.T) {
	t.Parallel()

	tests := []struct {
		st   service.State
		err  error
		want CheckStatus
	}{
		{service.StateRunning, nil, StatusOK}, {service.StateNotInstalled, nil, StatusWarn}, {service.StateFailed, nil, StatusFail},
		{service.StateStopped, nil, StatusWarn}, {service.StateUnknown, errors.New("no bus"), StatusWarn},
	}

	for _, tt := range tests {
		env := goodEnv(t)
		env.ServiceStatus = func(context.Context) (service.Status, error) { return service.Status{State: tt.st}, tt.err }

		if r := byName(RunDoctor(context.Background(), env), "service"); r == nil || r.Status != tt.want {
			t.Errorf("%v: %+v", tt.st, r)
		}
	}

	env := goodEnv(t)
	env.ServiceStatus = nil

	if byName(RunDoctor(context.Background(), env), "service") != nil {
		t.Fatal("no service check without a status func")
	}
}

func TestDoctorResultsAreJSONSerializable(t *testing.T) {
	t.Parallel()

	b, err := json.Marshal(RunDoctor(context.Background(), goodEnv(t)))
	if err != nil || !strings.Contains(string(b), `"status":"ok"`) {
		t.Fatalf("%s %v", b, err)
	}
}

func TestWaitForController(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg := &config.Config{DataDir: dir}
	cfg.ApplyDefaults()

	// No database yet.
	err := WaitForController(context.Background(), cfg, 30*time.Millisecond, 10*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "no controller state") {
		t.Fatalf("%v", err)
	}

	s, err := storage.Open(context.Background(), DBPath(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	publish := func(st controller.Status) {
		raw, _ := json.Marshal(st)
		if err := s.SetMeta(context.Background(), controller.StatusMetaKey, string(raw)); err != nil {
			t.Fatal(err)
		}
	}

	// Connected pools → success.
	publish(controller.Status{UpdatedAt: time.Now(), Pools: []controller.PoolStatus{{Name: "p", GitHubConnected: true}}})

	if err := WaitForController(context.Background(), cfg, time.Second, 10*time.Millisecond); err != nil {
		t.Fatal(err)
	}

	for name, st := range map[string]controller.Status{
		"stale":        {UpdatedAt: time.Now().Add(-time.Hour), Pools: []controller.PoolStatus{{Name: "p", GitHubConnected: true}}},
		"disconnected": {UpdatedAt: time.Now(), Pools: []controller.PoolStatus{{Name: "p", GitHubError: "401 bad credentials"}}},
		"no pools":     {UpdatedAt: time.Now()},
	} {
		publish(st)

		err := WaitForController(context.Background(), cfg, 30*time.Millisecond, 10*time.Millisecond)
		if err == nil {
			t.Errorf("%s: want error", name)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := WaitForController(ctx, cfg, time.Minute, time.Hour); !errors.Is(err, context.Canceled) && err == nil {
		t.Fatalf("%v", err)
	}
}

func TestRealDoctorEnvHelpers(t *testing.T) {
	cfg := &config.Config{DataDir: t.TempDir()}
	cfg.ApplyDefaults()

	env := RealDoctorEnv(cfg, nil, "/x/config.yaml", BuildInfo{Version: "t"}, true, nil)

	dir := filepath.Join(t.TempDir(), "new", "dir")
	if err := env.WritableDir(dir); err != nil {
		t.Fatal(err)
	}

	if free, err := env.DiskFree(dir); err != nil || free <= 0 {
		t.Fatalf("%v %v", free, err)
	}

	if !env.Exists(dir) || env.Exists(filepath.Join(dir, "nope")) {
		t.Fatal("Exists")
	}

	if _, err := env.ReadDir(dir); err != nil {
		t.Fatal(err)
	}

	if _, err := env.ReadFile(filepath.Join(dir, "nope")); err == nil {
		t.Fatal("ReadFile")
	}

	if out, err := env.Run(context.Background(), "go", "version"); err != nil || !strings.Contains(out, "go version") {
		t.Fatalf("%q %v", out, err)
	}

	// Dial succeeds against a local listener and fails for a closed port.
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	if err := env.Dial(context.Background(), ln.Addr().String()); err != nil {
		t.Fatal(err)
	}

	addr := ln.Addr().String()
	_ = ln.Close()

	if err := env.Dial(context.Background(), addr); err == nil {
		t.Fatal("closed port must fail")
	}

	// The GitHub client factory validates credentials without any network access.
	cfg.GitHub = config.GitHubConfig{URL: "https://github.com/o/r", Auth: config.AuthConfig{Type: "pat", TokenFile: filepath.Join(t.TempDir(), "missing")}}

	if _, err := env.GitHub(cfg); err == nil {
		t.Fatal("missing token must be an error")
	}
}
