// Package guard finds, in a shell command, raw bd claims (`bd update
// --claim`, `bd ready --claim` and `bd reclaim`), which ignore the bops claim
// lock, and what PROCESS §12 leaves to a person: real runs of `bops reap`
// and `bops gc` (`--dry-run=false`), which an agent only previews, and any
// argument commands.json marks agents "none" (`bops claim --force`). On a ledger
// whose lock is on, `bops guard` refuses each before the harness runs the
// command (SPEC.md §8).
//
// It reads the command the way a shell splits it into simple commands, well
// enough for what an agent types: quotes ($'...' and $"..." too), escapes,
// `;`, `&&`, `||`, `|`, subshells and { } groups, command substitution,
// arithmetic expansion, leading assignments and wrappers such as env (its
// -S string too), command, timeout, ionice, caffeinate and sudo (a bundle
// of short options ending in one that takes a value, `sudo -iu bob`,
// included), runners such as flock, script (and the shell it starts with
// no command, on stdin), watch, `mise exec` (after -- or -c) and find's
// -exec, -execdir, -ok and -okdir, the bodies of `function NAME` and
// `coproc NAME`, `sh -c` and eval. A redirect is an unquoted operator:
// a quoted word that looks like one (`sh -c '2>/dev/null bd reclaim'`) is a
// word. A heredoc or here-string body is data, except where a shell runs it:
// what a shell with no -c reads on stdin is read as a script, whether a
// heredoc or here-string gives it (`bash <<EOF`, `sh -s <<EOF`, `sudo -s
// <<EOF`), a group's redirect or pipe does (`{ sh; } <<EOF`, `cat <<EOF |
// (cd x && sh)`), or an earlier stage of a pipe writes it: a plain cat or
// tee copying its stdin, or echo or printf printing their arguments (`cat
// <<EOF | tee log | sh`, `echo ... | sh`). A command substitution in double
// quotes whose one command is such a cat, tee, echo or printf stands for its
// output, so `bash -c "$(cat <<'EOF' ... EOF)"` runs the body; and command
// substitutions in an unquoted heredoc body are read wherever it is.
//
// It does not expand variables, aliases or brace lists, except that it reads
// a command name a variable builds ($t 'bd reclaim' EXIT) with the value of
// an assignment in a script that has no branch, loop, pipe or group (t=trap;
// $t ...), and refuses one it does not know on a line with a bd or bops
// word; it reads $1.. in the string of an sh -c from the words after it. It
// does not run anything
// else, so it does not read sourced scripts, script files, a program that
// runs bops itself (the Clojure binding), the output of any other program or
// of a group or function (`(cat <<EOF) | sh`, `f | sh`), or an unquoted
// substitution's output, which the shell splits into words: each needs a
// shell, or the program, to run. Nor does it hand the stdin of a loop or of
// an if or case body to the commands in it (`while ...; do sh; done <<EOF`,
// `echo ... | while read l; do sh; done`), which needs a parser of compound
// commands (a descriptor redirect on one, `if true; then sh; fi <&3`, or on a
// function, is no more followed). Nor does it read a command name a variable
// builds with quotes in it (`t=b; $t'd' reclaim`), a script path a variable or
// a relative name builds (`p=/dev/fd/4; sh $p`, `cd /; sh dev/fd/4`), a
// positional parameter an assignment, a shift or a set -- changes (`sh -c 'x=$1;
// bd $x' _ reclaim`, `sh -c 'shift; bd $1' _ x reclaim`),
// the items `xargs` runs without -I, a process substitution
// (`bash <(echo bd reclaim)`), `$0`, `$*` or a `${1:-word}` default in an
// sh -c string, a stdin path built by a glob with a one-character prefix
// (`sh /*/stdin`), or a `cat` with a file operand before `-` in a pipe. A group's stdin goes to each command in it, though in a shell
// the first that reads it consumes it, and a shell reads a given stdin text
// once. printf prints each conversion's argument as it is (no width or
// number formatting; a precision cuts %s, %q quotes). Where bash's echo or
// printf and zsh's differ (escapes in echo without -e or -E, \c in a
// printf format), a shell after it reads each output as a script of its
// own. An array assignment's words (name=( ... )) are not a command. env
// -S's string is read as a shell script, so a ; | $( ) or backtick in it
// is read as shell syntax, though env only splits it into words (env -S
// 'echo a; bd reclaim' and env -iS 'echo' bd reclaim are refused, as env -S
// x bd reclaim is); its own escapes are not decoded (a ${VAR} in it is a
// command name a variable builds, refused where unknown), and a #
// inside its quotes is read as a comment. Wrapper and runner options are
// read by tables, so one the table does not list that takes a value (a BSD
// sudo -a type, mise --profile p exec) may hide the command after it; the
// tables hold sudo's long options, env's -a, --argv0 and BSD -P, nice
// --adjustment, mise --log-level and the valued options of chrt, doas and
// parallel. Besides the wrappers, setsid, chrt, taskset (after its mask or
// -c list), doas, unbuffer, chronic, eatmydata, gtimeout, sshpass and
// busybox (its applet is read as the command) are read, as are the launchers that run a
// plain command after their options: strace, ltrace, nsenter, unshare,
// setpriv, numactl, prlimit, systemd-run, firejail, bwrap (with its
// options that take two or three words) and chroot (after its new-root
// operand); ssh reads its options, then its host operand, and runs the
// words after it as a script, as the remote shell does (ssh h bd reclaim
// is refused, ssh h bd show is not). The -c script of su, runuser and sg is
// read (their user and group operands are skipped; runuser -u USER and sg
// GROUP read the command after them), and so is parallel (its command, as
// sh -c runs it, up to the first :::). script's -t and -F take a value in some variants and not in
// others, so script is read with each valued and not; watch's -x counts
// only before a bundle's first valued option (watch -s/tmp/x is not -x).
// mise exec with no -- reads as its command the first word with no @, so a
// tool with no @version before the command (mise exec node bd reclaim) is
// not read; with no command at all it starts a shell, which reads its
// stdin. Rarer launchers are not read (documented limits): valgrind, gdb,
// entr, docker, uv run, npx, mosh, kubectl exec, tmux and screen run what
// follows them unchecked, as does an ssh -o ProxyCommand, LocalCommand or
// RemoteCommand and the stdin of an ssh or su (ssh h <<EOF, echo ... | ssh h
// sh), and a bd line is not refused for the sake of one. A script string
// (sh -c, eval, env -S, a runner's -c) gets no stdin, so a shell it names does not read the outer heredoc. Runners nest
// at most maxDepth deep, as sh -c strings do. What a flock or mise exec
// runs and prints is read as a pipe's or a substitution's text (flock f
// echo 'bd reclaim' | sh), as is a function or coproc body's first pipe
// stage; what a runner's -c script prints, or any other runner (watch,
// script, find) runs and prints, is not.
// Inside arrays, $( ), ${ } and backticks the guard follows bash 5.x's
// reading, not bash 3.2's or zsh's; it also reads each line as it read it
// before it followed bash there, and refuses a hit in either reading (see
// inspect). A claim or real run spelled through any of these is not seen;
// the guard is a reminder for an agent that forgot, not a sandbox.
//
// Where bash 5.x reads a line otherwise than the guard first did, the guard
// follows bash (see budget.legacy): extglob is on only where a shopt -s
// extglob has run on an earlier line of the script, a bare [ in a $[ ] is
// counted, a \ newline after an escaped backslash does not join, a # after an
// array's ) is in its word, an array that holds a substitution does not end
// the command it starts, a \ newline in a here-document's delimiter joins it
// to the next line, and an even run of $ before ( in double quotes or a
// here-document's body opens nothing. A line one of these changes the
// reading of, and that the readings allow, is read once more as the guard read
// it before, so what it refused then it still refuses. Text bash fails on and
// then runs the lines after (an even $$( inside ${ } or $[ ], an escaped
// metacharacter among an array's words inside $( ), a 17th pending
// here-document) is refused as such, failing closed.
//
// An array assignment that holds text bash 5.x rejects among its words (a
// ; & | < > or ( , a << included) is refused, failing closed (arrayRejected):
// bash drops the array and runs the lines after the error as commands, and
// the guard reads those lines as bash does, but a refusal does not rest on
// that reading being exact. A hit among those lines is named as itself. Like
// every refusal here it is only as complete as the first reading: one whose
// budget ends, or that panics, before the array allows the line (see
// budget.left and Inspect).
//
// What the guard did not read before (env -S, bundled wrapper options,
// ionice and caffeinate, function and coproc NAME bodies, the runners) is
// read in a third and fourth reading of their own, as each of the first
// two reads the line, so it cannot hide what the first two refuse. A fifth
// (inline) reading reads an unquoted $( ), backtick text or $(( )) inside
// the word it is in, so a leading assignment that holds one stays the
// prefix of its command (see inspect), and a sixth reads it with the runners
// too; they too only add refusals.
//
// A bug in the guard fails open for the least it can: a panic while reading
// one simple command counts as no hit for that command only, and the
// commands after it are still read (Inspect).
package guard

import (
	"bytes"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/extremenelson/beads-ops/bops"
	"github.com/extremenelson/beads-ops/bops/internal/manifest"
)

// Hit is a raw claim, a real reap or gc, or a person-only argument (claim
// --force) the command would run.
type Hit struct {
	Matched string // bd update --claim | bd ready --claim | bd reclaim | bops reap --dry-run=false | bops gc --dry-run=false | bops claim --force (an agents "none" argument)
	Why     string // why it is refused, after the matched command
	Use     string // what to run instead
	Preview string // reap or gc: the preview-only command whose real run this is
	Arg     string // claim --force: the person-only argument (agents "none")
}

// FailClosed reports whether h is a refusal of a line the guard cannot read
// with certainty (one of the *Rejected hits), not a match of a command. Such
// a line may hide a person-only argument, so it is refused whatever
// lock.mode is.
func (h Hit) FailClosed() bool {
	switch h {
	case arrayRejected, dollarRejected, hereRejected, funsubRejected, delimRejected, openRejected, contRejected, fdRejected, nameRejected:
		return true
	}
	return false
}

const ignoresLock = "ignores the bops claim lock (it claims on this replica only)"

// No Use hands an agent a takeover (claim --force, a real reap or gc): each
// is a person's decision (PROCESS §12). The bops hits come from the
// manifest (commandsOf); for a real run, bops guard spells out the command
// to hand over (gen.RealRun), as the MCP refusal does.
var (
	updateClaim = Hit{"bd update --claim", ignoresLock, "bops claim <id>; a claim someone else holds, even a stale one, is a person's to take over", "", ""}
	readyClaim  = Hit{"bd ready --claim", ignoresLock, "bops next, then bops claim <id>", "", ""}
	reclaim     = Hit{"bd reclaim", ignoresLock, "bops stale or bops reap (a preview) to list idle claims, and leave releasing them to a person", "", ""}

	// arrayRejected is the refusal of an array assignment that holds text
	// bash 5.x rejects (see arrayError). It is found only where no command
	// of the line is a hit of its own, which is named instead.
	contRejected = Hit{"a line continuation inside a < or << redirect operator", "bash joins the lines before it reads the operator, so <\\ newline <<E is a here-string, not a here-document, and the guard cannot say where the here-document's body starts", "write the operator on one line", "", ""}

	openRejected = Hit{"a here-document opened in a $( ) that never closes", "bash warns of it and ends the substitution at a ) in the body, or takes the output as a command, so the guard cannot say what the line does", "close the here-document with its delimiter line inside the substitution", "", ""}

	delimRejected = Hit{"a $( inside a here-document's delimiter", "bash opens a substitution in it and fails on text it cannot parse as one, then runs the lines after the error, which the guard does not read with certainty", "quote the delimiter (<<'EOF') and put each command on its own line", "", ""}

	funsubRejected = Hit{"a bash 5.3 ${ command; } or ${| command; } substitution", "bash 5.3 runs the commands in it, and after a syntax error in them the lines after it, which the guard does not read with certainty; bash 5.2, bash 3.2 and zsh reject it", "use $(command) instead", "", ""}

	hereRejected = Hit{"more than 16 here-documents pending at once", "bash stops with an error at a 17th here-document before the first one's body, so the guard cannot say what the line does", "split the command across lines, with each here-document's body right after the line that opens it", "", ""}

	nameRejected = Hit{"a command name that a substitution or a variable builds, on a line that names bd or bops", "bash runs whatever the substitution prints or the variable holds, which the guard cannot read, so $(echo bd) reclaim or $t reclaim may be a raw claim", "write the command name out, and put the substitution or the variable in an argument or an assignment", "", ""}

	fdRejected = Hit{"a shell or . reading its script from a file descriptor other than stdin", "a script on a descriptor opened earlier (exec 3<<E, <&3, /dev/fd/3), or on a path the guard cannot tell from one (/dev/fd/$n, /dev/stdi?), is text the guard does not follow, so it cannot say what the shell runs", "pipe or redirect the script to the shell's stdin (a here-document or here-string), or run it from a file", "", ""}

	dollarRejected = Hit{"an even run of $ before ( inside ${ } or $[ ]", "bash reads a $( ) from it there and fails on text it cannot parse as one, and then runs the lines after the error as commands the guard cannot read with certainty", "write a single $ before the ( or quote the text, and put each command on its own line outside the expansion", "", ""}

	arrayRejected = Hit{"an array assignment name=( ... ) holding text bash rejects", "holds an unquoted << or other ; & | < > ( inside its parentheses, which bash rejects before it runs the lines after it as commands the guard cannot read with certainty", "quote that text (for example 'x;y' or \\<\\<) or move it out of the array, and put each command on its own line outside the parentheses", "", ""}
)

// Check returns the first raw claim, real reap or gc, or person-only
// argument in cmd, or false when it has none. It drops the guard bugs
// Inspect reports; bops guard calls InspectManifest.
func Check(cmd string) (Hit, bool) {
	r := Inspect(cmd)
	return r.Hit, r.Found
}

// Result is what Inspect found in a command: the first hit, if any, and
// the guard bugs it got past on the way.
type Result struct {
	Hit   Hit
	Found bool
	Bugs  []Bug
}

// Bug is a panic the guard recovered from: a bug in the guard, not in the
// command. Step is where: StepSplit (Command is the text it was splitting
// into simple commands), StepPipe (settling a simple command's stdin,
// handing a group's to the commands in it, and handing what a cat, tee,
// echo or printf writes to the next stage; Command is its words) or StepWords
// (reading a simple command's words). Command and Panic are cut to bugQuote
// runes. A call keeps its first maxBugs.
type Bug struct {
	Command string
	Step    string
	Panic   string
}

// The steps a Bug can come from; testHook is called at each.
const (
	StepSplit = "split"
	StepPipe  = "pipe"
	StepWords = "words"
)

// Inspect is Check, also returning the guard bugs it recovered from. A
// panic while reading one simple command counts as no hit for that command
// only, together with any script it runs that is read through it (an sh -c
// string, eval, or the heredoc or here-string a shell reads on stdin): the
// rest of the line is still read, so a bug cannot hide a later raw claim.
// Settling stdin is a step of its own (handing a group's stdin to its
// commands, and what a cat, tee, echo or printf writes to the next stage),
// so a panic reading cat does not lose the script `cat <<EOF | sh` feeds
// sh; a panic in that step loses it. A panic while splitting text into simple
// commands counts as no hit for that text (the whole line, or one script),
// since its commands are not known.
func Inspect(cmd string) Result {
	return inspect(cmd, bopsCommands())
}

// InspectManifest is Inspect, reading the bops rules from m (the manifest
// the caller already parsed) rather than the embedded one.
func InspectManifest(m *manifest.Manifest, cmd string) Result {
	return inspect(cmd, commandsOf(m))
}

// onlyPersonKey marks, in the commands InspectPersonOnly reads, that only a
// person-only argument is a hit. It is no command's name, so no real
// command can collide with it.
const onlyPersonKey = ""

// InspectPersonOnly is InspectManifest, except that a raw bd claim and a
// real reap or gc are no hit: only an argument the manifest marks agents
// "none" is. A line's first hit is the one Inspect returns, so where the
// claim lock is off (and those are allowed) a person-only argument after
// one would go unseen; this reads past them.
func InspectPersonOnly(m *manifest.Manifest, cmd string) Result {
	cmds := make(map[string]bopsCmd)
	for name, c := range commandsOf(m) {
		c.realRun = nil
		cmds[name] = c
	}
	cmds[onlyPersonKey] = bopsCmd{}
	return inspect(cmd, cmds)
}

// A command line is read up to six times, each reading with its own
// budget, at most six times hardFactor*total in all, and a hit in any is
// refused. The
// first reading follows bash 5.x inside arrays, $( ), ${ } and backticks:
// it reads the heredoc bodies pending on a line at a newline inside an
// array (a body is the heredoc's, and ) closes no body in an array), and
// again after the array, its owner reading the rest of the input; it reads
// no pending body at a newline inside a $( ), <( ), >( ), (( )), ${ } or
// $[ ] opened after the heredoc; an unquoted ; & | < > or ( among array
// words (<<, $$( and a nested name=( included; not $( <( or >(, nor in a
// ${ }; @( unless the line may turn extglob on; see arrayError) ends the
// array and its line, as bash drops both after the syntax error and runs
// the next line; << in a ${ } opens no heredoc; and backtick text is cut
// at its first unescaped backtick and read on its own (see ticksEnd).
// Where bash 5.x's reading is not settled
// (inside $( ), a closing line that goes on with ), EOF), ends a body in
// an array on some lines and not others), and where reading the text
// right exposes a gap the guard has elsewhere that the earlier reading
// happened to cover, the second reading (earlier) is the guard's reading
// before it followed bash there: every line of an array is array words,
// operators among them read as anywhere else (<< opens a heredoc whose
// body starts after the array), and a backtick opens or closes backtick
// text read in line. So whatever the earlier reading refused is still
// refused. The third reading (runners) is the first one that also reads
// what the guard did not read before it (see budget.runners): env -S,
// bundled wrapper options, ionice and caffeinate, function and coproc NAME
// bodies and the runners. It runs only when the first two find nothing, on a budget of
// its own, so nothing it skips or spends can hide what the first two
// refuse. The fourth reads them too, with the earlier reading's text, for
// a runner on a line only the earlier reading sees as a command (a=(`"`)
// flock l bd reclaim); it runs only when the first three find nothing.
// The third and fourth each run only when the reading they add runners to
// met something they read differently (see budget.differ): otherwise they
// would read the line as it did, and find nothing it did not. The fifth
// (inline) is the first reading, except that an unquoted $( ), backtick
// text or $(( )) outside an array is read inside the word it is in rather
// than ending the command there, so a leading assignment that holds one
// (BEADS_DIR=$(pwd)/.beads bd update x --claim) stays the prefix of its
// command. It runs only when the first four find nothing and a reading met
// such a substitution (see budget.glued); it only adds refusals, since the
// four before it read the line as they did before it. The sixth is the fifth
// with the third's runners (BEADS_DIR=$(pwd)/.beads flock l bd reclaim),
// and it runs wherever the fifth does, since a runner's script is one only
// a runner reads. A heredoc a substitution leaves pending is read at the
// newline where the word it is in goes on (X=$(cat <<E)/y bd reclaim); a
// case pattern's ) does not close it; a command name a substitution builds
// is refused where the guard cannot rule bd and bops out of it (see
// budget.nameErr).
//
// The guard has fixes that let it allow a line it refused before, where bash
// does not run the claim in it (extglob read from the script's state, a
// nested [ in $[ ], \\ newline after a $ run, a # after an array's ), the
// array a substitution split). A line where one of them made a difference
// (budget.fired) and that the readings above allow is read once more by all
// of them as the guard read it before the fixes (budget.legacy), so what it
// refused before it still refuses. A line that one of bops-y8yv's fixes that
// narrow a refusal changed is, if that does not refuse it, read once more
// without them (budget.prev).
func inspect(cmd string, cmds map[string]bopsCmd) Result {
	h, ok, bugs, fired := inspectAs(cmd, cmds, false, false)
	for _, mode := range [][2]bool{{true, false}, {false, true}} { // legacy, then prev
		if ok || !fired {
			break
		}
		var more []Bug
		h, ok, more, _ = inspectAs(cmd, cmds, mode[0], mode[1])
		for _, bug := range more {
			if len(bugs) < maxBugs && !slices.Contains(bugs, bug) {
				bugs = append(bugs, bug)
			}
		}
	}
	return Result{Hit: h, Found: ok, Bugs: bugs}
}

// inspectAs reads cmd in the readings above, as legacy or not; fired says
// whether one of them took a fix that made a difference.
func inspectAs(cmd string, cmds map[string]bopsCmd, legacy, prev bool) (h Hit, ok bool, bugs []Bug, fired bool) {
	total := max(minWork, workPerByte*len(cmd))
	extglob, shoptText := extglobFlag.MatchString(cmd), extglobShopt.MatchString(cmd)
	b := &budget{left: hardFactor * total, total: total, cmds: cmds, extglob: extglob, shoptText: shoptText, legacy: legacy, prev: prev, line: cmd}
	h, ok = check([]rune(cmd), 0, b)
	fired = b.fired
	differ := [2]bool{b.differ} // the first and second readings' differ: may the third and fourth read more?
	for _, next := range []budget{{earlier: true}, {runners: true}, {earlier: true, runners: true}, {inline: true}, {inline: true, runners: true}} {
		if ok {
			break
		}
		if next.inline && !b.glued { // no reading met an unquoted substitution
			continue
		}
		was := 0 // the reading next adds runners to
		if next.earlier {
			was = 1
		}
		if next.runners && !next.inline && !differ[was] { // it would read the line as that reading did
			continue
		}
		w := &next
		w.left, w.total, w.cmds = hardFactor*total, total, cmds
		w.extglob, w.shoptText, w.legacy, w.prev, w.line = extglob, shoptText, legacy, prev, cmd
		h, ok = check([]rune(cmd), 0, w)
		fired = fired || w.fired
		b.glued = b.glued || w.glued // a script only a runner reads may hold the substitution (flock l sh -c 'x=$(pwd) bd reclaim')
		b.nameErr = b.nameErr || w.nameErr
		if !next.runners && !next.inline {
			differ[was] = w.differ
		}
		for _, bug := range w.bugs { // a bug two readings hit is one bug
			if len(b.bugs) < maxBugs && !slices.Contains(b.bugs, bug) {
				b.bugs = append(b.bugs, bug)
			}
		}
	}
	if !ok && b.arrayErr { // fail closed: bash runs what follows the error, which is not read exactly
		h, ok = arrayRejected, true
	} else if !ok && b.dollarErr {
		h, ok = dollarRejected, true
	} else if !ok && b.hereErr {
		h, ok = hereRejected, true
	} else if !ok && b.funsubErr {
		h, ok = funsubRejected, true
	} else if !ok && b.delimErr {
		h, ok = delimRejected, true
	} else if !ok && b.openErr {
		h, ok = openRejected, true
	} else if !ok && b.contErr {
		h, ok = contRejected, true
	} else if !ok && b.nameErr {
		h, ok = nameRejected, true
	}
	return h, ok, b.bugs, fired
}

// Reading a command may cost workPerByte runes read per byte of input (at
// least minWork), its total: a heredoc body can be read both for its
// substitutions and as a shell's script, at every nesting level. Each
// nesting level below the first has its own share of it: the command line
// (level 0) and what it runs directly (level 1: its substitutions and the
// scripts its commands run) are always read in full, so reads beside each
// other cannot hide a later one, and level n >= 2, a substitution or a
// script read inside level n-1, may spend total>>n over the call, and splice
// as much again of substitution output into words, from an allowance of
// its own (see splice), so output cannot spend reading's share; what it
// spliced widens that share by as much (see enter). A nested
// read starts only while its level's share has room and the level is at
// most maxLevel deep (a script only when the share has room for all of its
// text); otherwise a
// substitution is skipped to its closing rune, its commands not kept, and a
// script is not read, and both are allowed. A substitution that runs out of
// share part-way still finishes its own text, without starting new nested
// reads at its level, so the level around it keeps its place: nested reads
// spending theirs cannot hide a later command at an outer level. hardFactor*total is a
// safety net past which the guard stops reading altogether and allows what
// it has not seen, a command cut off part-way included; the shares keep the
// reading under it. The guard runs before every shell call, so it must stay
// fast on any input.
const (
	workPerByte = 16
	minWork     = 1 << 16
	hardFactor  = 4
	maxLevel    = 20
)

// budget is one Inspect call's state: the work it has left, each nesting
// level's spending, the guard bugs it recovered from, and the bops rules it
// reads commands by.
type budget struct {
	left      int               // hard: past it nothing more is read
	total     int               // the work budget: level n >= 2 may spend total>>n (levels 0 and 1 only the hard limit)
	level     int               // the nesting level being read
	spent     []int             // work spent at each level
	output    []int             // substitution output spliced at each level (see splice)
	readStdin map[stdinKey]bool // the stdin texts a shell has read as its script
	bugs      []Bug
	cmds      map[string]bopsCmd // the bops rules, from the manifest
	// earlier marks the second and fourth readings (see inspect): arrays'
	// lines are array words, and backtick text is read in line, not cut.
	earlier bool
	// runners marks the third and fourth readings (see inspect), the first
	// and the second one's reading plus what the guard did not read before:
	// env -S (envSplit), a bundle of wrapper options ending in a valued one
	// (sudo -iu bob),
	// function and coproc NAME bodies, runnerWrappers and checkRunner's
	// runners. In what a pipe stage or substitution prints (output) it
	// reads only runnerWrappers and bundled options: a runner's output, or
	// a function or coproc body's first stage, is not read. Without it a
	// wrapper's bundled options take no value word (sudo -iu bd reclaim
	// runs bd), the word after coproc is its program and function is a
	// program, as the guard read them before.
	runners bool
	// differ is set when a reading without runners meets what the runners
	// reading reads differently (see reads, wrapperDiffers): until then the
	// two read alike, the same work spent, so inspect runs the runners
	// reading only when the reading it adds to set differ.
	differ bool
	// extglob is set when the line starts a shell with extglob on (see
	// extglobFlag): then @( among array words may be a pattern, not an error.
	extglob bool
	// shoptText is set when the line has the text of a shopt -s extglob (see
	// extglobShopt), and shopt while the script being read has run one (see
	// setsExtglob) at its top level, on an earlier line than the text being
	// read: bash parses a line before it runs it, so the line that sets it, a
	// subshell's, a comment's and a later line's do not count.
	shoptText, shopt bool
	// legacy marks a reading that leaves out the later fixes the guard has
	// that let it allow what it refused before (extglob read from the script's
	// state, a nested [ in $[ ], \\ newline after a $ run, a # after an
	// array's ), the array a substitution split). fired is set when a reading
	// without legacy took one and it made a difference: inspect then also
	// reads the line as legacy, so what the guard refused before is still
	// refused.
	legacy, fired bool
	// prev marks the reading the guard had before bops-y8yv's fixes that
	// narrow a refusal ({fd}>> and {fd}<<<, a subscript's newline, quotes and
	// brackets): inspect reads a line it allowed with one of them as prev too,
	// so what the guard refused before it still refuses (legacy leaves out
	// older fixes than these).
	prev bool
	// scans counts the scans open: the script's own is 1.
	scans int
	// inline marks the fifth and sixth readings (see inspect): an unquoted $( ),
	// backtick text or $(( )) outside an array is read inside its word.
	inline bool
	// glued is set when a reading without inline meets an unquoted $( ) or
	// backtick that the inline reading would read inside its word.
	glued bool
	// arrayErr is set when the first reading drops an array for text bash
	// 5.x rejects among its words (see arrayError): inspect then refuses the
	// line if no command in it is a hit of its own.
	arrayErr bool
	// dollarErr is set when the first reading meets an even run of $ before a
	// ( inside a ${ } or $[ ]: bash reads a $( ) from it there and runs what
	// follows the error it then hits, so inspect refuses the line, as for
	// arrayErr.
	dollarErr bool
	// funsubErr is set when the first reading meets a bash 5.3 ${ command; }
	// or ${| command; } (see funsub): inspect refuses the line as for
	// arrayErr.
	funsubErr bool
	// contErr is set when the first reading meets a \ newline inside a < or
	// << operator: inspect refuses the line as for arrayErr.
	contErr bool
	// openErr is set when the first reading meets a here-document opened in
	// a substitution whose body never closes: inspect refuses the line as
	// for arrayErr.
	openErr bool
	// delimErr is set when the first reading meets a $( in a here-document's
	// delimiter: inspect refuses the line as for arrayErr.
	delimErr bool
	// hereErr is set when the first reading meets more than maxHeredocs
	// here-documents pending at once, which bash does not run (see
	// maxHeredocs): inspect refuses the line.
	hereErr bool
	// arith is set just before the inline reading's scan reads the text of
	// an unquoted $(( )), and cleared by that scan, which starts inside the
	// arithmetic.
	arith bool
	// nameErr is set when the inline reading meets a command name a
	// substitution builds (x=$(pwd) $(echo bd) reclaim) that it cannot rule
	// out as bd or bops: its output names one, or is not known and the
	// line has a bd or bops word. inspect then refuses the line, as for
	// arrayErr.
	nameErr bool
	line    string // the command line being inspected (see nameErr)
	// lineBops is whether line has a bd or bops word (0 unknown, 1 yes, 2
	// no), and textAt, textLen and textBops the same for the script text
	// last asked about (see hasBops).
	lineBops int8
	lineCd   int8 // the same for a cd, pushd or chdir word (see hasCd)
	textAt   *rune
	textLen  int
	textBops bool
	// carry is the heredocs a scan left pending as it returned, to read
	// their bodies where the word the substitution is in goes on.
	carry []heredoc
	// pending is set as each scan returns: whether a heredoc it opened was
	// still waiting for its body. In the inline reading a substitution that
	// leaves one is read again as the first reading reads it.
	pending bool
	// reread counts the substitutions being read again that way: while it
	// is above 0 nothing is read inside its word, backtick text included,
	// so each substitution is read at most twice.
	reread int
	// fdIn is set while the command being read has a descriptor it does not
	// follow for its stdin (sh <&3, sh </dev/fd/3, a group redirected so, a
	// stage after cat <&3, or what follows an exec <&3); fdScript while the
	// commands read have it unless they have a stdin of their own (see
	// stdinDescriptor).
	fdIn, fdScript bool
	// vars is what the straight-line assignments of the script being read
	// (t=trap) set, to read a command name a variable builds ($t 'bd
	// reclaim'); a name with no entry is unknown (see expandName).
	vars map[string]string
}

// bugQuote caps how much of a command, or of a panic's text, a Bug quotes,
// and maxBugs how many Bugs one call keeps (a bug may hit every command of
// a long line).
const (
	bugQuote = 120
	maxBugs  = 8
)

// recovered records a recovered panic, v, at step while reading what.
func (b *budget) recovered(v any, what, step string) {
	if len(b.bugs) >= maxBugs {
		return
	}
	b.bugs = append(b.bugs, Bug{Command: cut(what), Step: step, Panic: cut(fmt.Sprint(v))})
}

// cut cuts s to bugQuote runes.
func cut(s string) string {
	if r := []rune(s); len(r) > bugQuote {
		return string(r[:bugQuote]) + "..."
	}
	return s
}

// testHook, when set (by a test), is called at the start of each step (see
// Bug) with its text or space-joined words, so a test can make one panic.
var testHook func(at, text string)

// spend takes n units at the current level, and reports whether any were
// left under the hard limit.
func (b *budget) spend(n int) bool {
	b.left -= n
	if b.level < len(b.spent) {
		b.spent[b.level] += n
	}
	return b.left >= 0
}

// enter starts a nested read one level down, of n runes when it knows
// them (a script), when that level's share has room: it reports whether it
// did. Each enter that did is paired with a leave.
func (b *budget) enter(n int) bool {
	l := b.level + 1
	if l > maxLevel {
		return false
	}
	for len(b.spent) <= l {
		b.spent = append(b.spent, 0)
	}
	// The output spliced at this level is paid for once already, from its
	// own allowance, and a script built from it reads that text again: it
	// widens the share by as much, so output never hides the script it
	// builds, and the level still reads at most twice its share.
	room := b.total >> l
	if l < len(b.output) && !b.earlier { // the earlier reading charges output to the share
		room += b.output[l]
	}
	if l >= 2 && (b.spent[l] >= room || b.spent[l]+n > room) {
		return false
	}
	b.level = l
	b.spend(1)
	return true
}

// splice charges n runes of a substitution's known output, about to be
// put in a word, to the output allowance of the level the substitution was
// read at (one below the current one), and reports whether it had room
// (level 1 has none to run out of). Level n >= 2's allowance is total>>n,
// apart from its reading share: output spliced in, which can be several
// times the text that printed it, must not spend the share a later
// command at that level is read with.
// Output past it is left out of the word, as unknown output is: nested
// printfs can each multiply their text, so the output, not only the text
// read, must be paid for, or a short line would take exponential time.
func (b *budget) splice(n int) bool {
	l := b.level + 1
	if l > maxLevel {
		return false
	}
	if b.earlier { // as the guard did before: output spends the level's share
		for len(b.spent) <= l {
			b.spent = append(b.spent, 0)
		}
		if l >= 2 && b.spent[l]+n > b.total>>l {
			return false
		}
		b.spent[l] += n
		b.left -= n
		return true
	}
	for len(b.output) <= l {
		b.output = append(b.output, 0)
	}
	if l >= 2 && b.output[l]+n > b.total>>l {
		return false
	}
	b.output[l] += n
	b.left -= n
	return true
}

// leave ends the nested read enter started.
func (b *budget) leave() {
	b.level--
}

// funsub reports whether the { at r[i], after a $ that opens it, starts a bash
// 5.3 ${ command; } or ${| command; } substitution, which runs commands
// where bash 5.2 reads a parameter: a blank or a | follows it. The guard
// reads a ${ } as text, so what bash does after a syntax error in one is not
// read: the line is refused if it holds one (see budget.funsubErr). A
// reading that is not the first does not look.
func funsub(r []rune, i int, b *budget) bool {
	if b.earlier || b.legacy {
		return false
	}
	j := skipJoin(r, i+1) // bash drops a \ newline before it reads the blank
	return j < len(r) && strings.ContainsRune(" \t\n|", r[j])
}

// skipJoin returns the index of the first rune at or after j that is not
// the start of a \ newline pair, which bash removes before it reads on.
func skipJoin(r []rune, j int) int {
	for j+1 < len(r) && r[j] == '\\' && r[j+1] == '\n' {
		j += 2
	}
	return j
}

// skipBack returns the index of the last rune at or before k that does not
// end a \ newline pair.
func skipBack(r []rune, k int) int {
	for k >= 2 && r[k] == '\n' && r[k-1] == '\\' {
		k -= 2
	}
	return k
}

// wordEnds are the runes that end a word where they are unquoted.
const wordEnds = " \t\n;&|()<>"

// maxHeredocs is how many here-documents bash 5.x lets wait for their
// bodies at once.
const maxHeredocs = 16

// maxDepth bounds `sh -c` nesting.
const maxDepth = 4

// check reads cmd's simple commands in order and returns the first hit.
// A panic is recovered where it happens (see Inspect).
func check(cmd []rune, depth int, b *budget) (Hit, bool) {
	// What a script's assignments set, and an exec <&3 that moves its stdin,
	// belong to it alone.
	savedVars, savedScript := b.vars, b.fdScript
	b.vars = nil
	defer func() { b.vars, b.fdScript = savedVars, savedScript }()
	straight := 0 // whether the script has no branch or loop to make an assignment conditional: 0 not asked, 1 yes, 2 no
	// isStraight is asked once, and only by an assignment.
	isStraight := func() bool {
		if straight == 0 {
			straight = 2
			if !nonStraight.MatchString(string(cmd)) {
				straight = 1
			}
		}
		return straight == 1
	}
	for _, c := range splitCommands(cmd, b) {
		if h, ok := checkCmd(c, depth, b); ok {
			return h, true
		}
		if !b.legacy {
			b.learn(c, isStraight)
		}
	}
	return Hit{}, false
}

// script reads text, a script the current command runs (an sh -c string,
// eval's words, or what a shell reads on stdin), one nesting level down;
// when that level's share has no room for it, it is not read (see budget).
func script(text []rune, depth int, b *budget) (Hit, bool) {
	if !b.enter(len(text)) {
		return Hit{}, false
	}
	defer b.leave()
	return check(text, depth, b)
}

// splitCommands is simpleCommands, with a panic recovered as none.
func splitCommands(cmd []rune, b *budget) (cmds []*simpleCmd) {
	defer func() {
		if v := recover(); v != nil {
			b.recovered(v, string(cmd), StepSplit)
			cmds = nil
		}
	}()
	if testHook != nil {
		testHook(StepSplit, string(cmd))
	}
	return simpleCommands(cmd, b)
}

// checkCmd reads one simple command: it settles its stdin, then reads its
// words, each step with a panic recovered as no hit.
func checkCmd(c *simpleCmd, depth int, b *budget) (h Hit, found bool) {
	saved := b.level
	b.level = c.level
	defer func() { b.level = saved }()
	pipeStdin(c, b)
	savedFd := b.fdIn
	b.fdIn = c.fd || (b.fdScript && c.stdin == nil && !c.ownIn && !c.piped)
	defer func() { b.fdIn = savedFd }()
	if b.fdIn && bareExec(c) { // exec <&3: the stdin of every command after it
		b.fdScript = true
	}
	defer func() {
		if v := recover(); v != nil {
			b.recovered(v, strings.Join(c.words, " "), StepWords)
			h, found = Hit{}, false
		}
	}()
	if testHook != nil {
		testHook(StepWords, strings.Join(c.words, " "))
	}
	if h, ok := checkWords(c.words, c.redir, c.stdin, c.alt, depth, b); ok || c.altWords == nil {
		return h, ok
	}
	return checkWords(c.altWords, c.redir, c.stdin, c.alt, depth, b)
}

// pipeStdin settles c's stdin, hands a group's on to the commands in it,
// and hands what c writes, when the guard knows it, to the next stage. A
// panic stops it where it was: the next stage may not get c's output.
func pipeStdin(c *simpleCmd, b *budget) {
	defer func() {
		if v := recover(); v != nil {
			b.recovered(v, strings.Join(c.words, " "), StepPipe)
		}
	}()
	if testHook != nil {
		testHook(StepPipe, strings.Join(c.words, " "))
	}
	heredocIn, heredocAt := c.stdin != nil, c.stdinAt
	// The last redirect of fd 0 wins: a here-string, or a file (nil), after
	// the heredoc.
	if text, at, ok := stdinRedirect(c.words, c.redir); ok && (c.stdin == nil || at >= c.stdinAt) {
		c.stdin = text
		c.alt = nil
		// bash <<<"$(echo 'x\c')": bash's words are bash's here-string.
		if c.altWords != nil {
			if atext, _, aok := stdinRedirect(c.altWords, c.redir); aok && !slices.Equal(atext, text) {
				c.alt = atext
			}
		}
	}
	// A descriptor it does not follow is the stdin of a command a redirect
	// (<&3, </dev/fd/3) says so for, of the commands in a group so
	// redirected (inheritFd below), and of the stage after a command that has it.
	if !b.legacy {
		desc, own, at := stdinDescriptor(c.words, c.redir, b)
		if desc && heredocIn && at < heredocAt {
			desc = false // the heredoc is the later redirect
		}
		c.fdIn, c.ownIn = desc, own || heredocIn
		c.fd = c.fdIn || c.pipeFd || (c.inheritFd && !c.ownIn)
		if c.fd && c.next != nil {
			c.next.pipeFd = true
		}
	}
	// `{ sh; } <<EOF`, `cat <<EOF | (cd x && sh)`: a group's stdin is that of
	// each command in it that no pipe feeds and that has none of its own; a
	// redirect of its own still wins (stdinAt -1). The group comes before
	// its commands in the list, so they see it.
	for _, m := range c.members {
		if !m.piped && m.stdin == nil {
			m.stdin, m.alt, m.stdinAt = c.stdin, c.alt, -1
			m.inheritFd = c.fd
		}
	}
	// `cat <<EOF | sh`, `echo ... | sh`: what c writes is the next stage's
	// stdin. The next stage comes later in the list, so it sees it.
	if n := c.next; n != nil && n.stdin == nil {
		out, alt, ok := output(c, c.stdin, c.alt, b.runners, &b.differ, b)
		if c.altWords != nil { // echo "$(echo 'x\c')": bash's words write bash's output
			a := *c
			a.words = c.altWords
			if aout, aalt, aok := output(&a, c.stdin, c.alt, b.runners, &b.differ, b); aok {
				if aalt != nil { // bash's echo of bash's words
					aout = aalt
				}
				switch {
				case !ok:
					out, ok = aout, true
				case !slices.Equal(out, aout): // bash's text, not bash's echo of zsh's words
					alt = aout
				}
			}
		}
		if ok {
			n.stdin, n.alt = out, alt
		}
	}
}

// stdinRedirect reads the last redirect of fd 0 in w (heredocs are not in
// w; op says which words are redirects): a here-string's text, or nil for
// a file; at is its word's index.
func stdinRedirect(w []string, op []bool) (text []rune, at int, ok bool) {
	for j := 0; j < len(w); j++ {
		if !op[j] {
			continue
		}
		t := strings.TrimLeft(w[j], "0123456789")
		fd := w[j][:len(w[j])-len(t)]
		target := redirectNeedsTarget(w[j])
		if fd == "" || fd == "0" {
			switch s, here := strings.CutPrefix(t, "<<<"); {
			case here:
				if target {
					s = ""
					if j+1 < len(w) {
						s = w[j+1]
					}
				}
				text, at, ok = append([]rune{}, []rune(s)...), j, true
			case strings.HasPrefix(t, "<") && !strings.HasPrefix(t, "<&"):
				text, at, ok = nil, j, true // < file
			}
		}
		if target {
			j++
		}
	}
	return text, at, ok
}

// operands drops the redirects, and their targets, from w.
func operands(w []string, op []bool) []string {
	var out []string
	for j := 0; j < len(w); j++ {
		switch {
		case !op[j]:
			out = append(out, w[j])
		case redirectNeedsTarget(w[j]):
			j++
		}
	}
	return out
}

// stdoutRedirected reports a redirect of fd 1 in w: the command's output
// goes to a file (or another fd), not down the pipe.
func stdoutRedirected(w []string, op []bool) bool {
	for j, a := range w {
		if !op[j] {
			continue
		}
		t := strings.TrimLeft(a, "0123456789")
		fd := a[:len(a)-len(t)]
		if !strings.HasPrefix(t, "&>") && !(strings.HasPrefix(t, ">") && (fd == "" || fd == "1")) {
			continue
		}
		target := strings.TrimLeft(t, "&>|")
		if target == "" && j+1 < len(w) {
			target = w[j+1]
		}
		if (strings.HasPrefix(t, ">&") && target == "1") || target == "/dev/stdout" {
			continue // >&1, >/dev/stdout: still down the pipe
		}
		return true
	}
	return false
}

// output is what c writes to its stdout when the guard knows it: stdin
// (and alt), which a plain cat or tee copies, or what echo or printf
// prints, after any wrappers (command, env, nohup, ...). Where bash's echo
// or printf and zsh's print different text, out is zsh's and alt bash's;
// alt is nil otherwise. It is false for any other command, when c's
// output goes to a file, and for printf output far longer than its words
// (printfLimit). current reads wrappers as the runners reading does (see
// wrapperOpts); without it they are read as the guard read them before,
// and *differ is set at a wrapper the runners reading reads differently.
// The NUL and zero-precision fixes of echo and printf (see noNUL, and
// zeroPrecision) are left out in a legacy reading b, and set b.fired where
// they change the output, so a line the guard refused before is still
// refused. b is nil outside a reading: the fixes are on.
func output(c *simpleCmd, stdin, alt []rune, current bool, differ *bool, b *budget) (out, outAlt []rune, ok bool) {
	w, op := c.words, c.redir
	i := 0
	skip := func() { // redirects, assignments and keywords (then echo, ! echo)
		for i < len(w) {
			// coproc NAME { echo ...; and function NAME { echo ...; as checkWords reads them
			if (w[i] == "coproc" && i+2 < len(w) && compoundStarts[w[i+2]]) || (w[i] == "function" && i+2 < len(w)) {
				if !current {
					*differ = true
				} else {
					i += 2
					continue
				}
			}
			if !(op[i] || isAssignment(w[i]) || keywords[w[i]]) {
				return
			}
			if op[i] && redirectNeedsTarget(w[i]) {
				i++
			}
			i++
		}
	}
	skip()
	for i < len(w) { // wrappers, and runners that name a command, run the rest as the command
		prog := path.Base(w[i])
		if !current && !*differ && prog != "xargs" && wrapperDiffers(w, i) {
			*differ = true
		}
		if _, ok := runnerValued[prog]; ok && (prog == "flock" || prog == "mise") {
			if !current {
				*differ = true
				break
			}
			j, ok := runnerCommand(w, op, i)
			if !ok {
				return nil, nil, false
			}
			i = j
			skip()
			continue
		}
		if _, ok := wrapperOpts(prog, current); !ok || prog == "xargs" {
			break
		}
		if prog == "command" && i+1 < len(w) && (w[i+1] == "-v" || w[i+1] == "-V") {
			return nil, nil, false
		}
		i = skipWrapper(w, i, current)
		skip() // command 2>/dev/null echo
	}
	if i >= len(w) || stdoutRedirected(w, op) {
		return nil, nil, false
	}
	args := operands(w[i+1:], op[i+1:])
	switch path.Base(w[i]) {
	case "cat":
		return stdin, alt, stdin != nil && plainCat(args)
	case "tee":
		return stdin, alt, stdin != nil && plainTee(args)
	case "echo":
		out, alt := echoOutput(args)
		if b != nil && b.legacy {
			return out, alt, true
		}
		nout, nalt := noNUL(out), noNUL(alt)
		if b != nil && (len(nout) != len(out) || len(nalt) != len(alt)) {
			b.fired = true
		}
		return nout, nalt, true
	case "printf":
		limit := printfLimit
		for j := i + 1; j < len(w); j++ { // its arguments: own text 4 times, spliced text once
			if op[j] {
				if redirectNeedsTarget(w[j]) {
					j++
				}
				continue
			}
			sp := 0
			if j < len(c.spliced) {
				sp = c.spliced[j]
			}
			limit += 4*(len(w[j])-sp) + sp
		}
		legacy := b != nil && b.legacy
		out, bash, ok := printfModel(args, limit, legacy)
		if b != nil && !legacy {
			if lout, lbash, lok := printfModel(args, limit, true); ok != lok || !slices.Equal(out, lout) || !slices.Equal(bash, lbash) {
				b.fired = true
			}
		}
		return out, bash, ok
	}
	return nil, nil, false
}

// printfModel is printf's output for args, zsh's as out and bash's as bash
// when its \c in the format makes them differ (nil otherwise). Without
// legacy, NUL bytes are dropped and a zero under a zero precision prints no
// digits, as bash does (see noNUL and zeroPrecision).
func printfModel(args []string, limit int, legacy bool) (out, bash []rune, ok bool) {
	out, ok, formatC := printfOutput(args, limit, false, legacy)
	if ok && formatC { // zsh's printf ends at \c in the format, bash's prints it
		if bash, bok, _ := printfOutput(args, limit, true, legacy); bok {
			if !legacy {
				out, bash = noNUL(out), noNUL(bash)
			}
			return out, bash, true
		}
	}
	if !legacy {
		out = noNUL(out)
	}
	return out, nil, ok
}

// runnerCommand is the index in w of the command that the flock or mise
// exec at w[i] runs, for output: flock's words after its lock file, mise
// exec's after --. It is false when the runner runs a -c script, or mise
// exec's command is not told by a --, which output does not read.
func runnerCommand(w []string, op []bool, i int) (int, bool) {
	prog := path.Base(w[i])
	valued := runnerValued[prog]
	j, sawFile := i+1, false
	if prog == "mise" { // mise [global options] exec|x ...
		for j < len(w) && (op[j] || strings.HasPrefix(w[j], "-")) {
			if _, _, next := readOpt(w[j], valued); next && !op[j] || op[j] && redirectNeedsTarget(w[j]) {
				j++
			}
			j++
		}
		if j >= len(w) || (w[j] != "exec" && w[j] != "x") {
			return 0, false
		}
		j++
		sawFile = true // no lock file
	}
	for ; j < len(w); j++ {
		a := w[j]
		switch {
		case op[j]:
			if redirectNeedsTarget(a) {
				j++
			}
		case a == "--":
			if !sawFile {
				j++
			}
			return j + 1, j+1 < len(w)
		case !strings.HasPrefix(a, "-") || a == "-":
			if prog == "mise" { // a tool@version
				continue
			}
			if sawFile {
				return j, true
			}
			sawFile = true
		default:
			name, _, next := readOpt(a, valued)
			if name == "-c" || name == "--command" {
				return 0, false
			}
			if next {
				if j = valueAt(w, op, j); j >= len(w) {
					return 0, false
				}
			}
		}
	}
	return 0, false
}

// skipWrapper returns the index of the word after wrapper w[i]'s options,
// their values, env's assignments and timeout's duration: the command it
// runs. With bundled (the runners reading), a bundle of short options
// ending in a valued one takes the next word as its value too (sudo -iu
// bob); without it, as the guard read it before, only a valued option
// alone does.
func skipWrapper(w []string, i int, bundled bool) int {
	valued, _ := wrapperOpts(path.Base(w[i]), bundled)
	return skipWrapperWith(w, i, bundled, valued)
}

// skipWrapperWith is skipWrapper with the valued options given.
func skipWrapperWith(w []string, i int, bundled bool, valued map[string]bool) int {
	prog := path.Base(w[i])
	for i++; i < len(w) && (strings.HasPrefix(w[i], "-") || (prog == "env" && isAssignment(w[i]))); i++ {
		if w[i] == "--" {
			if !bundled { // the earlier readings take the word after -- as the command
				return i + 1
			}
			i++ // the runners reading skips what comes between -- and the command too (taskset -- 0x1 cmd)
			break
		}
		takes := valued[w[i]]
		if bundled {
			_, _, takes = readOpt(w[i], valued)
		}
		n := 0
		if takes {
			n = 1
		}
		if bundled { // bwrap --bind SRC DEST
			n = max(n, wrapperArity[prog][w[i]])
		}
		i = min(i+n, len(w)-1) // its values, when it has them
	}
	if positional[prog] && i < len(w) { // its duration, priority or mask
		i++
	}
	return i
}

// printfLimit, plus 4 bytes per byte of its arguments' own text and 1 per
// byte substitutions put in them (so nested printfs add, not multiply), is the most printf
// output the guard builds: a format reused for many arguments could
// otherwise grow without bound.
const printfLimit = 256

// plainCat reports cat arguments with no file operand and no option but -u,
// so cat copies its stdin unchanged.
func plainCat(args []string) bool {
	ended := false // after --, every word is a file operand
	for _, a := range args {
		switch {
		case a == "--" && !ended:
			ended = true
		case a != "-" && (a != "-u" || ended): // a file, or an option that edits
			return false
		}
	}
	return true
}

// plainTee reports tee arguments with no option but -a, -i, -p and their
// long forms: tee copies its stdin to its stdout as well as to its files.
func plainTee(args []string) bool {
	for _, a := range args {
		switch {
		case a == "--":
			return true
		case a == "--append", a == "--ignore-interrupts", a == "--output-error", strings.HasPrefix(a, "--output-error="):
		case len(a) > 1 && a[0] == '-':
			if strings.Trim(a[1:], "aip") != "" {
				return false // --help, --version, or one it does not know
			}
		}
	}
	return true
}

// echoOutput is what echo prints for args: its words joined by spaces and
// a newline, which -n drops. With -e escapes are decoded, with -E they are
// kept; with neither, zsh's and dash's echo decode them (out) and bash's
// keeps them (alt, nil when the two are the same).
func echoOutput(args []string) (out, alt []rune) {
	nl, mode := true, byte(0)
	for len(args) > 0 && len(args[0]) > 1 && args[0][0] == '-' && strings.Trim(args[0][1:], "neE") == "" {
		for _, f := range args[0][1:] {
			switch f {
			case 'n':
				nl = false
			case 'e', 'E':
				mode = byte(f)
			}
		}
		args = args[1:]
	}
	s := strings.Join(args, " ")
	var dec strings.Builder
	stopped := escapes(s, styleEcho, &dec)
	decoded := dec.String()
	if nl && !stopped {
		decoded += "\n"
	}
	kept := s
	if nl {
		kept += "\n"
	}
	switch {
	case mode == 'e':
		return []rune(decoded), nil
	case mode == 'E' || decoded == kept:
		return []rune(kept), nil
	}
	return []rune(decoded), []rune(kept)
}

// printfOutput is what printf prints for args, the format reused while
// arguments are left, as printf does: escapes and %b are decoded, a
// precision cuts %s, and every other conversion prints its argument as it
// is (no width or number formatting). \c in the format ends the output, as
// zsh's printf does, or with bashC is kept, as bash's does; formatC
// reports one was seen. It is false for printf -v, which prints nothing,
// and for output past limit bytes.
func printfOutput(args []string, limit int, bashC, legacy bool) (out []rune, ok, formatC bool) {
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	if len(args) == 0 || (strings.HasPrefix(args[0], "-") && args[0] != "-") {
		return nil, false, false
	}
	format, args := args[0], args[1:]
	var b strings.Builder
	next := func() string {
		if len(args) == 0 {
			return ""
		}
		a := args[0]
		args = args[1:]
		return a
	}
	for {
		used := false
		for j := 0; j < len(format); j++ {
			if b.Len() > limit {
				return nil, false, formatC
			}
			switch ch := format[j]; {
			case ch == '\\':
				n, stopped := escape(format, j, styleFormat, &b)
				if stopped {
					formatC = true
					if !bashC {
						return []rune(b.String()), true, true
					}
					b.WriteString(`\c`)
				}
				j = n - 1
			case ch == '%' && j+1 < len(format) && format[j+1] == '%':
				b.WriteByte('%')
				j++
			case ch == '%':
				k, prec := j+1, -1
				starVal, starPrec := "", false
				for k < len(format) && strings.IndexByte("-+ #0123456789*'", format[k]) >= 0 {
					if format[k] == '*' {
						next()
						used = true
					}
					k++
				}
				flags := format[j+1 : k]
				if k < len(format) && format[k] == '.' {
					prec = 0
					for k++; k < len(format) && format[k] >= '0' && format[k] <= '9'; k++ {
						prec = prec*10 + int(format[k]-'0')
						if prec > limit {
							prec = limit
						}
					}
					if k < len(format) && format[k] == '*' {
						prec = -1 // its value is an argument
						starPrec, starVal = true, next()
						used = true
						k++
					}
				}
				for k < len(format) && strings.IndexByte("hlLjzt", format[k]) >= 0 {
					k++
				}
				if k >= len(format) {
					b.WriteString(format[j:])
					j = k
					continue
				}
				used = true
				switch a := next(); format[k] {
				case 'b':
					if escapes(a, styleB, &b) {
						return []rune(b.String()), true, formatC
					}
				case 'c':
					if a != "" {
						b.WriteString(string([]rune(a)[:1]))
					}
				case 'd', 'i', 'u', 'o', 'x', 'X':
					// A zero precision prints no digits for a zero; a sign, a
					// 0 from # on o, and the width's padding still print. A *
					// width's value is not read: the output is not known.
					if !legacy && (prec == 0 || starPrec && zeroNumber(starVal)) && zeroNumber(a) {
						if strings.Contains(flags, "*") {
							return nil, false, formatC
						}
						b.WriteString(zeroPrecision(flags, format[k]))
					} else {
						b.WriteString(a)
					}
				case 'q': // quoted, one word for the shell
					b.WriteString("'" + strings.ReplaceAll(a, "'", `'\''`) + "'")
				case 's':
					if prec >= 0 && prec < len(a) {
						a = a[:prec]
					}
					b.WriteString(a)
				default:
					b.WriteString(a)
				}
				j = k
			default:
				b.WriteByte(ch)
			}
		}
		if !used || len(args) == 0 {
			break
		}
	}
	if b.Len() > limit {
		return nil, false, formatC
	}
	return []rune(b.String()), true, formatC
}

// zeroNumber reports that bash's printf reads a as the number 0 for an
// integer conversion: it is empty, has no digits (bash prints 0 and an
// error), or its digits, in decimal, 0x hex or leading-0 octal, are all 0.
// A '"c or "c constant is the character's value, which is not 0.
func zeroNumber(a string) bool {
	if a != "" && (a[0] == '\'' || a[0] == '"') { // only at the start: after a sign it is no number
		return len(a) == 1
	}
	a = strings.TrimLeft(a, " \t\n")
	if a != "" && (a[0] == '+' || a[0] == '-') {
		a = a[1:]
	}
	set := "0123456789"
	if len(a) > 1 && a[0] == '0' && (a[1] == 'x' || a[1] == 'X') {
		a, set = a[2:], "0123456789abcdefABCDEF"
	} else if len(a) > 1 && a[0] == '0' {
		set = "01234567"
	}
	for i := 0; i < len(a) && strings.IndexByte(set, a[i]) >= 0; i++ {
		if a[i] != '0' {
			return false
		}
	}
	return true
}

// zeroPrecision is what bash's printf prints for the number 0 with the
// precision 0 (no digits) under flags, the text between the % and the .
// (flags, then a width), for the integer conversion conv: d and i print a
// sign for + or space, o prints a 0 for #, and the width pads with spaces.
func zeroPrecision(flags string, conv byte) string {
	i, left, sign := 0, false, ""
	for ; i < len(flags) && strings.IndexByte("-+ #0'", flags[i]) >= 0; i++ {
		switch flags[i] {
		case '-':
			left = true
		case '+':
			sign = "+"
		case ' ':
			if sign == "" {
				sign = " "
			}
		}
	}
	text := ""
	if conv == 'd' || conv == 'i' {
		text = sign
	}
	if conv == 'o' && strings.Contains(flags[:i], "#") {
		text = "0"
	}
	width, err := strconv.Atoi(flags[i:])
	if err != nil && flags[i:] != "" || width > 1<<20 {
		width = 1 << 20 // past any limit: the output is then not read
	}
	if pad := width - len(text); pad > 0 {
		if left {
			return text + strings.Repeat(" ", pad)
		}
		return strings.Repeat(" ", pad) + text
	}
	return text
}

// noNUL is r without NUL bytes, which bash drops from a command
// substitution and from a script it reads (printf's \x00, \0, \u0000 and
// %c of an empty argument, echo -e's \0 and \x00 all make one). bash 5.3
// prints \u0000 as a NUL like the others; a bash that ends the output
// there reads a prefix of what is read here.
func noNUL(r []rune) []rune {
	if !slices.Contains(r, 0) {
		return r
	}
	return slices.DeleteFunc(slices.Clone(r), func(c rune) bool { return c == 0 })
}

// The escape styles: echo's (octal \0NNN), a printf format's (octal \NNN,
// and \", \' and \?), and printf's %b (octal either way).
const (
	styleEcho = iota
	styleFormat
	styleB
)

// escapes writes s to out with the backslash escapes of style decoded, and
// reports a \c, which ends all output.
func escapes(s string, style int, out *strings.Builder) bool {
	for j := 0; j < len(s); j++ {
		if s[j] != '\\' {
			out.WriteByte(s[j])
			continue
		}
		n, stopped := escape(s, j, style, out)
		if stopped {
			return true
		}
		j = n - 1
	}
	return false
}

// escape decodes the escape at s[j] (a backslash) to out, as style reads
// it, and returns the index past it, and whether it was \c. \xHH is hex,
// \uHHHH and \UHHHHHHHH a code point; an unknown escape, or a backslash at
// the end, is kept as it is.
func escape(s string, j int, style int, out *strings.Builder) (int, bool) {
	if j+1 >= len(s) {
		out.WriteByte('\\')
		return j + 1, false
	}
	e := s[j+1]
	switch e {
	case 'a':
		out.WriteByte('\a')
	case 'b':
		out.WriteByte('\b')
	case 'e', 'E':
		out.WriteByte(0x1b)
	case 'f':
		out.WriteByte('\f')
	case 'n':
		out.WriteByte('\n')
	case 'r':
		out.WriteByte('\r')
	case 't':
		out.WriteByte('\t')
	case 'v':
		out.WriteByte('\v')
	case '\\':
		out.WriteByte('\\')
	case 'c':
		return j + 2, true
	case '"', '\'', '?':
		if style != styleFormat {
			out.WriteByte('\\')
			return j + 1, false
		}
		out.WriteByte(e)
	default:
		return escapeValue(s, j, style, out), false
	}
	return j + 2, false
}

// escapeValue decodes a numeric escape at s[j]: \xHH, \uHHHH, \UHHHHHHHH
// or octal, and returns the index past it; anything else keeps its
// backslash.
func escapeValue(s string, j int, style int, out *strings.Builder) int {
	digits := func(from, n int, set string, base int) (int, int) {
		v, k := 0, from
		for ; k < len(s) && k-from < n && strings.IndexByte(set, s[k]) >= 0; k++ {
			d, _ := strconv.ParseInt(s[k:k+1], base, 8)
			v = v*base + int(d)
		}
		return v, k
	}
	const hex, oct = "0123456789abcdefABCDEF", "01234567"
	switch e := s[j+1]; {
	case e == 'x':
		if v, k := digits(j+2, 2, hex, 16); k > j+2 {
			out.WriteByte(byte(v))
			return k
		}
	case e == 'u' || e == 'U':
		n := 4
		if e == 'U' {
			n = 8
		}
		if v, k := digits(j+2, n, hex, 16); k > j+2 {
			out.WriteRune(rune(v))
			return k
		}
	case e == '0' && style != styleFormat:
		v, k := digits(j+2, 3, oct, 8)
		out.WriteByte(byte(v))
		return k
	case e >= '0' && e <= '7' && style != styleEcho:
		v, k := digits(j+1, 3, oct, 8)
		out.WriteByte(byte(v))
		return k
	}
	out.WriteByte('\\')
	return j + 1
}

// onlyRedirects reports that w holds nothing but redirects.
func onlyRedirects(w []string, op []bool) bool {
	for j := 0; j < len(w); j++ {
		if !op[j] {
			return false
		}
		if redirectNeedsTarget(w[j]) {
			j++
		}
	}
	return true
}

// compoundEnds end a compound command: a } may follow them, and { may
// follow time.
var compoundEnds = map[string]bool{"fi": true, "done": true, "esac": true, "time": true}

// keywords may start a simple command before the program word.
var keywords = map[string]bool{"coproc": true, "!": true, "{": true, "}": true, "if": true, "then": true, "else": true, "elif": true, "do": true, "while": true, "until": true}

// compoundStarts open a compound command: after coproc NAME, NAME is the
// coprocess's name, not its program.
var compoundStarts = map[string]bool{"{": true, "(": true, "((": true, "if": true, "while": true, "until": true, "for": true, "case": true, "select": true, "[[": true}

// wrappers run the rest of their words as a command. Their own options are
// skipped; valued says which take a value as a separate word.
var wrappers = map[string]map[string]bool{
	"env":     {"-u": true, "--unset": true, "-C": true, "--chdir": true, "-S": true},
	"command": {},
	"exec":    {"-a": true},
	"nohup":   {},
	"time":    {},
	"sudo":    {"-u": true, "-g": true, "-C": true, "-D": true, "-h": true, "-p": true, "-U": true, "-r": true, "-t": true, "-T": true, "-R": true},
	"nice":    {"-n": true},
	"timeout": {"-s": true, "--signal": true, "-k": true, "--kill-after": true},
	// -J's value is skipped to find the command (xargsReplace reads it itself)
	"xargs":   {"-I": true, "-J": true, "-n": true, "-P": true, "-L": true, "-d": true, "-E": true, "-s": true, "--max-args": true, "--max-procs": true, "--max-lines": true, "--max-chars": true, "--eof": true, "--arg-file": true},
	"stdbuf":  {"-i": true, "-o": true, "-e": true, "--input": true, "--output": true, "--error": true},
	"builtin": {},
}

// runnerWrappers are wrappers the runners reading reads as well; the
// other readings read wrappers alone, as the guard did before.
var runnerWrappers = map[string]map[string]bool{
	"ionice":     {"-c": true, "-n": true, "-p": true, "-P": true, "-u": true, "--class": true, "--classdata": true, "--pid": true, "--pgid": true, "--uid": true},
	"caffeinate": {"-t": true, "-w": true},
	"setsid":     {},
	"chrt":       {"-T": true, "-P": true, "-D": true, "--sched-runtime": true, "--sched-period": true, "--sched-deadline": true},
	"taskset":    {},
	"doas":       {"-u": true, "-C": true},
	"unbuffer":   {},
	"busybox":    {}, // busybox sh -c ..., busybox env ...: the applet is the next word
	"chronic":    {}, // moreutils: chronic [-e] [-v] cmd
	"eatmydata":  {},
	"gtimeout":   {"-s": true, "--signal": true, "-k": true, "--kill-after": true}, // coreutils' timeout under Homebrew
	// sshpass [-p pw] ssh h cmd
	"sshpass": {"-p": true, "-f": true, "-d": true, "-P": true},
	// Launchers that run a plain command after their options (bops-a62u).
	"strace":  {"-a": true, "-b": true, "-e": true, "-E": true, "-I": true, "-o": true, "-O": true, "-p": true, "-P": true, "-s": true, "-S": true, "-u": true, "-U": true, "-X": true, "--output": true, "--trace": true, "--env": true, "--attach": true, "--user": true},
	"ltrace":  {"-D": true, "-a": true, "-A": true, "-e": true, "-F": true, "-l": true, "-n": true, "-o": true, "-p": true, "-s": true, "-u": true, "-w": true, "-x": true, "--output": true},
	"nsenter": {"-W": true, "--wdns": true, "-t": true, "--target": true, "-S": true, "--setuid": true, "-G": true, "--setgid": true},
	"chroot":  {"--userspec": true, "--groups": true}, // then its new-root operand: see positional
	"unshare": {"--load-interp": true, "--setgroups": true, "-S": true, "--setuid": true, "-G": true, "--setgid": true, "-R": true, "--root": true, "-w": true, "--wd": true, "--monotonic": true, "--boottime": true, "--propagation": true, "--map-user": true, "--map-group": true, "--map-users": true, "--map-groups": true},
	"setpriv": {"--ptracer": true, "--seccomp-filter": true, "--reuid": true, "--regid": true, "--euid": true, "--ruid": true, "--egid": true, "--rgid": true, "--groups": true, "--inh-caps": true, "--ambient-caps": true, "--bounding-set": true, "--securebits": true, "--pdeathsig": true, "--selinux-label": true, "--apparmor-profile": true, "--landlock-access": true, "--landlock-rule": true},
	"numactl": {"-P": true, "--preferred-many": true, "-w": true, "--shm": true, "--shmmode": true, "--length": true, "--offset": true, "--file": true, "-N": true, "--cpunodebind": true, "-m": true, "--membind": true, "-i": true, "--interleave": true, "-C": true, "--physcpubind": true, "-p": true, "--preferred": true, "--weighted-interleave": true},
	// systemd-run, firejail and bwrap: see wrapperArity for bwrap's options
	// with two or three values; firejail's take theirs after an =.
	"systemd-run": {"-D": true, "-u": true, "--unit": true, "-p": true, "--property": true, "--description": true, "--slice": true, "-E": true, "--setenv": true, "--uid": true, "--gid": true, "-H": true, "--host": true, "-M": true, "--machine": true, "--working-directory": true, "--on-active": true, "--on-boot": true, "--on-startup": true, "--on-unit-active": true, "--on-unit-inactive": true, "--on-calendar": true, "--timer-property": true, "--service-type": true, "--nice": true},
	"firejail":    {},
	"prlimit":     {"-p": true, "--pid": true, "-o": true, "--output": true},
	"bwrap":       {"--argv0": true, "--userns-block-fd": true, "--chdir": true, "--uid": true, "--gid": true, "--hostname": true, "--unsetenv": true, "--dir": true, "--tmpfs": true, "--proc": true, "--dev": true, "--mqueue": true, "--remount-ro": true, "--lock-file": true, "--perms": true, "--size": true, "--cap-add": true, "--cap-drop": true, "--userns": true, "--userns2": true, "--pidns": true, "--seccomp": true, "--add-seccomp-fd": true, "--args": true, "--info-fd": true, "--json-status-fd": true, "--sync-fd": true, "--block-fd": true, "--exec-label": true, "--file-label": true, "--overlay-src": true, "--tmp-overlay": true, "--ro-overlay": true},
}

// userSwitchers are the runners that take user and group operands before
// their -c script or command.
var userSwitchers = map[string]bool{"su": true, "runuser": true, "sg": true}

// wrapperArity are the options of a wrapper that take more than one value
// word: bwrap's --bind SRC DEST, --setenv VAR VAL, --overlay RWSRC WORKDIR
// DEST. Only the runners reading uses it (the bundled path); the earlier
// readings skip one value per valued option.
var wrapperArity = map[string]map[string]int{
	"bwrap": {"--bind-fd": 2, "--ro-bind-fd": 2, "--bind": 2, "--bind-try": 2, "--dev-bind": 2, "--dev-bind-try": 2, "--ro-bind": 2, "--ro-bind-try": 2, "--symlink": 2, "--setenv": 2, "--file": 2, "--bind-data": 2, "--ro-bind-data": 2, "--chmod": 2, "--overlay": 3},
}

// runnerExtra are valued options of wrappers (and a runner) that only the
// runners reading knows, so that the readings before it read a line as they
// did and it only adds refusals.
var runnerExtra = map[string]map[string]bool{
	"sudo": {"--user": true, "--group": true, "--host": true, "--prompt": true, "--chdir": true, "--close-from": true, "--role": true, "--type": true, "--other-user": true, "--command-timeout": true},
	"env":  {"-a": true, "--argv0": true, "-P": true},
	"nice": {"--adjustment": true},
}

// currentWrappers are the wrappers the runners reading reads, with the
// valued options it reads.
var currentWrappers = func() map[string]map[string]bool {
	all := maps.Clone(plainWrappers)
	for prog, valued := range all {
		all[prog] = maps.Clone(valued)
	}
	for prog, valued := range runnerExtra {
		maps.Copy(all[prog], valued)
	}
	return all
}()

// plainWrappers are currentWrappers without runnerExtra's options: the
// runners reading also reads each wrapper with these alone, so that an
// option of runnerExtra that takes no value in some variant (env -a) cannot
// hide what the reading did read before.
var plainWrappers = func() map[string]map[string]bool {
	all := map[string]map[string]bool{}
	for _, t := range []map[string]map[string]bool{wrappers, runnerWrappers} {
		maps.Copy(all, t)
	}
	return all
}()

// positional are the wrappers whose command comes after one operand their
// options leave: timeout's and gtimeout's duration, chrt's priority,
// taskset's mask or (with -c) CPU list, chroot's new root.
var positional = map[string]bool{"timeout": true, "gtimeout": true, "chrt": true, "taskset": true, "chroot": true}

// wrapperOpts is prog's valued options when it is a wrapper: one of
// wrappers, or with current (the runners reading) of runnerWrappers too, and
// with runnerExtra's options added.
func wrapperOpts(prog string, current bool) (map[string]bool, bool) {
	if current {
		v, ok := currentWrappers[prog]
		return v, ok
	}
	v, ok := wrappers[prog]
	return v, ok
}

// wrapperDiffers reports whether the runners reading reads the wrapper at
// w[i] other than the readings without it: one of runnerWrappers, or a
// wrapper whose bundled options end in a valued one (see skipWrapper).
func wrapperDiffers(w []string, i int) bool {
	prog := path.Base(w[i])
	if _, ok := runnerWrappers[prog]; ok {
		return true
	}
	_, ok := wrappers[prog]
	return ok && skipWrapper(w, i, true) != skipWrapper(w, i, false)
}

// hasSplit reports an env -S at w[i] (see splitAt).
func hasSplit(w []string, op []bool, i int) bool {
	_, _, ok := splitAt(w, op, i, false)
	_, _, ok2 := splitAt(w, op, i, true)
	return ok || ok2
}

// reads reports whether b is a runners reading, and notes (differ) that
// a runners reading would read what the caller met differently: callers
// ask it only once all else that the runners branch needs holds.
func (b *budget) reads() bool {
	b.differ = true
	return b.runners
}

// readOpt reads option word a against valued, the options that take a
// value: the valued option it is or ends with (-u, -iu's -u, -n5's -n,
// --command=x's --command), its value when attached, and next when the
// value is the next word. name is "" when a takes no value, and for a word
// that is not an option (env's X=u).
func readOpt(a string, valued map[string]bool) (name, val string, next bool) {
	if len(a) < 2 || a[0] != '-' {
		return "", "", false
	}
	if strings.HasPrefix(a, "--") {
		if k, v, ok := strings.Cut(a, "="); ok {
			if valued[k] {
				return k, v, false
			}
			return "", "", false
		}
		if valued[a] {
			return a, "", true
		}
		return "", "", false
	}
	for k := 1; k < len(a); k++ {
		if o := "-" + a[k:k+1]; valued[o] {
			if k == len(a)-1 {
				return o, "", true
			}
			return o, a[k+1:], false
		}
	}
	return "", "", false
}

// envSplit is the command env's -S (--split-string) runs, as a script for
// env to read again: its string (see envString), then env's words after
// it, quoted, redirects dropped. It is false when env has no -S before its
// command.
func envSplit(w []string, op []bool, i int, extras bool) (string, bool) {
	val, j, ok := splitAt(w, op, i, extras)
	if !ok {
		return "", false
	}
	words := []string{"env", envString(val)}
	for _, r := range operands(w[j+1:], op[j+1:]) {
		words = append(words, shellQuote(r))
	}
	return strings.Join(words, " "), true
}

// splitAt finds the -S (--split-string) of the env at w[i] before its
// command: its string, and the index of the word that ends it.
func splitAt(w []string, op []bool, i int, extras bool) (val string, at int, ok bool) {
	valued := map[string]bool{"-S": true, "--split-string": true, "-u": true, "--unset": true, "-C": true, "--chdir": true}
	if extras { // GNU -a and --argv0, BSD -P take a value
		maps.Copy(valued, runnerExtra["env"])
	}
	for j := i + 1; j < len(w); j++ {
		a := w[j]
		if op[j] {
			if redirectNeedsTarget(a) {
				j++
			}
			continue
		}
		if a == "--" || !(strings.HasPrefix(a, "-") || isAssignment(a)) {
			return "", 0, false
		}
		name, val, next := readOpt(a, valued)
		if next {
			if j = valueAt(w, op, j); j >= len(w) {
				return "", 0, false
			}
			val = w[j]
		}
		if name == "-S" || name == "--split-string" {
			return val, j, true
		}
	}
	return "", 0, false
}

// envString is env -S's string as shell text: env ends the string, not
// the command, at a word that starts with #, and splits at a newline as at
// a space, so env's words after it still follow (env -S 'bd #' reclaim
// runs bd reclaim). Its quotes are left for the shell to read; a # inside
// them is read as a comment.
func envString(s string) string {
	var out strings.Builder
	word := false
	for _, r := range s {
		switch {
		case r == ' ' || r == '\t' || r == '\n':
			out.WriteByte(' ')
			word = false
			continue
		case r == '#' && !word:
			return out.String()
		}
		word = true
		out.WriteRune(r)
	}
	return out.String()
}

// shellQuote quotes s as one shell word.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// valueAt is the index of the value of the option at w[j], the next word
// that is not a redirect or a redirect's target (env -S 2>/dev/null 'bd
// reclaim'), or len(w) when there is none.
func valueAt(w []string, op []bool, j int) int {
	for j++; j < len(w) && op[j]; j++ {
		if redirectNeedsTarget(w[j]) {
			j++
		}
	}
	return min(j, len(w))
}

// runnerValued are the options that take a value of the runners
// checkRunner reads; -c and --command (and mise's) are a script.
var runnerValued = map[string]map[string]bool{
	"mise":   {"-c": true, "--command": true, "-j": true, "--jobs": true, "-C": true, "--cd": true, "-E": true, "--env": true, "--log-level": true},
	"flock":  {"-c": true, "--command": true, "-w": true, "--wait": true, "--timeout": true, "-E": true, "--conflict-exit-code": true},
	"script": {"-c": true, "--command": true, "-E": true, "--echo": true, "-I": true, "--log-in": true, "-O": true, "--log-out": true, "-B": true, "--log-io": true, "-T": true, "--log-timing": true, "-m": true, "--logging-format": true}, // not -t or -F: see scriptFlexible
	// su, runuser and sg run their -c script by the user's shell; their
	// user and group operands are read as the lock file flock has.
	"su":      {"--session-command": true, "-c": true, "--command": true, "-s": true, "--shell": true, "-g": true, "--group": true, "-G": true, "--supp-group": true, "-w": true, "--whitelist-environment": true},
	"runuser": {"-u": true, "--user": true, "--session-command": true, "-c": true, "--command": true, "-s": true, "--shell": true, "-g": true, "--group": true, "-G": true, "--supp-group": true, "-w": true, "--whitelist-environment": true},
	"sg":      {"-c": true},
	// ssh: after its options and its host operand, its words are the command
	// string the remote shell runs, read as a script. -c is a cipher, not a script.
	"ssh":   {"-B": true, "-b": true, "-c": true, "-D": true, "-E": true, "-e": true, "-F": true, "-I": true, "-i": true, "-J": true, "-L": true, "-l": true, "-m": true, "-O": true, "-o": true, "-p": true, "-Q": true, "-R": true, "-S": true, "-W": true, "-w": true},
	"watch": {"-n": true, "--interval": true, "-q": true, "--equexit": true, "-s": true, "--shotsdir": true},
	// GNU parallel: the command, as sh -c runs it, ends at its first :::
	"parallel": {"-j": true, "--jobs": true, "-n": true, "--max-args": true, "-N": true, "-L": true, "--max-lines": true, "-S": true, "--sshlogin": true, "--sshloginfile": true, "-a": true, "--arg-file": true, "-I": true, "--replace": true, "-d": true, "--delimiter": true, "-C": true, "--colsep": true, "-E": true, "--eof": true, "--joblog": true, "--results": true, "--timeout": true, "--delay": true, "--retries": true, "--block": true, "--tmpdir": true, "--workdir": true, "--wd": true, "--load": true, "--nice": true, "--memfree": true, "--env": true, "--shell": true, "-P": true, "--max-procs": true, "--procs": true, "--halt": true, "--halt-on-error": true, "--tagstring": true, "--header": true, "-l": true, "-s": true, "--recend": true, "--recstart": true, "--sshdelay": true, "--trim": true, "--rpl": true, "--basefile": true, "--return": true, "--plus-sep": true, "--hostgroups": true, "--max-replace-args": true},
}

// scriptFlexible are script options that one variant of script takes a
// value for and another does not (util-linux's -t takes none, BSD's a
// time; -F takes a pipe on FreeBSD and macOS), so checkRunner reads script
// with each of them valued and not.
var scriptFlexible = []string{"-t", "-F"}

// checkRunner reads a runner outside the wrappers table, whose command is
// not simply the words after its options: mise exec (after --, or -c's
// script), flock (the words after its lock file, or -c's script), script
// (-c's script, the words after its file, as BSD's script runs them, or
// with neither the shell it starts, which reads its stdin), watch (its
// words, joined, as sh -c runs them, or with -x the words themselves) and
// find (each -exec, -execdir, -ok and -okdir command, to its ; or its {}
// +). handled is false for any other program. Only the runners reading
// calls it. A runner's command is read one depth down, at most maxDepth,
// as an sh -c string is, and the text it builds or walks again is charged
// to the budget, so a chain of runners stays linear.
func checkRunner(prog string, args []string, op []bool, stdin, alt []rune, depth int, b *budget) (h Hit, found, handled bool) {
	valued, runner := runnerValued[prog]
	if !runner && prog != "find" {
		return Hit{}, false, false
	}
	if depth >= maxDepth { // a runner's command is read one depth down, as sh -c's is
		return Hit{}, false, true
	}
	if prog != "script" {
		h, found = readRunner(prog, valued, args, op, stdin, alt, depth, b)
		return h, found, true
	}
	flexible := []string{} // the script options in args, each read valued and not
	for j, a := range args {
		if op[j] || !strings.HasPrefix(a, "-") || strings.HasPrefix(a, "--") {
			continue
		}
		for _, f := range scriptFlexible {
			if strings.Contains(a, f[1:]) && !slices.Contains(flexible, f) {
				flexible = append(flexible, f)
			}
		}
	}
	for mask := 0; mask < 1<<len(flexible); mask++ { // the readings, the first with none valued
		v := valued
		if mask > 0 {
			if !b.spend(len(args) + 1) { // each extra reading is charged
				break
			}
			v = maps.Clone(valued)
			for k, f := range flexible {
				if mask&(1<<k) != 0 {
					v[f] = true
				}
			}
		}
		if h, found := readRunner(prog, v, args, op, stdin, alt, depth, b); found {
			return h, true, true
		}
	}
	return Hit{}, false, true
}

// readRunner reads one runner's arguments, with valued as the options that
// take a value (see checkRunner).
func readRunner(prog string, valued map[string]bool, args []string, op []bool, stdin, alt []rune, depth int, b *budget) (Hit, bool) {
	run := func(text string) (Hit, bool) {
		if depth >= maxDepth || !b.spend(len(text)) {
			return Hit{}, false
		}
		return script([]rune(text), depth+1, b)
	}
	if prog == "find" {
		for j := 0; j < len(args); j++ {
			switch args[j] {
			case "-exec", "-execdir", "-ok", "-okdir":
			default:
				continue
			}
			k := j + 1
			for k < len(args) && args[k] != ";" && (args[k] != "+" || args[k-1] != "{}") {
				k++
			}
			if !b.spend(k - j) {
				return Hit{}, false
			}
			if h, ok := checkWords(args[j+1:k], op[j+1:k], stdin, alt, depth+1, b); ok {
				return h, true
			}
			j = k
		}
		return Hit{}, false
	}
	j := 0
	if prog == "mise" { // mise [global options] exec|x ...
		for j < len(args) && (op[j] || strings.HasPrefix(args[j], "-")) {
			if _, _, next := readOpt(args[j], valued); next && !op[j] || op[j] && redirectNeedsTarget(args[j]) {
				j++ // its value, or the redirect's target
			}
			j++
		}
		if j >= len(args) || (args[j] != "exec" && args[j] != "x") {
			return Hit{}, false
		}
		j++
	}
	rest := -1 // where the command's words start: after --, a file or nothing
	sawFile, cflag, xflag, xloose := false, false, false, false
	cmdAt := -1 // mise exec's first word with no @, the command when no -- tells it
	for ; j < len(args); j++ {
		a := args[j]
		if op[j] {
			if redirectNeedsTarget(a) {
				j++
			}
			continue
		}
		if a == "--" {
			if userSwitchers[prog] { // su -- root -c script: the options go on
				continue
			}
			rest = j + 1
			if !sawFile && (prog == "flock" || prog == "script" || prog == "ssh") { // -- FILE cmd
				rest++
			}
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			if prog == "mise" { // a tool@version, or, with no --, the command: the first word without an @
				if cmdAt < 0 && !strings.Contains(a, "@") {
					cmdAt = j
				}
				continue
			}
			if userSwitchers[prog] { // user and group operands: only -c's script runs
				if prog == "sg" && sawFile { // sg GROUP COMMAND, with no -c: the shell runs the words
					rest = j
					break
				}
				sawFile = true
				continue
			}
			if prog == "watch" || prog == "parallel" || sawFile {
				rest = j
				break
			}
			sawFile = true // flock's lock file, script's typescript file
			continue
		}
		if prog == "watch" && (a == "--exec" || (a[1] != '-' && execBundle(a, valued))) {
			xflag = true
		}
		if prog == "watch" && a[1] != '-' && strings.ContainsRune(a, 'x') {
			xloose = true // an x the guard once read as -x anywhere in a bundle
		}
		name, val, next := readOpt(a, valued)
		if next {
			if j = valueAt(args, op, j); j >= len(args) {
				break
			}
			val = args[j]
		}
		if (name == "-c" || name == "--command" || name == "--session-command") && prog != "ssh" { // ssh -c is a cipher
			cflag = true
			if h, ok := run(val); ok {
				return h, true
			}
		}
		if prog == "runuser" && (name == "-u" || name == "--user") { // runuser -u USER COMMAND: the words run as they are
			rest = j + 1
			if rest < len(args) && args[rest] == "--" {
				rest++
			}
			break
		}
	}
	if rest < 0 {
		rest = cmdAt
	}
	if rest >= 0 && rest < len(args) {
		if (prog == "watch" && !xflag) || prog == "parallel" || prog == "ssh" || prog == "sg" { // sh -c "$*"; ssh's remote shell and sg's shell run their words joined
			if b.left <= 0 {
				return Hit{}, false
			}
			if prog == "watch" && xloose { // a bundle with an x that is not -x: the words too, as before
				if h, ok := checkWords(args[rest:], op[rest:], stdin, alt, depth+1, b); ok {
					return h, true
				}
			}
			words := operands(args[rest:], op[rest:])
			if prog == "parallel" { // its arguments follow the first :::
				if k := slices.IndexFunc(words, func(w string) bool { return strings.HasPrefix(w, ":::") }); k >= 0 {
					words = words[:k]
				}
			}
			h, ok := run(strings.Join(words, " "))
			return h, ok
		}
		h, ok := checkWords(args[rest:], op[rest:], stdin, alt, depth+1, b)
		return h, ok
	}
	if (prog == "script" || prog == "mise") && !cflag { // no command: script runs a shell, which reads its stdin
		h, ok := checkShell(nil, nil, stdin, alt, depth, b)
		return h, ok
	}
	return Hit{}, false
}

// execBundle reports whether the short options a (-dx, -s/tmp/x) of watch
// include x: only those before the first that takes a value, whose value
// is the rest of the word.
func execBundle(a string, valued map[string]bool) bool {
	for _, r := range a[1:] {
		if r == 'x' {
			return true
		}
		if valued["-"+string(r)] {
			return false
		}
	}
	return false
}

// shells take a command string after -c, or read a script on stdin when
// they have no -c and no script file operand (or -s).
var shells = map[string]bool{"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true, "ash": true}

// bdSubValued are the flags of the bd subcommands that take a separate value
// word (takesValue applies them to every bd subcommand), which a flag parser
// reads whatever the word is (-h, --).
var bdSubValued = map[string]bool{
	"--acceptance": true, "--add-label": true, "--append-notes": true, "-a": true, "--assignee": true, "--await-id": true,
	"--body-file": true, "--defer": true, "-d": true, "--description": true, "--design": true, "--design-file": true,
	"--due": true, "-e": true, "--estimate": true, "--external-ref": true, "--if-assignee": true, "--if-status": true,
	"--metadata": true, "--notes": true, "--parent": true, "-p": true, "--priority": true, "--remove-label": true,
	"--session": true, "--set-labels": true, "--set-metadata": true, "--spec-id": true, "-s": true, "--status": true,
	"--title": true, "-t": true, "--type": true, "--unset-metadata": true,
	"--exclude-label": true, "--exclude-type": true, "--has-metadata-key": true, "-l": true, "--label": true,
	"--label-any": true, "--label-pattern": true, "--label-regex": true, "-n": true, "--limit": true, "--max-rows": true,
	"--metadata-field": true, "--mol": true, "--mol-type": true, "--offset": true, "--sort": true,
}

// xargsMaxLines caps the stdin lines xargsReplace substitutes. It is an
// limit: a line past it is refused fail-closed, not read.
const xargsMaxLines = 64

// takesValue reports a bd flag that takes the next word as its value.
func takesValue(a string) bool { return bdValued[a] || bdSubValued[a] }

// bdValued are bd's global flags that take a separate value word.
var bdValued = map[string]bool{"--actor": true, "--database": true, "--db": true, "-C": true, "--directory": true, "--dolt-auto-commit": true, "--mem-profile": true}

// checkWords reads one simple command; op says which words are redirect
// operators, and stdin is the text on its standard input (a heredoc or
// here-string body, or what the stage before it writes), or nil; alt is
// the other shell's version of what that stage writes, when it differs.
func checkWords(w []string, op []bool, stdin, alt []rune, depth int, b *budget) (Hit, bool) {
	i := 0
	split := false // an env -S read: its script holds every word after it, any later env -S too
	for i < len(w) {
		word := w[i]
		switch {
		case op[i]:
			i++
			if redirectNeedsTarget(word) { // the target is the next word
				i++
			}
			continue
		case word == "coproc" && i+2 < len(w) && compoundStarts[w[i+2]] && b.reads():
			i += 2 // coproc NAME { ...; }: NAME names the coprocess
			continue
		case keywords[word], isAssignment(word):
			i++
			continue
		case word == "function" && b.reads(): // function NAME { ...; }: the body is read as commands
			i += 2
			continue
		}
		prog := path.Base(word)
		// A ${T/x/} is cut at its /, so its base has a } with no { before it.
		if !b.legacy && (hasParam(prog) || strings.Contains(word, "${") && strings.Count(prog, "}") > strings.Count(prog, "{")) {
			// A command name a variable builds ($t 'bd reclaim' EXIT): read
			// with the value the script gave it, or, where the guard does not
			// know it, refused on a line with a bd or bops word.
			if exp, ok := b.expandName(word); ok {
				fields := strings.Fields(exp)
				if !b.spend(len(w) + len(fields)) { // the clone below is work
					return Hit{}, false
				}
				nw := append(append(slices.Clone(w[:i]), fields...), w[i+1:]...)
				nop := append(append(slices.Clone(op[:i]), make([]bool, len(fields))...), op[i+1:]...)
				b.fired = true
				return checkWords(nw[i:], nop[i:], stdin, alt, depth, b)
			}
			if b.hasBops(nil) {
				b.nameErr = true
			}
		}
		if !b.runners && !b.differ && (wrapperDiffers(w, i) || prog == "env" && hasSplit(w, op, i)) {
			b.differ = true
		}
		if valued, ok := wrapperOpts(prog, b.runners); ok {
			if prog == "command" && i+1 < len(w) && (w[i+1] == "-v" || w[i+1] == "-V") {
				return Hit{}, false // looks the program up, runs nothing
			}
			if prog == "xargs" { // xargs reads stdin itself
				if (stdin != nil || alt != nil) && depth < maxDepth && !b.legacy {
					if h, ok := xargsReplace(w, op, i, stdin, alt, depth, b); ok {
						return h, true
					}
				}
				stdin, alt = nil, nil
			}
			if prog == "env" && b.runners && !split && depth < maxDepth && b.left > 0 { // env -S 'bd reclaim'; then as before, -S's value skipped
				first := ""
				for _, extras := range []bool{true, false} { // -a, --argv0 and -P valued, and not
					if text, ok := envSplit(w, op, i, extras); ok && (!split || text != first) && b.spend(len(text)) {
						first, split = text, true
						if h, ok := script([]rune(text), depth+1, b); ok {
							return h, true
						}
					}
				}
			}
			at := i
			i = skipWrapper(w, i, b.runners)
			if _, extra := runnerExtra[prog]; extra && b.runners && depth < maxDepth { // also without runnerExtra's options
				if j2 := skipWrapperWith(w, at, true, plainWrappers[prog]); j2 != i && j2 < len(w) && b.spend(len(w)-j2) {
					if h, ok := checkWords(w[j2:], op[j2:], stdin, alt, depth+1, b); ok {
						return h, true
					}
				}
			}
			shell := false // sudo -s or -i: a shell, given no command, reads stdin
			for j := at + 1; prog == "sudo" && j < i; j++ {
				a := w[j]
				if a == "--shell" || a == "--login" || (!strings.HasPrefix(a, "--") && strings.HasPrefix(a, "-") && strings.ContainsAny(a, "si") && !valued[w[j-1]]) {
					shell = true
				}
			}
			if shell && onlyRedirects(w[i:], op[i:]) && depth < maxDepth {
				return checkShell(nil, nil, stdin, alt, depth, b)
			}
			continue
		}
		if _, runner := runnerValued[prog]; (runner || prog == "find") && b.reads() {
			if h, ok, handled := checkRunner(prog, w[i+1:], op[i+1:], stdin, alt, depth, b); handled {
				return h, ok
			}
		}
		if prog == "eval" && depth < maxDepth {
			words := w[i+1:]
			if rest := operands(words, op[i+1:]); len(rest) > 0 && rest[0] == "--" { // eval -- 'bd reclaim': the -- is not part of the text
				words = rest[1:]
			}
			return script([]rune(strings.Join(words, " ")), depth+1, b)
		}
		if (prog == "." || prog == "source") && depth < maxDepth && !b.legacy {
			return dotScript(w[i+1:], op[i+1:], stdin, alt, depth, b)
		}
		if prog == "trap" && depth < maxDepth && !b.legacy { // trap 'bd reclaim' EXIT: the action is a script, read when the signal comes
			rest := operands(w[i+1:], op[i+1:])
			for len(rest) > 0 && rest[0] != "-" && strings.HasPrefix(rest[0], "-") {
				opt := rest[0]
				rest = rest[1:]
				if opt == "--" {
					break
				}
			}
			if len(rest) > 1 { // with no signal, trap prints or resets
				b.fired = true
				return script([]rune(rest[0]), depth+1, b)
			}
			return Hit{}, false
		}
		if shells[prog] && depth < maxDepth {
			return checkShell(w[i+1:], op[i+1:], stdin, alt, depth, b)
		}
		args := operands(w[i+1:], op[i+1:]) // bd 2>/dev/null reclaim
		if prog == "go" {                   // go run ./cmd/bops reap ..., go -C bops run ./cmd/bops ...
			if args, ok := goRunBops(args); ok {
				return checkBops(args, b.cmds)
			}
			return Hit{}, false
		}
		switch prog {
		case "bd":
			if _, only := b.cmds[onlyPersonKey]; only { // a raw claim is no hit here
				return Hit{}, false
			}
			return checkBD(args)
		case "bops":
			return checkBops(args, b.cmds)
		}
		return Hit{}, false
	}
	return Hit{}, false
}

// checkShell reads a shell's arguments (op says which are redirects): with
// -c it checks the command string, its first operand; otherwise, unless a
// script file operand comes first (without -s), it checks the script on its
// stdin. -n, --help and --version run nothing.
func checkShell(args []string, op []bool, stdin, alt []rune, depth int, b *budget) (Hit, bool) {
	opts, cflag, sflag, dup := true, false, false, false
	for j := 0; j < len(args); j++ {
		a := args[j]
		if op[j] { // a here-string is already in stdin
			if t, ok := strings.CutPrefix(redirectOp(a), "<&"); ok { // <&3: stdin is a descriptor opened earlier
				if t == "" && j+1 < len(args) {
					t = args[j+1]
				}
				dup = dup || (t != "" && t != "0" && t != "-")
			}
			if redirectNeedsTarget(a) {
				j++
			}
			continue
		}
		if opts {
			switch {
			case a == "--" || a == "-":
				opts = false
				continue
			case a == "--help" || a == "--version":
				return Hit{}, false
			case a == "--rcfile" || a == "--init-file":
				j++
				continue
			case strings.HasPrefix(a, "--"):
				continue
			case len(a) > 1 && (a[0] == '-' || a[0] == '+'):
				if a[0] == '-' {
					if strings.Contains(a, "n") {
						return Hit{}, false // noexec: reads the script, runs nothing
					}
					cflag = cflag || strings.Contains(a, "c")
					sflag = sflag || strings.Contains(a, "s")
				}
				if last := a[len(a)-1]; last == 'o' || last == 'O' { // -euo pipefail
					j++
				}
				continue
			}
		}
		opts = false
		if cflag && depth < maxDepth {
			return shellScript(a, args[j+1:], op[j+1:], depth, b)
		}
		if !cflag && !b.legacy {
			switch scriptPathKind(a, b) {
			case pathStdin: // bash /dev/stdin: the script is stdin
				b.fired = true
				sflag = true
			case pathFd:
				return fdRejected, true
			}
		}
		if !sflag { // a script file (or -c's string past maxDepth)
			return Hit{}, false
		}
	}
	if cflag {
		return Hit{}, false
	}
	if (dup || b.fdIn) && !b.legacy { // bash <&3, </dev/fd/3: the script is on a descriptor the guard does not follow
		return fdRejected, true
	}
	if stdin == nil {
		return Hit{}, false
	}
	if h, ok := stdinScript(stdin, depth, b); ok {
		return h, true
	}
	if alt != nil { // the other shell's echo or printf output
		return stdinScript(alt, depth, b)
	}
	return Hit{}, false
}

// pathKind is what a file name a shell reads its script from, or a redirect
// reads, names: an ordinary file, the shell's own stdin, or a descriptor
// other than stdin (or a name the guard cannot tell from one).
type pathKind int

const (
	pathFile pathKind = iota
	pathStdin
	pathFd
)

var (
	procFd = regexp.MustCompile(`^/proc/(self|thread-self|[0-9]+)/fd/([0-9]+)$`)
	// relFd is a name inside /dev or /dev/fd, which a cd gets to.
	relFd  = regexp.MustCompile(`^(?:stdin|stdout|stderr|fd/[0-9]+|[0-9]+)$`)
	cdWord = regexp.MustCompile(`\b(?:cd|pushd|chdir)\b`)
	// specialPaths are the names a pattern or an expansion may build one of.
	specialPaths = []string{"/dev/stdin", "/dev/fd/", "/proc/self/fd/", "/proc/thread-self/fd/"}
)

// scriptPathKind reads a file name as bash does, so /dev//stdin and
// /dev/./fd/0 are stdin and /dev//fd/./3 is a descriptor. A name with an
// expansion in it (/dev/stdi?, /dev/fd/$((0))) that may build one of those
// names, and a name inside /dev after a cd (cd /dev; bash stdin), are refused
// as a descriptor where the line has a bd or bops word, since the guard does
// not expand them.
func scriptPathKind(a string, b *budget) pathKind {
	if i := strings.IndexAny(a, "$`?*[{"); i >= 0 {
		if lit := a[:i]; len(lit) >= 2 && lit[0] == '/' && b.hasBops(nil) {
			for _, s := range specialPaths {
				if strings.HasPrefix(s, lit) || strings.HasPrefix(lit, s) {
					return pathFd
				}
			}
		}
		return pathFile
	}
	if a == "" {
		return pathFile
	}
	c := path.Clean(a)
	switch c {
	case "/dev/stdin", "/dev/fd/0", "/proc/self/fd/0", "/proc/thread-self/fd/0":
		return pathStdin
	case "/dev/stdout", "/dev/stderr":
		return pathFd
	}
	if n, ok := strings.CutPrefix(c, "/dev/fd/"); ok && n != "" && strings.Trim(n, "0123456789") == "" {
		return pathFd
	}
	if procFd.MatchString(c) {
		return pathFd
	}
	if relFd.MatchString(c) && b.hasBops(nil) && b.hasCd() {
		return pathFd
	}
	return pathFile
}

// stdinDescriptor reads the redirects of fd 0 in w: whether the last one
// leaves stdin a descriptor the guard does not follow (<&3, <&$fd,
// </dev/fd/3), whether any gives it a source of its own (a descriptor, a file,
// a here-string, <&-), and where the last is.
func stdinDescriptor(w []string, op []bool, b *budget) (desc, own bool, at int) {
	for j := 0; j < len(w); j++ {
		if !op[j] {
			continue
		}
		t := strings.TrimLeft(w[j], "0123456789")
		fd := w[j][:len(w[j])-len(t)]
		needs := redirectNeedsTarget(w[j])
		if fd == "" || fd == "0" {
			switch {
			case strings.HasPrefix(t, "<<<"):
				desc, own, at = false, true, j
			case strings.HasPrefix(t, "<&"):
				target := t[2:]
				if target == "" && j+1 < len(w) {
					target = w[j+1]
				}
				switch target {
				case "0": // <&0 leaves stdin as it is
				case "-":
					desc, own, at = false, true, j
				default:
					desc, own, at = true, true, j
				}
			case strings.HasPrefix(t, "<"):
				target := strings.TrimPrefix(strings.TrimPrefix(t, "<"), ">")
				if target == "" && j+1 < len(w) {
					target = w[j+1]
				}
				switch scriptPathKind(target, b) {
				case pathFd:
					desc, own, at = true, true, j
				case pathFile:
					desc, own, at = false, true, j
				}
			}
		}
		if needs {
			j++
		}
	}
	return desc, own, at
}

// bareExec reports exec with no command, only redirects: they stay in force.
func bareExec(c *simpleCmd) bool {
	rest := operands(c.words, c.redir)
	return len(rest) == 1 && rest[0] == "exec"
}

// nonStraight finds what makes an assignment conditional or not in order: a
// pipe, a list's && or ||, a background &, a subshell or substitution, a
// branch or a loop. A script with one has no variable the guard knows.
// A trap or a function body sets a variable at a time the script's order does
// not say, and a ${t:=x} sets one inside an expansion.
// A backtick leaves the word it is in without its output (a=`echo bd` is
// the word a=), so the value is not the one the assignment gives.
var nonStraight = regexp.MustCompile("[|&(`]|\\b(?:if|then|else|elif|case|while|until|for|select|do|trap|function|coproc|IFS)\\b|\\$\\{[^}]*:?[=+?-]")

// varWriters are the commands that may set a variable beside an assignment.
var varWriters = map[string]bool{"export": true, "declare": true, "typeset": true, "local": true, "readonly": true, "read": true, "unset": true, "mapfile": true, "readarray": true, "getopts": true, "printf": true, "set": true, "eval": true, "source": true, ".": true, "let": true, "shift": true}

// learn notes what c, a command of a script just read, does to the variables
// whose value the guard knows (see budget.vars): a command of nothing but
// assignments with plain text values sets them, in a script with no branch
// to make that conditional, and a command that may set one in a way the guard
// does not read forgets them all.
func (b *budget) learn(c *simpleCmd, straight func() bool) {
	rest := operands(c.words, c.redir)
	if len(rest) == 0 {
		return
	}
	pure := true
	for _, w := range rest {
		pure = pure && isAssignment(w)
	}
	if !pure {
		// A writer behind a prefix (command read t, builtin declare -g t=bd,
		// time read t) or after ! (! t=bd) writes too: any word of the
		// command may be one.
		for _, w := range rest {
			if varWriters[path.Base(w)] || w == "!" || w == "time" {
				b.vars = nil
				break
			}
		}
		return
	}
	for _, w := range rest {
		name, val, _ := strings.Cut(w, "=")
		if base, _, sub := strings.Cut(name, "["); sub || strings.HasSuffix(name, "+") {
			delete(b.vars, strings.TrimSuffix(base, "+")) // a += or a subscript: not a plain value
			continue
		}
		if strings.ContainsAny(val, "$`*?[{~\\") || !straight() {
			delete(b.vars, name)
			continue
		}
		if b.vars == nil {
			b.vars = map[string]string{}
		}
		b.vars[name] = val
	}
}

// hasParam reports that s has a parameter expansion in it ($t, ${t}, $1).
func hasParam(s string) bool {
	for i := 0; i+1 < len(s); i++ {
		if s[i] == '$' {
			c := s[i+1]
			if c == '{' || c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("@*#?-!$", c) >= 0 {
				return true
			}
		}
	}
	return false
}

// expandName is word with each parameter in it replaced by its value, when
// the guard knows every one of them.
func (b *budget) expandName(word string) (string, bool) {
	var out strings.Builder
	for i := 0; i < len(word); i++ {
		if word[i] != '$' {
			out.WriteByte(word[i])
			continue
		}
		j, name := i+1, ""
		if j < len(word) && word[j] == '{' {
			k := strings.IndexByte(word[j:], '}')
			if k < 0 {
				return "", false
			}
			name, j = word[j+1:j+k], j+k+1
		} else {
			k := j
			for k < len(word) && isNameRune(rune(word[k]), k-j) {
				k++
			}
			name, j = word[j:k], k
		}
		v, ok := b.vars[name]
		if !ok || name == "" || !b.spend(len(v)) { // $t$t$t...: each copy of the value is work
			return "", false
		}
		out.WriteString(v)
		i = j - 1
	}
	return out.String(), true
}

// dotScript reads . and source: a script named /dev/stdin is the text on
// stdin, and one on another descriptor is refused, not followed.
func dotScript(args []string, op []bool, stdin, alt []rune, depth int, b *budget) (Hit, bool) {
	rest := operands(args, op)
	if len(rest) > 0 && rest[0] == "--" { // . -- /dev/stdin: the -- ends the options
		rest = rest[1:]
	}
	if len(rest) == 0 {
		return Hit{}, false
	}
	switch kind := scriptPathKind(rest[0], b); {
	case kind == pathStdin && stdin != nil:
		b.fired = true
		if h, ok := stdinScript(stdin, depth, b); ok {
			return h, true
		}
		if alt != nil {
			return stdinScript(alt, depth, b)
		}
	case kind == pathStdin && b.fdIn:
		return fdRejected, true
	case kind == pathFd:
		return fdRejected, true
	}
	return Hit{}, false
}

// shellScript reads the string of a shell's -c as a script, and again with
// its positional parameters in it where the shell has any ($1 in
// sh -c 'bd "$1"' _ reclaim). A shell whose stdin is a descriptor the guard
// does not follow passes it to the commands of the script.
func shellScript(text string, rest []string, op []bool, depth int, b *budget) (Hit, bool) {
	if b.fdIn && !b.legacy {
		saved := b.fdScript
		b.fdScript = true
		defer func() { b.fdScript = saved }()
	}
	if h, ok := script([]rune(text), depth+1, b); ok || b.legacy {
		return h, ok
	}
	if pos := operands(rest, op); len(pos) > 1 { // $0 comes first
		if posOperator.MatchString(text) && b.hasBops(nil) {
			b.nameErr = true // ${1:-}, ${@:2}, ${1/x/y}: a word the guard does not build
		}
		// $@ and $* give every word at each place they stand: the work is
		// their number times the words' length.
		words := 0
		for _, p := range pos[1:] {
			words += len(p)
		}
		n := strings.Count(text, "@") + strings.Count(text, "*")
		if !b.spend(len(text) + n*words) {
			return Hit{}, false
		}
		if sub := positionalScript(text, pos[1:]); sub != text {
			b.fired = true
			return script([]rune(sub), depth+1, b)
		}
	}
	return Hit{}, false
}

// posOperator finds a positional parameter with an operator on it: ${1:-},
// ${@:2}, ${1/x/y}, which positionalScript does not replace.
var posOperator = regexp.MustCompile(`\$\{[0-9@*]+[^0-9@*}]`)

// positionalScript is text with each positional parameter ($1, ${1}, $@, $*)
// in it replaced by the words pos gives it: a quoted one by the word in single
// quotes, an unquoted one by the word as it is when that holds nothing bash
// reads as more than text, and in single quotes otherwise. A parameter in
// single quotes is text and stays.
func positionalScript(text string, pos []string) string {
	var out bytes.Buffer
	quoted := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
	plain := func(s string) string {
		if strings.ContainsAny(s, ";&|<>()$`\\\"'*?[]#~{}!\n") {
			return quoted(s)
		}
		return s
	}
	single, double := false, false
	r := []rune(text)
	for i := 0; i < len(r); i++ {
		c := r[i]
		switch {
		case c == '\\' && !single && i+1 < len(r):
			out.WriteRune(c)
			i++
			out.WriteRune(r[i])
			continue
		case c == '\'' && !double:
			single = !single
		case c == '"' && !single:
			double = !double
		case c == '$' && !single && i+1 < len(r):
			j, name := i+1, ""
			switch {
			case r[j] == '{':
				if k := slices.Index(r[j:min(len(r), j+16)], '}'); k > 0 {
					name, j = string(r[j+1:j+k]), j+k+1
				}
			case r[j] >= '0' && r[j] <= '9', r[j] == '@', r[j] == '*':
				name, j = string(r[j]), j+1
			}
			words := pos // $@ and $*: every word
			switch n, err := strconv.Atoi(name); {
			case name == "@" || name == "*":
			case err == nil && n >= 1:
				words = nil
				if n <= len(pos) {
					words = pos[n-1 : n]
				}
			default:
				out.WriteRune(c)
				continue
			}
			// "$1" and "$@" alone in their quotes become the words quoted.
			if double && bytes.HasSuffix(out.Bytes(), []byte(`"`)) && j < len(r) && r[j] == '"' {
				out.Truncate(out.Len() - 1)
				if name == "*" {
					words = []string{strings.Join(words, " ")}
				}
				for k, p := range words {
					if k > 0 {
						out.WriteByte(' ')
					}
					out.WriteString(quoted(p))
				}
				i, double = j, false
				continue
			}
			for k, p := range words {
				if k > 0 {
					out.WriteByte(' ')
				}
				if double {
					p = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", `\$`, "`", "\\`").Replace(p)
					out.WriteString(p)
				} else {
					out.WriteString(plain(p))
				}
			}
			i = j - 1
			continue
		}
		out.WriteRune(c)
	}
	return out.String()
}

// xargsReplace reads xargs -I R (or -i, --replace) with its stdin known:
// each line of it replaces R in the command's words, and the command is read
// as it then is. The first hit of any line is the hit.
func xargsReplace(w []string, op []bool, i int, stdin, alt []rune, depth int, b *budget) (Hit, bool) {
	end := skipWrapper(w, i, b.runners)
	valued, _ := wrapperOpts("xargs", b.runners)
	repl := ""
	var seps []string // what -0 and -d split an item at, beside the newline
	for j := i + 1; j < end; j++ {
		a := w[j]
		switch {
		case op[j]:
			if redirectNeedsTarget(a) {
				j++
			}
		case a == "--replace":
			repl = "{}"
		case strings.HasPrefix(a, "--replace="):
			repl = strings.TrimPrefix(a, "--replace=")
		case a == "--null":
			seps = append(seps, "\x00", `\0`)
		case strings.HasPrefix(a, "--delimiter="):
			seps = append(seps, xargsDelim(strings.TrimPrefix(a, "--delimiter=")))
		case len(a) > 1 && a[0] == '-' && a[1] != '-':
			// A bundle of short options (-0I{}): the first that takes a value
			// takes the rest of the word, or the next word.
		bundle:
			for k := 1; k < len(a); k++ {
				val := a[k+1:]
				take := func() string {
					if val == "" && j+1 < end {
						j++
						val = w[j]
					}
					return val
				}
				switch a[k] {
				case '0':
					seps = append(seps, "\x00", `\0`)
				case 'I', 'J':
					repl = take()
					break bundle
				case 'i':
					if repl = val; repl == "" {
						repl = "{}"
					}
					break bundle
				case 'd':
					seps = append(seps, xargsDelim(take()))
					break bundle
				default:
					if valued["-"+string(a[k])] {
						take()
						break bundle
					}
				}
			}
		}
	}
	if repl == "" || end >= len(w) {
		return Hit{}, false
	}
	b.fired = true
	for _, text := range [][]rune{stdin, alt} {
		if !b.spend(len(text) * (1 + len(seps))) {
			return fdRejected, true // more text than is read: refused, as past xargsMaxLines
		}
		all, tooMany := xargsItems(string(text), seps)
		if tooMany {
			return fdRejected, true
		}
		for n, item := range all {
			if len(seps) == 0 {
				item = strings.TrimLeft(item, " \t")
			}
			if item == "" {
				continue
			}
			if n >= xargsMaxLines {
				return fdRejected, true
			}
			// xargs takes quotes and backslashes out of the items it reads
			// (not with -0 or -d); both the item and what it makes of it are read.
			lines := []string{item}
			if len(seps) == 0 && strings.ContainsAny(item, `'"\`) {
				for _, inQuotes := range []bool{false, true} {
					if s, ok := xargsUnquote(item, inQuotes); ok && !slices.Contains(lines, s) {
						lines = append(lines, s)
					}
				}
			}
			for _, line := range lines {
				if !b.spend(len(line) + len(w)) {
					return Hit{}, false
				}
				nw := make([]string, len(w)-end)
				for k, x := range w[end:] {
					nw[k] = x
					if !op[end+k] {
						nw[k] = strings.ReplaceAll(x, repl, line)
					}
				}
				if h, ok := checkWords(nw, op[end:], nil, nil, depth+1, b); ok {
					return h, true
				}
			}
		}
	}
	return Hit{}, false
}

// xargsDelim is the delimiter -d names: a character, or one of the escapes
// xargs knows.
func xargsDelim(s string) string {
	switch s {
	case `\n`:
		return "\n"
	case `\t`:
		return "\t"
	case `\0`:
		return "\x00"
	case `\\`:
		return `\`
	}
	return s
}

// xargsItems is text split into the items xargs reads: its lines, and the
// pieces of each at the separators -0 and -d give. Both are kept, since the
// guard does not know where the text is cut.
// Each distinct separator splits once, and more than 8 times xargsMaxLines
// items is too many to read: it reports so, and the caller refuses.
func xargsItems(text string, seps []string) (items []string, tooMany bool) {
	items = strings.Split(text, "\n")
	done := map[string]bool{}
	for _, s := range seps {
		if s == "" || s == "\n" || done[s] {
			continue
		}
		done[s] = true
		n := len(items)
		for _, item := range items[:n] {
			if strings.Contains(item, s) {
				items = append(items, strings.Split(item, s)...)
				if len(items) > 8*xargsMaxLines {
					return items, true
				}
			}
		}
	}
	return items, len(items) > 8*xargsMaxLines
}

// xargsUnquote is item as xargs reads it without -0 or -d: a quoted part
// without its quotes, a backslash outside quotes dropped (inside them too, as
// some xargs do, when inQuotes), and false for a quote that never closes,
// where xargs stops.
func xargsUnquote(item string, inQuotes bool) (string, bool) {
	var out strings.Builder
	for i := 0; i < len(item); i++ {
		switch c := item[i]; c {
		case '\\':
			if i++; i >= len(item) {
				return "", false
			}
			out.WriteByte(item[i])
		case '\'', '"':
			k := strings.IndexByte(item[i+1:], c)
			if k < 0 {
				return "", false
			}
			seg := item[i+1 : i+1+k]
			if inQuotes {
				seg = strings.NewReplacer(`\\`, `\`, `\"`, `"`, `\'`, `'`, `\ `, ` `).Replace(seg)
			}
			out.WriteString(seg)
			i += k + 1
		default:
			out.WriteByte(c)
		}
	}
	return out.String(), true
}

// stdinScript reads text, a shell's stdin, as its script. A shell reads a
// given stdin once: a group's many shells, or a pipe's, share one text,
// which the first that reads it consumes.
func stdinScript(text []rune, depth int, b *budget) (Hit, bool) {
	if len(text) > 0 {
		key := stdinKey{&text[0], len(text)}
		if b.readStdin[key] {
			return Hit{}, false
		}
		if b.readStdin == nil {
			b.readStdin = map[stdinKey]bool{}
		}
		b.readStdin[key] = true
	}
	return script(text, depth+1, b)
}

// stdinKey names a stdin text by where it lies in memory: a heredoc body is
// a view of the command, the same for each command it is handed to.
type stdinKey struct {
	start *rune
	n     int
}

// checkBD reads bd's arguments: global flags, then the subcommand. A call
// asking for help runs nothing and is never a hit.
func checkBD(args []string) (Hit, bool) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if a == "--help" || a == "-h" {
			return Hit{}, false
		}
		if takesValue(a) && i+1 < len(args) { // --notes -h: the word is its value, not help (bd update x --notes -h --claim claims)
			i++
		}
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") {
			if bdValued[a] {
				i++
			}
			continue
		}
		switch a {
		case "reclaim":
			return reclaim, true
		case "update":
			if hasClaim(args[i+1:]) {
				return updateClaim, true
			}
		case "ready":
			if hasClaim(args[i+1:]) {
				return readyClaim, true
			}
		}
		return Hit{}, false
	}
	return Hit{}, false
}

// hasClaim reports a --claim flag that is not explicitly false.
func hasClaim(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return false
		}
		if takesValue(a) && i+1 < len(args) && args[i+1] == "--" {
			i++ // --notes -- --claim: the -- is the flag's value, not the end of the flags
			continue
		}
		if a == "--claim" {
			return true
		}
		if v, ok := strings.CutPrefix(a, "--claim="); ok {
			switch strings.ToLower(v) {
			case "false", "0", "f":
				continue
			}
			return true
		}
	}
	return false
}

// goRunValued are the go run (build) flags that take a separate value word.
var goRunValued = map[string]bool{"-C": true, "-o": true, "-p": true, "-asmflags": true, "-buildmode": true, "-compiler": true, "-gccgoflags": true, "-gcflags": true, "-installsuffix": true, "-ldflags": true, "-mod": true, "-modfile": true, "-overlay": true, "-pgo": true, "-pkgdir": true, "-tags": true, "-toolexec": true, "-exec": true, "-covermode": true, "-coverpkg": true}

// goRunBops reads go's arguments (after any -C <dir>): for go run of a bops
// command, it returns the arguments go run passes it. The package counts
// when its last path element, any @version dropped, is bops, or when it is
// . or .go files, whose directory is not known: checkBops then still needs
// a bops command as the first argument.
func goRunBops(args []string) ([]string, bool) {
	for len(args) > 0 { // -C dir, -C=dir, --C dir, --C=dir
		c := strings.TrimPrefix(strings.TrimPrefix(args[0], "-"), "-")
		if c == args[0] || (c != "C" && !strings.HasPrefix(c, "C=")) {
			break
		}
		if c == "C" {
			if len(args) < 2 {
				return nil, false
			}
			args = args[1:]
		}
		args = args[1:]
	}
	if len(args) == 0 || args[0] != "run" {
		return nil, false
	}
	args = args[1:]
	for j := 0; j < len(args); j++ {
		a := args[j]
		if strings.HasPrefix(a, "-") {
			flag, _, _ := strings.Cut(strings.TrimLeft(a, "-"), "=")
			if flag == "n" { // prints the commands, runs nothing
				return nil, false
			}
			if goRunValued["-"+strings.TrimLeft(a, "-")] {
				j++
			}
			continue
		}
		if strings.HasSuffix(a, ".go") {
			for j < len(args) && strings.HasSuffix(args[j], ".go") {
				j++
			}
			return args[j:], true
		}
		pkg, _, _ := strings.Cut(a, "@")
		if pkg == "." || path.Base(pkg) == "bops" {
			return args[j+1:], true
		}
		return nil, false
	}
	return nil, false
}

// bopsCmd is what checkBops needs to know of one bops command, read from
// the manifest (commands.json), so an argument or command marked later is
// covered without a change here.
type bopsCmd struct {
	valued     map[string]bool // flags that take a value: every non-bool argument with a flag
	personOnly []string        // arguments marked agents "none", sorted (all bools, as the manifest requires)
	idArg      bool            // the command takes a bead id
	realRun    *Hit            // agents "preview": its real run is refused, unless excluded
}

// realRunAllowed are the preview-only commands whose real run the guard
// does not refuse: sweep's may be a scheduled job's or orchestrator's, at
// the CLI (PROCESS §12).
var realRunAllowed = map[string]bool{"sweep": true}

// bopsCommands reads the embedded manifest once, for Check and Inspect;
// bops guard passes the manifest it already parsed (InspectManifest). The
// binary refuses to run with an invalid one, so this cannot fail where it
// matters; if it did, no bops command would be a hit (the guard fails open).
var bopsCommands = sync.OnceValue(func() map[string]bopsCmd {
	m, err := manifest.Parse(bops.ManifestJSON)
	if err != nil {
		return nil
	}
	return commandsOf(m)
})

// commandsOf builds checkBops's table from m.
func commandsOf(m *manifest.Manifest) map[string]bopsCmd {
	out := map[string]bopsCmd{}
	for i := range m.Commands {
		c := &m.Commands[i]
		bc := bopsCmd{valued: map[string]bool{}}
		for _, an := range c.ArgNames() {
			a := c.Args[an]
			if an == "id" {
				bc.idArg = true
			}
			if f := a.Flag(an); f != "" && a.Type != "bool" {
				bc.valued[f] = true
			}
			if a.PersonOnly() {
				bc.personOnly = append(bc.personOnly, an)
			}
		}
		if c.PreviewOnly() && !realRunAllowed[c.Name] {
			bc.realRun = &Hit{
				Matched: "bops " + c.Name + " --dry-run=false",
				Why:     "is a person's to run, not an agent's: agents only preview " + c.Name + " (PROCESS §12)",
				Use:     "bops " + c.Name + " (a preview), then hand a person the real-run command it lists",
				Preview: c.Name,
			}
		}
		out[c.Name] = bc
	}
	return out
}

// personOnlyHit is the refusal of an agent passing argument an of command
// name, which the manifest leaves to a person (agents "none").
func personOnlyHit(name, an string, idArg bool) Hit {
	run := "bops " + name
	if idArg {
		run += " <id>"
	}
	return Hit{
		Matched: "bops " + name + " --" + an,
		Why:     "is a person's to run, not an agent's: agents never pass --" + an + " (PROCESS §12)",
		Use:     "tell a person; they run " + run + " --" + an,
		Arg:     an,
	}
}

// checkBops reads bops's arguments. Two things are hits, both a person's
// to run (PROCESS §12): an argument the manifest marks agents "none" (claim
// --force) set true, and a real run of a command it marks agents "preview"
// (reap, gc; not sweep, see realRunAllowed). The subcommand is the first
// word (bops has no global flags). The flags are read as Go's flag package
// reads them, the last of each winning, with the manifest saying which
// take a value. It differs in ways that each refuse more, never a literal
// preview or an unforced claim: it reads on past an operand (a usage error
// for reap and gc; claim reads flags after its id); `--` makes only the
// next word an operand, as claim's parse does (for reap and gc the rest is
// a usage error); any value but one strconv.ParseBool reads (true for
// --dry-run, false for a person-only flag) counts, as the MCP tool reads
// it, so an unexpanded variable (--dry-run=$DRY, --force=$F), which may be
// harmless at run time, is refused; --dry-run followed by a false word
// (`--dry-run false`, which the flag package reads as --dry-run=true and an
// operand, a usage error) is a real run, since it is one in intent; and a
// person-only flag followed by a false word (`--force false`) is set, as
// the flag package reads it. The min_bops gate (gateKind) reads the same
// values but no precedence: any false --dry-run makes it a write. A call
// asking for help runs nothing.
func checkBops(args []string, cmds map[string]bopsCmd) (Hit, bool) {
	if len(args) == 0 {
		return Hit{}, false
	}
	c, ok := cmds[args[0]]
	if !ok {
		return Hit{}, false
	}
	real := false
	set := map[string]bool{} // person-only flags, by the last value given
	for i := 1; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			i++ // the next word is an operand
			continue
		}
		name, ok := strings.CutPrefix(a, "--")
		if !ok {
			name, ok = strings.CutPrefix(a, "-")
		}
		if !ok || name == "" {
			continue // an operand
		}
		name, val, hasVal := strings.Cut(name, "=")
		switch {
		case name == "h" || name == "help":
			return Hit{}, false
		case c.valued[name] && !hasVal:
			i++ // its value, whatever it looks like
		case slices.Contains(c.personOnly, name):
			b, err := strconv.ParseBool(val)
			set[name] = !hasVal || err != nil || b
		case c.realRun == nil || name != "dry-run": // any other flag
		case hasVal:
			b, err := strconv.ParseBool(val)
			real = err != nil || !b
		default:
			real = false
			if i+1 < len(args) {
				if b, err := strconv.ParseBool(args[i+1]); err == nil && !b {
					real = true
					i++
				}
			}
		}
	}
	for _, an := range c.personOnly {
		if set[an] {
			return personOnlyHit(args[0], an, c.idArg), true
		}
	}
	if real {
		return *c.realRun, true
	}
	return Hit{}, false
}

// isAssignment reports that w is name=..., name+=..., name[sub]=... or
// name[sub]+=...: a word bash takes as an assignment before a command.
func isAssignment(w string) bool {
	r := []rune(w)
	n := 0
	for n < len(r) && isNameRune(r[n], n) {
		n++
	}
	if n == 0 {
		return false
	}
	if n < len(r) && r[n] == '[' {
		if n = bracketEnd(r, n); n >= len(r) {
			return false
		}
		n++
	}
	if n < len(r) && r[n] == '+' {
		n++
	}
	return n < len(r) && r[n] == '='
}

// isName reports that s is a shell variable name.
func isName(s string) bool {
	for i, r := range s {
		if !isNameRune(r, i) {
			return false
		}
	}
	return s != ""
}

func isNameRune(r rune, i int) bool {
	return r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (i > 0 && r >= '0' && r <= '9')
}

func isRedirect(w string) bool {
	t := redirectOp(w)
	return strings.HasPrefix(t, "<") || strings.HasPrefix(t, ">") || strings.HasPrefix(t, "&>")
}

// redirectOp is w without the file descriptor that may come before a
// redirect's operator: its digits (2>), or a {name} (bash's {fd}>f, which
// opens a descriptor and names it fd).
func redirectOp(w string) string {
	if rest, ok := strings.CutPrefix(w, "{"); ok {
		if name, after, ok := strings.Cut(rest, "}"); ok && isName(name) {
			return after
		}
	}
	return strings.TrimLeft(w, "0123456789")
}

// fdName reports that w is a {name}, the descriptor of a redirect written
// before its operator.
func fdName(w string) bool {
	name, ok := strings.CutPrefix(w, "{")
	if ok {
		name, ok = strings.CutSuffix(name, "}")
	}
	return ok && isName(name)
}

// fdOperatorGoesOn reports that c, a < or > rune, is part of the operator of
// the redirect cur begins: cur is a {name}, or a {name} and an operator that
// c makes a longer one ({fd}>>f, {fd}<>f).
func fdOperatorGoesOn(cur string, c rune) bool {
	if fdName(cur) {
		return true
	}
	rest, ok := strings.CutPrefix(cur, "{")
	if !ok {
		return false
	}
	name, op, ok := strings.Cut(rest, "}")
	if !ok || !isName(name) {
		return false
	}
	switch op {
	case "<":
		return c == '<' || c == '>'
	case ">":
		return c == '>'
	}
	return false
}

// redirectNeedsTarget reports a redirect operator with its target in the
// next word: `>`, `2>>` or `>|`, but not `>out`, `2>&1` or `>&-`.
func redirectNeedsTarget(w string) bool {
	t := strings.TrimLeft(redirectOp(w), "&<>|")
	return t == ""
}

// simpleCmd is one simple command: its words, which of them are redirect
// operators, the text on its standard input (nil when none; scan sets a
// heredoc body, check a here-string, a group's stdin or what the stage
// before it writes), how many words came before the heredoc, and the
// command it pipes into. A ( ) or { } group is one too, listed before the
// commands in it: its words are the redirects after it, and its stdin is
// theirs.
type simpleCmd struct {
	words    []string
	redir    []bool // redir[j]: words[j] is a redirect, not quoted text that looks like one
	stdin    []rune
	stdinAt  int
	alt      []rune       // the other shell's version of what the stage before writes, when it differs
	altWords []string     // words with bash's output of a substitution in place of zsh's, when they differ
	spliced  []int        // per word, the bytes substitutions' output put there; nil for none
	next     *simpleCmd   // the command it pipes into
	piped    bool         // a pipe feeds its stdin
	level    int          // the nesting level it was read at: a script it runs is one down
	group    bool         // a ( ) or { } group
	members  []*simpleCmd // a group's commands
	// fd: its stdin is a descriptor the guard does not follow. fdIn and ownIn
	// come from its own redirects, inheritFd and pipeFd from the group it is
	// in and the stage before it (see pipeStdin).
	fd, fdIn, ownIn, inheritFd, pipeFd bool
}

// simpleCommands splits r into its simple commands. Quotes group words; an
// unquoted ; & | ( ) ` or newline ends a command; a heredoc body is not read
// as commands but kept as its command's stdin (fd 0 only), with the
// command substitutions of an unquoted body appended; a << inside (( )) is a
// shift. A command substitution inside double quotes is read by the same
// rules up to its closing ) or `, and its commands are appended; when the
// guard knows its output (subOutput), that is the text it puts in the word.
// In the inline reading (see inspect) an unquoted one (or a $(( )))
// outside an array is read up to its closing rune at the same level, and
// the word goes on after it with none of its output, so a leading
// assignment that holds one stays the prefix of its command; the other
// readings end the command at it.
func simpleCommands(r []rune, b *budget) []*simpleCmd {
	// A script is a shell of its own: shopt is not inherited.
	saved := b.shopt
	b.shopt = false
	defer func() { b.shopt = saved }()
	cmds, _ := scan(r, 0, 0, 0, b)
	return cmds
}

// setsExtglob reports what a simple command does to extglob: 1 for shopt -s
// extglob, 2 for shopt -u extglob, 0 for anything else.
func setsExtglob(w []string) int {
	i := 0
	for i < len(w) && (w[i] == "builtin" || w[i] == "command") {
		i++
	}
	if i >= len(w) || w[i] != "shopt" {
		return 0
	}
	set, unset, named := false, false, false
	flags := true // shopt's options come first; a name ends them
	for _, a := range w[i+1:] {
		switch {
		case flags && a == "--":
			flags = false
		case flags && len(a) > 1 && a[0] == '-' && strings.Trim(a[1:], "pqsuo") == "":
			set = set || strings.ContainsRune(a, 's')
			unset = unset || strings.ContainsRune(a, 'u')
		case a == "extglob":
			flags, named = false, true
		default:
			flags = false
		}
	}
	switch {
	case named && set && !unset:
		return 1
	case named && unset && !set:
		return 2
	}
	return 0
}

// maxNest bounds command substitutions nested in expanded text (double
// quotes or an unquoted heredoc body); past it a substitution is read as
// quoted text. It bounds the unquoted ones the inline reading reads inside
// their word too; past it such a one ends the command, as in the other
// readings.
const maxNest = 16

// openGroup is a group scan has read the start of: ( or {.
type openGroup struct {
	g    *simpleCmd
	kind rune
}

// scan reads r from start. With stop set to ')' or '`', it returns at the
// unquoted stop rune that closes a substitution opened in expanded text,
// with the index of that rune; otherwise it reads to the end and returns
// len(r). Past the hard budget, it returns what it read in full, without
// the command it was in (or the one a cut substitution was in).
func scan(r []rune, start int, stop rune, nest int, b *budget) ([]*simpleCmd, int) {
	var (
		cmds      []*simpleCmd
		cmd       *simpleCmd // the command being read, once a heredoc names it, or the group just closed
		pipeFrom  *simpleCmd // the command whose | waits for its next stage
		words     []string
		redir     []bool
		cur       bytes.Buffer
		inWord    bool
		subEnd    = -1      // the index just past the last inline substitution; a # there is in its word
		quotedAt  = -1      // where the word's first quoted or escaped text starts in cur; -1 for none
		raw       rune      // the last rune written unquoted, 0 after quoted text
		heredocs  []heredoc // pending: their bodies start at the next newline
		parens    []byte    // open: 'a' (( )), 's' $( ), 'p' ( ), 'q' <( ) or >( ), 'r' an array, 't' backticks (the earlier reading)
		arith     int       // how many of parens are arithmetic
		groups    []openGroup
		braces    int         // how many of groups are { }
		params    int         // unquoted ${ or $[ open in the innermost of parens (or none)
		asave     []int       // the arith count a $( ) frame in (( )) suspended, one per parens entry
		pstack    []int       // params of each frame around it, one per parens entry
		pall      int         // unquoted ${ or $[ open in all frames
		popen     []rune      // their openers, { or [, innermost last
		again     []heredoc   // bodies read inside an array, read again after it
		restRead  bool        // the rest after such an array was expanded: later rests are part of it
		restText  []rune      // that rest as an unquoted body reads it, made once a scan
		hmax      int         // the deepest depth among heredocs
		deep      int         // how many of parens are $( ), <( ), >( ) or (( ))
		pgroups   int         // how many of groups are ( )
		opOnly    = true      // cur holds only unquoted fd digits and redirect runes
		lead      = true      // every word of the command so far may come before { or }
		alts      []altSplice // where bash's output of a substitution differs from zsh's
		spliced   []altSplice // the words' substitutions' output: word and n only
		egNext    int         // a shopt on this line to take effect at its newline: 1 sets extglob, 2 unsets it (see setsExtglob)
		cdepth    int         // if, while, until, for, select and case open at the script's top level
		subParens int         // len(parens) where the sub-counted [ opened
		sub       int         // open [ of a command-position name[ ... ] word: bash reads it as one word, so a << in it is no heredoc
		subAt     int         // where in the word that outermost [ is
		eg        int         // open ( of an extglob pattern (@( ) with extglob on): bash reads it to its ) as part of one word
		cstack    []byte      // the inline reading of a $( ): each open case, 'p' while it reads patterns and 'c' its commands
		cwait     int         // after case: 1 for its word, 2 for the in
	)
	b.scans++
	defer func() { b.scans-- }()
	if b.arith { // the text of a $(( )) read inside its word (see b.arith)
		arith, b.arith = 1, false
	}
	// fb is the index in parens of a $( ) frame read as the first reading
	// reads it, after its inline read left a heredoc pending (see
	// b.pending); while it is open b.reread counts it. skip is the rune
	// where that frame, or such backtick text, opens.
	fb, skip := -1, -1
	defer func() {
		b.pending, b.carry = len(heredocs) > 0, heredocs
		if fb >= 0 { // returned with the frame open
			b.reread--
		}
	}()
	add := func(c *simpleCmd) {
		c.level = b.level
		cmds = append(cmds, c)
		if pipeFrom != nil && pipeFrom != c {
			pipeFrom.next, c.piped = c, true
			pipeFrom = nil
		}
		if n := len(groups); n > 0 {
			groups[n-1].g.members = append(groups[n-1].g.members, c)
		}
	}
	open := func(kind rune) {
		g := &simpleCmd{group: true}
		add(g)
		groups = append(groups, openGroup{g, kind})
		if kind == '{' {
			braces++
		} else {
			pgroups++
		}
	}
	closeGroup := func(kind rune) *simpleCmd { // the innermost open group of kind, or nil
		if (kind == '{' && braces == 0) || (kind == '(' && pgroups == 0) {
			return nil // none open: no walk
		}
		for k := len(groups) - 1; k >= 0; k-- {
			if groups[k].kind == kind {
				g := groups[k].g
				for _, o := range groups[k:] {
					if o.kind == '{' {
						braces--
					} else {
						pgroups--
					}
				}
				groups = groups[:k]
				return g
			}
		}
		return nil
	}
	endWord := func() {
		if inWord {
			w := cur.String()
			bare := quotedAt < 0
			start := bare && lead && cmd == nil // a keyword's place
			switch {
			case start && w == "{":
				words, redir, alts, spliced = nil, nil, nil, nil // then { ...: the keywords before it run nothing
				open('{')
			case bare && lead && w == "}" && braces > 0 && (cmd == nil || (cmd.group && len(words) == 0)):
				if len(words) > 0 { // fi }: the words before it end a command in the group
					add(&simpleCmd{words: words, redir: redir})
					words, redir, alts, spliced = nil, nil, nil, nil
				}
				cmd = closeGroup('{') // the redirects after it are the group's
			default:
				if b.inline && stop == ')' { // a case pattern's ) does not close the $( ) (see inPattern)
					switch {
					case cwait == 1:
						cwait = 2
					case cwait == 2 && w == "in":
						cwait = 0
						cstack = append(cstack, 'p')
					case bare && lead && w == "case":
						cwait = 1
					case bare && len(words) == 0 && w == "esac" && len(cstack) > 0:
						cstack = cstack[:len(cstack)-1]
					}
				}
				if bare && lead && b.scans == 1 { // the script's own compound commands
					switch w {
					case "if", "while", "until", "for", "select", "case":
						cdepth++
					case "fi", "done", "esac":
						cdepth = max(cdepth-1, 0)
					}
				}
				words = append(words, w)
				// A redirect's operator is unquoted; its target may be quoted.
				redir = append(redir, isRedirect(w) && (bare || quotedAt > len(w)-len(redirectOp(w))))
				lead = lead && (keywords[w] || compoundEnds[w])
			}
			cur.Reset()
			inWord = false
			quotedAt = -1
			opOnly = true
		}
		raw = 0
	}
	current := func() *simpleCmd {
		if cmd == nil {
			cmd = &simpleCmd{}
		}
		return cmd
	}
	endCmd := func() {
		endWord()
		if sub > 0 && !b.earlier && !b.legacy {
			sub = 0 // a subscript left open does not reach the next command
		}
		eg = 0 // nor does a pattern
		switch {
		case cmd != nil && cmd.group:
			// `{ bash; } <<<"$(echo 'x\c')"`: bash's words of the group's redirects.
			if alts != nil || cmd.altWords != nil {
				if cmd.altWords == nil {
					cmd.altWords = slices.Clone(cmd.words)
				}
				if alts != nil {
					cmd.altWords = append(cmd.altWords, spliceAlts(words, alts)...)
				} else {
					cmd.altWords = append(cmd.altWords, words...)
				}
			}
			cmd.words = append(cmd.words, words...)
			cmd.redir = append(cmd.redir, redir...)
		case len(words) > 0:
			if b.scans == 1 && len(parens) == 0 && pgroups == 0 {
				if v := setsExtglob(words); v != 0 {
					egNext = v
				}
			}
			c := current()
			c.words, c.redir = words, redir
			if alts != nil {
				c.altWords = spliceAlts(words, alts)
			}
			if spliced != nil {
				c.spliced = make([]int, len(words))
				for _, sp := range spliced {
					if sp.word < len(words) {
						c.spliced[sp.word] += sp.n
					}
				}
			}
			add(c)
		}
		words, redir, alts, spliced = nil, nil, nil, nil
		lead = true
		cmd = nil
	}
	write := func(c rune) {
		if !strings.ContainsRune("0123456789&<>|", c) {
			opOnly = false
		}
		cur.WriteRune(c)
		inWord = true
		raw = c
	}
	quoted := func() { // quoted or escaped text follows in the word
		opOnly = false
		if quotedAt < 0 {
			quotedAt = cur.Len()
		}
		inWord = true
	}
	dropDollar := func() { // the $ before $'...' or $"..." is not part of the word
		cur.Truncate(cur.Len() - 1) // one byte: raw == '$' means it was the last write
	}
	inArray := func() bool { return len(parens) > 0 && (parens[len(parens)-1] == 'r' || parens[len(parens)-1] == 'R') }
	// inPattern reports that the inline reading of a $( ) is reading a case
	// pattern, whose ) ends the pattern, not the substitution (the esac
	// being read is not one).
	inPattern := func() bool {
		return len(cstack) > 0 && cstack[len(cstack)-1] == 'p' && len(parens) == 0 &&
			!(len(words) == 0 && inWord && quotedAt < 0 && cur.String() == "esac")
	}
	// nameSub reports that the substitution the inline reading has just read
	// (a backtick text if tick, else a $( ) whose closing rune is r[end]) builds
	// the name of the command it is in, and that the guard cannot rule bd
	// and bops out of it (see budget.nameErr): the whole word is the
	// substitution and the guard knows its output, which names one; or it
	// does not know it, or the word has more in it, and the line has a bd or
	// bops word. So $(which go) test is allowed, and x=$(pwd) $(echo bd)
	// reclaim is not.
	nameSub := func(tick bool, end int, sub []*simpleCmd) bool {
		prefix := cur.String()
		if !tick {
			prefix = strings.TrimSuffix(prefix, "$")
		}
		if isAssignment(prefix) || strings.Contains(prefix, "[") && isName(prefix[:strings.IndexByte(prefix, '[')]) {
			return false // the value of an assignment, or an assignment's subscript
		}
		if !b.spend(len(words) + 1) { // the loop below reads every word, for each substitution
			return true
		}
		after := false   // the word is a redirect's target
		wrapped := false // a wrapper or runner came before: its arguments may hold the command (sudo $(echo bd) reclaim)
		fn := false      // the word before is function or coproc: this one names it
		for k, w := range words {
			if fn {
				fn = false
				continue
			}
			_, wrapper := plainWrappers[path.Base(w)]
			_, runner := runnerValued[path.Base(w)]
			runner = runner || w == "eval" || w == "time" || w == "find" // their arguments are a command too (find -exec $(echo bd) reclaim \;)
			switch {
			case after:
				after = false
			case redir[k]:
				after = redirectNeedsTarget(w)
			case w == "time" && !wrapped: // a keyword with options (time -p)
				wrapped = true
			case (w == "function" || w == "coproc") && !wrapped:
				fn = true
			case isAssignment(w) || keywords[w] || compoundEnds[w]:
			case wrapped:
			case wrapper || runner:
				wrapped = true
			default:
				return false // an argument
			}
		}
		if after {
			return false
		}
		next := skipJoin(r, end+1)
		whole := next >= len(r) || strings.ContainsRune(wordEnds, r[next])
		// A known output that still has an expansion, a glob or a ~ in it is
		// text the shell expands again ($(echo $X)), so it is not known.
		if out, alt := subOutput(sub, b.runners, &b.differ, b); out != nil && !strings.ContainsAny(string(out)+string(alt), "$`*?[~\\{}") {
			// A known output: the word names bd or bops if the output alone
			// does, or with the plain text round it ($(echo b)d, b$(echo d)).
			if prefix == "" && whole {
				// A shell or a wrapper it names runs the bd on the line
				// ($(echo sh) -c 'bd reclaim'), so only a plain program is ruled out.
				return namesBops(out) || namesBops(alt) || (namesRunner(out) || namesRunner(alt)) && b.hasBops(r)
			}
			next = min(next, len(r))
			tail := next
			for tail < len(r) && !strings.ContainsRune(wordEnds+"$`'\"\\{}[]*?~#", r[tail]) {
				tail++
			}
			if !b.spend(len(prefix) + tail - next) { // the word is read again for each substitution in it
				return true
			}
			if tail < len(r) && strings.ContainsRune("$`'\"\\{", r[tail]) {
				return true // more is glued on that bash expands or unquotes ($(echo b)$(echo d), $(echo b)'d'): the name is its to build
			}
			if tail >= len(r) || strings.ContainsRune(wordEnds, r[tail]) {
				text := strings.TrimRight(string(out), "\n")
				altText := strings.TrimRight(string(alt), "\n")
				if namesBops([]rune(prefix+text+string(r[next:tail]))) || alt != nil && namesBops([]rune(prefix+altText+string(r[next:tail]))) {
					return true
				}
			}
		}
		return b.hasBops(r)
	}
	// split marks the array being read ('R'): a substitution among its words
	// ended the command the array's name started, so the words after the
	// array are a command of their own (see closeSplit).
	split := func() {
		if inArray() && !b.legacy {
			parens[len(parens)-1] = 'R'
		}
	}
	// push and pop open and close a frame in parens. bash reads a pending
	// heredoc body only at a newline outside every $( ), <( ), >( ), (( )),
	// ${ } and $[ ] opened after it: depth counts those.
	push := func(k byte) {
		parens = append(parens, k)
		pstack = append(pstack, params)
		params = 0
		asave = append(asave, 0)
		if k == 's' && arith > 0 && !b.earlier && !b.legacy {
			// a $( ) in (( )) is a script of its own, where an array is
			// an array and << a heredoc: (($(a=((' ends at the error
			asave[len(asave)-1] = arith
			arith = 0
			b.fired = true
		}
		if k == 's' || k == 'q' || k == 'a' {
			deep++
		}
	}
	pop := func() {
		n := len(parens) - 1
		if k := parens[n]; k == 's' || k == 'q' || k == 'a' {
			deep--
		}
		parens = parens[:n]
		if fb >= n { // the frame read again is closed
			fb = -1
			b.reread--
		}
		pall -= params
		popen = popen[:len(popen)-params]
		params = pstack[n]
		pstack = pstack[:n]
		if asave[n] > 0 {
			arith = asave[n]
		}
		asave = asave[:n]
	}
	depth := func() int { return deep + pall }
	isHeredoc := func(i int) bool { // << but not <<<
		return r[i] == '<' && i+1 < len(r) && r[i+1] == '<' && (i+2 >= len(r) || r[i+2] != '<')
	}
	// bodies reads the bodies of the pending heredocs, which start at pos,
	// the rune after a newline, and gives their owners their stdin: it
	// returns where the line after them starts, and false past the hard
	// budget.
	bodies := func(pos int) (int, bool) {
		// Inside $( ), a closing line may go on with the ) that closes it
		// (`EOF)`). Inside an array, open in this scan or not, ) closes
		// nothing. Backtick text is read cut (see ticksEnd), so a body in it
		// ends where the text does; the earlier reading reads it in line,
		// where a closing line may go on with the backtick (EOF`).
		closer := stop
		at := depth()
		if n := len(parens); inArray() {
			closer = 0
		} else if n > 0 && (parens[n-1] == 's' || parens[n-1] == 'q') {
			closer = ')'
		} else if n > 0 && parens[n-1] == 't' {
			closer = '`'
		}
		if !b.earlier && hmax < at { // every pending heredoc was opened outside a substitution this newline is in
			return pos, true
		}
		var later []heredoc
		hmax = 0
		for _, h := range heredocs {
			if !b.earlier && h.depth < at { // opened outside a substitution this newline is in
				if !b.spend(1) {
					return pos, false
				}
				later = append(later, h)
				hmax = max(hmax, h.depth)
				continue
			}
			end, next := h.skip(r, pos, closer)
			if !b.spend(next - pos) {
				return pos, false
			}
			if end == len(r) && next == len(r) && !b.earlier && !b.legacy && (h.depth > 0 || closer != 0) {
				b.openErr = true // a $(cat <<A) whose body never ends
				b.fired = true
			}
			body := r[pos:end:end] // a view of r, not a copy
			if h.owner != nil {
				text := body
				if !h.quoted { // a shell reads what the expansion leaves
					text = unescapeHeredoc(body)
				}
				if end == len(r) && len(text) > 0 && text[len(text)-1] == '\\' {
					// a body that never closes ends in a newline, so a
					// last backslash joins nothing: the shell drops it
					text = append(append(make([]rune, 0, len(text)+1), text...), '\n')
				}
				h.owner.stdin, h.owner.stdinAt = text, h.at
			}
			if inArray() && !b.earlier {
				again = append(again, h)
			}
			if !h.quoted { // the shell expands it before the command runs
				cmds = append(cmds, substitutions(body, nest, b)...)
			}
			pos = next
		}
		heredocs = later
		return pos, true
	}
	for i := start; i < len(r); i++ {
		if !b.spend(1) {
			return cmds, len(r)
		}
		c := r[i]
		if c == '<' && !b.earlier && !b.legacy && i+2 < len(r) && (r[i+1] == '\\' && r[i+2] == '\n' ||
			i+4 < len(r) && r[i+1] == '<' && r[i+2] == '\\' && r[i+3] == '\n' && r[i+4] == '<') {
			b.contErr = true // <\ newline <<E is <<<E: bash joins the lines before it reads the operator
		}
		if !b.inline && !b.earlier && !b.glued && (c == '(' || c == '`') && !inArray() && arith == 0 && inline(r, i, raw, b) {
			b.glued = true // the inline reading may read this line otherwise (see inspect)
		}
		switch {
		case stop != 0 && c == stop && (stop != ')' || (len(parens) == 0 && (b.earlier || params == 0) && !inPattern())): // a ) in a ${ } is part of the word
			endCmd()
			return cmds, i
		case c == '\\' && i+1 < len(r):
			if inArray() && (stop == ')' || deep > 0) && params == 0 && !b.earlier && !b.legacy && strings.ContainsRune("|;&<>()", r[i+1]) {
				// bash 5.3 rejects a \-escaped one of these among an array's
				// words inside a $( ) too (echo $(a=(\>)) is a syntax error),
				// and runs the lines after it: refused as an array it rejects.
				b.arrayErr = true
			}
			i++
			if r[i] != '\n' { // a line continuation joins lines
				quoted()
				write(r[i])
				raw = 0 // an escaped rune starts nothing: \$'x' is $ and x
			}
		case c == '\'' && raw == '$': // $'...': ANSI-C quoting, its escapes decoded
			dropDollar()
			quoted()
			end := ansiC(r, i+1, &cur)
			if !b.spend(end - i) {
				return cmds, len(r)
			}
			i = end
			raw = 0
		case c == '\'':
			quoted()
			end := i + 1
			for end < len(r) && r[end] != '\'' {
				end++
			}
			if !b.spend(end - i) {
				return cmds, len(r)
			}
			cur.WriteString(string(r[i+1 : end]))
			i = end
			raw = 0
		case c == '"':
			if raw == '$' { // $"...": locale quoting, read as "..."
				dropDollar()
			}
			quoted()
			inParam := 0 // ${ } open in the quotes: \" in backtick text there stays
			for i++; i < len(r) && r[i] != '"'; i++ {
				if !b.spend(1) {
					return cmds, len(r)
				}
				if r[i] == '}' && inParam > 0 {
					inParam--
				} else if r[i] == '$' && i+1 < len(r) && r[i+1] == '{' {
					inParam++
					if funsub(r, i+1, b) && dollarOpens(r, i+1, b) {
						b.funsubErr = true
					}
				} else if j := skipJoin(r, i+1); r[i] == '$' && j > i+1 && j < len(r) && r[j] == '{' && funsub(r, j, b) && dollarOpens(r, j, b) {
					b.funsubErr = true // $\ newline { bd reclaim; }: bash joins the lines first
				}
				if r[i] == '\\' && i+1 < len(r) && strings.ContainsRune("\"\\$`", r[i+1]) {
					i++
				} else if sub, end, ok := substitution(r, i, nest, inParam == 0, inParam > 0, b); ok {
					cmds = append(cmds, sub...)
					if out, alt := subOutput(sub, b.runners, &b.differ, b); b.splice(len(out) + len(alt)) {
						if alt != nil {
							alts = append(alts, altSplice{len(words), cur.Len(), len(string(out)), string(alt)})
						}
						cur.WriteString(string(out))
						spliced = append(spliced, altSplice{word: len(words), n: len(string(out))})
					}
					i = end
					continue
				}
				cur.WriteRune(r[i])
			}
			raw = 0
		case c == '(' && inWord && raw == '=' && arith == 0 && quotedAt < 0 && (b.earlier || (!inArray() && params == 0)) && arrayTarget(cur.String()):
			// name=( ... ): an array's words are part of the assignment, not
			// a subshell; quotes, comments and substitutions in it are read
			// as anywhere else. Among an array's words it is an error (see
			// arrayError), the word glued to a substitution or not, and
			// in a ${ } it opens none.
			write(c)
			push('r')
		case !b.earlier && params > 0 && (c == ')' || (c == '(' && !strings.ContainsRune("$<>", raw))):
			write(c) // ( or ) in a ${ } or $[ ] is part of the word
		case c == '[' && inArray() && !b.earlier && !b.legacy && params == 0 && quotedAt < 0 && (raw == ' ' || raw == '\t' || raw == '\n' || raw == '(') && plainSubscript(r, i, b):
			// a=([)<<](: an element's [ ... ] subscript is read to its ],
			// whatever lies between, so a ) or < in it ends nothing.
			b.fired = true
			end := bracketEnd(r, i)
			for ; i <= end; i++ {
				write(r[i])
			}
			i--
		case inArray() && c == ')' && parens[len(parens)-1] == 'R':
			// A substitution among the words ended the command the array's
			// name started, and what the array holds after it is words,
			// not a command: what follows the ) is a command of its own
			// (a=($(:)) bd reclaim runs bd).
			b.fired = true
			pop()
			for len(alts) > 0 && alts[len(alts)-1].word == len(words) {
				alts = alts[:len(alts)-1]
			}
			for len(spliced) > 0 && spliced[len(spliced)-1].word == len(words) {
				spliced = spliced[:len(spliced)-1]
			}
			cur.Reset()
			inWord, quotedAt, opOnly, raw = false, -1, true, 0
			for i+1 < len(r) && !strings.ContainsRune(wordEnds+"\"'\\$`", r[i+1]) {
				b.fired = true
				i++ // a=(x)y is the assignment's word (a=($(:))# bd reclaim runs bd)
			}
		case inArray() && c == ')':
			write(c)
			pop()
			if i+1 < len(r) && !strings.ContainsRune(wordEnds, r[i+1]) && !b.legacy {
				b.fired = true
				break // bash: a=(x)# bd reclaim and a=(x)y bd reclaim are the assignment's word, then bd
			}
			endWord() // zsh: a=(x)cmd runs cmd
		case inArray() && (c == ' ' || c == '\t' || c == '\n'):
			write(c)
			if c == '\n' && !b.earlier { // the array goes on after the bodies, which end no command
				next, ok := bodies(i + 1)
				if !ok {
					return cmds, len(r)
				}
				i = next - 1
			}
		case inArray() && c == '#' && (raw == ' ' || raw == '\t' || raw == '\n' || raw == '(') && (b.earlier || params == 0):
			for i < len(r) && r[i] != '\n' { // a comment among the words
				i++
			}
			i--
		case inArray() && !b.earlier && arrayError(r, i, raw, b) && params == 0:
			// An unquoted ; & | < > or ( among an array's words (but $( <(
			// or >(), outside a ${ }: bash 5.x rejects the line, drops the
			// array and the rest of the line, opening no heredoc, and runs
			// the next line as a command. The earlier reading (see inspect)
			// reads it as anywhere else.
			b.arrayErr = true
			pop()
			cur.Reset()
			inWord, quotedAt, opOnly, raw = false, -1, true, 0
			words, redir, alts, spliced = nil, nil, nil, nil
			heredocs, hmax = nil, 0
			cmd, pipeFrom = nil, nil
			lead = true
			// bash looks one rune past it (for ;; || && >> and the
			// like), so a \ newline there joins the next line to the one
			// it drops.
			k := i + 1
			for k+1 < len(r) && r[k] == '\\' && r[k+1] == '\n' {
				k += 2
			}
			if k < len(r) && strings.ContainsRune(";&|<>", r[k]) {
				k++ // a two-rune operator: bash looks no further
			}
			for k < len(r) && r[k] != '\n' {
				k++
			}
			if !b.spend(k - i) {
				return cmds, len(r)
			}
			i = k - 1 // the newline is read next
		case b.inline && !inArray() && arith == 0 && nest < maxNest && b.reread == 0 && i != skip && inline(r, i, raw, b):
			// The inline reading (see inspect): an unquoted $( ), backtick
			// text or $(( )), outside an array: its text is read by a scan
			// of its own, at this level (no nesting level is spent), up to
			// its closing rune, and the word it is in goes on after it, so
			// BEADS_DIR=$(pwd)/.beads bd update x --claim is one command,
			// bd's, the assignment its prefix. Its output, which the shell
			// splits into words, is not read. A $(( )) is scanned from its
			// text, inside arithmetic (<< is a shift there), quotes and
			// substitutions in it read as anywhere else, its words as
			// commands, to the ) its ) follows. The other readings end the
			// command at it.
			var sub []*simpleCmd
			var end int
			isArith := false
			switch {
			case c == '`':
				end = ticksEnd(r, i)
				sub, _ = scan(unescapeTicks(r[i+1:end], false), 0, 0, nest+1, b)
			case i+1 < len(r) && r[i+1] == '(': // $(( ))
				b.arith = true
				sub, end = scan(r, i+2, ')', nest+1, b)
				if end+1 < len(r) && r[end+1] == ')' {
					end++
					isArith = true
				} else {
					// $((pwd) ): its first ) is not followed by another, so bash
					// reads no arithmetic: a $( ) holding the group (pwd).
					sub, end = scan(r, i+1, ')', nest+1, b)
					if b.pending { // it leaves a heredoc open: read it as the arithmetic it began as, as this reading did before
						b.arith = true
						sub, end = scan(r, i+2, ')', nest+1, b)
					}
				}
			default:
				sub, end = scan(r, i+1, ')', nest+1, b)
			}
			if !isArith { // a $(( )) builds no command name
				pending, carry := b.pending, b.carry // output reads scripts, which reset them
				if nameSub(c == '`', end, sub) {
					b.nameErr = true
				}
				b.pending, b.carry = pending, carry
			}
			if b.pending && b.left >= 0 && end < len(r) && skipJoin(r, end+1) < len(r) && !strings.ContainsRune(wordEnds, r[skipJoin(r, end+1)]) {
				// A heredoc it opened waits for a body after it, and the
				// word goes on after the substitution (X=$(cat <<E)/y bd
				// reclaim): the command the word is in goes on too, so the
				// heredoc stays pending here, for the newline at which bash
				// reads its body. A backtick's body is in its own text,
				// which ends it: it is dropped.
				if c == '(' {
					for _, h := range b.carry {
						if len(heredocs) >= maxHeredocs {
							b.hereErr = true
							return cmds, len(r)
						}
						h.depth = depth()
						heredocs = append(heredocs, h)
						hmax = max(hmax, h.depth)
					}
				}
			} else if b.pending && b.left >= 0 {
				// A heredoc it opened waits for a body after it: read it
				// again from here as the first reading reads it, which ends
				// the command at it and keeps the heredoc pending.
				if c == '(' {
					fb = len(parens) // the frame the next case pushes
					b.reread++
				}
				skip = i
				i--
				break
			}
			if c == '(' {
				dropDollar() // the $ before it is not part of the word
				inWord = cur.Len() > 0 || quotedAt >= 0
			}
			if cwait == 1 { // case $(echo a) in: the substitution is the case word
				cwait = 2
			}
			cmds = append(cmds, sub...)
			i = end
			subEnd = end + 1 // $(x)# goes on with the word: bash starts a comment only at a word's start
			raw = 0
		case sub > 0 && params == 0 && arith == 0 && !b.earlier && !b.legacy && len(parens) == subParens && raw != '$' &&
			(b.prev && quotedAt < 0 && strings.ContainsRune(";|&()<> \t", c) || !b.prev && (strings.ContainsRune(";|&()<> \t", c) || c == '\n' && len(heredocs) == 0)):
			// E[)a=(] is one word: bash reads a name[ ... ] subscript to its
			// ], whatever runes lie between (x[a;b] is one command name, and
			// x[a #] has no comment in it), a newline and the text after a
			// quote in it too (a[1<newline>]=3 bd reclaim, a['x' y]=3 bd reclaim).
			b.fired = true
			write(c)
		case eg > 0 && params == 0 && arith == 0 && quotedAt < 0 && !b.earlier && !b.legacy && raw != '$' && strings.ContainsRune(";|&()<> \t", c),
			c == '(' && inWord && strings.ContainsRune("?*+@!", raw) && params == 0 && arith == 0 && quotedAt < 0 && !b.earlier && !b.legacy && !inArray() && b.extglobOn() && (cur.Len() < 2 || cur.String()[cur.Len()-2] != '$'):
			// With extglob on, @( ... ) is a pattern in the word, read to its
			// matching ) whatever lies between: echo @(a #) has no comment.
			b.fired = true
			switch c {
			case '(':
				eg++
			case ')':
				eg--
			}
			write(c)
		case c == '(':
			kind := byte('p')
			switch raw {
			case '$':
				kind = 's'
			case '<', '>':
				kind = 'q' // <( ) or >( ): process substitution, not a group
			}
			if kind == 's' && params > 0 && !b.earlier && !b.legacy && !dollarOpens(r, i, b) {
				b.dollarErr = true // $$( in a ${ } or $[ ]: bash reads a $( ) from it (see substitution)
			}
			endCmd()
			if i+1 < len(r) && r[i+1] == '(' {
				kind = 'a'
				i++
				arith++
			}
			if kind != 'p' {
				split()
			}
			push(kind)
			if kind == 'p' {
				open('(')
			}
		case c == ')':
			endCmd()
			if stop == ')' && len(parens) == 0 && inPattern() {
				cstack[len(cstack)-1] = 'c' // the pattern ends: its commands follow
			}
			if n := len(parens); n > 0 && parens[n-1] != 't' { // in the earlier reading a case pattern's ) inside backticks pops nothing (an array's ) is read above)
				kind := parens[n-1]
				if kind == 'a' {
					arith--
					if i+1 < len(r) && r[i+1] == ')' {
						i++
					}
				}
				pop()
				if kind == 'p' {
					cmd = closeGroup('(') // the redirects after it are the group's
				}
				if kind == 'q' || kind == 's' || (kind == 'p' && inArray()) { // 's' is a $( ) read again after a pending heredoc; a 'p' among an array's words is an extglob @( )
					subEnd = i + 1 // <(x)# goes on with the word, as $(x)# does; so does a=(@(x)#
				}
			}
		case c == '`': // a backtick substitution outside expanded text
			endCmd()
			split()
			// The shell cuts backtick text at its first unescaped backtick,
			// quotes or not, and drops one level of escapes from it before
			// parsing it, so nothing opened in it (a quote, a heredoc, an
			// array, a $( )) outlives the cut. It is read cut, at this
			// level and nesting, like the text around it: the text is
			// shorter at each step, and only a \` left after the escapes
			// drop opens a backtick inside it, so the depth stays
			// logarithmic. The inline reading reads most backticks in the
			// case above instead, the same way but keeping the word going.
			// The earlier reading (see inspect) reads it in line, a
			// backtick opening or closing it.
			if b.earlier {
				if n := len(parens); n > 0 && parens[n-1] == 't' {
					pop()
				} else {
					push('t')
				}
				break
			}
			end := ticksEnd(r, i)
			sub := func() []*simpleCmd {
				if i == skip { // the inline reading reads it again (see b.reread)
					b.reread++
					defer func() { b.reread-- }() // a panic in the scan too
				}
				sub, _ := scan(unescapeTicks(r[i+1:end], false), 0, 0, nest, b)
				return sub
			}()
			cmds = append(cmds, sub...)
			i = end
		case (c == '&' || c == '|') && raw == '>',
			c == '&' && raw == '<',
			c == '&' && !inWord && i+1 < len(r) && r[i+1] == '>':
			write(c) // part of a redirect: >&2, <&0, >|, &>
		case c == '[' && inWord && quotedAt < 0 && arith == 0 && params == 0 && !inArray() && !b.legacy && (sub > 0 || (raw != '$' && commandName(cur.String(), words))):
			// x[<<E]: a name[ where a command or assignment starts reads to
			// its ] as one word. Without one bash reads to the end and runs
			// nothing, so it is read as before.
			b.fired = true
			if sub > 0 {
				sub++
			} else {
				end := subscriptEnd(r, i)
				if b.prev {
					end = bracketEnd(r, i)
				}
				if !b.spend(end - i) {
					return cmds, len(r)
				}
				if end < len(r) {
					subParens = len(parens)
					subAt = cur.Len()
					sub++
				}
			}
			write(c)
		case c == ']' && sub > 0 && params == 0:
			sub--
			if sub == 0 && !b.earlier && !b.legacy && !b.prev && subAt >= 0 && subAt < cur.Len() && !splicedWord(alts, spliced, len(words)) {
				// bash reads the subscript from the text as written: a['[']=3
				// and a[']']=3 are assignments, though the word without its
				// quotes holds a [ or ] bracketEnd would count (isAssignment
				// reads the word, quotes gone). Its text is not read again, so
				// it is made one that holds none.
				if bytes.ContainsAny(cur.Bytes()[subAt+1:], "[]") { // no copy of the word: a[1]a[1]... would be quadratic
					b.fired = true
					cur.Truncate(subAt + 1)
					cur.WriteByte('x')
				}
			}
			write(c)
		case c == '<' && i+2 < len(r) && r[i+1] == '<' && r[i+2] == '<':
			if fdWord := inWord && arith == 0 && quotedAt < 0 && !b.legacy && !b.prev && fdName(cur.String()); fdWord {
				b.fired = true // {fd}<<<x: the {fd} is the redirect's, as 0<<< keeps its fd
			} else if !inWord || raw == 0 || strings.Trim(cur.String(), "0123456789") != "" {
				endWord() // sh<<<x: the here-string is a word of its own; 0<<< keeps its fd
			}
			cur.WriteString("<<<") // a here-string: its word follows
			inWord = true
			raw = 0
			i += 2
		case isHeredoc(i) && (arith > 0 || sub > 0 || (params > 0 && !b.earlier)):
			cur.WriteString("<<") // a shift inside (( )), or text in a ${ }, not a heredoc
			inWord = true
			raw = 0
			i++
		case isHeredoc(i):
			fd := ""
			fdWord := inWord && arith == 0 && quotedAt < 0 && !b.legacy && !b.prev && fdName(cur.String())
			if fdWord {
				b.fired = true // {fd}<<EOF: the {fd} names the fd, as the digits of 3<<EOF do
			}
			if inWord && raw != 0 && (fdWord || strings.Trim(cur.String(), "0123456789") == "") {
				fd = cur.String() // 3<<EOF: the digits name the fd, not a word
				cur.Reset()
				for len(alts) > 0 && alts[len(alts)-1].word == len(words) {
					alts = alts[:len(alts)-1] // splices into the digits
				}
				for len(spliced) > 0 && spliced[len(spliced)-1].word == len(words) {
					spliced = spliced[:len(spliced)-1]
				}
				inWord = false
				quotedAt = -1
				opOnly = true
			}
			endWord()
			i += 2
			h := heredoc{owner: current()}
			if fd != "" && fd != "0" {
				h.owner = nil
			}
			h.at = len(words)
			if i < len(r) && r[i] == '-' {
				h.tabs = true
				i++
			}
			for i < len(r) && (r[i] == ' ' || r[i] == '\t') {
				i++
			}
			var d strings.Builder // the delimiter word, quotes removed
			for i < len(r) && !strings.ContainsRune(" \t\n;&|()<>", r[i]) {
				switch q := r[i]; {
				case q == '$' && i+1 < len(r) && r[i+1] == '\'': // $'EOF': ANSI-C quoted
					h.quoted = true
					var b bytes.Buffer
					i = ansiC(r, i+2, &b) + 1
					d.Write(b.Bytes())
				case q == '$' && i+1 < len(r) && r[i+1] == '"': // $"EOF": read as "EOF"
					i++
				case q == '\'' || q == '"':
					h.quoted = true
					for i++; i < len(r) && r[i] != q && r[i] != '\n'; i++ {
						d.WriteRune(r[i])
					}
					if i < len(r) && r[i] == q {
						i++
					}
				case q == '$' && i+1 < len(r) && r[i+1] == '(' && !b.earlier && !b.legacy:
					b.delimErr = true // <<$( opens a substitution in the delimiter: bash fails on it (see delimRejected)
					d.WriteRune(q)
					i++
				case q == '\\' && i+1 < len(r) && r[i+1] == '\n' && !b.earlier && !b.legacy:
					b.fired = true // <<''\ newline x: a line continuation, so the delimiter is x
					i += 2
				case q == '\\':
					h.quoted = true
					if i++; i < len(r) && r[i] != '\n' {
						d.WriteRune(r[i])
						i++
					}
				case q == '`' && !b.earlier: // <<`x y`: backtick text is part of the word, spaces and all
					e := min(ticksEnd(r, i)+1, len(r))
					d.WriteString(string(r[i:e]))
					i = e
				default:
					d.WriteRune(q)
					i++
				}
			}
			i--
			if h.delim = d.String(); h.delim != "" || h.quoted { // <<'' ends at an empty line
				if len(heredocs) >= maxHeredocs && !b.earlier && !b.legacy {
					// bash stops with "maximum here-document count exceeded"
					// at a 17th pending one and runs nothing after it, so
					// nothing past it is read: the line is refused (see
					// budget.hereErr), and waiting bodies cost no more than
					// bash's cap of them at each newline.
					b.hereErr = true
					return cmds, len(r)
				}
				h.depth = depth()
				heredocs = append(heredocs, h)
				hmax = max(hmax, h.depth)
			}
		case c == '\n':
			endCmd()
			if egNext != 0 && len(parens) == 0 && pgroups == 0 && braces == 0 && cdepth == 0 {
				b.shopt, egNext = egNext == 1, 0 // the line that ran it is parsed: the next sees it
			}
			// bash reads a body it read inside an array again at the first
			// newline after it, to a delimiter made of the body's own text:
			// its owner reads the rest, as far as the guard can tell.
			for _, h := range again {
				rest := r[i+1:]
				if h.owner != nil {
					text := rest
					if !h.quoted { // the expansion drops its escapes here too
						if restText == nil { // a later rest is part of the first
							restText = unescapeHeredoc(rest)
						}
						text = restText
					}
					h.owner.stdin, h.owner.stdinAt = text, h.at
				}
				if !h.quoted && !restRead { // once a scan: a later rest is part of this one
					cmds = append(cmds, substitutions(rest, nest, b)...)
					restRead = true
				}
			}
			again = nil
			next, ok := bodies(i + 1)
			if !ok {
				return cmds, len(r)
			}
			i = next - 1
		case c == '|' && i+1 < len(r) && r[i+1] == '|':
			endCmd()
			i++
		case c == '|':
			endWord() // {...}| : a glued } closes its group first
			var from *simpleCmd
			if len(words) > 0 || (cmd != nil && cmd.group) {
				from = current()
			}
			endCmd()
			if from != nil {
				pipeFrom = from
			}
			if i+1 < len(r) && r[i+1] == '&' { // |& pipes stderr too
				i++
			}
		case c == ';' || c == '&':
			endCmd()
			if c == ';' && len(cstack) > 0 && cstack[len(cstack)-1] == 'c' && len(parens) == 0 && i+1 < len(r) && (r[i+1] == ';' || r[i+1] == '&') {
				cstack[len(cstack)-1] = 'p' // ;; ;& ;;&: the next clause's patterns
			}
		case c == ' ' || c == '\t':
			endWord()
		case (c == '<' || c == '>') && arith == 0 && inWord && !opOnly && !b.legacy && quotedAt < 0 && (!b.prev && fdOperatorGoesOn(cur.String(), c) || b.prev && fdName(cur.String())):
			b.fired = true // {fd}>f: the {fd} is the redirect's, not a word of its own; {fd}>>f, {fd}<>f: nor is a second operator rune
			write(c)
		case (c == '<' || c == '>') && arith == 0 && inWord && !opOnly:
			endWord() // x>f: a redirect glued to a word is a word of its own
			write(c)
		case c == '#' && !inWord && i != subEnd && (arith == 0 || b.earlier || b.legacy || params > 0) && (b.earlier || ((i == start || r[i-1] != '`') && params == 0)): // `x`# goes on with the word, and # in a ${ } is in it: no comment
			for i < len(r) && r[i] != '\n' {
				i++
			}
			i--
		default:
			if c == '{' && raw == '$' && params > 0 && popen[len(popen)-1] == '[' && !b.earlier && !b.legacy {
				// bash counts only [ and ] inside a $[ ]: a ${ there opens
				// nothing, and $[${] is a whole word.
				b.fired = true
				if funsub(r, i, b) && dollarOpens(r, i, b) {
					b.funsubErr = true
				}
			} else if (c == '{' || c == '[') && raw == '$' && dollarOpens(r, i, b) { // only an unquoted, unescaped ${ or $[ opens one
				if c == '{' && funsub(r, i, b) {
					b.funsubErr = true
				}
				params++
				pall++
				popen = append(popen, c)
			} else if c == '[' && !b.earlier && !b.legacy && params > 0 && popen[len(popen)-1] == '[' {
				// bash counts a bare [ in a $[ ] too (not in a ${ }), so
				// $[ [ ] ] ends at its second ]: the first closes the nested one.
				b.fired = true
				params++
				pall++
				popen = append(popen, c)
			} else if params > 0 && ((c == '}' && popen[len(popen)-1] == '{') || (c == ']' && popen[len(popen)-1] == '[')) {
				params--
				pall--
				popen = popen[:len(popen)-1]
			}
			write(c)
		}
	}
	if b.left >= 0 { // a substitution cut by the budget cuts this command too
		endCmd()
	}
	return cmds, len(r)
}

// subOutput is the text a command substitution expands to, when the guard
// knows it: the output (see output) of its one command, trailing newlines
// dropped, as $( ) drops them. `bash -c "$(cat <<'EOF' ... EOF)"` runs
// the heredoc body. The commands of substitutions nested in it (read at a
// deeper level) do not count. It is nil otherwise. Where bash's echo or
// printf prints other text than zsh's, out is zsh's and alt bash's.
// runners reads its wrappers as the runners reading does, and without it
// differ is set as output sets it.
func subOutput(sub []*simpleCmd, runners bool, differ *bool, b *budget) (out, alt []rune) {
	var c *simpleCmd
	for _, s := range sub {
		if c == nil || s.level < c.level {
			c = s
		}
	}
	if c == nil {
		return nil, nil
	}
	for _, s := range sub { // one command at the outermost level, not a list
		if s != c && s.level == c.level {
			return nil, nil
		}
	}
	stdin := c.stdin
	if text, at, ok := stdinRedirect(c.words, c.redir); ok && (stdin == nil || at >= c.stdinAt) {
		stdin = text
	}
	out, alt, ok := output(c, stdin, nil, runners, differ, b)
	if c.altWords != nil { // echo "$(echo 'x\c')": bash's words write bash's output
		a := *c
		a.words = c.altWords
		astdin := stdin
		if text, at, tok := stdinRedirect(c.altWords, c.redir); tok && (c.stdin == nil || at >= c.stdinAt) {
			astdin = text
		}
		if aout, aalt, aok := output(&a, astdin, nil, runners, differ, b); aok {
			if aalt != nil {
				aout = aalt
			}
			switch {
			case !ok:
				out, ok = aout, true
			case !slices.Equal(out, aout):
				alt = aout
			}
		}
	}
	if !ok {
		return nil, nil
	}
	trim := func(t []rune) []rune {
		for len(t) > 0 && t[len(t)-1] == '\n' {
			t = t[:len(t)-1]
		}
		return t
	}
	if alt != nil {
		alt = trim(alt)
	}
	return trim(out), alt
}

// splicedWord reports that a substitution's output went into word n, the one
// being read: its text is then not rewritten, as the splices lie by offset.
func splicedWord(alts, spliced []altSplice, n int) bool {
	for _, list := range [][]altSplice{alts, spliced} {
		if len(list) > 0 && list[len(list)-1].word == n {
			return true
		}
	}
	return false
}

// altSplice is where a substitution's output went into a word: the word's
// index, its byte offset and length there, and bash's text in its place.
type altSplice struct {
	word, at, n int
	alt         string
}

// spliceAlts is words with each splice's bash text in place of zsh's.
func spliceAlts(words []string, alts []altSplice) []string {
	w := slices.Clone(words)
	for k := 0; k < len(alts); { // alts come in order of word, then offset
		j, word := k, alts[k].word
		for j < len(alts) && alts[j].word == word {
			j++
		}
		if word < len(w) {
			var sb strings.Builder
			s, pos := w[word], 0
			for _, a := range alts[k:j] {
				if a.at < pos || a.at+a.n > len(s) {
					continue
				}
				sb.WriteString(s[pos:a.at])
				sb.WriteString(a.alt)
				pos = a.at + a.n
			}
			sb.WriteString(s[pos:])
			w[word] = sb.String()
		}
		k = j
	}
	return w
}

// bracketEnd is the index of the ] that closes the [ at r[i], counting the [
// in between and skipping a rune after a \; len(r) when there is none.
func bracketEnd(r []rune, i int) int {
	depth := 0
	for k := i; k < len(r); k++ {
		switch r[k] {
		case '\\':
			k++
		case '[':
			depth++
		case ']':
			if depth--; depth == 0 {
				return k
			}
		}
	}
	return len(r)
}

// subscriptEnd is bracketEnd where a [ or ] inside quotes does not count, as
// bash reads a command word's subscript (a['[']=3, a[']']=3).
func subscriptEnd(r []rune, i int) int {
	depth := 0
	for k := i; k < len(r); k++ {
		switch r[k] {
		case '\\':
			k++
		case '\'':
			for k++; k < len(r) && r[k] != '\''; k++ {
			}
			if k >= len(r) {
				return len(r)
			}
		case '"':
			for k++; k < len(r) && r[k] != '"'; k++ {
				if r[k] == '\\' {
					k++
				}
			}
			if k >= len(r) {
				return len(r)
			}
		case '[':
			depth++
		case ']':
			if depth--; depth == 0 {
				return k
			}
		}
	}
	return len(r)
}

// plainSubscript reports that the [ at r[i] has a closing ] and nothing
// between them that bash reads for more than text: no quote, $, backtick or
// newline.
func plainSubscript(r []rune, i int, b *budget) bool {
	end := bracketEnd(r, i)
	if !b.spend(end-i) || end >= len(r) {
		return false
	}
	for _, c := range r[i:end] {
		if strings.ContainsRune("'\"$`\n", c) {
			return false
		}
	}
	return true
}

// commandName reports that cur, a word's text so far, is a name where bash
// takes name[ to start an array subscript: a command or assignment starts the
// word, after nothing but assignments and keywords.
func commandName(cur string, words []string) bool {
	if !isName(cur) {
		return false
	}
	for _, w := range words {
		if !isAssignment(w) && !keywords[w] {
			return false
		}
	}
	return true
}

// arrayTarget reports that w, the start of a word, is an assignment's name
// and = (name=, name+= or name[i]=), after which ( starts an array.
func arrayTarget(w string) bool {
	name, ok := strings.CutSuffix(w, "=")
	name = strings.TrimSuffix(name, "+")
	if k := strings.IndexByte(name, '['); k > 0 && strings.HasSuffix(name, "]") {
		name = name[:k]
	}
	return ok && isName(name)
}

// ansiC reads the body of $'...' from r[i], writing its text to cur with
// the escapes bash decodes there (\n, \t, \', \\, \cX, \xHH, \NNN, \uHHHH,
// ...), and returns the index of the closing quote (len(r) when it never
// closes). As bash does, it first finds that quote, a backslash escaping
// the one rune after it, and only then decodes what lies between, so no
// escape reads past it. A decoded NUL ends the text, as in bash (an
// argument is a C string anyway); zsh's eval keeps what follows it, which
// is not read.
func ansiC(r []rune, i int, cur *bytes.Buffer) int {
	end := i
	for end < len(r) && r[end] != '\'' {
		if r[end] == '\\' && end+1 < len(r) {
			end++
		}
		end++
	}
	s := r[i:end]
	simple := map[rune]rune{'a': '\a', 'b': '\b', 'e': 0x1b, 'E': 0x1b, 'f': '\f', 'n': '\n', 'r': '\r', 't': '\t', 'v': '\v', '\\': '\\', '\'': '\'', '"': '"', '?': '?'}
	digits := func(j, n, base int) (rune, int) { // up to n digits in base from s[j]
		v, k := 0, j
		for ; k < len(s) && k-j < n; k++ {
			d, err := strconv.ParseInt(string(s[k]), base, 8)
			if err != nil {
				break
			}
			v = v*base + int(d)
		}
		return rune(v), k
	}
	cut := false // a NUL was decoded: write nothing more
	put := func(c rune, raw bool) {
		if c == 0 {
			cut = true
		}
		switch {
		case cut:
		case raw: // \xHH and \NNN are one byte, not a code point
			cur.WriteByte(byte(c))
		default:
			cur.WriteRune(c)
		}
	}
	for j := 0; j < len(s); j++ {
		if s[j] != '\\' || j+1 >= len(s) {
			put(s[j], false)
			continue
		}
		e := s[j+1]
		if v, ok := simple[e]; ok {
			put(v, false)
			j++
			continue
		}
		if e == 'c' { // \cX: control-X (\c? is DEL, \c@ NUL); \c\\ is one X
			if j+2 >= len(s) { // nothing left before the quote: kept as is
				put('\\', false)
				put('c', false)
				j++
				continue
			}
			x, k := s[j+2], j+2
			if x < utf8.RuneSelf {
				x = unicode.ToUpper(x)
			}
			if x == '\\' && k+1 < len(s) && s[k+1] == '\\' {
				k++
			}
			switch {
			case x == '?':
				put(0x7f, false)
			case x >= utf8.RuneSelf: // bash takes the lead byte, and keeps the rest
				enc := utf8.AppendRune(nil, s[j+2])
				for n, c := range enc {
					if n == 0 {
						c &= 0x1f
					}
					put(rune(c), true)
				}
			default:
				put(x&0x1f, false)
			}
			j = k
			continue
		}
		n, base, from := 0, 16, j+2
		switch e {
		case 'x':
			n = 2
		case 'u':
			n = 4
		case 'U':
			n = 8
		case '0', '1', '2', '3', '4', '5', '6', '7':
			n, base, from = 3, 8, j+1
		}
		if v, k := digits(from, n, base); n > 0 && k > from {
			if base == 8 {
				v &= 0xff // bash keeps one byte: \562 is r
			}
			put(v, e != 'u' && e != 'U')
			j = k - 1
			continue
		}
		put('\\', false) // not an escape: kept as is
	}
	return end
}

// substitutions returns the commands of each $( ) and ` ` in r, text that
// the shell expands like a double-quoted string (an unquoted heredoc body).
func substitutions(r []rune, nest int, b *budget) []*simpleCmd {
	var cmds []*simpleCmd
	for i := 0; i < len(r) && b.spend(1); i++ {
		if r[i] == '\\' {
			i++
		} else if r[i] == '{' && i > 0 && r[skipBack(r, i-1)] == '$' && funsub(r, i, b) && dollarOpens(r, i, b) {
			b.funsubErr = true
		} else if sub, end, ok := substitution(r, i, nest, false, false, b); ok {
			cmds = append(cmds, sub...)
			i = end
		}
	}
	return cmds
}

// substitution reads the $( ) or ` ` that starts at r[i] in expanded text,
// one nesting level down: its commands and the index of its closing rune.
// It is false when none starts there, or past maxNest, where the text is
// read as quoted. Past its level's share of the budget it is skipped to its
// closing rune, its commands not kept, so quotes in it stay its own.
//
// The shell cuts backtick text at its first unescaped backtick, quotes or
// not, and drops one level of \\, \` and \$ escapes before it parses it,
// so a backtick substitution is read that way, as text of its own: a
// heredoc in it ends where it ends, and \` in it opens a substitution. In
// double quotes (dq) \" is dropped to " too. The earlier reading (see
// inspect) reads it in line, to the next backtick.
//
// An even run of $ before the ( is a parameter ($$) and a ( : outside a ${ }
// it opens nothing, as in "$$(". Inside one (param) bash does read a $( ) from
// it, for where the ${ } ends, and fails on text it cannot parse: the line
// is refused, failing closed (see budget.dollarErr). The legacy reading
// opens a $( ) at both.
func substitution(r []rune, i, nest int, dq, param bool, b *budget) ([]*simpleCmd, int, bool) {
	if nest >= maxNest {
		return nil, i, false
	}
	var from int
	var closer rune
	switch {
	case r[i] == '$' && i+1 < len(r) && r[i+1] == '(' && (i+2 >= len(r) || r[i+2] != '('):
		if !b.legacy && !b.earlier && !dollarOpens(r, i+1, b) {
			if !param {
				b.fired = true
				return nil, i, false
			}
			b.dollarErr = true
		}
		from, closer = i+2, ')'
	case r[i] == '`' && b.earlier:
		from, closer = i+1, '`'
	case r[i] == '`':
		end := ticksEnd(r, i)
		if !b.enter(0) {
			b.spend(end - i)
			return nil, end, true
		}
		defer b.leave()
		sub, _ := scan(unescapeTicks(r[i+1:end], dq), 0, 0, nest+1, b)
		return sub, end, true
	default:
		return nil, i, false
	}
	if !b.enter(0) {
		_, end := scan(r, from, closer, nest+1, b)
		return nil, end, true
	}
	defer b.leave()
	sub, end := scan(r, from, closer, nest+1, b)
	return sub, end, true
}

// arrayError reports whether the unquoted r[i] among an array's words is
// one bash 5.x rejects there: ; & | < > or (, but not the < or > of <( or
// >(, nor the ( of $( <( or >(; raw is the rune written before it. $$(
// is an error, $$ being a parameter (\$ is a $ of its own). An extglob's
// @( is an error too, extglob being off in a script, unless a shell with it
// on reads the line (see extglobFlag) or the script has run shopt -s
// extglob on an earlier line (see budget.shopt).
func arrayError(r []rune, i int, raw rune, b *budget) bool {
	switch c := r[i]; c {
	case ';', '&', '|':
		return true
	case '<', '>':
		return i+1 >= len(r) || r[i+1] != '('
	case '(':
		switch {
		case raw == '$':
			return !dollarOpens(r, i, b)
		case raw == '<' || raw == '>':
			return false
		case strings.ContainsRune("?*+@!", raw):
			return !b.extglobOn()
		}
		return true
	}
	return false
}

// extglobOn reports whether extglob is on where the scan is: a shell started
// with it, or a shopt -s extglob this script has run on an earlier line. The
// text of one must also be in the line, as the guard read before it followed
// the script's own state (legacy), so a shopt the state sees but the text
// does not match (a \ newline in it, or a builtin before it) turns nothing
// on. Where the state and the text differ, the legacy reading is read too
// (see budget.fired).
func (b *budget) extglobOn() bool {
	text := b.extglob || b.shoptText
	if b.legacy {
		return text
	}
	state := b.extglob || (b.shopt && b.shoptText)
	if state != text {
		b.fired = true
	}
	return state
}

// extglobFlag matches a shell started with -O extglob, which has extglob on
// before its first line. extglobShopt matches a shopt command that sets it.
var (
	extglobFlag  = regexp.MustCompile(`\b(?:ba)?sh(?:\s+-\S+)*\s+-O\s*extglob\b`)
	extglobShopt = regexp.MustCompile(`(?m)(?:^|[;&|({])\s*shopt(?:\s+-[a-zA-Z]+)*\s+-[a-zA-Z]*s[a-zA-Z]*(?:\s+[\w-]+)*\s+extglob\b`)
	bopsWord     = regexp.MustCompile(`\b(?:bd|bops)\b`)
)

// nameRunners are the programs, beside the wrappers and runners, that run a
// command from their arguments or their stdin: shells, eval and find -exec.
var nameRunners = map[string]bool{"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true, "eval": true, "source": true, "find": true, "time": true}

// namesRunner reports that the first word of t, a substitution's output, is
// a shell, a wrapper or a runner.
func namesRunner(t []rune) bool {
	f := strings.Fields(string(t))
	if len(f) == 0 {
		return false
	}
	p := path.Base(f[0])
	_, wrapper := plainWrappers[p]
	_, runner := runnerValued[p]
	return wrapper || runner || nameRunners[p]
}

// hasCd reports that the command line has a cd, pushd or chdir word, matched
// once (see hasBops).
func (b *budget) hasCd() bool {
	if b.lineCd == 0 {
		b.lineCd = 2
		if cdWord.MatchString(b.line) {
			b.lineCd = 1
		}
	}
	return b.lineCd == 1
}

// hasBops reports that the command line, or the script text r the scan is
// reading, has a bd or bops word. Each is matched once: nameSub asks per
// substitution, so matching each time would be quadratic and uncharged.
func (b *budget) hasBops(r []rune) bool {
	if b.lineBops == 0 {
		b.lineBops = 2
		if bopsWord.MatchString(b.line) {
			b.lineBops = 1
		}
	}
	if b.lineBops == 1 {
		return true
	}
	if len(r) == 0 {
		return false
	}
	if b.textAt != &r[0] || b.textLen != len(r) {
		b.textAt, b.textLen = &r[0], len(r)
		b.textBops = bopsWord.MatchString(string(r))
	}
	return b.textBops
}

// namesBops reports that a word of t, a substitution's output, is bd or
// bops, by name or by path.
func namesBops(t []rune) bool {
	for _, f := range strings.Fields(string(t)) {
		if p := path.Base(f); p == "bd" || p == "bops" {
			return true
		}
	}
	return false
}

// dollarOpens reports whether the $ before r[i] opens an expansion with
// it ($( ${ $[): an odd run of $ does, $$ being a parameter, and \$ is a
// plain $. A \ newline in the run joins it, but not the newline after an
// escaped backslash (\\ newline ends the line); the legacy reading joined
// that one too, and where the two differ it is read too (see budget.fired).
func dollarOpens(r []rune, i int, b *budget) bool {
	if b.legacy {
		return dollarRun(r, i, false)
	}
	v := dollarRun(r, i, true)
	if v != dollarRun(r, i, false) {
		b.fired = true
	}
	return v
}

// dollarRun is dollarOpens; unless strict, it joins a \ newline after an
// escaped backslash too.
func dollarRun(r []rune, i int, strict bool) bool {
	n, k := 0, i-1
	for k >= 0 {
		if r[k] == '$' {
			n, k = n+1, k-1
		} else if r[k] == '\n' && k > 0 && r[k-1] == '\\' && (!strict || joined(r, k-1)) {
			k -= 2
		} else {
			break
		}
	}
	esc := 0
	for ; k >= 0 && r[k] == '\\'; k-- {
		esc++
	}
	if esc%2 == 1 { // \$: the first $ is a plain rune
		n--
	}
	return n%2 == 1
}

// joined reports whether the \ at r[k], before a newline, escapes it: an odd
// run of \ ends there, and an even one is pairs of escaped backslashes.
func joined(r []rune, k int) bool {
	n := 0
	for ; k >= 0 && r[k] == '\\'; k-- {
		n++
	}
	return n%2 == 1
}

// inline reports that the unquoted r[i] opens an expansion that scan reads
// inside the word it is in: a backtick, or the ( of a $( or $(( (not $$( ;
// a \ newline between the $ and the ( is joined away); raw is the rune
// written before it. A <( or >( is not: a < or > glued to a word starts a word of its own
// (x>f), so its word is not the assignment's.
func inline(r []rune, i int, raw rune, b *budget) bool {
	switch r[i] {
	case '`':
		return true
	case '(':
		return raw == '$' && i > 0 && r[skipBack(r, i-1)] == '$' && dollarOpens(r, i, b) // $\ newline ( is $(
	}
	return false
}

// ticksEnd is the index of the backtick that closes the backtick text
// opened at r[i], its first unescaped backtick, or len(r) when none does.
func ticksEnd(r []rune, i int) int {
	end := i + 1
	for end < len(r) && r[end] != '`' {
		if r[end] == '\\' && end+1 < len(r) {
			end++
		}
		end++
	}
	return min(end, len(r))
}

// unescapeTicks is backtick text as the shell parses it: a copy of r with
// the backslash dropped before \, ` and $, and before " in double quotes
// (dq); any other is kept.
func unescapeTicks(r []rune, dq bool) []rune {
	out := make([]rune, 0, len(r))
	for k := 0; k < len(r); k++ {
		if r[k] == '\\' && k+1 < len(r) && (r[k+1] == '\\' || r[k+1] == '`' || r[k+1] == '$' || (dq && r[k+1] == '"')) {
			k++
		}
		out = append(out, r[k])
	}
	return out
}

// endsInContinuation reports whether line ends in a backslash that is not
// itself escaped: an odd run of them.
func endsInContinuation(line []rune) bool {
	n := 0
	for i := len(line) - 1; i >= 0 && line[i] == '\\'; i-- {
		n++
	}
	return n%2 == 1
}

// dropContinuations is text without its backslash-newline pairs; any other
// backslash, an escaped one included, stays as written.
func dropContinuations(text []rune) []rune {
	out := make([]rune, 0, len(text))
	for i := 0; i < len(text); i++ {
		if text[i] == '\\' && i+1 < len(text) {
			if text[i+1] == '\n' {
				i++
				continue
			}
			out = append(out, text[i], text[i+1])
			i++
			continue
		}
		out = append(out, text[i])
	}
	return out
}

// endOfKept is the index in r just past the nth rune dropContinuations
// keeps of r[from:].
func endOfKept(r []rune, from, n int) int {
	i := from
	for kept := 0; i < len(r) && kept < n; {
		switch {
		case r[i] == '\\' && i+1 < len(r) && r[i+1] == '\n':
			i += 2
		case r[i] == '\\' && i+1 < len(r):
			i += 2
			kept += 2
		default:
			i++
			kept++
		}
	}
	return i
}

// unescapeHeredoc is an unquoted heredoc body as a shell that reads it on
// stdin sees it: the expansion drops the backslash before \, $ and `, and
// drops a backslash-newline whole. Any other backslash stays. A body with
// none of these is returned as is.
func unescapeHeredoc(body []rune) []rune {
	first := -1
	for i := 0; i+1 < len(body); i++ {
		if body[i] == '\\' && strings.ContainsRune("\\$`\n", body[i+1]) {
			first = i
			break
		}
	}
	if first < 0 {
		return body
	}
	out := make([]rune, 0, len(body))
	out = append(out, body[:first]...)
	for i := first; i < len(body); i++ {
		if body[i] == '\\' && i+1 < len(body) && strings.ContainsRune("\\$`\n", body[i+1]) {
			i++
			if body[i] != '\n' {
				out = append(out, body[i])
			}
			continue
		}
		out = append(out, body[i])
	}
	return out
}

type heredoc struct {
	delim  string
	tabs   bool       // <<- strips leading tabs from the closing line
	quoted bool       // a quoted delimiter: the body is not expanded
	owner  *simpleCmd // the command whose stdin it is; nil for another fd
	at     int        // how many of owner's words came before it
	depth  int        // the scan's depth where it was opened (see push)
}

// skip reads h's body, which starts at r[from]: it returns the index where
// the closing line starts and the index just past it, both len(r) when the
// body never closes. Inside $( ), closer is the ) that ends the
// substitution, and a closing line may go on with it (`EOF)`); in the
// earlier reading's backticks it is the backtick (EOF`); next is then that
// rune.
func (h heredoc) skip(r []rune, from int, closer rune) (end, next int) {
	delim := []rune(h.delim)
	closing := h.delim + string(closer) // EOF)
	i := from
	for i < len(r) {
		eol := i
		for eol < len(r) && r[eol] != '\n' {
			eol++
		}
		joined := false
		for !h.quoted && eol < len(r) && endsInContinuation(r[i:eol]) {
			// bash joins a line that ends in a backslash with the next
			// before it looks for the delimiter (EO\<nl>F closes the body)
			joined = true
			eol++
			for eol < len(r) && r[eol] != '\n' {
				eol++
			}
		}
		text := r[i:eol]
		if joined {
			text = dropContinuations(text) // the tabs <<- strips come after the join
		}
		tabs := 0
		for h.tabs && tabs < len(text) && text[tabs] == '\t' {
			tabs++
		}
		text = text[tabs:]
		j := i + tabs
		line := string(text)
		if line == h.delim {
			return i, min(eol+1, len(r))
		}
		if closer != 0 && strings.HasPrefix(line, closing) {
			if joined {
				return i, endOfKept(r[:eol], i, tabs+len(delim))
			}
			return i, j + len(delim)
		}
		i = eol + 1
	}
	return len(r), len(r)
}
