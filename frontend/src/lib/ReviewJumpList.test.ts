import { describe, it, expect, vi, afterEach } from 'vitest'
import { render, fireEvent, cleanup } from '@testing-library/svelte'
import ReviewJumpList from './ReviewJumpList.svelte'

// The dropdown closes on Escape wherever focus is, as one layer: it must mark
// the Escape handled so App's window router (registered first, at App mount)
// doesn't also close what lies beneath — and it must leave alone an Escape a
// focused layer already took.
describe('ReviewJumpList Escape', () => {
  const seen: boolean[] = []
  const appRouter = (e: KeyboardEvent) => { if (e.key === 'Escape') seen.push(e.defaultPrevented) }
  afterEach(() => {
    window.removeEventListener('keydown', appRouter)
    seen.length = 0
    cleanup()
  })

  function mount(covered = false) {
    window.addEventListener('keydown', appRouter) // like App's <svelte:window>, registered before the dropdown
    const onclose = vi.fn()
    render(ReviewJumpList, { props: { reviews: [], currentIdx: -1, onjump: vi.fn(), onclose, covered } })
    return onclose
  }

  it('closes and marks the Escape handled for the router beneath', async () => {
    const onclose = mount()
    await fireEvent.keyDown(document.body, { key: 'Escape' })
    expect(onclose).toHaveBeenCalledOnce()
    expect(seen).toEqual([true])
  })

  it('leaves an Escape that a focused layer already handled', async () => {
    const onclose = mount()
    const focused = document.createElement('div')
    focused.addEventListener('keydown', e => e.preventDefault())
    document.body.appendChild(focused)
    await fireEvent.keyDown(focused, { key: 'Escape' })
    focused.remove()
    expect(onclose).not.toHaveBeenCalled()
  })

  // A keyboard-opened overlay (file tree, file history) drawn over the diff
  // owns the Escape: this listener runs before App's router, so taking it
  // here would close the hidden dropdown and leave the visible overlay.
  it('leaves Escape to a modal or overlay open above it', async () => {
    const onclose = mount(true)
    await fireEvent.keyDown(document.body, { key: 'Escape' })
    expect(onclose).not.toHaveBeenCalled()
    expect(seen).toEqual([false])
  })
})
