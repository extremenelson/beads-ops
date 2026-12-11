package intent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// An operation id makes a write safe to repeat. note, release and land put
// op=<id> in the first line of the one event comment they write, so a run of
// the same operation that finds that comment writes nothing more and reports
// the earlier result with replayed set. A caller that lost an answer, or hit
// a transient failure (a busy bead, a rejected push, a timeout), runs the
// command again instead of reading the bead to see whether it landed.
//
// The id is --op-id when given, else derived from the command, bead, run and
// content: a repeat of the same text by the same run in the same hold is the
// same operation; an earlier hold's write of the same text is not (findOp).
// A caller that means to write the same text twice passes distinct ids.

// opIDPattern is what --op-id accepts: it goes on an event line, which may be
// a bd argument (SPEC §1.7), so no spaces, quotes or shell characters.
var opIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)

// evClaimed is the claim's event comment kind, which carries no op id.
const evClaimed = "bops:claimed"

// Event comment kinds that carry an op id.
const (
	evNote     = "bops:note"
	evReleased = "bops:released"
	evLanded   = "bops:landed"
)

// opID returns given, checked, or the derived id of cmd on id by run with
// content parts.
func opID(given, cmd, id, run string, parts ...string) (string, error) {
	if given != "" {
		if !opIDPattern.MatchString(given) {
			return "", fmt.Errorf("%w: op id %q must be 1-64 letters, digits, '.', '_', ':' or '-', starting with a letter or digit", ErrPrecondition, given)
		}
		return given, nil
	}
	h := sha256.New()
	for _, p := range append([]string{cmd, id, run}, parts...) {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return "d-" + hex.EncodeToString(h.Sum(nil))[:16], nil
}

// recordedOp is an event comment an earlier run of an operation wrote.
type recordedOp struct {
	comment bdComment
	fields  map[string]string // key=value fields of its first line
}

// eventFields parses a comment's first line as `<kind> k=v k=v ...`.
func eventFields(text string) (kind string, fields map[string]string) {
	header, _, _ := strings.Cut(text, "\n")
	parts := strings.Fields(header)
	fields = map[string]string{}
	if len(parts) == 0 {
		return "", fields
	}
	for _, p := range parts[1:] {
		if k, v, ok := strings.Cut(p, "="); ok {
			fields[k] = v
		}
	}
	return parts[0], fields
}

// findOp returns the kind event comment on id that this run wrote with op
// during its current or most recent hold of id, or nil. Only this run's
// comments count: another run that picked the same --op-id, or a comment
// anyone could have added, never stands in for a write. And only those after
// the hold's bops:claimed comment: each new claim of the bead (not a resume
// of the same hold) writes its own, with its claim id (addClaimComment), so
// an op an earlier hold recorded, which a derived id repeats for the same
// text, never stands in for this hold's. While this clone keeps the run's
// hold, that is the comment carrying the hold's claim id, and with none
// written yet (a claim whose display is owed) nothing counts; once the hold
// is gone, the run's newest bops:claimed comment. bd lists comments by
// created_at, to the second, so a comment of the claim's second may be
// listed on either side of it: such a comment, or one with no time, never
// counts either, as it may be the earlier hold's (a release, then a claim,
// in one second).
//
// Limits. Each of these is no replay of a write that landed: a rerun writes
// again while the hold is kept, and answers refused (not held) once it is
// gone: an op written in the claim's second; a hold's ops written before its
// claim comment (one sync wrote late); every op of a hold with no claim id
// (taken by a bops before claim ids); and ops before a bops:claimed comment
// anyone added. And these may still replay an earlier hold's write once the
// hold is gone: a clone that held the bead with no claim id, which writes no
// second bops:claimed comment (a hold confirmed before version 7 gave its
// claim id at Confirm is one); and a clock
// stepped back between two holds, which can list the earlier hold's op after
// the later claim.
//
// A hold dropped with its display owed records its claim id (Run.Drop,
// Run.Unwritten): when no bops:claimed comment of the run carries it, that
// hold's comment was never written, the run's newest is an earlier hold's,
// and nothing replays.
func (e *Env) findOp(ctx context.Context, id, kind, op string) (*recordedOp, error) {
	comments, err := e.comments(ctx, id)
	if err != nil {
		return nil, err
	}
	nonce, held := "", false
	if h, ok := e.Run.Held[id]; ok {
		if h.Claim == "" {
			return nil, nil // no claim id to find the hold's comment by
		}
		nonce, held = h.Claim, true
	}
	claimed := evClaimed + " run=" + e.Run.ID + " "
	var found *recordedOp
	var claimAt time.Time       // the hold's claim comment's created_at, if known
	seen := false               // the hold's claim comment came before
	owed := e.Run.Unwritten[id] // the claim id of the last hold this run dropped with its display owed
	wrote := false              // a bops:claimed comment of the run carries it
	for _, c := range comments {
		if strings.HasPrefix(c.Text, claimed) {
			wrote = wrote || (owed != "" && claimID(c.Text) == owed)
			if !held || claimID(c.Text) == nonce {
				found, claimAt, seen = nil, c.CreatedAt, true
			}
			continue
		}
		if held && !seen {
			continue // before the hold's claim comment: an earlier hold's
		}
		if !claimAt.IsZero() && (c.CreatedAt.IsZero() || !c.CreatedAt.After(claimAt)) {
			continue // the claim's second (or no time, or an earlier clock): either hold's
		}
		if k, f := eventFields(c.Text); found == nil && k == kind && f["op"] == op && f["run"] == e.Run.ID {
			found = &recordedOp{comment: c, fields: f}
		}
	}
	if !held && owed != "" && !wrote {
		return nil, nil // the last hold was dropped before its claim comment was written: the run's newest is an earlier hold's
	}
	return found, nil
}

// replayNote says why a write did nothing.
func replayNote(op string) string {
	return "op " + op + " already recorded on the bead; nothing written, this is its earlier result"
}
