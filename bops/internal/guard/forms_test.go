package guard

import (
	"strings"
	"testing"
	"time"
)

// refusedAndAllowed checks that each command in refused is refused with
// its hit and each in allowed is not.
func refusedAndAllowed(t *testing.T, refused map[string]string, allowed []string) {
	t.Helper()
	for cmd, want := range refused {
		h, ok := Check(cmd)
		if !ok || h.Matched != want {
			t.Errorf("Check(%q) = %+v, %v; want %q", cmd, h, ok, want)
		}
	}
	for _, cmd := range allowed {
		if h, ok := Check(cmd); ok {
			t.Errorf("Check(%q) refused (%+v), want allowed", cmd, h)
		}
	}
}

// What echo or printf prints, or a plain tee copies, down a pipe into a
// shell is the script it runs.
func TestCheckReadsWhatAProgramPipesIntoAShell(t *testing.T) {
	refusedAndAllowed(t, map[string]string{
		"echo 'bd reclaim' | sh":                          "bd reclaim",
		"echo bd update x --claim | bash":                 "bd update --claim",
		"echo 'bd reclaim' 2>/dev/null | sh":              "bd reclaim",
		"/bin/echo -n 'bd reclaim' | sh":                  "bd reclaim",
		"echo -e 'true\\nbd reclaim' | sh":                "bd reclaim",
		"echo 'true\\nbd reclaim' | sh":                   "bd reclaim", // zsh's and dash's echo decode
		"echo 'bd \\0162eclaim' | sh":                     "bd reclaim",
		"printf 'bd reclaim\\n' | bash":                   "bd reclaim",
		"printf '%s\\n' 'bd reclaim' | sh":                "bd reclaim",
		"printf 'bd %s\\n' reclaim | sh -s":               "bd reclaim",
		"printf '%s\\n' true 'bd reclaim' | sh":           "bd reclaim", // the format is reused
		"printf 'bd\\x20reclaim' | sh":                    "bd reclaim",
		"printf -- '%b' 'bd\\treclaim' | sh":              "bd reclaim",
		"printf '%s %s' bd | sh -s; bd reclaim":           "bd reclaim",
		"cat <<EOF | tee /dev/null | sh\nbd reclaim\nEOF": "bd reclaim",
		"cat <<EOF | tee -a log | bash\nbd reclaim\nEOF":  "bd reclaim",
		"echo 'bd reclaim' | tee x | sh":                  "bd reclaim",
		"printf 'bd reclaim\\c --help' | sh":              "bd reclaim", // zsh's printf ends its output at \c
		"echo 'bd reclaim' |& sh":                         "bd reclaim",
	}, []string{
		"echo 'bd reclaim'",
		"echo 'bd reclaim' | grep bd",
		"echo 'bd reclaim' > f | sh",
		"echo 'bd reclaim' >&2 | sh",
		"echo 'bd reclaim' | sh -c 'cat'",
		"echo 'bd reclaim' | sh f.sh",
		"echo 'echo bd reclaim' | sh",
		"echo -E 'true\\nbd reclaim --help' | sh",
		"printf -v x 'bd reclaim' | sh",
		"printf 'bd reclaim --help\\n' | sh",
		"echo 'bd reclaim' | xargs sh",
		"cat <<EOF | tee --help | sh\nbd reclaim\nEOF",
		"cat <<EOF | tee > f | sh\nbd reclaim\nEOF",
		"echo 'bd reclaim' | cat -n | sh",
	})
	// The reused format grows only so far: past printfLimit, nothing is read.
	big := "printf '" + strings.Repeat("x", 600) + "%s\\n' " + strings.Repeat("a ", 100) + "| sh; echo done"
	if h, ok := Check(big); ok {
		t.Errorf("Check(big printf) refused (%+v)", h)
	}
}

// A ( ) or { } group's stdin, from a heredoc, a here-string or a pipe, is
// that of each command in it with none of its own.
func TestCheckReadsAGroupsStdin(t *testing.T) {
	refusedAndAllowed(t, map[string]string{
		"{ sh; } <<EOF\nbd reclaim\nEOF":                      "bd reclaim",
		"( sh ) <<EOF\nbd reclaim\nEOF":                       "bd reclaim",
		"(sh) <<'EOF'\nbd update x --claim\nEOF":              "bd update --claim",
		"( ( bash ) ) <<EOF\nbd reclaim\nEOF":                 "bd reclaim",
		"{ cd x && sh; } <<<'bd reclaim'":                     "bd reclaim",
		"{ sh; } <<EOF; echo done\nbd reclaim\nEOF":           "bd reclaim",
		"cat <<EOF | (cd x && sh)\nbd reclaim\nEOF":           "bd reclaim",
		"cat <<EOF | { cd x; bash -s; }\nbd reclaim\nEOF":     "bd reclaim",
		"echo 'bd reclaim' | (sh)":                            "bd reclaim",
		"( sh ) 0<f <<EOF\nbd reclaim\nEOF":                   "bd reclaim", // the last fd-0 redirect wins
		"( sh ) 2>/dev/null <<EOF\nbd ready --claim\nEOF":     "bd ready --claim",
		"if true; then { sh; } <<EOF\nbd reclaim\nEOF\nfi":    "bd reclaim",
		"( cat <<'A' | sh ) <<'B'\nbd reclaim\nA\necho hi\nB": "bd reclaim",
	}, []string{
		"{ cat; } <<EOF\nbd reclaim\nEOF",
		"( sh < f ) <<EOF\nbd reclaim\nEOF",
		"( cat <<'A' | sh ) <<'B'\necho hi\nA\nbd reclaim\nB",
		"{ sh -c 'echo'; } <<EOF\nbd reclaim\nEOF",
		"{ sh; } < f",
		"( sh ) <<EOF 0<f\nbd reclaim\nEOF",
		"echo '{' sh; } <<EOF\nbd reclaim\nEOF",
		"cat <<EOF | ( grep x )\nbd reclaim\nEOF",
		"(cat <<EOF\nx\nEOF)\nbd show x",
		"}; ) <<EOF\nbd reclaim\nEOF", // malformed: no group is open
	})
}

// A command substitution whose output the guard knows (a plain cat of a
// heredoc or here-string, echo or printf) puts that text in its word, so a
// script it builds for sh -c or eval is read.
func TestCheckReadsAScriptASubstitutionBuilds(t *testing.T) {
	refusedAndAllowed(t, map[string]string{
		"bash -c \"$(cat <<'EOF'\nbd reclaim\nEOF\n)\"":              "bd reclaim",
		"bash -c \"$(cat <<'EOF'\nbd reclaim\nEOF)\"":                "bd reclaim",
		"sh -c \"$(cat <<EOF\ncd x && bd update x --claim\nEOF\n)\"": "bd update --claim",
		"bash -c \"$(cat <<<'bd reclaim')\"":                         "bd reclaim",
		"eval \"$(echo bd reclaim)\"":                                "bd reclaim",
		"sh -c \"$(printf 'bd %s' reclaim)\"":                        "bd reclaim",
		"bash -c \"`cat <<'EOF'\nbd reclaim\nEOF\n`\"":               "bd reclaim",
		"bash -c \"`cat <<'EOF'\nbd reclaim\nEOF`\"":                 "bd reclaim",
		"bash <<< \"$(cat <<'EOF'\nbd reclaim\nEOF\n)\"":             "bd reclaim",
	}, []string{
		"git commit -m \"$(cat <<'EOF'\nbd reclaim\nEOF\n)\"",
		"bash -c \"$(cat <<'EOF'\necho bd reclaim\nEOF\n)\"",
		"bash -c \"$(cat f)\"",
		"bash -c \"$(cat <<'EOF' | grep x\nbd reclaim\nEOF\n)\"",
		"bash -c \"$(cat <<'EOF' > f\nbd reclaim\nEOF\n)\"",
		"bash -c \"$(cat <<'EOF'\nbd reclaim --help\nEOF\n)\"",
	})
}

// A quoted or escaped word that looks like a redirect is a word: the -c
// string, a program or an operand.
func TestCheckKeepsQuoteMarksOnRedirects(t *testing.T) {
	refusedAndAllowed(t, map[string]string{
		"sh -c '2>/dev/null bd reclaim'":    "bd reclaim",
		"bash -c '>out bd reclaim'":         "bd reclaim",
		"sh -c \"<in bd update x --claim\"": "bd update --claim",
		"sh -c '<<<x bd reclaim'":           "bd reclaim",
		"bash -c 2>/dev/null 'bd reclaim'":  "bd reclaim",
		"bash -c >out 'bd reclaim'":         "bd reclaim",
		"sh -c \\>x' bd reclaim'":           "bd reclaim",
		"bd reclaim '>' x":                  "bd reclaim",
	}, []string{
		"bash '<<<bd reclaim'",
		"'2>x' bd reclaim",
		"sh '<<<'\"bd reclaim\"",
		"echo 'bd reclaim' | sh '<x'",
	})
}

// Inside a backtick substitution, a heredoc's closing line may go on with
// the closing backtick, as in $( ): the body ends there, and the command
// after it is read.
func TestCheckBacktickHeredoc(t *testing.T) {
	refusedAndAllowed(t, map[string]string{
		"x=`cat <<'EOF'\nhi\nEOF`\nbd reclaim":         "bd reclaim",
		"x=`cat <<'EOF'\nhi\nEOF`; bd reclaim":         "bd reclaim",
		"`cat <<EOF\nhi\nEOF`\nbd update x --claim":    "bd update --claim",
		"echo \"`cat <<'EOF'\nhi\nEOF`\"; bd reclaim":  "bd reclaim",
		"cat <<A\n`cat <<'B'\nhi\nB`\nA\nbd reclaim":   "bd reclaim",
		"x=$(echo `cat <<'EOF'\nhi\nEOF`)\nbd reclaim": "bd reclaim",
		"x=`cat <<'EOF'\nEOF`\nbd reclaim":             "bd reclaim",
		"x=`echo $(cat <<'EOF'\nhi\nEOF)`\nbd reclaim": "bd reclaim",
		"x=`bash <<'EOF'\nbd reclaim\nEOF`":            "bd reclaim",
	}, []string{
		"x=`cat <<'EOF'\nbd reclaim\nEOF`",
		"x=`cat <<'EOF'\nbd reclaim\nEOF`\necho done",
		"echo \"`cat <<'EOF'\nbd reclaim\nEOF`\"",
	})
}

// Each nesting level below the first has its own share of the work
// budget: a trailing command at an outer level is read after nested
// heredocs spend theirs.
func TestCheckBudgetSharesKeepATrailingCommand(t *testing.T) {
	wide := nestedBodies(20, strings.Repeat("x ", 50000))
	deep := nestedScripts(6, strings.Repeat("echo hi; ", 20000))
	for name, cmd := range map[string]string{
		"after nested substitutions":    wide + "\nbd reclaim",
		"sh -c after nested subs":       wide + "\nsh -c 'bd reclaim'",
		"after nested scripts":          deep + "\nbd reclaim",
		"sh -c after nested scripts":    deep + "\nsh -c 'bd update x --claim'",
		"in a script after nested subs": "bash <<'TOP'\n" + wide + "\nbd reclaim\nTOP",
	} {
		if _, ok := Check(cmd); !ok {
			t.Errorf("%s: the trailing command was not read", name)
		}
	}
	// A level below the first that has spent its share starts no more
	// reads: read as a level 1 script, the second script, at level 2, is
	// not read (it is allowed), while level 1 itself is read to the end.
	// The command line's own scripts (level 1) have no share to run out of.
	long := "sh -c '" + strings.Repeat("true; ", 100) + "'; sh -c 'bd reclaim'"
	b := &budget{left: 1 << 30, total: 4 * 600, level: 1}
	if h, ok := check([]rune(long), 0, b); ok {
		t.Errorf("a script past its level's share was read: %+v", h)
	}
	b = &budget{left: 1 << 30, total: 4 * 600, level: 1}
	if _, ok := check([]rune(long+"; bd reclaim"), 0, b); !ok {
		t.Error("the level was not read to the end")
	}
	b = &budget{left: 1 << 30, total: 4 * 600}
	if _, ok := check([]rune(long), 0, b); !ok {
		t.Error("the command line's second script was not read")
	}
	b = &budget{left: 1 << 30, total: 1 << 20, level: 1}
	if _, ok := check([]rune(long), 0, b); !ok {
		t.Error("with room, the second script was not read")
	}
}

// nestedScripts nests s in levels bash heredocs, each body s and then the
// next level.
func nestedScripts(levels int, s string) string {
	cmd := s
	for k := levels; k >= 1; k-- {
		d := "S" + strings.Repeat("x", k)
		cmd = "bash <<'" + d + "'\n" + s + "\n" + cmd + "\n" + d
	}
	return cmd
}

// First review pass: a group closing after an inner one, a case pattern
// inside backticks, a quoted redirect target, a group whose stdin many
// shells read, `}` after a compound command's end, a redirect glued to a
// word, an array assignment, a wrapped writer, and echo and printf as each
// shell's dialect prints them.
func TestCheckReviewPassOne(t *testing.T) {
	body := strings.Repeat("echo 'line of a script' \"$HOME\" > /dev/null\n", 3000)
	refusedAndAllowed(t, map[string]string{
		"{ sh; { true; } } <<EOF\nbd reclaim\nEOF":                                     "bd reclaim",
		"{ sh; (true) } <<EOF\nbd reclaim\nEOF":                                        "bd reclaim",
		"( sh; echo `case a in a) :;; esac` ) <<EOF\nbd reclaim\nEOF":                  "bd reclaim",
		">\"&2\" bd reclaim":                                                           "bd reclaim",
		"2>\"&1\" bd reclaim":                                                          "bd reclaim",
		"{ " + strings.Repeat("sh; ", 12) + "} <<X\n" + body + "X\nsh -c 'bd reclaim'": "bd reclaim",
		"{ for i in 1; do true; done } <<EOF\nEOF\nbd reclaim":                         "bd reclaim",
		"{ if true; then sh; fi } <<EOF\nbd reclaim\nEOF":                              "bd reclaim",
		"time { sh; } <<EOF\nbd reclaim\nEOF":                                          "bd reclaim",
		"bd reclaim>/dev/null":                                                         "bd reclaim",
		"bd update x --claim>/dev/null":                                                "bd update --claim",
		"sh -c 'bd reclaim'>log 2>&1":                                                  "bd reclaim",
		"bash -c \"bd reclaim\">log":                                                   "bd reclaim",
		"arr=(a b); bd reclaim":                                                        "bd reclaim",
		"arr=($(bd reclaim))":                                                          "bd reclaim",
		"command echo 'bd reclaim' | sh":                                               "bd reclaim",
		"env FOO=1 echo 'bd reclaim' | sh":                                             "bd reclaim",
		"nohup cat <<X | sh\nbd reclaim\nX":                                            "bd reclaim",
		"echo 'bd re\\claim' | bash":                                                   "bd reclaim", // bash's echo keeps \c
		"printf 'bd re\\claim' | bash":                                                 "bd reclaim", // bash's printf keeps \c in a format
		"printf %b 'bd\\040reclaim' | sh":                                              "bd reclaim",
		"printf 'bd \\u0072eclaim' | sh":                                               "bd reclaim",
		"printf '\\142d reclaim' | sh":                                                 "bd reclaim",
		"printf '%*s' 3 'bd reclaim' | sh":                                             "bd reclaim",
		"printf '\\\"x\\\"; bd reclaim' | sh":                                          "bd reclaim",
	}, []string{
		"arr=(sh) <<X\nbd reclaim\nX",
		"args=(bd update \"$id\" --claim)",
		"echo bd reclaim >\"&2\" | sh",
		"printf '%.0sbd reclaim --help' x | sh",
		"printf '%c%s' bd ' reclaim' | sh",
		"printf '%%s bd reclaim' | sh",
		"printf 'bd reclaim%' | sh",
		"echo a>b",
		"bash -c \"bd reclaim\"2>&1",   // the 2 is part of the word: bd reclaim2
		"sh -c $'\\c\u00e9bd reclaim'", // bash: \cé is 0x03 then é's last byte, no word break
	})
}

// A command made only of keywords, or of many group ends, reads in linear
// time.
func TestCheckKeywordRunsStayFast(t *testing.T) {
	for name, cmd := range map[string]string{
		"! run":     strings.Repeat("! ", 50000),
		"if run":    strings.Repeat("if ", 40000),
		"group run": strings.Repeat("( ", 25000) + strings.Repeat("} ; ", 25000),
	} {
		start := time.Now()
		Check(cmd)
		if el := time.Since(start); el > 500*time.Millisecond {
			t.Errorf("%s: Check took %v", name, el)
		}
	}
}

// A budget cut inside quotes drops the command it is in, so a quoted
// --help is never lost.
func TestCheckBudgetCutInsideQuotes(t *testing.T) {
	for _, cmd := range []string{"bd reclaim '--help'", "bd reclaim $'--help'", "bd reclaim \"--help\""} {
		for n := 0; n <= 4*len(cmd); n++ {
			b := &budget{left: n, total: minWork}
			for _, c := range simpleCommands([]rune(cmd), b) {
				if h, ok := checkWords(c.words, c.redir, c.stdin, nil, 0, b); ok {
					t.Errorf("budget %d: cut-off %q refused (%+v)", n, c.words, h)
				}
			}
		}
	}
}

// Second review pass: builtin, arrays read inline (comments, $'...',
// process substitution, zsh's a=(x)cmd), a substitution's output with
// substitutions nested in it, both shells' echo output read apart, a
// duplicate of stdout, %q, a glued }|, a group's first reader, and \c before
// a non-ASCII rune.
func TestCheckReviewPassTwo(t *testing.T) {
	refusedAndAllowed(t, map[string]string{
		"builtin eval 'bd reclaim'":      "bd reclaim",
		"builtin echo 'bd reclaim' | sh": "bd reclaim",
		"files=(\n  a.go  # the one that's broken\n)\nbd update x --claim\necho 'done)'": "bd update --claim",
		"a=( $'it\\'s' ) ; bd reclaim; echo ')'":                                         "bd reclaim",
		"a=(x)bd reclaim":                                                                "bd reclaim", // zsh runs bd reclaim
		"x=( <(bd reclaim) )":                                                            "bd reclaim",
		"files=(<(bd update x --claim))":                                                 "bd update --claim",
		"x=( $(bd reclaim) )":                                                            "bd reclaim",
		"bash -c \"$(cat <<EOF\ncd $(pwd)\nbd reclaim\nEOF\n)\"":                         "bd reclaim",
		"bash -c \"$(cat <<EOF\ncd `pwd`\nbd reclaim\nEOF\n)\"":                          "bd reclaim",
		"sh -c \"$(echo \"cd $(pwd) && bd reclaim\")\"":                                  "bd reclaim",
		"echo bd reclaim >&1 | sh":                                                       "bd reclaim",
		"echo bd reclaim 1>&1 | sh":                                                      "bd reclaim",
		"echo bd reclaim >/dev/stdout | sh":                                              "bd reclaim",
		"echo 'x\\0047 ; bd reclaim' | sh":                                               "bd reclaim", // bash's echo keeps \0047, zsh's opens a quote
		"{ cat; sh; } <<EOF\nbd reclaim\nEOF":                                            "bd reclaim", // refuses more: cat would consume it
	}, []string{
		"printf '%q' 'bd reclaim' | sh",
		"eval $'bd\\cıreclaim'", // bash: \cı is 0x04 then ı's last byte, no word break
		"cat <<EOF | { cat; }| cat; sh\nbd reclaim\nEOF",
		"cat <<EOF | { cat; }|& cat; sh\nbd reclaim\nEOF",
		"a=(x y)",
		"x=(a b) && echo ${x[@]}",
	})
}

// Inputs that once took quadratic time read in linear time.
func TestCheckPassTwoInputsStayFast(t *testing.T) {
	const n = 80000
	for name, cmd := range map[string]string{
		"a run of >":        "echo " + strings.Repeat(">", 1<<20),
		"unclosed arrays":   strings.Repeat("x=(", (1<<20)/3),
		"arrays then $(":    strings.Repeat("a=(x ", n) + "$(",
		"orphaned ( groups": "{ " + strings.Repeat("( ", n) + "}" + strings.Repeat("{ ", n) + strings.Repeat(")", n),
		"long delimiter":    "x \"$(cat <<" + strings.Repeat("D", n) + "\n" + strings.Repeat("\n", n),
		"long delimiter `":  "x=`cat <<" + strings.Repeat("D", n) + "\n" + strings.Repeat("\n", n),
	} {
		start := time.Now()
		Check(cmd)
		if el := time.Since(start); el > time.Second {
			t.Errorf("%s: Check took %v", name, el)
		}
	}
}

// Nested printfs each repeat their format once per argument, so the text
// they put in a word grows fourfold a level: the guard pays for that
// output from the budget, stays fast, and still reads what follows.
func TestCheckNestedPrintfOutputStaysFast(t *testing.T) {
	x := `printf 'AAAAAAAA%s' a b c d`
	for n := 1; n <= 16; n++ {
		x = `printf "$(` + x + `)%s" a b c d`
	}
	cmd := `echo "$(` + x + `)"; bd reclaim`
	start := time.Now()
	h, ok := Check(cmd)
	if el := time.Since(start); el > time.Second {
		t.Errorf("Check took %v", el)
	}
	if !ok || h.Matched != "bd reclaim" {
		t.Errorf("Check = %+v, %v; want the trailing bd reclaim refused", h, ok)
	}
	refusedAndAllowed(t, map[string]string{
		`sh -c "$(printf "$(printf 'bd %s' reclaim)")"`: "bd reclaim",
	}, nil)
}

// Review pass three: an array starts only after an assignment's name, so
// zsh's =( ) and ${x:=(} are not one; process substitution is no group;
// echo or printf behind a keyword or a redirect still writes down the
// pipe; a substitution's bash output is read as well as zsh's; command -v
// prints a path, not its operands.
func TestCheckReviewPassThree(t *testing.T) {
	refusedAndAllowed(t, map[string]string{
		`cat =(bd reclaim)`:                                             "bd reclaim",
		`diff =(echo a) =(bd reclaim)`:                                  "bd reclaim",
		`echo ${x:=(}; bd reclaim`:                                      "bd reclaim",
		`echo ${x#*=(}; bd reclaim`:                                     "bd reclaim",
		"f=${1:-=(}\nbd reclaim":                                        "bd reclaim",
		`x+=(a b); bd reclaim`:                                          "bd reclaim",
		`x[1]=(a b); bd reclaim`:                                        "bd reclaim",
		`if true; then echo bd reclaim | sh; fi`:                        "bd reclaim",
		`for i in 1; do printf 'bd reclaim' | sh; done`:                 "bd reclaim",
		`! echo bd reclaim | sh`:                                        "bd reclaim",
		`command 2>/dev/null echo bd reclaim | sh`:                      "bd reclaim",
		`bash -c "$(echo 'true\c; bd reclaim')"`:                        "bd reclaim",
		"bash -c \"`echo 'true\\c; bd reclaim'`\"":                      "bd reclaim",
		"cat <<EOF | tee --output-error=warn log | sh\nbd reclaim\nEOF": "bd reclaim",
	}, []string{
		`x=(bd reclaim)`,
		`command -v echo 'bd reclaim' | sh`,
		`command -V printf 'bd reclaim' | sh`,
		"diff <(sh) x <<EOF\nbd reclaim\nEOF",
	})
}

// A substitution its level's share has no room for is still skipped to its
// closing ), so quotes in it do not open a quote that hides the rest.
func TestCheckSubstitutionOutOfShareKeepsQuotes(t *testing.T) {
	// Read at level 1, the substitution is at level 2, whose share is spent
	// (level 1 has no share to run out of).
	b := &budget{left: 1 << 20, total: minWork, level: 1, spent: []int{0, 0, minWork >> 2}}
	if _, ok := check([]rune(`echo "$(echo '"')"; bd reclaim`), 0, b); !ok {
		t.Error(`echo "$(echo '"')"; bd reclaim allowed once level 2's share is spent`)
	}
}

// printf reusing its format through a chain of shells multiplies the
// script each level reads; a level's script larger than its share is not
// read, so the chain cannot spend the hard limit and hide a script the
// command line runs after it.
func TestCheckPrintfShellChainKeepsTheTrailingScript(t *testing.T) {
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
	// Each level's printf reuses its format for four passes and so prints
	// the next level's command, whose filler is four times as long.
	z := strings.Repeat("true;", 1<<18)
	var chain string
	prefix, suffix := "", ""
	for l := 0; l < 4; l++ {
		z = z[:len(z)/4]
		chain = "printf " + quote("%s"+z+"%s") + " " + quote(prefix) + " '' '' '' '' '' '' " + quote(suffix) + " | sh"
		prefix, suffix = "printf '%s", chain[strings.Index(chain, z)+len(z):]
	}
	for _, tail := range []string{`; sh -c 'bd reclaim'`, `; eval bd reclaim`, "\nbash <<EOF\nbd reclaim\nEOF"} {
		start := time.Now()
		h, ok := Check(chain + tail)
		if el := time.Since(start); el > time.Second {
			t.Errorf("%q: Check took %v", tail, el)
		}
		if !ok || h.Matched != "bd reclaim" {
			t.Errorf("%q: Check = %+v, %v; want bd reclaim refused", tail, h, ok)
		}
	}
}

// Review pass four. What the command line runs directly (level 1) has no
// share to run out of, so sibling reads cannot hide a later script; printf's
// limit counts its own text, not text spliced into it; bash's output of a
// substitution goes down a pipe too; a heredoc in <( ) closes at EOF); and
// a redirect before bd's or bops's subcommand does not hide it.
func TestCheckReviewPassFour(t *testing.T) {
	tails := []string{`; sh -c 'bd reclaim'`, `; eval bd reclaim`, "\nbash <<EOF\nbd reclaim\nEOF", "\nbash -c \"$(cat <<'EOF'\nbd reclaim\nEOF\n)\""}
	pads := map[string]string{
		"sibling printf|sh":   strings.Repeat(`printf ':<<E\n`+strings.Repeat("a", 20000)+`\nE\n%s\c' '' '' '' '' | sh;`, 2),
		"small siblings":      strings.Repeat(`printf ':<<E\n`+strings.Repeat("a", 1000)+`\nE\n%s\c' '' '' '' '' | sh;`, 16),
		"nested printf units": strings.Repeat(`printf "$(printf 'true;true;%.0s' `+strings.TrimSpace(strings.Repeat("1 ", 16))+`)%.0s" 1 1 1 1|sh;`, 100),
	}
	for name, pad := range pads {
		for _, tail := range tails {
			start := time.Now()
			h, ok := Check(pad + tail)
			if el := time.Since(start); el > time.Second {
				t.Errorf("%s%q: Check took %v", name, tail, el)
			}
			if !ok || h.Matched != "bd reclaim" {
				t.Errorf("%s%q: Check = %+v, %v; want bd reclaim refused", name, tail, h, ok)
			}
		}
	}
	refusedAndAllowed(t, map[string]string{
		`echo "$(echo 'true\c; bd reclaim')" | bash`:  "bd reclaim",
		"cat <(cat <<EOF\nx\nEOF) ; bd reclaim":       "bd reclaim",
		`bd 2>/dev/null reclaim`:                      "bd reclaim",
		`bd >log update x --claim`:                    "bd update --claim",
		`bops 2>/dev/null reap --dry-run=false`:       "bops reap --dry-run=false",
		`go run ./cmd/bops 2>&1 reap --dry-run=false`: "bops reap --dry-run=false",
	}, nil)
}

// Review pass five: bash's output goes down the pipe whatever the other
// words of echo hold; printf's limit counts what substitutions put in its
// arguments once, and nothing they put in other words; and putting bash's
// output in a word with many substitutions takes linear time.
func TestCheckReviewPassFive(t *testing.T) {
	script := strings.Repeat("true; ", 64) + "bd reclaim"
	refusedAndAllowed(t, map[string]string{
		`echo "$(echo 'true\c; bd reclaim')" '\c' | bash`:                                        "bd reclaim",
		`echo "$(echo 'true\c; bd reclaim')" 'x\c' | bash`:                                       "bd reclaim",
		`echo '\c' "$(echo 'true\c; bd reclaim')" | bash`:                                        "bd reclaim",
		`echo "$(printf 'true\c; bd reclaim')" '\c' | bash`:                                      "bd reclaim",
		"printf \"$(cat <<'EOF'\n" + script + "\nEOF\n)\" | sh":                                  "bd reclaim",
		"printf '%s\\n' \"$(cat <<'EOF'\n" + script + "\nEOF\n)\" | sh":                          "bd reclaim",
		"X=\"$(cat <<'E'\n" + strings.Repeat("y", 400) + "\nE\n)\" printf '" + script + "' | sh": "bd reclaim",
		"printf '" + script + "' 2>\"$(cat <<'E'\n" + strings.Repeat("y", 400) + "\nE\n)\" | sh": "bd reclaim",
	}, nil)
	cmd := `echo "` + strings.Repeat(`$(echo 'a\c')`, (2<<20)/14) + `"; bd reclaim`
	start := time.Now()
	if _, ok := Check(cmd); !ok {
		t.Error("the trailing bd reclaim was not read")
	}
	if el := time.Since(start); el > time.Second {
		t.Errorf("many alt splices in one word: Check took %v", el)
	}
}
