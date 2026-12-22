package service

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

type fakeRunner struct {
	calls [][]string
	fail  map[string]error // key: space-joined argv
	out   map[string]string
}

func (f *fakeRunner) Run(_ context.Context, argv []string) ([]byte, error) {
	f.calls = append(f.calls, argv)
	key := strings.Join(argv, " ")

	return []byte(f.out[key]), f.fail[key]
}

func (f *fakeRunner) ran() []string {
	var out []string
	for _, c := range f.calls {
		out = append(out, strings.Join(c, " "))
	}

	return out
}

func baseSpec() Spec {
	return Spec{Name: "baremetal", Exec: "/usr/local/bin/baremetal", Args: []string{"run", "--config", "/var/lib/baremetal/config.yaml"},
		WorkDir: "/var/lib/baremetal", DataDir: "/var/lib/baremetal", StopGrace: 30 * time.Second}
}

func mustNorm(t *testing.T, s Spec) Spec {
	t.Helper()

	n, err := s.Normalize()
	if err != nil {
		t.Fatal(err)
	}

	return n
}

const goldenSystemUnit = `[Unit]
Description=Autoscales ephemeral GitHub Actions runners on this machine (https://baremetal.tools)
Documentation=https://baremetal.tools
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=baremetal
Group=baremetal
WorkingDirectory=/var/lib/baremetal
ExecStart=/usr/local/bin/baremetal run --config /var/lib/baremetal/config.yaml
Environment=HOME=/var/lib/baremetal
Restart=on-failure
RestartSec=5
KillMode=mixed
KillSignal=SIGTERM
TimeoutStopSec=120
SyslogIdentifier=baremetal
LimitNOFILE=1048576
TasksMax=infinity
OOMPolicy=continue

[Install]
WantedBy=multi-user.target
`

func TestRenderUnitGoldenSystem(t *testing.T) {
	t.Parallel()

	sp := baseSpec()
	sp.RunAs = "baremetal"
	sp.Env = map[string]string{"HOME": "/var/lib/baremetal"}

	if got := RenderUnit(mustNorm(t, sp)); got != goldenSystemUnit {
		t.Fatalf("unit mismatch:\n%s", got)
	}
}

func TestRenderUnitUserScopeAndQuoting(t *testing.T) {
	t.Parallel()

	sp := baseSpec()
	sp.UserMode = true
	sp.RunAs = "ignored-in-user-scope"
	sp.Exec = "/opt/my tools/baremetal"
	sp.Env = map[string]string{"B": "two words", "A": `q"uote`}
	got := RenderUnit(mustNorm(t, sp))

	for _, want := range []string{
		`ExecStart="/opt/my tools/baremetal" run --config /var/lib/baremetal/config.yaml`,
		`Environment="A=q\"uote"`, `Environment="B=two words"`, "WantedBy=default.target",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}

	if strings.Contains(got, "User=") {
		t.Error("user scope must not set User=")
	}

	if strings.Index(got, `Environment="A=`) > strings.Index(got, `Environment="B=`) {
		t.Error("environment must be sorted for deterministic output")
	}
}

func TestSystemdQuote(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]string{"plain": "plain", "": `""`, "a b": `"a b"`, `a\b`: `"a\\b"`, "100%": `"100%%"`, "$HOME": `"$$HOME"`} {
		if got := systemdQuote(in); got != want {
			t.Errorf("%q → %q, want %q", in, got, want)
		}
	}
}

func TestSystemdPlans(t *testing.T) {
	t.Parallel()

	m, _ := New("linux", Options{Home: "/home/ci", Username: "ci"})

	t.Run("system install", func(t *testing.T) {
		t.Parallel()

		acts, err := m.Plan(OpInstall, baseSpec())
		if err != nil {
			t.Fatal(err)
		}

		var kinds []string
		for _, a := range acts {
			kinds = append(kinds, string(a.Kind)+":"+a.Path+strings.Join(a.Argv, " "))
			if a.Elevation == "" {
				t.Errorf("system action without elevation note: %+v", a)
			}
		}

		want := []string{
			"exec:useradd --system --create-home --home-dir /var/lib/baremetal --shell /usr/sbin/nologin baremetal",
			"mkdir:/var/lib/baremetal", "exec:chown -R baremetal:baremetal /var/lib/baremetal",
			"write-file:/etc/systemd/system/baremetal.service", "exec:systemctl daemon-reload", "exec:systemctl enable baremetal.service",
		}
		if strings.Join(kinds, "|") != strings.Join(want, "|") {
			t.Fatalf("plan:\n%s\nwant:\n%s", strings.Join(kinds, "\n"), strings.Join(want, "\n"))
		}

		// Account creation is skipped when it exists; jobs never default to root.
		if got := strings.Join(acts[0].Unless, " "); got != "id -u baremetal" {
			t.Fatalf("unless=%q", got)
		}

		if !strings.Contains(acts[3].Content, "User=baremetal") {
			t.Fatal("system unit must run as the dedicated account")
		}
	})

	t.Run("user install", func(t *testing.T) {
		t.Parallel()

		sp := baseSpec()
		sp.UserMode = true
		acts, _ := m.Plan(OpInstall, sp)

		for _, a := range acts {
			if a.Elevation != "" {
				t.Errorf("user scope must not need elevation: %+v", a)
			}
		}

		if acts[0].Path != "/home/ci/.config/systemd/user/baremetal.service" {
			t.Fatalf("path %s", acts[0].Path)
		}

		last := acts[len(acts)-1]
		if strings.Join(last.Argv, " ") != "loginctl enable-linger ci" || !last.IgnoreError {
			t.Fatalf("linger action: %+v", last)
		}
	})

	t.Run("control and uninstall", func(t *testing.T) {
		t.Parallel()

		sp := baseSpec()
		sp.UserMode = true

		for op, want := range map[Op]string{
			OpStart: "systemctl --user start baremetal.service", OpStop: "systemctl --user stop baremetal.service",
			OpRestart: "systemctl --user restart baremetal.service",
		} {
			acts, err := m.Plan(op, sp)
			if err != nil || strings.Join(acts[0].Argv, " ") != want {
				t.Errorf("%s: %v %v", op, acts, err)
			}
		}

		acts, _ := m.Plan(OpUninstall, sp)
		if len(acts) != 4 || acts[2].Kind != KindRemove || !acts[0].IgnoreError {
			t.Fatalf("%+v", acts)
		}
	})

	if _, err := m.Plan("bogus", baseSpec()); err == nil {
		t.Fatal("unknown op")
	}

	if _, err := m.Plan(OpInstall, Spec{Name: "bad name!"}); err == nil {
		t.Fatal("invalid name")
	}
}

func TestParseSystemdShow(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in   string
		want State
		inst bool
		en   bool
		pid  int
	}{
		{"LoadState=loaded\nActiveState=active\nUnitFileState=enabled\nMainPID=42\n", StateRunning, true, true, 42},
		{"LoadState=loaded\nActiveState=inactive\nUnitFileState=disabled\nMainPID=0\n", StateStopped, true, false, 0},
		{"LoadState=loaded\nActiveState=failed\nUnitFileState=enabled\n", StateFailed, true, true, 0},
		{"LoadState=not-found\nActiveState=inactive\n", StateNotInstalled, false, false, 0},
		{"", StateNotInstalled, false, false, 0},
		{"LoadState=loaded\nActiveState=weird\n", StateUnknown, true, false, 0},
	}

	for _, tt := range tests {
		st := ParseSystemdShow(tt.in)
		if st.State != tt.want || st.Installed != tt.inst || st.Enabled != tt.en || st.PID != tt.pid {
			t.Errorf("%q → %+v", tt.in, st)
		}
	}
}

func TestSystemdStatusUsesRunner(t *testing.T) {
	t.Parallel()

	m, _ := New("linux", Options{})
	r := &fakeRunner{out: map[string]string{
		"systemctl show baremetal.service --property=LoadState,ActiveState,UnitFileState,MainPID": "LoadState=loaded\nActiveState=active\nUnitFileState=enabled\nMainPID=7\n",
	}}

	st, err := m.Status(context.Background(), r, Spec{})
	if err != nil || st.State != StateRunning || st.PID != 7 {
		t.Fatalf("%+v %v", st, err)
	}

	r.fail = map[string]error{"systemctl --user show baremetal.service --property=LoadState,ActiveState,UnitFileState,MainPID": errors.New("no bus")}

	if _, err := m.Status(context.Background(), r, Spec{UserMode: true}); err == nil {
		t.Fatal("runner error must propagate")
	}
}

func TestRenderPlist(t *testing.T) {
	t.Parallel()

	sp := baseSpec()
	sp.UserMode = true
	sp.Exec = "/Users/ci/bin/baremetal"
	sp.Args = []string{"run", "--config", "/Users/ci/Library/Application Support/Baremetal/config.yaml"}
	sp.Env = map[string]string{"PATH": "/opt/homebrew/bin:/usr/bin", "X": `a&b<c>`}
	sp.LogFile = "/Users/ci/Library/Logs/baremetal.log"
	got := RenderPlist(mustNorm(t, sp))

	for _, want := range []string{
		"<key>Label</key>\n\t<string>tools.baremetal.baremetal</string>",
		"<string>/Users/ci/Library/Application Support/Baremetal/config.yaml</string>",
		"<key>RunAtLoad</key>\n\t<true/>", "<key>ThrottleInterval</key>\n\t<integer>30</integer>",
		"<key>ExitTimeOut</key>\n\t<integer>90</integer>", "a&amp;b&lt;c&gt;", "<key>StandardErrorPath</key>",
		"<key>SuccessfulExit</key>\n\t\t<false/>",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}

	if strings.Contains(got, "UserName") {
		t.Error("LaunchAgent must not set UserName")
	}

	if strings.Contains(got, "caffeinate") || strings.Contains(strings.ToLower(got), "pmset") {
		t.Error("service definitions must never touch sleep settings")
	}

	// The real macOS validator accepts it.
	if p, err := exec.LookPath("plutil"); err == nil && runtime.GOOS == "darwin" {
		f := filepath.Join(t.TempDir(), "x.plist")
		if err := os.WriteFile(f, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}

		if out, err := exec.Command(p, "-lint", f).CombinedOutput(); err != nil { //nolint:gosec // fixed tool, temp file
			t.Fatalf("plutil -lint: %v\n%s", err, out)
		}
	}
}

func TestLaunchdPlans(t *testing.T) {
	t.Parallel()

	m, _ := New("darwin", Options{Home: "/Users/ci", UID: 501})
	sp := baseSpec()
	sp.UserMode = true
	sp.LogFile = "/Users/ci/Library/Logs/Baremetal/baremetal.log"

	acts, err := m.Plan(OpInstall, sp)
	if err != nil {
		t.Fatal(err)
	}

	if acts[1].Path != "/Users/ci/Library/LaunchAgents/tools.baremetal.baremetal.plist" {
		t.Fatalf("%+v", acts[1])
	}

	for _, a := range acts {
		if a.Elevation != "" {
			t.Errorf("LaunchAgent must not need elevation: %+v", a)
		}
	}

	if strings.Join(acts[2].If, " ") != "launchctl print gui/501/tools.baremetal.baremetal" {
		t.Fatalf("reload must be conditional on being loaded: %+v", acts[2])
	}

	start, _ := m.Plan(OpStart, sp)
	if strings.Join(start[0].Argv, " ") != "launchctl bootstrap gui/501 /Users/ci/Library/LaunchAgents/tools.baremetal.baremetal.plist" || len(start[0].Unless) == 0 {
		t.Fatalf("%+v", start)
	}

	stop, _ := m.Plan(OpStop, sp)
	if strings.Join(stop[0].Argv, " ") != "launchctl bootout gui/501/tools.baremetal.baremetal" {
		t.Fatalf("%+v", stop)
	}

	if acts[3].Kind != KindWait || acts[2].Once == "" || acts[4].Once != acts[2].Once {
		t.Fatalf("reload must wait for the unload and load on the answer from before it: %+v", acts[2:])
	}

	restart, _ := m.Plan(OpRestart, sp)
	if len(restart) != 2 || strings.Join(restart[0].Argv, " ") != "launchctl kickstart -k gui/501/tools.baremetal.baremetal" ||
		len(restart[0].If) == 0 || len(restart[1].Unless) == 0 {
		t.Fatalf("restart must restart in place, and only load a service that is not loaded: %+v", restart)
	}

	un, _ := m.Plan(OpUninstall, sp)
	if len(un) != 3 || un[1].Kind != KindWait || un[2].Kind != KindRemove {
		t.Fatalf("%+v", un)
	}
}

func TestLaunchDaemonRequiresRunAsAndRoot(t *testing.T) {
	t.Parallel()

	m, _ := New("darwin", Options{Home: "/Users/ci", UID: 501})
	sp := baseSpec()

	if _, err := m.Plan(OpInstall, sp); err == nil || !strings.Contains(err.Error(), "--run-as") {
		t.Fatalf("daemon without run-as must be refused: %v", err)
	}

	sp.RunAs = "ci-runner"
	acts, err := m.Plan(OpInstall, sp)

	if err != nil {
		t.Fatal(err)
	}

	for _, a := range acts {
		if a.Elevation == "" {
			t.Errorf("daemon action must declare elevation: %+v", a)
		}
	}

	if !strings.Contains(RenderPlist(mustNorm(t, sp)), "<key>UserName</key>\n\t<string>ci-runner</string>") {
		t.Fatal("daemon plist must drop privileges with UserName")
	}

	if !strings.Contains(strings.Join(acts[len(acts)-1].Argv, " "), "bootstrap system ") {
		t.Fatalf("%+v", acts[len(acts)-1])
	}
}

func TestParseLaunchctlPrintAndStatus(t *testing.T) {
	t.Parallel()

	st := ParseLaunchctlPrint("tools.baremetal = {\n\tstate = running\n\tpid = 99\n}\n")
	if st.State != StateRunning || st.PID != 99 {
		t.Fatalf("%+v", st)
	}

	if st := ParseLaunchctlPrint("\tstate = waiting\n"); st.State != StateStopped {
		t.Fatalf("%+v", st)
	}

	m, _ := New("darwin", Options{Home: t.TempDir(), UID: 1})
	r := &fakeRunner{fail: map[string]error{"launchctl print gui/1/tools.baremetal.baremetal": errors.New("not found")}}

	if st, _ := m.Status(context.Background(), r, Spec{UserMode: true}); st.State != StateNotInstalled {
		t.Fatalf("%+v", st)
	}
}

func TestLaunchdStatusInstalledNotLoaded(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	p := filepath.Join(home, "Library", "LaunchAgents", "tools.baremetal.baremetal.plist")

	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil { //nolint:gosec // test dir
		t.Fatal(err)
	}

	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	m, _ := New("darwin", Options{Home: home, UID: 1})
	r := &fakeRunner{fail: map[string]error{"launchctl print gui/1/tools.baremetal.baremetal": errors.New("nope")}}

	st, _ := m.Status(context.Background(), r, Spec{UserMode: true})
	if st.State != StateStopped || !st.Installed {
		t.Fatalf("%+v", st)
	}
}

func TestWindowsPlans(t *testing.T) {
	t.Parallel()

	m, err := New("windows", Options{})
	if err != nil {
		t.Fatal(err)
	}

	sp := Spec{Exec: `C:\Program Files\Baremetal\baremetal.exe`, Args: []string{"run", "--config", `C:\ProgramData\Baremetal\config.yaml`}, DataDir: `C:\ProgramData\Baremetal`}

	acts, err := m.Plan(OpInstall, sp)
	if err != nil {
		t.Fatal(err)
	}

	desc := acts[1].Describe()
	for _, want := range []string{`"baremetal"`, `NT SERVICE\baremetal`, `"C:\Program Files\Baremetal\baremetal.exe" run --config C:\ProgramData\Baremetal\config.yaml`, "Administrator"} {
		if !strings.Contains(desc, want) {
			t.Errorf("missing %q in %q", want, desc)
		}
	}

	if got := strings.Join(acts[2].Argv, " "); !strings.Contains(got, "icacls") || !strings.Contains(got, `NT SERVICE\baremetal:(OI)(CI)F`) {
		t.Fatalf("data dir ACL: %s", got)
	}

	if strings.Contains(strings.ToLower(desc), "localsystem") {
		t.Fatal("service must not default to LocalSystem")
	}

	// Executing off Windows reports unsupported instead of pretending to work.
	if runtime.GOOS != "windows" {
		err := Apply(context.Background(), []Action{acts[1]}, ApplyOptions{Elevated: true})
		if !errors.Is(err, ErrUnsupported) {
			t.Fatalf("got %v", err)
		}
	}

	for _, op := range []Op{OpUninstall, OpStart, OpStop, OpRestart} {
		if a, err := m.Plan(op, sp); err != nil || len(a) == 0 {
			t.Errorf("%s: %v", op, err)
		}
	}

	if _, err := m.Plan("bogus", sp); err == nil {
		t.Fatal("unknown op")
	}

	if st, err := m.Status(context.Background(), nil, sp); runtime.GOOS != "windows" && (!errors.Is(err, ErrUnsupported) || st.State != StateUnknown) {
		t.Fatalf("%+v %v", st, err)
	}
}

func TestApplyElevationIsCheckedUpFront(t *testing.T) {
	t.Parallel()

	r := &fakeRunner{}
	acts := []Action{
		{Kind: KindExec, Argv: []string{"echo", "first"}},
		{Kind: KindExec, Argv: []string{"systemctl", "enable", "x"}, Elevation: "needs root"},
	}

	err := Apply(context.Background(), acts, ApplyOptions{Runner: r})
	if !errors.Is(err, ErrNeedsElevation) || !strings.Contains(err.Error(), "needs root") {
		t.Fatalf("got %v", err)
	}

	if len(r.calls) != 0 {
		t.Fatalf("nothing may run when elevation is missing: %v", r.ran())
	}

	if err := Apply(context.Background(), acts, ApplyOptions{Runner: r, Elevated: true}); err != nil || len(r.calls) != 2 {
		t.Fatalf("%v %v", err, r.ran())
	}
}

func TestApplyConditionsAndErrors(t *testing.T) {
	t.Parallel()

	r := &fakeRunner{fail: map[string]error{"probe-fail": errors.New("x"), "boom": errors.New("kaboom")}}

	acts := []Action{
		{Kind: KindExec, Argv: []string{"never"}, Unless: []string{"probe-ok"}},  // probe succeeds → skipped
		{Kind: KindExec, Argv: []string{"runs"}, Unless: []string{"probe-fail"}}, // probe fails → runs
		{Kind: KindExec, Argv: []string{"skipped2"}, If: []string{"probe-fail"}}, // probe fails → skipped
		{Kind: KindExec, Argv: []string{"runs2"}, If: []string{"probe-ok"}},      // probe ok → runs
		{Kind: KindExec, Argv: []string{"boom"}, IgnoreError: true},              // tolerated
	}

	if err := Apply(context.Background(), acts, ApplyOptions{Runner: r}); err != nil {
		t.Fatal(err)
	}

	joined := strings.Join(r.ran(), ";")
	if strings.Contains(joined, "never") || strings.Contains(joined, "skipped2") || !strings.Contains(joined, "runs2") || !strings.Contains(joined, "runs;") {
		t.Fatalf("ran: %s", joined)
	}

	err := Apply(context.Background(), []Action{{Kind: KindExec, Argv: []string{"boom"}}}, ApplyOptions{Runner: r})
	if err == nil || !strings.Contains(err.Error(), "kaboom") {
		t.Fatalf("got %v", err)
	}

	if err := Apply(context.Background(), []Action{{Kind: "weird"}}, ApplyOptions{Runner: r}); err == nil {
		t.Fatal("unknown kind")
	}

	called := false
	if err := Apply(context.Background(), []Action{{Kind: KindFunc, Fn: func(context.Context) error { called = true; return nil }}}, ApplyOptions{}); err != nil || !called {
		t.Fatalf("%v %v", err, called)
	}
}

func TestApplyFilesystemActions(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	unit := filepath.Join(dir, "sub", "x.service")

	acts := []Action{
		{Kind: KindMkdir, Path: filepath.Join(dir, "d"), Mode: 0o700},
		{Kind: KindWriteFile, Path: unit, Mode: 0o644, Content: "one"},
		{Kind: KindWriteFile, Path: unit, Mode: 0o644, Content: "two"}, // idempotent update in place
	}

	if err := Apply(context.Background(), acts, ApplyOptions{}); err != nil {
		t.Fatal(err)
	}

	if b, _ := os.ReadFile(unit); string(b) != "two" {
		t.Fatalf("%q", b)
	}

	if err := Apply(context.Background(), []Action{{Kind: KindRemove, Path: unit}, {Kind: KindRemove, Path: unit}}, ApplyOptions{}); err != nil {
		t.Fatalf("removing twice must be fine: %v", err)
	}

	if _, err := os.Stat(unit); !os.IsNotExist(err) {
		t.Fatal("not removed")
	}
}

func TestApplyDryRunPrintsAndDoesNothing(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	p := filepath.Join(dir, "u.service")
	r := &fakeRunner{}

	var out bytes.Buffer

	acts := []Action{
		{Kind: KindWriteFile, Path: p, Mode: 0o644, Content: "[Unit]\nA=b\n", Elevation: "needs root"},
		{Kind: KindExec, Argv: []string{"systemctl", "enable", "x"}, Unless: []string{"id", "-u", "z"}},
		{Kind: KindRemove, Path: p}, {Kind: KindMkdir, Path: dir, Mode: 0o700},
		{Kind: KindFunc, Desc: "call the SCM", If: []string{"probe"}},
	}

	if err := Apply(context.Background(), acts, ApplyOptions{DryRun: true, Out: &out, Runner: r}); err != nil {
		t.Fatal(err)
	}

	s := out.String()
	for _, want := range []string{"write " + p + " (mode 0644)", "    | [Unit]", "requires elevation: needs root", "run: systemctl enable x (unless `id -u z` succeeds)", "remove " + p, "create directory", "call the SCM (only if `probe` succeeds)"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in:\n%s", want, s)
		}
	}

	if _, err := os.Stat(p); err == nil || len(r.calls) != 0 {
		t.Fatal("dry run must not touch anything")
	}
}

func TestNormalizeAndDefaults(t *testing.T) {
	t.Parallel()

	s, err := Spec{}.Normalize()
	if err != nil || s.Name != "baremetal" || s.StopGrace != 30*time.Second || s.DisplayName == "" || s.Description == "" {
		t.Fatalf("%+v %v", s, err)
	}

	if _, err := (Spec{Name: "1bad"}).Normalize(); err == nil {
		t.Fatal("name must start with a letter")
	}

	for _, tt := range []struct {
		goos string
		elev bool
		want bool
	}{{"linux", true, false}, {"linux", false, true}, {"darwin", true, true}, {"darwin", false, true}, {"windows", true, false}} {
		if got := DefaultUserMode(tt.goos, tt.elev); got != tt.want {
			t.Errorf("%s/%v: %v", tt.goos, tt.elev, got)
		}
	}

	if _, err := New("plan9", Options{}); !errors.Is(err, ErrUnsupported) {
		t.Fatal("unsupported platform")
	}

	if LabelFor("x") != "tools.baremetal.x" {
		t.Fatal("label")
	}
}

func TestExecRunner(t *testing.T) {
	t.Parallel()

	if _, err := ExecRunner().Run(context.Background(), nil); err == nil {
		t.Fatal("empty argv")
	}

	if runtime.GOOS == "windows" {
		return
	}

	out, err := ExecRunner().Run(context.Background(), []string{"echo", "$HOME; no shell"})
	if err != nil || strings.TrimSpace(string(out)) != "$HOME; no shell" {
		t.Fatalf("%q %v (arguments must not be shell-interpreted)", out, err)
	}
}

func TestLaunchDaemonOwnershipAndControl(t *testing.T) {
	t.Parallel()

	m, _ := New("darwin", Options{Home: "/Users/admin", UID: 0})
	sp := baseSpec()
	sp.UserMode, sp.RunAs, sp.DataDir = false, "ci", "/Users/ci/Library/Application Support/Baremetal"
	sp.LogFile = sp.DataDir + "/logs/launchd.log"

	acts, err := m.Plan(OpInstall, sp)
	if err != nil {
		t.Fatal(err)
	}

	found := false

	for _, a := range acts {
		if a.Kind == KindExec && strings.Join(a.Argv, " ") == "chown -R ci "+sp.DataDir {
			found = true
		}
	}

	if !found {
		t.Fatalf("the daemon's data directory must be handed to the run-as account: %+v", acts)
	}

	// Controlling an installed daemon does not need --run-as again.
	sp.RunAs = ""
	for _, op := range []Op{OpStart, OpStop, OpRestart, OpUninstall} {
		if _, err := m.Plan(op, sp); err != nil {
			t.Errorf("%s without --run-as: %v", op, err)
		}
	}

	if _, err := m.Plan(OpInstall, sp); err == nil {
		t.Error("installing a daemon without --run-as must be refused")
	}
}
