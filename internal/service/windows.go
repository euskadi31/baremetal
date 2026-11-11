package service

import (
	"context"
	"fmt"
	"strings"
)

// windowsSCM plans Service Control Manager operations. Plans are generated on
// every platform (so they can be unit tested and dry-run anywhere); executing
// them only works on Windows, where scm* functions are implemented.
type windowsSCM struct{}

func (*windowsSCM) Kind() string { return "windows-scm" }

const scmElevation = "managing Windows services needs an elevated (Administrator) shell: run PowerShell with 'Run as administrator'"

// VirtualAccount is the per-service virtual account: unprivileged, no password,
// created by Windows on first start. Jobs never run as SYSTEM by default.
func VirtualAccount(name string) string { return `NT SERVICE\` + name }

// CommandLine builds the quoted service command line.
func CommandLine(sp Spec) string {
	words := append([]string{sp.Exec}, sp.Args...)
	out := make([]string, len(words))

	for i, w := range words {
		if strings.ContainsAny(w, " \t\"") || w == "" {
			w = `"` + strings.ReplaceAll(w, `"`, `\"`) + `"`
		}

		out[i] = w
	}

	return strings.Join(out, " ")
}

func (*windowsSCM) Plan(op Op, sp Spec) ([]Action, error) {
	sp, err := sp.Normalize()
	if err != nil {
		return nil, err
	}

	if sp.RunAs == "" {
		sp.RunAs = VirtualAccount(sp.Name)
	}

	fn := func(desc string, f func(ctx context.Context) error) Action {
		return Action{Kind: KindFunc, Desc: desc, Fn: f, Elevation: scmElevation}
	}

	switch op {
	case OpInstall:
		acts := []Action{}
		if sp.DataDir != "" {
			acts = append(acts, Action{Kind: KindMkdir, Path: sp.DataDir, Mode: 0o700, Elevation: scmElevation})
		}

		acts = append(acts, fn(fmt.Sprintf("create or update Windows service %q (automatic start, account %s, command line: %s)", sp.Name, sp.RunAs, CommandLine(sp)),
			func(ctx context.Context) error { return scmInstall(ctx, sp) }))

		if sp.DataDir != "" && strings.HasPrefix(strings.ToUpper(sp.RunAs), `NT SERVICE\`) {
			// The virtual account only gets access to what we grant.
			acts = append(acts, Action{Kind: KindExec, Desc: "grant the service account its data directory", Elevation: scmElevation,
				Argv: []string{"icacls", sp.DataDir, "/grant", sp.RunAs + ":(OI)(CI)F", "/T", "/C", "/Q"}})
		}

		return acts, nil
	case OpUninstall:
		return []Action{
			{Kind: KindFunc, Desc: fmt.Sprintf("stop Windows service %q if running", sp.Name), IgnoreError: true, Elevation: scmElevation,
				Fn: func(ctx context.Context) error { return scmControl(ctx, sp.Name, OpStop) }},
			fn(fmt.Sprintf("delete Windows service %q", sp.Name), func(ctx context.Context) error { return scmDelete(ctx, sp.Name) }),
		}, nil
	case OpStart, OpStop:
		return []Action{fn(fmt.Sprintf("%s Windows service %q", op, sp.Name), func(ctx context.Context) error { return scmControl(ctx, sp.Name, op) })}, nil
	case OpRestart:
		return []Action{
			{Kind: KindFunc, Desc: fmt.Sprintf("stop Windows service %q", sp.Name), IgnoreError: true, Elevation: scmElevation,
				Fn: func(ctx context.Context) error { return scmControl(ctx, sp.Name, OpStop) }},
			fn(fmt.Sprintf("start Windows service %q", sp.Name), func(ctx context.Context) error { return scmControl(ctx, sp.Name, OpStart) }),
		}, nil
	}

	return nil, fmt.Errorf("unknown operation %q", op)
}

func (*windowsSCM) Status(ctx context.Context, _ Runner, sp Spec) (Status, error) {
	sp, err := sp.Normalize()
	if err != nil {
		return Status{}, err
	}

	return scmStatus(ctx, sp.Name)
}
