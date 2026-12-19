// Chords never run single-key bindings (isChord, keyboard-gate.ts), driven
// through the whole App: mount, press, read the mock API's call log.
//
// Ctrl/⌘ chords were always dropped by routeKeydown's hasModifier gate; Alt
// wasn't counted, so on Windows and Linux — where Alt+P arrives as key 'p' —
// Alt+P pushed, Alt+U undid, Alt+C opened the commit editor, Alt+F fetched.
// The Option-typed symbols macOS layouts produce (German Option+L = '@',
// Option+7 = '|') must keep reaching their bindings.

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
import { resetMockApi, calls, setFixtures } from './testutil/mock-api'
import type { Bookmark } from './lib/api'
import { waitFor } from './testutil/wait-for'
import { config } from './lib/config.svelte'
import { APP_VERSION } from './lib/version'

// On document.body, as a real keypress with nothing focused: App's isInInput
// needs an HTMLElement target, and the event bubbles to <svelte:window>.
const press = (key: string, mods: { altKey?: boolean; ctrlKey?: boolean; shiftKey?: boolean } = {}) =>
  fireEvent.keyDown(document.body, { key, ...mods })
const alt = (key: string) => press(key, { altKey: true })

const qs = (sel: string) => document.querySelector(sel)
const selectedEntry = () => qs('.graph-row.node-row.selected')?.getAttribute('data-entry')
const count = (method: string) => calls.filter(c => c.method === method).length
// A dropped key does nothing, synchronously or after an await. Give any
// async handler (runMutation, openDescEditor) time to reach the API first.
const settle = () => new Promise(r => setTimeout(r, 50))

async function mountApp() {
  render(App)
  await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === 3)
}

beforeEach(() => {
  resetMockApi()
  cleanup()
  config.tutorialVersion = APP_VERSION // else the welcome modal takes every key
  config.theme = 'dark'
})

describe('Alt + letter is a chord, not the letter', () => {
  // Each case: Alt+key does nothing; then the plain key does, which proves
  // the fixture was able to run the action at all.
  it.each([
    ['p', 'gitPush'],
    ['u', 'undo'],
    ['f', 'gitFetch'],
  ])('log view: Alt+%s does not call %s', async (key, method) => {
    await mountApp()
    await alt(key)
    await settle()
    expect(count(method)).toBe(0)
    await press(key)
    await waitFor(() => count(method) === 1)
  })

  it('log view: Alt+C does not open the commit editor', async () => {
    await mountApp()
    await alt('c')
    await settle()
    expect(qs('.desc-editor')).toBeNull()
    await press('c')
    await waitFor(() => qs('.desc-label')?.textContent?.trim().startsWith('Commit') === true)
  })

  it('log view: Alt+T does not toggle the theme', async () => {
    await mountApp()
    await alt('t')
    expect(config.theme).toBe('dark')
    await press('t')
    expect(config.theme).toBe('light')
  })

  it('log view: Alt+Space does not check the revision', async () => {
    await mountApp()
    await alt(' ')
    expect(qs('.graph-row.checked')).toBeNull()
    await press(' ')
    await waitFor(() => qs('.graph-row[data-entry="0"].checked') !== null)
  })

  it('log view: Alt+Shift+R does not enter rebase mode', async () => {
    await mountApp()
    await press('R', { altKey: true, shiftKey: true })
    await settle()
    expect(qs('.statusbar.rebase-active')).toBeNull()
    await press('R', { shiftKey: true })
    await waitFor(() => qs('.statusbar.rebase-active') !== null)
  })

  // BookmarksPanel claims its own d/f/t; once it lets chords pass (as it
  // should), App's router is all that stands between Alt+F and a fetch.
  it('branches view: Alt+F and Alt+T neither fetch nor toggle the theme', async () => {
    const remote = { remote: 'git', commit_id: 'kwc', description: 'wc', author_name: '', author_email: '',
      commit_ts: 0, mine: true, tracked: true, ahead: 0, behind: 0 }
    const feat: Bookmark = { name: 'feat', local: remote, remotes: [], conflict: false, synced: true, commit_id: 'kwc' }
    setFixtures({ bookmarks: [feat] })
    await mountApp()
    await press('2')
    await waitFor(() => qs('.bp-list') !== null)
    await alt('f')
    await alt('t')
    await settle()
    expect(count('gitFetch')).toBe(0)
    expect(config.theme).toBe('dark')
  })
})

describe('Option-typed symbols still reach their bindings', () => {
  it("Alt+'@' (German Mac Option+L) jumps to the working copy", async () => {
    await mountApp()
    await press('j')
    await waitFor(() => selectedEntry() === '1')
    await alt('@')
    await waitFor(() => selectedEntry() === '0')
  })

  it("Alt+'|' (German Mac Option+7) toggles split view", async () => {
    await mountApp()
    const before = config.splitView
    await alt('|')
    expect(config.splitView).toBe(!before)
    await alt('|')
    expect(config.splitView).toBe(before)
  })

  it("Alt+'}' (German Mac Option+9) steps annotations", async () => {
    await mountApp()
    await alt('}')
    await waitFor(() => qs('.message-text')?.textContent === 'No annotations on this revision')
  })
})

// Windows implements AltGr as Ctrl+Alt, but while the physical AltGr key is
// held on a layout that has one, Chrome and Firefox report every keydown
// with ctrlKey/altKey cleared and getModifierState('AltGraph') set; a key
// with no AltGr character arrives as its plain value (see isChord). Pressing
// AltGr itself sends a synthesized ControlLeft keydown, then AltRight as key
// 'AltGraph'. Replay that whole sequence: the modifier keydowns do nothing,
// an AltGr-typed symbol lands, and AltGr + a letter stays a chord.
describe('Windows AltGr: typed symbols land, letters chord', () => {
  const altGr = async (key: string, code: string) => {
    await fireEvent.keyDown(document.body, { key: 'Control', code: 'ControlLeft', ctrlKey: true })
    await fireEvent.keyDown(document.body, { key: 'AltGraph', code: 'AltRight', modifierAltGraph: true } as KeyboardEventInit)
    await fireEvent.keyDown(document.body, { key, code, modifierAltGraph: true } as KeyboardEventInit)
    await fireEvent.keyUp(document.body, { key, code, modifierAltGraph: true } as KeyboardEventInit)
    await fireEvent.keyUp(document.body, { key: 'AltGraph', code: 'AltRight', modifierAltGraph: true } as KeyboardEventInit)
    await fireEvent.keyUp(document.body, { key: 'Control', code: 'ControlLeft' })
  }

  it("AltGr+Q (German '@') jumps to the working copy", async () => {
    await mountApp()
    await press('j')
    await waitFor(() => selectedEntry() === '1')
    await altGr('@', 'KeyQ')
    await waitFor(() => selectedEntry() === '0')
  })

  it("AltGr+< (German '|') toggles split view, once", async () => {
    await mountApp()
    const before = config.splitView
    await altGr('|', 'IntlBackslash')
    expect(config.splitView).toBe(!before)
  })

  it("AltGr+9 (German '}') steps annotations", async () => {
    await mountApp()
    await altGr('}', 'Digit9')
    await waitFor(() => qs('.message-text')?.textContent === 'No annotations on this revision')
  })

  // The physical AltGr key on a layout that has one (German) is different:
  // while it is held, Chrome and Firefox report AltGraph and never Ctrl/Alt,
  // whether or not the key types anything (Chromium events_win_utils.cc
  // GetModifiersFromKeyState; Firefox KeyboardLayout.cpp
  // ModifierKeyState::Update). AltGr+P types nothing on German, so it arrives
  // as a bare 'p' with only AltGraph set — it must not push.
  it('physical AltGr+P (German, types nothing) does not push', async () => {
    await mountApp()
    await altGr('p', 'KeyP')
    await settle()
    expect(count('gitPush')).toBe(0)
  })

  // Left Ctrl + left Alt that types nothing keeps both flags: a real chord,
  // dropped like any other (Ctrl+Alt+P on a US layout must not run P's binding).
  it('a real Ctrl+Alt+P is dropped', async () => {
    await mountApp()
    await press('p', { ctrlKey: true, altKey: true })
    await settle()
    expect(count('gitPush')).toBe(0)
  })
})
