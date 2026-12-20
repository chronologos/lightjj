package jj

import (
	"encoding/json"
	"strings"
)

// RevIdentity is what a revision symbol resolves to right now. Ids are jj's
// .short() form, matching the ids the frontend holds (Commit.commit_id/change_id).
type RevIdentity struct {
	CommitId string `json:"commit_id"`
	ChangeId string `json:"change_id"`
	Hidden   bool   `json:"hidden"`
}

// identityTemplate prints one RevIdentity per revision.
const identityTemplate = `'{"commit_id":' ++ json(commit_id.short()) ++ ',"change_id":' ++ json(change_id.short()) ++ ',"hidden":' ++ json(self.hidden()) ++ "}\n"`

// SnapshotIdentity snapshots the working copy, then resolves one revision: two things
// for one round trip.
func SnapshotIdentity(revision string) CommandArgs {
	return []string{"log", "-r", PinRevision(revision), "--no-graph", "--color", "never", "-T", identityTemplate}
}

// Expectation is a revision the client looked at, and the commit it saw there.
type Expectation struct{ Rev, CommitId string }

// ExpectedIdentities checks expectations in one jj call, however many there
// are (each would otherwise be a subprocess, and over SSH a round trip). Each
// is the term exactly(<rev> & commit_id(<commit>), 1), so jj fails the whole
// command unless every rev still resolves to the commit the client saw; rev is
// pinned as everywhere else, so a divergent change id fails too, and any other
// rev must name one revision. commit_id() matches a prefix and finds hidden
// commits, so the caller must also find each expected commit id, whole, among
// the rows ParseIdentities returns, and refuse any row reported hidden. Revs and commits must be ids or plain symbols, never revset
// syntax (expect.go admits [a-z0-9] only). --ignore-working-copy: callers
// snapshot first.
func ExpectedIdentities(expected []Expectation) CommandArgs {
	terms := make([]string, len(expected))
	for i, e := range expected {
		rev := PinRevision(e.Rev)
		if rev == e.Rev { // a symbol (`@`, a bookmark): it must name one revision, as an id does
			rev = "exactly(" + rev + ", 1)"
		}
		terms[i] = "exactly(" + rev + " & commit_id(" + e.CommitId + "), 1)"
	}
	return []string{"log", "-r", strings.Join(terms, " | "), "--no-graph", "--color", "never", "--ignore-working-copy", "-T", identityTemplate}
}

// ParseIdentities parses ExpectedIdentities output: one RevIdentity per revision.
func ParseIdentities(output string) []RevIdentity {
	ids := []RevIdentity{}
	for id := range decodeLines[RevIdentity](output) {
		if id.CommitId != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

// ParseIdentity parses SnapshotIdentity output. false unless it is exactly one revision.
func ParseIdentity(output string) (RevIdentity, bool) {
	var id RevIdentity
	line := strings.TrimSpace(output)
	if strings.Contains(line, "\n") {
		return id, false
	}
	return id, json.Unmarshal([]byte(line), &id) == nil && id.CommitId != ""
}
