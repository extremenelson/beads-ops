package intent_test

import (
	"context"
	"testing"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
)

// pushRoom records the time each bd dolt push of bd had left on its clock
// when it started; -1 for one with no deadline.
func pushRoom(bd *fakeBD) *[]time.Duration {
	room := &[]time.Duration{}
	bd.failCtx = func(ctx context.Context, args []string) error {
		if len(args) > 1 && args[0] == "dolt" && args[1] == "push" {
			left := time.Duration(-1)
			if dl, ok := ctx.Deadline(); ok {
				left = time.Until(dl)
			}
			*room = append(*room, left)
		}
		return nil
	}
	return room
}

// gc's ledger push gets what is left of the command's budget, not 60 s: one
// push to a slow remote took 2 m 42 s (bops-kthx). A command with no deadline,
// or one all but used up, still gives it 60 s.
func TestGCLedgerPushGetsTheCommandsRemainingTime(t *testing.T) {
	for _, tc := range []struct {
		name     string
		budget   time.Duration // 0: no deadline
		min, max time.Duration
	}{
		{"most of the budget left", 5 * time.Minute, 4 * time.Minute, 5 * time.Minute},
		{"less than the floor left", 45 * time.Second, 50 * time.Second, time.Minute},
		{"no deadline", 0, 50 * time.Second, time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, g, bd := gcWorld(t)
			n := bd.beads["x-orphan"]
			n.Status, n.Assignee, n.Labels = "open", "tester", []string{"run:C"}
			room := pushRoom(bd)
			ctx := bg
			if tc.budget > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(bg, tc.budget)
				defer cancel()
			}
			out, err := intent.GC(ctx, g.env, intent.GCOpts{Only: []string{"x-orphan"}})
			if err != nil || gcIDs(out.Deleted) != "x-orphan" {
				t.Fatalf("%+v, %v", out, err)
			}
			if len(*room) != 1 || (*room)[0] < tc.min || (*room)[0] > tc.max {
				t.Fatalf("ledger push had %v, want one with %v to %v", *room, tc.min, tc.max)
			}
		})
	}
}

// reap's release ends in a ledger push, which gets what is left of the
// command's budget too, never past its end: the takeover reserve is unchanged.
func TestReapLedgerPushGetsTheCommandsRemainingTime(t *testing.T) {
	_, b, bd := reapWorld(t, "x-1", "x-2")
	room := pushRoom(bd)
	ctx, cancel := context.WithTimeout(bg, 5*time.Minute)
	defer cancel()
	out, err := intent.Reap(ctx, b.env, intent.ReapOpts{})
	if err != nil || reapIDs(out.Released) != "x-1,x-2" {
		t.Fatalf("%+v, %v", out, err)
	}
	if len(*room) != 2 {
		t.Fatalf("ledger pushes had %v, want one per release", *room)
	}
	for _, left := range *room {
		if left < 4*time.Minute || left > 5*time.Minute {
			t.Errorf("ledger push had %v, want 4 to 5 min", left)
		}
	}
}
