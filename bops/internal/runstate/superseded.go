package runstate

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"
)

// Superseded display records sit beside state.json, one file per bead, like
// the conflict and pull-failure records: state.json keeps its version, an
// older bops neither refuses the clone nor drops one, and two processes of
// the clone writing different beads never lose each other's record.
const (
	supersededPrefix = "ledger-superseded."
	supersededSuffix = ".json"
)

// SupersededDisplay is a claim display this clone's bops wrote to its local
// ledger over a release that was moot (another run held the bead's claim ref),
// and has not yet pushed: the display shows the ref's holder as it was when
// the write was made. The hold that led to it may be dropped, so nothing else
// owes the display a re-check; if the holder releases, or another run takes
// the ref, before the ledger is next pushed, the push would publish a stale
// display unchecked. The record keeps the write until a push lands.
type SupersededDisplay struct {
	Bead string    `json:"bead"`
	At   time.Time `json:"at"`
	// SHA, Gen, Run, Actor and State are the claim ref's, as read when the
	// display was written. State is the ref's state (held or landing). SHA is
	// the key a later check compares with the ref; Run and State say what
	// the display showed; Gen, Actor and Command are for diagnosis.
	SHA     string `json:"sha"`
	Gen     int    `json:"gen,omitempty"`
	Run     string `json:"run,omitempty"`
	Actor   string `json:"actor,omitempty"`
	State   string `json:"state,omitempty"`
	Command string `json:"command,omitempty"`
}

// supersededName is the record file of bead, or an error for an id that is
// not safe as a file name.
func supersededName(bead string) (string, error) {
	ok := bead != "" && !strings.HasPrefix(bead, ".") && !strings.Contains(bead, "..")
	for _, r := range bead {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-') {
			ok = false
		}
	}
	if !ok {
		return "", fmt.Errorf("%q is not a bead id a superseded display record can be kept for", bead)
	}
	return supersededPrefix + bead + supersededSuffix, nil
}

// SetSupersededDisplay records d for d.Bead, replacing an earlier record of
// the bead. It takes no lock: the caller holds the bead's lock, or races only
// with a write of the same bead's record, which is the later check's to judge
// against the ref.
func (s *Store) SetSupersededDisplay(d SupersededDisplay) error {
	name, err := supersededName(d.Bead)
	if err != nil {
		return err
	}
	return s.writeRecord(name, d)
}

// ClearSupersededDisplay removes the record of bead, if there is one.
func (s *Store) ClearSupersededDisplay(bead string) error {
	name, err := supersededName(bead)
	if err != nil {
		return err
	}
	return s.writeRecord(name, nil)
}

// SupersededDisplay reads the record of bead, reporting false when there is
// none. A file that cannot be parsed, or that names another bead, is an error.
func (s *Store) SupersededDisplay(bead string) (SupersededDisplay, bool, error) {
	name, err := supersededName(bead)
	if err != nil {
		return SupersededDisplay{}, false, err
	}
	var d SupersededDisplay
	if ok, err := readRecord(s.dir, name, &d); err != nil || !ok {
		return SupersededDisplay{}, false, err
	}
	if d.Bead != bead {
		return SupersededDisplay{}, false, fmt.Errorf("%s: names bead %q, not the bead its file name gives", name, d.Bead)
	}
	return d, true, nil
}

// SupersededDisplays lists every record in this clone, by bead. A file that
// cannot be read or parsed is an error, so a push never goes on past a record
// it could not check.
func (s *Store) SupersededDisplays() ([]SupersededDisplay, error) {
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []SupersededDisplay
	for _, e := range entries {
		n := e.Name()
		if !strings.HasPrefix(n, supersededPrefix) || !strings.HasSuffix(n, supersededSuffix) || e.IsDir() {
			continue
		}
		var d SupersededDisplay
		if ok, err := readRecord(s.dir, n, &d); err != nil {
			return nil, err
		} else if !ok {
			continue
		}
		if want, err := supersededName(d.Bead); err != nil || want != n {
			return nil, fmt.Errorf("%s: names bead %q, not the bead its file name gives", n, d.Bead)
		}
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Bead < out[j].Bead })
	return out, nil
}
