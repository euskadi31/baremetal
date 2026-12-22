package cachetrim

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/euskadi31/baremetal/internal/resources"
)

// put writes a file of size bytes whose last use is at.
func put(t *testing.T, path string, size int, at time.Time) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool {
	_, err := os.Lstat(path)

	return err == nil
}

func TestTrimRemovesLeastRecentlyUsedFirst(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	now := time.Now()

	// 10 files of 100 bytes, f0 the oldest, spread over sub-directories.
	paths := make([]string, 10)
	for i := range paths {
		paths[i] = filepath.Join(dir, "cas", string(rune('a'+i%3)), "f"+string(rune('0'+i)))
		put(t, paths[i], 100, now.Add(-time.Duration(10-i)*time.Hour))
	}

	// 1000 bytes against a 700 limit: back to 630, so the 4 oldest go.
	res, err := Trim(context.Background(), dir, 700, time.Time{})
	if err != nil {
		t.Fatal(err)
	}

	if res.Size != 1000 || res.Removed != 400 || res.Files != 4 || res.After() != 600 {
		t.Fatalf("got %+v", res)
	}

	for i, p := range paths {
		if exists(p) == (i < 4) {
			t.Errorf("f%d: exists=%v", i, exists(p))
		}
	}

	if !exists(filepath.Join(dir, "cas", "a")) {
		t.Error("directories must be kept")
	}

	// Under the limit now: nothing more goes.
	if res, err := Trim(context.Background(), dir, 700, time.Time{}); err != nil || res.Files != 0 || res.Size != 600 {
		t.Fatalf("second trim: %+v %v", res, err)
	}
}

func TestTrimKeepsRecentlyUsedFiles(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	now := time.Now()

	put(t, filepath.Join(dir, "old"), 100, now.Add(-3*time.Hour))
	put(t, filepath.Join(dir, "recent1"), 100, now.Add(-10*time.Minute))
	put(t, filepath.Join(dir, "recent2"), 100, now.Add(-5*time.Minute))

	// Everything would have to go, but files used in the last hour are kept.
	res, err := Trim(context.Background(), dir, 50, now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}

	if res.Files != 1 || res.After() != 200 || exists(filepath.Join(dir, "old")) || !exists(filepath.Join(dir, "recent1")) {
		t.Fatalf("got %+v", res)
	}
}

func TestTrimUsesAccessTime(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	now := time.Now()

	// "read" was written long ago but read recently: it is in use, "written" is not.
	read, written := filepath.Join(dir, "read"), filepath.Join(dir, "written")
	put(t, read, 100, now.Add(-5*time.Hour))
	put(t, written, 100, now.Add(-2*time.Hour))

	if err := os.Chtimes(read, now.Add(-time.Minute), now.Add(-5*time.Hour)); err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(read)
	if err != nil {
		t.Fatal(err)
	}

	if at := accessTime(info); at.Before(now.Add(-time.Hour)) {
		t.Skipf("access time not reported on %s (%v)", runtime.GOOS, at)
	}

	if _, err := Trim(context.Background(), dir, 150, time.Time{}); err != nil {
		t.Fatal(err)
	}

	if !exists(read) || exists(written) {
		t.Fatalf("read=%v written=%v", exists(read), exists(written))
	}
}

func TestTrimNeverLeavesTheDirectory(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("symbolic links need privileges on Windows")
	}

	outside := t.TempDir()
	target := filepath.Join(outside, "precious")
	put(t, target, 1000, time.Now().Add(-100*time.Hour))

	cache := t.TempDir()
	put(t, filepath.Join(cache, "entry"), 100, time.Now())

	if err := os.Symlink(outside, filepath.Join(cache, "dirlink")); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(target, filepath.Join(cache, "filelink")); err != nil {
		t.Fatal(err)
	}

	if _, err := Trim(context.Background(), cache, 1, time.Time{}); err != nil {
		t.Fatal(err)
	}

	if !exists(target) {
		t.Fatal("a file outside the cache was deleted through a link")
	}

	if exists(filepath.Join(cache, "filelink")) || exists(filepath.Join(cache, "entry")) {
		t.Fatal("entries of the cache were not deleted")
	}

	// The configured path itself may be a link to the cache.
	linked := filepath.Join(outside, "cache-link")
	if err := os.Symlink(cache, linked); err != nil {
		t.Fatal(err)
	}

	put(t, filepath.Join(cache, "again"), 100, time.Now())

	if res, err := Trim(context.Background(), linked, 1, time.Time{}); err != nil || res.Files != 1 {
		t.Fatalf("trim through a linked root: %+v %v", res, err)
	}
}

func TestTrimMissingDirectory(t *testing.T) {
	t.Parallel()

	res, err := Trim(context.Background(), filepath.Join(t.TempDir(), "absent"), resources.GiB, time.Time{})
	if err != nil || res.Size != 0 {
		t.Fatalf("got %+v %v", res, err)
	}
}

func TestTrimRefusesAFile(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "not-a-cache")
	put(t, path, 100, time.Now().Add(-time.Hour))

	if _, err := Trim(context.Background(), path, 1, time.Time{}); err == nil || !exists(path) {
		t.Fatalf("a file named as a cache was trimmed: %v", err)
	}
}

func TestTrimStopsWhenCancelled(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	for i := range 3 {
		put(t, filepath.Join(dir, string(rune('a'+i))), 100, time.Now().Add(-time.Hour))
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if res, err := Trim(ctx, dir, 1, time.Time{}); err == nil || res.Files != 0 {
		t.Fatalf("got %+v %v", res, err)
	}
}

func TestTarget(t *testing.T) {
	t.Parallel()

	if got := Target(10 * resources.GiB); got != 9*resources.GiB {
		t.Fatalf("got %v", got)
	}
}

// A Bazel output base or a Cargo target directory inside a cache is left
// whole: deleting the oldest of its files breaks the next builds.
func TestTrimLeavesBuildTreesAlone(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	old := time.Now().Add(-48 * time.Hour)

	cas := filepath.Join(dir, "disk-cache", "cas", "f")
	put(t, cas, 100, time.Now())

	bazel := filepath.Join(dir, "bazel-output")
	put(t, filepath.Join(bazel, "DO_NOT_BUILD_HERE"), 10, old)
	src := filepath.Join(bazel, "external", "crate", "src", "lib.rs")
	put(t, src, 1000, old)

	cargo := filepath.Join(dir, "cargo-target")
	put(t, filepath.Join(cargo, ".rustc_info.json"), 10, old)
	out := filepath.Join(cargo, "debug", "build", "x", "out", "bindings.rs")
	put(t, out, 1000, old)

	res, err := Trim(context.Background(), dir, 50, time.Time{})
	if err != nil {
		t.Fatal(err)
	}

	if !exists(src) || !exists(out) {
		t.Fatal("a file of a build tree was deleted")
	}

	if exists(cas) || res.Size != 100 || res.Files != 1 {
		t.Fatalf("the cache itself must still be trimmed, without counting the build trees: %+v", res)
	}

	got := map[string]string{}
	for _, s := range res.Skipped {
		got[filepath.Base(s.Path)] = s.Kind
	}

	if got["bazel-output"] != "a Bazel output base" || got["cargo-target"] != "a Cargo target directory" || len(got) != 2 {
		t.Fatalf("skipped: %+v", res.Skipped)
	}

	// Pointed at a build tree itself, Trim deletes nothing.
	res, err = Trim(context.Background(), bazel, 1, time.Time{})
	if err != nil || res.Files != 0 || len(res.Skipped) != 1 || res.Skipped[0].Path != bazel || !exists(src) {
		t.Fatalf("%+v %v", res, err)
	}
}
