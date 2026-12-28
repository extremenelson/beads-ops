package intent

import (
	"slices"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

// A local copy is kept only when the remote lists its name at its sha; a copy
// under another case or at an older sha goes, and a listed ref with no copy
// is added with no message and marked unread (bops-tmon).
func TestWithRemoteListDropsAndReplacesWrongCopies(t *testing.T) {
	seen := []lock.Ref{
		{ID: "x-1", SHA: "aaa", Message: lock.Message{State: lock.StateHeld}}, // matches
		{ID: "X-2", SHA: "bbb"}, // listed under another case
		{ID: "x-3", SHA: "old"}, // listed at another sha
	}
	listed := []lock.Ref{{ID: "x-1", SHA: "aaa"}, {ID: "x-2", SHA: "bbb"}, {ID: "x-3", SHA: "new"}}
	merged, unread := withRemoteList(seen, listed)
	var got []string
	for _, r := range merged {
		got = append(got, r.ID+"@"+r.SHA)
	}
	if !slices.Equal(got, []string{"x-1@aaa", "x-2@bbb", "x-3@new"}) {
		t.Errorf("merged %v", got)
	}
	if merged[0].Message.State != lock.StateHeld {
		t.Error("the matching copy lost its message")
	}
	if unread["x-1"] || !unread["x-2"] || !unread["x-3"] {
		t.Errorf("unread %v", unread)
	}
}

// withMembers touches only the colliding groups: a pair of valid ids has its
// stray copy replaced, and refs outside the groups pass through untouched.
func TestWithMembersScopesToTheGroupsAndHandlesValidPairs(t *testing.T) {
	seen := []lock.Ref{
		{ID: "other", SHA: "ooo"},
		{ID: "pair-a", SHA: "aaa", Message: lock.Message{State: lock.StateHeld}},
		{ID: "PAIR-A", SHA: "aaa"}, // the extra name, stored at the kept name's sha
	}
	members := []lock.Ref{{ID: "PAIR-A", SHA: "bbb"}, {ID: "pair-a", SHA: "aaa"}}
	merged, unread := withMembers(seen, members)
	if len(merged) != 3 || merged[0].ID != "other" {
		t.Fatalf("merged %v", merged)
	}
	if !unread["PAIR-A"] || unread["pair-a"] || unread["other"] {
		t.Errorf("unread %v", unread)
	}
	for _, r := range merged {
		if r.ID == "PAIR-A" && r.SHA != "bbb" {
			t.Errorf("PAIR-A kept the wrong sha %q", r.SHA)
		}
	}
	if m, u := withMembers(seen, nil); len(m) != 3 || u != nil {
		t.Errorf("no members changed the list: %v %v", m, u)
	}
}

// caseGroups takes the listed refs that share a folded name with another name
// on either side, and leaves alone a plain ref whose sha moved since the fetch.
func TestCaseGroupsTakesOnlyNamesThatDifferInCase(t *testing.T) {
	seen := []lock.Ref{{ID: "x-1", SHA: "old"}, {ID: "x-2", SHA: "bbb"}, {ID: "X-3", SHA: "ccc"}}
	listed := []lock.Ref{
		{ID: "x-1", SHA: "new"},                          // renewed between the two calls
		{ID: "X-2", SHA: "bbb"}, {ID: "x-2", SHA: "aaa"}, // a pair on the remote
		{ID: "x-3", SHA: "ccc"}, // the local copy is under another case
		{ID: "x-4", SHA: "ddd"}, // claimed between the two calls
	}
	var got []string
	for _, r := range caseGroups(seen, listed) {
		got = append(got, r.ID)
	}
	if !slices.Equal(got, []string{"X-2", "x-2", "x-3"}) {
		t.Errorf("members %v", got)
	}
}
