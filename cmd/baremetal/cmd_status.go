package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/euskadi31/baremetal/internal/app"
	"github.com/euskadi31/baremetal/internal/config"
	"github.com/euskadi31/baremetal/internal/controller"
	"github.com/euskadi31/baremetal/internal/runner"
	"github.com/euskadi31/baremetal/internal/storage"
)

// controllerAlive reports whether the published status is fresh.
func controllerAlive(st *controller.Status) bool {
	return st != nil && time.Since(st.UpdatedAt) < 30*time.Second
}

func readStatus(ctx context.Context, s *storage.Store) (*controller.Status, error) {
	raw, err := s.GetMeta(ctx, controller.StatusMetaKey)
	if errors.Is(err, storage.ErrNotFound) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	var st controller.Status
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return nil, err
	}

	return &st, nil
}

func newStatusCmd(gf *globalFlags) *cobra.Command {
	c := &cobra.Command{
		Use:   "status",
		Short: "Show controller, GitHub, pools, nodes and runner activity",
		Long: `Shows what Baremetal is doing right now: whether the controller is running,
GitHub connectivity, registered scale sets with their current demand, connected
nodes with available and reserved resources, active runners, failed
provisioning attempts and recent cleanup errors.

Exit code 3 means the controller state is not available.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadConfig(gf, false)
			if err != nil {
				return err
			}

			s, err := openStore(cmd, cfg)
			if err != nil {
				return err
			}
			defer s.Close()

			return printStatus(cmd, gf, cfg, s)
		},
	}

	c.Flags().BoolVar(&gf.json, "json", false, "output JSON")

	return c
}

type statusReport struct {
	Alive          bool               `json:"controller_running"`
	Status         *controller.Status `json:"status,omitempty"`
	ActiveRunners  []*runner.Instance `json:"active_runners"`
	FailedAttempts []storage.Attempt  `json:"recent_failed_attempts"`
	CleanupErrors  []*runner.Instance `json:"cleanup_errors"`
}

func printStatus(cmd *cobra.Command, gf *globalFlags, cfg *config.Config, s *storage.Store) error {
	ctx := cmd.Context()

	st, err := readStatus(ctx, s)
	if err != nil {
		return err
	}

	active, err := s.ListRunners(ctx, true)
	if err != nil {
		return err
	}

	failed, err := s.RecentAttempts(ctx, 5, true)
	if err != nil {
		return err
	}

	rep := statusReport{Alive: controllerAlive(st), Status: st, ActiveRunners: active, FailedAttempts: failed}

	for _, r := range active {
		if r.Cleanup == runner.CleanupError {
			rep.CleanupErrors = append(rep.CleanupErrors, r)
		}
	}

	if gf.json {
		return printJSON(cmd.OutOrStdout(), rep)
	}

	w := cmd.OutOrStdout()

	state := "NOT RUNNING"
	if rep.Alive {
		state = fmt.Sprintf("running (updated %s ago)", humanAge(st.UpdatedAt))
	} else if st != nil {
		state = fmt.Sprintf("NOT RUNNING (last update %s ago)", humanAge(st.UpdatedAt))
	}

	fmt.Fprintf(w, "Baremetal controller: %s\n", state)

	if st == nil {
		fmt.Fprintf(w, "GitHub target:        %s\n\nNo status published yet. Start it with `baremetal run` or your OS service.\n", configTargets(cfg))

		return nil
	}

	target := st.GitHubURL
	if target == "" && len(st.Pools) > 0 {
		urls := []string{}
		for _, p := range st.Pools {
			if !slices.Contains(urls, p.GitHubURL) {
				urls = append(urls, p.GitHubURL)
			}
		}

		target = strings.Join(urls, ", ")
	}

	fmt.Fprintf(w, "Version:              %s\nGitHub target:        %s\n", st.Version, target)

	fmt.Fprintln(w, "\nPools")

	tw := newTable(w)
	fmt.Fprintln(tw, "  NAME\tRUNS-ON\tSCALE SET\tGITHUB\tASSIGNED\tDESIRED\tSTARTING\tIDLE\tRUNNING\tCAPACITY")

	for _, p := range st.Pools {
		gh := "disconnected"
		if p.GitHubConnected {
			gh = "connected"
		}

		fmt.Fprintf(tw, "  %s\t%s\t%d\t%s\t%d\t%d\t%d\t%d\t%d\t%d\n", p.Name, p.RunsOn, p.ScaleSetID, gh, p.AssignedJobs, p.Desired, p.Starting, p.Idle, p.Running, p.Capacity)
	}

	_ = tw.Flush()

	for _, p := range st.Pools {
		if p.GitHubError != "" {
			fmt.Fprintf(w, "  ! %s: %s\n", p.Name, p.GitHubError)
		}
	}

	fmt.Fprintln(w, "\nNodes")

	tw = newTable(w)
	fmt.Fprintln(tw, "  NAME\tOS/ARCH\tSTATE\tRUNNERS\tMAX\tCPU used/total\tMEMORY used/total\tDISK used/total")

	for _, n := range st.Nodes {
		ns := "connected"
		if !n.Connected {
			ns = "DISCONNECTED"
		}

		if n.Draining {
			ns += ",draining"
		}

		fmt.Fprintf(tw, "  %s\t%s/%s\t%s\t%d\t%s\t%s/%s\t%s/%s\t%s/%s\n", n.Name, n.OS, n.Arch, ns, n.Runners, maxRunnersLabel(n.MaxRunners),
			n.Reserved.CPU, n.Capacity.CPU, n.Reserved.Memory.Human(), n.Capacity.Memory.Human(), n.Reserved.Disk.Human(), n.Capacity.Disk.Human())
	}

	_ = tw.Flush()

	fmt.Fprintf(w, "\nActive runners: %d\n", len(active))

	if len(failed) > 0 {
		fmt.Fprintln(w, "\nRecent failed provisioning attempts")

		for _, a := range failed {
			fmt.Fprintf(w, "  %s  pool=%s node=%s: %s\n", humanAge(a.FinishedAt)+" ago", a.PoolID, a.NodeID, a.Error)
		}
	}

	if len(rep.CleanupErrors) > 0 {
		fmt.Fprintln(w, "\nRunners with cleanup errors (will be retried)")

		for _, r := range rep.CleanupErrors {
			fmt.Fprintf(w, "  %s on %s: %s\n", r.ID, r.NodeID, r.Error)
		}
	}

	return nil
}

func newNodesCmd(gf *globalFlags) *cobra.Command {
	c := &cobra.Command{Use: "nodes", Short: "List and manage fleet nodes"}

	list := &cobra.Command{
		Use:   "list",
		Short: "List nodes and their resources",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadConfig(gf, false)
			if err != nil {
				return err
			}

			s, err := openStore(cmd, cfg)
			if err != nil {
				return err
			}
			defer s.Close()

			nodes, err := s.ListNodes(cmd.Context())
			if err != nil {
				return err
			}

			st, _ := readStatus(cmd.Context(), s)
			live := map[string]controller.NodeStatus{}

			if st != nil && controllerAlive(st) {
				for _, n := range st.Nodes {
					live[n.ID] = n
				}
			}

			if gf.json {
				return printJSON(cmd.OutOrStdout(), map[string]any{"nodes": nodes, "live": live})
			}

			tw := newTable(cmd.OutOrStdout())
			fmt.Fprintln(tw, "NAME\tID\tOS/ARCH\tEXECUTORS\tSTATE\tRUNNERS\tMAX\tCPU\tMEMORY\tDISK\tLAST SEEN")

			for _, n := range nodes {
				state, runners := "unknown (controller not running)", "-"

				if l, ok := live[n.ID]; ok {
					state, runners = "connected", fmt.Sprint(l.Runners)
					if !l.Connected {
						state = "DISCONNECTED"
					}

					// The stored record is written at connect time; the live
					// view follows heartbeats and the node's free disk.
					n.Capacity.Disk = l.Capacity.Disk
					if !l.LastSeen.IsZero() {
						n.LastSeen = l.LastSeen
					}
				} else if controllerAlive(st) {
					state = "DISCONNECTED"
				}

				if n.Draining {
					state += ",draining"
				}

				fmt.Fprintf(tw, "%s\t%s\t%s/%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", n.Name, n.ID, n.OS, n.Arch, strings.Join(n.Executors, ","),
					state, runners, maxRunnersLabel(n.MaxRunners), n.Capacity.CPU, n.Capacity.Memory.Human(), n.Capacity.Disk.Human(), humanAge(n.LastSeen))
			}

			return tw.Flush()
		},
	}

	list.Flags().BoolVar(&gf.json, "json", false, "output JSON")

	var undo bool

	drain := &cobra.Command{
		Use:   "drain <node>",
		Short: "Stop placing new runners on a node (running jobs are not interrupted)",
		Long: `Marks a node as draining. The controller stops scheduling new runners on it
but lets jobs that are already running finish. Use --undo to resume scheduling.
The flag is stored in the controller database and applied within seconds.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := loadConfig(gf, false)
			if err != nil {
				return err
			}

			s, err := openStore(cmd, cfg)
			if err != nil {
				return err
			}
			defer s.Close()

			nodes, err := s.ListNodes(cmd.Context())
			if err != nil {
				return err
			}

			for _, n := range nodes {
				if n.Name == args[0] || n.ID == args[0] {
					if err := s.SetDraining(cmd.Context(), n.ID, !undo); err != nil {
						return err
					}

					verb := "draining"
					if undo {
						verb = "no longer draining"
					}

					fmt.Fprintf(cmd.OutOrStdout(), "node %s is %s; running jobs are unaffected\n", n.Name, verb)

					return nil
				}
			}

			return withCode(exitFailure, fmt.Errorf("no node named %q (see `baremetal nodes list`)", args[0]))
		},
	}

	drain.Flags().BoolVar(&undo, "undo", false, "resume scheduling on the node")

	c.AddCommand(list, drain)

	for _, extra := range nodesSubcommands {
		c.AddCommand(extra(gf))
	}

	return c
}

// nodesSubcommands lets distributed-mode files add `nodes invite` and friends.
var nodesSubcommands []func(*globalFlags) *cobra.Command

func newPoolsCmd(gf *globalFlags) *cobra.Command {
	c := &cobra.Command{Use: "pools", Short: "List runner pools"}

	list := &cobra.Command{
		Use:   "list",
		Short: "List pools with their GitHub scale set and `runs-on` label",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadConfig(gf, false)
			if err != nil {
				return err
			}

			ids := map[string]int{}

			if _, statErr := os.Stat(app.DBPath(cfg)); statErr == nil {
				if s, err := storage.Open(cmd.Context(), app.DBPath(cfg)); err == nil {
					defer s.Close()

					if ss, err := s.ListScaleSets(cmd.Context()); err == nil {
						for _, x := range ss {
							ids[x.PoolID] = x.ScaleSetID
						}
					}
				}
			}

			type row struct {
				Name       string   `json:"name"`
				GitHub     string   `json:"github"`
				RunsOn     string   `json:"runs_on"`
				Labels     []string `json:"labels"`
				ScaleSetID int      `json:"scale_set_id,omitempty"`
				OS         string   `json:"os"`
				Arch       string   `json:"arch"`
				Executor   string   `json:"executor"`
				MinIdle    int      `json:"min_idle"`
				CPU        string   `json:"runner_cpu"`
				Memory     string   `json:"runner_memory"`
				Disk       string   `json:"runner_disk"`
			}

			var rows []row

			// One row per pool and GitHub target it serves (the controller runs
			// one scale set for each).
			for _, t := range cfg.EffectiveTargets() {
				for _, p := range cfg.PoolsFor(t.Name) {
					id := config.PoolID(t.Name, p.Name)
					rows = append(rows, row{id, t.URL, p.Labels[0], p.Labels, ids[id], p.OS, p.Arch, p.Executor, p.MinIdle,
						p.Runner.CPU.String(), p.Runner.Memory.String(), p.Runner.Disk.String()})
				}
			}

			if gf.json {
				return printJSON(cmd.OutOrStdout(), rows)
			}

			tw := newTable(cmd.OutOrStdout())
			fmt.Fprintln(tw, "NAME\tGITHUB\tRUNS-ON\tSCALE SET\tOS/ARCH\tEXECUTOR\tMIN IDLE\tPER-RUNNER CPU/MEM/DISK")

			for _, r := range rows {
				id := "-"
				if r.ScaleSetID != 0 {
					id = fmt.Sprint(r.ScaleSetID)
				}

				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s/%s\t%s\t%d\t%s/%s/%s\n", r.Name, r.GitHub, r.RunsOn, id, r.OS, r.Arch, r.Executor, r.MinIdle, r.CPU, r.Memory, r.Disk)
			}

			return tw.Flush()
		},
	}

	list.Flags().BoolVar(&gf.json, "json", false, "output JSON")
	c.AddCommand(list)

	return c
}

func newRunnersCmd(gf *globalFlags) *cobra.Command {
	c := &cobra.Command{Use: "runners", Short: "Inspect runner instances"}

	var all bool

	list := &cobra.Command{
		Use:   "list",
		Short: "List runner instances (active by default)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadConfig(gf, false)
			if err != nil {
				return err
			}

			s, err := openStore(cmd, cfg)
			if err != nil {
				return err
			}
			defer s.Close()

			rs, err := s.ListRunners(cmd.Context(), !all)
			if err != nil {
				return err
			}

			if gf.json {
				return printJSON(cmd.OutOrStdout(), rs)
			}

			tw := newTable(cmd.OutOrStdout())
			fmt.Fprintln(tw, "ID\tPOOL\tNODE\tSTATE\tEXECUTION\tCLEANUP\tAGE\tERROR")

			for _, r := range rs {
				exec, cleanup := orDash(string(r.Exec)), orDash(string(r.Cleanup))
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.ID, r.PoolID, r.NodeID, r.State, exec, cleanup, humanAge(r.CreatedAt), r.Error)
			}

			return tw.Flush()
		},
	}

	list.Flags().BoolVar(&gf.json, "json", false, "output JSON")
	list.Flags().BoolVar(&all, "all", false, "include finished runners")
	c.AddCommand(list)

	return c
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}

	return s
}

func newLogsCmd(gf *globalFlags) *cobra.Command {
	var (
		lines  int
		follow bool
	)

	c := &cobra.Command{
		Use:   "logs [runner-id]",
		Short: "Show Baremetal logs, or the preserved diagnostics of a runner",
		Long: `Without arguments, prints the tail of the main log file. With a runner ID,
prints the diagnostics saved when that runner finished (exit code and the last
output of the runner process, with secrets redacted).`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := loadConfig(gf, false)
			if err != nil {
				return err
			}

			path := app.LogPath(cfg)

			if len(args) == 1 {
				id := args[0]
				if strings.ContainsAny(id, `/\.`) {
					return withCode(exitConfig, fmt.Errorf("invalid runner id %q", id))
				}

				path = filepath.Join(app.DiagDir(cfg), id+".log")
			}

			return tailLog(cmd.Context(), cmd.OutOrStdout(), path, lines, follow)
		},
	}

	c.Flags().IntVarP(&lines, "lines", "n", 100, "number of lines to show")
	c.Flags().BoolVarP(&follow, "follow", "f", false, "keep printing new lines")

	return c
}

func tailLog(ctx context.Context, w io.Writer, path string, n int, follow bool) error {
	f, err := os.Open(path) //nolint:gosec // path built from the data dir and a validated id
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return withCode(exitNotReady, fmt.Errorf("no log at %s yet", path))
		}

		return err
	}
	defer f.Close()

	var ring []string

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)

	for sc.Scan() {
		ring = append(ring, sc.Text())
		if len(ring) > n {
			ring = ring[1:]
		}
	}

	for _, l := range ring {
		fmt.Fprintln(w, l)
	}

	if !follow {
		return nil
	}

	r := bufio.NewReader(f)

	for {
		line, err := r.ReadString('\n')
		if line != "" {
			fmt.Fprint(w, line)
		}

		if err != nil {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(500 * time.Millisecond):
			}
		}
	}
}

// configTargets lists the configured GitHub target URLs.
func configTargets(cfg *config.Config) string {
	var urls []string
	for _, t := range cfg.EffectiveTargets() {
		urls = append(urls, t.URL)
	}

	return strings.Join(urls, ", ")
}

// maxRunnersLabel shows how many runners a node accepts at once; 0 is as many
// as its free resources allow.
func maxRunnersLabel(n int) string {
	if n == 0 {
		return "auto"
	}

	return strconv.Itoa(n)
}
