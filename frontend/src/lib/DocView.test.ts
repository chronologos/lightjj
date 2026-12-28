import { describe, it, expect, vi, afterEach } from 'vitest'
import { render, cleanup } from '@testing-library/svelte'
import { tick } from 'svelte'
import { EditorView } from 'prosemirror-view'
import DocView from './DocView.svelte'
import { docSchema } from './pm-schema'
import type { DocSession } from './doc-session.svelte'

// Escape with focus in the doc editor leaves the editor, as Escape does in any
// text field, so the next Escape reaches App's doc handler and closes doc
// mode. It used to do nothing: App's router skips keys aimed at an editable
// element, and the editor had no Escape binding — found by the E2E fuzz.
describe('DocView Escape', () => {
  afterEach(() => cleanup())

  function mount() {
    const doc = docSchema.node('doc', null, [docSchema.node('paragraph', null, [docSchema.text('hello')])])
    const session = { doc, comments: [], onTransaction: vi.fn() } as unknown as DocSession
    render(DocView, { props: { session, editable: true } })
    const pm = document.querySelector('.ProseMirror') as HTMLElement
    expect(pm).not.toBeNull()
    return pm
  }

  it('blurs the editor and marks the Escape handled for the router beneath', () => {
    const pm = mount()
    const blur = vi.spyOn(pm, 'blur')
    const ev = new KeyboardEvent('keydown', { key: 'Escape', bubbles: true, cancelable: true })
    pm.dispatchEvent(ev)
    expect(blur).toHaveBeenCalledOnce()
    expect(ev.defaultPrevented).toBe(true)
  })

  it('leaves other keys alone', () => {
    const pm = mount()
    const blur = vi.spyOn(pm, 'blur')
    pm.dispatchEvent(new KeyboardEvent('keydown', { key: 'j', bubbles: true, cancelable: true }))
    expect(blur).not.toHaveBeenCalled()
  })
})

// Edit (or "Edit anyway") must make the document editable however the file's
// load raced the editor's mount. When the document arrived after mount, the
// toggle showed Edit but the view stayed contenteditable=false; a click in the
// text then only re-read the prop, without focusing, so typing went nowhere.
// Seen in Chromium on real jj about half the time.
describe('DocView Edit toggle', () => {
  afterEach(() => cleanup())

  // No comments, on purpose: a highlight makes decoSet change on each
  // rerender, and the decorations effect's setProps re-reads `editable`,
  // which hid the bug (it showed only on documents without highlights).
  const loaded = () => ({
    doc: docSchema.node('doc', null, [docSchema.node('paragraph', null, [docSchema.text('hello')])]),
    comments: [],
    onTransaction: vi.fn(),
  }) as unknown as DocSession
  const editableAttr = () => document.querySelector('.ProseMirror')?.getAttribute('contenteditable')

  it('follows the toggle when the document arrives after mount', async () => {
    const empty = { doc: null, comments: [], onTransaction: vi.fn() } as unknown as DocSession
    const { rerender } = render(DocView, { props: { session: empty, editable: false } })
    const session = loaded()
    await rerender({ session, editable: false })
    expect(editableAttr()).toBe('false')
    await rerender({ session, editable: true })
    expect(editableAttr()).toBe('true')
    await rerender({ session, editable: false })
    expect(editableAttr()).toBe('false')
  })

  it('follows the toggle pressed before the document arrives', async () => {
    const empty = { doc: null, comments: [], onTransaction: vi.fn() } as unknown as DocSession
    const { rerender } = render(DocView, { props: { session: empty, editable: false } })
    await rerender({ session: empty, editable: true })
    const session = loaded()
    await rerender({ session, editable: true })
    expect(editableAttr()).toBe('true')
    await rerender({ session, editable: false })
    expect(editableAttr()).toBe('false')
  })

  it('follows the toggle when the document is there at mount', async () => {
    const session = loaded()
    const { rerender } = render(DocView, { props: { session, editable: false } })
    expect(editableAttr()).toBe('false')
    await rerender({ session, editable: true })
    expect(editableAttr()).toBe('true')
  })
})

// Shift+Enter breaks the line within the paragraph, as in other rich editors.
// It did nothing: no binding, and the browser's own line break never reached
// the document. The break carries the marks at the cursor, which is how the
// serializer keeps the next line in the same bold (pm-schema.test.ts).
describe('DocView Shift+Enter', () => {
  afterEach(() => cleanup())

  function press(doc: ReturnType<typeof docSchema.node>) {
    const onTransaction = vi.fn()
    const session = { doc, comments: [], onTransaction } as unknown as DocSession
    render(DocView, { props: { session, editable: true } })
    const pm = document.querySelector('.ProseMirror') as HTMLElement
    const ev = new KeyboardEvent('keydown', { key: 'Enter', shiftKey: true, bubbles: true, cancelable: true })
    pm.dispatchEvent(ev)
    expect(ev.defaultPrevented).toBe(true)
    expect(onTransaction).toHaveBeenCalledOnce()
    return onTransaction.mock.calls[0][1] as ReturnType<typeof docSchema.node>
  }

  it('inserts a hard break with the marks at the cursor', () => {
    const bold = [docSchema.mark('strong')]
    const after = press(docSchema.node('doc', null, [docSchema.node('paragraph', null, [docSchema.text('ab', bold)])]))
    const p = after.firstChild!
    expect(p.childCount).toBe(2)
    expect(p.firstChild!.type.name).toBe('hard_break')
    expect(p.firstChild!.marks.map((m) => m.type.name)).toEqual(['strong'])
  })

  it('types a newline in a code block', () => {
    const after = press(docSchema.node('doc', null, [docSchema.node('code_block', null, [docSchema.text('ab')])]))
    expect(after.firstChild!.type.name).toBe('code_block')
    expect(after.firstChild!.textContent).toBe('\nab')
  })
})

// The Comment button follows the text the browser shows as selected after a
// mouse press, also when ProseMirror hears of it late or never. In View,
// prosemirror-view 1.45 leaves selecting to the browser and learns of it from
// selectionchange, up to a frame later, so a quick double click showed no button
// and a quick click elsewhere left the old one. jsdom selects nothing on a press
// and fires no selectionchange, so these tests do both, with the ranges and in
// the order seen in Chromium.
describe('DocView Comment button', () => {
  afterEach(() => { cleanup(); vi.restoreAllMocks(); document.getElementById('rail')?.remove() })

  type Block = ReturnType<typeof docSchema.node>
  const paragraph = (...content: (string | Block)[]) =>
    docSchema.node('paragraph', null, content.map((c) => (typeof c === 'string' ? docSchema.text(c) : c)))

  function mount(editable = false, ...blocks: Block[]) {
    // jsdom has no layout
    vi.spyOn(EditorView.prototype, 'coordsAtPos').mockReturnValue({ left: 0, right: 0, top: 0, bottom: 0 })
    const doc = docSchema.node('doc', null, blocks.length ? blocks : [paragraph('hello world')])
    const session = { doc, comments: [], onTransaction: vi.fn() } as unknown as DocSession
    const onaddcomment = vi.fn()
    render(DocView, { props: { session, editable, onaddcomment } })
    return { onaddcomment, pm: document.querySelector('.ProseMirror') as HTMLElement }
  }
  const mouse = async (type: string) => {
    document.querySelector('.doc-view')!.dispatchEvent(new MouseEvent(type, { bubbles: true }))
    await tick()
  }
  const domSelect = (from: number, to: number) => {
    const text = document.querySelector('.ProseMirror p')!.firstChild!
    getSelection()!.setBaseAndExtent(text, from, text, to)
  }
  const selectionChange = async () => {
    document.dispatchEvent(new Event('selectionchange'))
    await tick()
  }
  const button = () => document.querySelector<HTMLElement>('.doc-add-comment')

  const addRail = () => {
    const rail = document.createElement('div')
    rail.id = 'rail'
    rail.textContent = 'Comments'
    document.body.append(rail)
    return rail
  }

  async function press(select: () => void) {
    await mouse('mousedown')
    select()
    await mouse('mouseup')
    await selectionChange()
  }
  const quickSelect = (from: number, to: number) => press(() => domSelect(from, to))

  it('appears when the selection is reported after the release', async () => {
    const { onaddcomment } = mount()
    await quickSelect(2, 7)
    expect(button()).not.toBeNull()
    button()!.click()
    expect(onaddcomment).toHaveBeenCalledWith(3, 8, 0, 0)
  })

  it('goes when the click that drops the selection is reported after the release', async () => {
    mount()
    await quickSelect(0, 5)
    expect(button()).not.toBeNull()
    await quickSelect(8, 8)
    expect(button()).toBeNull()
  })

  it('waits for the release while a drag selects', async () => {
    mount()
    await quickSelect(8, 8)
    await mouse('mousedown')
    domSelect(0, 5)
    await selectionChange()
    expect(button()).toBeNull()
    await mouse('mouseup')
    expect(button()).not.toBeNull()
  })

  it('stays away once pressed, though the text is still selected', async () => {
    mount()
    await quickSelect(0, 5)
    for (const type of ['mousedown', 'mouseup', 'click']) {
      button()!.dispatchEvent(new MouseEvent(type, { bubbles: true, cancelable: true }))
    }
    await new Promise((resolve) => setTimeout(resolve))
    await selectionChange()
    expect(button()).toBeNull()
  })

  it('does not appear for a selection made with the keyboard in Edit', async () => {
    const { pm } = mount(true)
    pm.focus()
    await quickSelect(8, 8)
    pm.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowLeft', shiftKey: true, bubbles: true, cancelable: true }))
    domSelect(8, 3)
    await selectionChange()
    expect(button()).toBeNull()
    await mouse('mouseup') // proves the selection had reached the document
    expect(button()).not.toBeNull()
  })

  // Chromium ends a triple click on the last block at the next text on the
  // page, which is in the comment rail.
  it('covers the whole last block when the selection ends outside the document', async () => {
    const { onaddcomment } = mount(false, paragraph('first'), paragraph('hello world'))
    const rail = addRail()
    const last = document.querySelector('.ProseMirror p:last-child')!.firstChild!
    await quickSelect(0, 5)
    await press(() => getSelection()!.setBaseAndExtent(last, 0, rail, 0))
    button()!.click()
    expect(onaddcomment).toHaveBeenCalledWith(8, 19, 0, 0)
  })

  it('covers the document, and nothing beside it, once all of the page is selected', async () => {
    const { onaddcomment } = mount()
    const rail = addRail()
    await quickSelect(8, 8)
    getSelection()!.selectAllChildren(rail)
    await selectionChange()
    expect(button()).toBeNull()
    getSelection()!.selectAllChildren(document.body)
    await selectionChange()
    button()!.click()
    expect(onaddcomment).toHaveBeenCalledWith(1, 12, 0, 0)
  })

  // Chromium ends a triple click on any other block at the start of the next.
  it('ends with the text when the selection ends at the start of the next block', async () => {
    const { onaddcomment } = mount(false, paragraph('first'), paragraph('hello world'))
    const [first, next] = document.querySelectorAll('.ProseMirror p')
    await press(() => getSelection()!.setBaseAndExtent(first.firstChild!, 0, next, 0))
    button()!.click()
    expect(onaddcomment).toHaveBeenCalledWith(1, 6, 0, 0)
  })

  it('goes when the click drops the selection altogether', async () => {
    mount()
    await quickSelect(0, 5)
    expect(button()).not.toBeNull()
    await mouse('mousedown')
    await mouse('mouseup') // a click on selected text drops it only after this
    getSelection()!.removeAllRanges()
    await selectionChange()
    expect(button()).toBeNull()
  })

  // A comment is anchored to text; the server refuses one without.
  it.each([['View', false], ['Edit', true]])('does not appear for an image alone in %s', async (_, editable) => {
    const { onaddcomment } = mount(editable, paragraph('a', docSchema.node('image', { src: 'x.png' }), 'b'))
    const p = document.querySelector('.ProseMirror p')!
    const at = [...p.childNodes].indexOf(p.querySelector('img[src]')!)
    await press(() => getSelection()!.setBaseAndExtent(p, at, p, at + 1))
    expect(button()).toBeNull()
    await press(() => getSelection()!.setBaseAndExtent(p, at, p.lastChild!, 1))
    button()!.click()
    expect(onaddcomment).toHaveBeenCalledWith(3, 4, 0, 0)
  })
})
