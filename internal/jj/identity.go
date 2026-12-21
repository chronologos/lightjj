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

// Identity resolves one revision without a snapshot, for a caller that has just
// taken one apart (so that a failed snapshot is told from a revision that is gone).
func Identity(revision string) CommandArgs {
	return append(SnapshotIdentity(revision), "--ignore-working-copy")
}

// IdIdentities lists the commits an id names, as identity rows (ParseIdentities
// reads them): a change id or any prefix of one through change_id() (visible
// commits: every copy of a divergent change), a commit id or any prefix of one
// through commit_id() (hidden commits too). The id is never a symbol, so no tag
// or bookmark named like it stands in for it. The rows are one change's, or
// none: jj refuses a prefix that begins more than one id (AmbiguousIdPrefix).
// ok is false for anything else, which jj would read as revset syntax.
func IdIdentities(id string) (args CommandArgs, ok bool) {
	var revset string
	switch {
	case changeIdChars.MatchString(id):
		revset = "change_id(" + id + ")"
	case commitIdChars.MatchString(id):
		revset = "commit_id(" + id + ")"
	default:
		return nil, false
	}
	return []string{"log", "-r", revset, "--no-graph", "--color", "never", "--ignore-working-copy", "-T", identityTemplate}, true
}

// Lineage lists the commits a revision has been: its own, then each earlier
// version of it (`jj evolog`), newest first, as identity rows (ParseIdentities
// reads them). A copy of a divergent change is told from
// the other copies by this alone: they share the change id, and a snapshot gives
// the copy a new commit id. --ignore-working-copy: callers snapshot first.
func Lineage(revision string) CommandArgs {
	return []string{"evolog", "-r", PinRevision(revision), "--no-graph", "--color", "never", "--ignore-working-copy", "-T", lineageTemplate}
}

// lineageTemplate prints one identity row per evolog entry. The entry is a
// CommitEvolutionEntry (jj 0.40–0.48), whose commit is `commit`. Not every
// entry is a version the revision replaced: one still visible is a live copy
// of its own (`jj edit` of a rewritten commit brings it back, divergent with
// what it became), and one with another change id was split or squashed off.
const lineageTemplate = `'{"commit_id":' ++ json(commit.commit_id().short()) ++ ',"change_id":' ++ json(commit.change_id().short()) ++ ',"hidden":' ++ json(commit.hidden()) ++ "}\n"`

// HiddenAmong resolves the revisions and lists any hidden commit among them
// (one at most: --limit 1), as identity rows (ParseIdentities reads them). A
// mutation's revision given by commit id, or typed as a revset, can name a
// hidden commit — jj resolves a commit id, and any prefix of one, to hidden
// commits too — and jj would bring it back (checkHidden, internal/api). visible_heads() doesn't grow
// to take in a hidden commit the revset names, as all() does (jj 0.40–0.48).
// snapshot false adds --ignore-working-copy, for a caller that has just taken
// one.
func HiddenAmong(revs []string, snapshot bool) CommandArgs {
	terms := make([]string, len(revs))
	for i, r := range revs {
		terms[i] = "(" + PinRevision(r) + ")"
	}
	args := []string{"log", "-r", "(" + strings.Join(terms, " | ") + ") ~ ::visible_heads()", "--limit", "1",
		"--no-graph", "--color", "never", "-T", identityTemplate}
	if !snapshot {
		args = append(args, "--ignore-working-copy")
	}
	return args
}

// RemoteBookmarkTargets lists the commits the remote bookmark name@remote
// points to, as identity rows (ParseIdentities reads them): none when there is
// no such remote bookmark, more than one when it is conflicted (RemoteBookmark). A
// target can be hidden — a pushed commit rewritten or abandoned here — which a
// command landing a local bookmark on it would bring back (checkRemoteTarget,
// internal/api). snapshot false adds --ignore-working-copy, as HiddenAmong.
func RemoteBookmarkTargets(name, remote string, snapshot bool) CommandArgs {
	args := []string{"log", "-r", RemoteBookmark(name, remote),
		"--no-graph", "--color", "never", "-T", identityTemplate}
	if !snapshot {
		args = append(args, "--ignore-working-copy")
	}
	return args
}

// MayNameHidden reports whether any of revs could name a hidden commit, which
// is all but a change id as lightjj sends it: PinRevision makes that
// change_id(…), which names visible commits only.
func MayNameHidden(revs []string) bool {
	for _, r := range revs {
		if !changeIdShape.MatchString(r) {
			return true
		}
	}
	return false
}

// Expectation is a revision the client looked at, and the commit it saw there.
type Expectation struct{ Rev, CommitId string }

// ExpectedIdentities checks many expectations in one jj call (each would
// otherwise be a subprocess, and over SSH a round trip); a caller with more
// than fit one command line splits them first (BatchExpectations). Each is the term exactly(<rev> & commit_id(<commit>), 1),
// so jj fails the whole command unless every rev still resolves to the commit
// the client saw; rev is pinned as everywhere else, so a divergent change id
// fails too, and any other rev must name one revision. commit_id() matches a
// prefix and finds hidden commits, so the caller must also find each expected
// commit id, whole, among the rows ParseIdentities returns, and refuse any row
// reported hidden. Revs and commits must be ids or plain symbols, never revset
// syntax (expect.go admits [a-z0-9] only). --ignore-working-copy: callers
// snapshot first.
func ExpectedIdentities(expected []Expectation) CommandArgs {
	terms := make([]string, len(expected))
	for i, e := range expected {
		terms[i] = expectationTerm(e)
	}
	return []string{"log", "-r", strings.Join(terms, expectationSep), "--no-graph", "--color", "never", "--ignore-working-copy", "-T", identityTemplate}
}

const expectationSep = " | "

func expectationTerm(e Expectation) string {
	rev := PinRevision(e.Rev)
	if rev == e.Rev { // a symbol (`@`, a bookmark): it must name one revision, as an id does
		rev = "exactly(" + rev + ", 1)"
	}
	return "exactly(" + rev + " & commit_id(" + e.CommitId + "), 1)"
}

// ExpectRevsetBudget is the most bytes one ExpectedIdentities revset may take.
// Windows caps a whole command line at 32,767 characters, and the revset is one
// argument of it, beside jj's path, the template and the runner's --config. In
// SSH mode the whole jj command is one argument of ssh, written by the runner's
// remoteCommand, which spells each ( ) | & ' — and a run of digits right after
// one — as four-byte escapes, so the revset takes about 1.6 times its length there.
// 16 KiB fits both (runner's TestExpectationBatchesFitWindowsCommandLine):
// about 210 expectations with the log's 12-character ids.
const ExpectRevsetBudget = 16 << 10

// BatchExpectations splits expected, in order, into as few runs as keep each
// one's ExpectedIdentities revset within budget bytes. Every expectation is in
// exactly one batch; a lone term longer than budget gets a batch of its own.
// Checking the batches one after another gives one call's verdict: each term
// stands alone (exactly(…, 1) of its own), and a union's rows are its terms'.
func BatchExpectations(expected []Expectation, budget int) [][]Expectation {
	var batches [][]Expectation
	start, size := 0, 0
	for i, e := range expected {
		n := len(expectationTerm(e))
		if i > start && size+len(expectationSep)+n > budget {
			batches = append(batches, expected[start:i])
			start, size = i, 0
		}
		if i > start {
			size += len(expectationSep)
		}
		size += n
	}
	if start < len(expected) {
		batches = append(batches, expected[start:])
	}
	return batches
}

// ParseIdentities parses ExpectedIdentities and Lineage output: one RevIdentity
// per revision.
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

// ParentsRow is one revision's commit and its parents' commits (full ids).
type ParentsRow struct {
	CommitId string   `json:"commit_id"`
	Parents  []string `json:"parents"`
}

const parentsTemplate = `'{"commit_id":' ++ json(commit_id) ++ ',"parents":[' ++ parents.map(|p| json(p.commit_id())).join(",") ++ "]}\n"`

// Parents resolves one revision, hidden or not, to its commit and its parents'.
func Parents(revision string) CommandArgs {
	return []string{"log", "-r", PinRevision(revision), "--no-graph", "--color", "never", "--ignore-working-copy", "-T", parentsTemplate}
}

// ParseParents reads Parents' output: ok only for exactly one row with a commit id.
func ParseParents(output string) (ParentsRow, bool) {
	var rows []ParentsRow
	for row := range decodeLines[ParentsRow](output) {
		rows = append(rows, row)
	}
	if len(rows) != 1 || rows[0].CommitId == "" {
		return ParentsRow{}, false
	}
	return rows[0], true
}

// DiffPaths lists the paths whose content differs between two revisions'
// trees: one json record per changed entry, with its source and target path
// (two paths for a rename, which changed both). Empty means the same tree.
func DiffPaths(from, to string) CommandArgs {
	return []string{"diff", "--from", PinRevision(from), "--to", PinRevision(to), "--color", "never", "--ignore-working-copy", "-T", diffPathsTemplate}
}

// ChangedPaths is DiffPaths for what one revision changes, against its parents
// (merged, for a merge).
func ChangedPaths(revision string) CommandArgs {
	return []string{"diff", "-r", PinRevision(revision), "--color", "never", "--ignore-working-copy", "-T", diffPathsTemplate}
}

// MergeBase lists the merge bases jj merges a merge's parent `next` onto the
// parents before it with (`heads(::(earlier) & ::next)`, its merged parent
// tree's base for that parent), one json commit id per line.
func MergeBase(earlier []string, next string) CommandArgs {
	terms := make([]string, len(earlier))
	for i, r := range earlier {
		terms[i] = PinRevision(r)
	}
	revset := "heads(::(" + strings.Join(terms, " | ") + ") & ::(" + PinRevision(next) + "))"
	return []string{"log", "-r", revset, "--no-graph", "--color", "never", "--ignore-working-copy", "-T", `json(commit_id) ++ "\n"`}
}

// ParseMergeBase reads MergeBase output: the commit ids, in order.
func ParseMergeBase(output string) []string {
	ids := []string{}
	for id := range decodeLines[string](output) {
		if id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

const diffPathsTemplate = `'{"source":' ++ json(source.path()) ++ ',"target":' ++ json(target.path()) ++ "}\n"`

// ParseDiffPaths reads DiffPaths/ChangedPaths output: every path it names,
// once each. false when a line isn't such a record: a path left out would
// read as unchanged, so the caller can't go on without it.
func ParseDiffPaths(output string) (map[string]bool, bool) {
	paths := map[string]bool{}
	ok := eachDiffPath(output, func(source, target string) {
		paths[source] = true
		paths[target] = true
	})
	return paths, ok
}

// ParseCopySources reads DiffPaths output for the paths that are the source
// of a rename or copy (a record whose source isn't its target). false as for
// ParseDiffPaths.
//
// A merge's ChangedPaths can leave such a path out: jj drops a deleted path
// that a copy record from any parent names as its source, even when the
// record's target isn't in the merge's diff (jj 0.40–0.48). DiffPaths from
// each parent names it.
func ParseCopySources(output string) (map[string]bool, bool) {
	sources := map[string]bool{}
	ok := eachDiffPath(output, func(source, target string) {
		if source != target {
			sources[source] = true
		}
	})
	return sources, ok
}

// eachDiffPath calls fn with each record's source and target path; false on a
// line that isn't such a record.
func eachDiffPath(output string, fn func(source, target string)) bool {
	for line := range strings.SplitSeq(output, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var row struct {
			Source string `json:"source"`
			Target string `json:"target"`
		}
		if json.Unmarshal([]byte(line), &row) != nil || row.Source == "" || row.Target == "" {
			return false
		}
		fn(row.Source, row.Target)
	}
	return true
}
