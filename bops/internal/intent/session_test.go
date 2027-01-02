package intent_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
)

// hundredReady is a bd ready listing of n workable beads.
func hundredReady(n int) []byte {
	rows := []string{}
	for k := 0; k < n; k++ {
		rows = append(rows, fmt.Sprintf(`{"id":"r-%03d","title":"ready bead %d with an ordinary title","description":"d","acceptance_criteria":"ac","status":"open","priority":2,"issue_type":"task","owner":"o","created_at":"2026-10-01T00:00:00Z","updated_at":"2026-10-01T00:00:00Z"}`, k, k))
	}
	return []byte("[" + strings.Join(rows, ",") + "]")
}

func TestSessionStartIsSmallOnAHundredBeads(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.ready = hundredReady(100)
	bd.prime = "# Beads Issue Tracker Active\n\nUse bd for task tracking."
	for _, id := range []string{"x-1", "x-2", "x-3"} {
		bd.add(id)
	}
	a := client(t, remote, "A", bd)
	for _, id := range []string{"x-1", "x-2", "x-3"} {
		mustClaim(t, a, id)
	}
	other := client(t, remote, "B", bd)
	other.env.Lock.Now = func() time.Time { return time.Now().Add(-3 * time.Hour) }
	bd.add("x-old")
	mustClaim(t, other, "x-old")
	bd.calls = nil

	out, err := intent.SessionStart(bg, a.env)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(out.Mine, []string{"x-1", "x-2", "x-3"}) || out.ReadyCount != 100 || out.Stale != 1 || !out.Synced {
		t.Errorf("got %+v", out)
	}
	if out.Prime != bd.prime {
		t.Errorf("prime = %q", out.Prime)
	}
	facts := *out
	facts.Prime = ""
	b, _ := json.Marshal(facts)
	const envelope = `{"contract":1,"command":"session-start","ok":true}`
	if n := len(b) + len(envelope); n >= 1024 {
		t.Errorf("facts are %d bytes, want under 1 kB: %s", n, b)
	}
	for _, c := range bd.calls {
		if c[0] == "dolt" && c[1] == "push" {
			t.Error("session-start must not push")
		}
		if c[0] == "prime" && !slices.Contains(c, "--mcp") {
			t.Errorf("prime must be the minimal form: %v", c)
		}
	}
}

func TestSessionStartStillReportsWhenSyncFails(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.prime = "rules"
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	if err := os.Rename(remote, remote+".away"); err != nil {
		t.Fatal(err)
	}

	out, err := intent.SessionStart(bg, a.env)
	if err == nil || !strings.Contains(err.Error(), "sync failed") {
		t.Fatalf("err = %v", err)
	}
	if out == nil || out.Synced || !slices.Equal(out.Mine, []string{"x-1"}) || out.Prime != "rules" || out.ReadyCount != 2 {
		t.Errorf("a failed sync must still give the rest: %+v", out)
	}
}

func TestSessionStartCapsAHugePrime(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.prime = strings.Repeat("é", 4000) // a PRIME.md override can be any size
	a := client(t, remote, "A", bd)

	out, err := intent.SessionStart(bg, a.env)
	if err != nil {
		t.Fatal(err)
	}
	body, marker, found := strings.Cut(out.Prime, "\n… (cut at 3000 bytes")
	if !found || len(body) > 3000 || !strings.HasSuffix(marker, "run `bd prime` for the rest)") || !strings.HasPrefix(out.Prime, "é") {
		t.Errorf("prime not capped cleanly: %d bytes, ends %q", len(out.Prime), out.Prime[len(out.Prime)-60:])
	}
	if strings.ContainsRune(body, '�') || !strings.HasSuffix(body, "é") {
		t.Error("the cut split a character")
	}
}

func TestSessionStartWarnsAndContinuesWhenAPartFails(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.prime = "rules"
	a := client(t, remote, "A", bd)
	bd.fail = func(args []string) error {
		if args[0] == "ready" {
			return fmt.Errorf("ready broke")
		}
		return nil
	}

	out, err := intent.SessionStart(bg, a.env)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Warnings) != 1 || !strings.HasPrefix(out.Warnings[0], "next: ") || out.Prime != "rules" {
		t.Errorf("got %+v", out)
	}
}

// neverPulls is a bd whose pull runs until its context ends, as one on a slow
// link does.
type neverPulls struct{ *fakeBD }

func (n neverPulls) Run(ctx context.Context, args ...string) ([]byte, error) {
	if len(args) >= 2 && args[0] == "dolt" && args[1] == "pull" {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return n.fakeBD.Run(ctx, args...)
}

// A pull that would take session-start's whole budget is cut off early, so
// the hook still gets every other fact before its deadline (bops-9rb).
func TestSessionStartLeavesTimeAfterASlowPull(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.prime = "rules"
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	a.env.BD = neverPulls{bd}
	a.env.PullReserve = 2 * time.Second

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := intent.SessionStart(ctx, a.env)
	if ctx.Err() != nil {
		t.Fatal("session-start ran into its own deadline")
	}
	if err == nil || !strings.Contains(err.Error(), "did not finish in the") || !strings.Contains(err.Error(), "bops sync") {
		t.Fatalf("err = %v, want the cut-off pull named with bops sync", err)
	}
	if out == nil || out.Synced || !slices.Equal(out.Mine, []string{"x-1"}) || out.Prime != "rules" || out.ReadyCount != 2 {
		t.Errorf("the rest of the document must still come: %+v", out)
	}
}

// session-start's stale count leaves out a parked claim: it reads the old
// refs' beads in one batched bd show, as stale does, and counts an orphan,
// a closed or missing bead's ref, and one whose bead it could not read, in
// time or at all, which it warns of.
func TestSessionStartDoesNotCountAParkedClaim(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		show         func() error
		stale        int
		warn         bool
	}{
		{"blocked", "blocked", nil, 0, false},
		{"open", "open", nil, 1, false},
		{"closed", "closed", nil, 1, false},
		{"missing", "blocked", func() error { return errors.New("no issues found matching the provided IDs") }, 1, false},
		{"bd down", "blocked", func() error { return errors.New("bd down") }, 1, true},
	} {
		remote, bd := bareRemote(t), newBD()
		bd.add("x-old")
		bd.prime = "rules"
		a := client(t, remote, "A", bd)
		other := client(t, remote, "B", bd)
		other.env.Lock.Now = func() time.Time { return time.Now().Add(-3 * time.Hour) }
		mustClaim(t, other, "x-old")
		bd.beads["x-old"].Status = tc.status // its run: label stays
		if tc.show != nil {
			bd.fail = func(args []string) error {
				if args[0] == "show" {
					return tc.show()
				}
				return nil
			}
		}
		bd.calls = nil
		out, err := intent.SessionStart(bg, a.env)
		if err != nil {
			t.Fatal(err)
		}
		warned := slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.Contains(w, "1 old claim refs whose beads were not read") })
		if out.Stale != tc.stale || warned != tc.warn || bd.count("show") != 1 || out.Prime != "rules" {
			t.Errorf("%s: stale = %d, want %d; warned %v; show calls %d (%+v)", tc.name, out.Stale, tc.stale, warned, bd.count("show"), out)
		}
	}
}

// A bd show that does not answer is stopped at session-start's read clock:
// the ref whose bead it did not read is counted, with a warning, and the
// ready count and prime still come.
func TestSessionStartStopsItsBeadReadsAtTheirClock(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-old")
	bd.prime = "rules"
	a := client(t, remote, "A", bd)
	other := client(t, remote, "B", bd)
	other.env.Lock.Now = func() time.Time { return time.Now().Add(-3 * time.Hour) }
	mustClaim(t, other, "x-old")
	bd.beads["x-old"].Status = "blocked" // parked, were it read
	bd.failCtx = func(ctx context.Context, args []string) error {
		if args[0] != "show" {
			return nil
		}
		select {
		case <-ctx.Done(): // a real bd is stopped here
			return ctx.Err()
		case <-time.After(20 * time.Second):
			return nil // answers, far past the clock
		}
	}
	start := time.Now()
	out, err := intent.SessionStart(bg, a.env)
	if err != nil {
		t.Fatal(err)
	}
	warned := slices.ContainsFunc(out.Warnings, func(w string) bool { return strings.Contains(w, "1 old claim refs whose beads were not read") })
	if out.Stale != 1 || !warned || out.Prime != "rules" || out.ReadyCount == 0 {
		t.Errorf("stale %d, warned %v (%+v)", out.Stale, warned, out)
	}
	if d := time.Since(start); d > 15*time.Second {
		t.Errorf("session-start took %s: its bead reads were not stopped at their clock", d)
	}
}

// remoteReads counts the claim-ref fetches and lists a command makes. With
// listed set, a list waits for it, so a test can show what it overlaps.
type remoteReads struct {
	lock.Git
	mu             sync.Mutex
	fetches, lists int
	listed         <-chan struct{}
	alone          bool // a list waited and nothing ran beside it
}

func (r *remoteReads) Run(ctx context.Context, c lock.Cmd) (lock.Output, error) {
	r.mu.Lock()
	switch {
	case slices.Contains(c.Args, "fetch"):
		r.fetches++
	case slices.Contains(c.Args, "ls-remote"):
		r.lists++
		if r.listed != nil {
			select {
			case <-r.listed:
			case <-time.After(5 * time.Second):
				r.alone = true
			}
		}
	}
	r.mu.Unlock()
	return r.Git.Run(ctx, c)
}

// The hook runs on every session start, so after a sync that worked nothing
// is read twice: one fetch of the claim refs, one in-progress list, and the
// remote's list of refs read beside that one (bops-0kod).
func TestSessionStartReadsTheClaimsOnce(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-old")
	a := client(t, remote, "A", bd)
	other := client(t, remote, "B", bd)
	other.env.Lock.Now = func() time.Time { return time.Now().Add(-3 * time.Hour) }
	mustClaim(t, other, "x-old")
	bd.calls = nil
	listed := make(chan struct{})
	once := sync.OnceFunc(func() { close(listed) })
	bd.fail = func(args []string) error {
		if args[0] == "list" {
			once()
		}
		return nil
	}
	git := &remoteReads{Git: a.git, listed: listed}
	a.env.Lock.Git = git

	out, err := intent.SessionStart(bg, a.env)
	if err != nil {
		t.Fatal(err)
	}
	if out.Stale != 1 || out.ReadyCount != 2 || !out.Synced || len(out.Warnings) != 0 {
		t.Errorf("got %+v", out)
	}
	inProgress := 0
	for _, c := range bd.calls {
		if c[0] == "list" && slices.Contains(c, "in_progress") {
			inProgress++
		}
	}
	if git.fetches != 1 || git.lists != 1 || inProgress != 1 {
		t.Errorf("%d fetches, %d remote lists, %d in-progress lists; want 1 of each", git.fetches, git.lists, inProgress)
	}
	if git.alone {
		t.Error("the remote's list of refs did not overlap the in-progress list")
	}
}

// A sync that failed vouches for nothing it read, so the stale count and the
// workable count each fetch the claim refs themselves.
func TestSessionStartFetchesAgainAfterAFailedSync(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	a := client(t, remote, "A", bd)
	bd.fail = func(args []string) error {
		if args[0] == "dolt" && args[1] == "pull" {
			return errors.New("pull broke")
		}
		return nil
	}
	git := &remoteReads{Git: a.git}
	a.env.Lock.Git = git

	if out, err := intent.SessionStart(bg, a.env); err == nil || out.Synced {
		t.Fatalf("err = %v, out = %+v", err, out)
	}
	if git.fetches != 3 {
		t.Errorf("%d fetches, want 3: sync's, the stale count's and the workable count's", git.fetches)
	}
}

// When the in-progress list fails beside the remote's list, the stale count
// is a warning and the rest still comes.
func TestSessionStartReportsWhenTheInProgressListFails(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.prime = "rules"
	a := client(t, remote, "A", bd)
	bd.fail = func(args []string) error {
		if args[0] == "list" && slices.Contains(args, "in_progress") {
			return errors.New("list broke")
		}
		return nil
	}

	out, err := intent.SessionStart(bg, a.env)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Warnings) != 1 || !strings.HasPrefix(out.Warnings[0], "stale: ") || out.ReadyCount != 2 || out.Prime != "rules" {
		t.Errorf("got %+v", out)
	}
}

// bd opens an embedded ledger one process at a time, so while other agents use
// it session-start's reads queue. They share one clock after the sync: each
// one it cuts off is skipped with a warning that its 0 is not a count, and
// what the sync and the run state say still comes (bops-ism9).
func TestSessionStartSkipsReadsABusyLedgerHoldsUp(t *testing.T) {
	for _, tc := range []struct {
		held         string // the bd command the ledger holds up
		skipped      []string
		prime        string
		stale, ready int
	}{
		{"prime", []string{"bd prime: ", "stale: ", "next: ", "needs_human: "}, "", 0, 0},
		{"list", []string{"stale: ", "next: ", "needs_human: "}, "rules", 0, 0},
		{"ready", []string{"next: ", "needs_human: "}, "rules", 1, 0},
	} {
		remote, bd := bareRemote(t), newBD()
		bd.add("x-1")
		bd.add("x-old")
		bd.prime = "rules"
		a := client(t, remote, "A", bd)
		other := client(t, remote, "B", bd)
		other.env.Lock.Now = func() time.Time { return time.Now().Add(-3 * time.Hour) }
		mustClaim(t, other, "x-old")
		mustClaim(t, a, "x-1")
		a.env.ExtrasClock = 2 * time.Second
		bd.failCtx = func(ctx context.Context, args []string) error {
			if args[0] != tc.held {
				return ctx.Err() // a bd started after the clock never runs
			}
			<-ctx.Done()
			return ctx.Err()
		}
		ctx, cancel := context.WithTimeout(bg, 30*time.Second)
		out, err := intent.SessionStart(ctx, a.env)
		if ctx.Err() != nil {
			t.Fatalf("%s: the read was not stopped", tc.held)
		}
		cancel()
		if err != nil {
			t.Fatalf("%s: %v", tc.held, err)
		}
		if len(out.Warnings) != len(tc.skipped) {
			t.Fatalf("%s: warnings %q, want one for each of %q", tc.held, out.Warnings, tc.skipped)
		}
		for i, w := range out.Warnings {
			if !strings.HasPrefix(w, tc.skipped[i]+"skipped, ") || (i > 0 || tc.held != "prime") && !strings.Contains(w, "0 is not a count") {
				t.Errorf("%s: warning %q, want %q skipped", tc.held, w, tc.skipped[i])
			}
		}
		if !out.Synced || !slices.Equal(out.Mine, []string{"x-1"}) || out.Prime != tc.prime || out.Stale != tc.stale || out.ReadyCount != tc.ready {
			t.Errorf("%s: got %+v", tc.held, out)
		}
	}
}
