package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	bops "github.com/extremenelson/beads-ops/bops"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
	"github.com/extremenelson/beads-ops/bops/internal/manifest"
)

// runningAs makes this binary report v for the rest of the test.
func runningAs(t *testing.T, v string) {
	t.Helper()
	old := runningVersion
	runningVersion = func() string { return v }
	t.Cleanup(func() { runningVersion = old })
}

// runDoc runs a command with --json and decodes its document.
func runDoc(t *testing.T, args ...string) (int, map[string]any, string) {
	t.Helper()
	stdout, _ := os.CreateTemp(t.TempDir(), "out")
	stderr, _ := os.CreateTemp(t.TempDir(), "err")
	code := run(append(args, "--json"), stdout, stderr)
	b, _ := os.ReadFile(stdout.Name())
	e, _ := os.ReadFile(stderr.Name())
	got := map[string]any{}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("%v: stdout is not JSON: %v: %s", args, err, b)
	}
	return code, got, string(e)
}

// A write by a bops older than min_bops is refused before it touches the
// ledger or the lock, with a stable code and the upgrade command (bops-n4r).
func TestMinBopsRefusesWrites(t *testing.T) {
	for _, args := range [][]string{{"claim", "x-1"}, {"release", "x-1", "--reason", "done"}, {"land", "x-1", "--ref", "r", "--sha", "s"}, {"sync"}, {"sweep", "--dry-run=false"}, {"reap", "--dry-run=false"}, {"gc", "--dry-run=false"}, {"session-start"}} {
		t.Run(args[0], func(t *testing.T) {
			configDir(t, `{"min_bops":"0.6.0"}`)
			runningAs(t, "v0.5.1")
			code, got, _ := runDoc(t, args...)
			if code != exitCantRun || got["ok"] != false || got["code"] != lock.CodeTooOld {
				t.Fatalf("exit %d, ok %v, code %v; want exit 1, ok false, code %s", code, got["ok"], got["code"], lock.CodeTooOld)
			}
			if e := fmt.Sprint(got["error"]); !strings.Contains(e, "this bops is v0.5.1, older than min_bops 0.6.0") || !strings.Contains(e, "go install "+bopsModule+"/cmd/bops@v0.6.0") {
				t.Errorf("error = %s, want the versions and the install command", e)
			}
		})
	}
}

func TestMinBopsRefusesSessionStartAsHookOutput(t *testing.T) {
	configDir(t, `{"min_bops":"0.6.0"}`)
	runningAs(t, "v0.5.1")
	stdout, _ := os.CreateTemp(t.TempDir(), "out")
	stderr, _ := os.CreateTemp(t.TempDir(), "err")
	code := run([]string{"session-start", "--hook-json"}, stdout, stderr)
	b, _ := os.ReadFile(stdout.Name())
	if code != exitVerdict || !strings.Contains(string(b), "hookSpecificOutput") || !strings.Contains(string(b), lock.CodeTooOld) {
		t.Fatalf("exit %d, stdout %s; want exit 0 hook output naming %s", code, b, lock.CodeTooOld)
	}
}

// A read still answers, with the floor as a warning in its document.
func TestMinBopsWarnsOnReads(t *testing.T) {
	configDir(t, `{"min_bops":"0.6.0"}`)
	runningAs(t, "v0.5.1")
	_, got, _ := runDoc(t, "next")
	if got["code"] == lock.CodeTooOld {
		t.Fatalf("a read was refused: %v", got)
	}
	if ws := fmt.Sprint(got["warnings"]); !strings.Contains(ws, "older than min_bops 0.6.0") {
		t.Errorf("warnings = %s, want the min_bops warning", ws)
	}
}

// A preview-only command's dry run (sweep, reap and gc, which serve-mcp
// serves read-only) answers with the read warning, from the CLI and from the
// argv the MCP tool builds; a real run, or any --dry-run that is not plainly
// true, is still refused.
func TestMinBopsGatesPreviewsAsReads(t *testing.T) {
	m, err := manifest.Parse(bops.ManifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"sweep", "reap", "gc"} {
		c, _ := m.Lookup(name)
		viaMCP := map[string][]string{}
		for label, args := range map[string]map[string]any{"mcp-default": nil, "mcp-true": {"dry-run": true}, "mcp-null": {"dry-run": nil}} {
			argv, _, err := mcpArgv(c, args)
			if err != nil {
				t.Fatalf("%s %s: %v", name, label, err)
			}
			viaMCP[label] = argv[1 : len(argv)-1] // drop the name and the --json runDoc adds
		}
		previews := map[string][]string{"default": nil, "bare": {"--dry-run"}, "single-dash": {"-dry-run"}, "true": {"--dry-run=true"}, "one": {"-dry-run=1"}, "T": {"--dry-run=T"}}
		maps.Copy(previews, viaMCP)
		for label, args := range previews {
			t.Run(name+"/"+label, func(t *testing.T) {
				configDir(t, `{"min_bops":"0.6.0","lock":{"mode":"none"}}`)
				runningAs(t, "v0.5.1")
				_, got, _ := runDoc(t, append([]string{name}, args...)...)
				if got["code"] == lock.CodeTooOld {
					t.Fatalf("a dry run was refused: %v", got)
				}
				if ws := fmt.Sprint(got["warnings"]); !strings.Contains(ws, "older than min_bops 0.6.0") || !strings.Contains(ws, "every write is refused") {
					t.Errorf("warnings = %s, want the read's min_bops warning", ws)
				}
			})
		}
		for label, args := range map[string][]string{
			"false": {"--dry-run=false"}, "single-dash": {"-dry-run=false"}, "zero": {"--dry-run=0"}, "bad": {"--dry-run=maybe"}, "empty": {"--dry-run="},
			"last-true": {"--dry-run=false", "--dry-run=true"}, "last-false": {"--dry-run", "--dry-run=false"}, "after-positional": {"x", "--dry-run=false"},
		} {
			t.Run(name+"/refused-"+label, func(t *testing.T) {
				configDir(t, `{"min_bops":"0.6.0","lock":{"mode":"none"}}`)
				runningAs(t, "v0.5.1")
				code, got, _ := runDoc(t, append([]string{name}, args...)...)
				if code != exitCantRun || got["code"] != lock.CodeTooOld {
					t.Fatalf("exit %d, code %v; want exit 1 and %s", code, got["code"], lock.CodeTooOld)
				}
			})
		}
	}
	// A write with no preview is not let through by a --dry-run it does not take.
	configDir(t, `{"min_bops":"0.6.0"}`)
	runningAs(t, "v0.5.1")
	if _, got, _ := runDoc(t, "claim", "x-1", "--dry-run"); got["code"] != lock.CodeTooOld {
		t.Errorf("claim --dry-run: code %v, want %s", got["code"], lock.CodeTooOld)
	}
}

// At or above the floor, and with no version to compare, nothing changes.
func TestMinBopsLetsMetAndUnversionedBuildsRun(t *testing.T) {
	for _, v := range []string{"v0.6.0", "v0.7.1", "dev"} {
		t.Run(v, func(t *testing.T) {
			configDir(t, `{"min_bops":"0.6.0"}`)
			runningAs(t, v)
			_, got, _ := runDoc(t, "claim", "x-1")
			if got["code"] == lock.CodeTooOld {
				t.Fatalf("bops %s was refused: %v", v, got)
			}
			_, got, _ = runDoc(t, "next")
			if ws := fmt.Sprint(got["warnings"]); strings.Contains(ws, "min_bops") {
				t.Errorf("bops %s: warnings = %s, want none about min_bops", v, ws)
			}
		})
	}
}

func TestMinBopsCheck(t *testing.T) {
	if c, w := minBopsCheck("", "v0.1.0"); c != nil || w != "" {
		t.Errorf("no min_bops: %v, %q; want nothing", c, w)
	}
	if c, _ := minBopsCheck("0.6.0", "v0.5.1"); c == nil || c.Status != lock.CheckFail || c.Code != lock.CodeTooOld || !strings.Contains(c.Next, "@v0.6.0") {
		t.Errorf("older: %+v, want a failed bops_version check with the install command", c)
	}
	if c, _ := minBopsCheck("0.6.0", "v0.6.0"); c == nil || c.Status != lock.CheckOK {
		t.Errorf("met: %+v, want an ok check", c)
	}
	if c, w := minBopsCheck("0.6.0", "dev"); c != nil || !strings.Contains(w, "cannot be checked") {
		t.Errorf("dev: %v, %q; want only a warning", c, w)
	}
}

// doctor lists the failed bops_version check among its checks.
func TestDoctorFailsBelowMinBops(t *testing.T) {
	configDir(t, `{"min_bops":"0.6.0","lock":{"mode":"none"}}`)
	runningAs(t, "v0.5.1")
	code, got, _ := runDoc(t, "doctor")
	if code != exitCantRun || got["code"] != lock.CodeTooOld {
		t.Fatalf("exit %d, code %v; want exit 1 and %s", code, got["code"], lock.CodeTooOld)
	}
	if f := fmt.Sprint(got["failed"]); !strings.Contains(f, "bops_version") {
		t.Errorf("failed = %s, want bops_version", f)
	}
}

// A read or preview by a bops older than min_bops leaves the run state file
// byte-identical: it records no run and stamps no older file, so it cannot
// drop fields only a newer bops knows. With no file, it creates none. Each
// read still answers in full (a stub bd answers the ledger calls), so none
// trips over the refused state write. The same file is rewritten by a bops
// that meets the floor, so the comparison would see a write. reap and gc
// need the claim lock, which lock.mode none refuses after run state is open,
// so for them only the state file is compared.
func TestMinBopsReadsLeaveRunStateAlone(t *testing.T) {
	reads := [][]string{{"next"}, {"stale"}, {"status"}, {"lint", "x-1"}, {"gates", "x-1"}, {"deps", "x-1"}, {"sweep"}, {"reap", "--dry-run"}, {"gc", "--dry-run=true"}}
	needLock := map[string]bool{"reap": true, "gc": true}
	stateFiles := func(t *testing.T) []string {
		t.Helper()
		files, _ := filepath.Glob(filepath.Join(os.Getenv("XDG_STATE_HOME"), "bops", "*", "state.json"))
		return files
	}
	// No run for this clone, an older version, and a field this bops does
	// not know: a Read open would rewrite each.
	older := `{"version":5,"runs":{"/elsewhere":{"id":"SIB","machine":"m","actor":"b","started_at":"2026-11-09T00:00:00Z","held":{"x-2":{"sha":"bbb","phase":"held","release_run":"R","release_op":"O","from_a_newer_bops":"keep"}}}}}`
	stub := `#!/bin/sh
case "$1" in
show) echo '[{"id":"x-1","title":"t","acceptance_criteria":"ac","status":"open","issue_type":"task","labels":[]}]' ;;
list) if [ "$2" = --all ]; then echo '[{"id":"x-1","title":"t","status":"open","issue_type":"task"}]'; else echo '[]'; fi ;;
*) echo '[]' ;;
esac
`
	for _, args := range reads {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			configDir(t, `{"min_bops":"0.6.0","lock":{"mode":"none"}}`)
			bin := t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, "bd"), []byte(stub), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			answers := func(t *testing.T, v string) {
				t.Helper()
				runningAs(t, v)
				code, got, _ := runDoc(t, args...)
				if needLock[args[0]] {
					if got["code"] == lock.CodeTooOld {
						t.Fatalf("bops %s: refused: %v", v, got)
					}
					return
				}
				if code != exitVerdict || got["ok"] == false {
					t.Fatalf("bops %s: exit %d, %v; want a full answer", v, code, got)
				}
			}
			answers(t, "v0.5.1")
			if files := stateFiles(t); len(files) != 0 {
				t.Fatalf("with no state file, it created %v", files)
			}

			answers(t, "v0.6.0")
			files := stateFiles(t)
			if len(files) != 1 {
				t.Fatalf("state files %v, want one", files)
			}
			path := files[0]
			if err := os.WriteFile(path, []byte(older), 0o600); err != nil {
				t.Fatal(err)
			}
			runningAs(t, "v0.5.1")
			_, got, _ := runDoc(t, args...)
			if ws := fmt.Sprint(got["warnings"]); !strings.Contains(ws, "older than min_bops 0.6.0") {
				t.Fatalf("warnings = %s, want the min_bops warning", ws)
			}
			answers(t, "v0.5.1")
			if b, err := os.ReadFile(path); err != nil || string(b) != older {
				t.Fatalf("the state file must be byte-identical: %v\n%s", err, b)
			}

			answers(t, "v0.6.0")
			if b, _ := os.ReadFile(path); string(b) == older {
				t.Fatalf("a bops meeting min_bops left the file as it was, so this test cannot see a write")
			}
		})
	}
}
