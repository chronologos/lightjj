import { describe, it, expect, vi, beforeEach, afterEach, type Mock } from 'vitest'
import { render, fireEvent } from '@testing-library/svelte'

// Mock api BEFORE component import — DivergencePanel's $effect captures api.*
// at module eval time. importOriginal keeps pure helpers (types, diffTargetKey).
vi.mock('./api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('./api')>()
  return {
    ...actual,
    api: {
      ...actual.api,
      divergence: vi.fn(),
      files: vi.fn(),
      diffRange: vi.fn().mockResolvedValue({ diff: '' }),
    },
  }
})

import DivergencePanel from './DivergencePanel.svelte'
import { api } from './api'
import { entry as e } from './divergence.fixtures'

const mockDivergence = api.divergence as Mock
const mockFiles = api.files as Mock
const mockDiffRange = api.diffRange as Mock

// settle: two macrotasks — covers the chained .then in the mount $effect.
const settle = async () => {
  await new Promise(r => setTimeout(r, 0))
  await new Promise(r => setTimeout(r, 0))
}

function handlers() {
  return {
    onkeep: vi.fn().mockResolvedValue(undefined),
    onsplit: vi.fn().mockResolvedValue(undefined),
    onsquash: vi.fn().mockResolvedValue(undefined),
    onabandon: vi.fn().mockResolvedValue(undefined),
    onclose: vi.fn(),
    opId: null as string | null,
    graphStale: false,
    graphFailed: false,
    onreload: vi.fn(),
  }
}

beforeEach(() => {
  vi.clearAllMocks()
  mockDiffRange.mockResolvedValue({ diff: '' })
  mockFiles.mockResolvedValue([])
})

// Simple 2-column same-parent group. The workhorse fixture.
const twoColumn = [
  e({ change_id: 'X', commit_id: 'x0', parent_commit_ids: ['p'], parent_change_ids: ['P'] }),
  e({ change_id: 'X', commit_id: 'x1', parent_commit_ids: ['p'], parent_change_ids: ['P'] }),
]

describe('DivergencePanel — mount flow', () => {
  it('loads and shows 2 columns for simple 2-way divergence', async () => {
    mockDivergence.mockResolvedValue(twoColumn)
    const { container } = render(DivergencePanel, { props: { changeId: 'X', ...handlers() } })
    await settle()
    expect(container.querySelectorAll('.version-col')).toHaveLength(2)
  })

  it('finds group when changeId is a MID-stack member (not root)', async () => {
    // Stack root=A, chain=[A,B]. User clicked B. Panel must find B in changeIds.
    mockDivergence.mockResolvedValue([
      e({ change_id: 'A', commit_id: 'a0', parent_commit_ids: ['t0'], parent_change_ids: ['T'] }),
      e({ change_id: 'A', commit_id: 'a1', parent_commit_ids: ['t1'], parent_change_ids: ['T'] }),
      e({ change_id: 'B', commit_id: 'b0', parent_commit_ids: ['a0'], parent_change_ids: ['A'] }),
      e({ change_id: 'B', commit_id: 'b1', parent_commit_ids: ['a1'], parent_change_ids: ['A'] }),
    ])
    const { container } = render(DivergencePanel, { props: { changeId: 'B', ...handlers() } })
    await settle()
    expect(container.querySelectorAll('.version-col')).toHaveLength(2)
    expect(container.querySelector('.error-message')).toBeNull()
  })

  it('immutable-sibling (1-copy group): hardcoded buttons, no columns', async () => {
    // The other copy was filtered by `& mutable()` — only 1 entry returned.
    mockDivergence.mockResolvedValue([
      e({ change_id: 'X', commit_id: 'x_mut', parent_commit_ids: ['p'], parent_change_ids: ['P'] }),
    ])
    const { container } = render(DivergencePanel, { props: { changeId: 'X', ...handlers() } })
    await settle()
    expect(container.querySelectorAll('.version-col')).toHaveLength(0)
    expect(container.textContent).toContain('immutable')
    // Split-identity is the primary card (via immutableSiblingCopy)
    expect(container.querySelector('.strategy-apply')).not.toBeNull()
  })

  it('no matching group → error message', async () => {
    mockDivergence.mockResolvedValue(twoColumn)  // group for X, not Y
    const { container } = render(DivergencePanel, { props: { changeId: 'Y', ...handlers() } })
    await settle()
    expect(container.querySelector('.error-message')?.textContent).toContain('No actionable')
  })

  it('api.divergence failure → error message (not silent)', async () => {
    mockDivergence.mockRejectedValue(new Error('backend 500'))
    const { container } = render(DivergencePanel, { props: { changeId: 'X', ...handlers() } })
    await settle()
    expect(container.querySelector('.error-message')?.textContent).toContain('backend 500')
  })

  it('api.files failure → bubbles to error (NOT silent empty fileUnion)', async () => {
    // DivergencePanel.svelte:141-144: silently-empty fileUnion would make
    // refineRebaseKind → pure-rebase → HIGH-confidence WRONG recommendation.
    // Failure must bubble to the outer catch → panel error.
    mockDivergence.mockResolvedValue(twoColumn)
    mockFiles.mockRejectedValue(new Error('files API down'))
    const { container } = render(DivergencePanel, { props: { changeId: 'X', ...handlers() } })
    await settle()
    expect(container.querySelector('.error-message')?.textContent).toContain('files API down')
    expect(container.querySelectorAll('.version-col')).toHaveLength(0)  // group never set
  })
})

// jj counts the hidden and immutable copies that the panel's data leaves out,
// so a column's index isn't its number.
describe("DivergencePanel — jj's numbers", () => {
  it('names the copies by change_offset, everywhere it names one', async () => {
    mockDivergence.mockResolvedValue([
      e({ change_id: 'X', commit_id: 'x1', change_offset: 1, parent_commit_ids: ['p'], parent_change_ids: ['P'] }),
      e({ change_id: 'X', commit_id: 'x3', change_offset: 3, parent_commit_ids: ['q'], parent_change_ids: ['Q'], wc_reachable: true }),
    ])
    const { container } = render(DivergencePanel, { props: { changeId: 'X', ...handlers() } })
    await settle()
    const text = (sel: string) => [...container.querySelectorAll(sel)].map(el => el.textContent?.trim())
    expect(text('.col-idx')).toEqual(['/1', '/3'])
    expect(text('.cell-change-id')).toEqual(['X/1', 'X/3'])
    expect(text('.compare-label')).toEqual(['Diff /1 → /3'])
    expect(text('.live-hint')).toEqual(['(copy /3 is live)'])
    expect(text('.strategy-target')).toEqual(['/3'])
    expect(container.querySelector('.strategy-apply')!.getAttribute('title')).toBe('Keep /3 (abandons others)')
    expect(container.textContent).not.toMatch(/\/[02]\b/)
  })

  it('each level of a stack carries its own numbers', async () => {
    mockDivergence.mockResolvedValue([
      e({ change_id: 'A', commit_id: 'a0', change_offset: 0, parent_commit_ids: ['t0'], parent_change_ids: ['T'] }),
      e({ change_id: 'A', commit_id: 'a1', change_offset: 1, parent_commit_ids: ['t1'], parent_change_ids: ['T'] }),
      e({ change_id: 'B', commit_id: 'b0', change_offset: 0, parent_commit_ids: ['a1'], parent_change_ids: ['A'] }),
      e({ change_id: 'B', commit_id: 'b1', change_offset: 1, parent_commit_ids: ['a0'], parent_change_ids: ['A'] }),
    ])
    const { container } = render(DivergencePanel, { props: { changeId: 'A', ...handlers() } })
    await settle()
    const cols = [...container.querySelectorAll('.version-col')].map(c =>
      [...c.querySelectorAll('.cell-change-id, .cell-commit-id')].map(el => el.textContent))
    expect(cols).toEqual([['A/0', 'a0', 'B/1', 'b1'], ['A/1', 'a1', 'B/0', 'b0']])
  })

  it("heads a column that has no copy of the root with a dash, not a number", async () => {
    mockDivergence.mockResolvedValue([
      e({ change_id: 'A', commit_id: 'a0', change_offset: 0, parent_commit_ids: ['t0'], parent_change_ids: ['T'] }),
      e({ change_id: 'A', commit_id: 'a1', change_offset: 1, parent_commit_ids: ['t1'], parent_change_ids: ['T'] }),
      e({ change_id: 'B', commit_id: 'b0', change_offset: 0, parent_commit_ids: ['a0'], parent_change_ids: ['A'] }),
      e({ change_id: 'B', commit_id: 'b1', change_offset: 1, parent_commit_ids: ['a0'], parent_change_ids: ['A'] }),
      e({ change_id: 'B', commit_id: 'b2', change_offset: 2, parent_commit_ids: ['a1'], parent_change_ids: ['A'] }),
    ])
    const { container } = render(DivergencePanel, { props: { changeId: 'A', ...handlers() } })
    await settle()
    expect([...container.querySelectorAll('.col-idx')].map(el => el.textContent)).toEqual(['/0', '/1', '—'])
  })
})

// jj renumbers the copies on any rewrite of one, so once the repository moved
// on, a /N typed from this page may be the other copy.
describe('DivergencePanel — out of date', () => {
  const warning = (c: HTMLElement) => c.querySelector('.out-of-date')
  const copies = (...v: [string, number][]) => v.map(([commit_id, change_offset]) =>
    e({ change_id: 'X', commit_id, change_offset, parent_commit_ids: ['p'], parent_change_ids: ['P'] }))
  const before = copies(['x0', 1], ['x1', 0])
  const renumbered = copies(['x0b', 0], ['x1', 1]) // x0 was edited: both numbers moved
  const child = e({ change_id: 'D', commit_id: 'desc', parent_commit_ids: ['x0'], parent_change_ids: ['X'], divergent: false, description: 'user work' })

  /** The open panel, with `entries` on screen. `after` serves another response
   *  and reports the operation behind it. */
  async function open(entries = before, props = {}) {
    mockDivergence.mockResolvedValue(entries)
    const h = { ...handlers(), ...props }
    const { container, rerender, component } = render(DivergencePanel, { props: { changeId: 'X', ...h } })
    await settle()
    expect(warning(container)).toBeNull()
    let op = 0
    const after = async (answer: () => Promise<unknown>) => {
      mockDivergence.mockImplementation(answer)
      await rerender({ opId: `op${++op}` })
      await settle()
      return warning(container)
    }
    return { container, rerender, h, after, holdsGraph: () => (component as unknown as { holdsGraph(): boolean }).holdsGraph() }
  }

  it('says nothing after an operation that changed nothing it shows, and lets the graph refresh', async () => {
    const elsewhere = e({ change_id: 'Z', commit_id: 'z0', change_offset: 0 })
    const { container, after, holdsGraph } = await open([...before, elsewhere])
    const text = container.textContent
    expect(await after(async () => [...before, { ...elsewhere, commit_id: 'z0b' }])).toBeNull()
    expect(mockDivergence).toHaveBeenCalledTimes(2) // it did look
    expect(holdsGraph()).toBe(false)
    expect(container.textContent).toBe(text)
  })

  it.each<[string, unknown[]]>([
    ['a copy was rewritten, which renumbers them', renumbered],
    ['only the numbers moved', copies(['x0', 0], ['x1', 1])],
    ['a third copy', [...before, ...copies(['x2', 2])]],
    ['one copy left', copies(['x1', 0])],
    ['none left', []],
    ['a bookmark moved onto a copy, which a Keep would move', [{ ...before[0], bookmarks: ['feat'] }, before[1]]],
    ['new work on a copy, which a Keep would take along', [...before, child]],
  ])('warns when what it shows changed, holds the graph, and offers Reload: %s', async (_, answer) => {
    const { container, h, after, holdsGraph } = await open()
    const cols = container.querySelector('.version-columns')!.innerHTML
    const w = await after(async () => answer)
    expect(w!.textContent).toContain('may be out of date')
    expect(holdsGraph()).toBe(true)
    expect(container.querySelector('.version-columns')!.innerHTML).toBe(cols) // nothing swaps by itself
    await fireEvent.click(w!.querySelector('button')!)
    expect(h.onreload).toHaveBeenCalledOnce()
  })

  it('takes the warning back when an undo restores what it shows', async () => {
    const { after } = await open()
    expect(await after(async () => renumbered)).not.toBeNull()
    expect(await after(async () => before)).toBeNull()
  })

  it('warns when the check fails, until one succeeds', async () => {
    const { after, holdsGraph } = await open()
    expect(await after(async () => { throw new Error('jj failed') })).not.toBeNull()
    expect(holdsGraph()).toBe(true)
    expect(await after(async () => before)).toBeNull()
    expect(holdsGraph()).toBe(false)
  })

  it.each([
    ['changed nothing', before, false],
    ['renumbered the copies', renumbered, true],
  ])('checks an operation that lands while it loads: %s', async (_, answer, warns) => {
    let first!: (v: unknown) => void
    mockDivergence.mockReturnValueOnce(new Promise(r => { first = r })).mockResolvedValue(answer)
    const { container, rerender } = render(DivergencePanel, { props: { changeId: 'X', ...handlers() } })
    await rerender({ opId: 'op1' })
    first(before)
    await settle()
    await settle()
    expect(container.querySelectorAll('.version-col')).toHaveLength(2)
    expect(mockDivergence).toHaveBeenCalledTimes(2)
    expect(warning(container) !== null).toBe(warns)
  })

  describe('while it cannot tell', () => {
    beforeEach(() => { vi.useFakeTimers() })
    afterEach(() => { vi.useRealTimers() })
    const pass = (ms: number) => vi.advanceTimersByTimeAsync(ms)
    async function openFake(props = {}) {
      mockDivergence.mockResolvedValue(before)
      const r = render(DivergencePanel, { props: { changeId: 'X', ...handlers(), ...props } })
      await pass(10)
      return r
    }

    it('warns when a check does not come back, and stops once it does', async () => {
      const { container, rerender } = await openFake()
      let answer!: (v: unknown) => void
      mockDivergence.mockReturnValue(new Promise(r => { answer = r }))
      await rerender({ opId: 'op1' })
      await pass(4900)
      expect(warning(container)).toBeNull() // a slow jj is no reason to warn
      await pass(200)
      expect(warning(container)).not.toBeNull()
      answer(before)
      await pass(10)
      expect(warning(container)).toBeNull()
    })

    it('warns when the graph beside it stays behind', async () => {
      const { container, rerender } = await openFake({ graphStale: true })
      expect(warning(container)).toBeNull()
      await pass(5000)
      expect(warning(container)).not.toBeNull()
      await rerender({ graphStale: false })
      expect(warning(container)).toBeNull()
    })
  })

  it("warns at once when the graph's own refresh failed", async () => {
    const { container, rerender } = await open()
    await rerender({ graphStale: true, graphFailed: true })
    expect(warning(container)).not.toBeNull()
  })

  it("stays quiet while a Keep runs: its own operations move the op-id", async () => {
    let done!: () => void
    const { container, h, after } = await open(before, { onkeep: vi.fn(() => new Promise<void>(r => { done = r })) })
    await fireEvent.click(container.querySelectorAll('.keep-btn')[1])
    expect(h.onkeep).toHaveBeenCalledOnce()
    expect(await after(async () => renumbered)).toBeNull()
    expect(mockDivergence).toHaveBeenCalledTimes(1)
    done() // failed without closing the panel: now it looks
    await settle()
    expect(warning(container)).not.toBeNull()
  })

  // The warning used to push the content down as it appeared, sliding a Keep
  // under a pointer that aimed at something else.
  it('adds the warning to the fixed-height header, and nothing above the content', async () => {
    const { container, after } = await open()
    const children = () => [...container.querySelector('.divergence-panel')!.children].map(c => c.classList[0])
    const was = children()
    const w = await after(async () => renumbered)
    expect(w!.closest('.panel-header')).not.toBeNull()
    expect(children()).toEqual(was)
  })

  it('leaves an open confirm and its plan as they were, with the warning outside its overlay', async () => {
    const { container, h, after } = await open([...before, child])
    await fireEvent.click(container.querySelectorAll('.keep-btn')[1])
    const confirm = container.querySelector('.confirm-box')!.textContent
    const w = await after(async () => [...renumbered, { ...child, parent_commit_ids: ['x0b'] }])
    expect(container.querySelector('.confirm-box')!.textContent).toBe(confirm)
    expect(container.querySelector('.panel-content')!.contains(w)).toBe(false) // the overlay covers .panel-content
    await fireEvent.click(container.querySelector('.dp-btn-abandon')!)
    expect(h.onkeep.mock.calls[0][0].abandonCommitIds.toSorted()).toEqual(['desc', 'x0'])
  })

  it('counts edits further up only while a confirm lists that work', async () => {
    const top = e({ change_id: 'T', commit_id: 'top', parent_commit_ids: ['desc'], parent_change_ids: ['D'], divergent: false })
    const { container, after } = await open([...before, child, top])
    expect(await after(async () => [...before, child, { ...top, commit_id: 'topb' }])).toBeNull()
    await fireEvent.click(container.querySelectorAll('.keep-btn')[1])
    expect(container.querySelector('.confirm-box')).not.toBeNull()
    expect(warning(container)).not.toBeNull()
  })

  it.each<[string, () => void]>([
    ['the versions', () => mockDivergence.mockRejectedValue(new Error('jj failed'))],
    ['their files', () => { mockDivergence.mockResolvedValue(before); mockFiles.mockRejectedValue(new Error('jj failed')) }],
  ])('offers to try again when loading %s fails, without holding the graph', async (_, breakIt) => {
    breakIt()
    const h = handlers()
    const { container, component } = render(DivergencePanel, { props: { changeId: 'X', ...h } })
    await settle()
    expect(container.querySelector('.error-message')!.textContent).toBe('jj failed')
    expect((component as unknown as { holdsGraph(): boolean }).holdsGraph()).toBe(false)
    await fireEvent.click(container.querySelector('.retry')!)
    expect(h.onreload).toHaveBeenCalledOnce()
  })

  it('offers no retry when there is simply nothing left to resolve', async () => {
    const { container } = await open([])
    expect(container.querySelector('.error-message')!.textContent).toContain('already resolved')
    expect(container.querySelector('.retry')).toBeNull()
  })
})

describe('DivergencePanel — fileUnion ordering', () => {
  it('diffRange called exactly once, WITH fileUnion filter', async () => {
    // Observable effect of the ordering invariant (fileUnion set BEFORE group):
    // the diff effect fires once with a non-undefined filter. If ordering were
    // wrong, either (a) 2 calls (first unfiltered, second filtered after
    // fileUnion lands), or (b) 1 call with undefined filter (fileUnion never
    // reached diffRange). Both would fail this assertion.
    mockDivergence.mockResolvedValue(twoColumn)
    // The panel only reads f.path — other FileChange fields are irrelevant here.
    mockFiles.mockResolvedValue([{ path: 'f.go' }])
    render(DivergencePanel, { props: { changeId: 'X', ...handlers() } })
    await settle()
    expect(mockDiffRange).toHaveBeenCalledTimes(1)
    expect(mockDiffRange.mock.calls[0][2]).toEqual(['f.go'])
  })
})

describe('DivergencePanel — confirm flow', () => {
  // Group with a non-empty descendant on the loser column. Keep should NOT
  // execute immediately — it should stash a pendingPlan and show confirm.
  const withDescendant = [
    ...twoColumn,
    e({ change_id: 'D', commit_id: 'desc', parent_commit_ids: ['x0'], parent_change_ids: ['X'], divergent: false, empty: false, description: 'user work' }),
  ]

  it('non-empty descendant → Keep opens confirm overlay, does NOT call onkeep', async () => {
    mockDivergence.mockResolvedValue(withDescendant)
    const h = handlers()
    const { container } = render(DivergencePanel, { props: { changeId: 'X', ...h } })
    await settle()
    // Click Keep on column 1 (keeper=x1, loser=x0, desc is on x0 → collateral)
    const keepBtns = container.querySelectorAll('.keep-btn')
    await fireEvent.click(keepBtns[1])
    expect(h.onkeep).not.toHaveBeenCalled()
    expect(container.querySelector('.confirm-overlay')).not.toBeNull()
    expect(container.textContent).toContain('user work')
  })

  it('empty descendant → Keep executes immediately (silent abandon, no confirm)', async () => {
    mockDivergence.mockResolvedValue([
      ...twoColumn,
      e({ change_id: 'D', commit_id: 'desc', parent_commit_ids: ['x0'], parent_change_ids: ['X'], divergent: false, empty: true }),
    ])
    const h = handlers()
    const { container } = render(DivergencePanel, { props: { changeId: 'X', ...h } })
    await settle()
    await fireEvent.click(container.querySelectorAll('.keep-btn')[1])
    expect(container.querySelector('.confirm-overlay')).toBeNull()
    expect(h.onkeep).toHaveBeenCalledOnce()
    // Descendant goes straight to abandon (it's empty = warm-merge noise)
    const plan = h.onkeep.mock.calls[0][0]
    expect(plan.abandonCommitIds).toContain('desc')
    expect(plan.nonEmptyDescendants).toEqual([])
  })

  // The megamerge workflow: an empty merge E on the dropped x0 (and B), the
  // work F on top. Abandoning E moved F off the kept copy; E is rebased
  // instead, and F follows. Nothing to ask: E holds no content.
  const emptyWithWork = [
    ...twoColumn,
    e({ change_id: 'E', commit_id: 'mega', parent_commit_ids: ['x0', 'b'], parent_change_ids: ['X', 'B'], divergent: false, empty: true }),
    e({ change_id: 'F', commit_id: 'work', parent_commit_ids: ['mega'], parent_change_ids: ['E'], divergent: false, description: 'the work' }),
  ]

  it('empty descendant with work on top → rebased onto the keeper, no confirm', async () => {
    mockDivergence.mockResolvedValue(emptyWithWork)
    const h = handlers()
    const { container } = render(DivergencePanel, { props: { changeId: 'X', ...h } })
    await settle()
    await fireEvent.click(container.querySelectorAll('.keep-btn')[1])
    expect(container.querySelector('.confirm-overlay')).toBeNull()
    expect(h.onkeep).toHaveBeenCalledOnce()
    const plan = h.onkeep.mock.calls[0][0]
    expect(plan.rebaseSources).toEqual([{ source: 'mega', dests: ['x1', 'b'] }])
    expect(plan.abandonCommitIds).toEqual(['x0'])
  })

  it('the confirm keeps it rebased, whichever way it goes', async () => {
    mockDivergence.mockResolvedValue([...emptyWithWork, withDescendant[2]])
    for (const [button, rebased] of [['.dp-btn-confirm', ['mega', 'desc']], ['.dp-btn-abandon', ['mega']]] as const) {
      const h = handlers()
      const { container, unmount } = render(DivergencePanel, { props: { changeId: 'X', ...h } })
      await settle()
      await fireEvent.click(container.querySelectorAll('.keep-btn')[1])
      expect(container.textContent).toContain('user work')
      expect(container.textContent).not.toContain('the work')
      await fireEvent.click(container.querySelector(button)!)
      const plan = h.onkeep.mock.calls[0][0]
      expect(plan.rebaseSources.map((r: { source: string }) => r.source)).toEqual(rebased)
      expect(plan.abandonCommitIds).not.toContain('mega')
      unmount()
    }
  })

  it('confirmAbandon: descendants folded into abandonCommitIds', async () => {
    mockDivergence.mockResolvedValue(withDescendant)
    const h = handlers()
    const { container } = render(DivergencePanel, { props: { changeId: 'X', ...h } })
    await settle()
    await fireEvent.click(container.querySelectorAll('.keep-btn')[1])
    await fireEvent.click(container.querySelector('.dp-btn-abandon')!)  // "Abandon anyway"
    expect(h.onkeep).toHaveBeenCalledOnce()
    const plan = h.onkeep.mock.calls[0][0]
    expect(plan.abandonCommitIds).toContain('desc')
    expect(plan.nonEmptyDescendants).toEqual([])
    expect(plan.rebaseSources).toEqual([])  // NOT in rebase — mutual exclusion
  })

  // The review of #151, finding 2: "Abandon anyway" also moved the work on
  // top of the listed commits (to trunk, here p) without the confirm saying so.
  // Each destination as the rows above it: id, then first line (the review of
  // #154, finding 4 — a side branch appears nowhere else in the panel).
  it('the confirm names what Abandon anyway moves, and where', async () => {
    mockDivergence.mockResolvedValue([
      ...withDescendant.map(en => en.change_id === 'X' ? { ...en, parent_descriptions: ['trunk tip'] } : en),
      e({ change_id: 'W', commit_id: 'onTop', parent_commit_ids: ['desc', 'z'], parent_change_ids: ['D', 'Z'], parent_descriptions: ['user work', 'side branch'], divergent: false, description: 'more work' }),
    ])
    const h = handlers()
    const { container } = render(DivergencePanel, { props: { changeId: 'X', ...h } })
    await settle()
    await fireEvent.click(container.querySelectorAll('.keep-btn')[1])
    const rows = [...container.querySelectorAll('.confirm-carried .confirm-item')].map(el => el.textContent?.replace(/\s+/g, ' ').trim())
    expect(rows).toEqual(['onTop more work', '→ p trunk tip', '→ z side branch'])
    expect(container.querySelector('.confirm-overlay')?.textContent).toContain('Abandon anyway keeps the commit on top of them, moved onto what they sat on:')
  })

  // The review of #154, finding 3: a merge with a side branch, on a stack
  // based at the root commit, goes onto the side branch alone.
  it('the confirm names no root beside another destination', async () => {
    const root = '0'.repeat(40)
    mockDivergence.mockResolvedValue([
      e({ change_id: 'X', commit_id: 'x0', parent_commit_ids: [root], parent_change_ids: ['zzzzzzzzzzzz'], parent_descriptions: [''] }),
      e({ change_id: 'X', commit_id: 'x1', parent_commit_ids: [root], parent_change_ids: ['zzzzzzzzzzzz'], parent_descriptions: [''] }),
      e({ change_id: 'D', commit_id: 'desc', parent_commit_ids: ['x0'], parent_change_ids: ['X'], divergent: false, description: 'user work' }),
      e({ change_id: 'W', commit_id: 'onTop', parent_commit_ids: ['desc', 'z'], parent_change_ids: ['D', 'Z'], parent_descriptions: ['user work', 'side branch'], divergent: false, description: 'more work' }),
    ])
    const { container } = render(DivergencePanel, { props: { changeId: 'X', ...handlers() } })
    await settle()
    await fireEvent.click(container.querySelectorAll('.keep-btn')[1])
    const rows = [...container.querySelectorAll('.confirm-carried .confirm-item')].map(el => el.textContent?.replace(/\s+/g, ' ').trim())
    expect(rows).toEqual(['onTop more work', '→ z side branch'])
  })

  it('the confirm names nothing more when nothing sits on them', async () => {
    mockDivergence.mockResolvedValue(withDescendant)
    const { container } = render(DivergencePanel, { props: { changeId: 'X', ...handlers() } })
    await settle()
    await fireEvent.click(container.querySelectorAll('.keep-btn')[1])
    expect(container.querySelector('.confirm-overlay')).not.toBeNull()
    expect(container.querySelector('.confirm-carried')).toBeNull()
    expect(container.querySelector('.confirm-overlay')?.textContent).not.toContain('on top of them')
    expect(container.querySelector('.confirm-bookmark')).toBeNull()
  })

  // bm_on_collateral on real jj: "Abandon anyway" left a bookmark on the
  // listed commit behind on trunk, unsaid. The plan moves it to the kept
  // version the commit sat on, and the confirm names it and where it goes.
  it('the confirm names a bookmark Abandon anyway moves, and where; the plan moves it', async () => {
    mockDivergence.mockResolvedValue([
      twoColumn[0], { ...twoColumn[1], description: 'x one' },
      { ...withDescendant[2], bookmarks: ['wip'] },
    ])
    const h = handlers()
    const { container } = render(DivergencePanel, { props: { changeId: 'X', ...h } })
    await settle()
    await fireEvent.click(container.querySelectorAll('.keep-btn')[1])
    const rows = [...container.querySelectorAll('.confirm-bookmark')].map(el => el.textContent?.replace(/\s+/g, ' ').trim())
    expect(rows).toEqual(['wip → x1 x one'])
    expect(container.querySelector('.confirm-overlay')?.textContent).toContain('Abandon anyway moves the bookmark on them to the kept copy of the commit they sat on')
    await fireEvent.click(container.querySelector('.dp-btn-abandon')!)  // "Abandon anyway"
    expect(h.onkeep.mock.calls[0][0].bookmarkRepoints).toEqual([{ name: 'wip', targetCommitId: 'x1', from: 'desc' }])
  })

  // The review of #149, finding 2: an empty E (on x0) that only the
  // abandoned desc sits on is abandoned with it — patched into the asked-for
  // plan, E was still rebased onto the keeper and stayed there, empty.
  it('confirmAbandon: an empty descendant only they sit on is abandoned too', async () => {
    mockDivergence.mockResolvedValue([
      ...twoColumn,
      e({ change_id: 'D', commit_id: 'desc', parent_commit_ids: ['e', 'x0'], parent_change_ids: ['E', 'X'], divergent: false, description: 'user work' }),
      e({ change_id: 'E', commit_id: 'e', parent_commit_ids: ['x0'], parent_change_ids: ['X'], divergent: false, empty: true }),
    ])
    const h = handlers()
    const { container } = render(DivergencePanel, { props: { changeId: 'X', ...h } })
    await settle()
    await fireEvent.click(container.querySelectorAll('.keep-btn')[1])
    await fireEvent.click(container.querySelector('.dp-btn-abandon')!)  // "Abandon anyway"
    const plan = h.onkeep.mock.calls[0][0]
    expect(plan.rebaseSources).toEqual([])
    expect(new Set(plan.abandonCommitIds)).toEqual(new Set(['x0', 'desc', 'e']))
  })

  it('confirmRebase: descendants moved to rebaseSources, NOT abandoned', async () => {
    mockDivergence.mockResolvedValue(withDescendant)
    const h = handlers()
    const { container } = render(DivergencePanel, { props: { changeId: 'X', ...h } })
    await settle()
    await fireEvent.click(container.querySelectorAll('.keep-btn')[1])
    await fireEvent.click(container.querySelector('.dp-btn-confirm')!)  // "Rebase onto keeper"
    expect(h.onkeep).toHaveBeenCalledOnce()
    const plan = h.onkeep.mock.calls[0][0]
    expect(plan.rebaseSources).toEqual([{ source: 'desc', dests: ['x1'] }])
    expect(plan.abandonCommitIds).not.toContain('desc')  // mutual exclusion
    expect(plan.nonEmptyDescendants).toEqual([])
  })

  it('confirm Cancel: clears pendingPlan, no onkeep call', async () => {
    mockDivergence.mockResolvedValue(withDescendant)
    const h = handlers()
    const { container } = render(DivergencePanel, { props: { changeId: 'X', ...h } })
    await settle()
    await fireEvent.click(container.querySelectorAll('.keep-btn')[1])
    await fireEvent.click(container.querySelector('.confirm-actions .btn:not([class*="dp-btn"])')!)  // "Cancel"
    expect(h.onkeep).not.toHaveBeenCalled()
    expect(container.querySelector('.confirm-overlay')).toBeNull()
  })
})

describe('DivergencePanel — Keep', () => {
  it('Keep col 0: onkeep receives plan with keeper=x0, abandon=[x1]', async () => {
    mockDivergence.mockResolvedValue(twoColumn)
    const h = handlers()
    const { container } = render(DivergencePanel, { props: { changeId: 'X', ...h } })
    await settle()
    await fireEvent.click(container.querySelectorAll('.keep-btn')[0])
    expect(h.onkeep).toHaveBeenCalledOnce()
    const plan = h.onkeep.mock.calls[0][0]
    expect(plan.keeperCommitId).toBe('x0')
    expect(plan.abandonCommitIds).toEqual(['x1'])
  })

  it('double-click Keep: second click is a no-op (keepingIdx re-entry guard)', async () => {
    mockDivergence.mockResolvedValue(twoColumn)
    const h = handlers()
    // Make onkeep hang so keepingIdx stays set during second click
    let resolve!: () => void
    h.onkeep.mockImplementation(() => new Promise<void>(r => { resolve = r }))
    const { container } = render(DivergencePanel, { props: { changeId: 'X', ...h } })
    await settle()
    const keepBtns = container.querySelectorAll('.keep-btn')
    await fireEvent.click(keepBtns[0])
    await fireEvent.click(keepBtns[1])  // second click while first is in flight
    resolve()
    await settle()
    expect(h.onkeep).toHaveBeenCalledTimes(1)  // second blocked
  })

  it('Keep disabled when !alignable (compound via column alignment failure)', async () => {
    // Arity mismatch — A has 2 copies, B has 3. alignColumns → null.
    mockDivergence.mockResolvedValue([
      e({ change_id: 'A', commit_id: 'a0', parent_commit_ids: ['t0'], parent_change_ids: ['T'] }),
      e({ change_id: 'A', commit_id: 'a1', parent_commit_ids: ['t1'], parent_change_ids: ['T'] }),
      e({ change_id: 'B', commit_id: 'b0', parent_commit_ids: ['a0'], parent_change_ids: ['A'] }),
      e({ change_id: 'B', commit_id: 'b1', parent_commit_ids: ['a1'], parent_change_ids: ['A'] }),
      e({ change_id: 'B', commit_id: 'b2', parent_commit_ids: ['a0'], parent_change_ids: ['A'] }),
    ])
    const h = handlers()
    const { container } = render(DivergencePanel, { props: { changeId: 'A', ...h } })
    await settle()
    // Keep buttons should be disabled. Click attempt → no onkeep call.
    const keepBtns = container.querySelectorAll('.keep-btn')
    for (const btn of keepBtns) {
      expect((btn as HTMLButtonElement).disabled).toBe(true)
    }
  })
})

describe('DivergencePanel — cross-column merge warning', () => {
  it('shows warning when a descendant merges both tip commits', async () => {
    mockDivergence.mockResolvedValue([
      ...twoColumn,
      e({ change_id: 'M', commit_id: 'merge123', parent_commit_ids: ['x0', 'x1'], parent_change_ids: ['X', 'X'], divergent: false, empty: false }),
    ])
    const { container } = render(DivergencePanel, { props: { changeId: 'X', ...handlers() } })
    await settle()
    expect(container.querySelector('.merge-warning')).not.toBeNull()
    expect(container.querySelector('.warn-id')?.textContent).toBe('merge123')
  })

  it('NO warning for ordinary single-parent descendant', async () => {
    mockDivergence.mockResolvedValue([
      ...twoColumn,
      e({ change_id: 'D', commit_id: 'd', parent_commit_ids: ['x0'], parent_change_ids: ['X'], divergent: false }),
    ])
    const { container } = render(DivergencePanel, { props: { changeId: 'X', ...handlers() } })
    await settle()
    expect(container.querySelector('.merge-warning')).toBeNull()
  })
})

describe('DivergencePanel — immutable-sibling actions', () => {
  const immSib = [
    e({ change_id: 'X', commit_id: 'x_mut', parent_commit_ids: ['p'], parent_change_ids: ['P'] }),
  ]

  it('Apply (split-identity) → onsplit with mutable commit_id', async () => {
    mockDivergence.mockResolvedValue(immSib)
    const h = handlers()
    const { container } = render(DivergencePanel, { props: { changeId: 'X', ...h } })
    await settle()
    await fireEvent.click(container.querySelector('.strategy-apply')!)
    expect(h.onsplit).toHaveBeenCalledWith('x_mut')
  })

  it('Abandon mutable → onabandon with mutable commit_id', async () => {
    mockDivergence.mockResolvedValue(immSib)
    const h = handlers()
    const { container } = render(DivergencePanel, { props: { changeId: 'X', ...h } })
    await settle()
    await fireEvent.click(container.querySelector('.strategy-pill')!)
    expect(h.onabandon).toHaveBeenCalledWith('x_mut')
  })

  it('strategyBusy: double-click blocked while split in flight', async () => {
    mockDivergence.mockResolvedValue(immSib)
    const h = handlers()
    let resolve!: () => void
    h.onsplit.mockImplementation(() => new Promise<void>(r => { resolve = r }))
    const { container } = render(DivergencePanel, { props: { changeId: 'X', ...h } })
    await settle()
    await fireEvent.click(container.querySelector('.strategy-apply')!)
    await fireEvent.click(container.querySelector('.strategy-apply')!)  // blocked
    resolve()
    await settle()
    expect(h.onsplit).toHaveBeenCalledTimes(1)
  })
})
