// Package lock owns the git ref that decides who holds a bead. Every ref write
// follows one protocol, so no command has to repeat it:
//
//	journal the intended sha --> push --> classify --> record the result
//	                                        |
//	                                        +-- a rejection or a missing reply
//	                                            is settled by re-reading the ref
//
// Refnames and the message format stay inside this package. See
// docs/designs/bops-claim-lock-v0.1.0.md.
package lock

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/extremenelson/beads-ops/bops/internal/runstate"
)

// DefaultRemote is the lock remote when Lock.Remote is empty (lock.remote).
const DefaultRemote = "origin"

// ClaimsRoot is the lock remote's namespace of claim refs, one per bead id.
const ClaimsRoot = claimsRoot

const (
	claimsRoot = "refs/bops/claims/"
	seenRoot   = "refs/bops/seen/"
)

// Outcome is the result of a ref write that reached a decision.
type Outcome string

const (
	// Owned means the ref now holds this attempt's commit.
	Owned Outcome = "owned"
	// Lost means someone else changed or removed the ref first.
	Lost Outcome = "lost"
	// Gone means the ref no longer exists.
	Gone Outcome = "gone"
)

// Stable error codes for agents and for events.jsonl.
const (
	CodeBadID           = "bad_id"
	CodeBadMessage      = "bad_message"
	CodeUnreachable     = "unreachable"
	CodeAuth            = "git_auth"
	CodeForgeRefused    = "forge_refused" // the forge named a reason no retry or credential fixes: a disabled or archived repository, an IP allow list
	CodeLockUnsupported = "lock_unsupported"
	CodeContention      = "ref_contention"
	CodeCollision       = "ref_name_collision" // claim ref names differ only in letter case and cannot all be fetched into this clone
	CodeJournal         = "state_write_failed"
	CodeHoldNotRecorded = "hold_not_recorded"
	CodeGit             = "git_failed"
	CodeNoOrigin        = "no_origin"       // the lock remote is missing (named for the default)
	CodeRemoteMismatch  = "remote_mismatch" // the lock remote is not the Dolt remote, or there is none
	CodeBadConfig       = "bad_config"      // .bops.json, the user config file or a BOPS_* variable is invalid
	CodeTooOld          = "bops_too_old"    // this bops is older than min_bops in .bops.json
	CodeLedgerConflict  = "ledger_conflict" // a ledger pull stopped on a merge conflict that needs a person
)

// Error carries a stable code. SHA is set when a ref may remain on the remote
// and a person may have to remove it.
type Error struct {
	Code string
	SHA  string
	Err  error
	// forgeReason marks an unreachable or forge_refused error the forge
	// explained with a reason no credential fixes, so doctor can say what to do.
	forgeReason bool
	// retryAfter is, on unreachable, the seconds the remote named to wait
	// before a retry (waitNamed); 0 when it named none.
	retryAfter int
}

func (e *Error) Error() string {
	if e.SHA != "" {
		return fmt.Sprintf("%s: %v (ref left at %s)", e.Code, e.Err, e.SHA)
	}
	return fmt.Sprintf("%s: %v", e.Code, e.Err)
}

func (e *Error) Unwrap() error { return e.Err }

// CodeOf returns the stable code of err, or "" if it has none.
func CodeOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

// RetryAfterOf returns the seconds err's remote named to wait before a
// retry, or 0 if it named none or err is not unreachable.
func RetryAfterOf(err error) int {
	var e *Error
	if errors.As(err, &e) && e.Code == CodeUnreachable {
		return e.retryAfter
	}
	return 0
}

// Journal records hold state around ref writes. runstate.Store implements it.
type Journal interface {
	Intend(id, sha string) error
	Confirm(id, sha string) error
	Abandon(id string) error
	IntendDelete(id, sha string) error
	Drop(id string) error
	DropAt(id, sha string) error
	Entry(id string) (runstate.Entry, bool)
}

// atAbandoner is a Journal that abandons a write by its sha
// (runstate.Store's AbandonAt): only the hold whose write in flight is that
// sha, so a write that lost never clears another write journalled on the
// same hold since. One that does not is given Abandon.
type atAbandoner interface {
	AbandonAt(id, sha string) error
}

// landingConfirmer is a Journal that confirms the write of a landing ref,
// which keeps a done release's write-ahead that a confirm of any other write
// drops (runstate.Store's ConfirmLanding). One that does not is given Confirm.
type landingConfirmer interface {
	ConfirmLanding(id, sha string) error
}

// confirm records that the remote ref now holds sha. A commit that is a held
// claim (a claim, a refresh, a takeover) or one this clone cannot read is a
// plain Confirm, which drops a done release's write-ahead; only a landing
// commit is ConfirmLanding, which keeps it.
//
// It reads the commit with a background context: Settle has no ctx to pass,
// and the read is one local cat-file.
func (l *Lock) confirm(id, sha string) error {
	if c, ok := l.Journal.(landingConfirmer); ok && l.localMessage(context.Background(), sha).State == StateLanding {
		return c.ConfirmLanding(id, sha)
	}
	return l.Journal.Confirm(id, sha)
}

// abandon records that the write of sha to id's ref did not land.
func (l *Lock) abandon(id, sha string) error {
	if a, ok := l.Journal.(atAbandoner); ok && sha != "" {
		return a.AbandonAt(id, sha)
	}
	return l.Journal.Abandon(id)
}

// Lock performs ref operations for one run.
type Lock struct {
	Git     Git
	Journal Journal
	Run     string
	Actor   string
	Machine string // written to every ref as machine=; claim --resume compares it
	Now     func() time.Time
	Remote  string // git remote that holds the refs; empty means DefaultRemote
}

// remote is the git remote every lock call names.
func (l *Lock) remote() string {
	if l.Remote != "" {
		return l.Remote
	}
	return DefaultRemote
}

// RemoteDown reports whether code is the remote failing every request
// (unreachable, git_auth or forge_refused), so a caller tries no further bead
// against it.
func RemoteDown(code string) bool {
	switch code {
	case CodeUnreachable, CodeAuth, CodeForgeRefused:
		return true
	}
	return false
}

// RemoteName is the git remote the lock uses, for messages.
func (l *Lock) RemoteName() string { return l.remote() }

// Result describes a ref write that reached a decision.
type Result struct {
	Outcome  Outcome
	SHA      string   // the ref's value when Owned
	Gen      int      // the generation written when Owned; 0 if unrecorded
	Holder   *Ref     // who holds it when Lost, if that could be read
	Warnings []string // a failed update of the local seen copy, for example
}

func (l *Lock) now() time.Time {
	if l.Now != nil {
		return l.Now().UTC()
	}
	return time.Now().UTC()
}

var validID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// ValidateID refuses anything that could not be one path segment of a refname.
// Its error shows the id as ShowID does: the id is often ledger or ref text.
func ValidateID(id string) error {
	if !isID(id) {
		return &Error{Code: CodeBadID, Err: fmt.Errorf("%s is not a valid bead id", ShowID(id))}
	}
	return nil
}

func isID(id string) bool {
	return validID.MatchString(id) && !strings.Contains(id, "..") && !strings.HasSuffix(id, ".") && !strings.HasSuffix(id, ".lock")
}

// ShowID is id as a terminal shows it: the id itself when it is a valid bead
// id, else invalid-id: and the id with every byte outside A-Z a-z 0-9 . _ -
// written as \xNN. That form holds no character a POSIX shell or fish
// expands, splits, redirects or quotes on, no byte a terminal acts on, and no
// comma, so it stays one item of a comma list; --only refuses it. Ids come
// from ledger text and ref names anyone with write access can set. Past
// showIDMax bytes it is cut, with ... and the first 32 hex digits of the
// whole id's SHA-256 after, so two long ids that share the first showIDMax
// bytes still show as two ids.
func ShowID(id string) string {
	return ShowText(invalidIDKind, id, isID(id), idSafe)
}

// invalidIDKind is the kind ShowID writes before an invalid id.
const invalidIDKind = "invalid-id"

// idSafe is the runes ShowID writes as they are in an invalid id. They are
// all ASCII, so a cut always keeps exactly showIDMax bytes, as IsShownID
// assumes.
func idSafe(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-'
}

// IsShownID reports whether s is in the form ShowID gives an invalid id, so
// a caller can print it as is rather than escape it again: s decodes to an
// id ShowID shows as s, or to the first showIDMax bytes of one cut, followed
// by showIDCut and showIDSumHex lower-case hex digits. The head is checked by
// running ShowID's own escaping and the cut uses ShowText's constants, so the
// two cannot drift. A cut id's digest cannot be checked without the whole id,
// so any digest of the right form is taken; it only tells long ids apart.
func IsShownID(s string) bool {
	rest, ok := strings.CutPrefix(s, invalidIDKind+":")
	const sumLen = len(showIDCut) + showIDSumHex
	if !ok || len(rest) > len(`\xff`)*showIDMax+sumLen { // longer than any ShowID output
		return false
	}
	if id, ok := unshowID(rest); ok && ShowID(id) == s {
		return true
	}
	if len(rest) < sumLen || !strings.HasPrefix(rest[len(rest)-sumLen:], showIDCut) {
		return false
	}
	head, sum := rest[:len(rest)-sumLen], rest[len(rest)-showIDSumHex:]
	if strings.Trim(sum, "0123456789abcdef") != "" {
		return false
	}
	id, ok := unshowID(head)
	return ok && len(id) == showIDMax && ShowText(invalidIDKind, id, false, idSafe) == invalidIDKind+":"+head
}

// unshowID undoes ShowText's \xNN escapes; ok is false for a backslash that
// does not start one.
func unshowID(s string) (string, bool) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			b.WriteByte(s[i])
			continue
		}
		if i+4 > len(s) || s[i+1] != 'x' {
			return "", false
		}
		v, err := strconv.ParseUint(s[i+2:i+4], 16, 8)
		if err != nil {
			return "", false
		}
		b.WriteByte(byte(v))
		i += 3
	}
	return b.String(), true
}

// ShowText is ref or ledger text of one kind as a terminal shows it, in
// ShowID's form: s itself when ok, else kind, a colon, and s with every rune
// safe refuses, and every byte that is not valid UTF-8, written as \xNN per
// byte, cut past showIDMax bytes as ShowID cuts. safe must refuse the colon,
// the backslash, whitespace and every character a shell or terminal acts on,
// so the escaped form is one word no shell expands or splits.
func ShowText(kind, s string, ok bool, safe func(rune) bool) string {
	if ok {
		return s
	}
	var b strings.Builder
	b.WriteString(kind + ":")
	for i := 0; i < len(s) && i < showIDMax; {
		r, n := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && n <= 1 || !safe(r) {
			fmt.Fprintf(&b, `\x%02x`, s[i])
			i++
			continue
		}
		if i+n > showIDMax {
			break // a safe rune is shown whole or not at all
		}
		b.WriteString(s[i : i+n])
		i += n
	}
	if len(s) > showIDMax {
		sum := sha256.Sum256([]byte(s))
		b.WriteString(showIDCut + hex.EncodeToString(sum[:showIDSumHex/2]))
	}
	return b.String()
}

// showIDMax is how many bytes of an invalid id ShowID, or of any text
// ShowText escapes, shows.
const showIDMax = 128

// showIDCut, then showIDSumHex hex digits of the whole text's SHA-256, follow
// the first showIDMax bytes of text ShowText cuts.
const (
	showIDCut    = "...sha256-"
	showIDSumHex = 32
)

// Acquire creates the ref, succeeding only if it does not exist.
func (l *Lock) Acquire(ctx context.Context, id string) (*Result, error) {
	return l.Replace(ctx, id, "", StateHeld)
}

// Replace writes a new commit to the ref, succeeding only if the ref is still
// at expected. An empty expected means the ref must not exist.
func (l *Lock) Replace(ctx context.Context, id, expected, state string) (*Result, error) {
	return l.replace(ctx, id, expected, state, false)
}

// refreshIntender is a Journal that journals the refresh of a given hold's
// ref (runstate.Store's IntendRefresh), so its confirm keeps the release or
// delete the hold waits on rather than take the write for a new claim.
type refreshIntender interface {
	IntendRefresh(id, sha string) error
}

// Refresh is Replace for the ref of a hold that was released and waits only
// on its ledger push or ref delete: the new commit moves the ref's at, so
// the ref does not go stale, and its confirm keeps the hold given away. A
// journal that cannot tell (no IntendRefresh) is given Replace.
func (l *Lock) Refresh(ctx context.Context, id, expected string) (*Result, error) {
	return l.replace(ctx, id, expected, StateHeld, true)
}

func (l *Lock) replace(ctx context.Context, id, expected, state string, given bool) (*Result, error) {
	if err := ValidateID(id); err != nil {
		return nil, err
	}
	gen, genOK := l.nextGen(ctx, expected)
	sha, err := l.commit(ctx, state, gen)
	if err != nil {
		return nil, err
	}
	intend := l.Journal.Intend
	if ri, ok := l.Journal.(refreshIntender); ok && given {
		intend = ri.IntendRefresh
	}
	if err := intend(id, sha); err != nil {
		return nil, &Error{Code: CodeJournal, Err: err}
	}
	ref := claimsRoot + id
	for attempt := 0; ; attempt++ {
		st, out, pushErr := l.push(ctx, ref, sha, expected)
		if st == pushed {
			return l.won(ctx, id, sha, expected, gen, genOK)
		}
		live, found, err := l.Live(ctx, id)
		if err != nil {
			return nil, err // the outcome is unknown, so the intent stays journaled
		}
		switch {
		case found && live == sha:
			return l.won(ctx, id, sha, expected, gen, genOK) // the reply was lost, not the push
		case found && live == expected:
			return nil, l.failure(out, pushErr) // nothing changed and nobody else wrote
		case found:
			return l.lost(ctx, id, sha)
		case expected != "":
			return l.lost(ctx, id, sha) // the ref this run leased on has been deleted
		case st == noStatus && attempt > 0:
			return nil, l.failure(out, pushErr)
		case attempt == 0:
			continue // a holder may have released between the push and the re-read
		}
		if err := l.abandon(id, sha); err != nil {
			return nil, &Error{Code: CodeJournal, Err: err}
		}
		if hookRejected(out.Stdout) && forgeRefused(out.Stderr) {
			return nil, l.failure(out, pushErr) // the forge's reason, not its ref rules
		}
		return nil, &Error{Code: CodeLockUnsupported, Err: fmt.Errorf("the remote refused %s: %s", ref, Scrub(out.Stdout))}
	}
}

// won records a successful write. If that record cannot be saved a new claim
// would have an owner nobody knows about, so its ref is taken back. genOK is
// false when the replaced commit could not be read, so gen is unrecorded.
func (l *Lock) won(ctx context.Context, id, sha, expected string, gen int, genOK bool) (*Result, error) {
	if err := l.confirm(id, sha); err != nil {
		if expected != "" {
			return nil, &Error{Code: CodeHoldNotRecorded, SHA: sha, Err: err}
		}
		_, _, delErr := l.push(ctx, claimsRoot+id, "", sha)
		if live, found, readErr := l.Live(ctx, id); readErr == nil && (!found || live != sha) && delErr == nil {
			return nil, &Error{Code: CodeHoldNotRecorded, Err: err}
		}
		return nil, &Error{Code: CodeHoldNotRecorded, SHA: sha, Err: err}
	}
	res := &Result{Outcome: Owned, SHA: sha, Gen: gen}
	if !genOK {
		res.Warnings = append(res.Warnings, "claim generation not recorded: the replaced claim's commit could not be read here as a claim, or is at the largest generation")
	}
	if _, err := l.Git.Run(ctx, Cmd{Args: []string{"update-ref", seenRoot + id, sha}}); err != nil {
		res.Warnings = append(res.Warnings, "local seen copy not updated: "+Scrub(err.Error()))
	}
	return res, nil
}

// lost is Lost for the write of sha, which it abandons (that write only).
func (l *Lock) lost(ctx context.Context, id, sha string) (*Result, error) {
	if err := l.abandon(id, sha); err != nil {
		return nil, &Error{Code: CodeJournal, Err: err}
	}
	return l.lostTo(ctx, id)
}

// lostTo is Lost with the ref's holder, if it can be read. It writes no
// journal entry.
func (l *Lock) lostTo(ctx context.Context, id string) (*Result, error) {
	res := &Result{Outcome: Lost}
	ref, err := l.Read(ctx, id)
	if err != nil {
		res.Warnings = append(res.Warnings, "could not read the holder: "+Scrub(err.Error()))
		return res, nil
	}
	res.Holder = ref
	return res, nil
}

// Delete removes the ref, succeeding only if it is still at expected. An
// error leaves delete_pending set on the hold confirmed at expected, so sync
// can finish it. Gone and Lost (the ref is at another sha) drop only the
// holds at expected (DropAt), and Lost abandons nothing, as Delete intends
// no write: a hold of the sha that beat the lease, or a write in flight, is
// another run's claim, which the per-bead file lock does not always keep
// from landing meanwhile.
func (l *Lock) Delete(ctx context.Context, id, expected string) (*Result, error) {
	if err := ValidateID(id); err != nil {
		return nil, err
	}
	if expected == "" {
		// A lease on no value would refuse any ref and then drop every
		// run's hold of the bead as lost.
		return nil, &Error{Code: CodeBadID, Err: errors.New("a ref delete needs the value the ref is leased on")}
	}
	if err := l.Journal.IntendDelete(id, expected); err != nil {
		return nil, &Error{Code: CodeJournal, Err: err}
	}
	st, out, pushErr := l.push(ctx, claimsRoot+id, "", expected)
	if st != pushed {
		live, found, err := l.Live(ctx, id)
		switch {
		case err != nil:
			return nil, err
		case found && live == expected:
			return nil, l.failure(out, pushErr)
		case found:
			if err := l.Journal.DropAt(id, expected); err != nil {
				return nil, &Error{Code: CodeJournal, Err: err}
			}
			return l.lostTo(ctx, id)
		}
	}
	if err := l.Journal.DropAt(id, expected); err != nil {
		return nil, &Error{Code: CodeJournal, Err: err}
	}
	res := &Result{Outcome: Gone}
	if _, err := l.Git.Run(ctx, Cmd{Args: []string{"update-ref", "-d", seenRoot + id}}); err != nil {
		res.Warnings = append(res.Warnings, "local seen copy not removed: "+Scrub(err.Error()))
	}
	return res, nil
}

// DeleteInvalid removes the claim ref named name, a name ValidateID refuses
// (git allows ; $ ` | ( ) ' in ref names), succeeding only if it is still at
// expected: a full object name, as Seen read it. It is the only lock call
// that takes such a name, and only from a ref name Seen listed. The name
// reaches git as part of one argument, never through a shell, and no hold
// or journal entry is written: no bops run holds such a ref. Outcome Gone
// when it is deleted, or already gone from the remote; Lost when the lease
// refused it as the remote's ref is at another sha; a push a server hook or rule refused, or
// one with no answer, is an error naming git's reason.
func (l *Lock) DeleteInvalid(ctx context.Context, name, expected string) (*Result, error) {
	if isID(name) {
		return nil, &Error{Code: CodeBadID, Err: fmt.Errorf("%s is a valid bead id: its ref is not one DeleteInvalid deletes", name)}
	}
	if !fullSHA.MatchString(expected) {
		return nil, &Error{Code: CodeBadID, Err: fmt.Errorf("%s is not a full object name", ShowID(expected))}
	}
	ref := claimsRoot + name
	st, out, pushErr := l.push(ctx, ref, "", expected)
	refused := func(out Output, err error) error {
		if err == nil {
			err = errors.New("the remote refused the delete")
		}
		// git and a forge's hook quote the ref, whose name is text anyone
		// with push access sets: it is shown as ShowID shows it, and the
		// porcelain status line, where git puts a hook's or rule's reason,
		// is kept with the rest.
		out.Stderr = strings.TrimSpace(out.Stderr + "\n" + porcelainLine(out.Stdout, ref))
		out.Stderr = strings.ReplaceAll(out.Stderr, name, ShowID(name)) // one pass: the ref holds the name
		return l.failure(out, err)
	}
	switch {
	case st == rejected && !hookRejected(out.Stdout):
		// The lease failed: moved (Lost), already deleted by someone else,
		// which is what was asked for (Gone), or still at expected, which
		// no lease explains (git's reason).
		ls, err := l.Git.Run(ctx, Cmd{Args: []string{"ls-remote", l.remote(), ref}})
		if err != nil {
			return nil, refused(ls, err)
		}
		for _, line := range strings.Split(ls.Stdout, "\n") {
			if sha, r, ok := strings.Cut(line, "\t"); ok && r == ref {
				if sha == expected {
					return nil, refused(out, pushErr)
				}
				return &Result{Outcome: Lost}, nil
			}
		}
	case st != pushed: // no status, or a hook or protected-ref rule refused it: git's reason, not a lost lease
		return nil, refused(out, pushErr)
	}
	res := &Result{Outcome: Gone}
	if _, err := l.Git.Run(ctx, Cmd{Args: []string{"update-ref", "-d", seenRoot + name}}); err != nil {
		res.Warnings = append(res.Warnings, "local seen copy not removed: "+Scrub(err.Error()))
	}
	return res, nil
}

// porcelainLine is git's --porcelain status line for ref, or "".
func porcelainLine(stdout, ref string) string {
	for _, line := range strings.Split(stdout, "\n") {
		if f := strings.Split(line, "\t"); len(f) >= 3 && strings.HasSuffix(f[1], ":"+ref) {
			return line
		}
	}
	return ""
}

// fullSHA is a full object name: SHA-1 or SHA-256, lowercase hex.
var fullSHA = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// FullSHA reports whether s is a full object name in lowercase hex.
func FullSHA(s string) bool { return fullSHA.MatchString(s) }

// BusyError is what a command reports when another bops process on this
// machine is working on the same bead: ref_contention, to retry when it ends.
func BusyError(id string) error {
	return &Error{Code: CodeContention, Err: fmt.Errorf("another bops process on this machine is working on %s; retry when it finishes", ShowID(id))}
}

// Reconcile settles a journal entry against the ref's current value, so a
// write whose reply never came cannot look like a lost claim.
type Reconcile string

const (
	// Unchanged means there was no write to settle and the ref matches.
	Unchanged Reconcile = "unchanged"
	// Adopted means the intended write did land.
	Adopted Reconcile = "adopted"
	// Kept means the intended write did not land and the old claim stands.
	Kept Reconcile = "kept"
	// Discarded means a write that never landed left nothing to keep.
	Discarded Reconcile = "discarded"
	// Displaced means the ref belongs to someone else or is gone.
	Displaced Reconcile = "displaced"
)

// Settle compares the journal entry for id with live, the ref's current value
// ("" if absent), and updates the journal to match. Displaced entries are left
// for the caller, which reports them. Legacy entries have no ref to compare.
// A live value the entry has, or intends, is still displaced when its commit
// is a held claim naming a run that is neither the hold's nor this Lock's
// (ForeignHeld): the sha alone does not make the claim the hold's
// (bops-z6k5). That check is a local git read (cat-file) with no network,
// so it runs without a caller's context.
func (l *Lock) Settle(id, live string) (Reconcile, error) {
	e, ok := l.Journal.Entry(id)
	if !ok {
		return Discarded, nil
	}
	if live != "" && !e.Legacy() && !e.Given() && (live == e.SHA || live == e.Intended) && l.ForeignHeld(context.Background(), id, live) {
		return Displaced, nil
	}
	var err error
	var out Reconcile
	switch {
	case e.Intended != "" && live == e.Intended:
		out, err = Adopted, l.confirm(id, live)
	case e.Phase == runstate.PhasePushing:
		out, err = Discarded, l.abandon(id, e.Intended)
	case e.Legacy():
		out = Unchanged
	case e.Intended != "" && live == e.SHA:
		out, err = Kept, l.abandon(id, e.Intended)
	case live == e.SHA:
		out = Unchanged
	default:
		out = Displaced
	}
	if err != nil {
		return "", &Error{Code: CodeJournal, Err: err}
	}
	return out, nil
}

// Live returns the ref's value on the remote.
func (l *Lock) Live(ctx context.Context, id string) (sha string, found bool, err error) {
	if err := ValidateID(id); err != nil {
		return "", false, err
	}
	out, runErr := l.Git.Run(ctx, Cmd{Args: []string{"ls-remote", l.remote(), claimsRoot + id}})
	if runErr != nil {
		return "", false, l.failure(out, runErr)
	}
	for _, line := range strings.Split(out.Stdout, "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[1] == claimsRoot+id {
			return f[0], true, nil
		}
	}
	return "", false, nil
}

// LiveMany returns the value of each of ids' refs on the remote in one
// ls-remote, keyed by id; an id whose ref is absent is left out. It is Live for
// a list, for a caller that checks many claims before it pushes any. Every id
// must be valid (ValidateID), or none is read.
func (l *Lock) LiveMany(ctx context.Context, ids []string) (map[string]string, error) {
	args := []string{"ls-remote", l.remote()}
	want := map[string]string{}
	for _, id := range ids {
		if err := ValidateID(id); err != nil {
			return nil, err
		}
		args = append(args, claimsRoot+id)
		want[claimsRoot+id] = id
	}
	if len(ids) == 0 {
		return map[string]string{}, nil
	}
	out, runErr := l.Git.Run(ctx, Cmd{Args: args})
	if runErr != nil {
		return nil, l.failure(out, runErr)
	}
	live := map[string]string{}
	for _, line := range strings.Split(out.Stdout, "\n") {
		if f := strings.Fields(line); len(f) == 2 {
			if id, ok := want[f[1]]; ok {
				live[id] = f[0]
			}
		}
	}
	return live, nil
}

// LocalState is the state a claim commit this clone has records, read from
// the local object store with no network; "" when sha is empty, not here, or
// not a readable claim. It is a hint for which refs are worth reading, never
// an ownership decision: the ref on the remote decides that.
func (l *Lock) LocalState(ctx context.Context, sha string) string {
	return l.localMessage(ctx, sha).State
}

// localMessage is the claim message of the commit sha in the local object
// store, with no network; empty when sha is empty, not here, or not a claim.
func (l *Lock) localMessage(ctx context.Context, sha string) Message {
	if sha == "" || strings.HasPrefix(sha, "-") || l.Git == nil {
		return Message{}
	}
	out, err := l.Git.Run(ctx, Cmd{Args: []string{"cat-file", "commit", sha}})
	if err != nil {
		return Message{}
	}
	_, body, _ := strings.Cut(out.Stdout, "\n\n")
	return ParseMessage(body)
}

// holderRunner is a Journal that names the run whose hold of a bead it
// returns (runstate.Store). One that does not is taken as this Lock's run's.
type holderRunner interface {
	HolderRun(id string) string
}

// ForeignHeld reports whether the commit sha, read locally, is a held claim
// whose run= is neither the run of the journal's hold of id nor this Lock's
// run: another run's claim, though this clone's journal has its sha. A run's
// claim ref write over another run of the clone's hold is journalled on that
// hold (runstate's holder), so a sync or renew from the hold's run would
// otherwise take the sha for its own and refresh it back to its own run
// (bops-z6k5). A landing commit is not judged here: a stranded hold's done
// release is landed by whichever run finishes it. A commit not here, or one
// naming no run, is not foreign: there is nothing to tell by.
func (l *Lock) ForeignHeld(ctx context.Context, id, sha string) bool {
	m := l.localMessage(ctx, sha)
	if m.State != StateHeld || m.Run == "" || m.Run == l.Run {
		return false
	}
	hold := l.Run
	if h, ok := l.Journal.(holderRunner); ok {
		if r := h.HolderRun(id); r != "" {
			hold = r
		}
	}
	return m.Run != hold
}

// Read fetches the ref from the remote and returns it, or nil if it is absent.
func (l *Lock) Read(ctx context.Context, id string) (*Ref, error) {
	if _, found, err := l.Live(ctx, id); err != nil {
		return nil, err
	} else if !found {
		return nil, nil
	}
	spec := "+" + claimsRoot + id + ":" + seenRoot + id
	if out, err := l.Git.Run(ctx, Cmd{Args: []string{"fetch", "--no-tags", l.remote(), spec}}); err != nil {
		if strings.Contains(out.Stderr, "couldn't find remote ref") {
			return nil, nil // deleted between the two calls
		}
		return nil, l.localFailure(out, err)
	}
	refs, err := l.seen(ctx, seenRoot+id)
	if err != nil {
		return nil, err
	}
	for i := range refs {
		if refs[i].ID == id {
			return &refs[i], nil
		}
	}
	return nil, nil
}

// Fetch refreshes the local copy of every claim from the remote. When the
// fetch fails because claim ref names that differ only in letter case collide
// in this clone's loose refs (a case-insensitive filesystem, or names NTFS
// refuses), it fails with CodeCollision, naming them; FetchPartial fetches
// the rest.
func (l *Lock) Fetch(ctx context.Context) error {
	spec := "+" + claimsRoot + "*:" + seenRoot + "*"
	if out, err := l.Git.Run(ctx, Cmd{Args: []string{"fetch", "--no-tags", "--prune", l.remote(), spec}}); err != nil {
		if c := l.collision(ctx, out); c != nil {
			return c
		}
		return l.localFailure(out, err)
	}
	return nil
}

// FetchPartial is Fetch for a remote holding claim refs whose names differ
// only in letter case: it fetches every claim ref but the extra one of each
// such group (a valid bead id's is kept before an invalid name, then the
// first in byte order), so no two collide locally. It returns every member of
// every such group, kept or not, each with its name and sha from the remote
// and no message, which the local copy may not hold: a person removes an
// invalid one with DeleteInvalid by that sha, which needs no local copy. With
// no such group on the remote it is Fetch and returns none.
func (l *Lock) FetchPartial(ctx context.Context) ([]Ref, error) {
	refs, err := l.Listed(ctx)
	if err != nil {
		return nil, err
	}
	var members []Ref
	args := []string{"fetch", "--no-tags", "--prune", l.remote(), "+" + claimsRoot + "*:" + seenRoot + "*"}
	for _, g := range collidingGroups(refs) {
		members = append(members, g...)
		for _, r := range g[1:] {
			args = append(args, "^"+claimsRoot+r.ID)
		}
	}
	if out, err := l.Git.Run(ctx, Cmd{Args: args}); err != nil {
		return nil, l.localFailure(out, err)
	}
	sort.Slice(members, func(a, b int) bool { return members[a].ID < members[b].ID })
	return members, nil
}

// Listed lists every claim ref on the remote by name and sha only, with no
// local copy and so no message: ls-remote has no filesystem to collide on.
func (l *Lock) Listed(ctx context.Context) ([]Ref, error) {
	out, err := l.Git.Run(ctx, Cmd{Args: []string{"ls-remote", l.remote(), claimsRoot + "*"}})
	if err != nil {
		return nil, l.failure(out, err)
	}
	refs := []Ref{}
	for _, line := range strings.Split(out.Stdout, "\n") {
		if sha, name, ok := strings.Cut(line, "\t"); ok && strings.HasPrefix(name, claimsRoot) && fullSHA.MatchString(sha) {
			refs = append(refs, Ref{ID: strings.TrimPrefix(name, claimsRoot), SHA: sha})
		}
	}
	return refs, nil
}

// collidingGroups returns each group of two or more refs whose names are equal
// when folded to lower case. A group is ordered with the ref the local copy
// keeps first: a valid bead id before an invalid one, then the lowest name.
func collidingGroups(refs []Ref) [][]Ref {
	byFold := map[string][]Ref{}
	for _, r := range refs {
		k := strings.ToLower(r.ID)
		byFold[k] = append(byFold[k], r)
	}
	var groups [][]Ref
	for _, g := range byFold {
		if len(g) < 2 {
			continue
		}
		sort.Slice(g, func(a, b int) bool {
			if va, vb := isID(g[a].ID), isID(g[b].ID); va != vb {
				return va
			}
			return g[a].ID < g[b].ID
		})
		groups = append(groups, g)
	}
	sort.Slice(groups, func(a, b int) bool { return groups[a][0].ID < groups[b][0].ID })
	return groups
}

// collision is a CodeCollision error when a failed fetch's own lines say git
// could not update a local ref and the remote does hold claim ref names that
// differ only in case; otherwise nil. Measured on macOS git 2.56.1: a fetch of
// such a pair from a reftable remote exits 1 with "unable to update local
// ref"; a later fetch exits 0 with one of the pair missing locally.
func (l *Lock) collision(ctx context.Context, out Output) error {
	// git's status line for the ref it could not write, " ! [new ref] <from> ->
	// <to>  (unable to update local ref)", opens with neither fatal: nor
	// error:, so it is not one of its own lines. Naming the seen namespace
	// only gates the ls-remote below, which decides.
	hit := false
	for _, line := range messages(out.Stderr) {
		hit = hit || strings.Contains(line.text, "(unable to update local ref)") && strings.Contains(line.text, seenRoot)
	}
	if !hit {
		return nil
	}
	refs, err := l.Listed(ctx)
	if err != nil {
		return nil
	}
	groups := collidingGroups(refs)
	if len(groups) == 0 {
		return nil
	}
	return &Error{Code: CodeCollision, Err: errors.New(CollisionText(slices.Concat(groups...)...))}
}

// Colliding returns the refs among refs whose names differ from another's
// only in letter case, sorted by name.
func Colliding(refs []Ref) []Ref {
	out := slices.Concat(collidingGroups(refs)...)
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out
}

// maxCollisionNames is how many colliding names CollisionText shows.
const maxCollisionNames = 3

// CollisionText says that refs, claim refs on the lock remote, hold names that
// differ only in letter case, which this clone's refs cannot all hold (a
// case-insensitive filesystem), naming the first few as ShowID shows them.
func CollisionText(refs ...Ref) string {
	var names []string
	for i, r := range refs {
		if i == maxCollisionNames {
			names = append(names, "and "+strconv.Itoa(len(refs)-maxCollisionNames)+" more")
			break
		}
		names = append(names, ShowID(r.ID))
	}
	return "the lock remote holds claim ref names that differ only in letter case (" + strings.Join(names, ", ") +
		"), which this clone's refs cannot all hold (a case-insensitive filesystem)"
}

// Seen lists the local copy of every claim, with no network.
func (l *Lock) Seen(ctx context.Context) ([]Ref, error) {
	return l.seen(ctx, strings.TrimSuffix(seenRoot, "/"))
}

func (l *Lock) seen(ctx context.Context, pattern string) ([]Ref, error) {
	out, err := l.Git.Run(ctx, Cmd{Args: []string{"for-each-ref", "--format=%(objectname)%09%(refname)%09%(contents)%00", pattern}})
	if err != nil {
		return nil, l.localFailure(out, err)
	}
	refs := []Ref{}
	for _, rec := range strings.Split(out.Stdout, "\x00") {
		f := strings.SplitN(strings.TrimLeft(rec, "\n"), "\t", 3)
		if len(f) != 3 || !strings.HasPrefix(f[1], seenRoot) {
			continue
		}
		refs = append(refs, Ref{ID: strings.TrimPrefix(f[1], seenRoot), SHA: f[0], Message: ParseMessage(f[2])})
	}
	return refs, nil
}

// nextGen is the generation of a write leasing on expected: 1 for a new
// claim, expected's own for a write by the run it names (a refresh, a
// landing), and one more for a takeover by another run. Callers normally have
// expected's commit locally (they wrote it, or Read fetched it). When it is
// not, cannot be read or parsed, or is at the largest generation, the
// generation is 0, unrecorded, rather than a guess, and ok is false; the lease
// on expected still decides the write. A ref from a bops before generations
// reads as 0, so its run's writes stay 0 and a takeover of it writes 1. The value is display, never an ownership decision:
// anyone with push access can write any gen=.
func (l *Lock) nextGen(ctx context.Context, expected string) (gen int, ok bool) {
	if expected == "" {
		return 1, true
	}
	out, err := l.Git.Run(ctx, Cmd{Args: []string{"cat-file", "commit", expected}})
	if err != nil {
		return 0, false
	}
	_, body, _ := strings.Cut(out.Stdout, "\n\n")
	m := ParseMessage(body)
	switch {
	case m.Run == "":
		return 0, false // oversized or not a claim: nothing to count from
	case m.Run == l.Run:
		return m.Gen, true
	case m.Gen == math.MaxInt:
		return 0, false // no later generation can be written
	}
	return m.Gen + 1, true
}

func (l *Lock) commit(ctx context.Context, state string, gen int) (string, error) {
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return "", &Error{Code: CodeGit, Err: err}
	}
	body, err := Message{Run: l.Run, Actor: l.Actor, Machine: l.Machine, State: state, Nonce: hex.EncodeToString(nonce), At: l.now(), Gen: gen}.encode()
	if err != nil {
		return "", err
	}
	tree, runErr := l.Git.Run(ctx, Cmd{Args: []string{"hash-object", "-w", "-t", "tree", "--stdin"}})
	if runErr != nil {
		return "", &Error{Code: CodeGit, Err: fmt.Errorf("%w: %s", runErr, Scrub(tree.Stderr))}
	}
	out, runErr := l.Git.Run(ctx, Cmd{Args: []string{"commit-tree", strings.TrimSpace(tree.Stdout)}, Stdin: body})
	if runErr != nil {
		return "", &Error{Code: CodeGit, Err: fmt.Errorf("%w: %s", runErr, Scrub(out.Stderr))}
	}
	return strings.TrimSpace(out.Stdout), nil
}

type pushStatus int

const (
	noStatus pushStatus = iota
	rejected
	pushed
)

// push never passes -f, which would cancel the lease (measured). --no-verify
// applies to lock pushes only (D19). An empty sha deletes the ref.
func (l *Lock) push(ctx context.Context, ref, sha, expected string) (pushStatus, Output, error) {
	out, err := l.Git.Run(ctx, Cmd{Args: []string{
		"push", "--porcelain", "--no-verify", l.remote(),
		"--force-with-lease=" + ref + ":" + expected,
		sha + ":" + ref,
	}})
	return parsePorcelain(out.Stdout, ref), out, err
}

// parsePorcelain reads git's "<flag>\t<from>:<to>\t<summary>" status line.
func parsePorcelain(stdout, ref string) pushStatus {
	for _, line := range strings.Split(stdout, "\n") {
		f := strings.Split(line, "\t")
		if len(f) < 3 || len(f[0]) != 1 || !strings.HasSuffix(f[1], ":"+ref) {
			continue
		}
		switch f[0] {
		case "*", "+", "-":
			return pushed
		default:
			return rejected
		}
	}
	return noStatus
}

// authSigns are git's and curl's own wording, matched in a lower-cased stderr
// line that git wrote (gitsOwn), outside its quotes: git quotes the remote's
// URL or path, which may hold any text, so a sign must be that wording, never
// a bare fragment (a lone "403" matched any path containing those digits).
// Exec runs git with LC_ALL=C, so the wording is not translated.
var authSigns = []string{
	"authentication failed",
	"could not read username",
	"could not read password",
	"terminal prompts disabled",
	"returned error: 401", // curl, through git: "The requested URL returned error: 401"
	"http 401",            // git: "error: RPC failed; HTTP 401 curl 22 ..."
	"http code = 401",     // git before 2.11: "error: RPC failed; result=22, HTTP code = 401"
}

// forbiddenSigns are git's HTTP 403 wording. A forge also answers 403 for
// reasons no credential fixes, which it names in the body git prints as
// remote: lines (forgeRefusal); a 403 without one stays an auth failure.
var forbiddenSigns = []string{
	"returned error: 403",
	"http 403",
	"http code = 403",
}

// forgeRefusal is a forge naming, in a remote: line, a reason for its 403 that
// is not the credentials, lower-cased. GitHub's "Repository '<o/r>' is
// disabled" must open the line; every other reason may appear anywhere in it.
// Git prints a body as remote: lines over HTTP only, so this reads HTTPS
// refusals, and on any transport the remote: lines of a push a server hook
// rejected (hookRejected); over ssh a forge refuses before git starts, on a
// line it writes itself with no 403 sign to excuse (sshRefusal), bare
// (GitHub) or with a "remote: " prefix that is gitlab-shell's own text, not
// git's sideband:
//   - GitHub, as git shows it: "Access to this repository has been disabled
//     by GitHub staff.", "Repository 'o/r' is disabled. Please ask the owner
//     to check their account.", "This repository was archived so it is
//     read-only.", "The repository owner has an IP allow list enabled, and
//     <ip> is not permitted to access this repository."
//   - GitHub's API says "... organization has an IP allow list enabled ...",
//     and documents that an exceeded primary or secondary rate limit may be a
//     403 whose message says so.
//   - GitLab's git access errors (lib/gitlab/git_access.rb, ee/): "You can't
//     push code to an archived project.", "You can't push code to a read-only
//     GitLab instance.", "The repository is temporarily read-only. Please try
//     again later.", "Git push is not allowed because this GitLab instance is
//     currently in (read-only) maintenance mode."
//
// GitLab's rate limit is a 429 ("Retry later"), which never reads as an auth
// failure; its IP restriction is a 404 whose body is a forgeDenial.
var forgeRefusal = regexp.MustCompile(`^remote:\s*` + forgeReasonText)

// forgeReasonText is forgeRefusal's wording after the remote: prefix.
const forgeReasonText = `(?:error:\s*)?(?:repository \S+ is disabled\b|.*(?:access to this repository has been disabled|this repository was archived so it is read-only|has an ip allow list enabled|rate limit exceeded|exceeded a secondary rate limit|can't push code to an archived project|can't push code to a read-only gitlab instance|repository is temporarily read-only|currently in \(read-only\) maintenance mode))`

// sshRefusal is a forge's reason on a line a server wrote over ssh. GitHub
// writes it bare, "ERROR: This repository was archived so it is read-only.",
// and a bare line may also be a ProxyCommand's or tunnel's own (under ssh's
// LogLevel QUIET nothing of ssh's comes between), so a bare line must open
// with one of GitHub's lasting reasons. gitlab-shell (since 10.3) writes
// "remote: You can't push code to an archived project." between "remote:"
// lines and a "remote: ====" rule, so a remote: line takes forgeRefusal's
// wording. Neither carries a 403 or a [remote rejected], so it counts only
// where sshReasons finds it.
var sshRefusal = regexp.MustCompile(`^(?:remote:\s*` + forgeReasonText + `|(?:error:\s*)?(?:(?:repository|account) \S+ is disabled\b|access to this repository has been disabled|this repository was archived so it is read-only|the repository owner has an ip allow list enabled))`)

// forgePassing is the part of forgeRefusal that clears by itself, lower-cased:
// a rate limit, a maintenance window, a temporarily read-only repository, or a
// read-only GitLab instance (a database failover or upgrade, or a Geo
// secondary, says so too). Every other reason (disabled, archived, an IP allow
// list) lasts until a person acts, so it is forge_refused, never retried.
var forgePassing = regexp.MustCompile(`rate limit|temporarily read-only|maintenance mode|read-only gitlab instance`)

// forgeDenial is a forge refusing the user, at the start of a lower-cased line
// that git did not write (gitsOwn), or of an ERR packet's text. The server writes every remote: line, and
// over ssh it writes lines with no prefix at all, so only these count there,
// never a sign somewhere inside one, and never a fragment of a path git
// quoted that a newline split (messages):
//   - GitHub over ssh: "ERROR: Permission to o/r.git denied to u."; over https
//     "remote: Invalid username or token. ..."
//   - GitLab: "remote: ERROR: You are not allowed to push code to this
//     project." (gitlab.com over ssh), and from its pre-receive hook, over
//     ssh and https, "remote: GitLab: You are not allowed to push code to
//     protected branches on this project." or "... to force push code to a
//     protected branch ...". A project the user may not see is "The project
//     you were looking for could not be found or you don't have permission
//     to view it.", whatever the reason: no access, an IP restriction, or no
//     such project (lib/gitlab/git_access.rb, checks/branch_check.rb).
//     GitLab before 13.12 ends it "could not be found." with no permission
//     clause, and gitlab-shell 9.0.0 to 10.2.x (lib/console_helper.rb,
//     LINE_PREFACE; GitLab about 11.9 to 12.5) opens each of its ssh lines
//     "> GitLab: ". Both are long out of support; the "> " counts only before
//     "GitLab:", and the shorter ending only with its full stop.
//   - gitolite: "FATAL: W any o/r u DENIED by fallthru" before git starts,
//     and from its update hook "remote: FATAL: W refs/x o/r u DENIED by
//     <rule>"; the access is R, W, +, C, D or M.
var forgeDenial = regexp.MustCompile(`^(?:remote:\s*)?(?:(?:error|gitlab|fatal):\s*|>\s*gitlab:\s*)?(?:permission to \S+ denied to |invalid username or token|you are not allowed to (?:force )?push code|the project you were looking for could not be found(?:\.|\s+or you don't have permission)|[rwcdm+]+ \S+ \S+ \S+ denied by )`)

// sshDenial is ssh refusing the key, which it writes as its own line: "u@h:
// Permission denied (publickey)." (older OpenSSH wrote no "u@h: "), listing
// the server's methods in its order, so publickey need not come first.
var sshDenial = regexp.MustCompile(`^(?:\S+@\S+: )?permission denied \([^)]*\bpublickey`)

// gitsOwn reports whether a stderr line is git's own message, which opens with
// a lower-case "fatal:" or "error:". A server writes its ssh banner, and any
// line before git starts, with no remote: prefix, and gitolite's "FATAL:" and
// GitHub's "ERROR:" are upper case; a banner that copies git's prefix as well
// is not told apart.
func gitsOwn(line string) bool {
	return strings.HasPrefix(line, "fatal:") || strings.HasPrefix(line, "error:")
}

// controlSeq is a terminal control sequence, which a server can put in the
// lines git relays. Git colours a remote: line's opening "error" when
// color.remote (or color.ui) is always, which Exec turns off, and passes a
// colour a server sent through the sideband unmasked, so
// "remote: \x1b[1;31mERROR\x1b[m: ..."; with sideband.allowControlCharacters
// it passes every sequence unmasked. In order:
//   - CSI: ESC [ or U+009B, parameters, intermediates, a final byte;
//   - a string sequence (OSC, DCS, SOS, PM, APC): ESC ] P X ^ _ or its C1
//     rune, up to BEL or ST (ESC \, U+009C) on its line; one with neither
//     loses only its opening (as another ESC sequence, or a C1 rune Scrub
//     writes as ?), so it cannot drop text bops wrote after it;
//   - any other ESC sequence, such as ESC c (reset) or ESC ( B.
var controlSeq = regexp.MustCompile(`(?:\x1b\[|\x{9b})[0-?]*[ -/]*[@-~]` +
	`|(?:\x1b[\]PX^_]|[\x{90}\x{98}\x{9d}\x{9e}\x{9f}])[^\x07\x1b\x{9c}\r\n]*(?:\x07|\x1b\\|\x{9c})` +
	`|\x1b[ -/]*[0-~]`)

// maskedSeq is a CSI or OSC as git writes a server's control characters by
// default, ESC as ^[ and BEL as ^G: "^[[2K", "^[]8;;url^[\" (an OSC only
// with its terminator, so one cut short cannot drop the rest of a line). It is
// text a terminal does not act on, so Scrub leaves it; the classifier drops it
// so the words around it match. A literal "^[[" or "^[]" in git's own text may
// lose a few characters there, which only matching sees.
var maskedSeq = regexp.MustCompile(`\^\[\[[0-?]*[ -/]*[@-~]` +
	`|\^\[\][0-9]+;(?:[^^\r\n]|\^[^G\[\r\n])*(?:\^G|\^\[\\)`)

// remoteError opens git's line for an ERR packet, "fatal: remote error: <text>",
// whose text the server wrote.
const remoteError = "fatal: remote error:"

// bareURL opens a line on which git writes the remote's URL unquoted, a URL
// holding a newline (which git then refuses) among them.
var bareURL = []string{
	"warning: url contains a newline in its path component:",
	"fatal: credential url cannot be parsed:",
}

// stderrLines splits stderr into trimmed lines, without control sequences.
func stderrLines(stderr string) []string {
	lines := strings.FieldsFunc(maskedSeq.ReplaceAllString(controlSeq.ReplaceAllString(stderr, ""), ""), func(r rune) bool { return r == '\n' || r == '\r' })
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	return lines
}

// stderrLine is one line of stderr, lower-cased, and whether it is git's own
// text (gitsOwn), which has its quoted URL or path emptied. The text of an ERR
// packet, after git's "fatal: remote error:", is the server's, so not own.
type stderrLine struct {
	text string
	own  bool
}

// messages reads stderr as git's lines and the server's, dropping the text of
// a URL or path git wrote, which may hold any text, a newline among it. Git
// quotes it from an opening quote (openingQuote) to a closing one
// (closingQuote), or else its line's last quote; when its line has no other
// quote, a newline split the path,
// and every later line up to the closing quote is the path, whatever it opens
// with ("remote: "). After a line naming the URL unquoted (bareURL), every line
// up to git's next is the URL. A server's line is read whatever its quotes.
// Git's tracing (GIT_TRACE, GIT_TRACE_PACKET, GIT_TRACE_CURL, and GIT_TRACE2's
// normal, brief, perf and event forms) is neither git's message nor the
// server's, so its lines, and the continuation lines of a traced error
// (trace2Echo), are dropped as Scrub drops them (untraced), and the lines
// around them read as they do untraced. Only a server's line is cut where
// tracing starts mid-line: on git's own line, or a line of a path a newline
// split, the match may sit inside git's quoted URL or path, and a cut there
// would leave the quote open.
//
// Known limit, decided by the owner (bops-f5zm; closingQuote repeats it): a
// quoted path that a newline splits and that also holds a quote inside a word
// ("o'neil") is misread. The first line has no closing quote, so the fallback
// below takes the last quote on the line, the one inside the word, as the
// closing one. inPath is then never set, the path's next line (such as
// "remote: Invalid username or token/r.git' does not appear") is read as the
// server's, and the failure may classify git_auth where unreachable is right.
// The fallback exists for text such as "(got 'u@h.(none)')", so it stays as it
// is. The misread needs a remote URL or path holding both a quote inside a
// word and a newline, which the bead (bops-f5zm) rates as rare; it was seen
// only when a test's TMPDIR held such a quote.
func messages(stderr string) []stderrLine {
	var out []stderrLine
	inPath, inURL := false, false // inside a quoted path, or an unquoted URL, a newline split
	brief := briefOn(stderr)
	for _, raw := range stderrLines(dropTrace2(stderr, brief)) {
		if !inPath { // a line inside git's quoted path is the path's, whatever it holds
			cut, ok := untraced(raw, brief)
			if !ok {
				continue
			}
			if !gitsOwn(raw) {
				raw = strings.TrimSpace(cut)
			}
		}
		line := strings.ToLower(raw)
		if inPath {
			last := closingQuote(line, 0)
			if inPath = last < 0; !inPath {
				out = append(out, stderrLine{text: line[last+1:], own: true}) // git's text after the path
			}
			continue
		}
		own := gitsOwn(raw)
		if inURL && !own && !strings.HasPrefix(line, "warning:") {
			continue
		}
		inURL = false
		for _, prefix := range bareURL {
			if strings.HasPrefix(line, prefix) {
				line, inURL = prefix, true // git's text before the URL
			}
		}
		if own && strings.HasPrefix(line, remoteError) {
			// An ERR packet: git's prefix, then the server's text.
			line, own = strings.TrimSpace(line[len(remoteError):]), false
		}
		if first := openingQuote(line); own && first >= 0 {
			last := closingQuote(line, first+1)
			if last < 0 && strings.LastIndexByte(line, '\'') > first {
				last = strings.LastIndexByte(line, '\'') // closed before other text ("(got 'u@h.(none)')")
			}
			if last >= 0 {
				line = line[:first] + "''" + line[last+1:]
			} else {
				line, inPath = line[:first], true // git's text before the path
			}
		}
		if own || !inURL {
			out = append(out, stderrLine{text: line, own: own})
		}
	}
	return out
}

// openingQuote returns the index of line's first quote that can open git's
// quote, which a space or the line's start precedes ("for '<url>'", "fatal:
// '<path>'"); -1 if none. A quote inside a word ("couldn't") cannot.
func openingQuote(line string) int {
	for i := 0; i < len(line); i++ {
		if line[i] == '\'' && (i == 0 || line[i-1] == ' ') {
			return i
		}
	}
	return -1
}

// closingQuote returns the index of line's last quote, at or after from, that
// can close git's quote, which a space, a colon or the line's end follows
// ("'<path>' does not appear", "'<url>': ..."); -1 if none. A quote inside a
// word ("o'neil", "it's") cannot. Known limit: a path a newline splits that
// holds such a quote gets no closing quote on its first line, and messages
// then misreads it (see the limit in messages' comment).
func closingQuote(line string, from int) int {
	for i := len(line) - 1; i >= from; i-- {
		if line[i] == '\'' && (i == len(line)-1 || line[i+1] == ' ' || line[i+1] == ':') {
			return i
		}
	}
	return -1
}

// forgeRefused reports whether a remote: line in stderr names a reason for a
// refusal that no credential fixes.
func forgeRefused(stderr string) bool {
	named, _ := forgeReasons(stderr)
	return named
}

// forgeReasons reports whether a remote: line in stderr names a reason for a
// refusal that no credential fixes, and whether one of those reasons lasts
// until a person acts (not forgePassing).
func forgeReasons(stderr string) (named, lasting bool) {
	for _, line := range messages(stderr) {
		if !line.own && forgeRefusal.MatchString(line.text) {
			named = true
			lasting = lasting || !forgePassing.MatchString(line.text)
		}
	}
	return named, lasting
}

// sshReasons reports whether stderr holds a forge's refusal written over ssh
// (sshRefusal), and whether one of its reasons lasts (not forgePassing). A
// line counts only when the next one past the server's blank or ruled lines,
// GitHub's known later lines (githubMore), the lines ssh writes as the session
// ends (sshVerbose) and git's tracing (which messages drops) is git's "fatal: Could not read
// from remote repository." (sshHungUp), which git writes when an ssh (or
// git://) server hung up before git started, never over HTTP. An ssh banner
// may hold the same wording, but OpenSSH shows a banner only at LogLevel INFO
// or more verbose and reports a connection it lost at ERROR ("Connection
// closed by <host> port 22"), so after a banner comes more banner, ssh's own
// line, or the server's real answer, never git's line straight away. A server
// that says nothing after a banner (a forced command that exits silently), an
// ssh client other than OpenSSH, or a server that writes git's line itself is
// not told apart.
func sshReasons(stderr string) (named, lasting bool) {
	lines := messages(stderr)
	for i, line := range lines {
		if line.own || !sshRefusal.MatchString(line.text) {
			continue
		}
		next := i + 1
		for next < len(lines) && !lines[next].own && (ruled(lines[next].text) || githubMore.MatchString(lines[next].text) || sshVerbose.MatchString(lines[next].text)) {
			next++
		}
		if next < len(lines) && lines[next].own && lines[next].text == sshHungUp {
			named = true
			lasting = lasting || !forgePassing.MatchString(line.text)
		}
	}
	return named, lasting
}

// githubMore is a whole line, lower-cased, that GitHub writes over ssh after
// the line naming its reason. Only its known sentences count, so any other
// line after a reason (a banner's, or another answer) still ends the refusal;
// a sentence GitHub rewords reads unreachable. As users posted them:
//   - "ERROR: Access to this repository has been disabled by GitHub staff due
//     to" and four lines more: the README of github.com/csm10495/commit-ment;
//   - "ERROR: Repository 'o/r' is disabled." and one more:
//     github.com/Comfy-Org/ComfyUI/issues/11686.
//
// The "if you are the repository owner" line is the one GitHub writes over
// HTTPS after "disabled by GitHub staff."; no ssh capture of it is known.
var githubMore = regexp.MustCompile(`^(?:` +
	`excessive resource use\. please contact support via` +
	`|https://support\.github\.com/contact to restore access to this repository\.` +
	`|read about how to decrease the size of your repository:` +
	`|https://docs\.github\.com/articles/what-is-my-disk-quota` +
	`|please ask the owner to check their account\.` +
	`|if you are the repository owner, you can contact support via https://support\.github\.com/contact for more information\.` +
	`)$`)

// sshHungUp is git's line, lower-cased, for a server that hung up before git
// started (connect.c).
const sshHungUp = "fatal: could not read from remote repository."

// sshVerbose is a line OpenSSH writes as the session ends at LogLevel
// VERBOSE or DEBUG, lower-cased, which may come between the server's last
// line and git's: "Transferred: sent 2164, received 2328 bytes, in 0.2
// seconds", "Bytes per second: ...", and the debug lines for the channel's
// exit ("debug1: client_input_channel_req: channel 0 rtype exit-status reply
// 0", "debug1: channel 0: free: client-session, nchannels 1", "debug1: fd 0
// clearing O_NONBLOCK", "debug1: Exit status 1"). Its "Connection closed by"
// is none of these, and nor is any debug line from before the session.
var sshVerbose = regexp.MustCompile(`^(?:transferred: sent |bytes per second: |debug\d: (?:client_input_channel_req: |channel \d+: |fd \d+ clearing |exit status ))`)

// ruled reports whether a server's line holds no word, as gitlab-shell's
// "remote:" and "remote: ====" lines around its message do.
func ruled(text string) bool {
	return strings.IndexFunc(strings.TrimPrefix(text, "remote:"), func(r rune) bool {
		return unicode.IsLetter(r) || unicode.IsDigit(r)
	}) < 0
}

// hookRejected reports whether a push's porcelain output has a ref the
// server's hooks rejected ("!", "[remote rejected]"), so its remote: lines
// are the server's reason for that push.
func hookRejected(stdout string) bool {
	for _, line := range strings.Split(stdout, "\n") {
		if strings.HasPrefix(line, "!\t") && strings.Contains(line, "\t[remote rejected]") {
			return true
		}
	}
	return false
}

// authFailed reports whether stderr says the remote refused the credentials.
// Git's HTTP 403 counts unless the forge named another reason for it, which
// excused reports.
func authFailed(stderr string) (auth, excused bool) {
	named := forgeRefused(stderr)
	for _, line := range messages(stderr) {
		if !line.own {
			// A remote: line, a line the server wrote over ssh, or an ERR packet.
			if forgeDenial.MatchString(line.text) || sshDenial.MatchString(line.text) {
				return true, false
			}
			continue
		}
		for _, sign := range authSigns {
			if strings.Contains(line.text, sign) {
				return true, false
			}
		}
		for _, sign := range forbiddenSigns {
			if strings.Contains(line.text, sign) {
				if !named {
					return true, false
				}
				excused = true
			}
		}
	}
	return false, excused
}

// failure classifies a remote git call that did not reach a decision, or a
// push a server hook rejected for a forge reason it names (hookRejected).
func (l *Lock) failure(out Output, err error) error {
	auth, excused := authFailed(out.Stderr)
	if auth {
		return &Error{Code: CodeAuth, Err: fmt.Errorf("git could not authenticate to %s, or it refused this machine access: %s; check credentials with `git ls-remote %s`", l.remote(), Scrub(out.Stderr), l.remote())}
	}
	if err == nil {
		err = errors.New("no status from git")
	}
	// A hook's rejection names its reason in remote: lines too, with no 403,
	// and over ssh a forge names it on the line before git's (sshReasons).
	named, lasting := false, false
	if excused || hookRejected(out.Stdout) && forgeRefused(out.Stderr) {
		named, lasting = forgeReasons(out.Stderr)
	}
	if sshNamed, sshLasting := sshReasons(out.Stderr); sshNamed {
		named, lasting = true, lasting || sshLasting
	}
	if named {
		if lasting {
			return &Error{Code: CodeForgeRefused, forgeReason: true, Err: fmt.Errorf("%s refused the request for a reason other than credentials, which its lines name and which lasts until a person acts, so do not retry (%w): %s", l.remote(), err, Scrub(out.Stderr))}
		}
		return &Error{Code: CodeUnreachable, forgeReason: true, retryAfter: waitNamed(out.Stderr, true), Err: fmt.Errorf("%s refused the request for a reason other than credentials, which its lines name (%w): %s", l.remote(), err, Scrub(out.Stderr))}
	}
	return &Error{Code: CodeUnreachable, retryAfter: waitNamed(out.Stderr, false), Err: fmt.Errorf("%w: %s", err, Scrub(out.Stderr))}
}

// Waits a remote names, in seconds. GitHub documents that a client told
// neither retry-after nor x-ratelimit-reset waits at least one minute after
// a rate limit; GitLab's rate limits count requests per period, 60 seconds
// unless an administrator changed it. A Retry-After past maxRetryAfter is cut
// to it, and the claim's advice doubles the wait for each of its 3 retries
// only up to it, so a server-named wait stalls an agent at most 45 minutes.
const (
	rateLimitWait = 60
	maxRetryAfter = 900
)

// traceHeader is a response header line, lower-cased, as git shows it under
// GIT_TRACE_CURL or GIT_CURL_VERBOSE (captured from git 2.56):
// "18:16:24.710268 http.c:953 <= Recv header: Retry-After: 42". A status
// line ("... <= Recv header: HTTP/1.0 429 Too Many Requests") starts each
// response. Git shows no header otherwise.
var traceHeader = regexp.MustCompile(`^\d\d:\d\d:\d\d\.\d+\s+http\.c:\d+\s+<= recv header: (?:(http/\S+ \d{3})\b|retry-after:\s*(\d+)$)`)

// httpStatus is git's own text, lower-cased, for an HTTP error status:
// curl's "The requested URL returned error: 429", "error: RPC failed; HTTP
// 429 curl 56 ...", or "HTTP code = 429" from a git before 2.11.
var httpStatus = regexp.MustCompile(`(?:returned error: |rpc failed; http |http code = )(\d{3})\b`)

// waitNamed returns the seconds an unreachable remote named to wait before a
// retry, or 0. It is the Retry-After of the last response git traced, when
// git itself reports an HTTP error status. Otherwise it is rateLimitWait when
// the remote refused with HTTP 429 (GitLab's text/plain body says "Retry
// later"), or, for a passing forge reason (forgePassing), when that reason
// names a rate limit. A maintenance window or a temporarily read-only
// repository names no wait. A server's text cannot open with git's trace
// prefix over HTTPS, where git prefixes it with "remote:". But over ssh, or
// after a newline in an ERR packet, it can mimic any line git writes. No
// header is read from stderr that has an ERR packet (remoteError). Over ssh
// the cap bounds what a server can ask.
func waitNamed(stderr string, passing bool) int {
	lines := messages(stderr)
	status429, statusSeen := false, false
	for _, line := range lines {
		if m := httpStatus.FindStringSubmatch(line.text); line.own && m != nil {
			statusSeen, status429 = true, status429 || m[1] == "429"
		}
	}
	if statusSeen && !strings.Contains(strings.ToLower(stderr), remoteError) {
		secs := 0
		for _, line := range stderrLines(stderr) {
			switch m := traceHeader.FindStringSubmatch(strings.ToLower(line)); {
			case m == nil:
			case m[1] != "":
				secs = 0 // a new response: an earlier one's header is not its
			default:
				secs = maxRetryAfter // more digits than the cap's are past it
				if len(strings.TrimLeft(m[2], "0")) <= 4 {
					secs, _ = strconv.Atoi(m[2])
				}
			}
		}
		if secs > 0 {
			return min(secs, maxRetryAfter)
		}
	}
	if status429 {
		return rateLimitWait
	}
	for _, line := range lines {
		if passing && !line.own && (forgeRefusal.MatchString(line.text) || sshRefusal.MatchString(line.text)) && strings.Contains(line.text, "rate limit") {
			return rateLimitWait
		}
	}
	return 0
}

// localLockSigns are git's own words, lower-cased with their quoted path
// emptied (messages), for a ref store another git process on this clone (a
// worktree of it) holds or moved, from git 2.56's strings:
//   - "cannot lock ref '<ref>': ..." for a loose ref, and the reftable
//     backend's "cannot lock references" for its stack's lock;
//   - lockfile's "unable to create '<path>.lock': file exists.", which a
//     concurrent fetch --prune's packed-refs.lock gives as "error: could not
//     delete reference <ref>: unable to create ...";
//   - reftable's "data is locked" and "data concurrently modified" (the stack
//     moved under the write), only after git's "reftable: transaction
//     prepare: " or "reftable: transaction failure: ", so a credential
//     helper's "fatal:" line with the same words is not read as one.
//
// A stale lock file, left by a git that died, matches too: next retries it
// once and then fails its screen closed, as for a live holder.
var localLockSigns = []string{"cannot lock ref", "unable to create '': file exists"}

var reftableLockSign = regexp.MustCompile(`reftable: transaction (?:prepare|failure): data (?:is locked|concurrently modified)`)

// localFailure also separates contention on a local ref store from a network
// fault. Only git's own lines count: a server's line can say anything. A lock
// path a newline split leaves git's text before it and after it on two own
// lines ("... unable to create " and ": file exists."), read as one.
func (l *Lock) localFailure(out Output, err error) error {
	lines := messages(out.Stderr)
	for i, line := range lines {
		if !line.own {
			continue
		}
		hit := reftableLockSign.MatchString(line.text)
		for _, sign := range localLockSigns {
			hit = hit || strings.Contains(line.text, sign)
		}
		if strings.HasSuffix(line.text, "unable to create ") && i+1 < len(lines) && lines[i+1].own && strings.HasPrefix(lines[i+1].text, ": file exists") {
			hit = true
		}
		if hit {
			return &Error{Code: CodeContention, Err: fmt.Errorf("%w: %s", err, Scrub(out.Stderr))}
		}
	}
	return l.failure(out, err)
}

// RemoteURL returns the URL the lock pushes to. A missing lock remote is
// CodeNoOrigin, whatever the remote is named.
func (l *Lock) RemoteURL(ctx context.Context) (string, error) {
	out, err := l.Git.Run(ctx, Cmd{Args: []string{"remote", "get-url", l.remote()}})
	if err != nil {
		return "", &Error{Code: CodeNoOrigin, Err: fmt.Errorf("the lock needs a git remote named %s (lock.remote): %s", l.remote(), Scrub(out.Stderr))}
	}
	return strings.TrimSpace(out.Stdout), nil
}

// PushURLs returns the URLs one `git push` to the lock remote sends to: its
// pushurl values, or with none its url values, in git's order.
func (l *Lock) PushURLs(ctx context.Context) ([]string, error) {
	out, err := l.Git.Run(ctx, Cmd{Args: []string{"remote", "get-url", "--push", "--all", l.remote()}})
	if err != nil {
		return nil, &Error{Code: CodeGit, Err: fmt.Errorf("git remote get-url --push --all %s: %w: %s", l.remote(), err, Scrub(out.Stderr))}
	}
	var urls []string
	for _, line := range strings.Split(out.Stdout, "\n") {
		if u := strings.TrimSpace(line); u != "" {
			urls = append(urls, u)
		}
	}
	return urls, nil
}

// CheckPushURLs refuses a lock remote with more than one push URL, decided by
// the owner (bops-azhj). One push goes to each URL in turn, so a claim would
// be won on the first and lost, or never reach, a later one, and several URLs
// are several arbiters for one claim. The error is lock_unsupported and names
// every URL, without credentials. A remote whose URLs cannot be listed fails
// closed with git_failed, so an unlistable remote is never claimed against.
func (l *Lock) CheckPushURLs(ctx context.Context) error {
	urls, err := l.PushURLs(ctx)
	if err != nil {
		return err
	}
	if len(urls) < 2 {
		return nil
	}
	return &Error{Code: CodeLockUnsupported, Err: errors.New(severalPushURLs(l.remote(), urls))}
}

// severalPushURLs is the refusal's text: what is wrong, then the fix.
func severalPushURLs(remote string, urls []string) string {
	shown := make([]string, len(urls))
	for i, u := range urls {
		shown[i] = Scrub(u)
	}
	return fmt.Sprintf("the lock remote %s has %d push URLs (%s), and the claim lock supports one: a push goes to each in turn, so a claim could win at one and lose at another; "+
		"leave a single push URL (`git remote get-url --push --all %s` lists them; `git config --unset-all remote.%s.pushurl` then `git remote set-url --push %s <url>`, or with no pushurl remove the extra url values)",
		remote, len(urls), strings.Join(shown, ", "), remote, remote, remote)
}

var scpURL = regexp.MustCompile(`^(?:[^@/]+@)?([^/:]+):(.+)$`)
var schemeURL = regexp.MustCompile(`^[a-z][a-z0-9+.-]*://(?:[^@/]+@)?([^/:]+)(?::\d+)?(/.*)$`)

// normalizeRemote reduces a URL to host/path, so https and ssh spellings of one
// repository compare equal. Dolt writes the same URL with a git+ prefix.
func normalizeRemote(u string) string {
	u = strings.TrimPrefix(strings.TrimSpace(u), "git+")
	switch {
	case strings.HasPrefix(u, "file://"):
		u = strings.TrimPrefix(u, "file://")
	case schemeURL.MatchString(u):
		m := schemeURL.FindStringSubmatch(u)
		u = strings.ToLower(m[1]) + "/" + strings.TrimLeft(m[2], "/")
	case !strings.HasPrefix(u, "/") && scpURL.MatchString(u):
		m := scpURL.FindStringSubmatch(u)
		u = strings.ToLower(m[1]) + "/" + strings.TrimLeft(m[2], "/")
	}
	return strings.TrimSuffix(strings.TrimRight(u, "/"), ".git")
}

// SameRemote reports whether two URLs name one repository.
func SameRemote(a, b string) bool { return normalizeRemote(a) == normalizeRemote(b) }

// urlCredentials is a URL's userinfo, up to its last @ before the path, query
// or fragment, so a password holding a raw @ or quote goes whole.
var urlCredentials = regexp.MustCompile(`://[^/?#\s]+@`)

// queryToken is the value of a URL query parameter that carries a credential
// (?access_token=..., &X-Amz-Signature=...).
var queryToken = regexp.MustCompile(`(?i)([?&](?:access_token|refresh_token|id_token|private_token|job_token|oauth_token|token|password|api_?key|client_secret|signature|x-amz-signature|x-amz-credential|x-amz-security-token)=)[^&\s'"#]+`)

// traceCut is where a line of git's tracing starts, as git 2.56 writes it:
// the time and source of every trace (GIT_TRACE_CURL, GIT_CURL_VERBOSE,
// GIT_TRACE, GIT_TRACE_PACKET, GIT_TRACE2 and the rest), "18:58:47.445349
// http.c:953              <= Recv header: Set-Cookie: ...", or, under
// GIT_TRACE_BARE, a curl line's opening ("== Info: ", "=> Send header: ",
// "<= Recv data, 12 bytes"). Its curl lines carry every request and response
// header and body; git redacts only Authorization, Proxy-Authorization and
// Cookie request headers, not a Set-Cookie response header, which carries a
// forge's session cookie. It is cut where it starts, also mid-line, where an
// error that put git's raw stderr after its own text holds it. A
// GIT_TRACE2_EVENT line, JSON that opens `{"event":"<name>","sid":"`, is cut
// the same way. traceBare is a bare GIT_TRACE or GIT_TRACE_PACKET line, or a
// line of GIT_TRACE2's normal target in its brief form (GIT_TRACE2_BRIEF),
// which drops the time and source, dropped whole: "version 2.56.1", "start git
// ls-remote origin", "cmd_name ls-remote (ls-remote)", "def_param
// scope:command core.x=<value>", "child_start[1] ...", "exit elapsed:0.008109
// code:128" and the rest of that target's events but its error, which
// trace2Echo reads, and its printf, which has no shape (those shapes are
// traceBrief's, dropped only where briefOn finds the form on). A line of the perf
// target in its brief form (GIT_TRACE2_PERF_BRIEF), "d0 | main  | version |
// ...", is dropped whole too, as is a bare GIT_TRACE or GIT_TRACE_PACKET line.
// The brief normal form's shapes are also a server's words, so they are
// dropped only where the stderr opens that form (briefOn); a perf line has
// eight columns, and "def_param name=value" carries the config values git
// was given, a token among them, so those two are dropped whatever the
// stderr opens with.
var (
	traceCut  = regexp.MustCompile(`\d\d:\d\d:\d\d\.\d{6} +[\w./-]+\.c:\d+ |== Info: |(?:=> Send|<= Recv) (?:header|data|SSL data)[:,]|\{"event":"\w+","sid":"`)
	traceBare = regexp.MustCompile(`^\s*(?:(?:trace|packet): |def_param (?:scope:\S+ )?\S+=|d\d+ \| [^|]*\| \w+ +\|(?:[^|]*\|){4})`)
	// traceBrief is the normal target's brief form, whose shapes a server can
	// write too ("start git maintenance before pushing"), so a line counts
	// only where briefOn finds the form on in the same stderr.
	traceBrief = regexp.MustCompile(`^\s*(?:` + briefVersion + `$|` + briefStart + `|cmd_(?:path|ancestry|name|mode) |alias \S+ -> |worktree (?:/|[A-Za-z]:)|(?:child_(?:start|exit|ready)|exec(?:_result)?)\[\d+\]|(?:at)?exit elapsed:\d|signal elapsed:\d)`)
	// briefOpen is how the normal target's brief form opens: its version
	// event, then its start event, which sits after any number of lines (the
	// same event from other targets, the perf form's or the event form's
	// JSON, or text another process wrote). The version event is a line of
	// its own (doctor's stdout, a space, then stderr leaves it opening its
	// line, unless stdout ends in no newline). A server's own text shaped as
	// both events, apart or together, turns the form on for that stderr,
	// which then drops its own lines in those shapes and no line of git's.
	briefOpen = regexp.MustCompile(`(?m)^[ \t]*` + briefVersion + `[ \t]*[\r\n](?s:.*?[\r\n])?[ \t]*` + briefStart)
)

// briefVersion is the version event: git's number, then at most a vendor's
// suffix, glued ("2.43.0.windows.1") or bracketed ("(Apple Git-154)"); a line
// of prose that opens with a version number is not one, which is what keeps
// the pair from forming by chance. briefStart is the start event, whatever
// its argv0 (a wrapper's, "scalar", "C:\Program Files\Git\bin\git.exe").
const (
	briefVersion = `version \d+\.\d+(?:\.\d+)*[\w.+~-]*(?: [(\[][^\r\n]*)?`
	briefStart   = `start[ \t]+\S`
)

// trace2Error is GIT_TRACE2's error event, as its normal target writes it
// timed ("07:35:09.809558 usage.c:73   error <msg>") and brief ("error <msg>"),
// and as its perf target does, timed or brief ("... usage.c:73   | d0 | main
// | error   | | | | | <msg>", "d0 | main  | error | | | | | <msg>"), with the
// first line of git's message. trace2AfterReturn is the first carriage return
// that such an event follows (after git's progress line).
var (
	trace2Error       = regexp.MustCompile(`^` + trace2Open + `(.*)$`)
	trace2AfterReturn = regexp.MustCompile(`\r` + trace2Open)
)

const trace2Open = `(?:(?:\d\d:\d\d:\d\d\.\d{6} +[\w./-]+\.c:\d+ +)?\|?\s*d\d+\s*\|[^|]*\|\s*error +\|(?:[^|]*\|){4} ?|\d\d:\d\d:\d\d\.\d{6} +[\w./-]+\.c:\d+ +error |error )`

// gitReportMax is the most of a message, with its "fatal: " or "error: "
// prefix, that git prints: vreportf writes both into a 4096-byte buffer whose
// last byte ends the string, then a newline, so a longer message is cut there
// (mid-line, or mid-rune), and trace2 traces it whole. trace2Echo counts a
// copy cut only where git's bytes come to exactly this, or one less where the
// cut falls at a line's end.
const gitReportMax = 4095

// cutRune drops the U+FFFD that a rune git's cut split reads as, one for each
// of its up to three bytes.
func cutRune(s string) string {
	for range 3 {
		s = strings.TrimSuffix(s, string(utf8.RuneError))
	}
	return s
}

// gitCut reports whether printed, one line of git's copy of a message with a
// split rune dropped (cutRune), is full cut short: a strict prefix of it.
func gitCut(printed, full string) bool {
	return printed != "" && len(printed) < len(full) && strings.HasPrefix(full, printed)
}

// dropTrace2 is stderr without GIT_TRACE2's copies of git's errors
// (trace2Echo), found in the lines as git wrote them, so messages and Scrub
// drop the same text before either changes any. A progress line before an
// event stays.
func dropTrace2(stderr string, brief bool) string {
	lines := strings.Split(stderr, "\n") // a return before a newline is a message's text, which git prints as ?
	drop := trace2Echo(lines, brief)
	kept := lines[:0]
	for i, line := range lines {
		if drop[i] == 0 {
			continue
		}
		if drop[i] == keepPieces {
			line = strings.Join(pastCutPieces(line), "\r")
		} else if drop[i] > 0 {
			line = strings.TrimSuffix(line[:drop[i]], "\r")
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

// keepPieces marks a traced line past git's cut of which only its
// pastCutPieces stay.
const keepPieces = -2

// gitPrinted is s with every control rune but tab as ?, as git prints a
// message, trimmed.
func gitPrinted(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r != '\t' && unicode.IsControl(r) {
			return '?'
		}
		return r
	}, s))
}

// pastCutPieces returns the pieces of line, between carriage returns, that
// open as git's own text (gitsOwn) or as ssh's refusal of the key
// (sshDenial): what stays of a traced line past git's cut, which git's own
// line, printing a return as ?, cannot share with the traced copy's text.
func pastCutPieces(line string) []string {
	var pieces []string
	for _, piece := range strings.Split(line, "\r") {
		if p := gitPrinted(piece); gitsOwn(p) || sshDenial.MatchString(strings.ToLower(p)) {
			pieces = append(pieces, piece)
		}
	}
	return pieces
}

// opensPath reports whether a piece of git's own text opens a quoted path
// it does not close, so a newline split it and the lines up to its closing
// quote are the path's, as messages reads them.
func opensPath(piece string) bool {
	line := strings.ToLower(gitPrinted(piece))
	if strings.HasPrefix(line, remoteError) {
		return false
	}
	first := openingQuote(line)
	return first >= 0 && closingQuote(line, first+1) < 0 && strings.LastIndexByte(line, '\'') <= first
}

// trace2Echo marks the lines of GIT_TRACE2's error events (trace2Error), with
// the blank and continuation lines of their message ("Please make sure you
// have the correct access rights"), which trace2 writes unprefixed. It reads
// stderr's lines as git wrote them, split at newlines only: a carriage return
// or escape sequence in a message is its text, which trace2 writes raw and
// git prints as ?, so lines are compared with every control rune but tab as
// ?, as git prints them. Git traces an error just before it prints it, once
// for each target, so a line counts only where git's own line for the same
// message ("fatal: <msg>", "error: <msg>" or, for a warning, which git traces
// as an error too, "warning: <msg>", a line that is not git's own, gitsOwn)
// comes later, and every line
// between is blank, tracing (untraced), another target's error event for it,
// or the next of the continuation lines git repeats after its own line, even
// one that opens as git's own lines do. A continuation line can repeat git's
// first line, which then also comes inside the traced copy: where the next
// such line of git's is the one the copy's lines match, that is git's.
// Where git's copy is cut at its buffer
// (gitReportMax, gitCut), the traced lines past the cut have no copy and count
// too, but for the pieces of one that open as git's own or as ssh's refusal
// of the key (pastCutPieces), which stay (keepPieces), with the rest of a
// quoted path such a piece opens (opensPath), whole: a server can write a
// traced line and make git's copy that long. Only the copy's continuation
// lines keep those pieces: the event line is dropped from its event on, past
// the cut or not. A continuation line shaped as the event is git's next line
// while the copy matches, and past a cut another target's event only where
// another copy starts after it (startsCopy). The cut can fall in a line's
// leading whitespace or on a whitespace-only line (blankCut), or split the
// rune that opens a line, both of which clean to nothing.
//
// An accepted limit: past git's cut, a piece of a real traced message that
// opens as fatal: or error:, or as ssh's refusal, and the quoted path such a
// piece opens, stay though git's copy never printed them, as they cannot be
// told from git's own lines (a message over 4 KB with such lines past the cut
// can therefore change localFailure against the untraced stderr, for example
// ref_contention or git_auth for unreachable). Narrowing it needs a line only
// git writes, which stderr does not carry.
//
// A documented limit: a server that forges an event for a message, then
// makes git's printed copy come to exactly gitReportMax bytes (a long ERR
// packet's text), hides its own lines between the two, as it would a traced
// copy cut at git's buffer, which they cannot be told from. They are neither
// git's own lines nor ssh's, which stay (pastCutPieces), and the server can
// already write any text it likes into a line that reads as its own. Closing
// it takes a trace2 event git alone writes, which stderr does not carry. An event can follow
// git's progress line, which a carriage return ends, on its line: it is read
// from the first return it follows (trace2AfterReturn), as a later one can be
// the message's own. It returns, for each line, -1 to keep it, keepPieces, or
// the byte at which its tracing starts (0 for all of it). It reads each line a bounded
// number of times, since a server's lines can open with "error " over ssh.
func trace2Echo(lines []string, brief bool) []int {
	n := len(lines)
	drop := make([]int, n)
	text := make([]string, n)   // as git prints it, to compare
	cutKey := make([]string, n) // text with a split rune dropped (cutRune)
	event := make([]int, n)     // the byte at which an error event starts, or -1
	eventMsg := make([]string, n)
	size := make([]int, n+1)    // the bytes before line i, a newline after each
	own := map[string][]int{}   // git's own lines by text, in order
	warns := map[string][]int{} // git's warnings by text, in order: not own (gitsOwn), but traced as an error
	var long []int              // git's own lines as long as a cut copy
	body := map[int]string{}    // a long line's message, after its prefix
	for i, line := range lines {
		drop[i], event[i] = -1, -1
		text[i] = gitPrinted(line)
		cutKey[i] = cutRune(text[i])
		if m := trace2Error.FindStringSubmatch(text[i]); m != nil {
			event[i], eventMsg[i] = 0, strings.TrimSpace(m[1])
		} else if loc := trace2AfterReturn.FindStringIndex(line); loc != nil {
			// The first return: a later one may be the message's own.
			if m := trace2Error.FindStringSubmatch(gitPrinted(line[loc[0]+1:])); m != nil {
				event[i], eventMsg[i] = loc[0]+1, strings.TrimSpace(m[1])
			}
		}
		size[i+1] = size[i] + len(line) + 1
		if gitsOwn(text[i]) {
			own[text[i]] = append(own[text[i]], i)
			if len(line) == gitReportMax {
				long = append(long, i)
				// "fatal:" and "error:", which gitsOwn reads, are both 6 bytes.
				body[i] = cutRune(strings.TrimSpace(text[i][len("fatal:"):]))
			}
		} else if strings.HasPrefix(text[i], "warning:") {
			warns[text[i]] = append(warns[text[i]], i)
		}
	}
	nextText := make([]int, n+1) // the index of the next line from i on that is not blank, or n
	nextText[n] = n
	for i := n - 1; i >= 0; i-- {
		if nextText[i] = nextText[i+1]; text[i] != "" {
			nextText[i] = i
		}
	}
	firstAfter := func(at []int, i int) int { // the first of at past i, or n
		if p, _ := slices.BinarySearch(at, i+1); p < len(at) {
			return at[p]
		}
		return n
	}
	printed := func(from, to int) int { return size[to+1] - size[from] - 1 } // the bytes of lines from to to

	afterOf, k := -1, 0   // the git line after lists the lines after, read up to k
	var after []int       // the lines after git's line afterOf, not blank
	var stay, whole []int // lines past a cut of which git's or ssh's pieces stay, or all, a path's
	// blankCut reports whether git's copy, from its line j, ends at its cut in
	// the blank lines (once cleaned) after its line last, which is the last it
	// matched: the cut fell inside a continuation line's leading whitespace, or
	// on a whitespace-only line, which never enters after. The line the cut
	// ends is not empty: a run of empty lines is no part of a message git cut.
	blankCut := func(j, last int) bool {
		at, ok := slices.BinarySearch(size, size[j]+gitReportMax+1) // the end of the line whose bytes come to the cut
		return ok && at-1 > last && at-1 < nextText[last+1] && lines[at-1] != ""
	}
	// attempt reads the traced lines from the event at i to git's line j, as the
	// copy of git's: the line it stopped at, which is j where they all are, and
	// the lines past a cut, in stay and whole.
	attempt := func(i, j int, cutFirst bool) int {
		msg := eventMsg[i]
		if afterOf != j {
			afterOf, k, after = j, j+1, after[:0]
		}
		next, cut, inPath, x := 0, cutFirst, false, i+1
		stay, whole = stay[:0], whole[:0]
		// afterAt is the m-th line after git's line j, or n, read as far as m.
		afterAt := func(m int) int {
			for ; m >= len(after) && k < n; k++ {
				if k = nextText[k]; k < n {
					after = append(after, k)
				}
			}
			if m < len(after) {
				return after[m]
			}
			return n
		}
		// startsCopy reports whether the line after x that is not blank or
		// tracing opens another copy of the message (the first of git's
		// continuation lines, or another event), or none comes before j.
		startsCopy := func(x int) bool {
			y := x + 1
			for ; y < j; y++ {
				if _, kept := untraced(text[y], brief); text[y] != "" && kept {
					break
				}
			}
			a := afterAt(0)
			return y >= j || event[y] >= 0 && eventMsg[y] == msg || a < n && (text[y] == text[a] || gitCut(cutKey[a], text[y]))
		}
		for ; x < j; x++ {
			if event[x] >= 0 && eventMsg[x] == msg {
				// A continuation line shaped as the event is git's next line while
				// the copy matches; past a cut it is another target's event only
				// where another copy starts after it.
				if !cut {
					if a := afterAt(next); a < n && text[x] == text[a] {
						next++
						continue
					}
				}
				if !cut || cutFirst || startsCopy(x) {
					next, cut, inPath = 0, cutFirst, false // another target's event: its continuation lines follow
					continue
				}
			}
			if _, kept := untraced(text[x], brief); text[x] == "" || !kept {
				continue // blank, or tracing
			}
			if !cut {
				if a := afterAt(next); a < n && text[x] == text[a] {
					next++
					continue
				}
				last := j // git's last line that matched: its copy is cut at its end, or inside the next
				if next > 0 {
					last = after[next-1]
				}
				// x is the line git's copy cut short, which is the traced copy's. Where
				// the cut split the rune that opens the line, git's piece is nothing
				// once cleaned (cutKey), and the raw bytes tell: x opens with them.
				inCut := false
				if next < len(after) && printed(j, after[next]) == gitReportMax {
					a := after[next]
					inCut = gitCut(cutKey[a], text[x]) || cutKey[a] == "" && strings.HasPrefix(lines[x], lines[a])
				}
				if p := printed(j, last); p != gitReportMax-1 && p != gitReportMax && !inCut && !blankCut(j, last) {
					break
				}
				if cut = true; inCut {
					continue
				}
			}
			// Past the end of git's cut copy.
			if inPath {
				whole = append(whole, x)
				inPath = closingQuote(strings.ToLower(text[x]), 0) < 0
			} else if pieces := pastCutPieces(lines[x]); pieces != nil {
				stay = append(stay, x)
				inPath = opensPath(pieces[len(pieces)-1])
			}
		}
		return x
	}
	type attempted struct {
		msg string
		j   int
	}
	failedAt := map[attempted]int{} // where an attempt at git's line j for msg failed, for events before it
	for i := 0; i < n; i++ {
		if event[i] < 0 {
			continue
		}
		msg := eventMsg[i]
		j := min(firstAfter(own["fatal: "+msg], i), firstAfter(own["error: "+msg], i), firstAfter(warns["warning: "+msg], i))
		cutFirst := false // git's own line is cut, so it printed no continuation line
		if l := firstAfter(long, i); l < j && gitCut(body[l], msg) {
			j, cutFirst = l, true
		}
		if j == n {
			continue
		}
		x := attempt(i, j, cutFirst)
		if !cutFirst {
			// A continuation line that repeats git's first line as it prints it
			// makes j the traced copy's, not git's: when the lines after the next
			// line of git's for msg are the copy's, that is git's.
			j2 := min(firstAfter(own["fatal: "+msg], j), firstAfter(own["error: "+msg], j), firstAfter(warns["warning: "+msg], j))
			if at, dead := failedAt[attempted{msg, j2}]; j2 < n && !(dead && i < at) {
				if x2 := attempt(i, j2, false); x2 == j2 {
					j, x = j2, x2
				} else {
					// Every event for msg before x2 reaches it as this one did, and fails there too.
					failedAt[attempted{msg, j2}] = x2
					if x == j {
						attempt(i, j, false) // the lines it left past a cut
					}
				}
			}
		}
		if x < j {
			// Every event for msg from here to x reaches x as this one did, at
			// the same continuation line, and fails there too.
			i = x - 1
			continue
		}
		for x := i; x < j; x++ {
			if drop[x] = 0; event[x] > 0 && eventMsg[x] == msg {
				drop[x] = event[x] // git's progress line before it stays
			}
		}
		for _, x := range stay {
			drop[x] = keepPieces
		}
		for _, x := range whole {
			drop[x] = -1
		}
		i = j
	}
	return drop
}

// briefOn reports whether stderr shows GIT_TRACE2's brief normal form is on:
// the version event it opens with, then its start event.
func briefOn(stderr string) bool {
	return briefOpen.MatchString(stderr)
}

// untraced returns line without git's tracing (traceCut, traceBare, and
// traceBrief where brief, from briefOn), and whether any of it is left to
// keep.
func untraced(line string, brief bool) (string, bool) {
	if loc := traceCut.FindStringIndex(line); loc != nil {
		if line = line[:loc[0]]; strings.TrimSpace(line) == "" {
			return "", false
		}
	}
	return line, !traceBare.MatchString(line) && !(brief && traceBrief.MatchString(line))
}

// secretHeader is a header that carries a credential, with its value: the
// rest of the line, also as a quoted or escaped JSON key, and the obsolete
// Cookie2 and Set-Cookie2. A value already written as *** is matched as that alone,
// so scrubbing again (an error holding scrubbed text) keeps the text after it.
var secretHeader = regexp.MustCompile(func() string {
	names := `(?:proxy-authorization|authorization|set-cookie2?|cookie2?|private-token|job-token)`
	// A quote counts only around the name, so a quoted ref or path that ends
	// in one ('refs/heads/cookie': ...) keeps git's reason after it.
	return `(?i)(\\?"` + names + `\\?"|'` + names + `'|\b` + names + `)([ \t]*:[ \t]*)(\*\*\*|[^\n]*)`
}())

// Scrub makes git's output, or an error holding it, safe to print and to log:
// it removes credentials embedded in remote URLs (userinfo, and a query
// parameter queryToken names, written as ***), drops terminal control
// sequences (controlSeq), which a server can send, turns a carriage return
// into a line break, so later text cannot overwrite earlier, drops git's
// tracing (traceCut, traceBare, trace2Echo), writes the value of an
// Authorization, Proxy-Authorization, Cookie, Set-Cookie, Private-Token or
// Job-Token header anywhere else as ***, and writes every other control rune, and every rune
// that hides or reorders text (HidesText), as ?, keeping line breaks and
// tabs. Credentials are removed before the sequences and again after, as
// removing one can join a URL split by it; a sequence leaves any @ it held,
// so it cannot take a URL's @ with it. The lock's classifier drops the same
// tracing from the lines it reads (messages), but waitNamed reads the raw
// text for a traced Retry-After, before Scrub drops it.
func Scrub(s string) string {
	brief := briefOn(s)
	s = dropTrace2(s, brief)
	s = urlCredentials.ReplaceAllString(s, "://***@")
	s = controlSeq.ReplaceAllStringFunc(s, func(seq string) string {
		return strings.Repeat("@", strings.Count(seq, "@")) // a URL's @ the sequence held, for the second pass
	})
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
	var kept []string
	for _, line := range strings.Split(s, "\n") {
		if line, ok := untraced(line, brief); ok {
			kept = append(kept, line)
		}
	}
	s = secretHeader.ReplaceAllString(strings.Join(kept, "\n"), "${1}${2}***")
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\n', r == '\t':
			return r
		case unicode.IsControl(r), HidesText(r):
			return '?'
		}
		return r
	}, s)
	s = queryToken.ReplaceAllString(s, "${1}***")
	return strings.TrimSpace(urlCredentials.ReplaceAllString(s, "://***@"))
}

// HidesText reports a rune that hides or reorders the text around it: a
// format character (bidi controls, zero-width space, word joiner, byte order
// mark, tag characters), the line and paragraph separators, the combining
// grapheme joiner and the supplementary variation selectors. Joiners (U+200C,
// U+200D), which scripts and emoji need, and the visible marks that open an
// Arabic, Syriac or Kaithi number (U+0600-0605, U+06DD, U+070F, U+08E2,
// U+110BD, U+110CD) are left alone, as are U+FE00-FE0F, which emoji need.
func HidesText(r rune) bool {
	switch {
	case r == 0x200C, r == 0x200D, r >= 0x0600 && r <= 0x0605, r == 0x06DD, r == 0x070F, r == 0x08E2, r == 0x110BD, r == 0x110CD:
		return false
	case r == 0x2028, r == 0x2029, r == 0x034F, r >= 0xE0100 && r <= 0xE01EF:
		return true
	}
	return unicode.Is(unicode.Cf, r)
}
