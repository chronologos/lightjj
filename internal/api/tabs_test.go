package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chronologos/lightjj/internal/jj"
	"github.com/chronologos/lightjj/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// allowTabEnrichment permits the lazy per-tab lookups handleList triggers
// (workspace list). Output resolves wsName to "default".
func allowTabEnrichment(r *testutil.MockRunner) {
	r.Allow(jj.WorkspaceList()).SetOutput([]byte(`{"name":"default","change_id":"abc","commit_id":"def","current":true,"path":"/test/repo"}` + "\n"))
}

// newTestTab returns a TabManager with one tab mounting a mock-backed Server.
// Factory is nil → handleCreate returns 501 (like SSH mode), so tests that
// cover create use a custom factory inline.
func newTestTab(t *testing.T) (*TabManager, *testutil.MockRunner) {
	runner := testutil.NewMockRunner(t)
	runner.Allow(jj.CurrentOpId()).SetOutput([]byte("abc123"))
	allowTabEnrichment(runner)
	srv := NewServer(runner, "")
	tm := NewTabManager(nil, nil)
	tm.AddTab(srv, "/test/repo")
	return tm, runner
}

func TestTabDispatch(t *testing.T) {
	tm, runner := newTestTab(t)
	runner.Expect(jj.LogGraph("", 500)).SetOutput([]byte(""))
	defer runner.Verify()

	// /tab/0/api/log → strips prefix → Server sees /api/log
	req := httptest.NewRequest("GET", "/tab/0/api/log", nil)
	w := httptest.NewRecorder()
	tm.Mux.ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestTabDispatch_UnknownID(t *testing.T) {
	tm, _ := newTestTab(t)
	req := httptest.NewRequest("GET", "/tab/99/api/log", nil)
	w := httptest.NewRecorder()
	tm.Mux.ServeHTTP(w, req)
	assert.Equal(t, http.StatusNotFound, w.Code)
	// The page reports an action that outlived its tab with this, not "Not Found".
	assert.JSONEq(t, `{"error":"this tab is no longer open, so this didn't run","code":"`+ErrCodeTabNotOpen+`"}`, w.Body.String())
}

func TestTabList(t *testing.T) {
	tm, _ := newTestTab(t)
	req := httptest.NewRequest("GET", "/tabs", nil)
	w := httptest.NewRecorder()
	tm.Mux.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	var tabs []Tab
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &tabs))
	require.Len(t, tabs, 1)
	assert.Equal(t, "0", tabs[0].ID)
	assert.Equal(t, "repo", tabs[0].Kind)
	assert.Equal(t, "repo", tabs[0].Name) // filepath.Base("/test/repo")
	assert.Equal(t, "/test/repo", tabs[0].Path)
}

func TestTabList_StableOrder(t *testing.T) {
	tm := NewTabManager(nil, nil)
	// AddTab three times, then verify list order is open order, not map-random.
	var ids []string
	for i := 0; i < 3; i++ {
		runner := testutil.NewMockRunner(t)
		runner.Allow(jj.CurrentOpId()).SetOutput([]byte("op"))
		allowTabEnrichment(runner)
		ids = append(ids, tm.AddTab(NewServer(runner, ""), "/r").ID)
	}
	w := httptest.NewRecorder()
	tm.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/tabs", nil))
	var tabs []Tab
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &tabs))
	require.Len(t, tabs, 3)
	assert.Equal(t, LaunchTabID, tabs[0].ID)
	assert.Equal(t, ids, []string{tabs[0].ID, tabs[1].ID, tabs[2].ID})
}

// TestTabList_Enrichment covers the grouping-key derivation: two tabs — one
// primary workspace, one secondary (pointer file) — must produce identical
// RepoRoot values so the frontend groups them. Regression guard for the v1
// spec's mismatch (primary = Path, secondary = pointer content) that would
// have made grouping never happen.
func TestTabList_Enrichment(t *testing.T) {
	tmp := physicalTempDir(t)
	primary := filepath.Join(tmp, "proj")
	secondary := filepath.Join(tmp, "proj-ws")
	require.NoError(t, os.MkdirAll(filepath.Join(primary, ".jj", "repo"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(secondary, ".jj"), 0o755))
	// Secondary's .jj/repo is a pointer FILE relative to its .jj/ dir.
	require.NoError(t, os.WriteFile(filepath.Join(secondary, ".jj", "repo"),
		[]byte("../../proj/.jj/repo\n"), 0o644))

	tm := NewTabManager(nil, nil)
	mk := func(dir string, stale bool) *Server {
		r := testutil.NewMockRunner(t)
		r.Allow(jj.CurrentOpId()).SetOutput([]byte("op"))
		allowTabEnrichment(r)
		s := NewServer(r, dir)
		s.Watcher = newWatcher(s)
		s.Watcher.stale.Store(stale)
		return s
	}
	sPri := mk(primary, false)
	sSec := mk(secondary, true)
	tm.AddTab(sPri, primary)
	tm.AddTab(sSec, secondary)
	// wsName resolves off-path (resolveWsNameAsync); MockRunner is synchronous
	// so the goroutine completes fast, but we still need to wait for it.
	require.Eventually(t, func() bool {
		return sPri.wsNameCached() != "" && sSec.wsNameCached() != ""
	}, time.Second, time.Millisecond)

	w := httptest.NewRecorder()
	tm.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/tabs", nil))
	require.Equal(t, http.StatusOK, w.Code)

	var tabs []Tab
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &tabs))
	require.Len(t, tabs, 2)
	assert.Equal(t, primary, tabs[0].RepoRoot, "primary repoRoot = own path")
	assert.Equal(t, primary, tabs[1].RepoRoot, "secondary repoRoot = primary's path (grouping key)")
	assert.Equal(t, "default", tabs[0].WsName)
	assert.False(t, tabs[0].Stale)
	assert.True(t, tabs[1].Stale)
}

func TestTabList_Enrichment_NoLocalFS(t *testing.T) {
	// SSH/test mode: RepoDir="" → RepoRoot="" (renders solo, ungrouped).
	tm, _ := newTestTab(t)
	w := httptest.NewRecorder()
	tm.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/tabs", nil))
	var tabs []Tab
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &tabs))
	require.Len(t, tabs, 1)
	assert.Empty(t, tabs[0].RepoRoot)
}

func TestTabCreate_NoFactory(t *testing.T) {
	tm, _ := newTestTab(t)
	w := httptest.NewRecorder()
	tm.Mux.ServeHTTP(w, jsonPost("/tabs", []byte(`{"path":"/some/repo"}`)))
	assert.Equal(t, http.StatusNotImplemented, w.Code)
}

func TestTabCreate_Validation(t *testing.T) {
	nopeFactory := func(path string) *Server {
		t.Fatalf("factory should not be called for invalid input")
		return nil
	}
	rejectRel := func(path string) (string, error) {
		if !strings.HasPrefix(path, "/") {
			return "", errors.New("path must be absolute")
		}
		return path, nil
	}
	tm := NewTabManager(nopeFactory, rejectRel)
	runner := testutil.NewMockRunner(t)
	runner.Allow(jj.CurrentOpId()).SetOutput([]byte("op"))
	tm.AddTab(NewServer(runner, ""), "/start")

	cases := []struct {
		body string
		want int
	}{
		{`{}`, http.StatusBadRequest},                       // empty path
		{`{"path":"relative/path"}`, http.StatusBadRequest}, // resolver rejects
		{`{"path":"/ok\npath"}`, http.StatusBadRequest},     // newline injection guard
		{`{not json`, http.StatusBadRequest},                // malformed
	}
	for _, tc := range cases {
		w := httptest.NewRecorder()
		tm.Mux.ServeHTTP(w, jsonPost("/tabs", []byte(tc.body)))
		assert.Equal(t, tc.want, w.Code, "body=%s", tc.body)
	}
}

func TestTabCreate_DedupAndFactory(t *testing.T) {
	// Now testable end-to-end: injected resolve means no real jj subprocess.
	factoryCalls := 0
	newTab := func(root string) *Server {
		factoryCalls++
		r := testutil.NewMockRunner(t)
		r.Allow(jj.CurrentOpId()).SetOutput([]byte("op"))
		return NewServer(r, "")
	}
	// Resolve canonicalizes to the same root for both inputs.
	resolve := func(path string) (string, error) { return "/canon", nil }
	tm := NewTabManager(newTab, resolve)
	r := testutil.NewMockRunner(t)
	r.Allow(jj.CurrentOpId()).SetOutput([]byte("op"))
	tm.AddTab(NewServer(r, ""), "/start")

	// First open: factory runs, tab created.
	w := httptest.NewRecorder()
	tm.Mux.ServeHTTP(w, jsonPost("/tabs", []byte(`{"path":"/canon/sub"}`)))
	require.Equal(t, http.StatusOK, w.Code)
	var t1 Tab
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &t1))
	assert.Equal(t, "/canon", t1.Path)
	assert.Equal(t, 1, factoryCalls)

	// Second open with different input, same canonical root: dedup returns
	// existing tab, factory NOT called again.
	w = httptest.NewRecorder()
	tm.Mux.ServeHTTP(w, jsonPost("/tabs", []byte(`{"path":"/canon"}`)))
	require.Equal(t, http.StatusOK, w.Code)
	var t2 Tab
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &t2))
	assert.Equal(t, t1.ID, t2.ID)
	assert.Equal(t, 1, factoryCalls, "dedup should prevent second factory call")
}

func TestTabManager_SharedSnapshotPause(t *testing.T) {
	// Counter sharing is keyed by canonical repo path and resolved at watcher
	// CONSTRUCTION (pauseCounterFor in watcher.go) — TabManager does no
	// counter wiring. In production the tab factory builds each Server with
	// RepoDir = the same canonical root that AddTab mounts it under, so tabs
	// pointing at one working copy share one counter.
	tm := NewTabManager(nil, nil)
	mk := func(repoDir string) *Server {
		s := &Server{RepoDir: repoDir}
		s.Watcher = newWatcher(s)
		return s
	}
	a, b, c := mk("/repo/one"), mk("/repo/one"), mk("/repo/two")
	tm.AddTab(a, "/repo/one")
	tm.AddTab(b, "/repo/one") // same canonical path → shared counter
	tm.AddTab(c, "/repo/two")

	require.Same(t, a.Watcher.snapshotPaused, b.Watcher.snapshotPaused, "same-path tabs must share counter")
	require.NotSame(t, a.Watcher.snapshotPaused, c.Watcher.snapshotPaused)

	resume := a.pauseSnapshot()
	assert.EqualValues(t, 1, b.Watcher.snapshotPaused.Load(), "push in tab A must pause tab B's snapshot")
	assert.EqualValues(t, 0, c.Watcher.snapshotPaused.Load())

	ran, _ := b.trySnapshot(context.Background())
	assert.False(t, ran, "tab B's trySnapshot must skip while tab A's mutation is in flight")

	resume()
	assert.EqualValues(t, 0, b.Watcher.snapshotPaused.Load())
}

func TestTabManager_OpenTabRoots(t *testing.T) {
	tm := NewTabManager(nil, nil)
	mkSrv := func() *Server {
		r := testutil.NewMockRunner(t)
		r.Allow(jj.CurrentOpId()).SetOutput([]byte("op"))
		return NewServer(r, "")
	}

	s0 := mkSrv()
	tm.AddTab(s0, "/repo/main")
	s1 := mkSrv()
	feat := tm.AddTab(s1, "/repo/feat")

	// Every mounted Server gets the injection (startup tab included) and they
	// all see the same live tab set.
	require.NotNil(t, s0.OpenTabRoots)
	require.NotNil(t, s1.OpenTabRoots)
	assert.ElementsMatch(t, []string{"/repo/main", "/repo/feat"}, s0.OpenTabRoots())
	assert.ElementsMatch(t, []string{"/repo/main", "/repo/feat"}, s1.OpenTabRoots())

	// Closing a tab drops its root from the report.
	w := httptest.NewRecorder()
	tm.Mux.ServeHTTP(w, httptest.NewRequest("DELETE", "/tabs/"+feat.ID, nil))
	require.Equal(t, http.StatusOK, w.Code)
	assert.ElementsMatch(t, []string{"/repo/main"}, s0.OpenTabRoots())
}

// TestTabManager_TabRefsAndOnTabsChange covers the out-of-package hook the
// agent-discovery session file rides on: TabRefs snapshots id+path in id
// order (tab 0 included), OnTabsChange fires after HTTP open and close but
// NOT for startup AddTab, and a listener calling TabRefs from inside the
// callback sees the post-change set (callback runs outside m.mu).
func TestTabManager_TabRefsAndOnTabsChange(t *testing.T) {
	mkSrv := func() *Server {
		r := testutil.NewMockRunner(t)
		r.Allow(jj.CurrentOpId()).SetOutput([]byte("op"))
		return NewServer(r, "")
	}
	tm := NewTabManager(func(string) *Server { return mkSrv() }, func(p string) (string, error) { return p, nil })
	var seen [][]TabRef
	tm.OnTabsChange = func() { seen = append(seen, tm.TabRefs()) }

	tm.AddTab(mkSrv(), "/repo/main")
	restored := tm.AddTab(mkSrv(), "/repo/restored").ID
	assert.Empty(t, seen, "startup AddTab must not fire OnTabsChange")
	assert.Equal(t, []TabRef{{ID: "0", Path: "/repo/main"}, {ID: restored, Path: "/repo/restored"}}, tm.TabRefs())

	w := httptest.NewRecorder()
	tm.Mux.ServeHTTP(w, jsonPost("/tabs", []byte(`{"path":"/repo/new"}`)))
	require.Equal(t, http.StatusOK, w.Code)
	var opened Tab
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &opened))
	require.Len(t, seen, 1)
	assert.Equal(t, []TabRef{{"0", "/repo/main"}, {restored, "/repo/restored"}, {opened.ID, "/repo/new"}}, seen[0])

	// Dedup hit (already open) is not a change.
	w = httptest.NewRecorder()
	tm.Mux.ServeHTTP(w, jsonPost("/tabs", []byte(`{"path":"/repo/new"}`)))
	require.Equal(t, http.StatusOK, w.Code)
	assert.Len(t, seen, 1)

	w = httptest.NewRecorder()
	tm.Mux.ServeHTTP(w, httptest.NewRequest("DELETE", "/tabs/"+restored, nil))
	require.Equal(t, http.StatusOK, w.Code)
	require.Len(t, seen, 2)
	assert.Equal(t, []TabRef{{"0", "/repo/main"}, {opened.ID, "/repo/new"}}, seen[1])

	// Rejected close (tab 0) is not a change either.
	w = httptest.NewRecorder()
	tm.Mux.ServeHTTP(w, httptest.NewRequest("DELETE", "/tabs/0", nil))
	require.Equal(t, http.StatusBadRequest, w.Code)
	assert.Len(t, seen, 2)
}

func TestTabManager_SiblingRecovery(t *testing.T) {
	tm := NewTabManager(nil, nil)
	mount := func(path string) *Server {
		srv := &Server{Runner: testutil.NewMockRunner(t), Mux: http.NewServeMux()}
		srv.Watcher = newWatcher(srv)
		tm.AddTab(srv, path)
		return srv
	}
	a, b := mount("/a"), mount("/b")
	a.Watcher.setStale(true)
	b.Watcher.setStale(true)
	rev := tm.tabsRevision()
	a.TabRecovered("/b")
	assert.False(t, b.Watcher.Stale())
	assert.True(t, a.Watcher.Stale())
	assert.Greater(t, tm.tabsRevision(), rev)
	a.TabRecovered("/not-open")
}

// Another window's tab bar follows opens and closes too.
func TestTabManager_OpenAndCloseBumpRevision(t *testing.T) {
	newTab := func(string) *Server { return NewServer(testutil.NewMockRunner(t), "") }
	tm := NewTabManager(newTab, func(p string) (string, error) { return p, nil })
	tm.AddTab(newTab(""), "/start")
	var opened Tab
	for _, req := range []func() *http.Request{
		func() *http.Request { return jsonPost("/tabs", []byte(`{"path":"/x"}`)) },
		func() *http.Request { return httptest.NewRequest("DELETE", "/tabs/"+opened.ID, nil) },
	} {
		rev := tm.tabsRevision()
		w := httptest.NewRecorder()
		tm.Mux.ServeHTTP(w, req())
		require.Equal(t, http.StatusOK, w.Code)
		assert.Greater(t, tm.tabsRevision(), rev)
		if opened.ID == "" {
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &opened))
		}
	}
}

func TestTabFindByPath(t *testing.T) {
	tm := NewTabManager(nil, nil)
	runner := testutil.NewMockRunner(t)
	runner.Allow(jj.CurrentOpId()).SetOutput([]byte("op"))
	t0 := tm.AddTab(NewServer(runner, ""), "/canonical/root")

	assert.Same(t, t0, tm.FindByPath("/canonical/root"))
	assert.Nil(t, tm.FindByPath("/other"))
}

func TestTabClose(t *testing.T) {
	tm := NewTabManager(nil, nil)
	var id string
	for i := 0; i < 2; i++ {
		runner := testutil.NewMockRunner(t)
		runner.Allow(jj.CurrentOpId()).SetOutput([]byte("op"))
		id = tm.AddTab(NewServer(runner, ""), "/r").ID
	}

	w := httptest.NewRecorder()
	tm.Mux.ServeHTTP(w, httptest.NewRequest("DELETE", "/tabs/"+id, nil))
	assert.Equal(t, http.StatusOK, w.Code)

	tm.mu.RLock()
	_, exists := tm.tabs[id]
	tm.mu.RUnlock()
	assert.False(t, exists)

	// Dispatch to closed tab now 404s
	w = httptest.NewRecorder()
	tm.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/tab/"+id+"/api/log", nil))
	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestTabClose_StartupTab(t *testing.T) {
	// Tab 0 (the -R startup tab) is never closeable — it's the anchor.
	// This is checked BEFORE the last-tab guard, so even with 2+ tabs
	// open, closing tab 0 is rejected.
	tm := NewTabManager(nil, nil)
	for i := 0; i < 2; i++ {
		r := testutil.NewMockRunner(t)
		r.Allow(jj.CurrentOpId()).SetOutput([]byte("op"))
		tm.AddTab(NewServer(r, ""), "/r")
	}
	w := httptest.NewRecorder()
	tm.Mux.ServeHTTP(w, httptest.NewRequest("DELETE", "/tabs/0", nil))
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), "startup tab")
	// Tab 0 still present.
	tm.mu.RLock()
	_, exists := tm.tabs["0"]
	tm.mu.RUnlock()
	assert.True(t, exists)
}

// The len==1 guard in handleClose is technically unreachable now: tab 0 is
// always present (AddTab'd at startup, never closeable), so len>=1 always,
// and DELETE /tabs/0 hits the id=="0" guard first. Kept for defense-in-depth
// — if a future bug lets tab 0 slip out of the map, the len==1 check is the
// last line. No test for unreachable code.

func TestTabClose_Unknown(t *testing.T) {
	tm, _ := newTestTab(t)
	w := httptest.NewRecorder()
	tm.Mux.ServeHTTP(w, httptest.NewRequest("DELETE", "/tabs/99", nil))
	assert.Equal(t, http.StatusNotFound, w.Code)
}

// idleFireWait bounds the wait for an idle timer that SHOULD fire. It only
// has to beat "never fires"; a tight bound (it was 100ms for a 10ms timer)
// fails whenever the test binary is starved for that long, which happened
// under go test ./... load.
const idleFireWait = 5 * time.Second

func TestTabManager_IdleShutdown_NoBrowserEverConnects(t *testing.T) {
	// Arm-at-start: timer should fire even if no browser ever connects.
	// Old code only armed in decSub() — a browser that never connected meant
	// the timer never ran.
	tm := NewTabManager(nil, nil)
	tm.SetIdleShutdown(10 * time.Millisecond)
	select {
	case <-tm.ShutdownCh:
	case <-time.After(idleFireWait):
		t.Fatal("no shutdown — timer should arm at SetIdleShutdown, not wait for first decSub")
	}
}

func TestTabManager_IdleShutdown_CrossTab(t *testing.T) {
	// The core fix: switching from tab 0 to tab 1 should NOT start the idle
	// timer. totalSubs goes 1→2 (tab 1 connects) → 1 (tab 0 disconnects).
	// Never hits 0 until the BROWSER closes (both tabs disconnect).
	tm := NewTabManager(nil, nil)

	// Two tabs, each with a Watcher (no fsnotify — just the subscribe hooks).
	var watchers []*Watcher
	for i := 0; i < 2; i++ {
		r := testutil.NewMockRunner(t)
		r.Allow(jj.CurrentOpId()).SetOutput([]byte("op"))
		s := NewServer(r, "")
		s.Watcher = newWatcher(s) // bare watcher, no fsnotify/goroutines
		watchers = append(watchers, tm.AddTab(s, "/r").srv.Watcher)
	}

	w0, w1 := watchers[0], watchers[1]

	// Browser opens, connects to tab 0 BEFORE SetIdleShutdown — avoids the
	// arm-at-start timer racing the server-setup loop above (10ms is tight
	// under -race). That path has its own test.
	_, unsub0 := w0.subscribe()
	tm.SetIdleShutdown(10 * time.Millisecond)
	assert.Equal(t, 1, tm.totalSubs)

	// User switches to tab 1: new ES connects, then old ES closes ({#key}
	// destroy-before-create runs old cleanup before new effect, but the
	// new App's $effect fires in the same flush — net order depends on
	// Svelte internals. Either order is safe: 1→2→1 or 1→0→1. Test both).
	_, unsub1 := w1.subscribe()
	unsub0()
	assert.Equal(t, 1, tm.totalSubs)
	assert.Nil(t, tm.idleTimer, "switching tabs must not start idle timer")

	// Browser closes → tab 1's ES disconnects → totalSubs hits 0 → timer fires.
	unsub1()
	assert.Equal(t, 0, tm.totalSubs)
	select {
	case <-tm.ShutdownCh:
	case <-time.After(idleFireWait):
		t.Fatal("ShutdownCh not closed after idle timeout")
	}
}

func TestTabManager_IdleShutdown_ReconnectCancels(t *testing.T) {
	tm := NewTabManager(nil, nil)
	r := testutil.NewMockRunner(t)
	r.Allow(jj.CurrentOpId()).SetOutput([]byte("op"))
	s := NewServer(r, "")
	s.Watcher = newWatcher(s)
	tm.AddTab(s, "/r")

	// Subscribe BEFORE SetIdleShutdown so arm-at-start doesn't race server
	// setup above. This test is about the reconnect-cancels path.
	_, unsub := s.Watcher.subscribe()
	tm.SetIdleShutdown(50 * time.Millisecond)
	unsub() // timer starts
	require.NotNil(t, tm.idleTimer)

	// Reconnect before timer fires → cancelled.
	_, unsub2 := s.Watcher.subscribe()
	assert.Nil(t, tm.idleTimer)

	select {
	case <-tm.ShutdownCh:
		t.Fatal("ShutdownCh closed despite reconnect")
	case <-time.After(100 * time.Millisecond):
	}
	unsub2()
}

func TestTabManager_IdleShutdown_CloseOrder(t *testing.T) {
	// The other order: old tab disconnects BEFORE new tab connects (possible
	// if {#key} cleanup runs before the new mount's effect). totalSubs dips
	// to 0 momentarily → timer starts → incSub cancels it.
	tm := NewTabManager(nil, nil)
	var ids []string
	for i := 0; i < 2; i++ {
		r := testutil.NewMockRunner(t)
		r.Allow(jj.CurrentOpId()).SetOutput([]byte("op"))
		s := NewServer(r, "")
		s.Watcher = newWatcher(s)
		ids = append(ids, tm.AddTab(s, "/r").ID)
	}

	_, unsub0 := tm.tabs[ids[0]].srv.Watcher.subscribe()
	tm.SetIdleShutdown(50 * time.Millisecond) // totalSubs==1, arm-at-start skipped
	unsub0()                                  // totalSubs: 1→0, timer starts
	require.NotNil(t, tm.idleTimer)

	_, unsub1 := tm.tabs[ids[1]].srv.Watcher.subscribe() // totalSubs: 0→1, timer cancelled
	assert.Nil(t, tm.idleTimer)

	select {
	case <-tm.ShutdownCh:
		t.Fatal("ShutdownCh closed — timer should have been cancelled")
	case <-time.After(100 * time.Millisecond):
	}
	unsub1()
}

func TestTabManager_ConfigAtTopLevel(t *testing.T) {
	// config.svelte.ts fetches /api/config without a tab prefix — must route.
	withConfigDir(t)
	tm, _ := newTestTab(t)
	w := httptest.NewRecorder()
	tm.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/config", nil))
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "{}", w.Body.String())

	// ConfigModal fetches /api/config/raw without a tab prefix — must route.
	w = httptest.NewRecorder()
	tm.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/config/raw", nil))
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Header().Get("Content-Type"), "text/plain")
}

// TestTabPersistence exercises the create → state.json → close cycle.
// persistTab() skips tab 0 (it's the CLI -R flag, implicit on every launch)
// and writes through AddOpenTab/RemoveOpenTab (state.go) — config.json is never touched.
func TestTabPersistence(t *testing.T) {
	withConfigDir(t)

	newTab := func(root string) *Server {
		r := testutil.NewMockRunner(t)
		r.Allow(jj.CurrentOpId()).SetOutput([]byte("op"))
		return NewServer(r, "")
	}
	resolve := func(p string) (string, error) { return p, nil }
	tm := NewTabManager(newTab, resolve)
	tm.Mode = "local" // empty → persistTab no-ops
	r := testutil.NewMockRunner(t)
	r.Allow(jj.CurrentOpId()).SetOutput([]byte("op"))
	tm.AddTab(NewServer(r, ""), "/startup-repo") // tab 0

	// Open two more tabs.
	for _, p := range []string{"/repo-a", "/repo-b"} {
		w := httptest.NewRecorder()
		tm.Mux.ServeHTTP(w, jsonPost("/tabs", []byte(`{"path":"`+p+`"}`)))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	}

	got := ReadPersistedTabs()
	require.Len(t, got, 2)
	assert.Equal(t, "/repo-a", got[0].Path)
	assert.Equal(t, "/repo-b", got[1].Path)
	assert.Equal(t, "local", got[0].Mode)
	// Tab 0 excluded — it's the -R flag, persisting it would fight with
	// a different -R on next launch.
	for _, pt := range got {
		assert.NotEqual(t, "/startup-repo", pt.Path)
	}

	// Close /repo-a → only /repo-b left in config.
	w := httptest.NewRecorder()
	tm.Mux.ServeHTTP(w, httptest.NewRequest("DELETE", "/tabs/"+tm.FindByPath("/repo-a").ID, nil))
	require.Equal(t, http.StatusOK, w.Code)

	got = ReadPersistedTabs()
	require.Len(t, got, 1)
	assert.Equal(t, "/repo-b", got[0].Path)
}

// A tab that can't be restored this time (unmounted drive, host down) is still there
// after other tabs are opened and closed.
func TestRestoreTabs_FailedTabSurvives(t *testing.T) {
	withConfigDir(t)
	newTab := func(string) *Server {
		r := testutil.NewMockRunner(t)
		r.Allow(jj.CurrentOpId()).SetOutput([]byte("op"))
		return NewServer(r, "")
	}
	mounted := false
	resolve := func(p string) (string, error) {
		if p == "/mnt/repo" && !mounted {
			return "", errors.New("not a jj repository")
		}
		return p, nil
	}
	launch := func() *TabManager {
		tm := NewTabManager(newTab, resolve)
		tm.Mode = "local"
		tm.AddTab(newTab(""), "/startup-repo")
		tm.RestoreTabs()
		return tm
	}
	paths := func(tm *TabManager) (out []string) {
		for _, r := range tm.TabRefs() {
			out = append(out, r.Path)
		}
		return out
	}
	do := func(tm *TabManager, req *http.Request) {
		w := httptest.NewRecorder()
		tm.Mux.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	}
	for _, p := range []string{"/mnt/repo", "/other", "/startup-repo"} {
		require.NoError(t, AddOpenTab(PersistedTab{Path: p, Mode: "local"}))
	}
	require.NoError(t, AddOpenTab(PersistedTab{Path: "/theirs", Mode: "ssh", Host: "h"}))

	tm := launch()
	assert.Equal(t, []string{"/startup-repo", "/other"}, paths(tm))
	do(tm, jsonPost("/tabs", []byte(`{"path":"/new"}`)))
	do(tm, httptest.NewRequest("DELETE", "/tabs/"+tm.FindByPath("/other").ID, nil))

	mounted = true
	assert.Equal(t, []string{"/startup-repo", "/mnt/repo", "/new"}, paths(launch()))
	assert.Zero(t, ReadPersistedTabs()[0].Failures)
}

func TestTabPersistence_ModeEmptySkips(t *testing.T) {
	// Tests leave Mode="" — persistTab should no-op. Otherwise every existing
	// tabs_test.go case would suddenly require a withConfigDir(t) call.
	configFile := withConfigDir(t)
	stateFile := filepath.Join(filepath.Dir(configFile), "state.json")

	newTab := func(root string) *Server {
		r := testutil.NewMockRunner(t)
		r.Allow(jj.CurrentOpId()).SetOutput([]byte("op"))
		return NewServer(r, "")
	}
	tm := NewTabManager(newTab, func(p string) (string, error) { return p, nil })
	// Mode deliberately left empty.
	r := testutil.NewMockRunner(t)
	r.Allow(jj.CurrentOpId()).SetOutput([]byte("op"))
	tm.AddTab(NewServer(r, ""), "/start")

	w := httptest.NewRecorder()
	tm.Mux.ServeHTTP(w, jsonPost("/tabs", []byte(`{"path":"/x"}`)))
	require.Equal(t, http.StatusOK, w.Code)

	// State file should not exist — persistTab() returned early.
	_, err := os.Stat(stateFile)
	assert.True(t, os.IsNotExist(err), "Mode=\"\" should skip state write, got file at %s", stateFile)
}

// TestTabPersistence_NeverTouchesConfig is the structural guarantee behind
// the config/state split: tab churn must not run any config.json write path.
// A user's commented config must be byte-identical before and after tab
// open/close.
func TestTabPersistence_NeverTouchesConfig(t *testing.T) {
	configFile := withConfigDir(t)
	original := `{
  // user's hand-written comment
  "theme": "dark",
}`
	seedConfig(t, configFile, original)

	newTab := func(root string) *Server {
		r := testutil.NewMockRunner(t)
		r.Allow(jj.CurrentOpId()).SetOutput([]byte("op"))
		return NewServer(r, "")
	}
	tm := NewTabManager(newTab, func(p string) (string, error) { return p, nil })
	tm.Mode = "local"
	r := testutil.NewMockRunner(t)
	r.Allow(jj.CurrentOpId()).SetOutput([]byte("op"))
	tm.AddTab(NewServer(r, ""), "/startup-repo")

	// Open then close a tab — both persistTab() call sites fire.
	w := httptest.NewRecorder()
	tm.Mux.ServeHTTP(w, jsonPost("/tabs", []byte(`{"path":"/repo-a"}`)))
	require.Equal(t, http.StatusOK, w.Code)
	w = httptest.NewRecorder()
	tm.Mux.ServeHTTP(w, httptest.NewRequest("DELETE", "/tabs/"+tm.FindByPath("/repo-a").ID, nil))
	require.Equal(t, http.StatusOK, w.Code)

	data, err := os.ReadFile(configFile)
	require.NoError(t, err)
	assert.Equal(t, original, string(data),
		"tab persistence must never rewrite config.json")
}

// A page that was open before a restart on the same address still holds the ids
// of the earlier run. Its next request must be refused, not served by whichever
// workspace the new run numbered the same: restoring /b and /c without /a used to
// give /c the id /b had, and a page showing /b then created a change in /c.
func TestTabIDs_NotReusedAcrossRuns(t *testing.T) {
	withConfigDir(t)
	// A runner that fails the test on any command: nothing may reach a workspace.
	newTab := func(string) *Server { return NewServer(testutil.NewMockRunner(t), "") }
	resolve := func(p string) (string, error) { return p, nil }
	launch := func() *TabManager {
		tm := NewTabManager(newTab, resolve)
		tm.Mode = "local"
		tm.AddTab(newTab(""), "/main")
		tm.RestoreTabs()
		return tm
	}
	serve := func(tm *TabManager, req *http.Request) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		tm.Mux.ServeHTTP(w, req)
		return w
	}

	run1 := launch()
	for _, p := range []string{"/a", "/b", "/c"} {
		require.Equal(t, http.StatusOK, serve(run1, jsonPost("/tabs", []byte(`{"path":"`+p+`"}`))).Code)
	}
	require.Equal(t, http.StatusOK, serve(run1, httptest.NewRequest("DELETE", "/tabs/"+run1.FindByPath("/a").ID, nil)).Code)
	old := run1.TabRefs()
	run1.Shutdown()

	time.Sleep(time.Millisecond) // a restart takes at least this long
	run2 := launch()
	refs := run2.TabRefs()
	require.Equal(t, []string{"/main", "/b", "/c"}, []string{refs[0].Path, refs[1].Path, refs[2].Path})
	assert.Equal(t, LaunchTabID, refs[0].ID)
	for _, ref := range old[1:] {
		w := serve(run2, jsonPost("/tab/"+ref.ID+"/api/new", []byte(`{"revisions":["@"]}`)))
		assert.Equal(t, http.StatusNotFound, w.Code, "run 1's id for %s", ref.Path)
	}
}

// The page keys a tab's workspace on host and path: two --remote sessions on
// different hosts can serve the same path on one address.
func TestTabList_CarriesHost(t *testing.T) {
	tm := NewTabManager(nil, nil)
	tm.Host = "u@h"
	r := testutil.NewMockRunner(t)
	allowTabEnrichment(r)
	tm.AddTab(NewServer(r, ""), "/r")
	w := httptest.NewRecorder()
	tm.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/tabs", nil))
	var tabs []Tab
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &tabs))
	require.Len(t, tabs, 1)
	assert.Equal(t, "u@h", tabs[0].Host)
}

// The launch tab is "0" in every run, so ids alone can't stop a page left open
// over a restart from reaching another workspace: relaunched from another
// workspace of the same repo (-R defaults to the current directory), tab 0 is that
// workspace. The page sends back the run token of the tab list it holds, and a
// request from an earlier run is refused before it reaches any tab.
func TestTabs_RefuseStaleRun(t *testing.T) {
	withConfigDir(t)
	// A runner that fails the test on any command: nothing may reach a workspace.
	newTab := func(string) *Server { return NewServer(testutil.NewMockRunner(t), "") }
	resolve := func(p string) (string, error) { return p, nil }
	launch := func(path string) *TabManager {
		tm := NewTabManager(newTab, resolve)
		tm.AddTab(newTab(""), path)
		return tm
	}
	serve := func(tm *TabManager, req *http.Request, run string) *httptest.ResponseRecorder {
		if run != "" {
			req.Header.Set(RunHeader, run)
		}
		w := httptest.NewRecorder()
		tm.Mux.ServeHTTP(w, req)
		return w
	}
	refused := func(t *testing.T, w *httptest.ResponseRecorder) {
		t.Helper()
		assert.Equal(t, http.StatusConflict, w.Code)
		assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		assert.JSONEq(t, `{"error":"lightjj restarted, so this didn't run: try again","code":"`+ErrCodeServerRestarted+`"}`, w.Body.String())
	}

	run1 := launch("/ws-a")
	list := serve(run1, httptest.NewRequest("GET", "/tabs", nil), "")
	require.Equal(t, http.StatusOK, list.Code)
	// Never stored: on Back, Chrome served a stored list of the run before, whose
	// token and tab ids the page then took for this run's.
	assert.Equal(t, "no-store", list.Header().Get("Cache-Control"))
	token := list.Header().Get(RunHeader)
	require.Equal(t, run1.Run(), token)
	run1.Shutdown()

	run2 := launch("/ws-b")
	require.NotEqual(t, token, run2.Run())
	refused(t, serve(run2, jsonPost("/tab/0/api/new", []byte(`{"revisions":["@"]}`)), token))
	refused(t, serve(run2, httptest.NewRequest("GET", "/tab/0/api/log", nil), token))
	refused(t, serve(run2, jsonPost("/tabs", []byte(`{"path":"/ws-c"}`)), token))
	refused(t, serve(run2, httptest.NewRequest("DELETE", "/tabs/0", nil), token))
	assert.Nil(t, run2.FindByPath("/ws-c"))

	// The tab list is how the page catches up: served whatever token it carries,
	// with this run's.
	list = serve(run2, httptest.NewRequest("GET", "/tabs", nil), token)
	require.Equal(t, http.StatusOK, list.Code)
	assert.Equal(t, run2.Run(), list.Header().Get(RunHeader))

	// This run's token, or none (the agent CLI, curl), reaches the tabs as before.
	for _, run := range []string{run2.Run(), ""} {
		assert.Equal(t, http.StatusNotFound, serve(run2, httptest.NewRequest("GET", "/tab/99/api/log", nil), run).Code)
		assert.Equal(t, http.StatusBadRequest, serve(run2, httptest.NewRequest("DELETE", "/tabs/0", nil), run).Code)
	}
}

// drainTab is newTestTab with routes of its own on the tab: POST /api/held,
// which runs until release is closed, POST /api/quick, which answers at once,
// and GET /api/read. ran counts the POSTs that reached their handler.
func drainTab(t *testing.T) (tm *TabManager, started <-chan struct{}, release chan struct{}, ran *atomic.Int32) {
	t.Helper()
	tm, _ = newTestTab(t)
	srv := tm.tabs[LaunchTabID].srv
	st := make(chan struct{}, 8)
	release = make(chan struct{})
	ran = new(atomic.Int32)
	srv.Mux.HandleFunc("POST /api/held", func(w http.ResponseWriter, r *http.Request) {
		ran.Add(1)
		st <- struct{}{}
		<-release
		w.WriteHeader(http.StatusOK)
	})
	srv.Mux.HandleFunc("POST /api/quick", func(w http.ResponseWriter, r *http.Request) {
		ran.Add(1)
		w.WriteHeader(http.StatusOK)
	})
	srv.Mux.HandleFunc("GET /api/read", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	return tm, st, release, ran
}

// Shutdown waits for a write in flight (a git push, a rebase, a file save) and
// refuses new ones meanwhile, coded, without running them; reads are served.
func TestTabManager_DrainWaitsForWrites(t *testing.T) {
	tm, started, release, ran := drainTab(t)
	held := make(chan *httptest.ResponseRecorder)
	go func() {
		w := httptest.NewRecorder()
		tm.Mux.ServeHTTP(w, jsonPost("/tab/0/api/held", []byte(`{}`)))
		held <- w
	}()
	<-started

	drained := make(chan []string)
	go func() { drained <- tm.Drain(time.Minute) }()
	// Drain has begun once a new write is refused.
	require.Eventually(t, func() bool {
		w := httptest.NewRecorder()
		tm.Mux.ServeHTTP(w, jsonPost("/tab/0/api/quick", []byte(`{}`)))
		return w.Code == http.StatusServiceUnavailable
	}, idleFireWait, time.Millisecond)
	before := ran.Load()
	w := httptest.NewRecorder()
	tm.Mux.ServeHTTP(w, jsonPost("/tab/0/api/held", []byte(`{}`)))
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.JSONEq(t, `{"error":"lightjj is shutting down, so this didn't run","code":"`+ErrCodeShuttingDown+`"}`, w.Body.String())
	assert.Equal(t, before, ran.Load(), "a refused write never reaches its handler")
	r := httptest.NewRecorder()
	tm.Mux.ServeHTTP(r, httptest.NewRequest("GET", "/tab/0/api/read", nil))
	assert.Equal(t, http.StatusOK, r.Code, "reads are still served")

	select {
	case <-drained:
		t.Fatal("Drain returned while a write was running")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	assert.Equal(t, http.StatusOK, (<-held).Code, "the running write ran to its end and answered")
	select {
	case left := <-drained:
		assert.Empty(t, left)
	case <-time.After(idleFireWait):
		t.Fatal("Drain didn't return once the write ended")
	}
}

// Nothing running: Drain returns at once, and refuses writes from then on.
func TestTabManager_DrainIdle(t *testing.T) {
	tm, _, _, ran := drainTab(t)
	assert.Empty(t, tm.Drain(time.Minute))
	w := httptest.NewRecorder()
	tm.Mux.ServeHTTP(w, jsonPost("/tab/0/api/held", []byte(`{}`)))
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Zero(t, ran.Load())
}

// The wait is bounded: Drain gives up and names what still runs.
func TestTabManager_DrainBounded(t *testing.T) {
	tm, started, release, _ := drainTab(t)
	defer close(release)
	go tm.Mux.ServeHTTP(httptest.NewRecorder(), jsonPost("/tab/0/api/held", []byte(`{}`)))
	<-started
	assert.Equal(t, []string{"POST /tab/0/api/held"}, tm.Drain(20*time.Millisecond))
}
