package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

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

// undoOrderRunner answers undo's two concurrent look-ups in a fixed order.
// With nameLast, the workspace name comes back only after the first look at the
// newest operation, and another workspace's operation has landed by then.
type undoOrderRunner struct {
	*testutil.MockRunner
	nameLast bool
	looked   chan struct{} // closed by the first look at the newest operation
	named    chan struct{} // closed once the workspace name was asked for
	looks    int
}

func (r *undoOrderRunner) Run(ctx context.Context, args []string) ([]byte, error) {
	switch {
	case slices.Equal(args, jj.WorkspaceList()):
		close(r.named)
		if r.nameLast {
			<-r.looked
			time.Sleep(time.Millisecond) // the handler has the operation by now
		}
		return workspaceRecords("default", "two"), nil
	case slices.Equal(args, jj.OpAt("")):
		<-r.named // both are under way: neither waits for the other
		if r.looks++; r.looks == 1 {
			if !r.nameLast {
				time.Sleep(time.Millisecond) // the handler has the name by now
			}
			close(r.looked)
			return opRecord("aaaa", "describe commit 1234", "default@", false), nil
		}
		return opRecord("bbbb", "new empty commit", "two@", false), nil
	}
	return r.MockRunner.Run(ctx, args)
}

// Undo acts on the operation it looked at, so nothing may come between the two:
// a workspace name that is slow to come back mustn't leave time for another
// workspace's operation to land unseen.
func TestHandleUndo_LooksAtTheOperationLast(t *testing.T) {
	post := func(t *testing.T, nameLast bool, mock *testutil.MockRunner) (r *undoOrderRunner, w *httptest.ResponseRecorder, resp map[string]string) {
		mock.Allow(jj.CurrentOpId()).SetOutput([]byte("abc123"))
		mock.Allow(jj.DebugSnapshot()).SetOutput(nil)
		synctest.Test(t, func(t *testing.T) { // a Sleep ends only once the handler waits
			r = &undoOrderRunner{MockRunner: mock, nameLast: nameLast, looked: make(chan struct{}), named: make(chan struct{})}
			w, resp = postUndo(t, NewServer(r, ""))
		})
		return r, w, resp
	}
	t.Run("the name comes back last: looks again", func(t *testing.T) {
		r, w, resp := post(t, true, testutil.NewMockRunner(t)) // jj undo fails the mock
		assert.Equal(t, 2, r.looks)
		assert.Equal(t, http.StatusConflict, w.Code)
		assert.Equal(t, codeUndoOtherWorkspace, resp["code"])
	})
	t.Run("the operation comes back last: one look", func(t *testing.T) {
		mock := testutil.NewMockRunner(t)
		mock.Expect(jj.Undo()).SetOutput(nil)
		defer mock.Verify()
		r, w, _ := post(t, false, mock)
		assert.Equal(t, 1, r.looks)
		assert.Equal(t, http.StatusOK, w.Code)
	})
}

// refusingRunner fails the first `times` calls of one of undo's look-ups, as an
// SSH server that allows one session at a time fails the one that comes second.
// Once it has, that server takes the next command only with none under way.
type refusingRunner struct {
	*testutil.MockRunner
	refuse  []string
	times   int
	second  []string // the second call of this one fails as well
	mu      sync.Mutex
	running int
	refused bool
	overlap bool       // a command started beside another after a refusal
	calls   [][]string // in order of their start
}

func (r *refusingRunner) Run(ctx context.Context, args []string) ([]byte, error) {
	r.mu.Lock()
	r.calls = append(r.calls, args)
	r.overlap = r.overlap || r.refused && r.running > 0
	r.running++
	refuse := slices.Equal(args, r.refuse) && r.times > 0
	if refuse {
		r.times--
	}
	nth := 0
	for _, c := range r.calls {
		if slices.Equal(c, args) {
			nth++
		}
	}
	refuse = refuse || nth == 2 && slices.Equal(args, r.second)
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.running--
		r.refused = r.refused || refuse
	}()
	if refuse {
		return nil, errors.New("exit code 255: Session open refused by peer")
	}
	return r.MockRunner.Run(ctx, args)
}

// Undo's two look-ups run beside each other, and a server may refuse one of
// them for that. Such a refusal decides nothing: undo answers what it would had
// it asked one after the other.
func TestHandleUndo_ALookUpIsRefused(t *testing.T) {
	postSecond := func(t *testing.T, refuse []string, times int, second []string, opWorkspace string, undone bool) (*refusingRunner, *httptest.ResponseRecorder, map[string]string) {
		mock := testutil.NewMockRunner(t)
		mock.Allow(jj.CurrentOpId()).SetOutput([]byte("abc123"))
		mock.Allow(jj.DebugSnapshot()).SetOutput(nil)
		mock.Allow(jj.OpAt("")).SetOutput(opRecord("aaaa", "new empty commit", opWorkspace, false))
		mock.Allow(jj.WorkspaceList()).SetOutput(workspaceRecords("default", "two"))
		if undone { // else jj undo fails the mock
			mock.Expect(jj.Undo()).SetOutput(nil)
		}
		defer mock.Verify()
		r := &refusingRunner{MockRunner: mock, refuse: refuse, times: times, second: second}
		w, resp := postUndo(t, NewServer(r, ""))
		assert.False(t, r.overlap, "asks again one at a time")
		return r, w, resp
	}
	post := func(t *testing.T, refuse []string, times int, opWorkspace string, undone bool) (*refusingRunner, *httptest.ResponseRecorder, map[string]string) {
		return postSecond(t, refuse, times, nil, opWorkspace, undone)
	}
	for name, refuse := range map[string][]string{
		"the workspace name": jj.WorkspaceList(),
		"the snapshot":       jj.DebugSnapshot(),
		"the operation":      jj.OpAt(""),
	} {
		t.Run(name+", another workspace's operation", func(t *testing.T) {
			_, w, resp := post(t, refuse, 1, "two@", false)
			assert.Equal(t, http.StatusConflict, w.Code, resp)
			assert.Equal(t, codeUndoOtherWorkspace, resp["code"])
		})
		t.Run(name+", the user's own operation", func(t *testing.T) {
			r, w, resp := post(t, refuse, 1, "default@", true)
			assert.Equal(t, http.StatusOK, w.Code, resp)
			// The op-id read that follows jj undo, which itself isn't a Run.
			undo := slices.IndexFunc(r.calls, func(c []string) bool { return slices.Equal(c, jj.CurrentOpId()) })
			require.GreaterOrEqual(t, undo, 3)
			assert.Equal(t, [][]string{jj.WorkspaceList(), jj.DebugSnapshot(), jj.OpAt("")}, r.calls[undo-3:undo], "the look at the operation comes last")
		})
	}
	// Refused on its own too, the name stays unknown, and undo goes on without
	// the workspace check, as for a tab jj can't place (undoRefusal).
	t.Run("the workspace name, twice", func(t *testing.T) {
		_, w, resp := post(t, jj.WorkspaceList(), 2, "two@", true)
		assert.Equal(t, http.StatusOK, w.Code, resp)
	})
	// Known from the first try, the name isn't lost when only the second fails.
	for name, refuse := range map[string][]string{"the snapshot": jj.DebugSnapshot(), "the operation": jj.OpAt("")} {
		t.Run(name+", then the workspace name", func(t *testing.T) {
			_, w, resp := postSecond(t, refuse, 1, jj.WorkspaceList(), "two@", false)
			assert.Equal(t, http.StatusConflict, w.Code, resp)
			assert.Equal(t, codeUndoOtherWorkspace, resp["code"])
		})
	}
	t.Run("the snapshot, twice", func(t *testing.T) {
		_, w, resp := post(t, jj.DebugSnapshot(), 2, "default@", false)
		assert.Equal(t, http.StatusInternalServerError, w.Code)
		assert.Contains(t, resp["error"], "Session open refused by peer")
	})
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
	assert.Contains(t, resp["error"], "take them off disk")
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
