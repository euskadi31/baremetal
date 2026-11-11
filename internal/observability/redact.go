// Package observability provides structured logging with consistent secret
// redaction. Every log line, error shown to the user and diagnostic file goes
// through the same Redactor so credentials never reach disk or terminals.
package observability

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
)

const redacted = "[REDACTED]"

// Token-shaped values are scrubbed even when nobody registered them.
var patterns = []*regexp.Regexp{
	regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`github_pat_[A-Za-z0-9_]{20,}`),
	regexp.MustCompile(`(?is)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?-----END [A-Z ]*PRIVATE KEY-----`),
	regexp.MustCompile(`(?i)(bearer|token)\s+[A-Za-z0-9._~+/=-]{20,}`),
	// JIT configs and installation tokens are long base64/JWT blobs.
	regexp.MustCompile(`eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{5,}`),
	regexp.MustCompile(`[A-Za-z0-9+/]{200,}={0,2}`),
	regexp.MustCompile(`(?i)ACTIONS_RUNNER_INPUT_JITCONFIG=\S+`),
}

// Redactor removes secrets from text.
type Redactor struct {
	mu      sync.RWMutex
	secrets []string
}

// NewRedactor returns a Redactor with the built-in token patterns.
func NewRedactor() *Redactor { return &Redactor{} }

// Add registers an exact secret value to scrub. Very short values are ignored
// to avoid mangling ordinary text.
func (r *Redactor) Add(secret string) {
	if len(strings.TrimSpace(secret)) < 6 {
		return
	}

	r.mu.Lock()
	r.secrets = append(r.secrets, secret)
	// Longest first so a secret containing another is fully replaced.
	sort.Slice(r.secrets, func(i, j int) bool { return len(r.secrets[i]) > len(r.secrets[j]) })
	r.mu.Unlock()
}

// Redact scrubs s.
func (r *Redactor) Redact(s string) string {
	if r != nil {
		r.mu.RLock()
		for _, sec := range r.secrets {
			s = strings.ReplaceAll(s, sec, redacted)
		}
		r.mu.RUnlock()
	}

	for _, p := range patterns {
		s = p.ReplaceAllString(s, redacted)
	}

	return s
}

// Writer wraps w so everything written is redacted line by line.
func (r *Redactor) Writer(w io.Writer) io.Writer { return &redactWriter{r: r, w: w} }

type redactWriter struct {
	r *Redactor
	w io.Writer
}

func (rw *redactWriter) Write(p []byte) (int, error) {
	if _, err := io.WriteString(rw.w, rw.r.Redact(string(p))); err != nil {
		return 0, err
	}

	return len(p), nil
}

// handler scrubs messages and attribute values before delegating.
type handler struct {
	inner slog.Handler
	r     *Redactor
}

func (h handler) Enabled(ctx context.Context, l slog.Level) bool { return h.inner.Enabled(ctx, l) }

func (h handler) Handle(ctx context.Context, rec slog.Record) error {
	out := slog.NewRecord(rec.Time, rec.Level, h.r.Redact(rec.Message), rec.PC)

	rec.Attrs(func(a slog.Attr) bool {
		out.AddAttrs(h.scrub(a))

		return true
	})

	return h.inner.Handle(ctx, out)
}

func (h handler) scrub(a slog.Attr) slog.Attr {
	v := a.Value.Resolve()

	switch v.Kind() {
	case slog.KindString:
		return slog.String(a.Key, h.r.Redact(v.String()))
	case slog.KindGroup:
		attrs := v.Group()
		out := make([]any, 0, len(attrs))

		for _, g := range attrs {
			out = append(out, h.scrub(g))
		}

		return slog.Group(a.Key, out...)
	case slog.KindAny:
		switch x := v.Any().(type) {
		case error:
			return slog.String(a.Key, h.r.Redact(x.Error()))
		case fmt.Stringer:
			return slog.String(a.Key, h.r.Redact(x.String()))
		}

		return slog.String(a.Key, h.r.Redact(fmt.Sprint(v.Any())))
	}

	return a
}

func (h handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	scrubbed := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		scrubbed[i] = h.scrub(a)
	}

	return handler{inner: h.inner.WithAttrs(scrubbed), r: h.r}
}

func (h handler) WithGroup(name string) slog.Handler {
	return handler{inner: h.inner.WithGroup(name), r: h.r}
}

// NewLogger builds a redacting slog.Logger. format is "text" or "json".
func NewLogger(w io.Writer, level, format string, r *Redactor) (*slog.Logger, error) {
	var lvl slog.Level
	if err := lvl.UnmarshalText([]byte(level)); err != nil {
		return nil, fmt.Errorf("invalid log level %q: %w", level, err)
	}

	opts := &slog.HandlerOptions{Level: lvl}

	var inner slog.Handler

	switch format {
	case "json":
		inner = slog.NewJSONHandler(w, opts)
	case "text", "":
		inner = slog.NewTextHandler(w, opts)
	default:
		return nil, errors.New("invalid log format " + format)
	}

	return slog.New(handler{inner: inner, r: r}), nil
}

// RotatingFile is an io.Writer that appends to a log file and rotates it when
// it exceeds MaxBytes, keeping Keep old files (path.1 … path.N).
type RotatingFile struct {
	Path     string
	MaxBytes int64
	Keep     int

	mu   sync.Mutex
	f    *os.File
	size int64
}

// Write implements io.Writer.
func (r *RotatingFile) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.f == nil {
		if err := r.open(); err != nil {
			return 0, err
		}
	}

	if r.MaxBytes > 0 && r.size+int64(len(p)) > r.MaxBytes {
		if err := r.rotate(); err != nil {
			return 0, err
		}
	}

	n, err := r.f.Write(p)
	r.size += int64(n)

	return n, err
}

func (r *RotatingFile) open() error {
	f, err := os.OpenFile(r.Path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600) //nolint:gosec // operator-chosen log path
	if err != nil {
		return err
	}

	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()

		return err
	}

	r.f, r.size = f, fi.Size()

	return nil
}

func (r *RotatingFile) rotate() error {
	_ = r.f.Close()
	r.f = nil

	keep := max(r.Keep, 1)

	_ = os.Remove(fmt.Sprintf("%s.%d", r.Path, keep))

	for i := keep - 1; i >= 1; i-- {
		_ = os.Rename(fmt.Sprintf("%s.%d", r.Path, i), fmt.Sprintf("%s.%d", r.Path, i+1))
	}

	if err := os.Rename(r.Path, r.Path+".1"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	return r.open()
}

// Close closes the file.
func (r *RotatingFile) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.f == nil {
		return nil
	}

	err := r.f.Close()
	r.f = nil

	return err
}

// RedactErr returns an error whose message is redacted. The original error is
// kept in the chain for errors.Is/As.
func (r *Redactor) RedactErr(err error) error {
	if err == nil {
		return nil
	}

	msg := r.Redact(err.Error())
	if msg == err.Error() {
		return err
	}

	return &redactedError{msg: msg, err: err}
}

type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }
