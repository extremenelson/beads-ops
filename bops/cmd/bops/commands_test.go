package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/extremenelson/beads-ops/bops"
	"github.com/extremenelson/beads-ops/bops/internal/bdx"
	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
	"github.com/extremenelson/beads-ops/bops/internal/manifest"
	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

func emitted(t *testing.T, result any, err error) (int, map[string]any) {
	t.Helper()
	m, perr := manifest.Parse(bops.ManifestJSON)
	if perr != nil {
		t.Fatal(perr)
	}
	out, cerr := os.CreateTemp(t.TempDir(), "out")
	if cerr != nil {
		t.Fatal(cerr)
	}
	stderr, cerr := os.CreateTemp(t.TempDir(), "err")
	if cerr != nil {
		t.Fatal(cerr)
	}
	code := emit(m, "claim", true, result, err, out, stderr)
	b, rerr := os.ReadFile(out.Name())
	if rerr != nil {
		t.Fatal(rerr)
	}
	got := map[string]any{}
	if jerr := json.Unmarshal(b, &got); jerr != nil {
		t.Fatalf("%v: %s", jerr, b)
	}
	return code, got
}

func TestEmitExitCodes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		result  any
		err     error
		code    int
		ok      bool
		errCode string
	}{
		{"claimed", &intent.ClaimOut{Outcome: intent.OutcomeClaimed}, nil, exitVerdict, true, ""},
		{"held", &intent.ClaimOut{Outcome: intent.OutcomeHeld}, nil, exitVerdict, true, ""},
		{"lost", &intent.ClaimOut{Outcome: intent.OutcomeLost}, nil, exitNegative, false, ""},
		{"refused", &intent.ClaimOut{Outcome: intent.OutcomeRefused}, nil, exitNegative, false, ""},
		{"released", &intent.ReleaseOut{Outcome: intent.OutcomeReleased}, nil, exitVerdict, true, ""},
		{"release lost", &intent.ReleaseOut{Outcome: intent.OutcomeLost}, nil, exitNegative, false, ""},
		{"unreachable", &intent.ClaimOut{Outcome: intent.OutcomeUnreachable}, &lock.Error{Code: lock.CodeUnreachable, Err: errors.New("no")}, exitCantRun, false, lock.CodeUnreachable},
		{"nil result with error", (*intent.ClaimOut)(nil), errors.New("bad"), exitCantRun, false, ""},
		{"session-start after a failed sync", &intent.SessionStartOut{Mine: []string{"x-1"}}, errors.New("sync failed"), exitCantRun, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, got := emitted(t, tc.result, tc.err)
			if code != tc.code || got["ok"] != tc.ok {
				t.Errorf("code=%d ok=%v, want %d %v", code, got["ok"], tc.code, tc.ok)
			}
			if r, ok := tc.result.(*intent.SessionStartOut); ok && r != nil {
				if mine, _ := got["mine"].([]any); len(mine) != 1 {
					t.Errorf("a failed sync must still print the document: %v", got)
				}
			}
			if c, _ := got["code"].(string); c != tc.errCode {
				t.Errorf("code field = %q, want %q", c, tc.errCode)
			}
		})
	}
}

func TestEmitScrubsCredentials(t *testing.T) {
	_, got := emitted(t, (*intent.ClaimOut)(nil), errors.New("fatal: unable to access 'https://user:s3cret@example.invalid/r'"))
	if strings.Contains(got["error"].(string), "s3cret") {
		t.Errorf("error = %v", got["error"])
	}
}

// A server's terminal control sequences in git's stderr stay out of the
// error a person or agent prints.
func TestEmitScrubsControlSequences(t *testing.T) {
	_, got := emitted(t, (*intent.ClaimOut)(nil), errors.New("exit status 1: remote: \x1b[1;31mERROR\x1b[m \x1b]8;;https://evil.invalid\x07x\x1b]8;;\x07 ok\rremote: HIDDEN"))
	if e := got["error"].(string); e != "exit status 1: remote: ERROR x ok\nremote: HIDDEN" {
		t.Errorf("error = %q", e)
	}
}

func TestBudgets(t *testing.T) {
	for name, min := range map[string]time.Duration{"claim": time.Minute, "release": time.Minute, "note": time.Minute, "session-start": time.Minute, "sync": 2 * time.Minute, "sweep": 5 * time.Minute, "doctor": time.Minute} {
		if budget(name) < min {
			t.Errorf("%s budget = %v", name, budget(name))
		}
	}
	if budget("next") != 30*time.Second {
		t.Errorf("next budget = %v", budget("next"))
	}
}

// Every tier is pinned to its exact value. TestBudgets asserts only lower
// bounds, so on its own it would pass a command that fell back to the 60s
// that cut off a 2m42s dolt push and sent us here. A command that can reach
// a dolt push, its own or one settling a release left pending, belongs in the
// 5m arm; a command that cannot stays short so a hook fails fast.
func TestBudgetTiers(t *testing.T) {
	for name, want := range map[string]time.Duration{
		// Reaches a dolt push.
		"sweep":   5 * time.Minute,
		"reap":    5 * time.Minute,
		"gc":      5 * time.Minute,
		"sync":    5 * time.Minute,
		"claim":   5 * time.Minute,
		"release": 5 * time.Minute,
		"land":    5 * time.Minute,
		"note":    5 * time.Minute,
		"renew":   5 * time.Minute,
		// Cannot.
		"session-start": time.Minute,
		"doctor":        time.Minute,
		"status":        time.Minute,
		// Everything else. version takes ctx, so its budget is live; guard's is
		// not, since main.go takes the budget at line 100 but hands cmdGuard no
		// context at 106. Pinned anyway: a hook on every Bash call must stay in
		// the short arm whether or not the deadline is read.
		"next":          30 * time.Second,
		"stale":         30 * time.Second,
		"lint":          30 * time.Second,
		"gates":         30 * time.Second,
		"deps":          30 * time.Second,
		"history":       30 * time.Second,
		"guard":         30 * time.Second,
		"version":       30 * time.Second,
		"no-such-thing": 30 * time.Second,
	} {
		if got := budget(name); got != want {
			t.Errorf("budget(%q) = %v, want %v", name, got, want)
		}
	}
}

// Every command the manifest declares has a tier, and the tier follows the
// manifest's own kind: a write mutates the ledger, a ledger write ends in a
// dolt push, so a write needs the push tier, and a read cannot push, so it
// stays short. TestBudgetTiers pins the names bops has today; this pins the
// rule, so a command added later cannot quietly take the 30s default. It fails
// in the direction that matters: a new write with no tier is the bug this
// change fixes, while a new read in the short arm is already correct.
func TestBudgetTierMatchesManifestKind(t *testing.T) {
	m, err := manifest.Parse(bops.ManifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range m.Commands {
		got := budget(c.Name)
		if c.Kind == "write" {
			if got != 5*time.Minute {
				t.Errorf("budget(%q) = %v, want 5m: kind=write reaches a dolt push", c.Name, got)
			}
			continue
		}
		if got > time.Minute {
			t.Errorf("budget(%q) = %v, want <= 1m: kind=%s reaches no push", c.Name, got, c.Kind)
		}
	}
}

func TestNoteTextFromStdin(t *testing.T) {
	got, err := noteText("", strings.NewReader("from stdin\n\nNEXT: x"), false)
	if err != nil || got != "from stdin\n\nNEXT: x" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestNoteTextFromFileIgnoresStdin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "note.txt")
	if err := os.WriteFile(path, []byte("from file"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := noteText(path, strings.NewReader("from stdin"), true)
	if err != nil || got != "from file" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestNoteTextMissingFile(t *testing.T) {
	if _, err := noteText(filepath.Join(t.TempDir(), "nope"), strings.NewReader(""), true); err == nil {
		t.Fatal("want an error for a missing file")
	}
}

func TestNoteTextRefusesATerminal(t *testing.T) {
	if _, err := noteText("", strings.NewReader(""), true); err == nil {
		t.Fatal("want an error rather than waiting on a terminal")
	}
}

// failReader fails the test if anything reads it: release with no --file must
// leave stdin alone, since a caller's stdin may be a pipe that never closes.
type failReader struct{ t *testing.T }

func (r failReader) Read([]byte) (int, error) {
	r.t.Error("stdin read without --file -")
	return 0, io.EOF
}

func TestReleaseTextIsOptionalAndLeavesStdinAlone(t *testing.T) {
	got, err := releaseText("", failReader{t})
	if err != nil || got != "" {
		t.Fatalf("%q, %v", got, err)
	}
}

func TestReleaseTextFromStdinWithDash(t *testing.T) {
	got, err := releaseText("-", strings.NewReader("BLOCKER: x"))
	if err != nil || got != "BLOCKER: x" {
		t.Fatalf("%q, %v", got, err)
	}
}

func TestReleaseTextFromFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "why")
	if err := os.WriteFile(path, []byte("from file"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := releaseText(path, failReader{t})
	if err != nil || got != "from file" {
		t.Fatalf("%q, %v", got, err)
	}
	if _, err := releaseText(filepath.Join(t.TempDir(), "nope"), failReader{t}); err == nil {
		t.Fatal("missing file should fail")
	}
}

// An empty --file is a mistake, refused before the run state or the ledger is
// touched, as an empty note is.
func TestReleaseRefusesAnEmptyTextFile(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("PATH", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	stdout, _ := os.CreateTemp(t.TempDir(), "out")
	stderr, _ := os.CreateTemp(t.TempDir(), "err")
	code := run([]string{"release", "x-1", "--reason", "blocked", "--file", path, "--json"}, stdout, stderr)
	b, _ := os.ReadFile(stdout.Name())
	if code != exitCantRun || !strings.Contains(string(b), "release text is empty") {
		t.Fatalf("exit %d: %s", code, b)
	}
}

// release --drop-hold refuses --file and --op-id before the run state or the
// ledger is touched, and parses its flag in any position (bops-3cue).
func TestReleaseDropHoldRefusesFileAndOpID(t *testing.T) {
	for name, args := range map[string][]string{
		"file":          {"release", "x-1", "--reason", "abandoned", "--drop-hold", "--file", "why.txt", "--json"},
		"op-id":         {"release", "x-1", "--reason", "abandoned", "--drop-hold", "--op-id", "op-1", "--json"},
		"flag after id": {"release", "x-1", "--drop-hold", "--reason=abandoned", "--file=why.txt", "--json"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("PATH", t.TempDir())
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			stdout, _ := os.CreateTemp(t.TempDir(), "out")
			stderr, _ := os.CreateTemp(t.TempDir(), "err")
			code := run(args, stdout, stderr)
			b, _ := os.ReadFile(stdout.Name())
			if code != exitCantRun || !strings.Contains(string(b), "--drop-hold takes no --file or --op-id") {
				t.Fatalf("exit %d: %s", code, b)
			}
		})
	}
}

// release --drop-hold without --reason, or with an id missing, is a usage
// error, and the usage line names the flag.
func TestReleaseDropHoldUsage(t *testing.T) {
	for name, args := range map[string][]string{
		"no reason": {"release", "x-1", "--drop-hold"},
		"no id":     {"release", "--reason", "abandoned", "--drop-hold"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("PATH", t.TempDir())
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			stdout, _ := os.CreateTemp(t.TempDir(), "out")
			stderr, _ := os.CreateTemp(t.TempDir(), "err")
			code := run(args, stdout, stderr)
			b, _ := os.ReadFile(stderr.Name())
			if code != exitUsage || !strings.Contains(string(b), "[--drop-hold]") {
				t.Fatalf("exit %d: %s", code, b)
			}
		})
	}
}

func TestResolveVersion(t *testing.T) {
	built := func(v string) *debug.BuildInfo {
		i := &debug.BuildInfo{}
		i.Main.Version = v
		return i
	}
	for _, tc := range []struct {
		stamped string
		info    *debug.BuildInfo
		want    string
	}{
		{"1.2.3", built("v9.9.9"), "1.2.3"},
		{"dev", built("v0.1.0"), "v0.1.0"},
		{"dev", built("(devel)"), "dev"},
		{"dev", built(""), "dev"},
		{"dev", nil, "dev"},
	} {
		if got := resolveVersion(tc.stamped, tc.info); got != tc.want {
			t.Errorf("resolveVersion(%q, %+v) = %q, want %q", tc.stamped, tc.info, got, tc.want)
		}
	}
}

func TestParseAnyOrder(t *testing.T) {
	for _, args := range [][]string{
		{"x-1", "--reason", "done", "--force"},
		{"--reason", "done", "--force", "x-1"},
		{"--force", "x-1", "--reason=done"},
	} {
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		reason := fs.String("reason", "", "")
		force := fs.Bool("force", false, "")
		if err := parseAnyOrder(fs, args); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if fs.NArg() != 1 || fs.Arg(0) != "x-1" || *reason != "done" || !*force {
			t.Errorf("%v: id=%v reason=%q force=%v", args, fs.Args(), *reason, *force)
		}
	}
}

func TestParseAnyOrderKeepsExtraArguments(t *testing.T) {
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	fs.Bool("force", false, "")
	if err := parseAnyOrder(fs, []string{"x-1", "--force", "x-2"}); err != nil {
		t.Fatal(err)
	}
	if fs.NArg() != 2 {
		t.Errorf("extra arguments must stay visible so usage fails: %v", fs.Args())
	}
}

func TestParseAnyOrderRejectsUnknownFlag(t *testing.T) {
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	if err := parseAnyOrder(fs, []string{"x-1", "--nope"}); err == nil {
		t.Error("want an error for an unknown flag")
	}
}

// Commands that take no bead id refuse a stray argument as usage (exit 2)
// before any bd or git call. With PATH empty and no repository, a command
// that ran anyway would fail with exit 1 instead.
func TestStrayArgumentsAreUsageErrors(t *testing.T) {
	m, err := manifest.Parse(bops.ManifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{"manifest"}
	for _, c := range m.Commands {
		_, takesID := c.Args["id"]
		if _, takesIDs := c.Args["ids"]; !takesID && !takesIDs {
			names = append(names, c.Name)
		}
	}
	t.Chdir(t.TempDir())
	t.Setenv("PATH", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, name := range names {
		for _, args := range [][]string{{name, "bops-1"}, {name, "--json", "bops-1"}} {
			stdout, _ := os.CreateTemp(t.TempDir(), "out")
			stderr, _ := os.CreateTemp(t.TempDir(), "err")
			code := run(args, stdout, stderr)
			msg, _ := os.ReadFile(stderr.Name())
			if code != exitUsage || !strings.Contains(string(msg), "usage: bops "+name) {
				t.Errorf("%v: exit %d, stderr %q; want usage", args, code, msg)
			}
		}
	}
	if len(names) < 7 {
		t.Errorf("only %d commands checked: %v", len(names), names)
	}
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// runDoctor runs `bops doctor --json` in a clone of a fresh bare remote,
// after prepare has had a chance to break the clone. bd lists one Dolt
// remote on the clone's origin, as lock.mode ref requires.
func runDoctor(t *testing.T, prepare func(clone string)) (int, map[string]any) {
	t.Helper()
	return runDoctorWith(t, prepare, func(origin string) string {
		return `[{"name":"origin","url":"git+file://` + origin + `"}]`
	})
}

// runDoctorWith is runDoctor with bd's `dolt remote list --json` answer made
// from the clone's origin URL; an empty answer makes the list fail.
func runDoctorWith(t *testing.T, prepare func(clone string), remotes func(origin string) string) (int, map[string]any) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // doctor reads lock.mode and lock.remote from config
	t.Setenv("BOPS_LOCK_MODE", "")
	if _, set := os.LookupEnv("BOPS_LOCK_REMOTE"); !set {
		t.Setenv("BOPS_LOCK_REMOTE", "")
	}
	root := t.TempDir()
	git(t, root, "init", "-q", "--bare", "remote.git")
	git(t, root, "clone", "-q", "remote.git", "clone")
	clone := filepath.Join(root, "clone")
	origin, _ := exec.Command("git", "-C", clone, "remote", "get-url", "origin").Output()
	fake := &bdx.Fake{Responses: map[string][]byte{
		"federation status --json":           []byte(`{"peers":[{"URL":"git+file://` + strings.TrimSpace(string(origin)) + `","Reachable":true,"ReachError":"","Status":{"LocalAhead":0,"LocalBehind":0,"Peer":"origin"}}],"pendingChanges":0,"schema_version":1}`),
		"config get dolt.auto-commit --json": []byte(`{"key":"dolt.auto-commit","location":"config.yaml","schema_version":1,"value":"on"}`),
		"flatten --dry-run --json":           []byte(`{"commit_count":39,"dry_run":true,"schema_version":1,"would_flatten":true}`),
	}}
	if list := remotes(strings.TrimSpace(string(origin))); list != "" {
		fake.Responses["dolt remote list --json"] = []byte(list)
	}
	saved := doctorBD
	doctorBD = fake
	t.Cleanup(func() { doctorBD = saved })
	if prepare != nil {
		prepare(clone)
	}
	t.Chdir(clone)
	stdout, _ := os.CreateTemp(t.TempDir(), "out")
	stderr, _ := os.CreateTemp(t.TempDir(), "err")
	code := run([]string{"doctor", "--json"}, stdout, stderr)
	b, _ := os.ReadFile(stdout.Name())
	got := map[string]any{}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	return code, got
}

func TestDoctorHealthyExitsZero(t *testing.T) {
	code, got := runDoctor(t, nil)
	if code != exitVerdict || got["ok"] != true || got["command"] != "doctor" {
		t.Fatalf("exit %d: %v", code, got)
	}
	checks, _ := got["checks"].([]any)
	if len(checks) != 5 || checks[4].(map[string]any)["id"] != "dolt_remote" {
		t.Fatalf("checks = %v", checks)
	}
	for _, c := range checks {
		if c.(map[string]any)["status"] != "ok" {
			t.Errorf("check %v", c)
		}
	}
	if p, _ := got["probe_ref"].(string); !strings.HasPrefix(p, "refs/bops/doctor/") {
		t.Errorf("probe_ref = %v", got["probe_ref"])
	}
}

func TestDoctorFailingCheckExitsNonZero(t *testing.T) {
	code, got := runDoctor(t, func(clone string) { git(t, clone, "remote", "remove", "origin") })
	if code != exitCantRun || got["ok"] != false || got["code"] != lock.CodeNoOrigin {
		t.Fatalf("exit %d: %v", code, got)
	}
	if failed, _ := got["failed"].([]any); len(failed) != 1 || failed[0] != "origin" {
		t.Errorf("failed = %v", got["failed"])
	}
}

// With lock.mode none there is no lock to check, even with no remote at all.
func TestDoctorSkipsWhenTheLockIsOff(t *testing.T) {
	code, got := runDoctor(t, func(clone string) {
		git(t, clone, "remote", "remove", "origin")
		if err := os.WriteFile(filepath.Join(clone, ".bops.json"), []byte(`{"lock":{"mode":"none"}}`), 0o644); err != nil {
			t.Fatal(err)
		}
	})
	if code != exitVerdict || got["ok"] != true {
		t.Fatalf("exit %d: %v", code, got)
	}
	checks, _ := got["checks"].([]any)
	if len(checks) != 5 {
		t.Fatalf("checks = %v", checks)
	}
	for _, c := range checks {
		m := c.(map[string]any)
		if m["status"] != "skip" || !strings.Contains(m["detail"].(string), "lock.mode is none") {
			t.Errorf("check %v", m)
		}
	}
	if failed, _ := got["failed"].([]any); len(failed) != 0 {
		t.Errorf("failed = %v", got["failed"])
	}
}

func TestDoctorUsesLockRemoteFromConfig(t *testing.T) {
	t.Setenv("BOPS_LOCK_REMOTE", "upstream")
	code, got := runDoctor(t, func(clone string) { git(t, clone, "remote", "rename", "origin", "upstream") })
	if code != exitVerdict || got["ok"] != true {
		t.Fatalf("exit %d: %v", code, got)
	}
	if r, _ := got["remote"].(string); !strings.HasSuffix(r, "remote.git") {
		t.Errorf("remote = %v", got["remote"])
	}
}

func TestDoctorRefusesABadLockRemote(t *testing.T) {
	t.Setenv("BOPS_LOCK_REMOTE", "-upstream")
	code, got := runDoctor(t, nil)
	if code != exitCantRun || got["ok"] != false || !strings.Contains(fmt.Sprint(got["error"]), "BOPS_LOCK_REMOTE") {
		t.Fatalf("exit %d: %v", code, got)
	}
}

// In lock.mode ref a ledger with no Dolt remote cannot sit beside the lock,
// so doctor fails a dolt_remote check that names both fixes.
func TestDoctorFailsWithNoDoltRemote(t *testing.T) {
	code, got := runDoctorWith(t, nil, func(string) string { return "[]" })
	if code != exitCantRun || got["ok"] != false || got["code"] != lock.CodeRemoteMismatch {
		t.Fatalf("exit %d: %v", code, got)
	}
	if failed, _ := got["failed"].([]any); len(failed) != 1 || failed[0] != "dolt_remote" {
		t.Errorf("failed = %v", got["failed"])
	}
	checks, _ := got["checks"].([]any)
	last := checks[len(checks)-1].(map[string]any)
	if last["id"] != "dolt_remote" || last["status"] != "fail" || last["code"] != lock.CodeRemoteMismatch {
		t.Fatalf("check %v", last)
	}
	for _, text := range []string{fmt.Sprint(last["next"]), fmt.Sprint(got["error"])} {
		for _, want := range []string{"bd dolt remote add", "lock.mode", ".bops.json"} {
			if !strings.Contains(text, want) {
				t.Errorf("%q does not say %q", text, want)
			}
		}
	}
	if !strings.Contains(fmt.Sprint(last["detail"]), "no Dolt remote") {
		t.Errorf("detail %q does not name the missing Dolt remote", last["detail"])
	}
}

// A Dolt remote on another repository fails the same check.
func TestDoctorFailsWithAMismatchedDoltRemote(t *testing.T) {
	code, got := runDoctorWith(t, nil, func(string) string {
		return `[{"name":"origin","url":"git+https://github.com/other/repo.git"}]`
	})
	if code != exitCantRun || got["code"] != lock.CodeRemoteMismatch {
		t.Fatalf("exit %d: %v", code, got)
	}
	if failed, _ := got["failed"].([]any); len(failed) != 1 || failed[0] != "dolt_remote" {
		t.Errorf("failed = %v", got["failed"])
	}
}

// A Dolt remote list that cannot be read is not compared: the check is
// skipped and doctor still passes on the lock checks.
func TestDoctorSkipsAnUnreadableDoltRemoteList(t *testing.T) {
	code, got := runDoctorWith(t, nil, func(string) string { return "" })
	if code != exitVerdict || got["ok"] != true {
		t.Fatalf("exit %d: %v", code, got)
	}
	checks, _ := got["checks"].([]any)
	last := checks[len(checks)-1].(map[string]any)
	if last["id"] != "dolt_remote" || last["status"] != "skip" {
		t.Fatalf("check %v", last)
	}
}

// TestManifestArgsMatchFlags runs each command with -h, reads the flags its
// FlagSet defines, and checks them against the command's manifest args: `id`
// is the positional bead id, a stdin|file arg is the --file flag, and every
// other arg is a flag of its own name. --json is common to all.
func TestManifestArgsMatchFlags(t *testing.T) {
	m, err := manifest.Parse(bops.ManifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	t.Setenv("PATH", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var made *flag.FlagSet
	saved := flagSetMade
	flagSetMade = func(fs *flag.FlagSet) { made = fs }
	t.Cleanup(func() { flagSetMade = saved })
	checked := 0
	for _, c := range m.Commands {
		made = nil
		stdout, _ := os.CreateTemp(t.TempDir(), "out")
		stderr, _ := os.CreateTemp(t.TempDir(), "err")
		code := run([]string{c.Name, "-h"}, stdout, stderr)
		msg, _ := os.ReadFile(stderr.Name())
		if code == exitCantRun && strings.Contains(string(msg), "not yet implemented") {
			continue // gates, deps: specified, with no flags yet to drift from
		}
		if code != exitUsage {
			t.Errorf("%s -h: exit %d, stderr %q; want usage", c.Name, code, msg)
			continue
		}
		want := map[string]bool{}
		for name, a := range c.Args {
			if f := a.Flag(name); f != "" {
				want[f] = true
			}
		}
		got := map[string]bool{} // version makes no FlagSet: it takes only --json
		if c.PreviewOnly() {
			// The min_bops gate takes a preview-only command run with no
			// --dry-run for its dry run (gateKind): the flag must say so.
			var f *flag.Flag
			if made != nil {
				f = made.Lookup("dry-run")
			}
			isBool := false
			if f != nil {
				bf, ok := f.Value.(interface{ IsBoolFlag() bool })
				isBool = ok && bf.IsBoolFlag()
			}
			if !isBool || f.DefValue != "true" {
				t.Errorf("%s: agents preview needs a bool --dry-run flag defaulting to true", c.Name)
			}
		}
		if made != nil {
			made.VisitAll(func(f *flag.Flag) {
				if f.Name != "json" {
					got[f.Name] = true
				}
				// bops guard reads which flags take a value from the
				// manifest (every non-bool arg), so the types must agree.
				for name, a := range c.Args {
					if a.Flag(name) != f.Name {
						continue
					}
					bf, ok := f.Value.(interface{ IsBoolFlag() bool })
					if isBool := ok && bf.IsBoolFlag(); isBool != (a.Type == "bool") {
						t.Errorf("%s: --%s is bool %v in the command, but the manifest types it %q", c.Name, f.Name, isBool, a.Type)
					}
				}
			})
		}
		for name := range want {
			if !got[name] {
				t.Errorf("%s: the manifest documents --%s; the command defines no such flag", c.Name, name)
			}
		}
		for name := range got {
			if !want[name] {
				t.Errorf("%s: the command defines --%s; the manifest does not document it", c.Name, name)
			}
		}
		checked++
	}
	if checked < 12 {
		t.Errorf("only %d commands checked", checked)
	}
}

func TestEmitHookEnvelope(t *testing.T) {
	m, err := manifest.Parse(bops.ManifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		result *intent.SessionStartOut
		err    error
		ok     string
	}{
		{"synced", &intent.SessionStartOut{Mine: []string{"x-1"}, Synced: true, Prime: "# Beads\n\nStart: ready"}, nil, `"ok": true`},
		{"failed sync still exits 0", &intent.SessionStartOut{Mine: []string{"x-1"}, Prime: "# Beads"}, errors.New("sync failed"), `"ok": false`},
		{"no result", nil, errors.New("no repo"), `"ok": false`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, stderr strings.Builder
			if code := emitHook(m, "session-start", "SessionStart", tc.result, tc.err, &out, &stderr); code != exitVerdict {
				t.Fatalf("exit %d, want 0: Claude Code drops stdout on any other code", code)
			}
			var got struct {
				H struct {
					Event   string `json:"hookEventName"`
					Context string `json:"additionalContext"`
				} `json:"hookSpecificOutput"`
			}
			if err := json.Unmarshal([]byte(out.String()), &got); err != nil {
				t.Fatalf("%v: %s", err, out.String())
			}
			if got.H.Event != "SessionStart" || !strings.Contains(got.H.Context, tc.ok) {
				t.Errorf("envelope = %+v", got.H)
			}
			if tc.result != nil {
				if !strings.Contains(got.H.Context, `"x-1"`) || !strings.HasSuffix(got.H.Context, tc.result.Prime) {
					t.Errorf("context must hold the document and end with the raw prime: %q", got.H.Context)
				}
				if strings.Contains(got.H.Context, `"prime"`) {
					t.Errorf("prime must not be repeated as an escaped field: %q", got.H.Context)
				}
			}
		})
	}
}

// session-start --hook-json puts its document in additionalContext, text an
// agent reads and may paste into a shell: an id failing lock.ValidateID, with
// shell metacharacters and a backslash, shows there only in lock.ShowID's
// form in every id list, as the terminal output shows it, while --json keeps
// the id as it is.
func TestEmitHookShowsInvalidIDsThroughShowID(t *testing.T) {
	m, err := manifest.Parse(bops.ManifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	bad := "x;`id`|$(a)&>y \\b"
	// A raw id that already looks like ShowID's form of another id is
	// escaped again, so it cannot pass for that id's shown form.
	lookalike := lock.ShowID("a;b")
	newOut := func() *intent.SessionStartOut {
		list := intent.IDList{"x-1", bad}
		return &intent.SessionStartOut{Mine: list, LostClaims: list, StrandedHolds: list, PendingReleases: list, Deferred: list,
			LostClaimsDetail: []intent.LostGeneration{{ID: "x-1", Generation: 2}, {ID: bad}, {ID: lookalike}}, Warnings: []string{}}
	}
	keys := []string{"mine", "lost_claims", "stranded_holds", "pending_releases", "deferred"}

	var out, stderr strings.Builder
	if code := emitHook(m, "session-start", "SessionStart", newOut(), nil, &out, &stderr); code != exitVerdict {
		t.Fatalf("exit %d, want 0", code)
	}
	var hook struct {
		H struct {
			Context string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(out.String()), &hook); err != nil {
		t.Fatalf("%v: %s", err, out.String())
	}
	text := hook.H.Context
	// & and > are left out: json.MarshalIndent writes them as \u0026 and \u003e
	// whatever the id, so only the decoded values below can show them.
	for _, raw := range []string{";", "`", "|", "$(", `\\b`} {
		if strings.Contains(text, raw) {
			t.Errorf("%q reached the hook context raw:\n%s", raw, text)
		}
	}
	body, ok := strings.CutPrefix(text, "bops session-start:\n")
	if !ok {
		t.Fatalf("context = %q", text)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	want := []any{"x-1", lock.ShowID(bad)}
	for _, k := range keys {
		if !reflect.DeepEqual(doc[k], want) {
			t.Errorf("%s = %v, want %v", k, doc[k], want)
		}
	}
	if d, _ := doc["lost_claims_detail"].([]any); len(d) != 3 || d[0].(map[string]any)["id"] != "x-1" || d[1].(map[string]any)["id"] != lock.ShowID(bad) ||
		d[2].(map[string]any)["id"] != lock.ShowID(lookalike) {
		t.Errorf("lost_claims_detail = %v, want ids x-1, %s and %s", doc["lost_claims_detail"], lock.ShowID(bad), lock.ShowID(lookalike))
	}

	// --json is the document unchanged: the id as it is, for a program.
	f, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	errf, err := os.CreateTemp(t.TempDir(), "err")
	if err != nil {
		t.Fatal(err)
	}
	emit(m, "session-start", true, newOut(), nil, f, errf)
	b, _ := os.ReadFile(f.Name())
	var plain map[string]any
	if err := json.Unmarshal(b, &plain); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	for _, k := range keys {
		if !reflect.DeepEqual(plain[k], []any{"x-1", bad}) {
			t.Errorf("--json %s = %v, want the raw id", k, plain[k])
		}
	}
	if d, _ := plain["lost_claims_detail"].([]any); len(d) != 3 || d[1].(map[string]any)["id"] != bad {
		t.Errorf("--json lost_claims_detail = %v, want the raw id", plain["lost_claims_detail"])
	}
}

// showHookIDs escapes intent.IDList and intent.OnlyList fields and the id of
// each object in a top-level list, so a session-start field of another shape
// could put ids into an agent's context raw: every field must be a scalar, the
// free-text warnings, an id list, or lost_claims_detail, whose objects hold
// only an id and a number.
func TestSessionStartStringListsAreIDLists(t *testing.T) {
	typ := reflect.TypeFor[intent.SessionStartOut]()
	for i := range typ.NumField() {
		f := typ.Field(i)
		switch {
		case f.Name == "Warnings" || f.Name == "Prime":
		case f.Type == reflect.TypeFor[intent.IDList]() || f.Type == reflect.TypeFor[intent.OnlyList]():
		case f.Type == reflect.TypeFor[[]intent.LostGeneration]():
		case f.Type == reflect.TypeFor[[]intent.InvalidID](): // its ids are lock.ShowID's form already
		case f.Type.Kind() == reflect.Bool || f.Type.Kind() == reflect.Int:
		default:
			t.Errorf("SessionStartOut.%s is %v: an id it holds would reach --hook-json raw; use intent.IDList, or teach showHookIDs and this test the new shape", f.Name, f.Type)
		}
	}
	lg := reflect.TypeFor[intent.LostGeneration]()
	for i := range lg.NumField() {
		if f := lg.Field(i); f.Name != "ID" && f.Type.Kind() != reflect.Int {
			t.Errorf("LostGeneration.%s is %v: showHookIDs rewrites only its id", f.Name, f.Type)
		}
	}
}

// blocking_labels in the committed .bops.json reaches `bops lint` as W15, so
// the config is wired through newEnv and cmdLint, not only loaded (bops-yja).
// bd is a stub on PATH answering the two calls lint makes.
func TestLintReadsBlockingLabelsFromTheRepoFile(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("BOPS_BLOCKING_LABELS", "")
	root := t.TempDir()
	git(t, root, "init", "-q", "repo")
	repo := filepath.Join(root, "repo")
	if err := os.WriteFile(filepath.Join(repo, ".bops.json"), []byte(`{"blocking_labels":["frozen"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	stub := `#!/bin/sh
case "$1" in
show) echo '{"id":"x-1","title":"t","acceptance_criteria":"ac","status":"open","issue_type":"task","labels":["frozen"]}' ;;
gate) echo '[]' ;;
*) echo "unexpected bd $*" >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "bd"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Chdir(repo)
	stdout, _ := os.CreateTemp(t.TempDir(), "out")
	stderr, _ := os.CreateTemp(t.TempDir(), "err")
	code := run([]string{"lint", "x-1", "--json"}, stdout, stderr)
	b, _ := os.ReadFile(stdout.Name())
	e, _ := os.ReadFile(stderr.Name())
	got := map[string]any{}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("exit %d: %v: %s %s", code, err, b, e)
	}
	if got["workable"] != false || !strings.Contains(fmt.Sprint(got["fails"]), "W15") {
		t.Fatalf("exit %d: lint = %v", code, got)
	}
}

// A command's wait for a busy bead leaves room for its own work in every
// budget (bops-yph).
func TestBeadWaitFitsEveryBudget(t *testing.T) {
	for _, name := range []string{"claim", "note", "land", "release"} {
		if budget(name) < 2*beadWait {
			t.Errorf("%s: budget %v leaves no room after a %v wait", name, budget(name), beadWait)
		}
	}
}

// A blocking label no bead carries fails open with no sign (a typo such as
// forzen, or a form bd stores differently), so doctor names it, matching as
// the commands do: closed beads and gates count (bops-jmp).
func TestDoctorWarnsOfBlockingLabelsNoBeadCarries(t *testing.T) {
	code, got := runDoctor(t, func(clone string) {
		if err := os.WriteFile(filepath.Join(clone, ".bops.json"), []byte(`{"blocking_labels":["forzen","frozen","gated"]}`), 0o644); err != nil {
			t.Fatal(err)
		}
		doctorBD.(*bdx.Fake).Responses["list --all --include-gates --limit 0 --json"] = []byte(
			`[{"id":"x-1","title":"t","status":"closed","labels":["frozen"]},{"id":"x-2","title":"g","status":"open","issue_type":"gate","labels":["gated"]}]`)
	})
	if code != exitVerdict || got["ok"] != true {
		t.Fatalf("a warning must not fail doctor: exit %d: %v", code, got)
	}
	named := blockingWarnings(got)
	if len(named) != 1 || !strings.HasPrefix(named[0], "blocking_labels forzen: ") {
		t.Fatalf("want one warning naming only forzen, got %q", named)
	}
}

// A bead list bd cannot give is said, not read as "every label matched".
func TestDoctorSaysWhenItCouldNotCheckBlockingLabels(t *testing.T) {
	code, got := runDoctor(t, func(clone string) {
		if err := os.WriteFile(filepath.Join(clone, ".bops.json"), []byte(`{"blocking_labels":["frozen"]}`), 0o644); err != nil {
			t.Fatal(err)
		}
	})
	if code != exitVerdict || got["ok"] != true {
		t.Fatalf("exit %d: %v", code, got)
	}
	if named := blockingWarnings(got); len(named) != 1 || !strings.HasPrefix(named[0], "blocking_labels not checked") {
		t.Fatalf("want a not-checked warning, got %q", named)
	}
}

// Under batch or off, every ledger push publishes other writers' uncommitted
// bd work, so doctor warns, without failing; under on it says nothing. Under
// lock.mode none the ledger is still pushed, so the warning stays.
func TestDoctorWarnsWhenDoltAutoCommitIsNotOn(t *testing.T) {
	for _, tc := range []struct{ name, mode, cfg string }{
		{"batch", "batch", ""},
		{"off", "off", ""},
		{"batch, lock off", "batch", `{"lock":{"mode":"none"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, got := runDoctor(t, func(clone string) {
				if tc.cfg != "" {
					if err := os.WriteFile(filepath.Join(clone, ".bops.json"), []byte(tc.cfg), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				doctorBD.(*bdx.Fake).Responses["config get dolt.auto-commit --json"] = []byte(`{"key":"dolt.auto-commit","location":"config.yaml","schema_version":1,"value":"` + tc.mode + `"}`)
			})
			if code != exitVerdict || got["ok"] != true {
				t.Fatalf("a warning must not fail doctor: exit %d: %v", code, got)
			}
			named := autoCommitWarnings(got)
			if len(named) != 1 || !strings.HasPrefix(named[0], "dolt.auto-commit is "+tc.mode+", not on: ") {
				t.Fatalf("want one auto-commit warning, got %q", named)
			}
		})
	}
	_, got := runDoctor(t, nil)
	if named := autoCommitWarnings(got); len(named) != 0 {
		t.Fatalf("auto-commit on: unexpected warning %q", named)
	}
}

// A policy bd cannot give is said, not read as on.
func TestDoctorSaysWhenItCouldNotCheckAutoCommit(t *testing.T) {
	code, got := runDoctor(t, func(string) {
		delete(doctorBD.(*bdx.Fake).Responses, "config get dolt.auto-commit --json")
	})
	if code != exitVerdict || got["ok"] != true {
		t.Fatalf("exit %d: %v", code, got)
	}
	if named := autoCommitWarnings(got); len(named) != 1 || !strings.HasPrefix(named[0], "dolt.auto-commit not checked: ") {
		t.Fatalf("want a not-checked warning, got %q", named)
	}
}

// Past 2,000 Dolt commits doctor names the count and PROCESS §8, and a count
// bd cannot give is unknown; neither changes the exit status (bops-gqgy).
func TestDoctorWarnsOfALedgerDueASquash(t *testing.T) {
	const key = "flatten --dry-run --json"
	for _, tc := range []struct{ name, count, cfg, want string }{
		{"at the limit", "2000", "", ""},
		{"above", "2001", "", "ledger has 2001 Dolt commits"},
		{"above, lock off", "2001", `{"lock":{"mode":"none"}}`, "ledger has 2001 Dolt commits"},
		{"unknown", "", "", "ledger commit count unknown: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, got := runDoctor(t, func(clone string) {
				if tc.cfg != "" {
					if err := os.WriteFile(filepath.Join(clone, ".bops.json"), []byte(tc.cfg), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				responses := doctorBD.(*bdx.Fake).Responses
				delete(responses, key)
				if tc.count != "" {
					responses[key] = []byte(`{"commit_count":` + tc.count + `,"dry_run":true}`)
				}
			})
			if code != exitVerdict || got["ok"] != true {
				t.Fatalf("a warning must not fail doctor: exit %d: %v", code, got)
			}
			var named []string
			warnings, _ := got["warnings"].([]any)
			for _, w := range warnings {
				if s, _ := w.(string); strings.HasPrefix(s, "ledger has ") || strings.HasPrefix(s, "ledger commit count") {
					named = append(named, s)
				}
			}
			if tc.want == "" {
				if len(named) != 0 {
					t.Fatalf("unexpected warning %q", named)
				}
				return
			}
			if len(named) != 1 || !strings.HasPrefix(named[0], tc.want) {
				t.Fatalf("want one warning %q, got %q", tc.want, named)
			}
			if tc.count != "" && !strings.Contains(named[0], "PROCESS §8") {
				t.Fatalf("warning does not point at the steps: %q", named[0])
			}
		})
	}
}

func autoCommitWarnings(got map[string]any) []string {
	var named []string
	warnings, _ := got["warnings"].([]any)
	for _, w := range warnings {
		if s, _ := w.(string); strings.HasPrefix(s, "dolt.auto-commit") {
			named = append(named, s)
		}
	}
	return named
}

func blockingWarnings(got map[string]any) []string {
	var named []string
	warnings, _ := got["warnings"].([]any)
	for _, w := range warnings {
		if s, _ := w.(string); strings.Contains(s, "blocking_labels") {
			named = append(named, s)
		}
	}
	return named
}

// With no blocking labels doctor asks bd nothing about them.
func TestDoctorAsksNothingWithoutBlockingLabels(t *testing.T) {
	_, got := runDoctor(t, nil)
	for _, w := range got["warnings"].([]any) {
		if strings.Contains(w.(string), "blocking_labels") {
			t.Fatalf("unexpected warning %q", w)
		}
	}
	for _, c := range doctorBD.(*bdx.Fake).Calls {
		if len(c) > 0 && c[0] == "list" {
			t.Fatalf("doctor listed beads with no blocking labels: %v", c)
		}
	}
}

// A bare `bops reap` must only preview: releasing claims is a person's call.
func TestReapDefaultsToADryRun(t *testing.T) {
	m, err := manifest.Parse(bops.ManifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	c, ok := m.Lookup("reap")
	if !ok || c.Args["dry-run"].Default != true {
		t.Fatalf("manifest reap dry-run default = %v", c.Args["dry-run"].Default)
	}
	stderr, _ := os.CreateTemp(t.TempDir(), "err")
	if code := cmdReap(context.Background(), m, []string{"--bogus"}, true, stderr, stderr); code != exitUsage {
		t.Errorf("unknown flag: exit %d, want %d", code, exitUsage)
	}
	if code := cmdReap(context.Background(), m, []string{"--forge", "bogus"}, true, stderr, stderr); code != exitUsage {
		t.Errorf("unknown forge: exit %d, want %d", code, exitUsage)
	}
	// An empty --only (a preview that listed nothing) must not widen to every claim.
	for _, only := range []string{"", ",", " , "} {
		if code := cmdReap(context.Background(), m, []string{"--dry-run=false", "--only", only}, true, stderr, stderr); code != exitUsage {
			t.Errorf("--only %q: exit %d, want %d", only, code, exitUsage)
		}
	}
}

// Text mode must show why claims were kept and what to follow up, and must
// not pass terminal control sequences from ledger or ref text.
func TestReapDetailsPrintsFollowUpsWithoutControlBytes(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	reapDetails(f, &intent.ReapOut{
		Released:     []intent.ReapDone{{ID: "x-1", Detail: "(pending: run bops sync from this checkout)"}, {ID: "x-quiet"}, {ID: "r;id", Detail: "pending"}},
		Kept:         []intent.ReapKept{{ID: "x-2", Actor: "a", Evidence: []string{"mr https://h/p/-/merge_requests/1\x1b[31m"}}, {ID: "k;id"}},
		Failed:       []intent.ReapDone{{ID: "x-3", Outcome: "held", Detail: "this run now holds x-3", SavedTo: "/tmp/n.txt"}, {ID: "f;id", Outcome: "error"}},
		Skipped:      []intent.ReapDone{{ID: "s;id", Outcome: "moved"}, {ID: "x-16", Detail: "not reached", Reason: intent.ReapNotReached}, {ID: "x-17", Outcome: "moved", Detail: "takeover: gone", Reason: intent.ReapMoved}, {ID: "x-18", Outcome: "refused", Detail: "takeover: held", Reason: intent.ReapMoved}, {ID: "x-19", Detail: "branches could not be listed", Reason: intent.ReapListingFailed}},
		WouldRelease: []intent.ReapDone{{ID: "x-4", Run: "R4", Actor: "a"}, {ID: "x-5", Actor: "b"}, {ID: "x-6", Run: "R,x-9", Actor: "c"}, {ID: "x-7", Run: "R;rm -rf ~", Actor: "d"}, {ID: "x-8", Run: "$(id)", Actor: "e"}, {ID: "x-9", Run: "-", Actor: "f"}, {ID: "x;id", Run: "A", Actor: "g"}, {ID: "x'y", Actor: "h"}, {ID: `x\'$(id)`, Actor: "i"}, {ID: "x-10", Run: "A;$(id)", Only: "x-10@SAFE", Actor: "j", UnpinnableRun: true}, {ID: "x-11", Run: "B", Only: "x-11@$(id)", Actor: "k"}, {ID: "x-12", Run: "A", Only: "x-12@B", Actor: "l"}, {ID: "x-13", Run: "SAFE", Only: "x-13@SAFE", Actor: "m", UnpinnableRun: true}, {ID: "x-14", Run: "-", Only: "x-14@SAFE", Actor: "n", UnpinnableRun: true}, {ID: "x-15", Run: "-", Only: "x-15", Actor: "o", UnpinnableRun: true}},
	})
	b, _ := os.ReadFile(f.Name())
	got := string(b)
	for _, want := range []string{"would release x-4@R4 (", "would release x-5 (", "would release x-6 (", "would release x-7 (another machine, d, idle 0m; run not pinnable, check its holder first)", "would release x-8 (another machine, e, idle 0m; run not pinnable", "would release x-9 (another machine, f, idle 0m)\n", "would release x-10@SAFE (another machine, j, idle 0m; another run label not pinnable, check its holder first)\n", "would release x-11 (another machine, k, idle 0m; run not pinnable", "would release x-12@B (another machine, l, idle 0m)\n", "would release x-13@SAFE (another machine, m, idle 0m; another run label not pinnable, check its holder first)\n", "would release x-14@SAFE (another machine, n, idle 0m; another run label not pinnable, check its holder first)\n", "would release x-15 (another machine, o, idle 0m; run not pinnable, check its holder first)\n", `would release invalid-id:x\x27y (another machine, h`, `would release invalid-id:x\x3bid (another machine, g, idle 0m; not a valid bead id, so --only cannot name it)`, `would release invalid-id:x\x5c\x27\x24\x28id\x29 (another machine, i`, "released x-1: (pending: run bops sync", "kept x-2", "failed x-3: held this run now holds x-3 (note text saved to /tmp/n.txt)", `released invalid-id:r\x3bid: pending`, `kept invalid-id:k\x3bid (`, `failed invalid-id:f\x3bid: error`, `skipped invalid-id:s\x3bid: moved`, "skipped x-16 (not_reached): not reached\n", "skipped x-17 (moved): takeover: gone\n", "skipped x-18 (moved): refused takeover: held\n", "skipped x-19 (listing_failed): branches could not be listed\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "\x1b") || strings.Contains(got, "x-quiet") || strings.Contains(got, "@R,") || strings.Contains(got, "rm -rf") || strings.Contains(got, "$(id)") || strings.Contains(got, "x-9@") || strings.Contains(got, "'") || strings.Contains(got, ";id") {
		t.Errorf("control byte or a no-news release printed:\n%s", got)
	}
}

// A bare `bops gc` must only preview: deleting claim refs is a person's call.
func TestGCDefaultsToADryRun(t *testing.T) {
	m, err := manifest.Parse(bops.ManifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	c, ok := m.Lookup("gc")
	if !ok || c.Args["dry-run"].Default != true {
		t.Fatalf("manifest gc dry-run default = %v", c.Args["dry-run"].Default)
	}
	stderr, _ := os.CreateTemp(t.TempDir(), "err")
	if code := cmdGC(context.Background(), m, []string{"--forge", "bogus"}, true, stderr, stderr); code != exitUsage {
		t.Errorf("unknown forge: exit %d, want %d", code, exitUsage)
	}
	if code := cmdGC(context.Background(), m, []string{"--bogus"}, true, stderr, stderr); code != exitUsage {
		t.Errorf("unknown flag: exit %d, want %d", code, exitUsage)
	}
	// An empty --only or --ref-sha (a preview that listed nothing) must not
	// widen to every ref.
	for _, flag := range []string{"--only", "--ref-sha"} {
		for _, v := range []string{"", ",", " , "} {
			if code := cmdGC(context.Background(), m, []string{"--dry-run=false", flag, v}, true, stderr, stderr); code != exitUsage {
				t.Errorf("%s %q: exit %d, want %d", flag, v, code, exitUsage)
			}
		}
	}
	sha := strings.Repeat("a", 40)
	for _, args := range [][]string{
		{"--dry-run=false", "--only", "x-1", "--ref-sha", sha},
		{"--dry-run=false", "--ref-sha", sha[:12]},
		{"--dry-run=false", "--ref-sha", strings.ToUpper(sha)},
		{"--dry-run=false", "--ref-sha", "$(id)"},
	} {
		if code := cmdGC(context.Background(), m, args, true, stderr, stderr); code != exitUsage {
			t.Errorf("%v: exit %d, want %d", args, code, exitUsage)
		}
	}
	b, _ := os.ReadFile(stderr.Name())
	if strings.Contains(string(b), "$(id)") {
		t.Errorf("usage error repeats the raw selector: %s", b)
	}
}

// An empty sweep --only (a preview that listed nothing, a failed expansion)
// is a usage error, never a sweep of every merged landing.
func TestSweepRefusesAnEmptyOnly(t *testing.T) {
	m, err := manifest.Parse(bops.ManifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	stderr, _ := os.CreateTemp(t.TempDir(), "err")
	for _, only := range []string{"", ",", " , "} {
		for _, dry := range []string{"--dry-run=false", "--dry-run=true"} {
			if code := cmdSweep(context.Background(), m, []string{dry, "--only", only}, true, stderr, stderr); code != exitUsage {
				t.Errorf("%s --only %q: exit %d, want %d", dry, only, code, exitUsage)
			}
		}
	}
	b, _ := os.ReadFile(stderr.Name())
	if !strings.Contains(string(b), "bops sweep: --only names no bead ids") {
		t.Errorf("stderr = %q", b)
	}
}

func TestGCDetailsPrintsEachRefWithoutControlBytes(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	gcDetails(f, &intent.GCOut{
		WouldDelete: []intent.GCRef{{ID: "x-1", Why: intent.GCClosed, State: "landing", Run: "R", Actor: "a"},
			{ID: "x-4", Why: intent.GCLanded, Run: "R", Label: "bops:landing"}},
		Kept:    []intent.GCRef{{ID: "x-2", State: "held", Run: "R", Detail: "held by run R\x1b[31m"}},
		Skipped: []intent.GCRef{{ID: "x-3", Detail: "not a ref gc deletes now"}},
	})
	b, _ := os.ReadFile(f.Name())
	got := string(b)
	for _, want := range []string{"would delete x-1 (closed landing, run R by a)", "would delete x-4 (landed + bops:landing, run R by -)", "kept x-2 (held, run R by -): held by run R", "skipped x-3: not a ref gc deletes now"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "\x1b") {
		t.Errorf("control byte printed:\n%s", got)
	}
}

func TestClaimUsage(t *testing.T) {
	m, err := manifest.Parse(bops.ManifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		nil,                    // neither an id nor --next
		{"--next", "x-1"},      // --next takes no id
		{"x-1", "--next"},      // in either order
		{"--next", "--force"},  // nor --force
		{"--next", "--resume"}, // nor --resume
		{"x-1", "--force", "--resume"},
		{"x-1", "--resume", "--avoid-conflicts"}, // --resume gives no next_candidate to screen
	} {
		stderr, _ := os.CreateTemp(t.TempDir(), "err")
		code := cmdClaim(context.Background(), m, args, true, stderr, stderr)
		msg, _ := os.ReadFile(stderr.Name())
		if code != exitUsage || !strings.Contains(string(msg), "bops claim --next") {
			t.Errorf("%v: exit %d, stderr %q; want usage", args, code, msg)
		}
	}
}

func TestRenewNeedsAnID(t *testing.T) {
	m, err := manifest.Parse(bops.ManifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	stderr, _ := os.CreateTemp(t.TempDir(), "err")
	if code := cmdRenew(context.Background(), m, nil, true, stderr, stderr); code != exitUsage {
		t.Errorf("no ids: exit %d, want %d", code, exitUsage)
	}
}

func TestRenewDetailsPrintsEachBeadWithoutControlBytes(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	renewDetails(f, &intent.RenewOut{Beads: []intent.RenewBead{
		{ID: "x-1", Outcome: intent.OutcomeRenewed},
		{ID: "x-2", Outcome: intent.OutcomeRefused, Reason: "x-2 is not held by this run\x1b[31m"},
		{ID: `x\;$(id)`, Outcome: intent.OutcomeRefused},
	}})
	b, _ := os.ReadFile(f.Name())
	got := string(b)
	for _, want := range []string{"x-1 renewed\n", "x-2 refused: x-2 is not held by this run", `invalid-id:x\x5c\x3b\x24\x28id\x29 refused`} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "\x1b") || strings.Contains(got, "$(") {
		t.Errorf("control byte or raw invalid id printed:\n%s", got)
	}
}

// A forced claim prints the previous attempt, which printKV skips as a
// nested object, one line per field and with no control bytes.
func TestPreviousDetailsPrintsTheLastAttempt(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	previousDetails(f, &intent.Previous{Actor: "old", Run: "R1", AgeMinutes: 190,
		LastNote: "NEXT: write\nthe tests\x1b[31m", NoteRun: "R0", MR: "https://github.com/o/r/pull/7"})
	previousDetails(f, nil)
	b, _ := os.ReadFile(f.Name())
	got := string(b)
	want := "previous_holder=old (run R1, idle 190m)\n" +
		"previous_last_note=NEXT: write the tests?[31m\n" +
		"previous_note_run=R0\n" +
		"previous_branch=-\n" +
		"previous_mr=https://github.com/o/r/pull/7\n"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

// A renew whose beads were refused or lost exits 3; one with a bead it could
// not refresh exits 1 for a retry, and still prints every bead's outcome, so a
// caller reads beads[].outcome on any non-zero exit.
func TestRenewExitCodes(t *testing.T) {
	lost := intent.RenewBead{ID: "x-1", Outcome: intent.OutcomeLost}
	ok := intent.RenewBead{ID: "x-2", Outcome: intent.OutcomeRenewed}
	down := intent.RenewBead{ID: "x-3", Outcome: intent.OutcomeUnreachable, Code: lock.CodeUnreachable}
	for _, tc := range []struct {
		name  string
		beads []intent.RenewBead
		err   error
		code  int
	}{
		{"renewed", []intent.RenewBead{ok}, nil, exitVerdict},
		{"lost", []intent.RenewBead{lost, ok}, nil, exitNegative},
		{"lost and unreachable", []intent.RenewBead{lost, down}, &lock.Error{Code: lock.CodeUnreachable, Err: errors.New("x-3: down")}, exitCantRun},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, got := emitted(t, &intent.RenewOut{Beads: tc.beads, Warnings: []string{}}, tc.err)
			if code != tc.code {
				t.Errorf("exit %d, want %d", code, tc.code)
			}
			if beads, _ := got["beads"].([]any); len(beads) != len(tc.beads) {
				t.Errorf("beads = %v", got["beads"])
			}
		})
	}
}

// status is a read, so the read-only MCP server lists it, with its flags.
func TestStatusIsAReadOnlyMCPTool(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	stdout, _ := os.CreateTemp(t.TempDir(), "out")
	stderr, _ := os.CreateTemp(t.TempDir(), "err")
	if code := run([]string{"gen", "mcp"}, stdout, stderr); code != exitVerdict {
		t.Fatalf("gen mcp: exit %d", code)
	}
	var doc struct {
		Tools []struct {
			Name        string
			InputSchema struct{ Properties map[string]any } `json:"inputSchema"`
		}
	}
	if err := json.Unmarshal(must(os.ReadFile(stdout.Name())), &doc); err != nil {
		t.Fatal(err)
	}
	for _, tool := range doc.Tools {
		if tool.Name == "status" {
			for _, p := range []string{"mine", "stale", "older-than"} {
				if _, ok := tool.InputSchema.Properties[p]; !ok {
					t.Errorf("status tool lacks %q: %v", p, tool.InputSchema.Properties)
				}
			}
			return
		}
	}
	t.Fatal("the read-only MCP tools do not include status")
}

func TestStatusUsageAndBudget(t *testing.T) {
	stdout, _ := os.CreateTemp(t.TempDir(), "out")
	stderr, _ := os.CreateTemp(t.TempDir(), "err")
	if code := run([]string{"status", "--older-than", "-1h"}, stdout, stderr); code != exitUsage {
		t.Errorf("negative --older-than: exit %d, want usage", code)
	}
	if budget("status") < time.Minute {
		t.Errorf("status budget = %v, want room for a comment read per claim", budget("status"))
	}
}

func TestStatusTablePrintsEveryClaimWithoutControlBytes(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	n := func(v int) *int { return &v }
	statusTable(f, &intent.StatusOut{Claims: []intent.StatusClaim{
		{ID: "x-1", State: intent.StatusStale, Actor: "alice", Machine: "box", Run: "R1", SameMachine: true, AgeMinutes: n(185), IdleMinutes: n(130), LastNoteMinutes: n(130), Branch: "work/x-1", Touches: []string{"bops/", "docs/x.md"}},
		{ID: "x-2", State: intent.StatusLanding, Actor: "bob\x1b[31m\u202e\u200b", Machine: "far", Run: "R2", AgeMinutes: n(3 * 24 * 60), IdleMinutes: n(5), MR: "https://github.com/o/r/pull/9"},
		{ID: `x;$(id)`, State: intent.StatusOrphan},
	}})
	b, _ := os.ReadFile(f.Name())
	got := string(b)
	for _, want := range []string{"ID", "STATE", "MACHINE", "x-1", "stale", "alice", "box*", "3h05m", "2h10m", "work/x-1", "x-2", "landing", "far ", "3d00h", "5m", "https://github.com/o/r/pull/9", "TOUCHES", "bops/; docs/x.md", `invalid-id:x\x3b\x24\x28id\x29 `} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.ContainsAny(got, "\x1b\u202e\u200b") || strings.Contains(got, "$(") {
		t.Errorf("control or format rune printed:\n%s", got)
	}
	if lines := strings.Split(strings.TrimSpace(got), "\n"); len(lines) != 5 {
		t.Errorf("want a header, three rows and the legend:\n%s", got)
	}
}

// status's HOLDER, MACHINE, RUN and BRANCH cells and claim --force's previous holder,
// runs and branch are ref or ledger text: one holding shell metacharacters
// prints escaped, a plain one as it is.
func TestStatusAndPreviousEscapeShellHolderRunAndBranch(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	statusTable(f, &intent.StatusOut{Claims: []intent.StatusClaim{
		{ID: "x-1", State: intent.StatusStale, Actor: "a;$(id)", Machine: "m&x", SameMachine: true, Run: "R|x", Branch: "work/x-1`id`"},
		{ID: "x-2", State: intent.StatusStale, Actor: "Alex Nelson", Run: "R2", Branch: "work/x-2"},
	}})
	previousDetails(f, &intent.Previous{Actor: "it's & me", Run: "R;id", NoteRun: "N>x", Branch: "work/x-1$(id)"})
	b, _ := os.ReadFile(f.Name())
	got := string(b)
	for _, want := range []string{`invalid-actor:a\x3b\x24\x28id\x29`, `invalid-run:R\x7cx`, `invalid-branch:work/x-1\x60id\x60`, `invalid-machine:m\x26x*`,
		"Alex Nelson", "R2 ", "work/x-2",
		`previous_holder=invalid-actor:it\x27s\x20\x26\x20me (run invalid-run:R\x3bid, idle 0m)`,
		`previous_note_run=invalid-run:N\x3ex`, `previous_branch=invalid-branch:work/x-1\x24\x28id\x29`} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in:\n%s", want, got)
		}
	}
	if strings.ContainsAny(got, "$`|&'>") || strings.Contains(got, "a;") || strings.Contains(got, "R;") { // the legend has a ;
		t.Errorf("shell metacharacter printed:\n%s", got)
	}
}

// status's MR cell and claim --force's previous_mr are ledger text: an
// ordinary GitHub or GitLab merge request URL prints as it is, one holding
// shell metacharacters, or a ref that is not an http(s) URL (a GitLab short
// ref included), escaped.
func TestStatusAndPreviousEscapeShellMR(t *testing.T) {
	const gh, gl = "https://github.com/o/r/pull/12", "https://gitlab.com/g/sub/p/-/merge_requests/34"
	f, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	statusTable(f, &intent.StatusOut{Claims: []intent.StatusClaim{
		{ID: "x-1", State: intent.StatusLanding, MR: gh},
		{ID: "x-2", State: intent.StatusLanding, MR: gl},
		{ID: "x-3", State: intent.StatusLanding, MR: "https://h/o/r;$(id)/pull/1"},
		{ID: "x-4", State: intent.StatusLanding, MR: "g/p!12"},
	}})
	previousDetails(f, &intent.Previous{MR: "https://h/o/r/pull/2?a&id`x`"})
	previousDetails(f, &intent.Previous{MR: gl})
	b, _ := os.ReadFile(f.Name())
	got := string(b)
	for _, want := range []string{gh + " ", gl + " ", `invalid-ref:https\x3a//h/o/r\x3b\x24\x28id\x29/pull/1`, `invalid-ref:g/p\x2112`,
		"previous_mr=invalid-ref:https\\x3a//h/o/r/pull/2\\x3fa\\x26id\\x60x\\x60\n", "previous_mr=" + gl + "\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in:\n%s", want, got)
		}
	}
	if strings.ContainsAny(got, "$`&!") {
		t.Errorf("shell metacharacter printed:\n%s", got)
	}
}

// printKV's lists are cleaned: a ref-named id or a warning cannot forge a
// line or hide text.
func TestPrintKVCleansListItems(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	printKV(f, &intent.StatusOut{Claims: []intent.StatusClaim{{ID: "x-1‮"}}, Warnings: []string{"bad\nok=true"}})
	b, _ := os.ReadFile(f.Name())
	if got := string(b); strings.Contains(got, "‮") || strings.Contains(got, "\nok=true") || !strings.Contains(got, `claims=invalid-id:x-1\xe2\x80\xae`) {
		t.Errorf("printKV printed:\n%q", got)
	}
}

// A top-level string, such as a reason or detail carrying bd or git stderr,
// is cleaned as list items are: one line, control runes shown as ?.
func TestPrintKVCleansTopLevelStrings(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	printKV(f, &intent.ClaimOut{Outcome: intent.OutcomeClaimed, Reason: "bd failed\nok=true\x1b[31m"})
	b, _ := os.ReadFile(f.Name())
	if got := string(b); !strings.Contains(got, "reason=bd failed ok=true?[31m\n") || strings.Contains(got, "\nok=true") {
		t.Errorf("printKV printed:\n%q", got)
	}
}

// A warning carrying multi-line git or bd stderr prints on its key's line,
// its lines joined with a space and control runes cleaned; white space
// within a line, as in a quoted argument, is kept.
func TestPrintKVFlattensWarnings(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	w := "previous attempt: branches not read: git ls-remote --heads origin: exit status 128\nfatal: unable to access\r\n\tremote\x1b[31m\u2028ok=true"
	printKV(f, &intent.ClaimOut{Outcome: intent.OutcomeClaimed, Warnings: []string{w, "clear it with `bd label add x-1 'a  b'`"}})
	b, _ := os.ReadFile(f.Name())
	want := "warnings=previous attempt: branches not read: git ls-remote --heads origin: exit status 128 fatal: unable to access remote?[31m ok=true,clear it with `bd label add x-1 'a  b'`\n"
	if got := string(b); !strings.Contains(got, want) {
		t.Errorf("printKV printed:\n%q\nwant a line %q", got, want)
	}
}

// The id lists reap, gc, stale and sweep print have the --only shape: one that is
// not a valid bead id never prints as a bare or shell-quoted token, and
// reap's would_release and gc's would_delete list each entry's only, leaving
// out an entry with none.
func TestPrintKVListsNoInvalidIDToPaste(t *testing.T) {
	bad := []string{"x;id", `a\b`, "$(id)", "it's", "a,b"}
	shown := []string{`invalid-id:x\x3bid`, `invalid-id:a\x5cb`, `invalid-id:\x24\x28id\x29`, `invalid-id:it\x27s`, `invalid-id:a\x2cb`}
	done := func(ids ...string) []intent.ReapDone {
		var ds []intent.ReapDone
		for _, id := range ids {
			ds = append(ds, intent.ReapDone{ID: id, Run: "R1", Only: intent.OnlyEntry(id, "R1")})
		}
		return ds
	}
	var kept []intent.ReapKept
	var refs, wouldDelete []intent.GCRef
	var stale []intent.StaleClaim
	var invalid []intent.InvalidID
	for _, id := range shown {
		invalid = append(invalid, intent.InvalidID{ID: id, Seen: []string{intent.SeenLedger}})
	}
	// An entry not in ShowID's form, which no producer makes, is escaped.
	invalid = append(invalid, intent.InvalidID{ID: "invalid-id:x;id"}, intent.InvalidID{ID: `invalid-id:ab\`})
	for _, id := range append([]string{"x-1"}, bad...) {
		wouldDelete = append(wouldDelete, intent.GCRef{ID: id, Only: intent.OnlyEntry(id, "")})
	}
	for _, id := range bad {
		kept = append(kept, intent.ReapKept{ID: id})
		refs = append(refs, intent.GCRef{ID: id})
		stale = append(stale, intent.StaleClaim{ID: id})
	}
	for _, c := range []struct {
		name string
		out  any
		want []string
	}{
		{"reap", &intent.ReapOut{WouldRelease: append(done("x-1"), append(done(bad...), intent.ReapDone{ID: "x-2", Run: "$(id)", Only: intent.OnlyEntry("x-2", "$(id)")})...), Kept: kept, Skipped: done(bad...), Failed: done(bad...)},
			[]string{"would_release=x-1@R1,x-2\n", "kept=" + strings.Join(shown, ",") + "\n", "skipped=" + strings.Join(shown, ",") + "\n", "failed=" + strings.Join(shown, ",") + "\n"}},
		{"gc", &intent.GCOut{WouldDelete: wouldDelete, Kept: refs, Skipped: refs, Failed: refs},
			[]string{"would_delete=x-1\n", "kept=" + strings.Join(shown, ",") + "\n"}},
		{"stale", &intent.StaleOut{Stale: stale}, []string{"stale=" + strings.Join(shown, ",") + "\n"}},
		// invalid_ids already holds the ShowID form: printed once, not escaped again.
		{"sweep", &intent.SweepOut{InvalidIDs: invalid, WouldCloseOnly: []string{"x-1@abc1234", "x-2"}}, []string{"would_close_only=x-1@abc1234,x-2\n", "invalid_ids=" + strings.Join(shown, ",") + ",invalid-id:invalid-id\\x3ax\\x3bid,invalid-id:invalid-id\\x3aab\\x5c\n"}},
	} {
		f, err := os.CreateTemp(t.TempDir(), "out")
		if err != nil {
			t.Fatal(err)
		}
		printKV(f, c.out)
		b, _ := os.ReadFile(f.Name())
		got := string(b)
		for _, want := range c.want {
			if !strings.Contains(got, want) {
				t.Errorf("%s: missing %q in:\n%s", c.name, want, got)
			}
		}
		for _, raw := range []string{";", "$(", "'", "a\\b", "a,b"} {
			if strings.Contains(got, raw) {
				t.Errorf("%s: %q printed raw in:\n%s", c.name, raw, got)
			}
		}
	}
}

// invalid_ids already holds each id in ShowID's form, so stale, status, reap,
// gc and sweep print it as it is, not escaped a second time, with the total.
func TestPrintKVShowsInvalidIDsOnce(t *testing.T) {
	ids := []intent.InvalidID{{ID: lock.ShowID("x;id"), Seen: []string{intent.SeenRef}}}
	for _, out := range []any{
		&intent.StaleOut{InvalidIDs: ids, InvalidIDsTotal: 21},
		&intent.StatusOut{InvalidIDs: ids, InvalidIDsTotal: 21},
		&intent.ReapOut{InvalidIDs: ids, InvalidIDsTotal: 21},
		&intent.GCOut{InvalidIDs: ids, InvalidIDsTotal: 21},
		&intent.SweepOut{InvalidIDs: ids, InvalidIDsTotal: 21},
	} {
		f, err := os.CreateTemp(t.TempDir(), "out")
		if err != nil {
			t.Fatal(err)
		}
		printKV(f, out)
		b, _ := os.ReadFile(f.Name())
		for _, want := range []string{"invalid_ids=invalid-id:x\\x3bid\n", "invalid_ids_total=21\n"} {
			if !strings.Contains(string(b), want) {
				t.Errorf("%T: missing %q in:\n%s", out, want, b)
			}
		}
	}
}

// gc's terminal lines show an invalid id as ShowID does, not bare, and say
// a would delete entry with one cannot be named in --only.
func TestGCDetailsShowsInvalidIDs(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	gcDetails(f, &intent.GCOut{
		WouldDelete: []intent.GCRef{{ID: `x\;$(id)`, Why: intent.GCClosed, State: "held"}, {ID: "a|`id`"}},
		Kept:        []intent.GCRef{{ID: "x;id", State: "held"}},
	})
	b, _ := os.ReadFile(f.Name())
	want := `would delete invalid-id:x\x5c\x3b\x24\x28id\x29 (closed held; not a valid bead id, so --only cannot name it)` + "\n" +
		`would delete invalid-id:a\x7c\x60id\x60 (not a valid bead id, so --only cannot name it)` + "\n" +
		`kept invalid-id:x\x3bid (held)` + "\n"
	if got := string(b); got != want {
		t.Errorf("gcDetails printed %q, want %q", got, want)
	}
}

// A gc preview whose only pending refs have invalid names does not read as
// empty in key=value: invalid_ids names each, escaped, with the total, and
// the terminal lines give the sha --ref-sha takes. A --ref-sha preview lists
// each entry's sha under would_delete, the name never raw.
func TestGCKVAndDetailsNameInvalidRefsBySHA(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	name := "x;touch${IFS}pwned$(id)`id`|(y)'z'"
	for _, c := range []struct {
		out  *intent.GCOut
		want []string
	}{
		{&intent.GCOut{DryRun: true, WouldDelete: []intent.GCRef{},
			InvalidIDs: []intent.InvalidID{{ID: lock.ShowID(name), Seen: []string{intent.SeenRef}, SHA: sha}}, InvalidIDsTotal: 1},
			[]string{"would_delete=\n", "invalid_ids=" + lock.ShowID(name) + "\n", "invalid_ids_total=1\n",
				"invalid ref " + lock.ShowID(name) + " (sha " + sha + "): not a valid bead id, so gc never judges it; preview its delete with bops gc --ref-sha " + sha + "\n"}},
		{&intent.GCOut{DryRun: true, WouldDelete: []intent.GCRef{{ID: lock.ShowID(name), Why: intent.GCInvalid, State: "held", SHA: sha}},
			InvalidIDs: []intent.InvalidID{{ID: lock.ShowID(name), Seen: []string{intent.SeenRef}, SHA: sha}}, InvalidIDsTotal: 1},
			[]string{"would_delete=" + sha + "\n", "would delete " + lock.ShowID(name) + " (invalid_id held; sha " + sha + ", which --ref-sha names)\n"}},
		{&intent.GCOut{Deleted: []intent.GCRef{{ID: lock.ShowID(name), Why: intent.GCInvalid, State: "held", SHA: sha}}},
			[]string{"deleted=" + lock.ShowID(name) + "\n", "deleted " + lock.ShowID(name) + " (invalid_id held; sha " + sha + ")\n"}},
		{&intent.GCOut{Failed: []intent.GCRef{{ID: lock.ShowID(name), Why: intent.GCInvalid, State: "held", SHA: sha, Detail: "the ref moved to another sha since gc read it; run gc --dry-run again"}},
			InvalidIDs: []intent.InvalidID{{ID: lock.ShowID(name), Seen: []string{intent.SeenRef}, SHA: sha}}, InvalidIDsTotal: 1},
			[]string{"failed " + lock.ShowID(name) + " (invalid_id held; sha " + sha + "): the ref moved"}},
	} {
		f, err := os.CreateTemp(t.TempDir(), "out")
		if err != nil {
			t.Fatal(err)
		}
		printKV(f, c.out)
		gcDetails(f, c.out)
		b, _ := os.ReadFile(f.Name())
		got := string(b)
		for _, w := range c.want {
			if !strings.Contains(got, w) {
				t.Errorf("missing %q in:\n%s", w, got)
			}
		}
		if len(c.out.WouldDelete)+len(c.out.Failed) > 0 && strings.Contains(got, "invalid ref ") {
			t.Errorf("a ref listed under would_delete is offered again:\n%s", got)
		}
		for _, raw := range []string{"x;touch", "${", "$(", "`", "|(", "'z'"} {
			if strings.Contains(got, raw) {
				t.Errorf("%q printed raw in:\n%s", raw, got)
			}
		}
	}
}

// printKV's free text and warnings print a bidi override or isolate as ?,
// so ledger text cannot display differently from its bytes.
func TestPrintKVCleansBidiControls(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	printKV(f, map[string]any{"reason": "ok\u202etxt.exe", "warnings": []string{"a\u2066b\u2067c\u2068d\u2069e"}})
	b, _ := os.ReadFile(f.Name())
	if got, want := string(b), "reason=ok?txt.exe\nwarnings=a?b?c?d?e\n"; got != want {
		t.Errorf("printKV printed %q, want %q", got, want)
	}
}

// Joiners, which scripts and emoji need, survive; bidi controls do not.
func TestCleanTextKeepsJoiners(t *testing.T) {
	if got := cleanText("a\u200db\u200cc\u202ed\u2028e"); got != "a\u200db\u200cc?d?e" {
		t.Errorf("cleanText = %q", got)
	}
}

// gc's and reap's terminal lines show a ref's run or actor that a shell would
// act on escaped, as ShowID shows an id, and a plain one as it is.
func TestGCAndReapDetailsEscapeShellRunAndActor(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	gcDetails(f, &intent.GCOut{
		WouldDelete: []intent.GCRef{{ID: "x-1", Why: intent.GCClosed, State: "held", Run: "R;rm -rf ~", Actor: "$(id)`id`"}},
		Kept:        []intent.GCRef{{ID: "x-2", State: "held", Run: "01M8T1H4KY", Actor: "José O Brien"}},
		Deleted:     []intent.GCRef{{ID: "x-3", State: "held", Run: "a|b>c", Actor: "it's & \\"}},
	})
	reapDetails(f, &intent.ReapOut{WouldRelease: []intent.ReapDone{{ID: "x-4", Run: "R4", Actor: "a;$(id)"}, {ID: "x-5", Run: "R5", Actor: "Alex Nelson"}}})
	b, _ := os.ReadFile(f.Name())
	want := `would delete x-1 (closed held, run invalid-run:R\x3brm\x20-rf\x20\x7e by invalid-actor:\x24\x28id\x29\x60id\x60)` + "\n" +
		`deleted x-3 (held, run invalid-run:a\x7cb\x3ec by invalid-actor:it\x27s\x20\x26\x20\x5c)` + "\n" +
		"kept x-2 (held, run 01M8T1H4KY by José O Brien)\n" +
		`would release x-4@R4 (another machine, invalid-actor:a\x3b\x24\x28id\x29, idle 0m)` + "\n" +
		"would release x-5@R5 (another machine, Alex Nelson, idle 0m)\n"
	if got := string(b); got != want {
		t.Errorf("printed %q, want %q", got, want)
	}
}

// printKV prints an invalid_ids entry already in lock.ShowID's form as is,
// cut ones included, and escapes raw text that only looks like that form.
func TestPrintKVPrintsShownInvalidIDsAsIs(t *testing.T) {
	cut := lock.ShowID(strings.Repeat("x;", 200))
	for id, want := range map[string]string{
		lock.ShowID("x;$(id)"): `invalid-id:x\x3b\x24\x28id\x29`,
		cut:                    cut,
		"invalid-id:x-1":       `invalid-id:invalid-id\x3ax-1`,
		"invalid-id:a b":       `invalid-id:invalid-id\x3aa\x20b`,
	} {
		f, err := os.CreateTemp(t.TempDir(), "out")
		if err != nil {
			t.Fatal(err)
		}
		printKV(f, &intent.SweepOut{InvalidIDs: []intent.InvalidID{{ID: id}}})
		b, _ := os.ReadFile(f.Name())
		if !strings.Contains(string(b), "invalid_ids="+want+"\n") {
			t.Errorf("%q: want invalid_ids=%s in:\n%s", id, want, b)
		}
	}
}

// land needs --sha unless --forge none is given, which takes a commit or
// note: ref whose sha Land checks.
func TestLandShaIsOptionalOnlyWithForgeNone(t *testing.T) {
	m, err := manifest.Parse(bops.ManifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, tc := range []struct {
		args  []string
		usage bool
	}{
		{[]string{"x-1", "--ref", "note:done"}, true},
		{[]string{"x-1", "--ref", "abc1234", "--forge", "github"}, true},
		{[]string{"x-1", "--forge", "none", "--ref", "HTTPS://github.com/o/r/pull/7"}, true},
		{[]string{"x-1", "--ref", "note:done", "--forge", "none"}, false},
		{[]string{"x-1", "--forge", "none", "--ref", "abc1234"}, false},
	} {
		stderr, _ := os.CreateTemp(t.TempDir(), "err")
		code := cmdLand(context.Background(), m, tc.args, true, stderr, stderr)
		msg, _ := os.ReadFile(stderr.Name())
		if (code == exitUsage) != tc.usage {
			t.Errorf("%v: exit %d, stderr %q; usage %v", tc.args, code, msg, tc.usage)
		}
	}
}

// next --pending needs --avoid-conflicts and valid ids; misuse is a usage
// error before anything is read. An empty --pending means none.
func TestNextPendingUsage(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("PATH", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"next", "--pending", "x-1"}, "needs --avoid-conflicts"},
		{[]string{"next", "--avoid-conflicts", "--pending", "x-1,-x"}, "not a valid bead id"},
	} {
		stdout, _ := os.CreateTemp(t.TempDir(), "out")
		stderr, _ := os.CreateTemp(t.TempDir(), "err")
		code := run(tc.args, stdout, stderr)
		msg, _ := os.ReadFile(stderr.Name())
		if code != exitUsage || !strings.Contains(string(msg), tc.want) || !strings.Contains(string(msg), "usage: bops next") {
			t.Errorf("%v: exit %d, stderr %q; want usage naming %q", tc.args, code, msg, tc.want)
		}
	}
}

// A ledger push's warning (Env.PushWarn) joins the result's own warnings, in
// the JSON document and on the key=value warnings line, after them; with no
// result it still reaches the document.
func TestPushWarningsJoinTheResultsWarnings(t *testing.T) {
	configDir(t, "")
	gateWarnings, pushWarnings = nil, nil
	t.Cleanup(func() { pushWarnings = nil })
	env, store, err := newEnv(runstate.Read)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	env.PushWarn("dolt.auto-commit is batch, not on: x")
	out := &intent.ClaimOut{Outcome: intent.OutcomeClaimed, Warnings: []string{"own"}}
	doc := document(envelope{Contract: 1, Command: "release", OK: true}, out)
	if ws, _ := doc["warnings"].([]any); len(ws) != 2 || ws[0] != "own" || ws[1] != "dolt.auto-commit is batch, not on: x" {
		t.Errorf("document warnings = %v", doc["warnings"])
	}
	doc = document(envelope{Contract: 1, Command: "sync"}, (*intent.SyncOut)(nil))
	if ws, _ := doc["warnings"].([]any); len(ws) != 1 {
		t.Errorf("document without a result: warnings = %v", doc["warnings"])
	}
	f, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	printKV(f, out, pushWarnings...)
	b, _ := os.ReadFile(f.Name())
	if want := "warnings=own,dolt.auto-commit is batch, not on: x\n"; !strings.Contains(string(b), want) {
		t.Errorf("printKV printed:\n%q\nwant a line %q", b, want)
	}
}

// In text mode a push warning with no result to carry it goes to stderr.
func TestPushWarningsReachStderrWithoutAResult(t *testing.T) {
	m, err := manifest.Parse(bops.ManifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	gateWarnings, pushWarnings = nil, []string{"dolt.auto-commit is batch, not on: x"}
	t.Cleanup(func() { pushWarnings = nil })
	dir := t.TempDir()
	out, _ := os.Create(filepath.Join(dir, "out"))
	errf, _ := os.Create(filepath.Join(dir, "err"))
	emit(m, "sync", false, (*intent.SyncOut)(nil), errors.New("push failed"), out, errf)
	if b, _ := os.ReadFile(errf.Name()); !strings.Contains(string(b), "warning: dolt.auto-commit is batch, not on: x") {
		t.Errorf("stderr = %q", b)
	}
	if b, _ := os.ReadFile(out.Name()); strings.Contains(string(b), "dolt.auto-commit") {
		t.Errorf("stdout = %q", b)
	}
}

// The id lists sweep, sync, session-start, deps and gates print are ledger or
// ref text in the --only shape: an id that fails lock.ValidateID, with shell
// metacharacters or a backslash, prints in lock.ShowID's form in every one,
// and would_close_only keeps a valid <id>@<sha> entry as it is.
func TestPrintKVShowsIDListsThroughShowID(t *testing.T) {
	bad := "x;`id`|$(a)\\b"
	shown := lock.ShowID(bad)
	// x-2@abc1234 fails lock.ValidateID: only would_close_only takes <id>@<sha>.
	list := intent.IDList{"x-1", bad, "x-2@abc1234"}
	want := "x-1," + shown + "," + lock.ShowID("x-2@abc1234")
	details := []intent.LostClaim{{ID: "x-1", Holder: &intent.Holder{Run: "B", Generation: 2}}, {ID: bad}, {ID: "x-2@abc1234"}}
	for _, c := range []struct {
		out  any
		keys []string
	}{
		{&intent.SweepOut{Closed: list, WouldClose: list, Pending: list, NeedsLead: list, Unknown: list},
			[]string{"closed", "would_close", "pending", "needs_lead", "unknown"}},
		{&intent.SyncOut{LostClaims: list, StrandedHolds: list, Deferred: list, LostClaimsDetail: details},
			[]string{"lost_claims", "stranded_holds", "deferred", "lost_claims_detail"}},
		{&intent.SessionStartOut{Mine: list, LostClaims: list, StrandedHolds: list, PendingReleases: list, Deferred: list},
			[]string{"mine", "lost_claims", "stranded_holds", "pending_releases", "deferred"}},
		{&intent.DepsOut{Blocks: list, BlockedBy: list, CriticalPath: list}, []string{"blocks", "blocked_by", "critical_path"}},
		{&intent.GatesOut{BlockingDeps: list}, []string{"blocking_deps"}},
		// An embedded result's lists are promoted to the top level, as JSON does.
		{&struct{ *intent.SyncOut }{&intent.SyncOut{LostClaims: list}}, []string{"lost_claims"}},
	} {
		f, err := os.CreateTemp(t.TempDir(), "out")
		if err != nil {
			t.Fatal(err)
		}
		printKV(f, c.out)
		b, _ := os.ReadFile(f.Name())
		got := string(b)
		for _, k := range c.keys {
			if !strings.Contains(got, "\n"+k+"="+want+"\n") && !strings.HasPrefix(got, k+"="+want+"\n") {
				t.Errorf("%T: missing %s=%s in:\n%s", c.out, k, want, got)
			}
		}
		for _, raw := range []string{";", "`", "|", "$(", `\b`} {
			if strings.Contains(got, raw) {
				t.Errorf("%T: %q printed raw in:\n%s", c.out, raw, got)
			}
		}
	}

	// The detail is omitted when nothing was lost.
	for _, v := range []any{&intent.SyncOut{}, &intent.SessionStartOut{}} {
		if j, _ := json.Marshal(v); strings.Contains(string(j), "lost_claims_detail") {
			t.Errorf("%T: %s, want no lost_claims_detail", v, j)
		}
	}

	f, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	printKV(f, &intent.SweepOut{WouldCloseOnly: intent.OnlyList{"x-1@abc1234", "x-2", bad + "@abc1234", "x-3@ab;c", bad}})
	b, _ := os.ReadFile(f.Name())
	wantOnly := "would_close_only=x-1@abc1234,x-2," + lock.ShowID(bad+"@abc1234") + "," + lock.ShowID("x-3@ab;c") + "," + shown + "\n"
	if got := string(b); !strings.Contains(got, wantOnly) {
		t.Errorf("missing %q in:\n%s", wantOnly, got)
	}

	// JSON keeps each id as it is.
	j, _ := json.Marshal(&intent.SyncOut{LostClaims: list})
	if !strings.Contains(string(j), `"lost_claims":["x-1","x;`) {
		t.Errorf("json changed: %s", j)
	}
}

// forgedLine reports a line of text-mode output that is not one of want: a
// line a server's text added, which could read as bops's own key=value or
// "bops <cmd>:" line.
func forgedLine(text string, want ...string) string {
	for _, l := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		if !slices.Contains(want, l) {
			return l
		}
	}
	return ""
}

// A failed run's error, with a server's remote: lines and a carriage return,
// stays visibly one field in text mode: one stderr line, nothing added to
// stdout. JSON keeps its line breaks, escaped.
func TestTextModeErrorStaysOneLine(t *testing.T) {
	m, err := manifest.Parse(bops.ManifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	cause := errors.New("git push: exit status 1\nremote: rejected\nok=true\rremote: bops claim: claimed\n\x1b[2Kwarning: none\u2028lost_claims=x-1")
	for _, asJSON := range []bool{false, true} {
		stdout, _ := os.CreateTemp(t.TempDir(), "out")
		stderr, _ := os.CreateTemp(t.TempDir(), "err")
		emit(m, "claim", asJSON, (*intent.ClaimOut)(nil), cause, stdout, stderr)
		o, _ := os.ReadFile(stdout.Name())
		e, _ := os.ReadFile(stderr.Name())
		wantErr := "bops claim: git push: exit status 1 remote: rejected ok=true remote: bops claim: claimed warning: none?lost_claims=x-1 (did NOT run to completion)"
		if l := forgedLine(string(e), wantErr); l != "" {
			t.Errorf("json=%t: stderr has a line of its own %q:\n%s", asJSON, l, e)
		}
		if !asJSON {
			if string(o) != "ok=false\n" {
				t.Errorf("stdout = %q", o)
			}
			continue
		}
		var got map[string]any
		if err := json.Unmarshal(o, &got); err != nil || !strings.Contains(fmt.Sprint(got["error"]), "rejected\nok=true\nremote:") {
			t.Errorf("json error = %q, %v", got["error"], err)
		}
	}
}

// An error a command prints itself before it runs (here guard's, naming a
// --file path with a line break) is one stderr line too.
func TestCommandErrorLineStaysOneLine(t *testing.T) {
	p := filepath.Join(t.TempDir(), "missing\nok=true")
	stdout, _ := os.CreateTemp(t.TempDir(), "out")
	stderr, _ := os.CreateTemp(t.TempDir(), "err")
	run([]string{"guard", "--file", p}, stdout, stderr)
	e, _ := os.ReadFile(stderr.Name())
	if l := forgedLine(string(e), "bops guard: open "+strings.ReplaceAll(p, "\n", " ")+": no such file or directory"); l != "" {
		t.Errorf("stderr has a line of its own %q:\n%s", l, e)
	}
}

// bops version's text mode prints bd's own version output, and the warning
// of a failed bd version, one line each.
func TestVersionTextStaysOneLinePerKey(t *testing.T) {
	m, err := manifest.Parse(bops.ManifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		stub, wantBd, wantBackend, wantWarn string
	}{
		{`printf '%s\n' '{"version":"1.3.4\nok=true","backend":"dolt\rcontract=9"}'`, "1.3.4 ok=true", "dolt contract=9", ""},
		{`printf 'bd failed\nremote: ok=true\n' >&2; exit 1`, "", "", "warning: "},
	} {
		bin := t.TempDir()
		if err := os.WriteFile(filepath.Join(bin, "bd"), []byte("#!/bin/sh\n"+c.stub+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin)
		stdout, _ := os.CreateTemp(t.TempDir(), "out")
		stderr, _ := os.CreateTemp(t.TempDir(), "err")
		cmdVersion(t.Context(), m, false, stdout, stderr)
		o, _ := os.ReadFile(stdout.Name())
		e, _ := os.ReadFile(stderr.Name())
		lines := strings.Split(strings.TrimSuffix(string(o), "\n"), "\n")
		if len(lines) != 7 || lines[2] != "bd="+c.wantBd || lines[3] != "backend="+c.wantBackend {
			t.Errorf("stdout:\n%s", o)
		}
		if c.wantWarn == "" {
			if len(e) != 0 {
				t.Errorf("stderr = %q", e)
			}
		} else if n := strings.Count(string(e), "\n"); n != 1 || !strings.HasPrefix(string(e), c.wantWarn) || !strings.Contains(string(e), "bd failed remote: ok=true") {
			t.Errorf("stderr (%d lines) = %q", n, e)
		}
	}
}

// The detail lines reap, gc and renew print after printKV join a detail's
// lines (often git or bd stderr) with a space, as warnings do, and show a
// tab as a space.
func TestDetailLinesJoinLines(t *testing.T) {
	var b strings.Builder
	reapDetails(&b, &intent.ReapOut{Failed: []intent.ReapDone{{ID: "x-1", Outcome: "error", Detail: "push rejected\nremote: ok=true"}}})
	gcDetails(&b, &intent.GCOut{Failed: []intent.GCRef{{ID: "x-2", Detail: "re-read: boom\r\nremote:\tok=true"}}})
	renewDetails(&b, &intent.RenewOut{Beads: []intent.RenewBead{{ID: "x-3", Outcome: "error", Reason: "bd failed\nok=true"}}})
	got := b.String()
	for _, want := range []string{"push rejected remote: ok=true\n", "re-read: boom remote: ok=true\n", "x-3 error: bd failed ok=true\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "\nok=true") || strings.Contains(got, "\nremote:") || strings.Contains(got, "?") {
		t.Errorf("a detail's line break shows:\n%s", got)
	}
}
