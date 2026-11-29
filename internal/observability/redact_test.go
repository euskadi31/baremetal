package observability

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestRedactPatterns(t *testing.T) {
	t.Parallel()

	r := NewRedactor()

	secrets := []string{
		"ghp_abcdefghijklmnopqrstuvwxyz0123456789",
		"gho_abcdefghijklmnopqrstuvwxyz0123456789",
		"ghs_abcdefghijklmnopqrstuvwxyz0123456789",
		"github_pat_11AAAAAAA0abcdefghijklmnopqrstuvwxyz",
		"Bearer abcdefghijklmnopqrstuvwxyz0123456789",
		"eyJhbGciOiJSUzI1NiJ9.eyJpc3MiOiIxMjMifQ.c2lnbmF0dXJl",
		"-----BEGIN RSA PRIVATE KEY-----\nMIIabc\n-----END RSA PRIVATE KEY-----",
		"ACTIONS_RUNNER_INPUT_JITCONFIG=abc123",
		strings.Repeat("QUJD", 80), // long base64 blob, e.g. an encoded JIT config
	}

	for _, s := range secrets {
		got := r.Redact("before " + s + " after")
		if strings.Contains(got, s) || !strings.Contains(got, "[REDACTED]") || !strings.Contains(got, "before") {
			t.Errorf("not redacted: %q → %q", s, got)
		}
	}

	if got := r.Redact("normal text with 12345 and short words"); got != "normal text with 12345 and short words" {
		t.Fatalf("over-redaction: %q", got)
	}
}

func TestRedactRegisteredSecrets(t *testing.T) {
	t.Parallel()

	r := NewRedactor()
	r.Add("my-secret-value")
	r.Add("my-secret-value-extended") // longer secret containing the shorter one
	r.Add("abc")                      // too short: ignored

	got := r.Redact("x my-secret-value-extended y my-secret-value z abc")
	if strings.Contains(got, "secret") || !strings.Contains(got, "abc") {
		t.Fatalf("%q", got)
	}

	var nilR *Redactor
	if nilR.Redact("ok") != "ok" {
		t.Fatal("nil redactor must still work")
	}
}

type stringer struct{}

func (stringer) String() string { return "stringer ghp_abcdefghijklmnopqrstuvwxyz0123456789" }

func TestLoggerRedactsEverywhere(t *testing.T) {
	t.Parallel()

	r := NewRedactor()
	r.Add("hunter2hunter2")

	for _, format := range []string{"text", "json"} {
		var buf bytes.Buffer

		log, err := NewLogger(&buf, "debug", format, r)
		if err != nil {
			t.Fatal(err)
		}

		log.With("pre", "hunter2hunter2").WithGroup("g").Info("msg hunter2hunter2",
			"err", errors.New("failed with hunter2hunter2"),
			"obj", stringer{},
			"num", 42,
			slog.Group("inner", "k", "hunter2hunter2"),
			"any", struct{ A string }{"hunter2hunter2"},
		)

		out := buf.String()
		if strings.Contains(out, "hunter2hunter2") || strings.Contains(out, "ghp_abc") {
			t.Errorf("%s: secret leaked: %s", format, out)
		}

		if !strings.Contains(out, "42") {
			t.Errorf("%s: non-string attrs must survive: %s", format, out)
		}
	}

	if _, err := NewLogger(&bytes.Buffer{}, "loud", "text", r); err == nil {
		t.Fatal("bad level")
	}

	if _, err := NewLogger(&bytes.Buffer{}, "info", "xml", r); err == nil {
		t.Fatal("bad format")
	}
}

func TestRedactWriter(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	r := NewRedactor()
	r.Add("topsecretvalue")

	n, err := r.Writer(&buf).Write([]byte("a topsecretvalue b"))
	if err != nil || n != len("a topsecretvalue b") || strings.Contains(buf.String(), "topsecret") {
		t.Fatalf("%d %v %q", n, err, buf.String())
	}
}

func TestRotatingFile(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "bm.log")
	rf := &RotatingFile{Path: path, MaxBytes: 50, Keep: 2}

	for i := range 10 {
		if _, err := rf.Write([]byte(strings.Repeat(string(rune('a'+i)), 20) + "\n")); err != nil {
			t.Fatal(err)
		}
	}

	if err := rf.Close(); err != nil {
		t.Fatal(err)
	}

	for _, p := range []string{path, path + ".1", path + ".2"} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("missing %s: %v", p, err)
		}
	}

	if _, err := os.Stat(path + ".3"); err == nil {
		t.Error("rotation must keep at most Keep files")
	}

	fi, _ := os.Stat(path)
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 { // Windows has no POSIX mode bits
		t.Errorf("log file mode %v, want 0600", fi.Mode().Perm())
	}

	if err := rf.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRedactErr(t *testing.T) {
	t.Parallel()

	r := NewRedactor()
	r.Add("supersecretvalue")

	if r.RedactErr(nil) != nil {
		t.Fatal("nil must stay nil")
	}

	plain := errors.New("nothing to hide")
	if !errors.Is(r.RedactErr(plain), plain) {
		t.Fatal("errors without secrets must be returned unchanged")
	}

	cause := errors.New("login failed for supersecretvalue")
	got := r.RedactErr(cause)

	if strings.Contains(got.Error(), "supersecret") {
		t.Fatalf("leaked: %v", got)
	}

	if !errors.Is(got, cause) {
		t.Fatal("redacted error must keep the original in the chain")
	}
}
