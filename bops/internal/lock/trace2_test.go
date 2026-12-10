package lock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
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
	// Two messages' events in turn, each with git's line for it far ahead past
	// a run of blank lines, and lines a cut copy could start from.
	b.Reset()
	for range 50000 {
		b.WriteString("error A\njunk\nerror B\njunk\n")
	}
	for _, msg := range []string{"A", "B"} {
		b.WriteString("fatal: " + msg + "\n" + strings.Repeat("\n", 100000))
	}
	b.WriteString("fatal: " + strings.Repeat("c", 4000) + "\nerror " + strings.Repeat("c", 5000) + "\n")
	if got := Scrub(b.String()); strings.Count(got, "error A\njunk\nerror B\njunk\n") != 50000 {
		t.Errorf("Scrub dropped a server's line: %d of 50000 kept", strings.Count(got, "error A\njunk\nerror B\njunk\n"))
	}
	// Events whose first own line has a later one for the same message, which
	// each is tried against too, and lines that match git's continuation to
	// the end of a long run before one that does not.
	b.Reset()
	for range 50000 {
		b.WriteString("error A\njunk\nerror B\njunk\n")
	}
	for range 3 {
		b.WriteString("fatal: A\nend A\nfatal: B\nend B\n")
	}
	if got := Scrub(b.String()); strings.Count(got, "error A\njunk\nerror B\njunk\n") != 50000 {
		t.Errorf("Scrub dropped a server's line: %d of 50000 kept", strings.Count(got, "error A\njunk\nerror B\njunk\n"))
	}
	b.Reset()
	for range 100000 {
		b.WriteString("error A\n")
	}
	b.WriteString("junk\nfatal: A\n")
	for range 3 {
		b.WriteString("junk\nfatal: A\n")
	}
	for range 100000 {
		b.WriteString("error A\n")
	}
	b.WriteString("fatal: A\n")
	Scrub(b.String())
	// Short events before one long line of git's that each would trim again,
	// and before a continuation line long in replacement runes.
	b.Reset()
	for range 20000 {
		b.WriteString("error y\n")
	}
	b.WriteString("fatal: " + strings.Repeat(" ", 1<<20) + "z\n")
	Scrub(b.String())
	b.Reset()
	for range 20000 {
		b.WriteString("error A\nqq\n")
	}
	b.WriteString("fatal: A\nq" + strings.Repeat(string(utf8.RuneError), 300000) + "\n")
	Scrub(b.String())
}

// A server's lines, written to look like trace2's or git's, cannot crash the
// reading, hide git's own lines or ssh's, or make messages and Scrub read a
// traced copy differently; a git copy short of git's buffer is never taken
// for a cut one, and a traced error after git's progress line is dropped.
func TestTrace2EchoHoldsAgainstAServer(t *testing.T) {
	// A line of git's prefix whose rest a mask or trim empties.
	for _, s := range []string{
		"error x\nfatal:" + strings.Repeat(" ", 3600) + "?[m\n",
		"error x\nfatal:" + strings.Repeat("?[m", 1300) + "\n",
		"error x\nerror:" + strings.Repeat("?[m", 1365) + "\n",
	} {
		Scrub(s)
		messages(s)
	}
	// A whole copy of git's under its buffer: the server's line after the
	// trace is no cut tail.
	long := strings.Repeat("a", 3600)
	under := "error remote error: " + long + "\nERROR: This repository was archived so it is read-only.\nfatal: remote error: " + long + "\n"
	if got := Scrub(under); !strings.Contains(got, "ERROR: This repository was archived") {
		t.Error("Scrub dropped a server's line under git's cut")
	}
	// A bare event the server forged, then git's and ssh's own lines, then a
	// copy of git's cut at its buffer: git's and ssh's lines stay.
	p := "remote error: " + strings.Repeat("a", 4095-len("fatal: remote error: "))
	forged := "error " + p + "ZZZ\nerror: cannot lock ref 'refs/heads/x': is at abc but expected def\nPermission denied (publickey).\nfatal: " + p + "\n"
	var lock bool
	for _, l := range messages(forged) {
		lock = lock || strings.Contains(l.text, "cannot lock ref")
	}
	if got := Scrub(forged); !lock || !strings.Contains(got, "Permission denied") || !strings.Contains(got, "cannot lock ref") {
		t.Errorf("git's or ssh's line was dropped: messages has cannot lock ref %v, Scrub %q", lock, got)
	}
	// Text the classifier drops and Scrub keeps (git's ^[ form): both still
	// read git's cut copy as one.
	body := strings.Repeat("^[[1mxx", 1000)
	printed := gitPrints("fatal: ", "remote error: "+body)
	cut := "error remote error: " + body + "\n" + printed
	if got, want := Scrub(cut), Scrub(printed); got != want {
		t.Errorf("Scrub kept the traced copy:\n got %q\nwant %q", got, want)
	}
	if got, want := messages(cut), messages(printed); !slices.Equal(got, want) {
		t.Errorf("messages kept the traced copy:\n got %+v\nwant %+v", got, want)
	}
	// Git's progress line ends in a carriage return, so trace2's line starts
	// after it on the same line.
	untraced := "Receiving objects:  45% (1/2)\rfatal: early EOF\n"
	progress := "Receiving objects:  45% (1/2)\rerror early EOF\nfatal: early EOF\n"
	if got, want := Scrub(progress), Scrub(untraced); got != want {
		t.Errorf("Scrub kept the traced copy after progress:\n got %q\nwant %q", got, want)
	}
	if got, want := messages(progress), messages(untraced); !slices.Equal(got, want) {
		t.Errorf("messages kept the traced copy after progress:\n got %+v\nwant %+v", got, want)
	}
	// After progress, a traced message with a carriage return in it: the
	// event starts at the first return, so the server's text after the
	// message's own return is no line of git's. And the same with each line
	// ended by CRLF, which messages and Scrub read alike.
	msg := "remote error: x\rfatal: Authentication failed for 'https://h/'"
	for name, c := range map[string]struct{ traced, untraced string }{
		"return in the message": {
			"Receiving objects:  5%\rerror " + msg + "\n" + gitPrints("fatal: ", msg),
			"Receiving objects:  5%\r" + gitPrints("fatal: ", msg),
		},
		"CRLF": {
			"Receiving objects:  5%\rerror early EOF\r\nPlease make sure\r\nfatal: early EOF\r\nPlease make sure\r\n",
			"Receiving objects:  5%\rfatal: early EOF\r\nPlease make sure\r\n",
		},
	} {
		if got, want := Scrub(c.traced), Scrub(c.untraced); got != want {
			t.Errorf("%s: Scrub kept the traced copy:\n got %q\nwant %q", name, got, want)
		}
		if got, want := messages(c.traced), messages(c.untraced); !slices.Equal(got, want) {
			t.Errorf("%s: messages kept the traced copy:\n got %+v\nwant %+v", name, got, want)
		}
	}
	// Past a cut, git's and ssh's lines stay after a progress line too.
	behind := "error " + p + "ZZZ\nReceiving objects:  5%\rerror: cannot lock ref 'refs/heads/x': is at abc but expected def\nremote: x\rPermission denied (publickey).\nfatal: " + p + "\n"
	lock = false
	for _, l := range messages(behind) {
		lock = lock || strings.Contains(l.text, "cannot lock ref")
	}
	if got := Scrub(behind); !lock || !strings.Contains(got, "Permission denied") || !strings.Contains(got, "cannot lock ref") {
		t.Errorf("git's or ssh's line after progress was dropped: messages has cannot lock ref %v, Scrub %q", lock, got)
	}
	// Past a cut, only the piece that opens as git's stays: the traced
	// copy's text in the line's other pieces is dropped.
	pieces := "remote error: " + strings.Repeat("a", 5000) + "\nfatal: x\rERROR: This repository was archived so it is read-only.\nfatal: Could not read from remote repository."
	traced := "error " + pieces + "\n" + gitPrints("fatal: ", pieces)
	for _, l := range messages(traced) {
		if strings.Contains(l.text, "archived") {
			t.Errorf("messages read the traced copy's piece past the cut: %+v", l)
		}
	}
	if got := Scrub(traced); strings.Contains(got, "archived") || !strings.Contains(got, "fatal: x") {
		t.Errorf("Scrub kept the wrong pieces past the cut: %q", got)
	}
	// Past a cut, git's line whose quoted path a newline splits keeps the
	// rest of its path, as main reads it.
	split := "error " + p + "ZZZ\nerror: could not delete reference refs/x: Unable to create '/a\nb/packed-refs.lock': File exists.\nfatal: " + p + "\n"
	var exists bool
	for _, l := range messages(split) {
		exists = exists || l.own && strings.Contains(l.text, "file exists")
	}
	if got := Scrub(split); !exists || !strings.Contains(got, "b/packed-refs.lock': File exists.") {
		t.Errorf("the rest of git's split path past the cut was dropped: messages has it %v, Scrub %q", exists, got)
	}
	// Every escape git masks, and text that only messages (^[) or only Scrub
	// (a URL's user, a CSI ending in @) changes, even where git's cut falls
	// inside it: both read the traced copy as git wrote it, and drop it.
	urlPre := "unable to access 'https://"
	for name, msg := range map[string]string{
		"CSI ending in @":             "remote error: \x1b[1@x\nfatal: forged",
		"OSC":                         "remote error: \x1b]0;t\x07x\nfatal: forged",
		"charset escape":              "remote error: \x1b(Bx\nfatal: forged",
		"reset escape":                "remote error: \x1bcx\nfatal: forged",
		"CR before a newline":         "x\r\nERROR: This repository was archived so it is read-only.\r\nfatal: Could not read from remote repository.\r",
		"cut inside a fatal: line":    "remote error: x\nfatal: " + strings.Repeat("a", 5000) + "\nERROR: This repository was archived so it is read-only.",
		"cut at the first line's end": strings.Repeat("a", gitReportMax-len("fatal: ")) + "\nERROR: This repository was archived so it is read-only.\nzz",
		"cut inside ^[ text":          "remote error: " + strings.Repeat("a", gitReportMax-len("fatal: remote error: ")-4) + "^[[31mtail\nzz",
		"cut inside a URL's user":     urlPre + strings.Repeat("a", gitReportMax-len("fatal: ")-len(urlPre)) + "user@h/': x\nzz",
	} {
		printed := gitPrints("fatal: ", msg)
		if got, want := Scrub("error "+msg+"\n"+printed), Scrub(printed); got != want {
			t.Errorf("%s: Scrub kept the traced copy:\n got %q\nwant %q", name, got, want)
		}
		if got, want := messages("error "+msg+"\n"+printed), messages(printed); !slices.Equal(got, want) {
			t.Errorf("%s: messages kept the traced copy:\n got %+v\nwant %+v", name, got, want)
		}
	}
}

// gitPrints is what git's vreportf writes for a message: its prefix and the
// message in a 4096-byte buffer, cut at 4095 bytes, every control byte but tab
// and newline as ?, then a newline.
func gitPrints(prefix, msg string) string {
	b := []byte(prefix + msg)
	if len(b) > 4095 {
		b = b[:4095]
	}
	for i, c := range b {
		if (c < 0x20 || c == 0x7f) && c != '\t' && c != '\n' {
			b[i] = '?'
		}
	}
	return string(b) + "\n"
}

// GIT_TRACE2 traces a message as it is, and git prints it cut at its buffer
// and with control bytes as ?, so the two copies differ: a carriage return, a
// continuation line that opens like git's own, a message over 4 KB, and a
// terminal escape sequence. The traced copy is still dropped, whole, so the
// lines read, and Scrub's text, are those of the untraced stderr, and no line
// of the traced copy is read as the server's.
func TestTrace2EchoDropsATracedCopyThatDiffers(t *testing.T) {
	const (
		refusal = "ERROR: This repository was archived so it is read-only."
		hungUp  = "fatal: Could not read from remote repository."
	)
	long := strings.Repeat("a", 5000)
	for name, msg := range map[string]string{
		"carriage return":              "remote error: x\r" + refusal + "\r" + hungUp,
		"carriage return over https":   "unable to access 'https://h/o/r.git/': x\r" + refusal + "\r" + hungUp,
		"continuation opens as git's":  "remote error: x\nfatal: y\nerror: z\nw",
		"over 4 KB on one line":        "remote error: " + long,
		"over 4 KB, cut on line two":   "remote error: x\n" + long + "\nlast",
		"over 4 KB, cut at a line end": "remote error: " + strings.Repeat("a", 4095-len("fatal: remote error: ")-1) + "\n" + refusal + "\n" + hungUp,
		"over 4 KB, cut inside a rune": "remote error: x" + strings.Repeat("é", 3000), // 4073 bytes left, odd, so the cut splits an é
		"over 4 KB, then a refusal":    "remote error: " + long + "\n" + refusal + "\n" + hungUp,
		"escape sequence":              "remote error: \x1b[31mERROR\x1b[m: " + refusal[len("ERROR: "):],
	} {
		untraced := gitPrints("fatal: ", msg)
		for form, event := range map[string]string{
			"brief":  "error ",
			"normal": "07:35:09.809558 usage.c:73                        error ",
			"perf":   "07:35:09.809558 usage.c:73                   | d0 | main                     | error        |     |           |           |              | ",
		} {
			stderr := event + msg + "\n" + untraced
			if name == "over 4 KB, then a refusal" || name == "over 4 KB, cut at a line end" {
				// Past git's cut, a line shaped as git's own stays, as git's
				// (a real one there cannot be told apart); the rest goes.
				if got := Scrub(stderr); strings.Contains(got, refusal) {
					t.Errorf("%s, %s: Scrub kept the traced copy's refusal: %q", name, form, got)
				}
				var server []stderrLine
				for _, l := range messages(stderr) {
					if !l.own {
						server = append(server, l)
					}
				}
				if want := messages(untraced); !slices.Equal(server, want) {
					t.Errorf("%s, %s: messages read the traced copy as the server's:\n got %+v\nwant %+v", name, form, server, want)
				}
			} else {
				if got, want := Scrub(stderr), Scrub(untraced); got != want {
					t.Errorf("%s, %s: Scrub kept the traced copy:\n got %q\nwant %q", name, form, got, want)
				}
				if got, want := messages(stderr), messages(untraced); !slices.Equal(got, want) {
					t.Errorf("%s, %s: messages read the traced copy:\n got %+v\nwant %+v", name, form, got, want)
				}
			}
			if named, _ := sshReasons(stderr); named {
				t.Errorf("%s, %s: sshReasons read the traced copy's refusal", name, form)
			}
		}
	}
}

// trace2Events are the error event's openings in the normal target's brief and
// timed forms and the perf target's.
var trace2Events = map[string]string{
	"brief":  "error ",
	"normal": "07:35:09.809558 usage.c:73                        error ",
	"perf":   "07:35:09.809558 usage.c:73                   | d0 | main                     | error        |     |           |           |              | ",
}

// clip is v printed, with the middle of a long one cut out, so a failure over
// a 4 KB line stays readable.
func clip(v any) string {
	s := fmt.Sprintf("%+v", v)
	if str, ok := v.(string); ok {
		s = fmt.Sprintf("%q", str)
	}
	if len(s) > 400 {
		s = s[:150] + " ... " + s[len(s)-150:]
	}
	return s
}

// Git's warn_builtin traces a warning as an error event, "error redirecting
// to <url>", before it prints "warning: redirecting to <url>", so the event and
// every continuation line of a multi-line warning are a traced copy, dropped
// as one of an error is. A warning is still not git's own line (gitsOwn): the
// messages read of the untraced stderr are unchanged.
func TestTrace2EchoDropsATracedWarning(t *testing.T) {
	for name, msg := range map[string]string{
		"one line":           "redirecting to https://h/o/r.git/",
		"continuation lines": "redirecting to https://h/o/r.git/\n\n  the server asked\ntwice",
	} {
		untraced := gitPrints("warning: ", msg)
		for form, event := range trace2Events {
			stderr := event + msg + "\n" + untraced
			if got, want := Scrub(stderr), Scrub(untraced); got != want {
				t.Errorf("%s, %s: Scrub kept the traced copy:\n got %s\nwant %s", name, form, clip(got), clip(want))
			}
			if got, want := messages(stderr), messages(untraced); !slices.Equal(got, want) {
				t.Errorf("%s, %s: messages read the traced copy:\n got %s\nwant %s", name, form, clip(got), clip(want))
			}
		}
	}
	// A warning for another message does not confirm the event.
	for _, s := range []string{"error a\nwarning: b", "error a\nb\nwarning: a\nc"} {
		if got := Scrub(s); got != s {
			t.Errorf("Scrub(%q) = %q, want it kept", s, got)
		}
	}
}

// Git cuts its copy of a message at 4095 bytes wherever that falls, which
// trace2Echo reads as the cut when git's lines come to that many bytes: inside
// the leading whitespace of a continuation line or on a whitespace-only line,
// where git's last line is blank once cleaned, and inside the rune that opens
// a continuation line, which cleaned is nothing but replacement runes.
func TestTrace2EchoDropsACopyCutAtOddPositions(t *testing.T) {
	// The first line with git's prefix is 4093 bytes, then its newline, so the
	// cut takes one byte of the next line.
	head := "remote error: " + strings.Repeat("a", gitReportMax-2-len("fatal: remote error: "))
	for name, msg := range map[string]string{
		"cut in a continuation line's whitespace": head + "\n    indented\nlast",
		"cut on a whitespace-only line":           head + "\n      \nlast",
		"cut in the rune opening a line":          head + "\né and more\nlast",
		"cut in the rune opening a last line":     head + "\né",
	} {
		untraced := gitPrints("fatal: ", msg)
		for form, event := range trace2Events {
			stderr := event + msg + "\n" + untraced
			if got, want := Scrub(stderr), Scrub(untraced); got != want {
				t.Errorf("%s, %s: Scrub kept the traced copy:\n got %s\nwant %s", name, form, clip(got), clip(want))
			}
			if got, want := messages(stderr), messages(untraced); !slices.Equal(got, want) {
				t.Errorf("%s, %s: messages read the traced copy:\n got %s\nwant %s", name, form, clip(got), clip(want))
			}
		}
	}
}

// A continuation line can repeat the first line as git prints it (an ERR
// packet's text is a server's), so the first own line for the event is inside
// the traced copy. The copy is dropped whole, not its event line alone.
func TestTrace2EchoDropsACopyThatRepeatsItsFirstLine(t *testing.T) {
	for name, msg := range map[string]string{
		"repeated at once":     "remote error: x\nfatal: remote error: x\nzz",
		"repeated after one":   "remote error: x\nzz\nfatal: remote error: x\nyy",
		"repeated as error:":   "remote error: x\nerror: remote error: x\nzz",
		"repeated, no tail":    "remote error: x\nfatal: remote error: x",
		"repeated and a blank": "remote error: x\n\nfatal: remote error: x\n\nzz",
	} {
		untraced := gitPrints("fatal: ", msg)
		for form, event := range trace2Events {
			stderr := event + msg + "\n" + untraced
			if got, want := Scrub(stderr), Scrub(untraced); got != want {
				t.Errorf("%s, %s: Scrub kept the traced copy:\n got %s\nwant %s", name, form, clip(got), clip(want))
			}
			if got, want := messages(stderr), messages(untraced); !slices.Equal(got, want) {
				t.Errorf("%s, %s: messages read the traced copy:\n got %s\nwant %s", name, form, clip(got), clip(want))
			}
		}
	}
	// Git's line twice with its event once is not a copy repeating its line.
	if s := "error M\nfatal: M\nfatal: M"; Scrub(s) != "fatal: M\nfatal: M" {
		t.Errorf("Scrub(%q) = %q", s, Scrub(s))
	}
}

// A continuation line of a message can have the shape of the error event for
// that same message (an ERR packet's text is a server's), which is no other
// target's event: the copy is dropped whole, as the untraced stderr's lines
// read, also over 4 KB and when two targets each trace the message.
func TestTrace2EchoDropsACopyWhoseLineLooksLikeItsEvent(t *testing.T) {
	const refusal = "ERROR: This repository was archived so it is read-only."
	long := strings.Repeat("a", 5000)
	for name, msg := range map[string]string{
		"event-shaped line":         "remote error: A\nerror remote error: A\nremote: " + refusal,
		"event-shaped line, a tail": "remote error: A\nerror remote error: A\nremote: " + refusal + "\nzz",
		"over 4 KB":                 "remote error: A\n" + long + "\nerror remote error: A\nremote: " + refusal,
		// The cut falls inside the first continuation line: another target's
		// event still starts a copy, which git's cut piece of that line matches.
		"cut in the first continuation": "remote error: A\n" + long + "\rfatal: forged",
		"over 4 KB, a blank":            "remote error: A\n" + long + "\nerror remote error: A\n\nremote: " + refusal,
	} {
		untraced := gitPrints("fatal: ", msg)
		for form, event := range trace2Events {
			for target, stderr := range map[string]string{
				"one target":  event + msg + "\n" + untraced,
				"two targets": event + msg + "\n" + trace2Events["brief"] + msg + "\n" + untraced,
			} {
				if got, want := Scrub(stderr), Scrub(untraced); got != want {
					t.Errorf("%s, %s, %s: Scrub kept the traced copy:\n got %s\nwant %s", name, form, target, clip(got), clip(want))
				}
				if got, want := messages(stderr), messages(untraced); !slices.Equal(got, want) {
					t.Errorf("%s, %s, %s: messages read the traced copy:\n got %s\nwant %s", name, form, target, clip(got), clip(want))
				}
				if forgeRefused(stderr) != forgeRefused(untraced) {
					t.Errorf("%s, %s, %s: forgeRefused reads the traced copy's refusal", name, form, target)
				}
			}
		}
	}
}

// Past git's cut, a quoted path of git's that a newline splits keeps every
// line up to its closing quote, however many lines that is; opensPath reads
// only a piece of git's own text that opens a path it leaves open.
func TestTrace2EchoKeepsAPathSplitMoreThanOnce(t *testing.T) {
	p := "remote error: " + strings.Repeat("a", 4095-len("fatal: remote error: "))
	split := "error " + p + "ZZZ\nerror: could not delete reference refs/x: Unable to create '/a\nb\nc/packed-refs.lock': File exists.\nfatal: " + p + "\n"
	var exists bool
	for _, l := range messages(split) {
		exists = exists || l.own && strings.Contains(l.text, "file exists")
	}
	if got := Scrub(split); !exists || !strings.Contains(got, "'/a\nb\nc/packed-refs.lock': File exists.") {
		t.Errorf("the rest of a path split twice was dropped: messages has it %v, Scrub %q", exists, got)
	}
	for piece, want := range map[string]bool{
		"error: could not delete reference refs/x: Unable to create '/a": true,
		"x\rfatal: Unable to create '/a":                                 true,
		"fatal: remote error: Unable to create '/a":                      false, // a server's text
		"error: Unable to create '/a/b.lock': File exists.":              false, // the quote closes
		"error: Unable to create '/a it's":                               false, // a later quote that cannot close it
		"error: Unable to create /a":                                     false, // no quote
	} {
		if got := opensPath(piece); got != want {
			t.Errorf("opensPath(%q) = %v, want %v", piece, got, want)
		}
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

// The brief form's opening is read whatever follows git's version number, a
// blank line between its two lines, or text it is joined to; a version line
// with no start line, or a start line alone, is not an opening.
func TestBriefOnReadsTheOpening(t *testing.T) {
	for in, want := range map[string]bool{
		"version 2.56.1\nstart git ls-remote x\n":                              true,
		"version 2.39.5 (Apple Git-154)\nstart /usr/bin/git ls-remote x\n":     true,
		"version 2.56.1\r\n  \r\n\r\nstart git fetch\r\n":                      true,
		"out text\n version 2.56.1\nstart git ls-remote x\n":                   true,
		"out text version 2.56.1\nstart git ls-remote x\n":                     false,
		"remote: hi\nversion 2.56.1\nstart git x\n":                            true,
		"version 2.56.1\nd0 | main | version | | | | | 2.56.1\nstart git x\n":  true,
		"version 2.56.1\n{\"event\":\"version\",\"sid\":\"s\"}\nstart git x\n": true,
		// A start line of any shape (a wrapper's, scalar's), a tab after it, a
		// CRLF line end, and any number of lines before it.
		"version 2.56.1\nstart /opt/bin/mygit push\n":                       true,
		"version 2.56.1\nstart scalar clone\n":                              true,
		"version 2.56.1\nstart\tgit push\n":                                 true,
		"version 2.56.1\r\nstart git x\r\n":                                 true,
		"version 2.39.5-rc1 (x)  \nstart git x\n":                           true,
		"version 2.56.1\n":                                                  false,
		"version 2.56.1\nstart C:\\Program Files\\Git\\bin\\git.exe push\n": true,
		"version 2.56.1\nstart /usr/bin/Git push\n":                         true,
		"version 2.56.1\nstart ssh -o x host\n":                             true,
		"version 2.56.1\na\nb\nc\nd\ne\nf\ng\nh\nstart git x\n":             true,
		"version 2.56.1\ncmd_name x\n":                                      false,
		"start git maintenance\nversion 2.1\n":                              false,
		// Prose that happens to open as the two events is not the form.
		"remote: version 1.2 is required\nlots of text\nstart building\n": false,
		"version 2.0 of the policy\nstart git maintenance\n":              false,
		"git version 2.39.5 (Apple Git-154)\nstart over\n":                false,
		"fatal: unable to access: version 2.0\nstart the service first\n": false,
		"start git maintenance before pushing\n":                          false,
	} {
		if got := briefOn(in); got != want {
			t.Errorf("briefOn(%q) = %v, want %v", in, got, want)
		}
	}
	// With a vendor's version line the brief lines, and a secret one holds, go.
	in := "version 2.39.5 (Apple Git-154)\nstart git push\ndef_param scope:command http.x.password=SECRET\nfatal: boom\n"
	if got := Scrub(in); strings.Contains(got, "SECRET") || got != "fatal: boom\n" && got != "fatal: boom" {
		t.Errorf("Scrub(%q) = %q", in, got)
	}
	// A version line with any suffix goes with the rest once the form is on.
	for _, v := range []string{"version 2.39.5 [build x]", "version 2.39.5 (Apple Git-154)", "version 2.43.0.windows.1"} {
		if got := Scrub(v + "\nstart git push\nfatal: boom"); got != "fatal: boom" {
			t.Errorf("Scrub kept the version line %q: %q", v, got)
		}
	}
	for _, l := range messages("version 2.39.5 (Apple Git-154)\nstart /opt/mygit push\nfatal: boom\n") {
		if strings.Contains(l.text, "version") || strings.Contains(l.text, "start") {
			t.Errorf("messages kept a brief line: %q", l.text)
		}
	}
	// A def_param line holds config values, so it goes with no opening too.
	if got := Scrub("def_param scope:command http.x.token=SECRET\nfatal: boom"); got != "fatal: boom" {
		t.Errorf("Scrub kept a def_param line: %q", got)
	}
	// The perf form's lines go with no opening.
	perf := "d0 | main | def_param    |     |           |           |              | core.x:SECRET\nfatal: boom"
	if got := Scrub(perf); got != "fatal: boom" {
		t.Errorf("Scrub(%q) = %q", perf, got)
	}
}

// A server's line shaped like a GIT_TRACE2_BRIEF event survives Scrub and
// messages() when nothing in the same stderr shows the brief form is on, and
// is dropped when it is: the form opens with a version line and a start line.
func TestBriefShapedServerLineNeedsTheBriefForm(t *testing.T) {
	lines := []string{
		"start git maintenance before pushing",
		"worktree /srv/locked is read-only",
		"cmd_name is not allowed here",
		"alias x -> y is reserved",
		"exit elapsed:1 hours of quota used",
		"d0 | a | b |",
		"version 2.1 of the policy applies",
	}
	for _, line := range lines {
		stderr := "remote: " + line + "\n" + line + "\nfatal: Could not read from remote repository.\n"
		if got := Scrub(stderr); strings.Count(got, line) != 2 {
			t.Errorf("Scrub dropped %q with tracing off:\n%s", line, got)
		}
		n := 0
		for _, l := range messages(line + "\nfatal: x\n") {
			if strings.Contains(l.text, strings.ToLower(line)) {
				n++
			}
		}
		if n != 1 {
			t.Errorf("messages dropped %q with tracing off", line)
		}
	}
	const on = "version 2.56.1\nstart git ls-remote 'https://h/o/r.git'\n"
	for _, line := range lines[:5] { // the perf form's shape needs no such sign
		stderr := on + line + "\nfatal: Could not read from remote repository.\n"
		if got := Scrub(stderr); strings.Contains(got, line) || strings.Contains(got, "ls-remote") {
			t.Errorf("Scrub kept %q with the brief form on:\n%s", line, got)
		}
		for _, l := range messages(stderr) {
			if strings.Contains(l.text, strings.ToLower(line)) || strings.Contains(l.text, "ls-remote") {
				t.Errorf("messages kept %q with the brief form on", line)
			}
		}
	}
}
