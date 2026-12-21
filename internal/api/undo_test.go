package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/chronologos/lightjj/internal/jj"
	"github.com/chronologos/lightjj/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// opRecord is one OpAt line, as jj prints it: workspace in its symbol form.
func opRecord(id, description, workspace string, snapshot bool) []byte {
	b, _ := json.Marshal(map[string]any{"id": id, "description": description, "workspace": workspace, "snapshot": snapshot})
	return append(b, '\n')
}

// workspaceRecords is WorkspaceList output with `current` the current one.
func workspaceRecords(current string, others ...string) []byte {
	var out []byte
	for i, name := range append([]string{current}, others...) {
		b, _ := json.Marshal(map[string]any{"name": name, "change_id": "c", "commit_id": "d", "current": i == 0})
		out = append(append(out, b...), '\n')
	}
	return out
}

// expectUndoChecks sets up what handleUndo reads before `jj undo` when the
// newest operation is this workspace's own, not a snapshot.
func expectUndoChecks(r *testutil.MockRunner) {
	r.Expect(jj.DebugSnapshot()).SetOutput(nil)
	r.Expect(jj.OpAt("")).SetOutput(opRecord("aaaa1111bbbb2222", "describe commit 1234", "default@", false))
	r.Expect(jj.WorkspaceList()).SetOutput(workspaceRecords("default", "two"))
}

func postUndo(t *testing.T, srv *Server) (*httptest.ResponseRecorder, map[string]string) {
	t.Helper()
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/undo", []byte("{}")))
	var resp map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp), w.Body.String())
	return w, resp
}

func TestHandleUndo(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	expectUndoChecks(runner)
	runner.Expect(jj.Undo()).SetOutput([]byte(""))
	defer runner.Verify()

	w, resp := postUndo(t, newTestServer(runner))
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "describe commit 1234", resp["undone"], "the toast names what was undone")
}

func TestHandleUndo_RunnerError(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	expectUndoChecks(runner)
	runner.Expect(jj.Undo()).SetError(errors.New("undo failed"))
	defer runner.Verify()

	w, resp := postUndo(t, newTestServer(runner))
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.Equal(t, "undo failed", resp["error"])
}

// A failing snapshot (a stale working copy, a held lock) would fail `jj undo`
// the same way; nothing else runs.
func TestHandleUndo_SnapshotFails(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.WorkspaceList()).SetOutput(workspaceRecords("default"))
	runner.Expect(jj.DebugSnapshot()).SetError(errors.New("working copy is stale"))
	defer runner.Verify()

	w, resp := postUndo(t, newTestServer(runner))
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.Equal(t, "working copy is stale", resp["error"])
}

func TestHandleUndo_RefusesOtherWorkspace(t *testing.T) {
	for symbol, name := range map[string]string{"two@": "two", `"my ws"@`: "my ws"} {
		t.Run(symbol, func(t *testing.T) {
			runner := testutil.NewMockRunner(t)
			runner.Expect(jj.DebugSnapshot()).SetOutput(nil)
			runner.Expect(jj.OpAt("")).SetOutput(opRecord("0123456789abcdef", "snapshot working copy", symbol, true))
			runner.Expect(jj.WorkspaceList()).SetOutput(workspaceRecords("default", "two", "my ws"))
			defer runner.Verify() // and jj undo never runs: the mock fails on it

			w, resp := postUndo(t, newTestServer(runner))
			assert.Equal(t, http.StatusConflict, w.Code)
			assert.Equal(t, codeUndoOtherWorkspace, resp["code"])
			assert.Contains(t, resp["error"], "01234567 (snapshot working copy)")
			assert.Contains(t, resp["error"], fmt.Sprintf("workspace %q", name))
			assert.Equal(t, "abc123", w.Header().Get("X-JJ-Op-Id"), "the client reloads what the snapshot changed")
		})
	}
}

func TestHandleUndo_RefusesSnapshot(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.DebugSnapshot()).SetOutput(nil)
	runner.Expect(jj.OpAt("")).SetOutput(opRecord("0123456789abcdef", "snapshot working copy", "default@", true))
	runner.Expect(jj.WorkspaceList()).SetOutput(workspaceRecords("default"))
	defer runner.Verify()

	w, resp := postUndo(t, newTestServer(runner))
	assert.Equal(t, http.StatusConflict, w.Code)
	assert.Equal(t, codeUndoSnapshot, resp["code"])
	assert.Contains(t, resp["error"], "take those changes off disk")
}

// After an undo, `jj undo` undoes the operation that undo restored to, so
// that is the one checked.
func TestHandleUndo_FollowsUndoStack(t *testing.T) {
	const restored = "07e8a59e2b5d0c0af5fbe0086236498267bb9b5c"
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.DebugSnapshot()).SetOutput(nil)
	runner.Expect(jj.OpAt("")).SetOutput(opRecord("ffff", "undo: restore to operation "+restored, "default@", false))
	runner.Expect(jj.OpAt(restored)).SetOutput(opRecord(restored, "snapshot working copy", "two@", true))
	runner.Expect(jj.WorkspaceList()).SetOutput(workspaceRecords("default", "two"))
	defer runner.Verify()

	w, resp := postUndo(t, newTestServer(runner))
	assert.Equal(t, http.StatusConflict, w.Code)
	assert.Equal(t, codeUndoOtherWorkspace, resp["code"])
}

// An operation made outside any workspace needs no workspace check; one jj
// can't place this tab in (two workspaces share @, no path recorded) skips it.
func TestHandleUndo_NoWorkspaceToCompare(t *testing.T) {
	t.Run("operation from no workspace", func(t *testing.T) {
		runner := testutil.NewMockRunner(t)
		runner.Expect(jj.DebugSnapshot()).SetOutput(nil)
		runner.Expect(jj.OpAt("")).SetOutput(opRecord("aaaa", "add workspace 'two'", "", false))
		runner.Expect(jj.WorkspaceList()).SetOutput(workspaceRecords("default", "two"))
		runner.Expect(jj.Undo()).SetOutput(nil)
		defer runner.Verify()
		w, _ := postUndo(t, newTestServer(runner))
		assert.Equal(t, http.StatusOK, w.Code)
	})
	// Unknown, a snapshot is still refused, and the message names its
	// workspace rather than call it this working copy.
	t.Run("this tab's workspace unknown, a snapshot", func(t *testing.T) {
		runner := testutil.NewMockRunner(t)
		runner.Expect(jj.DebugSnapshot()).SetOutput(nil)
		runner.Expect(jj.OpAt("")).SetOutput(opRecord("aaaa", "snapshot working copy", "two@", true))
		runner.Expect(jj.WorkspaceList()).SetOutput(append(workspaceRecords("default"), workspaceRecords("two")...))
		defer runner.Verify()
		w, resp := postUndo(t, newTestServer(runner))
		assert.Equal(t, http.StatusConflict, w.Code)
		assert.Equal(t, codeUndoSnapshot, resp["code"])
		assert.Contains(t, resp["error"], `files changed in workspace "two"`)
	})
	t.Run("this tab's workspace unknown", func(t *testing.T) {
		runner := testutil.NewMockRunner(t)
		runner.Expect(jj.DebugSnapshot()).SetOutput(nil)
		runner.Expect(jj.OpAt("")).SetOutput(opRecord("aaaa", "new empty commit", "two@", false))
		both := append(workspaceRecords("default"), workspaceRecords("two")...)
		runner.Expect(jj.WorkspaceList()).SetOutput(both)
		runner.Expect(jj.Undo()).SetOutput(nil)
		defer runner.Verify()
		w, _ := postUndo(t, newTestServer(runner))
		assert.Equal(t, http.StatusOK, w.Code)
	})
}

// The snapshot a save in this tab recorded is the user's action: undone.
func TestHandleUndo_UndoesOwnSave(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.DebugSnapshot()).SetOutput(nil)
	runner.Expect(jj.OpAt("")).SetOutput(opRecord("abc123def456789", "snapshot working copy", "default@", true))
	runner.Expect(jj.WorkspaceList()).SetOutput(workspaceRecords("default"))
	runner.Expect(jj.Undo()).SetOutput(nil)
	defer runner.Verify()

	srv := newTestServer(runner)
	srv.rememberSave("abc123def456")
	w, _ := postUndo(t, srv)
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestRememberSave_Bounded(t *testing.T) {
	srv := newTestServer(testutil.NewMockRunner(t))
	srv.rememberSave("")
	for i := range maxSavedOps + 5 {
		srv.rememberSave(fmt.Sprintf("%012x", i))
	}
	assert.Len(t, srv.savedOps, maxSavedOps)
	assert.False(t, srv.isSave(fmt.Sprintf("%012x", 0)+"ff"), "the oldest fell off")
	assert.True(t, srv.isSave(fmt.Sprintf("%012x", maxSavedOps+4)+"ff"))
}
