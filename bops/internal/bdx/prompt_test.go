package bdx

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// promptRepo is a scratch repository, the working directory, whose own config
// and the user's global one name different ssh commands.
func promptRepo(t *testing.T, global, local string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(dir, "global"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, v := range []string{"GIT_SSH_COMMAND", "GIT_SSH", "GIT_CONFIG_COUNT"} {
		t.Setenv(v, "") // restored after the test
		os.Unsetenv(v)
	}
	repo := filepath.Join(dir, "repo")
	run := func(args ...string) {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	run("init", "-q", repo)
	t.Chdir(repo)
	if global != "" {
		run("config", "--global", "core.sshCommand", global)
	}
	if local != "" {
		run("config", "core.sshCommand", local)
	}
}

// bd's git calls must not prompt: they run outside the terminal's foreground
// group, where a read stops them silently until the command's time is up
// (bops-9xny). The ssh command they would have used is kept: bd's git runs in
// its own cache repository, so it never reads this repository's own
// core.sshCommand (probed on bd's git remote cache).
func TestRunKeepsBDsGitFromPrompting(t *testing.T) {
	const batch = " -o BatchMode=yes -o ConnectTimeout=10"
	for _, tc := range []struct{ name, global, local, env, want string }{
		{name: "default", want: "ssh" + batch},
		{name: "global", global: "ssh -i ~/.ssh/work", want: "ssh -i ~/.ssh/work" + batch},
		{name: "repo's own is not bd's", global: "ssh -i ~/.ssh/work", local: "ssh -i ~/.ssh/repo", want: "ssh -i ~/.ssh/work" + batch},
		{name: "environment", global: "ssh -i ~/.ssh/work", env: "ssh -F /x", want: "ssh -F /x" + batch},
		{name: "a wrapper is left alone", global: "my-wrapper --x", want: "my-wrapper --x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bd := script(t, `echo "$GIT_TERMINAL_PROMPT|$GIT_SSH_COMMAND"`)
			promptRepo(t, tc.global, tc.local)
			if tc.env != "" {
				t.Setenv("GIT_SSH_COMMAND", tc.env)
			}
			out, err := (Exec{Bin: bd}).Run(context.Background(), "dolt", "push")
			if got := strings.TrimSpace(string(out)); err != nil || got != "0|"+tc.want {
				t.Errorf("bd ran with %q, %v; want %q", got, err, "0|"+tc.want)
			}
		})
	}
}

// Where the user's ssh command cannot be read, none is set: replacing it with
// plain ssh could offer another key.
func TestRunSetsNoSSHCommandWhenConfigCannotBeRead(t *testing.T) {
	bd := script(t, `echo "$GIT_TERMINAL_PROMPT|$GIT_SSH_COMMAND"`)
	promptRepo(t, "", "")
	if err := os.WriteFile(os.Getenv("GIT_CONFIG_GLOBAL"), []byte("[core\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := (Exec{Bin: bd}).Run(context.Background(), "dolt", "push")
	if got := strings.TrimSpace(string(out)); err != nil || got != "0|" {
		t.Errorf("bd ran with %q, %v; want %q", got, err, "0|")
	}
}
