package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
)

// history takes at most one bead id. An empty one (an unset shell variable)
// is refused, never read as the whole ledger.
func TestHistoryUsage(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("PATH", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, args := range [][]string{{"a-1", "a-2"}, {""}, {"--limit", "-1"}, {"--since=-1h"}, {"--since", "yesterday"}, {"../x"}} {
		if code, _, e := runHistory(t, args...); code != exitUsage {
			t.Errorf("bops history %q: exit %d, stderr %q", args, code, e)
		}
	}
}

// history leaves no run state behind.
func TestHistoryWritesNoState(t *testing.T) {
	configDir(t, `{"lock":{"mode":"none"}}`)
	bin := t.TempDir()
	stub := `#!/bin/sh
case "$1" in
comments) printf '%s' '[{"id":"1","created_at":"2027-01-02T18:00:00Z","text":"bops:claimed run=R actor=A machine=m"},{"id":"2","created_at":"2027-01-02T18:01:00Z","text":"bops:released run=R reason=scope op=1"}]' ;;
*) echo "unexpected: $*" >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "bd"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	code, _, e := runHistory(t, "x-1", "--json")
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, e)
	}
	if files, _ := filepath.Glob(filepath.Join(os.Getenv("XDG_STATE_HOME"), "bops", "*", "state.json")); len(files) != 0 {
		t.Errorf("history wrote run state: %v", files)
	}
}

// The table shows ledger text in a form that cannot forge a column, a line
// or an escape sequence, and printKV leaves the events to it.
func TestHistoryTable(t *testing.T) {
	out := &intent.HistoryOut{Warnings: []string{}, Events: []intent.Event{
		{ID: "x-1", Event: "claimed", Run: "R", Actor: "A\x1b[31m\tB\nx-9", Machine: "m", Takeover: "R-0"},
		{ID: "x-1", Event: "released", Run: "R", Reason: "scope"},
	}}
	f, _ := os.CreateTemp(t.TempDir(), "out")
	printKV(f, out)
	historyTable(f, out)
	b, _ := os.ReadFile(f.Name())
	text := string(b)
	if strings.Contains(text, "events=") || strings.ContainsAny(text, "\x1b\t") || strings.Contains(text, "\nx-9") ||
		!strings.Contains(text, "invalid-actor:") || !strings.Contains(text, "takeover=R-0") || !strings.Contains(text, "reason=scope") {
		t.Errorf("got %q", text)
	}
	if n := strings.Count(text, "\n"); n != 5 { // omitted, warnings, the header and a line per event
		t.Errorf("%d lines, want 5: %q", n, text)
	}
}

func runHistory(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	stdout, _ := os.CreateTemp(t.TempDir(), "out")
	stderr, _ := os.CreateTemp(t.TempDir(), "err")
	code := run(append([]string{"history"}, args...), stdout, stderr)
	o, _ := os.ReadFile(stdout.Name())
	e, _ := os.ReadFile(stderr.Name())
	return code, string(o), string(e)
}
