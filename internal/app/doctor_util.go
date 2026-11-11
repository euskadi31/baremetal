package app

import (
	"io"
	"log/slog"

	"github.com/euskadi31/baremetal/internal/observability"
)

func nilLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func newRedactor() *observability.Redactor { return observability.NewRedactor() }
