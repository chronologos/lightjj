<script lang="ts">
  import { untrack } from 'svelte'
  import { prLabel, prRef, type Bookmark, type PullRequest, type RemoteVisibility, type RemoteVisibilityEntry } from './api'
  import { classifyBookmark, forgetOp, forgetRemotes, syncLabel, syncLabelAction, trackOptions, compareBookmarks, bookmarkSortTs, matchBookmark, type SyncState, type SortMode, type SortEntry, type TrackOption } from './bookmark-sync'
  import { fuzzyMatch } from './fuzzy'
  import { relativeTime } from './time-format'
  import { createConfirmGate } from './confirm-gate.svelte'
  import { createListCursor } from './list-cursor.svelte'
  import { isChord } from './keyboard-gate'
  import { isRemoteBookmarkVisible } from './remote-visibility'
  import type { BookmarkOp } from './BookmarkModal.svelte'

  /** Gates for context-menu items — same source of truth as the d/f/t keys.
   *  Precomputed here so App's menu builder doesn't duplicate the logic. */
  export interface BookmarkRowActions {
    jump: boolean
    del: boolean
    /** Tracked remote-only (delete-staged): `d` pushes the deletion instead
     *  of local-delete. One entry per tracked remote; [0] is the push target
     *  (jj git push is single-remote — user presses `d` again for the rest).
     *  Empty = local exists or untracked or conflicted → use `del`/none. */
    pushDelete: string[]
    /** Per-remote track/untrack toggles. Empty = nothing to do. */
    track: TrackOption[]
    /** Tracked remote names available to "Set local to remote@<X>". Populated
     *  ONLY when the bookmark is conflicted (the dominant trigger for this
     *  action — local diverged from remote and user wants to snap to remote).
     *  Empty otherwise to keep the menu clean for non-conflict cases. */
    setToRemote: string[]
  }

  interface GroupRow {
    kind: 'group'
    remote: string
    label: string
    count: number
    expanded: boolean
    visibility: RemoteVisibilityEntry | null  // null = local (no toggle)
  }

  interface BookmarkRow {
    kind: 'bookmark'
    bm: Bookmark
    sync: SyncState
    remote: string
    visibleInLog: boolean
    // commit_id to jump to on click/Enter. For remote-group rows this is the
    // scoped remote's commit_id — display (shownRemote) and click must agree.
    // Falls back to bm.commit_id (LOCAL group, or remote entry without one).
    jumpTarget?: string
  }

  type PanelRow = GroupRow | BookmarkRow

  interface Props {
    bookmarks: Bookmark[]
    loading: boolean
    error: string
    defaultRemote: string
    allRemotes: string[]
    remoteVisibility: RemoteVisibility
    prByBookmark: Map<string, PullRequest>
    /** Commit_id of the graph's selected revision — rows whose jumpTarget
     *  matches get an amber tint (bidirectional: click bookmark → graph
     *  highlights, click graph → bookmark highlights). */
    graphCommitId?: string
    onjump: (bm: Bookmark, commitId?: string) => void
    onexecute: (op: BookmarkOp) => void
    onrefresh: () => void
    onclose: () => void
    onvisibilitychange: (vis: RemoteVisibility) => void
    oncontextmenu?: (bm: Bookmark, actions: BookmarkRowActions, x: number, y: number, jumpTarget?: string) => void
    ontrackmenu?: (bm: Bookmark, opts: TrackOption[], x: number, y: number) => void
  }

  let { bookmarks, loading, error, defaultRemote, allRemotes, remoteVisibility, prByBookmark, graphCommitId, onjump, onexecute, onrefresh, onclose, onvisibilitychange, oncontextmenu, ontrackmenu }: Props = $props()

  let query: string = $state('')
  let inputEl: HTMLInputElement | undefined = $state(undefined)
  let listEl: HTMLDivElement | undefined = $state(undefined)
  let inputFocused: boolean = $state(false)

  // Sort mode persists across the per-view remount (panel mounts via {#if
  // activeView === 'branches'}, so component-local state resets each visit)
  // and across reloads. localStorage is the right tier — a client-only UI
  // preference, not server config.
  const SORT_KEY = 'lightjj.bookmarkSort'
  const SORT_MODES: { id: SortMode; label: string }[] = [
    { id: 'priority', label: 'Priority' },
    { id: 'recent', label: 'Recent' },
    { id: 'name', label: 'Name' },
  ]
  function loadSortMode(): SortMode {
    const v = (typeof localStorage !== 'undefined' && localStorage.getItem(SORT_KEY)) || ''
    return SORT_MODES.some(m => m.id === v) ? (v as SortMode) : 'priority'
  }
  let sortMode: SortMode = $state(loadSortMode())
  function setSortMode(m: SortMode) {
    sortMode = m
    try { localStorage.setItem(SORT_KEY, m) } catch { /* private mode / quota — preference is best-effort */ }
  }

  const confirm = createConfirmGate<'d' | 'f' | 't'>()

  // Cursor/hover/keydown core via the shared factory. The factory also owns
  // the bounds clamp (collapsing a group via Enter shrinks panelRows without
  // changing bookmarks — without the clamp, the cursor lands past the end and
  // d/f/t/e silently no-op). Domain keys (e/d/f/t/r) layer on in handleKeydown.
  // Disarm-on-selection-change comes from the `selected` $effect below, NOT
  // from an onNav hook — clamped nav (j at the last row) keeps a pending
  // confirm armed, matching pre-factory behavior.
  const cursor = createListCursor({
    count: () => panelRows.length,
    container: () => listEl,
    inputFocused: () => inputFocused,
    onLeaveInput: () => listEl?.focus(),
    onEnter: (e) => {
      e.stopPropagation()
      confirm.disarm()
      if (selected?.kind === 'group') {
        const next = new Set(expandedGroups)
        if (next.has(selected.remote)) next.delete(selected.remote)
        else next.add(selected.remote)
        expandedGroups = next
      } else if (can.jump && selected?.kind === 'bookmark') {
        onjump(selected.bm, selected.jumpTarget)
      }
    },
    onEscape: (e) => {
      e.stopPropagation()
      if (confirm.armed) { confirm.disarm(); return }
      if (query) { query = ''; listEl?.focus(); return }
      onclose()
    },
    onSlash: () => {
      confirm.disarm()
      inputEl?.focus()
    },
    hoverMovesCursor: true,
  })

  let expandedGroups = $state(new Set<string>(['.']))

  // Group-level toggle: the whole remote on, or all of it off. Either way the
  // per-bookmark lists go — ON means "show all of this remote" (a leftover
  // hidden list would claim "visible" while still hiding some), OFF means none.
  function toggleGroupVisibility(remote: string) {
    onvisibilitychange({ ...remoteVisibility, [remote]: { visible: !remoteVisibility[remote]?.visible } })
  }

  // Toggle a single bookmark's visibility. Which list it lands in follows the
  // remote's group eye (isRemoteBookmarkVisible):
  //  - remote shown as a whole → `hidden`, the exceptions; a branch fetched
  //    later shows up, as the rest of the remote does
  //  - remote off → `shown`, the bookmarks picked one by one; a branch fetched
  //    later stays out (it used to be recorded as "everything else hidden",
  //    so anything fetched afterwards appeared by itself)
  function toggleBookmarkVisibility(remote: string, name: string) {
    const entry = remoteVisibility[remote]
    const flip = (list: string[] | undefined) =>
      list?.includes(name) ? list.filter(n => n !== name) : [...(list ?? []), name]
    const next: RemoteVisibilityEntry = entry?.visible
      ? { visible: true, hidden: flip(entry.hidden) }
      : { visible: false, shown: flip(entry?.shown) }
    onvisibilitychange({ ...remoteVisibility, [remote]: next })
  }

  // Auto-expand newly discovered remote groups
  $effect(() => {
    void allRemotes  // tracked dep
    const current = untrack(() => expandedGroups)  // untrack avoids self-loop
    const next = new Set(current)
    let changed = false
    for (const r of allRemotes) {
      if (!next.has(r)) { next.add(r); changed = true }
    }
    if (changed) expandedGroups = next
  })

  // Classify + sort a group's bookmarks in one place. `remote` undefined =
  // LOCAL group (unscoped); a remote name scopes the sync state AND the
  // recency key to that remote's ref so display, sort, and jumpTarget agree.
  function sortedEntries(bms: Bookmark[], remote?: string): SortEntry[] {
    const entries = bms.map(bm => ({ bm, sync: classifyBookmark(bm, remote), ts: bookmarkSortTs(bm, remote) }))
    return entries.sort((a, b) => compareBookmarks(sortMode, a, b))
  }

  let panelRows = $derived.by((): PanelRow[] => {
    const result: PanelRow[] = []

    // 1. Local group
    const localBms = bookmarks.filter(bm => bm.local)
    const filteredLocal = query ? localBms.filter(b => matchBookmark(query, b, fuzzyMatch)) : localBms
    result.push({
      kind: 'group', remote: '.', label: 'LOCAL',
      count: filteredLocal.length, expanded: expandedGroups.has('.'),
      visibility: null,
    })
    if (expandedGroups.has('.')) {
      for (const entry of sortedEntries(filteredLocal)) {
        // Conflicted bookmarks have no commit_id (the ref points at multiple
        // commits). Jump to added_targets[0] — for 1-side conflicts (delete
        // in one op, move in concurrent op) this is THE target; for multi-
        // side it's at least reachable. Without this, conflict rows are
        // dead in LOCAL group — can.jump's jumpTarget fallback was written
        // for remote-group rows only.
        const jumpTarget = entry.bm.conflict ? entry.bm.added_targets?.[0] : undefined
        result.push({ kind: 'bookmark', bm: entry.bm, sync: entry.sync, remote: '.', visibleInLog: true, jumpTarget })
      }
    }

    // 2. Per-remote groups — includes bookmarks that ALSO have local presence
    for (const remote of allRemotes) {
      const visEntry = remoteVisibility[remote]
      const remoteBms = bookmarks.filter(bm => bm.remotes?.some(r => r.remote === remote))
      const filtered = query ? remoteBms.filter(b => matchBookmark(query, b, fuzzyMatch)) : remoteBms
      result.push({
        kind: 'group', remote, label: remote.toUpperCase(),
        count: filtered.length, expanded: expandedGroups.has(remote),
        visibility: visEntry ?? { visible: false },
      })
      if (expandedGroups.has(remote)) {
        for (const entry of sortedEntries(filtered, remote)) {
          const bm = entry.bm
          // jumpTarget is the scoped remote's commit_id: display and click
          // must agree on which commit they mean.
          const scoped = bm.remotes?.find(r => r.remote === remote)
          result.push({
            kind: 'bookmark', bm, sync: entry.sync, remote,
            visibleInLog: isRemoteBookmarkVisible(visEntry, bm.name),
            jumpTarget: scoped?.commit_id ?? bm.commit_id,
          })
        }
      }
    }
    return result
  })

  let selected = $derived(panelRows[cursor.index] as PanelRow | undefined)

  // Per-bookmark action gates. Factored out of the keyboard-selection
  // $derived so context-menu can compute them for the RIGHT-CLICKED row
  // (not the keyboard-selected one). jumpTarget is folded IN (not a
  // compensating-read at each consumer) — the 3-gate spread (here +
  // onclick + jumpToBookmark) was the failure mode that let a partial
  // conflict-jump fix through; single source of truth prevents that.
  function computeActions(bm: Bookmark, jumpTarget?: string): BookmarkRowActions {
    // Delete-staged: no local, but tracked remote(s) still exist. `d` pushes
    // the deletion (network op). Untracked remote-only is left alone —
    // pushing -b <name> would implicitly TRACK it, not delete. Conflicted
    // refs are excluded too (jj refuses to push conflicts; resolve first).
    const pushDelete = !bm.local && !bm.conflict
      ? (bm.remotes ?? []).filter(r => r.tracked).map(r => r.remote)
      : []
    // setToRemote: the conflict-resolution affordance. Only the conflicted
    // case is in scope — outside conflict, regular move/advance covers it.
    // bm.local must exist (you can't "set local to remote" if there's no
    // local ref to set; that's just `track`).
    //
    // commit_id !== "" filter is load-bearing: delete-staged tracked remotes
    // (parser preserves them with empty commit_id; see jj/bookmark.go) would
    // otherwise be offered, then `jj bookmark set -r <name>@<remote>` returns
    // "Revision doesn't exist" because the remote ref no longer points anywhere.
    // This is the EXACT scenario the feature targets (upstream deleted, local
    // diverged → conflict) so the filter is essential, not paranoia.
    const setToRemote = bm.conflict && bm.local
      ? (bm.remotes ?? []).filter(r => r.tracked && r.commit_id !== '').map(r => r.remote)
      : []
    return {
      // jumpTarget covers: remote-group rows (scoped commit_id), LOCAL-group
      // conflict rows (added_targets[0]). bm.commit_id covers LOCAL non-conflict.
      jump: !!jumpTarget || !!bm.commit_id,
      del: !!bm.local,
      pushDelete,
      track: trackOptions(bm),
      setToRemote,
    }
  }

  // Single computeActions() call; both can and trackInfo derive from it.
  let selActions = $derived(
    selected?.kind === 'bookmark' ? computeActions(selected.bm, selected.jumpTarget) : null
  )
  let trackInfo = $derived(selActions?.track ?? [])

  let can = $derived({
    jump: selActions?.jump ?? false,
    del: selActions?.del ?? false,
    pushDelete: selActions?.pushDelete ?? [],
    forget: selected?.kind === 'bookmark',
    track: trackInfo.length > 0,
  })

  // Reload can reorder rows (sync state changed → different priority).
  // Restore selection by (name, remote) when bookmarks prop changes. Tracking
  // both fields means selecting `main` in the UPSTREAM group restores there,
  // not to the LOCAL row with the same name. untrack() on index/panelRows so
  // j/k doesn't trigger this (would immediately restore the pre-j index).
  // (The bounds clamp for group-collapse shrinkage lives in the cursor factory.)
  let lastSelectedName: string | undefined
  let lastSelectedRemote: string | undefined
  $effect(() => {
    void bookmarks // tracked dep: reload reorders, restore needed
    untrack(() => {
      if (lastSelectedName) {
        const i = panelRows.findIndex(r =>
          r.kind === 'bookmark' && r.bm.name === lastSelectedName && r.remote === lastSelectedRemote
        )
        if (i >= 0) cursor.index = i
      }
    })
  })
  $effect(() => {
    lastSelectedName = selected?.kind === 'bookmark' ? selected.bm.name : undefined
    lastSelectedRemote = selected?.kind === 'bookmark' ? selected.remote : undefined
  })

  // Disarm when selection changes (keyboard OR mouse OR reload-deleted-row).
  // Identity change, not value — rows rederive gives new wrapper objects.
  $effect(() => {
    void selected
    confirm.disarm()
  })

  // Auto-focus list on mount so j/k work immediately. Panel is mounted via
  // {#if activeView === 'branches'} so mount = view entry.
  $effect(() => {
    listEl?.focus()
  })

  function fire(op: BookmarkOp) {
    confirm.disarm()
    onexecute(op)
  }

  // Exported for App.svelte focus-independent dispatch. When focus drifts
  // (toolbar click), element onkeydown doesn't fire but App's window listener
  // does — it calls this directly. Returns true if handled (App checks
  // e.defaultPrevented).
  export function handleKeydown(e: KeyboardEvent) {
    // Nav (j/k/arrows), Enter, Escape, '/' route through the cursor factory.
    if (cursor.handleKey(e)) return
    // Chords belong to the browser and App (⌘F find, Ctrl+D/E diff scroll),
    // never to the single-letter actions below: a second Ctrl+D used to
    // delete the bookmark. Like any other unhandled key, a chord disarms.
    if (isChord(e)) { confirm.disarm(); return }

    const row = selected

    if (e.key === 'e') {
      if (inputFocused) return
      e.preventDefault()
      const eRow = panelRows[cursor.index]
      if (!eRow) return
      if (eRow.kind === 'group' && eRow.visibility) {
        toggleGroupVisibility(eRow.remote)
      } else if (eRow.kind === 'bookmark' && eRow.remote !== '.') {
        toggleBookmarkVisibility(eRow.remote, eRow.bm.name)
      }
      return
    }

    // Claim panel-owned keys even when nothing is selected (empty list,
    // initial load) so they don't fall through to App's global t=theme,
    // f=fetch etc. Default case's disarm is harmless when nothing armed.
    if (inputFocused) return
    if (!row) {
      if (['d', 'f', 't', 'r'].includes(e.key)) e.preventDefault()
      return
    }
    // Guard d/f/t against GroupRow — only meaningful for bookmark rows
    if (selected?.kind !== 'bookmark') {
      if (['d', 'f', 't'].includes(e.key)) e.preventDefault()
      if (e.key === 'r') {
        e.preventDefault()
        confirm.disarm()
        onrefresh()
      }
      return
    }
    switch (e.key) {
      case 'r':
        e.preventDefault()
        confirm.disarm()
        onrefresh()
        return
      case 'd':
        e.preventDefault()
        if (!can.del && !can.pushDelete[0]) { confirm.disarm(); return }
        if (confirm.gate('d', true)) return
        if (can.pushDelete[0]) {
          fire({ action: 'push-delete', bookmark: selected.bm.name, remote: can.pushDelete[0] })
        } else {
          fire({ action: 'delete', bookmark: selected.bm.name })
        }
        return
      case 'f':
        e.preventDefault()
        if (confirm.gate('f', true)) return
        fire(forgetOp(selected.bm))
        return
      case 't': {
        e.preventDefault()
        const opts = trackInfo
        if (opts.length === 0) { confirm.disarm(); return }
        if (opts.length === 1) {
          // Single-remote: preserve current immediate-fire + confirm ergonomics.
          const t = opts[0]
          if (confirm.gate('t', t.action === 'untrack')) return
          fire({ action: t.action, bookmark: selected.bm.name, remote: t.remote })
          return
        }
        // Multi-remote: open submenu at the active row's right edge.
        confirm.disarm()
        const rect = listEl?.querySelector(`[data-idx="${cursor.index}"]`)?.getBoundingClientRect()
        ontrackmenu?.(selected.bm, opts,
          rect ? rect.right - 40 : window.innerWidth / 2,
          rect ? rect.top + rect.height / 2 : window.innerHeight / 2)
        return
      }
      default:
        confirm.disarm()
    }
  }

  // Dot color per sync kind. Uses existing palette vars.
  // `secondary` is amber (not red): default remote is fine, only a secondary
  // is off — red would overstate severity and crowd out real trouble.
  const DOT_CLASS: Record<SyncState['kind'], string> = {
    'conflict': 'bp-dot-red',
    'diverged': 'bp-dot-red',
    'ahead': 'bp-dot-amber',
    'behind': 'bp-dot-blue',
    'secondary': 'bp-dot-amber',
    'local-only': 'bp-dot-gray',
    'remote-only': 'bp-dot-hollow',
    'synced': 'bp-dot-green',
  }
</script>

{#snippet commitLine(ref: import('./api').BookmarkRemote, isRemote: boolean)}
  <div class="bp-commit-line" class:bp-commit-remote={isRemote}>
    <span class="bp-cid">{ref.commit_id.slice(0, 8)}</span>
    <span class="bp-desc" class:placeholder-text={!ref.description}>{ref.description || '(no description)'}</span>
    {#if ref.author_name && !ref.mine}<span class="bp-author" title="authored by {ref.author_email}">{ref.author_name}</span>{/if}
    {#if ref.commit_ts}<span class="bp-ago" title="committed {new Date(ref.commit_ts * 1000).toLocaleString()}">{relativeTime(ref.commit_ts * 1000)}</span>{/if}
    {#if isRemote}<span class="bp-remote-tag">@{ref.remote}</span>{/if}
  </div>
{/snippet}

{#snippet eyeIcon(visible: boolean)}
  <!-- Stroke-only SVG (inherits currentColor). The diagonal slash is drawn
       only when hidden — shape distinction in addition to opacity, so the
       state reads at a glance without hovering. -->
  <svg width="14" height="14" viewBox="0 0 24 24" fill="none"
       stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">
    <path d="M1 12s4-7 11-7 11 7 11 7-4 7-11 7-11-7-11-7z"/>
    <circle cx="12" cy="12" r="3"/>
    {#if !visible}<path d="M3 3l18 18"/>{/if}
  </svg>
{/snippet}

<!-- svelte-ignore a11y_no_noninteractive_element_interactions --
     keydown is delegated here so filter-input and listbox share handlers;
     the focusable listbox child holds actual focus. -->
<div class="bp-root" onkeydown={handleKeydown} role="region" aria-label="Bookmarks panel">
  <div class="bp-header">
    <input
      bind:this={inputEl}
      bind:value={query}
      class="bp-filter"
      type="text"
      placeholder="Filter… name, or author:bob (/ to focus)"
      oninput={() => { cursor.index = 0 }}
      onfocus={() => { inputFocused = true }}
      onblur={() => { inputFocused = false }}
    />
    <div class="seg bp-sort" role="radiogroup" aria-label="Sort bookmarks">
      {#each SORT_MODES as m}
        <button
          class="seg-btn"
          class:active={sortMode === m.id}
          role="radio"
          aria-checked={sortMode === m.id}
          title="Sort by {m.label.toLowerCase()}"
          onclick={() => setSortMode(m.id)}
        >{m.label}</button>
      {/each}
    </div>
    <span class="bp-count">{panelRows.filter(r => r.kind === 'bookmark').length}</span>
  </div>

  <!-- Hover moves the cursor via the factory's delegated mousemove (no
       per-row handlers, no :hover). -->
  <div
    bind:this={listEl}
    class="bp-list"
    role="listbox"
    tabindex="0"
    aria-label="Bookmarks"
    aria-activedescendant={selected ? `bp-row-${cursor.index}` : undefined}
    onmousemove={cursor.onRowsMouseMove}
    onmouseleave={cursor.onRowsMouseLeave}
  >
    {#if loading && bookmarks.length === 0}
      <div class="bp-empty">Loading...</div>
    {:else if error && bookmarks.length === 0}
      <div class="bp-empty bp-error" role="alert">{error}</div>
    {:else if panelRows.length === 0}
      <div class="bp-empty">{query ? 'No matching bookmarks' : 'No bookmarks'}</div>
    {:else}
      {#if error}
        <!-- A reload that got no answer: the list stays (App's loader). -->
        <div class="bp-error bp-reload-error" role="alert">Couldn't reload this list, so it may be out of date: {error}</div>
      {/if}
      {#each panelRows as row, i (row.kind === 'group' ? `g:${row.remote}` : `b:${row.remote}:${row.bm.name}`)}
        {#if row.kind === 'group'}
          <!-- svelte-ignore a11y_click_events_have_key_events -- Enter handled on panel -->
          <div
            id="bp-row-{i}"
            class="bp-group-row"
            class:bp-row-active={i === cursor.index}
            data-idx={i}
            onclick={() => {
              const next = new Set(expandedGroups)
              if (next.has(row.remote)) next.delete(row.remote)
              else next.add(row.remote)
              expandedGroups = next
            }}
            role="option"
            tabindex="-1"
            aria-selected={i === cursor.index}
          >
            <span class="bp-chevron">{row.expanded ? '▼' : '▶'}</span>
            <span class="bp-group-label">{row.label}</span>
            <span class="bp-group-count">({row.count})</span>
            {#if row.visibility}
              {@const some = row.visibility.visible ? !!row.visibility.hidden?.length : !!row.visibility.shown?.length}
              <button class="bp-eye" class:bp-eye-off={!row.visibility.visible} class:bp-eye-some={some}
                onclick={(ev: MouseEvent) => { ev.stopPropagation(); toggleGroupVisibility(row.remote) }}
                title={row.visibility.visible
                  ? (some ? 'Some bookmarks hidden — hide the whole remote from revision graph' : 'Hide from revision graph')
                  : (some ? 'Some bookmarks shown — show the whole remote in revision graph' : 'Show in revision graph')}>
                {@render eyeIcon(row.visibility.visible)}
              </button>
            {/if}
          </div>
        {:else}
          <!-- Remote-group rows scope to THIS group's remote entry; LOCAL group
               uses the first tracked remote for sync context. Without this, the
               UPSTREAM > main row showed `origin 2d37a09e` — the row.remote
               context was computed but never used to select which remote's
               commit_id/sync state to render. -->
          {@const scopedRemote = row.remote !== '.' ? row.bm.remotes?.find(r => r.remote === row.remote) : undefined}
          {@const trackedRemote = row.bm.remotes?.find(r => r.tracked)}
          {@const shownRemote = scopedRemote ?? trackedRemote ?? row.bm.remotes?.[0]}
          {@const label = syncLabel(row.sync, shownRemote?.remote ?? defaultRemote)}
          {@const syncAction = syncLabelAction(row.sync, shownRemote?.remote)}
          {@const local = row.remote === '.' ? row.bm.local : undefined}
          {@const diverged = local && shownRemote && local.commit_id !== shownRemote.commit_id}
          {@const primaryCid = local?.commit_id ?? shownRemote?.commit_id}
          {@const extraRemotes = row.remote === '.' ? (row.bm.remotes ?? []).filter(r => r !== shownRemote && r.commit_id && r.commit_id !== primaryCid) : []}
          {@const pr = prByBookmark.get(row.bm.name)}
          {@const matchesGraph = !!graphCommitId && (row.jumpTarget ?? row.bm.commit_id) === graphCommitId}
          <!-- svelte-ignore a11y_click_events_have_key_events -- Enter handled on panel -->
          <div
            id="bp-row-{i}"
            class="bp-row bp-bookmark-row"
            class:bp-row-active={i === cursor.index}
            class:bp-row-matches-graph={matchesGraph}
            class:bp-row-hidden={!row.visibleInLog && row.remote !== '.'}
            data-idx={i}
            onclick={() => { if (row.jumpTarget ?? row.bm.commit_id) onjump(row.bm, row.jumpTarget) }}
            oncontextmenu={oncontextmenu ? (e: MouseEvent) => {
              e.preventDefault()
              confirm.disarm() // right-click cancels any pending double-press confirm
              cursor.index = i // sync keyboard selection to right-clicked row
              oncontextmenu!(row.bm, computeActions(row.bm, row.jumpTarget), e.clientX, e.clientY, row.jumpTarget)
            } : undefined}
            role="option"
            tabindex="-1"
            aria-selected={i === cursor.index}
          >
            <span class="bp-dot {DOT_CLASS[row.sync.kind]}"></span>
            <span class="bp-name">
              {row.bm.name}
              {#if pr}
                <a class="bp-pr-badge" class:is-draft={pr.is_draft}
                   href={pr.url} target="_blank" rel="noopener"
                   onclick={(e) => e.stopPropagation()}
                   title={prLabel(pr)}>
                  {prRef(pr)}
                </a>
              {/if}
            </span>
            {#if syncAction}
              <!-- Ahead/behind state: the sync label IS the action.
                   behind → fast-forward local to remote (set-to-remote)
                   ahead  → push this bookmark to that remote
                   stopPropagation: row onclick is the jump action; without
                   this, clicking the label would also jump. -->
              <button
                class="bp-sync bp-sync-action"
                onclick={(e) => {
                  e.stopPropagation()
                  onexecute(syncAction.kind === 'fast-forward'
                    ? { action: 'set-to-remote', bookmark: row.bm.name, remote: syncAction.remote }
                    : { action: 'push', bookmark: row.bm.name, remote: syncAction.remote })
                }}
                title={syncAction.kind === 'fast-forward'
                  ? `Fast-forward ${row.bm.name} to ${row.bm.name}@${syncAction.remote}`
                  : `Push ${row.bm.name} to ${syncAction.remote}`}
              >
                {label}
              </button>
            {:else}
              <span class="bp-sync" class:bp-sync-conflict={row.sync.kind === 'conflict'}>{label}</span>
            {/if}

            <div class="bp-commits">
              {#if row.sync.kind === 'conflict'}
                {#each row.bm.added_targets ?? [] as cid}
                  <div class="bp-commit-line">
                    <span class="bp-cid bp-cid-conflict">+{cid.slice(0, 8)}</span>
                  </div>
                {/each}
              {:else if diverged}
                {@render commitLine(local, false)}
                {@render commitLine(shownRemote, true)}
              {:else if local}
                {@render commitLine(local, false)}
              {:else if shownRemote}
                {@render commitLine(shownRemote, true)}
              {:else}
                <span class="bp-cid">—</span>
              {/if}
              {#each extraRemotes as extra}
                {@render commitLine(extra, true)}
              {/each}
            </div>

            {#if row.remote !== '.'}
              <button class="bp-eye bp-eye-inline" class:bp-eye-off={!row.visibleInLog}
                onclick={(ev: MouseEvent) => {
                  ev.stopPropagation()
                  toggleBookmarkVisibility(row.remote, row.bm.name)
                }}
                title={row.visibleInLog ? 'Hide from revision graph' : 'Show in revision graph'}>
                {@render eyeIcon(row.visibleInLog)}
              </button>
            {/if}
          </div>
        {/if}
      {/each}
    {/if}
  </div>

  <div class="key-footer">
    {#if confirm.armed === 'd'}
      <span class="bp-confirm">
        <kbd>d</kbd> again to
        {#if can.pushDelete[0]}
          push delete <b>{selected?.kind === 'bookmark' ? selected.bm.name : ''}</b> → {can.pushDelete[0]}
          {#if can.pushDelete.length > 1}<span class="bp-more">(+{can.pushDelete.length - 1} more)</span>{/if}
        {:else}
          delete <b>{selected?.kind === 'bookmark' ? selected.bm.name : ''}</b>
        {/if}
        · Esc to cancel
      </span>
    {:else if confirm.armed === 'f'}
      <!-- Names each remote bookmark the forget reaches, whichever remote's row this is. -->
      {@const bm = selected?.kind === 'bookmark' ? selected.bm : undefined}
      {@const target = bm ? forgetRemotes(bm).map(r => `${bm.name}@${r}`).join(', ') || bm.name : ''}
      <span class="bp-confirm"><kbd>f</kbd> again to forget <b>{target}</b> · Esc to cancel</span>
    {:else if confirm.armed === 't'}
      <span class="bp-confirm"><kbd>t</kbd> again to untrack <b>{selected?.kind === 'bookmark' ? selected.bm.name : ''}</b>@{trackInfo[0]?.remote} · Esc to cancel</span>
    {:else}
      <span class:dim={!can.jump}><kbd>⏎</kbd> jump</span>
      <span class:dim={!can.del && !can.pushDelete[0]}>
        <kbd>d</kbd>
        {#if can.pushDelete[0]}push delete → {can.pushDelete[0]}{:else}delete{/if}
      </span>
      <span class:dim={!can.forget}><kbd>f</kbd> forget</span>
      <span class:dim={!can.track}>
        <kbd>t</kbd>
        {#if trackInfo.length === 1}
          {trackInfo[0].action} <span class="bp-remote">({trackInfo[0].remote})</span>
        {:else if trackInfo.length > 1}
          track/untrack…
        {:else}
          track
        {/if}
      </span>
      <!-- dim when `e` would no-op: no selection, LOCAL group header, or a LOCAL bookmark row.
           Remote-group bookmarks are always toggleable now (hidden-remote → allowlist flip). -->
      <span class:dim={!selected || (selected.kind === 'group' && !selected.visibility) || (selected.kind === 'bookmark' && selected.remote === '.')}><kbd>e</kbd> eye</span>
      <span><kbd>r</kbd> refresh</span>
      <span><kbd>/</kbd> filter</span>
    {/if}
  </div>
</div>

<style>
  .bp-root {
    display: flex;
    flex-direction: column;
    height: 100%;
    background: var(--base);
    outline: none;
    /* Parent is display:flex — without this the panel shrinks to content */
    flex: 1;
    min-width: 0;
  }

  .bp-header {
    display: flex;
    align-items: center;
    gap: 12px;
    padding: 10px 16px;
    border-bottom: 1px solid var(--surface0);
    background: var(--mantle);
  }

  .bp-filter {
    flex: 0 1 340px;
    min-width: 0;
    background: var(--base);
    color: var(--text);
    border: 1px solid var(--surface0);
    border-radius: 4px;
    padding: 6px 10px;
    font-family: inherit;
    font-size: var(--font-size);
    outline: none;
  }

  .bp-filter:focus { border-color: var(--blue); }
  .bp-filter::placeholder { color: var(--text-faint); }

  .bp-count {
    font-size: var(--fs-sm);
    color: var(--overlay0);
    padding: 2px 8px;
    background: var(--surface0);
    border-radius: 10px;
    flex-shrink: 0;
  }

  /* Sort segmented control — sizing/spacing only; .seg/.seg-btn/.active chrome
     comes from theme.css. */
  .bp-sort {
    flex-shrink: 0;
    margin-left: auto;
    font-size: var(--fs-sm);
  }

  .bp-list {
    flex: 1;
    min-height: 0;
    overflow-y: auto;
    outline: none;
    user-select: none;
  }

  .bp-group-row {
    display: flex;
    align-items: center;
    gap: 8px;
    padding: 6px 14px;
    background: var(--mantle);
    font-size: var(--fs-sm);
    font-weight: 600;
    color: var(--subtext0);
    text-transform: uppercase;
    letter-spacing: 0.5px;
    cursor: pointer;
    user-select: none;
  }
  .bp-group-row.bp-row-active {
    background: var(--surface0);
  }
  .bp-chevron {
    font-size: var(--fs-2xs);
    width: 10px;
    text-align: center;
  }
  .bp-group-count {
    font-size: var(--fs-2xs);
    color: var(--overlay0);
    font-weight: normal;
    text-transform: none;
  }

  .bp-eye {
    margin-left: auto;
    background: none;
    border: none;
    cursor: pointer;
    padding: 2px;
    opacity: 0.7;
    color: var(--text);
    display: inline-flex;
    align-items: center;
  }
  .bp-eye:hover { opacity: 1; color: var(--mauve); }
  .bp-eye-off { opacity: 0.35; }
  /* The group eye of a remote with per-bookmark picks or exceptions. */
  .bp-eye-off.bp-eye-some { opacity: 0.6; }
  .bp-eye-off:hover { opacity: 0.6; }
  .bp-eye-off.bp-eye-some:hover { opacity: 0.85; }
  .bp-eye-inline {
    flex-shrink: 0;
  }
  .bp-eye svg { display: block; }

  .bp-row {
    display: flex;
    align-items: flex-start;
    gap: 14px;
    padding: 8px 16px;
    font-size: var(--font-size);
    cursor: pointer;
    border-left: 2px solid transparent;
  }

  .bp-bookmark-row {
    padding-left: 28px;
  }

  .bp-row-active {
    background: var(--surface0);
    border-left-color: var(--blue);
  }

  /* Graph cursor points at this bookmark's commit. Amber (=active, Tier 1)
     right-border mirrors the graph's amber left-border selection — visual
     symmetry across the divider. Keyboard cursor (blue left-border) is
     independent; both can show. Source order after .bp-row-active = amber
     tint wins the cascade over active-gray. */
  .bp-row-matches-graph {
    background: var(--bg-selected);
    border-right: 2px solid var(--amber);
  }

  .bp-row-hidden {
    opacity: 0.4;
  }

  .bp-dot {
    width: 8px;
    height: 8px;
    margin-top: 5px;
    border-radius: 50%;
    flex-shrink: 0;
  }

  .bp-dot-green  { background: var(--green); }
  .bp-dot-amber  { background: var(--amber); }
  .bp-dot-blue   { background: var(--blue); }
  .bp-dot-red    { background: var(--red); }
  .bp-dot-gray   { background: var(--overlay0); }
  .bp-dot-hollow { background: transparent; border: 1px solid var(--overlay0); }

  .bp-name {
    width: 200px;
    flex-shrink: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    font-weight: 500;
  }

  .bp-sync {
    width: 100px;
    flex-shrink: 0;
    font-size: var(--fs-sm);
    color: var(--subtext0);
    text-align: left;
  }

  .bp-sync-conflict { color: var(--red); font-weight: 500; }

  /* Clickable sync label (behind / secondary-behind) — fast-forward to remote.
     <button> reset: inherit the .bp-sync layout but strip native chrome.
     Dotted underline + cursor signals "actionable text" without adding a
     button-shaped element to every behind row (would be visually noisy). */
  .bp-sync-action {
    border: none;
    background: none;
    padding: 0;
    font: inherit;
    cursor: pointer;
    text-decoration: underline dotted;
    text-underline-offset: 3px;
  }
  .bp-sync-action:hover {
    color: var(--accent);
    text-decoration-style: solid;
  }

  /* Commit column: flex-grows to fill remaining width. Stacked lines for
     diverged (local + remote) and conflict (one line per added_target). */
  .bp-commits {
    flex: 1;
    min-width: 0;
    display: flex;
    flex-direction: column;
    gap: 2px;
  }

  .bp-commit-line {
    display: flex;
    align-items: baseline;
    gap: 8px;
    min-width: 0;
  }

  .bp-cid {
    font-family: var(--font-mono, monospace);
    font-size: var(--fs-sm);
    color: var(--overlay0);
    flex-shrink: 0;
  }

  .bp-cid-conflict { color: var(--red); }

  .bp-desc {
    font-size: var(--fs-md);
    color: var(--subtext0);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    flex: 1;
    min-width: 0;
  }

  .bp-commit-remote .bp-cid { color: var(--blue); }
  .bp-commit-remote .bp-desc { color: var(--overlay1); }

  /* Tip-commit author (issue #19). Faint + truncated so it reads as metadata,
     not content; doubles as the target of the author filter. Shown only for
     OTHERS' commits (ref.mine suppresses it). flex-shrink:1 + min-width:0 so
     it yields to the description under width pressure — the description is the
     content, the author is metadata and must give way first. */
  .bp-author {
    font-size: var(--fs-xs);
    color: var(--text-faint);
    flex-shrink: 1;
    min-width: 0;
    max-width: 90px;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .bp-ago {
    font-size: var(--fs-xs);
    color: var(--text-faint);
    flex-shrink: 0;
    margin-right: 4px;
  }

  .bp-remote-tag {
    font-size: var(--fs-xs);
    color: var(--overlay0);
    padding: 0 5px;
    background: var(--surface0);
    border-radius: 3px;
    flex-shrink: 0;
  }

  .bp-pr-badge {
    display: inline-block;
    margin-left: 6px;
    padding: 0 6px;
    font-size: var(--fs-xs);
    font-weight: 600;
    background: var(--green);
    color: var(--crust);
    border-radius: 3px;
    text-decoration: none;
  }

  .bp-pr-badge.is-draft {
    background: var(--surface2);
    color: var(--subtext0);
  }

  .bp-remote { color: var(--overlay0); }
  .bp-more { color: var(--overlay0); font-weight: normal; margin-left: 4px; }

  .bp-confirm {
    color: var(--red);
    animation: bp-pulse var(--anim-duration) ease;
  }

  .bp-confirm b { font-weight: 600; }

  @keyframes bp-pulse {
    from { opacity: 0.4; }
    to { opacity: 1; }
  }


  .bp-empty {
    padding: 24px;
    color: var(--text-faint);
    text-align: center;
    font-size: var(--font-size);
  }

  .bp-error { color: var(--red); }
  .bp-reload-error { padding: 4px 12px; font-size: var(--fs-sm); }
</style>
