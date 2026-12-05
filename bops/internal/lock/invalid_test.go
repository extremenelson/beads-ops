package lock

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A ref name git allows but ValidateID refuses is deleted by its sha, the
// name passed to git as part of one argument, never through a shell: a name
// a shell would expand leaves nothing behind it, and runs nothing.
func TestDeleteInvalidDeletesARefWithShellMetacharacters(t *testing.T) {
	r := bare(t)
	s := client(t, r, "A")
	sha := acquire(t, s, "x-1")
	names := []string{"x;touch${IFS}pwned", "x$(touch${IFS}pwned)`id`|(y)'z'&", "-x-1"}
	for _, name := range names {
		sh(t, s.dir, "push", "-q", "origin", sha+":"+claimsRoot+name)
	}
	if err := s.lock.Fetch(ctx); err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		res, err := s.lock.DeleteInvalid(ctx, name, sha)
		if err != nil || res.Outcome != Gone {
			t.Fatalf("%q: %+v, %v", name, res, err)
		}
	}
	if left := sh(t, r, "for-each-ref", "--format=%(refname)", "refs/bops/"); left != claimsRoot+"x-1" {
		t.Errorf("refs left on the remote: %q; want only the valid claim", left)
	}
	if left := sh(t, s.dir, "for-each-ref", "--format=%(refname)", seenRoot); left != seenRoot+"x-1" {
		t.Errorf("seen copies left: %q", left)
	}
	if _, err := os.Stat(filepath.Join(s.dir, "pwned")); err == nil {
		t.Error("a ref name ran through a shell")
	}
}

// The delete leases the sha: a ref moved since, or gone, is Lost, untouched.
func TestDeleteInvalidLeasesTheSHA(t *testing.T) {
	r := bare(t)
	s := client(t, r, "A")
	sha := acquire(t, s, "x-1")
	other := acquire(t, s, "x-2")
	name := "x;$(id)"
	sh(t, s.dir, "push", "-q", "origin", other+":"+claimsRoot+name)
	res, err := s.lock.DeleteInvalid(ctx, name, sha)
	if err != nil || res.Outcome != Lost {
		t.Fatalf("moved: %+v, %v; want lost", res, err)
	}
	if got := sh(t, r, "rev-parse", claimsRoot+name); got != other {
		t.Errorf("ref = %s, want %s untouched", got, other)
	}
	sh(t, s.dir, "push", "-q", "origin", ":"+claimsRoot+name)
	if res, err := s.lock.DeleteInvalid(ctx, name, other); err != nil || res.Outcome != Gone {
		t.Fatalf("already gone: %+v, %v; want gone, as asked", res, err)
	}
}

// A delete a server hook refuses is an error with git's reason, never Lost,
// which would send the operator back to a preview that changes nothing.
func TestDeleteInvalidReportsAHookRejection(t *testing.T) {
	r := bare(t)
	s := client(t, r, "A")
	sha := acquire(t, s, "x-1")
	name := "x;$(id)"
	sh(t, s.dir, "push", "-q", "origin", sha+":"+claimsRoot+name)
	hook := filepath.Join(r, "hooks", "pre-receive")
	// The hook quotes the ref, as a forge's rule names it.
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nwhile read o n r; do echo \"$r is protected\" >&2; done\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	res, err := s.lock.DeleteInvalid(ctx, name, sha)
	if err == nil || res != nil || strings.Contains(err.Error(), "$(id)") ||
		!strings.Contains(err.Error(), "is protected") || !strings.Contains(err.Error(), ShowID(name)) || !strings.Contains(err.Error(), "pre-receive hook declined") {
		t.Fatalf("hook rejection: %+v, %v; want an error with the hook's and git's reason, the name escaped", res, err)
	}
	if got := sh(t, r, "rev-parse", claimsRoot+name); got != sha {
		t.Errorf("ref = %s, want %s untouched", got, sha)
	}
}

// DeleteInvalid refuses a valid bead id, whose ref Delete owns with its
// journal, and anything but a full sha.
func TestDeleteInvalidRefusesValidIDsAndShortSHAs(t *testing.T) {
	r := bare(t)
	s := client(t, r, "A")
	sha := acquire(t, s, "x-1")
	if _, err := s.lock.DeleteInvalid(ctx, "x-1", sha); CodeOf(err) != CodeBadID {
		t.Errorf("valid id: %v", err)
	}
	for _, bad := range []string{sha[:12], strings.ToUpper(sha), "", sha + "0"} {
		if _, err := s.lock.DeleteInvalid(ctx, "x;y", bad); CodeOf(err) != CodeBadID {
			t.Errorf("sha %q: %v", bad, err)
		}
	}
	if got := sh(t, r, "rev-parse", claimsRoot+"x-1"); got != sha {
		t.Errorf("ref = %s", got)
	}
}

// A rejected push whose ref is still at expected is no lost lease: it is an
// error, never Lost, which would send the operator to a preview that changes
// nothing.
func TestDeleteInvalidRejectedAtExpectedIsAnError(t *testing.T) {
	r := bare(t)
	s := client(t, r, "A")
	sha := acquire(t, s, "x-1")
	name := "x;y"
	sh(t, s.dir, "push", "-q", "origin", sha+":"+claimsRoot+name)
	s.git.before = func(c Cmd) (Output, error, bool) {
		if isPush(c) {
			return Output{Stdout: "To origin\n!\t:" + claimsRoot + name + "\t[remote failure] (remote failed to report status)\nDone\n"}, errors.New("exit status 1"), true
		}
		return Output{}, nil, false
	}
	res, err := s.lock.DeleteInvalid(ctx, name, sha)
	if err == nil || res != nil || !strings.Contains(err.Error(), "remote failure") || strings.Contains(err.Error(), "x;y") {
		t.Fatalf("%+v, %v; want an error with git's reason, the name escaped", res, err)
	}
}
