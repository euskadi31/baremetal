package rpc

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/euskadi31/baremetal/internal/fleet"
	pb "github.com/euskadi31/baremetal/proto/baremetal/v1"
)

// remoteLink is the controller-side fleet.Link for one connected agent.
type remoteLink struct {
	info        fleet.NodeInfo
	send        func(*pb.ControllerMessage) error
	sendTimeout time.Duration

	events  chan fleet.Event
	reports chan fleet.Report
	done    chan struct{}
	once    sync.Once

	mu      sync.Mutex
	seq     uint64
	pending map[uint64]chan string
}

func newRemoteLink(info fleet.NodeInfo, send func(*pb.ControllerMessage) error, timeout time.Duration) *remoteLink {
	return &remoteLink{
		info: info, send: send, sendTimeout: timeout,
		events: make(chan fleet.Event, 256), reports: make(chan fleet.Report, 8),
		done: make(chan struct{}), pending: map[uint64]chan string{},
	}
}

func (l *remoteLink) Info() fleet.NodeInfo         { return l.info }
func (l *remoteLink) Events() <-chan fleet.Event   { return l.events }
func (l *remoteLink) Reports() <-chan fleet.Report { return l.reports }
func (l *remoteLink) Done() <-chan struct{}        { return l.done }

// close ends the link and fails commands still waiting for an answer.
func (l *remoteLink) close() {
	l.once.Do(func() {
		close(l.done)

		l.mu.Lock()
		for id, ch := range l.pending {
			ch <- "connection to node lost"

			delete(l.pending, id)
		}
		l.mu.Unlock()
	})
}

// Send implements fleet.Link: it returns once the agent has accepted (or
// rejected) the command, not when the work finishes.
func (l *remoteLink) Send(ctx context.Context, cmd fleet.Command) error {
	if (cmd.Start == nil) == (cmd.Stop == nil) {
		return errors.New("command must carry exactly one operation")
	}

	select {
	case <-l.done:
		return fleet.ErrLinkClosed
	default:
	}

	l.mu.Lock()
	l.seq++
	id := l.seq
	ch := make(chan string, 1)
	l.pending[id] = ch
	l.mu.Unlock()

	forget := func() {
		l.mu.Lock()
		delete(l.pending, id)
		l.mu.Unlock()
	}

	if err := l.send(&pb.ControllerMessage{Msg: &pb.ControllerMessage_Command{Command: toPBCommand(id, cmd)}}); err != nil {
		forget()

		return fmt.Errorf("send to node: %w", err)
	}

	t := time.NewTimer(l.sendTimeout)
	defer t.Stop()

	select {
	case msg := <-ch:
		if msg != "" {
			return errors.New(msg)
		}

		return nil
	case <-l.done:
		forget()

		return fleet.ErrLinkClosed
	case <-ctx.Done():
		forget()

		return ctx.Err()
	case <-t.C:
		forget()

		return errors.New("node did not acknowledge the command in time")
	}
}

func (l *remoteLink) result(id uint64, msg string) {
	l.mu.Lock()
	ch := l.pending[id]
	delete(l.pending, id)
	l.mu.Unlock()

	if ch != nil {
		ch <- msg
	}
}

func (l *remoteLink) deliverEvent(ctx context.Context, e fleet.Event) {
	select {
	case l.events <- e:
	case <-l.done:
	case <-ctx.Done():
	}
}

func (l *remoteLink) deliverReport(r fleet.Report) {
	select {
	case l.reports <- r:
	case <-l.done:
	default: // the next periodic report supersedes it
	}
}
