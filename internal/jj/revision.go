package jj

import "regexp"

// Ids in the form lightjj sends them: jj's .short() (12 characters) up to the
// full id. jj writes change ids in its reverse-hex alphabet (k–z) and commit
// ids in hex (0–9a–f); the two alphabets don't overlap.
var (
	changeIdShape = regexp.MustCompile(`^[k-z]{12,}$`)
	commitIdShape = regexp.MustCompile(`^[0-9a-f]{12,}$`)
	// Any length: an id or a prefix of one, as someone typed it.
	changeIdChars = regexp.MustCompile(`^[k-z]+$`)
	commitIdChars = regexp.MustCompile(`^[0-9a-f]+$`)
)

// PinRevision is the argument for one revision a caller named: every builder
// passes its revision parameters through it.
//
// jj reads a bare id as a symbol and resolves a symbol tag → bookmark → id, so
// a tag or bookmark named like an id stands in for the revision with that id —
// a tag fetched from someone else's remote is enough. An id-shaped value is
// therefore pinned to id resolution, wrapped in exactly(…, 1) so that it names
// that one revision or fails, as the bare id did: a change id that became
// divergent since the client read it fails instead of selecting every copy,
// and one that no longer exists fails instead of acting on nothing.
//
// Anything else (`@`, a bookmark, a revset) passes through as written. Ids
// shorter than 12 characters do too: a short word like `work` or `cafe` is a
// plausible bookmark name, while a name of 12 or more id characters is the
// shadowing case itself.
func PinRevision(rev string) string {
	switch {
	case changeIdShape.MatchString(rev):
		return ChangeIdRevset(rev)
	case commitIdShape.MatchString(rev):
		return CommitIdRevset(rev)
	}
	return rev
}

// IsCommitId reports whether rev has the shape of a commit id as lightjj
// sends it (12+ hex), which PinRevision pins to commit-id resolution.
func IsCommitId(rev string) bool { return commitIdShape.MatchString(rev) }

// IsChangeId reports whether rev has the shape of a change id as lightjj
// sends it (12+ characters of k–z): jj's .short() or more of the same id.
func IsChangeId(rev string) bool { return changeIdShape.MatchString(rev) }

// ChangeIdRevset names exactly the visible revision with this change id.
func ChangeIdRevset(id string) string { return "exactly(change_id(" + id + "), 1)" }

// ChangeCopiesRevset names every visible revision with this change id: each
// copy of a divergent change, or the one revision of any other.
func ChangeCopiesRevset(id string) string { return "change_id(" + id + ")" }

// CommitIdRevset names exactly the commit with this id (hidden ones included).
func CommitIdRevset(hex string) string { return "exactly(commit_id(" + hex + "), 1)" }

// RevisionAt names rev only while it is the commit commitId (a full id read
// from it): rewritten since, or hidden, it names nothing and a command on it
// fails (NotOneRevision) instead of acting on what a plan didn't read.
func RevisionAt(rev, commitId string) string {
	return "exactly(" + PinRevision(rev) + " & commit_id(" + commitId + "), 1)"
}

// notOneRevision is jj's refusal of exactly(…, 1) (jj 0.40 through 0.48:
// "The revset has more than the expected 1 revisions", or "fewer than the
// expected 1 revisions", which 0.48 follows with "(got 0)").
var notOneRevision = regexp.MustCompile(`The revset has (?:more|fewer) than the expected 1 revisions`)

// ambiguousIdPrefix is jj's refusal of change_id(x) or commit_id(x) when x
// begins more than one id (jj 0.40 through 0.48: "Change ID prefix `k` is
// ambiguous", "Commit ID prefix `0` is ambiguous").
var ambiguousIdPrefix = regexp.MustCompile("(?:Change|Commit) ID prefix `[^`]*` is ambiguous")

// AmbiguousIdPrefix reports whether jj's error text is that refusal: the id
// someone gave is too short to name one change or commit.
func AmbiguousIdPrefix(errText string) bool { return ambiguousIdPrefix.MatchString(errText) }

// NotOneRevision reports whether jj's error text is that refusal: a revision
// pinned by PinRevision (or ChangeIdRevset/CommitIdRevset) no longer names one
// revision — the change became divergent since the client read it, or is gone.
// The client was acting on a revision that has changed under it.
func NotOneRevision(errText string) bool { return notOneRevision.MatchString(errText) }
