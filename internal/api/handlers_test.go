package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chronologos/lightjj/internal/jj"
	"github.com/chronologos/lightjj/internal/parser"
	"github.com/chronologos/lightjj/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newTestServer creates a Server with the op-id command pre-allowed on the mock.
func newTestServer(runner *testutil.MockRunner) *Server {
	runner.Allow(jj.CurrentOpId()).SetOutput([]byte("abc123"))
	runner.Allow(jj.Version()).SetOutput([]byte("jj 0.40.0"))
	return NewServer(runner, "")
}

// jsonPost creates a POST request with Content-Type: application/json.
func jsonPost(url string, body []byte) *http.Request {
	req := httptest.NewRequest("POST", url, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	return req
}

// physicalTempDir is t.TempDir with its symlinks resolved (macOS's /var is a
// link to /private/var), as RepoDir is in production: `jj workspace root`
// prints the physical path.
func physicalTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	return dir
}

func TestRepoStorePath(t *testing.T) {
	// Primary workspace: .jj/repo is a directory → returned as-is.
	primary := physicalTempDir(t)
	require.NoError(t, os.MkdirAll(filepath.Join(primary, ".jj", "repo", "op_heads", "heads"), 0o755))
	srvP := NewServer(testutil.NewMockRunner(t), primary)
	assert.Equal(t, filepath.Join(primary, ".jj", "repo"), srvP.repoStorePath())

	// Secondary workspace: .jj/repo is a pointer FILE with a relative path
	// back to the primary's store. This is what `jj workspace add` creates.
	// Without resolution, NewWatcher's fsnotify.Add(op_heads/heads/) fails
	// (can't traverse into a file) → nil Watcher → handleEventsDisabled 204
	// → frontend shows "disconnected" on every workspace tab.
	secondary := physicalTempDir(t)
	require.NoError(t, os.MkdirAll(filepath.Join(secondary, ".jj"), 0o755))
	rel, err := filepath.Rel(filepath.Join(secondary, ".jj"), filepath.Join(primary, ".jj", "repo"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(secondary, ".jj", "repo"), []byte(rel), 0o644))
	srvS := NewServer(testutil.NewMockRunner(t), secondary)
	assert.Equal(t, filepath.Join(primary, ".jj", "repo"), srvS.repoStorePath())
	// Memoized: second call doesn't re-stat.
	assert.Equal(t, filepath.Join(primary, ".jj", "repo"), srvS.repoStorePath())

	// A workspace added by jj < 0.39 points at the store by ABSOLUTE path, and
	// jj still reads it. Joining it onto .jj/ produced a path that doesn't exist:
	// no watcher (no auto-refresh), and a wrong repoRoot (tab grouping) and
	// workspace-add destination.
	legacy := physicalTempDir(t)
	require.NoError(t, os.MkdirAll(filepath.Join(legacy, ".jj"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(legacy, ".jj", "repo"), []byte(filepath.Join(primary, ".jj", "repo")), 0o644))
	srvL := NewServer(testutil.NewMockRunner(t), legacy)
	assert.Equal(t, filepath.Join(primary, ".jj", "repo"), srvL.repoStorePath())
	assert.Equal(t, primary, srvL.repoRoot())

	// An absolute pointer through a symlink (the repo moved and linked back
	// from its old place) resolves as jj resolves it: to the physical store,
	// so the workspace's repoRoot matches the primary tab's and they group.
	link := filepath.Join(physicalTempDir(t), "repo-link")
	require.NoError(t, os.Symlink(primary, link))
	linked := physicalTempDir(t)
	require.NoError(t, os.MkdirAll(filepath.Join(linked, ".jj"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(linked, ".jj", "repo"), []byte(filepath.Join(link, ".jj", "repo")), 0o644))
	srvLink := NewServer(testutil.NewMockRunner(t), linked)
	assert.Equal(t, filepath.Join(primary, ".jj", "repo"), srvLink.repoStorePath())
	assert.Equal(t, srvP.repoRoot(), srvLink.repoRoot())
}

func TestOpIdHeader(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.LogGraph("", 500)).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/log", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "abc123", w.Header().Get("X-JJ-Op-Id"))
}

// wsRow is one line of WorkspaceList output.
func wsRow(name, changeId, commitId string, current bool, path string) string {
	b, err := json.Marshal(jj.Workspace{Name: name, ChangeId: changeId, CommitId: commitId, Current: current, Path: path})
	if err != nil {
		panic(err)
	}
	return string(b) + "\n"
}

func TestHandleLog(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	graphOutput := "@  " + jj.JJUIPrefix + `{"change_shortest":"abc","commit_shortest":"xyz","change_id":"abcdefgh","commit_id":"xyz12345","current_working_copy":true,"description":"my commit","local_bookmarks":[{"name":"main","synced":true}]}` + "\n"
	runner.Expect(jj.LogGraph("@", 500)).SetOutput([]byte(graphOutput))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/log?revset=@", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var rows []parser.GraphRow
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &rows))
	assert.Len(t, rows, 1)
	assert.Equal(t, "abcdefgh", rows[0].Commit.ChangeId)
	assert.Equal(t, "xyz12345", rows[0].Commit.CommitId)
	assert.Equal(t, 3, rows[0].Commit.ChangePrefix)
	assert.Equal(t, 3, rows[0].Commit.CommitPrefix)
	assert.True(t, rows[0].Commit.IsWorkingCopy)
	assert.Equal(t, "my commit", rows[0].Description)
	assert.Equal(t, []parser.LocalRef{{Name: "main"}}, rows[0].Bookmarks)
}

func TestHandleLog_Empty(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.LogGraph("", 500)).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/log", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleBookmarks(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.BookmarkListAll()).SetOutput([]byte(`{"name":"main","remote":null,"tracked":false,"conflict":false,"commit_id":"abc","added_targets":["abc"],"ahead":0,"behind":0,"synced":true,"description":"desc","author_name":"Ada Lovelace","author_email":"ada@example.com","commit_ts":1780000000,"mine":true}` + "\n"))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/bookmarks", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var bookmarks []jj.Bookmark
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &bookmarks))
	assert.Len(t, bookmarks, 1)
	assert.Equal(t, "main", bookmarks[0].Name)
	require.NotNil(t, bookmarks[0].Local)
	assert.Equal(t, "Ada Lovelace", bookmarks[0].Local.AuthorName)
	assert.Equal(t, "ada@example.com", bookmarks[0].Local.AuthorEmail)
	assert.Equal(t, int64(1780000000), bookmarks[0].Local.CommitTs)
}

func TestHandleDiff(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.Diff("abc", "", "never", "--tool", ":git")).SetOutput([]byte("+added line"))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/diff?revision=abc", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Contains(t, resp["diff"], "+added line")
}

func TestHandleRevisionMeta_CacheControl(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Allow(jj.RevisionMeta("abc")).SetOutput([]byte(`{"description":"msg","files":[],"conflicts":[]}` + "\n"))
	srv := newTestServer(runner)
	srv.cachedOp = "op123" // seed so we can assert suppression

	// Without ?immutable=1 → no-store (dynamic response), op-id header present
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/revision-meta?revision=abc", nil))
	assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	assert.Equal(t, "op123", w.Header().Get("X-JJ-Op-Id"))

	// With ?immutable=1 → forever-cacheable AND op-id suppressed (would be
	// baked into disk cache as a stale value, triggering spurious loadLog on reload)
	w = httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/revision-meta?revision=abc&immutable=1", nil))
	assert.Equal(t, "max-age=31536000, immutable", w.Header().Get("Cache-Control"))
	assert.Empty(t, w.Header().Get("X-JJ-Op-Id"))
}

func TestHandleDiff_MissingRevision(t *testing.T) {
	srv := newTestServer(testutil.NewMockRunner(t))
	req := httptest.NewRequest("GET", "/api/diff", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestHandleNew(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc")
	runner.Expect(jj.New(jj.NewSelectedRevisions(&jj.Commit{ChangeId: "abc"}))).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(newRequest{Revisions: []string{"abc"}})
	req := jsonPost("/api/new", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleAbandon(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	revs := jj.NewSelectedRevisions(&jj.Commit{ChangeId: "abc"})
	runner.Expect(jj.Abandon(revs, false)).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(abandonRequest{Revisions: []string{"abc"}})
	req := jsonPost("/api/abandon", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleMetaeditChangeId(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc")
	runner.Expect(jj.MetaeditUpdateChangeId("abc")).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(metaeditChangeIdRequest{Revision: "abc"})
	req := jsonPost("/api/metaedit-change-id", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleMetaeditChangeId_EmptyRevision(t *testing.T) {
	srv := newTestServer(testutil.NewMockRunner(t))
	body, _ := json.Marshal(metaeditChangeIdRequest{Revision: ""})
	req := jsonPost("/api/metaedit-change-id", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
}

// TestRunMutation_Warnings verifies that exit-0 commands with stderr content
// surface that content as a "warnings" field in the response. This is the
// path that catches `jj rebase` printing rebased commits to stdout +
// "Warning: conflicts created" to stderr.
func TestRunMutation_Warnings(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc", "def")
	revs := jj.NewSelectedRevisions(&jj.Commit{ChangeId: "abc"})
	runner.Expect(jj.Rebase(revs, []string{"def"}, "-r", "-d", jj.RebaseOptions{})).
		SetOutput([]byte("Rebased 3 commits")).
		SetStderr([]byte("Warning: conflict in src/foo.go\nWarning: conflict in src/bar.go"))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(rebaseRequest{Revisions: []string{"abc"}, Destination: "def"})
	req := jsonPost("/api/rebase", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "Rebased 3 commits", resp["output"])
	assert.Equal(t, "Warning: conflict in src/foo.go\nWarning: conflict in src/bar.go", resp["warnings"])
}

// TestRunMutation_InfoStderr verifies that jj's informational stderr output
// (working-copy status, parent commit, etc. — no "Warning:" prefix) is merged
// into "output" and does NOT produce a "warnings" field. This is the `jj commit`
// case: stdout is empty, stderr is "Working copy (@) now at: ..." — must show
// as success, not warning.
func TestRunMutation_InfoStderr(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc")
	runner.Expect(jj.New(jj.NewSelectedRevisions(&jj.Commit{ChangeId: "abc"}))).
		SetOutput([]byte("")).
		SetStderr([]byte("Working copy  (@) now at: xyz 123abc (empty)\nParent commit (@-)      : def 456def foo"))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(newRequest{Revisions: []string{"abc"}})
	req := jsonPost("/api/new", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "Working copy  (@) now at: xyz 123abc (empty)\nParent commit (@-)      : def 456def foo", resp["output"])
	_, hasWarnings := resp["warnings"]
	assert.False(t, hasWarnings, "warnings field should be absent when stderr has no Warning: lines")
}

// TestRunMutation_NoStderr verifies the "warnings" field is omitted when
// stderr is empty.
func TestRunMutation_NoStderr(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc")
	runner.Expect(jj.New(jj.NewSelectedRevisions(&jj.Commit{ChangeId: "abc"}))).
		SetOutput([]byte("Working copy now at: xyz"))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(newRequest{Revisions: []string{"abc"}})
	req := jsonPost("/api/new", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "Working copy now at: xyz", resp["output"])
	_, hasWarnings := resp["warnings"]
	assert.False(t, hasWarnings)
}

func TestHandleRestore(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc")
	runner.Expect(jj.Restore("abc", []string{"main.go"})).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(restoreRequest{Revision: "abc", Files: []string{"main.go"}})
	req := jsonPost("/api/restore", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

// jj exits 0 when a path matches nothing, with only a warning. That's never
// what the client asked for, so it isn't a success: 409 paths_unmatched, and
// the message says whether anything changed.
//
// The warning can be the last thing jj prints (a restore into a revision
// with no descendants), so a path that ends the list also ends stderr: its
// trailing space, or the whole of a path that is a space, must survive.
func TestHandleRestore_UnmatchedPath(t *testing.T) {
	for _, c := range []struct {
		file, stderr, want string
	}{
		{"nomatch", "Warning: No matching entries for paths: nomatch\nNothing changed.", "no file matches nomatch; nothing changed"},
		{"gone", "Warning: No matching entries for paths: gone\nWorking copy  (@) now at: xyz 123abc\nAdded 0 files, modified 1 files, removed 0 files",
			"no file matches gone; jj ran the command without it (undo reverts that)"},
		{"z ", "Warning: No matching entries for paths: z \n", `no file matches "z "; jj ran the command without it (undo reverts that)`},
		{" ", "Warning: No matching entries for paths:  \n", `no file matches " "; jj ran the command without it (undo reverts that)`},
		{"nl\n", "Warning: No matching entries for paths: nl\n\n", `no file matches "nl\n"; jj ran the command without it (undo reverts that)`},
	} {
		runner := testutil.NewMockRunner(t)
		expectVisible(runner, "abc")
		runner.Expect(jj.Restore("abc", []string{"a.go", c.file})).SetStderr([]byte(c.stderr))
		srv := newTestServer(runner)
		body, _ := json.Marshal(restoreRequest{Revision: "abc", Files: []string{"a.go", c.file}})
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, jsonPost("/api/restore", body))
		runner.Verify()

		assert.Equal(t, http.StatusConflict, w.Code)
		var resp map[string]string
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, codePathsUnmatched, resp["code"])
		assert.Equal(t, c.want, resp["error"])
	}
}

// jj prints each unmatched path raw, so one holding a newline runs onto the
// next lines: the message reads the paths back as the ones requested, whole,
// and escapes a path holding a control character or a space at its edge.
func TestUnmatchedPaths(t *testing.T) {
	const w = "Warning: No matching entries for paths: "
	for _, c := range []struct {
		name   string
		files  []string
		stderr string
		want   string
	}{
		{"one path", []string{"a.go", "nomatch"}, w + "nomatch\nNothing changed.\n", "nomatch"},
		{"after another warning", []string{"nomatch"}, "Warning: other\n" + w + "nomatch\n", "nomatch"},
		{"a newline in the path", []string{"nl\nnone"}, w + "nl\nnone\nNothing changed.\n", `"nl\nnone"`},
		{"a newline, among others", []string{"a, b", "keep", "nl\nnone", "x"}, w + "a, b, nl\nnone, x\nNothing changed.", `a, b, "nl\nnone", x`},
		// The longer of two that could come next.
		{"a path that begins another", []string{"nl", "nl\nnone"}, w + "nl\nnone\nNothing changed.", `"nl\nnone"`},
		{"quote and backslash", []string{`q"\b`}, w + `q"\b` + "\n", `q"\b`},
		{"CRLF", []string{"nomatch"}, w + "nomatch\r\nNothing changed.", "nomatch"},
		// A requested path that ends another is no match for it.
		{"a path that ends another", []string{"a.txt", "sub/a.txt"}, w + "sub/a.txt\nNothing changed.", "sub/a.txt"},
		{"a character that doesn't print", []string{"rtl\u202ex"}, w + "rtl\u202ex\n", `"rtl\u202ex"`},
		// A space at either edge of a path would be invisible in the list.
		{"a trailing space", []string{"a.go", "z "}, w + "z \n", `"z "`},
		{"only a space", []string{" ", "b"}, w + " , b\n", `" ", b`},
		{"a leading space", []string{" lead"}, w + " lead\nNothing changed.", `" lead"`},
		// Not the requested paths, as jj shows them in SSH mode (relative to
		// its working directory) or on Windows: the first line, as jj wrote it.
		{"relative to another directory", []string{"nl\nnone", "b"}, w + "repo/nl\nnone, repo/b\nNothing changed.", "repo/nl"},
		{"a Windows separator", []string{"a.txt", "sub/a.txt"}, w + "sub\\a.txt\nNothing changed.", `sub\a.txt`},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, ok := unmatchedPaths(jj.Restore("abc", c.files), c.stderr)
			assert.True(t, ok)
			assert.Equal(t, c.want, got)
		})
	}
	_, ok := unmatchedPaths(jj.Restore("abc", []string{"a"}), "Working copy now at: x\n")
	assert.False(t, ok, "no warning")
	_, ok = unmatchedPaths([]string{"squash", `root-file:"a"`}, w+"a\n")
	assert.False(t, ok, "squash")
}

func TestHandleRestore_NoRevision(t *testing.T) {
	srv := newTestServer(testutil.NewMockRunner(t))
	body, _ := json.Marshal(restoreRequest{Files: []string{"main.go"}})
	req := jsonPost("/api/restore", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestHandleRestore_NoFiles(t *testing.T) {
	// Empty files would run `jj restore -c X` → empties whole revision.
	// Handler must reject. [""] rejected too — `root-file:""` is a fileset
	// expression, not "no file".
	for _, files := range [][]string{nil, {""}, {"a.go", ""}} {
		srv := newTestServer(testutil.NewMockRunner(t))
		body, _ := json.Marshal(restoreRequest{Revision: "abc", Files: files})
		req := jsonPost("/api/restore", body)
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, req)

		assert.Equal(t, http.StatusBadRequest, w.Code, "files=%v", files)
	}
}

func TestHandleDescribe(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc")
	args, _ := jj.SetDescription("abc", "new description")
	runner.Expect(args).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(describeRequest{Revision: "abc", Description: "new description"})
	req := jsonPost("/api/describe", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleRebase(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc", "def")
	revs := jj.NewSelectedRevisions(&jj.Commit{ChangeId: "abc"})
	runner.Expect(jj.Rebase(revs, []string{"def"}, "-r", "-d", jj.RebaseOptions{})).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(rebaseRequest{Revisions: []string{"abc"}, Destination: "def"})
	req := jsonPost("/api/rebase", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

// Megamerge edit-parents: `destinations` rewrites the target's whole parent set
// in place, emitting one repeated `-d` flag per parent.
func TestHandleRebase_Destinations(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc", "p1", "p2", "p3")
	revs := jj.NewSelectedRevisions(&jj.Commit{ChangeId: "abc"})
	runner.Expect(jj.Rebase(revs, []string{"p1", "p2", "p3"}, "-r", "-d", jj.RebaseOptions{})).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(rebaseRequest{Revisions: []string{"abc"}, Destinations: []string{"p1", "p2", "p3"}})
	req := jsonPost("/api/rebase", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

// Validation: exactly one of destination / destinations. Both empty, both set,
// and an empty entry inside destinations are all 400s.
func TestHandleRebase_DestinationValidation(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"neither", `{"revisions":["abc"]}`},
		{"both", `{"revisions":["abc"],"destination":"def","destinations":["p1"]}`},
		{"empty destinations entry", `{"revisions":["abc"],"destinations":["p1",""]}`},
		{"empty destinations array", `{"revisions":["abc"],"destinations":[]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestServer(testutil.NewMockRunner(t))
			req := jsonPost("/api/rebase", []byte(tc.body))
			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, req)
			assert.Equal(t, http.StatusBadRequest, w.Code)
		})
	}
}

func TestHandleSquash(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc", "def")
	revs := jj.NewSelectedRevisions(&jj.Commit{ChangeId: "abc"})
	runner.Expect(jj.Squash(revs, "def", nil, false, false, "")).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(squashRequest{Revisions: []string{"abc"}, Destination: "def"})
	req := jsonPost("/api/squash", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleSquash_CombineDescriptions(t *testing.T) {
	// combine: read destination THEN sources, join destination-first with a
	// blank line, pass via --message= (issue #22).
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc", "def")
	revs := jj.FromIDs([]string{"abc"})
	runner.Expect(jj.GetDescription("def")).SetOutput(descRecord("dest desc\n"))
	runner.Expect(jj.GetDescription("abc")).SetOutput(descRecord("source desc\n"))
	runner.Expect(jj.Squash(revs, "def", nil, false, false, "dest desc\n\nsource desc")).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(squashRequest{Revisions: []string{"abc"}, Destination: "def", DescriptionMode: "combine"})
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/squash", body))
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleSquash_CombineMultiSource(t *testing.T) {
	// Multi-source combine: destination first, then sources IN THE ORDER SENT
	// (the frontend orders them by graph position); an empty source is skipped
	// without leaving blank-line padding.
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc", "xyz", "def")
	revs := jj.FromIDs([]string{"abc", "xyz"})
	runner.Expect(jj.GetDescription("def")).SetOutput(descRecord("dest\n"))
	runner.Expect(jj.GetDescription("abc")).SetOutput(descRecord("first\n"))
	runner.Expect(jj.GetDescription("xyz")).SetOutput(descRecord("\n")) // empty → skipped
	runner.Expect(jj.Squash(revs, "def", nil, false, false, "dest\n\nfirst")).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(squashRequest{Revisions: []string{"abc", "xyz"}, Destination: "def", DescriptionMode: "combine"})
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/squash", body))
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleSquash_SourceDescription(t *testing.T) {
	// source: read only the source(s); destination is NOT read.
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc", "def")
	revs := jj.FromIDs([]string{"abc"})
	runner.Expect(jj.GetDescription("abc")).SetOutput(descRecord("source desc\n"))
	runner.Expect(jj.Squash(revs, "def", nil, false, false, "source desc")).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(squashRequest{Revisions: []string{"abc"}, Destination: "def", DescriptionMode: "source"})
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/squash", body))
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleSquash_EmptyChosenDescriptionFallsBack(t *testing.T) {
	// source mode where the source has no description → composed message is
	// empty → Squash falls back to --use-destination-message (message="").
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc", "def")
	revs := jj.FromIDs([]string{"abc"})
	runner.Expect(jj.GetDescription("abc")).SetOutput(descRecord("\n"))
	runner.Expect(jj.Squash(revs, "def", nil, false, false, "")).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(squashRequest{Revisions: []string{"abc"}, Destination: "def", DescriptionMode: "source"})
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/squash", body))
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleSquash_InvalidDescriptionMode(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	defer runner.Verify() // no jj runs — 400 at validation
	srv := newTestServer(runner)
	body, _ := json.Marshal(squashRequest{Revisions: []string{"abc"}, Destination: "def", DescriptionMode: "bogus"})
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/squash", body))
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestHandleSnapshot(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.DebugSnapshot()).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := jsonPost("/api/snapshot", []byte("{}"))
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleWorkspaceAdd(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.WorkspaceAdd(filepath.FromSlash("/tmp/myrepo-feature"), "feature", "")).
		SetOutput([]byte("Created workspace in \"/tmp/myrepo-feature\""))
	defer runner.Verify()

	srv := newTestServer(runner)
	srv.RepoDir = "/tmp/myrepo"
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/workspace/add", []byte(`{"name":"feature"}`)))
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleWorkspaceAddFromSecondaryWorkspace(t *testing.T) {
	// Issue #15: adding a workspace while a SECONDARY workspace tab is active
	// must base the new dir on the DEFAULT workspace, not the current one —
	// otherwise suffixes compound (repo-withclaude-withcodex).
	parent := physicalTempDir(t)
	primary := filepath.Join(parent, "repo")
	require.NoError(t, os.MkdirAll(filepath.Join(primary, ".jj", "repo"), 0o755))

	// Secondary workspace `repo-withclaude`: .jj/repo is a pointer file back to
	// the primary's store (what `jj workspace add` creates).
	secondary := filepath.Join(parent, "repo-withclaude")
	require.NoError(t, os.MkdirAll(filepath.Join(secondary, ".jj"), 0o755))
	rel, err := filepath.Rel(filepath.Join(secondary, ".jj"), filepath.Join(primary, ".jj", "repo"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(secondary, ".jj", "repo"), []byte(rel), 0o644))

	runner := testutil.NewMockRunner(t)
	// dest resolves to a sibling of the PRIMARY (parent/repo-withcodex), not
	// parent/repo-withclaude-withcodex.
	runner.Expect(jj.WorkspaceAdd(filepath.Join(parent, "repo-withcodex"), "withcodex", "")).
		SetOutput([]byte("Created workspace"))
	defer runner.Verify()

	srv := newTestServer(runner)
	srv.RepoDir = secondary
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/workspace/add", []byte(`{"name":"withcodex"}`)))
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleWorkspaceAddValidation(t *testing.T) {
	for _, tc := range []struct {
		name, body, repoDir string
	}{
		{"empty name", `{"name":""}`, "/tmp/r"},
		{"slash in name", `{"name":"a/b"}`, "/tmp/r"},
		{"dotdot in name", `{"name":".."}`, "/tmp/r"},
		{"ssh mode", `{"name":"ok"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := testutil.NewMockRunner(t)
			defer runner.Verify()
			srv := newTestServer(runner)
			srv.RepoDir = tc.repoDir
			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, jsonPost("/api/workspace/add", []byte(tc.body)))
			assert.Equal(t, http.StatusBadRequest, w.Code)
		})
	}
}

func TestHandleWorkspaceAddWithRevision(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "xyz")
	runner.Expect(jj.WorkspaceAdd(filepath.FromSlash("/tmp/myrepo-feature"), "feature", "xyz")).
		SetOutput([]byte("Created workspace"))
	defer runner.Verify()

	srv := newTestServer(runner)
	srv.RepoDir = "/tmp/myrepo"
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/workspace/add", []byte(`{"name":"feature","revision":"xyz"}`)))
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleWorkspaceForget(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.WorkspaceForget("feature")).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	// Forget works in SSH mode too (no RepoDir needed) — pure jj mutation.
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/workspace/forget", []byte(`{"name":"feature"}`)))
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleWorkspaceRename(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.WorkspaceRename("renamed")).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/workspace/rename", []byte(`{"name":"renamed"}`)))
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleWorkspaceForgetRenameValidation(t *testing.T) {
	// Reference-name validation is looser than add's regex: jj's default
	// workspace name is the destination dir's basename, so dots and slashes
	// are legal in EXISTING names ("app-v2.0", "feat/x"). Only empty/
	// whitespace, control characters, and oversized names are rejected; flag
	// injection is structurally impossible (builders emit "--" before the name).
	rejected := []struct{ label, body string }{
		{"empty", `{"name":""}`},
		{"whitespace only", `{"name":"   "}`},
		{"newline", `{"name":"a\nb"}`},
		{"too long", `{"name":"` + strings.Repeat("x", 257) + `"}`},
	}
	for _, path := range []string{"/api/workspace/forget", "/api/workspace/rename"} {
		for _, tc := range rejected {
			t.Run(path+" rejects "+tc.label, func(t *testing.T) {
				runner := testutil.NewMockRunner(t)
				defer runner.Verify()
				srv := newTestServer(runner)
				w := httptest.NewRecorder()
				srv.Mux.ServeHTTP(w, jsonPost(path, []byte(tc.body)))
				assert.Equal(t, http.StatusBadRequest, w.Code)
			})
		}
	}

	// Names the ADD regex rejects but jj allows for existing workspaces.
	for _, name := range []string{"app-v2.0", "my.ws", "feat/x"} {
		t.Run("accepts "+name, func(t *testing.T) {
			runner := testutil.NewMockRunner(t)
			runner.Expect(jj.WorkspaceForget(name)).SetOutput([]byte(""))
			runner.Expect(jj.WorkspaceRename(name)).SetOutput([]byte(""))
			defer runner.Verify()
			srv := newTestServer(runner)
			body, err := json.Marshal(map[string]string{"name": name})
			require.NoError(t, err)
			for _, path := range []string{"/api/workspace/forget", "/api/workspace/rename"} {
				w := httptest.NewRecorder()
				srv.Mux.ServeHTTP(w, jsonPost(path, body))
				assert.Equal(t, http.StatusOK, w.Code, "POST %s name=%q: %s", path, name, w.Body.String())
			}
		})
	}
}

func TestHandleWorkspaceForget_OpenTabConflict(t *testing.T) {
	// Forgetting a workspace that another open tab is viewing would orphan
	// that tab (its Server points at an untracked dir; every request 500s and
	// the broken tab is restored on every launch) → 409, mutation never runs.
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.WorkspaceList()).SetOutput([]byte(wsRow("feat", "xx", "yy", false, "/home/u/repo-feat") + wsRow("default", "zz", "ww", true, "/home/u/repo")))
	// No Expect for jj.WorkspaceForget — MockRunner fails the test if it runs.
	defer runner.Verify()

	srv := newTestServer(runner)
	srv.OpenTabRoots = func() []string { return []string{"/home/u/repo", "/home/u/repo-feat"} }

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/workspace/forget", []byte(`{"name":"feat"}`)))
	assert.Equal(t, http.StatusConflict, w.Code)
	assert.Contains(t, w.Body.String(), "close the tab")
}

func TestHandleWorkspaceUpdateStaleOther(t *testing.T) {
	// Resolves the named sibling's path from the workspace list, then runs
	// update-stale scoped to it via RunRaw (jj -R <path>).
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.WorkspaceList()).SetOutput([]byte(wsRow("feat", "xx", "yy", false, "/home/u/repo-feat") + wsRow("default", "zz", "ww", true, "/home/u/repo")))
	runner.Expect(append([]string{"jj"}, jj.WorkspaceUpdateStaleAt("/home/u/repo-feat")...)).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/workspace/update-stale-other", []byte(`{"name":"feat"}`)))
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleWorkspaceUpdateStaleOther_MissingName(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	defer runner.Verify() // no jj runs — 400 before any command
	srv := newTestServer(runner)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/workspace/update-stale-other", []byte(`{"name":""}`)))
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestHandleWorkspaceUpdateStaleOther_UnknownPath(t *testing.T) {
	// Workspace exists in the list but jj doesn't know its path → 422, update-stale never runs.
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.WorkspaceList()).SetOutput([]byte(
		`{"name":"feat","change_id":"xx","commit_id":"yy","current":false,"path":<Error: Workspace has no recorded path: feat>}` + "\n" + wsRow("default", "zz", "ww", true, "/home/u/repo")))
	defer runner.Verify() // no WorkspaceUpdateStaleAt
	srv := newTestServer(runner)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/workspace/update-stale-other", []byte(`{"name":"feat"}`)))
	assert.Equal(t, http.StatusUnprocessableEntity, w.Code)
}

func TestHandleWorkspaceForget_NonTabWorkspace(t *testing.T) {
	// Workspace exists but no open tab is viewing it → forget proceeds.
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.WorkspaceList()).SetOutput([]byte(wsRow("feat", "xx", "yy", false, "/home/u/repo-feat") + wsRow("default", "zz", "ww", true, "/home/u/repo")))
	runner.Expect(jj.WorkspaceForget("feat")).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	srv.OpenTabRoots = func() []string { return []string{"/home/u/repo"} }

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/workspace/forget", []byte(`{"name":"feat"}`)))
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleWorkspaceForget_UnknownPathAllowed(t *testing.T) {
	// jj doesn't know the workspace's path → can't guard → forget proceeds.
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.WorkspaceList()).SetOutput([]byte(
		`{"name":"feat","change_id":"xx","commit_id":"yy","current":false,"path":<Error: Workspace has no recorded path: feat>}` + "\n" + wsRow("default", "zz", "ww", true, "")))
	runner.Expect(jj.WorkspaceForget("feat")).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	srv.OpenTabRoots = func() []string { return []string{"/home/u/repo-feat"} }

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/workspace/forget", []byte(`{"name":"feat"}`)))
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleWorkspaceForget_TabRootNormalization(t *testing.T) {
	// Tab roots and workspace paths may differ by symlinks (macOS /var vs
	// /private/var) or trailing path elements; canonicalFSPath must equate them.
	wsDir := t.TempDir()
	resolved, err := filepath.EvalSymlinks(wsDir)
	require.NoError(t, err)

	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.WorkspaceList()).SetOutput([]byte(wsRow("feat", "xx", "yy", false, wsDir)))
	defer runner.Verify()

	srv := newTestServer(runner)
	// Tab root uses the symlink-resolved spelling; workspace path the raw one.
	srv.OpenTabRoots = func() []string { return []string{resolved + string(filepath.Separator)} }

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/workspace/forget", []byte(`{"name":"feat"}`)))
	assert.Equal(t, http.StatusConflict, w.Code)
}

func TestHandleWorkspaceUpdateStale(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.WorkspaceUpdateStale()).SetOutput([]byte("Updated working copy to fresh commit abc123"))
	defer runner.Verify()

	srv := newTestServer(runner)
	// Watcher nil is the common case in tests (NewServer("", "") doesn't create one).
	req := jsonPost("/api/workspace/update-stale", []byte("{}"))
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "Updated working copy")
}

func TestHandleUnlockRepo(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	// RunRaw routes through the same expectation table as Run.
	runner.Expect(unlockArgv).SetOutput([]byte("a login banner\n" + unlockRemoved + "\n"))
	defer runner.Verify()

	srv := newTestServer(runner)
	srv.Watcher = newWatcher(srv)
	// Seed a failure state — handler must clear it.
	srv.Watcher.setPollFail("stale index.lock blocking poll")
	sub, unsub := srv.Watcher.subscribe()
	defer unsub()

	req := jsonPost("/api/unlock-repo", []byte("{}"))
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.JSONEq(t, `{"output":"","removed":true}`, w.Body.String())
	assert.Empty(t, next(t, srv.Watcher, sub).PollError, "cleared, and subscribers told")
}

func TestHandleUnlockRepo_RunnerError(t *testing.T) {
	// If the script fails (e.g. permission denied on SSH remote), surface as 500 —
	// don't falsely clear the poll-fail state.
	runner := testutil.NewMockRunner(t)
	runner.Expect(unlockArgv).SetError(errors.New("rm: permission denied"))
	defer runner.Verify()

	srv := newTestServer(runner)
	srv.Watcher = newWatcher(srv)
	srv.Watcher.setPollFail("blocked")

	req := jsonPost("/api/unlock-repo", []byte("{}"))
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.NotEmpty(t, srv.Watcher.pollError(), "poll-fail state must stay set when rm fails")
}

// handleSnapshot and handleWorkspaceUpdateStale are the two handler-side
// snapshot-success paths. Both must clear stale via
// setStale(false) — otherwise a CLI-fixed staleness + tab-focus snapshot
// leaves server stale=true until snapshotLoop's next tick (≤5s), and an SSE
// reconnect in that window shows a false stale warning. handleSnapshot
// previously didn't clear (handleWorkspaceUpdateStale did) — sibling asymmetry.
func TestHandler_ClearsStale(t *testing.T) {
	for _, tc := range []struct {
		name string
		path string
		args []string
	}{
		{"snapshot", "/api/snapshot", jj.DebugSnapshot()},
		{"workspace-update-stale", "/api/workspace/update-stale", jj.WorkspaceUpdateStale()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := testutil.NewMockRunner(t)
			runner.Expect(tc.args).SetOutput([]byte(""))
			defer runner.Verify()

			srv := newTestServer(runner)
			srv.Watcher = newWatcher(srv)
			srv.Watcher.stale.Store(true)
			sub, unsub := srv.Watcher.subscribe()
			defer unsub()

			req := jsonPost(tc.path, []byte("{}"))
			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, req)

			assert.Equal(t, http.StatusOK, w.Code)
			assert.False(t, srv.Watcher.stale.Load(), "stale flag should be cleared")
			assert.Len(t, sub.dirty, 1, "subscribers told")
		})
		t.Run(tc.name+"/failure keeps it stale", func(t *testing.T) {
			runner := testutil.NewMockRunner(t)
			runner.Expect(tc.args).SetError(errors.New("The working copy is stale"))
			defer runner.Verify()

			srv := newTestServer(runner)
			srv.Watcher = newWatcher(srv)
			srv.Watcher.stale.Store(true)
			sub, unsub := srv.Watcher.subscribe()
			defer unsub()

			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, jsonPost(tc.path, []byte("{}")))

			assert.Equal(t, http.StatusInternalServerError, w.Code)
			assert.True(t, srv.Watcher.stale.Load())
			assert.Empty(t, sub.dirty)
		})
	}
}

// ctxRecorder captures the context handed to a mutation.
type ctxRecorder struct {
	*testutil.MockRunner
	ctx    context.Context
	onCall func(context.Context)
}

func (c *ctxRecorder) RunForMutation(ctx context.Context, args []string, stdin string) ([]byte, []byte, error) {
	c.ctx = ctx
	if c.onCall != nil {
		c.onCall(ctx)
	}
	return c.MockRunner.RunForMutation(ctx, args, stdin)
}

// A reload or tab close cancels r.Context(). exec.CommandContext would SIGKILL
// jj mid-checkout, so mutations must not inherit that cancellation.
func TestMutation_SurvivesClientDisconnect(t *testing.T) {
	runner := &ctxRecorder{MockRunner: testutil.NewMockRunner(t)}
	expectUndoChecks(runner.MockRunner)
	runner.Expect(jj.Undo()).SetOutput([]byte(""))
	defer runner.Verify()
	srv := newTestServer(runner.MockRunner)
	srv.Runner = runner

	reqCtx, cancel := context.WithCancel(context.Background())
	cancel()
	req := jsonPost("/api/undo", []byte("{}")).WithContext(reqCtx)
	w := httptest.NewRecorder()
	// The handler's own cancel fires on return, so observe liveness inside.
	observed := error(nil)
	runner.onCall = func(ctx context.Context) { observed = ctx.Err() }
	srv.Mux.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	require.NoError(t, observed)
	_, bounded := runner.ctx.Deadline()
	assert.True(t, bounded, "detached, but still time-bounded")
}

func TestHandleBookmarkSet(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc")
	runner.Expect(jj.BookmarkSet("abc", "feature")).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(bookmarkRevisionRequest{Revision: "abc", Name: "feature"})
	req := jsonPost("/api/bookmark/set", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleGitPush(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.GitPush("--bookmark", "main")).SetOutput([]byte(
		"Changes to push to origin:\n  Move forward bookmark main from aaa to bbb\n"))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(gitFlagsRequest{Flags: []string{"--bookmark", "main"}})
	req := jsonPost("/api/git/push", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "application/x-ndjson", w.Header().Get("Content-Type"))

	// NDJSON: one {"line":...} per progress line, then {"done":true,"output":...}
	lines := strings.Split(strings.TrimRight(w.Body.String(), "\n"), "\n")
	require.Len(t, lines, 3)

	var l0, l1 map[string]string
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &l0))
	require.NoError(t, json.Unmarshal([]byte(lines[1]), &l1))
	assert.Equal(t, "Changes to push to origin:", l0["line"])
	assert.Equal(t, "  Move forward bookmark main from aaa to bbb", l1["line"])

	var done map[string]any
	require.NoError(t, json.Unmarshal([]byte(lines[2]), &done))
	assert.Equal(t, true, done["done"])
	assert.Nil(t, done["error"])
	assert.Contains(t, done["output"], "Move forward bookmark main")
	assert.Equal(t, "abc123", done["op_id"]) // newTestServer's allowed CurrentOpId
}

func TestHandleDivergence(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	// Two divergent versions of X: /0 wc-reachable, /1 stale. Parser-level
	// behavior is covered in jj/divergence_test.go; this just checks the
	// handler wires Run→Parse→JSON without mangling.
	runner.Expect(jj.Divergence()).SetOutput([]byte(
		`{"change_id":"X","commit_id":"abc","divergent":true,"parent_commit_ids":["p1"],"parent_change_ids":["pc1"],"wc_reachable":true,"bookmarks":[],"description":"v0","empty":false,"is_working_copy":false}` + "\n" +
			`{"change_id":"X","commit_id":"def","divergent":true,"parent_commit_ids":["p2"],"parent_change_ids":["pc1"],"wc_reachable":false,"bookmarks":[],"description":"v1","empty":false,"is_working_copy":false}` + "\n"))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/divergence", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var entries []jj.DivergenceEntry
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &entries))
	assert.Len(t, entries, 2)
	assert.Equal(t, "abc", entries[0].CommitId) // emission order preserved — /0 first
	assert.True(t, entries[0].WCReachable)
	assert.False(t, entries[1].WCReachable)
	// Same parent_change_id (pc1) but different parent_commit_id (p1≠p2) →
	// stack-inherited. Classifier checks this client-side.
	assert.Equal(t, entries[0].ParentChangeIds, entries[1].ParentChangeIds)
	assert.NotEqual(t, entries[0].ParentCommitIds, entries[1].ParentCommitIds)
}

func TestHandleDivergence_Empty(t *testing.T) {
	// No divergence → [] not null (frontend expects .length).
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.Divergence()).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/divergence", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "[]\n", w.Body.String())
}

func TestHandleStaleImmutable(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.StaleImmutable()).SetOutput([]byte(
		`{"change_id":"abc","commit_id":"1110000000000000000000000000000000000000","local_bookmarks":[],"remote_bookmarks":[],"is_head":true,"description":"feat A"}` + "\n" +
			`{"change_id":"abc","commit_id":"2220000000000000000000000000000000000000","local_bookmarks":["main"],"remote_bookmarks":["main@origin"],"is_head":false,"description":"feat A"}` + "\n",
	))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/stale-immutable", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code)

	var groups []jj.StaleImmutableGroup
	json.Unmarshal(w.Body.Bytes(), &groups)
	assert.Equal(t, 1, len(groups))
	assert.Equal(t, "1110000000000000000000000000000000000000", groups[0].Stale.CommitId)
	assert.Equal(t, "2220000000000000000000000000000000000000", groups[0].Keeper.CommitId)
}

func TestHandleStaleImmutable_Empty(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.StaleImmutable()).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/stale-immutable", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "[]\n", w.Body.String())
}

func TestHandleFiles(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.FilesTemplate("abc")).SetOutput(
		[]byte(`{"files":[{"status":"M","path":"src/main.go","added":7,"removed":3},{"status":"A","path":"new.go","added":5,"removed":0}],"conflicts":[]}` + "\n"))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/files?revision=abc", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var files []jj.FileChange
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &files))
	assert.Len(t, files, 2)
	assert.Equal(t, "M", files[0].Type)
	assert.Equal(t, "src/main.go", files[0].Path)
	assert.Equal(t, 7, files[0].Additions)
	assert.Equal(t, 3, files[0].Deletions)
	assert.Equal(t, "A", files[1].Type)
	assert.Equal(t, "new.go", files[1].Path)
	assert.Equal(t, 5, files[1].Additions)
	assert.Equal(t, 0, files[1].Deletions)
}

func TestHandleFiles_MissingRevision(t *testing.T) {
	srv := newTestServer(testutil.NewMockRunner(t))
	req := httptest.NewRequest("GET", "/api/files", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestHandleFiles_Empty(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.FilesTemplate("abc")).SetOutput([]byte(`{"files":[],"conflicts":[]}` + "\n"))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/files?revision=abc", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var files []jj.FileChange
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &files))
	assert.Empty(t, files)
}

func TestHandleConflicts(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.ConflictList("")).SetOutput([]byte(
		`{"commit_id":"abc12345","change_id":"wlykovwr","description":"rebase","files":[{"path":"src/a.go","sides":2}]}` + "\n"))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/conflicts", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp []*jj.ConflictEntry
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Len(t, resp, 1)
	assert.Equal(t, "wlykovwr", resp[0].ChangeId)
	assert.Equal(t, &jj.ConflictFile{Path: "src/a.go", Sides: 2}, resp[0].Files[0])
}

func TestHandleConflicts_CustomRevset(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.ConflictList("conflicts() & ::@")).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/conflicts?revset="+url.QueryEscape("conflicts() & ::@"), nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code)
	// Empty revset result → empty array, not null (parsers-return-empty-slices invariant).
	assert.Equal(t, "[]\n", w.Body.String())
}

func TestHandleFileHistory(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	// Verify the handler builds the files() revset with root-file: escaping.
	runner.Expect(jj.FileLog("src/main.go", 500, false)).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/file-history?path="+url.QueryEscape("src/main.go"), nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleFileHistory_Full(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.FileLog("src/main.go", 500, true)).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/file-history?full=1&path="+url.QueryEscape("src/main.go"), nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleFileHistory_At(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.FileLogAt("src/main.go", "0123456789ab")).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/file-history?at=0123456789ab&path="+url.QueryEscape("src/main.go"), nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleFileHistory_RequiresPath(t *testing.T) {
	srv := newTestServer(testutil.NewMockRunner(t))
	req := httptest.NewRequest("GET", "/api/file-history", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestHandleRevisionMeta_Errors(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.RevisionMeta("bad")).SetError(fmt.Errorf("no such revision"))
	defer runner.Verify()
	srv := newTestServer(runner)
	for q, want := range map[string]int{"": http.StatusBadRequest, "?revision=bad": http.StatusInternalServerError} {
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/revision-meta"+q, nil))
		assert.Equal(t, want, w.Code)
	}
}

// An answer from jj without a whole record (nothing, or one cut short) isn't a
// revision with no description and no files: the page would keep that for the
// commit, and its description editor open empty.
func TestHandleRevisionMeta_NoRecord(t *testing.T) {
	for _, out := range []string{"", `{"description":"Fix the th`} {
		runner := testutil.NewMockRunner(t)
		runner.Expect(jj.RevisionMeta("abc")).SetOutput([]byte(out))
		w := httptest.NewRecorder()
		newTestServer(runner).Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/revision-meta?revision=abc&immutable=1", nil))
		assert.Equal(t, http.StatusInternalServerError, w.Code, "output %q", out)
		assert.NotContains(t, w.Header().Get("Cache-Control"), "immutable", "an error must not be cached")
		runner.Verify()
	}
}

func TestHandleRevisionMeta(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.RevisionMeta("abc")).SetOutput([]byte(`{"description":"Fix the thing\n","files":[{"status":"M","path":"src/main.go","added":2,"removed":1}],"conflicts":[]}` + "\n"))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/revision-meta?revision=abc", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp revisionMetaResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "Fix the thing\n", resp.Description)
	require.Len(t, resp.Files, 1)
	assert.Equal(t, "src/main.go", resp.Files[0].Path)
}

func TestHandleBookmarkMove(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc")
	runner.Expect(jj.BookmarkMove("abc", "feature", "--allow-backwards")).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(bookmarkRevisionRequest{Revision: "abc", Name: "feature"})
	req := jsonPost("/api/bookmark/move", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleBookmarkAdvance(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc")
	runner.Expect(jj.BookmarkAdvance("abc", "feature")).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(bookmarkRevisionRequest{Revision: "abc", Name: "feature"})
	req := jsonPost("/api/bookmark/advance", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleBookmarkAdvance_Validation(t *testing.T) {
	srv := newTestServer(testutil.NewMockRunner(t))
	body, _ := json.Marshal(bookmarkRevisionRequest{Revision: "abc"}) // no name
	req := jsonPost("/api/bookmark/advance", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestHandleBookmarkForget(t *testing.T) {
	for _, include := range []bool{false, true} {
		runner := testutil.NewMockRunner(t)
		runner.Expect(jj.BookmarkForget("feature", include)).SetOutput([]byte(""))

		srv := newTestServer(runner)
		body, _ := json.Marshal(bookmarkForgetRequest{Name: "feature", IncludeRemotes: include})
		req := jsonPost("/api/bookmark/forget", body)
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
		runner.Verify()
	}
}

// --- Error path tests ---

func TestHandleLog_RunnerError(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.LogGraph("@", 500)).SetError(errors.New("jj failed"))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/log?revset=@", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
	var resp map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "jj failed", resp["error"])
}

func TestHandleEdit_InvalidJSON(t *testing.T) {
	srv := newTestServer(testutil.NewMockRunner(t))
	req := jsonPost("/api/edit", []byte("{bad json"))
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestContentTypeRequired(t *testing.T) {
	srv := newTestServer(testutil.NewMockRunner(t))
	for _, endpoint := range []string{"/api/new", "/api/undo", "/api/commit"} {
		t.Run(endpoint, func(t *testing.T) {
			req := httptest.NewRequest("POST", endpoint, bytes.NewReader([]byte("{}")))
			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, req)

			assert.Equal(t, http.StatusBadRequest, w.Code)
			assert.Contains(t, w.Body.String(), "Content-Type must be application/json")
		})
	}
}

func TestHandleGit_DisallowedFlag(t *testing.T) {
	srv := newTestServer(testutil.NewMockRunner(t))
	for _, endpoint := range []string{"/api/git/push", "/api/git/fetch"} {
		t.Run(endpoint, func(t *testing.T) {
			body, _ := json.Marshal(gitFlagsRequest{Flags: []string{"--force"}})
			req := jsonPost(endpoint, body)
			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, req)

			assert.Equal(t, http.StatusBadRequest, w.Code)
			var resp map[string]string
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Contains(t, resp["error"], "flag not allowed")
		})
	}
}

func TestHandleLog_InvalidLimit(t *testing.T) {
	srv := newTestServer(testutil.NewMockRunner(t))
	req := httptest.NewRequest("GET", "/api/log?limit=notanumber", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestHandleMutation_MissingFields(t *testing.T) {
	srv := newTestServer(testutil.NewMockRunner(t))

	for _, tt := range []struct {
		name     string
		endpoint string
		body     any
	}{
		{"rebase missing revisions", "/api/rebase", rebaseRequest{Destination: "def"}},
		{"rebase missing destination", "/api/rebase", rebaseRequest{Revisions: []string{"abc"}}},
		{"bookmark/set missing name", "/api/bookmark/set", bookmarkRevisionRequest{Revision: "abc"}},
		{"bookmark/move missing name", "/api/bookmark/move", bookmarkRevisionRequest{Revision: "abc"}},
		{"bookmark/forget missing name", "/api/bookmark/forget", bookmarkNameRequest{}},
		{"bookmark/delete missing name", "/api/bookmark/delete", bookmarkNameRequest{}},
		{"describe missing revision", "/api/describe", describeRequest{Description: "test"}},
		{"new empty revisions", "/api/new", newRequest{Revisions: []string{}}},
		{"abandon empty revisions", "/api/abandon", abandonRequest{Revisions: []string{}}},
		{"squash empty revisions", "/api/squash", squashRequest{Destination: "def"}},
		{"squash empty destination", "/api/squash", squashRequest{Revisions: []string{"abc"}}},
		{"edit missing revision", "/api/edit", editRequest{}},
		{"split missing revision", "/api/split", splitRequest{Files: []string{"file.go"}}},
		{"split missing files", "/api/split", splitRequest{Revision: "abc"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body, _ := json.Marshal(tt.body)
			req := jsonPost(tt.endpoint, body)
			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, req)
			assert.Equal(t, http.StatusBadRequest, w.Code)
		})
	}
}

func TestValidateFlags(t *testing.T) {
	allowed := map[string]bool{"--bookmark": true, "--remote": true}

	assert.NoError(t, validateFlags([]string{"--bookmark", "main"}, allowed))
	assert.NoError(t, validateFlags([]string{"--remote=origin"}, allowed))
	assert.NoError(t, validateFlags(nil, allowed))

	err := validateFlags([]string{"--force"}, allowed)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "flag not allowed: --force")
}

// descRecord is GetDescription's output for one description.
func descRecord(desc string) []byte {
	b, _ := json.Marshal(map[string]string{"description": desc})
	return append(b, '\n')
}

func TestHandleGetDescription(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.GetDescription("abc")).SetOutput(descRecord("my commit message"))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/description?revision=abc", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "my commit message", resp["description"])
}

// The description comes back as jj holds it, trailing blank lines included:
// the split sends it back as the description of the half that stays.
func TestHandleGetDescription_KeepsTrailingBlankLines(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.GetDescription("abc")).SetOutput(descRecord("subj\n\nbody\n\n\n"))
	defer runner.Verify()

	w := httptest.NewRecorder()
	newTestServer(runner).Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/description?revision=abc", nil))

	require.Equal(t, http.StatusOK, w.Code)
	var resp map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "subj\n\nbody\n\n\n", resp["description"])
}

func TestHandleGetDescription_UnreadableOutput(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.GetDescription("abc")).SetOutput([]byte("not a record"))
	defer runner.Verify()

	w := httptest.NewRecorder()
	newTestServer(runner).Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/description?revision=abc", nil))
	assert.Equal(t, http.StatusInternalServerError, w.Code)
}

func TestHandleGetDescription_MissingRevision(t *testing.T) {
	srv := newTestServer(testutil.NewMockRunner(t))
	req := httptest.NewRequest("GET", "/api/description", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestHandleInfo(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.Version()).SetOutput([]byte("jj 0.40.0\n"))
	runner.Expect(jj.ConfigGet("fsmonitor.watchman.register-snapshot-trigger")).SetOutput([]byte("true\n"))
	defer runner.Verify()

	srv := newTestServer(runner)
	srv.Hostname = "myhost"
	srv.RepoPath = "/home/user/repo"

	req := httptest.NewRequest("GET", "/api/info", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var got map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.Equal(t, "myhost", got["hostname"])
	assert.Equal(t, "/home/user/repo", got["repo_path"])
	assert.Equal(t, false, got["ssh_mode"])          // newTestServer: no SSHHost. Old RepoDir=="" conflation reported tests as SSH.
	assert.Equal(t, "origin", got["default_remote"]) // NewServer's baseline
	assert.Equal(t, "", got["log_revset"])           // unset by newTestServer
	assert.Equal(t, "jj 0.40.0", got["jj_version"])
	assert.Equal(t, true, got["watchman_snapshot_trigger"])

	assert.Equal(t, false, got["jj_too_old"])
	assert.Equal(t, "0.40", got["min_jj_version"])
}

func TestHandleRemotes(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.GitRemoteList()).SetOutput([]byte("origin https://github.com/test/repo.git\n"))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/remotes", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.JSONEq(t, `{"remotes":["origin"],"github_repo":"test/repo","forge":"github","repo_url":"https://github.com/test/repo","repo_urls":{"origin":"https://github.com/test/repo"}}`, w.Body.String())
}

func TestHandleGitFetch_ValidFlags(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.GitFetch("--remote", "origin")).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(gitFlagsRequest{Flags: []string{"--remote", "origin"}})
	req := jsonPost("/api/git/fetch", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestValidateFlags_SingleDashRejected(t *testing.T) {
	allowed := map[string]bool{"--bookmark": true}
	err := validateFlags([]string{"-f"}, allowed)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "flag not allowed: -f")
}

func TestOpIdHeader_Failure(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Allow(jj.CurrentOpId()).SetError(errors.New("op-id fetch failed"))
	runner.Expect(jj.LogGraph("", 500)).SetOutput([]byte(""))
	defer runner.Verify()

	srv := NewServer(runner, "")
	req := httptest.NewRequest("GET", "/api/log", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	// When op-id fetch fails, header should be absent
	assert.Empty(t, w.Header().Get("X-JJ-Op-Id"))
}

func TestRefreshOpId_ReaddirFastPath(t *testing.T) {
	// Fast path: op-id is the filename in op_heads/heads/ (first 12 hex chars).
	// No subprocess needed — readdir is <1ms vs ~15-20ms for `jj op log`.
	repoDir := t.TempDir()
	headsDir := filepath.Join(repoDir, ".jj", "repo", "op_heads", "heads")
	require.NoError(t, os.MkdirAll(headsDir, 0o755))
	// Real op-ids are 128 hex chars (64-byte blake2). short() truncates to 12.
	fullId := "d4851555d6a7" + strings.Repeat("f", 116)
	require.NoError(t, os.WriteFile(filepath.Join(headsDir, fullId), nil, 0o644))

	// MockRunner with NO CurrentOpId expectation — proves subprocess is NOT called.
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()

	srv := NewServer(runner, repoDir)
	assert.Equal(t, "d4851555d6a7", srv.refreshOpId())
	assert.Equal(t, "d4851555d6a7", srv.getOpId()) // cached
}

func TestRefreshOpId_DivergentHeadsFallback(t *testing.T) {
	// Divergent ops produce >1 file in op_heads/heads/. Rare, self-healing
	// on next jj command. Fast path declines; subprocess resolves.
	repoDir := t.TempDir()
	headsDir := filepath.Join(repoDir, ".jj", "repo", "op_heads", "heads")
	require.NoError(t, os.MkdirAll(headsDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(headsDir, "aaa111"+strings.Repeat("0", 58)), nil, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(headsDir, "bbb222"+strings.Repeat("0", 58)), nil, 0o644))

	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.CurrentOpId()).SetOutput([]byte("merged123456"))
	defer runner.Verify()

	srv := NewServer(runner, repoDir)
	assert.Equal(t, "merged123456", srv.refreshOpId())
}

func TestHandleOpLog(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	opLogOutput := `{"id":"abc123","description":"description one","time":"2026-01-01 00:00","current":true}` + "\n" +
		`{"id":"def456","description":"description two","time":"2026-01-01 00:01","current":false}` + "\n"
	runner.Expect(jj.OpLog(50)).SetOutput([]byte(opLogOutput))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/oplog", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var entries []jj.OpEntry
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &entries))
	assert.Len(t, entries, 2)
	assert.Equal(t, "abc123", entries[0].ID)
	assert.Equal(t, "description one", entries[0].Description)
	assert.True(t, entries[0].IsCurrent)
	assert.Equal(t, "def456", entries[1].ID)
	assert.False(t, entries[1].IsCurrent)
}

func TestHandleEvolog(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.Evolog("abc")).SetOutput([]byte(
		`{"commit_id":"d00e01ea","time":"2026-02-27 15:03","operation":"snapshot working copy","predecessor_ids":["3e061968"],"diff":"diff --git a/x b/x\n"}` + "\n" +
			`{"commit_id":"3e061968","time":"2026-02-27 15:01","operation":"new empty commit","predecessor_ids":[],"diff":""}` + "\n"))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/evolog?revision=abc", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp []jj.EvologEntry
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Len(t, resp, 2)
	assert.Equal(t, "d00e01ea", resp[0].CommitId)
	assert.Equal(t, "snapshot working copy", resp[0].Operation)
	assert.Equal(t, []string{"3e061968"}, resp[0].PredecessorIds)
	assert.Equal(t, "diff --git a/x b/x\n", resp[0].Diff)
	assert.Empty(t, resp[1].PredecessorIds)
	assert.Empty(t, resp[1].Diff)
}

func TestHandleEvolog_MissingRevision(t *testing.T) {
	srv := newTestServer(testutil.NewMockRunner(t))
	req := httptest.NewRequest("GET", "/api/evolog", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestHandleDiffRange(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.DiffRange("abc", "def", nil)).SetOutput([]byte("diff output"))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/diff-range?from=abc&to=def", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var result map[string]string
	json.NewDecoder(w.Body).Decode(&result)
	assert.Equal(t, "diff output", result["diff"])
}

func TestHandleDiffRange_WithFiles(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.DiffRange("abc", "def", []string{"src/main.go", "README.md"})).SetOutput([]byte("filtered diff"))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/diff-range?from=abc&to=def&files=src/main.go&files=README.md", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleDiffRange_MissingParams(t *testing.T) {
	srv := newTestServer(testutil.NewMockRunner(t))

	// Missing both
	req := httptest.NewRequest("GET", "/api/diff-range", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)
	assert.Equal(t, http.StatusBadRequest, w.Code)

	// Missing to
	req = httptest.NewRequest("GET", "/api/diff-range?from=abc", nil)
	w = httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestHandleBookmarkDelete(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.BookmarkDelete("feature")).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(bookmarkNameRequest{Name: "feature"})
	req := jsonPost("/api/bookmark/delete", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

// --- Context expansion tests ---

func TestHandleDiff_WithContext(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.Diff("abc", "", "never", "--tool", ":git", "--context", "10")).SetOutput([]byte("+expanded"))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/diff?revision=abc&context=10", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Contains(t, resp["diff"], "+expanded")
}

func TestHandleDiff_InvalidContext(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	// Invalid context "abc" should be silently ignored — no --context flag passed
	runner.Expect(jj.Diff("abc", "", "never", "--tool", ":git")).SetOutput([]byte("+normal"))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/diff?revision=abc&context=abc", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Contains(t, resp["diff"], "+normal")
}

func TestHandleDiff_LargeContext(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	// Large context value (10000) for full-file expansion — passed through as-is
	runner.Expect(jj.Diff("abc", "", "never", "--tool", ":git", "--context", "10000")).SetOutput([]byte("+full file"))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/diff?revision=abc&context=10000", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Contains(t, resp["diff"], "+full file")
}

// --- Rebase source_mode / target_mode tests ---

func TestHandleRebase_Modes(t *testing.T) {
	tests := []struct {
		name       string
		sourceMode string
		targetMode string
		wantSource string
		wantTarget string
	}{
		{"source -s", "-s", "", "-s", "-d"},
		{"source -b", "-b", "", "-b", "-d"},
		{"target --insert-after", "", "--insert-after", "-r", "--insert-after"},
		{"target --insert-before", "", "--insert-before", "-r", "--insert-before"},
		{"empty defaults to -r/-d", "", "", "-r", "-d"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runner := testutil.NewMockRunner(t)
			revs := jj.NewSelectedRevisions(&jj.Commit{ChangeId: "abc"})
			runner.Expect(jj.Rebase(revs, []string{"def"}, tt.wantSource, tt.wantTarget, jj.RebaseOptions{})).SetOutput([]byte(""))
			expectVisible(runner, "abc", "def")
			defer runner.Verify()

			srv := newTestServer(runner)
			body, _ := json.Marshal(rebaseRequest{
				Revisions: []string{"abc"}, Destination: "def",
				SourceMode: tt.sourceMode, TargetMode: tt.targetMode,
			})
			req := jsonPost("/api/rebase", body)
			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, req)

			assert.Equal(t, http.StatusOK, w.Code)
		})
	}
}

func TestHandleRebase_Flags(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc", "def")
	revs := jj.NewSelectedRevisions(&jj.Commit{ChangeId: "abc"})
	runner.Expect(jj.Rebase(revs, []string{"def"}, "-r", "-d", jj.RebaseOptions{SkipEmptied: true, IgnoreImmutable: true, SimplifyParents: true})).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(rebaseRequest{
		Revisions: []string{"abc"}, Destination: "def",
		SkipEmptied: true, IgnoreImmutable: true, SimplifyParents: true,
	})
	req := jsonPost("/api/rebase", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleRebase_InvalidModes(t *testing.T) {
	tests := []struct {
		name       string
		sourceMode string
		targetMode string
		wantError  string
	}{
		{"invalid source_mode", "--bad", "", "invalid source_mode"},
		{"invalid target_mode", "", "--bad", "invalid target_mode"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newTestServer(testutil.NewMockRunner(t))
			body, _ := json.Marshal(rebaseRequest{
				Revisions: []string{"abc"}, Destination: "def",
				SourceMode: tt.sourceMode, TargetMode: tt.targetMode,
			})
			req := jsonPost("/api/rebase", body)
			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, req)

			assert.Equal(t, http.StatusBadRequest, w.Code)
			var resp map[string]string
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Contains(t, resp["error"], tt.wantError)
		})
	}
}

// --- Bookmark track/untrack tests ---

func TestHandleBookmarkTrack(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	// No remote bookmark yet: jj tracks it as "not created yet", so it still goes.
	runner.Expect(jj.RemoteBookmarkTargets("feature", "origin", true)).SetOutput(nil)
	runner.Expect(jj.BookmarkTrack("feature", "origin")).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(bookmarkRemoteRequest{Name: "feature", Remote: "origin"})
	req := jsonPost("/api/bookmark/track", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleBookmarkTrack_NoRemote(t *testing.T) {
	srv := newTestServer(testutil.NewMockRunner(t))
	body, _ := json.Marshal(bookmarkRemoteRequest{Name: "feature"})
	req := jsonPost("/api/bookmark/track", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), "name and remote are required")
}

func TestHandleBookmarkSetToRemote(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.RemoteBookmarkTargets("master", "origin", true)).SetOutput([]byte(`{"commit_id":"0123456789ab","change_id":"kxyzwvutsrqp","hidden":false}` + "\n"))
	runner.Expect(jj.BookmarkSetToRemote("master", "origin")).SetOutput([]byte("Moved bookmark master from div +abc... to +def..."))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(bookmarkRemoteRequest{Name: "master", Remote: "origin"})
	req := jsonPost("/api/bookmark/set-to-remote", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

// Set-to-remote with no such remote bookmark (a fetch deleted it since the log
// was loaded) is a 409 no_remote_bookmark that names it, not jj's "Revision …
// doesn't exist" as a 500; the command doesn't run. It carries the op-id, as
// every refusal of a stale view does, so the client reloads its log.
func TestHandleBookmarkSetToRemote_Missing(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Allow(jj.CurrentOpId()).SetOutput([]byte("abc123"))
	runner.Expect(jj.RemoteBookmarkTargets("gone", "origin", true)).SetOutput(nil)
	defer runner.Verify()
	srv := newTestServer(runner)
	body, _ := json.Marshal(bookmarkRemoteRequest{Name: "gone", Remote: "origin"})
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/bookmark/set-to-remote", body))
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Equal(t, "abc123", w.Header().Get("X-JJ-Op-Id"))
	var resp map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, codeNoRemoteBookmark, resp["code"])
	assert.Equal(t, "there is no remote bookmark gone@origin (fetch to see what origin has now)", resp["error"])
}

// A conflicted remote bookmark has several targets. Track refuses one hidden
// among them, naming the remote bookmark; set-to-remote, which needs one
// target (jj fails "resolved to more than one revision", a 500), refuses the
// conflicted bookmark itself first.
func TestHandleBookmarkRemoteTarget_HiddenAmongTargets(t *testing.T) {
	for _, tc := range []struct{ path, code, msg string }{
		{"/api/bookmark/track", codeHiddenRevision, "b@up is at fedcba987654, a hidden commit (rewritten or abandoned), and jj would bring it back"},
		{"/api/bookmark/set-to-remote", codeNotOneRevision, "b@up is conflicted: it points to 2 commits, and the bookmark can be set to one only (a fetch from up usually settles it)"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			runner := testutil.NewMockRunner(t)
			runner.Allow(jj.CurrentOpId()).SetOutput([]byte("abc123"))
			runner.Expect(jj.RemoteBookmarkTargets("b", "up", true)).SetOutput([]byte(
				`{"commit_id":"0123456789ab","change_id":"kxyzwvutsrqp","hidden":false}` + "\n" +
					`{"commit_id":"fedcba987654","change_id":"kmnopqrstuvw","hidden":true}` + "\n"))
			defer runner.Verify()
			srv := newTestServer(runner)
			body, _ := json.Marshal(bookmarkRemoteRequest{Name: "b", Remote: "up"})
			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, jsonPost(tc.path, body))
			require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
			var resp map[string]string
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, tc.code, resp["code"])
			assert.Equal(t, tc.msg, resp["error"])
		})
	}
}

// Track of a conflicted remote bookmark whose targets are all visible goes
// ahead: jj tracks it, and the local bookmark takes on the conflict.
func TestHandleBookmarkTrack_Conflicted(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.RemoteBookmarkTargets("b", "up", true)).SetOutput([]byte(
		`{"commit_id":"0123456789ab","change_id":"kxyzwvutsrqp","hidden":false}` + "\n" +
			`{"commit_id":"fedcba987654","change_id":"kmnopqrstuvw","hidden":false}` + "\n"))
	runner.Expect(jj.BookmarkTrack("b", "up")).SetOutput([]byte(""))
	defer runner.Verify()
	srv := newTestServer(runner)
	body, _ := json.Marshal(bookmarkRemoteRequest{Name: "b", Remote: "up"})
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/bookmark/track", body))
	assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
}

func TestHandleBookmarkSetToRemote_NoRemote(t *testing.T) {
	// Validation matches the rest of the bookmarkRemoteMutation family.
	srv := newTestServer(testutil.NewMockRunner(t))
	body, _ := json.Marshal(bookmarkRemoteRequest{Name: "master"})
	req := jsonPost("/api/bookmark/set-to-remote", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestHandleBookmarkTrack_MissingName(t *testing.T) {
	srv := newTestServer(testutil.NewMockRunner(t))
	body, _ := json.Marshal(bookmarkRemoteRequest{Remote: "origin"})
	req := jsonPost("/api/bookmark/track", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), "name and remote are required")
}

func TestHandleBookmarkUntrack(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.BookmarkUntrack("feature", "origin")).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(bookmarkRemoteRequest{Name: "feature", Remote: "origin"})
	req := jsonPost("/api/bookmark/untrack", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

// --- Mutation runner-error tests ---

func TestHandleNew_RunnerError(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc")
	runner.Expect(jj.New(jj.NewSelectedRevisions(&jj.Commit{ChangeId: "abc"}))).SetError(errors.New("jj new failed"))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(newRequest{Revisions: []string{"abc"}})
	req := jsonPost("/api/new", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
	var resp map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "jj new failed", resp["error"])
}

func TestHandleAbandon_RunnerError(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	revs := jj.NewSelectedRevisions(&jj.Commit{ChangeId: "abc"})
	runner.Expect(jj.Abandon(revs, false)).SetError(errors.New("jj abandon failed"))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(abandonRequest{Revisions: []string{"abc"}})
	req := jsonPost("/api/abandon", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
}

// checkHidden: a revision a mutation acts on, builds on or lands on that names
// a hidden commit is refused before jj brings it back — every route's refusal
// is in TestMutationRoutes_RefuseHiddenOperands; here, what it skips and a
// look that fails.
func TestCheckHidden(t *testing.T) {
	const src = "kqrstuvwxyzk" // a change id: never looked at
	revs := jj.FromIDs([]string{src})

	t.Run("change ids: no look", func(t *testing.T) {
		runner := testutil.NewMockRunner(t)
		runner.Expect(jj.Rebase(revs, []string{"kmnopqrstuvw"}, "-r", "-d", jj.RebaseOptions{})).SetOutput(nil)
		defer runner.Verify()
		srv := newTestServer(runner)
		body, _ := json.Marshal(rebaseRequest{Revisions: []string{src}, Destination: "kmnopqrstuvw"})
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, jsonPost("/api/rebase", body))
		assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
	})

	// Abandon: jj skips a hidden revision and says so. Restore-from's from:
	// the evolog restores an old version, which is hidden.
	t.Run("abandon, and restore-from's from: no look", func(t *testing.T) {
		runner := testutil.NewMockRunner(t)
		runner.Expect(jj.Abandon(jj.FromIDs([]string{"0123456789ab"}), false)).SetOutput(nil)
		runner.Expect(jj.RestoreFromTo("0123456789ab", src)).SetOutput(nil)
		defer runner.Verify()
		srv := newTestServer(runner)
		for path, req := range map[string]any{
			"/api/abandon":      abandonRequest{Revisions: []string{"0123456789ab"}},
			"/api/restore-from": restoreFromRequest{From: "0123456789ab", To: src},
		} {
			body, _ := json.Marshal(req)
			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, jsonPost(path, body))
			assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
		}
	})

	// A revision the expect header names, checkExpect has just proven visible:
	// a divergent row, sent by commit id, costs no second look.
	t.Run("named in the expect header: no look", func(t *testing.T) {
		runner := testutil.NewMockRunner(t)
		exp := []jj.Expectation{{Rev: "0123456789ab", CommitId: "0123456789ab"}}
		runner.Expect(jj.DebugSnapshot()).SetOutput(nil)
		runner.Expect(jj.ExpectedIdentities(exp)).SetOutput([]byte(`{"commit_id":"0123456789ab","change_id":"kxyzwvutsrqp","hidden":false}` + "\n"))
		runner.Expect(jj.Edit("0123456789ab", false)).SetOutput(nil)
		defer runner.Verify()
		srv := newTestServer(runner)
		body, _ := json.Marshal(editRequest{Revision: "0123456789ab"})
		req := jsonPost("/api/edit", body)
		req.Header.Set(expectHeader, "0123456789ab=0123456789ab")
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, req)
		assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
	})

	t.Run("after an expect check, no second snapshot", func(t *testing.T) {
		runner := testutil.NewMockRunner(t)
		exp := []jj.Expectation{{Rev: src, CommitId: "fedcba987654"}}
		runner.Expect(jj.DebugSnapshot()).SetOutput(nil)
		runner.Expect(jj.ExpectedIdentities(exp)).SetOutput([]byte(`{"commit_id":"fedcba987654","change_id":"` + src + `","hidden":false}` + "\n"))
		runner.Expect(jj.HiddenAmong([]string{"main"}, false)).SetOutput(nil)
		runner.Expect(jj.Squash(revs, "main", nil, false, false, "")).SetOutput(nil)
		defer runner.Verify()
		srv := newTestServer(runner)
		body, _ := json.Marshal(squashRequest{Revisions: []string{src}, Destination: "main"})
		req := jsonPost("/api/squash", body)
		req.Header.Set(expectHeader, src+"=fedcba987654")
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, req)
		assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
	})

	t.Run("a look jj fails: the command reports it", func(t *testing.T) {
		runner := testutil.NewMockRunner(t)
		runner.Expect(jj.HiddenAmong([]string{"nosuch"}, true)).SetError(errors.New("exit code 1: Error: Revision `nosuch` doesn't exist"))
		runner.Expect(jj.Rebase(revs, []string{"nosuch"}, "-r", "-d", jj.RebaseOptions{})).SetError(errors.New("exit code 1: Error: Revision `nosuch` doesn't exist"))
		defer runner.Verify()
		srv := newTestServer(runner)
		body, _ := json.Marshal(rebaseRequest{Revisions: []string{src}, Destination: "nosuch"})
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, jsonPost("/api/rebase", body))
		assert.Equal(t, http.StatusInternalServerError, w.Code)
		assert.Contains(t, w.Body.String(), "doesn't exist")
	})
}

// A pinned id that doesn't name exactly one revision (a divergent change, or
// one that is gone) is a 409 with its own code, not jj's raw error as a 500,
// and not revision_changed: the id may be one a person typed, where nothing
// changed.
func TestRunMutation_NotOneRevision(t *testing.T) {
	for _, msg := range []string{
		"exit code 1: Error: The revset has more than the expected 1 revisions",
		"exit code 1: Error: The revset has fewer than the expected 1 revisions (got 0)",
	} {
		runner := testutil.NewMockRunner(t)
		revs := jj.NewSelectedRevisions(&jj.Commit{ChangeId: "kxyzwvutsrqp"})
		runner.Expect(jj.Abandon(revs, false)).SetError(errors.New(msg))
		srv := newTestServer(runner)
		body, _ := json.Marshal(abandonRequest{Revisions: []string{"kxyzwvutsrqp"}})
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, jsonPost("/api/abandon", body))
		runner.Verify()

		assert.Equal(t, http.StatusConflict, w.Code, msg)
		var m map[string]string
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &m))
		assert.Equal(t, codeNotOneRevision, m["code"], msg)
		assert.Contains(t, m["error"], "divergent or gone, or a conflicted bookmark", msg)
	}
}

func TestHandleDescribe_RunnerError(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc")
	args, _ := jj.SetDescription("abc", "desc")
	runner.Expect(args).SetError(errors.New("describe failed"))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(describeRequest{Revision: "abc", Description: "desc"})
	req := jsonPost("/api/describe", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
}

func TestHandleRebase_RunnerError(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc", "def")
	revs := jj.NewSelectedRevisions(&jj.Commit{ChangeId: "abc"})
	runner.Expect(jj.Rebase(revs, []string{"def"}, "-r", "-d", jj.RebaseOptions{})).SetError(errors.New("rebase failed"))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(rebaseRequest{Revisions: []string{"abc"}, Destination: "def"})
	req := jsonPost("/api/rebase", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
}

// A remote whose name isn't a plain symbol is refused before jj runs: newer jj
// reads push's --remote as a pattern, where `a|b` is remotes a and b.
func TestHandleGitPush_RefusesPatternRemote(t *testing.T) {
	for _, flags := range [][]string{
		{"--remote", "a|b"},
		{"--bookmark", `exact:"main"`, "--remote", "(x)"},
		{"--remote=a|b", "--all"},
		{"--remote", `exact:"a|b"`},
	} {
		runner := testutil.NewMockRunner(t) // no expectations: jj must not run
		srv := newTestServer(runner)
		body, _ := json.Marshal(gitFlagsRequest{Flags: flags})
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, jsonPost("/api/git/push", body))
		assert.Equal(t, http.StatusBadRequest, w.Code, "%q", flags)
		assert.Contains(t, w.Body.String(), "can't push to remote", "%q", flags)
		runner.Verify()
	}
}

func TestHandleGitPush_PlainRemoteNames(t *testing.T) {
	for _, flags := range [][]string{
		{"--remote", "origin"},
		{"--bookmark", `exact:"a|b"`, "--remote", "gh-user.name"},
		{"--remote=ünï", "--all"},
	} {
		runner := testutil.NewMockRunner(t)
		if jj.PushNamesBookmarks(flags) {
			runner.Expect(jj.GitPush(flags...)).SetOutput([]byte("Nothing changed.\n"))
		} else {
			runner.Expect(jj.GitPushPlan(flags...)).SetOutput([]byte("Nothing changed.\n"))
		}
		srv := newTestServer(runner)
		body, _ := json.Marshal(gitFlagsRequest{Flags: flags})
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, jsonPost("/api/git/push", body))
		assert.Equal(t, http.StatusOK, w.Code, "%q", flags)
		runner.Verify()
	}
}

// GitModal's "Push current change" sends the selected revision's id bare;
// jj would read it as a symbol, and a tag or bookmark named like that id would
// be pushed in its place. The argv is written out, not built with jj.GitPush,
// so the test doesn't use the builder as its own oracle.
func TestHandleGitPush_PinsChangeId(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect([]string{"git", "push", "--change", "exactly(change_id(kxyzwvutsrqp), 1)", "--remote", "origin"}).
		SetOutput([]byte("Creating bookmark push-kxyzwvutsrqp for revision kxyzwvutsrqp\n"))
	defer runner.Verify()
	srv := newTestServer(runner)
	body, _ := json.Marshal(gitFlagsRequest{Flags: []string{"--change", "kxyzwvutsrqp", "--remote", "origin"}})
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/git/push", body))
	assert.Equal(t, http.StatusOK, w.Code)
}

// The change was abandoned, or became divergent, after the page showed it: the
// push says so, not in jj's words about a revset.
func TestHandleGitPush_ChangeGone(t *testing.T) {
	for _, text := range []string{
		"Error: The revset has fewer than the expected 1 revisions (got 0)\n",
		"Error: The revset has more than the expected 1 revisions\n",
	} {
		runner := testutil.NewMockRunner(t)
		runner.Expect([]string{"git", "push", "--change", "exactly(change_id(kxyzwvutsrqp), 1)"}).
			SetOutput([]byte(text)).SetError(errors.New("exit status 1"))
		srv := newTestServer(runner)
		body, _ := json.Marshal(gitFlagsRequest{Flags: []string{"--change", "kxyzwvutsrqp"}})
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, jsonPost("/api/git/push", body))
		runner.Verify()
		frames := strings.Split(strings.TrimSpace(w.Body.String()), "\n")
		var done map[string]any
		require.NoError(t, json.Unmarshal([]byte(frames[len(frames)-1]), &done))
		assert.Equal(t, codeNotOneRevision, done["code"], text)
		assert.Equal(t, "the revision to push isn't exactly one commit: its change is divergent or gone", done["error"], text)
	}
}

// A --change naming a hidden commit is refused before the push starts: jj
// would create the push bookmark on it and bring it back. A change id isn't
// looked at (TestHandleGitPush_PinsChangeId); a visible commit id is pushed.
func TestHandleGitPush_RefusesHiddenChange(t *testing.T) {
	const hidden = "0123456789ab"
	hiddenRow := []byte(`{"commit_id":"` + hidden + `","change_id":"kxyzwvutsrqp","hidden":true}` + "\n")
	for _, tt := range []struct {
		flags []string
		look  []string
	}{
		{[]string{"--change", hidden, "--remote", "origin"}, []string{hidden}},
		{[]string{"--change=" + hidden}, []string{hidden}},
		{[]string{"--change", "kqrstuvwxyzk", "--change", "@-", "--change", hidden}, []string{"@-", hidden}},
	} {
		runner := testutil.NewMockRunner(t)
		runner.Expect(jj.HiddenAmong(tt.look, true)).SetOutput(hiddenRow)
		srv := newTestServer(runner)
		body, _ := json.Marshal(gitFlagsRequest{Flags: tt.flags})
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, jsonPost("/api/git/push", body))
		runner.Verify() // the look ran, and no push after it
		require.Equal(t, http.StatusConflict, w.Code, "%q: %s", tt.flags, w.Body.String())
		var m map[string]string
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &m))
		assert.Equal(t, codeHiddenRevision, m["code"])
		assert.Equal(t, hidden+" is a hidden commit (rewritten or abandoned), and jj would bring it back", m["error"])
	}

	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.HiddenAmong([]string{hidden}, true)).SetOutput(nil)
	runner.Expect([]string{"git", "push", "--change", "exactly(commit_id(0123456789ab), 1)"}).
		SetOutput([]byte("Creating bookmark push-kxyzwvutsrqp for revision kxyzwvutsrqp\n"))
	defer runner.Verify()
	srv := newTestServer(runner)
	body, _ := json.Marshal(gitFlagsRequest{Flags: []string{"--change", hidden}})
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/git/push", body))
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"done":true`)
}

// expect_change_id / expect_commit_id: a push that names no bookmark or revision
// takes the bookmarks up to @, wherever @ is when jj runs. Moved in a terminal
// before the client's log showed it, that was another branch's bookmark: refused
// (409 wc_moved) before the stream starts.
func TestHandleGitPush_ExpectWorkingCopy(t *testing.T) {
	at := func(commit, change string) []byte {
		return []byte(`{"commit_id":"` + commit + `","change_id":"` + change + `","hidden":false}` + "\n")
	}
	post := func(runner *testutil.MockRunner, req gitPushRequest) *httptest.ResponseRecorder {
		b, _ := json.Marshal(req)
		w := httptest.NewRecorder()
		newTestServer(runner).Mux.ServeHTTP(w, jsonPost("/api/git/push", b))
		return w
	}
	remote := gitFlagsRequest{Flags: []string{"--remote", "origin"}}

	for name, out := range map[string][]byte{
		"@ is another change":      at("c9", "y9"),
		"jj's answer didn't parse": []byte("?"),
	} {
		t.Run(name+": refused, nothing pushed", func(t *testing.T) {
			runner := testutil.NewMockRunner(t)
			defer runner.Verify()
			runner.Expect(jj.SnapshotIdentity("@")).SetOutput(out)
			w := post(runner, gitPushRequest{gitFlagsRequest: remote, ExpectChangeId: "z1"})
			assert.Equal(t, http.StatusConflict, w.Code)
			assert.JSONEq(t, `{"error":"the working copy is no longer at z1","code":"wc_moved"}`, w.Body.String())
		})
	}
	// Files changed or the description was edited since: a new commit id, the
	// same change. One look at @, then the push (its dry run: nothing to push).
	t.Run("@ was rewritten: pushed", func(t *testing.T) {
		runner := testutil.NewMockRunner(t)
		defer runner.Verify()
		runner.Expect(jj.SnapshotIdentity("@")).SetOutput(at("c2", "z1"))
		runner.Expect(jj.GitPushPlan(remote.Flags...)).SetOutput([]byte("Nothing changed.\n"))
		w := post(runner, gitPushRequest{gitFlagsRequest: remote, ExpectChangeId: "z1"})
		assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Contains(t, w.Body.String(), `"done":true`)
	})
	t.Run("a copy of a divergent change: its commit", func(t *testing.T) {
		runner := testutil.NewMockRunner(t)
		defer runner.Verify()
		runner.Expect(jj.SnapshotIdentity("@")).SetOutput(at("c1", "z1"))
		runner.Expect(jj.GitPushPlan(remote.Flags...)).SetOutput([]byte("Nothing changed.\n"))
		w := post(runner, gitPushRequest{gitFlagsRequest: remote, ExpectCommitId: "c1"})
		assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
	})
	t.Run("a hidden --change is still refused", func(t *testing.T) {
		const hidden = "0123456789ab"
		runner := testutil.NewMockRunner(t)
		defer runner.Verify()
		runner.Expect(jj.SnapshotIdentity("@")).SetOutput(at("c1", "z1"))
		runner.Expect(jj.HiddenAmong([]string{hidden}, true)).SetOutput([]byte(`{"commit_id":"` + hidden + `","change_id":"z2","hidden":true}` + "\n"))
		w := post(runner, gitPushRequest{gitFlagsRequest: gitFlagsRequest{Flags: []string{"--change", hidden}}, ExpectChangeId: "z1"})
		assert.Equal(t, http.StatusConflict, w.Code)
		assert.Contains(t, w.Body.String(), codeHiddenRevision)
	})
	t.Run("ids only, never revset syntax", func(t *testing.T) {
		runner := testutil.NewMockRunner(t)
		defer runner.Verify()
		assert.Equal(t, http.StatusBadRequest, post(runner, gitPushRequest{ExpectChangeId: "all()"}).Code)
		assert.Equal(t, http.StatusBadRequest, post(runner, gitPushRequest{ExpectCommitId: "@-"}).Code)
	})
}

func TestHandleGitPush_RunnerError(t *testing.T) {
	// Real-world failure: jj writes "Error: ..." to stderr (streamed as a line),
	// then exits non-zero (surfaces on Close). streamMutation echoes the streamed
	// content as the error message — closeErr.Error() is just "exit status 1".
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.GitPushPlan("--all")).
		SetOutput([]byte("Error: bookmark main is conflicted\n")).
		SetError(errors.New("exit status 1"))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(gitFlagsRequest{Flags: []string{"--all"}})
	req := jsonPost("/api/git/push", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	// Headers already flushed before error detected — status is 200.
	assert.Equal(t, http.StatusOK, w.Code)

	lines := strings.Split(strings.TrimRight(w.Body.String(), "\n"), "\n")
	var done map[string]any
	require.NoError(t, json.Unmarshal([]byte(lines[len(lines)-1]), &done))
	assert.Equal(t, true, done["done"])
	assert.Equal(t, "Error: bookmark main is conflicted", done["error"])
}

func TestHandleGitPush_RunnerErrorNoOutput(t *testing.T) {
	// Pathological: exit-nonzero with nothing written. Fall back to closeErr text.
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.GitPushPlan("--all")).SetError(errors.New("exit status 128"))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(gitFlagsRequest{Flags: []string{"--all"}})
	req := jsonPost("/api/git/push", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	var done map[string]any
	require.NoError(t, json.Unmarshal([]byte(strings.TrimRight(w.Body.String(), "\n")), &done))
	assert.Equal(t, "exit status 128", done["error"])
}

// A streamed command outlives its client: the client leaving doesn't cancel
// it, and only streamGrace after that does. While the client is there it has
// no bound; its own cancel ends it at once.
func TestStreamContext_OutlivesTheClient(t *testing.T) {
	old := streamGrace
	streamGrace = 50 * time.Millisecond
	t.Cleanup(func() { streamGrace = old })

	reqCtx, leave := context.WithCancel(context.Background())
	ctx, cancel := streamContext(httptest.NewRequest("POST", "/api/git/push", nil).WithContext(reqCtx), nil)
	defer cancel()
	leave()
	assert.NoError(t, ctx.Err(), "the client leaving doesn't stop the command")
	select {
	case <-ctx.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("not cancelled streamGrace after the client left")
	}

	staying, stay := context.WithCancel(context.Background())
	defer stay()
	ctx, cancel = streamContext(httptest.NewRequest("POST", "/api/git/push", nil).WithContext(staying), nil)
	time.Sleep(4 * streamGrace)
	assert.NoError(t, ctx.Err(), "no bound while the client is there")
	cancel()
	assert.Error(t, ctx.Err())
}

// overlongRunner streams out, and notes whether the reader reached its end.
type overlongRunner struct {
	*testutil.MockRunner
	out     []byte
	reached bool
}

func (r *overlongRunner) StreamCombined(context.Context, []string) (io.ReadCloser, error) {
	return io.NopCloser(readerFunc(func(p []byte) (int, error) {
		n := copy(p, r.out)
		r.out = r.out[n:]
		if len(r.out) == 0 {
			r.reached = true
			if n == 0 {
				return 0, io.EOF
			}
		}
		return n, nil
	})), nil
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// A line longer than lineMax is cut, and the rest of jj's output is still
// read: closing the pipe early would kill jj partway, as a
// client leaving used to.
func TestStreamMutation_ReadsPastAnOverlongLine(t *testing.T) {
	mock := testutil.NewMockRunner(t)
	mock.Allow(jj.CurrentOpId()).SetOutput([]byte("abc123"))
	r := &overlongRunner{MockRunner: mock, out: []byte("start\n" + strings.Repeat("x", 1<<20+10) + "\nlast\n")}
	srv := NewServer(r, "")
	body, _ := json.Marshal(gitFlagsRequest{Flags: []string{"--bookmark", "main"}})
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/git/push", body))
	assert.Equal(t, http.StatusOK, w.Code)
	assert.True(t, r.reached, "jj's output was read to its end")
	assert.Contains(t, w.Body.String(), `"done":true`)
}

// --- Commit tests ---

func TestHandleCommit(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.CommitWorkingCopy("")).SetOutput([]byte("Working copy now at: abc12345"))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := jsonPost("/api/commit", []byte("{}"))
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Contains(t, resp["output"], "Working copy now at")
}

// base_commit_id: the commit the description editor read its text from.
// Describe and commit refuse (409 content_changed) when the revision's
// description is no longer that commit's — changed outside while the user typed.
func TestHandleDescribeCommit_BaseCommitId(t *testing.T) {
	type tc struct {
		name, path, rev string
		body            any
		write           jj.CommandArgs
		stdin           string
	}
	describeArgs, describeStdin := jj.SetDescription("abc", "mine")
	cases := []tc{
		{"describe", "/api/describe", "abc", describeRequest{Revision: "abc", Description: "mine", BaseCommitId: "c1"}, describeArgs, describeStdin},
		{"commit", "/api/commit", "@", commitRequest{Message: "mine", BaseCommitId: "c1"}, jj.CommitWorkingCopy("mine"), ""},
	}
	post := func(srv *Server, path string, body any) *httptest.ResponseRecorder {
		b, _ := json.Marshal(body)
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, jsonPost(path, b))
		return w
	}
	for _, c := range cases {
		t.Run(c.name+": same description (only the tree moved) writes", func(t *testing.T) {
			runner := testutil.NewMockRunner(t)
			runner.Expect(jj.GetDescription(c.rev)).SetOutput(descRecord("theirs\n"))
			runner.Expect(jj.GetDescription("c1")).SetOutput(descRecord("theirs\n"))
			runner.Expect(c.write).SetExpectedStdin(c.stdin).SetOutput([]byte(""))
			if c.path == "/api/describe" {
				expectVisible(runner, c.rev)
			}
			defer runner.Verify()
			w := post(newTestServer(runner), c.path, c.body)
			assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
		})
		// The first send's answer was lost and the page sent it again.
		t.Run(c.name+": already the text sent (jj ends it with a newline) writes", func(t *testing.T) {
			runner := testutil.NewMockRunner(t)
			runner.Expect(jj.GetDescription(c.rev)).SetOutput(descRecord("mine\n"))
			runner.Expect(jj.GetDescription("c1")).SetOutput(descRecord("theirs\n"))
			runner.Expect(c.write).SetExpectedStdin(c.stdin).SetOutput([]byte(""))
			if c.path == "/api/describe" {
				expectVisible(runner, c.rev)
			}
			defer runner.Verify()
			w := post(newTestServer(runner), c.path, c.body)
			assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
		})
		t.Run(c.name+": changed outside is refused, nothing written", func(t *testing.T) {
			runner := testutil.NewMockRunner(t)
			runner.Expect(jj.GetDescription(c.rev)).SetOutput(descRecord("written outside\n"))
			runner.Expect(jj.GetDescription("c1")).SetOutput(descRecord("theirs\n"))
			defer runner.Verify() // and the write was never expected: MockRunner fails on it
			w := post(newTestServer(runner), c.path, c.body)
			assert.Equal(t, http.StatusConflict, w.Code)
			var resp map[string]string
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, codeContentChanged, resp["code"])
			assert.Contains(t, resp["error"], "changed since you opened it")
		})
	}
	t.Run("a base that is not a commit id is rejected", func(t *testing.T) {
		runner := testutil.NewMockRunner(t)
		defer runner.Verify()
		srv := newTestServer(runner)
		assert.Equal(t, http.StatusBadRequest, post(srv, "/api/describe", describeRequest{Revision: "abc", BaseCommitId: "all()"}).Code)
		assert.Equal(t, http.StatusBadRequest, post(srv, "/api/commit", commitRequest{BaseCommitId: "@-"}).Code)
	})
}

// slowWriter keeps each jj describe and each file write running a moment, and
// notes how many ran and whether two ran at the same time. hold, when set, keeps
// each one until it is closed.
type slowWriter struct {
	*testutil.MockRunner
	running, ran atomic.Int32
	overlapped   atomic.Bool
	hold         chan struct{}
}

func (r *slowWriter) write() {
	r.ran.Add(1)
	if r.running.Add(1) > 1 {
		r.overlapped.Store(true)
	}
	if r.hold != nil {
		<-r.hold
	}
	time.Sleep(20 * time.Millisecond)
	r.running.Add(-1)
}

func (r *slowWriter) RunForMutation(context.Context, []string, string) ([]byte, []byte, error) {
	r.write()
	return nil, nil, nil
}

func (r *slowWriter) WriteFile(context.Context, string, []byte) error {
	r.write()
	return nil
}

// The page sends a describe or a file save again when the connection is lost,
// with the first maybe still running: two describes at once can leave the commit
// divergent, and a save that arrives late can replace a newer one.
func TestWritesSentAgain_OneAtATime(t *testing.T) {
	for path, body := range map[string]any{
		"/api/describe":   describeRequest{Revision: "abc", Description: "mine"},
		"/api/file-write": fileWriteRequest{Path: "f.txt", Content: "mine"},
	} {
		setup := func(t *testing.T) (*slowWriter, func(context.Context)) {
			r := &slowWriter{MockRunner: testutil.NewMockRunner(t)}
			r.Allow(jj.HiddenAmong([]string{"abc"}, true))
			r.Allow(jj.CurrentOpId())
			r.Allow(jj.SnapshotIdentity("@"))
			srv := NewServer(r, "")
			data, err := json.Marshal(body)
			require.NoError(t, err)
			return r, func(ctx context.Context) {
				srv.Mux.ServeHTTP(httptest.NewRecorder(), jsonPost(path, data).WithContext(ctx))
			}
		}
		t.Run(path, func(t *testing.T) {
			r, post := setup(t)
			var wg sync.WaitGroup
			for range 3 {
				wg.Go(func() { post(t.Context()) })
			}
			wg.Wait()
			assert.EqualValues(t, 3, r.ran.Load())
			assert.False(t, r.overlapped.Load())
		})
		// The first can hang for minutes: a second whose page gave up on it must
		// not run after all that, over whatever came since.
		t.Run(path+": not run once the client left while it waited", func(t *testing.T) {
			r, post := setup(t)
			r.hold = make(chan struct{})
			var wg sync.WaitGroup
			wg.Go(func() { post(t.Context()) })
			require.Eventually(t, func() bool { return r.ran.Load() == 1 }, 5*time.Second, time.Millisecond)
			gone, leave := context.WithCancel(t.Context())
			leave()
			wg.Go(func() { post(gone) })
			time.Sleep(50 * time.Millisecond) // it waits by now; without a lock it runs
			close(r.hold)
			wg.Wait()
			assert.EqualValues(t, 1, r.ran.Load())
		})
	}
}

// expect_change_id / expect_commit_id: `jj commit` takes whatever @ is, so the
// client names the change its message was written for. Commit refuses (409
// wc_moved) when @ is another one: moved outside before the client's log showed it.
func TestHandleCommit_ExpectWorkingCopy(t *testing.T) {
	at := func(commit, change string) []byte {
		return []byte(`{"commit_id":"` + commit + `","change_id":"` + change + `","hidden":false}` + "\n")
	}
	post := func(runner *testutil.MockRunner, body commitRequest) *httptest.ResponseRecorder {
		b, _ := json.Marshal(body)
		w := httptest.NewRecorder()
		newTestServer(runner).Mux.ServeHTTP(w, jsonPost("/api/commit", b))
		return w
	}
	t.Run("@ is still that commit: one look, no description read", func(t *testing.T) {
		runner := testutil.NewMockRunner(t)
		defer runner.Verify()
		runner.Expect(jj.SnapshotIdentity("@")).SetOutput(at("c1", "z1"))
		runner.Expect(jj.CommitWorkingCopy("mine")).SetOutput([]byte(""))
		w := post(runner, commitRequest{Message: "mine", BaseCommitId: "c1", ExpectChangeId: "z1"})
		assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
	})
	t.Run("the change was rewritten (files changed): its description decides", func(t *testing.T) {
		runner := testutil.NewMockRunner(t)
		defer runner.Verify()
		runner.Expect(jj.SnapshotIdentity("@")).SetOutput(at("c2", "z1"))
		runner.Expect(jj.GetDescription("@")).SetOutput([]byte("theirs\n"))
		runner.Expect(jj.GetDescription("c1")).SetOutput([]byte("theirs\n"))
		runner.Expect(jj.CommitWorkingCopy("mine")).SetOutput([]byte(""))
		w := post(runner, commitRequest{Message: "mine", BaseCommitId: "c1", ExpectChangeId: "z1"})
		assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
	})
	// The descriptions aren't read (MockRunner fails on it): the client says the
	// working copy moved, not that a description changed.
	for name, out := range map[string][]byte{
		"@ is another change":      at("c9", "y9"),
		"jj's answer didn't parse": []byte("?"),
	} {
		t.Run(name+": refused, nothing committed", func(t *testing.T) {
			runner := testutil.NewMockRunner(t)
			defer runner.Verify()
			runner.Expect(jj.SnapshotIdentity("@")).SetOutput(out)
			w := post(runner, commitRequest{Message: "mine", BaseCommitId: "c1", ExpectChangeId: "z1"})
			assert.Equal(t, http.StatusConflict, w.Code)
			assert.JSONEq(t, `{"error":"the working copy is no longer at z1","code":"wc_moved"}`, w.Body.String())
		})
	}
	t.Run("ids only, never revset syntax", func(t *testing.T) {
		runner := testutil.NewMockRunner(t)
		defer runner.Verify()
		assert.Equal(t, http.StatusBadRequest, post(runner, commitRequest{ExpectChangeId: "all()"}).Code)
		assert.Equal(t, http.StatusBadRequest, post(runner, commitRequest{ExpectCommitId: "@-"}).Code)
	})
}

func TestHandleCommit_RunnerError(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.CommitWorkingCopy("")).SetError(errors.New("nothing to commit"))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := jsonPost("/api/commit", []byte("{}"))
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
}

// --- Bookmarks with revset test ---

func TestHandleBookmarks_WithRevset(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.BookmarkList("main")).SetOutput([]byte(`{"name":"main","remote":null,"tracked":false,"conflict":false,"commit_id":"abc","added_targets":["abc"],"ahead":0,"behind":0,"synced":true,"description":"desc","author_name":"","author_email":"","commit_ts":0,"mine":false}` + "\n"))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/bookmarks?revset=main", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

// --- Describe stdin verification ---

func TestHandleDescribe_StdinContent(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc")
	args, _ := jj.SetDescription("abc", "new description")
	runner.Expect(args).SetOutput([]byte("")).SetExpectedStdin("new description")
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(describeRequest{Revision: "abc", Description: "new description"})
	req := jsonPost("/api/describe", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleFiles_RunnerError(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.FilesTemplate("abc")).SetError(errors.New("template failed"))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/files?revision=abc", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)
	assert.Equal(t, http.StatusInternalServerError, w.Code)
}

func TestHandleOpLog_CustomLimit(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.OpLog(10)).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/oplog?limit=10", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleOpLog_InvalidLimit(t *testing.T) {
	srv := newTestServer(testutil.NewMockRunner(t))
	req := httptest.NewRequest("GET", "/api/oplog?limit=abc", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestHandleOpLog_LimitClamped(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	// limit=9999 exceeds cap of 1000, falls back to default 50
	runner.Expect(jj.OpLog(50)).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/oplog?limit=9999", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleOpShow(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	opOut := "abc123 user@host 2026-01-01\nrebase commit\nargs: jj rebase -r x -d y\n\nChanged commits:\n+ foo\n- bar\n"
	runner.Expect(jj.OpShow("abc123def456")).SetOutput([]byte(opOut))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/op/show?id=abc123def456", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, opOut, resp["output"])
}

func TestHandleOpShow_InvalidId(t *testing.T) {
	srv := newTestServer(testutil.NewMockRunner(t))
	for _, id := range []string{"", "abc", "--config-file=/tmp/x", "ABC123DEF456", "abc123def45g"} {
		req := httptest.NewRequest("GET", "/api/op/show?id="+url.QueryEscape(id), nil)
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, req)
		assert.Equal(t, http.StatusBadRequest, w.Code, "id=%q should be rejected", id)
	}
}

func TestHandleWorkspaces(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.WorkspaceList()).SetOutput([]byte(wsRow("base2", "skpssuxl", "a14ce848", false, "/home/u/repo-b2") + wsRow("default", "qqqqpqpq", "bbbbbbbb", true, "/home/u/repo")))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/workspaces", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp workspacesResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Len(t, resp.Workspaces, 2)
	assert.Equal(t, "base2", resp.Workspaces[0].Name)
	assert.Equal(t, "skpssuxl", resp.Workspaces[0].ChangeId)
	assert.Equal(t, "default", resp.Workspaces[1].Name)
	assert.Equal(t, "/home/u/repo-b2", resp.Workspaces[0].Path)
	assert.Equal(t, "/home/u/repo", resp.Workspaces[1].Path)
	// Single candidate → template-derived (SSH mode's only signal).
	assert.Equal(t, "default", resp.Current)
}

func TestHandleWorkspaces_SSHTiebreak(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	// Collision: BOTH workspaces report Current=true (same @). Template
	// paths + RepoPath (SSH-mode signal) break the tie.
	runner.Expect(jj.WorkspaceList()).SetOutput([]byte(
		wsRow("base2", "xx", "yy", true, "/home/u/repo-b2") + wsRow("default", "xx", "yy", true, "/home/u/repo")))
	defer runner.Verify()

	srv := newTestServer(runner)
	srv.RepoPath = "/home/u/repo-b2" // SSH mode: RepoDir empty, RepoPath set
	req := httptest.NewRequest("GET", "/api/workspaces", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	var resp workspacesResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "base2", resp.Current) // path-matched, not last-in-loop
}

func TestPickCurrentWorkspace(t *testing.T) {
	pathMap := map[string]string{
		"default":      "/repo/main",
		"ws-secondary": "/repo/ws-two",
	}
	tests := []struct {
		name       string
		candidates []string
		repoDir    string
		want       string
	}{
		{"single candidate wins (SSH mode signal)", []string{"default"}, "", "default"},
		// The bug: two workspaces on same commit → both report Current=true.
		// Path-match against RepoDir breaks the tie.
		{"collision + path match picks correct", []string{"default", "ws-secondary"}, "/repo/main", "default"},
		{"collision + path match picks other", []string{"default", "ws-secondary"}, "/repo/ws-two", "ws-secondary"},
		{"collision + no RepoDir (SSH) → honest empty", []string{"default", "ws-secondary"}, "", ""},
		{"collision + trailing slash normalized", []string{"default", "ws-secondary"}, "/repo/main/", "default"},
		{"zero candidates → empty", nil, "/repo/main", ""},
		// The index is additive-only: primary workspace (default) often has
		// no entry. If exactly one candidate is unmapped AND no other
		// candidate's path matches us → the unmapped one is us by elimination.
		{"primary not in index, other paths don't match → elimination",
			[]string{"primary", "ws-secondary"}, "/some/other/root", "primary"},
		{"two unmapped → can't eliminate → honest empty",
			[]string{"primary", "other-unmapped"}, "/some/other/root", ""},
		// Edge: neither is in index. Elimination needs exactly one unmapped.
		{"both candidates unmapped → honest empty",
			[]string{"a", "b"}, "/some/other/root", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, pickCurrentWorkspace(tt.candidates, pathMap, tt.repoDir))
		})
	}
}

func TestHandleWorkspaces_RunnerError(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.WorkspaceList()).SetError(errors.New("workspace list failed"))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/workspaces", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.Contains(t, w.Body.String(), "workspace list failed")
}

// --- Split handler tests ---

func TestHandleSplit(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc")
	runner.Expect(jj.Split("abc", []string{"src/main.go", "README.md"}, false, "")).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(splitRequest{Revision: "abc", Files: []string{"src/main.go", "README.md"}})
	req := jsonPost("/api/split", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleSplit_Parallel(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc")
	runner.Expect(jj.Split("abc", []string{"src/main.go"}, true, "feat: x")).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(splitRequest{Revision: "abc", Files: []string{"src/main.go"}, Parallel: true, Description: "feat: x"})
	req := jsonPost("/api/split", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleSplit_RunnerError(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc")
	runner.Expect(jj.Split("abc", []string{"file.go"}, false, "")).SetError(errors.New("split failed"))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(splitRequest{Revision: "abc", Files: []string{"file.go"}})
	req := jsonPost("/api/split", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
	var resp map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "split failed", resp["error"])
}

// --- SplitHunks handler tests ---
//
// Happy-path is NOT tested here: the jj.SplitWithTool args contain a
// non-deterministic tempfile path, so MockRunner.Expect can't match exactly.
// Instead the three pieces are tested in isolation — SplitWithTool (commands_test),
// writeHunkToolConfig (below), applyHunkSpec (cmd/lightjj/apply_hunks_test) —
// and the handler wiring is the same decodeBody→validate→runMutation shape as
// every other mutation handler. If a predicate-matcher lands in testutil,
// revisit.

func TestHandleSplitHunks_SSHMode501(t *testing.T) {
	// RepoDir="" is the SSH sentinel. newTestServer already uses "" so
	// this test is nearly free — just asserting the gate fires BEFORE any
	// body parsing (body is garbage on purpose).
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()

	srv := newTestServer(runner) // RepoDir="", SelfBinary=""
	req := jsonPost("/api/split-hunks", []byte(`garbage`))
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotImplemented, w.Code)
}

func TestHandleSplitHunks_NoSelfBinary501(t *testing.T) {
	// RepoDir set but SelfBinary not — covers os.Executable() failure.
	// Distinct from SSH mode: local fs is available but we can't tell jj
	// what to invoke.
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()

	srv := newTestServer(runner)
	srv.RepoDir = "/some/repo" // not SSH
	// SelfBinary stays ""

	req := jsonPost("/api/split-hunks", []byte(`{"revision":"abc","spec":{"files":[]}}`))
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotImplemented, w.Code)
}

func TestHandleSplitHunks_Validation(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()

	srv := newTestServer(runner)
	srv.RepoDir = "/some/repo"
	srv.SelfBinary = "/opt/lightjj"
	srv.SelfBinary = "/bin/true" // exists, won't be exec'd (validation fails first)

	cases := []struct {
		name, body string
	}{
		{"missing revision", `{"spec":{"files":[]}}`},
		{"missing spec", `{"revision":"abc"}`},
		{"bad json", `{`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, jsonPost("/api/split-hunks", []byte(tc.body)))
			assert.Equal(t, http.StatusBadRequest, w.Code)
		})
	}
}

func TestWriteHunkToolConfig(t *testing.T) {
	path, err := writeHunkToolConfig("/usr/local/bin/lightjj", "/tmp/spec-abc.json")
	require.NoError(t, err)
	t.Cleanup(func() { os.Remove(path) })

	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	got := string(raw)

	// Assert exact structure — if the TOML shape drifts, jj won't find the
	// merge-tools entry and the error surfaces as a cryptic "tool not
	// found" at runtime, not a test failure.
	assert.Contains(t, got, "[merge-tools.lightjj-hunks]")
	assert.Contains(t, got, `program = "/usr/local/bin/lightjj"`)
	assert.Contains(t, got, `"--apply-hunks=/tmp/spec-abc.json"`)
	// $left/$right are jj's placeholder literals — UNquoted inside the
	// array would break; they must be TOML string values jj substitutes.
	assert.Contains(t, got, `"$left"`)
	assert.Contains(t, got, `"$right"`)
}

func TestWriteHunkToolConfig_PathEscaping(t *testing.T) {
	// %q escapes backslashes — the one case that matters on the platforms
	// we'd actually see (no control chars in real paths). This is the
	// "Windows if we ever care" insurance.
	path, err := writeHunkToolConfig(`C:\Program Files\lightjj.exe`, "/tmp/s.json")
	require.NoError(t, err)
	t.Cleanup(func() { os.Remove(path) })

	raw, _ := os.ReadFile(path)
	assert.Contains(t, string(raw), `"C:\\Program Files\\lightjj.exe"`)
}

// --- Resolve handler tests ---

func TestHandleResolve(t *testing.T) {
	tests := []struct {
		name string
		file string
		tool string
	}{
		{"ours", "src/main.go", ":ours"},
		{"theirs", "README.md", ":theirs"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runner := testutil.NewMockRunner(t)
			runner.Expect(jj.Resolve("abc", tt.file, tt.tool)).SetOutput([]byte(""))
			expectVisible(runner, "abc")
			defer runner.Verify()

			srv := newTestServer(runner)
			body, _ := json.Marshal(resolveRequest{Revision: "abc", File: tt.file, Tool: tt.tool})
			req := jsonPost("/api/resolve", body)
			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, req)

			assert.Equal(t, http.StatusOK, w.Code)
		})
	}
}

func TestHandleMergeResolve_SSHMode501(t *testing.T) {
	// RepoDir="" → !hasLocalFS() → 501 before body parsing.
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := newTestServer(runner)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/merge-resolve", []byte(`{"revision":"abc","path":"f.go","content":"x"}`)))
	assert.Equal(t, http.StatusNotImplemented, w.Code)
}

// side: jj's own :ours/:theirs, which deletes the file where that side deleted
// it (an empty result can't say whether the side deleted or emptied it). No
// tempfile, so SSH mode runs it too.
func TestHandleMergeResolve_Side(t *testing.T) {
	for _, local := range []bool{true, false} {
		t.Run(fmt.Sprintf("local=%v", local), func(t *testing.T) {
			runner := testutil.NewMockRunner(t)
			runner.Allow(jj.CurrentOpId()).SetOutput([]byte("op2"))
			runner.Expect(jj.DebugSnapshot()).SetOutput(nil)
			runner.Expect(jj.Identity("abc")).SetOutput([]byte(`{"commit_id":"c1","change_id":"abc","hidden":false}`))
			runner.Expect([]string{"resolve", "--tool", ":theirs", "-r", "abc", `root-file:"d.txt"`}).SetOutput(nil)
			runner.Expect(jj.SnapshotIdentity("abc")).SetOutput([]byte(`{"commit_id":"c2","change_id":"abc","hidden":false}`))
			defer runner.Verify()
			srv := newTestServer(runner)
			if local {
				srv.RepoDir = "/some/repo"
				srv.SelfBinary = "/opt/lightjj"
			}
			body, _ := json.Marshal(mergeResolveRequest{Revision: "abc", Path: "d.txt", Side: "theirs", BaseCommitId: "c1"})
			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, jsonPost("/api/merge-resolve", body))
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var resp map[string]string
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, "c2", resp["commit_id"])
		})
	}
	for name, body := range map[string]string{
		"unknown side":      `{"revision":"abc","path":"f.go","side":"base"}`,
		"side with content": `{"revision":"abc","path":"f.go","side":"ours","content":"x"}`,
		"side, no revision": `{"path":"f.go","side":"ours"}`,
	} {
		t.Run(name, func(t *testing.T) {
			runner := testutil.NewMockRunner(t)
			defer runner.Verify() // nothing runs
			srv := newTestServer(runner)
			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, jsonPost("/api/merge-resolve", []byte(body)))
			assert.Equal(t, http.StatusBadRequest, w.Code)
		})
	}
}

func TestHandleMergeResolve_Validation(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := newTestServer(runner)
	srv.RepoDir = "/some/repo"
	srv.SelfBinary = "/opt/lightjj"
	for name, body := range map[string]string{
		"missing revision": `{"path":"f.go","content":"x"}`,
		"missing path":     `{"revision":"abc","content":"x"}`,
		"bad json":         `{`,
	} {
		t.Run(name, func(t *testing.T) {
			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, jsonPost("/api/merge-resolve", []byte(body)))
			assert.Equal(t, http.StatusBadRequest, w.Code)
		})
	}
}

func TestHandleMergeResolve_HappyPath(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc")
	// Tempfile path is non-deterministic; match by prefix and inspect args.
	exp := runner.ExpectPrefix([]string{"resolve", "-r", "abc"}).SetOutput([]byte(""))
	// After the resolve: the revision's new commit, the base for the next write.
	runner.Expect(jj.SnapshotIdentity("abc")).SetOutput([]byte(`{"commit_id":"c2","change_id":"abc","hidden":false}`))
	defer runner.Verify()

	srv := newTestServer(runner)
	srv.RepoDir = "/some/repo"
	srv.SelfBinary = "/opt/lightjj"
	body, _ := json.Marshal(mergeResolveRequest{
		Revision: "abc", Path: "src/main.go", Content: "RESOLVED\n",
	})
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/merge-resolve", body))
	assert.Equal(t, http.StatusOK, w.Code)
	var resp map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "c2", resp["commit_id"])

	args := exp.GotArgs()
	require.NotNil(t, args)
	// Shape: resolve -r abc --config <prog> --config <merge-args> --tool ljjcp -- root-file:"src/main.go"
	assert.Equal(t, "--tool", args[7])
	assert.Equal(t, "ljjcp", args[8])
	assert.Equal(t, `root-file:"src/main.go"`, args[10])
	assert.Equal(t, `merge-tools.ljjcp.program="/opt/lightjj"`, args[4])
	assert.Contains(t, args[6], "--copy-file=")
	assert.Contains(t, args[6], "lightjj-resolve-")
	assert.Contains(t, args[6], `,"$output"]`)
}

func TestHandleMergeResolve_EmptyContentNormalised(t *testing.T) {
	// jj rejects empty $output. Handler writes "\n" instead so the request
	// reaches jj rather than failing. Assert the call goes through; the
	// normalisation itself is 3 lines, locked by this not 400ing.
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc")
	runner.ExpectPrefix([]string{"resolve", "-r", "abc"}).SetOutput([]byte(""))
	runner.Allow(jj.SnapshotIdentity("abc")).SetOutput([]byte(`{"commit_id":"c2","change_id":"abc","hidden":false}`))
	defer runner.Verify()

	srv := newTestServer(runner)
	srv.RepoDir = "/some/repo"
	srv.SelfBinary = "/opt/lightjj"
	body, _ := json.Marshal(mergeResolveRequest{Revision: "abc", Path: "f.go", Content: ""})
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/merge-resolve", body))
	assert.Equal(t, http.StatusOK, w.Code)
}

// base_commit_id: the commit the conflict was read from. The resolve is refused
// when the file at the revision differs from it, or the revision is gone or hidden.
func TestHandleMergeResolve_BaseCommitId(t *testing.T) {
	ident := func(commit string, hidden bool) []byte {
		return []byte(fmt.Sprintf(`{"commit_id":%q,"change_id":"abc","hidden":%t}`, commit, hidden))
	}
	setup := func(t *testing.T) (*testutil.MockRunner, *Server) {
		runner := testutil.NewMockRunner(t)
		runner.Allow(jj.CurrentOpId()).SetOutput([]byte("op2"))
		// The success response's next base, read after the resolve.
		runner.Allow(jj.SnapshotIdentity("abc")).SetOutput(ident("c2", false))
		srv := newTestServer(runner)
		srv.RepoDir = "/some/repo"
		srv.SelfBinary = "/opt/lightjj"
		return runner, srv
	}
	post := func(srv *Server, base string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(mergeResolveRequest{Revision: "abc", Path: "f.go", Content: "mine\n", BaseCommitId: base})
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, jsonPost("/api/merge-resolve", body))
		return w
	}
	code := func(w *httptest.ResponseRecorder) string {
		var m map[string]string
		_ = json.Unmarshal(w.Body.Bytes(), &m)
		return m["code"]
	}

	t.Run("revision still at the base: no comparison, resolves", func(t *testing.T) {
		runner, srv := setup(t)
		runner.Expect(jj.DebugSnapshot()).SetOutput(nil)
		runner.Expect(jj.Identity("abc")).SetOutput(ident("c1", false))
		runner.ExpectPrefix([]string{"resolve", "-r", "abc"}).SetOutput(nil)
		defer runner.Verify() // MockRunner fails on any ReadBytes
		assert.Equal(t, http.StatusOK, post(srv, "c1").Code)
	})
	t.Run("rewritten, file the same: resolves", func(t *testing.T) {
		runner, srv := setup(t)
		runner.Expect(jj.DebugSnapshot()).SetOutput(nil)
		runner.Expect(jj.Identity("abc")).SetOutput(ident("c9", false))
		runner.Expect(jj.FileShow("c9", "f.go", false)).SetOutput([]byte("conflict"))
		runner.Expect(jj.FileShow("c1", "f.go", false)).SetOutput([]byte("conflict"))
		runner.ExpectPrefix([]string{"resolve", "-r", "abc"}).SetOutput(nil)
		defer runner.Verify()
		assert.Equal(t, http.StatusOK, post(srv, "c1").Code)
	})
	t.Run("file changed since it was read: refused, nothing resolved", func(t *testing.T) {
		runner, srv := setup(t)
		runner.Expect(jj.DebugSnapshot()).SetOutput(nil)
		runner.Expect(jj.Identity("abc")).SetOutput(ident("c9", false))
		runner.Expect(jj.FileShow("c9", "f.go", false)).SetOutput([]byte("resolved by hand"))
		runner.Expect(jj.FileShow("c1", "f.go", false)).SetOutput([]byte("conflict"))
		defer runner.Verify() // an unexpected `jj resolve` fails the test
		w := post(srv, "c1")
		assert.Equal(t, http.StatusConflict, w.Code)
		assert.Equal(t, codeContentChanged, code(w))
	})
	t.Run("hidden revision: refused as changed", func(t *testing.T) {
		runner, srv := setup(t)
		runner.Expect(jj.DebugSnapshot()).SetOutput(nil)
		runner.Expect(jj.Identity("abc")).SetOutput(ident("c1", true))
		defer runner.Verify()
		w := post(srv, "c1")
		assert.Equal(t, http.StatusConflict, w.Code)
		assert.Equal(t, codeRevisionChanged, code(w))
	})
	t.Run("revision gone: refused as changed", func(t *testing.T) {
		runner, srv := setup(t)
		runner.Expect(jj.DebugSnapshot()).SetOutput(nil)
		runner.Expect(jj.Identity("abc")).SetError(errors.New("Revision `abc` doesn't exist"))
		defer runner.Verify()
		w := post(srv, "c1")
		assert.Equal(t, http.StatusConflict, w.Code)
		assert.Equal(t, codeRevisionChanged, code(w))
	})
	t.Run("snapshot fails: jj's error, not a change", func(t *testing.T) {
		runner, srv := setup(t)
		runner.Expect(jj.DebugSnapshot()).SetError(errors.New("The working copy is stale"))
		defer runner.Verify() // no identity read, no resolve
		w := post(srv, "c1")
		assert.Equal(t, http.StatusInternalServerError, w.Code)
		assert.Empty(t, code(w))
		assert.Contains(t, w.Body.String(), "The working copy is stale")
	})
	t.Run("revset syntax is not a base", func(t *testing.T) {
		runner, srv := setup(t)
		defer runner.Verify()
		assert.Equal(t, http.StatusBadRequest, post(srv, "all()").Code)
	})
}

func TestHandleResolve_InvalidTool(t *testing.T) {
	srv := newTestServer(testutil.NewMockRunner(t))
	body, _ := json.Marshal(resolveRequest{Revision: "abc", File: "file.go", Tool: ":bad"})
	req := jsonPost("/api/resolve", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	var resp map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Contains(t, resp["error"], "tool must be :ours or :theirs")
}

func TestHandleResolve_MissingFields(t *testing.T) {
	srv := newTestServer(testutil.NewMockRunner(t))

	for _, tt := range []struct {
		name string
		body resolveRequest
	}{
		{"missing revision", resolveRequest{File: "file.go", Tool: ":ours"}},
		{"missing file", resolveRequest{Revision: "abc", Tool: ":ours"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body, _ := json.Marshal(tt.body)
			req := jsonPost("/api/resolve", body)
			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, req)
			assert.Equal(t, http.StatusBadRequest, w.Code)
		})
	}
}

func TestHandleResolve_RunnerError(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc")
	runner.Expect(jj.Resolve("abc", "file.go", ":ours")).SetError(errors.New("resolve failed"))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(resolveRequest{Revision: "abc", File: "file.go", Tool: ":ours"})
	req := jsonPost("/api/resolve", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
	var resp map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "resolve failed", resp["error"])
}

func TestHandleFiles_WithConflicts(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.FilesTemplate("abc")).SetOutput(
		[]byte(`{"files":[{"status":"M","path":"src/main.go","added":7,"removed":3},{"status":"M","path":"conflict.go","added":5,"removed":0}],"conflicts":[{"path":"conflict.go","sides":2}]}` + "\n"))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/files?revision=abc", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var files []jj.FileChange
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &files))
	assert.Len(t, files, 2)
	assert.False(t, files[0].Conflict)
	assert.Equal(t, 0, files[0].ConflictSides)
	assert.True(t, files[1].Conflict)
	assert.Equal(t, 2, files[1].ConflictSides)
}

func TestHandleFiles_WithConflictOnlyFile(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.FilesTemplate("abc")).SetOutput(
		[]byte(`{"files":[{"status":"M","path":"src/main.go","added":5,"removed":0}],"conflicts":[{"path":"phantom.go","sides":2}]}` + "\n"))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/files?revision=abc", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var files []jj.FileChange
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &files))
	assert.Len(t, files, 2)
	assert.False(t, files[0].Conflict)
	assert.Equal(t, "phantom.go", files[1].Path)
	assert.True(t, files[1].Conflict)
}

func TestHandleFileShow(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.FileShow("abc", "src/main.go", false)).SetOutput([]byte("file content here"))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/file-show?revision=abc&path=src/main.go", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "file content here", resp["content"])
}

// JSON turns invalid UTF-8 into U+FFFD; the flag is what keeps editors from
// writing that back over the original bytes.
func TestHandleFileShow_LossyFlag(t *testing.T) {
	for content, lossy := range map[string]bool{"caf\xe9": true, "café": false, "has \uFFFD itself": false} {
		runner := testutil.NewMockRunner(t)
		runner.Expect(jj.FileShow("abc", "f", false)).SetOutput([]byte(content))
		w := httptest.NewRecorder()
		newTestServer(runner).Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/file-show?revision=abc&path=f", nil))
		var resp struct{ Lossy bool }
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, lossy, resp.Lossy, "%q", content)
		runner.Verify()
	}
}

func TestHandleFileShow_SnapshotParam(t *testing.T) {
	// ?snapshot=1 → snapshotMarkers=true. merge-controller is the only caller;
	// hunk-review and DiffPanel callers must NOT pass it.
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.FileShow("abc", "f.go", true)).SetOutput([]byte("snap"))
	defer runner.Verify()

	srv := newTestServer(runner)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/file-show?revision=abc&path=f.go&snapshot=1", nil))
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleFileShow_MissingParams(t *testing.T) {
	srv := newTestServer(testutil.NewMockRunner(t))

	for _, tt := range []struct {
		name  string
		query string
	}{
		{"missing revision", "path=foo"},
		{"missing path", "revision=abc"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/api/file-show?"+tt.query, nil)
			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, req)
			assert.Equal(t, http.StatusBadRequest, w.Code)
		})
	}
}

func TestHandleFileShow_RunnerError(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.FileShow("abc", "bad.go", false)).SetError(errors.New("file not found"))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/file-show?revision=abc&path=bad.go", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
	var resp map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "file not found", resp["error"])
}

func TestHandleFileRaw_Image(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.FileShow("abc", "docs/logo.png", false)).SetOutput([]byte("\x89PNG..."))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/file-raw?revision=abc&path=docs/logo.png", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "image/png", w.Header().Get("Content-Type"))
	assert.Equal(t, "nosniff", w.Header().Get("X-Content-Type-Options"))
	assert.Empty(t, w.Header().Get("Content-Disposition"))
	assert.Equal(t, "\x89PNG...", w.Body.String())
}

func TestHandleFileRaw_NonImage_ForcesDownload(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	// .html is the XSS case — serving it with text/html would execute scripts
	runner.Expect(jj.FileShow("abc", "evil.html", false)).SetOutput([]byte("<script>alert(1)</script>"))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/file-raw?revision=abc&path=evil.html", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "application/octet-stream", w.Header().Get("Content-Type"))
	assert.Equal(t, "attachment", w.Header().Get("Content-Disposition"))
}

func TestHandleFileRaw_SVG_CSPNeutersScript(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.FileShow("abc", "evil.svg", false)).SetOutput([]byte("<svg><script>fetch('/api/abandon')</script></svg>"))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/file-raw?revision=abc&path=evil.svg", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	// SVG is image/* so it's served inline (no attachment) — the CSP is what
	// blocks script execution on direct nav. <img> embed path was never at risk.
	assert.Equal(t, "image/svg+xml", w.Header().Get("Content-Type"))
	assert.Empty(t, w.Header().Get("Content-Disposition"))
	assert.Contains(t, w.Header().Get("Content-Security-Policy"), "default-src 'none'")
}

// A hex (content-addressed) revision is resolved via commit_id(…) so a
// tag/bookmark named like a hex prefix can't shadow it and get its MOVABLE
// bytes pinned under the immutable cache. Non-hex revisions pass through bare.
func TestHandleFileRaw_HexPinnedToCommitId(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.FileShow(jj.CommitIdRevset("a1b2c3d4e5f6"), "x.png", false)).SetOutput([]byte("png"))
	runner.Expect(jj.FileShow("main", "x.png", false)).SetOutput([]byte("png"))
	defer runner.Verify()
	srv := newTestServer(runner)

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/file-raw?revision=a1b2c3d4e5f6&path=x.png", nil))
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Header().Get("Cache-Control"), "immutable")

	w = httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/file-raw?revision=main&path=x.png", nil))
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Empty(t, w.Header().Get("Cache-Control"))
}

func TestHandleFileRaw_CacheControl(t *testing.T) {
	srv := newTestServer(testutil.NewMockRunner(t))
	for _, tt := range []struct {
		name, rev string
		cached    bool
	}{
		{"commit_id", "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2", true},
		// Commit.commit_id / parent_ids are commit_id.short() = 12 hex — what
		// DiffPanel actually passes as imageRevision/imageBaseRevision.
		{"short commit_id (12)", "a1b2c3d4e5f6", true},
		{"symbolic @", "@", false},
		{"bookmark", "main", false},
		// 12-char change_id (z–k alphabet) is not hex → moves, so no cache.
		{"change_id", "kxrsownzvtqp", false},
		{"too-short hex", "a1b2c3", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			runner := testutil.NewMockRunner(t)
			rev := tt.rev
			if tt.cached {
				rev = jj.CommitIdRevset(rev)
			}
			runner.Expect(jj.FileShow(rev, "x.png", false)).SetOutput([]byte("png"))
			srv.Runner = runner
			req := httptest.NewRequest("GET", "/api/file-raw?revision="+url.QueryEscape(tt.rev)+"&path=x.png", nil)
			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, req)
			if tt.cached {
				assert.Contains(t, w.Header().Get("Cache-Control"), "immutable")
			} else {
				assert.Empty(t, w.Header().Get("Cache-Control"))
			}
		})
	}
}

func TestHandleFileRaw_PathValidation(t *testing.T) {
	srv := newTestServer(testutil.NewMockRunner(t))
	for _, tt := range []struct{ name, path string }{
		{"traversal", "../etc/passwd"},
		{"absolute", "/etc/passwd"},
		{"jj dir", ".jj/repo/config.toml"},
		{"empty", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/api/file-raw?revision=abc&path="+url.QueryEscape(tt.path), nil)
			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, req)
			assert.Equal(t, http.StatusBadRequest, w.Code)
		})
	}
}

// parseLogOutput tests moved to internal/parser/graph_test.go

// --- Edit handler tests ---

func TestHandleEdit(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc")
	runner.Expect(jj.Edit("abc", false)).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(editRequest{Revision: "abc"})
	req := jsonPost("/api/edit", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleEdit_IgnoreImmutable(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc")
	runner.Expect(jj.Edit("abc", true)).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(editRequest{Revision: "abc", IgnoreImmutable: true})
	req := jsonPost("/api/edit", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleSquash_RunnerError(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc", "def")
	revs := jj.NewSelectedRevisions(&jj.Commit{ChangeId: "abc"})
	runner.Expect(jj.Squash(revs, "def", nil, false, false, "")).SetError(errors.New("squash failed"))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(squashRequest{Revisions: []string{"abc"}, Destination: "def"})
	req := jsonPost("/api/squash", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
	var resp map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "squash failed", resp["error"])
}

func TestHandleSquash_WithFiles(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc", "def")
	revs := jj.NewSelectedRevisions(&jj.Commit{ChangeId: "abc"})
	// "abc" isn't an id as lightjj sends them, so it may name several sources.
	runner.Expect(jj.SquashLeavesOldCopies(revs, "def", []string{"a.go", "b.go"}, true)).SetOutput(nil)
	runner.Expect(jj.Squash(revs, "def", []string{"a.go", "b.go"}, false, false, "")).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(squashRequest{Revisions: []string{"abc"}, Destination: "def", Files: []string{"a.go", "b.go"}})
	req := jsonPost("/api/squash", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

// checkSquashSplit's look at a squash of some files (jj.SquashLeavesOldCopies);
// TestIntegrationSquash_PartOfRevisionAndChild says when it refuses, on real jj.
func TestHandleSquash_SplitsHistory(t *testing.T) {
	const a, b, dest = "kkkkkkkkkkkk", "llllllllllll", "mmmmmmmmmmmm" // change ids: no look for hidden ones
	files := []string{"a.go"}
	look := func(revs ...string) []string { return jj.SquashLeavesOldCopies(jj.FromIDs(revs), dest, files, true) }
	squash := func(files []string, keep bool, revs ...string) []string {
		return jj.Squash(jj.FromIDs(revs), dest, files, keep, false, "")
	}
	row := func(changeId string) string {
		return `{"commit_id":"0123456789ab","change_id":"` + changeId + `","hidden":false}` + "\n"
	}
	post := func(t *testing.T, runner *testutil.MockRunner, req squashRequest) *httptest.ResponseRecorder {
		t.Helper()
		defer runner.Verify()
		req.Destination = dest
		body, _ := json.Marshal(req)
		w := httptest.NewRecorder()
		newTestServer(runner).Mux.ServeHTTP(w, jsonPost("/api/squash", body))
		return w
	}

	t.Run("refused, naming what it would empty", func(t *testing.T) {
		for _, tt := range []struct{ rows, want string }{
			{row(b), "would empty llllllll but only part of a revision below it,"},
			{row(b) + row(a), "would empty llllllll, kkkkkkkk but only part of a revision below them,"},
			{row(b) + row(a) + row(b) + row(a) + row(a), "would empty llllllll, kkkkkkkk, llllllll and 2 more but only"},
		} {
			runner := testutil.NewMockRunner(t)
			runner.Expect(look(a, b)).SetOutput([]byte(tt.rows))
			w := post(t, runner, squashRequest{Revisions: []string{a, b}, Files: files})
			assert.Equal(t, http.StatusConflict, w.Code)
			var got map[string]string
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
			assert.Equal(t, codeSquashSplits, got["code"])
			assert.Contains(t, got["error"], tt.want)
			assert.Contains(t, got["error"], "then abandon every squashed revision left empty")
		}
	})
	t.Run("a look that fails is no yes", func(t *testing.T) {
		runner := testutil.NewMockRunner(t)
		runner.Expect(look(a, b)).SetError(errors.New("argument list too long"))
		w := post(t, runner, squashRequest{Revisions: []string{a, b}, Files: files})
		assert.Equal(t, http.StatusInternalServerError, w.Code)
		assert.Contains(t, w.Body.String(), "argument list too long")
	})
	t.Run("a revision that isn't one: the command's refusal", func(t *testing.T) {
		gone := errors.New("exit code 1: Error: The revset has fewer than the expected 1 revisions")
		runner := testutil.NewMockRunner(t)
		runner.Expect(look(a, b)).SetError(gone)
		runner.Expect(squash(files, false, a, b)).SetError(gone)
		w := post(t, runner, squashRequest{Revisions: []string{a, b}, Files: files})
		assert.Equal(t, http.StatusConflict, w.Code)
		assert.Contains(t, w.Body.String(), codeNotOneRevision)
	})
	t.Run("no look for a squash that can't split", func(t *testing.T) {
		for _, tt := range []struct {
			req  squashRequest
			args []string
		}{
			{squashRequest{Revisions: []string{a}, Files: files}, squash(files, false, a)},
			{squashRequest{Revisions: []string{a, b}}, squash(nil, false, a, b)},
			{squashRequest{Revisions: []string{a, b}, Files: files, KeepEmptied: true}, squash(files, true, a, b)},
		} {
			runner := testutil.NewMockRunner(t)
			runner.Expect(tt.args).SetOutput(nil)
			assert.Equal(t, http.StatusOK, post(t, runner, tt.req).Code)
		}
	})
}

func TestHandleSquash_Flags(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc", "def")
	revs := jj.NewSelectedRevisions(&jj.Commit{ChangeId: "abc"})
	runner.Expect(jj.Squash(revs, "def", nil, true, true, "")).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(squashRequest{
		Revisions: []string{"abc"}, Destination: "def",
		KeepEmptied: true, IgnoreImmutable: true,
	})
	req := jsonPost("/api/squash", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleEdit_RunnerError(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "abc")
	runner.Expect(jj.Edit("abc", false)).SetError(errors.New("edit failed"))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(editRequest{Revision: "abc"})
	req := jsonPost("/api/edit", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
	var resp map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "edit failed", resp["error"])
}

// --- Alias handler tests ---

func TestHandleAliases(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	aliasOutput := `{"key":"aliases.sync","value":["git","fetch","-b","glob:alice/*"]}` + "\n" + `{"key":"aliases.evolve","value":["rebase","--skip-emptied"]}` + "\n"
	runner.Expect(jj.ConfigListAliases()).SetOutput([]byte(aliasOutput))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/aliases", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var aliases []jj.Alias
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &aliases))
	assert.Len(t, aliases, 2)
	assert.Equal(t, "sync", aliases[0].Name)
	assert.Equal(t, []string{"git", "fetch", "-b", "glob:alice/*"}, aliases[0].Command)
}

func TestHandleAliases_NoAliases(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.ConfigListAliases()).SetError(errors.New("no aliases"))
	defer runner.Verify()

	srv := newTestServer(runner)
	req := httptest.NewRequest("GET", "/api/aliases", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var aliases []jj.Alias
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &aliases))
	assert.Len(t, aliases, 0)
}

func TestHandleRevsetSymbols(t *testing.T) {
	get := func(setup func(*testutil.MockRunner)) string {
		runner := testutil.NewMockRunner(t)
		setup(runner)
		defer runner.Verify()
		w := httptest.NewRecorder()
		newTestServer(runner).Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/revset-symbols", nil))
		assert.Equal(t, http.StatusOK, w.Code)
		return w.Body.String()
	}
	assert.JSONEq(t, `{"aliases":[{"name":"HEAD","definition":"@-"}],"tags":["v1"]}`, get(func(r *testutil.MockRunner) {
		r.Expect(jj.ConfigRevsetAliases()).SetOutput([]byte(`{"key":"revset-aliases.HEAD","value":"@-"}` + "\n"))
		r.Expect(jj.TagList()).SetOutput([]byte("\"v1\"\n"))
	}))
	assert.JSONEq(t, `{"aliases":[],"tags":["v1"]}`, get(func(r *testutil.MockRunner) {
		r.Expect(jj.ConfigRevsetAliases()).SetError(errors.New("x"))
		r.Expect(jj.TagList()).SetOutput([]byte("\"v1\"\n"))
	}))
}

// expectAlias expects a run of the alias name (jj.RunAlias), whatever id the
// handler gives it.
func expectAlias(t *testing.T, runner *testutil.MockRunner, name string) *testutil.ExpectedCommand {
	t.Helper()
	args := jj.RunAlias(name, "")
	n := len(args) - 2 // the id, then the name
	e := runner.ExpectPrefix(args[:n])
	t.Cleanup(func() {
		if got := e.GotArgs(); assert.Len(t, got, len(args), "alias %s didn't run", name) {
			assert.Regexp(t, "^"+regexp.QuoteMeta(args[n])+"r[0-9a-f]{32}$", got[n])
			assert.Equal(t, name, got[n+1])
		}
	})
	return e
}

func TestHandleRunAlias(t *testing.T) {
	// Aliases stream like git push/fetch (they can wrap slow network ops):
	// NDJSON `{"line":...}` frames terminated by `{"done":true,...}`.
	runner := testutil.NewMockRunner(t)
	aliasOutput := `{"key":"aliases.sync","value":["git","fetch"]}` + "\n"
	runner.Expect(jj.ConfigListAliases()).SetOutput([]byte(aliasOutput))
	expectAlias(t, runner, "sync").SetOutput([]byte("fetching from origin\nfetched from origin\n"))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(runAliasRequest{Name: "sync"})
	req := jsonPost("/api/alias", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "application/x-ndjson", w.Header().Get("Content-Type"))

	lines := strings.Split(strings.TrimRight(w.Body.String(), "\n"), "\n")
	require.Len(t, lines, 4)
	assert.Regexp(t, `^{"run":"r[0-9a-f]{32}"}$`, lines[0], "what cancels it comes first")
	lines = lines[1:]

	var l0, l1 map[string]string
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &l0))
	require.NoError(t, json.Unmarshal([]byte(lines[1]), &l1))
	assert.Equal(t, "fetching from origin", l0["line"])
	assert.Equal(t, "fetched from origin", l1["line"])

	var done map[string]any
	require.NoError(t, json.Unmarshal([]byte(lines[2]), &done))
	assert.Equal(t, true, done["done"])
	assert.Nil(t, done["error"])
	assert.Contains(t, done["output"], "fetched from origin")
	assert.Equal(t, "abc123", done["op_id"]) // newTestServer's allowed CurrentOpId
}

func TestHandleRunAlias_RunnerError(t *testing.T) {
	// Failure mid-stream: headers already flushed, so status stays 200 and the
	// streamed text becomes the error on the terminal frame.
	runner := testutil.NewMockRunner(t)
	aliasOutput := `{"key":"aliases.sync","value":["git","fetch"]}` + "\n"
	runner.Expect(jj.ConfigListAliases()).SetOutput([]byte(aliasOutput))
	expectAlias(t, runner, "sync").
		SetOutput([]byte("Error: no remote configured\n")).
		SetError(errors.New("exit status 1"))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(runAliasRequest{Name: "sync"})
	req := jsonPost("/api/alias", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	lines := strings.Split(strings.TrimRight(w.Body.String(), "\n"), "\n")
	var done map[string]any
	require.NoError(t, json.Unmarshal([]byte(lines[len(lines)-1]), &done))
	assert.Equal(t, true, done["done"])
	assert.Equal(t, "Error: no remote configured", done["error"])
}

// A long stream's done frame repeats only the end of its output (every line
// already went out in a frame of its own), so neither the server nor a client
// holds the whole output to read it: jj's error, at the end, is kept, and so
// is an early warning, which the frame must still report.
func TestStreamMutation_DoneFrameBounded(t *testing.T) {
	var big strings.Builder
	big.WriteString("Warning: early\n")
	for i := 0; big.Len() < 3*doneOutputMax; i++ {
		fmt.Fprintf(&big, "line %d %s\n", i, strings.Repeat("x", 100))
	}
	for _, tc := range []struct {
		name, last string
		err        error
		field      string
	}{
		{"failed", "Error: boom", errors.New("exit status 1"), "error"},
		{"succeeded with a warning", "Done.", nil, "warnings"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := testutil.NewMockRunner(t)
			runner.Expect(jj.ConfigListAliases()).SetOutput([]byte(`{"key":"aliases.noisy","value":["util","exec"]}` + "\n"))
			expectAlias(t, runner, "noisy").SetOutput([]byte(big.String() + tc.last + "\n")).SetError(tc.err)
			defer runner.Verify()
			srv := newTestServer(runner)
			body, _ := json.Marshal(runAliasRequest{Name: "noisy"})
			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, jsonPost("/api/alias", body))
			require.Equal(t, http.StatusOK, w.Code)

			out := strings.TrimRight(w.Body.String(), "\n")
			frame := out[strings.LastIndexByte(out, '\n')+1:]
			assert.Less(t, len(frame), doneOutputMax+doneOutputMax/50, "of a %d-byte output", big.Len())
			var done map[string]any
			require.NoError(t, json.Unmarshal([]byte(frame), &done))
			assert.Equal(t, true, done["done"])
			text, _ := done[tc.field].(string)
			assert.True(t, strings.HasSuffix(text, "\n"+tc.last), "ends with the last line")
			assert.True(t, strings.HasPrefix(text, "Warning: early\n["), "the first warning, then what was left out: %.80q", text)
			assert.Regexp(t, `^Warning: early\n\[\d+ bytes of earlier output not repeated here\]\nline \d+ x`, text)
			assert.True(t, hasWarningLine(text))
		})
	}
}

// outputTail against the whole output it was given, over random lines: the
// done frame's text is that output, trailing newlines trimmed, while it fits;
// past that, whole lines from its end (the last line alone when it is longer
// than the bound) after a line counting the bytes before them.
func TestOutputTail(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	var wholeN, trimmed, lastAlone, warnKept int
	defer func() {
		// Each shape came up, so none of the checks below passes vacuously.
		assert.Positive(t, wholeN)
		assert.Positive(t, trimmed)
		assert.Positive(t, lastAlone)
		assert.Positive(t, warnKept)
	}()
	for range 60 {
		var o outputTail
		var all strings.Builder
		var lines []string
		for n := rng.IntN(40); len(lines) < n; {
			var line string
			switch rng.IntN(8) {
			case 0:
				line = ""
			case 1:
				line = "Warning: " + strings.Repeat("w", rng.IntN(10))
			case 2:
				line = strings.Repeat("L", rng.IntN(doneOutputMax+doneOutputMax/2))
			default:
				line = strings.Repeat("s", rng.IntN(doneOutputMax/4))
			}
			lines = append(lines, line)
			o.add(line)
			all.WriteString(line + "\n")
		}
		whole := all.String()
		got := o.String()
		if o.dropped == 0 {
			require.LessOrEqual(t, len(whole), 2*doneOutputMax)
			require.Equal(t, strings.TrimRight(whole, "\n"), got)
			wholeN++
			continue
		}
		trimmed++
		require.Equal(t, byte('\n'), whole[o.dropped-1], "kept whole lines")
		last := len(lines[len(lines)-1]) + 1
		require.True(t, len(whole)-o.dropped <= doneOutputMax || len(whole)-o.dropped == last, "within the bound, or the last line alone")
		if len(whole)-o.dropped > doneOutputMax {
			lastAlone++
		}
		kept := strings.TrimRight(whole[o.dropped:], "\n")
		head := fmt.Sprintf("[%d bytes of earlier output not repeated here]", o.dropped)
		at := 0
		for _, line := range lines {
			if strings.HasPrefix(line, "Warning:") {
				if at < o.dropped {
					head = line + "\n" + head
					warnKept++
				}
				break
			}
			at += len(line) + 1
		}
		require.Equal(t, head+"\n"+kept, got)
	}
}

func TestHandleRunAlias_InvalidName(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	aliasOutput := `{"key":"aliases.sync","value":["git","fetch"]}` + "\n"
	runner.Expect(jj.ConfigListAliases()).SetOutput([]byte(aliasOutput))
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(runAliasRequest{Name: "evil-command"})
	req := jsonPost("/api/alias", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	var resp map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Contains(t, resp["error"], "unknown alias")
}

func TestHandleRunAlias_EmptyName(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()

	srv := newTestServer(runner)
	body, _ := json.Marshal(runAliasRequest{Name: ""})
	req := jsonPost("/api/alias", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
}

// --- validateFlags equals format tests ---

func TestValidateFlags_EqualsFormat(t *testing.T) {
	assert.NoError(t, validateFlags([]string{"--bookmark=main"}, allowedGitPushFlags))

	err := validateFlags([]string{"--force=true"}, allowedGitPushFlags)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "flag not allowed: --force=true")
}

// The push whitelist and GitPush's pinning agree. Every spelling of a jj git
// push flag whose value is a revision (jj 0.40 through 0.48: --change/-c, and
// --revision with its alias --revisions and its short -r) has its value pinned
// by GitPush, whether allowedGitPushFlags admits it today or not, so admitting
// one later can't send a bare id that a tag or bookmark of that name would
// stand in for. And every flag the whitelist admits is either pinned that way
// or listed below as naming no revision, so admitting a new flag means
// deciding which; --named NAME=REVISION, which GitPush doesn't pin, is neither.
func TestAllowedGitPushFlags_RevisionsPinned(t *testing.T) {
	const id = "kxyzwvutsrqp"
	pinned := jj.PinRevision(id)
	pins := func(flag string) bool {
		return slices.Equal(jj.CommandArgs{"git", "push", flag, pinned}, jj.GitPush(flag, id)) &&
			slices.Equal(jj.CommandArgs{"git", "push", flag + "=" + pinned}, jj.GitPush(flag+"="+id))
	}
	for _, flag := range []string{"--change", "-c", "--revision", "--revisions", "-r"} {
		assert.True(t, pins(flag), "GitPush doesn't pin %s's value", flag)
	}
	namesNoRevision := map[string]bool{
		"--bookmark": true, "--all": true, "--deleted": true, "--remote": true,
		"--dry-run": true, "--tracked": true, "--option": true, "-o": true,
	}
	for flag := range allowedGitPushFlags {
		assert.True(t, namesNoRevision[flag] || pins(flag),
			"%s is admitted for git push: if its value is a revision, make GitPush pin it (gitPushRevisionFlags); otherwise list it here", flag)
	}
	assert.False(t, pins("--named"))
}

func TestGithubRepoFromURL(t *testing.T) {
	tests := []struct {
		url  string
		want string
	}{
		{"https://github.com/owner/repo.git", "owner/repo"},
		{"https://github.com/owner/repo", "owner/repo"},
		{"https://github.com/owner/repo/", "owner/repo"},
		{"git@github.com:owner/repo.git", "owner/repo"},
		{"git@github.com-personal:chronologos/lightjj.git", "chronologos/lightjj"},
		{"ssh://git@github.com/owner/repo.git", "owner/repo"},
		{"git@github.com-work:owner/repo", "owner/repo"},
		// non-GitHub / unparseable
		{"git@gitlab.com:owner/repo.git", ""},
		{"https://bitbucket.org/owner/repo", ""},
		{"", ""},
		{"github.com", ""},       // no path
		{"github.com/owner", ""}, // one component
		{"github.com/a/b/c", ""}, // too deep
		{"notgithub.com/owner/repo", ""},
		{"https://notgithub.com/owner/repo", ""},
		{"https://github.com.evil.example/owner/repo", ""},
		{"/srv/github.com/owner/repo", ""},
		{"git@github.com:owner/$(id)", ""},
		// other spellings of the same repository
		{"https://github.com:443/owner/repo.git", "owner/repo"},
		{"https://GitHub.com/Owner/repo", "Owner/repo"},
		{"https://www.github.com/owner/repo", "owner/repo"},
		{"https://github.com/owner/repo.git/", "owner/repo"},
		{"https://user:t0ken@github.com/owner/repo.git", "owner/repo"},
		{"ssh://git@ssh.github.com:443/owner/repo.git", "owner/repo"},
		{"ssh://git@github.com:22/owner/repo.git", "owner/repo"},
		{"git://github.com/owner/repo.git", "owner/repo"},
		{"ssh+git://git@github.com/owner/repo.git", "owner/repo"},
		// download mirrors: the PRs are on GitHub
		{"https://mirror.example/github.com/owner/repo.git", "owner/repo"},
		{"https://mirror.example/https://github.com/owner/repo.git", "owner/repo"},
		{"https://mirror.example/notgithub.com/owner/repo", ""},
		{"github.com:owner/repo.git", "owner/repo"},
	}
	for _, tt := range tests {
		t.Run(tt.url, func(t *testing.T) {
			assert.Equal(t, tt.want, githubRepoFromURL(tt.url))
		})
	}
}

func TestForgeRepo_GitHub(t *testing.T) {
	for remotes, want := range map[string]string{
		// upstream wins over origin (fork workflow)
		"origin https://github.com/myfork/repo.git\nupstream https://github.com/canonical/repo.git\n": "canonical/repo",
		// default remote used when no upstream
		"origin https://github.com/owner/repo.git\nmirror git@internal:/path/repo\n": "owner/repo",
		// any GitHub remote when the default isn't one; first by name
		"origin git@internal:/path\nzz https://github.com/z/z.git\ngh https://github.com/x/y.git\n": "x/y",
		"origin git@internal:/path\n": "",
		"":                            "",
	} {
		assert.Equal(t, want, newTestServer(testutil.NewMockRunner(t)).forgeRepo([]byte(remotes)).path, remotes)
	}
}

// Negative-glob refspec (^refs/heads/ci/*) breaks jj git remote list; git lists
// remotes without validating refspecs.
func TestHandleRemotes_GitFallback(t *testing.T) {
	get := func(t *testing.T, setup func(*testutil.MockRunner), repoPath string) *httptest.ResponseRecorder {
		runner := testutil.NewMockRunner(t)
		runner.Expect(jj.GitRemoteList()).SetError(fmt.Errorf("Negative glob patterns are not allowed"))
		setup(runner)
		t.Cleanup(runner.Verify)
		srv := newTestServer(runner)
		srv.RepoPath = repoPath
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/remotes", nil))
		return w
	}
	colocated := []string{"git", "-C", "/repo", "remote", "-v"}
	native := []string{"git", "--git-dir", "/repo/.jj/repo/store/git", "remote", "-v"}
	out := []byte("origin\tgit@github.com:a/b.git (fetch)\norigin\tgit@github.com:a/b.git (push)\n")
	want := `{"remotes":["origin"],"github_repo":"a/b","forge":"github","repo_url":"https://github.com/a/b","repo_urls":{"origin":"https://github.com/a/b"}}` // git's fetch+push lines deduped

	w := get(t, func(r *testutil.MockRunner) { r.Expect(colocated).SetOutput(out) }, "/repo")
	assert.JSONEq(t, want, w.Body.String())
	w = get(t, func(r *testutil.MockRunner) {
		r.Expect(colocated).SetError(fmt.Errorf("not a git repo"))
		r.Expect(native).SetOutput(out)
	}, "/repo")
	assert.JSONEq(t, want, w.Body.String())
	w = get(t, func(r *testutil.MockRunner) {
		r.Expect(colocated).SetError(fmt.Errorf("not a git repo"))
		r.Expect(native).SetError(fmt.Errorf("not a git repo"))
	}, "/repo")
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.Equal(t, http.StatusInternalServerError, get(t, func(*testutil.MockRunner) {}, "").Code) // no path → no fallback
}

// Locally the --git-dir fallback reads the store the way jj does: through a
// secondary workspace's .jj/repo pointer, then the store's git_target (which
// names the colocated .git). Joining RepoPath with .jj/repo/store/git ran git
// on a path that doesn't exist in any secondary workspace.
func TestHandleRemotes_GitFallbackFollowsRepoPointer(t *testing.T) {
	for _, tc := range []struct{ name, gitTarget, wantRel string }{
		{"non-colocated", "git", filepath.Join(".jj", "repo", "store", "git")},
		{"colocated", "../../../.git", ".git"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			primary := physicalTempDir(t)
			store := filepath.Join(primary, ".jj", "repo", "store")
			require.NoError(t, os.MkdirAll(store, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(store, "git_target"), []byte(tc.gitTarget), 0o644))
			ws := physicalTempDir(t)
			require.NoError(t, os.MkdirAll(filepath.Join(ws, ".jj"), 0o755))
			rel, err := filepath.Rel(filepath.Join(ws, ".jj"), filepath.Join(primary, ".jj", "repo"))
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(ws, ".jj", "repo"), []byte(rel), 0o644))

			runner := testutil.NewMockRunner(t)
			runner.Allow(jj.CurrentOpId()).SetOutput([]byte("abc123"))
			runner.Allow(jj.Version()).SetOutput([]byte("jj 0.40.0"))
			runner.Expect(jj.GitRemoteList()).SetError(fmt.Errorf("Negative glob patterns are not allowed"))
			runner.Expect([]string{"git", "-C", ws, "remote", "-v"}).SetError(fmt.Errorf("not a git repo"))
			runner.Expect([]string{"git", "--git-dir", filepath.Join(primary, tc.wantRel), "remote", "-v"}).
				SetOutput([]byte("origin\tgit@github.com:a/b.git (fetch)\n"))
			defer runner.Verify()
			srv := NewServer(runner, ws)
			srv.RepoPath = ws
			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/remotes", nil))
			assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
			assert.Contains(t, w.Body.String(), `"remotes":["origin"]`)
		})
	}
}

// prTestServer wires the `jj git remote list` → `gh pr list --repo X` chain
// that handlePullRequests depends on. Tests that want to exercise the gh-call
// path pass a GitHub remote URL; tests for the short-circuit pass "".
func prTestServer(t *testing.T, runner *testutil.MockRunner, remoteURL string) *Server {
	runner.Expect(jj.GitRemoteList()).SetOutput([]byte("origin " + remoteURL))
	return newTestServer(runner)
}

var ghTestRepo = forgeRepo{forgeGitHub, "github.com", "org/repo"}

func TestHandlePullRequests(t *testing.T) {
	// @me shape: the user's own two PRs.
	mineJSON := `[{"headRefName":"alice/feature-x","url":"https://github.com/org/repo/pull/123","number":123,"isDraft":false},{"headRefName":"alice/wip","url":"https://github.com/org/repo/pull/42","number":42,"isDraft":true}]`
	// recent (all-authors) shape: overlaps #123 (dedupe by number), adds a colleague's
	// same-repo PR #7, and a stranger's FORK PR whose head is "main" — dropped
	// so it can't false-badge the local `main` bookmark.
	othersJSON := `[{"headRefName":"alice/feature-x","url":"https://github.com/org/repo/pull/123","number":123,"isDraft":false},{"headRefName":"bob/refactor","url":"https://github.com/org/repo/pull/7","number":7,"isDraft":false,"isCrossRepository":false,"author":{"login":"bob"}},{"headRefName":"main","url":"https://github.com/org/repo/pull/99","number":99,"isDraft":false,"isCrossRepository":true}]`

	runner := testutil.NewMockRunner(t)
	runner.Expect(prListArgs(ghTestRepo, true)).SetOutput([]byte(mineJSON))
	runner.Expect(prListArgs(ghTestRepo, false)).SetOutput([]byte(othersJSON))
	defer runner.Verify()
	srv := prTestServer(t, runner, "git@github.com:org/repo.git")

	req := httptest.NewRequest("GET", "/api/pull-requests", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var prs []PullRequest
	require.NoError(t, json.NewDecoder(w.Body).Decode(&prs))
	require.Len(t, prs, 3)
	assert.Equal(t, PullRequest{Forge: "github", Bookmark: "alice/feature-x", URL: "https://github.com/org/repo/pull/123", Number: 123, Mine: true}, prs[0])
	assert.Equal(t, PullRequest{Forge: "github", Bookmark: "alice/wip", URL: "https://github.com/org/repo/pull/42", Number: 42, IsDraft: true, Mine: true}, prs[1])
	assert.Equal(t, PullRequest{Forge: "github", Bookmark: "bob/refactor", URL: "https://github.com/org/repo/pull/7", Number: 7, Author: "bob"}, prs[2])
}

func TestMergePRLists(t *testing.T) {
	gh := func(n int, head, url string, cross bool, login string) listedPR {
		return listedPR{PullRequest{Forge: "github", Number: n, Bookmark: head, URL: url, Author: login}, cross}
	}
	const u = "https://github.com/o/r/pull/"
	t.Run("both nil → empty slice, not nil (JSON [])", func(t *testing.T) {
		got := mergePRLists(ghTestRepo.urlPrefix(), nil, nil)
		require.NotNil(t, got)
		assert.Empty(t, got)
	})
	t.Run("mine first, dedupe by number, others' cross-repo dropped, own cross-repo kept", func(t *testing.T) {
		mine := []listedPR{gh(1, "me/a", u+"1", true, "me")} // own fork PR — kept
		others := []listedPR{
			gh(1, "me/a", u+"1", true, "me"),      // dup
			gh(2, "bob/b", u+"2", false, "bob"),   // kept, mine=false
			gh(3, "main", u+"3", true, "mallory"), // stranger's fork PR — dropped
		}
		got := mergePRLists(ghTestRepo.urlPrefix(), mine, others)
		require.Len(t, got, 2)
		assert.Equal(t, PullRequest{Forge: "github", Bookmark: "me/a", URL: u + "1", Number: 1, Mine: true, Author: "me"}, got[0])
		assert.Equal(t, PullRequest{Forge: "github", Bookmark: "bob/b", URL: u + "2", Number: 2, Author: "bob"}, got[1])
	})
	t.Run("non-GitHub URL dropped at the trust boundary", func(t *testing.T) {
		got := mergePRLists(ghTestRepo.urlPrefix(),
			[]listedPR{gh(1, "me/a", "javascript:alert(1)", false, "me")},
			[]listedPR{gh(2, "bob/b", "http://evil.example/2", false, "bob")},
		)
		assert.Empty(t, got)
	})
}

func TestPRListArgs(t *testing.T) {
	mine := prListArgs(forgeRepo{forgeGitHub, "github.com", "o/r"}, true)
	assert.Contains(t, strings.Join(mine, " "), "--author @me")
	others := prListArgs(forgeRepo{forgeGitHub, "github.com", "o/r"}, false)
	assert.NotContains(t, others, "--author")
	for _, a := range [][]string{mine, others} {
		assert.Equal(t, []string{"gh", "pr", "list", "--repo", "o/r"}, a[:5])
		assert.Contains(t, strings.Join(a, " "), "isCrossRepository")
	}
}

// The all-authors leg is a bonus: it failing (rate limit, flaky network)
// degrades to own PRs only.
func TestHandlePullRequests_OthersLegFails(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(prListArgs(ghTestRepo, true)).SetOutput([]byte(`[{"headRefName":"alice/x","url":"https://github.com/org/repo/pull/1","number":1,"isDraft":false}]`))
	runner.Expect(prListArgs(ghTestRepo, false)).SetError(fmt.Errorf("HTTP 502"))
	defer runner.Verify()
	srv := prTestServer(t, runner, "git@github.com:org/repo.git")

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/pull-requests", nil))
	var prs []PullRequest
	require.NoError(t, json.NewDecoder(w.Body).Decode(&prs))
	require.Len(t, prs, 1)
	assert.True(t, prs[0].Mine)
}

// The user's own listing failing, before any has worked, is an error and not an
// empty list, which would say that no pull request is open.
func TestHandlePullRequests_ListingFails(t *testing.T) {
	one := []byte(`[{"headRefName":"alice/x","url":"https://github.com/org/repo/pull/1","number":1,"isDraft":false}]`)
	for name, fail := range map[string]func(*testutil.ExpectedCommand){
		"gh error": func(e *testutil.ExpectedCommand) { e.SetError(fmt.Errorf("HTTP 502")) },
		"not JSON": func(e *testutil.ExpectedCommand) { e.SetOutput([]byte("<html>proxy login</html>")) },
	} {
		t.Run(name, func(t *testing.T) {
			runner := testutil.NewMockRunner(t)
			fail(runner.Expect(prListArgs(ghTestRepo, true)))
			runner.Expect(prListArgs(ghTestRepo, false)).SetOutput(one)
			defer runner.Verify()
			srv := prTestServer(t, runner, "git@github.com:org/repo.git")

			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/pull-requests", nil))
			assert.Equal(t, http.StatusBadGateway, w.Code)
			assert.Contains(t, w.Body.String(), "org/repo")
			assert.Contains(t, w.Body.String(), `"code":"no_pr_list"`)
		})
	}
}

func TestHandlePullRequests_UnknownForge(t *testing.T) {
	// Bitbucket/etc → silent empty response, no CLI call attempted.
	runner := testutil.NewMockRunner(t)
	defer runner.Verify() // Verify catches unexpected gh call
	srv := prTestServer(t, runner, "git@bitbucket.org:org/repo.git")

	req := httptest.NewRequest("GET", "/api/pull-requests", nil)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	var prs []PullRequest
	require.NoError(t, json.NewDecoder(w.Body).Decode(&prs))
	assert.Empty(t, prs)
}

// Both `jj git remote list` AND the git fallback are unavailable (RepoPath=""
// skips the fallback): an error, as for /api/remotes, so the page keeps its badges.
func TestHandlePullRequests_RemoteListFails(t *testing.T) {
	runnerErrorTest(t, "GET", "/api/pull-requests", jj.GitRemoteList(), "not a jj repo", nil)
}

// --- Runner error tests for read handlers ---

// runnerErrorTest is a helper that creates a server, expects a command to fail,
// and asserts a 500 response with the error message.
func runnerErrorTest(t *testing.T, method, url string, expectArgs []string, errMsg string, body []byte) {
	t.Helper()
	runner := testutil.NewMockRunner(t)
	runner.Expect(expectArgs).SetError(errors.New(errMsg))
	defer runner.Verify()

	srv := newTestServer(runner)
	var req *http.Request
	if method == "POST" {
		req = jsonPost(url, body)
	} else {
		req = httptest.NewRequest(method, url, nil)
	}
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusInternalServerError, w.Code)
	var resp map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, errMsg, resp["error"])
}

func TestHandleBookmarks_RunnerError(t *testing.T) {
	runnerErrorTest(t, "GET", "/api/bookmarks", jj.BookmarkListAll(), "bookmark list failed", nil)
}

func TestHandleDiff_RunnerError(t *testing.T) {
	args := jj.Diff("abc", "", "never", "--tool", ":git")
	runnerErrorTest(t, "GET", "/api/diff?revision=abc", args, "diff failed", nil)
}

func TestHandleGetDescription_RunnerError(t *testing.T) {
	runnerErrorTest(t, "GET", "/api/description?revision=abc", jj.GetDescription("abc"), "description failed", nil)
}

func TestHandleRemotes_RunnerError(t *testing.T) {
	runnerErrorTest(t, "GET", "/api/remotes", jj.GitRemoteList(), "remote list failed", nil)
}

func TestHandleOpLog_RunnerError(t *testing.T) {
	runnerErrorTest(t, "GET", "/api/oplog", jj.OpLog(50), "oplog failed", nil)
}

func TestHandleEvolog_RunnerError(t *testing.T) {
	runnerErrorTest(t, "GET", "/api/evolog?revision=abc", jj.Evolog("abc"), "evolog failed", nil)
}

func TestHandleBookmarkSet_RunnerError(t *testing.T) {
	body, _ := json.Marshal(bookmarkRevisionRequest{Revision: "kxyzwvutsrqp", Name: "main"}) // a change id: no hidden check
	runnerErrorTest(t, "POST", "/api/bookmark/set", jj.BookmarkSet("kxyzwvutsrqp", "main"), "set failed", body)
}

func TestHandleBookmarkDelete_RunnerError(t *testing.T) {
	body, _ := json.Marshal(bookmarkNameRequest{Name: "main"})
	runnerErrorTest(t, "POST", "/api/bookmark/delete", jj.BookmarkDelete("main"), "delete failed", body)
}

func TestHandleBookmarkMove_RunnerError(t *testing.T) {
	body, _ := json.Marshal(bookmarkRevisionRequest{Revision: "kxyzwvutsrqp", Name: "main"})
	runnerErrorTest(t, "POST", "/api/bookmark/move", jj.BookmarkMove("kxyzwvutsrqp", "main", "--allow-backwards"), "move failed", body)
}

func TestHandleBookmarkAdvance_RunnerError(t *testing.T) {
	body, _ := json.Marshal(bookmarkRevisionRequest{Revision: "kxyzwvutsrqp", Name: "main"})
	runnerErrorTest(t, "POST", "/api/bookmark/advance", jj.BookmarkAdvance("kxyzwvutsrqp", "main"), "advance failed", body)
}

func TestHandleBookmarkForget_RunnerError(t *testing.T) {
	body, _ := json.Marshal(bookmarkNameRequest{Name: "main"})
	runnerErrorTest(t, "POST", "/api/bookmark/forget", jj.BookmarkForget("main", false), "forget failed", body)
}

func TestHandleBookmarkTrack_RunnerError(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.RemoteBookmarkTargets("main", "origin", true)).SetOutput(nil)
	runner.Expect(jj.BookmarkTrack("main", "origin")).SetError(errors.New("track failed"))
	defer runner.Verify()
	srv := newTestServer(runner)
	body, _ := json.Marshal(bookmarkRemoteRequest{Name: "main", Remote: "origin"})
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/bookmark/track", body))
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.Contains(t, w.Body.String(), "track failed")
}

func TestHandleBookmarkUntrack_RunnerError(t *testing.T) {
	body, _ := json.Marshal(bookmarkRemoteRequest{Name: "main", Remote: "origin"})
	runnerErrorTest(t, "POST", "/api/bookmark/untrack", jj.BookmarkUntrack("main", "origin"), "untrack failed", body)
}

// --- Bookmark track/untrack validation edge cases ---

func TestHandleBookmarkUntrack_NoRemote(t *testing.T) {
	srv := newTestServer(testutil.NewMockRunner(t))
	body, _ := json.Marshal(bookmarkRemoteRequest{Name: "feature"})
	req := jsonPost("/api/bookmark/untrack", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), "name and remote are required")
}

func TestHandleBookmarkUntrack_NoName(t *testing.T) {
	srv := newTestServer(testutil.NewMockRunner(t))
	body, _ := json.Marshal(bookmarkRemoteRequest{Remote: "origin"})
	req := jsonPost("/api/bookmark/untrack", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), "name and remote are required")
}

// --- decodeBody edge case: body exceeding 1MB limit ---

func TestDecodeBody_ExceedsMaxSize(t *testing.T) {
	srv := newTestServer(testutil.NewMockRunner(t))
	// Create a JSON body larger than 1MB
	bigString := strings.Repeat("x", 1<<20+100)
	body := fmt.Appendf(nil, `{"revision":"%s"}`, bigString)
	req := jsonPost("/api/new", body)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
}

// --- Content-Type validation ---

func TestDecodeBody_MissingContentType(t *testing.T) {
	srv := newTestServer(testutil.NewMockRunner(t))
	body := []byte(`{"revisions":["abc"]}`)
	req := httptest.NewRequest("POST", "/api/new", bytes.NewReader(body))
	// Intentionally no Content-Type header
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), "Content-Type must be application/json")
}

func TestDecodeBody_WrongContentType(t *testing.T) {
	srv := newTestServer(testutil.NewMockRunner(t))
	body := []byte(`{"revisions":["abc"]}`)
	req := httptest.NewRequest("POST", "/api/new", bytes.NewReader(body))
	req.Header.Set("Content-Type", "text/plain")
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), "Content-Type must be application/json")
}

// --- DiffRange runner error test ---

func TestHandleDiffRange_RunnerError(t *testing.T) {
	runnerErrorTest(t, "GET", "/api/diff-range?from=abc&to=def", jj.DiffRange("abc", "def", nil), "diff-range failed", nil)
}

// --- HTTP method enforcement ---

func TestMethodNotAllowed(t *testing.T) {
	// Go 1.22 method-prefixed route patterns ("GET /api/log", "POST /api/new")
	// automatically return 405 for mismatched methods. This test locks in that
	// behaviour — removing the method prefix from a route would silently let
	// POST hit a read handler (or GET hit a mutation), which we want caught.
	srv := newTestServer(testutil.NewMockRunner(t))
	cases := []struct {
		method, path string
	}{
		{"POST", "/api/log"},       // read endpoint
		{"GET", "/api/new"},        // mutation endpoint
		{"DELETE", "/api/abandon"}, // wrong method entirely
		{"GET", "/api/bookmark/set"},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, req)
		assert.Equal(t, http.StatusMethodNotAllowed, w.Code, "%s %s", tc.method, tc.path)
		assert.NotEmpty(t, w.Header().Get("Allow"), "%s %s should set Allow header", tc.method, tc.path)
	}
}

// replyRunner answers Run calls from a script, in order, and records them. (MockRunner
// matches a repeated command to its first expectation, so it can't count.)
type replyRunner struct {
	*testutil.MockRunner
	replies []runReply
	ran     [][]string
}

type runReply struct {
	out string
	err error
}

func (r *replyRunner) Run(_ context.Context, args []string) ([]byte, error) {
	r.ran = append(r.ran, args)
	if len(r.replies) < len(r.ran) {
		return nil, errors.New("off script")
	}
	reply := r.replies[len(r.ran)-1]
	return []byte(reply.out), reply.err
}

// Every jj command is a network round trip over SSH.
func TestHandleFileWrite_RoundTrips(t *testing.T) {
	ident := func(commit string) runReply {
		return runReply{out: `{"commit_id":"` + commit + `","change_id":"z1","hidden":false}`}
	}
	post := func(t *testing.T, r *replyRunner) map[string]string {
		r.WriteDir = t.TempDir()
		body, _ := json.Marshal(fileWriteRequest{Path: "f.txt", Content: "mine", ExpectChangeId: "z1", BaseCommitId: "c1"})
		w := httptest.NewRecorder()
		NewServer(r, "").Mux.ServeHTTP(w, jsonPost("/api/file-write", body))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal(t, [][]string{jj.SnapshotIdentity("@"), jj.SnapshotIdentity("@"), jj.CurrentOpId()}, r.ran)
		var resp map[string]string
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		return resp
	}
	op := runReply{out: "op2"}

	t.Run("nothing happened since: no content comparison", func(t *testing.T) {
		r := &replyRunner{MockRunner: testutil.NewMockRunner(t), replies: []runReply{ident("c1"), ident("c2"), op}}
		assert.Equal(t, "c2", post(t, r)["commit_id"]) // MockRunner fails on any ReadBytes
	})
	t.Run("another file changed: compares, then writes", func(t *testing.T) {
		r := &replyRunner{MockRunner: testutil.NewMockRunner(t), replies: []runReply{ident("c9"), ident("c10"), op}}
		r.Expect(jj.FileShow("@", "f.txt", false)).SetOutput([]byte("same"))
		r.Expect(jj.FileShow("c1", "f.txt", false)).SetOutput([]byte("same"))
		defer r.Verify()
		assert.Equal(t, "c10", post(t, r)["commit_id"])
	})
	t.Run("the file already holds what is sent (a save sent again): writes", func(t *testing.T) {
		r := &replyRunner{MockRunner: testutil.NewMockRunner(t), replies: []runReply{ident("c9"), ident("c9"), op}}
		r.Expect(jj.FileShow("@", "f.txt", false)).SetOutput([]byte("mine"))
		r.Expect(jj.FileShow("c1", "f.txt", false)).SetOutput([]byte("old"))
		defer r.Verify()
		assert.Equal(t, "c9", post(t, r)["commit_id"])
	})
	t.Run("snapshot failed after the write: no base to hand out", func(t *testing.T) {
		r := &replyRunner{MockRunner: testutil.NewMockRunner(t), replies: []runReply{ident("c1"), {err: errors.New("locked")}, op}}
		assert.NotContains(t, post(t, r), "commit_id")
	})
}

// expect_commit_id: @ must be the commit the client named, or a later version
// of it — a divergent change's copies share the change id.
func TestHandleFileWrite_ExpectCommitId(t *testing.T) {
	ident := func(commit string) runReply {
		return runReply{out: `{"commit_id":"` + commit + `","change_id":"z1","hidden":false}`}
	}
	// @'s evolog: @ itself, then the versions it replaced (hidden, same change).
	lineage := func(commits ...string) runReply {
		out := ""
		for i, c := range commits {
			out += fmt.Sprintf(`{"commit_id":%q,"change_id":"z1","hidden":%t}`, c, i > 0) + "\n"
		}
		return runReply{out: out}
	}
	// The change's visible commits: @, and any other copy.
	copies := func(commits ...string) runReply {
		out := ""
		for _, c := range commits {
			out += fmt.Sprintf(`{"commit_id":%q,"change_id":"z1","hidden":false}`, c) + "\n"
		}
		return runReply{out: out}
	}
	post := func(t *testing.T, r *replyRunner) *httptest.ResponseRecorder {
		r.WriteDir = t.TempDir()
		body, _ := json.Marshal(fileWriteRequest{Path: "f.txt", Content: "mine", ExpectChangeId: "z1", ExpectCommitId: "c2", BaseCommitId: "c2"})
		w := httptest.NewRecorder()
		NewServer(r, "").Mux.ServeHTTP(w, jsonPost("/api/file-write", body))
		return w
	}
	op := runReply{out: "op2"}

	t.Run("@ is that commit: no evolog read", func(t *testing.T) {
		r := &replyRunner{MockRunner: testutil.NewMockRunner(t), replies: []runReply{ident("c2"), ident("c3"), op}}
		require.Equal(t, http.StatusOK, post(t, r).Code)
		assert.Equal(t, [][]string{jj.SnapshotIdentity("@"), jj.SnapshotIdentity("@"), jj.CurrentOpId()}, r.ran)
	})
	t.Run("@ was made from it (a snapshot): writes", func(t *testing.T) {
		r := &replyRunner{MockRunner: testutil.NewMockRunner(t), replies: []runReply{ident("c2s"), lineage("c2s", "c2", "c0"), copies("c2s"), ident("c3"), op}}
		r.Expect(jj.FileShow("@", "f.txt", false)).SetOutput([]byte("same"))
		r.Expect(jj.FileShow("c2", "f.txt", false)).SetOutput([]byte("same"))
		defer r.Verify()
		require.Equal(t, http.StatusOK, post(t, r).Code)
		assert.Equal(t, jj.Lineage("c2s"), r.ran[1])
		assert.Equal(t, jj.Identity(jj.ChangeCopiesRevset("z1")), r.ran[2])
	})
	t.Run("@ was made from it, and so was another copy still visible: refused", func(t *testing.T) {
		r := &replyRunner{MockRunner: testutil.NewMockRunner(t), replies: []runReply{ident("c2s"), lineage("c2s", "c2", "c0"), copies("b1", "c2s"), lineage("b1", "c2", "c0"), op}}
		w := post(t, r)
		assert.Equal(t, http.StatusConflict, w.Code)
		assert.Contains(t, w.Body.String(), codeWCMoved)
		assert.Equal(t, jj.Lineage("b1"), r.ran[3])
		assert.NoFileExists(t, filepath.Join(r.WriteDir, "f.txt"))
	})
	t.Run("another copy made from an earlier version only: writes", func(t *testing.T) {
		r := &replyRunner{MockRunner: testutil.NewMockRunner(t), replies: []runReply{ident("c2s"), lineage("c2s", "c2", "c0"), copies("b1", "c2s"), lineage("b1", "c0"), ident("c3"), op}}
		r.Expect(jj.FileShow("@", "f.txt", false)).SetOutput([]byte("same"))
		r.Expect(jj.FileShow("c2", "f.txt", false)).SetOutput([]byte("same"))
		defer r.Verify()
		require.Equal(t, http.StatusOK, post(t, r).Code)
	})
	t.Run("another copy's evolog can't be read: refused", func(t *testing.T) {
		r := &replyRunner{MockRunner: testutil.NewMockRunner(t), replies: []runReply{ident("c2s"), lineage("c2s", "c2", "c0"), copies("b1", "c2s"), {err: errors.New("boom")}, op}}
		w := post(t, r)
		assert.Equal(t, http.StatusConflict, w.Code)
		assert.Contains(t, w.Body.String(), codeWCMoved)
		assert.NoFileExists(t, filepath.Join(r.WriteDir, "f.txt"))
	})
	t.Run("the change's copies can't be listed: refused", func(t *testing.T) {
		r := &replyRunner{MockRunner: testutil.NewMockRunner(t), replies: []runReply{ident("c2s"), lineage("c2s", "c2", "c0"), {err: errors.New("boom")}, op}}
		assert.Equal(t, http.StatusConflict, post(t, r).Code)
	})
	t.Run("@ is the other copy, its file the same bytes: refused", func(t *testing.T) {
		r := &replyRunner{MockRunner: testutil.NewMockRunner(t), replies: []runReply{ident("c1"), lineage("c1", "c0"), op}}
		w := post(t, r)
		assert.Equal(t, http.StatusConflict, w.Code)
		assert.JSONEq(t, `{"error":"the working copy is no longer at c2","code":"wc_moved"}`, w.Body.String())
		assert.NoFileExists(t, filepath.Join(r.WriteDir, "f.txt"))
	})
	// `jj edit` of a rewritten commit makes it visible again, divergent with
	// what it became: an earlier version still visible is another copy.
	t.Run("@ was made from it, but it is still visible (another copy): refused", func(t *testing.T) {
		r := &replyRunner{MockRunner: testutil.NewMockRunner(t), replies: []runReply{ident("c3"), {out: `{"commit_id":"c3","change_id":"z1","hidden":false}` + "\n" + `{"commit_id":"c2","change_id":"z1","hidden":false}` + "\n"}, op}}
		assert.Equal(t, http.StatusConflict, post(t, r).Code)
	})
	// `jj split` of @ leaves @ on a new change whose evolog lists the copy.
	t.Run("@ was made from it as another change (a split): refused", func(t *testing.T) {
		r := &replyRunner{MockRunner: testutil.NewMockRunner(t), replies: []runReply{ident("c3"), {out: `{"commit_id":"c3","change_id":"z1","hidden":false}` + "\n" + `{"commit_id":"c2","change_id":"y9","hidden":true}` + "\n"}, op}}
		assert.Equal(t, http.StatusConflict, post(t, r).Code)
	})
	t.Run("the evolog can't be read: refused", func(t *testing.T) {
		r := &replyRunner{MockRunner: testutil.NewMockRunner(t), replies: []runReply{ident("c1"), {err: errors.New("boom")}, op}}
		assert.Equal(t, http.StatusConflict, post(t, r).Code)
	})
	t.Run("revset syntax is not an id", func(t *testing.T) {
		body, _ := json.Marshal(fileWriteRequest{Path: "f.txt", Content: "mine", ExpectCommitId: "all()"})
		w := httptest.NewRecorder()
		NewServer(testutil.NewMockRunner(t), "").Mux.ServeHTTP(w, jsonPost("/api/file-write", body))
		assert.Equal(t, http.StatusBadRequest, w.Code)
	})
}

// TestHandleFileWrite covers handler-layer concerns: lexical validation +
// delegation to Runner.WriteFile. Where a write really lands is a runner-layer
// concern — tested in internal/runner/local_test.go (TestLocalRunner_WriteFile_*)
// and, for SSH mode, ssh_write_test.go (TestSSHRunner_WriteFile_*).
func TestHandleFileWrite(t *testing.T) {
	// newFileWriteSrv returns a server whose MockRunner writes to dir.
	// The handler no longer uses s.RepoDir for writes; it delegates to
	// Runner.WriteFile, so MockRunner needs to know the target dir.
	newFileWriteSrv := func(t *testing.T, dir string) *Server {
		runner := testutil.NewMockRunner(t)
		runner.WriteDir = dir
		// Snapshot fires after successful write so the X-JJ-Op-Id header is fresh.
		runner.Allow(jj.SnapshotIdentity("@")).SetOutput([]byte(`{"commit_id":"c1","change_id":"z1","hidden":false}`))
		runner.Allow(jj.CurrentOpId()).SetOutput([]byte("abc123"))
		return NewServer(runner, dir)
	}

	t.Run("success", func(t *testing.T) {
		dir := t.TempDir()
		srv := newFileWriteSrv(t, dir)

		body, _ := json.Marshal(fileWriteRequest{Path: "hello.txt", Content: "hello world"})
		req := jsonPost("/api/file-write", body)
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
		data, err := os.ReadFile(filepath.Join(dir, "hello.txt"))
		require.NoError(t, err)
		assert.Equal(t, "hello world", string(data))
	})

	t.Run("large body accepted", func(t *testing.T) {
		// decodeBody caps at 1MB; handleFileWrite carries full file content
		// (merge editor, inline editor) — conflicted lock files easily exceed
		// that. Uses decodeBodyLimit with fileContentBodyLimit (64MB).
		dir := t.TempDir()
		srv := newFileWriteSrv(t, dir)

		content := strings.Repeat("x", 2<<20) // 2MB — past decodeBody's default
		body, _ := json.Marshal(fileWriteRequest{Path: "big.lock", Content: content})
		req := jsonPost("/api/file-write", body)
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
		stat, err := os.Stat(filepath.Join(dir, "big.lock"))
		require.NoError(t, err)
		assert.Equal(t, int64(2<<20), stat.Size())
	})

	t.Run("subdirectory", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "src"), 0755))
		srv := newFileWriteSrv(t, dir)

		body, _ := json.Marshal(fileWriteRequest{Path: "src/main.go", Content: "package main"})
		req := jsonPost("/api/file-write", body)
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
		data, err := os.ReadFile(filepath.Join(dir, "src", "main.go"))
		require.NoError(t, err)
		assert.Equal(t, "package main", string(data))
	})

	t.Run("missing path", func(t *testing.T) {
		srv := newFileWriteSrv(t, "/tmp")

		body, _ := json.Marshal(fileWriteRequest{Content: "data"})
		req := jsonPost("/api/file-write", body)
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, req)

		assert.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("path traversal", func(t *testing.T) {
		srv := newFileWriteSrv(t, t.TempDir())

		for _, p := range []string{"../etc/passwd", "foo/../../etc/passwd", "/etc/passwd", "..", "foo/../.."} {
			body, _ := json.Marshal(fileWriteRequest{Path: p, Content: "pwned"})
			req := jsonPost("/api/file-write", body)
			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, req)
			assert.Equal(t, http.StatusBadRequest, w.Code, "path %q should be rejected", p)
		}
	})

	t.Run("names that begin with two dots", func(t *testing.T) {
		// Only a whole ".." component leaves the repository.
		dir := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "..data"), 0o755))
		srv := newFileWriteSrv(t, dir)

		for _, p := range []string{"..data/x", "..x"} {
			body, _ := json.Marshal(fileWriteRequest{Path: p, Content: p})
			req := jsonPost("/api/file-write", body)
			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, req)
			assert.Equal(t, http.StatusOK, w.Code, "path %q should be accepted: %s", p, w.Body.String())
			data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(p)))
			require.NoError(t, err, p)
			assert.Equal(t, p, string(data))
		}
	})

	t.Run("internal paths", func(t *testing.T) {
		srv := newFileWriteSrv(t, t.TempDir())

		for _, p := range []string{".jj/repo/store", ".git/config", ".git/hooks/pre-commit"} {
			body, _ := json.Marshal(fileWriteRequest{Path: p, Content: "bad"})
			req := jsonPost("/api/file-write", body)
			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, req)
			assert.Equal(t, http.StatusBadRequest, w.Code, "path %q should be rejected", p)
		}
	})

	t.Run("allows jj-prefixed non-internal files", func(t *testing.T) {
		srv := newFileWriteSrv(t, t.TempDir())

		body, _ := json.Marshal(fileWriteRequest{Path: ".jjignore", Content: "*.tmp"})
		req := jsonPost("/api/file-write", body)
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, req)
		assert.Equal(t, http.StatusOK, w.Code)
	})

	t.Run("null byte in path", func(t *testing.T) {
		srv := newFileWriteSrv(t, t.TempDir())

		body, _ := json.Marshal(fileWriteRequest{Path: "foo\x00bar", Content: "bad"})
		req := jsonPost("/api/file-write", body)
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, req)
		assert.Equal(t, http.StatusBadRequest, w.Code)
	})

	// SSH mode (RepoDir == "") now works — handler delegates to
	// Runner.WriteFile, which SSHRunner implements by piping stdin to `cat`
	// with stdout pointed at the path. Regression pin for the "file writing
	// is not supported" error.
	t.Run("ssh mode succeeds (no RepoDir guard)", func(t *testing.T) {
		srv := newFileWriteSrv(t, "") // empty RepoDir = SSH mode

		body, _ := json.Marshal(fileWriteRequest{Path: "file.txt", Content: "data"})
		req := jsonPost("/api/file-write", body)
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
	})

	// Symlink-escape tests live with the runners (local_test.go,
	// ssh_write_test.go) — the check is a runner concern, not a handler
	// concern.
}

// assertOutputEnvelope asserts a success body is the standard MutationResult
// shape: an "output" field present, and neither of the legacy {ok:true} /
// {status:"ok"} keys. Locks the envelope unification.
func assertOutputEnvelope(t *testing.T, body []byte) {
	t.Helper()
	var resp map[string]any
	require.NoError(t, json.Unmarshal(body, &resp))
	_, hasOutput := resp["output"]
	assert.True(t, hasOutput, "response must carry MutationResult's output field, got: %s", body)
	assert.NotContains(t, resp, "ok", "legacy ok field must not be present")
	assert.NotContains(t, resp, "status", "legacy status field must not be present")
}

// TestUnifiedSuccessEnvelope — the endpoints that historically used ad-hoc
// success shapes ({ok:true} for file-write/navigate, {status:"ok"} for
// unlock-repo) now return the standard MutationResult envelope.
func TestUnifiedSuccessEnvelope(t *testing.T) {
	t.Run("file-write", func(t *testing.T) {
		dir := t.TempDir()
		runner := testutil.NewMockRunner(t)
		runner.WriteDir = dir
		runner.Allow(jj.SnapshotIdentity("@")).SetOutput([]byte(`{"commit_id":"c1","change_id":"z1","hidden":false}`))
		runner.Allow(jj.CurrentOpId()).SetOutput([]byte("abc123"))
		srv := NewServer(runner, dir)

		body, _ := json.Marshal(fileWriteRequest{Path: "a.txt", Content: "x"})
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, jsonPost("/api/file-write", body))
		require.Equal(t, http.StatusOK, w.Code)
		assertOutputEnvelope(t, w.Body.Bytes())
	})

	t.Run("unlock-repo", func(t *testing.T) {
		runner := testutil.NewMockRunner(t)
		runner.Expect(unlockArgv).SetOutput([]byte(""))
		defer runner.Verify()
		srv := newTestServer(runner)

		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, jsonPost("/api/unlock-repo", []byte("{}")))
		require.Equal(t, http.StatusOK, w.Code)
		assertOutputEnvelope(t, w.Body.Bytes())
	})

	t.Run("navigate", func(t *testing.T) {
		runner := testutil.NewMockRunner(t)
		defer runner.Verify()
		srv := newTestServer(runner)
		srv.Watcher = newWatcher(srv)
		_, unsub := srv.Watcher.subscribe() // a viewing browser — else 409
		defer unsub()

		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, jsonPost("/api/navigate", []byte(`{"change_id":"abc"}`)))
		require.Equal(t, http.StatusOK, w.Code)
		assertOutputEnvelope(t, w.Body.Bytes())
	})
}

func TestHandleOpUndo(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.OpRevert("abc123def456")).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/op/undo", []byte(`{"id":"abc123def456"}`)))
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleOpUndo_InvalidId(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := newTestServer(runner)

	for _, id := range []string{"", "short", "ABC123DEF456", "abc; rm -rf /", "abc123../xyz"} {
		body, _ := json.Marshal(map[string]string{"id": id})
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, jsonPost("/api/op/undo", body))
		assert.Equal(t, http.StatusBadRequest, w.Code, "id=%q", id)
	}
}

func TestHandleOpRestore(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.OpRestore("abc123def456")).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/op/restore", []byte(`{"id":"abc123def456"}`)))
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHandleOpRestore_InvalidId(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := newTestServer(runner)

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/op/restore", []byte(`{"id":""}`)))
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestHandleRestoreFrom(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	expectVisible(runner, "def")
	runner.Expect(jj.RestoreFromTo("abc", "def")).SetOutput([]byte(""))
	defer runner.Verify()

	srv := newTestServer(runner)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/restore-from", []byte(`{"from":"abc","to":"def"}`)))
	assert.Equal(t, http.StatusOK, w.Code)
}

// own_changes (the evolog's restore): the version's own changes on the parents
// the target has now. The same parents: its whole tree; other parents: the
// paths either version changed, when the parents agree on each; refused where
// that would take a merge.
func TestHandleRestoreFrom_OwnChanges(t *testing.T) {
	const old, cur = "0123456789ab", "abcdefabcdef"
	// The restore names the commit the plan read (a rewrite since fails it).
	into := jj.RevisionAt("zzz", cur)
	parents := func(commit string, ps ...string) []byte {
		b, _ := json.Marshal(jj.ParentsRow{CommitId: commit, Parents: ps})
		return append(b, '\n')
	}
	paths := func(ps ...string) []byte {
		var b []byte
		for _, p := range ps {
			src, tgt, _ := strings.Cut(p, "->")
			if tgt == "" {
				tgt = src
			}
			row, _ := json.Marshal(map[string]string{"source": src, "target": tgt})
			b = append(append(b, row...), '\n')
		}
		return b
	}
	post := func(srv *Server, expect string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := jsonPost("/api/restore-from", []byte(`{"from":"`+old+`","to":"zzz","own_changes":true}`))
		if expect != "" {
			r.Header.Set(expectHeader, expect)
		}
		srv.Mux.ServeHTTP(w, r)
		return w
	}
	code := func(w *httptest.ResponseRecorder) string {
		var m map[string]string
		_ = json.Unmarshal(w.Body.Bytes(), &m)
		return m["code"]
	}
	// No expect header: the hidden check and a snapshot, then the parents.
	setup := func(t *testing.T, fromParents, toParents []string) *testutil.MockRunner {
		runner := testutil.NewMockRunner(t)
		expectVisible(runner, "zzz")
		runner.Expect(jj.DebugSnapshot()).SetOutput(nil)
		runner.Expect(jj.Parents(old)).SetOutput(parents(old, fromParents...))
		runner.Expect(jj.Parents("zzz")).SetOutput(parents(cur, toParents...))
		return runner
	}
	diffs := func(runner *testutil.MockRunner, fromChanged, toChanged, between []string, parentDiffs ...[]byte) {
		runner.Expect(jj.ChangedPaths(old)).SetOutput(paths(fromChanged...))
		runner.Expect(jj.ChangedPaths("zzz")).SetOutput(paths(toChanged...))
		runner.Expect(jj.DiffPaths(old, "zzz")).SetOutput(paths(between...))
		for i, d := range parentDiffs {
			runner.Expect(jj.DiffPaths(fmt.Sprintf("p%d", i+1), fmt.Sprintf("q%d", i+1))).SetOutput(d)
		}
	}

	t.Run("same parents: the whole tree", func(t *testing.T) {
		runner := setup(t, []string{"p1"}, []string{"p1"})
		runner.Expect(jj.RestoreFromTo(old, into)).SetOutput(nil)
		defer runner.Verify()
		assert.Equal(t, http.StatusOK, post(newTestServer(runner), "").Code)
	})
	t.Run("rebased: the paths either version changed, where the two differ", func(t *testing.T) {
		runner := setup(t, []string{"p1"}, []string{"q1"})
		// The parents changed a and renamed r; the version changed f and
		// deleted d, the current one changed f and renamed g; d is gone from
		// both, so naming it would only make jj warn.
		diffs(runner, []string{"f", "d"}, []string{"f", "g->g2"}, []string{"a", "f", "g->g2", "r->r2"}, paths("a", "r->r2"))
		runner.Expect(jj.RestorePathsFromTo(old, into, []string{"f", "g", "g2"})).SetOutput(nil)
		defer runner.Verify()
		w := post(newTestServer(runner), "")
		assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
	})
	t.Run("parent only reworded: nothing to leave out", func(t *testing.T) {
		runner := setup(t, []string{"p1"}, []string{"q1"})
		diffs(runner, []string{"f"}, []string{"f", "h"}, []string{"f", "h"}, nil)
		runner.Expect(jj.RestorePathsFromTo(old, into, []string{"f", "h"})).SetOutput(nil)
		defer runner.Verify()
		assert.Equal(t, http.StatusOK, post(newTestServer(runner), "").Code)
	})
	t.Run("nothing differs: restores none()", func(t *testing.T) {
		runner := setup(t, []string{"p1"}, []string{"q1"})
		diffs(runner, nil, nil, []string{"a"}, paths("a"))
		runner.Expect(jj.RestorePathsFromTo(old, into, nil)).SetOutput(nil)
		defer runner.Verify()
		assert.Equal(t, http.StatusOK, post(newTestServer(runner), "").Code)
	})
	bases := func(ids ...string) []byte {
		var b []byte
		for _, id := range ids {
			b = append(b, []byte(`"`+id+`"`+"\n")...)
		}
		return b
	}
	// Each parent's own diff to each version, for its copy sources.
	ownDiffs := func(runner *testutil.MockRunner, from, to map[string][]byte) {
		for p, out := range from {
			runner.Expect(jj.DiffPaths(p, old)).SetOutput(out)
		}
		for p, out := range to {
			runner.Expect(jj.DiffPaths(p, "zzz")).SetOutput(out)
		}
	}
	t.Run("merge: parent i against parent i, the same ones skipped", func(t *testing.T) {
		runner := setup(t, []string{"p1", "same"}, []string{"q1", "same"})
		runner.Expect(jj.MergeBase([]string{"p1"}, "same")).SetOutput(bases("base"))
		runner.Expect(jj.MergeBase([]string{"q1"}, "same")).SetOutput(bases("base"))
		diffs(runner, []string{"f"}, nil, []string{"f"}, nil)
		// Only copy sources count: x, which "same" has and p1 doesn't, isn't
		// the version's own change.
		ownDiffs(runner, map[string][]byte{"p1": paths("f", "x"), "same": paths("f")}, map[string][]byte{"q1": paths("x"), "same": nil})
		runner.Expect(jj.RestorePathsFromTo(old, into, []string{"f"})).SetOutput(nil)
		defer runner.Verify()
		assert.Equal(t, http.StatusOK, post(newTestServer(runner), "").Code)
	})
	// jj diff -r on a merge drops a deleted path that a copy record from a
	// parent names as its source, though the record's target isn't in the
	// diff: a's deletion (renamed to b in one parent's diff) is still the
	// version's own change, so a is restored, and refused where the parents
	// changed it.
	for _, tc := range []struct {
		name         string
		fromP1, toQ1 []byte
		parentsDiff  []byte
		want         []string
	}{
		{"the version's", paths("a->b"), nil, nil, []string{"a"}},
		{"the current version's", nil, paths("a->b"), nil, []string{"a"}},
		{"the version's, the parents changed it", paths("a->b"), nil, paths("a"), nil},
	} {
		t.Run("merge: a deletion only a parent's copy record names, "+tc.name, func(t *testing.T) {
			runner := setup(t, []string{"p1", "same"}, []string{"q1", "same"})
			runner.Expect(jj.MergeBase([]string{"p1"}, "same")).SetOutput(bases("base"))
			runner.Expect(jj.MergeBase([]string{"q1"}, "same")).SetOutput(bases("base"))
			diffs(runner, nil, nil, []string{"a"}, tc.parentsDiff)
			ownDiffs(runner, map[string][]byte{"p1": tc.fromP1, "same": nil}, map[string][]byte{"q1": tc.toQ1, "same": nil})
			if tc.want != nil {
				runner.Expect(jj.RestorePathsFromTo(old, into, tc.want)).SetOutput(nil)
			}
			defer runner.Verify()
			w := post(newTestServer(runner), "")
			if tc.want == nil {
				assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
				assert.Equal(t, codeParentsChanged, code(w))
				return
			}
			assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
		})
	}
	// jj merges a merge's parents from their merge base: one that moved (a
	// parent rebased onto a rewritten trunk, its own content kept) changes
	// the merged parents where the parents disagree, though each kept it.
	t.Run("merge: a merge base that changed a path the version changed: refused", func(t *testing.T) {
		runner := setup(t, []string{"p1", "same"}, []string{"q1", "same"})
		runner.Expect(jj.MergeBase([]string{"p1"}, "same")).SetOutput(bases("b1"))
		runner.Expect(jj.MergeBase([]string{"q1"}, "same")).SetOutput(bases("b2"))
		runner.Expect(jj.ChangedPaths(old)).SetOutput(paths("f"))
		runner.Expect(jj.ChangedPaths("zzz")).SetOutput(nil)
		runner.Expect(jj.DiffPaths(old, "zzz")).SetOutput(paths("f"))
		runner.Expect(jj.DiffPaths("p1", "q1")).SetOutput(nil)
		runner.Expect(jj.DiffPaths("b1", "b2")).SetOutput(paths("f"))
		ownDiffs(runner, map[string][]byte{"p1": nil, "same": nil}, map[string][]byte{"q1": nil, "same": nil})
		defer runner.Verify()
		w := post(newTestServer(runner), "")
		assert.Equal(t, http.StatusConflict, w.Code)
		assert.Equal(t, codeParentsChanged, code(w))
	})
	t.Run("merge: several merge bases: refused", func(t *testing.T) {
		runner := setup(t, []string{"p1", "same"}, []string{"q1", "same"})
		runner.Expect(jj.MergeBase([]string{"p1"}, "same")).SetOutput(bases("b1", "b3"))
		runner.Expect(jj.MergeBase([]string{"q1"}, "same")).SetOutput(bases("b2"))
		defer runner.Verify()
		w := post(newTestServer(runner), "")
		assert.Equal(t, http.StatusConflict, w.Code)
		assert.Equal(t, codeParentsChanged, code(w))
	})
	// A file where the parents now have a directory, or the reverse: restoring
	// the one would replace the other.
	for _, tc := range []struct{ name, version, parents string }{
		{"a file the version added where the parents added a directory", "d", "d/x"},
		{"a file in a directory the parents replaced with a file", "d/x", "d"},
	} {
		t.Run(tc.name+": refused", func(t *testing.T) {
			runner := setup(t, []string{"p1"}, []string{"q1"})
			diffs(runner, []string{tc.version}, nil, []string{tc.version, tc.parents}, paths(tc.parents))
			defer runner.Verify()
			w := post(newTestServer(runner), "")
			assert.Equal(t, http.StatusConflict, w.Code)
			assert.Equal(t, codeParentsChanged, code(w))
		})
	}
	t.Run("a path beside a directory the parents changed: restored", func(t *testing.T) {
		runner := setup(t, []string{"p1"}, []string{"q1"})
		diffs(runner, []string{"d.txt", "dx"}, nil, []string{"d.txt", "dx", "d/x"}, paths("d/x"))
		runner.Expect(jj.RestorePathsFromTo(old, into, []string{"d.txt", "dx"})).SetOutput(nil)
		defer runner.Verify()
		assert.Equal(t, http.StatusOK, post(newTestServer(runner), "").Code)
	})
	t.Run("a revision divergent or gone since: not_one_revision", func(t *testing.T) {
		runner := testutil.NewMockRunner(t)
		expectVisible(runner, "zzz")
		runner.Expect(jj.DebugSnapshot()).SetOutput(nil)
		runner.Expect(jj.Parents(old)).SetOutput(parents(old, "p1"))
		runner.Expect(jj.Parents("zzz")).SetError(errors.New("Error: The revset has more than the expected 1 revisions"))
		defer runner.Verify()
		w := post(newTestServer(runner), "")
		assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
		assert.Equal(t, codeNotOneRevision, code(w))
	})
	for _, tc := range []struct{ name, from, to string }{
		{"the version changed a path the parents did", "a", ""},
		{"the current version changed a path the parents did", "", "a"},
		{"a rename's source the parents changed", "a->b", ""},
	} {
		t.Run(tc.name+": refused, nothing restored", func(t *testing.T) {
			runner := setup(t, []string{"p1"}, []string{"q1"})
			var from, to []string
			if tc.from != "" {
				from = []string{tc.from}
			}
			if tc.to != "" {
				to = []string{tc.to}
			}
			diffs(runner, from, to, []string{"a"}, paths("a"))
			defer runner.Verify() // an unexpected `jj restore` fails the test
			w := post(newTestServer(runner), "")
			assert.Equal(t, http.StatusConflict, w.Code)
			assert.Equal(t, codeParentsChanged, code(w))
			assert.Contains(t, w.Body.String(), `\"a\" changed in the parents`)
			assert.Contains(t, w.Body.String(), "jj duplicate "+old+" --onto zzz-")
			assert.NotContains(t, w.Body.String(), "jj restore --from "+old)
		})
	}
	t.Run("another number of parents: refused without a diff", func(t *testing.T) {
		runner := setup(t, []string{"p1", "p2"}, []string{"p1"})
		defer runner.Verify()
		w := post(newTestServer(runner), "")
		assert.Equal(t, http.StatusConflict, w.Code)
		assert.Equal(t, codeParentsChanged, code(w))
		assert.Contains(t, w.Body.String(), "jj duplicate")
	})
	t.Run("a path list that doesn't parse: an error, nothing restored", func(t *testing.T) {
		runner := setup(t, []string{"p1"}, []string{"q1"})
		runner.Expect(jj.ChangedPaths(old)).SetOutput([]byte("f\n"))
		runner.Expect(jj.ChangedPaths("zzz")).SetOutput(nil)
		runner.Expect(jj.DiffPaths(old, "zzz")).SetOutput(nil)
		runner.Expect(jj.DiffPaths("p1", "q1")).SetOutput(nil)
		defer runner.Verify()
		assert.Equal(t, http.StatusInternalServerError, post(newTestServer(runner), "").Code)
	})
	t.Run("a revision that doesn't resolve: jj's error", func(t *testing.T) {
		runner := testutil.NewMockRunner(t)
		expectVisible(runner, "zzz")
		runner.Expect(jj.DebugSnapshot()).SetOutput(nil)
		runner.Expect(jj.Parents(old)).SetOutput(parents(old, "p1"))
		runner.Expect(jj.Parents("zzz")).SetError(errors.New("Revision `zzz` doesn't exist"))
		defer runner.Verify()
		w := post(newTestServer(runner), "")
		assert.Equal(t, http.StatusInternalServerError, w.Code)
		assert.Contains(t, w.Body.String(), "doesn't exist")
	})
	// The expect binding answers before the parents are looked at: a target
	// rebased outside is a change to what the user saw.
	t.Run("expect fails first: revision_changed, no parents read", func(t *testing.T) {
		runner := testutil.NewMockRunner(t)
		runner.Expect(jj.DebugSnapshot()).SetOutput(nil)
		runner.Expect(jj.ExpectedIdentities([]jj.Expectation{{Rev: "zzz", CommitId: cur}})).SetError(errors.New("Revision `exactly(…)` doesn't exist"))
		defer runner.Verify()
		w := post(newTestServer(runner), "zzz="+cur)
		assert.Equal(t, http.StatusConflict, w.Code)
		assert.Equal(t, codeRevisionChanged, code(w))
	})
}

func TestHandleRestoreFrom_Empty(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := newTestServer(runner)

	for _, body := range []string{`{"from":"","to":"def"}`, `{"from":"abc","to":""}`} {
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, jsonPost("/api/restore-from", []byte(body)))
		assert.Equal(t, http.StatusBadRequest, w.Code)
	}
}

// TestWireTypes posts RAW JSON bodies — the exact field names api.ts sends —
// and asserts the decoded struct makes it into the jj command. This catches
// the TS `skip_emptied` ↔ Go `json:"skip-emptied"` typo class: json.Decode
// silently ignores unknown fields, so a tag mismatch means the bool defaults
// to false and the feature breaks without any error.
//
// Every other handler test in this file marshals Go structs (json.Marshal on
// rebaseRequest{...}) — that's blind to tag typos because the struct round-trips
// correctly regardless of what the tag string says. Only a raw-string body
// exercises the same decode path the frontend hits.
//
// Covers the fields that silently zero-value: bools and mode-strings that
// defaultAndValidate gives a fallback. Fields like revision/destination are
// NOT here — empty → 400, already tested.
func TestWireTypes(t *testing.T) {
	abc := jj.FromIDs([]string{"abc"})
	cases := []struct {
		name   string
		route  string
		body   string // RAW json — the frontend wire shape
		expect []string
		revs   []string // checkHidden's look (none for abandon)
	}{
		{
			name:  "rebase: source_mode + target_mode + skip_emptied + ignore_immutable",
			route: "/api/rebase",
			body:  `{"revisions":["abc"],"destination":"def","source_mode":"-s","target_mode":"--insert-after","skip_emptied":true,"ignore_immutable":true}`,
			// If any of these 4 field names mismatch: -s→-r, --insert-after→-d,
			// true→false — MockRunner.Expect fails.
			expect: jj.Rebase(abc, []string{"def"}, "-s", "--insert-after", jj.RebaseOptions{SkipEmptied: true, IgnoreImmutable: true}),
			revs:   []string{"abc", "def"},
		},
		{
			name:   "squash: files + keep_emptied + ignore_immutable",
			route:  "/api/squash",
			body:   `{"revisions":["abc"],"destination":"def","files":["x.go"],"keep_emptied":true,"ignore_immutable":true}`,
			expect: jj.Squash(abc, "def", []string{"x.go"}, true, true, ""),
			revs:   []string{"abc", "def"},
		},
		{
			name:   "edit: ignore_immutable",
			route:  "/api/edit",
			body:   `{"revision":"abc","ignore_immutable":true}`,
			expect: jj.Edit("abc", true),
			revs:   []string{"abc"},
		},
		{
			name:   "abandon: ignore_immutable",
			route:  "/api/abandon",
			body:   `{"revisions":["abc"],"ignore_immutable":true}`,
			expect: jj.Abandon(abc, true),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := testutil.NewMockRunner(t)
			r.Expect(tc.expect).SetOutput(nil)
			if tc.revs != nil {
				expectVisible(r, tc.revs...)
			}
			defer r.Verify()
			srv := newTestServer(r)
			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, jsonPost(tc.route, []byte(tc.body)))
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		})
	}
}

func TestHandleCapabilities(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := newTestServer(runner)

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/capabilities", nil))
	require.Equal(t, http.StatusOK, w.Code)

	var got capabilitiesResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.Equal(t, apiVersion, got.APIVersion)
	assert.Equal(t, "jj 0.40.0", got.JJVersion) // from newTestServer's Allow
	assert.Contains(t, got.Actions, "/api/navigate")
	assert.Contains(t, got.Actions, "/api/doc-comments")
	assert.Contains(t, got.Actions, "/api/capabilities")
	// Dedupe: doc-comments registered 3× (GET/POST/DELETE) → one entry.
	var n int
	for _, a := range got.Actions {
		if a == "/api/doc-comments" {
			n++
		}
	}
	assert.Equal(t, 1, n)
	// Method prefix stripped — no entry should contain a space.
	for _, a := range got.Actions {
		assert.NotContains(t, a, " ", "action %q should be path-only", a)
	}
}

func TestHandleNavigate(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := newTestServer(runner)
	srv.Watcher = newWatcher(srv)

	sub, unsub := srv.Watcher.subscribe()
	defer unsub()

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/navigate", []byte(`{"change_id":"abc","file_path":"src/a.go","line":42}`)))
	require.Equal(t, http.StatusOK, w.Code)

	select {
	case msg := <-sub.nav:
		var p navigateRequest
		require.NoError(t, json.Unmarshal(msg, &p))
		assert.Equal(t, "abc", p.ChangeID)
		assert.Equal(t, "src/a.go", p.FilePath)
		assert.Equal(t, 42, p.Line)
	case <-time.After(100 * time.Millisecond):
		t.Fatal("navigate not broadcast")
	}
}

func TestHandleNavigateWithRevsetAndChange(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := newTestServer(runner)
	srv.Watcher = newWatcher(srv)

	sub, unsub := srv.Watcher.subscribe()
	defer unsub()

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/navigate", []byte(`{"change_id":"abc","file_path":"src/a.go","line":42,"revset":"trunk()..@"}`)))
	require.Equal(t, http.StatusOK, w.Code)

	select {
	case msg := <-sub.nav:
		var p navigateRequest
		require.NoError(t, json.Unmarshal(msg, &p))
		assert.Equal(t, "abc", p.ChangeID)
		assert.Equal(t, "src/a.go", p.FilePath)
		assert.Equal(t, 42, p.Line)
		require.NotNil(t, p.Revset)
		assert.Equal(t, "trunk()..@", *p.Revset)
	case <-time.After(100 * time.Millisecond):
		t.Fatal("navigate not broadcast")
	}
}

// No subscriber on this tab's stream (browser is viewing another tab, or no
// browser at all) → 409, not a silent 200. The multi-tab CLI auto-targets the
// cwd's tab, which is frequently NOT the one the user has open.
func TestHandleNavigate_NoSubscriber409(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := newTestServer(runner)
	srv.Watcher = newWatcher(srv)

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/navigate", []byte(`{"change_id":"abc"}`)))
	require.Equal(t, http.StatusConflict, w.Code)
	assert.Contains(t, w.Body.String(), "no browser is subscribed")

	// Revset steers take the same path: revset-only and revset+change_id both
	// 409 rather than silently claiming the filter changed.
	for _, body := range []string{`{"revset":"trunk()..@"}`, `{"revset":""}`, `{"revset":"mutable()","change_id":"abc"}`} {
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, jsonPost("/api/navigate", []byte(body)))
		assert.Equal(t, http.StatusConflict, w.Code, body)
	}
}

func TestHandleNavigate_ReMarshalsSSEInjection(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := newTestServer(runner)
	srv.Watcher = newWatcher(srv)

	sub, unsub := srv.Watcher.subscribe()
	defer unsub()

	// Body with embedded newlines that would break SSE framing if echoed raw.
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/navigate",
		[]byte("{\"change_id\":\"x\\n\\nevent: stale-wc\\ndata: {}\"}")))
	require.Equal(t, http.StatusOK, w.Code)

	msg := <-sub.nav
	// json.Marshal escapes newlines inside string values, so the broadcast
	// payload contains no raw LF that would terminate the SSE data field.
	assert.NotContains(t, string(msg), "\n")
}

func TestHandleNavigate_BadRequest(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := newTestServer(runner)
	srv.Watcher = newWatcher(srv)

	for _, tc := range []struct{ name, body string }{
		{"empty", `{}`},
		{"line only", `{"line":5}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, jsonPost("/api/navigate", []byte(tc.body)))
			assert.Equal(t, http.StatusBadRequest, w.Code)
		})
	}
}

func TestHandleNavigateRevsetOnly(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := newTestServer(runner)
	srv.Watcher = newWatcher(srv)

	sub, unsub := srv.Watcher.subscribe()
	defer unsub()

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/navigate", []byte(`{"revset":"@"}`)))
	require.Equal(t, http.StatusOK, w.Code)

	select {
	case msg := <-sub.nav:
		var p navigateRequest
		require.NoError(t, json.Unmarshal(msg, &p))
		require.NotNil(t, p.Revset)
		assert.Equal(t, "@", *p.Revset)
		assert.Empty(t, p.ChangeID)
	case <-time.After(100 * time.Millisecond):
		t.Fatal("navigate not broadcast")
	}
}

func TestHandleNavigate_NoWatcher503(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := newTestServer(runner) // Watcher is nil
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/navigate", []byte(`{"change_id":"x"}`)))
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
}

// TestHandleNavigateCommentID — comment_id alone satisfies the "at least one
// target field" validation and is broadcast through to the SSE channel for the
// frontend to resolve against its loaded comment stores.
func TestHandleNavigateCommentID(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := newTestServer(runner)
	srv.Watcher = newWatcher(srv)

	sub, unsub := srv.Watcher.subscribe()
	defer unsub()

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/navigate", []byte(`{"comment_id":"c-42"}`)))
	require.Equal(t, http.StatusOK, w.Code)

	select {
	case msg := <-sub.nav:
		var p navigateRequest
		require.NoError(t, json.Unmarshal(msg, &p))
		assert.Equal(t, "c-42", p.CommentID)
		assert.Empty(t, p.ChangeID)
		assert.Empty(t, p.FilePath)
	case <-time.After(100 * time.Millisecond):
		t.Fatal("navigate not broadcast")
	}
}

// TestHandleFocusEmpty — GET before any POST returns the zero struct (the
// "frontend hasn't reported yet" state), not an error.
func TestHandleFocusEmpty(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := newTestServer(runner)

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/focus", nil))
	require.Equal(t, http.StatusOK, w.Code)

	var got FocusState
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.Equal(t, FocusState{}, got)
}

func TestHandleFocusRoundTrip(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := newTestServer(runner)

	before := time.Now().UnixMilli()
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/focus", []byte(
		`{"change_id":"wqnwkozp","commit_id":"abc123","active_view":"doc","doc_file_path":"docs/DESIGN.md","updated_at":1}`)))
	require.Equal(t, http.StatusOK, w.Code)

	var posted FocusState
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &posted))
	// Server stamps UpdatedAt — the client-supplied value (1) must be overwritten.
	assert.GreaterOrEqual(t, posted.UpdatedAt, before)
	assert.LessOrEqual(t, posted.UpdatedAt, time.Now().UnixMilli())

	w = httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/focus", nil))
	require.Equal(t, http.StatusOK, w.Code)

	var got FocusState
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.Equal(t, posted, got)
	assert.Equal(t, "wqnwkozp", got.ChangeID)
	assert.Equal(t, "abc123", got.CommitID)
	assert.Equal(t, "doc", got.ActiveView)
	assert.Equal(t, "docs/DESIGN.md", got.DocFilePath)
	assert.Nil(t, got.Revset, "revset absent = not reported")
}

// Focus revset distinguishes "default view" ("") from "not reported" (nil),
// so an agent can confirm a {"revset":""} navigate actually cleared the filter.
func TestHandleFocusRevset(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := newTestServer(runner)

	for _, tc := range []struct{ body, want string }{
		{`{"active_view":"log","revset":"trunk()..@"}`, "trunk()..@"},
		{`{"active_view":"log","revset":""}`, ""},
	} {
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, jsonPost("/api/focus", []byte(tc.body)))
		require.Equal(t, http.StatusOK, w.Code)

		w = httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/focus", nil))
		require.Equal(t, http.StatusOK, w.Code)
		assert.Contains(t, w.Body.String(), `"revset":"`+strings.ReplaceAll(tc.want, `"`, `\"`)+`"`)
		var got FocusState
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		require.NotNil(t, got.Revset, tc.body)
		assert.Equal(t, tc.want, *got.Revset)
	}
}

func TestHandleFocusValidation(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := newTestServer(runner)

	t.Run("bad active_view", func(t *testing.T) {
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, jsonPost("/api/focus", []byte(`{"active_view":"nope"}`)))
		assert.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("missing content-type", func(t *testing.T) {
		req := httptest.NewRequest("POST", "/api/focus", strings.NewReader(`{"active_view":"log"}`))
		// No Content-Type header — decodeBody must reject it.
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, req)
		assert.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("empty active_view ok", func(t *testing.T) {
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, jsonPost("/api/focus", []byte(`{"change_id":"abc"}`)))
		assert.Equal(t, http.StatusOK, w.Code)
	})

	// Field length caps. Focus is stored and re-served on every GET — without
	// a cap a 1MB POST becomes a 1MB-per-tab memory anchor.
	t.Run("field too long", func(t *testing.T) {
		long := strings.Repeat("a", 257)
		longPath := strings.Repeat("a", 4097)
		for _, body := range []string{
			`{"change_id":"` + long + `"}`,
			`{"commit_id":"` + long + `"}`,
			`{"doc_file_path":"` + longPath + `"}`,
			`{"revset":"` + longPath + `"}`,
		} {
			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, jsonPost("/api/focus", []byte(body)))
			assert.Equal(t, http.StatusBadRequest, w.Code, body[:20])
		}
	})
}

// TestHandleNavigateFieldTooLong locks the per-field length caps. The cap
// matters more here than on /api/focus — the navigate payload fans out to
// every SSE subscriber's chan buffer.
func TestHandleNavigateFieldTooLong(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := newTestServer(runner)
	srv.Watcher = newWatcher(srv)

	long := strings.Repeat("a", 257)
	longPath := strings.Repeat("a", 4097)
	for _, body := range []string{
		`{"change_id":"` + long + `"}`,
		`{"file_path":"` + longPath + `"}`,
		`{"comment_id":"` + long + `"}`,
		`{"revset":"` + longPath + `"}`,
	} {
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, jsonPost("/api/navigate", []byte(body)))
		assert.Equal(t, http.StatusBadRequest, w.Code, body[:20])
	}
}

// The revset cap is inclusive: exactly maxNavigateRevsetLen is accepted (no
// subscriber here, so "accepted" = got past validation to the 409).
func TestHandleNavigateRevsetAtCap(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := newTestServer(runner)
	srv.Watcher = newWatcher(srv)

	w := httptest.NewRecorder()
	body := `{"revset":"` + strings.Repeat("a", maxNavigateRevsetLen) + `"}`
	srv.Mux.ServeHTTP(w, jsonPost("/api/navigate", []byte(body)))
	assert.Equal(t, http.StatusConflict, w.Code)
}

// {"revset":""} is a real request ("clear the filter"), not an empty body:
// the pointer survives decode → re-marshal, so the frontend sees revset:""
// rather than an absent field.
func TestHandleNavigateEmptyRevsetClears(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := newTestServer(runner)
	srv.Watcher = newWatcher(srv)

	sub, unsub := srv.Watcher.subscribe()
	defer unsub()

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/navigate", []byte(`{"revset":""}`)))
	require.Equal(t, http.StatusOK, w.Code)

	select {
	case msg := <-sub.nav:
		assert.Contains(t, string(msg), `"revset":""`)
		var p navigateRequest
		require.NoError(t, json.Unmarshal(msg, &p))
		require.NotNil(t, p.Revset)
		assert.Equal(t, "", *p.Revset)
	case <-time.After(100 * time.Millisecond):
		t.Fatal("navigate not broadcast")
	}
}

// expectVisible expects checkHidden's look at the revisions a mutation acts on
// that may name a hidden commit (anything but a change id), finding none.
// Requests without an expect header take their own snapshot there.
func expectVisible(runner *testutil.MockRunner, revs ...string) {
	runner.Expect(jj.HiddenAmong(revs, true)).SetOutput(nil)
}
