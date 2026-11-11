// Package enrollment implements agent enrollment for distributed Baremetal:
// a small local certificate authority, one-time enrollment tokens, and the
// client-side PKI storage used by agents. Trust is established by pinning the
// controller's CA (carried inside the enrollment token), never by trusting the
// first certificate seen.
package enrollment

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ServerName is the fixed TLS server name agents verify. The controller's
// certificate always carries it as a SAN, so agents authenticate the
// controller by the pinned CA rather than by whatever address they dialed.
const ServerName = "baremetal-controller"

const (
	caValidity     = 10 * 365 * 24 * time.Hour
	serverValidity = 365 * 24 * time.Hour
	clientValidity = 365 * 24 * time.Hour
	renewBefore    = 30 * 24 * time.Hour
)

// Clock abstracts time for tests.
type Clock func() time.Time

// CA is the controller's certificate authority.
type CA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
	now  Clock

	mu         sync.Mutex
	serverCert *tls.Certificate
	serverLeaf *x509.Certificate
	hosts      []string
}

func newKey() (*ecdsa.PrivateKey, error) { return ecdsa.GenerateKey(elliptic.P256(), rand.Reader) }

func serial() (*big.Int, error) {
	return rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 126))
}

// Fingerprint returns the lowercase hex SHA-256 of a DER certificate.
func Fingerprint(der []byte) string {
	h := sha256.Sum256(der)

	return hex.EncodeToString(h[:])
}

// LoadOrCreateCA loads the CA stored in dir, creating it on first use. The
// private key is written with 0600 permissions in a 0700 directory. now may be
// nil (uses time.Now).
func LoadOrCreateCA(dir string, now Clock) (*CA, error) {
	if now == nil {
		now = time.Now
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create CA dir: %w", err)
	}

	certPath, keyPath := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "ca-key.pem")

	if ca, err := loadCA(certPath, keyPath, now); err == nil {
		return ca, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	key, err := newKey()
	if err != nil {
		return nil, err
	}

	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}

	// O_EXCL makes concurrent creators (controller and `nodes invite`) race
	// safely: the loser waits for the winner's certificate and loads it.
	f, err := os.OpenFile(keyPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // operator-chosen data dir
	if errors.Is(err, os.ErrExist) {
		return waitForCA(certPath, keyPath, now)
	}

	if err != nil {
		return nil, err
	}

	if err := pem.Encode(f, &pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}); err != nil {
		_ = f.Close()

		return nil, err
	}

	if err := f.Close(); err != nil {
		return nil, err
	}

	sn, err := serial()
	if err != nil {
		return nil, err
	}

	t := now()
	tmpl := &x509.Certificate{
		SerialNumber: sn, Subject: pkix.Name{CommonName: "Baremetal controller CA", Organization: []string{"Baremetal"}},
		NotBefore: t.Add(-5 * time.Minute), NotAfter: t.Add(caValidity),
		IsCA: true, BasicConstraintsValid: true, MaxPathLenZero: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}

	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})

	tmp := certPath + ".tmp"
	if err := os.WriteFile(tmp, pemBytes, 0o644); err != nil { //nolint:gosec // CA certificate is public
		return nil, err
	}

	if err := os.Rename(tmp, certPath); err != nil {
		return nil, err
	}

	return loadCA(certPath, keyPath, now)
}

func waitForCA(certPath, keyPath string, now Clock) (*CA, error) {
	deadline := time.Now().Add(5 * time.Second)

	for {
		ca, err := loadCA(certPath, keyPath, now)
		if err == nil {
			return ca, nil
		}

		if time.Now().After(deadline) {
			return nil, fmt.Errorf("waiting for CA created by another process: %w", err)
		}

		time.Sleep(25 * time.Millisecond)
	}
}

func loadCA(certPath, keyPath string, now Clock) (*CA, error) {
	certPEM, err := os.ReadFile(certPath) //nolint:gosec // operator-chosen data dir
	if err != nil {
		return nil, err
	}

	keyPEM, err := os.ReadFile(keyPath) //nolint:gosec // operator-chosen data dir
	if err != nil {
		return nil, err
	}

	cert, err := parseCertPEM(certPEM)
	if err != nil {
		return nil, fmt.Errorf("parse CA certificate: %w", err)
	}

	blk, _ := pem.Decode(keyPEM)
	if blk == nil {
		return nil, errors.New("CA key is not PEM")
	}

	k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse CA key: %w", err)
	}

	key, ok := k.(*ecdsa.PrivateKey)
	if !ok {
		return nil, errors.New("CA key is not ECDSA")
	}

	return &CA{cert: cert, key: key, pem: certPEM, now: now}, nil
}

func parseCertPEM(b []byte) (*x509.Certificate, error) {
	blk, _ := pem.Decode(b)
	if blk == nil || blk.Type != "CERTIFICATE" {
		return nil, errors.New("not a PEM certificate")
	}

	return x509.ParseCertificate(blk.Bytes)
}

// PEM returns the CA certificate (public).
func (c *CA) PEM() []byte { return c.pem }

// Fingerprint returns the CA certificate's SHA-256 fingerprint.
func (c *CA) Fingerprint() string { return Fingerprint(c.cert.Raw) }

// Pool returns a cert pool containing only this CA.
func (c *CA) Pool() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(c.cert)

	return p
}

// SignClient signs a client certificate for nodeID from a certificate request.
// It verifies the request's self-signature and only accepts ECDSA keys.
func (c *CA) SignClient(csrDER []byte, nodeID string) (certPEM []byte, fingerprint string, err error) {
	if len(csrDER) == 0 || len(csrDER) > 8192 {
		return nil, "", errors.New("invalid certificate request size")
	}

	csr, err := x509.ParseCertificateRequest(csrDER)
	if err != nil {
		return nil, "", fmt.Errorf("parse certificate request: %w", err)
	}

	if err := csr.CheckSignature(); err != nil {
		return nil, "", fmt.Errorf("certificate request signature: %w", err)
	}

	pub, ok := csr.PublicKey.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return nil, "", errors.New("certificate request must use an ECDSA P-256 key")
	}

	sn, err := serial()
	if err != nil {
		return nil, "", err
	}

	t := c.now()
	tmpl := &x509.Certificate{
		SerialNumber: sn, Subject: pkix.Name{CommonName: nodeID, Organization: []string{"Baremetal agent"}},
		NotBefore: t.Add(-5 * time.Minute), NotAfter: t.Add(clientValidity),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.cert, pub, c.key)
	if err != nil {
		return nil, "", err
	}

	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), Fingerprint(der), nil
}

// ServerTLSConfig returns the controller's TLS configuration. Client
// certificates are verified when presented (so unauthenticated enrollment
// calls can reach the server) and handlers must require a verified chain for
// everything else. The server certificate is reissued before it expires.
func (c *CA) ServerTLSConfig(hosts []string) *tls.Config {
	c.mu.Lock()
	c.hosts = append([]string(nil), hosts...)
	c.mu.Unlock()

	return &tls.Config{
		MinVersion: tls.VersionTLS13, ClientAuth: tls.VerifyClientCertIfGiven, ClientCAs: c.Pool(),
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return c.currentServerCert() },
	}
}

func (c *CA) currentServerCert() (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.serverCert != nil && c.now().Add(renewBefore).Before(c.serverLeaf.NotAfter) {
		return c.serverCert, nil
	}

	key, err := newKey()
	if err != nil {
		return nil, err
	}

	sn, err := serial()
	if err != nil {
		return nil, err
	}

	t := c.now()
	tmpl := &x509.Certificate{
		SerialNumber: sn, Subject: pkix.Name{CommonName: ServerName}, NotBefore: t.Add(-5 * time.Minute), NotAfter: t.Add(serverValidity),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true, DNSNames: []string{ServerName, "localhost"}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
	}

	for _, h := range c.hosts {
		if ip := net.ParseIP(h); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else if h != "" {
			tmpl.DNSNames = append(tmpl.DNSNames, h)
		}
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.cert, &key.PublicKey, c.key)
	if err != nil {
		return nil, err
	}

	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}

	c.serverCert = &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
	c.serverLeaf = leaf

	return c.serverCert, nil
}

// ClientTLSConfig builds an agent-side TLS config that trusts only caPool.
// cert may be nil for the unauthenticated enrollment call.
func ClientTLSConfig(caPool *x509.CertPool, cert *tls.Certificate) *tls.Config {
	cfg := &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: caPool, ServerName: ServerName}
	if cert != nil {
		cfg.Certificates = []tls.Certificate{*cert}
	}

	return cfg
}
