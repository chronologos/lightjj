import { describe, expect, it, vi, beforeEach, afterEach, type Mock } from 'vitest'
import { fireEvent, render } from '@testing-library/svelte'
import { tick } from 'svelte'

const staleCbs = vi.hoisted(() => new Set<(opId: string) => void>())
vi.mock('./api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('./api')>()
  return {
    ...actual,
    onStale: (cb: (opId: string) => void) => { staleCbs.add(cb); return () => { staleCbs.delete(cb) } },
    api: { ...actual.api, fileHistory: vi.fn(), diffRange: vi.fn(), indexPaths: vi.fn() },
  }
})

import FileComparePicker from './FileComparePicker.svelte'
import { api, type LogEntry } from './api'
import { waitFor } from '../testutil/wait-for'

const mockHistory = api.fileHistory as Mock
const mockDiffRange = api.diffRange as Mock

function entry(id: string, desc: string): LogEntry {
  return {
    commit: {
      change_id: id, commit_id: `c_${id}`, change_prefix: 2, commit_prefix: 2,
      is_working_copy: false, hidden: false, immutable: false, conflicted: false,
      divergent: false, empty: false, mine: true,
      timestamp: '2026-03-20 10:00:00.000 +00:00',
    },
    description: desc,
    graph_lines: [],
  }
}
const REVS = [entry('abcdefgh', 'newest'), entry('ijklmnop', 'older')]
const DIFF = [
  'diff --git a/f.ts b/f.ts', '--- a/f.ts', '+++ b/f.ts',
  '@@ -1,1 +1,1 @@', '-old', '+new', '',
].join('\n')

const parentKeys = vi.fn()
beforeEach(() => {
  parentKeys.mockReset()
  document.addEventListener('keydown', parentKeys)
  mockHistory.mockReset(); mockDiffRange.mockReset()
  mockHistory.mockResolvedValue(REVS)
  mockDiffRange.mockResolvedValue({ diff: DIFF })
})

afterEach(() => document.removeEventListener('keydown', parentKeys))

async function mount() {
  // against = newest → row 0 is "the revision you're viewing"; row 1 diffs.
  // Listen ABOVE the mount target: Svelte 5 delegates on* handlers to the
  // mount root, so stopPropagation there is what keeps keys from App's
  // window-level router. A document listener observes exactly that.
  const r = render(FileComparePicker, { props: { path: 'f.ts', against: 'c_abcdefgh', onclose: vi.fn() } })
  await tick(); await tick()
  return { ...r, parentKeys }
}

describe('FileComparePicker', () => {
  // The button unmounts while the index builds; focus falling to <body> would
  // hand j/k to the graph, which moves the revision and closes the picker.
  it('Load full history keeps the keyboard in the picker', async () => {
    ;(api.indexPaths as Mock).mockResolvedValue(undefined)
    const { container } = await mount()
    const button = () => container.querySelector<HTMLElement>('.fh-load-full')
    await waitFor(() => button() !== null)
    button()!.focus()
    await fireEvent.click(button()!)
    await waitFor(() => mockHistory.mock.calls.some(([, full]) => full === true))
    await waitFor(() => button() === null)
    expect(container.querySelector('.fcp-root')!.contains(document.activeElement)).toBe(true)
  })

  it('a refresh that drops the clicked row keeps the keyboard in the picker', async () => {
    const { container } = await mount()
    const row = container.querySelectorAll<HTMLElement>('.fh-row')[1]
    row.focus()
    await fireEvent.click(row)
    mockHistory.mockResolvedValue([REVS[0]])
    for (const cb of staleCbs) cb('op-2')
    await waitFor(() => container.querySelectorAll('.fh-row').length === 1)
    await tick()
    expect(container.querySelector('.fcp-root')!.contains(document.activeElement)).toBe(true)
  })

  it('diffs against the viewed revision again once that is rewritten', async () => {
    const { container, rerender } = await mount()
    await fireEvent.keyDown(container.querySelector('.fcp-root')!, { key: 'j' })
    await waitFor(() => mockDiffRange.mock.calls.length === 1)
    await rerender({ against: 'c_abcdefgh2' })
    await waitFor(() => mockDiffRange.mock.calls.length === 2)
    expect(mockDiffRange.mock.calls[1]).toEqual(['c_ijklmnop', 'c_abcdefgh2', ['f.ts']])
  })

  // #38: split toggle is picker-local; `|` toggles it and must NOT bubble to
  // App (the picker isn't in anyModalOpen — a leaked key would drive the graph).
  it("'|' and the header button toggle split view; the key doesn't bubble", async () => {
    vi.useFakeTimers()
    let r: Awaited<ReturnType<typeof mount>>
    try {
      r = await mount()
      await fireEvent.keyDown(r.container.querySelector('.fcp-root')!, { key: 'j' })
      await tick()
      vi.advanceTimersByTime(50)
    } finally { vi.useRealTimers() }
    const { container, parentKeys } = r
    await waitFor(() => container.querySelector('.diff-file') !== null)
    expect(container.querySelector('.split-view')).toBeNull()
    parentKeys.mockClear()
    await fireEvent.keyDown(container.querySelector('.fcp-root')!, { key: '|' })
    expect(container.querySelector('.split-view')).not.toBeNull()
    expect(parentKeys).not.toHaveBeenCalled()
    await fireEvent.click(container.querySelector('.panel-actions .btn')!)
    expect(container.querySelector('.split-view')).toBeNull()
  })

  it('modifier chords (Cmd+|, Ctrl+j) are left to the browser/App, not consumed', async () => {
    const { container, parentKeys } = await mount()
    parentKeys.mockClear()
    await fireEvent.keyDown(container.querySelector('.fcp-root')!, { key: '|', metaKey: true })
    expect(container.querySelector('.split-view')).toBeNull()
    expect(parentKeys).toHaveBeenCalledTimes(1) // bubbled, untouched
  })

  // German Mac layout types `|` as Option+7: altKey is set, but the key is
  // the symbol, not a chord (isChord). It must toggle THIS panel's split —
  // bubbling would reach App's router and flip FileHistoryPanel's instead.
  it("Option-typed '|' toggles split view; Alt+j still bubbles", async () => {
    vi.useFakeTimers()
    let r: Awaited<ReturnType<typeof mount>>
    try {
      r = await mount()
      await fireEvent.keyDown(r.container.querySelector('.fcp-root')!, { key: 'j' })
      await tick()
      vi.advanceTimersByTime(50)
    } finally { vi.useRealTimers() }
    const { container, parentKeys } = r
    await waitFor(() => container.querySelector('.diff-file') !== null)
    parentKeys.mockClear()
    await fireEvent.keyDown(container.querySelector('.fcp-root')!, { key: '|', altKey: true })
    expect(container.querySelector('.split-view')).not.toBeNull()
    expect(parentKeys).not.toHaveBeenCalled()
    await fireEvent.keyDown(container.querySelector('.fcp-root')!, { key: 'j', altKey: true })
    expect(parentKeys).toHaveBeenCalledTimes(1)
  })
})
