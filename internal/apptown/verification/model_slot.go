package verification

import (
	"context"
	"time"

	"github.com/flokkit/apptown/internal/apptown/model"
	"github.com/flokkit/apptown/internal/ids"
)

type modelSlotKey struct{}
type modelSlotObserver struct {
	pause  func() func()
	report func(int)
}

// WithModelSlotProgress observes admission separately from model execution.
// pause runs before admission and returns a function called when admission ends;
// report receives the scheduler's observed queue count while waiting. Callbacks
// run synchronously on the operation's goroutine.
func WithModelSlotProgress(ctx context.Context, pause func() func(), report func(int)) context.Context {
	return context.WithValue(ctx, modelSlotKey{}, modelSlotObserver{pause, report})
}

// acquireCheckSlot leaves the scheduler's admission rules unchanged. A cancelled
// caller returns immediately; an acquisition that finishes later releases its
// slot without starting a model task.
func acquireCheckSlot(ctx context.Context, capacity *model.Scheduler, binding string, id ids.ID) (func(), error) {
	observer, _ := ctx.Value(modelSlotKey{}).(modelSlotObserver)
	if observer.pause != nil {
		resume := observer.pause()
		defer resume()
	}
	type admission struct {
		release func()
		err     error
	}
	done := make(chan admission)
	go func() {
		release, _, err := capacity.Acquire(ctx, binding, id)
		select {
		case done <- admission{release, err}:
		case <-ctx.Done():
			if release != nil {
				release()
			}
		}
	}()
	// Observe promptly, then keep reporting while a long queue drains.
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	ahead, reported := 0, false
	last := time.Time{}
	for {
		select {
		case result := <-done:
			return result.release, result.err
		case <-ctx.Done():
			return nil, ctx.Err()
		case now := <-ticker.C:
			if observer.report != nil {
				if _, n, waiting := capacity.Waiting(id); waiting && (!reported || n != ahead || now.Sub(last) >= 5*time.Second) {
					observer.report(n)
					ahead, reported, last = n, true, now
				}
			}
		}
	}
}
