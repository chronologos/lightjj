// Revset construction for the per-remote visibility feature.
// Extracted from App.svelte so the quoting rules and @-operator semantics are
// unit-testable — the "nothing visible" bug (quoting the @ operator as part of
// a string literal instead of leaving it unquoted) was found in live testing,
// not a unit test. Now it's locked in.

import type { RemoteVisibility, RemoteVisibilityEntry } from './api'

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

// Is remote bookmark `name` shown by its remote's entry? The one reading of
// the two lists, shared by the Branches panel's eyes and the graph's badges.
//   visible: true  — the whole remote, less `hidden` (a branch fetched later
//                    shows up: the user asked for this remote)
//   visible: false — only `shown`, the bookmarks picked one by one (a branch
//                    fetched later stays out: the user asked for these)
export function isRemoteBookmarkVisible(entry: RemoteVisibilityEntry | undefined, name: string): boolean {
  if (!entry) return false
  return entry.visible ? !entry.hidden?.includes(name) : !!entry.shown?.includes(name)
}

// `exact:"a" | exact:"b"` — a string-pattern expression (jj 0.40–0.48), so a
// name is never read as a glob and `|` in a name stays inside its quotes.
function exactNames(names: readonly string[]): string {
  return names.map(n => `exact:${revsetQuote(n)}`).join(' | ')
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
// The result depends on the config alone, never on which bookmarks exist:
// both lists go to jj as name patterns (`~(…)` for hidden, `(…)` for shown).
// It used to enumerate every visible bookmark by name, so a fetch that added
// or removed one changed the revset and resubmitted the log under the user
// (cursor, checks and a half-typed draft reset), and the result was unknown
// until the bookmark list had loaded.
export function buildVisibilityRevset(vis: RemoteVisibility, base = ''): string {
  const parts: string[] = []
  for (const [remote, entry] of Object.entries(vis)) {
    const r = `exact:${revsetQuote(remote)}`
    if (entry.visible) {
      parts.push(entry.hidden?.length
        ? `remote_bookmarks(~(${exactNames(entry.hidden)}), ${r})`
        : `remote_bookmarks(remote=${r})`)
    } else if (entry.shown?.length) {
      parts.push(`remote_bookmarks(${exactNames(entry.shown)}, ${r})`)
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
  vr: string,
  prev: string | undefined,
  currentFilter: string,
): { nextPrev: string | undefined; apply: string | null } {
  // First fire. loadLog at mount handles the initial load; applying here
  // would double-request.
  if (prev === undefined) return { nextPrev: vr, apply: null }

  // Apply only if user is tracking visibility (filter still equals what
  // this effect last observed). User-cleared (''), user-custom ('mine()'),
  // or preset — all leave the effect dormant until they re-apply visibility.
  return { nextPrev: vr, apply: currentFilter === prev ? vr : null }
}
