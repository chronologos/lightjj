// AppShell's own MessageBar (the tab/workspace menu's results). Mounts the
// real AppShell — and the App inside it — over mock-api, plus the tab-level
// helpers the workspace menu calls.

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, fireEvent, cleanup } from '@testing-library/svelte'
import type { TabInfo, WorkspacesResponse } from './lib/api'

const shell = vi.hoisted(() => ({ updateStaleFails: false }))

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
    listTabs: async () => tabs,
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
