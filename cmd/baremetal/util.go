package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/euskadi31/baremetal/internal/app"
	"github.com/euskadi31/baremetal/internal/config"
	"github.com/euskadi31/baremetal/internal/storage"
)

// loadConfig loads and (optionally) validates the configuration file.
func loadConfig(gf *globalFlags, validate bool) (*config.Config, error) {
	path := gf.configPath
	if path == "" {
		path = config.DefaultConfigPath()
	}

	cfg, err := config.Load(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, withCode(exitConfig, fmt.Errorf("configuration file %s not found: run `baremetal init --github <url>` first", path))
		}

		return nil, withCode(exitConfig, err)
	}

	if validate {
		if err := cfg.Validate(); err != nil {
			return nil, withCode(exitConfig, err)
		}
	}

	return cfg, nil
}

// openStore opens the controller database read-mostly for CLI commands. It
// never creates a database: a missing one means the controller never ran.
func openStore(cmd *cobra.Command, cfg *config.Config) (*storage.Store, error) {
	if _, err := os.Stat(app.DBPath(cfg)); err != nil {
		return nil, withCode(exitNotReady, app.ErrNotRunning)
	}

	s, err := storage.Open(cmd.Context(), app.DBPath(cfg))
	if err != nil {
		return nil, withCode(exitNotReady, err)
	}

	return s, nil
}

func printJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")

	return enc.Encode(v)
}

func newTable(w io.Writer) *tabwriter.Writer { return tabwriter.NewWriter(w, 0, 0, 2, ' ', 0) }

func humanAge(t time.Time) string {
	if t.IsZero() {
		return "-"
	}

	d := time.Since(t).Round(time.Second)

	switch {
	case d < 0:
		return "0s"
	case d < time.Minute:
		return d.String()
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh%dm", int(d.Hours()), int(d.Minutes())%60)
	}

	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

// prompter asks questions on a terminal; with --yes it accepts defaults.
type prompter struct {
	in  *bufio.Reader
	out io.Writer
	yes bool
}

func newPrompter(cmd *cobra.Command, yes bool) *prompter {
	return &prompter{in: bufio.NewReader(cmd.InOrStdin()), out: cmd.ErrOrStderr(), yes: yes}
}

var errNoInput = errors.New("input required but running non-interactively: pass the value as a flag or use --yes")

func (p *prompter) ask(question, def string) (string, error) {
	if p.yes {
		if def == "" {
			return "", errNoInput
		}

		return def, nil
	}

	if def != "" {
		fmt.Fprintf(p.out, "%s [%s]: ", question, def)
	} else {
		fmt.Fprintf(p.out, "%s: ", question)
	}

	line, err := p.in.ReadString('\n')
	if err != nil && line == "" {
		return "", errNoInput
	}

	line = strings.TrimSpace(line)
	if line == "" {
		return def, nil
	}

	return line, nil
}

func (p *prompter) confirm(question string, def bool) (bool, error) {
	if p.yes {
		return def, nil
	}

	d := "y/N"
	if def {
		d = "Y/n"
	}

	fmt.Fprintf(p.out, "%s [%s]: ", question, d)

	line, err := p.in.ReadString('\n')
	if err != nil && line == "" {
		return def, errNoInput
	}

	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true, nil
	case "n", "no":
		return false, nil
	}

	return def, nil
}

// secret reads a value without echo when stdin is a terminal.
func (p *prompter) secret(question string) (string, error) {
	if p.yes {
		return "", errNoInput
	}

	fmt.Fprintf(p.out, "%s: ", question)

	if f, ok := p.in2().(*os.File); ok && term.IsTerminal(int(f.Fd())) { //nolint:gosec // fd fits int
		b, err := term.ReadPassword(int(f.Fd())) //nolint:gosec // fd fits int

		fmt.Fprintln(p.out)

		return strings.TrimSpace(string(b)), err
	}

	line, err := p.in.ReadString('\n')
	if err != nil && line == "" {
		return "", errNoInput
	}

	return strings.TrimSpace(line), nil
}

func (p *prompter) in2() io.Reader { return os.Stdin }
