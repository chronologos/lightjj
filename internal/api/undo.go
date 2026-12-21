package api

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/chronologos/lightjj/internal/jj"
)

const (
	// The operation undo would undo was made in another workspace (handleUndo).
	codeUndoOtherWorkspace = "undo_other_workspace"
	// The operation undo would undo is a working-copy snapshot (handleUndo).
	codeUndoSnapshot = "undo_snapshot"
)

// handleUndo runs `jj undo` when the operation it would undo is one the user
// can mean by "undo" in this tab, and refuses otherwise.
//
// `jj undo` restores the parent of the newest operation (or, after an undo,
// walks one further back: jj.UndoStackTarget), whoever made it. Two kinds of
// newest operation aren't the user's last action here:
//
//   - One made in another workspace. lightjj snapshots background workspace
//     tabs, and agents run jj there, so it is often a snapshot of another
//     working copy. jj 0.40 undoes it and reports success; jj 0.48 refuses
//     with a hint about flags lightjj can't pass. Refused on both, by name.
//   - A snapshot of this working copy: file edits saved since the last
//     operation (an editor, an agent), recorded by the snapshot loop or by
//     `jj undo`'s own snapshot. Undoing it takes those edits off disk and
//     leaves the action the user meant in place. jj does that on every
//     version; lightjj refuses.
//
// The op log's "Undo this operation" (jj op revert) still reverts any one
// operation, these included, and keeps everything after it.
//
// It snapshots first, so the operation it inspects is the one `jj undo` will
// see: undo's own snapshot then has nothing new to record. What remains is the
// moment between the inspection and jj taking its lock; an operation landing
// there is undone instead (jj 0.48 still refuses one from another workspace).
func (s *Server) handleUndo(w http.ResponseWriter, r *http.Request) {
	if err := decodeBody(w, r, &struct{}{}); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	resume := s.pauseSnapshot()
	defer resume()
	ctx, cancel := mutationContext(r)
	defer cancel()
	target, err := s.undoTarget(ctx)
	if err != nil {
		s.refreshOpId()
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if code, msg := s.undoRefusal(ctx, target); code != "" {
		s.refreshOpId() // the snapshot may have advanced it
		s.writeConflict(w, code, msg)
		return
	}
	s.runMutationReporting(w, r, jj.Undo(), "", nil, func(context.Context) map[string]string {
		return map[string]string{"undone": target.Description}
	})
}

// undoTarget snapshots the working copy, then reads the operation `jj undo`
// would undo now.
func (s *Server) undoTarget(ctx context.Context) (jj.OpInfo, error) {
	if _, err := s.Runner.Run(ctx, jj.DebugSnapshot()); err != nil {
		return jj.OpInfo{}, err
	}
	op, err := s.opAt(ctx, "")
	if err != nil {
		return jj.OpInfo{}, err
	}
	if restored, ok := jj.UndoStackTarget(op.Description); ok {
		return s.opAt(ctx, restored)
	}
	return op, nil
}

func (s *Server) opAt(ctx context.Context, at string) (jj.OpInfo, error) {
	out, err := s.Runner.Run(ctx, jj.OpAt(at))
	if err != nil {
		return jj.OpInfo{}, err
	}
	op, ok := jj.ParseOpInfo(string(out))
	if !ok {
		return jj.OpInfo{}, fmt.Errorf("couldn't read the operation to undo")
	}
	return op, nil
}

// undoRefusal says why `jj undo` mustn't undo target from this tab, or returns
// an empty code. A workspace name jj can't settle (pickCurrentWorkspace)
// skips the workspace check rather than refuse every undo.
func (s *Server) undoRefusal(ctx context.Context, target jj.OpInfo) (code, msg string) {
	what := fmt.Sprintf("%s (%s)", shortID(target.ID), firstLine(target.Description))
	if target.Workspace != "" {
		if ours := s.resolveWsName(ctx); ours != "" && ours != target.Workspace {
			return codeUndoOtherWorkspace, fmt.Sprintf(
				"Undo would reverse %s, made in workspace %q, not this one, so nothing was undone. "+
					"Undo it from that workspace's tab, or choose an operation to undo in the op log.",
				what, target.Workspace)
		}
	}
	if target.Snapshot {
		return codeUndoSnapshot, fmt.Sprintf(
			"Undo would reverse %s, a snapshot of files changed in this working copy, and take those "+
				"changes off disk, so nothing was undone. To undo an earlier operation, choose it in the op log.",
			what)
	}
	return "", ""
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}
