<script lang="ts">
  import { newSideAddedLines, type DiffFile, type DiffHunk, type DiffLine } from './diff-parser'
  import { showsSplit, toSplitView, type SplitLine } from './split-view'
  import type { WordSpan } from './word-diff'
  import { api, FILE_LEVEL, FILE_TYPE_LABELS, IMAGE_RE, type FileChange, type DiffSide } from './api'
  import { anchorText, isReviewedReview, SEVERITY_RANK, type PlacedReview, type Resolution } from './review'
  import type { CommentVisibility } from './comment-visibility.svelte'
  import { findFileConflicts } from './conflict-parser'
  import { hunkKey, fileSelectionState, type SelectionState } from './hunk-apply'
  import type { SearchMatch } from './DiffPanel.svelte'
  import type { ContextMenuItem, ContextMenuHandler } from './ContextMenu.svelte'
  // import type: erased at build — keeps editorRef typed without bundling CM6.
  import type FileEditor from './FileEditor.svelte'
  import { escapeHtml, markChanged } from './highlighter'
  import { detectLanguage } from './languages'
  import { symbolTarget, type SymbolHover } from './symbol-hover.svelte'
  import ImageDiff from './ImageDiff.svelte'

  interface Props {
    file: DiffFile
    fileStats: FileChange | undefined
    /** jj's conflict-marker width, taken over the whole file at this revision
     *  (conflict-markers.ts fileMarkerLen). undefined = not known: the width
     *  comes from the lines in view, which may hold only a lookalike when the
     *  real markers lie outside every hunk (findFileConflicts). */
    conflictMarkerLen?: number
    isCollapsed: boolean
    /** True = body not yet mounted: render an estimated-height placeholder
     *  instead of the line DOM (header, file-level notes, and the composer
     *  still render). The parent guarantees previewing/editing files are
     *  never deferred; DiffPanel's revealFile/IntersectionObserver flips this
     *  back as files approach the viewport or are jumped to. */
    bodyDeferred?: boolean
    isExpanded: boolean
    /** Maps effective (post-merge) gap index → original gap index. Undefined =
     *  identity (no gaps revealed yet). See context-expand.ts. */
    gapMap?: number[]
    splitView: boolean
    highlightedLines: Map<string, string>
    wordDiffs: Map<string, Map<number, WordSpan[]>>
    /** undefined = a read-only host that never collapses: the header is not a button. */
    ontoggle?: (path: string) => void
    /** gapIdx: which gap to reveal (original-diff index via gapMap). -1 = all.
     *  undefined = this host can't expand: no expand controls. */
    onexpand?: (path: string, gapIdx: number) => void
    onmerge?: (file: string) => void
    /** One-click whole-file resolve to ours/theirs (no 3-pane editor). Gated to
     *  single-revision, mutable targets by the parent (same as onmerge). */
    onresolveconflict?: (file: string, side: 'ours' | 'theirs') => void
    searchMatches?: { item: SearchMatch; index: number }[]
    currentMatchIdx?: number
    editing?: boolean
    editContent?: string
    editBusy?: boolean
    onedit?: (path: string) => void
    /** Toggle markdown preview. undefined = disabled (multi-rev mode). Gated
     *  on .md extension at the render site. */
    onpreview?: (path: string) => void
    previewContent?: string
    /** Commit id for image-src resolution in markdown preview. */
    previewRevision?: string
    /** Revision whose bytes are the "after" side of a binary-image diff
     *  (commit_id — immutable-cached by /api/file-raw, and a snapshot mints a
     *  new one so the view re-keys). undefined = no automatic image view →
     *  the plain binary placeholder. */
    imageRevision?: string
    /** Revision for the "before" side (the parent commit_id; DiffPanel falls
     *  back to `<commit_id>-` / `roots(revset)-`). undefined = no single
     *  previous version to compare against → after-only. */
    imageBaseRevision?: string
    /** Why there is no before side, when the parent knows up front (merge
     *  commit) — shown by ImageDiff instead of inferring from a 404. */
    imageBaseNote?: string
    ondiscard?: (path: string, sourcePath?: string) => void
    onsavefile?: (path: string, content: string, written: () => boolean) => void
    oncanceledit?: (path: string) => void
    onlinecontext?: (e: MouseEvent, info: DiffLineInfo) => void
    /** File-header context menu. Items built here (component owns filePath/
     *  isCollapsed/isExpanded/fileStats); parent supplies only the singleton
     *  renderer. Distinct from onlinecontext (different signature — raw event
     *  + domain data, parent builds items). */
    oncontextmenu?: ContextMenuHandler
    /** Open in $EDITOR. undefined = disabled (SSH mode). */
    onopenfile?: (path: string, line?: number) => void
    onfilehistory?: (path: string) => void
    onopendoc?: (path: string) => void
    oncompare?: (path: string) => void
    /** Lookup annotations for a line. Called per-line during render — MUST be
     *  O(1) (backed by a Map, not a filter). Stable reference (the store's
     *  forLine method directly) — a fresh closure per render would defeat
     *  MarkdownPreview's gutterRows $derived short-circuit. */
    annotationsForLine?: (filePath: string, lineNum: number, side?: DiffSide) => readonly PlacedReview[]
    /** File-level (lineNum=0) annotations. Separate from forLine so the
     *  FILE_LEVEL sentinel never reaches per-line render paths. */
    annotationsForFile?: (filePath: string) => readonly PlacedReview[]
    /** Count of line-level annotations on this file (excluding the reviewed
     *  marker) — drives the header chip. */
    annotationCount?: number
    docCommentCount?: number
    /** Tri-state visibility + per-thread overrides. undefined = bubbles only
     *  (multi-rev mode, a file shown split) — inline rows gated on this. */
    vis?: CommentVisibility
    /** CommentCard intent callbacks — DiffPanel wires these to the store. */
    onreviewresolve?: (id: string, r: Resolution) => void
    onreviewdelete?: (id: string) => void
    /** Inline create/edit composer (AnnotationBubble inline) rendered below
     *  `draftLine`. DiffPanel passes both only when annBubble.open, the filePath
     *  matches and this view can show that line (canHostInline); undefined =
     *  popup fallback. */
    composer?: import('svelte').Snippet
    draftLine?: { lineNum: number; side: DiffSide } | null
    /** Click handler for the annotation gutter badge / Alt+click quick-add.
     *  Receives the line number on `side`, the line's raw content (without
     *  diff prefix), and the click event (for positioning the bubble).
     *  lineNum=0 (FILE_LEVEL) for file-level comments via Alt+click on header.
     *  `editingId` set when a specific annotation was clicked so the bubble
     *  edits THAT one, not first-match. */
    onannotationclick?: (lineNum: number, lineContent: string, e: MouseEvent, editingId?: string, side?: DiffSide) => void
    /** Toggle the file's "reviewed" marker (GitHub-style viewed checkbox).
     *  undefined = checkbox hidden (multi-rev mode). */
    onreviewedtoggle?: (filePath: string, next: boolean) => void
    /** Hunk-level review. When non-null: hunk headers grow checkboxes,
     *  rejected hunks dim to 0.4 (the dimming IS the preview — dimmed =
     *  what moves to the child commit), cursor hunk gets amber ring +
     *  scrollIntoView, file header shows tri-state ◐/●/○. onexpand is
     *  already undefined in this mode (DiffPanel gates it — context
     *  expansion merges adjacent hunks → invalidates keys). */
    hunkReview?: HunkReviewState | null
    symbolHover?: SymbolHover
  }

  export interface HunkReviewState {
    selected: ReadonlySet<string>
    cursor: { path: string; idx: number } | null
    toggle: (path: string, idx: number) => void
    toggleFile: (path: string) => void
  }

  export interface DiffLineInfo {
    filePath: string
    /** `side` defaults to `'new'` when omitted (unified, split-right). Split-LEFT
     *  rows are old-side — downstream consumers that assume new-side (open-in-
     *  editor jump line, annotation `side: 'new'` default) need this to anchor
     *  correctly. */
    lines: { lineNum: number | null, content: string, side?: DiffSide }[]
  }

  let { file, fileStats, conflictMarkerLen, isCollapsed, bodyDeferred = false, isExpanded, gapMap, splitView, highlightedLines, wordDiffs, ontoggle, onexpand, onmerge, onresolveconflict, searchMatches = [], currentMatchIdx = 0, editing = false, editContent, editBusy = false, onedit, onpreview, previewContent, previewRevision, imageRevision, imageBaseRevision, imageBaseNote, ondiscard, onsavefile, oncanceledit, onlinecontext, oncontextmenu, onopenfile, onfilehistory, onopendoc, oncompare, annotationsForLine, annotationsForFile, annotationCount = 0, docCommentCount = 0, vis, onreviewresolve, onreviewdelete, composer, draftLine, onannotationclick, onreviewedtoggle, hunkReview = null, symbolHover }: Props = $props()

  const lang = $derived(detectLanguage(file.filePath))
  function handleSymbolMove(e: PointerEvent) {
    if (!symbolHover) return
    // Cmd/Ctrl-gate: per-hunk highlighting loses parser context (a /** opener
    // outside the hunk window → comment body parsed as code → every word gets
    // tok-variableName → data-sym). Requiring the modifier matches IDE
    // convention and makes the false-positive class unreachable in normal use.
    if (!(e.metaKey || e.ctrlKey)) { symbolHover.leave(); return }
    const el = symbolTarget(e)
    if (el) symbolHover.enter(el, lang)
    else symbolHover.leave()
  }

  // Translate effective (rendered) gap index → original. When no gaps are
  // revealed, gapMap is undefined → identity. After revealing, hunks merge so
  // rendered indices shift; gapMap from expandGaps() tracks the mapping.
  const origGap = (i: number) => gapMap?.[i] ?? i

  // ── Hunk review derived state ────────────────────────────────────────────
  let reviewFileState: SelectionState | null = $derived(
    hunkReview ? fileSelectionState(file, hunkReview.selected) : null
  )
  const REVIEW_GLYPH = { all: '●', none: '○', some: '◐' } as const

  // Cursor scrollIntoView — only fires when cursor lands on THIS file.
  // `block: 'nearest'` keeps visible hunks from jumping; `data-hunk` queried
  // because the hunk header element is deep in the unified-view each.
  let fileEl: HTMLElement | undefined = $state(undefined)
  $effect(() => {
    // bodyDeferred + isCollapsed deps: when the cursor first lands on a
    // deferred OR auto-collapsed file, the parent reveals it in the SAME
    // flush our first run happens in (no [data-hunk] DOM yet) — re-running
    // when the body actually appears is what makes that first move scroll.
    void bodyDeferred
    void isCollapsed
    if (!hunkReview?.cursor || hunkReview.cursor.path !== filePath) return
    const idx = hunkReview.cursor.idx
    fileEl?.querySelector(`[data-hunk="${idx}"]`)
      ?.scrollIntoView({ block: 'nearest', behavior: 'smooth' })
  })

  let editorRef: FileEditor | undefined = $state(undefined)
  const save = (content: string) => onsavefile?.(filePath, content, () => editorRef?.saved(content) ?? true)

  // Compute hunk line ranges (1-based) for the "new" side, used by FileEditor for folding
  let changedRanges = $derived(
    file.hunks.filter(h => h.newCount > 0).map(h => ({ fromLine: h.newStart, toLine: h.newStart + h.newCount - 1 }))
  )

  let filePath = $derived(file.filePath)
  // Header-only: the old path of a rename. Display, never identity.
  let renameFrom = $derived(file.sourcePath && file.sourcePath !== filePath ? file.sourcePath : undefined)

  // File-level annotations (lineNum=0). The reviewed MARKER (severity=reviewed
  // + empty body) is the checkbox state; everything else renders inline below.
  let fileAnns = $derived(annotationsForFile?.(filePath) ?? [])
  let reviewed = $derived(fileAnns.some(isReviewedReview))
  let fileNotes = $derived(fileAnns.filter(r => !isReviewedReview(r)))

  function reviewsAt(annOld: number | null, annNew: number | null): readonly PlacedReview[] {
    if (!annotationsForLine) return []
    const o = annOld ? annotationsForLine(filePath, annOld, 'old') : []
    const n = annNew ? annotationsForLine(filePath, annNew, 'new') : []
    return o.length || n.length ? [...o, ...n] : n
  }
  /** Worst-first open review for bubble color/count; falls back to first. */
  function worstOpen(anns: readonly PlacedReview[]): PlacedReview {
    const open = anns.filter(r => !r.resolution)
    const pool = open.length ? open : anns
    return pool.reduce((a, b) =>
      SEVERITY_RANK[a.severity ?? 'nitpick'] <= SEVERITY_RANK[b.severity ?? 'nitpick'] ? a : b)
  }
  let isConflict = $derived(fileStats?.conflict ?? false)
  let isMarkdown = $derived(/\.md$/i.test(filePath))
  let isExcalidraw = $derived(/\.excalidraw$/i.test(filePath))
  let isImage = $derived(IMAGE_RE.test(filePath))
  // Image with no text body to diff: a binary image (png/jpg… — `Binary files
  // … differ`, 0 hunks) OR a pure rename, which `jj diff --git` emits as ONLY
  // `rename from/to` lines — no Binary marker, so isBinary is false and the
  // hunk-less body used to render empty. A binary rename-with-edits arrives
  // as R + `rename from` + the Binary marker → the isBinary arm, before side
  // at sourcePath. A copy jj reports with no hunks (C — an unchanged copy of
  // a file the commit edits; jj 0.40–0.48 detect copies of text only, so an
  // SVG, never a PNG) is the same shape as a pure rename. Drives both the
  // ImageDiff body and hiding the text-only header actions (Preview/Edit).
  let imageOnly = $derived(isImage && file.hunks.length === 0
    && (file.isBinary || fileStats?.type === 'R' || fileStats?.type === 'C'))
  // Sources wait for fileStats: diff and file-list load independently, and
  // guessing "both sides" in the undefined window would fire a doomed parent
  // fetch for an Added image (wasted jj subprocess + a flash of the
  // unavailable note) before remounting with the right shape. Added has no
  // before, Deleted no after; R reads the before side at the parser's
  // sourcePath and C at its copySource, the file jj diffs the copy against.
  // A side that still 404s is dropped by ImageDiff's onerror.
  let imageAfterSrc = $derived(
    fileStats && fileStats.type !== 'D' && imageRevision ? api.fileRawUrl(imageRevision, filePath) : undefined)
  let imageBeforeSrc = $derived(
    fileStats && fileStats.type !== 'A' && imageBaseRevision ? api.fileRawUrl(imageBaseRevision, file.sourcePath ?? file.copySource ?? filePath) : undefined)
  // Tri-state: 'pending' = image context provided but stats not loaded yet
  // (render nothing — not the binary placeholder, which would flash).
  let imageDiffState = $derived(
    !imageOnly || !(imageRevision || imageBaseRevision) ? 'off'
    : !fileStats ? 'pending'
    : imageAfterSrc || imageBeforeSrc ? 'on' : 'off')

  // Gutter marks for the markdown preview. Gated on previewContent so the
  // hunk walk doesn't run on every render of the (much hotter) source view.
  let addedLines = $derived(previewContent !== undefined ? newSideAddedLines(file.hunks) : undefined)

  // Estimated body height (18px rows + ~24px hunk headers): used both for
  // the content-visibility hint below and as the deferred-mount placeholder
  // height, so the two never disagree about how much scroll space a
  // not-yet-painted/not-yet-mounted body claims.
  let bodyEstPx = $derived.by(() => {
    let lines = 0
    for (const h of file.hunks) lines += h.lines.length
    return lines * 18 + file.hunks.length * 24
  })
  // content-visibility height hint: realistic per-file estimate instead of
  // the flat 200px CSS fallback. The `auto` keyword still lets the browser
  // remember the real height after first paint (split view and soft-wrap
  // drift self-correct). Suppressed for collapsed/preview/editing/binary
  // states where the body is tiny or unknown — a 90,000px hint against a
  // ~30px collapsed header would be worse than the 200px default.
  let intrinsicSize = $derived(
    isCollapsed || editing || file.isBinary || previewContent !== undefined
      ? null
      : `auto ${bodyEstPx + 40}px`
  )

  // Hidden context exists if there are lines before the first hunk or between
  // hunks. We can't know trailing lines (no total-line-count in diff headers)
  // so "rest of file" expand is approximated by showing the button whenever
  // ANY leading/between gap exists — the user clicks once, gets everything.
  // Previous gate was `hunks.length > 1` which hid the button entirely for
  // single-hunk-mid-file diffs (the common case).
  let hasHiddenContext = $derived.by(() => {
    if (file.hunks.length === 0) return false
    if (file.hunks[0].newStart > 1) return true
    for (let i = 1; i < file.hunks.length; i++) {
      const prev = file.hunks[i - 1]
      if (file.hunks[i].newStart > prev.newStart + prev.newCount) return true
    }
    return false
  })

  // Truncate long side labels for tab text. Full label goes in title attribute.
  function truncate(s: string, n = 28): string {
    return s.length > n ? s.slice(0, n - 1) + '…' : s
  }

  // Side badge letters: A, B, C... Creates spatial correspondence between
  // buttons ("Keep A") and section tabs ("[A] commit description").
  // Commit messages are opaque — the letter is what the user actually tracks.
  const SIDE_LETTERS = 'ABCDEFGH'
  function sideLetter(idx: number): string {
    return SIDE_LETTERS[idx] ?? String(idx + 1)
  }

  function computeLineNumbers(hunk: DiffHunk): { old: number | null; new: number | null }[] {
    let oldLine = hunk.oldStart
    let newLine = hunk.newStart
    return hunk.lines.map(line => {
      if (line.type === 'context') return { old: oldLine++, new: newLine++ }
      if (line.type === 'remove') return { old: oldLine++, new: null }
      if (line.type === 'add') return { old: null, new: newLine++ }
      return { old: null, new: null }
    })
  }

  function computeSplitLineNumbers(hunks: DiffHunk[], splitLines: SplitLine[]): { oldLeft: number | null; newRight: number | null }[] {
    const hunkOld = hunks.map(h => h.oldStart)
    const hunkNew = hunks.map(h => h.newStart)
    return splitLines.map(sl => {
      let oldLeft: number | null = null
      let newRight: number | null = null
      if (sl.left && sl.left.line.type !== 'header') {
        const hi = sl.left.hunkIdx
        if (sl.left.line.type === 'remove' || sl.left.line.type === 'context') {
          oldLeft = hunkOld[hi]++
        }
      }
      if (sl.right && sl.right.line.type !== 'header') {
        const hi = sl.right.hunkIdx
        if (sl.right.line.type === 'add' || sl.right.line.type === 'context') {
          newRight = hunkNew[hi]++
        }
      }
      return { oldLeft, newRight }
    })
  }

  // The FileEditor lives in the split branch, so an open editor IS split: no view
  // setting — this window's, another window's, review mode — can unmount it.
  // Otherwise conflicted files force unified: split makes no sense when all lines
  // are additions.
  let effectiveSplit = $derived(showsSplit({ splitView, editing, conflict: isConflict }))

  // Split-grid selection latch (issue #41). Pair-order DOM interleaves the
  // two sides, so a native drag-select would sweep both; mousedown records
  // the side the gesture started on and CSS makes the other side
  // user-select:none. One write per mousedown — no per-row listeners.
  let selectSide: 'left' | 'right' | undefined = $state(undefined)
  function latchSelectSide(e: MouseEvent) {
    const cell = (e.target as Element).closest('.split-left, .split-right')
    if (cell) selectSide = cell.classList.contains('split-left') ? 'left' : 'right'
  }

  // Memoized split-view data — depends only on file.hunks, not on
  // highlightedLines/wordDiffs which update frequently during rendering
  let splitLines = $derived(effectiveSplit ? toSplitView(file.hunks) : [])
  let splitNums = $derived(effectiveSplit ? computeSplitLineNumbers(file.hunks, splitLines) : [])

  // Memoized unified-view line numbers — keyed by hunk index
  let lineNumsByHunk = $derived(
    effectiveSplit ? [] : file.hunks.map(h => computeLineNumbers(h))
  )

  // Memoize hunk header parsing — only re-runs when file.hunks changes
  let parsedHunkHeaders = $derived(
    file.hunks.map(h => parseHunkHeader(h.header))
  )

  interface ConflictLineMeta {
    cssClass: string
    isRegionStart?: boolean
    isRegionEnd?: boolean
    sideLabel?: string       // what choosing this side KEEPS (the "to" commit for diff sides)
    sideIndex?: number       // 0-based side index within the conflict region
    regionLabel?: string     // e.g. "Conflict 1 of 3"
  }

  interface LineMatch { startCol: number; endCol: number; globalIndex: number }

  // Pre-build per-line search match lookup for O(1) access in the render loop.
  // searchMatches is already filtered to this file by the parent; each entry
  // carries its global index so we can check "is this the current match?"
  // globalIndex (not isCurrent) stored: Map is stable across Enter presses —
  // only the 2 lines containing old-current and new-current re-render.
  let lineMatchMap = $derived.by(() => {
    if (searchMatches.length === 0) return new Map<string, LineMatch[]>()
    const map = new Map<string, LineMatch[]>()
    for (const { item: m, index } of searchMatches) {
      const key = `${m.hunkIdx}:${m.lineIdx}`
      const list = map.get(key) ?? []
      list.push({ startCol: m.startCol, endCol: m.endCol, globalIndex: index })
      map.set(key, list)
    }
    return map
  })

  // Determine inner diff type within a %%%%%%% conflict region.
  // Inside conflict-diff-line, the second character (+/-) indicates the change direction.
  function conflictInnerType(meta: ConflictLineMeta | undefined, content: string): 'remove' | 'add' | 'context' | null {
    if (!meta || meta.cssClass !== 'conflict-diff-line') return null
    const ch = content[1]
    if (ch === '-') return 'remove'
    if (ch === '+') return 'add'
    return 'context'
  }

  // Extract display prefix character for the line gutter
  function getDisplayPrefix(isMarker: boolean, innerType: string | null, inConflict: boolean, content: string): string {
    if (isMarker) return ''
    if (innerType === 'remove') return '-'
    if (innerType === 'add') return '+'
    if (inConflict) return ' ' // no prefix for conflict content lines — but its column (review bubble, alignment)
    return content[0] // +/-/space
  }

  // Parse hunk header: "@@ -old,count +new,count @@ optional function context"
  function parseHunkHeader(header: string): { range: string; context: string } {
    const m = header.match(/^@@\s+(-\d+(?:,\d+)?)\s+(\+\d+(?:,\d+)?)\s+@@(.*)$/)
    if (!m) return { range: header, context: '' }
    return { range: `${m[1]} ${m[2]}`, context: m[3].trim() }
  }

  // Extract line number + text content from a .diff-line DOM element.
  // Unified has [old, new] spans — take new-side unconditionally; remove
  // lines yield null (they don't exist in the current file, so copy-ref
  // and open-in-editor correctly skip them). Split has one span; the LEFT
  // column's span is the OLD-side number (caller passes `isOldSide`).
  const MODE_NAMES: Record<string, string> = { '100644': 'file', '100755': 'executable file', '120000': 'symlink', '160000': 'submodule' }
  const modeText = (mode: string) => `${MODE_NAMES[mode] ?? 'mode'} ${mode}`

  function extractLineFromDom(el: Element, isOldSide: boolean): { lineNum: number | null, content: string, side: DiffSide } {
    const spans = el.querySelectorAll('.line-num')
    // Unified [old, new] → spans[1] (new); split-left [old] → spans[0] (old);
    // split-right [new] → spans[0] (new). isOldSide picks the correct cell.
    const t = spans[isOldSide ? 0 : spans.length - 1]?.textContent?.trim()
    const lineNum = t ? parseInt(t, 10) : null
    let content = ''
    for (const child of el.childNodes) {
      // Exclude every chrome element rendered as a direct sibling of the line
      // text — line numbers, the +/-/␣ prefix, AND the review-bubble badge
      // (its textContent is the annotation count when ≥2; without this guard
      // Copy-reference yields e.g. "2foo bar"). Anything new added to the
      // gutter snippet must be excluded here too.
      if (child instanceof Element && (child.classList.contains('line-num') || child.classList.contains('diff-prefix') || child.classList.contains('review-bubble'))) continue
      content += child.textContent ?? ''
    }
    return { lineNum, content, side: isOldSide ? 'old' : 'new' }
  }

  /** Side-resolution shared by every per-line interaction (Alt+click,
   *  right-click context menu). Prefers new-side; falls back to old-side so
   *  pure-remove lines (and split-LEFT clicks) anchor to the old column.
   *  TRUTHY checks, not `!= null` — `0`/FILE_LEVEL is the file-level sentinel
   *  reserved for the header path; split-view deleted-file rows carry it on
   *  one side and must NOT yield a per-line anchor (feedback_sentinel_collision).
   *  Any new entry point that turns annOld/annNew into `(line, side)` must
   *  call this so the sentinel handling stays uniform. */
  function pickAnnotationSide(annOld: number | null, annNew: number | null): [number | null, DiffSide] {
    return annNew ? [annNew, 'new'] : annOld ? [annOld, 'old'] : [null, 'new']
  }

  /** Alt+click on any diff line → quick-annotate (mirrors markdown preview's wireAnnotations). */
  function handleAltClick(e: MouseEvent, annOld: number | null, annNew: number | null, rawContent: string): void {
    if (!e.altKey || !onannotationclick) return
    const [line, side] = pickAnnotationSide(annOld, annNew)
    if (!line) return
    e.preventDefault()
    onannotationclick(line, rawContent, e, undefined, side)
  }

  function handleLineContextMenu(e: MouseEvent, line: DiffLine, annOld: number | null, annNew: number | null): void {
    if (!onlinecontext) return
    e.preventDefault()

    // Detect native text selection spanning multiple diff lines
    const selection = window.getSelection()
    const fileEl = (e.currentTarget as HTMLElement).closest('.diff-file')
    let lines: { lineNum: number | null, content: string, side?: DiffSide }[] = []

    if (selection && !selection.isCollapsed && fileEl) {
      // Split grid interleaves old/new cells in DOM order, so a range that
      // starts on one side also "intersects" every other-side cell between
      // its endpoints (they're user-select:none via the side latch, but
      // Blink still keeps one contiguous Range over them). Keep only cells
      // on the side the selection started on. Unified: anchorSide = null.
      const anchorEl = selection.anchorNode instanceof Element ? selection.anchorNode : selection.anchorNode?.parentElement
      const anchorSide = anchorEl?.closest('.split-left, .split-right') ?? null
      const anchorIsLeft = anchorSide?.classList.contains('split-left')
      // All ranges, not just the first: Gecko splits a selection around
      // user-select:none nodes into one Range per selectable run.
      const ranges = Array.from({ length: selection.rangeCount }, (_, i) => selection.getRangeAt(i))
      for (const el of fileEl.querySelectorAll('.diff-line:not(.conflict-marker-line):not(.diff-empty)')) {
        // Split-LEFT rows carry old-side line numbers; everything else is new-side.
        const isLeft = !!el.closest('.split-left')
        if (anchorSide && isLeft !== anchorIsLeft) continue
        if (ranges.some(r => r.intersectsNode(el))) lines.push(extractLineFromDom(el, isLeft))
      }
    }

    // Fallback: single right-clicked line. annOld/annNew are passed explicitly
    // by the diffLine snippet — unified=[old,new], split-left=[old,null],
    // split-right=[null,new] — so the OLD-side number from a split-LEFT click
    // isn't silently treated as new-side downstream. Same pickAnnotationSide
    // call as handleAltClick keeps sentinel handling and side preference
    // uniform across both per-line gestures.
    if (lines.length === 0) {
      const [lineNum, side] = pickAnnotationSide(annOld, annNew)
      lines = [{ lineNum, content: line.content.replace(/^[-+ ]/, ''), side }]
    }

    onlinecontext(e, { filePath, lines })
  }

  function handleFileHeaderContextMenu(e: MouseEvent): void {
    if (!oncontextmenu) return
    e.preventDefault()
    e.stopPropagation()

    // Require fileStats known — the conflict-only DiffFileView mount path in
    // DiffPanel passes fileStats=cf (always present), but future callers might
    // not. undefined !== 'D' is true, which would enable open on deleted files.
    const canOpen = !!(onopenfile && fileStats && fileStats.type !== 'D' && !file.pathUnclear)
    const items: ContextMenuItem[] = [
      { label: 'Copy path', action: () => navigator.clipboard.writeText(filePath) },
      canOpen
        ? { label: 'Open in editor', action: () => onopenfile!(filePath) }
        : { label: onopenfile ? 'Open in editor' : 'Open in editor (not configured)', disabled: true },
      ...(onfilehistory ? [{ label: 'View history', action: () => onfilehistory(filePath) }] : []),
      ...(onopendoc && isMarkdown && !file.pathUnclear ? [{ label: 'Open as document', action: () => onopendoc(filePath) }] : []),
      ...(oncompare ? [{ label: 'Compare to…', action: () => oncompare(filePath) }] : []),
      ...(onreviewedtoggle ? [{ label: reviewed ? 'Unmark reviewed' : 'Mark as reviewed', action: () => onreviewedtoggle(filePath, !reviewed) }] : []),
      ...(onannotationclick ? [{ label: 'Add file comment…', action: () => onannotationclick(FILE_LEVEL, '', e) }] : []),
      { separator: true },
    ]
    if (!isExpanded && onexpand) {
      items.push({ label: 'Expand full context', action: () => onexpand(filePath, -1) })
    }
    if (ontoggle) items.push({ label: isCollapsed ? 'Expand' : 'Collapse', action: () => ontoggle(filePath) })
    if (ondiscard) {
      items.push(
        { separator: true },
        { label: 'Discard changes', danger: true, action: () => ondiscard!(filePath, file.sourcePath) },
      )
    }
    oncontextmenu(items, e.clientX, e.clientY)
  }

  /** `skip`: characters of the searched text (the line after its diff marker)
   *  that `text` leaves out — the inner +/-/space of a line in a conflict's
   *  diff section, which the row shows as its prefix. */
  function highlightSearchInText(text: string, matches: LineMatch[], currentIdx: number, skip = 0): string {
    const sorted = [...matches].sort((a, b) => a.startCol - b.startCol)
    let result = ''
    let pos = 0
    for (const m of sorted) {
      const start = Math.max(pos, m.startCol - skip), end = m.endCol - skip
      if (end <= start) continue
      result += escapeHtml(text.slice(pos, start))
      const cls = m.globalIndex === currentIdx ? 'search-match search-match-current' : 'search-match'
      result += `<mark class="${cls}">${escapeHtml(text.slice(start, end))}</mark>`
      pos = end
    }
    result += escapeHtml(text.slice(pos))
    return result
  }

  // Pre-build a Map<hunkIdx, Map<lineIdx, ConflictLineMeta>> for O(1) conflict styling lookups.
  // Only computed when the file has conflicts.
  let conflictData = $derived.by(() => {
    if (!isConflict) return null
    const lineMeta = new Map<number, Map<number, ConflictLineMeta>>()
    let totalConflicts = 0
    const hunkRegions = findFileConflicts(file.hunks, conflictMarkerLen)
    for (let hunkIdx = 0; hunkIdx < file.hunks.length; hunkIdx++) {
      const regions = hunkRegions[hunkIdx]
      if (regions.length === 0) continue
      totalConflicts += regions.length
      const metaMap = new Map<number, ConflictLineMeta>()
      for (const region of regions) {
        metaMap.set(region.startIdx, {
          cssClass: 'conflict-boundary', isRegionStart: true, regionLabel: region.label,
        })
        metaMap.set(region.endIdx, {
          cssClass: 'conflict-boundary', isRegionEnd: true, regionLabel: region.label,
        })
        for (let sideIdx = 0; sideIdx < region.sides.length; sideIdx++) {
          const side = region.sides[sideIdx]
          const isDiff = side.type === 'diff'
          const label = side.label || (isDiff ? 'changes' : 'content')
          // Side header (%%%%%%% or +++++++). Label is what you KEEP if you
          // pick this side — for diff sides that's the "to" commit.
          metaMap.set(side.startIdx, {
            cssClass: isDiff ? 'conflict-diff-marker' : 'conflict-snap-marker',
            sideLabel: label, sideIndex: sideIdx,
          })
          const lineClass = isDiff ? 'conflict-diff-line' : 'conflict-snap-line'
          for (let i = side.startIdx + 1; i <= side.endIdx; i++) {
            const lineContent = file.hunks[hunkIdx].lines[i]?.content ?? ''
            // \\\\\\\ sub-marker lines: hide them (no sideLabel → no tab).
            // They're metadata already absorbed into the parent side's label.
            if (isDiff && /^\+\\{7,}\s/.test(lineContent)) {
              metaMap.set(i, { cssClass: 'conflict-diff-marker', sideIndex: sideIdx })
            } else {
              metaMap.set(i, { cssClass: lineClass, sideIndex: sideIdx })
            }
          }
        }
      }
      lineMeta.set(hunkIdx, metaMap)
    }
    return { lineMeta, totalConflicts }
  })
</script>

{#snippet gutter(lineNumbers: (number | null)[], rawContent: string, annOld: number | null, annNew: number | null)}
  {@const anns = reviewsAt(annOld, annNew)}
  {#each lineNumbers as n}<span class="line-num">{n ?? ''}</span>{/each}{#if anns.length > 0}<!--
  -->{@const top = worstOpen(anns)}{@const allResolved = anns.every(r => !!r.resolution)}<button
        class="review-bubble severity-{top.severity ?? 'nitpick'}"
        class:resolved={allResolved}
        class:orphaned={top.orphaned}
        data-review-id={top.id}
        onclick={(e) => {
          e.stopPropagation()
          if (vis) {
            const want = !vis.isVisible(top)
            for (const r of anns) vis.toggleThread(r.id, want)
          } else onannotationclick?.(top.line ?? 0, rawContent, e, top.id, top.anchor.kind === 'diff' ? top.anchor.side : 'new')
        }}
        title="{anns.length} comment{anns.length > 1 ? 's' : ''}: {top.body}"
        aria-label="Toggle review thread"
      >{anns.length > 1 ? anns.length : ''}</button>{/if}{/snippet}

{#snippet inlineReviews(anns: readonly PlacedReview[])}
  {#if vis && anns.some((r) => vis!.isVisible(r))}
    {#await import('./CommentCard.svelte') then { default: CommentCard }}
      {#each anns as r (r.id)}
        {#if vis.isVisible(r)}
          <div class="inline-review-row" data-review-id={r.id}>
            <CommentCard
              review={r}
              anchorText={anchorText(r)}
              orphaned={r.orphaned}
              compact
              onresolve={onreviewresolve}
              ondelete={onreviewdelete}
              onhideauthor={vis.hideAuthor}
            />
          </div>
        {/if}
      {/each}
    {/await}
  {/if}
{/snippet}

<!-- svelte-ignore a11y_no_static_element_interactions -->
<!-- annOld/annNew defaults derive from lineNumbers shape: unified=[old,new] →
     both set; split-right=[new] → annOld=null; split-left passes explicitly. -->
{#snippet diffLine(line: DiffLine, hlKey: string, spans: WordSpan[] | undefined, lineNumbers: (number | null)[], hunkIdx?: number, lineIdx?: number, conflictMeta?: ConflictLineMeta, annOld: number | null = lineNumbers.length === 2 ? lineNumbers[0] : null, annNew: number | null = lineNumbers[lineNumbers.length - 1], cellClass: string = '')}
  {@const searchKey = hunkIdx !== undefined && lineIdx !== undefined ? `${hunkIdx}:${lineIdx}` : ''}
  {@const lm = searchKey ? lineMatchMap.get(searchKey) : undefined}
  {@const inConflict = !!conflictMeta}
  {@const isMarker = inConflict && (conflictMeta.cssClass === 'conflict-boundary' || conflictMeta.cssClass.endsWith('-marker'))}
  {@const innerType = conflictInnerType(conflictMeta, line.content)}
  {@const rawContent = line.content.slice(1)}
  <!-- displayContent reuses rawContent in the common (non-conflict) path
       instead of re-slicing. Conflict-diff lines need one more char off. -->
  {@const displayContent = isMarker ? '' : innerType ? rawContent.slice(1) : rawContent}
  {@const displayPrefix = getDisplayPrefix(isMarker, innerType, inConflict, line.content)}
  <!-- svelte-ignore a11y_click_events_have_key_events a11y_no_static_element_interactions --
    Alt+click is a mouse-only quick-add gesture by design (handleAltClick no-ops
    unless e.altKey). Keyboard users get the annotation bubble; this is the
    fast-path for mouse users. -->
  {#if isMarker}
    <div class="diff-line conflict-marker-line {cellClass}">{#each lineNumbers as n}<span class="line-num"></span>{/each}</div>
  {:else if lm && lm.length > 0}
    {@const hasCurrent = lm.some(m => m.globalIndex === currentMatchIdx)}
    <div
      class="diff-line {cellClass}"
      class:diff-add={!inConflict && line.type === 'add'}
      class:diff-remove={!inConflict && line.type === 'remove'}
      class:diff-context={!inConflict && line.type === 'context'}
      class:conflict-inner-add={innerType === 'add'}
      class:conflict-inner-remove={innerType === 'remove'}
      data-search-match-current={hasCurrent ? 'true' : undefined}
      onclick={(e) => handleAltClick(e, annOld, annNew, rawContent)}
      oncontextmenu={(e) => handleLineContextMenu(e, line, annOld, annNew)}
    >{@render gutter(lineNumbers, rawContent, annOld, annNew)}<span class="diff-prefix">{displayPrefix}</span>{@html highlightSearchInText(displayContent, lm, currentMatchIdx, rawContent.length - displayContent.length)}</div>
  {:else if highlightedLines.has(hlKey)}
    <div
      class="diff-line highlighted {cellClass}"
      class:diff-add={!inConflict && line.type === 'add'}
      class:diff-remove={!inConflict && line.type === 'remove'}
      class:diff-context={!inConflict && line.type === 'context'}
      class:conflict-inner-add={innerType === 'add'}
      class:conflict-inner-remove={innerType === 'remove'}
      onclick={(e) => handleAltClick(e, annOld, annNew, rawContent)}
      oncontextmenu={(e) => handleLineContextMenu(e, line, annOld, annNew)}
    >{@render gutter(lineNumbers, rawContent, annOld, annNew)}{@html spans ? markChanged(highlightedLines.get(hlKey)!, spans, 1) : highlightedLines.get(hlKey)}</div>
  {:else if spans}
    <div
      class="diff-line {cellClass}"
      class:diff-add={!inConflict && line.type === 'add'}
      class:diff-remove={!inConflict && line.type === 'remove'}
      class:conflict-inner-add={innerType === 'add'}
      class:conflict-inner-remove={innerType === 'remove'}
      onclick={(e) => handleAltClick(e, annOld, annNew, rawContent)}
      oncontextmenu={(e) => handleLineContextMenu(e, line, annOld, annNew)}
    >{@render gutter(lineNumbers, rawContent, annOld, annNew)}<span class="diff-prefix">{displayPrefix}</span>{#each spans as span}{#if span.changed}<span
          class="word-change"
        >{span.text}</span>{:else}{span.text}{/if}{/each}</div>
  {:else}
    <div
      class="diff-line {cellClass}"
      class:diff-add={!inConflict && line.type === 'add'}
      class:diff-remove={!inConflict && line.type === 'remove'}
      class:diff-context={!inConflict && line.type === 'context'}
      class:conflict-inner-add={innerType === 'add'}
      class:conflict-inner-remove={innerType === 'remove'}
      onclick={(e) => handleAltClick(e, annOld, annNew, rawContent)}
      oncontextmenu={(e) => handleLineContextMenu(e, line, annOld, annNew)}
    >{@render gutter(lineNumbers, rawContent, annOld, annNew)}<span class="diff-prefix">{displayPrefix}</span>{displayContent}</div>
  {/if}
{/snippet}

<!-- svelte-ignore a11y_no_static_element_interactions -->
<div class="diff-file" data-file-path={filePath} bind:this={fileEl} style:contain-intrinsic-size={intrinsicSize} class:hunk-reviewing={!!hunkReview} class:file-reviewed={reviewed} onpointermove={symbolHover ? handleSymbolMove : undefined} onpointerleave={symbolHover ? () => symbolHover.leave() : undefined}>
  <!-- svelte-ignore a11y_no_noninteractive_tabindex (role and tabindex come and go together) -->
  <div
    class="diff-file-header"
    class:static={!ontoggle}
    onclick={(e: MouseEvent) => {
      if (e.altKey && onannotationclick) { e.stopPropagation(); onannotationclick(FILE_LEVEL, '', e); return }
      ontoggle?.(filePath)
    }}
    oncontextmenu={handleFileHeaderContextMenu}
    role={ontoggle ? 'button' : undefined}
    tabindex={ontoggle ? 0 : undefined}
    aria-expanded={ontoggle ? !isCollapsed : undefined}
    aria-label={ontoggle ? `${isCollapsed ? 'Expand' : 'Collapse'} ${filePath}` : undefined}
    onkeydown={(e: KeyboardEvent) => { if (ontoggle && (e.key === 'Enter' || e.key === ' ')) { e.preventDefault(); ontoggle(filePath) }}}
  >
    {#if reviewFileState}
      <!-- Tri-state glyph replaces collapse chevron in review mode. Click
           toggles all↔none (some→all); stopPropagation keeps the file from
           collapsing (default header click). -->
      <button
        class="review-file-glyph"
        class:rfg-all={reviewFileState === 'all'}
        class:rfg-none={reviewFileState === 'none'}
        onclick={(e: MouseEvent) => { e.stopPropagation(); hunkReview?.toggleFile(filePath) }}
        title="{reviewFileState === 'all' ? 'All accepted' : reviewFileState === 'none' ? 'All rejected' : 'Partially accepted'} — click to toggle all"
        aria-label="Toggle all hunks in {filePath}"
      >{REVIEW_GLYPH[reviewFileState]}</button>
    {:else if ontoggle}
      <span class="collapse-icon" class:is-collapsed={isCollapsed} aria-hidden="true"><svg width="8" height="8" viewBox="0 0 8 8" fill="currentColor"><path d="M2 1L6 4L2 7z"/></svg></span>
    {/if}
    {#if fileStats}
      <span class="file-type-badge" class:badge-A={fileStats.type === 'A'} class:badge-M={fileStats.type === 'M'} class:badge-D={fileStats.type === 'D'} class:badge-R={fileStats.type === 'R'} title={FILE_TYPE_LABELS[fileStats.type] ?? fileStats.type}>{fileStats.type}</span>
    {/if}
    <span class="diff-file-path">
      <!-- Rename (issue #44): `old/path → new/path`. The old path comes from
           the parser's `rename from` line (present for pure renames AND
           rename-with-edits), never from fileStats — the new path stays the
           file's identity. Old path ellipsizes first (see .rename-from). -->
      {#if renameFrom}
        <span class="rename-from" title="Renamed from {renameFrom}">{renameFrom}</span><span class="rename-arrow" aria-label="renamed to">→</span>
      {/if}
      <span class="path-to" title={renameFrom ? filePath : undefined}>
        {#if filePath.includes('/')}
          <span class="file-dir">{filePath.slice(0, filePath.lastIndexOf('/') + 1)}</span><span class="file-name">{filePath.slice(filePath.lastIndexOf('/') + 1)}</span>
        {:else}
          <span class="file-name">{filePath}</span>
        {/if}
      </span>
    </span>
    {#if fileStats && (fileStats.additions > 0 || fileStats.deletions > 0)}
      <span class="file-stats">
        {#if fileStats.additions > 0}<span class="stat-add">+{fileStats.additions}</span>{/if}
        {#if fileStats.deletions > 0}<span class="stat-del">-{fileStats.deletions}</span>{/if}
      </span>
    {/if}
    {#if annotationCount > 0}
      <span class="ann-count-chip" title="{annotationCount} line annotation{annotationCount > 1 ? 's' : ''} — { '{' }/{ '}' } to step">
        💬 {annotationCount}
      </span>
    {/if}
    {#if fileNotes.length > 0}
      {@const top = worstOpen(fileNotes)}
      {@const allResolved = fileNotes.every(r => !!r.resolution)}
      <button
        class="review-bubble file-note-badge severity-{top.severity ?? 'nitpick'}"
        class:resolved={allResolved}
        onclick={(e: MouseEvent) => { e.stopPropagation(); onannotationclick?.(FILE_LEVEL, '', e, top.id) }}
        title="{fileNotes.length} file comment{fileNotes.length > 1 ? 's' : ''}: {top.body}"
      >{fileNotes.length > 1 ? fileNotes.length : ''}</button>
    {/if}
    {#if onreviewedtoggle && !hunkReview}
      <button
        class="reviewed-check"
        class:is-reviewed={reviewed}
        onclick={(e: MouseEvent) => { e.stopPropagation(); onreviewedtoggle(filePath, !reviewed) }}
        title={reviewed ? 'Reviewed — click to unmark' : 'Mark file as reviewed'}
        aria-label="Mark file as reviewed"
        aria-pressed={reviewed}
      >{reviewed ? '✓' : ''}</button>
    {/if}
    <!-- textless: binary files and hunk-less image entries (pure rename) have
         no text to Preview/Edit — the automatic ImageDiff body supersedes the
         click-to-Preview single image (svg with hunks stays text → keeps both). -->
    {#if onpreview && (isMarkdown || isExcalidraw || isImage) && !editing && !file.isBinary && !imageOnly && fileStats?.type !== 'D'}
      <button class="btn btn-sm" onclick={(e: MouseEvent) => { e.stopPropagation(); onpreview(filePath) }} title={isExcalidraw ? 'Render diagram' : isImage ? 'Render image' : 'Render markdown (mermaid diagrams supported)'}>{previewContent !== undefined ? 'Source' : 'Preview'}</button>
    {/if}
    {#if onopendoc && isMarkdown && !file.pathUnclear && !editing && fileStats?.type !== 'D'}
      <button class="btn btn-sm" class:has-doc-comments={docCommentCount > 0} onclick={(e: MouseEvent) => { e.stopPropagation(); onopendoc(filePath) }} title="Open the working copy's version as a document (rich editor + comments){docCommentCount ? ` — ${docCommentCount} open` : ''}">
        Doc{#if docCommentCount > 0}&nbsp;<span class="doc-count-badge">{docCommentCount}</span>{/if}
      </button>
    {/if}
    {#if onfilehistory && !editing}
      <button class="btn btn-sm" onclick={(e: MouseEvent) => { e.stopPropagation(); onfilehistory(filePath) }} title="View file history (Kaleidoscope-style two-cursor compare)">History</button>
    {/if}
    {#if onedit && !editing && !file.isBinary && !file.symlink && !imageOnly && fileStats?.type !== 'D'}
      <button class="btn btn-sm" disabled={editBusy} onclick={(e: MouseEvent) => { e.stopPropagation(); onedit(filePath) }} title="Edit this file (switches to split view)">{editBusy ? 'Loading…' : 'Edit'}</button>
    {/if}
    {#if ondiscard && !editing}
      <!-- A→delete-file, D→undelete, M→revert, R→undo-rename (pass both paths;
           also right for rename-with-edits, which jj ≥0.45 reports as R with
           `rename from` + hunks — restoring both paths undoes move AND edit). -->
      <button class="btn btn-sm btn-danger" disabled={editBusy} onclick={(e: MouseEvent) => { e.stopPropagation(); ondiscard(filePath, file.sourcePath) }} title="Discard changes to this file from this revision (jj restore)">Discard</button>
    {/if}
    {#if editing && onsavefile && oncanceledit}
      <button class="btn btn-sm btn-primary" disabled={editBusy || !editorRef} onclick={(e: MouseEvent) => { e.stopPropagation(); if (editorRef) save(editorRef.getContent()) }} title="Save changes (Ctrl+S)">{editBusy ? 'Saving…' : 'Save'}</button>
      <button class="btn btn-sm" disabled={editBusy} onclick={(e: MouseEvent) => { e.stopPropagation(); if (editorRef) editorRef.requestCancel(); else oncanceledit(filePath) }} title="Cancel editing (Esc)">Cancel</button>
    {/if}
    {#if isConflict}
      <!-- Gate on fileStats.conflict (backend truth), not findFileConflicts:
           markers unchanged from parent appear as context lines → found=0
           → indicator/button would hide despite the file still conflicting. -->
      <span class="conflict-indicator">
        <span class="conflict-glyph" aria-hidden="true">⚡</span>
        {#if conflictData && conflictData.totalConflicts > 0}{conflictData.totalConflicts} conflict{conflictData.totalConflicts !== 1 ? 's' : ''}{:else}conflicted{/if}
      </span>
      {#if onresolveconflict && !editing}
        <!-- One-click whole-file resolve — skips the 3-pane editor for the
             common "just take one side" case. Writes the full reconstructed
             side (no planTake). N-way/unparseable falls back to the editor.
             Gated on !editing: a resolve writes fresh content + reloads, but
             the reset $effect is change_id-keyed and a resolve only bumps
             commit_id — so an open editor's STALE buffer would survive and a
             later Save would re-introduce the resolved-away conflict (matches
             how Edit/Discard gate, and startMerge clears edit state on entry).
             disabled={editBusy}: no dead-click window on slow/SSH writes. -->
        <button class="resolve-btn resolve-quick" disabled={editBusy}
          onclick={(e: MouseEvent) => { e.stopPropagation(); onresolveconflict(filePath, 'ours') }}
          title="Resolve the whole file to your side (ours) — no merge editor needed"
        >◀ Ours</button>
        <button class="resolve-btn resolve-quick" disabled={editBusy}
          onclick={(e: MouseEvent) => { e.stopPropagation(); onresolveconflict(filePath, 'theirs') }}
          title="Resolve the whole file to their side (theirs) — no merge editor needed"
        >Theirs ▶</button>
      {/if}
      {#if onmerge}
        <!-- 3-pane merge editor. N-way conflicts: reconstructSides returns null
             → falls back to raw FileEditor (still the correct entry point). -->
        <button class="resolve-btn"
          onclick={(e: MouseEvent) => { e.stopPropagation(); onmerge(filePath) }}
          title="3-pane merge editor — edit the resolution manually"
        >⧉ Merge</button>
      {/if}
    {/if}
  </div>
  {@render inlineReviews(fileNotes)}
  {#if composer && draftLine?.lineNum === FILE_LEVEL}
    <div class="inline-review-row">{@render composer()}</div>
  {/if}
  {#if file.modeChange && !isCollapsed}
    <div class="mode-change placeholder-text">{modeText(file.modeChange.from)} → {modeText(file.modeChange.to)}</div>
  {/if}
  {#if imageDiffState === 'pending' && !isCollapsed}
    <!-- Image context known but fileStats not yet loaded: render nothing
         (not the binary placeholder — it would flash before the images). -->
  {:else if imageDiffState === 'on' && !isCollapsed}
    <!-- Keyed on the srcs: same-path file across revisions reuses this
         DiffFileView instance, so ImageDiff's per-image state (dimensions,
         load errors, slider) must remount rather than leak between commits.
         Not body-deferred: no line DOM to save, and loading="lazy" inside
         already keeps offscreen images off the wire. -->
    {#key `${imageBeforeSrc}|${imageAfterSrc}`}
      <ImageDiff path={filePath} beforeSrc={imageBeforeSrc} afterSrc={imageAfterSrc} baseNote={imageBaseNote} changeType={fileStats?.type} split={splitView} />
    {/key}
  {:else if file.isBinary && !isCollapsed && !editing}
    <div class="binary-placeholder placeholder-text">Binary file — not diffable</div>
  {:else if !isCollapsed && bodyDeferred && previewContent === undefined && !editing}
    <!-- Deferred body: estimated-height stand-in until DiffPanel mounts this
         file (IntersectionObserver approach or programmatic revealFile).
         Keeps line DOM creation off the navigation path for offscreen files. -->
    <div class="diff-body-placeholder" style:height="{bodyEstPx}px" aria-hidden="true"></div>
  {:else if !isCollapsed}
    {#if previewContent !== undefined}
      {#if isImage && previewRevision}
        <div class="image-preview">
          <img src={api.fileRawUrl(previewRevision, filePath)} alt={filePath} />
        </div>
      {:else if isExcalidraw}
        {#await import('./ExcalidrawPreview.svelte') then { default: ExcalidrawPreview }}
          <ExcalidrawPreview content={previewContent} />
        {/await}
      {:else}
        {#await import('./MarkdownPreview.svelte') then { default: MarkdownPreview }}
          <MarkdownPreview
            content={previewContent}
            ctx={previewRevision
              ? { revision: previewRevision, baseDir: filePath.split('/').slice(0, -1).join('/') }
              : undefined}
            {filePath}
            {annotationsForLine}
            {onannotationclick}
            {addedLines}
          />
        {/await}
      {/if}
    {:else if effectiveSplit}
      <!-- Split (side-by-side) view -->
      {#if onexpand && !isExpanded && hasHiddenContext}
        <button class="expand-btn" onclick={() => onexpand(filePath, -1)} aria-label="Show full context for {filePath}">
          <span class="expand-dots" aria-hidden="true">···</span>
          <span class="expand-label">full context</span>
        </button>
      {/if}
      {#if editing && editContent !== undefined}
      <!-- Editing: old-side rows in a column beside the full-file editor —
           there is no row pairing to keep (the editor shows the whole file). -->
      <div class="split-view split-editing">
        <div class="split-col split-left">
          {#if file.hunks.length === 0}<div class="placeholder-text">No longer changed in this revision</div>{/if}
          {#each splitLines as sl, si}
            {#if sl.left?.line.type === 'header'}
              {#if !isExpanded}<div class="diff-hunk-header" data-hunk={sl.left.hunkIdx}>{sl.left.line.content}</div>{/if}
            {:else if sl.left}
              {@const slKey = `${filePath}:${sl.left.hunkIdx}:${sl.left.lineIdx}`}
              {@const spans = wordDiffs.get(String(sl.left.hunkIdx))?.get(sl.left.lineIdx)}
              {@const slCm = conflictData?.lineMeta.get(sl.left.hunkIdx)?.get(sl.left.lineIdx)}
              {@render diffLine(sl.left.line, slKey, spans, [splitNums[si].oldLeft], sl.left.hunkIdx, sl.left.lineIdx, slCm, splitNums[si].oldLeft, null)}
            {:else}
              <div class="diff-line diff-empty">&nbsp;</div>
            {/if}
          {/each}
        </div>
        <div class="split-col split-right split-editor">
          {#await import('./FileEditor.svelte') then { default: FileEditor }}
            <FileEditor
              bind:this={editorRef}
              content={editContent}
              {filePath}
              {changedRanges}
              onsave={save}
              oncancel={() => oncanceledit?.(filePath)}
            />
          {/await}
        </div>
      </div>
      {:else}
      <!-- Issue #41: ONE grid, cells emitted in pair order (old, new, old,
           new…) so each left/right pair shares a grid row and a soft-wrap on
           either side grows both cells — alignment is structural (browser
           layout), not per-row JS. Two independent column stacks used to
           drift by every wrapped line. Hunk headers span both columns.
           Interleaved DOM order would let a drag-selection run across both
           sides; the mousedown side-latch below makes the OTHER side
           user-select:none, so a selection stays on the side it started. -->
      <!-- svelte-ignore a11y_no_static_element_interactions -->
      <div class="split-view split-grid" data-select-side={selectSide} onmousedown={latchSelectSide}>
        <!-- Both sides ALWAYS emit exactly one cell per non-header row (an
             empty side renders a .diff-empty filler), so auto-placement keeps
             old in column 1 and new in column 2. The header row is emitted by
             the LEFT chain only (spanning); the right chain skips it. Kept as
             two flat if-chains — the same block/anchor count per row as the
             old two-column markup (a per-cell snippet wrapper measured ~15%
             slower on split toggle: extra comment anchors per cell). -->
        {#each splitLines as sl, si}
          {#if sl.left?.line.type === 'header'}
            {#if !isExpanded}<div class="diff-hunk-header split-span" data-hunk={sl.left.hunkIdx}>{sl.left.line.content}</div>{/if}
          {:else if sl.left}
            {@const slKey = `${filePath}:${sl.left.hunkIdx}:${sl.left.lineIdx}`}
            {@const spans = wordDiffs.get(String(sl.left.hunkIdx))?.get(sl.left.lineIdx)}
            {@const slCm = conflictData?.lineMeta.get(sl.left.hunkIdx)?.get(sl.left.lineIdx)}
            <!-- Split-left = OLD column: annOld=oldLeft, annNew=null. The
                 length-based default would mis-infer annNew=oldLeft. -->
            {@render diffLine(sl.left.line, slKey, spans, [splitNums[si].oldLeft], sl.left.hunkIdx, sl.left.lineIdx, slCm, splitNums[si].oldLeft, null, 'split-left')}
          {:else}
            <div class="diff-line diff-empty split-left">&nbsp;</div>
          {/if}
          {#if sl.right?.line.type === 'header'}
            <!-- spanning header already emitted by the left chain -->
          {:else if sl.right}
            {@const srKey = `${filePath}:${sl.right.hunkIdx}:${sl.right.lineIdx}`}
            {@const spans = wordDiffs.get(String(sl.right.hunkIdx))?.get(sl.right.lineIdx)}
            {@const srCm = conflictData?.lineMeta.get(sl.right.hunkIdx)?.get(sl.right.lineIdx)}
            {@render diffLine(sl.right.line, srKey, spans, [splitNums[si].newRight], sl.right.hunkIdx, sl.right.lineIdx, srCm, null, splitNums[si].newRight, 'split-right')}
          {:else}
            <div class="diff-line diff-empty split-right">&nbsp;</div>
          {/if}
        {/each}
      </div>
      {/if}
    {:else}
      <!-- Unified view -->
      {#each file.hunks as hunk, hunkIdx}
        {@const hunkWordDiffs = wordDiffs.get(String(hunkIdx)) ?? new Map()}
        {@const hunkAccepted = hunkReview ? hunkReview.selected.has(hunkKey(filePath, hunkIdx)) : true}
        {@const hunkIsCursor = hunkReview?.cursor?.path === filePath && hunkReview.cursor.idx === hunkIdx}
        {#if !isExpanded}
          {#if onexpand && hunkIdx === 0 && hunk.newStart > 1}
            <button class="expand-btn" onclick={() => onexpand(filePath, origGap(0))} aria-label="Show {hunk.newStart - 1} hidden lines above">
              <span class="expand-dots" aria-hidden="true">···</span>
              <span class="expand-label">{hunk.newStart - 1} lines</span>
            </button>
          {/if}
          {#if onexpand && hunkIdx > 0}
            {@const prev = file.hunks[hunkIdx - 1]}
            {@const gap = hunk.newStart - (prev.newStart + prev.newCount)}
            {#if gap > 0}
              <button class="expand-btn" onclick={() => onexpand(filePath, origGap(hunkIdx))} aria-label="Show {gap} hidden lines">
                <span class="expand-dots" aria-hidden="true">···</span>
                <span class="expand-label">{gap} lines</span>
              </button>
            {/if}
          {/if}
          {@const parsed = parsedHunkHeaders[hunkIdx]}
          <div
            class="diff-hunk-header"
            class:hunk-cursor={hunkIsCursor}
            data-hunk={hunkIdx}
          >
            {#if hunkReview}
              <button
                class="hunk-check"
                class:hunk-check-on={hunkAccepted}
                onclick={() => hunkReview?.toggle(filePath, hunkIdx)}
                aria-pressed={hunkAccepted}
                aria-label="{hunkAccepted ? 'Accepted' : 'Rejected'} — hunk {hunkIdx + 1}"
              >{hunkAccepted ? '✓' : ' '}</button>
            {/if}
            <span class="hunk-range">{parsed.range}</span>
            {#if parsed.context}<span class="hunk-context">{parsed.context}</span>{/if}
            {#if hunkReview && !hunkAccepted}
              <span class="hunk-rejected-label">rejected</span>
            {/if}
          </div>
        {/if}
        {@const lineNums = lineNumsByHunk[hunkIdx]}
        <div class="diff-lines" class:hunk-dim={hunkReview && !hunkAccepted} data-hunk={hunkIdx}>
          {#each hunk.lines as line, lineIdx}
            {@const hlKey = `${filePath}:${hunkIdx}:${lineIdx}`}
            {@const spans = hunkWordDiffs.get(lineIdx)}
            {@const cm = conflictData?.lineMeta.get(hunkIdx)?.get(lineIdx)}
            {@const ln = lineNums[lineIdx]}
            {#if cm}
              <div
                class="conflict-line {cm.cssClass}"
                class:conflict-region-start={cm.isRegionStart}
                class:conflict-region-end={cm.isRegionEnd}
              >
                {#if cm.isRegionStart}
                  <div class="conflict-region-header">
                    <span class="conflict-region-title">
                      <span class="conflict-glyph" aria-hidden="true">⚡</span>
                      {cm.regionLabel || 'Conflict'}
                    </span>
                  </div>
                {:else if cm.sideLabel && cm.sideIndex !== undefined}
                  <!-- Side header: letter badge + commit description.
                       The letter badge matches the button above. -->
                  <span class="conflict-side-tab" title={cm.sideLabel}>
                    <span class="side-badge">{sideLetter(cm.sideIndex)}</span>
                    {truncate(cm.sideLabel)}
                  </span>
                {/if}
                {@render diffLine(line, hlKey, spans, [ln.old, ln.new], hunkIdx, lineIdx, cm)}
              </div>
            {:else}
              {@render diffLine(line, hlKey, spans, [ln.old, ln.new], hunkIdx, lineIdx)}
            {/if}
            <!-- Conflict lines too. What renders here must match canHostInline (DiffPanel). -->
            {@const lineAnns = reviewsAt(ln.old, ln.new)}
            {#if lineAnns.length > 0}{@render inlineReviews(lineAnns)}{/if}
            {#if composer && draftLine && (draftLine.side === 'new' ? draftLine.lineNum === ln.new : draftLine.lineNum === ln.old)}
              <div class="inline-review-row">{@render composer()}</div>
            {/if}
          {/each}
        </div>
      {/each}
      {#if onexpand && !isExpanded && file.hunks.length > 0}
        <!-- Trailing expand — unconditional (gated only on !isExpanded).
             Diff headers don't carry total file line count, so we can't
             prove trailing context exists. A hunk at the top of a file
             (newStart=1) has hidden trailing lines but hasHiddenContext
             misses it. Showing the button when there IS no trailing context
             is harmless — expanded view just shows the same hunk. -->
        <button class="expand-btn" onclick={() => onexpand(filePath, origGap(file.hunks.length))} aria-label="Show full file context">
          <span class="expand-dots" aria-hidden="true">···</span>
          <span class="expand-label">rest of file</span>
        </button>
      {/if}
    {/if}
  {/if}
</div>

<style>
  .diff-file {
    border-bottom: 1px solid var(--surface0);
    content-visibility: auto;
    contain-intrinsic-size: auto 200px;
  }

  .diff-file:last-child {
    border-bottom: none;
  }

  /* Deferred-mount stand-in: claims the estimated body height so the
     scrollbar stays honest, costs nothing to lay out (contain: strict, no
     children). Replaced by the real line DOM when DiffPanel mounts the file. */
  .diff-body-placeholder {
    contain: strict;
  }

  /* One-line stand-in for binary files (no hunks), and a mode change's note.
     18px line-height matches the diff row height; left padding aligns with
     the gutter column. */
  .binary-placeholder, .mode-change {
    font-family: var(--font-mono);
    font-size: var(--fs-sm);
    line-height: 18px;
    padding: 4px 8px 4px 16px;
    user-select: none;
  }

  .image-preview {
    padding: 12px;
    display: flex;
    justify-content: center;
    background:
      repeating-conic-gradient(var(--surface0) 0% 25%, var(--base) 0% 50%) 0 0 / 16px 16px;
  }
  .image-preview img {
    max-width: 100%;
    max-height: 70vh;
    object-fit: contain;
  }

  .diff-file-header {
    display: flex;
    align-items: center;
    gap: 8px;
    padding: 7px 12px;
    background: var(--mantle);
    color: var(--text);
    font-weight: 600;
    font-size: var(--fs-md);
    border-bottom: 1px solid var(--surface0);
    position: sticky;
    top: 0;
    z-index: 1;
    cursor: pointer;
    user-select: none;
    transition: background var(--anim-duration) var(--anim-ease);
  }

  .diff-file-header:hover {
    background: var(--bg-diff-header-hover);
  }

  .diff-file-header.static {
    cursor: default;
    background: var(--mantle);
  }

  .collapse-icon {
    color: var(--text-faint);
    width: 12px;
    flex-shrink: 0;
    display: flex;
    align-items: center;
    justify-content: center;
    transition: transform var(--anim-duration) var(--anim-ease);
    transform: rotate(90deg);
  }

  .collapse-icon.is-collapsed {
    transform: rotate(0deg);
  }

  /* ── Hunk review UI ─────────────────────────────────────────────────── */

  .review-file-glyph {
    width: 14px;
    height: 14px;
    padding: 0;
    border: none;
    background: none;
    font-family: inherit;
    font-size: var(--fs-sm);
    line-height: 1;
    cursor: pointer;
    color: var(--amber);
    flex-shrink: 0;
    transition: transform var(--anim-duration) var(--anim-ease);
  }
  .review-file-glyph:hover { transform: scale(1.2); }
  .review-file-glyph.rfg-none { color: var(--overlay0); }
  /* ◐ (some) uses default amber — "work in progress" signal */

  .hunk-check {
    width: 16px;
    height: 16px;
    padding: 0;
    margin-right: 6px;
    border: 1px solid var(--surface1);
    border-radius: 3px;
    background: var(--mantle);
    font-family: inherit;
    font-size: var(--fs-xs);
    font-weight: 700;
    line-height: 1;
    cursor: pointer;
    color: transparent;
    flex-shrink: 0;
    transition: background var(--anim-duration) var(--anim-ease),
                border-color var(--anim-duration) var(--anim-ease),
                color var(--anim-duration) var(--anim-ease);
  }
  .hunk-check:hover { border-color: var(--surface2); }
  .hunk-check.hunk-check-on {
    background: var(--amber);
    border-color: var(--amber);
    color: var(--base);
  }

  .diff-hunk-header.hunk-cursor {
    /* Amber ring — mirrors RevisionGraph's selected-row left-border. sticky
       header + scroll-margin-top keeps the cursor visible below the file
       header when scrollIntoView fires. */
    box-shadow: inset 2px 0 0 var(--amber), inset 0 0 0 1px var(--amber);
    background: var(--bg-selected);
    scroll-margin-top: 36px;
  }

  .hunk-rejected-label {
    margin-left: auto;
    padding: 1px 6px;
    font-size: var(--fs-2xs);
    font-weight: 600;
    text-transform: uppercase;
    letter-spacing: 0.5px;
    color: var(--overlay0);
    border: 1px solid var(--surface0);
    border-radius: 3px;
  }

  /* The dimming IS the preview: 0.4 opacity = "this moves to the child
     commit". Desaturate avoids rejected-green-add reading as accepted.
     Transition is the one micro-interaction that sells the accept/reject —
     Space feels like a physical gate closing. */
  .diff-lines.hunk-dim {
    opacity: 0.4;
    filter: grayscale(0.5);
    transition: opacity var(--anim-duration) var(--anim-ease),
                filter var(--anim-duration) var(--anim-ease);
  }

  /* In review mode, expand buttons are gated off (onexpand=undefined) —
     hide the leftover ··· button shells. Context expansion would merge
     adjacent hunks and invalidate selectedHunks keys. */
  .hunk-reviewing .expand-btn { display: none; }

  .file-type-badge {
    font-size: var(--fs-xs);
    font-weight: 700;
    padding: 0 4px;
    border-radius: 3px;
    flex-shrink: 0;
  }

  .badge-A {
    background: var(--badge-add-bg);
    color: var(--green);
  }

  .badge-M {
    background: var(--badge-modify-bg);
    color: var(--amber);
  }

  .badge-D {
    background: var(--badge-delete-bg);
    color: var(--red);
  }

  .badge-R {
    background: var(--badge-other-bg);
    color: var(--amber);
  }

  /* Flex row so a rename's two paths can shrink at different rates: the
     ellipsis lives on each path span, not here. */
  .diff-file-path {
    flex: 1;
    min-width: 0;
    display: flex;
    align-items: baseline;
    white-space: nowrap;
  }

  .path-to {
    flex: 0 1 auto;
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
  }

  /* Old path of a rename gives up its width first (shrink weight ≫ the new
     path's) down to a bare "…" stub; only then does the new path — the
     identity — start to ellipsize. Full old path is in the title tooltip. */
  .rename-from {
    flex: 0 1000 auto;
    min-width: 2ch;
    overflow: hidden;
    text-overflow: ellipsis;
    color: var(--text-faint);
    font-weight: 400;
  }

  .rename-arrow {
    flex-shrink: 0;
    margin: 0 0.6ch;
    color: var(--text-faint);
    font-weight: 400;
  }

  .file-dir {
    color: var(--text-faint);
    font-weight: 400;
  }

  .file-name {
    color: var(--text);
    font-weight: 700;
  }

  .file-stats {
    display: flex;
    gap: 6px;
    flex-shrink: 0;
    font-size: var(--fs-sm);
    font-weight: 600;
  }

  .ann-count-chip {
    display: inline-flex;
    flex-shrink: 0;
    color: var(--amber);
    font-size: var(--fs-xs);
    gap: 2px;
  }

  .has-doc-comments { border-color: var(--amber); }
  .doc-count-badge {
    display: inline-block;
    min-width: 14px;
    padding: 0 3px;
    border-radius: 7px;
    background: var(--amber);
    color: var(--base);
    font-size: var(--fs-2xs);
    line-height: 14px;
    text-align: center;
  }

  /* In-header bubble — flow position (override the absolute used in-gutter). */
  .file-note-badge {
    position: static;
    flex-shrink: 0;
  }

  .reviewed-check {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    width: 16px;
    height: 16px;
    padding: 0;
    background: transparent;
    color: var(--green);
    border: 1.5px solid var(--surface2);
    border-radius: 3px;
    cursor: pointer;
    flex-shrink: 0;
    font-size: var(--fs-xs);
    font-weight: 700;
    line-height: 1;
    transition: border-color var(--anim-duration) var(--anim-ease), background var(--anim-duration) var(--anim-ease);
  }
  .reviewed-check:hover { border-color: var(--overlay1); }
  .reviewed-check.is-reviewed {
    border-color: var(--green);
    background: color-mix(in srgb, var(--green) 20%, transparent);
  }

  .file-reviewed .diff-file-header {
    box-shadow: inset 3px 0 0 var(--green);
  }

  .inline-review-row {
    padding: 10px 12px;
    background: color-mix(in srgb, var(--text) 2%, transparent);
    border-bottom: 1px solid var(--surface0);
  }
  /* Full-width inline — the card IS the row content. The 3px severity border
     reads as a left rail; body text doesn't need to align with the code
     column above (it's a different content type). */
  .inline-review-row :global(.cmt) {
    width: 100%;
    box-shadow: 0 1px 3px color-mix(in srgb, var(--text) 8%, transparent);
  }
  .inline-review-row :global(.cmt-entry) { padding: 8px 12px; }
  .inline-review-row :global(.cmt-actions) { padding: 6px 10px; }

  .stat-add {
    color: var(--green);
  }

  .stat-del {
    color: var(--red);
  }

  .expand-btn {
    display: flex;
    align-items: center;
    justify-content: center;
    gap: 6px;
    width: 100%;
    padding: 2px 12px;
    background: transparent;
    color: var(--text-faint);
    border: none;
    border-top: 1px dashed var(--border-hunk-header);
    border-bottom: 1px dashed var(--border-hunk-header);
    font-family: inherit;
    font-size: var(--fs-sm);
    cursor: pointer;
    text-align: center;
    transition: background var(--anim-duration) var(--anim-ease),
                color var(--anim-duration) var(--anim-ease);
  }

  .expand-dots {
    letter-spacing: 2px;
    color: var(--text-faint);
    font-size: var(--fs-xs);
  }

  .expand-label {
    font-size: var(--fs-xs);
  }

  .expand-btn:hover {
    background: var(--bg-hunk-header);
    color: var(--subtext0);
  }

  .expand-btn:hover .expand-dots {
    color: var(--amber);
  }

  .diff-hunk-header {
    display: flex;
    align-items: center;
    gap: 8px;
    padding: 3px 12px;
    background: var(--bg-hunk-header);
    color: var(--overlay0);
    font-size: var(--fs-sm);
    border-bottom: 1px solid var(--border-hunk-header);
    font-family: var(--font-mono);
  }

  .hunk-range {
    color: var(--text-faint);
    font-size: var(--fs-xs);
    flex-shrink: 0;
  }

  .hunk-context {
    color: var(--subtext0);
    font-style: italic;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .diff-lines {
    font-family: var(--font-mono);
    font-size: var(--fs-md);
    /* 18px (not 1.5) — must match cmTheme .cm-line so split-edit columns stay
       row-aligned when --fs-md varies. Was effectively 18 (12×1.5) before
       --fs-md became configurable. */
    line-height: 18px;
  }

  .diff-line {
    /* Hanging indent keeps soft-wrapped lines clear of the line-number gutter:
       padding-left pushes ALL lines right, negative text-indent pulls only the
       FIRST line back — so .line-num spans sit in the padding zone and wraps
       start at the content column. --diff-gutter-w approximates
       2×line-num (unified) + 1ch prefix; split-col overrides to 1×line-num. */
    --diff-gutter-w: 11ch;
    padding: 0 12px 0 var(--diff-gutter-w);
    text-indent: calc(-1 * var(--diff-gutter-w));
    white-space: pre-wrap;
    word-break: break-all;
    border-left: 3px solid transparent;
    /* Match CodeMirror's default tabSize so side-by-side split view aligns */
    tab-size: 4;
  }
  /* text-indent is inherited — reset for inline-blocks or their own content
     would be negatively indented. */
  .diff-line > :global(*) { text-indent: 0; }

  .line-num {
    display: inline-block;
    min-width: 4ch;
    text-align: right;
    padding-right: 1ch;
    color: var(--text-faint);
    user-select: none;
    -webkit-user-select: none;
    font-size: var(--fs-sm);
    border-right: 1px solid var(--line-gutter-border, transparent);
    margin-right: 1ch;
  }

  /* Show gutter border only on context lines for subtle structure */
  .diff-context .line-num {
    --line-gutter-border: var(--surface0);
  }

  /* Review bubble — 14px filled circle in the line-number gutter. Absolute in
     the right-align slack of the first .line-num column. Reads --ann-accent
     (set by .severity-* in theme.css) for fill. */
  .diff-line { position: relative; }
  .review-bubble {
    /* abspos with no left/right = sits at its natural inline position (right
       after the second .line-num), lifted out of flow so it doesn't push the
       code text. Same trick the old .annotation-badge used. */
    position: absolute;
    top: 2px;
    margin-left: -2px;
    width: 14px;
    height: 14px;
    padding: 0;
    border: none;
    border-radius: 50%;
    background: var(--ann-accent, var(--amber));
    color: var(--base);
    font: 700 9px/14px var(--font-mono);
    text-align: center;
    cursor: pointer;
    transition: transform var(--anim-duration) var(--anim-ease);
  }
  .review-bubble:hover { transform: scale(1.2); }
  .review-bubble.resolved {
    background: transparent;
    border: 1.5px solid var(--green);
    color: var(--green);
  }
  .review-bubble.orphaned { opacity: 0.5; border: 1.5px dashed var(--ann-accent, var(--overlay0)); background: transparent; color: var(--ann-accent, var(--overlay0)); }

  .diff-add {
    background: var(--diff-add-bg);
    color: var(--green);
    border-left-color: var(--green);
  }

  .diff-remove {
    background: var(--diff-remove-bg);
    color: var(--red);
    border-left-color: var(--red);
  }

  .diff-context {
    color: var(--subtext0);
  }

  .diff-line.highlighted {
    color: var(--text);
  }

  .diff-line.highlighted.diff-context {
    opacity: 0.7;
  }

  /* :global — also emitted as HTML by markChanged(). */
  .diff-line :global(.word-change) {
    border-radius: 2px;
  }
  .diff-add :global(.word-change) {
    background: var(--diff-add-word);
  }
  .diff-remove :global(.word-change) {
    background: var(--diff-remove-word);
  }

  :global(.search-match) {
    background: var(--search-match-bg);
    border-radius: 2px;
  }

  :global(.search-match-current) {
    background: var(--search-match-current-bg);
    outline: 1px solid var(--amber);
  }

  :global(.diff-prefix) {
    user-select: none;
    opacity: 0.5;
  }

  /* --- Split view --- */
  /* Read view: one 2-column grid, a pair of cells per row → each row is as
     tall as its taller cell, so soft-wraps can't misalign the sides (#41).
     minmax(0, 1fr): columns are fixed halves regardless of content (long
     unbreakable runs wrap via break-all instead of widening a track), which
     also keeps track sizing content-independent for big diffs. */
  .split-grid {
    display: grid;
    grid-template-columns: minmax(0, 1fr) minmax(0, 1fr);
    font-family: var(--font-mono);
    font-size: var(--fs-md);
    line-height: 18px;
  }
  .split-span { grid-column: 1 / -1; }
  /* Side latch (see latchSelectSide): the side a drag did NOT start on is
     unselectable, so a selection stays within one column. */
  .split-grid[data-select-side='left'] > .split-right,
  .split-grid[data-select-side='right'] > .split-left {
    user-select: none;
    -webkit-user-select: none;
  }

  /* Edit view: old-side column beside the full-file editor (no pairing). */
  .split-editing {
    display: flex;
  }
  .split-col {
    flex: 1;
    min-width: 0;
    overflow-x: auto;
    font-family: var(--font-mono);
    font-size: var(--fs-md);
    line-height: 18px;
  }
  .split-col .diff-line,
  .split-grid .diff-line { --diff-gutter-w: 6ch; }

  .split-left {
    border-right: 1px solid var(--surface0);
  }

  .diff-empty {
    background: var(--bg-diff-empty);
    border-left: 3px solid transparent;
  }

  /* ═══════════════════════════════════════════════════════════════════════
     CONFLICT RESOLUTION UI
     Design: industrial/utilitarian. Conflicts are decision-points — the UI
     presents them as such. Buttons at region TOP (see choices before content).
     Side headers are tab-like anchors, not floating italic labels.
     Hover preview: kept side glows amber, discarded side gets redacted-stripe.
     ═══════════════════════════════════════════════════════════════════════ */

  /* File-header conflict indicator */
  .conflict-indicator {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    color: var(--red);
    font-size: var(--fs-xs);
    font-weight: 700;
    letter-spacing: 0.02em;
    flex-shrink: 0;
  }

  .conflict-glyph {
    font-size: var(--fs-sm);
    filter: drop-shadow(0 0 2px color-mix(in srgb, var(--red) 40%, transparent));
  }

  /* Merge button — opens 3-pane editor. Compact pill matching file-header style. */
  .resolve-btn {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    background: var(--surface0);
    border: 1px solid var(--surface1);
    color: var(--subtext0);
    padding: 3px 8px;
    border-radius: 4px;
    cursor: pointer;
    font-family: inherit;
    font-size: var(--fs-xs);
    font-weight: 600;
    flex-shrink: 0;
    white-space: nowrap;
    transition: all var(--anim-duration) var(--anim-ease);
  }
  .resolve-btn:hover:not(:disabled) {
    background: var(--bg-selected);
    border-color: var(--amber);
    color: var(--text);
    transform: translateY(-1px);
  }
  .resolve-btn:disabled {
    opacity: 0.5;
    cursor: default;
  }
  /* Quick-resolve shortcuts sit left of the primary ⧉ Merge button. Lighter
     padding marks them as one-click actions vs. the editor entry point. */
  .resolve-quick {
    padding: 3px 7px;
    gap: 3px;
  }

  /* Letter badge: still used by per-side tabs in the conflict region display. */
  .side-badge {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    min-width: 16px;
    height: 16px;
    padding: 0 4px;
    border-radius: 3px;
    font-size: var(--fs-xs);
    font-weight: 800;
    font-family: var(--font-mono);
    letter-spacing: 0.02em;
    background: var(--surface1);
    color: var(--subtext1);
  }

  /* ─── Conflict region frame ─────────────────────────────────────────── */

  .conflict-line {
    position: relative;
    border-left: 2px solid var(--conflict-boundary-border);
    border-right: 1px solid var(--conflict-boundary-border);
    margin-left: 6px;
    margin-right: 6px;
  }

  .conflict-region-start {
    border-top: 2px solid var(--conflict-boundary-border);
    border-top-left-radius: 4px;
    border-top-right-radius: 4px;
    margin-top: 10px;
  }

  .conflict-region-end {
    border-bottom: 2px solid var(--conflict-boundary-border);
    border-bottom-left-radius: 4px;
    border-bottom-right-radius: 4px;
    margin-bottom: 10px;
  }

  /* Region header bar: sits above the first content, replaces the <<<<<<< line */
  .conflict-region-header {
    display: flex;
    align-items: center;
    gap: 8px;
    padding: 5px 10px;
    background: linear-gradient(
      90deg,
      var(--conflict-boundary-bg) 0%,
      transparent 60%
    );
    border-bottom: 1px solid var(--conflict-boundary-border);
    user-select: none;
  }

  .conflict-region-title {
    display: inline-flex;
    align-items: center;
    gap: 5px;
    font-size: var(--fs-xs);
    font-weight: 700;
    color: var(--red);
    text-transform: lowercase;
    letter-spacing: 0.02em;
    font-variant: small-caps;
  }

  /* Side tabs: letter badge + description. The badge is the primary identifier —
     matches the button above. Description is secondary context (commit message). */
  .conflict-side-tab {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    padding: 3px 10px 3px 4px;
    margin: 2px 0 2px -2px; /* align with region border, small breathing room */
    font-size: var(--fs-xs);
    font-weight: 500;
    color: var(--subtext0);
    background: var(--mantle);
    border-left: 3px solid var(--conflict-side-color, var(--surface1));
    border-radius: 0 3px 3px 0;
    position: relative;
    z-index: 1;
    max-width: 100%;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  /* Tab badge adopts the side color — visual link to the content rail below */
  .conflict-side-tab .side-badge {
    background: var(--conflict-side-color, var(--surface1));
    color: var(--base);
    flex-shrink: 0;
  }

  /* Content lines: strong left rail in side color */
  .conflict-line :global(.diff-line) {
    border-left: 4px solid var(--conflict-side-color, transparent);
  }

  /* Marker line content (the actual jj markers) — collapsed to zero height.
     The visible headers above are the .conflict-region-header / .conflict-side-tab. */
  .conflict-marker-line {
    height: 0;
    font-size: 0;
    overflow: hidden;
  }

  /* Side 1: diff section (full red intensity per DESIGN_LANGUAGE.md) */
  .conflict-diff-marker,
  .conflict-diff-line {
    --conflict-side-color: var(--conflict-side1-border);
  }

  .conflict-diff-line :global(.diff-line) {
    background: var(--conflict-side1-bg);
  }

  /* Inner diff (+/- within %%%%%%% section): preserve semantic red/green */
  .conflict-diff-line :global(.conflict-inner-remove) {
    background: var(--diff-remove-bg);
    border-left-color: var(--red);
  }
  .conflict-diff-line :global(.conflict-inner-add) {
    background: var(--diff-add-bg);
    border-left-color: var(--green);
  }

  /* Side 2: snapshot section. Snapshot content is RAW (no +/- prefix) — it's
     "what this side has", semantically equivalent to the + lines in side 1's
     diff section. Without a visible tint it looks like context, not a side's
     contribution. Match the inner-add green so both sides' content reads as
     "this is what you get if you pick this side". */
  .conflict-snap-marker,
  .conflict-snap-line {
    --conflict-side-color: var(--conflict-side2-border);
  }

  .conflict-snap-line :global(.diff-line) {
    background: var(--diff-add-bg);
    border-left-color: var(--green);
  }

  /* --- Edit mode --- */
  .split-editing {
    min-height: 300px;
  }
  .split-editor {
    display: flex;
    flex-direction: column;
  }
</style>
