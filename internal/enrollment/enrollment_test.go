package enrollment

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/euskadi31/baremetal/internal/storage"
)

var t0 = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type fixture struct {
	ca    *CA
	store *storage.Store
	clk   *clock
	auth  *Authority
}

func newFixture(t *testing.T) *fixture {
	t.Helper()

	clk := &clock{t: t0}

	ca, err := LoadOrCreateCA(filepath.Join(t.TempDir(), "ca"), clk.Now)
	if err != nil {
		t.Fatal(err)
	}

	st, err := storage.Open(context.Background(), filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = st.Close() })

	return &fixture{ca: ca, store: st, clk: clk, auth: &Authority{CA: ca, Store: st, Now: clk.Now}}
}

func (f *fixture) token(t *testing.T, ttl time.Duration) Token {
	t.Helper()

	tok, err := NewToken(context.Background(), f.store, f.ca, "10.0.0.5:7443", ttl, "mac")
	if err != nil {
		t.Fatal(err)
	}

	return tok
}

func csr(t *testing.T, name string) []byte {
	t.Helper()

	_, der, err := GenerateCSR(name)
	if err != nil {
		t.Fatal(err)
	}

	return der
}

func TestCAPersistsAndHasPrivatePerms(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "pki", "controller")

	a, err := LoadOrCreateCA(dir, nil)
	if err != nil {
		t.Fatal(err)
	}

	b, err := LoadOrCreateCA(dir, nil)
	if err != nil || a.Fingerprint() != b.Fingerprint() {
		t.Fatalf("CA must be stable across restarts: %v", err)
	}

	if runtime.GOOS != "windows" {
		fi, _ := os.Stat(filepath.Join(dir, "ca-key.pem"))
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("CA key mode %v", fi.Mode().Perm())
		}

		di, _ := os.Stat(dir)
		if di.Mode().Perm() != 0o700 {
			t.Fatalf("CA dir mode %v", di.Mode().Perm())
		}
	}

	// A corrupt CA is an error, never silently regenerated (that would orphan all agents).
	if err := os.WriteFile(filepath.Join(dir, "ca.pem"), []byte("junk"), 0o644); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}

	if _, err := LoadOrCreateCA(dir, nil); err == nil {
		t.Fatal("corrupt CA must fail loudly")
	}
}

func TestConcurrentCACreation(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "ca")

	var wg sync.WaitGroup

	fps := make([]string, 8)

	for i := range fps {
		wg.Add(1)

		go func() {
			defer wg.Done()

			ca, err := LoadOrCreateCA(dir, nil)
			if err != nil {
				t.Error(err)

				return
			}

			fps[i] = ca.Fingerprint()
		}()
	}

	wg.Wait()

	for _, fp := range fps[1:] {
		if fp != fps[0] {
			t.Fatalf("racing creators ended up with different CAs: %v", fps)
		}
	}
}

func TestServerCertSANsAndRenewal(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	cfg := f.ca.ServerTLSConfig([]string{"192.168.1.10", "ctl.lan", ""})

	c1, err := cfg.GetCertificate(nil)
	if err != nil {
		t.Fatal(err)
	}

	leaf := c1.Leaf
	for _, name := range []string{ServerName, "localhost", "ctl.lan"} {
		if err := leaf.VerifyHostname(name); err != nil {
			t.Errorf("missing SAN %s: %v", name, err)
		}
	}

	if err := leaf.VerifyHostname("192.168.1.10"); err != nil {
		t.Errorf("missing IP SAN: %v", err)
	}

	if _, err := leaf.Verify(x509.VerifyOptions{Roots: f.ca.Pool(), CurrentTime: f.clk.Now(), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
		t.Fatal(err)
	}

	// Cached until close to expiry, then reissued automatically.
	if c2, _ := cfg.GetCertificate(nil); c2 != c1 {
		t.Fatal("server cert should be cached")
	}

	f.clk.Advance(serverValidity - 10*24*time.Hour)

	c3, _ := cfg.GetCertificate(nil)
	if c3 == c1 || !c3.Leaf.NotAfter.After(c1.Leaf.NotAfter) {
		t.Fatal("server cert should be renewed before expiry")
	}
}

func TestTokenRoundTripAndRedaction(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	tok := f.token(t, time.Hour) //nolint:contextcheck // test helper builds its own context

	enc := tok.Encode()
	if !strings.HasPrefix(enc, "bm1.") {
		t.Fatal(enc)
	}

	got, err := ParseToken("  " + enc + "\n")
	if err != nil || got.Secret != tok.Secret || got.Addr != "10.0.0.5:7443" || got.Hint != "mac" || got.Fingerprint != f.ca.Fingerprint() {
		t.Fatalf("%+v %v", got, err)
	}

	if got.Expired(t0) || !got.Expired(t0.Add(2*time.Hour)) {
		t.Fatal("expiry check wrong")
	}

	for _, s := range []string{tok.String(), got.String(), strings.TrimSpace(sprint("%v|%+v|%#v|%s|", tok))} {
		if strings.Contains(s, tok.Secret) || strings.Contains(s, "bm1.") {
			t.Fatalf("token leaked through formatting: %s", s)
		}
	}

	// Only a hash is stored.
	if err := f.store.RevokeToken(context.Background(), tok.Secret); !errors.Is(err, storage.ErrTokenInvalid) {
		t.Fatalf("plaintext secret must not be a storage key: %v", err)
	}

	if got := f.pool(t); got == nil {
		t.Fatal()
	}

	if _, err := NewToken(context.Background(), f.store, f.ca, "no-port", time.Hour, ""); err == nil {
		t.Fatal("bad address must be rejected")
	}

	for _, ttl := range []time.Duration{0, -time.Second, MaxTTL + time.Second} {
		if _, err := NewToken(context.Background(), f.store, f.ca, "a:1", ttl, ""); err == nil {
			t.Fatalf("ttl %v must be rejected", ttl)
		}
	}
}

func (f *fixture) pool(t *testing.T) *x509.CertPool {
	t.Helper()

	return f.token(t, time.Hour).CAPool()
}

func sprint(format string, a ...any) string {
	var b strings.Builder

	for _, x := range a {
		b.WriteString(fmtOne(format, x))
	}

	return b.String()
}

func TestParseTokenRejects(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	good := f.token(t, time.Hour)

	other := newFixture(t)

	mutate := func(fn func(*Token)) string {
		x := good
		fn(&x)

		return x.Encode()
	}

	tests := []struct {
		name string
		in   string
		want error
	}{
		{"empty", "", ErrTokenFormat},
		{"no prefix", "abc", ErrTokenFormat},
		{"bad base64", "bm1.%%%", ErrTokenFormat},
		{"bad json", "bm1." + base64.RawURLEncoding.EncodeToString([]byte("{")), ErrTokenFormat},
		{"huge", "bm1." + strings.Repeat("A", maxTokenSize), ErrTokenFormat},
		{"version", mutate(func(x *Token) { x.Version = 2 }), ErrTokenFormat},
		{"addr", mutate(func(x *Token) { x.Addr = "nohost" }), ErrTokenFormat},
		{"short secret", mutate(func(x *Token) { x.Secret = "short" }), ErrTokenFormat},
		{"no expiry", mutate(func(x *Token) { x.Expires = 0 }), ErrTokenFormat},
		{"garbage CA", mutate(func(x *Token) { x.CAPEM = "nope" }), ErrTokenFormat},
		// An attacker substituting their own CA while keeping the original fingerprint.
		{"tampered CA", mutate(func(x *Token) { x.CAPEM = string(other.ca.PEM()) }), ErrTamperedCA},
		// ...or updating the fingerprint to match their CA is not possible without
		// the user noticing a different fingerprint, but structurally it parses.
	}

	for _, tt := range tests {
		if _, err := ParseToken(tt.in); !errors.Is(err, tt.want) {
			t.Errorf("%s: got %v want %v", tt.name, err, tt.want)
		}
	}

	// Leaf (non-CA) certificate as "CA" is rejected.
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: bigOne(), Subject: pkix.Name{CommonName: "leaf"}, NotBefore: t0, NotAfter: t0.Add(time.Hour)}

	der, _ := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	leafTok := good
	leafTok.CAPEM = string(pemCert(der))
	leafTok.Fingerprint = Fingerprint(der)

	if _, err := ParseToken(leafTok.Encode()); !errors.Is(err, ErrTokenFormat) {
		t.Fatalf("non-CA certificate must be rejected: %v", err)
	}
}

func TestEnrollSuccessAndSingleUse(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	ctx := context.Background()
	tok := f.token(t, time.Hour) //nolint:contextcheck // test helper builds its own context

	res, err := f.auth.Enroll(ctx, tok.Secret, f.ca.Fingerprint(), "Mac mini", csr(t, "Mac mini"))
	if err != nil {
		t.Fatal(err)
	}

	if res.NodeID != "Mac-mini" || len(res.ClientCert) == 0 || res.Fingerprint == "" {
		t.Fatalf("%+v", res)
	}

	// The certificate verifies against the CA as a client cert whose CN is the node ID.
	cert, _ := parseCertPEM(res.ClientCert)
	if _, err := cert.Verify(x509.VerifyOptions{Roots: f.ca.Pool(), CurrentTime: t0, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil || cert.Subject.CommonName != res.NodeID {
		t.Fatalf("%v %v", err, cert.Subject)
	}

	n, err := f.store.GetNode(ctx, res.NodeID)
	if err != nil || n.CertFP != res.Fingerprint || n.Name != "Mac mini" {
		t.Fatalf("node not registered with its cert fingerprint: %+v %v", n, err)
	}

	// Replay with the same token fails.
	if _, err := f.auth.Enroll(ctx, tok.Secret, f.ca.Fingerprint(), "Mac mini", csr(t, "x")); !errors.Is(err, storage.ErrTokenUsed) {
		t.Fatalf("replay: %v", err)
	}
}

func TestEnrollRejections(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	other := newFixture(t)
	ctx := context.Background()

	t.Run("expired", func(t *testing.T) {
		tok := f.token(t, time.Minute) //nolint:contextcheck // test helper builds its own context
		f.clk.Advance(time.Hour)

		if _, err := f.auth.Enroll(ctx, tok.Secret, f.ca.Fingerprint(), "a", csr(t, "a")); !errors.Is(err, ErrExpired) {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("revoked", func(t *testing.T) {
		tok := f.token(t, time.Hour) //nolint:contextcheck // test helper builds its own context
		if err := Revoke(ctx, f.store, tok.Encode()); err != nil {
			t.Fatal(err)
		}

		if _, err := f.auth.Enroll(ctx, tok.Secret, f.ca.Fingerprint(), "a", csr(t, "a")); !errors.Is(err, storage.ErrTokenRevoked) {
			t.Fatalf("got %v", err)
		}

		if err := Revoke(ctx, f.store, "garbage"); !errors.Is(err, ErrTokenFormat) {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("unknown token", func(t *testing.T) {
		if _, err := f.auth.Enroll(ctx, strings.Repeat("x", 40), f.ca.Fingerprint(), "a", csr(t, "a")); !errors.Is(err, storage.ErrTokenInvalid) {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("wrong controller does not burn the token", func(t *testing.T) {
		tok := f.token(t, time.Hour) //nolint:contextcheck // test helper builds its own context

		if _, err := other.auth.Enroll(ctx, tok.Secret, f.ca.Fingerprint(), "a", csr(t, "a")); !errors.Is(err, ErrWrongController) {
			t.Fatalf("token presented to another controller: %v", err)
		}

		if _, err := f.auth.Enroll(ctx, tok.Secret, other.ca.Fingerprint(), "a", csr(t, "a")); !errors.Is(err, ErrWrongController) {
			t.Fatalf("token with another controller's fingerprint: %v", err)
		}

		// Still usable at the intended controller.
		if _, err := f.auth.Enroll(ctx, tok.Secret, f.ca.Fingerprint(), "okay", csr(t, "okay")); err != nil {
			t.Fatalf("token was burned by a failed attempt: %v", err)
		}
	})

	t.Run("bad csr does not burn the token", func(t *testing.T) {
		tok := f.token(t, time.Hour) //nolint:contextcheck // test helper builds its own context

		rsaCSR := rsaCSR(t)
		for _, bad := range [][]byte{nil, []byte("junk"), rsaCSR, make([]byte, 9000)} {
			if _, err := f.auth.Enroll(ctx, tok.Secret, f.ca.Fingerprint(), "b", bad); !errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("bad csr accepted/misreported: %v", err)
			}
		}

		if _, err := f.auth.Enroll(ctx, tok.Secret, f.ca.Fingerprint(), "good-b", csr(t, "b")); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("bad names and secrets", func(t *testing.T) {
		tok := f.token(t, time.Hour) //nolint:contextcheck // test helper builds its own context

		for _, name := range []string{"", "   ", "---", "///"} {
			if _, err := f.auth.Enroll(ctx, tok.Secret, f.ca.Fingerprint(), name, csr(t, "x")); !errors.Is(err, ErrInvalidRequest) {
				t.Errorf("name %q: %v", name, err)
			}
		}

		for _, sec := range []string{"", strings.Repeat("s", 300)} {
			if _, err := f.auth.Enroll(ctx, sec, f.ca.Fingerprint(), "n", csr(t, "x")); !errors.Is(err, ErrInvalidRequest) {
				t.Errorf("secret len %d: %v", len(sec), err)
			}
		}
	})
}

func TestEnrollNodeIDsAndReenrollment(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	ctx := context.Background()

	enroll := func(name string) Result {
		t.Helper()

		res, err := f.auth.Enroll(ctx, f.token(t, time.Hour).Secret, f.ca.Fingerprint(), name, csr(t, name)) //nolint:contextcheck // test helper builds its own context
		if err != nil {
			t.Fatal(err)
		}

		return res
	}

	a := enroll("web 1") // sanitized to web-1
	b := enroll("web/1") // different name, same sanitized id → must not collide
	if a.NodeID == b.NodeID {
		t.Fatalf("ids collide: %s", a.NodeID)
	}

	// Re-enrolling the same machine name keeps its ID and replaces the fingerprint (revoking the old cert).
	a2 := enroll("web 1")
	if a2.NodeID != a.NodeID || a2.Fingerprint == a.Fingerprint {
		t.Fatalf("re-enrollment: %+v vs %+v", a2, a)
	}

	n, _ := f.store.GetNode(ctx, a.NodeID)
	if n.CertFP != a2.Fingerprint {
		t.Fatal("old certificate fingerprint was not replaced")
	}

	long := enroll(strings.Repeat("n", 200))
	if len(long.NodeID) > 48 {
		t.Fatalf("id too long: %d", len(long.NodeID))
	}
}

func TestEnrollConcurrentSingleUse(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	tok := f.token(t, time.Hour) //nolint:contextcheck // test helper builds its own context

	var wins atomic.Int32

	var wg sync.WaitGroup

	for i := range 20 {
		wg.Add(1)

		go func() {
			defer wg.Done()

			name := "racer-" + string(rune('a'+i))
			if _, err := f.auth.Enroll(context.Background(), tok.Secret, f.ca.Fingerprint(), name, csr(t, name)); err == nil {
				wins.Add(1)
			}
		}()
	}

	wg.Wait()

	if wins.Load() != 1 {
		t.Fatalf("token produced %d identities, want exactly 1", wins.Load())
	}

	nodes, _ := f.store.ListNodes(context.Background())
	if len(nodes) != 1 {
		t.Fatalf("%d nodes registered", len(nodes))
	}
}

func TestSignClientRequiresECDSAAndValidSignature(t *testing.T) {
	t.Parallel()

	f := newFixture(t)

	if _, _, err := f.ca.SignClient(rsaCSR(t), "n"); err == nil {
		t.Fatal("RSA CSR must be rejected")
	}

	// A CSR whose signature was tampered with.
	der := csr(t, "n")
	der[len(der)-1] ^= 0xff

	if _, _, err := f.ca.SignClient(der, "n"); err == nil {
		t.Fatal("tampered CSR must be rejected")
	}
}

func TestPKISaveLoadPermissionsAndNoOverwrite(t *testing.T) {
	t.Parallel()

	f := newFixture(t)
	dir := filepath.Join(t.TempDir(), "pki", "agent")

	key, der, _ := GenerateCSR("node-a")
	res, err := f.auth.Enroll(context.Background(), f.token(t, time.Hour).Secret, f.ca.Fingerprint(), "node-a", der)
	if err != nil {
		t.Fatal(err)
	}

	if Enrolled(dir) {
		t.Fatal("not enrolled yet")
	}

	if _, err := LoadPKI(dir); err == nil {
		t.Fatal("loading a missing identity must fail with guidance")
	}

	if err := SavePKI(dir, key, res.NodeID, res.ClientCert, res.CAPEM, false); err != nil {
		t.Fatal(err)
	}

	if err := SavePKI(dir, key, res.NodeID, res.ClientCert, res.CAPEM, false); !errors.Is(err, ErrAlreadyEnrolled) {
		t.Fatalf("got %v", err)
	}

	if err := SavePKI(dir, key, res.NodeID, res.ClientCert, res.CAPEM, true); err != nil {
		t.Fatalf("explicit overwrite: %v", err)
	}

	if runtime.GOOS != "windows" {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			fi, _ := e.Info()
			if fi.Mode().Perm() != 0o600 {
				t.Errorf("%s mode %v", e.Name(), fi.Mode().Perm())
			}
		}

		di, _ := os.Stat(dir)
		if di.Mode().Perm() != 0o700 {
			t.Errorf("dir mode %v", di.Mode().Perm())
		}
	}

	p, err := LoadPKI(dir)
	if err != nil || p.NodeID != res.NodeID || p.CertFingerprint() != res.Fingerprint || p.CAFingerprint != f.ca.Fingerprint() {
		t.Fatalf("%+v %v", p, err)
	}

	// The loaded identity makes a TLS client config that trusts only the pinned CA.
	cfg := ClientTLSConfig(p.CAPool, &p.Cert)
	if cfg.ServerName != ServerName || cfg.MinVersion != tls.VersionTLS13 || len(cfg.Certificates) != 1 {
		t.Fatalf("%+v", cfg)
	}

	// Corrupt key → clear error.
	_ = os.WriteFile(filepath.Join(dir, fileKey), []byte("x"), 0o600)

	if _, err := LoadPKI(dir); err == nil {
		t.Fatal("corrupt key must fail")
	}
}

func TestSanitizeName(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]string{"Mac mini": "Mac-mini", "  host.example.com ": "host.example.com", "-x": "x", "a/b\\c": "a-b-c", "": "", "日本": ""} {
		_ = want

		got := sanitizeName(in)
		if in == "日本" {
			if strings.Trim(got, "-") != "" && got != "--" {
				t.Errorf("%q → %q", in, got)
			}

			continue
		}

		if got != want {
			t.Errorf("%q → %q want %q", in, got, want)
		}
	}
}

func FuzzParseToken(f *testing.F) {
	fx := &fixture{}
	_ = fx

	good := func() string {
		clk := &clock{t: t0}
		dir, _ := os.MkdirTemp("", "bmfuzz")
		ca, _ := LoadOrCreateCA(dir, clk.Now)
		raw, _ := json.Marshal(Token{Version: 1, Addr: "h:1", Secret: strings.Repeat("s", 43), CAPEM: string(ca.PEM()), Fingerprint: ca.Fingerprint(), Expires: t0.Unix() + 60})

		return tokenPrefix + base64.RawURLEncoding.EncodeToString(raw)
	}()

	f.Add(good)
	f.Add("bm1.")
	f.Add("")
	f.Add("bm1.e30")

	f.Fuzz(func(t *testing.T, s string) {
		tok, err := ParseToken(s)
		if err != nil {
			return
		}

		// Anything accepted must be internally consistent and re-encodable.
		cert, perr := parseCertPEM([]byte(tok.CAPEM))
		if perr != nil || Fingerprint(cert.Raw) != tok.Fingerprint || tok.Secret == "" || tok.Addr == "" {
			t.Fatalf("accepted inconsistent token: %+v", tok)
		}

		if _, err := ParseToken(tok.Encode()); err != nil {
			t.Fatalf("re-encode failed: %v", err)
		}
	})
}
