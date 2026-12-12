package guard

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
		if el := time.Since(start); el > speedLimit(500*time.Millisecond) {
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
		if el := time.Since(start); el > speedLimit(time.Second) {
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
	if el := time.Since(start); el > speedLimit(time.Second) {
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
		`bash <<<"$(echo 'true\c; bd reclaim')"`:                        "bd reclaim",
		`{ bash; } <<<"$(echo 'true\c; bd reclaim')"`:                   "bd reclaim",
		`cat <<<"$(echo 'true\c; bd reclaim')" | bash`:                  "bd reclaim",
		`bash -c "$(echo "$(echo 'true\c; bd reclaim')")"`:              "bd reclaim",
	}, []string{
		`x=(bd reclaim)`,
		`command -v echo 'bd reclaim' | sh`,
		`command -V printf 'bd reclaim' | sh`,
		"diff <(sh) x <<EOF\nbd reclaim\nEOF",
		`bash <<<"$(echo 'true\c; echo hi')"`,
		`{ bash; } <<<"$(echo 'true\c; echo hi')"`,
		`bash -c "$(echo "$(echo 'true\c; echo hi')")"`,
		// bash reads the last stdin redirect only.
		`bash <<<"$(echo 'true\c; bd reclaim')" <<<"true"`,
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
		if el := time.Since(start); el > speedLimit(time.Second) {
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
			if el := time.Since(start); el > speedLimit(time.Second) {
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
	if el := time.Since(start); el > speedLimit(time.Second) {
		t.Errorf("many alt splices in one word: Check took %v", el)
	}
}

// A newline inside an array assignment still starts the bodies of the
// heredocs pending on its line, so a body that ends inside the array is
// read as the heredoc's, not as array words.
func TestCheckHeredocBodyInsideAnArray(t *testing.T) {
	refusedAndAllowed(t, map[string]string{
		"cat <<EOF | sh; a=(\nbd reclaim\nEOF\n)":           "bd reclaim",
		"cat <<'EOF' | bash; a=( x\nbd reclaim\nEOF\n y )":  "bd reclaim",
		"bash <<EOF; a=(\nbd update x --claim\nEOF\n)":      "bd update --claim",
		"cat <<EOF; a=(\n$(bd reclaim)\nEOF\n)":             "bd reclaim",
		"cat <<EOF | sh; a=(\nx\nEOF\n)\nbd reclaim":        "bd reclaim",
		"a=(\nx\n)\nbd reclaim":                             "bd reclaim",
		"cat <<EOF | sh; a=( # comment\nbd reclaim\nEOF\n)": "bd reclaim",
		// In an array, EOF) does not close the body, in a nested scan too.
		"echo \"$(cat <<EOF; a=(x\nEOF)\nEOF\n); bd reclaim)\"":    "bd reclaim",
		"cat <<X\n$(cat <<EOF; a=(x\nEOF)\nEOF\n); bd reclaim)\nX": "bd reclaim",
		// Inside backticks the closing backtick still ends the body.
		"echo \"`cat <<EOF; a=(\nEOF`\"\nbd update X --claim": "bd update --claim",
		"echo \"`cat <<EOF; a=(\nx`\"; bd reclaim":            "bd reclaim",
		// The closing backtick ends the arrays open in its text too, so
		// the backtick after it opens a substitution, not closes one.
		"echo \"$(echo `sh <<'EOF'; a=( x\nx`\n`bd reclaim`)\"": "bd reclaim",
		"echo `a=(x`\n`bd reclaim`":                             "bd reclaim",
		"a=(`b=(x`\n`bd reclaim`)":                              "bd reclaim",
		// A << among an array's words opens no heredoc: bash rejects it
		// and reads on, so the lines after it stay words or commands.
		"a=(x <<'E'\n$(bd reclaim)\nE\ny)": "bd reclaim",
		// bash 5.x's reading of a heredoc in an array is not settled, so
		// the line is also read with the array's lines as words (see
		// inspect): what either reading runs is refused.
		"cat <<'EOF'; a=(\n$(bd reclaim)\nEOF\n)": "bd reclaim",
		// bash 5.3 ends this body at EOF) inside $( ), so the line after
		// the substitution runs.
		"echo \"$(cat <<EOF | sh; a=(\nEOF)\n)\" y\nEOF\nbd update x --claim": "bd update --claim",
		"echo \"$(cat <<EOF | sh; a=(\nEOF)\nEOF)\"\nbd reclaim":              "bd reclaim",
		"x=$(sh <<-EOF; a=(\nx\nEOF)) y\nEOF\nbd update x --claim":            "bd update --claim",
		// bash 5.3 rejects the line with << among array words and runs the
		// next line as a command.
		"a=(x <<EOF\nbd reclaim\n)\nX\n)\" y\nEOF\nbd update x --claim":      "bd reclaim",
		"( a=(x <<EOF\nbd reclaim\nEOF)\nX\n)\" y\nEOF\nbd update x --claim": "bd reclaim",
		"echo \"$(a=(x <<EOF\nbd reclaim\nx)\n) y\nEOF\nbd update x --claim": "bd reclaim",
		"a=(x <<EOF\nbd reclaim\nEOF\n)":                                     "bd reclaim",
		"a=(x y\n z <<EOF\nbd reclaim\nEOF\n)":                               "bd reclaim",
		// So do ; & | < and > among the words (but <( and >( ).
		"a=( x;\nbd reclaim":           "bd reclaim",
		"a=( x|\nbd reclaim":           "bd reclaim",
		"a=( x &&\n`(`bd reclaim``":    "bd reclaim",
		"a=( x;\n`(`bd reclaim``":      "bd reclaim",
		"a=( x;\n`$(`bd reclaim``":     "bd reclaim",
		"a=( x|\n`a=( `bd reclaim``":   "bd reclaim",
		"a=( x>\n`a=( `bd reclaim`#``": "bd reclaim",
		// and ( that opens no $( <( or >(, an extglob's @( included.
		"a=(x (y)\nbd reclaim":        "bd reclaim",
		"a=(x\n(y)\nbd reclaim\n)":    "bd reclaim",
		"a=(@(x) ?(y)\nbd reclaim\n)": "bd reclaim",
		// A quoted or escaped ${, or one a substitution prints, opens no
		// ${ }.
		"a=('${';\nbd reclaim":                   "bd reclaim",
		"a=(\\${;\nbd reclaim":                   "bd reclaim",
		"a=(x $'${' ;\nbd reclaim\n)":            "bd reclaim",
		"a=(x \"$(echo '${')\" ;\nbd reclaim\n)": "bd reclaim",
		"a=('${'<<E\nbd reclaim\nE\n)":           "bd reclaim",
		// A substitution among the words does not end the word: b=( after
		// it is an error, not an array.
		"a=($(:)b=(\nbd reclaim":      "bd reclaim",
		"a=(`:`b=(\nbd reclaim":       "bd reclaim",
		"a=(<(:)b=(\nbd reclaim":      "bd reclaim",
		"a=($(:)b=(x)\nbd reclaim\n)": "bd reclaim",
		"a=(`:`'${';\nbd reclaim":     "bd reclaim",
		// $$ is a parameter: the ( after it opens nothing.
		"a=(x $$(y)\nbd reclaim": "bd reclaim",
		"a=($$()\nbd reclaim":    "bd reclaim",
		// bash reads no pending body at a newline inside ${ }, $( ), $(( )),
		// $[ ] or <( ), in an array or not.
		"cat <<F; a=(${x:-\n}&\nbd reclaim":    "bd reclaim",
		"cat <<F; a=($((\n1))&\nbd reclaim":    "bd reclaim",
		"cat <<F; a=($(\n)&\nbd reclaim":       "bd reclaim",
		"cat <<F; a=(<(\n)&\nbd reclaim":       "bd reclaim",
		"cat <<F; a=($[\n1]&\nbd reclaim":      "bd reclaim",
		"cat <<F; a=(${x:-$(\n)}&\nbd reclaim": "bd reclaim",
		"cat <<F; x=$(\nbd reclaim\nF\n)":      "bd reclaim",
		"cat <<F; a=(x $(\nbd reclaim\nF\n))":  "bd reclaim",
		// The rows below need the first reading: the earlier one reads
		// `echo '` as backtick text that hides bd reclaim. A ${ } is its
		// own frame's, extglob may be on, and name=( in ${ } opens nothing.
		"a=(${x:-$(echo })x;y}) ; echo `echo '`; bd reclaim; echo '`'":     "bd reclaim",
		"a=(${x:-$(b=(q))x;y}) ; echo `echo '`; bd reclaim; echo '`'":      "bd reclaim",
		"shopt -s extglob\na=(@(x)) ; echo `echo '`; bd reclaim; echo '`'": "bd reclaim",
		"echo ${x- a=(}; echo `echo '`; bd reclaim; echo '`'":              "bd reclaim",
		"cat <<F; a=(${x:-\n}) ; echo `echo '`; bd reclaim; echo '`'":      "bd reclaim",
	}, []string{
		"cat <<EOF; a=(\nbd reclaim\nEOF\n)",
		"a=(\nbd reclaim\n)",
		"cat <<EOF; a=(\nx\nEOF\n)\necho ok",
		"a=(<(echo x) y)\necho ok",
		"a=($(echo x) y\nbd reclaim\n)",
		// A ; inside ${ } is part of the word.
		"a=(${x:-;} \nbd reclaim\n)",
		"a=(${x:-${y:-;}} \nbd reclaim\n)",
		"a=(\"${x:-;}\" \nbd reclaim\n)",
	})
}

// An array assignment that holds text bash 5.x rejects (a ; & | < > or ( among
// its words, a << included) is refused whole, failing closed, even where no
// line after the error runs a bd claim: bash drops the array and runs the
// following lines, which the guard would otherwise have to model exactly. A
// claim the lines after it run is still named as itself.
func TestCheckRefusesAnArrayHoldingTextBashRejects(t *testing.T) {
	arr := arrayRejected.Matched
	refusedAndAllowed(t, map[string]string{
		// The bops-brtq shape: bash rejects the << and runs bd reclaim.
		"a=(x <<'E'\nbd reclaim\nE\ny)": "bd reclaim",
		// The same shape with nothing the guard knows after it.
		"a=(x <<'E'\necho hi\nE\ny)":  arr,
		"a=(x <<E\nE\ny)":             arr,
		"a=(x; y)":                    arr,
		"a=(x | y)":                   arr,
		"a=(x & y)":                   arr,
		"a=(x > f)":                   arr,
		"a=(x < f)":                   arr,
		"a=(x (y))":                   arr,
		"a+=(x;)":                     arr,
		"a[1]=(x;)":                   arr,
		"export a=(x;y)":              arr,
		"echo ok; a=(x;\necho hi\n)":  arr,
		"cat <<EOF | sh; a=(x;)\nEOF": arr,
		"sh -c 'a=(x;y)'":             arr,
		"echo \"$(a=(x;y))\"":         arr,
		"a=(@(x) y)":                  arr, // extglob is off unless the line turns it on
	}, []string{
		// Ordinary arrays, and text bash accepts in them.
		"a=(x y z)",
		"a=(x y z); echo \"${a[@]}\"",
		"a=(\nx\ny\n)",
		"a=(x # y;z\n)",
		"a=('x;y' \"y|z\" w\\;v \\<x)",
		"a=($(echo x) <(echo y) >(cat))",
		"a=(${x:-;} ${y:-a|b})",
		"a=(\"$(echo ';')\" `echo '|'`)",
		"a+=(x) ; b=(y) || true",
		"shopt -s extglob\na=(@(x) ?(y))",
		"echo 'a=(x;y)'",
		"echo a=\\(x\\;y\\)",
		"cat <<'EOF'\na=(x;y)\nEOF",
	})
	// The refusal says what it refused and what to do instead.
	h, ok := Check("a=(x <<'E'\necho hi\nE\ny)")
	if !ok {
		t.Fatal("array with << was not refused")
	}
	for _, want := range []string{"array assignment", "holding text bash rejects"} {
		if !strings.Contains(h.Matched, want) {
			t.Errorf("Matched = %q, want it to contain %q", h.Matched, want)
		}
	}
	if !strings.Contains(h.Why, "<<") || !strings.Contains(h.Why, "inside its parentheses") {
		t.Errorf("Why = %q, want it to name << and the parentheses", h.Why)
	}
	if !strings.Contains(h.Use, "quote that text") || !strings.Contains(h.Use, "move it out of the array") {
		t.Errorf("Use = %q, want it to say to quote the text or move it out of the array", h.Use)
	}
}

// The shell cuts backtick text at its first unescaped backtick, quotes or
// not, and drops one level of \\, \` and \$ escapes before it parses it,
// so a heredoc inside a double-quoted backtick substitution ends there,
// with a delimiter line or without one, what follows the backtick is read
// as the text around it, and \` inside opens a substitution of its own.
func TestCheckBacktickTextIsCutAndUnescaped(t *testing.T) {
	refusedAndAllowed(t, map[string]string{
		"echo \"`cat <<EOF\nx`\"; bd reclaim":               "bd reclaim",
		"echo \"`cat <<EOF\nx`\"\nbd update X --claim\nEOF": "bd update --claim",
		"echo \"`cat <<'EOF'\nx\\\\`\"; bd reclaim":         "bd reclaim", // \\ escapes itself, not the backtick
		"echo \"`cat <<EOF\nEOF`\"; bd reclaim":             "bd reclaim",
		"echo \"`cat <<-EOF\n\tx\n\tEOF`\"; bd reclaim":     "bd reclaim",
		// A \` in backtick text is a backtick once the text is cut.
		"echo \"`echo \\`bd reclaim\\``\"":                              "bd reclaim",
		"echo \"`cat <<EOF\n\\`bd reclaim\\`\n`bd reclaim``\"":          "bd reclaim",
		"echo \"`cat <<EOF\n`bd reclaim`\n\\`bd reclaim\\``\"":          "bd reclaim",
		"echo \"`echo \\$(bd reclaim)`\"":                               "bd reclaim",
		"echo \"`cat <<EOF | sh\necho \\`echo\\`\nbd reclaim\nEOF\n`\"": "bd reclaim",
		// The body's own substitutions are still read.
		"echo \"`cat <<EOF\n$(bd reclaim)\nEOF\n`\"": "bd reclaim",
		// Top-level backticks: whatever opened in their text ends at the
		// closing backtick.
		"echo `echo $(cat <<EOF; a=(\nx`\n`bd reclaim`":  "bd reclaim",
		"echo `echo $(x`; bd reclaim":                    "bd reclaim",
		"echo `cat <<EOF\nx\nEOF\n`; bd reclaim":         "bd reclaim",
		"echo `echo $(cat <<EOF\nx\nEOF\n)`; bd reclaim": "bd reclaim",
		// The cut comes first: a backtick in a double quote, in a $( ) or
		// at the end of a heredoc delimiter in backtick text still cuts it.
		"`echo \"`cat <<EOF\n`bd reclaim`":                 "bd reclaim",
		"echo `echo \"`cat <<EOF\n`bd reclaim`":            "bd reclaim",
		"`echo \"$(echo \"`cat <<EOF\n`bd reclaim`":        "bd reclaim",
		"`: \"$(: \"`<<EOF\n`bd reclaim`":                  "bd reclaim",
		"`echo \"$(echo $(echo \"`cat <<EOF\n`bd reclaim`": "bd reclaim",
		"a=( `cat <<EOF`\n)\n`bd reclaim`":                 "bd reclaim",
		"a=( `<<EOF`\n)\n`bd reclaim`":                     "bd reclaim",
		"a=( `cat <<EOF` x\n)\necho `bd reclaim`":          "bd reclaim",
		"echo `cat <<'EOF'`\nbd reclaim":                   "bd reclaim",
		"x=`\\\\bd reclaim`":                               "bd reclaim",
		"echo `echo \"\\$(bd reclaim)\"`":                  "bd reclaim",
		"`} <<'EOF'`#$(bd reclaim)\nEOF` }":                "bd reclaim",
		"echo `x`#$(bd reclaim)":                           "bd reclaim",
		// Bodies opened in backticks inside $( ) end at the backtick too.
		"echo \"$(echo `cat <<E <<EOF\nEOF`\n`bd reclaim`)\"\nEOF\n`; bd reclaim": "bd reclaim",
		"echo \"$(echo `cat <<E <<EOF\nx`\n`bd reclaim`)\"\nEOF\n`; bd reclaim":   "bd reclaim",
		// and \` in them is a backtick, in a word, a quote or a body.
		"echo `echo \\`bd reclaim\\``":                              "bd reclaim",
		"echo `echo \"\\`bd reclaim\\`\"`":                          "bd reclaim",
		"a=(`cat <<EOF; a=(\n`bd reclaim`\n\\`bd reclaim\\``)":      "bd reclaim",
		"echo \"$(echo `cat <<E\n\\`bd reclaim\\`\nx`)\"\nE\n`; x`": "bd reclaim",
		// Backtick text glued to a word, or in a heredoc delimiter, is
		// part of the word, spaces and all.
		"a=(`\"`) bd reclaim":               "bd reclaim",
		"<<<`<<`E bd reclaim":               "bd reclaim",
		"cat <<`x y`\nx\n`x y`\nbd reclaim": "bd reclaim",
		// In double quotes \" in backtick text is a quote.
		"echo \"`sh -c \\\"bd reclaim\\\"`\"": "bd reclaim",
		// Backtick text is read however deep it sits.
		strings.Repeat("$(", maxNest) + "`bd reclaim`" + strings.Repeat(")", maxNest): "bd reclaim",
	}, []string{
		"echo `cat <<EOF\nbd reclaim\nEOF\n`",
		"echo \"`cat <<'EOF'\nbd reclaim\nEOF`\"",
		"echo \"`cat <<EOF\nbd reclaim`\"",
		"echo \"`echo 'bd reclaim`'\"",
		"echo \"`echo \\\\`bd reclaim\"",
	})
}

// Deep nesting with many newlines or \` costs no more than the runes read:
// nothing walks the open substitutions at each one.
func TestCheckDeepNestingStaysLinear(t *testing.T) {
	for _, cmd := range []string{
		"$(" + strings.Repeat("$(", 30000) + strings.Repeat("\n", 60000),
		strings.Repeat("(", 60000) + strings.Repeat("\\`", 30000),
		"a=(<< " + strings.Repeat("(", 60000) + strings.Repeat("\n", 60000),
		// Heredocs pending outside a $( ) or ${ } wait at each newline in it.
		"cat" + strings.Repeat(" <<A", 30000) + "; x=$(" + strings.Repeat("\n", 30000) + ")\n",
		"cat" + strings.Repeat(" <<A", 30000) + "; a=(${x:-" + strings.Repeat("\n", 30000) + "}\n",
	} {
		start := time.Now()
		Check(cmd)
		if el := time.Since(start); el > speedLimit(200*time.Millisecond) {
			t.Errorf("%d runes: Check took %v", len(cmd), el)
		}
	}
}

// The earlier reading charges spliced output to the level's share as the
// guard did before, so a substitution it skipped then, whose output the
// guard models wrongly (bash drops the NUL), is still skipped and the word
// after it still read.
func TestCheckEarlierReadingKeepsItsBudget(t *testing.T) {
	cmd := "bash <<'A'\n" + strings.Repeat("\"$(printf xxxxxxxxxxxxxxxxxxxx%.0s 1 1 1 1 1 1 1 1 1 1 1 1)\"\n", 57) + "\"$(printf '\\0')\"bd reclaim\nA"
	if h, ok := Check(cmd); !ok || h.Matched != "bd reclaim" {
		t.Errorf("Check = %+v, %v; want bd reclaim refused", h, ok)
	}
}

// bash 5.3's reading at the edges of an array's syntax errors, of a body
// read inside an array, and of ${ } in double quotes.
func TestCheckBash5ArrayEdges(t *testing.T) {
	refusedAndAllowed(t, map[string]string{
		// A body read inside an array is read again after it, to a
		// delimiter of the body's own text: its owner reads the rest.
		"sh <<EOF; a=(\nEOF\n) <<X\nEOF\nbd reclaim\nX":           "bd reclaim",
		"sh <<EOF; a=(x\nfoo\nEOF\n) ; : <<X\nEOF\nbd reclaim\nX": "bd reclaim",
		// After the error rune bash looks one rune ahead, so a \ newline
		// there joins the next line to the one it drops.
		"a=(x;\\\n: <<EOF\nbd reclaim\nEOF":     "bd reclaim",
		"a=(x|\\\n: <<'EOF'\nbd reclaim\nEOF":   "bd reclaim",
		"a=(x (\\\n: <<EOF\nbd reclaim\nEOF":    "bd reclaim",
		"a=(x;\\\n'\nbd reclaim\n'":             "bd reclaim",
		"a=(x;\\\n\\\n: <<EOF\nbd reclaim\nEOF": "bd reclaim",
		// In a ${ } in double quotes, \" in backtick text stays.
		"echo \"${x:-`echo \\\"\\\\'; bd reclaim; echo \\\\'\\\"`}\"": "bd reclaim",
		// \$ is a $ of its own: \$$( is $ then $( .
		"a=(\\$$(echo `echo \\`bd reclaim\\``))": "bd reclaim",
		// Only a shopt that sets extglob makes @( a pattern.
		"echo extglob; a=(@(x)\nbd reclaim\n)": "bd reclaim",
		"# extglob\na=(@(x)\nbd reclaim\n)":    "bd reclaim",
		// << in a ${ } opens no heredoc.
		"echo ${x:-<<EOF}\nbd reclaim\nEOF": "bd reclaim",
		// $$ is a parameter before { and [ too, and ( ) in a ${ } are
		// part of its word.
		"a=($${ ;\nbd reclaim\n)":   "bd reclaim",
		"a=(x $$[ ;\nbd reclaim\n)": "bd reclaim",
		"a=(${x:-(} )\nbd reclaim":  "bd reclaim",
		// A body re-read after each of many arrays is expanded once, so
		// it cannot spend the reading's budget.
		strings.Repeat("bash <<E; a=(\nE\n)\n", 200) + "a=(x (y)\nbd reclaim\n": "bd reclaim",
		// ] closes only a $[ and } only a ${, ( ) and # in them are part
		// of the word, and in them << and name=( open nothing.
		"echo ${a[0]:-<<E}\nbd reclaim\nE":  "bd reclaim",
		"echo ${x:-]<<E}\nbd reclaim\nE":    "bd reclaim",
		"echo $[1}<<E]\nbd reclaim\nE":      "bd reclaim",
		"echo ${x[0]:- a=(}\nbd reclaim\n)": "bd reclaim",
		"echo ${x/(/<<E}\nbd reclaim\nE":    "bd reclaim",
		"echo ${x/(/ a=(}\nbd reclaim":      "bd reclaim",
		"a=(${x:- #}\n;\nbd reclaim\n)":     "bd reclaim",
		"a=(${x:-\n#}\n;\nbd reclaim\n)":    "bd reclaim",
		// The lookahead ends at a two-rune operator.
		"a=(x|\\\n|\\\nbd reclaim": "bd reclaim",
		"a=(x>\\\n>\\\nbd reclaim": "bd reclaim",
		"a=(x;\\\n&\\\nbd reclaim": "bd reclaim",
		// A \ newline joins $ and $( into $$( .
		"a=($\\\n$( <<E\nbd reclaim\nE": "bd reclaim",
		// Only a shopt command that sets extglob counts.
		"echo shopt extglob; a=(@(x)\nbd reclaim\n)": "bd reclaim",
		"# shopt -s extglob\na=(@(x)\nbd reclaim\n)": "bd reclaim",
		"a=(@(x)\nbd reclaim\n) # shopt extglob":     "bd reclaim",
		// A ) in a ${ } or $[ ] does not close the $( ) it is in.
		"echo \"$(echo ${x:-)} ; bd reclaim)\"":    "bd reclaim",
		"cat <<E\n$(echo ${x:-)} ; bd reclaim)\nE": "bd reclaim",
		"echo \"$(echo $[ ( 1 ) ] ; bd reclaim)\"": "bd reclaim",
	}, []string{
		"shopt -s extglob\na=(@(x)\nbd reclaim\n)",
	})
}

// A command substitution in a leading assignment's value (BEADS_DIR=$(…))
// does not hide the bd claim after it (bops-w64u).
func TestCheckAssignmentSubstitutionKeepsTheClaim(t *testing.T) {
	refusedAndAllowed(t, map[string]string{
		"BEADS_DIR=$(git rev-parse --show-toplevel)/.beads bd update x --claim": "bd update --claim",
		"BEADS_DIR=$(pwd)/.beads bd update x --claim":                           "bd update --claim",
		"BEADS_DIR=\"$(pwd)/.beads\" bd update x --claim":                       "bd update --claim",
		"BEADS_DIR=`pwd`/.beads bd update x --claim":                            "bd update --claim",
		"BEADS_DIR=$(cd .. && pwd)/.beads bd ready --claim":                     "bd ready --claim",
		"BEADS_DIR=$(echo x)/.beads BEADS_ACTOR=$(whoami) bd reclaim":           "bd reclaim",
		"BEADS_DIR=${HOME:-$(pwd)}/.beads bd update x --claim":                  "bd update --claim",
		"BEADS_DIR=$(dirname $(pwd))/.beads bd update x --claim":                "bd update --claim",
		"env BEADS_DIR=$(pwd)/.beads bd update x --claim":                       "bd update --claim",
		"BEADS_DIR=$(pwd)/.beads env bd update x --claim":                       "bd update --claim",
		"cd x && BEADS_DIR=$(pwd)/.beads bd update x --claim":                   "bd update --claim",
		"BEADS_DIR=$(printf %s \"$PWD\")/.beads bd update x --claim":            "bd update --claim",
		"BEADS_DIR=$((1+1)) bd update x --claim":                                "bd update --claim",
		"BEADS_DIR=<(echo x) bd update x --claim":                               "bd update --claim",
		"BEADS_DIR=$(pwd)/.beads sh -c 'bd update x --claim'":                   "bd update --claim",
		"BEADS_DIR=$((1))/.beads bd update x --claim":                           "bd update --claim",
		"BEADS_DIR=$(( $(bd reclaim) + 1 ))/.beads true":                        "bd reclaim",
		"BEADS_DIR=x$(pwd)y$(pwd)z bd update x --claim":                         "bd update --claim",
		"BEADS_DIR=$(pwd)\"/x\"`pwd`/.beads bd update x --claim":                "bd update --claim",
		"BEADS_DIR=$(pwd)/.beads\nbd update x --claim":                          "bd update --claim",
		"BEADS_DIR=$(cat <<EOF\nx\nEOF\n)/.beads bd update x --claim":           "bd update --claim",
		"BEADS_DIR=$(bd reclaim)/.beads true":                                   "bd reclaim",
		"BEADS_DIR=`bd reclaim`/.beads true":                                    "bd reclaim",
		"bash -c 'BEADS_DIR=$(pwd)/.beads bd update x --claim'":                 "bd update --claim",
		"cat <<EOF $(true) | sh\nbd reclaim\nEOF":                               "bd reclaim",
		// Quotes and substitutions in a $(( )) are read as anywhere else:
		// a ( or ) in them does not end it early or late, so it cannot
		// eat the rest of the line where only the first reading sees it.
		"echo $(( $(echo \"(\" >/dev/null; echo 1) )); echo `echo '`; bd reclaim; echo '`'": "bd reclaim",
		"x=$(( $(echo \"(\" >/dev/null; echo 1) )) ; echo `echo '`; bd reclaim; echo '`'":   "bd reclaim",
		"echo $(( '(' )) ; bd reclaim":      "bd reclaim",
		"echo $(( \"))))\" )) ; bd reclaim": "bd reclaim",
		"echo $((bd update x --claim))":     "bd update --claim",
		// A heredoc left open at the end of an unquoted $( ) is read at
		// the next newline as the guard read it before, not dropped, so its
		// body is not read as commands.
		"echo `echo '`; x=$(cat <<EOF)\n\"\nEOF\nbd reclaim":        "bd reclaim",
		"echo `echo '`; echo $(cat <<EOF)\n\"\nEOF\nbd reclaim":     "bd reclaim",
		"echo `echo '`; x=$(cat <<'EOF')\n\"\nEOF\nbd reclaim":      "bd reclaim",
		"echo `echo '`; x=$(cat <<EOF; true)\n\"\nEOF\nbd reclaim":  "bd reclaim",
		"echo `echo '`; x=$(cat <<EOF)$(true)\n\"\nEOF\nbd reclaim": "bd reclaim",
		"echo `echo '`; x=$( (cat <<EOF) )\n\"\nEOF\nbd reclaim":    "bd reclaim",
		// The inline reading only adds refusals: a group's stdin reaching a
		// shell in a substitution, and a case pattern's ) inside one, are
		// still read as the first reading reads them.
		"echo `echo '`; echo bd reclaim | ( x=$(sh) )":          "bd reclaim",
		"echo `echo '`; { x=$(sh); } <<EOF\nbd reclaim\nEOF":    "bd reclaim",
		"echo `echo '`; echo $(case x in x) bd reclaim;; esac)": "bd reclaim",
		"echo `echo '`; : x$(case x in x) bd reclaim;; esac)y":  "bd reclaim",
		// << in a $(( )) is a shift, so it opens no heredoc to swallow
		// the lines after it.
		"echo $((1<<2\n)); echo `echo '`; bd reclaim; echo '`'": "bd reclaim",
		"BEADS_DIR=$((1<<2))/.beads bd update x --claim":        "bd update --claim",
	}, []string{
		"BEADS_DIR=$(pwd)/.beads bd update x --status open",
		"BEADS_DIR=$(pwd)/.beads bd show x",
		"BEADS_DIR=$(pwd)/.beads bd update x --claim --help",
	})
	// Unquoted substitutions are read at their own level, as before, so
	// deep nesting with a long sibling spends no nested level's share and
	// cannot hide a later one, beside a line only the first reading reads.
	s := "echo $(echo " + strings.Repeat("P", 200) + ") $(bd reclaim)"
	for range 9 {
		s = "echo $(" + s + ")"
	}
	for _, cmd := range []string{s, "echo `echo '`; " + s + "; echo '`'"} {
		if h, ok := Check(cmd); !ok || h.Matched != "bd reclaim" {
			t.Errorf("Check(%q) = %+v, %v; want bd reclaim refused", cmd, h, ok)
		}
	}
	// A substitution read again after its inline read left a heredoc
	// pending is read again once: nothing under it, backtick text
	// included, is read inline again, so nesting cannot double the work
	// at each level and spend the budget a later command is read with.
	for _, depth := range []int{8, 20, 32} {
		s := "true"
		for d := range depth {
			if d%4 == 3 {
				s = "`" + strings.NewReplacer(`\`, `\\`, "`", "\\`").Replace(s) + "`"
			} else {
				s = "$(cat <<E " + s + ")"
			}
		}
		cmd := "x=" + s + "; echo `echo '`; bd reclaim; echo '`'\n" + strings.Repeat("E\n", depth)
		start := time.Now()
		h, ok := Check(cmd)
		if el := time.Since(start); el > speedLimit(time.Second) {
			t.Errorf("depth %d: Check took %v", depth, el)
		}
		if !ok || h.Matched != "bd reclaim" {
			t.Errorf("depth %d: Check = %+v, %v; want bd reclaim refused", depth, h, ok)
		}
	}
}

// The output splice charges for a substitution's known text has its own
// allowance at each level, apart from the share plain reading spends, so
// sibling printf substitutions in a level-1 script cannot spend level 2's
// share and hide a later level-2 command.
func TestCheckSpliceChargesKeepLevelTwoReading(t *testing.T) {
	// A format whose nine uses stay under printfLimit: output almost five
	// times the line's own text, more than level 2's share of total.
	line := `echo "$(printf '` + strings.Repeat("x", 40) + `%s' 1 2 3 4 5 6 7 8 9)"` + "\n"
	for _, n := range []int{40, 200} {
		cmd := "bash <<'A'\n" + strings.Repeat(line, n) + "A\nbash <<'B'\necho \"$(bd reclaim)\"\nB"
		start := time.Now()
		h, ok := Check(cmd)
		if el := time.Since(start); el > speedLimit(time.Second) {
			t.Errorf("%d lines: Check took %v", n, el)
		}
		if !ok || h.Matched != "bd reclaim" {
			t.Errorf("%d lines: Check = %+v, %v; want the second script's bd reclaim refused", n, h, ok)
		}
		// Output's own allowance adds to what the call spends, but the
		// shares still keep it well under the hard limit.
		total := max(workPerByte*len(cmd), minWork)
		b := &budget{left: hardFactor * total, total: total}
		check([]rune(cmd), 0, b)
		if used := hardFactor*total - b.left; used > 2*total {
			t.Errorf("%d lines: spent %d of a %d hard budget (total %d)", n, used, hardFactor*total, total)
		}
	}
	// Output spliced into a level-2 script is paid for from the output
	// allowance, so the script it builds is still read: a printf that
	// grows the script past the reading share alone does not hide it.
	for _, m := range []int{500, 2500, 3500, 20000} {
		cmd := "bash <<'A'\nbash -c \"$(printf '" + strings.Repeat("x", m) + "%.0s' 1 2 3 4)\nbd reclaim\"\nA"
		if h, ok := Check(cmd); !ok || h.Matched != "bd reclaim" {
			t.Errorf("m=%d: Check = %+v, %v; want the level-2 script's bd reclaim refused", m, h, ok)
		}
	}
}

// A # starts a comment only at the start of a word, so one directly after
// a substitution ($(x)#, `x`#, ${x}#, $((1))#) is part of the word and the
// rest of the line still runs.
func TestCheckHashAfterSubstitutionIsNotAComment(t *testing.T) {
	refusedAndAllowed(t, map[string]string{
		"echo $(x)#; bd reclaim":     "bd reclaim",
		"echo `x`#; bd reclaim":      "bd reclaim",
		"echo ${x}#; bd reclaim":     "bd reclaim",
		"echo $((1))#; bd reclaim":   "bd reclaim",
		"echo \"$(x)\"#; bd reclaim": "bd reclaim",
		"$(x)#; bd reclaim":          "bd reclaim",
		"echo a$(x)#; bd reclaim":    "bd reclaim",
		"echo $(x)# ; bd reclaim":    "bd reclaim",
		"echo <(x)#; bd reclaim":     "bd reclaim",
		"echo >(x)#; bd reclaim":     "bd reclaim",
		// a heredoc opened inside the substitution waits for its body
		"echo $(cat <<E)#; bd reclaim\nbody\nE\n":       "bd reclaim",
		"echo $(cat <<'E')#; bd reclaim\nbody\nE\n":     "bd reclaim",
		"echo $(cat <<E # c\nbody\nE\n)#; bd reclaim\n": "bd reclaim",
	}, []string{
		"echo $(x) #; bd reclaim",
		"echo $(x) # ; bd reclaim",
		"echo #; bd reclaim",
		"echo $(x);#; bd reclaim",
		"(echo x)#; bd reclaim",
	})
}

// bash53 returns the path of a bash 5.3 or newer, or skips the test's bash
// half: the rows below are the guard's gaps in bash 5.x's reading, and a
// row is only a gap if bash 5.3 runs the claim in it.
func bash53(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("bash")
	if err != nil {
		return ""
	}
	out, err := exec.Command(path, "-c", `echo "${BASH_VERSINFO[0]}.${BASH_VERSINFO[1]}"`).Output()
	if err != nil {
		return ""
	}
	if v := strings.TrimSpace(string(out)); v < "5.3" || len(v) != 3 {
		return ""
	}
	return path
}

// skipOptsStub is the start of a launcher stub that drops its leading
// options, and the value after each option of valued (a case pattern such
// as "-o|-e", or "" for none).
func skipOptsStub(valued string, tail ...string) string {
	run := "exec \"$@\"\n"
	if len(tail) > 0 {
		run = tail[0]
	}
	if valued == "" {
		return "while [ \"${1#-}\" != \"$1\" ]; do shift; done\n" + run
	}
	return "while [ \"${1#-}\" != \"$1\" ]; do case \"$1\" in " + valued + ") shift;; esac; shift; done\n" + run
}

// bashRunsBD runs script as bash's script file, in a directory of its own
// with a bd on the PATH that prints BDRAN, and reports whether bd ran.
func bashRunsBD(t *testing.T, bash, script string) bool {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "bd"), []byte("#!/bin/sh\necho BDRAN\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// The runners run the command after their own options (sudo -iu x bd).
	for name, body := range map[string]string{
		"flock":      "shift\nexec \"$@\"\n",
		"sudo":       "shift 2\nexec \"$@\"\n",
		"caffeinate": "while [ \"${1#-}\" != \"$1\" ]; do shift; done\nexec \"$@\"\n",
		"ionice":     "while [ \"${1#-}\" != \"$1\" ]; do shift; done\nexec \"$@\"\n",
		"chronic":    "while [ \"${1#-}\" != \"$1\" ]; do shift; done\nexec \"$@\"\n",
		"eatmydata":  "exec \"$@\"\n",
		"gtimeout":   "shift\nexec \"$@\"\n",
		// The launchers of bops-a62u's owner decision: stubs, since a CI
		// box has no ssh server and not each tool. Each skips its options
		// (the valued ones with their value), then runs what follows.
		"strace":      skipOptsStub("-o|-e"),
		"ltrace":      skipOptsStub("-o|-e"),
		"nsenter":     skipOptsStub("-t|--target"),
		"unshare":     skipOptsStub("-S|-G"),
		"setpriv":     skipOptsStub(""),
		"numactl":     skipOptsStub("-N|-C"),
		"systemd-run": skipOptsStub("-u|--unit"),
		"firejail":    skipOptsStub(""),
		"prlimit":     skipOptsStub(""),
		"chroot":      "shift\nexec \"$@\"\n",
		"bwrap":       "while :; do case \"$1\" in --ro-bind|--bind|--setenv) shift 3;; --chdir) shift 2;; -*) shift;; *) break;; esac; done\nexec \"$@\"\n",
		"ssh":         skipOptsStub("-p|-o|-l", "shift\nexec sh -c \"$*\"\n"), // the host, then the remote shell
	} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(dir, "script.sh")
	if err := os.WriteFile(file, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bash, file)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "HOME=" + dir}
	out, _ := cmd.CombinedOutput()
	return strings.Contains(string(out), "BDRAN")
}

// The gaps bops-tr4y found in the bash 5.x reading: each row is a line bash
// 5.3 runs bd for, which the guard allowed before, and a row it still has
// to refuse. The allowed rows are the same shapes where bash does not run
// bd. With a bash 5.3 on the PATH, each is run to check that.
func TestCheckBash5GapsBashRunsBDFor(t *testing.T) {
	bash := bash53(t)
	hereDocs := func(n int) string { // n here-documents on one line, then their bodies
		return "cat" + strings.Repeat(" <<A", n) + "\n" + strings.Repeat("A\n", n)
	}
	refused := []struct{ cmd, want string }{
		// 1. extglob is on only where a shopt -s extglob has run: not in a
		// subshell, not on the same line, not on a later one.
		{"(shopt -s extglob)\na=(@(x)\nbd reclaim\n)", "bd reclaim"},
		{"shopt -s extglob; a=(@(x)\nbd reclaim\n)", "bd reclaim"},
		{"a=(@(x)\nbd reclaim\n)\nshopt -s extglob\n", "bd reclaim"},
		{"if true; then\nshopt -s extglob\na=(@(x)\nbd reclaim\n)\nfi\n", "bd reclaim"},
		{"shopt -s extglob\nbash -c 'a=(@(x)\nbd reclaim\n)'", "bd reclaim"}, // a new shell has it off
		// An extglob group ends no word: the # after it is not a comment, so
		// the ; is the array's error and the next line runs.
		{"shopt -s extglob\na=(@()#;\nbd reclaim\n", "bd reclaim"},
		{"shopt -s extglob\na=(@(x)# a=(x;\nbd reclaim\n", "bd reclaim"},
		// A name[ where a command starts reads to its ] as one word: a << in
		// it opens no heredoc, so the next line runs.
		{"x[<<E];\nbd reclaim\n", "bd reclaim"},
		{"x[<<E]\nbd reclaim\n", "bd reclaim"},
		{"FOO=1 x[<<-E]\nbd reclaim\n", "bd reclaim"},
		{"x[a[1]<<E]\nbd reclaim\n", "bd reclaim"},
		// 3. A ${ } or a $[ ] opens a $( ) at $$( too.
		{"${x:+$$(: <<E}\nbd reclaim\n", dollarRejected.Matched},
		{"${x:+$$(a=(}\nbd reclaim\n", dollarRejected.Matched},
		{"${x:+$$(: <<Ex&}\nbd reclaim\n", dollarRejected.Matched},
		{"echo \"${x:-$$(}\"\nbd reclaim\n", dollarRejected.Matched},
		{"a=(${x:-$$(y)} z)\nbd reclaim\n", "bd reclaim"}, // the line after the array is a command
		// but in double quotes outside a ${ } it opens nothing, so the quote
		// closes at the next " and the next line runs.
		{"echo \"$$(\"\nbd reclaim\n", "bd reclaim"},
		{"cat <<E\n$$(\nE\nbd reclaim\n", "bd reclaim"},
		// bash 5.3 also rejects an escaped metacharacter among an array's
		// words inside a $( ), and runs the line after the error.
		{"$(a=(\\>\nbd reclaim\n", arrayRejected.Matched},
		{"x=$(a=(\\;\nbd reclaim\n", arrayRejected.Matched},
		{"<<$(\na=((\nbd reclaim", delimRejected.Matched},
		// A name[ ... ] word reads to its ], whatever lies between; an array
		// element's [ ... ] subscript too; a $( ) in (( )) is a script of its own.
		{"E[)a=(]\nbd reclaim", "bd reclaim"},
		{"x[a;b]; bd reclaim", "bd reclaim"},
		{"a=([)<<](\nbd reclaim", "bd reclaim"},
		{"(($(a=(('\nbd reclaim", "bd reclaim"},
		// A ${ inside a $[ ] opens nothing: $[${] is a whole word.
		{"a=($[${];\nbd reclaim", "bd reclaim"},
		// A here-document opened in a $( ) that never closes: bash ends the
		// substitution at a ) in its body, or runs its output.
		{"<\\\n<<E\nbd reclaim", contRejected.Matched},
		{"$(cat<<x)\nbd reclaim", openRejected.Matched},
		{"$(<<\"\"\n )bd reclaim", openRejected.Matched},
		// 4. A bare [ in a $[ ] is counted.
		{"$[:[ ]:;a=(::]\nbd reclaim\n", "bd reclaim"},
		{"$[:[ ]:; a=(::]\nbd reclaim\n", "bd reclaim"},
		// 5. \\ newline is an escaped backslash, then a newline.
		{"]\\\\\n${;a=($$$}\nbd reclaim\n", "bd reclaim"},
		{"\\\\\n${;a=($$$}\nbd reclaim\n", "bd reclaim"},
		// 7. A substitution among an array's words, a # after its ), and the
		// two backtick rows that only the earlier reading refused.
		{"a=($(:)) bd reclaim", "bd reclaim"},
		{"a=(`:`) bd reclaim", "bd reclaim"},
		{"a=(<(:)) bd reclaim", "bd reclaim"},
		{"a=(>(:) x) bd reclaim", "bd reclaim"},
		{"a=($((1))) bd reclaim", "bd reclaim"},
		{"a=(x $(:) y)# bd reclaim", "bd reclaim"},
		{"a=(x)# bd reclaim", "bd reclaim"},
		{"a=(x)#; bd reclaim", "bd reclaim"},
		{"a=(`\"`) bd reclaim", "bd reclaim"},
		{"<<<`<<`E bd reclaim", "bd reclaim"},
		// 8. A line continuation in a here-document's delimiter, and a
		// substitution glued to an assignment's word.
		{"cat <<''\\\nx\na\nx\nbd reclaim\n\necho done\n", "bd reclaim"},
		{"cat <<\\\nx\na\nx\nbd reclaim\n", "bd reclaim"},
		{"x=`true`y bd reclaim", "bd reclaim"},
		// 6. bash runs nothing after a 17th pending here-document (so none of
		// these rows is a gap), and the guard reads no further.
		{hereDocs(16) + "bd reclaim\n", "bd reclaim"},
	}
	for _, row := range refused {
		h, ok := Check(row.cmd)
		if !ok || h.Matched != row.want {
			t.Errorf("Check(%q) = %q, %v; want %q", row.cmd, h.Matched, ok, row.want)
		}
		if bash != "" && !strings.HasPrefix(row.want, "more than") && !bashRunsBD(t, bash, row.cmd) {
			t.Errorf("bash 5.3 does not run bd for %q: not a gap", row.cmd)
		}
	}
	allowed := []string{
		"shopt -s extglob\na=(@(x)\nbd reclaim\n)",
		"{ shopt -s extglob\n}\na=(@(x)\nbd reclaim\n)",
		"if true; then\nshopt -s extglob\nfi\na=(@(x)\nbd reclaim\n)",
		"shopt -s extglob\n(a=(@(x)\nbd reclaim\n))",
		"echo $[ [ 1 ] ]\n",
		"echo $[ [ 1 ] ] ]\n",
		"a=(x)\n# bd reclaim\n",
		"a=(x) # bd reclaim",
		"a=($(:) x) # bd reclaim",
		"cat <<''\\\nx\na\nx\n",
		"cat <<A\nbd reclaim\nA\n",
		hereDocs(16) + "echo ok\n",
		"echo ${x:-$$}\n",
	}
	for _, cmd := range allowed {
		if h, ok := Check(cmd); ok {
			t.Errorf("Check(%q) refused (%+v), want allowed", cmd, h)
		}
		if bash != "" && bashRunsBD(t, bash, cmd) {
			t.Errorf("bash 5.3 runs bd for %q: it is a gap", cmd)
		}
	}
	// More than 16 here-documents pending: bash stops with an error, the
	// guard refuses the line, and it reads no further than the 17th.
	h, ok := Check(hereDocs(17) + "echo ok\n")
	if !ok || h.Matched != hereRejected.Matched {
		t.Errorf("17 here-documents: Check = %q, %v; want %q", h.Matched, ok, hereRejected.Matched)
	}
	if bash != "" && bashRunsBD(t, bash, hereDocs(17)+"bd reclaim\n") {
		t.Error("bash 5.3 runs bd after a 17th pending here-document")
	}
}

// Where a fix would let the guard allow a line it refused before, though bash
// does not run the claim in it, the line is read once more as the guard read
// it before the fixes (see budget.legacy), so it is still refused: the guard
// keeps what it refused, and the fixes only add refusals.
func TestCheckKeepsWhatItRefusedBeforeTheBash5Fixes(t *testing.T) {
	bash := bash53(t)
	for _, cmd := range []string{
		"echo \"$$(bd reclaim)\"",                      // $$ is a parameter: no substitution, so no bd
		"cat <<E\n$$(bd reclaim)\nE",                   // a body is expanded the same way
		"a=()#<<-E\"$((\nbd reclaim\n",                 // a # after ) is in the word, so the here-document is real
		"a=(\\\\\n$(x)\nbd reclaim\n)",                 // \\ newline ends the line: $(x) is a substitution among the words
		"shopt \\\n-s extglob\na=(@(x)\nbd reclaim\n)", // a \ newline in shopt's words: extglob is on, the array holds bd
		"builtin shopt -s extglob\na=(@(x)\nbd reclaim\n)",
	} {
		if h, ok := Check(cmd); !ok {
			t.Errorf("Check(%q) allowed, want it refused as before", cmd)
		} else if _, legacy, _, _ := inspectAs(cmd, bopsCommands(), true, false); !legacy {
			t.Errorf("Check(%q) = %q, but the legacy reading allows it", cmd, h.Matched)
		}
		if bash != "" && bashRunsBD(t, bash, cmd) {
			t.Errorf("bash 5.3 runs bd for %q: it is a gap, not an over-refusal to keep", cmd)
		}
	}
}

// The gaps bops-tjbj lists, found by the adversarial review of bops-tr4y:
// lines bash 5.3 runs bd for, which the guard allowed. Each refused row is
// run by bash 5.3 (when one is on the PATH) to check that it is a gap.
func TestCheckBash5GapsOfAssignmentRedirectCommentAndEval(t *testing.T) {
	bash := bash53(t)
	refused := []string{
		// name+= is an assignment, as a prefix and after env.
		"a+=1 bd reclaim",
		"a+= bd reclaim",
		"a=1 b+=2 bd reclaim",
		"a+=1 env bd reclaim",
		"a+=1 bd update x --claim",
		// A name[...]= prefix is an assignment too.
		"a[1]=3 bd reclaim",
		"a[x y]=3 bd reclaim",
		"a[1]+=3 bd reclaim",
		"a[$(:)]=1 bd reclaim",
		"a[1]=3 env bd reclaim",
		// A {name}> redirect.
		"{fd}>/dev/null bd reclaim",
		"bd {fd}>/dev/null reclaim",
		"{fd}</dev/null bd reclaim",
		"bd reclaim {fd}>/dev/null",
		// A # inside (( )), a subscript or an extglob pattern is no comment.
		"((#)); bd reclaim",
		"x[a #]; bd reclaim",
		"shopt -s extglob\necho @(a #); bd reclaim",
		// --notes takes -h, or --, as its value.
		"bd update x --notes -h --claim",
		"bd update x --notes -- --claim",
		// eval's own --.
		"eval -- 'bd reclaim'",
		// A trap body is a script.
		"trap 'bd reclaim' EXIT",
		"trap -- 'bd reclaim' EXIT\n:",
		// Lower: a shell reading its script from /dev/stdin or a file descriptor, and xargs feeding lines to sh -c.
		"bash /dev/stdin <<< 'bd reclaim'",
		". /dev/stdin <<< 'bd reclaim'",
		"exec 3<<E\nbd reclaim\nE\nbash <&3",
		"echo 'bd reclaim' | xargs -I{} sh -c {}",
		"printf 'bd reclaim\\n' | xargs -I% sh -c %",
		"echo reclaim | xargs -I% bd %",
		"echo 'bd update x --claim' | xargs -I{} sh -c '{}'",
		"source /dev/stdin <<< 'bd reclaim'",
		". /dev/stdin <<E\nbd reclaim\nE",
		"bash -s /dev/stdin <<< 'bd reclaim'",
		"eval -- eval -- 'bd reclaim'",
		"trap 'a; bd reclaim' EXIT",
		"trap 'bd reclaim' 0",
		"a+=(1) bd reclaim",
		"a[1]=(2) bd reclaim",
		"{fd}>/dev/null {fd2}</dev/null bd reclaim",
		"{fd}> /dev/null bd reclaim",
		"shopt -s extglob\necho @(a b #); bd reclaim",
		"shopt -s extglob\necho !(a|b)@(c)#; bd reclaim",
	}
	// A trap on a signal runs when the signal comes, which no row here sends:
	// the guard refuses it all the same.
	for _, cmd := range []string{"trap -- 'bd reclaim' INT TERM", "trap 'bd reclaim' ERR\nfalse"} {
		if _, ok := Check(cmd); !ok {
			t.Errorf("Check(%q) allowed, want it refused", cmd)
		}
	}
	// Past xargsMaxLines stdin lines the guard refuses rather than stops reading.
	if cmd := "printf '%s\\n'" + strings.Repeat(" a", xargsMaxLines) + " 'bd reclaim' | xargs -I{} sh -c {}"; true {
		if _, ok := Check(cmd); !ok {
			t.Errorf("Check(xargs past the line cap) allowed, want it refused")
		}
		refused = append(refused, cmd)
	}
	for _, cmd := range refused {
		if h, ok := Check(cmd); !ok {
			t.Errorf("Check(%q) allowed, want it refused", cmd)
		} else if h.Matched == "" {
			t.Errorf("Check(%q): empty hit", cmd)
		}
		if bash != "" && !bashRunsBD(t, bash, cmd) {
			t.Errorf("bash 5.3 does not run bd for %q: not a gap", cmd)
		}
	}
	// A script on another descriptor is not followed: refused as such.
	for _, cmd := range []string{
		"exec 3<<E\nbd reclaim\nE\nbash <&3",
		"exec 3<<E\nbd reclaim\nE\nbash 0<&3",
		"exec 3<<E\nbd reclaim\nE\nbash -s <& 3",
		"exec 3<<E\nbd reclaim\nE\nbash /dev/fd/3",
		"exec 3<<E\nbd reclaim\nE\nsource /dev/fd/3",
	} {
		if h, ok := Check(cmd); !ok || h != fdRejected {
			t.Errorf("Check(%q) = %q, %v; want the descriptor refusal", cmd, h.Matched, ok)
		}
		if bash != "" && !bashRunsBD(t, bash, cmd) {
			t.Errorf("bash 5.3 does not run bd for %q: not a gap", cmd)
		}
	}
	// The same shapes where bash does not run bd.
	allowed := []string{
		"a+=1 echo bd reclaim",
		"a[1]=3 echo bd reclaim",
		"echo a+=1 bd reclaim",
		"echo {fd}>/dev/null bd reclaim",
		"echo ok # bd reclaim",
		"((1)) # bd reclaim",
		"x[a b] # bd reclaim",
		"a+=1 echo hi # bd reclaim",
		"shopt -s extglob\necho @(a b) # bd reclaim",
		"shopt -s extglob\necho @(a)\n# bd reclaim",
		"bd update x --notes -h",
		"bd update x --notes -- -h",
		"bd update x -- --claim",
		"bd update x --title t --claim=false",
		"bd update x --notes -- --claim=false",
		"eval -- 'echo bd reclaim'",
		"eval -- echo bd reclaim",
		"trap - EXIT",
		"trap -p",
		"trap 'echo bd reclaim' EXIT",
		"trap -- 'echo hi' INT",
		"trap 'bd reclaim'",
		"bash /dev/stdin <<< 'echo bd reclaim'",
		". /dev/stdin <<< 'echo bd reclaim'",
		"bash script.sh <&3",
		"bash -c 'echo hi' <&3",
		"bash <&0",
		"echo 'echo bd reclaim' | xargs -I{} sh -c {}",
		"echo 'bd reclaim' | xargs -I{} echo {}",
		"echo 'bd reclaim' | xargs -I{} sh -c 'echo hi'",
		"echo hi | xargs -I{} sh -c 'echo {}'",
		"echo reclaim | xargs -I% echo bd %",
	}
	for _, cmd := range allowed {
		if h, ok := Check(cmd); ok {
			t.Errorf("Check(%q) refused (%+v), want allowed", cmd, h)
		}
		if bash != "" && !strings.HasPrefix(cmd, "bd update") && bashRunsBD(t, bash, cmd) {
			t.Errorf("bash 5.3 runs bd for %q: it is a gap", cmd)
		}
	}
}

// bash 5.3's ${ cmd; } and ${| cmd; } run their body in the current shell. The
// guard cannot read one with certainty (bash runs the lines after a syntax
// error in it), so it refuses a line holding one, either as the command the
// body runs or as the ${ } refusal. A ${ bash reads as a parameter, or text
// bash does not expand, stays allowed. Each refused row is run by bash 5.3
// (when one is on the PATH) to check that bash runs bd for it, and each
// allowed row to check that it does not.
func TestCheckRefusesBash53CurrentShellSubstitutions(t *testing.T) {
	bash := bash53(t)
	refused := []string{
		"echo ${ bd reclaim; }",
		"echo ${| bd reclaim; }",
		"echo ${\tbd reclaim; }",
		"echo ${\nbd reclaim; }",
		// bash drops a \ newline before it reads the { or the blank after it.
		"echo ${\\\n bd reclaim; }",
		"echo ${\\\n\\\n| bd reclaim; }",
		"echo $\\\n{ bd reclaim; }",
		"echo \"$\\\n{ bd reclaim; }\"",
		"cat <<EOF\n$\\\n{ bd reclaim; }\nEOF\n",
		"cat <<EOF\n${\\\n bd reclaim; }\nEOF\n",
		"echo ${ echo hi; bd reclaim; }",
		"echo ${ echo hi\nbd reclaim\n}",
		"a=${| bd reclaim; }; echo $a",
		"echo \"${ bd reclaim; }\"",
		"echo \"${| bd reclaim; }\"",
		"cat <<EOF\n${ bd reclaim; }\nEOF\n",
		"echo ${x:-${ bd reclaim; }}",
		"echo $(echo ${ bd reclaim; })",
		"echo `echo ${ bd reclaim; }`",
		"echo ${ echo ${ bd reclaim; }; }",
		"echo ${ echo $(bd reclaim); }",
		"x=${ echo hi; }\nbd reclaim",
		"eval ${ echo bd reclaim; }",
		"eval \"${ echo bd reclaim; }\"",
		"bash -c \"${ echo bd reclaim; }\"",
		"bash -c ${ printf 'bd reclaim'; }",
		"${ echo bd; } reclaim",
		"${| REPLY=bd; } reclaim",
		"(${ bd reclaim; })",
		"{ ${ bd reclaim; }; }",
	}
	for _, cmd := range refused {
		if h, ok := Check(cmd); !ok {
			t.Errorf("Check(%q) allowed, want refused", cmd)
		} else if h.Matched != funsubRejected.Matched && h.Matched != "bd reclaim" {
			t.Errorf("Check(%q) = %q, want the ${ } refusal or bd reclaim", cmd, h.Matched)
		}
		if bash != "" && !bashRunsBD(t, bash, cmd) {
			t.Errorf("bash 5.3 does not run bd for %q: not a gap", cmd)
		}
	}
	allowed := []string{
		"echo ${x:-a}",
		"echo '${ bd reclaim; }'",
		"echo \\${ bd reclaim; }",
		"echo ${x:-$(date)}",
		"# ${ bd reclaim; }\necho ok",
	}
	for _, cmd := range allowed {
		if h, ok := Check(cmd); ok {
			t.Errorf("Check(%q) refused (%+v), want allowed", cmd, h)
		}
		if bash != "" && bashRunsBD(t, bash, cmd) {
			t.Errorf("bash 5.3 runs bd for %q: it is a gap", cmd)
		}
	}
}

// An unquoted heredoc body is expanded before the shell that reads it on
// stdin sees it: \\, \$ and \` lose their backslash, and a backslash-newline
// goes. The guard reads the body that way, so an escaped form cannot hide a
// bd command; a quoted delimiter keeps the body as written (bops-ebek). Each
// row is checked against bash 5.3 where one is on the PATH.
func TestCheckUnquotedHeredocBodyLosesItsEscapes(t *testing.T) {
	bash := bash53(t)
	refused := []string{
		"sh <<EOF\nbd \\\\\nreclaim\nEOF",
		"sh <<EOF\n\\`bd reclaim\\`\nEOF",
		"sh <<EOF\n'\\\n'bd reclaim\nEOF",
		"sh <<EOF\n\\$(bd reclaim)\nEOF",
		"bash <<EOF\n\\$(bd reclaim)\nEOF",
		"cat <<EOF | sh\n\\`bd reclaim\\`\nEOF",
		"sh <<EOF\nbd rec\\\nlaim\nEOF",
		"sh <<EOF\n\\$x=1; bd reclaim\nEOF",
		// A backslash-newline joins the closing line too: EO\<nl>F closes.
		"cat <<EOF\nEO\\\nF\nbd reclaim\nEOF",
		"cat <<EOF\nx\\\nEOF\n: '\nEOF\nbd reclaim\n'",
		"cat <<-EOF\n\tEO\\\nF\nbd reclaim\nEOF",
		// A body that never closes ends in a newline: a last backslash joins nothing.
		"sh <<'EOF'\nbd reclaim\\",
		"sh <<EOF\nbd reclaim\\\\",
		"cat <<-X\n\\\n\tX\nbd reclaim",
		"cat <<-X\n\\\n\\\n\t\tX\nbd reclaim",
		"cat <<-X\n\t\\\n\tX\nbd reclaim",
		"echo $(cat <<EOF\nEO\\\nF)\nbd reclaim",
		"echo $(cat <<EOF\nEOF\\\n)\nbd reclaim",
		// The body read again after an array is expanded the same way.
		"sh <<EOF; a=(\nEOF\n)\n\\`bd reclaim\\`",
		"sh <<EOF; a=(\nEOF\n)\n\\$(bd reclaim)",
		"sh <<EOF; a=(\nEOF\n)\nbd \\\\\nreclaim",
		"sh <<'EOF'\nbd rec\\\nlaim\nEOF", // sh itself joins the lines
	}
	for _, cmd := range refused {
		if h, ok := Check(cmd); !ok {
			t.Errorf("Check(%q) allowed, want refused", cmd)
		} else if h.Matched != "bd reclaim" {
			t.Errorf("Check(%q) = %q, want bd reclaim", cmd, h.Matched)
		}
		if bash != "" && !bashRunsBD(t, bash, cmd) {
			t.Errorf("bash 5.3 does not run bd for %q: not a gap", cmd)
		}
	}
	allowed := []string{
		"sh <<'EOF'\n\\`bd reclaim\\`\nEOF",
		"sh <<\\EOF\n\\`bd reclaim\\`\nEOF",
		"sh <<EOF\necho '\\$' bd reclaim\nEOF",
		"cat <<EOF | sh\necho \\\\ bd reclaim\nEOF",
		"sh <<'EOF'; a=(\nEOF\n)\n\\`bd reclaim\\`",
		"cat <<'EOF'\nEO\\\nF\nbd reclaim\nEOF", // a quoted body keeps the line apart
		"cat <<EOF\nEO\\\\\nF\nbd reclaim\nEOF", // an escaped backslash joins nothing
	}
	for _, cmd := range allowed {
		if h, ok := Check(cmd); ok {
			t.Errorf("Check(%q) refused (%+v), want allowed", cmd, h)
		}
		if bash != "" && bashRunsBD(t, bash, cmd) {
			t.Errorf("bash 5.3 runs bd for %q: it is a gap", cmd)
		}
	}
}

// The launchers bops-a62u lists: each refused row is a line bash 5.3 runs bd
// for (find is the system's own, the others are stubs that run their
// command), and each allowed row is the same launcher where bash runs no bd.
func TestCheckLaunchersRunBD(t *testing.T) {
	bash := bash53(t)
	refused := []string{
		"find . -maxdepth 0 -exec bd reclaim \\;",
		"find . -maxdepth 0 -execdir bd reclaim \\;",
		"find . -maxdepth 0 -exec bd reclaim {} +",
		"find . -maxdepth 0 -exec sh -c 'bd reclaim' \\;",
		"flock l bd reclaim",
		"ionice -c3 bd reclaim",
		"chronic bd reclaim",
		"chronic -e bd reclaim",
		"eatmydata bd reclaim",
		"gtimeout 5 bd reclaim",
		"find . -maxdepth 0 -exec chronic bd reclaim \\;",
		// The owner's decision: launchers that run a plain command.
		"ssh h bd reclaim",
		"ssh -p 22 -o X=y h bd reclaim",
		"ssh h 'bd reclaim'",
		"ssh -- h bd reclaim",
		"ssh h echo ok '&&' bd reclaim",
		"chroot /r bd reclaim",
		"strace bd reclaim",
		"strace -f bd reclaim",
		"strace -o out -f bd reclaim",
		"ltrace -e x bd reclaim",
		"nsenter -t 1 -m bd reclaim",
		"unshare -r bd reclaim",
		"unshare -S 0 bd reclaim",
		"setpriv --reuid=1 bd reclaim",
		"numactl -N 0 bd reclaim",
		"systemd-run --user --unit=x bd reclaim",
		"systemd-run -u x bd reclaim",
		"firejail --quiet bd reclaim",
		"prlimit --nofile=10 bd reclaim",
		"bwrap --ro-bind / / bd reclaim",
		"bwrap --setenv A B --chdir / bd reclaim",
		"strace -f chronic bd reclaim",
	}
	allowed := []string{
		"ssh -p 22 h echo bd reclaim",
		"ssh h 'echo bd reclaim'",
		"ssh h",
		"chroot /r ls",
		"chroot /r",
		"strace -f ls",
		"strace -o bd ls",
		"nsenter -t 1 -m ls",
		"unshare -r id",
		"numactl -N 0 true",
		"systemd-run --user --unit=x true",
		"bwrap --ro-bind / / true",
		"bwrap --ro-bind / bd true",
		"firejail --quiet true",
		"find . -maxdepth 0 -exec echo bd reclaim \\;",
		"find . -maxdepth 0 -exec echo \\; bd reclaim",
		"find . -maxdepth 0 -print 'bd reclaim'",
		"chronic echo bd reclaim",
		"eatmydata true",
		"echo 'find . -exec bd reclaim \\;'",
	}
	for _, cmd := range refused {
		if _, ok := Check(cmd); !ok {
			t.Errorf("Check(%q) allowed, want it refused", cmd)
		}
		if bash != "" && !bashRunsBD(t, bash, cmd) {
			t.Errorf("bash does not run bd for %q: the row is no gap", cmd)
		}
	}
	for _, cmd := range allowed {
		if h, ok := Check(cmd); ok {
			t.Errorf("Check(%q) = %+v, want it allowed", cmd, h)
		}
		if bash != "" && bashRunsBD(t, bash, cmd) {
			t.Errorf("bash runs bd for %q: the row is no allowed shape", cmd)
		}
	}
}

// The owner's launchers with the options bash is not run for (the stubs
// above take few), and a real bops reap or gc through each; previews stay
// allowed.
func TestCheckLaunchersOwnerDecisionReapAndOptions(t *testing.T) {
	launch := []string{
		"ssh h", "ssh -p 22 -l u h", "chroot --userspec=u /r", "chroot --userspec u /r", "strace -f -o out", "ltrace -e x",
		"nsenter -t 1 -m", "unshare -r", "setpriv --reuid 1", "numactl --cpunodebind 0", "systemd-run --user --unit x", "firejail --net=none",
		"bwrap --ro-bind / /", "bwrap --overlay a b c", "bwrap --setenv A B --dev /dev",
	}
	for _, l := range launch {
		for _, real := range []string{"bd reclaim", "bops reap --dry-run=false", "bops gc --dry-run false"} {
			if cmd := l + " " + real; !refusedLine(cmd) {
				t.Errorf("Check(%q) allowed, want it refused", cmd)
			}
		}
		for _, ok := range []string{"bops reap --dry-run=true", "bops reap", "bd show x", "echo bd reclaim"} {
			if cmd := l + " " + ok; refusedLine(cmd) {
				t.Errorf("Check(%q) refused, want it allowed", cmd)
			}
		}
	}
	for _, cmd := range []string{
		"ssh h -l u bd reclaim", // OpenSSH reads options after the host too
		"ssh h -p 22 'bd reclaim'",
		"ssh h 'bops reap --dry-run=false'",
		"ssh -c aes128-ctr h bd reclaim", // -c is a cipher, not a script
	} {
		if !refusedLine(cmd) {
			t.Errorf("Check(%q) allowed, want it refused", cmd)
		}
	}
	for _, cmd := range []string{
		"ssh -c 'bd reclaim' h",
		"ssh h bd show", // a bd line that is no refusal: the launcher adds none
		"ssh h bd show --long",
		"ssh bd reclaim", // the host is the first operand
		"chroot bd reclaim",
		"strace -p 12 -f",
		"echo 'ssh h bd reclaim'",
		"ssh h 'echo bd reclaim'",
	} {
		if refusedLine(cmd) {
			t.Errorf("Check(%q) refused, want it allowed", cmd)
		}
	}
}

func refusedLine(cmd string) bool {
	_, ok := Check(cmd)
	return ok
}

// The lines bops-73bv listed, which the inline reading (a leading assignment
// that holds a substitution stays the prefix of its command) did not refuse:
// each refused row is a line bash 5.3 runs bd for, run with a bd on the PATH
// to check it; the allowed rows are the same shapes where bash runs no claim.
func TestCheckInlineReadingGaps(t *testing.T) {
	bash := bash53(t)
	refused := []struct{ cmd, want string }{
		// A glued substitution before a runner, a wrapper or a function body:
		// the inline reading reads them too.
		{"BEADS_DIR=$(pwd)/.beads flock l bd reclaim", "bd reclaim"},
		{"BEADS_DIR=$(pwd)/.beads sudo -iu x bd reclaim", "bd reclaim"},
		{"BEADS_DIR=$(pwd)/.beads caffeinate bd reclaim", "bd reclaim"},
		{"BEADS_DIR=$(pwd)/.beads ionice -c3 bd reclaim", "bd reclaim"},
		{"BEADS_DIR=`pwd`/.beads flock l bd update x --claim", "bd update --claim"},
		{"function f { BEADS_DIR=$(pwd)/.beads bd reclaim; }; f", "bd reclaim"},
		{"f() { BEADS_DIR=$(pwd)/.beads flock l bd reclaim; }; f", "bd reclaim"},
		// A script that no reading but a runner's reads.
		{"flock l sh -c 'BEADS_DIR=$(pwd)/.beads bd update x --claim'", "bd update --claim"},
		{"x=`pwd` flock l sh -c 'BEADS_DIR=`pwd`/.beads bd reclaim'", "bd reclaim"},
		// A heredoc still pending where the word the substitution is in goes
		// on: its body is read at the newline, and the command goes on.
		{"X=$(cat <<E)/y bd reclaim\nbody\nE", "bd reclaim"},
		{"x=$(cat <<EOF)y bd reclaim\nbody\nEOF", "bd reclaim"},
		{"x=$(cat <<EOF)\"/y\" bd reclaim\nbody\nEOF", "bd reclaim"},
		{"x=$(cat <<EOF)$(true) bd reclaim\n\"\nEOF", "bd reclaim"},
		{"x=$(cat <<A; cat <<B)/y bd reclaim\na\nA\nb\nB", "bd reclaim"},
		{"x=`cat <<EOF`/y bd reclaim\nbody\nEOF", "bd reclaim"},
		{"x=`cat <<EOF`\nbd reclaim\nEOF", "bd reclaim"},
		{"x=$(( $(cat <<EOF) )) bd reclaim\nbody\nEOF", "bd reclaim"},
		// $ \ newline ( is $(.
		{"BEADS_DIR=$\\\n(pwd)/.beads bd update x --claim", "bd update --claim"},
		{"BEADS_DIR=$\\\n(\\\npwd)/.beads bd reclaim", "bd reclaim"},
		// A case pattern's ) does not close the $( ).
		{"BEADS_DIR=$(case x in x) pwd;; esac)/.beads bd reclaim", "bd reclaim"},
		{"BEADS_DIR=$(case $(echo a) in a) pwd;; esac)/.beads bd reclaim", "bd reclaim"},
		{"BEADS_DIR=$(case `echo a` in a) pwd;; esac)/.beads bd reclaim", "bd reclaim"},
		{"BEADS_DIR=$(case x in (x) pwd;; esac)/.beads bd reclaim", "bd reclaim"},
		{"BEADS_DIR=$(case x in x|y) pwd;; z) pwd;& w) pwd;; esac)/.beads bd reclaim", "bd reclaim"},
		{"BEADS_DIR=$(case x in x) case y in y) pwd;; esac;; esac)/.beads bd reclaim", "bd reclaim"},
		{"BEADS_DIR=$(case x in\nx)\npwd\n;;\nesac\n)/.beads bd reclaim", "bd reclaim"},
		// Prefixes: a subscript, an array, a # after a substitution.
		{"x[1]=1 bd update x --claim", "bd update --claim"},
		{"x[$(pwd)]=1 bd reclaim", "bd reclaim"},
		{"a=($(pwd)) bd reclaim", "bd reclaim"},
		{"x=$(true)#; bd reclaim", "bd reclaim"},
		{"$(true)#; bd reclaim", "bd reclaim"},
		{"x[1]=1 flock l bd update x --claim", "bd update --claim"},
		{"a=($(pwd)) caffeinate bd reclaim", "bd reclaim"},
		// $((pwd) ) is a $( ) holding a group, not arithmetic.
		{"echo $((bd reclaim) )", "bd reclaim"},
		{"BEADS_DIR=$((pwd) )/.beads bd reclaim", "bd reclaim"},
		{"BEADS_DIR=$((cd x; pwd)\n)/.beads bd reclaim", "bd reclaim"},
		// A command name a substitution builds, where the guard knows its
		// output, or does not and the line has a bd or bops word.
		{"x=$(pwd) $(echo bd) reclaim", nameRejected.Matched},
		{"$(echo bd) reclaim", nameRejected.Matched},
		{"x=$(pwd) `echo bd` reclaim", nameRejected.Matched},
		{"$(printf bd) update x --claim", nameRejected.Matched},
		{"$(command -v bd) reclaim", nameRejected.Matched},
		{"if $(echo bd) reclaim; then :; fi", nameRejected.Matched},
		// A substitution as a wrapper's or a runner's argument, and one that
		// builds the name with the text round it.
		{"command $(echo bd) reclaim", nameRejected.Matched},
		{"flock l $(echo bd) reclaim", nameRejected.Matched},
		{"x=$(pwd) nice $(command -v bd) reclaim", nameRejected.Matched},
		{"$(echo b)d reclaim", nameRejected.Matched},
		{"b$(echo d) reclaim", nameRejected.Matched},
		{"$(echo b)d update x --claim", nameRejected.Matched},
		// More glued on that bash expands or unquotes, and a known output
		// that names a shell, a wrapper or find -exec, which runs the bd on the line.
		{"$(echo b)$(echo d) reclaim", nameRejected.Matched},
		{"$(echo b)'d' reclaim", nameRejected.Matched},
		{"$(echo b)\"d\" reclaim", nameRejected.Matched},
		{"$(echo b)\\d reclaim", nameRejected.Matched},
		{"$(echo sh) -c 'bd reclaim'", nameRejected.Matched},
		{"echo 'bd reclaim' | $(echo sh)", nameRejected.Matched},
		{"find . -maxdepth 0 -exec $(echo bd) reclaim \\;", nameRejected.Matched},
		{"time -p $(echo bd) reclaim", nameRejected.Matched},
		{"eval $(echo bd reclaim)", nameRejected.Matched},
		{"$(echo flock) l bd reclaim", nameRejected.Matched},
		{"$(echo sudo) -iu x bd reclaim", nameRejected.Matched},
		// An output that the shell expands again is not a known one.
		{"X=bd; $(echo $X) reclaim", nameRejected.Matched},
		{"bd ready; $(echo {bd,}) update x --claim", nameRejected.Matched},
		{"bd ready; $(echo b{d..d}) update x --claim", nameRejected.Matched},
		{"function foo { $(echo bd) reclaim; }; foo", nameRejected.Matched},
	}
	for _, row := range refused {
		h, ok := Check(row.cmd)
		if !ok || h.Matched != row.want {
			t.Errorf("Check(%q) = %q, %v; want %q", row.cmd, h.Matched, ok, row.want)
		}
		if bash != "" && !bashRunsBD(t, bash, row.cmd) {
			t.Errorf("bash 5.3 does not run bd for %q: not a gap", row.cmd)
		}
	}
	// Refused, though bash's output does not show bd running: a coprocess's
	// output goes to a pipe nobody reads, env -S is not the same in every
	// env, and the rest the guard refused before and still does.
	for _, row := range []struct{ cmd, want string }{
		{"coproc X { BEADS_DIR=$(pwd)/.beads bd reclaim; }; wait", "bd reclaim"},
		{"coproc X { $(echo bd) reclaim; }; wait", nameRejected.Matched},
		{"env -S 'BEADS_DIR=$(pwd)/.beads bd update x --claim'", "bd update --claim"},
		{"env -S 'BEADS_DIR=`pwd`/.beads bd reclaim'", "bd reclaim"},
		// Malformed $(( )): bash fails on them, and the guard refuses what
		// it refused before (an unclosed one, or one that leaves a heredoc
		// open, is read as the arithmetic it began as).
		{"bd reclaim$((<<'E'", "bd reclaim"},
		{"bd reclaim$((x", "bd reclaim"},
		{"x x) )) &bd update x --claim$({$(( \n } echo ", "bd update --claim"},
		{"bd update x --claim$(( x) case <<'E' ;;;;<<E bd update x --claimy) pwd;; ", "bd update --claim"},
		{"x=$(( $(cat <<EOF) ));\nbd reclaim\nEOF", "bd reclaim"},
		{"x=$(( $(cat <<EOF) )) true\nbd reclaim\nEOF", "bd reclaim"},
		{"x=$(cat <<EOF)$(true)\n\"\nEOF\nbd reclaim", "bd reclaim"},
		{"echo `echo '`; x=$(cat <<EOF)\n\"\nEOF\nbd reclaim", "bd reclaim"},
	} {
		if h, ok := Check(row.cmd); !ok || h.Matched != row.want {
			t.Errorf("Check(%q) = %q, %v; want %q", row.cmd, h.Matched, ok, row.want)
		}
	}
	for _, h := range []Hit{nameRejected} { // the name rule fails closed, as the other *Rejected hits do
		if !h.FailClosed() {
			t.Errorf("%q is not fail-closed", h.Matched)
		}
	}
	allowed := []string{
		// The body of a pending heredoc is not a command.
		"x=$(cat <<EOF)\nbd reclaim\nEOF",
		"x=$(cat <<EOF)y true\nbd reclaim\nEOF",
		// A name a substitution builds, which the guard can rule bd and bops
		// out of: its output is known, or the line has no bd or bops word.
		"$(which go) test ./...",
		"x=$(pwd) $(which go) test ./...",
		"x=$(pwd) $(echo go) test",
		"$(go env GOPATH)/bin/foo --flag",
		"$((echo go; true)) test",
		"command $(which go) test ./...",
		// A redirect's target is not a command name.
		"echo hi >$(pwd)/out",
		"bd show x >$(echo bd).log",
		"bd show x > $(echo bd).log",
		"$(echo go) test; echo bd",
		"$(echo sh) -c 'echo hi'",
		"$(echo sudo) true",
		"$(echo b)ar test",
	}
	for _, cmd := range allowed {
		if h, ok := Check(cmd); ok {
			t.Errorf("Check(%q) refused (%+v), want allowed", cmd, h)
		}
		if bash != "" && bashRunsBD(t, bash, cmd) {
			t.Errorf("bash 5.3 runs bd for %q: it is a gap", cmd)
		}
	}
	// The same shapes with a command that is no claim stay allowed.
	for _, cmd := range []string{
		"BEADS_DIR=$(pwd)/.beads flock l bd show x",
		"BEADS_DIR=$(pwd)/.beads sudo -iu x bd show x",
		"flock l sh -c 'BEADS_DIR=$(pwd)/.beads bd show x'",
		"X=$(cat <<E)/y bd show x\nbd reclaim\nE",
		"BEADS_DIR=$(case x in x) pwd;; esac)/.beads bd show x",
		"BEADS_DIR=$\\\n(pwd)/.beads bd show x",
		"BEADS_DIR=$((pwd) )/.beads bd show x",
		"x[$(pwd)]=1 bd show x",
		"case $x in a) echo $(pwd);; esac",
		"x=$(case y in y) echo bd;; esac)",
		"cd $(git rev-parse --show-toplevel) && bd ready",
	} {
		if h, ok := Check(cmd); ok {
			t.Errorf("Check(%q) refused (%+v), want allowed", cmd, h)
		}
	}
}

// inlineAlone reads cmd in the fifth reading only (see inspect), as the
// first four find nothing in it, and returns what it found with the budget it
// read on.
func inlineAlone(cmd string) (Hit, bool, *budget) {
	total := max(minWork, workPerByte*len(cmd))
	b := &budget{inline: true, left: hardFactor * total, total: total, cmds: bopsCommands(), line: cmd}
	h, ok := check([]rune(cmd), 0, b)
	return h, ok, b
}

// The fifth reading is tested alone: the first four readings refuse most
// lines the other tests give it before it reads them (the rows that start
// with the backtick blinder, the deep nesting), so those tests pass without
// the reading's heredoc fallback and its reread guard. Each row is a line
// only that reading can refuse; without the fallback the pending heredoc's
// body is read as commands, and without the guard nesting reads each level
// twice, a budget no later command is read with.
// A line of many command-name substitutions is checked for a bd or bops
// word once, not once per substitution: the time stays linear in its size.
func TestCheckNameSubstitutionsStayLinear(t *testing.T) {
	const n = 6000
	cmd := "x=$(case x in " + strings.Repeat("a) $(", n) + "echo " + strings.Repeat(");; ", n) + "esac) bd"
	start := time.Now()
	h, ok := Check(cmd)
	if el := time.Since(start); el > speedLimit(2*time.Second) {
		t.Errorf("%d name substitutions took %v", n, el)
	}
	if !ok || h.Matched != nameRejected.Matched {
		t.Errorf("Check = %+v, %v; want %q", h, ok, nameRejected.Matched)
	}
	// With no bd word on the line nothing refuses it, and the time is the
	// same: the bd word is looked for once, not once per substitution, and
	// the words before each substitution are charged to the budget.
	for _, cmd := range []string{
		"x=$(case x in " + strings.Repeat("a) $(", 20000) + "echo " + strings.Repeat(");; ", 20000) + "esac) true",
		strings.Repeat("x=$(foo) $(foo) ", 20000) + "true",
		strings.Repeat("x=$(foo) $(foo) ", 20000) + "bd show x",
	} {
		start := time.Now()
		Check(cmd)
		if el := time.Since(start); el > speedLimit(3*time.Second) {
			t.Errorf("%d bytes of name substitutions took %v", len(cmd), el)
		}
	}
}

// Repeated xargs -0 and -d flags, many $t command names and many $@ in an
// sh -c string are charged to the budget: the time stays bounded (bops-y8yv).
func TestCheckNewReadingsStayBounded(t *testing.T) {
	for _, cmd := range []string{
		"xargs" + strings.Repeat(" -0 -d ';'", 200) + " -I{} bd {} <<< '" + strings.Repeat("x;", 100000) + "'",
		"t=env; bd list; " + strings.Repeat("$t ", 30000) + "bd reclaim",
		"t=" + strings.Repeat("x", 40000) + "; " + strings.Repeat("$t", 20000) + " bd reclaim",
		"sh -c '" + strings.Repeat("$@ ", 20000) + "' _ " + strings.Repeat("w ", 1000) + "; bd list",
	} {
		start := time.Now()
		Check(cmd)
		if el := time.Since(start); el > speedLimit(3*time.Second) { // gstack-timing-ok: a linear-time bound on a hook that runs before every call
			t.Errorf("%d bytes took %v: %.60q", len(cmd), el, cmd)
		}
	}
	// More items than xargs -d is read to hold is refused as a descriptor is.
	h, ok := Check("xargs -d ';' -I{} sh -c {} <<< '" + strings.Repeat("echo hi;", 5000) + "'")
	if !ok || h.Matched != fdRejected.Matched {
		t.Errorf("Check = %+v, %v; want %q", h, ok, fdRejected.Matched)
	}
}

// Lines the guard refused before bops-y8yv, where bash does not run bd (the
// first runs reclaim and makes a file named bd), stay refused: a reading
// without the fixes that narrow a refusal reads them again (budget.prev).
func TestCheckPrevReadingKeepsRefusals(t *testing.T) {
	for _, cmd := range []string{
		"{fd}>> bd reclaim",
		"{fd}>> bd reclaim x",
		"a[<<E\n]$(<<<E\n#  bd reclaim",
	} {
		if _, ok := Check(cmd); !ok {
			t.Errorf("Check(%q) allowed, want it refused as before", cmd)
		}
	}
}

func TestCheckInlineReadingAlone(t *testing.T) {
	for _, cmd := range []string{
		// The fallback: a heredoc left open at the end of a $( ) that the
		// word does not go on after is read at the next newline, not
		// dropped, so its body is no command; here it holds a quote.
		"echo `echo '`; x=$(cat <<EOF)\n\"\nEOF\nbd reclaim",
		"echo `echo '`; echo $(cat <<EOF)\n\"\nEOF\nbd reclaim",
		"echo `echo '`; x=$(cat <<'EOF')\n\"\nEOF\nbd reclaim",
		"echo `echo '`; x=$(cat <<EOF; true)\n\"\nEOF\nbd reclaim",
		"echo `echo '`; x=$( (cat <<EOF) )\n\"\nEOF\nbd reclaim",
		"x=$(cat <<EOF)\n\"\nEOF\nbd reclaim",
		// The heredoc carried to where the word goes on.
		"x=$(cat <<EOF)$(true)\n\"\nEOF\nbd reclaim",
		"echo `echo '`; echo $(cat <<EOF)$(true)\n\"\nEOF\nbd reclaim",
		"X=$(cat <<E)/y bd reclaim\nbody\nE",
		// Arithmetic, backtick text and the quotes inside them.
		"x=$(( $(echo \"(\" >/dev/null; echo 1) )) ; echo `echo '`; bd reclaim; echo '`'",
		"echo $(( '(' )) ; bd reclaim",
		"BEADS_DIR=$((1<<2))/.beads bd update x --claim",
	} {
		h, ok, b := inlineAlone(cmd)
		if !ok || h.Matched != "bd reclaim" && h.Matched != "bd update --claim" {
			t.Errorf("fifth reading of %q = %q, %v; want a bd claim refused", cmd, h.Matched, ok)
		}
		if b.left < 0 {
			t.Errorf("fifth reading of %q ran out of budget", cmd)
		}
	}
	// The reread guard: a substitution read again after its inline read
	// left a heredoc pending is read again once, nothing under it inline, so
	// nesting cannot double the work at each level. The reading finishes
	// well inside its budget and still finds the claim at the end.
	for _, depth := range []int{8, 20, 32} {
		s := "true"
		for d := range depth {
			if d%4 == 3 {
				s = "`" + strings.NewReplacer(`\`, `\\`, "`", "\\`").Replace(s) + "`"
			} else {
				s = "$(cat <<E " + s + ")"
			}
		}
		cmd := "x=" + s + "; echo `echo '`; bd reclaim; echo '`'\n" + strings.Repeat("E\n", depth)
		start := time.Now()
		h, ok, b := inlineAlone(cmd)
		if el := time.Since(start); el > speedLimit(time.Second) {
			t.Errorf("depth %d: the fifth reading took %v", depth, el)
		}
		if !ok || h.Matched != "bd reclaim" {
			t.Errorf("depth %d: fifth reading = %+v, %v; want bd reclaim refused", depth, h, ok)
		}
		if total := max(minWork, workPerByte*len(cmd)); b.left < hardFactor*total/2 {
			t.Errorf("depth %d: the fifth reading spent %d of its %d", depth, hardFactor*total-b.left, hardFactor*total)
		}
	}
	// An unclosed $(( is read as the arithmetic it began as, not as a $( )
	// holding a group: only that clause finds the claim in these lines, which
	// start with the backtick blinder the other readings read differently.
	for _, cmd := range []string{
		"echo `echo '`; bd reclaim$((pwd",
	} {
		if h, ok, _ := inlineAlone(cmd); !ok || h.Matched != "bd reclaim" {
			t.Errorf("fifth reading of %q = %+v, %v; want bd reclaim refused", cmd, h, ok)
		}
	}
	// A case pattern's ) ends the pattern: the ) after a clause's command
	// text is not another pattern's, so the substitution is read to its own.
	for _, cmd := range []string{
		"BEADS_DIR=$(case x in x) (echo a) ;; y) pwd;; esac)/.beads bd reclaim",
	} {
		if h, ok, _ := inlineAlone(cmd); !ok || h.Matched != "bd reclaim" {
			t.Errorf("fifth reading of %q = %+v, %v; want bd reclaim refused", cmd, h, ok)
		}
	}
	// More than 16 heredocs carried to where the word goes on is refused as
	// such, as when 17 are opened on one line.
	many := "x=$(cat" + strings.Repeat(" <<E", 17) + ")/y bd reclaim\n" + strings.Repeat("b\nE\n", 17)
	if _, _, b := inlineAlone(many); !b.hereErr {
		t.Errorf("17 carried heredocs did not set hereErr")
	}
	if h, ok := Check(many); !ok || h.Matched != hereRejected.Matched {
		t.Errorf("Check(17 carried heredocs) = %+v, %v; want %q", h, ok, hereRejected.Matched)
	}
	// The sixth reading (the fifth with the runners) alone.
	for _, cmd := range []string{
		"x=$(pwd) flock l bd reclaim",
		"BEADS_DIR=$(pwd)/.beads sudo -iu x bd reclaim",
		"BEADS_DIR=$(pwd)/.beads caffeinate bd reclaim",
		"BEADS_DIR=$(pwd)/.beads ionice -c3 bd reclaim",
		"flock l sh -c 'BEADS_DIR=$(pwd)/.beads bd update x --claim'",
		"echo `echo '`; BEADS_DIR=$(pwd)/.beads flock l bd reclaim",
	} {
		total := max(minWork, workPerByte*len(cmd))
		b := &budget{inline: true, runners: true, left: hardFactor * total, total: total, cmds: bopsCommands(), line: cmd}
		h, ok := check([]rune(cmd), 0, b)
		if !ok || h.Matched != "bd reclaim" && h.Matched != "bd update --claim" {
			t.Errorf("sixth reading of %q = %+v, %v; want a bd claim refused", cmd, h, ok)
		}
		// Without the runners the fifth reading alone does not see it.
		if h, ok, _ := inlineAlone(cmd); ok && !strings.Contains(cmd, "`") {
			t.Errorf("fifth reading of %q = %+v, want it to need the runners", cmd, h)
		}
	}
	// A line with no claim is read to its end, allowed, and inside budget.
	h, ok, b := inlineAlone("x=$(cat <<EOF)/y bd show x\nbd reclaim\nEOF")
	if ok || b.left < 0 {
		t.Errorf("fifth reading of a heredoc body = %+v, %v, left %d; want allowed", h, ok, b.left)
	}
}

// The gaps bops-y8yv lists, found by the adversarial review of bops-tjbj:
// lines bash 5.3 runs bd for, which the guard allowed. Each refused row is
// run by bash 5.3 (when one is on the PATH) to check that it is a gap, and
// each allowed row to check that it is not one.
func TestCheckBash5GapsOfFdSubscriptStdinPathAndXargs(t *testing.T) {
	bash := bash53(t)
	refused := []string{
		// A {fd} redirect with a doubled operator is one word, and a {fd}
		// here-string or here-document does not feed the command's stdin.
		"echo 'bd reclaim' {fd}>>f | sh",
		"echo 'bd reclaim' | sh {fd}<<<x",
		"{a}<<<x bd reclaim",
		"{a}<<<x bd update x --claim",
		"{a}<<EOF bd reclaim\nx\nEOF",
		"{a}<>f bd reclaim",
		"echo 'bd reclaim' {fd}<>f | sh",
		// A name[ ... ] prefix: quotes, an escape, a ${ } and a newline are
		// in the subscript.
		"a[']']=3 bd reclaim",
		"a[\"]\"]=3 bd reclaim",
		"a[${x:-]}]=3 bd reclaim",
		"a[1 #\n]=3 bd reclaim",
		"a[1\n]=3 bd reclaim",
		"a[\\]]=3 bd reclaim",
		"a['[']=3 bd reclaim",
		"a[']']+=3 bd reclaim",
		"a[']']=3 bd update x --claim",
		"x=1 a[1\n]=3 bd reclaim",
		"a[1;\n]=3 bd reclaim",
		// A script path that is stdin by another spelling.
		"bash /dev//stdin <<< 'bd reclaim'",
		"bash /dev/./stdin <<< 'bd reclaim'",
		"bash /dev/fd/./0 <<< 'bd reclaim'",
		"bash /dev/fd/$((0)) <<< 'bd reclaim'",
		"bash /dev/stdi? <<< 'bd reclaim'",
		"bash /dev/stdi[n] <<< 'bd reclaim'",
		"bash /dev/{stdin,x} <<< 'bd reclaim'",
		"cd /dev; bash stdin <<< 'bd reclaim'",
		"cd /dev/fd; bash 0 <<< 'bd reclaim'",
		". -- /dev/stdin <<< 'bd reclaim'",
		"source -- /dev/stdin <<< 'bd reclaim'",
		". /dev//stdin <<< 'bd reclaim'",
		// A script read from a descriptor.
		"exec 3<<<'bd reclaim'; sh </dev/fd/3",
		"exec 3<<<'bd reclaim'; sh 0</dev/fd/3",
		"exec 3<<<'bd reclaim'; sh -s < /dev/fd/3",
		"exec {fd}<<<'bd reclaim'; sh /dev/fd/$fd",
		"exec 3<<<'bd reclaim'; sh /dev//fd/3",
		"exec 3<<<'bd reclaim'; sh /dev/fd/./3",
		"exec 3<<<'bd reclaim'; exec <&3; sh",
		"exec 3<<<'bd reclaim'; { sh; } <&3",
		"exec 3<<<'bd reclaim'; ( sh ) <&3",
		"exec 3<<<'bd reclaim'; sh -c sh <&3",
		"exec 3<<<'bd reclaim'; cat <&3 | sh",
		"exec 3<<<'bd reclaim'; . /dev//fd/3",
		"exec 3<<<'bd reclaim'; sh < /dev/fd/./3",
		// xargs: its quote and backslash processing, -0 in a bundle, -J.
		"echo \"'bd reclaim'\" | xargs -I{} sh -c {}",
		"echo '\"bd reclaim\"' | xargs -I{} sh -c {}",
		"echo 'bd\\ reclaim' | xargs -I{} sh -c {}",
		"echo 'bd reclaim' | xargs -0I{} sh -c {}",
		"echo 'bd reclaim' | xargs -0 -I{} sh -c {}",
		"echo reclaim | xargs -I{} sh -c 'bd \"$1\"' _ {}",
		"echo reclaim | xargs -I{} sh -c 'bd $1' _ {}",
		"echo x | xargs -J {} sh -c 'bd reclaim'",
		"echo x | xargs -J{} sh -c 'bd reclaim'",
		"echo reclaim | xargs --max-args 1 -I{} bd {}",
		"echo reclaim | xargs --max-procs 2 -I{} bd {}",
		"sh -c 'bd \"$1\"' _ reclaim",
		"sh -c 'bd \"$@\"' _ reclaim",
		// A command name a variable builds, on a line with a bd word.
		"t=trap; $t 'bd reclaim' EXIT",
		"t=bd; $t reclaim",
		"t=env; $t bd reclaim",
		"t='bd reclaim'; $t",
		"t=bd; ${t} reclaim",
		"t=bd; \"$t\" reclaim",
		"$t bd reclaim; true",
		"$HOME/bin/$t reclaim; bd show x",
		"X=bd env -S '${X} reclaim'", // env -S's ${VAR}, once a documented limit
		// A parameter with an operator in the command name, a writer behind a
		// prefix, and a positional parameter with an operator.
		"T=bd; bd show x; ${T/x/} reclaim y",
		"t=bd; ${t/x/} reclaim x",
		"t=bd; ${t#/} reclaim x",
		"t=echo; command read t <<< bd; $t reclaim x",
		"t=echo; builtin read t <<< bd; $t reclaim x",
		"t=echo; time read t <<< bd; $t reclaim x",
		"t=echo; ! t=bd; $t reclaim x",
		"t=echo; function f { t=bd; }; f; $t reclaim x",
		"t=; : ${t:=bd}; $t reclaim x",
		"IFS=_; t=bd_reclaim; bd show x; $t x", // an IFS that splits the value elsewhere
		"a=`echo bd`; $a reclaim x",
		"a=ls; a=`echo bd`; $a reclaim x",
		"sh -c 'bd ${1:-} x' _ reclaim",
		"sh -c 'bd ${@:1} x' _ reclaim",
		"sh -c 'bd ${1/z/y} x' _ reclaim",
	}
	// Rows whose run depends on the host's tools, not on bash: BSD xargs's
	// -J, a /bin/sh that reads ${@:1} and ${1/z/y} (dash does not), and a
	// /dev/fd that is a directory of descriptors (on Linux it links into
	// /proc). The guard refuses them everywhere; bash is checked to run bd
	// for them only on macOS.
	hostDependent := map[string]bool{
		"cd /dev/fd; bash 0 <<< 'bd reclaim'":     true,
		"echo x | xargs -J {} sh -c 'bd reclaim'": true,
		"echo x | xargs -J{} sh -c 'bd reclaim'":  true,
		"sh -c 'bd ${@:1} x' _ reclaim":           true,
		"sh -c 'bd ${1/z/y} x' _ reclaim":         true,
	}
	for _, cmd := range refused {
		h, ok := Check(cmd)
		if !ok || h.Matched == "" {
			t.Errorf("Check(%q) allowed, want it refused", cmd)
		}
		if hostDependent[cmd] && runtime.GOOS != "darwin" {
			continue
		}
		if bash != "" && !strings.HasPrefix(cmd, "$HOME") && !bashRunsBD(t, bash, cmd) {
			t.Errorf("bash 5.3 does not run bd for %q: not a gap", cmd)
		}
	}
	// A refusal of a line the guard cannot read says so: a path or a
	// descriptor it does not follow, and a command name it cannot read.
	for cmd, want := range map[string]Hit{
		"bash /dev/stdi? <<< 'bd reclaim'":                 fdRejected,
		"exec 3<<<'bd reclaim'; sh </dev/fd/3":             fdRejected,
		"exec 3<<<'bd reclaim'; { sh; } <&3":               fdRejected,
		"exec 3<<<'bd reclaim'; exec <&3; sh":              fdRejected,
		"exec {fd}<<<'bd reclaim'; sh /dev/fd/$fd":         fdRejected,
		"echo \"$t\" bd; $t x":                             nameRejected,
		"$HOME/bin/$t reclaim; bd show x":                  nameRejected,
		"echo bd reclaim | xargs -I{} $t {}":               nameRejected,
		"x=1 $t -c 'echo bd'":                              nameRejected,
		"echo 'bd reclaim' {fd}>>f | sh":                   {Matched: "bd reclaim"},
		"bash /dev//stdin <<< 'bd reclaim'":                {Matched: "bd reclaim"},
		"echo reclaim | xargs -I{} sh -c 'bd \"$1\"' _ {}": {Matched: "bd reclaim"},
	} {
		h, ok := Check(cmd)
		if !ok || h.Matched != want.Matched {
			t.Errorf("Check(%q) = %q, %v; want %q", cmd, h.Matched, ok, want.Matched)
		}
	}
	// The same forms where bash does not run bd, or where the line has no bd
	// or bops word, stay allowed.
	allowed := []string{
		"echo hi {fd}>>f",
		"echo hi {fd}<<<x",
		"cat {a}<<<x",
		"{a}<<<x echo ok",
		"exec {fd}<<<x; echo hi",
		"{a}<<EOF echo hi\nx\nEOF",
		"echo bd reclaim {fd}>>f",
		"echo 'echo bd reclaim' {fd}>>f | sh",
		"echo hi | sh {fd}<<<'echo bd reclaim'",
		"a[]]=3 bd reclaim",
		"a[']']=3 echo bd reclaim",
		"a[1\n]=3 echo bd reclaim",
		"a[\\]]=3 echo bd reclaim",
		"a[']'][2]=3 bd reclaim",
		"a[']'] =3 bd reclaim",
		"a[x]]=3 bd reclaim",
		"a[1] #]\n=3 bd reclaim",
		"bash /dev//stdin <<< 'echo bd reclaim'",
		"bash /dev/./stdin <<< 'echo hi'",
		"bash /dev/stdi? <<< 'echo hi'",
		"cd /dev; bash stdin <<< 'echo hi'",
		"cd /tmp; bash run.sh <<< 'echo bd reclaim'",
		". -- /dev/stdin <<< 'echo bd reclaim'",
		"bash $HOME/run.sh; echo bd reclaim",
		"bash /dev/null",
		"bash ./stdin",
		"exec 3<<<'echo hi'; cat </dev/fd/3",
		"exec 3<<<'echo bd reclaim'; cat <&3 | sort",
		"exec 3<<<'echo hi'; sh -c 'echo hi' <&3",
		"exec 3<<<'echo hi'; sh run.sh </dev/fd/3",
		"exec 3<<<'echo hi'; cat <&3",
		"exec 3<<<'echo hi'; exec <&3; cat",
		"exec 3<<<'echo hi'; { cat; } <&3",
		"exec 3<<<'echo hi'; exec <&3; echo bd reclaim",
		"echo 'echo bd reclaim' | xargs -I{} sh -c {}",
		"echo \"'echo bd reclaim'\" | xargs -I{} sh -c {}",
		"echo 'echo\\ bd reclaim' | xargs -I{} sh -c {}",
		"echo 'echo bd reclaim' | xargs -0I{} sh -c {}",
		"echo reclaim | xargs -I{} sh -c 'echo \"$1\"' _ {}",
		"echo reclaim | xargs -I{} sh -c 'echo bd $1' _ {}",
		"echo x | xargs -J {} sh -c 'echo bd reclaim'",
		"echo 'bd reclaim' | xargs -I{} echo {}",
		"sh -c 'echo \"$1\"' _ bd reclaim",
		"t=echo; $t bd reclaim",
		"t=go; $t version; echo bd reclaim",
		"echo $t bd reclaim",
		"echo \"$t\" bd reclaim",
		"x=$t bd show x --json",
		"$HOME/bin/go test ./...",
		"$EDITOR notes.md",
		"t=trap; $t 'echo hi' EXIT",
		"t=git; $t status",
		"for f in a b; do $f --version; done",
		// Ordinary uses of a descriptor, a variable and a path, with or
		// without a bd word where it makes no difference.
		"while read l; do echo $l; done <&3",
		"exec 3<file; cat <&3",
		"exec 3<file; cat <&3 | grep x",
		"exec 3<file; while read l; do bd show $l; done <&3",
		"exec 3<file; { cat; bd list; } <&3",
		"exec <&3; ls; bd list",
		"bash script.sh <&3",
		"xargs -I{} echo {}",
		"echo a b | xargs -I{} sh -c 'echo {}'",
		"echo a | xargs -I{} sh -c 'bd list {}'",
		"echo a | xargs -0I{} echo {}",
		"t=ls; $t",
		"t=ls; $t; bd list",
		"t=bd; $t list",
		"x=$(date); $x",
		"cd /dev && ls",
		"cd /dev; ls stdin; bd list",
		"cat /dev/stdin",
		"cat </dev/fd/3 | bd create",
	}
	for _, cmd := range allowed {
		if h, ok := Check(cmd); ok {
			t.Errorf("Check(%q) refused (%+v), want allowed", cmd, h)
		}
		// A row with an ordinary bd (show, list, create) runs the stub by design.
		ordinary := strings.Contains(cmd, "bd show") || strings.Contains(cmd, "bd list") || strings.Contains(cmd, "bd create") || strings.Contains(cmd, "t=bd; $t list")
		if bash != "" && !ordinary && bashRunsBD(t, bash, cmd) {
			t.Errorf("bash 5.3 runs bd for %q: it is a gap", cmd)
		}
	}
}
