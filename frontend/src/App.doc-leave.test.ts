// Leaving doc mode with unsaved edits. Separate file: it swaps the ProseMirror
// session and DocView for stubs, which must not leak into
// App.interactions.test.ts.
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, fireEvent, cleanup } from '@testing-library/svelte'

const doc = vi.hoisted(() => ({
  dirty: true, sessions: 0, commit: 'ok' as 'ok' | 'stale' | 'moved', overwrite: 'ok' as 'ok' | 'moved', reloads: 0, divergent: false,
  ranges: [] as [number, number][], added: [] as [number, number, string][],
  hold: null as Promise<void> | null, // commitBack waits for it
}))
vi.mock('./lib/api', async (orig) => {
  const real = await orig<typeof import('./lib/api')>()
  const m = await import('./testutil/mock-api')
  return { ...real, ...m.netStubs }
})
vi.mock('./lib/doc-session.svelte', () => ({
  createDocSession: () => {
    doc.sessions++
    return {
      doc: null, comments: [], openComments: [], orphanedComments: [], saving: false, error: '', busy: false,
      normalizationDiff: null, baseCommitId: '', boundChangeId: 'kwcchangeidx', get boundDivergent() { return doc.divergent }, get dirty() { return doc.dirty },
      import_: async () => {}, refreshComments: async () => {}, commitBack: async () => { await doc.hold; return doc.commit }, overwrite: async () => doc.overwrite,
      reload: async () => { doc.reloads++ },
      // Not reactive, so a fixed range: the real session maps it through edits.
      commentRange: { from: 5, to: 9 },
      setCommentRange: (from: number, to: number) => { doc.ranges.push([from, to]) },
      addComment: async (from: number, to: number, body: string) => { doc.added.push([from, to, body]) },
    }
  },
}))
vi.mock('./lib/DocView.svelte', async () => ({ default: (await import('./testutil/DocViewStub.svelte')).default }))
vi.stubGlobal('fetch', async () => new Response(null, { status: 204 }))

import App from './App.svelte'
import type { Message } from './lib/MessageBar.svelte'
import { resetMockApi, setFixtures, defaultFixtures, mkFileChange, triggerNavigate, calls } from './testutil/mock-api'
import { waitFor } from './testutil/wait-for'

const qs = (s: string) => document.querySelector(s)
const inDoc = () => qs('.doc-mode-layout') !== null
const press = (key: string) => fireEvent.keyDown(document.body, { key })
const button = (root: string, text: string) =>
  [...document.querySelectorAll(`${root} button`)].find(b => b.textContent?.includes(text)) as HTMLElement | undefined
const sleep = (ms: number) => new Promise(r => setTimeout(r, ms))

let confirmSpy: ReturnType<typeof vi.spyOn>
beforeEach(async () => {
  resetMockApi(); cleanup()
  doc.dirty = true; doc.sessions = 0; doc.commit = 'ok'; doc.overwrite = 'ok'; doc.reloads = 0; doc.ranges = []; doc.added = []; doc.divergent = false; doc.hold = null
  confirmSpy = vi.spyOn(window, 'confirm').mockReturnValue(false) as never
})
afterEach(() => confirmSpy.mockRestore())

async function openDoc(props: { onLeftBehind?: (m: Message) => void } = {}) {
  const f = defaultFixtures()
  setFixtures({
    diffs: { ...f.diffs, kwc: 'diff --git a/d.md b/d.md\n--- a/d.md\n+++ b/d.md\n@@ -1 +1 @@\n-a\n+b\n' },
    files: { ...f.files, kwc: [mkFileChange({ path: 'd.md' })] },
  })
  const r = render(App, props)
  await waitFor(() => button('.diff-file', 'Doc') !== undefined)
  if (qs('.welcome-modal')) await fireEvent.keyDown(qs('.welcome-modal')!, { key: 'Escape' }) // first mount only
  await fireEvent.click(button('.diff-file', 'Doc')!)
  await waitFor(inDoc)
  return r
}

const exits: [string, () => unknown][] = [
  ['Escape', () => press('Escape')],
  ['1', () => press('1')],
  ['2', () => press('2')],
  ['3', () => press('3')],
  ['5 (evolog)', () => press('5')],
  ['× button', () => fireEvent.click(qs('.doc-mode-header .close-btn')!)],
  ['Revisions tab', () => fireEvent.click(button('body', 'Revisions')!)],
]

describe('leaving doc mode', () => {
  it.each(exits)('%s: declining stays in the document', async (_, exit) => {
    await openDoc()
    await exit()
    await sleep(40)
    expect(confirmSpy).toHaveBeenCalledTimes(1)
    expect(confirmSpy).toHaveBeenCalledWith('Discard unsaved changes to d.md?')
    expect(inDoc()).toBe(true)
    expect(doc.sessions).toBe(1)
    expect(qs('.evolog-panel')).toBeNull() // and doesn't half-apply
  })

  it.each(exits)('%s: a clean document leaves without asking', async (_, exit) => {
    await openDoc()
    doc.dirty = false
    await exit()
    await waitFor(() => !inDoc())
    expect(confirmSpy).not.toHaveBeenCalled()
  })

  it('accepting tears the session down: nothing is left to prompt about', async () => {
    const { component } = await openDoc()
    confirmSpy.mockReturnValue(true as never)
    await press('1')
    await waitFor(() => !inDoc())
    expect(component.confirmLeaveTab()).toBe(true)
    expect(confirmSpy).toHaveBeenCalledTimes(1)
  })

  it('guards tab switch; agent navigate is refused without a prompt', async () => {
    const { component } = await openDoc()
    triggerNavigate({ change_id: 'cmid' })
    await waitFor(() => qs('.message-text')?.textContent?.includes('Agent navigate ignored') === true)
    expect(confirmSpy).not.toHaveBeenCalled()
    expect(component.confirmLeaveTab()).toBe(false)
    expect(inDoc()).toBe(true)
  })
})

describe('doc mode guards outlive a discard', () => {
  it('after one accepted prompt, the next session\'s edits still ask', async () => {
    await openDoc()
    confirmSpy.mockReturnValue(true as never)
    await press('1')
    await waitFor(() => !inDoc())
    expect(confirmSpy).toHaveBeenCalledTimes(1)

    confirmSpy.mockReturnValue(false as never)
    await waitFor(() => button('.diff-file', 'Doc') !== undefined)
    await fireEvent.click(button('.diff-file', 'Doc')!)
    await waitFor(inDoc)
    expect(doc.sessions).toBe(2)
    await press('Escape')
    await sleep(40)
    expect(confirmSpy).toHaveBeenCalledTimes(2)
    expect(inDoc()).toBe(true)
  })
})

describe('doc comment box', () => {
  const box = () => qs('.doc-comment-bubble textarea') as HTMLTextAreaElement | null
  async function openComment(text = 'reword this') {
    doc.dirty = false // only the comment is at stake
    const r = await openDoc()
    await waitFor(() => qs('.doc-add-comment') !== null)
    await fireEvent.click(qs('.doc-add-comment')!)
    await waitFor(() => box() !== null)
    if (text) { box()!.value = text; await fireEvent.input(box()!) }
    return r
  }

  const closes: [string, () => unknown][] = [
    ['Escape in it', () => fireEvent.keyDown(box()!, { key: 'Escape' })],
    ['Cancel', () => fireEvent.click(button('.doc-comment-bubble', 'Cancel')!)],
    ['Escape elsewhere', () => press('Escape')],
    ['💬 Comment on a new selection', () => fireEvent.click(qs('.doc-add-comment')!)],
  ]
  const leaves: [string, () => unknown][] = [
    ['1', () => press('1')],
    ['× button', () => fireEvent.click(qs('.doc-mode-header .close-btn')!)],
  ]

  it.each([...closes, ...leaves])('%s: declining keeps the typed comment', async (_, act) => {
    await openComment()
    await act()
    await sleep(40)
    expect(confirmSpy).toHaveBeenCalledTimes(1)
    expect(confirmSpy).toHaveBeenCalledWith('Discard unsaved changes to the doc comment?')
    expect(box()?.value).toBe('reword this')
    expect(inDoc()).toBe(true)
  })

  it.each(closes)('%s: accepting closes the box and stays in the document', async (_, act) => {
    await openComment()
    confirmSpy.mockReturnValue(true as never)
    await act()
    await sleep(40)
    expect(confirmSpy).toHaveBeenCalledTimes(1)
    expect(inDoc()).toBe(true)
    const replaced = qs('.doc-comment-bubble') !== null // a new selection opens a fresh, empty box
    expect(replaced ? box()!.value : null).toBe(replaced ? '' : null)
  })

  it.each([...closes, ...leaves])('%s: an empty box closes without asking', async (_, act) => {
    await openComment('')
    await act()
    await sleep(40)
    expect(confirmSpy).not.toHaveBeenCalled()
  })

  it('Add posts the comment without asking', async () => {
    await openComment()
    await fireEvent.click(button('.doc-comment-bubble', 'Add')!)
    await sleep(40)
    expect(confirmSpy).not.toHaveBeenCalled()
    expect(box()).toBeNull()
  })

  it('Add anchors to the session\'s range, which follows edits, not the one the box opened with', async () => {
    await openComment()
    expect(doc.ranges).toEqual([[1, 3]]) // what DocViewStub's selection reported
    await fireEvent.click(button('.doc-comment-bubble', 'Add')!)
    await sleep(40)
    expect(doc.added).toEqual([[5, 9, 'reword this']])
  })
})

// "Reload from disk" (the banner after a save found the file changed on disk)
// replaces the document: its unsaved edits, and the comment box, whose range
// points into the old text. It used to do both without asking.
describe('Reload from disk', () => {
  const box = () => qs('.doc-comment-bubble textarea') as HTMLTextAreaElement | null
  async function openStale(comment?: string) {
    await openDoc()
    doc.commit = 'stale'
    await fireEvent.click(button('.doc-mode-header', 'Save')!)
    await waitFor(() => button('.doc-banner', 'Reload from disk') !== undefined)
    if (comment !== undefined) {
      await waitFor(() => qs('.doc-add-comment') !== null) // as openComment does
      await fireEvent.click(qs('.doc-add-comment')!)
      await waitFor(() => box() !== null)
      box()!.value = comment; await fireEvent.input(box()!)
    }
  }
  const reload = () => fireEvent.click(button('.doc-banner', 'Reload from disk')!)

  it('declining keeps the edits, the typed comment and the banner', async () => {
    await openStale('reword this')
    await reload()
    await sleep(40)
    expect(confirmSpy).toHaveBeenCalledTimes(1)
    expect(confirmSpy).toHaveBeenCalledWith('Discard unsaved changes to d.md, the doc comment?')
    expect(doc.reloads).toBe(0)
    expect(box()?.value).toBe('reword this')
    expect(button('.doc-banner', 'Reload from disk')).toBeDefined()
  })

  it('accepting reloads and closes the comment box', async () => {
    await openStale('reword this')
    confirmSpy.mockReturnValue(true as never)
    await reload()
    await waitFor(() => doc.reloads === 1)
    await sleep(40)
    expect(confirmSpy).toHaveBeenCalledTimes(1)
    expect(box()).toBeNull()
    expect(button('.doc-banner', 'Reload from disk')).toBeUndefined()
    expect(inDoc()).toBe(true)
  })

  it('accepting leaves the document guarded: its next edits still ask on leaving', async () => {
    await openStale()
    confirmSpy.mockReturnValue(true as never)
    await reload()
    await waitFor(() => doc.reloads === 1)
    confirmSpy.mockReturnValue(false as never)
    await press('Escape')
    await sleep(40)
    expect(confirmSpy).toHaveBeenCalledTimes(2)
    expect(inDoc()).toBe(true)
  })

  it('with nothing unsaved, reloads without asking and closes an empty box', async () => {
    await openStale('')
    doc.dirty = false
    await reload()
    await waitFor(() => doc.reloads === 1)
    await sleep(40)
    expect(confirmSpy).not.toHaveBeenCalled()
    expect(box()).toBeNull()
  })
})

// One Escape closes one layer: the agent hint before doc mode.
describe('agent hint', () => {
  const hint = () => qs('.doc-agent-popover')
  it('Escape closes the hint and stays in the document; the next one leaves', async () => {
    await openDoc()
    doc.dirty = false
    await fireEvent.click(button('.doc-mode-header', 'Agent hint')!)
    expect(hint()).not.toBeNull()
    await press('Escape')
    await sleep(40)
    expect(hint()).toBeNull()
    expect(inDoc()).toBe(true)
    await press('Escape')
    await waitFor(() => !inDoc())
  })

  it('an open comment box closes first, then the hint', async () => {
    await openDoc()
    doc.dirty = false
    await fireEvent.click(button('.doc-mode-header', 'Agent hint')!)
    await waitFor(() => qs('.doc-add-comment') !== null) // as openComment does
    await fireEvent.click(qs('.doc-add-comment')!)
    await waitFor(() => qs('.doc-comment-bubble') !== null)
    await press('Escape')
    await sleep(40)
    expect(qs('.doc-comment-bubble')).toBeNull()
    expect(hint()).not.toBeNull()
    await press('Escape')
    await sleep(40)
    expect(hint()).toBeNull()
    expect(inDoc()).toBe(true)
  })
})

// The document belongs to the change it was read from (doc-session binds the
// write to it). When @ has moved to another change since, the save is refused
// and the text stays: it used to be written into whatever @ had become.
describe('the working copy moved since the document was opened', () => {
  const messageText = () => qs('.message-text')?.textContent ?? ''

  it('Save says so and keeps the document open with its edits', async () => {
    await openDoc()
    doc.commit = 'moved'
    await fireEvent.click(button('.doc-mode-header', 'Save')!)
    await waitFor(() => messageText().includes('Not saved'))
    expect(messageText()).toContain('no longer kwcchangeidx, the change d.md was opened in')
    expect(messageText()).toContain('jj edit kwcchangeidx')
    expect(button('.doc-banner', 'Overwrite anyway')).toBeUndefined()
    expect(inDoc()).toBe(true)
  })

  // jj refuses `jj edit <change id>` when the change is divergent: the message
  // must not tell the user to run it.
  it('for a copy of a divergent change, names no command jj would refuse', async () => {
    doc.divergent = true
    await openDoc()
    doc.commit = 'moved'
    await fireEvent.click(button('.doc-mode-header', 'Save')!)
    await waitFor(() => messageText().includes('Not saved'))
    expect(messageText()).toContain("can't tell that the working copy is still the copy of kwcchangeidx (a divergent change) that d.md was opened in")
    expect(messageText()).toContain('reopen d.md')
    expect(messageText()).not.toContain('jj edit kwcchangeidx')
  })

  it('Overwrite anyway says so and keeps the banner', async () => {
    await openDoc()
    doc.commit = 'stale'
    await fireEvent.click(button('.doc-mode-header', 'Save')!)
    await waitFor(() => button('.doc-banner', 'Overwrite anyway') !== undefined)
    doc.overwrite = 'moved'
    await fireEvent.click(button('.doc-banner', 'Overwrite anyway')!)
    await waitFor(() => messageText().includes('Not saved'))
    expect(button('.doc-banner', 'Overwrite anyway')).toBeDefined()
  })
})

// Doc mode reads and saves the working copy's file, whichever revision's Doc
// button opened it; the header names the change, which is the only one a save
// goes into (and stays true once @ has moved, which "@ <change>" didn't).
it('the header names the change the document was read from', async () => {
  await openDoc()
  expect(qs('.doc-mode-change')?.textContent).toBe('saves to kwcchangeidx')
})

// A tab switch destroys the App ({#key} in AppShell) while a save is out. Its
// outcome goes to onLeftBehind (AppShell's bar), not to the bar that went with
// the App, and nothing is reloaded for it: the requests would go to the tab now
// open.
describe('a save that lands after the App is gone', () => {
  async function saveThenLeave(outcome: 'ok' | 'moved' | 'stale') {
    let land!: () => void
    doc.hold = new Promise(r => { land = r })
    const left: Message[] = []
    const { unmount } = await openDoc({ onLeftBehind: m => left.push(m) })
    doc.commit = outcome
    await fireEvent.click(button('.doc-mode-header', 'Save')!)
    unmount()
    const logs = calls.filter(c => c.method === 'log').length
    land()
    await sleep(20)
    expect(calls.filter(c => c.method === 'log')).toHaveLength(logs)
    return left
  }

  it('says it saved', async () => {
    expect(await saveThenLeave('ok')).toEqual([{ kind: 'success', text: 'Saved d.md' }])
  })

  // Without "your text is still here": the document went with the App.
  it('says it was refused because @ moved', async () => {
    expect(await saveThenLeave('moved')).toEqual([{ kind: 'error',
      text: 'Not saved — the working copy is no longer kwcchangeidx, the change d.md was opened in.' }])
  })

  // The Reload / Overwrite banner that says so went with the App.
  it('says it was refused because the file changed on disk', async () => {
    expect(await saveThenLeave('stale')).toEqual([{ kind: 'error', text: 'Not saved — d.md changed on disk since it was opened.' }])
  })
})
