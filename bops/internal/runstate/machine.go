package runstate

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// OSHostname is how the host names itself. A seam for tests, which cannot
// rename the machine they run on.
var OSHostname = os.Hostname

// machineRecord is the machine file (machine.json) in bops' state base
// directory, one per user and host, shared by every clone on it. ID is made
// once and never changes. Names is every hostname bops has seen the host
// under: macOS renames a host (-2, -3 after a name clash), and a claim ref or
// a run recorded under an earlier name is still this machine's (bops-3y72).
type machineRecord struct {
	ID    string   `json:"id"`
	Names []string `json:"names,omitempty"`
}

// stateBase is the directory bops keeps its state under: a directory per
// clone (stateDir) and the machine file.
func stateBase() (string, error) {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		base = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(base, "bops"), nil
}

// hostname is the host's own name, "unknown" when it has none.
func hostname() string {
	h, err := OSHostname()
	if err != nil || h == "" {
		return "unknown"
	}
	return h
}

// newMachineID is a machine id: "m-" and 12 random hex digits.
func newMachineID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return "m-" + hex.EncodeToString(b[:])
}

// machineRecordOf reads the machine file, making it the first time, and adds
// the current hostname to Names when it is new there (best effort: a write
// that fails leaves the record as read). A zero record, with no ID, is
// returned when the file can be neither read nor made, and callers fall back
// to the hostname.
func machineRecordOf() machineRecord {
	base, err := stateBase()
	if err != nil {
		return machineRecord{}
	}
	path := filepath.Join(base, "machine.json")
	rec, err := readMachine(path)
	if errors.Is(err, os.ErrNotExist) {
		rec = machineRecord{ID: newMachineID()}
		if rec = createMachine(base, path, rec); rec.ID == "" {
			return rec
		}
	} else if err != nil {
		return machineRecord{}
	}
	if h := hostname(); h != "unknown" && !slices.Contains(rec.Names, h) {
		if got, ok := recordName(base, path, h); ok {
			rec = got
		}
	}
	return rec
}

// maxMachineNames bounds the hostnames the machine file keeps: the newest
// ones, so a host whose name changes often (DHCP) does not grow it for ever.
const maxMachineNames = 16

// recordName adds name to the machine file's Names, under a lock on the file
// beside it, so two processes that each see a new hostname both keep theirs,
// and drops the oldest names past maxMachineNames. It re-reads the file under
// the lock and returns what it holds; ok is false when the lock could not be
// taken in a moment or the write failed, and the name is left for a later
// call.
func recordName(base, path, name string) (machineRecord, bool) {
	if err := os.MkdirAll(base, 0o700); err != nil {
		return machineRecord{}, false
	}
	var release func()
	for try := 0; ; try++ {
		var err error
		if release, err = lockFile(path + ".lock"); err == nil {
			break
		} else if !errors.Is(err, ErrBeadBusy) {
			break // no file locks here: write without one, as before the lock
		} else if try == 100 {
			return machineRecord{}, false
		}
		time.Sleep(20 * time.Millisecond)
	}
	if release != nil {
		defer release()
	}
	rec, err := readMachine(path)
	if err != nil {
		return machineRecord{}, false
	}
	if !slices.Contains(rec.Names, name) {
		rec.Names = append(rec.Names, name)
		if n := len(rec.Names) - maxMachineNames; n > 0 {
			rec.Names = rec.Names[n:]
		}
		if err := writeMachine(base, path, rec, false); err != nil {
			return machineRecord{}, false
		}
	}
	return rec, true
}

// MachineFileProblem names the machine file and says why it cannot be used,
// or returns a nil error when it is fine or not made yet: unreadable, or no
// id in it. Until it is fixed machine= is the hostname, and claims written
// under the file's id read as another machine's. Commands report it as a
// warning, with the error text scrubbed (the caller, which holds lock.Scrub).
func MachineFileProblem() (path string, problem error) {
	base, err := stateBase()
	if err != nil {
		return "", nil
	}
	path = filepath.Join(base, "machine.json")
	if _, err = readMachine(path); err == nil || errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return path, err
}

func readMachine(path string) (machineRecord, error) {
	var rec machineRecord
	b, err := os.ReadFile(path)
	if err != nil {
		return rec, err
	}
	if err := json.Unmarshal(b, &rec); err != nil || rec.ID == "" {
		return machineRecord{}, errors.New("not JSON with an id")
	}
	return rec, nil
}

// createMachine writes rec as a new file, or returns the file another bops
// process made first. The file appears whole or not at all, so a reader
// never meets half of one.
func createMachine(base, path string, rec machineRecord) machineRecord {
	if err := writeMachine(base, path, rec, true); err != nil {
		if got, rerr := readMachine(path); rerr == nil {
			return got
		}
		return machineRecord{}
	}
	return rec
}

// writeMachine writes rec through a temporary file: linked into place when it
// must not replace one (create), else renamed over it.
func writeMachine(base, path string, rec machineRecord, create bool) error {
	if err := os.MkdirAll(base, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + "." + NewID() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	defer os.Remove(tmp)
	if create {
		if err := os.Link(tmp, path); err == nil || errors.Is(err, os.ErrExist) {
			return err
		}
		// No hard links on this file system: rename, unless another made it.
		if _, err := os.Stat(path); err == nil {
			return os.ErrExist
		}
	}
	return os.Rename(tmp, path)
}

// MachineID is the name this machine writes to a claim ref and a claim
// comment (machine=): BOPS_MACHINE when set, else the id made once in bops'
// state directory, which a hostname change leaves alone. Where that id can
// be neither read nor made, the hostname.
func MachineID() string {
	if m := os.Getenv("BOPS_MACHINE"); m != "" {
		return m
	}
	if rec := machineRecordOf(); rec.ID != "" {
		return rec.ID
	}
	return hostname()
}

// MachineNames lists every name that is this machine's: its MachineID, the id
// itself and the hostnames it has had, the current one included. Claims and
// runs written before the id existed carry a hostname, and still count.
func MachineNames() []string {
	rec := machineRecordOf() // one read: the id below comes from it, as MachineID's does
	id := os.Getenv("BOPS_MACHINE")
	if id == "" {
		id = rec.ID
	}
	if id == "" {
		id = hostname()
	}
	names := []string{id}
	add := func(n string) {
		if n != "" && n != "unknown" && !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	add(rec.ID)
	add(hostname())
	for _, n := range rec.Names {
		add(n)
	}
	return names
}

// IsThisMachine reports whether name, a machine= read from a claim ref, a
// claim comment or a run, is one of this machine's (MachineNames).
func IsThisMachine(name string) bool {
	return name != "" && slices.Contains(MachineNames(), name)
}
