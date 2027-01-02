// Package api provides HTTP handlers that bridge the Svelte frontend to jj commands.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chronologos/lightjj/internal/jj"
	"github.com/chronologos/lightjj/internal/runner"
)

// Server holds the HTTP handler and its dependencies.
type Server struct {
	Runner        runner.CommandRunner
	Mux           *http.ServeMux
	RepoDir       string // absolute path to repo root (empty for SSH mode)
	DefaultRemote string // preferred remote name for bookmark/remote sorting; main.go can override
	// ConfiguredLogRevset is the user's revsets.log config — what `jj log`
	// uses when no -r is passed. Shown as the filter-bar placeholder so
	// "empty filter = what?" is visible. Empty if unset (jj uses its
	// built-in default). main.go reads via ConfigGet at tab-open.
	ConfiguredLogRevset string
	Hostname            string // display hostname for tab title (local os.Hostname or SSH host); main.go sets
	RepoPath            string // display repo path for tab title (RepoDir or SSH remote path); main.go sets
	SSHHost             string // full user@host spec for --remote mode (empty in local mode); feeds {host} placeholder
	SelfBinary          string // os.Executable() — for --apply-hunks re-entry; empty in tests/SSH mode
	cachedOp            string // last known op-id, refreshed after mutations
	cachedMu            sync.RWMutex

	// repoStore is the resolved .jj/repo directory (follows the secondary-
	// workspace pointer file). sync.Once is fine here — os.Stat/ReadFile on a
	// local path doesn't transiently fail the way SSH does.
	repoStore     string
	repoStoreOnce sync.Once

	// wsName is this Server's own jj workspace name ("default", "feature-x").
	// Resolved asynchronously (resolveWsNameAsync) so GET /tabs stays in-memory
	// — a hung/slow tab runner must not block the whole tab list. First GET may
	// see ""; subsequent fetches carry the resolved name.
	wsName   string
	wsNameMu sync.Mutex

	// savedOps are the operations this tab's own file saves recorded
	// (handleFileWrite), newest last: snapshots that undo may undo (undo.go).
	savedOps   []string
	savedOpsMu sync.Mutex

	// describeMu makes a describe wait for the one before it. The page stops
	// waiting for an answer after a minute, and the user may then save again while
	// the first still runs: two jj processes rewriting the same commit at once
	// leave it divergent. (One save that arrives twice is onceGate's, once.go.)
	describeMu sync.Mutex
	// fileWriteMu does the same for file saves: one that stalls (SSH) would
	// otherwise land after a newer one, whose check it had passed before.
	fileWriteMu sync.Mutex

	// aliasRuns are the alias runs in progress, by id (*aliasRun; alias_run.go).
	// Mounted Servers share the TabManager's.
	aliasRuns *aliasRuns

	// Watcher provides SSE auto-refresh. Nil only on --no-watch or constructor
	// failure. Set by main.go after NewServer; routes() tolerates nil.
	Watcher *Watcher

	// OpenTabRoots reports the canonical repo root of every open tab. Injected
	// by TabManager.addLocked on every Server it mounts (startup -R tab and
	// dynamic tabs alike). Nil = no tab manager (tests, standalone Server) →
	// cross-tab guards (forgetOpenTabGuard) are skipped.
	OpenTabRoots func() []string

	// TabRecovered and onWsName are injected the same way: the workspace at path is no
	// longer stale / this server's workspace name changed. Nil-safe.
	TabRecovered func(path string)
	onWsName     func()

	// apiRoutes is the list of patterns registered via routes()'s reg closure.
	// Feeds GET /api/capabilities so agents can negotiate instead of 404-probing.
	apiRoutes []string

	// jjVersion is the `jj --version` output (e.g. "jj 0.39.0"). Lazy-resolved
	// on first handleInfo. Mutex+bool (not sync.Once) so a transient failure
	// retries instead of caching "" forever.
	jjVersion         string
	jjVersionResolved bool
	jjVersionMu       sync.Mutex

	// focus is the frontend's most recent view report (see focus.go). Zero
	// value = frontend hasn't reported yet. Per-tab by construction (one
	// Server per tab); no cross-tab coordination.
	focus   FocusState
	focusMu sync.Mutex

	// lastPRs is the newest pull-request listing of lastPRsRepo, nil before the
	// first: what listPRs answers with while the forge's CLI fails (forge.go).
	// Its slice is replaced, never edited.
	lastPRs     []PullRequest
	lastPRsRepo forgeRepo
	noForgeCLI  bool // logged that the forge's CLI isn't installed
	lastPRsMu   sync.Mutex

	// fileTrees caches per-commit full-tree indexes for GET /api/file-tree
	// (+ /search). Keyed by commit id → never stale; LRU-bounded (file_tree.go).
	fileTrees *fileTreeCache
}

// hasLocalFS reports whether this Server can read the repo filesystem directly
// (op_heads/). True in local mode; false in SSH mode (repo
// lives on the remote) and tests (no repo at all).
func (s *Server) hasLocalFS() bool { return s.RepoDir != "" }

// isSSHMode reports whether jj runs on a remote host via SSH. Distinct from
// !hasLocalFS(): tests have neither local fs NOR SSH. In prod they're
// equivalent (main.go sets RepoDir/SSHHost together).
func (s *Server) isSSHMode() bool { return s.SSHHost != "" }

// repoStorePath returns the absolute path to the shared .jj/repo store. In a
// PRIMARY workspace this is just RepoDir/.jj/repo (a directory). In a
// SECONDARY workspace, .jj/repo is a one-line text FILE containing the path of
// the primary's store: relative to the .jj/ dir (e.g. "../../lightjj/.jj/repo")
// since jj 0.39, absolute in workspaces added by older jj, which jj still reads
// (a relative one joins onto .jj/, an absolute one stands alone), and jj
// resolves symlinks in the result. fsnotify on op_heads/ needs the resolved
// directory; without this, opening a workspace as a tab fails watcher startup
// → handleEventsDisabled 204 → frontend shows "disconnected". Memoized: the
// pointer never changes for a workspace's lifetime.
func (s *Server) repoStorePath() string {
	s.repoStoreOnce.Do(func() {
		p := filepath.Join(s.RepoDir, ".jj", "repo")
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
			if b, err := os.ReadFile(p); err == nil {
				p = strings.TrimSpace(string(b))
				if !filepath.IsAbs(p) {
					// Relative to the .jj/ dir that contains it.
					p = filepath.Join(s.RepoDir, ".jj", p)
				}
				// Physical, as jj canonicalizes it and as RepoDir (jj workspace
				// root) already is: an absolute pointer through a symlinked
				// directory otherwise gives a repoRoot that doesn't match the
				// primary tab's, so the two don't group.
				if r, err := filepath.EvalSymlinks(p); err == nil {
					p = r
				}
			}
		}
		s.repoStore = filepath.Clean(p)
	})
	return s.repoStore
}

// repoRoot returns the primary workspace's root — the tab-grouping key. Two
// tabs belong to the same repo iff their repoRoot values match. Derived from
// repoStorePath() (Dir(Dir("<primary>/.jj/repo")) == "<primary>") so primary
// and secondary workspaces of the same repo produce identical values. Empty
// when there's no local filesystem (SSH, tests) — those tabs render ungrouped.
func (s *Server) repoRoot() string {
	if !s.hasLocalFS() {
		return ""
	}
	return filepath.Dir(filepath.Dir(s.repoStorePath()))
}

// wsNameCached returns whatever workspace name has been resolved so far
// (empty until resolveWsNameAsync completes). Never blocks on a subprocess.
func (s *Server) wsNameCached() string {
	s.wsNameMu.Lock()
	defer s.wsNameMu.Unlock()
	return s.wsName
}

// resolveWsNameAsync kicks off workspace-name resolution in the background.
// GET /tabs must stay in-memory (a hung/slow tab runner blocking the whole
// list is a regression from the previously-instant handleList), so the
// subprocess runs off the request path with its own timeout. Idempotent:
// re-resolving overwrites with the same value; a tie-break failure ("")
// leaves the field alone so a later attempt (jj upgraded, pathMap complete)
// can still land.
func (s *Server) resolveWsNameAsync() {
	// pickCurrentWorkspace needs ourRoot to tie-break; without it the resolver
	// is a wasted subprocess. (Also skips test tabs, whose MockRunners don't
	// expect the goroutine's calls.)
	if s.Runner == nil || (s.RepoDir == "" && s.RepoPath == "") {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		name := s.resolveWsName(ctx)
		if name == "" {
			return
		}
		s.wsNameMu.Lock()
		changed := s.wsName != name
		s.wsName = name
		s.wsNameMu.Unlock()
		if changed && s.onWsName != nil {
			s.onWsName()
		}
	}()
}

// resolveWsName asks jj which workspace this Server is: "" when jj fails or
// the answer is ambiguous (pickCurrentWorkspace). Undo calls it directly, so
// a rename since the cached name was resolved can't fool its check.
func (s *Server) resolveWsName(ctx context.Context) string {
	workspaces, pathMap, err := s.workspacePathMap(ctx)
	if err != nil {
		return ""
	}
	var candidates []string
	for _, ws := range workspaces {
		if ws.Current {
			candidates = append(candidates, ws.Name)
		}
	}
	ourRoot := s.RepoDir
	if ourRoot == "" {
		ourRoot = s.RepoPath
	}
	return pickCurrentWorkspace(candidates, pathMap, ourRoot)
}

func NewServer(r runner.CommandRunner, repoDir string) *Server {
	s := &Server{
		Runner:        r,
		Mux:           http.NewServeMux(),
		RepoDir:       repoDir,
		DefaultRemote: "origin",
		fileTrees:     newFileTreeCache(),
		aliasRuns:     newAliasRuns(),
	}
	s.routes()
	return s
}

// Shutdown stops the filesystem watcher.
func (s *Server) Shutdown() {
	if s.Watcher != nil {
		s.Watcher.Close()
	}
}

// routes registers all Server endpoints. ALL routes MUST be under /api/ —
// the frontend's tabScoped() (api.ts) uses that prefix as the discriminant
// for per-tab routing. A non-/api/ route would silently 404 in production
// (tests hit srv.Mux directly and wouldn't catch it).
func (s *Server) routes() {
	reg := func(pattern string, h http.HandlerFunc) {
		s.apiRoutes = append(s.apiRoutes, pattern)
		s.Mux.HandleFunc(pattern, h)
	}
	reg("GET /api/log", s.handleLog)
	reg("GET /api/bookmarks", s.handleBookmarks)
	reg("GET /api/diff", s.handleDiff)
	reg("GET /api/files", s.handleFiles)
	reg("GET /api/description", s.handleGetDescription)
	reg("GET /api/revision-meta", s.handleRevisionMeta)
	reg("GET /api/conflicts", s.handleConflicts)
	reg("GET /api/file-history", s.handleFileHistory)
	reg("POST /api/index-paths", s.handleIndexPaths)
	reg("GET /api/remotes", s.handleRemotes)
	reg("GET /api/oplog", s.handleOpLog)
	reg("GET /api/op/show", s.handleOpShow)
	reg("GET /api/evolog", s.handleEvolog)
	reg("GET /api/divergence", s.handleDivergence)
	reg("GET /api/stale-immutable", s.handleStaleImmutable)
	reg("GET /api/diff-range", s.handleDiffRange)
	reg("GET /api/file-show", s.handleFileShow)
	reg("GET /api/file-raw", s.handleFileRaw)
	reg("GET /api/file-tree", s.handleFileTree)
	reg("GET /api/file-tree/search", s.handleFileTreeSearch)
	reg("GET /api/info", s.handleInfo)
	reg("GET /api/workspaces", s.handleWorkspaces)

	// Pure decode→validate→build mutations register through the generic
	// mutation() factory — the route line IS the handler; (validate, build)
	// are method pairs on the request structs in handlers.go.
	reg("POST /api/new", mutation(s, newRequest.validate, newRequest.build))
	reg("POST /api/edit", mutation(s, editRequest.validate, editRequest.build))
	reg("POST /api/abandon", mutation(s, abandonRequest.validate, abandonRequest.build))
	reg("POST /api/metaedit-change-id", mutation(s, metaeditChangeIdRequest.validate, metaeditChangeIdRequest.build))
	reg("POST /api/restore", mutation(s, restoreRequest.validate, restoreRequest.build))
	reg("POST /api/describe", s.handleDescribe) // stdin → runMutationWithInput
	reg("POST /api/rebase", mutation(s, rebaseRequest.validate, rebaseRequest.build))
	reg("POST /api/squash", s.handleSquash) // hand-rolled: source/combine description modes read descriptions first (issue #22)
	reg("POST /api/split", mutation(s, splitRequest.validate, splitRequest.build))
	reg("POST /api/split-hunks", s.handleSplitHunks) // tempfile setup, local-only
	reg("POST /api/resolve", mutation(s, resolveRequest.validate, resolveRequest.build))
	reg("POST /api/merge-resolve", s.handleMergeResolve) // tempfile setup, local-only
	reg("POST /api/undo", s.handleUndo)                  // refuses another workspace's operation or a snapshot (undo.go)
	reg("POST /api/op/undo", s.opMutation(jj.OpRevert))
	reg("POST /api/op/restore", s.opMutation(jj.OpRestore))
	reg("POST /api/restore-from", s.handleRestoreFrom)
	reg("POST /api/snapshot", s.handleSnapshot)          // snapshot-pause check + clearStale
	reg("POST /api/workspace/add", s.handleWorkspaceAdd) // build needs Server state (repoStorePath)
	// forget carries the cross-tab guard (409 when the workspace is open as a
	// tab); rename has no guard — it acts on the current workspace only.
	reg("POST /api/workspace/forget", s.workspaceNameMutation(jj.WorkspaceForget, s.forgetOpenTabGuard))
	reg("POST /api/workspace/rename", s.workspaceNameMutation(jj.WorkspaceRename, nil))
	reg("POST /api/workspace/update-stale", s.handleWorkspaceUpdateStale)            // clearStale side effect (current workspace)
	reg("POST /api/workspace/update-stale-other", s.handleWorkspaceUpdateStaleOther) // recover a sibling workspace by name (RunRaw -R path)
	reg("POST /api/unlock-repo", s.handleUnlockRepo)                                 // RunRaw, not a jj mutation
	reg("POST /api/commit", s.handleCommit)                                          // base_commit_id precondition
	reg("POST /api/open-file", s.handleOpenFile)

	reg("POST /api/bookmark/set", s.bookmarkRevMutation(jj.BookmarkSet))
	reg("POST /api/bookmark/delete", s.bookmarkMutation(jj.BookmarkDelete))
	reg("POST /api/bookmark/move", s.bookmarkRevMutation(func(rev, name string) jj.CommandArgs {
		return jj.BookmarkMove(rev, name, "--allow-backwards")
	}))
	reg("POST /api/bookmark/advance", s.bookmarkRevMutation(jj.BookmarkAdvance))
	reg("POST /api/bookmark/forget", mutation(s, bookmarkForgetRequest.validate, bookmarkForgetRequest.build))
	reg("POST /api/bookmark/track", s.bookmarkRemoteTargetMutation(jj.BookmarkTrack, false))
	reg("POST /api/bookmark/untrack", s.bookmarkRemoteMutation(jj.BookmarkUntrack))
	reg("POST /api/bookmark/set-to-remote", s.bookmarkRemoteTargetMutation(jj.BookmarkSetToRemote, true))

	reg("GET /api/aliases", s.handleAliases)
	reg("GET /api/revset-symbols", s.handleRevsetSymbols)
	reg("POST /api/alias", s.handleRunAlias)
	reg("POST /api/alias/cancel", s.handleCancelAlias)

	reg("GET /api/pull-requests", s.handlePullRequests)
	reg("GET /api/symbol", s.handleSymbol)

	reg("GET /api/config", handleConfigGet)
	reg("POST /api/config", handleConfigSet)
	// The same save, by the name the page uses for one choice of a key that holds
	// many (mergeChoices): a server too old to merge it must refuse it.
	reg("PATCH /api/config", handleConfigSet)
	reg("GET /api/config/raw", handleConfigGetRaw)
	reg("POST /api/config/raw", handleConfigSetRaw)

	// Machine state (state.json — see state.go). Host-scoped like config;
	// also registered on TabManager.Mux for prefix-less access.
	reg("GET /api/state/recent-actions", handleStateRecentActionsGet)
	reg("POST /api/state/recent-actions", handleStateRecentActionsSet)

	reg("GET /api/annotations", s.handleAnnotationsGet)
	reg("POST /api/annotations", s.handleAnnotationsPost)
	reg("DELETE /api/annotations", s.handleAnnotationsDelete)

	reg("GET /api/doc-comments", s.handleDocCommentsGet)
	reg("POST /api/doc-comments", s.handleDocCommentsPost)
	reg("DELETE /api/doc-comments", s.handleDocCommentsDelete)
	reg("POST /api/doc-comments/batch", s.handleDocCommentsBatch)
	reg("GET /api/agent", s.handleAgentDocs)
	reg("GET /api/capabilities", s.handleCapabilities)
	reg("POST /api/navigate", s.handleNavigate)
	reg("GET /api/focus", s.handleFocusGet)
	reg("POST /api/focus", s.handleFocusSet)
	// Index for cold agent discovery — probing the bare /api path yields a
	// pointer to the doc instead of a 404.
	reg("GET /api", func(w http.ResponseWriter, r *http.Request) {
		s.writeJSON(w, r, http.StatusOK, map[string]string{
			"_note":        "paths are relative to your tab base — the URL you used to reach this, minus the trailing /api",
			"docs":         "/api/agent",
			"capabilities": "/api/capabilities",
			"comments":     "/api/doc-comments",
			"file":         "/api/file-show",
		})
	})

	// handle file edits
	reg("POST /api/file-write", s.handleFileWrite)

	reg("POST /api/git/push", s.handleGitPush)
	reg("POST /api/git/fetch", s.handleGitFetch)

	// SSE auto-refresh — registered lazily since Watcher is set after NewServer.
	reg("GET /api/events", func(w http.ResponseWriter, r *http.Request) {
		if s.Watcher != nil {
			s.Watcher.handleEvents(w, r)
		} else {
			handleEventsDisabled(w, r)
		}
	})
}

func (s *Server) writeJSON(w http.ResponseWriter, r *http.Request, status int, v any) {
	// Suppress op-id on immutable responses — the header is baked into the
	// browser disk cache and would surface as a stale op-id on reload,
	// triggering spurious loadLog() fires via trackOpId. Immutable responses
	// are per-revision reads; staleness is covered by log + SSE.
	if w.Header().Get("Cache-Control") == "" {
		// Dynamic responses must not be cached — the same URL (e.g. /api/log)
		// returns different data after mutations. Without this, browsers may
		// serve stale responses from memory cache (observed: bookmark * persists
		// after git push until hard-refresh bypasses cache).
		w.Header().Set("Cache-Control", "no-store")
		if opId := s.getOpId(); opId != "" {
			w.Header().Set("X-JJ-Op-Id", opId)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("writeJSON encode error: %v", err)
	}
}

// writeJSONError writes an error response without fetching op-id (errors should be cheap).
// Package-level so TabManager and package-level handlers (config) can use it.
func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSONErrorCode(w, status, "", msg)
}

// writeJSONErrorCode is writeJSONError with a "code" the client branches on
// (apiErrorCode in api.ts) instead of the message text. An empty code is left out.
func writeJSONErrorCode(w http.ResponseWriter, status int, code, msg string) {
	body := map[string]string{"error": msg}
	if code != "" {
		body["code"] = code
	}
	// An error is about this moment (a refusal names this run): never stored, so
	// a browser going Back can't replay it.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		log.Printf("writeJSONError encode error: %v", err)
	}
}

// writeError delegates to writeJSONError. Kept as a method for the 100+ call
// sites in handlers.go; the receiver is unused.
func (s *Server) writeError(w http.ResponseWriter, status int, msg string) {
	writeJSONError(w, status, msg)
}

// writeConflict is a 409 with a code the client branches on (expect.go). It sets
// X-JJ-Op-Id, which writeError doesn't, so the client reloads what it's stale on.
func (s *Server) writeConflict(w http.ResponseWriter, code, msg string) {
	if op := s.getOpId(); op != "" {
		w.Header().Set("X-JJ-Op-Id", op)
	}
	writeJSONErrorCode(w, http.StatusConflict, code, msg)
}

// refreshOpId fetches the current op-id, caches it, and returns it.
// The return value lets callers (e.g., the SSE watcher's fire() closure) use the
// fresh value directly instead of a separate getOpId() read — eliminating a
// TOCTOU window where a concurrent refreshOpId from another goroutine could
// interleave between this call's write and a subsequent read.
//
// Local-mode fast path: the op-id IS the filename in .jj/repo/op_heads/heads/
// (first 12 hex chars). jj atomically swaps a single 0-byte file on every
// operation commit — the same mechanism fsnotify watches. Reading it directly
// is <1ms vs ~15-20ms for the `jj op log` subprocess. Falls through to the
// subprocess for SSH mode (no local fs) or divergent ops (>1 head, rare,
// self-healing on next jj command).
func (s *Server) refreshOpId() string {
	if s.hasLocalFS() {
		heads := filepath.Join(s.repoStorePath(), "op_heads", "heads")
		if entries, err := os.ReadDir(heads); err == nil && len(entries) == 1 {
			name := entries[0].Name()
			if len(name) >= 12 {
				opId := name[:12]
				s.setOpId(opId)
				return opId
			}
		}
	}
	// Fallback: SSH mode, divergent ops, or unexpected dir state. Detached
	// from the HTTP request (so it completes even on client cancel) but WITH
	// a timeout — handleEvents calls this on SSE connect when cachedOp is
	// empty; a hanging SSH would otherwise block SSE setup indefinitely.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	output, err := s.Runner.Run(ctx, jj.CurrentOpId())
	cancel()
	if err != nil {
		return ""
	}
	opId := strings.TrimSpace(string(output))
	s.setOpId(opId)
	return opId
}

// snapshotPauseMax bounds how long a single mutation can suppress background
// snapshots. Beyond this we accept the (rare) race rather than disable
// auto-refresh indefinitely. Var (not const) for test override.
var snapshotPauseMax = 2 * time.Minute

// pauseSnapshot suppresses the watcher's background snapshot for the duration
// of a foreground mutation. Returns the resume func; callers `defer resume()`.
// Nil-safe (Watcher absent under --no-watch and in tests). Idempotent (Once)
// so the watchdog and the deferred resume can both fire safely; the watchdog
// prevents a hung subprocess (network black-hole, hung pre-push hook) from
// disabling snapshots for the server lifetime.
func (s *Server) pauseSnapshot() (resume func()) {
	if s.Watcher == nil {
		return func() {}
	}
	s.Watcher.snapshotPaused.Add(1)
	var once sync.Once
	release := func() { once.Do(func() { s.Watcher.snapshotPaused.Add(-1) }) }
	watchdog := time.AfterFunc(snapshotPauseMax, release)
	return func() { watchdog.Stop(); release() }
}

// trySnapshot runs `jj util snapshot` unless background snapshots are paused
// by an in-flight mutation. Callers: snapshotLoop (the periodic background
// snapshot) and handleFileWrite (post-write so the UI sees the new content
// without waiting for the next tick). handleSnapshot does NOT come through
// here — it needs runMutation's response envelope + sync op-id refresh, and
// runMutation itself bumps snapshotPaused, so it duplicates the paused check
// inline before calling runMutation instead. Returns whether the snapshot ran;
// callers that do stale-detection check err only when ran.
func (s *Server) trySnapshot(ctx context.Context) (ran bool, err error) {
	if s.Watcher != nil && s.Watcher.snapshotPaused.Load() > 0 {
		return false, nil
	}
	_, err = s.Runner.Run(ctx, jj.DebugSnapshot())
	return true, err
}

// mutationTimeout bounds a detached mutation (see mutationContext). Far above
// any healthy checkout; it exists so a wedged subprocess can't leak forever.
const mutationTimeout = 10 * time.Minute

// ShutdownWait bounds how long shutdown waits for the writes still running
// (TabManager.Drain): mutationTimeout, so it cuts off no detached mutation
// before that mutation's own bound would. A stream whose client still watches
// has no bound of its own, so this is the one it gets.
const ShutdownWait = mutationTimeout

// mutationContext detaches a working-copy-writing command from the HTTP request.
// exec.CommandContext SIGKILLs on cancel, and r.Context() is cancelled by a page
// reload, a tab close, or the frontend's own 60s abort — killing jj mid-checkout
// leaves a half-updated working copy on an already-committed operation. Reads
// keep r.Context() (abandoned reads should die); streamMutation uses
// streamContext.
func mutationContext(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(r.Context()), mutationTimeout)
}

// streamGrace is how long a streamed command runs on after its client has gone
// (streamContext): mutationTimeout, the bound every detached mutation gets. A
// var so tests can shorten it.
var streamGrace = mutationTimeout

// streamDrain is how long a cancelled command's output is still read.
const streamDrain = time.Second

// streamContext is mutationContext for a streamed command (git push and fetch,
// an alias, the path index: streamMutation). A client that goes away — a tab
// closed or reloaded, `lightjj api` interrupted — no longer kills jj: killed on
// disconnect, jj's git push left its git child, which could finish the push or
// die with jj, and jj itself recorded nothing either way: when the push got
// through, the remote had the commit and jj still showed the bookmark ahead of
// it; a fetch, which can rebase and check out @, stopped
// partway the same way (jj 0.40, 0.48, local and SSH). While the client is
// there the command has no bound, as a push over a slow link needs; once it has
// gone, the command gets streamGrace to finish, so a wedged one can't hold the
// snapshot pause for good. expired, when not nil, runs once that time is up,
// before the context is cancelled: while jj still runs.
func streamContext(r *http.Request, expired func()) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
	grace := streamGrace
	finished := make(chan struct{})
	go func() {
		select {
		case <-finished:
			return
		case <-r.Context().Done():
		}
		t := time.NewTimer(grace)
		defer t.Stop()
		select {
		case <-finished:
		case <-t.C:
			if expired != nil {
				expired()
			}
			cancel()
		}
	}()
	var once sync.Once
	return ctx, func() {
		once.Do(func() { close(finished) })
		cancel()
	}
}

// codeConnectionLost is the code of an error that doesn't mean the command
// failed: the SSH connection broke while it ran, so it may still be running, or
// have completed (runner.ConnectionLost).
const codeConnectionLost = "connection_lost"

// codeOf is the code for the error of a command that was run: codeConnectionLost
// or none.
func codeOf(err error) string {
	if runner.ConnectionLost(err) {
		return codeConnectionLost
	}
	return ""
}

// runMutation executes a jj command, synchronously refreshes the op-id, and
// writes the output as JSON. This is the standard pattern for all mutation handlers.
// Reports whether the command succeeded; on failure the error response has
// already been written, so callers only use it to gate post-mutation state.
//
// The refresh MUST be synchronous so the X-JJ-Op-Id header reflects the
// post-mutation state. With SSE auto-refresh, a stale header would mean:
// client sees old op-id → SSE arrives with new op-id → dedup fails → redundant
// loadLog() fire. The ~15ms cost of one `jj op log --limit 1` call is acceptable.
func (s *Server) runMutation(w http.ResponseWriter, r *http.Request, args []string) bool {
	return s.runMutationReporting(w, r, args, "", nil, nil)
}

// runMutationOn is runMutation for a command that acts on, builds on or lands
// on revs: none of them may name a hidden commit (checkHidden, after the
// expect). The mutation() factory calls it with a request's operands().
func (s *Server) runMutationOn(w http.ResponseWriter, r *http.Request, args []string, revs []string) bool {
	return s.runMutationReporting(w, r, args, "", s.hiddenOperands(revs), nil)
}

// precondition checks a mutation against the repository before it runs: after
// checkExpect (expected is what it proved visible), under the snapshot pause, in
// the mutation's detached context. On failure it has written the response.
type precondition func(ctx context.Context, w http.ResponseWriter, expected []jj.Expectation) bool

// hiddenOperands is the precondition of a command that acts on, builds on or
// lands on revs (checkHidden); nil when there are none.
func (s *Server) hiddenOperands(revs []string) precondition {
	if len(revs) == 0 {
		return nil
	}
	return func(ctx context.Context, w http.ResponseWriter, expected []jj.Expectation) bool {
		return s.checkHidden(ctx, w, revs, expected)
	}
}

// runMutationWithInput is runMutationOn for commands that need stdin (describe).
// Empty stdin = plain Run (LocalRunner.runSeparate only sets cmd.Stdin when stdin != "").
//
// jj writes ALL informational output to stderr (working-copy status, rebase
// summaries, etc.) — stdout is reserved for machine-parseable data. Real
// warnings are prefixed "Warning:" (with follow-up "Hint:" lines). Only stderr
// containing a "Warning:" line is returned as "warnings"; otherwise it's merged
// into "output" so the MessageBar shows success but details are still expandable.
func (s *Server) runMutationWithInput(w http.ResponseWriter, r *http.Request, args []string, stdin string, revs []string) bool {
	return s.runMutationReporting(w, r, args, stdin, s.hiddenOperands(revs), nil)
}

// runMutationReporting is runMutationWithInput whose success response also
// carries what report returns (merge-resolve's commit_id). report runs after the
// command, in its context, before the op-id refresh. check, when not nil, runs
// before the command (hiddenOperands for runMutationOn's revs).
func (s *Server) runMutationReporting(w http.ResponseWriter, r *http.Request, args []string, stdin string, check precondition, report func(context.Context) map[string]string) bool {
	return s.runMutationPlanned(w, r, stdin, func(ctx context.Context, w http.ResponseWriter, expected []jj.Expectation) ([]string, bool) {
		if check != nil && !check(ctx, w, expected) {
			return nil, false
		}
		return args, true
	}, report)
}

// planner is a precondition that also decides the command, from what it read
// of the repository (restore-from's own_changes: which paths to restore). On
// failure it has written the response.
type planner func(ctx context.Context, w http.ResponseWriter, expected []jj.Expectation) ([]string, bool)

// runMutationPlanned is runMutationReporting whose command plan returns, at
// the point the precondition would run.
func (s *Server) runMutationPlanned(w http.ResponseWriter, r *http.Request, stdin string, plan planner, report func(context.Context) map[string]string) bool {
	resume := s.pauseSnapshot()
	defer resume()
	ctx, cancel := mutationContext(r)
	defer cancel()
	expected, ok := s.checkExpect(ctx, w, r)
	if !ok {
		return false
	}
	args, ok := plan(ctx, w, expected)
	if !ok {
		return false
	}
	stdout, stderr, err := s.Runner.RunForMutation(ctx, args, stdin)
	if err != nil {
		// A pinned id (jj.PinRevision) that doesn't name exactly one revision:
		// a change that is divergent, or gone; or a bookmark the `/` picker
		// sends as exactly(bookmarks(…), 1) that is conflicted. Its own code, not
		// revision_changed: the id may be one the client read (a change id a
		// Keep names after its own earlier step rewrote it, made divergent
		// outside since), or one a person typed (a rebase or squash
		// destination), where nothing changed. The caller that knows which
		// decides (the Keep treats it as a change outside, divergence-actions.ts).
		if jj.NotOneRevision(err.Error()) {
			s.refreshOpId()
			s.writeConflict(w, codeNotOneRevision, "a revision it names isn't exactly one commit: a change that is divergent or gone, or a conflicted bookmark")
			return false
		}
		writeJSONErrorCode(w, http.StatusInternalServerError, codeOf(err), err.Error())
		return false
	}
	resp := map[string]string{}
	if report != nil {
		maps.Copy(resp, report(ctx))
	}
	s.refreshOpId()
	out := strings.TrimSpace(string(stdout))
	errOut := strings.TrimSpace(string(stderr))
	// A path the client named that matches nothing is a client bug (a
	// misread diff header, a stale file list), never what it asked for, and
	// jj only warns: restore then changes nothing, split makes an empty
	// commit. Exit 0 must not read as success. Read from stderr as jj wrote
	// it: the warning can be its last line (a restore into a revision with
	// no descendants), and trimming would take a trailing space off the last
	// path, or the whole of a path that is only spaces, and with it the
	// warning's own ": ".
	if paths, ok := unmatchedPaths(args, string(stderr)); ok {
		msg := "no file matches " + paths
		if hasLine(string(stderr), "Nothing changed.") {
			msg += "; nothing changed"
		} else {
			msg += "; jj ran the command without it (undo reverts that)"
		}
		s.writeConflict(w, codePathsUnmatched, msg)
		return false
	}
	if hasWarningLine(errOut) {
		resp["output"] = out
		resp["warnings"] = errOut
	} else {
		resp["output"] = strings.TrimSpace(out + "\n" + errOut)
	}
	s.writeJSON(w, r, http.StatusOK, resp)
	return true
}

func hasWarningLine(s string) bool {
	return strings.HasPrefix(s, "Warning:") || strings.Contains(s, "\nWarning:")
}

// unmatchedPaths reads jj's warning that a path argument matched no file in
// the trees the command looks at (`Warning: No matching entries for paths: a,
// b`, jj 0.40 through 0.48), and returns the paths it lists. Only for restore
// and split, which look in the revision's tree and its parent's, so the
// warning means the path is in neither. Squash looks only in what it takes
// from each source, which lacks a path the source deleted: it warns about a
// deletion (or a rename's source) it did move.
//
// jj prints each path raw, so one holding a newline runs onto the next lines:
// the paths are read back as the ones requested (listedPaths) and shown
// escaped when they hold a character that doesn't print, or begin or end
// with a space (a reader can't see one at the edge of a list item). A
// listing that can't be read that way (SSH mode, say) is shown as its first
// line. stderr must be untrimmed: the list can end with a space.
func unmatchedPaths(args []string, stderr string) (string, bool) {
	if len(args) == 0 || (args[0] != "restore" && args[0] != "split") {
		return "", false
	}
	const warning = "Warning: No matching entries for paths: "
	i := 0
	if !strings.HasPrefix(stderr, warning) {
		if i = strings.Index(stderr, "\n"+warning); i < 0 {
			return "", false
		}
		i++
	}
	rest := stderr[i+len(warning):]
	if paths := listedPaths(rest, requestedPaths(args)); paths != nil {
		for i, p := range paths {
			if strings.ContainsFunc(p, func(r rune) bool { return !strconv.IsPrint(r) }) ||
				strings.TrimSpace(p) != p {
				paths[i] = strconv.Quote(p)
			}
		}
		return strings.Join(paths, ", "), true
	}
	line, _, _ := strings.Cut(rest, "\n")
	return strings.TrimRight(line, "\r"), true
}

// requestedPaths returns the paths args names as root-file:"…" patterns
// (jj.EscapeFileName), unescaped, in order.
func requestedPaths(args []string) []string {
	var paths []string
	for _, a := range args {
		if q, ok := strings.CutPrefix(a, "root-file:"); ok && len(q) >= 2 && q[0] == '"' && q[len(q)-1] == '"' {
			var b strings.Builder
			for i := 1; i < len(q)-1; i++ {
				if q[i] == '\\' && i+1 < len(q)-1 {
					i++
				}
				b.WriteByte(q[i])
			}
			paths = append(paths, b.String())
		}
	}
	return paths
}

// listedPaths reads jj's list of unmatched paths at the start of rest: a
// subsequence of the requested paths, in their order, joined by ", " and
// ending the line. Where two requested paths could come next (`nl` and
// `nl\nnone`), the longer is taken. nil when the list isn't made of requested
// paths: jj shows each path relative to its working directory, the workspace
// root locally, but not in SSH mode (`repo/p`), nor with Windows separators.
func listedPaths(rest string, requested []string) []string {
	var out []string
	for next := 0; ; {
		best := -1
		for i := next; i < len(requested); i++ {
			if p := requested[i]; p != "" && strings.HasPrefix(rest, p) && endsItem(rest[len(p):]) &&
				(best < 0 || len(p) > len(requested[best])) {
				best = i
			}
		}
		if best < 0 {
			return nil
		}
		out = append(out, requested[best])
		rest, next = rest[len(requested[best]):], best+1
		if r, ok := strings.CutPrefix(rest, ", "); ok {
			rest = r
			continue
		}
		return out
	}
}

// endsItem reports whether s, what follows a path in jj's list, ends it: the
// next item, or the end of the line.
func endsItem(s string) bool {
	return s == "" || strings.HasPrefix(s, ", ") || s[0] == '\n' || strings.HasPrefix(s, "\r\n")
}

// hasLine reports whether stderr holds line as a whole line.
func hasLine(stderr, line string) bool {
	for l := range strings.Lines(stderr) {
		if strings.TrimRight(l, "\r\n") == line {
			return true
		}
	}
	return false
}

// streamMutation is runMutation for slow network ops (git push/fetch). Streams
// combined stdout+stderr line-by-line as NDJSON: `{"line":"..."}` per progress
// line, terminated by `{"done":true,"output"|"error":...,"op_id":...}`. An
// alias run's first line is `{"run":id}`, the id that cancels it.
//
// The command runs detached from the request (streamContext): when the client
// goes away it runs on to its end, with nobody to write to, and its output is
// still read to the end, since jj blocks on a full pipe and dies on a closed one.
//
// jj git push writes everything to stderr (stdout is 0 bytes) — that's why
// StreamCombined not Stream. The exit code surfaces via rc.Close() = cmd.Wait(),
// but by then the stream already carried jj's error text as lines, so closeErr
// is effectively a boolean; the accumulated output becomes the error message
// (its end only, past doneOutputMax: outputTail).
//
// Lines go out as text, without terminal codes and cut past lineMax
// (readTerminalLines). Only the exit status, or a read that broke off, makes
// the stream an error.
//
// Status 200 is committed before the process runs; errors surface in-band only.
// op_id rides the terminal frame (header slot already flushed) so the frontend
// can dedup against SSE — without this, SSE arrives with the new op-id and
// fires a redundant loadLog() (the race runMutation's doc warns about).
func (s *Server) streamMutation(w http.ResponseWriter, r *http.Request, args []string) {
	s.streamMutationOn(w, r, args, nil)
}

// streamMutationOn is streamMutation for a command that builds on revs (git
// push's --change): none of them may name a hidden commit (checkHidden), and
// a refusal is a plain 409 written before the stream starts. The look runs
// detached (mutationContext), as runMutation's does: it snapshots.
func (s *Server) streamMutationOn(w http.ResponseWriter, r *http.Request, args []string, revs []string) {
	s.stream(w, r, args, revs, nil)
}

// stream is streamMutationOn; run, when not nil, is the alias run that args
// belong to, which handleCancelAlias can stop while it streams.
func (s *Server) stream(w http.ResponseWriter, r *http.Request, args []string, revs []string, run *aliasRun) {
	start := func(ctx context.Context) (io.ReadCloser, error) { return s.Runner.StreamCombined(ctx, args) }
	if run != nil {
		start = func(ctx context.Context) (io.ReadCloser, error) { return s.aliasRuns.start(ctx, run, args) }
	}
	s.streamFrom(w, r, start, revs, run)
}

// streamFrom is stream for whatever start starts: its output as one reader,
// whose Close is how it ended.
func (s *Server) streamFrom(w http.ResponseWriter, r *http.Request, start func(context.Context) (io.ReadCloser, error), revs []string, run *aliasRun) {
	resume := s.pauseSnapshot()
	defer resume()
	if len(revs) > 0 {
		ctx, cancel := mutationContext(r)
		ok := s.checkHidden(ctx, w, revs, nil)
		cancel()
		if !ok {
			return
		}
	}
	var expired func()
	if run != nil {
		expired = func() { _, _ = s.stopAlias(run.id) }
	}
	ctx, cancel := streamContext(r, expired)
	defer cancel()
	if run != nil {
		run.srv, run.abort = s, cancel
		if !s.aliasRuns.add(run) {
			writeShuttingDown(w)
			return
		}
		defer s.aliasRuns.done(run)
	}
	rc, err := start(ctx)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer rc.Close() // idempotent; panic safety net — reaps subprocess
	// Once the context has killed the command, stop reading too: a process it
	// started can hold the pipe open for as long as it lives (WaitDelay closes
	// pipes only for exec's own copying). streamDrain is for what jj had printed.
	defer context.AfterFunc(ctx, func() { time.AfterFunc(streamDrain, func() { _ = rc.Close() }) })()

	// Disable WriteTimeout — push over slow network can exceed 120s.
	// Returns ErrNotSupported on httptest.ResponseRecorder; ignored.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)

	flusher, _ := w.(http.Flusher)
	flush := func() {
		if flusher != nil {
			flusher.Flush()
		}
	}

	var output outputTail
	enc := json.NewEncoder(w)
	if run != nil {
		_ = enc.Encode(map[string]string{"run": run.id})
	}
	flush() // a command that prints nothing for a while has started all the same
	readErr := readTerminalLines(rc, func(line string) {
		if line == "" || r.Context().Err() != nil {
			return // no empty frames (the frontend would filter them), and none once the client has gone
		}
		_ = enc.Encode(map[string]string{"line": line})
		flush()
	}, output.add)

	closeErr := rc.Close()
	if run != nil {
		run.end()
	}
	if r.Context().Err() != nil {
		// Client gone: jj ran to its end all the same. Skip refreshOpId (~440ms
		// in SSH mode) and the dead write; the watcher reports the new op.
		return
	}
	out := output.String()
	err = errors.Join(closeErr, readErr)
	lost := runner.ConnectionLost(closeErr)
	if run != nil && (err == nil || lost) {
		// A cancel ends an alias over SSH in a way that ssh reports as it does a
		// lost connection: by a signal, without a status.
		if stopped := run.stopped(); stopped != nil {
			err, lost = stopped, false
		}
	}
	opId := s.getOpId()
	if !lost { // else the look would wait for a connection too, and the answer for it
		opId = s.refreshOpId()
	}
	done := map[string]any{"done": true, "op_id": opId}
	if err != nil {
		msg := out
		if msg == "" {
			msg = err.Error()
		}
		if lost {
			// The last line is where the reader looks for why it stopped.
			msg = strings.TrimPrefix(out+"\n"+closeErr.Error(), "\n")
			done["code"] = codeConnectionLost
		}
		done["error"] = msg
		if run != nil {
			if code, text := run.failure(msg); code != "" {
				done["code"], done["error"] = code, text
			}
		} else if len(revs) > 0 && jj.NotOneRevision(msg) { // a push's --change
			done["code"], done["error"] = codeNotOneRevision, "the revision to push isn't exactly one commit: its change is divergent or gone"
		}
	} else {
		// StreamCombined merges stdout+stderr (jj git push writes everything
		// to stderr). Post-process the output (outputTail keeps the first
		// warning when the rest scrolls out) so mutationMessage() on the
		// frontend shows amber instead of green when jj warned. Don't ALSO set
		// output — frontend concatenates both for the details expand and they're
		// the same string here (stdout+stderr combined).
		if hasWarningLine(out) {
			done["warnings"] = out
		} else {
			done["output"] = out
		}
	}
	_ = enc.Encode(done)
	flush()
}

// doneOutputMax bounds the output a stream's done frame repeats. Every line
// has already gone out in a frame of its own; the done frame's copy is the
// message (the UI's details, the error an agent reads from the last line):
// jj's error is at its end, and a warning's first line is the toast. Without
// a bound, the server, the browser and `lightjj api` each held a command's
// whole output to the end, however long: 20 million lines (150 MB) of an
// alias's output took the server to 1.2 GB and the CLI to 615 MB.
const doneOutputMax = 1 << 20

// outputTail is a stream's output for its done frame: whole lines, the last
// doneOutputMax bytes of them (or the last line alone, when that is longer:
// up to lineMax and the note that it was cut), after a line saying how much came before. The
// first Warning: line is kept ahead of that when it scrolled out, so the
// frame still reports the warning (hasWarningLine) and the toast still shows
// it.
type outputTail struct {
	buf     []byte
	dropped int // bytes of output before buf
	warning string
	warnAt  int // offset of warning's line in the whole output
}

func (o *outputTail) add(line string) {
	if o.warning == "" && strings.HasPrefix(line, "Warning:") {
		o.warning, o.warnAt = line, o.dropped+len(o.buf)
	}
	o.buf = append(append(o.buf, line...), '\n')
	if len(o.buf) > 2*doneOutputMax {
		o.trim()
	}
}

// trim drops the lines before the last doneOutputMax bytes, keeping the line
// that straddles that point only when it is the last one.
func (o *outputTail) trim() {
	cut := len(o.buf) - doneOutputMax
	if cut <= 0 || o.buf[cut-1] == '\n' {
		if cut > 0 {
			o.drop(cut)
		}
		return
	}
	if i := bytes.IndexByte(o.buf[cut:len(o.buf)-1], '\n'); i >= 0 {
		o.drop(cut + i + 1)
	} else {
		o.drop(bytes.LastIndexByte(o.buf[:len(o.buf)-1], '\n') + 1)
	}
}

func (o *outputTail) drop(n int) {
	o.dropped += n
	o.buf = append(o.buf[:0], o.buf[n:]...)
}

// String is the output as the done frame carries it, trailing newlines trimmed.
func (o *outputTail) String() string {
	o.trim()
	out := strings.TrimRight(string(o.buf), "\n")
	if o.dropped == 0 {
		return out
	}
	head := fmt.Sprintf("[%d bytes of earlier output not repeated here]", o.dropped)
	if o.warning != "" && o.warnAt < o.dropped {
		head = o.warning + "\n" + head
	}
	return head + "\n" + out
}

// getOpId returns the cached op-id (may be empty on first call).
//
// getOpId/setOpId/casOpId are the op-id cache API — the cachedOp/cachedMu
// fields are an implementation detail nothing outside these three methods
// (plus refreshOpId, which composes them with the actual jj read) should
// touch. The SSH poll loop in particular must use casOpId, not the fields.
func (s *Server) getOpId() string {
	s.cachedMu.RLock()
	defer s.cachedMu.RUnlock()
	return s.cachedOp
}

// setOpId stores a freshly observed op-id in the cache.
func (s *Server) setOpId(opId string) {
	s.cachedMu.Lock()
	s.cachedOp = opId
	s.cachedMu.Unlock()
}

// casOpId is a compare-and-swap on the cached op-id: the cache advances to
// next only if it still holds prev (the value the caller read before starting
// its observation). Returns the cache's current value either way, plus whether
// the swap happened. The SSH poll loop uses this so a poll result captured
// BEFORE a concurrent runMutation's refresh can't regress the cache — on
// mismatch the (fresher) current value stands.
func (s *Server) casOpId(prev, next string) (current string, swapped bool) {
	s.cachedMu.Lock()
	defer s.cachedMu.Unlock()
	if s.cachedOp != prev {
		return s.cachedOp, false
	}
	s.cachedOp = next
	return next, true
}

func decodeBodyLimit(w http.ResponseWriter, r *http.Request, v any, limit int64) error {
	// Require application/json content type. Triggers CORS preflight for cross-origin
	// requests, blocking simple form-based CSRF. Full protection requires CORS origin
	// restrictions (the Host header validation in the server already provides this).
	ct := r.Header.Get("Content-Type")
	if !strings.HasPrefix(ct, "application/json") {
		return fmt.Errorf("Content-Type must be application/json")
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	defer r.Body.Close()
	return json.NewDecoder(r.Body).Decode(v)
}

func decodeBody(w http.ResponseWriter, r *http.Request, v any) error {
	return decodeBodyLimit(w, r, v, 1<<20)
}
