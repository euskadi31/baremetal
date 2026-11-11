package agent

import (
	"bytes"
	"io"
	"strings"
	"sync"
)

// Markers printed by the official runner (verified against
// actions/runner src/Runner.Listener).
const (
	markerListening = "Listening for Jobs"
	markerRunning   = "Running job:"
)

// outputWriter tees runner output to a log file, redacts secrets, and
// recognizes the lifecycle markers.
type outputWriter struct {
	mu      sync.Mutex
	dst     io.Writer
	secrets []string
	buf     bytes.Buffer
	onReady func()
	onJob   func()
}

func (w *outputWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.buf.Write(p)

	for {
		line, err := w.buf.ReadString('\n')
		if err != nil {
			// Incomplete line: keep it for the next write (bounded).
			rest := line
			w.buf.Reset()

			if len(rest) < 64<<10 {
				w.buf.WriteString(rest)
			}

			break
		}

		w.line(line)
	}

	return len(p), nil
}

func (w *outputWriter) line(line string) {
	for _, s := range w.secrets {
		if s != "" {
			line = strings.ReplaceAll(line, s, "[REDACTED]")
		}
	}

	if w.dst != nil {
		_, _ = io.WriteString(w.dst, line)
	}

	switch {
	case w.onReady != nil && strings.Contains(line, markerListening):
		w.onReady()
	case w.onJob != nil && strings.Contains(line, markerRunning):
		w.onJob()
	}
}
