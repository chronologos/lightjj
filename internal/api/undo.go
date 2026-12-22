package api

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/chronologos/lightjj/internal/jj"
	"github.com/chronologos/lightjj/internal/runner"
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
//     version; lightjj refuses. The snapshot of a save made in this tab
//     (handleFileWrite: an editor save, a conflict resolution) is that
//     action, and is undone (rememberSave).
//
// The op log's "Undo this operation" (jj op revert) still reverts any one
// operation, these included, and keeps everything after it.
//
// It snapshots first, so the operation it inspects is the one `jj undo` will
// see: undo's own snapshot then has nothing new to record. What remains is the
// moment between the inspection and jj taking its lock (one op log read, two
// after an undo). An operation landing there, say another tab's snapshot, is
// undone instead (jj 0.48 still refuses one from another workspace). So the
// inspection comes last: the workspace name is looked up alongside it, and
// when the name comes back later, or either fails, the inspection is made again.
func (s *Server) handleUndo(w http.ResponseWriter, r *http.Request) {
	if err := decodeBody(w, r, &struct{}{}); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	resume := s.pauseSnapshot()
	defer resume()
	ctx, cancel := mutationContext(r)
	defer cancel()
	name := make(chan string, 1)
	go func() {
		defer close(name)
		name <- s.resolveWsName(ctx)
	}()
	target, err := s.undoTarget(ctx)
	ours, again := "", false
	select {
	case ours = <-name:
	default:
		ours, again = <-name, true
	}
	if ours == "" || err != nil {
		// An SSH server that allows one session at a time refuses one of the two.
		// Ask again one after the other: without a name undoRefusal skips the
		// workspace check. A name the first try found stands if this one finds none.
		again = true
		if name := s.resolveWsName(ctx); name != "" {
			ours = name
		}
	}
	if again {
		target, err = s.undoTarget(ctx)
	}
	if err != nil {
		s.refreshOpId()
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if code, msg := s.undoRefusal(target, ours); code != "" {
		s.refreshOpId() // the snapshot may have advanced it
		s.writeConflict(w, code, msg)
		return
	}
	s.runMutationReporting(w, r, jj.Undo(), "", nil, func(context.Context) map[string]string {
		return map[string]string{"undone": target.Description}
	})
}

// undoTarget snapshots the working copy, then reads the operation `jj undo`
// would undo now. Two commands, as in checkExpect: `jj op log` taking the
// snapshot itself would miss an operation landing while it scans.
func (s *Server) undoTarget(ctx context.Context) (jj.OpInfo, error) {
	out, snapErr, err := runner.RunAfter(ctx, s.Runner, jj.DebugSnapshot(), jj.OpAt(""))
	if snapErr != nil {
		return jj.OpInfo{}, snapErr
	}
	op, err := parseUndoOp(out, err)
	if err != nil {
		return jj.OpInfo{}, err
	}
	if restored, ok := jj.UndoStackTarget(op.Description); ok {
		return parseUndoOp(s.Runner.Run(ctx, jj.OpAt(restored)))
	}
	return op, nil
}

// parseUndoOp reads what a jj.OpAt command returned.
func parseUndoOp(out []byte, err error) (jj.OpInfo, error) {
	if err != nil {
		return jj.OpInfo{}, err
	}
	op, ok := jj.ParseOpInfo(string(out))
	if !ok {
		return jj.OpInfo{}, fmt.Errorf("couldn't read the operation to undo")
	}
	return op, nil
}

// undoRefusal says why `jj undo` mustn't undo target from this tab, given
// this tab's workspace name, or returns an empty code. A name jj can't settle
// ("", pickCurrentWorkspace) skips the workspace check rather than refuse
// every undo; jj 0.48 still refuses another workspace's operation itself.
func (s *Server) undoRefusal(target jj.OpInfo, ours string) (code, msg string) {
	what := fmt.Sprintf("%s (%s)", shortID(target.ID), firstLine(target.Description))
	if target.Workspace != "" && ours != "" && ours != target.Workspace {
		return codeUndoOtherWorkspace, fmt.Sprintf(
			"Undo would reverse %s, made in workspace %q, not your last action here, so nothing was undone. "+
				"To undo your own action, find it in the op log (4) and choose Undo this operation.",
			what, target.Workspace)
	}
	if target.Snapshot && !s.isSave(target.ID) {
		where := "this working copy"
		if target.Workspace != "" && target.Workspace != ours {
			where = fmt.Sprintf("workspace %q", target.Workspace)
		}
		return codeUndoSnapshot, fmt.Sprintf(
			"Undo would reverse %s: files changed in %s after your last action, and undoing it would take "+
				"them off disk, so nothing was undone. To undo your last action and keep the files, "+
				"choose Undo this operation on it in the op log (4).",
			what, where)
	}
	return "", ""
}

// maxSavedOps bounds savedOps: undo walks back one save per press.
const maxSavedOps = 32

// rememberSave records the operation a file save in this tab just made (the
// op-id refreshed right after its snapshot; "" when that read failed).
func (s *Server) rememberSave(opId string) {
	if opId == "" {
		return
	}
	s.savedOpsMu.Lock()
	defer s.savedOpsMu.Unlock()
	s.savedOps = append(s.savedOps, opId)
	if len(s.savedOps) > maxSavedOps {
		s.savedOps = s.savedOps[len(s.savedOps)-maxSavedOps:]
	}
}

// isSave reports whether the operation (a full id) is one rememberSave
// recorded (op-ids are cached short, as a prefix).
func (s *Server) isSave(id string) bool {
	s.savedOpsMu.Lock()
	defer s.savedOpsMu.Unlock()
	return slices.ContainsFunc(s.savedOps, func(saved string) bool { return strings.HasPrefix(id, saved) })
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}
