package guard

import (
	"os/exec"
	"strings"
	"testing"
)

// bashSplice is what bash 5.3 makes of the command substitution $(cmd): its
// output with NUL bytes dropped and trailing newlines trimmed.
func bashSplice(t *testing.T, bash, cmd string) string {
	t.Helper()
	out, err := exec.Command(bash, "-c", `printf '%s' "$(`+cmd+`)"`).Output()
	if err != nil {
		t.Fatalf("bash -c %q: %v", cmd, err)
	}
	return string(out)
}

// The splice of printf's and echo's output is what bash 5.3 splices: NUL
// bytes (from \0, \x00, \u0000, \U00000000, a %b of them, %c of an empty
// argument) are dropped, and %.0d and the other integer conversions print
// no digits for a zero.
func TestSpliceOfPrintfAndEchoMatchesBash(t *testing.T) {
	bash := bash53(t)
	if bash == "" {
		t.Skip("no bash 5.3 on the PATH")
	}
	for _, cmd := range []string{
		`printf 'a\0b'`,
		`printf 'a\x00b'`,
		`printf 'a\000b'`,
		`printf 'a\u0000b'`,
		`printf 'a\U00000000b'`,
		`printf '%b' 'a\u0000b'`,
		`printf '%b' 'a\0000b'`,
		`printf '%b' 'a\x00b'`,
		`printf 'a%cb' ''`,
		`echo -e 'a\0b'`,
		`echo -e 'a\x00b'`,
		`echo -e 'a\u0000b'`,
		`echo -e 'a\0b' x`,
		`printf 'a%.0db' 0`,
		`printf 'a%.0db' 5`,
		`printf 'a%.0db' ''`,
		`printf 'a%.0db' abc`,
		`printf 'a%.0db' 0x0`,
		`printf 'a%.0db' 08`,
		`printf 'a%.0db' -0`,
		`printf 'a%.0db' " 'a"`,
		`printf 'a%.0db' "-'a"`,
		`printf 'a%.0db'`,
		`printf 'a%.db' 0`,
		`printf 'a%.0ib' 0`,
		`printf 'a%.0ub' 0`,
		`printf 'a%.0xb' 0`,
		`printf 'a%.0Xb' 0`,
		`printf 'a%.0ob' 0`,
		`printf 'a%#.0ob' 0`,
		`printf 'a%#.0xb' 0`,
		`printf 'a%+.0db' 0`,
		`printf 'a% .0db' 0`,
		`printf 'a%+.0ub' 0`,
		`printf 'a%5.0db' 0`,
		`printf 'a%-5.0db' 0`,
		`printf 'a%05.0db' 0`,
		`printf 'a%+5.0db' 0`,
		`printf 'a%-+5.0db' 0`,
		`printf 'a%#5.0ob' 0`,
		`printf 'a%.*db' 0 0`,
		`printf 'a%.*db' 0 7`,
		`printf 'a%.0db%.0db' 0 0`,
		`printf '%.0d,' 0 1 0`,
	} {
		out, alt, ok := splicedOutput(t, cmd)
		if !ok {
			t.Errorf("%q: output not modelled", cmd)
			continue
		}
		want := bashSplice(t, bash, cmd)
		got := string(alt)
		if alt == nil {
			got = string(out)
		}
		if got != want {
			t.Errorf("%q: guard splices %q, bash %q", cmd, got, want)
		}
	}
}

// splicedOutput is the output the guard reads for the command substitution
// of cmd, as subOutput gives it: out (zsh's) and alt (bash's, or nil).
func splicedOutput(t *testing.T, cmd string) (out, alt []rune, ok bool) {
	t.Helper()
	b := &budget{left: 1 << 20, total: minWork, spent: []int{0, 0, 0}}
	var differ bool
	out, alt = subOutput(simpleCommands([]rune(cmd), b), false, &differ, nil)
	return out, alt, out != nil
}

// A claim spliced through bash's dropping of a NUL, or of the digits of a
// zero, is read as bash runs it; bash 5.3 runs each of these.
func TestCheckSpliceNULAndZeroPrecision(t *testing.T) {
	refused := map[string]string{
		`bash -c "$(printf 'bd\x00 reclaim')"`:            "bd reclaim",
		`bash -c "$(printf 'bd rec\0laim')"`:              "bd reclaim",
		`bash -c "$(printf 'bd rec\u0000laim')"`:          "bd reclaim",
		`bash -c "$(printf 'bd rec\U00000000laim')"`:      "bd reclaim",
		`bash -c "$(printf '%b' 'bd rec\u0000laim')"`:     "bd reclaim",
		`bash -c "$(printf 'bd rec%claim' '')"`:           "bd reclaim",
		`bash -c "$(echo -e 'bd rec\0laim')"`:             "bd reclaim",
		`bash -c "$(echo -e 'bd rec\x00laim')"`:           "bd reclaim",
		`bash -c "$(printf 'bd %.0d reclaim' 0)"`:         "bd reclaim",
		`bash -c "$(printf 'bd %.d reclaim' 0)"`:          "bd reclaim",
		`bash -c "$(printf 'bd %.0x reclaim' 0)"`:         "bd reclaim",
		`bash -c "$(printf 'bd %.*d reclaim' 0 0)"`:       "bd reclaim",
		`bash -c "$(printf 'bd %5.0d reclaim' 0)"`:        "bd reclaim",
		`bash -c "$(printf 'bd %.0d reclaim' '')"`:        "bd reclaim",
		`bash -c "$(printf 'bd %.0d reclaim')"`:           "bd reclaim",
		`printf 'bd rec\0laim' | bash`:                    "bd reclaim",
		`printf 'bd %.0d reclaim' 0 | sh`:                 "bd reclaim",
		`bash -c "$(printf 'bd rec%.0dlaim' 0)"`:          "bd reclaim",
		`bash -c "$(printf 'bd update x %.0d--claim' 0)"`: "bd update --claim",
	}
	bash := bash53(t)
	for cmd, want := range refused {
		h, ok := Check(cmd)
		if !ok || h.Matched != want {
			t.Errorf("Check(%q) = %+v, %v; want %q", cmd, h, ok, want)
		}
		if bash != "" && !strings.Contains(cmd, "| ") && !bashRunsBD(t, bash, cmd) {
			t.Errorf("bash 5.3 does not run bd for %q: not a gap", cmd)
		}
	}
	// A line the guard refused before stays refused, though bash reads it
	// as allowed (the legacy reading keeps main's text).
	for _, cmd := range []string{
		`bash -c "$(printf 'bd update x --claim=fa%.0dlse' 0)"`,
		`bash -c "$(printf 'bd update x --claim=fa\0lse')"`,
	} {
		if _, ok := Check(cmd); !ok {
			t.Errorf("Check(%q) allowed, but main refused it", cmd)
		}
	}
	// Where the digits print, or the claim is not one, bash runs nothing
	// the guard reads as a claim.
	for _, cmd := range []string{
		`bash -c "$(printf 'bd %.0d reclaim' 5)"`,
		`bash -c "$(printf 'bd rec%.0dlaim' 1)"`,
		`bash -c "$(printf 'bd rec%.1dlaim' 0)"`,
		`bash -c "$(printf 'bd%.0d reclaim' 0)x"`,
		`bash -c "$(printf 'echo bd rec\0laim')"`,
		`bash -c "$(printf 'echo bd %.0d reclaim' 0)"`,
	} {
		if h, ok := Check(cmd); ok {
			t.Errorf("Check(%q) refused (%+v), want allowed", cmd, h)
		}
	}
}
