package guard

import "testing"

// FailClosed is true for each refusal of a line the guard cannot read, and
// false for a command hit or a person-only argument.
func TestHitFailClosed(t *testing.T) {
	for name, h := range map[string]Hit{
		"array": arrayRejected, "dollar": dollarRejected, "here": hereRejected,
		"funsub": funsubRejected, "delim": delimRejected, "open": openRejected, "cont": contRejected, "fd": fdRejected,
	} {
		if !h.FailClosed() {
			t.Errorf("%s: FailClosed false", name)
		}
	}
	for name, h := range map[string]Hit{
		"raw claim": {Matched: "bd update --claim", Why: ignoresLock, Use: "bops claim"},
		"person":    {Matched: "bops claim --force", Arg: "force"},
		"zero":      {},
	} {
		if h.FailClosed() {
			t.Errorf("%s: FailClosed true", name)
		}
	}
}
