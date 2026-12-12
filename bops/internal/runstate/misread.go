package runstate

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
)

// MisreadKey is a state key a bops before bops-1tym wrote for a worktree's own
// run under a root containing runSep, which keyWorktree and keyName read as
// a named run of the root's prefix (bops-08bl). Open refuses such a root now,
// so no new key is written, but one already in state.json is still misread: as
// a removed worktree's stranded holds when the prefix is gone, or as the
// prefix's named run when it exists, which a session there with BOPS_RUN set
// adopts. Finding one is read-only: nothing is migrated and the file's format
// and version are unchanged.
type MisreadKey struct {
	Key        string   // the key as written, which is the root of the worktree that took the holds
	ReadAs     string   // the worktree root bops reads the key as (keyWorktree)
	ReadName   string   // the run name bops reads the key as (keyName); "" when the tail is no run name, so the prefix's own run
	RootExists bool     // Key is still on disk as a worktree root
	PrefixLive bool     // ReadAs is on disk, so the holds read as its named run
	Holds      []string // the beads the run holds, in order
}

// misread reports whether the run under key is a worktree's own run that the
// key's "#run=" tail makes read as a named run: a named run carries its name in
// its name field (bops-4ez), and this one's does not match the key's tail.
func misread(key string, r *Run) bool {
	if !strings.Contains(key, runSep) || r == nil || len(r.Held) == 0 {
		return false
	}
	name := keyName(key)
	return name == "" || r.Name != name
}

// MisreadKeys lists the keys in this Store's view of the state that hold beads
// and are misread (MisreadKey), ordered by key. It touches no file.
func (s *Store) MisreadKeys() []MisreadKey {
	out := []MisreadKey{}
	for key, r := range s.st.Runs {
		if !misread(key, r) {
			continue
		}
		_, rootErr := os.Stat(key)
		readAs := keyWorktree(key)
		_, prefixErr := os.Stat(readAs)
		out = append(out, MisreadKey{
			Key:        key,
			ReadAs:     readAs,
			ReadName:   keyName(key),
			RootExists: !errors.Is(rootErr, os.ErrNotExist), // as Holds and Save tell a removed worktree
			PrefixLive: !errors.Is(prefixErr, os.ErrNotExist),
			Holds:      r.HeldIDs(),
		})
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Key < out[b].Key })
	return out
}

// MisreadKeysAt reads the state of the clone containing start and lists its
// misread keys (MisreadKey). It takes no lock and writes nothing, and works
// in any worktree, including one whose root Open refuses, so bops doctor can
// run there. A clone with no state file has none.
func MisreadKeysAt(start string) ([]MisreadKey, error) {
	commonDir, _, _, err := locate(start)
	if err != nil {
		return nil, err
	}
	dir, err := stateDir(commonDir)
	if err != nil {
		return nil, err
	}
	s := &Store{dir: dir}
	if err := s.read(); err != nil {
		return nil, err
	}
	return s.MisreadKeys(), nil
}

// Warning is the report of one misread key, on one line, with the fix. The fix
// is the same however the key is read: move the worktree out of the "#run="
// path (the holds are then a removed or other run's), then release each hold,
// which the run's own worktree can no longer do while Open refuses its root.
func (k MisreadKey) Warning() string {
	// Every value comes from state.json, so each is quoted (%q), which also
	// keeps control characters and newlines out of the one line.
	shown := k.Holds
	more := ""
	if len(shown) > maxWarnedHolds {
		more = fmt.Sprintf(" and %d more", len(shown)-maxWarnedHolds)
		shown = shown[:maxWarnedHolds]
	}
	ids := make([]string, len(shown))
	for i, id := range shown {
		ids[i] = fmt.Sprintf("%q", id)
	}
	read := fmt.Sprintf("run %q of %q", k.ReadName, k.ReadAs)
	if k.ReadName == "" { // the tail is no run name: bops reads the prefix's own run
		read = fmt.Sprintf("the own run of %q", k.ReadAs)
	}
	const release = "bops release <id> --reason <reason>"
	// One case decides what the holds read as and what fixes them.
	var cause, fix string
	switch {
	case k.PrefixLive && k.ReadName == "":
		// No run's key equals this one (BOPS_RUN cannot name its tail) and the
		// prefix exists, so the holds are neither any run's own nor stranded.
		cause = ", which exists, so no run owns the holds and none lists them as stranded"
		fix = fmt.Sprintf("no bops command can release them while %q exists. Check with git worktree list that it is a worktree of this clone, and finish or release that worktree's own holds first, since moving or removing it strands them too. Then move or remove that path so these holds list as stranded, and release each from any worktree of the clone with %s", k.ReadAs, release)
	case k.PrefixLive:
		cause = fmt.Sprintf(", which exists, so a session there with BOPS_RUN=%s would adopt and heartbeat the holds as its own", k.ReadName)
		fix = fmt.Sprintf("check with git worktree list that %q is a worktree of this clone (a plain directory or another clone's has its own run state, where this release cannot reach the holds, and they stay stuck until that path is moved or removed, which strands the holds of any worktree there). If it is one, release each hold from it with BOPS_RUN=%s %s, which leaves its own holds in place", k.ReadAs, k.ReadName, release)
	default:
		cause = ", which does not exist, so the holds list as stranded and any worktree may release them"
		fix = "release each hold from any worktree of the clone with " + release
	}
	if k.RootExists {
		fix = fmt.Sprintf("move the worktree at %q to a path without %q (git worktree move), then ", k.Key, runSep) + fix
	}
	return fmt.Sprintf("run state key %q holds %s%s: a worktree's own run, written by a bops before it refused a root containing %q, that bops now reads as %s%s. Fix, which this check does not do: %s", k.Key, strings.Join(ids, ", "), more, runSep, read, cause, fix)
}

// maxWarnedHolds caps the beads a warning names, so a key holding hundreds
// does not print a line of kilobytes on every command.
const maxWarnedHolds = 10
