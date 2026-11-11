// Package runner defines the runner instance lifecycle and the acquisition
// of the official GitHub runner distribution.
package runner

import (
	"errors"
	"fmt"
	"time"
)

// State is a runner instance lifecycle state.
type State string

// Lifecycle: pending → reserved → preparing → starting → ready → running →
// stopping → cleaning → finished, with Failed / CleanupFailed / Lost as
// recovery states.
const (
	Pending       State = "pending"
	Reserved      State = "reserved"
	Preparing     State = "preparing"
	Starting      State = "starting"
	Ready         State = "ready" // registered with GitHub, idle
	Running       State = "running"
	Stopping      State = "stopping"
	Cleaning      State = "cleaning"
	Finished      State = "finished"
	Failed        State = "failed"         // execution/provisioning failed; cleanup still required
	CleanupFailed State = "cleanup_failed" // cleaning failed; will be retried
	Lost          State = "lost"           // owning node vanished; awaiting reconciliation
)

// ErrInvalidTransition is returned for transitions the state machine forbids.
var ErrInvalidTransition = errors.New("invalid runner state transition")

var transitions = map[State][]State{
	Pending:       {Reserved, Failed},
	Reserved:      {Preparing, Failed, Lost},
	Preparing:     {Starting, Failed, Stopping, Lost},
	Starting:      {Ready, Running, Failed, Stopping, Lost},
	Ready:         {Running, Stopping, Failed, Lost},
	Running:       {Stopping, Failed, Lost},
	Stopping:      {Cleaning, Failed, Lost},
	Failed:        {Cleaning, Lost},
	Lost:          {Stopping, Cleaning, Ready, Running, Failed},
	Cleaning:      {Finished, CleanupFailed, Lost},
	CleanupFailed: {Cleaning, Lost},
	Finished:      {},
}

// Terminal reports whether no further transition is possible.
func (s State) Terminal() bool { return s == Finished }

// Active reports whether the instance may still be consuming node resources.
func (s State) Active() bool { return s != Finished && s != Pending }

// Idle reports whether the runner is registered and not executing a job.
func (s State) Idle() bool { return s == Ready }

// CanTransition reports whether from→to is permitted.
func CanTransition(from, to State) bool {
	for _, t := range transitions[from] {
		if t == to {
			return true
		}
	}

	return false
}

// ExecOutcome records how execution ended. It is tracked separately from the
// cleanup outcome: a runner process exiting is not evidence a job succeeded.
type ExecOutcome string

// Execution outcomes.
const (
	ExecUnknown   ExecOutcome = ""
	ExecCompleted ExecOutcome = "completed" // runner exited 0 (ephemeral runner finished)
	ExecFailed    ExecOutcome = "failed"    // non-zero exit or startup failure
	ExecKilled    ExecOutcome = "killed"    // terminated by Baremetal
	ExecTimeout   ExecOutcome = "timeout"   // never registered in time
)

// CleanupOutcome records the result of cleaning.
type CleanupOutcome string

// Cleanup outcomes.
const (
	CleanupPending CleanupOutcome = ""
	CleanupOK      CleanupOutcome = "ok"
	CleanupError   CleanupOutcome = "error"
)

// Instance is the persisted lifecycle record of one runner.
type Instance struct {
	ID            string         `json:"id"`
	PoolID        string         `json:"pool_id"`
	NodeID        string         `json:"node_id"`
	ReservationID string         `json:"reservation_id"`
	AttemptID     string         `json:"attempt_id"`
	ScaleSetID    int            `json:"scale_set_id"`
	RunnerName    string         `json:"runner_name"`
	GitHubRunner  int64          `json:"github_runner_id,omitempty"`
	State         State          `json:"state"`
	Exec          ExecOutcome    `json:"exec_outcome,omitempty"`
	ExitCode      *int           `json:"exit_code,omitempty"`
	Cleanup       CleanupOutcome `json:"cleanup_outcome,omitempty"`
	Error         string         `json:"error,omitempty"`
	CreatedAt     time.Time      `json:"created_at"`
	UpdatedAt     time.Time      `json:"updated_at"`
	// StateSince is when the instance entered State; used for idle and
	// registration-timeout decisions.
	StateSince time.Time `json:"state_since"`
}

// Transition moves the instance to a new state, validating the edge.
func (i *Instance) Transition(to State, now time.Time) error {
	if !CanTransition(i.State, to) {
		return fmt.Errorf("%w: %s → %s (instance %s)", ErrInvalidTransition, i.State, to, i.ID)
	}

	i.State = to
	i.UpdatedAt = now
	i.StateSince = now

	return nil
}

// Fail records a failure reason and moves to Failed when permitted. If the
// instance is already past the point where Failed is valid (e.g. Cleaning),
// only the error text is recorded.
func (i *Instance) Fail(reason string, now time.Time) {
	i.Error = reason
	i.UpdatedAt = now

	if CanTransition(i.State, Failed) {
		i.State = Failed
		i.StateSince = now
	}
}

// NeedsCleanup reports whether the instance still holds resources that must
// be cleaned: anything past Pending that has not finished cleanup cleanly.
func (i *Instance) NeedsCleanup() bool {
	if i.State == Finished || i.State == Pending {
		return false
	}

	return i.Cleanup != CleanupOK
}

// SafeToRemoveIdle reports whether scale-down may stop this runner: it must
// be Ready (idle, not running a job) for at least grace. The grace period
// covers the race between GitHub assigning a job and us learning about it.
func (i *Instance) SafeToRemoveIdle(now time.Time, grace time.Duration) bool {
	return i.State == Ready && now.Sub(i.StateSince) >= grace
}
