// Package bdx is the only package that knows how to talk to beads.
//
// v0 shells out to `bd --json`. A later implementation may open the ledger
// once per process through the beads Go library; the Runner interface is the
// seam. Writes never bypass bd (SPEC.md principle 4).
package bdx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/extremenelson/beads-ops/bops/internal/ledger"
	"github.com/extremenelson/beads-ops/bops/internal/lock"
	"github.com/extremenelson/beads-ops/bops/internal/proc"
)

// Runner executes one bd invocation and returns stdout.
type Runner interface {
	Run(ctx context.Context, args ...string) ([]byte, error)
}

// ErrNotFound means bd is not on PATH.
var ErrNotFound = errors.New("bd not found on PATH")

// Exec runs the real bd binary.
type Exec struct {
	Bin string // defaults to "bd"
}

// Run implements Runner.
func (e Exec) Run(ctx context.Context, args ...string) ([]byte, error) {
	bin := e.Bin
	if bin == "" {
		bin = "bd"
	}
	if _, err := exec.LookPath(bin); err != nil {
		return nil, ErrNotFound
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	proc.Stop(cmd, TermGrace)
	cmd.Env = append(GitEnv(os.Environ()), noPromptEnv(ctx)...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	// Callers parse raw-mode JSON; with BD_JSON_ENVELOPE=1 (the default in
	// bd 2.0) the same payload arrives as {data, schema_version}.
	body := ledger.Unwrap(out.Bytes())
	if err != nil {
		msg := failureText(errb.String())
		// bd reports failures as {"error": ...} on stdout in --json mode.
		var e struct{ Error, Hint string }
		if json.Unmarshal(body, &e) == nil && e.Error != "" {
			msg = withHint(e.Error, e.Hint)
		}
		// bd's stderr can hold a git server's remote: lines, so its control
		// sequences go here, before bops adds text after them.
		return body, fmt.Errorf("bd %s: %w: %s", strings.Join(args, " "), err, lock.Scrub(msg))
	}
	return body, nil
}

// gateNotice starts a line bd 1.4 prints before it decides whether to migrate
// an older ledger. It says bd is "auto-applying" the migrations even when bd
// then refuses to, so it is never the reason a command failed.
const gateNotice = "Smart gate (BD_SMART_GATE): "

// isNotice reports whether a stderr line is one bd prints before the reason it
// failed: gateNotice, or its warning that .beads is open to other users, which
// a fresh git clone gets from every command. Other "Warning: " lines stay: one
// can be the reason itself (bops-6b3l).
func isNotice(line string) bool {
	return strings.HasPrefix(line, gateNotice) ||
		strings.HasPrefix(line, "Warning: ") && strings.Contains(line, " has permissions ")
}

// failureText is why bd failed, from its stderr. bd can print notices there
// before the reason, and callers that show one line show the first, so the
// reason goes first: the {"error": ...} object bd ends with in --json mode, or
// else the text without the notices it starts with (bops-ism9).
func failureText(stderr string) string {
	text := strings.TrimSpace(stderr)
	for i := 0; i < len(text); {
		if text[i] == '{' {
			var e struct{ Error, Hint string }
			if json.Unmarshal(ledger.Unwrap([]byte(text[i:])), &e) == nil && e.Error != "" {
				return withHint(e.Error, e.Hint)
			}
		}
		n := strings.IndexByte(text[i:], '\n')
		if n < 0 {
			break
		}
		i += n + 1
	}
	for {
		line, rest, ok := strings.Cut(text, "\n")
		if !ok || !isNotice(line) {
			return text
		}
		text = strings.TrimSpace(rest)
	}
}

func withHint(msg, hint string) string {
	if hint == "" {
		return msg
	}
	return msg + " (" + hint + ")"
}

// TermGrace is how long bd has to exit after SIGTERM, when a command's time
// runs out, before it is killed. A kill can land inside a Dolt merge or
// commit, so SIGTERM comes first (bops-9rb). On bd 1.3.4, measured on a
// small local ledger (bops-ube2 and bops-qy2c,
// docs/research/2026-11-ledger-contention.md, Pulls killed part way), a
// SIGTERM 70 ms into bd dolt pull stopped it while it opened the store; one
// at 165 ms did not stop bd, which ran on to finish (that the merge was
// not yet committed then is read from a SIGKILL at 167 ms, a separate
// case). Run still reports such a pull as failed,
// because os/exec returns the context's error once the SIGTERM was sent. No pull
// killed there, by SIGTERM or SIGKILL, left the store mid-merge; a larger
// merge was not tried. Tests shorten it.
var TermGrace = 5 * time.Second

// noPromptEnv keeps the git and ssh under bd from asking for a password, a
// passphrase or a host key. bd runs in a process group of its own (proc.Stop),
// in the background of the terminal, where a prompt's read stops it silently
// until the command's time is up; without a prompt it fails at once and says
// why. The lock's own git calls run the same way (lock.Exec).
//
// GIT_SSH_COMMAND replaces core.sshCommand, so it is built from the one bd's
// git would have used. Where that cannot be read it is not set: plain ssh in
// its place could offer another key.
func noPromptEnv(ctx context.Context) []string {
	vars := []string{"GIT_TERMINAL_PROMPT=0"}
	configured := ""
	if os.Getenv("GIT_SSH_COMMAND") == "" && os.Getenv("GIT_SSH") == "" {
		var ok bool
		if configured, ok = userSSHCommand(ctx); !ok {
			return vars
		}
	}
	if ssh := lock.SSHCommand(configured); ssh != "" {
		vars = append(vars, "GIT_SSH_COMMAND="+ssh)
	}
	return vars
}

// userSSHCommand is the core.sshCommand bd's git reads: the system's, the
// user's or the environment's, but not this repository's own, since bd's git
// runs in the cache repository inside the Dolt database (probed: a
// core.sshCommand in the repository's config is not used). ok is false when
// git could not say.
func userSSHCommand(ctx context.Context) (command string, ok bool) {
	cmd := exec.CommandContext(ctx, "git", "config", "--null", "--show-scope", "--get-all", "core.sshCommand")
	proc.Stop(cmd, TermGrace)
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		return "", errors.As(err, &ee) && ee.ExitCode() == 1 // 1: it is not set
	}
	f := strings.Split(string(out), "\x00") // scope, value, scope, value, ""
	for i := 0; i+1 < len(f); i += 2 {
		if f[i] != "local" && f[i] != "worktree" {
			command = strings.TrimSpace(f[i+1]) // the last one wins, as in git
		}
	}
	return command, true
}

// foregroundMaintenance keeps git's automatic maintenance from detaching.
// bd syncs through a git remote cache inside the Dolt database, and each
// fetch into it starts `git maintenance run --auto`, which by default
// detaches and can run `git repack -d`. A detached repack deletes packs
// while the next bd command's `git cat-file` reads them, and Dolt then fails
// with "packfile ... index unavailable" (bops-3tm). In the foreground the
// repack finishes before bd exits. maintenance.autoDetach is git >= 2.48;
// older git reads gc.autoDetach, which the newer key falls back to.
var foregroundMaintenance = [][2]string{
	{"maintenance.autoDetach", "false"},
	{"gc.autoDetach", "false"},
}

// GitEnv returns env with foregroundMaintenance added as GIT_CONFIG_*
// entries, after any the caller already set. An unreadable GIT_CONFIG_COUNT
// is left as it is: git refuses it either way, and says why.
func GitEnv(env []string) []string {
	n, at := 0, -1
	for i, kv := range env {
		if v, ok := strings.CutPrefix(kv, "GIT_CONFIG_COUNT="); ok {
			at = i
			if v == "" {
				n = 0
				continue
			}
			c, err := strconv.Atoi(v)
			if err != nil || c < 0 {
				return env
			}
			n = c
		}
	}
	out := make([]string, 0, len(env)+1+2*len(foregroundMaintenance))
	for i, kv := range env {
		if i != at {
			out = append(out, kv)
		}
	}
	for _, kv := range foregroundMaintenance {
		out = append(out, fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", n, kv[0]), fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", n, kv[1]))
		n++
	}
	return append(out, fmt.Sprintf("GIT_CONFIG_COUNT=%d", n))
}

// Fake replays canned responses keyed by the joined argument string.
// Tests use it so no suite needs Dolt.
type Fake struct {
	Responses map[string][]byte
	// Sequences wins over Responses: successive calls with the same key
	// consume successive entries (the last one repeats). Use it when a
	// readback must differ from the read before a write.
	Sequences map[string][][]byte
	Calls     [][]string
	seqPos    map[string]int
}

// Run implements Runner.
func (f *Fake) Run(_ context.Context, args ...string) ([]byte, error) {
	f.Calls = append(f.Calls, args)
	key := strings.Join(args, " ")
	if seq, ok := f.Sequences[key]; ok && len(seq) > 0 {
		if f.seqPos == nil {
			f.seqPos = map[string]int{}
		}
		i := f.seqPos[key]
		if i < len(seq)-1 {
			f.seqPos[key] = i + 1
		}
		return seq[i], nil
	}
	if b, ok := f.Responses[key]; ok {
		return b, nil
	}
	return nil, fmt.Errorf("bdx.Fake: no response for %q", key)
}

// Version is what `bd version --json` reports (fields we rely on).
type Version struct {
	Version string `json:"version"`
	Backend string `json:"backend,omitempty"`
}

// DetectVersion asks bd for its version. It tolerates non-JSON output from
// older builds by returning the raw first line.
func DetectVersion(ctx context.Context, r Runner) (Version, error) {
	out, err := r.Run(ctx, "version", "--json")
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return Version{}, err
		}
		// Older bd may not accept --json; fall back to plain.
		out, err = r.Run(ctx, "version")
		if err != nil {
			return Version{}, err
		}
	}
	var v Version
	if json.Unmarshal(out, &v) == nil && v.Version != "" {
		return v, nil
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	return Version{Version: line}, nil
}
