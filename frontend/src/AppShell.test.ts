// AppShell's own MessageBar (the tab/workspace menu's results). Mounts the
// real AppShell — and the App inside it — over mock-api, plus the tab-level
// helpers the workspace menu calls.

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, fireEvent, cleanup } from '@testing-library/svelte'
import type { TabInfo, WorkspacesResponse } from './lib/api'

const shell = vi.hoisted(() => ({
  updateStaleFails: false,
  // GET /tabs, and the "tabs may have changed" signal the active tab's stream gives.
  tabs: null as TabInfo[] | null,
  tabsChanged: null as (() => void) | null,
  run: 'run1' as string | null, // GET /tabs's run token
  adopted: [] as (string | null)[],
  restartRefused: null as (() => void) | null, // api.ts: an action was refused after a restart
  activeBase: [] as string[],
  keepUnsaved: false, // the user answers "keep my unsaved work" to every leave prompt
  opened: null as TabInfo | null, // POST /tabs's answer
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
    listTabs: async () => ({ tabs: shell.tabs ?? tabs, run: shell.run }),
    adoptRun: (run: string | null) => { shell.adopted.push(run) },
    onTabsChanged: (cb: () => void) => { shell.tabsChanged = cb; return () => { shell.tabsChanged = null } },
    onRestartRefused: (cb: () => void) => { shell.restartRefused = cb; return () => { shell.restartRefused = null } },
    setActiveTab: (id: string) => { shell.activeBase.push(id) },
    openTab: async () => shell.opened!,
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
import { resetMockApi } from './testutil/mock-api'
import { waitFor } from './testutil/wait-for'
import { config } from './lib/config.svelte'
import { APP_VERSION } from './lib/version'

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
  shell.adopted = []
  shell.activeBase = []
  shell.keepUnsaved = false
  shell.opened = null
  // Fake timers that still follow the wall clock, so waitFor's polling runs.
  vi.useFakeTimers({ shouldAdvanceTime: true })
})

afterEach(() => {
  vi.useRealTimers()
})

describe('AppShell message bar', () => {
  // A shell success used to stay up until dismissed. It sits where App's bar
  // does, so it covered every App error after it (found by the E2E fuzz).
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
    shell.restartRefused!()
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
    shell.restartRefused!()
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
    shell.restartRefused!()
    shell.run = 'run2'
    restart(tab('1001', '/r-b'), tab('1002', '/r-c'))
    await waitFor(() => shell.adopted.at(-1) === 'run2')
    expect(qs('.message-bar')).toBeNull()
    restart(tab('2001', '/r-b'))
    await waitFor(() => shell.activeBase.at(-1) === '2001')
    expect(qs('.message-bar')).toBeNull()
  })

  it('goes to the launch tab, and says so, when its workspace is no longer open', async () => {
    await onB()
    restart(tab('2001', '/r-c'))
    await waitFor(() => active() === '/r')
    expect(shell.activeBase.at(-1)).toBe('0')
    expect(qs('.message-bar.kind-warning')?.textContent).toContain('no longer has /r-b open')
  })
})
