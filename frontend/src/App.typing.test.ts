// Typing is never lost to a change of the revision list, or turned into shortcuts by
// one: every way in which the list can load or change, under every editor of the diff
// panel (App's idInEdit).

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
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
const wrote = () => calls.map(c => c.method).filter(m => !READS.test(m))
const button = (scope: string, name: string) => [...document.querySelectorAll(`${scope} button`)].find(b => b.textContent?.trim() === name)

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
      doc().focus()
    },
    field: cm, text: () => doc().state.doc.toString(), type: text => doc().dispatch({ changes: { from: 0, to: doc().state.doc.length, insert: text } }),
    close: () => fireEvent.click(button('.diff-file', 'Cancel')!),
  },
}
const each = Object.entries(SURFACES)

let ask: ReturnType<typeof vi.spyOn>
beforeEach(() => {
  resetMockApi()
  cleanup()
  config.tutorialVersion = APP_VERSION
  ask = vi.spyOn(window, 'confirm').mockReturnValue(true) as never
  const f = defaultFixtures()
  setFixtures({ info: mkInfo({ log_revset: 'builtin_log()' }), diffs: { ...f.diffs, kwc: DIFF }, files: { ...f.files, kwc: FILES }, bookmarks: [
    { name: 'far', conflict: false, synced: false, commit_id: 'kfar', local: ref, remotes: [{ ...ref, remote: 'origin' }] }] })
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
    expect([said(), cursor()]).toEqual([null, '1'])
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
    if (method === 'fileShow') doc().focus()
    await surface.close()
    await waitFor(() => cursor() === '0')
  })

  it('is given up for another view, and nothing says that it stays', async () => {
    await mountApp()
    const read = await asked('description')
    setFixtures({ revisions: without() })
    triggerStale('op-gone')
    await waitFor(() => said()?.includes('no longer in view') === true)
    await press('2')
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
