// Per-file mutation cluster extracted from DiffPanel.svelte: the inline-edit /
// markdown-preview / 3-pane-merge / quick-resolve state and the async actions
// that drive them. This was the densest hand-rolled async block
// left in the panel — every function carries post-await identity guards,
// per-file busy holds, and (for previews) a generation barrier. Extracting it
// follows the createMergeController precedent: deps injection, documented
// contract, race invariants locked by deferred-promise tests instead of full
// component mounts.
//
// Guard inventory (all preserved verbatim from the DiffPanel inline code —
// see docs/design-notes/frontend-perf.md "Post-await identity guard"):
//   - diffTarget identity guards: every await is a j/k navigation window; the
//     captured changeId is compared against deps.getDiffTarget() AFTER each
//     await, before any state write (stillOn() below).
//   - editBusy holds: per-file concurrency gate — a second op on the same
//     file while one is in flight is a no-op, not a queue.
//   - previewGen barrier: bumped once per bulk clear / identity change to
//     invalidate ALL in-flight per-file preview fetches. Deliberately NOT a
//     createLoader (no single `.value` — it guards per-key Map writes).
//   - gone (deps.isGone): the panel was destroyed while an action was out
//     (a tab switch, or another view in the same tab). stillOn() is false from
//     then on, so no step for the panel runs (opening an editor, a reload, a
//     banner), and an outcome goes to deps.leftBehind instead (report()). A
//     write the user asked for is not such a step: a resolution goes on,
//     bound to the target captured at the click (goesOn()), and a write that
//     lands reports it.
//   - mutation lock (deps.getMutationLock): jj mutations route through App's
//     withMutation when present; an `undefined` result means blocked → bail.
//     An answer that was cut short is undefined too, so it is read inside the
//     lock (operationAnswer), where it throws ANSWER_CUT instead.

import { tick, untrack } from 'svelte'
import { SvelteSet } from 'svelte/reactivity'
import { ANSWER_CUT, apiErrorCode, operationAnswer } from './api-error'
import { api as sharedApi, diffTargetKey, IMAGE_RE, targetExpect, type DiffTarget } from './api'
import { bindTab } from './tab-scope'
import { notUtf8Message, withEol } from './eol'
import { reconstructSides, type MergeSides } from './conflict-extract'
import { movedWorkingCopyText, resolveConflictFile } from './conflict-resolve'
import type { Message } from './MessageBar.svelte'
import { EDITOR_KEY, type Unsaved } from './unsaved'

/** App's withMutation shape (DiffPanel's onjjmutation prop). Returns undefined
 *  when blocked by another in-flight mutation. */
export type JJMutationLock = <T>(fn: () => Promise<T>) => Promise<T | undefined>

/** A file as fetchFileForEdit read it: the content and the revision it came from. */
interface ReadFile {
  content: string
  /** commit_id the content was read at — the base of a write built from it. */
  readAt: string
  /** The target's real change_id (undefined when divergent). */
  changeId?: string
  /** The commit a write must land on, or a later version of it: `readAt` when
   *  the target is a copy of a divergent change, which its change_id can't
   *  name (fileWrite's expectCommitId). */
  copy?: string
}

export interface FileActionsDeps {
  /** Live diff target (DiffPanel's diffTarget prop = nav.loadedTarget). Read
   *  through a closure so post-await guards always see the CURRENT prop, not
   *  a creation-time snapshot. */
  getDiffTarget: () => DiffTarget | undefined
  /** Live onjjmutation prop (App's withMutation — serializes jj mutations
   *  app-wide). Undefined when the host has none (test mounts): jj calls run
   *  direct and an undefined resolve is NOT treated as "blocked". */
  getMutationLock: () => JJMutationLock | undefined
  /** Live onfilesaved prop (App's logSync.refresh()) — the explicit refresh
   *  after every WC-mutating op. Explicit for IMMEDIACY: the log's op-sync also
   *  sees the new op-id, but its auto-refresh defers until the mutation gate
   *  clears; this call refreshes inside the save flow, and the op-sync's
   *  attempted-op-id dedup makes the deferred auto pass a no-op afterwards. */
  getOnFileSaved: () => (() => Promise<void> | void) | undefined
  /** DiffPanel's revealFile(): force-mount + session-expand a file so the
   *  editor/preview about to open has body DOM to land in. */
  revealFile: (path: string) => void
  /** Ask before an action that unmounts every open editor. False = keep them.
   *  Called synchronously right before that action, never ahead of an await.
   *  `arriving`: Unsaved.confirmDiscard's. */
  confirmDiscard?: (arriving: string) => boolean
  /** Unsaved.opening: keeps the panel on revision `id` while `work` reads what an
   *  editor, or a resolution, needs. A log load that moved it would call that off
   *  without a word (stillOn). Undefined (test mounts): nothing moves it. */
  opening?: Unsaved['opening']
  /** The panel moves to another revision as soon as nothing here is in use (a jump
   *  waits, or its revision is gone): its banner goes with it. */
  movesOn?: () => boolean
  /** Restore the diff panel's scrollTop (refreshPreviews' post-write restore). */
  setScrollTop: (v: number) => void
  /** A write refused because its divergent target was rewritten outside since
   *  it was shown (409 revision_changed, targetExpect). App reports it and
   *  reloads the log; the row is gone, so the panel's own error banner, which
   *  the move to another revision clears, would never be seen. Live prop,
   *  read through a closure; undefined (test mounts): the banner shows it. */
  getOnRevisionChanged?: () => ((e: unknown) => void) | undefined
  /** The panel was destroyed (a tab switch, a view change) while an action it
   *  started was out: its banner and its target went with it. From then on
   *  the action runs no further step, and reports through `leftBehind`.
   *  Undefined (test mounts): never. */
  isGone?: () => boolean
  /** Where an action reports once isGone(): DiffPanel's onleftbehind (App's
   *  setMessage). */
  leftBehind?: (m: Message) => void
}

export interface FileActions {
  // ── Reactive state (DiffPanel's template + $deriveds read these) ──────────
  /** Files with an open inline FileEditor. */
  readonly editingFiles: ReadonlySet<string>
  /** Per-file in-flight guard + busy indicator. */
  readonly editBusy: ReadonlySet<string>
  /** Pre-edit original content per editing file (NOT the live CM6 buffer). */
  readonly editFileContents: ReadonlyMap<string, string>
  /** Open markdown/image previews (path → content; '' for images). */
  readonly previewContents: ReadonlyMap<string, string>
  /** 3-pane merge state — non-null = MergePanel takes over .panel-content. */
  readonly mergeSides: MergeSides | null
  readonly mergingPath: string | null
  /** Last error message (edit-error banner). Assignable so the banner's
   *  dismiss button can clear it. */
  editError: string

  // ── User actions ───────────────────────────────────────────────────────────
  /** Open the inline FileEditor on a file. Editor-opening semantic: a non-@
   *  target is `jj edit`ed first (the editor's Save writes to @). */
  startEdit(path: string): Promise<void>
  /** Run `open` (Doc, Open in editor: the working copy's file at `path`) if the
   *  target, one revision or several, changes a file of that name. */
  openOwnFile(path: string, errorPrefix: string, open: () => void): Promise<void>
  /** Toggle markdown/image preview for a file. */
  togglePreview(path: string): Promise<void>
  /** Close one preview. No gen bump (per-path close must not cancel OTHER
   *  files' in-flight fetches). */
  closePreview(path: string): void
  /** Open the 3-pane merge editor on a conflicted file. Pure read (no @ move);
   *  unparseable conflicts fall back to the raw FileEditor. */
  startMerge(path: string): Promise<void>
  closeMerge(): void
  /** One-click whole-file resolve to ours/theirs (no 3-pane editor). */
  quickResolve(path: string, side: 'ours' | 'theirs'): Promise<void>
  /** Save the 3-pane merge result via the shared resolution strategy. `written`,
   *  here and below, is called once `content` has landed: false when more was typed
   *  during the save, so the editor stays open, and its next save goes on from there. */
  saveMerge(content: string, written?: () => boolean): Promise<boolean>
  /** Save an inline FileEditor buffer to the working copy. */
  saveFile(path: string, content: string, written?: () => boolean): Promise<void>
  cancelEdit(path: string): void
  /** `jj restore` a file back to its parent state. */
  discardFile(path: string, sourcePath?: string): Promise<void>

  // ── Lifecycle hooks (DiffPanel's effects call these) ──────────────────────
  /** Invalidate ALL in-flight preview fetches. Called unconditionally at the
   *  top of DiffPanel's nav-reset effect (covers sameChange→sameChange
   *  double-snapshots). */
  bumpPreviewGen(): void
  /** Bump gen + drop all open previews (hunk-review entry). */
  clearPreviews(): void
  /** Re-fetch open previews at a new commit_id (sameChange snapshot path).
   *  scrollTop is captured by the caller pre-await; restored via
   *  deps.setScrollTop after the content swap. */
  refreshPreviews(commitId: string, paths: string[], scrollTop?: number): Promise<void>
  /** Full clear: editing + busy + error + previews + merge. The nav-reset
   *  (different change_id) branch. Bumps the preview gen itself so it is safe
   *  to call standalone. */
  reset(): void
}

export function createFileActions(deps: FileActionsDeps): FileActions {
  const api = bindTab(sharedApi) // multi-request writes stay in the tab they started in
  // --- Inline editing state ---
  const editingFiles = new SvelteSet<string>()
  let editFileContents = $state(new Map<string, string>())
  // What each open editor's buffer was derived from — the write precondition for
  // its Save. `overwrite` is armed after the user has been told the file changed.
  // `unanswered`: what a Save sent whose answer was lost.
  const editBases = new Map<string, { changeId?: string; commitId: string; copy?: string; overwrite?: boolean; unanswered?: string }>()
  const editBusy = new SvelteSet<string>() // concurrency guard + loading indicator
  let editError = $state('') // last error message (shown in the edit-error banner)
  // What the last failed Save or Preview of a file said: moot once its editor (or merge)
  // is closed, or its preview shows.
  let mootable: { of: 'save' | 'preview'; path: string; text: string } | undefined

  // --- Markdown preview ---
  // Presence = previewing. Simpler than editing (read-only, no busy/dirty);
  // one Map serves as both toggle-set and content-store. previewGen bumped
  // by every bulk clear (hunkReview entry, nav reset) so an in-flight
  // fileShow resolve bounces instead of re-inserting after a sync clear —
  // the SSH-latency hunkReview race (fetch resolves 440ms AFTER the clear
  // effect already ran).
  let previewContents = $state(new Map<string, string>())
  let previewGen = 0

  // 3-pane merge — when set, MergePanel takes over .panel-content entirely
  // (vs FileEditor which slots into split-view's right column per-file).
  let mergeSides = $state<MergeSides | null>(null)
  let mergingPath = $state<string | null>(null)
  // The commit the open merge's conflict was read from — its save's base
  // (writeResolution). undefined once a save was refused as changed: the next
  // Save overwrites, as in FileEditor.
  let mergeBase: string | undefined
  let mergeOverwrite = false

  /** Post-await identity guard: still showing the single-rev target whose
   *  changeId was captured before the await? Reads the LIVE target — exactly
   *  `diffTarget?.kind !== 'single' || diffTarget.changeId !== revId` from the
   *  pre-extraction inline code, inverted. */
  /** effectiveId falls back to commit_id on divergent/hidden revisions; only a
   *  real change_id can be a write precondition. */
  const realChangeId = (t: { changeId: string; commitId: string }) => t.changeId === t.commitId ? undefined : t.changeId

  /** An action's outcome: the banner, or once the panel is gone, its host. */
  function report(text: string, kind: Message['kind'] = 'error'): void {
    if (deps.isGone?.()) deps.leftBehind?.({ kind, text })
    else editError = text
  }

  /** A failure's prefix ("Discard"), naming the file once the panel that showed
   *  which one is gone. */
  const what = (prefix: string, path: string) => deps.isGone?.() ? `${prefix} ${path}` : prefix

  /** The banner text for a failed action, or the app-level report when the
   *  target itself changed underneath (deps.onRevisionChanged). `also`: a fact the failure doesn't undo, said after it, or alone when App reports the failure. */
  function failed(prefix: string, e: unknown, also = ''): void {
    const onRevisionChanged = deps.getOnRevisionChanged?.()
    if (apiErrorCode(e) === 'revision_changed' && onRevisionChanged) {
      onRevisionChanged(e)
      if (also) report(also)
      return
    }
    if (apiErrorCode(e) === ANSWER_CUT) {
      // It may have gone through: say so, and show what became of it.
      report(`${prefix}: ${(e as Error).message}.` + (also && ` ${also}`), 'warning')
      if (!deps.isGone?.()) void deps.getOnFileSaved()?.()
      return
    }
    report(`${prefix} failed: ${e instanceof Error ? e.message : String(e)}` + (also && ` ${also}`))
  }

  function stillOn(revId: string): boolean {
    // Gone: the target is dead with the panel, and no step for the panel is ours to do.
    if (deps.isGone?.()) return false
    const t = deps.getDiffTarget()
    return t?.kind === 'single' && t.changeId === revId
  }

  /** May an action started on revId take its next step toward a write? While
   *  the panel is up, only on the revision it still shows: j/k away drops it
   *  (and keeps the SSH fallback from moving @ there). Once the panel is gone,
   *  an editor has nowhere to open, but a resolution the user asked for goes
   *  on: its target was captured at the click and its requests are bound to
   *  the tab (bindTab), and after a view change the live target may be another
   *  revision. */
  const goesOn = (revId: string, opensEditor: boolean) => deps.isGone?.() ? !opensEditor : stillOn(revId)

  /** Is the editor that is being opened still wanted? (Unsaved.opening) */
  type Wanted = () => boolean

  /** Runs an action on `path` that reads before it opens an editor or writes, with
   *  the panel kept on the revision it was asked for (deps.opening). `editor`: it is
   *  there to open one, so what is typed meanwhile is text for it. The action
   *  resolves true when it opened one. */
  async function onShown(path: string, action: (wanted: Wanted) => Promise<boolean | void>, editor = false): Promise<void> {
    const t = deps.getDiffTarget()
    if (t?.kind !== 'single' || !deps.opening) return void await action(() => true)
    await deps.opening(t.changeId, async wanted => {
      const opened = !!await action(wanted)
      // The banner is about to go with the panel: said where it stays.
      if (!opened && editError && !deps.isGone?.() && deps.movesOn?.()) {
        deps.leftBehind?.({ kind: 'error', text: editError.includes(path) ? editError : `${path}: ${editError}` })
      }
      return opened
    }, editor ? { key: EDITOR_KEY.file(path), label: path } : undefined)
  }

  /** The banner's message goes if it is that failure's; any other stays. */
  function dropError(of: 'save' | 'preview', path: string): void {
    if (mootable?.of === of && mootable.path === path && mootable.text === editError) editError = ''
  }

  /** A write that landed after the panel went: nothing on screen shows it. */
  function landed(text: string): void {
    if (deps.isGone?.()) report(text, 'success')
  }

  /** Which revision's content previews render. Multi-select previews the
   *  NEWEST checked commit (commitIds is log-order = newest-first via
   *  revisions.filter in App). DiffPanel keeps a parallel $derived for its
   *  template gating; both are pure projections of the same live target. */
  function previewCommitId(): string | undefined {
    const t = deps.getDiffTarget()
    return t?.kind === 'single' ? t.commitId
      : t?.kind === 'multi' ? t.commitIds[0]
      : undefined
  }

  function closePreview(path: string) {
    // NO gen bump — single-file close. All callers guard on has(path) so
    // there's never an in-flight fetch for THIS path; editBusy prevents
    // same-file double-click. Bumping the GLOBAL gen here would invalidate
    // OTHER files' in-flight fetches (close CHANGELOG → README's pending
    // fetch silently drops). Bulk clears (nav reset, hunkReview entry)
    // bump previewGen at their own sites.
    previewContents = new Map([...previewContents].filter(([p]) => p !== path))
  }

  // Same-change reset (snapshot/amend → new commit_id, same change_id) keeps
  // previews open and refreshes content at the new commit. Unchanged .md →
  // identical string → MarkdownPreview's $derived(html) short-circuits, so
  // ToC/scroll/mermaid pan-zoom survive. Changed .md → {@html} swaps the
  // subtree, so the caller captures panel scroll just before the write and
  // we restore post-tick. Captured per-write (not pre-loop) so a 400ms-SSH
  // await doesn't jump the user back to where they were before the fetch.
  async function refreshPreviews(commitId: string, paths: string[], scrollTop?: number) {
    const gen = previewGen
    let changed = false
    for (const path of paths) {
      try {
        const { content } = await api.fileShow(commitId, path)
        if (gen !== previewGen) return
        // closePreview doesn't bump gen (per-path close mustn't cancel OTHER
        // files' fetches) — so a click-to-close during this await passes the
        // gen check. has() guard stops the resurrect.
        if (!previewContents.has(path)) continue
        if (previewContents.get(path) !== content) {
          previewContents = new Map(previewContents).set(path, content)
          changed = true
        }
      } catch {
        // Keep stale content on transient error (WC-lock contention with the
        // concurrent diff.load/snapshot loop, SSH blip). Closing here surfaces
        // as "preview vanished" — worse than briefly-stale.
      }
    }
    // scrollTop captured by caller pre-await (sameChange branch) — covers the
    // whole snapshot window, not just the final write.
    if (changed && scrollTop !== undefined && gen === previewGen) {
      await tick()
      deps.setScrollTop(scrollTop)
    }
  }

  async function discardFile(path: string, sourcePath?: string) {
    // editBusy guard: startEdit releases the mutation lock after api.edit,
    // then awaits fileShow (holding only editBusy). Without this guard a
    // Discard click during that window races: restore succeeds, then the
    // resumed startEdit populates editFileContents with pre-discard content.
    const target = deps.getDiffTarget()
    if (target?.kind !== 'single' || editBusy.has(path)) return
    const revId = target.changeId
    // Renames need both paths: `jj restore -c X root-file:"dest"` only matches
    // the new path → rename would become a delete of the source.
    const files = sourcePath ? [sourcePath, path] : [path]
    editBusy.add(path)
    editError = ''
    try {
      const lock = deps.getMutationLock()
      const expect = targetExpect(target)
      const restore = async () => operationAnswer(await api.restore(revId, files, expect))
      const result = lock ? await lock(restore) : await restore()
      // undefined = withMutation rejected (busy). It already setMessage'd the
      // warning at App.svelte — don't duplicate it in editError.
      if (result === undefined) return
      if (!stillOn(revId)) return landed(`Discarded the changes to ${path}`)
      // Explicit refresh — onjjmutation is withMutation (lock only, no log refresh).
      // The log's op-sync also sees the header-driven op-id, but its auto-refresh
      // defers until `mutating` clears; calling onfilesaved here refreshes
      // immediately in the save flow, and the op-sync's attempted-op-id dedup
      // keeps the deferred auto pass from refreshing a second time.
      await deps.getOnFileSaved()?.()
    } catch (e) {
      failed(what('Discard', path), e)
    } finally {
      editBusy.delete(path)
    }
  }

  /** Does the target change a file named `path`? The diff can hold a name the
   *  parser misreads as another file's, and whatever opens by it would reach that
   *  file. The file list says (cached: the panel shows it); no list is no reason
   *  to refuse. For several revisions it is each one's own changes, which can lack
   *  a file that their one diff has (the source of a rename that a revision
   *  outside the set edited), so jj is asked for the diff of that file alone.
   *  Rejects when that can't be read: then neither is known. */
  async function isOwnFile(target: DiffTarget, path: string): Promise<boolean> {
    const rev = diffTargetKey(target)
    const files = await api.files(rev).catch(() => null)
    if (!files || files.some(f => f.path === path)) return true
    return target.kind === 'multi' && !!(await api.diff(rev, path)).diff
  }

  function refuseNotOwn(target: DiffTarget, path: string, errorPrefix: string): void {
    const which = target.kind === 'multi' ? "these revisions don't" : "this revision doesn't"
    report(`${errorPrefix} failed: ${which} change a file named ${path}. Either it was just changed back, or the diff's name for it was misread.`)
  }

  async function openOwnFile(path: string, errorPrefix: string, open: () => void) {
    const target = deps.getDiffTarget()
    if (!target) return
    editError = ''
    const own = await isOwnFile(target, path).catch((e: unknown) => ({ unread: e instanceof Error ? e.message : String(e) }))
    // Moved on while a late list was out: nothing opens over what is shown now.
    if (target.kind === 'single') {
      if (!stillOn(target.changeId)) return
    } else {
      const now = deps.getDiffTarget()
      if (deps.isGone?.() || now?.kind !== 'multi') return
      // Its key is its commits, which an edit outside changes too: the user may
      // have done nothing, and is waiting for the file to open.
      if (diffTargetKey(now) !== diffTargetKey(target)) {
        return report(`${errorPrefix}: the selected revisions changed before ${path} could open. Try again.`)
      }
    }
    if (typeof own === 'object') report(`${errorPrefix} failed: couldn't check that these revisions change ${path} (${own.unread}). Try again.`)
    else if (own) open()
    else refuseNotOwn(target, path, errorPrefix)
  }

  /** Shared prologue for the edit/merge/resolve flows: guard, fetch file
   *  content, post-await identity guards (goesOn). Returns undefined on any bail
   *  (concurrent op, navigation during await, network error). The tricky
   *  post-await guards live here so a race fix lands in one place.
   *
   *  `moveWorkingCopy` additionally `jj edit`s a non-@ target BEFORE fetching.
   *  Pass true ONLY on editor-opening paths (startEdit / openEditorFallback):
   *  FileEditor's Save writes via fileWrite-to-@, so @ must BE the target.
   *  Resolution paths (quickResolve/saveMerge) pass false — their write goes
   *  through writeResolution → conflict-resolve.ts, which never moves @ in
   *  local mode.
   *
   *  `resolution`: the target quickResolve captured at its click. Given, the
   *  read goes on to the write once the panel is gone (goesOn); without it,
   *  the read is for an editor, which stops, there or once it isn't `wanted`.
   *
   *  Returns the content with what it was read from: `readAt`, the commit, and
   *  `changeId` (undefined when divergent), both captured BEFORE the read's
   *  await. They are the write's base: a snapshot landing during the read gives
   *  the target a new commit_id the content does not come from, so re-deriving
   *  them from the target afterwards would take that change as already seen. */
  async function fetchFileForEdit(
    path: string, errorPrefix: string, moveWorkingCopy: boolean, wanted: Wanted, resolution?: DiffTarget,
  ): Promise<ReadFile | undefined> {
    const target = resolution ?? deps.getDiffTarget()
    if (target?.kind !== 'single' || editBusy.has(path)) return undefined
    const { changeId: revId, commitId, isWorkingCopy } = target
    const expect = targetExpect(target)
    editBusy.add(path)
    editError = ''
    try {
      // Read by commit_id, NOT changeId/revId (issue #16). api.fileShow caches
      // by the id it's given; change_id survives rewrites, so a save (fileWrite
      // → snapshot → new commit_id, same change_id) would leave a change_id-keyed
      // entry serving the PRE-save content to the next Edit click. commit_id is
      // content-addressed — the cache stays provably valid, and the editor opens
      // with exactly what the displayed diff (also commit_id-keyed) shows.
      // Mutations (api.edit below) and identity guards keep change_id.
      // The editor's code comes with it: from here on nothing keeps the editor from
      // opening, so one that is called off or can't load hasn't opened at all.
      const [resp, own] = await Promise.all([api.fileShow(commitId, path), isOwnFile(target, path),
        !resolution && (moveWorkingCopy ? import('./FileEditor.svelte') : import('./MergePanel.svelte'))])
      if (!goesOn(revId, !resolution) || !wanted()) return undefined
      if (!own) {
        refuseNotOwn(target, path, errorPrefix)
        return undefined
      }
      // Before moving @: a file we can't write back is no reason to touch it.
      if (resp.lossy) {
        report(notUtf8Message(path))
        return undefined
      }
      if (moveWorkingCopy && !isWorkingCopy) {
        // api.edit is a jj mutation — goes through App's mutation lock to
        // prevent races with keyboard-triggered mutations (e.g. 'u' undo).
        const lock = deps.getMutationLock()
        const edit = async () => operationAnswer(await api.edit(revId, false, expect))
        const result = lock ? await lock(edit) : await edit()
        if (result === undefined) return undefined
        // @ moved, and the editor it was moved for went with the panel.
        if (deps.isGone?.() || !wanted()) {
          report(`Working copy moved to ${revId.slice(0, 8)} to edit ${path}, but its editor closed before it opened.`, 'warning')
          return undefined
        }
      }
      // Post-await identity guard — j/k navigation is possible during await.
      if (!goesOn(revId, !resolution)) return undefined
      return { content: resp.content, readAt: commitId, changeId: realChangeId(target), copy: target.divergent ? commitId : undefined }
    } catch (e) {
      failed(what(errorPrefix, path), e)
      return undefined
    } finally {
      editBusy.delete(path)
    }
  }

  /** Fallback for unparseable conflicts (N-way, git-style) or auto-resolved
   *  races: open the raw FileEditor on the file. FileEditor's save path is
   *  fileWrite-to-@, so a non-@ target must become @ first — this re-runs the
   *  prologue WITH moveWorkingCopy (the editor-opening semantic, same as
   *  startEdit). It is the only resolution-flow step that still moves the
   *  working copy; the actual resolution writes never do (in local mode). */
  async function openEditorFallback(path: string, errorPrefix: string, wanted: Wanted): Promise<boolean> {
    const read = await fetchFileForEdit(path, errorPrefix, true, wanted)
    if (read) openFileEditor(path, read)
    return !!read
  }

  /** Single write path for conflict resolutions (quickResolve + saveMerge).
   *  The @/non-@/SSH strategy lives in conflict-resolve.ts — shared with
   *  merge-controller's save():
   *    @ → api.fileWrite; non-@ local → api.mergeResolve (does NOT move @);
   *    non-@ SSH (501) → explicit jj edit + fileWrite, surfaced via the
   *    error banner ("working copy moved"), never silent.
   *  Returns the commit written when the write succeeded AND the target is still
   *  current, so callers run their post-steps (closeMerge / onfilesaved).
   *  baseCommitId: the commit the conflict was read from; a working-copy write
   *  is refused if the file changed since (content_changed). onChanged: the
   *  caller lets a second attempt overwrite, and does what that takes. */
  async function writeResolution(
    path: string, content: string, errorPrefix: string,
    baseCommitId: string | undefined, sides: MergeSides, onChanged?: () => void,
    // The revision the user acted on, captured at the click: after a read, the
    // live target may be dead with the panel or, after a view change, another one.
    target = deps.getDiffTarget(),
  ): Promise<{ commitId?: string } | false> {
    if (target?.kind !== 'single' || editBusy.has(path)) return false
    const revId = target.changeId
    editBusy.add(path)
    editError = ''
    try {
      const run = () => resolveConflictFile(
        {
          api: { fileWrite: api.fileWrite, mergeResolve: api.mergeResolve, edit: api.edit, resolveSide: api.resolveSide },
          // DiffPanel's @-knowledge is diffTarget.isWorkingCopy (computed by
          // App at navigate time, change_id-derived) — expressed here as the
          // change_id rule conflict-resolve.ts documents.
          getWorkingCopyChangeId: () => (target.isWorkingCopy ? target.changeId : undefined),
          // j/k nav during the await → the SSH fallback must not move @; with
          // the panel gone, it moves @ as asked, and says so below.
          isStale: () => !goesOn(revId, false),
        },
        // effectiveId for non-@ ops: follows rewrites, commit_id when divergent
        // — then bound to it, so a copy rewritten outside isn't brought back.
        {
          changeId: target.changeId, revision: target.changeId, expectChangeId: realChangeId(target), baseCommitId,
          // A divergent row's write to `@` lands on its copy, not on another
          // copy something outside moved `@` to (same change, same bytes).
          expectCommitId: target.divergent ? target.commitId : undefined,
          expect: targetExpect(target),
          // An empty result taking a whole empty side goes to jj's :ours /
          // :theirs, which deletes a file that side deleted.
          sides,
        },
        path, content,
      )
      // jj mutations (resolve/edit) go through App's mutation lock, same as
      // startEdit/discardFile. undefined = blocked (App already warned):
      // resolveConflictFile itself never resolves undefined.
      const lock = deps.getMutationLock()
      const outcome = lock ? await lock(run) : await run()
      if (outcome === undefined) {
        // Blocked after a read: App's refusal says only that something else runs.
        if (deps.isGone?.()) report(`${path} was not resolved: another operation was running. Resolve it again.`, 'warning')
        return false
      }
      if (!outcome.ok) {
        if (outcome.reason === 'error') {
          const e = outcome.error
          const msg = e instanceof Error ? e.message : String(e)
          // The SSH fallback's `jj edit` may have run BEFORE the failure —
          // the working copy moved even though the write failed. Say so too,
          // so the user isn't left with a silently relocated @.
          const moved = outcome.movedWorkingCopy ? movedWorkingCopyText(revId) : ''
          if (deps.isGone?.()) {
            // The panel and its result are gone: no "save again" to offer.
            failed(what(errorPrefix, path), e, moved)
          } else if (apiErrorCode(e) === 'content_changed') {
            // Resolved or edited outside since the conflict was read.
            report(`Not saved — ${msg}.` + (onChanged ? ' Save again to overwrite it (the other version stays in jj evolog).' : '') + (moved && ` ${moved}`))
            onChanged?.()
          } else if (onChanged && apiErrorCode(e) === 'revision_changed') {
            // The 3-pane merge holds the user's result (onChanged = saveMerge),
            // so the diff is held on this revision and its banner stays: say
            // here that no Save can land, rather than hand off to App, whose
            // reload would only report the edits as kept.
            report(`Not saved — ${msg}. Saving again would be refused: copy your result, then close the merge and open the file again.` + (moved && ` ${moved}`))
          } else {
            failed(errorPrefix, e, moved)
          }
        }
        return false
      }
      if (outcome.movedWorkingCopy) {
        // Surface via the existing banner — never silently move @. Survives
        // the post-resolve refresh: the target's change_id is unchanged, so
        // the reset effect takes its sameChange (soft) branch.
        report(`Resolved ${path}; working copy moved to ${revId.slice(0, 8)} (remote mode).`, 'warning')
      } else landed(`Resolved ${path}`)
      // Post-await identity guard: nav during the resolve → the write already
      // happened, but don't run post-steps (reload) for the wrong revision.
      if (!stillOn(revId)) return false
      return { commitId: outcome.commitId }
    } catch (e) {
      report(`${errorPrefix} failed: ${e instanceof Error ? e.message : String(e)}`)
      return false
    } finally {
      editBusy.delete(path)
    }
  }

  /** Open the editor on what fetchFileForEdit read; its Save is based on the
   *  commit that read came from (the bytes the buffer holds), never on
   *  whatever the target is by now. */
  function openFileEditor(path: string, read: ReadFile): void {
    // One that is open already (⧉ Merge on a file that only it can take) keeps its
    // text, so also what that was read from.
    if (editingFiles.has(path)) return deps.revealFile(path)
    // Edit wins over preview — DiffFileView's {#if previewContent} branch
    // precedes the FileEditor branch; a stale preview would hide the editor.
    if (previewContents.has(path)) closePreview(path)
    deps.revealFile(path)
    editFileContents = new Map(editFileContents).set(path, read.content)
    editBases.set(path, { changeId: read.changeId, commitId: read.readAt, copy: read.copy })
    editingFiles.add(path)
  }

  async function startEdit(path: string, wanted: Wanted): Promise<boolean> {
    // Editor-opening path: moving @ to the target is the expected semantic —
    // the editor's Save writes via fileWrite-to-@.
    const read = await fetchFileForEdit(path, 'Edit', true, wanted)
    if (read) openFileEditor(path, read)
    return !!read
  }

  async function togglePreview(path: string) {
    if (previewContents.has(path)) return closePreview(path)
    if (editingFiles.has(path)) return // it would take the open editor's place, and its text
    const revId = previewCommitId()
    if (!revId || editBusy.has(path)) return
    deps.revealFile(path)
    if (IMAGE_RE.test(path)) {
      previewContents = new Map(previewContents).set(path, '')
      return
    }
    const gen = previewGen
    editBusy.add(path)
    try {
      const { content } = await api.fileShow(revId, path)
      // Live previewCommitId() re-read mirrors the original's live $derived
      // comparison — covers commit_id churn that doesn't bump the gen.
      if (gen !== previewGen || previewCommitId() !== revId) return
      previewContents = new Map(previewContents).set(path, content)
      dropError('preview', path)
    } catch (e) {
      if (gen !== previewGen) return
      editError = `Preview failed: ${e instanceof Error ? e.message : String(e)}`
      mootable = { of: 'preview', path, text: editError }
    } finally {
      editBusy.delete(path)
    }
  }

  async function startMerge(path: string, wanted: Wanted): Promise<boolean> {
    // Pure read — opening the 3-pane editor no longer moves @; the eventual
    // save goes through writeResolution (conflict-resolve.ts strategy). It
    // comes BEFORE the discard question: fetchFileForEdit's identity guards
    // drop a stale result, and asking only once Merge is sure to open means
    // an agreement is always followed, in the same tick, by the discard —
    // nothing typed during the read goes unasked, and a read that fails or
    // falls back to the raw editor leaves no "agreed" mark on buffers that
    // live on.
    const read = await fetchFileForEdit(path, 'Merge', false, wanted)
    if (!read) return false
    const sides = reconstructSides(read.content)
    // Unparseable (N-way, git-style) OR auto-resolved race (conflict_sides
    // said 2 but jj resolved between /api/files and here → all identical)
    // → fall back to raw FileEditor (which DOES need @ at the target).
    if (!sides || sides.ours === sides.theirs) return openEditorFallback(path, 'Merge', wanted)
    // Entering merge clears ALL in-progress file editors — MergePanel takes
    // over .panel-content entirely. Ask now, synchronously before the takeover.
    if (!(deps.confirmDiscard?.(EDITOR_KEY.file(path)) ?? true)) return false
    editingFiles.clear()
    editFileContents = new Map()
    mergeSides = sides
    mergingPath = path
    mergeBase = read.readAt
    mergeOverwrite = false
    return true
  }

  function closeMerge() {
    if (mergingPath) dropError('save', mergingPath)
    mergeSides = null
    mergingPath = null
    mergeBase = undefined
  }

  /** One-click whole-file resolve to ours/theirs WITHOUT the 3-pane editor —
   *  the common "just take my/their side" case. Writes the full reconstructed
   *  side (sides.ours/theirs), NOT planTake's incremental block surgery — no
   *  per-block position tracking is needed when the whole side is the answer.
   *  Fetches WITHOUT moving @ (pure read), then writes via writeResolution
   *  (conflict-resolve.ts: @ → fileWrite, non-@ local → mergeResolve, non-@
   *  SSH → explicit jj-edit fallback). N-way / git-style / auto-resolved-race
   *  → fall back to the editor, same as startMerge. */
  async function quickResolve(path: string, side: 'ours' | 'theirs'): Promise<boolean | void> {
    const target = deps.getDiffTarget() // bound at the click: see writeResolution
    const read = await fetchFileForEdit(path, 'Resolve', false, () => true, target)
    if (!read) return
    const sides = reconstructSides(read.content)
    if (!sides || sides.ours === sides.theirs) {
      // The editor it would fall back to went with the panel.
      if (deps.isGone?.()) return report(`${path} was not resolved: it needs the editor. Open it again to resolve it.`, 'warning')
      let opened = false
      await onShown(path, async w => opened = await openEditorFallback(path, 'Resolve', w), true)
      return opened
    }
    // Modify/delete conflicts: jj materializes the deleted side as empty, so
    // reconstructSides yields '' for it — as it does for a side that emptied
    // the file. writeResolution hands that '' to jj's own :ours/:theirs
    // (conflict-resolve.ts), which deletes or empties the file as that side has it.
    const chosen = side === 'ours' ? sides.ours : sides.theirs
    if (!await writeResolution(path, withEol(chosen, sides.eol), 'Resolve', read.readAt, sides, undefined, target)) return
    await deps.getOnFileSaved()?.()
  }

  async function saveMerge(content: string, written?: () => boolean): Promise<boolean> {
    const path = mergingPath
    if (!path) return false
    const sides = mergeSides
    if (!sides) return false
    const saved = await writeResolution(path, content, 'Save', mergeOverwrite ? undefined : mergeBase, sides, () => { mergeOverwrite = true })
    if (!saved) {
      mootable = { of: 'save', path, text: editError }
      return false
    }
    if (written?.() ?? true) closeMerge()
    else {
      // Without that commit the next save is refused once, not unchecked.
      mergeBase = saved.commitId ?? mergeBase
      mergeOverwrite = false
      const t = deps.getDiffTarget()
      // Off the working copy the write is `jj resolve`, which takes a conflict only.
      // (Moved there over SSH, which the banner already says, it can be saved again.)
      if (t?.kind === 'single' && !t.isWorkingCopy && !editError) {
        editError = `Saved, without what you typed during the save. ${path} has no conflict to save to any more: copy that text, then close the merge and use Edit.`
      }
    }
    await deps.getOnFileSaved()?.()
    return true
  }

  function clearEditState(path: string): void {
    editingFiles.delete(path)
    editBases.delete(path)
    const next = new Map(editFileContents)
    next.delete(path)
    editFileContents = next
  }

  async function saveFile(path: string, content: string, written?: () => boolean) {
    const target = deps.getDiffTarget()
    if (editBusy.has(path) || target?.kind !== 'single') return
    const revId = target.changeId
    const base = editBases.get(path)
    editBusy.add(path)
    editError = ''
    try {
      const write = async () => operationAnswer(await api.fileWrite(path, content, {
        expectChangeId: base?.changeId,
        expectCommitId: base?.copy,
        baseCommitId: base?.overwrite ? undefined : base?.commitId,
      }))
      const lock = deps.getMutationLock()
      const result = lock ? await lock(write) : await write()
      if (result === undefined) return
      // Guard: display target may have changed during the await (navigation)
      if (!stillOn(revId)) return landed(`Saved ${path}`)
      if (written?.() ?? true) clearEditState(path)
      else editBases.set(path, { ...base, commitId: result.commit_id ?? base?.commitId ?? '', overwrite: false, unanswered: undefined })
      // Reload to show updated diff. Scroll position is preserved by the
      // stale-while-revalidate pattern in the panel-content {#if} — it keeps
      // showing the old diff until the new one arrives, and the keyed {#each}
      // maintains DiffFileView component instances across the swap.
      await deps.getOnFileSaved()?.()
    } catch (e) {
      const msg = e instanceof Error ? e.message : String(e)
      // Gone: the editor went with the panel, its text with it, so there is no
      // "save again" or "your text is still here" to say.
      if (deps.isGone?.()) return failed(what('Save', path), e)
      // The same text was sent before, and no answer came: this refuses only the new press.
      const notDone = base?.unanswered === content ? 'It may have been saved already' : 'Not saved'
      switch (apiErrorCode(e)) {
        case ANSWER_CUT:
          if (base) base.unanswered = content
          failed(`Save ${path}`, e, 'Your text is still here; save again to make sure.')
          break
        case 'content_changed':
          if (base) base.overwrite = true
          report(`${notDone} — ${msg}. Save again to overwrite it (the other version stays in jj evolog).`)
          break
        case 'wc_moved':
          report(`${notDone} — ${msg}. Your text in ${path} is still here; jj edit back to it to save.`)
          break
        default:
          report(`Save ${path} failed: ${msg}`)
      }
      mootable = { of: 'save', path, text: editError }
    } finally {
      editBusy.delete(path)
    }
  }

  function cancelEdit(path: string) {
    clearEditState(path)
    dropError('save', path)
  }

  function bumpPreviewGen() {
    previewGen++
  }

  function clearPreviews() {
    // Unconditional bump — an in-flight fetch may be the ONLY pending preview
    // (map empty now, would populate post-resolve). The size read is untracked
    // so effects calling this don't pick up previewContents as a dependency
    // (preserves the pre-extraction inline untrack).
    previewGen++
    if (untrack(() => previewContents.size) > 0) previewContents = new Map()
  }

  function reset() {
    // Self-contained: bump the gen so any in-flight preview fetch bounces even
    // if the caller forgot bumpPreviewGen(). DiffPanel's nav-reset effect bumps
    // before branching too — the double bump is harmless (barrier checks
    // inequality, not count).
    previewGen++
    editingFiles.clear()
    editBases.clear()
    editFileContents = new Map()
    editBusy.clear()
    editError = ''
    previewContents = new Map()
    mergeSides = null
    mergingPath = null
    mergeBase = undefined
  }

  return {
    get editingFiles(): ReadonlySet<string> { return editingFiles },
    get editBusy(): ReadonlySet<string> { return editBusy },
    get editFileContents(): ReadonlyMap<string, string> { return editFileContents },
    get previewContents(): ReadonlyMap<string, string> { return previewContents },
    get mergeSides() { return mergeSides },
    get mergingPath() { return mergingPath },
    get editError() { return editError },
    set editError(v: string) { editError = v },

    startEdit: path => onShown(path, wanted => startEdit(path, wanted), true),
    openOwnFile: (path, ...rest) => onShown(path, () => openOwnFile(path, ...rest)),
    togglePreview,
    closePreview,
    startMerge: path => onShown(path, wanted => startMerge(path, wanted), true),
    closeMerge,
    quickResolve: (path, side) => onShown(path, () => quickResolve(path, side)),
    saveMerge,
    saveFile,
    cancelEdit,
    discardFile,

    bumpPreviewGen,
    clearPreviews,
    refreshPreviews,
    reset,
  }
}
