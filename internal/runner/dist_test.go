package runner

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func makeTarGz(t *testing.T, files map[string]string, extra ...tar.Header) []byte {
	t.Helper()

	var buf bytes.Buffer

	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}

		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}

	for _, h := range extra {
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
	}

	_ = tw.Close()
	_ = gz.Close()

	return buf.Bytes()
}

func makeZip(t *testing.T, files map[string]string) []byte {
	t.Helper()

	var buf bytes.Buffer

	zw := zip.NewWriter(&buf)

	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}

		_, _ = w.Write([]byte(body))
	}

	_ = zw.Close()

	return buf.Bytes()
}

func sum(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

type fakeReleases struct {
	srv       *httptest.Server
	downloads atomic.Int32
	archive   []byte
	digest    string
	useBody   bool
	tag       string
}

func newFakeReleases(t *testing.T, archive []byte, digest string) *fakeReleases {
	t.Helper()

	f := &fakeReleases{archive: archive, digest: digest, tag: "v2.999.0"}
	mux := http.NewServeMux()

	release := func(w http.ResponseWriter, _ *http.Request) {
		name, _ := AssetName(runtime.GOOS, runtime.GOARCH, f.tag)
		if name == "" {
			name = "actions-runner-linux-x64-2.999.0.tar.gz"
		}

		asset := map[string]string{"name": name, "browser_download_url": f.srv.URL + "/download/" + name}
		body := ""

		if f.useBody {
			body = name + " <!-- BEGIN SHA x -->" + f.digest + "<!-- END SHA x -->"
		} else if f.digest != "" {
			asset["digest"] = "sha256:" + f.digest
		}

		_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": f.tag, "body": body, "assets": []any{asset}})
	}

	mux.HandleFunc("/releases/latest", release)
	mux.HandleFunc("/releases/tags/", release)
	mux.HandleFunc("/download/", func(w http.ResponseWriter, _ *http.Request) {
		f.downloads.Add(1)
		_, _ = w.Write(f.archive)
	})

	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)

	return f
}

func (f *fakeReleases) cache(dir string) *Cache {
	return &Cache{Dir: dir, Source: Source{APIBase: f.srv.URL + "/releases", DownloadPrefix: f.srv.URL + "/download/", HTTP: f.srv.Client()}}
}

func archiveFor(t *testing.T) []byte {
	t.Helper()

	files := map[string]string{"run.sh": "#!/bin/sh\n", "bin/Runner.Listener": "x"}
	if runtime.GOOS == "windows" {
		return makeZip(t, files)
	}

	return makeTarGz(t, files)
}

func TestEnsureDownloadsVerifiesAndCaches(t *testing.T) {
	if _, err := AssetName(runtime.GOOS, runtime.GOARCH, "v1"); err != nil {
		t.Skip("platform has no official runner")
	}

	arc := archiveFor(t)
	f := newFakeReleases(t, arc, sum(arc))
	c := f.cache(t.TempDir())

	d, err := c.Ensure(context.Background(), runtime.GOOS, runtime.GOARCH, "latest")
	if err != nil {
		t.Fatal(err)
	}

	if d.Tag != "v2.999.0" {
		t.Fatalf("tag %s", d.Tag)
	}

	if _, err := os.Stat(filepath.Join(d.Dir, "bin", "Runner.Listener")); err != nil {
		t.Fatal(err)
	}

	// Second call, pinned tag, must come from cache without downloading.
	if _, err := c.Ensure(context.Background(), runtime.GOOS, runtime.GOARCH, "v2.999.0"); err != nil {
		t.Fatal(err)
	}

	if f.downloads.Load() != 1 {
		t.Fatalf("downloads = %d, want 1", f.downloads.Load())
	}

	// "latest" with the API unreachable falls back to the newest cached copy.
	f.srv.Close()

	d2, err := c.Ensure(context.Background(), runtime.GOOS, runtime.GOARCH, "latest")
	if err != nil || d2.Dir != d.Dir {
		t.Fatalf("offline fallback failed: %v", err)
	}
}

func TestEnsureChecksumFromReleaseBody(t *testing.T) {
	if _, err := AssetName(runtime.GOOS, runtime.GOARCH, "v1"); err != nil {
		t.Skip("platform has no official runner")
	}

	arc := archiveFor(t)
	f := newFakeReleases(t, arc, sum(arc))
	f.useBody = true

	if _, err := f.cache(t.TempDir()).Ensure(context.Background(), runtime.GOOS, runtime.GOARCH, "v2.999.0"); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureRejections(t *testing.T) {
	if _, err := AssetName(runtime.GOOS, runtime.GOARCH, "v1"); err != nil {
		t.Skip("platform has no official runner")
	}

	arc := archiveFor(t)

	t.Run("checksum mismatch", func(t *testing.T) {
		f := newFakeReleases(t, arc, sum([]byte("other")))
		dir := t.TempDir()

		_, err := f.cache(dir).Ensure(context.Background(), runtime.GOOS, runtime.GOARCH, "v2.999.0")
		if !errors.Is(err, ErrChecksum) {
			t.Fatalf("got %v", err)
		}

		// A failed download must leave nothing that looks verified.
		if d := f.cache(dir).lookup(runtime.GOOS, runtime.GOARCH, "v2.999.0"); d != nil {
			t.Fatal("corrupt download was cached")
		}
	})

	t.Run("no checksum", func(t *testing.T) {
		f := newFakeReleases(t, arc, "")

		_, err := f.cache(t.TempDir()).Ensure(context.Background(), runtime.GOOS, runtime.GOARCH, "v2.999.0")
		if !errors.Is(err, ErrNoChecksum) {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("untrusted url", func(t *testing.T) {
		f := newFakeReleases(t, arc, sum(arc))
		c := f.cache(t.TempDir())
		c.Source.DownloadPrefix = "https://github.com/actions/runner/releases/download/"

		_, err := c.Ensure(context.Background(), runtime.GOOS, runtime.GOARCH, "v2.999.0")
		if !errors.Is(err, ErrUntrustedURL) {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("unsupported platform", func(t *testing.T) {
		f := newFakeReleases(t, arc, sum(arc))

		_, err := f.cache(t.TempDir()).Ensure(context.Background(), "plan9", "mips", "v2.999.0")
		if !errors.Is(err, ErrUnsupportedPlatform) {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("api error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "no", 500) }))
		defer srv.Close()

		c := &Cache{Dir: t.TempDir(), Source: Source{APIBase: srv.URL, DownloadPrefix: srv.URL, HTTP: srv.Client()}}
		if _, err := c.Ensure(context.Background(), runtime.GOOS, runtime.GOARCH, "v1.0.0"); err == nil {
			t.Fatal("want error")
		}
	})
}

func TestAssetName(t *testing.T) {
	t.Parallel()

	tests := []struct{ os, arch, want string }{
		{"linux", "amd64", "actions-runner-linux-x64-2.338.2.tar.gz"},
		{"linux", "arm64", "actions-runner-linux-arm64-2.338.2.tar.gz"},
		{"darwin", "arm64", "actions-runner-osx-arm64-2.338.2.tar.gz"},
		{"darwin", "amd64", "actions-runner-osx-x64-2.338.2.tar.gz"},
		{"windows", "amd64", "actions-runner-win-x64-2.338.2.zip"},
		{"windows", "arm64", "actions-runner-win-arm64-2.338.2.zip"},
	}

	for _, tt := range tests {
		got, err := AssetName(tt.os, tt.arch, "v2.338.2")
		if err != nil || got != tt.want {
			t.Errorf("%s/%s: %q %v", tt.os, tt.arch, got, err)
		}
	}

	if _, err := AssetName("freebsd", "amd64", "v1"); !errors.Is(err, ErrUnsupportedPlatform) {
		t.Fatal("want unsupported")
	}
}

func TestSafeJoin(t *testing.T) {
	t.Parallel()

	root := filepath.Join(string(filepath.Separator), "r")

	good := []string{"a", "a/b/c", "./a", "a/../a", "."}
	for _, g := range good {
		if _, err := SafeJoin(root, g); err != nil {
			t.Errorf("%q should be accepted: %v", g, err)
		}
	}

	bad := []string{"../x", "a/../../x", "/etc/passwd", "..", `..\x`, "C:/x", "a/../../../etc"}
	for _, b := range bad {
		if _, err := SafeJoin(root, b); !errors.Is(err, ErrUnsafeArchive) {
			t.Errorf("%q should be rejected, got %v", b, err)
		}
	}
}

func FuzzSafeJoin(f *testing.F) {
	for _, s := range []string{"a", "../a", "/a", "a/../../b", `..\a`, ""} {
		f.Add(s)
	}

	root := filepath.Join(string(filepath.Separator), "root")

	f.Fuzz(func(t *testing.T, name string) {
		p, err := SafeJoin(root, name)
		if err != nil {
			return
		}

		rel, err := filepath.Rel(root, p)
		if err != nil || rel == ".." || len(rel) >= 3 && rel[:3] == ".."+string(filepath.Separator) {
			t.Fatalf("SafeJoin(%q) escaped root: %s", name, p)
		}
	})
}

func TestExtractTarRejectsTraversalAndSpecials(t *testing.T) {
	t.Parallel()

	cases := map[string][]tar.Header{
		"traversal":                {{Name: "../evil", Typeflag: tar.TypeReg, Mode: 0o644}},
		"absolute":                 {{Name: "/etc/evil", Typeflag: tar.TypeReg, Mode: 0o644}},
		"symlink escape":           {{Name: "l", Typeflag: tar.TypeSymlink, Linkname: "../../etc/passwd"}},
		"abs symlink":              {{Name: "l", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}},
		"rooted symlink (windows)": {{Name: "l", Typeflag: tar.TypeSymlink, Linkname: `\Windows\System32`}},
		"drive symlink":            {{Name: "l", Typeflag: tar.TypeSymlink, Linkname: `C:\Windows`}},
		"hardlink":                 {{Name: "h", Typeflag: tar.TypeLink, Linkname: "x"}},
		"device":                   {{Name: "d", Typeflag: tar.TypeChar}},
	}

	for name, hdrs := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			arc := filepath.Join(dir, "a.tar.gz")

			if err := os.WriteFile(arc, makeTarGz(t, nil, hdrs...), 0o600); err != nil {
				t.Fatal(err)
			}

			err := Extract(arc, filepath.Join(dir, "out"))
			if !errors.Is(err, ErrUnsafeArchive) {
				t.Fatalf("got %v", err)
			}

			if _, statErr := os.Stat(filepath.Join(dir, "evil")); statErr == nil {
				t.Fatal("file escaped extraction root")
			}
		})
	}
}

func TestExtractTarOKWithInternalSymlink(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	arc := filepath.Join(dir, "a.tar.gz")
	data := makeTarGz(t, map[string]string{"bin/tool": "x"}, tar.Header{Name: "bin/alias", Typeflag: tar.TypeSymlink, Linkname: "tool"})

	if err := os.WriteFile(arc, data, 0o600); err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(dir, "out")
	if err := Extract(arc, out); err != nil {
		t.Fatal(err)
	}

	if runtime.GOOS != "windows" {
		fi, err := os.Stat(filepath.Join(out, "bin", "tool"))
		if err != nil || fi.Mode().Perm()&0o100 == 0 {
			t.Fatalf("executable bit lost: %v %v", fi, err)
		}
	}
}

func TestExtractZip(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	arc := filepath.Join(dir, "a.zip")

	if err := os.WriteFile(arc, makeZip(t, map[string]string{"run.cmd": "x", "bin/a.dll": "y"}), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := Extract(arc, filepath.Join(dir, "out")); err != nil {
		t.Fatal(err)
	}

	bad := filepath.Join(dir, "bad.zip")
	if err := os.WriteFile(bad, makeZip(t, map[string]string{"../evil": "z"}), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := Extract(bad, filepath.Join(dir, "out2")); !errors.Is(err, ErrUnsafeArchive) {
		t.Fatalf("got %v", err)
	}
}

func TestExtractCorruptArchive(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	arc := filepath.Join(dir, "a.tar.gz")
	_ = os.WriteFile(arc, []byte("not gzip"), 0o600)

	if err := Extract(arc, filepath.Join(dir, "o")); err == nil {
		t.Fatal("want error")
	}

	if err := Extract(filepath.Join(dir, "missing.tar.gz"), filepath.Join(dir, "o2")); err == nil {
		t.Fatal("want error")
	}
}

func TestCloneTree(t *testing.T) {
	t.Parallel()

	src := filepath.Join(t.TempDir(), "src")
	if err := os.MkdirAll(filepath.Join(src, "bin"), 0o750); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(src, "bin", "tool"), []byte("x"), 0o755); err != nil { //nolint:gosec // test fixture needs exec bit
		t.Fatal(err)
	}

	if runtime.GOOS != "windows" {
		if err := os.Symlink("tool", filepath.Join(src, "bin", "alias")); err != nil {
			t.Fatal(err)
		}
	}

	dst := filepath.Join(t.TempDir(), "inst", "runner")
	if err := CloneTree(src, dst); err != nil {
		t.Fatal(err)
	}

	// The clone must be independent: writing into it never changes the cache.
	if err := os.WriteFile(filepath.Join(dst, "bin", "tool"), []byte("changed"), 0o755); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}

	orig, _ := os.ReadFile(filepath.Join(src, "bin", "tool"))
	if string(orig) != "x" {
		t.Fatal("clone shares storage with the verified cache")
	}

	// copyTree fallback path directly.
	if err := copyTree(src, filepath.Join(t.TempDir(), "plain")); err != nil {
		t.Fatal(err)
	}
}

func TestCompareTags(t *testing.T) {
	t.Parallel()

	if compareTags("v2.338.2", "v2.99.0") <= 0 || compareTags("v2.1", "v2.1.0") != 0 || compareTags("v1.0.0", "v2.0.0") >= 0 {
		t.Fatal("compareTags wrong")
	}
}

func TestEnsureUsesCacheForPinnedTagWithoutNetwork(t *testing.T) {
	if _, err := AssetName(runtime.GOOS, runtime.GOARCH, "v1"); err != nil {
		t.Skip("platform has no official runner")
	}

	arc := archiveFor(t)
	f := newFakeReleases(t, arc, sum(arc))
	c := f.cache(t.TempDir())

	if _, err := c.Ensure(context.Background(), runtime.GOOS, runtime.GOARCH, "v2.999.0"); err != nil {
		t.Fatal(err)
	}

	f.srv.Close() // network gone

	d, err := c.Ensure(context.Background(), runtime.GOOS, runtime.GOARCH, "v2.999.0")
	if err != nil || d.Tag != "v2.999.0" {
		t.Fatalf("pinned tag must be served from cache offline: %v", err)
	}
}

func TestEnsureLatestWithNoCacheAndNoNetworkFails(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "down", http.StatusServiceUnavailable) }))
	defer srv.Close()

	c := &Cache{Dir: t.TempDir(), Source: Source{APIBase: srv.URL, DownloadPrefix: srv.URL, HTTP: srv.Client()}}
	if _, err := c.Ensure(context.Background(), runtime.GOOS, runtime.GOARCH, "latest"); err == nil {
		t.Fatal("want error")
	}
}

func TestOfficialSourceAndNewCache(t *testing.T) {
	t.Parallel()

	s := OfficialSource()
	if s.APIBase != "https://api.github.com/repos/actions/runner/releases" || s.DownloadPrefix != "https://github.com/actions/runner/releases/download/" {
		t.Fatalf("official source must point at actions/runner: %+v", s)
	}

	if c := NewCache("/x"); c.Dir != "/x" || c.Source.HTTP == nil {
		t.Fatal("NewCache")
	}
}

func TestExtractZipRejectsSymlinkAndOversize(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	var buf bytes.Buffer

	zw := zip.NewWriter(&buf)
	h := &zip.FileHeader{Name: "link"}
	h.SetMode(os.ModeSymlink | 0o777)

	w, _ := zw.CreateHeader(h)
	_, _ = w.Write([]byte("/etc/passwd"))
	_ = zw.Close()

	arc := filepath.Join(dir, "s.zip")
	_ = os.WriteFile(arc, buf.Bytes(), 0o600)

	if err := Extract(arc, filepath.Join(dir, "o")); !errors.Is(err, ErrUnsafeArchive) {
		t.Fatalf("zip symlinks must be rejected, got %v", err)
	}
}

func TestLatestResolutionIsCached(t *testing.T) {
	if _, err := AssetName(runtime.GOOS, runtime.GOARCH, "v1"); err != nil {
		t.Skip("platform has no official runner")
	}

	arc := archiveFor(t)

	var apiCalls atomic.Int32

	f := newFakeReleases(t, arc, sum(arc))
	wrapped := f.srv.Config.Handler
	f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/releases/latest") {
			apiCalls.Add(1)
		}

		wrapped.ServeHTTP(w, r)
	})

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c := f.cache(t.TempDir())
	c.Now = func() time.Time { return now }

	for range 5 { // a burst of runner starts
		if _, err := c.Ensure(context.Background(), runtime.GOOS, runtime.GOARCH, "latest"); err != nil {
			t.Fatal(err)
		}
	}

	if apiCalls.Load() != 1 {
		t.Fatalf("API calls = %d, want 1 within the TTL", apiCalls.Load())
	}

	now = now.Add(2 * time.Hour)

	if _, err := c.Ensure(context.Background(), runtime.GOOS, runtime.GOARCH, "latest"); err != nil {
		t.Fatal(err)
	}

	if apiCalls.Load() != 2 {
		t.Fatalf("API calls = %d, want a refresh after the TTL", apiCalls.Load())
	}
}
