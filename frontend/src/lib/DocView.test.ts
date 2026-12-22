import { describe, it, expect, vi, afterEach } from 'vitest'
import { render, cleanup } from '@testing-library/svelte'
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
