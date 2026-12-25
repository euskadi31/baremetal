package main

import (
	"errors"
	"fmt"
	"runtime"
	"runtime/debug"

	"github.com/spf13/cobra"

	"github.com/euskadi31/baremetal/internal/config"
)

func sdkVersion() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, d := range bi.Deps {
			if d.Path == "github.com/actions/scaleset" {
				return d.Version
			}
		}
	}

	return "unknown"
}

func newVersionCmd(gf *globalFlags) *cobra.Command {
	c := &cobra.Command{
		Use:   "version",
		Short: "Print version information",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			info := map[string]string{
				"version": version, "commit": commit, "date": date,
				"go": runtime.Version(), "os": runtime.GOOS, "arch": runtime.GOARCH, "scaleset_sdk": sdkVersion(),
			}

			if gf.json {
				return printJSON(cmd.OutOrStdout(), info)
			}

			fmt.Fprintf(cmd.OutOrStdout(), "baremetal %s (commit %s, built %s)\n%s %s/%s, github.com/actions/scaleset %s\n",
				version, commit, date, runtime.Version(), runtime.GOOS, runtime.GOARCH, sdkVersion())

			return nil
		},
	}

	c.Flags().BoolVar(&gf.json, "json", false, "output JSON")

	return c
}

func newConfigCmd(gf *globalFlags) *cobra.Command {
	c := &cobra.Command{Use: "config", Short: "Inspect and validate the configuration"}

	validate := &cobra.Command{
		Use:   "validate",
		Short: "Validate the configuration file without starting anything",
		Long: `Parses the configuration strictly (unknown keys are errors), applies defaults
and checks every setting. Exit code 2 means the configuration is invalid.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadConfig(gf, false)
			if err != nil {
				return err
			}

			if err := cfg.Validate(); err != nil {
				var ve *config.ValidationError
				if gf.json && errors.As(err, &ve) {
					issues := make([]map[string]string, 0, len(ve.Issues))
					for _, i := range ve.Issues {
						issues = append(issues, map[string]string{"path": i.Path, "message": i.Message})
					}

					_ = printJSON(cmd.OutOrStdout(), map[string]any{"valid": false, "issues": issues})
				}

				return withCode(exitConfig, err)
			}

			deprecated := cfg.Deprecations()

			if gf.json {
				return printJSON(cmd.OutOrStdout(), map[string]any{
					"valid": true, "mode": cfg.Mode, "pools": len(cfg.Pools), "targets": len(cfg.EffectiveTargets()),
					"deprecations": deprecated,
				})
			}

			fmt.Fprintf(cmd.OutOrStdout(), "configuration is valid (mode %s, %d pool(s), %d GitHub target(s))\n", cfg.Mode, len(cfg.Pools), len(cfg.EffectiveTargets()))

			for _, d := range deprecated {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", d)
			}

			return nil
		},
	}

	validate.Flags().BoolVar(&gf.json, "json", false, "output JSON")
	c.AddCommand(validate)

	return c
}
