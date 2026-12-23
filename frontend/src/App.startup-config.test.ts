// Opening lightjj keeps what a hand-edited config.json says, also where this build
// doesn't know the value: an unknown theme id (a typo, a newer lightjj's theme) was
// saved back as "dark", and a newer tutorialVersion was lowered to this build's.
//
// A file of its own, with this one test: config loads once per module graph, from
// this fetch, and App runs its tutorial check once.

import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, fireEvent, cleanup } from '@testing-library/svelte'

vi.mock('./lib/api', async (orig) => {
  const real = await orig<typeof import('./lib/api')>()
  const m = await import('./testutil/mock-api')
  return { ...real, ...m.netStubs }
})
const { file, saves } = vi.hoisted(() => {
  const file = { theme: 'gruvbox-darkk', tutorialVersion: '999.0.0' }
  const saves: Record<string, unknown>[] = []
  globalThis.fetch = (async (_url: string, init?: RequestInit) => {
    if (init?.method !== 'POST') return new Response(JSON.stringify(file))
    saves.push(JSON.parse(init.body as string))
    return new Response(null)
  }) as typeof fetch
  return { file, saves }
})

import App from './App.svelte'
import { resetMockApi } from './testutil/mock-api'
import { waitFor } from './testutil/wait-for'
import { config } from './lib/config.svelte'
import { loadGhosttyThemes } from './lib/themes'

const qs = (sel: string) => document.querySelector(sel)
const press = (key: string, mods = {}) => fireEvent.keyDown(document.body, { key, ...mods })
/** Longer than the 500ms save debounce. */
const debounce = () => new Promise(r => setTimeout(r, 700))

async function mountApp() {
  render(App)
  await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === 3)
}

beforeEach(() => {
  resetMockApi()
  cleanup()
  saves.length = 0
})

describe('config.json at startup', () => {
  it('an unknown theme and a newer tutorialVersion are left as they are', async () => {
    await mountApp()
    await config.ready
    await loadGhosttyThemes()
    await debounce()

    expect(saves).toEqual([])
    expect(config.theme).toBe(file.theme)
    expect(config.tutorialVersion).toBe(file.tutorialVersion)
    expect(qs('.welcome-backdrop')).toBeNull()
    // Shown as dark: t switches to light, and that change is saved.
    expect(document.documentElement).not.toHaveClass('light')
    await press('t')
    await debounce()
    expect(saves).toEqual([{ theme: 'light' }])
  })
})
