import { describe, it, expect, vi, beforeEach, type Mock } from 'vitest'

// Mock api BEFORE module import — importOriginal keeps types + pure exports.
vi.mock('./api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('./api')>()
  return {
    ...actual,
    api: {
      ...actual.api,
      rebase: vi.fn(),
      abandon: vi.fn(),
      bookmarkSet: vi.fn(),
      metaeditChangeId: vi.fn(),
      squash: vi.fn(),
    },
  }
})

import { api } from './api'
import { ApiError } from './api-error'
import { executeKeepPlan, splitIdentity, squashDivergent, abandonMutable } from './divergence-actions'
import type { KeepPlan } from './divergence'

const mockRebase = api.rebase as Mock
const mockAbandon = api.abandon as Mock
const mockBookmarkSet = api.bookmarkSet as Mock
const mockMetaedit = api.metaeditChangeId as Mock
const mockSquash = api.squash as Mock

const ok = (output = ''): { output: string; warnings?: string } => ({ output })

beforeEach(() => {
  mockRebase.mockReset().mockResolvedValue(ok())
  mockAbandon.mockReset().mockResolvedValue(ok())
  mockBookmarkSet.mockReset().mockResolvedValue(ok())
  mockMetaedit.mockReset().mockResolvedValue(ok())
  mockSquash.mockReset().mockResolvedValue(ok())
})

function plan(overrides: Partial<KeepPlan> = {}): KeepPlan {
  return {
    keeperCommitId: 'keeper00aabbccdd',
    abandonCommitIds: ['loser000aabbccdd'],
    bookmarkRepoints: [],
    nonEmptyDescendants: [],
    rebaseSources: [],
    seenCommitIds: [],
    ...overrides,
  }
}

describe('executeKeepPlan', () => {
  // The load-bearing invariant. If abandon ran first, jj would auto-rebase
  // descendants onto trunk (the loser-stack's parent), and then our explicit
  // rebase would hit a twice-rebased tree.
  it('rebase → abandon → bookmarkSet order', async () => {
    const order: string[] = []
    mockRebase.mockImplementation(async () => { order.push('rebase'); return ok() })
    mockAbandon.mockImplementation(async () => { order.push('abandon'); return ok() })
    mockBookmarkSet.mockImplementation(async () => { order.push('bookmark'); return ok() })

    await executeKeepPlan(plan({
      rebaseSources: [{ source: 'desc0000', dest: 'keeper00aabbccdd' }],
      bookmarkRepoints: [{ name: 'feat', targetCommitId: 'keeper00aabbccdd' }],
    }))

    expect(order).toEqual(['rebase', 'abandon', 'bookmark'])
  })

  it('rebase passes -s (not -r) so descendants follow', async () => {
    await executeKeepPlan(plan({
      rebaseSources: [
        { source: 'desc0000', dest: 'keeper00aabbccdd' },
        { source: 'desc1111', dest: 'keeper00aabbccdd' },
      ],
    }))
    expect(mockRebase).toHaveBeenCalledWith(['desc0000', 'desc1111'], 'keeper00aabbccdd', '-s', '-d', { expect: {} })
  })

  it('per-dest grouping: mid-stack + tip descendants get separate rebases', async () => {
    // The per-level-target fix. Two dests → two api.rebase calls.
    // Serial (for-of over Map), not parallel — concurrent jj mutations diverge.
    await executeKeepPlan(plan({
      rebaseSources: [
        { source: 'd_root', dest: 'keeper_level0' },
        { source: 'd_tip',  dest: 'keeper_level2' },
        { source: 'd_mid',  dest: 'keeper_level0' },  // same dest as d_root → batched
      ],
    }))
    expect(mockRebase).toHaveBeenCalledTimes(2)
    expect(mockRebase).toHaveBeenCalledWith(['d_root', 'd_mid'], 'keeper_level0', '-s', '-d', { expect: {} })
    expect(mockRebase).toHaveBeenCalledWith(['d_tip'], 'keeper_level2', '-s', '-d', { expect: {} })
  })

  it('skips rebase when rebaseSources is empty', async () => {
    await executeKeepPlan(plan({ rebaseSources: [] }))
    expect(mockRebase).not.toHaveBeenCalled()
    expect(mockAbandon).toHaveBeenCalledOnce()
  })

  // Multi-commit abandon is the stack-divergence path buildKeepPlan exists to
  // serve ("abandon ALL levels of losing columns"). The text assertion at the
  // bottom reads plan.abandonCommitIds.length, NOT what's passed to the api —
  // so a regression to abandon([ids[0]]) would still produce 'abandoned 3'.
  it('passes full abandonCommitIds array to api.abandon', async () => {
    await executeKeepPlan(plan({ abandonCommitIds: ['loser0', 'loser1', 'loser2'] }))
    expect(mockAbandon).toHaveBeenCalledWith(['loser0', 'loser1', 'loser2'], false, {})
  })

  it('bookmarkSet called once per repoint, serially', async () => {
    await executeKeepPlan(plan({
      bookmarkRepoints: [
        { name: 'a', targetCommitId: 'ta000000' },
        { name: 'b', targetCommitId: 'tb000000' },
      ],
    }))
    expect(mockBookmarkSet).toHaveBeenCalledTimes(2)
    expect(mockBookmarkSet).toHaveBeenNthCalledWith(1, 'ta000000', 'a', {})
    expect(mockBookmarkSet).toHaveBeenNthCalledWith(2, 'tb000000', 'b', {})
  })

  // Divergence rebase is MORE likely than average to conflict (moving commits
  // between stacks) — that warning must not get lost when abandon returns
  // clean after it.
  it('accumulates results from every step', async () => {
    mockRebase.mockResolvedValue({ output: '', warnings: 'Warning: conflict in foo.go' })
    mockAbandon.mockResolvedValue(ok('abandoned'))
    mockBookmarkSet.mockResolvedValue(ok('moved'))

    const { results } = await executeKeepPlan(plan({
      rebaseSources: [{ source: 'desc', dest: 'keeper00aabbccdd' }],
      bookmarkRepoints: [{ name: 'feat', targetCommitId: 't' }],
    }))

    expect(results).toHaveLength(3)
    expect(results[0].warnings).toBe('Warning: conflict in foo.go')
    expect(results[1].output).toBe('abandoned')
    expect(results[2].output).toBe('moved')
  })

  it('text reflects what actually ran', async () => {
    const { text: minimal } = await executeKeepPlan(plan({ abandonCommitIds: ['x'] }))
    expect(minimal).toBe('Resolved divergence — kept keeper00')

    const { text: full } = await executeKeepPlan(plan({
      rebaseSources: [{ source: 'a', dest: 'k' }, { source: 'b', dest: 'k' }],
      abandonCommitIds: ['x', 'y', 'z'],
    }))
    expect(full).toBe('Resolved divergence — kept keeper00, rebased 2, abandoned 3')
  })

  it('propagates rejection (caller keeps panel open)', async () => {
    mockAbandon.mockRejectedValue(new Error('immutable'))
    await expect(executeKeepPlan(plan())).rejects.toThrow('immutable')
  })

  // Bound to what the panel showed. The divergence endpoint gives full commit
  // ids; the server compares jj's 12-character short id, so each full id goes
  // in as the revision and its first 12 characters as the commit.
  describe('binding to the commits the panel showed', () => {
    const id = (p: string) => p.padEnd(40, '0')
    const keeper0 = id('aaaa'), keeper1 = id('aaab'), loser0 = id('bbbb'), loser1 = id('bbbc')
    const desc = id('cccc'), empty = id('dddd')
    const seen = [keeper0, loser0, keeper1, loser1, desc, empty]
    const bound = (...ids: string[]) => Object.fromEntries(ids.map(i => [i, i.slice(0, 12)]))
    const full = () => plan({
      keeperCommitId: keeper1,
      abandonCommitIds: [loser0, loser1, empty],
      rebaseSources: [{ source: desc, dest: keeper1 }],
      bookmarkRepoints: [{ name: 'feat', targetCommitId: keeper1 }],
      seenCommitIds: seen,
    })

    it('the first step checks every commit of the group, so a moved group is refused before anything runs', async () => {
      await executeKeepPlan(full())
      expect(mockRebase.mock.calls[0][4]).toEqual({ expect: bound(...seen) })
    })

    it('each later step checks what the earlier steps left standing', async () => {
      await executeKeepPlan(full())
      // The rebase rewrote desc; the abandon hid the losers and the empty descendant.
      expect(mockAbandon).toHaveBeenCalledWith([loser0, loser1, empty], false, bound(keeper0, loser0, keeper1, loser1, empty))
      expect(mockBookmarkSet).toHaveBeenCalledWith(keeper1, 'feat', bound(keeper0, keeper1))
    })

    it('with no rebase, the abandon is the first step and checks the whole group', async () => {
      await executeKeepPlan({ ...full(), rebaseSources: [] })
      expect(mockAbandon).toHaveBeenCalledWith([loser0, loser1, empty], false, bound(...seen))
    })

    it('a refused first step rejects with its code, and no other step runs', async () => {
      const refused = new ApiError('one of 6 revisions changed since you opened it', 409, 'revision_changed')
      mockRebase.mockRejectedValue(refused)
      await expect(executeKeepPlan(full())).rejects.toBe(refused)
      expect(mockAbandon).not.toHaveBeenCalled()
      expect(mockBookmarkSet).not.toHaveBeenCalled()
    })

    it('a refused later step says the earlier ones ran, without the code that reads as "nothing ran"', async () => {
      mockAbandon.mockRejectedValue(new ApiError('one of 5 revisions changed since you opened it', 409, 'revision_changed'))
      const err = await executeKeepPlan(full()).catch(e => e)
      expect(err).not.toBeInstanceOf(ApiError)
      expect(err.message).toBe('Stopped after 1 of 3 steps, the rest not run: one of 5 revisions changed since you opened it')
      expect(mockBookmarkSet).not.toHaveBeenCalled()
    })
  })
})

describe('splitIdentity', () => {
  it('calls metaeditChangeId and wraps result', async () => {
    mockMetaedit.mockResolvedValue(ok('new change_id: xyz'))
    const { text, results } = await splitIdentity('abc12345deadbeef')
    expect(mockMetaedit).toHaveBeenCalledWith('abc12345deadbeef', { abc12345deadbeef: 'abc12345dead' })
    expect(text).toBe('Split identity — abc12345 now has a new change_id')
    expect(results).toEqual([ok('new change_id: xyz')])
  })
})

describe('squashDivergent', () => {
  it('wraps from in an array and binds both sides to the commits the panel showed', async () => {
    await squashDivergent('from0000aabbccdd', 'into0000aabbccdd')
    expect(mockSquash).toHaveBeenCalledWith(['from0000aabbccdd'], 'into0000aabbccdd', {
      expect: { from0000aabbccdd: 'from0000aabb', into0000aabbccdd: 'into0000aabb' },
    })
  })

  it('text shows from → into', async () => {
    const { text } = await squashDivergent('from0000aabbccdd', 'into0000aabbccdd')
    expect(text).toBe('Squashed from0000 → into0000')
  })
})

describe('abandonMutable', () => {
  it('wraps id in an array, bound to the commit the panel showed', async () => {
    await abandonMutable('mut00000aabbccdd')
    expect(mockAbandon).toHaveBeenCalledWith(['mut00000aabbccdd'], false, { mut00000aabbccdd: 'mut00000aabb' })
  })

  it('text says accepting trunk', async () => {
    const { text } = await abandonMutable('mut00000aabbccdd')
    expect(text).toBe("Abandoned mutable mut00000 — accepting trunk's version")
  })
})
