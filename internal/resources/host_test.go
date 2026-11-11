package resources

import "testing"

func TestDetectHost(t *testing.T) {
	t.Parallel()

	h, err := DetectHost(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	if h.CPUs < 1 || h.Memory <= 0 || h.DiskFree <= 0 || h.OS == "" || h.Arch == "" {
		t.Fatalf("implausible host: %+v", h)
	}
}

func TestDetectHostMissingDir(t *testing.T) {
	t.Parallel()

	if _, err := DetectHost("/definitely/not/here"); err == nil {
		t.Skip("platform tolerates missing path")
	}
}

func TestOfferable(t *testing.T) {
	t.Parallel()

	h := Host{CPUs: 8, Memory: 16 * GiB, DiskFree: 200 * GiB}

	got := h.Offerable(Reserve{CPU: Cores(2), Memory: 4 * GiB, Disk: 50 * GiB})
	want := Spec{Cores(6), 12 * GiB, 150 * GiB}

	if got != want {
		t.Fatalf("got %+v want %+v", got, want)
	}

	// Reserves larger than the host floor at zero instead of going negative.
	if got := h.Offerable(Reserve{CPU: Cores(99), Memory: 99 * GiB, Disk: 999 * GiB}); !got.IsZero() {
		t.Fatalf("got %+v", got)
	}
}
