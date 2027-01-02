package intent_test

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/forge"
	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// These tests use real git against a bare repository and a real state file.
// Only bd is faked, by a small stateful ledger. The live suite covers bd itself.

var bg = context.Background()

type bead struct {
	Status, Assignee string
	Parent           string
	Labels, Comments []string
	Notes            string
	Description      string
	Acceptance       string
	CommentTimes     []time.Time // created_at of Comments[i], when set
	Metadata         json.RawMessage
	Updated          time.Time
	Heartbeat        *time.Time
	Title            string
	Started          *time.Time
	CloseReason      string              // set by close --reason, as bd's close_reason
	Deps             []map[string]string // as bd show lists dependencies
	UnlistedDeps     int                 // dependencies bd show counts but does not list
}

type fakeBD struct {
	mu    sync.Mutex
	actor string
	beads map[string]*bead
	// aliases makes a several-id show answer an id with another bead, as a
	// bd that resolves an alias would.
	aliases map[string]string
	remotes string // `dolt remote list --json`; "" lists none until client points it at the clone's remote
	calls   [][]string
	fail    func(args []string) error
	// failCtx is fail with the call's context, for a bd that a deadline
	// stops.
	failCtx func(ctx context.Context, args []string) error
	onPull  func()
	ready   []byte // bd ready output; nil means two fixed beads
	blocked []byte // `blocked --json`; nil fails it
	prime   string
	diff    []byte // `diff HEAD <ref> --json`; nil fails it
	// federation is `federation status --json`; nil answers one reachable
	// remote, origin, with nothing ahead or behind.
	federation []byte
	// autoCommit is `config get dolt.auto-commit --json`'s value; "" prints
	// nothing.
	autoCommit string
}

func newBD() *fakeBD {
	return &fakeBD{actor: "tester", beads: map[string]*bead{}}
}

func (b *fakeBD) add(id string) *bead {
	n := &bead{Status: "open", Updated: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)}
	b.beads[id] = n
	return n
}

func (b *fakeBD) wrote(id string) bool {
	for _, c := range b.calls {
		if (c[0] == "update" || c[0] == "label" || (c[0] == "comments" && c[1] == "add")) && slices.Contains(c, id) {
			return true
		}
	}
	return false
}

func (b *fakeBD) count(prefix string) int {
	n := 0
	for _, c := range b.calls {
		if strings.HasPrefix(strings.Join(c, " "), prefix) {
			n++
		}
	}
	return n
}

func (b *fakeBD) Run(ctx context.Context, args ...string) ([]byte, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, args)
	if b.failCtx != nil {
		if err := b.failCtx(ctx, args); err != nil {
			return nil, err
		}
	}
	if b.fail != nil {
		if err := b.fail(args); err != nil {
			return nil, err
		}
	}
	switch args[0] {
	case "dolt":
		switch args[1] {
		case "remote":
			if b.remotes == "" {
				return []byte("[]"), nil
			}
			return []byte(b.remotes), nil
		case "pull":
			if b.onPull != nil {
				b.onPull()
			}
		}
		return nil, nil
	case "heartbeat":
		return nil, nil
	case "config":
		if b.autoCommit == "" {
			return nil, nil
		}
		return []byte(`{"key":"dolt.auto-commit","value":"` + b.autoCommit + `"}`), nil
	case "blocked":
		if b.blocked == nil {
			return nil, errors.New("fakeBD: no blocked")
		}
		return b.blocked, nil
	case "federation":
		var rs []struct{ URL string }
		_ = json.Unmarshal([]byte(b.remotes), &rs)
		url := ""
		if len(rs) > 0 {
			url = rs[0].URL
		}
		if b.federation == nil {
			return []byte(`{"peers":[{"URL":"` + url + `","Reachable":true,"ReachError":"","Status":{"LocalAhead":0,"LocalBehind":0,"Peer":"origin"}}],"pendingChanges":0,"schema_version":1}`), nil
		}
		return bytes.ReplaceAll(b.federation, []byte("%URL%"), []byte(url)), nil
	case "diff":
		if b.diff == nil {
			return nil, errors.New("fakeBD: no diff")
		}
		return b.diff, nil
	case "show":
		if ids := slices.DeleteFunc(slices.Clone(args[1:]), func(a string) bool { return strings.HasPrefix(a, "-") }); len(ids) > 1 {
			// Several ids, as bd: the ones that exist, an error if none does.
			out := []map[string]any{}
			for _, id := range ids {
				if alt, ok := b.aliases[id]; ok {
					id = alt
				}
				if n, ok := b.beads[id]; ok {
					i := b.issue(id, n)
					if slices.Contains(args, "--include-comments") {
						cs := []map[string]string{}
						for _, c := range n.Comments {
							cs = append(cs, map[string]string{"text": c})
						}
						i["comments"] = cs
					}
					out = append(out, i)
				}
			}
			if len(out) == 0 {
				return nil, errors.New("no issues found matching the provided IDs")
			}
			return json.Marshal(out)
		}
		n, ok := b.beads[args[1]]
		if !ok {
			return nil, fmt.Errorf("no bead %s", args[1])
		}
		out := b.issue(args[1], n)
		if slices.Contains(args, "--include-comments") && len(n.Comments) > 0 {
			cs := []map[string]string{}
			for _, c := range n.Comments {
				cs = append(cs, map[string]string{"text": c})
			}
			out["comments"] = cs
		} else if len(n.Comments) > 0 {
			out["comments_omitted"] = true
		}
		return json.Marshal([]map[string]any{out})
	case "comments":
		if args[1] == "add" {
			if args[3] == "-f" {
				text, err := os.ReadFile(args[4])
				if err != nil {
					return nil, err
				}
				b.beads[args[2]].Comments = append(b.beads[args[2]].Comments, string(text))
				return []byte(`{"id":"c-1"}`), nil
			}
			b.beads[args[2]].Comments = append(b.beads[args[2]].Comments, args[3])
			return nil, nil
		}
		out := []map[string]string{}
		n := b.beads[args[1]]
		for k, c := range n.Comments {
			m := map[string]string{"text": c}
			if k < len(n.CommentTimes) {
				m["created_at"] = n.CommentTimes[k].Format(time.RFC3339)
			}
			out = append(out, m)
		}
		return json.Marshal(out)
	case "label":
		n := b.beads[args[2]]
		if args[1] == "add" {
			if !slices.Contains(n.Labels, args[3]) {
				n.Labels = append(n.Labels, args[3])
			}
		} else {
			n.Labels = slices.DeleteFunc(n.Labels, func(l string) bool { return l == args[3] })
		}
		return nil, nil
	case "update":
		n := b.beads[args[1]]
		if k := slices.Index(args, "--if-status"); k > 0 && n.Status != args[k+1] {
			// As bd: a mismatch writes nothing and exits 13.
			return nil, fmt.Errorf("status mismatch: %s has status %q, expected %q", args[1], n.Status, args[k+1])
		}
		for i := 2; i < len(args); i++ {
			switch args[i] {
			case "--if-status":
				i++
			case "--metadata":
				raw, err := os.ReadFile(strings.TrimPrefix(args[i+1], "@"))
				if err != nil {
					return nil, err
				}
				n.Metadata = raw
				i++
			case "--claim":
				n.Assignee, n.Status = b.actor, "in_progress"
			case "--assignee":
				n.Assignee = args[i+1]
				i++
			case "--status":
				n.Status = args[i+1]
				i++
			case "--add-label", "--remove-label":
				// bd reads the value as a CSV record, as these do.
				ls, err := csv.NewReader(strings.NewReader(args[i+1])).Read()
				if err != nil {
					return nil, fmt.Errorf("invalid argument %q for %s: %w", args[i+1], args[i], err)
				}
				for _, l := range ls {
					l = strings.TrimSpace(l)
					if args[i] == "--add-label" {
						if !slices.Contains(n.Labels, l) {
							n.Labels = append(n.Labels, l)
						}
					} else {
						n.Labels = slices.DeleteFunc(n.Labels, func(x string) bool { return x == l })
					}
				}
				i++
			}
		}
		if slices.Contains(args, "--json") {
			return json.Marshal([]map[string]any{b.issue(args[1], n)})
		}
		return nil, nil
	case "prime":
		return []byte(b.prime), nil
	case "gate":
		return []byte(`[]`), nil
	case "ready":
		if b.ready != nil {
			return b.ready, nil
		}
		return []byte(`[{"id":"x-1","title":"t","description":"d","acceptance_criteria":"ac","status":"open","priority":2,"issue_type":"task","owner":"o","created_at":"2026-10-01T00:00:00Z","updated_at":"2026-10-01T00:00:00Z"},
			{"id":"x-2","title":"t","description":"d","acceptance_criteria":"ac","status":"open","priority":2,"issue_type":"task","owner":"o","created_at":"2026-10-02T00:00:00Z","updated_at":"2026-10-02T00:00:00Z"}]`), nil
	case "list":
		if slices.Contains(args, "--limit") {
			out := []map[string]any{}
			label := ""
			if k := slices.Index(args, "--label"); k > 0 {
				label = args[k+1]
			}
			for id, n := range b.beads {
				if k := slices.Index(args, "--label-any"); k > 0 { // the default statuses: not closed
					if n.Status != "closed" && slices.ContainsFunc(strings.Split(args[k+1], ","), func(l string) bool { return slices.Contains(n.Labels, l) }) {
						out = append(out, b.issue(id, n))
					}
					continue
				}
				if label != "" { // with --all, as gc lists them: any status
					if slices.Contains(n.Labels, label) {
						out = append(out, b.issue(id, n))
					}
					continue
				}
				if n.Status == "in_progress" {
					out = append(out, b.issue(id, n))
				}
			}
			return json.Marshal(out)
		}
		return []byte(`[]`), nil
	case "close":
		b.beads[args[1]].Status = "closed"
		b.beads[args[1]].CloseReason = ""
		if k := slices.Index(args, "--reason"); k > 0 {
			b.beads[args[1]].CloseReason = args[k+1]
		}
		return nil, nil
	}
	return nil, fmt.Errorf("fakeBD: unhandled %v", args)
}

func (b *fakeBD) issue(id string, n *bead) map[string]any {
	out := map[string]any{"id": id, "status": n.Status, "assignee": n.Assignee, "labels": n.Labels, "comment_count": len(n.Comments),
		"created_at": "2026-10-01T00:00:00Z", "updated_at": n.Updated.Format(time.RFC3339)}
	if n.Parent != "" {
		out["parent"] = n.Parent
	}
	if n.Metadata != nil {
		out["metadata"] = n.Metadata
	}
	if n.Notes != "" {
		out["notes"] = n.Notes
	}
	if n.Description != "" {
		out["description"] = n.Description
	}
	if n.Acceptance != "" {
		out["acceptance_criteria"] = n.Acceptance
	}
	if n.Heartbeat != nil {
		out["heartbeat_at"] = n.Heartbeat.Format(time.RFC3339)
	}
	if n.Title != "" {
		out["title"] = n.Title
	}
	if n.Started != nil {
		out["started_at"] = n.Started.Format(time.RFC3339)
	}
	if n.CloseReason != "" {
		out["close_reason"] = n.CloseReason
	}
	if len(n.Deps)+n.UnlistedDeps > 0 {
		out["dependencies"], out["dependency_count"] = n.Deps, len(n.Deps)+n.UnlistedDeps
	}
	return out
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func bareRemote(t *testing.T) string {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("BEADS_ACTOR", "tester")
	path := filepath.Join(t.TempDir(), "remote.git")
	git(t, filepath.Dir(path), "init", "-q", "--bare", path)
	return path
}

// openStore opens dir's state with a known run id.
func openStore(t *testing.T, dir, run string) *runstate.Store {
	t.Helper()
	w, err := runstate.Open(dir, runstate.Write)
	if err != nil {
		t.Fatal(err)
	}
	machine := "box" // every rig shares one machine unless clientOn names another
	if m := os.Getenv("BOPS_MACHINE"); m != "" {
		machine = m
	}
	w.Run().ID, w.Run().Actor, w.Run().Machine = run, "tester", machine
	if err := w.Save(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	s, err := runstate.Open(dir, runstate.Read)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// flakyGit fails the pushes and remote reads of a side that has gone offline.
type flakyGit struct {
	lock.Exec
	offline    bool
	lsRemote   bool   // ls-remote fails, though the fetch works
	authFail   bool   // remote calls fail as a refused credential (git_auth)
	forge      string // remote calls fail as an HTTP 403 whose remote: line names this reason
	beforePush func()
	afterSeen  func() // runs once, after the first read of refs/bops/seen
	seenFail   bool   // every read of refs/bops/seen fails
	failReads  int    // the next this many ls-remote reads fail as offline
	fetchLock  int    // the next this many fetches fail as a locked local ref
	lockStderr string // fetchLock's stderr, if not a loose ref's lock
	lsRemotes  int    // ls-remote calls made, failed ones included

	// refReads, when non-nil, counts each single claim ref read (the ls-remote
	// of lock.Read), by ref name.
	refReads map[string]int
}

func (g *flakyGit) Run(ctx context.Context, c lock.Cmd) (lock.Output, error) {
	if c.Args[0] == "ls-remote" {
		g.lsRemotes++
		if g.refReads != nil && len(c.Args) > 2 {
			g.refReads[c.Args[len(c.Args)-1]]++
		}
	}
	if c.Args[0] == "push" && g.beforePush != nil {
		hook := g.beforePush
		g.beforePush = nil
		hook()
	}
	if c.Args[0] == "fetch" && g.fetchLock > 0 {
		g.fetchLock--
		if g.lockStderr != "" {
			return lock.Output{Stderr: g.lockStderr}, errors.New("exit status 1")
		}
		return lock.Output{Stderr: "error: cannot lock ref 'refs/bops/seen/x-1': is at 0 but expected 1"}, errors.New("exit status 1")
	}
	if c.Args[0] == "ls-remote" && g.failReads > 0 {
		g.failReads--
		return lock.Output{Stderr: "fatal: unable to access remote"}, errors.New("exit status 128")
	}
	if g.offline && (c.Args[0] == "push" || c.Args[0] == "ls-remote" || c.Args[0] == "fetch") || g.lsRemote && c.Args[0] == "ls-remote" {
		return lock.Output{Stderr: "fatal: unable to access remote"}, errors.New("exit status 128")
	}
	if g.authFail && (c.Args[0] == "push" || c.Args[0] == "ls-remote" || c.Args[0] == "fetch") {
		return lock.Output{Stderr: "fatal: unable to access 'https://example.invalid/r.git/': The requested URL returned error: 403"}, errors.New("exit status 128")
	}
	if g.forge != "" && (c.Args[0] == "push" || c.Args[0] == "ls-remote" || c.Args[0] == "fetch") {
		return lock.Output{Stderr: "remote: " + g.forge + "\nfatal: unable to access 'https://example.invalid/r.git/': The requested URL returned error: 403"}, errors.New("exit status 128")
	}
	if g.seenFail && c.Args[0] == "for-each-ref" && strings.Contains(strings.Join(c.Args, " "), "refs/bops/seen") {
		return lock.Output{Stderr: "fatal: bad object"}, errors.New("exit status 128")
	}
	out, err := g.Exec.Run(ctx, c)
	if c.Args[0] == "for-each-ref" && g.afterSeen != nil && strings.Contains(strings.Join(c.Args, " "), "refs/bops/seen") {
		hook := g.afterSeen
		g.afterSeen = nil
		hook()
	}
	return out, err
}

type rig struct {
	env   *intent.Env
	bd    *fakeBD
	store *runstate.Store
	git   *flakyGit
	dir   string
}

func client(t *testing.T, remote, run string, bd *fakeBD) *rig {
	t.Helper()
	dir := filepath.Join(t.TempDir(), run)
	git(t, filepath.Dir(dir), "clone", "-q", remote, dir)
	if bd.remotes == "" { // the ledger lives beside the lock, as lock.mode ref requires
		bd.remotes = `[{"name":"origin","url":"git+file://` + remote + `"}]`
	}
	return rigAt(t, dir, run, bd)
}

func rigAt(t *testing.T, dir, run string, bd *fakeBD) *rig {
	t.Helper()
	s := openStore(t, dir, run)
	g := &flakyGit{Exec: lock.Exec{Dir: dir}}
	env := &intent.Env{BD: bd, Run: s.Run(), Store: s, Sleep: func(time.Duration) {},
		ClaimSeed: func() uint64 { return 0 }, // claim --next walks next's order
		Lock:      &lock.Lock{Git: g, Journal: s, Run: run, Actor: "tester", Machine: s.Run().Machine}}
	return &rig{env: env, bd: bd, store: s, git: g, dir: dir}
}

func mustClaim(t *testing.T, r *rig, id string) *intent.ClaimOut {
	t.Helper()
	out, err := intent.Claim(bg, r.env, id, false)
	if err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("claim: %+v, %v", out, err)
	}
	return out
}

func liveSHA(t *testing.T, r *rig, id string) string {
	t.Helper()
	sha, _, err := r.env.Lock.Live(bg, id)
	if err != nil {
		t.Fatal(err)
	}
	return sha
}

func takeOver(t *testing.T, r *rig, id string) {
	t.Helper()
	res, err := r.env.Lock.Replace(bg, id, liveSHA(t, r, id), lock.StateHeld)
	if err != nil || res.Outcome != lock.Owned {
		t.Fatalf("takeover: %+v, %v", res, err)
	}
}

func TestClaimWritesRefThenLedger(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1").Labels = []string{"bops:hold"}
	a := client(t, remote, "A", bd)

	out := mustClaim(t, a, "x-1")
	if !out.ReadbackOK || out.LedgerPending || out.Negative() {
		t.Fatalf("%+v", out)
	}
	b := bd.beads["x-1"]
	if b.Assignee != "tester" || b.Status != "in_progress" || !slices.Contains(b.Labels, "run:A") || slices.Contains(b.Labels, "bops:hold") {
		t.Errorf("ledger = %+v", b)
	}
	e, ok := a.store.Entry("x-1")
	if !ok || e.SHA == "" || e.SHA != liveSHA(t, a, "x-1") || e.Phase != runstate.PhaseHeld {
		t.Errorf("journal = %+v, %v", e, ok)
	}
	// Under lock.mode ref the claim pushes nothing: its display rides on
	// this machine's next ledger push.
	first, push := slices.IndexFunc(bd.calls, func(c []string) bool { return c[0] == "update" }), bd.count("dolt push")
	if first < 0 || push != 0 {
		t.Errorf("calls = %v", bd.calls)
	}
}

func TestLoserGetsTheHolderAndWritesNothing(t *testing.T) {
	remote := bareRemote(t)
	bdA, bdB := newBD(), newBD()
	bdA.add("x-1")
	bdB.add("x-1") // B's replica has not seen A's claim
	a, b := client(t, remote, "A", bdA), client(t, remote, "B", bdB)
	mustClaim(t, a, "x-1")

	out, err := intent.Claim(bg, b.env, "x-1", false)
	if err != nil || out.Outcome != intent.OutcomeLost || !out.Negative() {
		t.Fatalf("%+v, %v", out, err)
	}
	if out.Holder == nil || out.Holder.Run != "A" || out.Holder.Actor != "tester" {
		t.Errorf("holder = %+v", out.Holder)
	}
	if bdB.wrote("x-1") {
		t.Errorf("loser wrote to the ledger: %v", bdB.calls)
	}
	if _, ok := b.store.Entry("x-1"); ok {
		t.Error("loser must keep no hold")
	}
}

func TestLostThenNextOffersADifferentBead(t *testing.T) {
	remote := bareRemote(t)
	bdA, bdB := newBD(), newBD()
	bdA.add("x-1")
	bdB.add("x-1")
	bdB.add("x-2")
	a, b := client(t, remote, "A", bdA), client(t, remote, "B", bdB)
	mustClaim(t, a, "x-1")
	if out, err := intent.Claim(bg, b.env, "x-1", false); err != nil || out.Outcome != intent.OutcomeLost {
		t.Fatalf("%+v, %v", out, err)
	}

	next, err := intent.Next(bg, b.env, intent.NextOpts{N: 5, IncludeUnworkable: true})
	if err != nil {
		t.Fatal(err)
	}
	if next.Candidates[0].ID != "x-2" || !next.Candidates[0].Workable {
		t.Fatalf("candidates = %+v", next.Candidates)
	}
	var excluded *intent.Candidate
	for i := range next.Candidates {
		if next.Candidates[i].ID == "x-1" {
			excluded = &next.Candidates[i]
		}
	}
	if excluded == nil || excluded.Workable || !strings.Contains(strings.Join(excluded.WhyNot, ";"), "W14") {
		t.Errorf("x-1 = %+v", excluded)
	}
}

func TestRepeatClaimIsHeld(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	writes := len(bd.calls)

	out, err := intent.Claim(bg, a.env, "x-1", false)
	if err != nil || out.Outcome != intent.OutcomeHeld || out.Negative() {
		t.Fatalf("%+v, %v", out, err)
	}
	if bd.wrote("x-1") && bd.count("update x-1 --claim") != 1 {
		t.Errorf("repeat claim wrote: %v", bd.calls[writes:])
	}
}

// A crash after the push leaves an intent whose ref really is this run's.
func TestRepeatClaimAdoptsAPushThatLanded(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	other := &lock.Lock{Git: a.git, Journal: newMemJournal(), Run: "A", Actor: "tester"}
	res, err := other.Acquire(bg, "x-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.store.Intend("x-1", res.SHA); err != nil {
		t.Fatal(err)
	}

	out, err := intent.Claim(bg, a.env, "x-1", false)
	if err != nil || out.Outcome != intent.OutcomeHeld || !out.LedgerPending {
		t.Fatalf("%+v, %v", out, err)
	}
	if syncOut, err := intent.Sync(bg, a.env, false); err != nil || len(syncOut.LostClaims) != 0 {
		t.Fatalf("%+v, %v", syncOut, err)
	}
	if b := bd.beads["x-1"]; b.Assignee != "tester" || len(b.Comments) != 1 {
		t.Errorf("sync should finish the ledger writes: %+v", b)
	}
}

// Two commands in one worktree can race. The loser's own run holds the bead.
func TestLosingToThisRunIsHeld(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	other := &lock.Lock{Git: a.git, Journal: newMemJournal(), Run: "A", Actor: "tester"}
	if _, err := other.Acquire(bg, "x-1"); err != nil {
		t.Fatal(err)
	}
	out, err := intent.Claim(bg, a.env, "x-1", false)
	if err != nil || out.Outcome != intent.OutcomeHeld || out.Negative() {
		t.Fatalf("%+v, %v", out, err)
	}
	if bd.wrote("x-1") {
		t.Errorf("no second set of ledger writes: %v", bd.calls)
	}
}

// A note moves the claim's age forward, so working steadily is not stale.
func TestNotingKeepsAClaimFromGoingStale(t *testing.T) {
	a, b, _, _ := pair(t, "x-1")
	start := time.Now().UTC().Add(-150 * time.Minute)
	a.env.Lock.Now = func() time.Time { return start }
	mustClaim(t, a, "x-1")
	a.env.Lock.Now = func() time.Time { return start.Add(90 * time.Minute) }
	if out, err := intent.Note(bg, a.env, "x-1", "w\n\nNEXT: x"); err != nil || out.Outcome != intent.OutcomeNoted {
		t.Fatal(out, err)
	}
	out, err := intent.Claim(bg, b.env, "x-1", true)
	if err != nil || out.Outcome != intent.OutcomeRefused {
		t.Fatalf("a run that noted an hour ago must not be stale: %+v, %v", out, err)
	}
}

func TestPreconditionsRefuseBeforeAnyRef(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("assigned").Assignee = "someone"
	bd.add("labelled").Labels = []string{"run:OLD"}
	bd.add("closed").Status = "closed"
	a := client(t, remote, "A", bd)
	for _, id := range []string{"assigned", "labelled", "closed"} {
		out, err := intent.Claim(bg, a.env, id, false)
		if err != nil || out.Outcome != intent.OutcomeRefused || out.Reason == "" || !out.Negative() {
			t.Fatalf("%s: %+v, %v", id, out, err)
		}
		if liveSHA(t, a, id) != "" {
			t.Errorf("%s: no ref may exist", id)
		}
	}
	if out, _ := intent.Claim(bg, a.env, "assigned", false); !strings.Contains(out.Reason, "claim --force") {
		t.Errorf("reason should name the recovery: %q", out.Reason)
	}
}

// A claim's refusal names the ledger assignee or ref holder, which anyone
// with write access sets, in a form no shell acts on.
func TestClaimRefusalsEscapeShellHolder(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1").Assignee = "a;$(id)"
	n := bd.add("x-2")
	n.Assignee, n.Labels, n.Updated = "b|c", []string{"run:OLD"}, time.Now()
	bd.add("x-3")
	a := client(t, remote, "A", bd)
	other := &lock.Lock{Git: a.git, Journal: newMemJournal(), Run: "R;x", Actor: "d`id`"}
	if _, err := other.Acquire(bg, "x-3"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id    string
		force bool
		want  string
	}{
		{"x-1", false, `assigned to invalid-actor:a\x3b\x24\x28id\x29;`},
		{"x-2", true, `assigned to invalid-actor:b\x7cc with recent activity`},
		{"x-3", true, `held by invalid-actor:d\x60id\x60 and not stale`},
	} {
		out, err := intent.Claim(bg, a.env, tc.id, tc.force)
		if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Reason, tc.want) || strings.ContainsAny(out.Reason, "$`|") {
			t.Errorf("%s: reason %q, want %s (%v) %+v", tc.id, out.Reason, tc.want, err, out)
		}
	}
}

// A blocking label refuses a plain claim before any ref, as the repo asks;
// --force, a person's takeover of a stale claim, does not read it (bops-yja).
func TestClaimRefusesABlockingLabel(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1").Labels = []string{"frozen"}
	a := client(t, remote, "A", bd)
	a.env.BlockingLabels = []string{"frozen"}
	out, err := intent.Claim(bg, a.env, "x-1", false)
	if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Reason, "frozen") || !out.Negative() {
		t.Fatalf("%+v, %v", out, err)
	}
	if liveSHA(t, a, "x-1") != "" || bd.wrote("x-1") {
		t.Errorf("a refused claim wrote a ref or the ledger: %v", bd.calls)
	}
	a.env.BlockingLabels = nil
	mustClaim(t, a, "x-1")
}

// A label added on another machine shows up only after the claim's pull, so
// the claim gives its new ref back and says why.
func TestClaimGivesBackABeadLabelledDuringThePull(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	n := bd.add("x-1")
	bd.onPull = func() { n.Labels = append(n.Labels, "frozen") }
	a := client(t, remote, "A", bd)
	a.env.BlockingLabels = []string{"frozen"}
	out, err := intent.Claim(bg, a.env, "x-1", false)
	if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Reason, "frozen") {
		t.Fatalf("%+v, %v", out, err)
	}
	if liveSHA(t, a, "x-1") != "" || bd.wrote("x-1") {
		t.Errorf("the ref must be given back with no ledger write: %v", bd.calls)
	}
}

// A bead labelled after this run claimed it still answers held to a repeat
// claim: the label keeps new work out, not work in flight (bops-yja).
func TestRepeatClaimOfALabelledBeadIsHeld(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	n := bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	n.Labels = append(n.Labels, "frozen")
	a.env.BlockingLabels = []string{"frozen"}
	out, err := intent.Claim(bg, a.env, "x-1", false)
	if err != nil || out.Outcome != intent.OutcomeHeld || liveSHA(t, a, "x-1") == "" {
		t.Fatalf("%+v, %v", out, err)
	}
}

// claim --force is a person's takeover of a stale claim: it does not read
// blocking_labels, so a frozen bead's abandoned claim can still be recovered.
func TestForceIgnoresBlockingLabels(t *testing.T) {
	a, b, _, bdB := pair(t, "x-1")
	mustClaim(t, a, "x-1")
	n := bdB.beads["x-1"]
	n.Assignee, n.Status, n.Labels = "old", "in_progress", []string{"run:A", "frozen"}
	later(b, 3*time.Hour)
	b.env.BlockingLabels = []string{"frozen"}
	mustForce(t, b, "x-1")
}

// A shared ledger can show the winner's assignee before the ref is consulted.
func TestAssignedBeadReportsWhatTheRefSays(t *testing.T) {
	t.Run("another run holds it", func(t *testing.T) {
		a, b, _, bdB := pair(t, "x-1")
		mustClaim(t, a, "x-1")
		bdB.beads["x-1"].Assignee = "tester"
		out, err := intent.Claim(bg, b.env, "x-1", false)
		if err != nil || out.Outcome != intent.OutcomeLost || out.Holder == nil || out.Holder.Run != "A" {
			t.Fatalf("%+v, %v", out, err)
		}
	})
	t.Run("this run holds it", func(t *testing.T) {
		remote, bd := bareRemote(t), newBD()
		bd.add("x-1").Assignee = "tester"
		a := client(t, remote, "A", bd)
		other := &lock.Lock{Git: a.git, Journal: newMemJournal(), Run: "A", Actor: "tester"}
		if _, err := other.Acquire(bg, "x-1"); err != nil {
			t.Fatal(err)
		}
		out, err := intent.Claim(bg, a.env, "x-1", false)
		if err != nil || out.Outcome != intent.OutcomeHeld {
			t.Fatalf("%+v, %v", out, err)
		}
	})
	t.Run("a landing ref stays refused", func(t *testing.T) {
		a, _ := landed(t)
		out, err := intent.Claim(bg, a.env, "x-1", false)
		if err != nil || out.Outcome != intent.OutcomeRefused {
			t.Fatalf("%+v, %v", out, err)
		}
	})
}

func TestPullShowingTheBeadTakenGivesTheRefBack(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	n := bd.add("x-1")
	bd.onPull = func() { n.Assignee = "raw-bd-user" }
	a := client(t, remote, "A", bd)

	out, err := intent.Claim(bg, a.env, "x-1", false)
	if err != nil || out.Outcome != intent.OutcomeRefused {
		t.Fatalf("%+v, %v", out, err)
	}
	if liveSHA(t, a, "x-1") != "" {
		t.Error("ref should be deleted")
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold should be gone")
	}
	if bd.wrote("x-1") {
		t.Errorf("no ledger write expected: %v", bd.calls)
	}
}

func TestLedgerFailureStillClaimsAndSyncRepairsWithoutDuplicates(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	broken := true
	bd.fail = func(args []string) error {
		if broken && args[0] == "comments" && len(args) > 1 && args[1] == "add" {
			return errors.New("bd comments add: boom")
		}
		return nil
	}
	out, err := intent.Claim(bg, a.env, "x-1", false)
	if err != nil || out.Outcome != intent.OutcomeClaimed || !out.LedgerPending || out.Negative() {
		t.Fatalf("%+v, %v", out, err)
	}
	if e, _ := a.store.Entry("x-1"); !e.LedgerPending {
		t.Errorf("journal = %+v", e)
	}
	broken = false
	for range 2 {
		if _, err := intent.Sync(bg, a.env, false); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(bd.beads["x-1"].Comments); n != 1 {
		t.Errorf("comments = %d, want 1", n)
	}
	if bd.count("update x-1 --claim") != 1 {
		t.Errorf("claim repeated: %v", bd.calls)
	}
	reopened := openStore(t, a.dir, "A")
	if e, _ := reopened.Entry("x-1"); e.LedgerPending {
		t.Errorf("ledger_pending should clear: %+v", e)
	}
}

// Under lock.mode ref a claim pushes nothing, so a push that always fails
// neither makes it ledger_pending nor fails it, and the sync that later
// publishes it adds no second comment.
func TestAFailingPushDoesNotMakeAClaimPending(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	broken := true
	bd.fail = func(args []string) error {
		if broken && strings.Join(args, " ") == "dolt push" {
			return errors.New("non-fast-forward")
		}
		return nil
	}
	out, err := intent.Claim(bg, a.env, "x-1", false)
	if err != nil || out.Outcome != intent.OutcomeClaimed || out.LedgerPending || !out.ReadbackOK || out.Negative() {
		t.Fatalf("%+v, %v", out, err)
	}
	if bd.count("dolt push") != 0 || bd.count("dolt commit") != 0 {
		t.Errorf("claim pushed: %v", bd.calls)
	}
	if e, _ := a.store.Entry("x-1"); e.LedgerPending {
		t.Errorf("journal = %+v, want no ledger_pending", e)
	}
	if evs := claimLedgerOutcomes(t, a); !slices.Equal(evs, []string{"written"}) {
		t.Errorf("claim ledger events = %v, want [written]", evs)
	}
	if out, err := intent.Sync(bg, a.env, false); err == nil || out.Pushed {
		t.Errorf("sync with a failing push: %+v, %v", out, err)
	}
	broken = false
	if out, err := intent.Sync(bg, a.env, false); err != nil || !out.Pushed {
		t.Fatalf("sync: %+v, %v", out, err)
	}
	if n := len(bd.beads["x-1"].Comments); n != 1 {
		t.Errorf("comments = %v", bd.beads["x-1"].Comments)
	}
}

// A claim whose local display does not complete is still ledger_pending.
func TestAClaimWhoseLocalWriteFailsIsPending(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	bd.fail = func(args []string) error {
		if args[0] == "comments" && args[1] == "add" {
			return errors.New("database is locked")
		}
		return nil
	}
	out := mustClaim(t, a, "x-1")
	if out.Outcome != intent.OutcomeClaimed || !out.LedgerPending {
		t.Fatalf("%+v", out)
	}
	if evs := claimLedgerOutcomes(t, a); !slices.Equal(evs, []string{"pending"}) {
		t.Errorf("claim ledger events = %v, want [pending]", evs)
	}
}

// claimLedgerOutcomes is the outcome of every claim ledger line in a's
// events.jsonl.
func claimLedgerOutcomes(t *testing.T, _ *rig) []string {
	t.Helper()
	var out []string
	for _, ev := range allEvents(t) {
		if ev.Command == "claim" && ev.Step == "ledger" {
			out = append(out, ev.Outcome)
		}
	}
	return out
}

func TestPushIsRetriedAfterAPull(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	rejectPushes(bd, 3)
	bd.calls = nil
	out, err := intent.Release(bg, a.env, "x-1", "scope")
	if err != nil || out.LedgerPending || bd.count("dolt push") != 4 || bd.count("dolt pull") < 3 {
		t.Errorf("%+v, %v, pushes=%d", out, err, bd.count("dolt push"))
	}
}

func TestPushGivesUpAfterFiveTries(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	rejectPushes(bd, 100)
	bd.calls = nil
	out, err := intent.Release(bg, a.env, "x-1", "scope")
	if err != nil || !out.LedgerPending || bd.count("dolt push") != 5 {
		t.Errorf("%+v, %v, pushes=%d", out, err, bd.count("dolt push"))
	}
}

// committedBeforeEachPush says whether every `bd dolt push` came straight
// after a `bd dolt commit`, so a working set an auto-merged pull left behind
// is in the commit the push publishes.
func committedBeforeEachPush(t *testing.T, bd *fakeBD) {
	t.Helper()
	pushes := 0
	for i, c := range bd.calls {
		if strings.Join(c, " ") != "dolt push" {
			continue
		}
		pushes++
		if i == 0 || strings.Join(bd.calls[i-1], " ") != "dolt commit" {
			t.Errorf("push %d (call %d) not preceded by bd dolt commit: %v", pushes, i, bd.calls[max(0, i-3):i+1])
		}
	}
	if pushes == 0 {
		t.Error("no push to check")
	}
}

// Every push try commits first, the retries after a pull included, and on
// every command that publishes the ledger.
func TestEveryPushTryCommitsFirst(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	if out := mustClaim(t, a, "x-1"); out.LedgerPending {
		t.Fatalf("%+v", out)
	}
	rejectPushes(bd, 3)
	bd.calls = nil
	if out, err := intent.Sync(bg, a.env, false); err != nil || !out.Pushed {
		t.Fatalf("sync: %+v, %v", out, err)
	}
	if bd.count("dolt push") != 4 || bd.count("dolt commit") != 4 {
		t.Errorf("pushes=%d commits=%d, want 4 each", bd.count("dolt push"), bd.count("dolt commit"))
	}
	committedBeforeEachPush(t, bd)

	bd.calls = nil
	if out, err := intent.Release(bg, a.env, "x-1", "scope"); err != nil || out.LedgerPending {
		t.Fatalf("release: %+v, %v", out, err)
	}
	committedBeforeEachPush(t, bd)
}

// A commit that fails is reported, and that try pushes nothing: pushing then
// could publish a merge without the rows its pull left uncommitted.
func TestAFailedCommitIsReportedAndNothingIsPushed(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	bd.calls = nil
	bd.fail = func(args []string) error {
		if strings.Join(args, " ") == "dolt commit" {
			return errors.New("bd dolt commit: exit status 1: Error: failed to open database")
		}
		return nil
	}
	out, err := intent.Sync(bg, a.env, false)
	if err == nil || out.Pushed || !strings.Contains(err.Error(), "commit") || !strings.Contains(err.Error(), "failed to open database") {
		t.Errorf("a failed commit must be reported: %+v, %v", out, err)
	}
	if bd.count("dolt push") != 0 || bd.count("dolt commit") != 5 || bd.count("dolt pull") != 1 {
		t.Errorf("pushes=%d commits=%d pulls=%d, want 0, 5 and 1 (sync's own)", bd.count("dolt push"), bd.count("dolt commit"), bd.count("dolt pull"))
	}

	// One failed commit costs one try; the next try commits and pushes.
	bd.calls = nil
	failed := false
	bd.fail = func(args []string) error {
		if strings.Join(args, " ") == "dolt commit" && !failed {
			failed = true
			return errors.New("bd dolt commit: exit status 1")
		}
		return nil
	}
	if out, err := intent.Sync(bg, a.env, false); err != nil || !out.Pushed {
		t.Errorf("%+v, %v", out, err)
	}
	if bd.count("dolt push") != 1 || bd.count("dolt commit") != 2 {
		t.Errorf("pushes=%d commits=%d, want 1 and 2", bd.count("dolt push"), bd.count("dolt commit"))
	}
	committedBeforeEachPush(t, bd)

	// A failed commit pushed nothing, so the retry commits again without a
	// pull, which a dirty working set could refuse.
	bd.calls = nil
	failed = false
	bd.fail = func(args []string) error {
		switch strings.Join(args, " ") {
		case "dolt commit":
			if !failed {
				failed = true
				return errors.New("bd dolt commit: exit status 1: commit refused")
			}
		case "dolt pull":
			if failed {
				return errors.New("bd dolt pull: exit status 1: uncommitted changes")
			}
		}
		return nil
	}
	if out, err := intent.Sync(bg, a.env, false); err != nil || !out.Pushed {
		t.Errorf("the commit must be retried without a pull: %+v, %v", out, err)
	}
	if bd.count("dolt pull") != 1 || bd.count("dolt commit") != 2 || bd.count("dolt push") != 1 {
		t.Errorf("pulls=%d commits=%d pushes=%d, want 1 (sync's own), 2 and 1", bd.count("dolt pull"), bd.count("dolt commit"), bd.count("dolt push"))
	}

	// A rejected push still pulls before the next try's commit.
	bd.calls = nil
	rejectPushes(bd, 1)
	if out, err := intent.Sync(bg, a.env, false); err != nil || !out.Pushed {
		t.Errorf("%+v, %v", out, err)
	}
	if bd.count("dolt pull") != 2 || bd.count("dolt push") != 2 {
		t.Errorf("pulls=%d pushes=%d, want 2 each", bd.count("dolt pull"), bd.count("dolt push"))
	}

	// A commit that failed once and then went through is not blamed for a
	// later push failure.
	bd.calls = nil
	bd.fail = func(args []string) error {
		switch strings.Join(args, " ") {
		case "dolt commit":
			if bd.count("dolt commit") == 1 {
				return errors.New("bd dolt commit: exit status 1: commit refused")
			}
		case "dolt push":
			return errors.New("bd dolt push: exit status 1: remote unreachable")
		}
		return nil
	}
	_, err = intent.Sync(bg, a.env, false)
	if err == nil || strings.Contains(err.Error(), "commit refused") || !strings.Contains(err.Error(), "remote unreachable") {
		t.Errorf("want the push's error alone: %v", err)
	}
}

// A pull that fails once the command's context is done ends the push tries
// there, as a failed push or commit does.
func TestPushTriesStopWhenAPullFailsAfterTheDeadline(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	bd.calls = nil
	bd.fail = func(args []string) error {
		switch strings.Join(args, " ") {
		case "dolt push":
			return errors.New("non-fast-forward")
		case "dolt pull":
			if bd.count("dolt push") > 0 {
				cancel()
				return context.Canceled
			}
		}
		return nil
	}
	if _, err := intent.Sync(ctx, a.env, false); err == nil {
		t.Fatal("want an error")
	}
	if n := bd.count("dolt pull"); n != 2 { // sync's own, then one retry's
		t.Errorf("pulls = %d, want 2", n)
	}
}

// A retry after a pull that failed without a merge conflict commits before
// it pulls again, so a bd whose pull refuses a dirty working set (bd 1.3.4's
// commits it itself) still reaches its push.
func TestARetryAfterAFailedPullCommitsBeforeItPulls(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	bd.calls = nil
	// Another process writes after this try's commit, and its push is
	// rejected; this bd's pull then refuses until a commit clears the rows.
	dirty, rejected := false, false
	bd.fail = func(args []string) error {
		switch strings.Join(args, " ") {
		case "dolt push":
			if !rejected {
				rejected, dirty = true, true
				return errors.New("non-fast-forward")
			}
		case "dolt pull":
			if dirty {
				return errors.New("bd dolt pull: exit status 1: cannot merge with uncommitted changes")
			}
		case "dolt commit":
			dirty = false
		}
		return nil
	}
	if out, err := intent.Sync(bg, a.env, false); err != nil || !out.Pushed {
		t.Fatalf("the retry must commit and then pull: %+v, %v", out, err)
	}
	pulls := 0
	for i, c := range bd.calls {
		if strings.Join(c, " ") != "dolt pull" {
			continue
		}
		if pulls++; pulls < 3 { // sync's own, then the retry's that failed
			continue
		}
		if strings.Join(bd.calls[i-1], " ") != "dolt commit" {
			t.Errorf("pull %d (call %d) after a failed pull not preceded by bd dolt commit: %v", pulls, i, bd.calls[max(0, i-3):i+1])
		}
	}
	if pulls != 3 || bd.count("dolt push") != 2 {
		t.Errorf("pulls=%d pushes=%d, want 3 and 2: %v", pulls, bd.count("dolt push"), bd.calls)
	}
	committedBeforeEachPush(t, bd)

	// A clean working set's commit ("Nothing to commit.", exit 0) costs
	// nothing: a pull that fails for another reason is just retried.
	bd.calls = nil
	n := 0
	bd.fail = func(args []string) error {
		switch strings.Join(args, " ") {
		case "dolt push":
			if bd.count("dolt push") == 1 {
				return errors.New("non-fast-forward")
			}
		case "dolt pull":
			if n++; n == 2 { // the first retry's pull
				return errors.New("bd dolt pull: exit status 1: remote unreachable")
			}
		}
		return nil
	}
	if out, err := intent.Sync(bg, a.env, false); err != nil || !out.Pushed {
		t.Fatalf("%+v, %v", out, err)
	}
	want := "dolt pull|dolt commit|dolt push|dolt pull|dolt commit|dolt pull|dolt commit|dolt push"
	var got []string
	for _, c := range bd.calls {
		if c[0] == "dolt" && (c[1] == "pull" || c[1] == "commit" || c[1] == "push") {
			got = append(got, strings.Join(c, " "))
		}
	}
	if strings.Join(got, "|") != want {
		t.Errorf("calls = %q, want %q", got, want)
	}

	// A commit before the pull that fails is that try's error, and the next
	// try commits before its pull again; a failed pull is not blamed later.
	bd.calls = nil
	n = 0
	bd.fail = func(args []string) error {
		switch strings.Join(args, " ") {
		case "dolt push":
			if bd.count("dolt push") == 1 {
				return errors.New("non-fast-forward")
			}
		case "dolt pull":
			if n++; n == 2 {
				return errors.New("bd dolt pull: exit status 1: remote unreachable")
			}
		case "dolt commit":
			if bd.count("dolt commit") == 2 {
				return errors.New("bd dolt commit: exit status 1: commit refused")
			}
		}
		return nil
	}
	if out, err := intent.Sync(bg, a.env, false); err != nil || !out.Pushed {
		t.Fatalf("%+v, %v", out, err)
	}
	got = nil
	for _, c := range bd.calls {
		if c[0] == "dolt" && (c[1] == "pull" || c[1] == "commit" || c[1] == "push") {
			got = append(got, strings.Join(c, " "))
		}
	}
	want = "dolt pull|dolt commit|dolt push|dolt pull|dolt commit|dolt commit|dolt pull|dolt commit|dolt push"
	if strings.Join(got, "|") != want {
		t.Errorf("calls = %q, want %q", got, want)
	}

	// Every try fails its commit before the pull: the error says so.
	bd.calls = nil
	n = 0
	bd.fail = func(args []string) error {
		switch strings.Join(args, " ") {
		case "dolt push":
			return errors.New("non-fast-forward")
		case "dolt pull":
			if n++; n == 2 {
				return errors.New("bd dolt pull: exit status 1: remote unreachable")
			}
		case "dolt commit":
			if bd.count("dolt commit") > 1 {
				return errors.New("bd dolt commit: exit status 1: commit refused")
			}
		}
		return nil
	}
	_, err := intent.Sync(bg, a.env, false)
	if err == nil || !strings.Contains(err.Error(), "before pulling") || !strings.Contains(err.Error(), "commit refused") ||
		!strings.Contains(err.Error(), "remote unreachable") {
		t.Errorf("want the pre-pull commit's error and the pull failure before it: %v", err)
	}
}

// A commit before a pull that fails once the command's context is done ends
// the push tries there, without another pull.
func TestACommitBeforeAPullStopsAfterTheDeadline(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	bd.calls = nil
	n := 0
	bd.fail = func(args []string) error {
		switch strings.Join(args, " ") {
		case "dolt push":
			return errors.New("non-fast-forward")
		case "dolt pull":
			if n++; n == 2 { // the first retry's pull
				return errors.New("bd dolt pull: exit status 1: remote unreachable")
			}
		case "dolt commit":
			if bd.count("dolt commit") == 2 {
				cancel()
				return context.Canceled
			}
		}
		return nil
	}
	if _, err := intent.Sync(ctx, a.env, false); err == nil {
		t.Fatal("want an error")
	}
	if bd.count("dolt pull") != 2 || bd.count("dolt commit") != 2 { // sync's own pull, then one retry's
		t.Errorf("pulls=%d commits=%d, want 2 each: %v", bd.count("dolt pull"), bd.count("dolt commit"), bd.calls)
	}
}

// rejectPushes makes bd's dolt push fail non-fast-forward the first n times,
// as it does when another machine published between this one's pull and push.
func rejectPushes(bd *fakeBD, n int) {
	bd.fail = func(args []string) error {
		if strings.Join(args, " ") == "dolt push" && n > 0 {
			n--
			return errors.New("non-fast-forward")
		}
		return nil
	}
}

// Land and sync publish through pushLedger, so another machine's push between
// their pull and push costs a pull and a retry, not the command (bops-bze).
func TestLandAndSyncRetryARejectedPushAfterAPull(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rejected int
		pushes   int
		ok       bool
	}{
		{"accepted on a retry", 3, 4, true},
		{"gives up after five tries", 5, 5, false},
	} {
		t.Run("land "+tc.name, func(t *testing.T) {
			remote, bd := bareRemote(t), newBD()
			bd.add("x-1")
			a := client(t, remote, "A", bd)
			mustClaim(t, a, "x-1")
			rejectPushes(bd, tc.rejected)
			pushes, pulls := bd.count("dolt push"), bd.count("dolt pull")
			out, err := intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: prRef, SHA: prSHA})
			if got := bd.count("dolt push") - pushes; got != tc.pushes {
				t.Errorf("pushes = %d, want %d", got, tc.pushes)
			}
			if got := bd.count("dolt pull") - pulls; got < tc.pushes-1 {
				t.Errorf("pulls between pushes = %d, want at least %d", got, tc.pushes-1)
			}
			if tc.ok && (err != nil || out.Outcome != intent.OutcomeLanded) {
				t.Errorf("%+v, %v", out, err)
			}
			if !tc.ok && (err == nil || !strings.Contains(err.Error(), "non-fast-forward")) {
				t.Errorf("the last push error must be reported: %v", err)
			}
		})
		t.Run("sync "+tc.name, func(t *testing.T) {
			remote, bd := bareRemote(t), newBD()
			bd.add("x-1")
			a := client(t, remote, "A", bd)
			mustClaim(t, a, "x-1")
			rejectPushes(bd, tc.rejected)
			pushes := bd.count("dolt push")
			out, err := intent.Sync(bg, a.env, false)
			if got := bd.count("dolt push") - pushes; got != tc.pushes {
				t.Errorf("pushes = %d, want %d", got, tc.pushes)
			}
			if tc.ok && (err != nil || !out.Pushed) {
				t.Errorf("%+v, %v", out, err)
			}
			if !tc.ok && (err == nil || out.Pushed) {
				t.Errorf("a push that never went through must be reported: %+v, %v", out, err)
			}
		})
	}
}

func TestOfflineClaimIsUnreachableWithNoLedgerWrite(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	a.git.offline = true
	out, err := intent.Claim(bg, a.env, "x-1", false)
	if lock.CodeOf(err) != lock.CodeUnreachable || out.Outcome != intent.OutcomeUnreachable || out.Retry == "" || out.SideEffects == "" {
		t.Fatalf("%+v, %v", out, err)
	}
	if out.RetryAfter != 0 || strings.Contains(out.Retry, "retry_after") {
		t.Errorf("a remote that named no wait gets the fixed retry: %+v", out)
	}
	if bd.wrote("x-1") {
		t.Errorf("no ledger write expected: %v", bd.calls)
	}
}

// A named rate limit's retry advice differs from a plain unreachable's: it
// carries the forge's wait in retry_after and points retry at it, where an
// unreachable remote that named none keeps the fixed 30 seconds.
func TestClaimRateLimitRetryAdviceDiffersFromPlainUnreachable(t *testing.T) {
	claim := func(setup func(*flakyGit)) *intent.ClaimOut {
		remote, bd := bareRemote(t), newBD()
		bd.add("x-1")
		a := client(t, remote, "A", bd)
		setup(a.git)
		out, err := intent.Claim(bg, a.env, "x-1", false)
		if lock.CodeOf(err) != lock.CodeUnreachable || out == nil || out.Outcome != intent.OutcomeUnreachable {
			t.Fatalf("%+v, %v", out, err)
		}
		return out
	}
	plain := claim(func(g *flakyGit) { g.offline = true })
	limited := claim(func(g *flakyGit) {
		g.forge = "You have exceeded a secondary rate limit. Please wait a few minutes before you try again."
	})
	if plain.RetryAfter != 0 || limited.RetryAfter != 60 || plain.Retry == limited.Retry {
		t.Fatalf("plain %+v\nrate-limited %+v", plain, limited)
	}
	// Agents read the JSON key, which is omitted when the remote named no wait.
	for _, tc := range []struct {
		out  *intent.ClaimOut
		want any
	}{{limited, float64(60)}, {plain, nil}} {
		b, err := json.Marshal(tc.out)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil || m["retry_after"] != tc.want {
			t.Errorf("retry_after in %s, want %v", b, tc.want)
		}
	}
}

// A forge refusing for a reason that lasts until a person acts (an archived
// or disabled repository, an IP allow list) gives no retry advice and a code
// to stop on; a rate limit or maintenance window is still retried, and a rate
// limit names the wait (retry_after) its retry advice points to.
func TestClaimForgeRefusalRetriesOnlyWhatPasses(t *testing.T) {
	for _, tc := range []struct {
		reason, code, outcome string
		retry                 bool
		retryAfter            int
	}{
		{"This repository was archived so it is read-only.", lock.CodeForgeRefused, intent.OutcomeError, false, 0},
		{"Repository 'o/r' is disabled. Please ask the owner to check their account.", lock.CodeForgeRefused, intent.OutcomeError, false, 0},
		{"The repository owner has an IP allow list enabled, and 203.0.113.7 is not permitted to access this repository.", lock.CodeForgeRefused, intent.OutcomeError, false, 0},
		{"You have exceeded a secondary rate limit. Please wait a few minutes before you try again.", lock.CodeUnreachable, intent.OutcomeUnreachable, true, 60},
		{"API rate limit exceeded for 203.0.113.7.", lock.CodeUnreachable, intent.OutcomeUnreachable, true, 60},
		{"Git push is not allowed because this GitLab instance is currently in (read-only) maintenance mode.", lock.CodeUnreachable, intent.OutcomeUnreachable, true, 0},
		{"The repository is temporarily read-only. Please try again later.", lock.CodeUnreachable, intent.OutcomeUnreachable, true, 0},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			remote, bd := bareRemote(t), newBD()
			bd.add("x-1")
			a := client(t, remote, "A", bd)
			a.git.forge = tc.reason
			out, err := intent.Claim(bg, a.env, "x-1", false)
			if lock.CodeOf(err) != tc.code || out.Outcome != tc.outcome || (out.Retry != "") != tc.retry || out.SideEffects == "" {
				t.Fatalf("%+v, %v", out, err)
			}
			if out.RetryAfter != tc.retryAfter || strings.Contains(out.Retry, "retry_after") != (tc.retryAfter > 0) {
				t.Errorf("retry_after %d, retry %q; want retry_after %d", out.RetryAfter, out.Retry, tc.retryAfter)
			}
			if bd.wrote("x-1") {
				t.Errorf("no ledger write expected: %v", bd.calls)
			}
		})
	}
}

// A release that meets a lasting forge refusal answers error, not
// unreachable, so nothing retries it.
func TestReleaseForgeRefusalIsAnError(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	a.git.forge = "This repository was archived so it is read-only."
	out, err := intent.Release(bg, a.env, "x-1", "scope")
	if lock.CodeOf(err) != lock.CodeForgeRefused || out == nil || out.Outcome != intent.OutcomeError {
		t.Fatalf("%+v, %v", out, err)
	}
}

func TestRemoteCheck(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)

	bd.remotes = `[{"name":"origin","url":"git+https://github.com/other/repo.git"}]`
	if _, err := intent.Claim(bg, a.env, "x-1", false); lock.CodeOf(err) != lock.CodeRemoteMismatch {
		t.Fatalf("err = %v", err)
	}
	if liveSHA(t, a, "x-1") != "" {
		t.Error("no ref may be written to the wrong remote")
	}
	bd.remotes = `[{"name":"origin","url":"git+file://` + remote + `"}]`
	mustClaim(t, a, "x-1")

	bd.add("x-2")
	git(t, a.dir, "remote", "remove", "origin")
	if _, err := intent.Claim(bg, a.env, "x-2", false); lock.CodeOf(err) != lock.CodeNoOrigin {
		t.Fatalf("err = %v", err)
	}
}

// A lock remote with several push URLs is refused by every claim before it
// pushes: one push would go to each URL in turn and the claim would read only
// the first's answer (bops-azhj). Removing the extra URL lets the claim run.
func TestClaimRefusesSeveralPushURLs(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	n := bd.add("x-2")
	n.Status, n.Labels = "in_progress", []string{"bops:landing"}
	a := client(t, remote, "A", bd)
	other := bareRemote(t)
	git(t, a.dir, "config", "--add", "remote.origin.pushurl", remote)
	git(t, a.dir, "config", "--add", "remote.origin.pushurl", other)

	for name, claim := range map[string]func() (*intent.ClaimOut, error){
		"claim":          func() (*intent.ClaimOut, error) { return intent.Claim(bg, a.env, "x-1", false) },
		"claim --force":  func() (*intent.ClaimOut, error) { return intent.Claim(bg, a.env, "x-1", true) },
		"claim --resume": func() (*intent.ClaimOut, error) { return intent.ClaimResume(bg, a.env, "x-2") },
	} {
		out, err := claim()
		if lock.CodeOf(err) != lock.CodeLockUnsupported || out == nil || out.Outcome == intent.OutcomeClaimed {
			t.Fatalf("%s: %+v, %v; want lock_unsupported", name, out, err)
		}
		for _, want := range []string{remote, other, "2 push URLs"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %q does not say %q", name, err, want)
			}
		}
	}
	for _, u := range []string{remote, other} {
		if left := git(t, u, "for-each-ref", "refs/bops/"); left != "" {
			t.Errorf("a refused claim wrote to %s: %s", u, left)
		}
	}

	git(t, a.dir, "config", "--unset", "remote.origin.pushurl", other)
	mustClaim(t, a, "x-1")
}

// With lock.remote set, the lock and the ledger check both use that remote,
// whatever origin points at.
func TestRemoteCheckUsesTheLockRemote(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	elsewhere := bareRemote(t)
	git(t, a.dir, "remote", "rename", "origin", "upstream")
	git(t, a.dir, "remote", "add", "origin", elsewhere)
	a.env.Lock.Remote = "upstream"

	// origin matches the Dolt remote, but the lock remote does not.
	bd.remotes = `[{"name":"origin","url":"git+file://` + elsewhere + `"}]`
	if _, err := intent.Claim(bg, a.env, "x-1", false); lock.CodeOf(err) != lock.CodeRemoteMismatch || !strings.Contains(err.Error(), "upstream") {
		t.Fatalf("err = %v, want remote_mismatch naming upstream", err)
	}
	if liveSHA(t, a, "x-1") != "" {
		t.Error("no ref may be written to the wrong remote")
	}

	bd.remotes = `[{"name":"origin","url":"git+file://` + remote + `"}]`
	mustClaim(t, a, "x-1")
	if got, live := git(t, remote, "rev-parse", "refs/bops/claims/x-1"), liveSHA(t, a, "x-1"); got == "" || got != live {
		t.Errorf("ref on upstream = %q, want %q", got, live)
	}
	if left := git(t, elsewhere, "for-each-ref", "refs/bops/"); left != "" {
		t.Errorf("origin got a ref: %s", left)
	}

	bd.add("x-2")
	a.env.Lock.Remote = "mirror"
	if _, err := intent.Claim(bg, a.env, "x-2", false); lock.CodeOf(err) != lock.CodeNoOrigin || !strings.Contains(err.Error(), "mirror") {
		t.Fatalf("err = %v, want no_origin naming mirror", err)
	}
}

// A ledger with no Dolt remote cannot sit beside a lock remote, so under
// lock.mode ref every claim refuses before it pushes a ref or writes the
// ledger. Under lock.mode none the same ledger claims as before.
func TestNoDoltRemote(t *testing.T) {
	t.Run("ref mode refuses", func(t *testing.T) {
		remote, bd := bareRemote(t), newBD()
		n := bd.add("x-1")
		n.Status, n.Labels = "in_progress", []string{"bops:landing"}
		bd.add("x-2")
		a := client(t, remote, "A", bd)
		doltWithNoRemote(bd)
		for name, claim := range map[string]func() (*intent.ClaimOut, error){
			"claim":          func() (*intent.ClaimOut, error) { return intent.Claim(bg, a.env, "x-2", false) },
			"claim --force":  func() (*intent.ClaimOut, error) { return intent.Claim(bg, a.env, "x-2", true) },
			"claim --resume": func() (*intent.ClaimOut, error) { return intent.ClaimResume(bg, a.env, "x-1") },
		} {
			out, err := claim()
			if lock.CodeOf(err) != lock.CodeRemoteMismatch || out == nil || out.Outcome == intent.OutcomeClaimed {
				t.Fatalf("%s: %+v, %v; want remote_mismatch", name, out, err)
			}
			for _, want := range []string{"no Dolt remote", "bd dolt remote add", "lock.mode"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%s: %q does not say %q", name, err, want)
				}
			}
		}
		for _, id := range []string{"x-1", "x-2"} {
			if liveSHA(t, a, id) != "" || bd.wrote(id) {
				t.Errorf("%s: a refused claim wrote a ref or the ledger: %v", id, bd.calls)
			}
		}
		if left := git(t, remote, "for-each-ref", "refs/bops/"); left != "" || bd.count("dolt pull") != 0 || bd.count("dolt push") != 0 {
			t.Errorf("refs %q, calls %v", left, bd.calls)
		}
	})
	t.Run("ref mode with a matching Dolt remote claims", func(t *testing.T) {
		remote, bd := bareRemote(t), newBD()
		bd.add("x-1")
		a := client(t, remote, "A", bd)
		bd.remotes = `[{"name":"origin","url":"git+file://` + remote + `"}]`
		mustClaim(t, a, "x-1")
	})
	t.Run("ref mode claims when the remote list cannot be read", func(t *testing.T) {
		remote, bd := bareRemote(t), newBD()
		bd.add("x-1")
		a := client(t, remote, "A", bd)
		bd.fail = func(args []string) error {
			if args[0] == "dolt" && args[1] == "remote" {
				return errors.New("bd dolt remote list: exit status 1")
			}
			return nil
		}
		mustClaim(t, a, "x-1")
	})
	t.Run("none mode claims", func(t *testing.T) {
		bd := newBD()
		bd.add("x-1")
		r := lockOffRig(t, "A", bd)
		doltWithNoRemote(bd)
		out, err := intent.Claim(bg, r.env, "x-1", false)
		if err != nil || out.Outcome != intent.OutcomeClaimed {
			t.Fatalf("%+v, %v", out, err)
		}
	})
}

// saysNoDoltRemote checks that text names the missing Dolt remote and both
// fixes: add one, or set lock.mode none.
func saysNoDoltRemote(t *testing.T, what, text string) {
	t.Helper()
	for _, want := range []string{"no Dolt remote", "bd dolt remote add", "lock.mode"} {
		if !strings.Contains(text, want) {
			t.Errorf("%s: %q does not say %q", what, text, want)
		}
	}
}

// A claim made before claims refused a missing Dolt remote, or a Dolt remote
// removed later, leaves a ref-mode hold whose ledger has nowhere to go. Sync,
// session-start and sweep name that cause instead of bd's "no remote"; land
// and release finish and warn that the ledger was not published.
func TestRefModeWithNoDoltRemoteNamesTheCause(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	bd.add("x-2")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	mustClaim(t, a, "x-2")
	doltWithNoRemote(bd)
	calls := len(bd.calls)

	sy, err := intent.Sync(bg, a.env, false)
	if lock.CodeOf(err) != lock.CodeRemoteMismatch || sy == nil || sy.Pulled {
		t.Fatalf("sync: %+v, %v; want remote_mismatch", sy, err)
	}
	saysNoDoltRemote(t, "sync", err.Error())

	ss, err := intent.SessionStart(bg, a.env)
	if lock.CodeOf(err) != lock.CodeRemoteMismatch || ss == nil || ss.Synced {
		t.Fatalf("session-start: %+v, %v; want remote_mismatch", ss, err)
	}
	saysNoDoltRemote(t, "session-start", err.Error())

	sw, err := intent.Sweep(bg, a.env, mergedForge{}, false)
	if lock.CodeOf(err) != lock.CodeRemoteMismatch || sw == nil {
		t.Fatalf("sweep: %+v, %v; want remote_mismatch", sw, err)
	}
	saysNoDoltRemote(t, "sweep", err.Error())

	land, err := intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: prRef, SHA: prSHA})
	if err != nil || land.Outcome != intent.OutcomeLanded || bd.beads["x-1"].Metadata == nil {
		t.Fatalf("land: %+v, %v", land, err)
	}
	saysUnpublished(t, "land", land.Warnings)
	saysNoDoltRemote(t, "land", strings.Join(land.Warnings, "\n"))

	rel, err := intent.Release(bg, a.env, "x-2", "scope")
	if err != nil || rel.Outcome != intent.OutcomeReleased || rel.RefPending {
		t.Fatalf("release: %+v, %v", rel, err)
	}
	if liveSHA(t, a, "x-2") != "" || bd.beads["x-2"].Assignee != "" {
		t.Errorf("release did not give the bead back: ref %q, assignee %q", liveSHA(t, a, "x-2"), bd.beads["x-2"].Assignee)
	}
	saysUnpublished(t, "release", rel.Warnings)
	saysNoDoltRemote(t, "release", strings.Join(rel.Warnings, "\n"))

	for _, c := range bd.calls[calls:] {
		if c[0] == "dolt" && (c[1] == "pull" || c[1] == "push") {
			t.Errorf("with no Dolt remote, ran bd %v", c)
		}
	}
}

// A Dolt remote list that cannot be read keeps sync's old behaviour: it pulls,
// and bd's own failure is the error.
func TestRefModeSyncWithAnUnreadableRemoteListPulls(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	bd.fail = func(args []string) error {
		if args[0] == "dolt" && args[1] == "remote" {
			return errors.New("bd dolt remote list: exit status 1")
		}
		return nil
	}
	if out, err := intent.Sync(bg, a.env, false); err != nil || !out.Pulled || !out.Pushed {
		t.Fatalf("sync: %+v, %v", out, err)
	}
}

func TestReleaseDeletesTheRefAndWritesTheLedger(t *testing.T) {
	for _, tc := range []struct{ reason, status, label string }{
		{"blocked", "blocked", ""},
		{"human", "open", "needs-human"},
		{"scope", "open", "bops:hold"},
		{"abandoned", "open", "bops:hold"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			remote, bd := bareRemote(t), newBD()
			bd.add("x-1")
			a := client(t, remote, "A", bd)
			mustClaim(t, a, "x-1")
			out, err := intent.Release(bg, a.env, "x-1", tc.reason)
			if err != nil || out.Outcome != intent.OutcomeReleased || out.RefPending {
				t.Fatalf("%+v, %v", out, err)
			}
			if liveSHA(t, a, "x-1") != "" {
				t.Error("ref should be gone")
			}
			b := bd.beads["x-1"]
			if b.Status != tc.status || b.Assignee != "" || slices.Contains(b.Labels, "run:A") || (tc.label != "" && !slices.Contains(b.Labels, tc.label)) {
				t.Errorf("ledger = %+v", b)
			}
			if slices.Contains(b.Labels, "needs:human") {
				t.Errorf("release wrote the legacy needs:human label: %v", b.Labels)
			}
			if _, ok := a.store.Entry("x-1"); ok {
				t.Error("hold should be gone")
			}
		})
	}
}

func TestReleaseRefusesTheOldStaleReason(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	before := len(bd.calls)
	out, err := intent.Release(bg, a.env, "x-1", "stale")
	if out != nil || err == nil || !strings.Contains(err.Error(), "reason must be one of") {
		t.Fatalf("%+v, %v", out, err)
	}
	if len(bd.calls) != before {
		t.Errorf("ledger touched: %v", bd.calls[before:])
	}
	if _, ok := a.store.Entry("x-1"); !ok {
		t.Error("the hold must survive")
	}
}

func TestReleaseDoneKeepsTheRefAsLanding(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	markLanded(a.bd.beads["x-1"])
	if out, err := intent.Release(bg, a.env, "x-1", "done"); err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("%+v, %v", out, err)
	}
	ref, err := a.env.Lock.Read(bg, "x-1")
	if err != nil || ref == nil || ref.State != lock.StateLanding || ref.Run != "A" {
		t.Fatalf("ref = %+v, %v", ref, err)
	}
	if b := bd.beads["x-1"]; b.Status != "in_progress" || !slices.Contains(b.Labels, "bops:landing") {
		t.Errorf("ledger = %+v", b)
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold should be gone")
	}
}

// The text goes in the release's one bops:released comment, through a file,
// never as an argument.
func TestReleaseRecordsItsTextInTheReleasedComment(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	comments := len(bd.beads["x-1"].Comments)
	text := "waiting on the API key\n\nBLOCKER: secret not provisioned"
	out, err := intent.ReleaseWithText(bg, a.env, "x-1", "blocked", text)
	if err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("%+v, %v", out, err)
	}
	b := bd.beads["x-1"]
	if b.Status != "blocked" || len(b.Comments) != comments+1 {
		t.Fatalf("ledger = %+v", b)
	}
	if got, want := b.Comments[len(b.Comments)-1], "bops:released run=A reason=blocked op="+out.OpID+"\n"+text; got != want {
		t.Errorf("comment = %q, want %q", got, want)
	}
	for _, c := range bd.calls {
		if strings.Contains(strings.Join(c, " "), "BLOCKER") {
			t.Errorf("text on a command line: %v", c)
		}
	}
}

func TestReleaseWithoutTextKeepsTheOneLineEvent(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	out, err := intent.ReleaseWithText(bg, a.env, "x-1", "scope", "")
	if err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("%+v, %v", out, err)
	}
	c := bd.beads["x-1"].Comments
	if got := c[len(c)-1]; got != "bops:released run=A reason=scope op="+out.OpID {
		t.Errorf("comment = %q", got)
	}
}

func TestReleaseWithBlankTextWritesNothing(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	before := len(bd.calls)
	out, err := intent.ReleaseWithText(bg, a.env, "x-1", "blocked", " \n\t")
	if out != nil || !errors.Is(err, intent.ErrPrecondition) {
		t.Fatalf("%+v, %v", out, err)
	}
	if len(bd.calls) != before {
		t.Errorf("ledger touched: %v", bd.calls[before:])
	}
	if _, ok := a.store.Entry("x-1"); !ok {
		t.Error("the hold must survive")
	}
}

func TestLostOrRefusedReleaseDoesNotWriteItsText(t *testing.T) {
	remote := bareRemote(t)
	bdA, bdB := newBD(), newBD()
	bdA.add("x-1")
	bdB.add("x-1")
	bdA.add("x-2")
	a, b := client(t, remote, "A", bdA), client(t, remote, "B", bdB)
	mustClaim(t, a, "x-1")
	takeOver(t, b, "x-1")
	writes := len(bdA.calls)
	if out, err := intent.ReleaseWithText(bg, a.env, "x-1", "blocked", "BLOCKER: x"); err != nil || out.Outcome != intent.OutcomeLost {
		t.Fatalf("lost: %+v, %v", out, err)
	}
	if out, err := intent.ReleaseWithText(bg, a.env, "x-2", "blocked", "BLOCKER: x"); err != nil || out.Outcome != intent.OutcomeRefused {
		t.Fatalf("refused: %+v, %v", out, err)
	}
	if w := writeCalls(bdA.calls[writes:]); len(w) != 0 {
		t.Errorf("wrote: %v", w)
	}
}

func TestLandingRewriteFailureWritesNothing(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	markLanded(a.bd.beads["x-1"])
	before := len(bd.calls)
	a.git.offline = true
	out, err := intent.Release(bg, a.env, "x-1", "done")
	if lock.CodeOf(err) != lock.CodeUnreachable || out.Outcome != intent.OutcomeUnreachable {
		t.Fatalf("%+v, %v", out, err)
	}
	if len(bd.calls) != before {
		t.Errorf("ledger touched: %v", bd.calls[before:])
	}
	if _, ok := a.store.Entry("x-1"); !ok {
		t.Error("the hold must survive")
	}
}

func TestReleaseWithoutAHoldIsRefused(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1").Labels = []string{"run:A"}
	b := client(t, remote, "B", bd)
	out, err := intent.Release(bg, b.env, "x-1", "abandoned")
	if err != nil || out.Outcome != intent.OutcomeRefused || !out.Negative() {
		t.Fatalf("%+v, %v", out, err)
	}
	if bd.wrote("x-1") {
		t.Errorf("no write expected: %v", bd.calls)
	}
}

func TestDisplacedReleaseIsLostAndWritesNothing(t *testing.T) {
	remote := bareRemote(t)
	bdA, bdB := newBD(), newBD()
	bdA.add("x-1")
	bdB.add("x-1")
	a, b := client(t, remote, "A", bdA), client(t, remote, "B", bdB)
	mustClaim(t, a, "x-1")
	takeOver(t, b, "x-1")
	writes := len(bdA.calls)

	out, err := intent.Release(bg, a.env, "x-1", "scope")
	if err != nil || out.Outcome != intent.OutcomeLost || out.Holder == nil || out.Holder.Run != "B" {
		t.Fatalf("%+v, %v", out, err)
	}
	if len(bdA.calls) != writes {
		t.Errorf("displaced holder wrote: %v", bdA.calls[writes:])
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold should be dropped")
	}
}

func TestLiveSiblingHoldCannotBeReleased(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	git(t, a.dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, a.dir, "worktree", "add", "-q", wt, "-b", "wt")
	s := rigAt(t, wt, "SIB", bd)
	mustClaim(t, s, "x-1")

	fresh := rigAt(t, a.dir, "A", bd)
	out, err := intent.Release(bg, fresh.env, "x-1", "scope")
	if err != nil || out.Outcome != intent.OutcomeRefused {
		t.Fatalf("%+v, %v", out, err)
	}
	if liveSHA(t, a, "x-1") == "" {
		t.Error("the live sibling's ref must stay")
	}
}

func TestStrandedHoldIsNotRefreshedAndCanBeReleased(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	git(t, a.dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, a.dir, "worktree", "add", "-q", wt, "-b", "wt")
	s := rigAt(t, wt, "SIB", bd)
	mustClaim(t, s, "x-1")
	git(t, a.dir, "worktree", "remove", "--force", wt)

	fresh := rigAt(t, a.dir, "A", bd)
	bd.calls = nil
	out, err := intent.Sync(bg, fresh.env, false)
	if err != nil || strings.Join(out.StrandedHolds, ",") != "x-1" || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	if bd.count("heartbeat") != 0 {
		t.Errorf("a stranded hold must not be kept alive: %v", bd.calls)
	}

	rel, err := intent.Release(bg, fresh.env, "x-1", "abandoned")
	if err != nil || rel.Outcome != intent.OutcomeReleased {
		t.Fatalf("%+v, %v", rel, err)
	}
	if liveSHA(t, fresh, "x-1") != "" {
		t.Error("ref should be gone")
	}
}

func TestOfflineDeleteFinishesAtSyncWithoutALostClaim(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	sha := liveSHA(t, a, "x-1")

	// The ledger check needs the remote, so only the delete goes offline.
	a.env.Lock.Git = &deleteFails{Git: a.git}
	out, err := intent.Release(bg, a.env, "x-1", "scope")
	if err != nil || out.Outcome != intent.OutcomeReleased || !out.RefPending {
		t.Fatalf("%+v, %v", out, err)
	}
	if liveSHA(t, a, "x-1") != sha {
		t.Fatal("ref should remain")
	}

	a.env.Lock.Git = a.git
	syncOut, err := intent.Sync(bg, a.env, false)
	if err != nil || len(syncOut.LostClaims) != 0 {
		t.Fatalf("%+v, %v", syncOut, err)
	}
	if liveSHA(t, a, "x-1") != "" {
		t.Error("sync should finish the delete")
	}
	if _, ok := openStore(t, a.dir, "A").Entry("x-1"); ok {
		t.Error("hold should be gone")
	}
}

type deleteFails struct{ lock.Git }

func (d *deleteFails) Run(ctx context.Context, c lock.Cmd) (lock.Output, error) {
	if c.Args[0] == "push" && strings.HasPrefix(c.Args[len(c.Args)-1], ":") {
		return lock.Output{Stderr: "fatal: unable to access remote"}, errors.New("exit status 128")
	}
	return d.Git.Run(ctx, c)
}

func TestDeleteAlreadyDoneIsNotALostClaim(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	sha := liveSHA(t, a, "x-1")
	if err := a.store.IntendDelete("x-1", sha); err != nil {
		t.Fatal(err)
	}
	other := &lock.Lock{Git: a.git, Journal: newMemJournal(), Run: "A", Actor: "tester"}
	if res, err := other.Delete(bg, "x-1", sha); err != nil || res.Outcome != lock.Gone {
		t.Fatalf("%+v, %v", res, err)
	}
	out, err := intent.Sync(bg, a.env, false)
	if err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
}

func TestSyncReportsADisplacedHold(t *testing.T) {
	remote := bareRemote(t)
	bdA, bdB := newBD(), newBD()
	bdA.add("x-1")
	bdB.add("x-1")
	a, b := client(t, remote, "A", bdA), client(t, remote, "B", bdB)
	mustClaim(t, a, "x-1")
	takeOver(t, b, "x-1")

	out, err := intent.Sync(bg, a.env, false)
	if err != nil || strings.Join(out.LostClaims, ",") != "x-1" {
		t.Fatalf("%+v, %v", out, err)
	}
	if d := out.LostClaimsDetail; len(d) != 1 || d[0].ID != "x-1" || d[0].Holder == nil || d[0].Holder.Run != "B" {
		t.Errorf("lost_claims_detail = %+v", d)
	}
	if bdA.count("heartbeat") != 0 {
		t.Errorf("no heartbeat for a lost claim: %v", bdA.calls)
	}
	if _, ok := openStore(t, a.dir, "A").Entry("x-1"); ok {
		t.Error("hold should be dropped")
	}
}

// sync prunes the lock files of beads no run holds, so the state directory
// does not keep one per bead ever touched, and keeps a held bead's (bops-exb).
func TestSyncPrunesUnheldBeadLocks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps its lock files (bops-exb)")
	}
	remote := bareRemote(t)
	bd := newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	release, err := a.env.Store.LockBead("gone-1")
	if err != nil {
		t.Fatal(err)
	}
	release()
	locks := func() []string {
		m, _ := filepath.Glob(filepath.Join(os.Getenv("XDG_STATE_HOME"), "bops", "*", "beads", "*.lock"))
		return m
	}
	if n := len(locks()); n != 2 {
		t.Fatalf("want x-1's and gone-1's lock files before the sync, have %d", n)
	}

	if _, err := intent.Sync(bg, a.env, false); err != nil {
		t.Fatal(err)
	}
	if n := len(locks()); n != 1 {
		t.Fatalf("sync must leave only the held bead's lock file, have %v", locks())
	}
	if release, err := a.env.Store.LockBead("x-1"); err != nil {
		t.Fatalf("the held bead's lock must still work: %v", err)
	} else {
		release()
	}
	if ev := prunedEvent(t); ev.Outcome != "pruned" || ev.Detail != "1 files" || ev.Command != "sync" {
		t.Errorf("sync must log what it pruned: %+v", ev)
	}
}

// A prune that fails costs only disk space: sync still succeeds, and the
// failure is logged (bops-exb).
func TestSyncLogsAFailedPruneAndCarriesOn(t *testing.T) {
	remote := bareRemote(t)
	bd := newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	a.env.Store = failingPrune{a.env.Store.(*runstate.Store)}

	if _, err := intent.Sync(bg, a.env, false); err != nil {
		t.Fatalf("a failed prune must not fail the sync: %v", err)
	}
	if ev := prunedEvent(t); ev.Outcome != intent.OutcomeError || !strings.Contains(ev.Detail, "disk on fire") {
		t.Errorf("the failure must be logged: %+v", ev)
	}
}

type failingPrune struct{ *runstate.Store }

func (failingPrune) PruneBeadLocks() (int, error) { return 0, errors.New("disk on fire") }

// prunedEvent is the last bead_locks_pruned line in the clone's events.jsonl.
func prunedEvent(t *testing.T) runstate.Event {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(os.Getenv("XDG_STATE_HOME"), "bops", "*", "events.jsonl"))
	var last runstate.Event
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			var ev runstate.Event
			if json.Unmarshal([]byte(line), &ev) == nil && ev.Step == "bead_locks_pruned" {
				last = ev
			}
		}
	}
	if last.Step == "" {
		t.Fatal("no bead_locks_pruned line")
	}
	return last
}

func TestSyncRepairsTheDisplayFromTheRef(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	n := bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")

	// A displaced run's unpublished release arrives over this holder's claim.
	n.Assignee, n.Status, n.Labels = "", "open", []string{"run:OLD", "bops:landing"}
	if _, err := intent.Sync(bg, a.env, false); err != nil {
		t.Fatal(err)
	}
	if n.Assignee != "tester" || n.Status != "in_progress" || !slices.Contains(n.Labels, "run:A") || slices.Contains(n.Labels, "run:OLD") || slices.Contains(n.Labels, "bops:landing") {
		t.Errorf("ledger = %+v", n)
	}

	n.Assignee, n.Status = "other", "in_progress"
	bd.calls = nil
	if _, err := intent.Sync(bg, a.env, false); err != nil {
		t.Fatal(err)
	}
	if n.Assignee != "tester" || bd.count("update x-1 --assignee tester --status in_progress --force") != 1 {
		t.Errorf("assignee = %q, calls = %v", n.Assignee, bd.calls)
	}

	bd.calls = nil
	if _, err := intent.Sync(bg, a.env, false); err != nil {
		t.Fatal(err)
	}
	if bd.wrote("x-1") {
		t.Errorf("a matching display writes nothing: %v", bd.calls)
	}
}

func TestSyncDropsAPushThatNeverLandedSilently(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	a := client(t, remote, "A", bd)
	if err := a.store.Intend("x-1", "1111111111111111111111111111111111111111"); err != nil {
		t.Fatal(err)
	}
	out, err := intent.Sync(bg, a.env, false)
	if err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	if _, ok := openStore(t, a.dir, "A").Entry("x-1"); ok {
		t.Error("entry should be gone")
	}
}

func TestSyncFailsClosedWhenOffline(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	a := client(t, remote, "A", bd)
	a.git.offline = true
	if _, err := intent.Sync(bg, a.env, false); lock.CodeOf(err) != lock.CodeUnreachable {
		t.Fatalf("err = %v", err)
	}
	if bd.count("dolt push") != 0 {
		t.Errorf("calls = %v", bd.calls)
	}
}

func TestEventsRecordOutcomes(t *testing.T) {
	remote := bareRemote(t)
	stateHome := os.Getenv("XDG_STATE_HOME")
	bdA := newBD()
	bdA.add("x-1")
	a := client(t, remote, "A", bdA)
	mustClaim(t, a, "x-1")
	bdB := newBD()
	bdB.add("x-1")
	b := client(t, remote, "B", bdB)
	if out, err := intent.Claim(bg, b.env, "x-1", false); err != nil || out.Outcome != intent.OutcomeLost {
		t.Fatal(out, err)
	}
	files, err := filepath.Glob(filepath.Join(stateHome, "bops", "*", "events.jsonl"))
	if err != nil || len(files) != 2 {
		t.Fatalf("files = %v, %v", files, err)
	}
	var all strings.Builder
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		all.Write(data)
	}
	if s := all.String(); !strings.Contains(s, `"outcome":"lost"`) || !strings.Contains(s, `"outcome":"claimed"`) {
		t.Errorf("events:\n%s", s)
	}
}

type memJournal struct{ entries map[string]runstate.Entry }

func newMemJournal() *memJournal { return &memJournal{entries: map[string]runstate.Entry{}} }

func (j *memJournal) Entry(id string) (runstate.Entry, bool) { e, ok := j.entries[id]; return e, ok }
func (j *memJournal) Intend(id, sha string) error {
	j.entries[id] = runstate.Entry{Intended: sha, Phase: runstate.PhasePushing}
	return nil
}
func (j *memJournal) Confirm(id, sha string) error {
	j.entries[id] = runstate.Entry{SHA: sha, Phase: runstate.PhaseHeld}
	return nil
}
func (j *memJournal) Abandon(id string) error           { delete(j.entries, id); return nil }
func (j *memJournal) IntendDelete(id, sha string) error { return nil }
func (j *memJournal) Drop(id string) error              { delete(j.entries, id); return nil }
func (j *memJournal) DropAt(id, sha string) error {
	if e, ok := j.entries[id]; ok && (sha == "" || e.At(sha)) {
		delete(j.entries, id)
	}
	return nil
}

// ------------------------------------------- force, resume, note, land, sweep

const (
	prRef   = "https://github.com/o/r/pull/1"
	prSHA   = "abc1234"
	twoDays = 48 * time.Hour
)

type mergedForge struct{}

func (mergedForge) Name() string                                            { return "fake" }
func (mergedForge) IsMerged(context.Context, string) (forge.Merged, string) { return forge.Yes, prSHA }
func (mergedForge) RefSHA(context.Context, string) (string, error)          { return prSHA, nil }

func later(r *rig, d time.Duration) {
	r.env.Now = func() time.Time { return time.Now().UTC().Add(d) }
}

func mustForce(t *testing.T, r *rig, id string) *intent.ClaimOut {
	t.Helper()
	out, err := intent.Claim(bg, r.env, id, true)
	if err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("force: %+v, %v", out, err)
	}
	return out
}

func pair(t *testing.T, id string) (a, b *rig, bdA, bdB *fakeBD) {
	t.Helper()
	remote := bareRemote(t)
	bdA, bdB = newBD(), newBD()
	bdA.add(id)
	bdB.add(id)
	return client(t, remote, "A", bdA), client(t, remote, "B", bdB), bdA, bdB
}

func TestForceRefusesAFreshClaim(t *testing.T) {
	a, b, _, bdB := pair(t, "x-1")
	mustClaim(t, a, "x-1")
	bdB.beads["x-1"].Assignee = "tester"
	out, err := intent.Claim(bg, b.env, "x-1", true)
	if err != nil || out.Outcome != intent.OutcomeRefused || out.StaleMinutes != 120 || out.Reason == "" {
		t.Fatalf("%+v, %v", out, err)
	}
	if bdB.wrote("x-1") {
		t.Errorf("wrote: %v", bdB.calls)
	}
}

func TestForceTakesAStaleClaimAndTheOldHolderLearnsAtSync(t *testing.T) {
	a, b, bdA, bdB := pair(t, "x-1")
	mustClaim(t, a, "x-1")
	n := bdB.beads["x-1"]
	n.Assignee, n.Status, n.Labels = "old", "in_progress", []string{"run:A"}
	later(b, 3*time.Hour)

	mustForce(t, b, "x-1")
	if n.Assignee != "tester" || !slices.Contains(n.Labels, "run:B") || slices.Contains(n.Labels, "run:A") {
		t.Errorf("ledger = %+v", n)
	}
	if !strings.Contains(strings.Join(n.Comments, ";"), "takeover=A") {
		t.Errorf("comments = %v", n.Comments)
	}
	out, err := intent.Sync(bg, a.env, false)
	if err != nil || strings.Join(out.LostClaims, ",") != "x-1" {
		t.Fatalf("%+v, %v", out, err)
	}
	_ = bdA
}

func TestForceRefusals(t *testing.T) {
	t.Run("landing", func(t *testing.T) {
		a, b, _, _ := pair(t, "x-1")
		mustClaim(t, a, "x-1")
		markLanded(a.bd.beads["x-1"])
		if out, err := intent.Release(bg, a.env, "x-1", "done"); err != nil || out.Outcome != intent.OutcomeReleased {
			t.Fatal(out, err)
		}
		later(b, twoDays)
		out, err := intent.Claim(bg, b.env, "x-1", true)
		if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Reason, "resume") {
			t.Fatalf("%+v, %v", out, err)
		}
	})
	t.Run("future time", func(t *testing.T) {
		a, b, _, _ := pair(t, "x-1")
		later(a, twoDays)
		a.env.Lock.Now = a.env.Now
		mustClaim(t, a, "x-1")
		out, err := intent.Claim(bg, b.env, "x-1", true)
		if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Reason, "clock") {
			t.Fatalf("%+v, %v", out, err)
		}
	})
	t.Run("unreadable time is not stale", func(t *testing.T) {
		remote := bareRemote(t)
		bd := newBD()
		bd.add("x-1")
		b := client(t, remote, "B", bd)
		tree := git(t, b.dir, "hash-object", "-w", "-t", "tree", "--stdin")
		commit := git(t, b.dir, "-c", "user.name=x", "-c", "user.email=x@example.invalid", "commit-tree", tree, "-m", "run=OLD\nactor=x\nstate=held\nat=yesterday")
		git(t, b.dir, "push", "-q", "origin", commit+":refs/bops/claims/x-1")
		later(b, twoDays)
		out, err := intent.Claim(bg, b.env, "x-1", true)
		if err != nil || out.Outcome != intent.OutcomeRefused {
			t.Fatalf("%+v, %v", out, err)
		}
	})
	t.Run("nothing to take over", func(t *testing.T) {
		_, b, _, _ := pair(t, "x-1")
		out, err := intent.Claim(bg, b.env, "x-1", true)
		if err != nil || out.Outcome != intent.OutcomeRefused {
			t.Fatalf("%+v, %v", out, err)
		}
	})
}

func TestForceOnALedgerClaimWithNoRef(t *testing.T) {
	_, b, _, bd := pair(t, "x-1")
	n := bd.beads["x-1"]
	n.Assignee, n.Status = "raw-user", "in_progress"

	n.Updated = time.Now().UTC()
	out, err := intent.Claim(bg, b.env, "x-1", true)
	if err != nil || out.Outcome != intent.OutcomeRefused {
		t.Fatalf("recent: %+v, %v", out, err)
	}
	n.Updated = time.Now().UTC().Add(-3 * time.Hour)
	mustForce(t, b, "x-1")
	if n.Assignee != "tester" || liveSHA(t, b, "x-1") == "" {
		t.Errorf("ledger = %+v", n)
	}
}

// A plain claim --force of a ledger-only claim with several run: labels
// records the run stale and reap report it by (its newest bops run, else
// the largest shell-safe label) as takeover=, in either label order.
func TestForceOnALedgerClaimNamesItsReportedRunInEitherOrder(t *testing.T) {
	const ulid = "01M8G1K10KYXH1EB0J8MTVJ295"
	for _, tc := range []struct {
		labels []string
		run    string
	}{
		{[]string{"run:zzz", "run:" + ulid}, ulid},
		{[]string{"run:" + ulid, "run:zzz"}, ulid},
		{[]string{"run:", "run:" + ulid}, ulid},
		{[]string{"run:abc", "run:zzz"}, "zzz"},
		{[]string{"run:zzz", "run:abc"}, "zzz"},
		{[]string{"run:01M8A00000000000000000000Z", "run:" + ulid}, ulid},
		{[]string{"run:" + ulid, "run:01M8A00000000000000000000Z"}, ulid},
	} {
		_, b, _, bd := pair(t, "x-1")
		n := bd.beads["x-1"]
		n.Assignee, n.Status, n.Labels = "raw-user", "in_progress", slices.Clone(tc.labels)
		n.Updated = time.Now().UTC().Add(-3 * time.Hour)
		if p := mustForce(t, b, "x-1").Previous; p == nil || p.Run != tc.run {
			t.Errorf("%q: previous = %+v, want run %s", tc.labels, p, tc.run)
		}
		if all := strings.Join(n.Comments, "\n"); !strings.Contains(all, "takeover="+tc.run+"\n") && !strings.HasSuffix(all, "takeover="+tc.run) {
			t.Errorf("%q: takeover does not name run %s: %v", tc.labels, tc.run, n.Comments)
		}
	}
}

// A run: label that is not shell-safe is written escaped in takeover=, so
// it cannot add a field such as machine= to the takeover's bops:claimed line.
func TestForceWritesAnUnsafeTakeoverRunEscaped(t *testing.T) {
	_, b, _, bd := pair(t, "x-1")
	n := bd.beads["x-1"]
	n.Assignee, n.Status, n.Labels = "raw-user", "in_progress", []string{"run:x machine=far"}
	n.Updated = time.Now().UTC().Add(-3 * time.Hour)
	mustForce(t, b, "x-1")
	for _, c := range n.Comments {
		first := strings.SplitN(c, "\n", 2)[0]
		if !strings.HasPrefix(first, "bops:claimed ") {
			continue
		}
		if strings.Count(first, "machine=") != 1 || !strings.Contains(first, "takeover=invalid-run:") {
			t.Errorf("claimed line = %q", first)
		}
		return
	}
	t.Errorf("no bops:claimed comment: %v", n.Comments)
}

// A plain claim refused for a ledger-only claim names the run stale and
// reap report it by, in either label order, escaped when it is not
// shell-safe.
func TestClaimRefusalNamesTheReportedRunInEitherOrder(t *testing.T) {
	const ulid = "01M8G1K10KYXH1EB0J8MTVJ295"
	for _, tc := range []struct {
		labels []string
		run    string
	}{
		{[]string{"run:zzz", "run:" + ulid}, ulid},
		{[]string{"run:" + ulid, "run:zzz"}, ulid},
		{[]string{"run:abc", "run:zzz"}, "zzz"},
		{[]string{"run:zzz", "run:abc"}, "zzz"},
		{[]string{"run:x machine=far"}, "invalid-run:"},
	} {
		_, b, _, bd := pair(t, "x-1")
		n := bd.beads["x-1"]
		n.Status, n.Labels = "in_progress", slices.Clone(tc.labels)
		out, err := intent.Claim(bg, b.env, "x-1", false)
		if err != nil || out.Outcome != intent.OutcomeRefused || !strings.Contains(out.Reason, "carries run:"+tc.run) || strings.Contains(out.Reason, " machine=") {
			t.Errorf("%q: %v, %+v", tc.labels, err, out)
		}
	}
}

func TestForceFailsClosedWhenThePullFails(t *testing.T) {
	a, b, _, bd := pair(t, "x-1")
	mustClaim(t, a, "x-1")
	later(b, twoDays)
	bd.fail = func(args []string) error {
		if strings.Join(args, " ") == "dolt pull" {
			return errors.New("offline")
		}
		return nil
	}
	out, err := intent.Claim(bg, b.env, "x-1", true)
	if lock.CodeOf(err) != lock.CodeUnreachable || out.Outcome != intent.OutcomeUnreachable {
		t.Fatalf("%+v, %v", out, err)
	}
}

func TestConcurrentTakeoversHaveOneWinner(t *testing.T) {
	remote := bareRemote(t)
	bdA := newBD()
	bdA.add("x-1")
	a := client(t, remote, "A", bdA)
	mustClaim(t, a, "x-1")
	rigs := []*rig{}
	for _, run := range []string{"B", "C", "D"} {
		bd := newBD()
		bd.add("x-1").Assignee = "old"
		r := client(t, remote, run, bd)
		later(r, 3*time.Hour)
		rigs = append(rigs, r)
	}
	results := make([]*intent.ClaimOut, len(rigs))
	var wg sync.WaitGroup
	for i, r := range rigs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, err := intent.Claim(bg, r.env, "x-1", true)
			if err != nil {
				t.Errorf("%v", err)
			}
			results[i] = out
		}()
	}
	wg.Wait()
	won := 0
	for _, o := range results {
		if o != nil && o.Outcome == intent.OutcomeClaimed {
			won++
		}
	}
	if won != 1 {
		t.Errorf("winners = %d: %+v", won, results)
	}
}

func landAndFinish(t *testing.T, r *rig, id string) {
	t.Helper()
	if out, err := intent.Land(bg, r.env, id, intent.LandOpts{Ref: prRef, SHA: prSHA}); err != nil || out.Outcome != intent.OutcomeLanded {
		t.Fatalf("land: %+v, %v", out, err)
	}
	if out, err := intent.Release(bg, r.env, id, "done"); err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("release: %+v, %v", out, err)
	}
}

func TestResumeTakesBackALandingBead(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	n := bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	landAndFinish(t, a, "x-1")

	b := client(t, remote, "B", bd)
	out, err := intent.ClaimResume(bg, b.env, "x-1")
	if err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("%+v, %v", out, err)
	}
	ref, err := b.env.Lock.Read(bg, "x-1")
	if err != nil || ref.State != lock.StateHeld || ref.Run != "B" {
		t.Fatalf("ref = %+v, %v", ref, err)
	}
	if n.Assignee != "tester" || n.Status != "in_progress" || !slices.Contains(n.Labels, "run:B") || slices.Contains(n.Labels, "bops:landing") {
		t.Errorf("ledger = %+v", n)
	}
	if !strings.Contains(strings.Join(n.Comments, ";"), "resumed=A") {
		t.Errorf("comments = %v", n.Comments)
	}
}

// claim --resume reopens landed work for review changes; a blocking label
// added since does not stop it (bops-yja).
func TestResumeIgnoresBlockingLabels(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	n := bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	landAndFinish(t, a, "x-1")
	n.Labels = append(n.Labels, "frozen")
	b := client(t, remote, "B", bd)
	b.env.BlockingLabels = []string{"frozen"}
	if out, err := intent.ClaimResume(bg, b.env, "x-1"); err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("%+v, %v", out, err)
	}
}

func TestResumeRefusals(t *testing.T) {
	t.Run("another actor", func(t *testing.T) {
		a, b, _, _ := pair(t, "x-1")
		mustClaim(t, a, "x-1")
		markLanded(a.bd.beads["x-1"])
		if _, err := intent.Release(bg, a.env, "x-1", "done"); err != nil {
			t.Fatal(err)
		}
		b.env.Run.Actor = "someone-else"
		out, err := intent.ClaimResume(bg, b.env, "x-1")
		if err != nil || out.Outcome != intent.OutcomeRefused {
			t.Fatalf("%+v, %v", out, err)
		}
	})
	t.Run("held, not landing", func(t *testing.T) {
		a, b, _, _ := pair(t, "x-1")
		mustClaim(t, a, "x-1")
		out, err := intent.ClaimResume(bg, b.env, "x-1")
		if err != nil || out.Outcome != intent.OutcomeRefused {
			t.Fatalf("%+v, %v", out, err)
		}
	})
	t.Run("no ref", func(t *testing.T) {
		_, b, _, _ := pair(t, "x-1")
		out, err := intent.ClaimResume(bg, b.env, "x-1")
		if err != nil || out.Outcome != intent.OutcomeRefused {
			t.Fatalf("%+v, %v", out, err)
		}
	})
}

// The label is display. A session on the same machine sharing the actor, whose
// replica still shows bops:landing, must not displace a holder who already
// resumed. (From another machine, resuming a held bead is a deliberate move:
// TestResumeMovesAHeldBeadToAnotherMachine.)
func TestSecondMachineCannotDisplaceAResumedHolder(t *testing.T) {
	a, b, _, bdB := pair(t, "x-1")
	mustClaim(t, a, "x-1")
	markLanded(a.bd.beads["x-1"])
	if _, err := intent.Release(bg, a.env, "x-1", "done"); err != nil {
		t.Fatal(err)
	}
	if out, err := intent.ClaimResume(bg, a.env, "x-1"); err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("%+v, %v", out, err)
	}
	bdB.beads["x-1"].Labels = []string{"bops:landing"}
	out, err := intent.ClaimResume(bg, b.env, "x-1")
	if err != nil || out.Outcome != intent.OutcomeRefused || out.Holder == nil || out.Holder.Run != "A" {
		t.Fatalf("%+v, %v", out, err)
	}
}

// A landing bead stays protected when its label never reached the ledger.
func TestFailedLandingLabelStillRefusesForce(t *testing.T) {
	a, b, bdA, _ := pair(t, "x-1")
	mustClaim(t, a, "x-1")
	bdA.fail = func(args []string) error {
		// The release's one update carries the bops:landing label.
		if args[0] == "update" && slices.Contains(args, "bops:landing") {
			return errors.New("boom")
		}
		return nil
	}
	markLanded(a.bd.beads["x-1"])
	rel, err := intent.Release(bg, a.env, "x-1", "done")
	if err != nil || !rel.LedgerPending {
		t.Fatalf("%+v, %v", rel, err)
	}
	later(b, twoDays)
	out, err := intent.Claim(bg, b.env, "x-1", true)
	if err != nil || out.Outcome != intent.OutcomeRefused {
		t.Fatalf("%+v, %v", out, err)
	}
}

func TestNoteRefreshesTheRef(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	before := liveSHA(t, a, "x-1")
	out, err := intent.Note(bg, a.env, "x-1", "work\n\nNEXT: more")
	if err != nil || out.Outcome != intent.OutcomeNoted || out.CommentID == "" {
		t.Fatalf("%+v, %v", out, err)
	}
	after := liveSHA(t, a, "x-1")
	if after == before {
		t.Error("the ref should change")
	}
	if e, _ := a.store.Entry("x-1"); e.SHA != after {
		t.Errorf("journal = %+v", e)
	}
}

func TestNoteWorksWhileTheLedgerIsPending(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	n := bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	n.Labels = nil // the run label never reached this ledger
	out, err := intent.Note(bg, a.env, "x-1", "work\n\nNEXT: more")
	if err != nil || out.Outcome != intent.OutcomeNoted {
		t.Fatalf("%+v, %v", out, err)
	}
}

func TestNoteOfflineWarnsAndStillWrites(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	n := bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	comments := len(n.Comments)
	a.git.offline = true
	out, err := intent.Note(bg, a.env, "x-1", "work\n\nNEXT: more")
	if err != nil || out.Outcome != intent.OutcomeNoted || !strings.Contains(strings.Join(out.Warnings, ";"), "not refreshed") {
		t.Fatalf("%+v, %v", out, err)
	}
	if len(n.Comments) != comments+1 {
		t.Errorf("comments = %v", n.Comments)
	}
	if _, ok := a.store.Entry("x-1"); !ok {
		t.Error("an offline note must keep the claim")
	}
}

func TestNoteOnADisplacedHoldDropsItAndSavesTheText(t *testing.T) {
	a, b, bdA, _ := pair(t, "x-1")
	mustClaim(t, a, "x-1")
	takeOver(t, b, "x-1")
	comments := len(bdA.beads["x-1"].Comments)
	out, err := intent.Note(bg, a.env, "x-1", "my work\n\nNEXT: more")
	if err != nil || out.Outcome != intent.OutcomeLost || !out.Negative() || out.Holder == nil || out.Holder.Run != "B" {
		t.Fatalf("%+v, %v", out, err)
	}
	if len(bdA.beads["x-1"].Comments) != comments {
		t.Error("no comment for a lost claim")
	}
	saved, err := os.ReadFile(out.SavedTo)
	if err != nil || !strings.Contains(string(saved), "my work") {
		t.Errorf("saved = %q, %v", saved, err)
	}
	_ = os.Remove(out.SavedTo)
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold should be dropped")
	}
}

// A refresh whose reply was lost must not make the next note read as lost.
func TestNoteAfterALostReplyKeepsTheClaim(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	other := &lock.Lock{Git: a.git, Journal: newMemJournal(), Run: "A", Actor: "tester"}
	res, err := other.Replace(bg, "x-1", liveSHA(t, a, "x-1"), lock.StateHeld)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.store.Intend("x-1", res.SHA); err != nil {
		t.Fatal(err)
	}
	out, err := intent.Note(bg, a.env, "x-1", "work\n\nNEXT: more")
	if err != nil || out.Outcome != intent.OutcomeNoted {
		t.Fatalf("%+v, %v", out, err)
	}
}

func TestLandDecidesOnTheRef(t *testing.T) {
	t.Run("label not needed", func(t *testing.T) {
		remote, bd := bareRemote(t), newBD()
		n := bd.add("x-1")
		a := client(t, remote, "A", bd)
		mustClaim(t, a, "x-1")
		n.Labels = nil
		out, err := intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: prRef, SHA: prSHA})
		if err != nil || out.Outcome != intent.OutcomeLanded {
			t.Fatalf("%+v, %v", out, err)
		}
	})
	t.Run("displaced", func(t *testing.T) {
		a, b, bdA, _ := pair(t, "x-1")
		mustClaim(t, a, "x-1")
		takeOver(t, b, "x-1")
		out, err := intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: prRef, SHA: prSHA})
		if err != nil || out.Outcome != intent.OutcomeLost || !out.Negative() || out.Holder == nil {
			t.Fatalf("%+v, %v", out, err)
		}
		if bdA.beads["x-1"].Metadata != nil {
			t.Error("a displaced holder must not record a landing")
		}
	})
	t.Run("offline", func(t *testing.T) {
		remote, bd := bareRemote(t), newBD()
		n := bd.add("x-1")
		a := client(t, remote, "A", bd)
		mustClaim(t, a, "x-1")
		a.git.offline = true
		out, err := intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: prRef, SHA: prSHA})
		if lock.CodeOf(err) != lock.CodeUnreachable || out.Outcome != intent.OutcomeUnreachable || n.Metadata != nil {
			t.Fatalf("%+v, %v", out, err)
		}
	})
	t.Run("forge refused", func(t *testing.T) {
		remote, bd := bareRemote(t), newBD()
		n := bd.add("x-1")
		a := client(t, remote, "A", bd)
		mustClaim(t, a, "x-1")
		a.git.forge = "Repository 'o/r' is disabled. Please ask the owner to check their account."
		out, err := intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: prRef, SHA: prSHA})
		if lock.CodeOf(err) != lock.CodeForgeRefused || out.Outcome != intent.OutcomeError || n.Metadata != nil {
			t.Fatalf("%+v, %v", out, err)
		}
	})
}

func landed(t *testing.T) (*rig, *fakeBD) {
	t.Helper()
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	landAndFinish(t, a, "x-1")
	return a, bd
}

func TestSweepDeletesTheRefThenCloses(t *testing.T) {
	a, bd := landed(t)
	dry, err := intent.Sweep(bg, a.env, mergedForge{}, true)
	if err != nil || strings.Join(dry.WouldClose, ",") != "x-1" {
		t.Fatalf("%+v, %v", dry, err)
	}
	if liveSHA(t, a, "x-1") == "" || bd.beads["x-1"].Status == "closed" {
		t.Fatal("a dry run must change nothing")
	}
	out, err := intent.Sweep(bg, a.env, mergedForge{}, false)
	if err != nil || strings.Join(out.Closed, ",") != "x-1" {
		t.Fatalf("%+v, %v", out, err)
	}
	if liveSHA(t, a, "x-1") != "" || bd.beads["x-1"].Status != "closed" {
		t.Errorf("ref=%q status=%s", liveSHA(t, a, "x-1"), bd.beads["x-1"].Status)
	}
}

func TestSweepLeavesAResumedBead(t *testing.T) {
	a, bd := landed(t)
	if out, err := intent.ClaimResume(bg, a.env, "x-1"); err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatal(out, err)
	}
	sha := liveSHA(t, a, "x-1")
	bd.beads["x-1"].Labels = []string{"bops:landing"} // a stale replica's view
	out, err := intent.Sweep(bg, a.env, mergedForge{}, false)
	if err != nil || strings.Join(out.Pending, ",") != "x-1" {
		t.Fatalf("%+v, %v", out, err)
	}
	if liveSHA(t, a, "x-1") != sha || bd.beads["x-1"].Status == "closed" {
		t.Error("a live lock must survive sweep")
	}
}

func TestSweepLeavesALandingRefFromAnotherRun(t *testing.T) {
	a, _ := landed(t)
	b := client(t, git(t, a.dir, "remote", "get-url", "origin"), "B", a.bd)
	if out, err := intent.ClaimResume(bg, b.env, "x-1"); err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatal(out, err)
	}
	markLanded(b.bd.beads["x-1"])
	if out, err := intent.Release(bg, b.env, "x-1", "done"); err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatal(out, err)
	}
	out, err := intent.Sweep(bg, a.env, mergedForge{}, false)
	if err != nil || strings.Join(out.Pending, ",") != "x-1" {
		t.Fatalf("the last landing is A's but the ref is B's: %+v, %v", out, err)
	}
}

// The lease decides between a sweep and a resume arriving at the same moment.
func TestSweepRacingAResumeLeavesTheHolder(t *testing.T) {
	a, bd := landed(t)
	origin := git(t, a.dir, "remote", "get-url", "origin")
	b := client(t, origin, "B", bd)
	a.git.beforePush = func() {
		if out, err := intent.ClaimResume(bg, b.env, "x-1"); err != nil || out.Outcome != intent.OutcomeClaimed {
			t.Errorf("resume: %+v, %v", out, err)
		}
	}
	out, err := intent.Sweep(bg, a.env, mergedForge{}, false)
	if err != nil || strings.Join(out.Pending, ",") != "x-1" || len(out.Closed) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	if liveSHA(t, a, "x-1") == "" || bd.beads["x-1"].Status == "closed" {
		t.Error("the resumed holder must keep the bead")
	}
}

func TestSweepRecoversFromACrashBetweenDeleteAndClose(t *testing.T) {
	a, bd := landed(t)
	failing := true
	bd.fail = func(args []string) error {
		if failing && args[0] == "close" {
			return errors.New("boom")
		}
		return nil
	}
	out, err := intent.Sweep(bg, a.env, mergedForge{}, false)
	if err == nil || strings.Join(out.Unknown, ",") != "x-1" {
		t.Fatalf("%+v, %v", out, err)
	}
	if liveSHA(t, a, "x-1") != "" {
		t.Fatal("the delete happened first")
	}
	failing = false
	out, err = intent.Sweep(bg, a.env, mergedForge{}, false)
	if err != nil || strings.Join(out.Closed, ",") != "x-1" || bd.beads["x-1"].Status != "closed" {
		t.Fatalf("%+v, %v", out, err)
	}
}

func TestSweepDoesNothingWhenThePullFails(t *testing.T) {
	a, bd := landed(t)
	bd.fail = func(args []string) error {
		if strings.Join(args, " ") == "dolt pull" {
			return errors.New("offline")
		}
		return nil
	}
	if _, err := intent.Sweep(bg, a.env, mergedForge{}, false); err == nil {
		t.Fatal("want an error")
	}
	if liveSHA(t, a, "x-1") == "" || bd.beads["x-1"].Status == "closed" {
		t.Error("no deletes or closes on a failed pull")
	}
}

func TestSweepNoRefNoLabelIsPending(t *testing.T) {
	a, bd := landed(t)
	if res, err := a.env.Lock.Delete(bg, "x-1", liveSHA(t, a, "x-1")); err != nil || res.Outcome != lock.Gone {
		t.Fatal(res, err)
	}
	bd.beads["x-1"].Labels = nil
	out, err := intent.Sweep(bg, a.env, mergedForge{}, false)
	if err != nil || strings.Join(out.Pending, ",") != "x-1" || bd.beads["x-1"].Status == "closed" {
		t.Fatalf("%+v, %v", out, err)
	}
}

func TestFullLoopThroughRework(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	n := bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	if out, err := intent.Note(bg, a.env, "x-1", "w\n\nNEXT: x"); err != nil || out.Outcome != intent.OutcomeNoted {
		t.Fatal(out, err)
	}
	landAndFinish(t, a, "x-1")
	if out, err := intent.ClaimResume(bg, a.env, "x-1"); err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatal(out, err)
	}
	if _, err := intent.Sync(bg, a.env, false); err != nil {
		t.Fatal(err)
	}
	if out, err := intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: prRef + "0", SHA: prSHA}); err != nil || out.Outcome != intent.OutcomeLanded {
		t.Fatal(out, err)
	}
	if out, err := intent.Release(bg, a.env, "x-1", "done"); err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatal(out, err)
	}
	out, err := intent.Sweep(bg, a.env, mergedForge{}, false)
	if err != nil || strings.Join(out.Closed, ",") != "x-1" || n.Status != "closed" || liveSHA(t, a, "x-1") != "" {
		t.Fatalf("%+v, %v, %+v", out, err, n)
	}
}

// markLanded gives a fake bead the landed record `bops land` writes, so a done
// release has evidence to point at.
func markLanded(b *bead) {
	b.Metadata = json.RawMessage(`{"bops":{"landed":[{"ref":"https://github.com/o/r/pull/1","sha":"abc1234","run":"R","at":"t"}]}}`)
}

// A done release with nothing landed would leave a landing that sweep skips,
// stale ignores and next excludes, so it is refused before the ref changes.
func TestReleaseDoneWithoutALandRecordIsRefused(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	before, calls := liveSHA(t, a, "x-1"), len(bd.calls)
	out, err := intent.Release(bg, a.env, "x-1", "done")
	if err != nil || out.Outcome != intent.OutcomeRefused || !out.Negative() || !strings.Contains(out.Detail, "bops land") || !strings.Contains(out.Detail, "--reason scope") {
		t.Fatalf("%+v, %v", out, err)
	}
	ref, err := a.env.Lock.Read(bg, "x-1")
	if err != nil || ref == nil || ref.State != lock.StateHeld || ref.SHA != before {
		t.Fatalf("the ref must be untouched: %+v, %v", ref, err)
	}
	for _, c := range bd.calls[calls:] {
		if c[0] != "show" {
			t.Errorf("only a read expected, got %v", c)
		}
	}
	if _, ok := a.store.Entry("x-1"); !ok {
		t.Error("the hold must survive, so the run can land and release again")
	}
	markLanded(bd.beads["x-1"])
	if out, err := intent.Release(bg, a.env, "x-1", "done"); err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("after landing: %+v, %v", out, err)
	}
}

// Metadata that cannot be read is an error, not permission to release done.
func TestReleaseDoneWithMalformedLandRecordFails(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	bd.beads["x-1"].Metadata = json.RawMessage(`{"bops":{"landed":"nope"}}`)
	if out, err := intent.Release(bg, a.env, "x-1", "done"); err == nil || out.Outcome == intent.OutcomeReleased {
		t.Fatalf("%+v, %v", out, err)
	}
	if ref, err := a.env.Lock.Read(bg, "x-1"); err != nil || ref == nil || ref.State != lock.StateHeld {
		t.Fatalf("the ref must be untouched: %+v, %v", ref, err)
	}
}

// ------------------------------------------- concurrent sessions (bops-yph)

// writeEntry puts a journal entry straight into dir's state, as another bops
// process would have left it.
func writeEntry(t *testing.T, dir, run, id string, e runstate.Entry) {
	t.Helper()
	w, err := runstate.Open(dir, runstate.Write)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	w.Run().ID = run
	if w.Run().Held == nil {
		w.Run().Held = runstate.Held{}
	}
	w.Run().Held[id] = e
	if err := w.Save(); err != nil {
		t.Fatal(err)
	}
}

// A second session in the same worktree, such as one opened in the main
// checkout while /bead-loop claims from it, shares the run and the clone's
// state file. Its sync read the holds when it started; if the holder moved its
// ref since (a note, a land, a release), the sync must not read the old entry
// against the new ref as a lost claim and drop the holder's hold (bops-yph).
func TestSyncInAnotherSessionKeepsAHoldReplacedSinceItsSnapshot(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	session := rigAt(t, a.dir, "A", bd) // its snapshot holds the claim's first sha

	if out, err := intent.Note(bg, a.env, "x-1", "work\n\nNEXT: more"); err != nil || out.Outcome != intent.OutcomeNoted {
		t.Fatalf("note: %+v, %v", out, err)
	}
	moved := liveSHA(t, a, "x-1")

	out, err := intent.Sync(bg, session.env, true)
	if err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("a claim its holder just moved is not lost: %+v, %v", out, err)
	}
	if e, ok := openStore(t, a.dir, "A").Entry("x-1"); !ok || e.SHA != moved {
		t.Fatalf("the holder's journal entry must survive: %+v, %v", e, ok)
	}
	if out, err := intent.Note(bg, a.env, "x-1", "more\n\nNEXT: land"); err != nil || out.Outcome != intent.OutcomeNoted {
		t.Fatalf("the holder must still hold it: %+v, %v", out, err)
	}
}

// The session's snapshot holds a stale intent; before its sync reaches the
// hold, the holder confirms a write the remote has not shown this sync. The
// sync leaves it rather than settle the newer entry against the older ref.
func TestSyncDoesNotDropAWriteConfirmedAfterItsSnapshot(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	old := liveSHA(t, a, "x-1")
	writeEntry(t, a.dir, "A", "x-1", runstate.Entry{Phase: runstate.PhaseHeld, SHA: old,
		Intended: "2222222222222222222222222222222222222222"})
	session := rigAt(t, a.dir, "A", bd)
	confirmed := runstate.Entry{Phase: runstate.PhaseHeld, SHA: "3333333333333333333333333333333333333333"}
	writeEntry(t, a.dir, "A", "x-1", confirmed)

	out, err := intent.Sync(bg, session.env, true)
	if err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	if e, ok := openStore(t, a.dir, "A").Entry("x-1"); !ok || e != confirmed {
		t.Fatalf("the holder's confirmed entry must stand: %+v, %v", e, ok)
	}
}

// While another bops process sharing the clone works on a bead, every other
// one leaves it alone: claim (plain, --force, --resume), note, land and
// release answer ref_contention (a note's text is kept at saved_to), sweep
// lists it as unknown, and sync defers the hold. The ref, the journal entry
// and the ledger do not change (bops-yph).
func TestCommandsLeaveABeadAnotherProcessIsWorkingOn(t *testing.T) {
	setup := func(t *testing.T) (*rig, *fakeBD, string, runstate.Entry) {
		remote, bd := bareRemote(t), newBD()
		bd.add("x-1")
		a := client(t, remote, "A", bd)
		mustClaim(t, a, "x-1")
		other := openStore(t, a.dir, "A") // another process: its own lock owner
		unlock, err := other.LockBead("x-1")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(unlock)
		e, _ := openStore(t, a.dir, "A").Entry("x-1")
		return rigAt(t, a.dir, "A", bd), bd, liveSHA(t, a, "x-1"), e
	}
	untouched := func(t *testing.T, r *rig, sha string, want runstate.Entry) {
		t.Helper()
		if liveSHA(t, r, "x-1") != sha {
			t.Error("the ref must stay")
		}
		if e, ok := openStore(t, r.dir, "A").Entry("x-1"); !ok || e != want {
			t.Errorf("entry = %+v, %v", e, ok)
		}
	}
	t.Run("claim", func(t *testing.T) {
		r, _, sha, want := setup(t)
		if _, err := intent.Claim(bg, r.env, "x-1", false); lock.CodeOf(err) != lock.CodeContention {
			t.Fatalf("want ref_contention, got %v", err)
		}
		untouched(t, r, sha, want)
	})
	t.Run("claim --force", func(t *testing.T) {
		r, _, sha, want := setup(t)
		out, err := intent.Claim(bg, r.env, "x-1", true)
		if lock.CodeOf(err) != lock.CodeContention || out == nil || out.Retry == "" {
			t.Fatalf("want ref_contention with retry advice, got %+v, %v", out, err)
		}
		untouched(t, r, sha, want)
	})
	t.Run("claim --resume", func(t *testing.T) {
		r, _, sha, want := setup(t)
		if _, err := intent.ClaimResume(bg, r.env, "x-1"); lock.CodeOf(err) != lock.CodeContention {
			t.Fatalf("want ref_contention, got %v", err)
		}
		untouched(t, r, sha, want)
	})
	t.Run("note", func(t *testing.T) {
		r, bd, sha, want := setup(t)
		bd.calls = nil
		out, err := intent.Note(bg, r.env, "x-1", "work\n\nNEXT: more")
		if lock.CodeOf(err) != lock.CodeContention || out == nil || out.SavedTo == "" {
			t.Fatalf("want ref_contention with the text saved, got %+v, %v", out, err)
		}
		if saved, _ := os.ReadFile(out.SavedTo); !strings.Contains(string(saved), "NEXT: more") {
			t.Errorf("saved text = %q", saved)
		}
		if bd.count("comments") != 0 || bd.count("heartbeat") != 0 {
			t.Errorf("a busy note must write nothing: %v", bd.calls)
		}
		untouched(t, r, sha, want)
	})
	t.Run("land", func(t *testing.T) {
		r, _, sha, want := setup(t)
		if _, err := intent.Land(bg, r.env, "x-1", intent.LandOpts{Ref: prRef, SHA: prSHA}); lock.CodeOf(err) != lock.CodeContention {
			t.Fatalf("want ref_contention, got %v", err)
		}
		untouched(t, r, sha, want)
	})
	t.Run("release", func(t *testing.T) {
		r, _, sha, want := setup(t)
		if _, err := intent.Release(bg, r.env, "x-1", "scope"); lock.CodeOf(err) != lock.CodeContention {
			t.Fatalf("want ref_contention, got %v", err)
		}
		untouched(t, r, sha, want)
	})
	t.Run("sync", func(t *testing.T) {
		r, bd, sha, want := setup(t)
		bd.calls = nil
		out, err := intent.Sync(bg, r.env, true)
		if err != nil || len(out.LostClaims) != 0 || bd.count("heartbeat") != 0 || strings.Join(out.Deferred, ",") != "x-1" {
			t.Fatalf("%+v, %v, %v", out, err, bd.calls)
		}
		untouched(t, r, sha, want)
	})
}

// sweep lists a landed bead another process is working on as unknown and
// leaves its ref and its ledger row alone (bops-yph).
func TestSweepLeavesABeadAnotherProcessIsWorkingOn(t *testing.T) {
	a, bd := landed(t)
	sha := liveSHA(t, a, "x-1")
	unlock, err := openStore(t, a.dir, "A").LockBead("x-1")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	out, err := intent.Sweep(bg, rigAt(t, a.dir, "A", bd).env, mergedForge{}, false)
	if err != nil || strings.Join(out.Unknown, ",") != "x-1" || len(out.Closed) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	if liveSHA(t, a, "x-1") != sha || bd.beads["x-1"].Status == "closed" {
		t.Error("a bead another process is working on must survive sweep")
	}
}

// sweep reads the refs before it takes a bead's lock. Another session in the
// same run that resumes the bead in that window moves its ref; sweep must see
// that under the lock and leave the bead, not delete it or drop the
// resumer's hold (bops-yph).
func TestSweepLeavesABeadResumedAfterItReadTheRefs(t *testing.T) {
	a, bd := landed(t)
	session := rigAt(t, a.dir, "A", bd)
	session.git.afterSeen = func() {
		if out, err := intent.ClaimResume(bg, a.env, "x-1"); err != nil || out.Outcome != intent.OutcomeClaimed {
			t.Fatalf("resume: %+v, %v", out, err)
		}
		bd.beads["x-1"].Labels = []string{"bops:landing"} // a stale replica's view
	}
	out, err := intent.Sweep(bg, session.env, mergedForge{}, false)
	if err != nil || strings.Join(out.Pending, ",") != "x-1" || len(out.Closed) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	sha := liveSHA(t, a, "x-1")
	if sha == "" || bd.beads["x-1"].Status == "closed" {
		t.Fatal("the resumed claim must survive sweep")
	}
	if e, ok := openStore(t, a.dir, "A").Entry("x-1"); !ok || e.SHA != sha || e.DeletePending {
		t.Fatalf("the resumer's hold must stand: %+v, %v", e, ok)
	}
}

// A writer pushed its intent after this sync fetched the refs, then died
// before confirming it, which freed its bead lock. Settling the intent
// against the ref fetched earlier would clear it and keep the old sha while
// the remote names the new one; sync reads the live ref instead (bops-yph).
func TestSyncReadsTheLiveRefForAWriteInFlight(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	old := liveSHA(t, a, "x-1")
	if out, err := intent.Note(bg, a.env, "x-1", "work\n\nNEXT: more"); err != nil || out.Outcome != intent.OutcomeNoted {
		t.Fatalf("note: %+v, %v", out, err)
	}
	moved := liveSHA(t, a, "x-1")
	// Rewind to the moment before that note's push landed.
	git(t, a.dir, "push", "-q", "-f", "origin", old+":refs/bops/claims/x-1")
	writeEntry(t, a.dir, "A", "x-1", runstate.Entry{Phase: runstate.PhaseHeld, SHA: old, Intended: moved})
	session := rigAt(t, a.dir, "A", bd)
	session.git.afterSeen = func() { git(t, a.dir, "push", "-q", "-f", "origin", moved+":refs/bops/claims/x-1") }

	out, err := intent.Sync(bg, session.env, true)
	if err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	if e, ok := openStore(t, a.dir, "A").Entry("x-1"); !ok || e.SHA != moved || e.Intended != "" {
		t.Fatalf("the write that landed must be adopted: %+v, %v", e, ok)
	}
}

// sweep reads the ledger before it takes a bead's lock. A bead another
// session resumed and gave back in that window has no hold and no ref left,
// but it is no longer a landing: sweep must not close it (bops-yph).
func TestSweepLeavesABeadResumedAndReleasedAfterItReadTheLedger(t *testing.T) {
	a, bd := landed(t)
	session := rigAt(t, a.dir, "A", bd)
	session.git.afterSeen = func() {
		if out, err := intent.ClaimResume(bg, a.env, "x-1"); err != nil || out.Outcome != intent.OutcomeClaimed {
			t.Fatalf("resume: %+v, %v", out, err)
		}
		if out, err := intent.Release(bg, a.env, "x-1", "scope"); err != nil || out.Outcome != intent.OutcomeReleased {
			t.Fatalf("release: %+v, %v", out, err)
		}
	}
	out, err := intent.Sweep(bg, session.env, mergedForge{}, false)
	if err != nil || len(out.Closed) != 0 || strings.Join(out.Pending, ",") != "x-1" {
		t.Fatalf("%+v, %v", out, err)
	}
	if bd.beads["x-1"].Status == "closed" {
		t.Fatal("a bead given back must stay open")
	}
}

// lockStore is the real store with LockBead answering err, as a file system
// with no locks, or a broken one, would.
type lockStore struct {
	*runstate.Store
	err error
}

func (s lockStore) LockBead(string) (func(), error) { return nil, s.err }

// Where file locks are missing, commands run as before and say so once.
func TestCommandsRunUnlockedWhereFileLocksAreMissing(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	bd.add("x-2")
	a := client(t, remote, "A", bd)
	a.env.Store = lockStore{a.store, runstate.ErrBeadLockUnsupported}
	for _, id := range []string{"x-1", "x-2"} {
		out := mustClaim(t, a, id)
		if strings.Count(strings.Join(out.Warnings, "\n"), "bead lock unavailable") != 1 {
			t.Fatalf("%s: want the warning once: %q", id, out.Warnings)
		}
	}
	out, err := intent.Sync(bg, a.env, true)
	if err != nil || len(out.Deferred) != 0 || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	if strings.Count(strings.Join(out.Warnings, "\n"), "bead lock unavailable") != 1 {
		t.Errorf("want the warning once for two holds: %q", out.Warnings)
	}
	if evs := lockEvents(t); len(evs) != 0 {
		t.Errorf("with no lock there is nothing to time: %+v", evs)
	}
}

// Any other failure to take the lock is reported, never read as a lost or
// finished claim: sync warns and keeps the hold, sweep returns the error.
func TestALockFailureIsReportedNotActedOn(t *testing.T) {
	a, bd := landed(t)
	broken := errors.New("state directory unreadable")
	r := rigAt(t, a.dir, "A", bd)
	r.env.Store = lockStore{r.store, broken}
	out, err := intent.Sweep(bg, r.env, mergedForge{}, false)
	if !errors.Is(err, broken) || strings.Join(out.Unknown, ",") != "x-1" || len(out.Closed) != 0 {
		t.Fatalf("sweep: %+v, %v", out, err)
	}

	remote, bd2 := bareRemote(t), newBD()
	bd2.add("x-2")
	b := client(t, remote, "B", bd2)
	mustClaim(t, b, "x-2")
	b.env.Store = lockStore{b.store, broken}
	bd2.calls = nil
	s, err := intent.Sync(bg, b.env, true)
	if err != nil || len(s.LostClaims) != 0 || bd2.count("heartbeat") != 0 || !strings.Contains(strings.Join(s.Warnings, "\n"), "x-2: state directory unreadable") {
		t.Fatalf("sync: %+v, %v", s, err)
	}
	if _, ok := openStore(t, b.dir, "B").Entry("x-2"); !ok {
		t.Fatal("the hold must stay")
	}
}

// A command waits a little for a bead another process is working on.
func TestACommandWaitsForABusyBead(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	unlock, err := openStore(t, a.dir, "A").LockBead("x-1")
	if err != nil {
		t.Fatal(err)
	}
	a.env.BeadWait = time.Minute
	a.env.Sleep = func(time.Duration) { unlock() } // the other process finishes
	mustClaim(t, a, "x-1")
}

// session-start passes on the holds its sync left for later.
func TestSessionStartReportsDeferredHolds(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	unlock, err := openStore(t, a.dir, "A").LockBead("x-1")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	out, err := intent.SessionStart(bg, rigAt(t, a.dir, "A", bd).env)
	if err != nil || strings.Join(out.Deferred, ",") != "x-1" {
		t.Fatalf("%+v, %v", out, err)
	}
}

// A landing whose hold is not at the landing's sha (here a claim push in
// flight, whose entry has no sha yet, which nothing settles before sweep) is
// not swept.
func TestSweepLeavesABeadWithAnIntentInFlight(t *testing.T) {
	a, bd := landed(t)
	sha := liveSHA(t, a, "x-1")
	writeEntry(t, a.dir, "A", "x-1", runstate.Entry{Phase: runstate.PhasePushing, Intended: "2222222222222222222222222222222222222222"})
	out, err := intent.Sweep(bg, rigAt(t, a.dir, "A", bd).env, mergedForge{}, false)
	if err != nil || strings.Join(out.Pending, ",") != "x-1" || liveSHA(t, a, "x-1") != sha || bd.beads["x-1"].Status == "closed" {
		t.Fatalf("%+v, %v", out, err)
	}
	// A write that is neither the hold's landing nor the landing itself is
	// another claim of the bead: hold_changed, with no write_in_flight warning.
	if len(out.Warnings) != 0 || len(eventsAt(t, "hold_changed")) != 1 || len(eventsAt(t, "write_in_flight")) != 0 {
		t.Errorf("want hold_changed and no warning: %+v", out)
	}
}

// With no landing ref left, a bead still labelled bops:landing whose hold has
// a write in flight is left as before: the write is not the landing's, so it
// is hold_changed, never write_in_flight, and never closed.
func TestSweepLeavesALabelledLandingWithNoRefWhoseHoldHasAWriteInFlight(t *testing.T) {
	a, bd := landed(t)
	sha := liveSHA(t, a, "x-1")
	if res, err := a.env.Lock.Delete(bg, "x-1", sha); err != nil || res.Outcome != lock.Gone {
		t.Fatal(res, err)
	}
	if !slices.Contains(bd.beads["x-1"].Labels, "bops:landing") {
		t.Fatalf("want the landing label: %v", bd.beads["x-1"].Labels)
	}
	writeEntry(t, a.dir, "A", "x-1", runstate.Entry{Phase: runstate.PhasePushing, Intended: "2222222222222222222222222222222222222222"})
	out, err := intent.Sweep(bg, rigAt(t, a.dir, "A", bd).env, mergedForge{}, false)
	if err != nil || strings.Join(out.Pending, ",") != "x-1" || len(out.Warnings) != 0 || bd.beads["x-1"].Status == "closed" {
		t.Fatalf("%+v, %v", out, err)
	}
	if len(eventsAt(t, "hold_changed")) != 1 || len(eventsAt(t, "write_in_flight")) != 0 {
		t.Errorf("want hold_changed only: %+v", allEvents(t))
	}
}

// A landing whose hold is at the landing's sha but has a write in flight (a
// refresh killed as it pushed) is not swept while that write is unsettled:
// here the read that would settle it fails, though the remote is back by the
// time sweep would delete the ref, so only the hold's Intended stops it. The
// refresh's commit is a held claim in this clone, or no longer here. So is
// one whose hold is still at its claim and whose write in flight is the
// landing itself (its push landed and its reply was lost). Sweep warns,
// naming the write, and logs write_in_flight, not hold_changed.
func TestSweepLeavesALandingWhoseWriteInFlightCouldNotBeSettled(t *testing.T) {
	for _, tc := range []string{"commit here", "commit gone", "landing in flight"} {
		t.Run(tc, func(t *testing.T) {
			remote, bd := bareRemote(t), newBD()
			bd.add("x-1")
			a := client(t, remote, "A", bd)
			mustClaim(t, a, "x-1")
			claim := liveSHA(t, a, "x-1") // a held claim commit of this clone
			landAndFinish(t, a, "x-1")
			sha := liveSHA(t, a, "x-1")
			hold, intended := sha, claim
			switch tc {
			case "commit gone":
				intended = "2222222222222222222222222222222222222222"
			case "landing in flight":
				hold, intended = claim, sha
			}
			writeEntry(t, a.dir, "A", "x-1", runstate.Entry{Phase: runstate.PhaseHeld, SHA: hold, Intended: intended})
			r := rigAt(t, a.dir, "A", bd)
			r.git.afterSeen = func() { r.git.offline = true }   // the settling read fails
			r.git.beforePush = func() { r.git.offline = false } // a ref delete would land
			out, err := intent.Sweep(bg, r.env, mergedForge{}, false)
			// One warning, from the hold check, not a failed finishRelease: it
			// names the unsettled write and what settles it.
			if err != nil || strings.Join(out.Pending, ",") != "x-1" || len(out.Closed) != 0 || len(out.Warnings) != 1 || bd.beads["x-1"].Status == "closed" {
				t.Fatalf("%+v, %v", out, err)
			}
			if w := out.Warnings[0]; !strings.HasPrefix(w, "x-1: its hold has a write in flight (to "+intended+")") || !strings.Contains(w, "bops sync settles it once the remote is reachable, and a later sweep then closes the landing") {
				t.Errorf("warning = %q", w)
			}
			if evs := eventsAt(t, "write_in_flight"); len(evs) != 1 || evs[0].Command != "sweep" || evs[0].Bead != "x-1" || evs[0].Outcome != "deferred" || evs[0].SHA != sha {
				t.Errorf("write_in_flight events = %+v", evs)
			}
			if evs := eventsAt(t, "hold_changed"); len(evs) != 0 {
				t.Errorf("the hold did not change: %+v", evs)
			}
			if liveSHA(t, a, "x-1") != sha {
				t.Error("the landing ref must stay")
			}
			if e, ok := openStore(t, a.dir, "A").Entry("x-1"); !ok || e.SHA != hold || e.Intended != intended {
				t.Errorf("the hold must be kept as it was: %+v", e)
			}
		})
	}
}

// A hold its holder released after sync read the holds is left alone.
func TestSyncLeavesAHoldReleasedAfterItsSnapshot(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	session := rigAt(t, a.dir, "A", bd)
	if out, err := intent.Release(bg, a.env, "x-1", "scope"); err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatal(out, err)
	}
	status := bd.beads["x-1"].Status
	out, err := intent.Sync(bg, session.env, true)
	if err != nil || len(out.LostClaims) != 0 || strings.Join(out.Deferred, ",") != "x-1" || bd.beads["x-1"].Status != status {
		t.Fatalf("%+v, %v", out, err)
	}
}

// A hold whose release never finished deleting its ref is a release in
// progress, not a claim: every command finishes the delete first, as sync
// would. claim then claims afresh; land, release and note find the bead no
// longer held, and none takes it back (bops-yph).
func TestCommandsFinishAReleaseWhoseDeleteNeverFinished(t *testing.T) {
	setup := func(t *testing.T) (*rig, *fakeBD) {
		remote, bd := bareRemote(t), newBD()
		bd.add("x-1")
		a := client(t, remote, "A", bd)
		mustClaim(t, a, "x-1")
		e, _ := openStore(t, a.dir, "A").Entry("x-1")
		e.DeletePending, e.DeleteRun, e.DeleteSHA = true, "A", e.SHA // this hold's own release asked for it
		writeEntry(t, a.dir, "A", "x-1", e)
		// The release had already given the bead back on the ledger.
		bd.beads["x-1"].Status, bd.beads["x-1"].Assignee, bd.beads["x-1"].Labels = "open", "", nil
		return rigAt(t, a.dir, "A", bd), bd
	}
	gone := func(t *testing.T, r *rig) {
		t.Helper()
		if liveSHA(t, r, "x-1") != "" {
			t.Error("the release's delete must be finished")
		}
		if _, ok := openStore(t, r.dir, "A").Entry("x-1"); ok {
			t.Error("the hold must be gone")
		}
	}
	t.Run("claim", func(t *testing.T) {
		r, _ := setup(t)
		out := mustClaim(t, r, "x-1")
		if e, ok := openStore(t, r.dir, "A").Entry("x-1"); !ok || e.DeletePending || e.SHA != liveSHA(t, r, "x-1") || out.Outcome != intent.OutcomeClaimed {
			t.Fatalf("want a fresh claim: %+v, %+v", out, e)
		}
	})
	t.Run("land", func(t *testing.T) {
		r, _ := setup(t)
		out, err := intent.Land(bg, r.env, "x-1", intent.LandOpts{Ref: prRef, SHA: prSHA})
		if err != nil || out.Outcome != intent.OutcomeRefused {
			t.Fatalf("%+v, %v", out, err)
		}
		gone(t, r)
	})
	t.Run("release done", func(t *testing.T) {
		r, bd := setup(t)
		markLanded(bd.beads["x-1"])
		out, err := intent.ReleaseWithText(bg, r.env, "x-1", "done", "shipped")
		if err != nil || out.Outcome != intent.OutcomeRefused || out.SavedTo == "" {
			t.Fatalf("%+v, %v", out, err)
		}
		gone(t, r)
	})
	t.Run("note", func(t *testing.T) {
		r, _ := setup(t)
		out, err := intent.Note(bg, r.env, "x-1", "work\n\nNEXT: more")
		if err != nil || out.Outcome != intent.OutcomeRefused || out.SavedTo == "" {
			t.Fatalf("%+v, %v", out, err)
		}
		gone(t, r)
	})
}

// A release that could not run keeps its text.
func TestReleaseKeepsItsTextWhenItCannotRun(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	unlock, err := openStore(t, a.dir, "A").LockBead("x-1")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	out, err := intent.ReleaseWithText(bg, a.env, "x-1", "blocked", "waiting on the API key")
	if lock.CodeOf(err) != lock.CodeContention || out.SavedTo == "" {
		t.Fatalf("%+v, %v", out, err)
	}
	if b, _ := os.ReadFile(out.SavedTo); string(b) != "waiting on the API key" {
		t.Errorf("saved = %q", b)
	}
}

// inFlight leaves x-1 claimed by a with a note's write in flight: the journal
// intends `moved` while the remote is back at the claim's first sha.
func inFlight(t *testing.T) (a *rig, bd *fakeBD, old, moved string) {
	t.Helper()
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a = client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	old = liveSHA(t, a, "x-1")
	if out, err := intent.Note(bg, a.env, "x-1", "work\n\nNEXT: more"); err != nil || out.Outcome != intent.OutcomeNoted {
		t.Fatalf("note: %+v, %v", out, err)
	}
	moved = liveSHA(t, a, "x-1")
	git(t, a.dir, "push", "-q", "-f", "origin", old+":refs/bops/claims/x-1")
	writeEntry(t, a.dir, "A", "x-1", runstate.Entry{Phase: runstate.PhaseHeld, SHA: old, Intended: moved})
	return a, bd, old, moved
}

// A write in flight is settled only against a ref sync could read: when it
// cannot, the hold is kept as it is and the next sync tries again.
func TestSyncKeepsAWriteInFlightWhenTheLiveReadFails(t *testing.T) {
	a, bd, old, moved := inFlight(t)
	session := rigAt(t, a.dir, "A", bd)
	session.git.afterSeen = func() { session.git.offline = true }
	bd.calls = nil
	out, err := intent.Sync(bg, session.env, true)
	if err != nil || len(out.LostClaims) != 0 || bd.count("heartbeat") != 0 || !strings.Contains(strings.Join(out.Warnings, "\n"), "x-1:") {
		t.Fatalf("%+v, %v", out, err)
	}
	if e, _ := openStore(t, a.dir, "A").Entry("x-1"); e.SHA != old || e.Intended != moved {
		t.Fatalf("the hold must be kept as it was: %+v", e)
	}
}

// A claim deleted after sync fetched is lost, read from the live ref.
func TestSyncFindsAWriteInFlightWhoseRefWasDeleted(t *testing.T) {
	a, bd, _, _ := inFlight(t)
	session := rigAt(t, a.dir, "A", bd)
	session.git.afterSeen = func() { git(t, a.dir, "push", "-q", "origin", ":refs/bops/claims/x-1") }
	out, err := intent.Sync(bg, session.env, true)
	if err != nil || strings.Join(out.LostClaims, ",") != "x-1" {
		t.Fatalf("%+v, %v", out, err)
	}
	if _, ok := openStore(t, a.dir, "A").Entry("x-1"); ok {
		t.Fatal("a lost claim's hold must go")
	}
}

// A release --reason done that pushed its landing and died before dropping
// its hold leaves a landing, not a claim: sync drops the hold rather than
// display the bead as held.
func TestSyncDropsAHoldWhoseWriteInFlightWasALanding(t *testing.T) {
	a, bd := landed(t)
	landing := git(t, a.dir, "ls-remote", "origin", "refs/bops/claims/x-1")[:40]
	if out, err := intent.ClaimResume(bg, a.env, "x-1"); err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatal(out, err)
	}
	resumed := liveSHA(t, a, "x-1")
	git(t, a.dir, "push", "-q", "-f", "origin", resumed+":refs/bops/claims/x-1")
	writeEntry(t, a.dir, "A", "x-1", runstate.Entry{Phase: runstate.PhaseHeld, SHA: resumed, Intended: landing})
	session := rigAt(t, a.dir, "A", bd)
	session.git.afterSeen = func() { git(t, a.dir, "push", "-q", "-f", "origin", landing+":refs/bops/claims/x-1") }
	out, err := intent.Sync(bg, session.env, true)
	if err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	// The release's display may be owed: the hold stays, release pending,
	// until a sync that pushes finishes it.
	if e, ok := openStore(t, a.dir, "A").Entry("x-1"); !ok || !e.Given() {
		t.Fatalf("entry = %+v, %v; want a release pending, not a claim", e, ok)
	}
	if out, err := intent.Sync(bg, rigAt(t, a.dir, "A", bd).env, false); err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	if _, ok := openStore(t, a.dir, "A").Entry("x-1"); ok {
		t.Fatal("a landing is not a hold")
	}
	if liveSHA(t, a, "x-1") != landing {
		t.Fatal("the landing must stay for sweep")
	}
}

// A command's wait for a busy bead ends: it answers ref_contention.
func TestACommandStopsWaitingForABeadThatStaysBusy(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	unlock, err := openStore(t, a.dir, "A").LockBead("x-1")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	polls := 0
	a.env.BeadWait = 50 * time.Millisecond
	a.env.Sleep = func(time.Duration) { polls++; time.Sleep(time.Millisecond) }
	start := time.Now()
	if _, err := intent.Claim(bg, a.env, "x-1", false); lock.CodeOf(err) != lock.CodeContention || polls == 0 {
		t.Fatalf("want ref_contention after polling, got %v after %d polls", err, polls)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("the wait did not end")
	}
}

// A release that is refused keeps its text too.
func TestAReleaseThatIsRefusedKeepsItsText(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	out, err := intent.ReleaseWithText(bg, a.env, "x-1", "blocked", "waiting on the API key")
	if err != nil || out.Outcome != intent.OutcomeRefused || out.SavedTo == "" {
		t.Fatalf("%+v, %v", out, err)
	}
}

// lockEvents reads every bead_lock event this test's clones logged.
func lockEvents(t *testing.T) []runstate.Event {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(os.Getenv("XDG_STATE_HOME"), "bops", "*", "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var out []runstate.Event
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			var ev runstate.Event
			if json.Unmarshal([]byte(line), &ev) == nil && ev.Step == "bead_lock" {
				out = append(out, ev)
			}
		}
	}
	return out
}

// Each command logs how long it held a bead's lock, and how long it waited
// for one it gave up on, so the wait can be sized from data (bops-7uu).
func TestCommandsLogHowLongTheyHeldTheBeadLock(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	bd.add("x-2")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	var released *runstate.Event
	for _, ev := range lockEvents(t) {
		if ev.Command == "claim" && ev.Bead == "x-1" && ev.Outcome == "released" {
			released = &ev
		}
	}
	if released == nil || released.WaitedMS == nil || released.HeldMS == nil {
		t.Fatalf("want claim's lock times logged, zeros included, got %+v", lockEvents(t))
	}

	unlock, err := openStore(t, a.dir, "A").LockBead("x-2")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	a.env.BeadWait = 30 * time.Millisecond
	a.env.Sleep = func(time.Duration) { time.Sleep(5 * time.Millisecond) }
	if _, err := intent.Claim(bg, a.env, "x-2", false); lock.CodeOf(err) != lock.CodeContention {
		t.Fatalf("want ref_contention, got %v", err)
	}
	for _, ev := range lockEvents(t) {
		if ev.Command == "claim" && ev.Bead == "x-2" && ev.Outcome == "busy" && ev.WaitedMS != nil && *ev.WaitedMS >= 30 {
			return
		}
	}
	t.Fatalf("want the wait logged, got %+v", lockEvents(t))
}

// sync and sweep, which never wait, log a busy bead as deferred, not busy.
func TestSyncAndSweepLogABusyBeadAsDeferred(t *testing.T) {
	a, bd := landed(t) // x-1 is a landing, for sweep
	bd.add("x-2")
	mustClaim(t, a, "x-2") // a hold, for sync and session-start
	for _, id := range []string{"x-1", "x-2"} {
		unlock, err := openStore(t, a.dir, "A").LockBead(id)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
	}
	r := rigAt(t, a.dir, "A", bd)
	if _, err := intent.Sweep(bg, r.env, mergedForge{}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := intent.Sync(bg, r.env, true); err != nil {
		t.Fatal(err)
	}
	if _, err := intent.SessionStart(bg, r.env); err != nil {
		t.Fatal(err)
	}
	for _, ev := range lockEvents(t) {
		if ev.Outcome == "busy" {
			t.Fatalf("a run that does not wait must not log busy: %+v", ev)
		}
	}
	for cmd, id := range map[string]string{"sweep": "x-1", "sync": "x-2", "session-start": "x-2"} {
		found := false
		for _, ev := range lockEvents(t) {
			if ev.Command == cmd && ev.Bead == id && ev.Outcome == "deferred" {
				found = true
			}
		}
		if !found {
			t.Errorf("want %s's deferral logged, got %+v", cmd, lockEvents(t))
		}
	}
}

// A command whose time runs out while it waits for a busy bead still answers
// ref_contention, coded and retryable, and logs the cut-short wait as timeout
// rather than busy (bops-7uu).
func TestACommandOutOfTimeWhileWaitingLogsTimeout(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	unlock, err := openStore(t, a.dir, "A").LockBead("x-1")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithCancel(bg)
	a.env.BeadWait = time.Minute
	a.env.Sleep = func(time.Duration) { cancel() }
	out, err := intent.Claim(ctx, a.env, "x-1", false)
	if lock.CodeOf(err) != lock.CodeContention || out == nil || out.Retry == "" {
		t.Fatalf("want coded ref_contention with retry advice, got %+v, %v", out, err)
	}
	var outcomes []string
	for _, ev := range lockEvents(t) {
		outcomes = append(outcomes, ev.Outcome)
	}
	if strings.Join(outcomes, ",") != "timeout" {
		t.Fatalf("want one timeout line, got %v", outcomes)
	}
}

// Each command's lock lines carry its own name (bops-7uu).
func TestLockLinesNameTheirCommand(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	unlock, err := openStore(t, a.dir, "A").LockBead("x-1")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	a.env.BeadWait = time.Millisecond
	a.env.Sleep = func(time.Duration) { time.Sleep(time.Millisecond) }
	runs := map[string]func(){
		"claim --force":  func() { _, _ = intent.Claim(bg, a.env, "x-1", true) },
		"claim --resume": func() { _, _ = intent.ClaimResume(bg, a.env, "x-1") },
		"note":           func() { _, _ = intent.Note(bg, a.env, "x-1", "work\n\nNEXT: more") },
		"land":           func() { _, _ = intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: prRef, SHA: prSHA}) },
		"release":        func() { _, _ = intent.Release(bg, a.env, "x-1", "scope") },
	}
	for name, run := range runs {
		run()
		found := false
		for _, ev := range lockEvents(t) {
			if ev.Command == name && ev.Outcome == "busy" {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: no busy line under its name in %+v", name, lockEvents(t))
		}
	}
}

// A lock taken whose state then cannot be re-read is logged as such, and
// let go (bops-7uu).
func TestALockWhoseStateCannotBeReadIsLoggedAndLetGo(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	files, err := filepath.Glob(filepath.Join(os.Getenv("XDG_STATE_HOME"), "bops", "*", "state.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("state files: %v, %v", files, err)
	}
	good, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(files[0], []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := intent.Claim(bg, a.env, "x-1", false); err == nil {
		t.Fatal("a claim over an unreadable state file must fail")
	}
	evs := lockEvents(t)
	if len(evs) != 1 || evs[0].Outcome != "refresh_failed" || evs[0].WaitedMS == nil || evs[0].HeldMS == nil {
		t.Fatalf("want one refresh_failed line with both times, got %+v", evs)
	}
	if err := os.WriteFile(files[0], good, 0o600); err != nil {
		t.Fatal(err)
	}
	again, err := openStore(t, a.dir, "A").LockBead("x-1")
	if err != nil {
		t.Fatalf("the lock must be let go: %v", err)
	}
	again()
}

// clientOn is client on a named machine. The machine is fixed when the run is
// created (BOPS_MACHINE, else the hostname) and kept in state.json, as in use.
func clientOn(t *testing.T, remote, run string, bd *fakeBD, machine string) *rig {
	t.Helper()
	t.Setenv("BOPS_MACHINE", machine)
	return client(t, remote, run, bd)
}

// pairOn is pair with A and B on the named machines.
func pairOn(t *testing.T, id, ma, mb string) (a, b *rig, bdA, bdB *fakeBD) {
	t.Helper()
	remote := bareRemote(t)
	bdA, bdB = newBD(), newBD()
	bdA.add(id)
	bdB.add(id)
	return clientOn(t, remote, "A", bdA, ma), clientOn(t, remote, "B", bdB, mb), bdA, bdB
}

// A person carries their own held bead from laptop to desktop with claim
// --resume; the laptop finds out the way a displaced holder does (bops-xwr).
func TestResumeMovesAHeldBeadToAnotherMachine(t *testing.T) {
	a, b, _, bdB := pairOn(t, "x-1", "laptop", "desktop")
	mustClaim(t, a, "x-1")
	if ref, _ := a.env.Lock.Read(bg, "x-1"); ref == nil || ref.Machine != "laptop" {
		t.Fatalf("ref = %+v", ref)
	}
	n := bdB.beads["x-1"] // B's replica has pulled A's claim
	n.Assignee, n.Status, n.Labels = "tester", "in_progress", []string{"run:A"}

	out, err := intent.ClaimResume(bg, b.env, "x-1")
	if err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("%+v, %v", out, err)
	}
	ref, err := b.env.Lock.Read(bg, "x-1")
	if err != nil || ref.Run != "B" || ref.State != lock.StateHeld || ref.Machine != "desktop" {
		t.Fatalf("ref = %+v, %v", ref, err)
	}
	if !slices.Contains(n.Labels, "run:B") || slices.Contains(n.Labels, "run:A") || n.Status != "in_progress" {
		t.Errorf("ledger = %+v", n)
	}
	if !strings.Contains(strings.Join(n.Comments, ";"), "resumed=A") {
		t.Errorf("comments = %v", n.Comments)
	}

	note, err := intent.Note(bg, a.env, "x-1", "late\n\nNEXT: x")
	if err != nil || note.Outcome != intent.OutcomeLost || note.SavedTo == "" {
		t.Errorf("laptop note = %+v, %v", note, err)
	}
	if again, err := intent.ClaimResume(bg, b.env, "x-1"); err != nil || again.Outcome != intent.OutcomeHeld {
		t.Errorf("second resume = %+v, %v", again, err)
	}
}

// The laptop's next sync, not only its next write, tells it the bead moved.
func TestResumedFromAnotherMachineIsALostClaim(t *testing.T) {
	a, b, _, bdB := pairOn(t, "x-1", "laptop", "desktop")
	mustClaim(t, a, "x-1")
	n := bdB.beads["x-1"]
	n.Assignee, n.Status, n.Labels = "tester", "in_progress", []string{"run:A"}
	if out, err := intent.ClaimResume(bg, b.env, "x-1"); err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("%+v, %v", out, err)
	}
	out, err := intent.Sync(bg, a.env, false)
	if err != nil || !slices.Contains(out.LostClaims, "x-1") {
		t.Fatalf("sync = %+v, %v", out, err)
	}
	if _, held := a.env.Run.Held["x-1"]; held {
		t.Error("laptop still journals the hold")
	}
}

func TestResumeOfAHeldBeadIsRefused(t *testing.T) {
	cases := []struct {
		name               string
		holder, taker      string // machines
		actor              string
		holderWritesNoMach bool
	}{
		{name: "same machine", holder: "laptop", taker: "laptop"},
		{name: "another actor", holder: "laptop", taker: "desktop", actor: "someone-else"},
		{name: "ref from an older bops", holder: "laptop", taker: "desktop", holderWritesNoMach: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a, b, _, _ := pairOn(t, "x-1", c.holder, c.taker)
			if c.holderWritesNoMach {
				a.env.Lock.Machine = ""
			}
			if c.actor != "" {
				b.env.Run.Actor = c.actor
			}
			mustClaim(t, a, "x-1")
			out, err := intent.ClaimResume(bg, b.env, "x-1")
			if err != nil || out.Outcome != intent.OutcomeRefused || out.Holder == nil || out.Holder.Run != "A" {
				t.Fatalf("%+v, %v", out, err)
			}
			if ref, _ := b.env.Lock.Read(bg, "x-1"); ref == nil || ref.Run != "A" {
				t.Errorf("ref moved: %+v", ref)
			}
		})
	}
}

// Two machines resuming one held bead at once. The lease lets one write win
// each round; a resume that reads the ref after the other won takes it in
// turn, as a deliberate move would. Either way the ref ends naming one run,
// and every other run that was told claimed learns at its sync that it lost.
func TestConcurrentResumesLeaveOneHolder(t *testing.T) {
	remote := bareRemote(t)
	bds := []*fakeBD{newBD(), newBD(), newBD()}
	for _, bd := range bds {
		bd.add("x-1")
	}
	a := clientOn(t, remote, "A", bds[0], "laptop")
	mustClaim(t, a, "x-1")
	takers := []*rig{clientOn(t, remote, "B", bds[1], "desktop"), clientOn(t, remote, "C", bds[2], "server")}
	outs := make([]*intent.ClaimOut, len(takers))
	var wg sync.WaitGroup
	for i, r := range takers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			outs[i], _ = intent.ClaimResume(bg, r.env, "x-1")
		}()
	}
	wg.Wait()
	ref, err := a.env.Lock.Read(bg, "x-1")
	if err != nil || ref == nil || (ref.Run != "B" && ref.Run != "C") {
		t.Fatalf("ref = %+v, %v; outs %+v %+v", ref, err, outs[0], outs[1])
	}
	for i, r := range takers {
		if outs[i] == nil || r.env.Run.ID == ref.Run {
			continue
		}
		switch outs[i].Outcome {
		case intent.OutcomeLost:
		case intent.OutcomeClaimed:
			out, err := intent.Sync(bg, r.env, false)
			if err != nil || !slices.Contains(out.LostClaims, "x-1") {
				t.Errorf("%s was displaced but sync says %+v, %v", r.env.Run.ID, out, err)
			}
		default:
			t.Errorf("%s: %+v", r.env.Run.ID, outs[i])
		}
	}
}

// A claim carries generation 1 and claim --force writes 2. The holder it
// superseded cannot land, note or release: each answers lost, names the
// later generation, and writes nothing to the ledger.
func TestForcedHolderIsFencedByTheLaterGeneration(t *testing.T) {
	for _, cmd := range []string{"land", "note", "release"} {
		t.Run(cmd, func(t *testing.T) {
			a, b, bdA, _ := pair(t, "x-1")
			if out := mustClaim(t, a, "x-1"); out.Generation != 1 {
				t.Fatalf("first claim generation = %d", out.Generation)
			}
			later(b, 3*time.Hour)
			if out := mustForce(t, b, "x-1"); out.Generation != 2 {
				t.Fatalf("forced claim generation = %d", out.Generation)
			}
			bdA.calls = nil
			var outcome string
			var holder *intent.Holder
			switch cmd {
			case "land":
				out, err := intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: "https://github.com/o/r/pull/1", SHA: "abc1234"})
				if err != nil {
					t.Fatal(err)
				}
				outcome, holder = out.Outcome, out.Holder
				if len(bdA.beads["x-1"].Metadata) != 0 {
					t.Errorf("superseded holder landed: %s", bdA.beads["x-1"].Metadata)
				}
			case "note":
				out, err := intent.Note(bg, a.env, "x-1", "late work\n\nNEXT: none")
				if err != nil {
					t.Fatal(err)
				}
				outcome, holder = out.Outcome, out.Holder
				_ = os.Remove(out.SavedTo)
			case "release":
				out, err := intent.Release(bg, a.env, "x-1", "scope")
				if err != nil {
					t.Fatal(err)
				}
				outcome, holder = out.Outcome, out.Holder
			}
			if outcome != intent.OutcomeLost || holder == nil || holder.Run != "B" || holder.Generation != 2 {
				t.Fatalf("outcome = %s, holder = %+v", outcome, holder)
			}
			if bdA.wrote("x-1") {
				t.Errorf("superseded holder wrote: %v", bdA.calls)
			}
			if _, ok := a.store.Entry("x-1"); ok {
				t.Error("hold should be dropped")
			}
		})
	}
}

// sync names the run that forced a lost claim, with its later generation, in
// lost_claims_detail beside lost_claims; session-start gives the generation
// only, leaving the ref's free-text actor and run out of an agent's context.
func TestSyncNamesTheLaterGenerationOfALostClaim(t *testing.T) {
	force := func(t *testing.T) *rig {
		a, b, _, _ := pair(t, "x-1")
		mustClaim(t, a, "x-1")
		later(b, 3*time.Hour)
		mustForce(t, b, "x-1")
		return a
	}
	t.Run("sync", func(t *testing.T) {
		out, err := intent.Sync(bg, force(t).env, false)
		if err != nil {
			t.Fatal(err)
		}
		d := out.LostClaimsDetail
		if !slices.Equal(out.LostClaims, intent.IDList{"x-1"}) || len(d) != 1 || d[0].ID != "x-1" || d[0].Holder == nil ||
			d[0].Holder.Run != "B" || d[0].Holder.Generation != 2 {
			t.Errorf("lost_claims = %v, detail = %+v", out.LostClaims, d)
		}
	})
	t.Run("session-start", func(t *testing.T) {
		out, err := intent.SessionStart(bg, force(t).env)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(out.LostClaims, intent.IDList{"x-1"}) || !slices.Equal(out.LostClaimsDetail, []intent.LostGeneration{{ID: "x-1", Generation: 2}}) {
			t.Errorf("lost_claims = %v, detail = %+v", out.LostClaims, out.LostClaimsDetail)
		}
		if b, _ := json.Marshal(out); strings.Contains(string(b), `"run":"B"`) {
			t.Errorf("session-start names the holder's run: %s", b)
		}
	})
}

// A done release whose ledger push failed keeps its hold release pending;
// when sync finds its ref taken meanwhile, lost_claims_detail names the run
// that took it, with that ref's generation.
func TestSyncNamesTheHolderOfAReleasePendingLostClaim(t *testing.T) {
	a, b, bdA, _ := pair(t, "x-1")
	down := donePushFails(t, a, bdA)
	if _, err := b.env.Lock.Read(bg, "x-1"); err != nil { // B has A's ref commit, so its takeover counts from it
		t.Fatal(err)
	}
	takeOver(t, b, "x-1")
	*down = false
	out, err := intent.Sync(bg, a.env, false)
	if err != nil || !slices.Equal(out.LostClaims, intent.IDList{"x-1"}) {
		t.Fatalf("%+v, %v", out, err)
	}
	if d := out.LostClaimsDetail; len(d) != 1 || d[0].ID != "x-1" || d[0].Holder == nil || d[0].Holder.Run != "B" || d[0].Holder.Generation != 2 {
		t.Errorf("detail = %+v", d)
	}
}

// The same, when the ref is gone rather than taken: the lost claim has no
// holder, not an empty one.
func TestSyncReleasePendingLostClaimWithRefGoneHasNoHolder(t *testing.T) {
	a, b, bdA, _ := pair(t, "x-1")
	down := donePushFails(t, a, bdA)
	git(t, b.dir, "push", "-q", "--no-verify", "origin", ":refs/bops/claims/x-1")
	*down = false
	out, err := intent.Sync(bg, a.env, false)
	if err != nil || !slices.Equal(out.LostClaims, intent.IDList{"x-1"}) {
		t.Fatalf("%+v, %v", out, err)
	}
	if d := out.LostClaimsDetail; len(d) != 1 || d[0].ID != "x-1" || d[0].Holder != nil {
		t.Errorf("detail = %+v, want x-1 with no holder", d)
	}
}

// claim --resume from another machine is a takeover by another run: it writes
// the next generation, and the run it displaced answers lost naming it.
func TestResumeWritesTheNextGeneration(t *testing.T) {
	remote := bareRemote(t)
	bdA, bdB := newBD(), newBD()
	bdA.add("x-1")
	bdB.add("x-1")
	a := clientOn(t, remote, "A", bdA, "laptop")
	if out := mustClaim(t, a, "x-1"); out.Generation != 1 {
		t.Fatalf("claim generation = %d", out.Generation)
	}
	b := clientOn(t, remote, "B", bdB, "desktop")
	out, err := intent.ClaimResume(bg, b.env, "x-1")
	if err != nil || out.Outcome != intent.OutcomeClaimed || out.Generation != 2 {
		t.Fatalf("resume: %+v, %v", out, err)
	}
	rel, err := intent.Release(bg, a.env, "x-1", "scope")
	if err != nil || rel.Outcome != intent.OutcomeLost || rel.Holder == nil || rel.Holder.Generation != 2 {
		t.Fatalf("displaced release: %+v, %v", rel, err)
	}
}

// doneReleased checks the ledger shows a done release by run: no assignee,
// no run label, the landing label, and one bops:released comment.
func doneReleased(t *testing.T, b *bead, run string) {
	t.Helper()
	n := 0
	for _, c := range b.Comments {
		if strings.HasPrefix(c, "bops:released run="+run+" reason=done ") {
			n++
		}
	}
	if b.Assignee != "" || slices.Contains(b.Labels, "run:"+run) || !slices.Contains(b.Labels, "bops:landing") || n != 1 {
		t.Errorf("ledger = %+v, %d released comments; want the done release shown once", b, n)
	}
}

// A done release whose ledger display write fails keeps the hold, release
// pending with its display owed, and sync writes and pushes the display.
func TestReleaseDoneWhoseDisplayFailsIsFinishedBySync(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	markLanded(bd.beads["x-1"])
	failing := true
	bd.fail = func(args []string) error {
		if failing && args[0] == "update" && slices.Contains(args, "bops:landing") {
			return errors.New("signal: terminated")
		}
		return nil
	}
	out, err := intent.ReleaseWithText(bg, a.env, "x-1", "done", "shipped")
	if err != nil || out.Outcome != intent.OutcomeReleased || !out.LedgerPending || out.SavedTo == "" ||
		!strings.Contains(strings.Join(out.Warnings, "\n"), "bops sync from this checkout writes and pushes it") {
		t.Fatalf("%+v, %v", out, err)
	}
	if e, ok := a.store.Entry("x-1"); !ok || !e.ReleasePending || !e.LedgerPending {
		t.Fatalf("journal = %+v, %v; want release pending with its display owed", e, ok)
	}
	if ref, err := a.env.Lock.Read(bg, "x-1"); err != nil || ref == nil || ref.State != lock.StateLanding {
		t.Fatalf("ref = %+v, %v", ref, err)
	}
	beats := bd.count("heartbeat")
	// sync --no-push leaves the display owed and says why.
	if s, err := intent.Sync(bg, a.env, true); err != nil || !strings.Contains(strings.Join(s.Warnings, "\n"), "release --reason done is not on the remote ledger yet") {
		t.Fatalf("sync --no-push: %+v, %v", s, err)
	}
	if e, ok := a.store.Entry("x-1"); !ok || !e.LedgerPending || strings.Contains(strings.Join(bd.beads["x-1"].Comments, "\n"), "bops:released") {
		t.Fatalf("journal = %+v, %v; ledger %+v", e, ok, bd.beads["x-1"])
	}
	// A sync while the write still fails keeps the record.
	if s, err := intent.Sync(bg, a.env, false); err != nil || len(s.LostClaims) != 0 {
		t.Fatalf("sync: %+v, %v", s, err)
	}
	if e, ok := a.store.Entry("x-1"); !ok || !e.LedgerPending {
		t.Fatalf("journal = %+v, %v; want the display still owed", e, ok)
	}

	failing = false
	pushes := bd.count("dolt push")
	s, err := intent.Sync(bg, a.env, false)
	if err != nil || len(s.LostClaims) != 0 {
		t.Fatalf("sync: %+v, %v", s, err)
	}
	doneReleased(t, bd.beads["x-1"], "A")
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept after sync finished the release")
	}
	if bd.count("dolt push") == pushes {
		t.Error("sync did not push the release")
	}
	if bd.count("heartbeat") != beats {
		t.Error("sync heartbeat a released bead")
	}
	if ref, err := a.env.Lock.Read(bg, "x-1"); err != nil || ref == nil || ref.State != lock.StateLanding {
		t.Errorf("ref = %+v, %v; the landing ref stays for sweep", ref, err)
	}
}

// A done release whose push fails keeps the hold, release pending, and sync
// pushes it without writing the display a second time. The same push
// publishes the claim display a claim left local.
func TestReleaseDonePushFailureIsPushedBySync(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	markLanded(bd.beads["x-1"])
	down := true
	var refAtPush []string
	pushFails(t, bd, a, "x-1", &down, &refAtPush)
	out, err := intent.Release(bg, a.env, "x-1", "done")
	if err != nil || out.Outcome != intent.OutcomeReleased || !out.LedgerPending ||
		!strings.Contains(strings.Join(out.Warnings, "\n"), "bops sync from this checkout pushes it") {
		t.Fatalf("%+v, %v", out, err)
	}
	if e, ok := a.store.Entry("x-1"); !ok || !e.ReleasePending || e.LedgerPending {
		t.Fatalf("journal = %+v, %v; want release pending, display written", e, ok)
	}
	if _, err := intent.Sync(bg, a.env, false); err == nil {
		t.Fatal("sync pushed through a down remote")
	}
	if s, err := intent.Sync(bg, a.env, true); err != nil || !strings.Contains(strings.Join(s.Warnings, "\n"), "release --reason done is not on the remote ledger yet") {
		t.Fatalf("sync --no-push: %+v, %v", s, err)
	}
	if _, ok := a.store.Entry("x-1"); !ok {
		t.Fatal("hold dropped before its push landed")
	}
	down = false
	if s, err := intent.Sync(bg, a.env, false); err != nil || len(s.LostClaims) != 0 {
		t.Fatalf("sync: %+v, %v", s, err)
	}
	doneReleased(t, bd.beads["x-1"], "A")
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept after its push landed")
	}
	if len(refAtPush) == 0 || liveSHA(t, a, "x-1") == "" {
		t.Errorf("pushes %v; landing ref %q", refAtPush, liveSHA(t, a, "x-1"))
	}
}

// The next command on the bead finishes it as sync would: a repeat of the
// release, which then finds its own record and answers replayed.
func TestReleaseDonePendingIsFinishedByTheNextCommand(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	markLanded(bd.beads["x-1"])
	failing := true
	bd.fail = func(args []string) error {
		if failing && args[0] == "comments" && args[1] == "add" && strings.HasPrefix(args[3], "bops:released") {
			return errors.New("signal: terminated")
		}
		return nil
	}
	if out, err := intent.Release(bg, a.env, "x-1", "done"); err != nil || !out.LedgerPending {
		t.Fatalf("%+v, %v", out, err)
	}
	failing = false
	out, err := intent.Release(bg, a.env, "x-1", "done")
	if err != nil || out.Outcome != intent.OutcomeReleased || !out.Replayed {
		t.Fatalf("%+v, %v", out, err)
	}
	doneReleased(t, bd.beads["x-1"], "A")
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept after the release finished")
	}
}

// doneDisplayFails claims and lands x-1, then releases it done while the
// release's ledger update fails, leaving the display owed. It returns a
// function that lets the update through again.
func doneDisplayFails(t *testing.T, a *rig, bd *fakeBD, text string) func() {
	t.Helper()
	mustClaim(t, a, "x-1")
	markLanded(bd.beads["x-1"])
	failing := true
	bd.fail = func(args []string) error {
		if failing && args[0] == "update" && slices.Contains(args, "bops:landing") {
			return errors.New("signal: terminated")
		}
		return nil
	}
	if out, err := intent.ReleaseWithText(bg, a.env, "x-1", "done", text); err != nil || !out.LedgerPending {
		t.Fatalf("%+v, %v", out, err)
	}
	return func() { failing = false }
}

// A repeat of a done release with text finishes the owed display with that
// text and its op id, so it answers replayed, not refused.
func TestReleaseDoneRepeatWithTextIsReplayed(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "shipped")()
	out, err := intent.ReleaseWithText(bg, a.env, "x-1", "done", "shipped")
	if err != nil || out.Outcome != intent.OutcomeReleased || !out.Replayed || out.SavedTo != "" {
		t.Fatalf("%+v, %v", out, err)
	}
	doneReleased(t, bd.beads["x-1"], "A")
	if c := bd.beads["x-1"].Comments; !strings.HasSuffix(c[len(c)-1], "op="+out.OpID+"\nshipped") {
		t.Errorf("comment = %q", c[len(c)-1])
	}
}

// Another run of the clone finishing the release writes it as the holder's.
func TestReleaseDoneFinishedByAnotherRunNamesTheHolder(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	git(t, a.dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, a.dir, "worktree", "add", "-q", wt, "-b", "wt")
	s := rigAt(t, wt, "SIB", bd)
	doneDisplayFails(t, s, bd, "")()
	main := rigAt(t, a.dir, "A", bd)
	if out, err := intent.Sync(bg, main.env, false); err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	doneReleased(t, bd.beads["x-1"], "SIB")
	if _, ok := main.store.Entry("x-1"); ok {
		t.Error("hold kept after sync finished the release")
	}
}

// strandedDoneDisplayFails has a sibling worktree's run claim and land x-1,
// removes that worktree, and has the main checkout's run A release the
// stranded hold done with text while the release's ledger update fails. It
// returns A's rig, the first release's answer, and a function that lets the
// update through again.
func strandedDoneDisplayFails(t *testing.T, bd *fakeBD, text string) (*rig, *intent.ReleaseOut, func()) {
	t.Helper()
	remote := bareRemote(t)
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	git(t, a.dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, a.dir, "worktree", "add", "-q", wt, "-b", "wt")
	mustClaim(t, rigAt(t, wt, "SIB", bd), "x-1")
	git(t, a.dir, "worktree", "remove", "--force", wt)
	markLanded(bd.beads["x-1"])
	failing := true
	bd.fail = func(args []string) error {
		if failing && args[0] == "update" && slices.Contains(args, "bops:landing") {
			return errors.New("signal: terminated")
		}
		return nil
	}
	main := rigAt(t, a.dir, "A", bd)
	out, err := intent.ReleaseWithText(bg, main.env, "x-1", "done", text)
	if err != nil || out.Outcome != intent.OutcomeReleased || !out.LedgerPending {
		t.Fatalf("%+v, %v", out, err)
	}
	if e, ok := main.store.Entry("x-1"); !ok || !e.LedgerPending || e.ReleaseRun != "A" || e.ReleaseOp != out.OpID {
		t.Fatalf("journal = %+v, %v; want the display owed as A's release", e, ok)
	}
	return main, out, func() { failing = false }
}

// A release of a stranded hold whose display sync finishes is written as the
// releasing run's, with its op, so its repeat answers replayed, not refused.
func TestStrandedDoneReleaseFinishedBySyncIsTheReleasingRuns(t *testing.T) {
	bd := newBD()
	a, first, finish := strandedDoneDisplayFails(t, bd, "shipped")
	finish()
	if out, err := intent.Sync(bg, a.env, false); err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	doneReleased(t, bd.beads["x-1"], "A")
	if c := bd.beads["x-1"].Comments; !strings.HasSuffix(c[len(c)-1], "op="+first.OpID) {
		t.Errorf("comment = %q; want the releasing run's op, without text", c[len(c)-1])
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept after sync finished the release")
	}
	out, err := intent.ReleaseWithText(bg, a.env, "x-1", "done", "shipped")
	if err != nil || out.Outcome != intent.OutcomeReleased || !out.Replayed ||
		!strings.Contains(strings.Join(out.Warnings, "\n"), "recorded earlier without this text") {
		t.Fatalf("%+v, %v", out, err)
	}
	doneReleased(t, bd.beads["x-1"], "A")
}

// Its repeat before sync finishes the display itself, with its op and text.
func TestStrandedDoneReleaseRepeatWritesItsText(t *testing.T) {
	bd := newBD()
	a, first, finish := strandedDoneDisplayFails(t, bd, "shipped")
	finish()
	out, err := intent.ReleaseWithText(bg, a.env, "x-1", "done", "shipped")
	if err != nil || out.Outcome != intent.OutcomeReleased || !out.Replayed || out.OpID != first.OpID {
		t.Fatalf("%+v, %v", out, err)
	}
	if w := strings.Join(out.Warnings, "\n"); strings.Contains(w, "without its text") {
		t.Errorf("warnings = %q", w)
	}
	doneReleased(t, bd.beads["x-1"], "A")
	if c := bd.beads["x-1"].Comments; !strings.HasSuffix(c[len(c)-1], "run=A reason=done op="+out.OpID+"\nshipped") {
		t.Errorf("comment = %q", c[len(c)-1])
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept after the release finished")
	}
}

// A repeat by the releasing run with other text finishes the display with
// that text and its own op, as for a hold of its own, and replays.
func TestStrandedDoneReleaseRepeatWithOtherTextWritesIt(t *testing.T) {
	bd := newBD()
	a, first, finish := strandedDoneDisplayFails(t, bd, "shipped")
	finish()
	out, err := intent.ReleaseWithText(bg, a.env, "x-1", "done", "other")
	if err != nil || out.Outcome != intent.OutcomeReleased || !out.Replayed || out.OpID == first.OpID || out.SavedTo != "" {
		t.Fatalf("%+v, %v", out, err)
	}
	doneReleased(t, bd.beads["x-1"], "A")
	if c := bd.beads["x-1"].Comments; !strings.HasSuffix(c[len(c)-1], "run=A reason=done op="+out.OpID+"\nother") {
		t.Errorf("comment = %q", c[len(c)-1])
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept after the release finished")
	}
}

// A textless done release whose display failed, repeated with text, writes
// that text rather than replay the textless record.
func TestDoneReleaseWithoutTextRepeatWithTextWritesIt(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "")()
	out, err := intent.ReleaseWithText(bg, a.env, "x-1", "done", "shipped")
	if err != nil || out.Outcome != intent.OutcomeReleased || !out.Replayed || out.SavedTo != "" {
		t.Fatalf("%+v, %v", out, err)
	}
	if c := bd.beads["x-1"].Comments; !strings.HasSuffix(c[len(c)-1], "op="+out.OpID+"\nshipped") {
		t.Errorf("comment = %q", c[len(c)-1])
	}
}

// A replay whose record lacks the repeat's text (a reused --op-id) saves it.
func TestReleaseReplayWithoutItsTextSavesIt(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	if out, err := intent.ReleaseOp(bg, a.env, "x-1", "scope", "", "op-1"); err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("%+v, %v", out, err)
	}
	out, err := intent.ReleaseOp(bg, a.env, "x-1", "scope", "more", "op-1")
	if err != nil || !out.Replayed || out.SavedTo == "" ||
		!strings.Contains(strings.Join(out.Warnings, "\n"), "recorded earlier without this text") {
		t.Fatalf("%+v, %v", out, err)
	}
}

// A hold sync marked owed without an op (the release stopped before marking
// it) is finished under the plain op, and a repeat with text still replays.
func TestDoneReleaseMarkedBySyncRepeatWithTextIsReplayed(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	markLanded(bd.beads["x-1"])
	if res, err := a.env.Lock.Replace(bg, "x-1", liveSHA(t, a, "x-1"), lock.StateLanding); err != nil || res.Outcome == lock.Lost {
		t.Fatalf("%+v, %v", res, err)
	}
	if out, err := intent.Sync(bg, a.env, false); err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	out, err := intent.ReleaseWithText(bg, a.env, "x-1", "done", "shipped")
	if err != nil || out.Outcome != intent.OutcomeReleased || !out.Replayed ||
		!strings.Contains(strings.Join(out.Warnings, "\n"), "recorded earlier without this text") {
		t.Fatalf("%+v, %v", out, err)
	}
	doneReleased(t, bd.beads["x-1"], "A")
}

// sweep on the same clone finishes the owed display before it closes the bead.
func TestSweepFinishesAPendingDoneReleaseFirst(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	finish := doneDisplayFails(t, a, bd, "")
	finish()
	// sweep closes a landing whose last landed record is this run's
	bd.beads["x-1"].Metadata = json.RawMessage(`{"bops":{"landed":[{"ref":"https://github.com/o/r/pull/1","sha":"abc1234","run":"A","at":"t"}]}}`)
	out, err := intent.Sweep(bg, a.env, mergedForge{}, false)
	if err != nil || strings.Join(out.Closed, ",") != "x-1" {
		t.Fatalf("%+v, %v", out, err)
	}
	b := bd.beads["x-1"]
	if b.Status != "closed" || b.Assignee != "" || slices.Contains(b.Labels, "run:A") ||
		!strings.Contains(strings.Join(b.Comments, "\n"), "bops:released run=A reason=done") {
		t.Errorf("ledger = %+v", b)
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept after sweep")
	}
}

// A landing ref gone because the bead was closed elsewhere (by sweep, or by
// hand and then gc deleted the ref) is no lost claim, and the display still
// owed is written without bops:landing, as when the ref is there.
func TestReleaseDonePendingWhoseBeadClosedIsNotALostClaim(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "")()
	git(t, a.dir, "push", "-q", "origin", "--delete", "refs/bops/claims/x-1")
	bd.beads["x-1"].Status = "closed"
	out, err := intent.Sync(bg, a.env, false)
	if err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
	closedReleased(t, bd.beads["x-1"], "A")
}

// A bead closed by hand while its done release still owed the display, its
// landing ref still there, gets the display without bops:landing: no
// assignee, no run label and the bops:released comment, so it no longer
// reads as claimed. bops:landing on a closed bead would never be taken off,
// as sweep reads in-progress beads only. sync drops the hold and leaves the
// ref, which gc then deletes.
func TestReleaseDonePendingWhoseBeadWasClosedByHandIsCleanedUp(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "shipped")()
	now := time.Now().UTC()
	n := bd.beads["x-1"]
	n.Status, n.Updated = "closed", now // what plain `bd close` leaves
	before := len(bd.calls)
	out, err := intent.Sync(bg, a.env, false)
	if err != nil || len(out.LostClaims) != 0 || strings.Contains(strings.Join(out.Warnings, "\n"), "x-1") {
		t.Fatalf("%+v, %v", out, err)
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
	noLandingAdded(t, bd, before, "x-1")
	closedReleased(t, n, "A")
	if strings.Contains(strings.Join(n.Comments, "\n"), "shipped") {
		t.Errorf("comments = %q; sync has no release text", n.Comments)
	}
	if ref, err := a.env.Lock.Read(bg, "x-1"); err != nil || ref == nil || ref.State != lock.StateLanding {
		t.Fatalf("ref = %+v, %v; the landing ref stays for gc", ref, err)
	}
	a.env.Now = func() time.Time { return now.Add(3 * time.Hour) }
	g, err := intent.GC(bg, a.env, intent.GCOpts{DryRun: true})
	if err != nil || gcIDs(g.WouldDelete) != "x-1" || g.WouldDelete[0].Why != intent.GCClosed {
		t.Errorf("gc = %+v, %v; want the closed bead's landing ref listed", g, err)
	}
}

// The next command on the bead does the same: a repeat of the release writes
// the display without bops:landing on the closed bead, with its own op and
// text, so it finds its record and answers replayed.
func TestReleaseDoneRepeatOnABeadClosedByHandIsReplayed(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "shipped")()
	bd.beads["x-1"].Status = "closed"
	before := len(bd.calls)
	out, err := intent.ReleaseWithText(bg, a.env, "x-1", "done", "shipped")
	if err != nil || out.Outcome != intent.OutcomeReleased || !out.Replayed || out.SavedTo != "" {
		t.Fatalf("%+v, %v", out, err)
	}
	noLandingAdded(t, bd, before, "x-1")
	closedReleased(t, bd.beads["x-1"], "A")
	if c := bd.beads["x-1"].Comments; !strings.HasSuffix(c[len(c)-1], "op="+out.OpID+"\nshipped") {
		t.Errorf("comment = %q", c[len(c)-1])
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
	if ref, err := a.env.Lock.Read(bg, "x-1"); err != nil || ref == nil || ref.State != lock.StateLanding {
		t.Errorf("ref = %+v, %v", ref, err)
	}
}

// A done release whose display was half written (the update adding
// bops:landing landed, the bops:released comment failed), on a bead then
// closed by hand, has that bops:landing taken off when sync finishes it, as
// sweep does after its close, and the comment written.
func TestReleaseDoneHalfWrittenOnABeadClosedByHandLosesTheLanding(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	markLanded(bd.beads["x-1"])
	failing := true
	bd.fail = func(args []string) error {
		if failing && args[0] == "comments" && args[1] == "add" && strings.HasPrefix(args[3], "bops:released") {
			return errors.New("signal: terminated")
		}
		return nil
	}
	if out, err := intent.Release(bg, a.env, "x-1", "done"); err != nil || !out.LedgerPending {
		t.Fatalf("%+v, %v", out, err)
	}
	n := bd.beads["x-1"]
	if !slices.Contains(n.Labels, "bops:landing") {
		t.Fatalf("labels = %v; want the display half written", n.Labels)
	}
	failing = false
	n.Status = "closed"
	if out, err := intent.Sync(bg, a.env, false); err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	closedReleased(t, n, "A")
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
	landingStays(t, a, "x-1")
}

// A display on a closed bead whose write fails keeps the hold, its display
// still owed, so the next sync writes it, once.
func TestReleaseDonePendingOnAClosedBeadWhoseWriteFailsIsKept(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "")()
	bd.beads["x-1"].Status = "closed"
	failing := true
	bd.fail = func(args []string) error {
		if failing && args[0] == "comments" && args[1] == "add" {
			return errors.New("signal: terminated")
		}
		return nil
	}
	if out, err := intent.Sync(bg, a.env, false); err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	if e, ok := a.store.Entry("x-1"); !ok || !e.LedgerPending {
		t.Fatalf("hold = %+v, %v; want it kept, display owed", e, ok)
	}
	failing = false
	if out, err := intent.Sync(bg, a.env, false); err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	closedReleased(t, bd.beads["x-1"], "A")
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
}

// A display on a closed bead whose comment lands and whose update fails
// keeps the hold, the claim still shown; the retry clears the claim and
// writes the comment again (a release stopped part way may write it twice,
// as releaseDisplayAs may), and the run's repeat still replays.
func TestReleaseDonePendingOnAClosedBeadWhoseUpdateFailsIsRetried(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "")()
	n := bd.beads["x-1"]
	n.Status = "closed"
	failing := true
	bd.fail = func(args []string) error {
		if failing && args[0] == "update" && slices.Contains(args, "x-1") {
			return errors.New("bd: database is locked")
		}
		return nil
	}
	_, _ = intent.Sync(bg, a.env, false)
	if e, ok := a.store.Entry("x-1"); !ok || !e.LedgerPending {
		t.Fatalf("hold = %+v, %v; want it kept, display owed", e, ok)
	}
	if !slices.Contains(n.Labels, "run:A") {
		t.Fatalf("labels = %v; want the claim still shown", n.Labels)
	}
	failing = false
	if out, err := intent.Sync(bg, a.env, false); err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	if n.Assignee != "" || slices.Contains(n.Labels, "run:A") || slices.Contains(n.Labels, "bops:landing") {
		t.Errorf("ledger = %+v; want the claim cleared", n)
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
	out, err := intent.Release(bg, a.env, "x-1", "done")
	if err != nil || out.Outcome != intent.OutcomeReleased || !out.Replayed {
		t.Fatalf("repeat: %+v, %v; want it replayed", out, err)
	}
}

// A first done release on a closed bead whose display write fails fails and
// keeps the hold, its claim ref held; its repeat writes the display once.
func TestReleaseDoneOnAClosedBeadWhoseWriteFailsIsRetried(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	markLanded(bd.beads["x-1"])
	bd.beads["x-1"].Status = "closed"
	failing := true
	bd.fail = func(args []string) error {
		if failing && args[0] == "comments" && args[1] == "add" {
			return errors.New("signal: terminated")
		}
		return nil
	}
	out, err := intent.ReleaseWithText(bg, a.env, "x-1", "done", "shipped")
	if err == nil || out.Outcome != intent.OutcomeError || out.SavedTo == "" {
		t.Fatalf("%+v, %v; want an error, the text saved", out, err)
	}
	if _, ok := a.store.Entry("x-1"); !ok {
		t.Fatal("hold dropped")
	}
	failing = false
	out, err = intent.ReleaseWithText(bg, a.env, "x-1", "done", "shipped")
	if err != nil || out.Outcome != intent.OutcomeReleased || out.SavedTo != "" || !strings.Contains(out.Detail, "closed") {
		t.Fatalf("%+v, %v", out, err)
	}
	closedReleased(t, bd.beads["x-1"], "A")
	claimRefDeleted(t, a, "x-1")
}

// A done release whose display was written before the bead was closed by
// hand, and whose push alone is owed, is still pushed: only an owed display
// is skipped on a closed bead. The next command on the bead pushes it.
func TestReleaseDonePushPendingOnABeadClosedByHandIsPushed(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	markLanded(bd.beads["x-1"])
	down := true
	var refAtPush []string
	pushFails(t, bd, a, "x-1", &down, &refAtPush)
	if out, err := intent.Release(bg, a.env, "x-1", "done"); err != nil || !out.LedgerPending {
		t.Fatalf("%+v, %v", out, err)
	}
	bd.beads["x-1"].Status = "closed"
	down = false
	pushes := bd.count("dolt push")
	_, _ = intent.Note(bg, a.env, "x-1", "late\n\nNEXT: none") // finishes the release first, whatever it answers
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
	if bd.count("dolt push") == pushes {
		t.Error("the written display was not pushed")
	}
}

// A done release that stopped before marking its hold, on a bead then closed
// by hand, gets the display without bops:landing too when sync finishes it.
func TestSyncFinishesAnUnmarkedDoneReleaseOfAClosedBeadWithoutLanding(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	markLanded(bd.beads["x-1"])
	if res, err := a.env.Lock.Replace(bg, "x-1", liveSHA(t, a, "x-1"), lock.StateLanding); err != nil || res.Outcome == lock.Lost {
		t.Fatalf("%+v, %v", res, err)
	}
	bd.beads["x-1"].Status = "closed"
	if out, err := intent.Sync(bg, a.env, false); err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	closedReleased(t, bd.beads["x-1"], "A")
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
	if ref, err := a.env.Lock.Read(bg, "x-1"); err != nil || ref == nil || ref.State != lock.StateLanding {
		t.Errorf("ref = %+v, %v", ref, err)
	}
}

// A done release that stopped after its ref went landing, before it marked
// the hold, is finished by sync, not shown again as a claim.
func TestSyncFinishesADoneReleaseThatStoppedBeforeMarkingItsHold(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	markLanded(bd.beads["x-1"])
	if res, err := a.env.Lock.Replace(bg, "x-1", liveSHA(t, a, "x-1"), lock.StateLanding); err != nil || res.Outcome == lock.Lost {
		t.Fatalf("%+v, %v", res, err)
	}
	beats := bd.count("heartbeat")
	if out, err := intent.Sync(bg, a.env, false); err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	doneReleased(t, bd.beads["x-1"], "A")
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
	if ref, err := a.env.Lock.Read(bg, "x-1"); err != nil || ref == nil || ref.State != lock.StateLanding {
		t.Errorf("ref = %+v, %v", ref, err)
	}
	if bd.count("heartbeat") != beats {
		t.Error("sync heartbeat a landing")
	}
}

// stopBeforeMarking leaves what a release --reason done killed after its ref
// went landing and before it marked the hold leaves: a hold not given away,
// whose live ref is landing at the hold's sha.
func stopBeforeMarking(t *testing.T, a *rig, bd *fakeBD, id string) {
	t.Helper()
	mustClaim(t, a, id)
	markLanded(bd.beads[id])
	if res, err := a.env.Lock.Replace(bg, id, liveSHA(t, a, id), lock.StateLanding); err != nil || res.Outcome == lock.Lost {
		t.Fatalf("%+v, %v", res, err)
	}
	if e, ok := a.store.Entry(id); !ok || e.Given() {
		t.Fatalf("hold = %+v, %v; want one not marked", e, ok)
	}
}

// landingStays checks the ref is still the landing the release wrote.
func landingStays(t *testing.T, a *rig, id string) {
	t.Helper()
	if ref, err := a.env.Lock.Read(bg, id); err != nil || ref == nil || ref.State != lock.StateLanding {
		t.Errorf("ref = %+v, %v; want it still landing", ref, err)
	}
}

// landingFoundBy checks the unmarked landing was logged (step ref_check,
// outcome landing) under cmd, the command that found it, and under no other.
func landingFoundBy(t *testing.T, cmd string) {
	t.Helper()
	var got []string
	for _, ev := range eventsAt(t, "ref_check") {
		if ev.Outcome == "landing" {
			got = append(got, ev.Command)
		}
	}
	if len(got) == 0 || slices.ContainsFunc(got, func(c string) bool { return c != cmd }) {
		t.Errorf("ref_check landing logged by %q; want %q", got, cmd)
	}
}

// note on such a hold finishes the done release rather than refresh the ref,
// which would turn the landing back into a held claim.
func TestNoteFinishesADoneReleaseThatStoppedBeforeMarkingItsHold(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	stopBeforeMarking(t, a, bd, "x-1")
	out, err := intent.Note(bg, a.env, "x-1", "late\n\nNEXT: none")
	if err != nil || out.Outcome != intent.OutcomeRefused {
		t.Fatalf("%+v, %v; want refused, as the run holds it no longer", out, err)
	}
	landingFoundBy(t, "note")
	landingStays(t, a, "x-1")
	doneReleased(t, bd.beads["x-1"], "A")
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
	if s, err := intent.Sync(bg, a.env, false); err != nil || len(s.LostClaims) != 0 {
		t.Errorf("sync = %+v, %v", s, err)
	}
}

// One killed after its landing push landed and before it recorded that (the
// landing still in flight in the journal) is finished the same way.
func TestNoteFinishesADoneReleaseWhoseLandingWriteWasNotConfirmed(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	markLanded(bd.beads["x-1"])
	held := liveSHA(t, a, "x-1")
	res, err := a.env.Lock.Replace(bg, "x-1", held, lock.StateLanding)
	if err != nil || res.Outcome == lock.Lost {
		t.Fatalf("%+v, %v", res, err)
	}
	writeEntry(t, a.dir, "A", "x-1", runstate.Entry{Phase: runstate.PhaseHeld, SHA: held, Intended: res.SHA})
	r := rigAt(t, a.dir, "A", bd)
	out, err := intent.Note(bg, r.env, "x-1", "late\n\nNEXT: none")
	if err != nil || out.Outcome != intent.OutcomeRefused {
		t.Fatalf("%+v, %v", out, err)
	}
	landingStays(t, r, "x-1")
	doneReleased(t, bd.beads["x-1"], "A")
	if _, ok := r.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
}

// A done release cut off as it pushed its landing leaves that write in flight; a
// note while still offline notes with a warning, as any offline note does,
// rather than fail on the landing check.
func TestNoteOfflineAfterAnOfflineDoneReleaseStillNotes(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	markLanded(bd.beads["x-1"])
	a.git.beforePush = func() { a.git.offline = true } // the network goes as the landing is pushed
	if _, err := intent.Release(bg, a.env, "x-1", "done"); lock.CodeOf(err) != lock.CodeUnreachable {
		t.Fatalf("release: %v", err)
	}
	if e, _ := a.store.Entry("x-1"); e.Intended == "" {
		t.Fatalf("hold = %+v; want the landing write in flight", e)
	}
	out, err := intent.Note(bg, a.env, "x-1", "offline\n\nNEXT: none")
	if err != nil || out.Outcome != intent.OutcomeNoted || len(out.Warnings) == 0 {
		t.Fatalf("%+v, %v; want noted with a warning", out, err)
	}
}

// A landing write that never reached the remote (the ref is still the held
// claim) is no landing: note settles it and refreshes the claim as before.
func TestNoteRefreshesAClaimWhoseLandingWriteNeverLanded(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	held := liveSHA(t, a, "x-1")
	res, err := a.env.Lock.Replace(bg, "x-1", held, lock.StateLanding)
	if err != nil || res.Outcome == lock.Lost {
		t.Fatalf("%+v, %v", res, err)
	}
	git(t, a.dir, "push", "-q", "-f", "origin", held+":refs/bops/claims/x-1")
	writeEntry(t, a.dir, "A", "x-1", runstate.Entry{Phase: runstate.PhaseHeld, SHA: held, Intended: res.SHA})
	r := rigAt(t, a.dir, "A", bd)
	out, err := intent.Note(bg, r.env, "x-1", "hi\n\nNEXT: none")
	if err != nil || out.Outcome != intent.OutcomeNoted {
		t.Fatalf("%+v, %v", out, err)
	}
	if ref, err := r.env.Lock.Read(bg, "x-1"); err != nil || ref == nil || ref.State != lock.StateHeld || ref.SHA == held {
		t.Errorf("ref = %+v, %v; want a refreshed held claim", ref, err)
	}
	if strings.Contains(strings.Join(bd.beads["x-1"].Comments, "\n"), "bops:released") {
		t.Error("a release was written for a landing that never happened")
	}
}

// claim on such a hold finishes the release too, and does not take the
// landing back.
func TestClaimFinishesADoneReleaseThatStoppedBeforeMarkingItsHold(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	stopBeforeMarking(t, a, bd, "x-1")
	if out, err := intent.Claim(bg, a.env, "x-1", false); err == nil && out.Outcome == intent.OutcomeClaimed {
		t.Fatalf("%+v; want the landing bead not claimed", out)
	}
	landingFoundBy(t, "claim")
	landingStays(t, a, "x-1")
	doneReleased(t, bd.beads["x-1"], "A")
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
}

// land does the same, and logs the landing as its own; so does claim
// --resume, which then takes the bead back.
func TestLandFinishesADoneReleaseThatStoppedBeforeMarkingItsHold(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	stopBeforeMarking(t, a, bd, "x-1")
	if out, err := intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: "https://github.com/o/r/pull/2", SHA: "def5678"}); err == nil && out.Outcome == intent.OutcomeLanded {
		t.Fatalf("%+v; want a released bead not landed again", out)
	}
	landingFoundBy(t, "land")
	doneReleased(t, bd.beads["x-1"], "A")
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
}

func TestClaimResumeLogsTheUnmarkedLandingItFinishes(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	stopBeforeMarking(t, a, bd, "x-1")
	// The display is written locally first, so the resume takes the bead back.
	if out, err := intent.ClaimResume(bg, a.env, "x-1"); err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("%+v, %v", out, err)
	}
	landingFoundBy(t, "claim")
	if !strings.Contains(strings.Join(bd.beads["x-1"].Comments, "\n"), "bops:released run=A reason=done") {
		t.Errorf("comments = %q; want the release's display written before the resume", bd.beads["x-1"].Comments)
	}
}

// session-start marks it owed as sync does, and logs the landing as its own.
func TestSessionStartLogsTheUnmarkedLandingItFinds(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	stopBeforeMarking(t, a, bd, "x-1")
	if _, err := intent.SessionStart(bg, a.env); err != nil {
		t.Fatal(err)
	}
	landingFoundBy(t, "session-start")
	if e, ok := a.store.Entry("x-1"); ok && !e.Given() {
		t.Errorf("hold = %+v; want it marked owed", e)
	}
}

// A done release of a stranded hold that stopped before marking it is
// finished as the releasing run's (the landing names it), not as the
// stranded run's, so that run's repeat writes its text and replays.
func TestStrandedDoneReleaseThatStoppedBeforeMarkingIsTheReleasingRuns(t *testing.T) {
	bd := newBD()
	remote := bareRemote(t)
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	git(t, a.dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, a.dir, "worktree", "add", "-q", wt, "-b", "wt")
	mustClaim(t, rigAt(t, wt, "SIB", bd), "x-1")
	git(t, a.dir, "worktree", "remove", "--force", wt)
	markLanded(bd.beads["x-1"])
	main := rigAt(t, a.dir, "A", bd)
	if res, err := main.env.Lock.Replace(bg, "x-1", liveSHA(t, main, "x-1"), lock.StateLanding); err != nil || res.Outcome == lock.Lost {
		t.Fatalf("%+v, %v", res, err)
	}
	// Another command on the bead gets there first.
	if out, err := intent.Note(bg, main.env, "x-1", "late\n\nNEXT: none"); err != nil || out.Outcome == intent.OutcomeNoted {
		t.Fatalf("%+v, %v", out, err)
	}
	doneReleased(t, bd.beads["x-1"], "A")
	if strings.Contains(strings.Join(bd.beads["x-1"].Comments, "\n"), "run=SIB reason=done") {
		t.Error("the release was written as the stranded run's")
	}
	out, err := intent.ReleaseWithText(bg, main.env, "x-1", "done", "shipped")
	if err != nil || out.Outcome != intent.OutcomeReleased || !out.Replayed {
		t.Fatalf("%+v, %v; want the releasing run's repeat replayed", out, err)
	}
	landingStays(t, main, "x-1")
}

// A held refresh left in flight over such a hold (a note by a bops before
// this check, killed as it pushed) does not hide the landing.
func TestNoteFinishesAnUnmarkedLandingUnderAHeldWriteThatNeverLanded(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	stopBeforeMarking(t, a, bd, "x-1")
	landing := liveSHA(t, a, "x-1")
	res, err := a.env.Lock.Replace(bg, "x-1", landing, lock.StateHeld)
	if err != nil || res.Outcome == lock.Lost {
		t.Fatalf("%+v, %v", res, err)
	}
	git(t, a.dir, "push", "-q", "-f", "origin", landing+":refs/bops/claims/x-1")
	writeEntry(t, a.dir, "A", "x-1", runstate.Entry{Phase: runstate.PhaseHeld, SHA: landing, Intended: res.SHA})
	r := rigAt(t, a.dir, "A", bd)
	if out, err := intent.Note(bg, r.env, "x-1", "late\n\nNEXT: none"); err != nil || out.Outcome == intent.OutcomeNoted {
		t.Fatalf("%+v, %v", out, err)
	}
	landingStays(t, r, "x-1")
	doneReleased(t, bd.beads["x-1"], "A")
	if _, ok := r.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
}

// renew does the same.
func TestRenewFinishesADoneReleaseThatStoppedBeforeMarkingItsHold(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	stopBeforeMarking(t, a, bd, "x-1")
	out, err := intent.Renew(bg, a.env, []string{"x-1"})
	if err != nil || out.Beads[0].Outcome == intent.OutcomeRenewed {
		t.Fatalf("%+v, %v; want not renewed", out, err)
	}
	landingFoundBy(t, "renew")
	landingStays(t, a, "x-1")
	doneReleased(t, bd.beads["x-1"], "A")
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
}

// sweep from the same clone writes the owed display before it closes the
// bead, so it is not closed with the claim still shown and reported lost by
// the next sync.
func TestSweepFinishesADoneReleaseThatStoppedBeforeMarkingItsHold(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	stopBeforeMarking(t, a, bd, "x-1")
	bd.beads["x-1"].Metadata = json.RawMessage(`{"bops":{"landed":[{"ref":"https://github.com/o/r/pull/1","sha":"abc1234","run":"A","at":"t"}]}}`)
	out, err := intent.Sweep(bg, a.env, mergedForge{}, false)
	if err != nil || strings.Join(out.Closed, ",") != "x-1" {
		t.Fatalf("%+v, %v", out, err)
	}
	landingFoundBy(t, "sweep")
	b := bd.beads["x-1"]
	if b.Status != "closed" || b.Assignee != "" || slices.Contains(b.Labels, "run:A") ||
		!strings.Contains(strings.Join(b.Comments, "\n"), "bops:released run=A reason=done") {
		t.Errorf("ledger = %+v", b)
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept after sweep")
	}
	if s, err := intent.Sync(bg, a.env, false); err != nil || len(s.LostClaims) != 0 {
		t.Errorf("sync = %+v, %v", s, err)
	}
}

// A repeat of the release by its run finishes it with its own text, and
// replays.
func TestReleaseDoneRepeatAfterStoppingBeforeMarkingItsHoldIsReplayed(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	stopBeforeMarking(t, a, bd, "x-1")
	out, err := intent.ReleaseWithText(bg, a.env, "x-1", "done", "shipped")
	if err != nil || out.Outcome != intent.OutcomeReleased || !out.Replayed {
		t.Fatalf("%+v, %v", out, err)
	}
	landingFoundBy(t, "release")
	doneReleased(t, bd.beads["x-1"], "A")
	if !strings.Contains(strings.Join(bd.beads["x-1"].Comments, "\n"), "shipped") {
		t.Errorf("comments = %q; want the release text", bd.beads["x-1"].Comments)
	}
	landingStays(t, a, "x-1")
}

// The repeat on a bead closed by hand meanwhile writes the display without
// bops:landing, as finishDone does an owed display on a closed bead, and
// answers replayed.
func TestReleaseDoneRepeatAfterStoppingBeforeMarkingOnAClosedBeadIsReplayed(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	stopBeforeMarking(t, a, bd, "x-1")
	bd.beads["x-1"].Status = "closed"
	out, err := intent.Release(bg, a.env, "x-1", "done")
	if err != nil || out.Outcome != intent.OutcomeReleased || !out.Replayed {
		t.Fatalf("%+v, %v", out, err)
	}
	closedReleased(t, bd.beads["x-1"], "A")
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
	landingStays(t, a, "x-1")
}

// A first done release by the holder of a bead closed by hand reaches its
// display directly, not through finishDone, and gets what finishDone gives
// one: the display without bops:landing, with its text, pushed, and the hold
// dropped. Its claim ref is not made landing: one written after the close
// would look to gc like a reopened bead's claim and be kept for good; the
// held ref is gc's to delete. It answers released, and its repeat replays.
func TestReleaseDoneOnABeadClosedByHandIsCleanedUp(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	markLanded(bd.beads["x-1"])
	bd.beads["x-1"].Status = "closed"
	before, pushes := len(bd.calls), bd.count("dolt push")
	out, err := intent.ReleaseWithText(bg, a.env, "x-1", "done", "shipped")
	if err != nil || out.Outcome != intent.OutcomeReleased || out.Replayed || out.LedgerPending || out.SavedTo != "" || !strings.Contains(out.Detail, "closed") {
		t.Fatalf("%+v, %v", out, err)
	}
	noLandingAdded(t, bd, before, "x-1")
	closedReleased(t, bd.beads["x-1"], "A")
	if c := bd.beads["x-1"].Comments; !strings.HasSuffix(c[len(c)-1], "op="+out.OpID+"\nshipped") {
		t.Errorf("comment = %q", c[len(c)-1])
	}
	if bd.count("dolt push") == pushes {
		t.Error("the display was not pushed")
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
	again, err := intent.ReleaseWithText(bg, a.env, "x-1", "done", "shipped")
	if err != nil || again.Outcome != intent.OutcomeReleased || !again.Replayed || again.SavedTo != "" {
		t.Fatalf("repeat: %+v, %v; want it replayed", again, err)
	}
	closedReleased(t, bd.beads["x-1"], "A")
	claimRefDeleted(t, a, "x-1")
}

// A first done release on a closed bead whose ledger push fails still
// answers released, with the display written locally and the hold dropped,
// and says once that its push is pending (ledger_pending); bops sync
// publishes it.
// Its repeat replays.
func TestReleaseDoneOnABeadClosedByHandWhosePushFailsWarns(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	markLanded(bd.beads["x-1"])
	bd.beads["x-1"].Status = "closed"
	down := true
	var refAtPush []string
	pushFails(t, bd, a, "x-1", &down, &refAtPush)
	out, err := intent.Release(bg, a.env, "x-1", "done")
	if err != nil || out.Outcome != intent.OutcomeReleased || !out.LedgerPending || !strings.Contains(out.Detail, "closed") {
		t.Fatalf("%+v, %v", out, err)
	}
	n := 0
	for _, w := range out.Warnings {
		if strings.Contains(w, "ledger push pending") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("warnings = %v; want one saying the ledger is not published", out.Warnings)
	}
	closedReleased(t, bd.beads["x-1"], "A")
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
	down = false
	again, err := intent.Release(bg, a.env, "x-1", "done")
	if err != nil || again.Outcome != intent.OutcomeReleased || !again.Replayed {
		t.Fatalf("repeat: %+v, %v; want it replayed", again, err)
	}
	closedReleased(t, bd.beads["x-1"], "A")
}

// A pending done release on a closed bead whose display is written and whose
// push fails keeps the hold, its display no longer owed, so the next sync
// pushes it without writing the comment again.
func TestReleaseDonePendingOnAClosedBeadWhosePushFailsIsPushedOnce(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "")()
	bd.beads["x-1"].Status = "closed"
	down := true
	var refAtPush []string
	pushFails(t, bd, a, "x-1", &down, &refAtPush)
	if out, _ := intent.Sync(bg, a.env, false); out == nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v", out) // the sync's own push fails too
	}
	if e, ok := a.store.Entry("x-1"); !ok || e.LedgerPending {
		t.Fatalf("hold = %+v, %v; want it kept, the display written", e, ok)
	}
	closedReleased(t, bd.beads["x-1"], "A")
	down = false
	pushes := bd.count("dolt push")
	if out, err := intent.Sync(bg, a.env, false); err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	if bd.count("dolt push") == pushes {
		t.Error("not pushed")
	}
	closedReleased(t, bd.beads["x-1"], "A")
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
}

// closedReleased checks a closed bead shows a done release by run without
// bops:landing: still closed, no assignee, no run label, and one
// bops:released comment.
func closedReleased(t *testing.T, b *bead, run string) {
	t.Helper()
	n := 0
	for _, c := range b.Comments {
		if strings.HasPrefix(c, "bops:released run="+run+" reason=done ") {
			n++
		}
	}
	runLabel := slices.ContainsFunc(b.Labels, func(l string) bool { return strings.HasPrefix(l, "run:") })
	if b.Status != "closed" || b.Assignee != "" || runLabel || slices.Contains(b.Labels, "bops:landing") || n != 1 {
		t.Errorf("ledger = %+v, %d released comments; want the done release shown once, without bops:landing", b, n)
	}
}

// noLandingAdded checks no bd call since before added bops:landing to id.
func noLandingAdded(t *testing.T, bd *fakeBD, before int, id string) {
	t.Helper()
	for _, c := range bd.calls[before:] {
		if slices.Contains(c, id) && (c[0] == "update" || c[0] == "label") && slices.Contains(c, "--add-label") && slices.Contains(c, "bops:landing") {
			t.Errorf("bops:landing added to a closed bead: bd %v", c)
		}
		if len(c) > 1 && c[0] == "label" && c[1] == "add" && slices.Contains(c, id) && slices.Contains(c, "bops:landing") {
			t.Errorf("bops:landing added to a closed bead: bd %v", c)
		}
	}
}

// claimRefDeleted checks a done release that ended on a closed bead deleted
// the claim ref it verified, rather than leave it for gc: a ref renewed
// after the close is one gc would keep for good.
func claimRefDeleted(t *testing.T, a *rig, id string) {
	t.Helper()
	if ref, err := a.env.Lock.Read(bg, id); err != nil || ref != nil {
		t.Fatalf("ref = %+v, %v; want the claim ref deleted", ref, err)
	}
}

// closedCleanedUp checks a done release of a closed bead answered released
// and left the display without bops:landing and no hold.
func closedCleanedUp(t *testing.T, out *intent.ReleaseOut, err error, bd *fakeBD, store *runstate.Store, id, run string) {
	t.Helper()
	if err != nil || out.Outcome != intent.OutcomeReleased || out.LedgerPending || !strings.Contains(out.Detail, "closed") {
		t.Fatalf("%+v, %v", out, err)
	}
	closedReleased(t, bd.beads[id], run)
	if _, ok := store.Entry(id); ok {
		t.Error("hold kept")
	}
}

// The same holds with no state store to mark the hold in, and with no
// ledger remote to publish to.
func TestReleaseDoneOnABeadClosedByHandWithoutAStoreOrARemoteIsCleanedUp(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(a *rig, bd *fakeBD)
	}{
		{"no store", func(a *rig, _ *fakeBD) { a.env.Store = nil }},
		{"no ledger remote", func(_ *rig, bd *fakeBD) { bd.remotes = "[]" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remote, bd := bareRemote(t), newBD()
			bd.add("x-1")
			a := client(t, remote, "A", bd)
			mustClaim(t, a, "x-1")
			markLanded(bd.beads["x-1"])
			bd.beads["x-1"].Status = "closed"
			tc.setup(a, bd)
			out, err := intent.Release(bg, a.env, "x-1", "done")
			closedCleanedUp(t, out, err, bd, a.store, "x-1", "A")
			for i, w := range out.Warnings {
				if slices.Index(out.Warnings, w) != i {
					t.Errorf("warning %q given twice: %v", w, out.Warnings)
				}
			}
			claimRefDeleted(t, a, "x-1")
		})
	}
}

// On a bead still in progress the same releases write the display as
// before: the closed check passes them through.
func TestReleaseDoneWithoutAStoreOrARemoteStillWritesTheDisplay(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(a *rig, bd *fakeBD)
	}{
		{"no store", func(a *rig, _ *fakeBD) { a.env.Store = nil }},
		{"no ledger remote", func(_ *rig, bd *fakeBD) { bd.remotes = "[]" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remote, bd := bareRemote(t), newBD()
			bd.add("x-1")
			a := client(t, remote, "A", bd)
			mustClaim(t, a, "x-1")
			markLanded(bd.beads["x-1"])
			tc.setup(a, bd)
			out, err := intent.Release(bg, a.env, "x-1", "done")
			if err != nil || out.Outcome != intent.OutcomeReleased || strings.Contains(out.Detail, "closed") {
				t.Fatalf("%+v, %v", out, err)
			}
			doneReleased(t, bd.beads["x-1"], "A")
			if _, ok := a.store.Entry("x-1"); ok {
				t.Error("hold kept")
			}
			landingStays(t, a, "x-1")
		})
	}
}

// pushesFail fails every git push while down is set, as an unreachable
// remote would.
type pushesFail struct {
	lock.Git
	down *bool
}

func (p *pushesFail) Run(ctx context.Context, c lock.Cmd) (lock.Output, error) {
	if *p.down && c.Args[0] == "push" {
		return lock.Output{Stderr: "fatal: unable to access remote"}, errors.New("exit status 128")
	}
	return p.Git.Run(ctx, c)
}

// A repeat by the releasing run whose hold was never marked (its first
// attempt stopped at the ref write) also reaches the display directly, and
// on a bead closed by hand meanwhile writes it without bops:landing too.
func TestReleaseDoneRepeatWhoseHoldWasNeverMarkedOnAClosedBeadIsCleanedUp(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	markLanded(bd.beads["x-1"])
	down := true
	a.env.Lock.Git = &pushesFail{Git: a.env.Lock.Git, down: &down}
	if out, err := intent.Release(bg, a.env, "x-1", "done"); err == nil || out.Outcome == intent.OutcomeReleased {
		t.Fatalf("%+v, %v; want the ref write to fail", out, err)
	}
	if e, ok := a.store.Entry("x-1"); !ok || e.Given() {
		t.Fatalf("hold = %+v, %v; want one not marked", e, ok)
	}
	down = false
	bd.beads["x-1"].Status = "closed"
	out, err := intent.Release(bg, a.env, "x-1", "done")
	if err != nil || out.Outcome != intent.OutcomeReleased || out.LedgerPending {
		t.Fatalf("%+v, %v", out, err)
	}
	closedReleased(t, bd.beads["x-1"], "A")
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
	claimRefDeleted(t, a, "x-1")
}

// countingGit counts git commands by name.
type countingGit struct {
	lock.Git
	calls map[string]int
}

func (g *countingGit) Run(ctx context.Context, c lock.Cmd) (lock.Output, error) {
	g.calls[c.Args[0]]++
	return g.Git.Run(ctx, c)
}

// A plain claim is not read on the remote to look for a landing: note
// refreshes it as before, with one ls-remote for its own check.
func TestNoteOnAPlainClaimReadsNoLandingState(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	before := liveSHA(t, a, "x-1")
	counted := &countingGit{Git: a.env.Lock.Git, calls: map[string]int{}}
	a.env.Lock.Git = counted
	if out, err := intent.Note(bg, a.env, "x-1", "hi\n\nNEXT: none"); err != nil || out.Outcome != intent.OutcomeNoted {
		t.Fatalf("%+v, %v", out, err)
	}
	if counted.calls["fetch"] != 0 || counted.calls["ls-remote"] != 1 {
		t.Errorf("git calls = %v; want one ls-remote and no fetch", counted.calls)
	}
	if liveSHA(t, a, "x-1") == before {
		t.Error("the ref was not refreshed")
	}
	if ref, err := a.env.Lock.Read(bg, "x-1"); err != nil || ref == nil || ref.State != lock.StateHeld {
		t.Errorf("ref = %+v, %v", ref, err)
	}
}

// A repeat after the push lands pushes, writes nothing again, and replays.
func TestReleaseDonePushPendingRepeatIsReplayed(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	markLanded(bd.beads["x-1"])
	down := true
	var refAtPush []string
	pushFails(t, bd, a, "x-1", &down, &refAtPush)
	if out, err := intent.ReleaseWithText(bg, a.env, "x-1", "done", "shipped"); err != nil || !out.LedgerPending {
		t.Fatalf("%+v, %v", out, err)
	}
	down = false
	out, err := intent.ReleaseWithText(bg, a.env, "x-1", "done", "shipped")
	if err != nil || out.Outcome != intent.OutcomeReleased || !out.Replayed {
		t.Fatalf("%+v, %v", out, err)
	}
	doneReleased(t, bd.beads["x-1"], "A")
	if _, ok := a.store.Entry("x-1"); ok || liveSHA(t, a, "x-1") == "" {
		t.Error("want the hold gone and the landing ref kept")
	}
}

// A repeat with text after sync finished the release without it replays,
// rather than answer refused for a release that landed.
func TestReleaseDoneRepeatWithTextAfterSyncIsReplayed(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "shipped")()
	if _, err := intent.Sync(bg, a.env, false); err != nil {
		t.Fatal(err)
	}
	out, err := intent.ReleaseWithText(bg, a.env, "x-1", "done", "shipped")
	if err != nil || out.Outcome != intent.OutcomeReleased || !out.Replayed {
		t.Fatalf("%+v, %v", out, err)
	}
	doneReleased(t, bd.beads["x-1"], "A")
}

// sweep leaves a bead whose done release still cannot write its display.
func TestSweepDefersWhileADoneReleaseStillOwesItsDisplay(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	finish := doneDisplayFails(t, a, bd, "")
	bd.beads["x-1"].Metadata = json.RawMessage(`{"bops":{"landed":[{"ref":"https://github.com/o/r/pull/1","sha":"abc1234","run":"A","at":"t"}]}}`)
	out, err := intent.Sweep(bg, a.env, mergedForge{}, false)
	if err != nil || len(out.Closed) != 0 || !slices.Contains(out.Pending, "x-1") || bd.beads["x-1"].Status == "closed" {
		t.Fatalf("%+v, %v", out, err)
	}
	if e, ok := a.store.Entry("x-1"); !ok || !e.ReleasePending || liveSHA(t, a, "x-1") == "" {
		t.Fatalf("entry = %+v, %v", e, ok)
	}
	finish()
	if out, err := intent.Sweep(bg, a.env, mergedForge{}, false); err != nil || strings.Join(out.Closed, ",") != "x-1" {
		t.Fatalf("%+v, %v", out, err)
	}
}

// A done release marked without an op (by an older bops) whose landing ref
// gc deleted on a bead closed by hand still shows its claim, so it gets the
// display without bops:landing too.
func TestReleaseDonePendingWithoutAnOpWhoseRefWentOnAClosedBeadIsCleanedUp(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	markLanded(bd.beads["x-1"])
	if err := a.store.SetReleaseOwed("x-1", "", ""); err != nil {
		t.Fatal(err)
	}
	git(t, a.dir, "push", "-q", "origin", "--delete", "refs/bops/claims/x-1")
	bd.beads["x-1"].Status = "closed"
	if out, err := intent.Sync(bg, a.env, false); err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	closedReleased(t, bd.beads["x-1"], "A")
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
}

// A done release whose display is still owed, whose landing ref went and
// whose bead was reopened, claimed by another run and closed again, leaves
// that run's claim display alone: the hold is only dropped, with a warning
// that names no landing ref.
func TestReleaseDonePendingWhoseRefWentLeavesAnotherRunsClaimOnAClosedBead(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "")()
	git(t, a.dir, "push", "-q", "origin", "--delete", "refs/bops/claims/x-1")
	n := bd.beads["x-1"]
	n.Status, n.Assignee, n.Labels = "closed", "someone", []string{"run:B"}
	before := len(bd.calls)
	out, err := intent.Sync(bg, a.env, false)
	if err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	foreignClaimLeft(t, a, bd, before, out.Warnings, "sync", false)
}

// A repeat of the done release itself, its landing ref gone, leaves another
// run's claim shown on the closed bead as sync does, and answers refused
// with a detail that says its display was not written, as the warning does,
// not that the earlier release is done now.
func TestReleaseDoneRepeatWhoseRefWentLeavesAnotherRunsClaimOnAClosedBead(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "shipped")()
	git(t, a.dir, "push", "-q", "origin", "--delete", "refs/bops/claims/x-1")
	n := bd.beads["x-1"]
	n.Status, n.Assignee, n.Labels = "closed", "someone", []string{"run:B"}
	before := len(bd.calls)
	out, err := intent.ReleaseWithText(bg, a.env, "x-1", "done", "shipped")
	if err != nil || out.Outcome != intent.OutcomeRefused || out.Replayed {
		t.Fatalf("%+v, %v", out, err)
	}
	foreignClaimLeft(t, a, bd, before, out.Warnings, "release", false)
	foreignClaimDetail(t, out.Detail)
}

// A release of another reason meets the dropped display as a repeat of the
// done release does, landing ref gone or standing: another run's claim left,
// the hold dropped with the warning, and the same refused detail.
func TestReleaseScopeOfAPendingDoneLeavesAnotherRunsClaimOnAClosedBead(t *testing.T) {
	for _, ref := range []bool{false, true} {
		t.Run(fmt.Sprintf("ref=%v", ref), func(t *testing.T) {
			remote, bd := bareRemote(t), newBD()
			bd.add("x-1")
			a := client(t, remote, "A", bd)
			doneDisplayFails(t, a, bd, "shipped")()
			if !ref {
				git(t, a.dir, "push", "-q", "origin", "--delete", "refs/bops/claims/x-1")
			}
			n := bd.beads["x-1"]
			n.Status, n.Assignee, n.Labels = "closed", "someone", []string{"run:B"}
			before := len(bd.calls)
			out, err := intent.Release(bg, a.env, "x-1", "scope")
			if err != nil || out.Outcome != intent.OutcomeRefused || out.Replayed {
				t.Fatalf("%+v, %v", out, err)
			}
			foreignClaimLeft(t, a, bd, before, out.Warnings, "release", ref)
			foreignClaimDetail(t, out.Detail)
		})
	}
}

// A done release marked owed with no op (an older bops), its landing ref
// gone, on a bead closed showing another run's claim cannot be told from a
// release that was not a done one: the hold is dropped and nothing written,
// with no warning of a done display and no detail claiming one, whatever
// the command. A documented limit of the warning.
func TestReleaseDonePendingWithoutAnOpBesideAnotherRunsClaimIsNotWarnedOf(t *testing.T) {
	for _, c := range []struct{ name, reason string }{{"sync", ""}, {"release", "done"}, {"release", "scope"}} {
		t.Run(c.name+"/"+c.reason, func(t *testing.T) {
			remote, bd := bareRemote(t), newBD()
			bd.add("x-1")
			a := client(t, remote, "A", bd)
			mustClaim(t, a, "x-1")
			markLanded(bd.beads["x-1"])
			if err := a.store.SetReleaseOwed("x-1", "", ""); err != nil {
				t.Fatal(err)
			}
			git(t, a.dir, "push", "-q", "origin", "--delete", "refs/bops/claims/x-1")
			n := bd.beads["x-1"]
			n.Status, n.Assignee, n.Labels = "closed", "someone", []string{"run:B"}
			before := len(bd.calls)
			var warnings []string
			if c.name == "sync" {
				out, err := intent.Sync(bg, a.env, false)
				if err != nil || len(out.LostClaims) != 0 {
					t.Fatalf("%+v, %v", out, err)
				}
				warnings = out.Warnings
			} else {
				out, err := intent.Release(bg, a.env, "x-1", c.reason)
				if err != nil || out.Outcome != intent.OutcomeRefused || strings.Contains(out.Detail, "was not written") {
					t.Fatalf("%+v, %v", out, err)
				}
				warnings = out.Warnings
			}
			for _, call := range bd.calls[before:] {
				if slices.Contains([]string{"update", "label", "close", "reopen"}, call[0]) && slices.Contains(call, "x-1") {
					t.Errorf("wrote over another run's claim: bd %v", call)
				}
			}
			if _, ok := a.store.Entry("x-1"); ok {
				t.Error("hold kept")
			}
			if slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, "release --reason done") }) {
				t.Errorf("warnings = %q; want none naming a done display", warnings)
			}
		})
	}
}

// The same no-op done release whose own claim the closed bead still shows,
// beside another run's, is read as a done release, as finishDone reads it:
// warned of, and refused with the detail that says so, whatever the
// release's own reason.
func TestReleaseDonePendingWithoutAnOpShowingItsClaimBesideAnotherRunsIsWarnedOf(t *testing.T) {
	for _, c := range []struct{ cmd, reason string }{{"sync", ""}, {"release", "done"}, {"release", "scope"}} {
		t.Run(c.cmd+"/"+c.reason, func(t *testing.T) {
			cmd := c.cmd
			remote, bd := bareRemote(t), newBD()
			bd.add("x-1")
			a := client(t, remote, "A", bd)
			mustClaim(t, a, "x-1")
			markLanded(bd.beads["x-1"])
			if err := a.store.SetReleaseOwed("x-1", "", ""); err != nil {
				t.Fatal(err)
			}
			git(t, a.dir, "push", "-q", "origin", "--delete", "refs/bops/claims/x-1")
			n := bd.beads["x-1"]
			n.Status, n.Assignee, n.Labels = "closed", "someone", []string{"run:" + a.env.Run.ID, "run:B"}
			before := len(bd.calls)
			if cmd == "sync" {
				out, err := intent.Sync(bg, a.env, false)
				if err != nil || len(out.LostClaims) != 0 {
					t.Fatalf("%+v, %v", out, err)
				}
				foreignClaimLeft(t, a, bd, before, out.Warnings, cmd, false)
				return
			}
			out, err := intent.Release(bg, a.env, "x-1", c.reason)
			if err != nil || out.Outcome != intent.OutcomeRefused || out.Replayed {
				t.Fatalf("%+v, %v", out, err)
			}
			foreignClaimLeft(t, a, bd, before, out.Warnings, cmd, false)
			foreignClaimDetail(t, out.Detail)
		})
	}
}

// A done release whose display was written on this clone's ledger but not
// pushed (no display owed), its landing ref gone, on a bead closed showing
// another run's claim: the hold is dropped, nothing is written over that
// claim, and the drop is warned of, as the owed-display case is, saying the
// written display stays on the ledger (bops-0had).
func TestSyncWarnsOfAWrittenUnpushedDoneDisplayBesideAnotherRunsClaimOnAClosedBead(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "shipped")()
	if err := a.store.SetLedgerPending("x-1", false); err != nil {
		t.Fatal(err)
	}
	git(t, a.dir, "push", "-q", "origin", "--delete", "refs/bops/claims/x-1")
	n := bd.beads["x-1"]
	n.Status, n.Assignee, n.Labels = "closed", "someone", []string{"run:B"}
	before := len(bd.calls)
	out, err := intent.Sync(bg, a.env, false)
	if err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	for _, c := range bd.calls[before:] {
		write := slices.Contains([]string{"update", "label", "close", "reopen"}, c[0]) || c[0] == "comments" && slices.Contains(c, "add")
		if write && slices.Contains(c, "x-1") {
			t.Errorf("wrote over another run's claim: bd %v", c)
		}
	}
	if n := bd.beads["x-1"]; n.Assignee != "someone" || !slices.Contains(n.Labels, "run:B") {
		t.Errorf("assignee %q, labels %v; want another run's claim left as it is", n.Assignee, n.Labels)
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
	i := slices.IndexFunc(out.Warnings, func(w string) bool {
		return strings.Contains(w, "shows another run's claim") && strings.Contains(w, "written on this machine's ledger")
	})
	if i < 0 {
		t.Fatalf("warnings = %q; want the dropped written display named", out.Warnings)
	}
	if strings.Contains(out.Warnings[i], "was not written") {
		t.Errorf("warning = %q; the display was written", out.Warnings[i])
	}
}

// The same hold met by a release of another reason: it is refused, as the
// owed-display case is (droppedForeign), but its detail says the display was
// written and may not have been pushed, never that it was not written
// (bops-0had).
func TestReleaseScopeOfAWrittenUnpushedDoneDisplayBesideAnotherRunsClaimIsRefused(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "shipped")()
	if err := a.store.SetLedgerPending("x-1", false); err != nil {
		t.Fatal(err)
	}
	git(t, a.dir, "push", "-q", "origin", "--delete", "refs/bops/claims/x-1")
	n := bd.beads["x-1"]
	n.Status, n.Assignee, n.Labels = "closed", "someone", []string{"run:B"}
	out, err := intent.Release(bg, a.env, "x-1", "scope")
	if err != nil || out.Outcome != intent.OutcomeRefused || out.Replayed {
		t.Fatalf("%+v, %v", out, err)
	}
	if strings.Contains(out.Detail, "that is done now") || strings.Contains(out.Detail, "was not written") || !strings.Contains(out.Detail, "may not have been pushed") || !strings.Contains(out.Detail, "another run's claim") {
		t.Errorf("detail = %q; want it to say the display was written and may not have been pushed, beside another run's claim", out.Detail)
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
}

// foreignClaimDetail checks a release's refused detail for a hold dropped
// beside another run's claim on a closed bead: it says the display was not
// written, never that the earlier release is done now.
func foreignClaimDetail(t *testing.T, detail string) {
	t.Helper()
	if strings.Contains(detail, "that is done now") || !strings.Contains(detail, "was not written") || !strings.Contains(detail, "another run's claim") {
		t.Errorf("detail = %q; want it to say the display was not written beside another run's claim", detail)
	}
}

// The same with the hold's landing ref still standing: finishDone, reached
// through the landing-ref branch, leaves another run's claim shown on the
// closed bead as the no-ref branch does, and only drops the hold.
func TestReleaseDonePendingWhoseRefStandsLeavesAnotherRunsClaimOnAClosedBead(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "")()
	if liveSHA(t, a, "x-1") == "" {
		t.Fatal("landing ref gone before the test")
	}
	n := bd.beads["x-1"]
	n.Status, n.Assignee, n.Labels = "closed", "someone", []string{"run:B"}
	before := len(bd.calls)
	out, err := intent.Sync(bg, a.env, false)
	if err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	foreignClaimLeft(t, a, bd, before, out.Warnings, "sync", true)
}

// A repeat of the done release itself, with its landing ref still standing,
// leaves another run's claim shown on the closed bead as sync does: nothing
// written, so not replayed, and a warning that its display, text and all, is
// not on the ledger.
func TestReleaseDoneRepeatLeavesAnotherRunsClaimOnAClosedBead(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "shipped")()
	n := bd.beads["x-1"]
	n.Status, n.Assignee, n.Labels = "closed", "someone", []string{"run:B"}
	before := len(bd.calls)
	out, err := intent.ReleaseWithText(bg, a.env, "x-1", "done", "shipped")
	if err != nil || out.Outcome != intent.OutcomeRefused || out.Replayed {
		t.Fatalf("%+v, %v", out, err)
	}
	foreignClaimLeft(t, a, bd, before, out.Warnings, "release", true)
	foreignClaimDetail(t, out.Detail)
}

// foreignClaimLeft checks that x-1, closed with run B's claim shown, got no
// ledger write (update, label, close, reopen or a comment) since call
// before, keeps that claim, and that a's hold is dropped with a warning
// saying so, logged as ref_check closed under cmd only. With ref, the hold's
// landing ref stood, deleted now (bops-x9m6), and the warning says so;
// without, the ref was gone and the warning names none. The only write
// allowed is one taking this run's own run: label off.
func foreignClaimLeft(t *testing.T, a *rig, bd *fakeBD, before int, warnings []string, cmd string, ref bool) {
	t.Helper()
	for _, c := range bd.calls[before:] {
		write := slices.Contains([]string{"update", "label", "close", "reopen"}, c[0]) || c[0] == "comments" && slices.Contains(c, "add")
		ownOff := c[0] == "update" && slices.Equal(c[2:], []string{"--remove-label", "run:" + a.env.Run.ID})
		if write && !ownOff && slices.Contains(c, "x-1") {
			t.Errorf("wrote over another run's claim: bd %v", c)
		}
	}
	if n := bd.beads["x-1"]; n.Assignee != "someone" || !slices.Contains(n.Labels, "run:B") {
		t.Errorf("assignee %q, labels %v; want another run's claim left as it is", n.Assignee, n.Labels)
	}
	if _, ok := a.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
	i := slices.IndexFunc(warnings, func(w string) bool { return strings.Contains(w, "shows another run's claim") })
	if i < 0 {
		t.Errorf("warnings = %q; want the dropped display named", warnings)
	} else if strings.Contains(warnings[i], "landing ref") != ref {
		t.Errorf("warning = %q; want the landing ref named only while it stands (%v)", warnings[i], ref)
	}
	if live := liveSHA(t, a, "x-1"); live != "" {
		t.Errorf("landing ref at %s; want it gone", live)
	}
	var by []string
	for _, ev := range eventsAt(t, "ref_check") {
		if ev.Outcome == "closed" {
			by = append(by, ev.Command)
		}
	}
	if !slices.Equal(by, []string{cmd}) {
		t.Errorf("ref_check closed logged by %q; want %q, the command that found it", by, cmd)
	}
}

// A pending done release whose ledger read fails while it checks for a close
// keeps its hold and writes nothing, rather than read the bead as open and
// add bops:landing; the next sync, with the bead closed, cleans it up.
func TestReleaseDonePendingWhoseClosedCheckFailsKeepsTheHold(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	doneDisplayFails(t, a, bd, "")()
	bd.beads["x-1"].Status = "closed"
	failing := true
	bd.fail = func(args []string) error {
		if failing && args[0] == "show" && slices.Contains(args, "x-1") {
			return errors.New("bd: database is locked")
		}
		return nil
	}
	before := len(bd.calls)
	_, _ = intent.Sync(bg, a.env, false)
	if e, ok := a.store.Entry("x-1"); !ok || !e.LedgerPending {
		t.Fatalf("hold = %+v, %v; want it kept, display owed", e, ok)
	}
	noLandingAdded(t, bd, before, "x-1")
	failing = false
	if out, err := intent.Sync(bg, a.env, false); err != nil || len(out.LostClaims) != 0 {
		t.Fatalf("%+v, %v", out, err)
	}
	noLandingAdded(t, bd, before, "x-1")
	closedReleased(t, bd.beads["x-1"], "A")
}

// The same reap's release on a bead closed showing another run's claim is
// dropped with no warning of a done display: it never owed one.
func TestReapPendingReleaseBesideAnotherRunsClaimOnAClosedBeadWarnsOfNoDoneDisplay(t *testing.T) {
	a, b, bdB := reapWorld(t, "x-1")
	down := true
	var refAtPush []string
	pushFails(t, bdB, a, "x-1", &down, &refAtPush)
	if out, err := intent.Reap(bg, b.env, intent.ReapOpts{}); err != nil || len(out.Released) != 1 {
		t.Fatalf("%+v, %v", out, err)
	}
	if err := b.store.SetLedgerPending("x-1", true); err != nil {
		t.Fatal(err)
	}
	git(t, a.dir, "push", "-q", "origin", "--delete", "refs/bops/claims/x-1")
	n := bdB.beads["x-1"]
	n.Status, n.Assignee, n.Labels = "closed", "someone", []string{"run:Z"}
	down = false
	s, err := intent.Sync(bg, b.env, false)
	if err != nil || len(s.LostClaims) != 0 {
		t.Fatalf("%+v, %v", s, err)
	}
	if _, ok := b.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
	if slices.ContainsFunc(s.Warnings, func(w string) bool { return strings.Contains(w, "release --reason done") }) {
		t.Errorf("warnings = %q; want none naming a done display a reap never owed", s.Warnings)
	}
}

// A reap's pending release whose ref went because the bead was closed is no
// lost claim either. It is not a done release, so even with a ledger_pending
// left on its hold it records no op and gets no done display.
func TestReapPendingReleaseWhoseBeadClosedIsNotALostClaim(t *testing.T) {
	a, b, bdB := reapWorld(t, "x-1")
	down := true
	var refAtPush []string
	pushFails(t, bdB, a, "x-1", &down, &refAtPush)
	if out, err := intent.Reap(bg, b.env, intent.ReapOpts{}); err != nil || len(out.Released) != 1 {
		t.Fatalf("%+v, %v", out, err)
	}
	if err := b.store.SetLedgerPending("x-1", true); err != nil {
		t.Fatal(err)
	}
	git(t, a.dir, "push", "-q", "origin", "--delete", "refs/bops/claims/x-1")
	bdB.beads["x-1"].Status = "closed"
	down = false
	before := len(bdB.calls)
	s, err := intent.Sync(bg, b.env, false)
	if err != nil || len(s.LostClaims) != 0 {
		t.Fatalf("%+v, %v", s, err)
	}
	if _, ok := b.store.Entry("x-1"); ok {
		t.Error("hold kept")
	}
	for _, c := range bdB.calls[before:] {
		if (c[0] == "update" || c[0] == "comments") && slices.Contains(c, "x-1") {
			t.Errorf("a release that was not a done one written as one: bd %v", c)
		}
	}
	if strings.Contains(strings.Join(bdB.beads["x-1"].Comments, "\n"), "reason=done") {
		t.Errorf("comments = %q", bdB.beads["x-1"].Comments)
	}
	var by []string
	for _, ev := range eventsAt(t, "ref_check") {
		if ev.Outcome == "closed" {
			by = append(by, ev.Command)
		}
	}
	if !slices.Equal(by, []string{"sync"}) {
		t.Errorf("ref_check closed logged by %q; want sync, the command that found it", by)
	}
}

// The race --only <id>@<sha> closes: a preview judged one landing; before the
// real run another machine resumed the bead and landed another commit, which
// merged. The real run, handed the preview's would_close_only entries, leaves
// the bead pending (negative) with its ref; the bare id closes it through the
// new landing.
func TestSweepOnlyPinSkipsALandingThePreviewDidNotShow(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	landAndFinish(t, a, "x-1")
	dry, err := intent.Sweep(bg, a.env, mergedForge{}, true)
	if err != nil || !slices.Equal(dry.WouldCloseOnly, []string{"x-1@" + prSHA}) {
		t.Fatalf("preview: %+v, %v", dry, err)
	}
	b := client(t, remote, "B", bd)
	if out, err := intent.ClaimResume(bg, b.env, "x-1"); err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("resume: %+v, %v", out, err)
	}
	if out, err := intent.Land(bg, b.env, "x-1", intent.LandOpts{Ref: prRef, SHA: "def5678"}); err != nil || out.Outcome != intent.OutcomeLanded {
		t.Fatalf("land: %+v, %v", out, err)
	}
	if out, err := intent.Release(bg, b.env, "x-1", "done"); err != nil || out.Outcome != intent.OutcomeReleased {
		t.Fatalf("release: %+v, %v", out, err)
	}
	out, err := intent.SweepOnly(bg, a.env, mergedForge{}, false, dry.WouldCloseOnly)
	if err != nil || len(out.Closed) != 0 || !slices.Equal(out.Pending, []string{"x-1"}) || !out.Negative() {
		t.Fatalf("pinned: %+v, %v", out, err)
	}
	if liveSHA(t, a, "x-1") == "" || bd.beads["x-1"].Status == "closed" {
		t.Fatal("a pinned run closed the bead through a landing the preview did not show")
	}
	out, err = intent.SweepOnly(bg, a.env, mergedForge{}, false, []string{"x-1"})
	if err != nil || !slices.Equal(out.Closed, []string{"x-1"}) {
		t.Errorf("bare id: %+v, %v", out, err)
	}
}
