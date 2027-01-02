//go:build integration

package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chronologos/lightjj/internal/jj"
	"github.com/chronologos/lightjj/internal/parser"
	"github.com/chronologos/lightjj/internal/runner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMain isolates the test process's jj environment from the developer's
// user-level config. The Server's LocalRunner runs jj with the inherited
// process environment; without this, a machine with commit signing configured
// (signing.behavior="own" + an SSH agent that requires user interaction) fails
// every mutation endpoint with a signing error, and user aliases/revset
// customizations can leak into assertions. The jjExec setup helper already
// isolates its own invocations per-call; this extends the same isolation to
// the system under test. Set before m.Run() so it is safe with t.Parallel().
func TestMain(m *testing.M) {
	os.Setenv("JJ_CONFIG", "")
	os.Setenv("JJ_USER", "Test User")
	os.Setenv("JJ_EMAIL", "test@test")
	os.Exit(m.Run())
}

// ---------------------------------------------------------------------------
// Test helpers
// ---------------------------------------------------------------------------

// jjTestRepo creates a fresh jj repo in t.TempDir() and returns a LocalRunner
// plus an exec helper that runs jj commands in the repo for test setup.
func jjTestRepo(t *testing.T) (*runner.LocalRunner, func(args ...string) string) {
	t.Helper()
	dir := t.TempDir()

	jjExec := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("jj", args...)
		cmd.Dir = dir
		// Suppress interactive prompts and ANSI output.
		cmd.Env = append(os.Environ(),
			"JJ_CONFIG=",         // ignore user config
			"NO_COLOR=1",         // no ANSI codes
			"JJ_USER=Test User",  // deterministic author
			"JJ_EMAIL=test@test", // deterministic email
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("jj %v failed: %s\n%s", args, err, out)
		}
		return string(out)
	}

	jjExec("git", "init", "--colocate")

	r := runner.NewLocalRunner(dir)
	return r, jjExec
}

// writeFile creates a file in the repo with the given content.
func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

// apiGet issues a GET request and returns the recorder.
func apiGet(t *testing.T, srv *Server, path string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	require.Equal(t, http.StatusOK, w.Code, "GET %s failed: %s", path, w.Body.String())
	return w
}

// apiPost issues a POST request with JSON body and returns the recorder.
func apiPost(t *testing.T, srv *Server, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	data, err := json.Marshal(body)
	require.NoError(t, err)
	req := httptest.NewRequest("POST", path, bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)
	return w
}

// getLogRows fetches /api/log and returns parsed rows.
func getLogRows(t *testing.T, srv *Server, query string) []parser.GraphRow {
	t.Helper()
	path := "/api/log"
	if query != "" {
		path += "?" + query
	}
	w := apiGet(t, srv, path)
	var rows []parser.GraphRow
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &rows))
	return rows
}

// findRow returns the first row matching the description, or fails.
func findRow(t *testing.T, rows []parser.GraphRow, desc string) parser.GraphRow {
	t.Helper()
	for _, r := range rows {
		if r.Description == desc {
			return r
		}
	}
	var descs []string
	for _, r := range rows {
		descs = append(descs, fmt.Sprintf("%q", r.Description))
	}
	t.Fatalf("no row with description %q in [%s]", desc, strings.Join(descs, ", "))
	return parser.GraphRow{}
}

// getBookmarks fetches /api/bookmarks and returns parsed bookmarks.
func getBookmarks(t *testing.T, srv *Server) []jj.Bookmark {
	t.Helper()
	w := apiGet(t, srv, "/api/bookmarks")
	var bookmarks []jj.Bookmark
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &bookmarks))
	return bookmarks
}

// findBookmark returns the bookmark with the given name, or fails.
func findBookmark(t *testing.T, bookmarks []jj.Bookmark, name string) jj.Bookmark {
	t.Helper()
	for _, b := range bookmarks {
		if b.Name == name {
			return b
		}
	}
	var names []string
	for _, b := range bookmarks {
		names = append(names, b.Name)
	}
	t.Fatalf("no bookmark %q in %v", name, names)
	return jj.Bookmark{}
}

// hasBookmark returns true if a bookmark with the given name exists.
func hasBookmark(bookmarks []jj.Bookmark, name string) bool {
	for _, b := range bookmarks {
		if b.Name == name {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Read endpoint tests
// ---------------------------------------------------------------------------

func TestIntegrationLog(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	writeFile(t, r.RepoDir, "hello.txt", "hello world")
	jjExec("describe", "-m", "initial commit")
	jjExec("new")
	writeFile(t, r.RepoDir, "second.txt", "second file")
	jjExec("describe", "-m", "second commit")

	srv := NewServer(r, "")
	rows := getLogRows(t, srv, "")

	require.GreaterOrEqual(t, len(rows), 3, "expected at least 3 rows (wc, initial, root)")

	assert.True(t, rows[0].Commit.IsWorkingCopy, "first row should be working copy")
	assert.Equal(t, "second commit", rows[0].Description)

	assert.False(t, rows[1].Commit.IsWorkingCopy)
	assert.Equal(t, "initial commit", rows[1].Description)

	last := rows[len(rows)-1]
	assert.True(t, last.Commit.Immutable, "last row should be immutable root")

	for _, row := range rows {
		require.NotEmpty(t, row.GraphLines, "every row needs at least one graph line")
		assert.True(t, row.GraphLines[0].IsNode, "first graph line should be a node")
	}
}

// A path that matches nothing: jj warns and exits 0. Restore then changes
// nothing, and split makes an empty commit; neither is a success (409
// paths_unmatched). Squash's same warning about a deletion it moved is. A
// path that holds a newline matches, raw in root-file:"…".
func TestIntegrationMutation_UnmatchedPath(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	writeFile(t, r.RepoDir, "a.txt", "a\n")
	writeFile(t, r.RepoDir, "x\ny", "x\n")
	jjExec("commit", "-m", "base")
	writeFile(t, r.RepoDir, "a.txt", "A\n")
	writeFile(t, r.RepoDir, "x\ny", "X\n")
	jjExec("describe", "-m", "target")
	srv := NewServer(r, "")
	opLog := func() string { return jjExec("op", "log", "--no-graph", "-T", "id ++ \"\\n\"") }
	tree := func(rev string) string { return jjExec("diff", "--summary", "-r", rev) }

	code := func(w *httptest.ResponseRecorder) string {
		t.Helper()
		var resp map[string]string
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp), w.Body.String())
		return resp["code"]
	}

	ops, before := opLog(), tree("@")
	w := apiPost(t, srv, "/api/restore", restoreRequest{Revision: "@", Files: []string{"nomatch"}})
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Equal(t, codePathsUnmatched, code(w))
	assert.Contains(t, w.Body.String(), "nothing changed")
	assert.Equal(t, ops, opLog(), "restore of nothing ran no operation")
	assert.Equal(t, before, tree("@"))

	// One path matches, one doesn't: jj restores the one, and says so.
	w = apiPost(t, srv, "/api/restore", restoreRequest{Revision: "@", Files: []string{"a.txt", "nomatch"}})
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Equal(t, codePathsUnmatched, code(w))
	assert.Contains(t, w.Body.String(), "undo reverts that")
	assert.NotContains(t, tree("@"), "a.txt")
	jjExec("undo")

	// Split by a path that matches nothing would leave an empty first commit.
	w = apiPost(t, srv, "/api/split", splitRequest{Revision: "@", Files: []string{"nomatch"}})
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Equal(t, codePathsUnmatched, code(w))
	jjExec("undo")
	assert.Equal(t, before, tree("@"))

	// A newline in a path is no obstacle to matching it.
	w = apiPost(t, srv, "/api/restore", restoreRequest{Revision: "@", Files: []string{"x\ny"}})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "M a.txt\n", tree("@"))

	// One that matches nothing is named whole, escaped: jj prints it raw,
	// across two lines.
	w = apiPost(t, srv, "/api/restore", restoreRequest{Revision: "@", Files: []string{"a.txt", "x\nnone"}})
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	var resp map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, `no file matches "x\nnone"; jj ran the command without it (undo reverts that)`, resp["error"])
	jjExec("undo")
	assert.Equal(t, "M a.txt\n", tree("@"))

	// Squash warns about a deletion it moves (it looks only in what it takes
	// from the source): that stays a success.
	require.NoError(t, os.Remove(filepath.Join(r.RepoDir, "a.txt")))
	jjExec("status")
	w = apiPost(t, srv, "/api/squash", squashRequest{Revisions: []string{"@"}, Destination: "@-", Files: []string{"a.txt"}})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "No matching entries for paths: a.txt")
	assert.NotContains(t, jjExec("file", "list", "-r", "@-"), "a.txt", "the deletion moved into the parent")
}

// A restore into a revision with no descendants prints jj's warning as its
// last line, so a path that ends the list ends stderr too. A trailing space
// is part of the path, and a path that is a space is still one that matches
// nothing.
func TestIntegrationMutation_UnmatchedPathEndsStderr(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ path, want string }{
		{"z ", `no file matches "z "; jj ran the command without it (undo reverts that)`},
		{" ", `no file matches " "; jj ran the command without it (undo reverts that)`},
	} {
		t.Run(fmt.Sprintf("%q", c.path), func(t *testing.T) {
			r, jjExec := jjTestRepo(t)
			t.Parallel()

			writeFile(t, r.RepoDir, "a.txt", "a\n")
			jjExec("commit", "-m", "base")
			writeFile(t, r.RepoDir, "a.txt", "A\n")
			jjExec("describe", "-m", "side")
			side := jjExec("log", "--no-graph", "-r", "@", "-T", "change_id")
			jjExec("new", "@-") // side is now a leaf beside @
			srv := NewServer(r, "")
			tree := func() string { return jjExec("diff", "--summary", "-r", side) }

			w := apiPost(t, srv, "/api/restore", restoreRequest{Revision: side, Files: []string{"a.txt", c.path}})
			require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
			var resp map[string]string
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, codePathsUnmatched, resp["code"])
			assert.Equal(t, c.want, resp["error"])
			assert.Empty(t, tree(), "jj restored a.txt")
		})
	}
}

func TestIntegrationLogWithRevset(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	jjExec("describe", "-m", "first")
	jjExec("new")
	jjExec("describe", "-m", "second")
	jjExec("new")
	jjExec("describe", "-m", "third")

	srv := NewServer(r, "")

	// Limit to 1 should return only the working copy.
	rows := getLogRows(t, srv, "limit=1")
	require.Len(t, rows, 1)
	assert.Equal(t, "third", rows[0].Description)

	// Revset filtering: only @
	rows = getLogRows(t, srv, "revset=@")
	require.Len(t, rows, 1)
	assert.Equal(t, "third", rows[0].Description)
}

func TestIntegrationDiff(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	writeFile(t, r.RepoDir, "new_file.txt", "line one\nline two\nline three\n")
	jjExec("describe", "-m", "add new file")

	srv := NewServer(r, "")
	w := apiGet(t, srv, "/api/diff?revision=@")
	var resp map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))

	diff := resp["diff"]
	assert.Contains(t, diff, "new_file.txt")
	assert.Contains(t, diff, "+line one")
	assert.Contains(t, diff, "+line two")
}

func TestIntegrationDiffSingleFile(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	writeFile(t, r.RepoDir, "a.txt", "aaa\n")
	writeFile(t, r.RepoDir, "b.txt", "bbb\n")
	jjExec("describe", "-m", "two files")

	srv := NewServer(r, "")
	w := apiGet(t, srv, "/api/diff?revision=@&file=a.txt")
	var resp map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))

	diff := resp["diff"]
	assert.Contains(t, diff, "a.txt")
	assert.NotContains(t, diff, "b.txt", "single-file diff should not include other files")
}

func TestIntegrationFiles(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	writeFile(t, r.RepoDir, "base.txt", "base content")
	jjExec("describe", "-m", "add base")
	jjExec("new")
	writeFile(t, r.RepoDir, "base.txt", "modified content")
	writeFile(t, r.RepoDir, "extra.txt", "extra content")
	jjExec("describe", "-m", "modify and add")

	srv := NewServer(r, "")
	w := apiGet(t, srv, "/api/files?revision=@")
	var files []jj.FileChange
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &files))
	require.Len(t, files, 2)

	byPath := map[string]jj.FileChange{}
	for _, f := range files {
		byPath[f.Path] = f
	}

	assert.Equal(t, "M", byPath["base.txt"].Type)
	assert.Equal(t, "A", byPath["extra.txt"].Type)
	assert.Greater(t, byPath["base.txt"].Additions+byPath["base.txt"].Deletions, 0,
		"modified file should have non-zero stat counts")
}

func TestIntegrationFiles_Rename(t *testing.T) {
	// Rename paths must be the DESTINATION path, not brace syntax
	// ("dir/{old => new}/file"). Otherwise squash/split file selection passes
	// the brace syntax back to jj as a fileset, which matches nothing (silent
	// failure). FilesTemplate uses DiffStatEntry.path() which returns the
	// destination directly — no brace expansion needed.
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	require.NoError(t, os.MkdirAll(filepath.Join(r.RepoDir, "dir/a"), 0o755))
	writeFile(t, r.RepoDir, "dir/a/file.txt", "content")
	jjExec("describe", "-m", "add file")
	jjExec("new", "-m", "rename dir")
	require.NoError(t, os.MkdirAll(filepath.Join(r.RepoDir, "dir/b"), 0o755))
	require.NoError(t, os.Rename(
		filepath.Join(r.RepoDir, "dir/a/file.txt"),
		filepath.Join(r.RepoDir, "dir/b/file.txt"),
	))
	// FilesTemplate uses --ignore-working-copy; trigger snapshot explicitly.
	jjExec("util", "snapshot")

	srv := NewServer(r, "")
	w := apiGet(t, srv, "/api/files?revision=@")
	var files []jj.FileChange
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &files))
	require.Len(t, files, 1)

	// Path must be the expanded destination, not "dir/{a => b}/file.txt"
	assert.Equal(t, "dir/b/file.txt", files[0].Path)
	assert.Equal(t, "R", files[0].Type)
	assert.NotContains(t, files[0].Path, "{", "rename brace syntax must be expanded")
	assert.NotContains(t, files[0].Path, "=>", "rename arrow must be stripped")
}

func TestIntegrationBookmarks(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	writeFile(t, r.RepoDir, "file.txt", "content")
	jjExec("describe", "-m", "bookmarked commit")
	jjExec("bookmark", "set", "my-feature")

	srv := NewServer(r, "")
	bookmarks := getBookmarks(t, srv)
	b := findBookmark(t, bookmarks, "my-feature")
	assert.NotNil(t, b.Local)
	assert.NotEmpty(t, b.CommitId)
}

func TestIntegrationDescription(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	jjExec("describe", "-m", "test description with special chars: <>&\"")

	srv := NewServer(r, "")
	w := apiGet(t, srv, "/api/description?revision=@")
	var resp map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "test description with special chars: <>&\"\n", resp["description"])
}

// /api/description gives the description as jj holds it, as /api/revision-meta
// does, trailing blank lines included: the runner trims trailing newlines from
// jj's output, and a split sends this text back for the half that stays.
func TestIntegrationDescription_TrailingBlankLines(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	jjExec("describe", "--message=subj\n\nbody\n\n\n\n")
	srv := NewServer(r, "")
	cid := findRow(t, getLogRows(t, srv, ""), "subj").Commit.CommitId

	var desc, meta map[string]any
	require.NoError(t, json.Unmarshal(apiGet(t, srv, "/api/description?revision="+cid).Body.Bytes(), &desc))
	require.NoError(t, json.Unmarshal(apiGet(t, srv, "/api/revision-meta?revision="+cid).Body.Bytes(), &meta))
	assert.Equal(t, "subj\n\nbody\n\n\n\n", desc["description"])
	assert.Equal(t, meta["description"], desc["description"])
}

func TestIntegrationOplog(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	// Perform a few operations so oplog has entries.
	jjExec("describe", "-m", "first")
	jjExec("new")
	jjExec("describe", "-m", "second")

	srv := NewServer(r, "")
	w := apiGet(t, srv, "/api/oplog")
	var entries []jj.OpEntry
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &entries))
	require.NotEmpty(t, entries, "oplog should have entries")

	// Most recent operation should be marked current.
	assert.True(t, entries[0].IsCurrent, "first oplog entry should be current")
	assert.NotEmpty(t, entries[0].ID)
	assert.NotEmpty(t, entries[0].Time)

	// Should see describe operations.
	var hasDescribe bool
	for _, e := range entries {
		if strings.Contains(e.Description, "describe") {
			hasDescribe = true
			break
		}
	}
	assert.True(t, hasDescribe, "oplog should contain describe operations")
}

func TestIntegrationOplogLimit(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	for i := 0; i < 5; i++ {
		jjExec("describe", "-m", fmt.Sprintf("commit %d", i))
		jjExec("new")
	}

	srv := NewServer(r, "")
	w := apiGet(t, srv, "/api/oplog?limit=3")
	var entries []jj.OpEntry
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &entries))
	assert.LessOrEqual(t, len(entries), 3)
}

func TestIntegrationEvolog(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	// Create a commit and then re-describe it so evolog has multiple entries.
	writeFile(t, r.RepoDir, "file.txt", "v1")
	jjExec("describe", "-m", "original description")
	jjExec("describe", "-m", "updated description")

	srv := NewServer(r, "")
	w := apiGet(t, srv, "/api/evolog?revision=@")
	var entries []jj.EvologEntry
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &entries))
	assert.GreaterOrEqual(t, len(entries), 2, "evolog should have multiple entries after re-describe")
	assert.NotEmpty(t, entries[0].CommitId)
	// First entry (current) should have a predecessor; last entry should not.
	assert.NotEmpty(t, entries[0].PredecessorIds)
	assert.Empty(t, entries[len(entries)-1].PredecessorIds)
}

// restoreOwnKey is the request field of the evolog's restore.
const restoreOwnKey = "own_changes"

// The evolog's restore (own_changes) brings back a version's own changes on the
// parents the change has now: after a rebase onto a moved trunk, the trunk's
// changes stay (a: "up", r renamed to r2), and the version's own files come
// back as they were in it (f), including what it had deleted (d) or not yet
// renamed (g) and dropping what only later versions added (h). A plain
// restore-from (an agent asking for the tree copy) still copies the whole tree.
// beforeRestore runs `before`, once, just ahead of the next `jj restore`: a
// change outside between a plan's reads and the command.
type beforeRestore struct {
	*runner.LocalRunner
	before func()
}

func (b *beforeRestore) RunForMutation(ctx context.Context, args []string, stdin string) ([]byte, []byte, error) {
	if f := b.before; f != nil && len(args) > 0 && args[0] == "restore" {
		b.before = nil
		f()
	}
	return b.LocalRunner.RunForMutation(ctx, args, stdin)
}

func TestIntegrationRestoreFrom_OwnChanges(t *testing.T) {
	type repo struct {
		srv    *Server
		hook   *beforeRestore
		dir    string
		jjExec func(args ...string) string
		logId  func(rev, tmpl string) string
		fileAt func(rev, path string) string
		files  func(rev string) []string
		post   func(from, to, expect string, own bool) *httptest.ResponseRecorder
	}
	newRepo := func(t *testing.T) repo {
		r, jjExec := jjTestRepo(t)
		hook := &beforeRestore{LocalRunner: r}
		srv := NewServer(hook, "")
		rp := repo{srv: srv, hook: hook, dir: r.RepoDir, jjExec: jjExec}
		rp.logId = func(rev, tmpl string) string {
			return strings.TrimSpace(jjExec("log", "-r", rev, "--no-graph", "--ignore-working-copy", "-T", tmpl))
		}
		rp.fileAt = func(rev, path string) string {
			return jjExec("file", "show", "-r", rev, "--ignore-working-copy", "root-file:"+strconv.Quote(path))
		}
		rp.files = func(rev string) []string {
			return strings.Fields(jjExec("file", "list", "-r", rev, "--ignore-working-copy"))
		}
		rp.post = func(from, to, expect string, own bool) *httptest.ResponseRecorder {
			t.Helper()
			body := map[string]any{"from": from, "to": to}
			if own {
				body[restoreOwnKey] = true
			}
			data, err := json.Marshal(body)
			require.NoError(t, err)
			req := httptest.NewRequest("POST", "/api/restore-from", bytes.NewReader(data))
			req.Header.Set("Content-Type", "application/json")
			if expect != "" {
				req.Header.Set(expectHeader, expect)
			}
			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, req)
			return w
		}
		return rp
	}
	codeOf := func(t *testing.T, w *httptest.ResponseRecorder) string {
		t.Helper()
		var resp map[string]string
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp), w.Body.String())
		return resp["code"]
	}
	ops := func(rp repo) string {
		return rp.jjExec("op", "log", "--no-graph", "--ignore-working-copy", "-T", `id ++ "\n"`)
	}

	// base: a, d, g, r. work: f=v1, d deleted (v1); rebased onto upstream
	// (a: up, r renamed to r2); then f=v3, g renamed to g2, h added (current).
	rebased := func(t *testing.T, workEditsA, currentEditsA bool) (rp repo, work, v1 string) {
		rp = newRepo(t)
		writeFile(t, rp.dir, "a", "1\n2\n3\nbase\n")
		writeFile(t, rp.dir, "d", "d\n")
		writeFile(t, rp.dir, "g", "g\n")
		writeFile(t, rp.dir, "r", "r\n")
		rp.jjExec("commit", "-m", "base")
		writeFile(t, rp.dir, "f", "v1\n")
		require.NoError(t, os.Remove(filepath.Join(rp.dir, "d")))
		if workEditsA {
			writeFile(t, rp.dir, "a", "mine\n2\n3\nbase\n")
		}
		rp.jjExec("describe", "-m", "work")
		work = rp.logId("@", "change_id")
		v1 = rp.logId("@", "commit_id")
		rp.jjExec("new", "-r", "@-", "-m", "upstream")
		writeFile(t, rp.dir, "a", "1\n2\n3\nup\n")
		require.NoError(t, os.Rename(filepath.Join(rp.dir, "r"), filepath.Join(rp.dir, "r2")))
		rp.jjExec("util", "snapshot")
		rp.jjExec("rebase", "-r", work, "-d", "@")
		rp.jjExec("edit", work)
		writeFile(t, rp.dir, "f", "v3\n")
		writeFile(t, rp.dir, "h", "h\n")
		require.NoError(t, os.Rename(filepath.Join(rp.dir, "g"), filepath.Join(rp.dir, "g2")))
		if currentEditsA {
			writeFile(t, rp.dir, "a", "1\n2\nnow\nup\n")
		}
		rp.jjExec("util", "snapshot")
		return rp, work, v1
	}

	t.Run("after a rebase", func(t *testing.T) {
		t.Parallel()
		rp, work, v1 := rebased(t, false, false)
		before := ops(rp)
		w := rp.post(v1, work, "", true)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal(t, "1\n2\n3\nup\n", rp.fileAt(work, "a"), "upstream's change stays")
		assert.Equal(t, "v1\n", rp.fileAt(work, "f"))
		assert.ElementsMatch(t, []string{"a", "f", "g", "r2"}, rp.files(work))
		assert.Equal(t, 1, strings.Count(ops(rp), "\n")-strings.Count(before, "\n"), "one operation")
		assert.Equal(t, "work", rp.logId(work, "description.first_line()"))
		assert.Empty(t, rp.logId("divergent()", "commit_id"))

		// Without own_changes: the whole tree, as before.
		w = rp.post(v1, work, "", false)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal(t, "1\n2\n3\nbase\n", rp.fileAt(work, "a"))
	})

	// A file the version changed and the new parents changed too needs a merge,
	// which a restore can't do: refused, naming it, and with the way that keeps
	// both rather than the restore that would undo the parents' change.
	t.Run("version and parents changed the same file", func(t *testing.T) {
		t.Parallel()
		rp, work, v1 := rebased(t, true, false)
		cur := rp.logId(work, "commit_id")
		w := rp.post(v1, work, "", true)
		require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
		assert.Equal(t, codeParentsChanged, codeOf(t, w))
		assert.Contains(t, w.Body.String(), `\"a\"`)
		assert.Contains(t, w.Body.String(), "jj duplicate")
		assert.NotContains(t, w.Body.String(), "jj restore --from "+v1+" --to")
		assert.Equal(t, cur, rp.logId(work, "commit_id"), "nothing restored")
	})

	// The current version changed a file the new parents changed and the
	// version didn't: its content should be the parents', which a restore from
	// the version can't give either.
	t.Run("current version and parents changed the same file", func(t *testing.T) {
		t.Parallel()
		rp, work, v1 := rebased(t, false, true)
		cur := rp.logId(work, "commit_id")
		w := rp.post(v1, work, "", true)
		require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
		assert.Equal(t, codeParentsChanged, codeOf(t, w))
		assert.Equal(t, cur, rp.logId(work, "commit_id"), "nothing restored")
	})

	// The X-JJ-Expect binding answers first: a rebase outside since the list
	// was read is a change to what the user saw, not a question about parents.
	t.Run("rebased outside after the list was read", func(t *testing.T) {
		t.Parallel()
		rp := newRepo(t)
		writeFile(t, rp.dir, "a", "base\n")
		rp.jjExec("commit", "-m", "base")
		writeFile(t, rp.dir, "f", "v1\n")
		rp.jjExec("describe", "-m", "work")
		work := rp.logId("@", "change_id")
		v1 := rp.logId("@", "commit_id")
		writeFile(t, rp.dir, "f", "v2\n")
		rp.jjExec("util", "snapshot")
		// As the evolog lists it: the server compares 12-character ids.
		seen := rp.logId(work, "commit_id.short(12)")
		rp.jjExec("new", "-r", "@-", "-m", "upstream")
		writeFile(t, rp.dir, "a", "up\n")
		rp.jjExec("util", "snapshot")
		rp.jjExec("rebase", "-r", work, "-d", "@")
		w := rp.post(v1, work, work+"="+seen, true)
		require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
		assert.Equal(t, codeRevisionChanged, codeOf(t, w))
	})

	// jj merges a merge's parents from their merge base. One parent rebased
	// onto a copy of the trunk commit both were on (its own content kept)
	// moves the base back to the commit before it, so where the parents
	// disagree (p: b on one, y on the other) the merged parents change (from
	// y to a conflict) though each parent kept p. A version that changed p
	// would silently replace that conflict: refused.
	t.Run("merge whose merge base moved", func(t *testing.T) {
		t.Parallel()
		rp := newRepo(t)
		writeFile(t, rp.dir, "p", "c\n")
		rp.jjExec("commit", "-m", "t0")
		writeFile(t, rp.dir, "p", "b\n")
		rp.jjExec("commit", "-m", "t1")
		t1 := rp.logId("@-", "change_id")
		writeFile(t, rp.dir, "A.txt", "A\n")
		rp.jjExec("commit", "-m", "A")
		a := rp.logId("@-", "change_id")
		rp.jjExec("new", t1, "-m", "B")
		writeFile(t, rp.dir, "p", "y\n")
		rp.jjExec("new", a, "@", "-m", "merge")
		writeFile(t, rp.dir, "p", "mine\n")
		writeFile(t, rp.dir, "f", "v1\n")
		rp.jjExec("util", "snapshot")
		merge := rp.logId("@", "change_id")
		v1 := rp.logId("@", "commit_id")
		writeFile(t, rp.dir, "f", "v2\n")
		rp.jjExec("util", "snapshot")
		rp.jjExec("duplicate", t1, "-d", t1+"-")
		dup := rp.logId("description(exact:\"t1\\n\") ~ "+t1, "change_id")
		rp.jjExec("rebase", "-s", a, "-d", dup)
		cur := rp.logId(merge, "commit_id")
		w := rp.post(v1, merge, "", true)
		require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
		assert.Equal(t, codeParentsChanged, codeOf(t, w))
		assert.Contains(t, w.Body.String(), `\"p\"`)
		assert.Equal(t, cur, rp.logId(merge, "commit_id"), "nothing restored")
	})

	// The version added a file where the new parents added a directory:
	// restoring the file would replace the directory. Refused.
	t.Run("a file where the parents added a directory", func(t *testing.T) {
		t.Parallel()
		rp := newRepo(t)
		writeFile(t, rp.dir, "a", "a\n")
		rp.jjExec("commit", "-m", "base")
		writeFile(t, rp.dir, "d", "file\n")
		rp.jjExec("describe", "-m", "work")
		work := rp.logId("@", "change_id")
		v1 := rp.logId("@", "commit_id")
		rp.jjExec("new", "-r", "@-", "-m", "upstream")
		writeFile(t, rp.dir, "d/x", "x\n")
		rp.jjExec("util", "snapshot")
		rp.jjExec("rebase", "-r", work, "-d", "@")
		// The clash resolved since by keeping the directory: the change's
		// current version adds nothing to its parents.
		rp.jjExec("restore", "--from", "@", "--into", work)
		cur := rp.logId(work, "commit_id")
		w := rp.post(v1, work, "", true)
		require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
		assert.Equal(t, codeParentsChanged, codeOf(t, w))
		assert.Equal(t, cur, rp.logId(work, "commit_id"), "nothing restored")
		assert.Equal(t, "x\n", rp.fileAt(work, "d/x"))
	})

	// A merge whose parent was only reworded since: the same content, so the
	// version restores as it was.
	t.Run("merge with a reworded parent", func(t *testing.T) {
		t.Parallel()
		rp := newRepo(t)
		writeFile(t, rp.dir, "a", "a\n")
		rp.jjExec("commit", "-m", "p1")
		p1 := rp.logId("@-", "change_id")
		rp.jjExec("new", "root()", "-m", "p2")
		writeFile(t, rp.dir, "b", "b\n")
		rp.jjExec("new", p1, "@", "-m", "merge")
		writeFile(t, rp.dir, "f", "v1\n")
		rp.jjExec("util", "snapshot")
		merge := rp.logId("@", "change_id")
		v1 := rp.logId("@", "commit_id")
		rp.jjExec("describe", "-r", p1, "-m", "p1, reworded")
		writeFile(t, rp.dir, "f", "v2\n")
		rp.jjExec("util", "snapshot")
		w := rp.post(v1, merge, "", true)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal(t, "v1\n", rp.fileAt(merge, "f"))

		// Made a single-parent change since: refused, as which changes are the
		// version's own can't be told.
		rp.jjExec("rebase", "-r", merge, "-d", p1)
		w = rp.post(v1, merge, "", true)
		require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
		assert.Equal(t, codeParentsChanged, codeOf(t, w))
	})

	// Rewritten outside between the plan's reads and the restore: the
	// restore names the commit the plan read, so it fails and writes
	// nothing, rather than undo what the rewrite brought (the parent's new
	// content). Both ways the plan restores: the whole tree, on the same
	// parents, and the paths, after a rebase.
	for _, rebase := range []bool{false, true} {
		t.Run(fmt.Sprintf("rewritten outside before the restore ran, rebased %v", rebase), func(t *testing.T) {
			t.Parallel()
			rp := newRepo(t)
			writeFile(t, rp.dir, "f", "f\n")
			writeFile(t, rp.dir, "g", "g\n")
			rp.jjExec("commit", "-m", "base")
			writeFile(t, rp.dir, "f", "v1\n")
			rp.jjExec("describe", "-m", "work")
			work := rp.logId("@", "change_id")
			v1 := rp.logId("@", "commit_id")
			if rebase {
				rp.jjExec("new", "-r", "@-", "-m", "upstream")
				writeFile(t, rp.dir, "a", "up\n")
				rp.jjExec("util", "snapshot")
				rp.jjExec("rebase", "-r", work, "-d", "@")
				rp.jjExec("edit", work)
			}
			writeFile(t, rp.dir, "f", "v2\n")
			rp.jjExec("util", "snapshot")
			parent := rp.logId(work+"-", "change_id")
			rp.hook.before = func() {
				rp.jjExec("new", "root()")
				rp.jjExec("edit", parent)
				writeFile(t, rp.dir, "g", "outside\n")
				rp.jjExec("util", "snapshot")
				rp.jjExec("edit", work)
			}
			w := rp.post(v1, work, work+"="+rp.logId(work, "commit_id.short(12)"), true)
			require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
			assert.Equal(t, codeNotOneRevision, codeOf(t, w))
			assert.Equal(t, "outside\n", rp.fileAt(work, "g"), "the parent's change kept")
			assert.Equal(t, "v2\n", rp.fileAt(work, "f"), "nothing restored")
		})
	}

	// A merge (of p1, which edited x, and p2, which added y, both on a
	// commit with a and x) whose parent p2 then gets z, rebasing it. jj diff
	// -r on a merge leaves out a path it deleted that a parent's copy
	// record names as its source (jj 0.40 for a rename, 0.40 and 0.48 for a
	// copy), so the version's own change to it must come from each parent's
	// diff.
	const alpha = "alpha line one\nalpha line two\nalpha line three\nalpha line four\n"
	mergeRepo := func(t *testing.T, p1Copies bool) (rp repo, p2, merge string) {
		rp = newRepo(t)
		writeFile(t, rp.dir, "a", alpha)
		writeFile(t, rp.dir, "x", "x\n")
		rp.jjExec("commit", "-m", "t0")
		t0 := rp.logId("@-", "change_id")
		writeFile(t, rp.dir, "x", "x edited\n")
		if p1Copies {
			writeFile(t, rp.dir, "b", alpha)
		}
		rp.jjExec("commit", "-m", "p1")
		p1 := rp.logId("@-", "change_id")
		rp.jjExec("new", t0, "-m", "p2")
		writeFile(t, rp.dir, "y", "y\n")
		p2 = rp.logId("@", "change_id")
		rp.jjExec("new", p1, p2, "-m", "merge")
		return rp, p2, rp.logId("@", "change_id")
	}
	moveP2 := func(t *testing.T, rp repo, p2, merge string) {
		rp.jjExec("edit", p2)
		writeFile(t, rp.dir, "z", "z\n")
		rp.jjExec("util", "snapshot")
		rp.jjExec("edit", merge)
	}
	rename := func(t *testing.T, rp repo, from, to string) {
		require.NoError(t, os.Rename(filepath.Join(rp.dir, from), filepath.Join(rp.dir, to)))
		rp.jjExec("util", "snapshot")
	}

	t.Run("merge: restore the version from before a rename in it", func(t *testing.T) {
		t.Parallel()
		rp, p2, merge := mergeRepo(t, false)
		rp.jjExec("util", "snapshot")
		v1 := rp.logId("@", "commit_id")
		rename(t, rp, "a", "b")
		moveP2(t, rp, p2, merge)
		w := rp.post(v1, merge, "", true)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.ElementsMatch(t, []string{"a", "x", "y", "z"}, rp.files(merge))
		assert.Equal(t, alpha, rp.fileAt(merge, "a"))
	})

	t.Run("merge: restore a version that renamed a file, renamed back since", func(t *testing.T) {
		t.Parallel()
		rp, p2, merge := mergeRepo(t, false)
		rename(t, rp, "a", "b")
		v1 := rp.logId("@", "commit_id")
		rename(t, rp, "b", "a")
		moveP2(t, rp, p2, merge)
		w := rp.post(v1, merge, "", true)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.ElementsMatch(t, []string{"b", "x", "y", "z"}, rp.files(merge))
	})

	t.Run("merge: restore a file deleted since that a parent copied", func(t *testing.T) {
		t.Parallel()
		rp, p2, merge := mergeRepo(t, true)
		writeFile(t, rp.dir, "f", "v1\n")
		rp.jjExec("util", "snapshot")
		v1 := rp.logId("@", "commit_id")
		require.NoError(t, os.Remove(filepath.Join(rp.dir, "a")))
		rp.jjExec("util", "snapshot")
		moveP2(t, rp, p2, merge)
		w := rp.post(v1, merge, "", true)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.ElementsMatch(t, []string{"a", "b", "f", "x", "y", "z"}, rp.files(merge))
		assert.Equal(t, alpha, rp.fileAt(merge, "a"))
	})
}

func TestIntegrationWorkspaces(t *testing.T) {
	r, _ := jjTestRepo(t)
	t.Parallel()

	srv := NewServer(r, "")
	w := apiGet(t, srv, "/api/workspaces")
	var resp workspacesResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.NotEmpty(t, resp.Workspaces)

	// Default workspace should exist.
	var hasDefault bool
	for _, ws := range resp.Workspaces {
		if ws.Name == "default" {
			hasDefault = true
			assert.NotEmpty(t, ws.ChangeId)
			assert.NotEmpty(t, ws.CommitId)
		}
	}
	assert.True(t, hasDefault, "default workspace should exist")
}

// "New workspace" (no revision) starts the new workspace on the current @'s
// parents, as jj did by default before 0.48. jj 0.48 changed its default to the
// closest immutable ancestor of @, which in this remote-less repo is root, so
// this fails there unless lightjj passes the revision itself.
func TestIntegrationWorkspaceAddStartsOnWorkingCopyParents(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	writeFile(t, r.RepoDir, "a.txt", "a")
	jjExec("describe", "-m", "commit A")
	jjExec("new")

	srv := NewServer(r, r.RepoDir) // local fs: the handler derives a sibling dir
	w := apiPost(t, srv, "/api/workspace/add", map[string]any{"name": "second"})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	parents := func(rev string) string {
		return jjExec("log", "--ignore-working-copy", "--no-graph", "-r", rev,
			"-T", `self.parents().map(|c| c.commit_id()).join(",")`)
	}
	assert.Equal(t, parents("@"), parents("second@"),
		"new workspace should start on the same parents as the current @")
	assert.FileExists(t, filepath.Join(filepath.Dir(r.RepoDir), filepath.Base(r.RepoDir)+"-second", "a.txt"))
}

func TestIntegrationRemotes(t *testing.T) {
	r, _ := jjTestRepo(t)
	t.Parallel()

	// A freshly initialized colocated repo has no remotes.
	srv := NewServer(r, "")
	w := apiGet(t, srv, "/api/remotes")
	var resp remotesResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Empty(t, resp.Remotes, "fresh repo should have no remotes")
	assert.Empty(t, resp.GitHubRepo)
}

// ---------------------------------------------------------------------------
// Mutation endpoint tests
// ---------------------------------------------------------------------------

func TestIntegrationNew(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	writeFile(t, r.RepoDir, "file.txt", "content")
	jjExec("describe", "-m", "parent commit")

	srv := NewServer(r, "")
	w := apiPost(t, srv, "/api/new", map[string]any{
		"revisions": []string{"@"},
	})
	require.Equal(t, http.StatusOK, w.Code)

	// Log should now have an empty working copy on top of "parent commit".
	rows := getLogRows(t, srv, "")
	assert.True(t, rows[0].Commit.IsWorkingCopy)
	assert.Empty(t, rows[0].Description, "new commit should have empty description")
	assert.Equal(t, "parent commit", rows[1].Description)
}

func TestIntegrationDescribePost(t *testing.T) {
	r, _ := jjTestRepo(t)
	t.Parallel()

	srv := NewServer(r, "")

	// Describe the working copy via POST.
	w := apiPost(t, srv, "/api/describe", map[string]any{
		"revision":    "@",
		"description": "described via API",
	})
	require.Equal(t, http.StatusOK, w.Code)

	// Verify via GET /api/description.
	gw := apiGet(t, srv, "/api/description?revision=@")
	var resp map[string]string
	require.NoError(t, json.Unmarshal(gw.Body.Bytes(), &resp))
	assert.Equal(t, "described via API\n", resp["description"])
}

func TestIntegrationEdit(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	// Create a stack: A → B (working copy).
	writeFile(t, r.RepoDir, "a.txt", "a")
	jjExec("describe", "-m", "commit A")
	jjExec("new")
	writeFile(t, r.RepoDir, "b.txt", "b")
	jjExec("describe", "-m", "commit B")

	srv := NewServer(r, "")

	// Get commit A's change ID.
	rows := getLogRows(t, srv, "")
	commitA := findRow(t, rows, "commit A")

	// Edit commit A — makes it the working copy.
	w := apiPost(t, srv, "/api/edit", map[string]any{
		"revision": commitA.Commit.ChangeId,
	})
	require.Equal(t, http.StatusOK, w.Code)

	// Verify commit A is now the working copy.
	rows = getLogRows(t, srv, "")
	a := findRow(t, rows, "commit A")
	assert.True(t, a.Commit.IsWorkingCopy, "commit A should now be the working copy")
}

func TestIntegrationAbandon(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	writeFile(t, r.RepoDir, "file.txt", "content")
	jjExec("describe", "-m", "to be abandoned")
	jjExec("new")
	jjExec("describe", "-m", "successor")

	srv := NewServer(r, "")

	// Get the change ID of the commit to abandon.
	rows := getLogRows(t, srv, "")
	target := findRow(t, rows, "to be abandoned")

	w := apiPost(t, srv, "/api/abandon", map[string]any{
		"revisions": []string{target.Commit.ChangeId},
	})
	require.Equal(t, http.StatusOK, w.Code)

	// Verify it's gone from the log.
	rows = getLogRows(t, srv, "")
	for _, row := range rows {
		assert.NotEqual(t, "to be abandoned", row.Description,
			"abandoned commit should not appear in log")
	}
}

// A change id the client read, made divergent outside before the mutation
// runs: jj refuses the pinned id (exactly(…, 1)), and the server answers 409
// not_one_revision. The divergence panel's Keep names a commit its own earlier
// step rewrote this way, and treats the code as a change outside.
func TestIntegrationMutation_ChangeIdMadeDivergent(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	jjExec("describe", "-m", "x")
	srv := NewServer(r, "")
	target := findRow(t, getLogRows(t, srv, ""), "x")
	jjExec("--at-op", "@", "describe", "-m", "x1")
	jjExec("--at-op", "@-", "describe", "-m", "x2")

	w := apiPost(t, srv, "/api/rebase", map[string]any{
		"revisions": []string{target.Commit.ChangeId}, "destination": "root()", "source_mode": "-s", "target_mode": "-d",
	})
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	var body map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	assert.Equal(t, codeNotOneRevision, body["code"])
}

// A destination typed in rebase or squash mode (the / box) is pinned too when
// it looks like an id. One that names nothing, or a divergent change, is the
// same refusal, and nothing changed: it must not read as revision_changed,
// which ends squash mode and drops its file selection (review of #164).
func TestIntegrationMutation_TypedDestinationNotOneRevision(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	writeFile(t, r.RepoDir, "a.txt", "a\n")
	jjExec("describe", "-m", "src")
	jjExec("new", "root()", "-m", "x")
	jjExec("new", "root()")
	srv := NewServer(r, "")
	rows := getLogRows(t, srv, "")
	src, x := findRow(t, rows, "src"), findRow(t, rows, "x")
	jjExec("--at-op", "@", "describe", "-r", x.Commit.ChangeId, "-m", "x1")
	jjExec("--at-op", "@-", "describe", "-r", x.Commit.ChangeId, "-m", "x2")

	for _, dest := range []string{"kkkkkkkkkkkk", x.Commit.ChangeId} {
		for _, req := range []struct {
			path string
			body any
		}{
			{"/api/rebase", map[string]any{"revisions": []string{src.Commit.ChangeId}, "destination": dest, "source_mode": "-r", "target_mode": "-d"}},
			{"/api/squash", map[string]any{"revisions": []string{src.Commit.ChangeId}, "destination": dest}},
		} {
			w := apiPost(t, srv, req.path, req.body)
			require.Equal(t, http.StatusConflict, w.Code, "%s → %s: %s", req.path, dest, w.Body.String())
			var body map[string]string
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
			assert.Equal(t, codeNotOneRevision, body["code"], "%s → %s", req.path, dest)
			assert.Contains(t, body["error"], "divergent or gone, or a conflicted bookmark")
		}
	}
	// Nothing moved.
	assert.Equal(t, src.Commit.CommitId, findRow(t, getLogRows(t, srv, ""), "src").Commit.CommitId)
}

// A rebase or squash destination can name a hidden commit — an earlier version
// of a change, or an abandoned one — by its commit id, which the backend pins
// to exactly(commit_id(…), 1), or by a shorter prefix, passed as written (a
// destination typed in the / box, or a hidden row the log shows): jj resolves
// both to the hidden commit. Squash into one brings it back as a divergent
// copy of its change; rebasing onto an old version of the source's own child
// makes jj panic ("graph has cycle"), a 500. checkHidden refuses both first.
func TestIntegrationMutation_HiddenDestination(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	writeFile(t, r.RepoDir, "a.txt", "a\n")
	jjExec("describe", "-m", "src")
	jjExec("new", "-m", "c")
	jjExec("new", "root()", "-m", "y")
	srv := NewServer(r, "")
	rows := getLogRows(t, srv, "")
	src, old, y := findRow(t, rows, "src").Commit, findRow(t, rows, "c").Commit, findRow(t, rows, "y").Commit
	jjExec("describe", "-r", old.ChangeId, "-m", "c2")
	cur := findRow(t, getLogRows(t, srv, ""), "c2").Commit
	require.Len(t, old.CommitId, 12)
	require.NotEqual(t, old.CommitId, cur.CommitId)

	type req struct {
		path   string
		body   map[string]any
		expect string
	}
	onto := func(dest string) []req {
		return []req{
			{"/api/rebase", map[string]any{"revisions": []string{src.ChangeId}, "destination": dest, "source_mode": "-r", "target_mode": "-d"}, ""},
			{"/api/squash", map[string]any{"revisions": []string{src.ChangeId}, "destination": dest}, ""},
			// After an expect check, which took the snapshot.
			{"/api/squash", map[string]any{"revisions": []string{src.ChangeId}, "destination": dest}, src.ChangeId + "=" + src.CommitId},
		}
	}
	// Its commit id, a prefix of it, and its change id's offset form (c/1: the
	// version before the current one, jj 0.37+).
	reqs := append(append(onto(old.CommitId), onto(old.CommitId[:8])...), onto(old.ChangeId+"/1")...)
	// Several destinations (the megamerge's parent set), one of them hidden.
	reqs = append(reqs, req{"/api/rebase", map[string]any{"revisions": []string{y.ChangeId}, "destinations": []string{src.ChangeId, old.CommitId[:8]}}, ""})
	for _, q := range reqs {
		data, err := json.Marshal(q.body)
		require.NoError(t, err)
		hr := httptest.NewRequest("POST", q.path, bytes.NewReader(data))
		hr.Header.Set("Content-Type", "application/json")
		if q.expect != "" {
			hr.Header.Set(expectHeader, q.expect)
		}
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, hr)
		require.Equal(t, http.StatusConflict, w.Code, "%s %v: %s", q.path, q.body, w.Body.String())
		var body map[string]string
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		assert.Equal(t, codeHiddenRevision, body["code"], "%s %v", q.path, q.body)
		assert.Contains(t, body["error"], old.CommitId)
	}
	// Nothing moved, and nothing came back.
	after := getLogRows(t, srv, "")
	assert.Equal(t, src.CommitId, findRow(t, after, "src").Commit.CommitId)
	assert.Equal(t, cur.CommitId, findRow(t, after, "c2").Commit.CommitId)
	assert.Equal(t, y.CommitId, findRow(t, after, "y").Commit.CommitId)
	assert.Empty(t, strings.TrimSpace(jjExec("log", "--no-graph", "-r", "divergent()", "-T", "commit_id")))

	// A visible commit named by its id still goes: the current c.
	w := apiPost(t, srv, "/api/rebase", map[string]any{
		"revisions": []string{y.ChangeId}, "destinations": []string{cur.CommitId, src.CommitId[:8]}, "source_mode": "-r", "target_mode": "-d",
	})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.ElementsMatch(t, []string{cur.CommitId, src.CommitId}, findRow(t, getLogRows(t, srv, ""), "y").Commit.ParentIds)
}

// Every mutation that rewrites a revision, builds on it or lands on it can be
// sent a hidden commit — a row the log shows for a revset that names an old
// commit id, an id or prefix typed by hand, any client of the API — and jj
// acts on it (jj 0.40, 0.48): a rewritten commit comes back as one more copy of
// its change, an abandoned one comes back. checkHidden refuses each of them
// first, for a commit id, a prefix of one and a change id's offset form alike.
// Two that name hidden commits on purpose still go through: the evolog's
// restore reads an old version, and abandon of a hidden commit is jj's no-op.
func TestIntegrationMutation_HiddenOperand(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	writeFile(t, r.RepoDir, "a.txt", "a\n")
	jjExec("describe", "-m", "c")
	jjExec("new", "root()", "-m", "l")
	writeFile(t, r.RepoDir, "l.txt", "l\n")
	jjExec("new", "root()", "-m", "w")
	srv := NewServer(r, r.RepoDir)
	srv.SelfBinary = "/nonexistent/lightjj" // split-hunks and merge-resolve are refused before jj would run it
	rows := getLogRows(t, srv, "")
	old, l, w := findRow(t, rows, "c").Commit, findRow(t, rows, "l").Commit, findRow(t, rows, "w").Commit
	jjExec("describe", "-r", old.ChangeId, "-m", "c2")
	jjExec("abandon", l.ChangeId)
	cur := findRow(t, getLogRows(t, srv, ""), "c2").Commit
	jjExec("bookmark", "create", "bm", "-r", w.ChangeId)
	visible := func() string {
		return jjExec("log", "--no-graph", "--ignore-working-copy", "-r", "all()", "-T", `commit_id ++ "\n"`)
	}
	before := visible()

	requests := func(id string) map[string]any {
		return map[string]any{
			"/api/new":                 newRequest{Revisions: []string{w.ChangeId, id}},
			"/api/edit":                editRequest{Revision: id},
			"/api/describe":            describeRequest{Revision: id, Description: "described"},
			"/api/metaedit-change-id":  metaeditChangeIdRequest{Revision: id},
			"/api/restore":             restoreRequest{Revision: id, Files: []string{"a.txt"}},
			"/api/restore-from":        restoreFromRequest{From: w.ChangeId, To: id},
			"/api/split":               splitRequest{Revision: id, Files: []string{"a.txt"}},
			"/api/split-hunks":         map[string]any{"revision": id, "spec": map[string]any{"files": []any{}}},
			"/api/resolve":             resolveRequest{Revision: id, File: "a.txt", Tool: ":ours"},
			"/api/merge-resolve":       mergeResolveRequest{Revision: id, Path: "a.txt", Content: "x\n"},
			"/api/bookmark/set":        bookmarkRevisionRequest{Revision: id, Name: "other"},
			"/api/bookmark/move":       bookmarkRevisionRequest{Revision: id, Name: "bm"},
			"/api/bookmark/advance":    bookmarkRevisionRequest{Revision: id, Name: "bm"},
			"/api/workspace/add":       workspaceAddRequest{Name: "ws", Revision: id},
			"/api/rebase":              rebaseRequest{Revisions: []string{id}, Destination: w.ChangeId, SourceMode: "-s"},
			"/api/squash":              squashRequest{Revisions: []string{id}, Destination: w.ChangeId},
			"/api/squash?part":         squashRequest{Revisions: []string{id}, Destination: w.ChangeId, Files: []string{"a.txt"}},
			"/api/rebase?branch":       rebaseRequest{Revisions: []string{id}, Destination: w.ChangeId, SourceMode: "-b"},
			"/api/rebase?one":          rebaseRequest{Revisions: []string{w.ChangeId, id}, Destination: "root()"},
			"/api/rebase?destinations": rebaseRequest{Revisions: []string{w.ChangeId}, Destinations: []string{"root()", id}},
		}
	}
	for _, id := range []string{old.CommitId, old.CommitId[:8], old.ChangeId + "/1", l.CommitId} {
		for path, body := range requests(id) {
			path, _, _ = strings.Cut(path, "?")
			w := apiPost(t, srv, path, body)
			require.Equal(t, http.StatusConflict, w.Code, "%s %+v: %s", path, body, w.Body.String())
			var resp map[string]string
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, codeHiddenRevision, resp["code"], "%s %+v", path, body)
		}
	}
	// Nothing changed, and nothing came back.
	assert.Equal(t, before, visible())
	assert.Empty(t, strings.TrimSpace(jjExec("log", "--no-graph", "-r", "divergent()", "-T", "commit_id")))

	// The evolog's restore: from the old version, onto the current one.
	resp := apiPost(t, srv, "/api/restore-from", restoreFromRequest{From: old.CommitId, To: cur.ChangeId})
	assert.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	// Abandon of a hidden commit: jj skips it, and says so.
	resp = apiPost(t, srv, "/api/abandon", abandonRequest{Revisions: []string{old.CommitId}})
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	assert.Contains(t, resp.Body.String(), "already hidden")
	// A visible commit named by its id still goes.
	resp = apiPost(t, srv, "/api/new", newRequest{Revisions: []string{cur.CommitId}})
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	assert.Empty(t, strings.TrimSpace(jjExec("log", "--no-graph", "-r", "divergent()", "-T", "commit_id")))
	assert.Empty(t, strings.TrimSpace(jjExec("log", "--no-graph", "-r", "change_id("+l.ChangeId+")", "-T", "commit_id")))
}

// checkHidden's look resolves against a fresh snapshot, as the command will
// (jj 0.40, 0.48). Over unsnapshotted edits, @'s commit id as the log showed
// it names the commit that snapshot hides: without the snapshot the look
// would find it visible, and new/squash would bring it back as a divergent
// copy of @'s change. Refused alike when the look takes the snapshot itself
// and when an expect check took it first.
func TestIntegrationMutation_HiddenOperandDirtyWorkingCopy(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	jjExec("describe", "-m", "src")
	writeFile(t, r.RepoDir, "s.txt", "s\n")
	jjExec("new", "root()", "-m", "wc")
	srv := NewServer(r, "")
	src := findRow(t, getLogRows(t, srv, ""), "src").Commit
	visibleIds := func() string {
		return jjExec("log", "--no-graph", "--ignore-working-copy", "-r", "all()", "-T", `commit_id ++ "\n"`)
	}

	for _, tc := range []struct {
		name, path string
		body       any
		expect     string
	}{
		{"new on it", "/api/new", nil, ""},
		{"squash into it, after an expect check", "/api/squash", nil, "src"},
	} {
		// The log's @, then an edit no jj command has snapshotted yet.
		wc := findRow(t, getLogRows(t, srv, ""), "wc").Commit
		writeFile(t, r.RepoDir, "w.txt", tc.name+"\n")
		require.Contains(t, visibleIds(), wc.CommitId, "%s: unsnapshotted, the log's @ is still visible", tc.name)

		body := any(newRequest{Revisions: []string{wc.CommitId}})
		if tc.path == "/api/squash" {
			body = squashRequest{Revisions: []string{src.ChangeId}, Destination: wc.CommitId}
		}
		data, err := json.Marshal(body)
		require.NoError(t, err)
		req := httptest.NewRequest("POST", tc.path, bytes.NewReader(data))
		req.Header.Set("Content-Type", "application/json")
		if tc.expect != "" {
			req.Header.Set(expectHeader, src.ChangeId+"="+src.CommitId)
		}
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, req)
		require.Equal(t, http.StatusConflict, w.Code, "%s: %s", tc.name, w.Body.String())
		var resp map[string]string
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, codeHiddenRevision, resp["code"], tc.name)
		assert.Contains(t, resp["error"], wc.CommitId, tc.name)
		assert.NotEmpty(t, w.Header().Get("X-JJ-Op-Id"), tc.name)

		// The look snapshotted the edit: @ moved on, and its old commit stayed hidden.
		ids := visibleIds()
		assert.NotContains(t, ids, wc.CommitId, tc.name)
		assert.Contains(t, jjExec("file", "list", "--ignore-working-copy", "-r", "@"), "w.txt", tc.name)
		assert.Empty(t, strings.TrimSpace(jjExec("log", "--no-graph", "--ignore-working-copy", "-r", "divergent()", "-T", "commit_id")), tc.name)
		assert.Equal(t, src.CommitId, findRow(t, getLogRows(t, srv, ""), "src").Commit.CommitId, tc.name)
	}

	// @'s current commit id, named the same way, still goes.
	wc := findRow(t, getLogRows(t, srv, ""), "wc").Commit
	w := apiPost(t, srv, "/api/new", newRequest{Revisions: []string{wc.CommitId}})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Empty(t, strings.TrimSpace(jjExec("log", "--no-graph", "-r", "divergent()", "-T", "commit_id")))
}

// A look jj fails goes on to the command, which refuses the same operand with
// its own error (jj 0.40, 0.48): a revision that doesn't exist is jj's error,
// an id pinned to exactly one commit that names none is not_one_revision, and
// a stale working copy, which fails the look's snapshot, is the command's
// stale error. Nothing ran in any of them.
func TestIntegrationMutation_HiddenOperandLookFails(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	jjExec("describe", "-m", "src")
	jjExec("new", "root()", "-m", "wc")
	srv := NewServer(r, "")
	src := findRow(t, getLogRows(t, srv, ""), "src").Commit
	state := func() string {
		return jjExec("op", "log", "--no-graph", "--ignore-working-copy", "--limit", "1", "-T", "id")
	}

	for _, tc := range []struct {
		dest, code, msg string
		status          int
	}{
		{"nosuch", "", "doesn't exist", http.StatusInternalServerError},
		{"fedcbafedcba", codeNotOneRevision, "", http.StatusConflict},
	} {
		before := state()
		w := apiPost(t, srv, "/api/rebase", rebaseRequest{Revisions: []string{src.ChangeId}, Destination: tc.dest, SourceMode: "-r", TargetMode: "-d"})
		require.Equal(t, tc.status, w.Code, "%s: %s", tc.dest, w.Body.String())
		var resp map[string]string
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, tc.code, resp["code"], tc.dest)
		assert.Contains(t, resp["error"], tc.msg, tc.dest)
		assert.Equal(t, before, state(), tc.dest)
	}

	// A stale working copy: another workspace rewrote this one's @. The look
	// snapshots, so it fails; the command, which snapshots too, fails the
	// same way, even with a hidden commit as its operand.
	old := src.CommitId
	jjExec("describe", "-r", src.ChangeId, "-m", "src2")
	ws2 := filepath.Join(t.TempDir(), "ws2")
	jjExec("workspace", "add", "--name", "ws2", ws2)
	writeFile(t, r.RepoDir, "w.txt", "w\n")
	jjExec("status") // snapshot it
	jj2 := exec.Command("jj", "restore", "--from", "root()", "--into", "default@")
	jj2.Dir = ws2
	out, err := jj2.CombinedOutput()
	require.NoError(t, err, string(out))
	before := state()
	w := apiPost(t, srv, "/api/new", newRequest{Revisions: []string{old}})
	assert.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "The working copy is stale")
	assert.Equal(t, before, state())
	assert.NotContains(t, jjExec("log", "--no-graph", "--ignore-working-copy", "-r", "all()", "-T", `commit_id ++ "\n"`), old)
}

// A bookmark pushed and then rewritten here: `b@origin` still names the old
// version, which is hidden. Putting the local bookmark back on it
// (set-to-remote), or tracking it again once the local bookmark is gone,
// brings that version back as a divergent copy of its change (jj 0.40, 0.48).
// checkHidden refuses both; a remote target that is visible still goes.
func TestIntegrationMutation_HiddenRemoteTarget(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()
	remote := t.TempDir()
	out, err := exec.Command("git", "init", "--bare", remote).CombinedOutput()
	require.NoError(t, err, string(out))
	jjExec("git", "remote", "add", "origin", remote)

	writeFile(t, r.RepoDir, "a.txt", "a\n")
	jjExec("describe", "-m", "one")
	jjExec("bookmark", "create", "b", "-r", "@")
	jjExec("new", "root()", "-m", "kept")
	jjExec("bookmark", "create", "k", "-r", "@")
	jjExec("git", "push", "--bookmark", "b", "--bookmark", "k")
	jjExec("new", "root()", "-m", "w")
	jjExec("describe", "-r", "b", "-m", "two", "--ignore-immutable")
	old := strings.TrimSpace(jjExec("log", "--no-graph", "--ignore-working-copy", "-r", "b@origin", "-T", "commit_id.short()"))
	require.Len(t, old, 12)
	srv := NewServer(r, "")
	visible := func() string {
		return jjExec("log", "--no-graph", "--ignore-working-copy", "-r", "all()", "-T", `commit_id ++ "\n"`)
	}
	before := visible()

	refused := func(path string) {
		t.Helper()
		w := apiPost(t, srv, path, bookmarkRemoteRequest{Name: "b", Remote: "origin"})
		require.Equal(t, http.StatusConflict, w.Code, "%s: %s", path, w.Body.String())
		var resp map[string]string
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, codeHiddenRevision, resp["code"], path)
		assert.Equal(t, "b@origin is at "+old+", a hidden commit (rewritten or abandoned), and jj would bring it back", resp["error"], path)
	}
	refused("/api/bookmark/set-to-remote")
	// Track, once the local bookmark is gone.
	w := apiPost(t, srv, "/api/bookmark/untrack", bookmarkRemoteRequest{Name: "b", Remote: "origin"})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	jjExec("bookmark", "delete", "b")
	refused("/api/bookmark/track")
	// Nothing came back.
	assert.Equal(t, before, visible())
	assert.Empty(t, strings.TrimSpace(jjExec("log", "--no-graph", "-r", "divergent()", "-T", "commit_id")))

	// k's remote target is visible: tracking it again and setting to it still go.
	w = apiPost(t, srv, "/api/bookmark/untrack", bookmarkRemoteRequest{Name: "k", Remote: "origin"})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	jjExec("bookmark", "delete", "k")
	w = apiPost(t, srv, "/api/bookmark/track", bookmarkRemoteRequest{Name: "k", Remote: "origin"})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	w = apiPost(t, srv, "/api/bookmark/set-to-remote", bookmarkRemoteRequest{Name: "k", Remote: "origin"})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t,
		jjExec("log", "--no-graph", "--ignore-working-copy", "-r", "k@origin", "-T", "commit_id"),
		jjExec("log", "--no-graph", "--ignore-working-copy", "-r", "k", "-T", "commit_id"))

	// No such remote bookmark: set-to-remote has nothing to set to (409
	// no_remote_bookmark, where jj's own refusal was a 500), while track of a
	// local bookmark the remote doesn't have yet is jj's "not created yet"
	// tracking, and still goes.
	jjExec("bookmark", "create", "n", "-r", "@")
	w = apiPost(t, srv, "/api/bookmark/set-to-remote", bookmarkRemoteRequest{Name: "n", Remote: "origin"})
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	var refusal map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &refusal))
	assert.Equal(t, codeNoRemoteBookmark, refusal["code"])
	assert.Equal(t, "there is no remote bookmark n@origin (fetch to see what origin has now)", refusal["error"])
	assert.NotEmpty(t, w.Header().Get("X-JJ-Op-Id"))
	w = apiPost(t, srv, "/api/bookmark/track", bookmarkRemoteRequest{Name: "n", Remote: "origin"})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Contains(t, jjExec("bookmark", "list", "--all-remotes", "--ignore-working-copy", "-T", `if(tracked, name ++ "@" ++ remote ++ "\n")`), "n@origin")
}

// A remote tag with a remote bookmark's name: from jj 0.48, which imports
// remote tags, the symbol `"rel"@"origin"` resolves the tag first, so a look
// or a command that named the remote bookmark that way acted on the tag's
// commit — track's hidden-target look let a hidden target come back as a
// divergent copy, and set-to-remote moved the local bookmark to the tag.
// Both go by the remote bookmark (jj.RemoteBookmark), on 0.40 and 0.48.
func TestIntegrationBookmarkRemoteTarget_SameNamedTag(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()
	remote := t.TempDir()
	out, err := exec.Command("git", "init", "--bare", remote).CombinedOutput()
	require.NoError(t, err, string(out))
	jjExec("git", "remote", "add", "origin", remote)
	commit := func(rev string) string {
		return strings.TrimSpace(jjExec("log", "--no-graph", "--ignore-working-copy", "-r", rev, "-T", "commit_id"))
	}
	// rel and vis are remote bookmarks; a tag of each name is on another commit.
	jjExec("new", "root()", "-m", "rel bookmark")
	jjExec("bookmark", "create", "rel", "-r", "@")
	jjExec("new", "root()", "-m", "rel tag")
	jjExec("bookmark", "create", "relt", "-r", "@")
	jjExec("new", "root()", "-m", "vis bookmark")
	jjExec("bookmark", "create", "vis", "-r", "@")
	jjExec("new", "root()", "-m", "vis tag")
	jjExec("bookmark", "create", "vist", "-r", "@")
	jjExec("git", "push", "--bookmark", "rel", "--bookmark", "relt", "--bookmark", "vis", "--bookmark", "vist")
	for _, name := range []string{"rel", "vis"} {
		tag := exec.Command("git", "--git-dir", remote, "tag", name, commit(name+"t"))
		tag.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1") // no tag.gpgSign
		out, err := tag.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	jjExec("new", "root()", "-m", "w")
	relOld := commit("rel")
	jjExec("describe", "-r", "rel", "-m", "rel bookmark two", "--ignore-immutable") // rel@origin's target is hidden now
	jjExec("git", "fetch")
	require.Equal(t, commit("relt"), commit(`tags(exact:"rel")`), "the fetch brought the tag")
	srv := NewServer(r, "")
	visible := func() string {
		return jjExec("log", "--no-graph", "--ignore-working-copy", "-r", "all()", "-T", `commit_id ++ "\n"`)
	}
	before := visible()

	refused := func(path string) {
		t.Helper()
		w := apiPost(t, srv, path, bookmarkRemoteRequest{Name: "rel", Remote: "origin"})
		require.Equal(t, http.StatusConflict, w.Code, "%s: %s", path, w.Body.String())
		var resp map[string]string
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, codeHiddenRevision, resp["code"], path)
		assert.Equal(t, "rel@origin is at "+relOld[:12]+", a hidden commit (rewritten or abandoned), and jj would bring it back", resp["error"], path)
	}
	refused("/api/bookmark/set-to-remote")
	w := apiPost(t, srv, "/api/bookmark/untrack", bookmarkRemoteRequest{Name: "rel", Remote: "origin"})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	jjExec("bookmark", "delete", "rel")
	refused("/api/bookmark/track")
	assert.Equal(t, before, visible())
	assert.Empty(t, strings.TrimSpace(jjExec("log", "--no-graph", "-r", "divergent()", "-T", "commit_id")))

	// vis@origin's target is visible: set-to-remote puts vis there, not on the
	// tag. Read by function: after the fetch, the symbol vis is the tag.
	visTarget := commit(`remote_bookmarks(exact:"vis", exact:"origin")`)
	require.NotEqual(t, commit(`tags(exact:"vis")`), visTarget)
	jjExec("bookmark", "set", "vis", "-r", "@", "--allow-backwards")
	w = apiPost(t, srv, "/api/bookmark/set-to-remote", bookmarkRemoteRequest{Name: "vis", Remote: "origin"})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, visTarget, commit(`bookmarks(exact:"vis")`))
}

// A conflicted remote bookmark (two fetches at one operation, each seeing the
// branch elsewhere) has two targets: set-to-remote needs one, and refuses it
// by name (409) where jj's own failure was a 500; track still goes, and the
// local bookmark takes on the conflict. Not colocated: in a colocated repo
// jj 0.40's import of the git refs settles the conflict itself.
func TestIntegrationBookmarkRemoteTarget_Conflicted(t *testing.T) {
	t.Parallel()
	dir, remote := t.TempDir(), t.TempDir()
	run := func(cwd, name string, args ...string) string {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = cwd
		cmd.Env = append(os.Environ(), "JJ_CONFIG=", "NO_COLOR=1", "JJ_USER=Test User", "JJ_EMAIL=test@test",
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
			"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1") // no commit.gpgsign or hooks from the developer's config
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		require.NoError(t, err, "%s %v: %s%s", name, args, out, stderr.Bytes())
		return string(out)
	}
	run(remote, "git", "init", "-q", "-b", "main")
	run(remote, "git", "commit", "-q", "--allow-empty", "-m", "base")
	branchAt := func(msg string) { // cb on a new commit off main, each time
		run(remote, "git", "checkout", "-q", "-B", "cb", "main")
		run(remote, "git", "commit", "-q", "--allow-empty", "-m", msg)
	}
	branchAt("c1")
	run(dir, "jj", "git", "init", "--no-colocate")
	run(dir, "jj", "git", "remote", "add", "origin", remote)
	run(dir, "jj", "git", "fetch")
	op := strings.TrimSpace(run(dir, "jj", "op", "log", "--no-graph", "-n1", "-T", "id", "--ignore-working-copy"))
	branchAt("c2")
	run(dir, "jj", "git", "fetch")
	branchAt("c3")
	run(dir, "jj", "git", "fetch", "--at-op", op)
	targets := strings.Fields(run(dir, "jj", "log", "--no-graph", "-r", `remote_bookmarks(exact:"cb", exact:"origin")`, "-T", `commit_id ++ "\n"`))
	require.Len(t, targets, 2, "cb@origin is conflicted")

	srv := NewServer(runner.NewLocalRunner(dir), "")
	w := apiPost(t, srv, "/api/bookmark/set-to-remote", bookmarkRemoteRequest{Name: "cb", Remote: "origin"})
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	var resp map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, codeNotOneRevision, resp["code"])
	assert.Equal(t, "cb@origin is conflicted: it points to 2 commits, and the bookmark can be set to one only (a fetch from origin usually settles it)", resp["error"])
	w = apiPost(t, srv, "/api/bookmark/track", bookmarkRemoteRequest{Name: "cb", Remote: "origin"})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Contains(t, run(dir, "jj", "bookmark", "list", "cb", "--ignore-working-copy"), "conflicted")
}

// git push --change creates a push bookmark on the revision it names, and on a
// hidden commit that brings it back as one more copy of its change (jj 0.40,
// 0.48). The server refuses it before the push starts, for a commit id, a
// prefix of one and a change id's offset form, in either spelling of the flag.
func TestIntegrationGitPush_HiddenChange(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	remote := t.TempDir()
	out, err := exec.Command("git", "init", "-q", "--bare", remote).CombinedOutput()
	require.NoError(t, err, string(out))
	jjExec("git", "remote", "add", "origin", remote)
	writeFile(t, r.RepoDir, "a.txt", "a\n")
	jjExec("describe", "-m", "c")
	srv := NewServer(r, r.RepoDir)
	old := findRow(t, getLogRows(t, srv, ""), "c").Commit
	jjExec("describe", "-m", "c2")
	cur := findRow(t, getLogRows(t, srv, ""), "c2").Commit
	require.NotEqual(t, old.CommitId, cur.CommitId)
	bookmarks := func() string {
		return jjExec("bookmark", "list", "--all-remotes", "--ignore-working-copy", "-T", `name ++ "@" ++ remote ++ "\n"`)
	}
	before := bookmarks()

	for _, flags := range [][]string{
		{"--change", old.CommitId, "--remote", "origin"},
		{"--change=" + old.CommitId[:8]},
		{"--change", old.ChangeId + "/1"},
		{"--dry-run", "--change", cur.ChangeId, "--change", old.CommitId},
	} {
		w := apiPost(t, srv, "/api/git/push", gitFlagsRequest{Flags: flags})
		require.Equal(t, http.StatusConflict, w.Code, "%q: %s", flags, w.Body.String())
		var resp map[string]string
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Equal(t, codeHiddenRevision, resp["code"], "%q", flags)
	}
	// Nothing pushed, nothing came back.
	assert.Equal(t, before, bookmarks())
	assert.Empty(t, strings.TrimSpace(jjExec("log", "--no-graph", "-r", "divergent()", "-T", "commit_id")))

	// The current version, named by its commit id, still goes.
	w := apiPost(t, srv, "/api/git/push", gitFlagsRequest{Flags: []string{"--change", cur.CommitId, "--remote", "origin"}})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.NotContains(t, w.Body.String(), `"error"`)
	assert.Contains(t, bookmarks(), "push-"+cur.ChangeId+"@origin")
	assert.Empty(t, strings.TrimSpace(jjExec("log", "--no-graph", "-r", "divergent()", "-T", "commit_id")))
}

// A push whose client goes away (a tab closed or reloaded, `lightjj api`
// interrupted) runs to its end, and jj records it: the remote bookmark is
// where the push put it. Killed on the disconnect, jj left its git child to
// finish the push and recorded nothing, so the bookmark showed as not pushed
// (jj 0.40, 0.48). The remote's pre-receive hook holds the push until the
// server has seen the client go.
func TestIntegrationGitPush_ClientGone(t *testing.T) {
	t.Run("one command", func(t *testing.T) {
		testPushClientGone(t, func(changeID string) (string, []string) { return "push-" + changeID, []string{"--change", changeID} })
	})
	t.Run("after its dry run", func(t *testing.T) { // streamBookmarkPush
		testPushClientGone(t, func(string) (string, []string) { return "mine", []string{"--all"} })
	})
}

// testPushClientGone pushes with the flags that push returns, which put the
// bookmark it names on the remote.
func testPushClientGone(t *testing.T, push func(changeID string) (bookmark string, flags []string)) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	remote := t.TempDir()
	out, err := exec.Command("git", "init", "-q", "--bare", remote).CombinedOutput()
	require.NoError(t, err, string(out))
	gone := filepath.Join(t.TempDir(), "gone")
	hook := "#!/bin/sh\ni=0\nwhile [ ! -e '" + gone + "' ] && [ $i -lt 600 ]; do sleep 0.1; i=$((i+1)); done\n"
	require.NoError(t, os.WriteFile(filepath.Join(remote, "hooks", "pre-receive"), []byte(hook), 0o755))
	jjExec("git", "remote", "add", "origin", remote)
	writeFile(t, r.RepoDir, "a.txt", "a\n")
	jjExec("describe", "-m", "c")
	jjExec("bookmark", "create", "mine", "-r", "@")
	srv := NewServer(r, r.RepoDir)
	c := findRow(t, getLogRows(t, srv, ""), "c").Commit

	bookmark, flags := push(c.ChangeId)

	disconnected, served := make(chan struct{}), make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		defer close(served)
		stop := context.AfterFunc(req.Context(), func() { close(disconnected) })
		defer stop()
		srv.Mux.ServeHTTP(w, req)
	}))
	defer ts.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	body, err := json.Marshal(gitFlagsRequest{Flags: append(flags, "--remote", "origin")})
	require.NoError(t, err)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/api/git/push", bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	// jj's first line comes before git's push, which the hook holds.
	first, err := bufio.NewReader(resp.Body).ReadString('\n')
	require.NoError(t, err, first)
	require.Contains(t, first, `"line"`)
	cancel()
	resp.Body.Close()
	select {
	case <-disconnected:
	case <-time.After(30 * time.Second):
		t.Fatal("the server never saw the client go")
	}
	require.NoError(t, os.WriteFile(gone, nil, 0o644)) // let the push through
	select {
	case <-served:
	case <-time.After(60 * time.Second):
		t.Fatal("the push never finished")
	}

	pushed := strings.TrimSpace(jjExec("log", "--no-graph", "--ignore-working-copy",
		"-r", `remote_bookmarks(exact:"`+bookmark+`", exact:"origin")`, "-T", "commit_id"))
	assert.True(t, pushed != "" && strings.HasPrefix(pushed, c.CommitId), "jj recorded the push: %q, want %s", pushed, c.CommitId)
	assert.Contains(t, jjExec("op", "log", "--no-graph", "--ignore-working-copy", "-n", "1", "-T", "description"), "push")
}

// The app's own way to the hidden-commit refusal: it pushes a divergent row
// by commit id (effectiveId), and @ is on that copy with an edit not yet
// snapshotted. The commit id the log showed is @'s before the snapshot, which
// the check's own snapshot hides, so the push is refused rather than putting
// a push bookmark on that commit and bringing it back as a third copy
// (jj 0.40, 0.48). With the log reloaded, the new commit id goes.
func TestIntegrationGitPush_DivergentWorkingCopyEdited(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	remote := t.TempDir()
	out, err := exec.Command("git", "init", "-q", "--bare", remote).CombinedOutput()
	require.NoError(t, err, string(out))
	jjExec("git", "remote", "add", "origin", remote)
	writeFile(t, r.RepoDir, "a.txt", "a\n")
	jjExec("describe", "-m", "c")
	old := strings.TrimSpace(jjExec("log", "--no-graph", "-r", "@", "-T", "commit_id"))
	jjExec("describe", "-m", "c2")
	jjExec("edit", old) // revives it: two visible copies of one change, @ on the first
	divergent := func() []string {
		return strings.Fields(jjExec("log", "--no-graph", "--ignore-working-copy", "-r", "divergent()", "-T", `commit_id ++ "\n"`))
	}
	require.Len(t, divergent(), 2)

	srv := NewServer(r, r.RepoDir)
	writeFile(t, r.RepoDir, "a.txt", "edited\n") // not snapshotted: the log reads with --ignore-working-copy
	var wc jj.Commit
	for _, row := range getLogRows(t, srv, "") {
		if row.Commit.IsWorkingCopy {
			wc = row.Commit
		}
	}
	require.True(t, wc.Divergent, "@ is a divergent copy")
	require.True(t, strings.HasPrefix(old, wc.CommitId), "the log shows @ before the snapshot")
	bookmarks := func() string {
		return jjExec("bookmark", "list", "--all-remotes", "--ignore-working-copy", "-T", `name ++ "@" ++ remote ++ "\n"`)
	}
	before := bookmarks()

	w := apiPost(t, srv, "/api/git/push", gitFlagsRequest{Flags: []string{"--change", wc.CommitId, "--remote", "origin"}})
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	var resp map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, codeHiddenRevision, resp["code"])
	assert.Contains(t, resp["error"], wc.CommitId)
	// Nothing pushed, and still two copies: the snapshot replaced @'s commit.
	assert.Equal(t, before, bookmarks())
	copies := divergent()
	assert.Len(t, copies, 2)
	assert.NotContains(t, copies, old)

	// The log, reloaded, shows @'s new commit id, and that one goes.
	var cur jj.Commit
	for _, row := range getLogRows(t, srv, "") {
		if row.Commit.IsWorkingCopy {
			cur = row.Commit
		}
	}
	require.NotEqual(t, wc.CommitId, cur.CommitId)
	w = apiPost(t, srv, "/api/git/push", gitFlagsRequest{Flags: []string{"--change", cur.CommitId, "--remote", "origin"}})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.NotContains(t, w.Body.String(), `"error"`)
	assert.Contains(t, bookmarks(), "push-"+cur.ChangeId+"@origin")
	assert.Len(t, divergent(), 2)
}

func TestIntegrationRebase(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	// Create a chain: root → A → B (@)
	writeFile(t, r.RepoDir, "a.txt", "a")
	jjExec("describe", "-m", "commit A")
	jjExec("new")
	writeFile(t, r.RepoDir, "b.txt", "b")
	jjExec("describe", "-m", "commit B")

	srv := NewServer(r, "")
	rows := getLogRows(t, srv, "")
	commitB := findRow(t, rows, "commit B")

	// Rebase B directly onto root (skip A).
	w := apiPost(t, srv, "/api/rebase", map[string]any{
		"revisions":   []string{commitB.Commit.ChangeId},
		"destination": "root()",
		"source_mode": "-r",
		"target_mode": "-d",
	})
	require.Equal(t, http.StatusOK, w.Code)

	// After rebase, B's parent should be root, not A.
	// Use revset=all() because A may fall outside the default log revset.
	rows = getLogRows(t, srv, "revset=all()")
	b := findRow(t, rows, "commit B")
	a := findRow(t, rows, "commit A")
	// B should still be the working copy.
	assert.True(t, b.Commit.IsWorkingCopy)
	// A should still exist but not be B's parent — they're now siblings.
	assert.NotEmpty(t, a.Commit.ChangeId)
}

// Megamerge edit-parents: `destinations` rewrites a commit's parent set in
// place. Build two siblings A and B off root (bookmarked for stable reference),
// a leaf C on A, then rebase C onto {A, B} — C becomes a 2-parent merge.
func TestIntegrationRebaseDestinations(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	// root → A (a.txt), bookmarked ba
	writeFile(t, r.RepoDir, "a.txt", "a")
	jjExec("describe", "-m", "commit A")
	jjExec("bookmark", "create", "ba", "-r", "@")
	// root → B (b.txt) — sibling of A, bookmarked bb
	jjExec("new", "root()")
	writeFile(t, r.RepoDir, "b.txt", "b")
	jjExec("describe", "-m", "commit B")
	jjExec("bookmark", "create", "bb", "-r", "@")
	// A → C (c.txt), the commit whose parents we'll edit
	jjExec("new", "ba")
	writeFile(t, r.RepoDir, "c.txt", "c")
	jjExec("describe", "-m", "commit C")

	srv := NewServer(r, "")
	rows := getLogRows(t, srv, "revset=all()")
	commitA := findRow(t, rows, "commit A")
	commitB := findRow(t, rows, "commit B")
	commitC := findRow(t, rows, "commit C")

	w := apiPost(t, srv, "/api/rebase", map[string]any{
		"revisions":    []string{commitC.Commit.ChangeId},
		"destinations": []string{commitA.Commit.ChangeId, commitB.Commit.ChangeId},
	})
	require.Equal(t, http.StatusOK, w.Code)

	// C is now a merge of A and B — both parents present.
	rows = getLogRows(t, srv, "revset=all()")
	c := findRow(t, rows, "commit C")
	assert.Len(t, c.Commit.ParentIds, 2, "C should have two parents after megamerge")
}

func TestIntegrationSquash(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	// Create: root → parent (file a.txt) → child (file b.txt, @)
	writeFile(t, r.RepoDir, "a.txt", "aaa")
	jjExec("describe", "-m", "parent with a")
	jjExec("new")
	writeFile(t, r.RepoDir, "b.txt", "bbb")
	jjExec("describe", "-m", "child with b")

	srv := NewServer(r, "")
	rows := getLogRows(t, srv, "")
	child := findRow(t, rows, "child with b")
	parent := findRow(t, rows, "parent with a")

	w := apiPost(t, srv, "/api/squash", map[string]any{
		"revisions":   []string{child.Commit.ChangeId},
		"destination": parent.Commit.ChangeId,
	})
	require.Equal(t, http.StatusOK, w.Code)

	// After squash, the parent should contain both files.
	gw := apiGet(t, srv, fmt.Sprintf("/api/files?revision=%s", parent.Commit.ChangeId))
	var files []jj.FileChange
	require.NoError(t, json.Unmarshal(gw.Body.Bytes(), &files))

	byPath := map[string]jj.FileChange{}
	for _, f := range files {
		byPath[f.Path] = f
	}
	assert.Contains(t, byPath, "a.txt", "parent should still have a.txt")
	assert.Contains(t, byPath, "b.txt", "parent should now have squashed b.txt")
}

// Several checked revisions where one is a merge and only one of its parents is
// checked, by the revsets the frontend composes (multiRevset, enterSquashMode).
// jj diffs the range (it refuses connected(X), which has a gap), nothing lies between the
// two, and squashing them moves their own files and leaves the other parent, and
// what is built on the merge, as they were.
func TestIntegrationSquash_MergeWithOneParent(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	writeFile(t, r.RepoDir, "base.txt", "base")
	jjExec("describe", "-m", "base")
	jjExec("bookmark", "create", "base", "-r", "@")
	for _, side := range []string{"a", "b"} {
		jjExec("new", "base", "-m", "side "+side)
		writeFile(t, r.RepoDir, side+".txt", side)
		jjExec("bookmark", "create", side, "-r", "@")
	}
	jjExec("new", "a", "b", "-m", "merge")
	writeFile(t, r.RepoDir, "m.txt", "m")
	jjExec("new", "-m", "top")
	jjExec("status") // snapshots

	srv := NewServer(r, "")
	rows := getLogRows(t, srv, "")
	id := func(desc string) string { return findRow(t, rows, desc).Commit.CommitId }
	paths := func(revset string) []string {
		var files []jj.FileChange
		w := apiGet(t, srv, "/api/files?revision="+url.QueryEscape(revset))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &files))
		got := []string{}
		for _, f := range files {
			got = append(got, f.Path)
		}
		slices.Sort(got)
		return got
	}
	x := "commit_id(" + id("merge") + ")|commit_id(" + id("side a") + ")"
	span := "roots(" + x + ")-..heads(" + x + ")"

	apiGet(t, srv, "/api/diff?revision="+url.QueryEscape(span)) // jj takes it
	assert.Len(t, getLogRows(t, srv, "revset="+url.QueryEscape(span)), 3, "the range takes in side b")
	assert.Empty(t, getLogRows(t, srv, "revset="+url.QueryEscape("connected("+x+") ~ ("+x+")")))
	assert.Equal(t, []string{"a.txt", "m.txt"}, paths(x))

	treeBefore := jjExec("file", "list", "-r", "@")
	w := apiPost(t, srv, "/api/squash", map[string]any{
		"revisions":   []string{findRow(t, rows, "merge").Commit.ChangeId, findRow(t, rows, "side a").Commit.ChangeId},
		"destination": findRow(t, rows, "base").Commit.ChangeId,
	})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	after := getLogRows(t, srv, "")
	assert.Equal(t, []string{"a.txt", "base.txt", "m.txt"}, paths(findRow(t, after, "base").Commit.CommitId))
	assert.Equal(t, []string{"b.txt"}, paths(findRow(t, after, "side b").Commit.CommitId))
	assert.Equal(t, treeBefore, jjExec("file", "list", "-r", "@"))
	for _, row := range after {
		assert.NotContains(t, []string{"merge", "side a"}, row.Description)
		assert.False(t, row.Commit.Divergent)
	}
}

// Squashing some files of several revisions, where jj can leave everything above
// on the old copies: refused before anything changes, exactly in that shape
// (jj.SquashLeavesOldCopies), and the way the refusal names works. Every other
// squash goes, with nothing divergent and the working copy's files as they were.
func TestIntegrationSquash_PartOfRevisionAndChild(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	// base ─ a ─ b ─ m ─ empty ─ n ─ merge ─ last (@), and side: base ─ side ─ merge.
	for i, rev := range []struct{ name, parents, files string }{
		{"base", "", "base1"}, {"side", "base", "side1"}, {"a", "base", "a1 a2"}, {"b", "a", "b1 b2"},
		{"m", "b", "m1 m2"}, {"empty", "m", ""}, {"n", "empty", "n1 n2"}, {"merge", "n side", "merge1 merge2"}, {"last", "merge", "last1"},
	} {
		if i > 0 {
			jjExec(append([]string{"new"}, strings.Fields(rev.parents)...)...)
		}
		jjExec("describe", "-m", rev.name)
		for _, f := range strings.Fields(rev.files) {
			writeFile(t, r.RepoDir, f, f)
		}
		jjExec("bookmark", "create", rev.name, "-r", "@")
	}
	jjExec("status") // snapshots

	for _, tt := range []struct {
		name, from, into, files string
		emptied                 string // what the refusal names; "" = the squash goes
	}{
		{"a revision and its child into the parent", "b m", "a", "b2 m1 m2", "m"},
		{"into an ancestor further down", "b m", "base", "b2 m1 m2", "m"},
		{"several emptied in a row", "b m empty n", "a", "b2 m1 m2 n1 n2", "n empty m"},
		{"a child that was empty already", "m empty", "b", "m1", "empty"},
		{"a merge and one of its parents", "n merge", "empty", "n1 merge1 merge2", "merge"},
		{"one further down emptied too", "a b m", "base", "a1 a2 b1 m1 m2", "m"}, // a is kept with m
		{"into another branch, over another source", "a b m", "side", "a1 b1 m1 m2", "m"},
		{"into a descendant, over another source", "a b m", "n", "a1 b1 m1 m2", "m"},

		{"into another branch", "b m", "side", "b2 m1 m2", ""},
		{"into a descendant", "b m", "n", "b2 m1 m2", ""},
		{"the parent changes nothing", "b m", "a", "m1 m2", ""},
		{"the parent is emptied, the child isn't", "b m", "a", "b1 b2 m1", ""},
		{"none emptied", "b m", "a", "b1 m1", ""},
		{"an unchecked revision between", "b empty", "a", "b1", ""},
		{"nothing above", "merge last", "n", "merge1 last1", ""},
		{"whole revisions", "b m", "a", "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			require.NoError(t, os.CopyFS(dir, os.DirFS(r.RepoDir)))
			run := runner.NewLocalRunner(dir)
			srv := NewServer(run, "")
			log := func() map[string]jj.Commit { // by description
				got := map[string]jj.Commit{}
				for _, row := range getLogRows(t, srv, "revset="+url.QueryEscape("all()")) {
					assert.False(t, row.Commit.Divergent, "%s is divergent", row.Description)
					got[row.Description] = row.Commit
				}
				return got
			}
			before := log()
			ids := func(names string) (ids []string) {
				for _, name := range strings.Fields(names) {
					ids = append(ids, before[name].ChangeId)
				}
				return ids
			}
			sameFiles := func() {
				t.Helper()
				out, err := run.Run(t.Context(), []string{"diff", "--summary", "--from", before["last"].CommitId, "--to", "@"})
				require.NoError(t, err)
				assert.Empty(t, string(out), "the working copy's files changed")
			}
			req := squashRequest{Revisions: ids(tt.from), Destination: before[tt.into].ChangeId, Files: strings.Fields(tt.files)}

			w := apiPost(t, srv, "/api/squash", req)
			if tt.emptied == "" {
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				assert.NotEqual(t, before[tt.into].CommitId, log()[tt.into].CommitId)
				sameFiles()
				return
			}
			require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
			assert.Contains(t, w.Body.String(), codeSquashSplits)
			short := ids(tt.emptied)
			for i := range short {
				short[i] = short[i][:8]
			}
			assert.Contains(t, w.Body.String(), "would empty "+strings.Join(short, ", ")+" but")
			assert.Equal(t, before, log(), "a refusal changes nothing")

			// What the refusal says to do, and undo of each step.
			req.KeepEmptied = true
			w = apiPost(t, srv, "/api/squash", req)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			kept := log()
			sameFiles()
			var empty []string
			for _, name := range strings.Fields(tt.from) {
				if kept[name].Empty {
					empty = append(empty, kept[name].ChangeId)
				}
			}
			assert.Subset(t, empty, ids(tt.emptied))
			w = apiPost(t, srv, "/api/abandon", abandonRequest{Revisions: empty})
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			after := log()
			assert.Len(t, after, len(before)-len(empty))
			for _, name := range strings.Fields(tt.from) {
				assert.False(t, after[name].Empty, "%s is left empty", name)
			}
			sameFiles()
			for _, want := range []map[string]jj.Commit{kept, before} {
				w = apiPost(t, srv, "/api/undo", nil)
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				assert.Equal(t, want, log())
			}

			// The shape is refused because jj gets it wrong. Not a failure once a
			// jj doesn't: then checkSquashSplit can go when MinVersion reaches it.
			// In a copy of its own: jj refuses to write a commit it wrote within
			// the same second and undid.
			dir = t.TempDir()
			require.NoError(t, os.CopyFS(dir, os.DirFS(r.RepoDir)))
			raw := runner.NewLocalRunner(dir)
			_, err := raw.Run(t.Context(), jj.Squash(jj.FromIDs(req.Revisions), req.Destination, req.Files, false, false, ""))
			require.NoError(t, err)
			out, err := raw.Run(t.Context(), []string{"log", "--no-graph", "-r", "divergent()", "-T", `"x"`})
			require.NoError(t, err)
			if len(out) == 0 {
				t.Log("this jj squashes it correctly: checkSquashSplit isn't needed for it")
			}
		})
	}
}

// More files than one argument holds (128 KiB on Linux): the look at the squash
// still tells the two shapes apart, and the squash runs.
func TestIntegrationSquash_ManyFilesOfTwoRevisions(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	// base ─ a ─ b ─ top (@); all but one file of a, all of b.
	var files []string
	jjExec("describe", "-m", "base")
	for _, rev := range []string{"a", "b"} {
		jjExec("new", "-m", rev)
		require.NoError(t, os.MkdirAll(filepath.Join(r.RepoDir, rev), 0o755))
		for i := range 1300 {
			f := fmt.Sprintf("%s/%060d", rev, i)
			writeFile(t, r.RepoDir, f, f)
			files = append(files, f)
		}
	}
	jjExec("new", "-m", "top")
	srv := NewServer(r, "")
	ids := map[string]string{}
	for _, row := range getLogRows(t, srv, "revset="+url.QueryEscape("all()")) {
		ids[row.Description] = row.Commit.ChangeId
	}
	req := squashRequest{Revisions: []string{ids["a"], ids["b"]}, Destination: ids["base"], Files: files[1:]}
	w := apiPost(t, srv, "/api/squash", req)
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "would empty "+ids["b"][:8]+" but")

	req.Files = files[:len(files)-1] // b keeps one: nothing to refuse
	w = apiPost(t, srv, "/api/squash", req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
}

// A description that opens with a "- " bullet must survive every path that
// hands it to jj as an option value; as a separate argument jj's parser reads
// it as an option and refuses the whole command.
func TestIntegration_MessagesStartingWithDash(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	writeFile(t, r.RepoDir, "a.txt", "aaa")
	srv := NewServer(r, "")
	w := apiPost(t, srv, "/api/commit", map[string]any{"message": "- fix typo\n- add test"})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	gw := apiGet(t, srv, "/api/description?revision=@-")
	var resp map[string]string
	require.NoError(t, json.Unmarshal(gw.Body.Bytes(), &resp))
	assert.Equal(t, "- fix typo\n- add test\n", resp["description"])

	// Squash in "source" mode passes the source's description as the message.
	writeFile(t, r.RepoDir, "b.txt", "bbb")
	jjExec("describe", "--message=- child bullet") // the same trap as the code under test
	rows := getLogRows(t, srv, "")
	child := findRow(t, rows, "- child bullet")
	parent := findRow(t, rows, "- fix typo")
	w = apiPost(t, srv, "/api/squash", map[string]any{
		"revisions":        []string{child.Commit.ChangeId},
		"destination":      parent.Commit.ChangeId,
		"description_mode": "source",
	})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	gw = apiGet(t, srv, "/api/description?revision="+parent.Commit.ChangeId)
	require.NoError(t, json.Unmarshal(gw.Body.Bytes(), &resp))
	assert.Equal(t, "- child bullet\n", resp["description"])
}

func TestIntegrationUndo(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	jjExec("describe", "-m", "original description")

	srv := NewServer(r, "")

	// Mutate: re-describe.
	w := apiPost(t, srv, "/api/describe", map[string]any{
		"revision":    "@",
		"description": "changed description",
	})
	require.Equal(t, http.StatusOK, w.Code)

	// Undo.
	w = apiPost(t, srv, "/api/undo", map[string]any{})
	require.Equal(t, http.StatusOK, w.Code)

	// Description should be back to original.
	gw := apiGet(t, srv, "/api/description?revision=@")
	var resp map[string]string
	require.NoError(t, json.Unmarshal(gw.Body.Bytes(), &resp))
	assert.Equal(t, "original description\n", resp["description"])
}

// lightjj snapshots a background workspace tab now and then, and an agent may
// run jj there: either leaves the newest operation in another workspace. `u`
// then undid that snapshot on jj 0.40, reporting success with the user's own
// action still in place, and jj 0.48 refused with a hint about flags lightjj
// can't pass. It must refuse, by name, on both, and touch neither workspace.
func TestIntegrationUndo_OtherWorkspaceOperation(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()
	jjExec("describe", "-m", "original description")
	twoDir := filepath.Join(t.TempDir(), "two")
	jjExec("workspace", "add", "--name", "two", twoDir)

	srv := NewServer(r, r.RepoDir)
	w := apiPost(t, srv, "/api/describe", map[string]any{"revision": "@", "description": "changed description"})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	// The other tab's snapshot of an agent's edit, as lightjj takes it.
	writeFile(t, twoDir, "agent.txt", "agent's work")
	other := NewServer(runner.NewLocalRunner(twoDir), twoDir)
	require.Equal(t, http.StatusOK, apiPost(t, other, "/api/snapshot", map[string]any{}).Code)

	w = apiPost(t, srv, "/api/undo", map[string]any{})
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), codeUndoOtherWorkspace)
	assert.Contains(t, w.Body.String(), `workspace \"two\"`)

	desc := map[string]string{}
	require.NoError(t, json.Unmarshal(apiGet(t, srv, "/api/description?revision=@").Body.Bytes(), &desc))
	assert.Equal(t, "changed description\n", desc["description"], "nothing was undone")
	got, err := os.ReadFile(filepath.Join(twoDir, "agent.txt"))
	require.NoError(t, err)
	assert.Equal(t, "agent's work", string(got))

	// Its own tab refuses it too: a snapshot of edits made outside lightjj.
	w = apiPost(t, other, "/api/undo", map[string]any{})
	require.Equal(t, http.StatusConflict, w.Code, "a snapshot, so refused there too: %s", w.Body.String())
	assert.Contains(t, w.Body.String(), codeUndoSnapshot)
}

// Files edited since the last operation are a snapshot `jj undo` takes and then
// undoes, on every jj version: `u` took the edits off disk and left the action
// it was pressed for in place. It must refuse and leave the files alone.
func TestIntegrationUndo_FileEditsSinceLastOperation(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()
	jjExec("describe", "-m", "original description")

	srv := NewServer(r, r.RepoDir)
	w := apiPost(t, srv, "/api/describe", map[string]any{"revision": "@", "description": "changed description"})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	writeFile(t, r.RepoDir, "edit.txt", "unsaved to jj") // no snapshot yet
	w = apiPost(t, srv, "/api/undo", map[string]any{})
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), codeUndoSnapshot)

	got, err := os.ReadFile(filepath.Join(r.RepoDir, "edit.txt"))
	require.NoError(t, err, "the edit must stay on disk")
	assert.Equal(t, "unsaved to jj", string(got))
	desc := map[string]string{}
	require.NoError(t, json.Unmarshal(apiGet(t, srv, "/api/description?revision=@").Body.Bytes(), &desc))
	assert.Equal(t, "changed description\n", desc["description"])
}

// saveAt saves path in lightjj as the UI does: bound to @'s change.
func saveAt(t *testing.T, srv *Server, jjExec func(args ...string) string, path, content string) {
	t.Helper()
	change := strings.TrimSpace(jjExec("log", "--ignore-working-copy", "--no-graph", "-r", "@", "-T", "change_id.short()"))
	w := apiPost(t, srv, "/api/file-write", map[string]any{"path": path, "content": content, "expect_change_id": change})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
}

// A save made in lightjj (the file editor, a conflict resolution) is recorded
// as a snapshot too, but it is the user's action: `u` undoes it, one save per
// press, while a snapshot of an edit made outside is still refused.
func TestIntegrationUndo_SaveInLightjj(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()
	writeFile(t, r.RepoDir, "f.txt", "v1")
	jjExec("describe", "-m", "base")

	srv := NewServer(r, r.RepoDir)
	saveAt(t, srv, jjExec, "f.txt", "v2")
	saveAt(t, srv, jjExec, "f.txt", "v3")
	for _, want := range []string{"v2", "v1"} {
		w := apiPost(t, srv, "/api/undo", map[string]any{})
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		got, err := os.ReadFile(filepath.Join(r.RepoDir, "f.txt"))
		require.NoError(t, err)
		assert.Equal(t, want, string(got))
	}

	saveAt(t, srv, jjExec, "f.txt", "saved")
	writeFile(t, r.RepoDir, "other.txt", "edited outside")
	w := apiPost(t, srv, "/api/undo", map[string]any{})
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "this working copy")
}

// Save with nothing changed (Save on a clean buffer, Ctrl/Cmd+S) records no
// operation. The newest one is then whatever came before it, here a snapshot
// of edits made outside lightjj, and `u` must not take that for the save:
// it would delete outside.txt.
func TestIntegrationUndo_UnchangedSaveAfterOutsideEdit(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()
	writeFile(t, r.RepoDir, "f.txt", "v1")
	jjExec("describe", "-m", "base")

	srv := NewServer(r, r.RepoDir)
	writeFile(t, r.RepoDir, "outside.txt", "edited outside")
	require.Equal(t, http.StatusOK, apiPost(t, srv, "/api/snapshot", map[string]any{}).Code) // the snapshot loop's tick
	saveAt(t, srv, jjExec, "f.txt", "v1")                                                    // same bytes

	w := apiPost(t, srv, "/api/undo", map[string]any{})
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), codeUndoSnapshot)
	_, err := os.Stat(filepath.Join(r.RepoDir, "outside.txt"))
	assert.NoError(t, err, "the outside edit must stay on disk")
}

// Repeated undo walks back through this workspace's own operations, as
// `jj undo` does, and names each one it undid.
func TestIntegrationUndo_Repeated(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()
	jjExec("describe", "-m", "first")

	srv := NewServer(r, r.RepoDir)
	for _, d := range []string{"second", "third"} {
		w := apiPost(t, srv, "/api/describe", map[string]any{"revision": "@", "description": d})
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	}
	for _, want := range []string{"second", "first"} {
		w := apiPost(t, srv, "/api/undo", map[string]any{})
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var resp map[string]string
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		assert.Contains(t, resp["undone"], "describe commit")
		desc := map[string]string{}
		require.NoError(t, json.Unmarshal(apiGet(t, srv, "/api/description?revision=@").Body.Bytes(), &desc))
		assert.Equal(t, want+"\n", desc["description"])
	}
}

// ---------------------------------------------------------------------------
// Bookmark mutation tests
// ---------------------------------------------------------------------------

// A remote's name reaches jj as a pattern (bookmark track/untrack --remote,
// git fetch --remote), and newer jj lists it quoted when it isn't a plain
// symbol. Neither may change which remote is meant: `a|b` is one remote here,
// not remotes a and b.
func TestIntegration_RemoteNamesAreLiteral(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	src := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"commit", "-q", "--allow-empty", "-m", "remote tip"},
	} {
		cmd := exec.Command("git", append([]string{"-C", src, "-c", "user.name=T", "-c", "user.email=t@t"}, args...)...)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	for _, name := range []string{"a", "b", "a|b"} {
		jjExec("git", "remote", "add", name, src)
	}
	srv := NewServer(r, "")

	var remotes remotesResponse
	require.NoError(t, json.Unmarshal(apiGet(t, srv, "/api/remotes").Body.Bytes(), &remotes))
	assert.ElementsMatch(t, []string{"a", "b", "a|b"}, remotes.Remotes)

	// main@<remote> → tracked, for every remote main exists on.
	mainRemotes := func() map[string]bool {
		t.Helper()
		got := map[string]bool{}
		for _, rm := range findBookmark(t, getBookmarks(t, srv), "main").Remotes {
			got[rm.Remote] = rm.Tracked
		}
		return got
	}

	// GitModal's "Fetch from a|b only".
	w := apiPost(t, srv, "/api/git/fetch", map[string]any{"flags": []string{"--remote", `exact:"a|b"`}})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, map[string]bool{"a|b": false}, mainRemotes())

	jjExec("git", "fetch", "--all-remotes")
	require.Equal(t, map[string]bool{"a": false, "b": false, "a|b": false}, mainRemotes())

	w = apiPost(t, srv, "/api/bookmark/track", map[string]any{"name": "main", "remote": "a|b"})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, map[string]bool{"a": false, "b": false, "a|b": true}, mainRemotes())

	jjExec("bookmark", "track", "main", "--remote", `exact:"a"`)
	jjExec("bookmark", "track", "main", "--remote", `exact:"b"`)
	w = apiPost(t, srv, "/api/bookmark/untrack", map[string]any{"name": "main", "remote": "a|b"})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, map[string]bool{"a": true, "b": true, "a|b": false}, mainRemotes())
}

func TestIntegrationBookmarkSet(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	writeFile(t, r.RepoDir, "f.txt", "x")
	jjExec("describe", "-m", "target")

	srv := NewServer(r, "")
	w := apiPost(t, srv, "/api/bookmark/set", map[string]any{
		"revision": "@",
		"name":     "test-bm",
	})
	require.Equal(t, http.StatusOK, w.Code)

	b := findBookmark(t, getBookmarks(t, srv), "test-bm")
	assert.NotEmpty(t, b.CommitId)
}

func TestIntegrationBookmarkDelete(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	jjExec("describe", "-m", "target")
	jjExec("bookmark", "set", "to-delete")

	srv := NewServer(r, "")
	// Verify it exists first.
	assert.True(t, hasBookmark(getBookmarks(t, srv), "to-delete"))

	w := apiPost(t, srv, "/api/bookmark/delete", map[string]any{
		"name": "to-delete",
	})
	require.Equal(t, http.StatusOK, w.Code)

	assert.False(t, hasBookmark(getBookmarks(t, srv), "to-delete"),
		"bookmark should be deleted")
}

func TestIntegrationBookmarkMove(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	// Create two commits, set bookmark on the first.
	writeFile(t, r.RepoDir, "a.txt", "a")
	jjExec("describe", "-m", "commit A")
	jjExec("bookmark", "set", "movable")
	jjExec("new")
	writeFile(t, r.RepoDir, "b.txt", "b")
	jjExec("describe", "-m", "commit B")

	srv := NewServer(r, "")
	rows := getLogRows(t, srv, "")
	commitB := findRow(t, rows, "commit B")

	// Move bookmark to commit B.
	w := apiPost(t, srv, "/api/bookmark/move", map[string]any{
		"revision": commitB.Commit.ChangeId,
		"name":     "movable",
	})
	require.Equal(t, http.StatusOK, w.Code)

	// Verify bookmark is now on commit B.
	b := findBookmark(t, getBookmarks(t, srv), "movable")
	// The bookmark's commit should match B's commit.
	assert.True(t, strings.HasPrefix(commitB.Commit.CommitId, b.CommitId) ||
		strings.HasPrefix(b.CommitId, commitB.Commit.CommitId),
		"bookmark should point to commit B (got %s, want prefix of %s)",
		b.CommitId, commitB.Commit.CommitId)
}

// Enter in the bookmark modal is an unconditional move: backwards and sideways
// too. jj up to 0.47 refuses that without --allow-backwards; jj 0.48+ allows it
// with a warning and treats the flag as a no-op. Same result on every version.
func TestIntegrationBookmarkMoveBackwards(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	writeFile(t, r.RepoDir, "a.txt", "a")
	jjExec("describe", "-m", "commit A")
	jjExec("new", "-m", "commit B")
	jjExec("bookmark", "set", "movable", "-r", "@")

	srv := NewServer(r, "")
	commitA := findRow(t, getLogRows(t, srv, ""), "commit A")

	w := apiPost(t, srv, "/api/bookmark/move", map[string]any{
		"revision": commitA.Commit.ChangeId,
		"name":     "movable",
	})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	b := findBookmark(t, getBookmarks(t, srv), "movable")
	assert.True(t, strings.HasPrefix(commitA.Commit.CommitId, b.CommitId) ||
		strings.HasPrefix(b.CommitId, commitA.Commit.CommitId),
		"bookmark should point to commit A (got %s, want prefix of %s)",
		b.CommitId, commitA.Commit.CommitId)
}

// "Set bookmark here" on an existing bookmark moves it to the revision, as
// the picker's "move → here" says, backwards and sideways included: jj ≤0.47
// refused both without --allow-backwards ("Refusing to move bookmark
// backwards or sideways"), while 0.48 moved it.
func TestIntegrationBookmarkSetBackwardsAndSideways(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	writeFile(t, r.RepoDir, "a.txt", "a")
	jjExec("describe", "-m", "commit A")
	jjExec("new", "-m", "commit B")
	jjExec("bookmark", "set", "movable", "-r", "@")
	jjExec("new", "description(substring:\"commit A\")", "-m", "commit C")

	srv := NewServer(r, "")
	rows := getLogRows(t, srv, "revset=all()")
	for _, target := range []string{"commit A", "commit C"} { // backwards, then sideways
		row := findRow(t, rows, target)
		w := apiPost(t, srv, "/api/bookmark/set", map[string]any{
			"revision": row.Commit.ChangeId,
			"name":     "movable",
		})
		require.Equal(t, http.StatusOK, w.Code, "%s: %s", target, w.Body.String())
		b := findBookmark(t, getBookmarks(t, srv), "movable")
		assert.True(t, strings.HasPrefix(row.Commit.CommitId, b.CommitId) ||
			strings.HasPrefix(b.CommitId, row.Commit.CommitId),
			"bookmark should point to %s (got %s, want %s)", target, b.CommitId, row.Commit.CommitId)
	}
}

func TestIntegrationBookmarkForget(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	jjExec("describe", "-m", "target")
	jjExec("bookmark", "set", "forgettable")

	srv := NewServer(r, "")
	assert.True(t, hasBookmark(getBookmarks(t, srv), "forgettable"))

	w := apiPost(t, srv, "/api/bookmark/forget", map[string]any{
		"name": "forgettable",
	})
	require.Equal(t, http.StatusOK, w.Code)

	assert.False(t, hasBookmark(getBookmarks(t, srv), "forgettable"),
		"bookmark should be forgotten")
}

// The Branches view's Forget on a row with no local bookmark: one only on a
// remote (untracked), and one deleted locally whose deletion is not pushed
// yet (tracked). A plain forget leaves the first as it was ("Nothing
// changed.", exit 0) and only untracks the second; include_remotes forgets
// both remote bookmarks.
func TestIntegrationBookmarkForget_RemoteOnly(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()
	src := t.TempDir()
	for _, args := range [][]string{
		{"init", "-q", "-b", "theirs"},
		{"commit", "-q", "--allow-empty", "-m", "remote tip"},
	} {
		out, err := exec.Command("git", append([]string{"-C", src, "-c", "user.name=T", "-c", "user.email=t@t"}, args...)...).CombinedOutput()
		require.NoError(t, err, string(out))
	}
	jjExec("git", "remote", "add", "origin", src)
	jjExec("git", "fetch")
	jjExec("describe", "-m", "mine")
	jjExec("bookmark", "create", "old", "-r", "@")
	jjExec("git", "push", "--bookmark", "old")
	jjExec("bookmark", "delete", "old")
	srv := NewServer(r, "")
	for _, name := range []string{"theirs", "old"} {
		b := findBookmark(t, getBookmarks(t, srv), name)
		require.Nil(t, b.Local, name)
		require.Len(t, b.Remotes, 1, name)
	}

	for _, name := range []string{"theirs", "old"} {
		w := apiPost(t, srv, "/api/bookmark/forget", bookmarkForgetRequest{Name: name, IncludeRemotes: true})
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.False(t, hasBookmark(getBookmarks(t, srv), name), "%s should be forgotten", name)
	}
}

// ---------------------------------------------------------------------------
// User journey tests — multi-step workflows
// ---------------------------------------------------------------------------

// TestJourneyFeatureBranch exercises the typical feature branch workflow:
// new → write files → describe → set bookmark → verify everything in log.
func TestJourneyFeatureBranch(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	// Start with a base commit.
	writeFile(t, r.RepoDir, "README.md", "# project")
	jjExec("describe", "-m", "initial setup")

	srv := NewServer(r, "")

	// 1. Create new change.
	w := apiPost(t, srv, "/api/new", map[string]any{
		"revisions": []string{"@"},
	})
	require.Equal(t, http.StatusOK, w.Code)

	// 2. Write files (simulate user editing), then describe via API.
	writeFile(t, r.RepoDir, "feature.go", "package feature\n\nfunc Do() {}\n")
	writeFile(t, r.RepoDir, "feature_test.go", "package feature\n\nfunc TestDo() {}\n")

	w = apiPost(t, srv, "/api/describe", map[string]any{
		"revision":    "@",
		"description": "add feature module",
	})
	require.Equal(t, http.StatusOK, w.Code)

	// 3. Set bookmark.
	w = apiPost(t, srv, "/api/bookmark/set", map[string]any{
		"revision": "@",
		"name":     "feature-branch",
	})
	require.Equal(t, http.StatusOK, w.Code)

	// 4. Verify the full picture.
	rows := getLogRows(t, srv, "")
	wc := rows[0]
	assert.True(t, wc.Commit.IsWorkingCopy)
	assert.Equal(t, "add feature module", wc.Description)
	assert.Contains(t, wc.Bookmarks, parser.LocalRef{Name: "feature-branch"})

	// Files should show the two new files.
	gw := apiGet(t, srv, "/api/files?revision=@")
	var files []jj.FileChange
	require.NoError(t, json.Unmarshal(gw.Body.Bytes(), &files))
	assert.Len(t, files, 2)

	// Diff should contain the function.
	gw = apiGet(t, srv, "/api/diff?revision=@")
	var diffResp map[string]string
	require.NoError(t, json.Unmarshal(gw.Body.Bytes(), &diffResp))
	assert.Contains(t, diffResp["diff"], "func Do()")
}

// TestJourneySquashStack exercises creating a stack and squashing changes down.
func TestJourneySquashStack(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	// Build a 3-commit stack: base → middle → top (@)
	writeFile(t, r.RepoDir, "base.txt", "base")
	jjExec("describe", "-m", "base commit")
	jjExec("new")
	writeFile(t, r.RepoDir, "middle.txt", "middle")
	jjExec("describe", "-m", "middle commit")
	jjExec("new")
	writeFile(t, r.RepoDir, "top.txt", "top")
	jjExec("describe", "-m", "top commit")

	srv := NewServer(r, "")
	rows := getLogRows(t, srv, "")
	top := findRow(t, rows, "top commit")
	middle := findRow(t, rows, "middle commit")

	w := apiPost(t, srv, "/api/squash", map[string]any{
		"revisions":   []string{top.Commit.ChangeId},
		"destination": middle.Commit.ChangeId,
	})
	require.Equal(t, http.StatusOK, w.Code)

	// Middle should now contain both middle.txt and top.txt.
	gw := apiGet(t, srv, fmt.Sprintf("/api/files?revision=%s", middle.Commit.ChangeId))
	var files []jj.FileChange
	require.NoError(t, json.Unmarshal(gw.Body.Bytes(), &files))
	byPath := map[string]jj.FileChange{}
	for _, f := range files {
		byPath[f.Path] = f
	}
	assert.Contains(t, byPath, "middle.txt")
	assert.Contains(t, byPath, "top.txt")

	// The working copy (@) should now be empty (all changes squashed away).
	rows = getLogRows(t, srv, "revset=@")
	require.Len(t, rows, 1)
	wc := rows[0]
	assert.True(t, wc.Commit.IsWorkingCopy)

	gw = apiGet(t, srv, "/api/files?revision=@")
	var wcFiles []jj.FileChange
	require.NoError(t, json.Unmarshal(gw.Body.Bytes(), &wcFiles))
	assert.Empty(t, wcFiles, "working copy should have no changes after squash")
}

// TestJourneyRebaseAndVerify exercises rebasing a commit to a different parent
// and verifying the topology changed.
func TestJourneyRebaseAndVerify(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	// Create a diamond: root → A, root → B (@)
	writeFile(t, r.RepoDir, "a.txt", "a content")
	jjExec("describe", "-m", "branch A")
	jjExec("new", "root()")
	writeFile(t, r.RepoDir, "b.txt", "b content")
	jjExec("describe", "-m", "branch B")

	srv := NewServer(r, "")
	// Use all() since A may fall outside default revset after rebase.
	rows := getLogRows(t, srv, "revset=all()")
	branchB := findRow(t, rows, "branch B")
	branchA := findRow(t, rows, "branch A")

	// Rebase B onto A (B becomes a child of A).
	w := apiPost(t, srv, "/api/rebase", map[string]any{
		"revisions":   []string{branchB.Commit.ChangeId},
		"destination": branchA.Commit.ChangeId,
		"source_mode": "-r",
		"target_mode": "-d",
	})
	require.Equal(t, http.StatusOK, w.Code)

	// After rebase, B should be on top of A in the log.
	rows = getLogRows(t, srv, "revset=all()")
	b := findRow(t, rows, "branch B")
	assert.True(t, b.Commit.IsWorkingCopy)

	// B's diff should still have b.txt.
	gw := apiGet(t, srv, fmt.Sprintf("/api/diff?revision=%s", b.Commit.ChangeId))
	var diffResp map[string]string
	require.NoError(t, json.Unmarshal(gw.Body.Bytes(), &diffResp))
	assert.Contains(t, diffResp["diff"], "b content")
}

// TestJourneyBookmarkLifecycle exercises the full bookmark lifecycle:
// set → move → delete → verify gone.
func TestJourneyBookmarkLifecycle(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	writeFile(t, r.RepoDir, "v1.txt", "v1")
	jjExec("describe", "-m", "version 1")
	jjExec("new")
	writeFile(t, r.RepoDir, "v2.txt", "v2")
	jjExec("describe", "-m", "version 2")

	srv := NewServer(r, "")
	rows := getLogRows(t, srv, "")
	v1 := findRow(t, rows, "version 1")
	v2 := findRow(t, rows, "version 2")

	// 1. Set bookmark on v1.
	w := apiPost(t, srv, "/api/bookmark/set", map[string]any{
		"revision": v1.Commit.ChangeId,
		"name":     "release",
	})
	require.Equal(t, http.StatusOK, w.Code)
	b := findBookmark(t, getBookmarks(t, srv), "release")
	assert.NotEmpty(t, b.CommitId)

	// 2. Move bookmark to v2.
	w = apiPost(t, srv, "/api/bookmark/move", map[string]any{
		"revision": v2.Commit.ChangeId,
		"name":     "release",
	})
	require.Equal(t, http.StatusOK, w.Code)

	// Verify bookmark is in the log on v2.
	rows = getLogRows(t, srv, "")
	v2Row := findRow(t, rows, "version 2")
	assert.Contains(t, v2Row.Bookmarks, parser.LocalRef{Name: "release"}, "bookmark should be on v2")

	// 3. Delete bookmark.
	w = apiPost(t, srv, "/api/bookmark/delete", map[string]any{
		"name": "release",
	})
	require.Equal(t, http.StatusOK, w.Code)

	// 4. Verify gone.
	assert.False(t, hasBookmark(getBookmarks(t, srv), "release"))

	// Log should no longer show the bookmark.
	rows = getLogRows(t, srv, "")
	v2Row = findRow(t, rows, "version 2")
	assert.NotContains(t, v2Row.Bookmarks, parser.LocalRef{Name: "release"})
}

// TestJourneyAbandonAndUndo exercises abandoning a commit and then undoing it.
func TestJourneyAbandonAndUndo(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	writeFile(t, r.RepoDir, "keep.txt", "keep")
	jjExec("describe", "-m", "important commit")
	jjExec("new")
	jjExec("describe", "-m", "successor")

	srv := NewServer(r, "")
	rows := getLogRows(t, srv, "")
	important := findRow(t, rows, "important commit")

	// Abandon it.
	w := apiPost(t, srv, "/api/abandon", map[string]any{
		"revisions": []string{important.Commit.ChangeId},
	})
	require.Equal(t, http.StatusOK, w.Code)

	// Verify it's gone.
	rows = getLogRows(t, srv, "")
	for _, row := range rows {
		assert.NotEqual(t, "important commit", row.Description)
	}

	// Undo the abandon.
	w = apiPost(t, srv, "/api/undo", map[string]any{})
	require.Equal(t, http.StatusOK, w.Code)

	// Should be back.
	rows = getLogRows(t, srv, "")
	restored := findRow(t, rows, "important commit")
	assert.NotEmpty(t, restored.Commit.ChangeId, "commit should be restored after undo")
}

// TestJourneyEditModifyReturn exercises editing an older revision, modifying it,
// and then returning to the original working copy.
func TestJourneyEditModifyReturn(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	// Create: root → A (file a.txt) → B (file b.txt, @)
	writeFile(t, r.RepoDir, "a.txt", "original a")
	jjExec("describe", "-m", "commit A")
	jjExec("new")
	writeFile(t, r.RepoDir, "b.txt", "b content")
	jjExec("describe", "-m", "commit B")

	srv := NewServer(r, "")
	rows := getLogRows(t, srv, "")
	commitA := findRow(t, rows, "commit A")
	commitB := findRow(t, rows, "commit B")

	// 1. Edit commit A.
	w := apiPost(t, srv, "/api/edit", map[string]any{
		"revision": commitA.Commit.ChangeId,
	})
	require.Equal(t, http.StatusOK, w.Code)

	// 2. Modify a.txt in commit A.
	writeFile(t, r.RepoDir, "a.txt", "modified a")
	// Snapshot so the diff endpoint (which uses --ignore-working-copy) sees the change.
	jjExec("util", "snapshot")

	// 3. Verify the diff shows the modification.
	gw := apiGet(t, srv, fmt.Sprintf("/api/diff?revision=%s", commitA.Commit.ChangeId))
	var diffResp map[string]string
	require.NoError(t, json.Unmarshal(gw.Body.Bytes(), &diffResp))
	assert.Contains(t, diffResp["diff"], "modified a")

	// 4. Return to commit B.
	w = apiPost(t, srv, "/api/edit", map[string]any{
		"revision": commitB.Commit.ChangeId,
	})
	require.Equal(t, http.StatusOK, w.Code)

	// 5. Verify B is the working copy again.
	rows = getLogRows(t, srv, "")
	b := findRow(t, rows, "commit B")
	assert.True(t, b.Commit.IsWorkingCopy, "commit B should be working copy again")
}

// TestJourneyDescribeMultiline verifies multi-line descriptions roundtrip correctly.
func TestJourneyDescribeMultiline(t *testing.T) {
	r, _ := jjTestRepo(t)
	t.Parallel()

	srv := NewServer(r, "")
	multiline := "feat: add auth\n\nThis adds OAuth2 support.\n\n- Google provider\n- GitHub provider"

	w := apiPost(t, srv, "/api/describe", map[string]any{
		"revision":    "@",
		"description": multiline,
	})
	require.Equal(t, http.StatusOK, w.Code)

	// GET description should return the full multi-line text.
	gw := apiGet(t, srv, "/api/description?revision=@")
	var resp map[string]string
	require.NoError(t, json.Unmarshal(gw.Body.Bytes(), &resp))
	assert.Equal(t, multiline+"\n", resp["description"]) // jj ends a description with a newline

	// Log should show only the first line.
	rows := getLogRows(t, srv, "revset=@")
	require.Len(t, rows, 1)
	assert.Equal(t, "feat: add auth", rows[0].Description)
}

// TestJourneyOpIdTracking verifies that the X-JJ-Op-Id header updates after mutations.
func TestJourneyOpIdTracking(t *testing.T) {
	r, _ := jjTestRepo(t)
	t.Parallel()

	srv := NewServer(r, "")

	// First log call seeds the op-id cache.
	w1 := apiGet(t, srv, "/api/log")
	opId1 := w1.Header().Get("X-JJ-Op-Id")
	assert.NotEmpty(t, opId1, "op-id should be set after first log call")

	// Mutate: describe.
	w := apiPost(t, srv, "/api/describe", map[string]any{
		"revision":    "@",
		"description": "trigger op change",
	})
	require.Equal(t, http.StatusOK, w.Code)

	// The mutation response may still have the old op-id (refresh is async).
	// But a subsequent log call should return a new op-id.
	w2 := apiGet(t, srv, "/api/log")
	opId2 := w2.Header().Get("X-JJ-Op-Id")
	assert.NotEmpty(t, opId2)
	assert.NotEqual(t, opId1, opId2, "op-id should change after mutation")
}

// ---------------------------------------------------------------------------
// Conflict resolution tests
// ---------------------------------------------------------------------------

// createConflict sets up a repo with a conflict on "conflict.txt":
// base (content "base") → left (content "left") → right rebased onto left (content "right").
// Returns the runner and jjExec helper.
func createConflict(t *testing.T) (*runner.LocalRunner, func(args ...string) string) {
	t.Helper()
	r, jjExec := jjTestRepo(t)

	// Base commit with a file.
	writeFile(t, r.RepoDir, "conflict.txt", "base content\n")
	writeFile(t, r.RepoDir, "clean.txt", "untouched\n")
	jjExec("describe", "-m", "base")

	// Left branch: modify the file.
	jjExec("new")
	writeFile(t, r.RepoDir, "conflict.txt", "left content\n")
	jjExec("describe", "-m", "left change")
	// Capture left's change ID for the rebase target.
	leftId := strings.TrimSpace(jjExec("log", "-r", "@", "--no-graph", "-T", "change_id.short(8)"))

	// Right branch: sibling of left (child of base).
	jjExec("new", "@-") // parent of left = base
	writeFile(t, r.RepoDir, "conflict.txt", "right content\n")
	jjExec("describe", "-m", "right change")

	// Rebase right onto left → creates conflict on conflict.txt.
	jjExec("rebase", "-r", "@", "-d", leftId)

	// Verify conflict was actually created (guards against jj behavior changes).
	status := jjExec("log", "-r", "@", "--no-graph", "-T", "conflict")
	require.Contains(t, status, "true", "createConflict: expected conflict after rebase")

	return r, jjExec
}

func TestIntegrationFilesWithConflicts(t *testing.T) {
	r, _ := createConflict(t)
	t.Parallel()

	srv := NewServer(r, "")

	// The working copy should be the conflicted "right change" commit.
	w := apiGet(t, srv, "/api/files?revision=@")
	var files []jj.FileChange
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &files))

	byPath := map[string]jj.FileChange{}
	for _, f := range files {
		byPath[f.Path] = f
	}

	// conflict.txt should be marked as conflicted.
	require.Contains(t, byPath, "conflict.txt")
	assert.True(t, byPath["conflict.txt"].Conflict,
		"conflict.txt should have conflict=true")
	// Verify the conflicted_files template's conflict_side_count() round-trips.
	// createConflict builds a deterministic 2-way conflict (left vs right).
	assert.Equal(t, 2, byPath["conflict.txt"].ConflictSides,
		"conflict.txt should have ConflictSides=2 from template output")

	// clean.txt should NOT be marked as conflicted (it may or may not appear
	// in the files list depending on whether it was modified in this commit).
	if f, ok := byPath["clean.txt"]; ok {
		assert.False(t, f.Conflict, "clean.txt should not be conflicted")
	}
}

func TestIntegrationResolveOurs(t *testing.T) {
	r, _ := createConflict(t)
	t.Parallel()

	srv := NewServer(r, "")

	// Verify conflict exists first.
	w := apiGet(t, srv, "/api/files?revision=@")
	var files []jj.FileChange
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &files))
	var hasConflict bool
	for _, f := range files {
		if f.Path == "conflict.txt" && f.Conflict {
			hasConflict = true
		}
	}
	require.True(t, hasConflict, "conflict should exist before resolve")

	// Resolve with :ours.
	w = apiPost(t, srv, "/api/resolve", map[string]any{
		"revision": "@",
		"file":     "conflict.txt",
		"tool":     ":ours",
	})
	require.Equal(t, http.StatusOK, w.Code)

	// After resolve, conflict.txt should no longer be conflicted.
	// It may disappear from files entirely if resolved content matches parent.
	w = apiGet(t, srv, "/api/files?revision=@")
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &files))
	for _, f := range files {
		if f.Path == "conflict.txt" {
			assert.False(t, f.Conflict, "conflict.txt should be resolved")
		}
	}
}

func TestIntegrationResolveTheirs(t *testing.T) {
	r, _ := createConflict(t)
	t.Parallel()

	srv := NewServer(r, "")

	// Resolve with :theirs.
	w := apiPost(t, srv, "/api/resolve", map[string]any{
		"revision": "@",
		"file":     "conflict.txt",
		"tool":     ":theirs",
	})
	require.Equal(t, http.StatusOK, w.Code)

	// After resolve, verify the conflict is gone and the content is deterministic.
	// Use file-show to check the resolved content — :theirs should pick one side.
	gw := apiGet(t, srv, "/api/file-show?revision=@&path=conflict.txt")
	var fileResp map[string]string
	require.NoError(t, json.Unmarshal(gw.Body.Bytes(), &fileResp))
	content := fileResp["content"]
	// The resolved content should be exactly one side (not conflict markers).
	assert.NotContains(t, content, "<<<<<<<", "resolved file should not contain conflict markers")
	// :theirs picks a deterministic side — verify it's one of the two.
	assert.True(t,
		strings.Contains(content, "left content") || strings.Contains(content, "right content"),
		"resolved content should be one of the two sides, got: %q", content)

	// Verify no conflicts remain in files list.
	w = apiGet(t, srv, "/api/files?revision=@")
	var files []jj.FileChange
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &files))
	for _, f := range files {
		if f.Path == "conflict.txt" {
			assert.False(t, f.Conflict, "conflict.txt should not be conflicted after resolve")
		}
	}
}

// TestJourneyConflictResolution exercises the full conflict lifecycle:
// create conflict → detect in files → resolve → verify clean.
func TestJourneyConflictResolution(t *testing.T) {
	r, _ := createConflict(t)
	t.Parallel()

	srv := NewServer(r, "")

	// 1. Log should show the conflicted commit at the working copy.
	rows := getLogRows(t, srv, "revset=@")
	require.Len(t, rows, 1)
	wc := rows[0]
	assert.True(t, wc.Commit.IsWorkingCopy)
	assert.Equal(t, "right change", wc.Description)

	// 2. Files endpoint should report the conflict.
	w := apiGet(t, srv, "/api/files?revision=@")
	var files []jj.FileChange
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &files))
	var conflictFile *jj.FileChange
	for i, f := range files {
		if f.Path == "conflict.txt" {
			conflictFile = &files[i]
		}
	}
	require.NotNil(t, conflictFile, "conflict.txt should appear in files list")
	assert.True(t, conflictFile.Conflict, "should be marked as conflicted")

	// 3. Diff should contain conflict markers or conflict-related content.
	gw := apiGet(t, srv, "/api/diff?revision=@")
	var diffResp map[string]string
	require.NoError(t, json.Unmarshal(gw.Body.Bytes(), &diffResp))
	assert.Contains(t, diffResp["diff"], "conflict.txt",
		"diff should reference the conflicted file")

	// 4. Resolve the conflict.
	pw := apiPost(t, srv, "/api/resolve", map[string]any{
		"revision": "@",
		"file":     "conflict.txt",
		"tool":     ":ours",
	})
	require.Equal(t, http.StatusOK, pw.Code)

	// 5. Verify conflict is gone. After resolve, conflict.txt may disappear from
	// the files list entirely if the resolved content matches the parent (no diff).
	w = apiGet(t, srv, "/api/files?revision=@")
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &files))
	for _, f := range files {
		if f.Path == "conflict.txt" {
			assert.False(t, f.Conflict,
				"conflict.txt should no longer be conflicted after resolve")
		}
	}

	// 6. Verify we can undo the resolution.
	pw = apiPost(t, srv, "/api/undo", map[string]any{})
	require.Equal(t, http.StatusOK, pw.Code)

	// Conflict should be back.
	w = apiGet(t, srv, "/api/files?revision=@")
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &files))
	var conflictRestored bool
	for _, f := range files {
		if f.Path == "conflict.txt" && f.Conflict {
			conflictRestored = true
		}
	}
	require.True(t, conflictRestored,
		"conflict should be restored after undo")
}

// createConflictStack builds a 3-commit conflict chain:
//
//	base → left (modifies conflict.txt)
//	base → right (modifies conflict.txt, rebased onto left → conflict)
//	     → childA (adds more content, inherits conflict)
//	     → childB (adds more content, inherits conflict)
//
// Returns runner, jjExec, and the change IDs of [right, childA, childB].
func createConflictStack(t *testing.T) (*runner.LocalRunner, func(args ...string) string, [3]string) {
	t.Helper()
	r, jjExec := jjTestRepo(t)

	writeFile(t, r.RepoDir, "conflict.txt", "base content\n")
	writeFile(t, r.RepoDir, "other.txt", "shared file\n")
	jjExec("describe", "-m", "base")

	jjExec("new")
	writeFile(t, r.RepoDir, "conflict.txt", "left content\n")
	jjExec("describe", "-m", "left change")
	leftId := strings.TrimSpace(jjExec("log", "-r", "@", "--no-graph", "-T", "change_id.short(8)"))

	jjExec("new", "@-")
	writeFile(t, r.RepoDir, "conflict.txt", "right content\n")
	jjExec("describe", "-m", "right change")

	jjExec("rebase", "-r", "@", "-d", leftId)
	rightId := strings.TrimSpace(jjExec("log", "-r", "@", "--no-graph", "-T", "change_id.short(8)"))

	// Child A: adds content on top of the conflicted commit.
	jjExec("new")
	writeFile(t, r.RepoDir, "other.txt", "child A modification\n")
	jjExec("describe", "-m", "child A")
	childAId := strings.TrimSpace(jjExec("log", "-r", "@", "--no-graph", "-T", "change_id.short(8)"))

	// Child B: adds content on top of child A, still inherits conflict.
	jjExec("new")
	writeFile(t, r.RepoDir, "other.txt", "child B modification\n")
	jjExec("describe", "-m", "child B")
	childBId := strings.TrimSpace(jjExec("log", "-r", "@", "--no-graph", "-T", "change_id.short(8)"))

	// Verify all three commits inherited the conflict.
	for _, id := range []string{rightId, childAId, childBId} {
		status := jjExec("log", "-r", id, "--no-graph", "-T", "conflict")
		require.Contains(t, status, "true", "createConflictStack: %s should be conflicted", id)
	}

	return r, jjExec, [3]string{rightId, childAId, childBId}
}

// TestJourneyConflictBubbleUp verifies that resolving a conflict in an
// ancestor automatically clears the conflict from all descendants.
func TestJourneyConflictBubbleUp(t *testing.T) {
	r, _, ids := createConflictStack(t)
	t.Parallel()
	rightId, childAId, childBId := ids[0], ids[1], ids[2]

	srv := NewServer(r, "")

	// 1. Verify all three commits are conflicted.
	for _, id := range []string{rightId, childAId, childBId} {
		w := apiGet(t, srv, "/api/files?revision="+id)
		var files []jj.FileChange
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &files))
		var hasConflict bool
		for _, f := range files {
			if f.Path == "conflict.txt" && f.Conflict {
				hasConflict = true
			}
		}
		assert.True(t, hasConflict, "revision %s should have conflict before resolve", id)
	}

	// 2. Resolve the conflict in the ROOT of the chain (right change).
	w := apiPost(t, srv, "/api/resolve", map[string]any{
		"revision": rightId,
		"file":     "conflict.txt",
		"tool":     ":ours",
	})
	require.Equal(t, http.StatusOK, w.Code)

	// 3. Verify the conflict is gone from ALL descendants.
	for _, tc := range []struct {
		id   string
		desc string
	}{
		{rightId, "right (resolved directly)"},
		{childAId, "child A (should bubble up)"},
		{childBId, "child B (should bubble up)"},
	} {
		w := apiGet(t, srv, "/api/files?revision="+tc.id)
		var files []jj.FileChange
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &files))
		for _, f := range files {
			assert.False(t, f.Conflict,
				"%s: file %s should not be conflicted after ancestor resolve", tc.desc, f.Path)
		}
	}

	// 4. Verify descendants still have their own changes.
	w = apiGet(t, srv, fmt.Sprintf("/api/diff?revision=%s", childAId))
	var diffResp map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &diffResp))
	assert.Contains(t, diffResp["diff"], "child A modification",
		"child A should retain its own changes after conflict resolution")

	w = apiGet(t, srv, fmt.Sprintf("/api/diff?revision=%s", childBId))
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &diffResp))
	assert.Contains(t, diffResp["diff"], "child B modification",
		"child B should retain its own changes after conflict resolution")
}

// TestJourneyConflictResolveChildNotParent verifies that resolving a conflict
// in a descendant does NOT resolve the ancestor's conflict.
func TestJourneyConflictResolveChildNotParent(t *testing.T) {
	r, _, ids := createConflictStack(t)
	t.Parallel()
	rightId, childAId, _ := ids[0], ids[1], ids[2]

	srv := NewServer(r, "")

	// Resolve the conflict in childA (a descendant, not the root).
	w := apiPost(t, srv, "/api/resolve", map[string]any{
		"revision": childAId,
		"file":     "conflict.txt",
		"tool":     ":ours",
	})
	require.Equal(t, http.StatusOK, w.Code)

	// childA should be resolved.
	w = apiGet(t, srv, "/api/files?revision="+childAId)
	var files []jj.FileChange
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &files))
	for _, f := range files {
		if f.Path == "conflict.txt" {
			assert.False(t, f.Conflict, "childA: conflict.txt should be resolved")
		}
	}

	// The parent (right) should STILL be conflicted — resolve does not propagate upward.
	w = apiGet(t, srv, "/api/files?revision="+rightId)
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &files))
	var parentStillConflicted bool
	for _, f := range files {
		if f.Path == "conflict.txt" && f.Conflict {
			parentStillConflicted = true
		}
	}
	assert.True(t, parentStillConflicted,
		"parent (right) should still be conflicted after resolving child")
}

// TestIntegrationFilesFromSubdirectory verifies that running lightjj from a
// subdirectory of the repo produces correct repo-root-relative paths.
// NewLocalRunner resolves the workspace root at startup so all jj commands
// produce consistent repo-relative paths regardless of the starting CWD.
// (Historical note: this mattered more when we used `jj resolve --list`,
// which was CWD-sensitive. The FilesTemplate uses RepoPath which is always
// repo-relative, so this test now primarily guards against regression.)
func TestIntegrationFilesFromSubdirectory(t *testing.T) {
	r, _ := createConflict(t)
	t.Parallel()

	// Create a subdirectory and point the runner at it.
	subdir := filepath.Join(r.RepoDir, "deep", "nested", "dir")
	require.NoError(t, os.MkdirAll(subdir, 0o755))
	subRunner := runner.NewLocalRunner(subdir)

	srv := NewServer(subRunner, "")
	w := apiGet(t, srv, "/api/files?revision=@")
	var files []jj.FileChange
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &files))

	// Without the workspace-root fix, paths would be CWD-relative
	// ("../../../conflict.txt") from some commands and repo-relative from
	// others, causing duplicate entries and failed conflict/stats merges.
	var conflictCount int
	for _, f := range files {
		if strings.HasSuffix(f.Path, "conflict.txt") {
			conflictCount++
			// Path should be repo-root-relative, not "../../../conflict.txt".
			assert.Equal(t, "conflict.txt", f.Path,
				"conflict file path should be repo-root-relative, not CWD-relative")
			assert.True(t, f.Conflict,
				"conflict.txt should be marked as conflicted")
		}
	}
	assert.Equal(t, 1, conflictCount,
		"conflict.txt should appear exactly once (not duplicated from path mismatch)")
}

// lightjj started in a directory reached through a symlink, as a shell leaves
// it (PWD holds the linked path, which os.Getwd returns): the workspace root it
// resolves is the repo's real path, a tab opened by the linked path is the
// same tab, and a save lands in the real file, where jj sees it. macOS covered
// this only by accident (its temp dir is a link); this sets the link up, so it
// runs on Linux too.
func TestIntegrationSymlinkedWorkingDirectory(t *testing.T) {
	_, jjExec := jjTestRepo(t)
	realRoot := strings.TrimSpace(jjExec("workspace", "root"))
	resolvedRoot, err := filepath.EvalSymlinks(realRoot)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(realRoot, "sub"), 0o755))
	writeFile(t, realRoot, "sub/a.txt", "old\n")
	jjExec("commit", "-m", "base")

	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(realRoot, link); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	linkedSub := filepath.Join(link, "sub")

	// main.go's default: the runner starts from os.Getwd. t.Chdir sets PWD to
	// the linked path, as a shell does, so Getwd returns it unresolved.
	t.Chdir(linkedSub)
	wd, err := os.Getwd()
	require.NoError(t, err)
	require.Equal(t, linkedSub, wd, "the test must start from the linked path, or it tests nothing")

	r := runner.NewLocalRunner(wd)
	assert.Equal(t, resolvedRoot, r.RepoDir, "the workspace root is the real path")
	tabRoot, err := runner.ResolveLocalTabPath(link)
	require.NoError(t, err)
	assert.Equal(t, r.RepoDir, tabRoot, "a tab opened by the linked path is the same tab")

	srv := NewServer(r, r.RepoDir)
	var wsResp workspacesResponse
	require.NoError(t, json.Unmarshal(apiGet(t, srv, "/api/workspaces").Body.Bytes(), &wsResp))
	require.Len(t, wsResp.Workspaces, 1)
	assert.Equal(t, r.RepoDir, wsResp.Workspaces[0].Path, "the workspace menu opens the same tab")

	// A save is anchored at the workspace root, not the cwd: the path is
	// repo-relative.
	saveAt(t, srv, jjExec, "sub/a.txt", "new\n")
	got, err := os.ReadFile(filepath.Join(realRoot, "sub", "a.txt"))
	require.NoError(t, err)
	assert.Equal(t, "new\n", string(got))
	assert.NoFileExists(t, filepath.Join(realRoot, "sub", "sub", "a.txt"))
	var files []jj.FileChange
	require.NoError(t, json.Unmarshal(apiGet(t, srv, "/api/files?revision=@").Body.Bytes(), &files))
	require.Len(t, files, 1)
	assert.Equal(t, jj.FileChange{Type: "M", Path: "sub/a.txt", Additions: 1, Deletions: 1}, files[0])
}

// ---------------------------------------------------------------------------
// Split tests
// ---------------------------------------------------------------------------

func TestIntegrationSplit(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	// Create a revision with two files.
	writeFile(t, r.RepoDir, "keep.txt", "keep me")
	writeFile(t, r.RepoDir, "move.txt", "move me")
	jjExec("describe", "-m", "before split")

	srv := NewServer(r, "")
	rows := getLogRows(t, srv, "")
	rev := findRow(t, rows, "before split")

	// Split: keep.txt stays in the original revision; move.txt goes to the new one.
	w := apiPost(t, srv, "/api/split", map[string]any{
		"revision": rev.Commit.ChangeId,
		"files":    []string{"keep.txt"},
	})
	require.Equal(t, http.StatusOK, w.Code)

	// After split the original revision should only have keep.txt.
	gw := apiGet(t, srv, fmt.Sprintf("/api/files?revision=%s", rev.Commit.ChangeId))
	var files []jj.FileChange
	require.NoError(t, json.Unmarshal(gw.Body.Bytes(), &files))

	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = f.Path
	}
	assert.Contains(t, paths, "keep.txt", "original should keep keep.txt")
	assert.NotContains(t, paths, "move.txt", "move.txt should be in the new revision")
}

// The revision that keeps the listed files keeps its change id, so it keeps its
// description too, as jj's own editor pre-fills it; the split-off commit has
// the original as well. `-m ""` left the revision that stayed with none.
func TestIntegrationSplit_KeepsDescription(t *testing.T) {
	for _, parallel := range []bool{false, true} {
		t.Run(fmt.Sprintf("parallel=%v", parallel), func(t *testing.T) {
			r, jjExec := jjTestRepo(t)
			writeFile(t, r.RepoDir, "keep.txt", "keep me")
			writeFile(t, r.RepoDir, "move.txt", "move me")
			jjExec("describe", "--message=- feat: split me\n\nbody")

			srv := NewServer(r, "")
			rev := findRow(t, getLogRows(t, srv, ""), "- feat: split me")
			w := apiPost(t, srv, "/api/split", map[string]any{
				"revision":    rev.Commit.ChangeId,
				"files":       []string{"keep.txt"},
				"parallel":    parallel,
				"description": "- feat: split me\n\nbody\n",
			})
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())

			out := jjExec("log", "--no-graph", "-r", "mutable()", "-T",
				`change_id ++ "|" ++ json(description) ++ "|" ++ self.diff().files().map(|f| f.path()).join(",") ++ "\n"`)
			byFiles := map[string][]string{}
			for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
				p := strings.SplitN(line, "|", 3)
				byFiles[p[2]] = p[:2]
			}
			require.Contains(t, byFiles, "keep.txt", out)
			require.Contains(t, byFiles, "move.txt", out)
			assert.True(t, strings.HasPrefix(byFiles["keep.txt"][0], rev.Commit.ChangeId), "the revision that stayed keeps the change id")
			assert.Equal(t, `"- feat: split me\n\nbody\n"`, byFiles["keep.txt"][1])
			assert.Equal(t, `"- feat: split me\n\nbody\n"`, byFiles["move.txt"][1])
		})
	}
}

func TestIntegrationSplit_Parallel(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	// Create a parent commit so we can verify both split children share it.
	writeFile(t, r.RepoDir, "base.txt", "base")
	jjExec("describe", "-m", "parent")
	jjExec("new")

	writeFile(t, r.RepoDir, "a.txt", "a")
	writeFile(t, r.RepoDir, "b.txt", "b")
	jjExec("describe", "-m", "to split")

	srv := NewServer(r, "")
	rows := getLogRows(t, srv, "")
	rev := findRow(t, rows, "to split")

	w := apiPost(t, srv, "/api/split", map[string]any{
		"revision": rev.Commit.ChangeId,
		"files":    []string{"a.txt"},
		"parallel": true,
	})
	require.Equal(t, http.StatusOK, w.Code)

	// After a parallel split, both resulting revisions should be visible in
	// the log. We can't easily know the new revision's ID, but we can verify
	// the split succeeded by checking the original revision now has fewer files.
	gw := apiGet(t, srv, fmt.Sprintf("/api/files?revision=%s", rev.Commit.ChangeId))
	var files []jj.FileChange
	require.NoError(t, json.Unmarshal(gw.Body.Bytes(), &files))

	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = f.Path
	}
	assert.Contains(t, paths, "a.txt")
	assert.NotContains(t, paths, "b.txt", "b.txt should be in the parallel sibling")
}

// ---------------------------------------------------------------------------
// Divergence tests
// ---------------------------------------------------------------------------

// createDivergence creates a divergent state in the repo by performing
// concurrent describes from different operation points, producing two
// commits with the same change ID.
// Returns the shared change ID.
func createDivergence(t *testing.T, r *runner.LocalRunner, jjExec func(args ...string) string) string {
	t.Helper()

	// Create a commit we'll make divergent
	writeFile(t, r.RepoDir, "file.txt", "original content")
	jjExec("describe", "-m", "original")

	// Capture op BEFORE creating the child — we'll use this to fork the timeline
	opOutput := jjExec("op", "log", "--no-graph", "--limit", "1", "-T", "self.id().short()")
	opBefore := strings.TrimSpace(opOutput)

	jjExec("new")

	// Get the change ID of the commit we'll diverge
	logOutput := jjExec("log", "--no-graph", "-r", "@-", "--color", "never", "-T", "change_id.short()")
	changeId := strings.TrimSpace(logOutput)

	// Describe from the current timeline
	jjExec("describe", "-r", changeId, "-m", "version A")

	// Describe from the past operation to fork the timeline → creates divergence
	// Both ops modify the same commit concurrently, producing two versions
	jjExec("describe", "--at-op", opBefore, "-r", changeId, "-m", "version B")

	return changeId
}

func TestIntegrationDivergentLog(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	changeId := createDivergence(t, r, jjExec)

	srv := NewServer(r, "")

	// Default log may not show all divergent versions (depends on jj's default
	// revset). Use divergent() to find them, then verify the flag is set.
	rows := getLogRows(t, srv, "revset=divergent()")

	require.GreaterOrEqual(t, len(rows), 2, "expected at least 2 divergent rows")

	for _, row := range rows {
		assert.Equal(t, changeId, row.Commit.ChangeId)
		assert.True(t, row.Commit.Divergent, "divergent commit should have Divergent=true")
	}

	// Verify they have unique commit IDs
	assert.NotEqual(t, rows[0].Commit.CommitId, rows[1].Commit.CommitId,
		"divergent versions should have different commit IDs")
}

func TestIntegrationDivergentLogChangeIdRevset(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	changeId := createDivergence(t, r, jjExec)

	srv := NewServer(r, "")

	// Use 'all:changeId' revset to explicitly query divergent versions
	rows := getLogRows(t, srv, fmt.Sprintf("revset=change_id(%s)", changeId))

	require.GreaterOrEqual(t, len(rows), 2, "all: revset should return all divergent versions")

	for _, row := range rows {
		assert.Equal(t, changeId, row.Commit.ChangeId)
		assert.True(t, row.Commit.Divergent)
	}
}

// copyNumbers fetches path and returns, for each copy of changeId in it, the
// change_offset by commit id, in row order (commits); absent and null are -1.
// It reads the raw JSON, which is what the frontend gets.
func copyNumbers(t *testing.T, srv *Server, path, changeId string) (commits []string, offset map[string]int) {
	t.Helper()
	type commit struct {
		ChangeId     string `json:"change_id"`
		CommitId     string `json:"commit_id"`
		ChangeOffset *int   `json:"change_offset"`
	}
	var rows []struct {
		commit         // /api/divergence
		Commit *commit `json:"commit"` // /api/log
	}
	require.NoError(t, json.Unmarshal(apiGet(t, srv, path).Body.Bytes(), &rows))
	offset = map[string]int{}
	for _, r := range rows {
		c := r.commit
		if r.Commit != nil {
			c = *r.Commit
		}
		if c.ChangeId != changeId {
			continue
		}
		id := c.CommitId[:12]
		commits = append(commits, id)
		offset[id] = -1
		if c.ChangeOffset != nil {
			offset[id] = *c.ChangeOffset
		}
	}
	return commits, offset
}

// The number shown on a copy must be the one jj takes: `jj abandon X/1` typed
// from the graph acted on the other copy. The graph counted its rows, and jj's
// graph puts the working copy's branch first; the divergence panel counted its
// entries, which leave out the hidden and immutable copies that jj counts.
func TestIntegrationCopyNumbersAreJJs(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()
	srv := NewServer(r, "")

	id := func(rev string) string {
		return strings.TrimSpace(jjExec("log", "--no-graph", "--ignore-working-copy", "-r", rev, "-T", "commit_id.short()"))
	}
	logPath := func(revset string) string { return "/api/log?revset=" + url.QueryEscape(revset) }
	// Every numbered copy is the commit jj resolves `<change id>/N` to.
	check := func(path, changeId string, want int) []string {
		t.Helper()
		commits, offset := copyNumbers(t, srv, path, changeId)
		require.Len(t, commits, want, path)
		for _, c := range commits {
			require.GreaterOrEqual(t, offset[c], 0, "%s: no number on %s", path, c)
			assert.Equal(t, c, id(fmt.Sprintf("%s/%d", changeId, offset[c])), "%s: %s/%d", path, changeId, offset[c])
		}
		return commits
	}

	lastOp := func() string {
		return strings.TrimSpace(jjExec("op", "log", "--no-graph", "--limit", "1", "-T", "self.id().short()"))
	}

	x := createDivergence(t, r, jjExec) // @ sits on version A, the older copy
	jjExec("status")                    // reconciles the two operations
	a, b := id(`description(substring:"version A")`), id(`description(substring:"version B")`)
	require.Equal(t, []string{b, a}, []string{id(x + "/0"), id(x + "/1")})
	assert.Equal(t, []string{a, b}, check(logPath("change_id("+x+") | @"), x, 2), "the graph lists /1 first")
	check("/api/divergence", x, 2)
	// The filter hides one copy; the other keeps its number.
	check(logPath(a), x, 1)
	check(logPath(b), x, 1)

	// One visible copy, older than a hidden one (an undone describe): jj calls
	// it /1, but the bare change id names it, so it gets no number.
	jjExec("new", "root()", "-m", "y")
	y, op := strings.TrimSpace(jjExec("log", "--no-graph", "-r", "@", "-T", "change_id.short()")), lastOp()
	jjExec("describe", "-m", "y A")
	jjExec("describe", "-m", "y undone")
	undone := id(y)
	jjExec("undo")
	yA := id(y)
	require.Equal(t, []string{undone, yA}, []string{id(y + "/0"), id(y + "/1")})
	_, offset := copyNumbers(t, srv, logPath("change_id("+y+")"), y)
	assert.Equal(t, map[string]int{yA: -1}, offset)
	// The hidden one does: the bare change id names the other.
	_, offset = copyNumbers(t, srv, logPath("change_id("+y+") | "+undone), y)
	assert.Equal(t, map[string]int{yA: -1, undone: 0}, offset)

	// Divergent, with that hidden copy between the two visible ones.
	jjExec("describe", "--at-op", op, "-r", y, "-m", "y B")
	jjExec("status")
	yB := id(`description(substring:"y B")`)
	require.Equal(t, []string{yB, undone, yA}, []string{id(y + "/0"), id(y + "/1"), id(y + "/2")})
	assert.Equal(t, []string{yB, yA}, check("/api/divergence", y, 2))
	check(logPath("change_id("+y+")"), y, 2)
	check(logPath("change_id("+y+") | "+undone), y, 3)

	// An immutable copy isn't in the panel's list, but jj counts it.
	jjExec("config", "set", "--repo", `revset-aliases."immutable_heads()"`, "commit_id("+yB+")")
	assert.Equal(t, []string{yA}, check("/api/divergence", y, 1))
}

// A hidden commit resurrected by an explicit revset reference renders with a
// NORMAL `○` glyph (not `◌`), so graph-glyph inference misses it. The
// self.hidden() template marker is what flags it. Without hidden=true the old
// and new commits share a change_id with divergent=false && hidden=false →
// identical frontend effectiveId() → duplicate Svelte each-keys → crashed
// reactive flush → frozen app. This is the exact bug this change fixes.
func TestIntegrationHiddenResurrectedByRevset(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	// Create a change and record its commit_id, then rewrite it (jj describe
	// changes the commit_id, hiding the old one).
	writeFile(t, r.RepoDir, "a.txt", "content")
	jjExec("describe", "-m", "original")
	oldCommit := strings.TrimSpace(jjExec("log", "--no-graph", "-r", "@", "--color", "never", "--ignore-working-copy", "-T", "commit_id.short()"))
	changeId := strings.TrimSpace(jjExec("log", "--no-graph", "-r", "@", "--color", "never", "--ignore-working-copy", "-T", "change_id.short()"))
	jjExec("describe", "-m", "rewritten")
	newCommit := strings.TrimSpace(jjExec("log", "--no-graph", "-r", "@", "--color", "never", "--ignore-working-copy", "-T", "commit_id.short()"))
	require.NotEqual(t, oldCommit, newCommit, "describe must rewrite the commit_id")

	srv := NewServer(r, "")

	// Reference the hidden old commit explicitly alongside @. jj resurrects it
	// into the log with a normal ○ glyph.
	rows := getLogRows(t, srv, "revset="+url.QueryEscape(oldCommit+" | @"))

	var oldRow, newRow *parser.GraphRow
	for i := range rows {
		switch rows[i].Commit.CommitId {
		case oldCommit:
			oldRow = &rows[i]
		case newCommit:
			newRow = &rows[i]
		}
	}
	require.NotNil(t, oldRow, "old (hidden) commit %s should appear in the log", oldCommit)
	require.NotNil(t, newRow, "new commit %s should appear in the log", newCommit)

	// Both rows share the change_id and neither is divergent — hidden is the
	// ONLY thing distinguishing their effectiveId().
	assert.Equal(t, changeId, oldRow.Commit.ChangeId)
	assert.Equal(t, changeId, newRow.Commit.ChangeId)
	assert.False(t, oldRow.Commit.Divergent)
	assert.False(t, newRow.Commit.Divergent)

	assert.True(t, oldRow.Commit.Hidden, "revset-resurrected old commit must be flagged hidden via self.hidden()")
	assert.False(t, newRow.Commit.Hidden, "the working-copy commit must NOT be hidden")
}

func TestIntegrationDiffRange(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	// Create two distinct commits to diff between
	writeFile(t, r.RepoDir, "a.txt", "version A")
	jjExec("describe", "-m", "commit A")
	commitA := strings.TrimSpace(jjExec("log", "--no-graph", "-r", "@", "--color", "never", "-T", "commit_id.short()"))
	jjExec("new")
	writeFile(t, r.RepoDir, "a.txt", "version B")
	jjExec("describe", "-m", "commit B")
	commitB := strings.TrimSpace(jjExec("log", "--no-graph", "-r", "@", "--color", "never", "-T", "commit_id.short()"))

	srv := NewServer(r, "")
	w := apiGet(t, srv, fmt.Sprintf("/api/diff-range?from=%s&to=%s", commitA, commitB))

	var result map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
	assert.Contains(t, result["diff"], "version A")
	assert.Contains(t, result["diff"], "version B")
}

func TestIntegrationDiffRange_WithFiles(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	writeFile(t, r.RepoDir, "a.txt", "file a")
	writeFile(t, r.RepoDir, "b.txt", "file b")
	jjExec("describe", "-m", "commit A")
	commitA := strings.TrimSpace(jjExec("log", "--no-graph", "-r", "@", "--color", "never", "-T", "commit_id.short()"))
	jjExec("new")
	writeFile(t, r.RepoDir, "a.txt", "file a modified")
	writeFile(t, r.RepoDir, "b.txt", "file b modified")
	jjExec("describe", "-m", "commit B")
	commitB := strings.TrimSpace(jjExec("log", "--no-graph", "-r", "@", "--color", "never", "-T", "commit_id.short()"))

	srv := NewServer(r, "")

	// Request diff filtered to only a.txt
	w := apiGet(t, srv, fmt.Sprintf("/api/diff-range?from=%s&to=%s&files=a.txt", commitA, commitB))

	var result map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
	assert.Contains(t, result["diff"], "a.txt")
	assert.NotContains(t, result["diff"], "b.txt", "filtered diff should not contain b.txt")
}

// TestIntegrationResolveLocalTabPath exercises the local-mode TabResolve
// closure: ~ expansion, abs-path gate, jj-workspace-root canonicalization.
// Lives here (not local_test.go) because ResolveWorkspaceRoot needs a real
// jj repo; the shRunner() pattern can't cover the upward .jj search.
func TestIntegrationResolveLocalTabPath(t *testing.T) {
	r, _ := jjTestRepo(t)
	t.Parallel()
	root := r.RepoDir

	// Canonical root passes through unchanged (jj normalizes nothing).
	got, err := runner.ResolveLocalTabPath(root)
	require.NoError(t, err)
	assert.Equal(t, root, got)

	// Subdir → canonicalized to root (the tab-dedup case: opening /repo/src
	// and /repo returns the same tab because both resolve to /repo).
	sub := filepath.Join(root, "sub", "dir")
	require.NoError(t, os.MkdirAll(sub, 0o755))
	got, err = runner.ResolveLocalTabPath(sub)
	require.NoError(t, err)
	assert.Equal(t, root, got)

	// Relative path rejected before jj even runs.
	_, err = runner.ResolveLocalTabPath("relative/path")
	assert.ErrorContains(t, err, "absolute")

	// Absolute non-repo → jj errors → ResolveWorkspaceRoot wraps it.
	_, err = runner.ResolveLocalTabPath(t.TempDir())
	assert.ErrorContains(t, err, "not a jj repository")
}

func TestIntegrationDiffRange_MissingParams(t *testing.T) {
	r, _ := jjTestRepo(t)
	t.Parallel()

	srv := NewServer(r, "")

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/diff-range", nil))
	assert.Equal(t, http.StatusBadRequest, w.Code)

	w = httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/diff-range?from=abc", nil))
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestJourneyDivergenceResolution(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	changeId := createDivergence(t, r, jjExec)

	srv := NewServer(r, "")

	// 1. Verify divergent state using change_id() revset (like DivergencePanel does)
	allRows := getLogRows(t, srv, fmt.Sprintf("revset=change_id(%s)", changeId))
	require.GreaterOrEqual(t, len(allRows), 2, "should have divergent commits")

	// 3. Pick one to keep, abandon the others
	keptCommitId := allRows[0].Commit.CommitId
	var abandonIds []string
	for _, row := range allRows[1:] {
		abandonIds = append(abandonIds, row.Commit.CommitId)
	}

	w := apiPost(t, srv, "/api/abandon", map[string]any{
		"revisions": abandonIds,
	})
	require.Equal(t, http.StatusOK, w.Code)

	// 4. Verify divergence is resolved — divergent() should return nothing
	divRows := getLogRows(t, srv, "revset=present(divergent())")
	assert.Empty(t, divRows, "no commits should be divergent after resolution")

	// 5. Verify the kept commit still exists (not divergent anymore)
	keptRows := getLogRows(t, srv, fmt.Sprintf("revset=change_id(%s)", changeId))
	require.Len(t, keptRows, 1, "should have exactly 1 version after resolution")
	assert.False(t, keptRows[0].Commit.Divergent)

	// 6. Diff-range between the kept commit and root should work
	dw := apiGet(t, srv, fmt.Sprintf("/api/diff-range?from=root()&to=%s", keptCommitId))
	var diffResult map[string]string
	require.NoError(t, json.Unmarshal(dw.Body.Bytes(), &diffResult))
	// The diff should contain file.txt changes
	assert.NotEmpty(t, diffResult["diff"])
}

// A user's graph styling must not reach the parsed log: with the ascii style jj
// renders immutable as "+", which used to make every commit look mutable.
func TestIntegration_LogFlagsIgnoreUserGraphConfig(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	writeFile(t, r.RepoDir, "f.txt", "x\n")
	jjExec("commit", "-m", "first")
	jjExec("config", "set", "--repo", "ui.graph.style", "ascii")
	jjExec("config", "set", "--repo", "templates.log_node", `"*"`)
	srv := NewServer(r, "")

	var sawRoot, sawWC bool
	for _, row := range getLogRows(t, srv, "revset=all()") {
		if row.Commit.IsWorkingCopy {
			sawWC = true
			assert.False(t, row.Commit.Immutable)
		}
		if len(row.Commit.ParentIds) == 0 {
			sawRoot = true
			assert.True(t, row.Commit.Immutable, "root() is immutable whatever glyph it has")
		}
		assert.True(t, row.GraphLines[0].IsNode)
	}
	assert.True(t, sawRoot)
	assert.True(t, sawWC)
}

// Write preconditions against real jj (expect.go). The unit tests can't cover
// these: the point is what jj does between the client's look and its write.
func TestIntegration_FileWritePreconditions(t *testing.T) {
	setup := func(t *testing.T) (*Server, string, func(...string) string, jj.RevIdentity) {
		r, jjExec := jjTestRepo(t)
		writeFile(t, r.RepoDir, "f.txt", "one\n")
		jjExec("commit", "-m", "base")
		writeFile(t, r.RepoDir, "f.txt", "two\n")
		jjExec("util", "snapshot")
		id, ok := jj.ParseIdentity(jjExec(jj.SnapshotIdentity("@")...))
		require.True(t, ok)
		return NewServer(r, ""), r.RepoDir, jjExec, id
	}
	read := func(t *testing.T, dir string) string {
		b, err := os.ReadFile(filepath.Join(dir, "f.txt"))
		require.NoError(t, err)
		return string(b)
	}
	req := func(id jj.RevIdentity) fileWriteRequest {
		return fileWriteRequest{Path: "f.txt", Content: "mine\n", ExpectChangeId: id.ChangeId, BaseCommitId: id.CommitId}
	}
	code := func(w *httptest.ResponseRecorder) string {
		var m map[string]string
		_ = json.Unmarshal(w.Body.Bytes(), &m)
		return m["code"]
	}

	t.Run("nothing moved: writes, and returns the base for the next write", func(t *testing.T) {
		srv, dir, _, id := setup(t)
		w := apiPost(t, srv, "/api/file-write", req(id))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal(t, "mine\n", read(t, dir))

		var m map[string]string
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &m))
		next := req(id)
		next.BaseCommitId, next.Content = m["commit_id"], "again\n"
		assert.Equal(t, http.StatusOK, apiPost(t, srv, "/api/file-write", next).Code)
		assert.Equal(t, "again\n", read(t, dir))
	})
	t.Run("sent again with the same base: accepted, and no operation of its own", func(t *testing.T) {
		srv, dir, jjExec, id := setup(t)
		first := apiPost(t, srv, "/api/file-write", req(id))
		require.Equal(t, http.StatusOK, first.Code, first.Body.String())
		op := jjExec(jj.CurrentOpId()...)
		again := apiPost(t, srv, "/api/file-write", req(id))
		require.Equal(t, http.StatusOK, again.Code, again.Body.String())
		assert.JSONEq(t, first.Body.String(), again.Body.String())
		assert.Equal(t, op, jjExec(jj.CurrentOpId()...))
		assert.Equal(t, "mine\n", read(t, dir))
	})
	t.Run("edited on disk, not yet snapshotted: refused, bytes kept and recoverable", func(t *testing.T) {
		srv, dir, jjExec, id := setup(t)
		writeFile(t, dir, "f.txt", "agent\n")
		w := apiPost(t, srv, "/api/file-write", req(id))
		assert.Equal(t, http.StatusConflict, w.Code)
		assert.Equal(t, codeContentChanged, code(w))
		assert.Equal(t, "agent\n", read(t, dir))
		assert.Equal(t, "agent\n", jjExec("file", "show", "-r", "@", "f.txt", "--ignore-working-copy"))
	})
	t.Run("another file changed: not a conflict", func(t *testing.T) {
		srv, dir, _, id := setup(t)
		writeFile(t, dir, "other.txt", "x\n")
		assert.Equal(t, http.StatusOK, apiPost(t, srv, "/api/file-write", req(id)).Code)
	})
	t.Run("@ moved: refused even with a matching base", func(t *testing.T) {
		srv, dir, jjExec, id := setup(t)
		jjExec("new")
		before := read(t, dir)
		w := apiPost(t, srv, "/api/file-write", req(id))
		assert.Equal(t, http.StatusConflict, w.Code)
		assert.Equal(t, codeWCMoved, code(w))
		assert.Equal(t, before, read(t, dir))
	})
	t.Run("new file: missing on both sides is fine", func(t *testing.T) {
		srv, dir, _, id := setup(t)
		r := req(id)
		r.Path = "new.txt"
		require.Equal(t, http.StatusOK, apiPost(t, srv, "/api/file-write", r).Code)
		assert.FileExists(t, filepath.Join(dir, "new.txt"))
	})
	t.Run("revset syntax is not an id", func(t *testing.T) {
		srv, _, _, id := setup(t)
		r := req(id)
		r.BaseCommitId = "all()"
		assert.Equal(t, http.StatusBadRequest, apiPost(t, srv, "/api/file-write", r).Code)
	})
}

// file-write's expect_commit_id against real jj: `@` is one copy of a divergent
// conflicted change, and the client writes that copy's resolution to `@`. The
// copies share the change id and the conflicted file's bytes, so only the
// commit tells them apart (review of #154, finding 1).
func TestIntegration_FileWriteDivergentCopy(t *testing.T) {
	setup := func(t *testing.T) (srv *Server, jjExec func(...string) string, change, one, two string) {
		r, jjExec := jjTestRepo(t)
		writeFile(t, r.RepoDir, "f.txt", "base\n")
		jjExec("commit", "-m", "base")
		writeFile(t, r.RepoDir, "f.txt", "left\n")
		jjExec("commit", "-m", "L")
		jjExec("new", `description(exact:"base\n")`, "-m", "R")
		writeFile(t, r.RepoDir, "f.txt", "right\n")
		jjExec("new", `description(exact:"L\n")`, `description(exact:"R\n")`, "-m", "C")
		op := strings.TrimSpace(jjExec("op", "log", "--no-graph", "--limit", "1", "-T", "id.short()"))
		jjExec("describe", "-r", `description(exact:"C\n")`, "-m", "C one")
		jjExec("describe", "-r", `description(exact:"C\n")`, "-m", "C two", "--at-op", op)
		one, two = copyOf(t, jjExec, "C one").CommitId, copyOf(t, jjExec, "C two").CommitId
		change = copyOf(t, jjExec, "C one").ChangeId
		require.Equal(t, change, copyOf(t, jjExec, "C two").ChangeId, "the copies share the change id")
		return NewServer(r, r.RepoDir), jjExec, change, one, two
	}
	show := func(jjExec func(...string) string, desc string) string {
		return jjExec("file", "show", "--ignore-working-copy", "-r", `description(exact:"`+desc+`\n")`, "f.txt")
	}
	write := func(t *testing.T, srv *Server, change, copy string) *httptest.ResponseRecorder {
		return apiPost(t, srv, "/api/file-write", fileWriteRequest{Path: "f.txt", Content: "resolved\n", ExpectChangeId: change, ExpectCommitId: copy, BaseCommitId: copy})
	}

	t.Run("@ moved outside onto the other copy: refused, neither copy written", func(t *testing.T) {
		srv, jjExec, change, one, two := setup(t)
		jjExec("edit", jj.PinRevision(two)) // the user opened C two's conflict at @ …
		jjExec("edit", jj.PinRevision(one)) // … then @ moved outside, before the log caught up
		w := write(t, srv, change, two)
		assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
		assert.Contains(t, w.Body.String(), codeWCMoved)
		assert.Contains(t, show(jjExec, "C one"), "<<<<<<<", "C one is untouched")
		assert.Contains(t, show(jjExec, "C two"), "<<<<<<<", "C two is untouched")
	})
	t.Run("@ is the copy: written there", func(t *testing.T) {
		srv, jjExec, change, _, two := setup(t)
		jjExec("edit", jj.PinRevision(two))
		w := write(t, srv, change, two)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal(t, "resolved\n", show(jjExec, "C two"))
		assert.Contains(t, show(jjExec, "C one"), "<<<<<<<")
	})
	// The diff panel's divergent writes send no change id (a divergent row has
	// none it can name), so the commit binding is all there is. `jj split` of
	// @ outside leaves @ on a new change whose evolog lists the opened copy:
	// that half is another change, not a later version of the copy.
	t.Run("@ split outside, its other half now @: refused", func(t *testing.T) {
		srv, jjExec, change, _, two := setup(t)
		jjExec("edit", jj.PinRevision(two))
		writeFile(t, srv.RepoDir, "other.txt", "x\n")
		jjExec("split", "-m", "first half", `root-file:"other.txt"`)
		at := strings.Split(strings.TrimSpace(jjExec(jj.Identity("@")...)), "\n")
		atId, ok := jj.ParseIdentity(at[len(at)-1])
		require.True(t, ok)
		require.NotEqual(t, change, atId.ChangeId, "@ is the split's new change")
		require.Contains(t, jjExec(jj.Lineage(atId.CommitId)...), two, "whose evolog lists the opened copy")
		w := apiPost(t, srv, "/api/file-write", fileWriteRequest{Path: "f.txt", Content: "resolved\n", ExpectCommitId: two, BaseCommitId: two})
		assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
		assert.NotContains(t, jjExec("file", "show", "--ignore-working-copy", "-r", "@", "f.txt"), "resolved")
	})
	t.Run("@ is the copy, snapshotted since (another file changed): written there", func(t *testing.T) {
		srv, jjExec, change, _, two := setup(t)
		jjExec("edit", jj.PinRevision(two))
		writeFile(t, srv.RepoDir, "other.txt", "x\n")
		jjExec("util", "snapshot")
		require.NotEqual(t, two, copyOf(t, jjExec, "C two").CommitId, "the snapshot gave the copy a new commit")
		w := write(t, srv, change, two)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal(t, "resolved\n", show(jjExec, "C two"))
		assert.Contains(t, show(jjExec, "C one"), "<<<<<<<")
	})
}

// file-write's expect_commit_id when one copy is an earlier version of the
// other: X described to X1, then `jj edit X` brings X back, divergent with X1,
// whose evolog lists X. Bound to X, a write must not land on X1 (review of
// #157, finding 1); bound to X1, not on X.
func TestIntegration_FileWriteRevivedCopy(t *testing.T) {
	setup := func(t *testing.T) (srv *Server, jjExec func(...string) string, x, x1 jj.RevIdentity) {
		r, jjExec := jjTestRepo(t)
		writeFile(t, r.RepoDir, "f.txt", "base\n")
		jjExec("commit", "-m", "base")
		writeFile(t, r.RepoDir, "f.txt", "left\n")
		jjExec("commit", "-m", "L")
		jjExec("new", `description(exact:"base\n")`, "-m", "R")
		writeFile(t, r.RepoDir, "f.txt", "right\n")
		jjExec("new", `description(exact:"L\n")`, `description(exact:"R\n")`, "-m", "X")
		x = copyOf(t, jjExec, "X")
		jjExec("describe", "-r", "@", "-m", "X1")
		x1 = copyOf(t, jjExec, "X1")
		jjExec("edit", jj.PinRevision(x.CommitId)) // X is visible again: divergent with X1
		require.Contains(t, jjExec(jj.Lineage(x1.CommitId)...), x.CommitId, "X1's evolog lists X")
		return NewServer(r, r.RepoDir), jjExec, x, x1
	}
	show := func(jjExec func(...string) string, desc string) string {
		return jjExec("file", "show", "--ignore-working-copy", "-r", `description(exact:"`+desc+`\n")`, "f.txt")
	}
	write := func(t *testing.T, srv *Server, copy jj.RevIdentity) *httptest.ResponseRecorder {
		return apiPost(t, srv, "/api/file-write", fileWriteRequest{Path: "f.txt", Content: "resolved\n", ExpectChangeId: copy.ChangeId, ExpectCommitId: copy.CommitId, BaseCommitId: copy.CommitId})
	}

	t.Run("opened the earlier version, @ moved outside to the later one: refused", func(t *testing.T) {
		srv, jjExec, x, x1 := setup(t)
		jjExec("edit", jj.PinRevision(x1.CommitId))
		w := write(t, srv, x)
		assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
		assert.Contains(t, show(jjExec, "X"), "<<<<<<<", "X is untouched")
		assert.Contains(t, show(jjExec, "X1"), "<<<<<<<", "X1 is untouched")
	})
	t.Run("opened the later version, @ moved outside to the earlier one: refused", func(t *testing.T) {
		srv, jjExec, _, x1 := setup(t)
		w := write(t, srv, x1) // @ is X
		assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
		assert.Contains(t, show(jjExec, "X"), "<<<<<<<")
		assert.Contains(t, show(jjExec, "X1"), "<<<<<<<")
	})
	// Once a snapshot (or a save) rewrites the revived X, X is hidden, and X1's
	// evolog lists it as the new version's does: neither is told from the
	// other as what X became, so the write is refused on both. Before, X1
	// passed, and the write landed in it.
	t.Run("opened the earlier version, rewritten since, @ moved outside to the later one: refused", func(t *testing.T) {
		srv, jjExec, x, x1 := setup(t)
		writeFile(t, srv.RepoDir, "other.txt", "x\n")
		jjExec("util", "snapshot")
		require.NotEqual(t, x.CommitId, copyOf(t, jjExec, "X").CommitId, "the snapshot hid X")
		jjExec("edit", jj.PinRevision(x1.CommitId))
		w := write(t, srv, x)
		assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
		assert.Contains(t, w.Body.String(), codeWCMoved)
		assert.Contains(t, show(jjExec, "X1"), "<<<<<<<", "X1 is untouched")
	})
	t.Run("opened the earlier version, rewritten since, @ still on it: refused too", func(t *testing.T) {
		srv, jjExec, x, _ := setup(t)
		writeFile(t, srv.RepoDir, "other.txt", "x\n")
		jjExec("util", "snapshot")
		w := write(t, srv, x)
		assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
		assert.Contains(t, show(jjExec, "X"), "<<<<<<<")
	})
}

// copyOf is the one visible commit described desc. The last line: jj's first
// command after a concurrent operation reports, before its output, that it
// resolved it.
func copyOf(t *testing.T, jjExec func(...string) string, desc string) jj.RevIdentity {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(jjExec(jj.Identity(`description(exact:"`+desc+`\n")`)...)), "\n")
	id, ok := jj.ParseIdentity(lines[len(lines)-1])
	require.True(t, ok, "one commit described %q", desc)
	return id
}

// merge-resolve's base_commit_id against real jj: a conflict at a revision other
// than @ that changed outside after lightjj read it is not replaced; one whose
// revision was only rewritten (the file the same) is resolved.
func TestIntegration_MergeResolveBase(t *testing.T) {
	// Stands in for lightjj --copy-file=<src> $output (cmd/lightjj/copy_file.go).
	copyTool := filepath.Join(t.TempDir(), "copy-file")
	require.NoError(t, os.WriteFile(copyTool, []byte("#!/bin/sh\ncp \"${1#--copy-file=}\" \"$2\"\n"), 0o755))

	type repo struct {
		srv    *Server
		jjExec func(...string) string
		left   string // change_id of the merge's first parent
		merge  string // change_id of the conflicted merge, @'s parent
		top    string // change_id of @
		read   string // commit_id the conflict was read at
	}
	ident := func(jjExec func(...string) string, rev string) jj.RevIdentity {
		id, ok := jj.ParseIdentity(jjExec(jj.SnapshotIdentity(rev)...))
		require.True(t, ok)
		return id
	}
	setup := func(t *testing.T) repo {
		r, jjExec := jjTestRepo(t)
		writeFile(t, r.RepoDir, "f.txt", "base\n")
		jjExec("commit", "-m", "base")
		base := ident(jjExec, "@-").ChangeId
		writeFile(t, r.RepoDir, "f.txt", "left\n")
		jjExec("commit", "-m", "left")
		left := ident(jjExec, "@-").ChangeId
		jjExec("new", base)
		writeFile(t, r.RepoDir, "f.txt", "right\n")
		jjExec("commit", "-m", "right")
		jjExec("new", left, ident(jjExec, "@-").ChangeId, "-m", "merge")
		jjExec("new")
		writeFile(t, r.RepoDir, "top.txt", "x\n") // not empty, so `jj edit` away keeps it
		srv := NewServer(r, r.RepoDir)
		srv.SelfBinary = copyTool
		m := ident(jjExec, "@-")
		require.Contains(t, jjExec("file", "show", "-r", m.CommitId, "f.txt"), "<<<<<<<")
		return repo{srv, jjExec, left, m.ChangeId, ident(jjExec, "@").ChangeId, m.CommitId}
	}
	resolve := func(t *testing.T, r repo, base string) *httptest.ResponseRecorder {
		return apiPost(t, r.srv, "/api/merge-resolve", mergeResolveRequest{Revision: r.merge, Path: "f.txt", Content: "mine\n", BaseCommitId: base})
	}
	fileAt := func(r repo, rev string) string {
		return r.jjExec("file", "show", "-r", rev, "f.txt", "--ignore-working-copy")
	}
	resp := func(w *httptest.ResponseRecorder) map[string]string {
		var m map[string]string
		_ = json.Unmarshal(w.Body.Bytes(), &m)
		return m
	}

	t.Run("nothing changed: resolves without moving @, returns the next base", func(t *testing.T) {
		r := setup(t)
		w := resolve(t, r, r.read)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal(t, "mine\n", fileAt(r, r.merge))
		assert.Equal(t, r.top, ident(r.jjExec, "@").ChangeId)
		assert.Equal(t, ident(r.jjExec, r.merge).CommitId, resp(w)["commit_id"])
	})
	t.Run("a parent rewritten outside so the conflict holds other sides: refused and kept", func(t *testing.T) {
		r := setup(t)
		r.jjExec("edit", r.left)
		writeFile(t, r.srv.RepoDir, "f.txt", "left v2\n")
		r.jjExec("edit", r.top)
		w := resolve(t, r, r.read)
		assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
		assert.Equal(t, codeContentChanged, resp(w)["code"])
		assert.Contains(t, fileAt(r, r.merge), "left v2")
	})
	t.Run("resolved by hand outside: refused and kept", func(t *testing.T) {
		r := setup(t)
		r.jjExec("edit", r.merge)
		writeFile(t, r.srv.RepoDir, "f.txt", "by hand\n")
		r.jjExec("edit", r.top)
		w := resolve(t, r, r.read)
		assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
		assert.Equal(t, codeContentChanged, resp(w)["code"])
		assert.Equal(t, "by hand\n", fileAt(r, r.merge))
	})
	t.Run("only described outside (the file the same): resolves", func(t *testing.T) {
		r := setup(t)
		r.jjExec("describe", r.merge, "-m", "merge, described outside")
		w := resolve(t, r, r.read)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal(t, "mine\n", fileAt(r, r.merge))
	})
	t.Run("the old commit, rewritten outside, is hidden: refused, not brought back", func(t *testing.T) {
		r := setup(t)
		r.jjExec("describe", r.merge, "-m", "merge, described outside")
		w := apiPost(t, r.srv, "/api/merge-resolve", mergeResolveRequest{Revision: r.read, Path: "f.txt", Content: "mine\n", BaseCommitId: r.read})
		assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
		assert.Equal(t, codeRevisionChanged, resp(w)["code"])
		assert.Contains(t, fileAt(r, r.merge), "<<<<<<<")
	})
	// The check's own snapshot is what sees a file edited on disk at @ with no jj
	// command run since: without it, the identity read (--ignore-working-copy)
	// finds the commit the conflict was read at, and jj resolve then snapshots
	// the edit itself and replaces it.
	t.Run("@ edited on disk only, markers kept: refused and kept", func(t *testing.T) {
		r := setup(t)
		r.jjExec("edit", r.merge)
		r.read = ident(r.jjExec, "@").CommitId // the edit leaves the merge's commit as it was
		onDisk := strings.Replace(fileAt(r, r.merge), "left\n", "left, by hand\n", 1)
		require.Contains(t, onDisk, "left, by hand")
		writeFile(t, r.srv.RepoDir, "f.txt", onDisk)
		w := resolve(t, r, r.read)
		assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
		assert.Equal(t, codeContentChanged, resp(w)["code"])
		got, err := os.ReadFile(filepath.Join(r.srv.RepoDir, "f.txt"))
		require.NoError(t, err)
		assert.Contains(t, string(got), "left, by hand")
		assert.Contains(t, fileAt(r, r.merge), "left, by hand", "the check's snapshot recorded the edit")
	})
	t.Run("abandoned outside: refused as changed", func(t *testing.T) {
		r := setup(t)
		r.jjExec("abandon", r.merge)
		w := resolve(t, r, r.read)
		assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
		assert.Equal(t, codeRevisionChanged, resp(w)["code"])
	})
	t.Run("a stale working copy: jj's error, not a change", func(t *testing.T) {
		r := setup(t)
		// Changing this workspace's @ from another one leaves its working copy stale
		// (a new tree: a description alone, jj takes in silently).
		other := filepath.Join(t.TempDir(), "other")
		r.jjExec("workspace", "add", other)
		writeFile(t, other, "g.txt", "from the other workspace\n")
		r.jjExec("-R", other, "squash", "--into", r.top, "-m", "top")
		w := resolve(t, r, r.read)
		assert.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
		assert.Empty(t, resp(w)["code"])
		assert.Contains(t, resp(w)["error"], "stale")
		assert.Contains(t, fileAt(r, r.merge), "<<<<<<<")
	})
}

// merge-resolve's `side` against real jj: the request the diff panel and the
// merge view send when the result is a whole side that is empty. jj
// materializes a side that deleted the file and one that emptied it alike (no
// lines), so the fix rests on jj's `:ours`/`:theirs` keeping each side as it is:
// a deleted file deleted, an emptied one empty. Not at @ and at @, and in SSH
// mode (no repo dir, no copy tool), where a written result would 501.
func TestIntegration_MergeResolveSide(t *testing.T) {
	ident := func(jjExec func(...string) string, rev string) jj.RevIdentity {
		id, ok := jj.ParseIdentity(jjExec(jj.SnapshotIdentity(rev)...))
		require.True(t, ok)
		return id
	}
	type repo struct {
		r      *runner.LocalRunner
		jjExec func(...string) string
		merge  string // change_id of the conflicted merge, @'s parent
		top    string // change_id of @
	}
	// ours (side #1, the first parent) modifies d.txt and e.txt; theirs deletes
	// d.txt and empties e.txt.
	setup := func(t *testing.T) repo {
		r, jjExec := jjTestRepo(t)
		writeFile(t, r.RepoDir, "d.txt", "base\n")
		writeFile(t, r.RepoDir, "e.txt", "base\n")
		jjExec("commit", "-m", "base")
		base := ident(jjExec, "@-").ChangeId
		writeFile(t, r.RepoDir, "d.txt", "left\n")
		writeFile(t, r.RepoDir, "e.txt", "left\n")
		jjExec("commit", "-m", "left")
		left := ident(jjExec, "@-").ChangeId
		jjExec("new", base)
		require.NoError(t, os.Remove(filepath.Join(r.RepoDir, "d.txt")))
		writeFile(t, r.RepoDir, "e.txt", "")
		jjExec("commit", "-m", "right")
		jjExec("new", left, ident(jjExec, "@-").ChangeId, "-m", "merge")
		jjExec("new")
		writeFile(t, r.RepoDir, "top.txt", "x\n")
		m := ident(jjExec, "@-")
		conflicted := jjExec("resolve", "--list", "-r", m.CommitId)
		require.Contains(t, conflicted, "d.txt")
		require.Contains(t, conflicted, "e.txt")
		return repo{r, jjExec, m.ChangeId, ident(jjExec, "@").ChangeId}
	}
	files := func(r repo, rev string) []string {
		return strings.Fields(r.jjExec("file", "list", "-r", rev, "--ignore-working-copy"))
	}
	fileAt := func(r repo, rev, path string) string {
		return r.jjExec("file", "show", "-r", rev, path, "--ignore-working-copy")
	}
	// As the UI sends it: the merge by change_id, bound to the commit it read.
	resolve := func(t *testing.T, srv *Server, r repo, path, side string) {
		t.Helper()
		base := ident(r.jjExec, r.merge).CommitId
		w := apiPost(t, srv, "/api/merge-resolve", mergeResolveRequest{Revision: r.merge, Path: path, Side: side, BaseCommitId: base})
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	}
	for _, mode := range []struct {
		name string
		srv  func(r repo) *Server
	}{
		{"local", func(r repo) *Server { return NewServer(r.r, r.r.RepoDir) }},
		{"ssh", func(r repo) *Server { return NewServer(r.r, "") }}, // no repo dir, no SelfBinary
	} {
		t.Run(mode.name, func(t *testing.T) {
			t.Run("not at @: theirs deletes the file it deleted, @ stays", func(t *testing.T) {
				r := setup(t)
				resolve(t, mode.srv(r), r, "d.txt", "theirs")
				assert.NotContains(t, files(r, r.merge), "d.txt")
				assert.NotContains(t, r.jjExec("resolve", "--list", "-r", r.merge), "d.txt")
				assert.Equal(t, r.top, ident(r.jjExec, "@").ChangeId)
			})
			t.Run("not at @: theirs leaves the file it emptied empty", func(t *testing.T) {
				r := setup(t)
				resolve(t, mode.srv(r), r, "e.txt", "theirs")
				assert.Contains(t, files(r, r.merge), "e.txt")
				assert.Equal(t, "", fileAt(r, r.merge, "e.txt"))
			})
			t.Run("not at @: ours keeps the modified file", func(t *testing.T) {
				r := setup(t)
				resolve(t, mode.srv(r), r, "d.txt", "ours")
				assert.Equal(t, "left\n", fileAt(r, r.merge, "d.txt"))
			})
			t.Run("at @: theirs deletes the file from the commit and the disk", func(t *testing.T) {
				r := setup(t)
				r.jjExec("edit", r.merge)
				resolve(t, mode.srv(r), r, "d.txt", "theirs")
				assert.NotContains(t, files(r, "@"), "d.txt")
				_, err := os.Stat(filepath.Join(r.r.RepoDir, "d.txt"))
				assert.True(t, os.IsNotExist(err), "d.txt is gone from the working copy: %v", err)
				assert.Equal(t, r.merge, ident(r.jjExec, "@").ChangeId)
			})
		})
	}
}

// describe/commit base_commit_id against real jj: a description changed outside
// while the editor was open is refused; a rewrite that kept it is not.
func TestIntegration_DescriptionBase(t *testing.T) {
	setup := func(t *testing.T) (*Server, string, func(...string) string, string) {
		r, jjExec := jjTestRepo(t)
		jjExec("describe", "-m", "opened with")
		id, ok := jj.ParseIdentity(jjExec(jj.SnapshotIdentity("@")...))
		require.True(t, ok)
		return NewServer(r, ""), r.RepoDir, jjExec, id.CommitId
	}
	desc := func(jjExec func(...string) string) string {
		return strings.TrimSpace(jjExec("log", "--no-graph", "-r", "@", "-T", "description", "--ignore-working-copy"))
	}
	code := func(w *httptest.ResponseRecorder) string {
		var m map[string]string
		_ = json.Unmarshal(w.Body.Bytes(), &m)
		return m["code"]
	}
	for _, write := range []struct {
		name string
		post func(*testing.T, *Server, string) *httptest.ResponseRecorder
	}{
		{"describe", func(t *testing.T, srv *Server, base string) *httptest.ResponseRecorder {
			return apiPost(t, srv, "/api/describe", describeRequest{Revision: "@", Description: "mine", BaseCommitId: base})
		}},
		{"commit", func(t *testing.T, srv *Server, base string) *httptest.ResponseRecorder {
			return apiPost(t, srv, "/api/commit", commitRequest{Message: "mine", BaseCommitId: base})
		}},
	} {
		t.Run(write.name+": described outside meanwhile is refused and kept", func(t *testing.T) {
			srv, _, jjExec, base := setup(t)
			jjExec("describe", "-m", "written outside")
			w := write.post(t, srv, base)
			assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
			assert.Equal(t, codeContentChanged, code(w))
			assert.Equal(t, "written outside", desc(jjExec))
		})
		t.Run(write.name+": files changed meanwhile (base now hidden) still writes", func(t *testing.T) {
			srv, dir, jjExec, base := setup(t)
			writeFile(t, dir, "f.txt", "edited\n")
			jjExec("util", "snapshot")
			w := write.post(t, srv, base)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			if write.name == "describe" {
				assert.Equal(t, "mine", desc(jjExec))
			} else {
				assert.Equal(t, "mine", strings.TrimSpace(jjExec("log", "--no-graph", "-r", "@-", "-T", "description", "--ignore-working-copy")))
			}
		})
		t.Run(write.name+": no base, no check", func(t *testing.T) {
			srv, _, jjExec, _ := setup(t)
			jjExec("describe", "-m", "written outside")
			assert.Equal(t, http.StatusOK, write.post(t, srv, "").Code)
		})
	}
}

// lateWrite holds the first file write back until free is closed.
type lateWrite struct {
	*runner.LocalRunner
	held          atomic.Bool
	reached, free chan struct{}
}

func (r *lateWrite) WriteFile(ctx context.Context, path string, content []byte) error {
	if !r.held.Swap(true) {
		close(r.reached)
		<-r.free
	}
	return r.LocalRunner.WriteFile(ctx, path, content)
}

// A save's write stalls (SSH) and its connection is lost. The page sends it
// again, and the user then saves newer text: the stalled write must not land on
// top of that.
func TestIntegration_StalledFileWriteKeepsNewerSave(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	writeFile(t, r.RepoDir, "f.txt", "base\n")
	id, ok := jj.ParseIdentity(jjExec(jj.SnapshotIdentity("@")...))
	require.True(t, ok)
	late := &lateWrite{LocalRunner: r, reached: make(chan struct{}), free: make(chan struct{})}
	srv := NewServer(late, r.RepoDir)
	save := func(content, base string) *httptest.ResponseRecorder {
		return apiPost(t, srv, "/api/file-write", fileWriteRequest{Path: "f.txt", Content: content, ExpectChangeId: id.ChangeId, BaseCommitId: base})
	}

	var first, again, newer *httptest.ResponseRecorder
	var wg sync.WaitGroup
	wg.Go(func() { first = save("A\n", id.CommitId) })
	<-late.reached
	rest := make(chan struct{})
	wg.Go(func() {
		defer close(rest)
		again = save("A\n", id.CommitId)
		var saved map[string]string
		_ = json.Unmarshal(again.Body.Bytes(), &saved)
		newer = save("A\nB\n", saved["commit_id"])
	})
	select { // they wait for the first; without that, both are done before it lands
	case <-rest:
	case <-time.After(2 * time.Second):
	}
	close(late.free)
	wg.Wait()

	assert.Equal(t, []int{200, 200, 200}, []int{first.Code, again.Code, newer.Code})
	got, err := os.ReadFile(filepath.Join(r.RepoDir, "f.txt"))
	require.NoError(t, err)
	assert.Equal(t, "A\nB\n", string(got))
}

// The page sends a describe again when its answer never came. The first may
// still be running then: both succeed, and the change stays one. This can pass
// by luck without the lock that makes one wait for the other (describeMu);
// TestWritesSentAgain_OneAtATime is the test for that.
func TestIntegration_DescribeSentTwice(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	jjExec("describe", "-m", "opened with")
	id, ok := jj.ParseIdentity(jjExec(jj.SnapshotIdentity("@")...))
	require.True(t, ok)
	jjExec("new")
	srv := NewServer(r, "")
	req := describeRequest{Revision: id.ChangeId, Description: "mine", BaseCommitId: id.CommitId}

	codes := make([]int, 2)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Go(func() { codes[i] = apiPost(t, srv, "/api/describe", req).Code })
	}
	wg.Wait()
	assert.Equal(t, []int{200, 200}, codes)
	assert.Equal(t, "mine\n", jjExec("log", "--no-graph", "-r", "change_id("+id.ChangeId+")", "-T", "description"))
}

// commit's expect_change_id / expect_commit_id against real jj: the message goes
// only to the change it was written for, and a rewrite of that change isn't a move.
func TestIntegration_CommitExpectsWorkingCopy(t *testing.T) {
	at := func(t *testing.T, jjExec func(...string) string) jj.RevIdentity {
		id, ok := jj.ParseIdentity(jjExec(jj.Identity("@")...))
		require.True(t, ok)
		return id
	}
	log := func(jjExec func(...string) string) string {
		return jjExec("log", "--no-graph", "-r", "all()", "-T", `description.first_line() ++ "\n"`, "--ignore-working-copy")
	}
	refused := func(t *testing.T, w *httptest.ResponseRecorder, jjExec func(...string) string) {
		assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
		assert.Contains(t, w.Body.String(), codeWCMoved)
		assert.NotEmpty(t, w.Header().Get("X-JJ-Op-Id"), "tells the client to reload")
		assert.NotContains(t, log(jjExec), "mine", "nothing was committed")
	}

	// @ without a description, as it usually is: the base check can't tell two
	// such changes apart.
	setup := func(t *testing.T) (*Server, func(...string) string, commitRequest) {
		r, jjExec := jjTestRepo(t)
		writeFile(t, r.RepoDir, "f.txt", "1\n")
		jjExec("util", "snapshot")
		opened := at(t, jjExec)
		return NewServer(r, r.RepoDir), jjExec, commitRequest{Message: "mine", BaseCommitId: opened.CommitId, ExpectChangeId: opened.ChangeId}
	}
	for name, move := range map[string]func(*testing.T, *Server, func(...string) string){
		"jj new": func(_ *testing.T, _ *Server, jjExec func(...string) string) { jjExec("new") },
		"jj edit": func(_ *testing.T, _ *Server, jjExec func(...string) string) {
			jjExec("new", "root()", "--no-edit", "-m", "other")
			jjExec("edit", `description(exact:"other\n")`)
		},
		// jj learns of this one only at its next snapshot.
		"git commit in a colocated repo": func(t *testing.T, srv *Server, _ func(...string) string) {
			for _, args := range [][]string{{"add", "f.txt"}, {"-c", "user.name=T", "-c", "user.email=t@test", "commit", "-qm", "by git"}} {
				cmd := exec.Command("git", args...)
				cmd.Dir = srv.RepoDir
				out, err := cmd.CombinedOutput()
				require.NoError(t, err, string(out))
			}
		},
	} {
		t.Run("@ moved by "+name+": refused", func(t *testing.T) {
			srv, jjExec, req := setup(t)
			move(t, srv, jjExec)
			refused(t, apiPost(t, srv, "/api/commit", req), jjExec)
			refused(t, apiPost(t, srv, "/api/commit", req), jjExec) // and again
		})
	}
	for name, rewrite := range map[string]func(*testing.T, *Server, func(...string) string){
		"nothing happened": func(*testing.T, *Server, func(...string) string) {},
		"files changed, not snapshotted yet": func(t *testing.T, srv *Server, _ func(...string) string) {
			writeFile(t, srv.RepoDir, "f.txt", "2\n")
		},
		"rebased": func(_ *testing.T, _ *Server, jjExec func(...string) string) {
			jjExec("new", "root()", "--no-edit", "-m", "base")
			jjExec("rebase", "-r", "@", "-d", `description(exact:"base\n")`)
		},
		// @ is then an earlier version of the change than the one opened.
		"its last snapshot undone": func(t *testing.T, srv *Server, jjExec func(...string) string) {
			jjExec("undo")
		},
		"@ moved away and back": func(_ *testing.T, _ *Server, jjExec func(...string) string) {
			was := at(t, jjExec).ChangeId
			jjExec("new")
			jjExec("edit", was)
		},
	} {
		t.Run(name+": committed", func(t *testing.T) {
			srv, jjExec, req := setup(t)
			rewrite(t, srv, jjExec)
			w := apiPost(t, srv, "/api/commit", req)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			parent, ok := jj.ParseIdentity(jjExec(jj.Identity("@-")...))
			require.True(t, ok)
			assert.Equal(t, req.ExpectChangeId, parent.ChangeId)
			assert.Contains(t, log(jjExec), "mine")
		})
	}

	// Two copies of one change: the change id names both.
	divergent := func(t *testing.T) (*Server, func(...string) string, commitRequest, string) {
		r, jjExec := jjTestRepo(t)
		writeFile(t, r.RepoDir, "f.txt", "1\n")
		op := strings.TrimSpace(jjExec("op", "log", "--no-graph", "--limit", "1", "-T", "id.short()"))
		jjExec("metaedit", "--author-timestamp", "2001-01-01T00:00:00Z")
		one := at(t, jjExec).CommitId
		jjExec("metaedit", "--author-timestamp", "2002-02-02T00:00:00Z", "--at-op", op)
		jjExec("log") // merges the two operations, and says so on stderr
		two := strings.TrimSpace(jjExec("log", "--no-graph", "-r", "mutable() ~ "+one, "-T", "commit_id.short()"))
		jjExec("edit", jj.PinRevision(two))
		return NewServer(r, r.RepoDir), jjExec, commitRequest{Message: "mine", BaseCommitId: two, ExpectCommitId: two}, one
	}
	t.Run("divergent, @ moved to the other copy: refused", func(t *testing.T) {
		srv, jjExec, req, one := divergent(t)
		jjExec("edit", jj.PinRevision(one))
		refused(t, apiPost(t, srv, "/api/commit", req), jjExec)
	})
	t.Run("divergent, files of the copy changed: committed", func(t *testing.T) {
		srv, jjExec, req, _ := divergent(t)
		writeFile(t, srv.RepoDir, "f.txt", "2\n")
		w := apiPost(t, srv, "/api/commit", req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Contains(t, log(jjExec), "mine")
	})
}

// A push that names nothing takes the bookmarks up to @, so it is refused once @
// is another change. The repository has no remote: a push that gets past the
// check fails in jj with nothing sent, and says so in its stream.
func TestIntegration_PushExpectsWorkingCopy(t *testing.T) {
	setup := func(t *testing.T) (*Server, func(...string) string, gitPushRequest) {
		r, jjExec := jjTestRepo(t)
		jjExec("describe", "-m", "other")
		jjExec("new", "root()", "-m", "mine")
		writeFile(t, r.RepoDir, "f.txt", "1\n")
		jjExec("util", "snapshot")
		opened, ok := jj.ParseIdentity(jjExec(jj.Identity("@")...))
		require.True(t, ok)
		return NewServer(r, r.RepoDir), jjExec, gitPushRequest{ExpectChangeId: opened.ChangeId}
	}
	for name, move := range map[string]func(func(...string) string){
		"jj edit": func(jjExec func(...string) string) { jjExec("edit", `description(exact:"other\n")`) },
		"jj new":  func(jjExec func(...string) string) { jjExec("new") },
	} {
		t.Run("@ moved by "+name+": refused", func(t *testing.T) {
			srv, jjExec, req := setup(t)
			move(jjExec)
			w := apiPost(t, srv, "/api/git/push", req)
			assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
			assert.Contains(t, w.Body.String(), codeWCMoved)
		})
	}
	for name, rewrite := range map[string]func(*Server, func(...string) string){
		"files changed, not snapshotted yet": func(srv *Server, _ func(...string) string) { writeFile(t, srv.RepoDir, "f.txt", "2\n") },
		"described":                          func(_ *Server, jjExec func(...string) string) { jjExec("describe", "-m", "better") },
	} {
		t.Run(name+": goes on to jj", func(t *testing.T) {
			srv, jjExec, req := setup(t)
			rewrite(srv, jjExec)
			w := apiPost(t, srv, "/api/git/push", req)
			assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
			assert.Contains(t, w.Body.String(), `"done":true`)
			assert.Contains(t, w.Body.String(), "remote", "jj's own refusal: there is no remote")
		})
	}
}

func TestIntegration_ExpectHeader(t *testing.T) {
	post := func(srv *Server, expect string, files ...string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(splitRequest{Revision: "@", Files: files})
		r := httptest.NewRequest("POST", "/api/split", bytes.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set(expectHeader, expect)
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, r)
		return w
	}
	r, jjExec := jjTestRepo(t)
	writeFile(t, r.RepoDir, "a.txt", "a\n")
	writeFile(t, r.RepoDir, "b.txt", "b\n")
	jjExec("util", "snapshot")
	srv := NewServer(r, "")
	seen, ok := jj.ParseIdentity(jjExec(jj.SnapshotIdentity("@")...))
	require.True(t, ok)
	expect := seen.ChangeId + "=" + seen.CommitId

	// The reviewer looked at `seen`; an edit lands before they press Enter.
	writeFile(t, r.RepoDir, "unreviewed.txt", "x\n")
	w := post(srv, expect, "a.txt")
	assert.Equal(t, http.StatusConflict, w.Code)
	assert.Contains(t, w.Body.String(), codeRevisionChanged)
	assert.NotEmpty(t, w.Header().Get("X-JJ-Op-Id"), "tells the client to reload")
	now, _ := jj.ParseIdentity(jjExec(jj.SnapshotIdentity("@")...))
	assert.Equal(t, seen.ChangeId, now.ChangeId, "nothing was split")

	// The superseded commit id still resolves — as a hidden commit.
	assert.Equal(t, http.StatusConflict, post(srv, seen.CommitId+"="+seen.CommitId, "a.txt").Code)
	// The commit as the log showed it, whole: a prefix of it is not what was seen.
	// (Before the split below, which rewrites @: after it, any stale entry is refused.)
	assert.Equal(t, http.StatusConflict, post(srv, now.ChangeId+"="+now.CommitId[:4], "a.txt").Code)
	// Looked at what's there now → goes through.
	assert.Equal(t, http.StatusOK, post(srv, now.ChangeId+"="+now.CommitId, "a.txt").Code)
	// Malformed, revset-shaped or more than the log ever serves → 400, nothing runs.
	over := strings.TrimSuffix(strings.Repeat(now.ChangeId+"="+now.CommitId+",", maxExpect+1), ",")
	long := strings.Repeat("k", 64) + "=" + strings.Repeat("a", 64) + ","
	for _, bad := range []string{"@=" + now.CommitId, "all()=abc", "abc", "a=b,", over, strings.Repeat(long, 300)} {
		assert.Equal(t, http.StatusBadRequest, post(srv, bad, "a.txt").Code, bad)
	}
}

// A squash of many revisions sends one entry per source. Every entry is checked
// (one jj call, not one per entry), well past the 32 the header once took: a
// source rewritten anywhere in the list refuses the whole squash.
func TestIntegration_ExpectHeaderManyRevisions(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()
	const n = 40
	for i := range n {
		writeFile(t, r.RepoDir, fmt.Sprintf("f%d.txt", i), "x\n")
		jjExec("commit", "-m", fmt.Sprintf("c%d", i))
	}
	srv := NewServer(r, "")
	rows := getLogRows(t, srv, "revset="+url.QueryEscape("mutable() & ~@"))
	require.Len(t, rows, n)
	var sources, expect []string
	for _, row := range rows {
		sources = append(sources, row.Commit.ChangeId)
		expect = append(expect, row.Commit.ChangeId+"="+row.Commit.CommitId)
	}
	post2 := func(header string, revs []string, dest string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(squashRequest{Revisions: revs, Destination: dest})
		req := httptest.NewRequest("POST", "/api/squash", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(expectHeader, header)
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, req)
		return w
	}
	post := func(dest string) *httptest.ResponseRecorder {
		return post2(strings.Join(expect[1:], ","), sources[1:], dest)
	}
	files := func(rev string) string {
		return jjExec("log", "--no-graph", "--ignore-working-copy", "-r", rev, "-T", `self.diff().files().map(|f| f.path()).join(" ")`)
	}
	oldest := sources[n-1]

	// Only the last entry is stale: it names another source's commit.
	last := expect[n-1]
	expect[n-1] = oldest + "=" + rows[n-2].Commit.CommitId
	w := post(sources[0])
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	expect[n-1] = last
	// Up to the cap, all of one request is checked, a command line's worth of
	// entries per jj call: a stale entry in the last call refuses it too.
	full := strings.TrimSuffix(strings.Repeat(expect[1]+",", maxExpect), ",")
	staleLast := strings.TrimSuffix(full, expect[1]) + sources[1] + "=" + rows[2].Commit.CommitId
	rev, cmt, _ := strings.Cut(expect[1], "=")
	require.Greater(t, len(jj.BatchExpectations(slices.Repeat([]jj.Expectation{{Rev: rev, CommitId: cmt}}, maxExpect), jj.ExpectRevsetBudget)), 1, "the cap takes more than one jj call")
	w = post2(staleLast, sources[1:2], sources[0])
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	w = post2(full, sources[1:2], sources[0])
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	rows = getLogRows(t, srv, "revset="+url.QueryEscape("mutable() & ~@"))
	require.Len(t, rows, n-1, "that squash ran")
	sources, expect = sources[:0], expect[:0]
	for _, row := range rows {
		sources = append(sources, row.Commit.ChangeId)
		expect = append(expect, row.Commit.ChangeId+"="+row.Commit.CommitId)
	}
	oldest = sources[len(sources)-1]

	// The oldest source is rewritten outside after the user looked.
	jjExec("describe", "-r", jj.PinRevision(oldest), "-m", "rewritten outside")
	w = post(sources[0])
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), codeRevisionChanged)
	assert.Contains(t, w.Body.String(), fmt.Sprintf("one of %d revisions", len(sources)-1))
	assert.Equal(t, "f38.txt f39.txt", files(jj.PinRevision(sources[0])), "nothing more was squashed")

	// Looked again: all entries hold, and the squash goes through.
	rows = getLogRows(t, srv, "revset="+url.QueryEscape("mutable() & ~@"))
	expect = expect[:0]
	for _, row := range rows {
		expect = append(expect, row.Commit.ChangeId+"="+row.Commit.CommitId)
	}
	w = post(sources[0])
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Len(t, strings.Fields(files(jj.PinRevision(sources[0]))), n, "every source's file moved")
}

// divergentX sets up a repo where x is divergent ("x one", "x two") and "other"
// sits on root, out of its way.
func divergentX(t *testing.T) (srv *Server, jjExec func(...string) string, copies []parser.GraphRow, other string) {
	r, jjExec := jjTestRepo(t)
	writeFile(t, r.RepoDir, "x.txt", "x\n")
	jjExec("commit", "-m", "x")
	op := strings.TrimSpace(jjExec("op", "log", "--no-graph", "--limit", "1", "-T", "id.short()"))
	jjExec("describe", "-r", "@-", "-m", "x one")
	jjExec("describe", "-r", "@-", "-m", "x two", "--at-op", op) // concurrent: x is divergent
	jjExec("new", "root()", "-m", "other")
	srv = NewServer(r, "")
	rows := getLogRows(t, srv, "revset=all()")
	copies = []parser.GraphRow{findRow(t, rows, "x one"), findRow(t, rows, "x two")}
	require.True(t, copies[0].Commit.Divergent)
	return srv, jjExec, copies, findRow(t, rows, "other").Commit.ChangeId
}

// copiesOfX counts the visible commits whose description starts "x " (divergentX).
func copiesOfX(jjExec func(...string) string) int {
	out := jjExec("log", "--no-graph", "--ignore-working-copy", "-r", "description(substring:'x ')", "-T", `commit_id ++ "\n"`)
	return strings.Count(out, "\n")
}

// A divergent revision is sent by commit id, which names that commit even after
// a rewrite hides it — and rebasing a hidden commit, or onto one, brings it
// back: one more copy of the change, which the user never saw. The rebase mode
// sends those operands as expectations; the server refuses once one is hidden.
func TestIntegration_RebaseDivergentOperandRewrittenOutside(t *testing.T) {
	setup := divergentX
	rebase := func(srv *Server, rev, dest, expect string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(rebaseRequest{Revisions: []string{rev}, Destination: dest, SourceMode: "-r", TargetMode: "-d"})
		req := httptest.NewRequest("POST", "/api/rebase", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if expect != "" {
			req.Header.Set(expectHeader, expect)
		}
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, req)
		return w
	}
	t.Run("premise: jj itself brings a hidden source back", func(t *testing.T) {
		_, jjExec, copies, other := setup(t)
		seen := copies[0].Commit.CommitId
		jjExec("describe", "-r", jj.PinRevision(seen), "-m", "x one, rewritten outside")
		require.Equal(t, 2, copiesOfX(jjExec))
		jjExec("rebase", "-r", jj.PinRevision(seen), "-d", other)
		assert.Equal(t, 3, copiesOfX(jjExec), "jj no longer revives a hidden commit named by id — revisit the rebase mode's expect and checkHidden")
	})
	// So a source is checked even unguarded (checkHidden).
	t.Run("unguarded, a hidden source is refused anyway", func(t *testing.T) {
		srv, jjExec, copies, other := setup(t)
		seen := copies[0].Commit.CommitId
		jjExec("describe", "-r", jj.PinRevision(seen), "-m", "x one, rewritten outside")
		w := rebase(srv, seen, other, "")
		require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
		assert.Contains(t, w.Body.String(), codeHiddenRevision)
		assert.Equal(t, 2, copiesOfX(jjExec))
	})
	t.Run("premise: jj itself brings a hidden destination back", func(t *testing.T) {
		_, jjExec, copies, other := setup(t)
		dest := copies[1].Commit.CommitId
		jjExec("describe", "-r", jj.PinRevision(dest), "-m", "x two, rewritten outside")
		jjExec("rebase", "-r", other, "-d", jj.PinRevision(dest))
		assert.Equal(t, 3, copiesOfX(jjExec), "jj no longer revives a hidden destination — revisit checkHidden")
	})
	// So a destination is checked even unguarded (checkHidden).
	t.Run("unguarded, a hidden destination is refused anyway", func(t *testing.T) {
		srv, jjExec, copies, other := setup(t)
		dest := copies[1].Commit.CommitId
		jjExec("describe", "-r", jj.PinRevision(dest), "-m", "x two, rewritten outside")
		w := rebase(srv, other, dest, "")
		require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
		assert.Contains(t, w.Body.String(), codeHiddenRevision)
		assert.Equal(t, 2, copiesOfX(jjExec))
	})
	t.Run("source rewritten outside: refused", func(t *testing.T) {
		srv, jjExec, copies, other := setup(t)
		seen := copies[0].Commit.CommitId
		jjExec("describe", "-r", jj.PinRevision(seen), "-m", "x one, rewritten outside")
		w := rebase(srv, seen, other, seen+"="+seen)
		assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
		assert.Contains(t, w.Body.String(), codeRevisionChanged)
		assert.Equal(t, 2, copiesOfX(jjExec))
	})
	t.Run("destination rewritten outside: refused", func(t *testing.T) {
		srv, jjExec, copies, other := setup(t)
		dest := copies[1].Commit.CommitId
		jjExec("describe", "-r", jj.PinRevision(dest), "-m", "x two, rewritten outside")
		w := rebase(srv, other, dest, dest+"="+dest)
		assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
		assert.Equal(t, 2, copiesOfX(jjExec))
	})
	t.Run("unchanged: goes through", func(t *testing.T) {
		srv, jjExec, copies, other := setup(t)
		seen := copies[0].Commit.CommitId
		assert.Equal(t, http.StatusOK, rebase(srv, seen, other, seen+"="+seen).Code)
		assert.Equal(t, 2, copiesOfX(jjExec))
	})
}

// The UI's one-shot actions name a divergent row by commit id too (New, Edit,
// Abandon, Describe, a bookmark, Add workspace here, and the divergence panel's
// Split identity and Squash). Once a rewrite outside lightjj has hidden that
// commit, jj's own command for each of them but abandon brings it back, or a
// rewrite of it, as one more copy of the change, and abandon does nothing while
// reporting success. The UI sends the commit it showed (idOperandsExpect,
// commitsExpect) and the server refuses it as changed; unbound, the server
// refuses the hidden commit anyway (checkHidden), all but abandon's.
func TestIntegration_DivergentOneShotRewrittenOutside(t *testing.T) {
	post := func(srv *Server, path string, body map[string]any, expect string) *httptest.ResponseRecorder {
		data, _ := json.Marshal(body)
		req := httptest.NewRequest("POST", path, bytes.NewReader(data))
		req.Header.Set("Content-Type", "application/json")
		if expect != "" {
			req.Header.Set(expectHeader, expect)
		}
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, req)
		return w
	}
	actions := []struct {
		name, path string
		body       func(seen, other string) map[string]any
		jj         func(t *testing.T, seen, other string) []string // jj's own command for it (premise)
		revives    bool                                            // jj's command makes the hidden commit (or a rewrite of it) a copy of x again; abandon instead does nothing
		localFS    bool
	}{
		{"new", "/api/new", func(seen, _ string) map[string]any { return map[string]any{"revisions": []string{seen}} },
			func(_ *testing.T, seen, _ string) []string { return jj.New(jj.FromIDs([]string{seen})) }, true, false},
		{"edit", "/api/edit", func(seen, _ string) map[string]any { return map[string]any{"revision": seen} },
			func(_ *testing.T, seen, _ string) []string { return jj.Edit(seen, false) }, true, false},
		{"describe", "/api/describe", func(seen, _ string) map[string]any {
			return map[string]any{"revision": seen, "description": "x one, described in the UI"}
		}, func(_ *testing.T, seen, _ string) []string {
			return []string{"describe", "-r", jj.PinRevision(seen), "-m", "x one, described in the UI"}
		}, true, false},
		{"bookmark set", "/api/bookmark/set", func(seen, _ string) map[string]any { return map[string]any{"revision": seen, "name": "bm"} },
			func(_ *testing.T, seen, _ string) []string { return jj.BookmarkSet(seen, "bm") }, true, false},
		{"split identity", "/api/metaedit-change-id", func(seen, _ string) map[string]any { return map[string]any{"revision": seen} },
			func(_ *testing.T, seen, _ string) []string { return jj.MetaeditUpdateChangeId(seen) }, true, false},
		{"squash into", "/api/squash", func(seen, other string) map[string]any {
			return map[string]any{"revisions": []string{other}, "destination": seen}
		}, func(_ *testing.T, seen, other string) []string {
			return jj.Squash(jj.FromIDs([]string{other}), seen, nil, false, false, "")
		}, true, false},
		{"workspace add", "/api/workspace/add", func(seen, _ string) map[string]any { return map[string]any{"name": "ws", "revision": seen} },
			func(t *testing.T, seen, _ string) []string {
				return jj.WorkspaceAdd(filepath.Join(t.TempDir(), "ws"), "ws", seen)
			}, true, true},
		{"abandon", "/api/abandon", func(seen, _ string) map[string]any { return map[string]any{"revisions": []string{seen}} },
			func(_ *testing.T, seen, _ string) []string { return jj.Abandon(jj.FromIDs([]string{seen}), false) }, false, false},
		// The diff panel's Discard and the evolog's restore (its target).
		{"restore", "/api/restore", func(seen, _ string) map[string]any {
			return map[string]any{"revision": seen, "files": []string{"x.txt"}}
		}, func(_ *testing.T, seen, _ string) []string { return jj.Restore(seen, []string{"x.txt"}) }, true, false},
		{"restore from", "/api/restore-from", func(seen, other string) map[string]any { return map[string]any{"from": other, "to": seen} },
			func(_ *testing.T, seen, other string) []string { return jj.RestoreFromTo(other, seen) }, true, false},
	}
	hidden := func(jjExec func(...string) string, id string) string {
		return strings.TrimSpace(jjExec("log", "--no-graph", "--ignore-working-copy", "-r", jj.PinRevision(id), "-T", "self.hidden()"))
	}
	setup := func(t *testing.T, localFS bool) (srv *Server, jjExec func(...string) string, seen, other string) {
		srv, jjExec, copies, other := divergentX(t)
		if localFS {
			srv = NewServer(srv.Runner, strings.TrimSpace(jjExec("root")))
		}
		seen = copies[0].Commit.CommitId
		return srv, jjExec, seen, other
	}
	for _, a := range actions {
		t.Run(a.name, func(t *testing.T) {
			t.Run("premise: jj itself acts on the hidden commit", func(t *testing.T) {
				_, jjExec, seen, other := setup(t, a.localFS)
				jjExec("describe", "-r", jj.PinRevision(seen), "-m", "x one, rewritten outside")
				require.Equal(t, "true", hidden(jjExec, seen))
				jjExec(a.jj(t, seen, other)...)
				if a.revives { // the commit itself, or a rewrite of it: one more copy of x
					assert.Equal(t, 3, copiesOfX(jjExec), "jj no longer acts on a hidden commit named by id — revisit idOperandsExpect and checkHidden")
				} else {
					assert.Equal(t, 2, copiesOfX(jjExec), "jj abandon of a hidden commit did something")
				}
			})
			t.Run("unbound: refused anyway, but abandon", func(t *testing.T) {
				srv, jjExec, seen, other := setup(t, a.localFS)
				jjExec("describe", "-r", jj.PinRevision(seen), "-m", "x one, rewritten outside")
				w := post(srv, a.path, a.body(seen, other), "")
				if a.revives {
					require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
					assert.Contains(t, w.Body.String(), codeHiddenRevision)
				} else {
					require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				}
				assert.Equal(t, 2, copiesOfX(jjExec))
			})
			t.Run("rewritten outside: refused", func(t *testing.T) {
				srv, jjExec, seen, other := setup(t, a.localFS)
				jjExec("describe", "-r", jj.PinRevision(seen), "-m", "x one, rewritten outside")
				w := post(srv, a.path, a.body(seen, other), seen+"="+seen)
				assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
				assert.Contains(t, w.Body.String(), codeRevisionChanged)
				assert.Equal(t, "true", hidden(jjExec, seen))
				assert.Equal(t, 2, copiesOfX(jjExec))
			})
			t.Run("unchanged: goes through", func(t *testing.T) {
				srv, _, seen, other := setup(t, a.localFS)
				w := post(srv, a.path, a.body(seen, other), seen+"="+seen)
				assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
			})
		})
	}

	// The divergence panel holds full commit ids; it sends each as the revision
	// with its 12-character short id as the commit (commitsExpect), and binds the
	// first step of a plan to the whole group.
	full := func(jjExec func(...string) string, short string) string {
		return strings.TrimSpace(jjExec("log", "--no-graph", "--ignore-working-copy", "-r", jj.PinRevision(short), "-T", "commit_id"))
	}
	t.Run("panel: a full id bound to its short id goes through", func(t *testing.T) {
		srv, jjExec, copies, _ := divergentX(t)
		loser := full(jjExec, copies[1].Commit.CommitId)
		require.Len(t, loser, 40)
		w := post(srv, "/api/abandon", map[string]any{"revisions": []string{loser}}, loser+"="+loser[:12])
		assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal(t, 1, copiesOfX(jjExec))
	})
	t.Run("panel: keep refused when the kept copy was rewritten outside", func(t *testing.T) {
		srv, jjExec, copies, _ := divergentX(t)
		keeper, loser := full(jjExec, copies[0].Commit.CommitId), full(jjExec, copies[1].Commit.CommitId)
		jjExec("describe", "-r", jj.PinRevision(keeper), "-m", "x one, rewritten outside")
		w := post(srv, "/api/abandon", map[string]any{"revisions": []string{loser}}, keeper+"="+keeper[:12]+","+loser+"="+loser[:12])
		assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
		assert.Equal(t, 2, copiesOfX(jjExec), "nothing abandoned")
	})
	// executeKeepPlan's steps, the first bound to the whole group, each later
	// one to what it names and the kept copy, with the working copy on a
	// descendant of the losing copy.
	t.Run("panel: a whole keep plan goes through step by step", func(t *testing.T) {
		srv, jjExec, copies, _ := divergentX(t)
		keeper, loser := full(jjExec, copies[0].Commit.CommitId), full(jjExec, copies[1].Commit.CommitId)
		jjExec("bookmark", "create", "-r", jj.PinRevision(loser), "feat")
		jjExec("new", jj.PinRevision(loser), "-m", "on top")
		writeFile(t, strings.TrimSpace(jjExec("root")), "d.txt", "d\n")
		desc := strings.TrimSpace(jjExec("log", "--no-graph", "-r", "@", "-T", "commit_id")) // snapshots d.txt
		bound := func(ids ...string) string {
			pairs := make([]string, len(ids))
			for i, id := range ids {
				pairs[i] = id + "=" + id[:12]
			}
			return strings.Join(pairs, ",")
		}
		w := post(srv, "/api/rebase", map[string]any{"revisions": []string{desc}, "destination": keeper, "source_mode": "-s", "target_mode": "-d"}, bound(keeper, loser, desc))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		w = post(srv, "/api/abandon", map[string]any{"revisions": []string{loser}}, bound(loser, keeper))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		w = post(srv, "/api/bookmark/set", map[string]any{"revision": keeper, "name": "feat"}, bound(keeper))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal(t, 1, copiesOfX(jjExec))
		assert.Equal(t, keeper, strings.TrimSpace(jjExec("log", "--no-graph", "--ignore-working-copy", "-r", "@-", "-T", "commit_id")))
		assert.Equal(t, keeper, strings.TrimSpace(jjExec("log", "--no-graph", "--ignore-working-copy", "-r", "feat", "-T", "commit_id")))
	})
}

// keepPost sends one step of a divergence-panel Keep: body as the panel's api
// call sends it, bound to ids as commitsExpect binds them (the full id as the
// revision, its 12-character short id as the commit).
func keepPost(srv *Server, path string, body map[string]any, bound ...string) *httptest.ResponseRecorder {
	data, _ := json.Marshal(body)
	req := httptest.NewRequest("POST", path, bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	if len(bound) > 0 {
		pairs := make([]string, len(bound))
		for i, id := range bound {
			pairs[i] = id + "=" + id[:12]
		}
		req.Header.Set(expectHeader, strings.Join(pairs, ","))
	}
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)
	return w
}

// divergenceEntries is the panel's /api/divergence, by first description line.
// Each description must name one commit, except those listed in dup (the
// copies of a divergent change), which map to every copy in jj's order.
func divergenceEntries(t *testing.T, srv *Server) map[string][]jj.DivergenceEntry {
	t.Helper()
	var entries []jj.DivergenceEntry
	require.NoError(t, json.Unmarshal(apiGet(t, srv, "/api/divergence").Body.Bytes(), &entries))
	by := map[string][]jj.DivergenceEntry{}
	for _, e := range entries {
		by[e.Description] = append(by[e.Description], e)
	}
	return by
}

// The shape the review of #143 found: x→y is a divergent stack ("x one"→y kept,
// "x two"→y dropped); on the dropped side sit D, a merge M of D and the dropped
// y, and S, which shares D's destination and which jj lists first. The Keep's
// first rebase (-s S -s D) also moves M. On main the next rebase named M by its
// old commit id: it brought the hidden M back (two copies of M; on jj 0.40 the
// abandon after it then failed) and set M's parents to y alone, dropping D
// from its tree. keepSteps (divergence.ts) now names M, and its parent D, by
// change id once lightjj has rewritten them, and keeps D among M's parents;
// the requests below are the ones its test ("a collateral merge",
// divergence-actions.test.ts) expects.
func TestIntegration_KeepCollateralMerge(t *testing.T) {
	type shape struct {
		srv                     *Server
		jjExec                  func(...string) string
		x1, x2, y1, y2, d, m, s jj.DivergenceEntry
	}
	setup := func(t *testing.T) shape {
		r, jjExec := jjTestRepo(t)
		snap := func() { jjExec("log", "-r", "@", "--no-graph", "-T", "''") }
		writeFile(t, r.RepoDir, "x.txt", "x\n")
		jjExec("commit", "-m", "x")
		writeFile(t, r.RepoDir, "y.txt", "y\n")
		jjExec("commit", "-m", "y")
		op := strings.TrimSpace(jjExec("op", "log", "--no-graph", "--limit", "1", "-T", "id.short()"))
		jjExec("describe", "-r", `description(exact:"x\n")`, "-m", "x one")
		jjExec("describe", "-r", `description(exact:"x\n")`, "-m", "x two", "--at-op", op) // concurrent: x and y divergent
		jjExec("abandon", `mutable() & description(exact:"")`)                             // the empty @ commit left, so the dropped side holds only what's below
		srv := NewServer(r, "")
		by := divergenceEntries(t, srv)
		x1, x2 := by["x one"][0], by["x two"][0]
		pin := func(e jj.DivergenceEntry) string { return jj.PinRevision(e.CommitId) }
		yOn := func(x jj.DivergenceEntry) string {
			for _, y := range by["y"] {
				if y.ParentCommitIds[0] == x.CommitId {
					return y.CommitId
				}
			}
			t.Fatalf("no y on %s", x.CommitId)
			return ""
		}
		jjExec("new", pin(x2), "-m", "D")
		writeFile(t, r.RepoDir, "d.txt", "d\n")
		snap()
		jjExec("new", "@", jj.PinRevision(yOn(x2)), "-m", "M")
		writeFile(t, r.RepoDir, "m.txt", "m\n")
		snap()
		jjExec("new", pin(x2), "-m", "S")
		writeFile(t, r.RepoDir, "s.txt", "s\n")
		snap()
		jjExec("new", "root()", "-m", "elsewhere")
		by = divergenceEntries(t, srv)
		for _, desc := range []string{"D", "M", "S"} {
			require.Len(t, by[desc], 1, desc)
		}
		find := func(id string) jj.DivergenceEntry {
			for _, e := range by["y"] {
				if e.CommitId == id {
					return e
				}
			}
			t.Fatalf("no y %s", id)
			return jj.DivergenceEntry{}
		}
		return shape{srv, jjExec, x1, x2, find(yOn(x1)), find(yOn(x2)), by["D"][0], by["M"][0], by["S"][0]}
	}
	// commits describes each visible mutable commit: "desc parents=a,b" (+ " divergent").
	commits := func(jjExec func(...string) string) []string {
		out := jjExec("log", "--no-graph", "--ignore-working-copy", "-r", "mutable() ~ empty()", "-T",
			`description.first_line() ++ " parents=" ++ parents.map(|p| p.description().first_line()).join(",") ++ if(divergent, " divergent") ++ "\n"`)
		lines := strings.Split(strings.TrimSpace(out), "\n")
		slices.Sort(lines)
		return lines
	}
	ids := func(es ...jj.DivergenceEntry) []string {
		out := make([]string, len(es))
		for i, e := range es {
			out[i] = e.CommitId
		}
		return out
	}

	t.Run("premise: main's steps bring the moved merge back", func(t *testing.T) {
		sh := setup(t)
		seen := ids(sh.x1, sh.x2, sh.y1, sh.y2, sh.s, sh.m, sh.d)
		w := keepPost(sh.srv, "/api/rebase", map[string]any{"revisions": ids(sh.s, sh.d), "destination": sh.x1.CommitId, "source_mode": "-s", "target_mode": "-d"}, seen...)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		// The server refuses M's old id now (checkHidden); jj itself takes it.
		sh.jjExec(jj.Rebase(jj.FromIDs(ids(sh.m)), []string{sh.y1.CommitId}, "-s", "-d", jj.RebaseOptions{})...)
		assert.Contains(t, commits(sh.jjExec), "M parents=D,y divergent", "jj no longer brings a rebased hidden commit back — revisit keepSteps")
		assert.Contains(t, commits(sh.jjExec), "M parents=y divergent", "the old M, its parents set to y alone")
	})

	t.Run("keep's steps: one M, on D and the kept y, and no divergence left", func(t *testing.T) {
		sh := setup(t)
		seen := ids(sh.x1, sh.x2, sh.y1, sh.y2, sh.s, sh.m, sh.d)
		w := keepPost(sh.srv, "/api/rebase", map[string]any{"revisions": ids(sh.s, sh.d), "destinations": ids(sh.x1), "source_mode": "-s", "target_mode": "-d"}, seen...)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		w = keepPost(sh.srv, "/api/rebase", map[string]any{"revisions": []string{sh.m.ChangeId}, "destinations": []string{sh.d.ChangeId, sh.y1.CommitId}, "source_mode": "-s", "target_mode": "-d"}, ids(sh.y1, sh.x1)...)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		w = keepPost(sh.srv, "/api/abandon", map[string]any{"revisions": ids(sh.x2, sh.y2)}, ids(sh.x2, sh.y2, sh.x1, sh.y1)...)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal(t, []string{"D parents=x one", "M parents=D,y", "S parents=x one", "x one parents=", "y parents=x one"}, commits(sh.jjExec))
		files := sh.jjExec("file", "list", "--ignore-working-copy", "-r", jj.PinRevision(sh.m.ChangeId))
		assert.Equal(t, []string{"d.txt", "m.txt", "x.txt", "y.txt"}, strings.Fields(files), "M keeps D's content")
	})
}

// executeKeepPlan's later steps, with a rewrite outside lightjj landing between
// them. Each step binds the commits it names by id and the kept version
// (keepSteps): before, only the first was bound, and a rewrite mid-plan
// brought the old kept copy back, made the abandon skip the copy it was to
// drop, or (the kept copy abandoned outside) dropped the change's last copy.
// The requests are those keepSteps produces for this plan (its first test in
// divergence.test.ts): rebase the descendant onto the kept copy, abandon the
// other, move its bookmark.
func TestIntegration_KeepOutsideRewriteBetweenSteps(t *testing.T) {
	type plan struct {
		srv                 *Server
		jjExec              func(...string) string
		keeper, loser, desc string
	}
	setup := func(t *testing.T) plan {
		srv, jjExec, copies, _ := divergentX(t)
		full := func(short string) string {
			return strings.TrimSpace(jjExec("log", "--no-graph", "--ignore-working-copy", "-r", jj.PinRevision(short), "-T", "commit_id"))
		}
		keeper, loser := full(copies[0].Commit.CommitId), full(copies[1].Commit.CommitId)
		jjExec("bookmark", "create", "-r", jj.PinRevision(loser), "feat")
		jjExec("new", jj.PinRevision(loser), "-m", "on top")
		writeFile(t, strings.TrimSpace(jjExec("root")), "d.txt", "d\n")
		desc := strings.TrimSpace(jjExec("log", "--no-graph", "-r", "@", "-T", "commit_id")) // snapshots d.txt
		p := plan{srv, jjExec, keeper, loser, desc}
		w := keepPost(srv, "/api/rebase", map[string]any{"revisions": []string{desc}, "destinations": []string{keeper}, "source_mode": "-s", "target_mode": "-d"}, keeper, loser, desc)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		return p
	}
	abandon := func(p plan, bind bool) *httptest.ResponseRecorder {
		var bound []string
		if bind {
			bound = []string{p.loser, p.keeper}
		}
		return keepPost(p.srv, "/api/abandon", map[string]any{"revisions": []string{p.loser}}, bound...)
	}
	bookmark := func(p plan, bind bool) *httptest.ResponseRecorder {
		var bound []string
		if bind {
			bound = []string{p.keeper}
		}
		return keepPost(p.srv, "/api/bookmark/set", map[string]any{"revision": p.keeper, "name": "feat"}, bound...)
	}
	// bookmarkRaw is the bookmark step as jj's own command: unbound, the server
	// refuses a hidden kept copy anyway (checkHidden). jj 0.40 refuses the
	// sideways move after the dropped copy was rewritten.
	bookmarkRaw := func(p plan) {
		_, _, _ = p.srv.Runner.RunForMutation(context.Background(), jj.BookmarkSet(p.keeper, "feat"), "")
	}
	describe := func(p plan, id, msg string) { p.jjExec("describe", "-r", jj.PinRevision(id), "-m", msg) }

	t.Run("unchanged: every bound step goes through", func(t *testing.T) {
		p := setup(t)
		require.Equal(t, http.StatusOK, abandon(p, true).Code)
		require.Equal(t, http.StatusOK, bookmark(p, true).Code)
		assert.Equal(t, 1, copiesOfX(p.jjExec))
		assert.Equal(t, p.keeper, strings.TrimSpace(p.jjExec("log", "--no-graph", "--ignore-working-copy", "-r", "feat", "-T", "commit_id")))
	})

	cases := []struct {
		name    string
		outside func(p plan) // lands after the rebase
		// Copies of x after main's unbound abandon and bookmark steps, and
		// after the bound abandon, which is refused.
		afterAbandon, afterBookmark, bound int
	}{
		// The bookmark brings the old kept copy back: still divergent.
		{"kept copy rewritten before the abandon", func(p plan) { describe(p, p.keeper, "x one, rewritten outside") }, 1, 2, 2},
		// The abandon skips the rewritten copy: still divergent.
		{"dropped copy rewritten before the abandon", func(p plan) { describe(p, p.loser, "x two, rewritten outside") }, 2, 2, 2},
		// The abandon drops the change's last copy; the bookmark then brings
		// back the one abandoned outside.
		{"kept copy abandoned before the abandon", func(p plan) { p.jjExec("abandon", jj.PinRevision(p.keeper)) }, 0, 1, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Run("premise: unbound, the plan goes on regardless", func(t *testing.T) {
				p := setup(t)
				c.outside(p)
				require.Equal(t, http.StatusOK, abandon(p, false).Code)
				assert.Equal(t, c.afterAbandon, copiesOfX(p.jjExec))
				bookmarkRaw(p)
				assert.Equal(t, c.afterBookmark, copiesOfX(p.jjExec))
			})
			t.Run("bound: the abandon is refused, and nothing more changes", func(t *testing.T) {
				p := setup(t)
				c.outside(p)
				w := abandon(p, true)
				assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
				assert.Contains(t, w.Body.String(), codeRevisionChanged)
				assert.Equal(t, c.bound, copiesOfX(p.jjExec))
			})
		})
	}

	t.Run("kept copy rewritten before the bookmark", func(t *testing.T) {
		t.Run("premise: unbound, the bookmark brings the old kept copy back", func(t *testing.T) {
			p := setup(t)
			require.Equal(t, http.StatusOK, abandon(p, true).Code)
			describe(p, p.keeper, "x one, rewritten outside")
			bookmarkRaw(p)
			assert.Equal(t, 2, copiesOfX(p.jjExec))
		})
		t.Run("unbound: the server refuses the hidden kept copy anyway", func(t *testing.T) {
			p := setup(t)
			require.Equal(t, http.StatusOK, abandon(p, true).Code)
			describe(p, p.keeper, "x one, rewritten outside")
			w := bookmark(p, false)
			assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
			assert.Contains(t, w.Body.String(), codeHiddenRevision)
			assert.Equal(t, 1, copiesOfX(p.jjExec))
		})
		// The bookmark stays where the abandon (--retain-bookmarks) left it:
		// on the dropped copy's parent, which the stopped message names
		// (keepSteps' leftOn).
		t.Run("bound: the bookmark step is refused, and the bookmark is on the dropped copy's parent", func(t *testing.T) {
			p := setup(t)
			logId := func(revset string) string {
				return strings.TrimSpace(p.jjExec("log", "--no-graph", "--ignore-working-copy", "-r", revset, "-T", `commit_id ++ "\n"`))
			}
			parent := logId(jj.PinRevision(p.loser) + "-")
			require.Equal(t, http.StatusOK, abandon(p, true).Code)
			describe(p, p.keeper, "x one, rewritten outside")
			w := bookmark(p, true)
			assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
			assert.Equal(t, 1, copiesOfX(p.jjExec))
			assert.Equal(t, parent, logId("feat"))
		})
	})
}

// The megamerge workflow on the dropped copy: x→y is a divergent stack ("x
// one"→y kept, "x two"→y dropped), E is an empty merge of the dropped y and a
// branch B, with the work F on top and a bookmark on E. On main the Keep
// abandoned E with the losers, as an empty descendant: jj moved F onto E's
// surviving parents, B alone on jj 0.48, with x and y gone from its tree, and
// on jj 0.40 the abandon failed outright. buildKeepPlan (divergence.ts) now
// rebases an empty descendant that something hangs on, like a non-empty one;
// the requests below are those its test ("an empty megamerge with work on
// top", divergence.test.ts) expects.
func TestIntegration_KeepEmptyMegamerge(t *testing.T) {
	type shape struct {
		srv                  *Server
		jjExec               func(...string) string
		x1, x2, y1, y2, b, e string
	}
	setup := func(t *testing.T) shape {
		r, jjExec := jjTestRepo(t)
		snap := func() string {
			return strings.TrimSpace(jjExec("log", "-r", "@", "--no-graph", "-T", "commit_id"))
		}
		writeFile(t, r.RepoDir, "x.txt", "x\n")
		jjExec("commit", "-m", "x")
		writeFile(t, r.RepoDir, "y.txt", "y\n")
		jjExec("commit", "-m", "y")
		op := strings.TrimSpace(jjExec("op", "log", "--no-graph", "--limit", "1", "-T", "id.short()"))
		jjExec("describe", "-r", `description(exact:"x\n")`, "-m", "x one")
		jjExec("describe", "-r", `description(exact:"x\n")`, "-m", "x two", "--at-op", op)
		jjExec("abandon", `mutable() & description(exact:"")`)
		srv := NewServer(r, "")
		by := divergenceEntries(t, srv)
		x1, x2 := by["x one"][0].CommitId, by["x two"][0].CommitId
		yOn := func(x string) string {
			for _, y := range by["y"] {
				if y.ParentCommitIds[0] == x {
					return y.CommitId
				}
			}
			t.Fatalf("no y on %s", x)
			return ""
		}
		y1, y2 := yOn(x1), yOn(x2)
		jjExec("new", "root()", "-m", "B")
		writeFile(t, r.RepoDir, "b.txt", "b\n")
		b := snap()
		jjExec("new", jj.PinRevision(y2), jj.PinRevision(b), "-m", "E")
		jjExec("bookmark", "create", "-r", "@", "pr")
		e := snap()
		jjExec("new", "@", "-m", "F")
		writeFile(t, r.RepoDir, "f.txt", "f\n")
		snap()
		jjExec("new", "root()", "-m", "elsewhere")
		by = divergenceEntries(t, srv)
		require.Len(t, by["E"], 1)
		require.True(t, by["E"][0].Empty, "E is an empty merge")
		return shape{srv, jjExec, x1, x2, y1, y2, b, e}
	}
	files := func(sh shape, rev string) []string {
		return strings.Fields(sh.jjExec("file", "list", "--ignore-working-copy", "-r", rev))
	}
	parents := func(sh shape, rev string) string {
		return strings.TrimSpace(sh.jjExec("log", "--no-graph", "--ignore-working-copy", "-r", rev, "-T", `parents.map(|p| p.description().first_line()).join(",")`))
	}

	t.Run("premise: abandoning the empty merge, as main did, moves the work off the kept copy", func(t *testing.T) {
		sh := setup(t)
		w := keepPost(sh.srv, "/api/abandon", map[string]any{"revisions": []string{sh.x2, sh.y2, sh.e}}, sh.x1, sh.x2, sh.y1, sh.y2, sh.e)
		if w.Code != http.StatusOK { // jj 0.40: E's surviving parents are root() and B
			assert.Contains(t, w.Body.String(), "root commit")
			return
		}
		assert.NotContains(t, files(sh, `description(exact:"F\n")`), "x.txt", "jj no longer moves F off the kept copy — revisit buildKeepPlan's dropped()")
	})

	t.Run("keep's steps: E, with F and the bookmark, on the kept y and B", func(t *testing.T) {
		sh := setup(t)
		w := keepPost(sh.srv, "/api/rebase", map[string]any{"revisions": []string{sh.e}, "destinations": []string{sh.y1, sh.b}, "source_mode": "-s", "target_mode": "-d"},
			sh.x2, sh.x1, sh.y2, sh.y1, sh.e, sh.b)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		w = keepPost(sh.srv, "/api/abandon", map[string]any{"revisions": []string{sh.x2, sh.y2}}, sh.x2, sh.y2, sh.x1, sh.y1)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal(t, "y,B", parents(sh, "pr"), "the bookmark stays on E, and E on the kept y and B")
		assert.Equal(t, "E", parents(sh, `description(exact:"F\n")`))
		assert.Equal(t, []string{"b.txt", "f.txt", "x.txt", "y.txt"}, files(sh, `description(exact:"F\n")`))
		assert.Empty(t, strings.TrimSpace(sh.jjExec("log", "--no-graph", "--ignore-working-copy", "-r", "divergent()", "-T", "commit_id")))
	})
}

// A tag or bookmark named like a change or commit id must not redirect what
// the UI sends: jj resolves a bare symbol tag → bookmark → id, and a tag can
// arrive with a fetch. Here every id of `target` is also a tag or bookmark on
// `other`; reads and mutations by those ids must still reach `target`.
func TestIntegration_IdShadowedByTagOrBookmark(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()

	writeFile(t, r.RepoDir, "f.txt", "target\n")
	jjExec("describe", "-m", "target")
	jjExec("new", "root()", "-m", "other")
	writeFile(t, r.RepoDir, "f.txt", "other\n")
	jjExec("new", "root()", "-m", "child")

	srv := NewServer(r, "")
	rows := getLogRows(t, srv, "revset=all()")
	target, other := findRow(t, rows, "target").Commit, findRow(t, rows, "other").Commit
	jjExec("tag", "set", "-r", other.CommitId, target.ChangeId)
	jjExec("bookmark", "create", "-r", other.CommitId, target.CommitId)

	for _, id := range []string{target.ChangeId, target.CommitId} {
		w := apiGet(t, srv, "/api/description?revision="+id)
		var desc map[string]string
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &desc))
		assert.Equal(t, "target\n", desc["description"], id)
		assert.Contains(t, apiGet(t, srv, "/api/diff?revision="+id).Body.String(), "+target", id)
		w = apiGet(t, srv, "/api/file-show?revision="+id+"&path=f.txt")
		assert.Contains(t, w.Body.String(), `"content":"target\n"`, id)
	}

	// Rebase @ (child) onto target, by change id.
	child := findRow(t, rows, "child").Commit
	w := apiPost(t, srv, "/api/rebase", map[string]any{
		"revisions": []string{child.ChangeId}, "destination": target.ChangeId,
	})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	rows = getLogRows(t, srv, "revset=all()")
	assert.Equal(t, []string{target.CommitId}, findRow(t, rows, "child").Commit.ParentIds)

	// Describe by change id, then abandon by commit id: both reach target only.
	w = apiPost(t, srv, "/api/describe", map[string]any{"revision": target.ChangeId, "description": "renamed"})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	rows = getLogRows(t, srv, "revset=all()")
	renamed := findRow(t, rows, "renamed").Commit
	findRow(t, rows, "other")
	w = apiPost(t, srv, "/api/abandon", map[string]any{"revisions": []string{renamed.CommitId}})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	rows = getLogRows(t, srv, "revset=all()")
	findRow(t, rows, "other")
	for _, row := range rows {
		assert.NotEqual(t, "renamed", row.Description)
	}
}

// GitModal's "Push current change" by a change id that a tag also names: the
// pushed bookmark must land on the selected revision, not the tag's.
func TestIntegration_PushChangeShadowedByTag(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	t.Parallel()
	remote := t.TempDir()
	out, err := exec.Command("git", "init", "--bare", remote).CombinedOutput()
	require.NoError(t, err, string(out))
	jjExec("git", "remote", "add", "origin", remote)

	writeFile(t, r.RepoDir, "f.txt", "target\n")
	jjExec("describe", "-m", "target")
	jjExec("new", "root()", "-m", "other")
	writeFile(t, r.RepoDir, "f.txt", "other\n")
	jjExec("new", "root()", "-m", "child")

	srv := NewServer(r, "")
	rows := getLogRows(t, srv, "revset=all()")
	target, other := findRow(t, rows, "target").Commit, findRow(t, rows, "other").Commit
	jjExec("tag", "set", "-r", other.CommitId, target.ChangeId)

	w := apiPost(t, srv, "/api/git/push", map[string]any{"flags": []string{"--change", target.ChangeId, "--remote", "origin"}})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"done":true`)
	require.NotContains(t, w.Body.String(), `"error"`, w.Body.String())
	pushed := jjExec("log", "--no-graph", "--ignore-working-copy", "-r", "remote_bookmarks(remote=origin)", "-T", `commit_id.short() ++ "\n"`)
	assert.Equal(t, target.CommitId+"\n", pushed)
}

// "Abandon anyway" on the dropped copy's work, with more work on top. x is
// divergent on a trunk T ("x one" kept, "x two" dropped); D, the work on
// "x two", is the descendant the confirm lists; W, a merge of D and a branch
// Z, sits on it. The Keep abandons "x two" and D, and jj's abandon moves W
// onto what they sat on, keeping Z: carriedOff (divergence.ts) says so in the
// confirm, and its test ("a merge keeps its other parents") expects this.
// A second shape pins buildKeepPlan's leadsTo filter: the kept version sits on
// P, an empty merge of "x two" and a branch B, and M, a merge of P and "x
// two", moves onto the kept version alone (its test: "a dropped descendant a
// kept version sits on leads to the keeper alone"), with B still in its tree.
func TestIntegration_KeepAbandonAnyway(t *testing.T) {
	type shape struct {
		srv         *Server
		jjExec      func(...string) string
		dir, x1, x2 string
	}
	setup := func(t *testing.T) shape {
		r, jjExec := jjTestRepo(t)
		writeFile(t, r.RepoDir, "t.txt", "t\n")
		jjExec("commit", "-m", "T")
		writeFile(t, r.RepoDir, "x.txt", "x\n")
		jjExec("commit", "-m", "x")
		op := strings.TrimSpace(jjExec("op", "log", "--no-graph", "--limit", "1", "-T", "id.short()"))
		jjExec("describe", "-r", `description(exact:"x\n")`, "-m", "x one")
		jjExec("describe", "-r", `description(exact:"x\n")`, "-m", "x two", "--at-op", op)
		jjExec("abandon", `mutable() & description(exact:"")`)
		srv := NewServer(r, "")
		by := divergenceEntries(t, srv)
		require.Len(t, by["x one"], 1)
		require.Len(t, by["x two"], 1)
		return shape{srv, jjExec, r.RepoDir, by["x one"][0].CommitId, by["x two"][0].CommitId}
	}
	snap := func(sh shape) string {
		return strings.TrimSpace(sh.jjExec("log", "-r", "@", "--no-graph", "-T", "commit_id"))
	}
	files := func(sh shape, rev string) []string {
		return strings.Fields(sh.jjExec("file", "list", "--ignore-working-copy", "-r", rev))
	}
	parents := func(sh shape, rev string) string {
		return strings.TrimSpace(sh.jjExec("log", "--no-graph", "--ignore-working-copy", "-r", rev, "-T", `parents.map(|p| p.description().first_line()).join(",")`))
	}
	noDivergence := func(t *testing.T, sh shape) {
		assert.Empty(t, strings.TrimSpace(sh.jjExec("log", "--no-graph", "--ignore-working-copy", "-r", "divergent()", "-T", "commit_id")))
	}

	t.Run("the work on top of an abandoned descendant goes onto trunk, keeping its other parent", func(t *testing.T) {
		sh := setup(t)
		sh.jjExec("new", jj.PinRevision(sh.x2), "-m", "D")
		writeFile(t, sh.dir, "d.txt", "d\n")
		d := snap(sh)
		sh.jjExec("new", "root()", "-m", "Z")
		writeFile(t, sh.dir, "z.txt", "z\n")
		z := snap(sh)
		sh.jjExec("new", jj.PinRevision(d), jj.PinRevision(z), "-m", "W")
		writeFile(t, sh.dir, "w.txt", "w\n")
		snap(sh)
		sh.jjExec("new", "@", "-m", "V")
		sh.jjExec("new", "root()", "-m", "elsewhere")

		w := keepPost(sh.srv, "/api/abandon", map[string]any{"revisions": []string{sh.x2, d}}, sh.x2, d, sh.x1)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal(t, "T,Z", parents(sh, `description(exact:"W\n")`))
		assert.Equal(t, []string{"t.txt", "w.txt", "z.txt"}, files(sh, `description(exact:"W\n")`), "W keeps its own change; D's and x's leave with them")
		assert.Equal(t, "W", parents(sh, `description(exact:"V\n")`), "what sits on W goes with it")
		noDivergence(t, sh)
	})

	t.Run("work on an empty merge the kept version sits on moves onto the kept version alone", func(t *testing.T) {
		sh := setup(t)
		// "x one" with a change of its own: on P, which holds "x two"'s x.txt,
		// it would be empty.
		sh.jjExec("edit", jj.PinRevision(sh.x1))
		writeFile(t, sh.dir, "one.txt", "one\n")
		x1 := snap(sh)
		sh.jjExec("new", "root()", "-m", "B")
		writeFile(t, sh.dir, "b.txt", "b\n")
		b := snap(sh)
		sh.jjExec("new", jj.PinRevision(sh.x2), jj.PinRevision(b), "-m", "P")
		p := snap(sh)
		// Without --keep-divergent jj drops the copy as already in the destination.
		sh.jjExec("rebase", "-r", jj.PinRevision(x1), "-d", jj.PinRevision(p), "--keep-divergent")
		sh.jjExec("new", jj.PinRevision(p), jj.PinRevision(sh.x2), "-m", "M") // a child of a version: one the Keep moves
		writeFile(t, sh.dir, "m.txt", "m\n")
		snap(sh)
		sh.jjExec("new", "root()", "-m", "elsewhere")
		by := divergenceEntries(t, sh.srv)
		require.Len(t, by["x one"], 1)
		x1 = by["x one"][0].CommitId
		require.Equal(t, []string{p}, by["x one"][0].ParentCommitIds)
		m := by["M"][0].CommitId

		premise := sh.jjExec("rebase", "-s", jj.PinRevision(m), "-d", jj.PinRevision(x1), "-d", jj.PinRevision(b))
		assert.Equal(t, "x one,B", parents(sh, `description(exact:"M\n")`), "jj keeps a redundant parent — leadsTo's filter is what leaves it out (%s)", premise)
		sh.jjExec("undo")

		w := keepPost(sh.srv, "/api/rebase", map[string]any{"revisions": []string{m}, "destinations": []string{x1}, "source_mode": "-s", "target_mode": "-d"}, sh.x2, x1, p, m)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		w = keepPost(sh.srv, "/api/abandon", map[string]any{"revisions": []string{sh.x2, p}}, sh.x2, p, x1)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal(t, "x one", parents(sh, `description(exact:"M\n")`))
		assert.Equal(t, []string{"b.txt", "m.txt", "one.txt", "t.txt"}, files(sh, `description(exact:"M\n")`), "B's content is still below M, through the kept version")
		noDivergence(t, sh)
	})
}

// Review comments on real jj: an id names a change's one file whatever its form,
// and a prefix that begins more than one id is the caller's mistake (400), not
// the server's (500). jj refuses such a prefix rather than listing every match.
func TestIntegrationAnnotations_IdForms(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	withConfigDir(t)
	srv := NewServer(r, "")
	// 18 commits besides the root: two of them share a first character of
	// change id, and two of commit id (16 characters each alphabet).
	for i := range 17 {
		jjExec("commit", "-m", fmt.Sprintf("c%d", i))
	}
	firstChars := func(field string) string {
		seen := map[string]bool{}
		for _, line := range strings.Fields(jjExec("log", "--no-graph", "--ignore-working-copy", "-r", "all() ~ root()", "-T", field+".short(1) ++ \"\\n\"")) {
			if seen[line] {
				return line
			}
			seen[line] = true
		}
		t.Fatalf("no shared first character of %s", field)
		return ""
	}
	post := func(changeId string) *httptest.ResponseRecorder {
		return apiPost(t, srv, "/api/annotations", Annotation{ID: "a-" + changeId, ChangeId: changeId, FilePath: "f", Comment: "x"})
	}
	for _, prefix := range []string{firstChars("change_id"), firstChars("commit_id")} {
		w := post(prefix)
		assert.Equal(t, http.StatusBadRequest, w.Code, prefix)
		assert.Contains(t, w.Body.String(), "begins more than one id", prefix)
	}

	ids := strings.Fields(jjExec("log", "--no-graph", "--ignore-working-copy", "-r", "description(exact:\"c3\n\")", "-T", `change_id.short() ++ " " ++ change_id ++ " " ++ commit_id`))
	require.Len(t, ids, 3)
	change, fullChange, fullCommit := ids[0], ids[1], ids[2]
	for _, id := range []string{fullChange, fullCommit, fullCommit[:8], change} {
		w := post(id)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	}
	var anns []Annotation
	require.NoError(t, json.Unmarshal(apiGet(t, srv, "/api/annotations?changeId="+fullCommit[:10]).Body.Bytes(), &anns))
	assert.Len(t, anns, 4)
	for _, a := range anns {
		assert.Equal(t, change, a.ChangeId, a.ID)
	}
}

// A commit id's old file and the change's file each hold an "a1", for two
// different comments: the fold, through jj's lookup of the commit id, keeps
// both.
func TestIntegrationAnnotations_FoldKeepsATakenId(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	withConfigDir(t)
	srv := NewServer(r, "")
	jjExec("commit", "-m", "c")
	ids := strings.Fields(jjExec("log", "--no-graph", "--ignore-working-copy", "-r", "description(exact:\"c\n\")", "-T", `change_id.short() ++ " " ++ commit_id`))
	require.Len(t, ids, 2)
	change, commit := ids[0], ids[1]
	seed := func(key string, ann Annotation) {
		path := must(annotationsPath(key))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, atomicWriteJSON(path, []Annotation{ann}))
	}
	seed(change, Annotation{ID: "a1", ChangeId: change, FilePath: "f", Comment: "run 2"})
	seed(commit, Annotation{ID: "a1", ChangeId: commit, FilePath: "f", Comment: "run 1"})

	var anns []Annotation
	require.NoError(t, json.Unmarshal(apiGet(t, srv, "/api/annotations?changeId="+commit).Body.Bytes(), &anns))
	got := map[string]string{}
	for _, a := range anns {
		got[a.ID] = a.Comment
	}
	assert.Equal(t, map[string]string{"a1": "run 2", "a1-" + commit: "run 1"}, got)
}
