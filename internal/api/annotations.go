package api

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"regexp"
	"time"

	"github.com/chronologos/lightjj/internal/jj"
)

// Annotations are per-change_id review comments for agent-iteration workflows.
// Stored at $XDG_CONFIG_HOME/lightjj/annotations/{changeId}.json so spawned
// workspace instances on different ports share one store — localStorage would
// isolate by origin. Every handler keys the file by the change's 12-character
// id, whatever form of id the request names it by (annotationKey).
//
// The backend is a dumb CRUD store. Re-anchoring (line number drift across
// agent iterations) is computed client-side via /api/diff-range — the server
// doesn't know which commit_id is "current", and re-anchor math belongs with
// the diff parser that's already in the frontend.

// Annotation mirrors the frontend type. The server validates only ChangeId
// (routing) and ID (upsert/delete). Note: this is a typed struct, not a
// json.RawMessage — fields the frontend adds must be mirrored here or they're
// dropped on the unmarshal→marshal round-trip.
type Annotation struct {
	ID                string `json:"id"`
	ChangeId          string `json:"changeId"`
	FilePath          string `json:"filePath"`
	LineNum           int    `json:"lineNum"`
	Side              string `json:"side,omitempty"`
	LineContent       string `json:"lineContent"`
	Comment           string `json:"comment"`
	Severity          string `json:"severity,omitempty"`
	CreatedAt         int64  `json:"createdAt"`
	CreatedAtCommitId string `json:"createdAtCommitId"`
	Status            string `json:"status,omitempty"`
	// Resolution distinguishes addressed-vs-wontfix; Status:'resolved' alone
	// can't. fromAnnotation prefers this over Status when present.
	Resolution         string `json:"resolution,omitempty"`
	ResolvedAtCommitId string `json:"resolvedAtCommitId,omitempty"`
	// Author distinguishes agent-posted from user-posted comments. Absent =
	// "you" (the user). Agents should set a stable name so the frontend can
	// render the ⟐ prefix and offer "Hide author". Mirrors DocComment.Author —
	// without this the field was silently DROPPED on the unmarshal→marshal
	// round-trip (typed struct, not RawMessage; see comment on the type).
	Author string `json:"author,omitempty"`
}

func (a Annotation) GetID() string { return a.ID }

// annotationStore is the per-changeId annotation collection. Package-level
// (not a Server field) because annotation files are keyed by changeId alone —
// two tabs (separate Server instances) can address the same file, so the
// store's mutex must be shared across all of them.
var annotationStore = &jsonCollection[Annotation]{
	pathFor: annotationsPath,
	merge:   mergeAnnotation,
	stamp:   stampAnnotation,
	setID:   func(a *Annotation, id string) { a.ID = id },
}

// mergeAnnotation preserves an existing record's status/resolution/
// resolvedAtCommitId/createdAt when the incoming upsert omits them. The
// agent_api.md "Review loop" tells agents to re-POST with the same id to amend
// a comment and to poll resolution for the human's accept/reject; without this
// merge a re-POST that omits the resolution fields (which the agent has no
// reason to echo back) would silently wipe the human's decision.
func mergeAnnotation(existing, incoming Annotation) Annotation {
	if incoming.Resolution == "" {
		incoming.Resolution = existing.Resolution
		incoming.ResolvedAtCommitId = existing.ResolvedAtCommitId
	}
	// Status is a coarser legacy flag that tracks Resolution (the frontend's
	// resolveAs writes both). Preserve it under the same condition so the pair
	// stays consistent — preserving one without the other would render an
	// "open" card with a wontfix tag.
	if incoming.Status == "" {
		incoming.Status = existing.Status
	}
	if incoming.CreatedAt == 0 {
		incoming.CreatedAt = existing.CreatedAt
	}
	return incoming
}

// stampAnnotation server-stamps createdAt when the client omitted it (and no
// existing record carried one through the merge). The frontend store always
// sends one, but the agent_api.md POST example is the first producer that
// doesn't — without this stamp, agent annotations render as "56y" in
// CommentCard's relativeTime (epoch 0 falls through its nullish guard).
func stampAnnotation(a *Annotation) {
	if a.CreatedAt == 0 {
		a.CreatedAt = time.Now().UnixMilli()
	}
}

// changeId is embedded in a filesystem path — restrict to jj's charset
// (lowercase alphanum for change_ids, hex for commit_ids if used as fallback).
// This prevents path traversal (../, null bytes) and keeps filenames portable.
var changeIdRe = regexp.MustCompile(`^[a-z0-9]{1,64}$`)

func annotationsPath(changeId string) (string, error) {
	if !changeIdRe.MatchString(changeId) {
		return "", errors.New("invalid changeId")
	}
	dir, err := userConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "lightjj", "annotations", changeId+".json"), nil
}

// annotationKey is the store key for the change a request names: the change's
// id as the log shows it (jj's .short(), 12 characters). The UI names a change
// by that id, or by its commit id when the change is divergent or the row is
// hidden (effectiveId); agents name it by what jj, /api/log or the docs gave
// them: the full id, or a prefix. Each form used to be a file of its own, so an
// agent's comments never showed beside the user's, and a change's comments
// disappeared while it was divergent, with the ones written meanwhile lost once
// it was resolved. Comments a file of that kind holds move to the change's file
// the first time a request names the change by the same id, if it is 12 or
// more characters long (annotationStore.Fold).
//
// A change id of 12 or more characters is cut to 12 without asking jj: every
// request the UI makes for a change that isn't divergent. A shorter change id
// prefix, or a commit id or prefix of one (hidden commits too), is looked up,
// and refused when it names no change or begins more than one id. write says
// the request writes (POST, DELETE): its fold moves a corrupt change file
// aside, as the write would, and a fold that fails fails the request. 0 status
// on success.
func (s *Server) annotationKey(ctx context.Context, id string, write bool) (string, int, error) {
	if id == "" {
		return "", http.StatusBadRequest, errors.New("changeId required")
	}
	if len(id) > 64 {
		return "", http.StatusBadRequest, errors.New("invalid changeId: give a change id or a commit id")
	}
	key := ""
	if jj.IsChangeId(id) {
		key = id[:12]
	} else {
		args, ok := jj.IdIdentities(id)
		if !ok {
			return "", http.StatusBadRequest, errors.New("invalid changeId: give a change id or a commit id")
		}
		out, err := s.Runner.Run(ctx, args)
		if err != nil {
			if jj.AmbiguousIdPrefix(err.Error()) {
				return "", http.StatusBadRequest, fmt.Errorf("changeId %s begins more than one id: give more of it", id)
			}
			return "", http.StatusInternalServerError, err
		}
		// One change's commits: every copy of a divergent change, or one commit.
		rows := jj.ParseIdentities(string(out))
		if len(rows) == 0 {
			return "", http.StatusBadRequest, fmt.Errorf("changeId %s names no change or commit in this repository", id)
		}
		key = rows[0].ChangeId
	}
	// Only an id of 12 or more characters: a shorter change id prefix can come
	// to name another change than the one it named when its file was written
	// (change_id() sees visible commits only, so abandoning that change frees
	// the prefix), and its file stays where it is. A read whose fold fails is
	// logged and goes on with the change's own file; a write fails with it, so
	// it can't clear or amend comments the fold didn't bring in.
	if id != key && len(id) >= 12 {
		if err := annotationStore.Fold(id, key, func(a *Annotation) { a.ChangeId = key }, write); err != nil {
			if write {
				return "", storeErrStatus(err), err
			}
			log.Printf("annotations: moving %s.json into %s.json: %v", id, key, err)
		}
	}
	return key, 0, nil
}

// GET /api/annotations?changeId=X
func (s *Server) handleAnnotationsGet(w http.ResponseWriter, r *http.Request) {
	changeId, status, err := s.annotationKey(r.Context(), r.URL.Query().Get("changeId"), false)
	if err != nil {
		s.writeError(w, status, err.Error())
		return
	}
	anns, err := annotationStore.List(changeId)
	if err != nil {
		s.writeError(w, storeErrStatus(err), err.Error())
		return
	}
	s.writeJSON(w, r, http.StatusOK, anns)
}

// POST /api/annotations — upsert. Body is a single Annotation. Matched by ID
// within the file for its ChangeId; appended if not found.
func (s *Server) handleAnnotationsPost(w http.ResponseWriter, r *http.Request) {
	var ann Annotation
	if err := decodeBody(w, r, &ann); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if ann.ChangeId == "" || ann.ID == "" {
		s.writeError(w, http.StatusBadRequest, "changeId and id required")
		return
	}
	changeId, status, err := s.annotationKey(r.Context(), ann.ChangeId, true)
	if err != nil {
		s.writeError(w, status, err.Error())
		return
	}
	ann.ChangeId = changeId
	stored, err := annotationStore.Upsert(changeId, ann)
	if err != nil {
		s.writeError(w, storeErrStatus(err), err.Error())
		return
	}
	s.writeJSON(w, r, http.StatusOK, stored)
}

// DELETE /api/annotations?changeId=X&id=Y — remove by ID. If id is omitted,
// the entire file is deleted (clear all for this change).
func (s *Server) handleAnnotationsDelete(w http.ResponseWriter, r *http.Request) {
	changeId, status, err := s.annotationKey(r.Context(), r.URL.Query().Get("changeId"), true)
	if err != nil {
		s.writeError(w, status, err.Error())
		return
	}
	id := r.URL.Query().Get("id")
	if id == "" {
		err = annotationStore.DeleteAll(changeId)
	} else {
		err = annotationStore.Delete(changeId, id)
	}
	if err != nil {
		s.writeError(w, storeErrStatus(err), err.Error())
		return
	}
	w.WriteHeader(http.StatusOK)
}
