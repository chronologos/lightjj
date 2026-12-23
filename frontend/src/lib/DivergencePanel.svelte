<script lang="ts">
  import { tick, untrack } from 'svelte'
  import { api, type DivergenceEntry } from './api'
  import { classify, copyLabel, shownState, buildKeepPlan, bookmarksOffAbandoned, carriedOff, comparedFiles, compareCopies, computeRefinedKind, findCrossColumnMerge, type ComparedFiles, type DivergenceGroup, type KeepPlan, type LevelDiff, type RefinedKind } from './divergence'
  import { createLoader } from './loader.svelte'
  import { createOpSync } from './op-sync.svelte'
  import { recommend, immutableSiblingCopy, type Strategy } from './divergence-strategy'
  import { parseDiffContent } from './diff-parser'
  import DiffFileView from './DiffFileView.svelte'

  interface Props {
    changeId: string
    onkeep: (plan: KeepPlan) => Promise<void>
    // Split-identity (jj-guide Strategy 2): metaedit --update-change-id.
    // Panel passes the COMMIT_ID to re-id. Single command, no plan struct.
    onsplit: (commitId: string) => Promise<void>
    // Squash (Strategy 3): jj squash --from loser --into keeper. Panel
    // computes both IDs from the column indices; App just wraps api.squash().
    onsquash: (fromCommitId: string, intoCommitId: string) => Promise<void>
    // Abandon-mutable for the immutable-sibling case. Distinct from onkeep:
    // no keeper id available (the immutable copy is filtered by mutable()
    // revset), no bookmark repoint plan. Just `jj abandon <mutable>`.
    onabandon: (commitId: string) => Promise<void>
    onclose: () => void
    // The latest op-id the server reported (App's currentOpId).
    opId: string | null
    // The graph beside the panel predates it. App refreshes it unless
    // holdsGraph() or another of its gates says to wait.
    graphStale: boolean
    // Mounts this panel anew and refreshes the graph.
    onreload: () => void
  }

  let { changeId, onkeep, onsplit, onsquash, onabandon, onclose, opId, graphStale, onreload }: Props = $props()

  // Escape-to-close while focused. divergence.active is in anyModalOpen so
  // keyboard-gate swallows other keys before escapeStack runs. Auto-focus
  // makes the key reachable immediately — {#key changeId} remount in
  // App.svelte resets panelEl to undefined so this fires once per open. Once
  // focus has left the panel, App's modalEscape closes it instead.
  let panelEl = $state<HTMLDivElement>()
  $effect(() => { panelEl?.focus() })
  function handleKeydown(e: KeyboardEvent) {
    if (e.key === 'Escape') { e.preventDefault(); onclose() }
  }

  // --- Group classification ---
  // One api.divergence() call on mount gives us everything. Finding the group
  // containing changeId routes to stack or single rendering.
  let group = $state<DivergenceGroup | null>(null)
  // Immutable-sibling case: classify() returns a 1-copy group (the other copy
  // was filtered by `& mutable()`). Not representable as a Keep-able group —
  // stash the lone mutable commit_id and render via recommendForImmutableSibling().
  let immutableSibling = $state<string | null>(null)
  let loading = $state(true)
  let error = $state('')
  let keepingIdx = $state(-1)
  // Guards handleSplit/handleSquash re-entry (same role as keepingIdx for Keep
  // — but Keep needs the idx for "Keeping…" per-button; these are one-shot).
  let strategyBusy = $state(false)

  // Derived view data
  let isStack = $derived((group?.changeIds.length ?? 0) > 1)
  // MAX across levels, not versions[0].length — when alignable=false we keep
  // the ORIGINAL unaligned versions, and those can have mismatched widths
  // (root=3, child=2). Root-only would crash on versions[1][2].commit_id
  // before the `!alignable` Keep-disabled guard can save the user. MAX + the
  // optional chaining below renders all columns with "—" placeholders for
  // missing cells; Keep stays disabled so no wrong-abandon risk.
  let nVersions = $derived(
    group ? Math.max(...group.versions.map(l => l.length)) : 0
  )

  // A column goes by jj's number for its copy of the root change. Rows above
  // the root carry their own, which can differ (alignColumns). An uneven stack
  // can have a column without a copy of the root: "—", like its empty cell.
  const colLabel = (i: number) => group?.versions[0][i] ? copyLabel(group.versions[0][i]) : '—'

  // --- Cross-diff (works for both stack tips and single-change versions) ---
  // Loader-scoped: crossDiff.error is rendered inline in the compare-section,
  // separate from panel-level `error` so cross-diff failure doesn't hide Keep
  // buttons (`{:else if error}` replaces the entire group view).
  let compareFrom = $state(0)
  let compareTo = $state(1)
  // null = no answer (not in yet, failed, or nothing to compare). [] is an answer:
  // no difference in the files compared, at any level. Never let the first stand for it.
  const crossDiff = createLoader<LevelDiff[] | null, [group: DivergenceGroup, from: number, to: number, limits: ComparedFiles['limits']]>(
    (g, from, to, limits) => compareCopies(g, from, to, limits, api.diffRange),
    null,
  )
  let compared = $state.raw<ComparedFiles>({ union: new Set(), limits: [], incomplete: false })
  let maybeMissed = $derived(crossDiff.value?.length === 0 && compared.incomplete)

  // Levels with one and the same difference (a file that only the root of one
  // copy adds is missing at each level above, too) show it once.
  let levelDiffs = $derived.by(() => {
    const out: { levels: number[]; diff: string }[] = []
    for (const { level, diff } of crossDiff.value ?? []) {
      const same = out.find(d => d.diff === diff)
      if (same) same.levels.push(level)
      else out.push({ levels: [level], diff })
    }
    return out.map(({ levels, diff }) => ({ levels, files: parseDiffContent(diff) }))
  })
  // The tops are alike, and these levels below them aren't.
  let onlyBelow = $derived(!!group && !!crossDiff.value?.length && crossDiff.value[0].level < group.versions.length - 1)

  // The commits compared: the two columns' tips. Null for a column compared
  // with itself, and for one without a copy of the tip (an uneven stack).
  let comparedPair = $derived.by(() => {
    const tips = group?.versions[group.versions.length - 1]
    const from = tips?.[compareFrom]?.commit_id, to = tips?.[compareTo]?.commit_id
    return from && to && from !== to ? { from, to } : null
  })

  // RefinedKind — full taxonomy after tree-delta lands. Feeds both the kind
  // badge AND recommend(). Decision logic lives in divergence.ts (computeRefinedKind).
  let refinedKind = $derived(
    computeRefinedKind(
      group,
      maybeMissed ? 'unknown' : crossDiff.value !== null ? levelDiffs.flatMap(d => d.files.map(f => f.filePath))
        : comparedPair && !crossDiff.error ? 'pending' : 'unknown',
      compared.union,
    )
  )

  // Strategy recommendations — ranked list, [0] rendered as primary card.
  // Recomputes when refinedKind settles (pending→concrete). Immutable-sibling
  // doesn't use this — two hardcoded buttons, see template.
  let strategies = $derived(group ? recommend(group, refinedKind) : [])

  // A descendant merging two column tips is likely the user's manual
  // reconciliation. Detected by divergence.ts (findCrossColumnMerge).
  let crossColumnMerge = $derived(group ? findCrossColumnMerge(group) : null)

  // --- Non-empty descendant confirm ---
  // When keeping a column would abandon a non-empty descendant of the loser,
  // stash the plan and show a confirm. [Rebase onto keeper] is the default
  // (green, leftmost); [Abandon anyway] for throwaway content.
  //
  // g.descendants is the direct children of the versions (classify): a
  // D2-on-D1 chain has D2's parent = D1 (non-divergent) → D2 never enters
  // rebaseSources, and `jj rebase -s D1` pulls it along. A merge M of D1 and a
  // loser IS a direct child, so it is a source too, after D1's rebase has
  // already moved it: keepSteps names it by change id then (see there).
  let pendingPlan: KeepPlan | null = $state(null)

  // --- Out of date? ---
  // jj renumbers a change's copies on any rewrite of one, a snapshot of an
  // edited file included, so after an outside operation a /N on the page may
  // name another copy. Most operations touch none of them, and a warning after
  // each would teach people to ignore it. So every operation makes the sync
  // fetch the panel's data again, only to compare it with what is shown.
  //
  // The panel never loads the new data by itself: columns that swapped under
  // the pointer, or under an open confirm, would turn a click meant for one
  // copy into a Keep of the other. Say so, and let the user reload.
  const latest = createLoader(() => api.divergence(), [] as DivergenceEntry[], undefined, { keepValueOnError: true })
  // The response on screen; null until the panel has loaded (or if it failed).
  // Raw: compared with latest.value by reference.
  let shown = $state.raw<DivergenceEntry[] | null>(null)
  let failed = $state(false)
  let busy = $derived(keepingIdx >= 0 || strategyBusy)
  const latestSync = createOpSync({
    run: () => latest.load(),
    opId: () => opId,
    // An action's own operations move the op-id: look once it has ended.
    gate: () => shown === null || busy,
  })
  let changed = $derived(shown !== null && latest.value !== shown &&
    shownState(latest.value, changeId, pendingPlan !== null) !== shownState(shown, changeId, pendingPlan !== null))

  /** App's graph keeps its rows while this is true: until the panel knows that
   *  its own data still holds, and then for as long as it doesn't, so graph and
   *  panel don't number the same copies differently side by side. */
  export function holdsGraph(): boolean {
    return !failed && (shown === null || changed || latestSync.stale)
  }

  // A check, or the graph's refresh after it, that doesn't get through (a slow
  // or lost server, a dialog or an inline mode holding the graph back) leaves
  // the page unverified: warn then too. Long enough for both on a slow repo.
  const UNVERIFIED_MS = 5000
  let unverified = $derived(!busy && (graphStale || (shown !== null && latestSync.stale)))
  let overdue = $state(false)
  $effect(() => {
    if (!unverified) return
    const t = setTimeout(() => { overdue = true }, UNVERIFIED_MS)
    return () => { clearTimeout(t); overdue = false }
  })
  // Not while an action runs: it ends by closing the panel or by a check.
  let outOfDate = $derived(!busy && (changed || overdue || (shown !== null && latest.error !== '')))

  function fail(message: string) {
    error = message || 'Failed to load divergence'
    failed = true
    loading = false
  }

  // Version load runs exactly once per mount — {#if divergence.active} in
  // App.svelte unmounts on cancel(), and its {#key} remounts for another
  // changeId and for Reload, so changeId never changes in-place. No
  // gen counter or reset block needed; there's no second run to race against.
  $effect(() => {
    const id = untrack(() => changeId) // no dependency: a second run would supersede the first
    if (!id) return

    latestSync.refresh().then(async ok => {
      if (!ok) return fail(latest.error)
      const entries = latest.value
      const groups = classify(entries)
      // Find the group containing the requested changeId — it may be a stack
      // member (not the root), so search changeIds[] not just rootChangeId.
      const found = groups.find(gr => gr.changeIds.includes(id))
      if (!found) {
        error = 'No actionable divergence — may be immutable or already resolved'
        shown = entries
        loading = false
        return
      }
      if (found.versions[0].length < 2) {
        // Divergent-with-immutable-sibling: the other copy was filtered out
        // by `& mutable()`. Can't abandon it (it's in trunk's DAG permanently).
        // Old panel showed an error string with a shell hint; now we offer
        // actionable strategies — split-identity keeps the user's work,
        // abandon-mutable accepts trunk's version. See recommendForImmutableSibling().
        //
        // findRoot's parentCommits.size >= 2 guard ensures these never chain
        // as roots of resolvable stacks — versions[0] here is always the
        // clicked change.
        immutableSibling = found.versions[0][0].commit_id
        shown = entries
        loading = false
        return
      }
      // `compared` BEFORE group: the diff effect depends on both. Setting group
      // first would fire it with no limit → a large fetch, trunk churn included,
      // then again with the limit → the first response discarded.
      // No per-call .catch(): a file list that silently came back empty would
      // leave its files out of the comparison → 'pure-rebase' + HIGH confidence
      // when trees may differ. Let failures bubble to the outer catch → panel error.
      //
      // ALL levels, not just tip — diffRange(tip0, tip1) compares full trees
      // which inherit changes from intermediate levels. The tips' files alone
      // would leave those out → the same false 'pure-rebase' when stacked
      // content differs. Rare (stacked divergence + non-tip edits) but the
      // failure mode is "recommend destructive action with false confidence".
      compared = comparedFiles(found, await Promise.all(
        found.versions.flat().map(v => api.files(v.commit_id))
      ))

      group = found
      shown = entries
      compareTo = Math.min(1, nVersions - 1)
      loading = false
    }).catch(e => fail(e.message))
  })

  // Cross-diff between selected version-tips. createLoader's gen invalidates
  // in-flight fetches when compareFrom/compareTo toggle. Separate from version
  // load — a shared counter would kill the file lists' continuation when this
  // effect fires on group becoming non-null (mid-way through version load's async).
  $effect(() => {
    // reset() first: bumps gen (invalidates prior in-flight) and clears value
    // and error, so no earlier pair's answer or failure shows under this one's
    // label, whether or not there is a pair to load.
    crossDiff.reset()
    compare()
  })

  async function compare(): Promise<boolean> {
    if (!group || !comparedPair) return false
    return crossDiff.load(group, compareFrom, compareTo, compared.limits)
  }

  // The error stays until the answer (load() clears it only on success), and
  // its card with it. Then the button is gone: keep the focus in the panel.
  async function retryCompare() {
    if (!await compare()) return
    await tick()
    if (document.activeElement === document.body) panelEl?.focus()
  }

  // Thin wrapper — logic lives in divergence.ts now (testable in isolation).
  function buildPlan(keeperIdx: number): KeepPlan {
    return buildKeepPlan(group!, keeperIdx)
  }

  // keeperIdx is derivable from pendingPlan (the root-level commit NOT in
  // the abandon list). Both confirm handlers need it; compute once here.
  let pendingKeeperIdx = $derived.by(() => {
    if (!pendingPlan || !group) return -1
    return group.versions[0].findIndex(
      v => !pendingPlan!.abandonCommitIds.includes(v.commit_id)
    )
  })

  async function handleKeep(idx: number) {
    if (!group || !group.alignable || keepingIdx >= 0 || strategyBusy) return
    const plan = buildPlan(idx)
    if (plan.nonEmptyDescendants.length > 0) {
      pendingPlan = plan
      return // wait for confirm
    }
    await execute(plan, idx)
  }

  async function execute(plan: KeepPlan, idx: number) {
    keepingIdx = idx
    try {
      await onkeep(plan)
    } finally {
      keepingIdx = -1
      pendingPlan = null
    }
  }

  // Dispatches a Strategy to the right handler. Centralized so both the
  // primary card button AND secondary pills go through one path.
  // recommend() never emits 'split-identity' — that's immutable-sibling-only,
  // handled by splitMutable()/abandonMutable() below (hardcoded buttons).
  async function applyStrategy(s: Strategy) {
    if (strategyBusy || keepingIdx >= 0) return
    switch (s.kind) {
      case 'keep':
        // targetIdx null → no recommendation on WHICH column; let user pick
        // via the per-column Keep buttons. The card is informational only.
        if (s.targetIdx === null) return
        await handleKeep(s.targetIdx)
        return
      case 'squash': {
        // targetIdx is the --into side; --from is the other column. n=2 and
        // non-stack guaranteed upstream (recommend() gates on both); re-checked
        // here as defense-in-depth for direct callers.
        if (!group || nVersions !== 2 || isStack) return
        const into = s.targetIdx ?? 0
        const from = 1 - into
        const tipLevel = group.versions[group.versions.length - 1]
        strategyBusy = true
        try {
          await onsquash(tipLevel[from].commit_id, tipLevel[into].commit_id)
        } finally { strategyBusy = false }
        return
      }
    }
  }

  // Immutable-sibling actions. Two fixed choices; not routed through
  // Strategy[] (would overload 'keep' with inverted semantics).
  async function splitMutable() {
    if (!immutableSibling || strategyBusy) return
    strategyBusy = true
    try { await onsplit(immutableSibling) } finally { strategyBusy = false }
  }
  async function abandonMutable() {
    if (!immutableSibling || strategyBusy) return
    strategyBusy = true
    try { await onabandon(immutableSibling) } finally { strategyBusy = false }
  }

  // Both answers plan again rather than patch pendingPlan: "Abandon anyway"
  // counts the descendants as losing, so an empty descendant only they sit on
  // is dropped too, and one that stays no longer keeps them as a parent (the
  // abandon would move it onto their own parents). "Rebase onto keeper" moves
  // them to the keeper at their ORIGINAL parent's level (a merge keeps its
  // other parents), next to the plan's own rebaseSources (empty descendants
  // something hangs on); keepSteps runs one rebase per distinct parent set,
  // BEFORE the abandon.
  // "Abandon anyway"'s plan, built while the confirm is open: it names what
  // the abandon moves besides (carriedOff), and the button runs this plan.
  let abandonAnywayPlan = $derived(pendingPlan && group ? buildKeepPlan(group, pendingKeeperIdx, 'abandon') : null)
  let carried = $derived(abandonAnywayPlan ? carriedOff(abandonAnywayPlan) : [])
  // ...and the bookmarks on the listed commits, which it moves to the kept version.
  let movedBookmarks = $derived.by(() => {
    if (!abandonAnywayPlan || !pendingPlan) return []
    const listed = new Set(pendingPlan.nonEmptyDescendants.map(d => d.commit_id))
    return bookmarksOffAbandoned(abandonAnywayPlan).filter(b => listed.has(b.from.commit_id))
  })

  function confirmAbandonDescendants() {
    if (!abandonAnywayPlan) return
    execute(abandonAnywayPlan, pendingKeeperIdx)
  }

  function confirmRebaseDescendants() {
    if (!pendingPlan || !group) return
    execute(buildKeepPlan(group, pendingKeeperIdx, 'rebase'), pendingKeeperIdx)
  }

  // RefinedKind → badge text. Shown in the header; updates as cross-diff lands.
  const kindLabel: Record<RefinedKind, { text: string; hint: string }> = {
    'pending':       { text: '…',               hint: 'Loading tree diff to refine classification…' },
    'unknown':       { text: 'not compared',    hint: 'How the copies differ isn\'t known: comparing them failed, not all of them have been compared, or a file that differs may be missing from jj\'s lists.' },
    'metadata-only': { text: 'metadata only',   hint: 'Same tree, same parent — only description/author differ.' },
    'edit-conflict': { text: 'edit conflict',   hint: 'Both versions have unique edits from the same base.' },
    'pure-rebase':   { text: 'pure rebase',     hint: 'Trees identical (modulo trunk). Either version is safe.' },
    'rebase-edit':   { text: 'rebase + edit',   hint: 'One version has edits the other doesn\'t. Check the diff before keeping.' },
    'compound':      { text: 'compound',        hint: '3+ versions or non-alignable columns. Resolve manually.' },
  }

  // Strategy → button verb + what jj will run (for the title tooltip).
  // recommend() only emits keep/squash; split-identity is immutable-sibling
  // only (hardcoded buttons, doesn't go through strategyCard).
  const strategyLabel: Record<'keep' | 'squash', { verb: string; cmd: (s: Strategy) => string }> = {
    'keep':   { verb: 'Keep',   cmd: s => s.targetIdx === null ? 'jj abandon <other>' : `Keep ${colLabel(s.targetIdx)} (abandons others)` },
    'squash': { verb: 'Squash', cmd: s => s.targetIdx === null ? 'jj squash --from /? --into /?' : `jj squash --from ${colLabel(1 - s.targetIdx)} --into ${colLabel(s.targetIdx)}` },
  }
</script>

<!-- svelte-ignore a11y_no_noninteractive_element_interactions --
     keydown is for Escape-to-close only; buttons inside handle their own clicks. -->
<div class="panel divergence-panel" role="region" aria-label="Divergence resolution" tabindex="-1" bind:this={panelEl} onkeydown={handleKeydown}>
  <div class="panel-header" class:warned={outOfDate}>
    <span class="panel-title">
      Divergence
      {#if immutableSibling}
        <span class="kind-badge kind-immut" class:warned-hide={outOfDate} title="The other copy is in immutable history (trunk). It cannot be abandoned.">
          immutable sibling
        </span>
      {:else if group}
        <span class="kind-badge" class:warned-hide={outOfDate} title={kindLabel[refinedKind].hint}>
          {kindLabel[refinedKind].text}
        </span>
        {#if isStack}
          <span class="stack-badge" class:warned-hide={outOfDate}>{group.changeIds.length}-change stack</span>
        {/if}
      {/if}
    </span>
    <!-- In the header, whose height is fixed: nothing in the panel moves when the
         warning comes or goes, so a click on its way to a Keep lands where it was
         aimed. The confirm's overlay doesn't cover it either. -->
    {#if outOfDate}
      <div class="out-of-date" role="alert" title="The copies shown here, or the graph beside them, may have changed since they were loaded. Reload shows them as they are now.">
        <span class="warn-icon" aria-hidden="true">⚠</span>
        <span class="warn-text">Copy numbers may be out of date</span>
        <button class="btn btn-sm" onclick={onreload}>Reload</button>
      </div>
    {/if}
    <button class="close-btn" onclick={onclose} aria-label="Close">×</button>
  </div>

  {#if loading}
    <div class="panel-content">
      <div class="empty-state"><div class="spinner"></div><span>Loading…</span></div>
    </div>
  {:else if error}
    <div class="panel-content">
      <div class="error-message">{error}</div>
      {#if failed}<button class="btn retry" onclick={onreload}>Try again</button>{/if}
    </div>
  {:else if immutableSibling}
    <!-- Divergent-with-immutable-sibling: the other copy is trunk. No columns
         to keep — the immutable side is permanent. Two hardcoded actions;
         NOT routed through Strategy[] (would overload 'keep' semantics). -->
    <div class="panel-content">
      <div class="divergence-info">
        Change <span class="change-id-highlight">{changeId.slice(0, 12)}</span>
        is divergent with an <strong>immutable</strong> copy (likely in trunk history).
        That copy cannot be abandoned.
      </div>
      <div class="strategy-card conf-medium">
        <div class="strategy-head">
          <span class="strategy-verb">Split identity</span>
          <span class="strategy-conf">recommended</span>
        </div>
        <div class="strategy-reason">{immutableSiblingCopy.splitReason}</div>
        <div class="strategy-actions">
          <button class="strategy-apply"
            onclick={splitMutable}
            disabled={strategyBusy}
            title="jj metaedit --update-change-id {immutableSibling.slice(0, 8)}"
          >
            {strategyBusy ? 'Applying…' : 'Apply'}
          </button>
          <button class="strategy-pill"
            onclick={abandonMutable}
            disabled={strategyBusy}
            title="{immutableSiblingCopy.abandonReason} — jj abandon {immutableSibling.slice(0, 8)}"
          >
            Abandon mutable
          </button>
        </div>
      </div>
    </div>
  {:else if group}
    <div class="panel-content">
      {#if pendingPlan}
        <!-- Non-empty descendant confirm — blocks the view until resolved -->
        <div class="confirm-overlay">
          <div class="confirm-box">
            <div class="confirm-title">Non-empty commits on the losing stack</div>
            {#each pendingPlan.nonEmptyDescendants as d}
              <div class="confirm-item">
                <span class="confirm-id">{d.commit_id.slice(0, 8)}</span>
                <span class="confirm-desc">{d.description || '(no description)'}</span>
              </div>
            {/each}
            <div class="confirm-hint">Rebase moves them (and their descendants) onto the keeper. Abandon discards their content.</div>
            {#if carried.length > 0}
              <div class="confirm-hint">Abandon anyway keeps the {carried.length === 1 ? 'commit' : `${carried.length} commits`} on top of them, moved onto what they sat on:</div>
              {#each carried as c}
                <div class="confirm-carried">
                  <div class="confirm-item">
                    <span class="confirm-id">{c.entry.commit_id.slice(0, 8)}</span>
                    <span class="confirm-desc">{c.entry.description || '(no description)'}</span>
                  </div>
                  {#each c.onto as d}
                    <div class="confirm-item confirm-dest">
                      <span class="confirm-onto">→</span>
                      {#if d.root}
                        <span class="confirm-id">root</span>
                      {:else}
                        <span class="confirm-id">{d.commitId.slice(0, 8)}</span>
                        <span class="confirm-desc">{d.description || '(no description)'}</span>
                      {/if}
                    </div>
                  {/each}
                </div>
              {/each}
            {/if}
            {#if movedBookmarks.length > 0}
              <div class="confirm-hint">Abandon anyway moves {movedBookmarks.length === 1 ? 'the bookmark' : 'the bookmarks'} on them to the kept copy of the commit they sat on (a push moves the remote {movedBookmarks.length === 1 ? 'branch' : 'branches'} there too):</div>
              {#each movedBookmarks as b}
                <div class="confirm-item confirm-bookmark">
                  <span class="confirm-name">{b.name}</span>
                  <span class="confirm-onto">→</span>
                  <span class="confirm-id">{b.onto.commit_id.slice(0, 8)}</span>
                  <span class="confirm-desc">{b.onto.description || '(no description)'}</span>
                </div>
              {/each}
            {/if}
            <div class="confirm-actions">
              <button class="dp-btn-confirm" onclick={confirmRebaseDescendants}
                title="jj rebase -s onto keeper at the same stack level — keeps their content, moves them to the winning stack">
                Rebase onto keeper
              </button>
              <button class="dp-btn-abandon" onclick={confirmAbandonDescendants}
                title="Discards their content">
                Abandon anyway
              </button>
              <button class="btn" onclick={() => pendingPlan = null}>Cancel</button>
            </div>
          </div>
        </div>
      {/if}

      {#if crossColumnMerge}
        <div class="merge-warning">
          <span class="warn-icon">⚠</span>
          <span class="warn-text">
            <span class="warn-id">{crossColumnMerge.commit_id.slice(0, 8)}</span>
            merges multiple versions — this may be your manual reconciliation. Keeping a column will abandon one of its parents.
          </span>
        </div>
      {/if}

      <div class="divergence-info">
        Change <span class="change-id-highlight">{group.rootChangeId.slice(0, 12)}</span>
        {#if isStack}<span class="info-detail">+ {group.changeIds.length - 1} descendant{group.changeIds.length > 2 ? 's' : ''}</span>{/if}
        — {nVersions} copies
        {#if group.liveVersion !== null}
          <span class="live-hint" title="@ descends from this column — likely your active work">
            (copy {colLabel(group.liveVersion)} is live)
          </span>
        {/if}
      </div>

      {#if crossDiff.error}
        <!-- The button is in the top right corner, where the recommendation that
             replaces this card has none: a second click must not land on Apply. -->
        <div class="strategy-card compare-failed" role="alert">
          <div class="strategy-head">
            <span class="strategy-verb">Couldn't compare {colLabel(compareFrom)} and {colLabel(compareTo)}</span>
            <button class="btn btn-sm" onclick={retryCompare}>{crossDiff.loading ? 'Trying again…' : 'Try again'}</button>
          </div>
          <div class="strategy-reason">
            They may differ, so nothing is recommended.{#if group.alignable}{' '}You can still keep a copy by hand.{/if}
          </div>
        </div>
      {/if}
      {@render strategyCard()}

      <!-- Columns: one per version, rows = stack levels. For single-change
           divergence this is 1 row × N columns = the old card layout.
           Optional chaining for arity-mismatch (!alignable) cases where
           nVersions=MAX(...) exceeds some level's width — cell renders "—"
           instead of crashing on undefined.commit_id. Keep stays disabled. -->
      <div class="version-columns" style="--n-cols: {nVersions}">
        {#each Array(nVersions) as _, colIdx}
          {@const colCommitIds = new Set(group.versions.map(l => l[colIdx]?.commit_id).filter(Boolean))}
          {@const rootV = group.versions[0][colIdx]}
          <div class="version-col" class:col-live={group.liveVersion === colIdx} class:col-from={colIdx === compareFrom} class:col-to={colIdx === compareTo}>
            <div class="col-header">
              <span class="col-idx">{colLabel(colIdx)}</span>
              {#if group.liveVersion === colIdx}<span class="live-dot" title="@ descends from here">●</span>{/if}
            </div>
            <!-- Description line — the metadata-only discriminator. first_line()
                 from the template (divergence.go:42). Highlighted when THIS is
                 the thing to compare (metadata-only case). -->
            <div class="col-desc" class:col-desc-key={refinedKind === 'metadata-only'}
              title={rootV?.description}>
              {rootV?.description || '(no description)'}
            </div>
            <!-- Parent commit chip — for diff-parent cases these DIFFER and
                 answer "which trunk point?"; for same-parent they match. -->
            <div class="col-parent" class:col-parent-key={group.kind === 'diff-parent'}
              title="Parent commit. Cross-reference in the log to see which trunk point this sits on.">
              <span class="col-parent-label">on</span>
              <span class="col-parent-id">{rootV?.parent_commit_ids[0]?.slice(0, 8) ?? '—'}</span>
            </div>
            {#each group.changeIds as cid, levelIdx}
              {@const v = group.versions[levelIdx][colIdx]}
              <div class="version-cell">
                <span class="cell-change-id">{cid.slice(0, 8)}{v ? copyLabel(v) : ''}</span>
                <span class="cell-commit-id">{v?.commit_id.slice(0, 8) ?? '—'}</span>
                {#if v && v.bookmarks.length > 0}
                  <span class="cell-bookmarks">{v.bookmarks.join(', ')}</span>
                {/if}
              </div>
            {/each}
            {#each group.descendants.filter(d => d.parent_commit_ids.some(p => colCommitIds.has(p))) as d}
              <div class="version-cell descendant-cell" title="Non-divergent descendant — pins this column visible">
                <span class="descendant-marker">└</span>
                <span class="cell-commit-id">{d.commit_id.slice(0, 8)}</span>
                <span class="cell-desc">{d.description || '(no description)'}</span>
                {#if d.empty}<span class="empty-tag">empty</span>{/if}
              </div>
            {/each}
            <button
              class="keep-btn"
              class:keep-live={group.liveVersion === colIdx}
              onclick={() => handleKeep(colIdx)}
              disabled={keepingIdx >= 0 || strategyBusy || !group.alignable}
              title={group.alignable ? '' : 'Columns don\'t form clean descent chains — one-click keep would abandon wrong commits. Resolve with jj abandon <commit_id>.'}
            >
              {keepingIdx === colIdx ? 'Keeping…' : 'Keep'}
            </button>
          </div>
        {/each}
      </div>

      {#if nVersions >= 2}
        <div class="compare-section">
          <div class="compare-header">
            <span class="compare-label">Diff {colLabel(compareFrom)} → {colLabel(compareTo)}</span>
            {#if nVersions > 2}
              <select class="compare-select" bind:value={compareFrom}>
                {#each Array(nVersions) as _, i}<option value={i}>{colLabel(i)}</option>{/each}
              </select>
              <span class="compare-arrow">→</span>
              <select class="compare-select" bind:value={compareTo}>
                {#each Array(nVersions) as _, i}<option value={i}>{colLabel(i)}</option>{/each}
              </select>
            {/if}
            {#if compared.union.size > 0}
              <span class="file-count">{compared.union.size} file{compared.union.size !== 1 ? 's' : ''} in union</span>
            {/if}
          </div>

          {#if crossDiff.loading}
            <div class="diff-loading">Loading diff…</div>
          {:else if crossDiff.error}
            <div class="diff-empty diff-error">{crossDiff.error}</div>
          {:else if crossDiff.value === null}
            {#if compareFrom !== compareTo && !comparedPair}
              <div class="diff-empty">Nothing to compare: one of these columns has no copy of the top change</div>
            {/if}
          {:else if crossDiff.value.length === 0}
            <!-- For same-parent the whole trees were compared: "only metadata".
                 For differing parents only the files THIS change owns: the trees
                 may still differ via trunk churn (which was filtered out). -->
            <div class="diff-empty">
              {#if maybeMissed}
                No difference in the files jj lists for these copies, but its lists can lack a deleted file, so they may still differ
              {:else if !group.alignable}
                The top changes are alike. Those below them weren't compared, so the copies may still differ
              {:else if group.kind === 'same-parent'}
                Trees identical — only metadata differs
              {:else}
                No content drift in change-owned files — differences are trunk churn only
              {/if}
            </div>
          {:else}
            {#if onlyBelow}
              <div class="below-note">The top changes are alike, but the copies differ below them:</div>
            {:else if isStack}
              <div class="below-note">This is how the top changes differ. Those below them weren't compared, and may differ too:</div>
            {/if}
            {#each levelDiffs as { levels, files }}
              <div class="cross-diff">
                {#if onlyBelow}
                  <div class="level-label">
                    {#each levels as level, i}
                      {@const at = group.versions[level]}
                      {i > 0 ? ', ' : ''}<span class="level-id">{group.changeIds[level].slice(0, 8)}</span> {copyLabel(at[compareFrom])} → {copyLabel(at[compareTo])}
                    {/each}
                  </div>
                {/if}
                {#each files as file}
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
              </div>
            {/each}
          {/if}
        </div>
      {/if}
    </div>
  {/if}
</div>

<!-- Strategy recommendation card — primary (#1 in ranked list) rendered
     prominently with confidence-tinted accent, secondaries as small pills.
     Only rendered in the normal-group path; immutable-sibling uses hardcoded
     buttons (two fixed actions, no ranking). Empty list = no card. -->
{#snippet strategyCard()}
  {#if strategies.length > 0}
    {@const primary = strategies[0]}
    {@const label = strategyLabel[primary.kind]}
    <!-- null targetIdx = "we don't know which direction". keep: informational
         only (per-column buttons below). squash: offer BOTH directions —
         defaulting to /0 silently would be arbitrary. -->
    {@const needsDirection = primary.targetIdx === null}
    <div class="strategy-card conf-{primary.confidence}">
      <div class="strategy-head">
        <span class="strategy-verb">{label.verb}
          {#if primary.targetIdx !== null}<span class="strategy-target">{colLabel(primary.targetIdx)}</span>{/if}
        </span>
        <span class="strategy-conf">{primary.confidence}</span>
      </div>
      <div class="strategy-reason">{primary.reason}</div>
      <div class="strategy-actions">
        {#if !needsDirection}
          <button class="strategy-apply"
            onclick={() => applyStrategy(primary)}
            disabled={strategyBusy || keepingIdx >= 0}
            title={label.cmd(primary)}
          >
            {strategyBusy ? 'Applying…' : 'Apply'}
          </button>
        {:else if primary.kind === 'squash'}
          <!-- Directional squash: two buttons, each a concrete --into. -->
          {#each [0, 1] as into}
            <button class="strategy-apply"
              onclick={() => applyStrategy({ ...primary, targetIdx: into })}
              disabled={strategyBusy || keepingIdx >= 0}
              title="jj squash --from {colLabel(1 - into)} --into {colLabel(into)}"
            >
              {strategyBusy ? '…' : `Into ${colLabel(into)}`}
            </button>
          {/each}
        {/if}
        <!-- keep with targetIdx null → no button, per-column Keep handles it.
             The reason text already says "pick"; no extra hint needed. -->
        {#each strategies.slice(1) as s}
          {@const sLabel = strategyLabel[s.kind]}
          <button class="strategy-pill"
            onclick={() => applyStrategy(s)}
            disabled={strategyBusy || keepingIdx >= 0}
            title="{s.reason} — {sLabel.cmd(s)}"
          >
            {sLabel.verb}{#if s.targetIdx !== null} {colLabel(s.targetIdx)}{/if}
          </button>
        {/each}
      </div>
    </div>
  {/if}
{/snippet}

<style>
  .divergence-panel { display: flex; flex-direction: column; flex: 1; overflow: hidden; outline: none; }

  .panel-title {
    display: flex; align-items: center; gap: 8px;
  }
  .kind-badge {
    font-size: var(--fs-xs); font-weight: 600; text-transform: none; letter-spacing: 0;
    padding: 1px 6px; border-radius: 3px;
    background: var(--surface1); color: var(--subtext0);
  }
  .stack-badge {
    font-size: var(--fs-xs); font-weight: 600; text-transform: none; letter-spacing: 0;
    padding: 1px 6px; border-radius: 3px;
    background: var(--amber); color: var(--crust);
  }
  .panel-content { flex: 1; overflow-y: auto; padding: 12px; position: relative; }

  .merge-warning {
    display: flex; gap: 8px; align-items: flex-start;
    padding: 8px 10px; margin-bottom: 12px;
    background: var(--surface0); border-left: 3px solid var(--amber);
    border-radius: 4px; font-size: var(--fs-sm);
  }
  /* One line that shortens rather than wraps: the header can't grow. */
  .panel-header { container-type: inline-size; }
  @container (max-width: 480px) {
    .warned-hide { display: none; } /* the warning needs the room more */
  }
  .panel-header.warned { background: color-mix(in srgb, var(--amber) 12%, var(--base)); }
  .out-of-date {
    display: flex; gap: 8px; align-items: center; justify-content: flex-end;
    flex: 1; min-width: 0; margin: 0 8px 0 12px; font-size: var(--fs-sm);
  }
  .out-of-date .warn-text {
    color: var(--text); min-width: 0;
    overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
  }
  .out-of-date .btn { flex-shrink: 0; color: var(--amber); border-color: var(--amber); }
  .warn-icon { color: var(--amber); flex-shrink: 0; }
  .warn-text { color: var(--subtext0); }
  .warn-id { color: var(--text); font-family: var(--font-mono); }

  .divergence-info { color: var(--subtext0); font-size: var(--fs-md); margin-bottom: 12px; }
  .change-id-highlight { color: var(--amber); font-family: var(--font-mono); font-weight: 600; }
  .info-detail { color: var(--overlay0); font-size: var(--fs-sm); }
  .live-hint { color: var(--green); font-size: var(--fs-sm); margin-left: 6px; }

  .version-columns {
    display: grid;
    grid-template-columns: repeat(var(--n-cols), minmax(0, 1fr));
    gap: 10px;
    margin-bottom: 16px;
  }
  .version-col {
    display: flex; flex-direction: column; gap: 6px;
    padding: 10px 12px; border-radius: 6px;
    background: var(--surface0);
    border: 1px solid var(--surface1);
    border-top: 3px solid var(--surface1);
    /* Subtle lift — columns are CHOICES, not just data rows. */
    box-shadow: 0 1px 3px rgba(0,0,0,0.06), inset 0 1px 0 rgba(255,255,255,0.02);
    transition: border-color var(--anim-duration) var(--anim-ease);
  }
  .version-col.col-live { border-top-color: var(--green); }
  /* diff-selector from/to markers — corner indicator dots, not noisy full-
     height borders that compete with the confidence accent. */
  .version-col.col-from::before,
  .version-col.col-to::before {
    content: ''; position: absolute; width: 6px; height: 6px; border-radius: 50%;
    top: 6px;
  }
  .version-col { position: relative; }
  .version-col.col-from::before { left: 6px; background: var(--red); }
  .version-col.col-to::before { right: 6px; background: var(--green); }

  .col-header {
    display: flex; align-items: center; gap: 6px;
    font-family: var(--font-mono); font-size: var(--fs-md); font-weight: 700;
    color: var(--subtext1); padding-bottom: 6px;
  }
  .col-idx {
    color: var(--overlay0);
    /* /N is the column's "name" — make it readable. */
    font-size: var(--font-size); letter-spacing: -0.02em;
  }
  .live-dot { color: var(--green); font-size: var(--fs-xs); }

  /* Description — THE discriminator for metadata-only. When it IS the key
     difference (.col-desc-key), quote-block it with an amber accent so the
     eye lands there first. */
  .col-desc {
    font-size: var(--fs-sm); color: var(--text); line-height: 1.4;
    padding: 2px 0 6px; border-bottom: 1px solid var(--surface1);
    overflow: hidden; text-overflow: ellipsis;
    display: -webkit-box; -webkit-line-clamp: 2; line-clamp: 2; -webkit-box-orient: vertical;
  }
  .col-desc-key {
    padding: 6px 8px; margin: 2px 0 4px;
    border-left: 2px solid var(--amber); border-bottom: none;
    background: color-mix(in srgb, var(--amber) 6%, transparent);
    border-radius: 0 3px 3px 0;
    font-weight: 500;
  }

  /* Parent commit chip. For diff-parent (fresher-trunk question), these
     DIFFER — amber tint calls attention. For same-parent they match so
     the subdued default styling de-emphasizes. */
  .col-parent {
    display: inline-flex; align-items: baseline; gap: 4px;
    padding: 2px 0; font-size: var(--fs-xs);
  }
  .col-parent-label {
    color: var(--overlay0); font-size: var(--fs-2xs);
    text-transform: uppercase; letter-spacing: 0.04em;
  }
  .col-parent-id {
    font-family: var(--font-mono); color: var(--subtext0);
    padding: 1px 5px; border-radius: 2px;
    background: var(--surface1);
  }
  /* diff-parent case — parents differ, this IS the answer to "fresher trunk" */
  .col-parent-key .col-parent-id {
    background: color-mix(in srgb, var(--amber) 14%, var(--surface1));
    color: var(--text);
    border: 1px solid color-mix(in srgb, var(--amber) 30%, transparent);
  }

  .version-cell {
    display: flex; align-items: baseline; gap: 6px;
    font-family: var(--font-mono); font-size: var(--fs-sm);
    padding: 2px 0; min-width: 0;
  }
  .cell-change-id { color: var(--amber); flex-shrink: 0; }
  .cell-commit-id { color: var(--subtext0); flex-shrink: 0; }
  .cell-bookmarks {
    color: var(--lavender); font-size: var(--fs-xs);
    overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
  }
  .cell-desc {
    color: var(--text); font-family: inherit; font-size: var(--fs-xs);
    overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
  }
  .descendant-cell { opacity: 0.7; padding-left: 8px; }
  .descendant-marker { color: var(--overlay0); }
  .empty-tag {
    font-size: var(--fs-2xs); padding: 0 4px; border-radius: 2px;
    background: var(--surface2); color: var(--overlay1);
  }

  .keep-btn {
    margin-top: auto; padding: 6px 10px;
    background: var(--surface1); border: 1px solid var(--surface2); color: var(--text);
    border-radius: 4px; cursor: pointer;
    font-size: var(--fs-sm); font-weight: 700; letter-spacing: 0.02em;
    transition: background var(--anim-duration) var(--anim-ease), transform var(--anim-duration) var(--anim-ease);
  }
  .keep-btn.keep-live {
    background: color-mix(in srgb, var(--green) 12%, var(--surface1));
    border-color: var(--green); color: var(--green);
  }
  .keep-btn:hover:not(:disabled) { background: var(--surface2); transform: translateY(-1px); }
  .keep-btn.keep-live:hover:not(:disabled) { background: var(--green); color: var(--crust); }
  .keep-btn:active:not(:disabled) { transform: translateY(0); }
  .keep-btn:disabled { opacity: 0.4; cursor: not-allowed; }

  .compare-section { border-top: 1px solid var(--surface1); padding-top: 12px; }
  .compare-header {
    display: flex; align-items: center; gap: 8px;
    margin-bottom: 10px; flex-wrap: wrap;
  }
  .compare-label { color: var(--subtext0); font-size: var(--fs-sm); font-weight: 600; }
  .compare-select {
    background: var(--surface0); color: var(--text);
    border: 1px solid var(--surface1); border-radius: 3px;
    padding: 2px 6px; font-family: var(--font-mono); font-size: var(--fs-sm);
  }
  .compare-arrow { color: var(--overlay0); }
  .file-count { color: var(--overlay0); font-size: var(--fs-xs); margin-left: auto; }

  .diff-loading, .diff-empty {
    color: var(--text-faint); font-size: var(--fs-md); padding: 12px 0; text-align: center;
  }
  .diff-error { color: var(--red); }
  .cross-diff { margin-top: 4px; }
  .below-note { color: var(--subtext0); font-size: var(--fs-md); }
  .level-label { color: var(--subtext0); font-size: var(--fs-sm); margin: 10px 0 4px; }
  .level-id { font-family: var(--font-mono); }

  .confirm-overlay {
    position: absolute; inset: 0; z-index: 10;
    background: var(--backdrop);
    display: flex; align-items: center; justify-content: center;
  }
  .confirm-box {
    background: var(--base); border: 1px solid var(--surface1);
    border-radius: 6px; padding: 16px;
    max-width: 420px; width: 90%;
  }
  .confirm-title { font-weight: 700; margin-bottom: 10px; color: var(--red); }
  .confirm-item {
    display: flex; gap: 8px; padding: 4px 0;
    font-family: var(--font-mono); font-size: var(--fs-sm);
  }
  .confirm-id { color: var(--subtext0); }
  .confirm-desc { color: var(--text); }
  .confirm-onto { color: var(--text-faint); }
  .confirm-dest { padding-left: 2ch; }
  .confirm-name { color: var(--lavender); }
  .confirm-hint { margin-top: 10px; font-size: var(--fs-sm); color: var(--overlay0); }
  .confirm-actions { display: flex; gap: 8px; margin-top: 14px; }
  .dp-btn-confirm {
    padding: 4px 12px; background: var(--green); color: var(--crust);
    border: none; border-radius: 3px; cursor: pointer; font-size: var(--fs-sm); font-weight: 600;
  }
  .dp-btn-abandon {
    padding: 4px 12px; background: var(--red); color: var(--crust);
    border: none; border-radius: 3px; cursor: pointer; font-size: var(--fs-sm); font-weight: 600;
  }

  .empty-state {
    display: flex; flex-direction: column; align-items: center; justify-content: center;
    gap: 8px; padding: 48px 24px; color: var(--text-faint); font-size: var(--font-size);
  }
  .error-message { color: var(--red); font-size: var(--fs-md); padding: 12px; }
  .retry { margin-left: 12px; }

  .kind-immut { background: var(--amber); color: var(--crust); }

  /* Strategy card — confidence-tinted left accent. High = green (near-certain
     no content risk), medium = amber (plausible but verify), low = overlay
     (informational). Visually bridges to the columns below: narrower bottom
     margin + bottom-only radius = "this card annotates those columns". */
  .strategy-card {
    padding: 10px 14px; margin-bottom: 10px;
    background: linear-gradient(to bottom,
      var(--surface0),
      color-mix(in srgb, var(--surface0) 60%, transparent));
    border-radius: 6px 6px 3px 3px;
    border-left: 3px solid var(--overlay0);
  }
  .strategy-card.conf-high   { border-left-color: var(--green); }
  .strategy-card.conf-medium { border-left-color: var(--amber); }
  .strategy-card.compare-failed { border-left-color: var(--red); }
  .compare-failed .btn { margin-left: auto; }

  .strategy-head {
    display: flex; align-items: center; gap: 6px; margin-bottom: 3px;
  }
  .strategy-verb {
    font-size: var(--font-size); font-weight: 700; color: var(--text);
    letter-spacing: -0.01em;
  }
  .strategy-target {
    font-family: var(--font-mono); font-weight: 700; color: var(--amber);
    margin-left: 1px;
  }
  .strategy-conf {
    font-size: var(--fs-3xs); font-weight: 700; text-transform: uppercase; letter-spacing: 0.08em;
    padding: 2px 6px; border-radius: 3px;
    background: var(--surface1); color: var(--subtext0);
    /* Sit tight against the verb, not floating off to the right. */
  }
  .conf-high .strategy-conf {
    background: color-mix(in srgb, var(--green) 18%, var(--surface1)); color: var(--green);
  }
  .conf-medium .strategy-conf {
    background: color-mix(in srgb, var(--amber) 18%, var(--surface1)); color: var(--amber);
  }

  .strategy-reason {
    font-size: var(--fs-sm); color: var(--subtext0); line-height: 1.45;
  }
  .strategy-reason:not(:last-child) { margin-bottom: 8px; }

  .strategy-actions {
    display: flex; align-items: center; gap: 6px; flex-wrap: wrap;
  }
  .strategy-apply {
    padding: 5px 16px; font-size: var(--fs-sm); font-weight: 700;
    background: var(--surface1); color: var(--text);
    border: 1px solid var(--surface2); border-radius: 4px; cursor: pointer;
    letter-spacing: 0.01em;
    transition: background var(--anim-duration) var(--anim-ease), transform var(--anim-duration) var(--anim-ease);
  }
  .conf-high .strategy-apply {
    background: var(--green); color: var(--crust); border-color: var(--green);
    /* High confidence = decisive weight */
    box-shadow: 0 1px 2px color-mix(in srgb, var(--green) 25%, transparent);
  }
  .conf-medium .strategy-apply {
    background: color-mix(in srgb, var(--amber) 10%, var(--surface1));
    border-color: var(--amber); color: var(--amber);
  }
  .strategy-apply:hover:not(:disabled) { transform: translateY(-1px); filter: brightness(1.08); }
  .strategy-apply:active:not(:disabled) { transform: translateY(0); }
  .strategy-apply:disabled { opacity: 0.4; cursor: not-allowed; }

  .strategy-pill {
    padding: 3px 10px; font-size: var(--fs-xs); font-weight: 500;
    background: transparent; color: var(--subtext0);
    border: 1px solid var(--surface2); border-radius: 12px; cursor: pointer;
    transition: background var(--anim-duration) var(--anim-ease), color var(--anim-duration) var(--anim-ease);
  }
  .strategy-pill:hover:not(:disabled) { background: var(--surface1); color: var(--text); }
  .strategy-pill:disabled { opacity: 0.4; cursor: not-allowed; }

  .panel-content::-webkit-scrollbar { width: 8px; }
  .panel-content::-webkit-scrollbar-track { background: transparent; }
  .panel-content::-webkit-scrollbar-thumb { background: var(--surface0); border-radius: 4px; }
  .panel-content::-webkit-scrollbar-thumb:hover { background: var(--surface1); }
</style>
