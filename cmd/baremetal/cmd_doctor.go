package main

import (
	"context"
	"errors"
	"fmt"
	"runtime"

	"github.com/spf13/cobra"

	"github.com/euskadi31/baremetal/internal/app"
	"github.com/euskadi31/baremetal/internal/config"
	"github.com/euskadi31/baremetal/internal/service"
)

func init() { extraCommands = append(extraCommands, newDoctorCmd) }

func newDoctorCmd(gf *globalFlags) *cobra.Command {
	c := &cobra.Command{
		Use:   "doctor",
		Short: "Diagnose problems and explain how to fix them",
		Long: `Runs read-only checks (configuration, credentials and API permissions, runner
distribution, executors, disk space, platform dependencies, service state,
controller exposure, node certificates) and prints an actionable fix for every
problem. Exit code 1 means at least one check failed.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path := gf.configPath
			if path == "" {
				path = config.DefaultConfigPath()
			}

			cfg, cfgErr := config.Load(path)

			svc := func(ctx context.Context) (service.Status, error) {
				um, err := resolveUserMode(runtime.GOOS, isElevated(), scopeFlags{})
				if err != nil {
					return service.Status{}, err
				}

				mgr, err := service.New(runtime.GOOS, serviceOptions())
				if err != nil {
					return service.Status{}, err
				}

				return mgr.Status(ctx, service.ExecRunner(), service.Spec{UserMode: um})
			}

			var cfgForEnv *config.Config
			if cfgErr == nil {
				cfgForEnv = cfg
			}

			env := app.RealDoctorEnv(cfgForEnv, cfgErr, path, buildInfo(), isElevated(), svc)
			results := app.RunDoctor(cmd.Context(), env)
			failed := app.DoctorFailed(results)

			if gf.json {
				if err := printJSON(cmd.OutOrStdout(), map[string]any{"ok": !failed, "checks": results}); err != nil {
					return err
				}
			} else {
				printDoctor(cmd, results)
			}

			if failed {
				return withCode(exitFailure, errors.New("one or more checks failed"))
			}

			return nil
		},
	}

	c.Flags().BoolVar(&gf.json, "json", false, "output JSON")

	return c
}

func printDoctor(cmd *cobra.Command, rs []app.CheckResult) {
	w := cmd.OutOrStdout()
	tag := map[app.CheckStatus]string{app.StatusOK: "  OK  ", app.StatusWarn: " WARN ", app.StatusFail: " FAIL "}

	var nOK, nWarn, nFail int

	for _, r := range rs {
		fmt.Fprintf(w, "[%s] %s: %s\n", tag[r.Status], r.Name, r.Detail)

		if r.Fix != "" && r.Status != app.StatusOK {
			fmt.Fprintf(w, "         fix: %s\n", r.Fix)
		}

		switch r.Status {
		case app.StatusOK:
			nOK++
		case app.StatusWarn:
			nWarn++
		case app.StatusFail:
			nFail++
		}
	}

	fmt.Fprintf(w, "\n%d ok, %d warning(s), %d failure(s)\n", nOK, nWarn, nFail)
}
