<script lang="ts">
  import { untrack } from 'svelte'
  import { api, type LogEntry } from './api'
  import { config } from './config.svelte'
  import { createLoader, DIFF_LOAD_DEBOUNCE_MS } from './loader.svelte'
  import { parseDiffContent } from './diff-parser'
  import { relativeTime, firstLine } from './time-format'
  import DiffFileView from './DiffFileView.svelte'
  import FileHistoryRail from './FileHistoryRail.svelte'
  import { findRevision, type RevisionRef } from './file-history'
  import SplitToggle from './SplitToggle.svelte'

  interface Props {
    path: string
    /** The revision the panel was opened from, to pin as A. When set the rail
     *  skips the mutable tier and loads full history directly (the target is
     *  rarely WIP). One that didn't touch the file pins the revision whose
     *  version of the file it shows. */
    initialPin?: RevisionRef | null
    onclose: () => void
  }

  let { path, initialPin, onclose }: Props = $props()

  // ── Two-cursor state ─────────────────────────────────────────────────────
  // cursorB moves with j/k (rail owns it, identity-stable across list swaps);
  // pin A is a revision and its index DERIVED, so whichever history tier lands
  // (and any later refetch) can't re-bind A to a different one (CLAUDE.md: key
  // selection by identity). Space re-pins to the cursor's revision.
  let revisions: LogEntry[] = $state([])
  let cursorB = $state(0)
  // untrack: seed only — the prop never changes mid-lifetime ({#key} remounts
  // per open); silences state_referenced_locally like App's initialState.
  let pin: RevisionRef | null = $state.raw(untrack(() => initialPin ?? null))
  // A's revision when the list stops short of it (500 rows, newest first), so
  // it is older than every row.
  let beyondList: LogEntry | null = $state.raw(null)
  let pinnedA = $derived(findRevision(revisions, pin))
  // A pin the list doesn't hold: initialPin, the first time, goes to the
  // revision whose version of the file it shows. Anything else (no pin given,
  // or its revision has left the list) latches onto the newest row — so a later
  // list swap ("Load full history") carries A with that commit instead of
  // re-binding to the new row 0. pinNote says when A isn't simply what was pinned.
  let resolvePin = untrack(() => !!initialPin)
  let resolving = $state(false)
  let pinNote = $state('')
  $effect(() => {
    if (revisions.length === 0 || resolving || beyondList) return
    const first = resolvePin
    resolvePin = false
    const row = revisions[pinnedA]?.commit
    if (row) {
      // Follow the revision by what it is now, for the next rewrite. By field:
      // `row` is a $state proxy, never the object that was assigned.
      if (row.commit_id !== pin?.commit_id || row.change_id !== pin.change_id || row.divergent !== pin.divergent) pin = row
    } else if (first && pin) {
      void pinVersionShownBy(pin)
    } else {
      if (pin) pinNote = "The pinned revision isn't in this list, so A moved to another one."
      pin = revisions[0].commit
    }
  })
  async function pinVersionShownBy(target: RevisionRef) {
    resolving = true
    try {
      const versions = (await api.fileHistoryAt(path, target.commit_id)).filter(r => !r.commit.hidden)
      const shown = versions[0]
      if (pin !== target || !shown) return // Space re-pinned meanwhile; or no such revision
      pin = shown.commit
      // A merge took changes from each: no row has the content it was opened on.
      if (versions.length > 1) pinNote = `The version you opened merges ${versions.length} revisions of this file. A is only one of them.`
      if (pinnedA < 0) beyondList = shown
    } catch (e) {
      console.warn('file history: resolving the pinned revision failed:', e)
    } finally {
      resolving = false // re-runs the effect, which latches a pin still unresolved
    }
  }
  // bug_015: per-file collapse — diffRange can return multiple entries on renames.
  let collapsed = $state(new Set<string>())
  let railRef: FileHistoryRail | undefined = $state()
  // Split/unified is panel-LOCAL, seeded from the user's global choice. Never
  // write config.splitView from here: DiffPanel is mounted underneath and its
  // toggleSplitView() confirm guards an open FileEditor buffer — a config
  // write would flip it via the $bindable and silently discard those edits.
  let splitView = $state(untrack(() => config.splitView))

  let revA = $derived(revisions[pinnedA] ?? beyondList)
  let revB = $derived(revisions[cursorB])
  let sameRev = $derived(pinnedA === cursorB)

  // ── Diff loader ──────────────────────────────────────────────────────────
  const diff = createLoader(
    async (from: string, to: string) => {
      const r = await api.diffRange(from, to, [path])
      return parseDiffContent(r.diff)
    },
    [] as ReturnType<typeof parseDiffContent>,
  )

  // The diff always runs from the older of the two to the newer, whichever is
  // A: green = what was added since. Rows are newest first (children before
  // parents), so the higher index is the older; an A beyond the list is older still.
  let aIsNewer = $derived(pinnedA >= 0 && pinnedA < cursorB)
  // Ids, not entries: a refetch replaces every entry, and an unchanged pair
  // needs no new diff.
  let idA = $derived(revA?.commit.commit_id)
  let idB = $derived(revB?.commit.commit_id)
  // bug_027: 50ms debounce so rapid j/k doesn't fire N requests.
  let debounce: ReturnType<typeof setTimeout> | undefined
  $effect(() => {
    if (sameRev || !idA || !idB) { diff.reset(); return }
    const [from, to] = aIsNewer ? [idB, idA] : [idA, idB]
    clearTimeout(debounce)
    debounce = setTimeout(() => diff.load(from, to), DIFF_LOAD_DEBOUNCE_MS)
    return () => clearTimeout(debounce)
  })

  /** Exported for App delegation. Rail handles j/k; we handle Space/Escape. */
  export function handleKeydown(e: KeyboardEvent): boolean {
    if (railRef?.handleKeydown(e)) return true
    switch (e.key) {
      case ' ':
        if (revisions[cursorB]) {
          pin = revisions[cursorB].commit
          beyondList = null
          resolving = false
          pinNote = ''
        }
        return true
      case '|':
        splitView = !splitView
        return true
      case 'Escape':
        onclose()
        return true
    }
    return false
  }

  // Stable empty maps for DiffFileView props (same pattern as EvologPanel).
  const EMPTY_HL = new Map<string, string>()
  const EMPTY_WD = new Map<string, Map<number, import('./word-diff').WordSpan[]>>()
</script>

<div class="fh-root">
  <div class="fh-header">
    <span class="fh-title">File history: <code>{path}</code></span>
    <span class="panel-actions">
      <SplitToggle split={splitView} onclick={() => splitView = !splitView} hint="|" />
      <button class="close-btn" onclick={onclose} title="Close (Escape)">✕</button>
    </span>
  </div>

  <div class="fh-body">
    <FileHistoryRail
      bind:this={railRef}
      {path}
      pinnedIndex={pinnedA}
      startFull={!!initialPin}
      bind:revisions
      bind:selectedIndex={cursorB}
    />

    <!-- ── Right: A/B cards + diff ─────────────────────────────────────── -->
    <div class="fh-diff-side">
      {#if revA && revB}
        <div class="fh-cards">
          <div class="fh-card fh-card-a">
            <div class="fh-card-label">A <span class="fh-card-hint">(pinned — Space to re-pin)</span></div>
            <code class="fh-card-id">{revA.commit.change_id.slice(0, 8)}</code>
            <span class="fh-card-desc truncate">{firstLine(revA.description) || '(no description)'}</span>
            <span class="fh-card-age">{relativeTime(revA.commit.timestamp)}</span>
          </div>
          <span class="fh-direction" title={aIsNewer ? 'Changes from B to A' : 'Changes from A to B'}>{aIsNewer ? '←' : '→'}</span>
          <div class="fh-card fh-card-b">
            <div class="fh-card-label">B <span class="fh-card-hint">(cursor — j/k)</span></div>
            <code class="fh-card-id">{revB.commit.change_id.slice(0, 8)}</code>
            <span class="fh-card-desc truncate">{firstLine(revB.description) || '(no description)'}</span>
            <span class="fh-card-age">{relativeTime(revB.commit.timestamp)}</span>
          </div>
        </div>
      {/if}

      {#if pinNote}
        <div class="fh-pin-note">{pinNote}</div>
      {/if}
      <div class="fh-diff-scroll">
        {#if resolving}
          <div class="fh-empty-state">Finding the revision this file came from…</div>
        {:else if !revA || !revB}
          <!-- no rows (yet): the rail says why -->
        {:else if sameRev}
          <div class="fh-empty-state">Same revision — press <kbd>j</kbd>/<kbd>k</kbd> to compare</div>
        {:else if diff.loading}
          <div class="fh-empty-state">Loading diff…</div>
        {:else if diff.error}
          <div class="fh-empty-state fh-error">{diff.error}</div>
        {:else if diff.value.length === 0}
          <div class="fh-empty-state">No changes between A and B for this file.</div>
        {:else}
          {#each diff.value as file (file.filePath)}
            <DiffFileView
              {file}
              fileStats={undefined}
              isCollapsed={collapsed.has(file.filePath)}
              isExpanded={false}
              {splitView}
              highlightedLines={EMPTY_HL}
              wordDiffs={EMPTY_WD}
              ontoggle={() => {
                const next = new Set(collapsed)
                next.has(file.filePath) ? next.delete(file.filePath) : next.add(file.filePath)
                collapsed = next
              }}
            />
          {/each}
        {/if}
      </div>
    </div>
  </div>
</div>

<style>
  .fh-root {
    display: flex;
    flex-direction: column;
    height: 100%;
    width: 100%;  /* bug_020: parent overlay is display:flex → child needs explicit fill */
    background: var(--base);
  }
  .fh-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    padding: 8px 12px;
    border-bottom: 1px solid var(--surface0);
    font-size: var(--fs-md);
  }
  .fh-title code {
    font-family: var(--font-mono);
    color: var(--text);
  }
  .fh-body {
    display: flex;
    flex: 1;
    min-height: 0;
  }

  /* ── Right side ── */
  .fh-diff-side {
    flex: 1;
    min-width: 0;
    display: flex;
    flex-direction: column;
  }
  .fh-cards {
    display: flex;
    align-items: stretch;
    gap: 8px;
    padding: 8px 12px;
    border-bottom: 1px solid var(--surface0);
  }
  .fh-card {
    flex: 1;
    min-width: 0;
    display: flex;
    flex-direction: column;
    gap: 2px;
    padding: 6px 8px;
    background: var(--surface0);
    border-radius: 4px;
    border-left: 3px solid transparent;
    font-size: var(--fs-sm);
  }
  .fh-card-a { border-left-color: var(--amber); }
  .fh-card-label {
    font-family: var(--font-mono);
    font-size: var(--fs-xs);
    font-weight: bold;
    color: var(--amber);
  }
  .fh-card-hint {
    font-weight: normal;
    color: var(--subtext0);
  }
  .fh-card-id {
    font-family: var(--font-mono);
    font-size: var(--fs-xs);
    color: var(--subtext1);
  }
  .fh-card-age {
    font-size: var(--fs-2xs);
    color: var(--subtext0);
  }
  .fh-direction {
    align-self: center;
    color: var(--subtext0);
    font-size: var(--fs-lg);
  }
  .fh-pin-note {
    padding: 6px 12px;
    border-bottom: 1px solid var(--surface0);
    color: var(--amber);
    font-size: var(--fs-sm);
  }
  .fh-diff-scroll {
    flex: 1;
    overflow-y: auto;
  }
  .fh-empty-state {
    padding: 40px;
    text-align: center;
    color: var(--subtext0);
    font-size: var(--fs-md);
  }
  .fh-empty-state kbd {
    padding: 1px 4px;
    border: 1px solid var(--surface1);
    border-radius: 3px;
    font-family: var(--font-mono);
    font-size: var(--fs-xs);
  }
  .fh-error { color: var(--red); }
</style>
