import { describe, it, expect, vi, afterEach } from 'vitest'
import { createUnsaved, type Leave } from './unsaved'

const src = (label: string, lostOn: Leave, dirty = true) => ({ label: () => label, lostOn, dirty: () => dirty })
afterEach(() => vi.restoreAllMocks())
const answer = (v: boolean) => vi.spyOn(window, 'confirm').mockReturnValue(v)

describe('createUnsaved', () => {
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
})
