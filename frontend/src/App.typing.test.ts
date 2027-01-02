// Typing is never lost to a change of the revision list, or turned into shortcuts by
// one: every way in which the list can load or change, under every editor of the diff
// panel (App's idInEdit).

import { describe, it, expect, vi, beforeEach, afterEach, beforeAll } from 'vitest'
import { render, fireEvent, cleanup } from '@testing-library/svelte'

vi.mock('./lib/api', async (orig) => {
  const real = await orig<typeof import('./lib/api')>()
  const m = await import('./testutil/mock-api')
  return { ...real, ...m.netStubs }
})
vi.stubGlobal('fetch', async () => new Response(null, { status: 204 }))

import App from './App.svelte'
import {
  resetMockApi, calls, triggerNavigate, triggerStale, setFixtures, defaultFixtures, mkRevision, setLogHandler, setApiHandler,
  setMutationError, mkInfo, mkFileChange,
} from './testutil/mock-api'
import { waitFor } from './testutil/wait-for'
import { EditorView } from '@codemirror/view'
import { ApiError } from './lib/api-error'
import type { LogEntry } from './lib/api'
import { config } from './lib/config.svelte'
import { APP_VERSION } from './lib/version'

const sleep = (ms: number) => new Promise(r => setTimeout(r, ms))
const qs = (sel: string) => document.querySelector(sel)
const press = (key: string, target: Element = document.body) => fireEvent.keyDown(target, { key })
const row = (i: number) => qs(`.graph-row.node-row[data-entry="${i}"]`)!
const rows = () => [...document.querySelectorAll('.graph-row.node-row')].map(r => r.getAttribute('data-change-id') ?? '')
const cursor = () => qs('.graph-row.node-row.selected')?.getAttribute('data-entry') ?? null
const input = () => qs('.revset-input') as HTMLInputElement
const said = () => qs('.message-text')?.textContent ?? null
const logs = () => calls.filter(c => c.method === 'log').length
const lastLog = () => calls.filter(c => c.method === 'log').at(-1)!.args[0]
const READS = /^(log|info|revsetSymbols|diff|files|description|revision|fileShow|bookmarks|workspaces|remotes|aliases|pullRequests|staleImmutable|annotations\.|docComments\.|rangeCommitIds)/
/** What ran that could change something. setFocus can't: App reports what is on
 *  screen by itself, 500 ms after that last changed, so whether the report falls
 *  within a test says how fast the machine is, and nothing of the keys typed. */
const wrote = () => calls.map(c => c.method).filter(m => !READS.test(m) && m !== 'setFocus')
const button = (scope: string, name: string) => [...document.querySelectorAll(`${scope} button`)].find(b => b.textContent?.trim() === name)

const viewTab = (name: string) => [...document.querySelectorAll('.seg-btn')].find(b => b.textContent?.includes(name))!

const DIFF = 'diff --git a/a.ts b/a.ts\n--- a/a.ts\n+++ b/a.ts\n@@ -1 +1 @@\n-a\n+b\n'
  + 'diff --git a/x.ts b/x.ts\n--- a/x.ts\n+++ b/x.ts\n@@ -1 +1 @@\n-a\n+b\n'
  + 'diff --git a/z.ts b/z.ts\n--- a/z.ts\n+++ b/z.ts\n@@ -1 +1 @@\n-a\n+b\n'
const FILES = ['a.ts', 'x.ts', 'z.ts'].map(path => mkFileChange({ path }))
const ref = { remote: '', commit_id: 'kfar', description: '', author_name: '', author_email: '', commit_ts: 0, mine: true, tracked: false, ahead: 0, behind: 0 }

interface Surface { open: () => Promise<unknown>; field: () => HTMLElement | null; type: (text: string) => unknown; text: () => string; close: () => unknown }
const area = (sel: string) => () => qs(`${sel} textarea`) as HTMLTextAreaElement | null
const inArea = (sel: string): Omit<Surface, 'open'> => ({
  field: area(sel), text: () => area(sel)()!.value, type: text => fireEvent.input(area(sel)()!, { target: { value: text } }),
  close: () => press('Escape', area(sel)()!),
})
const cm = () => qs('.cm-content') as HTMLElement | null
const doc = () => EditorView.findFromDOM(cm()!)!
/** Every editor of the diff panel, opened on the working copy (row 0). */
const SURFACES: Record<string, Surface> = {
  'the description': { ...inArea('.desc-editor'), open: () => press('e') },
  'a review comment': { ...inArea('.annotation-bubble'), open: async () => {
    await waitFor(() => qs('[data-file-path="x.ts"] .diff-file-header') !== null)
    await fireEvent.click(qs('[data-file-path="x.ts"] .diff-file-header')!, { altKey: true })
  } },
  'a file': {
    open: async () => {
      await waitFor(() => button('[data-file-path="x.ts"]', 'Edit') !== undefined)
      await fireEvent.click(button('[data-file-path="x.ts"]', 'Edit')!)
      await waitFor(() => cm() !== null)
    },
    field: cm, text: () => doc().state.doc.toString(), type: text => doc().dispatch({ changes: { from: 0, to: doc().state.doc.length, insert: text } }),
    close: () => fireEvent.click(button('.diff-file', 'Cancel')!),
  },
}
const each = Object.entries(SURFACES)

/** The working copy (row 0) changes `files`. */
function repo(files = FILES) {
  const f = defaultFixtures()
  return { info: mkInfo({ log_revset: 'builtin_log()' }), diffs: { ...f.diffs, kwc: DIFF }, files: { ...f.files, kwc: files }, bookmarks: [
    { name: 'far', conflict: false, synced: false, commit_id: 'kfar', local: ref, remotes: [{ ...ref, remote: 'origin' }] }] }
}

let ask: ReturnType<typeof vi.spyOn>
beforeEach(() => {
  resetMockApi()
  cleanup()
  config.tutorialVersion = APP_VERSION
  ask = vi.spyOn(window, 'confirm').mockReturnValue(true) as never
  setFixtures(repo())
})
afterEach(() => { config.remoteVisibility = {}; ask.mockRestore() })

const far = () => mkRevision({ change_id: 'cfar', commit_id: 'kfar' })
/** The list without the edited revision (cwc), and with it: the far one, which a jump goes to, is first. */
const without = () => [far(), mkRevision({ change_id: 'cnew', commit_id: 'knew', is_working_copy: true })]
const withIt = () => [far(), ...defaultFixtures().revisions]
/** Hold the log's next answer. */
function hold() {
  let land!: (r: () => LogEntry[]) => void
  setLogHandler(() => new Promise((res, no) => { land = r => { try { res(r()) } catch (e) { no(e) } } }))
  return (r: () => LogEntry[]) => { setLogHandler(async () => r()); land(r) }
}
async function mountApp() {
  render(App)
  await waitFor(() => rows().length === 3 && calls.some(c => c.method === 'info'))
  await sleep(0)
}
async function submit(revset: string) {
  input().focus()
  await fireEvent.input(input(), { target: { value: revset } })
  await press('Enter', input())
}
async function branches() {
  await press('2')
  await waitFor(() => qs('.bp-row .bp-name') !== null)
}
const eye = () => fireEvent.click(qs('.bp-eye')!)
const jump = () => fireEvent.click(qs('.bp-row')!)
const EYES = '(builtin_log()) | ancestors(remote_bookmarks(remote=exact:"origin"), 2)'
const JUMP = 'ancestors(bookmarks(exact:"far"), 20) | @'

interface Way { name: string; first?: () => Promise<unknown>; asks: () => unknown; filter: string; jumps?: boolean }
const WAYS: Way[] = [
  { name: 'a typed filter', asks: () => submit('none()'), filter: 'none()' },
  { name: 'a preset', asks: () => fireEvent.click([...document.querySelectorAll('.preset-chip')].find(c => c.textContent === 'WIP')!), filter: 'trunk()..@' },
  { name: 'a cleared filter', first: () => submit('mine()'), asks: () => press('Escape', input()), filter: '' },
  { name: 'a jump', first: branches, asks: jump, filter: JUMP, jumps: true },
  { name: "an agent's filter", asks: () => triggerNavigate({ revset: 'none()', change_id: 'cfar' }), filter: 'none()', jumps: true },
  { name: "a remote's eye", first: branches, asks: eye, filter: EYES },
]
const lands = [['without its revision', without], ['with it', withIt]] as const

describe('a filter that answers while someone types', () => {
  describe.each(WAYS)('$name', ({ first, asks, filter, jumps }) => {
    it.each(each.flatMap(([on, s]) => lands.flatMap(([how, list]) => [true, false].map(typed => ({ on, s, how, list, typed })))))(
      '$on stays, $how in the list (typed already: $typed)', async ({ s, list, typed }) => {
        await mountApp()
        await first?.()
        await sleep(20)
        const land = hold()
        const before = logs()
        await asks()
        await waitFor(() => logs() > before)
        await press('1')
        await fireEvent.click(row(0))
        await s.open()
        await waitFor(() => s.field() !== null && document.activeElement === s.field())
        const field = s.field()!
        if (typed) await s.type('TYPED')
        calls.length = 0
        land(list)
        await waitFor(() => rows().length === list().length)
        await sleep(80)
        // The list and its filter changed; the editor didn't.
        expect(input().value).toBe(filter)
        expect(s.field()).toBe(field)
        expect(document.activeElement).toBe(field)
        await s.type('TYPED ON')
        expect(s.text()).toBe('TYPED ON')
        expect(wrote()).toEqual([])
        expect(ask).not.toHaveBeenCalled()
        if (jumps) expect(said()).toBe('The cursor goes to cfar once you save or cancel your edit of cwc')
        else expect(said()).toBe(list === without ? 'cwc is no longer in view — its editor stays open until you save or cancel' : null)
        // What was asked for happens once it closes.
        await s.close()
        await waitFor(() => s.field() === null)
        await waitFor(() => cursor() === (jumps ? '0' : '1'))
        await sleep(20)
        expect(said()).toBeNull()
        await waitFor(() => calls.some(c => c.method === 'diff') || (!jumps && list === withIt))
        expect(logs()).toBe(0) // nothing to load again
      })
  })

  it.each(each)('one that jj rejects leaves %s in place', async (_, s) => {
    await mountApp()
    const land = hold()
    await submit('nosuch')
    await fireEvent.click(row(0))
    await s.open()
    await waitFor(() => s.field() !== null)
    const field = s.field()!
    await s.type('TYPED')
    land(() => { throw new ApiError("Revision `nosuch` doesn't exist", 500) })
    await waitFor(() => said()?.includes("doesn't exist") === true)
    await sleep(50)
    expect([s.field(), document.activeElement, s.text()]).toEqual([field, field, 'TYPED'])
    expect(wrote().filter(m => m !== 'edit')).toEqual([])
  })
})

describe('what nobody at this window asked for', () => {
  const elsewhere = () => { config.remoteVisibility = { '/test/repo': { origin: { visible: true } } } }

  it.each(each.flatMap(([on, s]) => lands.map(([how, list]) => ({ on, s, how, list }))))(
    "another window's eye is followed, and $on stays, $how in the list", async ({ s, list }) => {
      await mountApp()
      await s.open()
      await waitFor(() => s.field() !== null)
      const field = s.field()!
      await s.type('TYPED')
      setLogHandler(async () => list())
      calls.length = 0
      elsewhere()
      await waitFor(() => rows().length === list().length)
      await sleep(80)
      expect([lastLog(), input().value]).toEqual([EYES, EYES])
      expect([s.field(), document.activeElement, s.text()]).toEqual([field, field, 'TYPED'])
      expect(wrote()).toEqual([])
      expect(ask).not.toHaveBeenCalled()
    })

  it('a filter being typed stays in its box when another window changes the list', async () => {
    await mountApp()
    input().focus()
    await fireEvent.input(input(), { target: { value: 'author(' } })
    elsewhere()
    await waitFor(() => lastLog() === EYES)
    await sleep(20)
    expect(input().value).toBe('author(')
    expect(document.activeElement).toBe(input())
  })

  const GONE: [string, () => LogEntry[]][] = [
    ['abandoned', without],
    ['made divergent', () => [far(), mkRevision({ change_id: 'cnew', commit_id: 'knew', is_working_copy: true }),
      mkRevision({ change_id: 'cwc', commit_id: 'k1', divergent: true }), mkRevision({ change_id: 'cwc', commit_id: 'k2', divergent: true })]],
  ]
  it.each(each.flatMap(([on, s]) => GONE.map(([how, list]) => ({ on, s, how, list }))))(
    '$on stays when its revision is $how in a terminal', async ({ s, list }) => {
      await mountApp()
      await s.open()
      await waitFor(() => s.field() !== null)
      const field = s.field()!
      await s.type('TYPED')
      setFixtures({ revisions: list() })
      calls.length = 0
      triggerStale('op-gone')
      await waitFor(() => rows().length === list().length)
      await sleep(80)
      expect([s.field(), document.activeElement, s.text()]).toEqual([field, field, 'TYPED'])
      expect(said()).toBe('cwc is no longer in view — its editor stays open until you save or cancel')
      // No row stands in for it, so no key acts on another revision than the panel shows.
      expect(cursor()).toBeNull()
      expect([...document.querySelectorAll<HTMLButtonElement>('.describe-btn, .edit-parents-btn')].filter(b => !b.disabled)).toEqual([])
      // Said once, however often the list loads after it.
      await fireEvent.click(qs('.message-dismiss, .message-bar .close-btn')!)
      triggerStale('op-more')
      await waitFor(() => logs() >= 2)
      await sleep(30)
      expect([said(), s.field()]).toEqual([null, field])
      await s.close()
      await waitFor(() => cursor() === '1')
      expect(s.field()).toBeNull()
    })

  // A divergent row is known by its commit, so a rewrite takes that away too, with
  // the change still in the list. The editor belongs to neither copy that is left.
  it.each(each)('%s stays when its copy of a divergent change is rewritten in a terminal', async (on, s) => {
    const f = defaultFixtures()
    const copy = (commit_id: string) => mkRevision({ change_id: 'cwc', commit_id, divergent: true })
    const copies = (...ids: string[]) => [...ids.map(copy), mkRevision({ change_id: 'cnew', commit_id: 'knew', is_working_copy: true })]
    setFixtures({ revisions: copies('k1', 'k2'), diffs: { ...f.diffs, k1: DIFF }, files: { ...f.files, k1: FILES } })
    await mountApp()
    await fireEvent.click(row(0))
    await waitFor(() => cursor() === '0')
    await sleep(100) // its diff
    await s.open()
    await waitFor(() => s.field() !== null)
    const field = s.field()!
    await s.type('TYPED')
    setFixtures({ revisions: copies('k1b', 'k2') })
    triggerStale('op-rewritten')
    await waitFor(() => said() === 'k1 is no longer in view — its editor stays open until you save or cancel')
    await sleep(80)
    expect([s.field(), document.activeElement, s.text(), cursor()]).toEqual([field, field, 'TYPED', null])
    if (on !== 'the description') return
    // Saved, it names the commit that it was opened on, never a copy that is there now.
    calls.length = 0
    setMutationError('describe', new ApiError('k1 changed since you opened it', 409, 'revision_changed'))
    await fireEvent.keyDown(s.field()!, { key: 'Enter', metaKey: true })
    await waitFor(() => calls.some(c => c.method === 'describe'))
    expect(calls.filter(c => c.method === 'describe').map(c => c.args[0])).toEqual(['k1'])
    await sleep(30)
    expect(s.text()).toBe('TYPED')
  })

  it('its revision back in the list, the editor is an ordinary one again', async () => {
    const s = SURFACES['the description']
    await mountApp()
    await s.open()
    await waitFor(() => s.field() !== null)
    await s.type('TYPED')
    setFixtures({ revisions: without() })
    triggerStale('op-gone')
    await waitFor(() => said()?.includes('no longer in view') === true)
    setFixtures({ revisions: defaultFixtures().revisions })
    triggerStale('op-undone')
    await waitFor(() => rows().length === 3)
    await waitFor(() => cursor() === '0' && said() === null)
    expect(s.text()).toBe('TYPED')
    await s.close()
    await waitFor(() => s.field() === null)
    await sleep(20)
    expect(cursor()).toBe('0')
  })

  it('a save refused for a revision that is gone keeps the text', async () => {
    const s = SURFACES['the description']
    await mountApp()
    await s.open()
    await waitFor(() => s.field() !== null)
    await s.type('TYPED')
    setFixtures({ revisions: without() })
    triggerStale('op-gone')
    await waitFor(() => rows().length === 2)
    setMutationError('describe', new ApiError("cwc isn't in the repo any more", 409, 'hidden_revision'))
    await fireEvent.keyDown(s.field()!, { key: 'Enter', metaKey: true })
    await waitFor(() => said()?.includes("isn't in the repo") === true)
    expect(calls.filter(c => c.method === 'describe').map(c => c.args.slice(0, 3))).toEqual([['cwc', 'TYPED', 'kwc']])
    await sleep(30)
    expect(s.text()).toBe('TYPED')
  })
})

describe('what the user asks for with an editor open', () => {
  // The reload puts the cursor on @, so an editor there has nothing to be let go for.
  it('a filter submitted over an open description editor lets go of it once it answers', async () => {
    const s = SURFACES['the description']
    await mountApp()
    await fireEvent.click(row(1))
    await waitFor(() => cursor() === '1')
    await sleep(100) // its diff
    await s.open()
    await waitFor(() => s.field() !== null)
    setLogHandler(async () => without())
    await submit('none()')
    await waitFor(() => rows().length === 2)
    await waitFor(() => s.field() === null && cursor() === '1')
  })

  it('but typed in again before the answer, it stays', async () => {
    const s = SURFACES['the description']
    await mountApp()
    await fireEvent.click(row(1))
    await waitFor(() => cursor() === '1')
    await sleep(100) // its diff
    await s.open()
    await waitFor(() => s.field() !== null)
    const land = hold()
    await submit('none()')
    await s.type('TYPED')
    input().focus() // the text counts, not only the focus
    land(without)
    await waitFor(() => rows().length === 2)
    await sleep(50)
    expect(s.text()).toBe('TYPED')
  })

  it('a row picked while an editor is held is where the cursor stays', async () => {
    const s = SURFACES['the description']
    await mountApp()
    await s.open()
    await waitFor(() => s.field() !== null)
    await s.type('TYPED')
    setFixtures({ revisions: [...without(), ...defaultFixtures().revisions.slice(1)] })
    triggerStale('op-gone')
    await waitFor(() => rows().length === 4)
    await fireEvent.click(row(2))
    await waitFor(() => s.field() === null)
    expect(said()).toContain('Description draft for cwc is hidden')
    triggerStale('op-more')
    await waitFor(() => logs() >= 3)
    await sleep(30)
    expect(cursor()).toBe('2')
  })
})

describe('an editor that is held stops being in use', () => {
  const s = SURFACES['a file']
  /** A file editor with nothing typed in it, held on cwc while a jump to cfar waits. */
  async function jumpWaits() {
    await mountApp()
    await branches()
    const land = hold()
    const before = logs()
    await jump()
    await waitFor(() => logs() > before)
    await press('1')
    await fireEvent.click(row(0))
    await s.open()
    land(withIt)
    await waitFor(() => said()?.startsWith('The cursor goes to cfar') === true)
  }
  const leave = () => (document.activeElement as HTMLElement).blur()

  it('another view hides the draft of a revision that is gone, and says so', async () => {
    const s = SURFACES['the description']
    await mountApp()
    await s.open()
    await waitFor(() => s.field() !== null)
    await s.type('TYPED')
    setFixtures({ revisions: without() })
    triggerStale('op-gone')
    await waitFor(() => said()?.includes('no longer in view') === true)
    leave()
    await press('2')
    await waitFor(() => s.field() === null)
    await sleep(30)
    expect(said()).toContain('Description draft for cwc is hidden')
    await fireEvent.click(qs('[aria-label^="Show details"]')!)
    expect(qs('.message-details')?.textContent).toContain('TYPED')
  })

  it('the next load closes it, and its message goes too', async () => {
    await mountApp()
    await s.open()
    setFixtures({ revisions: without() })
    triggerStale('op-gone')
    await waitFor(() => said()?.includes('no longer in view') === true)
    leave()
    triggerStale('op-more')
    await waitFor(() => s.field() === null)
    await sleep(30)
    expect([said(), cursor()]).toEqual([null, '1'])
  })

  it('the next load takes the jump that waited', async () => {
    await jumpWaits()
    leave()
    const before = logs()
    triggerStale('op-more')
    await waitFor(() => logs() > before)
    await sleep(80)
    expect([said(), cursor(), s.field()]).toEqual([null, '0', null])
  })

  /** A jump waits for an idle editor, and `open` starts something that acts on the
   *  cursor's row while a reload is out. The reload lands beneath it. */
  async function landsBeneath(open: () => Promise<unknown>) {
    await jumpWaits()
    leave()
    const land = hold()
    const before = logs()
    triggerStale('op-more')
    await waitFor(() => logs() > before)
    await open()
    await sleep(50)
    land(withIt)
    await sleep(80)
  }
  const pick = async (mode: string) => { await press(mode); await sleep(30); await press('j'); await sleep(0) }
  const taken = () => waitFor(() => cursor() === '0' && s.field() === null && said() === null)

  it('but not under a squash, whose destination the cursor is', async () => {
    await landsBeneath(() => pick('S'))
    expect([cursor(), s.field() !== null]).toEqual(['3', true])
    await press('Enter')
    await waitFor(() => calls.some(c => c.method === 'squash'))
    expect(calls.find(c => c.method === 'squash')!.args[1]).toBe('ctrunk')
    await waitFor(() => cursor() === '0') // the jump, now that the squash is done
  })

  it('nor under a rebase', async () => {
    await landsBeneath(() => press('R'))
    expect([cursor(), s.field() !== null]).toEqual(['1', true])
    await press('Escape')
    await taken()
  })

  it.each(['g', 'b', 'B'])("nor under a dialog (%s), which acts on the cursor's change", async key => {
    await landsBeneath(() => press(key))
    expect([cursor(), said()?.startsWith('The cursor goes to cfar')]).toEqual(['1', true])
    await press('Escape', document.activeElement!)
    await taken()
  })

  it('nor when its editor is cancelled beside a squash', async () => {
    await jumpWaits()
    leave()
    await pick('S')
    await s.close()
    await waitFor(() => s.field() === null)
    await sleep(30)
    expect(cursor()).toBe('3')
    expect(said()).toBeNull() // there is no editor to save or cancel any more
    await press('Escape')
    await taken()
  })

  it('nor when its save is done under a dialog', async () => {
    let saved!: () => void
    setApiHandler('fileWrite', () => new Promise(r => { saved = () => r({ output: '' }) }))
    await jumpWaits()
    await s.type('TYPED')
    await fireEvent.click(button('[data-file-path="x.ts"]', 'Save')!)
    await waitFor(() => saved !== undefined)
    leave()
    await press('g')
    expect(qs('.modal')).not.toBeNull()
    saved()
    await waitFor(() => s.field() === null)
    await sleep(80)
    expect(cursor()).toBe('1')
    await press('Escape', document.activeElement!)
    await taken()
  })

  // The palette closes before what it starts has opened its field, so the jump
  // that waited beneath it must not go ahead in between and call that off.
  const palette = async (label?: string) => {
    if (!label) { await fireEvent.keyDown(document.body, { key: 'k', ctrlKey: true }); await waitFor(() => qs('.palette-input') !== null); return }
    await fireEvent.input(qs('.palette-input')!, { target: { value: label } })
    await sleep(0)
    await press('Enter', qs('.palette-input')!)
  }
  const letters = async (text: string) => { for (const key of text) { await press(key, document.activeElement!); await sleep(0) } }
  const typing = () => document.activeElement!.matches('input, textarea')

  it.each(['Edit description', 'Commit working copy', 'Focus revset filter', 'Set bookmark'])(
    'nor before what the palette starts (%s) has its field, which keeps what is typed', async label => {
      await landsBeneath(() => palette())
      await palette(label)
      await waitFor(typing)
      const field = document.activeElement
      await sleep(50)
      await letters('newundopolish')
      expect([document.activeElement === field && field!.isConnected, wrote()]).toEqual([true, []])
    })

  it.each(['Edit description', 'Commit working copy'])('nor before the editor that the palette opens (%s) has closed', async label => {
    await landsBeneath(() => palette())
    await palette(label)
    const desc = SURFACES['the description']
    await waitFor(() => desc.field() !== null)
    await sleep(50)
    expect(cursor()).toBe('1')
    await desc.close()
    await waitFor(() => cursor() === '0' && desc.field() === null)
  })

  it("nor for good, if that editor's text can't be read", async () => {
    await landsBeneath(() => palette())
    setApiHandler('description', () => Promise.reject(new Error('no answer')))
    await palette('Edit description')
    await waitFor(() => cursor() === '0' && s.field() === null)
    expect(said()).toContain("Couldn't read the description")
  })

  it("nor before another file's editor, asked for while the first one's save was out", async () => {
    let saved!: () => void
    setApiHandler('fileWrite', () => new Promise(r => { saved = () => r({ output: '' }) }))
    await jumpWaits()
    await s.type('TYPED')
    await fireEvent.click(button('[data-file-path="x.ts"]', 'Save')!)
    await waitFor(() => saved !== undefined)
    let read!: () => void
    setApiHandler('fileShow', () => new Promise(r => { read = () => r({ content: 'other\n' }) }))
    await fireEvent.click(button('[data-file-path="z.ts"]', 'Edit')!)
    await waitFor(() => read !== undefined)
    saved()
    await waitFor(() => s.field() === null)
    await sleep(80)
    read()
    await waitFor(() => s.field() !== null)
    expect([cursor(), s.text()]).toEqual(['1', 'other\n'])
    doc().focus()
    await s.close()
    await waitFor(() => cursor() === '0')
  })

  it('nor once a squash has ended, if the user asked for another list before it', async () => {
    await jumpWaits()
    leave()
    const land = hold()
    const before = logs()
    await submit('mine()')
    leave()
    await waitFor(() => logs() > before)
    await press('S')
    land(withIt)
    await sleep(80)
    await press('Escape')
    await sleep(80)
    expect([said(), cursor()]).toEqual([null, '2']) // where the squash had it
  })

  it('a dialog that nothing landed beneath leaves the editor open', async () => {
    await jumpWaits()
    leave()
    await press('g')
    await press('Escape', document.activeElement!)
    await sleep(50)
    expect([cursor(), s.field() !== null, said()?.startsWith('The cursor goes to cfar')]).toEqual(['1', true, true])
  })

  it('but not once the user has asked for another list', async () => {
    await jumpWaits()
    // A reload is on its way when the filter is submitted, and is answered first.
    const late = hold()
    const before = logs()
    triggerStale('op-more')
    await waitFor(() => logs() > before)
    const land = hold()
    await submit('mine()')
    await waitFor(() => logs() > before + 1)
    late(withIt)
    await sleep(20)
    land(withIt)
    await waitFor(() => s.field() === null || said() === null)
    await sleep(80)
    expect([said(), cursor()]).toEqual([null, '1'])
  })
})

// The editor has been asked for, and still reads what it opens with.
describe('an editor on its way', () => {
  const desc = SURFACES['the description']
  const s = SURFACES['a file']
  /** `e`, or Edit on a file, whose text isn't back yet. */
  async function asked(method: 'description' | 'fileShow') {
    let read!: () => void
    setApiHandler(method, () => new Promise(r => { read = () => r({ description: 'its text', content: 'its text' }) }))
    if (method === 'description') await press('e')
    else await fireEvent.click(button('[data-file-path="x.ts"]', 'Edit')!)
    await waitFor(() => read !== undefined)
    return read
  }

  it.each(lands)('is not called off by a reload (%s)', async (_, list) => {
    await mountApp()
    const read = await asked('description')
    const before = logs()
    setFixtures({ revisions: list() })
    triggerStale('op-new')
    await waitFor(() => logs() > before)
    await sleep(80)
    read()
    await waitFor(() => desc.field() !== null)
    expect(desc.text()).toBe('its text')
  })

  it.each([['description', desc], ['fileShow', s]] as const)('is not called off by a jump that was asked for before it (%s)', async (method, surface) => {
    await mountApp()
    await branches()
    const land = hold()
    const before = logs()
    await jump()
    await waitFor(() => logs() > before)
    await press('1')
    await fireEvent.click(row(0))
    await waitFor(() => button('[data-file-path="x.ts"]', 'Edit') !== undefined)
    const read = await asked(method)
    land(withIt)
    await waitFor(() => said()?.startsWith('The cursor goes to cfar') === true)
    read()
    await waitFor(() => surface.field() !== null)
    expect(cursor()).toBe('1')
    // It has the focus, so nothing that loads now takes it away either.
    expect(document.activeElement).toBe(surface.field())
    const loads = logs()
    triggerStale('op-more')
    await waitFor(() => logs() > loads)
    await sleep(80)
    expect([cursor(), surface.field() !== null]).toEqual(['1', true])
    await surface.close()
    await waitFor(() => cursor() === '0')
  })

  it('is given up for another view, and nothing says that it stays', async () => {
    await mountApp()
    const read = await asked('description')
    setFixtures({ revisions: without() })
    triggerStale('op-gone')
    await waitFor(() => said()?.includes('no longer in view') === true)
    await fireEvent.click(viewTab('Branches'))
    await waitFor(() => cursor() === '1')
    expect(said()).toBeNull()
    read()
    await press('1')
    await sleep(50)
    expect(desc.field()).toBeNull()
  })

  it('is given up for another list that the user asks for meanwhile', async () => {
    await mountApp()
    await fireEvent.click(row(1))
    await sleep(100) // its diff is shown
    const read = await asked('description')
    await submit('mine()')
    await waitFor(() => cursor() === '0') // the working copy
    read()
    await sleep(50)
    expect(desc.field()).toBeNull()
  })
})

/** The keys as a browser delivers them: to whatever has the focus, and unless a
 *  handler refuses, as text to the field that has it once the handlers have run. */
async function typeKeys(text: string) {
  for (const key of text) {
    if (!await press(key, document.activeElement!)) continue
    const at = document.activeElement!
    if (at instanceof HTMLTextAreaElement || at instanceof HTMLInputElement) {
      at.setRangeText(key, at.selectionStart!, at.selectionEnd!, 'end')
      await fireEvent.input(at)
    } else if (at.matches('.cm-content')) {
      const view = EditorView.findFromDOM(at as HTMLElement)!
      view.dispatch(view.state.replaceSelection(key))
    }
    await sleep(0)
  }
}
const standIn = () => qs('.type-ahead textarea') as HTMLTextAreaElement | null
const CONFLICT = ['<<<<<<<', '+++++++ s1', 'OURS', '------- base', 'BASE', '+++++++ s2', 'THEIRS', '>>>>>>>', ''].join('\n')
/** x.ts has a conflict in the working copy. */
function conflicted() {
  setFixtures(repo(FILES.map(x => x.path === 'x.ts' ? { ...x, conflict: true, conflict_sides: 2 } : x)))
  setApiHandler('fileShow', async () => ({ content: CONFLICT }))
}
const onFile = async (name: string) => {
  await waitFor(() => button('[data-file-path="x.ts"]', name) !== undefined)
  await fireEvent.click(button('[data-file-path="x.ts"]', name)!)
}
const fromPalette = async (label: string) => {
  await fireEvent.keyDown(document.body, { key: 'k', ctrlKey: true })
  await waitFor(() => qs('.palette-input') !== null)
  await fireEvent.input(qs('.palette-input')!, { target: { value: label } })
  await sleep(0)
  await press('Enter', qs('.palette-input')!)
}

// Letters that would push, undo, start a new revision or a mode, and Enter-free, so
// that every one of them is seen to be text.
const LETTERS = 'punSRdg 12?'

describe('typed for an editor before it is there', () => {
  // CodeMirror measures once it has the focus; jsdom has no layout.
  beforeAll(() => {
    Range.prototype.getClientRects ??= () => [] as unknown as DOMRectList
    Range.prototype.getBoundingClientRect ??= () => new DOMRect()
  })
  const desc = SURFACES['the description']
  const file = SURFACES['a file']
  interface Asks { reads: string; answer: object; open: () => unknown; field: () => HTMLElement | null; text: () => string; before?: () => void }
  const ASKS: Record<string, Asks> = {
    'e': { ...desc, reads: 'description', answer: { description: 'was' }, open: () => press('e') },
    'the palette': { ...desc, reads: 'description', answer: { description: 'was' }, open: () => fromPalette('Edit description') },
    'Commit': { ...desc, reads: 'description', answer: { description: 'was' }, open: () => fromPalette('Commit working copy') },
    'Edit on a file': { ...file, reads: 'fileShow', answer: { content: 'was' }, open: () => onFile('Edit') },
    'Merge on a file': { ...file, reads: 'fileShow', answer: { content: CONFLICT }, open: () => onFile('⧉ Merge'), before: conflicted,
      text: () => EditorView.findFromDOM(qs('.merge-center .cm-editor, .merge-panel .cm-editor:has([contenteditable="true"])') as HTMLElement)!.state.doc.toString() },
  }
  const asks = Object.entries(ASKS)
  /** Asked for, and its text not back yet. */
  async function asked(a: Asks) {
    a.before?.()
    await mountApp()
    let read!: (fails?: boolean) => void
    setApiHandler(a.reads, () => new Promise((res, no) => { read = fails => fails ? no(new Error('no answer')) : res(a.answer) }))
    await a.open()
    await waitFor(() => read !== undefined)
    await sleep(0)
    calls.length = 0
    return (fails?: boolean) => read(fails)
  }

  it.each(asks)('is in it once it opens, and ran nothing (%s)', async (_, a) => {
    const read = await asked(a)
    await typeKeys(LETTERS)
    expect([wrote(), qs('.modal'), qs('.mode-badge'), standIn()?.value]).toEqual([[], null, null, LETTERS])
    read()
    await waitFor(() => standIn() === null && a.field() !== null)
    expect(a.text().replaceAll(LETTERS, '')).not.toBe(a.text())
    await typeKeys('pun')
    expect(a.text()).toContain(`${LETTERS}pun`)
    expect(wrote()).toEqual([])
    expect(ask).not.toHaveBeenCalled()
  })

  it.each(asks)('Escape calls the editor off, and the keyboard is the page\'s again (%s)', async (_, a) => {
    const read = await asked(a)
    await press('Escape', document.activeElement!)
    await waitFor(() => standIn() === null)
    read()
    await sleep(80)
    expect(a.field()).toBeNull()
    expect(ask).not.toHaveBeenCalled()
    await press('j')
    await waitFor(() => cursor() === '1')
  })

  it.each(asks)('a read that fails gives the keyboard back (%s)', async (_, a) => {
    const read = await asked(a)
    read(true)
    await waitFor(() => standIn() === null)
    expect(a.field()).toBeNull()
    expect(document.body.textContent).toContain('no answer')
    await press('j')
    await waitFor(() => cursor() === '1')
  })

  it.each(asks)('what was typed outlives a read that fails, and goes into the editor asked for next (%s)', async (_, a) => {
    const read = await asked(a)
    await typeKeys('pun')
    read(true)
    await waitFor(() => qs('.type-ahead.failed') !== null)
    expect(standIn()!.value).toBe('pun')
    await typeKeys('!')
    // Beside the box the keys are the page's again.
    standIn()!.blur()
    setApiHandler(a.reads, async () => a.answer)
    await a.open()
    await waitFor(() => a.field() !== null)
    await waitFor(() => standIn() === null)
    expect(a.text()).toContain('pun!')
    expect(wrote()).toEqual([])
  })

  it('Escape asks before it drops what was typed, also pressed beside it', async () => {
    const read = await asked(ASKS.e)
    await typeKeys('pun')
    ask.mockReturnValue(false)
    await press('Escape', standIn()!)
    expect(ask).toHaveBeenCalledExactlyOnceWith('Discard unsaved changes to the description?')
    expect(standIn()?.value).toBe('pun')
    ask.mockReturnValue(true)
    standIn()!.blur()
    await press('Escape')
    await waitFor(() => standIn() === null)
    read()
    await sleep(50)
    expect(desc.field()).toBeNull()
  })

  it.each([['another revision', () => fireEvent.click(row(1))], ['another view', () => fireEvent.click(viewTab('Branches'))]])(
    '%s asks for it too, and then calls the editor off', async (_, leave) => {
      const read = await asked(ASKS.e)
      await typeKeys('pun')
      ask.mockReturnValue(false)
      await leave()
      await sleep(20)
      expect([ask.mock.calls.length, cursor(), standIn()?.value]).toEqual([1, '0', 'pun'])
      ask.mockReturnValue(true)
      await leave()
      await waitFor(() => standIn() === null)
      read()
      await sleep(50)
      expect(desc.field()).toBeNull()
      expect(wrote()).toEqual([])
    })

  it.each(asks)('letters typed after a second read that fails are text too (%s)', async (_, a) => {
    const read = await asked(a)
    await typeKeys('one ')
    read(true)
    await waitFor(() => qs('.type-ahead.failed') !== null)
    standIn()!.blur()
    await a.open()
    await waitFor(() => qs('.type-ahead:not(.failed)') !== null)
    await sleep(0)
    expect(standIn()!.value).toBe('one ')
    read(true)
    await waitFor(() => qs('.type-ahead.failed') !== null)
    await typeKeys(LETTERS)
    expect([standIn()!.value, wrote(), qs('.modal')]).toEqual([`one ${LETTERS}`, [], null])
  })

  it('Tab stays in it: the next letters are not for the filter', async () => {
    const read = await asked(ASKS['Edit on a file'])
    await typeKeys('pun')
    expect(await press('Tab', standIn()!)).toBe(false) // false: the browser doesn't move the focus
    read(true)
    await waitFor(() => qs('.type-ahead.failed') !== null)
    expect(await press('Tab', standIn()!)).toBe(true)
  })

  it('a key pressed after a click beside it is for the editor all the same', async () => {
    const read = await asked(ASKS.e)
    await typeKeys('a')
    standIn()!.blur()
    await typeKeys('pun')
    expect([standIn()?.value, wrote()]).toEqual(['apun', []])
    read()
    await waitFor(() => desc.field() !== null)
    expect(desc.text()).toContain('apun')
  })

  it('it has the focus when it opens, also after a click on something else that takes that', async () => {
    const read = await asked(ASKS.e)
    ;(row(0) as HTMLElement).focus()
    expect(document.activeElement).toBe(row(0))
    read()
    await waitFor(() => desc.field() !== null)
    await typeKeys('pun')
    expect([desc.text().includes('pun'), wrote()]).toEqual([true, []])
  })

  /** Edit on x.ts, whose read is still out, then on z.ts. */
  async function two() {
    await mountApp()
    const reads: ((fails?: boolean) => void)[] = []
    setApiHandler('fileShow', (_rev, path) => new Promise((res, no) => { reads.push(fails => fails ? no(new Error('no answer')) : res({ content: path as string })) }))
    await onFile('Edit')
    await waitFor(() => reads.length === 1)
    await typeKeys('for x ')
    return reads
  }
  const content = (path: string) => { const el = qs(`[data-file-path="${path}"] .cm-content`) as HTMLElement | null; return el && EditorView.findFromDOM(el)!.state.doc.toString() }
  it('of two files that both fail, the box with the text kept for the first has the keys', async () => {
    const reads = await two()
    reads[0](true)
    await waitFor(() => qs('.type-ahead.failed') !== null)
    await fireEvent.click(button('[data-file-path="z.ts"]', 'Edit')!)
    await waitFor(() => reads.length === 2)
    reads[1](true)
    await waitFor(() => qs('.type-ahead.failed') !== null)
    await typeKeys('pun')
    expect([standIn()!.value, wrote()]).toEqual(['for x pun', []])
  })
  it.each([true, false])('of two files, what is typed goes to the one asked for last (the first one failed: %s)', async fails => {
    const reads = await two()
    if (fails) { reads[0](true); await waitFor(() => qs('.type-ahead.failed') !== null) }
    await fireEvent.click(button('[data-file-path="z.ts"]', 'Edit')!)
    await waitFor(() => reads.length === 2)
    await typeKeys('for z ')
    reads[1]()
    await waitFor(() => content('z.ts') !== null)
    await sleep(30)
    await typeKeys('more ')
    expect([content('z.ts'), standIn()?.value]).toEqual(['for z more z.ts', 'for x '])
    if (fails) return
    reads[0]()
    await waitFor(() => content('x.ts') !== null)
    await sleep(30)
    await typeKeys('z')
    expect([content('x.ts'), content('z.ts'), standIn()]).toEqual(['for x x.ts', 'for z more zz.ts', null])
  })

  it('Merge on a file that only the open raw editor can take: that keeps its text, and gets what was typed', async () => {
    conflicted()
    setApiHandler('fileShow', async () => ({ content: 'raw\n' }))
    await mountApp()
    await onFile('Edit')
    await waitFor(() => content('x.ts') !== null)
    await typeKeys('one ')
    ;(document.activeElement as HTMLElement).blur()
    const reads: (() => void)[] = []
    setApiHandler('fileShow', () => new Promise(r => { reads.push(() => r({ content: 'changed outside\n' })) }))
    triggerStale('op-new')
    await onFile('⧉ Merge')
    await waitFor(() => reads.length === 1)
    await typeKeys('two ')
    reads[0]()
    await waitFor(() => reads.length === 2) // for the raw editor, once the merge editor's code has loaded
    reads[1]()
    await waitFor(() => standIn() === null)
    await typeKeys('three')
    expect([content('x.ts'), wrote()]).toEqual(['one two threeraw\n', []])
  })

  it('it waits for the palette, and has the focus once that closes', async () => {
    const read = await asked(ASKS.e)
    await typeKeys('a')
    await fireEvent.keyDown(document.activeElement!, { key: 'k', ctrlKey: true })
    await waitFor(() => document.activeElement === qs('.palette-input'))
    read()
    await waitFor(() => desc.field() !== null)
    await sleep(30)
    await typeKeys('q')
    expect((qs('.palette-input') as HTMLInputElement).value).toBe('q')
    await press('Escape', document.activeElement!)
    await waitFor(() => qs('.palette-input') === null)
    await sleep(0)
    await typeKeys('pun')
    expect([desc.text().includes('apun'), wrote()]).toEqual([true, []])
  })

  it('Commit from the merge view, which unsaved work keeps, asks for no editor', async () => {
    setApiHandler('conflicts', async () => [{ commit_id: 'kmid', change_id: 'cmid', description: 'x', files: [{ path: 'a.go', sides: 2 }] }])
    setApiHandler('fileShow', async () => ({ content: CONFLICT }))
    await mountApp()
    await fireEvent.click(viewTab('Merge'))
    await waitFor(() => qs('.cq-item') !== null)
    await fireEvent.click(qs('.cq-item')!)
    await waitFor(() => qs('.merge-btn-ours') !== null)
    await fireEvent.click(qs('.merge-btn-ours')!)
    ask.mockReturnValue(false)
    await fromPalette('Commit working copy')
    await sleep(50)
    expect([ask.mock.calls.length, qs('.merge-panel') !== null, standIn()]).toEqual([1, true, null])
  })

  it('the focus stays in another field that the user went to', async () => {
    const read = await asked(ASKS.e)
    await typeKeys('a')
    input().focus()
    await typeKeys('mine')
    read()
    await waitFor(() => desc.field() !== null)
    await sleep(50)
    expect(document.activeElement).toBe(input())
    expect([input().value, desc.text().includes('a')]).toEqual(['mine', true])
  })

  it('called off while @ moves for a file of another revision: says that it moved, and opens nothing', async () => {
    const f = defaultFixtures()
    setFixtures({ diffs: { ...f.diffs, kmid: DIFF }, files: { ...f.files, kmid: FILES } })
    await mountApp()
    await fireEvent.click(row(1))
    let moved!: () => void
    setApiHandler('edit', () => new Promise(r => { moved = () => r({ output: '' }) }))
    await onFile('Edit')
    await waitFor(() => moved !== undefined)
    await press('Escape', document.activeElement!)
    moved()
    await waitFor(() => document.body.textContent!.includes('Working copy moved to cmid to edit x.ts'))
    await sleep(50)
    expect(file.field()).toBeNull()
  })
})

describe('an open editor', () => {
  it.each([each[0], each[2]])('has the focus back once the palette or a dialog over it closes (%s)', async (_, s) => {
    await mountApp()
    await s.open()
    await waitFor(() => s.field() !== null)
    s.field()!.focus()
    await fireEvent.keyDown(s.field()!, { key: 'k', ctrlKey: true })
    await waitFor(() => document.activeElement === qs('.palette-input'))
    await press('Escape', document.activeElement!)
    await waitFor(() => qs('.palette-input') === null)
    await sleep(0)
    await typeKeys('pun')
    expect([s.text().includes('pun'), wrote()]).toEqual([true, []])
  })

  it('but not when the palette started a mode, which has the keys', async () => {
    const s = SURFACES['a file']
    await mountApp()
    await s.open()
    await fromPalette('Rebase revision')
    await waitFor(() => qs('.mode-badge') !== null)
    await sleep(20)
    expect(document.activeElement).not.toBe(s.field())
  })

  it('a click on the header of its file leaves it open', async () => {
    const s = SURFACES['a file']
    await mountApp()
    await s.open()
    await s.type('TYPED')
    await fireEvent.click(qs('[data-file-path="x.ts"] .diff-file-header')!)
    await sleep(20)
    expect(s.text()).toBe('TYPED')
  })
})

describe('typed while a save is out', () => {
  /** A write that is held; `with` its new commit. */
  function held(method: string) {
    const done: (() => void)[] = []
    setApiHandler(method, () => new Promise(r => { done.push(() => r({ output: '', commit_id: `kwc${done.length + 1}` })) }))
    return done
  }
  const writes = () => calls.filter(c => c.method === 'fileWrite').map(c => [c.args[1], (c.args[2] as { baseCommitId?: string }).baseCommitId])

  it('stays in the file editor, unsaved, and the next save goes on from there', async () => {
    const s = SURFACES['a file']
    await mountApp()
    await s.open()
    const field = s.field()
    await s.type('ONE')
    const done = held('fileWrite')
    await fireEvent.keyDown(s.field()!, { key: 's', ctrlKey: true })
    await waitFor(() => done.length === 1)
    await s.type('ONE TWO')
    done[0]()
    await waitFor(() => button('[data-file-path="x.ts"]', 'Save') !== undefined)
    await sleep(80)
    expect([s.field(), document.activeElement, s.text()]).toEqual([field, field, 'ONE TWO'])
    await fireEvent.keyDown(s.field()!, { key: 's', ctrlKey: true })
    await waitFor(() => done.length === 2)
    done[1]()
    await waitFor(() => s.field() === null)
    expect(writes()).toEqual([['ONE', 'kwc'], ['ONE TWO', 'kwc2']])
    expect(ask).not.toHaveBeenCalled()
  })

  it('stays in the merge editor of the diff panel', async () => {
    conflicted()
    await mountApp()
    await onFile('⧉ Merge')
    await waitFor(() => qs('.merge-panel [contenteditable="true"]') !== null)
    const view = EditorView.findFromDOM(qs('.merge-panel [contenteditable="true"]') as HTMLElement)!
    const type = (insert: string) => view.dispatch({ changes: { from: 0, to: view.state.doc.length, insert } })
    const save = () => fireEvent.click([...document.querySelectorAll('.merge-panel button')].find(b => b.textContent?.startsWith('Save'))!)
    type('ONE')
    const done = held('fileWrite')
    await save()
    await waitFor(() => done.length === 1)
    type('ONE TWO')
    done[0]()
    await sleep(80)
    expect([qs('.merge-panel') !== null, view.state.doc.toString()]).toEqual([true, 'ONE TWO'])
    await save()
    await waitFor(() => done.length === 2)
    done[1]()
    await waitFor(() => qs('.merge-panel') === null)
    expect(writes()).toEqual([['ONE', 'kwc'], ['ONE TWO', 'kwc2']])
  })
})

describe('a reload that gets no answer', () => {
  const failed = async () => {
    const before = logs()
    setLogHandler(async () => { throw new Error('Failed to fetch') })
    triggerStale('op-lost')
    await waitFor(() => logs() > before)
    await sleep(30)
  }

  it.each(each)('leaves %s, whose revision is gone, to be typed in', async (_, s) => {
    await mountApp()
    await s.open()
    await waitFor(() => s.field() !== null)
    const field = s.field()!
    setFixtures({ revisions: without() })
    triggerStale('op-gone')
    await waitFor(() => said()?.includes('no longer in view') === true)
    field.blur()
    await failed()
    expect(s.field()).toBe(field)
    field.focus()
    await s.type('TYPED')
    const before = logs()
    setLogHandler(null)
    triggerStale('op-back')
    await waitFor(() => logs() > before)
    await sleep(80)
    expect([s.field(), document.activeElement, s.text()]).toEqual([field, field, 'TYPED'])
    expect(ask).not.toHaveBeenCalled()
  })

  it('what was said of the held editor goes when it closes, the failure stays', async () => {
    const s = SURFACES['the description']
    await mountApp()
    await s.open()
    await waitFor(() => s.field() !== null)
    setFixtures({ revisions: without() })
    triggerStale('op-gone')
    await waitFor(() => said()?.includes('no longer in view') === true)
    await failed()
    expect(said()).toMatch(/no longer in view.*Failed to fetch/)
    await s.close()
    await waitFor(() => s.field() === null)
    await sleep(30)
    expect(said()).toContain('Failed to fetch')
    expect(said()).not.toContain('no longer in view')
  })
})

describe('a file action while a jump waits', () => {
  /** x.ts has a conflict, a jump to cfar waits, and `name` is pressed: its read is out. */
  async function pressed(name: string, path = 'x.ts') {
    conflicted()
    await mountApp()
    await branches()
    const land = hold()
    const before = logs()
    await jump()
    await waitFor(() => logs() > before)
    await press('1')
    await fireEvent.click(row(0))
    const find = () => button(`[data-file-path="${path}"]`, name)
    await waitFor(() => find() !== undefined)
    let read: ((content: string) => void) | undefined
    setApiHandler('fileShow', () => new Promise(r => { read = content => r({ content }) }))
    await fireEvent.click(find()!)
    await waitFor(() => read !== undefined)
    land(withIt)
    await waitFor(() => said()?.startsWith('The cursor goes to cfar') === true)
    return read!
  }

  it('Merge opens, and the jump goes ahead once it closes', async () => {
    const read = await pressed('⧉ Merge')
    read(CONFLICT)
    await waitFor(() => qs('.merge-panel [contenteditable="true"]') !== null)
    await sleep(50)
    expect([cursor(), document.activeElement]).toEqual(['1', qs('.merge-panel [contenteditable="true"]')])
    await fireEvent.click(button('.merge-panel', 'Cancel')!)
    await waitFor(() => cursor() === '0')
  })

  it.each([['◀ Ours', 'OURS\n'], ['Theirs ▶', 'THEIRS\n']])('%s resolves the file, then the jump goes ahead', async (name, side) => {
    const read = await pressed(name)
    expect(standIn()).toBeNull() // it opens no editor, so the keys stay the page's
    read(CONFLICT)
    await waitFor(() => calls.some(c => c.method === 'fileWrite'))
    expect(calls.find(c => c.method === 'fileWrite')!.args.slice(0, 2)).toEqual(['x.ts', side])
    await waitFor(() => cursor() === '0')
  })

  it('Ours, refused, says why where the jump leaves it', async () => {
    const read = await pressed('◀ Ours')
    setMutationError('fileWrite', new ApiError('x.ts changed since you opened it', 409, 'content_changed'))
    read(CONFLICT)
    await waitFor(() => cursor() === '0')
    await sleep(50)
    expect(said()).toContain('x.ts changed since you opened it')
  })

  it('Doc opens the document, not the revision that the jump goes to', async () => {
    const f = repo([...FILES, mkFileChange({ path: 'd.md' })])
    f.diffs.kwc += 'diff --git a/d.md b/d.md\n--- a/d.md\n+++ b/d.md\n@@ -1 +1 @@\n-a\n+b\n'
    setFixtures(f)
    await mountApp()
    await branches()
    const land = hold()
    const before = logs()
    await jump()
    await waitFor(() => logs() > before)
    await press('1')
    await fireEvent.click(row(0))
    const doc = () => button('[data-file-path="d.md"]', 'Doc')
    await waitFor(() => doc() !== undefined)
    const lists: (() => void)[] = []
    setApiHandler('files', () => new Promise(r => { lists.push(() => r(f.files.kwc)) }))
    await fireEvent.click(doc()!)
    await waitFor(() => lists.length > 0)
    land(withIt)
    await waitFor(() => rows().length === 4)
    await sleep(50)
    expect(cursor()).toBe('1')
    lists.forEach(list => list())
    await waitFor(() => [...document.querySelectorAll('.seg-btn.active')].some(b => b.textContent?.includes('d.md')))
  })
})

// The revision stays; what the editor is open on leaves its diff.
describe('the file leaves the diff', () => {
  const REST: [string, string, string[]][] = [
    ['others stay', DIFF.split('diff --git').filter(p => !p.includes('x.ts')).join('diff --git'), ['a.ts', 'x.ts', 'z.ts']],
    ['nothing is left', '', ['x.ts']],
  ]
  function diffIs(diff: string) {
    const f = defaultFixtures()
    const [wc, ...rest] = f.revisions
    setFixtures({ revisions: [{ ...wc, commit: { ...wc.commit, commit_id: 'kwc2' } }, ...rest],
      diffs: { ...f.diffs, kwc2: diff }, files: { ...f.files, kwc2: FILES.filter(x => diff.includes(x.path)) } })
  }
  const shown = () => [...document.querySelectorAll('.diff-file')].map(f => f.getAttribute('data-file-path'))

  it.each(REST)('its editor keeps its place and the focus: %s', async (_, diff, then) => {
    const s = SURFACES['a file']
    await mountApp()
    await s.open()
    await s.type('TYPED')
    const field = s.field()!
    diffIs(diff)
    triggerStale('op-rm')
    await waitFor(() => qs('.split-editing .placeholder-text')?.textContent === 'No longer changed in this revision')
    await sleep(50)
    expect(shown()).toEqual(then)
    expect([s.field(), document.activeElement, s.text()]).toEqual([field, field, 'TYPED'])
    // Its save goes to the file, as ever.
    await fireEvent.click(button('[data-file-path="x.ts"]', 'Save')!)
    await waitFor(() => calls.some(c => c.method === 'fileWrite'))
    expect(calls.find(c => c.method === 'fileWrite')!.args.slice(0, 2)).toEqual(['x.ts', 'TYPED'])
    await waitFor(() => s.field() === null)
    expect(shown()).toEqual(then.filter(f => f !== 'x.ts'))
  })

  it.each(REST)('its review comment goes on in the popup: %s', async (_, diff) => {
    const s = SURFACES['a review comment']
    await mountApp()
    await s.open()
    await waitFor(() => s.field() !== null)
    await s.type('TYPED')
    diffIs(diff)
    triggerStale('op-rm')
    await waitFor(() => !shown().includes('x.ts'))
    await sleep(50)
    expect(s.text()).toBe('TYPED')
    expect(document.activeElement).toBe(s.field())
  })
})

it('a filter whose answer is late finds the editor of a tab that is gone, and leaves the page alone', async () => {
  const s = SURFACES['the description']
  setApiHandler('describe', async () => ({ output: '' }))
  await mountApp()
  const land = hold()
  await submit('none()')
  cleanup()
  setLogHandler(null)
  await mountApp()
  await s.open()
  await waitFor(() => s.field() !== null)
  const field = s.field()!
  land(without)
  await sleep(50)
  expect([s.field(), document.activeElement]).toEqual([field, field])
})
