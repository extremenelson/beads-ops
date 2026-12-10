package runstate

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// host sets the name the host gives itself, and restores it after the test.
func host(t *testing.T, name string) {
	t.Helper()
	old := OSHostname
	t.Cleanup(func() { OSHostname = old })
	OSHostname = func() (string, error) { return name, nil }
}

// A second clone on the same host, sharing the state base but not the clone's
// state.
func otherClone(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "second")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "init", "-q")
	git(t, dir, "config", "user.email", "t@example.invalid")
	git(t, dir, "config", "user.name", "tester")
	git(t, dir, "commit", "-q", "--allow-empty", "-m", "init")
	return dir
}

// State written before a hostname change is read after it as the same
// machine, in the clone that wrote it and in another clone on the host
// (bops-3y72): both write one machine id, and neither reads the old or the
// new hostname as another machine.
func TestStateWrittenBeforeAHostnameChangeIsTheSameMachineAcrossTwoClones(t *testing.T) {
	root, _ := repo(t)
	t.Setenv("BOPS_MACHINE", "")
	host(t, "Alexs-MacBook-Pro.local")

	first := open(t, root, Read).Run().Machine
	if !strings.HasPrefix(first, "m-") {
		t.Fatalf("machine = %q; want the id made in the state directory, not the hostname", first)
	}

	host(t, "Alexs-MacBook-Pro-3.local") // the rename
	second := open(t, otherClone(t), Read)
	if got := second.Run().Machine; got != first {
		t.Errorf("the second clone's machine = %q after the rename, want %q", got, first)
	}
	if again := open(t, root, Read).Run().Machine; again != first {
		t.Errorf("the first clone's machine = %q after the rename, want %q", again, first)
	}
	for _, name := range []string{first, "Alexs-MacBook-Pro.local", "Alexs-MacBook-Pro-3.local"} {
		if !second.OnThisMachine("elsewhere", name) {
			t.Errorf("OnThisMachine(%q) = false after the rename, want true", name)
		}
	}
	if second.OnThisMachine("elsewhere", "Another-Mac.local") {
		t.Error("a hostname bops never saw here read as this machine's")
	}
}

// A run recorded before the id, under the hostname, writes the id from then
// on, and keeps counting as this machine's.
func TestARunRecordedUnderTheHostnameWritesTheMachineIDAfterwards(t *testing.T) {
	root, _ := repo(t)
	t.Setenv("BOPS_MACHINE", "")
	host(t, "old-host")
	w := open(t, root, Write)
	w.Run().Machine = "old-host" // as a bops before the id recorded it
	if err := w.Save(); err != nil {
		t.Fatal(err)
	}
	w.Close()

	host(t, "old-host-2")
	s := open(t, root, Read)
	if got, want := s.Run().Machine, MachineID(); got != want || !strings.HasPrefix(got, "m-") {
		t.Errorf("machine = %q, want the id %q", got, want)
	}
	if err := s.Refresh(); err != nil {
		t.Fatal(err)
	}
	if got := s.Run().Machine; got != MachineID() {
		t.Errorf("machine after a refresh = %q, want the id %q", got, MachineID())
	}
	if !s.OnThisMachine("", "old-host") {
		t.Error("the old hostname no longer counts as this machine's")
	}
}

// BOPS_MACHINE overrides the id, and the id is made once, not per call.
func TestBOPSMachineOverridesTheMachineID(t *testing.T) {
	repo(t)
	host(t, "h1")
	t.Setenv("BOPS_MACHINE", "")
	id := MachineID()
	if id != MachineID() {
		t.Fatal("the machine id changed between two calls")
	}
	t.Setenv("BOPS_MACHINE", "laptop")
	if got := MachineID(); got != "laptop" {
		t.Errorf("MachineID = %q, want BOPS_MACHINE's value", got)
	}
	if !IsThisMachine(id) || !IsThisMachine("laptop") {
		t.Error("the id and BOPS_MACHINE should both name this machine")
	}
}

// A machine file with no id is left as it is, and the hostname stands in.
func TestAnUnreadableMachineFileIsLeftAloneAndTheHostnameStandsIn(t *testing.T) {
	repo(t)
	t.Setenv("BOPS_MACHINE", "")
	host(t, "corrupt-host")
	dir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "bops")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "machine.json")
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := MachineID(); got != "corrupt-host" {
		t.Errorf("MachineID = %q, want the hostname", got)
	}
	if b, _ := os.ReadFile(path); string(b) != "{" {
		t.Errorf("machine file rewritten to %q", b)
	}
	if !IsThisMachine("corrupt-host") || IsThisMachine("another-host") {
		t.Error("only the hostname should name this machine")
	}
	if p, err := MachineFileProblem(); err == nil || p != path {
		t.Errorf("MachineFileProblem = %q, %v; want %s and an error", p, err, path)
	}
	if err := os.WriteFile(path, []byte(`{"id":"m-aaaaaaaaaaaa"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if p, err := MachineFileProblem(); err != nil {
		t.Errorf("a good file still reports %q, %v", p, err)
	}
}

// Many processes that each see a new hostname all keep theirs: the names are
// added under a lock on the file.
func TestConcurrentHostnamesAreAllRecorded(t *testing.T) {
	repo(t)
	base, err := stateBase()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(base, "machine.json")
	if got := createMachine(base, path, machineRecord{ID: "m-concurrent00"}); got.ID == "" {
		t.Fatal("machine file not made")
	}
	const n = 12 // under maxMachineNames
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, ok := recordName(base, path, fmt.Sprintf("host-%d", i)); !ok {
				t.Errorf("host-%d not recorded", i)
			}
		}(i)
	}
	wg.Wait()
	rec, err := readMachine(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Names) != n || rec.ID != "m-concurrent00" {
		t.Errorf("record = %+v; want %d names and the same id", rec, n)
	}
}

// The names list keeps the newest maxMachineNames.
func TestTheHostnameListKeepsTheNewest(t *testing.T) {
	repo(t)
	base, _ := stateBase()
	path := filepath.Join(base, "machine.json")
	createMachine(base, path, machineRecord{ID: "m-cap000000000"})
	total := maxMachineNames + 9
	for i := 0; i < total; i++ {
		if _, ok := recordName(base, path, fmt.Sprintf("host-%d", i)); !ok {
			t.Fatalf("host-%d not recorded", i)
		}
	}
	rec, err := readMachine(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Names) != maxMachineNames || rec.Names[0] != fmt.Sprintf("host-%d", total-maxMachineNames) || rec.Names[len(rec.Names)-1] != fmt.Sprintf("host-%d", total-1) {
		t.Errorf("names = %v; want the newest %d, oldest dropped", rec.Names, maxMachineNames)
	}
}

// With no state directory to write, the hostname stands in.
func TestMachineIDFallsBackToTheHostname(t *testing.T) {
	repo(t)
	t.Setenv("BOPS_MACHINE", "")
	host(t, "fallback-host")
	file := filepath.Join(os.Getenv("XDG_STATE_HOME"), "bops")
	if err := os.WriteFile(file, nil, 0o600); err != nil { // a file where the directory belongs
		t.Fatal(err)
	}
	if got := MachineID(); got != "fallback-host" {
		t.Errorf("MachineID = %q, want the hostname", got)
	}
}
