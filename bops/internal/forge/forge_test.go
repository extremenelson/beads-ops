package forge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// stub replays canned output for gh, glab and git, and logs the calls.
type stub struct {
	out   map[string]string
	calls []string
}

func (s *stub) run(_ context.Context, name string, args ...string) ([]byte, error) {
	key := name + " " + strings.Join(args, " ")
	s.calls = append(s.calls, key)
	if v, ok := s.out[key]; ok {
		return []byte(v), nil
	}
	return nil, errors.New("exit 1")
}

const (
	ghURL = "https://github.com/o/r/pull/3"
	ghKey = "gh api --hostname github.com repos/o/r/pulls/3"
	glURL = "https://gitlab.com/g/sub/p/-/merge_requests/7"
	glKey = "glab api --hostname gitlab.com projects/g%2Fsub%2Fp/merge_requests/7"
)

func TestSelect(t *testing.T) {
	for _, tc := range []struct {
		name, remote, want string
	}{
		{"auto", "https://github.com/o/r.git", "github"},
		{"", "git@github.com:o/r.git", "github"},
		{"auto", "ssh://git@gitlab.example.com/o/r.git", "gitlab"},
		{"auto", "git@gitlab.com:g/p.git", "gitlab"},
		{"auto", "/srv/git/r.git", "none"},
		{"auto", "file:///srv/git/r.git", "none"},
		{"auto", "", "none"},
		{"github", "/srv/git/r.git", "github"},
		{"gitlab", "https://github.com/o/r.git", "gitlab"},
		{"none", "https://github.com/o/r.git", "none"},
	} {
		s := &stub{out: map[string]string{}}
		if tc.remote != "" {
			s.out["git remote get-url origin"] = tc.remote + "\n"
		}
		f, err := Select(context.Background(), tc.name, "origin", s.run)
		if err != nil {
			t.Fatalf("%+v: %v", tc, err)
		}
		if f.Name() != tc.want {
			t.Errorf("%+v: got %s", tc, f.Name())
		}
	}
}

func TestSelectRejectsUnknownName(t *testing.T) {
	if _, err := Select(context.Background(), "bitbucket", "origin", (&stub{}).run); err == nil {
		t.Fatal("want an error")
	}
}

// The lock remote (lock.remote) may not be origin; inference reads it.
func TestSelectInfersFromTheNamedRemote(t *testing.T) {
	s := &stub{out: map[string]string{
		"git remote get-url origin":   "https://github.com/o/r.git\n",
		"git remote get-url upstream": "git@gitlab.com:g/p.git\n",
	}}
	f, err := Select(context.Background(), "auto", "upstream", s.run)
	if err != nil {
		t.Fatal(err)
	}
	if f.Name() != "gitlab" {
		t.Errorf("got %s, want gitlab from upstream", f.Name())
	}
	if want := []string{"git remote get-url upstream"}; !reflect.DeepEqual(s.calls, want) {
		t.Errorf("calls = %v, want %v", s.calls, want)
	}
}

// A named remote that does not exist infers none, as a missing origin does,
// and an empty name means origin.
func TestSelectRemoteFallbacks(t *testing.T) {
	s := &stub{out: map[string]string{"git remote get-url origin": "https://github.com/o/r.git\n"}}
	if f, err := Select(context.Background(), "auto", "mirror", s.run); err != nil || f.Name() != "none" {
		t.Errorf("missing remote: got %v, %v; want none", f, err)
	}
	s.calls = nil
	if f, err := Select(context.Background(), "auto", "", s.run); err != nil || f.Name() != "github" {
		t.Errorf("empty remote: got %v, %v; want github from origin", f, err)
	}
	if want := []string{"git remote get-url origin"}; !reflect.DeepEqual(s.calls, want) {
		t.Errorf("calls = %v, want %v", s.calls, want)
	}
}

func TestGitHubIsMerged(t *testing.T) {
	for body, want := range map[string]Merged{
		`{"state":"closed","merged":true,"head":{"sha":"abc"}}`:  Yes,
		`{"state":"open","merged":false,"head":{"sha":"abc"}}`:   No,
		`{"state":"closed","merged":false,"head":{"sha":"abc"}}`: No,
		`not json`: Unknown,
	} {
		g := &github{host: "github.com", run: (&stub{out: map[string]string{ghKey: body}}).run}
		got, head := g.IsMerged(context.Background(), ghURL)
		if got != want {
			t.Errorf("%s: got %s, want %s", body, got, want)
		}
		if wantHead := map[bool]string{true: "abc"}[want != Unknown]; head != wantHead {
			t.Errorf("%s: head %q, want %q", body, head, wantHead)
		}
	}
}

func TestGitHubRefSHA(t *testing.T) {
	g := &github{host: "github.com", run: (&stub{out: map[string]string{ghKey: `{"merged":true,"head":{"sha":"abc123"}}`}}).run}
	got, err := g.RefSHA(context.Background(), ghURL)
	if err != nil || got != "abc123" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestGitHubCommandFailureIsUnknown(t *testing.T) {
	g := &github{host: "github.com", run: (&stub{}).run}
	if got, head := g.IsMerged(context.Background(), ghURL); got != Unknown || head != "" {
		t.Errorf("got %s", got)
	}
}

func TestBadRefsNeverReachTheForgeCLI(t *testing.T) {
	for _, ref := range []string{
		"https://evil.example.com/o/r/pull/3",
		"https://github.com.evil.example/o/r/pull/3",
		"https://github.com/o/r/issues/3",
		"https://github.com/o/r/pull/abc",
		"https://github.com/o/r/pull/3/files",
		"https://github.com/o/../r/pull/3",
		"https://github.com/o/r%2Fx/pull/3",
		"ftp://github.com/o/r/pull/3",
		"--hostname=evil.example.com",
		"not a url",
		"",
	} {
		s := &stub{}
		g := &github{host: "github.com", run: s.run}
		if got, head := g.IsMerged(context.Background(), ref); got != Unknown || head != "" {
			t.Errorf("%q: got %s", ref, got)
		}
		if _, err := g.RefSHA(context.Background(), ref); err == nil {
			t.Errorf("%q: RefSHA should fail", ref)
		} else if ref != "" && strings.Contains(err.Error(), ref) {
			// The ref is ledger text; the caller names it, escaped.
			t.Errorf("%q: the error repeats the ref: %v", ref, err)
		}
		if len(s.calls) != 0 {
			t.Errorf("%q reached the CLI: %v", ref, s.calls)
		}
	}
}

func TestGitLab(t *testing.T) {
	for body, want := range map[string]Merged{
		`{"state":"merged","sha":"def"}`: Yes,
		`{"state":"opened","sha":"def"}`: No,
		`{"state":"closed","sha":"def"}`: No,
	} {
		g := &gitlab{host: "gitlab.com", run: (&stub{out: map[string]string{glKey: body}}).run}
		got, head := g.IsMerged(context.Background(), glURL)
		if got != want || head != "def" {
			t.Errorf("%s: got %s at %q, want %s at def", body, got, head, want)
		}
	}
	g := &gitlab{host: "gitlab.com", run: (&stub{out: map[string]string{glKey: `{"state":"merged","sha":"def"}`}}).run}
	if got, err := g.RefSHA(context.Background(), glURL); err != nil || got != "def" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestGitLabRejectsWrongShape(t *testing.T) {
	s := &stub{}
	g := &gitlab{host: "gitlab.com", run: s.run}
	for _, ref := range []string{"https://gitlab.com/p/-/issues/1", "https://gitlab.com/-/merge_requests/1", "https://gitlab.com/p/merge_requests/1"} {
		if got, head := g.IsMerged(context.Background(), ref); got != Unknown || head != "" {
			t.Errorf("%s: got %s", ref, got)
		}
	}
	if !reflect.DeepEqual(s.calls, []string(nil)) {
		t.Errorf("calls = %v", s.calls)
	}
}

func TestNone(t *testing.T) {
	f := none{}
	if m, _ := f.IsMerged(context.Background(), ghURL); m != Unknown {
		t.Error("none must answer unknown")
	}
	if _, err := f.RefSHA(context.Background(), ghURL); err == nil {
		t.Error("none cannot verify")
	}
}

func TestRemoteRepo(t *testing.T) {
	for _, tc := range []struct{ remote, host, repo string }{
		{"https://github.com/o/r.git", "github.com", "o/r"},
		{"git@github.com:o/r.git", "github.com", "o/r"},
		{"ssh://git@gitlab.example.com:2222/g/sub/p.git", "gitlab.example.com", "g/sub/p"},
		{"https://gitlab.com/g/p/", "gitlab.com", "g/p"},
		{"https://github.com/o", "github.com", ""},
		{"https://user@ghe.example.com:8443/r", "ghe.example.com", ""},
		{"ssh://git@gitlab.example.com:22/o/r", "gitlab.example.com", "o/r"},
		{"https://github.com/o/r%20x", "github.com", ""},
		{"/srv/git/r.git", "", ""},
		{"file:///srv/git/r.git", "", ""},
		// scp-style with no user, as git reads it: no slash before the
		// first colon, and more than one letter before it.
		{"github-work:o/r.git", "github-work", "o/r"},
		{"gitlab.example.com:g/sub/p.git", "gitlab.example.com", "g/sub/p"},
		{"a@b@github.com:o/r.git", "github.com", "o/r"},
		{"[git@github.com:22]:o/r.git", "github.com", "o/r"},
		{"[github.com]:o/r.git", "github.com", "o/r"},
		{"git@[github.com:22]:o/r.git", "github.com", "o/r"},
		// git drops a bracketed host's port only when empty or below 65536.
		{"[github.com:x]:o/r.git", "github.com:x", "o/r"},
		{"[github.com:65535]:o/r.git", "github.com", "o/r"},
		{"[github.com:65536]:o/r.git", "github.com:65536", "o/r"},
		{"[github.com:-1]:o/r.git", "github.com:-1", "o/r"},
		{"user:pw@[github.com:22]:o/r.git", "github.com", "o/r"},
		{"host:o/@[x]:y", "host", ""},
		{"[git@github-work:]:o/r.git", "github-work", "o/r"},
		{"a[b@[github.com:22]:o/r.git", "github.com", "o/r"},
		// A bracket closes at its first ], which the colon must follow.
		{"[github.com]x:o/r.git", "", ""},
		{"[github.com]x]:o/r.git", "", ""},
		{"[fe80::1]:o/r.git", "fe80::1", "o/r"},
		{"[git@fe80::1]:o/r.git", "fe80::1", "o/r"},
		// A remote helper, and a backslash path, are not scp-style.
		{"hg::https://github.com/o/r", "", ""},
		{"github::o/r", "", ""},
		{`\\github-srv\s:o/r`, "", ""},
		{"gh:o", "gh", ""},
		// Local paths: a Windows drive, a slash before the colon, no colon.
		{"C:/src/r.git", "", ""},
		{`C:\src\r.git`, "", ""},
		{"c:o/r", "", ""},
		{"./host:o/r.git", "", ""},
		{"/srv/a@host:o/r", "", ""},
		{"../r.git", "", ""},
		{"r.git", "", ""},
		{":o/r", "", ""},
		{"git@:o/r", "", ""},
		{"[github.com:o/r", "", ""},
	} {
		if h, r := remoteRepo(tc.remote); h != tc.host || r != tc.repo {
			t.Errorf("remoteRepo(%q) = %q, %q; want %q, %q", tc.remote, h, r, tc.host, tc.repo)
		}
	}
}

func searcher(t *testing.T, name, remote string, s *stub) Searcher {
	t.Helper()
	s.out["git remote get-url origin"] = remote + "\n"
	f, err := Select(context.Background(), name, "origin", s.run)
	if err != nil {
		t.Fatal(err)
	}
	sr, ok := f.(Searcher)
	if !ok {
		t.Fatalf("%s forge cannot search", name)
	}
	return sr
}

func TestGitHubSearchMRs(t *testing.T) {
	key := `gh pr list --repo github.com/o/r --state all --search "bops-1" in:title,body --limit 100 --json url,title,headRefName,state,author,mergedAt`
	s := &stub{out: map[string]string{key: `[{"url":"https://github.com/o/r/pull/3","title":"t (bops-1)","headRefName":"work/bops-1","state":"MERGED","author":{"login":"alice"},"mergedAt":"2026-11-02T10:00:00Z"},{"url":"u","title":"x","headRefName":"b","state":"OPEN","author":{"login":"bad\nlogin"},"mergedAt":null}]`}}
	got, err := searcher(t, "auto", "git@github.com:o/r.git", s).SearchMRs(context.Background(), "bops-1")
	want := []MR{{"https://github.com/o/r/pull/3", "t (bops-1)", "work/bops-1", "merged", "alice", time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)}, {"u", "x", "b", "open", "", time.Time{}}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, %v; calls %v", got, err, s.calls)
	}
}

func TestGitLabSearchMRs(t *testing.T) {
	key := "glab api --hostname gitlab.com projects/g%2Fp/merge_requests?per_page=100&search=bops-1&state=all"
	s := &stub{out: map[string]string{key: `[{"web_url":"w","title":"t","source_branch":"work/bops-1","state":"opened","author":{"username":"bob"}},{"web_url":"m","title":"t","source_branch":"b","state":"merged","merged_at":"2026-11-02T10:00:00.123+01:00"},{"web_url":"c","title":"t","source_branch":"b","state":"closed","merged_at":"soon"},{"web_url":"l","title":"t","source_branch":"b","state":"locked"}]`}}
	got, err := searcher(t, "auto", "https://gitlab.com/g/p.git", s).SearchMRs(context.Background(), "bops-1")
	want := []MR{{"w", "t", "work/bops-1", "open", "bob", time.Time{}}, {"m", "t", "b", "merged", "", time.Date(2026, 11, 2, 9, 0, 0, 123e6, time.UTC)},
		{"c", "t", "b", "closed", "", time.Time{}}, {"l", "t", "b", "open", "", time.Time{}}}
	for k := range got {
		got[k].MergedAt = got[k].MergedAt.UTC() // DeepEqual compares the zone too
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, %v; calls %v", got, err, s.calls)
	}
}

func TestSearchFailuresAreErrors(t *testing.T) {
	ctx := context.Background()
	// The command fails.
	if _, err := searcher(t, "github", "https://github.com/o/r", &stub{out: map[string]string{}}).SearchMRs(ctx, "x-1"); err == nil {
		t.Error("github: a failed search returned no error")
	}
	// The remote names no repository: no CLI is run.
	s := &stub{out: map[string]string{}}
	if _, err := searcher(t, "gitlab", "/srv/git/r.git", s).SearchMRs(ctx, "x-1"); err == nil || len(s.calls) != 1 {
		t.Errorf("gitlab without a repository: %v, calls %v", err, s.calls)
	}
	// Undecodable output.
	key := "glab api --hostname gitlab.com projects/g%2Fp/merge_requests?per_page=100&search=x-1&state=all"
	if _, err := searcher(t, "gitlab", "https://gitlab.com/g/p", &stub{out: map[string]string{key: "<html>"}}).SearchMRs(ctx, "x-1"); err == nil {
		t.Error("gitlab: bad JSON returned no error")
	}
	// A full page may have missed some.
	page := "[" + strings.TrimSuffix(strings.Repeat(`{"url":"u","state":"OPEN"},`, SearchLimit), ",") + "]"
	key = `gh pr list --repo github.com/o/r --state all --search "x-1" in:title,body --limit 100 --json url,title,headRefName,state,author,mergedAt`
	got, err := searcher(t, "github", "https://github.com/o/r", &stub{out: map[string]string{key: page}}).SearchMRs(ctx, "x-1")
	if !errors.Is(err, ErrIncomplete) || len(got) != SearchLimit {
		t.Errorf("full page: %d results, %v", len(got), err)
	}
	// none cannot search.
	if _, ok := Forge(none{}).(Searcher); ok {
		t.Error("none is a Searcher")
	}
}

// An ssh host alias resolves, through ssh -G, to the host ssh connects to,
// which picks the forge and its API host. github.com and gitlab.com are not
// asked about (a config may send them to an ssh-only host), and an https
// remote never is. A failed or unusable answer keeps the alias.
func TestSelectResolvesSSHHostAliases(t *testing.T) {
	const ghSearch = `gh pr list --repo %s/o/r --state all --search "x-1" in:title,body --limit 100 --json url,title,headRefName,state,author,mergedAt`
	for _, tc := range []struct {
		remote, ssh, wantForge, wantHost string
		asked                            bool
	}{
		{"git@github-work:o/r.git", "user git\nhostname github.com\nport 22\n", "github", "github.com", true},
		{"ssh://git@work/o/r.git", "hostname gitlab.example.com\n", "gitlab", "gitlab.example.com", true},
		{"git@github-work:o/r.git", "", "github", "github-work", true},                            // ssh -G fails
		{"git@github-work:o/r.git", "hostname -oProxyCommand=x\n", "github", "github-work", true}, // not a host
		{"git@github.com:o/r.git", "hostname ssh.github.com\n", "github", "github.com", false},
		{"https://github-work/o/r.git", "hostname github.com\n", "github", "github-work", false},
		// The alias names the forge, the host it resolves to does not.
		{"git@github-corp:o/r.git", "hostname git.corp.example\n", "github", "git.corp.example", true},
		// The resolved host wins when the two disagree.
		{"git@github-mirror:g/p.git", "hostname gitlab.example.com\n", "gitlab", "", true},
		// Case does not matter.
		{"git@GitHub.com:o/r.git", "hostname ssh.github.com\n", "github", "github.com", false},
		// ssh over port 443 maps back to the API host.
		{"git@github-work:o/r.git", "hostname ssh.github.com\nport 443\n", "github", "github.com", true},
		// An scp-style remote with no user resolves as one with a user.
		{"github-work:o/r.git", "hostname github.com\n", "github", "github.com", true},
		{"work:o/r.git", "hostname gitlab.example.com\n", "gitlab", "", true},
		{"github.com:o/r.git", "hostname ssh.github.com\n", "github", "github.com", false},
	} {
		alias, _ := remoteRepo(tc.remote)
		s := &stub{out: map[string]string{"git remote get-url origin": tc.remote + "\n"}}
		if tc.ssh != "" {
			s.out["ssh -G "+alias] = tc.ssh
		}
		f, err := Select(context.Background(), "auto", "origin", s.run)
		if err != nil || f.Name() != tc.wantForge {
			t.Errorf("%+v: got %v, %v", tc, f, err)
			continue
		}
		if asked := slices.Contains(s.calls, "ssh -G "+alias); asked != tc.asked {
			t.Errorf("%+v: ssh -G asked = %v; calls %v", tc, asked, s.calls)
		}
		if tc.wantForge != "github" {
			continue
		}
		s.out[fmt.Sprintf(ghSearch, tc.wantHost)] = "[]"
		if _, err := f.(Searcher).SearchMRs(context.Background(), "x-1"); err != nil {
			t.Errorf("%+v: search on %s: %v; calls %v", tc, tc.wantHost, err, s.calls)
		}
	}
}

// An alias that is not a plain host name is never handed to ssh, and a local
// path is not an ssh remote at all.
func TestSelectNeverAsksSSHAboutAnOption(t *testing.T) {
	for _, remote := range []string{"git@-oProxyCommand=x:o/r.git", "-oProxyCommand=x:o/r.git", "/srv/a@github-work:o/r", "C:/src/github/r.git", "[fe80::1]:o/r.git", "github::o/r"} {
		s := &stub{out: map[string]string{"git remote get-url origin": remote + "\n"}}
		f, err := Select(context.Background(), "auto", "origin", s.run)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range s.calls {
			if strings.HasPrefix(c, "ssh ") {
				t.Errorf("%s: ssh asked: %v", remote, s.calls)
			}
		}
		if strings.HasPrefix(remote, "/") || strings.HasPrefix(remote, "C:") || strings.Contains(remote, "::") {
			if f.Name() != "none" {
				t.Errorf("%s: forge %s, want none", remote, f.Name())
			}
		}
	}
}

func TestSSHRemote(t *testing.T) {
	for remote, want := range map[string]bool{
		"git@github.com:o/r.git":     true,
		"github-work:o/r.git":        true,
		"ssh://git@host/o/r":         true,
		"git+ssh://host/o/r":         true,
		"https://git@github.com/o/r": false,
		"/srv/a@host:o/r":            false,
		"/srv/git/r.git":             false,
		"C:/src/r.git":               false,
		"r.git":                      false,
		"hg::/srv/r":                 false,
		"[fe80::1]:o/r":              true,
	} {
		if got := sshRemote(remote); got != want {
			t.Errorf("sshRemote(%q) = %v, want %v", remote, got, want)
		}
	}
}

// gh takes only owner/repo: a deeper path is refused, as ErrCannotSearch,
// without running gh.
func TestGitHubRefusesANestedPath(t *testing.T) {
	s := &stub{out: map[string]string{}}
	_, err := searcher(t, "auto", "git@github.com:o/r/extra.git", s).SearchMRs(context.Background(), "x-1")
	if !errors.Is(err, ErrCannotSearch) || !strings.Contains(err.Error(), "o/r/extra") || !strings.Contains(err.Error(), "owner/repo") {
		t.Errorf("got %v", err)
	}
	if want := []string{"git remote get-url origin"}; !reflect.DeepEqual(s.calls, want) {
		t.Errorf("calls = %v, want %v", s.calls, want)
	}
	// GitLab's nested groups are searchable.
	key := "glab api --hostname gitlab.com projects/g%2Fsub%2Fp/merge_requests?per_page=100&search=x-1&state=all"
	if _, err := searcher(t, "auto", "git@gitlab.com:g/sub/p.git", &stub{out: map[string]string{key: "[]"}}).SearchMRs(context.Background(), "x-1"); err != nil {
		t.Errorf("gitlab nested group: %v", err)
	}
	// No repository at all is ErrCannotSearch too.
	if _, err := searcher(t, "github", "/srv/git/r.git", &stub{out: map[string]string{}}).SearchMRs(context.Background(), "x-1"); !errors.Is(err, ErrCannotSearch) {
		t.Errorf("no repository: %v", err)
	}
}

// --forge none never asks ssh; a gitlab alias resolving to a corporate host
// stays gitlab, with that host for the API.
func TestSelectAliasEdgeCases(t *testing.T) {
	s := &stub{out: map[string]string{"git remote get-url origin": "git@gitlab-corp:g/p.git\n", "ssh -G gitlab-corp": "hostname git.corp.example\n"}}
	if f, err := Select(context.Background(), "none", "origin", s.run); err != nil || f.Name() != "none" || slices.Contains(s.calls, "ssh -G gitlab-corp") {
		t.Errorf("none: %v, %v; calls %v", f, err, s.calls)
	}
	key := "glab api --hostname git.corp.example projects/g%2Fp/merge_requests?per_page=100&search=x-1&state=all"
	s.out[key] = "[]"
	if _, err := searcher(t, "auto", "git@gitlab-corp:g/p.git", s).SearchMRs(context.Background(), "x-1"); err != nil {
		t.Errorf("gitlab alias: %v; calls %v", err, s.calls)
	}
}

// ssh -G runs under its own bound, whatever the caller's deadline.
func TestSelectBoundsSSHG(t *testing.T) {
	var dl time.Time
	var ok bool
	run := func(ctx context.Context, name string, args ...string) ([]byte, error) {
		switch name {
		case "git":
			return []byte("git@github-work:o/r.git\n"), nil
		case "ssh":
			dl, ok = ctx.Deadline()
			return []byte("hostname github.com\n"), nil
		}
		return nil, errors.New("exit 1")
	}
	if _, err := Select(context.Background(), "auto", "origin", run); err != nil {
		t.Fatal(err)
	}
	if !ok || time.Until(dl) > sshClock {
		t.Fatalf("ssh -G deadline = %v, %v", dl, ok)
	}
}

// Exec does not wait on a child left holding its output: a cancelled command
// returns soon after its context ends, and one that exited 0 is a success.
func TestExecDoesNotWaitOnAChildHoldingOutput(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := Exec(ctx, "sh", "-c", "sleep 4 & sleep 4"); err == nil {
		t.Error("a cancelled command returned no error")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("Exec waited %v after its context ended", d)
	}
	start = time.Now()
	out, err := Exec(context.Background(), "sh", "-c", "echo ok; sleep 4 &")
	if err != nil || strings.TrimSpace(string(out)) != "ok" {
		t.Errorf("exited 0 with a lingering child: %q, %v", out, err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("Exec waited %v on a lingering child", d)
	}
}

// Exec asks a cancelled command to stop with SIGTERM, which it can handle,
// rather than killing it outright. It cancels only once the script has
// created ready, after setting its trap: a cancel timed from the start races
// the trap on a loaded machine. The paths reach the script through its
// environment, not its text, so a temp path holding a quote or $ cannot break it.
func TestExecSendsSIGTERMWhenCancelled(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGTERM is POSIX; Windows kills the command")
	}
	dir := t.TempDir()
	mark, ready := filepath.Join(dir, "term"), filepath.Join(dir, "ready")
	t.Setenv("FORGE_TEST_MARK", mark)
	t.Setenv("FORGE_TEST_READY", ready)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := Exec(ctx, "sh", "-c", `trap 'echo term > "$FORGE_TEST_MARK"; exit 143' TERM
: > "$FORGE_TEST_READY"
while :; do sleep 0.05; done`)
		done <- err
	}()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	wait := 30 * time.Second
	if d, ok := t.Deadline(); ok {
		wait = min(wait, time.Until(d)/2)
	}
	timeout := time.After(wait)
	for {
		select {
		case err := <-done:
			t.Fatalf("the command exited before it was ready: %v", err)
		case <-timeout:
			cancel()
			<-done
			t.Fatal("the command never became ready")
		case <-tick.C:
		}
		if _, err := os.Stat(ready); err == nil {
			break
		}
	}
	cancel()
	if err := <-done; err == nil {
		t.Fatal("a cancelled command returned no error")
	}
	if b, err := os.ReadFile(mark); err != nil || string(b) != "term\n" {
		t.Errorf("the command did not see SIGTERM: %q, %v", b, err)
	}
}

// RecentMRs is a plain listing, not a search: gh pr list with no --search,
// the GitLab API ordered by update. A full page is not ErrIncomplete.
func TestRecentMRs(t *testing.T) {
	ctx := context.Background()
	gh := `gh pr list --repo github.com/o/r --state all --limit 100 --json url,title,headRefName,state,author,mergedAt`
	page := "[" + strings.TrimSuffix(strings.Repeat(`{"url":"u","headRefName":"work/x-1","state":"OPEN"},`, SearchLimit), ",") + "]"
	got, err := searcher(t, "github", "https://github.com/o/r", &stub{out: map[string]string{gh: page}}).RecentMRs(ctx)
	if err != nil || len(got) != SearchLimit || got[0] != (MR{URL: "u", Branch: "work/x-1", State: "open"}) {
		t.Errorf("github: %d results, %v", len(got), err)
	}
	gl := "glab api --hostname gitlab.com projects/g%2Fp/merge_requests?order_by=updated_at&per_page=100&state=all"
	got, err = searcher(t, "gitlab", "https://gitlab.com/g/p", &stub{out: map[string]string{gl: `[{"web_url":"w","source_branch":"fix/x-1","state":"opened"}]`}}).RecentMRs(ctx)
	if err != nil || !reflect.DeepEqual(got, []MR{{URL: "w", Branch: "fix/x-1", State: "open"}}) {
		t.Errorf("gitlab: %+v, %v", got, err)
	}
	// The same refusals as a search: no CLI is run.
	s := &stub{out: map[string]string{}}
	if _, err := searcher(t, "github", "https://github.com/o/r/x", s).RecentMRs(ctx); !errors.Is(err, ErrCannotSearch) || len(s.calls) != 1 {
		t.Errorf("github without owner/repo: %v, calls %v", err, s.calls)
	}
	if _, err := searcher(t, "gitlab", "https://gitlab.com/g/p", &stub{out: map[string]string{gl: "<html>"}}).RecentMRs(ctx); err == nil {
		t.Error("gitlab: bad JSON returned no error")
	}
}
