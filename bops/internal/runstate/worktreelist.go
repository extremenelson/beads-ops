package runstate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// worktreeListTimeout bounds git worktree list, which Holds runs inside every
// command that reads the holds: a hung git must not hang bops. A var for
// tests.
var worktreeListTimeout = 10 * time.Second

// gitWorktreeList is `git worktree list --porcelain` run in dir. A var for
// tests.
var gitWorktreeList = func(dir string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), worktreeListTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "worktree", "list", "--porcelain")
	cmd.Env = withoutRepoEnv(os.Environ())
	cmd.WaitDelay = time.Second // a git child holding the pipe open does not outlast the timeout
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("timed out after %s", worktreeListTimeout)
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			if msg := strings.TrimSpace(string(ee.Stderr)); msg != "" {
				return nil, fmt.Errorf("%w: %s", err, msg)
			}
		}
		return nil, err
	}
	return out, nil
}

// withoutRepoEnv is env without the variables that make git use a repository
// other than the one -C names (as a git hook's environment sets them): the
// listing must describe the clone the runs belong to, or a live hold would
// read as stranded.
func withoutRepoEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		switch name {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_OBJECT_DIRECTORY",
			"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_NAMESPACE", "GIT_PREFIX", "GIT_CEILING_DIRECTORIES",
			"GIT_DISCOVERY_ACROSS_FILESYSTEM":
			continue
		}
		out = append(out, kv)
	}
	return out
}

// listedGitDirs is registeredGitDirs, run the first time it is asked for and
// kept for this Store's life, so git runs at most once per Store. Where git
// fails the hold is kept, not stranded, and the failure is warned of once.
func (s *Store) listedGitDirs() (map[string]bool, error) {
	if s.listRead {
		return s.listed, s.listErr
	}
	s.listRead = true
	s.listed, s.listErr = s.registeredGitDirs()
	if s.listErr != nil {
		w := fmt.Sprintf("git worktree list failed (%v), so a hold whose worktree path is gone is not treated as stranded; run it in %s to see why", s.listErr, s.worktree)
		if s.Warn != nil {
			s.Warn(w)
		} else {
			fmt.Fprintln(os.Stderr, "bops: warning: "+w)
		}
	}
	return s.listed, s.listErr
}

// registeredGitDirs is the set of git directories (canonDir) of the worktrees
// git lists for this clone. A worktree git marks prunable, whose directory is
// gone though its record is not yet pruned, is not in it: a deleted worktree
// is not a live one.
func (s *Store) registeredGitDirs() (map[string]bool, error) {
	out, err := gitWorktreeList(s.worktree)
	if err != nil {
		return nil, err
	}
	set := map[string]bool{}
	for _, block := range strings.Split(strings.ReplaceAll(string(out), "\r\n", "\n"), "\n\n") {
		var path string
		prunable, locked := false, false
		for _, line := range strings.Split(block, "\n") {
			switch {
			case strings.HasPrefix(line, "worktree "):
				path = strings.TrimPrefix(line, "worktree ")
			case line == "prunable" || strings.HasPrefix(line, "prunable "):
				prunable = true
			case line == "locked" || strings.HasPrefix(line, "locked "):
				locked = true
			}
		}
		if path == "" || prunable {
			continue
		}
		d := worktreeGitDir(path)
		if d == "" && locked {
			// A locked worktree on media that is not mounted has no .git to
			// read, yet git keeps it (lock exists for that): find its admin
			// directory by the path it records.
			d = s.adminDirOf(path)
		}
		if d != "" {
			set[canonDir(d)] = true
		}
	}
	return set, nil
}

// adminDirOf is the administrative directory under the clone's worktrees/
// whose gitdir file names the .git of the worktree at path; "" if none.
func (s *Store) adminDirOf(path string) string {
	if s.common == "" {
		return ""
	}
	want := canonDir(filepath.Join(path, ".git"))
	entries, err := os.ReadDir(filepath.Join(s.common, "worktrees"))
	if err != nil {
		return ""
	}
	for _, e := range entries {
		dir := filepath.Join(s.common, "worktrees", e.Name())
		b, err := os.ReadFile(filepath.Join(dir, "gitdir"))
		if err != nil {
			continue
		}
		got := strings.TrimSpace(string(b))
		if !filepath.IsAbs(got) { // worktree.useRelativePaths
			got = filepath.Join(dir, got)
		}
		if canonDir(got) == want {
			return dir
		}
	}
	return ""
}

// worktreeGitDir reads the git directory of the worktree at path: its .git
// directory (the main worktree's), or the directory its .git file names (a
// linked worktree's). "" when it cannot be read, as for a bare repository.
func worktreeGitDir(path string) string {
	dot := filepath.Join(path, ".git")
	info, err := os.Stat(dot)
	if err != nil {
		return ""
	}
	if info.IsDir() {
		return dot
	}
	b, err := os.ReadFile(dot)
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(string(b), "\n")
	rest, ok := strings.CutPrefix(strings.TrimSpace(line), "gitdir:")
	if !ok {
		return ""
	}
	d := strings.TrimSpace(rest)
	if d == "" {
		return ""
	}
	if !filepath.IsAbs(d) {
		d = filepath.Join(path, d)
	}
	return d
}

// canonDir is dir cleaned and with symlinks resolved as far as it exists, so
// two spellings of one directory compare equal.
func canonDir(dir string) string {
	dir = filepath.Clean(dir)
	if r, err := filepath.EvalSymlinks(dir); err == nil {
		return r
	}
	// The directory is gone: resolve its parent, so /var and /private/var
	// still agree.
	if r, err := filepath.EvalSymlinks(filepath.Dir(dir)); err == nil {
		return filepath.Join(r, filepath.Base(dir))
	}
	return dir
}
