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
// `;`, `&&`, `||`, `|`, subshells, command substitution, arithmetic
// expansion, leading assignments and wrappers such as env, command and
// timeout, `sh -c` and eval. A heredoc or here-string body is data, except
// where a shell runs it: a body on the stdin of a shell with no -c (`bash
// <<EOF`, `sh -s <<EOF`, `cat <<EOF | sh`, `sudo -s <<EOF`) is read as a
// script, and command substitutions in an unquoted heredoc body are read
// wherever it is. It does
// not expand variables, aliases or brace lists, or read sourced scripts,
// script files, a program that runs bops itself (the Clojure binding), a
// script a substitution builds (`bash -c "$(cat <<EOF ...)"`, `(cat <<EOF)
// | sh`), one another program pipes in (`echo ... | sh`) or a heredoc on a
// group (`{ sh; } <<EOF`), so a claim or real run spelled through one is not
// seen; the guard is a reminder for an agent that forgot, not a sandbox.
//
// A bug in the guard fails open for the least it can: a panic while reading
// one simple command counts as no hit for that command only, and the
// commands after it are still read (Inspect).
package guard

import (
	"bytes"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"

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

const ignoresLock = "ignores the bops claim lock (it claims on this replica only)"

// No Use hands an agent a takeover (claim --force, a real reap or gc): each
// is a person's decision (PROCESS §12). The bops hits come from the
// manifest (commandsOf); for a real run, bops guard spells out the command
// to hand over (gen.RealRun), as the MCP refusal does.
var (
	updateClaim = Hit{"bd update --claim", ignoresLock, "bops claim <id>; a claim someone else holds, even a stale one, is a person's to take over", "", ""}
	readyClaim  = Hit{"bd ready --claim", ignoresLock, "bops next, then bops claim <id>", "", ""}
	reclaim     = Hit{"bd reclaim", ignoresLock, "bops stale or bops reap (a preview) to list idle claims, and leave releasing them to a person", "", ""}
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
// into simple commands), StepPipe (settling a simple command's stdin and
// what a plain cat hands the next stage; Command is its words) or StepWords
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
// Handing a plain cat's stdin to the next stage is a step of its own, so a
// panic reading cat does not lose the script `cat <<EOF | sh` feeds sh;
// a panic in that step loses it. A panic while splitting text into simple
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

func inspect(cmd string, cmds map[string]bopsCmd) Result {
	b := &budget{left: max(minWork, workPerByte*len(cmd)), cmds: cmds}
	h, ok := check([]rune(cmd), 0, b)
	return Result{Hit: h, Found: ok, Bugs: b.bugs}
}

// Reading a command may cost workPerByte runes read per byte of input (at
// least minWork): a heredoc body can be read both for its substitutions and
// as a shell's script, at every nesting level. Past the budget the guard
// stops reading and allows what it has not seen, a command cut off part-way
// included; it runs before every shell call, so it must stay fast on any
// input.
const (
	workPerByte = 16
	minWork     = 1 << 16
)

// budget is one Inspect call's state: the work it has left, the guard bugs
// it recovered from, and the bops rules it reads commands by.
type budget struct {
	left int
	bugs []Bug
	cmds map[string]bopsCmd // the bops rules, from the manifest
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

// spend takes n units, and reports whether any were left.
func (b *budget) spend(n int) bool {
	b.left -= n
	return b.left >= 0
}

// maxDepth bounds `sh -c` nesting.
const maxDepth = 4

// check reads cmd's simple commands in order and returns the first hit.
// A panic is recovered where it happens (see Inspect).
func check(cmd []rune, depth int, b *budget) (Hit, bool) {
	for _, c := range splitCommands(cmd, b) {
		if h, ok := checkCmd(c, depth, b); ok {
			return h, true
		}
	}
	return Hit{}, false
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
	pipeStdin(c, b)
	defer func() {
		if v := recover(); v != nil {
			b.recovered(v, strings.Join(c.words, " "), StepWords)
			h, found = Hit{}, false
		}
	}()
	if testHook != nil {
		testHook(StepWords, strings.Join(c.words, " "))
	}
	return checkWords(c.words, c.stdin, depth, b)
}

// pipeStdin settles c's stdin and hands a plain cat's on to the next stage.
// A panic stops it where it was: the next stage may not get cat's stdin.
func pipeStdin(c *simpleCmd, b *budget) {
	defer func() {
		if v := recover(); v != nil {
			b.recovered(v, strings.Join(c.words, " "), StepPipe)
		}
	}()
	if testHook != nil {
		testHook(StepPipe, strings.Join(c.words, " "))
	}
	// The last redirect of fd 0 wins: a here-string, or a file (nil), after
	// the heredoc.
	if text, at, ok := stdinRedirect(c.words); ok && (c.stdin == nil || at >= c.stdinAt) {
		c.stdin = text
	}
	// `cat <<EOF | sh`: cat hands its stdin to the next stage. The next
	// stage comes later in the list, so it sees it.
	if c.next != nil && c.stdin != nil && c.next.stdin == nil && isPlainCat(c.words) {
		c.next.stdin = c.stdin
	}
}

// stdinRedirect reads the last redirect of fd 0 in w (heredocs are not in
// w): a here-string's text, or nil for a file; at is its word's index.
func stdinRedirect(w []string) (text []rune, at int, ok bool) {
	for j := 0; j < len(w); j++ {
		if !isRedirect(w[j]) {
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

// onlyRedirects reports that w holds nothing but redirects.
func onlyRedirects(w []string) bool {
	for j := 0; j < len(w); j++ {
		if !isRedirect(w[j]) {
			return false
		}
		if redirectNeedsTarget(w[j]) {
			j++
		}
	}
	return true
}

// isPlainCat reports `cat` with no file operands, no option but -u and its
// output not redirected, which copies its stdin unchanged down the pipe.
func isPlainCat(w []string) bool {
	i := 0
	for i < len(w) && isAssignment(w[i]) {
		i++
	}
	if i >= len(w) || path.Base(w[i]) != "cat" {
		return false
	}
	ended := false // after --, every word is a file operand
	for j := i + 1; j < len(w); j++ {
		a := w[j]
		switch {
		case a == "--" && !ended:
			ended = true
		case isRedirect(a):
			t := strings.TrimLeft(a, "0123456789")
			fd := a[:len(a)-len(t)]
			if strings.HasPrefix(t, "&>") || (strings.HasPrefix(t, ">") && (fd == "" || fd == "1")) {
				return false // its output goes to a file
			}
			if redirectNeedsTarget(a) {
				j++
			}
		case a != "-" && (a != "-u" || ended): // a file, or an option that edits
			return false
		}
	}
	return true
}

// keywords may start a simple command before the program word.
var keywords = map[string]bool{"coproc": true, "!": true, "{": true, "}": true, "if": true, "then": true, "else": true, "elif": true, "do": true, "while": true, "until": true}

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
	"xargs":   {"-I": true, "-n": true, "-P": true, "-L": true, "-d": true, "-E": true, "-s": true},
	"stdbuf":  {"-i": true, "-o": true, "-e": true, "--input": true, "--output": true, "--error": true},
}

// shells take a command string after -c, or read a script on stdin when
// they have no -c and no script file operand (or -s).
var shells = map[string]bool{"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true}

// bdValued are bd's global flags that take a separate value word.
var bdValued = map[string]bool{"--actor": true, "--database": true, "--db": true, "-C": true, "--directory": true, "--dolt-auto-commit": true, "--mem-profile": true}

// checkWords reads one simple command; stdin is the text on its standard
// input (a heredoc or here-string body, or one a plain cat pipes in), or
// nil.
func checkWords(w []string, stdin []rune, depth int, b *budget) (Hit, bool) {
	i := 0
	for i < len(w) {
		word := w[i]
		switch {
		case keywords[word], isAssignment(word):
			i++
			continue
		case isRedirect(word):
			i++
			if redirectNeedsTarget(word) { // the target is the next word
				i++
			}
			continue
		}
		prog := path.Base(word)
		if valued, ok := wrappers[prog]; ok {
			if prog == "command" && i+1 < len(w) && (w[i+1] == "-v" || w[i+1] == "-V") {
				return Hit{}, false // looks the program up, runs nothing
			}
			if prog == "xargs" { // xargs reads stdin itself
				stdin = nil
			}
			shell := false // sudo -s or -i: a shell, given no command, reads stdin
			i++
			for i < len(w) && (strings.HasPrefix(w[i], "-") || (prog == "env" && isAssignment(w[i]))) {
				if w[i] == "--" {
					i++
					break
				}
				if prog == "sudo" && (w[i] == "--shell" || w[i] == "--login" || (!strings.HasPrefix(w[i], "--") && strings.ContainsAny(w[i], "si"))) {
					shell = true
				}
				if valued[w[i]] && i+1 < len(w) { // its value, when it has one
					i++
				}
				i++
			}
			if prog == "timeout" && i < len(w) { // its duration
				i++
			}
			if shell && onlyRedirects(w[i:]) && depth < maxDepth {
				return checkShell(nil, stdin, depth, b)
			}
			continue
		}
		if prog == "eval" && depth < maxDepth {
			return check([]rune(strings.Join(w[i+1:], " ")), depth+1, b)
		}
		if shells[prog] && depth < maxDepth {
			return checkShell(w[i+1:], stdin, depth, b)
		}
		if prog == "go" { // go run ./cmd/bops reap ..., go -C bops run ./cmd/bops ...
			if args, ok := goRunBops(w[i+1:]); ok {
				return checkBops(args, b.cmds)
			}
			return Hit{}, false
		}
		switch prog {
		case "bd":
			return checkBD(w[i+1:])
		case "bops":
			return checkBops(w[i+1:], b.cmds)
		}
		return Hit{}, false
	}
	return Hit{}, false
}

// checkShell reads a shell's arguments: with -c it checks the command
// string, its first operand; otherwise, unless a script file operand comes
// first (without -s), it checks the script on its stdin, from a heredoc or a
// here-string. -n, --help and --version run nothing.
func checkShell(args []string, stdin []rune, depth int, b *budget) (Hit, bool) {
	opts, cflag, sflag := true, false, false
	for j := 0; j < len(args); j++ {
		a := args[j]
		if isRedirect(a) { // a here-string is already in stdin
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
			return check([]rune(a), depth+1, b)
		}
		if !sflag { // a script file (or -c's string past maxDepth)
			return Hit{}, false
		}
	}
	if cflag || stdin == nil {
		return Hit{}, false
	}
	return check(stdin, depth+1, b)
}

// checkBD reads bd's arguments: global flags, then the subcommand. A call
// asking for help runs nothing and is never a hit.
func checkBD(args []string) (Hit, bool) {
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == "--help" || a == "-h" {
			return Hit{}, false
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
	for _, a := range args {
		if a == "--" {
			return false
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

func isAssignment(w string) bool {
	name, _, ok := strings.Cut(w, "=")
	if !ok || name == "" {
		return false
	}
	for i, r := range name {
		if r != '_' && !(r >= 'a' && r <= 'z') && !(r >= 'A' && r <= 'Z') && (i == 0 || !(r >= '0' && r <= '9')) {
			return false
		}
	}
	return true
}

func isRedirect(w string) bool {
	t := strings.TrimLeft(w, "0123456789")
	return strings.HasPrefix(t, "<") || strings.HasPrefix(t, ">") || strings.HasPrefix(t, "&>")
}

// redirectNeedsTarget reports a redirect operator with its target in the
// next word: `>`, `2>>` or `>|`, but not `>out`, `2>&1` or `>&-`.
func redirectNeedsTarget(w string) bool {
	t := strings.TrimLeft(w, "0123456789")
	t = strings.TrimLeft(t, "&<>|")
	return t == ""
}

// simpleCmd is one simple command: its words, the text on its standard
// input (nil when none; scan sets a heredoc body, check a here-string or
// what a plain cat pipes in), how many words came before the heredoc, and
// the command it pipes into.
type simpleCmd struct {
	words   []string
	stdin   []rune
	stdinAt int
	next    *simpleCmd
}

// simpleCommands splits r into its simple commands. Quotes group words; an
// unquoted ; & | ( ) ` or newline ends a command; a heredoc body is not read
// as commands but kept as its command's stdin (fd 0 only), with the
// command substitutions of an unquoted body appended; a << inside (( )) is a
// shift. A command substitution inside double quotes is read by the same
// rules up to its closing ) or `, and its commands are appended.
func simpleCommands(r []rune, b *budget) []*simpleCmd {
	cmds, _ := scan(r, 0, 0, 0, b)
	return cmds
}

// maxNest bounds command substitutions nested in expanded text (double
// quotes or an unquoted heredoc body); past it a substitution is read as
// quoted text.
const maxNest = 16

// scan reads r from start. With stop set to ')' or '`', it returns at the
// unquoted stop rune that closes a substitution opened in expanded text,
// with the index of that rune; otherwise it reads to the end and returns
// len(r). Out of budget, it returns what it read in full, without the
// command it was in (or the one a cut substitution was in).
func scan(r []rune, start int, stop rune, nest int, b *budget) ([]*simpleCmd, int) {
	var (
		cmds     []*simpleCmd
		cmd      *simpleCmd // the command being read, once a heredoc names it
		pipeFrom *simpleCmd // the command whose | waits for its next stage
		words    []string
		cur      bytes.Buffer
		inWord   bool
		raw      rune      // the last rune written unquoted, 0 after quoted text
		heredocs []heredoc // pending: their bodies start at the next newline
		parens   []byte    // open parentheses: 'a' (( )), 's' $( ), 'p' ( )
		arith    int       // how many of parens are arithmetic
	)
	endWord := func() {
		if inWord {
			words = append(words, cur.String())
			cur.Reset()
			inWord = false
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
		if len(words) > 0 {
			c := current()
			c.words = words
			cmds = append(cmds, c)
			words = nil
			if pipeFrom != nil && pipeFrom != c {
				pipeFrom.next = c
				pipeFrom = nil
			}
		}
		cmd = nil
	}
	write := func(c rune) {
		cur.WriteRune(c)
		inWord = true
		raw = c
	}
	dropDollar := func() { // the $ before $'...' or $"..." is not part of the word
		cur.Truncate(cur.Len() - 1) // one byte: raw == '$' means it was the last write
	}
	isHeredoc := func(i int) bool { // << but not <<<
		return r[i] == '<' && i+1 < len(r) && r[i+1] == '<' && (i+2 >= len(r) || r[i+2] != '<')
	}
	for i := start; i < len(r); i++ {
		if !b.spend(1) {
			return cmds, len(r)
		}
		c := r[i]
		switch {
		case stop != 0 && c == stop && (stop != ')' || len(parens) == 0):
			endCmd()
			return cmds, i
		case c == '\\' && i+1 < len(r):
			i++
			if r[i] != '\n' { // a line continuation joins lines
				write(r[i])
				raw = 0 // an escaped rune starts nothing: \$'x' is $ and x
			}
		case c == '\'' && raw == '$': // $'...': ANSI-C quoting, its escapes decoded
			dropDollar()
			i = ansiC(r, i+1, &cur)
			inWord = true
			raw = 0
		case c == '\'':
			inWord = true
			for i++; i < len(r) && r[i] != '\''; i++ {
				cur.WriteRune(r[i])
			}
			raw = 0
		case c == '"':
			if raw == '$' { // $"...": locale quoting, read as "..."
				dropDollar()
			}
			inWord = true
			for i++; i < len(r) && r[i] != '"'; i++ {
				if r[i] == '\\' && i+1 < len(r) && strings.ContainsRune("\"\\$`", r[i+1]) {
					i++
				} else if sub, end, ok := substitution(r, i, nest, b); ok {
					cmds = append(cmds, sub...)
					i = end
					continue
				}
				cur.WriteRune(r[i])
			}
			raw = 0
		case c == '(':
			kind := byte('p')
			if raw == '$' {
				kind = 's'
			}
			endCmd()
			if i+1 < len(r) && r[i+1] == '(' {
				kind = 'a'
				i++
				arith++
			}
			parens = append(parens, kind)
		case c == ')':
			endCmd()
			if n := len(parens); n > 0 {
				if parens[n-1] == 'a' {
					arith--
					if i+1 < len(r) && r[i+1] == ')' {
						i++
					}
				}
				parens = parens[:n-1]
			}
		case (c == '&' || c == '|') && raw == '>',
			c == '&' && raw == '<',
			c == '&' && !inWord && i+1 < len(r) && r[i+1] == '>':
			write(c) // part of a redirect: >&2, <&0, >|, &>
		case c == '<' && i+2 < len(r) && r[i+1] == '<' && r[i+2] == '<':
			if !inWord || raw == 0 || strings.Trim(cur.String(), "0123456789") != "" {
				endWord() // sh<<<x: the here-string is a word of its own; 0<<< keeps its fd
			}
			cur.WriteString("<<<") // a here-string: its word follows
			inWord = true
			raw = 0
			i += 2
		case isHeredoc(i) && arith > 0:
			cur.WriteString("<<") // a shift inside (( )), not a heredoc
			inWord = true
			raw = 0
			i++
		case isHeredoc(i):
			fd := ""
			if inWord && raw != 0 && strings.Trim(cur.String(), "0123456789") == "" {
				fd = cur.String() // 3<<EOF: the digits name the fd, not a word
				cur.Reset()
				inWord = false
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
				case q == '\\':
					h.quoted = true
					if i++; i < len(r) && r[i] != '\n' {
						d.WriteRune(r[i])
						i++
					}
				default:
					d.WriteRune(q)
					i++
				}
			}
			i--
			if h.delim = d.String(); h.delim != "" || h.quoted { // <<'' ends at an empty line
				heredocs = append(heredocs, h)
			}
		case c == '\n':
			endCmd()
			pos := i + 1
			inSub := stop == ')' || (len(parens) > 0 && parens[len(parens)-1] == 's')
			for _, h := range heredocs {
				end, next := h.skip(r, pos, inSub)
				if !b.spend(next - pos) {
					return cmds, len(r)
				}
				body := r[pos:end:end] // a view of r, not a copy
				if h.owner != nil {
					h.owner.stdin, h.owner.stdinAt = body, h.at
				}
				if !h.quoted { // the shell expands it before the command runs
					cmds = append(cmds, substitutions(body, nest, b)...)
				}
				pos = next
			}
			i = pos - 1
			heredocs = nil
		case c == '|' && i+1 < len(r) && r[i+1] == '|':
			endCmd()
			i++
		case c == '|':
			var from *simpleCmd
			if len(words) > 0 || inWord {
				from = current()
			}
			endCmd()
			if from != nil {
				pipeFrom = from
			}
			if i+1 < len(r) && r[i+1] == '&' { // |& pipes stderr too
				i++
			}
		case c == ';' || c == '&' || c == '`':
			endCmd()
		case c == ' ' || c == '\t':
			endWord()
		case c == '#' && !inWord:
			for i < len(r) && r[i] != '\n' {
				i++
			}
			i--
		default:
			write(c)
		}
	}
	if b.left >= 0 { // a substitution cut by the budget cuts this command too
		endCmd()
	}
	return cmds, len(r)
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
			x, k := unicode.ToUpper(s[j+2]), j+2
			if x == '\\' && k+1 < len(s) && s[k+1] == '\\' {
				k++
			}
			if x == '?' {
				put(0x7f, false)
			} else {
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
		} else if sub, end, ok := substitution(r, i, nest, b); ok {
			cmds = append(cmds, sub...)
			i = end
		}
	}
	return cmds
}

// substitution reads the $( ) or ` ` that starts at r[i] in expanded text:
// its commands and the index of its closing rune. It is false when none
// starts there, or past maxNest, where the text is read as quoted.
func substitution(r []rune, i, nest int, b *budget) ([]*simpleCmd, int, bool) {
	if nest >= maxNest {
		return nil, i, false
	}
	switch {
	case r[i] == '$' && i+1 < len(r) && r[i+1] == '(' && (i+2 >= len(r) || r[i+2] != '('):
		sub, end := scan(r, i+2, ')', nest+1, b)
		return sub, end, true
	case r[i] == '`':
		sub, end := scan(r, i+1, '`', nest+1, b)
		return sub, end, true
	}
	return nil, i, false
}

type heredoc struct {
	delim  string
	tabs   bool       // <<- strips leading tabs from the closing line
	quoted bool       // a quoted delimiter: the body is not expanded
	owner  *simpleCmd // the command whose stdin it is; nil for another fd
	at     int        // how many of owner's words came before it
}

// skip reads h's body, which starts at r[from]: it returns the index where
// the closing line starts and the index just past it, both len(r) when the
// body never closes. Inside $( ), a closing line may go on with the ) that
// ends the substitution (`EOF)`); next is then that ).
func (h heredoc) skip(r []rune, from int, inSub bool) (end, next int) {
	delim := []rune(h.delim)
	i := from
	for i < len(r) {
		eol := i
		for eol < len(r) && r[eol] != '\n' {
			eol++
		}
		j := i
		for h.tabs && j < eol && r[j] == '\t' {
			j++
		}
		line := string(r[j:eol])
		if line == h.delim {
			return i, min(eol+1, len(r))
		}
		if inSub && strings.HasPrefix(line, h.delim+")") {
			return i, j + len(delim)
		}
		i = eol + 1
	}
	return len(r), len(r)
}
