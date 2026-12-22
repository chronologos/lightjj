import type { Bookmark, BookmarkRemote, LogEntry, PullRequest, RemotesResponse } from './api'

/**
 * Classified sync state of a bookmark vs. its default tracked remote.
 * Drives the BookmarksPanel sort order and sync-dot color.
 *
 * Note the "ahead"/"behind" inversion: BookmarkRemote.ahead = remote ahead of
 * us = WE are behind. The `SyncState` kinds use the USER perspective
 * ("ahead" = I have unpushed commits).
 */
export type SyncState =
  | { kind: 'synced' }                                  // local == tracked remote
  | { kind: 'ahead'; by: number }                       // unpushed commits (remote.behind > 0)
  | { kind: 'behind'; by: number }                      // remote moved (remote.ahead > 0)
  | { kind: 'diverged'; ahead: number; behind: number } // both
  // Default remote is synced but a SECONDARY tracked remote is off. Carries
  // that remote + user-perspective counts so the label can name it (e.g.
  // `upstream ↑107`) instead of the old "other remote out of sync" sentinel.
  // Less severe than `diverged` — dot renders amber, not red.
  // Only fires when the default tracked remote is exactly 0/0 — if default has
  // any delta, ahead/behind/diverged wins and secondaries are not inspected.
  // remote='?' is the defensive fallback (bm.synced=false but no offender found).
  | { kind: 'secondary'; remote: string; ahead: number; behind: number }
  | { kind: 'local-only' }                              // local ref, no tracked remote
  | { kind: 'remote-only'; tracked: boolean }           // no local (untracked remote OR delete-staged)
  | { kind: 'conflict'; sides: number }                 // multiple added_targets

// scopeRemote: classify vs. THAT remote only. Without it, picks the first
// tracked remote (the original behavior — correct for the LOCAL group where
// the row represents the bookmark's primary sync). Remote-group rows MUST
// pass scopeRemote so the sync state matches the remote they display —
// otherwise an UPSTREAM > main row could pair upstream's commit_id with
// origin's ahead/behind counts (half-fix: the scoped-commit-display change
// was made before this param existed, producing false `upstream ↑N` labels).
export function classifyBookmark(bm: Bookmark, scopeRemote?: string): SyncState {
  if (bm.conflict) return { kind: 'conflict', sides: bm.added_targets?.length ?? 0 }
  const r = scopeRemote
    ? bm.remotes?.find(r => r.remote === scopeRemote)
    : bm.remotes?.find(r => r.tracked)
  if (!bm.local) {
    // No local ref. Scoped case: describe THAT remote's trackedness.
    // Unscoped: first remote's trackedness (pre-existing behavior).
    return { kind: 'remote-only', tracked: (r ?? bm.remotes?.[0])?.tracked ?? false }
  }
  if (!r) return { kind: 'local-only' }
  // Untracked remote refs have ahead/behind = 0/0 sentinel (api.ts: "only
  // meaningful when tracked"). Scoped lookup doesn't filter by trackedness
  // (the row SHOWS this remote regardless), so without this gate the sentinel
  // falls through to { kind: 'synced' } — green dot for an unknown relationship.
  // local-only is accurate: local exists and is not tracked against this remote.
  if (!r.tracked) return { kind: 'local-only' }
  // Invert: r.ahead = remote ahead of local = WE are behind
  const weAhead = r.behind
  const weBehind = r.ahead
  if (weAhead > 0 && weBehind > 0) return { kind: 'diverged', ahead: weAhead, behind: weBehind }
  if (weAhead > 0) return { kind: 'ahead', by: weAhead }
  if (weBehind > 0) return { kind: 'behind', by: weBehind }
  if (scopeRemote) {
    // Scoped classification reports THIS remote's state only — the
    // all-remotes-synced check is the LOCAL group's concern.
    return { kind: 'synced' }
  }
  // Synced on the first tracked remote — but jj's all-remotes `synced` bool
  // knows about the others. Don't lie: if any tracked remote is out of sync,
  // pick the WORST offender so a 3+ remote setup surfaces the most urgent one
  // (diverged > behind > ahead, ties by total magnitude).
  if (!bm.synced) {
    let worst: BookmarkRemote | undefined
    let worstRank = -1, worstMag = -1
    for (const rr of bm.remotes ?? []) {
      if (rr === r || !rr.tracked || (rr.ahead === 0 && rr.behind === 0)) continue
      const rank = rr.ahead > 0 && rr.behind > 0 ? 2 : rr.ahead > 0 ? 1 : 0
      const mag = rr.ahead + rr.behind
      if (rank > worstRank || (rank === worstRank && mag > worstMag)) {
        worst = rr; worstRank = rank; worstMag = mag
      }
    }
    if (worst) {
      // Invert like above: worst.ahead = remote ahead of us = WE are behind.
      return { kind: 'secondary', remote: worst.remote, ahead: worst.behind, behind: worst.ahead }
    }
    // Defensive: backend-unreachable per bookmark.go (synced considers only
    // tracked remotes, so !synced ⇒ some tracked remote has nonzero counts).
    // Render as secondary anyway so it gets amber/priority-4, not red/priority-1.
    return { kind: 'secondary', remote: '?', ahead: 0, behind: 0 }
  }
  return { kind: 'synced' }
}

/** Lower = sorts first. Trouble floats to top. */
const PRIORITY: Record<SyncState['kind'], number> = {
  'conflict': 0,
  'diverged': 1,
  'ahead': 2,
  'behind': 3,
  // Secondary remote out of sync — default is fine, so this is less urgent
  // than direct ahead/behind on default. Still floats above the healthy states.
  'secondary': 4,
  'local-only': 5,
  'remote-only': 6,
  'synced': 7,
}

export function syncPriority(s: SyncState): number {
  return PRIORITY[s.kind]
}

// --- Sorting (issue #19) ---------------------------------------------------

/** Bookmark-panel sort modes, surfaced as a segmented control.
 *  - priority: trouble-first (sync severity), then name. The original default.
 *  - recent: most-recently-updated first (committer timestamp, desc).
 *  - name: pure alphabetical.
 *  Conflicts have no tip commit (no ts/author) and stay pinned to the top in
 *  EVERY mode — they're the broken state you most need to see, and have no
 *  meaningful age to order by. */
export type SortMode = 'priority' | 'recent' | 'name'

/** The committer timestamp (epoch seconds) that orders this bookmark within
 *  its group. LOCAL group keys on the local ref; a remote group keys on that
 *  remote's ref (scopeRemote). 0 when absent (conflict / no tip). */
export function bookmarkSortTs(bm: Bookmark, scopeRemote?: string): number {
  const ref = scopeRemote
    ? bm.remotes?.find(r => r.remote === scopeRemote)
    : bm.local ?? bm.remotes?.find(r => r.tracked) ?? bm.remotes?.[0]
  return ref?.commit_ts ?? 0
}

/** Comparator over already-classified entries. `sync` is only consulted for
 *  'priority' mode; pass the scoped classification so a remote group orders by
 *  that remote's state. `ts` is the group-scoped sort timestamp. */
export interface SortEntry {
  bm: Bookmark
  sync: SyncState
  ts: number
}

export function compareBookmarks(mode: SortMode, a: SortEntry, b: SortEntry): number {
  // Conflicts float above everything, in every mode.
  const ca = a.bm.conflict ? 0 : 1
  const cb = b.bm.conflict ? 0 : 1
  if (ca !== cb) return ca - cb
  switch (mode) {
    case 'priority': {
      const p = syncPriority(a.sync) - syncPriority(b.sync)
      return p !== 0 ? p : a.bm.name.localeCompare(b.bm.name)
    }
    case 'recent': {
      const t = b.ts - a.ts // newest first
      return t !== 0 ? t : a.bm.name.localeCompare(b.bm.name)
    }
    case 'name':
      return a.bm.name.localeCompare(b.bm.name)
  }
}

// --- Filtering (issue #19) -------------------------------------------------

/** Does any ref (local or remote) of this bookmark have an author whose name
 *  or email contains `q` (case-insensitive substring)? */
export function authorMatch(bm: Bookmark, q: string): boolean {
  const ql = q.trim().toLowerCase()
  if (!ql) return true
  const refs = [bm.local, ...(bm.remotes ?? [])]
  return refs.some(r =>
    !!r && (r.author_name.toLowerCase().includes(ql) || r.author_email.toLowerCase().includes(ql)),
  )
}

/** Filter predicate for the bookmark panel's single filter box.
 *  - `author:<text>` restricts to author name/email (precise).
 *  - otherwise matches bookmark name (fuzzy) OR author (substring).
 *  Empty query matches everything. */
export function matchBookmark(query: string, bm: Bookmark, fuzzy: (q: string, s: string) => boolean): boolean {
  const q = query.trim()
  if (!q) return true
  if (q.toLowerCase().startsWith('author:')) return authorMatch(bm, q.slice('author:'.length))
  return fuzzy(q, bm.name) || authorMatch(bm, q)
}

/** Compact count: 7392 → 7.4k, 130774 → 131k. Large-repo behind-counts are noise past ~1k. */
export function fmtCount(n: number): string {
  if (n < 1000) return String(n)
  if (n < 10000) return (n / 1000).toFixed(1) + 'k'
  return Math.round(n / 1000) + 'k'
}

export type SyncLabelAction =
  | { kind: 'fast-forward'; remote: string }
  | { kind: 'push'; remote: string }

/**
 * Action to dispatch when the sync label is clicked, or null if no single
 * obvious action exists. The label is the affordance: "click ↓N to pull,
 * click ↑N to push, click nothing when diverged/conflicted".
 *
 * `shownRemote` is the remote whose state classifyBookmark used — for
 * `behind`/`ahead` the SyncState doesn't carry it (caller's first-tracked /
 * scoped), so it's threaded through. `secondary` carries its own remote.
 *
 * Deliberately excludes diverged + secondary-with-both-nonzero: those have
 * commits on both sides and "fix" is ambiguous (push --force vs rebase vs
 * fast-forward-then-push). Conflict resolution stays on the explicit
 * "Set to <remote>" context-menu action.
 */
export function syncLabelAction(s: SyncState, shownRemote: string | undefined): SyncLabelAction | null {
  if (s.kind === 'behind') return shownRemote ? { kind: 'fast-forward', remote: shownRemote } : null
  if (s.kind === 'ahead') return shownRemote ? { kind: 'push', remote: shownRemote } : null
  if (s.kind === 'secondary' && s.remote !== '?') {
    if (s.ahead === 0 && s.behind > 0) return { kind: 'fast-forward', remote: s.remote }
    if (s.behind === 0 && s.ahead > 0) return { kind: 'push', remote: s.remote }
  }
  return null
}

/** Short human label for the sync-state column. */
export function syncLabel(s: SyncState, remote: string): string {
  switch (s.kind) {
    case 'synced':      return remote
    case 'ahead':       return `${remote} ↑${fmtCount(s.by)}`
    case 'behind':      return `${remote} ↓${fmtCount(s.by)}`
    case 'diverged':
      return `${remote} ↑${fmtCount(s.ahead)} ↓${fmtCount(s.behind)}`
    case 'secondary':
      if (s.remote === '?') return 'other remote out of sync'
      if (s.ahead > 0 && s.behind > 0) return `${s.remote} ↑${fmtCount(s.ahead)} ↓${fmtCount(s.behind)}`
      if (s.ahead > 0) return `${s.remote} ↑${fmtCount(s.ahead)}`
      return `${s.remote} ↓${fmtCount(s.behind)}`
    case 'local-only':  return 'local only'
    case 'remote-only': return s.tracked ? `deleted @${remote}` : `untracked @${remote}`
    case 'conflict':    return `conflict (${s.sides} sides)`
  }
}

// --- Create PR (issue #32) -------------------------------------------------

/** Web page of the repository a PR for a branch on the remotes `on` comes from:
 *  the one PRs go to if the branch is there, else the fork it was pushed to
 *  (the default remote first). '' = on no remote of the forge. */
export function prHeadRepo(r: RemotesResponse, on: string[]): string {
  // hasOwn: a remote may be called "constructor".
  const urls = r.remotes.filter(name => on.includes(name) && Object.hasOwn(r.repo_urls, name)).map(name => r.repo_urls[name])
  return urls.includes(r.repo_url) ? r.repo_url : urls[0] ?? ''
}

/** prHeadRepo for a BookmarksPanel `Bookmark`: from the remotes at the local
 *  commit, as in the log, else from the tracked ones. An untracked branch
 *  elsewhere that only shares the name is somebody else's, and a remote
 *  bookmark without a commit isn't there to open a PR from (tracked but never
 *  pushed) or is conflicted. */
export function bookmarkHeadRepo(bm: Bookmark, r: RemotesResponse): string {
  const pushed = (bm.remotes ?? []).filter(b => b.commit_id)
  const on = (keep: (b: BookmarkRemote) => boolean) => prHeadRepo(r, pushed.filter(keep).map(b => b.remote))
  return on(b => b.commit_id === bm.local?.commit_id) || on(b => b.tracked)
}

/** The remotes that have each of the entry's local bookmarks at this commit. */
export function bookmarkRemotes(entry: LogEntry): Map<string, string[]> {
  return new Map((entry.bookmarks ?? []).map(b =>
    [b.name, (entry.remote_bookmarks ?? []).filter(r => r.name === b.name).map(r => r.remote)]))
}

/** The open PR to show on each bookmark. They are matched by name alone, and
 *  your fork and the repository PRs go to can each have a branch of that name:
 *  yours goes before a colleague's. Otherwise the first listed, the newest. */
export function matchPRs(prs: PullRequest[]): Map<string, PullRequest> {
  const out = new Map<string, PullRequest>()
  for (const pr of prs) {
    const shown = out.get(pr.bookmark)
    if (!shown || (pr.mine && !shown.mine)) out.set(pr.bookmark, pr)
  }
  return out
}

/** Inputs to the "Create PR" eligibility check, in primitive terms so every
 *  surface can supply them from its own data model — a BookmarksPanel
 *  `Bookmark` or a per-commit local/remote ref pair from the revision log. */
export interface CreatePREligibility {
  /** A local branch exists — something to open a PR *from*. */
  hasLocalRef: boolean
  /** Where the branch has been pushed (prHeadRepo). Required: the forge's
   *  compare page 404s for a branch the forge doesn't have. */
  headRepo: string
  /** The open PR shown on the bookmark (matchPRs). */
  pr: PullRequest | undefined
}

/** Can we offer "Create PR" for this branch? Needs a local ref that has been
 *  pushed to the forge and has no open PR yet. A colleague's PR comes from the
 *  repository PRs go to (the server drops other people's forks), so it says
 *  nothing about a branch in your fork. */
export function canCreatePR(e: CreatePREligibility, r: RemotesResponse): boolean {
  const hasOpenPR = !!e.pr && (e.pr.mine || e.headRepo === r.repo_url)
  return e.hasLocalRef && !!e.headRepo && !hasOpenPR
}

/** "New PR/MR" page for a bookmark pushed to the repository `headRepo`. For a
 *  branch in a fork it is the fork's own page, the one `git push` prints: the
 *  forge knows the parent and offers it as the base, while the parent's compare
 *  page finds no such branch. GitHub takes the branch as a path: per-segment
 *  encoding preserves the `/` separators in namespaced names (`alice/feature`)
 *  while escaping any other URL-unsafe characters git allows in ref names.
 *  GitLab takes it as a query parameter. */
export function prCompareUrl(r: RemotesResponse, headRepo: string, bookmark: string): string {
  if (r.forge === 'gitlab') {
    return `${headRepo}/-/merge_requests/new?merge_request%5Bsource_branch%5D=${encodeURIComponent(bookmark)}`
  }
  const branch = bookmark.split('/').map(encodeURIComponent).join('/')
  return headRepo === r.repo_url ? `${headRepo}/compare/${branch}?expand=1` : `${headRepo}/pull/new/${branch}`
}

export interface TrackOption {
  action: 'track' | 'untrack'
  remote: string
}

/** Per-remote track/untrack toggles for this bookmark — one per remote the
 *  bookmark actually exists on. `jj bookmark track foo --remote bar` when
 *  foo@bar doesn't exist is a no-op with a warning ("No matching remotes");
 *  offering it would be a lying menu entry. Default remote sorts first
 *  (backend sorts bm.remotes). */
export function trackOptions(bm: Bookmark): TrackOption[] {
  return (bm.remotes ?? []).map(r => ({
    action: r.tracked ? 'untrack' : 'track',
    remote: r.remote,
  }))
}

/** The forget for a Branches-view row. A bookmark with no local ref (only on a
 *  remote, or deleted locally) also forgets its remote bookmarks: a plain
 *  `jj bookmark forget` changes nothing there ("Nothing changed.") or only
 *  untracks them, and the row stays. */
export function forgetOp(bm: Bookmark): { action: 'forget'; bookmark: string; includeRemotes?: true } {
  return bm.local ? { action: 'forget', bookmark: bm.name } : { action: 'forget', bookmark: bm.name, includeRemotes: true }
}

/** The remotes whose bookmark of this name forgetOp(bm) forgets too, for the
 *  confirm and the menu to name: every remote the bookmark is on, whichever
 *  remote's row was picked — `jj bookmark forget` takes names only, so the
 *  name goes on all of them at once (0.40 through 0.48; a fetch brings back
 *  any still on its remote). None for a local bookmark: its plain forget only
 *  untracks them. */
export function forgetRemotes(bm: Bookmark): string[] {
  return bm.local ? [] : (bm.remotes ?? []).map(r => r.remote)
}
