<script lang="ts">
  import { untrack } from 'svelte'
  import type { LogEntry, EvologEntry } from './api'
  import { parseDiffContent } from './diff-parser'
  import DiffFileView from './DiffFileView.svelte'
  import { createListCursor } from './list-cursor.svelte'
  import type { ContextMenuHandler } from './ContextMenu.svelte'

  interface Props {
    entries: EvologEntry[]
    loading: boolean
    selectedRevision: LogEntry | null
    height: number
    onrefresh: () => void
    onclose: () => void
    onrestoreversion?: (fromCommitId: string) => void
    oncontextmenu?: ContextMenuHandler
  }

  let { entries, loading, selectedRevision, height, onrefresh, onclose, onrestoreversion, oncontextmenu }: Props = $props()

  let entryListEl: HTMLDivElement | undefined = $state()

  // Cursor (-1 = nothing selected) + hover + j/k/arrow keys + data-idx
  // scroll-into-view via the shared factory. This replaced a hand-rolled
  // selectedIdx/hoveredIdx pair whose scroll effect queried '.selected' by
  // class — the documented anti-pattern (scroll-into-view.ts).
  const cursor = createListCursor({
    count: () => entries.length,
    initialIndex: -1,
    container: () => entryListEl,
    onMove: i => { selectedCommitId = entries[i]?.commit_id },
  })

  // The selection is the version, not the row: a reload that lists a newer
  // version on top (a snapshot of @, a restore) moves the row it sits on, and
  // an index kept as is would show — and highlight — the version below it.
  let selectedCommitId: string | undefined
  $effect(() => {
    const list = entries
    untrack(() => {
      if (selectedCommitId !== undefined) cursor.index = list.findIndex(e => e.commit_id === selectedCommitId)
    })
  })

  // Diff arrives inline with each entry (rebase-safe inter_diff from the backend
  // template) — no per-click fetch needed.
  let selectedEntry = $derived(cursor.index >= 0 ? entries[cursor.index] : null)
  let parsedDiff = $derived(selectedEntry ? parseDiffContent(selectedEntry.diff) : [])

  function handleEntryContextMenu(e: MouseEvent, entry: EvologEntry, i: number) {
    if (!oncontextmenu) return
    e.preventDefault()
    cursor.moveTo(i)
    // Gate restore: i===0 is the current version (no-op); divergent change_id
    // means restore --to change_id is ambiguous (which /N?); a hidden row would
    // come back as another copy of its change (App binds the target too, and
    // the server refuses that). jj undo recovers from a fat-finger so no
    // confirm gate — explicit wording is enough.
    const canRestore = i > 0 && onrestoreversion && !selectedRevision?.commit.divergent && !selectedRevision?.commit.hidden
    oncontextmenu([
      { label: `Copy commit ID (${entry.commit_id})`, action: () => navigator.clipboard.writeText(entry.commit_id) },
      { separator: true },
      { label: canRestore ? 'Restore this version (replaces this revision\'s changes)' : 'Restore this version', danger: true,
        disabled: !canRestore, action: () => onrestoreversion?.(entry.commit_id) },
    ], e.clientX, e.clientY)
  }

  function handleKeydown(e: KeyboardEvent) {
    if (e.key === 'Escape') { e.preventDefault(); onclose(); return }
    if (entries.length === 0) return
    cursor.handleKey(e)
  }

  // Auto-focus entry list once when entries first load — enables immediate arrow-key
  // step-through. The arrows are this list's keys: j/k also move the revision cursor
  // (App's handleLogKeys), and the list follows it to that revision's versions. The
  // {#key} wrapper in App.svelte remounts this component on revision nav, resetting
  // `didAutoFocus`. Guard prevents focus-steal on future live-refresh.
  let didAutoFocus = false
  $effect(() => {
    if (!didAutoFocus && entries.length > 0 && entryListEl) {
      didAutoFocus = true
      entryListEl.focus()
    }
  })
</script>

<div class="evolog-panel" style:height="{height}px">
  <div class="panel-header">
    <span class="panel-title">
      Evolution Log <kbd class="nav-hint">↑</kbd><kbd class="nav-hint">↓</kbd>
      {#if selectedRevision}
        <span class="header-change-id">{selectedRevision.commit.change_id.slice(0, 12)}</span>
      {/if}
      {#if entries.length > 0}
        <span class="entry-count">· {entries.length} {entries.length === 1 ? 'entry' : 'entries'}</span>
      {/if}
    </span>
    <div class="panel-actions">
      {#if selectedRevision}
        <button class="btn" onclick={onrefresh}>Refresh</button>
      {/if}
      <button class="btn" onclick={onclose}>Close</button>
    </div>
  </div>

  <div class="evolog-body">
    <div class="entry-list" role="listbox" tabindex="-1" bind:this={entryListEl} onkeydown={handleKeydown}
      onmousemove={cursor.onRowsMouseMove}
      onmouseleave={cursor.onRowsMouseLeave}>
      {#if loading && entries.length === 0}
        <div class="empty-state">
          <div class="spinner"></div>
          <span>Loading evolution log...</span>
        </div>
      {:else if entries.length === 0}
        <div class="empty-state">Select a revision to view its evolution</div>
      {:else}
        {#each entries as entry, i (entry.commit_id)}
          {@const extraPreds = entry.predecessor_ids.length - 1}
          <button
            class="evolog-entry"
            class:selected={i === cursor.index}
            class:hovered={i === cursor.hovered}
            class:current={i === 0}
            class:origin={entry.predecessor_ids.length === 0}
            data-idx={i}
            onclick={() => cursor.moveTo(i)}
            oncontextmenu={(e) => handleEntryContextMenu(e, entry, i)}
          >
            <span class="entry-id">{entry.commit_id}</span>
            <span class="entry-op truncate">
              {entry.operation}
              {#if extraPreds > 0}<span class="entry-multi" title="{extraPreds + 1} predecessors">(+{extraPreds})</span>{/if}
            </span>
            <span class="entry-time">{entry.time.slice(0, 19)}</span>
          </button>
        {/each}
      {/if}
    </div>

    <div class="diff-area">
      {#if !selectedEntry}
        <div class="empty-state">Click an entry to see what changed in that step</div>
      {:else if selectedEntry.predecessor_ids.length === 0}
        <div class="empty-state">Initial entry — no predecessor to diff against</div>
      {:else if parsedDiff.length === 0}
        <div class="empty-state">No changes (metadata-only operation)</div>
      {:else}
        {#each parsedDiff as file (file.filePath)}
          <DiffFileView
            {file}
            fileStats={undefined}
            isCollapsed={false}
            isExpanded={false}
            splitView={false}
            highlightedLines={new Map()}
            wordDiffs={new Map()}
          />
        {/each}
      {/if}
    </div>
  </div>
</div>

<style>
  .evolog-panel {
    border-top: 1px solid var(--surface1);
    /* Inline height (config.evologPanelHeight) is the flex-basis; shrinkable so
       a height persisted on a taller window can't push StatusBar off-screen —
       App's .workspace min-height bounds how far it squeezes the graph/diff.
       1000 (vs the Oplog drawer's 1) makes this drawer absorb ~all of any
       overflow before Oplog gives up a pixel. Flex shrink is shared in
       proportion to shrink×basis, so with equal weights a divider drag in the
       squeezed state would split each pointer px between both drawers and the
       divider would lag the cursor (issue #43). */
    flex-shrink: 1000;
    display: flex;
    flex-direction: column;
    min-height: 0;
  }

  .header-change-id {
    color: var(--amber);
    text-transform: none;
    letter-spacing: normal;
    font-weight: 700;
  }

  .entry-count {
    color: var(--subtext0);
    text-transform: none;
    letter-spacing: normal;
    font-weight: 400;
  }

  .evolog-body {
    flex: 1;
    display: flex;
    min-height: 0;
  }

  .entry-list {
    width: 340px;
    flex-shrink: 0;
    overflow-y: auto;
    border-right: 1px solid var(--surface0);
    font-size: var(--fs-md);
    outline: none;
  }

  .evolog-entry {
    display: flex;
    align-items: baseline;
    gap: 10px;
    width: 100%;
    padding: 4px 12px;
    border: none;
    border-bottom: 1px solid var(--border-hunk-header);
    background: transparent;
    cursor: pointer;
    font-family: inherit;
    font-size: var(--fs-md);
    text-align: left;
  }

  .evolog-entry.hovered:not(.selected) {
    background: var(--bg-hover);
  }

  .evolog-entry.selected {
    background: var(--bg-checked);
  }

  .evolog-entry.current .entry-id {
    color: var(--amber);
  }

  .evolog-entry.origin {
    opacity: 0.6;
  }

  .entry-id {
    font-family: var(--font-mono);
    color: var(--subtext0);
    font-weight: 600;
    font-size: var(--fs-sm);
    flex-shrink: 0;
    width: 96px;
  }

  .entry-op {
    flex: 1;
    color: var(--text);
  }

  .entry-multi {
    color: var(--overlay0);
    font-size: var(--fs-xs);
    margin-left: 4px;
  }

  .entry-time {
    color: var(--text-faint);
    font-size: var(--fs-xs);
    flex-shrink: 0;
    white-space: nowrap;
  }

  .diff-area {
    flex: 1;
    overflow-y: auto;
    min-width: 0;
  }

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

</style>
