// AppShell's own MessageBar (the tab/workspace menu's results). Mounts the
// real AppShell — and the App inside it — over mock-api, plus the tab-level
// helpers the workspace menu calls.

import { describe, it, expect, vi, beforeEach, afterEach, onTestFinished } from 'vitest'
import { render, fireEvent, cleanup } from '@testing-library/svelte'
import type { TabInfo, WorkspacesResponse } from './lib/api'

const shell = vi.hoisted(() => ({
  updateStaleFails: false,
  // GET /tabs, and the "tabs may have changed" signal the active tab's stream gives.
  tabs: null as TabInfo[] | null,
  tabsChanged: null as (() => void) | null,
  run: 'run1' as string | null, // GET /tabs's run token
  served: null as string | null, // the run token written into the page
  listFails: false, // GET /tabs fails
  adopted: [] as (string | null)[],
  // api.ts: an action was refused after a restart (partway: an earlier step of it ran)
  restartRefused: null as ((partway: boolean) => void) | null,
  activeBase: [] as string[],
  keepUnsaved: false, // the user answers "keep my unsaved work" to every leave prompt
  opened: null as TabInfo | null, // POST /tabs's answer
  opening: undefined as Promise<void> | undefined, // held until this resolves
  closed: [] as string[], // DELETE /tabs's ids
  prefetched: [] as string[], // prefetchRevision's commit ids
}))

vi.mock('./lib/unsaved', async (orig) => {
  const real = await orig<typeof import('./lib/unsaved')>()
  return {
    ...real,
    createUnsaved: (opts?: Parameters<typeof real.createUnsaved>[0]) => {
      const u = real.createUnsaved(opts)
      return { ...u, confirmDiscard: (l: Parameters<typeof u.confirmDiscard>[0]) => !shell.keepUnsaved && u.confirmDiscard(l) }
    },
  }
})

vi.mock('./lib/api', async (orig) => {
  const real = await orig<typeof import('./lib/api')>()
  const m = await import('./testutil/mock-api')
  const tabs: TabInfo[] = [{ id: '0', kind: 'local', name: 'repo', path: '/r', repoRoot: '/r', wsName: 'default' }]
  const ws: WorkspacesResponse = {
    current: 'default',
    workspaces: [
      { name: 'default', change_id: 'c1', commit_id: 'k1', path: '/r' },
      { name: 'ws2', change_id: 'c2', commit_id: 'k2', path: '/r-ws2' },
    ],
  }
  const ok = { output: '' }
  return {
    ...real, ...m.netStubs,
    listTabs: async () => {
      if (shell.listFails) throw new Error('offline')
      return { tabs: shell.tabs ?? tabs, run: shell.run }
    },
    servedRun: () => shell.served,
    prefetchRevision: (id: string) => { shell.prefetched.push(id) },
    // The real one, recorded: AppShell acts on whether a list is from a new run.
    adoptRun: (run: string | null, whereById: ReadonlyMap<string, string>) => {
      shell.adopted.push(run)
      return real.adoptRun(run, whereById)
    },
    onTabsChanged: (cb: () => void) => { shell.tabsChanged = cb; return () => { shell.tabsChanged = null } },
    onRestartRefused: (cb: (partway: boolean) => void) => { shell.restartRefused = cb; return () => { shell.restartRefused = null } },
    setActiveTab: (id: string) => { shell.activeBase.push(id) },
    openTab: async () => { await shell.opening; return shell.opened! },
    closeTab: async (id: string) => { shell.closed.push(id) },
    workspacesForTab: async () => ws,
    workspaceUpdateStaleForTab: async () => ok,
    updateStaleWorkspaceForTab: async () => {
      if (shell.updateStaleFails) throw new Error('boom')
      return ok
    },
  }
})

// config.svelte.ts fetches /api/config directly; 204 → defaults.
vi.stubGlobal('fetch', async () => new Response(null, { status: 204 }))

import AppShell from './AppShell.svelte'
import { SUCCESS_CLEAR_MS } from './lib/MessageBar.svelte'
import { resetMockApi, calls, setApiHandler, setFixtures, defaultFixtures, mkFileChange } from './testutil/mock-api'
import { waitFor } from './testutil/wait-for'
import { config } from './lib/config.svelte'
import { APP_VERSION } from './lib/version'
import { _testInternals } from './lib/api'
import { ApiError } from './lib/api-error'
import { trackAliasRun } from './lib/alias-runs.svelte'

const qs = (sel: string) => document.querySelector(sel)

async function runUpdateAll() {
  render(AppShell)
  await waitFor(() => qs('.ws-tab-icon') !== null)
  await fireEvent.click(qs('.ws-tab-icon')!)
  await waitFor(() => qs('.ctx-item') !== null)
  const item = Array.from(document.querySelectorAll('.ctx-item'))
    .find(el => el.textContent?.includes('Update all'))!
  await fireEvent.click(item)
  await waitFor(() => qs('.message-bar') !== null)
}

beforeEach(() => {
  resetMockApi()
  cleanup()
  config.tutorialVersion = APP_VERSION // no welcome modal
  shell.updateStaleFails = false
  shell.tabs = null
  shell.run = 'run1'
  shell.served = null
  shell.listFails = false
  shell.adopted = []
  _testInternals.resetRuns()
  shell.activeBase = []
  shell.keepUnsaved = false
  shell.opened = null
  shell.closed = []
  shell.prefetched = []
  // Fake timers that still follow the wall clock, so waitFor's polling runs.
  vi.useFakeTimers({ shouldAdvanceTime: true })
})

afterEach(() => {
  vi.useRealTimers()
})

describe('AppShell message bar', () => {
  // A shell success used to stay up until dismissed.
  it('a success clears itself like App\'s do', async () => {
    await runUpdateAll()
    expect(qs('.message-bar.kind-success')?.textContent).toContain('Ran update-stale on 2 workspaces')
    await vi.advanceTimersByTimeAsync(SUCCESS_CLEAR_MS)
    expect(qs('.message-bar')).toBeNull()
  })

  it('a warning stays until dismissed', async () => {
    shell.updateStaleFails = true
    await runUpdateAll()
    expect(qs('.message-bar.kind-warning')?.textContent).toContain('failed: ws2')
    await vi.advanceTimersByTimeAsync(SUCCESS_CLEAR_MS * 2)
    expect(qs('.message-bar.kind-warning')).not.toBeNull()
    await fireEvent.click(qs('.message-bar .dismiss')!)
    expect(qs('.message-bar')).toBeNull()
  })
})

describe('AppShell while someone types', () => {
  const tab = (id: string, path: string): TabInfo =>
    ({ id, kind: 'local', name: path.slice(1), path, repoRoot: path, wsName: 'default' })
  const active = () => qs('.tab.active')?.getAttribute('title')?.split(' — ')[0]
  const editor = () => qs('.desc-editor textarea') as HTMLTextAreaElement | null
  const edit = async () => {
    await waitFor(() => qs('.graph-row.node-row') !== null)
    await fireEvent.keyDown(document.body, { key: 'e' })
    await waitFor(() => editor() !== null)
  }

  it.each([true, false])('a repo that took a while to open is not switched to, while typing: %s', async typing => {
    let answer!: () => void
    shell.opening = new Promise(r => { answer = r })
    onTestFinished(() => { shell.opening = undefined })
    shell.tabs = [tab('0', '/a')]
    render(AppShell)
    await waitFor(() => active() === '/a')
    shell.opened = tab('1', '/b')
    await fireEvent.click(qs('.tab-new')!)
    await waitFor(() => qs('.tab-path-input') !== null)
    const input = qs('.tab-path-input') as HTMLInputElement
    await fireEvent.input(input, { target: { value: '/b' } })
    await fireEvent.keyDown(input, { key: 'Enter' })
    if (typing) await edit()
    const field = editor()
    shell.tabs = [tab('0', '/a'), tab('1', '/b')]
    answer()
    await waitFor(() => qs('.tab[title^="/b"]') !== null)
    await new Promise(r => setTimeout(r, 50))
    expect(active()).toBe(typing ? '/a' : '/b')
    expect(editor()).toBe(field)
    expect(qs('.message-text')?.textContent ?? null).toBe(typing ? 'Opened /b in a tab of its own: switch to it once you are done typing' : null)
  })

  it('letters typed on after a field went run nothing', async () => {
    shell.tabs = [tab('0', '/a')]
    render(AppShell)
    await edit()
    await fireEvent.keyDown(editor()!, { key: 'a' })
    for (const key of ['n', 'u']) await fireEvent.keyDown(document.body, { key })
    await new Promise(r => setTimeout(r, 30))
    expect(calls.filter(c => c.method === 'newRevision' || c.method === 'undo')).toEqual([])
  })
})

describe('AppShell after the server renumbers its tabs', () => {
  const tab = (id: string, path: string): TabInfo =>
    ({ id, kind: 'local', name: path.slice(1), path, repoRoot: '/r', wsName: path.slice(3) || 'default' })
  const active = () => qs('.tab.active')?.getAttribute('title')?.split(' — ')[0]
  const revsetInput = () => qs('.revset-input') as HTMLInputElement
  const click = (path: string) => fireEvent.click(qs(`.tab[title="${path}"], .tab[title^="${path} — "]`)!)
  async function setRevset(r: string) {
    revsetInput().value = r
    await fireEvent.input(revsetInput())
    await fireEvent.keyDown(revsetInput(), { key: 'Enter' })
  }

  // The page shows b, with c open beside it. Ids other than the launch tab's
  // are one server run's.
  async function onB() {
    shell.tabs = [tab('0', '/r'), tab('1001', '/r-b'), tab('1002', '/r-c')]
    render(AppShell)
    await waitFor(() => qs('.tab[title="/r-c"]') !== null)
    await click('/r-c')
    await waitFor(() => active() === '/r-c')
    await setRevset('c()')
    await click('/r-b')
    await waitFor(() => active() === '/r-b')
    await setRevset('b()')
    expect(shell.activeBase.at(-1)).toBe('1001')
  }
  // lightjj restarted on the same address and restored b and c under new ids.
  // The old ids are refused, which brings this list.
  const restart = (...open: TabInfo[]) => {
    shell.tabs = [tab('0', '/r'), ...open]
    shell.tabsChanged!()
  }

  it('follows the active workspace to its new id, and saved views follow theirs', async () => {
    await onB()
    restart(tab('2001', '/r-b'), tab('2002', '/r-c'))
    await waitFor(() => shell.activeBase.at(-1) === '2001')
    await waitFor(() => active() === '/r-b')
    expect(revsetInput().value).toBe('b()')
    expect(qs('.message-bar')).toBeNull()
    await click('/r-c')
    await waitFor(() => active() === '/r-c')
    expect(shell.activeBase.at(-1)).toBe('2002')
    expect(revsetInput().value).toBe('c()')
  })

  // Chrome answers a confirm() in a background tab without showing it, and the
  // page is usually in the background while lightjj restarts. The App's own
  // clients may be bound to the old id (bindTab), which the server now refuses,
  // so the whole page acts on no tab rather than on part of one.
  it('acts on no tab when the user keeps unsaved work, until they pick one', async () => {
    await onB()
    const kept = revsetInput()
    shell.keepUnsaved = true
    restart(tab('2001', '/r-b'), tab('2002', '/r-c'))
    await waitFor(() => shell.activeBase.at(-1) === 'none')
    expect(active()).toBeUndefined()
    expect(revsetInput()).toBe(kept) // not remounted: the work is still there
    expect(qs('.message-bar.kind-warning')?.textContent).toContain("can't be saved")
    // A later list doesn't ask again.
    shell.tabsChanged!()
    await new Promise(r => setTimeout(r, 50))
    expect(shell.activeBase.at(-1)).toBe('none')
    // Picking b, the workspace it was on, mounts it afresh.
    shell.keepUnsaved = false
    await click('/r-b')
    await waitFor(() => active() === '/r-b')
    expect(shell.activeBase.at(-1)).toBe('2001')
    expect(revsetInput()).not.toBe(kept)
  })

  // A restart on another launch repo: the launch tab's id now names another
  // workspace, and a page kept on it must not act there either.
  it('acts on no tab when the launch tab changes workspace under kept work', async () => {
    shell.tabs = [tab('0', '/r'), tab('1001', '/r-b')]
    render(AppShell)
    await waitFor(() => active() === '/r')
    shell.keepUnsaved = true
    shell.tabs = [tab('0', '/r-x'), tab('2001', '/r-b')]
    shell.tabsChanged!()
    await waitFor(() => shell.activeBase.at(-1) === 'none')
    shell.keepUnsaved = false
    await click('/r-x')
    await waitFor(() => active() === '/r-x')
    expect(shell.activeBase.at(-1)).toBe('0')
  })

  // A tab opened before the page noticed the restart: the server answers with
  // the new run's id, and the next list keeps the page there.
  it('opening a tab mid-restart stays on the opened tab', async () => {
    await onB()
    shell.opened = tab('2003', '/r-d')
    shell.tabs = [tab('0', '/r'), tab('2001', '/r-b'), tab('2002', '/r-c'), tab('2003', '/r-d')]
    await fireEvent.click(qs('.tab-new')!)
    await waitFor(() => qs('.tab-path-input') !== null)
    const input = qs('.tab-path-input') as HTMLInputElement
    await fireEvent.input(input, { target: { value: '/r-d' } })
    await fireEvent.keyDown(input, { key: 'Enter' })
    await waitFor(() => active() === '/r-d')
    await new Promise(r => setTimeout(r, 100)) // the follow-up GET /tabs
    expect(active()).toBe('/r-d')
    expect(shell.activeBase.at(-1)).toBe('2003')
  })

  // The page holds the run of the tab list it last applied, and adopts a new one
  // with the list, before it follows: from then on its requests carry that run.
  it('adopts the run of each list it applies', async () => {
    await onB()
    expect(shell.adopted.at(-1)).toBe('run1')
    shell.run = 'run2'
    restart(tab('2001', '/r-b'))
    await waitFor(() => shell.activeBase.at(-1) === '2001')
    expect(shell.adopted.at(-1)).toBe('run2')
  })

  // An action refused because lightjj restarted: the follow remounts the App,
  // whose own error message goes with it, so the shell says what happened.
  it('says an action didn\'t run when the follow after its refusal remounts the App', async () => {
    await onB()
    shell.restartRefused!(false)
    restart(tab('2001', '/r-b'))
    await waitFor(() => shell.activeBase.at(-1) === '2001')
    expect(qs('.message-bar.kind-warning')?.textContent).toContain("lightjj restarted, so what you just did didn't run: do it again")
  })

  // Relaunched from another workspace of the repo: the launch tab's id names it
  // now. The refused action took place on the old one.
  it('says so when the launch tab is another workspace after the restart', async () => {
    shell.tabs = [tab('0', '/r')]
    render(AppShell)
    await waitFor(() => active() === '/r')
    shell.restartRefused!(false)
    shell.run = 'run2'
    shell.tabs = [tab('0', '/r-x')]
    shell.tabsChanged!()
    await waitFor(() => active() === '/r-x')
    expect(shell.activeBase.at(-1)).toBe('0')
    expect(qs('.message-bar.kind-warning')?.textContent).toContain("lightjj restarted without /r, so what you just did didn't run")
  })

  // Relaunched on the same workspace: nothing moves, and the App, still mounted,
  // shows the refused action's own error. A refusal is reported once.
  it('says nothing more when nothing moves', async () => {
    await onB()
    shell.restartRefused!(false)
    shell.run = 'run2'
    restart(tab('1001', '/r-b'), tab('1002', '/r-c'))
    await waitFor(() => shell.adopted.at(-1) === 'run2')
    expect(qs('.message-bar')).toBeNull()
    restart(tab('2001', '/r-b'))
    await waitFor(() => shell.activeBase.at(-1) === '2001')
    expect(qs('.message-bar')).toBeNull()
  })

  // An action whose earlier steps ran before the refused one (a Keep's rebase
  // before its abandon): "didn't run" would be wrong, and doing it all again
  // could do those steps twice.
  it('says an action stopped partway when an earlier step of it ran', async () => {
    await onB()
    shell.restartRefused!(true)
    shell.restartRefused!(false) // a later refused step of it doesn't undo that
    restart(tab('2001', '/r-b'))
    await waitFor(() => shell.activeBase.at(-1) === '2001')
    const text = qs('.message-bar.kind-warning')?.textContent
    expect(text).toContain("lightjj restarted while what you just did was running: part of it ran and the rest didn't, so check what it did before you finish it")
    expect(text).not.toContain("didn't run")
  })

  it('says so too when the workspace is gone', async () => {
    await onB()
    shell.restartRefused!(true)
    restart(tab('2002', '/r-c'))
    await waitFor(() => active() === '/r')
    expect(qs('.message-bar.kind-warning')?.textContent).toContain(
      "lightjj restarted without /r-b while what you just did was running: part of it ran and the rest didn't: open it again with +, then check what it did")
  })

  it('goes to the launch tab, and says so, when its workspace is no longer open', async () => {
    await onB()
    restart(tab('2001', '/r-c'))
    await waitFor(() => active() === '/r')
    expect(shell.activeBase.at(-1)).toBe('0')
    expect(qs('.message-bar.kind-warning')?.textContent).toContain('no longer has /r-b open')
  })
})

// The server writes its run token into the page, so the page has one before its
// first tab list arrives, or if that list never does.
describe('AppShell and the run that served the page', () => {
  const tab = (id: string, path: string): TabInfo =>
    ({ id, kind: 'local', name: path.slice(1), path, repoRoot: '/r', wsName: 'default' })
  const revsetInput = () => qs('.revset-input') as HTMLInputElement

  it('adopts the served run before any list', async () => {
    shell.served = 'run1'
    render(AppShell)
    expect(shell.adopted[0]).toBe('run1')
    await waitFor(() => shell.adopted.length === 2)
    expect(shell.adopted[1]).toBe('run1')
    expect(shell.activeBase).toEqual([]) // its own run's list: nothing to follow
    expect(qs('.message-bar')).toBeNull()
  })

  // The review's case: the first list failed, so the page had nothing to say
  // which workspace the launch tab was. lightjj restarted on another one, and the
  // user's action was refused (it carried the served run). The App, still showing
  // the old workspace, must not go on as if it were on the new one.
  it('starts over on the launch tab when its first list is from a later run', async () => {
    shell.served = 'run1'
    shell.listFails = true
    // Loaded from a link: its revset was for the workspace the page loaded on.
    history.replaceState(null, '', '/?revset=mine()')
    render(AppShell)
    await waitFor(() => revsetInput() !== null)
    expect(revsetInput().value).toBe('mine()')
    const before = revsetInput()
    shell.restartRefused!(false)
    shell.listFails = false
    shell.run = 'run2'
    shell.tabs = [tab('0', '/r-x')]
    shell.tabsChanged!()
    await waitFor(() => shell.activeBase.at(-1) === '0')
    await waitFor(() => revsetInput() !== before) // remounted
    expect(revsetInput().value).toBe('')
    expect(qs('.message-bar.kind-warning')?.textContent).toContain(
      "lightjj restarted, so what you just did didn't run. This page now shows /r-x.")
  })

  it('keeps unsaved work, acting on no tab, if the user says so', async () => {
    shell.served = 'run1'
    shell.listFails = true
    render(AppShell)
    await waitFor(() => revsetInput() !== null)
    const kept = revsetInput()
    shell.keepUnsaved = true
    shell.restartRefused!(true)
    shell.listFails = false
    shell.run = 'run2'
    shell.tabs = [tab('0', '/r-x')]
    shell.tabsChanged!()
    await waitFor(() => shell.activeBase.at(-1) === 'none')
    expect(revsetInput()).toBe(kept)
    expect(qs('.message-bar.kind-warning')?.textContent).toContain(
      "lightjj restarted, so what you just did stopped partway and your unsaved work here can't be saved")
  })
})

// A tab switch destroys the App while an operation it started still runs. By the
// time the operation lands, the App is gone and api.* addresses the new tab: the
// old App's follow-up requests would run against the new tab's repo, and its
// messages would be set in a bar nobody sees.
describe('AppShell and an operation that outlives its tab', () => {
  const tab = (id: string, path: string): TabInfo =>
    ({ id, kind: 'local', name: path.slice(1), path, repoRoot: path, wsName: 'default' })
  const count = (method: string) => calls.filter(c => c.method === method).length
  const bar = () => qs('.message-bar')
  const settle = () => vi.advanceTimersByTimeAsync(100)

  /** A held response: `land(v)` resolves it, `fail(e)` rejects it. */
  function hold(method: string) {
    const h = { land: (_v?: unknown) => {}, fail: (_e: Error) => {} }
    setApiHandler(method, () => new Promise((resolve, reject) => { h.land = resolve; h.fail = reject }))
    return h
  }

  /** On /a with /b open; `start` begins the operation, which the test holds. */
  async function startOnA(method: string, start: () => unknown) {
    shell.tabs = [tab('0', '/a'), tab('1', '/b')]
    render(AppShell)
    await waitFor(() => qs('.tab[title="/b"]') !== null && count('log') > 0)
    await start()
    await waitFor(() => count(method) > 0)
  }

  /** Switch to /b, and wait for its App's first log. */
  async function switchToB() {
    const logs = count('log')
    await fireEvent.click(qs('.tab[title="/b"]')!)
    await waitFor(() => count('log') > logs)
    await settle()
  }

  const undo = () => fireEvent.keyDown(document.body, { key: 'u' })

  it('asks before it closes a tab whose alias still runs, since nothing else can cancel it', async () => {
    shell.tabs = [tab('0', '/a'), tab('1', '/b')]
    render(AppShell)
    await waitFor(() => qs('.tab[title="/b"]') !== null)
    const ask = vi.spyOn(window, 'confirm').mockReturnValue(false)
    onTestFinished(() => ask.mockRestore())
    const close = () => fireEvent.click(qs('.tab[title="/b"] .tab-close')!)
    let end!: () => void
    const run = trackAliasRun('/tab/1', 'wait', () => new Promise<void>(res => { end = res }))
    await close()
    expect(ask).toHaveBeenCalledWith("An alias is still running in /b. Once the tab is closed, you can't cancel it. Close it anyway?")
    await settle()
    expect(shell.closed).toEqual([])
    end()
    await run
    await close()
    await waitFor(() => shell.closed.length > 0)
    expect(shell.closed).toEqual(['1'])
    expect(ask).toHaveBeenCalledTimes(1)
  })

  it("doesn't refresh the old App's log once the operation lands", async () => {
    const op = hold('undo')
    await startOnA('undo', undo)
    await switchToB()
    const logs = count('log')
    op.land({ output: '' })
    await settle()
    expect(count('log')).toBe(logs)
  })

  it('shows its error in the shell, saying where it ran', async () => {
    const op = hold('undo')
    await startOnA('undo', undo)
    await switchToB()
    expect(bar()).toBeNull()
    op.fail(new Error('undo refused'))
    await waitFor(() => bar() !== null)
    expect(qs('.message-bar.kind-error')?.textContent).toContain('In /a: undo refused')
  })

  // Both bars were fixed at the same place, the shell's on top. jsdom has no
  // layout: that they are in one stack, App's last, is what puts them apart.
  it("doesn't cover the current tab's own message", async () => {
    const op = hold('undo')
    await startOnA('undo', undo)
    await switchToB()
    setApiHandler('undo', async () => { throw new Error('nothing to undo') })
    await undo()
    await waitFor(() => bar() !== null)
    op.fail(new Error('undo refused'))
    await waitFor(() => document.querySelectorAll('.message-bar').length === 2)
    const stack = qs('.message-bars')!
    expect([...stack.children].map(b => b.querySelector('.message-text')?.textContent))
      .toEqual(['In /a: undo refused', 'nothing to undo'])
  })

  it('shows its success in the shell, which clears itself', async () => {
    const op = hold('undo')
    await startOnA('undo', undo)
    await switchToB()
    op.land({ output: '' })
    await waitFor(() => bar() !== null)
    expect(qs('.message-bar.kind-success')?.textContent).toContain('In /a: Undo successful')
    await vi.advanceTimersByTimeAsync(SUCCESS_CLEAR_MS)
    expect(bar()).toBeNull()
  })

  // Both are refused before anything ran, because @ is another change by then.
  // Without "push again": that would push the bookmarks of the tab they are in now.
  it('shows a refused push in the shell, and offers no second one', async () => {
    const op = hold('gitPush')
    await startOnA('gitPush', () => fireEvent.keyDown(document.body, { key: 'p' }))
    await switchToB()
    op.fail(new ApiError('the working copy is no longer at cwc', 409, 'wc_moved'))
    await waitFor(() => bar() !== null)
    expect(qs('.message-bar.kind-warning .message-text')?.textContent)
      .toBe('In /a: Not pushed — the working copy is no longer at cwc, and this pushes the bookmarks up to it.')
  })

  // Without "your text is still here": the editor went with the App, and the
  // message is the only place left that has the text.
  it.each([
    ['wc_moved', 'the working copy is no longer at cwc'],
    ['content_changed', 'the description changed'],
  ])('shows a refused commit in the shell (%s), with its text in the details', async (code, why) => {
    vi.spyOn(window, 'confirm').mockReturnValue(true) // "Discard unsaved changes?", at the switch
    onTestFinished(() => { vi.mocked(window.confirm).mockRestore() })
    const op = hold('commit')
    await startOnA('commit', async () => {
      await fireEvent.keyDown(document.body, { key: 'c' })
      await waitFor(() => qs('.desc-editor textarea') !== null)
      await fireEvent.input(qs('.desc-editor textarea')!, { target: { value: 'TYPED\n\nmore' } })
      await fireEvent.keyDown(qs('.desc-editor textarea')!, { key: 'Enter', metaKey: true })
    })
    await switchToB()
    op.fail(new ApiError(why, 409, code))
    await waitFor(() => bar() !== null)
    expect(qs('.message-bar.kind-warning .message-text')?.textContent).toBe(`In /a: Not committed — ${why}.`)
    await fireEvent.click(qs('.message-bar .expand-badge')!)
    expect(qs('.message-details pre')?.textContent).toBe('TYPED\n\nmore')
  })

  // The editor it was for would have opened in the tab the user left.
  it.each(['e', 'c'])("'%s': says nothing about a description that couldn't be read", async key => {
    await startOnA('log', () => {})
    await waitFor(() => qs('.graph-row.node-row') !== null)
    await settle()
    const op = hold('description')
    const reads = count('description')
    await fireEvent.keyDown(document.body, { key })
    await waitFor(() => count('description') > reads)
    const { fail } = op // the editor's read: /b's App reads its own
    await switchToB()
    fail(new Error('jj said no'))
    await settle()
    expect(bar()).toBeNull()
  })

  // The launch tab's App mounts before the page's first tab list: that list,
  // not one after a restart (which may give id 0 to another workspace), names
  // where it ran.
  it('names where it ran after a restart, for an App mounted before the first list', async () => {
    const op = hold('undo')
    await startOnA('undo', undo)
    await switchToB()
    const lists = shell.adopted.length
    shell.run = 'run2'
    shell.tabs = [tab('0', '/a'), tab('2001', '/b')]
    shell.tabsChanged!()
    await waitFor(() => shell.adopted.length > lists)
    await settle()
    op.fail(new Error('undo refused'))
    await waitFor(() => qs('.message-bar.kind-error') !== null)
    expect(qs('.message-bar.kind-error')?.textContent).toContain('In /a: undo refused')
  })

  // The shell's own warnings (an Update-all failure here; the restart warnings
  // likewise) say something the user still has to act on.
  async function updateAllFailsOnB() {
    shell.updateStaleFails = true
    await fireEvent.click(qs('.ws-tab-icon[data-ws-key="/b"]')!)
    await waitFor(() => qs('.ctx-item') !== null)
    await fireEvent.click([...document.querySelectorAll('.ctx-item')].find(el => el.textContent?.includes('Update all'))!)
    await waitFor(() => qs('.message-bar.kind-warning') !== null)
  }

  it("waits behind a shell warning instead of replacing it", async () => {
    const op = hold('undo')
    await startOnA('undo', undo)
    await switchToB()
    await waitFor(() => qs('.ws-tab-icon[data-ws-key="/b"]') !== null)
    await updateAllFailsOnB()
    op.fail(new Error('undo refused'))
    await settle()
    expect(qs('.message-bar.kind-warning')?.textContent).toContain('failed: ws2')
    await fireEvent.click(qs('.message-bar .dismiss')!)
    expect(qs('.message-bar.kind-error')?.textContent).toContain('In /a: undo refused')
  })

  // The user hasn't read it yet: a shell action starting doesn't clear it, and
  // the action's own message puts it back in line.
  it("stays until dismissed: a shell action's message only puts it back in line", async () => {
    const op = hold('undo')
    await startOnA('undo', undo)
    await switchToB()
    await waitFor(() => qs('.ws-tab-icon[data-ws-key="/b"]') !== null)
    op.fail(new Error('undo refused'))
    await waitFor(() => qs('.message-bar.kind-error') !== null)
    await updateAllFailsOnB()
    expect(qs('.message-bar.kind-warning')?.textContent).toContain('failed: ws2')
    await fireEvent.click(qs('.message-bar .dismiss')!)
    expect(qs('.message-bar.kind-error')?.textContent).toContain('In /a: undo refused')
    await fireEvent.click(qs('.message-bar .dismiss')!)
    expect(bar()).toBeNull()
  })

  // Passes on main too, where a late success never reached the shell: it holds
  // the rule that one never replaces a warning.
  it("drops its success rather than replace a shell warning", async () => {
    const op = hold('undo')
    await startOnA('undo', undo)
    await switchToB()
    await waitFor(() => qs('.ws-tab-icon[data-ws-key="/b"]') !== null)
    await updateAllFailsOnB()
    op.land({ output: '' })
    await settle()
    expect(qs('.message-bar.kind-warning')?.textContent).toContain('failed: ws2')
    await fireEvent.click(qs('.message-bar .dismiss')!)
    expect(bar()).toBeNull()
  })

  // Squash and split end their mode when they land, which takes the focus out
  // of an empty field: in the new tab, the next letters were shortcuts then.
  it.each([
    ['squash', 'S', 'lands'], ['squash', 'S', 'is refused'],
    ['split', 's', 'lands'], ['split', 's', 'is refused'],
  ])("%s (%s) that %s leaves the focus in the new tab's field", async (method, key, how) => {
    const f = defaultFixtures()
    setFixtures({ files: { ...f.files, kwc: [mkFileChange({ path: 'a.ts' }), mkFileChange({ path: 'b.ts' })] } })
    const op = hold(method)
    await startOnA(method, async () => {
      await waitFor(() => document.querySelectorAll('.graph-row.node-row').length > 1)
      await settle()
      await fireEvent.keyDown(document.body, { key })
      await waitFor(() => document.querySelectorAll('.file-select-row').length === 2)
      await fireEvent.click(qs('.file-select-row')!)
      await fireEvent.keyDown(document.body, { key: 'Enter' })
    })
    await switchToB()
    const field = qs('.revset-input') as HTMLInputElement
    field.focus()
    if (how === 'lands') op.land({ output: '' })
    else op.fail(new ApiError('cwc changed since you opened it', 409, 'revision_changed'))
    await waitFor(() => bar() !== null)
    await settle()
    expect(document.activeElement).toBe(field)
  })

  it('a merge save refused after the switch says what to do, not to save again', async () => {
    const confirm = vi.spyOn(window, 'confirm').mockReturnValue(true)
    onTestFinished(() => confirm.mockRestore())
    setApiHandler('conflicts', async () => [
      { commit_id: 'kmid', change_id: 'cmid', description: 'feature work', files: [{ path: 'a.go', sides: 2 }] },
    ])
    setApiHandler('fileShow', async () => ({ content: ['<<<<<<<', '+++++++ s1', 'OURS', '------- base', 'BASE', '+++++++ s2', 'THEIRS', '>>>>>>>'].join('\n') }))
    const op = hold('mergeResolve')
    await startOnA('mergeResolve', async () => {
      await fireEvent.keyDown(document.body, { key: '3' })
      await waitFor(() => qs('.cq-item') !== null)
      await fireEvent.click(qs('.cq-item')!)
      await waitFor(() => qs('.merge-btn-ours') !== null)
      await fireEvent.click(qs('.merge-btn-ours')!)
      await fireEvent.click(qs('.merge-panel .btn-success')!)
    })
    await switchToB()
    op.fail(new ApiError('a.go changed since you opened it', 409, 'content_changed'))
    await waitFor(() => bar() !== null)
    expect(qs('.message-bar.kind-error')?.textContent)
      .toContain('In /a: Not saved — a.go changed since you opened it. If it still has a conflict, open it again in the merge view.')
  })

  // DiffPanel reports a file action in its own banner, which went with the App.
  it("shows a diff panel action's failure in the shell", async () => {
    const f = defaultFixtures()
    setFixtures({
      diffs: { ...f.diffs, kwc: 'diff --git a/x.ts b/x.ts\n--- a/x.ts\n+++ b/x.ts\n@@ -1 +1 @@\n-a\n+b\n' },
      files: { ...f.files, kwc: [mkFileChange({ path: 'x.ts' })] },
    })
    const op = hold('restore')
    await startOnA('restore', async () => {
      await waitFor(() => [...document.querySelectorAll('.diff-file button')].some(b => b.textContent === 'Discard'))
      await fireEvent.click([...document.querySelectorAll('.diff-file button')].find(b => b.textContent === 'Discard')!)
    })
    await switchToB()
    op.fail(new Error('restore refused'))
    await waitFor(() => bar() !== null)
    expect(qs('.message-bar.kind-error')?.textContent).toContain('In /a: Discard x.ts failed: restore refused')
  })

  // ◀ Ours / Theirs ▶ reads the file before it writes: a switch during the
  // read used to drop the resolution without a word.
  it('resolves a conflict whose read lands after the switch, and says so', async () => {
    const f = defaultFixtures()
    setFixtures({
      diffs: { ...f.diffs, kwc: 'diff --git a/x.ts b/x.ts\n--- a/x.ts\n+++ b/x.ts\n@@ -1 +1 @@\n-a\n+b\n' },
      files: { ...f.files, kwc: [mkFileChange({ path: 'x.ts', conflict: true, conflict_sides: 2 })] },
    })
    const read = hold('fileShow')
    const theirs = () => [...document.querySelectorAll('.resolve-quick')].find(b => b.textContent?.trim() === 'Theirs ▶') as HTMLElement | undefined
    await startOnA('fileShow', async () => {
      await waitFor(() => theirs() !== undefined)
      await fireEvent.click(theirs()!)
    })
    const { land } = read // the click's read: /b's panel may read the file too
    await switchToB()
    land({ content: ['<<<<<<<', '+++++++ s1', 'OURS', '------- base', 'BASE', '+++++++ s2', 'THEIRS', '>>>>>>>'].join('\n') })
    await waitFor(() => bar() !== null)
    expect(calls.find(c => c.method === 'fileWrite')?.args.slice(0, 2)).toEqual(['x.ts', 'THEIRS'])
    expect(qs('.message-bar.kind-success')?.textContent).toContain('In /a: Resolved x.ts')
  })

  // Adding a workspace opens it as a tab when it lands; by then the user has
  // picked another tab, and the workspace list it would look it up in is gone.
  it('says a workspace was added instead of opening it over the tab the user picked', async () => {
    const prompt = vi.spyOn(window, 'prompt').mockReturnValue('feat')
    onTestFinished(() => prompt.mockRestore())
    const op = hold('workspaceAdd')
    await startOnA('workspaceAdd', async () => {
      await fireEvent.keyDown(document.body, { key: 'k', metaKey: true })
      await waitFor(() => qs('.palette-input') !== null)
      const input = qs('.palette-input') as HTMLInputElement
      input.value = 'New workspace'
      await fireEvent.input(input)
      await waitFor(() => qs('.palette-item')?.textContent?.includes('New workspace') === true)
      await fireEvent.keyDown(input, { key: 'Enter' })
    })
    await switchToB()
    const workspaces = count('workspaces')
    op.land({ output: '' })
    await waitFor(() => bar() !== null)
    expect(qs('.message-bar.kind-success')?.textContent).toContain("In /a: Added workspace 'feat'")
    expect(count('workspaces')).toBe(workspaces)
    expect(qs('.tab.active')?.getAttribute('title')).toBe('/b')
  })

  // A slide selects the moved revision once it lands; with the evolog open,
  // the selection loads its evolog.
  it("doesn't load the old App's evolog after a slide lands", async () => {
    const op = hold('rebase')
    await startOnA('rebase', async () => {
      await fireEvent.keyDown(document.body, { key: '5' })
      await waitFor(() => count('evolog') > 0)
      await fireEvent.keyDown(document.body, { key: 'J', shiftKey: true })
    })
    await switchToB()
    const evologs = count('evolog')
    op.land({ output: '' })
    await settle()
    expect(count('evolog')).toBe(evologs)
  })

  // A read isn't an outcome: its failure is about a tab the user left (a
  // closed tab's reads fail as it goes). Passes on main too, where nothing
  // reached the shell; it holds the line between the two.
  it("doesn't report a read that fails after the switch", async () => {
    let failDiff = (_e: Error) => {}
    setApiHandler('diff', (id) => id === 'kmid'
      ? new Promise((_, reject) => { failDiff = reject })
      : Promise.resolve({ diff: '' }))
    await startOnA('diff', () => fireEvent.keyDown(document.body, { key: 'j' }))
    await waitFor(() => calls.some(c => c.method === 'diff' && c.args[0] === 'kmid'))
    await switchToB()
    failDiff(new Error('tab not found'))
    await settle()
    expect(bar()).toBeNull()
  })

  // A revision's diff that lands prefetches the next one down.
  it("doesn't prefetch for the old App when a diff lands late", async () => {
    let landDiff = () => {}
    setApiHandler('diff', (id) => id === 'kmid'
      ? new Promise(r => { landDiff = () => r({ diff: '' }) })
      : Promise.resolve({ diff: '' }))
    await startOnA('diff', () => fireEvent.keyDown(document.body, { key: 'j' }))
    await waitFor(() => calls.some(c => c.method === 'diff' && c.args[0] === 'kmid'))
    await switchToB()
    landDiff()
    await settle()
    // kmid's diff landing prefetches the next row down (/b's App prefetches
    // around its own cursor, @, whenever it settles).
    expect(shell.prefetched).not.toContain('ktrunk')
  })
})
