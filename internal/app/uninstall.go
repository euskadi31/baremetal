package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// ErrUnsafePath is returned when a purge target does not look like a Baremetal
// data directory.
var ErrUnsafePath = errors.New("refusing to delete: path is not a Baremetal data directory")

// purgeEntries are the only children of the data directory that Baremetal owns
// and `uninstall --purge-data` removes. Anything else in the directory is left
// untouched, so a data_dir pointed at a shared location cannot lose user files.
var purgeEntries = []string{
	"config.yaml", "config.yaml.bak", "state.db", "state.db-wal", "state.db-shm", "baremetal.lock",
	"logs", "work", "diagnostics", "cache", "secrets", "pki",
}

// protectedDirs are directories that are never acceptable purge targets.
var protectedDirs = []string{
	"/", "/bin", "/boot", "/dev", "/etc", "/home", "/lib", "/opt", "/private", "/proc", "/root", "/sbin", "/sys", "/tmp",
	"/usr", "/var", "/Users", "/Library", "/Applications", "/System", "/Volumes",
	`c:\windows`, `c:\users`, `c:\program files`, `c:\programdata`,
}

// SafePurgeTarget validates that dataDir may be purged. It rejects empty or
// relative paths, filesystem/drive roots, the home directory and its ancestors,
// well-known system directories, and any directory that lacks our own
// config.yaml or state.db marker.
func SafePurgeTarget(dataDir, home string, exists func(string) bool) error {
	if dataDir == "" || !filepath.IsAbs(dataDir) {
		return fmt.Errorf("%w: %q is not an absolute path", ErrUnsafePath, dataDir)
	}

	clean := filepath.Clean(dataDir)

	if vol := filepath.VolumeName(clean); clean == vol+string(filepath.Separator) || clean == vol {
		return fmt.Errorf("%w: %s is a filesystem root", ErrUnsafePath, clean)
	}

	norm := func(p string) string {
		p = filepath.Clean(p)
		if runtime.GOOS == "windows" {
			p = strings.ToLower(p)
		}

		return p
	}

	c := norm(clean)

	for _, p := range protectedDirs {
		if c == norm(p) {
			return fmt.Errorf("%w: %s is a system directory", ErrUnsafePath, clean)
		}
	}

	if home != "" {
		h := norm(home)
		if c == h || strings.HasPrefix(h, c+string(filepath.Separator)) {
			return fmt.Errorf("%w: %s is (or contains) your home directory", ErrUnsafePath, clean)
		}
	}

	if !exists(filepath.Join(clean, "config.yaml")) && !exists(filepath.Join(clean, "state.db")) {
		return fmt.Errorf("%w: %s has neither config.yaml nor state.db, so it does not look like a Baremetal data directory", ErrUnsafePath, clean)
	}

	return nil
}

// PurgePaths lists the owned entries that exist inside dataDir.
func PurgePaths(dataDir string, exists func(string) bool) []string {
	var out []string

	for _, e := range purgeEntries {
		p := filepath.Join(dataDir, e)
		if exists(p) {
			out = append(out, p)
		}
	}

	return out
}

// Purge deletes the given paths (as produced by PurgePaths) and then removes
// dataDir itself only if it is empty.
func Purge(dataDir string, paths []string) error {
	for _, p := range paths {
		if filepath.Dir(p) != filepath.Clean(dataDir) {
			return fmt.Errorf("%w: %s is not directly inside %s", ErrUnsafePath, p, dataDir)
		}

		if err := removeAllWritable(p); err != nil {
			return fmt.Errorf("remove %s: %w", p, err)
		}
	}

	// Succeeds only when empty; foreign files keep the directory alive.
	if err := os.Remove(dataDir); err != nil && !errors.Is(err, os.ErrNotExist) && !isNotEmpty(err) {
		return err
	}

	return nil
}

func isNotEmpty(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "not empty") || strings.Contains(err.Error(), "directory is not empty"))
}

// removeAllWritable removes p, relaxing permissions first (job workspaces
// often contain read-only trees).
func removeAllWritable(p string) error {
	if err := os.RemoveAll(p); err == nil {
		return nil
	}

	_ = filepath.WalkDir(p, func(q string, d os.DirEntry, _ error) error { //nolint:gosec // G122: best-effort chmod of Baremetal-owned paths before deletion; symlinks are skipped
		if d != nil && d.Type()&os.ModeSymlink == 0 {
			if d.IsDir() {
				_ = os.Chmod(q, 0o700) //nolint:gosec // G122: best-effort chmod of Baremetal-owned paths before deletion
			} else {
				_ = os.Chmod(q, 0o600) //nolint:gosec // G122: best-effort chmod of Baremetal-owned paths before deletion
			}
		}

		return nil
	})

	return os.RemoveAll(p)
}
