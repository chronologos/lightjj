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
const (
	expectHeader = "X-JJ-Expect"
	maxExpect    = 32 // api.ts EXPECT_MAX

	codeRevisionChanged = "revision_changed"
	codeWCMoved         = "wc_moved"
	codeContentChanged  = "content_changed"
)

// expectIdRe admits change/commit ids only — never revset syntax.
var expectIdRe = regexp.MustCompile(`^[a-z0-9]{1,64}$`)

type expectation struct{ rev, commitId string }

func parseExpect(header string) ([]expectation, error) {
	if header == "" {
		return nil, nil
	}
	pairs := strings.Split(header, ",")
	if len(pairs) > maxExpect {
		return nil, fmt.Errorf("%s: too many entries", expectHeader)
	}
	out := make([]expectation, 0, len(pairs))
	for _, p := range pairs {
		rev, commitId, ok := strings.Cut(strings.TrimSpace(p), "=")
		if !ok || !expectIdRe.MatchString(rev) || !expectIdRe.MatchString(commitId) {
			return nil, fmt.Errorf("%s: invalid entry %q", expectHeader, p)
		}
		out = append(out, expectation{rev, commitId})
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
	for _, e := range expected {
		out, err := s.Runner.Run(ctx, jj.Identity(e.rev))
		id, ok := jj.ParseIdentity(string(out))
		if err != nil || !ok || id.Hidden || id.CommitId != e.commitId {
			s.refreshOpId() // the snapshot may have advanced it; the header tells the client to reload
			s.writeConflict(w, codeRevisionChanged, fmt.Sprintf("%s changed since you opened it", shortID(e.rev)))
			return false
		}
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
	if req.BaseCommitId != "" && !(ok && id.CommitId == req.BaseCommitId) && !s.fileUnchanged(ctx, "@", req.BaseCommitId, path) {
		s.refreshOpId()
		s.writeConflict(w, codeContentChanged, fmt.Sprintf("%s changed since you opened it", path))
		return false
	}
	return true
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
func (s *Server) checkResolveBase(ctx context.Context, w http.ResponseWriter, rev, base, path string) bool {
	if base == "" {
		return true
	}
	// Snapshots too: the revision may be @ by now, and its file is then on disk.
	out, err := s.Runner.Run(ctx, jj.SnapshotIdentity(rev))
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
