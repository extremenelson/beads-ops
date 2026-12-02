package lock

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// probeRoot holds the refs doctor writes. They sit under refs/bops/, which is
// what a remote must accept (SPEC §11), but outside claims, so nothing that
// reads claims ever sees one.
const probeRoot = "refs/bops/doctor/"

// Check statuses.
const (
	CheckOK   = "ok"
	CheckFail = "fail"
	CheckSkip = "skip" // an earlier check failed, so this one could not run
)

// Check is one thing doctor verified.
type Check struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Detail string `json:"detail"`
	Code   string `json:"code,omitempty"`
	Next   string `json:"next,omitempty"`
}

// Diagnosis is what doctor found. ProbeRef names the ref it created and
// deleted on the remote to test the lock.
type Diagnosis struct {
	Remote   string   `json:"remote"`
	ProbeRef string   `json:"probe_ref"`
	Checks   []Check  `json:"checks"`
	Failed   []string `json:"failed"`
	Warnings []string `json:"warnings"`
}

// Add records a check, and a failure in Failed. It reports whether c passed.
// A caller adds checks this package cannot make, such as the Dolt remote's.
func (d *Diagnosis) Add(c Check) bool {
	d.Checks = append(d.Checks, c)
	if c.Status == CheckFail {
		d.Failed = append(d.Failed, c.ID)
	}
	return c.Status == CheckOK
}

func (d *Diagnosis) skip(ids ...string) {
	for _, id := range ids {
		d.Checks = append(d.Checks, Check{ID: id, Status: CheckSkip, Detail: "not run: an earlier check failed"})
	}
}

func failed(id string, err error, next string) Check {
	return Check{ID: id, Status: CheckFail, Detail: Scrub(err.Error()), Code: CodeOf(err), Next: next}
}

// nextFor gives the step that fixes a remote failure, by its code, or for a
// forge that named a reason other than credentials, by that. write says the
// check pushed: only a write is refused for an archived or read-only
// repository or a maintenance window.
func nextFor(err error, remote string, write bool, auth, other string) string {
	var e *Error
	switch {
	case errors.As(err, &e) && e.forgeReason && e.Code == CodeForgeRefused && write:
		return "do not retry: a person must act on the reason " + remote + " gave in the forge's lines of detail: connect from a network its IP allow list permits, or point " + remote + " at a repository that is not disabled or archived"
	case errors.As(err, &e) && e.forgeReason && e.Code == CodeForgeRefused:
		return "do not retry: a person must act on the reason " + remote + " gave in the forge's lines of detail: connect from a network its IP allow list permits, or point " + remote + " at a repository that is not disabled"
	case errors.As(err, &e) && e.forgeReason && write:
		return "wait out the rate limit, maintenance or read-only spell " + remote + " named in the forge's lines of detail, then rerun bops doctor"
	case errors.As(err, &e) && e.forgeReason:
		return "wait out the rate limit " + remote + " named in the forge's lines of detail, then rerun bops doctor"
	case CodeOf(err) == CodeAuth:
		return auth
	}
	return other
}

// authNext is the git_auth step for a check, the fixes the troubleshooting
// table in docs/howto-claim-lock.md lists: a forge that refuses access (a
// gitolite DENIED, GitLab's "could not be found or you don't have
// permission", also its answer for an IP restriction) looks the same as bad
// credentials. A fetch needs only read access; a push needs write access,
// and its URL can differ from the one fetch used (pushurl). lock runs only
// once the push dry run passed, and a hook's per-ref refusal there reads as
// lock_unsupported, so its git_auth is credentials that stopped working
// during the probe, or a server that checks write access only on a real push.
func authNext(remote, check string) string {
	const noPrompt = " must work with no prompt (GIT_TERMINAL_PROMPT=0, ssh BatchMode=yes)"
	switch check {
	case "fetch":
		return "fix the credentials for " + remote + " (SSH keys or the credential helper), get this user read access to the repository, correct a misspelled repository path in " + remote +
			"'s URL, or, behind a GitLab IP restriction, connect from an allowed network: `git ls-remote " + remote + "`" + noPrompt
	case "push":
		return "fix the credentials for " + remote + " (SSH keys or the credential helper), get this user write access to the repository, correct a misspelled repository path in " + remote +
			"'s push URL if `git remote get-url --push " + remote + "` differs from its URL, or, behind a GitLab IP restriction, connect from an allowed network: `git push --dry-run " + remote + " HEAD`" + noPrompt
	case "lock":
		return "the push check's dry run passed, so either the credentials for " + remote + " stopped working during the probe (expired, revoked, or a flaky credential helper) or " + remote +
			" checks write access only on a real push, which a dry run does not make: fix the credentials or get this user write access to the repository, then rerun bops doctor, whose probe makes that real push"
	}
	return "fix the credentials for " + remote
}

// Doctor checks that the lock remote (lock.remote, default origin) exists, can
// be read and written, and supports the claim lock: a create-only push under refs/bops/ that a second create-only
// push cannot overwrite. That needs a write, so it creates a probe ref under
// refs/bops/doctor/ and deletes it with a lease. Claim refs are never touched.
// The first check keeps the id "origin" whatever the remote is named.
func (l *Lock) Doctor(ctx context.Context) *Diagnosis {
	d := &Diagnosis{Checks: []Check{}, Failed: []string{}, Warnings: []string{}}
	r := l.remote()

	url, err := l.RemoteURL(ctx)
	if err != nil {
		d.Add(failed("origin", err, "git remote add "+r+" <url>, or set lock.remote (BOPS_LOCK_REMOTE) to the remote beside the Dolt ledger"))
		d.skip("fetch", "push", "lock")
		return d
	}
	d.Remote = Scrub(url)
	d.Add(Check{ID: "origin", Status: CheckOK, Detail: r + " is " + d.Remote})

	if _, _, err := l.lsRemote(ctx, claimsRoot+"*"); err != nil {
		d.Add(failed("fetch", err, nextFor(err, r, false,
			authNext(r, "fetch"),
			"check the network and "+r+"'s URL: `git ls-remote "+r+"`")))
		d.skip("push", "lock")
		return d
	}
	d.Add(Check{ID: "fetch", Status: CheckOK, Detail: "read refs under " + claimsRoot + " from " + r})

	nonce := make([]byte, 6)
	if _, err := rand.Read(nonce); err != nil {
		d.Add(failed("push", &Error{Code: CodeGit, Err: err}, "rerun bops doctor"))
		d.skip("lock")
		return d
	}
	d.ProbeRef = probeRoot + hex.EncodeToString(nonce)
	first, err := l.commit(ctx, "probe", 0)
	if err != nil {
		d.Add(failed("push", err, "check that this is a writable git repository: `git status`"))
		d.skip("lock")
		return d
	}

	if err := l.dryRun(ctx, d.ProbeRef, first); err != nil {
		d.Add(failed("push", err, nextFor(err, r, true,
			authNext(r, "push"),
			"check the network and "+r+"'s URL: `git push --dry-run "+r+" HEAD`")))
		d.skip("lock")
		return d
	}
	d.Add(Check{ID: "push", Status: CheckOK, Detail: r + " accepts a push from this account (dry run, nothing written)"})

	d.Add(l.probeLock(ctx, d.ProbeRef, first))
	if warning := l.removeProbe(ctx, d.ProbeRef); warning != "" {
		d.Warnings = append(d.Warnings, warning)
	}
	return d
}

func (l *Lock) dryRun(ctx context.Context, ref, sha string) error {
	out, err := l.Git.Run(ctx, Cmd{Args: []string{
		"push", "--dry-run", "--porcelain", "--no-verify", l.remote(),
		"--force-with-lease=" + ref + ":", sha + ":" + ref,
	}})
	if parsePorcelain(out.Stdout, ref) == pushed {
		return nil
	}
	return l.failure(out, err)
}

// probeLock makes the pushes the lock makes: a create-only push, which must
// succeed, then a second create-only push of another commit, which must not.
func (l *Lock) probeLock(ctx context.Context, ref, first string) Check {
	const unsupported = "the claim lock cannot run against this remote: allow pushes to refs/bops/* with --force-with-lease in the forge's ref rules or protections (SPEC §11)"
	r := l.remote()
	write := "wrote and deleted the probe ref " + ref + " on " + r + ": "
	st, out, err := l.push(ctx, ref, first, "")
	// A hook's rejection that names the forge's reason is not its ref rules.
	named := st == rejected && hookRejected(out.Stdout) && forgeRefused(out.Stderr)
	switch {
	case st == rejected && !named:
		return Check{ID: "lock", Status: CheckFail, Code: CodeLockUnsupported, Detail: r + " refused a create-only push to " + ref + ": " + Scrub(out.Stdout+" "+out.Stderr), Next: unsupported}
	case st != pushed:
		err = l.failure(out, err)
		return failed("lock", err, nextFor(err, r, true, authNext(r, "lock"), "rerun bops doctor; if it keeps failing, check "+r+" with `git push --dry-run "+r+" HEAD`"))
	}
	second, cerr := l.commit(ctx, "probe", 0)
	if cerr != nil {
		return failed("lock", cerr, "check that this is a writable git repository: `git status`")
	}
	st, out, err = l.push(ctx, ref, second, "")
	switch {
	case st == pushed:
		return Check{ID: "lock", Status: CheckFail, Code: CodeLockUnsupported, Detail: write + "a second create-only push overwrote it, so two runs could both claim one bead", Next: unsupported}
	case st == noStatus || st == rejected && hookRejected(out.Stdout) && forgeRefused(out.Stderr):
		// A hook naming a forge reason refused it, not the lease.
		err = l.failure(out, err)
		return failed("lock", err, nextFor(err, r, true, authNext(r, "lock"), "rerun bops doctor"))
	}
	return Check{ID: "lock", Status: CheckOK, Detail: write + "a create-only push succeeded and a second one was refused"}
}

// removeProbe deletes the probe with a lease on its current value, and returns
// a warning with the command to run if it is still there.
func (l *Lock) removeProbe(ctx context.Context, ref string) string {
	sha, found, err := l.lsRemote(ctx, ref)
	if err == nil && !found {
		return ""
	}
	if err == nil {
		if st, _, _ := l.push(ctx, ref, "", sha); st == pushed {
			return ""
		}
	}
	return fmt.Sprintf("the probe ref may still be on %[1]s; remove it with `git push --no-verify %[1]s :%[2]s`", l.remote(), ref)
}

// lsRemote reads refs matching pattern on the lock remote and returns the first match.
func (l *Lock) lsRemote(ctx context.Context, pattern string) (sha string, found bool, err error) {
	out, runErr := l.Git.Run(ctx, Cmd{Args: []string{"ls-remote", l.remote(), pattern}})
	if runErr != nil {
		return "", false, l.failure(out, runErr)
	}
	for _, line := range strings.Split(out.Stdout, "\n") {
		if f := strings.Fields(line); len(f) == 2 {
			return f[0], true, nil
		}
	}
	return "", false, nil
}
