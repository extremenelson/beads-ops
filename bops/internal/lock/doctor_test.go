package lock

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func doctorSide(t *testing.T) (*side, string) {
	t.Helper()
	r := bare(t)
	s := client(t, r, "doctor")
	return s, r
}

func checkOf(t *testing.T, d *Diagnosis, id string) Check {
	t.Helper()
	for _, c := range d.Checks {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("no %s check in %+v", id, d.Checks)
	return Check{}
}

func wantStatuses(t *testing.T, d *Diagnosis, want map[string]string) {
	t.Helper()
	for id, status := range want {
		if c := checkOf(t, d, id); c.Status != status {
			t.Errorf("%s: status %q, want %q (%+v)", id, c.Status, status, c)
		}
	}
}

func probeRefs(t *testing.T, remote string) string {
	t.Helper()
	return sh(t, remote, "for-each-ref", "refs/bops/")
}

func TestDoctorHealthyRemote(t *testing.T) {
	s, r := doctorSide(t)
	d := s.lock.Doctor(ctx)
	wantStatuses(t, d, map[string]string{"origin": CheckOK, "fetch": CheckOK, "push": CheckOK, "lock": CheckOK})
	if len(d.Failed) != 0 {
		t.Errorf("failed = %v", d.Failed)
	}
	if d.Remote != r {
		t.Errorf("remote = %q, want %q", d.Remote, r)
	}
	if !strings.HasPrefix(d.ProbeRef, "refs/bops/doctor/") {
		t.Errorf("probe ref = %q", d.ProbeRef)
	}
	if left := probeRefs(t, r); left != "" {
		t.Errorf("probe left on the remote: %s", left)
	}
	if len(d.Warnings) != 0 {
		t.Errorf("warnings = %v", d.Warnings)
	}
}

func TestDoctorNoOrigin(t *testing.T) {
	s, _ := doctorSide(t)
	sh(t, s.dir, "remote", "remove", "origin")
	d := s.lock.Doctor(ctx)
	wantStatuses(t, d, map[string]string{"origin": CheckFail, "fetch": CheckSkip, "push": CheckSkip, "lock": CheckSkip})
	if c := checkOf(t, d, "origin"); c.Code != CodeNoOrigin || c.Next == "" {
		t.Errorf("origin = %+v", c)
	}
	if strings.Join(d.Failed, ",") != "origin" {
		t.Errorf("failed = %v", d.Failed)
	}
}

func TestDoctorUnreachableRemote(t *testing.T) {
	s, _ := doctorSide(t)
	sh(t, s.dir, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "missing.git"))
	d := s.lock.Doctor(ctx)
	wantStatuses(t, d, map[string]string{"origin": CheckOK, "fetch": CheckFail, "push": CheckSkip, "lock": CheckSkip})
	if c := checkOf(t, d, "fetch"); c.Code != CodeUnreachable || c.Next == "" {
		t.Errorf("fetch = %+v", c)
	}
}

func TestDoctorUnreachableRemoteWhosePathHas403(t *testing.T) {
	s, _ := doctorSide(t)
	sh(t, s.dir, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "r403", "missing.git"))
	d := s.lock.Doctor(ctx)
	if c := checkOf(t, d, "fetch"); c.Status != CheckFail || c.Code != CodeUnreachable {
		t.Errorf("fetch = %+v", c)
	}
}

func TestDoctorFetchAuthFailure(t *testing.T) {
	s, _ := doctorSide(t)
	s.git.before = func(c Cmd) (Output, error, bool) {
		if c.Args[0] == "ls-remote" {
			return Output{Stderr: "fatal: Authentication failed for 'https://user:tok3n@example.invalid/r.git/'"}, errors.New("exit status 128"), true
		}
		return Output{}, nil, false
	}
	d := s.lock.Doctor(ctx)
	c := checkOf(t, d, "fetch")
	if c.Status != CheckFail || c.Code != CodeAuth {
		t.Errorf("fetch = %+v", c)
	}
	if strings.Contains(c.Detail, "tok3n") {
		t.Errorf("credentials leaked: %s", c.Detail)
	}
}

// A forge refusing this user access looks like bad credentials, so the
// git_auth step names every fix the troubleshooting table lists for the
// check: a fetch needs read access, a push write access and its push URL,
// and both name the path and the network. lock runs only once the push dry
// run passed, so on either probe push it names the credentials and a
// server that checks write access only on a real push, not the path or
// network, and not the dry run that already passed.
func TestDoctorAuthNextNamesAccessPathAndNetwork(t *testing.T) {
	const noPrompt = "must work with no prompt (GIT_TERMINAL_PROMPT=0, ssh BatchMode=yes)"
	lockWant := []string{"credentials", "stopped working during the probe", "checks write access only on a real push", "get this user write access", "rerun bops doctor"}
	lockNever := []string{"read access", "misspelled", "network", "must work"}
	for _, tc := range []struct{ name, stderr string }{
		{"gitlab not found", "remote: \nremote: The project you were looking for could not be found or you don't have permission to view it.\nremote: \nfatal: Could not read from remote repository.\n\nPlease make sure you have the correct access rights\nand the repository exists."},
		{"gitolite denied", "FATAL: R any o/r bob DENIED by fallthru\n(or you mis-spelled the reponame)\nfatal: Could not read from remote repository.\n\nPlease make sure you have the correct access rights\nand the repository exists."},
	} {
		for _, step := range []struct {
			name, check string
			fails       func(c Cmd, creates int) bool
			want, never []string
		}{
			{"fetch", "fetch", func(c Cmd, _ int) bool { return c.Args[0] == "ls-remote" },
				[]string{"credentials", "read access", "misspelled repository path in origin's URL", "allowed network", "`git ls-remote origin`", noPrompt},
				[]string{"write access"}},
			{"push", "push", func(c Cmd, _ int) bool { return isPush(c) },
				[]string{"credentials", "write access", "misspelled repository path in origin's push URLs, which `git remote get-url --push --all origin` lists", "allowed network", "`git push --dry-run origin HEAD`", noPrompt},
				[]string{"read access"}},
			{"lock first push", "lock", func(_ Cmd, creates int) bool { return creates == 1 }, lockWant, lockNever},
			{"lock second push", "lock", func(_ Cmd, creates int) bool { return creates == 2 }, lockWant, lockNever},
		} {
			t.Run(tc.name+"/"+step.name, func(t *testing.T) {
				s, _ := doctorSide(t)
				creates := 0
				s.git.before = func(c Cmd) (Output, error, bool) {
					// The probe's create pushes, not the dry run or the cleanup delete.
					if isPush(c) && c.Args[1] != "--dry-run" && !strings.HasPrefix(c.Args[len(c.Args)-1], ":") {
						creates++
					}
					if step.fails(c, creates) {
						return Output{Stderr: tc.stderr}, errors.New("exit status 128"), true
					}
					return Output{}, nil, false
				}
				c := checkOf(t, s.lock.Doctor(ctx), step.check)
				if c.Status != CheckFail || c.Code != CodeAuth {
					t.Fatalf("%s = %+v", step.check, c)
				}
				for _, w := range step.want {
					if !strings.Contains(c.Next, w) {
						t.Errorf("%s next lacks %q: %s", step.check, w, c.Next)
					}
				}
				for _, n := range step.never {
					if strings.Contains(c.Next, n) {
						t.Errorf("%s next names %q: %s", step.check, n, c.Next)
					}
				}
			})
		}
	}
}

func TestDoctorPushAuthFailure(t *testing.T) {
	s, r := doctorSide(t)
	s.git.before = func(c Cmd) (Output, error, bool) {
		if isPush(c) {
			return Output{Stderr: "ERROR: Permission to o/r.git denied to someone.\nfatal: unable to access: The requested URL returned error: 403"}, errors.New("exit status 128"), true
		}
		return Output{}, nil, false
	}
	d := s.lock.Doctor(ctx)
	wantStatuses(t, d, map[string]string{"origin": CheckOK, "fetch": CheckOK, "push": CheckFail, "lock": CheckSkip})
	if c := checkOf(t, d, "push"); c.Code != CodeAuth || c.Next == "" {
		t.Errorf("push = %+v", c)
	}
	if left := probeRefs(t, r); left != "" {
		t.Errorf("probe left on the remote: %s", left)
	}
}

// addPushURLs gives origin each URL as a push URL, in order.
func addPushURLs(t *testing.T, dir string, urls ...string) {
	t.Helper()
	for _, u := range urls {
		sh(t, dir, "config", "--add", "remote.origin.pushurl", u)
	}
}

// isDryRun reports whether c is doctor's push dry run.
func isDryRun(c Cmd) bool { return isPush(c) && c.Args[1] == "--dry-run" }

// A lock remote with more than one push URL is refused (bops-azhj, decided by
// the owner): several URLs are several arbiters for one claim. The push check
// fails with lock_unsupported, naming every URL, before anything is pushed.
func TestDoctorRefusesSeveralPushURLs(t *testing.T) {
	s, r := doctorSide(t)
	other := bare(t)
	addPushURLs(t, s.dir, r, other)
	d := s.lock.Doctor(ctx)
	wantStatuses(t, d, map[string]string{"origin": CheckOK, "fetch": CheckOK, "push": CheckFail, "lock": CheckSkip})
	c := checkOf(t, d, "push")
	if c.Code != CodeLockUnsupported || !strings.Contains(c.Detail, r) || !strings.Contains(c.Detail, other) || !strings.Contains(c.Detail, "2 push URLs") ||
		!strings.Contains(c.Next, "pushurl") {
		t.Errorf("push = %+v", c)
	}
	for _, u := range []string{r, other} {
		if left := probeRefs(t, u); left != "" {
			t.Errorf("probe written to %s: %s", u, left)
		}
	}
}

// The same holds with no pushurl, where git pushes to every url value.
func TestDoctorRefusesSeveralURLsWithNoPushURL(t *testing.T) {
	s, r := doctorSide(t)
	other := bare(t)
	sh(t, s.dir, "config", "--add", "remote.origin.url", other)
	c := checkOf(t, s.lock.Doctor(ctx), "push")
	if c.Status != CheckFail || c.Code != CodeLockUnsupported || !strings.Contains(c.Detail, r) || !strings.Contains(c.Detail, other) {
		t.Errorf("push = %+v", c)
	}
}

// A remote whose push URLs git cannot list fails closed: git_failed with
// git's error, scrubbed, from CheckPushURLs and from doctor's push check.
func TestCheckPushURLsFailsClosedWhenGitErrors(t *testing.T) {
	s, _ := doctorSide(t)
	s.git.before = func(c Cmd) (Output, error, bool) {
		if len(c.Args) > 2 && c.Args[0] == "remote" && c.Args[1] == "get-url" && c.Args[2] == "--push" {
			return Output{Stderr: "fatal: cannot list https://user:hunter2@example.com/o/r.git"}, errors.New("exit status 128"), true
		}
		return Output{}, nil, false
	}
	err := s.lock.CheckPushURLs(ctx)
	if CodeOf(err) != CodeGit || strings.Contains(err.Error(), "hunter2") || !strings.Contains(err.Error(), "cannot list") {
		t.Fatalf("err = %v, want git_failed with scrubbed git error", err)
	}
	d := s.lock.Doctor(ctx)
	if c := checkOf(t, d, "push"); c.Status != CheckFail || c.Code != CodeGit || strings.Contains(c.Detail, "hunter2") {
		t.Errorf("push = %+v", c)
	}
}

// CheckPushURLs is the claim's refusal: one push URL passes, several fail
// with lock_unsupported naming each, and the credentials in a URL stay out.
func TestCheckPushURLs(t *testing.T) {
	s, _ := doctorSide(t)
	if err := s.lock.CheckPushURLs(ctx); err != nil {
		t.Fatalf("one push URL: %v", err)
	}
	addPushURLs(t, s.dir, "https://user:hunter2@example.com/o/r.git")
	if err := s.lock.CheckPushURLs(ctx); err != nil {
		t.Fatalf("a pushurl alone: %v", err)
	}
	addPushURLs(t, s.dir, "https://example.com/o/second.git")
	err := s.lock.CheckPushURLs(ctx)
	if CodeOf(err) != CodeLockUnsupported {
		t.Fatalf("err = %v, want lock_unsupported", err)
	}
	for _, want := range []string{"origin", "example.com/o/r.git", "example.com/o/second.git"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q does not say %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "hunter2") {
		t.Errorf("credentials leaked: %v", err)
	}
}

// git prints a "To <url>" block per push URL; a refusal in the second block,
// after the first accepted, fails the check and names that URL alone,
// whether git exits 1 (rejected) or 0 (a ref already there, "=").
func TestDoctorPushURLsSecondRefusing(t *testing.T) {
	const first, second = "https://h/first.git", "https://h/second.git"
	for _, tc := range []struct {
		name, flag, summary string
		err                 error
	}{
		{"rejected", "!", "[rejected] (stale info)", errors.New("exit status 1")},
		{"up to date", "=", "[up to date]", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := doctorSide(t)
			s.git.before = func(c Cmd) (Output, error, bool) {
				if isDryRun(c) {
					last := c.Args[len(c.Args)-1]
					return Output{Stdout: "To " + first + "\n*\t" + last + "\t[new reference]\nDone\nTo " + second + "\n" + tc.flag + "\t" + last + "\t" + tc.summary + "\nDone\n"}, tc.err, true
				}
				return Output{}, nil, false
			}
			d := s.lock.Doctor(ctx)
			wantStatuses(t, d, map[string]string{"push": CheckFail, "lock": CheckSkip})
			c := checkOf(t, d, "push")
			if !strings.Contains(c.Detail, second+": "+tc.summary) || strings.Contains(c.Detail, first) {
				t.Errorf("push = %+v", c)
			}
			// The URL answered, so the step is that URL's reason and this run's
			// probe ref, not the network or every earlier probe.
			if c.Code != CodeUnreachable || !strings.Contains(c.Next, "refused "+d.ProbeRef+" at each push URL detail names") ||
				!strings.Contains(c.Next, "`git ls-remote <url> "+d.ProbeRef+"`") || strings.Contains(c.Next, "refs/bops/doctor/*") ||
				strings.Contains(c.Next, "check the network") || strings.Contains(c.Next, "already holds") {
				t.Errorf("push code or next = %+v", c)
			}
			if tc.err == nil && (!strings.Contains(c.Detail, "git refused the ref at a push URL") || strings.HasSuffix(c.Detail, ":")) {
				t.Errorf("push detail on exit 0: %q", c.Detail)
			}
		})
	}
}

// pushCheck still reads every block git prints, so a dry run that reached
// several URLs and all accepted passes it (doctor refuses such a remote
// before this, but the check does not rely on that).
func TestPushCheckCountsEveryBlock(t *testing.T) {
	s, _ := doctorSide(t)
	s.git.before = func(c Cmd) (Output, error, bool) {
		if isDryRun(c) {
			last := c.Args[len(c.Args)-1]
			return Output{Stdout: "To https://h/a.git\n*\t" + last + "\t[new reference]\nDone\nTo https://h/b.git\n*\t" + last + "\t[new reference]\nDone\n"}, nil, true
		}
		return Output{}, nil, false
	}
	c := s.lock.pushCheck(ctx, "refs/bops/doctor/x", strings.Repeat("a", 40))
	if c.Status != CheckOK || !strings.Contains(c.Detail, "each of its 2 push URLs") {
		t.Errorf("push = %+v", c)
	}
}

// The code and next step are the most serious refusal's: a block git
// rejected, then a URL git stopped at, reads as that stop (git_auth for
// refused credentials, unreachable for a URL it cannot reach) with that
// stop's step, and the detail and next still cover the rejecting URL.
func TestDoctorPushURLsReportTheWorstRefusal(t *testing.T) {
	const first, second = "https://h/first.git", "https://h/second.git"
	for _, tc := range []struct {
		name, stderr, next string
		code               string
	}{
		{"credentials", "fatal: Authentication failed for '" + second + "'", "get-url --push --all", CodeAuth},
		{"unreachable", "fatal: unable to access '" + second + "': Could not resolve host: h", "check the network", CodeUnreachable},
		{"forge refused", "remote: This repository was archived so it is read-only.\nfatal: unable to access '" + second + "': The requested URL returned error: 403", "do not retry", CodeForgeRefused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := doctorSide(t)
			s.git.before = func(c Cmd) (Output, error, bool) {
				if isDryRun(c) {
					last := c.Args[len(c.Args)-1]
					return Output{Stdout: "To " + first + "\n!\t" + last + "\t[rejected] (stale info)\nDone\n", Stderr: tc.stderr}, errors.New("exit status 128"), true
				}
				return Output{}, nil, false
			}
			d := s.lock.Doctor(ctx)
			c := checkOf(t, d, "push")
			if c.Status != CheckFail || c.Code != tc.code || !strings.Contains(c.Next, tc.next) || !strings.Contains(c.Next, "refused "+d.ProbeRef+" at each push URL detail names") ||
				!strings.Contains(c.Detail, first+": [rejected] (stale info)") || !strings.Contains(c.Detail, second) {
				t.Errorf("push = %+v", c)
			}
			// The refused-ref step never tells the user to rerun, which after
			// "do not retry" would contradict it.
			if _, step, _ := strings.Cut(c.Next, "refused "+d.ProbeRef); strings.Contains(step, "rerun") {
				t.Errorf("push next reruns after its own step: %s", c.Next)
			}
		})
	}
}

// A dry run that printed the ref as pushed but then failed did not pass.
func TestDoctorDryRunThatFailsAfterItsStatus(t *testing.T) {
	s, _ := doctorSide(t)
	s.git.before = func(c Cmd) (Output, error, bool) {
		if isDryRun(c) {
			last := c.Args[len(c.Args)-1]
			return Output{Stdout: "To h:o/r.git\n*\t" + last + "\t[new reference]\nDone\n", Stderr: "fatal: the remote end hung up unexpectedly"}, errors.New("exit status 128"), true
		}
		return Output{}, nil, false
	}
	if c := checkOf(t, s.lock.Doctor(ctx), "push"); c.Status != CheckFail || c.Code != CodeUnreachable {
		t.Errorf("push = %+v", c)
	}
}

// porcelainBlocks reads one status per "To <url>" block, in order; a status
// before any block is the remote's.
func TestPorcelainBlocks(t *testing.T) {
	const ref = "refs/bops/doctor/p"
	got := porcelainBlocks("*\tabc:"+ref+"\t[new reference]\nTo a\n*\tabc:"+ref+"\t[new reference]\n*\tabc:refs/other\t[new reference]\nDone\nTo b\n!\tabc:"+ref+"\t[rejected] (stale info)\nDone\n", ref, "origin")
	want := []pushBlock{{"origin", "[new reference]", pushed}, {"a", "[new reference]", pushed}, {"b", "[rejected] (stale info)", rejected}}
	if !slices.Equal(got, want) {
		t.Errorf("porcelainBlocks = %+v, want %+v", got, want)
	}
}

// A forge refusing the push for a reason no credential fixes (an archived
// repository can still be fetched) gets that reason as its next step.
func TestDoctorPushForgeRefusal(t *testing.T) {
	s, _ := doctorSide(t)
	s.git.before = func(c Cmd) (Output, error, bool) {
		if isPush(c) {
			return Output{Stderr: "remote: This repository was archived so it is read-only.\nfatal: unable to access 'https://h/o/r.git/': The requested URL returned error: 403"}, errors.New("exit status 128"), true
		}
		return Output{}, nil, false
	}
	d := s.lock.Doctor(ctx)
	wantStatuses(t, d, map[string]string{"origin": CheckOK, "fetch": CheckOK, "push": CheckFail, "lock": CheckSkip})
	if c := checkOf(t, d, "push"); c.Code != CodeForgeRefused || !strings.Contains(c.Next, "forge's lines of detail") || !strings.Contains(c.Next, "archived") || !strings.Contains(c.Next, "do not retry") {
		t.Errorf("push = %+v", c)
	}
}

// The probe write can fail where the dry run passed: its next step follows
// the refusal too, a named forge reason apart from a plain 403.
func TestDoctorLockProbeRefusal(t *testing.T) {
	for _, tc := range []struct{ name, stderr, code, next string }{
		{"lasting forge reason", "remote: This repository was archived so it is read-only.\nfatal: unable to access 'https://h/o/r.git/': The requested URL returned error: 403", CodeForgeRefused, "do not retry: a person must act on the reason origin gave in the forge's lines of detail"},
		{"passing forge reason", "remote: Git push is not allowed because this GitLab instance is currently in (read-only) maintenance mode.\nfatal: unable to access 'https://h/o/r.git/': The requested URL returned error: 403", CodeUnreachable, "wait out the rate limit, maintenance or read-only spell origin named in the forge's lines of detail"},
		{"plain 403", "fatal: unable to access 'https://h/o/r.git/': The requested URL returned error: 403", CodeAuth, "the credentials for origin stopped working during the probe"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := doctorSide(t)
			s.git.before = func(c Cmd) (Output, error, bool) {
				if !isPush(c) || c.Args[1] == "--dry-run" || strings.HasPrefix(c.Args[len(c.Args)-1], ":") {
					return Output{}, nil, false
				}
				return Output{Stderr: tc.stderr}, errors.New("exit status 128"), true
			}
			if c := checkOf(t, s.lock.Doctor(ctx), "lock"); c.Status != CheckFail || c.Code != tc.code || !strings.Contains(c.Next, tc.next) {
				t.Errorf("lock = %+v", c)
			}
		})
	}
}

// A dry run cannot see server-side ref rules; only the probe write finds them.
func TestDoctorForgeRefusingRefs(t *testing.T) {
	s, r := doctorSide(t)
	hook := filepath.Join(r, "hooks", "pre-receive")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho refs/bops is protected >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	d := s.lock.Doctor(ctx)
	wantStatuses(t, d, map[string]string{"origin": CheckOK, "fetch": CheckOK, "push": CheckOK, "lock": CheckFail})
	if c := checkOf(t, d, "lock"); c.Code != CodeLockUnsupported || c.Next == "" {
		t.Errorf("lock = %+v", c)
	}
}

// A hook that rejects the probe naming a forge's reason is that reason, not
// ref rules: the check says so and not to retry.
func TestDoctorHookNamingAForgeReason(t *testing.T) {
	s, r := doctorSide(t)
	hook := filepath.Join(r, "hooks", "pre-receive")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho \"GitLab: You can't push code to an archived project.\" >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	d := s.lock.Doctor(ctx)
	wantStatuses(t, d, map[string]string{"origin": CheckOK, "fetch": CheckOK, "push": CheckOK, "lock": CheckFail})
	if c := checkOf(t, d, "lock"); c.Code != CodeForgeRefused || !strings.Contains(c.Next, "do not retry") || strings.Contains(c.Next, "ref rules") {
		t.Errorf("lock = %+v", c)
	}
}

// A hook that refuses the second probe push naming a forge reason is that
// reason, not the lease holding: the check fails rather than pass. (Git
// checks the lease before it sends, so this is the forge's answer as a
// proxy or server-side lease would give it.)
func TestDoctorSecondProbeHookNamingAForgeReason(t *testing.T) {
	s, _ := doctorSide(t)
	creates := 0
	s.git.before = func(c Cmd) (Output, error, bool) {
		if !isPush(c) || c.Args[1] == "--dry-run" || strings.HasPrefix(c.Args[len(c.Args)-1], ":") {
			return Output{}, nil, false
		}
		if creates++; creates < 2 {
			return Output{}, nil, false
		}
		ref := strings.SplitN(c.Args[len(c.Args)-1], ":", 2)[1]
		return Output{
			Stdout: "To h:o/r.git\n!\t" + c.Args[len(c.Args)-1] + "\t[remote rejected] (pre-receive hook declined)\nDone\n",
			Stderr: "remote: API rate limit exceeded for 203.0.113.7.\nerror: failed to push some refs to 'h:o/r.git'",
		}, errors.New("exit status 1"), ref != ""
	}
	if c := checkOf(t, s.lock.Doctor(ctx), "lock"); c.Status != CheckFail || c.Code != CodeUnreachable || !strings.Contains(c.Next, "wait out") {
		t.Errorf("lock = %+v", c)
	}
}

// A remote that lets a create-only push overwrite a ref cannot arbitrate claims.
func TestDoctorLeaseNotEnforced(t *testing.T) {
	s, r := doctorSide(t)
	creates := 0
	s.git.before = func(c Cmd) (Output, error, bool) {
		if !isPush(c) || strings.Contains(strings.Join(c.Args, " "), "--dry-run") {
			return Output{}, nil, false
		}
		last := c.Args[len(c.Args)-1]
		if strings.HasPrefix(last, ":") {
			return Output{}, nil, false // the cleanup delete
		}
		if creates++; creates == 2 {
			out, err := s.git.Exec.Run(ctx, Cmd{Args: []string{"push", "--porcelain", "--no-verify", "origin", "+" + last}})
			return out, err, true
		}
		return Output{}, nil, false
	}
	d := s.lock.Doctor(ctx)
	if c := checkOf(t, d, "lock"); c.Status != CheckFail || c.Code != CodeLockUnsupported {
		t.Errorf("lock = %+v", c)
	}
	if left := probeRefs(t, r); left != "" {
		t.Errorf("probe left on the remote: %s", left)
	}
}

func TestDoctorReportsAProbeItCouldNotDelete(t *testing.T) {
	s, r := doctorSide(t)
	s.git.before = func(c Cmd) (Output, error, bool) {
		if isPush(c) && strings.HasPrefix(c.Args[len(c.Args)-1], ":") {
			return Output{Stderr: "fatal: the remote end hung up unexpectedly"}, errors.New("exit status 128"), true
		}
		return Output{}, nil, false
	}
	d := s.lock.Doctor(ctx)
	if c := checkOf(t, d, "lock"); c.Status != CheckOK {
		t.Errorf("lock = %+v", c)
	}
	if probeRefs(t, r) == "" {
		t.Fatal("the delete was blocked, so the probe should remain")
	}
	if len(d.Warnings) != 1 || !strings.Contains(d.Warnings[0], "git push") || !strings.Contains(d.Warnings[0], d.ProbeRef) {
		t.Errorf("warnings = %v", d.Warnings)
	}
}

// removeProbe deletes the probe at every push URL git wrote it to, by the
// remote's name, not only where the fetch URL's ls-remote finds it (bops-2se6).
// Neither push URL here is the fetch URL, so a cleanup that read the fetch URL
// would see nothing and leave the probe on both.
func TestRemoveProbeDeletesAtEveryPushURL(t *testing.T) {
	s, r := doctorSide(t)
	a, b := bare(t), bare(t)
	addPushURLs(t, s.dir, a, b)
	ref := probeRoot + "0123456789ab"
	sha, err := s.lock.commit(ctx, "probe", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{a, b} {
		sh(t, s.dir, "push", u, sha+":"+ref)
	}
	if warning := s.lock.removeProbe(ctx, ref, sha); warning != "" {
		t.Errorf("warning = %q", warning)
	}
	for _, u := range []string{r, a, b} {
		if left := probeRefs(t, u); left != "" {
			t.Errorf("probe left on %s: %s", u, left)
		}
	}
}

// A delete a later push URL refuses is not silent, whether or not the fetch URL
// is among the push URLs: the warning names that URL.
func TestRemoveProbeWarnsWhenALaterPushURLRefusesTheDelete(t *testing.T) {
	for _, withFetchURL := range []bool{false, true} {
		name := "fetch URL not a push URL"
		if withFetchURL {
			name = "fetch URL a push URL"
		}
		t.Run(name, func(t *testing.T) {
			s, r := doctorSide(t)
			a, b := bare(t), bare(t)
			first := a
			if withFetchURL {
				first = r
			}
			addPushURLs(t, s.dir, first, b)
			// b refuses every push that deletes a ref.
			hook := "#!/bin/sh\nwhile read old new ref; do\n  case $new in *[!0]*) ;; *) echo 'no deletes here' >&2; exit 1;; esac\ndone\n"
			if err := os.WriteFile(filepath.Join(b, "hooks", "pre-receive"), []byte(hook), 0o755); err != nil {
				t.Fatal(err)
			}
			ref := probeRoot + "0123456789ab"
			sha, err := s.lock.commit(ctx, "probe", 0)
			if err != nil {
				t.Fatal(err)
			}
			for _, u := range []string{first, b} {
				sh(t, s.dir, "push", u, sha+":"+ref)
			}
			warning := s.lock.removeProbe(ctx, ref, sha)
			if !strings.Contains(warning, "origin") || !strings.Contains(warning, ref) || !strings.Contains(warning, b) {
				t.Errorf("warning = %q, want one naming origin, the probe ref and %s", warning, b)
			}
			if probeRefs(t, b) == "" {
				t.Errorf("the hook should have kept the probe on %s", b)
			}
			if left := probeRefs(t, first); left != "" {
				t.Errorf("probe left on %s: %s", first, left)
			}
		})
	}
}

// What a push URL's block says about the delete is the remote's text: the
// warning shows it on one line with control sequences, carriage returns and
// tabs gone, so a server cannot overwrite or forge a line of the warning.
func TestRemoveProbeWarningShowsRemoteTextOnOneLineWithNoControls(t *testing.T) {
	s, _ := doctorSide(t)
	ref := probeRoot + "0123456789ab"
	s.git.before = func(c Cmd) (Output, error, bool) {
		if isPush(c) && strings.HasPrefix(c.Args[len(c.Args)-1], ":") {
			return Output{Stdout: "To https://u:hunter2@h/b.git\r\nrun-this\n!\t:" + ref + "\t[remote rejected] (bad\rFAKE LINE\x1b[2K\ttab‮txet)\nDone\n"}, errors.New("exit status 1"), true
		}
		return Output{}, nil, false
	}
	warning := s.lock.removeProbe(ctx, ref, "0123456789abcdef0123456789abcdef01234567")
	for _, bad := range []string{"\n", "\r", "\t", "\x1b", "‮", "hunter2"} {
		if strings.Contains(warning, bad) {
			t.Errorf("warning holds %q: %q", bad, warning)
		}
	}
	if !strings.Contains(warning, "[remote rejected]") || !strings.Contains(warning, "FAKE LINE") {
		t.Errorf("warning lost the reason: %q", warning)
	}
}

// A push URL that never held the probe at the sha (the first push gave no
// status, or the probe was never written) has nothing to delete: git's stale
// info refusal of the leased delete is not a probe left behind, so no warning.
func TestRemoveProbeDoesNotWarnAboutAURLThatNeverTookTheProbe(t *testing.T) {
	s, r := doctorSide(t)
	ref := probeRoot + "0123456789ab"
	sha, err := s.lock.commit(ctx, "probe", 0)
	if err != nil {
		t.Fatal(err)
	}
	if warning := s.lock.removeProbe(ctx, ref, sha); warning != "" {
		t.Errorf("warning = %q for a probe that was never written", warning)
	}
	if left := probeRefs(t, r); left != "" {
		t.Errorf("remote holds %s", left)
	}
}

// Only git's own client-side lease failure counts as no probe there: a server
// hook's refusal whose reason quotes the same words is a probe left behind.
func TestRemoveProbeStillWarnsWhenAServerRefusalQuotesStaleInfo(t *testing.T) {
	s, _ := doctorSide(t)
	ref := probeRoot + "0123456789ab"
	s.git.before = func(c Cmd) (Output, error, bool) {
		if isPush(c) && strings.HasPrefix(c.Args[len(c.Args)-1], ":") {
			return Output{Stdout: "To https://h/b.git\n!\t:" + ref + "\t[remote rejected] (stale info)\nDone\n", Stderr: "error: failed to push some refs"}, errors.New("exit status 1"), true
		}
		return Output{}, nil, false
	}
	if warning := s.lock.removeProbe(ctx, ref, "0123456789abcdef0123456789abcdef01234567"); !strings.Contains(warning, "may still be on origin") {
		t.Errorf("warning = %q, want one for a server refusal", warning)
	}
}

// A doctor cancelled after its lock probe still removes the probe: cleanup
// runs on its own short context, not the cancelled one.
func TestDoctorRemovesItsProbeAfterItsContextIsCancelled(t *testing.T) {
	s, r := doctorSide(t)
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	creates := 0
	s.git.before = func(c Cmd) (Output, error, bool) {
		if !isPush(c) || strings.Contains(strings.Join(c.Args, " "), "--dry-run") || strings.HasPrefix(c.Args[len(c.Args)-1], ":") {
			return Output{}, nil, false
		}
		if creates++; creates == 2 { // the lock probe's last push: cancel once it has run
			out, err := s.git.Exec.Run(ctx, c)
			cancel()
			return out, err, true
		}
		return Output{}, nil, false
	}
	d := s.lock.Doctor(cctx)
	if left := probeRefs(t, r); left != "" {
		t.Errorf("probe left on the remote after a cancelled doctor: %s (warnings %v)", left, d.Warnings)
	}
	if len(d.Warnings) != 0 {
		t.Errorf("warnings = %v", d.Warnings)
	}
}

// With no sha nothing was written, so cleanup pushes nothing; with a sha and a
// remote that cannot be reached it warns rather than reading the silence as a
// clean delete.
func TestRemoveProbeWithoutASHAPushesNothingAndAnUnreachableRemoteWarns(t *testing.T) {
	s, _ := doctorSide(t)
	pushes := 0
	s.git.before = func(c Cmd) (Output, error, bool) {
		if isPush(c) {
			pushes++
		}
		return Output{}, nil, false
	}
	ref := probeRoot + "0123456789ab"
	if warning := s.lock.removeProbe(ctx, ref, ""); warning != "" || pushes != 0 {
		t.Errorf("empty sha: warning %q, %d pushes", warning, pushes)
	}
	sha, err := s.lock.commit(ctx, "probe", 0)
	if err != nil {
		t.Fatal(err)
	}
	sh(t, s.dir, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "gone.git"))
	if warning := s.lock.removeProbe(ctx, ref, sha); !strings.Contains(warning, "may still be on origin") || !strings.Contains(warning, ref) {
		t.Errorf("unreachable remote: warning = %q", warning)
	}
}

// The probe's first push can be accepted at one push URL and refused at
// another: cleanup is still owed the sha, so the probe is not left silently.
// A refusal no URL accepted wrote nothing, and owes none.
func TestProbeLockReturnsTheSHAOnlyWhereAPushURLTookTheProbe(t *testing.T) {
	for _, tc := range []struct {
		name, stdout string
		wantSHA      bool
	}{
		{"refused then accepted", "To https://h/a.git\n!\t%[1]s\t[rejected] (stale info)\nDone\nTo https://h/b.git\n*\t%[1]s\t[new reference]\nDone\n", true},
		{"refused at the only URL", "To https://h/a.git\n!\t%[1]s\t[rejected] (stale info)\nDone\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := doctorSide(t)
			ref := probeRoot + "0123456789ab"
			first, err := s.lock.commit(ctx, "probe", 0)
			if err != nil {
				t.Fatal(err)
			}
			s.git.before = func(c Cmd) (Output, error, bool) {
				if isPush(c) {
					return Output{Stdout: strings.ReplaceAll(tc.stdout, "%[1]s", first+":"+ref)}, errors.New("exit status 1"), true
				}
				return Output{}, nil, false
			}
			_, got := s.lock.probeLock(ctx, ref, first)
			if want := map[bool]string{true: first, false: ""}[tc.wantSHA]; got != want {
				t.Errorf("sha = %q, want %q", got, want)
			}
		})
	}
}

func TestDoctorNeverTouchesClaimRefs(t *testing.T) {
	s, r := doctorSide(t)
	sha := acquire(t, s, "x-1")
	s.git.before = func(c Cmd) (Output, error, bool) {
		if strings.Contains(strings.Join(c.Args, " "), claimsRoot) && isPush(c) {
			t.Errorf("doctor pushed to a claim ref: %v", c.Args)
		}
		return Output{}, nil, false
	}
	s.lock.Doctor(ctx)
	if got := sh(t, r, "rev-parse", claimsRoot+"x-1"); got != sha {
		t.Errorf("claim ref moved: %s != %s", got, sha)
	}
}
