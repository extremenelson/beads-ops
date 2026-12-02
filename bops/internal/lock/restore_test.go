package lock

import (
	"errors"
	"testing"
)

func TestRestoreOutcomes(t *testing.T) {
	r := bare(t)
	a, b := client(t, r, "A"), client(t, r, "B")

	// Restore pushes a commit this clone has: the resume's Read fetched it.
	read := func(id string) {
		t.Helper()
		if _, err := b.lock.Read(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	prev := acquire(t, a, "back")
	read("back")
	res, err := b.lock.Replace(ctx, "back", prev, StateHeld)
	if err != nil || res.Outcome != Owned {
		t.Fatalf("resume: %+v, %v", res, err)
	}
	if got, err := b.lock.Restore(ctx, "back", prev, res.SHA); err != nil || got.Outcome != Owned || got.SHA != prev {
		t.Fatalf("restore: %+v, %v", got, err)
	}
	if live, _, _ := b.lock.Live(ctx, "back"); live != prev {
		t.Errorf("live = %s, want %s", live, prev)
	}
	if _, ok := b.jr.entries["back"]; ok {
		t.Error("the restoring run's hold should be dropped")
	}
	if e := a.jr.entries["back"]; e.SHA != prev {
		t.Errorf("the previous holder's journal no longer matches: %+v", e)
	}

	prev = acquire(t, a, "moved")
	read("moved")
	res, _ = b.lock.Replace(ctx, "moved", prev, StateHeld)
	other, err := a.lock.Replace(ctx, "moved", res.SHA, StateHeld)
	if err != nil || other.Outcome != Owned {
		t.Fatalf("takeover: %+v, %v", other, err)
	}
	if got, err := b.lock.Restore(ctx, "moved", prev, res.SHA); err != nil || got.Outcome != Lost {
		t.Fatalf("stale restore: %+v, %v", got, err)
	}
	if live, _, _ := b.lock.Live(ctx, "moved"); live != other.SHA {
		t.Error("a stale lease must not move the ref")
	}
	if _, ok := b.jr.entries["moved"]; ok {
		t.Error("a hold that is someone else's now should be dropped")
	}

	prev = acquire(t, a, "lost-reply")
	read("lost-reply")
	res, _ = b.lock.Replace(ctx, "lost-reply", prev, StateHeld)
	loseReply(b)
	if got, err := b.lock.Restore(ctx, "lost-reply", prev, res.SHA); err != nil || got.Outcome != Owned {
		t.Fatalf("restore whose reply was lost: %+v, %v", got, err)
	}
	if _, ok := b.jr.entries["lost-reply"]; ok {
		t.Error("a restore that landed should drop the hold")
	}

	prev = acquire(t, a, "deleted")
	read("deleted")
	res, _ = b.lock.Replace(ctx, "deleted", prev, StateHeld)
	if _, err := a.lock.Delete(ctx, "deleted", res.SHA); err != nil {
		t.Fatal(err)
	}
	if got, err := b.lock.Restore(ctx, "deleted", prev, res.SHA); err != nil || got.Outcome != Lost {
		t.Fatalf("restore of a deleted ref: %+v, %v", got, err)
	}
	if _, found, _ := b.lock.Live(ctx, "deleted"); found {
		t.Error("a restore must not bring back a deleted ref")
	}
	if _, ok := b.jr.entries["deleted"]; ok {
		t.Error("a hold on a deleted ref should be dropped")
	}

	prev = acquire(t, a, "stuck")
	read("stuck")
	res, _ = b.lock.Replace(ctx, "stuck", prev, StateHeld)
	dropPushes(b)
	if _, err := b.lock.Restore(ctx, "stuck", prev, res.SHA); CodeOf(err) != CodeUnreachable {
		t.Fatalf("offline restore: %v", err)
	}
	if e, ok := b.jr.entries["stuck"]; !ok || e.SHA != res.SHA || e.DeletePending {
		t.Errorf("an unfinished restore should keep the hold as it was: %+v, %t", e, ok)
	}

	// Fully offline: the push and the read after it fail, so the outcome is
	// unknown and the hold stays as it was.
	b.git.before = func(c Cmd) (Output, error, bool) {
		return Output{Stderr: "fatal: unable to access remote"}, errors.New("exit status 128"), isPush(c) || c.Args[0] == "ls-remote"
	}
	if _, err := b.lock.Restore(ctx, "stuck", prev, res.SHA); err == nil {
		t.Fatal("an offline restore must fail")
	}
	if e, ok := b.jr.entries["stuck"]; !ok || e.SHA != res.SHA {
		t.Errorf("an unknown restore should keep the hold: %+v, %t", e, ok)
	}

	b.git.before = nil
	if _, err := b.lock.Restore(ctx, "stuck", "0123456789abcdef0123456789abcdef01234567", res.SHA); CodeOf(err) != CodeGit {
		t.Errorf("a previous commit this clone lacks is a local fault: %v", err)
	}
	if _, err := b.lock.Restore(ctx, "stuck", "", res.SHA); err == nil {
		t.Error("a restore with no previous value must be refused: Delete gives a new ref back")
	}
}
