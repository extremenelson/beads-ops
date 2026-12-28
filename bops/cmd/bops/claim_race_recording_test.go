package main

import (
	"encoding/xml"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	recordScript = "../../../scripts/record-claim-race.py"
	recordedRace = "../../../docs/assets/claim-race.svg"
)

// checkRace reads the README's recording and fails unless it is well-formed XML
// that shows one clone claiming the bead, the other losing it, and the loser
// claiming the bead it was offered, with no path from the machine it ran on.
// It returns the output's keys in order, without their values.
func checkRace(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var results, keys []string
	dec := xml.NewDecoder(strings.NewReader(string(data)))
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		text, ok := tok.(xml.CharData)
		if !ok {
			continue
		}
		line := string(text)
		key, _, found := strings.Cut(line, "=")
		if !found || strings.ContainsAny(key, " \n{") {
			continue // a prompt, the style sheet or the title
		}
		keys = append(keys, key)
		if key == "outcome" || key == "exit" {
			results = append(results, line)
		}
	}
	won := []string{"outcome=claimed", "exit=0"}
	lost := []string{"outcome=lost", "exit=3", "outcome=claimed", "exit=0"}
	if !slices.Equal(results, slices.Concat(won, lost)) && !slices.Equal(results, slices.Concat(lost, won)) {
		t.Fatalf("%s: results %v", path, results)
	}
	for _, private := range []string{"/Users/", "/home/", "/tmp/", "/private/", "/var/"} {
		if strings.Contains(string(data), private) {
			t.Errorf("%s contains a local path (%s)", path, private)
		}
	}
	slices.Sort(keys)
	return keys
}

func TestClaimRaceRecordingIsSound(t *testing.T) {
	checkRace(t, recordedRace)
}

// TestLiveClaimRaceRecording runs scripts/record-claim-race.py with this bops.
// If claim prints different fields than the committed recording shows, the
// README is out of date: run the script and commit its output.
func TestLiveClaimRaceRecording(t *testing.T) {
	requireLive(t)
	out := filepath.Join(t.TempDir(), "race.svg")
	cmd := exec.Command("python3", recordScript, out)
	cmd.Env = append(os.Environ(), "PATH="+filepath.Dir(binPath)+string(os.PathListSeparator)+os.Getenv("PATH"))
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("record-claim-race.py: %v\n%s", err, b)
	}
	if got, want := checkRace(t, out), checkRace(t, recordedRace); !slices.Equal(got, want) {
		t.Errorf("claim now prints %v; the README's recording shows %v: run scripts/record-claim-race.py", got, want)
	}
}
