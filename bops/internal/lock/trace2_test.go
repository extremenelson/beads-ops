package lock

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// trace2Vars are git's GIT_TRACE2 targets and the switch for the normal
// target's brief form.
var trace2Vars = []string{"GIT_TRACE2", "GIT_TRACE2_PERF", "GIT_TRACE2_EVENT", "GIT_TRACE2_BRIEF", "GIT_TRACE2_PERF_BRIEF"}

// Real git 2.56 under each GIT_TRACE2 target on stderr, over an ssh command
// that writes a forge's lasting refusal and exits. Git traces its error
// before it prints it: under the normal and perf targets a timed "error"
// line, under the brief form the same without its time and source, under the
// event target a JSON line, each holding the message whose continuation
// lines ("Please make sure you have the correct access rights") the normal,
// perf and brief targets leave unprefixed. The refusal classifies
// forge_refused, as it does untraced, and the error holds what Scrub makes of
// the untraced stderr: no trace2 line, before the refusal or after it.
func TestFailureReadsARealTrace2SSHRefusal(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	const refusal = "ERROR: This repository was archived so it is read-only."
	for _, k := range append([]string{"GIT_TRACE", "GIT_TRACE_PACKET", "GIT_TRACE_BARE"}, trace2Vars...) {
		t.Setenv(k, "") // restored after the test
		os.Unsetenv(k)
	}
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	sh(t, dir, "init", "-q", repo)
	sh(t, repo, "remote", "add", "origin", "git@h:o/r.git")
	script := filepath.Join(dir, "fake-ssh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho '"+refusal+"' >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	// git runs the command through sh -c: the path goes in a variable, so a
	// TMPDIR holding a space or quote cannot split it.
	t.Setenv("BOPS_FAKE_SSH", script)
	t.Setenv("GIT_SSH_COMMAND", `"$BOPS_FAKE_SSH"`)
	l := &Lock{Git: Exec{Dir: repo}}
	plain, _ := l.Git.Run(ctx, Cmd{Args: []string{"ls-remote", "origin"}})
	want := Scrub(plain.Stderr)
	if !strings.HasPrefix(want, refusal+"\nfatal: Could not read from remote repository.") {
		t.Fatalf("untraced stderr is not the refusal, then git's line:\n%s", plain.Stderr)
	}

	for _, env := range [][]string{{"GIT_TRACE2"}, {"GIT_TRACE2_PERF"}, {"GIT_TRACE2", "GIT_TRACE2_BRIEF"}, {"GIT_TRACE2_PERF", "GIT_TRACE2_PERF_BRIEF"}, {"GIT_TRACE2_EVENT"}, {"GIT_TRACE2", "GIT_TRACE2_PERF", "GIT_TRACE2_EVENT"}} {
		t.Run("trace="+strings.Join(env, "+"), func(t *testing.T) {
			for _, k := range env {
				t.Setenv(k, "1")
			}
			out, _ := l.Git.Run(ctx, Cmd{Args: []string{"ls-remote", "origin"}})
			_, after, ok := strings.Cut(out.Stderr, refusal+"\n")
			between, _, ok2 := strings.Cut(after, "fatal: Could not read from remote repository.")
			if !ok || !ok2 || strings.TrimSpace(between) == "" {
				t.Fatalf("want git's trace of its error between the refusal and git's line:\n%s", out.Stderr)
			}
			if got := Scrub(out.Stderr); got != want {
				t.Errorf("Scrub kept trace2 lines:\n got %q\nwant %q", got, want)
			}
			_, _, err := l.Live(ctx, "x-1")
			var e *Error
			if CodeOf(err) != CodeForgeRefused || !errors.As(err, &e) || !e.forgeReason {
				t.Fatalf("code %q, want %q: %v", CodeOf(err), CodeForgeRefused, err)
			}
			for _, trace := range []string{"usage.c", `"event"`, "child_start", "atexit", "cmd_name"} {
				if strings.Contains(err.Error(), trace) {
					t.Errorf("error keeps trace2's %q: %v", trace, err)
				}
			}
		})
	}
}

// Scrub drops GIT_TRACE2's lines in each of its forms, as git 2.56 writes
// them, and the continuation lines of a traced error, which git prints again
// after its own line. A line only shaped like the brief form's error, with no
// git line repeating it, stays, as does a server's line that starts with a
// word the brief form opens with.
func TestScrubDropsTrace2Lines(t *testing.T) {
	const (
		git   = "fatal: Could not read from remote repository.\n\nPlease make sure you have the correct access rights\nand the repository exists."
		cont  = "\n\nPlease make sure you have the correct access rights\nand the repository exists.\n"
		brief = "version 2.56.1\nstart git ls-remote 'https://u:<REDACTED>@h/o/r.git'\ncmd_ancestry bash <- zsh <- launchd\n" +
			"worktree /tmp/repo\ncmd_name ls-remote (ls-remote)\ncmd_path /usr/bin/git\ncmd_mode fetch\nalias co -> checkout\n" +
			"def_param core.x=y\ndef_param scope:command core.x=SECRET\nchild_start[1] fake-ssh git@h 'git-upload-pack '\\''o/r.git'\\'''\n" +
			"child_exit[0] pid:65503 code:1 elapsed:0.003574\nchild_ready[2] pid:1 ready:ready elapsed:0.1\n" +
			"exec[0] git status\nexec_result[0] code:0\n"
		briefEnd = "exit elapsed:0.008109 code:128\natexit elapsed:0.008116 code:128\nsignal elapsed:0.1 code:15"
		event    = `{"event":"child_start","sid":"20261208T035244.551203Z-H6f1425ee-P0001001c","thread":"main","argv":["x"]}` + "\n"
		eventErr = `{"event":"error","sid":"20261208T035244.551203Z-H6f1425ee-P0001001c","thread":"main","msg":"Could not read from remote repository.\n\nPlease make sure you have the correct access rights\nand the repository exists."}` + "\n"
		refusal  = "ERROR: This repository was archived so it is read-only.\n"
	)
	for in, want := range map[string]string{
		// The normal target, timed.
		"22:52:44.432921 run-command.c:740                 child_start[1] fake-ssh git@h\n" + refusal +
			"22:52:44.476823 usage.c:73                        error Could not read from remote repository." + cont + git +
			"\n22:52:44.476847 usage.c:87                        exit elapsed:0.045063 code:128": refusal + git,
		// The perf target.
		"22:52:44.500834 run-command.c:740            | d0 | main                     | child_start  |     |  0.004688 |           |              | [ch1] class:transport/ssh argv:[x]\n" + refusal +
			"22:52:44.504519 usage.c:73                   | d0 | main                     | error        |     |           |           |              | Could not read from remote repository." + cont + git: refusal + git,
		// The perf target's brief form.
		"d0 | main                     | def_param    |     |           |           |              | core.x:SECRET\n" + refusal +
			"d0 | main                     | error        |     |           |           |              | Could not read from remote repository." + cont + git +
			"\nd0 | main                     | exit         |     |  0.007781 |           |              | code:128": refusal + git,
		// A control rune git prints as ? and trace2 does not.
		"error a\x7fb\nfatal: a?b": "fatal: a?b",
		// The normal target's brief form.
		brief + refusal + "error Could not read from remote repository." + cont + git + "\n" + briefEnd: refusal + git,
		// The event target.
		event + refusal + eventErr + git + "\n" + event: refusal + git,
		// After bops's text on its line.
		"exit status 128: " + event + git: "exit status 128: \n" + git,
		// A single-line message.
		"error unable to access 'https://h/o/r.git/': Could not connect to server\nfatal: unable to access 'https://h/o/r.git/': Could not connect to server": "fatal: unable to access 'https://h/o/r.git/': Could not connect to server",
		// Not git's trace: no git line repeats it, or a server's words.
		"error Could not read\nfatal: something else":           "error Could not read\nfatal: something else",
		"error a\nb\nfatal: a\nc":                               "error a\nb\nfatal: a\nc",
		"remote: start of maintenance\nversion control is down": "remote: start of maintenance\nversion control is down",
		`{"event":"x"}`: `{"event":"x"}`,
		// A server's line ends one candidate; a later event still counts.
		"error A\njunk\nerror A\nfatal: A": "error A\njunk\nfatal: A",
	} {
		if got := Scrub(in); got != want {
			t.Errorf("Scrub(%q)\n got %q\nwant %q", in, got, want)
		}
		if got := Scrub(in); strings.Contains(got, "SECRET") {
			t.Errorf("Scrub(%q) = %q keeps the secret", in, got)
		}
	}
}

// A server can write any number of bare "error " lines over ssh, each a
// candidate trace2 event that git's line does not confirm. Reading them stays
// linear: quadratic reading took minutes at this size, so a regression shows
// as this test running into go test's timeout.
func TestTrace2EchoIsLinear(t *testing.T) {
	var b strings.Builder
	for range 100000 {
		b.WriteString("error A\njunk\n")
	}
	b.WriteString("fatal: A\n")
	for range 100000 {
		b.WriteString("\n")
	}
	b.WriteString("end\n")
	stderr := b.String()
	if got := Scrub(stderr); strings.Count(got, "error A\njunk\n") != 100000 {
		t.Errorf("Scrub dropped a server's line: %d of 100000 kept", strings.Count(got, "error A\njunk\n"))
	}
	if named, _ := sshReasons(stderr); named {
		t.Error("sshReasons named a refusal")
	}
}

// Under GIT_TRACE2's brief and event forms the lines between a forge's ssh
// refusal and git's line are trace2's, so the refusal is read as untraced.
func TestSSHReasonsSkipsTrace2(t *testing.T) {
	const (
		refusal = "ERROR: This repository was archived so it is read-only.\n"
		git     = "fatal: Could not read from remote repository.\n\nPlease make sure you have the correct access rights\nand the repository exists.\n"
		cont    = "\n\nPlease make sure you have the correct access rights\nand the repository exists.\n"
	)
	for name, stderr := range map[string]string{
		"normal": refusal + "22:52:44.476823 usage.c:73                        error Could not read from remote repository." + cont + git,
		"perf":   refusal + "22:52:44.504519 usage.c:73                   | d0 | main                     | error        |     |           |           |              | Could not read from remote repository." + cont + git,
		"brief":  refusal + "error Could not read from remote repository." + cont + git,
		"event":  refusal + `{"event":"error","sid":"20261208T035244.551203Z-H6f1425ee-P0001001c","msg":"Could not read from remote repository.\n\nPlease make sure"}` + "\n" + git,
	} {
		if named, lasting := sshReasons(stderr); !named || !lasting {
			t.Errorf("%s: sshReasons = %v, %v, want true, true:\n%s", name, named, lasting, stderr)
		}
	}
	// A server's line after the refusal still makes it unread.
	if named, _ := sshReasons(refusal + "error Could not read from remote repository.\nfatal: something else\n"); named {
		t.Error("a line that does not trace git's next line was skipped")
	}
}
