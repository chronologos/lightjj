import { describe, expect, it, vi, beforeEach, type Mock } from 'vitest'
import { fireEvent, render } from '@testing-library/svelte'
import { tick } from 'svelte'

const staleCbs = vi.hoisted(() => new Set<(opId: string) => void>())
vi.mock('./api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('./api')>()
  return {
    ...actual,
    onStale: (cb: (opId: string) => void) => { staleCbs.add(cb); return () => { staleCbs.delete(cb) } },
    api: { ...actual.api, fileHistory: vi.fn(), fileHistoryAt: vi.fn(), diffRange: vi.fn(), indexPaths: vi.fn() },
  }
})
/** An operation outside this panel: what the backend's op-id report does. */
const operation = (opId: string) => { for (const cb of staleCbs) cb(opId) }

import FileHistoryPanel from './FileHistoryPanel.svelte'
import { api, type LogEntry } from './api'
import { waitFor } from '../testutil/wait-for'

const mockHistory = api.fileHistory as Mock
const mockHistoryAt = api.fileHistoryAt as Mock
const mockDiffRange = api.diffRange as Mock
const mockIndexPaths = api.indexPaths as Mock

function entry(id: string, desc: string, immutable = false): LogEntry {
  return {
    commit: {
      change_id: id, commit_id: `c_${id}`, change_prefix: 2, commit_prefix: 2,
      is_working_copy: false, hidden: false, immutable, conflicted: false,
      divergent: false, empty: false, mine: true,
      timestamp: '2026-03-20 10:00:00.000 +00:00',
    },
    description: desc,
    graph_lines: [],
  }
}

const REVS = [
  entry('abcdefgh', 'newest change'),
  entry('ijklmnop', 'middle change'),
  entry('qrstuvwx', 'oldest change', true),
]

beforeEach(() => {
  mockHistory.mockReset()
  mockHistoryAt.mockReset()
  mockHistoryAt.mockResolvedValue([])
  mockDiffRange.mockReset()
  mockIndexPaths.mockReset()
  mockHistory.mockResolvedValue(REVS)
  mockDiffRange.mockResolvedValue({ diff: '' })
  mockIndexPaths.mockResolvedValue(undefined)
})

const pinOf = (id: string) => ({ commit_id: `c_${id}`, change_id: id })
async function mount(onclose = vi.fn(), initialPin: { commit_id: string; change_id: string } | null = null) {
  const r = render(FileHistoryPanel, { props: { path: 'src/lib/api.ts', onclose, initialPin } })
  await tick() // history.load effect fires
  await tick() // loader resolves + renders
  return { ...r, onclose }
}


const kd = (c: ReturnType<typeof render>['component'], key: string) =>
  (c as { handleKeydown: (e: KeyboardEvent) => boolean }).handleKeydown(new KeyboardEvent('keydown', { key }))

describe('FileHistoryPanel', () => {
  it('fetches history for the given path on mount (mutable-scoped by default)', async () => {
    await mount()
    expect(mockHistory).toHaveBeenCalledWith('src/lib/api.ts', false)
  })

  it('j/k moves cursorB, clamps at bounds', async () => {
    const { component, container } = await mount()
    const cursorRow = () => container.querySelector('.fh-cursor')?.getAttribute('data-idx')

    expect(cursorRow()).toBe('0')
    kd(component, 'j'); await tick(); expect(cursorRow()).toBe('1')
    kd(component, 'j'); await tick(); expect(cursorRow()).toBe('2')
    kd(component, 'j'); await tick(); expect(cursorRow()).toBe('2') // clamp
    kd(component, 'k'); await tick(); expect(cursorRow()).toBe('1')
    kd(component, 'k'); await tick(); expect(cursorRow()).toBe('0')
    kd(component, 'k'); await tick(); expect(cursorRow()).toBe('0') // clamp
  })

  it('Space pins A at current cursorB position', async () => {
    const { component, container } = await mount()
    const pinnedRow = () => container.querySelector('.fh-pinned')?.getAttribute('data-idx')

    expect(pinnedRow()).toBe('0')
    kd(component, 'j')
    kd(component, 'j')
    kd(component, ' ')
    await tick()
    expect(pinnedRow()).toBe('2')
  })

  it('A===B shows empty-state message, no diffRange call', async () => {
    const { container } = await mount()
    expect(container.querySelector('.fh-empty-state')?.textContent).toContain('Same revision')
    expect(mockDiffRange).not.toHaveBeenCalled()
  })

  it('moving B away from A triggers diffRange(B→A) after 50ms debounce', async () => {
    vi.useFakeTimers()
    try {
      const { component } = await mount()
      kd(component, 'j')
      await tick()
      expect(mockDiffRange).not.toHaveBeenCalled()  // debounce not elapsed
      vi.advanceTimersByTime(50)
      // bug_001: from=B(older), to=A(newer) — green shows additions over time.
      expect(mockDiffRange).toHaveBeenCalledWith('c_ijklmnop', 'c_abcdefgh', ['src/lib/api.ts'])
    } finally {
      vi.useRealTimers()
    }
  })

  it('rapid j/k fires only ONE diffRange (debounce coalesces)', async () => {
    vi.useFakeTimers()
    try {
      const { component } = await mount()
      kd(component, 'j'); kd(component, 'j')  // B → index 2
      await tick()
      vi.advanceTimersByTime(50)
      expect(mockDiffRange).toHaveBeenCalledTimes(1)
      expect(mockDiffRange).toHaveBeenCalledWith('c_qrstuvwx', 'c_abcdefgh', ['src/lib/api.ts'])
    } finally {
      vi.useRealTimers()
    }
  })

  it('Escape calls onclose', async () => {
    const { component, onclose } = await mount()
    expect(kd(component, 'Escape')).toBe(true)
    expect(onclose).toHaveBeenCalledOnce()
  })

  it('row click sets cursorB', async () => {
    const { container } = await mount()
    const rows = container.querySelectorAll('.fh-row')
    await fireEvent.click(rows[2])
    expect(container.querySelector('.fh-cursor')?.getAttribute('data-idx')).toBe('2')
  })

  it('immutable rows are dimmed', async () => {
    const { container } = await mount()
    const rows = container.querySelectorAll('.fh-row')
    expect(rows[2].classList.contains('fh-immutable')).toBe(true)
    expect(rows[0].classList.contains('fh-immutable')).toBe(false)
  })

  // initialPin ("View history" from a revision): the rail must skip the
  // mutable tier entirely and pin A by commit_id in the FULL list. Previously
  // both tiers raced; the one-shot pin resolved an index against whichever
  // landed first, then the other list replaced it → A named a different commit.
  it('initialPin: skips the mutable tier and pins A by commit_id in the full list', async () => {
    // Mutable tier would be WIP-only; full has the immutable target at index 2.
    mockHistory.mockImplementation((_p: string, full: boolean) =>
      Promise.resolve(full ? REVS : REVS.slice(0, 1)))
    const { container } = await mount(vi.fn(), pinOf('qrstuvwx'))
    await waitFor(() => container.querySelectorAll('.fh-row').length === 3)
    expect(mockHistory).not.toHaveBeenCalledWith('src/lib/api.ts', false)
    expect(mockHistory).toHaveBeenCalledWith('src/lib/api.ts', true)
    expect(container.querySelector('.fh-pinned')?.getAttribute('data-idx')).toBe('2')
  })

  it('initialPin not in history → A falls back to the newest row', async () => {
    const { container } = await mount(vi.fn(), pinOf('nope'))
    await waitFor(() => container.querySelectorAll('.fh-row').length === 3)
    await waitFor(() => container.querySelector('.fh-pinned')?.getAttribute('data-idx') === '0')
    expect(container.querySelector('.fh-pin-note')).not.toBeNull()
  })

  it('a pin whose lookup failed falls back to the newest row and says so, until Space', async () => {
    mockHistoryAt.mockRejectedValue(new Error('timeout'))
    const { component, container } = await mount(vi.fn(), pinOf('nope'))
    await waitFor(() => container.querySelector('.fh-pin-note') !== null)
    expect(container.querySelector('.fh-pinned')?.getAttribute('data-idx')).toBe('0')
    kd(component, 'j'); kd(component, ' '); await tick()
    expect(container.querySelector('.fh-pin-note')).toBeNull()
  })

  const pinnedRow = (c: HTMLElement) => c.querySelector('.fh-pinned')?.getAttribute('data-idx')
  const cursorRow = (c: HTMLElement) => c.querySelector('.fh-cursor')?.getAttribute('data-idx')
  const cardA = (c: HTMLElement) => c.querySelector('.fh-card-a .fh-card-desc')?.textContent

  // Opened from an older revision: A below B. Diffing B→A there showed every
  // later edit as a removal.
  it('A older than B: the diff still runs from the older to the newer', async () => {
    const { container } = await mount(vi.fn(), pinOf('qrstuvwx'))
    await waitFor(() => mockDiffRange.mock.calls.length > 0)
    expect(cursorRow(container)).toBe('0')
    expect(mockDiffRange.mock.calls).toEqual([['c_qrstuvwx', 'c_abcdefgh', ['src/lib/api.ts']]])
    expect(container.querySelector('.fh-direction')?.getAttribute('title')).toBe('Changes from A to B')
  })

  // H in the file tree, on a file the tree's revision didn't change.
  it('initialPin that left the file alone pins the revision whose version it shows', async () => {
    mockHistoryAt.mockResolvedValue([REVS[1]])
    const { container } = await mount(vi.fn(), pinOf('untouched'))
    await waitFor(() => pinnedRow(container) === '1')
    expect(mockHistoryAt.mock.calls).toEqual([['src/lib/api.ts', 'c_untouched']])
    expect(cardA(container)).toBe('middle change')
  })

  it('a pin older than the whole list (its 500-row limit) is still A, and the older side', async () => {
    mockHistoryAt.mockResolvedValue([entry('ancient', 'beyond the list')])
    const { container } = await mount(vi.fn(), pinOf('untouched'))
    await waitFor(() => mockDiffRange.mock.calls.length > 0)
    expect(cardA(container)).toBe('beyond the list')
    expect(pinnedRow(container)).toBeUndefined()
    expect(mockDiffRange.mock.calls).toEqual([['c_ancient', 'c_abcdefgh', ['src/lib/api.ts']]])
  })

  it('Space while the pin is being looked up wins over its answer', async () => {
    let answer!: (r: LogEntry[]) => void
    mockHistoryAt.mockReturnValue(new Promise(r => { answer = r }))
    const { component, container } = await mount(vi.fn(), pinOf('untouched'))
    await waitFor(() => mockHistoryAt.mock.calls.length === 1)
    kd(component, 'j'); kd(component, 'j'); kd(component, ' ')
    await waitFor(() => pinnedRow(container) === '2')
    expect(container.querySelector('.fh-empty-state')?.textContent).toContain('Same revision')
    answer([REVS[1]])
    await new Promise(r => setTimeout(r, 20))
    expect(pinnedRow(container)).toBe('2')
  })

  // An operation outside the panel (the CLI, an agent) while it is open.
  it('refetches on a new op-id, and A and B follow their rewritten revisions', async () => {
    const { component, container } = await mount()
    kd(component, 'j'); kd(component, ' '); kd(component, 'j')
    await tick()
    expect([pinnedRow(container), cursorRow(container)]).toEqual(['1', '2'])
    const rewritten = (r: LogEntry) => ({ ...r, commit: { ...r.commit, commit_id: r.commit.commit_id + '2' } })
    mockHistory.mockResolvedValue([entry('newchange', 'landed outside'), ...REVS.map(rewritten)])
    operation('op-2')
    await waitFor(() => container.querySelectorAll('.fh-row').length === 4)
    await tick()
    expect([pinnedRow(container), cursorRow(container)]).toEqual(['2', '3'])
    await waitFor(() => mockDiffRange.mock.calls.at(-1)?.[0] === 'c_qrstuvwx2')
    expect(mockDiffRange.mock.calls.at(-1)).toEqual(['c_qrstuvwx2', 'c_ijklmnop2', ['src/lib/api.ts']])
  })

  it('a failed refresh keeps the rows and says so; the next operation retries', async () => {
    const { container } = await mount()
    mockHistory.mockRejectedValueOnce(new Error('jj is busy'))
    operation('op-2')
    await waitFor(() => container.querySelector('.fh-error') !== null)
    expect(container.querySelector('.fh-error')?.textContent).toContain('jj is busy')
    expect(container.querySelectorAll('.fh-row').length).toBe(3)
    operation('op-3')
    await waitFor(() => container.querySelector('.fh-error') === null)
  })

  it("never takes the other copy of a divergent change for a rewritten one", async () => {
    const copy = (commit_id: string) => {
      const e = entry('ijklmnop', commit_id)
      return { ...e, commit: { ...e.commit, commit_id, divergent: true } }
    }
    mockHistory.mockResolvedValue([REVS[0], copy('c_one'), copy('c_two')])
    const { component, container } = await mount()
    kd(component, 'j'); kd(component, 'j'); kd(component, ' '); await tick()
    expect(cardA(container)).toBe('c_two')
    mockHistory.mockResolvedValue([REVS[0], copy('c_one'), copy('c_two2')])
    operation('op-2')
    await waitFor(() => container.querySelector('.fh-pin-note') !== null)
    expect(pinnedRow(container)).toBe('0')
  })

  // The other copy alone in the list (this one no longer touches the file, or
  // was abandoned) looks like the rewritten version of the one that was pinned.
  it.each([true, false])('a divergent copy that left the list is lost, not swapped for the other (still divergent: %s)', async (divergent) => {
    const copy = (commit_id: string, divergent: boolean) => {
      const e = entry('ijklmnop', commit_id)
      return { ...e, commit: { ...e.commit, commit_id, divergent } }
    }
    mockHistory.mockResolvedValue([REVS[0], copy('c_one', true), copy('c_two', true)])
    const { component, container } = await mount()
    kd(component, 'j'); kd(component, 'j'); kd(component, ' '); await tick()
    expect(cardA(container)).toBe('c_two')
    mockHistory.mockResolvedValue([REVS[0], copy('c_one', divergent)])
    operation('op-2')
    await waitFor(() => container.querySelectorAll('.fh-row').length === 2)
    await waitFor(() => pinnedRow(container) === '0')
    expect(cursorRow(container)).toBe('0')
    expect(container.querySelector('.fh-pin-note')).not.toBeNull()
    expect(container.querySelector('.fh-cursor-lost')).not.toBeNull()
    kd(component, 'j'); kd(component, ' '); await tick()
    expect(container.querySelector('.fh-pin-note')).toBeNull()
    expect(container.querySelector('.fh-cursor-lost')).toBeNull()
  })

  it('a revision that becomes divergent and is rewritten is lost, not taken for the one copy listed', async () => {
    const { container } = await mount(vi.fn(), pinOf('ijklmnop'))
    await waitFor(() => pinnedRow(container) === '1')
    mockHistory.mockResolvedValue([REVS[0], { ...REVS[1], commit: { ...REVS[1].commit, commit_id: 'c_copy', divergent: true } }])
    operation('op-2')
    await waitFor(() => container.querySelector('.fh-pin-note') !== null)
    expect(pinnedRow(container)).toBe('0')
  })

  // App names a divergent revision by its commit id in both fields (effectiveId).
  it('a pin opened on a divergent copy follows it once the other copy is gone', async () => {
    const at = (commit_id: string, divergent: boolean) =>
      ({ ...REVS[1], commit: { ...REVS[1].commit, commit_id, divergent } })
    mockHistory.mockResolvedValue([REVS[0], at('c_mine', true)])
    const { container } = await mount(vi.fn(), { commit_id: 'c_mine', change_id: 'c_mine' })
    await waitFor(() => pinnedRow(container) === '1')
    mockHistory.mockResolvedValue([REVS[2], REVS[0], at('c_mine', false)])
    operation('op-2')
    await waitFor(() => pinnedRow(container) === '2')
    mockHistory.mockResolvedValue([REVS[0], at('c_described', false)])
    operation('op-3')
    await waitFor(() => container.querySelectorAll('.fh-row').length === 2)
    await waitFor(() => pinnedRow(container) === '1')
    expect(container.querySelector('.fh-pin-note')).toBeNull()
  })

  it('opening with a pin loads the full history once', async () => {
    const { container } = await mount(vi.fn(), pinOf('qrstuvwx'))
    await waitFor(() => pinnedRow(container) === '2')
    await new Promise(r => setTimeout(r, 30))
    expect(mockHistory).toHaveBeenCalledTimes(1)
  })

  it('H on a file merged from two revisions says A is only one of them', async () => {
    mockHistoryAt.mockResolvedValue([REVS[1], REVS[2]])
    const { container } = await mount(vi.fn(), pinOf('untouched'))
    await waitFor(() => pinnedRow(container) === '1')
    expect(container.querySelector('.fh-pin-note')?.textContent).toContain('merges 2 revisions')
  })

  it('WIP rows still say so while the full history loads and after it failed; the button retries', async () => {
    let fail!: (e: Error) => void
    const wip = REVS.slice(0, 2)
    mockHistory.mockResolvedValueOnce(wip)
    const { container } = await mount()
    mockHistory.mockReturnValueOnce(new Promise((_, r) => { fail = r }))
    await fireEvent.click(container.querySelector('.fh-load-full')!)
    await waitFor(() => container.querySelector('.fh-scoped')?.textContent?.includes('Loading full history') === true)
    expect(container.querySelector('.fh-scoped')?.textContent).toContain('showing your WIP only')
    fail(new Error('timed out'))
    await waitFor(() => container.querySelector('.fh-error') !== null)
    expect(container.querySelector('.fh-scoped')?.textContent).toContain('showing your WIP only')
    await fireEvent.click(container.querySelector('.fh-load-full')!)
    await waitFor(() => container.querySelectorAll('.fh-row').length === 3)
    expect(container.querySelector('.fh-scoped')).toBeNull()
    expect(container.querySelector('.fh-error')).toBeNull()
  })

  it('an op-id during the index build does not load the mutable tier', async () => {
    let built!: () => void
    mockIndexPaths.mockReturnValue(new Promise<void>(r => { built = r }))
    const { container } = await mount(vi.fn(), pinOf('qrstuvwx'))
    operation('op-2')
    await new Promise(r => setTimeout(r, 20))
    expect(mockHistory).not.toHaveBeenCalled()
    built()
    await waitFor(() => pinnedRow(container) === '2')
    expect(mockHistory.mock.calls.every(([, full]) => full === true)).toBe(true)
  })

  // The mutable tier is the default for speed; the rest must stay reachable
  // however many WIP rows there are.
  it('offers the full history under any number of WIP rows, and stops once loaded', async () => {
    const wip = ['a', 'b', 'c', 'd', 'e', 'f'].map(x => entry(x.repeat(8), `wip ${x}`))
    mockHistory.mockImplementation((_p: string, full: boolean) =>
      Promise.resolve(full ? [...wip, REVS[2]] : wip))
    const { container } = await mount()
    await waitFor(() => container.querySelectorAll('.fh-row').length === 6)
    expect(container.querySelector('.fh-scoped')?.textContent).toContain('showing your WIP only')
    await fireEvent.click(container.querySelector('.fh-load-full')!)
    await waitFor(() => container.querySelectorAll('.fh-row').length === 7)
    expect(container.querySelector('.fh-load-full')).toBeNull()
  })

  // List swap (mutable → "Load full history") must carry cursor B and pin A
  // across by identity, not leave raw indices pointing at whatever row lands.
  it('Load full history keeps cursor AND pin on their (different) commits', async () => {
    // Mutable tier: middle + oldest (A latches to middle at row 0). Move B to
    // oldest, then Load full → A must follow "middle" (→1), B "oldest" (→2);
    // a regression deriving one from the other, or leaving raw indices, fails.
    mockHistory.mockImplementation((_p: string, full: boolean) =>
      Promise.resolve(full ? REVS : [REVS[1], REVS[2]]))
    const { component, container } = await mount()
    await waitFor(() => container.querySelectorAll('.fh-row').length === 2)
    kd(component, 'j'); await tick()
    expect(container.querySelector('.fh-cursor')?.getAttribute('data-idx')).toBe('1')
    expect(container.querySelector('.fh-pinned')?.getAttribute('data-idx')).toBe('0')
    await fireEvent.click(container.querySelector('.fh-load-full')!)
    await waitFor(() => container.querySelectorAll('.fh-row').length === 3)
    expect(container.querySelector('.fh-pinned')?.getAttribute('data-idx')).toBe('1')
    expect(container.querySelector('.fh-cursor')?.getAttribute('data-idx')).toBe('2')
    // Space after the swap re-pins A to B's commit (identity, not stale index).
    kd(component, 'k'); kd(component, 'k'); kd(component, ' '); await tick()
    expect(container.querySelector('.fh-pinned')?.getAttribute('data-idx')).toBe('0')
  })

  // #38: split/unified toggle is panel-local (seeded from config, never
  // written back — DiffPanel underneath guards editor buffers on that key).
  it("'|' and the header button toggle split view for the rendered diff", async () => {
    mockDiffRange.mockResolvedValue({ diff: [
      'diff --git a/src/lib/api.ts b/src/lib/api.ts',
      '--- a/src/lib/api.ts', '+++ b/src/lib/api.ts',
      '@@ -1,1 +1,1 @@', '-old', '+new', '',
    ].join('\n') })
    vi.useFakeTimers()
    let r: Awaited<ReturnType<typeof mount>>
    try {
      r = await mount()
      kd(r.component, 'j'); await tick()
      vi.advanceTimersByTime(50)
    } finally { vi.useRealTimers() }
    const { component, container } = r
    await waitFor(() => container.querySelector('.diff-file') !== null)
    expect(container.querySelector('.split-view')).toBeNull()
    expect(kd(component, '|')).toBe(true)
    await tick()
    expect(container.querySelector('.split-view')).not.toBeNull()
    await fireEvent.click(container.querySelector('.panel-actions .btn')!)
    expect(container.querySelector('.split-view')).toBeNull()
  })

  it('handleKeydown returns true only for consumed keys', async () => {
    const { component } = await mount()
    expect(kd(component, 'j')).toBe(true)
    expect(kd(component, 'ArrowUp')).toBe(true)
    expect(kd(component, ' ')).toBe(true)
    expect(kd(component, 'x')).toBe(false)
  })
})
