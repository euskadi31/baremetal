package fleet

import (
	"context"
	"errors"
	"testing"
	"time"
)

type stubNode struct {
	info NodeInfo
	got  []Command
	err  error
}

func (s *stubNode) Info() NodeInfo { return s.info }
func (s *stubNode) Handle(_ context.Context, c Command) error {
	s.got = append(s.got, c)

	return s.err
}
func (s *stubNode) Snapshot() Report {
	return Report{Runners: []RunnerStatus{{RunnerID: "r1", Phase: EvReady}}}
}

func TestPipeDeliversCommandsAndEvents(t *testing.T) {
	t.Parallel()

	n := &stubNode{info: NodeInfo{ID: "n1"}}
	p := NewPipe(n)

	if p.Info().ID != "n1" {
		t.Fatal("info not forwarded")
	}

	if err := p.Send(context.Background(), Command{Stop: &StopRunner{RunnerID: "r1"}}); err != nil || len(n.got) != 1 {
		t.Fatalf("%v %v", err, n.got)
	}

	n.err = errors.New("refused")
	if err := p.Send(context.Background(), Command{Start: &StartRunner{RunnerID: "x"}}); err == nil {
		t.Fatal("node errors must propagate to the controller")
	}

	p.Emit(Event{RunnerID: "r1", Kind: EvReady})

	select {
	case e := <-p.Events():
		if e.Kind != EvReady {
			t.Fatalf("%+v", e)
		}
	case <-time.After(time.Second):
		t.Fatal("event not delivered")
	}

	p.PushReport(n.Snapshot())

	select {
	case r := <-p.Reports():
		if len(r.Runners) != 1 {
			t.Fatalf("%+v", r)
		}
	case <-time.After(time.Second):
		t.Fatal("report not delivered")
	}
}

func TestPipeClose(t *testing.T) {
	t.Parallel()

	p := NewPipe(&stubNode{})
	p.Close()
	p.Close() // idempotent

	select {
	case <-p.Done():
	default:
		t.Fatal("Done must be closed")
	}

	if err := p.Send(context.Background(), Command{}); !errors.Is(err, ErrLinkClosed) {
		t.Fatalf("got %v", err)
	}

	// Emitting on a closed link must not block or panic.
	done := make(chan struct{})

	go func() {
		for range 1000 {
			p.Emit(Event{})
			p.PushReport(Report{})
		}

		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Emit blocked on a closed pipe")
	}
}

func TestPushReportDropsWhenFull(t *testing.T) {
	t.Parallel()

	p := NewPipe(&stubNode{})

	for range 100 { // buffer is 8: the rest must be dropped, not block
		p.PushReport(Report{})
	}
}
