package rpc

import (
	"crypto/x509"
	"encoding/pem"
	"errors"
)

func parseLeaf(certPEM []byte) (*x509.Certificate, error) {
	blk, _ := pem.Decode(certPEM)
	if blk == nil || blk.Type != "CERTIFICATE" {
		return nil, errors.New("controller returned an invalid certificate")
	}

	return x509.ParseCertificate(blk.Bytes)
}
