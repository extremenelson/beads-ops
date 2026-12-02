package lock

import (
	"errors"
	"os"
	"path/filepath"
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
				[]string{"credentials", "write access", "misspelled repository path in origin's push URL if `git remote get-url --push origin` differs", "allowed network", "`git push --dry-run origin HEAD`", noPrompt},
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
	if c := checkOf(t, d, "push"); c.Code != CodeForgeRefused || !strings.Contains(c.Next, "remote: lines of detail") || !strings.Contains(c.Next, "archived") || !strings.Contains(c.Next, "do not retry") {
		t.Errorf("push = %+v", c)
	}
}

// The probe write can fail where the dry run passed: its next step follows
// the refusal too, a named forge reason apart from a plain 403.
func TestDoctorLockProbeRefusal(t *testing.T) {
	for _, tc := range []struct{ name, stderr, code, next string }{
		{"lasting forge reason", "remote: This repository was archived so it is read-only.\nfatal: unable to access 'https://h/o/r.git/': The requested URL returned error: 403", CodeForgeRefused, "do not retry: a person must act on the reason origin gave in the remote: lines of detail"},
		{"passing forge reason", "remote: Git push is not allowed because this GitLab instance is currently in (read-only) maintenance mode.\nfatal: unable to access 'https://h/o/r.git/': The requested URL returned error: 403", CodeUnreachable, "wait out the rate limit, maintenance or read-only spell origin named in the remote: lines of detail"},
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
