// Package cachetrim keeps shared cache directories (build caches reused from
// one job to the next) under a size limit by deleting the files used least
// recently, instead of wiping the whole cache.
package cachetrim

import (
	"container/heap"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/euskadi31/baremetal/internal/resources"
)

// Result describes one trim of a directory.
type Result struct {
	// Size is the total size of the files found before trimming.
	Size resources.Bytes
	// Removed is the size of the files deleted, Files their number.
	Removed resources.Bytes
	Files   int
	// Skipped lists the build trees found and left alone (see BuildTree).
	// Their files count neither toward Size nor toward the limit.
	Skipped []Skipped
}

// Skipped is a build tool's working tree found in a cache directory.
type Skipped struct {
	Path string
	Kind string // what BuildTree recognized, e.g. "a Bazel output base"
}

// buildTreeMarkers are files that only a build tool's working tree holds.
// Such a tree is not a cache of independent files: the tool keeps believing
// that the sources it fetched or the outputs it built are present, so
// deleting some of them breaks the next builds ("couldn't find file", a tool
// that looks installed but is missing) until the whole tree is wiped.
var buildTreeMarkers = []struct{ file, kind string }{
	{"DO_NOT_BUILD_HERE", "a Bazel output base"},
	{".rustc_info.json", "a Cargo target directory"},
}

// BuildTree reports which build tool's working tree dir is, or "" when it
// recognizes none. Trim leaves such trees alone.
func BuildTree(dir string) string {
	for _, m := range buildTreeMarkers {
		if _, err := os.Lstat(filepath.Join(dir, m.file)); err == nil {
			return m.kind
		}
	}

	return ""
}

// After is the size left once the trim is done.
func (r Result) After() resources.Bytes { return r.Size - r.Removed }

// Target is the size a trim brings an over-limit directory back to: a margin
// below the limit, so the next job does not push it over at once.
func Target(limit resources.Bytes) resources.Bytes { return limit / 10 * 9 }

// Trim measures dir and, when it exceeds limit, deletes the least recently
// used files (by access or modification time, whichever is later) until it is
// back to Target(limit). Files used after keepSince are never deleted; the zero
// time keeps none back. Trim never follows symbolic links (a link is deleted,
// not its target), never deletes directories, and never leaves dir. A missing
// dir is an empty cache. Files that cannot be deleted are skipped; the first
// such error is returned with the result. A build tree (see BuildTree), dir
// itself or one below it, is never touched: it is listed in Result.Skipped.
func Trim(ctx context.Context, dir string, limit resources.Bytes, keepSince time.Time) (Result, error) {
	root, err := filepath.EvalSymlinks(dir) // a configured path may itself be a link (/tmp on macOS)
	if errors.Is(err, fs.ErrNotExist) {
		return Result{}, nil
	}

	if err != nil {
		return Result{}, err
	}

	if info, err := os.Stat(root); err != nil {
		return Result{}, err
	} else if !info.IsDir() {
		return Result{}, fmt.Errorf("%s is not a directory", dir)
	}

	if kind := BuildTree(root); kind != "" {
		return Result{Skipped: []Skipped{{Path: dir, Kind: kind}}}, nil
	}

	// First pass: total size only, so a cache under its limit costs no memory.
	var res Result

	err = walk(ctx, root, func(_ string, size resources.Bytes, _ time.Time) { res.Size += size },
		func(s Skipped) { res.Skipped = append(res.Skipped, s) })
	if err != nil || res.Size <= limit {
		return res, err
	}

	// Second pass: keep the oldest files whose total covers what must go. The
	// heap holds the newest of them on top, so a file older than the top
	// replaces it whenever the rest still covers the need.
	need := res.Size - Target(limit)

	var (
		oldest  byNewest
		covered resources.Bytes
	)

	err = walk(ctx, root, func(path string, size resources.Bytes, used time.Time) {
		if !keepSince.IsZero() && used.After(keepSince) {
			return
		}

		heap.Push(&oldest, file{path: path, size: size, used: used})
		covered += size

		for oldest.Len() > 0 && covered-oldest[0].size >= need {
			covered -= oldest.popNewest().size
		}
	}, nil)
	if err != nil {
		return res, err
	}

	victims := make([]file, oldest.Len())
	for i := len(victims) - 1; i >= 0; i-- {
		victims[i] = oldest.popNewest()
	}

	var firstErr error

	for _, f := range victims { // oldest first
		if err := ctx.Err(); err != nil {
			return res, err
		}

		if err := os.Remove(f.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			if firstErr == nil {
				firstErr = err
			}

			continue
		}

		res.Removed += f.size
		res.Files++
	}

	return res, firstErr
}

// walk calls fn for every regular file and symbolic link below root, without
// following links. Unreadable directories are skipped, and files that vanish
// during the walk are ignored: jobs may be using the cache. Build trees below
// root are not entered; onSkip, when set, is told about each.
func walk(ctx context.Context, root string, fn func(path string, size resources.Bytes, used time.Time), onSkip func(Skipped)) error {
	n := 0

	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == root {
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}

				return err
			}

			if d != nil && d.IsDir() {
				return fs.SkipDir
			}

			return nil
		}

		if n++; n%1024 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}

		if d.IsDir() {
			if path == root {
				return nil
			}

			if kind := BuildTree(path); kind != "" {
				if onSkip != nil {
					onSkip(Skipped{Path: path, Kind: kind})
				}

				return fs.SkipDir
			}

			return nil
		}

		if !d.Type().IsRegular() && d.Type()&fs.ModeSymlink == 0 {
			return nil
		}

		info, err := d.Info()
		if err != nil {
			return nil //nolint:nilerr // the file vanished: nothing to count or delete
		}

		used := info.ModTime()
		if at := accessTime(info); at.After(used) {
			used = at
		}

		fn(path, resources.Bytes(info.Size()), used)

		return nil
	})
}

type file struct {
	path string
	size resources.Bytes
	used time.Time
}

// byNewest is a max-heap on last use (path breaks ties, for determinism).
type byNewest []file

func (h byNewest) Len() int { return len(h) }

func (h byNewest) Less(i, j int) bool {
	if !h[i].used.Equal(h[j].used) {
		return h[i].used.After(h[j].used)
	}

	return h[i].path > h[j].path
}

func (h byNewest) Swap(i, j int) { h[i], h[j] = h[j], h[i] }

func (h *byNewest) Push(x any) {
	if f, ok := x.(file); ok {
		*h = append(*h, f)
	}
}

// popNewest removes and returns the most recently used file.
func (h *byNewest) popNewest() file {
	f, _ := heap.Pop(h).(file)

	return f
}

func (h *byNewest) Pop() any {
	old := *h
	f := old[len(old)-1]
	*h = old[:len(old)-1]

	return f
}
