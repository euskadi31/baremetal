package platform

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestLockExclusive(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "lock")

	l1, err := Lock(path)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := Lock(path); !errors.Is(err, ErrLocked) {
		t.Fatalf("second lock must fail with ErrLocked, got %v", err)
	}

	if err := l1.Unlock(); err != nil {
		t.Fatal(err)
	}

	l2, err := Lock(path)
	if err != nil {
		t.Fatalf("lock must be reacquirable after unlock: %v", err)
	}

	_ = l2.Unlock()
	_ = l2.Unlock() // idempotent

	var nilLock *FileLock
	if nilLock.Unlock() != nil {
		t.Fatal("nil unlock")
	}
}
