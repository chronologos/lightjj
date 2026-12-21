package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chronologos/lightjj/internal/jj"
	"github.com/chronologos/lightjj/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newAnnotationsServer(t *testing.T) *Server {
	srv, _ := newAnnotationsServerRunner(t)
	return srv
}

func newAnnotationsServerRunner(t *testing.T) (*Server, *testutil.MockRunner) {
	t.Helper()
	withConfigDir(t)
	runner := testutil.NewMockRunner(t)
	t.Cleanup(func() { runner.Verify() })
	return NewServer(runner, ""), runner
}

// One change, one file, whatever id names it: the 12-character id the log shows
// (the UI's key), the full id (jj log -T change_id), a prefix (jj's default log,
// the agent docs' example), or a commit id of the change (the UI's key for a
// divergent or hidden row). Each used to be a file of its own: an agent's
// comments never showed beside the user's, and a divergent change's vanished.
func TestAnnotations_AnyIdOfAChangeIsOneFile(t *testing.T) {
	const change, full = "kmzvwtqpslny", "kmzvwtqpslnyxwvutsrqponmlkzyxwvu"
	srv, runner := newAnnotationsServerRunner(t)
	row := func(commit string) []byte {
		return []byte(`{"commit_id":"` + commit + `","change_id":"` + change + `","hidden":false}` + "\n")
	}
	prefixArgs, _ := jj.IdIdentities("kmzvwtqp")
	runner.Expect(prefixArgs).SetOutput(row("0123456789ab"))
	// A divergent change: its two copies, by commit id.
	copyA, _ := jj.IdIdentities("0123456789ab")
	copyB, _ := jj.IdIdentities("fedcba987654")
	runner.Expect(copyA).SetOutput(row("0123456789ab")) // POST and DELETE
	runner.Expect(copyB).SetOutput(row("fedcba987654"))

	post := func(id, changeId string) Annotation {
		t.Helper()
		body, _ := json.Marshal(Annotation{ID: id, ChangeId: changeId, FilePath: "f.go", LineNum: 1, Comment: id})
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, jsonPost("/api/annotations", body))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var got Annotation
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		return got
	}
	list := func(changeId string) []string {
		t.Helper()
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/annotations?changeId="+changeId, nil))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var anns []Annotation
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &anns))
		var ids []string
		for _, a := range anns {
			ids = append(ids, a.ID)
			assert.Equal(t, change, a.ChangeId, "stored under the change's id")
		}
		return ids
	}

	assert.Equal(t, change, post("by-full-id", full).ChangeId)
	post("by-prefix", "kmzvwtqp")
	post("on-copy-a", "0123456789ab")
	all := []string{"by-full-id", "by-prefix", "on-copy-a"}
	assert.Equal(t, all, list(change))
	assert.Equal(t, all, list(full))
	assert.Equal(t, all, list("fedcba987654"), "the other copy of the divergent change")

	// Delete by a commit id deletes from the change's file.
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("DELETE", "/api/annotations?changeId=0123456789ab&id=by-prefix", nil))
	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, []string{"by-full-id", "on-copy-a"}, list(change))

	files, err := filepath.Glob(filepath.Join(filepath.Dir(must(annotationsPath(change))), "*.json"))
	require.NoError(t, err)
	assert.Equal(t, []string{must(annotationsPath(change))}, files)
}

// An id that doesn't name exactly one change is refused, and nothing is written.
func TestAnnotations_IdThatNamesNoOneChangeIsRefused(t *testing.T) {
	srv, runner := newAnnotationsServerRunner(t)
	ambiguous, _ := jj.IdIdentities("kmz")
	// jj's refusal, as LocalRunner reports it (TestIntegrationAnnotations_IdForms
	// checks the text on real jj).
	runner.Expect(ambiguous).SetError(errors.New("exit code 1: Error: Change ID prefix `kmz` is ambiguous"))
	unknown, _ := jj.IdIdentities("0000aaaa")
	runner.Expect(unknown).SetOutput([]byte(""))
	failing, _ := jj.IdIdentities("kmzv")
	runner.Expect(failing).SetError(errors.New("jj exploded"))

	for _, tc := range []struct {
		changeId string
		status   int
		msg      string
	}{
		{"kmz", http.StatusBadRequest, "begins more than one id"},
		{"0000aaaa", http.StatusBadRequest, "no change or commit"},
		{"kmzv", http.StatusInternalServerError, "jj exploded"},
		{"xyzabc", http.StatusBadRequest, "invalid changeId"}, // neither alphabet: no jj call
		{strings.Repeat("k", 65), http.StatusBadRequest, "invalid changeId"},
		{strings.Repeat("a", 65), http.StatusBadRequest, "invalid changeId"},
	} {
		body, _ := json.Marshal(Annotation{ID: "a1", ChangeId: tc.changeId, FilePath: "f.go", Comment: "x"})
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, jsonPost("/api/annotations", body))
		assert.Equal(t, tc.status, w.Code, tc.changeId)
		assert.Contains(t, w.Body.String(), tc.msg, tc.changeId)
	}
	dir := filepath.Dir(must(annotationsPath("kmzvwtqpslny")))
	_, err := os.Stat(dir)
	assert.True(t, os.IsNotExist(err), "nothing written")
}

// Comments stored before one file held a change's comments sit in a file named
// by the id the request gave: an agent's full id or prefix, or the commit id
// the UI named a divergent row by. The first request by that id moves them
// into the change's file; one the change's file already holds stays as it is.
func TestAnnotations_OldFileFoldsIntoTheChange(t *testing.T) {
	const change, full, commit = "kmzvwtqpslny", "kmzvwtqpslnyxwvutsrqponmlkzyxwvu", "0123456789ab"
	srv, runner := newAnnotationsServerRunner(t)
	byCommit, _ := jj.IdIdentities(commit)
	runner.Expect(byCommit).SetOutput([]byte(`{"commit_id":"` + commit + `","change_id":"` + change + `","hidden":false}` + "\n"))
	seed := func(key string, anns ...Annotation) string {
		t.Helper()
		path := must(annotationsPath(key))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, atomicWriteJSON(path, anns))
		return path
	}
	seed(change, Annotation{ID: "both", ChangeId: change, Comment: "edited since"}, Annotation{ID: "mine", ChangeId: change, Comment: "mine"})
	oldFull := seed(full, Annotation{ID: "agent", ChangeId: full, Comment: "agent's"}, Annotation{ID: "both", ChangeId: full, Comment: "stale"})
	oldCommit := seed(commit, Annotation{ID: "divergent", ChangeId: commit, Comment: "on a copy"})
	corrupt := must(annotationsPath("kmzvwtqpslnyx"))
	require.NoError(t, os.WriteFile(corrupt, []byte("{not json"), 0o644))

	get := func(id string) map[string]string {
		t.Helper()
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/annotations?changeId="+id, nil))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var anns []Annotation
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &anns))
		got := map[string]string{}
		for _, a := range anns {
			got[a.ID] = a.Comment
			assert.Equal(t, change, a.ChangeId, a.ID)
		}
		return got
	}

	assert.Equal(t, map[string]string{"both": "edited since", "mine": "mine"}, get(change), "the change's own id names no old file")
	assert.Equal(t, map[string]string{"both": "edited since", "mine": "mine", "agent": "agent's", "both-" + full: "stale"}, get(full))
	assert.Equal(t, map[string]string{"both": "edited since", "mine": "mine", "agent": "agent's", "both-" + full: "stale", "divergent": "on a copy"}, get(commit))
	for _, path := range []string{oldFull, oldCommit} {
		_, err := os.Stat(path)
		assert.True(t, os.IsNotExist(err), path)
	}
	assert.Len(t, get("kmzvwtqpslnyx"), 5, "an unreadable old file doesn't stop the change's")
	_, err := os.Stat(corrupt)
	assert.NoError(t, err, "and is left where it is")
}

// Two files can hold one id for two different comments: each id form of a
// change had its own file, and agents choose their ids (SKILL.md's "a1"). A
// fold keeps both, the moved one under an id made from the old file's, and
// drops only a comment the change's file holds as it is. Run again over the
// same old file, as after a crash between writing the change's file and
// removing the old one, it adds nothing.
func TestAnnotations_FoldKeepsACommentWhoseIdIsTaken(t *testing.T) {
	const change, full = "kmzvwtqpslny", "kmzvwtqpslnyxwvutsrqponmlkzyxwvu"
	srv, _ := newAnnotationsServerRunner(t)
	changePath, fullPath := must(annotationsPath(change)), must(annotationsPath(full))
	require.NoError(t, os.MkdirAll(filepath.Dir(changePath), 0o755))
	run2 := Annotation{ID: "a1", ChangeId: change, FilePath: "f.go", LineNum: 3, Comment: "run 2's a1", CreatedAt: 2}
	same := Annotation{ID: "a3", ChangeId: change, FilePath: "f.go", LineNum: 9, Comment: "in both", CreatedAt: 1}
	require.NoError(t, atomicWriteJSON(changePath, []Annotation{run2, same}))
	old := []Annotation{
		{ID: "a1", ChangeId: full, FilePath: "f.go", LineNum: 7, Comment: "run 1's a1", CreatedAt: 1, Author: "agent"},
		{ID: "a2", ChangeId: full, FilePath: "f.go", LineNum: 8, Comment: "run 1's a2", CreatedAt: 1, Author: "agent"},
		{ID: "a3", ChangeId: full, FilePath: "f.go", LineNum: 9, Comment: "in both", CreatedAt: 1},
	}
	require.NoError(t, atomicWriteJSON(fullPath, old))

	get := func() map[string]Annotation {
		t.Helper()
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/annotations?changeId="+full, nil))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var anns []Annotation
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &anns))
		got := map[string]Annotation{}
		for _, a := range anns {
			require.NotContains(t, got, a.ID, "one record per id")
			got[a.ID] = a
		}
		return got
	}
	moved := old[0]
	moved.ID, moved.ChangeId = "a1-"+full, change
	want := map[string]Annotation{
		"a1":         run2,
		"a1-" + full: moved,
		"a2":         {ID: "a2", ChangeId: change, FilePath: "f.go", LineNum: 8, Comment: "run 1's a2", CreatedAt: 1, Author: "agent"},
		"a3":         same,
	}
	assert.Equal(t, want, get())
	_, err := os.Stat(fullPath)
	assert.True(t, os.IsNotExist(err), "the old file is folded in")

	// The old file again, as a crash would leave it: nothing is added twice.
	require.NoError(t, atomicWriteJSON(fullPath, old))
	assert.Equal(t, want, get())
	_, err = os.Stat(fullPath)
	assert.True(t, os.IsNotExist(err))

	// The moved comment is the agent's to amend under its new id.
	body, _ := json.Marshal(Annotation{ID: "a1-" + full, ChangeId: full, FilePath: "f.go", LineNum: 7, Comment: "amended"})
	req := httptest.NewRequest("POST", "/api/annotations", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	got := get()
	assert.Equal(t, "amended", got["a1-"+full].Comment)
	assert.Equal(t, "run 2's a1", got["a1"].Comment)
	assert.Len(t, got, 4)
}

// An old file is left where it is when moving it could misattach its comments
// or make them come back, and a fold never moves a corrupt change file aside:
// the read reports it, as it does without a fold.
func TestAnnotations_OldFileLeftAlone(t *testing.T) {
	const change = "kmzvwtqpslny"
	srv, runner := newAnnotationsServerRunner(t)
	byPrefix, _ := jj.IdIdentities("kmzv")
	runner.Expect(byPrefix).SetOutput([]byte(`{"commit_id":"0123456789ab","change_id":"` + change + `","hidden":false}` + "\n"))
	seed := func(key string, anns ...Annotation) string {
		t.Helper()
		path := must(annotationsPath(key))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, atomicWriteJSON(path, anns))
		return path
	}
	get := func(id string) (int, []Annotation) {
		t.Helper()
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/annotations?changeId="+id, nil))
		var anns []Annotation
		if w.Code == http.StatusOK {
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &anns))
		}
		return w.Code, anns
	}
	exists := func(path string) bool { _, err := os.Stat(path); return err == nil }

	// A prefix shorter than 12: it names this change now, but may have named
	// one since abandoned when the file was written.
	short := seed("kmzv", Annotation{ID: "old", ChangeId: "kmzv", Comment: "whose?"})
	code, anns := get("kmzv")
	assert.Equal(t, http.StatusOK, code)
	assert.Empty(t, anns)
	assert.True(t, exists(short))

	// A write-protected old file: nothing moves, so a Delete of the change's
	// copy can't be undone by the next fold.
	const full = change + "xwvutsrqponmlkzyxwvu"
	locked := seed(full, Annotation{ID: "agent", ChangeId: full, Comment: "agent's"})
	require.NoError(t, os.Chmod(locked, 0o444))
	code, anns = get(full)
	assert.Equal(t, http.StatusOK, code)
	assert.Empty(t, anns)
	assert.True(t, exists(locked))
	require.NoError(t, os.Chmod(locked, 0o644))

	// A corrupt change file: reported, not moved aside by the fold.
	keyPath := must(annotationsPath(change))
	require.NoError(t, os.WriteFile(keyPath, []byte("{not json"), 0o644))
	code, _ = get(full)
	assert.Equal(t, http.StatusInternalServerError, code)
	code, _ = get(change)
	assert.Equal(t, http.StatusInternalServerError, code, "still reported by its own id")
	assert.True(t, exists(keyPath), "not moved aside")
	assert.True(t, exists(locked), "the old file waits for a readable change file")

	// An old file that can't be removed (immutable, a sticky directory, held
	// open): what moved is taken back, so a Delete of the change's copy holds.
	require.NoError(t, atomicWriteJSON(keyPath, []Annotation{{ID: "mine", ChangeId: change, Comment: "mine"}}))
	orig := removeFile
	removeFile = func(string) error { return os.ErrPermission }
	t.Cleanup(func() { removeFile = orig })
	code, anns = get(full)
	assert.Equal(t, http.StatusOK, code)
	require.Len(t, anns, 1)
	assert.Equal(t, "mine", anns[0].ID)
	assert.True(t, exists(locked))
	removeFile = orig
	require.NoError(t, os.Remove(keyPath))
	removeFile = func(string) error { return os.ErrPermission }
	code, anns = get(full)
	assert.Equal(t, http.StatusOK, code)
	assert.Empty(t, anns, "nothing was there before the fold")
	assert.False(t, exists(keyPath), "so nothing is left")
}

// A write by an old file's id folds it even when the change's file is corrupt
// (moved aside, as the write itself would): skipping the fold let a Clear by
// that id leave the comments to come back, and an amend miss the record whose
// resolution it must keep.
func TestAnnotations_WriteFoldsPastACorruptChangeFile(t *testing.T) {
	const change, full = "kmzvwtqpslny", "kmzvwtqpslnyxwvutsrqponmlkzyxwvu"
	srv, _ := newAnnotationsServerRunner(t)
	keyPath := must(annotationsPath(change))
	setup := func() {
		t.Helper()
		require.NoError(t, os.MkdirAll(filepath.Dir(keyPath), 0o755))
		require.NoError(t, atomicWriteJSON(must(annotationsPath(full)), []Annotation{{ID: "a", ChangeId: full, Comment: "A", Resolution: "accepted", CreatedAt: 111}}))
		require.NoError(t, os.WriteFile(keyPath, []byte("{not json"), 0o644))
	}
	do := func(req *http.Request) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, req)
		return w
	}
	list := func(id string) []Annotation {
		t.Helper()
		w := do(httptest.NewRequest("GET", "/api/annotations?changeId="+id, nil))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var anns []Annotation
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &anns))
		return anns
	}

	setup()
	w := do(httptest.NewRequest("DELETE", "/api/annotations?changeId="+full, nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Empty(t, list(full), "cleared, and nothing comes back")
	backups, _ := filepath.Glob(keyPath + ".corrupt-*")
	assert.Len(t, backups, 1, "the corrupt file is kept aside")

	setup()
	w = do(jsonPost("/api/annotations", must(json.Marshal(Annotation{ID: "a", ChangeId: full, Comment: "A amended"}))))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	anns := list(change)
	require.Len(t, anns, 1)
	assert.Equal(t, "A amended", anns[0].Comment)
	assert.Equal(t, "accepted", anns[0].Resolution, "the resolution is kept")
	assert.Equal(t, int64(111), anns[0].CreatedAt)
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func TestAnnotations_GetEmpty(t *testing.T) {
	srv := newAnnotationsServer(t)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/annotations?changeId=kmzvwtqpslny", nil))
	assert.Equal(t, http.StatusOK, w.Code)
	var anns []Annotation
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &anns))
	assert.Empty(t, anns)
	assert.NotNil(t, anns) // [] not null
}

func TestAnnotations_SideRoundTrips(t *testing.T) {
	// The struct is typed (not json.RawMessage), so a field missing here is
	// silently dropped on POST→GET. Locks the Side field's presence.
	srv := newAnnotationsServer(t)
	ann := Annotation{ID: "a1", ChangeId: "kmzvwtqpslny", FilePath: "f.go", LineNum: 7, Side: "old", Comment: "why deleted?"}
	body, _ := json.Marshal(ann)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/annotations", body))
	require.Equal(t, http.StatusOK, w.Code)

	w = httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/annotations?changeId=kmzvwtqpslny", nil))
	var anns []Annotation
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &anns))
	require.Len(t, anns, 1)
	assert.Equal(t, "old", anns[0].Side)
}

func TestAnnotations_ResolutionRoundTrips(t *testing.T) {
	srv := newAnnotationsServer(t)
	ann := Annotation{ID: "a1", ChangeId: "kmzvwtqpslny", FilePath: "f.go", Status: "resolved", Resolution: "wontfix"}
	body, _ := json.Marshal(ann)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/annotations", body))
	require.Equal(t, http.StatusOK, w.Code)

	w = httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/annotations?changeId=kmzvwtqpslny", nil))
	var anns []Annotation
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &anns))
	require.Len(t, anns, 1)
	assert.Equal(t, "wontfix", anns[0].Resolution)
	assert.Equal(t, "resolved", anns[0].Status)
}

// TestAnnotations_AuthorRoundTrips locks the Author field's presence on the
// typed struct. Before this field existed, an agent's `"author":"agent-name"`
// was silently dropped on unmarshal→marshal — the POST returned 200, the GET
// returned the annotation, the field was just gone. Same bug class as the
// Vite-no-typecheck `.get`/`.list` swallow: no error, just a silent dropout
// at a layer boundary.
func TestAnnotations_AuthorRoundTrips(t *testing.T) {
	srv := newAnnotationsServer(t)
	ann := Annotation{ID: "a1", ChangeId: "kmzvwtqpslny", FilePath: "f.go", LineNum: 7, Comment: "check this", Author: "agent-name"}
	body, _ := json.Marshal(ann)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/annotations", body))
	require.Equal(t, http.StatusOK, w.Code)

	w = httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/annotations?changeId=kmzvwtqpslny", nil))
	var anns []Annotation
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &anns))
	require.Len(t, anns, 1)
	assert.Equal(t, "agent-name", anns[0].Author)
}

// TestAnnotations_RePostPreservesResolution locks the merge-on-upsert behavior
// added in mergeAnnotation. The agent_api.md "Review loop" tells agents to
// re-POST with the same id to amend a comment — without this merge, that
// re-POST (which omits resolution/status because the agent has no reason to
// echo them back) would silently wipe the user's accept/reject. Mirrors
// TestDocComments_RePostPreservesResolution.
func TestAnnotations_RePostPreservesResolution(t *testing.T) {
	srv := newAnnotationsServer(t)
	post := func(a Annotation) Annotation {
		t.Helper()
		body, _ := json.Marshal(a)
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, jsonPost("/api/annotations", body))
		require.Equal(t, http.StatusOK, w.Code)
		var got Annotation
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		return got
	}
	get := func() []Annotation {
		t.Helper()
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/annotations?changeId=kmzvwtqpslny", nil))
		var anns []Annotation
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &anns))
		return anns
	}

	// 1. Agent posts with no createdAt — server stamps one.
	first := post(Annotation{ID: "a1", ChangeId: "kmzvwtqpslny", FilePath: "f.go", LineNum: 7, Comment: "check this", Author: "agent-name"})
	require.NotZero(t, first.CreatedAt, "server must stamp createdAt when omitted")

	// 2. User resolves it (frontend sends both Status and Resolution).
	post(Annotation{ID: "a1", ChangeId: "kmzvwtqpslny", FilePath: "f.go", LineNum: 7, Comment: "check this",
		Author: "agent-name", Status: "resolved", Resolution: "wontfix", ResolvedAtCommitId: "deadbeef", CreatedAt: first.CreatedAt})

	// 3. Agent re-POSTs to amend the body, omitting resolution/status/createdAt
	//    (it has no reason to echo them — it doesn't know the user resolved it).
	resp := post(Annotation{ID: "a1", ChangeId: "kmzvwtqpslny", FilePath: "f.go", LineNum: 7, Comment: "check this — actually nvm", Author: "agent-name"})

	// The response AND the stored record must preserve the user's decision and
	// the original createdAt — the agent just amended the body.
	assert.Equal(t, "wontfix", resp.Resolution, "re-POST must not wipe the user's resolution")
	assert.Equal(t, "resolved", resp.Status)
	assert.Equal(t, "deadbeef", resp.ResolvedAtCommitId)
	assert.Equal(t, first.CreatedAt, resp.CreatedAt, "re-POST without createdAt must preserve original timestamp")
	assert.Equal(t, "check this — actually nvm", resp.Comment, "the body amendment must apply")

	stored := get()
	require.Len(t, stored, 1)
	assert.Equal(t, "wontfix", stored[0].Resolution)
	assert.Equal(t, "check this — actually nvm", stored[0].Comment)
}

func TestAnnotations_CRUD(t *testing.T) {
	srv := newAnnotationsServer(t)

	// Create
	ann := Annotation{ID: "a1", ChangeId: "kmzvwtqpslny", FilePath: "foo.go", LineNum: 42, Comment: "fix this"}
	body, _ := json.Marshal(ann)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/annotations", body))
	require.Equal(t, http.StatusOK, w.Code)

	// Read
	w = httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/annotations?changeId=kmzvwtqpslny", nil))
	var anns []Annotation
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &anns))
	require.Len(t, anns, 1)
	assert.Equal(t, "fix this", anns[0].Comment)

	// Update (upsert — same ID)
	ann.Comment = "fixed it"
	body, _ = json.Marshal(ann)
	w = httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/annotations", body))
	require.Equal(t, http.StatusOK, w.Code)

	w = httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/annotations?changeId=kmzvwtqpslny", nil))
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &anns))
	require.Len(t, anns, 1) // still one
	assert.Equal(t, "fixed it", anns[0].Comment)

	// Delete
	w = httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("DELETE", "/api/annotations?changeId=kmzvwtqpslny&id=a1", nil))
	require.Equal(t, http.StatusOK, w.Code)

	w = httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/annotations?changeId=kmzvwtqpslny", nil))
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &anns))
	assert.Empty(t, anns)
}

func TestAnnotations_MultipleIndependentChangeIds(t *testing.T) {
	srv := newAnnotationsServer(t)

	for _, cid := range []string{"kmzvwtqpslny", "zyxwvutsrqpo"} {
		ann := Annotation{ID: "a1", ChangeId: cid, FilePath: "foo.go", LineNum: 1, Comment: cid + "-comment"}
		body, _ := json.Marshal(ann)
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, jsonPost("/api/annotations", body))
		require.Equal(t, http.StatusOK, w.Code)
	}

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/annotations?changeId=kmzvwtqpslny", nil))
	var anns []Annotation
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &anns))
	require.Len(t, anns, 1)
	assert.Equal(t, "kmzvwtqpslny-comment", anns[0].Comment)
}

func TestAnnotations_DeleteClearAll(t *testing.T) {
	srv := newAnnotationsServer(t)

	for i, id := range []string{"a1", "a2", "a3"} {
		ann := Annotation{ID: id, ChangeId: "kmzvwtqpslny", FilePath: "foo.go", LineNum: i, Comment: "x"}
		body, _ := json.Marshal(ann)
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, jsonPost("/api/annotations", body))
		require.Equal(t, http.StatusOK, w.Code)
	}

	// Delete without id → clear all
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("DELETE", "/api/annotations?changeId=kmzvwtqpslny", nil))
	require.Equal(t, http.StatusOK, w.Code)

	// File removed (not an empty-array file)
	path, _ := annotationsPath("kmzvwtqpslny")
	_, err := os.Stat(path)
	assert.True(t, os.IsNotExist(err))

	w = httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/annotations?changeId=kmzvwtqpslny", nil))
	var anns []Annotation
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &anns))
	assert.Empty(t, anns)
}

func TestAnnotations_DeleteLastRemovesFile(t *testing.T) {
	srv := newAnnotationsServer(t)

	ann := Annotation{ID: "a1", ChangeId: "kmzvwtqpslny", FilePath: "foo.go", LineNum: 1, Comment: "x"}
	body, _ := json.Marshal(ann)
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/annotations", body))
	require.Equal(t, http.StatusOK, w.Code)

	w = httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("DELETE", "/api/annotations?changeId=kmzvwtqpslny&id=a1", nil))
	require.Equal(t, http.StatusOK, w.Code)

	path, _ := annotationsPath("kmzvwtqpslny")
	_, err := os.Stat(path)
	assert.True(t, os.IsNotExist(err), "file should be removed when last annotation deleted")
}

func TestAnnotations_Validation(t *testing.T) {
	srv := newAnnotationsServer(t)

	tests := []struct {
		name string
		req  *http.Request
	}{
		{"get missing changeId", httptest.NewRequest("GET", "/api/annotations", nil)},
		{"get invalid changeId", httptest.NewRequest("GET", "/api/annotations?changeId=../etc/passwd", nil)},
		{"delete missing changeId", httptest.NewRequest("DELETE", "/api/annotations", nil)},
		{"delete traversal", httptest.NewRequest("DELETE", "/api/annotations?changeId=..%2F..%2Fetc", nil)},
		{"post missing id", jsonPost("/api/annotations", []byte(`{"changeId":"abc","comment":"x"}`))},
		{"post missing changeId", jsonPost("/api/annotations", []byte(`{"id":"a1","comment":"x"}`))},
		{"post traversal changeId", jsonPost("/api/annotations", []byte(`{"id":"a1","changeId":"../x","comment":"x"}`))},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, tc.req)
			assert.Equal(t, http.StatusBadRequest, w.Code)
		})
	}
}

func TestAnnotationsPath_CharsetBoundary(t *testing.T) {
	// jj change_ids are lowercase alphanumeric (z-base32 without padding).
	// commit_ids (hex) should also work — they're [0-9a-f].
	// Regex should accept both, reject everything else.
	valid := []string{
		"abc", "xyz123", "zzzzzzzzzzzz", // change_id style
		"deadbeef", "0123456789abcdef", // commit_id style
		"a", // min length
		"a123456789012345678901234567890123456789012345678901234567890123", // 64 chars (max)
	}
	for _, id := range valid {
		t.Run("valid/"+id, func(t *testing.T) {
			p, err := annotationsPath(id)
			require.NoError(t, err)
			assert.Contains(t, p, id+".json")
			// No directory separators in the filename component
			assert.NotContains(t, filepath.Base(p), "/")
			assert.NotContains(t, filepath.Base(p), "\\")
		})
	}

	invalid := []string{
		"",              // empty
		"ABC",           // uppercase
		"abc-def",       // hyphen
		"abc.json",      // extension embedded
		"../etc/passwd", // traversal
		"abc/def",       // separator
		"abc\x00def",    // null byte
		"abc def",       // space
		"a123456789012345678901234567890123456789012345678901234567890123x", // 65 chars
	}
	for _, id := range invalid {
		t.Run("invalid/"+id, func(t *testing.T) {
			_, err := annotationsPath(id)
			assert.Error(t, err)
		})
	}
}

// A corrupt file holds human review comments: GET must not claim "none", and the
// next write must keep the bytes recoverable instead of replacing them.
func TestAnnotations_CorruptFileIsMovedAsideNotOverwritten(t *testing.T) {
	srv := newAnnotationsServer(t)
	path, _ := annotationsPath("kmzvwtqpslny")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(`{not json`), 0o644))

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/annotations?changeId=kmzvwtqpslny", nil))
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.FileExists(t, path, "a read never moves the file")

	// POST proceeds, with the corrupt bytes preserved next to it
	var anns []Annotation
	ann := Annotation{ID: "a1", ChangeId: "kmzvwtqpslny", FilePath: "foo.go", LineNum: 1, Comment: "x"}
	body, _ := json.Marshal(ann)
	w = httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/annotations", body))
	require.Equal(t, http.StatusOK, w.Code)

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &anns))
	assert.Len(t, anns, 1)

	backups, err := filepath.Glob(path + ".corrupt-*")
	require.NoError(t, err)
	require.Len(t, backups, 1)
	saved, err := os.ReadFile(backups[0])
	require.NoError(t, err)
	assert.Equal(t, `{not json`, string(saved))
}
