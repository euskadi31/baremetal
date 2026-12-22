package service

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

type launchd struct{ o Options }

func (*launchd) Kind() string { return "launchd" }

// LabelFor returns the launchd label for a service name.
func LabelFor(name string) string { return "tools.baremetal." + name }

func (l *launchd) plistPath(sp Spec) string {
	if sp.UserMode {
		return path.Join(l.o.Home, "Library", "LaunchAgents", LabelFor(sp.Name)+".plist")
	}

	return "/Library/LaunchDaemons/" + LabelFor(sp.Name) + ".plist"
}

func (l *launchd) domain(sp Spec) string {
	if sp.UserMode {
		return "gui/" + strconv.Itoa(l.o.UID)
	}

	return "system"
}

func xmlEsc(s string) string {
	var b bytes.Buffer

	_ = xml.EscapeText(&b, []byte(s))

	return b.String()
}

// RenderPlist produces the launchd property list. Pure.
func RenderPlist(sp Spec) string {
	var b strings.Builder

	str := func(k, v string) { fmt.Fprintf(&b, "\t<key>%s</key>\n\t<string>%s</string>\n", k, xmlEsc(v)) }

	b.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n")
	b.WriteString("<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n")
	b.WriteString("<plist version=\"1.0\">\n<dict>\n")
	str("Label", LabelFor(sp.Name))

	b.WriteString("\t<key>ProgramArguments</key>\n\t<array>\n")

	for _, a := range append([]string{sp.Exec}, sp.Args...) {
		fmt.Fprintf(&b, "\t\t<string>%s</string>\n", xmlEsc(a))
	}

	b.WriteString("\t</array>\n")

	if sp.WorkDir != "" {
		str("WorkingDirectory", sp.WorkDir)
	}

	if !sp.UserMode && sp.RunAs != "" {
		str("UserName", sp.RunAs)
	}

	if len(sp.Env) > 0 {
		keys := make([]string, 0, len(sp.Env))
		for k := range sp.Env {
			keys = append(keys, k)
		}

		sort.Strings(keys)
		b.WriteString("\t<key>EnvironmentVariables</key>\n\t<dict>\n")

		for _, k := range keys {
			fmt.Fprintf(&b, "\t\t<key>%s</key>\n\t\t<string>%s</string>\n", xmlEsc(k), xmlEsc(sp.Env[k]))
		}

		b.WriteString("\t</dict>\n")
	}

	b.WriteString("\t<key>RunAtLoad</key>\n\t<true/>\n")
	b.WriteString("\t<key>KeepAlive</key>\n\t<dict>\n\t\t<key>SuccessfulExit</key>\n\t\t<false/>\n\t</dict>\n")
	b.WriteString("\t<key>ThrottleInterval</key>\n\t<integer>30</integer>\n")
	// launchd's default ExitTimeOut is 20s, far below a runner stop grace period.
	fmt.Fprintf(&b, "\t<key>ExitTimeOut</key>\n\t<integer>%d</integer>\n", int(sp.StopGrace.Seconds())+60)
	b.WriteString("\t<key>ProcessType</key>\n\t<string>Interactive</string>\n")

	if sp.LogFile != "" {
		str("StandardOutPath", sp.LogFile)
		str("StandardErrorPath", sp.LogFile)
	}

	b.WriteString("</dict>\n</plist>\n")

	return b.String()
}

func (l *launchd) Plan(op Op, sp Spec) ([]Action, error) {
	sp, err := sp.Normalize()
	if err != nil {
		return nil, err
	}

	if op == OpInstall && !sp.UserMode && sp.RunAs == "" {
		return nil, fmt.Errorf("a LaunchDaemon needs --run-as <unprivileged user>: Baremetal does not run jobs as root by default")
	}

	elev := ""
	if !sp.UserMode {
		elev = "installing a LaunchDaemon in /Library/LaunchDaemons needs root: re-run with sudo (or omit --daemon for a LaunchAgent)"
	}

	target := l.domain(sp) + "/" + LabelFor(sp.Name)
	plist := l.plistPath(sp)
	loaded := []string{"launchctl", "print", target}
	bootout := []string{"launchctl", "bootout", target}
	bootstrap := []string{"launchctl", "bootstrap", l.domain(sp), plist}

	// bootout returns before the old instance has exited, and stopping its
	// runners may take up to ExitTimeOut: loading the definition again
	// meanwhile fails with "Bootstrap failed: 5: Input/output error".
	unloaded := Action{Kind: KindWait, Desc: "wait until launchd has unloaded it", Argv: loaded,
		Timeout: sp.StopGrace + 90*time.Second, Elevation: elev}

	switch op {
	case OpInstall:
		acts := []Action{}
		if sp.LogFile != "" {
			acts = append(acts, Action{Kind: KindMkdir, Path: path.Dir(sp.LogFile), Mode: 0o700, Elevation: elev})
		}

		// A daemon runs as RunAs but is installed by root: hand the data
		// directory (including a log directory root just created) to RunAs.
		if !sp.UserMode && sp.DataDir != "" {
			acts = append(acts, Action{Kind: KindExec, Desc: "give the data directory to " + sp.RunAs,
				Argv: []string{"chown", "-R", sp.RunAs, sp.DataDir}, Elevation: elev})
		}

		acts = append(acts,
			Action{Kind: KindWriteFile, Path: plist, Mode: 0o644, Content: RenderPlist(sp), Elevation: elev},
			// If it is already loaded, reload so the new definition takes effect.
			// Once: the load must follow the answer from before the unload.
			Action{Kind: KindExec, Desc: "unload old definition", If: loaded, Once: "loaded", Argv: bootout, Elevation: elev},
			unloaded,
			Action{Kind: KindExec, Desc: "load updated definition", If: loaded, Once: "loaded", Argv: bootstrap, Elevation: elev},
		)

		return acts, nil
	case OpUninstall:
		return []Action{
			{Kind: KindExec, Desc: "unload", If: loaded, Argv: bootout, Elevation: elev},
			unloaded,
			{Kind: KindRemove, Path: plist, Elevation: elev},
		}, nil
	case OpStart:
		return []Action{
			{Kind: KindExec, Desc: "load", Unless: loaded, Argv: bootstrap, Elevation: elev},
			{Kind: KindExec, Desc: "start", Argv: []string{"launchctl", "kickstart", target}, Elevation: elev},
		}, nil
	case OpStop:
		// Unloading is the only reliable stop: KeepAlive would restart a killed job.
		return []Action{{Kind: KindExec, Desc: "stop (unload)", If: loaded, Argv: bootout, Elevation: elev}, unloaded}, nil
	case OpRestart:
		// kickstart -k restarts the loaded job in place: launchd stops the old
		// instance (SIGTERM, then ExitTimeOut) and starts the new one, with no
		// moment where the service is unloaded. A definition change goes
		// through install, which reloads.
		return []Action{
			{Kind: KindExec, Desc: "restart", If: loaded, Argv: []string{"launchctl", "kickstart", "-k", target}, Elevation: elev},
			{Kind: KindExec, Desc: "load", Unless: loaded, Argv: bootstrap, Elevation: elev},
		}, nil
	}

	return nil, fmt.Errorf("unknown operation %q", op)
}

var (
	pidRe   = regexp.MustCompile(`(?m)^\s*pid = (\d+)`)
	stateRe = regexp.MustCompile(`(?m)^\s*state = (\S+)`)
)

// ParseLaunchctlPrint parses `launchctl print <target>` output.
func ParseLaunchctlPrint(out string) Status {
	st := Status{Installed: true, State: StateStopped, Enabled: true}

	if m := stateRe.FindStringSubmatch(out); m != nil {
		st.Detail = m[1]
		if m[1] == "running" {
			st.State = StateRunning
		}
	}

	if m := pidRe.FindStringSubmatch(out); m != nil {
		st.PID, _ = strconv.Atoi(m[1])
		st.State = StateRunning
	}

	return st
}

func (l *launchd) Status(ctx context.Context, r Runner, sp Spec) (Status, error) {
	sp, err := sp.Normalize()
	if err != nil {
		return Status{}, err
	}

	out, err := r.Run(ctx, []string{"launchctl", "print", l.domain(sp) + "/" + LabelFor(sp.Name)})
	if err == nil {
		return ParseLaunchctlPrint(string(out)), nil
	}

	// Not loaded. Installed means the plist exists on disk; launchd loads it
	// (RunAtLoad) at the next login for an agent, at boot for a daemon.
	if fileExists(l.plistPath(sp)) {
		when := "at the next login"
		if !sp.UserMode {
			when = "at boot"
		}

		return Status{State: StateStopped, Installed: true, Enabled: true,
			Detail: "installed, not loaded yet: launchd starts it " + when + "; `baremetal service start` starts it now"}, nil
	}

	return Status{State: StateNotInstalled}, nil
}
