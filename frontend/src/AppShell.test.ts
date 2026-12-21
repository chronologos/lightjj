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
    listTabs: async () => shell.tabs ?? tabs,
    onTabsChanged: (cb: () => void) => { shell.tabsChanged = cb; return () => { shell.tabsChanged = null } },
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

  // The page shows tab 2 (/r-b); tab 1 was closed earlier.
  async function onB() {
    shell.tabs = [tab('0', '/r'), tab('2', '/r-b'), tab('3', '/r-c')]
    render(AppShell)
    await waitFor(() => qs('.tab[title="/r-b"]') !== null)
    await fireEvent.click(qs('.tab[title="/r-b"]')!)
    await waitFor(() => active() === '/r-b')
    expect(shell.activeBase.at(-1)).toBe('2')
  }

  // lightjj restarted on the same address: it restores b and c as 1 and 2, so
  // the page's tab 2 is c now. The page went on sending b's requests to c
  // (an Edit moved c's working copy) while its tab bar quietly showed c.
  it('follows the active workspace to its new id', async () => {
    await onB()
    shell.tabs = [tab('0', '/r'), tab('1', '/r-b'), tab('2', '/r-c')]
    shell.tabsChanged!()
    await waitFor(() => shell.activeBase.at(-1) === '1')
    await waitFor(() => active() === '/r-b')
    expect(qs('.message-bar')).toBeNull()
  })

  // Chrome answers a confirm() in a background tab without showing it, and the
  // page is usually in the background while lightjj restarts.
  it('moves the requests even when the user keeps unsaved work', async () => {
    await onB()
    shell.keepUnsaved = true
    shell.tabs = [tab('0', '/r'), tab('1', '/r-b'), tab('2', '/r-c')]
    shell.tabsChanged!()
    await waitFor(() => shell.activeBase.at(-1) === '1')
    await waitFor(() => active() === '/r-b')
    expect(qs('.message-bar.kind-warning')?.textContent).toContain('/r-b is tab 1 now')
    // The views stay keyed by workspace: leaving saves b's view under b's id.
    shell.keepUnsaved = false
    await fireEvent.click(qs('.tab[title="/r-c"]')!)
    await waitFor(() => active() === '/r-c')
    expect(shell.activeBase.at(-1)).toBe('2')
  })

  it('sends nothing anywhere when the kept work\'s workspace is gone', async () => {
    await onB()
    shell.keepUnsaved = true
    shell.tabs = [tab('0', '/r'), tab('2', '/r-c')]
    shell.tabsChanged!()
    await waitFor(() => shell.activeBase.at(-1) === 'none')
    expect(active()).toBeUndefined()
    expect(qs('.message-bar.kind-warning')?.textContent).toContain('no longer has /r-b open')
  })

  // A tab opened before the page noticed the restart: the server's id 3 is d,
  // and the page's stale list still has c as 3.
  it('opening a tab mid-restart stays on the opened tab', async () => {
    await onB()
    shell.opened = tab('3', '/r-d')
    shell.tabs = [tab('0', '/r'), tab('1', '/r-b'), tab('2', '/r-c'), tab('3', '/r-d')]
    await fireEvent.click(qs('.tab-new')!)
    await waitFor(() => qs('.tab-path-input') !== null)
    const input = qs('.tab-path-input') as HTMLInputElement
    await fireEvent.input(input, { target: { value: '/r-d' } })
    await fireEvent.keyDown(input, { key: 'Enter' })
    await waitFor(() => active() === '/r-d')
    await new Promise(r => setTimeout(r, 100)) // the follow-up GET /tabs
    expect(active()).toBe('/r-d')
    expect(shell.activeBase.at(-1)).toBe('3')
  })

  it('goes to the launch tab, and says so, when its workspace is no longer open', async () => {
    await onB()
    shell.tabs = [tab('0', '/r'), tab('1', '/r-c')]
    shell.tabsChanged!()
    await waitFor(() => active() === '/r')
    expect(shell.activeBase.at(-1)).toBe('0')
    expect(qs('.message-bar.kind-warning')?.textContent).toContain('no longer has /r-b open')
  })
})
