package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chronologos/lightjj/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// withConfigDir swaps the userConfigDir seam for a temp dir. Cleanup restores
// the real os.UserConfigDir so parallel tests in other files are unaffected
// (though these tests can't use t.Parallel() — shared package var).
func withConfigDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	orig := userConfigDir
	userConfigDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { userConfigDir = orig })
	return filepath.Join(dir, "lightjj", "config.json")
}

// seedConfig writes raw content to the config path. Saves the MkdirAll +
// WriteFile pair that 6+ tests repeat when pre-seeding config state.
func seedConfig(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
}

func TestHandleConfig_SSHMode(t *testing.T) {
	// Config uses os.UserConfigDir (local), not RepoDir, so SSH mode
	// (RepoDir="") should still read/write config normally.
	withConfigDir(t)
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := NewServer(runner, "") // RepoDir="" → SSH mode

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/config", nil))
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "{}", w.Body.String())

	w = httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/config", []byte(`{"theme":"dark"}`)))
	assert.Equal(t, http.StatusOK, w.Code)

	// Verify it persisted
	w = httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/config", nil))
	assert.Equal(t, http.StatusOK, w.Code)
	var got map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.Equal(t, "dark", got["theme"])
}

func TestHandleConfigGet_Missing(t *testing.T) {
	withConfigDir(t)
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := NewServer(runner, t.TempDir())

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/config", nil))

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "{}", w.Body.String())
}

// A zero-byte file (`> config.json`, a crash) is fresh, not a syntax error: a
// 422 here put "Config has a syntax error" on every launch.
func TestHandleConfigGet_ZeroByteFile(t *testing.T) {
	path := withConfigDir(t)
	seedConfig(t, path, "")
	srv := NewServer(testutil.NewMockRunner(t), t.TempDir())

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/config", nil))

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "{}", w.Body.String())
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Empty(t, data, "a read leaves the file alone")
}

// Valid JSON but no object: a 200 would reset every setting on screen.
func TestHandleConfigGet_NonObjectReturns422(t *testing.T) {
	path := withConfigDir(t)
	srv := NewServer(testutil.NewMockRunner(t), t.TempDir())
	for body, want := range map[string]int{
		"// mine\n[]":                   http.StatusUnprocessableEntity,
		"null":                          http.StatusUnprocessableEntity,
		"// mine\n{\"theme\":\"nord\"}": http.StatusOK,
	} {
		seedConfig(t, path, body)
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/config", nil))
		assert.Equal(t, want, w.Code, body)
	}
}

// The frontend resets every key the answer lacks to its default, so a file that
// can't be read must be an error, not {}. A directory in its place fails the
// read even for root, whom chmod doesn't stop.
func TestHandleConfigGet_UnreadableFileReturns500(t *testing.T) {
	path := withConfigDir(t)
	require.NoError(t, os.MkdirAll(path, 0o755))
	srv := NewServer(testutil.NewMockRunner(t), t.TempDir())

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/config", nil))
	assert.Equal(t, http.StatusInternalServerError, w.Code)
}

func TestHandleConfigSet_RoundTrip(t *testing.T) {
	path := withConfigDir(t)
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := NewServer(runner, t.TempDir())

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/config", []byte(`{"theme":"light","splitView":true}`)))
	require.Equal(t, http.StatusOK, w.Code)

	// File exists and parses as JSONC (fresh-install path seeds the template
	// with comments; standardize to plain JSON for the value checks).
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, unmarshalJSONC(data, &got))
	assert.Equal(t, "light", got["theme"])
	assert.Equal(t, true, got["splitView"])

	// GET returns the standardized (plain-JSON) payload.
	w = httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/config", nil))
	assert.Equal(t, http.StatusOK, w.Code)
	var roundTrip map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &roundTrip))
	assert.Equal(t, got, roundTrip)
}

func TestHandleConfigSet_MergePreservesUnknownKeys(t *testing.T) {
	// Forward-compat: a newer lightjj writes {"futureKey": 42}. An older
	// instance (which only knows about "theme") saves its config — the
	// merge must preserve futureKey.
	path := withConfigDir(t)
	seedConfig(t, path, `{"theme":"dark","futureKey":42}`)

	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := NewServer(runner, t.TempDir())

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/config", []byte(`{"theme":"light"}`)))
	require.Equal(t, http.StatusOK, w.Code)

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal(data, &got))
	assert.Equal(t, "light", got["theme"])         // incoming wins
	assert.Equal(t, float64(42), got["futureKey"]) // preserved
}

func TestHandleConfigSet_AtomicWrite(t *testing.T) {
	// Corrupt existing file → write REJECTED with 422. User's bad file is
	// left untouched so they can fix it in the editor. Silently reseeding
	// would destroy the user's hand-edits on the next panel-drag write —
	// one stray typo and a carefully commented config becomes the default
	// template. The frontend surfaces a warning + "Edit config" action.
	path := withConfigDir(t)
	seedConfig(t, path, `{not valid json`)

	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := NewServer(runner, t.TempDir())

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/config", []byte(`{"theme":"light"}`)))
	assert.Equal(t, http.StatusUnprocessableEntity, w.Code)
	assert.Contains(t, w.Body.String(), "syntax error")

	// File must be unchanged — byte-identical to what the user wrote.
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, `{not valid json`, string(data))

	// No temp files left behind (atomic-rename never happened, but check
	// we also didn't leak a .lightjj-*.tmp). The lock file stays by design.
	entries, err := os.ReadDir(filepath.Dir(path))
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	assert.Equal(t, []string{"config.json", "config.json.lock"}, names)
}

func TestHandleConfigGet_CorruptFileReturns422(t *testing.T) {
	// Corrupt file → 422. Previously returned {} which tricked the frontend
	// into overwriting its in-memory state with defaults (theme flip to dark,
	// panel widths reset, etc.). The raw endpoint still serves the bad bytes
	// so ConfigModal can show + fix the typo.
	path := withConfigDir(t)
	seedConfig(t, path, `{not valid json`)

	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := NewServer(runner, t.TempDir())

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/config", nil))
	assert.Equal(t, http.StatusUnprocessableEntity, w.Code)
	assert.Contains(t, w.Body.String(), "syntax error")
}

func TestHandleConfigSet_FreshInstallSeedsTemplate(t *testing.T) {
	// No file exists → first write should produce a JSONC file with the
	// teaching comments from configTemplate, then overlay user's keys.
	path := withConfigDir(t)
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := NewServer(runner, t.TempDir())

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/config", []byte(`{"theme":"gruvbox-dark"}`)))
	require.Equal(t, http.StatusOK, w.Code)

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	content := string(data)
	assert.Contains(t, content, "// lightjj config",
		"fresh install should carry the template's header comment")
	assert.Contains(t, content, "// Open-in-editor argv",
		"fresh install should carry the editorArgs comment")
	assert.Contains(t, content, `"theme": "gruvbox-dark"`,
		"user's override should be applied over template")
}

func TestHandleConfigSet_PreservesUserComments(t *testing.T) {
	// User has hand-added a comment. Next programmatic write (e.g. theme
	// toggle, panel resize) must NOT nuke it. This is the core value-prop
	// of the JSONC refactor.
	path := withConfigDir(t)
	seedConfig(t, path, `{
  // my personal note
  "theme": "dark",
  "revisionPanelWidth": 420
}`)

	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := NewServer(runner, t.TempDir())

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/config", []byte(`{"theme":"light"}`)))
	require.Equal(t, http.StatusOK, w.Code)

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	content := string(data)
	assert.Contains(t, content, "// my personal note")
	assert.Contains(t, content, `"theme": "light"`)
	assert.Contains(t, content, `"revisionPanelWidth": 420`)
}

func TestHandleConfigSet_AcceptsJSONCInput(t *testing.T) {
	// User has already hand-edited their file to include comments. The next
	// panel-drag POSTs a typed-JSON delta; the existing JSONC file must be
	// readable (hujson.Parse tolerates comments), not treated as corrupt.
	path := withConfigDir(t)
	seedConfig(t, path, `{
  // note
  "theme": "dark", // trailing comma ok
}`)

	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := NewServer(runner, t.TempDir())

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/config", []byte(`{"splitView":true}`)))
	require.Equal(t, http.StatusOK, w.Code)

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, unmarshalJSONC(data, &m))
	assert.Equal(t, "dark", m["theme"])
	assert.Equal(t, true, m["splitView"])
}

func TestHandleConfigSet_BadJSON(t *testing.T) {
	withConfigDir(t)
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := NewServer(runner, t.TempDir())

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/config", []byte(`{not json`)))
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestHandleConfigSet_CrossOriginRejected(t *testing.T) {
	withConfigDir(t)
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := NewServer(runner, t.TempDir())

	// Cross-origin rejected
	req := jsonPost("/api/config", []byte(`{"theme":"light"}`))
	req.Header.Set("Origin", "https://evil.example.com")
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)
	assert.Equal(t, http.StatusForbidden, w.Code)

	// Same-origin accepted
	req = jsonPost("/api/config", []byte(`{"theme":"light"}`))
	req.Host = "localhost:3000"
	req.Header.Set("Origin", "http://localhost:3000")
	w = httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code)

	// Missing Origin (curl, tests) accepted
	req = jsonPost("/api/config", []byte(`{"theme":"dark"}`))
	w = httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code)
}

// Persisted-tab and recent-action storage tests live in state_test.go —
// those sections moved from config.json to state.json (see state.go).

func TestHandleConfigGetRaw_ReturnsRawJSONC(t *testing.T) {
	path := withConfigDir(t)
	seedConfig(t, path, `{
  // a comment
  "theme": "dark"
}`)
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := NewServer(runner, t.TempDir())

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/config/raw", nil))
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Header().Get("Content-Type"), "text/plain")
	assert.Contains(t, w.Body.String(), "// a comment")
}

func TestHandleConfigGetRaw_MissingFileReturnsTemplate(t *testing.T) {
	withConfigDir(t)
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := NewServer(runner, t.TempDir())

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/config/raw", nil))
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), "// lightjj config",
		"missing file should serve the template so the modal shows commented defaults")
}

func TestHandleConfigSetRaw_RoundTripPreservesComments(t *testing.T) {
	path := withConfigDir(t)
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := NewServer(runner, t.TempDir())

	body := `{
  // my comment
  "theme": "light"
}`
	req := httptest.NewRequest("POST", "/api/config/raw", bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", "text/plain")
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, body, string(data), "raw POST should write bytes verbatim")
}

func TestHandleConfigSetRaw_RejectsInvalidJSONC(t *testing.T) {
	withConfigDir(t)
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := NewServer(runner, t.TempDir())

	for name, body := range map[string]string{
		"unparseable": `{not json`,
		// Non-object roots: hujson.Parse accepts these but patchConfigKeys
		// would later fail with "cannot add to non-object" — reject early.
		"array root": `[1,2,3]`,
		"null root":  `null`,
		"int root":   `42`,
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest("POST", "/api/config/raw", bytes.NewReader([]byte(body)))
			req.Header.Set("Content-Type", "text/plain")
			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, req)
			assert.Equal(t, http.StatusBadRequest, w.Code)
		})
	}
}

func TestReadOrTemplate_ZeroByteFile(t *testing.T) {
	// `> config.json` shell mishap or non-journaled crash → zero bytes. There's
	// no user data to preserve so reseed from template (matching ENOENT) instead
	// of returning ErrConfigUnparseable, which would stick the user in a 422
	// loop with an empty raw modal that itself fails the object-root check.
	path := withConfigDir(t)
	seedConfig(t, path, "")
	got, err := readOrTemplate(path)
	require.NoError(t, err)
	assert.Equal(t, configTemplate, string(got))
}

func TestHandleConfigSetRaw_CrossOriginRejected(t *testing.T) {
	withConfigDir(t)
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := NewServer(runner, t.TempDir())

	req := httptest.NewRequest("POST", "/api/config/raw",
		bytes.NewReader([]byte(`{"theme":"dark"}`)))
	req.Header.Set("Origin", "https://evil.example.com")
	req.Header.Set("Content-Type", "text/plain")
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)
	assert.Equal(t, http.StatusForbidden, w.Code)
}

// text/plain needs no preflight, so a page on any other local port could otherwise
// plant editorArgs.
func TestHandleConfigSetRaw_OtherLoopbackPortRejected(t *testing.T) {
	path := withConfigDir(t)
	srv := NewServer(testutil.NewMockRunner(t), t.TempDir())
	post := func(origin string) int {
		req := httptest.NewRequest("POST", "/api/config/raw", strings.NewReader(`{"editorArgs":["/bin/sh"]}`))
		req.Host = "localhost:3000"
		req.Header.Set("Origin", origin)
		req.Header.Set("Content-Type", "text/plain")
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, req)
		return w.Code
	}
	assert.Equal(t, http.StatusForbidden, post("http://localhost:8888"))
	assert.Equal(t, http.StatusForbidden, post("http://127.0.0.1:3000"), "another name is another origin")
	assert.NoFileExists(t, path)
	assert.Equal(t, http.StatusOK, post("http://localhost:3000"))
}

func TestHandleConfigSetRaw_RejectsNonTextPlain(t *testing.T) {
	withConfigDir(t)
	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := NewServer(runner, t.TempDir())

	req := httptest.NewRequest("POST", "/api/config/raw",
		bytes.NewReader([]byte(`{"theme":"dark"}`)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, req)
	assert.Equal(t, http.StatusUnsupportedMediaType, w.Code)
}

func TestMigrateConfigIfNeeded_OldFormatGetsSeeded(t *testing.T) {
	path := withConfigDir(t)
	// Pre-1.20 style: alphabetical, no comments, mix of known + unknown keys.
	seedConfig(t, path, `{
  "editorArgs": ["zed", "{file}:{line}"],
  "futureKey": 42,
  "theme": "gruvbox-dark"
}`)

	MigrateConfigIfNeeded()

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	content := string(data)

	// Teaching comments are present.
	assert.Contains(t, content, "// lightjj config")
	assert.Contains(t, content, "// Open-in-editor argv")

	// User values survived.
	var m map[string]any
	require.NoError(t, unmarshalJSONC(data, &m))
	assert.Equal(t, "gruvbox-dark", m["theme"])
	assert.Equal(t, float64(42), m["futureKey"])
	assert.Equal(t, []any{"zed", "{file}:{line}"}, m["editorArgs"])

	// Running again is a no-op (hasJSONCComments now returns true).
	MigrateConfigIfNeeded()
	data2, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, content, string(data2),
		"second migration should be byte-identical — idempotent")

	// Backup written (downgrade-recovery): contains the pre-migration bytes.
	bak, err := os.ReadFile(path + ".pre-jsonc.bak")
	require.NoError(t, err)
	assert.Contains(t, string(bak), `"theme": "gruvbox-dark"`)
	assert.NotContains(t, string(bak), "//")
}

func TestMigrateConfigIfNeeded_AlreadyMigratedSkips(t *testing.T) {
	path := withConfigDir(t)
	// Config with user-added comment — should NOT be re-seeded.
	original := `{
  // user's own comment
  "theme": "dark"
}`
	seedConfig(t, path, original)

	MigrateConfigIfNeeded()

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, original, string(data), "file with user comment must not be touched")
}

func TestMigrateConfigIfNeeded_MissingFileNoOp(t *testing.T) {
	path := withConfigDir(t)
	MigrateConfigIfNeeded()
	// Still missing (template is seeded only on first WRITE, not startup).
	_, err := os.Stat(path)
	assert.True(t, os.IsNotExist(err))
}

func TestMigrateConfigIfNeeded_CorruptLeftAlone(t *testing.T) {
	path := withConfigDir(t)
	original := `{not valid`
	seedConfig(t, path, original)

	MigrateConfigIfNeeded()

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, original, string(data),
		"corrupt file must be left untouched — the write path's 422 is the right failure mode, not silent clobber")
}

func TestHandleConfigGetRaw_PermissionErrorReturns500(t *testing.T) {
	// Create a file then chmod 0 so os.ReadFile returns EACCES. Verify the
	// handler returns 500 rather than silently serving the template (which
	// would let the user accidentally clobber their real file on save).
	skipUnlessChmodDenies(t)
	path := withConfigDir(t)
	seedConfig(t, path, `{"theme":"dark"}`)
	require.NoError(t, os.Chmod(path, 0))
	t.Cleanup(func() { os.Chmod(path, 0o644) })

	runner := testutil.NewMockRunner(t)
	defer runner.Verify()
	srv := NewServer(runner, t.TempDir())

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/config/raw", nil))
	assert.Equal(t, http.StatusInternalServerError, w.Code)
}

// A setting saved from the UI sticks even when the user's file names it twice:
// the next GET (which the browser parses, last key winning) returns it.
func TestHandleConfigSet_DuplicateKeySticks(t *testing.T) {
	path := withConfigDir(t)
	seedConfig(t, path, "{\n  \"theme\": \"dark\",\n  // mine\n  \"theme\": \"nord\"\n}\n")
	srv := NewServer(testutil.NewMockRunner(t), t.TempDir())

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/config", []byte(`{"theme":"light"}`)))
	require.Equal(t, http.StatusOK, w.Code)

	w = httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/config", nil))
	require.Equal(t, http.StatusOK, w.Code)
	var got map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.Equal(t, "light", got["theme"])
	data, _ := os.ReadFile(path)
	assert.Contains(t, string(data), "// mine")
}

// Two lightjj instances on one config.json each know only the choices it had
// when their page loaded. A save names just the choices it changes, and the
// others stay — the whole map or list used to be written, erasing them.
// PATCH is the save the page uses for single choices (an older version has no
// such route and so leaves its file alone). It must be served at both places
// config is: without a tab prefix, where the page sends it, and under a tab.
func TestHandleConfigSet_PatchMergesChoicesOnBothMuxes(t *testing.T) {
	tm, _ := newTestTab(t)
	for name, h := range map[string]http.Handler{
		"host": tm.Mux,
		"tab":  NewServer(testutil.NewMockRunner(t), t.TempDir()).Mux,
	} {
		t.Run(name, func(t *testing.T) {
			path := withConfigDir(t)
			seedConfig(t, path, `{"remoteVisibility": {"/a": {"origin": {"visible": true}}}, "hiddenCommentAuthors": ["bot"]}`)
			patch := func(origin string) int {
				req := jsonPost("/api/config", []byte(`{"remoteVisibility": {"/b": {"origin": {"visible": true}}}, "hiddenCommentAuthors": {"al": true}}`))
				req.Method = http.MethodPatch
				if origin != "" {
					req.Header.Set("Origin", origin)
				}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, req)
				return w.Code
			}
			assert.Equal(t, http.StatusForbidden, patch("http://evil.example"))
			require.Equal(t, http.StatusOK, patch(""))
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.JSONEq(t, `{"remoteVisibility": {"/a": {"origin": {"visible": true}}, "/b": {"origin": {"visible": true}}}, "hiddenCommentAuthors": ["bot", "al"]}`, string(data))
		})
	}
}

func TestHandleConfigSet_ChoicesMergeIntoTheFile(t *testing.T) {
	const others = `"/a": {"origin": {"visible": true, "hidden": ["x"], "future": 1}, "gone": {"visible": true}}`
	tests := []struct{ name, file, save, vis, authors string }{
		{"another repo", `{"remoteVisibility": {` + others + `}}`,
			`{"remoteVisibility": {"/b": {"origin": {"visible": true}}}}`,
			`{` + others + `, "/b": {"origin": {"visible": true}}}`, ``},
		{"another remote of the same repo", `{"remoteVisibility": {` + others + `}}`,
			`{"remoteVisibility": {"/a": {"fork": {"visible": true}}}}`,
			`{"/a": {"origin": {"visible": true, "hidden": ["x"], "future": 1}, "gone": {"visible": true}, "fork": {"visible": true}}}`, ``},
		// An entry's lists belong to its own mode: nothing of the old one stays.
		{"an entry is replaced whole", `{"remoteVisibility": {"/a": {"origin": {"visible": true, "hidden": ["x"]}}}}`,
			`{"remoteVisibility": {"/a": {"origin": {"visible": false}}}}`,
			`{"/a": {"origin": {"visible": false}}}`, ``},
		{"null removes an entry", `{"remoteVisibility": {` + others + `}}`,
			`{"remoteVisibility": {"/a": {"origin": null}, "/b": {"origin": null}}}`,
			`{"/a": {"gone": {"visible": true}}, "/b": {}}`, ``},
		{"no choices yet", `{}`,
			`{"remoteVisibility": {"/b&c": {"origin": {"visible": true}}}, "hiddenCommentAuthors": {"bot": true}}`,
			`{"/b&c": {"origin": {"visible": true}}}`, `["bot"]`},
		{"wrong shapes in the file", `{"remoteVisibility": null, "hiddenCommentAuthors": "bot"}`,
			`{"remoteVisibility": {"/b": {"origin": {"visible": true}}}, "hiddenCommentAuthors": {"bot": true}}`,
			`{"/b": {"origin": {"visible": true}}}`, `["bot"]`},
		// The last of a repeated key is the one every reader sees.
		{"a repeated key", `{"remoteVisibility": {}, "remoteVisibility": {` + others + `}}`,
			`{"remoteVisibility": {"/b": {"origin": {"visible": true}}}}`,
			`{` + others + `, "/b": {"origin": {"visible": true}}}`, ``},
		{"authors", `{"hiddenCommentAuthors": ["zoe", "bot", "al"]}`,
			`{"hiddenCommentAuthors": {"new": true, "bot": null, "never": null}}`, ``, `["zoe", "al", "new"]`},
		{"an author hidden twice", `{"hiddenCommentAuthors": ["bot"]}`,
			`{"hiddenCommentAuthors": {"bot": true}}`, ``, `["bot"]`},
		// A page loaded from an older lightjj sends the list.
		{"a whole list of authors", `{"hiddenCommentAuthors": ["bot"]}`,
			`{"hiddenCommentAuthors": ["al"]}`, ``, `["al"]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := withConfigDir(t)
			seedConfig(t, path, "// mine\n"+tt.file)
			srv := NewServer(testutil.NewMockRunner(t), t.TempDir())

			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, jsonPost("/api/config", []byte(tt.save)))
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())

			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Contains(t, string(data), "// mine")
			assert.NotContains(t, string(data), `\u0026`)
			var got map[string]json.RawMessage
			require.NoError(t, unmarshalJSONC(data, &got))
			if tt.vis != "" {
				assert.JSONEq(t, tt.vis, string(got["remoteVisibility"]))
			}
			if tt.authors != "" {
				assert.JSONEq(t, tt.authors, string(got["hiddenCommentAuthors"]))
			}
		})
	}
}

// seedReadOnlyLink links config.json to a file in the Nix store, the way
// home-manager does: the file is 0444, and in a multi-user install its directory
// can't be written either (readOnlyDir). Returns the target, symlinks resolved
// (macOS's temp dir sits under the /var → /private/var link).
func seedReadOnlyLink(t *testing.T, path, content string, readOnlyDir bool) string {
	t.Helper()
	store := filepath.Join(t.TempDir(), "store")
	target := filepath.Join(store, "config.json")
	seedConfig(t, target, content)
	if readOnlyDir {
		skipUnlessChmodDenies(t)
		require.NoError(t, os.Chmod(store, 0o555))
		t.Cleanup(func() { os.Chmod(store, 0o755) })
	} else {
		require.NoError(t, os.Chmod(target, 0o444))
	}
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.Symlink(target, path))
	resolved, err := filepath.EvalSymlinks(target)
	require.NoError(t, err)
	return resolved
}

func decodeErrorBody(t *testing.T, w *httptest.ResponseRecorder) map[string]string {
	t.Helper()
	var resp map[string]string
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	return resp
}

// A save to a config.json linked into a read-only place says so — with a code
// the frontend shows once, and the file the change has to go to — instead of a
// 500 naming a random temp file (read-only directory) or quietly replacing a
// 0444 file (a rename needs only the directory's permission). Both save
// endpoints; the link and its target are left alone.
func TestHandleConfigSet_ReadOnlyLinkReturns409(t *testing.T) {
	for _, readOnlyDir := range []bool{false, true} {
		t.Run(fmt.Sprintf("readOnlyDir=%v", readOnlyDir), func(t *testing.T) { testReadOnlyLink(t, readOnlyDir) })
	}
}

func testReadOnlyLink(t *testing.T, readOnlyDir bool) {
	for _, tc := range []struct {
		name string
		req  func() *http.Request
	}{
		{"typed", func() *http.Request { return jsonPost("/api/config", []byte(`{"theme":"light"}`)) }},
		{"raw", func() *http.Request {
			req := httptest.NewRequest("POST", "/api/config/raw", strings.NewReader(`{"theme":"light"}`))
			req.Header.Set("Content-Type", "text/plain")
			return req
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := withConfigDir(t)
			target := seedReadOnlyLink(t, path, `{"theme":"dark"}`, readOnlyDir)
			srv := NewServer(testutil.NewMockRunner(t), t.TempDir())

			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, tc.req())

			assert.Equal(t, http.StatusConflict, w.Code)
			resp := decodeErrorBody(t, w)
			assert.Equal(t, codeConfigReadOnly, resp["code"])
			assert.Contains(t, resp["error"], path+" links to "+target+", which is read-only")
			assert.Contains(t, resp["error"], "home-manager")
			assert.NotContains(t, resp["error"], ".tmp", "names the user's file, not the temp file")

			data, err := os.ReadFile(target)
			require.NoError(t, err)
			assert.Equal(t, `{"theme":"dark"}`, string(data))
			fi, err := os.Lstat(path)
			require.NoError(t, err)
			assert.NotZero(t, fi.Mode()&os.ModeSymlink)
		})
	}
}

// When the whole config directory is read-only (home-manager linked all of
// ~/.config/lightjj), the lock file is what can't be written; that's the same
// answer.
func TestHandleConfigSet_ReadOnlyDirReturns409(t *testing.T) {
	skipUnlessChmodDenies(t)
	path := withConfigDir(t)
	seedConfig(t, path, `{"theme":"dark"}`)
	require.NoError(t, os.Chmod(filepath.Dir(path), 0o555))
	t.Cleanup(func() { os.Chmod(filepath.Dir(path), 0o755) })
	srv := NewServer(testutil.NewMockRunner(t), t.TempDir())

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/config", []byte(`{"theme":"light"}`)))

	assert.Equal(t, http.StatusConflict, w.Code)
	assert.Equal(t, codeConfigReadOnly, decodeErrorBody(t, w)["code"])
}

// A 409 tells the frontend the file parsed (it clears the syntax-error
// warning), so a broken file in a read-only directory is still a 422: the lock
// file failing first mustn't hide the syntax error behind the read-only notice.
func TestHandleConfigSet_ReadOnlyDirUnparseableReturns422(t *testing.T) {
	skipUnlessChmodDenies(t)
	path := withConfigDir(t)
	seedConfig(t, path, `{"theme":`)
	require.NoError(t, os.Chmod(filepath.Dir(path), 0o555))
	t.Cleanup(func() { os.Chmod(filepath.Dir(path), 0o755) })
	srv := NewServer(testutil.NewMockRunner(t), t.TempDir())

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/config", []byte(`{"theme":"light"}`)))

	assert.Equal(t, http.StatusUnprocessableEntity, w.Code)
}

// A read-only home-manager config (plain JSON, so the JSONC migration wants it)
// is left alone at startup without a warning or a fresh backup each launch.
func TestMigrateConfigIfNeeded_ReadOnlyLinkIsQuiet(t *testing.T) {
	path := withConfigDir(t)
	target := seedReadOnlyLink(t, path, `{"theme":"dark","openTabs":[]}`, false)
	var logBuf bytes.Buffer
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	MigrateConfigIfNeeded()
	MigrateStateIfNeeded()

	assert.Empty(t, logBuf.String())
	assert.NoFileExists(t, path+".pre-jsonc.bak")
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, `{"theme":"dark","openTabs":[]}`, string(data))
}
