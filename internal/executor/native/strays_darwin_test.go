//go:build darwin

package native

import (
	"slices"
	"testing"
)

func TestParsePSExecutables(t *testing.T) {
	t.Parallel()

	out := []byte("    1 /sbin/launchd\n" +
		"23998 /Users/ci/Library/Application Support/Baremetal/work/r1/build/Example App.app/Contents/MacOS/Example App\n" +
		"garbage\n" +
		"  42 \n")

	got := parsePSExecutables(out)
	want := []procExe{
		{pid: 1, path: "/sbin/launchd"},
		{pid: 23998, path: "/Users/ci/Library/Application Support/Baremetal/work/r1/build/Example App.app/Contents/MacOS/Example App"},
	}

	if !slices.Equal(got, want) {
		t.Fatalf("got %+v", got)
	}
}
