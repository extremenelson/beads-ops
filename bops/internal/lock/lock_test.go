package lock

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// These tests drive real git against a bare repository. The fault wrapper sits
// on the Git seam and loses replies or changes the remote at exact moments.

var ctx = context.Background()

func sh(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func bare(t *testing.T) string {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	path := filepath.Join(t.TempDir(), "remote.git")
	sh(t, filepath.Dir(path), "init", "-q", "--bare", path)
	return path
}

type fault struct {
	Exec
	before func(c Cmd) (Output, error, bool) // returns true to skip the real call
	after  func(c Cmd, out Output, err error) (Output, error)
}

func (f *fault) Run(ctx context.Context, c Cmd) (Output, error) {
	if f.before != nil {
		if out, err, skip := f.before(c); skip {
			return out, err
		}
	}
	out, err := f.Exec.Run(ctx, c)
	if f.after != nil {
		return f.after(c, out, err)
	}
	return out, err
}

type memJournal struct {
	entries map[string]runstate.Entry
	fail    map[string]error
}

func newJournal() *memJournal {
	return &memJournal{entries: map[string]runstate.Entry{}, fail: map[string]error{}}
}

func (j *memJournal) Entry(id string) (runstate.Entry, bool) { e, ok := j.entries[id]; return e, ok }
func (j *memJournal) Intend(id, sha string) error {
	if err := j.fail["intend"]; err != nil {
		return err
	}
	e, ok := j.entries[id]
	if !ok {
		e.Phase = runstate.PhasePushing
	}
	e.Intended = sha
	j.entries[id] = e
	return nil
}
func (j *memJournal) Confirm(id, sha string) error {
	if err := j.fail["confirm"]; err != nil {
		return err
	}
	e := j.entries[id]
	e.SHA, e.Intended, e.Phase = sha, "", runstate.PhaseHeld
	j.entries[id] = e
	return nil
}
func (j *memJournal) Abandon(id string) error {
	e, ok := j.entries[id]
	if !ok {
		return nil
	}
	if e.Phase == runstate.PhasePushing {
		delete(j.entries, id)
		return nil
	}
	e.Intended = ""
	j.entries[id] = e
	return nil
}
func (j *memJournal) IntendDelete(id, sha string) error {
	if e, ok := j.entries[id]; ok && (sha == "" || e.SHA == sha) {
		e.DeletePending = true
		j.entries[id] = e
	}
	return nil
}
func (j *memJournal) Drop(id string) error { delete(j.entries, id); return nil }
func (j *memJournal) DropAt(id, sha string) error {
	if e, ok := j.entries[id]; ok && (sha == "" || e.At(sha)) {
		delete(j.entries, id)
	}
	return nil
}

type side struct {
	lock *Lock
	git  *fault
	jr   *memJournal
	dir  string
}

func client(t *testing.T, remote, run string) *side {
	t.Helper()
	dir := filepath.Join(t.TempDir(), run)
	sh(t, filepath.Dir(dir), "clone", "-q", remote, dir)
	f := &fault{Exec: Exec{Dir: dir}}
	j := newJournal()
	return &side{lock: &Lock{Git: f, Journal: j, Run: run, Actor: "actor-" + run}, git: f, jr: j, dir: dir}
}

func acquire(t *testing.T, s *side, id string) string {
	t.Helper()
	res, err := s.lock.Acquire(ctx, id)
	if err != nil || res.Outcome != Owned {
		t.Fatalf("acquire: %+v, %v", res, err)
	}
	return res.SHA
}

func isPush(c Cmd) bool { return c.Args[0] == "push" }

// loseReply applies the next push and then pretends the network died.
func loseReply(s *side) {
	s.git.after = func(c Cmd, out Output, err error) (Output, error) {
		if isPush(c) {
			s.git.after = nil
			return Output{Stderr: "fatal: the remote end hung up unexpectedly"}, errors.New("exit status 128")
		}
		return out, err
	}
}

// dropNetwork fails every push before it leaves the machine.
func dropPushes(s *side) {
	s.git.before = func(c Cmd) (Output, error, bool) {
		return Output{Stderr: "fatal: unable to access remote"}, errors.New("exit status 128"), isPush(c)
	}
}

func TestAcquireWritesTheMessage(t *testing.T) {
	r := bare(t)
	a := client(t, r, "A")
	a.lock.Now = func() time.Time { return time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC) }
	sha := acquire(t, a, "bops-1.2")

	if e := a.jr.entries["bops-1.2"]; e.SHA != sha || e.Phase != runstate.PhaseHeld || e.Intended != "" {
		t.Errorf("journal = %+v", e)
	}
	ref, err := a.lock.Read(ctx, "bops-1.2")
	if err != nil || ref == nil {
		t.Fatalf("read: %v, %v", ref, err)
	}
	if ref.Run != "A" || ref.Actor != "actor-A" || ref.State != StateHeld || ref.Nonce == "" || ref.SHA != sha || ref.At.Year() != 2026 {
		t.Errorf("ref = %+v", ref)
	}
	if got := sh(t, a.dir, "log", "-1", "--format=%an <%ae>|%cn <%ce>", sha); got != "bops <bops@invalid>|bops <bops@invalid>" {
		t.Errorf("identity = %q", got)
	}
}

// LiveMany reads several refs in one ls-remote, leaves out one that is absent,
// reads none when an id is invalid, and reports a failed read (bops-d07).
func TestLiveManyReadsSeveralRefsInOneCall(t *testing.T) {
	r := bare(t)
	a := client(t, r, "A")
	sha1, sha2 := acquire(t, a, "x-1"), acquire(t, a, "x-2")
	reads := 0
	a.git.before = func(c Cmd) (Output, error, bool) {
		if c.Args[0] == "ls-remote" {
			reads++
		}
		return Output{}, nil, false
	}
	got, err := a.lock.LiveMany(ctx, []string{"x-1", "x-2", "x-3"})
	if err != nil || len(got) != 2 || got["x-1"] != sha1 || got["x-2"] != sha2 {
		t.Fatalf("got %v, %v; want x-1 and x-2 only", got, err)
	}
	if _, ok := got["x-3"]; ok {
		t.Error("an absent ref must be left out")
	}
	if reads != 1 {
		t.Errorf("ls-remote calls = %d, want 1", reads)
	}

	reads = 0
	if got, err := a.lock.LiveMany(ctx, []string{"x-1", "../bad"}); err == nil || got != nil || CodeOf(err) != CodeBadID || reads != 0 {
		t.Errorf("an invalid id: %v, %v, %d reads; want bad_id and no read", got, err, reads)
	}
	if got, err := a.lock.LiveMany(ctx, nil); err != nil || len(got) != 0 || reads != 0 {
		t.Errorf("no ids: %v, %v, %d reads; want none", got, err, reads)
	}

	a.git.before = func(c Cmd) (Output, error, bool) {
		return Output{Stderr: "fatal: unable to access remote"}, errors.New("exit status 128"), c.Args[0] == "ls-remote"
	}
	if got, err := a.lock.LiveMany(ctx, []string{"x-1"}); err == nil || got != nil {
		t.Errorf("a failed read: %v, %v; want an error", got, err)
	}
}

func TestSecondAcquireLosesAndNamesTheHolder(t *testing.T) {
	r := bare(t)
	a, b := client(t, r, "A"), client(t, r, "B")
	sha := acquire(t, a, "x-1")

	res, err := b.lock.Acquire(ctx, "x-1")
	if err != nil || res.Outcome != Lost {
		t.Fatalf("got %+v, %v", res, err)
	}
	if res.Holder == nil || res.Holder.Run != "A" || res.Holder.SHA != sha {
		t.Errorf("holder = %+v", res.Holder)
	}
	if _, ok := b.jr.entries["x-1"]; ok {
		t.Error("a loser keeps no journal entry")
	}
	seen, err := b.lock.Seen(ctx)
	if err != nil || len(seen) != 1 || seen[0].ID != "x-1" {
		t.Errorf("seen = %+v, %v", seen, err)
	}
}

// A lost reply on any write must not read as a loss of the bead.
func TestLostReplyIsAdopted(t *testing.T) {
	r := bare(t)
	a := client(t, r, "A")

	loseReply(a)
	res, err := a.lock.Acquire(ctx, "x-1")
	if err != nil || res.Outcome != Owned {
		t.Fatalf("create: %+v, %v", res, err)
	}
	first := res.SHA

	loseReply(a)
	res, err = a.lock.Replace(ctx, "x-1", first, StateHeld)
	if err != nil || res.Outcome != Owned || res.SHA == first {
		t.Fatalf("refresh: %+v, %v", res, err)
	}

	loseReply(a)
	landing, err := a.lock.Replace(ctx, "x-1", res.SHA, StateLanding)
	if err != nil || landing.Outcome != Owned {
		t.Fatalf("landing: %+v, %v", landing, err)
	}

	b := client(t, r, "B") // takeover from another clone, as force and resume do
	loseReply(b)
	took, err := b.lock.Replace(ctx, "x-1", landing.SHA, StateHeld)
	if err != nil || took.Outcome != Owned {
		t.Fatalf("takeover: %+v, %v", took, err)
	}

	loseReply(b)
	gone, err := b.lock.Delete(ctx, "x-1", took.SHA)
	if err != nil || gone.Outcome != Gone {
		t.Fatalf("delete: %+v, %v", gone, err)
	}
	if _, found, _ := b.lock.Live(ctx, "x-1"); found {
		t.Error("ref should be gone")
	}
}

// A failed refresh with the ref unchanged is a network problem. Calling it
// lost would drop a bead the run still owns.
func TestFailedRefreshIsNotLost(t *testing.T) {
	r := bare(t)
	a := client(t, r, "A")
	sha := acquire(t, a, "x-1")
	dropPushes(a)

	res, err := a.lock.Replace(ctx, "x-1", sha, StateHeld)
	if CodeOf(err) != CodeUnreachable {
		t.Fatalf("got %+v, %v", res, err)
	}
	e := a.jr.entries["x-1"]
	if e.SHA != sha || e.Intended == "" {
		t.Errorf("journal should keep the claim and the intent: %+v", e)
	}
	out, err := a.lock.Settle("x-1", sha)
	if err != nil || out != Kept {
		t.Errorf("settle = %v, %v", out, err)
	}
	if e := a.jr.entries["x-1"]; e.Intended != "" || e.SHA != sha {
		t.Errorf("after settle: %+v", e)
	}
}

// A journal entry at the live sha does not make another run's held claim
// this hold's: Settle finds it displaced, and adopts nothing (bops-z6k5). A
// landing at that sha is not judged by its run: a stranded hold's done
// release is landed by whichever run finishes it.
func TestSettleOfAnotherRunsHeldRefAtTheHoldsSHAIsDisplaced(t *testing.T) {
	// writer is the run whose Replace wrote the ref; a given hold (a release
	// pending) and a ref naming the Lock's own run are not judged foreign.
	for _, c := range []struct {
		writer   string
		state    string
		intended bool
		given    bool
		want     Reconcile
	}{
		{"B", StateHeld, false, false, Displaced},
		{"B", StateHeld, true, false, Displaced},
		{"B", StateLanding, false, false, Unchanged},
		{"B", StateHeld, false, true, Unchanged},
		{"A", StateHeld, false, false, Unchanged},
	} {
		t.Run(fmt.Sprintf("%s %s intended=%v given=%v", c.writer, c.state, c.intended, c.given), func(t *testing.T) {
			r := bare(t)
			a, b := client(t, r, "A"), client(t, r, "B")
			sha := acquire(t, a, "x-1")
			w := b
			if c.writer == "A" {
				w = a
			}
			res, err := w.lock.Replace(ctx, "x-1", sha, c.state)
			if err != nil || res.Outcome != Owned {
				t.Fatalf("replace: %+v, %v", res, err)
			}
			if ref, err := a.lock.Read(ctx, "x-1"); err != nil || ref == nil || ref.Run != c.writer {
				t.Fatalf("read: %+v, %v", ref, err)
			}
			e := runstate.Entry{SHA: res.SHA, Phase: runstate.PhaseHeld, DeletePending: c.given}
			if c.intended {
				e = runstate.Entry{SHA: sha, Intended: res.SHA, Phase: runstate.PhaseHeld}
			}
			a.jr.entries["x-1"] = e
			out, err := a.lock.Settle("x-1", res.SHA)
			if err != nil || out != c.want {
				t.Fatalf("settle = %v, %v; want %v", out, err, c.want)
			}
			if got := a.jr.entries["x-1"]; got != e {
				t.Errorf("entry = %+v; want it left as %+v", got, e)
			}
		})
	}
}

func TestReplaceWithStaleLeaseIsLost(t *testing.T) {
	r := bare(t)
	a, b := client(t, r, "A"), client(t, r, "B")
	sha := acquire(t, a, "x-1")
	if res, err := b.lock.Replace(ctx, "x-1", sha, StateHeld); err != nil || res.Outcome != Owned {
		t.Fatalf("takeover: %+v, %v", res, err)
	}
	res, err := a.lock.Replace(ctx, "x-1", sha, StateHeld)
	if err != nil || res.Outcome != Lost || res.Holder == nil || res.Holder.Run != "B" {
		t.Fatalf("got %+v, %v", res, err)
	}
	if a.jr.entries["x-1"].Intended != "" {
		t.Error("intent should be cleared")
	}
}

func TestReplaceOfDeletedRefIsLost(t *testing.T) {
	r := bare(t)
	a, b := client(t, r, "A"), client(t, r, "B")
	sha := acquire(t, a, "x-1")
	if res, err := b.lock.Delete(ctx, "x-1", sha); err != nil || res.Outcome != Gone {
		t.Fatalf("delete: %+v, %v", res, err)
	}
	res, err := a.lock.Replace(ctx, "x-1", sha, StateHeld)
	if err != nil || res.Outcome != Lost || res.Holder != nil {
		t.Fatalf("got %+v, %v", res, err)
	}
}

// A holder releasing between the rejection and the re-read looks exactly like
// a forge that refuses custom refs, until the create is tried once more.
func TestReleaseRacingCreateRetries(t *testing.T) {
	r := bare(t)
	a, b := client(t, r, "A"), client(t, r, "B")
	sha := acquire(t, a, "x-1")
	b.git.after = func(c Cmd, out Output, err error) (Output, error) {
		if isPush(c) {
			b.git.after = nil
			if res, derr := a.lock.Delete(ctx, "x-1", sha); derr != nil || res.Outcome != Gone {
				t.Fatalf("delete: %+v, %v", res, derr)
			}
		}
		return out, err
	}
	res, err := b.lock.Acquire(ctx, "x-1")
	if err != nil || res.Outcome != Owned {
		t.Fatalf("got %+v, %v", res, err)
	}
}

func TestForgeRefusingRefsIsLockUnsupported(t *testing.T) {
	r := bare(t)
	hook := filepath.Join(r, "hooks", "pre-receive")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho refused >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	a := client(t, r, "A")
	res, err := a.lock.Acquire(ctx, "x-1")
	if CodeOf(err) != CodeLockUnsupported {
		t.Fatalf("got %+v, %v", res, err)
	}
	if _, ok := a.jr.entries["x-1"]; ok {
		t.Error("nothing should stay journaled")
	}
}

// A server hook that rejects the push and names a forge's reason in its
// remote: lines is that reason, not ref rules: a lasting one is forge_refused,
// a passing one unreachable, both for a create and for a leased replace.
func TestHookRejectionNamingAForgeReason(t *testing.T) {
	for _, tc := range []struct{ name, line, code string }{
		{"archived", "GitLab: You can't push code to an archived project.", CodeForgeRefused},
		{"disabled", "Repository 'o/r' is disabled. Please ask the owner to check their account.", CodeForgeRefused},
		{"temporarily read-only", "The repository is temporarily read-only. Please try again later.", CodeUnreachable},
		{"rate limit", "API rate limit exceeded for 203.0.113.7.", CodeUnreachable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := bare(t)
			a := client(t, r, "A")
			held := acquire(t, a, "x-2")
			hook := filepath.Join(r, "hooks", "pre-receive")
			if err := os.WriteFile(hook, []byte("#!/bin/sh\necho \""+tc.line+"\" >&2\nexit 1\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			res, err := a.lock.Acquire(ctx, "x-1")
			var e *Error
			if CodeOf(err) != tc.code || !errors.As(err, &e) || !e.forgeReason || !strings.Contains(err.Error(), "remote: "+tc.line) {
				t.Fatalf("create: %+v, %v", res, err)
			}
			if _, ok := a.jr.entries["x-1"]; ok {
				t.Error("nothing should stay journaled")
			}
			if res, err := a.lock.Replace(ctx, "x-2", held, StateHeld); CodeOf(err) != tc.code {
				t.Fatalf("replace: %+v, %v", res, err)
			}
		})
	}
}

func TestUnreachableKeepsTheIntent(t *testing.T) {
	r := bare(t)
	a := client(t, r, "A")
	a.git.before = func(c Cmd) (Output, error, bool) {
		if isPush(c) || c.Args[0] == "ls-remote" {
			return Output{Stderr: "fatal: unable to access 'https://user:tok3n@example.invalid/r.git/'"}, errors.New("exit status 128"), true
		}
		return Output{}, nil, false
	}
	_, err := a.lock.Acquire(ctx, "x-1")
	if CodeOf(err) != CodeUnreachable {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), "tok3n") {
		t.Errorf("credentials leaked: %v", err)
	}
	if a.jr.entries["x-1"].Intended == "" {
		t.Error("an unknown outcome must stay journaled")
	}
}

func TestAuthFailureHasItsOwnCode(t *testing.T) {
	r := bare(t)
	a := client(t, r, "A")
	a.git.before = func(c Cmd) (Output, error, bool) {
		if isPush(c) {
			return Output{Stderr: "fatal: could not read Username for 'https://github.com': terminal prompts disabled"}, errors.New("exit status 128"), true
		}
		return Output{}, nil, false
	}
	if _, err := a.lock.Acquire(ctx, "x-1"); CodeOf(err) != CodeAuth {
		t.Fatalf("err = %v", err)
	}
}

func TestJournalFailureBeforePushWritesNoRef(t *testing.T) {
	r := bare(t)
	a := client(t, r, "A")
	a.jr.fail["intend"] = errors.New("disk full")
	if _, err := a.lock.Acquire(ctx, "x-1"); CodeOf(err) != CodeJournal {
		t.Fatalf("err = %v", err)
	}
	if _, found, _ := a.lock.Live(ctx, "x-1"); found {
		t.Error("no ref may be pushed without an intent")
	}
}

func TestHoldNotRecordedTakesTheRefBack(t *testing.T) {
	r := bare(t)
	a := client(t, r, "A")
	a.jr.fail["confirm"] = errors.New("disk full")
	_, err := a.lock.Acquire(ctx, "x-1")
	var e *Error
	if !errors.As(err, &e) || e.Code != CodeHoldNotRecorded || e.SHA != "" {
		t.Fatalf("err = %#v", err)
	}
	if _, found, _ := a.lock.Live(ctx, "x-1"); found {
		t.Error("the ref should have been deleted")
	}
}

func TestHoldNotRecordedReportsTheShaIfDeleteFails(t *testing.T) {
	r := bare(t)
	a := client(t, r, "A")
	a.jr.fail["confirm"] = errors.New("disk full")
	pushes := 0
	a.git.before = func(c Cmd) (Output, error, bool) {
		if isPush(c) {
			if pushes++; pushes > 1 {
				return Output{}, errors.New("exit status 128"), true
			}
		}
		return Output{}, nil, false
	}
	_, err := a.lock.Acquire(ctx, "x-1")
	var e *Error
	if !errors.As(err, &e) || e.Code != CodeHoldNotRecorded || e.SHA == "" {
		t.Fatalf("err = %#v", err)
	}
}

func TestDeleteOutcomes(t *testing.T) {
	r := bare(t)
	a, b := client(t, r, "A"), client(t, r, "B")

	sha := acquire(t, a, "gone")
	if res, err := b.lock.Delete(ctx, "gone", sha); err != nil || res.Outcome != Gone {
		t.Fatalf("first delete: %+v, %v", res, err)
	}
	if res, err := a.lock.Delete(ctx, "gone", sha); err != nil || res.Outcome != Gone {
		t.Fatalf("already gone: %+v, %v", res, err)
	}
	if _, ok := a.jr.entries["gone"]; ok {
		t.Error("hold should be dropped")
	}

	old := acquire(t, a, "moved")
	if res, err := b.lock.Replace(ctx, "moved", old, StateHeld); err != nil || res.Outcome != Owned {
		t.Fatalf("takeover: %+v, %v", res, err)
	}
	if res, err := a.lock.Delete(ctx, "moved", old); err != nil || res.Outcome != Lost {
		t.Fatalf("stale delete: %+v, %v", res, err)
	}
	if _, found, _ := a.lock.Live(ctx, "moved"); !found {
		t.Error("a stale lease must not delete the ref")
	}
	if _, ok := a.jr.entries["moved"]; ok {
		t.Error("the hold at the sha the lost delete leased on should be dropped")
	}

	stuck := acquire(t, a, "stuck")
	dropPushes(a)
	if _, err := a.lock.Delete(ctx, "stuck", stuck); CodeOf(err) != CodeUnreachable {
		t.Fatalf("offline delete: %v", err)
	}
	if !a.jr.entries["stuck"].DeletePending {
		t.Error("delete_pending should be set for sync")
	}
}

// A delete leased on no value is refused before anything is journalled or
// pushed: its lease would refuse any ref and drop every run's hold as lost.
func TestDeleteRefusesAnEmptyLease(t *testing.T) {
	r := bare(t)
	a := client(t, r, "A")
	sha := acquire(t, a, "x-1")
	if _, err := a.lock.Delete(ctx, "x-1", ""); CodeOf(err) != CodeBadID {
		t.Fatalf("delete leased on no value: %v; want %s", err, CodeBadID)
	}
	if e, ok := a.jr.entries["x-1"]; !ok || e.SHA != sha || e.DeletePending {
		t.Fatalf("entry = %+v, %v; want the hold kept, unmarked", e, ok)
	}
	if live, _, _ := a.lock.Live(ctx, "x-1"); live != sha {
		t.Errorf("live = %q; the ref must stay at %s", live, sha)
	}
}

func TestSettle(t *testing.T) {
	cases := []struct {
		name  string
		entry *runstate.Entry
		live  string
		want  Reconcile
		left  bool
	}{
		{"none", nil, "", Discarded, false},
		{"pushing landed", &runstate.Entry{Intended: "b", Phase: runstate.PhasePushing}, "b", Adopted, true},
		{"pushing never landed", &runstate.Entry{Intended: "b", Phase: runstate.PhasePushing}, "", Discarded, false},
		{"pushing beaten", &runstate.Entry{Intended: "b", Phase: runstate.PhasePushing}, "c", Discarded, false},
		{"refresh landed", &runstate.Entry{SHA: "a", Intended: "b", Phase: runstate.PhaseHeld}, "b", Adopted, true},
		{"refresh missed", &runstate.Entry{SHA: "a", Intended: "b", Phase: runstate.PhaseHeld}, "a", Kept, true},
		{"refresh displaced", &runstate.Entry{SHA: "a", Intended: "b", Phase: runstate.PhaseHeld}, "c", Displaced, true},
		{"held matches", &runstate.Entry{SHA: "a", Phase: runstate.PhaseHeld}, "a", Unchanged, true},
		{"held displaced", &runstate.Entry{SHA: "a", Phase: runstate.PhaseHeld}, "c", Displaced, true},
		{"held and gone", &runstate.Entry{SHA: "a", Phase: runstate.PhaseHeld}, "", Displaced, true},
		{"legacy is left alone", &runstate.Entry{Phase: runstate.PhaseHeld}, "", Unchanged, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			j := newJournal()
			if c.entry != nil {
				j.entries["x"] = *c.entry
			}
			l := &Lock{Journal: j}
			got, err := l.Settle("x", c.live)
			if err != nil || got != c.want {
				t.Fatalf("got %v, %v, want %v", got, err, c.want)
			}
			if _, ok := j.entries["x"]; ok != c.left {
				t.Errorf("entry kept = %v, want %v", ok, c.left)
			}
		})
	}
}

func TestFetchAndSeen(t *testing.T) {
	r := bare(t)
	a, b := client(t, r, "A"), client(t, r, "B")
	if err := b.lock.Fetch(ctx); err != nil {
		t.Fatalf("fetch of an empty namespace: %v", err)
	}
	one := acquire(t, a, "x-1")
	acquire(t, a, "x-2")
	if err := b.lock.Fetch(ctx); err != nil {
		t.Fatal(err)
	}
	seen, err := b.lock.Seen(ctx)
	if err != nil || len(seen) != 2 || seen[0].Run != "A" || seen[0].State != StateHeld {
		t.Fatalf("seen = %+v, %v", seen, err)
	}
	if res, err := a.lock.Delete(ctx, "x-1", one); err != nil || res.Outcome != Gone {
		t.Fatal(res, err)
	}
	if err := b.lock.Fetch(ctx); err != nil {
		t.Fatal(err)
	}
	if seen, _ := b.lock.Seen(ctx); len(seen) != 1 || seen[0].ID != "x-2" {
		t.Errorf("prune failed: %+v", seen)
	}
}

func TestReadOfAbsentRefIsNil(t *testing.T) {
	a := client(t, bare(t), "A")
	if ref, err := a.lock.Read(ctx, "x-1"); err != nil || ref != nil {
		t.Errorf("got %+v, %v", ref, err)
	}
}

func TestLocalContentionIsNotUnreachable(t *testing.T) {
	r := bare(t)
	a := client(t, r, "A")
	acquire(t, a, "x-1")
	a.git.before = func(c Cmd) (Output, error, bool) {
		if c.Args[0] == "fetch" {
			return Output{Stderr: "error: cannot lock ref 'refs/bops/seen/x-1': is at a but expected b"}, errors.New("exit status 1"), true
		}
		return Output{}, nil, false
	}
	if _, err := a.lock.Read(ctx, "x-1"); CodeOf(err) != CodeContention {
		t.Errorf("err = %v", err)
	}
}

// Another git process's ref lock on this clone (a worktree of it) is
// contention, whichever ref backend took it: the files backend's packed-refs
// lock that a concurrent fetch --prune holds (stderr captured from git 2.56),
// a loose ref's lock, and the reftable backend's stack lock or its stack
// moved under the write (git 2.56's own strings). The same words on a
// server's line are the server's, not a local lock.
func TestLocalLockCollisionsAreContention(t *testing.T) {
	cases := map[string]struct {
		stderr string
		want   string
	}{
		"packed-refs.lock": {"error: could not delete reference refs/bops/seen/x-2: Unable to create '/w/.git/packed-refs.lock': File exists.\n\n" +
			"Another git process seems to be running in this repository, or the lock file may be stale\n" +
			"From ../remote\n - [deleted]         (none)     -> refs/bops/seen/x-2", CodeContention},
		"loose ref lock": {"error: cannot lock ref 'refs/bops/seen/x-1': Unable to create '/w/.git/refs/bops/seen/x-1.lock': File exists.", CodeContention},
		"reftable lock":  {"error: cannot lock references", CodeContention},
		"reftable busy":  {"error: reftable: transaction prepare: data is locked", CodeContention},
		"reftable moved": {"error: reftable: transaction prepare: data concurrently modified", CodeContention},
		"server's lock line": {"remote: Unable to create '/srv/r.git/packed-refs.lock': File exists.\n" +
			"fatal: unable to access 'https://example.invalid/r.git/': The requested URL returned error: 500", CodeUnreachable},
		"server's ref line":              {"remote: error: cannot lock ref 'refs/bops/claims/x-1'\nfatal: the remote end hung up unexpectedly", CodeUnreachable},
		"other create failure":           {"error: Unable to create '/w/.git/packed-refs.lock': Permission denied", CodeUnreachable},
		"lock path split by a newline":   {"error: could not delete reference refs/bops/seen/x-2: Unable to create '/w/a\nb/.git/packed-refs.lock': File exists.", CodeContention},
		"reftable words, not reftable's": {"fatal: credential helper: data is locked\nfatal: Authentication failed for 'https://example.invalid/r.git/'", CodeAuth},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			a := client(t, bare(t), "A")
			a.git.before = func(cmd Cmd) (Output, error, bool) {
				if cmd.Args[0] == "fetch" {
					return Output{Stderr: c.stderr}, errors.New("exit status 1"), true
				}
				return Output{}, nil, false
			}
			if err := a.lock.Fetch(ctx); CodeOf(err) != c.want {
				t.Errorf("Fetch: code %q, want %q: %v", CodeOf(err), c.want, err)
			}
		})
	}
}

func TestFailingPrePushHookDoesNotAffectLockPushes(t *testing.T) {
	r := bare(t)
	a := client(t, r, "A")
	hook := filepath.Join(a.dir, ".git", "hooks", "pre-push")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	acquire(t, a, "x-1")
}

func TestValidateID(t *testing.T) {
	for _, id := range []string{"bops-ss6.20.1", "a", "A_b-1"} {
		if err := ValidateID(id); err != nil {
			t.Errorf("%q: %v", id, err)
		}
	}
	for _, id := range []string{"", ".a", "-a", "a/b", "a..b", "a.", "a.lock", "a b", "a\nb", "a:b", "a~1", "a^", "@{", strings.Repeat("a", 129)} {
		if CodeOf(ValidateID(id)) != CodeBadID {
			t.Errorf("%q should be refused", id)
		}
	}
	l := &Lock{Git: &fault{before: func(c Cmd) (Output, error, bool) {
		t.Errorf("git must not run: %v", c.Args)
		return Output{}, nil, true
	}}, Journal: newJournal()}
	if _, err := l.Acquire(ctx, "../../heads/main"); CodeOf(err) != CodeBadID {
		t.Errorf("err = %v", err)
	}
}

// ShowID passes a valid id through and turns any other into a form no shell
// (POSIX or fish) expands and --only refuses: no byte outside a short safe
// set survives, a backslash included.
func TestShowID(t *testing.T) {
	if got := ShowID("bops-ss6.20.1"); got != "bops-ss6.20.1" {
		t.Errorf("valid id shown as %q", got)
	}
	cases := map[string]string{
		"x;id":            `invalid-id:x\x3bid`,
		`a\b`:             `invalid-id:a\x5cb`,
		"it's":            `invalid-id:it\x27s`,
		"$(id)`id`":       `invalid-id:\x24\x28id\x29\x60id\x60`,
		"a,b|c&d e":       `invalid-id:a\x2cb\x7cc\x26d\x20e`,
		"x\x1b[31m\u202e": `invalid-id:x\x1b\x5b31m\xe2\x80\xae`,
		"":                `invalid-id:`,
		"a.lock":          `invalid-id:a.lock`,
	}
	for id, want := range cases {
		if got := ShowID(id); got != want {
			t.Errorf("ShowID(%q) = %s, want %s", id, got, want)
		}
	}
	long := ShowID(strings.Repeat(";", 200))
	if !regexp.MustCompile(`^invalid-id:(\\x3b){128}\.\.\.sha256-[0-9a-f]{32}$`).MatchString(long) || showIDMax != 128 {
		t.Errorf("long id shown as %s", long)
	}
	// Two long ids that share the shown prefix still show as two ids.
	if other := ShowID(strings.Repeat(";", 201)); other == long {
		t.Errorf("ids sharing the first %d bytes both shown as %s", showIDMax, long)
	}
	cases[strings.Repeat(";", 200)] = long // checked for unsafe bytes below
	for id := range cases {
		shown := ShowID(id)
		if strings.ContainsFunc(shown, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-' || r == ':' || r == '\\')
		}) {
			t.Errorf("ShowID(%q) holds an unsafe byte: %s", id, shown)
		}
		// No id holds a colon, so however a shell decodes the \xNN escapes
		// after it (bash drops the backslash, fish decodes the byte), the
		// result is not an id.
		if !strings.HasPrefix(shown, "invalid-id:") {
			t.Errorf("ShowID(%q) = %s lacks the invalid-id: prefix", id, shown)
		}
	}
	if err := BusyError("x;$(id)"); CodeOf(err) != CodeContention || strings.Contains(err.Error(), "$(") || !strings.Contains(err.Error(), `invalid-id:x\x3b\x24\x28id\x29`) {
		t.Errorf("BusyError = %v", err)
	}
	// ValidateID's own error, which reaches a terminal, shows the id the same way.
	if err := ValidateID("$(id)"); err == nil || !strings.HasSuffix(err.Error(), `invalid-id:\x24\x28id\x29 is not a valid bead id`) {
		t.Errorf("ValidateID error = %v", err)
	}
}

// IsShownID takes exactly what ShowID gives an invalid id, cut ones and ones
// whose text holds ...sha256- included, and nothing ShowID would not give:
// an escaped safe byte, upper-case hex, a valid id, a short cut.
func TestIsShownID(t *testing.T) {
	sum := strings.Repeat("0f", 16)
	for _, id := range []string{"", "-x-1", "x;$(id)", "é\n", strings.Repeat("x;", 200), "x;id", `a\b`, "x\x1b[31m\u202e", "a.lock", "a...sha256-" + sum, strings.Repeat(";", 200), strings.Repeat("a", 129), strings.Repeat("a", 127) + "é"} {
		if s := ShowID(id); !IsShownID(s) {
			t.Errorf("ShowID(%q) = %s not recognised", id, s)
		}
	}
	for _, s := range []string{
		"x-1", "invalid-id:x-1", `invalid-id:\x61`, `invalid-id:x\x3Bid`, `invalid-id:x\x3`, `invalid-id:x\y3b`, `invalid-id:\x+f`,
		"invalid-id:a b", `invalid-id:ab\`, "invalid-id:" + strings.Repeat("a", 129), "invalid-id:" + strings.Repeat(`\x3b`, 200),
		"invalid-id:" + strings.Repeat("a", 127) + "...sha256-" + sum,
		"invalid-id:" + strings.Repeat("a", 128) + "...sha256-" + strings.ToUpper(sum),
		"invalid-id:" + strings.Repeat("a", 128) + "...sha256-" + sum[1:],
		"invalid-ref:x\\x3bid",
	} {
		if IsShownID(s) {
			t.Errorf("%q taken as ShowID's form", s)
		}
	}
	if !IsShownID("invalid-id:" + strings.Repeat("a", 128) + "...sha256-" + sum) {
		t.Error("a cut id with any digest not recognised")
	}
	for r := rune(0x80); r <= unicode.MaxRune; r++ {
		if idSafe(r) {
			t.Fatalf("idSafe takes non-ASCII %U; IsShownID's cut check assumes ASCII", r)
		}
	}
}

func TestEncodeRefusesLineBreaks(t *testing.T) {
	if _, err := (Message{Actor: "a\nrun=forged"}).encode(); CodeOf(err) != CodeBadMessage {
		t.Errorf("err = %v", err)
	}
}

func TestParseMessageTreatsInputAsUntrusted(t *testing.T) {
	m := ParseMessage("run=a=b\nrun=second\nextra=1\nnonsense\nstate=weird\nat=not-a-time\nactor=me")
	if m.Run != "a=b" || m.Actor != "me" || m.State != "" || !m.At.IsZero() {
		t.Errorf("m = %+v", m)
	}
	if m := ParseMessage("run=a\n" + strings.Repeat("x", maxMessage)); m.Run != "" {
		t.Errorf("oversized message should be ignored: %+v", m)
	}
}

func TestStaleness(t *testing.T) {
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	window := 2 * time.Hour
	cases := []struct {
		name             string
		at               time.Time
		stale, anomalous bool
	}{
		{"fresh", now.Add(-time.Hour), false, false},
		{"at the window", now.Add(-window), false, false},
		{"old", now.Add(-3 * time.Hour), true, false},
		{"unknown", time.Time{}, false, false},
		{"slightly ahead", now.Add(time.Minute), false, false},
		{"far future", now.Add(time.Hour), false, true},
	}
	for _, c := range cases {
		m := Message{At: c.at}
		if m.Stale(now, window) != c.stale || m.Anomalous(now) != c.anomalous {
			t.Errorf("%s: stale=%v anomalous=%v", c.name, m.Stale(now, window), m.Anomalous(now))
		}
	}
}

// TestExecRunBoundedByWaitDelay stands in for git whose ssh child stalls: the
// fake git leaves a grandchild holding stdout and stderr open after git itself
// is killed. Run must still return within its timeout plus waitDelay, not when
// the grandchild exits (bops-ss6.27).
func TestExecRunBoundedByWaitDelay(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("needs sh")
	}
	bin := t.TempDir()
	fake := "#!/bin/sh\nsleep 30 &\nsleep 30\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	const timeout = 200 * time.Millisecond
	start := time.Now()
	_, err := Exec{Dir: t.TempDir(), Timeout: timeout}.Run(ctx, Cmd{Args: []string{"status"}})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("Run returned no error for a git killed at its deadline")
	}
	if limit := timeout + waitDelay + 3*time.Second; elapsed > limit {
		t.Fatalf("Run took %v, want under %v", elapsed, limit)
	}
}

func TestSSHCommand(t *testing.T) {
	cases := []struct {
		name, env, gitSSH, config, want string
	}{
		{"default", "", "", "", "ssh -o BatchMode=yes -o ConnectTimeout=10"},
		{"config kept", "", "", "ssh -i ~/.ssh/work", "ssh -i ~/.ssh/work -o BatchMode=yes -o ConnectTimeout=10"},
		{"env wins", "ssh -p 2222", "", "ssh -i x", "ssh -p 2222 -o BatchMode=yes -o ConnectTimeout=10"},
		{"full path", "/usr/bin/ssh", "", "", "/usr/bin/ssh -o BatchMode=yes -o ConnectTimeout=10"},
		{"batch already set", "ssh -o BatchMode=no", "", "", "ssh -o BatchMode=no -o ConnectTimeout=10"},
		{"timeout already set", "ssh -o ConnectTimeout=30", "", "", "ssh -o ConnectTimeout=30 -o BatchMode=yes"},
		{"both already set", "ssh -o BatchMode=yes -o ConnectTimeout=5", "", "", "ssh -o BatchMode=yes -o ConnectTimeout=5"},
		{"wrapper left alone", "", "", "plink -batch", "plink -batch"},
		{"GIT_SSH left alone", "", "/opt/wrap", "", ""},
	}
	for _, c := range cases {
		getenv := func(k string) string {
			return map[string]string{"GIT_SSH_COMMAND": c.env, "GIT_SSH": c.gitSSH}[k]
		}
		if got := sshCommand(getenv, c.config); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestParsePorcelain(t *testing.T) {
	const ref = "refs/bops/claims/x"
	cases := []struct {
		out  string
		want pushStatus
	}{
		{"To r\n*\tabc:" + ref + "\t[new reference]\nDone\n", pushed},
		{"To r\n+\tabc:" + ref + "\tabc...def (forced update)\nDone\n", pushed},
		{"To r\n-\t:" + ref + "\t[deleted]\nDone\n", pushed},
		{"To r\n!\tabc:" + ref + "\t[rejected] (stale info)\nDone\n", rejected},
		{"To r\n=\tabc:" + ref + "\t[up to date]\nDone\n", rejected},
		{"", noStatus},
		{"To r\n*\tabc:refs/bops/claims/other\t[new reference]\n", noStatus},
	}
	for _, c := range cases {
		if got := parsePorcelain(c.out, ref); got != c.want {
			t.Errorf("%q: got %v, want %v", c.out, got, c.want)
		}
	}
}

func TestSameRemote(t *testing.T) {
	same := [][2]string{
		{"https://github.com/o/r.git", "git+https://github.com/o/r.git"},
		{"git@github.com:o/r.git", "https://github.com/o/r"},
		{"ssh://git@github.com/o/r.git", "git+https://GitHub.com/o/r.git"},
		{"ssh://git@github.com:22/o/r", "git@github.com:o/r.git"},
		{"https://token@github.com/o/r.git", "https://github.com/o/r.git/"},
		{"/srv/git/r.git", "git+file:///srv/git/r.git"},
	}
	for _, c := range same {
		if !SameRemote(c[0], c[1]) {
			t.Errorf("%q and %q should match", c[0], c[1])
		}
	}
	differ := [][2]string{
		{"https://github.com/o/r.git", "https://github.com/o/other.git"},
		{"https://github.com/o/r.git", "https://gitlab.com/o/r.git"},
		{"/srv/git/r.git", "/srv/git/s.git"},
	}
	for _, c := range differ {
		if SameRemote(c[0], c[1]) {
			t.Errorf("%q and %q should differ", c[0], c[1])
		}
	}
}

func TestStoreSatisfiesJournal(t *testing.T) {
	var _ Journal = (*runstate.Store)(nil)
}

// machine= is written when known and read back; a ref from an older bops has
// none, and one with a line break in it is refused (bops-xwr).
func TestMessageMachine(t *testing.T) {
	at := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	body, err := Message{Run: "r", Actor: "a", Machine: "laptop", State: StateHeld, Nonce: "n", At: at}.encode()
	if err != nil {
		t.Fatal(err)
	}
	if m := ParseMessage(body); m.Machine != "laptop" || m.Run != "r" || m.State != StateHeld || !m.At.Equal(at) {
		t.Errorf("round trip = %+v from %q", m, body)
	}
	old, _ := Message{Run: "r", Actor: "a", State: StateHeld, Nonce: "n", At: at}.encode()
	if strings.Contains(old, "machine=") || ParseMessage(old).Machine != "" {
		t.Errorf("unknown machine written: %q", old)
	}
	if _, err := (Message{Machine: "a\nrun=forged"}).encode(); CodeOf(err) != CodeBadMessage {
		t.Errorf("err = %v", err)
	}
}

// gen= is written when recorded and read back; a ref from an older bops has
// none, and anything but a positive decimal reads as unrecorded.
func TestMessageGeneration(t *testing.T) {
	at := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	body, err := Message{Run: "r", Actor: "a", State: StateHeld, Nonce: "n", At: at, Gen: 3}.encode()
	if err != nil {
		t.Fatal(err)
	}
	if m := ParseMessage(body); m.Gen != 3 || m.Run != "r" || m.State != StateHeld {
		t.Errorf("round trip = %+v from %q", m, body)
	}
	old, _ := Message{Run: "r", Actor: "a", State: StateHeld, Nonce: "n", At: at}.encode()
	if strings.Contains(old, "gen=") {
		t.Errorf("unrecorded generation written: %q", old)
	}
	for _, v := range []string{"0", "-1", "007", "+2", "x", "", "99999999999999999999999"} {
		if m := ParseMessage("run=r\ngen=" + v + "\n"); m.Gen != 0 {
			t.Errorf("gen=%s read as %d", v, m.Gen)
		}
	}
	if m := ParseMessage("gen=2\ngen=9\n"); m.Gen != 2 {
		t.Errorf("first value should win: %d", m.Gen)
	}
}

// A claim starts at generation 1, keeps it through its own run's writes and
// goes up by one with each takeover, so a superseded holder can see that a
// later claim replaced its own.
func TestGenerationCountsTakeovers(t *testing.T) {
	r := bare(t)
	a, b := client(t, r, "A"), client(t, r, "B")
	res, err := a.lock.Acquire(ctx, "x-1")
	if err != nil || res.Outcome != Owned || res.Gen != 1 {
		t.Fatalf("acquire: %+v, %v", res, err)
	}
	if res, err = a.lock.Replace(ctx, "x-1", res.SHA, StateHeld); err != nil || res.Gen != 1 {
		t.Fatalf("refresh: %+v, %v", res, err)
	}
	ref, err := b.lock.Read(ctx, "x-1") // a takeover reads the ref first
	if err != nil || ref == nil || ref.Gen != 1 {
		t.Fatalf("read: %+v, %v", ref, err)
	}
	if res, err = b.lock.Replace(ctx, "x-1", ref.SHA, StateHeld); err != nil || res.Outcome != Owned || res.Gen != 2 {
		t.Fatalf("takeover: %+v, %v", res, err)
	}
	if res, err = b.lock.Replace(ctx, "x-1", res.SHA, StateLanding); err != nil || res.Gen != 2 {
		t.Fatalf("landing: %+v, %v", res, err)
	}
	// The superseded holder's lease fails and names the later generation.
	lost, err := a.lock.Replace(ctx, "x-1", a.jr.entries["x-1"].SHA, StateHeld)
	if err != nil || lost.Outcome != Lost || lost.Holder == nil || lost.Holder.Run != "B" || lost.Holder.Gen != 2 {
		t.Fatalf("superseded holder: %+v, %v", lost, err)
	}
	if ref, err = a.lock.Read(ctx, "x-1"); err != nil || ref.Gen != 2 || ref.State != StateLanding {
		t.Errorf("ref = %+v, %v", ref, err)
	}
}

// A ref written by a bops before generations has no gen=: its own run's
// writes keep it unrecorded, and a takeover of it starts the count at 1. A
// predecessor whose commit is not here is unrecorded rather than guessed.
func TestGenerationOfAnOlderRef(t *testing.T) {
	r := bare(t)
	a, b := client(t, r, "A"), client(t, r, "B")
	tree := sh(t, a.dir, "hash-object", "-w", "-t", "tree", "/dev/null")
	cmd := exec.Command("git", "commit-tree", tree)
	cmd.Dir, cmd.Stdin = a.dir, strings.NewReader("run=A\nactor=actor-A\nstate=held\nnonce=n\nat=2026-11-20T00:00:00Z\n")
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=bops", "GIT_AUTHOR_EMAIL=bops@invalid", "GIT_COMMITTER_NAME=bops", "GIT_COMMITTER_EMAIL=bops@invalid")
	raw, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	old := strings.TrimSpace(string(raw))
	sh(t, a.dir, "push", "-q", "origin", old+":refs/bops/claims/x-1")

	res, err := a.lock.Replace(ctx, "x-1", old, StateHeld)
	if err != nil || res.Outcome != Owned || res.Gen != 0 {
		t.Fatalf("own write of an older ref: %+v, %v", res, err)
	}
	if res, err = b.lock.Replace(ctx, "x-1", res.SHA, StateHeld); err != nil || res.Outcome != Owned || res.Gen != 0 || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "generation not recorded") {
		t.Fatalf("takeover of a commit not fetched: %+v, %v", res, err)
	}
	ref, err := a.lock.Read(ctx, "x-1")
	if err != nil || ref == nil {
		t.Fatalf("read: %+v, %v", ref, err)
	}
	if res, err = a.lock.Replace(ctx, "x-1", ref.SHA, StateHeld); err != nil || res.Outcome != Owned || res.Gen != 1 {
		t.Fatalf("takeover of an unrecorded ref: %+v, %v", res, err)
	}
}

// A predecessor that is not a readable claim (oversized here) or is at the
// largest generation gives an unrecorded generation and a warning.
func TestGenerationOfAnUnreadablePredecessor(t *testing.T) {
	for name, body := range map[string]string{
		"oversized": "run=B\nstate=held\n" + strings.Repeat("x", maxMessage) + "\n",
		"largest":   "run=B\nstate=held\ngen=" + strconv.Itoa(math.MaxInt) + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			r := bare(t)
			a := client(t, r, "A")
			tree := sh(t, a.dir, "hash-object", "-w", "-t", "tree", "/dev/null")
			cmd := exec.Command("git", "commit-tree", tree)
			cmd.Dir, cmd.Stdin = a.dir, strings.NewReader(body)
			cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@invalid", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@invalid")
			raw, err := cmd.Output()
			if err != nil {
				t.Fatal(err)
			}
			old := strings.TrimSpace(string(raw))
			sh(t, a.dir, "push", "-q", "origin", old+":refs/bops/claims/x-1")
			res, err := a.lock.Replace(ctx, "x-1", old, StateHeld)
			if err != nil || res.Outcome != Owned || res.Gen != 0 || len(res.Warnings) != 1 {
				t.Fatalf("%+v, %v", res, err)
			}
		})
	}
}

// The remote's path or URL appears in git's stderr, so digits in it must not
// read as an HTTP status. A t.TempDir path held "403" in about one run in 125.
func TestFailureClassifiesOnlyGitsAuthWording(t *testing.T) {
	l := &Lock{}
	for _, tc := range []struct{ stderr, code string }{
		{"fatal: '/tmp/TestX2514031890/003/missing.git' does not appear to be a git repository\nfatal: Could not read from remote repository.", CodeUnreachable},
		{"fatal: unable to access 'https://h:4030/r403.git/': Could not resolve host: h", CodeUnreachable},
		{"fatal: unable to access 'https://h/r.git/': The requested URL returned error: 403", CodeAuth},
		{"error: RPC failed; HTTP 403 curl 22 The requested URL returned error: 403\nfatal: the remote end hung up unexpectedly", CodeAuth},
		{"error: RPC failed; result=22, HTTP code = 403\nfatal: The remote end hung up unexpectedly", CodeAuth},
		{"fatal: unable to access 'https://h/r.git/': Received HTTP code 403 from proxy after CONNECT", CodeUnreachable},
		// Captured from git 2.56 and OpenSSH 10 against a scratch server and the forges.
		{"error: RPC failed; HTTP 401 curl 22 The requested URL returned error: 401\nsend-pack: unexpected disconnect while reading sideband packet\nfatal: the remote end hung up unexpectedly", CodeAuth},
		{"fatal: Authentication failed for 'http://127.0.0.1:18401/o/r.git/'", CodeAuth},
		{"fatal: could not read Username for 'https://github.com': terminal prompts disabled", CodeAuth},
		{"git@gitlab.com: Permission denied (publickey).\nfatal: Could not read from remote repository.", CodeAuth},
		{"ERROR: Permission to git/git.git denied to someone.\nfatal: Could not read from remote repository.\n\nPlease make sure you have the correct access rights\nand the repository exists.", CodeAuth},
		{"remote: \nremote: ========================================================================\nremote: \nremote: ERROR: You are not allowed to push code to this project.\n\nremote: \nfatal: Could not read from remote repository.", CodeAuth},
		{"remote: Invalid username or token. Password authentication is not supported for Git operations.", CodeAuth},
		// Captured from git 2.56 and OpenSSH 10 against gitolite 3.6.12 (Debian's
		// gitolite3): a read or write it refuses before git starts, and a ref its
		// update hook refuses, by fallthrough or by a deny rule.
		{"FATAL: R any o/secret bob DENIED by fallthru\n(or you mis-spelled the reponame)\nfatal: Could not read from remote repository.\n\nPlease make sure you have the correct access rights\nand the repository exists.", CodeAuth},
		{"FATAL: W any o/r bob DENIED by fallthru\n(or you mis-spelled the reponame)\nfatal: Could not read from remote repository.\n\nPlease make sure you have the correct access rights\nand the repository exists.", CodeAuth},
		{"remote: FATAL: W refs/bops/claims/x-1 o/branches bob DENIED by fallthru        \nremote: error: hook declined to update refs/bops/claims/x-1        \nerror: failed to push some refs to '127.0.0.1:o/branches'", CodeAuth},
		{"remote: FATAL: W refs/bops/claims/x-1 o/branches bob DENIED by refs/bops/        \nremote: error: hook declined to update refs/bops/claims/x-1        \nerror: failed to push some refs to '127.0.0.1:o/branches'", CodeAuth},
		// The same lines for a rewind or a delete its update hook refuses
		// (gitolite's access letters + and D), and lines that only look like one:
		{"remote: FATAL: + refs/bops/claims/x-1 o/branches bob DENIED by fallthru\nremote: error: hook declined to update refs/bops/claims/x-1\nerror: failed to push some refs to '127.0.0.1:o/branches'", CodeAuth},
		{"remote: FATAL: D refs/bops/claims/x-1 o/branches bob DENIED by fallthru\nremote: error: hook declined to update refs/bops/claims/x-1\nerror: failed to push some refs to '127.0.0.1:o/branches'", CodeAuth},
		{"Notice: logins from 203.0.113.7 were denied by policy\nfatal: the remote end hung up unexpectedly", CodeUnreachable},
		{"fatal: w a b c denied by x\nfatal: the remote end hung up unexpectedly", CodeUnreachable},
		// Captured from git 2.56 against GitLab CE 19.6 in a local container: a
		// developer's push to a protected branch (https and ssh show the same
		// lines), a force push to one, and a project the user may not see or
		// that does not exist, over https and ssh.
		{"remote: GitLab: You are not allowed to push code to protected branches on this project.\nerror: failed to push some refs to 'http://127.0.0.1:8929/root/r.git'", CodeAuth},
		{"remote: GitLab: You are not allowed to force push code to a protected branch on this project.\nerror: failed to push some refs to 'ssh://127.0.0.1:2224/root/r.git'", CodeAuth},
		{"remote: The project you were looking for could not be found or you don't have permission to view it.\nfatal: repository 'http://127.0.0.1:8929/root/r.git/' not found", CodeAuth},
		{"remote: \nremote: ========================================================================\nremote: \nremote: The project you were looking for could not be found or you don't have permission to view it.\nremote: \nremote: ========================================================================\nremote: \nfatal: Could not read from remote repository.\n\nPlease make sure you have the correct access rights\nand the repository exists.", CodeAuth},
		{"remote: HTTP Basic: Access denied. If a password was provided for Git authentication, the password was incorrect or you're required to use a token instead of a password. If a token was provided, it was either incorrect, expired, or improperly scoped. See http://127.0.0.1:8929/help/topics/git/troubleshooting_git.md#error-on-git-fetch-http-basic-access-denied\nfatal: Authentication failed for 'http://127.0.0.1:8929/root/r.git/'", CodeAuth},
		// gitlab.com's ssh opens its lines with "ERROR: ", as captured above:
		{"remote: ERROR: The project you were looking for could not be found or you don't have permission to view it.\nfatal: Could not read from remote repository.", CodeAuth},
		// Documented output of GitLab before 13.12 (lib/gitlab/git_access.rb
		// project_not_found), which has no "or you don't have permission" clause, on
		// any transport; and of gitlab-shell 9.0.0 to 10.2.x (lib/console_helper.rb,
		// LINE_PREFACE), whose ssh lines open "> GitLab: ". Both are long out of
		// support. A near-miss of either stays unreachable:
		{"remote: The project you were looking for could not be found.\nfatal: Could not read from remote repository.", CodeAuth},
		{"The project you were looking for could not be found.\nfatal: Could not read from remote repository.", CodeAuth},
		{"> GitLab: You are not allowed to push code to this project.\nfatal: Could not read from remote repository.", CodeAuth},
		{"> GitLab: You are not allowed to force push code to a protected branch on this project.\nfatal: Could not read from remote repository.", CodeAuth},
		{"remote: > GitLab: You are not allowed to push code to this project.\nerror: failed to push some refs to 'git@h:o/r.git'", CodeAuth},
		{"> GitLab: The project you were looking for could not be found.\nfatal: Could not read from remote repository.", CodeAuth},
		{"> GitLab: Welcome back, u.\nfatal: Could not read from remote repository.", CodeUnreachable},
		{"> You are not allowed to push code to this project.\nfatal: Could not read from remote repository.", CodeUnreachable},
		{"> note: GitLab: You are not allowed to push code to this project.\nfatal: Could not read from remote repository.", CodeUnreachable},
		{"The project you were looking for could not be found in the cache.\nfatal: Could not read from remote repository.", CodeUnreachable},
		{"The project you were looking for could not be found, retrying\nfatal: Could not read from remote repository.", CodeUnreachable},
		// Over ssh the server's banner reaches stderr with no remote: prefix; git's
		// wording inside it is not git's. Captured from OpenSSH 10 against an sshd
		// whose Banner holds that wording, before a forced command fails or ssh
		// refuses the key:
		{"Notice: after 3 authentication failed attempts your IP is blocked.\nIf you see Permission denied (publickey), add your key.\nmaintenance in progress\nfatal: Could not read from remote repository.\n\nPlease make sure you have the correct access rights\nand the repository exists.", CodeUnreachable},
		{"Notice: after 3 authentication failed attempts your IP is blocked.\nIf you see Permission denied (publickey), add your key.\ndown@127.0.0.1: Permission denied (publickey,password).\nfatal: Could not read from remote repository.", CodeAuth},
		{"ERROR: authentication failed too often; HTTP 401 means terminal prompts disabled\nfatal: the remote end hung up unexpectedly", CodeUnreachable},
		{"Permission denied (publickey).\nfatal: Could not read from remote repository.", CodeAuth},
		{"git@h: Permission denied (gssapi-keyex,gssapi-with-mic,publickey).\nfatal: Could not read from remote repository.", CodeAuth},
		// The server writes remote: lines, and a quoted URL or path may hold any text.
		{"remote: authentication failed for the mirror, retrying\nfatal: the remote end hung up unexpectedly", CodeUnreachable},
		{"remote: see https://h/docs (HTTP 403 means permission denied (publickey))\r\nfatal: the remote end hung up unexpectedly", CodeUnreachable},
		{"fatal: '/tmp/authentication failed/permission denied (publickey/r.git' does not appear to be a git repository\nfatal: Could not read from remote repository.", CodeUnreachable},
		{"fatal: unable to access 'https://h/returned error: 401/r.git/': Could not resolve host: h", CodeUnreachable},
		{"fatal: '/srv/it's/http 403/r.git' does not appear to be a git repository", CodeUnreachable},
		{"fatal: '/srv/a\npermission to o/r denied to u/http 403/r.git' does not appear to be a git repository", CodeUnreachable},
		{"fatal: Authentication failed for 'https://h/o'neil/r.git/'", CodeAuth},
		// A forge's 403 for a reason no credential fixes, named in its body,
		// which git prints as remote: lines. A plain 403 (above) stays git_auth.
		// Captured from git 2.56 against github.com:
		{"remote: Access to this repository has been disabled by GitHub staff.\nremote: If you are the repository owner, you can contact support via https://support.github.com/contact for more information.\nfatal: unable to access 'https://github.com/o/r.git/': The requested URL returned error: 403", CodeForgeRefused},
		// Reported from github.com in public issues:
		{"remote: Repository 'o/r' is disabled. Please ask the owner to check their account.\nfatal: unable to access 'https://github.com/o/r.git/': The requested URL returned error: 403", CodeForgeRefused},
		{"remote: This repository was archived so it is read-only.\nfatal: unable to access 'https://github.com/o/r.git/': The requested URL returned error: 403", CodeForgeRefused},
		{"remote: The repository owner has an IP allow list enabled, and 203.0.113.7 is not permitted to access this repository.\nfatal: unable to access 'https://github.com/o/r.git/': The requested URL returned error: 403", CodeForgeRefused},
		// GitHub's API wording for its IP allow list and rate limits, which it
		// documents as a 403 or a 429:
		{"remote: Although you appear to have the correct authorization credentials, the `o` organization has an IP allow list enabled, and 203.0.113.7 is not permitted to access this resource.\nerror: RPC failed; HTTP 403 curl 22 The requested URL returned error: 403", CodeForgeRefused},
		{"remote: You have exceeded a secondary rate limit. Please wait a few minutes before you try again.\nfatal: unable to access 'https://github.com/o/r.git/': The requested URL returned error: 403", CodeUnreachable},
		{"remote: API rate limit exceeded for 203.0.113.7.\nerror: RPC failed; result=22, HTTP code = 403", CodeUnreachable},
		{"fatal: unable to access 'https://github.com/o/r.git/': The requested URL returned error: 429", CodeUnreachable},
		// GitLab's git access messages (its documented response bodies), and
		// its rate limit (429, "Retry later"):
		{"remote: You can't push code to an archived project.\nfatal: unable to access 'https://gitlab.com/o/r.git/': The requested URL returned error: 403", CodeForgeRefused},
		{"remote: You can't push code to a read-only GitLab instance.\nfatal: unable to access 'https://h/o/r.git/': The requested URL returned error: 403", CodeUnreachable},
		{"remote: The repository is temporarily read-only. Please try again later.\nerror: RPC failed; HTTP 403 curl 22 The requested URL returned error: 403", CodeUnreachable},
		{"remote: Git push is not allowed because this GitLab instance is currently in (read-only) maintenance mode.\nfatal: unable to access 'https://h/o/r.git/': The requested URL returned error: 403", CodeUnreachable},
		{"remote: Retry later\nfatal: unable to access 'https://gitlab.com/o/r.git/': The requested URL returned error: 429", CodeUnreachable},
		// A lasting reason beside a passing one is still lasting.
		{"remote: API rate limit exceeded for 203.0.113.7.\nremote: This repository was archived so it is read-only.\nfatal: unable to access 'https://h/o/r.git/': The requested URL returned error: 403", CodeForgeRefused},
		// A forge's reason only excuses the 403: a credential refusal beside it,
		// or a reason that is not on a remote: line, still reads as git_auth.
		{"remote: This repository was archived so it is read-only.\nfatal: Authentication failed for 'https://h/o/r.git/'", CodeAuth},
		{"remote: You can't push code to an archived project.\nremote: ERROR: You are not allowed to push code to this project.\nfatal: unable to access 'https://h/o/r.git/': The requested URL returned error: 403", CodeAuth},
		{"fatal: unable to access 'https://h/this repository was archived so it is read-only/r.git/': The requested URL returned error: 403", CodeAuth},
		{"remote: see https://h/docs on rate limits\nfatal: unable to access 'https://h/r.git/': The requested URL returned error: 403", CodeAuth},
		// GitHub's disabled wording counts only where it opens the line.
		{"remote: note: your repository o/r is disabled for wikis\nfatal: unable to access 'https://h/o/r.git/': The requested URL returned error: 403", CodeAuth},
		// A reason with no 403 to excuse is no forge refusal: a dropped connection
		// keeps git's own error (over ssh, see TestFailureReadsSSHRefusals).
		{"remote: API rate limit exceeded for 203.0.113.7.\nfatal: the remote end hung up unexpectedly", CodeUnreachable},
		// Git colours a sideband line's opening "error" when color.remote or
		// color.ui is always, and passes a server's own colour through; both
		// captured from git 2.56 with a pre-receive hook:
		{"remote: \x1b[1;31mERROR\x1b[m: You are not allowed to push code to this project.\nerror: failed to push some refs to '/srv/o/r.git'", CodeAuth},
		{"remote: \x1b[31mERROR\x1b[m: You are not allowed to push code to this project.\nerror: failed to push some refs to '/srv/o/r.git'", CodeAuth},
		{"remote: \x1b[1;31mERROR\x1b[m: You can't push code to an archived project.\nfatal: unable to access 'https://h/o/r.git/': The requested URL returned error: 403", CodeForgeRefused},
		// An ERR packet is git's prefix before the server's text, captured from
		// git 2.56 over an ssh command that sends one, and git daemon's wording:
		{"fatal: remote error: authentication failed", CodeUnreachable},
		{"fatal: remote error: access denied or repository not exported: /o/r.git", CodeUnreachable},
		{"fatal: remote error: FATAL: R any o/r bob DENIED by fallthru", CodeAuth},
		// A path a newline split, captured from git 2.56: every line until the
		// one closing git's quote is the path, whatever it opens with.
		{"fatal: '/srv/a\nremote: Invalid username or token/r.git' does not appear to be a git repository\nfatal: Could not read from remote repository.", CodeUnreachable},
		{"fatal: '/srv/a\nremote: Invalid username or token\nb/r.git' does not appear to be a git repository\nfatal: Could not read from remote repository.", CodeUnreachable},
		{"fatal: '/srv/a\nremote: The project you were looking for could not be found or you don't have permission/r.git' does not appear to be a git repository", CodeUnreachable},
		// A quote inside the path that cannot close git's (one a space, a
		// colon or the line's end does not follow) does not end it early, and
		// a closed path does not hide the lines after it:
		{"fatal: '/srv/a\nb'1\nremote: Invalid username or token'1/' does not appear to be a git repository", CodeUnreachable},
		{"fatal: unable to access 'https://h/a'1/': The requested URL returned error: 403", CodeAuth},
		{"fatal: '/srv/a'1/r.git' does not appear to be a git repository\nPermission denied (publickey).", CodeAuth},
		// A quote that other text follows still closes git's (git's ident.c
		// wording), so the lines after it are read:
		{"fatal: unable to auto-detect email address (got 'u@h.(none)')\nfatal: Authentication failed for 'https://h/r.git/'", CodeAuth},
		// A path never closed runs to the end of stderr.
		{"fatal: '/srv/a\nb'1\nPermission denied (publickey).", CodeUnreachable},
		// A quote inside a word on git's line opens no path (git 2.56's
		// wording for a missing ref), so the lines after it are read:
		{"fatal: couldn't find remote ref refs/heads/nope\nfatal: Authentication failed for 'https://h/r.git/'", CodeAuth},
		{"error: couldn't find remote ref refs/heads/nope\nremote: Invalid username or token. Password authentication is not supported for Git operations.", CodeAuth},
		// Git writes an https URL holding a newline unquoted (git 2.56):
		{"warning: url contains a newline in its path component: https://127.0.0.1:1/a\nremote: Invalid username or token/r.git/\nfatal: credential url cannot be parsed: https://127.0.0.1:1/a\nremote: Invalid username or token/r.git/\nfatal: remote helper 'https' aborted session", CodeUnreachable},
		// A server's line is read whatever its quotes, and a colour with
		// colon parameters is stripped too:
		{"remote: FATAL: W refs/heads/o'1 o/r bob DENIED by fallthru\nremote: error: hook declined to update refs/heads/o'1\nerror: failed to push some refs to '127.0.0.1:o/r'", CodeAuth},
		{"remote: \x1b[38:5:196mERROR\x1b[m: You are not allowed to push code to this project.\nerror: failed to push some refs to '/srv/o/r.git'", CodeAuth},
		// Git 2.56 masks a server's control characters other than a colour
		// (ESC as ^[, BEL as ^G) and, with sideband.allowControlCharacters,
		// passes them raw; an erase or a hyperlink around the keyword is
		// stripped either way:
		{"remote: ^[[2KERROR: You are not allowed to push code to this project.\nerror: failed to push some refs to '/srv/o/r.git'", CodeAuth},
		{"remote: ^[]8;;https://h/help^[\\ERROR^[]8;;^G: You are not allowed to push code to this project.\nerror: failed to push some refs to '/srv/o/r.git'", CodeAuth},
		{"remote: \x1b]8;;https://h/help\x1b\\ERROR\x1b]8;;\x07: You are not allowed to push code to this project.\nerror: failed to push some refs to '/srv/o/r.git'", CodeAuth},
		{"remote: \x1b[2K\x1b]0;title\x07ERROR: You are not allowed to push code to this project.\nerror: failed to push some refs to '/srv/o/r.git'", CodeAuth},
		// A forge's reason never excuses a 401.
		{"remote: API rate limit exceeded for 203.0.113.7.\nerror: RPC failed; HTTP 401 curl 22 The requested URL returned error: 401", CodeAuth},
		{"remote: This repository was archived so it is read-only.\nerror: RPC failed; result=22, HTTP code = 401", CodeAuth},
	} {
		err := l.failure(Output{Stderr: tc.stderr}, errors.New("exit status 128"))
		if got := CodeOf(err); got != tc.code {
			t.Errorf("%q: code %q, want %q", tc.stderr, got, tc.code)
		}
		var e *Error
		named := errors.As(err, &e) && e.forgeReason
		if says := strings.Contains(err.Error(), "for a reason other than credentials"); says != named || named != (tc.code != CodeAuth && forgeRefused(tc.stderr) && strings.Contains(strings.ToLower(tc.stderr), "403")) {
			t.Errorf("%q: refused %v, error says so %v: %v", tc.stderr, named, says, err)
		}
		if stop := strings.Contains(err.Error(), "do not retry"); stop != (tc.code == CodeForgeRefused) {
			t.Errorf("%q: error says not to retry %v: %v", tc.stderr, stop, err)
		}
	}
}

// GitHub's refusals of more than one line over ssh, as users posted them
// (sources on githubMore), with the repository's name replaced.
const (
	githubStaffDisabled = "ERROR: Access to this repository has been disabled by GitHub staff due to\nexcessive resource use. Please contact support via\nhttps://support.github.com/contact to restore access to this repository.\nRead about how to decrease the size of your repository:\n  https://docs.github.com/articles/what-is-my-disk-quota\n\n"
	githubDisabled      = "ERROR: Repository 'o/r' is disabled.\nPlease ask the owner to check their account.\n\n"
)

// Over ssh a forge's reason has no 403 to excuse it, so it counts only on the
// server's line just before git's "fatal: Could not read from remote
// repository.", past gitlab-shell's blank and ruled lines (sshReasons).
func TestFailureReadsSSHRefusals(t *testing.T) {
	l := &Lock{}
	const gitsLine = "fatal: Could not read from remote repository.\n\nPlease make sure you have the correct access rights\nand the repository exists."
	for _, tc := range []struct {
		stderr, code string
		named        bool
	}{
		{"ERROR: This repository was archived so it is read-only.\n" + gitsLine, CodeForgeRefused, true},
		{"remote: \nremote: ====\nremote: \nremote: You can't push code to an archived project.\nremote: \nremote: ====\nremote: \n" + gitsLine, CodeForgeRefused, true},
		{"remote: \nremote: The repository is temporarily read-only. Please try again later.\nremote: \n" + gitsLine, CodeUnreachable, true},
		// At LogLevel VERBOSE ssh writes its own lines as it exits.
		{"ERROR: This repository was archived so it is read-only.\ndebug1: client_input_channel_req: channel 0 rtype exit-status reply 0\ndebug1: channel 0: free: client-session, nchannels 1\nTransferred: sent 2164, received 2328 bytes, in 0.2 seconds\nBytes per second: sent 10391.6, received 11179.2\ndebug1: fd 0 clearing O_NONBLOCK\ndebug1: Exit status 1\n" + gitsLine, CodeForgeRefused, true},
		// GitHub's refusals of more than one line, as users posted them
		// (sources on githubMore), and its older one-line forms.
		{githubStaffDisabled + gitsLine, CodeForgeRefused, true},
		{githubDisabled + gitsLine, CodeForgeRefused, true},
		{"ERROR: Access to this repository has been disabled by GitHub staff.\nIf you are the repository owner, you can contact support via https://support.github.com/contact for more information.\n" + gitsLine, CodeForgeRefused, true},
		{"ERROR: Repository `o/r' is disabled. Please ask the owner to check their account.\n" + gitsLine, CodeForgeRefused, true},
		{"ERROR: Account `o' is disabled. Please ask the owner to check their account.\n" + gitsLine, CodeForgeRefused, true},
		// A banner holding all of it is still a banner, and a line that is not
		// GitHub's own, or only holds or opens with one, ends the refusal.
		{githubStaffDisabled + "Connection closed by 203.0.113.1 port 22\n" + gitsLine, CodeUnreachable, false},
		{githubDisabled + "Connection closed by 203.0.113.1 port 22\n" + gitsLine, CodeUnreachable, false},
		{githubDisabled + "ERROR: Repository not found.\n" + gitsLine, CodeUnreachable, false},
		{"ERROR: Repository 'o/r' is disabled.\nWelcome to h.\n" + gitsLine, CodeUnreachable, false},
		{"ERROR: Repository 'o/r' is disabled.\nbastion: Please ask the owner to check their account.\n" + gitsLine, CodeUnreachable, false},
		{"ERROR: Repository 'o/r' is disabled.\nPlease ask the owner to check their account. Tunnel closed\n" + gitsLine, CodeUnreachable, false},
		// GitHub's later lines name no reason alone.
		{"Please ask the owner to check their account.\n" + gitsLine, CodeUnreachable, false},
		// A banner holding the wording: ssh's own line comes before git's.
		{"ERROR: This repository was archived so it is read-only.\nConnection closed by 203.0.113.1 port 22\n" + gitsLine, CodeUnreachable, false},
		{"ERROR: This repository was archived so it is read-only.\ndebug1: Exit status 255\nConnection closed by 203.0.113.1 port 22\n" + gitsLine, CodeUnreachable, false},
		// A debug line from before the session (here after a banner) is not
		// skipped.
		{"ERROR: This repository was archived so it is read-only.\ndebug1: Authentications that can continue: publickey\n" + gitsLine, CodeUnreachable, false},
		// A bare line that is not one of GitHub's lasting reasons from its
		// start (a ProxyCommand's own notice, with ssh at LogLevel QUIET) is
		// not the forge's; on a remote: line the wording counts anywhere.
		{"bastion: the repository owner has an IP allow list enabled\n" + gitsLine, CodeUnreachable, false},
		{"API rate limit exceeded for 203.0.113.7.\n" + gitsLine, CodeUnreachable, false},
		{"ERROR: The repository owner has an IP allow list enabled, and 203.0.113.7 is not permitted to access this repository.\n" + gitsLine, CodeForgeRefused, true},
		{"remote: GitLab: You can't push code to an archived project.\n" + gitsLine, CodeForgeRefused, true},
		// Git's tracing between them, timed, bare or cut from the end of a
		// line, reads as it does untraced.
		{"ERROR: This repository was archived so it is read-only.\n07:33:21.214965 run-command.c:765       trace: start_command: ssh git@h 'git-upload-pack '\\''o/r.git'\\'''\n07:33:21.215001 pkt-line.c:80           packet:        fetch< 0000\n" + gitsLine, CodeForgeRefused, true},
		{"ERROR: This repository was archived so it is read-only.\ntrace: run_command: ssh git@h\npacket:        fetch< 0000\n07:33:28.939955 usage.c:73                        error Could not read from remote repository.\n" + gitsLine, CodeForgeRefused, true},
		{"ERROR: This repository was archived so it is read-only.07:33:21.215001 pkt-line.c:80           packet:        fetch< 0000\n" + gitsLine, CodeForgeRefused, true},
		{"remote: The repository is temporarily read-only. Please try again later.\npacket:        fetch< 0000\n" + gitsLine, CodeUnreachable, true},
		// Text that looks like tracing inside git's quoted path is not cut,
		// so the quote closes and git's next line still reads.
		{"fatal: '/srv/a == Info: b' does not appear to be a git repository\nfatal: Authentication failed for 'https://h/o/r.git/'", CodeAuth, false},
		{"fatal: '/srv/a\nb == Info: c' does not appear to be a git repository\nfatal: Authentication failed for 'https://h/o/r.git/'", CodeAuth, false},
		{"fatal: '/srv/a\ntrace: b' does not appear to be a git repository\nfatal: Authentication failed for 'https://h/o/r.git/'", CodeAuth, false},
		// A banner's wording stays unnamed with tracing too.
		{"ERROR: This repository was archived so it is read-only.\ntrace: run_command: ssh git@h\nConnection closed by 203.0.113.1 port 22\n" + gitsLine, CodeUnreachable, false},
		// No git line after it, or another of git's lines (not ssh's hang-up).
		{"ERROR: This repository was archived so it is read-only.", CodeUnreachable, false},
		{"remote: API rate limit exceeded for 203.0.113.7.\nfatal: the remote end hung up unexpectedly", CodeUnreachable, false},
		{"remote: This repository was archived so it is read-only.\nerror: RPC failed; HTTP 500 curl 22 The requested URL returned error: 500", CodeUnreachable, false},
		// An ERR packet's text is the server's, but git writes nothing after it.
		{"fatal: remote error: This repository was archived so it is read-only.", CodeUnreachable, false},
	} {
		err := l.failure(Output{Stderr: tc.stderr}, errors.New("exit status 128"))
		var e *Error
		if named := errors.As(err, &e) && e.forgeReason; CodeOf(err) != tc.code || named != tc.named {
			t.Errorf("%q: code %q named %v, want %q named %v: %v", tc.stderr, CodeOf(err), named, tc.code, tc.named, err)
		}
	}
}

// LocalState reads a claim commit's state here, and "" for anything else.
func TestLocalStateReadsAClaimCommitHere(t *testing.T) {
	a := client(t, bare(t), "A")
	held := acquire(t, a, "x-1")
	res, err := a.lock.Replace(ctx, "x-1", held, StateLanding)
	if err != nil || res.Outcome != Owned {
		t.Fatalf("%+v, %v", res, err)
	}
	tree := sh(t, a.dir, "hash-object", "-w", "-t", "tree", "/dev/null")
	cmd := exec.Command("git", "commit-tree", tree, "-m", "not a claim")
	cmd.Dir = a.dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=bops", "GIT_AUTHOR_EMAIL=bops@invalid", "GIT_COMMITTER_NAME=bops", "GIT_COMMITTER_EMAIL=bops@invalid")
	raw, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	other := strings.TrimSpace(string(raw))
	for sha, want := range map[string]string{
		held:    StateHeld,
		res.SHA: StateLanding,
		other:   "",
		"":      "",
		"-p":    "",
		"1111111111111111111111111111111111111111": "",
	} {
		if got := a.lock.LocalState(ctx, sha); got != want {
			t.Errorf("LocalState(%q) = %q, want %q", sha, got, want)
		}
	}
}

// Real git against a server that refuses the credentials, under a translated
// locale: Exec must keep git's wording English, or the signs would miss.
func TestFailureClassifiesRealGitAuthRefusals(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("LC_ALL", "de_DE.UTF-8")
	t.Setenv("LANGUAGE", "de")
	if env := strings.Join(Exec{}.env(ctx, Cmd{Args: []string{"status"}}), " "); !strings.Contains(env, "LC_ALL=C") {
		t.Fatalf("Exec sets no C locale: %s", env) // a machine with no translations would not show it below
	}
	for _, tc := range []struct {
		name, user string
		status     int
	}{
		{"401 with no credentials", "", http.StatusUnauthorized},
		{"401 refusing credentials", "u:p@", http.StatusUnauthorized},
		{"403", "u:p@", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("WWW-Authenticate", `Basic realm="x"`)
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()
			dir := t.TempDir()
			sh(t, dir, "init", "-q")
			sh(t, dir, "remote", "add", "origin", strings.Replace(srv.URL, "://", "://"+tc.user, 1)+"/o/r.git")
			l := &Lock{Git: Exec{Dir: dir}}
			if _, _, err := l.Live(ctx, "x-1"); CodeOf(err) != CodeAuth {
				t.Fatalf("code %q, want %q: %v", CodeOf(err), CodeAuth, err)
			}
		})
	}
}

// Real git against a server that answers as a forge does when it refuses for a
// reason no credential fixes: the status and a text/plain body, which git
// prints as remote: lines. The bodies are the forges' own wording (see
// forgeRefusal); the same status with no such reason stays git_auth.
func TestFailureClassifiesRealGitForgeRefusals(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, tc := range []struct {
		name, body string
		status     int
		code       string
	}{
		{"github disabled", "Access to this repository has been disabled by GitHub staff.\nIf you are the repository owner, you can contact support via https://support.github.com/contact for more information.\n", http.StatusForbidden, CodeForgeRefused},
		{"github archived", "This repository was archived so it is read-only.\n", http.StatusForbidden, CodeForgeRefused},
		{"github ip allow list", "The repository owner has an IP allow list enabled, and 203.0.113.7 is not permitted to access this repository.\n", http.StatusForbidden, CodeForgeRefused},
		{"github rate limit", "You have exceeded a secondary rate limit. Please wait a few minutes before you try again.\n", http.StatusForbidden, CodeUnreachable},
		{"gitlab archived", "You can't push code to an archived project.", http.StatusForbidden, CodeForgeRefused},
		{"gitlab read-only", "The repository is temporarily read-only. Please try again later.", http.StatusForbidden, CodeUnreachable},
		{"gitlab rate limit", "Retry later\n", http.StatusTooManyRequests, CodeUnreachable},
		{"other 403 body", "Forbidden\n", http.StatusForbidden, CodeAuth},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			dir := t.TempDir()
			sh(t, dir, "init", "-q")
			sh(t, dir, "remote", "add", "origin", strings.Replace(srv.URL, "://", "://u:p@", 1)+"/o/r.git")
			l := &Lock{Git: Exec{Dir: dir}}
			_, _, err := l.Live(ctx, "x-1")
			if CodeOf(err) != tc.code {
				t.Fatalf("code %q, want %q: %v", CodeOf(err), tc.code, err)
			}
			if first, _, _ := strings.Cut(tc.body, "\n"); !strings.Contains(err.Error(), "remote: "+first) {
				t.Errorf("the forge's reason is not in the error: %v", err)
			}
			named := tc.code != CodeAuth && tc.status == http.StatusForbidden
			if says := strings.Contains(err.Error(), "for a reason other than credentials"); says != named {
				t.Errorf("error names a refusal %v, want %v: %v", says, named, err)
			}
			d := l.Doctor(ctx)
			if len(d.Checks) < 2 || d.Checks[1].ID != "fetch" || strings.Contains(d.Checks[1].Next, "forge's lines of detail") != named {
				t.Fatalf("doctor's fetch next does not follow the refusal (%v): %+v", named, d.Checks)
			}
			// A fetch is never refused for an archived or read-only repository,
			// so its next names neither; only a lasting refusal says not to retry.
			if next := d.Checks[1].Next; strings.Contains(next, "archived") || strings.Contains(next, "maintenance") || strings.Contains(next, "do not retry") != (tc.code == CodeForgeRefused) {
				t.Errorf("doctor's fetch next: %s", next)
			}
		})
	}
}

// An unreachable remote that names a wait carries it as retryAfter: the last
// Retry-After git's curl tracing shows, else a minute for a rate limit (a 429,
// or a passing forge reason naming one); a lasting refusal, a credential
// refusal, a maintenance window and a dropped connection carry none.
func TestFailureNamesTheForgesWait(t *testing.T) {
	l := &Lock{}
	const (
		gh403  = "\nfatal: unable to access 'https://github.com/o/r.git/': The requested URL returned error: 403"
		gl429  = "remote: Retry later\nfatal: unable to access 'https://gitlab.com/o/r.git/': The requested URL returned error: 429"
		header = "18:16:24.710258 http.c:953              <= Recv header: HTTP/1.0 429 Too Many Requests\n18:16:24.710268 http.c:953              <= Recv header: Retry-After: %s\n"
	)
	for _, tc := range []struct {
		stderr, code string
		wait         int
	}{
		{"remote: You have exceeded a secondary rate limit. Please wait a few minutes before you try again." + gh403, CodeUnreachable, rateLimitWait},
		{"remote: API rate limit exceeded for 203.0.113.7.\nerror: RPC failed; result=22, HTTP code = 403", CodeUnreachable, rateLimitWait},
		{gl429, CodeUnreachable, rateLimitWait},
		{"error: RPC failed; HTTP 429 curl 22 The requested URL returned error: 429\nfatal: expected flush after ref listing", CodeUnreachable, rateLimitWait},
		{"error: RPC failed; result=22, HTTP code = 429\nfatal: the remote end hung up unexpectedly", CodeUnreachable, rateLimitWait},
		{"error: RPC failed; HTTP 429 curl 56 Recv failure: Connection reset by peer\nfatal: expected flush after ref listing", CodeUnreachable, rateLimitWait},
		// Only the last response's header counts: an earlier 200's is not its.
		{"18:16:24.700000 http.c:953              <= Recv header: HTTP/1.1 200 OK\n18:16:24.700001 http.c:953              <= Recv header: Retry-After: 42\n18:16:24.710258 http.c:953              <= Recv header: HTTP/1.1 429 Too Many Requests\n" + gl429, CodeUnreachable, rateLimitWait},
		{fmt.Sprintf(header, "42") + gl429, CodeUnreachable, 42},
		{fmt.Sprintf(header, "7") + fmt.Sprintf(header, "42") + gl429, CodeUnreachable, 42},
		{fmt.Sprintf(header, "86400") + gl429, CodeUnreachable, maxRetryAfter},
		{fmt.Sprintf(header, "99999999999999999999") + gl429, CodeUnreachable, maxRetryAfter},
		{fmt.Sprintf(header, "600") + gl429, CodeUnreachable, 600},
		{"< Retry-After: 42\n" + gl429, CodeUnreachable, rateLimitWait}, // not git's tracing
		{fmt.Sprintf(header, "0") + gl429, CodeUnreachable, rateLimitWait},
		{fmt.Sprintf(header, "Wed, 21 Oct 2026 07:28:00 GMT") + gl429, CodeUnreachable, rateLimitWait},
		// A 503 that names a wait, with no rate limit.
		{fmt.Sprintf(header, "120") + "fatal: unable to access 'https://h/o/r.git/': The requested URL returned error: 503", CodeUnreachable, 120},
		// A server's line naming a wait is not git's tracing: a remote: line,
		// a bare line (over ssh, or after a newline in an ERR packet's text)
		// with no 429 or other status error from git, or one without the
		// trace's prefix.
		{"remote: <= Recv header: Retry-After: 42\nfatal: the remote end hung up unexpectedly", CodeUnreachable, 0},
		{"fatal: remote error: busy\n18:16:24.710268 http.c:953              <= Recv header: Retry-After: 42", CodeUnreachable, 0},
		{"fatal: remote error: x\nfatal: unable to access 'u': The requested URL returned error: 503\n18:16:24.710268 http.c:953              <= Recv header: Retry-After: 900", CodeUnreachable, 0},
		{fmt.Sprintf(header, "42") + "fatal: Could not read from remote repository.", CodeUnreachable, 0},
		{"<= Recv header: Retry-After: 42\n" + gl429, CodeUnreachable, rateLimitWait},
		// Passing reasons that name no wait, and a quoted URL that only looks like a 429.
		{"remote: Git push is not allowed because this GitLab instance is currently in (read-only) maintenance mode." + gh403, CodeUnreachable, 0},
		{"remote: The repository is temporarily read-only. Please try again later." + gh403, CodeUnreachable, 0},
		{"fatal: unable to access 'https://h/returned error: 429/r.git/': Could not resolve host: h", CodeUnreachable, 0},
		{"fatal: unable to access remote", CodeUnreachable, 0},
		// A rate limit beside a lasting reason, or with no 403 to excuse it, or a credential refusal.
		{"remote: API rate limit exceeded for 203.0.113.7.\nremote: This repository was archived so it is read-only." + gh403, CodeForgeRefused, 0},
		{"remote: API rate limit exceeded for 203.0.113.7.\nfatal: the remote end hung up unexpectedly", CodeUnreachable, 0},
		{"remote: API rate limit exceeded for 203.0.113.7.\nerror: RPC failed; HTTP 401 curl 22 The requested URL returned error: 401", CodeAuth, 0},
		{fmt.Sprintf(header, "42") + "fatal: Authentication failed for 'https://h/o/r.git/'", CodeAuth, 0},
	} {
		err := l.failure(Output{Stderr: tc.stderr}, errors.New("exit status 128"))
		if got, wait := CodeOf(err), RetryAfterOf(err); got != tc.code || wait != tc.wait {
			t.Errorf("%q: code %q, retry after %d; want %q, %d", tc.stderr, got, wait, tc.code, tc.wait)
		}
	}
	if RetryAfterOf(errors.New("plain")) != 0 || RetryAfterOf(&Error{Code: CodeAuth, retryAfter: 9}) != 0 {
		t.Error("only an unreachable lock error carries a wait")
	}
}

// Real git against a server that rate-limits as GitLab does (429, a
// text/plain "Retry later" and a Retry-After header): git shows the header
// only under GIT_TRACE_CURL or GIT_CURL_VERBOSE, so the wait is the header's
// there and a minute otherwise.
func TestFailureReadsARealRetryAfter(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Retry-After", "42")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, "Retry later\n")
	}))
	defer srv.Close()
	dir := t.TempDir()
	sh(t, dir, "init", "-q")
	sh(t, dir, "remote", "add", "origin", srv.URL+"/o/r.git")
	l := &Lock{Git: Exec{Dir: dir}}
	for _, tc := range []struct {
		trace string
		wait  int
	}{{"", rateLimitWait}, {"GIT_TRACE_CURL", 42}, {"GIT_CURL_VERBOSE", 42}} {
		t.Run("trace="+tc.trace, func(t *testing.T) {
			for _, k := range []string{"GIT_TRACE_CURL", "GIT_CURL_VERBOSE"} {
				t.Setenv(k, "") // restored after the test; git counts a set but empty GIT_CURL_VERBOSE
				os.Unsetenv(k)
			}
			if tc.trace != "" {
				t.Setenv(tc.trace, "1")
			}
			_, _, err := l.Live(ctx, "x-1")
			if CodeOf(err) != CodeUnreachable || RetryAfterOf(err) != tc.wait {
				t.Fatalf("code %q, retry after %d; want unreachable, %d: %v", CodeOf(err), RetryAfterOf(err), tc.wait, err)
			}
		})
	}
}

// fakeSSH has git run script as its ssh command. Git runs GIT_SSH_COMMAND
// through the shell, so the path goes in the environment and the command
// expands it quoted: a temp dir holding a quote or a $ stays one word.
func fakeSSH(t *testing.T, script string) {
	t.Helper()
	t.Setenv("BOPS_TEST_SSH", script)
	t.Setenv("GIT_SSH_COMMAND", `"$BOPS_TEST_SSH"`)
}

// Real git over an ssh command that writes what a server wrote before git
// started (captured from gitolite and an sshd banner) and exits: the server's
// lines reach stderr with no remote: prefix, beside git's own.
func TestFailureClassifiesRealGitSSHServerLines(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, tc := range []struct{ name, stderr, packet, code string }{
		{"gitolite read", "FATAL: R any o/r bob DENIED by fallthru\n(or you mis-spelled the reponame)\n", "", CodeAuth},
		{"gitlab not found", "remote: \nremote: The project you were looking for could not be found or you don't have permission to view it.\nremote: \n", "", CodeAuth},
		{"banner", "Notice: after 3 authentication failed attempts your IP is blocked.\nIf you see Permission denied (publickey), add your key.\nmaintenance in progress\n", "", CodeUnreachable},
		{"banner and key refused", "Notice: after 3 authentication failed attempts your IP is blocked.\nbob@h: Permission denied (publickey).\n", "", CodeAuth},
		// An ERR packet, which git shows as "fatal: remote error: <text>".
		{"err packet", "", "ERR authentication failed", CodeUnreachable},
		{"err packet from git daemon", "", "ERR access denied or repository not exported: /o/r.git", CodeUnreachable},
		{"err packet naming a forge's denial", "", "ERR FATAL: R any o/r bob DENIED by fallthru", CodeAuth},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			script := filepath.Join(dir, "fake-ssh")
			packet := ""
			if tc.packet != "" {
				packet = fmt.Sprintf("%04x%s\n", len(tc.packet)+5, tc.packet)
			}
			for name, text := range map[string]string{"stderr.txt": tc.stderr, "stdout.txt": packet} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(script, []byte("#!/bin/sh\ncat \"$BOPS_TEST_DIR/stderr.txt\" >&2\ncat \"$BOPS_TEST_DIR/stdout.txt\"\nexit 1\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			fakeSSH(t, script)
			t.Setenv("BOPS_TEST_DIR", dir)
			repo := filepath.Join(dir, "repo")
			sh(t, dir, "init", "-q", repo)
			sh(t, repo, "remote", "add", "origin", "git@h:o/r.git")
			l := &Lock{Git: Exec{Dir: repo}}
			_, _, err := l.Live(ctx, "x-1")
			if CodeOf(err) != tc.code {
				t.Fatalf("code %q, want %q: %v", CodeOf(err), tc.code, err)
			}
			if tc.packet != "" && !strings.Contains(err.Error(), "fatal: remote error: "+strings.TrimPrefix(tc.packet, "ERR ")) {
				t.Errorf("git did not show the packet as a remote error: %v", err)
			}
		})
	}
}

// Real git, traced, over an ssh command that writes a forge's lasting refusal
// and exits: git's trace lines between the refusal and git's "fatal: Could
// not read from remote repository." leave it forge_refused. Git traces
// nothing there itself under GIT_TRACE or GIT_TRACE_PACKET, so the command
// runs a git under the same tracing after the refusal, as a wrapper around
// ssh may, whose trace lines git's stderr then holds.
func TestFailureReadsARealTracedSSHRefusal(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	const refusal = "ERROR: This repository was archived so it is read-only."
	for _, env := range [][]string{nil, {"GIT_TRACE"}, {"GIT_TRACE_PACKET"}, {"GIT_TRACE", "GIT_TRACE_PACKET", "GIT_TRACE_BARE"}} {
		t.Run("trace="+strings.Join(env, "+"), func(t *testing.T) {
			for _, k := range []string{"GIT_TRACE", "GIT_TRACE_PACKET", "GIT_TRACE_BARE"} {
				t.Setenv(k, "") // restored after the test
				os.Unsetenv(k)
			}
			dir := t.TempDir()
			repo := filepath.Join(dir, "repo")
			sh(t, dir, "init", "-q", repo)
			sh(t, repo, "remote", "add", "origin", "git@h:o/r.git")
			body := "#!/bin/sh\necho '" + refusal + "' >&2\n"
			if env != nil {
				body += "git ls-remote \"$BOPS_TEST_REPO\" >/dev/null\n"
			}
			script := filepath.Join(dir, "fake-ssh")
			if err := os.WriteFile(script, []byte(body+"exit 1\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			fakeSSH(t, script)
			t.Setenv("BOPS_TEST_REPO", repo)
			for _, k := range env {
				t.Setenv(k, "1")
			}
			l := &Lock{Git: Exec{Dir: repo}}

			out, _ := l.Git.Run(ctx, Cmd{Args: []string{"ls-remote", "origin"}})
			_, after, ok := strings.Cut(out.Stderr, refusal+"\n")
			between, _, ok2 := strings.Cut(after, "fatal: Could not read from remote repository.")
			if traced := strings.TrimSpace(between) != ""; !ok || !ok2 || traced != (env != nil) || Scrub(between) != "" {
				t.Fatalf("want only trace lines (%v) between the refusal and git's line:\n%s", env != nil, out.Stderr)
			}
			_, _, err := l.Live(ctx, "x-1")
			var e *Error
			if CodeOf(err) != CodeForgeRefused || !errors.As(err, &e) || !e.forgeReason {
				t.Fatalf("code %q, want %q: %v", CodeOf(err), CodeForgeRefused, err)
			}
		})
	}
}

// Real git over an ssh command that serves fetches from a real repository and
// answers a push as a forge refusing it before git starts, or that drops every
// connection after a banner. GitHub writes its reason bare ("ERROR: This
// repository was archived so it is read-only.", as its users report it), and
// gitlab-shell between "remote:" lines and rules (internal/console). Git adds
// "fatal: Could not read from remote repository." after the server's lines;
// after a banner ssh writes its own line first, so a banner never names the
// reason.
func TestFailureClassifiesRealGitSSHForgeRefusals(t *testing.T) {
	const (
		rule   = "remote: ========================================================================\n"
		closed = "Connection closed by 203.0.113.1 port 22\n"
	)
	gitlab := func(msg string) string {
		return "remote: \n" + rule + "remote: \nremote: " + msg + "\nremote: \n" + rule + "remote: \n"
	}
	for _, tc := range []struct {
		name, stderr string
		pushOnly     bool // the server serves fetches and refuses pushes
		code         string
		named        bool
	}{
		{"github archived", "ERROR: This repository was archived so it is read-only.\n", true, CodeForgeRefused, true},
		{"github disabled", "ERROR: Access to this repository has been disabled by GitHub staff.\n", false, CodeForgeRefused, true},
		{"github disabled by staff, five lines", githubStaffDisabled, false, CodeForgeRefused, true},
		{"github disabled, two lines", githubDisabled, false, CodeForgeRefused, true},
		{"gitlab archived", gitlab("You can't push code to an archived project."), true, CodeForgeRefused, true},
		{"gitlab read-only", gitlab("The repository is temporarily read-only. Please try again later."), true, CodeUnreachable, true},
		{"banner, then the refusal", "Welcome to h.\nERROR: This repository was archived so it is read-only.\n", true, CodeForgeRefused, true},
		{"banner holding the wording, then a dropped connection", "ERROR: This repository was archived so it is read-only.\n" + closed, false, CodeUnreachable, false},
		{"prefixed banner holding the wording, then a dropped connection", gitlab("You can't push code to an archived project.") + closed, false, CodeUnreachable, false},
		{"banner holding github's lines, then a dropped connection", githubStaffDisabled + closed, false, CodeUnreachable, false},
		{"banner holding the wording, then another answer", "This repository was archived so it is read-only.\nERROR: Repository not found.\n", true, CodeUnreachable, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := bare(t)
			a := client(t, r, "A")
			dir := t.TempDir()
			text := filepath.Join(dir, "stderr.txt")
			if err := os.WriteFile(text, []byte(tc.stderr), 0o600); err != nil {
				t.Fatal(err)
			}
			refuse := "*"
			if tc.pushOnly {
				refuse = "*git-receive-pack*"
			}
			script := filepath.Join(dir, "fake-ssh")
			body := "#!/bin/sh\ncase \"$*\" in\n" + refuse + ") cat \"$BOPS_TEST_TEXT\" >&2; exit 1;;\nesac\nexec git upload-pack \"$BOPS_TEST_REPO\"\n"
			if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
				t.Fatal(err)
			}
			fakeSSH(t, script)
			t.Setenv("BOPS_TEST_TEXT", text)
			t.Setenv("BOPS_TEST_REPO", r)
			sh(t, a.dir, "remote", "set-url", "origin", "git@h:o/r.git")

			res, err := a.lock.Acquire(ctx, "x-1")
			if CodeOf(err) != tc.code {
				t.Fatalf("%+v, code %q, want %q: %v", res, CodeOf(err), tc.code, err)
			}
			var e *Error
			if named := errors.As(err, &e) && e.forgeReason; named != tc.named {
				t.Errorf("named a forge's reason %v, want %v: %v", named, tc.named, err)
			}
			if stop := strings.Contains(err.Error(), "do not retry"); stop != (tc.code == CodeForgeRefused) {
				t.Errorf("error says not to retry %v: %v", stop, err)
			}
			// doctor's fetch meets a refusal of every request; else its push
			// dry run does.
			check := "fetch"
			if tc.pushOnly {
				check = "push"
			}
			c := checkOf(t, a.lock.Doctor(ctx), check)
			if c.Code != tc.code || strings.Contains(c.Next, "forge's lines of detail") != tc.named {
				t.Errorf("doctor's %s check: %+v", check, c)
			}
		})
	}
}

// Real git against a pre-receive hook whose lines git colours (color.remote or
// color.ui always) or the server coloured itself: a forge's denial is git_auth
// and its lasting reason forge_refused, as without colour, and git's own
// colour stays out of the error.
func TestFailureReadsColouredSideband(t *testing.T) {
	for _, tc := range []struct{ name, config, line, code string }{
		{"color.remote denial", "color.remote", "ERROR: You are not allowed to push code to this project.", CodeAuth},
		{"color.ui denial", "color.ui", "ERROR: You are not allowed to push code to this project.", CodeAuth},
		{"server's colour denial", "", "\x1b[31mERROR\x1b[m: You are not allowed to push code to this project.", CodeAuth},
		{"color.remote refusal", "color.remote", "ERROR: You can't push code to an archived project.", CodeForgeRefused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := bare(t)
			a := client(t, r, "A")
			held := acquire(t, a, "x-1")
			if tc.config != "" {
				sh(t, a.dir, "config", tc.config, "always")
			}
			text := filepath.Join(r, "hook-stderr.txt")
			if err := os.WriteFile(text, []byte(tc.line+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			hook := filepath.Join(r, "hooks", "pre-receive")
			if err := os.WriteFile(hook, []byte("#!/bin/sh\ncat \"$BOPS_TEST_TEXT\" >&2\nexit 1\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("BOPS_TEST_TEXT", text) // the hook inherits the push's environment
			// A leased replace the hook refuses leaves the ref as it was, so its
			// stderr is classified; a create the hook refuses is lock_unsupported
			// unless a remote: line names a forge's reason.
			res, err := a.lock.Replace(ctx, "x-1", held, StateHeld)
			if tc.code == CodeForgeRefused {
				res, err = a.lock.Acquire(ctx, "x-2")
			}
			if CodeOf(err) != tc.code {
				t.Fatalf("%+v, code %q, want %q: %v", res, CodeOf(err), tc.code, err)
			}
			if tc.config != "" && strings.Contains(err.Error(), "\x1b") {
				t.Errorf("git's colour reached the error: %q", err)
			}
		})
	}
}

// Scrub leaves no terminal control sequence in git's output: a server's
// colour, erase and hyperlink, raw or as git masks them, C1 controls, and a
// carriage return or backspace that would let later text overwrite earlier.
// The inputs are bytes git 2.56 relayed from a pre-receive hook.
func TestScrubRemovesControlSequences(t *testing.T) {
	for in, want := range map[string]string{
		// sideband.allowControlCharacters=true: every byte raw. U+009B opens a
		// CSI, so the x after it is its final byte.
		"remote: \x1b[31mERROR\x1b[m: a \x1b]8;;http://evil\x1b\\link\x1b]8;;\x07 b \x1b[2Kc \x1b]0;title\x07 d        \rremote: HIDE e\bf \u009bx        \n": "remote: ERROR: a link b c  d        \nremote: HIDE e?f",
		// git's default: a colour raw, the rest masked as text no terminal
		// acts on, which stays.
		"remote: \x1b[31mERROR\x1b[m: a ^[]8;;http://evil^[\\link^[]8;;^G b ^[[2Kc        \rremote: HIDE e^Hf \u009bx        \n": "remote: ERROR: a ^[]8;;http://evil^[\\link^[]8;;^G b ^[[2Kc        \nremote: HIDE e^Hf",
		// C1 forms, a DCS, two-byte escapes; an unterminated OSC loses only
		// its opening, so text after it stays.
		"a\u009b1mb\u009d0;t\u009cc\x1bPq#0\x1b\\d\x1bce\x1b(Bf\x1b]0;rest of line\ng": "abcdef0;rest of line\ng",
		"bd sync: exit 1: remote: \x1b]0;x; run bops sync":                             "bd sync: exit 1: remote: 0;x; run bops sync",
		"a\u009d0;b": "a?0;b",
		// Other controls and text-hiding runes are shown, not acted on.
		"a\x00b\x07c\x7fd\u0085e\u202ef\u200bg\U000E0041h\u2060i\tz": "a?b?c?d?e?f?g?h?i\tz",
		"a\u2028b\u2029c\u00add\u034fe\U000E0100f":                   "a?b?c?d?e?f",
		// Visible number marks and an emoji's variation selector stay.
		"\u0600\u0661 \u070f \u2764\ufe0f": "\u0600\u0661 \u070f \u2764\ufe0f",
		// Raw 8-bit C1 bytes are not UTF-8 and are shown as U+FFFD.
		"a\x9b31mb\x9d0;t\x07c":                                   "a\ufffd31mb\ufffd0;t?c",
		"emoji \U0001F469\u200d\U0001F4BB and \u0928\u094d\u200c": "emoji \U0001F469\u200d\U0001F4BB and \u0928\u094d\u200c",
		"one\r\ntwo\rthree":                                       "one\ntwo\nthree",
		// Text that only looks like a sequence stays.
		"match ^[a-z]+$ and ^G and [31m":       "match ^[a-z]+$ and ^G and [31m",
		"path /tmp/a^[]b/c and ^[[:alpha:]]+$": "path /tmp/a^[]b/c and ^[[:alpha:]]+$",
		// Credentials still go, also when a sequence splits them.
		"fatal: 'https://user:pa\x1b[mss@h/r'": "fatal: 'https://***@h/r'",
		// A sequence that would swallow the URL's @ does not keep it.
		"fatal: 'https://bob:s3\x1b]cr@h/r'":    "fatal: 'https://***@h/r'",
		"fatal: 'https://bob:s3cr\x1b[@h/r'":    "fatal: 'https://***@h/r'",
		"fatal: 'https://u:t\x1b[/@host/r'":     "fatal: 'https://***@host/r'",
		"fatal: 'https://u:t\x1b]/@host/r\x07'": "fatal: 'https://***@'",
	} {
		got := Scrub(in)
		if got != want {
			t.Errorf("Scrub(%q)\n got %q\nwant %q", in, got, want)
		}
		for _, r := range got {
			if r != '\n' && r != '\t' && (unicode.IsControl(r) || HidesText(r)) {
				t.Errorf("Scrub(%q) = %q keeps %U", in, got, r)
			}
		}
	}
}

// Scrub drops every line of git's tracing, whose curl lines carry a forge's
// Set-Cookie response header (git redacts only its request credentials), and
// writes a credential header's value as *** wherever else it appears. The
// trace lines are git 2.56's, from GIT_TRACE_CURL, GIT_CURL_VERBOSE and
// GIT_TRACE_BARE.
func TestScrubDropsGitTraceAndCredentialHeaders(t *testing.T) {
	const (
		timed = "18:58:47.444466 http.c:994              == Info: Could not find host 127.0.0.1 in the .netrc file; using defaults\n" +
			"18:58:47.444866 http.c:953              => Send header: GET /o/r.git/info/refs?service=git-upload-pack HTTP/1.1\r\n" +
			"18:58:47.444867 http.c:953              => Send header: Authorization: Basic <redacted>\n" +
			"18:58:47.445331 http.c:953              <= Recv header: HTTP/1.0 429 Too Many Requests\n" +
			"18:58:47.445349 http.c:953              <= Recv header: Set-Cookie: _gitlab_session=SECRET; path=/; HttpOnly\n" +
			"18:58:47.445352 http.c:953              <= Recv header: Retry-After: 42\n" +
			"18:58:47.445353 http.c:1053             <= Recv data: SECRET body\n" +
			"18:58:47.445359 http.c:994              == Info: shutting down connection #0\n"
		bare = "== Info:   Trying 127.0.0.1:18734...\n=> Send header, 0000000237 bytes (0x000000ed)\n" +
			"<= Recv header: Set-Cookie: _gitlab_session=SECRET; path=/\n<= Recv SSL data, 5 bytes\n=> Send data: SECRET\n"
		git = "remote: Retry later\nfatal: unable to access 'http://127.0.0.1:18734/o/r.git/': The requested URL returned error: 429"
	)
	for in, want := range map[string]string{
		timed + git: git,
		bare + git:  git,
		// A progress line ends in a carriage return, so a trace line can follow one.
		"Receiving objects:  10% (1/10)\r18:58:47.445349 http.c:953              <= Recv header: Set-Cookie: s=SECRET\n" + git: "Receiving objects:  10% (1/10)\n" + git,
		// An error that put git's raw stderr after its own text.
		"exit status 128: " + timed + git: "exit status 128: \n" + git,
		// A bare curl line indented, or after bops's text on its line.
		"  <= Recv header: x-token: SECRET\nexit status 128: <= Recv data, 6 bytes (0x6)\n" + git: "exit status 128: \n" + git,
		// Other git tracing (GIT_TRACE, GIT_TRACE_PACKET), timed or bare, goes too.
		"18:58:47.444466 git.c:476               trace: built-in: git ls-remote https://u:SECRET@h/r\n18:58:47.444467 pkt-line.c:80           packet:          git< SECRET\n" + git: git,
		"trace: built-in: git ls-remote SECRET\npacket:          git< SECRET\n" + git:                                                                                               git,
		// A credential header outside git's tracing keeps its name only.
		"remote: Set-Cookie: s=SECRET; path=/\nremote: cookie:SECRET\n< authorization: Bearer SECRET\nProxy-Authorization: Basic SECRET\n{\"Cookie\": \"SECRET\"}": "remote: Set-Cookie: ***\nremote: cookie:***\n< authorization: ***\nProxy-Authorization: ***\n{\"Cookie\": ***",
		"> PRIVATE-TOKEN: SECRET\n> Job-Token: SECRET": "> PRIVATE-TOKEN: ***\n> Job-Token: ***",
		"< Set-Cookie2: s=SECRET\n> Cookie2: SECRET":   "< Set-Cookie2: ***\n> Cookie2: ***",
		// A quoted ref or path that ends in a header name keeps git's reason.
		"error: cannot lock ref 'refs/heads/authorization': is at 1234 but expected 5678":       "error: cannot lock ref 'refs/heads/authorization': is at 1234 but expected 5678",
		"fatal: could not read Password for 'https://h/x/job-token': terminal prompts disabled": "fatal: could not read Password for 'https://h/x/job-token': terminal prompts disabled",
		`{\"Set-Cookie\":\"s=SECRET\"} {'cookie': 'SECRET'}`:                                    `{\"Set-Cookie\":***`,
		"exit status 1: Set-Cookie: s=SECRET; check credentials":                                "exit status 1: Set-Cookie: ***",
		// An empty value is written as *** too, so text added after it later stays.
		"remote: Cookie:\nok": "remote: Cookie:***\nok",
		// Text that only looks like tracing, or a header named in prose, stays.
		"at 18:58 the remote said == Info x":       "at 18:58 the remote said == Info x",
		"remote: Info: <= Recv ok":                 "remote: Info: <= Recv ok",
		"remote: set a cookie, then authorization": "remote: set a cookie, then authorization",
		"remote: a trace: of it":                   "remote: a trace: of it",
	} {
		got := Scrub(in)
		if got != want {
			t.Errorf("Scrub(%q)\n got %q\nwant %q", in, got, want)
		}
		if strings.Contains(got, "SECRET") {
			t.Errorf("Scrub(%q) = %q keeps the secret", in, got)
		}
		// Scrubbing again, as an error holding scrubbed text is, changes nothing.
		for _, after := range []string{"; run bops sync", "): run bops sync"} {
			if again := Scrub("x (" + got + after); again != "x ("+got+after {
				t.Errorf("Scrub is not stable on %q: %q", got, again)
			}
		}
	}
}

// Real git 2.56 under each way it traces curl, against a local server that
// rate-limits and sets a session cookie: the error holds git's own lines and
// neither the cookie nor any trace line.
func TestFailureKeepsGitsCurlTraceOutOfTheError(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	const cookie = "_gitlab_session=c0ffee5ecret"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Set-Cookie", cookie+"; path=/; HttpOnly")
		w.Header().Set("Retry-After", "42")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, "Retry later\n")
	}))
	defer srv.Close()
	dir := t.TempDir()
	sh(t, dir, "init", "-q")
	sh(t, dir, "remote", "add", "origin", srv.URL+"/o/r.git")
	l := &Lock{Git: Exec{Dir: dir}}
	for _, env := range [][]string{{"GIT_TRACE_CURL"}, {"GIT_CURL_VERBOSE"}, {"GIT_TRACE_CURL", "GIT_TRACE_BARE"}} {
		t.Run(strings.Join(env, "+"), func(t *testing.T) {
			for _, k := range []string{"GIT_TRACE_CURL", "GIT_CURL_VERBOSE", "GIT_TRACE_BARE"} {
				t.Setenv(k, "") // restored after the test; git counts a set but empty GIT_CURL_VERBOSE
				os.Unsetenv(k)
			}
			for _, k := range env {
				t.Setenv(k, "1")
			}
			out, _ := l.Git.Run(ctx, Cmd{Args: []string{"ls-remote", "origin"}})
			if !strings.Contains(out.Stderr, "Set-Cookie: "+cookie) {
				t.Fatalf("git did not trace the cookie, so this test shows nothing:\n%s", out.Stderr)
			}
			_, _, err := l.Live(ctx, "x-1")
			// The classifier read the traced Retry-After before Scrub dropped
			// it; a bare trace line is not one (waitNamed), so a 429 waits a minute.
			wait := 42
			if len(env) > 1 {
				wait = rateLimitWait
			}
			if CodeOf(err) != CodeUnreachable || RetryAfterOf(err) != wait {
				t.Fatalf("code %q, retry after %d; want unreachable, %d: %v", CodeOf(err), RetryAfterOf(err), wait, err)
			}
			for _, text := range []string{err.Error(), Scrub(err.Error())} {
				for _, bad := range []string{"c0ffee5ecret", "Recv header", "Send header", "== Info", "http.c:"} {
					if strings.Contains(text, bad) {
						t.Errorf("%q reached the error: %q", bad, text)
					}
				}
				if !strings.Contains(text, "Retry later") || !strings.Contains(text, "returned error: 429") {
					t.Errorf("git's own lines are gone: %q", text)
				}
			}
		})
	}
}

// The classifier drops git's masked CSI and terminated OSC, and leaves a
// masked OSC cut short, so it cannot drop the rest of its line.
func TestStderrLinesDropsMaskedSequences(t *testing.T) {
	for in, want := range map[string]string{
		"remote: ^[[2KERROR: denied":                      "remote: ERROR: denied",
		"remote: ^[]8;;http://x^[\\ERROR^[]8;;^G: denied": "remote: ERROR: denied",
		"remote: ^[]8;;http://x ERROR: denied":            "remote: ^[]8;;http://x ERROR: denied",
	} {
		if got := stderrLines(in); len(got) != 1 || got[0] != want {
			t.Errorf("stderrLines(%q) = %q, want %q", in, got, want)
		}
	}
}

// Real git against a pre-receive hook that colours its line, links a word,
// erases the line, sets the title and hides text behind a carriage return:
// no control character reaches the error, whether git masks them (its
// default) or passes them (sideband.allowControlCharacters), and the hidden
// text is shown.
func TestFailureKeepsAServersControlSequencesOutOfTheError(t *testing.T) {
	for _, allow := range []string{"", "true"} {
		t.Run("allow="+allow, func(t *testing.T) {
			r := bare(t)
			a := client(t, r, "A")
			held := acquire(t, a, "x-1")
			if allow != "" {
				sh(t, a.dir, "config", "sideband.allowControlCharacters", allow)
			}
			text := filepath.Join(r, "hook-stderr.txt")
			line := "\x1b[1;31mERROR\x1b[m: refused \x1b]8;;https://evil.invalid\x1b\\here\x1b]8;;\x07 \x1b[2K\x1b]0;pwned\x07ok\rHIDDEN e\bf\n"
			if err := os.WriteFile(text, []byte(line), 0o600); err != nil {
				t.Fatal(err)
			}
			hook := filepath.Join(r, "hooks", "pre-receive")
			if err := os.WriteFile(hook, []byte("#!/bin/sh\ncat \"$BOPS_TEST_TEXT\" >&2\nexit 1\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("BOPS_TEST_TEXT", text) // the hook inherits the push's environment
			_, err := a.lock.Replace(ctx, "x-1", held, StateHeld)
			if err == nil {
				t.Fatal("the hook's refusal was not an error")
			}
			got := Scrub(err.Error())
			for _, r := range got {
				if r != '\n' && r != '\t' && unicode.IsControl(r) {
					t.Errorf("%U reached the error: %q", r, got)
				}
			}
			// Git masks all but the colour by default, as text; with
			// allowControlCharacters the sequences go, payload and all.
			if allow != "" {
				for _, bad := range []string{"evil.invalid", "pwned"} {
					if strings.Contains(got, bad) {
						t.Errorf("%q reached the error: %q", bad, got)
					}
				}
			}
			if !strings.Contains(got, "remote: ERROR: refused ") || !strings.Contains(got, "\nremote: HIDDEN e") {
				t.Errorf("the server's text is not all shown: %q", got)
			}
		})
	}
}

// Real git for a remote whose path holds a newline: the line after it is the
// path, not a server's remote: line, so it names no denial.
func TestFailureReadsAPathANewlineSplit(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, path := range []string{
		"a\nremote: Invalid username or token/r.git",
		"a\nremote: Invalid username or token\nb/r.git",
		"a\nremote: The project you were looking for could not be found or you don't have permission/r.git",
		"https://127.0.0.1:1/a\nremote: Invalid username or token/r.git", // git writes it unquoted
	} {
		dir := t.TempDir()
		sh(t, dir, "init", "-q")
		// A local path stays relative to dir, where git runs, so git's
		// message holds no temp path, whose quotes would end git's quote;
		// ./ keeps git from reading the colon as an ssh host's.
		url := path
		if !strings.Contains(path, "://") {
			url = "./" + path
		}
		sh(t, dir, "remote", "add", "origin", url)
		l := &Lock{Git: Exec{Dir: dir}}
		if _, _, err := l.Live(ctx, "x-1"); CodeOf(err) != CodeUnreachable || !strings.Contains(err.Error(), "does not appear to be a git repository") && !strings.Contains(err.Error(), "url contains a newline") {
			t.Errorf("%q: code %q, want %q: %v", path, CodeOf(err), CodeUnreachable, err)
		}
	}
}

// ShowText escapes every rune safe refuses and every invalid UTF-8 byte, and
// keeps a safe multibyte rune whole, dropping it rather than splitting it at
// the cut.
func TestShowText(t *testing.T) {
	letters := func(r rune) bool { return r == 'é' || r >= 'a' && r <= 'z' }
	if got := ShowText("k", "a;b", true, letters); got != "a;b" {
		t.Errorf("ok text shown as %q", got)
	}
	if got, want := ShowText("k", "é;\xffa\u202e", false, letters), `k:é\x3b\xffa\xe2\x80\xae`; got != want {
		t.Errorf("ShowText = %s, want %s", got, want)
	}
	cut := ShowText("k", strings.Repeat("a", showIDMax-1)+"éé", false, letters)
	if !regexp.MustCompile(`^k:a{127}\.\.\.sha256-[0-9a-f]{32}$`).MatchString(cut) {
		t.Errorf("a safe rune split at the cut: %s", cut)
	}
}

// A URL's credentials go whole: userinfo up to the last @ before the path, and
// a query parameter that carries a token.
func TestScrubURLCredentials(t *testing.T) {
	for in, want := range map[string]string{
		"fatal: 'https://u:p@ss@h/r' not found":                                  "fatal: 'https://***@h/r' not found",
		"fatal: unable to access 'https://u:it's@h/r/': 403":                     "fatal: unable to access 'https://***@h/r/': 403",
		"bd dolt push: git+https://ci:tok@h/r.git and ssh://git@h2/r":            "bd dolt push: git+https://***@h/r.git and ssh://***@h2/r",
		"GET https://h/r.git/info/refs?access_token=SECRET&x=1":                  "GET https://h/r.git/info/refs?access_token=***&x=1",
		"fatal: 'https://h/r?private_token=SECRET' failed":                       "fatal: 'https://h/r?private_token=***' failed",
		"https://h/api?TOKEN=SECRET#frag":                                        "https://h/api?TOKEN=***#frag",
		"https://h/o?refresh_token=SECRET&api_key=SECRET&X-Amz-Signature=SECRET": "https://h/o?refresh_token=***&api_key=***&X-Amz-Signature=***",
		// Not credentials: an @ in a path or query, a query without a secret, plain prose.
		"fetch https://h/r@v1?service=git-upload-pack": "fetch https://h/r@v1?service=git-upload-pack",
		"see http://h?q=a@b and http://h#x@y":          "see http://h?q=a@b and http://h#x@y",
		"mail me@example.com about it":                 "mail me@example.com about it",
	} {
		if got := Scrub(in); got != want {
			t.Errorf("Scrub(%q) = %q, want %q", in, got, want)
		}
		if got := Scrub(Scrub(in)); got != want {
			t.Errorf("Scrub twice (%q) = %q, want %q", in, got, want)
		}
	}
}

// sharedClone is a clone with a second worktree, each with its own run's
// journal in the clone's one state file, as runstate keeps them.
func sharedClone(t *testing.T) (main, wt string, open func(string) *runstate.Store) {
	t.Helper()
	r := bare(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("BEADS_ACTOR", "tester")
	a := client(t, r, "A")
	sh(t, a.dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
	wt = filepath.Join(filepath.Dir(a.dir), "wt")
	sh(t, a.dir, "worktree", "add", "-q", wt, "-b", "wt")
	return a.dir, wt, func(dir string) *runstate.Store {
		t.Helper()
		s, err := runstate.Open(dir, runstate.Read)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Close)
		return s
	}
}

// A delete whose lease lost leaves alone another run's hold with a write in
// flight over the sha it leased on (a claim --force that won, not yet
// confirmed): not dropped, not marked delete pending, and its intended write
// not abandoned, since the delete intended none.
func TestLostDeleteKeepsAWriteInFlightOverItsSHA(t *testing.T) {
	dir, wt, open := sharedClone(t)
	sweep := &Lock{Git: Exec{Dir: dir}, Journal: open(dir), Run: "S", Actor: "actor-S"}
	hs := open(wt)
	held := &Lock{Git: Exec{Dir: wt}, Journal: hs, Run: "H", Actor: "actor-H"}

	old, err := held.Acquire(ctx, "x-1")
	if err != nil || old.Outcome != Owned {
		t.Fatalf("acquire: %+v, %v", old, err)
	}
	// The claim --force's push lands; its Confirm has not run yet.
	force := &Lock{Git: Exec{Dir: wt}, Journal: newJournal(), Run: "F", Actor: "actor-F"}
	won, err := force.Replace(ctx, "x-1", old.SHA, StateHeld)
	if err != nil || won.Outcome != Owned {
		t.Fatalf("force: %+v, %v", won, err)
	}
	if err := hs.Intend("x-1", won.SHA); err != nil {
		t.Fatal(err)
	}
	if res, err := sweep.Delete(ctx, "x-1", old.SHA); err != nil || res.Outcome != Lost {
		t.Fatalf("stale delete: %+v, %v", res, err)
	}
	holds := open(dir).Holds()
	if len(holds) != 1 || holds[0].Entry.SHA != old.SHA || holds[0].Entry.Intended != won.SHA || holds[0].Entry.DeletePending {
		t.Fatalf("holds = %+v; want the hold at %s intending %s, not delete pending", holds, old.SHA, won.SHA)
	}
}

// A delete whose lease lost, as another run of the clone replaced the ref
// after the deleter read it (a claim --force where the state directory has
// no per-bead file locks), leaves that run's fresh hold as it was: neither
// dropped nor marked delete pending for sync to delete. The deleter's own
// hold of the sha it leased on goes.
func TestLostDeleteKeepsAnotherRunsFreshHold(t *testing.T) {
	dir, wt, open := sharedClone(t)
	sweep := &Lock{Git: Exec{Dir: dir}, Journal: open(dir), Run: "S", Actor: "actor-S"}
	held := &Lock{Git: Exec{Dir: wt}, Journal: open(wt), Run: "H", Actor: "actor-H"}

	old, err := held.Acquire(ctx, "x-1")
	if err != nil || old.Outcome != Owned {
		t.Fatalf("acquire: %+v, %v", old, err)
	}
	// The sweep read old; the hold's run replaces it before the delete.
	fresh, err := held.Replace(ctx, "x-1", old.SHA, StateHeld)
	if err != nil || fresh.Outcome != Owned {
		t.Fatalf("replace: %+v, %v", fresh, err)
	}
	if res, err := sweep.Delete(ctx, "x-1", old.SHA); err != nil || res.Outcome != Lost {
		t.Fatalf("stale delete: %+v, %v", res, err)
	}
	holds := open(dir).Holds()
	if len(holds) != 1 || holds[0].Entry.SHA != fresh.SHA || holds[0].Entry.DeletePending {
		t.Fatalf("holds = %+v; want the fresh hold at %s, not delete pending", holds, fresh.SHA)
	}

	// A restore whose lease lost the same way keeps the fresh hold too.
	took, err := sweep.Replace(ctx, "x-1", fresh.SHA, StateHeld)
	if err != nil || took.Outcome != Owned {
		t.Fatalf("takeover: %+v, %v", took, err)
	}
	again, err := held.Replace(ctx, "x-1", took.SHA, StateHeld)
	if err != nil || again.Outcome != Owned {
		t.Fatalf("replace: %+v, %v", again, err)
	}
	if res, err := sweep.Restore(ctx, "x-1", fresh.SHA, took.SHA); err != nil || res.Outcome != Lost {
		t.Fatalf("stale restore: %+v, %v", res, err)
	}
	holds = open(dir).Holds()
	if len(holds) != 1 || holds[0].Entry.SHA != again.SHA {
		t.Fatalf("holds = %+v; want the fresh hold at %s", holds, again.SHA)
	}

	// A delete that wins drops the hold at the sha it leased on.
	if res, err := sweep.Delete(ctx, "x-1", again.SHA); err != nil || res.Outcome != Gone {
		t.Fatalf("delete: %+v, %v", res, err)
	}
	if holds = open(dir).Holds(); len(holds) != 0 {
		t.Fatalf("holds = %+v; want none once the ref is deleted", holds)
	}
}
