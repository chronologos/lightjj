package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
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
// expect what it was shown, so a squash of every row is guarded whole. All
// entries are checked in one jj command (tested at the cap on jj 0.40 and 0.48),
// whose revset takes ~64 bytes an entry plus its ids: 76 KB at the cap with the
// log's 12-character ids. maxExpectBytes keeps longer ids from pushing it past
// the 128 KiB one argument may hold (SSH hands the whole command to the remote
// shell as one); at both caps it stays under 100 KB.
const (
	expectHeader   = "X-JJ-Expect"
	maxExpect      = maxLogLimit
	maxExpectBytes = 32 << 10

	codeRevisionChanged = "revision_changed"
	codeWCMoved         = "wc_moved"
	codeContentChanged  = "content_changed"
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

// checkExpect enforces the X-JJ-Expect header. On failure it has written the
// response. No header → no subprocess.
func (s *Server) checkExpect(ctx context.Context, w http.ResponseWriter, r *http.Request) bool {
	expected, err := parseExpect(r.Header.Get(expectHeader))
	if err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return false
	}
	if len(expected) == 0 {
		return true
	}
	// Snapshot first: a dirty working copy is a change the client hasn't seen.
	if _, err := s.Runner.Run(ctx, jj.DebugSnapshot()); err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return false
	}
	out, err := s.Runner.Run(ctx, jj.ExpectedIdentities(expected))
	seen := map[string]bool{}
	held := err == nil
	for _, id := range jj.ParseIdentities(string(out)) {
		seen[id.CommitId] = true
		held = held && !id.Hidden
	}
	for _, e := range expected {
		held = held && seen[e.CommitId] // the whole id, as the log showed it: commit_id() took a prefix
	}
	if !held {
		s.refreshOpId() // the snapshot may have advanced it; the header tells the client to reload
		what := shortID(expected[0].Rev)
		if len(expected) > 1 {
			what = fmt.Sprintf("one of %d revisions", len(expected))
		}
		s.writeConflict(w, codeRevisionChanged, what+" changed since you opened it")
		return false
	}
	return true
}

// checkFileWrite enforces file-write's expect_change_id / base_commit_id. The
// base comparison is byte-exact via `jj file show`, so it works over SSH and
// needs no hashing in the browser.
func (s *Server) checkFileWrite(ctx context.Context, w http.ResponseWriter, req fileWriteRequest, path string) bool {
	if req.ExpectChangeId == "" && req.BaseCommitId == "" {
		return true
	}
	// Snapshots too — also the safety net for the write itself: whatever is on disk now
	// becomes recoverable from the evolog before it is replaced.
	out, err := s.Runner.Run(ctx, jj.SnapshotIdentity("@"))
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return false
	}
	id, ok := jj.ParseIdentity(string(out))
	if req.ExpectChangeId != "" && (!ok || id.ChangeId != req.ExpectChangeId) {
		s.refreshOpId()
		s.writeConflict(w, codeWCMoved, fmt.Sprintf("the working copy is no longer at %s", shortID(req.ExpectChangeId)))
		return false
	}
	// Same commit = same content. Otherwise something else changed: was it this file?
	if req.BaseCommitId != "" && !(ok && id.CommitId == req.BaseCommitId) {
		var cur, base []byte
		var curErr, baseErr error
		var wg sync.WaitGroup
		wg.Go(func() { cur, curErr = s.Runner.ReadBytes(ctx, jj.FileShow("@", path, false)) })
		wg.Go(func() { base, baseErr = s.Runner.ReadBytes(ctx, jj.FileShow(req.BaseCommitId, path, false)) })
		wg.Wait()
		// Missing on both sides = a new file, which is not a conflict.
		if (curErr == nil) != (baseErr == nil) || !bytes.Equal(cur, base) {
			s.refreshOpId()
			s.writeConflict(w, codeContentChanged, fmt.Sprintf("%s changed since you opened it", path))
			return false
		}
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
