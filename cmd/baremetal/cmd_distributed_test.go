package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/euskadi31/baremetal/internal/app"
	"github.com/euskadi31/baremetal/internal/config"
	"github.com/euskadi31/baremetal/internal/enrollment"
	"github.com/euskadi31/baremetal/internal/fleet"
	"github.com/euskadi31/baremetal/internal/rpc"
	"github.com/euskadi31/baremetal/internal/storage"
)

type ctlEnv struct {
	cfgPath string
	cfg     *config.Config
	addr    string
}

// startControllerEndpoint writes a controller configuration and serves the
// real enrollment/agent endpoint (without GitHub) so join can be exercised.
func startControllerEndpoint(t *testing.T, mode string) *ctlEnv {
	t.Helper()

	dir := t.TempDir()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	addr := lis.Addr().String()
	cfgPath := filepath.Join(dir, "config.yaml")
	yaml := "version: 1\nmode: " + mode + "\ndata_dir: " + dir + "\ncontroller:\n  listen: " + addr + "\n  advertise: " + addr + "\n" +
		"github:\n  url: https://github.com/o/r\npools:\n  - name: baremetal-linux\n    os: linux\n    arch: amd64\n    executor: native\n" +
		"    runner: {cpu: \"2\", memory: 4GiB, disk: 20GiB}\n    max_runners: 3\n"

	if err := os.WriteFile(cfgPath, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	if err := app.EnsureDirs(cfg); err != nil {
		t.Fatal(err)
	}

	ca, err := enrollment.LoadOrCreateCA(app.ControllerPKIDir(cfg), nil)
	if err != nil {
		t.Fatal(err)
	}

	store, err := storage.Open(context.Background(), app.DBPath(cfg))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = store.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	srv := rpc.NewServer(rpc.ServerConfig{Registry: noRegistry{}, Store: store, CA: ca})

	go func() { _ = srv.Serve(ctx, lis); close(done) }()

	t.Cleanup(func() { cancel(); <-done })

	return &ctlEnv{cfgPath: cfgPath, cfg: cfg, addr: addr}
}

type noRegistry struct{}

func (noRegistry) AddNode(context.Context, fleet.Link) error { return nil }

func invite(t *testing.T, c *ctlEnv, extra ...string) string {
	t.Helper()

	out, err := runCLI(t, append([]string{"nodes", "invite", "--config", c.cfgPath, "--json"}, extra...)...)
	if err != nil {
		t.Fatalf("invite: %v\n%s", err, out)
	}

	var res struct {
		Token       string `json:"token"`
		Controller  string `json:"controller"`
		JoinCommand string `json:"join_command"`
	}

	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}

	if res.Controller != c.addr || !strings.Contains(res.JoinCommand, res.Token) {
		t.Fatalf("%+v", res)
	}

	return res.Token
}

func TestInviteAndJoinFlow(t *testing.T) {
	t.Setenv("BAREMETAL_CONFIG", "")

	ctl := startControllerEndpoint(t, "controller")
	agentDir := t.TempDir()
	agentCfg := filepath.Join(agentDir, "config.yaml")

	// Tokens are created before BAREMETAL_DATA_DIR is pointed at the agent's
	// directory (the env var overrides data_dir for every command).
	tok := invite(t, ctl, "--ttl", "10m", "--name-hint", "mini")
	tok2 := invite(t, ctl)

	// The human-readable output shows the token once and the exact join command.
	human, err := runCLI(t, "nodes", "invite", "--config", ctl.cfgPath)
	if err != nil || !strings.Contains(human, "baremetal join --controller "+ctl.addr+" --token bm1.") || !strings.Contains(human, "fingerprint") {
		t.Fatalf("%v\n%s", err, human)
	}

	t.Setenv("BAREMETAL_DATA_DIR", agentDir) // a fresh machine: no config file yet

	out, err := runCLI(t, "join", "--config", agentCfg, "--token", tok, "--name", "Mac mini")
	if err != nil {
		t.Fatalf("join: %v\n%s", err, out)
	}

	if strings.Contains(out, tok) {
		t.Fatalf("join must not echo the token: %s", out)
	}

	// Identity and config exist with private permissions, and the config is a valid agent config.
	cfg, err := config.Load(agentCfg)
	if err != nil || cfg.Mode != config.ModeAgent || cfg.Agent.Controller != ctl.addr || cfg.Node.Name != "Mac mini" {
		t.Fatalf("%+v %v", cfg, err)
	}

	if out, err := runCLI(t, "config", "validate", "--config", agentCfg); err != nil {
		t.Fatalf("%v %s", err, out)
	}

	pki, err := enrollment.LoadPKI(app.AgentPKIDir(cfg))
	if err != nil || pki.NodeID != "Mac-mini" {
		t.Fatalf("%+v %v", pki, err)
	}

	if runtime.GOOS != "windows" {
		for _, p := range []string{agentCfg, filepath.Join(app.AgentPKIDir(cfg), "client-key.pem")} {
			fi, _ := os.Stat(p)
			if fi.Mode().Perm() != 0o600 {
				t.Errorf("%s mode %v", p, fi.Mode().Perm())
			}
		}
	}

	// The same token cannot be used twice.
	if _, err := runCLI(t, "join", "--config", filepath.Join(t.TempDir(), "c.yaml"), "--token", tok); err == nil {
		t.Fatal("replayed token accepted")
	}

	// Re-running join on an enrolled machine is refused...
	_, err = runCLI(t, "join", "--config", agentCfg, "--token", tok2)

	var ee *exitError
	if !errors.As(err, &ee) || ee.code != exitConfig || !errors.Is(err, enrollment.ErrAlreadyEnrolled) {
		t.Fatalf("got %v", err)
	}

	// ...unless forced, which re-enrolls under the same node ID with a new certificate.
	if out, err := runCLI(t, "join", "--config", agentCfg, "--token", tok2, "--name", "Mac mini", "--force"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}

	pki2, _ := enrollment.LoadPKI(app.AgentPKIDir(cfg))
	if pki2.NodeID != pki.NodeID || pki2.CertFingerprint() == pki.CertFingerprint() {
		t.Fatal("force should re-enroll with a fresh certificate under the same id")
	}
}

func TestJoinRefusesToOverwriteControllerConfig(t *testing.T) {
	t.Setenv("BAREMETAL_CONFIG", "")

	ctl := startControllerEndpoint(t, "controller")
	tok := invite(t, ctl)

	// Pointing join at the controller's own config must not clobber it.
	_, err := runCLI(t, "join", "--config", ctl.cfgPath, "--token", tok)

	var ee *exitError
	if !errors.As(err, &ee) || ee.code != exitConfig || !strings.Contains(err.Error(), "refusing to overwrite") {
		t.Fatalf("got %v", err)
	}

	cfg, _ := config.Load(ctl.cfgPath)
	if cfg.Mode != config.ModeController {
		t.Fatal("controller config was modified")
	}
}

func TestJoinErrors(t *testing.T) {
	t.Setenv("BAREMETAL_CONFIG", "")
	t.Setenv("BAREMETAL_DATA_DIR", t.TempDir())
	t.Setenv("BAREMETAL_JOIN_TOKEN", "")

	cfg := filepath.Join(t.TempDir(), "c.yaml")

	for name, args := range map[string][]string{
		"missing token":   {"join", "--config", cfg},
		"garbage token":   {"join", "--config", cfg, "--token", "nope"},
		"truncated token": {"join", "--config", cfg, "--token", "bm1.abc"},
	} {
		if _, err := runCLI(t, args...); err == nil {
			t.Errorf("%s accepted", name)
		}
	}

	if _, err := os.Stat(cfg); err == nil {
		t.Fatal("failed join left a config behind")
	}
}

func TestInviteRequiresControllerMode(t *testing.T) {
	t.Setenv("BAREMETAL_CONFIG", "")

	ctl := startControllerEndpoint(t, "standalone")

	_, err := runCLI(t, "nodes", "invite", "--config", ctl.cfgPath)

	var ee *exitError
	if !errors.As(err, &ee) || ee.code != exitConfig || !strings.Contains(err.Error(), "mode: controller") {
		t.Fatalf("got %v", err)
	}
}

func TestInviteAddressAndTTLValidation(t *testing.T) {
	t.Setenv("BAREMETAL_CONFIG", "")

	ctl := startControllerEndpoint(t, "controller")

	if _, err := runCLI(t, "nodes", "invite", "--config", ctl.cfgPath, "--ttl", "9999h"); err == nil {
		t.Fatal("ttl beyond the maximum must be rejected")
	}

	if _, err := runCLI(t, "nodes", "invite", "--config", ctl.cfgPath, "--address", "no-port"); err == nil {
		t.Fatal("bad address must be rejected")
	}

	// A wildcard listen address cannot be dialed; the operator must set advertise.
	cfg, _ := config.Load(ctl.cfgPath)
	cfg.Controller.Advertise, cfg.Controller.Listen = "", "0.0.0.0:7443"

	if _, err := app.ControllerAddress(cfg); err == nil {
		t.Fatal("wildcard address without advertise must be rejected")
	}

	cfg.Controller.Advertise = "ctl.lan:7443"
	if a, err := app.ControllerAddress(cfg); err != nil || a != "ctl.lan:7443" {
		t.Fatalf("%q %v", a, err)
	}
}

func TestRevokeInvite(t *testing.T) {
	t.Setenv("BAREMETAL_CONFIG", "")

	ctl := startControllerEndpoint(t, "controller")
	tok := invite(t, ctl)

	if out, err := runCLI(t, "nodes", "revoke-invite", "--config", ctl.cfgPath, tok); err != nil || !strings.Contains(out, "revoked") {
		t.Fatalf("%v %s", err, out)
	}

	if _, err := runCLI(t, "nodes", "revoke-invite", "--config", ctl.cfgPath, "garbage"); err == nil {
		t.Fatal("garbage token")
	}

	t.Setenv("BAREMETAL_DATA_DIR", t.TempDir())

	if _, err := runCLI(t, "join", "--config", filepath.Join(t.TempDir(), "c.yaml"), "--token", tok); err == nil {
		t.Fatal("revoked token accepted")
	}
}
