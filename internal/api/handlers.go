package api

import (
	"context"
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/chronologos/lightjj/internal/jj"
	"github.com/chronologos/lightjj/internal/parser"
	"github.com/chronologos/lightjj/internal/runner"
)

// Whitelisted flags for git push/fetch to prevent injection of arbitrary jj flags.
var allowedGitPushFlags = map[string]bool{
	"--bookmark": true,
	"--change":   true,
	"--all":      true,
	"--deleted":  true,
	"--remote":   true,
	"--dry-run":  true,
	"--tracked":  true,
	// Gerrit reviewers, GitLab MR options. validateFlags splits on `=` so
	// both `--option=k=v` and `--option k=v` pass. The VALUE is not
	// validated — git sends it opaquely to the remote's post-receive hook.
	// Same trust boundary as the user running `git push -o ...` directly;
	// lightjj is localhost-bound single-user so there's no confused deputy.
	"--option": true,
	"-o":       true,
}

var allowedGitFetchFlags = map[string]bool{
	"--remote":      true,
	"--all-remotes": true,
	"--branch":      true,
	"--tracked":     true,
}

// validateFlags checks that every element in flags is either an allowed flag
// or a bare value (argument to a preceding flag). Any string starting with "-"
// (single or double dash) must be in the allowed set. This prevents injection
// of arbitrary jj flags via single-dash variants.
func validateFlags(flags []string, allowed map[string]bool) error {
	for _, f := range flags {
		if !strings.HasPrefix(f, "-") {
			// Bare value (argument to a preceding flag), not a flag itself.
			continue
		}
		key := f
		if idx := strings.Index(f, "="); idx > 0 {
			key = f[:idx]
		}
		if !allowed[key] {
			return fmt.Errorf("flag not allowed: %s", f)
		}
	}
	return nil
}

// --- Read handlers ---

// maxLogLimit is the most rows one log request returns. It also bounds
// X-JJ-Expect (maxExpect): the client can only have seen what the log served.
const maxLogLimit = 1000

func (s *Server) handleLog(w http.ResponseWriter, r *http.Request) {
	revset := r.URL.Query().Get("revset")
	limitStr := r.URL.Query().Get("limit")
	var limit int
	if limitStr != "" {
		var err error
		limit, err = strconv.Atoi(limitStr)
		if err != nil {
			s.writeError(w, http.StatusBadRequest, "limit must be an integer")
			return
		}
	}
	// Cap unbounded requests to prevent runaway fetches on large repos.
	// Default: 500 commits (typically covers months of history).
	if limit <= 0 {
		limit = 500
	} else if limit > maxLogLimit {
		limit = maxLogLimit
	}

	args := jj.LogGraph(revset, limit)
	output, err := s.Runner.Run(r.Context(), args)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	rows := parser.ParseGraphLog(string(output))
	// Seed op-id cache on first log fetch only. Subsequent refreshes come
	// from the watcher (local) or sshPollLoop (remote) — a sync refreshOpId
	// here adds ~440ms to every /api/log in SSH mode for no benefit.
	if s.getOpId() == "" {
		s.refreshOpId()
	}
	s.writeJSON(w, r, http.StatusOK, rows)
}

func (s *Server) handleBookmarks(w http.ResponseWriter, r *http.Request) {
	revset := r.URL.Query().Get("revset")
	var args []string
	if revset != "" {
		args = jj.BookmarkList(revset)
	} else {
		args = jj.BookmarkListAll()
	}

	output, err := s.Runner.Run(r.Context(), args)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	bookmarks := jj.ParseBookmarkListOutput(string(output), s.DefaultRemote)

	// ?local=true filters to bookmarks with a local ref — used by the
	// bookmark modal to hide remote-only tracking entries.
	if r.URL.Query().Get("local") == "true" {
		filtered := make([]jj.Bookmark, 0, len(bookmarks))
		for _, bm := range bookmarks {
			if bm.Local != nil {
				filtered = append(filtered, bm)
			}
		}
		bookmarks = filtered
	}

	s.writeJSON(w, r, http.StatusOK, bookmarks)
}

// maybeCacheForever sets Cache-Control: immutable when the client signals
// (via ?immutable=1) that the revision query param is a commit_id. Commit_id
// is a content hash — the response for a given commit_id is valid forever.
// Browser disk cache survives page reload; our in-memory cache doesn't. The
// backend can't tell commit_id from change_id on its own (both are hex
// strings), so the frontend opts in.
//
// Currently only handleRevision uses this — it's the nav hot path and the
// only endpoint the frontend marks. Setting this header also suppresses
// X-JJ-Op-Id in writeJSON (a year-old op-id baked into disk cache would
// trigger spurious staleness fires on reload).
func maybeCacheForever(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("immutable") == "1" {
		w.Header().Set("Cache-Control", "max-age=31536000, immutable")
	}
}

func (s *Server) handleDiff(w http.ResponseWriter, r *http.Request) {
	revision := r.URL.Query().Get("revision")
	if revision == "" {
		s.writeError(w, http.StatusBadRequest, "revision is required")
		return
	}
	file := r.URL.Query().Get("file")

	extraArgs := []string{"--tool", ":git"}
	if ctx := r.URL.Query().Get("context"); ctx != "" {
		if n, err := strconv.Atoi(ctx); err == nil && n > 0 && n <= 100000 {
			extraArgs = append(extraArgs, "--context", ctx)
		}
	}
	args := jj.Diff(revision, file, "never", extraArgs...)
	output, err := s.Runner.Run(r.Context(), args)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]string{"diff": string(output)})
}

func (s *Server) handleFiles(w http.ResponseWriter, r *http.Request) {
	revision := r.URL.Query().Get("revision")
	if revision == "" {
		s.writeError(w, http.StatusBadRequest, "revision is required")
		return
	}

	output, err := s.Runner.Run(r.Context(), jj.FilesTemplate(revision))
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.writeJSON(w, r, http.StatusOK, jj.ParseFilesTemplate(string(output)))
}

// handleDivergence returns the classification dataset: mutable divergent
// commits + their descendants, with parent-change-ids/wc-reachable/empty
// signals. Classification (stack grouping, kind, tautology guard) happens
// client-side — this is pure data. See docs/jj-divergence.md.
func (s *Server) handleDivergence(w http.ResponseWriter, r *http.Request) {
	output, err := s.Runner.Run(r.Context(), jj.Divergence())
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.writeJSON(w, r, http.StatusOK, jj.ParseDivergence(string(output)))
}

func (s *Server) handleStaleImmutable(w http.ResponseWriter, r *http.Request) {
	output, err := s.Runner.Run(r.Context(), jj.StaleImmutable())
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	entries := jj.ParseStaleImmutable(string(output))
	s.writeJSON(w, r, http.StatusOK, jj.GroupStaleImmutable(entries))
}

type revisionMetaResponse struct {
	Files       []jj.FileChange `json:"files"`
	Description string          `json:"description"`
}

// handleRevisionMeta returns files + description WITHOUT the diff. One jj call
// (RevisionMeta), ~20ms local. For progressive rendering: frontend fires this
// plus /api/diff in parallel; meta resolves first → header + file list render
// with a spinner in the diff area; diff fills in later.
func (s *Server) handleRevisionMeta(w http.ResponseWriter, r *http.Request) {
	revision := r.URL.Query().Get("revision")
	if revision == "" {
		s.writeError(w, http.StatusBadRequest, "revision is required")
		return
	}
	output, err := s.Runner.Run(r.Context(), jj.RevisionMeta(revision))
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	desc, files, ok := jj.ParseRevisionMeta(string(output))
	if !ok {
		s.writeError(w, http.StatusInternalServerError, "unexpected output for "+revision)
		return
	}
	maybeCacheForever(w, r)
	s.writeJSON(w, r, http.StatusOK, revisionMetaResponse{Files: files, Description: desc})
}

// handleConflicts returns every conflicted commit in revset with its
// conflicted-files list + side counts. Feeds the merge-mode queue.
//
// Query: ?revset=X (optional; defaults to conflicts())
// Response: [{commit_id, change_id, description, files: [{path, sides}]}]
func (s *Server) handleConflicts(w http.ResponseWriter, r *http.Request) {
	revset := r.URL.Query().Get("revset")
	output, err := s.Runner.Run(r.Context(), jj.ConflictList(revset))
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.writeJSON(w, r, http.StatusOK, jj.ParseConflictList(string(output)))
}

// handleFileHistory is handleLog scoped to commits touching one file. With
// `at`, only the one whose version of the file that revision shows (FileLogAt).
// Separate endpoint so EscapeFileName's root-file: escaping stays server-side.
// full=1 assumes the changed-path index is built (via /api/index-paths) —
// without it files() is O(commits×tree-diff) and can exceed the read timeout.
func (s *Server) handleFileHistory(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if path == "" {
		s.writeError(w, http.StatusBadRequest, "path query param required")
		return
	}
	args := jj.FileLog(path, 500, r.URL.Query().Get("full") == "1")
	if at := r.URL.Query().Get("at"); at != "" {
		args = jj.FileLogAt(path, at)
	}
	output, err := s.Runner.Run(r.Context(), args)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.writeJSON(w, r, http.StatusOK, parser.ParseGraphLog(string(output)))
}

// handleIndexPaths builds jj's changed-path index. Streams since first-build
// can take minutes (the inline-in-handleFileHistory approach hit the 30s read
// timeout → context cancel → exit -1). Not a true mutation (op-log unchanged),
// but streamMutation's no-timeout path is what we need; the trailing op-id
// refresh is a harmless no-op. Unbounded — for very large repos (1M+
// commits, 10+min build) the frontend recommends running the CLI directly
// where jj's TTY-gated progress bar works.
func (s *Server) handleIndexPaths(w http.ResponseWriter, r *http.Request) {
	if err := decodeBody(w, r, &struct{}{}); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.streamMutation(w, r, jj.IndexChangedPaths())
}

func (s *Server) handleGetDescription(w http.ResponseWriter, r *http.Request) {
	revision := r.URL.Query().Get("revision")
	if revision == "" {
		s.writeError(w, http.StatusBadRequest, "revision is required")
		return
	}

	output, err := s.Runner.Run(r.Context(), jj.GetDescription(revision))
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	desc, ok := jj.ParseDescription(string(output))
	if !ok {
		s.writeError(w, http.StatusInternalServerError, "unexpected description output for "+revision)
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]string{"description": desc})
}

// remoteListOutput runs `jj git remote list` with a `git remote -v` fallback.
// jj rejects refspecs it can't parse (e.g. negative glob ^refs/heads/ci/*);
// git doesn't validate refspecs when listing. Both parsers (ParseRemoteURLs,
// ParseRemoteListOutput) accept either format.
//
// Two git fallback attempts: -C for colocated repos (.git at root), then
// --git-dir for the repo's git store (gitStoreDir). In SSH mode the store is
// assumed to be the primary's non-colocated one, so a secondary workspace
// there fails both — that's rare and the combined error surfaces it.
func (s *Server) remoteListOutput(ctx context.Context) ([]byte, error) {
	out, err := s.Runner.Run(ctx, jj.GitRemoteList())
	if err == nil || s.RepoPath == "" {
		return out, err
	}
	jjErr := err
	if out, err = s.Runner.RunRaw(ctx, []string{"git", "-C", s.RepoPath, "remote", "-v"}); err == nil {
		return out, nil
	}
	if out, err = s.Runner.RunRaw(ctx, []string{"git", "--git-dir", s.gitStoreDir(), "remote", "-v"}); err == nil {
		return out, nil
	}
	return nil, fmt.Errorf("jj failed (%w); git fallback also failed: %v", jjErr, err)
}

// gitStoreDir is the git directory jj keeps the repo's commits in. Locally it
// is read the way jj reads it: <store>/git_target holds the path, relative to
// the store ("git", or "../../../.git" when colocated), and the store is
// found through a secondary workspace's .jj/repo pointer (repoStorePath).
// Without a local filesystem neither file can be read, so it is the primary's
// non-colocated default under RepoPath (canonical, no trailing slash; the
// remote is POSIX).
func (s *Server) gitStoreDir() string {
	if !s.hasLocalFS() {
		return s.RepoPath + "/.jj/repo/store/git"
	}
	store := filepath.Join(s.repoStorePath(), "store")
	target := "git"
	if b, err := os.ReadFile(filepath.Join(store, "git_target")); err == nil {
		target = strings.TrimSpace(string(b))
	}
	if filepath.IsAbs(target) {
		return filepath.Clean(target)
	}
	return filepath.Join(store, target)
}

type remotesResponse struct {
	Remotes    []string `json:"remotes"`
	GitHubRepo string   `json:"github_repo"` // "owner/repo"; "" = no GitHub remote
	Forge      string   `json:"forge"`       // "github" | "gitlab"; "" = no recognized forge
	RepoURL    string   `json:"repo_url"`    // web page of the repository PRs go to; "" = no recognized forge
	// RepoURLs: remote name → its repository's web page, for the remotes on
	// RepoURL's forge. A branch pushed only to a fork is in that remote's
	// repository, not in RepoURL's.
	RepoURLs map[string]string `json:"repo_urls"`
}

func (s *Server) handleRemotes(w http.ResponseWriter, r *http.Request) {
	output, err := s.remoteListOutput(r.Context())
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	f := s.forgeRepo(output)
	resp := remotesResponse{
		Remotes:  jj.ParseRemoteListOutput(string(output), s.DefaultRemote),
		Forge:    f.kind,
		RepoURL:  f.url(),
		RepoURLs: f.repoURLs(jj.ParseRemoteURLs(string(output))),
	}
	if f.kind == forgeGitHub {
		resp.GitHubRepo = f.path
	}
	s.writeJSON(w, r, http.StatusOK, resp)
}

func (s *Server) handleFileShow(w http.ResponseWriter, r *http.Request) {
	revision := r.URL.Query().Get("revision")
	path := r.URL.Query().Get("path")
	if revision == "" || path == "" {
		s.writeError(w, http.StatusBadRequest, "revision and path are required")
		return
	}
	// ?snapshot=1 forces ui.conflict-marker-style=snapshot for byte-exact base
	// in MergePanel. NOT the default — hunk-review's left-content read must
	// match Diff() and `jj split --tool`'s $left (user's style); a global
	// override here desyncs line offsets and silently corrupts applyHunks output.
	snapshot := r.URL.Query().Get("snapshot") == "1"
	// ReadBytes (not Run) — file content is data, not display text. Run's
	// TrimRight("\n") corrupts the merge-editor round trip: a file ending
	// in \n gets stripped here → center doc has no final \n → saveMerge
	// writes it back without → diff shows "\ No newline at end of file".
	// Worse: CRLF-ending files have their final \n stripped leaving a lone
	// \r, which CM6 normalizes to \n (phantom extra line) while split('\n')
	// doesn't — line-count mismatch breaks diffBlocks' LCS matching.
	output, err := s.Runner.ReadBytes(r.Context(), jj.FileShow(revision, path, snapshot))
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	resp := map[string]any{"content": string(output)}
	if !utf8.Valid(output) {
		// JSON replaces invalid bytes with U+FFFD. Fine to look at; writing it back
		// would destroy them, so every editor refuses.
		resp["lossy"] = true
	}
	s.writeJSON(w, r, http.StatusOK, resp)
}

// A commit id (jj.IsCommitId: 12+ hex, Commit.commit_id / parent_ids are jj's
// `.short()` form) is content-addressed — it can become ambiguous (jj errors
// → 404) but never resolve to different bytes, so the immutable cache is safe
// PROVIDED jj resolves it as a commit id: bare symbols resolve tag → bookmark
// → id, and jj.FileShow pins id-shaped revisions (jj.PinRevision), so a
// bookmark named `deadbeefcafe` can't pin its movable bytes under an immutable
// URL. Change_ids (z–k alphabet) and symbolic refs aren't pure hex → no cache.

// handleFileRaw serves file bytes at a revision with a browser-usable
// Content-Type. Feeds <img src> in markdown preview so images work in SSH
// mode (browser can't reach the remote filesystem; jj can).
//
// XSS defenses layered — belt-and-suspenders since repo content is untrusted:
//   - non-image → attachment + octet-stream (direct-nav downloads, doesn't render)
//   - CSP default-src 'none' neuters SVG <script> on direct nav; <img> rendering
//     is unaffected (a resource's CSP governs it-as-document, not the embedder)
//   - nosniff prevents content-sniffing a .png-with-HTML-body into text/html
func (s *Server) handleFileRaw(w http.ResponseWriter, r *http.Request) {
	revision := r.URL.Query().Get("revision")
	if revision == "" {
		s.writeError(w, http.StatusBadRequest, "revision is required")
		return
	}
	cleaned, err := validateRepoRelativePath(r.URL.Query().Get("path"))
	if err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Content-addressed ⇔ pure-hex commit id, which FileShow pins to commit-id
	// resolution. Only then is the year-long immutable cache below sound.
	immutable := jj.IsCommitId(revision)
	output, err := s.Runner.ReadBytes(r.Context(), jj.FileShow(revision, filepath.ToSlash(cleaned), false))
	if err != nil {
		s.writeError(w, http.StatusNotFound, err.Error())
		return
	}
	ct := mime.TypeByExtension(filepath.Ext(cleaned))
	if strings.HasPrefix(ct, "image/") {
		w.Header().Set("Content-Type", ct)
	} else {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", "attachment")
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// style-src for SVG's internal <style> (beautiful-mermaid emits one);
	// everything else denied — scripts, frames, connects, objects.
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	if immutable {
		w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	}
	w.Write(output)
}

func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	version := s.resolveJJVersion(r.Context())
	s.writeJSON(w, r, http.StatusOK, map[string]any{
		"hostname":                  s.Hostname,
		"repo_path":                 s.RepoPath,
		"ssh_mode":                  s.isSSHMode(),
		"default_remote":            s.DefaultRemote,
		"log_revset":                s.ConfiguredLogRevset,
		"jj_version":                version,
		"jj_too_old":                jj.TooOld(version),
		"min_jj_version":            jj.MinVersion.String(),
		"watchman_snapshot_trigger": s.jjConfigBool(r.Context(), "fsmonitor.watchman.register-snapshot-trigger"),
	})
}

// apiVersion bumps when an existing route's request/response shape changes
// incompatibly. Adding routes does NOT bump it — agents probe `actions`.
//
// History: v2 unified the success envelopes — file-write/open-file/navigate
// ({ok:true}) and unlock-repo ({status:"ok"}) now return the standard
// MutationResult shape ({output:"", warnings?}). v3: /api/remotes returns
// {remotes, github_repo}; /api/info lost `features`; removed /api/revision,
// /api/files-batch and /api/github-repo.
const apiVersion = 3

type capabilitiesResponse struct {
	APIVersion int      `json:"api_version"`
	JJVersion  string   `json:"jj_version"`
	Actions    []string `json:"actions"`
}

func (s *Server) handleCapabilities(w http.ResponseWriter, r *http.Request) {
	seen := map[string]bool{}
	actions := make([]string, 0, len(s.apiRoutes))
	for _, p := range s.apiRoutes {
		// Go 1.22 mux patterns are "METHOD /path" — strip the method.
		if i := strings.IndexByte(p, ' '); i > 0 {
			p = p[i+1:]
		}
		if seen[p] {
			continue
		}
		seen[p] = true
		actions = append(actions, p)
	}
	sort.Strings(actions)
	s.writeJSON(w, r, http.StatusOK, capabilitiesResponse{
		APIVersion: apiVersion,
		JJVersion:  s.resolveJJVersion(r.Context()),
		Actions:    actions,
	})
}

type navigateRequest struct {
	ChangeID string `json:"change_id,omitempty"`
	FilePath string `json:"file_path,omitempty"`
	Line     int    `json:"line,omitempty"`
	// Revset, when present, asks the frontend to replace the graph filter
	// before selecting ChangeID. An empty string intentionally clears the filter.
	// Passed through unvalidated (like CommentID): the frontend applies it
	// exactly as if the user had typed it, so jj's parse/eval error lands in the
	// user's message bar, and the agent confirms what applied via GET
	// /api/focus `revset`. Validating here would cost a jj run per steer and
	// still race the browser's own load.
	Revset *string `json:"revset,omitempty"`
	// CommentID is passed through to the frontend untouched — the server has
	// no view of the comment store's positions; the frontend resolves the id
	// to a scroll target against its loaded annotation/doc-comment stores.
	CommentID string `json:"comment_id,omitempty"`
}

// maxNavigateRevsetLen caps navigate's (and focus's) revset field.
const maxNavigateRevsetLen = 4096

// handleNavigate broadcasts a one-shot navigation hint to connected SSE
// clients. The frontend's onNavigate handler scrolls the human's view there —
// the agent-guided-review steering verb. The validated struct is RE-MARSHALED
// (not echoed from the request body) so an attacker-controlled body containing
// "\n\nevent: ..." can't inject SSE frames.
func (s *Server) handleNavigate(w http.ResponseWriter, r *http.Request) {
	if s.Watcher == nil {
		s.writeError(w, http.StatusServiceUnavailable, "navigate requires SSE (--no-watch disables it)")
		return
	}
	var req navigateRequest
	if err := decodeBody(w, r, &req); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.ChangeID == "" && req.FilePath == "" && req.CommentID == "" && req.Revset == nil {
		s.writeError(w, http.StatusBadRequest, "change_id, file_path, comment_id, or revset required")
		return
	}
	// Cap before broadcast — payload is copied into every subscriber's chan
	// buffer; an oversized field is a cheap amplification vector. 4k is far
	// beyond any real change_id (~12 chars), repo-relative path, or practical
	// revset filter.
	revsetLen := 0
	if req.Revset != nil {
		revsetLen = len(*req.Revset)
	}
	if len(req.ChangeID) > 256 || len(req.FilePath) > 4096 || len(req.CommentID) > 256 || revsetLen > maxNavigateRevsetLen {
		s.writeError(w, http.StatusBadRequest, "field too long")
		return
	}
	js, _ := json.Marshal(req)
	if !s.Watcher.Navigate(js) {
		// No EventSource on this tab's stream = the browser is viewing a
		// different tab (or none is open). 409 so the agent learns the
		// steer didn't land instead of assuming the user now sees it.
		s.writeError(w, http.StatusConflict, "no browser is subscribed to this tab's events (the UI only listens on the tab it has open) — ask the user to switch to it, or hand them a ?change= link, then retry")
		return
	}
	// Standard MutationResult envelope (empty output) — same success shape as
	// every other POST so clients need exactly one response type.
	s.writeJSON(w, r, http.StatusOK, map[string]string{"output": ""})
}

// jjConfigBool reads a boolean jj config key. Returns false on any error
// (key absent without default, jj unavailable). Used for advisory startup
// checks where false is the safe assumption.
func (s *Server) jjConfigBool(ctx context.Context, key string) bool {
	out, err := s.Runner.Run(ctx, jj.ConfigGet(key))
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

// resolveJJVersion runs `jj --version` once and caches it.
// Mutex+bool (not sync.Once) so a transient failure (SSH slow-start) retries
// on next call instead of caching "" forever.
func (s *Server) resolveJJVersion(ctx context.Context) string {
	s.jjVersionMu.Lock()
	defer s.jjVersionMu.Unlock()
	if s.jjVersionResolved {
		return s.jjVersion
	}
	out, err := s.Runner.Run(ctx, jj.Version())
	if err != nil {
		return "" // don't set resolved — retry next time
	}
	s.jjVersion = strings.TrimSpace(string(out))
	s.jjVersionResolved = true
	return s.jjVersion
}

type workspacesResponse struct {
	Current    string              `json:"current"`
	Workspaces []workspaceWithPath `json:"workspaces"`
}

type workspaceWithPath struct {
	Name     string `json:"name"`
	ChangeId string `json:"change_id"`
	CommitId string `json:"commit_id"`
	Path     string `json:"path,omitempty"`
}

// pickCurrentWorkspace resolves which ws.Current=true candidate is actually
// us. One candidate → trust it. Multiple → the collision case: break the
// tie by path-matching ourRoot against pathMap. Local mode: ourRoot is
// RepoDir (canonical via ResolveWorkspaceRoot). SSH mode: ourRoot is
// RepoPath — works when user typed a canonical path. Elimination covers a
// workspace whose path jj never recorded: if exactly one candidate has no path
// and no other candidate's path matches us, that one is us.
func pickCurrentWorkspace(candidates []string, pathMap map[string]string, ourRoot string) string {
	if len(candidates) == 1 {
		return candidates[0]
	}
	if ourRoot == "" {
		return "" // tests / no path signal at all
	}
	clean := filepath.Clean(ourRoot)
	var unmapped []string
	for _, name := range candidates {
		p := pathMap[name]
		if p == "" {
			unmapped = append(unmapped, name)
			continue
		}
		if filepath.Clean(p) == clean {
			return name // exact match wins
		}
	}
	// No path matched. If exactly one candidate was missing from the index,
	// it's the primary (predates the index) and we're it by elimination —
	// every OTHER candidate has a path that ISN'T us.
	if len(unmapped) == 1 {
		return unmapped[0]
	}
	return ""
}

// workspacePathMap returns the workspace list plus a name→absolute-root map
// (empty when jj doesn't know the path). Shared by handleWorkspaces (Path
// enrichment + current-workspace tiebreak) and forgetOpenTabGuard (cross-tab
// conflict check).
func (s *Server) workspacePathMap(ctx context.Context) ([]jj.Workspace, map[string]string, error) {
	output, err := s.Runner.Run(ctx, jj.WorkspaceList())
	if err != nil {
		return nil, nil, err
	}
	workspaces := jj.ParseWorkspaceList(string(output))
	pathMap := make(map[string]string, len(workspaces))
	for _, ws := range workspaces {
		pathMap[ws.Name] = ws.Path
	}
	return workspaces, pathMap, nil
}

func (s *Server) handleWorkspaces(w http.ResponseWriter, r *http.Request) {
	// pathMap feeds both Path enrichment AND pickCurrentWorkspace tiebreak.
	workspaces, pathMap, err := s.workspacePathMap(r.Context())
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	// ws.Current = target.current_working_copy() = "is this workspace's target
	// commit MY @?" — wrong question when two workspaces point at the same
	// commit (both answer true, last-in-loop wins). Hybrid: ws.Current
	// narrows candidates; path-match breaks ties. See commands.go
	// WorkspaceList comment for the history.
	var candidates []string
	resp := workspacesResponse{Workspaces: make([]workspaceWithPath, len(workspaces))}
	for i, ws := range workspaces {
		resp.Workspaces[i] = workspaceWithPath{
			Name:     ws.Name,
			ChangeId: ws.ChangeId,
			CommitId: ws.CommitId,
			Path:     pathMap[ws.Name],
		}
		if ws.Current {
			candidates = append(candidates, ws.Name)
		}
	}
	// RepoDir is canonical (ResolveWorkspaceRoot) in local mode; RepoPath is
	// the SSH fallback (best-effort — matches when user typed canonical path).
	ourRoot := s.RepoDir
	if ourRoot == "" {
		ourRoot = s.RepoPath
	}
	resp.Current = pickCurrentWorkspace(candidates, pathMap, ourRoot)
	s.writeJSON(w, r, http.StatusOK, resp)
}

// --- Write handlers ---
//
// Pure decode→validate→build mutations are (validate, build) method pairs on
// their request structs, registered via mutation() in server.go routes().

type newRequest struct {
	Revisions []string `json:"revisions"`
}

func (q newRequest) validate() error {
	if len(q.Revisions) == 0 {
		return fmt.Errorf("revisions is required")
	}
	return nil
}

func (q newRequest) build() (jj.CommandArgs, error) {
	return jj.New(jj.FromIDs(q.Revisions)), nil
}

func (q newRequest) operands() []string { return q.Revisions }

type editRequest struct {
	Revision        string `json:"revision"`
	IgnoreImmutable bool   `json:"ignore_immutable"`
}

func (q editRequest) validate() error {
	if q.Revision == "" {
		return fmt.Errorf("revision is required")
	}
	return nil
}

func (q editRequest) build() (jj.CommandArgs, error) {
	return jj.Edit(q.Revision, q.IgnoreImmutable), nil
}

func (q editRequest) operands() []string { return []string{q.Revision} }

type abandonRequest struct {
	Revisions       []string `json:"revisions"`
	IgnoreImmutable bool     `json:"ignore_immutable"`
}

func (q abandonRequest) validate() error {
	if len(q.Revisions) == 0 {
		return fmt.Errorf("revisions is required")
	}
	return nil
}

func (q abandonRequest) build() (jj.CommandArgs, error) {
	return jj.Abandon(jj.FromIDs(q.Revisions), q.IgnoreImmutable), nil
}

// abandonRequest has no operands(): jj skips a hidden revision ("already
// hidden") and says so, which is what was asked. The divergence panel's
// abandon binds its commits with X-JJ-Expect instead.

// metaeditChangeIdRequest wraps `jj metaedit --update-change-id` — the "split
// identity" divergence resolution. See docs/jj-divergence.md and the jj guide
// (docs.jj-vcs.dev/latest/guides/divergence/ §Strategy 2).
type metaeditChangeIdRequest struct {
	Revision string `json:"revision"`
}

func (q metaeditChangeIdRequest) validate() error {
	if q.Revision == "" {
		return fmt.Errorf("revision is required")
	}
	return nil
}

func (q metaeditChangeIdRequest) build() (jj.CommandArgs, error) {
	return jj.MetaeditUpdateChangeId(q.Revision), nil
}

func (q metaeditChangeIdRequest) operands() []string { return []string{q.Revision} }

type restoreRequest struct {
	Revision string   `json:"revision"`
	Files    []string `json:"files"`
}

func (q restoreRequest) validate() error {
	if q.Revision == "" {
		return fmt.Errorf("revision is required")
	}
	// `jj restore -c X` with no files empties the whole revision. That's
	// abandon's job — enforce at least one non-empty file so a frontend bug
	// can't silently nuke a commit's content. [""] is rejected too:
	// `root-file:""` is a fileset expression, not "no file".
	if len(q.Files) == 0 || slices.Contains(q.Files, "") {
		return fmt.Errorf("files is required")
	}
	return nil
}

func (q restoreRequest) build() (jj.CommandArgs, error) {
	return jj.Restore(q.Revision, q.Files), nil
}

func (q restoreRequest) operands() []string { return []string{q.Revision} }

type describeRequest struct {
	Revision    string `json:"revision"`
	Description string `json:"description"`
	// BaseCommitId (optional) is the commit the editor read its text from;
	// see checkDescriptionBase.
	BaseCommitId string `json:"base_commit_id,omitempty"`
}

// takeTurn locks mu for a write that must wait for the one before it. False, with
// mu free, when the client left while it waited: nobody is told what it did, and
// it could replace what came since.
func takeTurn(mu *sync.Mutex, r *http.Request) bool {
	if mu.TryLock() {
		return true
	}
	mu.Lock()
	if r.Context().Err() != nil {
		mu.Unlock()
		return false
	}
	return true
}

// handleDescribe stays hand-rolled: the description goes via stdin
// (runMutationWithInput), which the mutation() factory doesn't model, and
// base_commit_id is checked against the repo first.
func (s *Server) handleDescribe(w http.ResponseWriter, r *http.Request) {
	var req describeRequest
	if err := decodeBody(w, r, &req); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Revision == "" {
		s.writeError(w, http.StatusBadRequest, "revision is required")
		return
	}
	if req.BaseCommitId != "" && !expectIdRe.MatchString(req.BaseCommitId) {
		s.writeError(w, http.StatusBadRequest, "base_commit_id must be a commit id")
		return
	}
	if !takeTurn(&s.describeMu, r) {
		return
	}
	defer s.describeMu.Unlock()
	if !s.checkDescriptionBase(r.Context(), w, req.Revision, req.BaseCommitId, req.Description) {
		return
	}
	args, stdin := jj.SetDescription(req.Revision, req.Description)
	s.runMutationWithInput(w, r, args, stdin, []string{req.Revision})
}

type rebaseRequest struct {
	Revisions   []string `json:"revisions"`
	Destination string   `json:"destination"`
	// Destinations rewrites the target's whole parent set in place (one repeated
	// target flag per entry) — the megamerge edit-parents operation. Exactly one
	// of Destination / Destinations must be provided; Destination stays for the
	// single-destination callers (rebase/squash/slide).
	Destinations    []string `json:"destinations"`
	SourceMode      string   `json:"source_mode"`
	TargetMode      string   `json:"target_mode"`
	SkipEmptied     bool     `json:"skip_emptied"`
	IgnoreImmutable bool     `json:"ignore_immutable"`
	SimplifyParents bool     `json:"simplify_parents"`
}

var validSourceModes = map[string]bool{"-r": true, "-s": true, "-b": true}
var validTargetModes = map[string]bool{"-d": true, "--insert-after": true, "--insert-before": true}

// defaultAndValidate returns val if non-empty, otherwise defaultVal. Returns an
// error if the resolved value is not in the allowed set.
func defaultAndValidate(val, defaultVal string, allowed map[string]bool) (string, error) {
	if val == "" {
		val = defaultVal
	}
	if !allowed[val] {
		return "", fmt.Errorf("invalid value: %s", val)
	}
	return val, nil
}

func (q rebaseRequest) validate() error {
	if len(q.Revisions) == 0 {
		return fmt.Errorf("revisions is required")
	}
	// Exactly one of destination / destinations. Both empty = nothing to rebase
	// onto; both set = ambiguous. An empty entry inside destinations is rejected
	// too — it would emit a bare `-d` flag.
	single := q.Destination != ""
	multi := len(q.Destinations) > 0
	if single == multi {
		return fmt.Errorf("exactly one of destination or destinations is required")
	}
	for _, d := range q.Destinations {
		if d == "" {
			return fmt.Errorf("destinations entries must be non-empty")
		}
	}
	return nil
}

func (q rebaseRequest) build() (jj.CommandArgs, error) {
	sourceMode, err := defaultAndValidate(q.SourceMode, "-r", validSourceModes)
	if err != nil {
		return nil, fmt.Errorf("invalid source_mode")
	}
	targetMode, err := defaultAndValidate(q.TargetMode, "-d", validTargetModes)
	if err != nil {
		return nil, fmt.Errorf("invalid target_mode")
	}
	return jj.Rebase(jj.FromIDs(q.Revisions), q.destinations(), sourceMode, targetMode, jj.RebaseOptions{
		SkipEmptied:     q.SkipEmptied,
		IgnoreImmutable: q.IgnoreImmutable,
		SimplifyParents: q.SimplifyParents,
	}), nil
}

// destinations is what the rebase goes onto: Destination, or Destinations.
func (q rebaseRequest) destinations() []string {
	if q.Destination != "" {
		return []string{q.Destination}
	}
	return q.Destinations
}

// operands are what it moves and where to: neither may be hidden (checkHidden).
func (q rebaseRequest) operands() []string {
	return append(slices.Clone(q.Revisions), q.destinations()...)
}

type squashRequest struct {
	Revisions       []string `json:"revisions"`
	Destination     string   `json:"destination"`
	Files           []string `json:"files"`
	KeepEmptied     bool     `json:"keep_emptied"`
	IgnoreImmutable bool     `json:"ignore_immutable"`
	// DescriptionMode (issue #22) decides the squashed commit's description:
	// "" / "destination" → keep the destination's (default, --use-destination-message);
	// "source" → the source revision(s)' description(s);
	// "combine" → destination first, then sources, blank-line separated.
	DescriptionMode string `json:"description_mode"`
}

func (q squashRequest) validate() error {
	if len(q.Revisions) == 0 {
		return fmt.Errorf("revisions is required")
	}
	if q.Destination == "" {
		return fmt.Errorf("destination is required")
	}
	switch q.DescriptionMode {
	case "", "destination", "source", "combine":
	default:
		return fmt.Errorf("invalid description_mode: %q", q.DescriptionMode)
	}
	return nil
}

// handleSquash is hand-rolled (not the generic mutation factory) because the
// "source"/"combine" description modes must READ commit descriptions before
// building the args — a server-state-dependent build (issue #22). The default
// "destination" mode needs no read and composes message="".
func (s *Server) handleSquash(w http.ResponseWriter, r *http.Request) {
	var req squashRequest
	if err := decodeBody(w, r, &req); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := req.validate(); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	message := ""
	if req.DescriptionMode == "source" || req.DescriptionMode == "combine" {
		msg, err := s.composeSquashMessage(r.Context(), req.DescriptionMode, req.Destination, req.Revisions)
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		message = msg
	}
	// A hidden source is refused too, although squashing all of one brings
	// nothing back (it ends empty, abandoned): part of one leaves the rest,
	// rewritten, as a copy of its change. Squashing an abandoned commit's
	// changes into a revision is the evolog's restore, or jj's own squash.
	hidden := s.hiddenOperands(append(slices.Clone(req.Revisions), req.Destination))
	s.runMutationReporting(w, r, jj.Squash(jj.FromIDs(req.Revisions), req.Destination, req.Files, req.KeepEmptied, req.IgnoreImmutable, message), "",
		func(ctx context.Context, w http.ResponseWriter, expected []jj.Expectation) bool {
			return hidden(ctx, w, expected) && s.checkSquashSplit(ctx, w, req, expected)
		}, nil)
}

// composeSquashMessage reads the descriptions a squash will combine and joins
// them for --message (issue #22). "source" = the source revision(s) only; "combine" =
// destination first, then sources. Empty descriptions are skipped so the
// result never has blank-line padding; if nothing non-empty remains it returns
// "", and Squash falls back to --use-destination-message (keeping the
// destination's — the best available when the chosen side is empty).
func (s *Server) composeSquashMessage(ctx context.Context, mode, destination string, sources []string) (string, error) {
	// "combine" = destination's description first, then the sources'; "source"
	// = sources only. One read loop over the ordered rev list; empty
	// descriptions are skipped so the join never pads with blank lines. (Source
	// order is the caller's responsibility — the frontend sends them in graph
	// order so multi-source combine is deterministic, not checkbox-click order.)
	revs := sources
	if mode == "combine" {
		revs = append([]string{destination}, sources...)
	}
	var parts []string
	for _, rev := range revs {
		out, err := s.Runner.Run(ctx, jj.GetDescription(rev))
		if err != nil {
			return "", err
		}
		desc, ok := jj.ParseDescription(string(out))
		if !ok {
			return "", fmt.Errorf("%s does not name exactly one revision", rev)
		}
		if d := strings.TrimRight(desc, "\n"); d != "" {
			parts = append(parts, d)
		}
	}
	return strings.Join(parts, "\n\n"), nil
}

// opIdRe validates op-ids: hex, at least 12 chars (jj's short form).
// Embedded in a jj arg, so charset restriction blocks flag injection.
var opIdRe = regexp.MustCompile(`^[a-f0-9]{12,64}$`)

// mutation is the generic decode→validate→build→runMutation handler factory.
// Every handler whose body is exactly that pipeline registers as a route line
// in server.go routes(): reg(pattern, mutation(s, req.validate, req.build)).
//
// Req stays a NAMED request struct (newRequest, abandonRequest, …) so tests
// keep marshaling typed values; validate/build are usually method expressions
// on that struct (xRequest.validate has type func(xRequest) error). nil
// validate = no validation. A build error is also a 400. It's a free
// function, not a Server method — Go methods can't have type parameters.
//
// A Req with an operands() method (operandRequest) names the revisions the
// command rewrites, builds on or lands on: runMutationOn refuses one that names
// a hidden commit, which jj would bring back (checkHidden, expect.go). A new
// request that takes a revision declares it there, unless acting on a hidden
// commit is what it is for (restore-from's `from`) or jj refuses it itself.
//
// Handlers with EXTRA behavior stay hand-rolled: stdin (describe), streaming
// (git push/fetch, alias, index-paths), runner-backed validation (alias),
// non-400 guard statuses (workspace forget's 409), server-state-dependent
// builds (workspace add), or post-mutation side effects (snapshot,
// update-stale, file-write).
func mutation[Req any](s *Server, validate func(Req) error, build func(Req) (jj.CommandArgs, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req Req
		if err := decodeBody(w, r, &req); err != nil {
			s.writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if validate != nil {
			if err := validate(req); err != nil {
				s.writeError(w, http.StatusBadRequest, err.Error())
				return
			}
		}
		args, err := build(req)
		if err != nil {
			s.writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		var revs []string
		if o, ok := any(req).(operandRequest); ok {
			revs = o.operands()
		}
		s.runMutationOn(w, r, args, revs)
	}
}

// operandRequest is a mutation request whose revisions must not be hidden
// (mutation, checkHidden).
type operandRequest interface{ operands() []string }

// The factories below are thin adapters over mutation() for families of
// routes that share one request shape but differ only in the command builder
// (op undo/restore, the bookmark operations). They keep route lines compact:
// reg("POST /api/op/undo", s.opMutation(jj.OpRevert)).

type opIdRequest struct {
	ID string `json:"id"`
}

func (s *Server) opMutation(build func(id string) jj.CommandArgs) http.HandlerFunc {
	return mutation(s,
		func(req opIdRequest) error {
			if !opIdRe.MatchString(req.ID) {
				return fmt.Errorf("invalid op id")
			}
			return nil
		},
		func(req opIdRequest) (jj.CommandArgs, error) { return build(req.ID), nil })
}

func (s *Server) bookmarkMutation(build func(name string) jj.CommandArgs) http.HandlerFunc {
	return mutation(s,
		func(req bookmarkNameRequest) error {
			if req.Name == "" {
				return fmt.Errorf("name is required")
			}
			return nil
		},
		func(req bookmarkNameRequest) (jj.CommandArgs, error) { return build(req.Name), nil })
}

func (s *Server) bookmarkRevMutation(build func(revision, name string) jj.CommandArgs) http.HandlerFunc {
	return mutation(s,
		func(req bookmarkRevisionRequest) error {
			if req.Revision == "" || req.Name == "" {
				return fmt.Errorf("revision and name are required")
			}
			return nil
		},
		func(req bookmarkRevisionRequest) (jj.CommandArgs, error) { return build(req.Revision, req.Name), nil })
}

func (s *Server) bookmarkRemoteMutation(build func(name, remote string) jj.CommandArgs) http.HandlerFunc {
	return mutation(s, bookmarkRemoteRequest.validate,
		func(req bookmarkRemoteRequest) (jj.CommandArgs, error) { return build(req.Name, req.Remote), nil })
}

// bookmarkRemoteTargetMutation is bookmarkRemoteMutation for a command that
// puts the local bookmark on the remote bookmark's target (track,
// set-to-remote), which checkRemoteTarget looks at first: it refuses a hidden
// one — after a pushed commit is rewritten here, `name@remote` still names the
// old version, and landing the bookmark on it brings it back as a divergent
// copy of its change (jj 0.40, 0.48) — and, with mustExist, a remote bookmark
// that doesn't exist: set-to-remote has nothing to set to, while track of a
// local bookmark not yet on the remote is jj's "not created yet" tracking.
// Untrack moves nothing. Hand-rolled because that look is not checkHidden's:
// its refusal names the remote bookmark, which an operand's can't.
func (s *Server) bookmarkRemoteTargetMutation(build func(name, remote string) jj.CommandArgs, mustExist bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req bookmarkRemoteRequest
		if err := decodeBody(w, r, &req); err != nil {
			s.writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := req.validate(); err != nil {
			s.writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		s.runMutationReporting(w, r, build(req.Name, req.Remote), "",
			func(ctx context.Context, w http.ResponseWriter, expected []jj.Expectation) bool {
				return s.checkRemoteTarget(ctx, w, req.Name, req.Remote, mustExist, expected)
			}, nil)
	}
}

type restoreFromRequest struct {
	From string `json:"from"`
	To   string `json:"to"`
	// OwnChanges (the evolog's restore): bring back From's own changes on the
	// parents To has now (planOwnChanges), not From's whole tree, which for a
	// version from before a rebase would also undo, inside To, every change the
	// new parents brought. Refused, 409 parents_changed, where that takes a
	// merge.
	OwnChanges bool `json:"own_changes,omitempty"`
}

func (q restoreFromRequest) validate() error {
	if q.From == "" || q.To == "" {
		return fmt.Errorf("from and to are required")
	}
	return nil
}

func (q restoreFromRequest) build() (jj.CommandArgs, error) {
	return jj.RestoreFromTo(q.From, q.To), nil
}

// operands is To only: From is read, and the evolog restores old versions,
// which are hidden.
func (q restoreFromRequest) operands() []string { return []string{q.To} }

func (s *Server) handleRestoreFrom(w http.ResponseWriter, r *http.Request) {
	var req restoreFromRequest
	if err := decodeBody(w, r, &req); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := req.validate(); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !req.OwnChanges {
		args, _ := req.build()
		s.runMutationOn(w, r, args, req.operands())
		return
	}
	s.runMutationPlanned(w, r, "", func(ctx context.Context, w http.ResponseWriter, expected []jj.Expectation) ([]string, bool) {
		if !s.checkHidden(ctx, w, req.operands(), expected) {
			return nil, false
		}
		return s.planOwnChanges(ctx, w, req.From, req.To, expected)
	}, nil)
}

// handleSnapshot asks jj to observe the working copy on demand. Called by the
// frontend on tab focus so users don't wait up to 5s for the periodic loop
// after editing in another terminal. If the WC is unchanged, op_heads doesn't
// advance and the frontend's notifyOpId dedup makes this a no-op. Works in SSH
// mode too (no fsnotify there — the X-JJ-Op-Id header carries the refresh).
func (s *Server) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	if err := decodeBody(w, r, &struct{}{}); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.Watcher != nil && s.Watcher.snapshotPaused.Load() > 0 {
		s.writeJSON(w, r, http.StatusOK, map[string]string{"output": ""})
		return
	}
	if !s.runMutation(w, r, jj.DebugSnapshot()) {
		return // a FAILED snapshot proves nothing (often it failed BECAUSE it's stale)
	}
	// Successful snapshot proves not-stale (jj auto-update-stale would have
	// either cleared it or errored). Same reasoning as handleWorkspaceUpdateStale
	// below — without this, CLI-fixed staleness + tab-focus snapshot leaves
	// server stale=true until the next snapshotLoop tick (≤5s), and an SSE
	// reconnect in that window shows a false stale warning.
	s.clearStale()
}

type workspaceAddRequest struct {
	Name string `json:"name"`
	// Revision (optional) becomes the new workspace's working-copy parent.
	// Empty = the current @'s parents on every jj version (jj.WorkspaceAdd
	// sends `-r @-`). Set by "Add workspace here".
	Revision string `json:"revision,omitempty"`
}

// workspaceNameRe is ADD-only validation: the name becomes a directory suffix
// (<defaultBasename>-<name>), so it must be filesystem-safe. References to
// EXISTING workspaces (forget/rename) use validateWorkspaceRefName instead —
// jj allows names this regex rejects (dots, slashes).
var workspaceNameRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// handleWorkspaceAdd creates a new workspace as a sibling directory of the
// PRIMARY (default) workspace: <defaultRoot>/../<defaultBasename>-<name>.
// Local-fs only — SSH mode would need remote path resolution and the user can
// run `jj workspace add` directly there. Response is the standard
// MutationResult; the frontend refreshes /api/workspaces afterward and opens
// the new path as a tab.
//
// The base is the default workspace, NOT s.RepoDir (the current tab's
// workspace). Deriving from s.RepoDir compounds suffixes when adding from
// within a secondary workspace tab (repo-withclaude → repo-withclaude-withcodex
// instead of repo-withcodex — issue #15). All workspaces share one repo store,
// and a secondary's .jj/repo is a pointer file back to the default's store, so
// repoStorePath() resolves to <defaultRoot>/.jj/repo regardless of which
// workspace this tab views. Stripping /.jj/repo (two path levels) recovers the
// default root — name- and jj-version-independent (no store-index parsing,
// which is additive-only and most likely to omit the oldest default workspace).
func (s *Server) handleWorkspaceAdd(w http.ResponseWriter, r *http.Request) {
	var req workspaceAddRequest
	if err := decodeBody(w, r, &req); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !workspaceNameRe.MatchString(req.Name) {
		s.writeError(w, http.StatusBadRequest, "workspace name must match [A-Za-z0-9_-]+")
		return
	}
	if !s.hasLocalFS() {
		s.writeError(w, http.StatusBadRequest, "workspace add not supported in SSH mode — run `jj workspace add` on the remote")
		return
	}
	baseRoot := filepath.Dir(filepath.Dir(s.repoStorePath())) // <defaultRoot>/.jj/repo → <defaultRoot>
	dest := filepath.Join(filepath.Dir(baseRoot), filepath.Base(baseRoot)+"-"+req.Name)
	var revs []string // none: the default, @-, is visible
	if req.Revision != "" {
		revs = []string{req.Revision}
	}
	s.runMutationOn(w, r, jj.WorkspaceAdd(dest, req.Name, req.Revision), revs)
}

type workspaceNameRequest struct {
	Name string `json:"name"`
}

// validateWorkspaceRefName validates a name that REFERENCES an existing
// workspace (forget/rename). Looser than workspaceNameRe (add-time): jj's
// default workspace name is the destination dir's basename, so legal existing
// names include dots and slashes ("app-v2.0", "feat/x") that the add regex
// rejects — strict validation here makes forget/rename 400 on workspaces the
// UI legitimately lists. Flag injection is impossible (WorkspaceForget/
// WorkspaceRename emit "--" before the name), so this only blocks input that
// can't be a real name: empty/whitespace, control characters, absurd length.
func validateWorkspaceRefName(name string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("name is required")
	}
	if len(name) > 256 {
		return fmt.Errorf("workspace name too long (max 256 bytes)")
	}
	for i := 0; i < len(name); i++ {
		if name[i] < 0x20 || name[i] == 0x7f {
			return fmt.Errorf("workspace name must not contain control characters")
		}
	}
	return nil
}

// workspaceNameMutation is the workspace analogue of opMutation/bookmarkMutation:
// decode {name} → validate → optional guard → runMutation. The guard hook (nil
// = none) exists for forget's cross-tab conflict check; it returns a non-zero
// HTTP status + message to abort with, or (0, "") to proceed.
//
// Both wrapped operations are pure jj mutations — they work in SSH mode and
// leave on-disk directories intact. Forget works on any workspace by name;
// rename only acts on the CURRENT workspace (jj has no selector argument), so
// the frontend only offers rename on the current-workspace badge. After either
// op the frontend reloads /api/workspaces so the dropdown + badges update.
func (s *Server) workspaceNameMutation(build func(name string) jj.CommandArgs, guard func(ctx context.Context, name string) (status int, msg string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req workspaceNameRequest
		if err := decodeBody(w, r, &req); err != nil {
			s.writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := validateWorkspaceRefName(req.Name); err != nil {
			s.writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if guard != nil {
			if status, msg := guard(r.Context(), req.Name); status != 0 {
				s.writeError(w, status, msg)
				return
			}
		}
		if s.runMutation(w, r, build(req.Name)) {
			s.resolveWsNameAsync() // a rename changes this tab's label
		}
	}
}

// forgetOpenTabGuard blocks forgetting a workspace that an open tab is viewing.
// Forgetting it would orphan the tab: its per-tab Server points at a now-
// untracked directory, every /api/log 500s, and tab restore re-creates the
// broken tab on every launch. 409 tells the user to close the tab first.
//
// Path resolution reuses workspacePathMap (the same enrichment handleWorkspaces
// does). When the target's path can't be resolved (jj never
// recorded it, or list failure), the forget is ALLOWED — we can't guard what we
// can't see, and blocking would make such a workspace unforgettable;
// jj itself surfaces real errors (e.g. nonexistent name).
func (s *Server) forgetOpenTabGuard(ctx context.Context, name string) (int, string) {
	if s.OpenTabRoots == nil {
		return 0, "" // no tab manager wired (tests / standalone Server)
	}
	_, pathMap, err := s.workspacePathMap(ctx)
	if err != nil {
		return 0, ""
	}
	wsPath := pathMap[name]
	if wsPath == "" {
		return 0, ""
	}
	target := canonicalFSPath(wsPath)
	for _, root := range s.OpenTabRoots() {
		if canonicalFSPath(root) == target {
			return http.StatusConflict, fmt.Sprintf("workspace %q is open as a tab — close the tab first", name)
		}
	}
	return 0, ""
}

// canonicalFSPath normalizes a path for equality comparison: Clean always,
// EvalSymlinks when the path resolves locally (macOS /var → /private/var).
// Nonexistent or remote (SSH-mode) paths fall back to Clean only, so the
// comparison degrades to string equality of already-canonical roots.
func canonicalFSPath(p string) string {
	cleaned := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return resolved
	}
	return cleaned
}

// handleWorkspaceUpdateStale recovers a stale working copy. The watcher's
// snapshotLoop detects staleness and pushes an SSE warning; this is the
// one-click fix.
func (s *Server) handleWorkspaceUpdateStale(w http.ResponseWriter, r *http.Request) {
	if err := decodeBody(w, r, &struct{}{}); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !s.runMutation(w, r, jj.WorkspaceUpdateStale()) {
		return
	}
	// Clear immediately so OTHER SSE clients (2nd browser window)
	// unstick. The clicking tab is covered by the frontend's `after` callback.
	s.clearStale()
}

// handleWorkspaceUpdateStaleOther recovers a stale working copy of a workspace
// OTHER than the one this tab points at (issue #21). The current workspace has
// its own watcher-driven flow (handleWorkspaceUpdateStale + clearStale); this
// targets a sibling by name, resolving its absolute root server-side via
// workspacePathMap so the -R path is jj's OWN output, never request-injected.
//
// RunRawMutation (not runMutation) is deliberate: targeting a sibling needs an
// explicit -R that conflicts with the runner's injected -R RepoDir (see
// WorkspaceUpdateStaleAt). Works in both modes — local: -R overrides cwd; SSH:
// its `cd RepoPath && <argv>` adds no -R of its own.
func (s *Server) handleWorkspaceUpdateStaleOther(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
	}
	if err := decodeBody(w, r, &req); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Name == "" {
		s.writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	_, pathMap, err := s.workspacePathMap(r.Context())
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	path := pathMap[req.Name]
	if path == "" {
		// Same gate as "Open in new tab": jj doesn't know this workspace's path
		// (created before jj recorded them, or the directory is gone). Not a 400 — the request is well-formed; we just can't act.
		s.writeError(w, http.StatusUnprocessableEntity, "workspace path unknown to jj")
		return
	}
	ctx, cancel := mutationContext(r)
	defer cancel()
	if _, err := runner.RunRawMutation(ctx, s.Runner, append([]string{"jj"}, jj.WorkspaceUpdateStaleAt(path)...)); err != nil {
		writeJSONErrorCode(w, http.StatusInternalServerError, codeOf(err), err.Error())
		return
	}
	// The sibling's working-copy moved → the repo op-id advanced. Refresh so
	// the current tab's log reflects the other workspace's @ move promptly
	// (RunRaw bypasses runMutation's built-in refreshOpId).
	s.refreshOpId()
	if s.TabRecovered != nil {
		s.TabRecovered(path)
	}
	s.writeJSON(w, r, http.StatusOK, map[string]string{"output": ""})
}

// clearStale is the handler-side stale reset.
func (s *Server) clearStale() {
	if s.Watcher != nil {
		s.Watcher.setStale(false)
	}
}

type commitRequest struct {
	Message string `json:"message"`
	// BaseCommitId (optional): the commit @'s description was read from for
	// the editor; see checkDescriptionBase.
	BaseCommitId string `json:"base_commit_id,omitempty"`
	// ExpectChangeId / ExpectCommitId (optional): the change the message was
	// written for must still be @, as for file-write (checkWorkingCopy).
	// `jj commit` takes no revision, and two changes without a description
	// pass the base check.
	ExpectChangeId string `json:"expect_change_id,omitempty"`
	ExpectCommitId string `json:"expect_commit_id,omitempty"`
}

// handleCommit is hand-rolled for its preconditions, checked right before the
// commit, under the same snapshot pause. No message validation: an empty one
// is valid for `jj commit`.
func (s *Server) handleCommit(w http.ResponseWriter, r *http.Request) {
	var req commitRequest
	if err := decodeBody(w, r, &req); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	for _, id := range []string{req.ExpectChangeId, req.ExpectCommitId, req.BaseCommitId} {
		if id != "" && !expectIdRe.MatchString(id) {
			s.writeError(w, http.StatusBadRequest, "invalid precondition id")
			return
		}
	}
	check := func(ctx context.Context, w http.ResponseWriter, _ []jj.Expectation) bool {
		if req.ExpectChangeId != "" || req.ExpectCommitId != "" {
			at, ok := s.checkWorkingCopy(ctx, w, req.ExpectChangeId, req.ExpectCommitId)
			if !ok {
				return false
			}
			if at.CommitId == req.BaseCommitId {
				return true // the same commit has the same description
			}
		}
		return s.checkDescriptionBase(ctx, w, "@", req.BaseCommitId, req.Message)
	}
	s.runMutationReporting(w, r, jj.CommitWorkingCopy(req.Message), "", check, nil)
}

func (s *Server) handleOpLog(w http.ResponseWriter, r *http.Request) {
	limit := 50
	if l := r.URL.Query().Get("limit"); l != "" {
		n, err := strconv.Atoi(l)
		if err != nil {
			s.writeError(w, http.StatusBadRequest, "limit must be an integer")
			return
		}
		if n > 0 && n <= 1000 {
			limit = n
		}
	}
	args := jj.OpLog(limit)
	output, err := s.Runner.Run(r.Context(), args)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	entries := jj.ParseOpLog(string(output))
	s.writeJSON(w, r, http.StatusOK, entries)
}

func (s *Server) handleOpShow(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if !opIdRe.MatchString(id) {
		s.writeError(w, http.StatusBadRequest, "invalid op id")
		return
	}
	output, err := s.Runner.Run(r.Context(), jj.OpShow(id))
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]string{"output": string(output)})
}

func (s *Server) handleDiffRange(w http.ResponseWriter, r *http.Request) {
	from := r.URL.Query().Get("from")
	to := r.URL.Query().Get("to")
	if from == "" || to == "" {
		s.writeError(w, http.StatusBadRequest, "from and to are required")
		return
	}
	files := r.URL.Query()["files"] // repeated params: ?files=a&files=b
	output, err := s.Runner.Run(r.Context(), jj.DiffRange(from, to, files))
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]string{"diff": string(output)})
}

func (s *Server) handleEvolog(w http.ResponseWriter, r *http.Request) {
	revision := r.URL.Query().Get("revision")
	if revision == "" {
		s.writeError(w, http.StatusBadRequest, "revision is required")
		return
	}
	args := jj.Evolog(revision)
	output, err := s.Runner.Run(r.Context(), args)
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	entries := jj.ParseEvolog(string(output))
	s.writeJSON(w, r, http.StatusOK, entries)
}

type bookmarkRevisionRequest struct {
	Revision string `json:"revision"`
	Name     string `json:"name"`
}

func (q bookmarkRevisionRequest) operands() []string { return []string{q.Revision} }

type bookmarkNameRequest struct {
	Name string `json:"name"`
}

// bookmarkForgetRequest: include_remotes is set by the Branches view for a
// row with no local bookmark (jj.BookmarkForget).
type bookmarkForgetRequest struct {
	Name           string `json:"name"`
	IncludeRemotes bool   `json:"include_remotes"`
}

func (q bookmarkForgetRequest) validate() error {
	if q.Name == "" {
		return fmt.Errorf("name is required")
	}
	return nil
}

func (q bookmarkForgetRequest) build() (jj.CommandArgs, error) {
	return jj.BookmarkForget(q.Name, q.IncludeRemotes), nil
}

type bookmarkRemoteRequest struct {
	Name   string `json:"name"`
	Remote string `json:"remote"`
}

func (q bookmarkRemoteRequest) validate() error {
	if q.Name == "" || q.Remote == "" {
		return fmt.Errorf("name and remote are required")
	}
	return nil
}

type gitFlagsRequest struct {
	Flags []string `json:"flags,omitempty"`
}

type gitPushRequest struct {
	gitFlagsRequest
	// ExpectChangeId / ExpectCommitId (optional): @ must still be that change,
	// as for commit (checkWorkingCopy). A push that names no bookmark or
	// revision takes the bookmarks up to @, wherever @ is when jj runs.
	ExpectChangeId string `json:"expect_change_id,omitempty"`
	ExpectCommitId string `json:"expect_commit_id,omitempty"`
}

func (s *Server) handleGitPush(w http.ResponseWriter, r *http.Request) {
	var req gitPushRequest
	if err := decodeBody(w, r, &req); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := validateFlags(req.Flags, allowedGitPushFlags); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := validatePushRemotes(req.Flags); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	for _, id := range []string{req.ExpectChangeId, req.ExpectCommitId} {
		if id != "" && !expectIdRe.MatchString(id) {
			s.writeError(w, http.StatusBadRequest, "invalid precondition id")
			return
		}
	}
	if req.ExpectChangeId != "" || req.ExpectCommitId != "" {
		// Paused and detached from here on, as in streamMutationOn.
		resume := s.pauseSnapshot()
		defer resume()
		ctx, cancel := mutationContext(r)
		_, ok := s.checkWorkingCopy(ctx, w, req.ExpectChangeId, req.ExpectCommitId)
		cancel()
		if !ok {
			return
		}
	}
	if !jj.PushNamesBookmarks(req.Flags) {
		s.streamBookmarkPush(w, r, req.Flags)
		return
	}
	// A --change on a hidden commit would bring it back (jj.GitPushChanges).
	s.streamMutationOn(w, r, jj.GitPush(req.Flags...), jj.GitPushChanges(req.Flags))
}

// validatePushRemotes refuses a push to a remote whose name isn't a plain
// symbol. From jj 0.46, `git push --remote` reads a string pattern (`a|b` is
// remotes a and b), as fetch does; jj 0.40 reads a plain name and rejects
// `exact:"…"`. No argument names such a remote on both, and a wrong guess
// pushes to remotes the user didn't pick, so the push is refused instead.
func validatePushRemotes(flags []string) error {
	for i, f := range flags {
		remote, ok := strings.CutPrefix(f, "--remote=")
		if f == "--remote" && i+1 < len(flags) {
			remote, ok = flags[i+1], true
		}
		if ok && !jj.IsBareSymbol(remote) {
			return fmt.Errorf("can't push to remote %q: newer jj reads that name as a pattern, which may select other remotes. "+
				"Rename it (jj git remote rename) to letters, digits and _, joined by single . - or +", remote)
		}
	}
	return nil
}

type splitRequest struct {
	Revision string   `json:"revision"`
	Files    []string `json:"files"`
	Parallel bool     `json:"parallel"`
	// The revision's description, for the commit that keeps the listed files
	// (jj.Split). Absent = empty, as before.
	Description string `json:"description"`
}

func (q splitRequest) validate() error {
	if q.Revision == "" {
		return fmt.Errorf("revision is required")
	}
	if len(q.Files) == 0 {
		return fmt.Errorf("files is required")
	}
	return nil
}

func (q splitRequest) build() (jj.CommandArgs, error) {
	return jj.Split(q.Revision, q.Files, q.Parallel, q.Description), nil
}

func (q splitRequest) operands() []string { return []string{q.Revision} }

// hunkSpecRequest mirrors frontend's HunkSpec. The handler treats Spec as an
// opaque json.RawMessage — it's the frontend↔apply_hunks.go contract; the
// handler is just a courier. Schema changes there don't touch this file.
type hunkSpecRequest struct {
	Revision    string          `json:"revision"`
	Spec        json.RawMessage `json:"spec"`
	Description string          `json:"description"`
}

// Endpoints carrying full file content as JSON strings (split-hunks spec,
// file-write from merge/inline editors). 64MB: enough for a large repo-scale
// lock file, still bounded. decodeBody's 1MB default rejects these.
const fileContentBodyLimit = 64 << 20

func (s *Server) handleSplitHunks(w http.ResponseWriter, r *http.Request) {
	// Local-only: jj must be able to exec our binary. In SSH mode the jj
	// subprocess runs on the REMOTE host where this binary doesn't exist.
	// SelfBinary=="" covers tests and any future mode that skips os.Executable.
	if !s.hasLocalFS() || s.SelfBinary == "" {
		s.writeError(w, http.StatusNotImplemented, "hunk-level split requires local mode")
		return
	}

	var req hunkSpecRequest
	if err := decodeBodyLimit(w, r, &req, fileContentBodyLimit); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Revision == "" {
		s.writeError(w, http.StatusBadRequest, "revision is required")
		return
	}
	if len(req.Spec) == 0 {
		s.writeError(w, http.StatusBadRequest, "spec is required")
		return
	}

	// Two tempfiles: the spec (JSON, consumed by apply_hunks.go) and the
	// tool config (TOML, consumed by jj). Both in os.TempDir — jj will
	// create its OWN temp dir for $left/$right alongside these.
	// CreateTemp is 0600 since Go 1.11 (go.mod requires 1.25+) — a
	// same-user racer can still stat/read but the threat is bounded:
	// that user can run `jj` directly anyway.
	specFile, err := os.CreateTemp("", "lightjj-spec-*.json")
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, fmt.Sprintf("tempfile: %v", err))
		return
	}
	defer os.Remove(specFile.Name())
	if _, err := specFile.Write(req.Spec); err != nil {
		specFile.Close()
		s.writeError(w, http.StatusInternalServerError, fmt.Sprintf("write spec: %v", err))
		return
	}
	specFile.Close()

	configFile, err := writeHunkToolConfig(s.SelfBinary, specFile.Name())
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, fmt.Sprintf("write tool config: %v", err))
		return
	}
	defer os.Remove(configFile)

	s.runMutationOn(w, r, jj.SplitWithTool(req.Revision, configFile, req.Description), []string{req.Revision})
}

// writeHunkToolConfig emits an ephemeral merge-tools TOML definition.
// %q for the path values — Go's strconv.Quote escapes (\" \\ \n etc) are a
// subset of TOML basic-string escapes for any path that doesn't contain
// control chars (which filesystem paths don't). This avoids a TOML encoder
// dep for three lines of config.
func writeHunkToolConfig(selfBinary, specPath string) (string, error) {
	f, err := os.CreateTemp("", "lightjj-tool-*.toml")
	if err != nil {
		return "", err
	}
	defer f.Close()
	_, err = fmt.Fprintf(f,
		"[merge-tools.lightjj-hunks]\nprogram = %q\nedit-args = [%q, \"$left\", \"$right\"]\n",
		selfBinary, "--apply-hunks="+specPath)
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

func (s *Server) handleGitFetch(w http.ResponseWriter, r *http.Request) {
	var req gitFlagsRequest
	if err := decodeBody(w, r, &req); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := validateFlags(req.Flags, allowedGitFetchFlags); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.streamMutation(w, r, jj.GitFetch(req.Flags...))
}

// Whitelisted merge tools for resolve to prevent arbitrary tool execution.
var allowedResolveTools = map[string]bool{":ours": true, ":theirs": true}

type resolveRequest struct {
	Revision string `json:"revision"`
	File     string `json:"file"`
	Tool     string `json:"tool"` // ":ours" or ":theirs"
}

func (q resolveRequest) validate() error {
	if q.Revision == "" || q.File == "" || q.Tool == "" {
		return fmt.Errorf("revision, file, and tool are required")
	}
	if !allowedResolveTools[q.Tool] {
		return fmt.Errorf("tool must be :ours or :theirs")
	}
	return nil
}

func (q resolveRequest) build() (jj.CommandArgs, error) {
	return jj.Resolve(q.Revision, q.File, q.Tool), nil
}

func (q resolveRequest) operands() []string { return []string{q.Revision} }

type mergeResolveRequest struct {
	Revision string `json:"revision"`
	Path     string `json:"path"`
	Content  string `json:"content"`
	// BaseCommitId (optional): the commit the conflict was read from. The file
	// at Revision must still equal its content there (checkResolveBase).
	BaseCommitId string `json:"base_commit_id,omitempty"`
	// Side ("ours"/"theirs", optional, with no Content): resolve to that whole
	// side with jj's own `:ours`/`:theirs` instead of writing Content. jj
	// materializes a side that deleted the file like one that emptied it (no
	// lines), so an empty result can't say which; jj's tool deletes the file
	// where that side deleted it. Needs no tempfile, so it works in SSH mode.
	Side string `json:"side,omitempty"`
}

// handleMergeResolve commits MergePanel's resolved content at any mutable
// revision via `jj resolve --tool ljjcp` (cp). Local-only — the result
// tempfile must be readable by the jj subprocess; SSH 501 matches
// handleSplitHunks. A `side` request (`jj resolve --tool :ours|:theirs`) has
// no tempfile and works in either mode. Frontend keeps api.fileWrite for @ (SSH-compatible,
// handles empty content natively); this is the non-@ branch only.
// The response carries the revision's commit after the resolve as
// `commit_id`, the base for writing the same file again (as file-write's does).
func (s *Server) handleMergeResolve(w http.ResponseWriter, r *http.Request) {
	var req mergeResolveRequest
	if err := decodeBodyLimit(w, r, &req, fileContentBodyLimit); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Side == "" && (!s.hasLocalFS() || s.SelfBinary == "") {
		s.writeError(w, http.StatusNotImplemented, "merge-resolve requires local mode")
		return
	}
	if req.Revision == "" || req.Path == "" {
		s.writeError(w, http.StatusBadRequest, "revision and path are required")
		return
	}
	if req.BaseCommitId != "" && !expectIdRe.MatchString(req.BaseCommitId) {
		s.writeError(w, http.StatusBadRequest, "base_commit_id must be a commit id")
		return
	}
	if req.Side != "" && (req.Side != "ours" && req.Side != "theirs" || req.Content != "") {
		s.writeError(w, http.StatusBadRequest, `side must be "ours" or "theirs", with no content`)
		return
	}
	ctx, cancel := mutationContext(r)
	defer cancel()
	if !s.checkResolveBase(ctx, w, req.Revision, req.BaseCommitId, req.Path) {
		return
	}
	if req.Side != "" {
		s.runResolve(w, r, req, jj.Resolve(req.Revision, req.Path, ":"+req.Side))
		return
	}
	// jj rejects an empty-or-unchanged $output ("output file is either
	// unchanged or empty after editing"). $output starts empty so unchanged
	// can't happen; empty resolution is rare but valid — normalise to a single
	// newline. The @ path (api.fileWrite) handles empty natively.
	content := req.Content
	if len(content) == 0 {
		content = "\n"
	}
	f, err := os.CreateTemp("", "lightjj-resolve-*.txt")
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	resultPath := f.Name()
	defer os.Remove(resultPath)
	if _, err := f.WriteString(content); err != nil {
		f.Close()
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	f.Close()
	s.runResolve(w, r, req, jj.ResolveApply(req.Revision, s.SelfBinary, resultPath, req.Path))
}

// runResolve runs a merge-resolve's `jj resolve` and reports the revision's
// commit after it as `commit_id`.
func (s *Server) runResolve(w http.ResponseWriter, r *http.Request, req mergeResolveRequest, args jj.CommandArgs) {
	var revs []string // with a base, checkResolveBase has refused a hidden revision
	if req.BaseCommitId == "" {
		revs = []string{req.Revision}
	}
	s.runMutationReporting(w, r, args, "", s.hiddenOperands(revs), func(ctx context.Context) map[string]string {
		// A hidden commit (the divergent commit id the resolve just rewrote) is
		// no base: the client keeps the one it has.
		out, err := s.Runner.Run(ctx, jj.SnapshotIdentity(req.Revision))
		if id, ok := jj.ParseIdentity(string(out)); err == nil && ok && !id.Hidden {
			return map[string]string{"commit_id": id.CommitId}
		}
		return nil
	})
}

func (s *Server) handleAliases(w http.ResponseWriter, r *http.Request) {
	output, err := s.Runner.Run(r.Context(), jj.ConfigListAliases())
	if err != nil {
		// No aliases configured is not an error — return empty list
		s.writeJSON(w, r, http.StatusOK, []jj.Alias{})
		return
	}
	aliases := jj.ParseAliases(string(output))
	s.writeJSON(w, r, http.StatusOK, aliases)
}

type revsetSymbolsResponse struct {
	Aliases []jj.RevsetAlias `json:"aliases"`
	Tags    []string         `json:"tags"`
}

// handleRevsetSymbols feeds the filter bar's completion with the names only jj
// knows. Best-effort: a failing half comes back empty.
func (s *Server) handleRevsetSymbols(w http.ResponseWriter, r *http.Request) {
	var aliases, tags []byte
	var wg sync.WaitGroup
	wg.Go(func() { aliases, _ = s.Runner.Run(r.Context(), jj.ConfigRevsetAliases()) })
	wg.Go(func() { tags, _ = s.Runner.Run(r.Context(), jj.TagList()) })
	wg.Wait()
	s.writeJSON(w, r, http.StatusOK, revsetSymbolsResponse{
		Aliases: jj.ParseRevsetAliases(string(aliases)),
		Tags:    jj.ParseTagNames(string(tags)),
	})
}

type runAliasRequest struct {
	Name string `json:"name"`
}

func (s *Server) handleRunAlias(w http.ResponseWriter, r *http.Request) {
	var req runAliasRequest
	if err := decodeBody(w, r, &req); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Name == "" {
		s.writeError(w, http.StatusBadRequest, "name is required")
		return
	}

	// Validate alias name against actual alias list to prevent arbitrary command execution
	output, err := s.Runner.Run(r.Context(), jj.ConfigListAliases())
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "failed to list aliases")
		return
	}
	aliases := jj.ParseAliases(string(output))
	if !slices.ContainsFunc(aliases, func(a jj.Alias) bool { return a.Name == req.Name }) {
		s.writeError(w, http.StatusBadRequest, fmt.Sprintf("unknown alias: %s", req.Name))
		return
	}

	// Stream rather than buffer: aliases are user-defined and can wrap slow
	// network ops (fetch+rebase on a large repo) that outlive the 120s
	// WriteTimeout a buffered runMutation response is bound to.
	run := newAliasRun()
	s.stream(w, r, jj.RunAlias(req.Name, run.id), nil, run)
}

// --- File write handler ---

type fileWriteRequest struct {
	Path    string `json:"path"`
	Content string `json:"content"`
	// Preconditions (expect.go), all optional. ExpectChangeId: @ must still be
	// this change. ExpectCommitId: @ must still be this commit or a later
	// version of it — one copy of a divergent change, which the change id
	// can't name. BaseCommitId: the file must still equal its content there.
	ExpectChangeId string `json:"expect_change_id,omitempty"`
	ExpectCommitId string `json:"expect_commit_id,omitempty"`
	BaseCommitId   string `json:"base_commit_id,omitempty"`
}

// validateRepoRelativePath applies lexical security checks to a user-supplied
// repo-relative path: rejects null bytes, absolute paths, traversal, and
// .jj/.git. Returns the cleaned path (filepath.Clean — OS-native separators;
// callers sending to a POSIX remote must filepath.ToSlash it). What the path
// names on disk (a symlink out of the tree, another name for .git or .jj) is
// the Runner's concern — see LocalRunner.WriteFile.
func validateRepoRelativePath(p string) (cleaned string, err error) {
	if p == "" {
		return "", fmt.Errorf("path is required")
	}
	if strings.ContainsRune(p, 0) {
		return "", fmt.Errorf("invalid path")
	}
	// On Windows IsAbs is false for a rooted path (`\x`, `/x`) and a
	// drive-relative one (`C:x`); neither names a file in the repo, and over
	// SSH a rooted one reaches the POSIX remote as an absolute path.
	if filepath.IsAbs(p) || filepath.VolumeName(p) != "" || os.IsPathSeparator(p[0]) {
		return "", fmt.Errorf("absolute paths are not allowed")
	}
	cleaned = filepath.Clean(p)
	// Clean leaves a ".." only at the front, where it leaves the repository.
	// Only a whole ".." component: `..data/x` is an ordinary name.
	// (filepath.IsLocal would also refuse, on Windows, colons and names Windows
	// reserves, such as `nul` or `aux`, which a POSIX remote's repository may
	// hold; LocalRunner.WriteFile applies it to what it writes.)
	if cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path traversal is not allowed")
	}
	// Any case: macOS's and Windows' file systems ignore it by default, so
	// `.GIT/hooks/x` is `.git/hooks/x` there (and over SSH the remote may be
	// a Mac whatever this host is).
	top, _, _ := strings.Cut(cleaned, string(filepath.Separator))
	if strings.EqualFold(top, ".jj") || strings.EqualFold(top, ".git") {
		return "", fmt.Errorf("internal directories are not allowed")
	}
	return cleaned, nil
}

func (s *Server) handleFileWrite(w http.ResponseWriter, r *http.Request) {
	var req fileWriteRequest
	if err := decodeBodyLimit(w, r, &req, fileContentBodyLimit); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Lexical validation only — traversal, .jj/.git, absolute, null bytes.
	// Where the path really lands is the Runner's concern (both runners
	// compare the directories it passes by identity; SSHRunner on the
	// remote).
	// Runner.WriteFile joins against its own repo-root knowledge.
	cleaned, err := validateRepoRelativePath(req.Path)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	for _, id := range []string{req.ExpectChangeId, req.ExpectCommitId, req.BaseCommitId} {
		if id != "" && !expectIdRe.MatchString(id) {
			s.writeError(w, http.StatusBadRequest, "invalid precondition id")
			return
		}
	}

	if !takeTurn(&s.fileWriteMu, r) {
		return
	}
	defer s.fileWriteMu.Unlock()
	// The tab's own snapshot loop waits, so the snapshots on either side of
	// the write are this save's and the op-id read after it names the save's
	// operation (rememberSave).
	resume := s.pauseSnapshot()
	defer resume()
	ctx, cancel := mutationContext(r)
	defer cancel()
	before, ok := s.checkFileWrite(ctx, w, req, filepath.ToSlash(cleaned))
	if !ok {
		return
	}
	if err := s.Runner.WriteFile(ctx, cleaned, []byte(req.Content)); err != nil {
		writeJSONErrorCode(w, http.StatusInternalServerError, codeOf(err), fmt.Sprintf("failed to write %s: %v", cleaned, err))
		return
	}
	// Snapshot + refresh so the X-JJ-Op-Id header is fresh. Without this the
	// merge editor's "Save" returns a stale op-id → frontend's loadLog fetches
	// pre-write state → conflict still shows as unresolved until the periodic
	// snapshotLoop catches up (default 5s; worse in SSH where each round trip
	// is ~440ms). The watcher watches op_heads/ not the WC — it won't fire
	// until SOMETHING snapshots. Error swallowed: the write succeeded, which
	// is the primary contract; a failed snapshot just means the UI lags.
	resp := map[string]string{"output": ""}
	// Not trySnapshot: the returned commit_id must include this write.
	// The commit this write produced = the base for the client's next one.
	out, err := s.Runner.Run(ctx, jj.SnapshotIdentity("@"))
	opId := s.refreshOpId()
	if err == nil {
		if id, ok := jj.ParseIdentity(string(out)); ok {
			resp["commit_id"] = id.CommitId
			// Only a save that changed @ made an operation of its own. An
			// unchanged one (Save on a clean buffer) made none, and opId is
			// whatever came before: an outside edit's snapshot, maybe, which
			// undo must not take for the user's.
			if before.CommitId != "" && id.CommitId != before.CommitId {
				s.rememberSave(opId)
			}
		}
	}
	// Standard MutationResult envelope — see handleNavigate.
	s.writeJSON(w, r, http.StatusOK, resp)
}
