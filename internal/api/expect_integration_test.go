//go:build integration

package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/chronologos/lightjj/internal/jj"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The checks before a guarded mutation and before undo snapshot the working copy
// first. Whatever makes that snapshot fail is reported as `jj util snapshot`
// reports it, a 500 with jj's own words, never as a revision that changed; and
// nothing runs.
func TestIntegration_CheckSnapshotFails(t *testing.T) {
	for _, autoUpdate := range []bool{false, true} {
		for _, op := range []string{"squash", "rebase", "undo"} {
			name := op
			if autoUpdate {
				name += ", auto-update-stale on"
			}
			t.Run(name, func(t *testing.T) {
				r, jjExec := jjTestRepo(t)
				t.Parallel()
				writeFile(t, r.RepoDir, "a.txt", "a\n")
				jjExec("describe", "-m", "src")
				jjExec("new", "root()", "-m", "dest")
				jjExec("new", "root()", "-m", "wc")
				writeFile(t, r.RepoDir, "w.txt", "w\n")
				jjExec("util", "snapshot")
				srv := NewServer(r, r.RepoDir)
				rows := getLogRows(t, srv, "")
				src, dest := findRow(t, rows, "src").Commit, findRow(t, rows, "dest").Commit

				// Another workspace rewrites this one's @: its files are stale.
				other := filepath.Join(t.TempDir(), "other")
				jjExec("workspace", "add", "--name", "other", other)
				jjExec("-R", other, "restore", "--from", "root()", "--into", "default@")
				if autoUpdate {
					jjExec("config", "set", "--repo", "snapshot.auto-update-stale", "true")
				}
				ops := func() string {
					return jjExec("op", "log", "--no-graph", "--ignore-working-copy", "-T", `id ++ "\n"`)
				}
				before := ops()

				path, body := "/api/undo", map[string]any{}
				if op != "undo" {
					path, body = "/api/"+op, map[string]any{"revisions": []string{src.ChangeId}, "destination": dest.ChangeId}
				}
				data, err := json.Marshal(body)
				require.NoError(t, err)
				req := jsonPost(path, data)
				if op != "undo" {
					req.Header.Set(expectHeader, src.ChangeId+"="+src.CommitId)
				}
				w := httptest.NewRecorder()
				srv.Mux.ServeHTTP(w, req)
				var resp map[string]string
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))

				// The setting makes jj 0.48's util snapshot check out the new tree
				// and go on; 0.40's still refuses.
				if w.Code != http.StatusInternalServerError {
					require.True(t, autoUpdate, w.Body.String())
					snapshot := exec.Command("jj", jj.DebugSnapshot()...)
					snapshot.Dir = r.RepoDir
					out, err := snapshot.CombinedOutput()
					require.NoError(t, err, string(out))
					if op == "undo" { // the newest operation is the other workspace's
						assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
						assert.Equal(t, codeUndoOtherWorkspace, resp["code"])
					} else {
						assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
					}
					return
				}
				assert.Empty(t, resp["code"])
				assert.Contains(t, resp["error"], "The working copy is stale")
				assert.Equal(t, before, ops(), "nothing ran")
				if autoUpdate { // so util snapshot itself refuses
					snapshot := exec.Command("jj", jj.DebugSnapshot()...)
					snapshot.Dir = r.RepoDir
					assert.Error(t, snapshot.Run())
				}
			})
		}
	}
}

// checkHidden takes no snapshot of its own after an expect check, so it relies
// on the one in that check's command: @'s commit id, typed as a destination
// over edits no snapshot has recorded yet, names a commit that snapshot hides.
func TestIntegration_ExpectSnapshotsForTheChecksAfterIt(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()
	writeFile(t, r.RepoDir, "a.txt", "a\n")
	jjExec("describe", "-m", "src")
	jjExec("new", "root()", "-m", "wc")
	srv := NewServer(r, r.RepoDir)
	rows := getLogRows(t, srv, "")
	src, wc := findRow(t, rows, "src").Commit, findRow(t, rows, "wc").Commit
	writeFile(t, r.RepoDir, "w.txt", "not snapshotted\n")

	body, err := json.Marshal(squashRequest{Revisions: []string{src.ChangeId}, Destination: wc.CommitId})
	require.NoError(t, err)
	req := httptest.NewRequest("POST", "/api/squash", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(expectHeader, src.ChangeId+"="+src.CommitId)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), codeHiddenRevision)
	assert.Contains(t, jjExec("file", "list", "-r", "@", "--ignore-working-copy"), "w.txt", "the snapshot recorded the edit")
}
