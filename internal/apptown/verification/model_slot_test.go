package verification

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/flokkit/apptown/internal/apptown/model"
	"github.com/flokkit/apptown/internal/ids/idstest"
)

func TestCheckSlotReportsQueueAndReleasesCancelledAdmission(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		capacity := model.NewScheduler(nil, 1)
		holder, _, err := capacity.Acquire(t.Context(), "fixture", idstest.N(1))
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			release, _, err := capacity.Acquire(t.Context(), "fixture", idstest.N(2))
			if err != nil {
				t.Error(err)
				return
			}
			release()
		}()
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		paused, resumed, ahead := false, false, -1
		ctx = WithModelSlotProgress(ctx, func() func() { paused = true; return func() { resumed = true } }, func(n int) { ahead = n })
		done := make(chan error, 1)
		go func() { _, err := acquireCheckSlot(ctx, capacity, "fixture", idstest.N(3)); done <- err }()
		<-time.After(time.Second)
		synctest.Wait()
		if !paused || resumed || ahead != 1 {
			t.Fatalf("paused=%v resumed=%v ahead=%d", paused, resumed, ahead)
		}
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled admission: %v", err)
		}
		if !resumed {
			t.Fatal("admission did not end")
		}
		holder()
		synctest.Wait()
		if _, _, waiting := capacity.Waiting(idstest.N(3)); waiting {
			t.Fatal("cancelled acquisition stayed queued")
		}
		release, _, err := capacity.Acquire(t.Context(), "fixture", idstest.N(4))
		if err != nil {
			t.Fatal(err)
		}
		release()
	})
}
