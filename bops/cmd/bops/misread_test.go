package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// seedMisreadKey records, in the clone's state file, a worktree's own run
// keyed under a root containing "#run=" that holds one bead, as a bops before
// bops-1tym left it (bops-08bl). It returns the key and the file's bytes.
func seedMisreadKey(t *testing.T, state, clone string) (key string, file []byte) {
	t.Helper()
	s, err := runstate.Open(clone, runstate.Write)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	files, _ := filepath.Glob(filepath.Join(state, "bops", "*", "state.json"))
	if len(files) != 1 {
		t.Fatalf("state files %v", files)
	}
	b, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	key = filepath.Join(filepath.Dir(clone), "removed#run=x")
	doc["runs"].(map[string]any)[key] = map[string]any{
		"id": "01SEEDEDRUN00000000000000", "machine": "m", "actor": "tester", "started_at": "2026-01-01T00:00:00Z",
		"held": map[string]any{"bead-1": map[string]any{"phase": "held"}},
	}
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(files[0], out, 0o644); err != nil {
		t.Fatal(err)
	}
	return key, out
}

func misreadWarnings(t *testing.T, got []any, key string) []string {
	t.Helper()
	var out []string
	for _, w := range got {
		if s, _ := w.(string); strings.Contains(s, key) {
			out = append(out, s)
		}
	}
	return out
}

// doctor reports a state key an older bops wrote under a "#run=" root, with
// the fix, as a warning, and leaves the state file as it was (bops-08bl).
func TestDoctorReportsAMisreadRunStateKey(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	var key string
	var seeded []byte
	code, got := runDoctor(t, func(clone string) { key, seeded = seedMisreadKey(t, state, clone) })
	if code != exitVerdict {
		t.Fatalf("a warning must not fail doctor: exit %d: %v", code, got)
	}
	ws := misreadWarnings(t, got["warnings"].([]any), key)
	if len(ws) != 1 || !strings.Contains(ws[0], "bead-1") || !strings.Contains(ws[0], "bops release") || !strings.Contains(ws[0], "stranded") {
		t.Fatalf("warnings = %v", got["warnings"])
	}
	files, _ := filepath.Glob(filepath.Join(state, "bops", "*", "state.json"))
	if after, _ := os.ReadFile(files[0]); string(after) != string(seeded) {
		t.Errorf("doctor must not change the state file:\nbefore %s\nafter  %s", seeded, after)
	}
}

// A clone with no such key gets no such warning.
func TestDoctorHasNoMisreadKeyWarningElsewhere(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	_, got := runDoctor(t, nil)
	for _, w := range got["warnings"].([]any) {
		if strings.Contains(w.(string), "#run=") {
			t.Errorf("warning = %v", w)
		}
	}
}

// A state file doctor cannot read is a warning that the keys were not
// checked, not a failed check.
func TestDoctorWarnsWhenTheRunStateIsUnreadable(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	code, got := runDoctor(t, func(clone string) {
		s, err := runstate.Open(clone, runstate.Write)
		if err != nil {
			t.Fatal(err)
		}
		s.Close()
		files, _ := filepath.Glob(filepath.Join(state, "bops", "*", "state.json"))
		if len(files) != 1 {
			t.Fatalf("state files %v", files)
		}
		if err := os.WriteFile(files[0], []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
	})
	if code != exitVerdict {
		t.Fatalf("exit %d: %v", code, got)
	}
	found := false
	for _, w := range got["warnings"].([]any) {
		found = found || strings.Contains(w.(string), "not checked: ")
	}
	if !found {
		t.Errorf("warnings = %v", got["warnings"])
	}
}

// A command that opens run state twice reports a misread key once.
func TestOpeningRunStateTwiceReportsAMisreadKeyOnce(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	clone := t.TempDir()
	git(t, clone, "init", "-q")
	git(t, clone, "config", "user.email", "t@example.invalid")
	git(t, clone, "config", "user.name", "tester")
	git(t, clone, "commit", "-q", "--allow-empty", "-m", "init")
	seedMisreadKey(t, state, clone)

	saved := pushWarnings
	pushWarnings = nil
	t.Cleanup(func() { pushWarnings = saved })
	t.Chdir(clone)
	for i := 0; i < 2; i++ {
		_, store, err := newEnv(runstate.Read)
		if err != nil {
			t.Fatal(err)
		}
		store.Close()
	}
	if len(pushWarnings) != 1 {
		t.Errorf("warnings = %v, want the one report", pushWarnings)
	}
}

// A command's run state open in a sibling worktree adds the same report to
// the command's warnings, and changes nothing.
func TestOpeningRunStateReportsAMisreadKey(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	clone := t.TempDir()
	git(t, clone, "init", "-q")
	git(t, clone, "config", "user.email", "t@example.invalid")
	git(t, clone, "config", "user.name", "tester")
	git(t, clone, "commit", "-q", "--allow-empty", "-m", "init")
	key, seeded := seedMisreadKey(t, state, clone)

	saved := pushWarnings
	pushWarnings = nil
	t.Cleanup(func() { pushWarnings = saved })
	t.Chdir(clone)
	_, store, err := newEnv(runstate.Read)
	if err != nil {
		t.Fatal(err)
	}
	store.Close()
	if len(pushWarnings) != 1 || !strings.Contains(pushWarnings[0], key) || !strings.Contains(pushWarnings[0], "bead-1") {
		t.Errorf("warnings = %v", pushWarnings)
	}
	files, _ := filepath.Glob(filepath.Join(state, "bops", "*", "state.json"))
	if after, _ := os.ReadFile(files[0]); string(after) != string(seeded) {
		t.Errorf("opening must not change the state file:\nbefore %s\nafter  %s", seeded, after)
	}
}
