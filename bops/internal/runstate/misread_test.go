package runstate

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// seedKey adds a run keyed key, with the given name field and one hold per
// id, to the clone's state file, as a bops before bops-1tym left it under a
// worktree root containing the run separator (bops-08bl).
func seedKey(t *testing.T, stateHome, key, name string, ids ...string) {
	t.Helper()
	file := stateFiles(t, stateHome)[0]
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	held := map[string]any{}
	for _, id := range ids {
		held[id] = map[string]any{"phase": "held"}
	}
	run := map[string]any{"id": "01SEEDEDRUN" + strings.ToUpper(name) + "0000000000", "machine": "m", "actor": "tester", "started_at": "2026-01-01T00:00:00Z", "held": held}
	if name != "" {
		run["name"] = name
	}
	doc["runs"].(map[string]any)[key] = run
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, out, 0o644); err != nil {
		t.Fatal(err)
	}
}

// A state key a bops before bops-1tym wrote for a worktree's own run under a
// root containing the run separator is reported by a sibling worktree's Open
// and by MisreadKeysAt, with the fix, and the state file is not touched
// (bops-08bl).
func TestMisreadKeyIsReportedAndLeftAlone(t *testing.T) {
	root, stateHome := repo(t)
	open(t, root, Read).Close()
	gone := filepath.Join(filepath.Dir(root), "gone#run=x") // never created: its holds read as stranded
	seedKey(t, stateHome, gone, "", "bead-2", "bead-1")
	before, err := os.ReadFile(stateFiles(t, stateHome)[0])
	if err != nil {
		t.Fatal(err)
	}

	at := func(dir string) []MisreadKey {
		k, err := MisreadKeysAt(dir)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	for name, get := range map[string]func() []MisreadKey{
		"Open":                           func() []MisreadKey { return open(t, root, Read).MisreadKeys() },
		"Open ReadOnly":                  func() []MisreadKey { return open(t, root, ReadOnly).MisreadKeys() },
		"MisreadKeysAt":                  func() []MisreadKey { return at(root) },
		"MisreadKeysAt from a subfolder": func() []MisreadKey { return at(filepath.Join(root, "sub")) },
	} {
		got := get()
		if len(got) != 1 {
			t.Fatalf("%s: want one misread key, got %+v", name, got)
		}
		k := got[0]
		if k.Key != gone || k.ReadAs != filepath.Join(filepath.Dir(root), "gone") || k.ReadName != "x" || k.RootExists {
			t.Errorf("%s: wrong key description: %+v", name, k)
		}
		if strings.Join(k.Holds, ",") != "bead-1,bead-2" {
			t.Errorf("%s: holds = %v, want them sorted", name, k.Holds)
		}
		w := k.Warning()
		for _, want := range []string{gone, "bead-1", "bead-2", "stranded", "bops release"} {
			if !strings.Contains(w, want) {
				t.Errorf("%s: warning lacks %q: %s", name, want, w)
			}
		}
		if strings.Contains(w, "git worktree move") {
			t.Errorf("%s: no worktree is left to move: %s", name, w)
		}
		if strings.Contains(w, "\n") {
			t.Errorf("%s: warning must be one line: %q", name, w)
		}
	}

	after, err := os.ReadFile(stateFiles(t, stateHome)[0])
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Errorf("reporting must not write the state file:\nbefore %s\nafter  %s", before, after)
	}
}

// When the prefix of the key is a live worktree, the holds read as its named
// run and a session there with BOPS_RUN set would adopt them: the report says
// so and the fix names that command.
func TestMisreadKeyOverALiveWorktreeNamesTheAdoption(t *testing.T) {
	root, stateHome := repo(t)
	live := worktree(t, root, "live")
	open(t, root, Read).Close()
	seedKey(t, stateHome, live+runSep+"x", "", "bead-1")

	got, err := MisreadKeysAt(root)
	if err != nil || len(got) != 1 {
		t.Fatalf("MisreadKeysAt = %+v, %v", got, err)
	}
	if !got[0].PrefixLive || got[0].RootExists {
		t.Errorf("the prefix %s exists and the root does not: %+v", live, got[0])
	}
	if w := got[0].Warning(); !strings.Contains(w, "BOPS_RUN=x") || !strings.Contains(w, "bops release") {
		t.Errorf("warning must name the adopting session's release: %s", w)
	}
}

// A run whose name field disagrees with its key's tail is not a named run of
// that key, and a tail that is no run name reads as the prefix's own run:
// neither advises a BOPS_RUN that could not reach the holds, and a value from
// the file never breaks the report's one line.
func TestMisreadKeyEdgeCases(t *testing.T) {
	root, stateHome := repo(t)
	live := worktree(t, root, "live")
	open(t, root, Read).Close()
	seedKey(t, stateHome, live+runSep+"x", "other", "bead-1")
	seedKey(t, stateHome, live+runSep+"bad name\nline", "", "bead-2")

	got, err := MisreadKeysAt(root)
	if err != nil || len(got) != 2 {
		t.Fatalf("MisreadKeysAt = %+v, %v", got, err)
	}
	for _, k := range got {
		w := k.Warning()
		if strings.Contains(w, "\n") {
			t.Errorf("warning must be one line: %q", w)
		}
		switch {
		case k.ReadName == "x":
			if !strings.Contains(w, "BOPS_RUN=x bops release") {
				t.Errorf("a name mismatch reads as run x of the prefix: %s", w)
			}
		case k.ReadName == "":
			// No run's key can equal this one, so with the prefix live nothing
			// owns the holds and no release reaches them until it is gone.
			if strings.Contains(w, "BOPS_RUN") || strings.Contains(w, "would adopt") || !strings.Contains(w, "no bops command can release them while") || !strings.Contains(w, "stranded") {
				t.Errorf("an unnamed tail under a live prefix is released only once the prefix is gone: %s", w)
			}
		default:
			t.Errorf("unexpected key %+v", k)
		}
	}
}

// A live prefix is not assumed to be a worktree of this clone, and moving it
// is said to strand its own holds; the beads named are capped.
func TestMisreadWarningAdviceAndCap(t *testing.T) {
	root, stateHome := repo(t)
	live := worktree(t, root, "live")
	open(t, root, Read).Close()
	var ids []string
	for i := 0; i < maxWarnedHolds+3; i++ {
		ids = append(ids, "bead-"+strings.Repeat("x", i+1))
	}
	seedKey(t, stateHome, live+runSep+"x", "", ids...)
	seedKey(t, stateHome, live+runSep+"bad name", "", "bead-1")

	got, err := MisreadKeysAt(root)
	if err != nil || len(got) != 2 {
		t.Fatalf("MisreadKeysAt = %+v, %v", got, err)
	}
	for _, k := range got {
		w := k.Warning()
		if !strings.Contains(w, "git worktree list") || !strings.Contains(w, "worktree of this clone") || !strings.Contains(w, "strands") {
			t.Errorf("a live prefix is checked, and moving it is said to strand holds: %s", w)
		}
		if len(k.Holds) > maxWarnedHolds {
			if !strings.Contains(w, " and 3 more") || strings.Contains(w, ids[maxWarnedHolds]) {
				t.Errorf("only the first %d holds are named, then the rest counted: %s", maxWarnedHolds, w)
			}
		} else if strings.Contains(w, " more") {
			t.Errorf("a short list is not capped: %s", w)
		}
	}
}

// A worktree that still sits under the "#run=" root is told to move, and
// bops doctor can report it there even though Open refuses the root.
func TestMisreadKeyOfAnExistingRootNamesTheMove(t *testing.T) {
	root, stateHome := repo(t)
	open(t, root, Read).Close()
	wt := filepath.Join(filepath.Dir(root), "wt#run=x")
	git(t, root, "worktree", "add", "-q", wt, "-b", "wt-sep")
	seedKey(t, stateHome, wt, "", "bead-1")

	got, err := MisreadKeysAt(wt)
	if err != nil || len(got) != 1 {
		t.Fatalf("MisreadKeysAt from the refused root = %+v, %v", got, err)
	}
	if !got[0].RootExists || got[0].PrefixLive {
		t.Errorf("root exists and its prefix does not: %+v", got[0])
	}
	if w := got[0].Warning(); !strings.Contains(w, "git worktree move") || !strings.Contains(w, "stranded") {
		t.Errorf("warning must name the move and the stranded release: %s", w)
	}
}

// A genuine named run, and a worktree's own run, are never reported, and a
// misread key that holds nothing is left out.
func TestMisreadKeysIgnoreOrdinaryRuns(t *testing.T) {
	root, stateHome := repo(t)
	t.Setenv("BOPS_RUN", "loop")
	s := open(t, root, Write)
	s.Run().Hold("bead-9")
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}
	s.Close()
	t.Setenv("BOPS_RUN", "")
	open(t, root, Read).Close()
	seedKey(t, stateHome, filepath.Join(filepath.Dir(root), "gone#run=y"), "") // holds nothing

	if got, err := MisreadKeysAt(root); err != nil || len(got) != 0 {
		t.Errorf("MisreadKeysAt = %+v, %v; want none", got, err)
	}
	if got := open(t, root, Read).MisreadKeys(); len(got) != 0 {
		t.Errorf("Store.MisreadKeys = %+v; want none", got)
	}
}

// A clone with no state file has nothing to report and is not an error.
func TestMisreadKeysAtWithNoStateFile(t *testing.T) {
	root, _ := repo(t)
	if got, err := MisreadKeysAt(root); err != nil || len(got) != 0 {
		t.Errorf("MisreadKeysAt = %+v, %v; want none", got, err)
	}
}
