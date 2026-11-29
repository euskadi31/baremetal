package runner

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Official sources. Tests substitute their own Source.
const (
	officialAPI      = "https://api.github.com/repos/actions/runner/releases"
	officialDownload = "https://github.com/actions/runner/releases/download/"

	maxArchiveBytes = 4 << 30 // total extracted size guard
	maxFileBytes    = 2 << 30
)

// Errors returned by distribution acquisition.
var (
	ErrUnsupportedPlatform = errors.New("no official runner distribution for this platform")
	ErrChecksum            = errors.New("runner distribution checksum mismatch")
	ErrNoChecksum          = errors.New("no published SHA-256 checksum for runner asset")
	ErrUntrustedURL        = errors.New("runner download URL is not an official release URL")
	ErrUnsafeArchive       = errors.New("unsafe path in runner archive")
)

// Source locates official runner releases.
type Source struct {
	// APIBase is the releases API endpoint, without trailing slash.
	APIBase string
	// DownloadPrefix is the only URL prefix assets may be downloaded from.
	DownloadPrefix string
	HTTP           *http.Client
}

// OfficialSource returns the production Source for actions/runner.
func OfficialSource() Source {
	return Source{APIBase: officialAPI, DownloadPrefix: officialDownload, HTTP: &http.Client{Timeout: 30 * time.Minute}}
}

// Release is a resolved runner release.
type Release struct {
	Tag    string
	Assets []Asset
}

// Asset is one downloadable file with its published SHA-256.
type Asset struct {
	Name   string
	URL    string
	SHA256 string // lowercase hex
}

type releaseJSON struct {
	TagName string `json:"tag_name"`
	Body    string `json:"body"`
	Assets  []struct {
		Name   string `json:"name"`
		URL    string `json:"browser_download_url"`
		Digest string `json:"digest"`
	} `json:"assets"`
}

var bodySHARe = regexp.MustCompile(`(\S+)\s*<!-- BEGIN SHA [^>]*-->([0-9a-fA-F]{64})<!-- END SHA`)

// Resolve fetches release metadata for tag ("latest" or e.g. "v2.338.2").
func (s Source) Resolve(ctx context.Context, tag string) (*Release, error) {
	endpoint := s.APIBase + "/latest"
	if tag != "" && tag != "latest" {
		endpoint = s.APIBase + "/tags/" + tag
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := s.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch runner release: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch runner release %q: unexpected status %s", tag, resp.Status)
	}

	var rj releaseJSON
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&rj); err != nil {
		return nil, fmt.Errorf("decode runner release: %w", err)
	}

	// Fall back to the checksums published in the release notes when an asset
	// carries no digest field.
	bodySums := map[string]string{}
	for _, m := range bodySHARe.FindAllStringSubmatch(rj.Body, -1) {
		bodySums[m[1]] = strings.ToLower(m[2])
	}

	rel := &Release{Tag: rj.TagName}

	for _, a := range rj.Assets {
		sum := strings.ToLower(strings.TrimPrefix(a.Digest, "sha256:"))
		if sum == "" {
			sum = bodySums[a.Name]
		}

		rel.Assets = append(rel.Assets, Asset{Name: a.Name, URL: a.URL, SHA256: sum})
	}

	return rel, nil
}

// AssetName returns the official asset file name for a platform and version
// tag (e.g. v2.338.2), or ErrUnsupportedPlatform.
func AssetName(goos, goarch, tag string) (string, error) {
	var plat, ext string

	switch goos + "/" + goarch {
	case "linux/amd64":
		plat, ext = "linux-x64", ".tar.gz"
	case "linux/arm64":
		plat, ext = "linux-arm64", ".tar.gz"
	case "darwin/amd64":
		plat, ext = "osx-x64", ".tar.gz"
	case "darwin/arm64":
		plat, ext = "osx-arm64", ".tar.gz"
	case "windows/amd64":
		plat, ext = "win-x64", ".zip"
	case "windows/arm64":
		plat, ext = "win-arm64", ".zip"
	default:
		return "", fmt.Errorf("%w: %s/%s", ErrUnsupportedPlatform, goos, goarch)
	}

	return fmt.Sprintf("actions-runner-%s-%s%s", plat, strings.TrimPrefix(tag, "v"), ext), nil
}

// Distribution is a verified, extracted runner ready to be cloned.
type Distribution struct {
	Tag  string
	Dir  string // extracted runner root
	OS   string
	Arch string
}

// Cache stores verified runner distributions per version and platform.
type Cache struct {
	Dir    string
	Source Source
	// LatestTTL is how long a resolution of "latest" is reused before asking
	// GitHub again; unauthenticated API calls are rate limited to 60/hour.
	// Zero means one hour.
	LatestTTL time.Duration
	// Now returns the current time; defaults to time.Now.
	Now func() time.Time

	mu       sync.Mutex // serializes downloads in-process
	latest   *Release
	latestAt time.Time
}

// NewCache returns a Cache rooted at dir using the official source.
func NewCache(dir string) *Cache { return &Cache{Dir: dir, Source: OfficialSource()} }

// Ensure returns the verified distribution for goos/goarch at tag, downloading
// it when missing. The archive's SHA-256 is verified against the published
// checksum before anything is extracted, and extraction is confined to a
// temporary directory that is atomically renamed into place.
func (c *Cache) Ensure(ctx context.Context, goos, goarch, tag string) (*Distribution, error) {
	if tag == "" || tag == "latest" {
		rel, err := c.resolveLatest(ctx)
		if err != nil {
			if d := c.newestCached(goos, goarch); d != nil {
				return d, nil // offline fallback to the newest verified copy
			}

			return nil, err
		}

		if d := c.lookup(goos, goarch, rel.Tag); d != nil {
			return d, nil
		}

		return c.ensureRelease(ctx, goos, goarch, rel)
	}

	if d := c.lookup(goos, goarch, tag); d != nil {
		return d, nil
	}

	rel, err := c.Source.Resolve(ctx, tag)
	if err != nil {
		return nil, err
	}

	return c.ensureRelease(ctx, goos, goarch, rel)
}

func (c *Cache) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}

	return time.Now()
}

// resolveLatest returns the latest release, reusing a recent resolution so a
// burst of runner starts costs one API call.
func (c *Cache) resolveLatest(ctx context.Context) (*Release, error) {
	ttl := c.LatestTTL
	if ttl == 0 {
		ttl = time.Hour
	}

	c.mu.Lock()
	if c.latest != nil && c.now().Sub(c.latestAt) < ttl {
		rel := c.latest
		c.mu.Unlock()

		return rel, nil
	}
	c.mu.Unlock()

	rel, err := c.Source.Resolve(ctx, "latest")
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	c.latest, c.latestAt = rel, c.now()
	c.mu.Unlock()

	return rel, nil
}

func (c *Cache) platformDir(goos, goarch, tag string) string {
	return filepath.Join(c.Dir, tag, goos+"-"+goarch)
}

func (c *Cache) lookup(goos, goarch, tag string) *Distribution {
	dir := c.platformDir(goos, goarch, tag)
	if _, err := os.Stat(filepath.Join(dir, ".verified")); err != nil {
		return nil
	}

	return &Distribution{Tag: tag, Dir: filepath.Join(dir, "runner"), OS: goos, Arch: goarch}
}

func (c *Cache) newestCached(goos, goarch string) *Distribution {
	entries, err := os.ReadDir(c.Dir)
	if err != nil {
		return nil
	}

	var best *Distribution

	for _, e := range entries {
		if d := c.lookup(goos, goarch, e.Name()); d != nil && (best == nil || compareTags(d.Tag, best.Tag) > 0) {
			best = d
		}
	}

	return best
}

// compareTags compares dotted numeric tags like v2.338.2.
func compareTags(a, b string) int {
	pa, pb := strings.Split(strings.TrimPrefix(a, "v"), "."), strings.Split(strings.TrimPrefix(b, "v"), ".")
	for i := range max(len(pa), len(pb)) {
		var x, y int
		if i < len(pa) {
			_, _ = fmt.Sscanf(pa[i], "%d", &x)
		}

		if i < len(pb) {
			_, _ = fmt.Sscanf(pb[i], "%d", &y)
		}

		if x != y {
			if x > y {
				return 1
			}

			return -1
		}
	}

	return 0
}

func (c *Cache) ensureRelease(ctx context.Context, goos, goarch string, rel *Release) (*Distribution, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if d := c.lookup(goos, goarch, rel.Tag); d != nil {
		return d, nil
	}

	name, err := AssetName(goos, goarch, rel.Tag)
	if err != nil {
		return nil, err
	}

	var asset *Asset

	for i := range rel.Assets {
		if rel.Assets[i].Name == name {
			asset = &rel.Assets[i]

			break
		}
	}

	if asset == nil {
		return nil, fmt.Errorf("%w: release %s has no asset %s", ErrUnsupportedPlatform, rel.Tag, name)
	}

	if asset.SHA256 == "" {
		return nil, fmt.Errorf("%w: %s", ErrNoChecksum, name)
	}

	if !strings.HasPrefix(asset.URL, c.Source.DownloadPrefix) {
		return nil, fmt.Errorf("%w: %s", ErrUntrustedURL, asset.URL)
	}

	final := c.platformDir(goos, goarch, rel.Tag)
	if err := os.MkdirAll(filepath.Dir(final), 0o750); err != nil {
		return nil, err
	}

	work, err := os.MkdirTemp(filepath.Dir(final), ".dl-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(work)

	archive := filepath.Join(work, name)
	if err := c.download(ctx, asset, archive); err != nil {
		return nil, err
	}

	extractDir := filepath.Join(work, "runner")
	if err := Extract(archive, extractDir); err != nil {
		return nil, fmt.Errorf("extract %s: %w", name, err)
	}

	if err := os.WriteFile(filepath.Join(work, ".verified"), []byte(asset.SHA256+"\n"), 0o600); err != nil {
		return nil, err
	}

	if err := os.Remove(archive); err != nil {
		return nil, err
	}

	if err := os.Rename(work, final); err != nil {
		// Another process may have populated the cache concurrently.
		if d := c.lookup(goos, goarch, rel.Tag); d != nil {
			return d, nil
		}

		return nil, fmt.Errorf("install distribution: %w", err)
	}

	return &Distribution{Tag: rel.Tag, Dir: filepath.Join(final, "runner"), OS: goos, Arch: goarch}, nil
}

func (c *Cache) download(ctx context.Context, a *Asset, dst string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.URL, nil)
	if err != nil {
		return err
	}

	resp, err := c.Source.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("download %s: %w", a.Name, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: unexpected status %s", a.Name, resp.Status)
	}

	f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600) //nolint:gosec // dst is inside a private temp dir
	if err != nil {
		return err
	}

	h := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(f, h), resp.Body)

	if closeErr := f.Close(); copyErr == nil {
		copyErr = closeErr
	}

	if copyErr != nil {
		return fmt.Errorf("download %s: %w", a.Name, copyErr)
	}

	if got := hex.EncodeToString(h.Sum(nil)); got != a.SHA256 {
		return fmt.Errorf("%w: %s: expected %s, got %s", ErrChecksum, a.Name, a.SHA256, got)
	}

	return nil
}

// Extract unpacks a .tar.gz or .zip archive into dst, rejecting any entry that
// would escape dst, absolute paths, device files, and oversized content.
func Extract(archive, dst string) error {
	if err := os.MkdirAll(dst, 0o750); err != nil {
		return err
	}

	if strings.HasSuffix(archive, ".zip") {
		return extractZip(archive, dst)
	}

	return extractTarGz(archive, dst)
}

// SafeJoin joins an archive entry name onto root, failing if the result would
// land outside root. It is the single choke point for every extracted path.
func SafeJoin(root, name string) (string, error) {
	clean := path.Clean(strings.ReplaceAll(name, `\`, "/"))
	if clean == "." {
		return root, nil
	}

	if path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") || strings.Contains(clean, ":") {
		return "", fmt.Errorf("%w: %q", ErrUnsafeArchive, name)
	}

	return filepath.Join(root, filepath.FromSlash(clean)), nil
}

func extractTarGz(archive, dst string) error {
	f, err := os.Open(archive) //nolint:gosec // archive path is built by Cache
	if err != nil {
		return err
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()

	tr := tar.NewReader(gz)

	var total int64

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}

		if err != nil {
			return err
		}

		target, err := SafeJoin(dst, hdr.Name)
		if err != nil {
			return err
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o750); err != nil {
				return err
			}
		case tar.TypeReg:
			if hdr.Size > maxFileBytes {
				return fmt.Errorf("%w: %q too large", ErrUnsafeArchive, hdr.Name)
			}

			if total += hdr.Size; total > maxArchiveBytes {
				return fmt.Errorf("%w: archive too large", ErrUnsafeArchive)
			}

			if err := writeFile(target, tr, hdr.FileInfo().Mode()); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if err := makeSymlink(dst, target, hdr.Linkname); err != nil {
				return err
			}
		default:
			// Hard links, devices and FIFOs are not used by the runner archive.
			return fmt.Errorf("%w: unsupported entry type %c for %q", ErrUnsafeArchive, hdr.Typeflag, hdr.Name)
		}
	}
}

func makeSymlink(root, target, linkname string) error {
	// A rooted target is refused on every OS. filepath.IsAbs alone is not
	// enough: on Windows "/etc/passwd" is not absolute, yet the link resolves
	// to the root of the current drive, outside the extraction root.
	if rootedLink(linkname) {
		return fmt.Errorf("%w: symlink %q escapes extraction root", ErrUnsafeArchive, linkname)
	}

	// The link must resolve inside root.
	rel, err := filepath.Rel(root, filepath.Join(filepath.Dir(target), linkname))
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("%w: symlink %q escapes extraction root", ErrUnsafeArchive, linkname)
	}

	if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
		return err
	}

	return os.Symlink(linkname, target)
}

// rootedLink reports whether a symlink target is anchored anywhere but its
// own directory: Unix or Windows roots, drive letters and UNC paths.
func rootedLink(linkname string) bool {
	return filepath.IsAbs(linkname) || strings.HasPrefix(linkname, "/") || strings.HasPrefix(linkname, `\`) ||
		filepath.VolumeName(linkname) != "" || strings.Contains(linkname, ":")
}

func extractZip(archive, dst string) error {
	zr, err := zip.OpenReader(archive)
	if err != nil {
		return err
	}
	defer zr.Close()

	var total int64

	for _, zf := range zr.File {
		target, err := SafeJoin(dst, zf.Name)
		if err != nil {
			return err
		}

		if zf.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o750); err != nil {
				return err
			}

			continue
		}

		if zf.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlink %q in zip", ErrUnsafeArchive, zf.Name)
		}

		size := int64(zf.UncompressedSize64) //nolint:gosec // checked against max below
		if size < 0 || size > maxFileBytes {
			return fmt.Errorf("%w: %q too large", ErrUnsafeArchive, zf.Name)
		}

		if total += size; total > maxArchiveBytes {
			return fmt.Errorf("%w: archive too large", ErrUnsafeArchive)
		}

		rc, err := zf.Open()
		if err != nil {
			return err
		}

		err = writeFile(target, rc, zf.Mode())

		_ = rc.Close()

		if err != nil {
			return err
		}
	}

	return nil
}

func writeFile(target string, r io.Reader, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
		return err
	}

	f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_EXCL, mode.Perm()|0o600) //nolint:gosec // target validated by SafeJoin
	if err != nil {
		return err
	}

	// Bound the copy to defend against decompression bombs that lie about size.
	n, err := io.Copy(f, io.LimitReader(r, maxFileBytes+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}

	if err == nil && n > maxFileBytes {
		err = fmt.Errorf("%w: file exceeds size limit", ErrUnsafeArchive)
	}

	return err
}
