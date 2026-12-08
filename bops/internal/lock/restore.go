package lock

import (
	"context"
	"errors"
	"fmt"
)

// Restore puts the ref back to prev, a commit it held before this run
// replaced it, succeeding only if the ref is still at expected (the value
// this run wrote). The commit is pushed as it was, so the run, state and
// generation it names stand again and its holder's journal still matches.
// prev must not be empty (a ref that did not exist before is given back
// with Delete), and its commit must be in this clone, as it is once Read
// has fetched it.
//
// Owned means the ref is at prev again, and this run's hold, at expected,
// is dropped (a drop that fails is a warning: the ref is back either way);
// another run's hold of prev is kept.
// Lost means the ref was moved or deleted by someone else; the hold at
// expected is dropped too, since it is no longer this run's, and a hold of
// the value that beat it (another run's of this clone) is kept. An error
// means the ref is still at expected or its value is unknown (or prev's
// commit is not in this clone: code git), and the hold stays as it was:
// nothing is journalled ahead of the push, so a later Settle drops the hold
// if the push did land.
func (l *Lock) Restore(ctx context.Context, id, prev, expected string) (*Result, error) {
	if err := ValidateID(id); err != nil {
		return nil, err
	}
	if prev == "" || expected == "" {
		return nil, errors.New("lock: Restore needs the previous and the current value")
	}
	if out, err := l.Git.Run(ctx, Cmd{Args: []string{"cat-file", "-e", prev + "^{commit}"}}); err != nil {
		// A local, lasting fault: no retry would push a commit this clone lacks.
		return nil, &Error{Code: CodeGit, Err: fmt.Errorf("the previous claim's commit %s is not in this clone: %s", prev, Scrub(out.Stderr))}
	}
	st, out, pushErr := l.push(ctx, claimsRoot+id, prev, expected)
	if st != pushed {
		live, found, err := l.Live(ctx, id)
		switch {
		case err != nil:
			return nil, err
		case found && live == expected:
			return nil, l.failure(out, pushErr)
		case !found || live != prev:
			// Someone else's now: this run's hold, at expected, is dropped
			// (one left is settled as displaced by the next command that
			// reads it), and a hold of the value that beat it is kept.
			res := &Result{Outcome: Lost}
			if err := l.Journal.DropAt(id, expected); err != nil {
				res.Warnings = append(res.Warnings, "the hold was not dropped from this clone's journal; the next sync reports it lost: "+Scrub(err.Error()))
			}
			if found {
				if ref, err := l.Read(ctx, id); err != nil {
					res.Warnings = append(res.Warnings, "could not read the holder: "+Scrub(err.Error()))
				} else {
					res.Holder = ref
				}
			}
			return res, nil
		}
		// live == prev: the reply was lost, not the push
	}
	res := &Result{Outcome: Owned, SHA: prev}
	if err := l.Journal.DropAt(id, expected); err != nil {
		// The ref is back; a hold left in the journal is settled as
		// displaced by the next command that reads it.
		res.Warnings = append(res.Warnings, "the hold was not dropped from this clone's journal; the next sync reports it lost: "+Scrub(err.Error()))
	}
	if _, err := l.Git.Run(ctx, Cmd{Args: []string{"update-ref", seenRoot + id, prev}}); err != nil {
		res.Warnings = append(res.Warnings, "local seen copy not updated: "+Scrub(err.Error()))
	}
	return res, nil
}
