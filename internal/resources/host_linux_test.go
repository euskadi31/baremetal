//go:build linux

package resources

import (
	"bufio"
	"strings"
	"testing"
)

func TestParseMeminfo(t *testing.T) {
	t.Parallel()

	got, err := parseMeminfo(bufio.NewScanner(strings.NewReader("MemFree: 1 kB\nMemTotal:       16384 kB\n")))
	if err != nil || got != 16*MiB {
		t.Fatalf("got %v %v", got, err)
	}

	if _, err := parseMeminfo(bufio.NewScanner(strings.NewReader("MemFree: 1 kB\n"))); err == nil {
		t.Fatal("want error when MemTotal absent")
	}
}
