package e2e

import (
	"log/slog"
	"os"
)

// testLogger logs to stderr when BAREMETAL_E2E_DEBUG is set, else discards.
func testLogger() *slog.Logger {
	if os.Getenv("BAREMETAL_E2E_DEBUG") != "" {
		return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}

	return slog.New(slog.DiscardHandler)
}
