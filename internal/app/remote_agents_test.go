package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/euskadi31/baremetal/internal/config"
)

const standaloneYAML = `version: 1
mode: standalone
github:
  url: https://github.com/o/r
controller:
  listen: 127.0.0.1:7600
pools:
  - name: baremetal-linux
    os: linux
    arch: amd64
    executor: native
    runner: {cpu: "2", memory: 4GiB, disk: 20GiB}
    max_runners: 3
`

func TestEnableRemoteAgents(t *testing.T) {
	t.Setenv("BAREMETAL_DATA_DIR", "")

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")

	if err := os.WriteFile(path, []byte(standaloneYAML+"data_dir: "+dir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := EnableRemoteAgents(path, "192.168.1.42") // port taken from controller.listen
	if err != nil {
		t.Fatal(err)
	}

	got, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}

	for _, c := range []*config.Config{cfg, got} {
		if c.Mode != config.ModeController || !c.Controller.LocalAgent || c.Controller.Listen != "0.0.0.0:7600" ||
			c.Controller.Advertise != "192.168.1.42:7600" || len(c.Pools) != 1 {
			t.Fatalf("%+v %+v", c.Controller, c.Pools)
		}
	}

	if old, err := os.ReadFile(path + ".bak"); err != nil || !strings.Contains(string(old), "mode: standalone") {
		t.Fatalf("backup: %v", err)
	}

	// Only a standalone configuration is converted.
	if _, err := EnableRemoteAgents(path, "192.168.1.42"); err == nil || !strings.Contains(err.Error(), "standalone") {
		t.Fatalf("got %v", err)
	}
}

func TestEnableRemoteAgentsNeedsAnAddress(t *testing.T) {
	t.Setenv("BAREMETAL_DATA_DIR", "")

	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")

	if err := os.WriteFile(path, []byte(standaloneYAML+"data_dir: "+dir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := EnableRemoteAgents(path, ""); err == nil {
		t.Fatal("converted without an address agents can dial")
	}

	if cfg, _ := config.Load(path); cfg.Mode != config.ModeStandalone {
		t.Fatal("configuration changed by a failed conversion")
	}
}

func TestVirtualInterfaces(t *testing.T) {
	t.Parallel()

	for name, want := range map[string]bool{"docker0": true, "br-1a2b": true, "veth12": true, "utun3": true, "tailscale0": true, "en0": false, "eth0": false, "enp3s0": false} {
		if virtualInterface(name) != want {
			t.Errorf("%s: want %v", name, want)
		}
	}
}
