<script lang="ts">
  import { SvelteMap } from 'svelte/reactivity'
  import App, { type TabState } from './App.svelte'
  import TabBar from './lib/TabBar.svelte'
  import MessageBar, { errorMessage, SUCCESS_CLEAR_MS, type Message } from './lib/MessageBar.svelte'
  import ContextMenu, { type ContextMenuItem } from './lib/ContextMenu.svelte'
  import {
    setActiveTab, listTabs, openTab, closeTab, onTabsChanged, adoptRun, onRestartRefused, servedRun, trackUserInput,
    workspacesForTab, workspaceAddForTab, workspaceUpdateStaleForTab, updateStaleWorkspaceForTab,
    type TabInfo, type WorkspacesResponse,
  } from './lib/api'
  import { LAUNCH_TAB_ID, groupTabs, isClosableTab, renumberedTabs, tabGroupKey, tabWhere, type TabGroup } from './lib/tab-groups'
  import { workspaceSectionItems, tabMenuItems, type WorkspaceSectionOpts } from './lib/workspace-menu'
  import { planRecoverAll, recoverAllMessage } from './lib/workspace-recovery'
  import { parseUrlIntent, stripUrlIntent } from './lib/url-intent'
  import { aliasRunIn } from './lib/alias-runs.svelte'
  import { guardStrayKeys, isTextField } from './lib/keyboard-gate'


  let tabs: TabInfo[] = $state([])
  let activeTabId: string = $state(LAUNCH_TAB_ID)
  // What an operation said after a tab switch destroyed the App that ran it
  // (App's onLeftBehind): its own bar went with it. Said here, with where it
  // ran, since the page shows another tab now. A late warning or error is for
  // the user to read, so only its dismissal clears it: it never replaces a
  // warning or error up in this bar (a restart warning, an Update-all failure,
  // an earlier late one) but waits in line, a shell action's opening clear
  // leaves it up, and the shell's own message that replaces it puts it back at
  // the head of the line. A late success, stale by then, is dropped rather than
  // replace a warning or error.
  const waiting: Message[] = []
  let shellLate = false // shellMessage is a late warning or error
  // Mounts whose tab the page had no list for yet (the launch tab's first
  // page): the next list names its workspace, unless it is from a new server
  // run, in which the id may name another one. Emptied by every list.
  const unplaced: ((list: TabInfo[]) => void)[] = []
  function leftBehindFrom(id: string): (m: Message) => void {
    let where = tabs.find(t => t.id === id)?.path
    if (where === undefined) unplaced.push(list => { where = list.find(t => t.id === id)?.path })
    return m => {
      const late = where === undefined ? m : { ...m, text: `In ${where}: ${m.text}` }
      if (shellMessage && shellMessage.kind !== 'success') {
        if (late.kind !== 'success') waiting.push(late)
      } else showShellMessage(late, late.kind !== 'success')
    }
  }
  let shellMessage: Message | null = $state(null)
  // Same policy as App's setMessage: a success clears itself after
  // SUCCESS_CLEAR_MS.
  let shellMessageTimer: ReturnType<typeof setTimeout> | undefined
  let shellExpanded = $state(false)
  /** The shell's own message, or null to clear it (a late one stays: above). */
  function setShellMessage(m: Message | null) {
    if (shellLate) {
      if (m === null) return
      waiting.unshift(shellMessage!)
    }
    showShellMessage(m, false)
  }
  /** Show `m`, or with null the next late one in line. */
  function showShellMessage(m: Message | null, late: boolean) {
    clearTimeout(shellMessageTimer)
    const next = m ?? waiting.shift() ?? null
    shellLate = m ? late : next !== null
    shellMessage = next
    shellExpanded = false
    if (next?.kind === 'success') shellMessageTimer = setTimeout(() => { if (!shellExpanded) showShellMessage(null, false) }, SUCCESS_CLEAR_MS)
  }

  let appRef: ReturnType<typeof App> | undefined = $state(undefined)

  // Per-tab UI state snapshots. Captured before {#key} destroys the old App
  // instance; fed into the new one as initialState. The {#key} remount is
  // load-bearing (SSE lifecycle, onStale wiring) — this just threads cursor
  // position + scroll through it.
  const tabState = new Map<string, TabState>()

  // Routable URL (issue #35): `/?change=<id>[&revset=<r>][&path=<f>]` — e.g. an
  // agent handing the user a link to the change it made. Parsed ONCE at boot
  // and applied only to the launch tab's first App mount, via the same
  // initialState channel as tab-switch restore: `revset` seeds revsetFilter (so
  // the very first loadLog already uses it — no double load); `change`/`path`
  // ride as the one-shot selectRef/selectPath (App owns select → widen-once →
  // warn). Stripped from the address bar right away — the intent now lives in
  // tabState, and a browser refresh should return to the base URL rather than
  // re-apply stale intent (stripping here, not after App finishes applying,
  // also covers a first load that never succeeds).
  const urlIntent = parseUrlIntent(location.search)
  if (urlIntent) {
    tabState.set(LAUNCH_TAB_ID, {
      selectedId: null,
      revsetFilter: urlIntent.revset ?? '',
      activeView: 'log',
      diffScrollTop: 0,
      selectRef: urlIntent.change,
      selectPath: urlIntent.path,
    })
    history.replaceState(history.state, '', location.pathname + stripUrlIntent(location.search) + location.hash)
  }

  // basePath defaults to '/tab/0' in api.ts, so App can mount immediately
  // without waiting for listTabs. The tab list populates asynchronously.
  // Generation-guarded: GET /tabs runs subprocesses on first call per tab, so
  // an early refetch can land after a later handleOpen's local append and
  // clobber it with a snapshot taken before the new tab existed backend-side.
  // The page's requests carry the run that served it from the first one (the
  // server writes its token into the page), so a page whose first list never
  // arrives is still refused by a later run.
  adoptRun(servedRun(), new Map())
  let tabsGen = 0
  function refetchTabs() {
    const gen = ++tabsGen
    listTabs().then(l => { if (gen === tabsGen) applyTabs(l.tabs, l.run) }).catch(() => {})
  }
  refetchTabs()

  // The App is keyed on a mount counter, not on activeTabId: when the user keeps
  // unsaved work through a follow (followActiveTab), the page stops acting on any
  // tab while the App, and the work, stays mounted.
  let mountGen = $state(0)

  // An action the user took was refused because lightjj restarted (api.ts): the
  // follow that the refusal brings says so, since a remount takes the App's own
  // error message with it — that it didn't run, or, when an earlier step of it
  // went through, that it stopped partway. Cleared by the next list applied.
  let actionRefused: Refused = null
  $effect(() => onRestartRefused(partway => {
    actionRefused = partway || actionRefused === 'partway' ? 'partway' : 'didntRun'
  }))
  $effect(trackUserInput)
  $effect(guardStrayKeys)

  // A server list can disagree with the last one about where a workspace is. A
  // lightjj restarted on the same address gives every tab but the launch tab a new
  // id and may have been launched on another workspace, so the launch tab's id
  // names that one now; the page's requests carry the run of the list it holds,
  // and the server refuses them (api.ts), which brings this list. A tab closed
  // from another window is gone. Saved views follow their workspace to its new id,
  // and so does the page.
  function applyTabs(next: TabInfo[], run: string | null) {
    // With the list, synchronously: from here on requests carry this run, and the
    // follow below moves the page before any of them can be sent.
    const restarted = adoptRun(run, new Map(next.map(t => [t.id, tabWhere(t)])))
    for (const place of unplaced.splice(0)) if (!restarted) place(next)
    const refused = actionRefused
    actionRefused = null
    // The page's first list, from another run than the one that served the page
    // (its earlier fetch failed, or lightjj restarted before it arrived): there is
    // no list to say which workspace the App on the launch tab has been showing,
    // and the launch tab may be another one now. Start it over there.
    if (restarted && tabs.length === 0 && activeTabId === LAUNCH_TAB_ID) {
      tabs = next
      // Not the boot URL's intent again: it was for the workspace the page loaded
      // on, which the launch tab may not be any more.
      tabState.delete(LAUNCH_TAB_ID)
      followActiveTab(undefined, LAUNCH_TAB_ID, refused)
      return
    }
    const moved = renumberedTabs(tabs, next)
    const path = tabs.find(t => t.id === activeTabId)?.path
    tabs = next
    // All moves at once: the launch tab's id can pass to another workspace.
    const views = [...moved].map(([from, to]) => [to, tabState.get(from)] as const)
    for (const from of moved.keys()) tabState.delete(from)
    for (const [to, view] of views) if (to !== null && view) tabState.set(to, view)
    const to = moved.get(activeTabId)
    if (to !== undefined && path !== undefined) followActiveTab(path, to, refused)
  }

  // Nowhere: a base no server has, so a page that kept unsaved work through a
  // follow sends nothing anywhere until the user picks a tab.
  const NO_TAB = 'none'

  /** An action the user took that lightjj's restart refused: none, all of it, or
   *  the rest of it after earlier steps went through. */
  type Refused = null | 'didntRun' | 'partway'

  /** path: where the active tab was, undefined when the page never had a list to
   *  say. refused: an action the user just took didn't run, or stopped partway,
   *  because lightjj restarted. */
  function followActiveTab(path: string | undefined, to: string | null, refused: Refused) {
    // The remount destroys every buffer in the App: as for a switch, the user may
    // keep them. Nothing on the page can save then — a request to the old id is
    // refused, and the launch tab's id may name another repo now — so it acts on
    // no tab until the user picks one.
    if (appRef && !appRef.confirmLeaveTab()) {
      setActiveTab(NO_TAB)
      activeTabId = NO_TAB
      const what = refused === 'partway' ? 'what you just did stopped partway and '
        : refused ? "what you just did didn't run and " : ''
      setShellMessage({ kind: 'warning', text: (path === undefined ? 'lightjj restarted'
        : to === null ? `lightjj no longer has ${path} open` : `lightjj restarted and ${path} has a new tab`)
        + `, so ${what}your unsaved work here can't be saved: copy it, then pick a tab.` })
      return
    }
    if (to !== null && path !== undefined && appRef) tabState.set(to, appRef.getState())
    mount(to ?? LAUNCH_TAB_ID)
    const text = followMessage(path, to, refused)
    if (text) setShellMessage({ kind: 'warning', text })
  }

  /** The warning after a follow remounted the App on `to` (null: the launch tab,
   *  as path isn't open any more; path undefined: the page had no list to say
   *  where it was). */
  function followMessage(path: string | undefined, to: string | null, refused: Refused): string | null {
    // Some of it ran: what ran is in the repo, and doing it all again could do
    // that part twice.
    const partway = 'while what you just did was running: part of it ran and the rest didn\'t'
    const finish = 'check what it did before you finish it'
    if (path === undefined) {
      const where = tabs.find(t => t.id === LAUNCH_TAB_ID)?.path
      const showing = where === undefined ? '' : ` This page now shows ${where}.`
      return refused === 'partway' ? `lightjj restarted ${partway}, so ${finish}.${showing}`
        : refused ? `lightjj restarted, so what you just did didn't run.${showing}`
        : `lightjj restarted.${showing}`
    }
    if (to === null) {
      return refused === 'partway' ? `lightjj restarted without ${path} ${partway}: open it again with +, then ${finish}`
        : refused ? `lightjj restarted without ${path}, so what you just did didn't run: open it again with +, then do it again`
        : `lightjj no longer has ${path} open; open it again with +`
    }
    return refused === 'partway' ? `lightjj restarted ${partway}, so ${finish}`
      : refused ? "lightjj restarted, so what you just did didn't run: do it again"
      : null
  }

  function mount(id: string) {
    // Order matters: basePath must be set BEFORE the {#key} remount fires
    // App's mount-time refreshes (logSync/workspacesSync/... .refresh()).
    setActiveTab(id)
    activeTabId = id
    mountGen++
  }

  // Per-tab stale/wsName come from GET /tabs. The active tab's stream says when the
  // list may have changed, for background tabs too.
  $effect(() => onTabsChanged(refetchTabs))

  // ── Per-repo workspace info (the `◇N` tab icon + workspace menu) ──────────
  // Each tab is a full Server at /tab/{id}/, so workspacesForTab(id) fetches ANY
  // open tab's repo. We fetch once per distinct repoRoot (via the group's first
  // tab). op-sync isn't available here — AppShell has no op-id stream for
  // background tabs — so staleness of this count is bounded by fetch-on-tab-list-
  // change + fetch-on-menu-open (see the spec's data-loading section).
  let groups = $derived<TabGroup[]>(groupTabs(tabs))
  const wsByRepo = new SvelteMap<string, WorkspacesResponse>()
  const wsCounts = $derived(
    new Map([...wsByRepo].map(([k, v]) => [k, v.workspaces.length])),
  )
  // Non-reactive dedup: which group keys we've kicked a fetch for. Keeps the
  // effect's deps to `groups` only (no read of wsByRepo → no self-retrigger).
  const fetchedKeys = new Set<string>()
  $effect(() => {
    for (const g of groups) {
      if (fetchedKeys.has(g.key)) continue
      fetchedKeys.add(g.key)
      workspacesForTab(g.tabs[0].id)
        .then(ws => wsByRepo.set(g.key, ws))
        .catch(() => { fetchedKeys.delete(g.key) }) // let a later change retry
    }
  })

  // Session mode is process-wide (TabManager.Host — all tabs share it), so the
  // active App reporting it once is authoritative for every repo's Add gate.
  let sshMode = $state<boolean | undefined>(undefined)

  // ── Tab/workspace context menu (AppShell's single ContextMenu instance) ────
  let menu: { items: ContextMenuItem[]; x: number; y: number } | null = $state(null)

  // Shared workspace-section options for a repo, or undefined when it has < 2
  // workspaces (nothing to switch between). inlineMode is read from the active
  // App: opening/switching a tab remounts it and drops a half-configured mode.
  function sectionOpts(groupKey: string): WorkspaceSectionOpts | undefined {
    const ws = wsByRepo.get(groupKey)
    if (!ws || ws.workspaces.length < 2) return undefined
    const firstTab = tabs.find(t => tabGroupKey(t) === groupKey)
    if (!firstTab) return undefined
    const firstId = firstTab.id
    return {
      ws, groupKey, tabs, activeTabId, sshMode,
      inlineMode: appRef?.inInlineMode() ?? false,
      onSwitch: switchTab,
      onOpen: handleOpen,
      onAdd: () => addWorkspaceForRepo(groupKey, firstId),
      onUpdateAll: () => updateAllForRepo(groupKey, firstId, ws),
    }
  }

  // Left-click the `◇N` icon → the repo's workspace menu. Items are a snapshot;
  // a background refresh keeps the NEXT open current (fetch-on-menu-open).
  function openWorkspaceMenu(groupKey: string, x: number, y: number) {
    const opts = sectionOpts(groupKey)
    if (!opts) return
    menu = { items: workspaceSectionItems(opts), x, y }
    const firstTab = tabs.find(t => tabGroupKey(t) === groupKey)
    if (firstTab) workspacesForTab(firstTab.id).then(ws => wsByRepo.set(groupKey, ws)).catch(() => {})
  }

  // Right-click any tab → workspace section (when the repo has workspaces) + tab
  // operations. Domain object in, items built here (CLAUDE.md context-menu rule).
  function openTabMenu(tab: TabInfo, x: number, y: number) {
    const groupKey = tabGroupKey(tab)
    const group = groups.find(g => g.key === groupKey)
    menu = {
      items: tabMenuItems({
        tab,
        tabCount: tabs.length,
        groupTabs: group?.tabs ?? [tab],
        section: sectionOpts(groupKey),
        onCloseTab: handleClose,
        onCloseGroup: group ? () => closeGroup(group) : undefined,
      }),
      x, y,
    }
  }

  // `w` key (App → here): open the ACTIVE tab's workspace menu, anchored at its
  // `◇N` icon. No-op when the repo is single-workspace (old `w` guard).
  function openActiveWorkspaceMenu() {
    const active = tabs.find(t => t.id === activeTabId)
    if (!active) return
    const groupKey = tabGroupKey(active)
    if ((wsCounts.get(groupKey) ?? 0) < 2) return
    const icon = Array.from(document.querySelectorAll<HTMLElement>('.ws-tab-icon'))
      .find(el => el.dataset.wsKey === groupKey)
    const el = icon ?? document.querySelector<HTMLElement>('.tab.active')
    const r = el?.getBoundingClientRect()
    openWorkspaceMenu(groupKey, r ? r.left : 100, r ? r.bottom + 2 : 40)
  }

  async function addWorkspaceForRepo(groupKey: string, tabId: string) {
    setShellMessage(null)
    // eslint-disable-next-line no-alert
    const name = prompt('New workspace name (creates sibling directory <repo>-<name>):')?.trim()
    if (!name) return
    try {
      await workspaceAddForTab(tabId, name)
      const ws = await workspacesForTab(tabId)
      wsByRepo.set(groupKey, ws)
      const added = ws.workspaces.find(w => w.name === name)
      if (added?.path) await handleOpen(added.path)
      else setShellMessage({ kind: 'success', text: `Added workspace '${name}'` })
    } catch (e) { showShellError(e) }
  }

  async function updateAllForRepo(groupKey: string, tabId: string, cached: WorkspacesResponse) {
    setShellMessage(null)
    try {
      // Refetch fresh (a mutation deserves current membership); fall back to the
      // cached snapshot if the refetch fails.
      const ws = await workspacesForTab(tabId).catch(() => cached)
      wsByRepo.set(groupKey, ws)
      const { targets, skipped } = planRecoverAll(ws.workspaces, ws.current)
      if (targets.length === 0) return
      let ran = 0
      const failed: string[] = []
      for (const w of targets) {
        try {
          await (w.name === ws.current
            ? workspaceUpdateStaleForTab(tabId)
            : updateStaleWorkspaceForTab(tabId, w.name))
          ran++
        } catch { failed.push(w.name) }
      }
      setShellMessage(recoverAllMessage(ran, failed, skipped))
      refetchTabs()
    } catch (e) { showShellError(e) }
  }

  async function closeGroup(group: TabGroup) {
    // Snapshot the tab list — handleClose mutates `tabs` under us. The launch
    // tab is skipped (server refuses it); closing the rest of its group is the
    // useful reading of "Close group" there.
    for (const t of group.tabs.filter(isClosableTab)) await handleClose(t.id)
  }

  /** False = the user kept their unsaved work and stayed. */
  function switchTab(id: string): boolean {
    if (id === activeTabId) return true // already there: no remount
    // The remount destroys every buffer in the outgoing App.
    if (appRef && !appRef.confirmLeaveTab()) return false
    // Snapshot the outgoing App's state before remount destroys it. appRef is
    // undefined on first paint (no App mounted yet) — that's the only skip.
    if (appRef && activeTabId !== NO_TAB) tabState.set(activeTabId, appRef.getState())
    mount(id)
    return true
  }

  const showShellError = (e: unknown) => setShellMessage(errorMessage(e))

  async function handleOpen(path: string) {
    setShellMessage(null)
    try {
      const tab = await openTab(path)
      // Dedup: backend returns existing tab if path resolves to a known root.
      // Bump gen BEFORE the local append so any refetch already in flight
      // (started before this tab existed backend-side) can't clobber it.
      tabsGen++
      // An entry with this id elsewhere is from an earlier server run (a restart
      // not yet noticed; only the launch tab's id comes back): the answer wins.
      if (!tabs.some(t => t.id === tab.id && tabWhere(t) === tabWhere(tab))) tabs = [...tabs.filter(t => t.id !== tab.id), tab]
      // The tab may have taken a while to open. The switch would unmount whatever
      // the user has begun to type in since.
      if (tab.id !== activeTabId && isTextField(document.activeElement)) {
        setShellMessage({ kind: 'warning', text: `Opened ${tab.path} in a tab of its own: switch to it once you are done typing` })
      } else switchTab(tab.id)
      // Refetch for enrichment: POST /tabs returns the bare Tab (no wsName —
      // that's resolved off-path); a follow-up GET fills it so grouping/labels
      // settle without waiting for the next stale-edge.
      refetchTabs()
    } catch (e) {
      showShellError(e)
    }
  }

  async function handleClose(id: string) {
    setShellMessage(null)
    if (id === LAUNCH_TAB_ID) return // never offered by the UI; server would 400
    // The alias would go on, as any command does, but only its tab can cancel it.
    // eslint-disable-next-line no-alert
    if (aliasRunIn('/tab/' + id) && !confirm(`An alias is still running in ${tabs.find(t => t.id === id)?.path ?? 'this tab'}. Once the tab is closed, you can't cancel it. Close it anyway?`)) return
    // Switch away first so App unmounts cleanly (its wireAutoRefresh cleanup
    // closes the EventSource) before the backend tears down that tab's Server.
    if (id === activeTabId) {
      const other = tabs.find(t => t.id !== id)
      if (other && !switchTab(other.id)) return
    }
    try {
      await closeTab(id)
      // Bump gen before local write — same guard as handleOpen: an in-flight
      // refetch snapshotted before the DELETE would otherwise re-add this tab.
      tabsGen++
      tabs = tabs.filter(t => t.id !== id)
      tabState.delete(id)
    } catch (e) {
      showShellError(e)
    }
  }
</script>

<!-- TabBar is rendered by App (between its toolbar and workspace) via snippet
     prop. It lives outside {#key} here — one instance for the session, state
     (tabs, path-input text) survives tab switches. App just positions it. The
     `◇N` icon + right-click emit domain objects; AppShell builds the menu. -->
{#snippet tabBar()}
  <TabBar
    {tabs}
    activeId={activeTabId}
    onswitch={switchTab}
    onopen={handleOpen}
    onclose={handleClose}
    {wsCounts}
    onWorkspaceIcon={openWorkspaceMenu}
    onTabMenu={openTabMenu}
  />
{/snippet}

<!-- Rendered by App, above its own bar: a message from another tab must not
     cover what the current one says, however many lines either takes. -->
{#snippet shellBar()}
  {#if shellMessage}
    <MessageBar
      message={shellMessage}
      expanded={shellExpanded}
      onDismiss={() => showShellMessage(null, false)}
      onExpandToggle={() => shellExpanded = !shellExpanded}
    />
  {/if}
{/snippet}

<!-- onLeftBehind: a fresh closure each time the prop is read; App reads it
     once, at mount (untrack), so it keeps the one naming the tab it mounted on. -->
{#key mountGen}
  <App
    bind:this={appRef}
    {tabBar}
    {shellBar}
    {tabs}
    onOpenTab={handleOpen}
    onSwitchTab={switchTab}
    onOpenWorkspaceMenu={openActiveWorkspaceMenu}
    onSshMode={(v) => sshMode = v}
    initialState={tabState.get(activeTabId)}
    initialWsName={tabs.find(t => t.id === activeTabId)?.wsName}
    onLeftBehind={leftBehindFrom(activeTabId)}
  />
{/key}

{#if menu}
  <ContextMenu
    items={menu.items}
    x={menu.x}
    y={menu.y}
    bind:open={() => true, (v) => { if (!v) menu = null }}
  />
{/if}
