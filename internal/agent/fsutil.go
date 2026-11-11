package agent

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// within reports whether path is strictly inside root after cleaning. It is
// the guard that restricts every destructive operation to Baremetal-owned
// directories.
func within(root, path string) bool {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	if err != nil {
		return false
	}

	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// removeInstanceDir deletes a runner instance directory. Job workloads
// routinely leave read-only trees behind (Go module cache, Gradle, Cargo),
// so on failure it relaxes permissions and retries; on Windows it also
// retries to ride out transient sharing violations while handles close.
func removeInstanceDir(root, dir string) error {
	if !within(root, dir) {
		return fmt.Errorf("refusing to delete %q: outside work root %q", dir, root)
	}

	// Never follow a symlinked instance dir out of the work root.
	if fi, err := os.Lstat(dir); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return os.Remove(dir)
	}

	attempts := 1
	if runtime.GOOS == "windows" {
		attempts = 5
	}

	var err error

	for i := range attempts {
		if err = os.RemoveAll(dir); err == nil {
			return nil
		}

		makeWritable(dir)

		if err = os.RemoveAll(dir); err == nil {
			return nil
		}

		if i < attempts-1 {
			time.Sleep(time.Duration(i+1) * 200 * time.Millisecond)
		}
	}

	return err
}

// makeWritable grants the owner rwx on every directory (and rw on files) under
// dir, without following symlinks.
func makeWritable(dir string) {
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error { //nolint:gosec // G122: best-effort chmod inside a Baremetal-owned instance dir; symlinks are skipped
		if err != nil && !errors.Is(err, fs.ErrPermission) {
			return nil
		}

		if d != nil && d.Type()&fs.ModeSymlink != 0 {
			return nil
		}

		mode := os.FileMode(0o600)
		if d == nil || d.IsDir() {
			mode = 0o700
		}

		_ = os.Chmod(p, mode) //nolint:gosec // G122: best-effort chmod inside a Baremetal-owned instance dir; symlinks are skipped above

		return nil
	})
}

// tailFile returns up to n trailing bytes of a file (best effort).
func tailFile(path string, n int64) []byte {
	f, err := os.Open(path) //nolint:gosec // path built from instance dir
	if err != nil {
		return nil
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return nil
	}

	off := max(fi.Size()-n, 0)
	buf := make([]byte, fi.Size()-off)

	if _, err := f.ReadAt(buf, off); err != nil && len(buf) == 0 {
		return nil
	}

	return buf
}
