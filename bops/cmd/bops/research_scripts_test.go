package main

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"testing"
)

// researchScripts are the measurement harnesses under docs/research, each
// named here so a change to one selects this test.
var researchScripts = []string{
	"../../../docs/research/2026-11-ledger-contention.sh",
	"../../../docs/research/2026-11-session-start-prime-race.sh",
	"../../../docs/research/2026-12-ledger-remote-size.sh",
}

// TestResearchScriptsParse checks that every measurement harness under
// docs/research parses as bash. They are run by hand, against scratch
// remotes only, so a syntax error would otherwise surface only when someone
// next tries to reproduce a result. A harness missing from researchScripts
// fails the test.
func TestResearchScriptsParse(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the research harnesses are bash scripts")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash on PATH")
	}
	found, err := filepath.Glob("../../../docs/research/*.sh")
	if err != nil {
		t.Fatal(err)
	}
	listed := append([]string(nil), researchScripts...)
	sort.Strings(found)
	sort.Strings(listed)
	if len(found) != len(listed) {
		t.Fatalf("docs/research has %v, researchScripts lists %v: add or remove the entry", found, listed)
	}
	for i := range found {
		if found[i] != listed[i] {
			t.Fatalf("docs/research has %v, researchScripts lists %v: add or remove the entry", found, listed)
		}
	}
	for _, s := range researchScripts {
		if out, err := exec.Command(bash, "-n", s).CombinedOutput(); err != nil {
			t.Errorf("bash -n %s: %v\n%s", filepath.Base(s), err, out)
		}
	}
}
