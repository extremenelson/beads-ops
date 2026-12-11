package lock

import "testing"

// A refresh whose lease is stale (another run took the ref over, as a reap
// does) is lost, and leaves nothing in flight on the journal (bops-7dvh).
func TestRefreshWithStaleLeaseIsLost(t *testing.T) {
	r := bare(t)
	a, b := client(t, r, "A"), client(t, r, "B")
	sha := acquire(t, a, "x-1")
	if res, err := b.lock.Replace(ctx, "x-1", sha, StateHeld); err != nil || res.Outcome != Owned {
		t.Fatalf("takeover: %+v, %v", res, err)
	}
	res, err := a.lock.Refresh(ctx, "x-1", sha)
	if err != nil || res.Outcome != Lost || res.Holder == nil || res.Holder.Run != "B" {
		t.Fatalf("got %+v, %v", res, err)
	}
	if a.jr.entries["x-1"].Intended != "" {
		t.Error("intent should be cleared")
	}
}

// A journal that cannot tell a refresh (no IntendRefresh) is given Replace's
// ordinary Intend, and the ref still moves to a new commit.
func TestRefreshWithAPlainJournalIsAReplace(t *testing.T) {
	r := bare(t)
	a := client(t, r, "A")
	sha := acquire(t, a, "x-1")
	res, err := a.lock.Refresh(ctx, "x-1", sha)
	if err != nil || res.Outcome != Owned || res.SHA == sha {
		t.Fatalf("got %+v, %v", res, err)
	}
	if got := a.jr.entries["x-1"].SHA; got != res.SHA {
		t.Errorf("journal sha = %q; want %q", got, res.SHA)
	}
}
