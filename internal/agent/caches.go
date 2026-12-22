package agent

import (
	"context"
	"errors"
	"time"

	"github.com/euskadi31/baremetal/internal/cachetrim"
	"github.com/euskadi31/baremetal/internal/resources"
)

// CacheLimit bounds a cache directory shared by the jobs of this machine.
type CacheLimit struct {
	Path    string
	MaxSize resources.Bytes
}

const (
	// defaultTrimInterval is how often caches are measured besides after jobs.
	defaultTrimInterval = 15 * time.Minute
	// defaultTrimGap spaces trims when jobs end in quick succession: measuring
	// a large cache walks every file.
	defaultTrimGap = time.Minute
	// busyKeep protects the files used this recently while jobs run: a build
	// may be about to read them.
	busyKeep = time.Hour
)

// trimLoop keeps the configured caches under their limits: once at start,
// after every job, and every TrimInterval.
func (a *Agent) trimLoop(ctx context.Context) {
	t := time.NewTicker(a.cfg.TrimInterval)
	defer t.Stop()

	for {
		a.trimCaches(ctx)

		gap := time.NewTimer(a.cfg.trimGap)

		select {
		case <-ctx.Done():
			gap.Stop()

			return
		case <-gap.C:
		}

		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-a.trimKick:
		}
	}
}

// kickTrim asks for a trim soon (after a job), without ever blocking.
func (a *Agent) kickTrim() {
	if a.trimKick == nil {
		return
	}

	select {
	case a.trimKick <- struct{}{}:
	default:
	}
}

// trimCaches trims every cache over its limit. With no runner on the machine
// it may delete any file; a runner starting meanwhile interrupts it. While
// runners are active it keeps the files used in the last hour.
func (a *Agent) trimCaches(ctx context.Context) {
	if a.trimWarned == nil {
		a.trimWarned = map[string]bool{}
	}

	a.mu.Lock()
	busy := len(a.runners) > 0

	var keepSince time.Time

	if busy {
		keepSince = time.Now().Add(-busyKeep)
	} else {
		var stop context.CancelFunc

		ctx, stop = context.WithCancel(ctx)
		a.trimStop = stop

		defer func() {
			a.mu.Lock()
			a.trimStop = nil
			a.mu.Unlock()
			stop()
		}()
	}
	a.mu.Unlock()

	for _, c := range a.cfg.Caches {
		res, err := cachetrim.Trim(ctx, c.Path, c.MaxSize, keepSince)

		log := a.log.With("path", c.Path, "limit", c.MaxSize.Human())

		for _, sk := range res.Skipped {
			if !a.trimWarned[sk.Path] {
				a.trimWarned[sk.Path] = true
				log.Warn("cache limit leaves a build tree alone: deleting some of its files would break builds; limit the tool's own caches instead",
					"tree", sk.Path, "kind", sk.Kind)
			}
		}

		if res.Files > 0 {
			log.Info("cache trimmed", "size", res.Size.Human(), "removed", res.Removed.Human(), "files", res.Files, "now", res.After().Human())
		}

		switch {
		case errors.Is(err, context.Canceled):
			if ctx.Err() != nil && a.baseCtx.Err() == nil {
				log.Debug("cache trim interrupted: a runner is starting")
			}

			return
		case err != nil:
			log.Warn("cache trim incomplete", "error", err)
		case res.After() > c.MaxSize && busy:
			log.Info("cache over its limit: files used in the last hour are kept while jobs run", "now", res.After().Human())
		case res.After() > c.MaxSize:
			log.Warn("cache still over its limit", "now", res.After().Human())
		}
	}
}

// interruptTrimLocked stops an idle-time trim: a runner is starting. Called with a.mu held.
func (a *Agent) interruptTrimLocked() {
	if a.trimStop != nil {
		a.trimStop()
	}
}
