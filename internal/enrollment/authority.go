package enrollment

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/euskadi31/baremetal/internal/executor"
	"github.com/euskadi31/baremetal/internal/storage"
)

// Errors returned by Authority.Enroll.
var (
	ErrWrongController = errors.New("enrollment token was issued for a different controller")
	ErrInvalidRequest  = errors.New("invalid enrollment request")
)

// NodeStore is the node persistence the authority needs.
type NodeStore interface {
	ListNodes(ctx context.Context) ([]storage.Node, error)
	PutNode(ctx context.Context, n storage.Node) error
}

// Store combines token and node persistence (satisfied by *storage.Store).
type Store interface {
	TokenStore
	NodeStore
}

// Authority redeems enrollment tokens and issues agent identities.
type Authority struct {
	CA    *CA
	Store Store
	Now   Clock
}

// Result is a successful enrollment.
type Result struct {
	NodeID      string
	ClientCert  []byte // PEM
	CAPEM       []byte
	Fingerprint string // of the issued client certificate
}

// Enroll validates a one-time token and issues a client certificate for the
// node. The token is consumed atomically before anything is issued, so a token
// can never produce two identities. Re-enrolling an existing node name (with a
// fresh token issued by the operator) reuses its node ID and replaces its
// certificate fingerprint, which revokes the old certificate.
func (a *Authority) Enroll(ctx context.Context, secret, controllerFP, nodeName string, csrDER []byte) (Result, error) {
	now := time.Now
	if a.Now != nil {
		now = a.Now
	}

	if len(secret) == 0 || len(secret) > 256 {
		return Result{}, fmt.Errorf("%w: missing token", ErrInvalidRequest)
	}

	if subtle.ConstantTimeCompare([]byte(controllerFP), []byte(a.CA.Fingerprint())) != 1 {
		// Checked before consuming: a token presented to the wrong controller
		// must not be burned (and cannot be valid here anyway).
		return Result{}, ErrWrongController
	}

	base := sanitizeName(nodeName)
	if base == "" {
		return Result{}, fmt.Errorf("%w: node name %q has no usable characters", ErrInvalidRequest, nodeName)
	}

	// Validate the CSR before burning the token so a client bug does not waste it.
	if _, _, err := a.CA.SignClient(csrDER, base); err != nil {
		return Result{}, fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}

	if err := a.Store.ConsumeToken(ctx, storage.HashToken(secret), now()); err != nil {
		return Result{}, mapTokenError(err)
	}

	id, err := a.nodeID(ctx, nodeName, base)
	if err != nil {
		return Result{}, err
	}

	certPEM, fp, err := a.CA.SignClient(csrDER, id)
	if err != nil {
		return Result{}, err
	}

	if err := a.Store.PutNode(ctx, storage.Node{ID: id, Name: nodeName, CertFP: fp, EnrolledAt: now(), LastSeen: now()}); err != nil {
		return Result{}, fmt.Errorf("register node: %w", err)
	}

	return Result{NodeID: id, ClientCert: certPEM, CAPEM: a.CA.PEM(), Fingerprint: fp}, nil
}

func mapTokenError(err error) error {
	switch {
	case errors.Is(err, storage.ErrTokenExpired):
		return fmt.Errorf("%w", ErrExpired)
	case errors.Is(err, storage.ErrTokenUsed), errors.Is(err, storage.ErrTokenRevoked), errors.Is(err, storage.ErrTokenInvalid):
		return err
	}

	return err
}

func (a *Authority) nodeID(ctx context.Context, name, base string) (string, error) {
	nodes, err := a.Store.ListNodes(ctx)
	if err != nil {
		return "", err
	}

	taken := map[string]bool{}

	for _, n := range nodes {
		if n.Name == name {
			return n.ID, nil // re-enrollment of the same node
		}

		taken[n.ID] = true
	}

	id := base
	for taken[id] {
		b := make([]byte, 3)
		_, _ = rand.Read(b)
		id = base + "-" + hex.EncodeToString(b)
	}

	if !executor.ValidID(id) {
		return "", fmt.Errorf("%w: derived node id %q is invalid", ErrInvalidRequest, id)
	}

	return id, nil
}

// sanitizeName maps a host name to a node ID: letters, digits, '-', '_' and
// '.', at most 48 characters, starting with an alphanumeric.
func sanitizeName(name string) string {
	var b strings.Builder

	for _, r := range strings.TrimSpace(name) {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}

		if b.Len() >= 48 {
			break
		}
	}

	return strings.TrimLeft(b.String(), "-_.")
}
