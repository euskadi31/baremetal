// Package fleet defines the protocol between the controller and nodes as plain
// Go types, plus an in-process link used by standalone mode. The gRPC
// transport (internal/rpc) carries exactly these types, so standalone and
// distributed operation share one code path above the transport.
//
// The protocol is deliberately narrow: the controller may only request
// well-defined runner lifecycle operations. There is no remote shell or
// arbitrary command execution.
package fleet

import (
	"context"
	"errors"
	"sync"

	"github.com/euskadi31/baremetal/internal/executor"
	"github.com/euskadi31/baremetal/internal/resources"
)

// NodeInfo is what a node reports about itself at connect time.
type NodeInfo struct {
	ID        string
	Name      string
	OS, Arch  string
	Executors []string // executors that passed Check on this node
	Labels    map[string]string
	// Capacity is what the node offers to runners (host total minus reserves).
	Capacity      resources.Spec
	MaxRunners    int
	CPUOvercommit float64
	Version       string
}

// StartRunner asks a node to provision and launch one ephemeral runner.
type StartRunner struct {
	RunnerID      string
	PoolID        string
	RunnerName    string
	Executor      string
	Image         string
	RunnerVersion string
	Resources     resources.Spec
	// JIT is the short-lived, single-use runner configuration. It is the only
	// GitHub credential a node ever receives.
	JIT executor.Secret
}

// StopRunner asks a node to stop (and then clean up) one runner.
type StopRunner struct {
	RunnerID string
}

// Command is a controller→node message. Exactly one field is set.
type Command struct {
	Start *StartRunner
	Stop  *StopRunner
}

// EventKind enumerates node→controller notifications.
type EventKind string

// Event kinds, in lifecycle order.
const (
	EvPreparing   EventKind = "preparing"    // downloading/cloning the runner
	EvStarted     EventKind = "started"      // process launched
	EvReady       EventKind = "ready"        // runner connected to GitHub, idle
	EvRunning     EventKind = "running"      // runner picked up a job
	EvExited      EventKind = "exited"       // process (tree) is gone
	EvCleaned     EventKind = "cleaned"      // cleanup succeeded
	EvCleanupFail EventKind = "cleanup_fail" // cleanup failed; node will retry
	EvStartFailed EventKind = "start_failed" // never started; node already cleaned up
)

// Event is a node→controller notification about one runner.
type Event struct {
	RunnerID string
	Kind     EventKind
	ExitCode int
	Forced   bool
	Error    string
}

// RunnerStatus is one runner a node currently holds, used for reconciliation
// after reconnects and controller restarts.
type RunnerStatus struct {
	RunnerID string
	Phase    EventKind // last lifecycle phase reached
}

// Report is a node's periodic full inventory.
type Report struct {
	Runners []RunnerStatus
	// Capacity is what the node offers now. Free disk changes while a node
	// runs (other workloads, caches left by jobs), so the controller follows
	// it instead of trusting the value sent at connect time. Nil when unknown.
	Capacity *resources.Spec
}

// ErrLinkClosed is returned when sending on a closed link.
var ErrLinkClosed = errors.New("node link closed")

// Link is the controller's handle on one connected node.
type Link interface {
	Info() NodeInfo
	// Send delivers a command. It returns once the node has accepted it, not
	// when the work completes.
	Send(ctx context.Context, cmd Command) error
	// Events yields node notifications. Consumers must also watch Done.
	Events() <-chan Event
	// Reports yields inventory reports. Consumers must also watch Done.
	Reports() <-chan Report
	// Done is closed when the link is gone (disconnect or shutdown).
	Done() <-chan struct{}
}

// Node is the node-side view of a link: it receives commands and emits events.
type Node interface {
	Info() NodeInfo
	// Handle processes one command. It must return quickly; long work runs in
	// the background and is reported through the emit callback.
	Handle(ctx context.Context, cmd Command) error
	// Snapshot returns the node's current inventory.
	Snapshot() Report
}

// Emitter is how a node reports events.
type Emitter func(Event)

// Pipe connects a Node to an in-process Link. emit must be passed to the node
// at construction so its events reach the link. The returned close function
// ends the link (as a disconnect would).
type Pipe struct {
	node    Node
	events  chan Event
	reports chan Report
	done    chan struct{}
	once    sync.Once
}

// NewPipe creates an in-process link around node. The buffer sizes bound
// memory if the controller is slow; senders block (with context) when full.
func NewPipe(node Node) *Pipe {
	return &Pipe{node: node, events: make(chan Event, 256), reports: make(chan Report, 8), done: make(chan struct{})}
}

// Emit is an Emitter that feeds the link. Events emitted after Close are dropped.
func (p *Pipe) Emit(e Event) {
	select {
	case <-p.done:
	case p.events <- e:
	}
}

// PushReport delivers an inventory report to the controller, dropping it if
// the buffer is full (the next periodic report supersedes it).
func (p *Pipe) PushReport(r Report) {
	select {
	case <-p.done:
	case p.reports <- r:
	default:
	}
}

// Info implements Link.
func (p *Pipe) Info() NodeInfo { return p.node.Info() }

// Send implements Link.
func (p *Pipe) Send(ctx context.Context, cmd Command) error {
	select {
	case <-p.done:
		return ErrLinkClosed
	default:
	}

	return p.node.Handle(ctx, cmd)
}

// Events implements Link.
func (p *Pipe) Events() <-chan Event { return p.events }

// Reports implements Link.
func (p *Pipe) Reports() <-chan Report { return p.reports }

// Done implements Link.
func (p *Pipe) Done() <-chan struct{} { return p.done }

// Close ends the link.
func (p *Pipe) Close() { p.once.Do(func() { close(p.done) }) }
