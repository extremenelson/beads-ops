package guard

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/extremenelson/beads-ops/bops"
	"github.com/extremenelson/beads-ops/bops/internal/manifest"
)

func TestCheckRefusesRawClaims(t *testing.T) {
	for cmd, want := range map[string]string{
		"bd update bops-1 --claim":                "bd update --claim",
		"bd update x $'--claim\\x00'":             "bd update --claim", // a NUL ends the argument
		"bd $'\\562eclaim'":                       "bd reclaim",        // \562 keeps one byte: r
		"cat <<$'EOF'\nx\nEOF\nbd reclaim":        "bd reclaim",        // the delimiter is EOF
		"cat <<$\"EOF\"\nx\nEOF\nbd reclaim":      "bd reclaim",
		"cat <<$'E\\x4fF'\nx\nEOF\nbd reclaim":    "bd reclaim", // the delimiter is decoded: EOF
		"cat <<$'EOF\\0junk'\nx\nEOF\nbd reclaim": "bd reclaim", // a NUL ends it
		// \c never reads past the closing quote, which bash finds first
		"echo $'\\c'; bd reclaim":               "bd reclaim",
		"echo $'\\c\\\\'; bd reclaim":           "bd reclaim",
		"echo $'\\c\\''; bd reclaim":            "bd reclaim",
		"cat <<$'\\c'\nx\n\\c\nEOF\nbd reclaim": "bd reclaim",
		// \\ is one backslash, so the c after it is a letter and ends nothing
		"printf 'true\\\\c; bd reclaim' | sh":            "bd reclaim",
		"echo 'true\\\\c; bd reclaim' | sh":              "bd reclaim",
		"printf 'true\\\\v; bd reclaim' | sh":            "bd reclaim",
		"printf 'true\\\\\\\\c; bd reclaim' | sh":        "bd reclaim",
		"printf 'bd\\a\\b\\e\\f\\r\\v; bd reclaim' | sh": "bd reclaim",
		"bd update --claim bops-1":                       "bd update --claim",
		"bd update bops-1 --claim=true --json":           "bd update --claim",
		"bd --actor me update bops-1 --claim":            "bd update --claim",
		"bd -C /repo --json update bops-1 --claim":       "bd update --claim",
		"/usr/local/bin/bd update x --claim":             "bd update --claim",
		"cd /repo && bd update x --claim":                "bd update --claim",
		"bd show x; bd update x --claim":                 "bd update --claim",
		"bd show x | bd update x --claim":                "bd update --claim",
		"(bd update x --claim)":                          "bd update --claim",
		"echo $(bd update x --claim)":                    "bd update --claim",
		"echo `bd reclaim`":                              "bd reclaim",
		"BEADS_ACTOR=me bd update x --claim":             "bd update --claim",
		"env -u FOO BEADS_ACTOR=me bd update x --claim":  "bd update --claim",
		"timeout 30 bd update x --claim":                 "bd update --claim",
		"command bd reclaim":                             "bd reclaim",
		"bd reclaim":                                     "bd reclaim",
		"bd reclaim --dry-run":                           "bd reclaim",
		"bd ready --claim --json":                        "bd ready --claim",
		"sh -c 'bd update x --claim'":                    "bd update --claim",
		"bash -lc \"bd reclaim\"":                        "bd reclaim",
		"if true; then bd reclaim; fi":                   "bd reclaim",
		"bd update x \\\n  --claim":                      "bd update --claim",
		"cat <<EOF\nbd reclaim\nEOF\nbd reclaim":         "bd reclaim",
		"b'd' update x --claim":                          "bd update --claim",
		"2>/dev/null bd reclaim":                         "bd reclaim",
		"bd update x --claim 2>&1":                       "bd update --claim",
	} {
		h, ok := Check(cmd)
		if !ok || h.Matched != want {
			t.Errorf("Check(%q) = %+v, %v; want %q", cmd, h, ok, want)
		}
		if ok && h.Use == "" {
			t.Errorf("Check(%q): no bops command to use", cmd)
		}
	}
}

// Redirects, eval, arithmetic and command substitution inside double
// quotes (review findings): each row must be refused.
func TestCheckRefusesThroughShellSyntax(t *testing.T) {
	for cmd, want := range map[string]string{
		"2>&1 bd reclaim":                       "bd reclaim",
		"> out bd reclaim":                      "bd reclaim",
		"&>/dev/null bd reclaim":                "bd reclaim",
		">| out bd reclaim":                     "bd reclaim",
		"eval bd reclaim":                       "bd reclaim",
		"eval 'bd update x --claim'":            "bd update --claim",
		"x=$((1<<2))\nbd reclaim":               "bd reclaim",
		"(( y = x << 1 ))\nbd reclaim":          "bd reclaim",
		"echo $((true) ); bd reclaim":           "bd reclaim",
		"echo $((true) | cat); bd reclaim":      "bd reclaim",
		"n=$(( $(bd reclaim | wc -l) + 1 ))":    "bd reclaim",
		"x=\"$(bd update b-1 --claim --json)\"": "bd update --claim",
		"echo \"id: `bd reclaim`\"":             "bd reclaim",
		"bash -o pipefail -c 'bd reclaim'":      "bd reclaim",
		"coproc bd reclaim":                     "bd reclaim",
		"cat <<A\n$((1<<2))\nA\nbd reclaim":     "bd reclaim",
		"git commit -m \"$(cat <<'EOF'\ndon't do this\nEOF\n)\" && bd reclaim": "bd reclaim",
		"bd list <<< \"x\"\nbd reclaim":                                        "bd reclaim",
		"echo \"<b>\"& bd reclaim":                                             "bd reclaim",
		"x=\"$(echo \"$(bd reclaim)\")\"":                                      "bd reclaim",
	} {
		h, ok := Check(cmd)
		if !ok || h.Matched != want {
			t.Errorf("Check(%q) = %+v, %v; want %q", cmd, h, ok, want)
		}
	}
	for _, cmd := range []string{
		"echo $((1<<2))",
		"git commit -m \"$(cat <<'EOF'\nsubject (with a paren)\n\nnever bd update x --claim\nbd reclaim\nEOF\n)\"",
		"echo \"$(echo bd reclaim)\"",
		"gh pr create --body \"$(cat <<'EOF'\n## Summary\n1) adds the guard\n2) refuses `bd reclaim`\nEOF\n)\"",
		"git commit -m \"$(cat <<'EOF'\nguard: fix :)\nNow `bd reclaim` is refused.\nEOF\n)\"",
		"git commit -m \"$(cat <<'EOF'\nIt's fixed\nEOF\n)\" && echo \"done; bd reclaim is refused\"",
		"echo \"$(echo \")\") && bd reclaim\"",
		"echo \"<b>\"& echo hi",
	} {
		if h, ok := Check(cmd); ok {
			t.Errorf("Check(%q) refused (%+v), want allowed", cmd, h)
		}
	}
}

// env -S, bundled sudo options ending in a valued one, function and coproc
// NAME bodies, and runners outside the wrappers table (bops-csxs): each row
// must be refused, and the second list allowed.
func TestCheckRefusesThroughRunners(t *testing.T) {
	// refused only by the bash 5.x reading, before bops-csxs as after
	bash5 := "sh -c $'echo `echo \\'`; bd reclaim; echo \\'`\\''"
	for cmd, want := range map[string]string{
		// env -S: its value is the command
		"env -S 'bd reclaim'":                      "bd reclaim",
		"env -S'bd reclaim'":                       "bd reclaim",
		"env --split-string='bd update x --claim'": "bd update --claim",
		"env --split-string 'bd reclaim'":          "bd reclaim",
		"env -iS 'bd reclaim'":                     "bd reclaim",
		"env -S 'bd update x' --claim":             "bd update --claim",
		"env -S '-i FOO=1 bd reclaim'":             "bd reclaim",
		"env -S 'bops claim b-1 --force'":          "bops claim --force",
		"env -S x bd reclaim":                      "bd reclaim", // as before: x is -S's value, bd the program
		"env -S 'bd update x' 2>/dev/null --claim": "bd update --claim",
		"mise -C dir exec -- bd reclaim":           "bd reclaim",
		"coproc bd reclaim":                        "bd reclaim",
		// sudo: bundled short options ending in a valued one
		"sudo -iu bob bd reclaim":                "bd reclaim",
		"sudo -Eu bob bd update x --claim":       "bd update --claim",
		"sudo -nu bob bops reap --dry-run=false": "bops reap --dry-run=false",
		"sudo -ubob bd reclaim":                  "bd reclaim",
		"sudo -iu bd reclaim":                    "bd reclaim", // as before: bd is read as the program too
		// function and coproc NAME bodies
		"function f { bd reclaim; }":             "bd reclaim",
		"function f() { bd reclaim; }":           "bd reclaim",
		"function f { bd update x --claim; }":    "bd update --claim",
		"function f\n{\nbd reclaim\n}":           "bd reclaim",
		"coproc NAME { bd reclaim; }":            "bd reclaim",
		"coproc worker { bd update x --claim; }": "bd update --claim",
		// runners
		"mise exec -- bd reclaim":                        "bd reclaim",
		"mise exec node@20 -- bd update x --claim":       "bd update --claim",
		"mise x -- bd reclaim":                           "bd reclaim",
		"mise exec -c 'bd reclaim'":                      "bd reclaim",
		"mise exec --command 'bd reclaim'":               "bd reclaim",
		"flock /tmp/l bd reclaim":                        "bd reclaim",
		"flock -w 5 /tmp/l bd update x --claim":          "bd update --claim",
		"flock /tmp/l -c 'bd reclaim'":                   "bd reclaim",
		"flock -x /tmp/l bops gc --dry-run=false":        "bops gc --dry-run=false",
		"ionice -c 3 bd reclaim":                         "bd reclaim",
		"ionice -c3 -n7 bd reclaim":                      "bd reclaim",
		"caffeinate -i bd reclaim":                       "bd reclaim",
		"caffeinate -t 60 bd update x --claim":           "bd update --claim",
		"builtin command bd reclaim":                     "bd reclaim",
		"builtin eval bd reclaim":                        "bd reclaim",
		"script -q /dev/null bd reclaim":                 "bd reclaim",
		"script -c 'bd reclaim'":                         "bd reclaim",
		"script -qc 'bd reclaim' /dev/null":              "bd reclaim",
		"script --command='bd reclaim' log":              "bd reclaim",
		"watch bd reclaim":                               "bd reclaim",
		"watch -n 5 'bd update x --claim'":               "bd update --claim",
		"watch -n5 -d bd reclaim":                        "bd reclaim",
		"find . -exec bd reclaim \\;":                    "bd reclaim",
		"find . -name x -execdir bd update {} --claim +": "bd update --claim",
		"find . -ok bd reclaim ';'":                      "bd reclaim",
		"find . -exec true \\; -exec bd reclaim \\;":     "bd reclaim",
		// review findings
		"sudo -iu bob printf 'bd reclaim' | sh":                               "bd reclaim",
		"sudo -iu bob <<EOF\nbd reclaim\nEOF":                                 "bd reclaim",
		"sudo -iu bob <<<'bd reclaim'":                                        "bd reclaim",
		"script -q /dev/null <<EOF\nbd reclaim\nEOF":                          "bd reclaim",
		"script -q /dev/null <<<'bd reclaim'":                                 "bd reclaim",
		"script -F /dev/null bd reclaim":                                      "bd reclaim", // BSD's -F takes no value
		"script -- /dev/null bd reclaim":                                      "bd reclaim",
		"flock -n -- /tmp/l bd reclaim":                                       "bd reclaim",
		"env X=u timeout 5 sudo -iu bob bd reclaim":                           "bd reclaim", // X=u is no option
		"watch -x sh -c 'bd reclaim'":                                         "bd reclaim", // -x: the words as they are
		"watch --exec sh -c 'bd reclaim'":                                     "bd reclaim",
		"bash -c \"$(sudo -iu root echo bd reclaim)\"":                        "bd reclaim",
		strings.Repeat("find -exec ", 1500) + "true ';'; env -S 'bd reclaim'": "bd reclaim", // nested finds cannot drain the budget
		// what the guard refused before is still refused: the new reading cannot hide it
		strings.Repeat("find . -exec ", 200) + "true " + strings.Repeat("a ", 3000) + "\\; ; " + bash5:               "bd reclaim",
		strings.Repeat("env -S a ", 20) + "true " + strings.Repeat(strings.Repeat("'", 50)+" ", 1200) + "; " + bash5: "bd reclaim",
		"echo `echo '`; sudo -iu bd reclaim; echo '`'":                                                               "bd reclaim",
		"env -S 'bd #' reclaim":                                                         "bd reclaim", // # ends -S's string, not env's words
		"env -S 'echo a; bd reclaim'":                                                   "bd reclaim", // -S's string is read as a script, so ; ends a command (fails closed)
		"env -S $'bd\\n' reclaim":                                                       "bd reclaim",
		"find . -exec sudo -p + bd reclaim \\;":                                         "bd reclaim", // + ends -exec only after {}
		strings.Repeat("watch ", 40) + "true; sh -c \"sh -c 'bd reclaim x'\"":           "bd reclaim",
		"sh -c '" + strings.Repeat("watch ", 80) + "true; sh -c \"bd reclaim x\"'":      "bd reclaim",
		"flock f flock f flock f flock f bd reclaim":                                    "bd reclaim", // four runners deep is read
		"sh -c 'sh -c \"sh -c \\\"flock f bd reclaim\\\"\"'":                            "bd reclaim",
		"flock f flock f flock f env -S 'bd reclaim'":                                   "bd reclaim",
		"sh -c 'sh -c \"sh -c \\\"sh -c \\\\\\\"sudo -iu bob bd reclaim\\\\\\\"\\\"\"'": "bd reclaim",
		"env -S 2>/dev/null 'bd reclaim'":                                               "bd reclaim", // a redirect before an option's value
		"env --split-string 2>/dev/null 'bd reclaim'":                                   "bd reclaim",
		"flock /tmp/l -c 2>/dev/null 'bd reclaim'":                                      "bd reclaim",
		"script -qc 2>/dev/null 'bd reclaim' /dev/null":                                 "bd reclaim",
		"mise exec -c 2>/dev/null 'bd reclaim'":                                         "bd reclaim",
		"a=(`\"`) flock l bd reclaim":                                                   "bd reclaim", // a command only the earlier reading sees
		"a=(`\"`) env -S 'bd reclaim'":                                                  "bd reclaim",
		"<<<`<<`E sudo -iu b bd reclaim":                                                "bd reclaim",
		"<<<`<<`E find . -exec bd reclaim \\;":                                          "bd reclaim",
		"echo \"$(cat <<EOF | sh; a=(\nEOF)\nEOF)\"\nfunction f { bd reclaim; }":        "bd reclaim",
	} {
		h, ok := Check(cmd)
		if !ok || h.Matched != want {
			t.Errorf("Check(%q) = %+v, %v; want %q", cmd, h, ok, want)
		}
	}
	for _, cmd := range []string{
		"env -S 'echo bd reclaim'",
		"env -S 'bd list'",
		"sudo -iu bob bd list",
		"function f { echo bd reclaim; }",
		"coproc worker { bd list; }",
		"mise exec -- bd list",
		"mise exec -c 'echo bd reclaim'",
		"flock /tmp/l bd list",
		"flock /tmp/l -c 'bd list'",
		"ionice -c 3 bd list",
		"caffeinate -i make",
		"script -q /dev/null",
		"script -q /dev/null bd list",
		"watch -n 5 bd list",
		"watch 'echo bd reclaim'",
		"find . -name '*.go' -exec grep -l reclaim {} +",
		"find . -name reclaim -print",
		"sudo -iu bob true <<EOF\nbd reclaim\nEOF",
		"script -q /dev/null true <<EOF\nbd reclaim\nEOF",
		"script -c true /dev/null <<EOF\nbd reclaim\nEOF",
		"find . -exec echo {} + -name 'bd reclaim'",
		"watch -x echo 'bd reclaim'",
		"watch -x 'bd reclaim'", // with -x the word is the program, not split as sh -c would
	} {
		if h, ok := Check(cmd); ok {
			t.Errorf("Check(%q) refused (%+v), want allowed", cmd, h)
		}
	}
}

// The runner and wrapper spellings the readings of bops-csxs missed
// (bops-55ni): each row of the first table must be refused, the second list
// allowed, and the third list is a documented limit: allowed, and the
// guard's package doc and the README say so.
func TestCheckRunnerSpellings(t *testing.T) {
	for cmd, want := range map[string]string{
		// script: util-linux -t takes no separate value, BSD's does; -F may or may not
		"script -t -c 'bd reclaim'":      "bd reclaim",
		"script -t -qc 'bd reclaim'":     "bd reclaim",
		"script -t 0 -c 'bd reclaim' f":  "bd reclaim",
		"script -t0 -c 'bd reclaim'":     "bd reclaim",
		"script -F pipe f bd reclaim":    "bd reclaim",
		"script -F f bd reclaim":         "bd reclaim",
		"script -qF pipe f bd reclaim":   "bd reclaim",
		"script -F pipe -c 'bd reclaim'": "bd reclaim",
		// env -a / --argv0 and BSD -P
		"env -a x -S 'bd reclaim'":      "bd reclaim",
		"env --argv0 x -S 'bd reclaim'": "bd reclaim",
		"env --argv0=x -S 'bd reclaim'": "bd reclaim",
		"env -ax -S 'bd reclaim'":       "bd reclaim",
		"env -a x bd reclaim":           "bd reclaim",
		"env -P /bin bd reclaim":        "bd reclaim",
		"env -P /bin -S 'bd reclaim'":   "bd reclaim",
		// over-refusals that fail closed, as env -S x bd reclaim is
		"env -iS 'echo' bd reclaim":    "bd reclaim",
		"env -S 'echo a; bd reclaim'":  "bd reclaim",
		"env -iS 'echo a; bd reclaim'": "bd reclaim",
		// valued options the tables did not list
		"sudo --user bob bd reclaim":                "bd reclaim",
		"sudo --chdir /tmp bd reclaim":              "bd reclaim",
		"sudo --prompt p bd reclaim":                "bd reclaim",
		"sudo -iu bob --chdir /x bd reclaim":        "bd reclaim",
		"mise --log-level debug exec -- bd reclaim": "bd reclaim",
		"nice -10 bd reclaim":                       "bd reclaim",
		"nice --adjustment 5 bd reclaim":            "bd reclaim",
		"nice --adjustment=5 bd reclaim":            "bd reclaim",
		// mise exec without -- or -c, and the shell it starts with no command
		"mise exec node@20 bd reclaim":                   "bd reclaim",
		"mise exec bd update x --claim":                  "bd update --claim",
		"mise x node@20 python@3 bd reclaim":             "bd reclaim",
		"mise exec node@20 <<EOF\nbd reclaim\nEOF":       "bd reclaim",
		"mise exec <<<'bd reclaim'":                      "bd reclaim",
		"mise exec node@20 -- sh <<EOF\nbd reclaim\nEOF": "bd reclaim",
		// watch -x: only a bundle's options before a valued one count
		"watch -s/tmp/x 'echo a; bd reclaim'":         "bd reclaim",
		"watch -s /tmp/x 'echo a; bd reclaim'":        "bd reclaim",
		"watch -dx bd reclaim":                        "bd reclaim",
		"watch -nx5 bd update x --notes '; ' --claim": "bd update --claim", // an x the words reading once took for -x
		"mise exec node -- bd reclaim":                "bd reclaim",
		"watch -xd bd reclaim":                        "bd reclaim",
		// runners and wrappers in no table
		"setsid bd reclaim":                                "bd reclaim",
		"setsid -w bd reclaim":                             "bd reclaim",
		"setsid --fork bd update x --claim":                "bd update --claim",
		"chrt 10 bd reclaim":                               "bd reclaim",
		"chrt -r 10 bd reclaim":                            "bd reclaim",
		"chrt --rr 10 bd reclaim":                          "bd reclaim",
		"chrt -T 1 -P 2 -D 3 -d 0 bd reclaim":              "bd reclaim",
		"chronic bd reclaim":                               "bd reclaim",
		"chronic -ev bd update x --claim":                  "bd update --claim",
		"eatmydata bd reclaim":                             "bd reclaim",
		"gtimeout 5 bd reclaim":                            "bd reclaim",
		"gtimeout -s KILL 5 bops gc --dry-run=false":       "bops gc --dry-run=false",
		"su -c 'bd reclaim'":                               "bd reclaim",
		"su -c 'bd reclaim' bob":                           "bd reclaim",
		"su - bob -c 'bd update x --claim'":                "bd update --claim",
		"runuser -l bob -c 'bops reap --dry-run=false'":    "bops reap --dry-run=false",
		"sg staff -c 'bd reclaim'":                         "bd reclaim",
		"sg staff 'bd reclaim'":                            "bd reclaim",
		"runuser -u bob bd reclaim":                        "bd reclaim",
		"runuser -u bob -- bd reclaim":                     "bd reclaim",
		"su -- root -c 'bd reclaim'":                       "bd reclaim",
		"su --session-command='bd reclaim' bob":            "bd reclaim",
		"bwrap --argv0 x bd reclaim":                       "bd reclaim",
		"bwrap --bind-fd 3 /x bd reclaim":                  "bd reclaim",
		"ltrace -D 1 bd reclaim":                           "bd reclaim",
		"prlimit -o x bd reclaim":                          "bd reclaim",
		"nsenter -W /x bd reclaim":                         "bd reclaim",
		"systemd-run -D /tmp bd reclaim":                   "bd reclaim",
		"numactl --shmmode 600 bd reclaim":                 "bd reclaim",
		"unshare --setgroups deny bd reclaim":              "bd reclaim",
		"setpriv --ptracer any bd reclaim":                 "bd reclaim",
		"sshpass -p x ssh h bd reclaim":                    "bd reclaim",
		"find . -execdir bops reap --dry-run=false {} \\;": "bops reap --dry-run=false",
		"find . -exec bops gc --dry-run false \\;":         "bops gc --dry-run=false",
		"find . -okdir bd reclaim \\;":                     "bd reclaim",
		"find . -exec chronic bd reclaim \\;":              "bd reclaim",
		"watch -n 5 bops reap --dry-run=false":             "bops reap --dry-run=false",
		"flock l bops reap --dry-run=0":                    "bops reap --dry-run=false",
		"taskset 0x1 bd reclaim":                           "bd reclaim",
		"taskset -c 0,1 bd reclaim":                        "bd reclaim",
		"taskset --cpu-list 0 bd reclaim":                  "bd reclaim",
		"doas bd reclaim":                                  "bd reclaim",
		"doas -u bob bd reclaim":                           "bd reclaim",
		"doas -C /etc/doas.conf bd reclaim":                "bd reclaim",
		"doas -u bob env bd reclaim":                       "bd reclaim",
		"unbuffer bd reclaim":                              "bd reclaim",
		"unbuffer -p bd update x --claim":                  "bd update --claim",
		"parallel bd reclaim ::: a":                        "bd reclaim",
		"parallel -j 2 'bd reclaim' ::: a b":               "bd reclaim",
		"parallel --jobs 2 bd reclaim ::: a":               "bd reclaim",
		"parallel -k 'echo {}; bd reclaim' ::: a":          "bd reclaim",
		"echo a | parallel bd update {} --claim":           "bd update --claim",
		"parallel -a f bd reclaim":                         "bd reclaim",
		"parallel -P 4 bd reclaim ::: a":                   "bd reclaim",
		"parallel --max-procs 4 bd reclaim":                "bd reclaim",
		"parallel --halt now,fail=1 bd reclaim":            "bd reclaim",
		"parallel --tagstring x bd reclaim":                "bd reclaim",
		"parallel --header : bd reclaim":                   "bd reclaim",
		"taskset -- 0x1 bd reclaim":                        "bd reclaim",
		"chrt -- 10 bd reclaim":                            "bd reclaim",
		"chrt -f -- 10 bd reclaim":                         "bd reclaim",
		"timeout -- 5 bd reclaim":                          "bd reclaim",
		"busybox ash -c 'bd reclaim'":                      "bd reclaim",
		"env -P flock -n f bd update --claim":              "bd update --claim", // -a/-P may take no value: read both ways
		"env -a -S 'bd reclaim'":                           "bd reclaim",
		"sudo --user bash -c 'bd update x --claim'":        "bd update --claim",
		"nice --adjustment bash -c 'bd reclaim'":           "bd reclaim",
		"busybox sh -c 'bd reclaim'":                       "bd reclaim",
		"busybox env bd reclaim":                           "bd reclaim",
		"busybox env -S 'bd reclaim'":                      "bd reclaim",
		"busybox bash -c 'bd reclaim'":                     "bd reclaim",
		"setsid chrt 10 busybox sh -c 'bd reclaim'":        "bd reclaim",
		// what a runner, function or coproc body prints into a pipe or substitution
		"flock f echo 'bd reclaim' | sh":                "bd reclaim",
		"flock -n f echo 'bd reclaim' | bash":           "bd reclaim",
		"flock -w 5 -- f echo 'bd reclaim' | sh":        "bd reclaim",
		"mise exec -- echo 'bd reclaim' | sh":           "bd reclaim",
		"mise exec node@20 -- printf 'bd reclaim' | sh": "bd reclaim",
		"sh -c \"$(mise exec -- echo bd reclaim)\"":     "bd reclaim",
		"sh -c \"$(flock f echo bd reclaim)\"":          "bd reclaim",
		"coproc N { echo 'bd reclaim' | sh; }":          "bd reclaim",
		"function f { echo 'bd reclaim' | sh; }":        "bd reclaim",
		"function f { echo 'bd reclaim' | sh; }; f":     "bd reclaim",
		"flock f nice echo 'bd reclaim' | sh":           "bd reclaim",
		"flock f flock g echo 'bd reclaim' | sh":        "bd reclaim",
	} {
		h, ok := Check(cmd)
		if !ok || h.Matched != want {
			t.Errorf("Check(%q) = %+v, %v; want %q", cmd, h, ok, want)
		}
	}
	for _, cmd := range []string{
		"script -t -c 'bd list'",
		"script -F pipe f bd list",
		"env -a x echo bd reclaim",
		"env -P /bin echo bd reclaim",
		"sudo --user bob echo bd reclaim",
		"mise --log-level debug exec -- echo bd reclaim",
		"mise exec node@20 echo bd reclaim",
		"mise exec node@20 bd list",
		"mise exec node@20 <<EOF\nbd list\nEOF",
		"mise exec node@20 true <<EOF\nbd reclaim\nEOF",
		"watch -s/tmp/x -n 5 bd list",
		"setsid bd list",
		"chrt 10 bd list",
		"taskset -c 0 bd list",
		"chronic bd list",
		"chronic echo bd reclaim",
		"eatmydata bd list",
		"gtimeout 5 bd list",
		"su -c 'bd list' bob",
		"su -c 'echo bd reclaim'",
		"su bob",
		"runuser -l bob -c 'bd list'",
		"sg staff -c 'bd list'",
		"sg staff ls",
		"runuser -u bob ls",
		"su -- root -c 'bd list'",
		"bwrap --argv0 x ls",
		"sshpass -p x ssh h bd show",
		"find . -execdir bops reap --dry-run=true {} \\;",
		"find . -exec bops gc --dry-run {} \\;",
		"find . -exec echo bd reclaim \\;",
		"find . -okdir bd list \\;",
		"echo 'find . -exec bd reclaim \\;'",
		"watch -n 5 bops reap --dry-run",
		"flock l bops gc --dry-run=true",
		"doas -u bob bd list",
		"doas -u bob echo bd reclaim",
		"unbuffer bd list",
		"parallel echo ::: bd reclaim",
		"parallel -j 2 echo ::: 'bd reclaim'",
		"parallel bd list ::: a",
		"busybox sh -c 'bd list'",
		"busybox echo bd reclaim",
		"flock f echo 'bd list' | sh",
		"flock f echo 'bd reclaim' | cat",
		"mise exec -- echo hi | sh",
		"sh -c \"$(mise exec -- echo bd list)\"",
		"coproc N { echo 'bd list' | sh; }",
		"function f { echo 'bd list' | sh; }",
		"function f { echo 'bd reclaim' | cat; }",
	} {
		if h, ok := Check(cmd); ok {
			t.Errorf("Check(%q) refused (%+v), want allowed", cmd, h)
		}
	}
	for _, cmd := range []string{ // documented limits
		"flock f flock f flock f flock f flock f bd reclaim", // runners nested past maxDepth
		"env -S 'bd\\x20reclaim'",                            // env -S's own escapes
		"sudo -a bsd bd reclaim",                             // a valued option no table lists
		"mise --profile p exec -- bd reclaim",                // a global option no table lists
		"parallel --pipe-unknown x bd reclaim ::: a",         // likewise
		"mise exec node bd reclaim",                          // a tool with no @version before the command
		"flock -c 'echo bd reclaim' f | sh",                  // a runner's -c script's output
	} {
		if h, ok := Check(cmd); ok {
			t.Errorf("documented limit Check(%q) refused (%+v); update the package doc and README", cmd, h)
		}
	}
}

func TestCheckAllowsEverythingElse(t *testing.T) {
	for _, cmd := range []string{
		"",
		"bops claim x",
		"bops claim --resume x",
		"bd update x --status open",
		"bd update x --claim=false",
		"bd ready --json",
		"bd show x --json",
		"bd comments add x 'never bd update --claim'",
		"echo bd update x --claim",
		"echo 'bd reclaim'",
		"echo \"bd update x --claim; bd reclaim\"",
		"git commit -m 'refuse bd reclaim'",
		"bops note x <<'EOF'\nbd update x --claim\nbd reclaim\nEOF",
		"cat <<-END\n\tbd reclaim\n\tEND",
		"command -v bd",
		"# bd reclaim",
		"bd list # bd reclaim",
		"bd update x -- --claim",
		"grep -rn 'bd reclaim' docs",
		"rg reclaim",
		"bd --db reclaim show x",
		"bd reclaim --help",
		"bd update --claim --help",
		"bd ready -h --claim",
		"eval echo bd reclaim",
		// the single-character escapes join a word, so no word is reclaim
		// (echo prints \v as is in bash and a VT in dash: either way one word)
		"echo 'bd reclaim\\v--help' | sh",
		// no --help here, which the guard allows anyway: a decoder that turned
		// one of these into a space would make the line bd reclaim and refuse it
		"echo 'bd reclaim\\v' | sh",
		"printf 'bd reclaim\\v' | sh",
		"printf 'bd reclaim\\a' | sh",
		"printf 'bd reclaim\\b' | sh",
		"printf 'bd reclaim\\e' | sh",
		"printf 'bd reclaim\\f' | sh",
		"printf 'bd reclaim\\r' | sh",
	} {
		if h, ok := Check(cmd); ok {
			t.Errorf("Check(%q) refused (%+v), want allowed", cmd, h)
		}
	}
}

// Two heredocs on one line: both bodies are skipped, and a claim after them
// is still seen.
func TestCheckTwoHeredocs(t *testing.T) {
	cmd := "cat <<A <<B\nbd reclaim\nA\nbd reclaim\nB\nbd update x --claim"
	h, ok := Check(cmd)
	if !ok || h.Matched != "bd update --claim" {
		t.Fatalf("Check = %+v, %v", h, ok)
	}
	if _, ok := Check("cat <<A <<B\nbd reclaim\nA\nbd reclaim\nB\necho done"); ok {
		t.Fatal("a claim inside a heredoc body was refused")
	}
}

// A heredoc or here-string on the stdin of a shell with no -c is the
// script that shell runs; a script file operand (without -s) makes it data.
func TestCheckReadsScriptsOnAShellsStdin(t *testing.T) {
	for cmd, want := range map[string]string{
		"bash <<EOF\nbd reclaim\nEOF":                             "bd reclaim",
		"bash <<'EOF'\nbd reclaim\nEOF":                           "bd reclaim",
		"sh -s <<EOF\nbd reclaim\nEOF":                            "bd reclaim",
		"sh -s -- a b <<EOF\nbd update x --claim\nEOF":            "bd update --claim",
		"bash -s arg <<EOF\nbd reclaim\nEOF":                      "bd reclaim",
		"bash -x - <<EOF\nbd reclaim\nEOF":                        "bd reclaim",
		"zsh <<-EOF\n\tbd ready --claim\n\tEOF":                   "bd ready --claim",
		"bash 2>/dev/null <<EOF\nbd reclaim\nEOF":                 "bd reclaim",
		"bash -o pipefail <<EOF\nbd reclaim\nEOF":                 "bd reclaim",
		"/bin/bash --norc <<EOF\nset -e\ncd x && bd reclaim\nEOF": "bd reclaim",
		"env FOO=1 bash <<EOF\nbd reclaim\nEOF":                   "bd reclaim",
		"sudo -u me sh <<EOF\nbd reclaim\nEOF":                    "bd reclaim",
		"0<<EOF bash\nbd reclaim\nEOF":                            "bd reclaim",
		"bash <<A; echo done\nbd reclaim\nA":                      "bd reclaim",
		"bash <<A | tee log\nbd reclaim\nA":                       "bd reclaim",
		"cat <<EOF | sh\nbd reclaim\nEOF":                         "bd reclaim",
		"cat - <<EOF |& bash -s\nbd reclaim\nEOF":                 "bd reclaim",
		"bash <<<'bd reclaim'":                                    "bd reclaim",
		"bash <<< \"bd update x --claim\"":                        "bd update --claim",
		"bash <<OUT\nbash <<IN\nbd reclaim\nIN\nOUT":              "bd reclaim",
		"cat <<A <<B | sh\necho hi\nA\nbd reclaim\nB":             "bd reclaim",
		// an unquoted body is expanded first, whatever reads it
		"cat <<EOF\nid: $(bd reclaim)\nEOF":         "bd reclaim",
		"cat > f <<EOF\n`bd update x --claim`\nEOF": "bd update --claim",
	} {
		h, ok := Check(cmd)
		if !ok || h.Matched != want {
			t.Errorf("Check(%q) = %+v, %v; want %q", cmd, h, ok, want)
		}
	}
	for _, cmd := range []string{
		"bash -c 'cat' <<EOF\nbd reclaim\nEOF",
		"bash script.sh <<EOF\nbd reclaim\nEOF",
		"bash -- script.sh <<EOF\nbd reclaim\nEOF",
		"bash --rcfile rc script.sh <<EOF\nbd reclaim\nEOF",
		"bash 3<<EOF\nbd reclaim\nEOF",
		"bash 3<<<'bd reclaim'",
		"cat <<EOF\nbd reclaim\nEOF",
		"cat <<'EOF'\n$(bd reclaim)\nEOF",
		"cat <<EOF\n\\$(bd reclaim)\nEOF",
		"cat f <<EOF | sh\nbd reclaim\nEOF",
		"cat <<EOF || sh\nbd reclaim\nEOF",
		"grep x <<EOF | sh\nbd reclaim\nEOF",
		"xargs bash <<EOF\nbd reclaim\nEOF",
		"bash <<EOF\necho bd reclaim\nEOF",
		"bash <<EOF\nbd reclaim --help\nEOF",
		"tee f <<EOF\nbd reclaim\nEOF\nbash f2",
		"git commit -F - <<EOF\nrefuse bd reclaim\nEOF",
		"bash <<<'echo bd reclaim'",
	} {
		if h, ok := Check(cmd); ok {
			t.Errorf("Check(%q) refused (%+v), want allowed", cmd, h)
		}
	}
}

// Nested shells on stdin stop at maxDepth, like sh -c.
func TestCheckStdinDepthIsBounded(t *testing.T) {
	nest := func(n int) string {
		cmd := "bd reclaim"
		for i := range n {
			d := fmt.Sprintf("E%d", i)
			cmd = "bash <<'" + d + "'\n" + cmd + "\n" + d
		}
		return cmd
	}
	if _, ok := Check(nest(maxDepth)); !ok {
		t.Fatal("a script nested maxDepth deep was not read")
	}
	if _, ok := Check(nest(maxDepth + 1)); ok {
		t.Fatal("a script nested past maxDepth was read")
	}
}

// Nested shell heredocs in unquoted bodies must not take super-linear time:
// the guard runs before every shell call (review finding).
func TestCheckNestedHeredocsStayFast(t *testing.T) {
	for name, cmd := range map[string]string{
		"bash heredocs in substitutions": strings.Repeat("$(bash <<E\n", 200),
		"substitution after delimiter":   strings.Repeat("bash <<E$(\n", 200),
		"wide body":                      nestedBodies(20, strings.Repeat("x ", 50000)),
		"one word of $'' quotes":         "bops claim " + strings.Repeat("x$''", 250000),
		"chained watch":                  strings.Repeat("watch ", 1<<16/6) + "bd list",
		"chained watch -x":               strings.Repeat("watch -x ", 1<<16/9) + "bd list",
		"chained env -S":                 strings.Repeat("env -S x ", 1<<16/9) + "bd list",
		"chained find -exec":             strings.Repeat("find -exec ", 1<<16/11) + "bd list",
	} {
		start := time.Now()
		Check(cmd)
		if el := time.Since(start); el > speedLimit(2*time.Second) {
			t.Errorf("%s: Check took %v", name, el)
		}
	}
}

// speedHeadroom is how many times over its nominal budget a speed test may
// run before it fails. The nominal figures were set on an idle laptop; a
// shared CI runner can run the same Check 1.5 to 2 times slower (one run
// failed a 1s case at 1.01s). The blow-ups these tests guard against are
// super-linear and cost many seconds to minutes, so a 4x allowance still
// catches them. Measured (bops-91rm): the slowest of these cases runs in
// about 0.2s here, so every budget is met with room. Forced probe, a
// quadratic loop added to Check on a copy, cases failing under the old and
// the new budgets: mild (len/64) 1 and 0, middle (len/32) 3 and 1, strong
// (len/16) 4 and 3. So a mild slowdown now passes; a real blow-up does not.
const speedHeadroom = 4

// speedLimit returns the wall-clock a speed test allows for a nominal budget.
func speedLimit(nominal time.Duration) time.Duration {
	return speedHeadroom * nominal
}

func nestedBodies(levels int, s string) string {
	for k := levels; k >= 1; k-- {
		d := fmt.Sprintf("D%d", k)
		s = "$(bash <<" + d + "\n" + s + "\n" + d + "\n)"
	}
	return s
}

// The cat-to-shell handoff follows the pipe, not the order commands were
// read in; a here-string counts as stdin wherever it sits; and a cat whose
// output goes to a file hands the next stage nothing (review findings).
func TestCheckPipeHandoff(t *testing.T) {
	for cmd, want := range map[string]string{
		"cat <<EOF | sh -s -- \"$(pwd)\"\nbd reclaim\nEOF": "bd reclaim",
		"cat <<EOF |\nbd reclaim\nEOF\nsh":                 "bd reclaim",
		"cat <<<'bd reclaim' | sh":                         "bd reclaim",
		"<<<'bd reclaim' bash":                             "bd reclaim",
		"LC_ALL=C cat <<EOF | sh\nbd reclaim\nEOF":         "bd reclaim",
		"x=\"$(cat <<EOF\nhi\nEOF)\"; bd reclaim":          "bd reclaim",
	} {
		h, ok := Check(cmd)
		if !ok || h.Matched != want {
			t.Errorf("Check(%q) = %+v, %v; want %q", cmd, h, ok, want)
		}
	}
	for _, cmd := range []string{
		"cat <<'EOF' | grep \"$(sh)\"\nbd reclaim\nEOF",
		"cat <<EOF | tee x \"$(sh)\"\nbd reclaim\nEOF",
		"cat >f.sh <<EOF | sh\nbd reclaim\nEOF",
		"cat > f.sh <<EOF | sh\nbd reclaim\nEOF",
		"bash -n <<EOF\nbd reclaim\nEOF",
		"bash --help <<EOF\nbd reclaim\nEOF",
		"bash --version <<EOF\nbd reclaim\nEOF",
		// malformed input allows without panicking
		"bash <<", "bash <<<", "bash 0<<<", "cat <<EOF\n`", "cat <<EOF\n$(",
		"cat <<EOF\n$((1+2))\nEOF",
	} {
		if h, ok := Check(cmd); ok {
			t.Errorf("Check(%q) refused (%+v), want allowed", cmd, h)
		}
	}
}

// Second review pass: option clusters that take a value, -c options after
// -c, sudo's shell, the last fd-0 redirect winning, quoted delimiters with
// spaces, and a cut-off command when the work budget runs out.
func TestCheckShellOptionsAndRedirects(t *testing.T) {
	for cmd, want := range map[string]string{
		"bash -euo pipefail <<EOF\nbd reclaim\nEOF":      "bd reclaim",
		"bash -euxo pipefail <<EOF\nbd reclaim\nEOF":     "bd reclaim",
		"bash -euo pipefail -c 'bd reclaim'":             "bd reclaim",
		"bash -c -e 'bd reclaim'":                        "bd reclaim",
		"sudo -s <<EOF\nbd reclaim\nEOF":                 "bd reclaim",
		"sudo -i <<EOF\nbd reclaim\nEOF":                 "bd reclaim",
		"sh <<<'true' <<EOF\nbd reclaim\nEOF":            "bd reclaim",
		"cat <<'E F'\nhello\nE F\nbd reclaim":            "bd reclaim",
		"cat <<\"E F\"\nhello\nE F\nbd update x --claim": "bd update --claim",
	} {
		h, ok := Check(cmd)
		if !ok || h.Matched != want {
			t.Errorf("Check(%q) = %+v, %v; want %q", cmd, h, ok, want)
		}
	}
	for _, cmd := range []string{
		"sh <<EOF <<<'true'\nbd reclaim\nEOF",
		"cat -n <<EOF | sh\nbd reclaim\nEOF",
		"cat -A <<EOF | sh\nbd reclaim\nEOF",
		"sudo -s true <<EOF\nbd reclaim\nEOF",
		"(cat <<EOF\nx\nEOF)\nbd show x",
		"( cat <<EOF\nEOF)\nbd reclaim\nEOF\n)",
	} {
		if h, ok := Check(cmd); ok {
			t.Errorf("Check(%q) refused (%+v), want allowed", cmd, h)
		}
	}
}

// A command cut off where the work budget runs out is not read: the cut
// could drop the --help that makes it harmless.
func TestCheckBudgetExhaustionAllows(t *testing.T) {
	const cmd = "bd reclaim --help"
	for n := 0; n <= len(cmd); n++ {
		b := &budget{left: n}
		for _, c := range simpleCommands([]rune(cmd), b) {
			if h, ok := checkWords(c.words, c.redir, c.stdin, nil, 0, b); ok {
				t.Errorf("budget %d: cut-off %q refused (%+v)", n, c.words, h)
			}
		}
	}
}

// Third review pass: a here-string glued to the program word, cat --, a
// later file redirect replacing the heredoc, sudo -s with only redirects
// after it, sudo options that take a value, an empty quoted delimiter, and
// a budget cut inside a substitution.
func TestCheckThirdPass(t *testing.T) {
	for cmd, want := range map[string]string{
		"sh<<<'bd reclaim'":                          "bd reclaim",
		"cat<<<'bd reclaim'|sh":                      "bd reclaim",
		"cat -- <<EOF | sh\nbd reclaim\nEOF":         "bd reclaim",
		"sudo -s 2>/dev/null <<EOF\nbd reclaim\nEOF": "bd reclaim",
		"sudo -s <<<'bd reclaim'":                    "bd reclaim",
		"sudo -T 5 -s <<EOF\nbd reclaim\nEOF":        "bd reclaim",
		"sudo -r role -s <<EOF\nbd reclaim\nEOF":     "bd reclaim",
		"sh </dev/null <<EOF\nbd reclaim\nEOF":       "bd reclaim",
		"cat <<'' > f\nx\n\nbd reclaim":              "bd reclaim",
	} {
		h, ok := Check(cmd)
		if !ok || h.Matched != want {
			t.Errorf("Check(%q) = %+v, %v; want %q", cmd, h, ok, want)
		}
	}
	for _, cmd := range []string{
		"sh <<'EOF' </dev/null\nbd reclaim\nEOF",
		"sh <<'EOF' 0<in\nbd reclaim\nEOF",
		"cat <<'' > f\nbd reclaim\n\necho done",
		"cat -- f <<EOF | sh\nbd reclaim\nEOF",
	} {
		if h, ok := Check(cmd); ok {
			t.Errorf("Check(%q) refused (%+v), want allowed", cmd, h)
		}
	}
	// A cut inside a substitution drops the enclosing command too.
	for _, cmd := range []string{
		"bd reclaim \"$(echo " + strings.Repeat("x", 100) + ")\" --help",
		"bd reclaim \"`echo " + strings.Repeat("x", 100) + "`\" --help",
	} {
		for n := 0; n <= len(cmd); n++ {
			b := &budget{left: n, total: minWork}
			for _, c := range simpleCommands([]rune(cmd), b) {
				if h, ok := checkWords(c.words, c.redir, c.stdin, nil, 0, b); ok {
					t.Errorf("budget %d: cut-off %q refused (%+v)", n, c.words, h)
				}
			}
		}
	}
}

// A real run of bops reap or gc is a person's (PROCESS §12): each spelling
// the flag package reads as false, and `--dry-run false`, which it reads as
// a preview with a stray operand (a usage error) but is a real run in
// intent, is refused, through the shell syntax the guard reads. A preview,
// a help call and other bops commands are not.
func TestCheckRefusesRealReapAndGC(t *testing.T) {
	for cmd, want := range map[string]string{
		"bops reap --dry-run=false":                        "bops reap --dry-run=false",
		"bops reap --dry-run false":                        "bops reap --dry-run=false",
		"bops reap --dry-run=0":                            "bops reap --dry-run=false",
		"bops reap --dry-run=f":                            "bops reap --dry-run=false",
		"bops reap --dry-run=F --json":                     "bops reap --dry-run=false",
		"bops reap --dry-run=FALSE":                        "bops reap --dry-run=false",
		"bops reap --dry-run 0":                            "bops reap --dry-run=false",
		"bops reap -dry-run=false":                         "bops reap --dry-run=false",
		"bops reap --dry-run=no":                           "bops reap --dry-run=false", // a usage error, but not a preview
		"bops reap --dry-run=$DRY":                         "bops reap --dry-run=false", // may be a preview at run time: refused, fail-closed
		"bops gc --dry-run=\"$DRY\"":                       "bops gc --dry-run=false",
		"bops reap $'--dry-run=false'":                     "bops reap --dry-run=false",
		"bops reap -- x --dry-run=false":                   "bops reap --dry-run=false", // -- makes only x an operand (a usage error): refused
		"bops gc -- x --dry-run=false":                     "bops gc --dry-run=false",
		"bops reap --ref-sha --dry-run=false":              "bops reap --dry-run=false", // reap has no --ref-sha: a parse error, not a preview
		"bops reap --older-than 3h --dry-run=false":        "bops reap --dry-run=false",
		"bops reap --only b-1@01ABC,b-2 --dry-run=false":   "bops reap --dry-run=false",
		"bops reap --dry-run --dry-run=false":              "bops reap --dry-run=false",
		"bops gc --dry-run=false":                          "bops gc --dry-run=false",
		"bops gc --dry-run false --only b-1":               "bops gc --dry-run=false",
		"bops gc --dry-run=0":                              "bops gc --dry-run=false",
		"bops gc --dry-run=f":                              "bops gc --dry-run=false",
		"bops gc --ref-sha=abc --dry-run=false":            "bops gc --dry-run=false",
		"/usr/local/bin/bops gc --dry-run=false":           "bops gc --dry-run=false",
		"cd /repo && bops reap --dry-run=false --only b-1": "bops reap --dry-run=false",
		"BOPS_RUN=x timeout 30 bops gc --dry-run=false":    "bops gc --dry-run=false",
		"bash -c 'bops reap --dry-run=false'":              "bops reap --dry-run=false",
		"sh -euo pipefail -c \"bops gc --dry-run false\"":  "bops gc --dry-run=false",
		"eval bops gc --dry-run=0":                         "bops gc --dry-run=false",
		"bash <<'EOF'\nset -e\nbops reap --dry-run=f\nEOF": "bops reap --dry-run=false",
		"cat <<EOF | sh\nbops gc --dry-run=false\nEOF":     "bops gc --dry-run=false",
		"bash <<< 'bops gc --dry-run=false'":               "bops gc --dry-run=false",
		"echo $(bops reap --dry-run=false)":                "bops reap --dry-run=false",
		"cat <<EOF\n$(bops gc --dry-run=false)\nEOF":       "bops gc --dry-run=false",
	} {
		h, ok := Check(cmd)
		if !ok || h.Matched != want {
			t.Errorf("Check(%q) = %+v, %v; want %q", cmd, h, ok, want)
			continue
		}
		if !strings.Contains(h.Why, "PROCESS §12") || !strings.Contains(h.Use, "a person") {
			t.Errorf("Check(%q) = %+v: want the person-runs-it rule", cmd, h)
		}
	}
	for _, cmd := range []string{
		"bops reap",
		"bops reap --dry-run",
		"bops reap --dry-run=true",
		"bops reap --dry-run=1",
		"bops reap --dry-run=T",
		"bops reap --dry-run true",
		"bops reap --dry-run \"$DRY\"", // a preview and an operand: a usage error
		"bops reap --only b-1@01ABC",
		"bops reap --dry-run=false --dry-run",    // the last one wins
		"bops reap --dry-run=0 --dry-run=true",   // the last one wins
		"bops reap --only --dry-run=false",       // --only's value
		"bops reap --older-than --dry-run=false", // --older-than's value
		"bops gc --forge --dry-run=false",
		"bops gc --ref-sha --dry-run=false",
		"bops gc",
		"bops gc --dry-run=t --only b-1",
		"bops reap --dry-run=false --help",
		"bops gc -h --dry-run=false",
		"bops reap -- --dry-run=false",
		"bops sweep --dry-run=false",
		"bops stale --dry-run=false",
		"bops claim reap --dry-run=false",
		"bops",
		"echo bops reap --dry-run=false",
		"bops note b-1 <<'EOF'\nbops reap --dry-run=false --only b-1\nEOF",
		"git commit -m 'refuse bops gc --dry-run=false'",
		"bd comments add b-1 \"run: bops reap --dry-run=false --only b-1\"",
		"# bops gc --dry-run=false",
		"grep -rn 'bops reap --dry-run=false' docs",
	} {
		if h, ok := Check(cmd); ok {
			t.Errorf("Check(%q) refused (%+v), want allowed", cmd, h)
		}
	}
}

// No refusal hands an agent a takeover of its own: claim --force, or a real
// reap or gc, is a person's (PROCESS §12). A person-only argument's hint
// names it only as what a person runs.
func TestCheckHintsSteerNoTakeover(t *testing.T) {
	hits := []Hit{updateClaim, readyClaim, reclaim}
	for name, c := range bopsCommands() {
		if c.realRun != nil {
			hits = append(hits, *c.realRun)
		}
		for _, an := range c.personOnly {
			hits = append(hits, personOnlyHit(name, an, c.idArg))
		}
	}
	if len(hits) < 6 { // reap, gc and claim --force
		t.Fatalf("%d hits, want the manifest's reap, gc and claim --force too", len(hits))
	}
	for _, h := range hits {
		if strings.Contains(h.Use, "--force") && !strings.Contains(h.Use, "a person") {
			t.Errorf("%s: Use %q names claim --force for the agent", h.Matched, h.Use)
		}
		if strings.Contains(h.Use, "--dry-run=false") && !strings.Contains(h.Use, "hand a person") {
			t.Errorf("%s: Use %q names a real run for the agent", h.Matched, h.Use)
		}
		if h.Why == "" || h.Use == "" {
			t.Errorf("%+v: empty reason or hint", h)
		}
	}
}

// An argument the manifest marks agents "none" (claim --force) is a
// person's (PROCESS §12): every spelling that sets it is refused, with the
// person-runs-it reason, and one that leaves it false is allowed, as is
// claim --resume (bops itself refuses resuming another actor's landing).
func TestCheckRefusesPersonOnlyArgs(t *testing.T) {
	for _, cmd := range []string{
		"bops claim b-1 --force",
		"bops claim --force b-1",
		"bops claim b-1 --force=true",
		"bops claim b-1 -force",
		"bops claim b-1 -force=true",
		"bops claim b-1 --force=1",
		"bops claim b-1 --force=T",
		"bops claim b-1 --force=TRUE",
		"bops claim b-1 --force=$F",            // may be false at run time: refused, fail-closed
		"bops claim b-1 --force=yes",           // a usage error, but not an unforced claim
		"bops claim b-1 --force false",         // the flag package reads --force=true and an operand
		"bops claim --force false",             // a forced claim of the bead \"false\"
		"bops claim b-1 --force=false --force", // the last one wins
		"bops claim b-1 --json --force",
		"bops claim -- b-1 --force", // claim reads flags after an operand, -- included
		"/usr/local/bin/bops claim b-1 --force",
		"cd /repo && bops claim b-1 --force",
		"bash -c 'bops claim b-1 --force'",
		"eval bops claim b-1 --force",
		"bash <<'EOF'\nbops claim b-1 --force\nEOF",
		"echo $(bops claim b-1 --force)",
		"go run ./cmd/bops claim b-1 --force",
		"stdbuf -o0 bops claim b-1 --force",
		// ANSI-C and locale quoting, decoded as the shell does
		"bops claim b-1 $'--force'",
		"bops claim b-1 $\"--force\"",
		"bops claim b-1 --force$''",
		"bops claim b-1 $'-'-force",
		"bops $'claim' b-1 --force",
		"bops claim b-1 $'\\x2d-force'",
		"bops claim b-1 $'\\055-force'",
		"bops claim b-1 $'\\u002d-force'",
		"bops claim b-1 $'\\U0000002d-force'",
		"bops claim b-1 $'\\55-force'",
		"bops claim b-1 $'\\455-force'", // bash keeps one byte of an octal escape: \455 is -
		"bops claim b-1 $'--force",      // never closes: read to the end
		"bops claim b-1 $'--force\\0'",  // a NUL ends the argument
		"bops claim b-1 $'--force\\x00junk'",
		"bops claim b-1 $'--force\\u0000'",
		"bops claim b-1 $'--force\\c@'",
	} {
		h, ok := Check(cmd)
		if !ok || h.Matched != "bops claim --force" {
			t.Errorf("Check(%q) = %+v, %v; want bops claim --force", cmd, h, ok)
			continue
		}
		if !strings.Contains(h.Why, "is a person's to run, not an agent's") || !strings.Contains(h.Why, "PROCESS §12") || h.Use != "tell a person; they run bops claim <id> --force" {
			t.Errorf("Check(%q) = %+v: want the person-runs-it rule", cmd, h)
		}
	}
	for _, cmd := range []string{
		"bops claim b-1",
		"bops claim b-1 --force=false",
		"bops claim b-1 -force=false",
		"bops claim b-1 --force=0",
		"bops claim b-1 --force=f",
		"bops claim b-1 --force=F",
		"bops claim b-1 --force=FALSE",
		"bops claim b-1 --force --force=false", // the last one wins
		"bops claim b-1 --resume",
		"bops claim b-1 --resume=true",
		"bops claim --next",
		"bops claim b-1 --force --help",
		"bops claim -h --force b-1",
		"bops claim -- --force", // a claim of the bead \"--force\"
		"bops claim b-1 --forced",
		"bops claim b-1 $'--force=false'",
		"bops claim b-1 \\$'--force'", // an escaped $: the word is $--force
		"bops claim b-1 \\$\"--force\"",
		"bops claim b-1 $'\\q--force'", // not an escape: \q--force
		"bops claim b-1 $'\\cM--force'",
		"bops claim b-1 $'--force\\x3dfalse'",
		"echo $'bops claim b-1 --force'",
		"bops release b-1 --force",
		"bops note b-1 --force",
		"echo bops claim b-1 --force",
		"git commit -m 'refuse bops claim --force'",
		"bops note b-1 <<'EOF'\nNEXT: a person runs bops claim b-1 --force\nEOF",
	} {
		if h, ok := Check(cmd); ok {
			t.Errorf("Check(%q) refused (%+v), want allowed", cmd, h)
		}
	}
}

// InspectPersonOnly finds a person-only argument wherever it is on the line,
// past a raw claim or a real reap or gc, through the shell forms the guard
// reads, and finds nothing else.
func TestInspectPersonOnly(t *testing.T) {
	m, err := manifest.Parse(bops.ManifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []string{
		"bops claim b-1 --force",
		"bd update b-1 --claim; bops claim b-1 --force",
		"bd reclaim && bops claim b-1 --force",
		"bops reap --dry-run=false; bops gc --dry-run=false | bops claim b-1 --force",
		"bd ready --claim; sh -c 'bops claim b-1 --force'",
		"bd update b-1 --claim; eval 'bops claim b-1 --force'",
		"bd update b-1 --claim; go run ./cmd/bops claim b-1 --force",
		"bd update b-1 --claim; env bops claim b-1 --force",
		"bd update b-1 --claim; echo x | xargs bops claim b-1 --force",
		"bd update b-1 --claim; flock l bops claim b-1 --force",
		"bd update b-1 --claim; sh <<EOF\nbops claim b-1 --force\nEOF",
	} {
		if r := InspectPersonOnly(m, cmd); !r.Found || r.Hit.Arg != "force" {
			t.Errorf("InspectPersonOnly(%q) = %+v, want the claim --force hit", cmd, r)
		}
	}
	for _, cmd := range []string{
		"bd update b-1 --claim",
		"bd reclaim",
		"bops reap --dry-run=false",
		"bops gc --dry-run=false; bd ready --claim",
		"bops claim b-1 --force=false",
		"bops claim b-1 --resume",
		"bops claim b-1",
	} {
		if r := InspectPersonOnly(m, cmd); r.Found && r.Hit.Arg != "" {
			t.Errorf("InspectPersonOnly(%q) = %+v, want no person-only hit", cmd, r)
		}
	}
	// The marker for its commands never reaches the normal path: bd stays a hit.
	if h, ok := Check("bd update b-1 --claim"); !ok || h.Matched != "bd update --claim" {
		t.Errorf("Check after InspectPersonOnly = %+v, %v", h, ok)
	}
}

// The person-only arguments and the preview-only commands are read from
// the manifest, so one marked later is refused with no change to the guard.
func TestCheckReadsTheManifest(t *testing.T) {
	m, err := manifest.Parse(bops.ManifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	rel, ok := m.Lookup("release")
	if !ok {
		t.Fatal("no release command")
	}
	rel.Args["wipe"] = manifest.Arg{Type: "bool", Default: false, Agents: "none"}
	stale, ok := m.Lookup("stale")
	if !ok {
		t.Fatal("no stale command")
	}
	stale.Agents = "preview"
	stale.Args["dry-run"] = manifest.Arg{Type: "bool", Default: true}
	old := bopsCommands
	bopsCommands = sync.OnceValue(func() map[string]bopsCmd { return commandsOf(m) })
	t.Cleanup(func() { bopsCommands = old })

	if h, ok := Check("bops release b-1 --wipe=true"); !ok || h.Matched != "bops release --wipe" || h.Use != "tell a person; they run bops release <id> --wipe" {
		t.Errorf("release --wipe = %+v, %v; want refused as a person's", h, ok)
	}
	if h, ok := Check("bops stale --dry-run=false"); !ok || h.Matched != "bops stale --dry-run=false" || h.Preview != "stale" {
		t.Errorf("stale --dry-run=false = %+v, %v; want refused as a real run", h, ok)
	}
	if h, ok := Check("bops sweep --dry-run=false"); ok {
		t.Errorf("sweep --dry-run=false = %+v; want allowed (its real run may be a scheduled job's)", h)
	}
	if h, ok := Check("bops stale --older-than --dry-run=false"); ok { // --older-than's value, from the manifest
		t.Errorf("stale --older-than --dry-run=false = %+v; want allowed", h)
	}
}

// bops run from source (this repository's own agents do) or through stdbuf
// is read as bops (review findings).
func TestCheckReadsGoRunAndStdbuf(t *testing.T) {
	for _, cmd := range []string{
		"go run ./cmd/bops reap --dry-run=false",
		"cd bops && go run ./cmd/bops gc --dry-run false",
		"go run -tags netgo -ldflags '-s -w' ./bops/cmd/bops reap --dry-run=0",
		"go run --race github.com/extremenelson/beads-ops/bops/cmd/bops@latest gc --dry-run=f",
		"stdbuf -o0 bops reap --dry-run=false",
		"stdbuf -o 0 bops gc --dry-run=false",
		"stdbuf --output L bops gc --dry-run=false",
		"go -C bops run ./cmd/bops reap --dry-run=false",
		"go -C=bops run ./cmd/bops gc --dry-run=0",
		"cd bops/cmd/bops && go run . reap --dry-run=false",
		"go run ./cmd/bops/main.go gc --dry-run=false",
		"go --C bops run ./cmd/bops reap --dry-run=false",
		"go --C=bops run ./cmd/bops reap --dry-run=false",
		// a truncated command before a real run must not stop the guard
		"go -C; bops reap --dry-run=false",
		"sudo -s -p; bops gc --dry-run=false",
		"sudo -i -u\nbd reclaim",
	} {
		if _, ok := Check(cmd); !ok {
			t.Errorf("Check(%q) allowed, want refused", cmd)
		}
	}
	for _, cmd := range []string{
		"go run ./cmd/bops reap",
		"go run ./cmd/bops gc --dry-run=true",
		"go run ./cmd/other reap --dry-run=false",
		"go run ./cmd/bops version",
		"go test ./cmd/bops -run Reap --dry-run=false",
		"go run main.go bops reap --dry-run=false",
		"go run -tags bops ./cmd/x reap --dry-run=false",
		"go -C bops test ./cmd/bops reap --dry-run=false",
		"go run . version",
		"go run -n ./cmd/bops reap --dry-run=false", // prints, runs nothing
		"go", "go -C", "go -C bops", "go --C", "go run", "go run -tags", "go -C=x",
	} {
		if h, ok := Check(cmd); ok {
			t.Errorf("Check(%q) refused (%+v), want allowed", cmd, h)
		}
	}
}

// Check never panics, and reports no guard bug: a panic is recovered, but it
// skips the command it came in. The seeds are the truncated commands that
// once panicked.
func FuzzCheck(f *testing.F) {
	for _, s := range []string{"go -C", "go -C; bd reclaim", "sudo -s -p", "sudo -i -u; bops reap --dry-run=false", "stdbuf -o", "bops reap --only", "go run -tags", "bash -c", "env -u", "timeout"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, cmd string) {
		if r := Inspect(cmd); len(r.Bugs) != 0 {
			t.Errorf("Inspect(%q): guard bugs %+v", cmd, r.Bugs)
		}
	})
}

// panicOn makes the guard panic at the point at on each simple command
// (or, at StepSplit, each text) that is boom or starts with "boom ", until
// the test ends.
func panicOn(t *testing.T, at string) {
	t.Helper()
	testHook = func(where, text string) {
		if where == at && (text == "boom" || strings.HasPrefix(text, "boom ") || strings.HasPrefix(text, "boom;")) {
			panic("injected panic")
		}
	}
	t.Cleanup(func() { testHook = nil })
}

// A panic on one simple command counts as no hit for that command only:
// the commands after it, nested ones included, are still read, and the bug
// is reported.
func TestInspectRecoversPerCommand(t *testing.T) {
	panicOn(t, StepWords)
	for cmd, want := range map[string]string{
		"boom; bd reclaim":                         "bd reclaim",
		"boom x && bd update b-1 --claim":          "bd update --claim",
		"boom | bd ready --claim":                  "bd ready --claim",
		"(boom) || bops reap --dry-run=false":      "bops reap --dry-run=false",
		"bash -c 'boom; bd reclaim'":               "bd reclaim",
		"echo \"$(boom)\"; bd reclaim":             "bd reclaim",
		"bash <<'EOF'\nboom\nbd reclaim\nEOF":      "bd reclaim",
		"boom\nbops gc --dry-run=false --only b-1": "bops gc --dry-run=false",
	} {
		r := Inspect(cmd)
		if !r.Found || r.Hit.Matched != want {
			t.Errorf("Inspect(%q) = %+v, want a hit on %q", cmd, r, want)
		}
		if len(r.Bugs) != 1 || r.Bugs[0].Step != StepWords || !strings.HasPrefix(r.Bugs[0].Command, "boom") || r.Bugs[0].Panic != "injected panic" {
			t.Errorf("Inspect(%q) bugs = %+v, want the one boom command", cmd, r.Bugs)
		}
	}
	for _, cmd := range []string{"boom", "bd show b-1; boom bd reclaim", "boom; boom"} {
		r := Inspect(cmd)
		if r.Found || len(r.Bugs) == 0 {
			t.Errorf("Inspect(%q) = %+v, want no hit and the bug", cmd, r)
		}
	}
	if r := Inspect(strings.Repeat("boom; ", 3*maxBugs) + "bd reclaim"); !r.Found || len(r.Bugs) != maxBugs {
		t.Errorf("many panics: found %v, %d bugs; want the claim and %d bugs", r.Found, len(r.Bugs), maxBugs)
	}
	if h, ok := Check("boom; bd reclaim"); !ok || h != reclaim {
		t.Errorf("Check after a panic = %+v, %v; want bd reclaim", h, ok)
	}
}

// A panic splitting text into simple commands counts as no hit for that
// text: the whole line at the top, only the string of a sh -c below it.
func TestInspectRecoversASplit(t *testing.T) {
	panicOn(t, StepSplit)
	r := Inspect("boom; bd reclaim")
	if r.Found || len(r.Bugs) != 1 || r.Bugs[0].Step != StepSplit || r.Bugs[0].Command != "boom; bd reclaim" {
		t.Errorf("top-level split panic: %+v", r)
	}
	r = Inspect("sh -c 'boom'; bd reclaim")
	if !r.Found || r.Hit != reclaim || len(r.Bugs) != 1 || r.Bugs[0].Step != StepSplit || r.Bugs[0].Command != "boom" {
		t.Errorf("nested split panic: %+v", r)
	}
	long := "boom " + strings.Repeat("x", 2*bugQuote)
	if r := Inspect(long); len(r.Bugs) != 1 || len([]rune(r.Bugs[0].Command)) != bugQuote+3 {
		t.Errorf("a long command is not cut in the bug: %+v", r.Bugs)
	}
	testHook = func(string, string) { panic(strings.Repeat("p", 2*bugQuote)) }
	if r := Inspect("bd show"); len(r.Bugs) != 1 || len([]rune(r.Bugs[0].Panic)) != bugQuote+3 {
		t.Errorf("a long panic is not cut in the bug: %+v", r.Bugs)
	}
}

// Settling stdin is a step of its own: a panic reading a plain cat's words
// still hands its heredoc to the shell it pipes into, and a panic settling
// a command's stdin still reads its words.
func TestInspectRecoversThePipeStep(t *testing.T) {
	panicOn(t, StepWords)
	testHook = func(where, text string) {
		if where == StepWords && strings.HasPrefix(text, "cat") {
			panic("injected panic")
		}
	}
	if r := Inspect("cat <<'EOF' | sh\nbd reclaim\nEOF"); !r.Found || r.Hit != reclaim || len(r.Bugs) != 1 {
		t.Errorf("panic reading cat: %+v", r)
	}
	// the pipe step panics on the very command that holds the hit
	testHook = func(where, text string) {
		if where == StepPipe && text == "bd reclaim" {
			panic("injected panic")
		}
	}
	if r := Inspect("bd reclaim"); !r.Found || r.Hit != reclaim || len(r.Bugs) != 1 || r.Bugs[0].Step != StepPipe {
		t.Errorf("panic settling stdin: %+v", r)
	}
}
