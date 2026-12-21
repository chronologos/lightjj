<script lang="ts">
  import { SvelteSet } from 'svelte/reactivity'
  import { createWindower, type VirtualItem } from './virtual.svelte'
  import { effectiveId, prLabel, prRef, type LogEntry, type PullRequest, type RemoteRef, type RemoteVisibility } from './api'
  import { targetModeLabel, type ModeKind, type RebaseMode, type SquashMode, type SplitMode, type MegamergeMode } from './modes.svelte'
  import { relativeTime } from './time-format'
  import GraphSvg from './GraphSvg.svelte'

  // All graph rows are height:18px (enforced below for graph pipe continuity —
  // see CLAUDE.md). Fixed-size virtualization is the simplest case: no dynamic
  // measurement, no ResizeObserver on items.
  const ROW_HEIGHT = 18

  interface Props {
    revisions: LogEntry[]
    selectedIndex: number
    checkedRevisions: SvelteSet<string>
    loading: boolean
    mutating: boolean
    viewLabel: string | null
    lastCheckedIndex: number
    /** false = not selected (the user kept unsaved edits). */
    onselect: (index: number) => boolean | void
    ontogglecheck: (changeId: string, index: number) => void
    onrangecheck: (from: number, to: number) => void
    oncontextmenu: (changeId: string, x: number, y: number) => void
    onresolvedivergence: (changeId: string) => void
    onnewfromchecked: () => void
    onabandonchecked: () => void
    onclearchecks: () => void
    onbookmarkclick: (name: string) => void
    /** Right-click on a bookmark badge — App builds the menu (Create PR…, etc.)
     *  per the "component emits the domain object" convention. Optional: absent
     *  in tests / harnesses that don't wire a menu. */
    onbookmarkcontextmenu?: (name: string, x: number, y: number) => void
    onworkspaceclick: (wsName: string) => void
    onworkspacecontextmenu: (wsName: string, x: number, y: number) => void
    /** Current workspace name — its badge renders dimmed/non-interactive (clicking would dup the active tab). */
    currentWorkspace: string
    rebase: RebaseMode
    squash: SquashMode
    split: SplitMode
    megamerge: MegamergeMode
    theme: string
    /** Bumps when ghostty themes lazy-load — see GraphSvg refreshPalette. */
    themeEpoch?: number
    prByBookmark: Map<string, PullRequest>
    impliedCommitIds: Set<string>
    remoteVisibility: RemoteVisibility
  }

  let {
    revisions, selectedIndex, checkedRevisions, loading, mutating, viewLabel, lastCheckedIndex,
    onselect, ontogglecheck, onrangecheck, oncontextmenu, onresolvedivergence,
    onnewfromchecked, onabandonchecked, onclearchecks,
    onbookmarkclick, onbookmarkcontextmenu, onworkspaceclick, onworkspacecontextmenu, currentWorkspace,
    rebase, squash, split, megamerge,
    theme, themeEpoch = 0, prByBookmark, impliedCommitIds, remoteVisibility,
  }: Props = $props()

  // At most one mode is active (App's enter* helpers cancel the others first).
  // The generic ModeBase fields (sources/hasDestination) drive the badge and
  // preview rows below; only LABEL text dispatches on kind.
  let activeMode = $derived(rebase.active ? rebase : squash.active ? squash : split.active ? split : megamerge.active ? megamerge : null)
  let anyModeActive = $derived(activeMode !== null)

  // Stale-while-revalidate: when we already have revisions, don't blank the
  // list during reloads — dim it and show a thin progress bar instead.
  // Covers both post-mutation reloads (mutating=true) and the log fetch
  // itself (loading=true). Initial load (no data) still shows the spinner.
  let isRefreshing = $derived((loading || mutating) && revisions.length > 0)

  // The scroll container — .panel-content has overflow-y:auto. Virtualizer
  // needs this (not .revision-list, which is the scrolled content). Also
  // serves querySelector('.graph-row.selected') — it's an ancestor of listEl.
  let scrollEl: HTMLDivElement | undefined = $state(undefined)


  interface FlatLine {
    gutter: string
    content?: string // text content for connector lines (e.g., "(elided revisions)")
    entryIndex: number
    eid: string     // effectiveId(commit) — precomputed; the snippet would
                    // otherwise re-call effectiveId() 4× per rendered row
    lineKey: string // semantic key ('node', 'bm', 'desc', 'g0', ...)
    isNode: boolean
    isBookmarkLine: boolean
    isDescLine: boolean
    isWorkingCopy: boolean
    isHidden: boolean
    isImmutable?: boolean
    isDivergent?: boolean
    nodeLane?: number // graph lane of this entry's node (for bookmark color hints)
  }

  const sourceModeLabel: Record<string, string> = { '-r': 'move', '-s': 'source', '-b': 'branch' }

  // Kind-keyed badge/preview text. The row template stays generic (isSource/
  // isTarget come from ModeBase.sources / .hasDestination); only the label
  // strings are per-mode. Thunks keep the reactive reads (sourceMode, review,
  // keepEmptied, …) inside the render.
  const sourceBadgeLabel: Record<ModeKind, () => string> = {
    rebase: () => sourceModeLabel[rebase.sourceMode],
    squash: () => 'from',
    split: () => split.review ? 'review' : 'split',
    megamerge: () => 'edit parents',
  }
  const targetBadgeLabel: Record<ModeKind, () => string> = {
    rebase: () => targetModeLabel[rebase.targetMode],
    squash: () => 'into',
    split: () => '',  // unreachable — hasDestination=false means no target row
    megamerge: () => 'parent',  // rendered on EACH row in the parent set
  }
  // jj command preview shown on the operative row's description line: the
  // destination row for rebase/squash, the source row itself for split
  // (in-place operation). rowChangeId is that row's change_id.
  const commandPreview: Record<ModeKind, (rowChangeId: string) => string> = {
    rebase: (dest) => `rebase ${rebase.sourceMode} ${rebase.sources.map(s => s.slice(0, 8)).join(' ')} ${rebase.targetMode} ${dest.slice(0, 8)}`,
    squash: (dest) => `jj squash --from ${squash.sources.map(s => s.slice(0, 8)).join(' --from ')} --into ${dest.slice(0, 8)}${squash.keepEmptied ? ' --keep-emptied' : ''}`,
    split: (src) => `jj split -r ${src.slice(0, 8)}${split.parallel ? ' --parallel' : ''}`,
    // Shown on the target (source) row — the parent set is picked across the
    // graph, not on one destination row.
    megamerge: () => `jj rebase -r ${megamerge.target.slice(0, 8)}${megamerge.parentIds.map(p => ` -d ${p.slice(0, 8)}`).join('')}`,
  }

  // Build a continuation gutter: replace node symbols with │, keep pipes and spaces
  const nodeChars = new Set(['@', '○', '◆', '×', '◌'])
  const GRAPH_COLORS = 8

  // Gutter transforms are pure over ~6-20 unique strings per log. flatLines
  // rebuilds on every loadLog (SSE refresh, mutation), calling these per row.
  // Memo survives across log reloads — same revision → same gutter.
  const nodeLaneMemo = new Map<string, number>()
  const continuationMemo = new Map<string, string>()

  /** Find the lane of the node character in a gutter string. */
  function findNodeLane(gutter: string): number {
    const cached = nodeLaneMemo.get(gutter)
    if (cached !== undefined) return cached
    let col = 0
    for (const ch of gutter) {
      if (nodeChars.has(ch)) {
        const lane = Math.floor(col / 2)
        nodeLaneMemo.set(gutter, lane)
        return lane
      }
      col++
    }
    nodeLaneMemo.set(gutter, 0)
    return 0
  }
  const branchChars = new Set(['─', '╮', '╯', '╭', '╰', '├', '┤'])

  function continuationGutter(gutter: string): string {
    const cached = continuationMemo.get(gutter)
    if (cached !== undefined) return cached
    let result = ''
    for (const ch of gutter) {
      if (nodeChars.has(ch)) result += '│'
      else if (branchChars.has(ch)) result += ' '
      else result += ch
    }
    continuationMemo.set(gutter, result)
    return result
  }

  // Parser already splits remote bookmarks into {name, remote} and filters
  // the @git colocation synthetic — all we do here is check visibility config.
  function isRemoteVisible(ref: RemoteRef, vis: RemoteVisibility): boolean {
    const entry = vis[ref.remote]
    if (!entry?.visible) return false
    if (entry.hidden?.includes(ref.name)) return false
    return true
  }

  // Compute max gutter width across all lines so we can pad gutters
  // to a uniform width, keeping descriptions vertically aligned.
  // Cap at MAX_GUTTER to prevent deep graphs from consuming too much space.
  const MAX_GUTTER = 12

  let maxGutterLen = $derived.by(() => {
    let max = 0
    for (const entry of revisions) {
      for (const gl of entry.graph_lines) {
        if (gl.gutter.length > max) max = gl.gutter.length
      }
    }
    return Math.min(max, MAX_GUTTER)
  })


  function padGutter(gutter: string): string {
    return gutter.length > maxGutterLen
      ? gutter.slice(0, maxGutterLen)
      : gutter.padEnd(maxGutterLen)
  }

  // Compute divergence offsets: for divergent commits sharing a change_id,
  // assign /0, /1, ... in jj's emission order (GlobalCommitPosition — NOT
  // commit_id sort; see divergence.go:65-68). `revisions` is already in that
  // order, so encounter order during iteration is correct.
  let divergenceOffsets = $derived.by(() => {
    const map = new Map<string, string>() // commit_id → "/N"
    const groups = new Map<string, string[]>() // change_id → [commit_id, ...]
    for (const entry of revisions) {
      if (!entry.commit.divergent) continue
      const cid = entry.commit.change_id
      if (!groups.has(cid)) groups.set(cid, [])
      groups.get(cid)!.push(entry.commit.commit_id)
    }
    for (const commitIds of groups.values()) {
      for (let i = 0; i < commitIds.length; i++) {
        map.set(commitIds[i], `/${i}`)
      }
    }
    return map
  })

  let flatLines = $derived.by(() => {
    const lines: FlatLine[] = []
    revisions.forEach((entry, i) => {
      const eid = effectiveId(entry.commit)
      // Semantic keys ('node', 'bm', 'desc', 'g0', ...) — adding/removing a
      // bookmark line doesn't shift sibling keys → stable {#each} reconciliation.
      let graphIdx = 0
      entry.graph_lines.forEach((gl, j) => {
        const isNode = gl.is_node ?? (j === 0)
        lines.push({
          gutter: padGutter(gl.gutter),
          content: gl.content || undefined,
          entryIndex: i, eid,
          lineKey: isNode ? 'node' : `g${graphIdx++}`,
          isNode,
          isBookmarkLine: false,
          isDescLine: false,
          isWorkingCopy: entry.commit.is_working_copy,
          isHidden: entry.commit.hidden,
          isImmutable: entry.commit.immutable,
          isDivergent: isNode && entry.commit.divergent,
        })
        if (isNode) {
          const contGutter = padGutter(continuationGutter(gl.gutter))
          const localBms = entry.bookmarks ?? []
          const visibleRemoteBms = (entry.remote_bookmarks ?? []).filter(r => isRemoteVisible(r, remoteVisibility))
          const hasLabels = (localBms.length + visibleRemoteBms.length + (entry.commit.working_copies?.length ?? 0)) > 0
          if (hasLabels) {
            lines.push({
              gutter: contGutter,
              entryIndex: i, eid, lineKey: 'bm',
              isNode: false,
              isBookmarkLine: true,
              isDescLine: false,
              isWorkingCopy: entry.commit.is_working_copy,
              isHidden: entry.commit.hidden,
              nodeLane: findNodeLane(gl.gutter),
            })
          }
          lines.push({
            gutter: contGutter,
            entryIndex: i, eid, lineKey: 'desc',
            isNode: false,
            isBookmarkLine: false,
            isDescLine: true,
            isWorkingCopy: entry.commit.is_working_copy,
            isHidden: entry.commit.hidden,
          })
        }
      })
    })
    return lines
  })

  // Every list size renders through the windower — small lists window to
  // "all rows", so there's no separate eager path. count and scrollEl passed
  // as getters → reactive without $effect glue. No untrack dance needed —
  // createWindower uses runes directly, not a self-notifying Svelte-4 store.
  const windower = createWindower({
    count: () => flatLines.length,
    scrollEl: () => scrollEl,
    rowHeight: ROW_HEIGHT,
    // Generous overscan — j/k navigation is the hot path, rendering a few
    // extra rows is cheaper than mount/unmount churn on every keypress.
    overscan: 10,
  })

  // The windower can't compute a window before the viewport is measured: the
  // first pre-effect render, and layout-engine-less environments (jsdom tests
  // — clientHeight is always 0 there). Synthesize a window over the first rows
  // so the list is never blank in those states; the real window takes over as
  // soon as the measurement effect reports a height (pre-paint in browsers).
  const FALLBACK_ROWS = 60
  let renderItems: VirtualItem[] = $derived.by(() => {
    if (windower.items.length > 0 || flatLines.length === 0) return windower.items
    const n = Math.min(flatLines.length, FALLBACK_ROWS)
    return Array.from({ length: n }, (_, i) => ({ index: i, start: i * ROW_HEIGHT }))
  })

  // Hover is tracked in JS, not via CSS :hover. The :hover pseudo-class
  // recomputes on every paint — layout shifts (error bar mount/unmount,
  // batch-actions bar toggle, scrollIntoView, post-rebase DOM reshuffle)
  // slide :hover onto whatever row is NOW under a stationary mouse. A
  // suppress-flag approach is whack-a-mole: every layout-affecting state
  // must be tracked, including parent state that isn't even a prop.
  //
  // mousemove fires ONLY on physical pointer movement (UI Events spec) —
  // never on layout shift. Hover state built on it cannot go stale. During
  // j/k + scrollIntoView, hoveredIndex stays at the row the mouse last
  // touched; if that row scrolls off-screen the highlight is simply
  // invisible. No phantom.
  //
  // Side benefit: entryIndex is per-revision, so hovering ANY row
  // (including connectors) highlights the whole revision group. This
  // replaces 8 sibling-chain :has() rules with one class selector.
  let hoveredIndex = $state(-1)
  function onListMouseMove(e: MouseEvent) {
    const row = (e.target as HTMLElement).closest<HTMLElement>('.graph-row')
    const idx = row ? Number(row.dataset.entry) : -1
    if (idx !== hoveredIndex) hoveredIndex = idx
  }
  function onListMouseLeave() {
    hoveredIndex = -1
  }

  // Scroll the selected node row into view. Deps: selectedIndex + flatLines
  // (via the findIndex scan) — the latter means post-loadLog reflow also
  // scrolls-to-selection, which is intentional. Always windower.scrollToIndex
  // — the selected row may not be in the DOM at all.
  $effect(() => {
    if (selectedIndex < 0) return
    // Selection is by entryIndex; windower scrolls by flatLines index.
    // findIndex is O(n) but n~1500 max = <2μs; cheaper than a $derived Map.
    const idx = flatLines.findIndex(l => l.isNode && l.entryIndex === selectedIndex)
    if (idx >= 0) windower.scrollToIndex(idx)
  })
</script>

<div class="panel revisions-panel">
  <div class="panel-header">
    <span class="panel-title">Revisions <kbd class="nav-hint">j</kbd><kbd class="nav-hint">k</kbd></span>
    <div class="view-toggle">
      {#if viewLabel}
        <span class="view-btn view-btn-active">{viewLabel}</span>
      {/if}
    </div>
    {#if revisions.length > 0}
      <span class="panel-badge">{revisions.length}{#if checkedRevisions.size > 0} ({checkedRevisions.size} checked){/if}</span>
    {/if}
  </div>
  {#if checkedRevisions.size > 0 && !anyModeActive}
    <div class="batch-actions-bar">
      <span class="batch-label">{checkedRevisions.size} checked</span>
      <button class="btn" onclick={onnewfromchecked} disabled={mutating} title="New from checked (n)">new</button>
      <button class="btn btn-danger" onclick={onabandonchecked} disabled={mutating} title="Abandon checked">abandon</button>
      <button class="btn" onclick={onclearchecks} title="Clear checks (Escape)">clear</button>
    </div>
  {/if}
  <!-- Always mounted (height reserved) to avoid 2px layout shift on refresh start/end -->
  <div class="refresh-bar" class:active={isRefreshing} aria-hidden="true"></div>
  <div class="panel-content" bind:this={scrollEl}>
    {#if loading && revisions.length === 0}
      <!-- Spinner only on INITIAL load. Refreshes keep showing stale content
           (dimmed + progress bar) so SSH-latency reloads don't blank the UI. -->
      <div class="empty-state">
        <div class="spinner"></div>
        <span>Loading revisions...</span>
      </div>
    {:else if revisions.length === 0}
      <div class="empty-state">No revisions found</div>
    {:else}
      <!-- Row snippet — rendered by the windowed {#each} below. -->
      {#snippet graphRow(line: FlatLine)}
        {@const isChecked = checkedRevisions.has(line.eid)}
        {@const isImplied = !isChecked && impliedCommitIds.has(revisions[line.entryIndex]?.commit.commit_id)}
        <!-- svelte-ignore a11y_click_events_have_key_events -->
        <div
          class="graph-row"
          data-entry={line.entryIndex}
          class:node-row={line.isNode}
          class:bookmark-row={line.isBookmarkLine}
          class:desc-row={line.isDescLine}
          class:selected={selectedIndex === line.entryIndex}
          class:hovered={hoveredIndex === line.entryIndex}
          class:checked={isChecked}
          class:implied={isImplied}
          class:wc={line.isWorkingCopy}
          class:hidden-rev={line.isHidden}
          class:immutable={line.isImmutable}
          onclick={(e: MouseEvent) => {
            const modifier = e.metaKey || e.ctrlKey || e.shiftKey
            if (!line.isNode || !modifier || anyModeActive || isRefreshing) {
              onselect(line.entryIndex)
              return
            }
            e.preventDefault()
            if (e.metaKey || e.ctrlKey) {
              ontogglecheck(line.eid, line.entryIndex)
            } else {
              // Shift: anchor from last check, else cursor (click A → shift-click B = range A..B).
              const anchor = lastCheckedIndex >= 0 ? lastCheckedIndex : selectedIndex
              if (anchor >= 0) onrangecheck(anchor, line.entryIndex)
              else ontogglecheck(line.eid, line.entryIndex)
            }
          }}
          oncontextmenu={(e: MouseEvent) => {
            e.preventDefault()
            if (anyModeActive || isRefreshing) return
            oncontextmenu(line.eid, e.clientX, e.clientY)
          }}
          role="option"
          tabindex={line.isNode ? 0 : -1}
          aria-selected={selectedIndex === line.entryIndex}
        >
          <span class="check-gutter" class:implied={isImplied} title={isImplied ? 'In the diff of the checked revisions' : ''}>{#if line.isNode && isChecked}✓{:else if line.isNode && isImplied}◌{/if}</span>
          <GraphSvg
            gutter={line.gutter}
            isDivergent={line.isDivergent ?? false}
            gutterWidth={maxGutterLen}
            {theme}
            {themeEpoch}
          />
          {#if line.isNode}
            {@const entry = revisions[line.entryIndex]}
            {@const isSource = !!activeMode && activeMode.sources.includes(line.eid)}
            {@const multiDest = activeMode?.destinationIds}
            {@const isTarget = !!activeMode && activeMode.hasDestination && !multiDest && selectedIndex === line.entryIndex && !isSource}
            {@const isParent = !!multiDest && multiDest.includes(entry.commit.commit_id) && !isSource}
            {#if activeMode && isSource}
              <span class="role-marker badge-source">&lt;&lt; {sourceBadgeLabel[activeMode.kind]()} &gt;&gt;</span>
            {/if}
            {#if activeMode && (isTarget || isParent)}
              <span class="role-marker badge-target">&lt;&lt; {targetBadgeLabel[activeMode.kind]()} &gt;&gt;</span>
            {/if}
            {#if entry.commit.divergent}
              <button class="alert-badge alert-badge-click" title="Resolve divergence"
                onclick={(e) => { e.stopPropagation(); if (onselect(line.entryIndex) !== false) onresolvedivergence(entry.commit.change_id) }}
              >divergent</button>
            {/if}
            {#if entry.commit.conflicted}
              <span class="alert-badge">conflict</span>
            {/if}
            <span class="node-line-content">
              {#if entry.commit.empty}
                <span class="empty-label">(empty)</span>
              {/if}
              {#if entry.description}
                <span class="description-text">{entry.description}</span>
              {:else if !entry.commit.empty}
                <span class="desc-placeholder">(no description)</span>
              {/if}
            </span>
          {:else if line.isBookmarkLine}
            {@const entry = revisions[line.entryIndex]}
            {@const laneColorVar = line.nodeLane != null ? `var(--graph-${line.nodeLane % GRAPH_COLORS})` : ''}
            {@const localBookmarks = entry.bookmarks ?? []}
            <!-- Suppress origin/foo when local foo is on THIS same commit (synced → redundant).
                 Conflicted locals are excluded from the suppress-set: the remote badge
                 disambiguates which side the remote agrees with. hasLabels at line ~188
                 over-counts by the suppressed entries but the bool outcome is unchanged
                 (suppression only happens when localBookmarks.length > 0 anyway). -->
            {@const syncedLocal = new Set(localBookmarks.filter(b => !b.conflict).map(b => b.name))}
            {@const visibleRemoteBookmarks = (entry.remote_bookmarks ?? []).filter(r => isRemoteVisible(r, remoteVisibility) && !syncedLocal.has(r.name))}
            <span class="bookmark-line-content">
              {#each entry.commit.working_copies ?? [] as ws}
                {#if ws === currentWorkspace}
                  <!-- svelte-ignore a11y_no_static_element_interactions -->
                  <!-- Same gate as the row-level oncontextmenu above: badge menus
                       must not open during inline modes or graph refreshes. -->
                  <span
                    class="workspace-badge ws-current"
                    title="Current workspace — right-click to rename or recover"
                    oncontextmenu={(e: MouseEvent) => { e.preventDefault(); e.stopPropagation(); if (anyModeActive || isRefreshing) return; onworkspacecontextmenu(ws, e.clientX, e.clientY) }}
                  >◇ {ws}@</span>
                {:else}
                  <button
                    class="workspace-badge ws-other"
                    title="Open workspace '{ws}' in a new tab — right-click for more"
                    onclick={(e: MouseEvent) => { e.stopPropagation(); onworkspaceclick(ws) }}
                    oncontextmenu={(e: MouseEvent) => { e.preventDefault(); e.stopPropagation(); if (anyModeActive || isRefreshing) return; onworkspacecontextmenu(ws, e.clientX, e.clientY) }}
                  >◇ {ws}@</button>
                {/if}
              {/each}
              {#each localBookmarks as bm}
                {@const pr = prByBookmark.get(bm.name)}
                {@const tinted = !!laneColorVar && !bm.conflict}
                {#if pr}
                  <!-- oncontextmenu: same bookmark menu as the plain badge — without it the
                       event bubbles to the ROW handler and opens the revision menu. -->
                  <a class="pr-badge" class:is-draft={pr.is_draft} class:conflicted={bm.conflict}
                     href={pr.url} target="_blank" rel="noopener"
                     onclick={(e: MouseEvent) => e.stopPropagation()}
                     oncontextmenu={(e: MouseEvent) => { if (!onbookmarkcontextmenu) return; e.preventDefault(); e.stopPropagation(); if (anyModeActive || isRefreshing) return; onbookmarkcontextmenu(bm.name, e.clientX, e.clientY) }}
                     title="{prLabel(pr)}{bm.unsynced && !bm.conflict ? ' — local out of sync with remote' : ''} — click to open"
                     style={tinted ? `--lane-color: ${laneColorVar}` : ''} class:lane-tinted={tinted}>
                    <span class="pr-name">↗ {bm.name}{#if bm.conflict}<span class="conflict-marker">??</span>{:else if bm.unsynced}<span class="sync-marker">*</span>{/if}</span>
                    <span class="pr-number">{prRef(pr)}</span>
                  </a>
                {:else}
                  <button class="bookmark-badge" class:conflicted={bm.conflict}
                     onclick={(e: MouseEvent) => { e.stopPropagation(); onbookmarkclick(bm.name) }}
                     oncontextmenu={(e: MouseEvent) => { if (!onbookmarkcontextmenu) return; e.preventDefault(); e.stopPropagation(); if (anyModeActive || isRefreshing) return; onbookmarkcontextmenu(bm.name, e.clientX, e.clientY) }}
                     style={tinted ? `--lane-color: ${laneColorVar}` : ''} class:lane-tinted={tinted}
                     title={bm.conflict ? 'Conflicted — this bookmark points at multiple commits'
                          : bm.unsynced ? 'Out of sync with tracked remote' : undefined}
                     >⑂ {bm.name}{#if bm.conflict}<span class="conflict-marker">??</span>{:else if bm.unsynced}<span class="sync-marker">*</span>{/if}</button>
                {/if}
              {/each}
              {#each visibleRemoteBookmarks as ref}
                <span class="remote-bookmark-badge">{ref.remote}/{ref.name}</span>
              {/each}
            </span>
          {:else if line.isDescLine}
            {@const entry = revisions[line.entryIndex]}
            <!-- Preview shows on the operative row: the destination cursor row
                 for modes with a destination (rebase/squash), the source row
                 itself for in-place modes (split). -->
            {@const showPreview = !!activeMode && (activeMode.destinationIds
              ? activeMode.sources.includes(line.eid)
              : activeMode.hasDestination
              ? selectedIndex === line.entryIndex && !activeMode.sources.includes(line.eid)
              : activeMode.sources.includes(line.eid))}
            <span class="desc-line-content">
              {#if activeMode && showPreview}
                <span class="rebase-preview">{commandPreview[activeMode.kind](entry.commit.change_id)}</span>
              {:else}
                {@const divOffset = divergenceOffsets.get(entry.commit.commit_id)}
                <span class="meta-line">
                  <span class="change-id">{entry.commit.change_id.slice(0, entry.commit.change_prefix)}<span class="id-rest">{entry.commit.change_id.slice(entry.commit.change_prefix, 12)}</span>{#if divOffset}<span class="div-offset">{divOffset}</span>{/if}</span>
                  <span class="commit-id">{entry.commit.commit_id.slice(0, entry.commit.commit_prefix)}<span class="id-rest">{entry.commit.commit_id.slice(entry.commit.commit_prefix, 12)}</span></span>
                  {#if !entry.commit.mine && entry.commit.author_email}
                    <span class="author-chip" title={entry.commit.author_email}>{entry.commit.author_email.split('@')[0]}</span>
                  {/if}
                  {#if entry.commit.timestamp}
                    {@const age = relativeTime(entry.commit.timestamp)}
                    {#if age}<span class="timestamp-chip" title={entry.commit.timestamp}>{age}</span>{/if}
                  {/if}
                </span>
              {/if}
            </span>
          {:else if line.content}
            <span class="elided-marker">
              <span class="elided-dots" aria-hidden="true"></span>
              <span class="elided-label">{line.content}</span>
              <span class="elided-dots" aria-hidden="true"></span>
            </span>
          {/if}
        </div>
      {/snippet}

      <!-- svelte-ignore a11y_no_static_element_interactions -->
      <div
        class="revision-list"
        class:refreshing={isRefreshing}
        style="height:{windower.totalHeight}px"
        onmousemove={onListMouseMove}
        onmouseleave={onListMouseLeave}
        role="listbox"
        tabindex="-1"
        aria-label="Revision list"
      >
        {#each renderItems as item (`${flatLines[item.index].eid}:${flatLines[item.index].lineKey}`)}
          <div class="virtual-row" style="transform:translateY({item.start}px)">
            {@render graphRow(flatLines[item.index])}
          </div>
        {/each}
      </div>
    {/if}
  </div>
</div>

<style>
  /* --- View toggle --- */
  .view-toggle {
    display: flex;
    gap: 1px;
    background: var(--surface0);
    border-radius: 4px;
    overflow: hidden;
  }

  .view-btn {
    padding: 2px 8px;
    font-size: var(--fs-sm);
    font-family: inherit;
    font-weight: 500;
    border: none;
    background: var(--mantle);
    color: var(--overlay0);
    cursor: pointer;
    line-height: 1.4;
  }

  .view-btn:hover:not(.view-btn-active) {
    color: var(--text);
  }

  .view-btn-active {
    background: var(--surface0);
    color: var(--text);
  }

  /* --- Batch actions bar --- */
  .batch-actions-bar {
    display: flex;
    align-items: center;
    gap: 6px;
    padding: 4px 8px;
    background: var(--bg-checked);
    border-bottom: 1px solid var(--border-bookmark);
    flex-shrink: 0;
  }

  .batch-label {
    color: var(--green);
    font-size: var(--fs-sm);
    font-weight: 600;
    margin-right: 4px;
  }

  /* --- Refresh indicator (stale-while-revalidate) --- */
  /* Always mounted at 2px to avoid layout shift. .active triggers animation. */
  .refresh-bar {
    height: 2px;
    flex-shrink: 0;
    overflow: hidden;
    position: relative;
    background: transparent;
  }

  .refresh-bar.active {
    background: var(--surface0);
  }

  .refresh-bar.active::after {
    content: '';
    position: absolute;
    inset: 0;
    background: var(--amber);
    transform-origin: left;
    animation: refresh-indeterminate 1.2s ease-in-out infinite;
  }

  @keyframes refresh-indeterminate {
    0%   { transform: translateX(-60%) scaleX(0.4); }
    50%  { transform: translateX(  0%) scaleX(0.6); }
    100% { transform: translateX(100%) scaleX(0.4); }
  }

  .revision-list.refreshing {
    opacity: 0.55;
  }

  /* --- Panel structure --- */
  .panel {
    display: flex;
    flex-direction: column;
    overflow: hidden;
  }

  .revisions-panel {
    width: 100%;
    border-right: 1px solid var(--surface1);
    flex: 1;
    min-height: 0;
  }

  .panel-badge {
    background: var(--surface0);
    color: var(--subtext0);
    padding: 0 6px;
    border-radius: 8px;
    font-size: var(--fs-xs);
    font-weight: 600;
  }

  .panel-content {
    flex: 1;
    overflow-y: auto;
    overflow-x: hidden;
  }

  /* --- Revision list (windowed graph rows) --- */
  /* Container height = windower.totalHeight; each row absolutely positioned
     via translateY(item.start). .graph-row CSS stays unchanged
     (position:relative is fine inside an absolute parent). */
  .revision-list {
    position: relative;
    user-select: none;
    -webkit-user-select: none;
    /* Transition on base class so fade-OUT also animates (when .refreshing removed) */
    transition: opacity var(--anim-duration) var(--anim-ease);
  }

  .revision-list ::selection {
    background: transparent;
  }

  .virtual-row {
    position: absolute;
    top: 0;
    left: 0;
    width: 100%;
  }

  .graph-row {
    display: flex;
    align-items: center;
    height: 18px;
    line-height: 18px;
    /* --fs-md (base-1) not --font-size: leaves descender headroom at max base
       (15 in 18 vs 16 in 18) for fontUI overrides with taller metrics. */
    font-size: var(--fs-md);
    cursor: pointer;
    outline: none;
    -webkit-tap-highlight-color: transparent;
    overflow: hidden;
    position: relative;
    transition: box-shadow var(--anim-duration) var(--anim-ease);
  }

  /* .hovered is JS-managed (hoveredIndex state, mousemove-driven) — see
     comment in script. All rows of a revision share entryIndex, so one
     class selector replaces the 8 sibling-chain :has() rules that :hover
     required. Source order: this comes BEFORE .selected/.checked/.implied
     so those backgrounds win on overlap. */
  .graph-row.hovered:not(.selected) {
    background: var(--bg-hover);
  }

  .graph-row.selected {
    background: rgba(from var(--amber) r g b / 0.04);
    box-shadow: inset 2px 0 0 var(--amber);
  }

  .graph-row.checked {
    background: var(--bg-checked);
  }

  .graph-row.checked.selected {
    background: var(--bg-checked-selected);
    box-shadow: inset 2px 0 0 var(--amber);
  }

  .graph-row.implied {
    /* Fainter than checked — "included but not explicitly selected" */
    background: rgba(from var(--green) r g b / 0.04);
  }

  .graph-row.implied.selected {
    /* Selected + implied: amber indicator wins, green tint stays faint */
    background: rgba(from var(--green) r g b / 0.06);
    box-shadow: inset 2px 0 0 var(--amber);
  }

  .check-gutter.implied {
    color: var(--overlay0);
    cursor: help;
  }

  .graph-row.hidden-rev {
    opacity: 0.45;
  }

  .graph-row.immutable .description-text {
    color: var(--overlay0);
  }

  .check-gutter {
    width: 14px;
    flex-shrink: 0;
    text-align: center;
    color: var(--green);
    font-size: var(--fs-xs);
    font-weight: 400;
    padding-left: 2px;
    opacity: 0.85;
  }

  .node-line-content,
  .bookmark-line-content,
  .desc-line-content {
    display: inline-flex;
    align-items: baseline;
    overflow: hidden;
    white-space: nowrap;
    min-width: 0;
    flex: 1;
  }

  .node-line-content {
    gap: 6px;
  }

  .bookmark-line-content {
    gap: 4px;
  }


  .change-id {
    font-family: var(--font-mono);
    font-size: var(--fs-sm);
    color: var(--amber);
    font-weight: 600;
    letter-spacing: 0.02em;
    flex-shrink: 0;
  }

  .meta-line {
    display: inline-flex;
    align-items: baseline;
    gap: 8px;
  }

  .id-rest {
    color: var(--text-faint);
    font-weight: 400;
  }

  .div-offset {
    color: var(--red);
    font-weight: 700;
  }

  .elided-marker {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    flex: 1;
    min-width: 0;
    overflow: hidden;
  }

  .elided-label {
    color: var(--text-faint);
    font-size: var(--fs-xs);
    letter-spacing: 0.04em;
    flex-shrink: 0;
  }

  .elided-dots {
    flex: 1;
    min-width: 8px;
    max-width: 60px;
    height: 0;
    border-top: 1px dashed var(--surface1);
  }

  .commit-id {
    font-family: var(--font-mono);
    font-size: var(--fs-xs);
    color: var(--overlay0);
    letter-spacing: 0.02em;
  }

  .bookmark-badge {
    display: inline-flex;
    align-items: center;
    background: var(--bg-bookmark);
    color: var(--subtext0);
    padding: 0 5px;
    border-radius: 3px;
    font-size: var(--fs-xs);
    font-weight: 600;
    border: 1px solid var(--border-bookmark);
    line-height: 1.15;
    letter-spacing: 0.02em;
    vertical-align: baseline;
    cursor: pointer;
    font-family: inherit;
    transition: border-color var(--anim-duration) var(--anim-ease),
                color var(--anim-duration) var(--anim-ease);
  }

  .bookmark-badge:hover {
    border-color: var(--surface2);
  }

  .bookmark-badge.lane-tinted {
    border-color: color-mix(in srgb, var(--lane-color) 50%, transparent);
    color: var(--lane-color);
  }

  .bookmark-badge.lane-tinted:hover {
    border-color: color-mix(in srgb, var(--lane-color) 75%, transparent);
  }

  .remote-bookmark-badge {
    display: inline-flex;
    align-items: center;
    padding: 0 4px;
    border-radius: 3px;
    font-size: var(--fs-2xs);
    font-weight: 500;
    color: var(--overlay0);
    border: 1px solid var(--surface0);
    line-height: 1.15;
    letter-spacing: 0.02em;
    background: transparent;
  }

  .pr-badge {
    display: inline-flex;
    align-items: center;
    gap: 3px;
    background: var(--bg-pr);
    color: var(--subtext0);
    padding: 0 5px;
    border-radius: 3px;
    font-size: var(--fs-xs);
    font-weight: 600;
    border: 1px solid var(--border-pr);
    line-height: 1.15;
    letter-spacing: 0.02em;
    vertical-align: baseline;
    cursor: pointer;
    font-family: inherit;
    text-decoration: none;
    transition: border-color var(--anim-duration) var(--anim-ease);
  }

  .pr-badge:hover {
    border-color: var(--border-pr-hover);
  }

  .pr-badge.lane-tinted {
    border-color: color-mix(in srgb, var(--lane-color) 50%, transparent);
  }

  .pr-badge.lane-tinted .pr-name {
    color: var(--lane-color);
  }

  .pr-badge.lane-tinted:hover {
    border-color: color-mix(in srgb, var(--lane-color) 75%, transparent);
  }

  .pr-badge.is-draft {
    border-style: dashed;
    opacity: 0.75;
  }

  .bookmark-badge.conflicted,
  .pr-badge.conflicted {
    border-color: color-mix(in srgb, var(--red) 40%, transparent);
  }


  .pr-name {
    color: var(--subtext0);
  }

  .pr-number {
    color: var(--overlay0);
    font-weight: 400;
  }

  .author-chip {
    display: inline-flex;
    align-items: center;
    background: var(--surface0);
    color: var(--subtext0);
    padding: 0 5px;
    border-radius: 3px;
    font-size: var(--fs-xs);
    line-height: 1.15;
  }

  .timestamp-chip {
    color: var(--overlay0);
    font-size: var(--fs-xs);
    line-height: 1.15;
  }

  .workspace-badge {
    display: inline-flex;
    align-items: center;
    background: var(--badge-workspace-bg);
    color: var(--subtext0);
    padding: 0 5px;
    border-radius: 3px;
    font-size: var(--fs-xs);
    font-weight: 600;
    border: 1px solid var(--border-workspace);
    line-height: 1.15;
    letter-spacing: 0.02em;
    vertical-align: baseline;
    font-family: inherit;
  }
  .workspace-badge.ws-current {
    opacity: 0.55;
  }
  .workspace-badge.ws-other {
    cursor: pointer;
  }
  .workspace-badge.ws-other:hover {
    border-color: var(--accent);
    color: var(--text);
  }

  .role-marker {
    font-size: var(--fs-xs);
    font-weight: 700;
    padding: 0 4px;
    border-radius: 3px;
    flex-shrink: 0;
    line-height: 1.15;
    vertical-align: baseline;
    animation: badge-in var(--anim-duration) var(--anim-ease);
  }

  .badge-source,
  .badge-target {
    background: var(--badge-other-bg);
    color: var(--amber);
    border: 1px solid var(--amber);
  }

  /* Shared red-alert treatment for divergent + conflict — both are "this commit
   * needs attention" states that block clean shipping. The ×-glyph in GraphSvg
   * is the gutter indicator for conflict; this badge makes it scannable. */
  .alert-badge {
    font-size: var(--fs-xs);
    font-weight: 700;
    padding: 0 4px;
    border-radius: 3px;
    flex-shrink: 0;
    line-height: 1.15;
    vertical-align: baseline;
    background: var(--bg-error);
    color: var(--red);
    border: 1px solid var(--red);
    margin-right: 4px;
  }
  .alert-badge-click {
    font-family: inherit;
    cursor: pointer;
    margin: 0;
  }
  .alert-badge-click:hover {
    background: var(--red);
    color: var(--base);
  }

  /* "(no description)" / "(empty)" annotate absence — dimmed text matching
   * .description-text size so the row reads as one typographic family.
   * No italic: the --font-ui stack's synthesized oblique reads heavier at 12px,
   * inverting the hierarchy (meta-text should recede, not advance).
   * (empty) can co-occur with a real description (PR rebase-merge: empty
   * commit, real title) — the parens + dimmed color suffice as a prefix label. */
  .desc-placeholder,
  .empty-label {
    color: var(--overlay0);
    font-size: var(--fs-md);
  }

  .rebase-preview {
    color: var(--overlay0);
    font-size: var(--fs-md);
    font-style: italic;
  }

  .description-text {
    color: var(--text);
    font-size: var(--fs-md);
  }

  .wc .description-text {
    color: var(--wc-desc-color);
  }

  /* --- Empty states --- */
  .empty-state {
    display: flex;
    flex-direction: column;
    align-items: center;
    justify-content: center;
    gap: 8px;
    padding: 48px 24px;
    color: var(--text-faint);
    font-size: var(--font-size);
  }


  /* --- Scrollbar --- */
  .panel-content::-webkit-scrollbar {
    width: 8px;
  }

  .panel-content::-webkit-scrollbar-track {
    background: transparent;
  }

  .panel-content::-webkit-scrollbar-thumb {
    background: var(--surface0);
    border-radius: 4px;
  }

  .panel-content::-webkit-scrollbar-thumb:hover {
    background: var(--surface1);
  }

</style>
