// Package runstate manages per-machine state that must never reach the
// ledger (SPEC.md §3.4). A clone has one state file and one write lock,
// because all of its worktrees share one ledger database. Each worktree
// has its own run inside that file, so concurrent agents stay distinct.
package runstate

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

// Run is the persisted state for one worktree of a clone, or for one named
// run in a worktree (BOPS_RUN).
type Run struct {
	ID        string    `json:"id"`
	Name      string    `json:"name,omitempty"`    // BOPS_RUN; empty for the worktree's own run
	GitDir    string    `json:"git_dir,omitempty"` // the worktree's git directory, which git keeps through a move (Store.Holds); empty on a run an older bops made
	Pool      string    `json:"pool,omitempty"`
	Caps      []string  `json:"caps,omitempty"`
	Machine   string    `json:"machine"`
	Actor     string    `json:"actor"`
	StartedAt time.Time `json:"started_at"`
	Held      Held      `json:"held,omitempty"` // the journal of this run's holds
	// Unwritten maps a bead to the claim id of the last hold this run dropped
	// with its display owed, whose bops:claimed comment may never have been
	// written (Run.Drop). A new hold of the bead clears it (Confirm).
	Unwritten map[string]string `json:"unwritten_claims,omitempty"`
	unknown   string            // members this bops does not know, kept for its writes (unknown.go)
}

// Journal phases. A pushing entry has never been confirmed on the remote, so
// losing it loses nothing. A held entry with no sha predates the lock.
const (
	PhasePushing = "pushing"
	PhaseHeld    = "held"
)

// Entry is one bead in a run's hold journal.
type Entry struct {
	SHA           string `json:"sha,omitempty"`      // the ref value this run last confirmed
	Intended      string `json:"intended,omitempty"` // a ref write whose outcome is not known yet
	Phase         string `json:"phase"`
	LedgerPending bool   `json:"ledger_pending,omitempty"`
	DeletePending bool   `json:"delete_pending,omitempty"`
	// DeleteRun and DeleteSHA are, with delete_pending, the run whose hold
	// the ref delete was asked for and the sha it is leased on (IntendDelete):
	// sync, and a command finishing a release first, deletes the ref only for
	// a hold whose delete names its own run at its own sha (DeleteOwn). A
	// delete_pending without them is one an older bops marked, which may
	// have marked another run's fresh claim (bops-1005): it is cleared, with
	// a warning, and the ref left. Additive: a bops that does not know them
	// keeps them unchanged, and a later write of that bops moves the hold's
	// sha, so a record it leaves behind is stale (DeleteSHA is not the
	// hold's sha) and the delete it marks is not finished; a bops from before
	// unknown-field retention drops them, with the same result. Confirm
	// clears them with delete_pending.
	DeleteRun string `json:"delete_run,omitempty"`
	DeleteSHA string `json:"delete_sha,omitempty"`
	// ReleasePending is a release written to the local ledger whose push has
	// not landed: the ref stays until it has, so no other machine sees the
	// ref gone while the remote ledger still shows a claim. On a hold whose
	// ref is landing it is a release --reason done whose ledger push has not
	// landed, with ledger_pending set while its display is not written yet;
	// that ref stays for sweep, and finishing it drops only the hold.
	ReleasePending bool `json:"release_pending,omitempty"`
	// Refreshing marks a write in flight (Intended) that refreshes the ref of
	// a given hold (IntendRefresh), so its Confirm keeps release_pending or
	// delete_pending and moves the records of them to the new sha. Additive:
	// a bops without it ignores it and takes the write for a new claim, as
	// before.
	Refreshing bool `json:"refreshing,omitempty"`
	// ReleaseRun and ReleaseOp are the run and op id of a release --reason
	// done marked owed (SetReleaseOwed), so whoever finishes its display
	// writes it as that release: a run that released another run's stranded
	// hold must find its own record when it repeats. They are additive: a
	// bops without them ignores them, one from before unknown-field retention
	// (unknown.go) drops them on its next write, and a hold without them is
	// finished as the hold's own run's release. On a
	// hold not given away they are a done release's write-ahead
	// (SetReleaseIntent), recorded before its ref goes landing, so a release
	// killed before it marked the hold is still finished as its own.
	ReleaseRun string `json:"release_run,omitempty"`
	ReleaseOp  string `json:"release_op,omitempty"`
	// With release_pending on a release other than done, ReleaseRun and
	// ReleaseSHA are that release's record instead: the hold's own run and
	// its sha (SetReleasePendingOf, ReleaseOwn), and ReleaseOp is empty.
	// Settle deletes such a release's ref only when the record is the
	// hold's own; one an older bops marked without it is cleared with a
	// warning, the ref left (bops-1005).
	//
	// ReleaseRun thus has two meanings, told apart by convention only, not
	// by a field: with ReleaseOp set (a done release's record or
	// write-ahead) it is the releasing run, which may be another run than
	// the hold's; with ReleaseOp empty and release_pending set it is the
	// hold's own run, valid only with ReleaseSHA equal to the hold's sha
	// (ReleaseOwn). A reader checks ReleaseOp (its op-id form) before
	// reading ReleaseRun either way, as settleReleaseAs does; a writer that
	// sets one meaning clears the other's fields with it (bops-0xta).
	//
	// ReleaseSHA is, with a done release's write-ahead, the hold's sha it was
	// written over: the record is that release's only on the landing that
	// replaced this sha (Confirm drops it on any later write). A bops before
	// it and before unknown-field retention drops the field on its next
	// write (a later one keeps it unchanged), so a landing that bops writes
	// later as the same run, over a write-ahead whose own landing never
	// landed, is not taken for the recorded release. Additive, as
	// release_run is; an owed hold's record (SetReleaseOwed) has none.
	ReleaseSHA string `json:"release_sha,omitempty"`
	// PartEvent is the event line (run, reason and op) of a release other
	// than done's bops:released comment, recorded with ledger_pending before
	// its display (SetPartReleaseOf, write-ahead), and PartSHA the hold's sha
	// it was recorded over. A release that stops between its two display
	// writes (the update landed, the comment did not) whose claim ref is then
	// gone is finished from it: no claim is left to show again. It is the
	// hold's only while the hold is ledger pending at that sha (PartRelease),
	// so a record a bops that does not know it keeps through a later claim,
	// refresh or takeover (each a write to another sha) is seen as stale and
	// not used; this bops's refresh of the hold carries it, but not a
	// write that starts a claim (Confirm). One
	// such a bops keeps past its own release of the hold at the same sha is
	// not told apart: a limit of running two bops versions on one clone.
	// Additive, as release_run is.
	PartEvent string `json:"part_event,omitempty"`
	PartSHA   string `json:"part_sha,omitempty"`
	// ReleaseComment is the event line of a release other than done's
	// bops:released comment that is still owed: its update landed, its comment
	// did not, so the release was finished with the hold release_pending
	// (SetReleaseCommentOwedOf) and whoever pushes it writes the comment first
	// (OwedReleaseComment). It is the release's only while release_pending
	// holds for the hold's own run at the hold's sha (ReleaseOwn), so a record
	// a bops that does not know it keeps past a new claim, refresh or takeover
	// (each a write to another sha) is seen as stale and not used. Additive,
	// as part_event is.
	ReleaseComment string `json:"release_comment,omitempty"`
	// Resumed is, on a claim --resume hold whose pull stopped on
	// ledger_conflict and whose put-back of the replaced ref failed, that
	// ref's run: the display owed carries resumed=<run>, as the resume's own
	// would have, and status lists the hold. It is cleared with
	// ledger_pending, and survives a confirmed refresh of the hold (renew,
	// note), which leaves the display owed, but not a write by another run of
	// the clone (a takeover). Additive, as
	// release_run is: a bops without it, from before unknown-field
	// retention, drops it, and the display it then
	// writes only lacks the annotation.
	Resumed string `json:"resumed,omitempty"`
	// Claim is the claim id this hold's bops:claimed comment carries
	// (claim=<id>, ClaimNonce): a lock-off sync writes a done release's owed
	// display only while the bead's latest bops:claimed comment carries it,
	// so a claim another clone made under the same run is never marked done.
	// It goes with the hold, kept by a refresh or by another worktree
	// settling the hold, and a confirmed write over a given hold (a new
	// claim) clears it. Additive, as
	// release_run is: a bops without it, from before unknown-field
	// retention, drops it, and the display that hold
	// owes is then never written over the claim shown.
	Claim string `json:"claim,omitempty"`
	// ClaimedAt is when this hold's claim was made (RFC3339, UTC, to the
	// second), and ClaimedSHA the hold's sha it is good for: a claim comment
	// sync writes late carries it (claimed_at=, ClaimTime). A write that
	// starts a claim (a new hold, one over a given hold, or another run of
	// this clone taking the hold over) is stamped when it is journaled
	// (Intend), in PendingClaimAt and PendingClaimSHA, the sha of that write:
	// Confirm of that sha makes it the hold's ClaimedAt, so a write sync
	// adopts later is not timed by the sync, and any other confirm, or an
	// Abandon, drops it, leaving the standing claim's stamp as it was. Each
	// later write this bops confirms on the same claim (a refresh, a
	// landing, Settle adopting a sibling run's own refresh) carries
	// ClaimedSHA to its sha. Strings, so an Entry stays comparable with ==
	// (Matches). Additive: a bops that does not know them keeps them
	// unchanged through its own writes, which move sha and not claimed_sha
	// (nor pending_claim_sha to the sha it confirms), so a stamp such a bops
	// left behind a new claim is seen as stale and not used (ClaimTime), and
	// a bops from before unknown-field retention drops them. No state
	// version bump: a stale stamp is never used, so an older bops leaves at
	// worst no stamp, and the claim is timed as before.
	ClaimedAt       string `json:"claimed_at,omitempty"`
	ClaimedSHA      string `json:"claimed_sha,omitempty"`
	PendingClaimAt  string `json:"pending_claim_at,omitempty"`
	PendingClaimSHA string `json:"pending_claim_sha,omitempty"`
	// unknown is the members of the hold this bops does not know, kept as
	// read and written back after its own (unknown.go).
	unknown string
}

// Given reports whether the hold was released and waits only on its ledger
// push or ref delete: it is no claim of this run's any more.
func (e Entry) Given() bool { return e.DeletePending || e.ReleasePending }

// DeleteOwn reports whether the hold's delete_pending was recorded for the
// hold itself: by a release of run's hold (run is the hold's own run), at
// the hold's confirmed sha. Only such a delete is finished; one with no
// record, or a stale one, is an older bops's mark (DeleteRun).
func (e Entry) DeleteOwn(run string) bool {
	return e.DeletePending && run != "" && e.DeleteRun == run && e.SHA != "" && e.DeleteSHA == e.SHA
}

// ReleaseOwn reports whether the hold's release_pending was recorded for
// the hold itself, as DeleteOwn for delete_pending: a release other than
// done records the hold's own run and its sha (SetReleasePendingOf). Only
// such a release's ref is deleted when settle finishes it; one with no
// record, or a stale one, is an older bops's mark, perhaps on another
// run's fresh claim (bops-1005).
func (e Entry) ReleaseOwn(run string) bool {
	return e.ReleasePending && run != "" && e.ReleaseRun == run && e.SHA != "" && e.ReleaseSHA == e.SHA
}

// PartRelease returns the event line of a release other than done that was
// recorded before its display (SetPartReleaseOf) and may have stopped part
// way: "" unless the hold is not given away and still ledger pending, at the
// sha the record was made over. A write in flight (a refresh killed before
// its confirm) does not hide it: a hold about to be dropped is judged
// whatever write it had in flight, and the push check finishes such a hold
// once its ref is gone, leaving it otherwise to the command that settles the
// write (mootCheck).
func (e Entry) PartRelease() string {
	if e.PartEvent == "" || e.PartSHA == "" || e.PartSHA != e.SHA || !e.LedgerPending || e.Given() {
		return ""
	}
	return e.PartEvent
}

// OwedReleaseComment returns the event line of the bops:released comment a
// pending release other than done still owes (ReleaseComment): "" unless the
// hold is release_pending, not delete_pending, and the release is the hold's
// own (ReleaseOwn, for run).
func (e Entry) OwedReleaseComment(run string) string {
	if e.ReleaseComment == "" || !e.ReleaseOwn(run) || e.DeletePending {
		return ""
	}
	return e.ReleaseComment
}

// clearPart drops a release's write-ahead record (PartRelease).
func (e *Entry) clearPart() { e.PartEvent, e.PartSHA = "", "" }

// Legacy reports whether the entry was taken before the lock existed.
func (e Entry) Legacy() bool { return e.Phase == PhaseHeld && e.SHA == "" }

// ClaimTime is when the hold's claim was made (ClaimedAt), or zero when
// unknown: no stamp, one that does not read, or one not tied to the hold's
// confirmed sha (a hold a bops before claimed_at took or wrote last, which
// may be a new claim).
func (e Entry) ClaimTime() time.Time {
	if e.ClaimedAt == "" || e.SHA == "" || e.ClaimedSHA != e.SHA {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, e.ClaimedAt)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

// At reports whether the hold is at sha: the value its write in flight
// intends, or the one it confirmed with no other write in flight. A hold
// confirmed at sha that intends another value (a claim --force or refresh
// pushing over sha) is not at sha: that write may be the one that won.
func (e Entry) At(sha string) bool {
	return sha != "" && (e.Intended == sha || (e.SHA == sha && e.Intended == ""))
}

// Held is a run's journal, keyed by bead id. It also decodes the list of ids
// written by versions before the lock.
type Held map[string]Entry

// UnmarshalJSON accepts both the journal and the legacy list.
func (h *Held) UnmarshalJSON(b []byte) error {
	if strings.HasPrefix(strings.TrimSpace(string(b)), "[") {
		var ids []string
		if err := json.Unmarshal(b, &ids); err != nil {
			return err
		}
		*h = Held{}
		for _, id := range ids {
			(*h)[id] = Entry{Phase: PhaseHeld}
		}
		return nil
	}
	var m map[string]Entry
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	*h = m
	return nil
}

// stateVersion is written to state.json. A newer file is refused rather than
// rewritten by a binary that would drop what it does not understand.
// A field added to a run or a hold needs no bump only if its value stays right
// when a bops that does not know it keeps it unchanged (unknown.go) through
// every write that bops makes, a new claim over a given hold and a takeover
// included, or a newer bops can tell it is stale (as release_sha ties
// release_run to the sha it was written over). A field such a write would
// have to clear, as a new claim clears claim, needs a bump.
//
// Version 3 adds no field: it marks a clone whose bops processes serialize
// each bead (LockBead), so an older bops, which does not, refuses the file
// and asks to be upgraded rather than race the newer ones (bops-yph).
//
// Version 4 adds no field either: it marks a clone whose bead lock files may
// be pruned, which is safe only for a bops that re-checks after locking that
// its lock file was not replaced (bops-exb). bops 0.4.0 to 0.4.3 does not, so
// it refuses a version 4 file, and a prune runs only on a file already
// stamped.
//
// Version 5 adds named runs (BOPS_RUN): a run keyed by its worktree root and
// "#run=<name>", with the name also in the run's name field (bops-4ez). A
// bops before it would read that key as a removed worktree and offer the
// run's live holds as stranded, so it refuses the file instead.
//
// Version 6 adds release_pending to a hold: a release written to the local
// ledger whose push has not landed (reap's at first; now any release but
// done). A bops before it would read
// such a hold as a live claim, show it again and heartbeat it, and drop the
// flag on its next write, so it refuses the file instead.
//
// Version 7 adds unwritten_claims to a run: the claim id of a hold dropped
// with its claim comment perhaps never written, which a new hold of the bead
// must clear (bops-k84i). A bops before it keeps the member through a new
// claim and would leave it stale, so a later replay of the new hold's op is
// refused wrongly; it refuses the file instead.
const stateVersion = 7

// Mode says whether a Store may be saved.
type Mode int

const (
	// Read sees the current state and takes the lock only to record a new run
	// or to stamp an older file with this version, which it skips if it cannot.
	Read Mode = iota
	// Write holds the clone's lock until Close.
	Write
	// ReadOnly sees the current state and never writes the state file: a run
	// with none recorded gets one in memory only, an older file is not
	// stamped, and every later write is refused (ErrReadOnly). A bops older
	// than min_bops opens its reads and previews this way, so a write by it
	// cannot drop state fields it does not know. Only state.json is covered:
	// the ledger conflict and pull failure records beside it are written as
	// in Read, which no read or preview does today, since none pulls.
	ReadOnly
)

// ErrReadOnly is a write to a Store opened ReadOnly.
var ErrReadOnly = errors.New("run state is read-only for this bops, which is older than min_bops; the state file is left as it is")

const lockStale = 5 * time.Minute

// lockWait is how long Open waits for another bops process. A var for tests.
var lockWait = 30 * time.Second

// Hold is one bead held by some run in this clone.
type Hold struct {
	ID       string
	Run      string
	Actor    string // the holding run's actor, as its state records it
	Worktree string
	Name     string // the BOPS_RUN name of a named run; "" for a worktree's own
	Stranded bool   // the worktree that took this hold no longer exists
	Entry    Entry
}

type state struct {
	Version int             `json:"version"`
	Runs    map[string]*Run `json:"runs"` // keyed by runKey
	unknown string          // members this bops does not know, kept for its writes (unknown.go)
}

// runSep joins a worktree root and a run name in a state key. A worktree's
// own run is keyed by its root alone, as before named runs existed.
const runSep = "#run="

// runKey is the state key of the run name in worktree; "" is its own run.
func runKey(worktree, name string) string {
	if name == "" {
		return worktree
	}
	return worktree + runSep + name
}

// keyWorktree is the worktree root a state key belongs to.
func keyWorktree(key string) string {
	if i := strings.LastIndex(key, runSep); i >= 0 {
		return key[:i]
	}
	return key
}

// keyName is the run name of a state key; "" for a worktree's own run, or
// for a name BOPS_RUN could not hold (an edited state file), so none goes
// into a command bops advises.
func keyName(key string) string {
	if i := strings.LastIndex(key, runSep); i >= 0 && runNamePattern.MatchString(key[i+len(runSep):]) {
		return key[i+len(runSep):]
	}
	return ""
}

// runNamePattern is what BOPS_RUN may be: short, and plain enough to sit in
// a state key and a message.
var runNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// RunName reads BOPS_RUN, the name of a run of its own within a worktree.
// An orchestrator that claims from a checkout people also work in sets it,
// so its holds are not the checkout's run and a session started there
// neither re-displays nor heartbeats them (bops-4ez). Unset, a command is
// the worktree's own run.
func RunName() (string, error) {
	n := os.Getenv("BOPS_RUN")
	if n == "" || runNamePattern.MatchString(n) {
		return n, nil
	}
	return "", fmt.Errorf("BOPS_RUN %q is not a run name: use up to 64 letters, digits, '.', '_' or '-', starting with a letter or digit", n)
}

// Store is one process's view of a clone's state file.
type Store struct {
	dir      string
	worktree string
	gitDir   string // the worktree's own git directory (locate); "" outside a repository
	common   string // the clone's common git directory (locate)
	name     string // BOPS_RUN, or "" for the worktree's own run
	key      string // the run's key in state.Runs (runKey)
	st       state
	run      *Run
	locked   bool
	readOnly bool   // opened ReadOnly: the state file is never written
	token    string // proves the lock file on disk is this Store's
	machine  string // the machine name this process writes for a run recorded under an older one ("" if none)
	// pruneStuck is set whenever a busy LockBead could not take the prune
	// gate shared: its wait ran out (a stopped prune), or the gate cannot be
	// used at all (no gate on Windows, one that cannot be opened). While it
	// is set, later ones in this process try the gate without waiting; it is
	// cleared once one takes the gate.
	pruneStuck atomic.Bool
	// pins names, by bead id, the run (a run id) whose hold of the bead a
	// command acts on (Pin): every journal call on that bead acts on that
	// run's hold, not on whichever run's hold holder finds first.
	pins map[string]string
	// Warn receives the warning Holds makes where git worktree list fails;
	// nil writes it to standard error. The command sets it, so the warning
	// reaches the command's own warnings.
	Warn func(string)
	// The worktrees git lists, read by the first Holds that needs them and
	// kept for this Store's life: git runs at most once per Store.
	listRead bool
	listed   map[string]bool
	listErr  error
	// Now is the clock a hold's claim time is stamped with (Entry.ClaimedAt);
	// nil is the system clock.
	Now func() time.Time
}

// claimStamp is a claim time as claimed_at= carries it: RFC3339, UTC, to
// the second.
func (s *Store) claimStamp() string {
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	return now().UTC().Format(time.RFC3339)
}

// locate finds the clone and worktree containing dir. Outside a git
// repository, dir stands in for both.
// gitDir is the worktree's own git directory (the clone's .git for the main
// worktree, .git/worktrees/<name> for a linked one), which git keeps through
// a git worktree move; "" outside a git repository.
func locate(dir string) (commonDir, worktree, gitDir string, err error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", "", "", err
	}
	out, err := exec.Command("git", "-C", abs, "rev-parse", "--path-format=absolute", "--git-common-dir", "--show-toplevel", "--absolute-git-dir").Output()
	if err != nil {
		return abs, abs, "", nil
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 3 {
		return abs, abs, "", nil
	}
	return lines[0], lines[1], lines[2], nil
}

func stateDir(commonDir string) (string, error) {
	base, err := stateBase()
	if err != nil {
		return "", err
	}
	h := sha256.Sum256([]byte(commonDir))
	return filepath.Join(base, hex.EncodeToString(h[:8])), nil
}

// Open loads the state for the clone containing start, creating a run for
// its worktree if there is none. Callers must Close the Store.
func Open(start string, mode Mode) (*Store, error) {
	commonDir, worktree, gitDir, err := locate(start)
	if err != nil {
		return nil, err
	}
	// A root holding runSep would key its own run as a named run of the
	// prefix (keyWorktree, keyName), and its live holds would read as
	// stranded, so it is refused rather than escaped: no key format change
	// (bops-1tym).
	if strings.Contains(worktree, runSep) {
		return nil, fmt.Errorf("worktree root %s contains %q, which bops uses to key named runs in its run state; move or rename the worktree to a path without it (holds an older bops took here are misread by the clone's other worktrees, as stranded or as another run's); bops doctor lists them with the fix", worktree, runSep)
	}
	dir, err := stateDir(commonDir)
	if err != nil {
		return nil, err
	}
	name, err := RunName()
	if err != nil {
		return nil, err
	}
	// No git directory is recorded where the environment names the
	// repository (a git hook's GIT_DIR): locate then describes that one, not
	// the one git worktree list reads, and a wrong value would persist.
	commonDirForList := commonDir // adminDirOf searches it, so it is dropped likewise
	if os.Getenv("GIT_DIR") != "" || os.Getenv("GIT_COMMON_DIR") != "" || os.Getenv("GIT_WORK_TREE") != "" {
		gitDir = ""
		commonDirForList = ""
	}
	s := &Store{dir: dir, worktree: worktree, gitDir: gitDir, common: commonDirForList, name: name, key: runKey(worktree, name), readOnly: mode == ReadOnly}
	if mode == Write {
		if err := s.lock(); err != nil {
			return nil, err
		}
	}
	if err := s.ensureRun(); err != nil {
		s.Close()
		return nil, err
	}
	s.run = s.st.Runs[s.key]
	// A run recorded before git_dir learns it here, in this process, and
	// writes it with its next save. A moved worktree's old run, made before
	// it, cannot be matched to the worktree and stays stranded by its path.
	// A worktree made at a path an earlier one was removed from, which gets
	// a git directory of its own, replaces the old value too.
	if gitDir != "" {
		s.run.GitDir = gitDir
	}
	// Stamp an older file at once, not at this process's first write: from
	// then on an older bops, which takes no bead lock, refuses the clone
	// rather than run beside this one unserialized (bops-j9k). It comes
	// before the actor override, which is this process's alone. A read-only
	// command that cannot stamp still reads; a later command stamps.
	if s.st.Version < stateVersion && !s.readOnly {
		if err := s.stamp(mode); err != nil {
			s.Close()
			return nil, err
		}
	}
	if a := os.Getenv("BEADS_ACTOR"); a != "" {
		s.run.Actor = a // the environment names who is acting now, not who created the run
	} else if s.run.Actor == "" {
		s.run.Actor = Actor() // a run recorded without one; other runs' are left as stored
	}
	// A run made before the machine id, or under an earlier name of this host,
	// writes the id from now on: the name it was recorded under is still this
	// machine's (IsThisMachine). This process's alone, as the actor is.
	if m := s.run.Machine; m != "" && IsThisMachine(m) {
		if id := MachineID(); id != m {
			s.run.Machine, s.machine = id, id
		}
	}
	if mode == Read {
		s.Close()
	}
	return s, nil
}

// stamp writes an older file back at this version. In Write mode, which
// holds the lock and read the file under it, a failure is an error. A
// read-only command stamps only if it can take the lock at once and write,
// and otherwise leaves the file for a later command; it re-reads the file
// under the lock and writes only that, so nothing it read earlier is written
// back. A file that cannot be re-read (a newer version, say) is an error.
func (s *Store) stamp(mode Mode) error {
	if mode == Write {
		return s.write()
	}
	if !s.locked { // ensureRun may have left it held
		if s.lockWithin(0) != nil {
			return nil
		}
	}
	defer s.Close()
	if err := s.read(); err != nil {
		return err
	}
	// read gives an empty state for a file that is gone, so a file removed
	// since Open read it is not recreated; one left with no runs is likewise
	// left for a later write to stamp.
	if s.st.Version < stateVersion && len(s.st.Runs) > 0 {
		_ = s.write()
	}
	if fresh := s.st.Runs[s.key]; fresh != nil {
		s.run = fresh
	} else {
		s.st.Runs[s.key] = s.run
	}
	return nil
}

func (s *Store) ensureRun() error {
	if err := s.read(); err != nil {
		return err
	}
	if s.st.Runs[s.key] != nil {
		return nil
	}
	if s.readOnly { // this process's run, recorded nowhere
		s.st.Runs[s.key] = s.newRun()
		return nil
	}
	if !s.locked {
		if err := s.lock(); err != nil {
			return err
		}
		if err := s.read(); err != nil { // another process may have added it
			return err
		}
		if s.st.Runs[s.key] != nil {
			return nil
		}
	}
	s.st.Runs[s.key] = s.newRun()
	return s.write()
}

// newRun is a new run for this Store's key.
func (s *Store) newRun() *Run {
	return &Run{ID: NewID(), Name: s.name, GitDir: s.gitDir, Machine: MachineID(), Actor: Actor(), StartedAt: time.Now().UTC()}
}

func (s *Store) read() error {
	st, err := s.load()
	s.st = st
	return err
}

// load reads the state file without touching the Store's view of it. A
// missing file is an empty state.
func (s *Store) load() (state, error) {
	st := state{Runs: map[string]*Run{}}
	b, err := os.ReadFile(filepath.Join(s.dir, "state.json"))
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return st, fmt.Errorf("state file %s: %w", filepath.Join(s.dir, "state.json"), err)
	}
	if st.Version > stateVersion {
		return st, fmt.Errorf("state file %s is version %d; this bops understands up to %d, so upgrade it", filepath.Join(s.dir, "state.json"), st.Version, stateVersion)
	}
	if st.Runs == nil {
		st.Runs = map[string]*Run{}
	}
	for key, r := range st.Runs {
		if r == nil { // a run written as null holds nothing: read it as absent
			delete(st.Runs, key)
		}
	}
	return st, nil
}

// write replaces the state file atomically. The lock must be held.
func (s *Store) write() error {
	if s.readOnly {
		return ErrReadOnly
	}
	s.st.Version = stateVersion
	b, err := json.MarshalIndent(s.st, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(s.dir, "state.json.tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	// On Windows a rename onto a file another process has open for reading
	// fails until it closes it, which takes milliseconds; retry briefly.
	var err2 error
	for try := 0; try < renameTries; try++ {
		if err2 = os.Rename(tmp, filepath.Join(s.dir, "state.json")); err2 == nil || runtime.GOOS != "windows" {
			return err2
		}
		time.Sleep(20 * time.Millisecond)
	}
	return err2
}

const renameTries = 10

// lock takes the clone's write lock. A lock left by a crashed process is
// broken after lockStale. Two waiters that both break the same stale lock
// can, in a very narrow window, both proceed.
func (s *Store) lock() error { return s.lockWithin(lockWait) }

// lockWithin is lock waiting at most wait; with 0 it tries once.
func (s *Store) lockWithin(wait time.Duration) error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(s.dir, "lock")
	deadline := time.Now().Add(wait)
	for {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			s.token = fmt.Sprintf("%d %s\n", os.Getpid(), NewID())
			_, werr := f.WriteString(s.token)
			if cerr := f.Close(); werr == nil {
				werr = cerr
			}
			if werr != nil {
				_ = os.Remove(path)
				return werr
			}
			s.locked = true
			return nil
		}
		if !errors.Is(err, os.ErrExist) {
			return err
		}
		if info, statErr := os.Stat(path); statErr == nil && time.Since(info.ModTime()) > lockStale {
			aside := path + "." + NewID()
			if os.Rename(path, aside) == nil {
				_ = os.Remove(aside)
			}
			continue
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("another bops process holds the state lock %s", path)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Close releases the write lock if this Store still owns it. A lock broken
// as abandoned may since have been taken by another process.
func (s *Store) Close() {
	if !s.locked {
		return
	}
	s.locked = false
	path := filepath.Join(s.dir, "lock")
	if b, err := os.ReadFile(path); err == nil && string(b) == s.token {
		_ = os.Remove(path)
	}
}

// update applies fn to the freshest state and writes it, taking the lock only
// for that long, so a command never holds it across a network call. A Store
// opened with Write already holds the lock and keeps it.
func (s *Store) update(fn func()) error {
	if s.readOnly {
		return ErrReadOnly
	}
	if !s.locked {
		if err := s.lock(); err != nil {
			return err
		}
		defer s.Close()
		if err := s.refresh(); err != nil {
			return err
		}
	}
	fn()
	return s.write()
}

// Refresh re-reads the state file, keeping the run this Store hands out.
// A command calls it once it holds a bead's lock (LockBead), so what it then
// reads of that bead is current and stays so until it lets go.
func (s *Store) Refresh() error { return s.refresh() }

// refresh re-reads the file while keeping s.run the same pointer, because
// callers hold it. Pool, caps and actor are per-process overrides and stay.
func (s *Store) refresh() error {
	if err := s.read(); err != nil {
		return err
	}
	if s.run == nil {
		return nil
	}
	if fresh := s.st.Runs[s.key]; fresh != nil {
		pool, caps, actor, gitDir := s.run.Pool, s.run.Caps, s.run.Actor, s.run.GitDir
		*s.run = *fresh
		s.run.Pool, s.run.Caps, s.run.Actor = pool, caps, actor
		if gitDir != "" {
			s.run.GitDir = gitDir // what Open learned of this worktree outlasts a re-read of an older file
		}
		if s.machine != "" {
			s.run.Machine = s.machine
		}
	}
	s.st.Runs[s.key] = s.run
	return nil
}

// holder returns the run whose journal has id, preferring this worktree's,
// so a stranded hold can be finished from any worktree of the clone. While
// id is pinned (Pin) it is the pinned run's journal.
func (s *Store) holder(id string) *Run {
	return s.holderOf("", id)
}

// Pin makes every journal call on id (Entry, HolderRun, Intend, Confirm,
// Abandon, IntendDelete and the Set calls given no run) act on run's hold
// of it, a run id, until the returned function is called: a command that
// found the hold it acts on (a stranded worktree's, beside a live sibling's
// hold of the same bead) settles and writes that hold, never whichever run's
// hold of the bead holder would find first (bops-1005). A pinned run that
// holds no id is still its journal, so a write lands there, as holder lands
// one on this run's. "" pins nothing. The caller holds the bead's lock.
func (s *Store) Pin(run, id string) (unpin func()) {
	if run == "" {
		return func() {}
	}
	if s.pins == nil {
		s.pins = map[string]string{}
	}
	prev, had := s.pins[id]
	s.pins[id] = run
	return func() {
		if had {
			s.pins[id] = prev
		} else {
			delete(s.pins, id)
		}
	}
}

// runByID is the run of this clone with id, or an empty journal when none
// is, so a write finds nothing to change.
func (s *Store) runByID(id string) *Run {
	if s.run != nil && s.run.ID == id {
		return s.run
	}
	for _, r := range s.st.Runs {
		if r != nil && r.ID == id {
			return r
		}
	}
	return &Run{}
}

// holderOf is holder for the hold of id that run (a run id) has: with two
// runs of this clone holding id, a stranded hold and a live sibling's, the
// one a command found and acts on, not whichever holder picks. "" is any
// run's, as holder, or the pinned run's while id is pinned. When run holds
// no id it is an empty journal, so a write finds nothing to change.
func (s *Store) holderOf(run, id string) *Run {
	if run == "" && s.pins[id] != "" {
		return s.runByID(s.pins[id])
	}
	if run != "" {
		if _, ok := s.run.Held[id]; ok && s.run.ID == run {
			return s.run
		}
		for _, r := range s.st.Runs {
			if _, ok := r.Held[id]; ok && r.ID == run {
				return r
			}
		}
		return &Run{}
	}
	if _, ok := s.run.Held[id]; ok {
		return s.run
	}
	// In key order, not map order: with two other runs holding id, every
	// call picks the same one, so Entry and HolderRun name one hold
	// (bops-z6k5).
	keys := make([]string, 0, len(s.st.Runs))
	for k := range s.st.Runs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if r := s.st.Runs[k]; r != nil {
			if _, ok := r.Held[id]; ok {
				return r
			}
		}
	}
	return s.run
}

// confirmedAt is holder for the hold of id confirmed at sha with no other
// write in flight (Entry.At and its sha): while id is pinned, the pinned
// run's only; otherwise this run's if it is, else another run's that is, in
// key order. A hold that only intends sha is passed over for one confirmed
// there (bops-1005). When no run's is it is an empty journal, so a write
// finds nothing to change. "" is any run's, as holder.
func (s *Store) confirmedAt(id, sha string) *Run {
	if sha == "" {
		return s.holder(id)
	}
	at := func(r *Run) bool {
		e, ok := r.Held[id]
		return ok && e.SHA == sha && e.At(sha)
	}
	if s.pins[id] != "" {
		if r := s.holder(id); at(r) {
			return r
		}
		return &Run{}
	}
	if at(s.run) {
		return s.run
	}
	keys := make([]string, 0, len(s.st.Runs))
	for k := range s.st.Runs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if r := s.st.Runs[k]; r != nil && at(r) {
			return r
		}
	}
	return &Run{}
}

func (r *Run) put(id string, e Entry) {
	if r.Held == nil {
		r.Held = Held{}
	}
	r.Held[id] = e
}

// Entry returns the journal entry for id from the last state read.
func (s *Store) Entry(id string) (Entry, bool) {
	e, ok := s.holder(id).Held[id]
	return e, ok
}

// HolderRun is the id of the run whose entry Entry returns for id, or ""
// when no run of this clone holds id. A claim ref write by one run of the
// clone is journalled on the hold another run has of the bead when the
// writer has none (holder), so this is the hold's run, not always the
// writer's.
func (s *Store) HolderRun(id string) string {
	r := s.holder(id)
	if _, ok := r.Held[id]; !ok {
		return ""
	}
	return r.ID
}

// OnThisMachine reports whether a claim ref naming run and machine was
// written on this machine, as this clone's state shows it: run is one of
// this clone's runs, machine is the name a run of this clone was recorded
// under, or machine is one of this machine's own names (IsThisMachine: its
// id, or a hostname it has had). A run's machine was fixed when the run was
// created, and before the machine id (bops-3y72) it was BOPS_MACHINE or the
// hostname, so after a hostname change (macOS adds -2, -3 after a name clash
// on the network) two runs of one clone can carry different names; the state
// file is on this host whatever they say (bops-z6k5). A run of another clone
// on this machine is told apart by its machine name, which the machine id
// makes the same for every clone.
func (s *Store) OnThisMachine(run, machine string) bool {
	if IsThisMachine(machine) {
		return true
	}
	runs := []*Run{s.run}
	for _, r := range s.st.Runs {
		runs = append(runs, r)
	}
	for _, r := range runs {
		if r == nil {
			continue
		}
		if run != "" && r.ID == run || machine != "" && r.Machine == machine {
			return true
		}
	}
	return false
}

// Intend records a ref write before it is pushed. A bead this run already
// confirmed stays held, because the old sha is still its claim if the push
// never landed.
func (s *Store) Intend(id, sha string) error {
	return s.update(func() {
		r := s.holder(id)
		e, ok := r.Held[id]
		// A write that starts a claim (a new hold, one over a given hold, or
		// another run of this clone taking the hold over) stamps its time,
		// pending until that write is confirmed (Entry.ClaimedAt). Any other
		// write (the claim's own refresh or landing) drops a pending stamp.
		e.PendingClaimAt, e.PendingClaimSHA, e.Refreshing = "", "", false // only IntendRefresh sets it
		if !ok {
			e = Entry{Phase: PhasePushing}
		}
		if !ok || e.Given() || r != s.run {
			e.PendingClaimAt, e.PendingClaimSHA = s.claimStamp(), sha
		}
		e.Intended = sha
		r.put(id, e)
	})
}

// IntendRefresh is Intend for the refresh of a given hold's ref (a release
// waiting on its ledger push or ref delete): its Confirm keeps the hold
// given away, at the new sha, instead of taking the write for a new claim.
// A hold that is not given away is Intend's.
func (s *Store) IntendRefresh(id, sha string) error {
	return s.update(func() {
		r := s.holder(id)
		e, ok := r.Held[id]
		e.PendingClaimAt, e.PendingClaimSHA, e.Refreshing = "", "", false
		if !ok {
			e = Entry{Phase: PhasePushing}
		}
		if e.Given() && e.SHA != "" {
			e.Refreshing = true
		} else if !ok || e.Given() || r != s.run { // as Intend
			e.PendingClaimAt, e.PendingClaimSHA = s.claimStamp(), sha
		}
		e.Intended = sha
		r.put(id, e)
	})
}

// Confirm records that the remote ref now holds sha, a write that is not a
// landing: a claim, a refresh, or a takeover (reap, claim --force). It drops
// a done release's write-ahead (ReleaseRun, ReleaseOp, ReleaseSHA), which
// only a landing keeps (ConfirmLanding), so a hold a takeover left live never
// carries the old release's record whether or not the release that follows
// finishes.
func (s *Store) Confirm(id, sha string) error { return s.confirm(id, sha, false) }

// ConfirmLanding is Confirm for the write of a landing ref (a release
// --reason done's), which keeps a done release's write-ahead recorded over
// the sha it replaces: the record is that release's, and markLanding and
// landingReleaser read it from the landing.
func (s *Store) ConfirmLanding(id, sha string) error { return s.confirm(id, sha, true) }

func (s *Store) confirm(id, sha string, landing bool) error {
	return s.update(func() {
		r := s.holder(id)
		e, held := r.Held[id]
		if held && e.Refreshing && e.Given() && sha != "" && e.Intended == sha {
			// The refresh of a given hold's ref (IntendRefresh): still the
			// release or delete it waits on, now at the new sha, which the
			// records of it that named the old sha follow.
			old := e.SHA
			if e.ReleaseSHA == old {
				e.ReleaseSHA = sha
			}
			if e.DeleteSHA == old {
				e.DeleteSHA = sha
			}
			e.SHA, e.Intended, e.Refreshing = sha, "", false
			e.PendingClaimAt, e.PendingClaimSHA = "", ""
			r.put(id, e)
			return
		}
		// A write that starts a claim takes the time Intend stamped for it,
		// before its push; with none (a write journaled by a bops before
		// claimed_at) its time is unknown, not this confirm's, which may be a
		// sync adopting the write long after. A later write on the same
		// claim, or Settle adopting a sibling run's own refresh, carries a
		// stamp good for the sha it replaces.
		startsClaim := sha != "" && e.PendingClaimSHA == sha && e.PendingClaimAt != ""
		switch {
		case sha == "":
		case startsClaim:
			e.ClaimedAt, e.ClaimedSHA = e.PendingClaimAt, sha
		case !held || (e.Phase == PhasePushing && e.SHA == "") || e.Given():
			e.ClaimedAt, e.ClaimedSHA = "", ""
		case e.ClaimedSHA != "" && e.ClaimedSHA == e.SHA:
			e.ClaimedSHA = sha
		}
		e.PendingClaimAt, e.PendingClaimSHA = "", ""
		// A confirmed write supersedes a delete that never finished: the ref
		// is this claim now, and sync must not go on to delete it. What a
		// given hold recorded of its release goes with it; a done release's
		// write-ahead stays only for a landing write (ConfirmLanding), which
		// is its own. Any other write (a takeover, a refresh) drops it, so a
		// live held claim never carries it. A landing keeps it only while it
		// replaces the sha the record was made over: a write over any later
		// sha is not its landing, and one with no sha recorded (a bops
		// before release_sha, which drops it) is not tied to one.
		if e.Given() {
			e.Claim = "" // a new claim, which writes its own bops:claimed comment
		}
		// A hold takes its claim id when its claim is confirmed, not when
		// its comment is first written (ClaimNonce), so a hold whose display
		// is owed already has the id a later drop records (Run.Drop).
		if startsClaim && e.Claim == "" && r == s.run {
			e.Claim = newNonce()
		}
		if startsClaim || !held || e.Given() {
			delete(r.Unwritten, id) // a new hold: the last drop's marker is stale
			delete(s.run.Unwritten, id)
		}
		if e.Given() || !landing || e.ReleaseSHA != e.SHA {
			e.ReleaseRun, e.ReleaseOp, e.ReleaseSHA = "", "", ""
		}
		// A release's write-ahead is good for its own sha only: the hold's own
		// refresh (confirmed by its run, or adopted by Settle in a sibling's)
		// carries one current at the sha replaced to the new one; a write
		// that starts a claim (a takeover, stamped by its Intend) or one over
		// a sha it is stale at drops it.
		switch {
		case !startsClaim && e.PartEvent != "" && e.PartSHA == e.SHA && e.LedgerPending && !e.Given():
			e.PartSHA = sha
		case e.PartSHA != sha:
			e.clearPart()
		}
		e.SHA, e.Intended, e.Phase, e.DeletePending, e.ReleasePending, e.Refreshing = sha, "", PhaseHeld, false, false, false
		e.ReleaseComment = ""
		e.DeleteRun, e.DeleteSHA = "", ""
		if r != s.run {
			// Another run of this clone took the bead over (claim --force,
			// reap): the hold's resume is not this claim's.
			e.Resumed = ""
		}
		r.put(id, e)
	})
}

// Abandon records that an intended write did not land. An entry that was
// never confirmed goes with it.
func (s *Store) Abandon(id string) error {
	return s.update(func() { abandonIn(s.holder(id), id) })
}

// AbandonAt is Abandon for the write of sha only: the hold of id whose write
// in flight is sha (holder's first, then any run's in key order), as DropAt
// compares, so a write that lost does not clear another write journalled
// on the same hold since, such as a sibling run's claim --force (bops-1005).
// While id is pinned (Pin) it is the pinned run's hold only. No hold
// intending sha changes nothing. "" is holder's, as Abandon.
func (s *Store) AbandonAt(id, sha string) error {
	if sha == "" {
		return s.Abandon(id)
	}
	return s.update(func() {
		intends := func(r *Run) bool {
			e, ok := r.Held[id]
			return ok && e.Intended == sha
		}
		if r := s.holder(id); intends(r) {
			abandonIn(r, id)
			return
		}
		if s.pins[id] != "" {
			return
		}
		keys := make([]string, 0, len(s.st.Runs))
		for k := range s.st.Runs {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if r := s.st.Runs[k]; r != nil && intends(r) {
				abandonIn(r, id)
				return
			}
		}
	})
}

// abandonIn is Abandon on r's hold of id.
func abandonIn(r *Run, id string) {
	e, ok := r.Held[id]
	if !ok {
		return
	}
	if e.Phase == PhasePushing {
		delete(r.Held, id)
		return
	}
	// The write did not land: a time it stamped is no claim's, and the
	// standing claim keeps its own.
	e.Intended, e.PendingClaimAt, e.PendingClaimSHA, e.Refreshing = "", "", "", false
	r.Held[id] = e
}

// IntendDelete records that this run is deleting the ref of id at sha, on
// the hold of id confirmed at sha with no other write in flight
// (confirmedAt; "" is any run's, as holder), naming that hold's run and sha
// (DeleteRun, DeleteSHA) so sync finishes the delete for that hold only.
// Deleting a ref this clone holds no such entry for, as sweep does, records
// nothing: a hold at another sha, or one that only intends sha, is not the
// claim the delete leases on, and sync, which finishes a delete pending
// leased on the hold's confirmed sha, must not go on to delete it.
func (s *Store) IntendDelete(id, sha string) error {
	return s.update(func() {
		r := s.confirmedAt(id, sha)
		if e, ok := r.Held[id]; ok && (sha == "" || e.SHA == sha) {
			if !e.Given() { // not a done release: drop a done release's write-ahead
				e.ReleaseRun, e.ReleaseOp, e.ReleaseSHA = "", "", ""
			}
			e.clearPart()
			e.DeletePending = true
			e.DeleteRun, e.DeleteSHA = r.ID, e.SHA
			r.Held[id] = e
		}
	})
}

// ClearReleasePendingOf clears the release_pending of holder's hold of id
// (holderOf; "" is any run's) with its record: a release pending no release
// of the hold recorded (Entry.ReleaseOwn), which is not finished, leaves
// the hold a claim and its ref in place (bops-1005). The release's display
// may be on this machine's ledger, unpushed, so the hold is marked ledger
// pending in the same write: the next ledger push shows its claim again
// first (a release stopped part way, supersedeMootReleases) rather than
// publish that release over a claim whose ref is kept (bops-0xta). A
// part-way release's record goes too: that release is not to be finished.
func (s *Store) ClearReleasePendingOf(holder, id string) error {
	return s.update(func() {
		r := s.holderOf(holder, id)
		if e, ok := r.Held[id]; ok {
			e.ReleasePending = false
			e.ReleaseRun, e.ReleaseOp, e.ReleaseSHA = "", "", ""
			e.ReleaseComment = ""
			e.LedgerPending = true
			e.clearPart()
			r.Held[id] = e
		}
	})
}

// ClearDeletePendingOf clears the delete_pending of holder's hold of id
// (holderOf; "" is any run's) with its record: a delete no release of the
// hold recorded (Entry.DeleteOwn), which is not finished, leaves the hold
// a claim again.
func (s *Store) ClearDeletePendingOf(holder, id string) error {
	return s.update(func() {
		r := s.holderOf(holder, id)
		if e, ok := r.Held[id]; ok {
			e.DeletePending, e.DeleteRun, e.DeleteSHA = false, "", ""
			r.Held[id] = e
		}
	})
}

// SetLedgerPending records whether the ledger display still needs writing.
// A display no longer owed owes no resumed= annotation either.
func (s *Store) SetLedgerPending(id string, pending bool) error {
	return s.SetLedgerPendingOf("", id, pending)
}

// SetLedgerPendingOf is SetLedgerPending on holder's hold of id only
// (holderOf): "" is any run's, as SetLedgerPending.
func (s *Store) SetLedgerPendingOf(holder, id string, pending bool) error {
	return s.update(func() {
		r := s.holderOf(holder, id)
		if e, ok := r.Held[id]; ok {
			e.LedgerPending = pending
			if !pending {
				e.Resumed = ""
				e.clearPart() // the claim is shown again, or the release whole
			}
			r.Held[id] = e
		}
	})
}

// SetPartReleaseOf is a release other than done's write-ahead, before its
// display's two writes (the update, then the bops:released comment), on
// holder's hold of id only (holderOf; "" is any run's): ledger_pending, with
// the release's event line and the hold's sha (PartRelease), in one write.
// SetReleasePendingOf clears it once the display is whole, and
// SetLedgerPendingOf(false) once the claim is shown again.
func (s *Store) SetPartReleaseOf(holder, id, event string) error {
	found := false
	err := s.update(func() {
		r := s.holderOf(holder, id)
		if e, ok := r.Held[id]; ok {
			found = true
			e.LedgerPending = true
			e.PartEvent, e.PartSHA = event, e.SHA
			r.Held[id] = e
		}
	})
	if err == nil && !found {
		err = fmt.Errorf("no hold of %s to record a release on", id)
	}
	return err
}

// ClaimNonce returns the claim id of run's hold of id (Entry.Claim), first
// recording a new one if the hold has none, so the claim's bops:claimed
// comment carries it and a retry of that comment finds it again. "" when
// run does not hold id in this clone: such a comment carries none.
func (s *Store) ClaimNonce(id, run string) (string, error) {
	if r := s.holder(id); r.ID != run {
		return "", nil // not run's hold: nothing to record
	} else if e, ok := r.Held[id]; !ok {
		return "", nil
	} else if e.Claim != "" {
		return e.Claim, nil // recorded already: nothing to write
	}
	var nonce string
	err := s.update(func() {
		r := s.holder(id)
		e, ok := r.Held[id]
		if !ok || r.ID != run {
			return
		}
		if e.Claim == "" {
			e.Claim = newNonce()
			r.Held[id] = e
		}
		nonce = e.Claim
	})
	return nonce, err
}

// newNonce is a short random claim id: 12 hex digits.
func newNonce() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// ErrNoHold is SetResumeHeld's failure when no run of this clone holds the
// bead: a failed state read is a different error, so a caller can tell a
// bead nothing here finishes from a write that failed.
var ErrNoHold = errors.New("no hold of the bead in this clone's journal")

// SetResumeHeld marks id's hold as a claim --resume that holds the bead
// after ledger_conflict, its display owed with resumed=<run> (Entry.Resumed).
// It fails with ErrNoHold when the journal has no hold of id.
func (s *Store) SetResumeHeld(id, run string) error {
	found := false
	err := s.update(func() {
		r := s.holder(id)
		if e, ok := r.Held[id]; ok {
			found = true
			e.LedgerPending, e.Resumed = true, run
			r.Held[id] = e
		}
	})
	if err == nil && !found {
		err = fmt.Errorf("no hold of %s to mark resumed: %w", id, ErrNoHold)
	}
	return err
}

// SetReleasePending records whether a release of id waits on its ledger push.
// Marking a release pending on a hold not given away also clears its
// ledger_pending in the same write: the release's display is written whole
// by then. Marking a bead no run here holds is an error: nothing would
// finish it.
func (s *Store) SetReleasePending(id string, pending bool) error {
	return s.SetReleasePendingOf("", id, pending)
}

// SetReleasePendingOf is SetReleasePending on holder's hold of id only
// (holderOf): "" is any run's, as SetReleasePending.
func (s *Store) SetReleasePendingOf(holder, id string, pending bool) error {
	return s.setReleasePending(holder, id, pending, "")
}

// SetReleaseCommentOwedOf is SetReleasePendingOf(holder, id, true) for a
// release other than done whose update landed and whose bops:released comment
// did not: event, the comment's event line, is recorded with it in one write
// (Entry.OwedReleaseComment), so whoever pushes the release writes the
// comment first. ClearReleaseCommentOf clears it once written.
func (s *Store) SetReleaseCommentOwedOf(holder, id, event string) error {
	return s.setReleasePending(holder, id, true, event)
}

// ClearReleaseCommentOf clears the owed comment of holder's hold of id.
func (s *Store) ClearReleaseCommentOf(holder, id string) error {
	return s.update(func() {
		r := s.holderOf(holder, id)
		if e, ok := r.Held[id]; ok {
			e.ReleaseComment = ""
			r.Held[id] = e
		}
	})
}

func (s *Store) setReleasePending(holder, id string, pending bool, comment string) error {
	found := false
	err := s.update(func() {
		r := s.holderOf(holder, id)
		if e, ok := r.Held[id]; ok {
			found = true
			e.ReleaseComment = comment
			if pending && !e.Given() {
				// Not a done release: a done release's write-ahead goes, and
				// the release records the hold's own run and sha in its place,
				// so settle finishes it for this hold only (ReleaseOwn,
				// bops-1005).
				e.ReleaseRun, e.ReleaseOp, e.ReleaseSHA = r.ID, "", e.SHA
				// Its display is written whole: the claim's display, and the
				// release's write-ahead (ledger pending), are owed no more.
				e.LedgerPending = false
			}
			if pending {
				e.clearPart() // given away: no claim's release is owed any more
			}
			e.ReleasePending = pending
			r.Held[id] = e
		}
	})
	if err == nil && !found && pending {
		err = fmt.Errorf("no hold of %s to mark release pending", id)
	}
	return err
}

// SetReleaseOwed marks a release of id as pending, with its ledger display
// still to write, in one write: a release --reason done records this before
// its ledger writes (and sync for one that stopped before it could), so a
// process killed or a write that fails part way leaves a hold sync finishes.
// run and op are the release's, which whoever finishes it writes. For one
// that stopped before it marked the hold, sync and the other commands pass
// the release's write-ahead or the landing commit's run (landingReleaser);
// "" only when that commit names no run fit for an event line, and the
// release is then written as the hold's own run's (owedDoneBy).
func (s *Store) SetReleaseOwed(id, run, op string) error {
	return s.SetReleaseOwedOf("", id, run, op)
}

// SetReleaseOwedOf is SetReleaseOwed on holder's hold of id only
// (holderOf): "" is any run's, as SetReleaseOwed.
func (s *Store) SetReleaseOwedOf(holder, id, run, op string) error {
	found := false
	err := s.update(func() {
		r := s.holderOf(holder, id)
		if e, ok := r.Held[id]; ok {
			found = true
			e.ReleasePending, e.LedgerPending = true, true
			e.ReleaseRun, e.ReleaseOp, e.ReleaseSHA = run, op, ""
			e.Resumed = "" // the hold has landed: its display is the release's
			r.Held[id] = e
		}
	})
	if err == nil && !found {
		err = fmt.Errorf("no hold of %s to mark release pending", id)
	}
	return err
}

// SetReleaseIntent records, on id's hold, the run and op of a release
// --reason done before its ref goes landing (write-ahead): one killed before
// it marks the hold owed (SetReleaseOwed) is then finished as that release,
// not as the hold's own run's. It records the hold's sha with it
// (ReleaseSHA) and marks nothing pending. A confirmed landing write over
// that sha keeps it (ConfirmLanding), any other confirmed write drops it
// (Confirm), and so does a landing over a later sha; SetReleaseOwed
// replaces it, and a release that is not a done one (SetReleasePending,
// IntendDelete) drops it.
func (s *Store) SetReleaseIntent(id, run, op string) error {
	found := false
	err := s.update(func() {
		r := s.holder(id)
		if e, ok := r.Held[id]; ok {
			found = true
			e.ReleaseRun, e.ReleaseOp, e.ReleaseSHA = run, op, e.SHA
			r.Held[id] = e
		}
	})
	if err == nil && !found {
		err = fmt.Errorf("no hold of %s to record a release on", id)
	}
	return err
}

// Drop forgets id for every run in this clone.
func (s *Store) Drop(id string) error {
	return s.update(func() { s.DropHold(id) })
}

// DropAt forgets id for every run whose hold of it is at sha (Entry.At),
// and leaves a hold at any other sha or with another write in flight: a
// delete the lease refused, as the ref had moved, drops the holds of the
// value it leased on, never a fresh hold of the value that beat it. "" is
// every run's, as Drop.
func (s *Store) DropAt(id, sha string) error {
	if sha == "" {
		return s.Drop(id)
	}
	return s.update(func() {
		for _, r := range s.st.Runs {
			if e, ok := r.Held[id]; ok && e.At(sha) {
				r.Drop(id)
			}
		}
	})
}

// DropOf forgets id for holder (a run id) only, so finishing one run's hold
// leaves another run's hold of the same bead. "" is every run's, as Drop.
func (s *Store) DropOf(holder, id string) error {
	if holder == "" {
		return s.Drop(id)
	}
	return s.update(func() { s.holderOf(holder, id).Drop(id) })
}

// Matches reports whether run's journal, as this Store last read the file,
// has expect for id. It reads and writes nothing: the caller has just taken
// the bead's lock and re-read the file (Refresh), so what it holds for that
// bead is current and stays so.
func (s *Store) Matches(run, id string, expect Entry) bool {
	for _, r := range s.st.Runs {
		if r.ID == run {
			cur, ok := r.Held[id]
			return ok && cur == expect
		}
	}
	return false
}

// ErrBeadBusy is LockBead's answer when another process holds the bead.
var ErrBeadBusy = errors.New("another bops process on this machine is working on this bead")

// errLockFileReplaced is lockFile's busy answer when the path kept naming a
// new file each time it locked one: something else keeps removing it.
var errLockFileReplaced = fmt.Errorf("%w: its lock file keeps being replaced", ErrBeadBusy)

// ErrBeadLockUnsupported is LockBead's answer when the state directory's file
// system has no file locks (some network and FUSE mounts).
var ErrBeadLockUnsupported = errors.New("the state directory's file system does not support file locks")

// LockBead takes this clone's lock on bead id for as long as the caller works
// on it, network calls included, so two bops processes sharing the clone
// (two worktrees, or two sessions in one checkout, which share its run) never
// write one bead's claim at once (bops-yph). A held lock is ErrBeadBusy:
// when the lock is busy it waits only for any prune holding the prune gate,
// up to pruneGateWait, and tries once more, so a prune that has the file
// locked for a moment is not taken for a holder; once a wait runs out (a
// stopped prune), later calls in this process do not wait until the gate
// is free. The operating system releases
// it when the process exits, so a crash leaves nothing to clean up. Call the
// returned function to release it.
//
// The file is named by a digest of the id, so every name is short and plain:
// no id is a device name on Windows (nul, con), too long for the file
// system, or shares a file with another that differs only in case.
func (s *Store) LockBead(id string) (func(), error) {
	if id == "" {
		return nil, errors.New("an empty bead id cannot name a lock file")
	}
	path := beadLockPath(s.dir, id)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	release, err := lockFile(path)
	if !errors.Is(err, ErrBeadBusy) || errors.Is(err, errLockFileReplaced) {
		return release, err
	}
	// A prune locks each file it may remove for a moment, which is not
	// another bops process working on the bead, yet gc, sweep and sync try a
	// bead once and would defer it. Wait for any prune to finish and look
	// again: with the gate held shared no prune holds a bead's file, so busy
	// now is a real holder.
	wait := pruneGateWait
	if s.pruneStuck.Load() {
		wait = 0
	}
	done, ok := shareAfterPrune(s.dir, wait)
	s.pruneStuck.Store(!ok)
	if !ok {
		return nil, err
	}
	defer done()
	return lockFile(path)
}

// pruneGateWait bounds how long a busy LockBead waits for a prune to finish.
// A prune locks only files, and briefly, so this is ample unless the pruning
// process is stopped; LockBead then answers busy, as it did before the gate.
// Tests shorten it.
var pruneGateWait = 500 * time.Millisecond

// beadLockPath is the lock file for bead id in the state directory dir.
func beadLockPath(dir, id string) string {
	sum := sha256.Sum256([]byte(id))
	return filepath.Join(dir, "beads", hex.EncodeToString(sum[:16])+".lock")
}

// beadLockName matches the names beadLockPath gives, so a prune touches
// nothing else in the directory.
var beadLockName = regexp.MustCompile(`^[0-9a-f]{32}\.lock$`)

// PruneBeadLocks removes the lock files of beads no run in this clone holds,
// which would otherwise pile up, one per bead ever touched (bops-exb). It
// never waits: a file another process has locked is left for a later prune,
// and so is a file it meets while a busy LockBead is looking again.
// It removes a file only while holding its lock, and LockBead re-checks after
// locking that its path still names the file it locked, so no two processes
// of this version hold one bead's lock on two files. An older bops does not
// re-check, so a prune runs only once the state file on disk carries this
// version, which that bops refuses; a read-only command's stamp can be
// skipped, so the file itself is checked. It reads the file afresh and leaves
// the Store's view alone. On Windows it removes nothing (see pruneLockFile
// there). It returns how many files it removed, and the first error any file
// gave.
func (s *Store) PruneBeadLocks() (int, error) {
	st, err := s.load()
	if err != nil {
		return 0, err
	}
	if st.Version != stateVersion {
		return 0, nil
	}
	keep := map[string]bool{}
	for _, r := range st.Runs {
		for id := range r.Held {
			keep[filepath.Base(beadLockPath(s.dir, id))] = true
		}
	}
	for id := range s.run.Held { // this process's own, should they be newer
		keep[filepath.Base(beadLockPath(s.dir, id))] = true
	}
	dir := filepath.Join(s.dir, "beads")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	// The gate tells a busy LockBead that its bead may be held only by this
	// prune, so it waits rather than defer the bead. It is held around each
	// file, so that wait is one file's work. A busy gate is a LockBead
	// looking again, or another prune: leave that file to a later prune.
	gate := openPruneGate(s.dir)
	defer gate.close()
	n := 0
	var first error
	for _, e := range entries {
		if keep[e.Name()] || !beadLockName.MatchString(e.Name()) {
			continue
		}
		if !gate.hold() {
			continue
		}
		removed, err := pruneLockFile(filepath.Join(dir, e.Name()))
		gate.release()
		if removed {
			n++
		}
		if err != nil && first == nil {
			first = err
		}
	}
	return n, first
}

// Event is one line of events.jsonl, the local record of what bops did (D21).
type Event struct {
	At      time.Time `json:"at"`
	Run     string    `json:"run"`
	Command string    `json:"command"`
	Bead    string    `json:"bead"`
	Step    string    `json:"step"`
	Outcome string    `json:"outcome"`
	Code    string    `json:"code,omitempty"`
	SHA     string    `json:"sha,omitempty"`
	Detail  string    `json:"detail,omitempty"`
	// WaitedMS and HeldMS time a command's bead lock (step bead_lock): how
	// long it waited for the lock and how long it then held it (bops-7uu).
	// They are set only on those lines, where 0 is a real value.
	WaitedMS *int64 `json:"waited_ms,omitempty"`
	HeldMS   *int64 `json:"held_ms,omitempty"`
	// Tries is how many push tries a ledger_push line's push made (each
	// after the first pulls first); 0, and omitted, when it made none.
	Tries int `json:"tries,omitempty"`
}

// eventsMax is the size at which events.jsonl is rotated to one old copy.
const eventsMax = 1 << 20

// rotate moves a full events.jsonl to events.jsonl.1. Two processes that
// both found it full would otherwise both rename it, the second moving the
// first's fresh file over the old copy and losing it, so it rotates under its
// own operating-system lock and re-checks the size there (bops-qef). It never
// waits: a process that holds the lock is rotating, and Log appends to
// whichever file it finds. A lock it cannot take for any other reason (a file
// system with no locks, an events.lock it cannot open) leaves it rotating
// unserialized, as before, rather than letting the file grow without end.
func (s *Store) rotate(path string) {
	beforeRotate()
	release, err := lockFile(filepath.Join(s.dir, "events.lock"))
	switch {
	case errors.Is(err, ErrBeadBusy):
		return
	case err != nil: // no lock to be had: rotate unserialized, as before
	default:
		defer release()
	}
	if info, err := os.Stat(path); err == nil && info.Size() >= eventsMax {
		_ = os.Rename(path, path+".1")
	}
}

// beforeRotate runs between Log finding events.jsonl full and rotate taking
// its lock. Tests set it to rotate from another Log in that window; a test
// that does must not run in parallel.
var beforeRotate = func() {}

// Log appends an event. Losing one must never fail the command it describes.
func (s *Store) Log(ev Event) {
	path := filepath.Join(s.dir, "events.jsonl")
	if info, err := os.Stat(path); err == nil && info.Size() >= eventsMax {
		s.rotate(path)
	}
	b, err := json.Marshal(ev)
	if err != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(b, '\n'))
}

// Run returns the run this Store acts as: the worktree's own, or BOPS_RUN's.
func (s *Store) Run() *Run { return s.run }

// Worktree is the root of the worktree this Store's run belongs to.
func (s *Store) Worktree() string { return s.worktree }

// Dir is the directory that holds this clone's run state (state.json).
func (s *Store) Dir() string { return s.dir }

// Holds lists every bead held by any run in this clone, ordered by bead id.
//
// A hold is stranded when its worktree's path is gone and git no longer lists
// a worktree with the git directory the run recorded (Run.GitDir): a worktree
// that was moved is gone from its old path but still listed, and its run is
// alive. Where git cannot list the clone's worktrees, such a hold is not
// stranded and a warning says so, so no live run's hold is dropped on a guess.
func (s *Store) Holds() []Hold {
	out := []Hold{}
	for key, r := range s.st.Runs {
		worktree := keyWorktree(key)
		_, err := os.Stat(worktree)
		gone := errors.Is(err, os.ErrNotExist)
		if gone && r.GitDir != "" && len(r.Held) > 0 {
			listed, listErr := s.listedGitDirs()
			if listErr != nil || listed[canonDir(r.GitDir)] {
				gone = false
			}
		}
		for id, e := range r.Held {
			out = append(out, Hold{ID: id, Run: r.ID, Actor: r.Actor, Worktree: worktree, Name: keyName(key), Stranded: gone, Entry: e})
		}
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].ID != out[b].ID {
			return out[a].ID < out[b].ID
		}
		return out[a].Worktree < out[b].Worktree
	})
	return out
}

// DropHold forgets id for every run in this clone.
func (s *Store) DropHold(id string) {
	for _, r := range s.st.Runs {
		r.Drop(id)
	}
}

// Save persists the state, removing runs whose worktree is gone and that
// hold nothing. It requires a Store opened with Write.
func (s *Store) Save() error {
	if !s.locked {
		return errors.New("runstate: Save needs a Store opened with Write")
	}
	for key, r := range s.st.Runs {
		if _, err := os.Stat(keyWorktree(key)); errors.Is(err, os.ErrNotExist) && len(r.Held) == 0 {
			delete(s.st.Runs, key)
		}
	}
	return s.write()
}

// Hold records that this run holds id, keeping any journal entry it has.
func (r *Run) Hold(id string) {
	if _, ok := r.Held[id]; !ok {
		r.put(id, Entry{Phase: PhaseHeld})
	}
}

// Drop forgets id.
//
// A hold dropped while its display is owed (ledger_pending) has perhaps never
// had its bops:claimed comment written: the run's newest one on the bead is
// then an earlier hold's, whose ops must not replay. Drop records the hold's
// claim id in Unwritten, so a lookup finds that comment is not the hold's
// (findOp); a new hold of the bead clears it (Confirm).
func (r *Run) Drop(id string) {
	if e, ok := r.Held[id]; ok && e.Claim != "" && e.LedgerPending {
		if r.Unwritten == nil {
			r.Unwritten = map[string]string{}
		}
		r.Unwritten[id] = e.Claim
	}
	delete(r.Held, id)
}

// HeldIDs lists the beads this run holds, in order.
func (r *Run) HeldIDs() []string {
	ids := make([]string, 0, len(r.Held))
	for id := range r.Held {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// Actor resolves the identity written to the ledger: BEADS_ACTOR, then
// git user.name, then the OS user.
func Actor() string {
	if a := os.Getenv("BEADS_ACTOR"); a != "" {
		return a
	}
	if out, err := exec.Command("git", "config", "user.name").Output(); err == nil {
		if s := strings.TrimSpace(string(out)); s != "" {
			return s
		}
	}
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	return "unknown"
}

// BDActor is the actor bd resolves now for a write that names none, which is
// the assignee of `bd update --claim`: BEADS_ACTOR, then git user.name, then
// $USER. Empty when none answers, so a caller does not compare against a
// guess.
func BDActor() string {
	if a := os.Getenv("BEADS_ACTOR"); a != "" {
		return a
	}
	if out, err := exec.Command("git", "config", "user.name").Output(); err == nil {
		if s := strings.TrimSpace(string(out)); s != "" {
			return s
		}
	}
	return os.Getenv("USER")
}

// IsID reports whether s is an identifier as NewID writes it: 26 characters
// of its uppercase Crockford-base32 alphabet, the first at most 7 (the top
// two of its 130 bits are zero). Such ids sort lexically in time order.
func IsID(s string) bool {
	if len(s) != 26 || s[0] < '0' || s[0] > '7' {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !strings.ContainsRune(idAlphabet, rune(s[i])) {
			return false
		}
	}
	return true
}

// IDTime is when an identifier as NewID writes it says it was made: the
// 48-bit milliseconds since the Unix epoch its first ten characters encode.
// ok is false when s is not such an id (see IsID). The time is the maker's
// clock, or whatever a hand-written id claims.
func IDTime(s string) (t time.Time, ok bool) {
	if !IsID(s) {
		return time.Time{}, false
	}
	var ms int64
	for i := 0; i < 10; i++ {
		ms = ms<<5 | int64(strings.IndexByte(idAlphabet, s[i]))
	}
	return time.UnixMilli(ms), true
}

// idAlphabet is the Crockford base32 alphabet NewID writes, in ascending
// byte order.
const idAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// NewID returns a 26-char, time-ordered, Crockford-base32 identifier
// (ULID layout: 48-bit ms timestamp + 80 random bits) with no dependency.
func NewID() string {
	const alphabet = idAlphabet
	var b [16]byte
	ms := uint64(time.Now().UnixMilli())
	for i := 5; i >= 0; i-- {
		b[i] = byte(ms)
		ms >>= 8
	}
	_, _ = rand.Read(b[6:])
	// 128 bits -> 26 base32 chars (130 bits, top 2 bits zero).
	var out [26]byte
	var acc uint32
	var nbits uint
	j := 25
	for i := 15; i >= 0; i-- {
		acc |= uint32(b[i]) << nbits
		nbits += 8
		for nbits >= 5 {
			out[j] = alphabet[acc&31]
			j--
			acc >>= 5
			nbits -= 5
		}
	}
	for j >= 0 {
		out[j] = alphabet[acc&31]
		acc >>= 5
		j--
	}
	return string(out[:])
}
