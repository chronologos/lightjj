<script module lang="ts">
  // Module-scope: survives the per-tab {#key} remount in AppShell.
  // Without this guard, switching tabs re-runs the welcome check and re-opens
  // the modal if tutorialVersion hasn't been persisted yet (user hasn't clicked).
  let welcomeCheckDone = false

  /** Snapshot of App's UI state, captured on tab-switch-away and rehydrated
   *  into a fresh mount. The {#key} remount still fires (SSE/lifecycle stay
   *  correct); this just restores cursor position + scroll. Inline modes
   *  (rebase/squash/split/describe) are intentionally NOT preserved — a
   *  half-complete operation across tabs is a footgun. */
  export interface TabState {
    /** Cursor identity (effectiveId of the selected revision), not an index —
     *  the log can shift under a backgrounded tab, and an index snapshot would
     *  silently re-bind to whatever row lands at that position. */
    selectedId: string | null
    revsetFilter: string
    activeView: 'log' | 'branches'
    diffScrollTop: number
    /** ONE-SHOT mount intent (routable URL, issue #35 — AppShell seeds it from
     *  `?change=`): select this change/commit id (full or unique prefix) after
     *  the first log load, auto-widening the revset once on a miss. Distinct
     *  from `selectedId` (an exact effectiveId with silent @-fallback). Never
     *  emitted by getState(), so a tab-switch-back can't re-apply it. */
    selectRef?: string
    /** ONE-SHOT companion (`?path=`): scroll the selected revision's diff to
     *  this file once it loads. Same getState() exclusion. */
    selectPath?: string
  }
</script>

<script lang="ts">
  import type { Snippet } from 'svelte'
  import { untrack, onDestroy, tick } from 'svelte'
  import { SvelteSet } from 'svelte/reactivity'

  let {
    tabBar, shellBar, onOpenTab, initialState, initialWsName,
    tabs = [], onSwitchTab, onOpenWorkspaceMenu, onSshMode, onLeftBehind,
  }: {
    tabBar?: Snippet
    /** AppShell's own message bar, stacked on this App's so neither hides the other. */
    shellBar?: Snippet
    onOpenTab?: (path: string) => void
    initialState?: TabState
    /** The active tab's wsName from GET /tabs — seeds currentWorkspace so it's
     *  known immediately during the {#key} remount while api.workspaces() is in
     *  flight (used by the RevisionGraph badge menu's current-workspace check). */
    initialWsName?: string
    /** The open tab list (AppShell state) — powers the Cmd+K "Switch to repo"
     *  palette entries (one per distinct open repo group). */
    tabs?: TabInfo[]
    /** Switch to a tab by id (Cmd+K "Switch to repo"). */
    onSwitchTab?: (id: string) => void
    /** `w` key → open the active tab's workspace menu (hosted by AppShell). */
    onOpenWorkspaceMenu?: () => void
    /** Report session SSH mode up to AppShell (gates its Add-workspace item). */
    onSshMode?: (ssh: boolean) => void
    /** Where this App's messages go once it is destroyed: an operation it started
     *  can land after a tab switch remounted App ({#key} in AppShell), and its
     *  outcome would otherwise be set in a bar nobody sees. Read once, at mount:
     *  AppShell's callback names the tab this App was mounted on. */
    onLeftBehind?: (m: Message) => void
  } = $props()

  /** Whether an inline mode (rebase/squash/split/megamerge) is active. Read by
   *  AppShell when building the tab/workspace menu — opening or switching a tab
   *  remounts App and silently drops a half-configured mode, so those items are
   *  disabled while one is in progress. */
  export function inInlineMode(): boolean {
    return inlineMode
  }

  // initialState is read once, at mount: AppShell remounts App ({#key}) for
  // every tab it shows. untrack() silences Svelte's state_referenced_locally
  // warning; we DO want the mount-time snapshot.
  const init = untrack(() => initialState)

  import { api, diffTargetKey, effectiveId, idRevset, pinRevision, prLabel, prNoun, multiRevset, getCached, prefetchRevision, onStale, onStaleWC, onPollFail, onSSEState, onNavigate, wireAutoRefresh, clearAllCaches, bookmarkPushFlags, agentBaseURL, type LogEntry, type FileChange, type OpEntry, type EvologEntry, type Workspace, type Alias, type PullRequest, type DiffTarget, type Bookmark, type RemoteVisibility, type MutationResult, type RemotesResponse, type RevsetSymbols, type StaleImmutableGroup, type NavigatePayload, type TabInfo, type Expect, commitIdOperandsExpect, idOperandsExpect } from './lib/api'
  import { groupTabs } from './lib/tab-groups'
  import RevsetInput from './lib/RevsetInput.svelte'
  import { REVSET_FUNCTIONS, aliasDoc, type RevsetSources } from './lib/revset-complete'
  import { changeLink, findRevisionIndexByRef, isRevisionIdLike, locatorRevset } from './lib/url-intent'
  import { canCreatePR, bookmarkHeadRepo, bookmarkRemotes, matchPRs, prCompareUrl, prHeadRepo, forgetOp, forgetRemotes } from './lib/bookmark-sync'
  import MessageBar, { errorMessage, SUCCESS_CLEAR_MS, type Message } from './lib/MessageBar.svelte'
  import { clearDiffCaches, parseDiffSettled } from './lib/diff-cache'
  import { withRenameSources } from './lib/diff-parser'
  import { planReturnCheck, afterSquash, returnedFiles, withoutMovedDeletions, type ReturnCheck } from './lib/squash-returned'
  import { ANSWER_CUT, noAnswer, operationAnswer, apiErrorCode, StreamError } from './lib/api-error'
  import { bindTab, getActiveBase } from './lib/tab-scope'
  import { aliasRunIn, trackAliasRun } from './lib/alias-runs.svelte'
  import { notUtf8Message } from './lib/eol'
  import { createUnsaved, EDITOR_KEY, provideUnsaved, type OnItsWay, type UnsavedHandle } from './lib/unsaved'
  import TypeAhead from './lib/TypeAhead.svelte'
  import { hunkKey, fileSelectionState, planHunkSpec, resolvePlan, normalizeFileType } from './lib/hunk-apply'
  import type { PaletteCommand } from './lib/CommandPalette.svelte'
  import StatusBar from './lib/StatusBar.svelte'
  import CommandPalette from './lib/CommandPalette.svelte'
  import RevisionGraph from './lib/RevisionGraph.svelte'
  import DiffPanel from './lib/DiffPanel.svelte'
  import RevisionHeader from './lib/RevisionHeader.svelte'
  import EvologPanel from './lib/EvologPanel.svelte'
  import { startResizeDrag } from './lib/drag-resize'
  import OplogPanel from './lib/OplogPanel.svelte'
  import BookmarkModal, { type BookmarkOp } from './lib/BookmarkModal.svelte'
  import BookmarksPanel, { type BookmarkRowActions } from './lib/BookmarksPanel.svelte'
  import BookmarkInput from './lib/BookmarkInput.svelte'
  import DestinationInput from './lib/DestinationInput.svelte'
  import GitModal from './lib/GitModal.svelte'
  import ContextMenu, { type ContextMenuItem, type ContextMenuHandler } from './lib/ContextMenu.svelte'
  import DivergencePanel from './lib/DivergencePanel.svelte'
  import { executeKeepPlan, KeepStopped, keepStoppedText, changedOutside, splitIdentity, squashDivergent, abandonMutable, type DivergenceActionResult } from './lib/divergence-actions'
  import { createRebaseMode, createSquashMode, createSplitMode, createMegamergeMode, createDivergenceMode, createFileSelection, targetModeLabel, type ModeKind } from './lib/modes.svelte'
  import { planRecoverAll, recoverAllMessage } from './lib/workspace-recovery'
  import { routeKeydown, isChord, isInInput, isTextField, type ActiveView } from './lib/keyboard-gate'
  import { computeSlide, type SlideDir } from './lib/slide'
  import { createLoader } from './lib/loader.svelte'
  import { createOpSync, type OpSyncOptions } from './lib/op-sync.svelte'
  import { createRevisionNavigator } from './lib/revision-navigator.svelte'
  import { createCommentVisibility } from './lib/comment-visibility.svelte'
  import { config, FONT_SIZE_MIN, FONT_SIZE_MAX, FONT_SIZE_DEFAULT } from './lib/config.svelte'
  import { THEMES, isThemeDark, loadGhosttyThemes, applyGhosttyTheme, type GhosttyTheme } from './lib/themes'
  import { APP_VERSION, CURRENT_RELEASE_URL, RELEASES_URL, parseSemver, semverGt, semverMinorGt, checkForUpdate, type Semver, type UpdateInfo } from './lib/version'
  import type { TutorialFeature } from './lib/tutorial-content'
  import WelcomeModal from './lib/WelcomeModal.svelte'
  import ConfigModal from './lib/ConfigModal.svelte'
  import { bookmarkRevset, buildVisibilityRevset, syncVisibility } from './lib/remote-visibility'
  import ConflictQueue from './lib/ConflictQueue.svelte'
  import FileHistoryPanel from './lib/FileHistoryPanel.svelte'
  import type { RevisionRef } from './lib/file-history'
  import FileTreePanel from './lib/FileTreePanel.svelte'
  import { createMergeController } from './lib/merge-controller.svelte'
  import type { DocSession } from './lib/doc-session.svelte'

  // --- Global state ---
  // initialState-hydrated vars: restored on tab-switch-back via AppShell's
  // snapshot. Everything else starts fresh on mount.
  //
  // Cursor IDENTITY — effectiveId (change_id; commit_id for divergent/hidden)
  // of the selected revision. The index is DERIVED from this (`selectedIndex`
  // in the Derived section below): a refresh that inserts/removes rows shifts
  // positions, but the cursor stays on the same revision and the diff panel
  // never silently re-binds to a different one. All selection writes go
  // through selectRevision/selectRevisionCursorOnly/loadLog reconciliation.
  let selectedId: string | null = $state(init?.selectedId ?? null)
  // revsetFilter is what was SUBMITTED (every log load uses it); revsetDraft is the
  // input's text. A background refresh must not submit a half-typed expression.
  let revsetFilter: string = $state(init?.revsetFilter ?? '')
  let revsetDraft: string = $state(init?.revsetFilter ?? '')
  // The last filter asked for, when it got no answer: the rows, and so
  // revsetFilter, are still the previous one's (keepRowsFilter).
  let unansweredRevset: string | null = null
  /** `asked`: false for a filter that nobody at this window chose (another window's
   *  eye, an agent): text being typed over the old one stays in the input. */
  function setRevset(revset: string, asked = true) {
    if (asked || revsetDraft === (unansweredRevset ?? revsetFilter)) revsetDraft = revset
    revsetFilter = revset
    unansweredRevset = null
  }
  // 0 = nothing to restore: a fresh mount's diff panel is already at the top,
  // and a forced late setScrollTop(0) would clobber a selectPath file scroll.
  let pendingScrollRestore: number | null = init?.diffScrollTop || null

  // Single user-facing message surface. Replaces error/lastAction/commandOutput.
  let message: Message | null = $state(null)
  let messageExpanded: boolean = $state(false)
  let messageClearTimer: number | undefined

  // Server's snapshotLoop detects stale-WC and pushes SSE; SSH mode detects
  // via api.snapshot() error. Either way onStaleWC fires. Non-dismissable —
  // the bar is a fixed overlay (doesn't block the graph), and the condition
  // persists until fixed. "Update stale" button or CLI recovery clears it.
  let workspaceStale = $state(false)

  // Persistent poll/snapshot-failure state. String = failing with that error
  // text; null = healthy. Set via onPollFail (server broadcasts after ≥ 5
  // consecutive errors in either snapshotLoop or sshPollLoop). Surfaced as a
  // MessageBar warning; when the error text mentions index.lock, the warning
  // includes a "Delete git lockfile" action. Auto-clears on recovery.
  let pollFailError = $state<string | null>(null)

  // Stale immutable detection — force-push leftovers. Refreshed after git
  // fetch/push (handleGitOp's after hook) and by staleImmSync's throttled
  // op-id staleness; cleared optimistically after cleanup. keepValueOnError:
  // detection is best-effort, a failed scan keeps the last known groups.
  const staleImm = createLoader(() => api.staleImmutable(), [] as StaleImmutableGroup[], undefined, { keepValueOnError: true })
  let staleImmutableGroups = $derived(staleImm.value)

  let updateInfo: UpdateInfo | null = $state(null)
  checkForUpdate().then(info => { updateInfo = info })

  // The description/commit editor. The TARGET is part of the state: saves go to
  // targetId, and the editor is visible only while that revision is selected — so
  // no refresh, filter or agent navigate can re-bind a draft to another revision.
  // A dirty draft survives navigation (it reappears when you come back).
  // baseCommitId: the commit the prefill was read from, sent with the save so
  // a description changed outside meanwhile is refused instead of overwritten.
  // Cleared by that refusal: the next save overwrites (FileEditor's rule).
  // focus: the user is at it, so it takes the focus when mounted and a log load
  // leaves it in place (idInEdit). Cleared when they ask for another revision or
  // list, set again by typing.
  interface DescEdit { kind: 'describe' | 'commit'; targetId: string; prefill: string; draft: string; focus: boolean; hiddenNoted?: boolean; baseCommitId?: string
    /** The text of a commit sent from here whose answer was lost (settleCommit). */
    unanswered?: string
    /** The same of a describe. */
    unansweredSave?: string }
  let descEdit = $state<DescEdit | null>(null)
  const descEditDirty = () => descEdit !== null && descEdit.draft !== descEdit.prefill

  let checkedRevisions = new SvelteSet<string>()
  let lastCheckedIndex: number = $state(-1)
  // navDebounceTimer + navRafId moved to revision-navigator — nav.cancelSchedule()
  // clears both. App keeps evologDebounceTimer (separate panel, separate timer).
  let evologDebounceTimer: number | undefined
  let evologOpen: boolean = $state(false)
  let oplogOpen: boolean = $state(false)
  let welcomeOpen: boolean = $state(false)
  let welcomeTitle: string = $state('')

  // Set in onDestroy. An App is destroyed by a tab switch (AppShell's {#key}
  // remount) while operations it started may still be out; when one lands, its
  // follow-up code runs on. From then on api.* addresses the new tab and every
  // $derived here is dead, so that code ends at the gates that read this: its
  // message goes to the shell (setMessage), it leaves the focus alone
  // (blurActiveInput), and it starts no request or selection (op-sync's
  // refresh, selectRevision, prefetchNeighbour, and the steps after an await
  // that check it).
  let destroyed = false
  const leftBehind = untrack(() => onLeftBehind)

  // --- Message helpers (defined early — loaders need showError) ---
  // Single message at a time; next mutation clears via withMutation.
  // Success auto-clears after 3s unless expanded (user is reading details).
  function setMessage(m: Message | null) {
    // Gone: this bar went with the App. The outcome goes to the shell's, minus an
    // action button, whose handler is this dead App's. A clear has nothing to clear.
    if (destroyed) {
      if (m) leftBehind?.({ kind: m.kind, text: m.text, details: m.details })
      return
    }
    clearTimeout(messageClearTimer)
    unread = null
    message = m
    messageExpanded = false
    if (m?.kind === 'success') {
      messageClearTimer = setTimeout(() => { if (!messageExpanded) message = null }, SUCCESS_CLEAR_MS)
    }
  }
  // Mirrors isStaleWCError server-side. Mutation-failure detection: if the
  // user tries abandon/rebase/etc. while the WC is stale, jj fails with this
  // error. Without this hook the user sees a generic red error and no
  // "Update stale" button (workspaceStale only gets set via the snapshot
  // paths — 5s loop in local mode, tab-focus in SSH). After dismissing the
  // error, displayMessage shows staleWCMessage → button appears.
  const STALE_WC_PATTERNS = [
    'working copy is stale',
    "Could not read working copy's operation",
  ]
  function showError(e: unknown) {
    const msg = errorMessage(e)
    if (STALE_WC_PATTERNS.some(p => msg.text.includes(p) || msg.details?.includes(p))) workspaceStale = true
    setMessage(msg)
  }
  const dismissMessage = () => setMessage(null)
  /** A read's failure: once this App is gone, nobody is looking at what it read
   *  (a closed tab's reads fail as it goes), so it isn't news for the shell. An
   *  operation's outcome goes through showError/setMessage. */
  const showReadError = (e: unknown) => { if (!destroyed) showError(e) }
  /** The message says that a loader of `what` got no answer; `over` is the one it
   *  was added to. setMessage clears it. */
  let unread: { what: string; over: Message | null } | null = null
  /** Adds `text` to `over`, whose news the page can't get again, or says it alone. */
  const alsoSay = (over: Message | null, text: string) => setMessage(over
    ? { ...over, kind: over.kind === 'success' ? 'warning' : over.kind, text: `${over.text.replace(/\.$/, '')}. ${text}` }
    : { kind: 'error', text })
  /** showReadError for a loader of `what`. A loader runs by itself, so a lost
   *  connection (noAnswer) is added to what an operation has just said ("may have
   *  completed") instead of replacing it: that is news the page can't get again. */
  const showLoadError = (what: string) => (e: unknown) => {
    if (destroyed || !noAnswer(e)) return showReadError(e)
    const over = unread ? unread.over : message
    const text = apiErrorCode(e) === 'server_restarted' ? `lightjj restarted, so ${what} couldn't load: try again`
      : `${what[0].toUpperCase()}${what.slice(1)} couldn't load: ${errorMessage(e).text}`
    alsoSay(over, text)
    unread = { what, over }
  }

  // --- Data loaders ---
  // Each loader owns its value, loading flag, and race-condition-safe generation
  // counter. See loader.svelte.ts for semantics. Aliases below preserve existing
  // names for backward-compatible reads throughout the component + templates.
  // `landed` runs when the response is back, just before the loader applies it:
  // what loadLog needs to know of the page from before the reload's own render.
  // `rowsStay`: there is no answer, so nothing on the page changes.
  const log = createLoader(async (revset: string | undefined, landed: (rowsStay: boolean) => void) => {
    let rowsStay = false
    try { return await api.log(revset) } catch (e) { rowsStay = noAnswer(e); throw e } finally { landed(rowsStay) }
  }, [] as LogEntry[], e => { keepRowsFilter(); showLoadError('the revision list')(e) }, { keepValueOnError: noAnswer })
  // The displayed diff/files/description live in revision-navigator.svelte.ts.
  const nav = createRevisionNavigator({ onError: showLoadError('the diff'), onSettled: prefetchNeighbour })
  // A log load landed while the cursor had to stay: an editor in the diff panel was
  // in use (idInEdit), or a mode or a dialog acted on the cursor's row (cursorInUse).
  // That load changed the rows but left the cursor, the diff and the header; `then`
  // is the revision a jump asked for meanwhile, selected once the editor closes and
  // the mode or dialog ends. `row` is the last row of the revision that the header
  // names, for when the list has it no longer. `note` is what was said
  // of the editor, null once nothing had to be. `due`: no editor is in use, so it
  // ends with the mode or dialog. `path`: the file that a link opens in `then`.
  interface Held { row: LogEntry; then: string | null; note: string | null; due: boolean; path?: string }
  let held = $state.raw<Held | null>(null)
  // The editor that was asked for and isn't there yet; TypeAhead has the keys for it.
  let onItsWay = $state.raw<{ editor: OnItsWay; failed: boolean } | null>(null)
  let typeAheadRef: ReturnType<typeof TypeAhead> | undefined = $state()
  const unsaved = createUnsaved({
    onRelease: () => queueMicrotask(releaseHeld),
    onItsWay: (editor, failed) => { onItsWay = editor && { editor, failed } },
    covers: editor => { if (anyModalOpen) beneath = editor; return cursorInUse() },
  })
  provideUnsaved(unsaved)
  const descUnsaved = unsaved.register({ label: () => 'the description', lostOn: 'tab', dirty: () => descEditDirty() })
  /** Every way out of the description editor (Cancel, Escape in it, Escape
   *  from elsewhere) asks before dropping a typed draft. */
  function cancelDescEdit() {
    if (descUnsaved.confirmDiscard()) descEdit = null
  }
  $effect(() => {
    const onUnload = (e: BeforeUnloadEvent) => { if (unsaved.any('tab')) e.preventDefault() }
    addEventListener('beforeunload', onUnload)
    return () => removeEventListener('beforeunload', onUnload)
  })
  export const confirmLeaveTab = () => unsaved.confirmDiscard('tab')
  const { singleTarget } = nav
  const commentVis = createCommentVisibility()
  const oplog = createLoader(() => api.oplog(50), [] as OpEntry[], undefined, { keepValueOnError: noAnswer })
  // Value carries the id it was fetched for: the panel renders and restores
  // against what's LOADED, never the cursor (which is ahead during the fetch).
  const EVOLOG = 'the evolution log'
  const evolog = createLoader(
    async (id: string) => ({ id, entries: await api.evolog(id) }),
    { id: '', entries: [] as EvologEntry[] }, showLoadError(EVOLOG),
    { keepValueOnError: (e, id): boolean => noAnswer(e) && id === evolog.value.id })
  const bookmarksPanel = createLoader(() => api.bookmarks(), [] as Bookmark[], undefined, { keepValueOnError: noAnswer })

  // config.remoteVisibility is keyed by repo_path so tab A's toggles don't
  // bleed into tab B. repoPath arrives via loadInfo() — until then the slice
  // reads {} (no-remotes-visible) which is the feature's default anyway.
  let repoPath = $state('')
  let repoVisibility = $derived(config.remoteVisibility[repoPath] ?? {})
  // The eyes add remote bookmarks to the default log (revsets.log; jj's own
  // default, the Default chip, until /api/info lands), never replace it.
  // $derived.by thunk: configuredLogRevset and STATIC_PRESETS are declared below.
  // It depends on the config alone, never on the bookmark list: a fetch must
  // not change it (see buildVisibilityRevset).
  let visibilityBase = $derived.by(() => configuredLogRevset || STATIC_PRESETS.find(p => p.key === 'default')!.revset)
  let visibilityRevset = $derived(buildVisibilityRevset(repoVisibility, visibilityBase))

  // Smart views — preset chips below the revset input. Click → applyRevsetExample.
  // Module-const: zero reactive deps, viewLabel loop adds no tracking.
  // Ordered scope-narrow → scope-broad (WIP ⊂ My work ⊂ Default ⊂ All), then
  // the two triage filters, then the dynamic PRs chip (rendered after this
  // list). desc is the human-readable half of the tooltip; the revset is
  // appended on a second line so power users can copy/learn the syntax.
  const STATIC_PRESETS = [
    { key: 'wip',       label: 'WIP',       revset: 'trunk()..@',
      desc: 'Your current stack — commits between trunk and the working copy' },
    { key: 'mine',      label: 'My work',   revset: 'mine() & mutable()',
      desc: 'All mutable commits you authored, across stacks' },
    // jj's built-in default (what you get with no revsets.log config).
    // Config-independent — useful when a custom revsets.log uses mine() and
    // a bot-authored commit holding your bookmark drops out.
    { key: 'default',   label: 'Default',   revset: 'present(@) | ancestors(immutable_heads().., 2) | present(trunk())',
      desc: "jj's built-in log view (trunk + working copy + recent heads), ignoring any custom revsets.log" },
    // ~ root() drops the virtual root commit. Bounded by the backend's 500-row
    // limit; all() is set enumeration (no per-commit predicate) so it stays
    // fast even on huge histories.
    { key: 'all',       label: 'All',       revset: 'all() ~ root()',
      desc: 'Every visible commit (most recent 500)' },
    // & mutable() is a 60× speedup on large repos (conflicts() alone is
    // O(commits×tree-check) — see internal/jj/commands.go ConflictList for the
    // same gate on the backend). Semantically lossless: an immutable conflict
    // can't be resolved anyway.
    { key: 'conflicts', label: 'Conflicts', revset: 'conflicts() & mutable()',
      desc: 'Mutable commits with unresolved merge conflicts' },
    { key: 'divergent', label: 'Divergent', revset: '(divergent() & mutable())::',
      desc: 'Divergent changes (same change_id, different commit_ids) and their descendants' },
  ] as const

  // The only dynamic preset. Empty list → '' (chip hidden by {#if}, never
  // hits jj). bookmarkRevset names the bookmark (not a tag of its name).
  // $derived.by thunk sidesteps TDZ (pullRequests declared at ~:286).
  // A PR can outlive its local bookmark (deleted after merge, or the
  // bookmark only exists @origin): bookmarks() of a missing one is empty,
  // where a symbol would fail the whole chip ("Revision X doesn't exist").
  const prsRevset = $derived.by(() =>
    myPullRequests.length === 0
      ? ''
      : `ancestors(${myPullRequests.map(p => bookmarkRevset(p.bookmark)).join(' | ')}, 3) | @`
  )

  // Label for RevisionGraph's header badge. null = default log (no badge).
  // Pure string-match on revsetFilter — a preset's identity IS its revset
  // string. No separate appliedPresetKey: every revsetFilter write site
  // (oninput, clearRevsetFilter, visibility effect, jumpToBookmark, tab-restore)
  // would be a desync bug site. Editing the applied revset → 'Custom' is
  // correct: user is customizing.
  const viewLabel = $derived.by(() => {
    if (revsetFilter === '' || revsetFilter === visibilityRevset) return null
    for (const p of STATIC_PRESETS) if (revsetFilter === p.revset) return p.label
    if (prsRevset !== '' && revsetFilter === prsRevset) return 'PRs'
    return 'Custom'
  })
  // Sync revsetFilter to visibility changes that didn't come from this
  // window's eyes: the saved eyes arriving at mount, another window's toggle
  // (config's storage sync). The eyes here submit through onVisibilityChange,
  // which asks first; by the time this runs the filter already holds the new
  // revset, so it sees nothing to do. Decision logic extracted to
  // syncVisibility() (remote-visibility.ts) for table-driven testing; see
  // remote-visibility.test.ts for the transition table.
  let prevVisibilityRevset: string | undefined = undefined
  $effect(() => {
    const vr = visibilityRevset
    untrack(() => {
      const { nextPrev, apply } = syncVisibility(vr, prevVisibilityRevset,
        unansweredRevset === prevVisibilityRevset ? unansweredRevset! : revsetFilter)
      prevVisibilityRevset = nextPrev
      if (apply === null || apply === revsetFilter) return
      // A frozen mode keeps the log as it is (and it reads Custom). An editor in
      // use doesn't: the load leaves it in place (idInEdit).
      if (diffFrozen) return
      setRevset(apply, false)
      handleRevsetSubmit()
    })
  })

  // An eye in the Branches panel. While the log shows the eyes' view, the eye
  // changes it as a submit would: asking first, and before the eye moves, so
  // a kept edit leaves both the eye and the log as they were. An eye whose view
  // got no answer has moved, so the next one still brings the log along.
  async function onVisibilityChange(vis: RemoteVisibility) {
    // loadInfo() may have failed at mount (SSH slow-start); retry once
    // here so toggles work after recovery instead of silently dropping.
    if (!repoPath) await loadInfo()
    if (!repoPath) return  // still failed — drop rather than write under '' key
    const next = buildVisibilityRevset(vis, visibilityBase)
    const follow = unansweredRevset === visibilityRevset || (revsetFilter === visibilityRevset && next !== revsetFilter)
    if (follow && !mayChangeRevset()) return
    config.remoteVisibility = { ...config.remoteVisibility, [repoPath]: vis }
    if (follow) void submitRevset(next)
  }

  // The panel lives in the log view; the graph badge is clickable from branches.
  // It takes the diff's place, unmounting every editor there, so it asks first.
  function openDivergence(changeId: string) {
    if (activeView !== 'log' && !goLog()) return
    if (!unsaved.confirmDiscard('selection')) return
    divergence.enter(changeId)
  }

  // Abort predicate for nav.navigateDeferred — checked when the debounce fires.
  // User checking a revision during the fetch means the multi-check $effect
  // below already fired; don't clobber it.
  const hasChecked = () => checkedRevisions.size > 0

  let revisions = $derived(log.value)
  let loading = $derived(log.loading)
  let diffContent = $derived(nav.diffText)
  let diffLoading = $derived(nav.diffLoading)
  // What's LOADED, not what's selected. Passed to DiffPanel as diffTarget.
  // Set SYNCHRONOUSLY at navigate — leads the diff content (progressive render).
  let loadedTarget = $derived(nav.loadedTarget)
  let diffPending = $derived(nav.diffPending)
  let diffContentKey = $derived(nav.diffContentKey)
  let changedFiles = $derived(nav.files)
  let fullDescription = $derived(nav.description)
  let oplogEntries = $derived(oplog.value)
  let oplogLoading = $derived(oplog.loading)
  let evologRevision = $derived(revisions.find(r => effectiveId(r.commit) === evolog.value.id) ?? null)
  let evologLoading = $derived(evolog.loading)

  // --- Draggable dividers (revision panel width + evolog panel height) ---
  // Both go through startResizeDrag (drag-resize.ts): size = rendered size at
  // mousedown ± pointer delta, so the divider stays under the cursor whatever
  // sits beyond the panel (issue #43 — the old `innerHeight - clientY` math
  // added StatusBar + Oplog drawer height to the evolog panel). Each handle is
  // the DOM sibling of the panel it sizes; measure that, not the config value,
  // because CSS may be clamping/shrinking the panel (window shrank since the
  // height was persisted).
  const REVISION_PANEL_MIN_W = 280  // keep in sync with .revision-panel-wrapper min/max-width
  const REVISION_PANEL_MAX_W = 600
  const EVOLOG_MIN_H = 120
  // Space the drag must leave for the diff/graph row above the evolog drawer.
  // Mirrors .workspace { min-height } so the clamp and the CSS agree.
  const WORKSPACE_MIN_H = 120
  let workspaceEl: HTMLDivElement | undefined = $state(undefined)

  let draggingDivider = $state(false)
  function startDividerDrag(e: MouseEvent) {
    const panel = (e.currentTarget as HTMLElement).previousElementSibling
    startResizeDrag(e, {
      axis: 'x', sign: 1,
      startSize: panel?.getBoundingClientRect().width ?? config.revisionPanelWidth,
      min: REVISION_PANEL_MIN_W, max: REVISION_PANEL_MAX_W,
      setDragging: v => draggingDivider = v,
      onResize: w => config.revisionPanelWidth = w,
    })
  }

  let draggingEvologDivider = $state(false)
  function startEvologDividerDrag(e: MouseEvent) {
    // Panel is below its divider, so dragging UP (pointer delta < 0) grows it.
    const panel = (e.currentTarget as HTMLElement).nextElementSibling
    const startH = panel?.getBoundingClientRect().height ?? config.evologPanelHeight
    // Available growth = whatever .workspace can give up above its min-height.
    // Measured at mousedown: .workspace is the only flex-grow sibling in the
    // column (Oplog drawer is flex-basis-sized, StatusBar fixed), so each px
    // the panel grows comes 1:1 out of .workspace for the whole drag.
    const slack = workspaceEl ? Math.max(0, workspaceEl.getBoundingClientRect().height - WORKSPACE_MIN_H) : 0
    startResizeDrag(e, {
      axis: 'y', sign: -1,
      startSize: startH,
      min: EVOLOG_MIN_H, max: Math.max(EVOLOG_MIN_H, startH + slack),
      setDragging: v => draggingEvologDivider = v,
      onResize: h => config.evologPanelHeight = h,
    })
  }

  let paletteOpen: boolean = $state(false)
  let bookmarkModalOpen: boolean = $state(false)
  let bookmarkModalFilter: string = $state('')
  let bookmarkInputOpen: boolean = $state(false)
  // The cursor's row when the Git or a bookmark dialog opened, which is what the
  // dialog acts on: the list may load without it, or give it other bookmarks,
  // before the user picks (openModal).
  let dialogRow = $state.raw<LogEntry | null>(null)
  // Where @ was when the palette or a dialog opened, for their pushes that take the
  // bookmarks up to it.
  let wcOnOpen: ReturnType<typeof shownWorkingCopy>
  // `/` in rebase/squash mode → type a destination (off-revset bookmark or
  // change_id) instead of j/k cursor. Submit calls executeRebase/Squash
  // directly with the typed value; no state survives close. A modal like
  // BookmarkInput (otherModalOpen, closeModals, closeUnfocusedModal): once
  // focus leaves it, keys must not reach the mode beneath — Enter would run
  // the mode onto the cursor row, not the destination being typed.
  let destInputOpen: boolean = $state(false)
  let gitModalOpen: boolean = $state(false)
  let configModalOpen: boolean = $state(false)
  let configModalRef: ReturnType<typeof ConfigModal> | undefined = $state()
  const rebase = createRebaseMode()
  const squash = createSquashMode()
  const split = createSplitMode()
  const megamerge = createMegamergeMode()
  const divergence = createDivergenceMode()
  const fileSel = createFileSelection()

  // Hunk-level review state (split.review=true). Keys are hunkKey(path, idx).
  // Lives here (not in modes.svelte.ts) — hunk selection needs allHunks
  // (derived from parseDiffSettled), which App owns. fileSel above is the
  // file-level analogue; both are cleared together in cancelInlineModes.
  let selectedHunks = new SvelteSet<string>()
  let hunkCursor: number = $state(0)

  // Runtime guard: TabState is in-memory (AppShell), not disk, so stale
  // 'operations' from before the type narrowing can only occur via HMR.
  // The === check costs nothing and prevents an invalid union value.
  let activeView: ActiveView = $state(
    init?.activeView === 'branches' ? 'branches' : 'log'
  )

  // Merge mode — extracted to merge-controller.svelte.ts so the gen-counter
  // race invariants (bug_009/013/039/040/047/048/051) are unit-testable.
  // conflictQueueRef stays here: bind:this needs direct write access.
  let conflictQueueRef: ConflictQueue | undefined = $state()
  const merge = createMergeController({
    onError: e => setMessage(errorMessage(e)),
    onWarning: text => setMessage({ kind: 'warning', text }),
    withMutation,
    panelGone: () => destroyed || activeView !== 'merge',
    reload: async () => { await logSync.refresh() },
    getWorkingCopyChangeId: () => workingCopyEntry?.commit.change_id,
    getWorkingCopyCommitId: () => workingCopyEntry?.commit.commit_id,
  })

  // File history overlay — right-click file → "View history". Null = closed.
  // {#key fileHistoryPath} remounts per path (fresh cursors free).
  let fileHistoryPath: string | null = $state(null)
  let fileHistoryPin: RevisionRef | null = $state.raw(null)
  let fileHistoryRef: FileHistoryPanel | undefined = $state()

  function openFileHistory(path: string, from: { commitId: string; changeId: string } | null = loadedTarget?.kind === 'single' ? loadedTarget : null) {
    fileHistoryPath = path
    fileHistoryPin = from && { commit_id: from.commitId, change_id: from.changeId }
  }

  // Full-tree browser overlay (issue #39) — every file at the DISPLAYED
  // revision (loadedTarget, not the cursor: the tree's changed-file marks must
  // match the diff on screen). Single-revision only. Null = closed;
  // {#key commitId} remounts per revision. Shares FileHistory's overlay key
  // delegate (routeKeydown's fileHistoryOpen slot) — only one is ever open.
  let fileTree: { commitId: string; changeId: string; isWorkingCopy: boolean } | null = $state(null)
  let fileTreeRef: FileTreePanel | undefined = $state()

  function openFileTree() {
    const t = loadedTarget
    if (t?.kind !== 'single') return
    closeModals()
    fileTree = { commitId: t.commitId, changeId: t.changeId, isWorkingCopy: t.isWorkingCopy }
  }

  // Doc mode — ProseMirror view of a single .md with range-anchored comments.
  // Per-file like FileHistory, but as an activeView (full-width, hides graph)
  // not an overlay. {#key docFilePath} remounts the lazy-loaded view per path.
  let docFilePath: string | null = $state(null)
  let docSession: DocSession | null = $state(null)
  let docViewRef: { scrollTo: (pos: number) => void; applyReplace: (f: number, t: number, s: string) => void } | undefined = $state()
  let docRailRef: { stepComment: (dir: 1 | -1) => boolean } | undefined = $state()
  let docEditable = $state(false)
  let docStale = $state(false)
  let docAgentPopover = $state(false)
  let docFocusedComment: string | null = $state(null)
  // Poll for agent-posted comments while doc-mode is open. refreshComments()
  // re-places against the current doc (no version reset, safe while dirty) and
  // skips while a local mutation is in flight, so this never clobbers user
  // state. 4s — well under SSE-level latency expectations for review iteration.
  $effect(() => {
    if (activeView !== 'doc' || !docSession) return
    const s = docSession
    const t = setInterval(() => void s.refreshComments(), 4000)
    return () => clearInterval(t)
  })
  // Route session errors to the single MessageBar surface instead of an inline
  // span that blows out the 34px header on long jj output.
  $effect(() => {
    const err = docSession?.error
    if (err) setMessage(errorMessage(err))
  })
  let docAgentHint = $derived.by(() => {
    if (!docFilePath) return { url: '', remote: '' }
    const base = agentBaseURL()
    const port = window.location.port || '80'
    const local = /^(localhost|127\.0\.0\.1|\[::1\])$/.test(window.location.hostname)
    // tabPath is "/tab/N" — the part of the base URL the CLI needs (it
    // discovers host:port itself). Lead with `lightjj api` (works in
    // curl-denylisted harnesses, auto-discovers the port); curl as fallback.
    const tabPath = base.slice(base.indexOf('/tab/'))
    const docPath = `${tabPath}/api/doc-comments?path=${encodeURIComponent(docFilePath)}`
    return {
      url: `lightjj doc API. Run \`lightjj api GET ${tabPath}/api/agent\` for the contract. This file: \`lightjj api GET '${docPath}'\` (or curl ${base}/api/doc-comments?path=${encodeURIComponent(docFilePath)} if lightjj isn't on PATH).`,
      remote: local ? `ssh -R 8080:localhost:${port} user@agent-host  # then: lightjj api --addr 127.0.0.1:8080 GET ${tabPath}/api/agent` : '',
    }
  })
  // Add-comment bubble state. AnnotationBubble is annotation-coupled (severity
  // select, lineContext, Annotation type) so doc-mode uses a small dedicated
  // input. {x,y} are viewport coords (DocView emits view.coordsAtPos result).
  // The range it comments on lives in the session (`commentRange`), which maps
  // it through edits and drops it on reload.
  let docCommentDraft = $state<{ x: number; y: number } | null>(null)
  let docCommentDraftBody = $state('')
  let docCommentDraftEl: HTMLTextAreaElement | undefined = $state()
  $effect(() => {
    if (docCommentDraft) tick().then(() => docCommentDraftEl?.focus())
  })

  // Doc mode's two edit buffers register for as long as each exists: the
  // document for its session, the comment box for each opening. A registration
  // that outlived its buffer kept the registry's "the user agreed to discard"
  // mark, so after one accepted prompt every later session closed unasked.
  let docUnsaved: UnsavedHandle | null = null
  $effect(() => {
    const s = docSession
    if (!s) return
    const h = unsaved.register({ label: () => docFilePath ?? 'the document', lostOn: 'view', dirty: () => s.dirty })
    docUnsaved = h
    return () => { h.dispose(); if (docUnsaved === h) docUnsaved = null }
  })
  let docCommentUnsaved: UnsavedHandle | null = null
  $effect(() => {
    if (!docCommentDraft) return
    const h = unsaved.register({ label: () => 'the doc comment', lostOn: 'view', dirty: () => docCommentDraftBody.trim() !== '' })
    docCommentUnsaved = h
    return () => { h.dispose(); if (docCommentUnsaved === h) docCommentUnsaved = null }
  })
  /** Every way out of the comment box short of Add (Cancel, Escape in it or
   *  elsewhere in doc mode, a new selection's 💬 Comment) asks before dropping
   *  typed text. False = kept. */
  function cancelDocComment(): boolean {
    if (docCommentUnsaved && !docCommentUnsaved.confirmDiscard()) return false
    docCommentDraft = null
    return true
  }

  function submitDocComment() {
    const body = docCommentDraftBody.trim()
    const range = docSession?.commentRange
    if (!body || !docCommentDraft || !docSession || !range) return
    void docSession.addComment(range.from, range.to, body)
    docCommentDraft = null
  }

  /** A save refused because @ is no longer the change the document was read
   *  from: the text stays in the editor (FileEditor's wording) — unless a tab
   *  switch took the App, and the document with it, while the save was out. */
  const docMovedMessage = (path: string, changeId: string, divergent: boolean) => destroyed
    ? `Not saved — the working copy is no longer ${changeId}, the change ${path} was opened in.`
    : divergent
    // jj refuses `jj edit <change id>` for a divergent change: name no command.
    // The server also refuses when another copy came from the version read
    // (expect.go inLineage), with @ still on this copy: reopening rebinds.
    ? `Not saved — lightjj can't tell that the working copy is still the copy of ${changeId} (a divergent change) that ${path} was opened in. Your text is still here; to save it, jj edit that copy, or copy your text and reopen ${path}.`
    : `Not saved — the working copy is no longer ${changeId}, the change ${path} was opened in. Your text is still here; jj edit ${changeId} to save it.`

  async function handleDocCommit() {
    if (!docSession) return
    const path = docFilePath ?? docSession.filePath
    const changeId = docSession.boundChangeId
    const divergent = docSession.boundDivergent
    const result = await withMutation(() => docSession!.commitBack()).catch(e => showChangedUnderneathError(e))
    // Refused because the file changed on disk: the banner that offers Reload
    // and Overwrite went with the App if a tab switch took it meanwhile.
    if (result === 'stale' && destroyed) setMessage({ kind: 'error', text: `Not saved — ${path} changed on disk since it was opened.` })
    else if (result === 'stale') docStale = true
    else if (result === 'moved') setMessage({ kind: 'error', text: docMovedMessage(path, changeId, divergent) })
    else if (result === 'ok') {
      setMessage({ kind: 'success', text: `Saved ${path}` })
      // Explicit reload (DiffPanel.onfilesaved precedent) — withMutation doesn't
      // call loadLog, and waiting for the SSE round-trip leaves the diff stale
      // for the moment the user Escapes back to log.
      void logSync.refresh()
    }
  }

  async function handleDocOverwrite() {
    if (!docSession) return
    const path = docFilePath ?? docSession.filePath
    const changeId = docSession.boundChangeId
    const divergent = docSession.boundDivergent
    // undefined = blocked by another mutation (already reported) or failed: the
    // file was NOT written, so keep the banner. So does 'moved'.
    const result = await withMutation(() => docSession!.overwrite()).catch(e => showChangedUnderneathError(e))
    if (result === 'moved') setMessage({ kind: 'error', text: docMovedMessage(path, changeId, divergent) })
    if (result !== 'ok') return
    docStale = false
    setMessage({ kind: 'success', text: `Saved ${docFilePath} (overwrote external change)` })
    void logSync.refresh()
  }

  async function handleDocReload() {
    if (!docSession) return
    // Reloading replaces the document: its unsaved edits go, and so does the
    // comment box, whose range points into the old text.
    if (!unsaved.confirmDiscardOf([docUnsaved, docCommentUnsaved])) return
    docCommentDraft = null
    await docSession.reload()
    docStale = false
  }

  async function switchToDocView(path: string) {
    if (!leaveView()) return
    cancelInlineModes()
    docFilePath = path
    activeView = 'doc'
    // Lazy import keeps prosemirror (~31KB gzip) out of the main bundle —
    // doc-session pulls pm-schema → prosemirror-{model,state}.
    const { createDocSession } = await import('./lib/doc-session.svelte')
    // destroyed: its session would bind the tab opened meanwhile.
    if (destroyed || activeView !== 'doc' || docFilePath !== path) return
    docEditable = false
    docStale = false
    docAgentPopover = false
    docFocusedComment = null
    docCommentDraft = null
    docSession = createDocSession(path, () => workingCopyEntry?.commit)
    void docSession.import_().catch(showReadError)
  }

  /** Every view change goes through here: asks, then tears down what it leaves. */
  function leaveView(): boolean {
    if (!unsaved.confirmDiscard('view')) return false
    // An open editor says when it goes; one still on its way has nothing to say it with.
    queueMicrotask(releaseHeld)
    if (activeView === 'doc') closeDocSession()
    // A click on a view tab already closes the filter bar's help popover
    // (click-outside); a keyboard switch (2/3, palette) does the same, so the
    // merge/doc view never leaves it open-but-hidden.
    revsetHelpOpen = false
    return true
  }

  const closeDocView = () => void switchToLogView()

  function closeDocSession() {
    docFilePath = null
    docSession = null
    docStale = false
    docAgentPopover = false
    docFocusedComment = null
    docCommentDraft = null
  }

  // Server-state mirrors, each a loader + (further down) an op-sync that owns its
  // refresh policy. keepValueOnError everywhere: these are best-effort enrichments
  // (SSH mode / missing gh / single workspace all fail their fetches routinely) and
  // a transient failure must not blank what the user already sees.
  const workspaces = createLoader(
    () => api.workspaces(),
    { current: '', workspaces: [] as Workspace[] },
    undefined,
    { keepValueOnError: true },
  )
  // Tri-state on current: '' means UNKNOWN (initial value until the first fetch
  // resolves; stays there if it fails) — see openWorkspaceContextMenu.
  // initialWsName (from GET /tabs enrichment) bridges the {#key}-remount gap so
  // the ◇ button doesn't flicker; api.workspaces() takes over once it resolves.
  let currentWorkspace = $derived(workspaces.value.current || initialWsName || '')
  let workspaceList = $derived(workspaces.value.workspaces)
  const aliasesLoader = createLoader(() => api.aliases(), [] as Alias[], undefined, { keepValueOnError: true })
  let aliases = $derived(aliasesLoader.value)
  const revsetSymbols = createLoader(() => api.revsetSymbols(), { aliases: [], tags: [] } as RevsetSymbols, undefined, { keepValueOnError: true })
  // Full remote list — session-memoized in api.ts. Used by BookmarksPanel/Modal
  // for multi-remote track/untrack submenus.
  const remotes = createLoader(() => api.remotes(), { remotes: [], github_repo: '', forge: '', repo_url: '', repo_urls: {} } as RemotesResponse, undefined, { keepValueOnError: true })
  let allRemotes = $derived(remotes.value.remotes)
  // '' when no remote is on a recognized forge: hides every "Create PR"
  // affordance.
  let forge = $derived(remotes.value.forge)
  // no_pr_list: the server has no listing of the repository the remotes name now,
  // so the badges on show may be of the one they named before.
  const prs = createLoader(() => api.pullRequests(), [] as PullRequest[],
    e => { if (apiErrorCode(e) === 'no_pr_list') prs.set([]) }, { keepValueOnError: true })
  let pullRequests = $derived(prs.value)
  // Badges + Create-PR eligibility key on EVERY open PR (yours and same-repo
  // colleagues'); the "PRs" chip/revset/palette aggregate only your own —
  // otherwise a busy repo's recent-PRs window would swamp the count.
  let prByBookmark = $derived(matchPRs(pullRequests))
  let myPullRequests = $derived(pullRequests.filter(pr => pr.mine))
  let prsChipDesc = $derived('My open pull requests and their stacks'
    + (myPullRequests.some(pr => pr.stale) ? ' (may be out of date: the last check failed)' : ''))

  let contextMenu: { items: ContextMenuItem[]; x: number; y: number } | null = $state(null)
  const showContextMenu = (items: ContextMenuItem[], x: number, y: number) => {
    contextMenu = { items, x, y }
  }
  /** showContextMenu for a panel that can load another revision beneath its menu: the
   *  items act on what the panel showed when the menu opened, or say that it has gone. */
  const menuOver = (shown: () => string | undefined): ContextMenuHandler => (items, x, y) => {
    const on = shown()
    showContextMenu(items.map(item => ({ ...item, action: item.action && (() => {
      if (shown() === on) item.action!()
      else setMessage({ kind: 'warning', text: `Not done: ${item.label} — what the menu was opened on has changed. Open it again.` })
    }) })), x, y)
  }
  const diffMenu = menuOver(() => loadedTarget && diffTargetKey(loadedTarget))
  const evologMenu = menuOver(() => evolog.value.entries[0]?.commit_id)

  // Open-in-editor is enabled iff the mode-appropriate editorArgs config field
  // is set. Derived from reactive config so a ConfigModal save takes effect
  // immediately (no hard refresh). sshMode comes from api.info() at startup
  // and never flips for the session. Tri-state: undefined until loadInfo
  // resolves so a configured-user with a transient info() failure doesn't see
  // a menu item that 400s on click (the old fail-safe assumed empty editorArgs).
  let sshMode = $state<boolean | undefined>(undefined)
  let editorConfigured = $derived(
    sshMode === undefined ? false
      : sshMode ? config.editorArgsRemote.length > 0
      : config.editorArgs.length > 0
  )

  // The panel renders only in the log view; counting it as open elsewhere gates
  // the keyboard and op-sync behind something the user can't see or close.
  let divergenceOpen = $derived(divergence.active && activeView === 'log')
  // Every modal but the divergence panel, which can sit beneath one of them.
  // The review comment's popup (DiffPanel's fallback where the line has no row
  // for the inline composer: split view, a rendered preview) is a dialog with a
  // backdrop over the whole app, so it counts too.
  const commentPopupOpen = () => !!diffPanelRef?.commentPopupOpen()
  let otherModalOpen = $derived(paletteOpen || bookmarkModalOpen || bookmarkInputOpen || destInputOpen || gitModalOpen || configModalOpen || !!contextMenu || welcomeOpen || !!fileHistoryPath || !!fileTree || commentPopupOpen())
  let anyModalOpen = $derived(otherModalOpen || divergenceOpen)
  let inlineMode = $derived(rebase.active || squash.active || split.active || megamerge.active)
  // Which mode (if any). `inlineMode` answers "is ANY mode active?" for
  // toolbar gates; `activeInlineMode.diffFollows` answers the per-mode
  // question — whether nav should reload the diff or freeze it. onselect
  // previously read `inlineMode` and conflated these.
  let activeInlineMode = $derived(rebase.active ? rebase : squash.active ? squash : split.active ? split : megamerge.active ? megamerge : null)
  let diffFrozen = $derived(activeInlineMode ? !activeInlineMode.diffFollows : false)
  // The destination picker belongs to the mode it types for, so whatever ends
  // the mode closes it too, not only cancelInlineModes.
  $effect(() => { if (!activeInlineMode) destInputOpen = false })
  let conflictCount = $derived(changedFiles.filter(f => f.conflict).length)

  // Mutation lock — prevents queuing ops against stale/changing state.
  // Covers the full span from mutation start through the post-mutation log refresh.
  // Over SSH each call is ~440ms, so without this a double-click on Abandon
  // could fire two abandon requests against the same (now-stale) revision.
  let mutating = $state(false)

  /** True, and says so, while an operation holds the lock. An execute whose
   *  checks change state before its withMutation (leaving or cancelling the
   *  mode) asks this first, so a refused second submit leaves things as they were. */
  function refuseWhileMutating(): boolean {
    if (!mutating) return false
    // Gone: nothing ran, and the shell has nothing to say about it.
    if (!destroyed) setMessage({ kind: 'warning', text: 'Operation in progress — wait for it to finish' })
    return true
  }

  async function withMutation<T>(fn: () => Promise<T>): Promise<T | undefined> {
    if (refuseWhileMutating()) return
    mutating = true
    setMessage(null)
    try { return await fn() }
    finally { mutating = false }
  }

  // --- Theme ---
  // ghosttyThemes dep: isThemeDark reads non-reactive module state, so a
  // saved light ghostty theme on reload would compute darkMode=true (?? true
  // fallback) and never re-derive when the chunk lands.
  let ghosttyThemes = $state<GhosttyTheme[]>([])
  let darkMode = $derived((void ghosttyThemes, isThemeDark(config.theme)))
  const cmdKey = typeof navigator !== 'undefined' && navigator.platform.includes('Mac') ? '⌘' : 'Ctrl+'

  // 't' key cycles current ↔ the opposite-luminance default. Per-theme
  // selection is via Cmd+K → "Theme: …". Highlight HTML uses tok-* class
  // names (not inline styles), so a swap is pure CSS — no cache invalidation.
  function toggleTheme() {
    config.theme = darkMode ? 'light' : 'dark'
  }

  // Own $derived — keyed only on config.theme + ghosttyThemes so the 493
  // children DON'T rebuild on Space-spam / pullRequests (dynamicCommands deps).
  let themeSubmenuCommand = $derived<PaletteCommand>({
    label: 'Theme…', category: 'View', showInCheatsheet: true,
    hint: [...THEMES, ...ghosttyThemes].find(t => t.id === config.theme)?.label,
    action: () => { if (!ghosttyThemes.length) loadGhosttyThemes().then(ts => { ghosttyThemes = ts }) },
    children: [...THEMES, ...ghosttyThemes].map(t => ({
      label: t.label, swatch: t.swatch, action: () => { config.theme = t.id },
      hint: config.theme === t.id ? 'current' : t.dark ? 'dark' : 'light',
    })),
  })

  // `void ghosttyThemes` re-fires after lazy load (applyGhosttyTheme reads
  // non-reactive module state). .theme-switching for one frame suppresses
  // .btn/.seg color transitions animating old→new theme values.
  $effect(() => {
    void ghosttyThemes
    const root = document.documentElement
    root.classList.add('theme-switching')
    applyGhosttyTheme(config.theme)
    root.dataset.theme = config.theme
    root.classList.toggle('light', !darkMode)
    // Double-rAF: single rAF fires BEFORE style recalc in the same frame
    // (event→microtask→rAF→style→paint), so the class would be removed
    // before the browser observes the new theme + suppression together.
    requestAnimationFrame(() => requestAnimationFrame(() =>
      root.classList.remove('theme-switching')))
  })
  // Typography. setProperty on :root overrides the theme.css defaults (inline
  // style > stylesheet); removeProperty falls back to them. Empty string = "use
  // default", so a hand-edited config.json with the key absent and one with ""
  // behave identically. Clamping lives in the config.fontSize getter.
  // The four --font-md-* vars form a fallback chain in theme.css :root
  // (display → heading → body; code → mono). Empty config → removeProperty →
  // the theme.css default var() chain takes over, so a one-face config sets
  // only fontMdBody and the rest cascade.
  const FONT_VARS = [
    ['--font-ui',         () => config.fontUI],
    ['--font-mono',       () => config.fontMono],
    ['--font-md-body',    () => config.fontMdBody],
    ['--font-md-heading', () => config.fontMdHeading],
    ['--font-md-display', () => config.fontMdDisplay],
    ['--font-md-code',    () => config.fontMdCode],
  ] as const
  $effect(() => {
    const s = document.documentElement.style
    s.setProperty('--font-size', `${config.fontSize}px`)
    for (const [cssVar, get] of FONT_VARS) {
      const v = get()
      v ? s.setProperty(cssVar, v) : s.removeProperty(cssVar)
    }
  })

  // Saved config.theme might be a ghostty id — load eagerly so the first
  // paint after hydration has the vars. An id nobody knows (a typo, a newer
  // lightjj's theme, a failed load) shows as the dark theme: theme.css's bare
  // :root block, and isThemeDark's default. Never write a fallback to
  // config.theme — the setter saves it over what the user has in config.json.
  $effect(() => {
    if (!THEMES.some(t => t.id === config.theme)) {
      loadGhosttyThemes().then(ts => { ghosttyThemes = ts })
    }
  })

  // --- Refs ---
  let revisionGraphRef: ReturnType<typeof RevisionGraph> | undefined = $state(undefined)
  let diffPanelRef: ReturnType<typeof DiffPanel> | undefined = $state(undefined)
  let bookmarksPanelRef: ReturnType<typeof BookmarksPanel> | undefined = $state(undefined)
  let revsetFocused = $state(false)
  let revsetInputRef: ReturnType<typeof RevsetInput> | undefined = $state(undefined)

  // --- Derived ---
  // Scoped so it only re-scans when revisions changes, not on every loading/mutating flip.
  // Index-based so the '@' key and post-load reset share the same scan.
  let workingCopyIndex = $derived(revisions.findIndex(r => r.commit.is_working_copy))
  let workingCopyEntry = $derived(workingCopyIndex >= 0 ? revisions[workingCopyIndex] : undefined)

  // Cursor INDEX, derived from the identity (selectedId). Existing consumers
  // (j/k bounds, mode destination targeting, RevisionGraph prop, slide) keep
  // reading a number under the same name. Falls back to the working-copy row
  // when the id isn't in the current list (external abandon, narrower revset);
  // -1 when the list is empty or has no working copy either, and while the cursor
  // is held on a revision that is gone (below). loadLog's
  // reconciliation rewrites selectedId on fallback so the two stay consistent.
  let selectedIndex = $derived.by(() => {
    if (selectedId !== null) {
      const id = selectedId
      const idx = revisions.findIndex(r => effectiveId(r.commit) === id)
      if (idx >= 0) return idx
      // No row for the cursor, rather than @'s: a key must not act on another
      // revision than the diff panel shows, nor a squash or rebase go to one that
      // the user didn't pick.
      if (held) return -1
    }
    return workingCopyIndex
  })

  let selectedRevision: LogEntry | null = $derived(
    selectedIndex >= 0 && selectedIndex < revisions.length
      ? revisions[selectedIndex]
      : null
  )

  // The revision the diff header names: the one whose diff is shown. A frozen
  // mode (squash, split, Edit parents) keeps the diff on its source while j/k
  // or a click moves the cursor to a destination, so there it is the source's
  // row, not the cursor's. Taking the cursor's put the destination's change id,
  // bookmarks and buttons over the source's diff and description, and Describe
  // then rewrote the destination. null (no header) rather than another row.
  // An editor in use keeps its revision there, also one the list has no longer:
  // the description editor is part of the header, and goes with it.
  let headerRevision: LogEntry | null = $derived.by(() => {
    const t = loadedTarget
    if (!diffFrozen) return held ? rowOf(effectiveId(held.row.commit)) ?? held.row : selectedRevision
    if (t?.kind !== 'single') return null
    return revisions.find(r => r.commit.commit_id === t.commitId)
      ?? (held && effectiveId(held.row.commit) === t.changeId ? held.row : null)
  })
  const rowOf = (id: string) => revisions.find(r => effectiveId(r.commit) === id)
  /** The cursor's revision, which the list may have no longer. */
  const shownRevision = () => held ? headerRevision : selectedRevision
  let heldIsGone = $derived(held !== null && !rowOf(effectiveId(held.row.commit)))

  // The editor as rendered: only over its own target's header, only where that
  // header exists (log view, single-revision diff). A dirty draft elsewhere
  // stays in descEdit, hidden. Keyed to the cursor's row instead, a draft kept
  // for the destination showed under the source's change id in squash, split
  // or Edit parents, and saving it described the destination.
  let descEditVisible = $derived(
    descEdit && activeView === 'log' && checkedRevisions.size === 0
      && headerRevision && effectiveId(headerRevision.commit) === descEdit.targetId
      ? descEdit : null
  )

  let effectiveRevisions = $derived.by(() => {
    if (checkedRevisions.size > 0) {
      return [...checkedRevisions]
    }
    return selectedRevision ? [effectiveId(selectedRevision.commit)] : []
  })

  // checkedRevisions holds effectiveId (change_id for most); resolve once to
  // commit_ids for multi-check diff loading.
  let checkedCommitIds = $derived(
    checkedRevisions.size === 0 ? [] :
    revisions.filter(r => checkedRevisions.has(effectiveId(r.commit)))
             .map(r => r.commit.commit_id)
  )

  // Commits the multi-check diff takes in besides the checked ones (multiRevset).
  // Rendered with a hollow indicator so user sees what's in scope. jj's answer,
  // not a walk of the log's rows: a row can descend from another through commits
  // the log hides.
  let impliedCommitIds = $derived(checkedCommitIds.length > 1 ? nav.pulledIn : new Set<string>())

  // Live progress line from streamMutation (git push/fetch). Takes precedence
  // over the generic "Working..." while a stream is feeding it.
  let mutationProgress: string = $state('')
  /** One progress line. Blank ones are skipped, so the status doesn't flash
   *  empty; a script can print a whole file as one, so only its start is kept. */
  const progressText = (line: string, before: string) => line.trim().slice(0, 300) || before
  const showProgress = (line: string) => { mutationProgress = progressText(line, mutationProgress) }

  // This tab's alias run, if any: the status bar and the palette offer to
  // cancel it. Kept outside App, so a switch to another tab and back finds it.
  const tabBase = getActiveBase()
  let aliasRun = $derived(aliasRunIn(tabBase))
  // Whether this App holds its mutation lock for an alias. After a switch away
  // and back it doesn't, and another operation can start beside the run: then
  // the status bar shows that one, without a Cancel that would stop the alias.
  let aliasHere = $state(false)
  let aliasInStatus = $derived(aliasHere || !mutating ? aliasRun : undefined)

  let statusText = $derived.by(() => {
    if (inlineMode) return ''
    if (aliasInStatus) return aliasInStatus.status
    if (mutating) return mutationProgress || 'Working...'
    if (loading) return revisions.length > 0 ? 'Refreshing...' : 'Loading revisions...'
    if (diffLoading) return 'Loading diff...'
    if (activeView === 'branches') {
      const bms = bookmarksPanel.value
      const local = bms.filter(b => b.local).length
      const remoteOnly = bms.length - local
      return `${bms.length} bookmark${bms.length !== 1 ? 's' : ''} · ${local} local · ${remoteOnly} remote-only`
    }
    const count = revisions.length
    const wc = workingCopyEntry
    const checked = checkedRevisions.size > 0 ? `${checkedRevisions.size} checked | ` : ''
    const conflicts = conflictCount > 0 ? ` | ${conflictCount} conflict${conflictCount !== 1 ? 's' : ''}` : ''
    return `${checked}${count} revisions${wc ? ` | @ ${wc.commit.change_id.slice(0, 8)}` : ''}${conflicts}`
  })

  // --- Check management ---
  function toggleCheck(changeId: string, index: number) {
    if (checkedRevisions.size === 0 && !unsaved.confirmDiscard('selection')) return
    if (checkedRevisions.has(changeId)) {
      checkedRevisions.delete(changeId)
      // Unchecking the last one: multi→single transition. The multi-check
      // $effect returns early on kind !== 'multi', so nothing else reloads
      // the single-rev diff — loadedTarget would stay on the multi target.
      if (checkedRevisions.size === 0 && selectedRevision) {
        nav.loadDiffAndFiles(selectedRevision.commit)
      }
    } else {
      checkedRevisions.add(changeId)
    }
    diffPanelRef?.resetCollapsed()
    lastCheckedIndex = index
  }

  function rangeCheck(fromIndex: number, toIndex: number) {
    if (checkedRevisions.size === 0 && !unsaved.confirmDiscard('selection')) return
    const lo = Math.min(fromIndex, toIndex)
    const hi = Math.max(fromIndex, toIndex)
    for (let i = lo; i <= hi; i++) {
      if (i < revisions.length) {
        checkedRevisions.add(effectiveId(revisions[i].commit))
      }
    }
    diffPanelRef?.resetCollapsed()
    lastCheckedIndex = toIndex
  }

  function clearChecks() {
    checkedRevisions.clear()
    lastCheckedIndex = -1
    checksDone = false
  }

  /** The palette, a dialog and a mode act on the checked revisions, or on the cursor's
   *  row when none is checked. So checks go by themselves (an operation or a new filter
   *  is done with them, the list has them no longer) only while none of these is open:
   *  "Abandon 1 checked" would become "Abandon selected revision" under the user's Enter.
   *  Not anyModalOpen: the divergence panel leaves the bar with the checks in reach. */
  const checksInUse = () => inlineMode || otherModalOpen
  let checksDone = false
  /** True when it took any off. */
  function dropChecks(): boolean {
    if (destroyed || checksInUse()) return false
    const gone = [...checkedRevisions].filter(id => checksDone || !rowOf(id))
    if (checksDone) clearChecks()
    else for (const id of gone) checkedRevisions.delete(id)
    return gone.length > 0
  }
  /** What was asked for with the checked revisions is done, or another list is. */
  function doneWithChecks() {
    checksDone = checkedRevisions.size > 0
    dropChecks()
  }

  function clearChecksAndReload() {
    clearChecks()
    if (diffFrozen) return
    if (selectedRevision) nav.loadDiffAndFiles(selectedRevision.commit)
    else nav.reset()
  }

  // After mutations that re-render the DOM, focus can land on the revset input,
  // silently blocking all keyboard shortcuts via the INPUT tagName guard.
  // Only blur empty inputs — if the user is actively typing (has content), leave it.
  // Not once this App is gone: the focus is then the new tab's, and taking it
  // out of a field there turns what the user types next into shortcuts.
  function blurActiveInput() {
    if (destroyed) return
    const el = document.activeElement as HTMLInputElement
    if ((el?.tagName === 'INPUT' || el?.tagName === 'TEXTAREA') && !el.value) el.blur()
  }

  // --- Alias duplicate filtering ---
  // An alias for one of these alone does what lightjj has a key, button or view
  // for. With arguments (`rebase -d main`, `log -r …`) it is the user's own.
  const BUILTIN_COMMANDS = new Set([
    'new', 'edit', 'abandon', 'rebase', 'squash', 'split', 'commit',
    'describe', 'bookmark', 'undo', 'restore', 'absorb', 'resolve',
    'git push', 'git fetch',
    'log', 'status', 'diff', 'file', 'op',
  ])
  const isBuiltinAlias = (a: Alias) => BUILTIN_COMMANDS.has(a.command.join(' '))

  // --- Command palette ---
  // Split into static (allocated once) + dynamic (rebuilt only when labels change).
  // Closures capture live refs, so `when:` / `action:` can safely read mutable state.
  // `staticCommands` is $derived.by with zero reactive deps — the thunk defers
  // evaluation past TDZ for handlers defined below, and computes exactly once.
  // NB: keep all reactive reads inside closures (when:/action:) — a direct read
  // in label/shortcut would silently make this re-compute on every state change.
  const noop = () => {}
  let staticCommands = $derived.by<PaletteCommand[]>(() => [
    // Navigation
    { label: 'Move down', shortcut: 'j', category: 'Navigation', action: noop, infoOnly: true },
    { label: 'Move up', shortcut: 'k', category: 'Navigation', action: noop, infoOnly: true },
    { label: 'Toggle check', shortcut: 'Space', category: 'Navigation', action: noop, infoOnly: true },
    { label: 'Load diff', shortcut: 'Enter', category: 'Navigation', action: noop, infoOnly: true },
    { label: 'Focus revset filter', shortcut: '/', category: 'Navigation', action: () => revsetInputRef?.focus() },
    { label: 'Clear revset filter', category: 'Navigation', action: clearRevsetFilter, when: () => revsetFilter !== '' },
    ...STATIC_PRESETS.map(p => ({ label: `View: ${p.label}`, hint: p.revset, category: 'Navigation', action: () => applyRevsetExample(p.revset) })),
    { label: 'Jump to working copy (@)', shortcut: '@', category: 'Navigation', action: jumpToWorkingCopy, when: () => workingCopyIndex >= 0 },
    { label: 'Next / Previous hunk', shortcut: '] / [', category: 'Navigation', action: noop, infoOnly: true },
    { label: 'Next / Previous annotation', shortcut: '} / {', category: 'Navigation', action: noop, infoOnly: true },
    { label: 'Toggle markdown preview', shortcut: 'm', category: 'Navigation', action: () => diffPanelRef?.togglePreviewActive(), when: () => !inlineMode },
    { label: 'Open file as document…', category: 'Navigation', action: () => {
      const p = prompt('Open as document (repo-relative .md path):')
      if (p) void switchToDocView(p)
    }, when: () => !inlineMode },

    // Revisions — !inlineMode comes from INLINE_GATED_CATEGORIES; when() here
    // only adds the per-entry conditions.
    { label: 'Refresh revisions', shortcut: 'r', category: 'Revisions', action: userRefresh },
    { label: 'Hard refresh (clear all caches)', category: 'Revisions', action: () => { clearAllCaches(); clearDiffCaches(); userRefresh(true) } },
    { label: 'New revision', shortcut: 'n', category: 'Revisions', action: () => {
      if (checkedRevisions.size > 0) handleNewFromChecked()
      else if (selectedRevision) handleNew(effectiveId(selectedRevision.commit))
    }, when: () => !!selectedRevision || checkedRevisions.size > 0 },
    { label: 'Edit description', shortcut: 'e', category: 'Revisions', action: startDescriptionEdit, when: () => !!selectedRevision && checkedRevisions.size === 0 },
    { label: 'Edit selected revision', category: 'Revisions', action: () => handleEdit(effectiveId(selectedRevision!.commit)), when: () => !!selectedRevision },
    { label: 'Abandon selected revision', category: 'Revisions', action: () => handleAbandon(effectiveId(selectedRevision!.commit)), when: () => !!selectedRevision && checkedRevisions.size === 0 },
    { label: 'Rebase revision(s)', shortcut: 'R', category: 'Revisions', action: enterRebaseMode, when: () => !!selectedRevision || checkedRevisions.size > 0 },
    { label: 'Squash revision(s)', shortcut: 'S', category: 'Revisions', action: enterSquashMode, when: () => !!selectedRevision || checkedRevisions.size > 0 },
    { label: 'Edit parents…', shortcut: 'M', category: 'Revisions', action: () => enterMegamergeMode(), when: () => !!selectedRevision && checkedRevisions.size === 0 && !selectedRevision.commit.immutable },
    { label: 'Split revision', shortcut: 's', category: 'Revisions', action: enterSplitMode, when: () => !!selectedRevision && checkedRevisions.size === 0 },
    { label: 'Slide revision down (swap with parent)', shortcut: '⇧J', category: 'Revisions', action: () => handleSlide('down'), when: () => !!selectedRevision && checkedRevisions.size === 0 },
    { label: 'Slide revision up (swap with child)', shortcut: '⇧K', category: 'Revisions', action: () => handleSlide('up'), when: () => !!selectedRevision && checkedRevisions.size === 0 },
    { label: 'Review revision (accept/reject files)', shortcut: 'v', category: 'Revisions', action: enterReviewMode, when: () => !!selectedRevision && checkedRevisions.size === 0 },
    { label: 'Commit working copy', shortcut: 'c', category: 'Revisions', action: handleCommit },

    // Git
    { label: 'Git fetch', shortcut: 'f', category: 'Git', action: () => handleGitOp('fetch', []) },
    { label: 'Git push', shortcut: 'p', category: 'Git', action: () => handleGitOp('push', [], wcOnOpen) },
    { label: 'Git operations (advanced)', shortcut: 'g', category: 'Git', action: () => openModal('git') },

    // Bookmarks
    { label: 'Bookmark operations', shortcut: 'b', category: 'Bookmarks', action: openBookmarkModal },
    { label: 'Set bookmark', shortcut: 'B', category: 'Bookmarks', action: () => openModal('bookmarkInput'), when: () => !!selectedRevision && checkedRevisions.size === 0 },

    // Workspaces
    { label: 'New workspace…', category: 'Workspace', action: handleWorkspaceAdd, when: () => sshMode === false },
    // Rename is otherwise only reachable by right-clicking the current-workspace
    // badge, which doesn't render in single-workspace repos. currentWorkspace
    // !== '' = workspace info loaded (tri-state: '' means unknown).
    { label: 'Rename workspace…', category: 'Workspace', action: renameWorkspace, when: () => currentWorkspace !== '' },
    // Recover every workspace's working copy after a rebase across branches
    // (issue #21). Only meaningful with multiple workspaces.
    { label: 'Update all workspaces (recover stale)', category: 'Workspace', action: updateAllStaleWorkspaces, when: () => workspaceList.length > 1 },

    // View (non-dynamic)
    // closeModals, not closeAllModals: like the palette it's opened from, the
    // config editor leaves an inline mode alone. Cancelling a frozen mode here
    // left its diff off the cursor, and the next refresh dropped the source's
    // unsaved editors without asking.
    { label: 'Edit config (JSON)…', category: 'View', hint: 'theme, fonts, editorArgs', action: () => { closeModals(); configModalOpen = true } },
    { label: 'Toggle split/unified diff', shortcut: '|', category: 'View', action: () => { config.splitView = !config.splitView }, when: () => !fileHistoryPath },
    { label: 'Browse files at revision', shortcut: 'F', category: 'View', hint: 'full tree, not just changed files', action: openFileTree, when: () => loadedTarget?.kind === 'single' },
    { label: 'Toggle operation log', shortcut: 'O', category: 'View', action: toggleOplog },
    { label: 'Toggle evolution log', shortcut: 'E', category: 'View', action: toggleEvolog, when: () => !!selectedRevision },
    // Help — showInCheatsheet lets shortcut-less entries appear in the empty-query grid
    { label: 'Show welcome / keyboard shortcuts', category: 'Help', showInCheatsheet: true, action: () => openWelcome(`Welcome to lightjj v${APP_VERSION}`) },
    { label: `Changelog for v${APP_VERSION}`, category: 'Help', showInCheatsheet: true, action: () => window.open(CURRENT_RELEASE_URL, '_blank', 'noopener') },
    { label: 'Full changelog (all releases)', category: 'Help', showInCheatsheet: true, action: () => window.open(RELEASES_URL, '_blank', 'noopener') },
    { label: `About lightjj v${APP_VERSION}`, category: 'Help', showInCheatsheet: true, action: () => openWelcome(`lightjj v${APP_VERSION}`) },

    // Actions
    { label: 'Undo last operation', shortcut: 'u', category: 'Actions', action: handleUndo, when: () => !inlineMode },
    { label: 'Cancel the running alias', category: 'Actions', action: cancelAlias, when: () => !!aliasRun?.id && !aliasRun.cancelling },
    { label: 'Clear checked revisions', shortcut: 'Esc', category: 'Actions', action: clearChecksAndReload, when: () => checkedRevisions.size > 0 },
    { label: 'Command palette', shortcut: '\u2318K', category: 'Actions', action: noop, infoOnly: true },

    // Annotations (agent review)
    { label: 'Export annotations (markdown → clipboard)', category: 'Annotations',
      action: () => {
        const md = diffPanelRef?.exportAnnotationsMarkdown() ?? ''
        navigator.clipboard.writeText(md)
        setMessage(md ? { kind: 'success', text: 'Annotations copied' } : { kind: 'warning', text: 'No annotations to export' })
      },
      when: () => !!diffPanelRef?.hasAnnotations(),
    },
    { label: 'Export annotations (JSON → clipboard)', category: 'Annotations',
      action: () => {
        const json = diffPanelRef?.exportAnnotationsJSON() ?? ''
        navigator.clipboard.writeText(json)
        setMessage(json ? { kind: 'success', text: 'Annotations JSON copied' } : { kind: 'warning', text: 'No annotations to export' })
      },
      when: () => !!diffPanelRef?.hasAnnotations(),
    },
    { label: 'Clear all annotations on this revision', category: 'Annotations',
      action: () => {
        diffPanelRef?.clearAnnotations()
        setMessage({ kind: 'success', text: 'Annotations cleared' })
      },
      when: () => !!diffPanelRef?.hasAnnotations(),
    },
  ])

  // Labels that bake reactive state into strings — only these re-allocate on Space/theme/view toggle.
  let dynamicCommands = $derived<PaletteCommand[]>([
    { label: `Abandon ${checkedRevisions.size} checked`, category: 'Revisions', action: handleAbandonChecked, when: () => checkedRevisions.size > 0 },
    { label: `New from ${checkedRevisions.size} checked`, category: 'Revisions', action: handleNewFromChecked, when: () => checkedRevisions.size > 0 },
    { label: darkMode ? 'Light theme' : 'Dark theme', shortcut: 't', category: 'View', action: toggleTheme },
    themeSubmenuCommand,
    { label: `Font size: increase (${config.fontSize}px)`, category: 'View', action: () => { config.fontSize += 1 }, when: () => config.fontSize < FONT_SIZE_MAX },
    { label: `Font size: decrease (${config.fontSize}px)`, category: 'View', action: () => { config.fontSize -= 1 }, when: () => config.fontSize > FONT_SIZE_MIN },
    { label: 'Font size: reset', category: 'View', action: () => { config.fontSize = FONT_SIZE_DEFAULT }, when: () => config.fontSize !== FONT_SIZE_DEFAULT },
    { label: `View: My open PRs (${myPullRequests.length})`, hint: prsRevset, category: 'Navigation', action: () => applyRevsetExample(prsRevset), when: () => myPullRequests.length > 0 },
  ])

  // "Switch to repo: <name>" — one per distinct open repo group (issue #30
  // follow-up). Fuzzy repo switching without inverting the tab hierarchy into a
  // dropdown; switches to the group's first (primary) tab. !inlineMode: a switch
  // remounts App and would drop a half-configured mode.
  let repoSwitchCommands = $derived<PaletteCommand[]>(
    groupTabs(tabs).map(g => ({
      label: `Switch to repo: ${g.label}`,
      hint: g.tabs.length > 1 ? `${g.tabs.length} tabs` : undefined,
      category: 'Navigation',
      action: () => onSwitchTab?.(g.tabs[0].id),
      when: () => !inlineMode,
    })),
  )

  let aliasCommands = $derived<PaletteCommand[]>(
    aliases
      .filter(a => !isBuiltinAlias(a))
      .map(a => ({
        label: a.name,
        // Prefer the author's description (table-form `doc`) over the raw
        // command body when present; fall back to the command otherwise.
        hint: a.doc || a.command.join(' '),
        category: 'Aliases',
        action: () => handleRunAlias(a.name),
      })),
  )

  // Local bookmarks (visible in the current log) eligible for "Create PR":
  // pushed to a remote on the forge, no open PR (issue #32); each with the
  // repository it was pushed to. Eligibility comes from each commit's own
  // local/remote refs — always fresh with the log, no dependency on the
  // branches-view-gated bookmarksPanel loader. Single source of truth for the Cmd+K entries and the
  // revision-badge context menu.
  let createPRBookmarks = $derived.by<Map<string, string>>(() => {
    const out = new Map<string, string>()
    for (const entry of revisions) {
      for (const [name, on] of bookmarkRemotes(entry)) {
        const headRepo = prHeadRepo(remotes.value, on)
        if (canCreatePR({ hasLocalRef: true, headRepo, pr: prByBookmark.get(name) }, remotes.value))
          out.set(name, headRepo)
      }
    }
    return out
  })

  let createPRCommands = $derived<PaletteCommand[]>(
    [...createPRBookmarks].map(([name, headRepo]) => ({
      label: `Create ${prNoun(forge)} for ${name}…`,
      category: 'Bookmarks',
      action: () => createPR(name, headRepo),
    })),
  )

  // Category-level inline-mode gate. Every command in these categories mutates
  // the repo, enters a mode, or opens a modal — none are valid while a
  // rebase/squash/split is in progress. The gate is injected HERE (not spelled
  // per-entry) so a new entry can't forget it; per-entry when() only expresses
  // ADDITIONAL conditions. Categories outside this set (Navigation, View, Help,
  // Actions) gate individual entries explicitly where needed.
  const INLINE_GATED_CATEGORIES = new Set(['Revisions', 'Git', 'Bookmarks', 'Workspace', 'Annotations', 'Aliases'])

  // Category grouping in the palette's cheatsheet view is handled by Map.groupBy
  // (CommandPalette.svelte), so spread order here doesn't affect visual grouping.
  let commands = $derived<PaletteCommand[]>(
    [...staticCommands, ...dynamicCommands, ...repoSwitchCommands, ...aliasCommands, ...createPRCommands].map(c =>
      INLINE_GATED_CATEGORIES.has(c.category ?? '')
        ? { ...c, when: () => !inlineMode && (c.when?.() ?? true) }
        : c,
    ),
  )

  // --- API actions ---
  async function loadInfo() {
    try {
      const { hostname, repo_path, ssh_mode, default_remote, log_revset, jj_version, jj_too_old, min_jj_version, watchman_snapshot_trigger } = await api.info()
      if (destroyed) return // its notices are about the tab the user left; the new App reads its own
      pageTitle = formatTitle(hostname, repo_path)
      sshMode = ssh_mode
      onSshMode?.(ssh_mode) // session-wide; AppShell gates its Add-workspace item
      defaultRemote = default_remote
      repoPath = repo_path
      configuredLogRevset = log_revset
      if (jj_too_old) {
        setMessage({ kind: 'warning',
          text: `${jj_version} is not supported — lightjj needs jj ${min_jj_version} or newer` })
      } else if (watchman_snapshot_trigger) {
        // lightjj's snapshot loop already covers on-save visibility AND pauses
        // for UI-triggered mutations. The watchman trigger does neither — it
        // races `jj git push` (Concurrent checkout). Advisory only; dismissable.
        setMessage({
          kind: 'warning',
          text: 'jj watchman register-snapshot-trigger is on — redundant with lightjj and races git push',
          details: 'Set fsmonitor.watchman.register-snapshot-trigger = false (keep fsmonitor.backend = "watchman").\n' +
                   'Then once per repo: watchman trigger-del "$(jj root)" jj-background-monitor',
        })
      }
    } catch { /* static <title> fallback + sshMode stays undefined → editorConfigured=false */ }
  }

  // Backend resolves this per-tab from --default-remote flag > jj config
  // git.push > "origin". Pre-load fallback until loadInfo() completes.
  let defaultRemote: string = $state('origin')
  // User's revsets.log config — empty filter bar applies this. Shown in the
  // placeholder so "why is X missing" is visible without opening jj config.
  let configuredLogRevset: string = $state('')

  // Open the forge's new-PR page for a pushed bookmark in a new tab. Client-side
  // window.open (NOT a `gh`/xdg-open shell-out) so it opens on the user's
  // machine, not the SSH remote where jj runs (cf. open.go editor spawning).
  function createPR(bookmark: string, headRepo: string) {
    window.open(prCompareUrl(remotes.value, headRepo, bookmark), '_blank', 'noopener')
  }

  // Visually distinct, platform-stable glyphs. No flags/people/hands (vary
  // wildly across OS/font), no skin-tone modifiers. Contiguous string iterates
  // by codepoint via spread — simpler than an array literal.
  const HOST_EMOJI = [...'🦊🐸🐙🦉🐢🦀🐝🦋🐌🦔🌵🍄🌻🍋🍉🍇🥝🥥🔥💧⚡🌈🪐⭐🎲🧩🔑🧲']

  function hostEmoji(host: string): string {
    // djb2 — we just need a stable spread, not crypto.
    let h = 5381
    for (let i = 0; i < host.length; i++) h = ((h << 5) + h + host.charCodeAt(i)) | 0
    return HOST_EMOJI[Math.abs(h) % HOST_EMOJI.length]
  }

  function formatTitle(host: string, path: string): string {
    const folder = path.split(/[/\\]/).filter(Boolean).pop() || path
    if (!host) return folder
    return `${hostEmoji(host)} ${host.slice(0, 8)} ${folder}`
  }

  // Cmd+K → "New workspace" and revision-menu → "Add workspace here…". Backend
  // creates a sibling dir <repo>-<name> and adds it via `jj workspace add`.
  // revision (optional) is the change_id of a revision the new workspace's @
  // should sit atop (`-r` → `jj new` parent semantics). After success, reload
  // the workspace list (picks up the new path from the workspace_store index)
  // and open it as a tab.
  async function handleWorkspaceAdd(revision?: string) {
    const base = 'New workspace name (creates sibling directory <repo>-<name>)'
    const promptMsg = revision ? `${base}, based on ${revision.slice(0, 8)}:` : `${base}:`
    // eslint-disable-next-line no-alert
    const name = prompt(promptMsg)?.trim()
    if (!name) return
    try {
      // Read inside the lock: undefined out of it means that it was refused.
      const res = await withMutation(async () => operationAnswer(await api.workspaceAdd(name, revision, revision ? operandsExpect([revision]) : undefined)))
      if (!res) return
      // refresh() resolves only after the new list is applied — openWorkspaceTab
      // reads workspaceList right after this await.
      await workspacesSync.refresh()
      // A tab switch took this App away meanwhile: the user picked another tab,
      // so say it was added rather than open it over theirs (the list is dead too).
      if (destroyed) return setMessage({ kind: 'success', text: `Added workspace '${name}'` })
      openWorkspaceTab(name)
    } catch (e) {
      showChangedUnderneathError(e)
    }
  }

  // Right-click workspace badge → "Forget". jj stops tracking the workspace but
  // leaves its directory on disk. Gated to NON-current workspaces in the menu
  // (forgetting the one you're viewing orphans the tab). Reload the list after
  // so the dropdown + badges drop the entry.
  const forgetWorkspace = (wsName: string) =>
    runMutation(
      () => api.workspaceForget(wsName),
      `Forgot workspace '${wsName}'`,
      { after: () => { void workspacesSync.refresh() } },
    )

  // Right-click the CURRENT workspace badge → "Rename". jj renames whichever
  // workspace `-R` points at (no name arg), so this only targets the current
  // one — the menu hides it on other badges.
  async function renameWorkspace() {
    // eslint-disable-next-line no-alert
    const name = prompt(`Rename current workspace '${currentWorkspace}' to:`, currentWorkspace)?.trim()
    if (!name || name === currentWorkspace) return
    await runMutation(
      () => api.workspaceRename(name),
      `Renamed workspace to '${name}'`,
      { after: () => { void workspacesSync.refresh() } },
    )
  }

  // Shared by the toolbar dropdown options and RevisionGraph workspace badges.
  // jj's command shapes decide what's offered: rename/update-stale act only on
  // the CURRENT workspace; forget takes a name so it works on others. Every
  // shown item works — no dead disabled entries.
  //
  // Tri-state on currentWorkspace: '' means UNKNOWN (initial value until the
  // workspaces fetch resolves; stays there if it fails), not "some
  // other workspace". While unknown, fail safe: offer only non-destructive
  // items. A plain equality check would route the user's OWN badge to the
  // other-workspace menu, whose headline item is the destructive Forget.
  function openWorkspaceContextMenu(wsName: string, x: number, y: number) {
    const items: ContextMenuItem[] = []
    const wsKnown = currentWorkspace !== ''
    if (wsKnown && wsName === currentWorkspace) {
      items.push(
        { label: 'Rename…', disabled: inlineMode, action: () => renameWorkspace() },
        { label: 'Update if stale', disabled: inlineMode, action: () => handleUpdateStale() },
      )
    } else {
      const ws = workspaceList.find(w => w.name === wsName)
      // inlineMode gate: opening a tab remounts App ({#key} in AppShell), which
      // drops a half-configured rebase/squash/split by design.
      items.push(
        { label: 'Open in new tab', shortcut: '↗', disabled: inlineMode || !ws?.path, action: () => openWorkspaceTab(wsName) },
        // Recover this sibling's working copy without switching to it (issue
        // #21). Same path gate as Open-in-new-tab (no resolvable root → can't
        // target it). Safe even if it isn't actually stale.
        { label: 'Update if stale', disabled: inlineMode || !ws?.path, action: () => recoverWorkspace(wsName) },
      )
      // Forget only when we KNOW this isn't the current workspace — forgetting
      // the workspace being viewed orphans the tab.
      if (wsKnown) {
        items.push(
          { separator: true },
          { label: 'Forget', danger: true, disabled: inlineMode, action: () => forgetWorkspace(wsName) },
        )
      }
    }
    contextMenu = { items, x, y }
  }

  // Shared by toolbar dropdown + RevisionGraph workspace badges. Distinguish
  // "list not loaded yet" (badges render from log data which can land before
  // /api/workspaces — silent no-op, badge click will work in a moment) from
  // "in list but no path" (workspace predates jj's workspace_store index —
  // genuinely unopenable, warn with the manual recipe).
  function openWorkspaceTab(wsName: string) {
    const ws = workspaceList.find(w => w.name === wsName)
    if (!ws) return
    if (ws.path) {
      onOpenTab?.(ws.path)
    } else {
      setMessage({
        kind: 'warning',
        text: `Workspace '${wsName}' path unknown — predates jj's workspace_store index`,
        details: 'Open manually with: lightjj -R <path>',
      })
    }
  }

  function handleRunAlias(name: string) {
    // Streamed like handleGitOp: aliases can wrap slow network ops.
    runMutation(
      () => {
        aliasHere = true
        return trackAliasRun(tabBase, name, run => api.runAlias(name,
          line => { run.status = progressText(line, run.status) },
          id => { run.id = id })).finally(() => { aliasHere = false })
      },
      `Ran alias: ${name}`,
      { failure: e => aliasFailure(name, e) },
    )
  }

  /** The ways an alias ends that aren't a failure of its command. */
  function aliasFailure(name: string, e: unknown): Message | undefined {
    const details = e instanceof StreamError ? e.output : undefined
    switch (apiErrorCode(e)) {
      case 'alias_cancelled':
        return { kind: 'warning', text: `Cancelled alias: ${name}`, details }
      case 'alias_left_lock':
        return { kind: 'warning', text: `Cancelled alias: ${name}. jj may fail until this Git lock file is gone; delete it once no Git or jj command is running: ${details?.split('\n').at(-1)}`, details }
      case 'alias_not_stopped':
        return { kind: 'error', text: `Stopped waiting for alias ${name}, but lightjj couldn't stop it: some of it may still be running`, details }
      case 'needs_editor':
        return { kind: 'error', text: `Alias ${name} opens an editor, which lightjj can't do. Run it in a terminal: jj ${name}`, details }
    }
  }

  async function cancelAlias() {
    const run = aliasRun
    if (!run?.id || run.cancelling) return
    run.cancelling = true
    try {
      await api.cancelAlias(run.id)
    } catch (e) {
      if (apiErrorCode(e) === 'not_running') return // it ended by itself, and says so
      run.cancelling = false
      showError(e)
    }
  }


  // ── Op-synced server state ─────────────────────────────────────────────────
  // "Is this data stale?" is DERIVED per resource: stale ⟺ the op-id the backend
  // last reported (currentOpId) differs from the op-id that resource's value
  // reflects. Each createOpSync owns that comparison plus the refresh policy for
  // one loader: gate/enabled suppression (with re-fire when the suppressing
  // condition clears — staleness can never be dropped), throttling, and
  // explicit-vs-auto dedup. See lib/op-sync.svelte.ts and docs/CACHING.md.
  //
  // currentOpId is written ONLY by the onStale subscription (further down); it
  // stays null until the first op-id CHANGE (api.ts treats the first observation
  // as the baseline), which is why the mount-time explicit refresh()es below
  // don't double-fetch when the first response's op-id header lands.
  let currentOpId = $state<string | null>(null)
  // How often the event stream has come back after a loss: the op-syncs then try
  // again what failed meanwhile.
  let reconnects = $state(0)

  // Today's suppression gate. Each sync reads it only while its resource is
  // stale (dependency hygiene: when fresh, the only effect deps are op-ids).
  // The divergence panel holds them back only until it has checked its own data,
  // and for as long as that changed: then it warns and offers Reload, because its
  // columns are a choice the user is making (DivergencePanel).
  let divergencePanelRef: ReturnType<typeof DivergencePanel> | undefined = $state()
  const opSyncGate = () => loading || mutating || otherModalOpen || !!inlineMode ||
    (divergenceOpen && divergencePanelRef?.holdsGraph() !== false)

  const opSync = (opts: Omit<OpSyncOptions, 'opId' | 'gate' | 'reconnects'>) =>
    createOpSync({ opId: () => currentOpId, gate: opSyncGate, reconnects: () => reconnects, ...opts })

  // Deferred-intent flag: userRefresh(true)/handleRevsetSubmit set it, the next
  // log run consumes it. Same pattern as pendingSelect — refresh() takes
  // no arguments, so explicit intent travels via App state.
  let pendingResetSelection = false

  const logSync = opSync({ run: () => loadLog() })
  let divergenceReloads = $state(0) // part of the panel's {#key}
  const workspacesSync = opSync({ run: () => workspaces.load() })
  const oplogSync = opSync({ run: () => oplog.load(), enabled: () => oplogOpen })
  const bookmarksSync = opSync({
    run: () => bookmarksPanel.load(),
    enabled: () => activeView === 'branches' || revsetFocused,
  })
  // Evolog has NO op-sync — it is selection-scoped per-revision data, the other
  // identity granularity. Op-ids don't change when the cursor moves, and every
  // op-id change refreshes the log, whose loadLog chains the evolog AFTER cursor
  // reconciliation (so it always follows the post-refresh selection — an op-sync
  // run thunk would read the PRE-reconciliation selection and stamp the wrong
  // load as fresh). Its explicit load sites: toggleEvolog (open), selectRevision's
  // 50ms debounce (cursor follow), loadLog's chain (log refresh), and one more try
  // after an outage (below loadEvolog).
  // Slow mirrors — throttled. TWO of these are genuinely expensive and must
  // never run unthrottled on the op-id-change path: the PR fetch (a `gh`
  // network call, possibly rate-limited) and the stale-immutable check (a
  // `divergent() & immutable()` revset scan — seconds of CPU on monorepo-scale
  // repos; it can't use the `mutable() &` index speedup because it targets
  // immutable commits by definition). aliases/remotes ride the same throttle:
  // api.ts drops their session memos on op-id change, so refreshes here hit
  // the network only when an operation could actually have changed them.
  // Both expensive ones keep explicit post-git-op refreshes (handleGitOp's
  // after hook) for immediacy when WE caused the change.
  const SLOW_MIRROR_MS = 60_000
  const prsSync = opSync({ run: () => prs.load(), throttleMs: SLOW_MIRROR_MS })
  const aliasesSync = opSync({ run: () => aliasesLoader.load(), throttleMs: SLOW_MIRROR_MS })
  const remotesSync = opSync({ run: () => remotes.load(), throttleMs: SLOW_MIRROR_MS })
  // Completion names for the filter bar: loaded while it (or its help) is in use.
  const revsetSymbolsSync = opSync({
    run: () => revsetSymbols.load(),
    enabled: () => revsetFocused || revsetHelpOpen,
    throttleMs: SLOW_MIRROR_MS,
  })
  // startFresh: the scan never runs at mount or tab-switch — only in reaction
  // to operations that happen while the app is open.
  const staleImmSync = opSync({ run: () => staleImm.load(), throttleMs: SLOW_MIRROR_MS, startFresh: true })

  // loadLog is log.load's SOLE caller, so a per-run counter tells a superseded
  // run (a newer loadLog started) from an errored one (still latest, log.error
  // set) — log.load() itself returns false for both.
  let logRunGen = 0
  // The filter of the last APPLIED log load — what the graph actually shows,
  // unlike revsetFilter (the input's live text, incl. unsubmitted/rejected
  // revsets). null until the first load applies. Reported via /api/focus.
  let appliedRevset = $state<string | null>(null)
  /** The log got no answer, so its rows stay. What was asked with it is given up:
   *  a new filter (typed, a preset, an eye, an agent's), a revision to select (a
   *  jump, `?change=`). Kept, it would wait for the next load that succeeds, and
   *  swap the rows or move the cursor under whatever the user is typing by then.
   *  The input keeps the new filter's text, so Enter asks again. */
  function keepRowsFilter() {
    if (destroyed || revisions.length === 0 || appliedRevset === null) return
    const p = pendingSelect
    pendingSelect = null
    const what = p?.restoreRevset !== undefined ? `The lookup of ${p.ref}`
      : p ? 'The jump' : revsetFilter !== appliedRevset ? 'The new filter' : null
    if (!what) return
    if (revsetFilter !== appliedRevset) {
      if (p && holdsOurLocator(p) && revsetDraft === revsetFilter) revsetDraft = appliedRevset // nobody typed it
      else unansweredRevset = revsetFilter
      revsetFilter = appliedRevset
    }
    alsoSay(unread ? unread.over : message, `${what} got no answer, so the list stays as it was`)
  }
  /** The revision whose editor in the diff panel is in use: it holds unsaved text,
   *  or the focus, or is still on its way (unsaved.opening). No log load may move
   *  the panel off it, whoever asked for the load and however late it lands: the
   *  editor would go, or never come, and the letters typed on would run as
   *  shortcuts. The one exception is what the user agreed to: asking for another
   *  list or revision with an editor open lets go of it (unsaved.ts's `discarded`
   *  and `opening`, DescEdit.focus) until they type in it again. */
  function idInEdit(): string | null {
    if (activeView !== 'log') return null // the diff panel, and its editors, are unmounted
    const shown = shownRevision()
    if (shown && unsaved.isOpening(effectiveId(shown.commit))) return effectiveId(shown.commit)
    const at = document.activeElement
    if (descEditVisible && (descEditVisible.focus || at?.closest('.desc-editor'))) return descEditVisible.targetId
    return loadedTarget?.kind === 'single' && (unsaved.any('selection') || at?.closest('.diff-panel .cm-editor, .annotation-bubble'))
      ? loadedTarget.changeId : null
  }

  /** A mode takes the cursor's row as its destination, and a dialog or the palette
   *  acts on it ("Push current change", "Abandon selected revision"): no log load,
   *  however late it lands, and no editor that closes may move it beneath them. */
  const cursorInUse = () => inlineMode || anyModalOpen

  // A dialog, a menu or the palette gives the focus back to the text field it was
  // opened over. Left on the page, the next letters would be shortcuts.
  let beneath: { focus: () => void } | null = null
  $effect.pre(() => {
    if (!anyModalOpen) return
    const at = document.activeElement
    if (isTextField(at)) beneath = at as HTMLElement
  })
  $effect(() => {
    if (anyModalOpen) return
    const field = beneath
    beneath = null
    const at = document.activeElement
    if (field && !untrack(() => inlineMode) && (!at || at === document.body)) field.focus()
  })

  /** Nothing holds the cursor any more (the editor has closed, the mode or dialog
   *  has ended): it goes where the list wants it, and the diff with it. */
  function releaseHeld() {
    if (!held || destroyed || idInEdit()) return
    if (cursorInUse()) { dropHeldNote(); held = { ...held, note: null, due: true }; return }
    const moves = held.then !== null || heldIsGone || selectedIndex < 0
    const { then, path } = held
    letGoOfHeld()
    noteHiddenDraft() // a view switch hides the description editor, with its text, without asking
    if (!moves) return
    if (then !== null && rowOf(then)) {
      selectedId = then
      if (path) pendingNavScroll = { changeId: then, path }
    }
    reconcileCursor(false)
    followCursor()
  }
  /** The user moved on from it by themselves, or it closed. */
  function letGoOfHeld() {
    dropHeldNote()
    held = null
  }
  /** What was said of the held editor is no longer so. A failed load may have added
   *  its own news to it (alsoSay), which stays. */
  function dropHeldNote() {
    const note = held?.note
    if (!note) return
    const rest = (m: Message | null | undefined): Message | null =>
      !m || m.text === note ? null : m.text.startsWith(`${note}. `) ? { kind: 'error', text: m.text.slice(note.length + 2) } : m
    if (!message?.text.startsWith(note)) return
    const load = unread && { ...unread, over: rest(unread.over) }
    setMessage(rest(message))
    unread = load // still to be cleared once the list is back
  }
  // The description editor isn't in `unsaved` for as long as it is mounted.
  $effect(() => { if (!descEditVisible) untrack(releaseHeld) })
  $effect(() => { if (!cursorInUse()) untrack(() => { if (held?.due) releaseHeld() }) })
  $effect(() => { if (!checksInUse()) untrack(() => { if (dropChecks() && !heldIsGone) followCursor() }) })

  /** The cursor stays on its revision while the list has it, else (or on a
   *  reset) it goes to the working copy. */
  function reconcileCursor(reset: boolean) {
    if (!reset && selectedId !== null && rowOf(selectedId)) return
    selectedId = workingCopyEntry ? effectiveId(workingCopyEntry.commit) : null
  }
  /** The diff follows the cursor after a load moved either. */
  function followCursor() {
    if (diffFrozen) return // squash/split show their SOURCE while the cursor picks a destination
    if (selectedIndex >= 0 && checkedRevisions.size === 0) {
      // Same revision after a refresh → navigator's isRefresh path + the
      // commit_id cache make this a no-op render-wise (no spinner, no fetch
      // unless the commit was actually rewritten). Different/fallback
      // revision → real load.
      nav.loadDiffAndFiles(revisions[selectedIndex].commit)
    } else if (selectedIndex < 0) {
      nav.reset()
    }
  }

  /** Typed text whose revision isn't in view: say so once, with the text — it's
   *  hidden, not lost. */
  function noteHiddenDraft() {
    if (!descEdit) return
    if (rowOf(descEdit.targetId)) descEdit.hiddenNoted = false
    else if (!descEditDirty()) descEdit = null
    else if (!descEdit.hiddenNoted) {
      descEdit.hiddenNoted = true
      setMessage({ kind: 'warning', text: `Description draft for ${descEdit.targetId.slice(0, 8)} is hidden — its revision is not in view`, details: descEdit.draft })
    }
  }

  async function loadLog(): Promise<boolean> {
    const run = ++logRunGen

    const filter = revsetFilter
    let resetRequested = false
    let focused: Element | null = null
    const ok = await log.load(filter || undefined, rowsStay => {
      focused = document.activeElement
      if (destroyed || run !== logRunGen) return // superseded: for the load after it to decide
      // Taken only now, so that `r` before a new filter's answer doesn't lose it.
      resetRequested = pendingResetSelection
      pendingResetSelection = false
      // Before the rows change: the render that takes them must find the editor held.
      const id = idInEdit()
      const row = id === null ? null : rowOf(id) ?? (held && effectiveId(held.row.commit) === id ? held.row : null)
      if (row) { held = { then: null, note: null, ...held, row, due: false }; return }
      if (rowsStay) return // a held editor stays too, and may be typed in before the next load
      const at = held?.row ?? headerRevision ?? selectedRevision
      if (at && cursorInUse()) { held = { then: null, note: null, ...held, row: rowOf(effectiveId(at.commit)) ?? at, due: true }; return }
      // Not in use any more (nothing typed, no focus), so this load may close it: the
      // jump that waited goes ahead, unless the user has asked for another list since.
      if (held?.then && !resetRequested && !pendingSelect) pendingSelect = { ref: held.then, widen: false, path: held.path }
      letGoOfHeld()
    })
    // A tab switch remounted App while the log was out: this instance's deriveds
    // are dead, its diff and evolog are gone, and the focus now belongs to the
    // new instance. Nothing below is ours to do.
    if (destroyed) return false
    if (ok) {
      appliedRevset = filter
      if (unread) setMessage(unread.over) // the list is back
    }
    // Only focus the reload's own re-render moved onto an empty input: from the
    // response to here only microtasks run (among them the apply and its
    // render), never a user event, so the user can't be the cause. Focus that moved while the request was out
    // belongs to the user, whenever the press behind it came — `/` into the
    // destination picker or the revset input, a click into a field, or the
    // describe editor that `e` opens once its text arrives. Blurring it turns
    // their typing into hotkeys (in a rebase, Enter runs onto the cursor row).
    if (document.activeElement !== focused) blurActiveInput()
    if (!ok) {
      // Superseded or errored — don't post-process stale state. One exception:
      // the ERRORED widen reload of a `?change=` locate (an ambiguous short
      // prefix errors even inside present()). Never leave the locator in the
      // filter: clear the slot, put the previous revset back, and keep jj's
      // error message (no not-found overwrite). A superseded run leaves the
      // slot for whichever load actually applies.
      // (Sole-caller invariant: still-latest + !ok ⇒ the load threw — no
      // log.error check, so an empty-message error can't masquerade as
      // superseded and strand the locator.)
      const errored = run === logRunGen
      if (errored && pendingSelect?.restoreRevset !== undefined) {
        const p = pendingSelect
        pendingSelect = null
        unread = null // the reload below must not clear why
        restorePreWidenRevset(p)
      } else if (errored && revisions.length === 0 && !diffFrozen && !held) {
        nav.reset() // a rejected revset blanks the graph; don't keep its old diff
      }
      return false
    }
    // Deferred selection (jumpToBookmark, `?change=` URL intent). Applied
    // loads only → race-free vs supersedes. A hit suppresses resetSelection
    // (which handleRevsetSubmit requested via pendingResetSelection); a
    // widen/restore resubmit makes THIS load stale — stop here, the reload
    // reconciles (handleRevsetSubmit already reset the diff/checks).
    const pend = consumePendingSelect()
    if (pend.status === 'resubmitted') return true
    if (held) {
      // The cursor and the diff stay, a jump waits. (In a frozen mode the cursor is on
      // the destination, and `held.row` is the source.)
      const id = effectiveId(held.row.commit)
      const then = pend.hit ?? (resetRequested ? null : held.then)
      if (!diffFrozen) selectedId = id
      const waits = then !== null && then !== selectedId ? rowOf(then) : undefined
      // Nothing new is said beneath a mode or a dialog: it is what the cursor waits for.
      const note = (held.due || diffFrozen) && held.note === null ? null
        : waits ? `The cursor goes to ${waits.commit.change_id.slice(0, 8)} once you save or cancel your edit of ${id.slice(0, 8)}`
        : heldIsGone ? `${id.slice(0, 8)} is no longer in view — its editor stays open until you save or cancel` : null
      if (note !== held.note) {
        if (held.note && message?.text === held.note) setMessage(null)
        if (note) setMessage({ kind: 'warning', text: note })
      }
      held = { ...held, then: waits ? then : null, note, path: pend.hit ? pend.path : held.path }
    } else if (pend.hit) {
      selectedId = pend.hit
    } else {
      // Identity reconciliation: if the selected revision still exists, the
      // cursor stays on it (selectedIndex re-derives its possibly-shifted
      // position). If it disappeared (external abandon, narrower revset) — or a
      // reset was requested — fall back to the working copy.
      reconcileCursor(resetRequested)
    }
    if (!held || descEdit?.targetId !== effectiveId(held.row.commit)) noteHiddenDraft()
    // `?path=`: scroll the finally-selected revision's diff to the file, via the
    // agent-navigate pendingNavScroll machinery (waits for that diff to be the
    // loadedTarget; identity-checked, so a j/k away drops it).
    if (pend.path && selectedId !== null && !held) pendingNavScroll = { changeId: selectedId, path: pend.path }
    dropChecks()
    lastCheckedIndex = -1
    if (!heldIsGone) followCursor()
    // Oplog/bookmarks panels are NOT chained here — their op-syncs notice the
    // same op-id change that triggered this load and refresh themselves (and
    // panel-open / userRefresh call their refresh() explicitly). The EVOLOG is
    // chained, after reconciliation: it follows the selection, which the lines
    // above may have just moved — an op-sync can't know that.
    if (evologOpen) void loadEvolog()

    return true
  }

  /** The selected revision's evolution log. */
  async function loadEvolog() {
    const entry = revisions[selectedIndex]
    if (entry && await evolog.load(effectiveId(entry.commit)) && !destroyed && unread?.what === EVOLOG) setMessage(unread.over)
  }
  // It has no op-sync (above), so nothing else tries it again once the event
  // stream is back. When the log failed too, the log's reload loads it.
  $effect(() => {
    void reconnects
    untrack(() => { if (evologOpen && evolog.error && !log.error) void loadEvolog() })
  })

  // Move cursor without loading diff/files — used in squash mode where
  // the diff is intentionally frozen on the source revision
  function selectRevisionCursorOnly(index: number) {
    const entry = revisions[index]
    if (!entry) return
    selectedId = effectiveId(entry.commit)
    if (!diffFrozen) letGoOfHeld()
  }

  /** `@` and the palette's "Jump to working copy". The palette works inside a
   *  mode, so a frozen one (squash, split, Edit parents) moves only the cursor,
   *  as a graph click does: the diff stays on the revision the mode works on,
   *  which its execute reads (rename sources, the split's file list). */
  function jumpToWorkingCopy() {
    if (workingCopyIndex < 0) return
    if (diffFrozen) selectRevisionCursorOnly(workingCopyIndex)
    else selectRevision(workingCopyIndex)
  }

  let prevSelectedIndex = -1
  let navDirection: 1 | -1 = 1

  /** May the diff move on to revision `id`? Asks when open editors would be lost. */
  function mayLeaveDiff(id: string | undefined): boolean {
    const staying = loadedTarget?.kind === 'single' && loadedTarget.changeId === id
    return staying || mayLeaveEditors()
  }
  /** The user asks for another revision or list: may the diff panel's editors go?
   *  A description draft is kept, hidden, so it isn't asked about. */
  function mayLeaveEditors(): boolean {
    if (!unsaved.confirmDiscard('selection')) return false
    if (descEdit) descEdit.focus = false
    return true
  }

  /** A frozen mode (squash, split, Edit parents) shows its source's diff while the
   *  cursor may sit elsewhere. Ending it moves the diff to the cursor (Escape
   *  resyncs, Enter's refresh follows the cursor), which unmounts the source's
   *  file editors and review comment: ask first, as a selection move does. */
  function mayLeaveFrozenMode(): boolean {
    if (!diffFrozen) return true
    const cur = revisions[selectedIndex]
    return mayLeaveDiff(cur ? effectiveId(cur.commit) : undefined)
  }

  /** False = not selected (no such row, or the user kept their unsaved edits). */
  function selectRevision(index: number): boolean {
    // An operation that lands after a tab switch still selects (a slide selects
    // what it moved): nothing here is shown, and its loads would go to the new tab.
    if (destroyed) return false
    const entry = revisions[index]
    // Callers bounds-check (navKey, '@', jumpToBookmark, RevisionGraph rows),
    // so a missing entry only means an empty list — leave selection unchanged.
    if (!entry) return false
    const id = effectiveId(entry.commit)
    if (!mayLeaveDiff(id)) return false
    const moved = index !== prevSelectedIndex
    if (moved) navDirection = index > prevSelectedIndex ? 1 : -1
    prevSelectedIndex = index
    selectedId = id
    // An untouched editor closes on navigation; a dirty draft is kept (hidden).
    if (held && effectiveId(held.row.commit) !== id) letGoOfHeld()
    if (descEdit && descEdit.targetId !== id) {
      descEdit.focus = false // j/k back onto it must stay j/k
      if (descEditDirty()) noteHiddenDraft()
      else descEdit = null
    }

    // Clicking away from the divergent change closes the panel (intent =
    // "done looking at this"). Clicking the SAME change is a no-op — panel
    // stays open. j/k doesn't reach here (anyModalOpen gates it) so only
    // mouse clicks trigger this path.
    if (divergence.active && entry.commit.change_id !== divergence.changeId) {
      divergence.cancel()
    }

    // Scheduling (rAF/debounce/cancel) lives in navigator now. abort covers
    // the cursor moving on via any path before the schedule fires (loadLog's
    // working-copy fallback, selectRevisionCursorOnly in branches view).
    // IDENTITY comparison — a row-shifting refresh that leaves the cursor on
    // this same revision must NOT abort the scheduled apply.
    const hit = checkedRevisions.size === 0 ? getCached(entry.commit.commit_id) : null
    if (hit) {
      nav.navigateCached(entry.commit, hit, () => selectedId !== id)
    } else {
      // getCommit re-read at fire — rapid uncached j/k coalesces to CURRENT
      // cursor, not scheduled-time cursor.
      nav.navigateDeferred(() => shownRevision()?.commit ?? null, hasChecked)
    }
    // Evolog is uncached — always debounce to avoid one network request per
    // keypress during rapid j/k with the panel open.
    if (evologOpen) {
      clearTimeout(evologDebounceTimer)
      evologDebounceTimer = setTimeout(() => {
        // Reads the cursor at fire time, so rapid j/k coalesces to wherever it ends up.
        void loadEvolog()
      }, 50)
    }

    // Held j/k over cached revisions never settles: stay ahead of it here.
    if (moved && hit) prefetchNeighbour(entry.commit.commit_id)
    return true
  }

  // Opportunistic prefetch: warm the cache for the next revision in the navigation
  // direction, once the CURRENT one is there (`commitId` = what settled) — during
  // rapid uncached j/k, prefetches for skipped-past revisions waste bandwidth and
  // contend with the main load.
  function prefetchNeighbour(commitId: string): void {
    // A diff that lands after a tab switch still settles here.
    if (destroyed) return
    if (hasChecked() || revisions[selectedIndex]?.commit.commit_id !== commitId) return
    const next = revisions[selectedIndex + navDirection]
    if (next) prefetchRevision(next.commit.commit_id)
  }

  function selectByChangeId(changeId: string): boolean {
    if (destroyed) return false // as selectRevision, before reading the dead list
    const idx = revisions.findIndex(r => effectiveId(r.commit) === changeId)
    return idx >= 0 && selectRevision(idx)
  }

  /** Select by a user/agent-supplied REF (unique prefix or full-length id —
   *  same matcher as `?change=`), vs selectByChangeId's exact effectiveId for
   *  ids the UI itself produced. Returns the matched row (callers stamp its
   *  effectiveId, not the ref) or null. */
  function selectByRef(ref: string): LogEntry | null {
    if (destroyed) return null // as selectRevision, before reading the dead list
    const idx = findRevisionIndexByRef(revisions, ref)
    if (idx < 0) return null
    selectRevision(idx)
    return revisions[idx]
  }

  /** Deferred-selection slot, consumed ONLY by loadLog's reconciliation of an
   *  APPLIED load (superseded/errored loads never reach it — so supersedes are
   *  race-free by construction: whichever load actually lands consumes it).
   *  State machine (see consumePendingSelect / loadLog's error path):
   *    armed    {ref, widen:true}            hit → select (+path scroll), clear
   *                                          miss, id-like → spend: remember restoreRevset,
   *                                            revsetFilter = locatorRevset(ref), resubmit
   *                                          miss, not id-like → warn "use ?revset=", clear
   *    spent    {ref, widen:false, restoreRevset}
   *                                          hit → select, clear (locator stays: it shows the target)
   *                                          miss / jj error → clear, restore restoreRevset iff the
   *                                            filter is still OUR locator, warn (an error keeps
   *                                            jj's message instead of the not-found warning)
   *    plain    {ref, widen:false}           jumpToBookmark: hit → select; miss → silent, clear
   *  Any explicit USER revset submission (input Enter/Escape, preset/example,
   *  clear) goes through userRevsetSubmit, which demotes armed → plain and
   *  drops a spent slot: stale URL intent must never WIDEN over a revset the
   *  user typed later (an armed slot otherwise survives an errored first load
   *  indefinitely), while a hit inside their own view still selects; and a
   *  superseded in-flight widen ends silently instead of warning against an
   *  unrelated view.
   *  Seeded from the one-shot init.selectRef/selectPath so the FIRST applied
   *  loadLog selects a `?change=` target directly — no @-flash, no second diff
   *  load, no promise chain to race. Set BEFORE a revsetFilter write so the
   *  triggered loadLog sees it. */
  interface PendingSelect {
    /** change/commit id, full or unique prefix ('' = `?path=` alone: no select, just scroll) */
    ref: string
    /** may widen the revset once on a miss (URL intent only) */
    widen: boolean
    /** present once the widen is spent: the filter to put back if the locate fails */
    restoreRevset?: string
    /** `?path=`: scroll the selected revision's diff here (via pendingNavScroll) */
    path?: string
  }
  let pendingSelect: PendingSelect | null = (init?.selectRef || init?.selectPath)
    ? { ref: init.selectRef ?? '', widen: true, path: init.selectPath }
    : null

  /** True iff the filter still holds the locator WE installed for this slot —
   *  the guard before restoring: never clobber a revset the user typed since. */
  const holdsOurLocator = (p: PendingSelect) =>
    p.restoreRevset !== undefined && revsetFilter === locatorRevset(p.ref)

  /** Put back the pre-widen filter and reload, WITHOUT userRefresh's
   *  setMessage(null) — the caller's warning / jj's error must stay visible. */
  function restorePreWidenRevset(p: PendingSelect) {
    if (!holdsOurLocator(p)) return
    // Leave text the user has started typing over our locator.
    if (revsetDraft === revsetFilter) revsetDraft = p.restoreRevset!
    revsetFilter = p.restoreRevset!
    nav.cancelSchedule()
    doneWithChecks()
    pendingResetSelection = true
    void logSync.refresh()
  }

  /** loadLog's reconciliation step for the slot (applied loads only).
   *  `hit`: the effectiveId to select (suppress resetSelection). `status`:
   *  'resubmitted' = a widen/restore reload was kicked, so the caller stops
   *  post-processing this now-stale load; 'done' otherwise. `path`: a `?path=`
   *  scroll to arm against whatever revision the caller's reconciliation
   *  finally selects (the hit, or @ for `?path=` alone). */
  function consumePendingSelect(): { status: 'done' | 'resubmitted'; hit?: string; path?: string } {
    const p = pendingSelect
    pendingSelect = null
    if (!p) return { status: 'done' }
    if (!p.ref) return { status: 'done', path: p.path } // `?path=` alone
    const idx = findRevisionIndexByRef(revisions, p.ref)
    if (idx >= 0) return { status: 'done', hit: effectiveId(revisions[idx].commit), path: p.path }
    if (p.widen) {
      if (!isRevisionIdLike(p.ref)) {
        setMessage({ kind: 'warning', text: `"${p.ref}" is not a change/commit id — use ?revset= for bookmarks or revset expressions` })
        return { status: 'done' }
      }
      // Spend the one widen: keep the slot, swap in the locator, reload. The
      // reload's own (applied) reconciliation lands in the `spent` branch.
      pendingSelect = { ...p, widen: false, restoreRevset: revsetFilter }
      setRevset(locatorRevset(p.ref))
      void handleRevsetSubmit()
      return { status: 'resubmitted' }
    }
    if (p.restoreRevset !== undefined) {
      // Widen spent and still missing. Restore first (only if the filter is
      // still our locator), THEN warn — restore doesn't clear messages. If the
      // filter is no longer our locator, this applied load is something else
      // (the locator load never landed) — "also tried" would be false, so end
      // silently.
      if (!holdsOurLocator(p)) return { status: 'done' }
      restorePreWidenRevset(p)
      setMessage({ kind: 'warning', text: `Revision ${p.ref} not found (also tried ${locatorRevset(p.ref)})` })
      return { status: 'resubmitted' }
    }
    return { status: 'done' } // plain (jumpToBookmark) miss — silent, as before
  }

  // Right-click on a RevisionGraph bookmark badge. The component emits only the
  // bookmark name (domain object); App builds the items (CLAUDE.md "Adding a
  // context-menu surface"). Create PR… appears only for eligible (pushed,
  // PR-less) bookmarks — createPRBookmarks already encodes that.
  /** "Open PR #N ↗" menu item for a bookmark with an open PR, else null. A
   *  non-badge path to the PR (the badge is a small click target). */
  function openPRItem(name: string): ContextMenuItem | null {
    const pr = prByBookmark.get(name)
    return pr ? { label: `Open ${prLabel(pr)} ↗`, action: () => window.open(pr.url, '_blank', 'noopener') } : null
  }

  function openRevisionBookmarkContextMenu(name: string, x: number, y: number) {
    const items: ContextMenuItem[] = []
    const openPR = openPRItem(name)
    const headRepo = createPRBookmarks.get(name)
    if (openPR) items.push(openPR)
    if (headRepo) {
      items.push({ label: `Create ${prNoun(forge)}…`, action: () => createPR(name, headRepo) })
    }
    items.push({ label: `Copy name (${name})`, action: () => navigator.clipboard.writeText(name) })
    contextMenu = { items, x, y }
  }

  function showBookmarkContextMenu(bm: Bookmark, actions: BookmarkRowActions, x: number, y: number, jumpTarget?: string) {
    const pd = actions.pushDelete
    const delOp: BookmarkOp = pd[0]
      ? { action: 'push-delete', bookmark: bm.name, remote: pd[0] }
      : { action: 'delete', bookmark: bm.name }
    const delLabel = pd[0]
      ? `Push delete → ${pd[0]}${pd.length > 1 ? ` (+${pd.length - 1})` : ''}`
      : 'Delete'
    const items: ContextMenuItem[] = [
      { label: 'Jump to revision', shortcut: '⏎', disabled: !actions.jump,
        action: () => jumpToBookmark(bm, jumpTarget) },
      { separator: true },
    ]
    // "Create PR…" — only when the branch is pushed to a remote on a known
    // forge, with no open PR. Hidden (not shown-disabled) otherwise: a
    // local-only or already-PR'd branch has no sensible compare URL, and the
    // menu already carries many items. Placed near the top — it's a common
    // next-step after pushing a new branch.
    const openPR = openPRItem(bm.name)
    const headRepo = bookmarkHeadRepo(bm, remotes.value)
    const create = canCreatePR({ hasLocalRef: !!bm.local, headRepo, pr: prByBookmark.get(bm.name) }, remotes.value)
    if (openPR) items.push(openPR)
    if (create) items.push({ label: `Create ${prNoun(forge)}…`, action: () => createPR(bm.name, headRepo) })
    if (openPR || create) items.push({ separator: true })
    // A remote-only bookmark's forget reaches the name on every remote: say which.
    const forgetReach = forgetRemotes(bm).map(r => '@' + r).join(', ')
    items.push(
      { label: delLabel, shortcut: 'd', danger: true, disabled: !actions.del && !pd[0],
        action: () => handleBookmarkOp(delOp) },
      { label: forgetReach ? `Forget ${forgetReach}` : 'Forget', shortcut: 'f', danger: true,
        action: () => handleBookmarkOp(forgetOp(bm)) },
    )
    for (const t of actions.track) {
      items.push({
        label: t.action === 'track' ? `Track @${t.remote}` : `Untrack @${t.remote}`,
        shortcut: actions.track.length === 1 ? 't' : undefined,
        action: () => handleBookmarkOp({ action: t.action, bookmark: bm.name, remote: t.remote }),
      })
    }
    // "Set to <remote>" — conflict-resolution shortcut. Empty array on
    // non-conflict (computeActions only populates on conflict + has local),
    // so this loop no-ops then. Multiple items if multiple tracked remotes;
    // user picks the canonical one. Not flagged danger — it's recovery
    // (snap to known-good remote state), and jj op undo reverses it.
    for (const remote of actions.setToRemote) {
      items.push({
        label: `Set to ${remote}`,
        action: () => handleBookmarkOp({ action: 'set-to-remote', bookmark: bm.name, remote }),
      })
    }
    items.push(
      { separator: true },
      { label: `Copy name (${bm.name})`, action: () => navigator.clipboard.writeText(bm.name) },
    )
    contextMenu = { items, x, y }
  }

  // Keyboard-triggered track submenu — used when `t` is pressed on a
  // bookmark with multiple remotes. Reuses the ContextMenu component.
  function showTrackMenu(bm: Bookmark, opts: import('./lib/bookmark-sync').TrackOption[], x: number, y: number) {
    contextMenu = {
      items: opts.map(t => ({
        label: t.action === 'track' ? `Track @${t.remote}` : `Untrack @${t.remote}`,
        action: () => handleBookmarkOp({ action: t.action, bookmark: bm.name, remote: t.remote }),
      })),
      x, y,
    }
  }

  // overrideCommitId: when jumping from a BookmarksPanel remote-group row,
  // bm.commit_id is the "primary" (local if exists, else defaultRemote) but
  // the row DISPLAYED the scoped remote's commit_id — display and click must
  // agree. The override is passed through from row.jumpTarget.
  //
  // Does NOT switch activeView — the branches panel stays open in the right
  // column so the selection highlight appears in the graph on the left. In
  // branches view, skip diff load (panel occupies the diff slot).
  function jumpToBookmark(bm: Bookmark, overrideCommitId?: string) {
    const commitId = overrideCommitId ?? bm.commit_id
    // Conflict gate dropped — BookmarksPanel now supplies overrideCommitId
    // (= added_targets[0]) for conflicted rows. !commitId alone catches the
    // unjumpable case (no override passed AND no bm.commit_id).
    if (!commitId) return
    const select = activeView === 'branches' ? selectRevisionCursorOnly : selectRevision
    const idx = revisions.findIndex(r => r.commit.commit_id === commitId)
    if (idx >= 0) { select(idx); return }
    if (!mayLeaveEditors()) return
    // Not loaded: reload with a context-preserving revset. | @ keeps the
    // working copy visible for @-jump-back. A commit_id goes through idRevset
    // (a tag named like it must not stand in); a bookmark goes by
    // bookmarkRevset, so neither a tag of its name nor revset operators in it
    // (@ in git refs) can stand in.
    pendingSelect = { ref: commitId, widen: false }
    const target = (bm.local && !overrideCommitId) ? bookmarkRevset(bm.name) : idRevset(commitId)
    setRevset(`ancestors(${target}, 20) | @`)
    handleRevsetSubmit()
  }

  /** Selects the row a menu was opened on and acts on it. The list may have loaded
   *  without it beneath the menu. */
  function onRow(id: string, act: () => unknown) {
    if (!rowOf(id)) setMessage({ kind: 'warning', text: `${id.slice(0, 8)} isn't in the list any more` })
    else if (selectByChangeId(id)) act()
  }

  function openRevisionContextMenu(changeId: string, x: number, y: number) {
    const idx = revisions.findIndex(r => effectiveId(r.commit) === changeId)
    const entry = idx >= 0 ? revisions[idx] : undefined
    const commitId = entry?.commit.commit_id ?? ''
    const slideUp = computeSlide(revisions, idx, 'up')
    const slideDown = computeSlide(revisions, idx, 'down')
    // Mode-transition items (Rebase/Squash/Split/Describe/New/Edit) are gated
    // on !inlineMode — clicking Split while already in squash mode would call
    // cancelInlineModes() + split.enter() in one tick, leaving FileSelectionPanel
    // mounted but unfocused (BACKLOG #30). Abandon stays enabled — it's a
    // straight mutation, no mode entry.
    const items: ContextMenuItem[] = [
      { label: 'Edit working copy', disabled: inlineMode, action: () => handleEdit(changeId) },
      { label: 'New revision', shortcut: 'n', disabled: inlineMode, action: () => handleNew(changeId) },
      { label: 'Describe', shortcut: 'e', disabled: inlineMode, action: () => onRow(changeId, () => startDescriptionEdit()) },
      { separator: true },
      { label: 'Rebase...', shortcut: 'R', disabled: inlineMode, action: () => onRow(changeId, () => enterRebaseMode()) },
      { label: 'Squash...', shortcut: 'S', disabled: inlineMode, action: () => onRow(changeId, () => enterSquashMode()) },
      { label: 'Split...', shortcut: 's', disabled: inlineMode, action: () => onRow(changeId, () => enterSplitMode()) },
      { label: 'Edit parents…', shortcut: 'M', disabled: inlineMode || !!entry?.commit.immutable, action: () => onRow(changeId, () => enterMegamergeMode(changeId)) },
      { label: 'Slide up', shortcut: '⇧K', disabled: inlineMode || !slideUp.ok, action: () => onRow(changeId, () => handleSlide('up')) },
      { label: 'Slide down', shortcut: '⇧J', disabled: inlineMode || !slideDown.ok, action: () => onRow(changeId, () => handleSlide('down')) },
      { separator: true },
      { label: 'Set bookmark...', shortcut: 'B', disabled: inlineMode, action: () => onRow(changeId, () => openModal('bookmarkInput')) },
      { separator: true },
      // Add-here passes the change_id as the new workspace's parent revision
      // (`-r` → `jj new` semantics). Local-fs only (handleWorkspaceAdd derives a
      // sibling dir on disk); disabled in SSH mode, same as the palette command.
      { label: 'Add workspace here…', disabled: inlineMode || sshMode !== false, action: () => handleWorkspaceAdd(changeId) },
    ]
    // One-shot @-parent edits: only for a revision X that isn't @ itself, when
    // @ exists in the log and is mutable. "Add" appears when X isn't already a
    // parent of @; "Remove" when it is (disabled if it's @'s only parent —
    // a commit must keep ≥1 parent). Both rebase @ onto the full new set.
    const wc = workingCopyEntry
    if (entry && !entry.commit.is_working_copy && wc && !wc.commit.immutable) {
      const wcParents = wc.commit.parent_ids ?? []
      const isParentOfWc = wcParents.includes(commitId)
      items.push({ separator: true })
      if (isParentOfWc) {
        items.push({
          label: 'Remove from parents of @',
          disabled: inlineMode || wcParents.length <= 1,
          action: () => editWorkingCopyParent(effectiveId(wc.commit), commitId, 'remove'),
        })
      } else {
        items.push({
          label: 'Add as parent of @',
          disabled: inlineMode,
          action: () => editWorkingCopyParent(effectiveId(wc.commit), commitId, 'add'),
        })
      }
    }
    if (entry?.commit.divergent) {
      items.push(
        { separator: true },
        { label: 'Resolve divergence...', action: () => openDivergence(entry.commit.change_id) },
      )
    }
    items.push(
      { separator: true },
      { label: `Copy change ID (${(entry?.commit.change_id ?? changeId).slice(0, 8)})`, action: () => navigator.clipboard.writeText(entry?.commit.change_id ?? changeId) },
      { label: `Copy commit ID (${commitId.slice(0, 8)})`, action: () => navigator.clipboard.writeText(commitId) },
      // The persistent discoverability surface for routable URLs (?change=):
      // changeId here is effectiveId, so a divergent commit links by commit_id.
      { label: 'Copy link to this change', action: () => navigator.clipboard.writeText(changeLink(location.origin, changeId)) },
      { separator: true },
      { label: 'Abandon', action: () => handleAbandon(changeId), danger: true },
    )
    contextMenu = { items, x, y }
  }

  // INTENT — what the diff panel should be showing, derived from cursor + checks.
  // Moves ahead of loadedTarget during cache-miss fetches. Used only to DRIVE
  // loads, not to describe what's on screen (that's loadedTarget above).
  let intendedTarget = $derived<DiffTarget | undefined>(
    checkedCommitIds.length > 0
      ? { kind: 'multi', revset: multiRevset(checkedCommitIds), commitIds: checkedCommitIds }
    : selectedRevision
      ? singleTarget(selectedRevision.commit)
    : undefined
  )
  // Reload diff/files when checked revisions change.
  // Skip when diffFrozen — diff is intentionally frozen on source revision.
  // Routed through nav.loadMulti so loadedTarget+diffContentKey advance with
  // diff.value (the contentMatchesTarget invariant in DiffPanel).
  $effect(() => {
    if (intendedTarget?.kind !== 'multi') return
    if (diffFrozen) return
    nav.loadMulti(intendedTarget)
  })

  // Builds the unified Message for a successful mutation. Warnings demote
  // kind to 'warning' and surface as first-line suffix; full warning text +
  // jj's stdout land in details for [+N] expansion.
  function mutationMessage(successMsg: string, result: MutationResult): Message {
    // server.go: runMutationWithInput only populates warnings when hasWarningLine()
    // found a "Warning:"-prefixed line — but stderr may have informational preamble
    // before it (e.g. "Rebased 3 commits\nWarning: conflict in foo.go"). Show the
    // first Warning: line in the toast, not the informational one.
    const warn = operationAnswer(result).warnings
    const details = [warn, result.output].filter(Boolean).join('\n') || undefined
    if (!warn) return { kind: 'success', text: successMsg, details }
    const firstWarn = warn.split('\n').find(l => l.startsWith('Warning:')) ?? warn.split('\n')[0]
    return { kind: 'warning', text: `${successMsg} — ${firstWarn}`, details }
  }

  async function runMutation<R extends MutationResult>(
    fn: () => Promise<R>,
    successMsg: string | ((result: R) => string),
    opts?: { before?: () => void, after?: () => void, changedText?: string | (() => string), failure?: (e: unknown) => Message | undefined },
  ) {
    return withMutation(async () => {
      try {
        opts?.before?.()
        const result = operationAnswer(await fn())
        setMessage(mutationMessage(typeof successMsg === 'string' ? successMsg : successMsg(result), result))
        opts?.after?.()
        await logSync.refresh()
      } catch (e) {
        const failure = opts?.failure?.(e)
        if (failure) setMessage(failure)
        else showChangedUnderneathError(e, { text: typeof opts?.changedText === 'function' ? opts.changedText() : opts?.changedText })
      }
    })
  }

  /** The Expect for operands held as effectiveIds: a divergent row goes by
   *  commit_id, and acting on that commit once a rewrite outside has hidden it
   *  brings it back as one more copy (new, edit, describe, bookmarks) or does
   *  nothing (abandon). See idOperandsExpect. */
  const operandsExpect = (ids: readonly string[]): Expect => idOperandsExpect(revisions, ids)

  const handleAbandon = (id: string) =>
    runMutation(() => api.abandon([id], false, operandsExpect([id])), `Abandoned ${id.slice(0, 8)}`)

  const handleNew = (id: string) =>
    runMutation(() => api.newRevision([id], operandsExpect([id])), `Created new revision from ${id.slice(0, 8)}`)

  const handleEdit = (id: string) =>
    runMutation(() => api.edit(id, false, operandsExpect([id])), `Editing ${id.slice(0, 8)}`)

  // The server refuses an undo that would reverse another workspace's
  // operation or a snapshot of file edits (409, its message says which).
  const handleUndo = () =>
    runMutation(() => api.undo(), r => r.undone ? `Undid: ${r.undone.split('\n')[0]}` : 'Undo successful')

  // One-click stale-WC recovery. `after` clears optimistically — server also
  // clears its flag, but its state event is a round trip away; without this the success toast auto-clears
  // at 3s and the stale warning flashes back for ~2s.
  const handleUpdateStale = () =>
    runMutation(
      () => api.workspaceUpdateStale(),
      'Working copy updated',
      { after: () => { workspaceStale = false } },
    )

  // Recover a stale working copy of ANOTHER workspace by name (issue #21).
  // update-stale is a safe no-op when the workspace is already fresh, so we
  // run it unconditionally — no detection needed.
  const recoverWorkspace = (name: string) =>
    runMutation(
      () => api.updateStaleWorkspace(name),
      // Neutral wording: update-stale is a no-op when the workspace is already
      // fresh (jj exits 0 either way), so we must NOT claim it "updated" it.
      `Ran update-stale on '${name}'`,
    )

  // "Update all workspaces" (issue #21: "after a rebase across branches, update
  // my stale workspaces"). Runs update-stale across every workspace with a
  // known path; the current one goes through its own endpoint (clears the
  // watcher). withMutation gates against concurrent ops; the summary IS the
  // signal (no passive staleness detection). Workspaces predating jj's
  // workspace_store index (no path) are skipped and named.
  function updateAllStaleWorkspaces() {
    const current = currentWorkspace
    const { targets, skipped } = planRecoverAll(workspaceList, current)
    if (targets.length === 0) return
    // One request per workspace, each seconds long over SSH: all of them go to
    // this tab, whichever the user switches to meanwhile.
    const tabApi = bindTab(api)
    return withMutation(async () => {
      let ran = 0
      const failed: string[] = []
      for (const ws of targets) {
        try {
          await (ws.name === current ? tabApi.workspaceUpdateStale() : tabApi.updateStaleWorkspace(ws.name))
          ran++
        } catch { failed.push(ws.name) }
      }
      workspaceStale = false
      await logSync.refresh()
      setMessage(recoverAllMessage(ran, failed, skipped))
    })
  }

  // Stale warning is lower-priority than a mutation error the user just
  // triggered, so `message` wins. Non-dismissable (the problem persists until
  // fixed); the ✕ only dismisses real messages.
  //
  // This only appears when jj's `snapshot.auto-update-stale` is OFF — with
  // the default (true), jj recovers transparently inside the snapshot
  // subprocess and the stale error never surfaces. Mention the config so
  // users who keep hitting this know how to make it permanent.
  const staleWCMessage: Message = {
    kind: 'warning',
    text: 'Working copy is stale — another workspace rewrote shared history',
    details: 'Set jj config `snapshot.auto-update-stale = true` to recover automatically.',
    action: { label: 'Update stale', onClick: handleUpdateStale },
  }
  // issue #21: Clean up runs `jj abandon --ignore-immutable`, which rebases
  // descendants onto the abandoned commit's PARENT. Only safe when stale is a
  // leaf — otherwise the user's work (or worse, immutable trunk) lands on the
  // wrong base. Partition once; both the bar and the action read from this.
  let staleImmSafe = $derived(staleImmutableGroups.filter(g => g.safe))
  let staleImmUnsafe = $derived(staleImmutableGroups.filter(g => !g.safe))
  const staleImmutableMessage: Message | null = $derived(staleImmutableGroups.length > 0 ? {
    kind: 'warning' as const,
    text: `${staleImmutableGroups.length} stale immutable commit${staleImmutableGroups.length !== 1 ? 's' : ''} (likely force-pushed remotely)`
      + (staleImmUnsafe.length > 0 ? ` — ${staleImmUnsafe.length} carrying descendants, rebase those onto the keeper first` : ''),
    details: staleImmutableGroups.map(g =>
      `${g.safe ? '' : '⚠ has descendants — NOT auto-cleaned: '}${g.stale.commit_id.slice(0, 8)} "${g.stale.description}" — keeper: ${g.keeper.commit_id.slice(0, 8)} (${g.keeper.local_bookmarks.concat(g.keeper.remote_bookmarks).join(', ')})`
    ).join('\n'),
    // No action when nothing is safe to abandon — MessageBar renders the ✕
    // dismiss instead (which is a no-op for ambient messages, but at least
    // there's no destructive button to misclick).
    action: staleImmSafe.length > 0
      ? { label: `Clean up ${staleImmSafe.length}`, onClick: handleCleanupStaleImmutable }
      : undefined,
  } : null)

  // Config file has a JSONC syntax error (backend returned 422). Non-dismissable
  // until the user fixes their file — reseeding silently would destroy their
  // comments on the next panel-drag write, so we leave the file alone and
  // surface a warning with an "Edit config" action that opens the JSONC modal.
  const configErrorMessage: Message | null = $derived(config.lastError ? {
    kind: 'warning' as const,
    text: 'Config has a syntax error — open the editor to fix',
    details: config.lastError,
    action: { label: 'Edit config', onClick: () => { configModalOpen = true } },
  } : null)

  // A save was refused because config.json is read-only (home-manager links it
  // into the Nix store). Nothing in the app can fix that, so it's said once:
  // Dismiss hides it for the session (config.dismissReadOnly), and the details
  // carry the server's message naming the file and where to change it instead.
  const configReadOnlyMessage: Message | null = $derived(config.readOnlyError ? {
    kind: 'warning' as const,
    text: 'Config file is read-only — settings changed here are not saved to it',
    details: config.readOnlyError,
    action: { label: 'Dismiss', onClick: () => config.dismissReadOnly() },
  } : null)

  // An older lightjj was started on this page's port, and can't save these two
  // settings from it. Said once, like the read-only notice.
  const configChoicesRefusedMessage: Message | null = $derived(config.choicesRefused ? {
    kind: 'warning' as const,
    text: "Hidden authors and remotes aren't saved — reload the page, then choose again",
    details: 'The lightjj that is running now has no way to save them from this page. An older version was probably started at the same address. Your config file keeps the choices it had.',
    action: { label: 'Dismiss', onClick: () => config.dismissChoicesRefused() },
  } : null)

  // Persistent auto-refresh failure — poll loop hit ≥ 5 consecutive errors.
  // Ranked ABOVE staleWC: when polling itself is broken, stale-WC detection
  // is also impaired (no snapshot → no transition either way),
  // so the poll failure is the more truthful condition to surface.
  // Remediation button gated on error text matching index.lock (the common
  // "colocated git left a lockfile after crashed process" case); otherwise
  // offer "Retry snapshot" — success clears it via server recovery,
  // failure surfaces the real error through runMutation's toast. Both
  // branches MUST set `action`: MessageBar renders ✕ dismiss when absent,
  // but dismissMessage→setMessage(null) is a no-op while displayMessage
  // falls through to pollFailMessage, leaving a dead button.
  const handleUnlockRepo = () =>
    runMutation(
      () => api.unlockRepo(),
      // The lock may have gone since the poll that reported it; say so rather
      // than claim a deletion.
      r => r.removed ? 'Deleted the git lockfile' : 'No git lockfile found — it may already be gone',
      { after: () => { pollFailError = null } },
    )
  const handleRetrySnapshot = () =>
    runMutation(
      () => api.snapshot(),
      'Snapshot succeeded — auto-refresh restored',
      { after: () => { pollFailError = null } },
    )
  const pollFailMessage: Message | null = $derived(pollFailError ? (
    pollFailError.includes('index.lock') ? {
      kind: 'warning' as const,
      text: 'Auto-refresh failing — stale git index.lock detected',
      details: pollFailError,
      action: { label: 'Delete git lockfile', onClick: handleUnlockRepo },
    } : {
      kind: 'warning' as const,
      text: 'Auto-refresh failing — repo may be locked',
      details: pollFailError,
      action: { label: 'Retry snapshot', onClick: handleRetrySnapshot },
    }
  ) : null)

  let displayMessage = $derived(
    message
      ?? pollFailMessage
      ?? configErrorMessage
      // Below a stale working copy (which needs acting on), above the stale
      // immutable notice (which can sit there for good and would hide it).
      ?? (workspaceStale ? staleWCMessage : configReadOnlyMessage ?? configChoicesRefusedMessage ?? staleImmutableMessage),
  )

  const handleOpUndo = (id: string) =>
    runMutation(() => api.opUndo(id), `Undid operation ${id.slice(0, 8)}`)

  const handleOpRestore = (id: string) =>
    runMutation(() => api.opRestore(id), `Restored to operation ${id.slice(0, 8)}`)

  /** Bound to the version the evolog listed as current (its first entry):
   *  restoring over a newer one the user hasn't seen — a snapshot, a rewrite
   *  outside — is refused, and so is a target named by a commit_id that was
   *  rewritten since (a divergent row), which `jj restore --to` would bring
   *  back as one more copy of the change. The evolog reloads after every log
   *  load, so the refusal's reload shows the list as it is now. On the working
   *  copy the refusal is a snapshot of edits the list didn't show yet, and it
   *  repeats while something keeps writing there (a dev server, an agent), so
   *  its message says that instead of "review it again".
   *  The list shows each version's own changes, and those are what come back:
   *  for a version from before a rebase, on the parents the change has now,
   *  keeping what they brought (own_changes). Where that needs a merge (a file
   *  both changed) it is refused (parents_changed), with jj's way to merge. */
  function handleRestoreVersion(fromCommitId: string) {
    const { id: to, entries } = evolog.value
    if (!to || entries.length === 0) return
    const changedText = evologRevision?.commit.is_working_copy
      ? 'Not restored — the working copy changed since its history was listed. The list now shows it as it is: restore again. If it keeps changing, stop whatever is writing to it first.'
      : undefined
    runMutation(async () => {
      try {
        return await api.restoreFrom(fromCommitId, to, { [to]: entries[0].commit_id }, true)
      } catch (e) {
        if (apiErrorCode(e) !== 'parents_changed') throw e
        throw new Error(`Not restored — ${e instanceof Error ? e.message : String(e)}`)
      }
    }, `Restored version ${fromCommitId.slice(0, 8)}`, { changedText })
  }

  function handleOpenFile(path: string, line?: number) {
    api.openFile(path, line).catch(showError)
  }

  function handleAbandonChecked() {
    const revs = effectiveRevisions
    if (revs.length === 0) return
    const msg = revs.length > 1 ? `Abandoned ${revs.length} revisions` : `Abandoned ${revs[0].slice(0, 8)}`
    runMutation(() => api.abandon(revs, false, operandsExpect(revs)), msg, { after: doneWithChecks })
  }

  function handleNewFromChecked() {
    const revs = effectiveRevisions
    if (revs.length === 0) return
    const msg = revs.length > 1 ? `Created new revision from ${revs.length} revisions` : `Created new revision from ${revs[0].slice(0, 8)}`
    runMutation(() => api.newRevision(revs, operandsExpect(revs)), msg, { after: doneWithChecks })
  }

  /** A save refused because the description changed outside since the editor
   *  opened (409 content_changed): keep the draft and say so; the next save
   *  overwrites. True when handled. */
  function descriptionChangedOutside(e: unknown, targetId: string, notDone: string): boolean {
    if (apiErrorCode(e) !== 'content_changed' || descEdit?.targetId !== targetId) return false
    descEdit.baseCommitId = undefined
    const msg = e instanceof Error ? e.message : String(e)
    // Gone (a tab switch): the editor went with the App, so the message has its text.
    setMessage(destroyed ? { kind: 'warning', text: `${notDone} — ${msg}.`, details: descEdit.draft }
      : { kind: 'warning', text: `${notDone} — ${msg}. Your text is still here; save again to overwrite it (the other version stays in jj evolog).` })
    return true
  }

  /** `draft` was saved from `edit`. It closes, unless text was typed during the
   *  save, or Commit chosen during a describe: then it stays open on the rewritten
   *  commit. A committed change can only be described. An editor opened since is
   *  another one: it may hold the old text, so its save must stay bound to that. */
  async function descEditSaved(by: DescEdit['kind'], edit: DescEdit, draft: string) {
    if (descEdit === edit) {
      if (by === 'commit') edit.kind = 'describe'
      if (edit.kind === 'describe' && edit.draft === draft) descEdit = null
      else edit.prefill = draft
    }
    await logSync.refresh()
    // Still open: the rewritten commit's description is the one just saved. Not in
    // view: the old commit stays, and the next save is refused once, not unchecked.
    if (descEdit === edit) {
      edit.baseCommitId = revisions.find(r => effectiveId(r.commit) === edit.targetId)?.commit.commit_id ?? edit.baseCommitId
    }
  }

  const MAYBE_SAVED = 'It may have been saved already'
  async function handleDescribe() {
    if (!descEdit) return
    const edit = descEdit
    const { targetId, draft, baseCommitId } = edit
    const cid = selectedRevision?.commit.commit_id
    // This text was sent before, and no answer came: a refusal is only this press's.
    const maybeSaved = draft === edit.unansweredSave || draft === edit.unanswered
    return withMutation(async () => {
      try {
        const result = await api.describe(targetId, draft, baseCommitId, operandsExpect([targetId]))
        setMessage(mutationMessage(`Updated description for ${targetId.slice(0, 8)}`, result))
        // Only poke the loader if selection unchanged — otherwise we'd write
        // the old revision's draft into the new selection's description loader.
        // Mutation already succeeded; the log refresh below reloads either way.
        if (cid) nav.setDescription(cid, draft)
        await descEditSaved('describe', edit, draft)
      } catch (e) {
        if (apiErrorCode(e) === ANSWER_CUT) edit.unansweredSave = draft
        if (descriptionChangedOutside(e, targetId, maybeSaved ? MAYBE_SAVED : 'Not saved')) return
        showChangedUnderneathError(e, maybeSaved ? { text: `${MAYBE_SAVED} — the revision changed underneath. Review it again.` } : {})
      }
    })
  }

  // Shared by handleCommit + startDescriptionEdit. Always fetches —
  // api.description is commit_id-cached so the hot path is instant.
  // Don't read fullDescription here: context-menu Describe calls this
  // synchronously after selectByChangeId, before the loader's deferred rAF
  // fires, so fullDescription still holds the PREVIOUS revision's text.
  // Rejects when the text can't be read; never falls back to row.description,
  // which is only its first line: saving that would drop the rest.
  async function fetchPrefillDescription(row: LogEntry): Promise<string> {
    const unread = `Couldn't read the description of ${row.commit.change_id.slice(0, 8)}, so the editor didn't open. Try again.`
    if (message?.text.startsWith(unread)) setMessage(null) // this is the retry
    try {
      return (await api.description(row.commit.commit_id)).description
    } catch (e) {
      throw new Error(`${unread} (${e instanceof Error ? e.message : String(e)})`)
    }
  }

  // Opens the editor for the SELECTED revision. Describe and Commit edit the same
  // message, so text typed for that revision stays when either is opened over it,
  // with the commit it was read from: only the kind changes.
  async function openDescEditor(kind: DescEdit['kind']) {
    if (divergenceOpen) divergence.cancel() // which stands where the editor goes
    const row = shownRevision()
    if (row) await unsaved.opening(effectiveId(row.commit), wanted => openDescEditorOn(row, kind, wanted),
      { key: EDITOR_KEY.description, label: 'the description' })
  }
  /** Resolves with whether it opened. */
  async function openDescEditorOn(row: LogEntry, kind: DescEdit['kind'], wanted: () => boolean): Promise<boolean> {
    const targetId = effectiveId(row.commit)
    const keepDraft = () => {
      if (descEdit?.targetId !== targetId || !descEditDirty()) return false
      descEdit.kind = kind
      descEdit.focus = true // navigation cleared it, and the header may have yet to mount
      return true
    }
    if (keepDraft()) return true
    const prefill = await fetchPrefillDescription(row)
    // Called off during the fetch (Escape, another revision or view) → bail. A tab switch too: the editor it would focus is the new App's.
    const now = shownRevision()
    if (destroyed || !wanted() || !now || effectiveId(now.commit) !== targetId) return false
    if (descEdit && descEdit.targetId !== targetId && descEditDirty()) {
      setMessage({ kind: 'warning', text: `Discarded unsaved description draft for ${descEdit.targetId.slice(0, 8)}`, details: descEdit.draft })
    }
    if (keepDraft()) return true // typed into the open editor during the fetch
    descEdit = { kind, targetId, prefill, draft: prefill, focus: true, baseCommitId: row.commit.commit_id }
    return true
  }

  // `jj commit` always acts on @, so the editor always opens on @ — wherever the
  // cursor was (`c` is a global key).
  async function handleCommit() {
    if (!workingCopyEntry) {
      setMessage({ kind: 'warning', text: 'Working copy is not in the current revset' })
      return
    }
    if (checkedRevisions.size > 0) {
      setMessage({ kind: 'warning', text: 'Clear checked revisions before committing' })
      return
    }
    if (activeView !== 'log' && !goLog()) return // unsaved work kept the other view
    const wcId = effectiveId(workingCopyEntry.commit)
    if (selectedId !== wcId && !selectByChangeId(wcId)) return
    await openDescEditor('commit').catch(showReadError)
  }

  /** Settles a commit whose answer was lost, from the reloaded log: it went
   *  through if its change has the text now and @ is a new one on top of it,
   *  which is all `jj commit` does. Then the editor is done with it, as after an answer.
   *  False when that isn't so, or can't be told (the change isn't in view). */
  async function settleCommit(edit: DescEdit): Promise<boolean> {
    const { targetId, unanswered: sent } = edit
    const row = revisions.find(r => effectiveId(r.commit) === targetId)?.commit
    if (sent === undefined || !row || !workingCopyEntry?.commit.parent_ids?.includes(row.commit_id)) return false
    const now = await api.description(row.commit_id).catch(() => undefined)
    const text = (s?: string) => s?.replace(/\n+$/, '') // jj ends it with a newline
    if (destroyed || text(now?.description) !== text(sent)) return false
    edit.unanswered = undefined
    setMessage({ kind: 'warning', text: 'Committed working copy, but the answer was lost, so a warning may be missing (check the log)' })
    await descEditSaved('commit', edit, sent)
    return true
  }

  async function executeCommit() {
    if (!descEdit) return
    const edit = descEdit
    const { targetId, draft, baseCommitId } = edit
    // @ moved while the editor was open (CLI `jj edit`, agent): committing now
    // would commit a different change with this message. The log may not show
    // it yet, so the server checks again (409 wc_moved).
    // Gone (a tab switch): the editor went with the App, so the message has its text.
    // An earlier press whose answer was lost may have committed, and `@` moved on since.
    const notDone = edit.unanswered === undefined ? 'Not committed' : 'It may have been committed already'
    const moved = () => {
      const text = `${notDone} — the working copy is no longer at ${targetId.slice(0, 8)}.`
      setMessage(destroyed ? { kind: 'warning', text, details: edit.draft }
        : { kind: 'warning', text: `${text} Your text is still here: choose Describe to save it there.` })
    }
    if (!workingCopyEntry || effectiveId(workingCopyEntry.commit) !== targetId) {
      if (!await settleCommit(edit)) moved()
      return
    }
    const at = shownWorkingCopy()
    return withMutation(async () => {
      try {
        const result = await api.commit(draft, baseCommitId, at)
        setMessage(mutationMessage('Committed working copy', result))
        await descEditSaved('commit', edit, draft)
      } catch (e) {
        if (apiErrorCode(e) === ANSWER_CUT) {
          edit.unanswered = draft
          await logSync.refresh()
          if (!await settleCommit(edit)) setMessage({ kind: 'warning', text: errorMessage(e).text })
        } else if (apiErrorCode(e) === 'wc_moved') {
          if (edit.unanswered !== undefined) await logSync.refresh()
          if (!await settleCommit(edit)) moved()
        } else if (!descriptionChangedOutside(e, targetId, notDone)) showError(e)
      }
    })
  }

  // Which change @ is in the list, for a command that acts on whatever @ is by
  // the time it runs: commit, and a push that names nothing (jj takes the
  // bookmarks up to @). The list can be behind: until it reloads, and for as
  // long as the palette or the Git dialog is open (opSyncGate). A copy of a
  // divergent change is named by its commit. Undefined when @ isn't in the list:
  // nothing on screen to hold the push to.
  const shownWorkingCopy = () => {
    const wc = workingCopyEntry?.commit
    return wc && (wc.divergent ? { expectCommitId: wc.commit_id } : { expectChangeId: wc.change_id })
  }

  // `wc`: that change as it was when a dialog or the palette opened.
  const handleGitOp = (type: 'push' | 'fetch', flags: string[], wc = shownWorkingCopy()) => {
    // Flags that name at most the remote leave what to push to where @ is: the
    // push is then refused once @ is another change than the list shows. That
    // reloads the list, so the next press goes.
    const upToWC = type === 'push' && flags.every((f, i) => f === '--remote' || flags[i - 1] === '--remote')
    const at = upToWC ? wc : undefined
    // Stream progress to status bar. mutationProgress wins over "Working..."
    // in statusText. .finally()
    // clears it on both resolve and reject — runMutation's `after` only runs
    // on success, which would leak a stale line into the next (non-streaming)
    // mutation's status.
    return runMutation(
      // Seeded inside the wrapped fn so a gate-rejected call leaves no stale line.
      () => { mutationProgress = `git ${type}…`
              return (type === 'push' ? api.gitPush(flags, showProgress, at) : api.gitFetch(flags, showProgress))
              .finally(() => { mutationProgress = '' }) },
      `Git ${type} complete`,
      // We caused the change — refresh both immediately, bypassing the throttle.
      { after: () => { void prsSync.refresh(); void staleImmSync.refresh() },
        // Gone (a tab switch): pushing again would push the new tab's bookmarks.
        changedText: () => `Not pushed — the working copy is no longer at ${(at?.expectChangeId ?? at?.expectCommitId ?? '').slice(0, 8)}, and this pushes the bookmarks up to it.${destroyed ? '' : ' Push again to push from where it is now.'}` },
    )
  }

  function handleCleanupStaleImmutable() {
    // issue #21: only abandon leaf stale copies. The button is hidden when
    // staleImmSafe is empty, but guard anyway — the derived can shift between
    // render and click if a background refresh lands.
    const staleIds = staleImmSafe.map(g => g.stale.commit_id)
    if (staleIds.length === 0) return
    const remaining = staleImmUnsafe
    runMutation(
      () => api.abandon(staleIds, true),
      `Cleaned up ${staleIds.length} stale immutable commit${staleIds.length !== 1 ? 's' : ''}`
        + (remaining.length > 0 ? ` (${remaining.length} skipped — has descendants)` : ''),
      // Optimistic set + markFresh: the abandon removed the safe groups; without
      // the stamp, the mutation's own op-id advance would re-run the expensive
      // scan just to learn that. Unsafe groups remain so the bar stays up.
      { after: () => { staleImm.set(remaining); staleImmSync.markFresh() } },
    )
  }

  function handleBookmarkSet(name: string) {
    if (!dialogRow) return
    const target = effectiveId(dialogRow.commit)
    runMutation(
      () => api.bookmarkSet(target, name, operandsExpect([target])),
      `Set bookmark ${name}`,
      { before: () => { bookmarkInputOpen = false } },
    )
  }

  function handleBookmarkOp(op: BookmarkOp) {
    bookmarkModalOpen = false
    // Per-bookmark push (ahead-state sync-label click) and delete-staged
    // completion (tracked remote-only) both go through handleGitOp — push is a
    // slow network op and the streaming path handles mutationProgress + PR
    // reload. Same jj command underneath; the action enum split is for the
    // toast/menu wording, not behaviour.
    if (op.action === 'push' || op.action === 'push-delete') {
      return handleGitOp('push', bookmarkPushFlags(op.bookmark, op.remote!))
    }
    // Only the dialog moves a bookmark to a revision.
    if ((op.action === 'move' || op.action === 'advance') && !dialogRow) return
    const changeId = dialogRow ? effectiveId(dialogRow.commit) : ''
    const actions: Record<Exclude<BookmarkOp['action'], 'push' | 'push-delete'>, () => Promise<MutationResult>> = {
      move: () => api.bookmarkMove(op.bookmark, changeId, operandsExpect([changeId])),
      advance: () => api.bookmarkAdvance(op.bookmark, changeId, operandsExpect([changeId])),
      delete: () => api.bookmarkDelete(op.bookmark),
      forget: () => api.bookmarkForget(op.bookmark, op.includeRemotes),
      track: () => api.bookmarkTrack(op.bookmark, op.remote!),
      untrack: () => api.bookmarkUntrack(op.bookmark, op.remote!),
      'set-to-remote': () => api.bookmarkSetToRemote(op.bookmark, op.remote!),
    }
    // Default toast = `<action> <bookmark>` (move/delete/forget/track/etc are
    // already verb-led). 'set-to-remote' is a slug not a verb, and the remote
    // is the load-bearing detail (multi-remote case picks one) — render it
    // explicitly to match the menu label "Set to <remote>".
    const label = op.action === 'set-to-remote'
      ? `Set ${op.bookmark} to ${op.remote}`
      : `${op.action} ${op.bookmark}`
    runMutation(actions[op.action], label)
  }

  // Wraps divergence-actions.ts executors in App's withMutation→close→log
  // cycle. The catch-but-don't-close-panel is why this can't be runMutation
  // (which has no error path — it closes nothing, but divergence.cancel()
  // on success / NOT on error is the point: user sees state and retries).
  async function runDivergenceResolution(run: () => Promise<DivergenceActionResult>) {
    return withMutation(async () => {
      try {
        const { text, results } = await run()
        divergence.cancel()
        const answers = results.filter(r => r !== undefined)
        if (answers.length === 0) operationAnswer(undefined)
        const warnings = answers.map(r => r.warnings).filter(Boolean).join('\n')
        const outputs = answers.map(r => r.output).filter(Boolean).join('\n')
        const result = { output: outputs, warnings: warnings || undefined }
        setMessage(answers.length === results.length ? mutationMessage(text, result)
          : { ...mutationMessage(`${text} (every step ran, but an answer was cut short, so a warning may be missing: check the log)`, result), kind: 'warning' })
        await logSync.refresh()
      } catch (e) {
        if (e instanceof KeepStopped) {
          // Some steps went through: the panel's plan no longer matches the
          // repo, so it closes, saying what was done and what wasn't.
          divergence.cancel()
          const why = changedOutside(e.failure)
            ? 'A commit it acts on changed outside lightjj while it ran.'
            : e.unknown ? 'No answer came to that step: check the log.'
            : errorMessage(e.failure).text
          // A step whose answer was cut short has none (operationAnswer).
          const details = e.results.flatMap(r => [r?.warnings, r?.output]).filter(Boolean).join('\n') || undefined
          setMessage({ kind: 'warning', text: keepStoppedText(e, why), details })
        } else if (changedOutside(e)) {
          // Refused before anything ran (divergence-actions.ts): the panel's
          // commits were rewritten since it loaded, so a retry would be refused
          // again. Close it; opening it again loads the divergence as it is now.
          divergence.cancel()
          setMessage({ kind: 'warning', text: 'Cancelled — this divergence changed since the panel opened. Open it again to see it as it is now.' })
        } else if (apiErrorCode(e) === ANSWER_CUT) {
          // It may have run: what the panel shows, and a retry, may be out of date.
          divergence.cancel()
          setMessage({ kind: 'warning', text: errorMessage(e).text })
        } else {
          // Don't close panel on error — let user see state and retry
          showError(e)
        }
        await logSync.refresh()
      }
    })
  }

  // Returning to log view after graph clicks in branches view (which use
  // selectRevisionCursorOnly) leaves the diff loader pointing at whatever
  // was loaded BEFORE branches view. This resyncs. Returns true if the
  // LOADED diff matches the CURSOR — enter*Mode callers gate on this to
  // avoid initializing fileSel from a stale changedFiles snapshot.
  //
  // checkedRevisions guard is load-bearing: multi-check diff (what
  // enterSquashMode needs for fileSel.init) must not be clobbered by a
  // single-revision reload — the loaded multi diff IS the state enter*Mode wants.
  function switchToLogView(): boolean {
    if (activeView !== 'log' && !leaveView()) return false
    activeView = 'log'
    const loaded = nav.loadedTarget
    if (checkedRevisions.size > 0) return loaded?.kind === 'multi' && nav.ready
    const sel = revisions[selectedIndex]
    if (!sel) return false
    // nav.ready, not "not loading": a mode that snapshots the file list before it
    // has landed sees zero files, which squash reads as "move everything".
    const onSel = loaded?.kind === 'single' && loaded.commitId === sel.commit.commit_id
    if (onSel && nav.ready) return true
    if (!onSel || !nav.diffLoading) nav.loadDiffAndFiles(sel.commit)
    return false
  }

  /** Switch to the log view; false when the user kept unsaved work elsewhere. */
  const goLog = () => { switchToLogView(); return activeView === 'log' }

  const STILL_LOADING = 'Still loading this revision — try again'
  /** Entry gate for modes that snapshot the displayed file list. */
  function filesReady(): boolean {
    if (switchToLogView()) {
      if (message?.text === STILL_LOADING) setMessage(null)
      return true
    }
    setMessage({ kind: 'warning', text: STILL_LOADING })
    return false
  }

  // (The description editor's header slot unmounts in branches view; its state
  // needs no clearing — descEdit is bound to its target, not to the cursor.)
  function switchToBranchesView() {
    if (activeView !== 'branches' && !leaveView()) return
    // Explicit refresh on entry (not re-entry): bypasses the op-sync gate so the
    // panel never shows a false "No bookmarks" while the log/a mutation is in
    // flight. The sync still owns op-id staleness while the view stays open.
    if (activeView !== 'branches') void bookmarksSync.refresh()
    activeView = 'branches'
  }

  async function switchToMergeView() {
    if (!leaveView()) return
    activeView = 'merge'
    const ok = await merge.enter()
    // bug_013: only bounce if user is STILL in merge (didn't nav away mid-await)
    if (!ok && activeView === 'merge') activeView = 'log'
  }

  // Sources the rebase names by commit_id, with the commits the user saw. The
  // log is held for the whole mode, so an outside rewrite meanwhile isn't
  // shown, and the rebase would bring the hidden commit back
  // (commitIdOperandsExpect). Sources named by change_id need no entry.
  let rebaseExpect: Expect = {}

  function enterRebaseMode() {
    const revs = effectiveRevisions
    if (revs.length === 0) return
    cancelInlineModes()
    if (!goLog()) return // unsaved work kept the other view, where the graph is hidden
    rebaseExpect = operandsExpect(revs)
    rebase.enter(revs)
  }

  /** Whether a destination typed into the `/` picker names one of the mode's
   *  sources. The text is a revset — a change_id or commit_id prefix, a full
   *  id, a picked bookmark's exactly(bookmarks(…), 1), `@` — so matching it as text against the sources'
   *  effectiveIds caught only the exact spelling: any other let a squash into
   *  its own source run (jj answers "Nothing changed.") and report success.
   *  Resolve it to the revision it names and compare identities. Text that
   *  names no single revision (or fails to parse) is no source: the mutation
   *  goes ahead and jj reports the error itself.
   *
   *  The lookup holds the mutation lock, so an Enter on the cursor row while
   *  it is out can't run in place of the typed destination ("Operation in
   *  progress", as for any second submit), and goes through the caller's
   *  tab-bound client. null = the caller must stop: another operation held the
   *  lock (withMutation warned), the tab was switched away or closed (the mode
   *  died with this instance), or the mode was left or re-entered meanwhile. */
  async function typedDestIsSource(
    tabApi: typeof api, typedDest: string, mode: { readonly sources: readonly string[] },
  ): Promise<boolean | null> {
    const sources = mode.sources
    if (sources.includes(typedDest)) return true
    const named = await withMutation(async () => {
      try {
        // Resolved as the action will resolve it (the backend pins an
        // id-shaped destination), so a tag named like an id can't make the
        // check and the action look at different commits.
        const rows = await tabApi.log(pinRevision(typedDest), 2)
        return rows.length === 1 && sources.includes(effectiveId(rows[0].commit))
      } catch {
        return false
      }
    })
    if (named === undefined || destroyed || mode.sources !== sources) return null
    return named
  }

  /** The row a rebase or squash goes to when no destination was typed. None once
   *  the list has loaded without it: the user picks another. */
  function pickedDestination(): LogEntry['commit'] | null {
    if (!selectedRevision) setMessage({ kind: 'warning', text: "The destination isn't in the list any more — pick another, or press / to type one" })
    return selectedRevision?.commit ?? null
  }

  // typedDest: from DestinationInput (`/` in rebase mode) — bookmark name,
  // change_id, or revset. Overrides the j/k cursor; lets you target commits
  // not in the current revset (the freshly-synced-upstream-main case). A
  // typed destination is checked against the sources by what it resolves to
  // (typedDestIsSource): jj refuses -r/-s onto a source, but takes -b and
  // --insert-after/--insert-before onto one as a no-op and exits 0.
  async function executeRebase(typedDest?: string, destLabel?: string) {
    if (rebase.sources.length === 0) return
    if (refuseWhileMutating()) return
    const destCommit = typedDest ? null : pickedDestination()
    if (!typedDest && !destCommit) return
    const destination = typedDest ?? effectiveId(destCommit!)
    // A destination picked on a row is bound to it as the sources are; a typed
    // one is resolved by jj as typed.
    const expect = typedDest ? rebaseExpect : { ...rebaseExpect, ...commitIdOperandsExpect([destCommit!]) }
    const tabApi = bindTab(api) // a typed destination makes this two requests
    const ontoSource = typedDest
      ? await typedDestIsSource(tabApi, typedDest, rebase)
      : rebase.sources.includes(destination)
    if (ontoSource === null) return
    if (ontoSource) {
      setMessage({ kind: 'warning', text: 'Cannot rebase onto source revision' })
      return
    }
    // Capture mode state before cancelling
    const { sources, sourceMode, targetMode, skipEmptied, ignoreImmutable, simplifyParents } = rebase
    const modeLabel = targetModeLabel[targetMode]
    rebase.cancel()
    return withMutation(async () => {
      try {
        const result = await tabApi.rebase(sources, destination, sourceMode, targetMode, {
          skipEmptied: skipEmptied || undefined,
          ignoreImmutable: ignoreImmutable || undefined,
          simplifyParents: simplifyParents || undefined,
          expect,
        })
        const msg = sources.length > 1
          ? `Rebased ${sources.length} revisions ${modeLabel} ${destLabel ?? destination.slice(0, 8)}`
          : `Rebased ${sources[0].slice(0, 8)} ${modeLabel} ${destLabel ?? destination.slice(0, 8)}`
        setMessage(mutationMessage(msg, result))
        doneWithChecks()
        await logSync.refresh()
      } catch (e) {
        showChangedUnderneathError(e)
      }
    })
  }

  // Megamerge (M): edit the target commit's parent set in place. Seeded with
  // the target's current parents — parent_ids are short commit_ids, matched
  // against rows' commit.commit_id (same short form; see LogGraph template).
  // Immutable targets are rejected (jj can't rewrite them).
  function enterMegamergeMode(changeId?: string) {
    const target = changeId
      ? revisions.find(r => effectiveId(r.commit) === changeId) ?? null
      : selectedRevision
    if (!target || checkedRevisions.size > 0) return
    if (target.commit.immutable) {
      setMessage({ kind: 'warning', text: 'Cannot edit parents of an immutable revision' })
      return
    }
    cancelInlineModes()
    if (!switchToLogView()) return
    // Seed with the target's FULL current parent set. parent_ids are already
    // commit_ids, so no lookup is needed. A parent outside the current revset
    // has no visible row to badge or toggle, but we still keep its commit_id in
    // the set so Enter reproduces it and doesn't silently drop it.
    const parentIds = target.commit.parent_ids ?? []
    megamerge.enter(effectiveId(target.commit), target.commit.commit_id, [...parentIds])
  }

  // Enter: run ONE `jj rebase -r <target> -d p1 -d p2 …`. Requires ≥1 parent;
  // an unchanged parent set is a no-op that just exits. commit_ids are fine as
  // rebase destinations.
  // parent_ids are commit_ids captured earlier; a rewrite since then leaves them
  // hidden, and rebasing onto a hidden commit resurrects it (divergence). Rows in
  // view go by effectiveId (a divergent one by commit_id, so it is checked too);
  // off-screen parents are checked by the server.
  function parentOperands(commitIds: string[]): { ids: string[]; expect: Expect } {
    const expect: Expect = {}
    const ids = commitIds.map(cid => {
      const row = revisions.find(r => r.commit.commit_id === cid)
      if (row) {
        Object.assign(expect, commitIdOperandsExpect([row.commit]))
        return effectiveId(row.commit)
      }
      expect[cid] = cid
      return cid
    })
    return { ids, expect }
  }

  async function executeMegamerge() {
    const target = megamerge.target
    if (!target) return
    const parents = [...megamerge.parentIds]
    if (parents.length === 0) {
      setMessage({ kind: 'warning', text: 'A commit needs at least one parent' })
      return
    }
    // No-op: parent set unchanged → exit without a mutation. Order-insensitive
    // (a merge's parents are a set, and `jj rebase -d a -d b` == `-d b -d a`).
    const initial = megamerge.initialParentIds
    const unchanged = parents.length === initial.length
      && new Set(parents).size === new Set([...parents, ...initial]).size
    if (unchanged) { leaveInlineMode(); return }
    if (!mayLeaveFrozenMode()) return
    const { ids, expect } = parentOperands(parents)
    Object.assign(expect, operandsExpect([target]))
    megamerge.cancel()
    return withMutation(async () => {
      try {
        const result = await api.rebase([target], ids, '-r', '-d', { expect })
        const noun = parents.length === 1 ? 'parent' : 'parents'
        setMessage(mutationMessage(`Set ${parents.length} ${noun} on ${target.slice(0, 8)}`, result))
        doneWithChecks()
        await logSync.refresh()
      } catch (e) {
        showChangedUnderneathError(e)
      }
    })
  }

  // One-shot parent edits from the context menu: add/remove revision X to/from
  // @'s parent set, then rebase @ onto the resulting set. Shares the plural
  // rebase API with megamerge mode. `op` picks the set transform. `wcId` is what @
  // was when the menu opened: it may be another revision by now.
  async function editWorkingCopyParent(wcId: string, xCommitId: string, op: 'add' | 'remove') {
    const wc = workingCopyEntry
    if (!wc || effectiveId(wc.commit) !== wcId) {
      setMessage({ kind: 'warning', text: `Parents not changed — the working copy is no longer at ${wcId.slice(0, 8)}` })
      return
    }
    if (wc.commit.immutable) return
    const current = wc.commit.parent_ids ?? []
    const next = op === 'add'
      ? [...current, xCommitId]
      : current.filter(p => p !== xCommitId)
    if (op === 'add' && current.includes(xCommitId)) return  // already a parent
    if (next.length === 0) {
      setMessage({ kind: 'warning', text: 'A commit needs at least one parent' })
      return
    }
    return withMutation(async () => {
      try {
        const { ids, expect } = parentOperands(next)
        Object.assign(expect, commitIdOperandsExpect([wc.commit]))
        const result = await api.rebase([effectiveId(wc.commit)], ids, '-r', '-d', { expect })
        const verb = op === 'add' ? 'Added' : 'Removed'
        setMessage(mutationMessage(`${verb} parent ${xCommitId.slice(0, 8)} ${op === 'add' ? 'to' : 'from'} @`, result))
        doneWithChecks()
        await logSync.refresh()
      } catch (e) {
        showChangedUnderneathError(e)
      }
    })
  }

  // Shift+J/K: jj-arrange-style single-step swap with topological neighbor.
  // Gate logic lives in slide.ts (pure, tested). The cursor stays on the moved
  // change by its identity (selectedId). Nothing selects it afterwards: the user
  // may be on another row by then, with the palette or a mode open on it.
  async function handleSlide(dir: SlideDir) {
    const s = computeSlide(revisions, selectedIndex, dir)
    if (!s.ok) return setMessage({ kind: 'warning', text: s.reason })
    const moved = revisions[selectedIndex].commit
    const changeId = effectiveId(moved)
    const dest = revisions.find(r => effectiveId(r.commit) === s.dest)?.commit
    const expect = commitIdOperandsExpect(dest ? [moved, dest] : [moved])
    return withMutation(async () => {
      try {
        const r = await api.rebase([changeId], s.dest, '-r', s.targetMode, { expect })
        setMessage(mutationMessage(`Slid ${changeId.slice(0, 8)} ${dir}`, r))
        await logSync.refresh()
      } catch (e) {
        showChangedUnderneathError(e)
      }
    })
  }

  // The commits squash mode was opened on, as for splitExpect: the file list is a
  // snapshot of them, and refresh is gated for the whole mode, so without it a
  // file that landed meanwhile would be moved though the list never showed it.
  // Every source is sent: the server takes as many as the log can show.
  let squashExpect: Expect = {}
  let squashEntryGen = 0
  /** The files squash mode offers: the sources' own, a snapshot like squashExpect. */
  let squashFiles = $state.raw<FileChange[]>([])

  async function enterSquashMode() {
    const revs = effectiveRevisions
    if (revs.length === 0) return
    checksDone = false // from the palette, which kept them: still wanted
    // The diff of several checked revisions takes in others (multiRevset), but
    // squash moves only the checked ones, so jj is asked for two things.
    // What lies between them, in the log or hidden by the revset: refused, as
    // the checked ones above it are changes to it. What a checked merge brings
    // in from an unchecked parent isn't between them: that branch stays as it is.
    // And the checked revisions' own files, for the list the mode offers: the
    // diff's has the others' too, which were listed "to move" and stayed.
    // A key or check landing meanwhile wins.
    const ids = checkedCommitIds
    let ownFiles: FileChange[] | undefined
    if (ids.length > 1) {
      if (refuseWhileMutating()) return
      const gen = ++squashEntryGen
      const view = activeView
      const divergence = divergenceOpen // open now: entering the mode closes it
      const movedOn = () => gen !== squashEntryGen || destroyed || inlineMode || mutating || otherModalOpen
        || divergenceOpen !== divergence || activeView !== view || checkedCommitIds.join() !== ids.join()
      const x = ids.map(idRevset).join('|')
      const tabApi = bindTab(api)
      let between: LogEntry[]
      try {
        [between, ownFiles] = await Promise.all([tabApi.log(`connected(${x}) ~ (${x})`), tabApi.files(x)])
      } catch (e) {
        if (!movedOn()) showError(e)
        return
      }
      if (movedOn()) return
      const n = between.length
      if (n > 0) {
        const shown = new Set(revisions.map(r => r.commit.commit_id))
        setMessage({ kind: 'warning', text: between.every(r => shown.has(r.commit.commit_id))
          ? `The diff also shows ${n} unchecked revision${n === 1 ? '' : 's'} between the checked ones, which squash wouldn't move: check ${n === 1 ? 'it' : 'them'} too, or squash in parts`
          : "The diff also shows revisions between the checked ones that the revset hides, which squash wouldn't move: show and check them too, or squash in parts" })
        return
      }
    }
    cancelInlineModes()
    if (!filesReady()) return
    squashFiles = ownFiles ?? changedFiles
    fileSel.init(squashFiles)
    squashExpect = {}
    for (const id of revs) {
      const row = revisions.find(r => effectiveId(r.commit) === id)
      if (row) squashExpect[id] = row.commit.commit_id
    }
    // In the list's order, not the checkbox clicks': a combined description joins
    // the sources' in it.
    const at = (id: string) => revisions.findIndex(r => effectiveId(r.commit) === id)
    squash.enter([...revs].sort((a, b) => at(a) - at(b)))
    // The cursor starts on the parent of the lowest source, jj squash's own
    // destination. Not the row under it: that is the parent only in a straight
    // line, and under a branch it is a sibling, another branch's commit or the
    // other copy of a divergent change. A parent outside the log leaves the
    // cursor where it is, for the user to pick, and so does a merge: it has no
    // such destination (jj refuses to squash one without --into).
    const lowest = revisions.findLastIndex(r => revs.includes(effectiveId(r.commit)))
    const parents = revisions[lowest]?.commit.parent_ids ?? []
    const parentIdx = parents.length === 1 ? revisions.findIndex(r => r.commit.commit_id === parents[0]) : -1
    if (parentIdx >= 0) selectRevisionCursorOnly(parentIdx)
  }

  async function executeSquash(typedDest?: string, destLabel?: string) {
    if (squash.sources.length === 0) return
    if (refuseWhileMutating()) return
    const destCommit = typedDest ? null : pickedDestination()
    if (!typedDest && !destCommit) return
    const destination = typedDest ?? effectiveId(destCommit!)
    const sent = squashExpect // names this mode once the answer is in
    // A destination picked on a row is bound to it when it goes by commit_id
    // (squashing into a hidden commit brings it back); a typed one goes as typed.
    const expect = typedDest ? squashExpect : { ...squashExpect, ...commitIdOperandsExpect([destCommit!]) }
    const tabApi = bindTab(api) // a typed destination makes this two requests
    const intoSource = typedDest
      ? await typedDestIsSource(tabApi, typedDest, squash)
      : squash.sources.includes(destination)
    if (intoSource === null) return
    // C2: exit mode before guard so user isn't stuck. leaveInlineMode, not
    // cancelInlineModes: a typed destination leaves the cursor wherever j/k put
    // it, so the diff has to come back to the cursor, asking first as Escape does.
    if (intoSource) {
      leaveInlineMode()
      setMessage({ kind: 'warning', text: 'Cannot squash into source revision' })
      return
    }
    // C1: block execution when no files selected (empty array would squash ALL files).
    // Exception: empty commits have 0 total files — squash is still valid (moves metadata).
    if (fileSel.set.size === 0 && fileSel.total > 0) {
      setMessage({ kind: 'warning', text: 'Select at least one file to squash' })
      return
    }
    if (!mayLeaveFrozenMode()) return
    return withMutation(async () => {
      try {
        // W3: compare against snapshotted total, not live changedFiles
        const files = fileSel.set.size < fileSel.total
          ? withRenameSources([...fileSel.set], squashFiles)
          : undefined
        // Not for a typed destination: the log may not hold it.
        const returnCheck = destCommit && planReturnCheck(revisions, squash.sources, destCommit,
          files ?? withRenameSources(squashFiles.map(f => f.path), squashFiles), squashFiles)
        const { sources, keepEmptied, ignoreImmutable, descMode } = squash
        const result = withoutMovedDeletions(operationAnswer(await tabApi.squash(sources, destination, {
          files,
          expect,
          keepEmptied: keepEmptied || undefined,
          ignoreImmutable: ignoreImmutable || undefined,
          // Default 'destination' = jj's --use-destination-message; omit it so
          // the wire stays minimal and the backend default path is unchanged.
          descriptionMode: descMode !== 'destination' ? descMode : undefined,
        })), files ?? [], squashFiles)
        const op = currentOpId // the squash's own: its response brought it
        // W1: only exit mode after successful API call
        endSentMode(sent)
        const msg = sources.length > 1
          ? `Squashed ${sources.length} revisions into ${destLabel ?? destination.slice(0, 8)}`
          : `Squashed ${sources[0].slice(0, 8)} into ${destLabel ?? destination.slice(0, 8)}`
        const shown = mutationMessage(msg, result)
        setMessage(shown)
        doneWithChecks()
        await logSync.refresh()
        // Not awaited: the squash is done, and a second one may start.
        if (returnCheck) void warnReturnedFiles(tabApi, returnCheck, op, shown, msg, destination.slice(0, 8))
      } catch (e) {
        // W1: keep squash mode active so user can retry or Escape — unless a
        // source changed: then its file list is stale, and the mode ends.
        showChangedUnderneathError(e, { sent })
      }
    })
  }

  /** Says so when files the squash was to delete are back above it
   *  (squash-returned.ts). Silent once another operation has run since `op`, the
   *  squash's: `u` would undo that one, and after an undo of the squash the files
   *  aren't back. Silent too when one is running, when another message is up, and
   *  when jj can't be asked: the squash itself went through. */
  async function warnReturnedFiles(tabApi: typeof api, check: ReturnCheck, op: string | null, shown: Message, msg: string, dest: string) {
    const now = afterSquash(check, revisions)
    if (!now) return
    const { files, absent } = await returnedFiles(tabApi, check, now).catch(() => ({ files: [], absent: false }))
    if (files.length === 0 || destroyed || mutating || currentOpId !== op || (message && message.text !== shown.text)) return
    const one = files.length === 1 && !check.cut, them = one ? 'it' : 'them'
    const more = files.length === 1 ? 'maybe others' : `${check.cut ? 'at least ' : ''}${files.length - 1} more`
    const names = one ? files[0] : `${files[0]} and ${more}`
    const why = absent ? `${dest} doesn't have ${them}, so there was nothing to delete there` : `a revision that stayed adds ${them}`
    // What follows msg in the squash's own message is jj's warning: it stays.
    setMessage({ kind: 'warning', details: shown.details,
      text: `${msg}, but ${names} ${one ? 'is' : 'are'} back in the revisions above: ${why}. u undoes the squash${shown.text.slice(msg.length)}` })
  }

  // ── Hunk-level review support ────────────────────────────────────────────
  // parseDiffSettled keys by diffContent and changedFiles — same object instance as
  // DiffPanel's parse, zero cost. Gated on split.review so normal nav never
  // derives this. Flat list for j/k bounds + Space target.
  let reviewParsedDiff = $derived(split.review ? parseDiffSettled(diffContent, changedFiles) : [])
  let allHunks = $derived(reviewParsedDiff.flatMap(f =>
    f.hunks.map((_, i) => ({ path: f.filePath, idx: i, key: hunkKey(f.filePath, i) }))
  ))

  // Passed to DiffPanel → DiffFileView. Bundled object (not 4 loose props)
  // follows the mode-objects convention — RevisionGraph gets {rebase,squash,split}
  // the same way.
  let hunkReview = $derived(split.review ? {
    selected: selectedHunks,
    cursor: allHunks[hunkCursor] ?? null,
    toggle: (path: string, idx: number) => {
      const k = hunkKey(path, idx)
      selectedHunks.has(k) ? selectedHunks.delete(k) : selectedHunks.add(k)
    },
    toggleFile: (path: string) => {
      // Tri-state cycle: all→none, none→all, some→all (gather remaining)
      const file = reviewParsedDiff.find(f => f.filePath === path)
      if (!file) return
      const st = fileSelectionState(file, selectedHunks)
      for (let i = 0; i < file.hunks.length; i++) {
        const k = hunkKey(path, i)
        st === 'all' ? selectedHunks.delete(k) : selectedHunks.add(k)
      }
    },
  } : null)

  // Swallows EVERYTHING — returning false would let unhandled keys fall
  // through to split.handleKey (which toggles 'p' parallel — meaningless in
  // review and confusing when the StatusBar indicator silently flips).
  function handleReviewKey(key: string): boolean {
    const cur = allHunks[hunkCursor]
    switch (key) {
      case 'j': if (hunkCursor < allHunks.length - 1) hunkCursor++; break
      case 'k': if (hunkCursor > 0) hunkCursor--; break
      case ' ': {
        if (!cur) break
        const k = cur.key
        selectedHunks.has(k) ? selectedHunks.delete(k) : selectedHunks.add(k)
        break
      }
      case 'a': case 'n': {
        if (!cur) break
        for (const h of allHunks) {
          if (h.path !== cur.path) continue
          key === 'a' ? selectedHunks.add(h.key) : selectedHunks.delete(h.key)
        }
        break
      }
      case 'A': for (const h of allHunks) selectedHunks.add(h.key); break
      case 'N': selectedHunks.clear(); break
    }
    return true
  }

  // SSE-triggered diff reload during review → allHunks recomputes → keys no
  // longer correspond to the same hunks (different hunk count, different
  // oldStart positions). Half-complete selection against a moved target is
  // the same footgun as "inline modes not preserved across tabs". Kick out.
  let reviewDiffSnapshot: string = $state('')
  $effect(() => {
    if (!split.review) { reviewDiffSnapshot = ''; return }
    if (reviewDiffSnapshot === '') { reviewDiffSnapshot = diffContent; return }
    if (reviewDiffSnapshot !== diffContent) {
      cancelInlineModes()
      setMessage({ kind: 'warning', text: 'Review cancelled — revision changed underneath' })
    }
  })

  // Commit the split/review was opened on. Refresh is gated for the whole mode, so
  // the server checks it: it refuses rather than apply a spec for content the
  // user never saw.
  let splitExpect: Expect = {}
  let splitParents: string[] = []

  /** For a mutation sent with the commits its mode was opened on (splitExpect,
   *  squashExpect, rebaseExpect) or the rows it was invoked on (runMutation,
   *  operandsExpect): revision_changed ends the mode and reloads the log, as
   *  does wc_moved, for a push bound to where @ was (handleGitOp). So does an
   *  answer that never came or was cut short: the operation has probably run,
   *  and the mode would offer to run it again.
   *  `sent` names the mode to end (endSentMode). Omitted by whatever has none
   *  open by then: every one-shot action, and rebase and edit parents, whose
   *  mode closes before the request is sent. */
  function showChangedUnderneathError(e: unknown, { sent, text = 'Cancelled — the revision changed underneath. Review it again.' }: { sent?: Expect, text?: string } = {}) {
    const cut = apiErrorCode(e) === ANSWER_CUT
    if (!cut && !['revision_changed', 'wc_moved'].includes(apiErrorCode(e) ?? '')) return showError(e)
    if (sent) endSentMode(sent)
    setMessage({ kind: 'warning', text: cut ? errorMessage(e).text : text })
    void logSync.refresh()
  }

  function enterSplitMode(asReview = false) {
    if (!selectedRevision || checkedRevisions.size > 0) return
    cancelInlineModes()
    if (!filesReady()) return
    if (asReview) {
      // Seed all-accepted. parseDiffSettled is already warm (DiffPanel parsed
      // this diff when the user navigated here). reviewParsedDiff isn't
      // derived yet (split.review still false), so parse directly.
      const files = parseDiffSettled(diffContent, changedFiles)
      // The review writes files by the diff's paths, so each must be one the
      // revision changed: the parser can misread an odd one as another file's.
      const listed = new Set(changedFiles.map(f => f.path))
      if (files.some(f => !listed.has(f.filePath))) {
        setMessage({ kind: 'warning', text: "Can't review by hunks: a file name in this diff can't be read. Split by files instead" })
        return
      }
      for (const f of files) {
        for (let i = 0; i < f.hunks.length; i++) selectedHunks.add(hunkKey(f.filePath, i))
      }
      hunkCursor = 0
    } else {
      fileSel.init(changedFiles)
    }
    splitExpect = { [effectiveId(selectedRevision.commit)]: selectedRevision.commit.commit_id }
    splitParents = selectedRevision.commit.parent_ids ?? []
    split.enter(effectiveId(selectedRevision.commit), asReview)
  }
  const enterReviewMode = () => enterSplitMode(true)

  async function executeSplit() {
    if (!split.revision) return
    if (split.review) return executeHunkReview()
    const sent = splitExpect

    // File-level split (unchanged)
    if (fileSel.set.size === fileSel.total) {
      setMessage({ kind: 'warning', text: 'Uncheck at least one file to split out' })
      return
    }
    if (fileSel.set.size === 0) {
      setMessage({ kind: 'warning', text: 'Select at least one file to keep' })
      return
    }
    if (!mayLeaveFrozenMode()) return
    return withMutation(async () => {
      try {
        const kept = fileSel.set.size
        const files = withRenameSources([...fileSel.set], changedFiles)
        const revision = split.revision
        // The diff is frozen on the source, so this is its description, which
        // the commit that keeps its change id and the checked files keeps.
        const result = await api.split(revision, files, split.parallel || undefined, splitExpect, fullDescription)
        endSentMode(sent)
        setMessage(mutationMessage(`Split ${revision.slice(0, 8)} (${kept} files stay)`, result))
        doneWithChecks()
        await logSync.refresh()
      } catch (e) {
        showChangedUnderneathError(e, { sent })
      }
    })
  }

  async function executeHunkReview() {
    const sent = splitExpect
    const total = allHunks.length
    const accepted = selectedHunks.size
    if (accepted === total) {
      setMessage({ kind: 'warning', text: 'Reject at least one hunk (Space to toggle)' })
      return
    }
    if (accepted === 0) {
      setMessage({ kind: 'warning', text: 'Accept at least one hunk' })
      return
    }

    const revision = split.revision
    const sourceDesc = fullDescription
    const typeOf = (path: string) => normalizeFileType(
      changedFiles.find(f => f.path === path)?.type ?? 'M'
    )
    const plan = planHunkSpec(reviewParsedDiff, selectedHunks, typeOf)

    // No partials → every file is all-or-none → file-level split is exact
    // AND works in SSH. Free optimization; also the only path SSH can take.
    if (plan.partials.length === 0) {
      const acceptedPaths = reviewParsedDiff
        .filter(f => fileSelectionState(f, selectedHunks) === 'all')
        .map(f => f.filePath)
      if (!mayLeaveFrozenMode()) return
      return withMutation(async () => {
        try {
          const result = await api.split(revision, withRenameSources(acceptedPaths, changedFiles), undefined, splitExpect, sourceDesc)
          endSentMode(sent)
          setMessage(mutationMessage(`Reviewed ${revision.slice(0, 8)} (${accepted}/${total} hunks)`, result))
          doneWithChecks()
          await logSync.refresh()
        } catch (e) { showChangedUnderneathError(e, { sent }) }
      })
    }

    // Partials need left-content for forward-patching. For single-parent
    // commits, jj's $left === parent tree === api.fileShow(parentId) — safe.
    //
    // Merge commits: jj's $left is the AUTO-MERGED tree (tree-merge of all
    // parents, possibly with conflict markers), NOT parent[0]. Verified by
    // probe — `jj split --tool` on a merge materializes $left with `<<<<<<<`
    // markers when the auto-merge conflicts. api.fileShow(parents[0]) returns
    // a DIFFERENT tree → applyHunks aligns hunks computed against an N-line
    // auto-merge onto a K-line parent → silently corrupt output. Block it.
    // File-level (no-partials fallback above) still works for merges.
    // The parents are those of entry (splitExpect): the cursor may be elsewhere,
    // and the list may have the source no longer.
    const parents = splitParents
    if (parents.length > 1) {
      setMessage({ kind: 'warning',
        text: "Per-hunk review on merge commits isn't supported. Use a/n to toggle whole files." })
      return
    }
    const parentId = parents[0]
    if (!parentId) {
      setMessage({ kind: 'error', text: 'Cannot review root commit at hunk level' })
      return
    }
    if (!mayLeaveFrozenMode()) return

    // Reads, then the split: a tab switch during the reads must not send the
    // split to the tab opened meanwhile.
    const tabApi = bindTab(api)
    return withMutation(async () => {
      try {
        const lefts = new Map<string, string>()
        await Promise.all(plan.partials
          .filter(p => !p.leftIsEmpty)
          .map(p => tabApi.fileShow(parentId, p.leftPath)
            .then(r => {
              if (r.lossy) throw new Error(notUtf8Message(p.leftPath))
              lefts.set(p.leftPath, r.content)
            })))
        // The accepted lines come from the diff text, which has the same problem.
        const bad = plan.partials.find(p => p.accepted.some(h => h.lines.some(l => l.content.includes('\uFFFD'))))
        if (bad) throw new Error(notUtf8Message(bad.path))

        const spec = resolvePlan(plan, lefts)
        // `jj split -m X` sets the FIRST (selected=accepted) commit's
        // description; the second keeps the original. `-m ""` would wipe the
        // accepted commit's description → user loses their message on the
        // half that matters. Pass what we already have loaded.
        const result = await tabApi.splitHunks(revision, spec, sourceDesc, splitExpect)
        endSentMode(sent)
        setMessage(mutationMessage(`Reviewed ${revision.slice(0, 8)} (${accepted}/${total} hunks)`, result))
        doneWithChecks()
        await logSync.refresh()
      } catch (e) {
        // 501 in SSH lands here with a clear backend message. User can
        // a/n to whole-file granularity and Enter again.
        showChangedUnderneathError(e, { sent })
      }
    })
  }

  let squashFileCount = $derived.by(() => {
    if (!squash.active || fileSel.total === 0) return null
    return { selected: fileSel.set.size, total: fileSel.total }
  })

  let splitFileCount = $derived.by(() => {
    if (!split.active) return null
    if (split.review) {
      return allHunks.length > 0
        ? { selected: selectedHunks.size, total: allHunks.length }
        : null
    }
    return fileSel.total > 0
      ? { selected: fileSel.set.size, total: fileSel.total }
      : null
  })

  function openPalette() {
    if (configModalOpen && !configModalRef?.requestClose()) return
    closeModals()
    wcOnOpen = shownWorkingCopy()
    paletteOpen = true
  }

  function closeModals() {
    fileHistoryPath = null
    fileTree = null
    paletteOpen = false
    bookmarkModalOpen = false
    bookmarkInputOpen = false
    destInputOpen = false
    gitModalOpen = false
    configModalOpen = false
    contextMenu = null
    // dismissWelcome (not welcomeOpen=false) — persist tutorialVersion so it
    // doesn't re-show next launch. Guarded: Cmd+K path calls this frequently.
    if (welcomeOpen) dismissWelcome()
  }

  function endInlineModes() {
    rebase.cancel()
    squash.cancel()
    split.cancel()
    megamerge.cancel()
    divergence.cancel()
    fileSel.clear()
    selectedHunks.clear()
    hunkCursor = 0
  }

  /** The answer to what squash or split mode sent is in: ends that mode, if it
   *  is still the one open. `sent` is its squashExpect or splitExpect, a new
   *  object at each entry: while the answer was out, Escape may have closed the
   *  mode and another one opened. The focus stays where it is: if it is in a
   *  field, the user put it there while they waited, and what they type next
   *  would run as shortcuts. */
  function endSentMode(sent: Expect) {
    if ((squash.active && squashExpect === sent) || (split.active && splitExpect === sent)) endInlineModes()
  }

  /** The user leaves the inline mode, or enters one. */
  function cancelInlineModes() {
    endInlineModes()
    // Restore focus to the revision list so j/k keys work immediately
    blurActiveInput()
  }

  // Escape reached the modal gate, so no layer's own handler took it: the open
  // dialog closes itself on Escape only while it holds focus, and focus left
  // it (Tab, a click on its body, the revset input beside the divergence
  // panel). The gate swallows every key while a modal is open, so without
  // this the keyboard stays dead until a click. Close the topmost one, and
  // only that one. Dialogs open one at a time (closeModals); the review
  // comment's popup (Cmd+K or Edit config can open above it) and the
  // divergence panel can sit beneath one, so they go last, and the divergence
  // panel never from under the context menu or a file overlay (they take
  // Escape wherever focus is).
  function closeUnfocusedModal(): boolean {
    if (paletteOpen) paletteOpen = false
    else if (configModalOpen) configModalRef?.requestClose() // asks first if edited
    else if (gitModalOpen) gitModalOpen = false
    else if (bookmarkModalOpen) bookmarkModalOpen = false
    else if (bookmarkInputOpen) bookmarkInputOpen = false
    else if (destInputOpen) destInputOpen = false
    else if (welcomeOpen) dismissWelcome()
    else if (commentPopupOpen()) diffPanelRef?.closeCommentComposer() // asks first if text was typed
    else if (divergenceOpen && !otherModalOpen) divergence.cancel()
    else return false
    return true
  }

  function closeAllModals() {
    closeModals()
    cancelInlineModes()
  }

  // Close-then-open. Keyboard callers have provably passed !anyModalOpen +
  // !inlineMode gates (closeAllModals is a no-op there); palette/context-menu
  // callers haven't. One helper means both paths get the guard.
  //
  // Palette is NOT here — Cmd+K uses closeModals() (not closeAllModals()) so
  // inline modes survive palette open/close. The other modals don't want that.
  type ModalName = 'git' | 'bookmark' | 'bookmarkInput'
  function openModal(name: ModalName) {
    closeAllModals()
    dialogRow = selectedRevision
    wcOnOpen = shownWorkingCopy()
    switch (name) {
      case 'git': gitModalOpen = true; break
      case 'bookmark': bookmarkModalOpen = true; break
      case 'bookmarkInput': bookmarkInputOpen = true; break
    }
  }

  function openBookmarkModal(filter?: string) {
    bookmarkModalFilter = filter ?? ''
    openModal('bookmark')
  }

  function toggleOplog() {
    oplogOpen = !oplogOpen
    // Explicit refresh on open: bypasses the op-sync gate so the panel never
    // shows a false "No operations" while the log/a mutation is in flight.
    // The sync's enabled-flip alone would defer the fetch until the gate clears.
    if (oplogOpen) void oplogSync.refresh()
  }

  async function toggleEvolog() {
    evologOpen = !evologOpen
    // Always load on open: the selection may have moved while the panel was closed.
    if (evologOpen) await loadEvolog()
  }

  async function startDescriptionEdit() {
    if (activeView !== 'log' && !goLog()) return // the editor lives in the diff header
    await openDescEditor('describe').catch(showReadError)
  }

  // User-intent refresh — dismisses any stale error/warning. Background
  // refreshes (runMutation's post-mutation logSync.refresh(), the op-syncs)
  // preserve the message they just set.
  function userRefresh(resetSelection = false) {
    setMessage(null)
    if (resetSelection) pendingResetSelection = true
    // Escape hatch ('r' = "I think the watcher missed something"): refresh open
    // panels explicitly too. Their op-syncs can't help here — the premise is
    // that the op-id signal itself was missed or never fired. (The evolog is
    // covered by loadLog's post-reconciliation chain.)
    if (oplogOpen) void oplogSync.refresh()
    if (activeView === 'branches') void bookmarksSync.refresh()
    return logSync.refresh()
  }

  const FINISH_MODE_FIRST = 'Finish or Esc the current mode before changing the revset'
  /** Apply the current `revsetFilter`. Resolves (with loadLog's applied flag)
   *  once the reload — including its cursor reconciliation / pendingSelect
   *  consumption — completes, so callers can await it. */
  function handleRevsetSubmit(): Promise<boolean> {
    if (diffFrozen) {
      setRevset(appliedRevset ?? '')
      setMessage({ kind: 'warning', text: FINISH_MODE_FIRST })
      return Promise.resolve(false)
    }
    nav.cancelSchedule()
    doneWithChecks()
    return userRefresh(true)
  }

  /** handleRevsetSubmit for an explicit USER revset choice (typed, cleared,
   *  preset/example): drops any pending `?change=` intent first — see the
   *  PendingSelect state machine. Programmatic writers (visibility sync,
   *  jumpToBookmark, the widen itself) call handleRevsetSubmit directly. */
  function userRevsetSubmit(revset: string): Promise<boolean> {
    if (!mayChangeRevset()) return Promise.resolve(false)
    return submitRevset(revset)
  }

  /** userRevsetSubmit's gate, for a caller that must know before it acts
   *  (an eye asks before it moves). */
  function mayChangeRevset(): boolean {
    if (diffFrozen) {
      setMessage({ kind: 'warning', text: FINISH_MODE_FIRST })
      return false
    }
    // The reload puts the cursor on @.
    return mayLeaveDiff(workingCopyEntry && effectiveId(workingCopyEntry.commit))
  }

  /** userRevsetSubmit past its gate. */
  function submitRevset(revset: string): Promise<boolean> {
    setRevset(revset)
    // Armed → plain (a hit in the user's own view still selects — harmless
    // and helpful; a miss ends silently, never widens over their revset).
    // Spent → dropped (they replaced our locator; nothing to restore or warn).
    pendingSelect = pendingSelect && pendingSelect.restoreRevset === undefined
      ? { ...pendingSelect, widen: false }
      : null
    return handleRevsetSubmit()
  }

  // With no filter applied there is nothing to clear: Escape (or `/` then
  // Escape, to leave the input) only drops the draft. Submitting '' again
  // would reload as a new revset does — cursor to @, checks cleared, message
  // dismissed — for the same log. That holds when the default log's last load
  // failed too: retrying is `r`'s job (userRefresh), and logSync tries once more
  // by itself on the next op-id. An Escape that leaves the input (one Escape,
  // one layer) must not also reload.
  function clearRevsetFilter() {
    if (revsetFilter === '') { setRevset(''); return }
    userRevsetSubmit('')
  }

  // Completion sources. Empty until focused: none of this is worth recomputing
  // on every log refresh.
  const NO_SOURCES: RevsetSources = { aliases: [], bookmarks: [], tags: [], remotes: [], workspaces: [], revisions: [] }
  let revsetSources = $derived.by<RevsetSources>(() => {
    if (!revsetFocused) return NO_SOURCES
    return {
      ...revsetSymbols.value,
      bookmarks: bookmarksPanel.value.map(b => ({ name: b.name, local: !!b.local, remotes: (b.remotes ?? []).map(r => r.remote) })),
      remotes: allRemotes,
      workspaces: workspaceList.map(w => w.name),
      // A divergent or hidden change ID doesn't resolve on its own.
      revisions: revisions
        .filter(r => !r.commit.divergent && !r.commit.hidden)
        .map(r => ({ id: r.commit.change_id, description: r.description.split('\n')[0] })),
    }
  })

  // --- Revset help popover ---
  let revsetHelpOpen = $state(false)
  let revsetHelpPopoverEl: HTMLElement | undefined = $state(undefined)

  function applyRevsetExample(revset: string) {
    revsetHelpOpen = false
    userRevsetSubmit(revset)
  }

  /** Put a function or alias from the help list into the filter bar. */
  function insertRevset(declaration: string) {
    revsetHelpOpen = false
    const name = declaration.replace(/\(.*$|(?<=:)\w+$/, '')
    if (!declaration.endsWith(')')) void revsetInputRef?.insert(name)
    else void revsetInputRef?.insert(`${name}()`, name.length + (declaration.endsWith('()') ? 2 : 1))
  }

  // Click-outside + Escape close for the help popover. Escape only when no
  // focused layer took it first, no modal/overlay is drawn above the toolbar,
  // and the popover is actually on screen; marked handled so the window router
  // (routeKeydown) doesn't close the layer beneath as well. This document
  // listener runs BEFORE that router, so without those checks it would steal
  // the Escape meant for a keyboard-opened overlay (F, file history) drawn over
  // it, or — with the popover hidden by the merge/doc view — the Escape that
  // leaves that view. otherModalOpen, not anyModalOpen: the divergence panel
  // sits beside the toolbar, not over it, so a focused panel takes its own
  // Escape first and an unfocused one comes after the popover.
  $effect(() => {
    if (!revsetHelpOpen) return
    const close = (e: Event) => {
      if (e instanceof KeyboardEvent) {
        if (e.key !== 'Escape' || e.defaultPrevented || otherModalOpen || !revsetHelpPopoverEl) return
        e.preventDefault()
      }
      if (e instanceof MouseEvent && revsetHelpPopoverEl?.contains(e.target as Node)) return
      revsetHelpOpen = false
    }
    const id = setTimeout(() => {
      document.addEventListener('click', close)
      document.addEventListener('keydown', close)
    }, 0)
    return () => {
      clearTimeout(id)
      document.removeEventListener('click', close)
      document.removeEventListener('keydown', close)
    }
  })

  // --- Keyboard shortcuts ---
  //
  // Gate priority lives in keyboard-gate.ts (routeKeydown) so the ORDER can
  // be table-tested — gate placement has been the highest-regression surface.
  // Handlers below encode their own entry conditions; routeKeydown encodes
  // only the try-then-fall-through sequence.

  function handleKeydown(e: KeyboardEvent) {
    const target = e.target as HTMLElement
    // An editor on its way takes what is typed, also after a click beside its
    // stand-in. Moved now, the focus gets this very key (its default comes after).
    if (onItsWay && !onItsWay.failed && !anyModalOpen && !inlineMode && !e.defaultPrevented && !isInInput(target)
      && [...e.key].length === 1 && !isChord(e) && !(e.key === ' ' && target.closest('button'))) {
      typeAheadRef?.focus()
      return
    }
    routeKeydown(
      {
        key: e.key,
        hasModifier: isChord(e),
        inInput: isInInput(target),
        defaultPrevented: e.defaultPrevented,
        fileHistoryOpen: !!fileHistoryPath || !!fileTree, // the overlay-delegate slot
        anyModalOpen,
        inlineMode,
        activeView,
      },
      {
        globalOverrides: () => handleGlobalOverrides(e),
        diffLayerEscape: () => {
          if (!closeDiffLayer()) return false
          e.preventDefault()
          return true
        },
        inlineCommit: () => handleInlineCommit(e, target),
        diffScroll: () => handleDiffScroll(e),
        delegateFileHistory: () => {
          if (fileHistoryRef?.handleKeydown(e) || fileTreeRef?.handleKeydown(e)) { e.preventDefault(); return true }
          return false
        },
        inlineNav: () => handleInlineNav(e),
        modalEscape: () => { if (closeUnfocusedModal()) e.preventDefault() },
        // Branches panel is focus-independent: delegate via bind:this ref
        // (not element onkeydown, which silently breaks when focus drifts to
        // toolbar → d/f/t fall through to global → t=theme-toggle). Panel's
        // own Escape tiering (disarm → clear filter → close) wins because
        // routeKeydown's escapeStack gate is below the branches block.
        delegateBranches: () => {
          bookmarksPanelRef?.handleKeydown(e)
          return e.defaultPrevented
        },
        // bug_005: MergePanel's swallowKeydown handles its own Escape
        // (confirm-if-dirty) when focused — routeKeydown's defaultPrevented
        // pre-check gates that. This catches no-panel / queue-focused cases.
        mergeEscape: () => { switchToLogView(); e.preventDefault() },
        delegateConflictQueue: () => {
          if (conflictQueueRef?.handleKeydown(e)) { e.preventDefault(); return true }
          return false
        },
        // One Escape closes one layer: an open comment box, then the agent
        // hint, then doc mode.
        docEscape: () => {
          if (docCommentDraft) cancelDocComment()
          else if (docAgentPopover) docAgentPopover = false
          else closeDocView()
          e.preventDefault()
        },
        docKeys: () => {
          if (e.key === '}' || e.key === '{') {
            e.preventDefault()
            if (docRailRef?.stepComment(e.key === '}' ? 1 : -1) === false) {
              setMessage({ kind: 'warning', text: 'No open comments on this document' })
            }
            return true
          }
          return false
        },
        escapeStack: handleEscapeStack,
        globalKeys: () => handleGlobalKeys(e),
        logKeys: () => handleLogKeys(e),
      },
    )
  }

  // Cmd+K fires regardless of input focus, mode, or open modals; Cmd+F
  // regardless of input focus or mode, but never behind a modal.
  function handleGlobalOverrides(e: KeyboardEvent): boolean {
    if (!(e.metaKey || e.ctrlKey)) return false
    if (e.key === 'k') {
      e.preventDefault()
      // closeModals not closeAllModals — Cmd+K during rebase opens the palette
      // WITHOUT cancelling the rebase; closing it returns you to rebase mode.
      openPalette()
      return true
    }
    // Gate preventDefault on diffPanelRef + !anyModalOpen — otherwise branches
    // view eats the browser's native find shortcut without opening any search
    // UI, and a modal or overlay (bookmark/git/config dialog, palette, file
    // history, file tree…) would open DiffPanel's search BEHIND itself and
    // move focus into it (bug_030): typing then leaves the dialog. Falling
    // through to native Cmd+F lets the user search what's on screen.
    if (e.key === 'f' && diffPanelRef && !anyModalOpen) {
      e.preventDefault()
      diffPanelRef.openSearch()
      return true
    }
    return false
  }

  const SCROLL_KEYS: Record<string, ['line' | 'half', 1 | -1]> = {
    e: ['line', 1], y: ['line', -1], d: ['half', 1], u: ['half', -1],
  }
  function handleDiffScroll(e: KeyboardEvent): boolean {
    // diffPanelRef gates same as Cmd+F (undefined in branches/merge → fall
    // through to hasModifier passthrough so the browser default still wins).
    if (!e.ctrlKey || e.metaKey || e.shiftKey || e.altKey) return false
    if (!diffPanelRef || fileHistoryPath || anyModalOpen) return false
    const step = SCROLL_KEYS[e.key]
    if (!step) return false
    e.preventDefault()
    diffPanelRef.scrollByStep(...step)
    return true
  }

  // Kind-keyed execute dispatch — Enter (handleInlineCommit) and the
  // DestinationInput submit both route through this instead of re-spelling
  // `split.active ? executeSplit : squash.active ? ...` chains. executeSplit
  // ignores the typedDest arg (split has no destination). destLabel names a
  // picked bookmark in the success message (typedDest is then its revset).
  const executeInlineMode: Record<ModeKind, (typedDest?: string, destLabel?: string) => unknown> = {
    rebase: executeRebase,
    squash: executeSquash,
    split: executeSplit,
    // Megamerge ignores typedDest — the parent set is the destination, picked
    // by Space-toggling rows, not typed into the `/` DestinationInput.
    megamerge: executeMegamerge,
  }

  // Header verb for the `/` DestinationInput, per mode kind. Split never opens
  // it (hasDestination=false gates the `/` key in handleInlineNav).
  const destinationVerb: Record<ModeKind, () => string> = {
    rebase: () => `Rebase ${targetModeLabel[rebase.targetMode]}`,
    squash: () => 'Squash into',
    split: () => '',
    // Megamerge never opens the `/` DestinationInput (Space picks parents), so
    // this string is unused — present only to satisfy the exhaustive Record.
    megamerge: () => '',
  }

  // Inline mode Enter/Escape — must fire even when FileSelectionPanel holds
  // focus (it's a <div tabindex=-1> inside the diff panel). But cm-editor and
  // text inputs handle their own Enter/Escape, so sub-filter on those.
  function handleInlineCommit(e: KeyboardEvent, target: HTMLElement): boolean {
    if (!inlineMode || (e.key !== 'Enter' && e.key !== 'Escape')) return false
    // Stop the dispatcher — input handles natively. routeKeydown already
    // computed ctx.inInput, but this path reads `target` directly (the ctx
    // isn't plumbed through). Duplicate-but-cheap; unified if it matters.
    if (isInInput(target)) return true
    e.preventDefault()
    if (e.key === 'Enter') {
      if (activeInlineMode) executeInlineMode[activeInlineMode.kind]()
    } else {
      leaveInlineMode()
    }
    return true
  }

  /** Escape's way out of an inline mode. A frozen mode left the SOURCE's diff
   *  under a cursor that may have moved on, so the diff goes back to the cursor,
   *  after asking about the source's unsaved editors. False = the user kept
   *  them, and the mode stays. */
  function leaveInlineMode(): boolean {
    const wasFrozen = diffFrozen
    if (!mayLeaveFrozenMode()) return false
    cancelInlineModes()
    if (wasFrozen && activeView === 'log') switchToLogView()
    return true
  }

  // j/k (per-mode semantics) + delegate to mode.handleKey(). Swallows ALL
  // keys — normal-mode shortcuts (t/u/b/r/...) deliberately don't leak through.
  //
  // j/k semantics come from the mode's own ModeBase contract:
  //   no destination cursor        → no j/k at all (split — in-place op)
  //   destination + diff follows   → full selectRevision (rebase: dest preview)
  //   destination + diff frozen    → selectRevisionCursorOnly (squash)
  function handleInlineNav(e: KeyboardEvent): void {
    // Hunk-review j/k/Space/a/n/A/N take over. Routed here (not in
    // split.handleKey) because allHunks is derived from parseDiffSettled
    // (App-owned); the mode factory can't see it.
    if (split.review && handleReviewKey(e.key)) { e.preventDefault(); return }

    const mode = activeInlineMode
    if (!mode) return  // unreachable: routeKeydown only calls this when inlineMode
    // Megamerge: Space toggles the cursor row's commit_id in/out of the parent
    // set. Handled here (not mode.handleKey) because the mode factory can't see
    // the cursor row's commit_id. j/k still fall through to navKey below.
    if (mode.kind === 'megamerge' && e.key === ' ') {
      e.preventDefault()
      const cur = revisions[selectedIndex]?.commit
      if (cur) megamerge.toggle(cur.commit_id)
      return
    }
    const jk = !mode.hasDestination ? undefined
             : mode.diffFollows ? selectRevision
             : selectRevisionCursorOnly
    // `/` opens DestinationInput for off-revset targets — only modes with a
    // typed destination get it. Megamerge has a cursor (hasDestination) but no
    // TYPED destination (parents are picked from the graph), so it's excluded.
    if (e.key === '/' && mode.hasDestination && mode.kind !== 'megamerge') {
      e.preventDefault()
      destInputOpen = true
      return
    }
    if (jk && navKey(e, jk)) return
    if (mode.handleKey(e.key)) e.preventDefault()
  }

  // j/k bounds-checked navigation. Returns true if handled.
  function navKey(e: KeyboardEvent, select: (idx: number) => void): boolean {
    if (e.key === 'j' && selectedIndex < revisions.length - 1) {
      e.preventDefault(); select(selectedIndex + 1); return true
    }
    if (e.key === 'k' && selectedIndex > 0) {
      e.preventDefault(); select(selectedIndex - 1); return true
    }
    return false
  }

  // Escape for the layers drawn in the diff panel, topmost first. Each closes
  // itself on Escape only while it holds focus, and a click on a graph row or
  // the diff moves focus out, so App closes the one that lost it. They sit
  // above an inline mode and above handleEscapeStack's drawers and checks
  // (routeKeydown's diffLayerEscape runs before both). The description editor
  // and the review comment ask first when text was typed. Every check here is
  // false unless its layer is rendered (DiffPanel is mounted only in the log
  // view), so a flag that outlives its markup never takes an Escape.
  function closeDiffLayer(): boolean {
    if (unsaved.callOff()) return true
    if (descEditVisible) { cancelDescEdit(); return true }
    if (!diffPanelRef) return false
    return diffPanelRef.closeCommentComposer()
      // The compare picker (file header → Compare to…).
      || diffPanelRef.closeComparePicker()
      // Ctrl/⌘+F's results list: a click on a result moves focus to the row.
      || diffPanelRef.closeSearchList()
  }

  // Escape backs out of the most-nested thing. Priority stack:
  // diff-panel layers (closeDiffLayer, via routeKeydown's diffLayerEscape) >
  // inline modes (handleInlineCommit) > oplog/evolog drawers >
  // checked revisions > message-expand > message > nothing.
  function handleEscapeStack(): void {
    // Oplog/Evolog are bottom DRAWERS opened by 4/5 (or O/E). Their own panels
    // close on Escape only while focused; opening via the shortcut leaves focus
    // on the graph, so an App-level Escape fallback is needed — otherwise a
    // keyboard-opened drawer can only be dismissed by re-pressing its toggle
    // (a soft trap; caught by the e2e escapeUnwindsLayers property).
    if (oplogOpen || evologOpen) { oplogOpen = false; evologOpen = false }
    else if (checkedRevisions.size > 0) clearChecksAndReload()
    else if (messageExpanded) messageExpanded = false
    else if (message) dismissMessage()
  }

  // View-independent keys. `false` = not ours, fall through to log-view.
  function handleGlobalKeys(e: KeyboardEvent): boolean {
    switch (e.key) {
      case 't': e.preventDefault(); toggleTheme(); return true
      case 'u': e.preventDefault(); handleUndo(); return true
      case 'c': e.preventDefault(); handleCommit(); return true
      case 'f': e.preventDefault(); handleGitOp('fetch', []); return true
      case 'p': e.preventDefault(); handleGitOp('push', []); return true
      case 'g': e.preventDefault(); openModal('git'); return true
      case 'w':
        // Open the active tab's workspace menu (hosted by AppShell, anchored at
        // the tab's ◇N icon). No-op when the repo is single-workspace.
        e.preventDefault()
        onOpenWorkspaceMenu?.()
        return true
      case '1': e.preventDefault(); switchToLogView(); return true
      case '2': e.preventDefault(); switchToBranchesView(); return true
      // 4/5 open bottom drawers. Switch to log first so the drawer actually
      // renders (evolog/oplog are gated on activeView==='log' — they'd steal
      // vertical space from the bookmarks panel otherwise).
      case '3': e.preventDefault(); switchToMergeView(); return true
      case '4': e.preventDefault(); if (goLog()) toggleOplog(); return true
      case '5': e.preventDefault(); if (goLog()) toggleEvolog(); return true
    }
    return false
  }

  // Log-view keys. Sub-gates:
  //   singleOnly  — action is semantically single-revision (e/s/v/B)
  //   oneOrMany   — works on cursor OR checks (R/S)
  //   selection   — cursor only, check-agnostic (Space/Enter)
  // These mirror the enter*Mode functions' internal gates — keyboard gate
  // avoids preventDefault on disallowed state; function gate protects
  // palette/context-menu callers.
  function handleLogKeys(e: KeyboardEvent): void {
    // j/k that the focused operation log took move its cursor alone. The evolution log
    // is about the selected revision and follows it, so there they move the revision, and
    // the arrows step through its versions. (An inline mode has j/k for itself: inlineNav.)
    const inOplog = e.defaultPrevented && (e.target as Element).closest?.('.oplog-panel')
    if (!inOplog && navKey(e, selectRevision)) return

    const singleOnly = selectedRevision && checkedRevisions.size === 0
    const oneOrMany = selectedRevision || checkedRevisions.size > 0

    switch (e.key) {
      case ' ':
        if (selectedRevision) {
          e.preventDefault()
          toggleCheck(effectiveId(selectedRevision.commit), selectedIndex)
        }
        break
      case 'Enter':
        if (selectedRevision && checkedRevisions.size === 0) {
          e.preventDefault()
          nav.loadDiffAndFiles(selectedRevision.commit)
        }
        break
      case 'r': e.preventDefault(); userRefresh(); break
      case 'b': e.preventDefault(); openBookmarkModal(); break
      case '/': e.preventDefault(); revsetInputRef?.focus(); break
      case ']': e.preventDefault(); diffPanelRef?.stepHunk(1); break
      case '[': e.preventDefault(); diffPanelRef?.stepHunk(-1); break
      case '}': e.preventDefault(); if (diffPanelRef?.stepAnnotation(1) === false) setMessage({ kind: 'warning', text: 'No annotations on this revision' }); break
      case '{': e.preventDefault(); if (diffPanelRef?.stepAnnotation(-1) === false) setMessage({ kind: 'warning', text: 'No annotations on this revision' }); break
      case 'C': e.preventDefault(); diffPanelRef?.cycleVisibility(); break
      // '|' = split/unified everywhere (FileHistoryPanel/FileComparePicker handle it
      // locally).
      case '|': e.preventDefault(); if (diffPanelRef) config.splitView = !config.splitView; break
      case 'm': e.preventDefault(); diffPanelRef?.togglePreviewActive(); break
      case 'E': e.preventDefault(); if (goLog()) toggleEvolog(); break
      case 'O': e.preventDefault(); if (goLog()) toggleOplog(); break
      case '@': e.preventDefault(); jumpToWorkingCopy(); break
      case 'n':
        e.preventDefault()
        if (checkedRevisions.size > 0) handleNewFromChecked()
        else if (selectedRevision) handleNew(effectiveId(selectedRevision.commit))
        break
      case 'e': if (singleOnly) { e.preventDefault(); startDescriptionEdit() } break
      case 's': if (singleOnly) { e.preventDefault(); enterSplitMode() } break
      case 'v': if (singleOnly) { e.preventDefault(); enterReviewMode() } break
      case 'B': if (singleOnly) { e.preventDefault(); openModal('bookmarkInput') } break
      case 'R': if (oneOrMany) { e.preventDefault(); enterRebaseMode() } break
      case 'S': if (oneOrMany) { e.preventDefault(); enterSquashMode() } break
      case 'M': if (singleOnly) { e.preventDefault(); enterMegamergeMode() } break
      case 'J': if (singleOnly) { e.preventDefault(); handleSlide('down') } break
      case 'K': if (singleOnly) { e.preventDefault(); handleSlide('up') } break
      // Browse the full tree of the DISPLAYED revision (gated inside on a
      // single loadedTarget — a multi-check diff has no one tree).
      case 'F': if (loadedTarget?.kind === 'single') { e.preventDefault(); openFileTree() } break
    }
  }

  // ── Staleness model ────────────────────────────────────────────────────────
  // The subscription only records the op-id. ALL refresh policy — the per-
  // resource stale comparison, gate/enabled suppression with re-fire, throttling,
  // explicit-vs-auto dedup — lives in the op-syncs declared above (see the
  // "Op-synced server state" block and lib/op-sync.svelte.ts). currentOpId stays
  // null until the first op-id CHANGE: api.ts treats the first observed op-id as
  // the baseline, so a fresh mount never refreshes what it just loaded.
  $effect(() => onStale((opId) => { currentOpId = opId }))
  // Auto-refresh sources: SSE push (fsnotify/inotifywait) + tab-focus snapshot.
  // Both route through notifyOpId → onStale → currentOpId, so the staleness
  // effect's gates apply. The body reads no reactive state → runs once on
  // mount, cleanup on unmount.
  $effect(() => wireAutoRefresh())
  $effect(() => onStaleWC((s) => { workspaceStale = s }))
  $effect(() => onPollFail((err) => { pollFailError = err }))

  // Agent-driven navigate (POST /api/navigate → SSE). Gated so an agent can't
  // yank the user out of half-complete rebase/squash, an unsaved 3-pane
  // resolution, unsaved editor or doc-mode edits, an open modal (they act on the cursor
  // at submit), or a description being typed.
  let pendingNavScroll: { changeId: string; path: string } | null = $state(null)
  // Function, not inline expression: the post-await re-gates below would
  // otherwise inherit TS's pre-await narrowing of `activeView` and fail to
  // type-check ("no overlap"). A call reads the live value with its full type.
  // destroyed: the re-gates after an await stop a navigate a tab switch overtook.
  const navigateBlocked = () => destroyed || inlineMode || mutating || anyModalOpen || !!descEditVisible || idInEdit() !== null || unsaved.any('view') || activeView === 'merge' || activeView === 'doc'
  $effect(() => onNavigate(async (p: NavigatePayload) => {
    if (navigateBlocked()) {
      setMessage({ kind: 'warning', text: 'Agent navigate ignored — finish or Esc what you have open' })
      return
    }
    if (p.revset !== undefined) {
      // Apply the revset exactly as a user submit would (same filter-bar value,
      // same error surfacing: a bad revset stays in the input and jj's error
      // lands in the message bar). The change_id rides the ?change= slot
      // (PendingSelect, plain/no-widen — the agent chose the revset), so the
      // load that applies selects the target directly: no @-flash, no second
      // diff load. Replacing the slot also drops any stale URL intent, like
      // userRevsetSubmit does for a typed revset.
      pendingNavScroll = null
      switchToLogView()
      setRevset(p.revset, false)
      const slot: PendingSelect | null = p.change_id ? { ref: p.change_id, widen: false } : null
      pendingSelect = slot
      const applied = await handleRevsetSubmit()
      // Errored (bad revset) or superseded (a newer submit started): never
      // let this slot select on some LATER load — a stale agent target must
      // not move the cursor after the user fixed the revset themselves.
      if (pendingSelect === slot) pendingSelect = null
      if (!applied) return
      // Re-gate after the await — the user could have entered a mode mid-load.
      if (navigateBlocked()) return
      // Revset-only steer: the reload's own reconciliation placed the cursor.
      if (!p.change_id && !p.file_path && !p.comment_id) return
      // Otherwise fall through: a hit is already selected (selectByRef below
      // re-finds the same row and stamps any file scroll); a miss warns
      // "not in current revset" with the cursor reset to @.
    }
    // comment_id → position resolution. Agents reference comments by id (the
    // only stable handle they have). Two stores, distinguished by the OTHER
    // field the agent supplies:
    //   {comment_id, change_id}  → annotation (line-keyed inline review note)
    //   {comment_id, file_path}  → doc-comment (range-keyed markdown comment)
    // Best-effort — on miss, fall through to whatever fields were supplied.
    if (p.comment_id && p.change_id) {
      try {
        const anns = await api.annotations.list(p.change_id)
        const ann = anns.find(a => a.id === p.comment_id)
        if (ann) p = { ...p, file_path: p.file_path ?? ann.filePath, line: p.line ?? ann.lineNum }
      } catch { /* best-effort — proceed with the agent's raw payload */ }
      // Re-gate after the await — user could have entered a mode mid-fetch.
      if (navigateBlocked()) return
    } else if (p.comment_id && p.file_path && !p.change_id) {
      // Doc-comment path: open doc mode on the file and focus the comment in
      // the rail. The top gate already rejected if the user is mid-doc-edit
      // (`activeView === 'doc'`), so this only fires when entering fresh.
      try {
        const dcs = await api.docComments.list(p.file_path)
        const dc = dcs.find(c => c.id === p.comment_id)
        if (dc) {
          // Re-gate after the await.
          if (navigateBlocked()) return
          await switchToDocView(p.file_path)
          // switchToDocView resets docFocusedComment to null on its success
          // path before returning, so this write is the final one. On its
          // early-bail path (a competing view-switch raced in during the lazy
          // import) this leaves a stale id — benign, nothing reads
          // docFocusedComment while activeView !== 'doc', and the next
          // switchToDocView/closeDocView clears it.
          docFocusedComment = p.comment_id
          return // doc-mode navigation is terminal — skip the diff-view path.
        }
      } catch { /* best-effort */ }
      if (navigateBlocked()) return
    }
    pendingNavScroll = null
    switchToLogView()
    if (p.change_id) {
      // Agents send whatever `jj log` printed (8-char prefix, 12-char short,
      // 32-char full) — a ref, not necessarily our exact short id.
      const row = selectByRef(p.change_id)
      if (!row) {
        setMessage({ kind: 'warning', text: `Agent navigate: ${p.change_id} not in current revset` })
        return
      }
      // Defer file scroll until that revision's diff is the loadedTarget. The
      // effect below identity-checks changeId so a user j/k between now and
      // diff-load (or selectRevision being a no-op for already-selected)
      // doesn't apply the scroll to the wrong diff. Stamp the ROW's id, not
      // the agent's ref — the effect compares against effectiveId/lt.changeId.
      if (p.file_path) pendingNavScroll = { changeId: effectiveId(row.commit), path: p.file_path }
    } else if (p.file_path) {
      // No change_id → scroll within whatever's currently shown; no async wait.
      diffPanelRef?.scrollToFile(p.file_path)
    }
  }))
  $effect(() => {
    if (!pendingNavScroll || !diffPanelRef) return
    // User navigated away from the agent's target → drop the pending scroll
    // rather than fire it whenever they happen to return. Distinguishes from
    // "loadedTarget hasn't caught up yet" (cursor matches, lt doesn't).
    // effectiveId — pendingNavScroll.changeId is the matched row's
    // effectiveId (commit_id for divergent); raw
    // change_id comparison would never match for divergent targets.
    if (!selectedRevision || effectiveId(selectedRevision.commit) !== pendingNavScroll.changeId) {
      pendingNavScroll = null
      return
    }
    if (diffLoading) return
    const lt = loadedTarget
    if (lt?.kind !== 'single' || lt.changeId !== pendingNavScroll.changeId) return
    const { path } = pendingNavScroll
    pendingNavScroll = null
    requestAnimationFrame(() => diffPanelRef?.scrollToFile(path))
  })

  // Focus heartbeat — POST /api/focus on cursor/view change so an agent
  // polling GET /api/focus sees what the human is currently looking at.
  // Debounced 500ms so rapid j/k coalesces to one POST. setFocus is
  // fire-and-forget (swallows errors, never touches state) — no untrack needed.
  let focusTimer: ReturnType<typeof setTimeout> | undefined
  $effect(() => {
    const payload = {
      change_id: selectedRevision?.commit?.change_id,
      commit_id: selectedRevision?.commit?.commit_id,
      // Drawers layer over the log view (oplogOpen/evologOpen are booleans,
      // not activeView values) but ARE what the user is looking at — report
      // them so an agent steering a review knows. Backend whitelists both.
      active_view: oplogOpen ? 'oplog' : evologOpen ? 'evolog' : activeView,
      doc_file_path: activeView === 'doc' ? (docFilePath ?? undefined) : undefined,
      // '' = default log view; omitted until the first log load applies.
      revset: appliedRevset ?? undefined,
    }
    // Debounced report on change + low-frequency heartbeat while visible.
    // The heartbeat is what makes `updated_at` a real liveness signal: a user
    // reading one diff for 60s without moving the cursor produces no view
    // changes; without the heartbeat an agent would conclude "tab closed."
    focusTimer = setTimeout(() => { void api.setFocus(payload) }, 500)
    const heartbeat = setInterval(() => {
      if (document.visibilityState === 'visible') void api.setFocus(payload)
    }, 20_000)
    return () => {
      clearTimeout(focusTimer)
      clearInterval(heartbeat)
    }
  })

  let sseConnected = $state(true)
  let pageTitle = $state('lightjj')
  $effect(() => onSSEState((c) => {
    if (c && !untrack(() => sseConnected)) reconnects++
    sseConnected = c
  }))
  $effect(() => {
    document.title = sseConnected ? pageTitle : `⚠ ${pageTitle} — disconnected`
  })

  // Raw setTimeout escapes {#key} remount — clear on tab-switch unmount so
  // stale closures don't keep the old instance's signals alive. cancelSchedule()
  // clears the navigator-owned rAF + debounce.
  onDestroy(() => {
    destroyed = true
    clearTimeout(messageClearTimer)
    clearTimeout(evologDebounceTimer)
    nav.cancelSchedule()
  })

  // Initial loads — explicit refresh() calls. A never-fetched sync IS stale by
  // definition (op-sync's !hasApplied rule), so the eager syncs below would
  // auto-fetch one effect flush + one macrotask later anyway; calling refresh()
  // here starts the fetches synchronously (startup latency) and pre-empts that
  // deferred auto pass (the attempted/inFlight stamps make its re-check a no-op).
  // staleImmSync is deliberately absent (startFresh: created already-applied, so
  // the expensive scan never runs at mount); loadInfo is not op-id state at all
  // (repo identity can't change for a running server).
  // The routable-URL one-shot (`?change=`/`?path=`, issue #35) needs no chain
  // here: it was seeded into `pendingSelect`, which loadLog's reconciliation
  // consumes on the first APPLIED load (`?revset=` arrived as init.revsetFilter,
  // so this refresh IS the revset load).
  void logSync.refresh()
  loadInfo()
  void workspacesSync.refresh()
  void aliasesSync.refresh()
  void prsSync.refresh()
  void remotesSync.refresh()

  // --- Tab-switch state preservation ---
  // AppShell calls getState() before the {#key} remount destroys this instance.
  export function getState(): TabState {
    return {
      // Identity, not index: the backgrounded tab's log can shift before the
      // user switches back (SSE keeps flowing into the new instance).
      selectedId,
      // Mid-widen (`?change=` locate in flight) the filter temporarily holds
      // OUR locator and the slot dies with this instance — snapshot the
      // user's real revset instead so the tab doesn't come back filtered to
      // an unexplained locator.
      revsetFilter: pendingSelect && holdsOurLocator(pendingSelect) ? pendingSelect.restoreRevset! : revsetFilter,
      // Merge/doc modes are NOT preserved across tabs — half-done conflict
      // resolution or in-progress doc edit across tab-switch is a footgun.
      activeView: activeView === 'merge' || activeView === 'doc' ? 'log' : activeView,
      diffScrollTop: diffPanelRef?.getScrollTop() ?? 0,
    }
  }

  // One-shot scroll restore: after the first diff finishes loading post-mount,
  // apply the saved position. pendingScrollRestore nulls itself so subsequent
  // diffLoading cycles (nav to another revision) don't re-apply a stale scroll.
  // Gate on loadedTarget — at mount diffLoading starts false (loader initial),
  // so without this the effect would fire on an empty panel, scroll clamp to 0,
  // and consume the saved position before content arrives.
  $effect(() => {
    if (pendingScrollRestore == null || diffLoading || !diffPanelRef || !loadedTarget) return
    const v = pendingScrollRestore
    pendingScrollRestore = null
    // rAF so the diff content DOM is painted before we scroll.
    requestAnimationFrame(() => diffPanelRef?.setScrollTop(v))
  })

  // --- Tutorial / What's New ---
  // Must await config.ready so we read the disk-persisted tutorialVersion, not
  // the localStorage default (which is empty on a fresh origin/port).
  // Guard set BEFORE the async — two tab-switches before config.ready resolves
  // would otherwise both see false and both queue .then() callbacks.
  if (!welcomeCheckDone) {
    welcomeCheckDone = true
    config.ready.then(() => {
    const currentSemver = parseSemver(APP_VERSION)
    const storedVersion = config.tutorialVersion
    const storedSemver = parseSemver(storedVersion)

    if (!storedVersion) {
      openWelcome(`Welcome to lightjj v${APP_VERSION}`)
    } else if (currentSemver && storedSemver && semverMinorGt(currentSemver, storedSemver)) {
      openWelcome(`What's New in lightjj v${APP_VERSION}`, storedSemver)
    } else {
      markVersionSeen()
    }
    })
  }

  // The notes load when the dialog opens: 60K of text that few page loads show.
  // (Type-only import above; bundle.test.ts checks that they stay out of startup.)
  const welcomeNotes = createLoader(async (since: Semver | null) => {
    const { FEATURES } = await import('./lib/tutorial-content')
    if (!since) return FEATURES
    return FEATURES.filter(f => {
      const fv = parseSemver(f.version)
      return fv && semverMinorGt(fv, since)
    })
  }, undefined as TutorialFeature[] | undefined)

  /** The dialog opens at once and fills when the notes are here, so it never lands
   *  late, over what the user has begun meanwhile. `since`: only what is newer. */
  async function openWelcome(title: string, since: Semver | null = null) {
    welcomeTitle = title
    welcomeOpen = true
    welcomeNotes.reset()
    await welcomeNotes.load(since)
    if (welcomeNotes.value?.length === 0) dismissWelcome() // a release without notes
  }

  // Never lowers it: a newer lightjj sharing this config.json would show its
  // What's New again. (About opens the same dialog, so a dismissal can come
  // with a newer version stored too.)
  function markVersionSeen() {
    const stored = parseSemver(config.tutorialVersion)
    const current = parseSemver(APP_VERSION)
    if (stored && current && !semverGt(current, stored)) return
    config.tutorialVersion = APP_VERSION
  }

  function dismissWelcome() {
    welcomeOpen = false
    // Notes that couldn't load haven't been seen: the next launch shows them.
    if (welcomeNotes.value) markVersionSeen()
  }
</script>

<svelte:window onkeydown={handleKeydown} />

<div class="app">
  <div class="main-content">
    <!-- Top toolbar: replaces sidebar -->
    <div class="toolbar">
      <div class="toolbar-left">
        {#if updateInfo}
          <a class="toolbar-logo" href={updateInfo.url} target="_blank" rel="noopener" title="lightjj v{updateInfo.latest} available">
            <span class="logo-icon">
              <img src={darkMode ? '/logo.svg' : '/logo-light.svg'} alt="lightjj" width="16" height="16" />
              <span class="update-dot"></span>
            </span>
          </a>
        {:else}
          <span class="toolbar-logo" title="lightjj v{APP_VERSION}">
            <span class="logo-icon">
              <img src={darkMode ? '/logo.svg' : '/logo-light.svg'} alt="lightjj" width="16" height="16" />
            </span>
          </span>
        {/if}
        <span class="toolbar-divider"></span>
        <nav class="seg">
          <button
            class="seg-btn"
            class:active={activeView === 'log'}
            onclick={() => { if (!inlineMode) switchToLogView() }}
            disabled={inlineMode}
            title="Revision graph — main working view (1)"
          >◉ Revisions <kbd class="nav-hint">1</kbd></button>
          <button
            class="seg-btn"
            class:active={activeView === 'branches'}
            onclick={() => { if (!inlineMode) switchToBranchesView() }}
            disabled={inlineMode}
            title="Bookmarks panel — sync state at a glance (2)"
          >⑂ Branches <kbd class="nav-hint">2</kbd></button>
          <button
            class="seg-btn"
            class:active={activeView === 'merge'}
            onclick={() => { if (!inlineMode) switchToMergeView() }}
            disabled={inlineMode}
            title="Merge view — 3-pane conflict resolver (3)"
          >⧉ Merge <kbd class="nav-hint">3</kbd></button>
          {#if activeView === 'doc' && docFilePath}
            <button class="seg-btn active" onclick={closeDocView} title="Doc mode — click or Esc to close">
              ▤ {docFilePath.split('/').pop()}
            </button>
          {/if}
        </nav>
        <span class="toolbar-divider"></span>
        <!-- Drawer toggles — semantically distinct from the nav tabs above
             (they open bottom panels, not swap the right column). Active state
             reflects drawer visibility, not current view. -->
        <button
          class="toolbar-nav-btn"
          class:toolbar-nav-active={oplogOpen}
          onclick={() => { if (!inlineMode) { if (goLog()) toggleOplog() } }}
          disabled={inlineMode}
          title="Operation log — undo/restore any op (4)"
        >⟲ Oplog <kbd class="nav-hint">4</kbd></button>
        <!-- Not gated on selectedRevision — toggleEvolog already handles the
             null case (panel opens empty, populates once a revision is
             selected). Disabled-during-initial-load was confusing. -->
        <button
          class="toolbar-nav-btn"
          class:toolbar-nav-active={evologOpen}
          onclick={() => { if (!inlineMode) { if (goLog()) toggleEvolog() } }}
          disabled={inlineMode}
          title="Evolution log — how this change evolved (5)"
        >◐ Evolog <kbd class="nav-hint">5</kbd></button>
        <span class="toolbar-divider"></span>
        <button class="toolbar-search" onclick={openPalette} title="Command palette ({cmdKey}K)">
          <span class="toolbar-search-text">Search…</span>
          <kbd class="toolbar-search-kbd">{cmdKey}K</kbd>
        </button>
      </div>
      <div class="toolbar-right">
        <button
          class="btn toolbar-theme"
          onclick={toggleTheme}
          title="Toggle theme (t)"
        >
          {darkMode ? '☀' : '●'}
        </button>
      </div>
    </div>

    {@render tabBar?.()}

    <div class="workspace" bind:this={workspaceEl}>
      {#if onItsWay}
        {#key onItsWay.editor}
          <TypeAhead bind:this={typeAheadRef} {...onItsWay} oncalloff={() => unsaved.callOff()} />
        {/key}
      {/if}
      {#if activeView !== 'merge' && activeView !== 'doc'}
        <!-- Merge/doc modes hide the graph entirely — ConflictQueue + 3-pane
             MergePanel and DocView + comment-rail both need the full width.
             Branches keeps the graph (right-column sibling that references
             graph selection via the graphCommitId amber tint). -->
        <div class="revision-panel-wrapper" style="width: {config.revisionPanelWidth}px">
          <!-- Revset filter input — owned by App so programmatic revset changes
               (bookmark click, visibility toggle, smart views) are direct assignments.
               Previously lived inside RevisionGraph with 4 callback props threading
               control back up; extracted to eliminate the ownership inversion. -->
          <div class="revset-filter-bar">
            <span class="revset-icon">$</span>
            <RevsetInput
              bind:this={revsetInputRef}
              value={revsetDraft}
              placeholder={configuredLogRevset || "revset filter (press / to focus)"}
              sources={revsetSources}
              oninput={(v) => { revsetDraft = v }}
              onsubmit={userRevsetSubmit}
              onclear={clearRevsetFilter}
              onfocuschange={(f) => { revsetFocused = f }}
            />
            {#if revsetDraft || revsetFilter}
              <button class="revset-clear" onclick={clearRevsetFilter} title="Clear filter (Escape)">x</button>
            {/if}
            <button class="revset-help" onclick={() => revsetHelpOpen = !revsetHelpOpen} title="Revset help">?</button>
            {#if revsetHelpOpen}
              <div class="revset-help-popover" bind:this={revsetHelpPopoverEl}>
                {#snippet ex(revset: string)}
                  <button class="help-ex" onclick={() => applyRevsetExample(revset)}>{revset}</button>
                {/snippet}
                <p><b>Default</b>: when empty, jj uses your <code>revsets.log</code> config — typically your WIP stack + recent mutable work, <i>not</i> all history.</p>
                <p><b>Remote toggles</b>: eye icons in the Branches view (<kbd>2</kbd>) add remote bookmarks to the visible set. <i>Only applies when this box is empty or auto-set</i> — they won't override a custom query you typed.</p>
                <p><b>See everything</b>: {@render ex('all()')} or {@render ex('::')} (capped at 500)</p>
                <p class="help-examples">
                  Common: {@render ex('mine()')} · {@render ex('trunk()..@')} · {@render ex('ancestors(@, 20)')}
                </p>
                <details class="help-functions">
                  <summary>All functions and aliases</summary>
                  <div class="help-fn-list">
                    {#snippet helpFn(name: string, doc: string)}
                      <button class="help-fn" title="Insert into the filter" onclick={() => insertRevset(name)}>
                        <span class="help-fn-sig">{name}</span> <span class="help-fn-doc">{doc}</span>
                      </button>
                    {/snippet}
                    {#each REVSET_FUNCTIONS as f (f.name)}{@render helpFn(`${f.name}(${f.sig})`, f.doc)}{/each}
                    {#each revsetSymbols.value.aliases as a (a.name)}{@render helpFn(a.name, aliasDoc(a))}{/each}
                  </div>
                </details>
                <p>Suggestions appear as you type; <kbd>↓</kbd> or <kbd>Ctrl</kbd>+<kbd>Space</kbd> lists everything. <a href="https://docs.jj-vcs.dev/latest/revsets/" target="_blank" rel="noopener">Revset reference ↗</a></p>
              </div>
            {/if}
          </div>
          <!-- Smart-view preset chips. Same mechanism as the (?) popover's
               examples — direct revsetFilter assignment + submit. No when()
               gates: Conflicts/Divergent always render; clicking on a clean
               repo → empty graph is self-explanatory. A gate reading
               `revisions.some(conflicted)` would see only what's LOADED
               (circularly hides the chip that would find them). -->
          <div class="preset-chips">
            {#snippet chip(revset: string, label: string, desc: string, count?: number)}
              {@const active = revsetFilter === revset}
              <!-- Active chip → toggle off. Re-applying the same revset would
                   fire handleRevsetSubmit → diff.reset + clearChecks + reload,
                   wiping nav position for a no-op. -->
              <!-- title: human description first, raw revset second (\n is the
                   only multiline native tooltips support) — the description is
                   what most users need; the revset is for learning the syntax. -->
              <button
                class="preset-chip"
                class:active={active}
                onclick={() => applyRevsetExample(active ? '' : revset)}
                title={`${desc}\n${revset}`}
              >{label}{#if count !== undefined} <span class="chip-count">{count}</span>{/if}</button>
            {/snippet}
            {#each STATIC_PRESETS as p (p.key)}
              {@render chip(p.revset, p.label, p.desc)}
            {/each}
            {#if myPullRequests.length > 0}
              {@render chip(prsRevset, 'PRs', prsChipDesc, myPullRequests.length)}
            {/if}
          </div>
          <RevisionGraph
            bind:this={revisionGraphRef}
            {revisions}
            {selectedIndex}
            {checkedRevisions}
            {loading}
            {mutating}
            {viewLabel}
            {lastCheckedIndex}
            onselect={diffFrozen || activeView !== 'log' ? selectRevisionCursorOnly : selectRevision}
            ontogglecheck={toggleCheck}
            onrangecheck={rangeCheck}
            oncontextmenu={openRevisionContextMenu}
            onresolvedivergence={openDivergence}
            onnewfromchecked={handleNewFromChecked}
            onabandonchecked={handleAbandonChecked}
            onclearchecks={clearChecksAndReload}
            onbookmarkclick={openBookmarkModal}
            onbookmarkcontextmenu={openRevisionBookmarkContextMenu}
            onworkspaceclick={openWorkspaceTab}
            onworkspacecontextmenu={openWorkspaceContextMenu}
            {currentWorkspace}
            {rebase}
            {squash}
            {split}
            {megamerge}
            theme={config.theme}
            themeEpoch={ghosttyThemes.length}
            {prByBookmark}
            {impliedCommitIds}
            remoteVisibility={repoVisibility}
          />
        </div>

        <!-- svelte-ignore a11y_no_static_element_interactions -->
        <div class="panel-divider" class:divider-active={draggingDivider} onmousedown={startDividerDrag}></div>
      {/if}

        {#if activeView === 'branches'}
          <!-- Branches view: graph stays visible on the left so clicking a
               bookmark shows its position immediately. jumpToBookmark updates
               selectedIndex without switching view. -->
          <BookmarksPanel
            bind:this={bookmarksPanelRef}
            bookmarks={bookmarksPanel.value}
            loading={bookmarksPanel.loading}
            error={bookmarksPanel.error}
            {defaultRemote}
            {allRemotes}
            remoteVisibility={repoVisibility}
            {prByBookmark}
            graphCommitId={selectedRevision?.commit.commit_id}
            onjump={jumpToBookmark}
            onexecute={handleBookmarkOp}
            onrefresh={() => bookmarksSync.refresh()}
            onclose={switchToLogView}
            onvisibilitychange={onVisibilityChange}
            oncontextmenu={showBookmarkContextMenu}
            ontrackmenu={showTrackMenu}
          />
        {:else if activeView === 'merge'}
          <div class="merge-mode-layout">
            <ConflictQueue
              bind:this={conflictQueueRef}
              entries={merge.queue}
              loading={merge.queueLoading}
              resolved={merge.resolved}
              current={merge.current}
              onselect={(item) => {
                const cur = merge.current
                if (cur?.commitId === item.commitId && cur.path === item.path) return
                if (unsaved.confirmDiscard('selection')) merge.selectFile(item)
              }}
              oncontextmenu={showContextMenu}
              onopenfile={editorConfigured ? handleOpenFile : undefined}
            />
            {#if merge.sides && merge.current}
              {#key `${merge.current.commitId}:${merge.current.path}`}
                <!-- No :catch — chunks are //go:embed'd in the binary, served
                     same-origin. The only failure is server-down = whole UI dead. -->
                {#await import('./lib/MergePanel.svelte') then { default: MergePanel }}
                  <MergePanel
                    sides={merge.sides}
                    filePath={merge.current.path}
                    busy={merge.busy}
                    onsave={merge.save}
                    oncancel={() => switchToLogView()}
                  />
                {/await}
              {/key}
            {:else if merge.current && merge.busy}
              <div class="merge-mode-empty">Loading conflict…</div>
            {:else if merge.current}
              <!-- bug_049: sides null + not busy = reconstructSides returned null.
                   Inner <div> because .merge-mode-empty is display:flex (centering) —
                   inline text + <br> + <code> get flex-item-ified and reorder. -->
              <div class="merge-mode-empty">
                <div>
                  <code>{merge.current.path}</code>
                  {#if merge.current.sides > 2}
                    <p><strong>{merge.current.sides}-way conflict</strong> — the 3-pane editor only handles 2-sided conflicts.</p>
                    <p>This usually means an unresolved 2-way conflict earlier in the stack propagated here. Resolve it at the <em>earliest</em> conflicted commit — descendants often auto-resolve.</p>
                  {:else}
                    <p><strong>Unsupported marker format</strong> — this 2-sided conflict uses git-style markers (<code>=======</code>) rather than jj's native format.</p>
                  {/if}
                  <p>Alternatively: edit the file directly, or use <code>jj resolve</code>.</p>
                </div>
              </div>
            {:else}
              <div class="merge-mode-empty">Select a conflict from the queue.</div>
            {/if}
          </div>
        {:else if activeView === 'doc' && docSession && docFilePath}
          <div class="doc-mode-layout">
            <div class="doc-mode-header panel-header">
              <span class="doc-mode-path truncate" title={docFilePath}>{docFilePath}{#if docSession.dirty}<span class="doc-dirty"> ●</span>{/if}</span>
              {#if docSession.boundChangeId}
                <!-- Doc mode reads and saves the working copy, whichever revision's Doc
                     button opened it: say which change that is. -->
                <span class="doc-mode-change" title="The working copy's version of this file, read from change {docSession.boundChangeId}{docSession.boundDivergent ? ' (one copy of it: the change is divergent). Saves go into that copy only.' : '. Saves go into that change only.'}">saves to {docSession.boundChangeId}</span>
              {/if}
              <div class="seg">
                <button class="seg-btn" class:active={!docEditable} onclick={() => docEditable = false}>View</button>
                <button class="seg-btn" class:active={docEditable} onclick={() => docEditable = true}>Edit</button>
              </div>
              <div class="doc-mode-actions">
                {#if docSession.busy}<span class="placeholder-text">Loading…</span>{/if}
                <button class="btn btn-sm" onclick={() => void docSession?.refreshComments()} title="Refresh comments now (auto-polls every 4s)">↻</button>
                <button class="btn btn-sm" onclick={() => docAgentPopover = !docAgentPopover} title="Agent API hint for this file">
                  Agent hint
                </button>
                <button class="btn btn-sm" disabled={!docSession.dirty || docSession.saving} onclick={handleDocCommit} title="Save to working copy (⌘S)">
                  {docSession.saving ? 'Saving…' : 'Save'}
                </button>
                <button class="close-btn" onclick={closeDocView} title="Close (Esc)">×</button>
              </div>
            </div>
            {#if docAgentPopover}
              <div class="doc-banner doc-agent-popover">
                <div>
                  <div>Paste into your agent:</div>
                  <code class="doc-agent-url">{docAgentHint.url}</code>
                  {#if docAgentHint.remote}
                    <div class="placeholder-text">Remote agent? Forward the port from this machine first:</div>
                    <code class="doc-agent-url">{docAgentHint.remote}</code>
                  {/if}
                </div>
                <button class="btn btn-sm btn-primary" onclick={() => {
                  navigator.clipboard.writeText(docAgentHint.url)
                  setMessage({ kind: 'success', text: 'Agent hint copied' })
                  docAgentPopover = false
                }}>Copy</button>
              </div>
            {/if}
            {#if docStale}
              <div class="doc-banner">
                File changed on disk since you opened it.
                <button class="btn btn-sm" onclick={handleDocReload}>Reload from disk</button>
                <button class="btn btn-sm btn-danger" onclick={handleDocOverwrite}>Overwrite anyway</button>
                <span class="placeholder-text">Overwriting is recoverable via <code>jj evolog</code>.</span>
              </div>
            {:else if docSession.normalizationDiff && !docSession.dirty}
              <div class="doc-banner">
                Formatting will be normalized on first save (list markers, escaping — no content change).
                <button class="btn btn-sm" onclick={() => { docEditable = true }}>Edit anyway</button>
              </div>
            {/if}
            {#key docFilePath}
              {#await Promise.all([import('./lib/DocView.svelte'), import('./lib/DocCommentRail.svelte')]) then [{ default: DocView }, { default: DocCommentRail }]}
                <div class="doc-mode-body">
                  <DocView
                    bind:this={docViewRef}
                    session={docSession}
                    editable={docEditable}
                    focusedComment={docFocusedComment}
                    onsave={handleDocCommit}
                    onaddcomment={(from, to, x, y) => {
                      if (!cancelDocComment()) return
                      docSession?.setCommentRange(from, to)
                      docCommentDraft = { x, y }
                      docCommentDraftBody = ''
                    }}
                  />
                  <DocCommentRail
                    bind:this={docRailRef}
                    session={docSession}
                    vis={commentVis}
                    onhover={(id) => docFocusedComment = id}
                    onjump={(pos) => docViewRef?.scrollTo(pos)}
                    onaccept={(id) => {
                      const spec = docSession?.acceptSuggestion(id)
                      if (!spec) return
                      docViewRef?.applyReplace(spec.from, spec.to, spec.replacement)
                      void docSession?.resolveComment(id, 'addressed')
                    }}
                  />
                </div>
              {/await}
            {/key}
            {#if docCommentDraft}
              <div
                class="doc-comment-bubble"
                style:left="{Math.min(docCommentDraft.x, window.innerWidth - 350)}px"
                style:top="{docCommentDraft.y + 6}px"
              >
                <textarea
                  bind:this={docCommentDraftEl}
                  bind:value={docCommentDraftBody}
                  class="modal-input"
                  rows="3"
                  placeholder="Comment… (⌘Enter to add)"
                  onkeydown={(e) => {
                    e.stopPropagation()
                    if (e.key === 'Escape') cancelDocComment()
                    else if (e.key === 'Enter' && (e.metaKey || e.ctrlKey)) { e.preventDefault(); submitDocComment() }
                  }}
                ></textarea>
                <div class="doc-comment-bubble-actions">
                  <button class="btn" onclick={cancelDocComment}>Cancel</button>
                  {#if !docSession.commentRange}<span class="placeholder-text">The selected text was deleted.</span>{/if}
                  <button class="btn btn-primary" disabled={!docCommentDraftBody.trim() || !docSession.commentRange} onclick={submitDocComment}>Add</button>
                </div>
              </div>
            {/if}
          </div>
        {:else if divergence.active}
          <!-- {#key} enforces what DivergencePanel assumes: changeId never
               changes in-place. createDivergenceMode.enter() doesn't guard
               against re-entry; the key does. Fresh mount = no stale-promise
               races, no gen counter needed in the version-load path. Reload is
               a fresh mount too: it drops an open confirm with its plan. -->
          {#key `${divergence.changeId} ${divergenceReloads}`}
            <DivergencePanel
              bind:this={divergencePanelRef}
              changeId={divergence.changeId}
              onkeep={plan => runDivergenceResolution(() => executeKeepPlan(plan))}
              onsplit={id => runDivergenceResolution(() => splitIdentity(id))}
              onsquash={(from, into) => runDivergenceResolution(() => squashDivergent(from, into))}
              onabandon={id => runDivergenceResolution(() => abandonMutable(id))}
              onclose={() => divergence.cancel()}
              opId={currentOpId}
              graphStale={logSync.stale && (!log.error || revisions.length > 0) /* a rejected revset leaves no rows */}
              onreload={() => { divergenceReloads++; void logSync.refresh() }}
            />
          {/key}
        {:else}
          <DiffPanel
            bind:this={diffPanelRef}
            {diffContent}
            {changedFiles}
            diffTarget={loadedTarget}
            {diffPending}
            {diffLoading}
            {diffContentKey}
            bind:splitView={() => config.splitView, (v) => config.splitView = v}
            vis={commentVis}
            fileSelectionMode={squash.active ? 'squash' : (split.active && !split.review) ? 'split' : false}
            selectionFiles={squash.active ? squashFiles : undefined}
            pulledInCount={impliedCommitIds.size}
            pulledInFailed={nav.pulledInFailed}
            {hunkReview}
            selectedFiles={fileSel.set}
            ontogglefile={fileSel.toggle}
            onfilesaved={async () => { await logSync.refresh() }}
            onjjmutation={withMutation}
            onrevisionchanged={(e) => showChangedUnderneathError(e)}
            onleftbehind={setMessage}
            movesOn={held !== null && (held.then !== null || heldIsGone)}
            oncontextmenu={diffMenu}
            onopenfile={editorConfigured ? handleOpenFile : undefined}
            onfilehistory={(p) => openFileHistory(p)}
            onopendoc={switchToDocView}
            covered={anyModalOpen}
          >
            {#snippet header()}
              <!-- {#key} resets RevisionHeader local state (descExpanded) on nav.
                   Replaces the manual previous-value reset effect that Svelte
                   5.50+ flags as state_referenced_locally.
                   Guard: loadedTarget.kind==='single' renders this, but
                   headerRevision can be null (the cursor when a custom revset
                   excludes @ → workingCopyIndex=-1). Key on loadedTarget.changeId
                   (what's actually displayed) so the remount tracks the DIFF,
                   not the cursor. `locked`: no operation starts from the header
                   while an inline mode is open, as from the row menu. -->
              {#if headerRevision}
              {#key loadedTarget?.kind === 'single' ? loadedTarget.changeId : ''}
              <RevisionHeader
                revision={headerRevision}
                locked={inlineMode || heldIsGone /* nothing to act on */}
                {fullDescription}
                descEdit={descEditVisible}
                {prByBookmark}
                onstartdescribe={startDescriptionEdit}
                ondescribe={descEdit?.kind === 'commit' ? executeCommit : handleDescribe}
                oncanceldescribe={cancelDescEdit}
                ondraftchange={(v) => { if (descEdit) { descEdit.draft = v; descEdit.focus = true } }}
                onbookmarkclick={openBookmarkModal}
                onresolveDivergence={() => { if (headerRevision) openDivergence(headerRevision.commit.change_id) }}
                oneditparents={() => enterMegamergeMode()}
                onbrowsefiles={openFileTree}
              />
              {/key}
              {/if}
            {/snippet}
          </DiffPanel>
        {/if}
      </div>

      {#if activeView === 'log' && evologOpen}
        <!-- svelte-ignore a11y_no_static_element_interactions -->
        <div
          class="evolog-divider"
          class:dragging={draggingEvologDivider}
          onmousedown={startEvologDividerDrag}
        ></div>
        {#key evolog.value.id}
          <EvologPanel
            entries={evolog.value.entries}
            loading={evologLoading}
            selectedRevision={evologRevision}
            height={config.evologPanelHeight}
            onrefresh={() => { if (selectedRevision) void evolog.load(effectiveId(selectedRevision.commit)) }}
            onclose={() => { evologOpen = false }}
            onrestoreversion={handleRestoreVersion}
            oncontextmenu={evologMenu}
          />
        {/key}
      {/if}

      {#if activeView === 'log' && oplogOpen}
        <OplogPanel
          entries={oplogEntries}
          loading={oplogLoading}
          error={oplog.error}
          onrefresh={() => oplogSync.refresh()}
          onclose={() => { oplogOpen = false }}
          onopundo={handleOpUndo}
          onoprestore={handleOpRestore}
          oncontextmenu={showContextMenu}
        />
      {/if}

    <StatusBar
      {statusText}
      {rebase}
      {squash}
      {squashFileCount}
      {split}
      {splitFileCount}
      {megamerge}
      onCancel={aliasInStatus?.id ? cancelAlias : undefined}
      cancelling={aliasInStatus?.cancelling}
    />
  </div>

  <div class="message-bars">
    {@render shellBar?.()}
    {#if displayMessage}
      <MessageBar message={displayMessage} expanded={messageExpanded}
        onDismiss={dismissMessage}
        onExpandToggle={() => messageExpanded = !messageExpanded}
      />
    {/if}
  </div>

  <CommandPalette bind:open={paletteOpen} {commands} />

  {#if contextMenu}
    <ContextMenu
      items={contextMenu.items}
      x={contextMenu.x}
      y={contextMenu.y}
      bind:open={() => true, (v) => { if (!v) contextMenu = null }}
    />
  {/if}

  <GitModal
    bind:open={gitModalOpen}
    currentRevisionId={dialogRow && !dialogRow.commit.hidden ? effectiveId(dialogRow.commit) : null}
    currentBookmarks={dialogRow?.bookmarks?.map(b => b.name) ?? []}
    onexecute={(type, flags) => handleGitOp(type, flags, wcOnOpen)}
  />

  <BookmarkInput
    bind:open={bookmarkInputOpen}
    onsave={handleBookmarkSet}
  />

  <DestinationInput
    bind:open={destInputOpen}
    verb={activeInlineMode ? destinationVerb[activeInlineMode.kind]() : ''}
    onsubmit={(dest, label) => { if (activeInlineMode) executeInlineMode[activeInlineMode.kind](dest, label) }}
  />

  <BookmarkModal
    bind:open={bookmarkModalOpen}
    currentCommitId={dialogRow?.commit.commit_id ?? null}
    filterBookmark={bookmarkModalFilter}
    logOrder={revisions.map((r) => r.commit.commit_id)}
    onexecute={handleBookmarkOp}
    ontrackmenu={showTrackMenu}
  />

  {#if welcomeOpen}
    <WelcomeModal version={APP_VERSION} features={welcomeNotes.value} failed={!!welcomeNotes.error} title={welcomeTitle} onclose={dismissWelcome} />
  {/if}

  <ConfigModal
    bind:this={configModalRef}
    open={configModalOpen}
    onclose={() => configModalOpen = false}
    onerror={(e) => setMessage(errorMessage(e))}
  />


  {#if fileHistoryPath}
    <div class="file-history-overlay">
      {#key fileHistoryPath}
        <FileHistoryPanel
          bind:this={fileHistoryRef}
          path={fileHistoryPath}
          initialPin={fileHistoryPin}
          onclose={() => { fileHistoryPath = null; fileHistoryPin = null }}
        />
      {/key}
    </div>
  {/if}

  {#if fileTree}
    <div class="file-history-overlay">
      {#key fileTree.commitId}
        <FileTreePanel
          bind:this={fileTreeRef}
          commitId={fileTree.commitId}
          changeId={fileTree.changeId}
          isWorkingCopy={fileTree.isWorkingCopy}
          onclose={() => { fileTree = null }}
          onfilehistory={(p) => { const from = fileTree; fileTree = null; openFileHistory(p, from) }}
          onopenfile={editorConfigured ? handleOpenFile : undefined}
        />
      {/key}
    </div>
  {/if}
</div>

<style>
  /* --- Layout --- */
  .app {
    display: flex;
    flex-direction: column;
    height: 100vh;
    overflow: hidden;
  }

  /* Fixed overlay above StatusBar (24px): no layout shift when a bar comes or goes. */
  .message-bars {
    position: fixed;
    bottom: 24px;
    left: 0;
    right: 0;
    z-index: 50;
  }

  .main-content {
    display: flex;
    flex-direction: column;
    flex: 1;
    overflow: hidden;
    min-width: 0;
  }

  .workspace {
    position: relative; /* anchor for TypeAhead */
    display: flex;
    flex: 1;
    overflow: hidden;
    /* WORKSPACE_MIN_H. With the bottom drawers flex-shrinkable (EvologPanel,
       OplogPanel), a persisted evologPanelHeight taller than a since-shrunk
       window squeezes the drawers instead of pushing the StatusBar (and the
       Oplog drawer) off the bottom of the overflow:hidden column. */
    min-height: 120px;
  }

  .revision-panel-wrapper {
    flex-shrink: 0;
    min-width: 280px;
    max-width: 600px;
    display: flex;
    flex-direction: column;
    overflow: hidden;
  }

  /* --- Revset filter --- */
  .revset-filter-bar {
    display: flex;
    align-items: center;
    gap: 6px;
    padding: 4px 8px;
    background: var(--mantle);
    border-bottom: 1px solid var(--surface0);
    flex-shrink: 0;
    position: relative; /* anchor for help popover */
  }

  .revset-icon {
    color: var(--text-faint);
    font-size: var(--fs-md);
    font-weight: 700;
    flex-shrink: 0;
  }

  .preset-chips {
    display: flex;
    gap: 4px;
    flex-wrap: wrap;
    padding: 0 8px 4px;
    background: var(--mantle);
    border-bottom: 1px solid var(--surface0);
    flex-shrink: 0;
  }
  .preset-chip {
    font-family: inherit;
    font-size: var(--fs-sm);
    padding: 2px 8px;
    border-radius: 3px;
    background: var(--surface0);
    color: var(--subtext0);
    border: 1px solid transparent;
    cursor: pointer;
    transition: all var(--anim-duration) var(--anim-ease);
  }
  .preset-chip:hover { background: var(--surface1); color: var(--text); }
  .preset-chip.active { border-color: var(--amber); color: var(--amber); background: var(--surface0); }
  .chip-count { opacity: 0.6; margin-left: 2px; }

  .revset-clear {
    background: transparent;
    border: none;
    color: var(--text-faint);
    cursor: pointer;
    font-family: inherit;
    font-size: var(--fs-lg);
    padding: 0 4px;
    line-height: 1;
    flex-shrink: 0;
  }

  .revset-clear:hover {
    color: var(--red);
  }

  .revset-help {
    background: transparent;
    border: 1px solid var(--surface1);
    border-radius: 50%;
    width: 16px;
    height: 16px;
    padding: 0;
    color: var(--overlay0);
    cursor: pointer;
    font-family: inherit;
    font-size: var(--fs-xs);
    font-weight: 600;
    line-height: 14px;
    flex-shrink: 0;
  }
  .revset-help:hover { color: var(--subtext0); border-color: var(--surface2); }

  .revset-help-popover {
    position: absolute;
    top: 100%;
    right: 4px;
    margin-top: 4px;
    width: 320px;
    padding: 12px 14px;
    background: var(--mantle);
    border: 1px solid var(--surface1);
    border-radius: 6px;
    box-shadow: 0 4px 16px rgba(0,0,0,0.25);
    z-index: 10;
    font-size: var(--fs-md);
    line-height: 1.5;
  }
  .revset-help-popover { max-height: 75vh; overflow-y: auto; }
  .revset-help-popover a { color: var(--amber); }
  .revset-help-popover p { margin: 0 0 8px; }
  .revset-help-popover p:last-child { margin: 0; }
  .revset-help-popover :is(code, kbd, .help-ex) {
    font-family: var(--font-mono);
    border-radius: 3px;
  }
  .revset-help-popover code {
    font-size: var(--fs-sm);
    background: var(--surface0);
    padding: 1px 4px;
  }
  .help-ex {
    font-size: var(--fs-sm);
    background: var(--surface0);
    color: var(--text);
    border: 1px solid var(--surface1);
    padding: 1px 5px;
    cursor: pointer;
  }
  .help-ex:hover {
    background: var(--bg-selected);
    border-color: var(--amber);
    color: var(--amber);
  }
  .revset-help-popover kbd {
    font-size: var(--fs-xs);
    border: 1px solid var(--surface1);
    padding: 0 3px;
  }
  .help-functions { margin-bottom: 8px; }
  .help-functions summary { cursor: pointer; }
  .help-fn-list { max-height: 260px; overflow-y: auto; margin-top: 4px; border: 1px solid var(--surface0); border-radius: 3px; }
  .help-fn {
    display: block;
    width: 100%;
    padding: 2px 6px;
    background: transparent;
    border: none;
    text-align: left;
    cursor: pointer;
    font-family: inherit;
    font-size: var(--fs-sm);
    color: var(--text);
  }
  .help-fn:hover { background: var(--bg-selected); }
  .help-fn-sig { font-family: var(--font-mono); }
  .help-fn-doc { color: var(--text-faint); }
  .help-examples { color: var(--subtext0); font-size: var(--fs-sm); }

  .panel-divider {
    width: 4px;
    flex-shrink: 0;
    cursor: col-resize;
    position: relative;
    z-index: 1;
  }

  .panel-divider::after {
    content: '';
    position: absolute;
    top: 0;
    bottom: 0;
    left: 1px;
    width: 1px;
    background: transparent;
    transition: background var(--anim-duration) var(--anim-ease);
  }

  .panel-divider:hover::after,
  .panel-divider.divider-active::after {
    background: var(--surface2);
  }

  .evolog-divider {
    height: 4px;
    flex-shrink: 0;
    cursor: row-resize;
    position: relative;
    z-index: 1;
  }

  .evolog-divider::after {
    content: '';
    position: absolute;
    left: 0;
    right: 0;
    top: 1px;
    height: 1px;
    background: transparent;
    transition: background var(--anim-duration) var(--anim-ease);
  }

  .evolog-divider:hover::after,
  .evolog-divider.dragging::after {
    background: var(--surface2);
  }

  /* --- Toolbar (replaces sidebar) --- */
  .toolbar {
    display: flex;
    align-items: center;
    justify-content: space-between;
    height: 34px;
    padding: 0 10px;
    background: var(--crust);
    border-bottom: 1px solid var(--surface1);
    flex-shrink: 0;
    user-select: none;
    gap: 8px;
  }

  .toolbar-left {
    display: flex;
    align-items: center;
    gap: 8px;
    min-width: 0;
    flex: 1;
  }

  .toolbar-right {
    display: flex;
    align-items: center;
    gap: 8px;
    flex-shrink: 0;
  }

  .toolbar-logo {
    display: flex;
    align-items: center;
    gap: 6px;
    text-decoration: none;
  }

  .logo-icon {
    position: relative;
    display: flex;
    overflow: visible;
  }

  .update-dot {
    position: absolute;
    top: -3px;
    right: -4px;
    width: 9px;
    height: 9px;
    border-radius: 50%;
    background: var(--red);
    border: 1.5px solid var(--crust);
    box-shadow: 0 0 0 1px color-mix(in srgb, var(--red) 30%, transparent);
    z-index: 1;
    pointer-events: none;
  }

  .toolbar-divider {
    width: 1px;
    height: 14px;
    background: var(--surface1);
  }

  .toolbar-theme {
    border: none;
    font-size: var(--font-size);
    padding: 3px 6px;
  }

  .toolbar-nav-btn {
    padding: 3px 8px;
    background: transparent;
    border: none;
    border-radius: 4px;
    color: var(--subtext0);
    font-family: inherit;
    font-size: var(--fs-sm);
    cursor: pointer;
    line-height: 1.4;
    white-space: nowrap;
  }

  .toolbar-nav-btn:hover:not(.toolbar-nav-active) {
    background: var(--bg-hover);
    color: var(--text);
  }

  .toolbar-nav-active {
    color: var(--amber);
    font-weight: 600;
  }

  /* Toolbar kbd hints use the global .nav-hint base; this just adds the
     active-amber tint. Keeps the kbd styling single-source. */
  .toolbar-nav-active .nav-hint {
    color: var(--amber);
    border-color: color-mix(in srgb, var(--amber) 30%, transparent);
  }

  .toolbar-search {
    display: flex;
    align-items: center;
    gap: 6px;
    padding: 3px 8px;
    background: var(--surface0);
    border: none;
    border-radius: 4px;
    color: var(--text-faint);
    font-family: inherit;
    font-size: var(--fs-sm);
    cursor: pointer;
  }

  .toolbar-search:hover {
    color: var(--subtext0);
  }

  .toolbar-search-kbd {
    font-family: var(--font-mono);
    font-size: var(--fs-2xs);
    color: var(--text-faint);
    background: none;
    border: 1px solid var(--surface1);
    padding: 0 4px;
    border-radius: 3px;
  }

  .merge-mode-layout,
  .doc-mode-layout {
    display: flex;
    flex: 1;
    min-width: 0;
    height: 100%;
    overflow: hidden;
  }
  .doc-mode-layout {
    flex-direction: column;
  }
  .doc-mode-body {
    display: flex;
    flex: 1;
    min-height: 0;
    overflow: hidden;
  }
  .doc-mode-body > :global(:first-child) {
    flex: 1;
    min-width: 0;
    overflow: auto;
  }
  .doc-mode-header {
    gap: 12px;
  }
  .doc-mode-path {
    font-family: var(--font-mono);
    font-size: var(--fs-sm);
    color: var(--subtext1);
    min-width: 0;
  }
  .doc-mode-change {
    font-family: var(--font-mono);
    font-size: var(--fs-xs);
    color: var(--text-faint);
    white-space: nowrap;
  }
  .doc-mode-actions {
    margin-left: auto;
    display: flex;
    align-items: center;
    gap: 6px;
  }
  .doc-agent-popover {
    align-items: flex-start;
  }
  .doc-agent-popover > div {
    flex: 1;
    min-width: 0;
    display: flex;
    flex-direction: column;
    gap: 4px;
  }
  .doc-agent-url {
    display: block;
    font-family: var(--font-mono);
    font-size: var(--fs-xs);
    word-break: break-all;
    background: var(--surface0);
    padding: 4px 6px;
    border-radius: 4px;
  }
  .doc-dirty {
    color: var(--amber);
    margin-left: 4px;
  }
  .doc-banner {
    display: flex;
    align-items: center;
    gap: 8px;
    padding: 6px 12px;
    background: var(--bg-warning);
    border-bottom: 1px solid var(--surface1);
    font-size: var(--fs-sm);
  }
  .doc-comment-bubble {
    position: fixed;
    z-index: 91;
    width: 340px;
    background: var(--mantle);
    border: 1px solid var(--surface1);
    border-radius: 6px;
    box-shadow: var(--shadow-heavy);
    padding: 8px;
  }
  .doc-comment-bubble textarea { width: 100%; resize: vertical; }
  .doc-comment-bubble-actions { display: flex; justify-content: flex-end; gap: 6px; margin-top: 6px; }
  .merge-mode-layout > :global(.merge-panel) {
    flex: 1;
    min-width: 0;
  }
  .merge-mode-empty {
    flex: 1;
    display: flex;
    align-items: center;
    justify-content: center;
    color: var(--subtext0);
  }

  .file-history-overlay {
    position: fixed;
    inset: 0;
    background: var(--base);
    z-index: 20;
    display: flex;
  }

</style>
