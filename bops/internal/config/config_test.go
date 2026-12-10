package config_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/config"
)

// world is a repo root and an XDG config home, each optionally holding a file.
type world struct {
	repo, xdg string
	env       map[string]string
}

func newWorld(t *testing.T, repoJSON, userJSON string) *world {
	t.Helper()
	w := &world{repo: t.TempDir(), xdg: t.TempDir(), env: map[string]string{}}
	w.env["XDG_CONFIG_HOME"] = w.xdg
	if repoJSON != "" {
		write(t, filepath.Join(w.repo, ".bops.json"), repoJSON)
	}
	if userJSON != "" {
		write(t, filepath.Join(w.xdg, "bops", "config.json"), userJSON)
	}
	return w
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (w *world) load() (config.Config, error) {
	return config.Load(w.repo, func(k string) string { return w.env[k] })
}

func TestDefaultsWithNoFiles(t *testing.T) {
	c, err := newWorld(t, "", "").load()
	if err != nil {
		t.Fatal(err)
	}
	if c.StaleAfter() != 120*time.Minute || c.HoldFor() != 120*time.Minute {
		t.Errorf("stale=%v hold=%v, want 120m each", c.StaleAfter(), c.HoldFor())
	}
	if c.Forge != "auto" || c.Pool != "" || c.Caps != nil || c.LintStrict || c.NoteRequireNext {
		t.Errorf("defaults = %+v", c)
	}
}

func TestPrecedenceEnvOverUserOverRepo(t *testing.T) {
	w := newWorld(t,
		`{"pool":"repo","caps":["a"],"stale_minutes":30,"hold_minutes":45,"forge":"github","lint":{"strict":true,"disable":["W05"]},"note":{"require_next":true}}`,
		`{"pool":"user","stale_minutes":60}`)
	w.env["BOPS_STALE_MINUTES"] = "90"
	w.env["BOPS_CAPS"] = "gpu, net"
	c, err := w.load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Pool != "user" {
		t.Errorf("pool = %q, want user over repo", c.Pool)
	}
	if c.StaleAfter() != 90*time.Minute {
		t.Errorf("stale = %v, want env 90m over user and repo", c.StaleAfter())
	}
	if c.HoldFor() != 45*time.Minute || c.Forge != "github" || !c.LintStrict || !c.NoteRequireNext {
		t.Errorf("repo keys not kept: %+v", c)
	}
	if !slices.Equal(c.Caps, []string{"gpu", "net"}) || !slices.Equal(c.LintDisable, []string{"W05"}) {
		t.Errorf("caps=%v disable=%v", c.Caps, c.LintDisable)
	}
}

func TestLockRemote(t *testing.T) {
	c, err := newWorld(t, "", "").load()
	if err != nil || c.LockRemote != "origin" {
		t.Fatalf("default lock.remote = %q, %v; want origin", c.LockRemote, err)
	}
	w := newWorld(t, `{"lock":{"remote":"upstream"}}`, "")
	if c, err = w.load(); err != nil || c.LockRemote != "upstream" {
		t.Fatalf("repo lock.remote = %q, %v; want upstream", c.LockRemote, err)
	}
	w.env["BOPS_LOCK_REMOTE"] = "team_mirror-2"
	if c, err = w.load(); err != nil || c.LockRemote != "team_mirror-2" {
		t.Fatalf("env lock.remote = %q, %v; want team_mirror-2 over the file", c.LockRemote, err)
	}
}

func TestUserConfigFallsBackToHomeDotConfig(t *testing.T) {
	w := newWorld(t, "", "")
	home := t.TempDir()
	write(t, filepath.Join(home, ".config", "bops", "config.json"), `{"hold_minutes":5}`)
	delete(w.env, "XDG_CONFIG_HOME")
	w.env["HOME"] = home
	c, err := w.load()
	if err != nil {
		t.Fatal(err)
	}
	if c.HoldFor() != 5*time.Minute {
		t.Errorf("hold = %v, want 5m from ~/.config", c.HoldFor())
	}
}

func TestRejectsBadConfig(t *testing.T) {
	for _, tc := range []struct {
		name, repo string
		env        map[string]string
		want       string
	}{
		{"unknown key", `{"stale_minuets":10}`, nil, `unknown key "stale_minuets"`},
		{"unknown nested key", `{"lint":{"strikt":true}}`, nil, `unknown key "lint.strikt"`},
		{"wrong type", `{"stale_minutes":"10"}`, nil, `stale_minutes: want a whole number of minutes`},
		{"fraction", `{"stale_minutes":1.5}`, nil, `stale_minutes: want a whole number of minutes`},
		{"zero", `{"hold_minutes":0}`, nil, `hold_minutes: want at least 1`},
		{"caps not a list", `{"caps":"gpu"}`, nil, `caps: want a list of strings`},
		{"bad forge", `{"forge":"gitea"}`, nil, `forge: want one of auto, github, gitlab, none`},
		{"section not an object", `{"lint":true}`, nil, `lint: want an object`},
		{"invalid json", `{"pool":`, nil, `.bops.json`},
		{"bad env int", "", map[string]string{"BOPS_STALE_MINUTES": "2h"}, `BOPS_STALE_MINUTES: want a whole number of minutes`},
		{"bad env bool", "", map[string]string{"BOPS_LINT_STRICT": "yes please"}, `BOPS_LINT_STRICT: want true or false`},
		{"empty lock remote", `{"lock":{"remote":""}}`, nil, `lock.remote: want a git remote name`},
		{"lock remote not a string", `{"lock":{"remote":7}}`, nil, `lock.remote: want a string`},
		{"lock remote looks like a flag", `{"lock":{"remote":"-upstream"}}`, nil, `lock.remote: want a git remote name`},
		{"lock remote is a URL", "", map[string]string{"BOPS_LOCK_REMOTE": "git@github.com:a/b.git"}, `BOPS_LOCK_REMOTE: lock.remote: want a git remote name`},
		{"lock remote with a space", "", map[string]string{"BOPS_LOCK_REMOTE": "my remote"}, `BOPS_LOCK_REMOTE`},
		{"lock remote with dots", "", map[string]string{"BOPS_LOCK_REMOTE": "a..b"}, `BOPS_LOCK_REMOTE`},
		{"lock remote ending .lock", "", map[string]string{"BOPS_LOCK_REMOTE": "up.lock"}, `BOPS_LOCK_REMOTE`},
	} {
		w := newWorld(t, tc.repo, "")
		for k, v := range tc.env {
			w.env[k] = v
		}
		_, err := w.load()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want it to mention %q", tc.name, err, tc.want)
		}
	}
}

func TestBadUserFileNamesItsPath(t *testing.T) {
	w := newWorld(t, "", `{"nope":1}`)
	_, err := w.load()
	if err == nil || !strings.Contains(err.Error(), filepath.Join("bops", "config.json")) {
		t.Fatalf("err = %v, want the user file's path", err)
	}
}

func TestLockModeDefaultsToRef(t *testing.T) {
	c, err := newWorld(t, "", "").load()
	if err != nil || c.LockMode != config.LockRef || c.LockOff() {
		t.Fatalf("lock mode %q, off=%v, err %v", c.LockMode, c.LockOff(), err)
	}
}

func TestLockModeNoneFromTheRepoFile(t *testing.T) {
	w := newWorld(t, `{"lock":{"mode":"none"}}`, "")
	w.env["BOPS_LOCK_MODE"] = "none" // repeating the repo's choice is allowed
	c, err := w.load()
	if err != nil || c.LockMode != config.LockNone || !c.LockOff() {
		t.Fatalf("lock mode %q, err %v", c.LockMode, err)
	}
}

// Turning the lock off on one machine of a shared ledger would silently drop
// that machine's protection, so only the committed file may turn it off.
func TestLockModeNoneRefusedOutsideTheRepoFile(t *testing.T) {
	w := newWorld(t, "", `{"lock":{"mode":"none"}}`)
	if _, err := w.load(); err == nil || !strings.Contains(err.Error(), "config.json") || !strings.Contains(err.Error(), ".bops.json") {
		t.Errorf("user file: err = %v, want it to name the file and point at .bops.json", err)
	}
	w = newWorld(t, "", "")
	w.env["BOPS_LOCK_MODE"] = "none"
	if _, err := w.load(); err == nil || !strings.Contains(err.Error(), "BOPS_LOCK_MODE") || !strings.Contains(err.Error(), ".bops.json") {
		t.Errorf("env: err = %v, want it to name BOPS_LOCK_MODE and point at .bops.json", err)
	}
}

func TestLockModeRefMayOverrideTheRepoFile(t *testing.T) {
	w := newWorld(t, `{"lock":{"mode":"none"}}`, "")
	w.env["BOPS_LOCK_MODE"] = "ref"
	c, err := w.load()
	if err != nil || c.LockMode != config.LockRef {
		t.Fatalf("lock mode %q, err %v", c.LockMode, err)
	}
}

func TestLockModeRejectsUnknownValue(t *testing.T) {
	_, err := newWorld(t, `{"lock":{"mode":"off"}}`, "").load()
	if err == nil || !strings.Contains(err.Error(), "lock.mode") {
		t.Fatalf("err = %v", err)
	}
}

// blocking_labels from the committed file reach every machine: a user file or
// BOPS_BLOCKING_LABELS can add labels but never drop the repo's (bops-yja).
func TestBlockingLabelsAddAcrossLayers(t *testing.T) {
	c, err := newWorld(t, "", "").load()
	if err != nil || c.BlockingLabels != nil {
		t.Fatalf("default = %v, %v; want none", c.BlockingLabels, err)
	}
	w := newWorld(t, `{"blocking_labels":["frozen"]}`, `{"blocking_labels":[]}`)
	if c, err = w.load(); err != nil || !slices.Equal(c.BlockingLabels, []string{"frozen"}) {
		t.Fatalf("an empty user list dropped the repo's: %v, %v", c.BlockingLabels, err)
	}
	w = newWorld(t, `{"blocking_labels":["frozen"]}`, `{"blocking_labels":["mine","frozen"]}`)
	w.env["BOPS_BLOCKING_LABELS"] = "late, mine"
	if c, err = w.load(); err != nil || !slices.Equal(c.BlockingLabels, []string{"frozen", "late", "mine"}) {
		t.Fatalf("layers = %v, %v; want frozen,late,mine", c.BlockingLabels, err)
	}
	for _, bad := range []string{`{"blocking_labels":[""]}`, `{"blocking_labels":["a b"]}`, `{"blocking_labels":["a,b"]}`, `{"blocking_labels":"frozen"}`, `{"blocking_labels":["a\u00a0b"]}`, `{"blocking_labels":["a\u000bb"]}`, `{"blocking_labels":["fro\u200bzen"]}`} {
		if _, err := newWorld(t, bad, "").load(); err == nil || !strings.Contains(err.Error(), "blocking_labels") {
			t.Errorf("%s: err = %v, want a blocking_labels error", bad, err)
		}
	}
}

// blocking_labels refuses bops's own labels: blocking on bops:hold would turn
// W12's timed cool-off into a permanent exclusion with a second, confusing
// reason, and run: and pool: labels belong to claims and pools (bops-jmp).
func TestBlockingLabelsRefuseBopsOwnLabels(t *testing.T) {
	for _, l := range []string{"bops:hold", "bops:landing", "run:01ABC", "pool:main"} {
		_, err := newWorld(t, `{"blocking_labels":["frozen","`+l+`"]}`, "").load()
		if err == nil || !strings.Contains(err.Error(), l) || !strings.Contains(err.Error(), "bops") {
			t.Errorf("%s: err = %v, want a refusal naming it", l, err)
		}
	}
	w := newWorld(t, "", "")
	w.env["BOPS_BLOCKING_LABELS"] = "run:x"
	if _, err := w.load(); err == nil || !strings.Contains(err.Error(), "BOPS_BLOCKING_LABELS") {
		t.Errorf("env: err = %v", err)
	}
	if c, err := newWorld(t, `{"blocking_labels":["bopsish","runner","pooled"]}`, "").load(); err != nil || len(c.BlockingLabels) != 3 {
		t.Errorf("labels that only start like bops's must pass: %v, %v", c.BlockingLabels, err)
	}
}

// W15 in lint.disable would undo blocking_labels' promise that no layer drops
// the repo's labels, so only the committed file may disable it, as with
// lock.mode none (bops-jmp).
func TestLintDisableW15OnlyFromTheRepoFile(t *testing.T) {
	w := newWorld(t, `{"blocking_labels":["frozen"]}`, `{"lint":{"disable":["W03","W15"]}}`)
	if _, err := w.load(); err == nil || !strings.Contains(err.Error(), "config.json") || !strings.Contains(err.Error(), "W15") {
		t.Errorf("user file: err = %v, want it to name the file and W15", err)
	}
	w = newWorld(t, "", "")
	w.env["BOPS_LINT_DISABLE"] = "W15"
	if _, err := w.load(); err == nil || !strings.Contains(err.Error(), "BOPS_LINT_DISABLE") {
		t.Errorf("env: err = %v", err)
	}
	for _, v := range []string{`["w15"]`, `[" W15 "]`} { // a rule id is not dodged by case or spaces
		if _, err := newWorld(t, "", `{"lint":{"disable":`+v+`}}`).load(); err == nil || !strings.Contains(err.Error(), "W15") {
			t.Errorf("%s: err = %v", v, err)
		}
	}
	if c, err := newWorld(t, `{"lint":{"disable":["W15"]}}`, "").load(); err != nil || len(c.LintDisable) != 1 {
		t.Errorf("the repo file may disable W15: %v, %v", c.LintDisable, err)
	}
	if _, err := newWorld(t, `{"lint":{"disable":["W15"]}}`, `{"lint":{"disable":["W15","W03"]}}`).load(); err != nil {
		t.Errorf("a layer may keep W15 disabled when the repo file does: %v", err)
	}
	if _, err := newWorld(t, "", `{"lint":{"disable":["W03"]}}`).load(); err != nil {
		t.Errorf("other rules stay free to disable: %v", err)
	}
}

// A shorter stale window takes over other machines' claims sooner, so only the
// committed file may shorten it; any layer may lengthen it (bops-i08).
func TestStaleMinutesShortenedOnlyByTheRepoFile(t *testing.T) {
	if _, err := newWorld(t, `{"stale_minutes":60}`, `{"stale_minutes":30}`).load(); err == nil || !strings.Contains(err.Error(), "config.json") || !strings.Contains(err.Error(), "stale_minutes 30") {
		t.Errorf("user file shorter than the repo's: err = %v", err)
	}
	if _, err := newWorld(t, "", `{"stale_minutes":119}`).load(); err == nil || !strings.Contains(err.Error(), "shorter than 120") {
		t.Errorf("user file shorter than the default: err = %v", err)
	}
	w := newWorld(t, `{"stale_minutes":60}`, "")
	w.env["BOPS_STALE_MINUTES"] = "59"
	if _, err := w.load(); err == nil || !strings.Contains(err.Error(), "BOPS_STALE_MINUTES") {
		t.Errorf("env shorter than the repo's: err = %v", err)
	}
	if c, err := newWorld(t, `{"stale_minutes":30}`, "").load(); err != nil || c.StaleAfter() != 30*time.Minute {
		t.Errorf("the repo file may shorten it: %v, %v", c.StaleAfter(), err)
	}
	w = newWorld(t, `{"stale_minutes":30}`, `{"stale_minutes":30}`)
	w.env["BOPS_STALE_MINUTES"] = "240"
	if c, err := w.load(); err != nil || c.StaleAfter() != 240*time.Minute {
		t.Errorf("equal and longer stay allowed: %v, %v", c.StaleAfter(), err)
	}
}

func TestMinBopsOnlyFromTheRepoFile(t *testing.T) {
	if c, err := newWorld(t, `{"min_bops":"v0.6.0"}`, "").load(); err != nil || c.MinBops != "0.6.0" {
		t.Errorf("repo file: min_bops = %q, err = %v; want 0.6.0", c.MinBops, err)
	}
	if _, err := newWorld(t, "", `{"min_bops":"0.6.0"}`).load(); err == nil || !strings.Contains(err.Error(), "config.json") || !strings.Contains(err.Error(), "only from .bops.json") {
		t.Errorf("user file: err = %v", err)
	}
	w := newWorld(t, `{"min_bops":"0.6.0"}`, "")
	w.env["BOPS_MIN_BOPS"] = "0.1.0"
	if _, err := w.load(); err == nil || !strings.Contains(err.Error(), "BOPS_MIN_BOPS") {
		t.Errorf("env lowering it: err = %v", err)
	}
	w = newWorld(t, `{"min_bops":"0.6.0"}`, `{"min_bops":"v0.6.0"}`)
	w.env["BOPS_MIN_BOPS"] = "0.6.0"
	if c, err := w.load(); err != nil || c.MinBops != "0.6.0" {
		t.Errorf("repeating the repo's value: %q, %v", c.MinBops, err)
	}
	for _, bad := range []string{`"0.6"`, `"0.6.0-rc1"`, `"latest"`, `"01.2.3"`, `6`} {
		if _, err := newWorld(t, `{"min_bops":`+bad+`}`, "").load(); err == nil || !strings.Contains(err.Error(), "min_bops") {
			t.Errorf("min_bops %s: err = %v, want a min_bops error", bad, err)
		}
	}
}

func TestBelowMin(t *testing.T) {
	cases := []struct {
		running, min string
		below, known bool
	}{
		{"v0.5.1", "0.5.1", false, true},
		{"0.5.1", "0.5.2", true, true},
		{"v0.6.0", "0.5.9", false, true},
		{"v1.0.0", "0.99.99", false, true},
		{"v0.5.10", "0.5.9", false, true},
		{"v0.5.2-0.20261120000000-abcdef123456", "0.5.2", true, true},
		{"v0.5.2-0.20261120000000-abcdef123456", "0.5.1", false, true},
		{"v0.5.2+dirty", "0.5.2", false, true},
		{"dev", "0.5.1", false, false},
		{"(devel)", "0.5.1", false, false},
	}
	for _, c := range cases {
		if below, known := config.BelowMin(c.running, c.min); below != c.below || known != c.known {
			t.Errorf("BelowMin(%q, %q) = %v, %v; want %v, %v", c.running, c.min, below, known, c.below, c.known)
		}
	}
}

// branch_pattern shapes the skill a repo commits, so only .bops.json sets
// it, and it must be a branch name the skill can show unquoted (bops-onn).
// It must carry <id> bounded by an end or one of / - _ ., the token reap finds
// a bead's branch by, or reap would release a claim whose pushed work sits on
// a branch it cannot see.
func TestBranchPatternOnlyFromTheRepoFile(t *testing.T) {
	if c, err := newWorld(t, "", "").load(); err != nil || c.BranchPattern != config.DefaultBranchPattern {
		t.Errorf("default: %q, %v", c.BranchPattern, err)
	}
	for _, ok := range []string{"feat/<slug>-<id>", "<id>", "<type>/<id>_<slug>", "bead_<id>.1", "<slug><id>/<id>", strings.Repeat("a", 35) + "/<id>"} {
		if c, err := newWorld(t, `{"branch_pattern":"`+ok+`"}`, "").load(); err != nil || c.BranchPattern != ok {
			t.Errorf("repo file %q: %q, %v", ok, c.BranchPattern, err)
		}
	}
	if _, err := newWorld(t, "", `{"branch_pattern":"x/<id>"}`).load(); err == nil || !strings.Contains(err.Error(), "only from .bops.json") {
		t.Errorf("user file: err = %v", err)
	}
	w := newWorld(t, `{"branch_pattern":"x/<id>"}`, "")
	w.env["BOPS_BRANCH_PATTERN"] = "y/<id>"
	if _, err := w.load(); err == nil || !strings.Contains(err.Error(), "BOPS_BRANCH_PATTERN") {
		t.Errorf("env: err = %v", err)
	}
	for _, bad := range []string{`"a b"`, "\"a`b\"", `"-x"`, `"/x"`, `"x/"`, `"x..y"`, `"x//y"`, `"x.lock"`, `"x."`, `"<ID>"`, `"<id"`, `""`, `"` + strings.Repeat("a", 36) + `/<id>"`, `5`,
		`"feat/<slug>"`, `"<type>/<slug>-<suffix>"`, `"work/<ids>"`, `"bead<id>"`, `"<id>x"`, `"<slug><id>"`, `"<id><slug>"`, `"work/x<id>y-<id>z"`,
		`".<id>"`, `"feat/.<id>"`, `"x.lock/<id>"`} {
		if _, err := newWorld(t, `{"branch_pattern":`+bad+`}`, "").load(); err == nil || !strings.Contains(err.Error(), "branch_pattern") {
			t.Errorf("branch_pattern %s: err = %v, want a branch_pattern error", bad, err)
		}
	}
}

// This repo's committed .bops.json raises min_bops past v0.5.1, so a clone on
// a bops that records a landing without op= (and leaves a landing ref gc keeps
// for good on a reopened bead) is refused on writes (bops-aqum). A build with
// no version, such as the maintainers' own `go install` of a checkout, is not
// compared at all, so the floor does not refuse it.
func TestRepoMinBopsIsPastTheLegacyLandingRelease(t *testing.T) {
	xdg := t.TempDir()
	c, err := config.Load(filepath.Join("..", "..", ".."), func(k string) string {
		if k == "XDG_CONFIG_HOME" {
			return xdg
		}
		return ""
	})
	if err != nil {
		t.Fatal(err)
	}
	if below, known := config.BelowMin("v0.5.1", c.MinBops); !known || !below {
		t.Errorf("min_bops %q: v0.5.1 below = %v, known = %v; want it refused", c.MinBops, below, known)
	}
	if below, known := config.BelowMin("v"+c.MinBops, c.MinBops); !known || below {
		t.Errorf("min_bops %q refuses the release it names", c.MinBops)
	}
	if below, known := config.BelowMin("dev", c.MinBops); known || below {
		t.Errorf("min_bops %q: a dev build is compared (below = %v, known = %v)", c.MinBops, below, known)
	}
}
