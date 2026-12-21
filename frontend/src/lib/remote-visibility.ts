// Revset construction for the per-remote visibility feature.
// Extracted from App.svelte so the quoting rules and @-operator semantics are
// unit-testable — the "nothing visible" bug (quoting the @ operator as part of
// a string literal instead of leaving it unquoted) was found in live testing,
// not a unit test. Now it's locked in.

import type { Bookmark, RemoteVisibility } from './api'

// jj revset string-literal: backslash + double-quote need escaping. Git ref
// names forbid both (git-check-ref-format) but remote names are user-chosen;
// a remote named `my"repo` would otherwise produce a syntax-invalid revset.
export function revsetQuote(s: string): string {
  return `"${s.replace(/\\/g, '\\\\').replace(/"/g, '\\"')}"`
}

// A bookmark goes into a revset by name through these, never as the symbol
// `"name"` or `"name"@"remote"`: jj resolves a symbol tag first, so a tag of
// the same name stands in for the bookmark — a local tag for `"name"` (jj
// 0.40–0.48; a fetch brings one), a remote tag for `"name"@"remote"` (from
// jj 0.48, which imports remote tags). Each is empty when there is no such
// bookmark and has more than one commit when it is conflicted; wrap one in
// exactly(…, 1) where a single revision is needed.

/** Local bookmark `name`'s target(s). */
export function bookmarkRevset(name: string): string {
  return `bookmarks(exact:${revsetQuote(name)})`
}

/** Remote bookmark `name@remote`'s target(s), hidden ones included. Mirrors
 *  jj.RemoteBookmark (commands.go). */
export function remoteBookmarkRevset(name: string, remote: string): string {
  return `remote_bookmarks(exact:${revsetQuote(name)}, exact:${revsetQuote(remote)})`
}

// Builds a revset that shows commits reachable from the visible remote bookmarks.
// Uses remote_bookmarks(remote=exact:"X") — the named `remote=` arg selects by
// remote name, not bookmark name pattern; exact: because the pattern is a glob
// by default. Returns '' if no remotes are visible.
//
// `base` is the log the eyes ADD to — the user's revsets.log (App passes
// /api/info's log_revset). Without it the remote bookmarks would replace the
// log: the working copy and every local stack dropped out of the graph the
// moment an eye was turned on.
//
// Returns null if a hidden-list is set but bookmarks is empty — per-bookmark
// enumeration needs the bookmark list to know what's NOT hidden. Without it,
// the output is indeterminate (not the same as '' = genuinely nothing visible).
// The caller's sync effect skips null so bookmarks-loading doesn't look like a
// user toggle.
//
// Per-bookmark enumeration uses remoteBookmarkRevset, not a symbol (see there).
export function buildVisibilityRevset(vis: RemoteVisibility, bookmarks: Bookmark[], base = ''): string | null {
  const parts: string[] = []
  for (const [remote, entry] of Object.entries(vis)) {
    if (!entry.visible) continue
    if (!entry.hidden?.length) {
      parts.push(`remote_bookmarks(remote=exact:${revsetQuote(remote)})`)
    } else {
      if (bookmarks.length === 0) return null
      const hidden = new Set(entry.hidden)
      const visible = bookmarks
        .flatMap(bm => (bm.remotes ?? [])
          .filter(r => r.remote === remote && !hidden.has(bm.name))
          .map(() => remoteBookmarkRevset(bm.name, remote))
        )
      if (visible.length > 0) parts.push(visible.join(' | '))
    }
  }
  if (parts.length === 0) return ''
  const remote = `ancestors(${parts.join(' | ')}, 2)`
  return base ? `(${base}) | ${remote}` : remote
}

/** Sync-effect decision logic, extracted for table-driven testing.
 *  The effect fires on every visibilityRevset change; this decides whether
 *  to write revsetFilter (and what to write). `prev` is the LAST value this
 *  function observed (caller-threaded).
 *
 *  Returns { nextPrev, apply } — caller threads nextPrev forward and writes
 *  revsetFilter = apply iff apply !== null. */
export function syncVisibility(
  vr: string | null,
  prev: string | undefined,
  currentFilter: string,
): { nextPrev: string | undefined; apply: string | null } {
  // Indeterminate — bookmarks not loaded, hidden-mode can't enumerate.
  // RESET prev: repoPath arrives async, so there's a mount fire with
  // vis={} → vr='' that sets prev='' BEFORE this null. Preserving prev
  // would mean the next determinate vr sees prev='' === filter='' → apply.
  // Resetting makes null→determinate a true first-fire (set, don't apply).
  if (vr === null) return { nextPrev: undefined, apply: null }

  // First determinate fire. loadLog at mount handles the initial load;
  // applying here would double-request. Also covers null→determinate.
  if (prev === undefined) return { nextPrev: vr, apply: null }

  // Apply only if user is tracking visibility (filter still equals what
  // this effect last observed). User-cleared (''), user-custom ('mine()'),
  // or preset — all leave the effect dormant until they re-apply visibility.
  return { nextPrev: vr, apply: currentFilter === prev ? vr : null }
}
