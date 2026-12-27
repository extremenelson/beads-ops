package intent

import (
	"context"
	"testing"
	"time"
)

// The step outlives the command's cancellation. A signal before it leaves it
// the floor alone, not the rest of the budget (bops-kthx).
func TestPushClockOutlivesACancelledCommand(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	before, stop := pushClock(ctx, time.Minute)
	defer stop()
	cancel()
	if before.Err() != nil {
		t.Fatalf("a cancelled command stopped the push: %v", before.Err())
	}
	after, stop2 := pushClock(ctx, time.Minute)
	defer stop2()
	if dl, ok := after.Deadline(); after.Err() != nil || !ok || time.Until(dl) > time.Minute {
		t.Fatalf("after a cancel: err %v, deadline %v away; want at most the floor", after.Err(), time.Until(dl))
	}
}
