import { describe, it, expect, vi } from 'vitest'
import { render, fireEvent } from '@testing-library/svelte'
import { tick } from 'svelte'
import RevsetInput from './RevsetInput.svelte'
import type { RevsetSources } from './revset-complete'

Element.prototype.scrollIntoView ??= () => {}

const sources: RevsetSources = { aliases: [], bookmarks: [{ name: 'main', local: true, remotes: [] }], tags: [], remotes: [], workspaces: [], revisions: [] }

function setup(initial = '') {
  const cb = { onsubmit: vi.fn(), onclear: vi.fn(), onfocuschange: vi.fn() }
  const props = {
    value: initial, placeholder: '', sources, ...cb,
    oninput: (v: string) => { props.value = v; void view.rerender({ value: v }) },
  }
  const view = render(RevsetInput, props)
  const input = view.container.querySelector<HTMLInputElement>('.revset-input')!
  return {
    ...cb, input, view,
    type: async (text: string) => {
      input.focus()
      input.value = text
      input.setSelectionRange(text.length, text.length)
      await fireEvent.input(input)
      await tick()
    },
    key: async (key: string, init: KeyboardEventInit = {}) => {
      await fireEvent.keyDown(input, { key, ...init })
      await tick(); await tick()
    },
    rows: () => [...view.container.querySelectorAll('.rs-label')].map(e => e.textContent),
  }
}

describe('RevsetInput', () => {
  it('Enter submits what is typed, even with suggestions showing', async () => {
    const t = setup()
    await t.type('mi')
    expect(t.rows()).toContain('mine()')
    await t.key('Enter')
    expect(t.onsubmit).toHaveBeenCalledWith('mi')
  })

  it('a hovered row does not change what Enter does', async () => {
    const t = setup()
    await t.type('mi')
    await fireEvent.mouseMove(t.view.container.querySelector('[data-idx="0"]')!)
    await t.key('Enter')
    expect(t.onsubmit).toHaveBeenCalledWith('mi')
  })

  it('arrows then Enter accepts without submitting; Enter again submits', async () => {
    const t = setup()
    await t.type('mine')
    await t.key('ArrowDown')
    await t.key('Enter')
    expect(t.onsubmit).not.toHaveBeenCalled()
    expect(t.input.value).toBe('mine()')
    await t.key('Enter')
    expect(t.onsubmit).toHaveBeenCalledWith('mine()')
  })

  it('Tab takes the first suggestion and opens the argument’s own suggestions', async () => {
    const t = setup()
    await t.type('committer_d')
    await t.key('Tab')
    expect(t.input.value).toBe('committer_date()')
    expect(t.input.selectionStart).toBe('committer_date('.length)
    expect(t.rows()).toEqual(['after:', 'before:'])
  })

  it('clicking a suggestion accepts it', async () => {
    const t = setup()
    await t.type('mai')
    await fireEvent.click(t.view.container.querySelector('[data-idx="0"]')!)
    await tick()
    expect(t.input.value).toBe('main')
  })

  it('Escape closes the popup first, then clears', async () => {
    const t = setup()
    await t.type('mi')
    await t.key('Escape')
    expect(t.rows()).toEqual([])
    expect(t.onclear).not.toHaveBeenCalled()
    await t.key('Escape')
    expect(t.onclear).toHaveBeenCalled()
  })

  // Ctrl/Cmd+Z with nothing focused makes the browser undo the last edit in
  // this box (after Enter blurred it): an input event while it is not focused.
  // A popup opened then had no focus to take Escape or a blur to close it.
  it('an edit while the box is not focused does not open the popup', async () => {
    const t = setup('trunk|main')
    t.input.blur()
    t.input.value = 'trunk|mai'
    await fireEvent.input(t.input)
    await tick()
    expect(t.rows()).toEqual([])
    expect(t.view.container.querySelector('.revset-suggestions')).toBeNull()
  })

  it('Ctrl+Space lists everything; a programmatic value never opens the popup', async () => {
    const t = setup('mi')
    expect(t.rows()).toEqual([])
    await t.type('')
    expect(t.rows()).toEqual([])
    await t.key(' ', { ctrlKey: true })
    expect(t.rows().length).toBeGreaterThan(20)
  })

  it('ArrowDown opens the full list too', async () => {
    const t = setup()
    await t.key('ArrowDown')
    expect(t.rows().length).toBeGreaterThan(20)
    await t.key('ArrowDown')
    await t.key('Enter')
    expect(t.input.value).toBe('all()')
  })

  it('keys pressed while composing are left to the IME', async () => {
    const t = setup()
    await t.type('mi')
    await t.key('Enter', { isComposing: true })
    expect(t.onsubmit).not.toHaveBeenCalled()
  })

  it('sources arriving late fill an open popup', async () => {
    const t = setup()
    await t.type('zed')
    expect(t.rows()).toEqual([])
    await t.view.rerender({ sources: { ...sources, tags: ['zed-tag'] } })
    expect(t.rows()).toEqual(['zed-tag'])
  })

  it('insert() puts text at the caret', async () => {
    const t = setup('a & ')
    await t.view.component.insert('mine()')
    await tick()
    expect(t.input.value).toBe('a & mine()')
  })
})
