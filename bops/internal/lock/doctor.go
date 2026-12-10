package lock

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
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
// and its URLs can differ from the one fetch used (pushurl, or url, either
// set more than once; get-url --push without --all prints only the first). lock runs only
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
			"'s push URLs, which `git remote get-url --push --all " + remote + "` lists, or, behind a GitLab IP restriction, connect from an allowed network: `git push --dry-run " + remote + " HEAD`" + noPrompt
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

	// Several push URLs are several arbiters for one claim (bops-azhj): refuse
	// before any probe is pushed.
	if err := l.CheckPushURLs(ctx); err != nil {
		next := "leave one push URL on " + r + ": `git remote get-url --push --all " + r + "` lists them, `git remote set-url --delete --push " + r + " <url>` removes one (a remote with no pushurl pushes to each of its url values instead), then rerun bops doctor"
		if CodeOf(err) == CodeGit {
			next = "git could not list " + r + "'s push URLs: run `git remote get-url --push --all " + r + "` and fix what it reports, then rerun bops doctor"
		}
		d.Add(failed("push", err, next))
		d.skip("lock")
		return d
	}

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

	if !d.Add(l.pushCheck(ctx, d.ProbeRef, first)) {
		d.skip("lock")
		return d
	}

	check, probeSHA := l.probeLock(ctx, d.ProbeRef, first)
	d.Add(check)
	// The delete outlives a cancelled ctx (Ctrl-C, a deadline): the probe is
	// ours to remove, and it gets its own short bound.
	cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), probeCleanupTimeout)
	defer stop()
	if warning := l.removeProbe(cleanup, d.ProbeRef, probeSHA); warning != "" {
		d.Warnings = append(d.Warnings, warning)
	}
	return d
}

// pushCheck dry-runs the probe's create-only push to the lock remote by its
// name, as the lock pushes. git pushes to each of the remote's push URLs (its
// pushurl values, or with none its url values) in turn and prints a "To <url>"
// block for each it reaches: a refusal of the ref there does not stop it,
// while a URL it cannot reach or that refuses the credentials ends the push
// (git 2.56), in an error that names that URL or, over ssh, only its host.
// The check passes only when git exits 0 and every block says the ref would
// be pushed. A failure's detail names each URL whose block refused the ref.
// Its code is git's whole output's, read as failure reads a lock push's:
// refused credentials, then a reason the forge named, else unreachable, which
// a block's refusal alone also reads as. For a block's refusal, next names
// this run's probe ref and points at the reason detail gives, after the step
// for where git stopped, if it did.
func (l *Lock) pushCheck(ctx context.Context, ref, sha string) Check {
	r := l.remote()
	out, err := l.Git.Run(ctx, Cmd{Args: []string{
		"push", "--dry-run", "--porcelain", "--no-verify", r,
		"--force-with-lease=" + ref + ":", sha + ":" + ref,
	}})
	blocks := porcelainBlocks(out.Stdout, ref, r)
	var refused []string
	for _, b := range blocks {
		if b.status != pushed {
			refused = append(refused, Scrub(b.url)+": "+Scrub(b.summary))
		}
	}
	if err == nil && len(blocks) > 0 && len(refused) == 0 {
		detail := r + " accepts a push from this account (dry run, nothing written)"
		if len(blocks) > 1 {
			detail = fmt.Sprintf("%s accepts a push from this account at each of its %d push URLs (dry run, nothing written)", r, len(blocks))
		}
		return Check{ID: "push", Status: CheckOK, Detail: detail}
	}
	var fail error
	if err == nil && len(refused) > 0 { // "=": git exits 0 for a ref already there
		fail = &Error{Code: CodeUnreachable, Err: errors.New("git refused the ref at a push URL")}
	} else {
		fail = l.failure(out, err)
	}
	next := nextFor(fail, r, true, authNext(r, "push"), "check the network and "+r+"'s push URLs: `git push --dry-run "+r+" HEAD`")
	if len(refused) > 0 {
		// No rerun here: after a forge's "do not retry" it would contradict it.
		step := "git refused " + ref + " at each push URL detail names, for the reason given there (the URL is shown without its credentials): check it with `git ls-remote <url> " + ref + "`"
		if strings.Contains(out.Stderr, "fatal:") {
			next += "; and " + step // git also stopped at a push URL
		} else {
			next = step
		}
	}
	c := failed("push", fail, next)
	if len(refused) > 0 {
		c.Detail = r + " refused the dry run at " + strings.Join(refused, "; ") + "; " + c.Detail
	}
	return c
}

// pushBlock is the status git gave ref at one push URL.
type pushBlock struct {
	url, summary string
	status       pushStatus
}

// porcelainBlocks reads git's porcelain push output for ref one "To <url>"
// block at a time, in order: a push to a remote with several push URLs
// prints a block for each URL it reaches. A status before any block is
// remote's. summary is the status line's "<summary> (<reason>)".
func porcelainBlocks(stdout, ref, remote string) []pushBlock {
	var blocks []pushBlock
	url := remote
	for _, line := range strings.Split(stdout, "\n") {
		if u, ok := strings.CutPrefix(line, "To "); ok {
			url = u
			continue
		}
		if st := parsePorcelain(line, ref); st != noStatus {
			f := strings.SplitN(line, "\t", 3) // parsePorcelain saw at least 3 fields
			blocks = append(blocks, pushBlock{url: url, summary: f[2], status: st})
		}
	}
	return blocks
}

// probeLock makes the pushes the lock makes: a create-only push, which must
// succeed, then a second create-only push of another commit, which must not.
// It also returns the sha the probe may hold on the remote now, for removeProbe's
// lease: first, or second where the remote let it overwrite first, and empty
// where the first push was refused and nothing was written.
func (l *Lock) probeLock(ctx context.Context, ref, first string) (Check, string) {
	const unsupported = "the claim lock cannot run against this remote: allow pushes to refs/bops/* with --force-with-lease in the forge's ref rules or protections (SPEC §11)"
	r := l.remote()
	write := "wrote and deleted the probe ref " + ref + " on " + r + ": "
	st, out, err := l.push(ctx, ref, first, "")
	// A hook's rejection that names the forge's reason is not its ref rules.
	named := st == rejected && hookRejected(out.Stdout) && forgeRefused(out.Stderr)
	switch {
	case st == rejected && !named:
		return Check{ID: "lock", Status: CheckFail, Code: CodeLockUnsupported, Detail: r + " refused a create-only push to " + ref + ": " + Scrub(out.Stdout+" "+out.Stderr), Next: unsupported}, l.writtenAt(out, ref, first)
	case st != pushed:
		// With no status git may have written it; a refusal wrote nothing, unless
		// another push URL's block says it took the ref.
		written := first
		if st == rejected {
			written = l.writtenAt(out, ref, first)
		}
		err = l.failure(out, err)
		return failed("lock", err, nextFor(err, r, true, authNext(r, "lock"), "rerun bops doctor; if it keeps failing, check "+r+" with `git push --dry-run "+r+" HEAD`")), written
	}
	second, cerr := l.commit(ctx, "probe", 0)
	if cerr != nil {
		return failed("lock", cerr, "check that this is a writable git repository: `git status`"), first
	}
	st, out, err = l.push(ctx, ref, second, "")
	switch {
	case st == pushed:
		return Check{ID: "lock", Status: CheckFail, Code: CodeLockUnsupported, Detail: write + "a second create-only push overwrote it, so two runs could both claim one bead", Next: unsupported}, second
	case st == noStatus || st == rejected && hookRejected(out.Stdout) && forgeRefused(out.Stderr):
		// A hook naming a forge reason refused it, not the lease.
		err = l.failure(out, err)
		return failed("lock", err, nextFor(err, r, true, authNext(r, "lock"), "rerun bops doctor")), first
	}
	return Check{ID: "lock", Status: CheckOK, Detail: write + "a create-only push succeeded and a second one was refused"}, first
}

// probeCleanupTimeout bounds the probe's delete, which runs on a context that
// a cancelled doctor does not cancel, so the probe does not outlive it.
const probeCleanupTimeout = 30 * time.Second

// oneLine is remote text as a warning shows it: scrubbed of credentials,
// control sequences and text-hiding runes, with every run of whitespace a
// single space, so a server cannot start a line of its own or overwrite one.
func oneLine(s string) string {
	return strings.Join(strings.Fields(Scrub(s)), " ")
}

// writtenAt is sha when any push URL's block in out says the push created ref,
// and empty when none does. A push to several URLs can be refused at one and
// accepted at another, so a refusal alone does not say nothing was written.
func (l *Lock) writtenAt(out Output, ref, sha string) string {
	for _, b := range porcelainBlocks(out.Stdout, ref, l.remote()) {
		if b.status == pushed {
			return sha
		}
	}
	return ""
}

// removeProbe deletes the probe by the remote's name, with a lease on sha, the
// value the probe pushed (known here, not read back), and returns a warning
// with the command to run unless every push URL's block says it deleted the
// ref. The probe was pushed by the remote's name, so git wrote it to each push
// URL; the delete reaches the same URLs, which the fetch URL's ls-remote could
// not tell (bops-2se6). An empty sha means nothing was written.
func (l *Lock) removeProbe(ctx context.Context, ref, sha string) string {
	if sha == "" {
		return ""
	}
	_, out, err := l.push(ctx, ref, "", sha)
	blocks := porcelainBlocks(out.Stdout, ref, l.remote())
	var kept []string
	absent := 0
	for _, b := range blocks {
		switch {
		case b.status == pushed:
		case b.summary == "[rejected] (stale info)":
			absent++ // git's own lease failure: the ref is not at sha there, so not our probe. A server's "[remote rejected]" is another matter
		default:
			kept = append(kept, oneLine(b.url)+": "+oneLine(b.summary))
		}
	}
	// git exits non-zero for a stale lease; a fatal: is a URL it could not reach.
	explained := err == nil || absent > 0 && !strings.Contains(out.Stderr, "fatal:")
	if len(blocks) > 0 && len(kept) == 0 && explained {
		return ""
	}
	where := l.remote()
	if len(kept) > 0 {
		where += " (kept at " + strings.Join(kept, "; ") + ")"
	}
	return fmt.Sprintf("the probe ref may still be on %s; remove it with `git push --no-verify %s :%s`", where, l.remote(), ref)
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
