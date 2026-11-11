package enrollment

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/euskadi31/baremetal/internal/storage"
)

const (
	tokenPrefix  = "bm1."
	maxTokenSize = 16 << 10
	secretBytes  = 32
	// MaxTTL is the longest an enrollment token may live.
	MaxTTL = 7 * 24 * time.Hour
	// DefaultTTL is the default token lifetime.
	DefaultTTL = time.Hour
)

// Token errors.
var (
	ErrTokenFormat = errors.New("malformed enrollment token")
	ErrExpired     = errors.New("enrollment token has expired")
	ErrTamperedCA  = errors.New("enrollment token CA does not match its fingerprint")
)

// Token is the decoded content of an enrollment token. It is a bearer
// credential: treat the encoded form like a password. It binds the secret to a
// specific controller (address and CA) so it cannot be replayed elsewhere.
type Token struct {
	Version     int    `json:"v"`
	Addr        string `json:"a"` // controller host:port agents dial
	Secret      string `json:"s"`
	CAPEM       string `json:"c"`
	Fingerprint string `json:"f"` // SHA-256 of the CA certificate (hex)
	Expires     int64  `json:"e"` // unix seconds
	Hint        string `json:"h,omitempty"`
}

// String implements fmt.Stringer and deliberately redacts: tokens must never
// reach logs by accident. Use Encode to obtain the secret form.
func (t Token) String() string { return "[REDACTED enrollment token]" }

// GoString redacts for %#v.
func (t Token) GoString() string { return t.String() }

// Encode renders the token for the user.
func (t Token) Encode() string {
	// The secret is the point of this token: it is shown to the operator exactly once.
	b, _ := json.Marshal(t) //nolint:gosec // G117: intentional, fixed struct that cannot fail

	return tokenPrefix + base64.RawURLEncoding.EncodeToString(b)
}

// ExpiresAt returns the expiry time.
func (t Token) ExpiresAt() time.Time { return time.Unix(t.Expires, 0) }

// CAPool returns the pinned CA as a pool.
func (t Token) CAPool() *x509.CertPool {
	p := x509.NewCertPool()
	p.AppendCertsFromPEM([]byte(t.CAPEM))

	return p
}

// ParseToken decodes and validates an enrollment token's structure and CA
// binding. It does not check expiry against the clock (see Expired) or
// contact the controller.
func ParseToken(s string) (Token, error) {
	s = strings.TrimSpace(s)
	if len(s) > maxTokenSize || !strings.HasPrefix(s, tokenPrefix) {
		return Token{}, ErrTokenFormat
	}

	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(s, tokenPrefix))
	if err != nil {
		return Token{}, fmt.Errorf("%w: %w", ErrTokenFormat, err)
	}

	var t Token
	if err := json.Unmarshal(raw, &t); err != nil {
		return Token{}, fmt.Errorf("%w: %w", ErrTokenFormat, err)
	}

	if t.Version != 1 {
		return Token{}, fmt.Errorf("%w: unsupported version %d", ErrTokenFormat, t.Version)
	}

	if _, _, err := net.SplitHostPort(t.Addr); err != nil {
		return Token{}, fmt.Errorf("%w: bad controller address", ErrTokenFormat)
	}

	if len(t.Secret) < 32 || len(t.Secret) > 256 {
		return Token{}, fmt.Errorf("%w: bad secret", ErrTokenFormat)
	}

	if t.Expires <= 0 {
		return Token{}, fmt.Errorf("%w: missing expiry", ErrTokenFormat)
	}

	cert, err := parseCertPEM([]byte(t.CAPEM))
	if err != nil || !cert.IsCA {
		return Token{}, fmt.Errorf("%w: bad CA certificate", ErrTokenFormat)
	}

	if Fingerprint(cert.Raw) != t.Fingerprint {
		return Token{}, ErrTamperedCA
	}

	return t, nil
}

// Expired reports whether the token is expired at now.
func (t Token) Expired(now time.Time) bool { return !now.Before(t.ExpiresAt()) }

// TokenStore is the persistence the issuer needs.
type TokenStore interface {
	CreateToken(ctx context.Context, hash string, now, expires time.Time, nodeHint string) error
	ConsumeToken(ctx context.Context, hash string, now time.Time) error
	RevokeToken(ctx context.Context, hash string) error
}

// NewToken creates and stores a one-time enrollment token for the controller
// reachable at addr. Only a hash of the secret is stored.
func NewToken(ctx context.Context, store TokenStore, ca *CA, addr string, ttl time.Duration, hint string) (Token, error) {
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return Token{}, fmt.Errorf("controller address %q must be host:port: %w", addr, err)
	}

	if ttl <= 0 || ttl > MaxTTL {
		return Token{}, fmt.Errorf("token lifetime must be between 1s and %s", MaxTTL)
	}

	b := make([]byte, secretBytes)
	if _, err := rand.Read(b); err != nil {
		return Token{}, err
	}

	now := ca.now()
	t := Token{
		Version: 1, Addr: addr, Secret: base64.RawURLEncoding.EncodeToString(b), CAPEM: string(ca.PEM()),
		Fingerprint: ca.Fingerprint(), Expires: now.Add(ttl).Unix(), Hint: hint,
	}

	if err := store.CreateToken(ctx, storage.HashToken(t.Secret), now, time.Unix(t.Expires, 0), hint); err != nil {
		return Token{}, fmt.Errorf("store token: %w", err)
	}

	return t, nil
}

// Revoke invalidates an unused token given its encoded form.
func Revoke(ctx context.Context, store TokenStore, encoded string) error {
	t, err := ParseToken(encoded)
	if err != nil {
		return err
	}

	return store.RevokeToken(ctx, storage.HashToken(t.Secret))
}
