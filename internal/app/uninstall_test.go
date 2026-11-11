package app

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestSafePurgeTarget(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	data := filepath.Join(home, "Library", "Baremetal")

	have := map[string]bool{
		filepath.Join(data, "config.yaml"):               true,
		filepath.Join(home, "Documents", "config.yaml"):  true, // looks like a marker but is the wrong place
		filepath.Join(home, "config.yaml"):               true,
		filepath.Join(filepath.Dir(home), "config.yaml"): true,
		filepath.Join(home, "only-state", "state.db"):    true,
	}
	exists := func(p string) bool { return have[p] }

	tests := []struct {
		name string
		path string
		ok   bool
	}{
		{"proper data dir", data, true},
		{"state db marker only", filepath.Join(home, "only-state"), true},
		{"empty", "", false},
		{"relative", "data", false},
		{"filesystem root", string(filepath.Separator), false},
		{"home directory itself", home, false},
		{"ancestor of home", filepath.Dir(home), false},
		{"no marker", filepath.Join(home, "Pictures"), false},
		{"system dir /etc", "/etc", false},
		{"system dir /usr", "/usr", false},
		{"system dir /var", "/var", false},
		{"dotdot cleaned to a protected dir", "/var/lib/../../etc", false},
	}

	if runtime.GOOS == "windows" {
		tests = tests[:0]
		tests = append(tests, struct {
			name string
			path string
			ok   bool
		}{"drive root", `C:\`, false}, struct {
			name string
			path string
			ok   bool
		}{"windows dir", `C:\Windows`, false})
	}

	for _, tt := range tests {
		err := SafePurgeTarget(tt.path, home, exists)
		if (err == nil) != tt.ok {
			t.Errorf("%s (%q): err=%v, want ok=%v", tt.name, tt.path, err, tt.ok)
		}

		if err != nil && !errors.Is(err, ErrUnsafePath) {
			t.Errorf("%s: error must wrap ErrUnsafePath: %v", tt.name, err)
		}
	}
}

func TestPurgeRemovesOnlyOwnedEntries(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "bm")

	mk := func(rel string, content string) {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	mk("config.yaml", "x")
	mk("state.db", "x")
	mk("secrets/github-token", "x")
	mk("work/r1/_work/ro/file", "x")
	mk("my-own-notes.txt", "keep me") // not ours

	// A read-only tree, like a Go module cache left by a job.
	_ = os.Chmod(filepath.Join(dir, "work", "r1", "_work", "ro", "file"), 0o400)
	_ = os.Chmod(filepath.Join(dir, "work", "r1", "_work", "ro"), 0o500)

	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }
	paths := PurgePaths(dir, exists)

	if len(paths) != 4 {
		t.Fatalf("expected 4 owned entries, got %v", paths)
	}

	if err := Purge(dir, paths); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(dir, "my-own-notes.txt")); err != nil {
		t.Fatal("foreign file must survive a purge")
	}

	for _, p := range paths {
		if exists(p) {
			t.Errorf("%s not removed", p)
		}
	}

	// The directory itself stays because it is not empty.
	if !exists(dir) {
		t.Fatal("directory with foreign files must remain")
	}

	// Once empty it is removed too.
	_ = os.Remove(filepath.Join(dir, "my-own-notes.txt"))

	if err := Purge(dir, nil); err != nil || exists(dir) {
		t.Fatalf("%v", err)
	}

	// Paths outside the data dir are refused outright.
	other := t.TempDir()
	if err := Purge(dir, []string{filepath.Join(other, "x")}); !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("got %v", err)
	}
}
