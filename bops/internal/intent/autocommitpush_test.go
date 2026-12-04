package intent_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/bdx"
	"github.com/extremenelson/beads-ops/bops/internal/intent"
)

// pushWarnings collects what env passes PushWarn.
func pushWarnings(env *intent.Env) *[]string {
	var got []string
	env.PushWarn = func(w string) { got = append(got, w) }
	return &got
}

// A command whose ledger push runs under dolt.auto-commit batch or off adds
// doctor's warning, once however many pushes it makes, and still pushes;
// under on, or when bd gives no policy, it adds nothing.
func TestALedgerPushWarnsUnderBatchOrOffAutoCommit(t *testing.T) {
	for _, mode := range []string{"batch", "off", "on", ""} {
		t.Run("mode="+mode, func(t *testing.T) {
			remote, bd := bareRemote(t), newBD()
			bd.add("x-1")
			bd.add("x-2")
			bd.autoCommit = mode
			a := client(t, remote, "A", bd)
			mustClaim(t, a, "x-1")
			mustClaim(t, a, "x-2")
			got := pushWarnings(a.env)
			if _, err := intent.Land(bg, a.env, "x-1", intent.LandOpts{Ref: prRef, SHA: prSHA}); err != nil {
				t.Fatal(err)
			}
			if out, err := intent.Release(bg, a.env, "x-2", "scope"); err != nil || out.LedgerPending {
				t.Fatalf("%+v, %v", out, err)
			}
			if n := bd.count("dolt push"); n != 2 {
				t.Errorf("pushes = %d, want 2", n)
			}
			if n := bd.count("config get dolt.auto-commit"); n != 1 {
				t.Errorf("policy read %d times, want once per command", n)
			}
			switch mode {
			case "batch", "off":
				if len(*got) != 1 || !strings.HasPrefix((*got)[0], "dolt.auto-commit is "+mode+", not on: ") {
					t.Errorf("warnings = %q", *got)
				}
			default:
				if len(*got) != 0 {
					t.Errorf("warnings = %q, want none", *got)
				}
			}
		})
	}
}

// A policy bd cannot report is no push warning: doctor says it was not
// checked, and the push goes on.
func TestALedgerPushWhosePolicyReadFailsDoesNotWarn(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	bd.fail = func(args []string) error {
		if args[0] == "config" {
			return errors.New("bd config get: exit status 1")
		}
		return nil
	}
	got := pushWarnings(a.env)
	if _, err := intent.Sync(bg, a.env, false); err != nil {
		t.Fatal(err)
	}
	if len(*got) != 0 || bd.count("dolt push") != 1 {
		t.Errorf("warnings = %q, pushes = %d", *got, bd.count("dolt push"))
	}
}

// With no PushWarn bd is not asked, and a push that makes no try (a ledger
// stuck on a conflict) commits nothing, so it does not ask either.
func TestNoPolicyReadWithoutAPushThatCommits(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	bd.autoCommit = "batch"
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	if _, err := intent.Sync(bg, a.env, false); err != nil {
		t.Fatal(err)
	}
	if n := bd.count("config"); n != 0 {
		t.Errorf("policy read %d times with no PushWarn", n)
	}
	bd.fail = func(args []string) error {
		if strings.Join(args, " ") == "dolt pull" {
			return errors.New("Error: merge origin/main: merge conflicts in issues require operator resolution; merge aborted and working set restored")
		}
		return nil
	}
	got := pushWarnings(a.env)
	_, _ = intent.Sync(bg, a.env, false)
	if n := bd.count("config"); n != 0 || len(*got) != 0 {
		t.Errorf("a stuck ledger's push read the policy %d times: %q", n, *got)
	}
}

// lock.mode none's claim pushes, so it warns too.
func TestALockOffClaimWarnsUnderBatchAutoCommit(t *testing.T) {
	bd := newBD()
	bd.add("x-1")
	bd.remotes = `[{"name":"origin","url":"git+file:///nowhere"}]`
	bd.autoCommit = "batch"
	r := lockOffRig(t, "A", bd)
	got := pushWarnings(r.env)
	if out, err := intent.Claim(bg, r.env, "x-1", false); err != nil || out.Outcome != intent.OutcomeClaimed {
		t.Fatalf("%+v, %v", out, err)
	}
	if len(*got) != 1 || bd.count("dolt push") != 1 {
		t.Errorf("warnings = %q, pushes = %d", *got, bd.count("dolt push"))
	}
}

// hangingConfig is a bd whose `config get` answers only when its context
// ends, standing in for a bd stuck behind the store's lock.
type hangingConfig struct{ bdx.Runner }

func (h hangingConfig) Run(ctx context.Context, args ...string) ([]byte, error) {
	if args[0] == "config" {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return h.Runner.Run(ctx, args...)
}

// A policy read that hangs gives up after a few seconds: the push after it
// still runs, with the command's budget nearly whole, and nothing is warned.
func TestAHangingPolicyReadDoesNotStopThePush(t *testing.T) {
	remote, bd := bareRemote(t), newBD()
	bd.add("x-1")
	a := client(t, remote, "A", bd)
	mustClaim(t, a, "x-1")
	a.env.BD = hangingConfig{bd}
	got := pushWarnings(a.env)
	ctx, cancel := context.WithTimeout(bg, time.Minute)
	defer cancel()
	start := time.Now()
	if _, err := intent.Sync(ctx, a.env, false); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 30*time.Second {
		t.Errorf("sync took %v", took)
	}
	if len(*got) != 0 || bd.count("dolt push") != 1 {
		t.Errorf("warnings = %q, pushes = %d", *got, bd.count("dolt push"))
	}
}
