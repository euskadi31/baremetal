package storage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/euskadi31/baremetal/internal/resources"
)

// Node is a persisted node registration.
type Node struct {
	ID         string
	Name       string
	OS, Arch   string
	Executors  []string
	Labels     map[string]string
	Capacity   resources.Spec
	MaxRunners int
	Draining   bool
	CertFP     string // SHA-256 fingerprint of the node's client certificate
	EnrolledAt time.Time
	LastSeen   time.Time
}

// PutNode upserts a node registration (enrollment time is preserved on update).
// The draining flag is only written on insert: afterwards SetDraining owns it,
// so a reconnect or a re-enrollment never undoes an operator's drain.
func (s *Store) PutNode(ctx context.Context, n Node) error {
	ex, _ := json.Marshal(n.Executors)
	lb, _ := json.Marshal(n.Labels)
	cp, _ := json.Marshal(n.Capacity)

	_, err := s.db.ExecContext(ctx, `INSERT INTO nodes(id,name,os,arch,executors,labels,capacity,max_runners,draining,cert_fp,enrolled_at,last_seen)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET name=excluded.name,os=excluded.os,arch=excluded.arch,executors=excluded.executors,
		labels=excluded.labels,capacity=excluded.capacity,max_runners=excluded.max_runners,
		cert_fp=CASE WHEN excluded.cert_fp='' THEN nodes.cert_fp ELSE excluded.cert_fp END,last_seen=excluded.last_seen`,
		n.ID, n.Name, n.OS, n.Arch, string(ex), string(lb), string(cp), n.MaxRunners, boolInt(n.Draining), n.CertFP, ts(n.EnrolledAt), ts(n.LastSeen))

	return err
}

func scanNode(sc interface{ Scan(...any) error }) (Node, error) {
	var (
		n                Node
		ex, lb, cp       string
		drain            int
		enrolled, lastSe int64
	)

	if err := sc.Scan(&n.ID, &n.Name, &n.OS, &n.Arch, &ex, &lb, &cp, &n.MaxRunners, &drain, &n.CertFP, &enrolled, &lastSe); err != nil {
		return Node{}, err
	}

	_ = json.Unmarshal([]byte(ex), &n.Executors)
	_ = json.Unmarshal([]byte(lb), &n.Labels)
	_ = json.Unmarshal([]byte(cp), &n.Capacity)
	n.Draining, n.EnrolledAt, n.LastSeen = drain == 1, fromTS(enrolled), fromTS(lastSe)

	return n, nil
}

const nodeCols = `id,name,os,arch,executors,labels,capacity,max_runners,draining,cert_fp,enrolled_at,last_seen`

// GetNode fetches by ID or ErrNotFound.
func (s *Store) GetNode(ctx context.Context, id string) (Node, error) {
	n, err := scanNode(s.db.QueryRowContext(ctx, `SELECT `+nodeCols+` FROM nodes WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Node{}, ErrNotFound
	}

	return n, err
}

// ListNodes returns all nodes ordered by name.
func (s *Store) ListNodes(ctx context.Context) ([]Node, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+nodeCols+` FROM nodes ORDER BY name,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Node

	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}

		out = append(out, n)
	}

	return out, rows.Err()
}

// SetDraining flips a node's draining flag.
func (s *Store) SetDraining(ctx context.Context, id string, v bool) error {
	res, err := s.db.ExecContext(ctx, `UPDATE nodes SET draining=? WHERE id=?`, boolInt(v), id)
	if err != nil {
		return err
	}

	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}

	return nil
}

// ---- enrollment tokens ----

// Token errors.
var (
	ErrTokenInvalid = errors.New("enrollment token is invalid")
	ErrTokenExpired = errors.New("enrollment token has expired")
	ErrTokenUsed    = errors.New("enrollment token was already used")
	ErrTokenRevoked = errors.New("enrollment token was revoked")
)

// HashToken returns the storage key for a token secret. Only the hash is ever
// stored, so a database leak does not reveal usable tokens.
func HashToken(secret string) string {
	h := sha256.Sum256([]byte(secret))

	return hex.EncodeToString(h[:])
}

// CreateToken stores a token hash with an expiry.
func (s *Store) CreateToken(ctx context.Context, hash string, now, expires time.Time, nodeHint string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO enrollment_tokens(hash,expires_at,created_at,node_hint) VALUES(?,?,?,?)`, hash, ts(expires), ts(now), nodeHint)

	return err
}

// ConsumeToken atomically marks a token used if it is valid at now. The
// single UPDATE statement guarantees a token can be redeemed at most once even
// under concurrent attempts.
func (s *Store) ConsumeToken(ctx context.Context, hash string, now time.Time) error {
	res, err := s.db.ExecContext(ctx, `UPDATE enrollment_tokens SET used_at=? WHERE hash=? AND used_at=0 AND revoked=0 AND expires_at>?`, ts(now), hash, ts(now))
	if err != nil {
		return err
	}

	if n, _ := res.RowsAffected(); n == 1 {
		return nil
	}

	// Work out why, for an actionable error.
	var expires, used int64

	var revoked int

	err = s.db.QueryRowContext(ctx, `SELECT expires_at,used_at,revoked FROM enrollment_tokens WHERE hash=?`, hash).Scan(&expires, &used, &revoked)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ErrTokenInvalid
	case err != nil:
		return err
	case revoked == 1:
		return ErrTokenRevoked
	case used != 0:
		return ErrTokenUsed
	default:
		return fmt.Errorf("%w (expired %s)", ErrTokenExpired, fromTS(expires).Format(time.RFC3339))
	}
}

// RevokeToken revokes an unused token.
func (s *Store) RevokeToken(ctx context.Context, hash string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE enrollment_tokens SET revoked=1 WHERE hash=?`, hash)
	if err != nil {
		return err
	}

	if n, _ := res.RowsAffected(); n == 0 {
		return ErrTokenInvalid
	}

	return nil
}
