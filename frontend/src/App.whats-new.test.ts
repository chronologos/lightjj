// The What's New dialog, whose notes load when it opens (tutorial-content.ts is a
// chunk of its own). App checks for a new version once per page, so each test
// starts from a fresh module graph.

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'

vi.mock('./lib/api', async (orig) => {
  const real = await orig<typeof import('./lib/api')>()
  const m = await import('./testutil/mock-api')
  return { ...real, ...m.netStubs }
})
const server = vi.hoisted(() => {
  const s = { config: {} as Record<string, unknown> }
  globalThis.fetch = (async (_url: string, init?: RequestInit) =>
    new Response(init?.method ? null : JSON.stringify(s.config))) as typeof fetch
  return s
})

import { waitFor } from './testutil/wait-for'
import { APP_VERSION } from './lib/version'

const qs = (sel: string) => document.querySelector(sel)
const text = (sel: string) => qs(sel)?.textContent ?? ''
const titles = () => [...document.querySelectorAll('.welcome-feature-title')].map(e => e.textContent)
const note = (version: string) => ({ version, title: `new in ${version}`, shortcut: null, description: '' })
const escape = () => qs('.welcome-modal')!.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }))

/** What importing the notes gives. (doMock: vitest keeps one vi.mock factory's result for the whole file.) */
const notes = (load: () => Promise<ReturnType<typeof note>[]>) =>
  vi.doMock('./lib/tutorial-content', async () => ({ FEATURES: await load() }))

let unmount = () => {}
/** Opens the page as someone who last saw the notes of `seen`. */
async function open(seen: string) {
  server.config = { tutorialVersion: seen }
  const { render } = await import('@testing-library/svelte')
  const { default: App } = await import('./App.svelte')
  const { config } = await import('./lib/config.svelte')
  unmount = render(App).unmount
  await config.ready
  return config
}

beforeEach(() => { vi.resetModules(); localStorage.clear() })
afterEach(() => unmount())

describe("What's New after an update", () => {
  it('opens at once, fills with what is newer than the version last seen, and is then done', async () => {
    let arrive = () => {}
    const arrived = new Promise<void>(r => { arrive = r })
    notes(async () => { await arrived; return [note('0.6.0'), note('0.5.2'), note('0.5.0'), note('0.4.0')] })
    const config = await open('0.5.0')
    await waitFor(() => qs('.welcome-modal') !== null)
    expect(text('.welcome-header')).toBe(`What's New in lightjj v${APP_VERSION}`)
    expect(text('.welcome-features')).toContain('Loading…')

    arrive()
    await waitFor(() => titles().length > 0)
    expect(titles()).toEqual(['new in 0.6.0'])
    expect(text('.welcome-features')).not.toContain('Loading…')
    escape()
    await waitFor(() => qs('.welcome-modal') === null)
    expect(config.tutorialVersion).toBe(APP_VERSION)
  })

  it('says so when the notes cannot load, and shows them at the next launch', async () => {
    notes(async () => { throw new Error('Failed to fetch dynamically imported module') })
    const config = await open('0.5.0')
    await waitFor(() => qs('.welcome-modal [role=alert]') !== null)
    expect(text('.welcome-modal [role=alert]')).toContain("couldn't load")
    escape()
    await waitFor(() => qs('.welcome-modal') === null)
    expect(config.tutorialVersion).toBe('0.5.0')
  })

  it('goes away by itself after an update without notes', async () => {
    notes(async () => [note('0.5.0')])
    const config = await open('0.5.0')
    await waitFor(() => config.tutorialVersion === APP_VERSION)
    await waitFor(() => qs('.welcome-modal') === null)
  })

  it('a first launch shows every note', async () => {
    notes(async () => [note('0.6.0'), note('0.5.0')])
    await open('')
    await waitFor(() => titles().length > 0)
    expect(text('.welcome-header')).toBe(`Welcome to lightjj v${APP_VERSION}`)
    expect(titles()).toEqual(['new in 0.6.0', 'new in 0.5.0'])
  })
})
