<script lang="ts">
  import { api, type OpEntry } from './api'
  import { createListCursor } from './list-cursor.svelte'
  import type { ContextMenuHandler } from './ContextMenu.svelte'

  interface Props {
    entries: OpEntry[]
    loading: boolean
    error?: string
    onrefresh: () => void
    onclose: () => void
    onopundo?: (opId: string) => void
    onoprestore?: (opId: string) => void
    oncontextmenu?: ContextMenuHandler
  }

  let { entries, loading, error = '', onrefresh, onclose, onopundo, onoprestore, oncontextmenu }: Props = $props()

  let contentEl: HTMLElement | undefined

  // Cursor (-1 = nothing selected) + hover + j/k/Enter keys + data-idx
  // scroll-into-view via the shared factory. This replaced a hand-rolled
  // selectedIdx/hoveredIdx pair whose scroll effect queried '.selected' by
  // class — the documented anti-pattern (scroll-into-view.ts).
  const cursor = createListCursor({
    count: () => entries.length,
    initialIndex: -1,
    container: () => contentEl,
    onEnter: () => {
      if (cursor.index < 0) return
      toggleExpand(entries[cursor.index])
    },
  })

  // Single-op expansion — `jj op show` output, displayed verbatim below the
  // selected row. Keyed by op.id (not index) so j/k away-and-back doesn't
  // refetch; refresh (entries change) wipes it via the reset effect below.
  let expandedId = $state('')
  let expandedOutput = $state('')
  let expandLoading = $state(false)

  // Reset selection on refresh — oplog prepends new ops at HEAD so the same
  // index points to a different operation after undo/restore. Also wipes
  // expansion — op IDs survive refresh but the content we'd show is stale
  // relative to what just happened.
  $effect(() => { void entries; cursor.index = -1; expandedId = ''; expandedOutput = '' })

  async function toggleExpand(op: OpEntry) {
    if (expandedId === op.id) { expandedId = ''; return }
    expandedId = op.id
    expandedOutput = ''
    expandLoading = true
    try {
      const { output } = await api.opShow(op.id)
      // Post-await guard: user j'd to another op and hit Enter during fetch.
      if (expandedId !== op.id) return
      expandedOutput = output
    } catch (e) {
      if (expandedId !== op.id) return
      expandedOutput = `Error: ${e instanceof Error ? e.message : String(e)}`
    } finally {
      if (expandedId === op.id) expandLoading = false
    }
  }

  function handleKeydown(e: KeyboardEvent) {
    if (e.key === 'Escape') { e.preventDefault(); onclose(); return }
    if (entries.length === 0) return
    cursor.handleKey(e)
  }

  // Auto-focus when entries load so j/k works immediately. The {#if oplogOpen}
  // wrapper in App.svelte remounts the panel on open, resetting didAutoFocus.
  let didAutoFocus = false
  $effect(() => {
    if (!didAutoFocus && entries.length > 0 && contentEl) {
      didAutoFocus = true
      contentEl.focus()
    }
  })

  function openMenuFor(op: OpEntry, x: number, y: number) {
    oncontextmenu?.([
      { label: expandedId === op.id ? 'Collapse' : 'Show details', shortcut: 'Enter',
        action: () => toggleExpand(op) },
      { label: `Copy op ID (${op.id})`, action: () => navigator.clipboard.writeText(op.id) },
      { separator: true },
      // The newest operation too: `u` refuses one made in another workspace or
      // a snapshot of file edits (undo.go), and this is where it points.
      { label: 'Undo this operation', danger: true, disabled: !onopundo,
        action: () => onopundo?.(op.id) },
      { label: 'Restore to here', danger: true, disabled: op.is_current || !onoprestore,
        action: () => onoprestore?.(op.id) },
    ], x, y)
  }
</script>

<div class="oplog-panel">
  <div class="panel-header">
    <span class="panel-title">Operation Log <kbd class="nav-hint">j</kbd><kbd class="nav-hint">k</kbd><kbd class="nav-hint">Enter</kbd></span>
    <div class="panel-actions">
      <button class="btn" onclick={onrefresh}>Refresh</button>
      <button class="btn" onclick={onclose}>Close</button>
    </div>
  </div>
  <!-- svelte-ignore a11y_no_noninteractive_element_interactions -->
  <div class="oplog-content" role="listbox" tabindex="-1" bind:this={contentEl} onkeydown={handleKeydown}
    onmousemove={cursor.onRowsMouseMove}
    onmouseleave={cursor.onRowsMouseLeave}>
    {#if loading}
      <div class="empty-state">
        <div class="spinner"></div>
        <span>Loading operations...</span>
      </div>
    {:else if error && entries.length === 0}
      <div class="empty-state error-state">
        <span>⚠ {error}</span>
        <button class="btn" onclick={onrefresh}>Retry</button>
      </div>
    {:else}
      {#if error}
        <!-- A reload that got no answer: the list stays (App's loader). -->
        <div class="reload-error" role="alert">⚠ Couldn't reload this list, so it may be out of date: {error}</div>
      {/if}
      {#each entries as op, i (op.id)}
        <!-- svelte-ignore a11y_click_events_have_key_events -->
        <div
          class="oplog-entry"
          class:oplog-current={op.is_current}
          class:selected={cursor.index === i}
          class:hovered={cursor.hovered === i}
          data-idx={i}
          onclick={() => cursor.moveTo(i)}
          ondblclick={() => { cursor.moveTo(i); toggleExpand(op) }}
          oncontextmenu={(e) => { e.preventDefault(); cursor.moveTo(i); openMenuFor(op, e.clientX, e.clientY) }}
          role="option"
          aria-selected={cursor.index === i}
          tabindex="-1"
        >
          <span class="oplog-id">{op.id}</span>
          <span class="oplog-desc">{op.description}</span>
          <span class="oplog-time">{op.time}</span>
        </div>
        {#if expandedId === op.id}
          <pre class="oplog-expand">{expandLoading ? 'Loading…' : expandedOutput}</pre>
        {/if}
      {:else}
        <div class="empty-state">No operations</div>
      {/each}
    {/if}
  </div>
</div>

<style>
  .oplog-panel {
    border-top: 1px solid var(--surface1);
    /* Fixed 200px drawer that only SHRINKS (when the window is too short).
       Must not be flex-grow: it used to be `flex: 1; max-height: 200px`, which
       split free space with App's .workspace whenever that was < 400px — so
       resizing the Evolog drawer above it moved its divider at half the
       pointer speed (issue #43). .workspace is the column's only grower.
       Shrink weight 1 vs EvologPanel's 1000: Evolog gives up space first. */
    flex: 0 1 200px;
    display: flex;
    flex-direction: column;
    min-height: 0;
  }

  /* When used as fullwidth view via .fullwidth-panel parent */
  :global(.fullwidth-panel) .oplog-panel {
    flex: 1 1 auto;
    border-top: none;
  }

  .oplog-content {
    overflow-y: auto;
    font-size: var(--fs-md);
  }

  .oplog-entry {
    display: flex;
    align-items: baseline;
    gap: 10px;
    padding: 3px 12px;
    border-bottom: 1px solid var(--border-hunk-header);
  }

  .oplog-entry.hovered {
    background: var(--bg-hover);
  }

  .oplog-entry.oplog-current {
    background: var(--bg-checked);
  }

  .oplog-entry.selected {
    background: var(--bg-selected);
  }

  .oplog-content:focus {
    outline: none;
  }

  .oplog-id {
    font-family: var(--font-mono);
    color: var(--amber);
    font-weight: 600;
    font-size: var(--fs-sm);
    flex-shrink: 0;
    width: 100px;
  }

  .oplog-desc {
    flex: 1;
    color: var(--text);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .oplog-time {
    color: var(--text-faint);
    font-size: var(--fs-sm);
    flex-shrink: 0;
    white-space: nowrap;
  }

  .oplog-expand {
    margin: 0;
    padding: 8px 12px 8px 24px;
    background: var(--mantle);
    border-bottom: 1px solid var(--surface0);
    font-family: var(--font-mono);
    font-size: var(--fs-sm);
    line-height: 1.5;
    color: var(--subtext1);
    white-space: pre-wrap;
    overflow-x: auto;
    max-height: 300px;
    overflow-y: auto;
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

  .error-state, .reload-error {
    color: var(--red);
  }

  .reload-error {
    padding: 4px 12px;
    font-size: var(--fs-sm);
  }

</style>
