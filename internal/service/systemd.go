package service

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

type systemd struct{ o Options }

func (*systemd) Kind() string { return "systemd" }

// DefaultRunAs is the dedicated unprivileged account for system scope.
const DefaultRunAs = "baremetal"

func (s *systemd) unitName(sp Spec) string { return sp.Name + ".service" }

func (s *systemd) unitPath(sp Spec) string {
	if sp.UserMode {
		return filepath.Join(s.o.Home, ".config", "systemd", "user", s.unitName(sp))
	}

	return "/etc/systemd/system/" + s.unitName(sp)
}

func (s *systemd) ctl(sp Spec, args ...string) []string {
	argv := []string{"systemctl"}
	if sp.UserMode {
		argv = append(argv, "--user")
	}

	return append(argv, args...)
}

// systemdQuote quotes one word for ExecStart= following systemd.syntax(7).
func systemdQuote(w string) string {
	if w != "" && !strings.ContainsAny(w, " \t\n\"'\\;$%") {
		return w
	}

	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`, `$`, `$$`)

	return `"` + r.Replace(w) + `"`
}

// RenderUnit produces the systemd unit file. Pure.
func RenderUnit(sp Spec) string {
	var b strings.Builder

	// Generous stop timeout: SIGTERM lets the controller stop runners with their
	// own grace period; only then does systemd escalate.
	stop := int(sp.StopGrace.Seconds()) + 90

	b.WriteString("[Unit]\n")
	fmt.Fprintf(&b, "Description=%s\n", sp.Description)
	b.WriteString("Documentation=https://baremetal.tools\n")
	b.WriteString("After=network-online.target\nWants=network-online.target\n\n")

	b.WriteString("[Service]\nType=simple\n")

	if !sp.UserMode && sp.RunAs != "" {
		fmt.Fprintf(&b, "User=%s\nGroup=%s\n", sp.RunAs, sp.RunAs)
	}

	if sp.WorkDir != "" {
		fmt.Fprintf(&b, "WorkingDirectory=%s\n", sp.WorkDir)
	}

	words := append([]string{sp.Exec}, sp.Args...)
	quoted := make([]string, len(words))

	for i, w := range words {
		quoted[i] = systemdQuote(w)
	}

	fmt.Fprintf(&b, "ExecStart=%s\n", strings.Join(quoted, " "))

	keys := make([]string, 0, len(sp.Env))
	for k := range sp.Env {
		keys = append(keys, k)
	}

	sort.Strings(keys)

	for _, k := range keys {
		fmt.Fprintf(&b, "Environment=%s\n", systemdQuote(k+"="+sp.Env[k]))
	}

	b.WriteString("Restart=on-failure\nRestartSec=5\n")
	// mixed: SIGTERM to the main process only, SIGKILL to leftovers after the timeout.
	b.WriteString("KillMode=mixed\nKillSignal=SIGTERM\n")
	fmt.Fprintf(&b, "TimeoutStopSec=%d\n", stop)
	b.WriteString("SyslogIdentifier=" + sp.Name + "\n")
	// Runner jobs open many files and processes. Deliberately no sandboxing
	// directives (ProtectSystem, NoNewPrivileges, ...): CI jobs run arbitrary
	// toolchains, and the isolation boundary is the dedicated account, not systemd.
	b.WriteString("LimitNOFILE=1048576\nTasksMax=infinity\nOOMPolicy=continue\n\n")

	b.WriteString("[Install]\n")

	if sp.UserMode {
		b.WriteString("WantedBy=default.target\n")
	} else {
		b.WriteString("WantedBy=multi-user.target\n")
	}

	return b.String()
}

func (s *systemd) Plan(op Op, sp Spec) ([]Action, error) {
	sp, err := sp.Normalize()
	if err != nil {
		return nil, err
	}

	unit := s.unitName(sp)
	elev := ""

	if !sp.UserMode {
		elev = "managing system services needs root: re-run with sudo, or use --user for a per-user service"
	}

	exec := func(desc string, argv ...string) Action {
		return Action{Kind: KindExec, Desc: desc, Argv: argv, Elevation: elev}
	}

	switch op {
	case OpInstall:
		return s.planInstall(sp, elev), nil
	case OpUninstall:
		stop := exec("stop", s.ctl(sp, "stop", unit)...)
		stop.IgnoreError = true
		dis := exec("disable", s.ctl(sp, "disable", unit)...)
		dis.IgnoreError = true

		return []Action{
			stop, dis,
			{Kind: KindRemove, Path: s.unitPath(sp), Elevation: elev},
			exec("reload", s.ctl(sp, "daemon-reload")...),
		}, nil
	case OpStart:
		return []Action{exec("start", s.ctl(sp, "start", unit)...)}, nil
	case OpStop:
		return []Action{exec("stop", s.ctl(sp, "stop", unit)...)}, nil
	case OpRestart:
		return []Action{exec("restart", s.ctl(sp, "restart", unit)...)}, nil
	}

	return nil, fmt.Errorf("unknown operation %q", op)
}

func (s *systemd) planInstall(sp Spec, elev string) []Action {
	var acts []Action

	if !sp.UserMode {
		if sp.RunAs == "" {
			sp.RunAs = DefaultRunAs
		}

		// Create the unprivileged account only when it does not exist yet.
		acts = append(acts, Action{
			Kind: KindExec, Desc: "create service account", Elevation: elev,
			Unless: []string{"id", "-u", sp.RunAs},
			Argv: []string{"useradd", "--system", "--create-home", "--home-dir", "/var/lib/" + sp.RunAs,
				"--shell", "/usr/sbin/nologin", sp.RunAs},
		})

		if sp.DataDir != "" {
			acts = append(acts,
				Action{Kind: KindMkdir, Path: sp.DataDir, Mode: 0o700, Elevation: elev},
				Action{Kind: KindExec, Desc: "give the service account its data directory", Elevation: elev,
					Argv: []string{"chown", "-R", sp.RunAs + ":" + sp.RunAs, sp.DataDir}})
		}
	}

	acts = append(acts, Action{Kind: KindWriteFile, Path: s.unitPath(sp), Mode: 0o644, Content: RenderUnit(sp), Elevation: elev})
	acts = append(acts,
		Action{Kind: KindExec, Desc: "reload", Argv: s.ctl(sp, "daemon-reload"), Elevation: elev},
		Action{Kind: KindExec, Desc: "enable", Argv: s.ctl(sp, "enable", s.unitName(sp)), Elevation: elev},
	)

	if sp.UserMode && s.o.Username != "" {
		// Without lingering, a user service stops at logout and does not start at boot.
		acts = append(acts, Action{Kind: KindExec, Desc: "keep the user service running without a login session", IgnoreError: true,
			Argv: []string{"loginctl", "enable-linger", s.o.Username}})
	}

	return acts
}

// ParseSystemdShow parses `systemctl show --property=LoadState,ActiveState,UnitFileState,MainPID`.
func ParseSystemdShow(out string) Status {
	kv := map[string]string{}

	for _, l := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(l), "="); ok {
			kv[k] = v
		}
	}

	st := Status{State: StateUnknown, Detail: kv["ActiveState"]}
	st.PID, _ = strconv.Atoi(kv["MainPID"])

	if kv["LoadState"] == "not-found" || kv["LoadState"] == "" {
		st.State = StateNotInstalled

		return st
	}

	st.Installed = true
	st.Enabled = kv["UnitFileState"] == "enabled"

	switch kv["ActiveState"] {
	case "active", "activating", "reloading":
		st.State = StateRunning
	case "inactive", "deactivating":
		st.State = StateStopped
	case "failed":
		st.State = StateFailed
	}

	return st
}

func (s *systemd) Status(ctx context.Context, r Runner, sp Spec) (Status, error) {
	sp, err := sp.Normalize()
	if err != nil {
		return Status{}, err
	}

	// `show` exits 0 even for unknown units, reporting LoadState=not-found.
	out, err := r.Run(ctx, s.ctl(sp, "show", s.unitName(sp), "--property=LoadState,ActiveState,UnitFileState,MainPID"))
	if err != nil {
		return Status{State: StateUnknown, Detail: strings.TrimSpace(string(out))}, fmt.Errorf("systemctl show: %w", err)
	}

	return ParseSystemdShow(string(out)), nil
}
