// A list that was asked for before a dialog, the palette or a mode opened, and is
// answered beneath it: what is acted on stays the revision that was shown, or
// nothing is (App's cursorInUse, dialogRow).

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
  resetMockApi, calls, triggerStale, setFixtures, defaultFixtures, mkRevision, setLogHandler, setApiHandler, mkFileChange,
} from './testutil/mock-api'
import { waitFor } from './testutil/wait-for'
import type { LogEntry } from './lib/api'
import { ApiError } from './lib/api-error'
import { config } from './lib/config.svelte'
import { APP_VERSION } from './lib/version'

const sleep = (ms: number) => new Promise(r => setTimeout(r, ms))
const qs = (sel: string) => document.querySelector(sel)
const press = (key: string, target: Element = document.activeElement ?? document.body) => fireEvent.keyDown(target, { key })
const rows = () => [...document.querySelectorAll('.graph-row.node-row')]
/** A row shows its description, by default `commit <change id>`. */
const idOf = (row: Element) => IDS.find(id => row.textContent!.includes(id)) ?? ''
const row = (id: string) => rows().find(r => idOf(r) === id)!
const cursor = () => { const at = qs('.graph-row.node-row.selected'); return at && idOf(at) }
const said = () => qs('.message-text')?.textContent ?? null
const logs = () => calls.filter(c => c.method === 'log').length
const sent = (method: string) => calls.filter(c => c.method === method).map(c => c.args)

const ref = { remote: '', commit_id: '', description: '', author_name: '', author_email: '', commit_ts: 0, mine: true, tracked: false, ahead: 0, behind: 0 }
const bookmark = (name: string, commit_id: string) =>
  ({ name, conflict: false, synced: false, commit_id, local: { ...ref, commit_id }, remotes: [{ ...ref, commit_id, remote: 'origin' }] })
const DIFF = ['a.ts', 'b.ts'].map(f => `diff --git a/${f} b/${f}\n--- a/${f}\n+++ b/${f}\n@@ -1 +1 @@\n-a\n+b\n@@ -9 +9 @@\n-c\n+d\n`).join('')

const IDS = ['cfar', 'cwc', 'cmid', 'ctrunk']
const far = () => mkRevision({ change_id: 'cfar', commit_id: 'kfar' })
const wc = () => mkRevision({ change_id: 'cwc', commit_id: 'kwc', is_working_copy: true, parent_ids: ['kmid'] })
const mid = (): LogEntry => ({
  ...mkRevision({ change_id: 'cmid', commit_id: 'kmid', parent_ids: ['ktrunk'] }),
  bookmarks: [{ name: 'mine', conflict: false }] as LogEntry['bookmarks'],
})
const trunk = () => mkRevision({ change_id: 'ctrunk', commit_id: 'ktrunk' })
const ALL = () => [far(), wc(), mid(), trunk()]
const NEITHER = () => [far(), wc()]
const GONE = () => [wc(), trunk()]

/** Hold the log's next answer. */
function hold() {
  let land!: (r: LogEntry[]) => void
  // `connected(` asks whether the checked revisions have a gap between them.
  setLogHandler(async revset => revset?.startsWith('connected(') ? [] : new Promise(res => { land = res }))
  return (r: LogEntry[]) => { setLogHandler(async () => r); land(r) }
}
const input = () => qs('.revset-input') as HTMLInputElement
async function filter() {
  input().focus()
  await fireEvent.input(input(), { target: { value: 'mine()' } })
  await press('Enter', input())
  input().blur()
}
const jump = () => fireEvent.click(qs('.bp-row')!)

/** What asks for the list before anything opens, and where the cursor is once it has closed. */
interface Way { name: string; jumps?: boolean; asks: () => unknown; list: () => LogEntry[]; end: string }
const WAYS: Way[] = [
  { name: 'a jump', jumps: true, asks: jump, list: ALL, end: 'cfar' },
  { name: 'a jump, to a list without it', jumps: true, asks: jump, list: NEITHER, end: 'cfar' },
  { name: 'a filter', asks: filter, list: ALL, end: 'cmid' },
  { name: 'a filter without it', asks: filter, list: NEITHER, end: 'cwc' },
  { name: 'an abandon in a terminal', asks: () => triggerStale('op-gone'), list: GONE, end: 'cwc' },
]
const way = (name: string) => WAYS.find(w => w.name === name)!
const has = (w: Way, id: string) => w.list().some(r => r.commit.change_id === id)

/** The cursor is on cmid. `w` asks for a list, `open` opens something, and only then
 *  does the answer land. */
async function landsBeneath(w: Way, open: () => Promise<unknown>) {
  if (w.jumps) { await press('2'); await waitFor(() => qs('.bp-row .bp-name') !== null) }
  const land = hold()
  const before = logs()
  await w.asks()
  await waitFor(() => logs() > before)
  if (w.jumps) await press('1')
  await waitFor(() => qs('.diff-file') !== null)
  await sleep(20)
  await open()
  await sleep(20)
  calls.length = 0
  const list = w.list()
  land(list)
  await waitFor(() => rows().map(idOf).join() === list.map(r => r.commit.change_id).join())
  await sleep(60)
}
const opens = (key: string, sel: string) => async () => { await press(key); await waitFor(() => qs(sel) !== null) }
const NO_DEST = "The destination isn't in the list any more — pick another, or press / to type one"

beforeEach(async () => {
  resetMockApi()
  cleanup()
  config.tutorialVersion = APP_VERSION
  const f = defaultFixtures(), files = ['a.ts', 'b.ts'].map(path => mkFileChange({ path }))
  setFixtures({
    revisions: [wc(), mid(), trunk()], diffs: { ...f.diffs, kmid: DIFF }, files: { ...f.files, kmid: files },
    bookmarks: [bookmark('far', 'kfar'), bookmark('mine', 'kmid')],
  })
  setApiHandler('fileShow', async () => ({ content: ['a', 2, 3, 4, 5, 6, 7, 8, 'c', ''].join('\n') }))
  render(App)
  await waitFor(() => rows().length === 3 && calls.some(c => c.method === 'info'))
  await fireEvent.click(row('cmid'))
  await waitFor(() => qs('.diff-file') !== null)
  await sleep(20)
})

describe('the Git dialog', () => {
  const opened = opens('g', '.git-item')

  it.each(WAYS)('"Push current change" pushes the revision it opened on: $name', async w => {
    await landsBeneath(w, opened)
    expect([...document.querySelectorAll('.git-cmd')].map(e => e.textContent!).filter(t => t.includes('--change')))
      .toEqual([expect.stringContaining('--change cmid')])
    await press('c')
    await waitFor(() => sent('gitPush').length > 0)
    expect(sent('gitPush').map(a => a[0])).toEqual([expect.arrayContaining(['--change', 'cmid'])])
    await waitFor(() => cursor() === w.end)
  })

  it.each(WAYS)("1 is the push of that revision's own bookmark: $name", async w => {
    await landsBeneath(w, opened)
    await press('1')
    await waitFor(() => sent('gitPush').length > 0)
    expect(JSON.stringify(sent('gitPush'))).toContain('mine')
  })
})

describe('the bookmark dialogs', () => {
  it.each(WAYS)('a bookmark is moved to the revision the dialog opened on: $name', async w => {
    await landsBeneath(w, opens('b', '.bm-item'))
    const at = [...document.querySelectorAll('.bm-name')].findIndex(e => e.textContent === 'far')
    const on = [...document.querySelectorAll('.bm-item')].findIndex(e => e.classList.contains('bm-item-active'))
    for (let i = Math.max(on, 0); i < at; i++) await press('j')
    await press('Enter')
    await waitFor(() => sent('bookmarkMove').length > 0)
    expect(sent('bookmarkMove').map(a => a.slice(0, 2))).toEqual([['far', 'cmid']])
  })

  it.each(WAYS)('a new one is set on it: $name', async w => {
    const field = 'input[placeholder^="Type bookmark name"]'
    await landsBeneath(w, opens('B', field))
    await fireEvent.input(qs(field)!, { target: { value: 'new' } })
    await press('Enter', qs(field)!)
    await waitFor(() => sent('bookmarkSet').length > 0)
    expect(sent('bookmarkSet').map(a => a.slice(0, 2))).toEqual([['cmid', 'new']])
  })
})

it.each(WAYS)('the palette abandons the revision it opened over, or none: $name', async w => {
  await landsBeneath(w, async () => {
    await fireEvent.keyDown(document.body, { key: 'k', ctrlKey: true })
    await waitFor(() => qs('.palette-input') !== null)
    await fireEvent.input(qs('.palette-input')!, { target: { value: 'Abandon selected' } })
  })
  await press('Enter', qs('.palette-input')!)
  await sleep(40)
  expect(sent('abandon').map(a => a[0])).toEqual(has(w, 'cmid') ? [['cmid']] : [])
  if (qs('.palette-input')) await press('Escape', qs('.palette-input')!)
  await waitFor(() => cursor() === w.end)
})

describe('a squash or a rebase', () => {
  // Both go to ctrunk: a squash starts on the parent, a rebase is pointed at it.
  const MODES = [
    { mode: 'squash', enter: opens('S', '.mode-badge') },
    { mode: 'rebase', enter: async () => { await opens('R', '.mode-badge')(); await fireEvent.click(row('ctrunk')) } },
  ]
  const cases = MODES.flatMap(m => WAYS.map(w => ({ ...m, w, name: w.name })))

  it.each(cases)('a $mode goes where it pointed, or nowhere until another is picked: $name', async ({ mode, enter, w }) => {
    await landsBeneath(w, enter)
    const stays = has(w, 'ctrunk')
    expect(cursor()).toBe(stays ? 'ctrunk' : null)
    await press('Enter')
    if (!stays) {
      await sleep(20)
      expect([sent(mode), said(), qs('.mode-badge') !== null]).toEqual([[], NO_DEST, true])
      await fireEvent.click(row('cfar'))
      await press('Enter')
    }
    await waitFor(() => sent(mode).length > 0)
    expect(sent(mode).map(a => a.slice(0, 2))).toEqual([[['cmid'], stays ? 'ctrunk' : 'cfar']])
  })

  it.each(cases.filter(c => !has(c.w, 'ctrunk')))(
    'a $mode called off leaves no row without the cursor, and its diff follows: $name', async ({ enter, w }) => {
      await landsBeneath(w, enter)
      await press('Escape')
      await waitFor(() => cursor() === w.end)
      await waitFor(() => sent('diff').some(a => a[0] === (w.end === 'cfar' ? 'kfar' : 'kwc')))
    })

  it('a squash called off goes to the working copy if only its destination has left the list', async () => {
    await landsBeneath({ ...way('a filter without it'), list: () => [wc(), mid()] }, opens('S', '.mode-badge'))
    expect(cursor()).toBeNull()
    await press('Escape')
    await waitFor(() => cursor() === 'cwc')
    await waitFor(() => qs('.diff-panel')!.textContent!.includes('cwc'))
    await waitFor(() => qs('.diff-file') === null) // kwc has no files
  })

  it("a squash's header names its source still, once the list lacks it", async () => {
    await landsBeneath(way('a filter without it'), opens('S', '.mode-badge'))
    expect(qs('.diff-panel')!.textContent).toContain('cmid')
  })

  it('a list that jj refuses leaves no destination', async () => {
    let refuse!: (e: Error) => void
    setLogHandler(() => new Promise((_, no) => { refuse = no }))
    await filter()
    await opens('S', '.mode-badge')()
    refuse(new ApiError("Revision `mine` doesn't exist", 500))
    await waitFor(() => rows().length === 0)
    await press('Enter')
    await sleep(20)
    expect([sent('squash'), said()]).toEqual([[], NO_DEST])
  })

  it('several checked revisions are squashed in the order the list had', async () => {
    await fireEvent.click(row('ctrunk'), { ctrlKey: true })
    await fireEvent.click(row('cmid'), { ctrlKey: true })
    await sleep(80)
    const land = hold()
    triggerStale('op-gone')
    await sleep(20)
    await opens('S', '.mode-badge')()
    land(NEITHER())
    await waitFor(() => rows().length === 2)
    await sleep(20)
    await fireEvent.click(row('cfar'))
    await press('Enter')
    await waitFor(() => sent('squash').length > 0)
    expect(sent('squash')[0].slice(0, 2)).toEqual([['cmid', 'ctrunk'], 'cfar'])
  })
})

describe('a split', () => {
  it.each(WAYS)('by files is of the revision it opened on: $name', async w => {
    await landsBeneath(w, opens('s', '.mode-badge'))
    await press(' ')
    await press('Enter')
    await waitFor(() => sent('split').length > 0)
    expect(sent('split')[0][0]).toBe('cmid')
    expect(sent('split')[0]).toContainEqual({ cmid: 'kmid' })
  })

  it.each(WAYS)('by hunks too, against its own parent: $name', async w => {
    await landsBeneath(w, async () => { await opens('v', '.mode-badge')(); await press(' ') })
    await press('Enter')
    await waitFor(() => sent('splitHunks').length > 0 || said() !== null)
    expect(said() ?? '').not.toContain('root commit')
    expect(sent('splitHunks').map(a => a[0])).toEqual(['cmid'])
    expect(sent('fileShow').map(a => a[0])).toContain('ktrunk')
  })
})

it.each(WAYS)('Space in Edit parents takes the row it pointed to, or none: $name', async w => {
  await landsBeneath(w, async () => { await opens('M', '.mode-badge')(); await fireEvent.click(row('ctrunk')) })
  const stays = has(w, 'ctrunk')
  expect(cursor()).toBe(stays ? 'ctrunk' : null)
  await press(' ') // takes the only parent away
  await press('Enter')
  await sleep(30)
  expect(sent('rebase')).toEqual([])
  if (stays) expect(said()).toMatch(/at least one parent/)
})

describe('r before the answer to a filter is that filter still', () => {
  async function filterThenR() {
    hold()
    await filter()
    const land = hold()
    const before = logs()
    await press('r', document.body)
    await waitFor(() => logs() > before)
    land(ALL())
    await waitFor(() => rows().length === 4)
    await sleep(60)
  }

  it('the cursor goes to the working copy', async () => {
    await filterThenR()
    expect(cursor()).toBe('cwc')
  })

  it('and not to a jump that waited for an editor before it', async () => {
    await press('2')
    await waitFor(() => qs('.bp-row .bp-name') !== null)
    const land = hold()
    await jump()
    await press('1')
    await waitFor(() => qs('.diff-file') !== null)
    await sleep(20)
    await press('e', document.body)
    await waitFor(() => qs('.desc-editor textarea') !== null)
    await sleep(20)
    land([far(), wc(), mid()])
    await waitFor(() => rows().length === 3 && row('cfar') !== undefined)
    await sleep(20)
    expect(said()).toMatch(/^The cursor goes to cfar once/)
    await filterThenR()
    expect(cursor()).toBe('cwc')
  })
})

/** An editor was asked for as well, and its text is still being read: a field stands in
 *  for it (TypeAhead), which holds the cursor's revision and the focus. */
describe('with an editor on its way', () => {
  const standIn = () => qs('.type-ahead textarea') as HTMLTextAreaElement | null
  const field = () => qs('.desc-editor textarea') as HTMLTextAreaElement | null
  const reads: ((fails?: boolean) => void)[] = []
  const PULLED = WAYS.filter(w => w.name !== 'an abandon in a terminal')
  let ask: ReturnType<typeof vi.spyOn>
  beforeEach(() => {
    reads.length = 0
    ask = vi.spyOn(window, 'confirm').mockReturnValue(true) as never
    setApiHandler('description', () => new Promise((res, no) => {
      reads.push(fails => fails ? no(new Error('no answer')) : res({ description: 'was' }))
    }))
  })
  afterEach(() => ask.mockRestore())

  /** As a browser delivers them: text for the field that has the focus, else shortcuts. */
  async function type(text: string) {
    for (const key of text) {
      const at = document.activeElement as HTMLTextAreaElement
      if (!await press(key, at) || !at.matches('textarea')) continue
      at.setRangeText(key, at.selectionStart, at.selectionEnd, 'end')
      await fireEvent.input(at)
    }
  }
  const edit = async () => {
    const before = reads.length
    await press('e', document.body)
    await waitFor(() => reads.length > before && qs('.type-ahead:not(.failed) textarea') === document.activeElement)
  }
  const fails = async (i: number) => { reads[i](true); await waitFor(() => qs('.type-ahead.failed') !== null) }
  const wrote = () => calls.map(c => c.method).filter(m => /^(new|undo|gitPush|gitFetch|abandon|edit|squash|rebase|describe)$/.test(m))
  async function command(label: string) {
    await fireEvent.keyDown(document.activeElement!, { key: 'k', ctrlKey: true })
    await waitFor(() => qs('.palette-input') === document.activeElement)
    await fireEvent.input(qs('.palette-input')!, { target: { value: label } })
    await sleep(0)
    await press('Enter', qs('.palette-input')!)
  }
  const gitDialog = async () => { await command('Git operations'); await waitFor(() => qs('.git-item') !== null) }

  it.each(PULLED)('whose read fails twice, the text and the cursor stay until it is let go: $name', async w => {
    await landsBeneath(w, async () => {
      await edit()
      await type('pun ')
      await fails(0)
      standIn()!.blur()
      await edit()
      await type('one ')
    })
    expect(cursor()).toBe(has(w, 'cmid') ? 'cmid' : null)
    await fails(1)
    await type('Rg1')
    expect([standIn()!.value, wrote(), qs('.modal, .mode-badge')]).toEqual(['pun one Rg1', [], null])
    expect(cursor()).toBe(has(w, 'cmid') ? 'cmid' : null)
    await press('Escape')
    await waitFor(() => cursor() === w.end)
    expect(standIn()).toBeNull()
  })

  it.each(PULLED)('the Git dialog opened over it pushes its revision, and gives the focus back to it: $name', async w => {
    await landsBeneath(w, async () => { await edit(); await type('pun '); await gitDialog() })
    reads[0]() // beneath the dialog
    await waitFor(() => field() !== null)
    expect(field()).not.toBe(document.activeElement)
    await press('c', qs('.modal')!)
    await waitFor(() => sent('gitPush').length > 0)
    expect(sent('gitPush').map(a => a[0])).toEqual([expect.arrayContaining(['--change', 'cmid'])])
    await waitFor(() => qs('.modal') === null && document.activeElement === field())
    await type('x')
    expect(field()!.value).toContain('pun x')
    expect(cursor()).toBe(has(w, 'cmid') ? 'cmid' : null)
    await press('Escape')
    await waitFor(() => cursor() === w.end)
  })

  it.each(PULLED.flatMap(w => [true, false].map(typed => ({ w, typed, name: w.name }))))(
    'its read fails beneath the Git dialog (typed: $typed): $name', async ({ w, typed }) => {
      await landsBeneath(w, async () => { await edit(); if (typed) await type('pun '); await gitDialog() })
      reads[0](true)
      await sleep(40)
      expect(cursor()).toBe(has(w, 'cmid') ? 'cmid' : null)
      expect(document.querySelector('.git-cmd') && [...document.querySelectorAll('.git-cmd')].some(e => e.textContent!.includes('--change cmid'))).toBe(true)
      await press('Escape', qs('.modal')!)
      await waitFor(() => qs('.modal') === null)
      if (typed) {
        await sleep(40)
        expect([standIn()?.value, cursor()]).toEqual(['pun ', has(w, 'cmid') ? 'cmid' : null])
        expect(document.activeElement).toBe(standIn())
        await press('Escape')
      }
      await waitFor(() => cursor() === w.end)
      expect(standIn()).toBeNull()
      expect(wrote()).toEqual([])
    })

  it.each(PULLED.flatMap(w => [true, false].map(opens => ({ w, opens, name: w.name }))))(
    'a squash started beside it goes where it pointed, or nowhere (the editor opens: $opens): $name', async ({ w, opens: ok }) => {
      await landsBeneath(w, async () => { await edit(); await command('Squash'); await waitFor(() => qs('.mode-badge') !== null) })
      const at = has(w, 'ctrunk') ? 'ctrunk' : null
      expect(cursor()).toBe(at)
      reads[0](!ok)
      await sleep(40)
      expect(cursor()).toBe(at)
      ;(document.activeElement as HTMLElement | null)?.blur()
      await press('Enter', document.body)
      await sleep(40)
      expect(sent('squash').map(a => a.slice(0, 2))).toEqual(at ? [[['cmid'], 'ctrunk']] : [])
      if (!at) expect(said()).toBe(NO_DEST)
    })
})
