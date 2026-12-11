package lock

import "testing"

// landJournal is a memJournal that confirms a landing's write apart from any
// other, as runstate.Store does, and records which form each confirm took.
type landJournal struct {
	*memJournal
	plain, landing []string
}

func (j *landJournal) Confirm(id, sha string) error {
	j.plain = append(j.plain, sha)
	return j.memJournal.Confirm(id, sha)
}

func (j *landJournal) ConfirmLanding(id, sha string) error {
	j.landing = append(j.landing, sha)
	return j.memJournal.Confirm(id, sha)
}

// Lock.confirm routes a landing commit to ConfirmLanding, which keeps a done
// release's write-ahead, and every other write to Confirm, which drops it
// (bops-bs4m).
func TestConfirmRoutesALandingApartFromOtherWrites(t *testing.T) {
	s := client(t, bare(t), "A")
	j := &landJournal{memJournal: newJournal()}
	s.lock.Journal = j
	held := acquire(t, s, "x-1")
	if len(j.plain) != 1 || j.plain[0] != held || len(j.landing) != 0 {
		t.Fatalf("acquire: Confirm %v, ConfirmLanding %v; want Confirm of the claim only", j.plain, j.landing)
	}
	landing, err := s.lock.Replace(ctx, "x-1", held, StateLanding)
	if err != nil || landing.Outcome != Owned {
		t.Fatalf("landing: %+v, %v", landing, err)
	}
	if len(j.plain) != 1 || len(j.landing) != 1 || j.landing[0] != landing.SHA {
		t.Fatalf("landing: Confirm %v, ConfirmLanding %v; want ConfirmLanding of %s", j.plain, j.landing, landing.SHA)
	}
	back, err := s.lock.Replace(ctx, "x-1", landing.SHA, StateHeld)
	if err != nil || back.Outcome != Owned {
		t.Fatalf("held: %+v, %v", back, err)
	}
	if len(j.plain) != 2 || j.plain[1] != back.SHA || len(j.landing) != 1 {
		t.Errorf("held: Confirm %v, ConfirmLanding %v; want a plain Confirm of %s", j.plain, j.landing, back.SHA)
	}
}
