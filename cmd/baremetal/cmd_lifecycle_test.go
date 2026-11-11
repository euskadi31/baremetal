package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/euskadi31/baremetal/internal/storage"
)

func execRoot(t *testing.T, args ...string) (string, error) {
	t.Helper()

	root := newRootCmd()

	var out bytes.Buffer

	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs(args)

	err := root.ExecuteContext(context.Background())

	return out.String(), err
}

func TestResolveUserMode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		goos     string
		elevated bool
		f        scopeFlags
		want     bool
		wantErr  string
	}{
		{"linux normal user", "linux", false, scopeFlags{}, true, ""},
		{"linux root", "linux", true, scopeFlags{}, false, ""},
		{"linux root asks for user scope", "linux", true, scopeFlags{user: true}, true, ""},
		{"linux explicit system", "linux", false, scopeFlags{system: true}, false, ""},
		{"mac default is LaunchAgent even as root", "darwin", true, scopeFlags{}, true, ""},
		{"mac daemon", "darwin", true, scopeFlags{daemon: true}, false, ""},
		{"mac system alias", "darwin", false, scopeFlags{system: true}, false, ""},
		{"daemon on linux", "linux", true, scopeFlags{daemon: true}, false, "only applies to macOS"},
		{"both scopes", "linux", false, scopeFlags{user: true, system: true}, false, "mutually exclusive"},
		{"windows is machine-wide", "windows", true, scopeFlags{}, false, ""},
		{"windows user scope", "windows", true, scopeFlags{user: true}, false, "machine-wide"},
		{"plan9", "plan9", false, scopeFlags{}, false, "not supported"},
	}

	for _, tt := range tests {
		got, err := resolveUserMode(tt.goos, tt.elevated, tt.f)
		if tt.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("%s: %v", tt.name, err)
			}

			continue
		}

		if err != nil || got != tt.want {
			t.Errorf("%s: got %v, %v", tt.name, got, err)
		}
	}
}

func TestDefaultInitDataDir(t *testing.T) {
	t.Setenv("BAREMETAL_DATA_DIR", "")

	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

	tests := []struct {
		name                         string
		goos                         string
		elevated, noService, userSvc bool
		env                          map[string]string
		want                         string
	}{
		{"linux root service", "linux", true, false, false, nil, "/var/lib/baremetal"},
		{"windows service", "windows", true, false, false, map[string]string{"ProgramData": `C:\ProgramData`}, `C:\ProgramData` + string(filepath.Separator) + "Baremetal"},
		{"explicit env wins", "linux", true, false, false, map[string]string{"BAREMETAL_DATA_DIR": "/srv/bm"}, "/srv/bm"},
	}

	for _, tt := range tests {
		if got := defaultInitDataDir(tt.goos, tt.elevated, tt.noService, tt.userSvc, env(tt.env)); got != tt.want {
			t.Errorf("%s: %q want %q", tt.name, got, tt.want)
		}
	}

	// User scope, or no service: the per-user default.
	if got := defaultInitDataDir("linux", true, true, false, env(nil)); got == "/var/lib/baremetal" || got == "" {
		t.Errorf("--no-service must not use the system dir: %q", got)
	}

	if got := defaultInitDataDir("linux", true, false, true, env(nil)); got == "/var/lib/baremetal" {
		t.Errorf("user scope must not use the system dir: %q", got)
	}
}

func writeTestConfig(t *testing.T, dir string) string {
	t.Helper()

	path := filepath.Join(dir, "config.yaml")
	yml := "version: 1\ndata_dir: " + dir + "\ngithub: {url: \"https://github.com/o/r\"}\npools:\n" +
		"  - {name: bm-test, os: " + runtime.GOOS + ", arch: " + runtime.GOARCH + ", executor: native, runner: {cpu: \"1\", memory: 2GiB, disk: 5GiB}, max_runners: 1}\n"

	if err := os.WriteFile(path, []byte(yml), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

func TestServiceInstallDryRunChangesNothing(t *testing.T) {
	dir := t.TempDir()
	cfg := writeTestConfig(t, dir)

	for _, args := range [][]string{
		{"service", "install", "--dry-run", "--config", cfg},
		{"service", "start", "--dry-run", "--config", cfg},
		{"service", "stop", "--dry-run", "--config", cfg},
		{"service", "restart", "--dry-run", "--config", cfg},
		{"service", "uninstall", "--dry-run", "--config", cfg},
	} {
		out, err := execRoot(t, args...)
		if err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}

		if !strings.Contains(out, args[1]+" baremetal (") {
			t.Errorf("%v: missing header:\n%s", args, out)
		}
	}

	out, _ := execRoot(t, "service", "install", "--dry-run", "--config", cfg)
	if !strings.Contains(out, "run --config") && !strings.Contains(out, "<string>run</string>") {
		t.Errorf("service must run `baremetal run --config`:\n%s", out)
	}

	if runtime.GOOS == "darwin" {
		if !strings.Contains(out, "LaunchAgents") || strings.Contains(out, "LaunchDaemons") {
			t.Errorf("macOS default must be a LaunchAgent:\n%s", out)
		}
	}

	// Nothing was created next to the config.
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("dry run created files: %v", entries)
	}

	if _, err := execRoot(t, "service", "install", "--user", "--system", "--dry-run", "--config", cfg); exitCodeOf(err) != exitConfig {
		t.Fatalf("conflicting scope flags must be a usage error, got %v", err)
	}

	if runtime.GOOS != "windows" {
		if _, err := execRoot(t, "service", "install", "--dry-run", "--daemon", "--config", cfg); runtime.GOOS == "darwin" && err == nil {
			t.Fatal("a LaunchDaemon without --run-as must be refused")
		}
	}
}

func TestDoctorCommand(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope.yaml")

	out, err := execRoot(t, "doctor", "--json", "--config", missing)
	if exitCodeOf(err) != exitFailure {
		t.Fatalf("a failed check must exit 1, got %v", err)
	}

	var rep struct {
		OK     bool `json:"ok"`
		Checks []struct {
			Name, Status, Fix string
		} `json:"checks"`
	}

	if jerr := json.Unmarshal([]byte(out[:strings.LastIndex(out, "}")+1]), &rep); jerr != nil {
		t.Fatalf("%v\n%s", jerr, out)
	}

	if rep.OK || len(rep.Checks) == 0 || rep.Checks[0].Name != "configuration" || rep.Checks[0].Status != "fail" || rep.Checks[0].Fix == "" {
		t.Fatalf("%+v", rep)
	}

	out, err = execRoot(t, "doctor", "--config", missing)
	if err == nil || !strings.Contains(out, "[ FAIL ] configuration") || !strings.Contains(out, "fix:") || !strings.Contains(out, "failure(s)") {
		t.Fatalf("%v\n%s", err, out)
	}

	if strings.Contains(out, "\x1b[") {
		t.Fatal("no ANSI escapes in output")
	}
}

func TestUninstallDryRunPurgeAndScaleSets(t *testing.T) {
	dir := t.TempDir()
	cfg := writeTestConfig(t, dir)

	s, err := storage.Open(context.Background(), filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}

	if err := s.PutScaleSet(context.Background(), storage.ScaleSet{PoolID: "bm-test", ScaleSetID: 42, Name: "bm-test", GitHubURL: "https://github.com/o/r", UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	_ = s.Close()

	out, err := execRoot(t, "uninstall", "--dry-run", "--purge-data", "--delete-scale-sets", "--config", cfg)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}

	for _, want := range []string{"would delete GitHub scale set \"bm-test\" (id 42)", "Baremetal data in " + dir, filepath.Join(dir, "state.db"), "dry run: nothing deleted"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}

	for _, f := range []string{"config.yaml", "state.db"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Fatalf("dry run deleted %s", f)
		}
	}
}

func TestPurgeDataRealDeletionAndRefusals(t *testing.T) {
	dir := t.TempDir()
	cfg := writeTestConfig(t, dir)
	_ = os.WriteFile(filepath.Join(dir, "state.db"), []byte("x"), 0o600)
	_ = os.MkdirAll(filepath.Join(dir, "work", "r1"), 0o700)
	_ = os.WriteFile(filepath.Join(dir, "keep.txt"), []byte("mine"), 0o600)

	cmd := &cobra.Command{}

	var out bytes.Buffer

	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetContext(context.Background())

	gf := &globalFlags{configPath: cfg}

	if err := purgeData(cmd, gf, newPrompter(cmd, true), true, false); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}

	if _, err := os.Stat(filepath.Join(dir, "state.db")); !os.IsNotExist(err) {
		t.Fatal("state.db not removed")
	}

	if _, err := os.Stat(filepath.Join(dir, "keep.txt")); err != nil {
		t.Fatal("foreign file must be kept")
	}

	// A data dir without our marker is refused.
	other := t.TempDir()
	cfg2 := filepath.Join(other, "c.yaml")
	_ = os.WriteFile(cfg2, []byte("version: 1\ndata_dir: "+other+"\ngithub: {url: \"https://github.com/o/r\"}\npools: []\n"), 0o600)

	err := purgeData(cmd, &globalFlags{configPath: cfg2}, newPrompter(cmd, true), true, false)
	if err == nil || !strings.Contains(err.Error(), "does not look like a Baremetal data directory") && !strings.Contains(err.Error(), "refusing") {
		// config.yaml marker absent in `other`, state.db absent
		t.Fatalf("expected refusal, got %v", err)
	}
}

func TestCommandsRegistered(t *testing.T) {
	root := newRootCmd()

	want := map[string]bool{"init": false, "doctor": false, "uninstall": false, "service": false, "run": false, "status": false}

	for _, c := range root.Commands() {
		if _, ok := want[c.Name()]; ok {
			want[c.Name()] = true
		}
	}

	for n, ok := range want {
		if !ok {
			t.Errorf("command %q not registered", n)
		}
	}

	out, err := execRoot(t, "init", "--help")
	if err != nil {
		t.Fatal(err)
	}

	for _, flag := range []string{"--github", "--yes", "--token-file", "--token-env", "--app-client-id", "--app-installation-id", "--app-private-key-file", "--pool-name", "--executor", "--max-runners", "--allow-native-public-repo", "--no-service", "--no-start", "--data-dir", "--force"} {
		if !strings.Contains(out, flag) {
			t.Errorf("init --help is missing %s", flag)
		}
	}
}

func TestInitCommandRequiresGitHubNonInteractively(t *testing.T) {
	cmd := newRootCmd()

	var out bytes.Buffer

	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetIn(strings.NewReader(""))
	cmd.SetArgs([]string{"init", "--yes", "--data-dir", t.TempDir()})

	err := cmd.ExecuteContext(context.Background())
	if exitCodeOf(err) != exitConfig || !strings.Contains(err.Error(), "--github is required") {
		t.Fatalf("%v", err)
	}

	cmd = newRootCmd()
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"init", "--yes", "--github", "https://example.com/x", "--data-dir", t.TempDir()})

	if err := cmd.ExecuteContext(context.Background()); err == nil {
		t.Fatal("non-GitHub URL must fail")
	}
}
