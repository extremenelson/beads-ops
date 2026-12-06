package intent

import (
	"testing"
	"time"
)

// Every reader of bops:claimed comments reads one carrying claim=<id> as it
// reads one without: its run, machine and time.
func TestClaimedCommentReadersParseTheClaimID(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	comments := []bdComment{
		{Text: "bops:claimed run=R1 actor=a machine=box claim=0123456789ab", CreatedAt: at},
		{Text: "bops:claimed run=R1 actor=a machine=far claim=ba9876543210 takeover=R0", CreatedAt: at.Add(time.Hour)},
	}
	if m, when := claimedBy(comments, "R1"); m != "far" || !when.Equal(at.Add(time.Hour)) {
		t.Errorf("claimedBy = %q, %v", m, when)
	}
	if !anyClaimedHere(comments, []string{"R1"}, "box") || !anyClaimedHere(comments, []string{"R1"}, "far") || anyClaimedHere(comments, []string{"R1"}, "elsewhere") {
		t.Error("claimed here misread a comment with a claim id")
	}
	if got := runClaimedAt(comments, "R1"); !got.Equal(at) {
		t.Errorf("runClaimedAt = %v", got)
	}
	if id := claimID(comments[1].Text); id != "ba9876543210" {
		t.Errorf("claimID = %q", id)
	}
	if id := claimID("bops:note run=R1 op=x\nclaim=0123456789ab"); id != "" {
		t.Errorf("claimID of a note = %q", id)
	}
	if id := claimID("bops:claimed run=R1 actor=a claim=ffffffffffff b machine=box claim=0123456789ab"); id != "0123456789ab" {
		t.Errorf("claimID took the actor's text: %q", id)
	}
	if id := claimID("bops:claimed run=R1 actor=a machine=box\nclaim=0123456789ab"); id != "" {
		t.Errorf("claimID read past the first line: %q", id)
	}
}

// Only the newest bops:claimed comment counts, and a hold or comment with
// no id never matches.
func TestClaimMatchesTheNewestClaimedComment(t *testing.T) {
	own := "bops:claimed run=A actor=a machine=box claim=aaaaaaaaaaaa"
	for _, tc := range []struct {
		texts []string
		nonce string
		want  bool
	}{
		{[]string{own}, "aaaaaaaaaaaa", true},
		{[]string{own, "bops:note run=A op=x\nwork"}, "aaaaaaaaaaaa", true},
		{[]string{own, "bops:claimed run=A actor=a machine=two claim=bbbbbbbbbbbb"}, "aaaaaaaaaaaa", false},
		{[]string{own, "bops:claimed run=A actor=a machine=two"}, "aaaaaaaaaaaa", false},
		{[]string{"bops:claimed run=A actor=a machine=box"}, "", false},
		{[]string{own}, "", false},
		{nil, "aaaaaaaaaaaa", false},
	} {
		if got := claimMatches(tc.texts, tc.nonce); got != tc.want {
			t.Errorf("claimMatches(%q, %q) = %v", tc.texts, tc.nonce, got)
		}
	}
}
