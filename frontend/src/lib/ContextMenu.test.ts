import { describe, it, expect, vi, afterEach } from 'vitest'
import { render, fireEvent, cleanup } from '@testing-library/svelte'
import { tick } from 'svelte'
import ContextMenu from './ContextMenu.svelte'

// The menu owns the keyboard while open, wherever focus is. Focus can drift
// out of it (Tab, a script, typed text); before, Escape then did nothing and
// every other key fell through to the layer beneath.
describe('ContextMenu keyboard, focus elsewhere', () => {
  let outside: HTMLInputElement
  const windowKeys: string[] = []
  const onWindowKey = (e: KeyboardEvent) => windowKeys.push(e.key)

  async function openWithFocusOutside(action = vi.fn()) {
    outside = document.createElement('input')
    document.body.appendChild(outside)
    window.addEventListener('keydown', onWindowKey)
    render(ContextMenu, { props: { items: [{ label: 'Do it', action }], x: 10, y: 10, open: true } })
    await tick(); await tick()
    expect(document.activeElement?.classList.contains('ctx-menu')).toBe(true)
    outside.focus()
    return action
  }

  afterEach(() => {
    window.removeEventListener('keydown', onWindowKey)
    windowKeys.length = 0
    outside?.remove()
    cleanup()
  })

  it('Escape closes the menu, and the window beneath never sees it', async () => {
    await openWithFocusOutside()
    await fireEvent.keyDown(outside, { key: 'Escape' })
    expect(document.querySelector('.ctx-menu')).toBeNull()
    expect(windowKeys).toEqual([])
  })

  it('arrows and Enter still drive the menu', async () => {
    const action = await openWithFocusOutside()
    await fireEvent.keyDown(outside, { key: 'ArrowDown' })
    await fireEvent.keyDown(outside, { key: 'Enter' })
    expect(action).toHaveBeenCalledOnce()
    expect(document.querySelector('.ctx-menu')).toBeNull()
    expect(windowKeys).toEqual([])
  })

  it('stops listening once closed', async () => {
    await openWithFocusOutside()
    await fireEvent.keyDown(outside, { key: 'Escape' })
    await fireEvent.keyDown(outside, { key: 'j' })
    expect(windowKeys).toEqual(['j'])
  })
})
