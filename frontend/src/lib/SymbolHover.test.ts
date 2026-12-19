import { describe, it, expect, vi, afterEach } from 'vitest'
import { render, fireEvent, cleanup } from '@testing-library/svelte'
import { flushSync } from 'svelte'

vi.mock('./api', () => ({
  api: { symbol: vi.fn(async () => []), openFile: vi.fn() },
}))

import SymbolHover from './SymbolHover.svelte'
import { createSymbolHover } from './symbol-hover.svelte'

// The peek card (⌘+hover a token, or right-click → Peek definition) closes on
// Escape wherever focus is, as one layer: it marks the Escape handled so App's
// window router doesn't also close what lies beneath, and leaves alone an
// Escape that a focused layer took or that belongs to a modal above. It used
// to ignore Escape — found by the E2E fuzz with the card left over an inline
// mode.
describe('SymbolHover Escape', () => {
  const seen: boolean[] = []
  const appRouter = (e: KeyboardEvent) => { if (e.key === 'Escape') seen.push(e.defaultPrevented) }
  const card = () => document.querySelector('.sym-card')
  afterEach(() => {
    window.removeEventListener('keydown', appRouter)
    seen.length = 0
    cleanup()
    document.body.innerHTML = ''
  })

  function mount({ covered = false, open = true } = {}) {
    window.addEventListener('keydown', appRouter) // like App's <svelte:window>, registered first
    const hover = createSymbolHover()
    render(SymbolHover, { props: { hover, covered } })
    if (open) {
      const token = document.createElement('span')
      token.textContent = 'parseFlags'
      document.body.appendChild(token)
      hover.enter(token, 'go')
      flushSync()
      expect(card()).not.toBeNull()
    }
    return hover
  }

  it('closes the card and marks the Escape handled for the router beneath', async () => {
    mount()
    await fireEvent.keyDown(document.body, { key: 'Escape' })
    expect(card()).toBeNull()
    expect(seen).toEqual([true])
  })

  it('leaves an Escape that a focused layer already handled', async () => {
    mount()
    const focused = document.createElement('div')
    focused.addEventListener('keydown', e => e.preventDefault())
    document.body.appendChild(focused)
    await fireEvent.keyDown(focused, { key: 'Escape' })
    expect(card()).not.toBeNull()
  })

  it('leaves the Escape to a modal drawn above', async () => {
    mount({ covered: true })
    await fireEvent.keyDown(document.body, { key: 'Escape' })
    expect(card()).not.toBeNull()
    expect(seen).toEqual([false])
  })

  it('takes nothing while no card is shown', async () => {
    mount({ open: false })
    await fireEvent.keyDown(document.body, { key: 'Escape' })
    expect(seen).toEqual([false])
  })

  it('other keys pass through', async () => {
    mount()
    await fireEvent.keyDown(document.body, { key: 'j' })
    expect(card()).not.toBeNull()
  })
})
