package runner

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// CloneTree creates a private writable copy of a verified distribution for one
// runner instance. The runner writes its credentials and work files into its
// own root, so instances must never share a directory. On macOS this uses
// APFS copy-on-write cloning, which is near-instant and space-free.
func CloneTree(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return err
	}

	if ok, err := fastClone(src, dst); err != nil {
		return err
	} else if ok {
		return nil
	}

	return copyTree(src, dst)
}

func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error { //nolint:gosec // G122: src is our own verified cache, not attacker-writable; symlinks are copied as links
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}

		target := filepath.Join(dst, rel)

		info, err := d.Info()
		if err != nil {
			return err
		}

		switch {
		case d.IsDir():
			return os.MkdirAll(target, info.Mode().Perm()|0o700)
		case info.Mode()&os.ModeSymlink != 0:
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}

			return os.Symlink(link, target) //nolint:gosec // G122: src is our own verified cache, copied as-is
		case info.Mode().IsRegular():
			in, err := os.Open(p) //nolint:gosec // p is inside the verified cache
			if err != nil {
				return err
			}
			defer in.Close()

			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_EXCL, info.Mode().Perm()|0o600) //nolint:gosec // target under instance dir
			if err != nil {
				return err
			}

			if _, err := io.Copy(out, in); err != nil {
				_ = out.Close()

				return err
			}

			return out.Close()
		default:
			return fmt.Errorf("unsupported file type in distribution: %s", p)
		}
	})
}
