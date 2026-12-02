package intent

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

// anyClaimedHere's one pass over the comments answers as claimedHere does
// for each run in turn.
func TestAnyClaimedHereMatchesClaimedHerePerRun(t *testing.T) {
	comments := []bdComment{
		{Text: "bops:note run=R1 machine=box"},
		{Text: "bops:claimed run=R1 actor=a machine=far"},
		{Text: "bops:claimed run=R2 actor=a machine=box\nmachine=elsewhere"},
		{Text: "bops:claimed run=a b actor=a machine=box"},
		{Text: "bops:claimed run=R3x actor=a machine=box"},
		{Text: "bops:claimed run=R4"}, // no space after the run: names none
	}
	runSets := [][]string{
		nil, {""}, {"R1"}, {"R2"}, {"", "R2"}, {"R1", "R2"}, {"R3"}, {"a"}, {"a b"},
		{"R4"}, {"R1", "a b"}, {"R0", "R9", "R3x"},
	}
	for _, machine := range []string{"box", "far", "elsewhere", ""} {
		for _, runs := range runSets {
			want := false
			for _, r := range runs {
				if r != "" && claimedHere(comments, r, machine) {
					want = true
				}
			}
			if got := anyClaimedHere(comments, runs, machine); got != want {
				t.Errorf("machine %q, runs %q: anyClaimedHere = %v, claimedHere says %v", machine, runs, got, want)
			}
		}
	}
}

// With more than 8 runs (where Go's map hashes every key it looks up) and a
// long one, anyClaimedHere still answers as claimedHere does, and a comment
// of spaces as long as that run costs about its length, not its square.
func TestAnyClaimedHereManyLabelsAndALongOne(t *testing.T) {
	const n = 1 << 20
	long := strings.Repeat("L", n)
	runs := []string{long}
	for k := range 10 {
		runs = append(runs, "R"+strconv.Itoa(k))
	}
	comments := []bdComment{
		{Text: "bops:claimed run=" + strings.Repeat(" ", n+1)}, // a space at every offset
		{Text: "bops:claimed run=R7 actor=a machine=far"},
		{Text: "bops:claimed run=" + long + " actor=a machine=box"},
	}
	start := time.Now()
	for _, tc := range []struct {
		machine string
		want    bool
	}{{"box", true}, {"far", true}, {"elsewhere", false}} {
		if got := anyClaimedHere(comments, runs, tc.machine); got != tc.want {
			t.Errorf("machine %q: anyClaimedHere = %v, want %v", tc.machine, got, tc.want)
		}
	}
	if d := time.Since(start); d > 5*time.Second { // milliseconds when linear; a square scan takes tens of seconds
		t.Errorf("three calls took %v: the scan is not linear in the comment", d)
	}
	if anyClaimedHere(comments[:2], runs[1:], "box") {
		t.Error("R7 claimed on far, yet read as claimed on box")
	}
}

// An empty run: label is no run, so it is never this clone's, even if the
// clone's runs somehow held "".
func TestAnyRunMineSkipsAnEmptyRun(t *testing.T) {
	mine := map[string]bool{"": true, "A": true}
	if anyRunMine([]string{""}, mine) {
		t.Error(`an empty run read as this clone's`)
	}
	if !anyRunMine([]string{"", "A"}, mine) {
		t.Error("A not read as this clone's")
	}
}
