package api

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Tab is a slot in the UI. Only kind=="repo" exists today; the Kind field is
// reserved for future non-repo kinds (doc viewer, diff-compare) but the
// plumbing is NOT done — addLocked takes a *Server, so a new kind needs its
// own add variant. What IS generic: the handler field (any http.Handler) and
// the srv!=nil guards in Shutdown/handleClose.
// handler is the StripPrefix'd Mux, built once so dispatch doesn't allocate
// per-request (StripPrefix shallow-copies *http.Request, ~464B — building it
// fresh every time would double that).
type Tab struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	Name string `json:"name"` // tab label (repo dir basename)
	Path string `json:"path"` // display/tooltip; canonical workspace root for repos
	// RepoRoot is the tab-grouping key: primary and secondary workspaces of the
	// same repo share it (see Server.repoRoot). Set once in addLocked; empty
	// when unresolvable (SSH mode, tests) → tab renders solo. Stable for the
	// tab's lifetime.
	RepoRoot string `json:"repoRoot,omitempty"`
	// WsName and Stale are enriched at list time (handleList) from in-memory
	// Server state — WsName via wsNameCached (resolved off-path by
	// resolveWsNameAsync at addLocked), Stale via Watcher.Stale(). omitempty
	// keeps the wire compact for solo/fresh tabs.
	WsName string `json:"wsName,omitempty"`
	Stale  bool   `json:"stale,omitempty"`
	// Host is the manager's Host (the --remote user@host; empty locally), so a
	// page can tell the same path on two hosts apart across a restart.
	Host string `json:"host,omitempty"`

	srv     *Server
	handler http.Handler
}

// LaunchTabID is the id of the first tab added, the repo lightjj was started
// on (-R): /tab/0/ in every run. It can't be closed.
const LaunchTabID = "0"

// RunHeader carries the run token: a random value fixed for one server run. GET
// /tabs answers with it, and a page sends back the token of the run whose tab list
// it holds. Ids alone can't tell a page left open over a restart that its tab is
// gone: the launch tab is "0" in every run, and a relaunch from another workspace of
// the same repo (-R defaults to the current directory) puts that workspace there.
// A request carrying another run's token is refused (refuseStaleRun); one carrying
// none (the agent CLI, curl, a page that hasn't loaded the list yet) is served.
const RunHeader = "X-Lightjj-Run"

// ErrCodeServerRestarted is the code of the refusal: the page fetches the tab list
// and follows its workspace, as for an id that 404s.
const ErrCodeServerRestarted = "server_restarted"

// ErrCodeTabNotOpen answers a request for a tab id this run has no tab for (404):
// closed, from another window or by an agent, or an id from an earlier run sent
// without its token. Nothing ran; the page says so instead of "Not Found" for an
// action that outlived its tab.
const ErrCodeTabNotOpen = "tab_not_open"

// ErrCodeShuttingDown refuses a write that arrives while lightjj waits for the
// running ones before it exits (Drain): it didn't run.
const ErrCodeShuttingDown = "shutting_down"

// TabFactory constructs a Server for a new repo tab. Path is the resolved
// workspace root (output of TabResolve); the factory need not re-resolve.
type TabFactory func(path string) *Server

// TabResolve validates a user-supplied repo path and returns the canonical
// workspace root (for dedup). Local mode: ~ expansion + filepath.IsAbs +
// jj workspace root. SSH mode: one round trip to the remote. Nil when tab
// creation is disabled.
type TabResolve func(path string) (string, error)

// TabRef is the minimal identity of an open tab exposed to out-of-package
// listeners (cmd/lightjj's agent-discovery session file): the route id (the N
// in /tab/{N}/) and the canonical workspace root it is mounted for.
type TabRef struct {
	ID   string
	Path string
}

// TabManager owns the top-level mux. Each repo tab is a full Server mounted
// at /tab/{id}/ via StripPrefix — Server struct stays untouched, zero handler
// changes. Host-scoped routes (config, static files) live on this mux directly.
// Serve Handler(), not Mux: it runs a request that arrives twice only once.
type TabManager struct {
	Mux  *http.ServeMux
	once onceGate

	mu   sync.RWMutex
	tabs map[string]*Tab
	// next is the id of the next tab after the launch tab, which is always "0".
	// It starts at the start time in microseconds, so no tab id is ever handed out
	// twice across runs: a page still holding an id from an earlier run on this
	// address gets 404 rather than whatever workspace has that number now. That
	// holds while the clock doesn't step back, since a run spends far more than a
	// microsecond on each tab it opens.
	next int64
	// aliasRuns are the alias runs of all tabs, closed ones included (alias_run.go).
	aliasRuns *aliasRuns
	// run is this run's token (RunHeader). Random, not the start time: two runs
	// must never share it, whatever the clock does.
	run string

	newTab  TabFactory
	resolve TabResolve

	// Mode+Host tag tabs persisted to state.json (state.go). All tabs in one
	// session share one mode+host so these live on the manager, not per-Tab.
	// Set by main.go; Mode="" means tabs won't round-trip (tests, or future
	// modes that don't want persistence). Host is the full user@host spec for
	// ssh mode, empty for local — two `lightjj --remote` sessions on different
	// hosts share one state.json, so the restore loop must filter by host.
	Mode string
	Host string

	// OnTabsChange, if non-nil, is called after a tab is opened or closed via
	// the HTTP handlers (outside m.mu, after the response body is written but before the handler returns — same
	// placement as persistTab). It carries no snapshot on purpose: two
	// concurrent creates would otherwise race to deliver stale snapshots in
	// either order; listeners call TabRefs() under their own lock instead.
	// Startup AddTab calls do NOT fire it — main.go takes its initial snapshot
	// after the restore loop. Set before serving (plain field, like Mode).
	// Used by cmd/lightjj to keep the agent-discovery session file's tab list
	// current; internal/api stays ignorant of session files.
	OnTabsChange func()

	// Cross-tab idle-shutdown. Counts SSE subscribers across ALL tabs — a
	// per-Watcher count would fire when the user switches tabs (old tab's
	// EventSource closes) even though the browser is still connected. Timer
	// starts only when totalSubs DROPS to 0 (decSub), not at startup, so a
	// slow-to-connect browser doesn't race the process to exit. ShutdownCh
	// close is sync.Once-guarded: timer.Stop() returning false means fire
	// already dequeued → a late incSub can't prevent it, but a second timer
	// firing after that is structurally impossible (process is exiting).
	ShutdownCh   chan struct{}
	idleMu       sync.Mutex
	idleShutdown time.Duration
	idleTimer    *time.Timer
	totalSubs    int
	shutdownOnce sync.Once

	// Writes in flight: every request but a GET or HEAD that handleDispatch
	// serves (a mutation, a push or fetch, a file save), each until its handler
	// returns. Drain waits for them before the process exits; from then on a new
	// one is refused (ErrCodeShuttingDown).
	writesMu sync.Mutex
	writes   map[*http.Request]struct{}
	draining bool
	drained  chan struct{} // made by refuseWrites; closed once writes empties

	// tabsRev numbers the state of GET /tabs. It rides on every tab's SSE `state`
	// event, so a client learns about tabs it has no stream for. Seeded with the start
	// time: a restarted server's revisions differ from the old one's.
	tabsRev atomic.Int64
}

// bumpTabs tells every connected client that GET /tabs may have changed. Nil-safe
// (watcher without a manager). Must not be called under m.mu.
func (m *TabManager) bumpTabs() {
	if m == nil {
		return
	}
	m.tabsRev.Add(1)
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, t := range m.tabs {
		if t.srv != nil && t.srv.Watcher != nil {
			t.srv.Watcher.notify()
		}
	}
}

func (m *TabManager) tabsRevision() int64 {
	if m == nil {
		return 0
	}
	return m.tabsRev.Load()
}

// hasClients reports whether any browser is connected, whichever tab it shows.
func (m *TabManager) hasClients() bool {
	if m == nil {
		return false
	}
	m.idleMu.Lock()
	defer m.idleMu.Unlock()
	return m.totalSubs > 0
}

// tabRecovered clears the stale flag of the open tab viewing the workspace at path,
// which another tab just brought up to date.
func (m *TabManager) tabRecovered(path string) {
	if t := m.FindByPath(path); t != nil && t.srv != nil {
		t.srv.clearStale()
	}
}

func NewTabManager(newTab TabFactory, resolve TabResolve) *TabManager {
	m := &TabManager{
		Mux:        http.NewServeMux(),
		once:       newOnceGate(),
		tabs:       make(map[string]*Tab),
		aliasRuns:  newAliasRuns(),
		writes:     make(map[*http.Request]struct{}),
		newTab:     newTab,
		resolve:    resolve,
		ShutdownCh: make(chan struct{}),
		next:       time.Now().UnixMicro(),
		run:        newRunToken(),
	}
	m.tabsRev.Store(time.Now().UnixMilli())
	m.Mux.HandleFunc("GET /tabs", m.handleList)
	m.Mux.HandleFunc("POST /tabs", m.handleCreate)
	m.Mux.HandleFunc("DELETE /tabs/{id}", m.handleClose)
	m.Mux.HandleFunc("/tab/{id}/", m.handleDispatch)
	// Config is host-scoped — config.svelte.ts uses raw fetch('/api/config')
	// without a tab prefix. Also registered on each Server.Mux (harmlessly
	// redundant; same backing file).
	m.Mux.HandleFunc("GET /api/config", handleConfigGet)
	m.Mux.HandleFunc("POST /api/config", handleConfigSet)
	m.Mux.HandleFunc("PATCH /api/config", handleConfigSet) // see routes()
	m.Mux.HandleFunc("GET /api/config/raw", handleConfigGetRaw)
	m.Mux.HandleFunc("POST /api/config/raw", handleConfigSetRaw)
	// Machine state (state.json) is host-scoped like config. Also registered
	// on each Server.Mux so the frontend's tab-scoped api client reaches it.
	m.Mux.HandleFunc("GET /api/state/recent-actions", handleStateRecentActionsGet)
	m.Mux.HandleFunc("POST /api/state/recent-actions", handleStateRecentActionsSet)
	return m
}

// Handler is every route, tab's or host's, behind the gate that runs a request
// once however often the browser sends it (once.go).
func (m *TabManager) Handler() http.Handler { return m.once.wrap(m.Mux) }

func newRunToken() string {
	var b [8]byte
	rand.Read(b[:]) // never fails (crypto/rand panics rather than return an error)
	return hex.EncodeToString(b[:])
}

// Run returns this run's token (RunHeader).
func (m *TabManager) Run() string { return m.run }

// refuseStaleRun answers 409 server_restarted, and reports true, when the request
// carries another run's token. The page that sent it holds tab ids from before a
// restart, and in this run its tab id may name another workspace (tab 0 always
// exists), so nothing it sends may run. Every route that takes a tab id from the
// page checks it; GET /tabs doesn't, since that is how the page catches up.
func (m *TabManager) refuseStaleRun(w http.ResponseWriter, r *http.Request) bool {
	got := r.Header.Get(RunHeader)
	if got == "" || got == m.run {
		return false
	}
	writeJSONErrorCode(w, http.StatusConflict, ErrCodeServerRestarted,
		"lightjj restarted, so this didn't run: try again")
	return true
}

// AddTab mounts a pre-constructed Server. Used by main.go for the startup
// tab (constructed from CLI flags before the factory exists). Dynamic tab
// creation goes through handleCreate instead.
func (m *TabManager) AddTab(srv *Server, path string) *Tab {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.addLocked(srv, path)
}

func (m *TabManager) addLocked(srv *Server, path string) *Tab {
	id := LaunchTabID
	if _, ok := m.tabs[LaunchTabID]; ok {
		id = strconv.FormatInt(m.next, 10)
		m.next++
	}
	t := &Tab{
		ID:       id,
		Kind:     "repo",
		Name:     filepath.Base(path),
		Path:     path,
		RepoRoot: srv.repoRoot(),
		Host:     m.Host,
		srv:      srv,
		handler:  http.StripPrefix("/tab/"+id, srv.Mux),
	}
	m.tabs[id] = t
	// Every mounted Server can see all open tab roots — feeds the workspace-
	// forget cross-tab guard. Assignment only (no call) under m.mu; the
	// method takes RLock at request time.
	srv.OpenTabRoots = m.OpenTabRoots
	srv.TabRecovered = m.tabRecovered
	srv.onWsName = m.bumpTabs
	srv.aliasRuns = m.aliasRuns
	// Kick off workspace-name resolution in the background so handleList stays
	// in-memory (a hung tab runner would otherwise wedge the whole list).
	srv.resolveWsNameAsync()
	// Wire this tab's SSE subscriber count into the cross-tab total. Nil-safe:
	// --no-watch or NewWatcher failure means no SSE → this tab contributes
	// nothing to idle detection (can't detect "browser closed" without SSE).
	// (Snapshot-pause sharing across same-path tabs needs no wiring here:
	// watchers resolve their shared counter at construction via
	// pauseCounterFor — see watcher.go.)
	if srv.Watcher != nil {
		srv.Watcher.onSub = m.incSub
		srv.Watcher.onUnsub = m.decSub
		srv.Watcher.tabs.Store(m)
	}
	return t
}

// armIdleTimerLocked starts the shutdown countdown. Caller holds idleMu.
// Shared by SetIdleShutdown (arm-at-start) and decSub (arm-on-last-disconnect);
// any future change to the shutdown sequence would otherwise need 2 edits.
func (m *TabManager) armIdleTimerLocked() {
	d := m.idleShutdown
	m.idleTimer = time.AfterFunc(d, func() {
		m.shutdownOnce.Do(func() {
			log.Printf("no browser connected for %v, shutting down", d)
			close(m.ShutdownCh)
		})
	})
}

// SetIdleShutdown arms the idle timer. When the total SSE subscriber count
// across all tabs drops to 0, a timer starts; if no browser reconnects before
// it fires, ShutdownCh closes. Call before any tab can receive subscribers.
// Arms immediately (totalSubs starts at 0) — otherwise the timer only ever
// arms in decSub(), and a browser that never connects means no shutdown.
func (m *TabManager) SetIdleShutdown(d time.Duration) {
	m.idleMu.Lock()
	defer m.idleMu.Unlock()
	m.idleShutdown = d
	if m.totalSubs == 0 {
		m.armIdleTimerLocked()
	}
}

func (m *TabManager) incSub() {
	m.idleMu.Lock()
	defer m.idleMu.Unlock()
	m.totalSubs++
	if m.idleTimer != nil {
		m.idleTimer.Stop()
		m.idleTimer = nil
	}
}

func (m *TabManager) decSub() {
	m.idleMu.Lock()
	defer m.idleMu.Unlock()
	m.totalSubs--
	if m.totalSubs == 0 && m.idleShutdown > 0 {
		m.armIdleTimerLocked()
	}
}

// Shutdown closes watchers and kills child processes across all tabs.
func (m *TabManager) Shutdown() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range m.tabs {
		if t.srv != nil {
			t.srv.Shutdown()
		}
	}
}

func (m *TabManager) handleDispatch(w http.ResponseWriter, r *http.Request) {
	if m.refuseStaleRun(w, r) {
		return
	}
	id := r.PathValue("id")
	m.mu.RLock()
	t := m.tabs[id]
	m.mu.RUnlock()
	if t == nil || t.handler == nil {
		writeJSONErrorCode(w, http.StatusNotFound, ErrCodeTabNotOpen, "this tab is no longer open, so this didn't run")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		done, ok := m.beginWrite(r)
		if !ok {
			writeShuttingDown(w)
			return
		}
		defer done()
	}
	t.handler.ServeHTTP(w, r)
}

func writeShuttingDown(w http.ResponseWriter) {
	writeJSONErrorCode(w, http.StatusServiceUnavailable, ErrCodeShuttingDown,
		"lightjj is shutting down, so this didn't run")
}

// beginWrite counts r as a write in flight until done is called. It refuses
// (ok false, nothing counted) after refuseWrites.
func (m *TabManager) beginWrite(r *http.Request) (done func(), ok bool) {
	m.writesMu.Lock()
	defer m.writesMu.Unlock()
	if m.draining {
		return nil, false
	}
	m.writes[r] = struct{}{}
	return func() {
		m.writesMu.Lock()
		defer m.writesMu.Unlock()
		delete(m.writes, r)
		if m.draining && len(m.writes) == 0 {
			close(m.drained)
		}
	}, true
}

// runningWritesLocked names the writes in flight ("POST /api/git/push"),
// sorted. Caller holds writesMu.
func (m *TabManager) runningWritesLocked() []string {
	out := make([]string, 0, len(m.writes))
	for r := range m.writes {
		out = append(out, r.Method+" "+r.URL.Path)
	}
	slices.Sort(out)
	return out
}

// refuseWrites refuses new writes from now on. It returns the running ones, and
// a channel that is closed when those have ended.
func (m *TabManager) refuseWrites() (running []string, drained <-chan struct{}) {
	m.writesMu.Lock()
	defer m.writesMu.Unlock()
	if !m.draining {
		m.draining = true
		m.drained = make(chan struct{})
	}
	return m.runningWritesLocked(), m.drained
}

// Drain refuses new writes and waits, up to wait, for the running ones to end,
// so that shutting down cuts off no jj command and drops no answer: a push or
// fetch, a rebase, a file save. Exiting under them left jj running on,
// orphaned, its answer lost to the page; a file saved over SSH, which the
// remote truncates before it reads the content, kept only the part ssh had
// sent. Reads aren't waited for. Returns the writes still running when the
// wait ran out, none when all ended; the aliases among them are ended then
// (StopAliases). Called once, by main's shutdown.
func (m *TabManager) Drain(wait time.Duration) []string {
	running, drained := m.refuseWrites()
	if len(running) == 0 {
		return nil
	}
	log.Printf("shutting down: waiting up to %v for %s to finish (%s); signal again to exit now",
		wait, countOf(len(running), "running request"), strings.Join(running, ", "))
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-drained:
		log.Printf("shutting down: %s finished", countOf(len(running), "request"))
		return nil
	case <-t.C:
		m.writesMu.Lock()
		left := m.runningWritesLocked()
		m.writesMu.Unlock()
		log.Printf("shutting down: %s still running after %v, exiting without waiting further (%s)",
			countOf(len(left), "request"), wait, strings.Join(left, ", "))
		m.StopAliases()
		return left
	}
}

// countOf is "1 request", "2 requests".
func countOf(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return strconv.Itoa(n) + " " + noun + "s"
}

// sortedTabs returns all tabs in numeric ID order (= open order — IDs are
// monotonic via m.next++, after the launch tab's 0). Map iteration is random.
// Called under m.mu RLock.
func (m *TabManager) sortedTabs() []*Tab {
	out := make([]*Tab, 0, len(m.tabs))
	for _, t := range m.tabs {
		out = append(out, t)
	}
	// Errors ignored: IDs are FormatInt output, round-trip is exact.
	slices.SortFunc(out, func(a, b *Tab) int {
		ai, _ := strconv.ParseInt(a.ID, 10, 64)
		bi, _ := strconv.ParseInt(b.ID, 10, 64)
		return cmp.Compare(ai, bi)
	})
	return out
}

func (m *TabManager) handleList(w http.ResponseWriter, r *http.Request) {
	m.mu.RLock()
	src := m.sortedTabs()
	m.mu.RUnlock()
	// Enrichment is in-memory: wsName was resolved off-path (resolveWsNameAsync
	// in addLocked) and Stale is an atomic read — no subprocess on the request
	// path, so a hung/slow tab runner can't block the list. Encode value copies
	// so concurrent handleList calls don't race writing t.Stale on the shared
	// *Tab.
	out := make([]Tab, len(src))
	for i, t := range src {
		v := Tab{
			ID: t.ID, Kind: t.Kind, Name: t.Name, Path: t.Path,
			RepoRoot: t.RepoRoot, Host: t.Host,
		}
		if t.srv != nil {
			v.WsName = t.srv.wsNameCached()
			if t.srv.Watcher != nil {
				v.Stale = t.srv.Watcher.Stale()
			}
		}
		out[i] = v
	}
	w.Header().Set(RunHeader, m.run)
	// Never from a cache: a browser going Back reuses a stored response without
	// asking, and a list stored by an earlier run would hand the page that run's
	// token and tab ids. The page would then say it now shows a workspace this
	// run doesn't have, and every request it sends would be refused.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}

type createTabRequest struct {
	Path string `json:"path"`
}

func (m *TabManager) handleCreate(w http.ResponseWriter, r *http.Request) {
	// The answer is an id of this run; a page on an earlier run's list would mount
	// it beside ids that no longer mean what it thinks.
	if m.refuseStaleRun(w, r) {
		return
	}
	if m.newTab == nil || m.resolve == nil {
		writeJSONError(w, http.StatusNotImplemented,
			"tab opening unavailable in this mode; use port-forward (see README) or a second 'lightjj --remote host:/other/path' instance")
		return
	}
	var req createTabRequest
	if err := decodeBody(w, r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	path := req.Path
	if path == "" {
		writeJSONError(w, http.StatusBadRequest, "path is required")
		return
	}
	// No legitimate path holds a newline, and no command can take a NUL:
	// refuse both with a clear 400 before any mode-specific resolve.
	if strings.ContainsAny(path, "\n\x00") {
		writeJSONError(w, http.StatusBadRequest, "path contains invalid characters")
		return
	}
	// Resolve to the canonical workspace root — validation + dedup key in
	// one call. Mode-specific (local ~ expansion vs SSH round trip) lives
	// in the injected closure.
	root, err := m.resolve(path)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}

	if existing := m.FindByPath(root); existing != nil {
		m.writeTab(w, existing)
		return
	}
	// Construct OUTSIDE the lock — the factory opens a watcher (fsnotify or
	// an SSH goroutine). Cheap (~1ms) but lock-free means future factory
	// additions can't stall dispatch. Double-check dedup under the lock;
	// if a concurrent create won, shut down the orphan (its watcher
	// goroutine hasn't done anything yet).
	srv := m.newTab(root)
	m.mu.Lock()
	if existing := m.findByPathLocked(root); existing != nil {
		m.mu.Unlock()
		srv.Shutdown()
		m.writeTab(w, existing)
		return
	}
	t := m.addLocked(srv, root)
	m.mu.Unlock()
	m.writeTab(w, t)
	m.tabsChanged(t, AddOpenTab)
}

// tabsChanged runs the post-open/close side effects: persist to state.json,
// then notify the out-of-package listener (session file). Both call sites
// invoke it AFTER writing their HTTP response and outside m.mu.
func (m *TabManager) tabsChanged(t *Tab, persist func(PersistedTab) error) {
	m.bumpTabs()
	m.persistTab(t, persist)
	if m.OnTabsChange != nil {
		m.OnTabsChange()
	}
}

// TabRefs returns the id + canonical path of every open tab (startup tab 0
// included) in id order. Snapshot under RLock; safe from any goroutine.
func (m *TabManager) TabRefs() []TabRef {
	m.mu.RLock()
	defer m.mu.RUnlock()
	tabs := m.sortedTabs()
	out := make([]TabRef, len(tabs))
	for i, t := range tabs {
		out[i] = TabRef{ID: t.ID, Path: t.Path}
	}
	return out
}

// persistTab records one tab change in state.json (the
// machine-state store — see state.go; NOT config.json, so tab churn never
// touches the user's commented config). Tab 0 (the -R flag tab) is excluded:
// it's implicit from CLI flags, persisting it would conflict when the user
// launches with a different -R path. Best-effort: logs on failure, never
// blocks the HTTP response (callers invoke this AFTER writing their
// response). Mode=="" (tests) → skip entirely.
func (m *TabManager) persistTab(t *Tab, write func(PersistedTab) error) {
	if m.Mode == "" || t.ID == LaunchTabID {
		return
	}
	if err := write(PersistedTab{Path: t.Path, Mode: m.Mode, Host: m.Host}); err != nil {
		log.Printf("failed to persist tabs: %v", err)
	}
}

// RestoreTabs reopens the tabs persisted by earlier sessions with this Mode+Host,
// skipping ones already open. Best-effort: a tab that doesn't resolve is logged,
// skipped, and kept for the next launch. Runs before serving.
func (m *TabManager) RestoreTabs() {
	resolved := map[PersistedTab]string{}
	for _, pt := range ReadPersistedTabs() {
		if pt.Mode != m.Mode || pt.Host != m.Host {
			continue
		}
		root, err := m.resolve(pt.Path)
		if err != nil {
			log.Printf("skipping persisted tab %s: %v", pt.Path, err)
			resolved[pt] = ""
			continue
		}
		resolved[pt] = root
		if m.FindByPath(root) != nil {
			continue // already open (is the -R startup tab)
		}
		m.AddTab(m.newTab(root), root)
	}
	if err := RecordRestore(resolved); err != nil {
		log.Printf("failed to persist tabs: %v", err)
	}
}

// OpenTabRoots returns the canonical repo root of every open tab (startup -R
// tab included). Injected into each tab's Server (addLocked) so the workspace-
// forget handler can refuse to orphan a tab that is viewing the workspace
// being forgotten.
func (m *TabManager) OpenTabRoots() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	roots := make([]string, 0, len(m.tabs))
	for _, t := range m.tabs {
		roots = append(roots, t.Path)
	}
	return roots
}

// FindByPath checks for an existing tab with the given canonical path.
// Exported for main.go's startup-restore loop (dedup against the -R tab).
func (m *TabManager) FindByPath(root string) *Tab {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.findByPathLocked(root)
}

func (m *TabManager) findByPathLocked(root string) *Tab {
	for _, t := range m.tabs {
		if t.Path == root {
			return t
		}
	}
	return nil
}

func (m *TabManager) writeTab(w http.ResponseWriter, t *Tab) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(t)
}

func (m *TabManager) handleClose(w http.ResponseWriter, r *http.Request) {
	if m.refuseStaleRun(w, r) {
		return
	}
	id := r.PathValue("id")
	// Tab 0 is the -R startup tab — always present, never closeable.
	// persistTab() excludes it from state; closing it would break the
	// "startup anchor" invariant and leave restored tabs with no primary.
	if id == LaunchTabID {
		writeJSONError(w, http.StatusBadRequest, "cannot close the startup tab")
		return
	}
	m.mu.Lock()
	t := m.tabs[id]
	if t == nil {
		m.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	if len(m.tabs) == 1 {
		m.mu.Unlock()
		writeJSONError(w, http.StatusBadRequest, "cannot close the last tab")
		return
	}
	if t.srv != nil {
		t.srv.Shutdown()
	}
	delete(m.tabs, id)
	m.mu.Unlock()
	w.WriteHeader(http.StatusOK)
	// Persist after response written — state I/O shouldn't delay the UI,
	// and holding m.mu across RemoveOpenTab would nest it with stateMu
	// (harmless today but a lock-ordering smell).
	m.tabsChanged(t, RemoveOpenTab)
}
