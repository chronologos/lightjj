// A modal owns the keyboard: Ctrl/⌘+F behind one must not open DiffPanel's
// search and pull focus out of the dialog (bug_030's class, found again in
// the bookmark dialog). handleGlobalOverrides runs before routeKeydown's modal
// gate, so it has to check for an open modal itself. With a modal open the
// key is left to the browser (not preventDefault'ed), so native find still
// searches what's on screen.

import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, fireEvent, cleanup } from '@testing-library/svelte'

vi.mock('./lib/api', async (orig) => {
  const real = await orig<typeof import('./lib/api')>()
  const m = await import('./testutil/mock-api')
  return { ...real, ...m.netStubs }
})
// config.svelte.ts fetches /api/config itself; 204 = defaults, saves no-op.
vi.stubGlobal('fetch', async () => new Response(null, { status: 204 }))

import App from './App.svelte'
import { resetMockApi } from './testutil/mock-api'
import { waitFor } from './testutil/wait-for'
import { config } from './lib/config.svelte'
import { APP_VERSION } from './lib/version'

const qs = (sel: string) => document.querySelector(sel)
const settle = () => new Promise(r => setTimeout(r, 50))
const press = (key: string, mods: { shiftKey?: boolean; metaKey?: boolean } = {}) =>
  fireEvent.keyDown(document.body, { key, ...mods })

// Press the find chord where the user is: the focused element (the dialog or
// its input), bubbling up to App's <svelte:window> router. fireEvent returns
// false when a handler called preventDefault — i.e. the browser's own find
// would NOT open.
async function find(mod: 'ctrlKey' | 'metaKey'): Promise<boolean> {
  const target = (document.activeElement as HTMLElement | null) ?? document.body
  return fireEvent.keyDown(target, { key: 'f', [mod]: true })
}

async function runPaletteCommand(label: string) {
  await press('k', { metaKey: true })
  await waitFor(() => qs('.palette') !== null)
  const input = qs('.palette-input') as HTMLInputElement
  input.value = label
  await fireEvent.input(input)
  await waitFor(() => qs('.palette-item') !== null)
  await fireEvent.keyDown(input, { key: 'Enter' })
  await waitFor(() => qs('.palette') === null)
}

async function mountApp() {
  render(App)
  await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === 3)
  await waitFor(() => qs('.detail-change-id') !== null) // diff target loaded
}

beforeEach(() => {
  resetMockApi()
  cleanup()
  config.tutorialVersion = APP_VERSION // else the welcome modal takes every key
  config.theme = 'dark'
})

describe('Ctrl/⌘+F', () => {
  it.each(['ctrlKey', 'metaKey'] as const)('with no modal open, %s+F opens the diff search', async (mod) => {
    await mountApp()
    expect(await find(mod)).toBe(false) // lightjj took it
    await waitFor(() => qs('.search-input') !== null)
    await waitFor(() => document.activeElement === qs('.search-input'))
  })

  const modals: [string, () => Promise<unknown>, string][] = [
    ['bookmark dialog (b)', () => press('b'), '.modal'],
    ['set-bookmark dialog (B)', () => press('B'), '.modal-backdrop'],
    ['git dialog (g)', () => press('g'), '.modal'],
    ['command palette (⌘K)', () => press('k', { metaKey: true }), '.palette'],
    ['file tree (F)', () => press('F'), '.ft-root'],
    ['config editor', () => runPaletteCommand('Edit config (JSON)'), '.config-modal'],
    ['welcome dialog', () => runPaletteCommand('Show welcome / keyboard shortcuts'), '.welcome-modal'],
    ['context menu', () => fireEvent.contextMenu(qs('.graph-row.node-row[data-entry="1"]')!), '.ctx-menu'],
  ]
  for (const mod of ['ctrlKey', 'metaKey'] as const) {
    it.each(modals)(`%s: ${mod}+F stays in the modal and is left to the browser`, async (_name, open, sel) => {
      await mountApp()
      await open()
      await waitFor(() => qs(sel) !== null)
      await settle() // modals focus themselves on a tick
      const focused = document.activeElement
      expect(await find(mod)).toBe(true) // not preventDefault'ed: native find runs
      await settle()
      expect(qs('.search-input')).toBeNull()
      expect(document.activeElement).toBe(focused)
      expect(qs(sel)).not.toBeNull()
    })
  }

  // Focus can leave a dialog (Tab, a click on its body) while it stays open.
  // It is still the top layer, so the find chord still isn't App's. (The
  // set-bookmark and welcome dialogs stop every key's propagation while
  // focused; this is the case that reached App.)
  it.each(modals)('%s, after focus left it: Ctrl+F still stays out of the diff', async (_name, open, sel) => {
    await mountApp()
    await open()
    await waitFor(() => qs(sel) !== null)
    await settle()
    ;(document.activeElement as HTMLElement | null)?.blur()
    expect(await find('ctrlKey')).toBe(true)
    await settle()
    expect(qs('.search-input')).toBeNull()
    expect(qs(sel)).not.toBeNull()
  })

  it('after the modal closes, Ctrl+F opens the diff search again', async () => {
    await mountApp()
    await press('b')
    await waitFor(() => qs('.modal') !== null)
    await settle()
    await find('ctrlKey')
    await press('Escape')
    await waitFor(() => qs('.modal') === null)
    expect(await find('ctrlKey')).toBe(false)
    await waitFor(() => qs('.search-input') !== null)
  })
})
