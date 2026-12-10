package lock

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

func ids(refs []Ref) []string {
	out := make([]string, 0, len(refs))
	for _, r := range refs {
		out = append(out, r.ID)
	}
	return out
}

// Of a group of names that differ only in case, the one the local copy keeps
// comes first: a valid bead id before an invalid name, then the lowest name.
// A group of three keeps one and lists the other two; names that do not
// collide are in no group (bops-tmon).
func TestCollidingGroupsKeepsAValidIDFirst(t *testing.T) {
	sha := strings.Repeat("a", 40)
	refs := []Ref{
		{ID: "bad;ref", SHA: sha}, {ID: "Bad;ref", SHA: sha}, // two invalid names
		{ID: "x-1", SHA: sha}, {ID: "X-1", SHA: sha}, {ID: "X-1.lock", SHA: sha}, {ID: "x-1.LOCK", SHA: sha}, // a valid pair, an invalid pair
		{ID: "y-2", SHA: sha},                                               // alone
		{ID: "a;b", SHA: sha}, {ID: "A;B", SHA: sha}, {ID: "a;B", SHA: sha}, // a group of three
	}
	groups := collidingGroups(refs)
	var got [][]string
	for _, g := range groups {
		got = append(got, ids(g))
	}
	want := [][]string{
		{"A;B", "a;B", "a;b"},
		{"Bad;ref", "bad;ref"},
		{"X-1", "x-1"},
		{"x-1.LOCK", "X-1.lock"}, // "X-1.lock" ends in .lock, which git refuses, so the valid name leads
	}
	if len(got) != len(want) {
		t.Fatalf("groups %v, want %v", got, want)
	}
	for i := range want {
		if !slices.Equal(got[i], want[i]) {
			t.Errorf("group %d = %v, want %v", i, got[i], want[i])
		}
	}
	if c := Colliding(refs); len(c) != 9 || !slices.IsSortedFunc(c, func(a, b Ref) int { return strings.Compare(a.ID, b.ID) }) {
		t.Errorf("Colliding = %v", ids(c))
	}
	if c := Colliding([]Ref{{ID: "x-1"}, {ID: "y-2"}}); len(c) != 0 {
		t.Errorf("names that do not collide: %v", ids(c))
	}
}

// A valid id outranks an invalid one in its group whatever the byte order:
// "z-1.LOCK" (valid) is kept over "Z-1.lock" (invalid, though lower in bytes).
func TestCollidingGroupsPrefersAValidIDOverALowerInvalidName(t *testing.T) {
	sha := strings.Repeat("b", 40)
	if isID("Z-1.lock") || !isID("z-1.LOCK") {
		t.Fatal("the fixture's validity assumption changed")
	}
	groups := collidingGroups([]Ref{{ID: "Z-1.lock", SHA: sha}, {ID: "z-1.LOCK", SHA: sha}})
	if len(groups) != 1 || groups[0][0].ID != "z-1.LOCK" {
		t.Errorf("groups %v", groups)
	}
}

// CollisionText shows the first maxCollisionNames names, then how many more,
// each as ShowID shows it, never raw.
func TestCollisionTextCutsAfterThreeNames(t *testing.T) {
	var refs []Ref
	for _, n := range []string{"A;1", "a;1", "B;2", "b;2", "C;3"} {
		refs = append(refs, Ref{ID: n})
	}
	got := CollisionText(refs...)
	if !strings.Contains(got, "and 2 more") || strings.Contains(got, "A;1") || strings.Contains(got, "b;2") {
		t.Errorf("text %q", got)
	}
	if !strings.Contains(got, `invalid-id:A\x3b1`) || !strings.Contains(got, "differ only in letter case") {
		t.Errorf("text %q", got)
	}
	if short := CollisionText(refs[:2]...); strings.Contains(short, "more") {
		t.Errorf("a short list was cut: %q", short)
	}
}

type lsRemoteGit struct {
	stdout string
	err    error
}

func (g lsRemoteGit) Run(_ context.Context, c Cmd) (Output, error) {
	if c.Args[0] != "ls-remote" {
		return Output{}, errors.New("unexpected " + c.Args[0])
	}
	return Output{Stdout: g.stdout, Stderr: "fatal: unable to access remote"}, g.err
}

// Listed reads name and sha from ls-remote and ignores a line that is not a
// claim ref at a full sha; a failed call is an error naming no ref.
func TestListedIgnoresMalformedLinesAndReportsFailure(t *testing.T) {
	sha := strings.Repeat("c", 40)
	out := sha + "\trefs/bops/claims/x-1\n" +
		"nothing here\n" +
		sha + "\trefs/heads/x-2\n" + // another namespace
		"abc\trefs/bops/claims/x-3\n" + // not a full sha
		strings.Repeat("D", 40) + "\trefs/bops/claims/x-4\n" + // upper case hex is not a sha
		sha + "\trefs/bops/claims/Bad;ref\n"
	l := &Lock{Git: lsRemoteGit{stdout: out}}
	refs, err := l.Listed(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(refs); !slices.Equal(got, []string{"x-1", "Bad;ref"}) || refs[0].SHA != sha {
		t.Errorf("refs %v", refs)
	}
	l = &Lock{Git: lsRemoteGit{err: errors.New("exit status 128")}}
	if _, err := l.Listed(context.Background()); err == nil || CodeOf(err) != CodeUnreachable {
		t.Errorf("failed ls-remote: %v (code %q)", err, CodeOf(err))
	}
}

// FetchPartial with no case-only pair on the remote is a plain fetch and
// returns no members; with a pair it leaves the extra name out by a negative
// refspec and returns every member.
func TestFetchPartialExcludesTheExtraNameOfEachPair(t *testing.T) {
	sha := strings.Repeat("e", 40)
	var fetched []string
	g := &fetchRecorder{ls: sha + "\trefs/bops/claims/X-1\n" + sha + "\trefs/bops/claims/x-1\n" + sha + "\trefs/bops/claims/y-2\n", fetched: &fetched}
	l := &Lock{Git: g}
	members, err := l.FetchPartial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(members); !slices.Equal(got, []string{"X-1", "x-1"}) {
		t.Errorf("members %v", got)
	}
	if !slices.Contains(fetched, "^refs/bops/claims/x-1") || slices.Contains(fetched, "^refs/bops/claims/X-1") || slices.Contains(fetched, "^refs/bops/claims/y-2") {
		t.Errorf("fetch args %v", fetched)
	}
	g.ls = sha + "\trefs/bops/claims/y-2\n"
	fetched = nil
	members, err = l.FetchPartial(context.Background())
	if err != nil || len(members) != 0 || slices.ContainsFunc(fetched, func(a string) bool { return strings.HasPrefix(a, "^") }) {
		t.Errorf("no pair: members %v, err %v, args %v", members, err, fetched)
	}
}

type fetchRecorder struct {
	ls      string
	fetched *[]string
}

func (g *fetchRecorder) Run(_ context.Context, c Cmd) (Output, error) {
	switch c.Args[0] {
	case "ls-remote":
		return Output{Stdout: g.ls}, nil
	case "fetch":
		*g.fetched = append([]string(nil), c.Args...)
		return Output{}, nil
	}
	return Output{}, errors.New("unexpected " + c.Args[0])
}
