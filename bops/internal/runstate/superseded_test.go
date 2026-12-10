package runstate

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A superseded display record is kept per bead, listed in bead order,
// replaced by a later one for the same bead, and cleared on its own; a bead
// id that is not safe as a file name is refused.
func TestSupersededDisplayRecords(t *testing.T) {
	root, _ := repo(t)
	s := open(t, root, Write)
	if got, err := s.SupersededDisplays(); err != nil || len(got) != 0 {
		t.Fatalf("fresh clone: %+v, %v", got, err)
	}
	at := time.Date(2026, 12, 10, 1, 2, 3, 0, time.UTC)
	for _, d := range []SupersededDisplay{
		{Bead: "x-2", At: at, SHA: "bbb", Gen: 2, Run: "B", Actor: "bob", State: "held"},
		{Bead: "x-1", At: at, SHA: "aaa", Gen: 1, Run: "A", Actor: "al", State: "held"},
	} {
		if err := s.SetSupersededDisplay(d); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetSupersededDisplay(SupersededDisplay{Bead: "x-1", At: at, SHA: "ccc", Gen: 3, Run: "C"}); err != nil {
		t.Fatal(err)
	}
	got, err := s.SupersededDisplays()
	if err != nil || len(got) != 2 || got[0].Bead != "x-1" || got[0].SHA != "ccc" || got[1].Bead != "x-2" || got[1].Gen != 2 {
		t.Fatalf("records = %+v, %v", got, err)
	}
	if err := s.ClearSupersededDisplay("x-1"); err != nil {
		t.Fatal(err)
	}
	if err := s.ClearSupersededDisplay("x-1"); err != nil {
		t.Fatalf("clearing a cleared record: %v", err)
	}
	got, err = s.SupersededDisplays()
	if err != nil || len(got) != 1 || got[0].Bead != "x-2" {
		t.Fatalf("after clear = %+v, %v", got, err)
	}
	if d, ok, err := s.SupersededDisplay("x-2"); err != nil || !ok || d.SHA != "bbb" {
		t.Fatalf("SupersededDisplay(x-2) = %+v, %v, %v", d, ok, err)
	}
	if _, ok, err := s.SupersededDisplay("x-1"); err != nil || ok {
		t.Fatalf("SupersededDisplay(x-1) = %v, %v; want none", ok, err)
	}
	for _, bad := range []string{"", "../x", "a/b", ".hidden", "a..b", "a b"} {
		if err := s.SetSupersededDisplay(SupersededDisplay{Bead: bad}); err == nil {
			t.Errorf("record for %q accepted", bad)
		}
		if err := s.ClearSupersededDisplay(bad); err == nil {
			t.Errorf("clear of %q accepted", bad)
		}
	}
}

// A record file that cannot be parsed, or that names another bead than its
// file name gives, is an error, never skipped: a push must not go on past a
// record it could not check.
func TestSupersededDisplaysRefusesUnreadableRecords(t *testing.T) {
	for name, body := range map[string]string{
		"corrupt":  "{not json",
		"mismatch": `{"bead":"x-9","sha":"aaa"}`,
	} {
		t.Run(name, func(t *testing.T) {
			root, _ := repo(t)
			s := open(t, root, Write)
			if err := s.SetSupersededDisplay(SupersededDisplay{Bead: "x-1", SHA: "aaa"}); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(s.dir, supersededPrefix+"x-1"+supersededSuffix), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			if got, err := s.SupersededDisplays(); err == nil {
				t.Fatalf("records = %+v, nil; want an error", got)
			}
		})
	}
}
