package intent_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/extremenelson/beads-ops/bops/internal/intent"
)

// What bd 1.3.4, 1.5.0 and 1.5.1 print for a pull from a remote that holds no
// ledger, and what bd federation status then answers in a clone that never
// fetched one and in a clone that did.
const (
	emptyRemotePull = "bd dolt pull: exit status 1: Error: fetch from origin/main: Error 1105: fetch failed: no branches found in remote 'origin'"
	neverFetched    = `{"peers":[{"URL":"%URL%","Reachable":true,"ReachError":"","Status":{"LocalAhead":-1,"LocalBehind":-1,"Peer":"origin"}}],"pendingChanges":0,"schema_version":1}`
	onceFetched     = `{"peers":[{"URL":"%URL%","Reachable":true,"ReachError":"","Status":{"LocalAhead":1,"LocalBehind":0,"Peer":"origin"}}],"pendingChanges":0,"schema_version":1}`
)

func pullFails(bd *fakeBD, msg string) {
	bd.fail = func(args []string) error {
		if strings.Join(args, " ") == "dolt pull" {
			return errors.New(msg)
		}
		return nil
	}
}

func pushes(bd *fakeBD) int {
	n := 0
	for _, c := range bd.calls {
		if len(c) >= 2 && c[0] == "dolt" && c[1] == "push" {
			n++
		}
	}
	return n
}

// A new ledger's first sync has nothing to pull and publishes it (bops-yguy);
// a claim made before it, whose own pull failed the same way, has nothing
// left to re-check.
func TestSyncPublishesToARemoteWithNoLedgerYet(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	pullFails(bd, emptyRemotePull)
	bd.federation = []byte(neverFetched)
	mustClaim(t, a, "x-1")

	out, err := intent.Sync(bg, a.env, false)
	if err != nil || out.Pulled || !out.Pushed || pushes(bd) != 1 {
		t.Fatalf("sync: %+v, %v, %d pushes; want pushed, not pulled", out, err, pushes(bd))
	}
	st, err := intent.Status(bg, a.env, intent.StatusOpts{})
	if err != nil || st.LedgerPullFailed != nil {
		t.Errorf("status after the first publish: %+v, %v; want no failed pull", st.LedgerPullFailed, err)
	}
}

// Neither sync --no-push nor session-start publishes; both succeed and say
// what does.
func TestNoPushSyncOnARemoteWithNoLedgerYetSaysSo(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	a := client(t, remote, "A", bd)
	pullFails(bd, emptyRemotePull)
	bd.federation = []byte(neverFetched)
	says := func(ws []string) bool {
		return slices.ContainsFunc(ws, func(w string) bool {
			return strings.Contains(w, "no ledger yet") && strings.Contains(w, "`bops sync` publishes this one")
		})
	}
	out, err := intent.Sync(bg, a.env, true)
	if err != nil || out.Pulled || out.Pushed || !says(out.Warnings) {
		t.Errorf("sync --no-push: %+v, %v", out, err)
	}
	ss, err := intent.SessionStart(bg, a.env)
	if err != nil || !ss.Synced || !says(ss.Warnings) {
		t.Errorf("session-start: %+v, %v", ss, err)
	}
	if n := pushes(bd); n != 0 {
		t.Errorf("%d pushes, want none", n)
	}
}

// Any other failed pull still fails sync before it pushes, and so does an
// empty remote this clone has fetched a ledger from (it was removed, which
// may have been on purpose) or may have.
func TestSyncStillFailsOnOtherPullFailures(t *testing.T) {
	for _, tc := range []struct{ name, pull, federation, want string }{
		{"unreachable", "bd dolt pull: exit status 1: remote unreachable", neverFetched, "remote unreachable"},
		{"ledger removed from the remote", emptyRemotePull, onceFetched, "this clone has fetched one from it"},
		{"history not readable", emptyRemotePull, "not json", "could not be read"},
		{"no matching remote", emptyRemotePull, `{"peers":[],"pendingChanges":0}`, "could not be read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			remote, bd := bareRemote(t), newBD()
			a := client(t, remote, "A", bd)
			pullFails(bd, tc.pull)
			bd.federation = []byte(tc.federation)
			out, err := intent.Sync(bg, a.env, false)
			if err == nil || !strings.Contains(err.Error(), tc.want) || out.Pulled || out.Pushed || pushes(bd) != 0 {
				t.Fatalf("sync: %+v, %v, %d pushes; want an error with %q and no push", out, err, pushes(bd), tc.want)
			}
			if tc.pull == emptyRemotePull && !strings.Contains(err.Error(), "`bd dolt push`") {
				t.Errorf("error names no next step: %v", err)
			}
		})
	}
}

// With lock.mode none the ledger publishes to its Dolt remote the same way.
func TestLockOffSyncPublishesToARemoteWithNoLedgerYet(t *testing.T) {
	bd := newBD()
	r := lockOffRig(t, "A", bd)
	bd.remotes = `[{"name":"origin","url":"git+https://example.invalid/r.git"}]`
	pullFails(bd, emptyRemotePull)
	bd.federation = []byte(neverFetched)
	out, err := intent.Sync(bg, r.env, false)
	if err != nil || out.Pulled || !out.Pushed || pushes(bd) != 1 {
		t.Fatalf("sync: %+v, %v, %d pushes; want pushed, not pulled", out, err, pushes(bd))
	}
}
