import { describe, it, expect, vi, afterEach } from 'vitest'
import { createUnsaved, textareaArrival, type Leave } from './unsaved'

const src = (label: string, lostOn: Leave, dirty = true) => ({ label: () => label, lostOn, dirty: () => dirty })
afterEach(() => vi.restoreAllMocks())
const answer = (v: boolean) => vi.spyOn(window, 'confirm').mockReturnValue(v)

describe('createUnsaved', () => {
  const later = () => { let end!: (v: boolean) => void, fail!: (e: Error) => void; const p = new Promise<boolean>((res, rej) => { end = res; fail = rej }); return { p, end, fail } }

  it('an editor on its way counts for its revision until it has opened', async () => {
    const onRelease = vi.fn()
    const u = createUnsaved({ onRelease })
    const a = later(), b = later()
    const one = u.opening('a', () => a.p), two = u.opening('a', () => b.p)
    expect([u.isOpening('a'), u.isOpening('b')]).toEqual([true, false])
    a.end(true); await one
    expect([u.isOpening('a'), onRelease.mock.calls.length]).toEqual([true, 0])
    b.end(true); await two
    expect([u.isOpening('a'), onRelease.mock.calls.length]).toEqual([false, 0])
  })

  it('one that did not open releases what waited for it', async () => {
    const onRelease = vi.fn()
    const u = createUnsaved({ onRelease })
    await u.opening('a', async () => false)
    await expect(u.opening('a', async () => { throw new Error('unread') })).rejects.toThrow('unread')
    expect([u.isOpening('a'), onRelease.mock.calls.length]).toEqual([false, 2])
  })

  it('an agreed discard, not a declined one, gives up an editor on its way', () => {
    const u = createUnsaved()
    void u.opening('a', () => later().p)
    const h = u.register(src('file', 'selection'))
    answer(false)
    u.confirmDiscard('selection')
    expect(u.isOpening('a')).toBe(true)
    h.dispose()
    u.confirmDiscard('selection')
    expect(u.isOpening('a')).toBe(false)
  })

  it.each<[Leave, string[]]>([
    ['selection', ['file']],
    ['view', ['file', 'doc']],
    ['tab', ['file', 'doc', 'description']],
  ])('%s asks about exactly what it destroys', (leave, expected) => {
    const u = createUnsaved()
    u.register(src('file', 'selection')); u.register(src('doc', 'view')); u.register(src('description', 'tab'))
    u.register(src('untouched', 'selection', false))
    const c = answer(false)
    expect(u.confirmDiscard(leave)).toBe(false)
    expect(c).toHaveBeenCalledWith(`Discard unsaved changes to ${expected.join(', ')}?`)
  })

  it('never asks when there is nothing to lose', () => {
    const u = createUnsaved()
    u.register(src('clean', 'selection', false)); u.register(src('doc', 'view'))
    const c = answer(false)
    expect(u.confirmDiscard('selection')).toBe(true)
    expect(c).not.toHaveBeenCalled()
  })

  it('an accepted discard covers the buffer until it is edited again', () => {
    const u = createUnsaved()
    const h = u.register(src('file', 'selection'))
    const c = answer(true)
    expect(u.confirmDiscard('view')).toBe(true)
    expect(u.any('tab')).toBe(false) // not asked twice for one action
    h.touch()
    expect(u.any('selection')).toBe(true)
    expect(c).toHaveBeenCalledTimes(1)
  })

  it('a declined discard leaves everything at risk', () => {
    const u = createUnsaved()
    u.register(src('file', 'selection'))
    answer(false)
    u.confirmDiscard('selection')
    expect(u.any('selection')).toBe(true)
  })

  it('a handle asks about its own buffer only, and only when dirty', () => {
    const u = createUnsaved()
    u.register(src('file', 'selection'))
    const desc = u.register(src('the description', 'tab'))
    const clean = u.register(src('clean', 'tab', false))
    const c = answer(false)
    expect(clean.confirmDiscard()).toBe(true)
    expect(c).not.toHaveBeenCalled()
    expect(desc.confirmDiscard()).toBe(false)
    expect(c).toHaveBeenCalledWith('Discard unsaved changes to the description?')
    c.mockReturnValue(true)
    expect(desc.confirmDiscard()).toBe(true)
    expect(u.any('selection')).toBe(true) // the others are untouched
  })

  it('confirmDiscardOf asks once about exactly the named dirty buffers, and marks nothing', () => {
    const u = createUnsaved()
    const other = u.register(src('file', 'selection'))
    const doc = u.register(src('README.md', 'view'))
    const box = u.register(src('the doc comment', 'view'))
    const clean = u.register(src('clean', 'view', false))
    const c = answer(false)
    expect(u.confirmDiscardOf([doc, null, clean, box])).toBe(false)
    expect(c).toHaveBeenCalledTimes(1)
    expect(c).toHaveBeenCalledWith('Discard unsaved changes to README.md, the doc comment?')
    c.mockReturnValue(true)
    expect(u.confirmDiscardOf([doc, box])).toBe(true)
    // No sticky mark: the document lives on after a reload, so its next edits
    // must still be guarded; and buffers it didn't name were never at stake.
    expect(u.confirmDiscardOf([doc])).toBe(true)
    expect(c).toHaveBeenCalledTimes(3)
    expect(u.any('view')).toBe(true)
    c.mockClear()
    expect(u.confirmDiscardOf([clean, null])).toBe(true)
    other.dispose(); doc.dispose(); box.dispose()
    expect(u.confirmDiscardOf([doc, box])).toBe(true) // disposed: nothing left to lose
    expect(c).not.toHaveBeenCalled()
  })

  it('dispose unregisters once and reports the release', () => {
    const onRelease = vi.fn()
    const u = createUnsaved({ onRelease })
    const h = u.register(src('file', 'selection'))
    h.dispose(); h.dispose()
    expect(u.any('tab')).toBe(false)
    expect(onRelease).toHaveBeenCalledTimes(1)
  })

  describe('an editor on its way', () => {
    const editor = { key: 'file:a', label: 'a.txt' }
    /** Asked for on revision r1; `end` says whether it opened. */
    function asked(u: ReturnType<typeof createUnsaved>, e: typeof editor | null = editor) {
      let end!: (opened: boolean) => void, wanted!: () => boolean
      const done = u.opening('r1', w => { wanted = w; return new Promise(r => { end = r }) }, e ?? undefined)
      return { end: (opened: boolean) => { end(opened); return done }, wanted: () => wanted() }
    }
    const slot = () => ({ focus: vi.fn(), insert: vi.fn() })
    function setup() {
      const onItsWay = vi.fn(), onRelease = vi.fn()
      const u = createUnsaved({ onItsWay, onRelease })
      const now = () => onItsWay.mock.lastCall![0]
      return { u, onItsWay, onRelease, now }
    }

    it('hands over what was typed once, focus first', async () => {
      const { u, now } = setup()
      const a = asked(u)
      now().typed = 'text'
      expect(u.any('selection')).toBe(true)
      await a.end(true)
      expect(u.isOpening('r1')).toBe(true) // it still has to mount
      const e = slot()
      expect(u.arrived('file:b', e)).toBe(false)
      expect(u.arrived('file:a', e)).toBe(true)
      expect(e.insert).toHaveBeenCalledExactlyOnceWith('text')
      expect(e.focus.mock.invocationCallOrder[0]).toBeLessThan(e.insert.mock.invocationCallOrder[0])
      expect([now(), u.any('tab'), u.isOpening('r1'), u.arrived('file:a', e)]).toEqual([null, false, false, false])
    })

    it('one that is called off is no longer wanted, and what it held up goes on', async () => {
      const { u, onRelease, now } = setup()
      const a = asked(u)
      expect(a.wanted()).toBe(true)
      expect(u.callOff()).toBe(true)
      expect([a.wanted(), now(), u.isOpening('r1')]).toEqual([false, null, false])
      expect(onRelease).toHaveBeenCalled()
      expect(u.callOff()).toBe(false)
      await a.end(false)
    })

    it('one that opens no editor holds the panel, and takes no keys', async () => {
      const { u, now } = setup()
      const a = asked(u, null)
      expect([u.isOpening('r1'), now(), u.callOff()]).toEqual([true, null, false])
      await a.end(false)
      expect(u.isOpening('r1')).toBe(false)
    })

    it('one that throws leaves nothing behind but the text typed for it', async () => {
      const { u, onItsWay, now } = setup()
      await expect(u.opening('r1', () => Promise.reject(new Error('no')), editor)).rejects.toThrow('no')
      expect([now(), u.isOpening('r1')]).toEqual([null, false])
      const a = asked(u)
      now().typed = 'text'
      await a.end(false)
      expect(onItsWay.mock.lastCall).toEqual([expect.objectContaining({ typed: 'text' }), true])
    })

    it('asked for again, it goes on with the text kept from a try that failed, also when it fails too', async () => {
      const { u, onItsWay, now } = setup()
      const a = asked(u)
      now().typed = 'text'
      await a.end(false)
      const b = asked(u)
      const again = now()
      expect(onItsWay.mock.lastCall).toEqual([expect.objectContaining({ typed: 'text', asked: true }), false])
      await b.end(false)
      expect(onItsWay.mock.lastCall).toEqual([again, true])
      expect(now()).toBe(again) // the same stand-in, which has the focus
      const c = answer(true)
      expect(u.confirmDiscard('selection')).toBe(true)
      expect(c).toHaveBeenCalledExactlyOnceWith('Discard unsaved changes to a.txt?')
      expect(now()).toBeNull()
    })

    it('of two, the one asked for last has the keys and the focus', async () => {
      const { u, now } = setup()
      const a = asked(u), b = asked(u, { key: 'file:b', label: 'b.txt' })
      expect(now().key).toBe('file:b')
      await Promise.all([a.end(true), b.end(true)])
      const [ea, eb] = [slot(), slot()]
      u.arrived('file:a', ea)
      u.arrived('file:b', eb)
      expect([ea.focus.mock.calls.length, eb.focus.mock.calls.length]).toEqual([0, 1])
    })

    it('discarding for an arriving editor leaves its own text alone', async () => {
      const { u, now } = setup()
      const a = asked(u)
      now().typed = 'text'
      u.register(src('other.txt', 'selection'))
      const c = answer(true)
      expect(u.confirmDiscard('selection', 'file:a')).toBe(true)
      expect(c).toHaveBeenCalledExactlyOnceWith('Discard unsaved changes to other.txt?')
      expect([a.wanted(), now().typed]).toEqual([true, 'text'])
      expect(u.confirmDiscard('selection')).toBe(true)
      expect(c).toHaveBeenLastCalledWith('Discard unsaved changes to a.txt?')
      expect([a.wanted(), now()]).toEqual([false, null])
      await a.end(false)
    })
  })

  it('text for a text field goes in as typed, which undo takes back, or without the browser\'s help', () => {
    const el = document.body.appendChild(document.createElement('textarea'))
    el.value = 'was'
    const typed = vi.fn(() => true)
    Object.assign(document, { execCommand: typed }) // jsdom has none
    try {
      const at = textareaArrival(el)
      at.insert(' a') // under a dialog, without the focus
      expect([el.value, typed.mock.calls.length]).toEqual(['was a', 0])
      at.focus()
      at.insert(' b')
      expect(typed).toHaveBeenCalledExactlyOnceWith('insertText', false, ' b')
      typed.mockReturnValue(false)
      at.insert(' c')
      expect(el.value).toBe('was a c')
    } finally {
      delete (document as Partial<Document>).execCommand
      el.remove()
    }
  })
})
