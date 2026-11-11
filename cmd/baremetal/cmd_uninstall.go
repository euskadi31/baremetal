package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/euskadi31/baremetal/internal/app"
	"github.com/euskadi31/baremetal/internal/observability"
	"github.com/euskadi31/baremetal/internal/platform"
	"github.com/euskadi31/baremetal/internal/service"
)

func init() { extraCommands = append(extraCommands, newUninstallCmd) }

func newUninstallCmd(gf *globalFlags) *cobra.Command {
	var (
		sf         scopeFlags
		purge      bool
		deleteSets bool
		yes        bool
	)

	c := &cobra.Command{
		Use:   "uninstall",
		Short: "Remove the Baremetal service (and optionally its data and scale sets)",
		Long: `Stops and removes the OS service. Only resources created by Baremetal are touched:

  --purge-data          also delete Baremetal's own files inside the data directory
                        (config, state database, logs, work, cache, secrets, certificates).
                        Other files in that directory are left alone, and unsafe
                        locations (/, your home, system directories, directories that do
                        not look like a Baremetal data dir) are refused.
  --delete-scale-sets   also delete the GitHub runner scale sets Baremetal created.

The service account created on Linux ("baremetal"), the installed binary and anything
GitHub holds that is not a scale set are never removed. Use --dry-run to preview.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			sc, cfg, err := newServiceCtx(gf, sf)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			pr := newPrompter(cmd, yes)

			if !yes && !sf.dryRun {
				ok, err := pr.confirm(fmt.Sprintf("Remove the %s service %q?", sc.mgr.Kind(), sc.spec.Name), false)
				if err != nil || !ok {
					return withCode(exitFailure, errors.New("aborted"))
				}
			}

			// 1. Stop and remove the service first: scale sets and data must not be
			// deleted from under a running controller.
			if err := sc.run(cmd.Context(), service.OpUninstall, sf.dryRun, out); err != nil {
				return err
			}

			if cfg == nil {
				if deleteSets || purge {
					return withCode(exitConfig, errors.New("no readable configuration: cannot locate scale sets or the data directory (pass --config)"))
				}

				fmt.Fprintln(out, "service removed")

				return nil
			}

			// 2. Scale sets (needs the stored IDs, so before purging data).
			if deleteSets {
				if err := deleteScaleSets(cmd, gf, sf.dryRun); err != nil {
					return err
				}
			}

			// 3. Data.
			if purge {
				if err := purgeData(cmd, gf, pr, yes, sf.dryRun); err != nil {
					return err
				}
			}

			if !sf.dryRun {
				fmt.Fprintln(out, "uninstall complete")
			}

			return nil
		},
	}

	sf.bind(c)
	c.Flags().BoolVar(&purge, "purge-data", false, "delete Baremetal's own files in the data directory")
	c.Flags().BoolVar(&deleteSets, "delete-scale-sets", false, "delete the GitHub runner scale sets (needs valid credentials)")
	c.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask for confirmation")

	return c
}

func deleteScaleSets(cmd *cobra.Command, gf *globalFlags, dry bool) error {
	cfg, err := loadConfig(gf, false)
	if err != nil {
		return err
	}

	s, err := openStore(cmd, cfg)
	if err != nil {
		return err
	}
	defer s.Close()

	sets, err := s.ListScaleSets(cmd.Context())
	if err != nil {
		return err
	}

	out := cmd.OutOrStdout()

	if len(sets) == 0 {
		fmt.Fprintln(out, "no scale sets recorded; nothing to delete on GitHub")

		return nil
	}

	var gh interface {
		DeleteScaleSet(ctx context.Context, id int) error
	}

	if !dry {
		red := observability.NewRedactor()

		c, err := app.GitHubClient(cfg, buildInfo(), nilLogger(), red)
		if err != nil {
			return withCode(exitAuth, red.RedactErr(err))
		}

		gh = c
	}

	for _, ss := range sets {
		if dry {
			fmt.Fprintf(out, "would delete GitHub scale set %q (id %d)\n", ss.Name, ss.ScaleSetID)

			continue
		}

		if err := gh.DeleteScaleSet(cmd.Context(), ss.ScaleSetID); err != nil {
			return withCode(authCode(err), fmt.Errorf("delete scale set %q: %w", ss.Name, err))
		}

		fmt.Fprintf(out, "deleted GitHub scale set %q (id %d)\n", ss.Name, ss.ScaleSetID)
	}

	return nil
}

func purgeData(cmd *cobra.Command, gf *globalFlags, pr *prompter, yes, dry bool) error {
	cfg, err := loadConfig(gf, false)
	if err != nil {
		return err
	}

	home, _ := os.UserHomeDir()
	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }

	if err := app.SafePurgeTarget(cfg.DataDir, home, exists); err != nil {
		return withCode(exitFailure, err)
	}

	paths := app.PurgePaths(cfg.DataDir, exists)
	out := cmd.OutOrStdout()

	fmt.Fprintf(out, "Baremetal data in %s:\n", cfg.DataDir)

	for _, p := range paths {
		fmt.Fprintf(out, "  %s\n", p)
	}

	if dry {
		fmt.Fprintln(out, "(dry run: nothing deleted)")

		return nil
	}

	// A running controller holds this lock; refuse rather than pull files from under it.
	lock, err := platform.Lock(filepath.Join(cfg.DataDir, "baremetal.lock"))
	if err != nil {
		return withCode(exitFailure, fmt.Errorf("%w: stop Baremetal first", err))
	}

	if !yes {
		ok, err := pr.confirm("Permanently delete the paths above?", false)
		if err != nil || !ok {
			_ = lock.Unlock()

			return withCode(exitFailure, errors.New("aborted"))
		}
	}

	_ = lock.Unlock()

	if err := app.Purge(cfg.DataDir, paths); err != nil {
		return err
	}

	fmt.Fprintln(out, "data removed")

	return nil
}
