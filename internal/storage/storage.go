// Package storage persists controller state in SQLite (pure-Go driver, no
// CGO). State survives restarts so the controller can reconcile deterministically:
// runner instances, resource reservations, scale sets, node registrations,
// provisioning attempts, lifecycle transitions and enrollment tokens.
package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite driver
)

// ErrNotFound is returned when a row does not exist.
var ErrNotFound = errors.New("not found")

// Store is the controller's persistent state.
type Store struct {
	db *sql.DB
}

// migrations are applied in order; the number of applied migrations is kept in
// PRAGMA user_version. Never edit an existing entry: append a new one.
var migrations = []string{
	`CREATE TABLE scale_sets (
		pool_id       TEXT PRIMARY KEY,
		scale_set_id  INTEGER NOT NULL,
		name          TEXT NOT NULL,
		labels        TEXT NOT NULL,
		github_url    TEXT NOT NULL,
		updated_at    INTEGER NOT NULL
	);
	CREATE TABLE nodes (
		id            TEXT PRIMARY KEY,
		name          TEXT NOT NULL,
		os            TEXT NOT NULL,
		arch          TEXT NOT NULL,
		executors     TEXT NOT NULL,
		labels        TEXT NOT NULL,
		capacity      TEXT NOT NULL,
		max_runners   INTEGER NOT NULL DEFAULT 0,
		draining      INTEGER NOT NULL DEFAULT 0,
		cert_fp       TEXT NOT NULL DEFAULT '',
		enrolled_at   INTEGER NOT NULL,
		last_seen     INTEGER NOT NULL DEFAULT 0
	);
	CREATE TABLE runners (
		id               TEXT PRIMARY KEY,
		pool_id          TEXT NOT NULL,
		node_id          TEXT NOT NULL,
		reservation_id   TEXT NOT NULL,
		attempt_id       TEXT NOT NULL,
		scale_set_id     INTEGER NOT NULL,
		runner_name      TEXT NOT NULL,
		github_runner_id INTEGER NOT NULL DEFAULT 0,
		state            TEXT NOT NULL,
		exec_outcome     TEXT NOT NULL DEFAULT '',
		exit_code        INTEGER,
		cleanup_outcome  TEXT NOT NULL DEFAULT '',
		error            TEXT NOT NULL DEFAULT '',
		created_at       INTEGER NOT NULL,
		updated_at       INTEGER NOT NULL,
		state_since      INTEGER NOT NULL
	);
	CREATE INDEX runners_state ON runners(state);
	CREATE INDEX runners_pool ON runners(pool_id);
	CREATE TABLE reservations (
		id         TEXT PRIMARY KEY,
		node_id    TEXT NOT NULL,
		owner      TEXT NOT NULL,
		pool_id    TEXT NOT NULL,
		spec       TEXT NOT NULL,
		state      TEXT NOT NULL,
		expires    INTEGER NOT NULL DEFAULT 0
	);
	CREATE TABLE attempts (
		id          TEXT PRIMARY KEY,
		runner_id   TEXT NOT NULL,
		pool_id     TEXT NOT NULL,
		node_id     TEXT NOT NULL,
		started_at  INTEGER NOT NULL,
		finished_at INTEGER NOT NULL DEFAULT 0,
		ok          INTEGER NOT NULL DEFAULT 0,
		error       TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX attempts_node ON attempts(pool_id, node_id, started_at);
	CREATE TABLE transitions (
		seq        INTEGER PRIMARY KEY AUTOINCREMENT,
		runner_id  TEXT NOT NULL,
		from_state TEXT NOT NULL,
		to_state   TEXT NOT NULL,
		at         INTEGER NOT NULL,
		note       TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX transitions_runner ON transitions(runner_id);
	CREATE TABLE enrollment_tokens (
		hash        TEXT PRIMARY KEY,
		expires_at  INTEGER NOT NULL,
		used_at     INTEGER NOT NULL DEFAULT 0,
		revoked     INTEGER NOT NULL DEFAULT 0,
		created_at  INTEGER NOT NULL,
		node_hint   TEXT NOT NULL DEFAULT ''
	);
	CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);`,
}

// Open opens (creating if needed) the database at path and migrates it.
func Open(ctx context.Context, path string) (*Store, error) {
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Add("_pragma", "foreign_keys(ON)")

	db, err := sql.Open("sqlite", "file:"+path+"?"+q.Encode())
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}

	// One writer at a time avoids SQLITE_BUSY storms; WAL lets other
	// processes (the CLI) read concurrently.
	db.SetMaxOpenConns(1)

	s := &Store{db: db}
	if err := s.migrate(ctx); err != nil {
		_ = db.Close()

		return nil, err
	}

	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate(ctx context.Context) error {
	var version int
	if err := s.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}

	if version > len(migrations) {
		return fmt.Errorf("database schema v%d is newer than this binary (v%d): upgrade baremetal", version, len(migrations))
	}

	for i := version; i < len(migrations); i++ {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, migrations[i]); err != nil {
			_ = tx.Rollback()

			return fmt.Errorf("apply migration %d: %w", i+1, err)
		}

		// PRAGMA does not accept bound parameters.
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, i+1)); err != nil {
			_ = tx.Rollback()

			return err
		}

		if err := tx.Commit(); err != nil {
			return err
		}
	}

	return nil
}

// SchemaVersion returns the applied migration count.
func (s *Store) SchemaVersion(ctx context.Context) (int, error) {
	var v int

	err := s.db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&v)

	return v, err
}

func ts(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}

	return t.UnixNano()
}

func fromTS(n int64) time.Time {
	if n == 0 {
		return time.Time{}
	}

	return time.Unix(0, n).UTC()
}

// SetMeta stores a key/value (e.g. the configuration version).
func (s *Store) SetMeta(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO meta(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)

	return err
}

// GetMeta fetches a meta value, or ErrNotFound.
func (s *Store) GetMeta(ctx context.Context, key string) (string, error) {
	var v string

	err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key=?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}

	return v, err
}
