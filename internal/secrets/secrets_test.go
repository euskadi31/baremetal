package secrets

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestSaveLoadRoundTripAndPermissions(t *testing.T) {
	file := filepath.Join(t.TempDir(), "secrets", "tok")

	if err := Save(file, "  s3cret "); err != nil {
		t.Fatal(err)
	}

	if runtime.GOOS != "windows" {
		fi, _ := os.Stat(file)
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("file mode %v", fi.Mode().Perm())
		}

		di, _ := os.Stat(filepath.Dir(file))
		if di.Mode().Perm() != 0o700 {
			t.Fatalf("dir mode %v", di.Mode().Perm())
		}
	}

	got, err := Load("", file)
	if err != nil || got != "s3cret" {
		t.Fatalf("%q %v", got, err)
	}

	// Overwrite replaces content.
	if err := Save(file, "other"); err != nil {
		t.Fatal(err)
	}

	if got, _ := Load("", file); got != "other" {
		t.Fatalf("%q", got)
	}
}

func TestLoadPrecedenceAndErrors(t *testing.T) {
	file := filepath.Join(t.TempDir(), "tok")
	_ = Save(file, "from-file")

	t.Setenv("BM_TEST_TOKEN", " from-env ")

	if got, _ := Load("BM_TEST_TOKEN", file); got != "from-env" {
		t.Fatalf("env must win: %q", got)
	}

	t.Setenv("BM_TEST_TOKEN", "")

	if got, _ := Load("BM_TEST_TOKEN", file); got != "from-file" {
		t.Fatalf("fallback to file: %q", got)
	}

	if _, err := Load("", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v", err)
	}

	if _, err := Load("", filepath.Join(t.TempDir(), "missing")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v", err)
	}

	empty := filepath.Join(t.TempDir(), "empty")
	_ = os.WriteFile(empty, []byte("  \n"), 0o600)

	if _, err := Load("", empty); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty file: %v", err)
	}
}

func TestLoadRejectsWorldReadable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix permissions")
	}

	file := filepath.Join(t.TempDir(), "tok")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil { //nolint:gosec // intentionally insecure fixture
		t.Fatal(err)
	}

	if _, err := Load("", file); !errors.Is(err, ErrInsecure) {
		t.Fatalf("got %v", err)
	}
}

func TestSaveErrors(t *testing.T) {
	t.Parallel()

	// Parent is a file, not a directory.
	blocker := filepath.Join(t.TempDir(), "file")
	_ = os.WriteFile(blocker, nil, 0o600)

	if err := Save(filepath.Join(blocker, "sub", "tok"), "x"); err == nil {
		t.Fatal("want error")
	}
}
