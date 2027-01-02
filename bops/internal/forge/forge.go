// Package forge answers questions about merge requests: has one merged, and
// what commit is it at (SPEC.md §7), and, for github and gitlab, which ones a
// text search finds and which are the newest (Searcher). Nothing else in bops knows what a pull
// request is. Forge CLIs are the only way in, so no token handling
// lives here.
package forge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/proc"
)

// Merged is the answer to is_merged.
type Merged string

const (
	Yes     Merged = "true"
	No      Merged = "false"
	Unknown Merged = "unknown"
)

// Forge is the adapter from SPEC §7; search_mrs is the separate Searcher.
type Forge interface {
	Name() string
	// IsMerged returns Unknown rather than failing, so one bad ref cannot
	// stop a sweep. head is the commit the merge request is at, from the
	// same answer, "" when the forge gave none.
	IsMerged(ctx context.Context, ref string) (m Merged, head string)
	// RefSHA's errors do not name the ref (ledger text): a caller that
	// shows one names the ref itself, as intent.ShowRef shows it.
	RefSHA(ctx context.Context, ref string) (string, error)
}

// MR is a merge request a search found. State is open, merged or closed.
// Author is its author's login, "" when the forge did not give one.
// MergedAt is when a merged one merged, zero when the forge did not say.
type MR struct {
	URL, Title, Branch, State, Author string
	MergedAt                          time.Time
}

// mergedAt parses a forge's merge time, zero when it is missing or not
// RFC 3339.
func mergedAt(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// ErrCannotSearch is wrapped by a search refused because the lock remote's
// URL names no repository this forge can search: no CLI was run, so the
// failure is not the CLI's or its login's.
var ErrCannotSearch = errors.New("cannot search this repository's merge requests")

// ErrIncomplete is returned, with the merge requests found, when a search
// hit its result limit, so a merge request it did not return may exist.
var ErrIncomplete = errors.New("the forge search hit its result limit, so it may have missed some")

// SearchLimit is the most merge requests one search returns.
const SearchLimit = 100

// Searcher is a forge that can search its merge requests. none is not one.
type Searcher interface {
	// SearchMRs returns the merge requests of this repository, in any
	// state, that the forge's text search finds for text (a bead id).
	SearchMRs(ctx context.Context, text string) ([]MR, error)
	// RecentMRs returns up to SearchLimit merge requests of this
	// repository, in any state, newest first (github: by creation; gitlab:
	// by last update). It is a plain listing, not the search index, so a
	// caller matching it locally finds one that names a bead only in its
	// source branch, which a search of titles and descriptions misses. A
	// full page is not an error: older ones are simply not listed.
	RecentMRs(ctx context.Context) ([]MR, error)
}

// Runner executes an external command and returns stdout.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

// Exec runs a real command.
func Exec(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	// Asked to stop with SIGTERM when ctx ends, killed a second later. The
	// second also bounds the wait for a child the command left holding its
	// output (an ssh Match exec, say), so Run does not wait past it.
	proc.Stop(cmd, time.Second)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) && cmd.ProcessState != nil && cmd.ProcessState.Success() {
		err = nil // it exited 0 and its output is complete; only the child lingered
	}
	if err != nil {
		return out.Bytes(), fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return out.Bytes(), nil
}

// Select returns the named forge. "auto" or "" infers it from the URL of
// remote, the repository's lock.remote ("" means origin), falling back to
// none when that remote is missing or has no recognisable host. The lock
// remote is used even under lock.mode none: it is the remote the repository
// is configured to share through. A named github or gitlab forge also takes
// its API host from that remote. The host is compared ignoring case, and,
// unless the forge is none, an ssh remote's host alias is first resolved to
// the host ssh connects to (sshHost); auto picks the forge from that host,
// else from the alias, and the API host is the resolved one.
func Select(ctx context.Context, name, remote string, run Runner) (Forge, error) {
	if name != "" && name != "auto" && name != "github" && name != "gitlab" && name != "none" {
		return nil, fmt.Errorf("unknown forge %q (have: auto, github, gitlab, none)", name)
	}
	if remote == "" {
		remote = "origin"
	}
	host, alias, repo := "", "", ""
	if out, err := run(ctx, "git", "remote", "get-url", remote); err == nil {
		u := strings.TrimSpace(string(out))
		host, repo = remoteRepo(u)
		host = strings.ToLower(host)
		alias = host
		if name != "none" && sshRemote(u) {
			host = sshHost(ctx, host, run)
		}
	}
	if name == "" || name == "auto" {
		// The host decides; the alias only when the host it resolves to
		// names neither forge (gitlab-corp for git.corp.example).
		if name = forgeIn(host); name == "none" {
			name = forgeIn(alias)
		}
	}
	switch name {
	case "github":
		return &github{run: run, host: orDefault(host, "github.com"), repo: repo}, nil
	case "gitlab":
		return &gitlab{run: run, host: orDefault(host, "gitlab.com"), repo: repo}, nil
	}
	return none{}, nil
}

// forgeIn is the forge a host name names, else none.
func forgeIn(host string) string {
	switch {
	case strings.Contains(host, "github"):
		return "github"
	case strings.Contains(host, "gitlab"):
		return "gitlab"
	}
	return "none"
}

// sshRemote reports whether remote is reached over ssh: ssh:// (or
// git+ssh://, ssh+git://) or scp-style.
func sshRemote(remote string) bool {
	if i := strings.Index(remote, "://"); i >= 0 {
		return strings.Contains(remote[:i], "ssh")
	}
	_, _, ok := scpRemote(remote)
	return ok
}

// scpRemote splits an scp-style remote ([user@]host:path, or with a
// bracketed host [user@host:port]:path or user@[host:port]:path) as git reads
// one: not a URL (scheme://) or a remote helper (transport::address), with a
// colon and no slash before the first one. A single letter before that colon
// is a Windows drive (C:/repo), not a host. A bracket closes at its first ]
// and must be followed by the colon. The host is what follows the last @
// before the path; from a bracketed one, as git's get_host_and_port does, an
// empty port or one below 65536 is dropped (an IPv6 address keeps its colons,
// and names no forge). A host with a backslash is not one.
func scpRemote(remote string) (host, path string, ok bool) {
	if strings.Contains(remote, "://") {
		return "", "", false
	}
	colon := strings.Index(remote, ":")
	if colon < 0 || strings.Contains(remote[:colon], "/") || (colon == 1 && isLetter(remote[0])) {
		return "", "", false
	}
	// git looks for @[ past the first colon too (user:pw@[host]:path); here
	// only up to the first slash, so a path's text is never taken for a host.
	head := remote
	if i := strings.IndexByte(remote, '/'); i >= 0 {
		head = remote[:i]
	}
	open := strings.Index(head, "@[") + 1 // the [, else 0
	bracketed := open > 0 || remote[0] == '['
	if bracketed {
		end := strings.IndexByte(remote[open:], ']') + open
		if end < open || !strings.HasPrefix(remote[end+1:], ":") {
			return "", "", false
		}
		host, path = remote[:open]+remote[open+1:end], remote[end+2:]
	} else {
		if strings.HasPrefix(remote[colon:], "::") {
			return "", "", false
		}
		host, path = remote[:colon], remote[colon+1:]
	}
	if at := strings.LastIndex(host, "@"); at >= 0 {
		host = host[at+1:]
	}
	if h, port, cut := strings.Cut(host, ":"); bracketed && cut {
		if n, err := strconv.Atoi(port); port == "" || err == nil && n >= 0 && n < 65536 {
			host = h
		}
	}
	if host == "" || strings.Contains(host, `\`) {
		return "", "", false
	}
	return host, path, true
}

func isLetter(c byte) bool { return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' }

// sshHost resolves an ssh host alias (git@github-work:o/r.git, or
// github-work:o/r.git) to the host ssh connects to, from the hostname line of
// ssh -G, so the forge and its API host are the real ones. github.com and gitlab.com are kept as they are,
// and their ssh-over-443 hosts (ssh.github.com, altssh.gitlab.com) map back
// to them: neither serves the API. When ssh -G fails, takes over
// sshClock, or answers nothing usable, host is kept.
func sshHost(ctx context.Context, host string, run Runner) string {
	if host == "" || host == "github.com" || host == "gitlab.com" || !safeHost.MatchString(host) {
		return host
	}
	ctx, cancel := context.WithTimeout(ctx, sshClock)
	defer cancel()
	out, err := run(ctx, "ssh", "-G", host)
	if err != nil {
		return host
	}
	for _, line := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), " "); ok && strings.EqualFold(k, "hostname") {
			v = strings.ToLower(strings.TrimSpace(v))
			switch {
			case v == "ssh.github.com":
				return "github.com"
			case v == "altssh.gitlab.com":
				return "gitlab.com"
			case safeHost.MatchString(v):
				return v
			}
			return host
		}
	}
	return host
}

// sshClock bounds ssh -G, which reads ssh config and may run its Match exec
// commands.
const sshClock = 5 * time.Second

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// remoteRepo extracts the host and the repository path (owner/name, or
// group/sub/project, without .git) from https://, ssh:// and scp-style
// remotes, with or without a user. A local path has neither; a path with an
// unsafe segment is "".
func remoteRepo(remote string) (host, repo string) {
	var path string
	if strings.Contains(remote, "://") {
		u, err := url.Parse(remote)
		if err != nil || u.Scheme == "file" {
			return "", ""
		}
		host, path = u.Hostname(), u.Path
	} else if h, p, ok := scpRemote(remote); ok {
		host, path = h, p
	} else {
		return "", ""
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	parts := strings.Split(path, "/")
	for _, p := range parts {
		if !safeSegment.MatchString(p) || p == "." || p == ".." {
			return host, ""
		}
	}
	if len(parts) < 2 {
		return host, ""
	}
	return host, path
}

// noRepo is the search error when the remote names no repository.
func noRepo(host string) error {
	return fmt.Errorf("%w: the lock remote's URL names no repository on %s", ErrCannotSearch, host)
}

var (
	// safeHost is a host name ssh may be asked about, or answer with: not an
	// option, not empty.
	safeHost    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
	safeLogin   = regexp.MustCompile(`^[A-Za-z0-9_.\[\]/-]{1,100}$`)
	safeSegment = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	number      = regexp.MustCompile(`^[0-9]+$`)
)

// segments checks that ref is on host and returns its clean path parts. Its
// errors, and fetch's, leave the ref out: it is ledger text, and the caller
// names it in a form no shell acts on (intent.ShowRef). The
// host check matters: refs come from the ledger, and a forge CLI must not
// be pointed at a server this repository does not use.
func segments(ref, host string) ([]string, error) {
	u, err := url.Parse(ref)
	if err != nil {
		return nil, errors.New("the ref is not a URL")
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return nil, errors.New("the ref is not an http(s) URL")
	}
	if !strings.EqualFold(u.Hostname(), host) {
		return nil, fmt.Errorf("the ref is not on %s", host)
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	for _, p := range parts {
		if !safeSegment.MatchString(p) || p == "." || p == ".." {
			return nil, errors.New("the ref has an invalid path")
		}
	}
	return parts, nil
}

// --- GitHub

type github struct {
	run  Runner
	host string
	repo string // owner/name, from the lock remote's URL
}

func (g *github) Name() string { return "github" }

type githubPull struct {
	Merged bool `json:"merged"`
	Head   struct {
		SHA string `json:"sha"`
	} `json:"head"`
}

func (g *github) fetch(ctx context.Context, ref string) (*githubPull, error) {
	p, err := segments(ref, g.host)
	if err != nil {
		return nil, err
	}
	if len(p) != 4 || p[2] != "pull" || !number.MatchString(p[3]) {
		return nil, errors.New("the ref is not a pull request")
	}
	out, err := g.run(ctx, "gh", "api", "--hostname", g.host, fmt.Sprintf("repos/%s/%s/pulls/%s", p[0], p[1], p[3]))
	if err != nil {
		return nil, err
	}
	var pull githubPull
	if err := json.Unmarshal(out, &pull); err != nil {
		return nil, fmt.Errorf("decode pull request: %w", err)
	}
	return &pull, nil
}

func (g *github) IsMerged(ctx context.Context, ref string) (Merged, string) {
	pull, err := g.fetch(ctx, ref)
	if err != nil {
		return Unknown, ""
	}
	if pull.Merged {
		return Yes, pull.Head.SHA
	}
	return No, pull.Head.SHA
}

func (g *github) RefSHA(ctx context.Context, ref string) (string, error) {
	pull, err := g.fetch(ctx, ref)
	if err != nil {
		return "", err
	}
	return pull.Head.SHA, nil
}

type githubSearchHit struct {
	URL         string `json:"url"`
	Title       string `json:"title"`
	HeadRefName string `json:"headRefName"`
	State       string `json:"state"` // OPEN, CLOSED or MERGED
	MergedAt    string `json:"mergedAt"`
	Author      struct {
		Login string `json:"login"`
	} `json:"author"`
}

// login is a forge's author login as evidence may show it, "" when it is
// missing or not a plain login.
func login(s string) string {
	if !safeLogin.MatchString(s) {
		return ""
	}
	return s
}

// SearchMRs runs gh pr list --search, the forge's search of titles and
// bodies (not comments), for text as a phrase.
func (g *github) SearchMRs(ctx context.Context, text string) ([]MR, error) {
	mrs, err := g.list(ctx, "--search", `"`+strings.ReplaceAll(text, `"`, "")+`" in:title,body`)
	if err == nil && len(mrs) >= SearchLimit {
		return mrs, ErrIncomplete
	}
	return mrs, err
}

// RecentMRs runs gh pr list without a search: the newest pull requests by
// creation, read from the API's listing rather than the search index (and
// not counted against its rate limit).
func (g *github) RecentMRs(ctx context.Context) ([]MR, error) {
	return g.list(ctx)
}

// list runs gh pr list over every state, with extra arguments.
func (g *github) list(ctx context.Context, extra ...string) ([]MR, error) {
	if g.repo == "" {
		return nil, noRepo(g.host)
	}
	if strings.Count(g.repo, "/") != 1 {
		return nil, fmt.Errorf("%w: the lock remote's URL path %s on %s is not owner/repo, which gh needs", ErrCannotSearch, g.repo, g.host)
	}
	args := append([]string{"pr", "list", "--repo", g.host + "/" + g.repo, "--state", "all"}, extra...)
	out, err := g.run(ctx, "gh", append(args, "--limit", strconv.Itoa(SearchLimit),
		"--json", "url,title,headRefName,state,author,mergedAt")...)
	if err != nil {
		return nil, err
	}
	var hits []githubSearchHit
	if err := json.Unmarshal(out, &hits); err != nil {
		return nil, fmt.Errorf("decode pull request list: %w", err)
	}
	mrs := make([]MR, 0, len(hits))
	for _, h := range hits {
		mrs = append(mrs, MR{URL: h.URL, Title: h.Title, Branch: h.HeadRefName, State: strings.ToLower(h.State), Author: login(h.Author.Login), MergedAt: mergedAt(h.MergedAt)})
	}
	return mrs, nil
}

// --- GitLab

type gitlab struct {
	run  Runner
	host string
	repo string // group/sub/project, from the lock remote's URL
}

func (g *gitlab) Name() string { return "gitlab" }

type gitlabMR struct {
	State string `json:"state"`
	SHA   string `json:"sha"`
}

func (g *gitlab) fetch(ctx context.Context, ref string) (*gitlabMR, error) {
	p, err := segments(ref, g.host)
	if err != nil {
		return nil, err
	}
	// group/sub/project/-/merge_requests/1
	n := len(p)
	if n < 5 || p[n-3] != "-" || p[n-2] != "merge_requests" || !number.MatchString(p[n-1]) {
		return nil, errors.New("the ref is not a merge request")
	}
	project := url.PathEscape(strings.Join(p[:n-3], "/"))
	out, err := g.run(ctx, "glab", "api", "--hostname", g.host, fmt.Sprintf("projects/%s/merge_requests/%s", project, p[n-1]))
	if err != nil {
		return nil, err
	}
	var mr gitlabMR
	if err := json.Unmarshal(out, &mr); err != nil {
		return nil, fmt.Errorf("decode merge request: %w", err)
	}
	return &mr, nil
}

func (g *gitlab) IsMerged(ctx context.Context, ref string) (Merged, string) {
	mr, err := g.fetch(ctx, ref)
	if err != nil {
		return Unknown, ""
	}
	if mr.State == "merged" {
		return Yes, mr.SHA
	}
	return No, mr.SHA
}

func (g *gitlab) RefSHA(ctx context.Context, ref string) (string, error) {
	mr, err := g.fetch(ctx, ref)
	if err != nil {
		return "", err
	}
	return mr.SHA, nil
}

type gitlabSearchHit struct {
	WebURL       string `json:"web_url"`
	Title        string `json:"title"`
	SourceBranch string `json:"source_branch"`
	State        string `json:"state"` // opened, closed, locked or merged
	MergedAt     string `json:"merged_at"`
	Author       struct {
		Username string `json:"username"`
	} `json:"author"`
}

// SearchMRs asks the merge requests API to search titles and descriptions
// for text, in every state.
func (g *gitlab) SearchMRs(ctx context.Context, text string) ([]MR, error) {
	mrs, err := g.list(ctx, url.Values{"search": {text}})
	if err == nil && len(mrs) >= SearchLimit {
		return mrs, ErrIncomplete
	}
	return mrs, err
}

// RecentMRs asks the merge requests API, without a search, for the most
// recently updated ones in every state.
func (g *gitlab) RecentMRs(ctx context.Context) ([]MR, error) {
	return g.list(ctx, url.Values{"order_by": {"updated_at"}})
}

// list asks the merge requests API for one page of q, in every state.
func (g *gitlab) list(ctx context.Context, q url.Values) ([]MR, error) {
	if g.repo == "" {
		return nil, noRepo(g.host)
	}
	q.Set("state", "all")
	q.Set("per_page", strconv.Itoa(SearchLimit))
	out, err := g.run(ctx, "glab", "api", "--hostname", g.host,
		fmt.Sprintf("projects/%s/merge_requests?%s", url.PathEscape(g.repo), q.Encode()))
	if err != nil {
		return nil, err
	}
	var hits []gitlabSearchHit
	if err := json.Unmarshal(out, &hits); err != nil {
		return nil, fmt.Errorf("decode merge request list: %w", err)
	}
	mrs := make([]MR, 0, len(hits))
	for _, h := range hits {
		state := h.State
		if state == "opened" || state == "locked" {
			state = "open"
		}
		mrs = append(mrs, MR{URL: h.WebURL, Title: h.Title, Branch: h.SourceBranch, State: state, Author: login(h.Author.Username), MergedAt: mergedAt(h.MergedAt)})
	}
	return mrs, nil
}

// --- none

type none struct{}

func (none) Name() string { return "none" }

func (none) IsMerged(context.Context, string) (Merged, string) { return Unknown, "" }

func (none) RefSHA(context.Context, string) (string, error) {
	return "", errors.New("no forge configured: cannot verify a ref")
}
