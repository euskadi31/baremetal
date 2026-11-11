package agent

import (
	"context"
	"time"

	"github.com/euskadi31/baremetal/internal/fleet"
)

// NewLocal creates an Agent wired to an in-process fleet.Pipe, used by
// standalone mode and tests. A background loop pushes inventory reports every
// reportEvery so the controller can reconcile exactly as it would with a
// remote node. Closing the returned Pipe ends the link.
func NewLocal(ctx context.Context, cfg Config, reportEvery time.Duration) (*Agent, *fleet.Pipe, error) {
	var pipe *fleet.Pipe

	cfg.Emit = func(e fleet.Event) { pipe.Emit(e) }

	a, err := New(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}

	pipe = fleet.NewPipe(a)

	if reportEvery > 0 {
		// Deliberately not tracked by a.wg: it exits on ctx/pipe close and must
		// not block Shutdown.
		go func() {
			t := time.NewTicker(reportEvery)
			defer t.Stop()

			for {
				select {
				case <-ctx.Done():
					return
				case <-pipe.Done():
					return
				case <-t.C:
					pipe.PushReport(a.Snapshot())
				}
			}
		}()
	}

	return a, pipe, nil
}
