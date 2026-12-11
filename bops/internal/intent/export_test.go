package intent

// SetReleaseCommentRollForward turns releaseDisplayAs's roll-forward of a
// release whose update landed and whose comment failed on or off, for tests,
// and returns what restores the previous setting. Off, such a release keeps
// the claim and errs, the state a release killed between its two writes
// leaves (which the part-way release tests build on).
func SetReleaseCommentRollForward(on bool) func() {
	old := releaseCommentRollsForward
	releaseCommentRollsForward = on
	return func() { releaseCommentRollsForward = old }
}
