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
