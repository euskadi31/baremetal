package enrollment

import (
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// PKI is an agent's identity material stored under <data_dir>/pki/agent.
type PKI struct {
	NodeID        string
	Cert          tls.Certificate
	CAPool        *x509.CertPool
	CAFingerprint string
}

// Paths within the agent PKI directory.
const (
	fileCA     = "ca.pem"
	fileCert   = "client.pem"
	fileKey    = "client-key.pem"
	fileNodeID = "node-id"
)

// ErrAlreadyEnrolled is returned when identity material already exists.
var ErrAlreadyEnrolled = errors.New("this machine already has an enrolled agent identity")

// Enrolled reports whether dir holds an identity.
func Enrolled(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, fileCert))

	return err == nil
}

// GenerateCSR creates a new key pair and a certificate request for it.
func GenerateCSR(nodeName string) (key *ecdsa.PrivateKey, csrDER []byte, err error) {
	key, err = newKey()
	if err != nil {
		return nil, nil, err
	}

	csrDER, err = x509.CreateCertificateRequest(nil, &x509.CertificateRequest{Subject: pkix.Name{CommonName: sanitizeName(nodeName)}}, key)
	if err != nil {
		return nil, nil, err
	}

	return key, csrDER, nil
}

// SavePKI writes the identity with 0600 files in a 0700 directory. It refuses
// to overwrite an existing identity unless overwrite is set.
func SavePKI(dir string, key *ecdsa.PrivateKey, nodeID string, certPEM, caPEM []byte, overwrite bool) error {
	if !overwrite && Enrolled(dir) {
		return ErrAlreadyEnrolled
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return err
	}

	files := []struct {
		name string
		data []byte
	}{
		{fileCA, caPEM},
		{fileKey, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})},
		{fileCert, certPEM},
		{fileNodeID, []byte(nodeID + "\n")},
	}

	for _, f := range files {
		if err := writePrivate(filepath.Join(dir, f.name), f.data); err != nil {
			return err
		}
	}

	return nil
}

func writePrivate(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}

	return os.Rename(tmp, path)
}

// LoadPKI loads an enrolled identity from dir.
func LoadPKI(dir string) (*PKI, error) {
	read := func(n string) ([]byte, error) {
		b, err := os.ReadFile(filepath.Join(dir, n)) //nolint:gosec // operator-chosen data dir
		if err != nil {
			return nil, fmt.Errorf("agent is not enrolled (missing %s): run `baremetal join`: %w", n, err)
		}

		return b, nil
	}

	caPEM, err := read(fileCA)
	if err != nil {
		return nil, err
	}

	certPEM, err := read(fileCert)
	if err != nil {
		return nil, err
	}

	keyPEM, err := read(fileKey)
	if err != nil {
		return nil, err
	}

	id, err := read(fileNodeID)
	if err != nil {
		return nil, err
	}

	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("load client certificate: %w", err)
	}

	caCert, err := parseCertPEM(caPEM)
	if err != nil {
		return nil, fmt.Errorf("load CA certificate: %w", err)
	}

	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	return &PKI{NodeID: strings.TrimSpace(string(id)), Cert: pair, CAPool: pool, CAFingerprint: Fingerprint(caCert.Raw)}, nil
}

// CertFingerprint returns the fingerprint of the client certificate.
func (p *PKI) CertFingerprint() string { return Fingerprint(p.Cert.Certificate[0]) }
