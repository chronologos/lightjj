package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/chronologos/lightjj/internal/jj"
	"github.com/chronologos/lightjj/internal/runner"
)

// Write preconditions. The UI captures content at one moment and writes it at a
// later one; in between a snapshot, a CLI command or an agent may have moved the
// target. The client says what it was looking at, the server snapshots, checks,
// and answers 409 with a machine-readable code instead of writing.
//
// X-JJ-Expect — "rev=commit_id,…": each rev must still resolve to that visible
// commit. Any endpoint that goes through runMutation honours it.
//
// maxExpect is the most rows the log serves (handleLog): a client can only
// expect what it was shown, so a squash of every row is guarded whole. Entries
// are checked a command line's worth at a time (jj.BatchExpectations): one jj
// call below ~210 entries with the log's 12-character ids, five at the cap.
// maxExpectBytes bounds the header itself.
const (
	expectHeader   = "X-JJ-Expect"
	maxExpect      = maxLogLimit
	maxExpectBytes = 32 << 10

	codeRevisionChanged = "revision_changed"
	codeWCMoved         = "wc_moved"
	codeContentChanged  = "content_changed"
	// Restore-from with own_changes: the version's own changes can't be told
	// from what the target's parents brought since (planOwnChanges).
	codeParentsChanged = "parents_changed"
	// A pinned id names no visible revision, or more than one (runMutation);
	// or set-to-remote's remote bookmark is conflicted (checkRemoteTarget).
	codeNotOneRevision = "not_one_revision"
	// Set-to-remote's remote bookmark doesn't exist (checkRemoteTarget): a
	// fetch deleted it since the client loaded the log, or it never existed.
	codeNoRemoteBookmark = "no_remote_bookmark"
	// A revision a mutation acts on, builds on or lands on names a hidden
	// commit (checkHidden).
	codeHiddenRevision = "hidden_revision"
	// A path a mutation names matches no file in the trees jj looked at
	// (runMutation): jj only warns, and exits 0.
	codePathsUnmatched = "paths_unmatched"
	// A squash of some files that jj would leave half done, with everything
	// above on the old copies (checkSquashSplit).
	codeSquashSplits = "squash_splits_history"
)

// expectIdRe admits change/commit ids only — never revset syntax.
var expectIdRe = regexp.MustCompile(`^[a-z0-9]{1,64}$`)

func parseExpect(header string) ([]jj.Expectation, error) {
	if header == "" {
		return nil, nil
	}
	pairs := strings.Split(header, ",")
	if len(pairs) > maxExpect || len(header) > maxExpectBytes {
		return nil, fmt.Errorf("%s: too many entries", expectHeader)
	}
	out := make([]jj.Expectation, 0, len(pairs))
	for _, p := range pairs {
		rev, commitId, ok := strings.Cut(strings.TrimSpace(p), "=")
		if !ok || !expectIdRe.MatchString(rev) || !expectIdRe.MatchString(commitId) {
			return nil, fmt.Errorf("%s: invalid entry %q", expectHeader, p)
		}
		out = append(out, jj.Expectation{Rev: rev, CommitId: commitId})
	}
	return out, nil
}

// checkExpect enforces the X-JJ-Expect header and returns its entries, which
// it has proven visible. On failure it has written the response. No header →
// no subprocess.
func (s *Server) checkExpect(ctx context.Context, w http.ResponseWriter, r *http.Request) ([]jj.Expectation, bool) {
	expected, err := parseExpect(r.Header.Get(expectHeader))
	if err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return nil, false
	}
	if len(expected) == 0 {
		return nil, true
	}
	// One jj call per batch that fits a command line (one, below ~210 entries);
	// the first that doesn't hold decides. Snapshot first: a dirty working copy is
	// a change the client hasn't seen. A command of its own, not one the look takes
	// itself: jj loads the repository before it scans the working copy, so that
	// look would miss an operation landing during the scan.
	batches := jj.BatchExpectations(expected, jj.ExpectRevsetBudget)
	out, snapErr, err := runner.RunAfter(ctx, s.Runner, jj.DebugSnapshot(), jj.ExpectedIdentities(batches[0]))
	if snapErr != nil {
		s.writeError(w, http.StatusInternalServerError, snapErr.Error())
		return nil, false
	}
	held := err == nil && expectationsHold(batches[0], out)
	for _, batch := range batches[1:] {
		if !held {
			break
		}
		out, err = s.Runner.Run(ctx, jj.ExpectedIdentities(batch))
		held = err == nil && expectationsHold(batch, out)
	}
	if !held {
		s.refreshOpId() // the snapshot may have advanced it; the header tells the client to reload
		what := shortID(expected[0].Rev)
		if len(expected) > 1 {
			what = fmt.Sprintf("one of %d revisions", len(expected))
		}
		s.writeConflict(w, codeRevisionChanged, what+" changed since you opened it")
		return nil, false
	}
	return expected, true
}

// checkHidden refuses a mutation whose revisions — the ones it rewrites, builds
// on or lands on — name a hidden commit (rewritten or abandoned). jj resolves a
// commit id, any prefix of one, and a change id's offset form (c/1) to hidden
// commits too, and acting on one brings it back (jj 0.40, 0.48): new, edit, a
// bookmark or a workspace on it makes it visible again; describe, restore,
// split, resolve, metaedit, rebasing it or squashing part of it rewrites it
// into a visible commit; for a rewritten commit, either is one more copy of its
// change, divergent with its current version. Rebasing onto an old version of
// a source's own descendant panics jj instead. A hidden row the log shows has
// no expect entry (commitIdOperandsExpect skips it), a destination typed into
// the `/` box has no row at all, and an API client sends what it likes.
//
// Skipped: a change id (change_id() names visible commits only), and a
// revision the expect header names, which checkExpect has just proven
// visible. It resolves against a fresh snapshot (checkExpect's, else its own),
// as the command will: typing @'s commit id over unsnapshotted edits would
// otherwise name the commit that snapshot hides. Abandon passes no revisions:
// jj skips a hidden one and says so, which is what was asked. Restore-from's
// `from` isn't one either: it only reads it (the evolog restores old
// versions). On failure it has written the response.
func (s *Server) checkHidden(ctx context.Context, w http.ResponseWriter, revs []string, expected []jj.Expectation) bool {
	revs = slices.DeleteFunc(slices.Clone(revs), func(rev string) bool {
		return !jj.MayNameHidden([]string{rev}) ||
			slices.ContainsFunc(expected, func(e jj.Expectation) bool { return e.Rev == rev })
	})
	if len(revs) == 0 {
		return true
	}
	out, err := s.Runner.Run(ctx, jj.HiddenAmong(revs, len(expected) == 0))
	if err != nil {
		// A revision that doesn't parse, or a pinned id that doesn't name one
		// revision: the command refuses it the same way, and runMutation answers
		// that refusal with its own code.
		return true
	}
	hidden := jj.ParseIdentities(string(out))
	if len(hidden) == 0 {
		return true
	}
	s.refreshOpId() // a snapshot, checkExpect's or its own, may have advanced it
	s.writeConflict(w, codeHiddenRevision, fmt.Sprintf(
		"%s is a hidden commit (rewritten or abandoned), and jj would bring it back", hidden[0].CommitId))
	return false
}

// checkSquashSplit refuses the squash of some files that jj gets wrong
// (jj.SquashLeavesOldCopies says which, and why): 409 squash_splits_history, nothing
// changed, and the way that works. jj would move the files and exit 0, but
// leave what is above on the old copies: two changes divergent, and in a
// straight line the moved files gone from @. Refused rather than done in two
// commands (keep the emptied revisions, then abandon them): the second can
// fail, or meet another process's change, and one undo would take back half.
//
// It takes two sources and a file selection, and --keep-emptied avoids it, so
// any other squash costs no look. A single source written as anything but an id
// may be a revset of several. Snapshots as checkHidden does, unless checkExpect
// has. A revision that doesn't name one commit goes on to the command, which
// refuses it with runMutation's code; any other failure is an error, since the
// squash could be the one to refuse. On failure it has written the response.
func (s *Server) checkSquashSplit(ctx context.Context, w http.ResponseWriter, req squashRequest, expected []jj.Expectation) bool {
	oneSource := len(req.Revisions) == 1 && (jj.IsChangeId(req.Revisions[0]) || jj.IsCommitId(req.Revisions[0]))
	if len(req.Files) == 0 || req.KeepEmptied || oneSource {
		return true
	}
	out, err := s.Runner.Run(ctx, jj.SquashLeavesOldCopies(jj.FromIDs(req.Revisions), req.Destination, req.Files, len(expected) == 0))
	if err != nil {
		if jj.NotOneRevision(err.Error()) {
			return true
		}
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return false
	}
	emptied := jj.ParseIdentities(string(out))
	if len(emptied) == 0 {
		return true
	}
	names := make([]string, len(emptied))
	for i, id := range emptied {
		names[i] = shortID(id.ChangeId)
	}
	list := strings.Join(names[:min(3, len(names))], ", ")
	below := "it"
	if len(names) > 1 {
		below = "them"
	}
	if n := len(names) - 3; n > 0 {
		list += fmt.Sprintf(" and %d more", n)
	}
	s.refreshOpId() // a snapshot, checkExpect's or its own, may have advanced it
	// "every": keep_emptied also keeps those that aren't named, emptied where
	// that does no harm.
	s.writeConflict(w, codeSquashSplits, fmt.Sprintf(
		"Nothing was squashed: this would empty %s but only part of a revision below %s, and jj can then leave everything above on the old copies. To do it, keep emptied revisions (e, or keep_emptied in the API), squash again, then abandon every squashed revision left empty",
		list, below))
	return false
}

// checkRemoteTarget is checkHidden for a command that lands the local bookmark
// on the remote bookmark name@remote's target (track, set-to-remote:
// bookmarkRemoteTargetMutation), in one look that also says whether the remote
// bookmark exists (jj.RemoteBookmarkTargets). Its refusals name the remote
// bookmark, since the user picked that, not the commit: 409 hidden_revision
// when a target is hidden. With mustExist (set-to-remote, which needs exactly
// one target, or jj fails the revset), also 409 no_remote_bookmark when there
// is no such remote bookmark (a fetch deleted it since the log was loaded is
// the usual case), and 409 not_one_revision when it is conflicted (more than
// one target). Each is a 409 with a code, as every refusal of a view gone
// stale: it carries X-JJ-Op-Id, so the client reloads what it acted on (a
// 404 carried none, and under /tab/ reads as the tab being gone).
// Snapshots as checkHidden does, unless checkExpect has. A look jj fails goes
// on to the command, as there. On failure it has written the response.
func (s *Server) checkRemoteTarget(ctx context.Context, w http.ResponseWriter, name, remote string, mustExist bool, expected []jj.Expectation) bool {
	out, err := s.Runner.Run(ctx, jj.RemoteBookmarkTargets(name, remote, len(expected) == 0))
	if err != nil {
		return true
	}
	targets := jj.ParseIdentities(string(out))
	ref := name + "@" + remote
	if len(targets) == 0 && mustExist {
		s.refreshOpId() // the snapshot may have advanced it
		s.writeConflict(w, codeNoRemoteBookmark, fmt.Sprintf("there is no remote bookmark %s (fetch to see what %s has now)", ref, remote))
		return false
	}
	if len(targets) > 1 && mustExist {
		s.refreshOpId()
		s.writeConflict(w, codeNotOneRevision, fmt.Sprintf(
			"%s is conflicted: it points to %d commits, and the bookmark can be set to one only (a fetch from %s usually settles it)", ref, len(targets), remote))
		return false
	}
	i := slices.IndexFunc(targets, func(id jj.RevIdentity) bool { return id.Hidden })
	if i < 0 {
		return true
	}
	s.refreshOpId()
	s.writeConflict(w, codeHiddenRevision, fmt.Sprintf(
		"%s is at %s, a hidden commit (rewritten or abandoned), and jj would bring it back", ref, targets[i].CommitId))
	return false
}

// expectationsHold reads what one ExpectedIdentities call printed (jj fails the
// call unless every rev still resolves to its commit): every commit is visible,
// and each expected commit id came back whole (the log showed it so;
// commit_id() matches a prefix).
func expectationsHold(expected []jj.Expectation, out []byte) bool {
	seen := map[string]bool{}
	for _, id := range jj.ParseIdentities(string(out)) {
		if id.Hidden {
			return false
		}
		seen[id.CommitId] = true
	}
	for _, e := range expected {
		if !seen[e.CommitId] {
			return false
		}
	}
	return true
}

// checkFileWrite enforces file-write's expect_change_id / expect_commit_id /
// base_commit_id. The base comparison is byte-exact via `jj file show`, so it
// works over SSH and needs no hashing in the browser.
//
// expect_commit_id binds the write to one copy of a divergent change, which a
// change id can't: every copy has it, and divergent copies of one conflict
// usually hold the same bytes, so the other two checks pass on the other copy
// too (`jj edit` onto it outside, before the client's log caught up). @ must be
// that commit, or a later version of the same copy (a snapshot, describe or
// rebase of it: inLineage).
//
// It returns @ as it read it, after its snapshot and before the write: what
// handleFileWrite compares with @ after the write to tell whether the save
// changed anything (rememberSave). Zero when there was no precondition to
// check (every save from the UI has one) or jj's answer didn't parse.
func (s *Server) checkFileWrite(ctx context.Context, w http.ResponseWriter, req fileWriteRequest, path string) (jj.RevIdentity, bool) {
	if req.ExpectChangeId == "" && req.ExpectCommitId == "" && req.BaseCommitId == "" {
		return jj.RevIdentity{}, true
	}
	// Snapshots too — also the safety net for the write itself: whatever is on disk now
	// becomes recoverable from the evolog before it is replaced.
	id, ok := s.checkWorkingCopy(ctx, w, req.ExpectChangeId, req.ExpectCommitId)
	if !ok {
		return jj.RevIdentity{}, false
	}
	// Same commit = same content. Otherwise something else changed: was it this file?
	if req.BaseCommitId != "" && id.CommitId != req.BaseCommitId && !s.fileUnchanged(ctx, "@", req.BaseCommitId, path, []byte(req.Content)) {
		s.refreshOpId()
		s.writeConflict(w, codeContentChanged, fmt.Sprintf("%s changed since you opened it", path))
		return jj.RevIdentity{}, false
	}
	return id, true
}

// checkWorkingCopy enforces the expect_change_id / expect_commit_id of the
// commands that act on whatever @ is (file-write, commit, a push that names
// nothing to push): @ must still be that change, and that commit or a later
// version of the same copy (inLineage).
// It snapshots first, as the command will: in a colocated repo that is when jj
// notices a `git commit` or `git checkout` made outside and moves @ off the
// change. It returns @ after that snapshot; zero when jj's answer didn't parse,
// which no expectation accepts. On failure it has written the response.
func (s *Server) checkWorkingCopy(ctx context.Context, w http.ResponseWriter, changeId, commitId string) (jj.RevIdentity, bool) {
	out, err := s.Runner.Run(ctx, jj.SnapshotIdentity("@"))
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return jj.RevIdentity{}, false
	}
	at, ok := jj.ParseIdentity(string(out))
	if !ok {
		at = jj.RevIdentity{}
	}
	moved := ""
	if changeId != "" && at.ChangeId != changeId {
		moved = changeId
	} else if commitId != "" && !(ok && s.inLineage(ctx, at, commitId)) {
		moved = commitId
	}
	if moved != "" {
		s.refreshOpId()
		s.writeConflict(w, codeWCMoved, fmt.Sprintf("the working copy is no longer at %s", shortID(moved)))
		return jj.RevIdentity{}, false
	}
	return at, true
}

// inLineage reports whether commit is at, or a version at was made from and
// replaced (jj.Lineage): hidden, and of at's change. A snapshot, describe or
// rebase of a copy hides the version it replaces, keeping the change. An
// earlier version still visible is another copy (`jj edit` of a rewritten
// commit revives it, divergent with what it became, whose evolog lists it),
// and one of another change was split off (`jj split` of @ leaves @ on a new
// change whose evolog lists the commit it split). Nor is at a version of
// commit when another visible copy of the change lists commit too: a copy made
// from commit before commit was revived goes on listing it once a snapshot or
// a save rewrites the revived one, and which of the two commit became can't be
// told. The evolog is read only when at isn't commit itself, and the other
// copies' only when it lists commit. Any of these that jj can't read refuses.
func (s *Server) inLineage(ctx context.Context, at jj.RevIdentity, commit string) bool {
	if at.CommitId == commit {
		return true
	}
	if listed, err := s.lists(ctx, at, commit); err != nil || !listed {
		return false
	}
	out, err := s.Runner.Run(ctx, jj.Identity(jj.ChangeCopiesRevset(at.ChangeId)))
	if err != nil {
		return false
	}
	for _, copy := range jj.ParseIdentities(string(out)) {
		if copy.CommitId == at.CommitId {
			continue
		}
		if listed, err := s.lists(ctx, copy, commit); err != nil || listed {
			return false
		}
	}
	return true
}

// lists reports whether at's evolog holds commit as a version of at's change
// that at replaced: hidden, and of at's change.
func (s *Server) lists(ctx context.Context, at jj.RevIdentity, commit string) (bool, error) {
	out, err := s.Runner.Run(ctx, jj.Lineage(at.CommitId))
	if err != nil {
		return false, err
	}
	for _, id := range jj.ParseIdentities(string(out)) {
		if id.CommitId == commit {
			return id.Hidden && id.ChangeId == at.ChangeId, nil
		}
	}
	return false, nil
}

// fileUnchanged reports whether path holds the same bytes at rev as at base.
// Missing on both sides = a new file, which is not a change. Nor is a file that
// already holds want (nil: none), the bytes about to be written there: writing
// them loses nothing, and it is what a save finds that the user presses again
// because the first one's answer never reached the page.
func (s *Server) fileUnchanged(ctx context.Context, rev, base, path string, want []byte) bool {
	var cur, was []byte
	var curErr, wasErr error
	var wg sync.WaitGroup
	wg.Go(func() { cur, curErr = s.Runner.ReadBytes(ctx, jj.FileShow(rev, path, false)) })
	wg.Go(func() { was, wasErr = s.Runner.ReadBytes(ctx, jj.FileShow(base, path, false)) })
	wg.Wait()
	if want != nil && curErr == nil && bytes.Equal(cur, want) {
		return true
	}
	return (curErr == nil) == (wasErr == nil) && bytes.Equal(cur, was)
}

// checkResolveBase enforces merge-resolve's base_commit_id: the commit the
// conflict was read from, at a revision that need not be @. If the file there
// has changed since (resolved or edited by hand, a parent rewritten so the
// conflict holds other sides), the resolution was built from a conflict that no
// longer exists, and it is refused with 409 content_changed — file-write's rule
// for @. A revision that is gone or hidden (a divergent commit id, rewritten
// outside) is refused with 409 revision_changed: resolving it would bring it back.
// A snapshot that fails (a stale or locked working copy) is jj's error, 500 as in
// checkFileWrite, not a change to the revision.
func (s *Server) checkResolveBase(ctx context.Context, w http.ResponseWriter, rev, base, path string) bool {
	if base == "" {
		return true
	}
	// Snapshot first: the revision may be @ by now, and its file is then on disk.
	if _, err := s.Runner.Run(ctx, jj.DebugSnapshot()); err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return false
	}
	// After a snapshot that worked, the read fails only when rev no longer names
	// one revision: gone (abandoned, a deleted bookmark) or divergent by now.
	out, err := s.Runner.Run(ctx, jj.Identity(rev))
	id, ok := jj.ParseIdentity(string(out))
	if err != nil || !ok || id.Hidden {
		s.refreshOpId()
		s.writeConflict(w, codeRevisionChanged, fmt.Sprintf("%s changed since you opened it", shortID(rev)))
		return false
	}
	if id.CommitId != base && !s.fileUnchanged(ctx, id.CommitId, base, path, nil) {
		s.refreshOpId()
		s.writeConflict(w, codeContentChanged, fmt.Sprintf("%s changed since you opened it", path))
		return false
	}
	return true
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// checkDescriptionBase enforces describe's and commit's base_commit_id: the
// commit the description editor read its text from. If rev's description is
// no longer that commit's — changed outside (the CLI, an agent, another tab)
// while the user typed — the write is refused with 409 content_changed rather
// than replacing text the user never saw. A rewrite that kept the description
// (a snapshot of @, a rebase) is not a conflict. Both descriptions are read
// with the same template, so the comparison is byte-exact; reads skip the
// snapshot (a description doesn't live in the working copy). Text that is
// already want, the one about to be set, is no conflict either (fileUnchanged's
// rule; jj ends a description with a newline).
func (s *Server) checkDescriptionBase(ctx context.Context, w http.ResponseWriter, rev, base, want string) bool {
	if base == "" {
		return true
	}
	var cur, was []byte
	var curErr, wasErr error
	var wg sync.WaitGroup
	wg.Go(func() { cur, curErr = s.Runner.Run(ctx, jj.GetDescription(rev)) })
	wg.Go(func() { was, wasErr = s.Runner.Run(ctx, jj.GetDescription(base)) })
	wg.Wait()
	if err := errors.Join(curErr, wasErr); err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return false
	}
	now, read := jj.ParseDescription(string(cur))
	saved := read && strings.TrimRight(now, "\n") == strings.TrimRight(want, "\n")
	if !bytes.Equal(cur, was) && !saved {
		s.refreshOpId() // tells the client to reload, so it sees the other text
		s.writeConflict(w, codeContentChanged, fmt.Sprintf("the description of %s changed since you opened it", shortID(rev)))
		return false
	}
	return true
}

// planOwnChanges plans restore-from's own_changes: version `from`'s own
// changes on the parents `to` has now, keeping what those parents brought.
// `jj restore --from from --into to` copies from's whole tree, which is that
// only where the two merged parent trees agree, so:
//   - the same parent commits: the whole tree;
//   - other ones, as many: only the paths either version changed against its
//     parents, when the parent trees agree on each. A path neither changed
//     has its parents' content in both, so left alone in `to` it keeps the new
//     parents' (a trunk the change was rebased onto). Of those paths it names
//     the ones whose content differs between the two (a path in neither tree
//     would make jj warn, unmatchedPaths), and `none()` when there is none;
//   - a changed path the parents changed too (or a file where they changed a
//     directory, or the reverse): from's copy would undo the parents' change
//     (or, one only `to` changed, keep a change the version didn't have), and
//     only a merge gives its content, which a restore can't do. Refused, 409
//     parents_changed, naming the paths and the way that merges (jj duplicate
//     onto `to`'s parents), never the restore that would undo them. So is a
//     change in the number of parents.
//
// Where the parent trees agree is read pairwise: parent i against parent i,
// and for a merge, each parent's merge base (MergeBase) against its
// counterpart, since jj merges parent i onto the ones before it from that
// base. A base that is several commits (jj merges them in turn) is refused.
// The reads skip the snapshot: they read what the restore will see, as
// checkExpect has snapshotted, or, with no expect header, the snapshot made
// here first. On failure it has written the response.
func (s *Server) planOwnChanges(ctx context.Context, w http.ResponseWriter, from, to string, expected []jj.Expectation) ([]string, bool) {
	if len(expected) == 0 {
		if _, err := s.Runner.Run(ctx, jj.DebugSnapshot()); err != nil {
			s.writeError(w, http.StatusInternalServerError, err.Error())
			return nil, false
		}
	}
	outs, ok := s.readAll(ctx, w, jj.Parents(from), jj.Parents(to))
	if !ok {
		return nil, false
	}
	was, ok1 := jj.ParseParents(outs[0])
	now, ok2 := jj.ParseParents(outs[1])
	if !ok1 || !ok2 {
		s.writeError(w, http.StatusInternalServerError, "could not read the parents of "+shortID(from)+" and "+shortID(to))
		return nil, false
	}
	// The restore acts on the commit these reads were of: rewritten since
	// (a rebase outside after them), it names nothing and fails, 409
	// not_one_revision, rather than undo what the rewrite brought.
	into := jj.RevisionAt(to, now.CommitId)
	if slices.Equal(was.Parents, now.Parents) {
		return jj.RestoreFromTo(from, into), true
	}
	refuse := func(why string) ([]string, bool) {
		s.refreshOpId() // a snapshot may have advanced it
		s.writeConflict(w, codeParentsChanged, why+fmt.Sprintf(
			". To merge it with jj: jj duplicate %s --onto %s- (a copy of the version on the current parents), then jj restore --from <the copy> --into %s, then jj abandon <the copy>", from, to, to))
		return nil, false
	}
	if len(was.Parents) != len(now.Parents) {
		return refuse(fmt.Sprintf("version %s has %d parents and %s has %d now, so which changes are the version's own can't be told from what its parents hold", shortID(from), len(was.Parents), shortID(to), len(now.Parents)))
	}
	// Pairs of commits whose trees must agree on a restored path: each pair
	// of parents and, for a merge, of merge bases.
	pairs := [][2]string{}
	for i, p := range was.Parents {
		pairs = append(pairs, [2]string{p, now.Parents[i]})
	}
	if n := len(was.Parents); n > 1 {
		reads := make([]jj.CommandArgs, 0, 2*(n-1))
		for i := 1; i < n; i++ {
			reads = append(reads, jj.MergeBase(was.Parents[:i], was.Parents[i]), jj.MergeBase(now.Parents[:i], now.Parents[i]))
		}
		if outs, ok = s.readAll(ctx, w, reads...); !ok {
			return nil, false
		}
		for i := 0; i < len(outs); i += 2 {
			old, cur := jj.ParseMergeBase(outs[i]), jj.ParseMergeBase(outs[i+1])
			if len(old) != 1 || len(cur) != 1 {
				return refuse(fmt.Sprintf("the parents of version %s or of %s have several merge bases, so where they agree can't be told", shortID(from), shortID(to)))
			}
			pairs = append(pairs, [2]string{old[0], cur[0]})
		}
	}
	// What each version changed, where the two differ, then where each pair
	// that isn't one commit differs.
	reads := []jj.CommandArgs{jj.ChangedPaths(from), jj.ChangedPaths(to), jj.DiffPaths(from, to)}
	for _, pair := range pairs {
		if pair[0] != pair[1] {
			reads = append(reads, jj.DiffPaths(pair[0], pair[1]))
		}
	}
	// A merge's ChangedPaths can leave out a path it deleted that a parent's
	// copy record names as a source (ParseCopySources): each parent's own
	// diff to the version names it. Only those sources count as changed:
	// every path of those diffs would take in what the other parents brought.
	nPaths := len(reads)
	if len(was.Parents) > 1 {
		for _, p := range was.Parents {
			reads = append(reads, jj.DiffPaths(p, from))
		}
		for _, p := range now.Parents {
			reads = append(reads, jj.DiffPaths(p, to))
		}
	}
	if outs, ok = s.readAll(ctx, w, reads...); !ok {
		return nil, false
	}
	sets := make([]map[string]bool, len(outs))
	for i, out := range outs {
		parse := jj.ParseDiffPaths
		if i >= nPaths {
			parse = jj.ParseCopySources
		}
		if sets[i], ok = parse(out); !ok {
			s.writeError(w, http.StatusInternalServerError, "could not read the paths changed between "+shortID(from)+" and "+shortID(to))
			return nil, false
		}
	}
	parentsChanged := map[string]bool{}
	for _, set := range sets[3:nPaths] {
		maps.Copy(parentsChanged, set)
	}
	changed := sets[0]
	maps.Copy(changed, sets[1])
	for _, set := range sets[nPaths:] {
		maps.Copy(changed, set)
	}
	var both, restore []string
	for path := range changed {
		if pathTouches(path, parentsChanged) {
			both = append(both, path)
		} else if sets[2][path] {
			restore = append(restore, path)
		}
	}
	if len(both) > 0 {
		slices.Sort(both)
		return refuse(fmt.Sprintf("%s changed in the parents %s has now (rebased since version %s), and in %s's own changes too (in that version or since), so bringing the version back on them needs a merge, which a restore can't do",
			quotedList(both, 3), shortID(to), shortID(from), shortID(to)))
	}
	slices.Sort(restore)
	return jj.RestorePathsFromTo(from, into, restore), true
}

// pathTouches reports whether restoring path would touch one of paths: the
// path itself, a directory above it (a file the parents replaced a directory
// with), or a path below it (a directory they added files to where the
// version has a file).
func pathTouches(path string, paths map[string]bool) bool {
	if paths[path] {
		return true
	}
	for dir := path; ; {
		i := strings.LastIndexByte(dir, '/')
		if i < 0 {
			break
		}
		if dir = dir[:i]; paths[dir] {
			return true
		}
	}
	for p := range paths {
		if strings.HasPrefix(p, path+"/") {
			return true
		}
	}
	return false
}

// readAll runs the read commands at once and returns their outputs in order.
// A revision that doesn't name exactly one commit (gone, or divergent since)
// answers 409 not_one_revision, as the command would; another error, 500. On
// failure it has written the response.
func (s *Server) readAll(ctx context.Context, w http.ResponseWriter, cmds ...jj.CommandArgs) ([]string, bool) {
	outs, err := s.runAll(ctx, cmds...)
	if err == nil {
		return outs, true
	}
	if jj.NotOneRevision(err.Error()) {
		s.refreshOpId()
		s.writeConflict(w, codeNotOneRevision, "a revision it names isn't exactly one commit: a change that is divergent or gone")
		return nil, false
	}
	s.writeError(w, http.StatusInternalServerError, err.Error())
	return nil, false
}

// runAll runs the read commands at once and returns their outputs in order;
// the first error, if any.
func (s *Server) runAll(ctx context.Context, cmds ...jj.CommandArgs) ([]string, error) {
	outs := make([]string, len(cmds))
	errs := make([]error, len(cmds))
	var wg sync.WaitGroup
	for i, args := range cmds {
		wg.Go(func() {
			out, err := s.Runner.Run(ctx, args)
			outs[i], errs[i] = string(out), err
		})
	}
	wg.Wait()
	return outs, errors.Join(errs...)
}

// quotedList names paths quoted, the first n of them, and how many more.
func quotedList(paths []string, n int) string {
	quoted := make([]string, 0, n)
	for _, p := range paths[:min(n, len(paths))] {
		quoted = append(quoted, strconv.Quote(p))
	}
	list := strings.Join(quoted, ", ")
	if len(paths) > n {
		list += fmt.Sprintf(" and %d more", len(paths)-n)
	}
	return list
}
