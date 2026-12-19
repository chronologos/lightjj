import { describe, it, expect, vi } from 'vitest'
import { render, fireEvent } from '@testing-library/svelte'
import { SvelteSet } from 'svelte/reactivity'
import FileSelectionPanel from './FileSelectionPanel.svelte'
import type { FileChange } from './api'

function mkFile(path: string, overrides: Partial<FileChange> = {}): FileChange {
  return { type: 'M', path, additions: 3, deletions: 1, conflict: false, conflict_sides: 0, ...overrides }
}

function props(overrides: Record<string, unknown> = {}) {
  return {
    mode: 'squash' as const,
    files: [mkFile('a.go'), mkFile('b.go'), mkFile('c.go')],
    selected: new SvelteSet<string>(),
    ontoggle: vi.fn(),
    ...overrides,
  }
}

const list = (c: HTMLElement) => c.querySelector('.file-selection-list')!
const rows = (c: HTMLElement) => c.querySelectorAll('.file-select-row')
const activeRow = (c: HTMLElement) => c.querySelector('.file-select-active')

describe('FileSelectionPanel', () => {
  describe('rendering', () => {
    it('renders one row per file with add/del stats', () => {
      const { container } = render(FileSelectionPanel, { props: props() })
      expect(rows(container)).toHaveLength(3)
      expect(container.textContent).toContain('a.go')
      expect(container.textContent).toContain('+3')
      expect(container.textContent).toContain('-1')
    })

    it('labels: squash → "to move", split → "stay", review → "accepted"', () => {
      let { container } = render(FileSelectionPanel, { props: props({ mode: 'squash' }) })
      expect(container.querySelector('.file-selection-count')?.textContent).toContain('to move')
      ;({ container } = render(FileSelectionPanel, { props: props({ mode: 'split' }) }))
      expect(container.querySelector('.file-selection-count')?.textContent).toContain('stay')
      ;({ container } = render(FileSelectionPanel, { props: props({ mode: 'review' }) }))
      expect(container.querySelector('.file-selection-count')?.textContent).toContain('accepted')
    })

    it('checked rows get aria-selected + ✓ indicator', () => {
      const { container } = render(FileSelectionPanel, {
        props: props({ selected: new SvelteSet(['b.go']) }),
      })
      const r = rows(container)
      expect(r[0].getAttribute('aria-selected')).toBe('false')
      expect(r[1].getAttribute('aria-selected')).toBe('true')
      expect(r[1].querySelector('.file-check-indicator')?.textContent).toBe('✓')
    })

    it('conflict file shows dot-C', () => {
      const { container } = render(FileSelectionPanel, {
        props: props({ files: [mkFile('x.go', { conflict: true })] }),
      })
      expect(container.querySelector('.file-dot.dot-C')).toBeInTheDocument()
    })

    it('renamed file shows `old → ` prefix; toggling still keys on the destination path', async () => {
      const ontoggle = vi.fn()
      const { container } = render(FileSelectionPanel, {
        props: props({
          files: [mkFile('pkg/new.go', { type: 'R' }), mkFile('b.go')],
          renameSources: new Map([['pkg/new.go', 'src/old.go']]),
          ontoggle,
        }),
      })
      const paths = container.querySelectorAll('.file-select-path')
      expect(paths[0].textContent).toBe('src/old.go → pkg/new.go')
      expect(paths[0].querySelector('.rename-from')?.textContent).toBe('src/old.go → ')
      expect(paths[0].getAttribute('title')).toBe('src/old.go → pkg/new.go')
      expect(paths[1].querySelector('.rename-from')).toBeNull()
      await fireEvent.click(rows(container)[0])
      expect(ontoggle).toHaveBeenCalledWith('pkg/new.go')
    })
  })

  describe('keyboard', () => {
    it('j/ArrowDown move cursor down; k/ArrowUp up; clamps at bounds', async () => {
      const { container } = render(FileSelectionPanel, { props: props() })
      expect(activeRow(container)?.textContent).toContain('a.go')

      await fireEvent.keyDown(list(container), { key: 'j' })
      expect(activeRow(container)?.textContent).toContain('b.go')
      await fireEvent.keyDown(list(container), { key: 'ArrowDown' })
      expect(activeRow(container)?.textContent).toContain('c.go')
      await fireEvent.keyDown(list(container), { key: 'j' }) // clamp
      expect(activeRow(container)?.textContent).toContain('c.go')

      await fireEvent.keyDown(list(container), { key: 'k' })
      expect(activeRow(container)?.textContent).toContain('b.go')
      await fireEvent.keyDown(list(container), { key: 'ArrowUp' })
      expect(activeRow(container)?.textContent).toContain('a.go')
      await fireEvent.keyDown(list(container), { key: 'k' }) // clamp
      expect(activeRow(container)?.textContent).toContain('a.go')
    })

    it('Space toggles cursor file', async () => {
      const ontoggle = vi.fn()
      const { container } = render(FileSelectionPanel, { props: props({ ontoggle }) })
      await fireEvent.keyDown(list(container), { key: 'j' }) // cursor → b.go
      await fireEvent.keyDown(list(container), { key: ' ' })
      expect(ontoggle).toHaveBeenCalledWith('b.go')
    })

    it('a selects all unchecked; n deselects all checked — via ontoggle callback', async () => {
      const ontoggle = vi.fn()
      const { container } = render(FileSelectionPanel, {
        props: props({ selected: new SvelteSet(['b.go']), ontoggle }),
      })

      await fireEvent.keyDown(list(container), { key: 'a' })
      // a.go + c.go are unchecked → toggled. b.go already checked → not toggled.
      expect(ontoggle).toHaveBeenCalledWith('a.go')
      expect(ontoggle).toHaveBeenCalledWith('c.go')
      expect(ontoggle).toHaveBeenCalledTimes(2)
      ontoggle.mockClear()

      await fireEvent.keyDown(list(container), { key: 'n' })
      // Only b.go is in the (unchanged) selected set → only it toggles.
      // (This test's `selected` prop is static — ontoggle is parent's job.)
      expect(ontoggle).toHaveBeenCalledWith('b.go')
      expect(ontoggle).toHaveBeenCalledTimes(1)
    })

    // Windows/Linux Alt+A arrives as key 'a': it must not check every file
    // (Enter would then squash them all). Cmd/Ctrl+A go to the browser.
    it.each([
      ['a', { altKey: true }], ['n', { altKey: true }], [' ', { altKey: true }],
      ['a', { metaKey: true }], ['a', { ctrlKey: true }],
    ])('chord %j %o toggles nothing and is not consumed', async (key, mods) => {
      const ontoggle = vi.fn()
      const { container } = render(FileSelectionPanel, {
        props: props({ selected: new SvelteSet(['b.go']), ontoggle }),
      })
      const handler = vi.fn()
      document.addEventListener('keydown', handler)
      await fireEvent.keyDown(list(container), { key, ...mods })
      document.removeEventListener('keydown', handler)
      expect(ontoggle).not.toHaveBeenCalled()
      expect(handler.mock.calls[0][0].defaultPrevented).toBe(false)
    })

    it('Enter/Escape NOT handled — bubbles to global handler', async () => {
      const { container } = render(FileSelectionPanel, { props: props() })
      const handler = vi.fn()
      document.addEventListener('keydown', handler)
      await fireEvent.keyDown(list(container), { key: 'Enter' })
      await fireEvent.keyDown(list(container), { key: 'Escape' })
      expect(handler).toHaveBeenCalledTimes(2)
      expect(handler.mock.calls[0][0].defaultPrevented).toBe(false)
      expect(handler.mock.calls[1][0].defaultPrevented).toBe(false)
      document.removeEventListener('keydown', handler)
    })
  })

  describe('mouse', () => {
    it('click sets cursor + toggles; hover (mousemove) sets cursor only', async () => {
      const ontoggle = vi.fn()
      const { container } = render(FileSelectionPanel, { props: props({ ontoggle }) })
      const r = rows(container)

      // Hover is mousemove-delegated on the list container ([data-idx] rows),
      // not per-row mouseenter — the no-:hover pattern (layout shift under a
      // stationary pointer must not move the cursor).
      await fireEvent.mouseMove(r[2])
      expect(activeRow(container)?.textContent).toContain('c.go')
      expect(ontoggle).not.toHaveBeenCalled()

      await fireEvent.click(r[1])
      expect(activeRow(container)?.textContent).toContain('b.go')
      expect(ontoggle).toHaveBeenCalledWith('b.go')
    })

    it('All/None buttons fire ontoggle for each matching file', async () => {
      const ontoggle = vi.fn()
      const { getByText } = render(FileSelectionPanel, {
        props: props({ selected: new SvelteSet(['a.go']), ontoggle }),
      })
      await fireEvent.click(getByText('All'))
      expect(ontoggle).toHaveBeenCalledTimes(2) // b.go + c.go
    })
  })
})
