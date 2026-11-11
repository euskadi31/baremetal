package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/euskadi31/baremetal/internal/resources"
	"github.com/euskadi31/baremetal/internal/runner"
)

// ---- scale sets ----

// ScaleSet is a persisted GitHub scale set identity.
type ScaleSet struct {
	PoolID     string
	ScaleSetID int
	Name       string
	Labels     []string
	GitHubURL  string
	UpdatedAt  time.Time
}

// PutScaleSet upserts a scale set identity.
func (s *Store) PutScaleSet(ctx context.Context, ss ScaleSet) error {
	labels, _ := json.Marshal(ss.Labels)
	_, err := s.db.ExecContext(ctx, `INSERT INTO scale_sets(pool_id,scale_set_id,name,labels,github_url,updated_at) VALUES(?,?,?,?,?,?)
		ON CONFLICT(pool_id) DO UPDATE SET scale_set_id=excluded.scale_set_id,name=excluded.name,labels=excluded.labels,github_url=excluded.github_url,updated_at=excluded.updated_at`,
		ss.PoolID, ss.ScaleSetID, ss.Name, string(labels), ss.GitHubURL, ts(ss.UpdatedAt))

	return err
}

// ListScaleSets returns all scale sets ordered by pool.
func (s *Store) ListScaleSets(ctx context.Context) ([]ScaleSet, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT pool_id,scale_set_id,name,labels,github_url,updated_at FROM scale_sets ORDER BY pool_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []ScaleSet

	for rows.Next() {
		var (
			ss     ScaleSet
			labels string
			at     int64
		)

		if err := rows.Scan(&ss.PoolID, &ss.ScaleSetID, &ss.Name, &labels, &ss.GitHubURL, &at); err != nil {
			return nil, err
		}

		_ = json.Unmarshal([]byte(labels), &ss.Labels)
		ss.UpdatedAt = fromTS(at)
		out = append(out, ss)
	}

	return out, rows.Err()
}

// ---- runners ----

const runnerCols = `id,pool_id,node_id,reservation_id,attempt_id,scale_set_id,runner_name,github_runner_id,state,exec_outcome,exit_code,cleanup_outcome,error,created_at,updated_at,state_since`

// PutRunner inserts or updates a runner instance record.
func (s *Store) PutRunner(ctx context.Context, r *runner.Instance) error {
	var exit sql.NullInt64
	if r.ExitCode != nil {
		exit = sql.NullInt64{Int64: int64(*r.ExitCode), Valid: true}
	}

	_, err := s.db.ExecContext(ctx, `INSERT INTO runners(`+runnerCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET pool_id=excluded.pool_id,node_id=excluded.node_id,reservation_id=excluded.reservation_id,
		attempt_id=excluded.attempt_id,scale_set_id=excluded.scale_set_id,runner_name=excluded.runner_name,
		github_runner_id=excluded.github_runner_id,state=excluded.state,exec_outcome=excluded.exec_outcome,
		exit_code=excluded.exit_code,cleanup_outcome=excluded.cleanup_outcome,error=excluded.error,
		updated_at=excluded.updated_at,state_since=excluded.state_since`,
		r.ID, r.PoolID, r.NodeID, r.ReservationID, r.AttemptID, r.ScaleSetID, r.RunnerName, r.GitHubRunner,
		string(r.State), string(r.Exec), exit, string(r.Cleanup), r.Error, ts(r.CreatedAt), ts(r.UpdatedAt), ts(r.StateSince))

	return err
}

func scanRunner(sc interface{ Scan(...any) error }) (*runner.Instance, error) {
	var (
		r                          runner.Instance
		state, exec, cleanup       string
		exit                       sql.NullInt64
		created, updated, stateSin int64
	)

	if err := sc.Scan(&r.ID, &r.PoolID, &r.NodeID, &r.ReservationID, &r.AttemptID, &r.ScaleSetID, &r.RunnerName, &r.GitHubRunner,
		&state, &exec, &exit, &cleanup, &r.Error, &created, &updated, &stateSin); err != nil {
		return nil, err
	}

	r.State, r.Exec, r.Cleanup = runner.State(state), runner.ExecOutcome(exec), runner.CleanupOutcome(cleanup)

	if exit.Valid {
		c := int(exit.Int64)
		r.ExitCode = &c
	}

	r.CreatedAt, r.UpdatedAt, r.StateSince = fromTS(created), fromTS(updated), fromTS(stateSin)

	return &r, nil
}

// GetRunner fetches one runner, or ErrNotFound.
func (s *Store) GetRunner(ctx context.Context, id string) (*runner.Instance, error) {
	r, err := scanRunner(s.db.QueryRowContext(ctx, `SELECT `+runnerCols+` FROM runners WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}

	return r, err
}

// ListRunners returns runners ordered by creation. If activeOnly, finished
// runners are omitted.
func (s *Store) ListRunners(ctx context.Context, activeOnly bool) ([]*runner.Instance, error) {
	q := `SELECT ` + runnerCols + ` FROM runners`
	if activeOnly {
		q += ` WHERE state NOT IN ('finished','pending')`
	}

	rows, err := s.db.QueryContext(ctx, q+` ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*runner.Instance

	for rows.Next() {
		r, err := scanRunner(rows)
		if err != nil {
			return nil, err
		}

		out = append(out, r)
	}

	return out, rows.Err()
}

// PruneFinished deletes finished runner records (and their transitions) older than cutoff.
func (s *Store) PruneFinished(ctx context.Context, cutoff time.Time) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck // rollback after commit is a no-op

	if _, err := tx.ExecContext(ctx, `DELETE FROM transitions WHERE runner_id IN (SELECT id FROM runners WHERE state='finished' AND updated_at<?)`, ts(cutoff)); err != nil {
		return 0, err
	}

	res, err := tx.ExecContext(ctx, `DELETE FROM runners WHERE state='finished' AND updated_at<?`, ts(cutoff))
	if err != nil {
		return 0, err
	}

	n, _ := res.RowsAffected()

	return n, tx.Commit()
}

// Transition records a lifecycle transition for diagnostics.
type Transition struct {
	RunnerID string
	From, To runner.State
	At       time.Time
	Note     string
}

// AddTransition appends a transition row.
func (s *Store) AddTransition(ctx context.Context, t Transition) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO transitions(runner_id,from_state,to_state,at,note) VALUES(?,?,?,?,?)`,
		t.RunnerID, string(t.From), string(t.To), ts(t.At), t.Note)

	return err
}

// ListTransitions returns a runner's transitions in order.
func (s *Store) ListTransitions(ctx context.Context, runnerID string) ([]Transition, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT runner_id,from_state,to_state,at,note FROM transitions WHERE runner_id=? ORDER BY seq`, runnerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Transition

	for rows.Next() {
		var (
			t        Transition
			from, to string
			at       int64
		)

		if err := rows.Scan(&t.RunnerID, &from, &to, &at, &t.Note); err != nil {
			return nil, err
		}

		t.From, t.To, t.At = runner.State(from), runner.State(to), fromTS(at)
		out = append(out, t)
	}

	return out, rows.Err()
}

// ---- reservations ----

// SaveReservation persists a reservation for node.
func (s *Store) SaveReservation(ctx context.Context, nodeID string, r resources.Reservation) error {
	spec, _ := json.Marshal(r.Spec)
	_, err := s.db.ExecContext(ctx, `INSERT INTO reservations(id,node_id,owner,pool_id,spec,state,expires) VALUES(?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET node_id=excluded.node_id,owner=excluded.owner,pool_id=excluded.pool_id,spec=excluded.spec,state=excluded.state,expires=excluded.expires`,
		r.ID, nodeID, r.Owner, r.PoolID, string(spec), string(r.State), ts(r.Expires))

	return err
}

// DeleteReservation removes a reservation; deleting a missing one is a no-op.
func (s *Store) DeleteReservation(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM reservations WHERE id=?`, id)

	return err
}

// ListReservations returns reservations for a node ("" = all nodes).
func (s *Store) ListReservations(ctx context.Context, nodeID string) (map[string][]resources.Reservation, error) {
	q := `SELECT id,node_id,owner,pool_id,spec,state,expires FROM reservations`
	args := []any{}

	if nodeID != "" {
		q += ` WHERE node_id=?`

		args = append(args, nodeID)
	}

	rows, err := s.db.QueryContext(ctx, q+` ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[string][]resources.Reservation{}

	for rows.Next() {
		var (
			r          resources.Reservation
			node, spec string
			state      string
			exp        int64
		)

		if err := rows.Scan(&r.ID, &node, &r.Owner, &r.PoolID, &spec, &state, &exp); err != nil {
			return nil, err
		}

		if err := json.Unmarshal([]byte(spec), &r.Spec); err != nil {
			return nil, fmt.Errorf("reservation %s: %w", r.ID, err)
		}

		r.State, r.Expires = resources.ReservationState(state), fromTS(exp)
		out[node] = append(out[node], r)
	}

	return out, rows.Err()
}

// ---- attempts ----

// Attempt is one provisioning attempt.
type Attempt struct {
	ID         string
	RunnerID   string
	PoolID     string
	NodeID     string
	StartedAt  time.Time
	FinishedAt time.Time
	OK         bool
	Error      string
}

// StartAttempt records a new provisioning attempt.
func (s *Store) StartAttempt(ctx context.Context, a Attempt) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO attempts(id,runner_id,pool_id,node_id,started_at) VALUES(?,?,?,?,?)`,
		a.ID, a.RunnerID, a.PoolID, a.NodeID, ts(a.StartedAt))

	return err
}

// FinishAttempt records the outcome of an attempt.
func (s *Store) FinishAttempt(ctx context.Context, id string, at time.Time, ok bool, errMsg string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE attempts SET finished_at=?,ok=?,error=? WHERE id=?`, ts(at), boolInt(ok), errMsg, id)

	return err
}

// RecentFailures counts failed attempts for (pool,node) since the cutoff;
// used to stop a repeatedly failing node from creating an infinite
// provisioning loop.
func (s *Store) RecentFailures(ctx context.Context, poolID, nodeID string, since time.Time) (int, error) {
	var n int

	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM attempts WHERE pool_id=? AND node_id=? AND finished_at>=? AND ok=0 AND finished_at>0`,
		poolID, nodeID, ts(since)).Scan(&n)

	return n, err
}

// RecentAttempts lists the newest attempts, failures first when onlyFailed.
func (s *Store) RecentAttempts(ctx context.Context, limit int, onlyFailed bool) ([]Attempt, error) {
	q := `SELECT id,runner_id,pool_id,node_id,started_at,finished_at,ok,error FROM attempts`
	if onlyFailed {
		q += ` WHERE ok=0 AND finished_at>0`
	}

	rows, err := s.db.QueryContext(ctx, q+` ORDER BY started_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Attempt

	for rows.Next() {
		var (
			a       Attempt
			st, fin int64
			ok      int
		)

		if err := rows.Scan(&a.ID, &a.RunnerID, &a.PoolID, &a.NodeID, &st, &fin, &ok, &a.Error); err != nil {
			return nil, err
		}

		a.StartedAt, a.FinishedAt, a.OK = fromTS(st), fromTS(fin), ok == 1
		out = append(out, a)
	}

	return out, rows.Err()
}

func boolInt(b bool) int {
	if b {
		return 1
	}

	return 0
}
