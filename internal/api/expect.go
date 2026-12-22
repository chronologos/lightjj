package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/chronologos/lightjj/internal/jj"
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
	// Restore-from with same_parents: the version was made on parents whose
	// content differs from the target's parents now (checkSameParents).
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
	// Snapshot first: a dirty working copy is a change the client hasn't seen.
	if _, err := s.Runner.Run(ctx, jj.DebugSnapshot()); err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return nil, false
	}
	// One jj call per batch that fits a command line (one, below ~210 entries);
	// the first that doesn't hold decides.
	held := true
	for _, batch := range jj.BatchExpectations(expected, jj.ExpectRevsetBudget) {
		if held = s.expectationsHold(ctx, batch); !held {
			break
		}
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

// expectationsHold runs one ExpectedIdentities call: every rev still resolves
// to its commit, visible, and each expected commit id came back whole (the log
// showed it so; commit_id() matches a prefix).
func (s *Server) expectationsHold(ctx context.Context, expected []jj.Expectation) bool {
	out, err := s.Runner.Run(ctx, jj.ExpectedIdentities(expected))
	if err != nil {
		return false
	}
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
	if req.BaseCommitId != "" && id.CommitId != req.BaseCommitId && !s.fileUnchanged(ctx, "@", req.BaseCommitId, path) {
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
// Missing on both sides = a new file, which is not a change.
func (s *Server) fileUnchanged(ctx context.Context, rev, base, path string) bool {
	var cur, was []byte
	var curErr, wasErr error
	var wg sync.WaitGroup
	wg.Go(func() { cur, curErr = s.Runner.ReadBytes(ctx, jj.FileShow(rev, path, false)) })
	wg.Go(func() { was, wasErr = s.Runner.ReadBytes(ctx, jj.FileShow(base, path, false)) })
	wg.Wait()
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
	if id.CommitId != base && !s.fileUnchanged(ctx, id.CommitId, base, path) {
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
// snapshot (a description doesn't live in the working copy).
func (s *Server) checkDescriptionBase(ctx context.Context, w http.ResponseWriter, rev, base string) bool {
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
	if !bytes.Equal(cur, was) {
		s.refreshOpId() // tells the client to reload, so it sees the other text
		s.writeConflict(w, codeContentChanged, fmt.Sprintf("the description of %s changed since you opened it", shortID(rev)))
		return false
	}
	return true
}

// checkSameParents enforces restore-from's same_parents: `jj restore --from
// from --to to` gives `to` from's whole tree, which is from's change only when
// from's parents hold what to's parents hold now. A version from before a
// rebase (onto a moved trunk, or below a parent edited since) would also undo
// the parents' new content inside `to`, which the evolog, showing each
// version's own changes, never showed. The same parent commits pass at once;
// one parent on each side passes when the two parents' trees are the same (a
// parent only reworded); anything else — other content, merges that differ —
// is refused with 409 parents_changed. On failure it has written the response.
func (s *Server) checkSameParents(ctx context.Context, w http.ResponseWriter, from, to string) bool {
	var fromOut, toOut []byte
	var fromErr, toErr error
	var wg sync.WaitGroup
	wg.Go(func() { fromOut, fromErr = s.Runner.Run(ctx, jj.Parents(from)) })
	wg.Go(func() { toOut, toErr = s.Runner.Run(ctx, jj.Parents(to)) })
	wg.Wait()
	if err := errors.Join(fromErr, toErr); err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return false
	}
	was, ok1 := jj.ParseParents(string(fromOut))
	now, ok2 := jj.ParseParents(string(toOut))
	if !ok1 || !ok2 {
		s.writeError(w, http.StatusInternalServerError, "could not read the parents of "+shortID(from)+" and "+shortID(to))
		return false
	}
	if slices.Equal(was.Parents, now.Parents) {
		return true
	}
	if len(was.Parents) == 1 && len(now.Parents) == 1 {
		out, err := s.Runner.Run(ctx, jj.DiffNames(was.Parents[0], now.Parents[0]))
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, err.Error())
			return false
		}
		if len(bytes.TrimSpace(out)) == 0 {
			return true
		}
	}
	s.writeConflict(w, codeParentsChanged, fmt.Sprintf(
		"version %s was made on other parents than %s has now (it was rebased since), so restoring its whole tree would also undo what changed in them. To do that anyway: jj restore --from %s --to %s",
		shortID(from), shortID(to), from, to))
	return false
}
