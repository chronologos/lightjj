<script lang="ts">
  import { tick, untrack, onDestroy } from 'svelte'
  import type { Snippet } from 'svelte'
  import { SvelteSet, SvelteMap } from 'svelte/reactivity'
  import { api, diffTargetKey, imageBaseRevision, MAX_RANGE_IDS, FILE_TYPE_LABELS, type FileChange, type DiffTarget, type DiffSide } from './api'
  import { parseDiffContent, fileChangesOf, firstChangedLine, hunkIndexForLine, type DiffFile, type DiffLine } from './diff-parser'
  import { showsSplit } from './split-view'
  import { expandGaps, type ExpandedDiff } from './context-expand'
  import type { WordSpan } from './word-diff'
  import {
    derivedCache, collapseStateCache, parseDiffSettled, lruSet,
    DERIVED_CACHE_SIZE, COLLAPSE_CACHE_SIZE, type DerivedCacheEntry,
  } from './diff-cache'
  import { groupByWithIndex } from './group-by'
  import { computeWordDiffs } from './word-diff'
  import { highlightLines } from './highlighter'
  import { detectLanguage, needsLegacyParser, ensureLegacyParsers } from './languages'
  import { createDiffDerivation } from './diff-derivation.svelte'
  import { createLoader } from './loader.svelte'
  import { fileMarkerLen } from './conflict-markers'
  import { createFileActions } from './file-actions.svelte'
  import { useUnsaved, type UnsavedHandle } from './unsaved'
  import DiffFileView, { type DiffLineInfo } from './DiffFileView.svelte'
  import SearchResults from './SearchResults.svelte'
  import SplitToggle from './SplitToggle.svelte'
  import ReviewJumpList from './ReviewJumpList.svelte'
  import FileComparePicker from './FileComparePicker.svelte'
  import FileSelectionPanel from './FileSelectionPanel.svelte'
  import type { ContextMenuItem, ContextMenuHandler } from './ContextMenu.svelte'
  import type { Message } from './MessageBar.svelte'
  import AnnotationBubble from './AnnotationBubble.svelte'
  import { createAnnotationStore, exportMarkdown, exportJSON, isReviewedMarker } from './annotations.svelte'
  import { FILE_LEVEL, type Annotation, type AnnotationSeverity } from './api'
  import { anchorText, isReviewedReview, SEVERITY_VAR, type PlacedReview, type Severity } from './review'
  import type { CommentMode, CommentVisibility } from './comment-visibility.svelte'
  import { holdViewport } from './virtual.svelte'
  import { createSymbolHover, symbolTarget } from './symbol-hover.svelte'
  import SymbolHover from './SymbolHover.svelte'

  interface Props {
    diffContent: string
    changedFiles: FileChange[]
    /** What's LOADED — nav.loadedTarget in App, set SYNCHRONOUSLY at navigate
     *  (leads diffContent — that's progressive rendering). Not the cursor position.
     *  During squash mode the cursor moves but this stays frozen, by design. */
    diffTarget: DiffTarget | undefined
    diffLoading: boolean
    /** True from navigate until diff content resolves. Set SYNCHRONOUSLY at
     *  navigate-time so the spinner shows with no gap — diffLoading alone has
     *  a one-macrotask delay (setTimeout 0 defer in loader.svelte.ts). */
    diffPending?: boolean
    /** `diffTargetKey` of the target `diffContent` was last set FOR — trails
     *  `diffTarget` during a fetch. Equality with activeRevisionId is the
     *  "content matches target" invariant. Covers snapshot-refresh (isRefresh
     *  path) where diffPending stays false but commit_id still churns. */
    diffContentKey: string
    splitView: boolean
    vis: CommentVisibility
    /** Revision metadata header (change_id, description, bookmarks, describe
     *  editor). Rendered in single-rev mode; multi-check shows a simpler
     *  built-in header. Extracted to a snippet because the describe/bookmark/
     *  divergence flow is App's concern — DiffPanel just provides a slot. */
    header?: Snippet
    /** When truthy, shows the file-selection panel (checkbox list). The string
     *  value drives title/count labels. `false` = normal diff view. */
    fileSelectionMode: 'squash' | 'split' | false
    /** What that panel lists, when it isn't changedFiles: squash moves the checked
     *  revisions' own files, and the diff of several can take in others. */
    selectionFiles?: FileChange[]
    /** Revisions a multi-check diff takes in besides the checked ones. */
    pulledInCount?: number
    /** jj couldn't say how many: the count is of the checked ones alone. */
    pulledInFailed?: boolean
    selectedFiles: SvelteSet<string>
    ontogglefile: (path: string) => void
    /** Hunk-level review state. When non-null the diff IS the selection UI:
     *  hunk headers get checkboxes, rejected hunks dim, cursor shows amber
     *  ring. FileSelectionPanel stays unmounted (mutually exclusive with
     *  fileSelectionMode). Context-expand is gated off (expanded context
     *  merges adjacent hunks → invalidates selection keys). Split-view is
     *  forced to unified (the checkbox/cursor/dim DOM is only wired into
     *  the unified branch — wiring split-view too is possible but doubles
     *  the surface for a mode where unified is arguably clearer anyway). */
    hunkReview?: import('./DiffFileView.svelte').HunkReviewState | null
    /** Called after any WC-mutating op (saveFile/saveMerge/discardFile).
     *  Explicit refresh for immediacy — the log's op-sync also sees the op-id
     *  change but its auto-refresh defers until the mutation gate clears; this
     *  prop refreshes in the save flow itself (the op-sync's attempted-op-id
     *  dedup prevents a second, deferred refresh). */
    onfilesaved?: () => Promise<void> | void
    /** App's withMutation wrapper — serializes jj mutations across the app.
     *  Returns undefined if blocked (another mutation in flight). */
    onjjmutation?: <T>(fn: () => Promise<T>) => Promise<T | undefined>
    /** A file action refused because the (divergent) target was rewritten
     *  outside since it was shown (409 revision_changed): App reports it and
     *  reloads the log. Unset, the panel's error banner shows it. */
    onrevisionchanged?: (e: unknown) => void
    /** Where a file action reports once this panel is destroyed while it was
     *  out (a tab switch, a view change): its banner went with the panel. App's
     *  setMessage, which hands on to the shell when App is gone too. Read once,
     *  at mount. Unset: such an outcome isn't shown. */
    onleftbehind?: (m: Message) => void
    /** file-actions' movesOn. */
    movesOn?: boolean
    /** Singleton context-menu dispatcher — items built here (component owns
     *  domain data), rendered by App's single <ContextMenu>. */
    oncontextmenu?: ContextMenuHandler
    /** Open a repo-relative path in the user's $EDITOR. undefined = disabled
     *  (SSH mode, no local fs). Used by file-header + diff-line menus. */
    onopenfile?: (path: string, line?: number) => void
    /** Open the file-history overlay for a path. */
    onfilehistory?: (path: string) => void
    /** Open a markdown file in document mode (ProseMirror view + range comments). */
    onopendoc?: (path: string) => void
    /** An App modal/overlay is open above the panel — its dropdowns leave
     *  Escape to that layer (see ReviewJumpList). */
    covered?: boolean
  }

  let {
    diffContent, changedFiles, diffTarget, selectionFiles, pulledInCount = 0, pulledInFailed = false,
    diffLoading, diffPending = false, diffContentKey, splitView = $bindable(false), vis, header,
    fileSelectionMode, selectedFiles, ontogglefile, hunkReview = null,
    onfilesaved, onjjmutation, onrevisionchanged, onleftbehind, movesOn = false, oncontextmenu, onopenfile, onfilehistory, onopendoc,
    covered = false,
  }: Props = $props()

  // Stable string key for derivedCache + lastActiveRevId tracking.
  // commit_id for single-rev; revset string for multi-check.
  let activeRevisionId = $derived(diffTarget && diffTargetKey(diffTarget))

  // Has the diff content caught up to the current target? False during the
  // navigate→fetch-resolve gap. Gates the highlight/word-diff derivation
  // effect — running with stale parsedDiff under new cacheKey writes a
  // poisoned memo that the next fire would then short-circuit on.
  let contentMatchesTarget = $derived(diffContentKey === activeRevisionId)

  // --- Local state ---
  let panelContentEl: HTMLElement | undefined = $state(undefined)
  const symbolHover = createSymbolHover()
  // Toolbar-hint label for the symbol-peek modifier — handleSymbolMove
  // (DiffFileView) accepts metaKey OR ctrlKey, so label per platform.
  const symbolModKey = typeof navigator !== 'undefined' && navigator.platform.includes('Mac') ? '⌘' : 'Ctrl'
  let fileTabsEl: HTMLElement | undefined = $state(undefined)
  let fileTabsOverflow = $state(false)
  function measureTabsOverflow() {
    const el = untrack(() => fileTabsEl)
    fileTabsOverflow = !!el && el.scrollHeight - el.clientHeight > 2
  }
  $effect(() => {
    const el = fileTabsEl
    if (!el) { fileTabsOverflow = false; return }
    const ro = new ResizeObserver(measureTabsOverflow)
    ro.observe(el)
    return () => ro.disconnect()
  })
  $effect(() => {
    void listedFiles.length
    measureTabsOverflow()
  })
  let activeFilePath: string | null = $state(null)
  // Collapse + mount state (specs/pierre-diffs.md Phase 2). Collapse is a
  // DERIVED decision — per-file precedence: userExpanded > userCollapsed >
  // auto-collapse predicate (isFileCollapsed below) — so a freshly-arrived
  // diff renders big files collapsed from the FIRST template pass. There is
  // no post-render auto-collapse effect anymore: the old one transiently
  // built and discarded every body, paying full DOM construction on every
  // navigation. These two sets hold explicit user intent only.
  let userCollapsed = new SvelteSet<string>()
  let userExpanded = new SvelteSet<string>()
  // Session-only expansion pins (NOT persisted to collapseStateCache): the
  // sameChange branch pins what the user is currently reading so a snapshot
  // that grows a file past a collapse threshold doesn't snap it shut — but
  // that must not become durable "intent" that disables auto-collapse on
  // every future visit. Cleared on identity change.
  let pinnedExpanded = new SvelteSet<string>()
  // Files whose BODY may render. Files outside eagerMountPaths render an
  // estimated-height placeholder until the IntersectionObserver (or a
  // programmatic revealFile) mounts them. Cleared on identity change;
  // intentionally KEPT on sameChange refresh (snapshot/amend) so the user's
  // place in the diff survives.
  let mountedFiles = new SvelteSet<string>()

  // Full-context cache (lazy-fetched per file) + per-gap reveal sets.
  // expandedDiffs stores the --context 10000 fetch result; revealedGaps
  // tracks which gaps (gap i = before hunk i; gap N = after last) are shown.
  // expandGaps() merges adjacent hunks with revealed gaps between them.
  let expandedDiffs: Map<string, DiffFile> = $state(new Map())
  let revealedGaps: Map<string, Set<number>> = $state(new Map())
  // Bumped by resetExpandState() so an in-flight refreshExpandedDiffs() or
  // expandGap() resolving after a reset doesn't write stale full-context
  // diffs back into a freshly-cleared map. Plays the same role as previewGen
  // for previewContents but is NOT a true sibling: previewGen is bumped
  // unconditionally in the nav reset effect (covering sameChange→sameChange
  // double-snapshots), expandGen only inside resetExpandState(). That gap is
  // closed by the `activeRevisionId !== commitId` clause in
  // refreshExpandedDiffs — do not delete it as redundant; it covers a
  // commitId churn that doesn't bump expandGen.
  let expandGen = 0
  function resetExpandState() {
    expandGen++
    expandedDiffs = new Map()
    revealedGaps = new Map()
  }

  // Sibling of refreshPreviews (see feedback_sibling_asymmetry — the explicit
  // refreshPreviews call in the sameChange branch was proof expandedDiffs
  // needed the same treatment). On snapshot/amend/describe (same change_id,
  // new commit_id), the cached `--context 10000` full was fetched at the OLD
  // commit_id; expandGaps(NEW_parsedDiff_file, OLD_full, gaps) splices
  // pre-edit content into post-edit hunks. Re-fetch each open path at the new
  // commit_id. On per-path failure or path-no-longer-in-diff, drop both the
  // full and its revealed gaps so DiffFileView falls back to collapsed gap
  // buttons rather than rendering a torn merge.
  async function refreshExpandedDiffs(commitId: string, paths: string[]) {
    const gen = expandGen
    await Promise.all(paths.map(async (path) => {
      try {
        const result = await api.diff(commitId, path, 10000)
        // Hard-reset (nav away) bumps expandGen; sameChange-again bumps
        // commitId. Either bounces this write.
        if (gen !== expandGen || activeRevisionId !== commitId) return
        const parsed = parseDiffContent(result.diff)
        if (parsed.length > 0) {
          expandedDiffs = new Map(expandedDiffs).set(path, parsed[0])
        } else {
          dropExpandPath(path)
        }
      } catch {
        if (gen !== expandGen || activeRevisionId !== commitId) return
        dropExpandPath(path)
      }
    }))
  }
  function dropExpandPath(path: string) {
    if (expandedDiffs.has(path)) {
      const m = new Map(expandedDiffs); m.delete(path); expandedDiffs = m
    }
    if (revealedGaps.has(path)) {
      const m = new Map(revealedGaps); m.delete(path); revealedGaps = m
    }
  }

  // Expansion merges adjacent hunks into one — but hunkReview's cursor/
  // selection is keyed by RAW diff hunk indices. onexpand is gated off
  // during review; this clears any pre-existing expansion at mode entry.
  // previewContents: {#if previewing} branch comes BEFORE the hunk-review
  // checkbox UI — a pre-open .md preview would hide the checkboxes entirely.
  // Derived boolean: hunkReview is an object that changes identity on every
  // j/k keystroke (cursor updates). Depending on it directly would re-fire
  // this effect ~every-frame during review; the boolean only flips on entry.
  let reviewActive = $derived(!!hunkReview)
  $effect(() => {
    if (!reviewActive) return
    if (untrack(() => expandedDiffs.size + revealedGaps.size) > 0) resetExpandState()
    // Unconditional gen bump + clear (the factory untracks its own size read —
    // in-flight fetch may be the ONLY pending preview).
    fileActions.clearPreviews()
  })

  // --- Per-file mutation cluster (file-actions.svelte.ts) ---
  // Inline edit / markdown preview / 3-pane merge / quick-resolve state and
  // the async actions that drive them, extracted into createFileActions()
  // (the merge-controller precedent). The factory owns
  // editingFiles/editBusy/editFileContents/previewContents/mergeSides/
  // mergingPath/editError plus the previewGen barrier; DiffPanel's template
  // and $deriveds read its reactive getters, and the reset/hunk-review
  // effects below call its lifecycle hooks (bumpPreviewGen/clearPreviews/
  // refreshPreviews/reset). Deps are getter-closures so the factory's
  // post-await guards always read the LIVE props.
  const unsaved = useUnsaved()
  let gone = false
  onDestroy(() => { gone = true })
  const leftBehind = untrack(() => onleftbehind)
  const fileActions = createFileActions({
    isGone: () => gone,
    leftBehind: m => leftBehind?.(m),
    confirmDiscard: arriving => unsaved?.confirmDiscard('selection', arriving) ?? true,
    opening: unsaved?.opening,
    movesOn: () => movesOn,
    getDiffTarget: () => diffTarget,
    getMutationLock: () => onjjmutation,
    getOnFileSaved: () => onfilesaved,
    revealFile: (path) => revealFile(path),
    setScrollTop: (v) => { if (panelContentEl) panelContentEl.scrollTop = v },
    getOnRevisionChanged: () => onrevisionchanged,
  })

  // The files move up or down when the error message above them comes or goes, and most
  // presses clear it. The second click of a double click (on its ×, or on a file's Discard)
  // was then a press of what had moved under the pointer: Discard, which doesn't ask, or
  // Cancel. So a click in the files, right after another one and where that was, goes
  // nowhere if they moved in between, and so does the next; a pause ends it. Another click
  // on the same button is meant.
  const STRAY_CLICK_MS = 1000
  const STRAY_CLICK_PX = 24 // about a button
  let shownError = $derived(fileActions.mergeSides ? '' : fileActions.editError)
  let lastClick: { at: number; x: number; y: number; button: Element | null } | undefined
  let movedSince = false
  $effect(() => { shownError; movedSince = true })
  function guardStrayClick(e: MouseEvent) {
    if (e.detail === 0) return // the keyboard's
    const target = e.target as Element
    const button = target.closest('button')
    if (movedSince && lastClick && button !== lastClick.button
      && e.timeStamp - lastClick.at < STRAY_CLICK_MS
      && Math.hypot(e.clientX - lastClick.x, e.clientY - lastClick.y) < STRAY_CLICK_PX
      && panelContentEl?.contains(target)) {
      lastClick.at = e.timeStamp
      e.preventDefault()
      e.stopPropagation()
      return
    }
    lastClick = { at: e.timeStamp, x: e.clientX, y: e.clientY, button }
    movedSince = false
  }

  // Both open the working copy's file by a name from the diff, so each checks it.
  let openInEditor = $derived.by(() => {
    const open = onopenfile
    return open && ((path: string, line?: number) => void fileActions.openOwnFile(path, 'Open in editor', () => open(path, line)))
  })
  let openDoc = $derived.by(() => {
    const open = onopendoc
    return open && ((path: string) => void fileActions.openOwnFile(path, 'Doc', () => open(path)))
  })

  // --- Inline compare picker ---
  // Right-click file header → "Compare to…" → rail + diff mounted below that
  // file. Single path at a time; navigating revisions clears it (reset block).
  let comparePickerPath: string | null = $state(null)
  function toggleCompare(p: string) {
    comparePickerPath = comparePickerPath === p ? null : p
  }
  // Set while a picker is mounted, nulled when it unmounts (Svelte's bind:this).
  let comparePicker: FileComparePicker | undefined = $state()
  /** App's Escape fallback (closeDiffLayer): the picker closes itself on
   *  Escape only while it holds focus, so after a click elsewhere in the diff
   *  nothing else would. False unless a picker is mounted: the path outlives
   *  the markup whenever another branch replaces the diff (⧉ Merge, the
   *  loading spinner, a refresh that drops the file), and must not take that
   *  Escape. */
  export function closeComparePicker(): boolean {
    if (!comparePicker) return false
    comparePickerPath = null
    return true
  }

  // Which revision's content the Preview button renders — gates whether
  // onpreview is offered. Multi-select previews the NEWEST checked commit
  // (commitIds is log-order = newest-first via revisions.filter in App).
  // file-actions.svelte.ts computes the same projection internally at fetch
  // time (from the live target); this $derived exists for template gating.
  let previewCommitId = $derived(
    diffTarget?.kind === 'single' ? diffTarget.commitId
    : diffTarget?.kind === 'multi' ? diffTarget.commitIds[0]
    : undefined
  )

  // "Before" side of the binary-image diff — see imageBaseRevision (api.ts).
  let imageBase = $derived(imageBaseRevision(diffTarget))

  // --- Diff line context menu ---
  function openDiffLineContextMenu(e: MouseEvent, info: DiffLineInfo): void {
    if (!oncontextmenu) return
    const nums = info.lines.map(l => l.lineNum).filter((n): n is number => n !== null)
    const start = nums.length > 0 ? Math.min(...nums) : null
    const end = nums.length > 0 ? Math.max(...nums) : null
    // In multi-check mode the line could be from ANY commit in the revset —
    // omit the @ changeId suffix rather than attribute it to the wrong one.
    const changeId = diffTarget?.kind === 'single' ? diffTarget.changeId : ''
    // Side comes through DiffLineInfo: split-LEFT rows carry old-side line
    // numbers, everything else new-side. Open-in-editor jumps in the CURRENT
    // (post-change) tree — old-side line numbers are off by the cumulative
    // add/remove delta, so drop the jump line entirely. Annotate stores the
    // side so the comment renders/jumps on the correct column. Copy-reference
    // keeps the raw numbers (the user selected from that column; appending
    // `(old)` keeps the ref unambiguous downstream).
    const allOldSide = info.lines.length > 0 && info.lines.every(l => l.side === 'old')

    // Build reference: path:line(-end) @ changeId
    let ref = info.filePath
    if (start !== null) {
      ref += end !== null && end !== start ? `:${start}-${end}` : `:${start}`
      if (allOldSide) ref += ' (old)'
    }
    if (changeId) ref += ` @ ${changeId}`

    // A CRLF file's lines end in "\r" (jj passes it through), which the browser
    // makes "\n" in rendered HTML: either would double the copy's newlines.
    // Only the copy drops it — Annotate stores the line as it is, which is
    // what reanchor compares against a later diff.
    const content = info.lines.map(l => l.content.replace(/[\r\n]+$/, '')).join('\n')
    const fullRef = `${ref}\n${content}`

    const items: ContextMenuItem[] = [
      { label: 'Copy file path', action: () => navigator.clipboard.writeText(info.filePath) },
      openInEditor
        ? { label: 'Open in editor', action: () => openInEditor(info.filePath, allOldSide ? undefined : (start ?? undefined)) }
        : { label: 'Open in editor (not configured)', disabled: true },
      ...(onfilehistory ? [{ label: 'View history', action: () => onfilehistory(info.filePath) }] : []),
      { separator: true },
      { label: 'Copy reference', action: () => navigator.clipboard.writeText(fullRef) },
    ]
    // Symbol peek — same token-extraction as the ⌘-hover path (symbolTarget on
    // the [data-sym] span). composedPath() is only populated during dispatch,
    // so the element is captured here, not inside the item action. The length
    // guard mirrors enter()'s own minimum so we never offer a no-op item.
    const symEl = symbolTarget(e)
    const symName = symEl?.textContent ?? ''
    if (symEl && symName.length >= 2) {
      const symLang = detectLanguage(info.filePath)
      items.push(
        { separator: true },
        { label: 'Peek definition', action: () => symbolHover.enter(symEl, symLang) },
        {
          label: 'Open definition in editor',
          action: async () => {
            try {
              const hits = await api.symbol(symName, symLang)
              // Gone (a tab switch): the path is this repo's, and api.* the new tab's.
              if (gone) return
              if (hits.length > 0) { await api.openFile(hits[0].file, hits[0].line); return }
            } catch { /* fall through — the peek card has its own error surface */ }
            if (!gone) symbolHover.enter(symEl, symLang)
          },
        },
      )
    }
    // Annotate only makes sense in single-rev mode (needs a stable changeId)
    // and when selection is a single line (annotations are per-line).
    if (diffTarget?.kind === 'single' && start !== null && start === end) {
      items.push({ separator: true })
      items.push({
        label: '💬 Annotate',
        action: () => openAnnotationBubble(info.filePath, start, info.lines[0].content, e.clientX, e.clientY, undefined, info.lines[0].side ?? 'new'),
      })
    }

    oncontextmenu(items, e.clientX, e.clientY)
  }

  // ── `[`/`]` hunk navigation ───────────────────────────────────────────────
  // Flat list across files (in parsedDiff render order) + cursor index. The
  // cursor resets in the per-identity reset effect below. Clamp, no wrap —
  // matches stepFile. (Sits above the annotation section because scrollToHunk
  // is shared: annotation jumps land on the hunk containing the comment.)

  /** Expand + scroll. `hunkIdx` is an index into the DIFF's hunks. Queries the FIRST
   *  `[data-hunk]` match (the header). Once context is revealed the rendered hunks are
   *  merged and renumbered, so there the target is the row of the hunk's first line —
   *  in either layout. */
  function scrollToHunk(path: string, hunkIdx: number) {
    vis.bumpScrollGen()
    revealFile(path)
    requestAnimationFrame(() => {
      const fileEl = document.querySelector(`[data-file-path="${CSS.escape(path)}"]`)
      // Instant — [/]/{/}  are spammed like j/k; browser-native 'smooth' is
      // fixed ~500ms regardless of distance, which queues badly under repeat.
      if (expandedByPath.has(path)) {
        const hunk = parsedDiff.find(f => f.filePath === path)?.hunks[hunkIdx]
        const line = hunk ? firstChangedLine(hunk) : 0
        // line - 1: a removal at the end of the file has no line after it.
        const row = fileEl && (rowForNewLine(fileEl, line) ?? rowForNewLine(fileEl, line - 1))
        // Centred: the sticky file header would cover a row at the top.
        if (row) row.scrollIntoView({ block: 'center' })
        else fileEl?.scrollIntoView({ block: 'start' })
      } else {
        (fileEl?.querySelector(`[data-hunk="${hunkIdx}"]`) ?? fileEl)?.scrollIntoView({ block: 'start' })
      }
      activeFilePath = path
    })
  }

  /** The rendered row of a new-side line: unified and split rows both end their gutter
   *  with the new-side number (split's old cells are skipped). */
  function rowForNewLine(fileEl: Element, line: number): Element | undefined {
    const want = String(line)
    for (const row of fileEl.querySelectorAll('.diff-line:not(.split-left)')) {
      const nums = row.querySelectorAll(':scope > .line-num')
      if (nums[nums.length - 1]?.textContent === want) return row
    }
  }

  let parsedDiff = $derived(parseDiffSettled(diffContent, changedFiles))

  let flatHunks = $derived(
    parsedDiff.flatMap(f => f.hunks.map((_, hi) => ({ path: f.filePath, hunkIdx: hi })))
  )
  let hunkNavIdx = $state(-1)

  export function stepHunk(dir: 1 | -1) {
    if (flatHunks.length === 0) return
    if (hunkNavIdx < 0) {
      // Seed from current scroll position so first `]` lands near the visible
      // file, not at the top. activeFilePath is observer-tracked.
      const seed = activeFilePath ? flatHunks.findIndex(h => h.path === activeFilePath) : -1
      hunkNavIdx = seed >= 0 ? seed : (dir > 0 ? -1 : flatHunks.length)
    }
    hunkNavIdx = Math.max(0, Math.min(flatHunks.length - 1, hunkNavIdx + dir))
    const t = flatHunks[hunkNavIdx]
    scrollToHunk(t.path, t.hunkIdx)
  }

  // ═══════════════════════════════════════════════════════════════════════════
  // ── ANNOTATION / REVIEW SURFACE ─────────────────────────────────────────────
  // Store wiring, bubble/composer state, severity strip, `{`/`}` navigation,
  // export helpers, doc-comment badges. Everything between this banner and the
  // "end annotation surface" marker below belongs to this concern.
  //
  // Extraction into a diff-annotations.svelte.ts factory was evaluated
  // (alongside the file-actions extraction) and DECLINED: the surface is
  // coupled to rendering at too many points to cut cleanly —
  //   - scrollToReview/jumpToFirstOfSeverity drive scrollToHunk/scrollToFile
  //     (DOM queries + collapse/mount state) and write vis.overrides;
  //   - toggleReviewed writes the collapse intent sets (userExpanded/Collapsed);
  //   - navAnnotations/reviewedCount/annCountByPath intersect with parsedDiff
  //     (file render order is a rendering concept);
  //   - stepAnnotation/cycleVisibility/export*/clearAnnotations/hasAnnotations
  //     are component exports App binds via bind:this;
  //   - the composer renders through DiffFileView props + the snippet below.
  // A factory would need ~10 callback deps (more plumbing than the ~120 lines
  // of orchestration it would remove), while the state it would own (annBubble,
  // two nav cursors) is trivial. The data/race logic already lives in
  // annotations.svelte.ts (the store) + review-mutations.svelte.ts (the
  // concurrency policy) — this section is intentionally just glue.
  // ═══════════════════════════════════════════════════════════════════════════

  // Store is instance-scoped — annotations are per-changeId, loaded when
  // diffTarget changes. Multi-check mode (revset) doesn't support annotations
  // (which commit would they belong to?).
  const annotations = createAnnotationStore()
  const MODE_GLYPH: Record<CommentMode, string> = { auto: '◐', hide: '○', show: '●' }

  interface AnnotationBubbleState {
    open: boolean
    x: number
    y: number
    editing: Annotation | null
    // changeId/createdAtCommitId are captured at open time — diffTarget is a
    // fresh $derived object on every nav, so reading it at SAVE time would
    // attach the annotation to whatever revision is now displayed.
    lineContext: { filePath: string; lineNum: number; side: DiffSide; lineContent: string; changeId: string; createdAtCommitId: string } | null
    draft?: { comment: string; severity: AnnotationSeverity }
  }
  const CLOSED_BUBBLE: AnnotationBubbleState = { open: false, x: 0, y: 0, editing: null, lineContext: null }
  let annBubble = $state<AnnotationBubbleState>({ ...CLOSED_BUBBLE })
  function fileShowsSplit(path: string): boolean {
    return showsSplit({
      splitView: hunkReview ? false : splitView,
      editing: fileActions.editingFiles.has(path),
      conflict: fileStatsMap.get(path)?.conflict ?? false,
    })
  }
  /** Whether the file's view has a row for this line to put a composer under. A
   *  collapsed file still counts: its composer is hidden with it, not moved. */
  function canHostInline(path: string, line: number, side: DiffSide): boolean {
    if (fileShowsSplit(path)) return false
    const shown = renderFiles.find(f => f.filePath === path)
    if (!shown) return false
    if (line === FILE_LEVEL) return true
    if (fileActions.previewContents.has(path)) return false
    const file = expandedByPath.get(path)?.file ?? shown
    return hunkIndexForLine(file.hunks, line, side) >= 0
  }
  // Inline composer (full-width row below the line) wherever the view can show it;
  // popup fallback (split, rendered preview, line no longer in the diff).
  const composerInline = $derived.by(() => {
    const lc = annBubble.open ? annBubble.lineContext : null
    return !!lc && diffTarget?.kind === 'single' && canHostInline(lc.filePath, lc.lineNum, lc.side)
  })

  // Load + re-anchor whenever the displayed revision changes (single-rev only).
  // Agent iteration = same change_id, new commit_id. After loadLog() runs
  // (via SSE → onStale), diffTarget.commitId updates → this effect fires →
  // annotations.load() diffRange-adjusts line numbers. The commitId guard
  // prevents redundant loads during the cache-hit j/k path where diffTarget
  // is a fresh object but the strings inside are unchanged.
  let lastAnnCommitId: string | undefined
  $effect(() => {
    if (diffTarget?.kind !== 'single') return
    const { changeId, commitId } = diffTarget
    if (annotations.loadedChangeId === changeId && lastAnnCommitId === commitId) return
    lastAnnCommitId = commitId
    annotations.load(changeId, commitId).catch(() => {
      // Annotation load failure shouldn't block diff viewing — degrade silently.
    })
  })

  // An open review comment is an edit buffer (CLAUDE.md "Unsaved work"),
  // registered for each opening: moving to another revision resets annBubble,
  // so selectRevision asks first, and closing it releases a log refresh that
  // was held for it. Typed text that differs from what it opened with counts.
  let annUnsaved: UnsavedHandle | null = null
  $effect(() => {
    if (!annBubble.open || !unsaved) return
    const opened = annBubble.editing?.comment ?? ''
    const h = unsaved.register({
      label: () => 'the review comment',
      lostOn: 'selection',
      dirty: () => annBubble.open && (annBubble.draft?.comment ?? opened).trim() !== opened.trim(),
    })
    annUnsaved = h
    return () => { h.dispose(); if (annUnsaved === h) annUnsaved = null }
  })
  const confirmCloseAnnotation = () => annUnsaved?.confirmDiscard() ?? true

  /** ⧉ Merge takes over .panel-content, unmounting the inline composer with the
   *  file editors — but annBubble outlived it, so cancelling Merge brought back a
   *  draft the user had just agreed to discard (startMerge asks 'selection',
   *  which covers the comment). The comment closes with the editors Merge
   *  clears. startMerge asks in the same tick as the takeover, so the comment
   *  closed here is the one the user was asked about. Only when Merge opened:
   *  declined, failed and the raw-editor fallback leave the diff, and the
   *  composer, in place. */
  async function startMerge(path: string) {
    await fileActions.startMerge(path)
    if (fileActions.mergingPath === path) annBubble = { ...CLOSED_BUBBLE }
  }

  // The mounted composer, inline or popup (one at a time); nulled on unmount.
  let commentBubble: AnnotationBubble | undefined = $state()
  /** App's Escape fallback (closeDiffLayer for the inline composer,
   *  closeUnfocusedModal for the popup): the composer closes itself on Escape
   *  only while it holds focus, and a click elsewhere (a graph row, the diff
   *  text) moves focus out. Asks first when text was typed. False unless a
   *  composer is open AND mounted — the open flag outlives the markup while
   *  another branch replaces the diff. */
  export function closeCommentComposer(): boolean {
    if (!annBubble.open || !commentBubble) return false
    commentBubble.requestClose()
    return true
  }
  /** The composer is the popup, not an inline row: a dialog with a backdrop over
   *  the whole app, so App counts it in anyModalOpen and no key reaches what is
   *  behind it. Reactive (reads annBubble and composerInline). */
  export function commentPopupOpen(): boolean {
    return annBubble.open && !composerInline
  }

  function openAnnotationBubble(filePath: string, lineNum: number, lineContent: string, x: number, y: number, editingId?: string, side: DiffSide = 'new') {
    if (diffTarget?.kind !== 'single') return
    // Opening another composer replaces this one's text.
    if (!confirmCloseAnnotation()) return
    // forLine/forFile now return PlacedReview[]; resolve to the underlying
    // Annotation by id so saveAnnotation/resolveAnnotation can spread it.
    // File-level default skips the reviewed-marker so "Add file comment"
    // opens a real note, not the checkbox state.
    const defaultId = editingId ?? (lineNum === FILE_LEVEL
      ? annotations.forFile(filePath).find(r => !isReviewedReview(r))?.id
      : annotations.forLine(filePath, lineNum, side)[0]?.id)
    const editTarget = defaultId ? annotations.byId(defaultId) : undefined
    annBubble = {
      open: true, x, y,
      editing: editTarget ?? null,
      lineContext: {
        filePath, lineNum, side, lineContent,
        changeId: diffTarget.changeId,
        createdAtCommitId: diffTarget.commitId,
      },
    }
  }

  function handleAnnotationClick(filePath: string, lineNum: number, lineContent: string, e: MouseEvent, editingId?: string, side?: DiffSide) {
    openAnnotationBubble(filePath, lineNum, lineContent, e.clientX, e.clientY, editingId, side)
  }

  async function saveAnnotation(comment: string, severity: AnnotationSeverity) {
    if (!annBubble.lineContext) return
    if (annBubble.editing) {
      await annotations.update({ ...annBubble.editing, comment, severity })
    } else {
      await annotations.add({ ...annBubble.lineContext, comment, severity })
    }
  }

  async function resolveAnnotation() {
    if (!annBubble.editing) return
    await annotations.update({ ...annBubble.editing, status: 'resolved' })
  }

  async function toggleReviewed(filePath: string, next: boolean) {
    if (diffTarget?.kind !== 'single') return
    const cid = diffTarget.changeId
    try {
      const changed = await annotations.setReviewed(filePath, next, {
        changeId: cid,
        createdAtCommitId: diffTarget.commitId,
      })
      // Collapse only on confirmed check, and only if still on the same
      // revision (nav during the await would have reset the collapse intent sets).
      // Uncheck does NOT auto-expand — surprise-expanding a 5k-line file
      // is worse than one extra click.
      if (changed && next && diffTarget?.kind === 'single' && diffTarget.changeId === cid) {
        userExpanded.delete(filePath)
        userCollapsed.add(filePath)
      }
    } catch (e) {
      // Rollback in setReviewed already restored the checkbox; the visible
      // "didn't stick" is the user feedback. (DiffPanel has no MessageBar
      // surface — annotations.load() above silently degrades the same way.)
      console.warn('setReviewed failed', e)
    }
  }

  // Per-severity counts for the toolbar strip + orphan row. Reviewed markers
  // (checkbox state) are progress, not feedback — excluded.
  let orphanedReviews = $derived(annotations.placed.filter(r => r.orphaned && !isReviewedReview(r)))
  let orphansExpanded = $state(false)
  let severityCounts = $derived.by(() => {
    const m = new Map<Severity, number>()
    for (const r of annotations.placed) {
      if (r.resolution || r.orphaned || isReviewedReview(r) || !r.severity) continue
      m.set(r.severity, (m.get(r.severity) ?? 0) + 1)
    }
    return m
  })

  function scrollToReview(r: PlacedReview) {
    if (r.anchor.kind !== 'diff') return
    vis.overrides.set(r.id, true)
    const file = renderFiles.find(f => f.filePath === r.anchor.filePath)
    const hi = file ? hunkIndexForLine(file.hunks, r.line ?? 0, r.anchor.side) : -1
    if (hi >= 0) scrollToHunk(r.anchor.filePath, hi)
    else scrollToFile(r.anchor.filePath)
  }

  function jumpToFirstOfSeverity(sev: Severity) {
    const i = navAnnotations.findIndex(x => x.severity === sev)
    if (i >= 0) jumpToAnnotation(i)
  }

  // Export helpers for command palette (bound via bind:this in App)
  export function exportAnnotationsMarkdown(): string {
    if (diffTarget?.kind !== 'single') return ''
    return exportMarkdown(annotations.effective, diffTarget.changeId)
  }
  export function exportAnnotationsJSON(): string {
    if (diffTarget?.kind !== 'single') return ''
    return exportJSON(annotations.effective, diffTarget.changeId, diffTarget.commitId)
  }
  export function clearAnnotations() { return annotations.clear() }
  export function hasAnnotations(): boolean {
    return annotations.list.some(a => a.status !== 'resolved' && !isReviewedMarker(a))
  }

  // ── `{`/`}` annotation navigation ─────────────────────────────────────────
  // Same shape as `[`/`]` hunk nav above (flat list + clamped cursor, reset in
  // the per-identity effect below); jumps route through scrollToReview →
  // scrollToHunk.

  // Line-level reviews only, in file-render order then line. Intersects with
  // parsedDiff (annotations persist per changeId across rewrites — files that
  // left the diff would otherwise sort to end and dead-step `}`).
  let navAnnotations = $derived.by(() => {
    const fileOrder = new Map(renderFiles.map((f, i) => [f.filePath, i]))
    return annotations.placed
      .filter(r => r.anchor.kind === 'diff' && !r.resolution && !r.orphaned
        && r.anchor.line !== FILE_LEVEL && !isReviewedReview(r)
        && fileOrder.has(r.anchor.filePath))
      .slice()
      .sort((a, b) =>
        fileOrder.get((a.anchor as { filePath: string }).filePath)! -
        fileOrder.get((b.anchor as { filePath: string }).filePath)! ||
        (a.line ?? 0) - (b.line ?? 0))
  })
  let annNavIdx = $state(-1)
  // Last-stepped annotation's id — re-anchor key for stepAnnotation. Plain
  // `let`, not $state: it's never read from a template/$derived (only written
  // and read inside stepAnnotation between presses).
  let annNavId: string | null = null
  // issue #25: jump-list dropdown over navAnnotations (SearchResults pattern).
  let annListOpen = $state(false)

  function jumpToAnnotation(idx: number) {
    if (idx < 0 || idx >= navAnnotations.length) return
    annNavIdx = idx
    annNavId = navAnnotations[idx].id
    scrollToReview(navAnnotations[idx])
  }

  /** Returns false when there's nothing to step to — caller (App) shows the
   *  "No annotations" hint. Expands the target (overrides) before scroll so
   *  a bubbled review opens. */
  export function stepAnnotation(dir: 1 | -1): boolean {
    if (navAnnotations.length === 0) return false
    // Re-anchor by id BEFORE stepping. navAnnotations is a live $derived —
    // resolving/deleting (or adding) an annotation between presses shifts
    // every positional index. Without re-anchoring, resolve A at idx 0 →
    // [B,C] → idx 0 now aliases B → `}` lands on C, B silently skipped.
    // (hunkNavIdx needs none of this: it indexes the diff's own hunks, which
    // context expansion doesn't renumber.)
    if (annNavId !== null && annNavIdx >= 0) {
      const found = navAnnotations.findIndex(r => r.id === annNavId)
      if (found >= 0) {
        annNavIdx = found
      } else if (dir > 0) {
        // Anchored entry was removed (just resolved). In the sorted list, the
        // entry now at min(annNavIdx, length-1) is the first one PAST the
        // removed slot — `}` should land ON it, not step over it. Back off
        // one so `+dir` resolves there. `{` already lands at-or-before that
        // slot via the existing clamp (exactly one before when not at the
        // start; at slot 0 when the removed entry was first), so no
        // adjustment.
        annNavIdx -= 1
      }
    }
    if (annNavIdx < 0) annNavIdx = dir > 0 ? -1 : navAnnotations.length
    annNavIdx = Math.max(0, Math.min(navAnnotations.length - 1, annNavIdx + dir))
    annNavId = navAnnotations[annNavIdx].id
    scrollToReview(navAnnotations[annNavIdx])
    return true
  }

  /** ⇧C — viewport-anchored cycle so the line under the user's eye stays put. */
  export function cycleVisibility() {
    if (panelContentEl) holdViewport(panelContentEl, '.diff-file', () => vis.cycle(), () => vis.scrollGen)
    else vis.cycle()
  }

  let annCountByPath = $derived.by(() => {
    const m = new Map<string, number>()
    for (const r of navAnnotations) {
      if (r.anchor.kind !== 'diff') continue
      m.set(r.anchor.filePath, (m.get(r.anchor.filePath) ?? 0) + 1)
    }
    return m
  })

  // Doc-comment counts per .md file → badge on the Doc button so agent-posted
  // comments are discoverable from diff view (dogfood: "impossible to tell
  // from the UI" when an agent batch-posts and the user is in diff view).
  // Per-file fetch; typical diffs have 0-2 .md files. Swallowed errors — badge
  // is best-effort. Uncached so re-selecting picks up agent posts.
  let docCommentCounts = new SvelteMap<string, number>()
  let docCountGen = 0
  $effect(() => {
    const mdPaths = parsedDiff.filter(f => f.filePath.endsWith('.md')).map(f => f.filePath)
    const gen = ++docCountGen
    docCommentCounts.clear()
    for (const p of mdPaths) {
      api.docComments.list(p).then(cs => {
        if (gen !== docCountGen) return
        const open = cs.filter(c => !c.resolution && !c.parentId).length
        if (open > 0) docCommentCounts.set(p, open)
      }).catch(() => {})
    }
  })
  // ── end annotation / review surface ─────────────────────────────────────────
  // (The composer snippet + popup AnnotationBubble at the bottom of the
  // template, and the annotations-bar / orphan-row markup, complete this
  // surface — template pieces can't move into the script section.)

  // Capability gate for per-file mutations (Edit, Discard). Derived to
  // `undefined` when the button shouldn't render — DiffFileView's
  // `{#if ondiscard}` then hides it. Gates: single-rev only (multi-check
  // diff = which commit would we restore into?), mutable only (jj rejects
  // restore on immutable; hide, don't invite the error), visible only (a
  // hidden row's commit id still names it, and `jj restore`/`jj edit`/
  // `jj resolve` on it would bring it back as one more copy of the change).
  let canMutateFiles = $derived(diffTarget?.kind === 'single' && !diffTarget.immutable && !diffTarget.hidden)

  function toggleSplitView() {
    splitView = !splitView
  }

  // The file list the panel shows. For several checked revisions, changedFiles
  // is each one's own changes path by path, counts summed (what squash acts
  // on, so the file-selection panel keeps it), but the diff shown is ONE diff
  // from their roots' parents to their heads: list ITS files, once it's here.
  let listedFiles = $derived(
    diffTarget?.kind !== 'multi' ? changedFiles
    : contentMatchesTarget ? fileChangesOf(parsedDiff, changedFiles)
    : [])

  // Aggregate diff stats across all files
  let totalStats = $derived.by(() => {
    let add = 0, del = 0
    for (const f of listedFiles) {
      add += f.additions
      del += f.deletions
    }
    return { add, del }
  })

  let conflictCount = $derived(changedFiles.filter(f => f.conflict).length)

  // Pre-built map for O(1) file stats lookup
  let fileStatsMap = $derived(new Map(listedFiles.map(f => [f.path, f])))

  // Rename destination → source (issue #44), from the parser's `rename from`
  // header: the diff shown can hold other renames than changedFiles' revisions
  // do one by one (FileChange.renamed_from). Display-only: file-tab tooltip.
  // Empty until the diff loads (diff and file-list load independently).
  let renameSources = $derived.by(() => {
    const m = new Map<string, string>()
    for (const f of parsedDiff) if (f.sourcePath && f.sourcePath !== f.filePath) m.set(f.filePath, f.sourcePath)
    return m
  })

  // Conflict-only files: in changedFiles with conflict=true but not in parsedDiff.
  // These don't appear in jj diff --tool :git output — we fetch their content via
  // jj file show and convert to DiffFile objects with all lines as 'add' type.
  let conflictOnlyFiles = $derived.by(() => {
    if (conflictCount === 0) return []
    const diffPaths = new Set(parsedDiff.map(f => f.filePath))
    return changedFiles.filter(f => f.conflict && !diffPaths.has(f.path))
  })

  // Pure: `jj file show` content → DiffFile with all-add lines.
  function conflictContentToDiffFile(path: string, content: string): DiffFile {
    // A final newline ends the last line; it doesn't start an empty one.
    const lines: DiffLine[] = content.replace(/\n$/, '').split('\n').map(line => ({
      type: 'add' as const,
      content: '+' + line,
    }))
    return {
      header: `Conflicted file: ${path}`,
      filePath: path,
      isBinary: false,
      hunks: [{ header: '@@ conflict @@', oldStart: 1, newStart: 1, newCount: lines.length, lines }],
    }
  }

  // Every conflicted file's content at a single target, by path. A conflict-only
  // file renders from it (as a DiffFile); a conflicted file in the diff takes its
  // marker width from it. jj sets that width over the whole file, and a diff
  // shows only hunks: in a descendant of a conflicted commit that adds a shorter
  // lookalike far from the unchanged markers, the longest run in view is the
  // lookalike's, and DiffFileView would draw it as a conflict. The paths come
  // from the file list alone (not parsedDiff), so the diff landing after the
  // list doesn't change them and refetch.
  //
  // Replaces a 44-line hand-rolled effect (conflictMapRevId tracker + untrack
  // self-loop guards + per-path .then + post-await commitId guard). createLoader's
  // generation counter subsumes all of it — including the M3/M7 effect-ordering
  // hazard (this effect fires before the reset effect → `already.has()` read
  // pre-reset map → same-path skip → permanent Loading). The gen counter doesn't
  // care what other effects do; stale resolves just bounce.
  //
  // allSettled (not all): one failed fetch shouldn't blank the whole panel (a
  // file in the diff whose read failed falls back to the width in view).
  // Trade-off vs the old per-path .then: loses progressive display (old showed
  // first file at 100ms while third was still loading; this shows nothing until
  // all settle). For the typical 0-1 conflict files it's invisible; for 3+ over
  // SSH it's a UX step back. Accepted for correctness — the old progressive
  // path is exactly what made the stale-content window observable.
  const conflictFetch = createLoader(
    async (revId: string, paths: string[]) => {
      const results = await Promise.allSettled(paths.map(p =>
        api.fileShow(revId, p).then(r => [p, {
          file: conflictContentToDiffFile(p, r.content),
          markerLen: fileMarkerLen(r.content.split('\n')),
        }] as const)
      ))
      return new Map(results.flatMap(r => r.status === 'fulfilled' ? [r.value] : []))
    },
    new Map<string, { file: DiffFile; markerLen: number }>(),
  )
  let conflictFiles = $derived(conflictOnlyFiles.flatMap(f => conflictFetch.value.get(f.path)?.file ?? []))
  const isConflictOnly = (path: string) => conflictFiles.some(f => f.filePath === path)
  // Everything that renders, in order. Same array as parsedDiff in the common case.
  // An open file editor keeps its file here when a refresh finds the file no longer
  // in the diff (removed or squashed away in a terminal), or the editor would go with
  // its row, text and all. It stays after the file it came after: moved in the DOM,
  // it would lose the focus.
  let rendered: DiffFile[] = []
  let renderFiles = $derived.by(() => {
    const files = conflictFiles.length > 0 ? [...parsedDiff, ...conflictFiles] : parsedDiff
    const gone = [...fileActions.editingFiles].filter(p => !files.some(f => f.filePath === p))
    if (gone.length === 0) return rendered = files
    const out = [...files]
    const at = (p: string, list: DiffFile[]) => list.findIndex(f => f.filePath === p)
    for (const p of gone.sort((a, b) => at(a, rendered) - at(b, rendered))) {
      let i = at(p, rendered) - 1
      while (i >= 0 && at(rendered[i].filePath, out) < 0) i--
      out.splice(i < 0 ? 0 : at(rendered[i].filePath, out) + 1, 0, { header: '', filePath: p, isBinary: false, hunks: [] })
    }
    return rendered = out
  })
  // Intersect with current diff so a file marked-reviewed-then-removed
  // doesn't push N > M (annotations persist per changeId across rewrites).
  let reviewedCount = $derived(renderFiles.filter(f => annotations.isReviewed(f.filePath)).length)

  // Dedup key (revision + paths) — prevents refetch when loadLog → diff.set
  // writes a fresh diffTarget object with the same commitId inside. NOT a
  // validity key (that's loader.generation). reset-before-load keeps the
  // stale→fresh window empty→fresh (old per-path behavior), so the template
  // doesn't briefly show rev A's conflict content under rev B's header.
  let conflictedPaths = $derived(changedFiles.filter(f => f.conflict).map(f => f.path))
  let conflictLoadedFor = ''
  $effect(() => {
    const paths = conflictedPaths
    // `jj file show` of several revisions is undefined — gate on single.
    if (paths.length === 0 || diffTarget?.kind !== 'single') {
      conflictFetch.reset()
      conflictLoadedFor = ''
      return
    }
    const revId = diffTarget.commitId
    const key = [revId, ...paths].join('\0')
    if (key === conflictLoadedFor) return
    conflictLoadedFor = key
    conflictFetch.reset()
    conflictFetch.load(revId, paths)
  })

  // File suffixes where word-level diffs add noise rather than value
  const SKIP_WORD_DIFF_SUFFIXES = [
    '.svg', '.xml', '.csv', '.tsv', '.json', '.yaml', '.yml', '.toml',
    '.lock', '.map', '.min.js', '.min.css', '.bundle.js',
  ]

  // ── Size thresholds ──────────────────────────────────────────────────────
  // Two independent groups — do NOT conflate them (specs/pierre-diffs.md §3):
  // COLLAPSE thresholds decide what renders expanded by default (a reading
  // preference + DOM-flood guard); COMPUTE caps decide what gets syntax
  // highlighting / word-diff (runs even for collapsed files). A normal
  // 600-line code file is over the 20k-char collapse limit but well within
  // the compute caps — it auto-collapses, yet expands fully highlighted.
  // Budget: ≤150ms main-thread block on navigation, ≤500ms on explicit
  // actions (expand-all). Caps derive from the measured rates in
  // docs/design-notes/diff-perf-benchmarks.md.

  // COMPUTE: max lines per file before skipping word diff. LCS is cheap
  // (~4ms for a 5k-line file, measured); MAX_TOKENS_FOR_LCS bails on
  // pathological lines, this just bounds the outer walk.
  const WORD_DIFF_LINE_LIMIT = 5000
  // COMPUTE: per-file line cap for syntax highlighting. Lezer ≈23ms/1k lines
  // and a single-hunk file (new file) parses in one sync chunk — 5k ≈ ~115ms,
  // the largest block that stays inside the navigation budget on slower
  // hardware. Per-line protection (minified one-liners) lives in
  // highlightLines()'s >2000-char fallback, not here.
  const HIGHLIGHT_SKIP_LINE_LIMIT = 5000
  // COMPUTE: per-file char cap for highlighting — catches char-dense files
  // (many 1-2k-char lines) the line cap and per-line guard both miss.
  const HIGHLIGHT_SKIP_CHAR_LIMIT = 500_000
  // COMPUTE: lines highlighted synchronously before the derivation yields
  // between files (~70ms at the measured rate). Keeps an all-eligible huge
  // diff from sync-blocking navigation now that compute caps are decoupled
  // from collapse limits. Tradeoff: a yielded run can be aborted mid-flight
  // by a context-expand update() — affected files stay plain until the next
  // visit recomputes (same accepted behavior as word-diffs, which always
  // yield between files).
  const HIGHLIGHT_IMMEDIATE_LINES = 3000

  // COLLAPSE: auto-collapse files larger than this to prevent DOM flooding
  const AUTO_COLLAPSE_LINE_LIMIT = 500
  // COLLAPSE: auto-collapse ALL files when total lines exceed this. Catches
  // the "many moderate files" case (e.g. 20 files × 100 lines) that per-file
  // AUTO_COLLAPSE_LINE_LIMIT misses. Collapsed files render header-only
  // (~1 DOM subtree vs ~lines×2 nodes each). Expand-all is one click.
  const AUTO_COLLAPSE_TOTAL_LINES = 2000
  // Extreme fallback: above this, don't render anything until "Show anyway".
  // With collapse decided BEFORE first render (isFileCollapsed) and bodies
  // deferred behind placeholders (isBodyDeferred), navigation onto a big diff
  // mounts headers + a few near-viewport bodies only — so this gate exists
  // for pathological diffs (parse size, header count in the hundreds), not
  // normal large changes. History: 1000 when collapsed files paid full
  // compute; 5000 while auto-collapse was still applied post-render
  // (transient body build-and-discard); 50k once both were fixed.
  const HIDE_DIFF_TOTAL_LINES = 50_000
  // Companion file-count gate: hundreds of changed files = hundreds of header
  // subtrees + file-tab buttons regardless of how few lines each has.
  const HIDE_DIFF_FILE_LIMIT = 300
  // COLLAPSE: per-file char limit — catches huge one-liners (minified JS,
  // lock files with one 800k-char line) that line-count triggers miss.
  // Collapse only — does NOT gate highlight/word-diff anymore.
  const AUTO_COLLAPSE_CHAR_LIMIT = 20_000

  function fileLineCount(file: DiffFile): number {
    return file.hunks.reduce((sum, h) => sum + h.lines.length, 0)
  }

  // DiffFile objects have stable identity within a nav (parseDiffSettled) →
  // WeakMap memo avoids redundant char walks across effect re-runs.
  const charCountMemo = new WeakMap<DiffFile, number>()
  function fileCharCount(file: DiffFile): number {
    const cached = charCountMemo.get(file)
    if (cached !== undefined) return cached
    let n = 0
    for (const h of file.hunks) for (const l of h.lines) n += l.content.length
    charCountMemo.set(file, n)
    return n
  }

  // COLLAPSE-only oversize check (used by the autoCollapsed() predicate).
  // Highlight has its own, much larger char cap (HIGHLIGHT_SKIP_CHAR_LIMIT);
  // minified one-liners are additionally caught per-line inside
  // highlightLines() (>2000-char fallback) and per-line in word-diff
  // (MAX_TOKENS_FOR_LCS), so a normal multi-hundred-line code file keeps its
  // highlighting even though it auto-collapses.
  function isOversize(file: DiffFile): boolean {
    return fileCharCount(file) > AUTO_COLLAPSE_CHAR_LIMIT
  }

  function shouldSkipWordDiff(file: DiffFile): boolean {
    // Suffix check first — cheap, and most machine-generated files carry one.
    const lower = file.filePath.toLowerCase()
    if (SKIP_WORD_DIFF_SUFFIXES.some(suffix => lower.endsWith(suffix))) return true
    return fileLineCount(file) > WORD_DIFF_LINE_LIMIT
  }

  function shouldSkipHighlight(file: DiffFile): boolean {
    // Line cap bounds the single-hunk parse; the char cap catches char-DENSE
    // files (thousands of 1-2k-char generated lines) that stay under both the
    // line cap and highlightLines' per-line >2000-char fallback yet would
    // hand Lezer megabytes of input. ~500k chars ≈ a 7-8k-line normal file —
    // far above anything a human reads with colors.
    return fileLineCount(file) > HIGHLIGHT_SKIP_LINE_LIMIT
      || fileCharCount(file) > HIGHLIGHT_SKIP_CHAR_LIMIT
  }

  // Per-file word diff maps. Each file's entry is a Map from "hunkIdx" to
  // Map<lineIdx, WordSpan[]>.
  const EMPTY_WD: Map<string, Map<number, WordSpan[]>> = new Map()

  function computeWordDiffsForFile(file: DiffFile): Map<string, Map<number, WordSpan[]>> {
    const fileMap = new Map<string, Map<number, WordSpan[]>>()
    for (let hunkIdx = 0; hunkIdx < file.hunks.length; hunkIdx++) {
      fileMap.set(String(hunkIdx), computeWordDiffs(file.hunks[hunkIdx]))
    }
    return fileMap
  }

  // Memo accessors wire the factories to the shared module-scoped derivedCache.
  // Both derivations share one LRU bucket so they evict together — viewing
  // revision X caches both, evicting X frees both.
  function readDerived<K extends keyof DerivedCacheEntry>(field: K) {
    return (cacheKey: string) => {
      const entry = derivedCache.get(cacheKey)
      if (!entry) return undefined
      lruSet(derivedCache, cacheKey, entry, DERIVED_CACHE_SIZE) // LRU bump on read
      return entry[field]
    }
  }
  function writeDerived<K extends keyof DerivedCacheEntry>(field: K) {
    return (cacheKey: string, value: DerivedCacheEntry[K]) => {
      const entry = derivedCache.get(cacheKey) ?? { highlights: new Map(), wordDiffs: new Map() }
      entry[field] = value
      lruSet(derivedCache, cacheKey, entry, DERIVED_CACHE_SIZE)
    }
  }

  const wordDiffs = createDiffDerivation({
    compute: computeWordDiffsForFile,
    skip: shouldSkipWordDiff,
    readMemo: readDerived('wordDiffs'),
    writeMemo: writeDerived('wordDiffs'),
  })

  const highlights = createDiffDerivation({
    compute: highlightFile,
    // Per-file line cap only (HIGHLIGHT_SKIP_LINE_LIMIT). Char-based skipping
    // moved out of the compute path — minified single-line content already
    // falls back to escaped plain text inside highlightLines().
    skip: shouldSkipHighlight,
    // First ~HIGHLIGHT_IMMEDIATE_LINES highlight synchronously (visible files
    // get colors in the same deferred tick), then run() yields between files
    // so an all-eligible huge diff can't sync-block navigation. The outer
    // setTimeout(0) at the effect below still provides paint-first.
    immediateBudget: HIGHLIGHT_IMMEDIATE_LINES,
    readMemo: readDerived('highlights'),
    writeMemo: writeDerived('highlights'),
  })

  let highlightTimer: number | undefined

  // Highlight a single file's hunks → Map of line keys → HTML. Sync — Lezer
  // parse+highlight for 500 lines is ~9ms, no yield/abort needed. run()
  // branches on Promise vs sync return (diff-derivation.svelte.ts) so a sync
  // body here means zero microtask suspensions per file.
  //
  // All hunk lines (add/remove/context mixed) feed one parse call. Context
  // lines provide the syntax scaffolding that per-type grouping would discard:
  // ` type Foo struct {\n- X int\n+ X string\n}` as one block → `X` parses as
  // tok-propertyName, `int` as tok-typeName. Same lines grouped by type →
  // orphan `X int` → `X` is tok-variableName, `int` unstyled.
  function highlightFile(file: DiffFile): Map<string, string> | Promise<Map<string, string>> {
    const lang = detectLanguage(file.filePath)
    // bash/toml parsers are lazy-loaded (keeps @codemirror/language out of the
    // main bundle). First .sh/.toml diff pays a one-time chunk fetch; run()
    // already handles Promise-returning compute.
    if (needsLegacyParser(lang)) {
      return ensureLegacyParsers().then(() => highlightFile(file) as Map<string, string>)
    }
    const fileMap = new Map<string, string>()
    for (let hunkIdx = 0; hunkIdx < file.hunks.length; hunkIdx++) {
      const hunk = file.hunks[hunkIdx]
      const highlighted = highlightLines(hunk.lines.map(l => l.content.slice(1)), lang)
      hunk.lines.forEach((line, i) => {
        fileMap.set(
          `${file.filePath}:${hunkIdx}:${i}`,
          `<span class="diff-prefix">${line.content[0]}</span>${highlighted[i]}`,
        )
      })
    }
    return fileMap
  }

  // Per-file expanded result (merged hunks + gapMap). Undefined = no expansion.
  //
  // PERF memo, not the correctness fix. Memoized per (file, full, gaps)
  // ref-identity so files whose inputs didn't change keep STABLE OUTPUT REFS,
  // which keeps the drive effect on the cheap single-file-delta `update()`
  // path when expanding additional gaps. The CORRECTNESS guard against
  // tryRestore()-ing the un-expanded memo over merged-hunk indices is
  // `cacheKey = undefined` in the drive effect below — without that, a
  // full-recompute path (rare while expanded, but reachable via search or
  // hot-reload) would restore wrong highlight HTML. Removing this memo is a
  // perf regression (full re-derive on every gap click), not a wrong-text bug.
  // WeakMap keyed on the DiffFile object: parsedDiff replacement (new
  // revision) GCs old keys automatically; revealedGaps/expandedDiffs only
  // swap the touched file's value ref so unchanged files hit the memo.
  let expandGapsMemo = new WeakMap<DiffFile, { full: DiffFile; gaps: ReadonlySet<number>; result: ExpandedDiff }>()
  let expandedByPath: Map<string, ExpandedDiff> = $derived.by(() => {
    if (revealedGaps.size === 0) return new Map()
    const m = new Map<string, ExpandedDiff>()
    for (const f of parsedDiff) {
      const gaps = revealedGaps.get(f.filePath)
      const full = expandedDiffs.get(f.filePath)
      if (!gaps || !full) continue
      const cached = expandGapsMemo.get(f)
      if (cached && cached.full === full && cached.gaps === gaps) {
        m.set(f.filePath, cached.result)
      } else {
        const result = expandGaps(f, full, gaps)
        expandGapsMemo.set(f, { full, gaps, result })
        m.set(f.filePath, result)
      }
    }
    return m
  })

  // Effective file list for the derivation $effect (highlights/word-diffs).
  // Short-circuit to parsedDiff when nothing is expanded so ref-equality holds.
  let effectiveFiles = $derived(
    expandedByPath.size === 0
      ? parsedDiff
      : parsedDiff.map(f => expandedByPath.get(f.filePath)?.file ?? f)
  )

  // Drive both derivations from one effect. Keyed by activeRevisionId
  // (commit_id or revset) so rewrites auto-invalidate (new commit_id → memo
  // miss). The factory's run() handles memo check, abort, progressive publish,
  // and memo write — see diff-derivation.svelte.ts.
  //
  // Highlight start is deferred one macrotask so the browser paints the
  // selection highlight before any sync work runs. Less critical post-Lezer
  // (~9ms vs Shiki's ~200ms) but still guarantees selection-first paint.
  // Word-diff isn't deferred — LCS is cheaper and has no immediate phase.
  // activeRevisionId is derived from diffTarget (= nav.loadedTarget, set sync
  // at navigate). It LEADS diffContent during progressive render — the
  // contentMatchesTarget gate below catches that (skip until diffContentKey
  // catches up to activeRevisionId).
  // Context-expansion handling: expandGap mutates revealedGaps →
  // expandedByPath → effectiveFiles recomputes with one substituted entry →
  // call update() for that file only, preserving all other entries.
  let lastDerivationFiles: DiffFile[] | undefined
  $effect(() => {
    const files = effectiveFiles
    // CORRECTNESS guard: when any file is context-expanded, effectiveFiles
    // diverges from parsedDiff (merged hunks → different line indices) and the
    // commit_id-keyed memo — written by the un-expanded initial run — must not
    // be read OR written. tryRestore()ing it would render stale highlight HTML
    // against merged-hunk keys: wrong source text on screen. The expandGaps
    // memo above keeps the cheap single-file-delta `update()` path hot for the
    // common case; this guard covers the full-recompute path. `effectiveFiles
    // !== parsedDiff` expresses "is anything expanded" without an extra direct
    // read of expandedByPath (already a transitive dep via effectiveFiles).
    const cacheKey = effectiveFiles !== parsedDiff ? undefined : activeRevisionId
    clearTimeout(highlightTimer)

    // Skip while parsedDiff is stale vs activeRevisionId: `loadedTarget` (→
    // activeRevisionId) flips sync at navigate, `diff.value` (→ diffContent →
    // parsedDiff) lags the fetch. Running in that gap would write memo for
    // newCacheKey using oldFiles; the re-fire with fresh parsedDiff would
    // tryRestore the poisoned entry (non-empty → looks like a hit) and skip
    // the real run — new files render without tok-* spans until a manual
    // update() call (context-expand) seeds them.
    //
    // Covers BOTH nav paths: non-refresh (diffPending=true) and snapshot
    // refresh (diffPending=false, commit_id churns without spinner). The
    // nav-level `diffContentKey` tracks which target diff.value was last set
    // FOR — equality with activeRevisionId is the sync invariant.
    //
    // lastDerivationFiles cleared here too: the next fire compares files to
    // lastDerivationFiles for the single-file-delta branch; leaving a stale
    // value from a past rev could coincidentally match length+all-but-one and
    // trigger update() instead of run(), leaving other files' entries from
    // the prior rev alive in byFile under the new cacheKey.
    if (!contentMatchesTarget) {
      lastDerivationFiles = undefined
      // byFile intentionally NOT cleared — isRefresh shows stale content;
      // stale highlights match it. Clearing would flash plain text for ~200ms.
      return
    }

    if (files.length === 0) {
      lastDerivationFiles = undefined
      highlights.clear()
      wordDiffs.clear()
      return
    }

    // Single-file delta: everything ref-equal except one file. Only context
    // expansion produces this (navigation replaces the whole array via new
    // parsedDiff). update() preserves other entries and aborts in-flight run.
    if (lastDerivationFiles?.length === files.length) {
      const changedIdx = files.findIndex((f, i) => f !== lastDerivationFiles![i])
      if (changedIdx >= 0 && files.every((f, i) => i === changedIdx || f === lastDerivationFiles![i])) {
        lastDerivationFiles = files
        wordDiffs.update(files[changedIdx])
        highlights.update(files[changedIdx])
        return
      }
    }
    lastDerivationFiles = files

    wordDiffs.run(files, cacheKey)
    // Synchronous memo check — on revisit, restores highlights in the same
    // tick as the diff content update (no one-frame stale-color flash). Only
    // the miss path pays the setTimeout deferral.
    if (cacheKey && highlights.tryRestore(cacheKey)) return
    highlightTimer = setTimeout(() => highlights.run(files, cacheKey), 0)
    return () => clearTimeout(highlightTimer)
  })

  // Per-diff-identity reset — fires when the diff CONTENT being shown changes,
  // keyed by activeRevisionId (commit_id for single-rev, revset string for
  // multi-check). Cursor movement (j/k) in multi-check mode changes
  // selectedRevision but NOT activeRevisionId → this effect does not fire,
  // so expandedDiffs/editing state/search query correctly persist.
  //
  // collapseStateCache is keyed by change_id (survives rewrites) when in
  // single-rev mode; multi-check collapse state is ephemeral (not saved).
  let lastActiveRevId: string | undefined = undefined
  let lastCollapseCacheKey: string | null = null

  // Persist explicit intent whenever any exists; delete the entry when the
  // user made no choices (pure auto-collapse default). NOTE: do NOT consult
  // parsedDiff here — by the time this runs inside the reset effect the
  // template props may already hold the INCOMING revision (cache-hit nav and
  // tests update diffTarget+diffContent in one flush), so any "effectively
  // collapsed right now?" check would be answered against the wrong diff.
  // Contract change vs the pre-derived code: an explicit expand of a big file
  // now survives revisits even when nothing else is collapsed (intent is
  // intent); previously that case was deliberately dropped.
  function saveCollapseState() {
    if (!lastCollapseCacheKey) return
    if (userCollapsed.size > 0 || userExpanded.size > 0) {
      lruSet(collapseStateCache, lastCollapseCacheKey,
        { collapsed: new Set(userCollapsed), expanded: new Set(userExpanded) }, COLLAPSE_CACHE_SIZE)
    } else {
      collapseStateCache.delete(lastCollapseCacheKey)
    }
  }
  // The reset effect below saves on transition; unmount (Divergence panel,
  // {#key tab} remount) isn't a transition — save the last-viewed rev here.
  onDestroy(saveCollapseState)

  $effect(() => {
    if (activeRevisionId === lastActiveRevId) return

    // Save collapse state for the OUTGOING diff before clear.
    saveCollapseState()

    lastActiveRevId = activeRevisionId
    // Compute cache key for the INCOMING diff. Null for multi-check.
    // changeId (not commitId) — collapse preferences should survive rewrites.
    const incoming = diffTarget?.kind === 'single' ? diffTarget : null
    const sameChange = !!incoming && incoming.changeId === lastCollapseCacheKey
    lastCollapseCacheKey = incoming?.changeId ?? null

    // Unconditional gen bump — covers sameChange→sameChange double-snapshots
    // (an in-flight preview fetch from the FIRST snapshot must bounce).
    fileActions.bumpPreviewGen()
    if (sameChange) {
      // Snapshot/amend/describe rewrote @ under us — same change, new commit_id.
      // Preserve view state (collapse/expand/edit/compare/search/preview-open);
      // only re-fetch preview content. Pin currently-expanded files as
      // explicit expands so a file the user is reading doesn't snap shut if
      // the edit pushed it over a collapse threshold (parsedDiff here is
      // still the OUTGOING content — exactly what the user was viewing).
      // mountedFiles is intentionally left alone: their place survives.
      // scrollTop captured HERE (pre-await, pre-diffContent-arrival) so the
      // restore covers the whole snapshot cycle, not just the preview write.
      for (const f of untrack(() => parsedDiff)) {
        if (!isFileCollapsed(f)) pinnedExpanded.add(f.filePath)
      }
      // Edit may push totalDiffLines over HIDE_DIFF_TOTAL_LINES; user was
      // already viewing the content, so keep showing it.
      forceShowLargeDiff = true
      const openPreviews = [...untrack(() => fileActions.previewContents).keys()]
      if (openPreviews.length > 0) {
        fileActions.refreshPreviews(incoming.commitId, openPreviews, panelContentEl?.scrollTop)
      }
      // Same lifecycle as refreshPreviews: the cached `--context 10000`
      // diff is keyed by filePath but FETCHED for the prior commit_id.
      // Re-fetch at the new commit_id so expandGaps() splices fresh
      // context, not pre-edit content.
      const openExpands = [...untrack(() => expandedDiffs).keys()]
      if (openExpands.length > 0) {
        refreshExpandedDiffs(incoming.commitId, openExpands)
      }
      return
    }

    forceShowLargeDiff = false
    userCollapsed.clear()
    userExpanded.clear()
    pinnedExpanded.clear()
    mountedFiles.clear()
    mountQueue.length = 0
    resetExpandState()
    // Edit/preview/merge state lives in the factory — one call clears it all.
    fileActions.reset()
    comparePickerPath = null
    activeFilePath = null
    hunkNavIdx = -1
    annNavIdx = -1
    annNavId = null
    annListOpen = false
    annBubble = { ...CLOSED_BUBBLE }
    symbolHover.clear()
    if (searchOpen) { searchQuery = ''; currentMatchIdx = 0 }

    // Suppress chevron transition during diff switch (prevents j/k flapping)
    panelContentEl?.classList.add('skip-transitions')
    requestAnimationFrame(() => panelContentEl?.classList.remove('skip-transitions'))

    // Restore explicit collapse intent for the INCOMING diff. No suppression
    // flag needed anymore: the auto-collapse predicate is consulted live and
    // explicit intent (userExpanded/userCollapsed) overrides it per file.
    const saved = lastCollapseCacheKey ? collapseStateCache.get(lastCollapseCacheKey) : null
    if (saved) {
      for (const path of saved.collapsed) userCollapsed.add(path)
      for (const path of saved.expanded) userExpanded.add(path)
    }
  })

  // Total diff line count — drives both the autoCollapsed() predicate and the
  // hide-entirely gate. Derived so it's stable for the template check.
  let totalDiffLines = $derived.by(() => {
    let n = 0
    for (const f of parsedDiff) n += fileLineCount(f)
    return n
  })
  // The same total with the conflict-only files added. They are fetched once
  // the parsed diff shows what is missing, so they land after the diff files
  // have rendered: only their OWN collapse decision counts them, or their
  // arrival would collapse (or hide) diff files the user is already reading.
  let totalRenderLines = $derived.by(() => {
    let n = totalDiffLines
    for (const f of conflictFiles) n += fileLineCount(f)
    return n
  })

  // One-shot force-show for the current diff. Reset in the per-identity reset
  // effect so each new revision gets a fresh gate. Cmd+F search also forces
  // show — searchMatches walks parsedDiff regardless, broken if nothing renders.
  let forceShowLargeDiff = $state(false)
  // searchOpen declared with the search cluster below — forward ref is safe
  // ($state hoists) but moving that block here would scatter search state.
  // File-count condition: derived collapse + deferred mounting bound the
  // per-LINE cost, but a diff touching many hundreds of files still mounts
  // one header subtree + file-tab button per file — that's what the count
  // guard catches (the original "bundle churn" case).
  let searchOpen = $state(false)  // declared here: diffHidden below reads it
  let diffHidden = $derived(
    (totalDiffLines > HIDE_DIFF_TOTAL_LINES || parsedDiff.length > HIDE_DIFF_FILE_LIMIT)
    && !forceShowLargeDiff && !searchOpen)

  // ── Derived collapse + deferred body mounting (specs/pierre-diffs.md §Phase 2) ──
  // Auto-collapse never applies to a file being previewed/edited (live check —
  // stronger than the old pinned-at-collapse-time defense).
  function autoCollapsed(file: DiffFile): boolean {
    if (fileActions.previewContents.has(file.filePath) || fileActions.editingFiles.has(file.filePath)) return false
    if (fileLineCount(file) > AUTO_COLLAPSE_LINE_LIMIT || isOversize(file)) return true
    return (isConflictOnly(file.filePath) ? totalRenderLines : totalDiffLines) > AUTO_COLLAPSE_TOTAL_LINES
  }
  // Precedence: explicit intent (expand, then collapse) > session pin > auto.
  // Pins sit BELOW userCollapsed so an explicit collapse click still works on
  // a pinned file; they sit ABOVE auto so reveals/snapshot-pins keep a big
  // file open for the session without becoming durable intent.
  function isFileCollapsed(file: DiffFile): boolean {
    if (userExpanded.has(file.filePath)) return false
    if (userCollapsed.has(file.filePath)) return true
    if (pinnedExpanded.has(file.filePath)) return false
    return autoCollapsed(file)
  }

  // Bodies of files past this many cumulative diff lines from the top mount
  // lazily: they render an estimated-height placeholder until the observer
  // below (or a programmatic revealFile) mounts them. ~600 lines ≈ a dozen
  // viewports of immediate content ≈ ≤50ms of highlighted DOM. Counted over
  // ALL files (collapsed included) so the set is stable per parsedDiff —
  // depending on collapse state here would let an already-rendered body fall
  // back to a placeholder when the user expands an earlier file.
  const EAGER_MOUNT_LINES = 600
  let eagerMountPaths = $derived.by(() => {
    const out = new Set<string>()
    let lines = 0
    for (const f of renderFiles) {
      out.add(f.filePath)
      lines += fileLineCount(f)
      if (lines >= EAGER_MOUNT_LINES && out.size >= 2) break
    }
    return out
  })
  function isBodyDeferred(path: string): boolean {
    if (mountedFiles.has(path) || eagerMountPaths.has(path)) return false
    // Bodies that must exist regardless of scroll position.
    if (fileActions.editingFiles.has(path) || fileActions.previewContents.has(path)) return false
    return true
  }

  /** Make a file's body visible AND mounted — the one hook every programmatic
   *  jump goes through (search, hunk/annotation nav, editor/preview/merge
   *  open, file-tab click). Reveals are SESSION-ONLY (pinnedExpanded), never
   *  persisted intent — stepping `]` through an auto-collapsed 5k-line file
   *  must not keep it expanded on every future visit. An existing explicit
   *  collapse is cleared (the user just asked to look inside this file). */
  function revealFile(path: string) {
    userCollapsed.delete(path)
    pinnedExpanded.add(path)
    mountedFiles.add(path)
  }

  // Mount pump: the observer can report many placeholders at once (fast
  // scroll, expand-all then scroll). Mount one per frame; mounting ABOVE the
  // viewport is wrapped in holdViewport so the line under the user's eye
  // doesn't shift (WebKit has no native scroll anchoring).
  let mountQueue: string[] = []
  let mountPumping = false
  function queueMount(path: string) {
    if (mountedFiles.has(path) || mountQueue.includes(path)) return
    mountQueue.push(path)
    if (!mountPumping) { mountPumping = true; requestAnimationFrame(pumpMounts) }
  }
  function pumpMounts() {
    const path = mountQueue.shift()
    if (path === undefined) { mountPumping = false; return }
    const container = panelContentEl
    const el = container?.querySelector(`[data-file-path="${CSS.escape(path)}"]`)
    const above = !!el && !!container
      && el.getBoundingClientRect().bottom < container.getBoundingClientRect().top
    if (above && container) {
      // gen = vis.scrollGen so an explicit jump (scrollToHunk/scrollToFile/
      // scrollToMatch bump it) wins over this compensation — otherwise the
      // instant scrollTop write would cancel an in-flight smooth scroll.
      holdViewport(container, '.diff-file', () => mountedFiles.add(path), () => vis.scrollGen)
    } else {
      mountedFiles.add(path)
    }
    requestAnimationFrame(pumpMounts)
  }

  // Deferred-mount observer — watches placeholder bodies and queues them as
  // they come within ±2 viewports. Same rAF re-query pattern as the
  // activeFilePath observer below; rebuilt whenever the placeholder set
  // changes (diff change or a mount completing).
  $effect(() => {
    const container = panelContentEl
    // Re-attach whenever the placeholder population can change: new diff,
    // a mount completing, or collapse intent flipping (expand-all/toggle is
    // what CREATES placeholders for previously-collapsed files — without
    // these deps the observer from nav time, built when every file was
    // collapsed and no placeholder existed, never sees them).
    void renderFiles
    void mountedFiles.size
    void eagerMountPaths
    void userExpanded.size
    void userCollapsed.size
    // "Show anyway" / search-open un-hides a >gate diff whose placeholders
    // didn't exist on the previous run — without this dep they'd never be
    // observed and would stay blank forever.
    void diffHidden
    // Merge mode replaces the whole diff subtree ({#if mergeSides && mergingPath});
    // closing it recreates every placeholder element — re-attach or they'd
    // never be observed again.
    void fileActions.mergingPath
    if (!container) return
    let observer: IntersectionObserver | null = null
    const raf = requestAnimationFrame(() => {
      const placeholders = container.querySelectorAll('.diff-body-placeholder')
      if (placeholders.length === 0) return
      observer = new IntersectionObserver((entries) => {
        for (const entry of entries) {
          if (!entry.isIntersecting) continue
          const path = entry.target.closest('[data-file-path]')?.getAttribute('data-file-path')
          if (path) queueMount(path)
        }
      }, { root: container, rootMargin: '200% 0px 200% 0px', threshold: 0 })
      // Observe the parent .diff-file, not the placeholder itself:
      // content-visibility:auto skips layout of an offscreen file's CONTENTS,
      // so the placeholder child may have no box and intersect far later than
      // the intended ±2-viewport margin. The parent always has a box (the
      // intrinsic-size estimate). queueMount dedups via mountedFiles.
      placeholders.forEach(p => observer!.observe(p.closest('[data-file-path]') ?? p))
    })
    return () => { cancelAnimationFrame(raf); observer?.disconnect() }
  })

  // Hunk-review cursor can land in a deferred OR auto-collapsed file — reveal
  // it (session pin + mount) so the cursor ring / checkboxes / scrollIntoView
  // have DOM to land on.
  $effect(() => {
    const path = hunkReview?.cursor?.path
    if (path) revealFile(path)
  })

  // --- Expand context ---
  // gapIdx: which gap to reveal (i = before hunk i; hunks.length = trailing).
  // -1 = reveal ALL gaps (context-menu "full context" action).
  async function expandGap(filePath: string, gapIdx: number) {
    const capturedId = activeRevisionId
    // gen + activeRevisionId together cover the full reset surface: nav to a
    // different change bumps activeRevisionId (and gen); review-mode entry
    // calls resetExpandState() which bumps ONLY gen — without this check, an
    // in-flight expandGap passing the id check would write a stale
    // expandedDiffs entry into the freshly-cleared map (orphan: its
    // revealedGaps entry never lands because of the reviewActive check below).
    // Mirrors refreshExpandedDiffs.
    const gen = expandGen
    if (!capturedId) return
    const orig = parsedDiff.find(f => f.filePath === filePath)
    if (!orig) return

    // Lazy-fetch full context on first reveal for this file.
    if (!expandedDiffs.has(filePath)) {
      try {
        const result = await api.diff(capturedId, filePath, 10000)
        if (gen !== expandGen || activeRevisionId !== capturedId) return
        const parsed = parseDiffContent(result.diff)
        if (parsed.length === 0) return
        expandedDiffs = new Map(expandedDiffs).set(filePath, parsed[0])
      } catch {
        return  // silently fail — unexpanded diff stays visible
      }
    }

    // Re-check after potential await: nav OR review-mode entry mid-fetch
    // clears state; re-adding here would shift hunkReview indices.
    if (gen !== expandGen || activeRevisionId !== capturedId || reviewActive) return
    const next = new Set(revealedGaps.get(filePath) ?? [])
    if (gapIdx < 0) {
      for (let i = 0; i <= orig.hunks.length; i++) next.add(i)
    } else {
      next.add(gapIdx)
    }
    revealedGaps = new Map(revealedGaps).set(filePath, next)
    // Expansion can reveal search matches BEFORE the current → indices shift.
    if (searchOpen) currentMatchIdx = 0
  }

  // --- Collapse helpers ---
  function toggleFile(path: string) {
    const file = renderFiles.find(f => f.filePath === path)
    // An open editor would go with the body, and its text (collapseAll's rule).
    if (!file || fileActions.editingFiles.has(path)) return
    if (isFileCollapsed(file)) {
      userCollapsed.delete(path)
      userExpanded.add(path)
      mountedFiles.add(path) // user asked to see it — mount immediately
    } else {
      userExpanded.delete(path)
      userCollapsed.add(path)
    }
  }

  function collapseAll() {
    userExpanded.clear()
    // Skip files with an open inline editor — collapsing unmounts FileEditor
    // and silently discards the unsaved CM6 buffer (same loss toggleSplitView
    // and startMerge confirm against).
    for (const f of renderFiles) { if (!fileActions.editingFiles.has(f.filePath)) userCollapsed.add(f.filePath) }
  }

  function expandAll() {
    userCollapsed.clear()
    for (const f of renderFiles) userExpanded.add(f.filePath)
    // Bodies still mount lazily (placeholder + observer) — expand-all stays
    // O(visible), not O(total diff size).
  }

  export function scrollToFile(path: string, opts: { expand?: boolean; smooth?: boolean } = {}) {
    const { expand = true, smooth = true } = opts
    vis.bumpScrollGen() // let this jump win over pending placeholder-mount scroll corrections
    if (expand) revealFile(path)
    requestAnimationFrame(() => {
      const el = document.querySelector(`[data-file-path="${CSS.escape(path)}"]`)
      el?.scrollIntoView({ block: 'start', behavior: smooth ? 'smooth' : 'auto' })
    })
  }

  // Keyboard [/] step. Uses listedFiles order (same as file-tab bar).
  // Clamps at ends (no wrap). Writes activeFilePath DIRECTLY — the
  // IntersectionObserver callback is async (fires after layout) so rapid ]
  // spam would read a stale path and re-step to the same file. Manual scroll
  // still works: observer overwrites activeFilePath when headers cross the
  // top-20% zone. found<0 handles both null and truthy-but-unmatched.
  // expand=false: auto-collapsed huge files stay collapsed during [/] spam.
  export function stepFile(dir: 1 | -1) {
    if (listedFiles.length === 0) return
    const found = activeFilePath ? listedFiles.findIndex(f => f.path === activeFilePath) : -1
    const curIdx = found >= 0 ? found : (dir > 0 ? -1 : listedFiles.length)
    const next = Math.max(0, Math.min(listedFiles.length - 1, curIdx + dir))
    const path = listedFiles[next].path
    activeFilePath = path // sync write — observer would set this async, too late for spam
    scrollToFile(path, { expand: false, smooth: false })
  }

  // Keyboard `m` — toggle markdown preview for the currently-visible file.
  // Uses activeFilePath (same state [/] stepping tracks via IntersectionObserver).
  // Mirrors the onpreview gate at the template call site: single-rev + no
  // hunk-review. togglePreview itself guards editBusy/diffTarget.
  export function togglePreviewActive() {
    if (!activeFilePath || hunkReview || !/\.(md|excalidraw)$/i.test(activeFilePath)) return
    void fileActions.togglePreview(activeFilePath)
  }

  // Reset collapse intent when diff changes significantly (e.g., multi-select)
  export function resetCollapsed() {
    userCollapsed.clear()
    userExpanded.clear()
    if (lastCollapseCacheKey) collapseStateCache.delete(lastCollapseCacheKey)
  }

  // Scroll position capture/restore for tab-switch state preservation.
  // AppShell snapshots on switch-away, App restores after next mount's diff loads.
  export function getScrollTop(): number {
    return panelContentEl?.scrollTop ?? 0
  }
  export function setScrollTop(v: number) {
    if (panelContentEl) panelContentEl.scrollTop = v
  }
  export function scrollByStep(mode: 'line' | 'half', dir: 1 | -1) {
    if (!panelContentEl) return
    const dy = mode === 'half' ? panelContentEl.clientHeight / 2 : 20
    panelContentEl.scrollBy({ top: dy * dir })
  }

  // --- Diff search ---
  let searchQuery = $state('')
  let searchListOpen = $state(true)
  let searchInputEl: HTMLInputElement | undefined = $state(undefined)
  let currentMatchIdx = $state(0)

  export interface SearchMatch {
    filePath: string
    hunkIdx: number
    lineIdx: number
    startCol: number
    endCol: number
    // Captured at scan time for the results dropdown — the inline highlighter
    // only needs the indices above, but the dropdown needs display data.
    lineNum: number
    side: 'add' | 'remove' | 'context'
    content: string
  }

  function findMatchesInFile(file: DiffFile, query: string, matches: SearchMatch[]) {
    for (let hunkIdx = 0; hunkIdx < file.hunks.length; hunkIdx++) {
      const hunk = file.hunks[hunkIdx]
      let oldLine = hunk.oldStart
      let newLine = hunk.newStart
      for (let lineIdx = 0; lineIdx < hunk.lines.length; lineIdx++) {
        const line = hunk.lines[lineIdx]
        const text = line.content.slice(1) // strip +/-/space prefix
        const side = line.type === 'add' ? 'add' : line.type === 'remove' ? 'remove' : 'context'
        const lineNum = side === 'remove' ? oldLine : newLine
        let pos = 0
        const lower = text.toLowerCase()
        while ((pos = lower.indexOf(query, pos)) !== -1) {
          matches.push({ filePath: file.filePath, hunkIdx, lineIdx, startCol: pos, endCol: pos + query.length, lineNum, side, content: text })
          pos += 1
        }
        if (line.type === 'context') { oldLine++; newLine++ }
        else if (line.type === 'add') newLine++
        else if (line.type === 'remove') oldLine++
      }
    }
  }

  let searchMatches: SearchMatch[] = $derived.by(() => {
    if (!searchQuery || searchQuery.length < 2) return []
    const query = searchQuery.toLowerCase()
    const matches: SearchMatch[] = []
    for (const file of effectiveFiles) findMatchesInFile(file, query, matches)
    for (const file of conflictFiles) findMatchesInFile(file, query, matches)
    return matches
  })

  // Pre-group search matches by filePath so each DiffFileView receives only its
  // own matches. Preserves global index for "is this the current match?" checks.
  const EMPTY_MATCHES: { item: SearchMatch; index: number }[] = []
  const EMPTY_MATCH_MAP = new Map<string, { item: SearchMatch; index: number }[]>()
  let matchesByFile = $derived(
    searchOpen && searchMatches.length > 0
      ? groupByWithIndex(searchMatches, m => m.filePath)
      : EMPTY_MATCH_MAP
  )

  const EMPTY_HL: Map<string, string> = new Map()

  // Clamp currentMatchIdx when matches change
  $effect(() => {
    if (searchMatches.length === 0) {
      currentMatchIdx = 0
    } else if (currentMatchIdx >= searchMatches.length) {
      currentMatchIdx = searchMatches.length - 1
    }
  })

  export function openSearch() {
    if (!diffTarget) return
    if (searchOpen) {
      // Re-focus and select all
      searchInputEl?.focus()
      searchInputEl?.select()
      return
    }
    searchOpen = true
    searchListOpen = true
    requestAnimationFrame(() => searchInputEl?.focus())
  }

  /** App's Escape fallback (closeDiffLayer): the results list closes on
   *  Escape from the search input, but a click on a result moves focus to its
   *  row, and nothing else would close it. Closes only the list, like the
   *  input's first Escape; the bar stays for ↑/↓ and closes from its input.
   *  False unless the list is rendered. */
  export function closeSearchList(): boolean {
    if (!searchOpen || !searchListOpen || searchMatches.length === 0) return false
    searchListOpen = false
    return true
  }

  function closeSearch() {
    searchOpen = false
    searchQuery = ''
    currentMatchIdx = 0
  }

  function handleSearchKeydown(e: KeyboardEvent) {
    if (e.key === 'Enter') {
      e.preventDefault()
      e.shiftKey ? prevMatch() : nextMatch()
    } else if (e.key === 'ArrowDown') {
      e.preventDefault()
      nextMatch()
    } else if (e.key === 'ArrowUp') {
      e.preventDefault()
      prevMatch()
    } else if (e.key === 'Escape') {
      e.preventDefault()
      if (searchListOpen && searchMatches.length > 0) { searchListOpen = false; return }
      closeSearch()
    }
  }

  function nextMatch() {
    if (searchMatches.length === 0) return
    currentMatchIdx = (currentMatchIdx + 1) % searchMatches.length
    scrollToMatch()
  }

  function prevMatch() {
    if (searchMatches.length === 0) return
    currentMatchIdx = (currentMatchIdx - 1 + searchMatches.length) % searchMatches.length
    scrollToMatch()
  }

  function goToMatch(idx: number) {
    currentMatchIdx = idx
    scrollToMatch()
  }

  async function scrollToMatch() {
    const match = searchMatches[currentMatchIdx]
    if (!match) return
    vis.bumpScrollGen() // jump wins over pending placeholder-mount scroll corrections
    revealFile(match.filePath)
    // Preview hides diff lines → search marks don't exist in DOM. Close it
    // so the match is visible (same auto-reveal intent as the collapse delete).
    if (fileActions.previewContents.has(match.filePath)) fileActions.closePreview(match.filePath)
    // tick() ensures Svelte has flushed DOM updates (e.g. expanding a collapsed file)
    // before we query for the scroll target
    await tick()
    requestAnimationFrame(() => {
      const el = document.querySelector('[data-search-match-current="true"]')
      el?.scrollIntoView({ block: 'center', behavior: 'smooth' })
    })
  }

  // Track visible file via IntersectionObserver on file headers.
  // Defers DOM query with rAF so Svelte can flush new elements first.
  $effect(() => {
    const container = panelContentEl
    const diff = renderFiles // track dependency
    if (!container || diff.length === 0) { activeFilePath = null; return }

    let observer: IntersectionObserver | null = null
    const raf = requestAnimationFrame(() => {
      const headers = container.querySelectorAll('.diff-file-header')
      if (headers.length === 0) return

      observer = new IntersectionObserver(
        (entries) => {
          let topEntry: IntersectionObserverEntry | null = null
          for (const entry of entries) {
            if (entry.isIntersecting) {
              if (!topEntry || entry.boundingClientRect.top < topEntry.boundingClientRect.top) {
                topEntry = entry
              }
            }
          }
          if (topEntry) {
            const fileEl = topEntry.target.closest('[data-file-path]')
            if (fileEl) activeFilePath = fileEl.getAttribute('data-file-path')
          }
        },
        { root: container, rootMargin: '0px 0px -80% 0px', threshold: 0 }
      )

      headers.forEach(h => observer!.observe(h))
    })
    return () => { cancelAnimationFrame(raf); observer?.disconnect() }
  })

</script>

<div class="panel diff-panel" onclickcapture={guardStrayClick}>
  {#if header && diffTarget?.kind === 'single'}
    {@render header()}
  {:else if diffTarget?.kind === 'multi'}
    <div class="panel-header">
      <span class="panel-title">
        Changes in
        <span class="header-change-id">{diffTarget.commitIds.length === 1 ? diffTarget.commitIds[0].slice(0, 12) : `${diffTarget.commitIds.length} checked revisions`}</span>
        {#if pulledInCount > 0}
          <span title="Marked ◌ in the graph: those between the checked ones, and what a checked merge brings in">and {pulledInCount}{pulledInCount + diffTarget.commitIds.length >= MAX_RANGE_IDS ? '+' : ''} other{pulledInCount === 1 ? '' : 's'}</span>
        {:else if pulledInFailed}
          <span title="jj couldn't be asked which other revisions this diff takes in: those between the checked ones, and what a checked merge brings in">and maybe others</span>
        {/if}
      </span>
    </div>
  {:else}
    <div class="panel-header">
      <span class="panel-title">Diff Viewer</span>
    </div>
  {/if}
  {#if fileSelectionMode}
    <FileSelectionPanel mode={fileSelectionMode} files={selectionFiles ?? changedFiles} selected={selectedFiles} ontoggle={ontogglefile} {oncontextmenu} />
  {/if}
  {#if diffTarget && listedFiles.length > 0 && !fileSelectionMode}
    <div class="file-list-bar">
      <span class="file-list-label">Files <kbd class="nav-hint">[</kbd><kbd class="nav-hint">]</kbd> ({listedFiles.length}){#if conflictCount > 0}<span class="conflict-count-label"> · {conflictCount} conflict{conflictCount !== 1 ? 's' : ''}</span>{/if}</span>
      {#if totalStats.add > 0 || totalStats.del > 0}
        <span class="total-stats">
          {#if totalStats.add > 0}<span class="stat-add">+{totalStats.add}</span>{/if}
          {#if totalStats.del > 0}<span class="stat-del">-{totalStats.del}</span>{/if}
        </span>
      {/if}
      <div class="file-tabs-wrapper" class:has-overflow={fileTabsOverflow}>
        <div class="file-tabs" role="navigation" aria-label="Changed files" bind:this={fileTabsEl}>
          {#each listedFiles as file (file.path)}
            <button
              class="file-tab"
              class:file-tab-active={activeFilePath === file.path}
              onclick={() => scrollToFile(file.path)}
              title={renameSources.has(file.path) ? `${renameSources.get(file.path)} → ${file.path}` : file.path}
              aria-current={activeFilePath === file.path ? 'true' : undefined}
            >
              {#if file.conflict}
                <span class="file-dot dot-C" title="Conflicted"></span>
              {:else}
                <span class="file-dot" class:dot-A={file.type === 'A'} class:dot-D={file.type === 'D'} class:dot-M={file.type === 'M'} title={FILE_TYPE_LABELS[file.type] ?? file.type}></span>
              {/if}
              <span class="file-tab-name">{file.path.split('/').pop()}</span>
              {#if file.additions > 0 || file.deletions > 0}
                <span class="file-tab-stats">
                  {#if file.additions > 0}<span class="stat-add">+{file.additions}</span>{/if}
                  {#if file.deletions > 0}<span class="stat-del">-{file.deletions}</span>{/if}
                </span>
              {/if}
            </button>
          {/each}
        </div>
      </div>
    </div>
  {/if}
  {#if diffTarget?.kind === 'single' && (severityCounts.size > 0 || orphanedReviews.length > 0 || reviewedCount > 0 || vis.hiddenAuthors.size > 0)}
    <div class="annotations-bar">
      {#if reviewedCount > 0}<span class="reviewed-progress" title="{reviewedCount} of {renderFiles.length} files reviewed">✓ {reviewedCount}/{renderFiles.length}</span>{/if}
      {#if navAnnotations.length > 0}
        <!-- issue #25: discoverable surface for the existing `{`/`}` step nav.
             Counter toggles the ReviewJumpList dropdown (SearchResults sibling). -->
        <div class="ann-nav">
          <button class="ann-nav-btn" onclick={() => stepAnnotation(-1)} title="Previous comment ({'{'})" aria-label="Previous comment">◀</button>
          <button class="ann-nav-count" class:active={annListOpen}
            data-ann-list-toggle
            onclick={() => annListOpen = !annListOpen}
            title="Comment {annNavIdx + 1 || '–'} of {navAnnotations.length} — click for list"
            aria-expanded={annListOpen}
          >{annNavIdx >= 0 ? annNavIdx + 1 : '–'}/{navAnnotations.length}</button>
          <button class="ann-nav-btn" onclick={() => stepAnnotation(1)} title="Next comment ({'}'})" aria-label="Next comment">▶</button>
        </div>
      {/if}
      <div class="sev-strip">
        {#each (['must-fix', 'suggestion', 'question', 'nitpick'] as const) as sev}
          {@const n = severityCounts.get(sev) ?? 0}
          {#if n > 0}
            <button class="sev-dot" style:color={`var(${SEVERITY_VAR[sev]})`} onclick={() => jumpToFirstOfSeverity(sev)} title="{n} {sev} — jump to first">●{n}</button>
          {/if}
        {/each}
        {#if orphanedReviews.length > 0}
          <span class="sev-dot orphan-dot" title="{orphanedReviews.length} possibly addressed">⊘{orphanedReviews.length}</span>
        {/if}
      </div>
      {#each vis.hiddenAuthors as a}
        <button class="hidden-author-chip" onclick={() => vis.showAuthor(a)} title="Show {a}">⟐ {a} ×</button>
      {/each}
      <div class="seg" role="radiogroup" aria-label="Comment visibility">
        {#each (['auto', 'hide', 'show'] as const) as m}
          <button class="seg-btn" class:active={vis.mode === m} onclick={() => panelContentEl && holdViewport(panelContentEl, '.diff-file', () => { vis.mode = m; vis.overrides.clear() }, () => vis.scrollGen)} title="{m === 'auto' ? 'Resolved auto-collapse' : m === 'hide' ? 'All bubbled' : 'All expanded'} (⇧C cycles)">{MODE_GLYPH[m]} {m}</button>
        {/each}
      </div>
      <button class="btn btn-sm" onclick={() => navigator.clipboard.writeText(exportAnnotationsMarkdown())} title="Copy markdown for agent prompt">Export ↗</button>
      <button
        class="btn btn-sm btn-danger"
        onclick={() => confirm(`Clear all ${annotations.list.length} annotations on this change?`) && annotations.clear()}
        title="Delete all review comments on this change (every copy, if it is divergent)"
      >Clear</button>
      {#if annListOpen && navAnnotations.length > 0}
        <ReviewJumpList
          reviews={navAnnotations}
          currentIdx={annNavIdx}
          {covered}
          onjump={(i) => { jumpToAnnotation(i); annListOpen = false }}
          onclose={() => annListOpen = false}
        />
      {/if}
    </div>
  {/if}
  {#if renderFiles.length > 0}
    <!-- Derived from RENDERED files via the live collapse decision — intent
         sets can hold stale paths (sameChange rewrite drops a file; cache
         restore after a rebase) which must not stick the button on
         "Expand all" while every visible file is already expanded. -->
    {@const anyCollapsed = renderFiles.some(f => isFileCollapsed(f))}
    <div class="diff-toolbar">
      <div class="diff-toolbar-left">
        <button
          class="btn btn-sm"
          onclick={anyCollapsed ? expandAll : collapseAll}
          title={anyCollapsed ? 'Expand all files' : 'Collapse all files'}
          aria-label={anyCollapsed ? 'Expand all files' : 'Collapse all files'}
        >{anyCollapsed ? '⊞' : '⊟'}</button>
        {#if diffTarget?.kind === 'single'}
          <span class="ann-hint"><kbd class="nav-hint">Alt</kbd>+click annotate · <kbd class="nav-hint">{symbolModKey}</kbd> hover definition</span>
        {:else}
          <!-- Symbol peek isn't single-rev gated (symbolHover is passed to every
               DiffFileView), so keep advertising it in multi-check mode too. -->
          <span class="ann-hint"><kbd class="nav-hint">{symbolModKey}</kbd> hover definition</span>
        {/if}
      </div>
      <SplitToggle split={splitView} onclick={toggleSplitView} hint="|" />
    </div>
  {/if}
  {#if searchOpen}
    <div class="search-wrap">
      <div class="search-bar">
        <input
          bind:this={searchInputEl}
          bind:value={searchQuery}
          class="search-input"
          placeholder="Search in diff..."
          onkeydown={handleSearchKeydown}
        />
        <span class="search-count">
          {#if searchMatches.length > 0}
            {currentMatchIdx + 1} / {searchMatches.length}
          {:else if searchQuery.length >= 2}
            No matches
          {/if}
        </span>
        <button
          class="btn btn-sm"
          onclick={() => searchListOpen = !searchListOpen}
          disabled={searchMatches.length === 0}
          title="Toggle results list"
          aria-pressed={searchListOpen}
        >☰</button>
        <button class="btn btn-sm" onclick={prevMatch} disabled={searchMatches.length === 0}>&#9650;</button>
        <button class="btn btn-sm" onclick={nextMatch} disabled={searchMatches.length === 0}>&#9660;</button>
        <button class="btn btn-sm" onclick={closeSearch}>&#10005;</button>
      </div>
      {#if searchListOpen && searchMatches.length > 0}
        <SearchResults
          matches={searchMatches}
          currentIdx={currentMatchIdx}
          fileCount={matchesByFile.size}
          onjump={goToMatch}
        />
      {/if}
    </div>
  {/if}
  <!-- Outside the scroller, so it is in view wherever the diff is scrolled, and above
       the sticky file header, whose Save it would otherwise cover. MergePanel shows
       the same error itself. -->
  {#if shownError}
    <div class="edit-error-banner" role="alert">
      <span class="edit-error-text">{shownError}</span>
      <button class="close-btn edit-error-dismiss" onclick={() => fileActions.editError = ''} aria-label="Dismiss">×</button>
    </div>
  {/if}
  <div class="panel-content" bind:this={panelContentEl} onscrollcapture={() => symbolHover.clear()}>
    <SymbolHover hover={symbolHover} {covered} />
    {#if fileActions.mergeSides && fileActions.mergingPath}
      <!-- {#key} enforces fresh-mount per file — MergePanel's $effect has no
           centerView guard and relies on this for props-never-change-mid-mount. -->
      {#key fileActions.mergingPath}
        {#await import('./MergePanel.svelte') then { default: MergePanel }}
          <MergePanel sides={fileActions.mergeSides} filePath={fileActions.mergingPath}
            busy={fileActions.editBusy.has(fileActions.mergingPath)} error={fileActions.editError}
            onsave={fileActions.saveMerge} oncancel={fileActions.closeMerge} />
        {/await}
      {/key}
    {:else if diffPending || (diffLoading && renderFiles.length === 0)}
      <!-- Spinner when: (a) diffPending (target set sync, content in flight —
           progressive render path; header+file-list already visible above),
           or (b) initial load (no prior content). For refreshes where neither
           is true, keep showing stale content until fresh arrives — prevents
           scroll jump from unmounting all DiffFileViews. -->
      <div class="empty-state">
        <div class="spinner"></div>
        <span>Loading diff...</span>
      </div>
    {:else if !diffTarget}
      <div class="empty-state">
        <span class="empty-hint">Select a revision to view changes</span>
        <span class="empty-subhint">Use <kbd>j</kbd>/<kbd>k</kbd> to navigate, <kbd>Enter</kbd> to select</span>
      </div>
    {:else if renderFiles.length === 0 && changedFiles.length === 0 && conflictOnlyFiles.length === 0}
      <div class="empty-state">
        <span class="empty-hint">No changes in this revision</span>
      </div>
    {:else if diffHidden}
      <div class="empty-state">
        <span class="empty-hint">Large diff — {parsedDiff.length} file{parsedDiff.length === 1 ? '' : 's'}, {totalDiffLines.toLocaleString()} lines</span>
        <span class="empty-subhint">Rendering is skipped above {HIDE_DIFF_TOTAL_LINES.toLocaleString()} lines to keep navigation responsive.</span>
        <button class="btn" onclick={() => forceShowLargeDiff = true}>Show anyway</button>
      </div>
    {:else}
      <div class="diff-content">
        {#each renderFiles as file (file.filePath)}
          {@const filePath = file.filePath}
          <!-- Not in the diff: no context to expand, nothing to restore, no real hunks to
               review. Opens the editor only through the resolve fallback. -->
          {@const conflictOnly = isConflictOnly(filePath)}
          <!-- Its path is no file's until the file list settles it. -->
          {@const canMutate = canMutateFiles && !file.pathUnclear}
          {@const expanded = expandedByPath.get(filePath)}
          {@const effectiveFile = expanded?.file ?? file}
          <!-- N hunks → N+1 gaps; `file` = parsedDiff original (pre-merge) -->
          {@const allRevealed = (revealedGaps.get(filePath)?.size ?? 0) > file.hunks.length}
          <DiffFileView
            file={effectiveFile}
            fileStats={fileStatsMap.get(filePath)}
            conflictMarkerLen={conflictFetch.value.get(filePath)?.markerLen}
            isCollapsed={isFileCollapsed(file)}
            bodyDeferred={isBodyDeferred(filePath)}
            isExpanded={conflictOnly || allRevealed}
            gapMap={expanded?.gapMap}
            splitView={hunkReview ? false : splitView}
            hunkReview={conflictOnly ? null : hunkReview}
            {symbolHover}
            highlightedLines={highlights.byFile.get(filePath) ?? EMPTY_HL}
            wordDiffs={wordDiffs.byFile.get(filePath) ?? EMPTY_WD}
            ontoggle={toggleFile}
            onexpand={hunkReview ? undefined : expandGap}
            searchMatches={matchesByFile.get(filePath) ?? EMPTY_MATCHES}
            {currentMatchIdx}
            editing={fileActions.editingFiles.has(filePath)}
            editContent={fileActions.editFileContents.get(filePath)}
            editBusy={fileActions.editBusy.has(filePath)}
            onedit={canMutate && !conflictOnly ? fileActions.startEdit : undefined}
            onpreview={previewCommitId && !hunkReview ? fileActions.togglePreview : undefined}
            previewContent={fileActions.previewContents.get(filePath)}
            previewRevision={diffTarget?.kind === 'single' ? diffTarget.changeId : previewCommitId}
            imageRevision={previewCommitId}
            imageBaseRevision={imageBase.rev}
            imageBaseNote={imageBase.note}
            onmerge={canMutate ? startMerge : undefined}
            onresolveconflict={canMutate ? fileActions.quickResolve : undefined}
            ondiscard={canMutate && !conflictOnly ? fileActions.discardFile : undefined}
            onsavefile={fileActions.saveFile}
            oncanceledit={fileActions.cancelEdit}
            onlinecontext={openDiffLineContextMenu}
            {oncontextmenu}
            onopenfile={openInEditor}
            {onfilehistory}
            onopendoc={openDoc}
            oncompare={diffTarget?.kind === 'single' ? toggleCompare : undefined}
            annotationsForLine={diffTarget?.kind === 'single' ? annotations.forLine : undefined}
            annotationsForFile={diffTarget?.kind === 'single' ? annotations.forFile : undefined}
            annotationCount={annCountByPath.get(filePath) ?? 0}
            docCommentCount={docCommentCounts.get(filePath) ?? 0}
            vis={diffTarget?.kind === 'single' && !fileShowsSplit(filePath) ? vis : undefined}
            composer={composerInline && annBubble.lineContext?.filePath === filePath ? annotationComposer : undefined}
            draftLine={composerInline && annBubble.lineContext?.filePath === filePath ? { lineNum: annBubble.lineContext.lineNum, side: annBubble.lineContext.side } : null}
            onreviewresolve={(id, res) => annotations.resolveAs(id, res)}
            onreviewdelete={(id) => annotations.remove(id)}
            onannotationclick={diffTarget?.kind === 'single' ? (ln, content, e, ed, side) => handleAnnotationClick(filePath, ln, content, e, ed, side) : undefined}
            onreviewedtoggle={diffTarget?.kind === 'single' ? toggleReviewed : undefined}
          />
          {#if comparePickerPath === filePath && diffTarget?.kind === 'single'}
            <FileComparePicker
              bind:this={comparePicker}
              path={filePath}
              against={diffTarget.commitId}
              onclose={() => comparePickerPath = null}
            />
          {/if}
        {/each}
        {#each conflictOnlyFiles.filter(f => !isConflictOnly(f.path)) as cf (cf.path)}
          <div class="diff-file" data-file-path={cf.path}>
            <div class="conflict-file-header">
              <span class="file-type-badge badge-C">C</span>
              <span class="diff-file-path">{cf.path}</span>
              <span class="conflict-loading">Loading...</span>
            </div>
          </div>
        {/each}
        {#if diffTarget?.kind === 'single' && orphanedReviews.length > 0}
          <div class="orphan-row">
            <button class="orphan-toggle" onclick={() => orphansExpanded = !orphansExpanded}>
              {orphansExpanded ? '▾' : '▸'} {orphanedReviews.length} possibly addressed
            </button>
            {#if orphansExpanded}
              {#each orphanedReviews as r (r.id)}
                <div class="orphan-item">
                  <span class="ctx" title={anchorText(r)}>{anchorText(r)}</span>
                  <span>{r.body}</span>
                  <button class="btn btn-sm btn-danger" onclick={() => annotations.remove(r.id)} title="Delete">✕</button>
                </div>
              {/each}
            {/if}
          </div>
        {/if}
      </div>
    {/if}
  </div>
</div>

{#snippet annotationComposer()}
  <AnnotationBubble
    bind:this={commentBubble}
    inline
    bind:open={annBubble.open}
    bind:draft={annBubble.draft}
    editing={annBubble.editing}
    lineContext={annBubble.lineContext ?? undefined}
    onsave={saveAnnotation}
    onresolve={annBubble.editing ? resolveAnnotation : undefined}
    ondelete={annBubble.editing ? () => annotations.remove(annBubble.editing!.id) : undefined}
    onclose={() => { annBubble.editing = null; annBubble.lineContext = null }}
    confirmClose={confirmCloseAnnotation}
  />
{/snippet}

{#if !composerInline}
  <AnnotationBubble
    bind:this={commentBubble}
    bind:open={annBubble.open}
    bind:draft={annBubble.draft}
    x={annBubble.x}
    y={annBubble.y}
    editing={annBubble.editing}
    lineContext={annBubble.lineContext ?? undefined}
    onsave={saveAnnotation}
    onresolve={annBubble.editing ? resolveAnnotation : undefined}
    ondelete={annBubble.editing ? () => annotations.remove(annBubble.editing!.id) : undefined}
    onclose={() => { annBubble.editing = null; annBubble.lineContext = null }}
    confirmClose={confirmCloseAnnotation}
  />
{/if}

<style>
  /* NO transform/filter/will-change/contain on .panel — would trap the
     fixed-position AnnotationBubble (creates a new containing block). */
  .panel {
    display: flex;
    flex-direction: column;
    overflow: hidden;
  }

  .diff-panel {
    flex: 1;
    min-width: 0;
  }

  .header-change-id {
    color: var(--amber);
    text-transform: none;
    letter-spacing: normal;
    font-weight: 700;
  }

  /* Suppress transitions during revision switch to prevent j/k flapping.
     Fully :global() because skip-transitions is toggled via classList (not
     class: directive) so Svelte's compiler can't see it matches. */
  :global(.panel-content.skip-transitions .collapse-icon) {
    transition: none !important;
  }

  .panel-content {
    flex: 1;
    overflow-y: auto;
    overflow-x: hidden;
  }

  /* --- File list bar --- */
  .file-list-bar {
    display: flex;
    align-items: center;
    gap: 8px;
    padding: 6px 12px;
    background: var(--mantle);
    border-bottom: 1px solid var(--surface0);
    flex-shrink: 0;
    overflow: hidden;
    min-width: 0;
  }

  .file-list-label {
    color: var(--text-faint);
    font-size: var(--fs-xs);
    font-weight: 600;
    text-transform: uppercase;
    letter-spacing: 0.05em;
    flex-shrink: 0;
  }

  .total-stats {
    font-size: var(--fs-sm);
    font-weight: 600;
    flex-shrink: 0;
    display: flex;
    gap: 6px;
  }

  .total-stats .stat-add { color: var(--green); }
  .total-stats .stat-del { color: var(--red); }

  .file-tabs-wrapper {
    position: relative;
    flex: 1;
    min-width: 0;
  }

  .file-tabs-wrapper.has-overflow::after {
    content: '▾';
    position: absolute;
    bottom: 0;
    left: 50%;
    transform: translateX(-50%) translateY(50%);
    font-size: var(--fs-2xs);
    color: var(--subtext0);
    background: var(--surface0);
    padding: 0 6px;
    border-radius: 0 0 4px 4px;
    line-height: 14px;
    pointer-events: none;
    z-index: 1;
  }

  .file-tabs {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    max-height: 52px;
    overflow-y: auto;
    flex: 1;
  }

  .file-tab {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    background: transparent;
    color: var(--subtext0);
    border: none;
    border-bottom: 2px solid transparent;
    padding: 4px 10px;
    cursor: pointer;
    font-family: inherit;
    font-size: var(--fs-sm);
    white-space: nowrap;
    flex-shrink: 0;
    transition: all var(--anim-duration) var(--anim-ease);
  }

  .file-tab:hover {
    color: var(--text);
    background: var(--bg-hover);
  }

  .file-tab-active {
    color: var(--text);
    border-bottom-color: var(--amber);
  }

  .file-tab-active .file-tab-name {
    font-weight: 600;
  }

  .file-dot {
    width: 5px;
    height: 5px;
    border-radius: 50%;
    background: var(--subtext0);
    flex-shrink: 0;
  }

  .file-dot.dot-A { background: var(--green); }
  .file-dot.dot-D { background: var(--red); }
  .file-dot.dot-M { background: var(--amber); }
  .file-dot.dot-C { background: var(--red); }

  .file-tab-name {
    overflow: hidden;
    text-overflow: ellipsis;
  }

  .file-tab-stats {
    display: inline-flex;
    gap: 3px;
    font-size: var(--fs-xs);
    opacity: 0.7;
  }

  .file-tab-stats .stat-add { color: var(--green); }
  .file-tab-stats .stat-del { color: var(--red); }

  .conflict-count-label {
    color: var(--red);
    font-weight: 700;
    text-transform: none;
    letter-spacing: normal;
  }

  .conflict-file-header {
    display: flex;
    align-items: center;
    gap: 8px;
    padding: 8px 12px;
    background: var(--mantle);
    border-bottom: 1px solid var(--surface0);
    font-size: var(--fs-md);
    font-weight: 600;
  }

  .badge-C {
    font-size: var(--fs-xs);
    font-weight: 700;
    padding: 0 4px;
    border-radius: 3px;
    flex-shrink: 0;
    background: var(--badge-delete-bg);
    color: var(--red);
  }

  .conflict-loading {
    color: var(--overlay0);
    font-size: var(--fs-sm);
    font-weight: 400;
    font-style: italic;
    flex: 1;
  }

  /* --- Annotations summary bar --- */
  .annotations-bar {
    display: flex;
    align-items: center;
    gap: 8px;
    padding: 4px 12px;
    background: rgba(from var(--amber) r g b / 0.04);
    border-bottom: 1px solid var(--surface0);
    font-size: var(--fs-sm);
    flex-shrink: 0;
    position: relative;  /* anchor for ReviewJumpList dropdown */
  }
  .ann-nav { display: flex; align-items: center; }
  .ann-nav-btn, .ann-nav-count {
    background: none; border: 1px solid var(--surface2); color: var(--subtext0);
    padding: 1px 5px; cursor: pointer; font: inherit; line-height: 1.4;
  }
  .ann-nav-btn:first-child { border-radius: 3px 0 0 3px; border-right: none; }
  .ann-nav-btn:last-child { border-radius: 0 3px 3px 0; border-left: none; }
  .ann-nav-count { font-family: var(--font-mono); font-size: var(--fs-xs); min-width: 3.5em; text-align: center; }
  .ann-nav-btn:hover, .ann-nav-count:hover { background: var(--surface0); color: var(--text); }
  .ann-nav-count.active { background: var(--surface0); color: var(--text); }
  .reviewed-progress { color: var(--green); font-weight: 600; font-size: var(--fs-sm); }
  .sev-strip { display: flex; gap: 8px; flex: 1; align-items: center; }
  .sev-dot {
    background: none; border: none; padding: 0; cursor: pointer;
    font: 600 var(--fs-sm)/1 var(--font-mono);
  }
  .sev-dot:hover { text-decoration: underline; }
  .orphan-dot { color: var(--green); cursor: default; }
  .hidden-author-chip {
    background: var(--surface0); border: 1px solid var(--surface2);
    border-radius: 9px; padding: 1px 6px; font-size: var(--fs-xs);
    cursor: pointer; color: var(--subtext0);
  }
  .hidden-author-chip:hover { color: var(--text); }
  .orphan-row {
    padding: 6px 12px; border-top: 1px solid var(--surface0);
    font-size: var(--fs-sm); background: var(--mantle);
  }
  .orphan-toggle {
    background: none; border: none; padding: 0; cursor: pointer;
    color: var(--green); font: inherit;
  }
  .orphan-item {
    display: flex; align-items: baseline; gap: 8px; padding: 4px 0;
    border-top: 1px solid var(--surface0); font-size: var(--fs-xs);
  }
  .orphan-item .ctx { font-family: var(--font-mono); color: var(--subtext0); flex: 1; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }

  /* --- Diff toolbar --- */
  .diff-toolbar {
    display: flex;
    align-items: center;
    justify-content: space-between;
    padding: 4px 12px;
    background: var(--mantle);
    border-bottom: 1px solid var(--surface0);
    flex-shrink: 0;
  }

  .diff-toolbar-left {
    display: flex;
    align-items: center;
    gap: 4px;
  }
  .ann-hint {
    font-size: var(--fs-xs);
    color: var(--overlay0);
    padding: 1px 6px;
    user-select: none;
  }

  /* --- Search bar --- */
  .search-wrap {
    position: relative;
  }
  .search-bar {
    display: flex;
    align-items: center;
    gap: 6px;
    padding: 4px 12px;
    background: var(--mantle);
    border-bottom: 1px solid var(--surface0);
    flex-shrink: 0;
  }

  .search-input {
    flex: 1;
    background: var(--base);
    border: 1px solid var(--surface1);
    color: var(--text);
    padding: 3px 8px;
    border-radius: 3px;
    font-family: var(--font-mono);
    font-size: var(--fs-md);
    outline: none;
  }

  .search-input:focus {
    border-color: var(--amber);
  }

  .search-count {
    font-size: var(--fs-sm);
    color: var(--subtext0);
    white-space: nowrap;
    min-width: 60px;
    text-align: center;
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

  .empty-hint {
    color: var(--overlay0);
    font-size: var(--fs-lg);
  }

  .empty-subhint {
    color: var(--surface1);
    font-size: var(--fs-md);
  }

  .empty-subhint kbd {
    background: var(--surface0);
    padding: 1px 4px;
    border-radius: 3px;
    font-family: inherit;
    font-size: var(--fs-sm);
    border: 1px solid var(--surface1);
    color: var(--overlay0);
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

  .edit-error-banner {
    flex-shrink: 0;
    display: flex;
    gap: 8px;
    max-height: 30%; /* the rest is for the file it is about */
    padding: 6px 12px;
    background: var(--bg-error);
    border-bottom: 1px solid var(--red);
    color: var(--red);
    font-size: var(--fs-md);
    font-weight: 600;
  }
  .edit-error-text {
    flex: 1;
    min-width: 0;
    overflow-y: auto;
    overflow-wrap: anywhere;
  }
  /* Scoped `color: inherit` out-specifies theme.css's .close-btn:hover, so the
     hover state is restated here (same as MessageBar's .dismiss). */
  .edit-error-dismiss { align-self: flex-start; color: inherit; }
  .edit-error-dismiss:hover { color: var(--text); }
</style>
