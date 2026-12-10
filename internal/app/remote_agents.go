package app

import (
	"cmp"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"

	"github.com/euskadi31/baremetal/internal/config"
)

// EnableRemoteAgents turns a standalone configuration into a controller that
// accepts remote agents and keeps running jobs on this machine (local agent).
// It listens on every interface, on the configured port, and advertises
// advertise (host or host:port) to agents. The file is rewritten in place;
// the previous version is kept as <path>.bak.
func EnableRemoteAgents(cfgPath, advertise string) (*config.Config, error) {
	// Re-read the file without BAREMETAL_* environment overrides: they must
	// not be frozen into the rewritten configuration.
	raw, err := os.ReadFile(cfgPath) //nolint:gosec // operator-chosen config path
	if err != nil {
		return nil, err
	}

	cfg, err := config.Parse(raw)
	if err != nil {
		return nil, err
	}

	if cfg.Mode != config.ModeStandalone {
		return nil, fmt.Errorf("%s runs in %q mode; only a standalone configuration can be turned into a controller", cfgPath, cfg.Mode)
	}

	_, port, err := net.SplitHostPort(cmp.Or(cfg.Controller.Listen, config.DefaultControllerListen))
	if err != nil {
		return nil, fmt.Errorf("controller.listen: %w", err)
	}

	if advertise == "" {
		return nil, errors.New("no address for agents to dial: pass --address <host[:port]>")
	}

	if _, _, err := net.SplitHostPort(advertise); err != nil {
		advertise = net.JoinHostPort(advertise, port)
	}

	cfg.Mode = config.ModeController
	cfg.Controller.Listen = net.JoinHostPort("0.0.0.0", port)
	cfg.Controller.Advertise = advertise
	cfg.Controller.LocalAgent = true
	cfg.ApplyDefaults()

	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	if _, err := ControllerAddress(cfg); err != nil {
		return nil, err
	}

	if err := writeConfig(cfgPath, cfg, true); err != nil {
		return nil, err
	}

	return cfg, nil
}

// LANAddress guesses the address other machines on the local network use to
// reach this one: the source address of the default route (no packet is
// sent), else the first private IPv4 address of an interface that is up and
// is not a container or VPN bridge.
func LANAddress() (string, error) {
	if c, err := net.Dial("udp4", "192.0.2.1:9"); err == nil { // TEST-NET-1: only selects a route
		ua, ok := c.LocalAddr().(*net.UDPAddr)
		_ = c.Close()

		if ok && (ua.IP.IsPrivate() || ua.IP.IsGlobalUnicast()) {
			return ua.IP.String(), nil
		}
	}

	ifaces, err := net.Interfaces()
	if err != nil {
		return "", err
	}

	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 || virtualInterface(ifc.Name) {
			continue
		}

		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && n.IP.IsPrivate() {
				return n.IP.String(), nil
			}
		}
	}

	return "", errors.New("no local network address found: pass --address <host[:port]>")
}

func virtualInterface(name string) bool {
	for _, p := range []string{"docker", "br-", "veth", "virbr", "cni", "flannel", "utun", "tun", "tap", "bridge", "podman", "lxc", "zt", "tailscale", "wg"} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}

	return false
}
