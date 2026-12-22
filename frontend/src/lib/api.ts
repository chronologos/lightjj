import { ANSWER_CUT, ApiError, CONNECTION_LOST, StreamError, answerCut, apiErrorCode, operationAnswer } from './api-error'
import { getActiveBase, setActiveBase, requestBase, requestRun, adoptRun as adoptTabRun, _resetRuns } from './tab-scope'
import { revsetQuote } from './remote-visibility'
import { REQUEST_HEADER, requestId } from './request-id'

// API client for lightjj backend

export interface GraphLine {
  gutter: string
  content?: string
  is_node?: boolean
}

export interface LogEntry {
  commit: {
    change_id: string
    commit_id: string
    change_prefix: number
    commit_prefix: number
    is_working_copy: boolean
    hidden: boolean
    immutable: boolean
    conflicted: boolean
    divergent: boolean
    /** jj's own number for this copy: `<change_id>/N` names this commit. Only on
     *  a divergent or hidden row, where the bare change_id doesn't name it.
     *  Never count rows for it: jj counts hidden and filtered-out copies too. */
    change_offset?: number
    empty: boolean
    mine: boolean
    author_email?: string
    timestamp?: string
    working_copies?: string[]
    parent_ids?: string[]
  }
  description: string
  // Local bookmarks with conflict state, by bare name (json() of a RefSymbol).
  // Before the local/remote_bookmarks template split this was a mixed array
  // with `name@remote` strings; consumers had to @-split, which broke on
  // git-created branch names containing `@`.
  bookmarks?: LocalRef[]
  remote_bookmarks?: RemoteRef[]
  graph_lines: GraphLine[]
}

export interface LocalRef {
  name: string
  /** jj's "??" — bookmark points at multiple commits, appears on each. */
  conflict?: boolean
  /** jj's "*" — bookmark differs from at least one tracked remote. */
  unsynced?: boolean
}

export interface RemoteRef {
  name: string
  remote: string
}

export type AnnotationSeverity = 'must-fix' | 'suggestion' | 'question' | 'nitpick' | 'reviewed'
export type AnnotationStatus = 'open' | 'resolved' | 'orphaned'

/** lineNum sentinel for file-level annotations (line numbers are 1-based). */
export const FILE_LEVEL = 0

export type DiffSide = 'old' | 'new'

export interface Annotation {
  id: string
  changeId: string
  filePath: string
  /** 1-based line number on `side`, or FILE_LEVEL (0) for whole-file. */
  lineNum: number
  /** Which side of the diff `lineNum` refers to. Absent = 'new' (back-compat:
   *  pre-side annotations were always new-side). 'old' = comment on a deleted
   *  line — "why was this removed?". */
  side?: DiffSide
  lineContent: string // snapshot for re-anchor after agent iterates
  comment: string
  severity: AnnotationSeverity
  createdAt: number
  createdAtCommitId: string // for evolog attribution + diffRange re-anchor
  status: AnnotationStatus
  /** Distinguishes addressed-vs-wontfix; status:'resolved' alone can't.
   *  See review.ts fromAnnotation. */
  resolution?: 'addressed' | 'wontfix'
  resolvedAtCommitId?: string
  /** Who posted this. Absent = the user ("you"). Agents POST a stable name
   *  (e.g. their harness) so CommentCard renders the ⟐ prefix and the
   *  hideAuthor filter can target them. Same contract as DocComment.author. */
  author?: string
}

// Doc-mode comment — per-filePath, range-anchored via content-addressed Anchor
// (see reanchor.ts), survives across commits. Mirrors internal/api/doc_comments.go.
export interface DocComment {
  id: string
  filePath: string
  parentId?: string
  anchor: { selection: string; contextBefore: string; contextAfter: string }
  kind: 'comment' | 'suggestion'
  body: string
  suggestion?: { replacement: string; baseVersion: number }
  resolution?: 'addressed' | 'wontfix'
  resolvedAt?: number
  author: string
  createdAt: number
}

// One commit in the divergence dataset (mutable divergent + their descendants).
// Mirrors internal/jj/divergence.go DivergenceEntry. See docs/jj-divergence.md.
export interface DivergenceEntry {
  change_id: string
  commit_id: string
  divergent: boolean
  change_offset: number | null // jj's /N for this copy; null when not divergent
  parent_commit_ids: string[]
  parent_change_ids: string[]
  parent_descriptions: string[] // each parent's first line, aligned with parent_commit_ids
  wc_reachable: boolean     // contained_in("::working_copies()") — needs tautology guard, see divergence.ts
  any_working_copy: boolean // SOME workspace's @ IS this commit (is_working_copy is this one's) — Keep holds an empty descendant up on it (buildKeepPlan)
  bookmarks: string[]
  description: string
  empty: boolean            // for descendant-confirm: empty → silent abandon, non-empty → prompt
  is_working_copy: boolean  // @ IS this commit — tautology guard for wc_reachable
}

export interface StaleImmutableGroup {
  change_id: string
  stale: { commit_id: string; description: string; local_bookmarks: string[]; remote_bookmarks: string[] }
  keeper: { commit_id: string; description: string; local_bookmarks: string[]; remote_bookmarks: string[] }
  /** stale is a leaf (no visible children). Clean up only abandons safe groups
   *  — abandoning a non-leaf rebases its descendants onto stale's PARENT, not
   *  keeper, which is the wrong destination (issue #21). */
  safe: boolean
}

// Mirrors internal/jj/commands.go ConflictEntry. One conflicted commit in the
// merge-mode queue with its conflicted-files list + N-way side counts.
export interface ConflictEntry {
  commit_id: string
  change_id: string
  description: string
  files: { path: string; sides: number }[]
}

export interface BookmarkRemote {
  remote: string
  commit_id: string
  description: string   // first line
  author_name: string   // tip commit author (whose work this branch is)
  author_email: string  // tip commit author email (filter target)
  commit_ts: number     // committer timestamp, epoch SECONDS (sort key; relative age derived via relativeTime)
  mine: boolean         // author is me → row suppresses the author label (it's just noise on your own branches)
  tracked: boolean
  // ahead = commits on remote not in local (pull needed)
  // behind = commits in local not on remote (push needed)
  // Only meaningful when tracked; zero otherwise.
  ahead: number
  behind: number
}

export interface Bookmark {
  name: string
  local?: BookmarkRemote  // undefined = remote-only OR deleted-local
  remotes?: BookmarkRemote[]
  // added_targets: "+" sides of a conflict. For non-conflict, single
  // element equal to commit_id. Source of truth for conflict resolution.
  added_targets?: string[]
  conflict: boolean
  synced: boolean
  commit_id: string  // empty when conflict
}

// Op-ID tracking: detect when jj state changes outside the UI.
// Used ONLY to trigger log/graph refresh via staleCallbacks — NOT for cache
// invalidation. Per-revision data is keyed by commit_id (content-addressed,
// self-invalidating) so op-id changes don't touch the cache at all.
//
// Callbacks receive the new op-id so consumers can model staleness as DERIVED
// state ("the op-id I rendered" vs "the op-id the backend last reported")
// instead of treating each notification as a droppable refresh-now event.
// App.svelte's staleness $effect is the canonical consumer (docs/CACHING.md
// "Staleness model").
let lastOpId: string | null = null
const staleCallbacks = new Set<(opId: string) => void>()
let refreshQueued = false

// Stale-working-copy subscribers: the stream's state event, plus the
// visibilitychange snapshot's own outcome. Callback arg = true (stale) | false
// (fresh). App wires this to a persistent warning MessageBar with an
// "Update stale" action → POST /api/workspace/update-stale.
const staleWCCallbacks = new Set<(stale: boolean) => void>()
function notifyStaleWC(stale: boolean) {
  for (const cb of staleWCCallbacks) cb(stale)
}

// Agent-driven navigate subscribers. POST /api/navigate → SSE `nav` event with
// {revset?, change_id?, file_path?, line?, comment_id?}. App can replace the
// graph filter before selecting the change. comment_id resolves to a
// {file_path, line} client-side via the annotation/doc-comment stores when
// present (the agent only knows the id).
export interface NavigatePayload { change_id?: string; file_path?: string; line?: number; comment_id?: string; revset?: string }
const navigateCallbacks = new Set<(p: NavigatePayload) => void>()
function notifyNavigate(p: NavigatePayload) {
  for (const cb of navigateCallbacks) cb(p)
}

// Human focus heartbeat. POST /api/focus on navigation so an agent polling
// GET /api/focus knows what the user is currently looking at. Best-effort
// telemetry — never load-bearing, never throws.
export interface FocusState {
  change_id?: string
  commit_id?: string
  active_view?: string
  doc_file_path?: string
  // Filter of the last successfully loaded graph ('' = default view). Lets an
  // agent confirm a revset navigate landed (a rejected revset never shows here).
  revset?: string
  // ms epoch, server-stamped. Always present in responses (Go field has no
  // omitempty); optional here only so the same type covers POST request bodies.
  updated_at?: number
}

/** Recency timestamps from the machine-state store (state.json):
 *  namespace → key → last-used ms epoch. See api.recentActions /
 *  api.saveRecentActions and recent-actions.svelte.ts. */
export type RecentActionsState = Record<string, Record<string, number>>

// Poll-failure subscribers: the error text while polling/snapshotting keeps failing
// (≥ pollFailThreshold consecutive errors that aren't stale-WC), null when healthy.
// App wires to a persistent warning MessageBar, with a "Delete git lockfile" action
// when the text mentions index.lock (the common remediation).
const pollFailCallbacks = new Set<(err: string | null) => void>()
function notifyPollFail(err: string | null) {
  for (const cb of pollFailCallbacks) cb(err)
}

// GET /tabs revision. Module-level, not per connection: every tab's stream carries the
// same number, so switching tabs is not a change.
const tabsChangedCallbacks = new Set<() => void>()
let lastTabsRev: number | undefined
/** A tab id this page used is refused (404): closed elsewhere, or from before a
 *  restart, which gives every tab but the launch tab a new id. Nothing on that
 *  tab's stream will say so. */
function tabsMayHaveChanged() {
  for (const cb of tabsChangedCallbacks) cb()
}

// A request this page sent was refused because lightjj restarted (409
// server_restarted, see RUN_HEADER). Fired only for actions the user took — not
// reads, not background writes like the focus heartbeat — so AppShell can say
// "what you just did didn't run" when the follow that comes next remounts the
// App, taking the App's own error message with it. partway: an earlier write of
// the same action went through (a Keep's rebase before its abandon was refused),
// so some of it did run.
const restartRefusedCallbacks = new Set<(partway: boolean) => void>()
function notifyRestartRefused(partway: boolean) {
  for (const cb of restartRefusedCallbacks) cb(partway)
}

/** An action the user took didn't run, or (partway) didn't finish, because
 *  lightjj restarted (its error also reaches the caller). The tab list check
 *  follows. */
export function onRestartRefused(callback: (partway: boolean) => void): () => void {
  restartRefusedCallbacks.add(callback)
  return () => { restartRefusedCallbacks.delete(callback) }
}

// Which user action a request belongs to: how many keydowns and pointerdowns the
// page had seen when the request was sent (trackUserInput). The steps of one flow
// (a Keep plan, the SSH conflict fallback's edit and write, update-all's loop)
// share a number: each step is sent in the same task as the previous one's answer
// lands, so an input can arrive only while a step is in flight, and input then
// doesn't count. (A flow that reads between two writes — add-workspace refreshes
// the list before opening the tab — counts input during that read: a refusal
// after it says "didn't run".) Nor does a modifier pressed alone (Cmd+Tab to the terminal that
// relaunches lightjj). actionWrote is the latest number a write the user made has
// gone through for: a refusal sent under that number interrupted an action that
// had already done something.
let userInputs = 0
let actionWrote = -1
let userWritesInFlight = 0

const MODIFIERS = new Set(['Shift', 'Control', 'Alt', 'Meta', 'AltGraph', 'CapsLock', 'Fn', 'OS'])

/** Counts the user's keydowns and pointerdowns (capture phase, before any handler
 *  acts on them), which tell one action's requests from the next one's. */
export function trackUserInput(): () => void {
  const input = (e: Event) => {
    if (userWritesInFlight > 0) return
    if (e instanceof KeyboardEvent && MODIFIERS.has(e.key)) return
    userInputs++
  }
  window.addEventListener('keydown', input, true)
  window.addEventListener('pointerdown', input, true)
  return () => {
    window.removeEventListener('keydown', input, true)
    window.removeEventListener('pointerdown', input, true)
  }
}

function notifyTabsRev(rev: number | undefined) {
  if (rev === undefined || rev === lastTabsRev) return
  lastTabsRev = rev
  for (const cb of tabsChangedCallbacks) cb()
}

// SSE liveness subscribers. Edge-only (mirrors watcher.go setStale) so the
// `op` event firing every few seconds doesn't churn document.title writes.
const sseStateCallbacks = new Set<(connected: boolean) => void>()
let lastSSEConnected = true
function notifySSEState(connected: boolean) {
  if (connected === lastSSEConnected) return
  lastSSEConnected = connected
  for (const cb of sseStateCallbacks) cb(connected)
}

// Per-revision cache keyed by commit_id. A commit_id is a content hash of
// tree + parents + message — if it hasn't changed, the cached diff/files/
// description are provably valid. No op-id suffix, no clear-on-mutation.
// Operations like `jj new`, `jj abandon` (leaf), `jj undo` leave existing
// commit_ids unchanged → zero cache invalidation. Only rewrites (describe,
// rebase, squash) change commit_ids, and then only for the rewritten commit
// and its descendants — the rest stay cached.
export const MAX_CACHE_SIZE = 500
const cache = new Map<string, unknown>()

// Timeouts for non-streaming requests. Reads: 30s. Mutations: 60s — actual
// jj mutations finish in <1s even on large repos; the timeout catches hangs
// (SSH stall, jj deadlock, stuck WC lock). Streaming mutations (git push/fetch)
// go through streamPost, NOT request(), and are unbounded by design.
const READ_TIMEOUT_MS = 30_000
const MUTATION_TIMEOUT_MS = 60_000

/** Subscribe to op-id changes (jj state advanced — by this tab, another tab,
 *  or an external CLI/agent). The callback receives the latest op-id; store it
 *  in reactive state and DERIVE staleness from it rather than refreshing
 *  inside the callback — callbacks coalesce per tick and a refresh suppressed
 *  at callback time would otherwise be lost. */
export function onStale(callback: (opId: string) => void): () => void {
  staleCallbacks.add(callback)
  return () => { staleCallbacks.delete(callback) }
}

/** Subscribe to agent-driven navigate hints (POST /api/navigate → SSE). */
export function onNavigate(callback: (p: NavigatePayload) => void): () => void {
  navigateCallbacks.add(callback)
  return () => { navigateCallbacks.delete(callback) }
}

/** Subscribe to workspace-stale state changes (true=stale, false=recovered). */
export function onStaleWC(callback: (stale: boolean) => void): () => void {
  staleWCCallbacks.add(callback)
  return () => { staleWCCallbacks.delete(callback) }
}

/** GET /tabs may have changed: a tab opened, closed, renamed, went stale or
 *  recovered — including tabs this window has no stream for. */
export function onTabsChanged(callback: () => void): () => void {
  tabsChangedCallbacks.add(callback)
  return () => { tabsChangedCallbacks.delete(callback) }
}

/**
 * Subscribe to persistent poll/snapshot-failure state (string=failing with
 * that error text, null=recovered). Surfaces as a MessageBar warning that
 * auto-clears on recovery — the UI should NOT persist the error after null.
 */
export function onPollFail(callback: (err: string | null) => void): () => void {
  pollFailCallbacks.add(callback)
  return () => { pollFailCallbacks.delete(callback) }
}

/**
 * Subscribe to SSE connection state (true=connected, false=server unreachable).
 * Pushes current state immediately — module-level lastSSEConnected survives the
 * per-tab {#key} remount, so a fresh App's $state(true) would otherwise miss
 * a pre-existing disconnect (edge-dedup swallows the next false).
 */
export function onSSEState(callback: (connected: boolean) => void): () => void {
  sseStateCallbacks.add(callback)
  callback(lastSSEConnected)
  return () => { sseStateCallbacks.delete(callback) }
}

// Per-repo session memos — cleared by both setActiveTab (different repo) and
// clearAllCaches (hard refresh). Single function so adding a memo touches one place.
function clearSessionMemos(): void {
  _remotes = undefined
  _aliases = undefined
  _info = undefined
}

/** Hard refresh: clear the cache. Use for explicit user-triggered refresh. */
export function clearAllCaches(): void {
  cache.clear()
  clearSessionMemos()
}

// --- Multi-tab routing ---
// Each tab is a full Server mounted at /tab/{id}/ on the backend. The base
// (tab-scope.ts; multi-request flows pin it with bindTab) is prepended to every api.* request. The commit_id-keyed cache above is
// GLOBAL — commit_id is a SHA-256 content hash, collision across repos is
// cryptographically negligible, so switching back to a tab serves cached
// diffs instantly. Only the per-repo session memos (remotes/aliases/info)
// need clearing on switch.
//
// Default '/tab/0': the backend always mounts the startup repo as tab 0.
// This must be set before any module-level fetch fires (config.svelte.ts
// is exempt — it uses raw fetch('/api/config') which TabManager routes
// at the top level, no prefix needed).

// Absolute base URL for the active tab's API — what an external agent should
// hit. window.location.origin is correct in production (frontend is served
// from the API port) and in dev (Vite proxies /tab/* through). For a forwarded
// port the user copies what they see, which is the forwarded address.
export function agentBaseURL(): string {
  return window.location.origin + getActiveBase()
}

export interface TabInfo {
  id: string
  kind: string
  name: string
  path: string
  /** Primary-workspace root — the tab-grouping key. Empty when unresolvable
   *  (SSH mode, tests) → tab renders solo. See Server.repoRoot(). */
  repoRoot?: string
  /** jj workspace name ("default", "feature-x"). Empty when unresolved. */
  wsName?: string
  /** Live working-copy staleness from this tab's Watcher.snapshotLoop. */
  stale?: boolean
  /** The `--remote` host the session serves (user@host); absent locally. */
  host?: string
}

export function setActiveTab(id: string): void {
  setActiveBase('/tab/' + id)
  // The commit_id cache is NOT cleared (globally safe, see above); only
  // per-repo memos. lastOpId reset: tab B's first response sets it cleanly
  // (changed=false when prior is null). Without this, B's op-id ≠ A's
  // lastOpId → spurious onStale. Late responses from A can't reseed it:
  // op-ids are only ingested from the active tab (request()).
  clearSessionMemos()
  lastOpId = null
}

// Per-tab routing: /api/* is the only namespace Server.Mux owns, so that
// prefix is the discriminant. Host-level calls (/tabs) pass through.
// config.svelte.ts's /api/config never reaches here — it uses raw fetch()
// (TabManager routes /api/config at the top level for it); requests that DO
// pass through here get prefixed, which also works (Server.Mux has the route
// too). The prefix check is for /tabs, not /api/config.
function tabScoped(url: string): string {
  return url.startsWith('/api/') ? requestBase() + url : url
}

// The server's run token (tabs.go RunHeader). GET /tabs carries it; every request
// sends back the token of the tab list the page holds (tab-scope.ts requestRun),
// and the server refuses another run's with 409 server_restarted.
const RUN_HEADER = 'X-Lightjj-Run'

export interface TabList {
  tabs: TabInfo[]
  /** The server run the list is from; null from a server without run tokens. */
  run: string | null
}

// Tab-management calls hit /tabs (no basePath — they're host-level).
export async function listTabs(): Promise<TabList> {
  let run: string | null = null
  const tabs = await request<TabInfo[]>('/tabs', undefined, { onResponse: res => { run = res.headers.get(RUN_HEADER) } })
  return { tabs, run }
}

/** The tab list the page now acts on (AppShell's applyTabs): from here on every
 *  request carries its run's token. whereById: each tab's tabWhere (tab-groups.ts).
 *  True when the list is from another run than the one the page held. */
export const adoptRun = (run: string | null, whereById: ReadonlyMap<string, string>): boolean =>
  adoptTabRun(run, whereById)

/** The run token the server wrote into the page (internal/api/frontend.go), so the
 *  page sends one from its first request, list or no list. Null in Vite's dev
 *  server and from a server that doesn't write it. */
export function servedRun(): string | null {
  return document.querySelector<HTMLMetaElement>('meta[name="lightjj-run"]')?.content || null
}
export const openTab = (path: string) =>
  request<TabInfo>('/tabs', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ path }),
  })
export const closeTab = (id: string) =>
  request<void>('/tabs/' + id, { method: 'DELETE' })

// Tab-TARGETED workspace calls — address a SPECIFIC tab's Server, not the active
// one. AppShell needs per-repo workspace info for background tabs (the `◇N` tab
// icon) and must run add/recover against the repo the menu was opened on, not
// wherever basePath currently points. The `/tab/{id}/api/…` URL doesn't start
// with `/api/`, so tabScoped() leaves it as-is instead of prepending the active
// tab's base. Their op-ids are ignored unless that tab is the active one.
const tabURL = (id: string, apiPath: string) => '/tab/' + id + apiPath
export const workspacesForTab = (id: string) =>
  request<WorkspacesResponse>(tabURL(id, '/api/workspaces'))
export const workspaceAddForTab = (id: string, name: string, revision?: string) =>
  post<MutationResult>(tabURL(id, '/api/workspace/add'), revision ? { name, revision } : { name })
export const workspaceUpdateStaleForTab = (id: string) =>
  post<MutationResult>(tabURL(id, '/api/workspace/update-stale'), {})
export const updateStaleWorkspaceForTab = (id: string, name: string) =>
  post<MutationResult>(tabURL(id, '/api/workspace/update-stale-other'), { name })

// notifyOpId is the single op-id ingestion point. Called by both the HTTP
// header path (trackOpId) and the SSE push path (wireAutoRefresh). The lastOpId
// comparison deduplicates across sources: a UI-initiated mutation fires the
// header first, then the SSE event arrives ~150ms later with the same op-id
// and is a no-op. Fires staleCallbacks to trigger loadLog() — the cache is
// NOT touched (commit_id-keyed entries stay valid across op-id changes).
function notifyOpId(opId: string) {
  if (!opId) return
  const changed = lastOpId !== null && opId !== lastOpId
  lastOpId = opId
  if (!changed) return

  // The op-id advanced: drop the aliases/remotes session memos so the next
  // consumer refetches. They're memoized as "session-stable", but a CLI
  // `jj config set` (aliases) or `git remote add` (remotes) followed by any
  // operation invalidates that assumption; bounded staleness beats forever-
  // staleness. _info is deliberately NOT cleared — repo identity / SSH mode
  // can't change for a running server.
  _remotes = undefined
  _aliases = undefined

  if (staleCallbacks.size > 0 && !refreshQueued) {
    refreshQueued = true
    // Deduplicates within a single tick; resets after callbacks fire.
    // Callbacks get the LATEST op-id known at fire time — a burst of
    // notifications within one tick coalesces to the newest.
    queueMicrotask(() => {
      refreshQueued = false
      const op = lastOpId
      if (!op) return // tab switched between queue and fire — new tab reseeds
      for (const cb of [...staleCallbacks]) cb(op)
    })
  }
}

/** Was `fullUrl` sent to the tab the user is looking at? Another tab's op-id
 *  belongs to another repo and must not mark this one stale. */
const fromActiveTab = (fullUrl: string) => fullUrl.startsWith(getActiveBase() + '/')

function trackOpId(res: Response) {
  // Track op-id even on error responses — a failed mutation may still advance the op-id
  const opId = res.headers.get('X-JJ-Op-Id')
  if (opId) notifyOpId(opId)
}

// wireAutoRefresh sets up both auto-refresh sources:
//   1. SSE (/api/events) — server pushes op-id on fsnotify/inotifywait events
//   2. visibilitychange → POST /api/snapshot — fires on tab focus so users
//      don't wait up to 5s for the server loop after editing elsewhere
// Both feed notifyOpId → onStale. Works in SSH mode: SSE may close (no watcher)
// but the snapshot response's X-JJ-Op-Id header still carries refresh.
// Returns a cleanup fn that tears down both.
//
// SSE reconnects on backend restart using an everSawEvent heuristic: handleEvents
// sends the current state immediately on connect, so if we NEVER got one → watcher is absent (--no-watch or 204).
// CLOSED-after-events → transient (backend restart), reconnect with backoff.
export function wireAutoRefresh(): () => void {
  let es: EventSource | null = null
  let reconnectTimer: number | undefined
  let backoff = 1000
  let stopped = false
  let everSawEvent = false
  let closesWithoutEvent = 0

  function connect() {
    if (stopped) return
    let sawEventThisConn = false
    es = new EventSource(tabScoped('/api/events'))

    es.addEventListener('open', () => { backoff = 1000 })

    // Any event proves the watcher is alive — handleEventsDisabled returns 204.
    const mark = () => {
      everSawEvent = true
      sawEventThisConn = true
      closesWithoutEvent = 0
      notifySSEState(true)
    }
    // Always the whole state (watcher.go watchState): sent on connect and whenever
    // any of it changes. Subscribers hear only about the parts that differ.
    let last: { op_id: string; stale: boolean; poll_error: string; tabs_rev?: number } | null = null
    es.addEventListener('state', (ev) => {
      mark()
      let s: NonNullable<typeof last>
      try { s = JSON.parse(ev.data) } catch { return /* malformed event — ignore */ }
      notifyOpId(s.op_id)
      if (s.stale !== last?.stale) notifyStaleWC(s.stale)
      if (s.poll_error !== last?.poll_error) notifyPollFail(s.poll_error || null)
      notifyTabsRev(s.tabs_rev)
      last = s
    })
    es.addEventListener('nav', (ev) => {
      mark()
      try { notifyNavigate(JSON.parse(ev.data) as NavigatePayload) }
      catch { /* malformed — ignore */ }
    })

    // Network drop → readyState CONNECTING (browser retries automatically).
    // Non-200 response (including 204 from handleEventsDisabled — spec is
    // exact-match "status is not 200") → readyState CLOSED.
    es.addEventListener('error', () => {
      if (stopped) return
      // Any error (including CONNECTING auto-retry) means the server isn't
      // responding right now; mark() flips this back on the next event.
      notifySSEState(false)
      if (es?.readyState !== EventSource.CLOSED) return
      es.close()
      es = null
      if (!sawEventThisConn) closesWithoutEvent++
      // Refused after it had served events: the tab is gone — closed elsewhere, or
      // lightjj restarted and gave its tabs new ids. Its id has no state event to
      // carry the news, so prompt the tab list check here.
      if (everSawEvent && !sawEventThisConn) tabsMayHaveChanged()
      // handleEvents sends the state immediately on connect. Never seeing it means
      // the watcher isn't wired. `everSawEvent` covers first-connect; the counter
      // covers backend-restarted-with-watcher-disabled (3 consecutive 204s).
      if (!everSawEvent || closesWithoutEvent >= 3) {
        console.warn('lightjj: SSE auto-refresh unavailable (watcher disabled)')
        return
      }
      reconnectTimer = window.setTimeout(connect, backoff)
      backoff = Math.min(backoff * 2, 30_000)
    })
  }

  connect()

  // In-flight flag: rapid alt-tabbing shouldn't stack requests. In SSH mode
  // each snapshot is two round trips (util snapshot + op log ≈ 880ms) — N
  // concurrent calls is N× SSH traffic, most of it redundant.
  let snapshotInFlight = false
  const onVisible = () => {
    if (document.visibilityState !== 'visible' || snapshotInFlight) return
    snapshotInFlight = true
    // Background: a refusal after a restart is no news to the user.
    post<MutationResult>('/api/snapshot', {}, undefined, { background: true })
      .then(() => notifyStaleWC(false))
      .catch((e) => {
        // WC lock contention expected; next tick catches up. But stale-WC is
        // user-actionable — surface it. SSH mode has no server-side snapshot
        // loop so this visibilitychange error path IS the detection mechanism.
        // Mirrors isStaleWCError server-side: both WorkingCopyStale and
        // ObjectNotFound (WC-op-GC'd) jj errors share the update-stale hint.
        if (e instanceof Error && (
          e.message.includes('working copy is stale') ||
          e.message.includes("Could not read working copy's operation")
        )) {
          notifyStaleWC(true)
        }
      })
      .finally(() => { snapshotInFlight = false })
  }
  document.addEventListener('visibilitychange', onVisible)

  return () => {
    stopped = true
    clearTimeout(reconnectTimer)
    es?.close()
    document.removeEventListener('visibilitychange', onVisible)
  }
}

interface RequestOpts {
  /** Not something the user did (the focus heartbeat, the focus snapshot): a
   *  refusal after a restart is no news to them. */
  background?: boolean
  onResponse?: (res: Response) => void
  /** A write that may be sent twice: the server accepts it when what it writes is
   *  already there, and still refuses it over anything else (file-write and
   *  describe with a base_commit_id). An answer cut short, or a connection lost
   *  before one, is then settled by sending it once more, instead of leaving the
   *  user to find out whether it was saved. Only a success settles it: refused
   *  the second time, the first may still have been saved, before whatever the
   *  second was refused for. */
  again?: boolean
  /** This is that second time (request): its refusal isn't the action's. */
  second?: boolean
}

/** Adds the headers every request carries: the run token (RUN_HEADER), and on
 *  anything but a read an id of its own (REQUEST_HEADER), under which the server
 *  runs it once however often it arrives. Reads tab-scope's requestRun, so call it
 *  synchronously, beside tabScoped, and once for a request that may be sent again:
 *  each try carries the same id. */
function stamped(init: RequestInit | undefined): RequestInit | undefined {
  const run = requestRun()
  const isRead = !init?.method || init.method === 'GET'
  if (run === null && isRead) return init
  return { ...init, headers: {
    ...(init?.headers as Record<string, string> | undefined),
    ...(run === null ? {} : { [RUN_HEADER]: run }),
    ...(isRead ? {} : { [REQUEST_HEADER]: requestId() }),
  } }
}

/** lightjj restarted since this page loaded its tab list: the request didn't run.
 *  Asks for the tab list (the page follows its workspace) and tells AppShell when
 *  it was something the user did, and whether that action had already written
 *  something (action: userInputs when the request was sent). */
function restartRefused(code: string | undefined, isRead: boolean, action: number, opts?: RequestOpts): void {
  if (code !== 'server_restarted') return
  if (!isRead && !opts?.background && !opts?.second) notifyRestartRefused(actionWrote === action)
  tabsMayHaveChanged()
}

/** A write the user made went through (sent under `action`). */
function wrote(isRead: boolean, action: number, opts?: RequestOpts): void {
  if (!isRead && !opts?.background) actionWrote = Math.max(actionWrote, action)
}

/** A write the user made is on its way (until `done`): input meanwhile belongs to
 *  the action it is a step of (userInputs). */
function userWriteSent(isRead: boolean, opts?: RequestOpts): () => void {
  if (isRead || opts?.background) return () => {}
  userWritesInFlight++
  let done = false
  return () => { if (!done) { done = true; userWritesInFlight-- } }
}

async function request<T>(url: string, init?: RequestInit, opts?: RequestOpts): Promise<T> {
  // Before the first await: both attempts go to the same tab, for the same action.
  const full = tabScoped(url)
  const action = userInputs
  init = stamped(init)
  if (!opts?.again) return send<T>(full, init, action, opts)
  try {
    return operationAnswer(await send<T>(full, init, action, opts))
  } catch (e) {
    // Not after a timeout: the server is stuck, and the user has waited enough.
    if (apiErrorCode(e) !== ANSWER_CUT || (e as ApiError).status === 408) throw e
    return send<T>(full, init, action, { ...opts, second: true }).then(operationAnswer).catch(() => { throw e })
  }
}

async function send<T>(full: string, init: RequestInit | undefined, action: number, opts?: RequestOpts): Promise<T> {
  // All non-streaming requests get a timeout. Streaming (gitPush/gitFetch)
  // bypasses this function entirely so "push can take minutes" is handled
  // structurally, not by special-casing POST here. DELETE counts as a
  // mutation (60s) — closeTab/annotations.remove previously had NO timeout;
  // now they have the same hang-protection as POST.
  const isRead = !init?.method || init.method === 'GET'
  let signal = init?.signal
  let timeoutId: ReturnType<typeof setTimeout> | undefined
  if (!signal) {
    const controller = new AbortController()
    signal = controller.signal
    timeoutId = setTimeout(() => controller.abort(), isRead ? READ_TIMEOUT_MS : MUTATION_TIMEOUT_MS)
  }
  const settled = userWriteSent(isRead, opts)
  let answered = false

  try {
    const res = await fetch(full, signal ? { ...init, signal } : init)
    answered = true
    if (timeoutId !== undefined) clearTimeout(timeoutId) // disarm after headers arrive
    if (fromActiveTab(full)) trackOpId(res)
    opts?.onResponse?.(res)
    if (!res.ok) {
      if (res.status === 404 && full.startsWith('/tab/')) tabsMayHaveChanged()
      // Parse error body defensively — non-JSON bodies (Go panic, proxy error)
      // should surface the HTTP status, not a JSON parse error.
      const data = await res.json().catch(() => null) as { error?: string; code?: string } | null
      if (res.status === 409) restartRefused(data?.code, isRead, action, opts)
      // The server's text says that "this" didn't run. Said of a reload, after a
      // save whose answer was lost, it would read as the save.
      const error = isRead && data?.code === 'server_restarted' ? "lightjj restarted, so the page couldn't reload: try again" : data?.error
      throw new ApiError(error || `HTTP ${res.status}: ${res.statusText}`, res.status, data?.code)
    }
    wrote(isRead, action, opts)
    // DELETE handlers may return 200 with empty body (e.g., /api/annotations).
    // res.json() on a 0-byte body throws SyntaxError → every request<void>()
    // silently failed. Check Content-Length first (Go's WriteHeader sets it
    // to 0 for body-less responses); fall back to graceful catch if unset.
    // Only a write's answer may be missing. Every read has one, so a read whose
    // body can't be parsed was cut short: an error, never an `undefined` that a
    // caller takes for the value and cachedRequest keeps for every later try.
    const len = res.headers.get('Content-Length')
    if (len === '0' && !isRead) return undefined as T
    return await res.json().catch(() => {
      if (isRead) throw new Error('The answer was cut short')
    }) as T
  } catch (e) {
    if (timeoutId !== undefined) clearTimeout(timeoutId)
    if (e instanceof DOMException && e.name === 'AbortError') {
      // Mutation timeout: the jj command may have completed server-side
      // before response delivery stalled (esp. SSH). The SSE watcher will
      // still fire the op-id update → log refresh picks it up. Tell the
      // user to check rather than assume the operation failed.
      throw isRead ? new Error('Request timed out') : answerCut('Request timed out', 408)
    }
    // fetch rejected ("Failed to fetch"): the browser doesn't say whether the
    // request got there before the connection went, so neither can we.
    if (!isRead && !answered) throw answerCut(CONNECTION_LOST, 0)
    throw e
  } finally {
    settled()
  }
}

export interface FileWriteGuard { expectChangeId?: string; expectCommitId?: string; baseCommitId?: string }

/** Which change @ must still be, for a command that acts on whatever @ is
 *  (commit, a push that names nothing). */
type WorkingCopyAt = Pick<FileWriteGuard, 'expectChangeId' | 'expectCommitId'>

/** "These revisions must still be these commits": rev → commit_id. The server
 *  snapshots, checks, and 409s (code revision_changed) before mutating. */
export type Expect = Record<string, string>

function post<T>(url: string, body: unknown, expect?: Expect, opts?: RequestOpts): Promise<T> {
  const pairs = Object.entries(expect ?? {}).map(([rev, commitId]) => `${rev}=${commitId}`)
  return request<T>(url, {
    method: 'POST',
    headers: {
      'Content-Type': 'application/json',
      ...(pairs.length > 0 ? { 'X-JJ-Expect': pairs.join(',') } : {}),
    },
    body: JSON.stringify(body),
  }, opts)
}

/** Consumes an NDJSON stream from streamMutation: `{"line":...}` progress
 *  lines until `{"done":true, output|error}`. onLine fires per progress line
 *  as it arrives (live status-bar update). Resolves/rejects on the terminal
 *  message — same `{output}` shape as runMutation so callers stay unchanged.
 *  what names the command in the error (StreamError). onStart gets the id of
 *  a command that can be cancelled (`{"run":id}`, before any line). A stream
 *  that never begins, or ends before the terminal message, is an ANSWER_CUT:
 *  the server lets the command run on, so it may even still be running. */
async function streamPost(
  what: string,
  url: string,
  body: unknown,
  onLine: (line: string) => void,
  onStart?: (run: string) => void,
): Promise<MutationResult> {
  const full = tabScoped(url)
  const action = userInputs
  const lost = (why: string, status: number) => answerCut(`${what}: ${why}`, status, 'still be running or have completed')
  // Not counted in flight (userWriteSent): every stream is an action of one step,
  // and what the user does during a push that takes minutes is another action.
  const res = await fetch(full, stamped({
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(body),
  })).catch(() => { throw lost(CONNECTION_LOST.toLowerCase(), 0) })
  if (!res.ok) {
    // Pre-stream rejection (400 validation) — still JSON, not NDJSON.
    const data = await res.json().catch(() => null) as { error?: string; code?: string } | null
    if (res.status === 409) restartRefused(data?.code, false, action)
    throw new ApiError(data?.error || `HTTP ${res.status}`, res.status, data?.code)
  }
  wrote(false, action) // the server runs it once the stream starts
  if (!res.body) throw new Error('no response body')

  const reader = res.body.pipeThrough(new TextDecoderStream()).getReader()
  let buf = ''
  try {
    for (;;) {
      const { done, value } = await reader.read().catch(() => { throw lost('the answer was cut short', 200) })
      if (done) break
      buf += value
      let nl: number
      while ((nl = buf.indexOf('\n')) >= 0) {
        const raw = buf.slice(0, nl)
        buf = buf.slice(nl + 1)
        if (!raw) continue
        const msg = JSON.parse(raw)
        if (msg.done) {
          // In-band op-id (header slot was already flushed) — restores SSE
          // dedup parity with runMutation so the watcher's broadcast doesn't
          // fire a redundant loadLog().
          if (msg.op_id && fromActiveTab(full)) notifyOpId(msg.op_id)
          if (msg.error) throw new StreamError(what, msg.error, msg.code)
          return { output: msg.output ?? '', warnings: msg.warnings }
        }
        if (msg.run !== undefined) onStart?.(msg.run)
        if (msg.line !== undefined) onLine(msg.line)
      }
    }
  } finally {
    // cancel() propagates through TextDecoderStream to abort the fetch body
    // source → server's r.Context() cancels → the handler stops writing, and jj,
    // detached from the request (streamContext), runs on to its end. On the
    // happy path (return/throw after msg.done) the stream is drained and
    // cancel is a no-op. releaseLock() alone would leak: WriteTimeout is
    // disabled server-side, so after a throw mid-stream the handler would block
    // writing to a body nobody reads, and jj behind it on a full pipe.
    reader.cancel().catch(() => {})
  }
  throw lost('the answer was cut short', 200)
}

async function cachedRequest<T>(cacheId: string, url: string): Promise<T>
/** `keep` picks the part of the answer to cache and return. */
async function cachedRequest<R, T>(cacheId: string, url: string, keep: (answer: R) => T): Promise<T>
async function cachedRequest<T>(cacheId: string, url: string, keep = (answer: T) => answer): Promise<T> {
  if (cache.has(cacheId)) {
    // LRU bump: delete + re-insert moves entry to newest position.
    const v = cache.get(cacheId) as T
    cache.delete(cacheId)
    cache.set(cacheId, v)
    return v
  }
  return inFlight(url, async () => {
    // A cut-short answer throws here: cached, it would fail every later try too.
    const result = keep(await request<T>(url))
    storeInCache(cacheId, result)
    return result
  })
}

// Cacheable requests under way, by full URL: navigating onto a revision that is being
// prefetched joins that request instead of starting a second one.
const pending = new Map<string, Promise<unknown>>()
function inFlight<T>(url: string, start: () => Promise<T>): Promise<T> {
  const key = tabScoped(url)
  const running = pending.get(key)
  if (running) return running as Promise<T>
  // Delete only our own entry: after a reset (tests) a newer request for the
  // same URL may hold the key by the time this one settles.
  const p: Promise<T> = start().finally(() => { if (pending.get(key) === p) pending.delete(key) })
  pending.set(key, p)
  return p
}

// storeInCache is the single cache-write path. Used by cachedRequest() and by
// fetchRevisionMeta() to seed individual cache keys from one response. No
// concurrency guard needed — commit_id is immutable by construction, so a
// value fetched for commit_id X is valid regardless of what op-id advances
// happened during the fetch.
function storeInCache(cacheId: string, result: unknown) {
  // Delete-first: Map.set on an existing key does NOT reorder. Without the
  // delete, a re-write at capacity would evict the oldest entry even though
  // this key was already present — wasting a slot and killing a fresher entry.
  cache.delete(cacheId)
  cache.set(cacheId, result)
  if (cache.size > MAX_CACHE_SIZE) {
    cache.delete(cache.keys().next().value!)
  }
}

/** Read cached diff/files/description synchronously. Returns null if any key
 *  is missing. Used by selectRevision to set loader values in the SAME tick
 *  as selectedIndex — Svelte batches both into one render, eliminating the
 *  stale-content flash that setTimeout(0) deferral would cause. */
export function getCached(commitId: string): { diff: string; files: FileChange[]; description: string } | null {
  const d = cache.get(`diff:${commitId}`) as { diff: string } | undefined
  const f = cache.get(`files:${commitId}`) as FileChange[] | undefined
  const desc = cache.get(`desc:${commitId}`) as { description: string } | undefined
  if (!d || !f || !desc) return null
  // LRU bump — actively navigating to a revision is the strongest recency
  // signal. storeInCache does delete+reinsert, matching cachedRequest.
  storeInCache(`diff:${commitId}`, d)
  storeInCache(`files:${commitId}`, f)
  storeInCache(`desc:${commitId}`, desc)
  return { diff: d.diff, files: f, description: desc.description }
}

/** Boolean check — direct Map.has() lookups. Used by prefetchRevision to skip
 *  fetches. NOT getCached() — that does 3 LRU bumps
 *  (delete+reinsert) which is waste when the caller only wants a boolean. */
export function isCached(commitId: string): boolean {
  return cache.has(`diff:${commitId}`) && cache.has(`files:${commitId}`) && cache.has(`desc:${commitId}`)
}

/** Meta-only endpoint (files + description, NO diff) — seeds two cache keys.
 *  For progressive rendering: loadDiffAndFiles fires this plus diff.load() in
 *  parallel; meta resolves ~20ms → header + file list render; diff fills in. */
export async function fetchRevisionMeta(commitId: string): Promise<void> {
  if (cache.has(`files:${commitId}`) && cache.has(`desc:${commitId}`)) return
  const url = `/api/revision-meta?revision=${encodeURIComponent(commitId)}&immutable=1`
  return inFlight(url, async () => {
    const result = await request<{ files: FileChange[]; description: string }>(url)
    storeInCache(`files:${commitId}`, result.files)
    storeInCache(`desc:${commitId}`, { description: result.description })
  })
}

/** Warm the cache for a revision's diff/files/description without applying
 *  results to UI state. Fire-and-forget: errors are invisible, the real
 *  navigation will retry. */
export function prefetchRevision(commitId: string): void {
  if (isCached(commitId)) return
  api.diff(commitId).catch(() => {})
  fetchRevisionMeta(commitId).catch(() => {})
}

// Session-stable data — remotes/aliases don't change mid-session unless the
// user edits jj config externally. Cleared by clearAllCaches() (hard refresh),
// setActiveTab() (different repo), and notifyOpId() on op-id change (an
// external operation may follow a config/remote edit — see notifyOpId).
let _remotes: Promise<RemotesResponse> | undefined
let _aliases: Promise<Alias[]> | undefined
let _info: Promise<InfoResponse> | undefined

export interface RemotesResponse {
  remotes: string[]
  /** "owner/repo" of the GitHub remote; '' = none. */
  github_repo: string
  /** Which forge hosts the repo; '' = none recognized (hides Create-PR). */
  forge: Forge | ''
  /** Web page, on that forge, of the repository PRs go to; '' = none. */
  repo_url: string
  /** Remote name → web page of its repository, for the remotes on that forge.
   *  Differs from repo_url for a fork (prHeadRepo, bookmark-sync.ts). */
  repo_urls: Record<string, string>
}

export type Forge = 'github' | 'gitlab'

export interface InfoResponse {
  hostname: string
  repo_path: string
  ssh_mode: boolean
  default_remote: string
  log_revset: string  // user's revsets.log config; empty = jj's built-in default
  jj_version: string  // `jj --version` output, e.g. "jj 0.39.0"; empty on failure
  jj_too_old?: boolean  // older than min_jj_version; false when unparseable (dev build)
  min_jj_version?: string
  watchman_snapshot_trigger: boolean  // jj config fsmonitor.watchman.register-snapshot-trigger
}

export interface FileChange {
  type: string
  path: string
  additions: number
  deletions: number
  conflict: boolean
  conflict_sides: number // 2 for 2-sided, 3+ for N-way. 0 if unknown.
  /** The paths it was renamed from, where the rename deletes them. Absent for
   *  any other file; several when several revisions each renamed one to it. */
  renamed_from?: string[]
}

export const FILE_TYPE_LABELS: Record<string, string> = { A: 'Added', D: 'Deleted', M: 'Modified', R: 'Renamed', C: 'Copied' }

/** One child of a directory in a revision's FULL tree (GET /api/file-tree).
 *  `dir` rows are synthesized server-side; the rest are jj's file_type(). */
export type TreeEntryType = 'dir' | 'file' | 'symlink' | 'git-submodule' | 'conflict'
export interface TreeEntry {
  name: string
  path: string
  type: TreeEntryType
  executable?: boolean
  /** dirs only: files beneath (recursive). */
  files?: number
}
export interface FileTreeResponse {
  commit_id: string
  dir: string
  entries: TreeEntry[]
  /** Children beyond the server's per-directory cap (reachable via search). */
  omitted?: number
  total_files: number
  /** The whole listing hit the server's file cap (lexicographic prefix kept). */
  truncated: boolean
}
export interface FileTreeSearchResponse {
  commit_id: string
  matches: { path: string; type: TreeEntryType; executable?: boolean }[]
  /** All matches, before the limit. */
  total: number
  truncated: boolean
}

export const IMAGE_RE = /\.(png|jpe?g|gif|webp|svg|bmp|ico|avif)$/i

export interface OpEntry {
  id: string
  description: string
  time: string
  is_current: boolean
}

export interface EvologEntry {
  commit_id: string
  time: string
  operation: string
  predecessor_ids: string[]
  /** Rebase-safe inter_diff (git format) — computed server-side via the
   *  CommitEvolutionEntry.inter_diff() template method. Empty string for
   *  metadata-only operations (describe, no-content rebase). */
  diff: string
}

export interface Workspace {
  name: string
  change_id: string
  commit_id: string
  path?: string
}

export interface WorkspacesResponse {
  current: string
  workspaces: Workspace[]
}

export interface Alias {
  name: string
  command: string[]
  doc?: string // optional description from a table-form `{ definition, doc }` alias
}

/** Names the revset filter can complete that only jj knows. */
export interface RevsetSymbols {
  aliases: { name: string; definition: string; doc?: string }[]
  tags: string[]
}

export interface PullRequest {
  forge: Forge
  bookmark: string
  url: string
  number: number
  is_draft: boolean
  /** Authored by the gh/glab-authenticated user. Aggregates ("PRs" chip count +
   *  revset, palette entry) count only these; per-bookmark badges and
   *  Create-PR eligibility use every entry (a colleague's open PR on a branch
   *  you have locally still badges, and still suppresses "Create PR…" unless the
   *  branch is in your fork: canCreatePR). */
  mine: boolean
  /** Forge login of the author; surfaced on non-mine badges ("by bob"). */
  author?: string
  /** Kept from an earlier listing: gh/glab failed the last time it was asked. */
  stale?: boolean
}

/** What the forge calls it. */
export const prNoun = (forge: Forge | '') => forge === 'gitlab' ? 'MR' : 'PR'

/** "#12" (GitHub) / "!12" (GitLab). */
export const prRef = (pr: PullRequest) => `${pr.forge === 'gitlab' ? '!' : '#'}${pr.number}`

/** Tooltip/label prefix for a PR: "Draft PR #7 by bob" / "MR !12". Non-mine
 *  PRs name their author so a colleague's badge is visibly not yours; stale
 *  ones say so. */
export function prLabel(pr: PullRequest): string {
  return `${pr.is_draft ? 'Draft ' : ''}${prNoun(pr.forge)} ${prRef(pr)}${!pr.mine && pr.author ? ` by ${pr.author}` : ''}${pr.stale ? ' (may be out of date)' : ''}`
}

export interface SymbolHit {
  file: string
  line: number
  /** Matching line — typically the signature. */
  text: string
  /** Lines immediately preceding the match (doc comment), source order. */
  context: string[]
}

/** One remote's eyes (read by isRemoteBookmarkVisible, remote-visibility.ts).
 *  visible: the whole remote, less `hidden`; not visible: only `shown`, the
 *  bookmarks picked one by one. Each list matters only in its own mode. */
export interface RemoteVisibilityEntry {
  visible: boolean
  hidden?: string[]
  shown?: string[]
}

export type RemoteVisibility = Record<string, RemoteVisibilityEntry>

/** Repo-keyed visibility — config is process-global, visibility is per-repo. */
export type RemoteVisibilityByRepo = Record<string, RemoteVisibility>

/** Single source of truth for per-bookmark push flags. exact: because
 *  `jj git push -b` glob-matches by default, quoted because the pattern is an
 *  expression (`exact:x|y` is exact:x or y); shared by handleBookmarkOp
 *  (sync-label / push-delete) and GitModal so the two paths can't drift —
 *  v1.22.0 added exact: to one site only and the asymmetry survived a
 *  release. Backend command builders apply the same form independently
 *  (commands.go exactName) for the non-push bookmark ops. Standalone export
 *  (not on `api`) because it's pure — tests mock `api`, not this. */
export function bookmarkPushFlags(name: string, remote: string): string[] {
  return ['--bookmark', `exact:${revsetQuote(name)}`, '--remote', remote]
}

/** Returns the best unique identifier for a commit.
 *  Divergent and hidden commits share change_id, so we fall back to commit_id.
 *  Mirrors the Go Commit.GetChangeId() logic. The backend is the source of
 *  truth for `hidden` (self.hidden() template marker + `◌` glyph, graph.go);
 *  `guardEffectiveIdCollisions` below is a client-side safety net that forces
 *  `hidden` when a stale/buggy backend still produces a collision. */
export function effectiveId(commit: LogEntry['commit']): string {
  return (commit.divergent || commit.hidden) ? commit.commit_id : commit.change_id
}

/** Expect entries for the operands an operation names by commit_id: those of
 *  visible divergent rows (effectiveId). Such an id names its commit even once
 *  a rewrite (the CLI, another workspace) has hidden it, and rebasing a hidden
 *  commit, or onto one, brings it back as one more copy of the change. A
 *  change_id operand needs no entry to be moved: it resolves to the change's
 *  current version, and fails once the change is divergent. Nor does a hidden
 *  row: its commit can't change, and the server refuses any hidden entry. */
export function commitIdOperandsExpect(commits: readonly LogEntry['commit'][]): Expect {
  const expect: Expect = {}
  for (const c of commits) if (c.divergent && !c.hidden) expect[c.commit_id] = c.commit_id
  return expect
}

/** commitIdOperandsExpect for operands held as effectiveIds (a menu, the
 *  checks, the cursor): each one's row in `rows` decides. The surfaces that
 *  hold an id hold the log too, so its row is there; should it be gone, an id
 *  shaped like a commit id came from a divergent or hidden row and is expected
 *  visible as it is (its first 12 characters, as commitsExpect: the server
 *  compares jj's short id). A change_id (k–z) never gets an entry. */
export function idOperandsExpect(rows: readonly LogEntry[], ids: readonly string[]): Expect {
  const expect: Expect = {}
  for (const id of ids) {
    const row = rows.find(r => effectiveId(r.commit) === id)
    if (row) Object.assign(expect, commitIdOperandsExpect([row.commit]))
    else if (/^[0-9a-f]+$/.test(id)) expect[id] = id.slice(0, 12)
  }
  return expect
}

/** Expect entries for commits named by full commit_id (the divergence panel's
 *  ids): each must still be there, visible. The server compares the expected
 *  commit with jj's 12-character short id (jj.RevIdentity), so the full id goes
 *  in as the revision and its short form as the commit. */
export function commitsExpect(commitIds: readonly string[]): Expect {
  const expect: Expect = {}
  for (const id of commitIds) expect[id] = id.slice(0, 12)
  return expect
}

/** A change or commit id as a revset that resolves it as that id. jj reads a
 *  bare id as a symbol and resolves a symbol tag → bookmark → id, so a tag or
 *  bookmark named like the id (one fetched from a remote is enough) would
 *  stand in for it. For ids the frontend writes INTO a revset it composes
 *  (multiRevset's range, ancestors(…), `x-`). A bare id sent as a revision argument
 *  needs nothing: the backend pins id-shaped arguments itself (jj.PinRevision,
 *  revision.go), and the API also takes `@`, bookmarks and revsets there.
 *  Anything not id-shaped (k–z change id, hex commit id) is returned as is. */
export function idRevset(id: string): string {
  if (/^[k-z]+$/.test(id)) return `change_id(${id})`
  if (/^[0-9a-f]+$/.test(id)) return `commit_id(${id})`
  return id
}

/** What the backend makes of a revision argument (jj.PinRevision, revision.go):
 *  12+ characters of id alphabet → that id, exactly one revision; anything
 *  else as written. For a frontend lookup that must resolve user-typed text the
 *  way the action it guards will (typedDestIsSource) — the log endpoint takes
 *  a revset and doesn't pin. */
export function pinRevision(rev: string): string {
  if (/^[k-z]{12,}$/.test(rev)) return `exactly(change_id(${rev}), 1)`
  if (/^[0-9a-f]{12,}$/.test(rev)) return `exactly(commit_id(${rev}), 1)`
  return rev
}

/** Defense-in-depth against duplicate effectiveId()s in a LogEntry[].
 *
 *  Bug class this prevents (do not remove without an equivalent guard):
 *  two log rows sharing a change_id with `divergent === false && hidden === false`
 *  → identical effectiveId() → duplicate keys in RevisionGraph's keyed `{#each}`
 *  → Svelte throws `each_key_duplicate` → the reactive flush is POISONED → the
 *  entire app freezes on a stale frame (eternal "Refreshing…", no further
 *  network requests). The primary fix lives in the backend (graph.go emits
 *  `hidden` from self.hidden()); this pass ensures a data regression can never
 *  again brick the UI.
 *
 *  O(n), single Set pass: the FIRST row to claim an effectiveId keeps it; any
 *  later row colliding on that id is forced `hidden = true`, so its effectiveId
 *  falls back to the (unique) commit_id. Mutates entries in place and returns
 *  them for call-site chaining. */
export function guardEffectiveIdCollisions(entries: LogEntry[]): LogEntry[] {
  const seen = new Set<string>()
  for (const e of entries) {
    let id = effectiveId(e.commit)
    if (seen.has(id)) {
      e.commit.hidden = true
      id = effectiveId(e.commit) // recompute: now commit_id
    }
    seen.add(id)
  }
  return entries
}

/** What the diff panel is currently showing. Replaces the stringly-typed
 *  `activeRevisionId` (which was sometimes a commit_id and sometimes a
 *  multi-check revset — every consumer had to re-derive which case
 *  by checking `checkedRevisions.size`). */
/** Standard mutation response. `warnings` is jj's stderr on exit-0
 *  (conflict notices, no-op messages). Present only when non-empty. */
export type MutationResult = { output: string; warnings?: string }

export type DiffTarget =
  // parentIds: parent commit_ids (Commit.parent_ids) — lets consumers address
  // the "before" tree by a stable, immutable-cacheable id instead of the
  // child-keyed `<commitId>-` revset (binary image diff). Optional so older
  // constructors/tests stay valid; NOT part of diffTargetKey.
  // divergent: a visible divergent row. Its changeId is then its commit_id
  // (effectiveId), which names that commit even once a rewrite has hidden it,
  // so a write on the target binds it (targetExpect).
  // hidden: a hidden row (a rewritten commit the revset names by id). Read-only
  // like an immutable one: `jj restore`, `jj edit` or `jj resolve` on it would
  // bring it back as one more copy of the change.
  | { kind: 'single'; commitId: string; changeId: string; isWorkingCopy: boolean; immutable: boolean; parentIds?: string[]; divergent?: boolean; hidden?: boolean }
  | { kind: 'multi'; revset: string; commitIds: string[] }

/** commitIdOperandsExpect for a single diff target: the diff panel's actions
 *  on it (restore, the editor's `jj edit`, a conflict resolution) name a
 *  divergent target by its commit_id, so they must not run once that commit
 *  was rewritten outside — jj would bring the hidden commit back as one more
 *  copy of the change. Every other target is named by its change_id. */
export function targetExpect(t: Extract<DiffTarget, { kind: 'single' }>): Expect {
  return t.divergent ? { [t.commitId]: t.commitId } : {}
}

/** Stable cache key for a DiffTarget. commit_id for single-rev
 *  (content-addressed, self-invalidating); revset string for multi-check
 *  (embeds commit_ids so still self-invalidating on rewrite). */
export function diffTargetKey(t: DiffTarget): string {
  return t.kind === 'single' ? t.commitId : t.revset
}

/** "Before" side of the binary-image diff (DiffFileView → ImageDiff). Keyed
 *  on the PARENT commit_id, not `<commitId>-`: a snapshot/describe of @ mints
 *  a new child id while the parent tree is unchanged, and the child-keyed
 *  revset would remount ImageDiff + refetch uncached for nothing. Merge commits
 *  have no single previous version — say so up front instead of letting a
 *  multi-rev `jj file show` 404. parentIds absent (older constructors) → the
 *  child-keyed revset so nothing regresses. Multi-check: parents of the range's
 *  roots, matching what the text diff compares against; a multi-root range 404s
 *  → ImageDiff drops the side gracefully. Ids composed into a revset go through
 *  idRevset — one checked revision's multiRevset is a bare id. */
export function imageBaseRevision(t: DiffTarget | undefined): { rev?: string; note?: string } {
  if (!t) return {}
  if (t.kind === 'multi') return { rev: `roots(${idRevset(t.revset)})-` }
  const p = t.parentIds
  if (!p) return { rev: `${idRevset(t.commitId)}-` }
  if (p.length === 1) return { rev: p[0] }
  return p.length > 1 ? { note: 'merge commit — no single previous version' } : {}
}

/** Builds a diff-safe revset from multiple revision IDs. A single id stays
 *  bare — it is the diff target's cache key, equal to the single target's, so
 *  checking the row already on screen doesn't refetch; the backend pins it when
 *  it is sent as is. Anything composing the result further (imageBaseRevision)
 *  must pass it through idRevset.
 *  `jj diff -r` diffs a set from its roots' parents to its heads, and refuses
 *  ("Cannot diff revsets with gaps in") a set with a parent outside it that
 *  isn't an ancestor of those: the gap in a linear range, and also the other
 *  parent of a merge checked with only one of its parents. So the set is
 *  everything the heads reach that the roots' parents don't: the checked
 *  revisions, what lies between them, and what a merge among them brings in.
 *  Where connected() was accepted, the two are the same set.
 *  Sorted for stable cache keys (docs/CACHING.md §4). */
export function multiRevset(ids: string[]): string {
  if (ids.length === 0) return ''
  if (ids.length === 1) return ids[0]
  const x = ids.toSorted().map(idRevset).join('|')
  return `roots(${x})-..heads(${x})`
}

// ── Annotation client ────────────────────────────────────────────────────────
// Namespaced like api.docComments — annotations and doc-comments are sibling
// review stores and their clients share one shape: {list, save/upsert, remove,
// clear}.
//
// Annotations are uncached — they're review-state, not revision content. The
// set changes when the user adds/removes/resolves, and when the agent iterates
// (re-anchor mutates lineNum/status). Backend is the source of truth so
// spawned workspace tabs share one store.
const annotationsClient = {
  list: (changeId: string) =>
    request<Annotation[]>(`/api/annotations?changeId=${encodeURIComponent(changeId)}`),

  save: (ann: Annotation) =>
    post<Annotation>('/api/annotations', ann),

  remove: (changeId: string, id: string) =>
    request<void>(`/api/annotations?changeId=${encodeURIComponent(changeId)}&id=${encodeURIComponent(id)}`, { method: 'DELETE' }),

  clear: (changeId: string) =>
    request<void>(`/api/annotations?changeId=${encodeURIComponent(changeId)}`, { method: 'DELETE' }),
}

/** /api/log's own cap (maxLogLimit, handlers.go). */
export const MAX_RANGE_IDS = 1000

export const api = {
  log: (revset?: string, limit?: number) => {
    const params = new URLSearchParams()
    if (revset) params.set('revset', revset)
    if (limit) params.set('limit', String(limit))
    return request<LogEntry[]>(`/api/log?${params}`).then(guardEffectiveIdCollisions)
  },

  /** The commit_ids a multi-check diff takes in: its revset's own, asked of jj,
   *  since the log on screen may hide some. Newest first, at most MAX_RANGE_IDS.
   *  Only the ids are cacheable (the revset names commit_ids), so only they are
   *  kept: a row's bookmarks and flags can change. */
  rangeCommitIds: (revset: string) => {
    const params = new URLSearchParams({ revset, limit: String(MAX_RANGE_IDS) })
    return cachedRequest('range:' + revset, `/api/log?${params}`, (rows: LogEntry[]) => rows.map(e => e.commit.commit_id))
  },

  bookmarks: (opts?: { revset?: string; local?: boolean }) => {
    const params = new URLSearchParams()
    if (opts?.revset) params.set('revset', opts.revset)
    if (opts?.local) params.set('local', 'true')
    return request<Bookmark[]>(`/api/bookmarks?${params}`)
  },

  diff: (revision: string, file?: string, context?: number) => {
    const params = new URLSearchParams({ revision })
    if (file) params.set('file', file)
    if (context != null) params.set('context', String(context))
    const cacheId = 'diff:' + revision + (file ? ':' + file : '') + (context != null ? ':ctx' + context : '')
    return cachedRequest<{ diff: string }>(cacheId, `/api/diff?${params}`)
  },

  description: (revision: string) => {
    const params = new URLSearchParams({ revision })
    return cachedRequest<{ description: string }>('desc:' + revision, `/api/description?${params}`)
  },

  files: (revision: string) => {
    const params = new URLSearchParams({ revision })
    return cachedRequest<FileChange[]>('files:' + revision, `/api/files?${params}`)
  },

  /** `snapshot=true` forces ui.conflict-marker-style=snapshot for byte-exact
   *  base in MergePanel. NOT the default — hunk-review's left-content read
   *  must match the user's style (Diff + `jj split --tool` $left). The cache
   *  key includes the flag so the two styles don't cross-contaminate. */
  fileShow: (revision: string, path: string, snapshot = false) => {
    const params = new URLSearchParams({ revision, path })
    if (snapshot) params.set('snapshot', '1')
    return cachedRequest<{ content: string; /** Not valid UTF-8: never write it back. */ lossy?: boolean }>(
      `fileshow:${revision}:${path}:${snapshot ? 's' : ''}`,
      `/api/file-show?${params}`,
    )
  },

  // Tab-scoped URL for raw file bytes — feeds <img src> in markdown preview
  // so SSH-mode images load. Not a fetch wrapper (the browser loads it).
  fileRawUrl: (revision: string, path: string) =>
    tabScoped(`/api/file-raw?${new URLSearchParams({ revision, path })}`),

  /** One directory's children in `revision`'s full tree (dirs first). `dir`
   *  '' = root. Deliberately NOT in the commit_id LRU: one browse session can
   *  expand dozens of dirs, which would evict diffs the j/k path relies on.
   *  The server keeps a per-commit index (one `jj file list`), so a repeat
   *  request is an in-memory lookup there; FileTreePanel keeps its own
   *  per-open map. */
  fileTree: (revision: string, dir = '') =>
    request<FileTreeResponse>(`/api/file-tree?${new URLSearchParams({ revision, dir })}`),

  /** Ranked fuzzy path search over `revision`'s full tree. Uncached — every
   *  keystroke is a new query; the server's per-commit index makes it cheap. */
  fileTreeSearch: (revision: string, q: string, limit?: number) => {
    const params = new URLSearchParams({ revision, q })
    if (limit) params.set('limit', String(limit))
    return request<FileTreeSearchResponse>(`/api/file-tree/search?${params}`)
  },

  /** Write a working-copy file. Without a guard it overwrites whatever is there —
   *  pass one whenever `content` was derived from something read earlier.
   *  expectChangeId: @ must still be this change (409 wc_moved).
   *  expectCommitId: @ must still be this commit, or a later version of the
   *  same copy (a snapshot, describe or rebase of it) — one copy of a
   *  divergent change, which its change_id can't name: every copy has it
   *  (409 wc_moved).
   *  baseCommitId: the file must still equal its content there (409
   *  content_changed), or already hold `content`. Such a write is sent again
   *  when its answer is lost (RequestOpts.again); one without it could replace
   *  what came in between. Returns the resulting @ commit_id — the next write's
   *  base. */
  fileWrite: (path: string, content: string, guard?: FileWriteGuard) =>
    post<MutationResult & { commit_id?: string }>('/api/file-write', {
      path, content, expect_change_id: guard?.expectChangeId, expect_commit_id: guard?.expectCommitId, base_commit_id: guard?.baseCommitId,
    }, undefined, { again: !!guard?.baseCommitId }),

  /** Commit MergePanel's resolved content at any mutable revision via
   *  `jj resolve --tool` (cp). Local-only — 501 in SSH; caller should fall
   *  back to fileWrite for `@` (which IS SSH-compatible). With a
   *  `baseCommitId` (the commit the conflict was read from) it is refused
   *  (409 content_changed) if the file there has changed since, and with
   *  revision_changed if the revision is gone or hidden. Returns the
   *  revision's commit after the resolve — the next write's base.
   *  expect: a revision named by commit_id (a divergent one) is bound with it,
   *  as on every one-shot action, so a base-less overwrite can't bring a
   *  rewritten copy back either. */
  mergeResolve: (revision: string, path: string, content: string, guard?: { baseCommitId?: string }, expect?: Expect) =>
    post<MutationResult & { commit_id?: string }>('/api/merge-resolve', {
      revision, path, content, base_commit_id: guard?.baseCommitId,
    }, expect),

  /** Resolves `path` at `revision` to one whole side with jj's own `:ours` /
   *  `:theirs` (deletes the file when that side deleted it). Same guard and
   *  response as mergeResolve; works in SSH mode too. */
  resolveSide: (revision: string, path: string, side: 'ours' | 'theirs', guard?: { baseCommitId?: string }, expect?: Expect) =>
    post<MutationResult & { commit_id?: string }>('/api/merge-resolve', {
      revision, path, side, base_commit_id: guard?.baseCommitId,
    }, expect),

  remotes: () => _remotes ??= request<RemotesResponse>('/api/remotes').catch(e => { _remotes = undefined; throw e }),

  info: () => _info ??= request<InfoResponse>('/api/info')
    .catch(e => { _info = undefined; throw e }),

  // Workspaces is session-stable (changes only if user adds a workspace).
  // Plain request for now — promise-memoize later if load frequency warrants.
  workspaces: () => request<WorkspacesResponse>('/api/workspaces'),

  oplog: (limit?: number) => {
    const params = new URLSearchParams()
    if (limit) params.set('limit', String(limit))
    return request<OpEntry[]>(`/api/oplog?${params}`)
  },

  // Human-formatted op-diff (`jj op show`). No template surface exists;
  // displayed verbatim in OplogPanel's <pre> expansion. Uncached — cheap
  // subprocess, fetch-on-Enter only.
  opShow: (id: string) =>
    request<{ output: string }>(`/api/op/show?${new URLSearchParams({ id })}`),

  // Evolog content grows with each jj operation on a change — it cannot be
  // cached by commit_id (the change_id is the subject, and the history expands
  // over time). Uncached; loadEvolog is debounced in App.svelte so rapid j/k
  // won't fire N requests.
  evolog: (revision: string) => {
    const params = new URLSearchParams({ revision })
    return request<EvologEntry[]>(`/api/evolog?${params}`)
  },

  // Uncached: depends on op state (a mutation can create/resolve divergence
  // without changing any commit_id the panel already holds). Fetched on panel
  // open + after any mutation — same cadence as evolog. A cut-short answer must
  // fail: the panel warns about old copy numbers only when its check says so.
  divergence: () => request<DivergenceEntry[]>('/api/divergence'),

  // Uncached: same reasoning as divergence — any mutation can resolve/create
  // conflicts without changing commit_ids the merge-mode queue already holds.
  conflicts: (revset?: string) => {
    const q = revset ? `?revset=${encodeURIComponent(revset)}` : ''
    return request<ConflictEntry[]>(`/api/conflicts${q}`)
  },

  // Commits touching a file — same LogEntry[] shape as log(), powers the
  // file-history panel's revision list. Server-side does root-file: escaping.
  // Default scopes to mutable() (instant); full=true drops the scope — call
  // indexPaths() first so the files() revset has the changed-path index to
  // consult, otherwise it's O(commits×tree-diff) and times out on large repos.
  fileHistory: (path: string, full = false) =>
    request<LogEntry[]>(`/api/file-history?path=${encodeURIComponent(path)}${full ? '&full=1' : ''}`).then(guardEffectiveIdCollisions),

  // The revision whose version of the file `revision` shows: the newest one at or
  // before it that touched the file (itself, if it did). Several when a merge
  // took changes from more than one side, none when the file wasn't there yet.
  fileHistoryAt: (path: string, revision: string) =>
    request<LogEntry[]>(`/api/file-history?path=${encodeURIComponent(path)}&at=${encodeURIComponent(revision)}`),

  // Build jj's changed-path index (jj#7250). Streaming because first build on
  // a large repo can take minutes (the 30s read timeout would kill it).
  // Segment-based: subsequent calls only append new commits. jj's progress
  // writer is TTY-gated — through our pipe capture onLine fires ONCE at the
  // end with "Finished indexing N..M commits.", not per-commit. The streaming
  // buys timeout-freedom, not live feedback; callers should show their own
  // indeterminate indicator.
  indexPaths: (onLine: (line: string) => void) =>
    streamPost('Building the path index', '/api/index-paths', {}, onLine),

  staleImmutable: () => request<StaleImmutableGroup[]>('/api/stale-immutable'),

  diffRange: (from: string, to: string, files?: string[]) => {
    const params = new URLSearchParams({ from, to })
    if (files?.length) files.forEach(f => params.append('files', f))
    // Both ends are commit_ids (content hashes) — the diff is immutable for
    // a given pair, so commit_id-keyed caching is safe per the same principle
    // as api.diff. \x1F delimiter because paths can contain : and |.
    const key = `range:${from}\x1F${to}\x1F${files ? [...files].sort().join('\x1F') : ''}`
    return cachedRequest<{ diff: string }>(key, `/api/diff-range?${params}`)
  },

  // Mutations
  // expect: the operands named by commit_id (idOperandsExpect), as on rebase.
  newRevision: (revisions: string[], expect?: Expect) =>
    post<MutationResult>('/api/new', { revisions }, expect),

  edit: (revision: string, ignoreImmutable = false, expect?: Expect) =>
    post<MutationResult>('/api/edit', { revision, ignore_immutable: ignoreImmutable }, expect),

  abandon: (revisions: string[], ignoreImmutable = false, expect?: Expect) =>
    post<MutationResult>('/api/abandon', { revisions, ignore_immutable: ignoreImmutable }, expect),

  // Split-identity divergence resolution (jj-guide Strategy 2). Gives one
  // commit a fresh change_id → no longer shares with its divergent sibling.
  metaeditChangeId: (revision: string, expect?: Expect) =>
    post<MutationResult>('/api/metaedit-change-id', { revision }, expect),

  // expect: a divergent target (named by commit_id), targetExpect.
  restore: (revision: string, files: string[], expect?: Expect) =>
    post<MutationResult>('/api/restore', { revision, files }, expect),

  /** baseCommitId: the commit the editor read the description from. The
   *  write is refused (409 content_changed) if the description changed
   *  since — outside, by the CLI or an agent. Omit it to overwrite. */
  describe: (revision: string, description: string, baseCommitId?: string, expect?: Expect) =>
    // Not with an expect: the first try would have rewritten the commit it binds.
    post<MutationResult>('/api/describe', { revision, description, base_commit_id: baseCommitId }, expect,
      { again: !!baseCommitId && Object.keys(expect ?? {}).length === 0 }),

  // destination: a single revision (rebase/squash/slide) OR an array of
  // revisions that becomes the target's whole parent set in place (megamerge
  // edit-parents → one repeated -d per entry). The backend accepts exactly one
  // of `destination` / `destinations`; we pick the wire field by array-ness.
  rebase: (revisions: string[], destination: string | string[], sourceMode?: string, targetMode?: string, opts?: {
    skipEmptied?: boolean, ignoreImmutable?: boolean, simplifyParents?: boolean, expect?: Expect
  }) =>
    post<MutationResult>('/api/rebase', {
      revisions,
      ...(Array.isArray(destination) ? { destinations: destination } : { destination }),
      source_mode: sourceMode, target_mode: targetMode,
      skip_emptied: opts?.skipEmptied, ignore_immutable: opts?.ignoreImmutable,
      simplify_parents: opts?.simplifyParents,
    }, opts?.expect),

  // `files` stay in the revision, the rest move out. `description` becomes the
  // description of the commit that stays (jj split --message sets the FIRST
  // commit's; the second keeps the original): pass the revision's own, or it
  // is left empty.
  split: (revision: string, files: string[], parallel?: boolean, expect?: Expect, description = '') =>
    post<MutationResult>('/api/split', { revision, files, parallel, description }, expect),

  // Spec is the output of hunk-apply.ts:resolvePlan — handler is an opaque
  // courier (json.RawMessage), schema is frontend↔apply_hunks.go. 501 in
  // SSH mode; caller shows the error and user can file-toggle instead.
  // Description: `jj split -m` sets the FIRST (accepted) commit's message;
  // without it we'd wipe the description from the half that matters.
  splitHunks: (revision: string, spec: import('./hunk-apply').HunkSpec, description: string, expect?: Expect) =>
    post<MutationResult>('/api/split-hunks', { revision, spec, description }, expect),

  squash: (revisions: string[], destination: string, opts?: {
    files?: string[], keepEmptied?: boolean, ignoreImmutable?: boolean,
    descriptionMode?: 'source' | 'combine', expect?: Expect
  }) =>
    post<MutationResult>('/api/squash', {
      revisions, destination,
      files: opts?.files, keep_emptied: opts?.keepEmptied,
      ignore_immutable: opts?.ignoreImmutable,
      description_mode: opts?.descriptionMode,
    }, opts?.expect),

  // undone: the description of the operation undone (handleUndo, undo.go).
  undo: () => post<MutationResult & { undone?: string }>('/api/undo', {}),

  opUndo: (id: string) => post<MutationResult>('/api/op/undo', { id }),

  opRestore: (id: string) => post<MutationResult>('/api/op/restore', { id }),

  // expect: `to` must still be the version the evolog showed as current.
  // ownChanges: `from`'s own changes on the parents `to` has now, not its whole
  // tree (which, for a version from before a rebase, would also undo what the
  // new parents brought); 409 parents_changed where that needs a merge.
  restoreFrom: (from: string, to: string, expect?: Expect, ownChanges?: boolean) =>
    post<MutationResult>('/api/restore-from', ownChanges ? { from, to, own_changes: true } : { from, to }, expect),

  openFile: (path: string, line?: number) =>
    post<MutationResult>('/api/open-file', { path, line }),

  symbol: (name: string, lang: string) =>
    request<{ hits: SymbolHit[] }>(`/api/symbol?name=${encodeURIComponent(name)}&lang=${lang}`).then(r => r.hits),

  snapshot: () => post<MutationResult>('/api/snapshot', {}),

  // revision (optional) becomes the new workspace's working-copy parent —
  // `jj new <revision>` semantics. Omitted = the current @'s parents (sent as `-r @-`).
  workspaceAdd: (name: string, revision?: string, expect?: Expect) =>
    post<MutationResult>('/api/workspace/add', revision ? { name, revision } : { name }, expect),

  // Forget takes a name → works on any workspace. Rename has no name arg in jj
  // (renames the CURRENT workspace), so the UI only offers it on the current one.
  workspaceForget: (name: string) => post<MutationResult>('/api/workspace/forget', { name }),

  workspaceRename: (name: string) => post<MutationResult>('/api/workspace/rename', { name }),

  workspaceUpdateStale: () => post<MutationResult>('/api/workspace/update-stale', {}),
  // Recover a stale working copy of ANOTHER workspace by name (issue #21).
  // Safe/idempotent — a no-op on a fresh workspace.
  updateStaleWorkspace: (name: string) => post<MutationResult>('/api/workspace/update-stale-other', { name }),

  // removed: whether there was a lock to remove (handleUnlockRepo, unlock.go).
  unlockRepo: () => post<MutationResult & { removed: boolean }>('/api/unlock-repo', {}),

  /** baseCommitId: as for describe, for @'s description. `jj commit` takes
   *  whatever @ is, so `at` says which change that must be (409 wc_moved), as
   *  in fileWrite's guard. */
  commit: (message: string = '', baseCommitId?: string, at?: WorkingCopyAt) =>
    post<MutationResult>('/api/commit', {
      message, base_commit_id: baseCommitId, expect_change_id: at?.expectChangeId, expect_commit_id: at?.expectCommitId,
    }),

  bookmarkSet: (revision: string, name: string, expect?: Expect) =>
    post<MutationResult>('/api/bookmark/set', { revision, name }, expect),

  bookmarkDelete: (name: string) =>
    post<MutationResult>('/api/bookmark/delete', { name }),

  bookmarkMove: (name: string, revision: string, expect?: Expect) =>
    post<MutationResult>('/api/bookmark/move', { name, revision }, expect),

  bookmarkAdvance: (name: string, revision: string, expect?: Expect) =>
    post<MutationResult>('/api/bookmark/advance', { name, revision }, expect),

  bookmarkForget: (name: string, includeRemotes = false) =>
    post<MutationResult>('/api/bookmark/forget', includeRemotes ? { name, include_remotes: true } : { name }),

  bookmarkTrack: (name: string, remote: string) =>
    post<MutationResult>('/api/bookmark/track', { name, remote }),

  // Snap a (typically conflicted) local bookmark to its remote-tracking ref.
  // Always sends --allow-backwards on the server: the user's intent here is
  // "match remote, override whatever local is" (conflict sides aren't in any
  // ancestry relation, so jj would otherwise refuse).
  bookmarkSetToRemote: (name: string, remote: string) =>
    post<MutationResult>('/api/bookmark/set-to-remote', { name, remote }),

  bookmarkUntrack: (name: string, remote: string) =>
    post<MutationResult>('/api/bookmark/untrack', { name, remote }),

  /** A push whose flags name no bookmark or revision takes the bookmarks up to
   *  @, wherever @ is by then, so `at` says which change that must be (409
   *  wc_moved), as for commit. */
  gitPush: (flags: string[] | undefined, onLine: (line: string) => void, at?: WorkingCopyAt) =>
    streamPost('git push', '/api/git/push', { flags, expect_change_id: at?.expectChangeId, expect_commit_id: at?.expectCommitId }, onLine),

  gitFetch: (flags: string[] | undefined, onLine: (line: string) => void) =>
    streamPost('git fetch', '/api/git/fetch', { flags }, onLine),

  revsetSymbols: () => request<RevsetSymbols>('/api/revset-symbols'),

  pullRequests: () => request<PullRequest[]>('/api/pull-requests'),

  aliases: () => _aliases ??= request<Alias[]>('/api/aliases').catch(e => { _aliases = undefined; throw e }),

  // Streaming (like gitPush/gitFetch): aliases are user-defined and can wrap
  // slow network ops that outlive the buffered path's write timeout.
  // onStart gets the run's id, for cancelAlias. A failure's code says when it
  // was cancelled ('alias_cancelled', 'alias_left_lock' when a Git lock file is
  // there, its path the output's last line, or 'alias_not_stopped' when some of
  // it may still run) or wanted an editor ('needs_editor').
  runAlias: (name: string, onLine: (line: string) => void, onStart: (run: string) => void) =>
    streamPost(`Alias ${name}`, '/api/alias', { name }, onLine, onStart),

  /** Stops an alias run and all it started; its runAlias then rejects. 404
   *  'not_running' when it has ended by itself. */
  cancelAlias: (run: string) => post<object>('/api/alias/cancel', { run }),

  // Annotation client — see annotationsClient above. Namespaced
  // (api.annotations.list/save/remove/clear), mirroring api.docComments.
  annotations: annotationsClient,

  // Doc-mode comments — per-filePath, range-anchored, survive across commits.
  // Uncached for the same reason as annotations (review-state, not content).
  docComments: {
    list: (path: string) =>
      request<DocComment[]>(`/api/doc-comments?path=${encodeURIComponent(path)}`),
    upsert: (c: DocComment) =>
      post<DocComment>('/api/doc-comments', c),
    remove: (path: string, id: string) =>
      request<void>(`/api/doc-comments?path=${encodeURIComponent(path)}&id=${encodeURIComponent(id)}`, { method: 'DELETE' }),
  },

  // Focus heartbeat — best-effort telemetry for agent steering. Fire-and-forget;
  // a failed POST is invisible to the user (the agent just sees stale focus).
  setFocus: async (state: Partial<FocusState>): Promise<void> => {
    try { await post<void>('/api/focus', state, undefined, { background: true }) } catch { /* best-effort */ }
  },

  getFocus: () =>
    request<FocusState>('/api/focus'),

  // Machine state (state.json, next to config.json on the backend host).
  // openTabs/recentActions live there, NOT in config.json — machine-written
  // values must never run through the JSONC comment-preservation write path.
  // Host-scoped like /api/config, but every per-tab Server registers the
  // routes too, so the tab-scoped prefix from request() resolves to the same
  // backing file. recent-actions.svelte.ts is the consumer; persistence is
  // best-effort (callers catch).
  recentActions: () =>
    request<RecentActionsState>('/api/state/recent-actions'),

  saveRecentActions: (data: RecentActionsState) =>
    post<void>('/api/state/recent-actions', data, undefined, { background: true }),
}

// Test-only exports for cache inspection/reset
export const _testInternals = {
  get lastOpId() { return lastOpId },
  set lastOpId(v: string | null) { lastOpId = v },
  get cache() { return cache },
  get staleCallbacks() { return staleCallbacks },
  get staleWCCallbacks() { return staleWCCallbacks },
  get refreshQueued() { return refreshQueued },
  set refreshQueued(v: boolean) { refreshQueued = v },
  resetSessionCaches: clearSessionMemos,
  get pending() { return pending },
  get basePath() { return getActiveBase() },
  set basePath(v: string) { setActiveBase(v) },
  resetRuns: _resetRuns,
  resetActions: () => { userInputs = 0; actionWrote = -1; userWritesInFlight = 0 },
}
