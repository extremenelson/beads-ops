package runstate

import "testing"

// A release's owed comment is the release's only while release_pending holds
// for the hold's own run at the hold's sha, so a record left past a new claim
// or a takeover is stale and unused (bops-5l73).
func TestOwedReleaseCommentIsUsedOnlyForTheHoldsOwnRelease(t *testing.T) {
	own := Entry{SHA: "aaa", ReleasePending: true, ReleaseRun: "r1", ReleaseSHA: "aaa", ReleaseComment: "bops:released x"}
	cases := []struct {
		name string
		mod  func(e *Entry)
		run  string
		want string
	}{
		{"own", func(*Entry) {}, "r1", "bops:released x"},
		{"no record", func(e *Entry) { e.ReleaseComment = "" }, "r1", ""},
		{"not pending", func(e *Entry) { e.ReleasePending = false }, "r1", ""},
		{"another run", func(*Entry) {}, "r2", ""},
		{"a newer sha", func(e *Entry) { e.SHA = "bbb" }, "r1", ""},
		{"delete pending", func(e *Entry) { e.DeletePending = true }, "r1", ""},
	}
	for _, c := range cases {
		e := own
		c.mod(&e)
		if got := e.OwedReleaseComment(c.run); got != c.want {
			t.Errorf("%s: OwedReleaseComment = %q, want %q", c.name, got, c.want)
		}
	}
}
