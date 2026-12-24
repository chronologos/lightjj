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
import { executeKeepPlan, KeepStopped, keepStoppedText, changedOutside, splitIdentity, squashDivergent, abandonMutable } from './divergence-actions'
import { classify, buildKeepPlan, type KeepPlan } from './divergence'
import { entry as e } from './divergence.fixtures'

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
    keptCommitIds: [],
    abandonCommitIds: ['loser000aabbccdd'],
    bookmarkRepoints: [],
    nonEmptyDescendants: [],
    rebaseSources: [],
    seenCommitIds: [],
    entries: [],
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
      rebaseSources: [{ source: 'desc0000', dests: ['keeper00aabbccdd'] }],
      bookmarkRepoints: [{ name: 'feat', targetCommitId: 'keeper00aabbccdd' }],
    }))

    expect(order).toEqual(['rebase', 'abandon', 'bookmark'])
  })

  it('rebase passes -s (not -r) so descendants follow', async () => {
    await executeKeepPlan(plan({
      rebaseSources: [
        { source: 'desc0000', dests: ['keeper00aabbccdd'] },
        { source: 'desc1111', dests: ['keeper00aabbccdd'] },
      ],
    }))
    expect(mockRebase).toHaveBeenCalledWith(['desc0000', 'desc1111'], ['keeper00aabbccdd'], '-s', '-d', expect.anything())
  })

  it('per-dest grouping: mid-stack + tip descendants get separate rebases', async () => {
    // The per-level-target fix. Two dests → two api.rebase calls.
    // Serial (for-of over Map), not parallel — concurrent jj mutations diverge.
    await executeKeepPlan(plan({
      rebaseSources: [
        { source: 'd_root', dests: ['keeper_level0'] },
        { source: 'd_tip',  dests: ['keeper_level2'] },
        { source: 'd_mid',  dests: ['keeper_level0'] },  // same dest as d_root → batched
      ],
    }))
    expect(mockRebase).toHaveBeenCalledTimes(2)
    expect(mockRebase).toHaveBeenCalledWith(['d_root', 'd_mid'], ['keeper_level0'], '-s', '-d', expect.anything())
    expect(mockRebase).toHaveBeenCalledWith(['d_tip'], ['keeper_level2'], '-s', '-d', expect.anything())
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
    expect(mockAbandon).toHaveBeenCalledWith(['loser0', 'loser1', 'loser2'], false, expect.anything())
  })

  it('bookmarkSet called once per repoint, serially', async () => {
    await executeKeepPlan(plan({
      bookmarkRepoints: [
        { name: 'a', targetCommitId: 'ta000000' },
        { name: 'b', targetCommitId: 'tb000000' },
      ],
    }))
    expect(mockBookmarkSet).toHaveBeenCalledTimes(2)
    expect(mockBookmarkSet).toHaveBeenNthCalledWith(1, 'ta000000', 'a', expect.anything())
    expect(mockBookmarkSet).toHaveBeenNthCalledWith(2, 'tb000000', 'b', expect.anything())
  })

  // Divergence rebase is MORE likely than average to conflict (moving commits
  // between stacks) — that warning must not get lost when abandon returns
  // clean after it.
  it('accumulates results from every step', async () => {
    mockRebase.mockResolvedValue({ output: '', warnings: 'Warning: conflict in foo.go' })
    mockAbandon.mockResolvedValue(ok('abandoned'))
    mockBookmarkSet.mockResolvedValue(ok('moved'))

    const { results } = await executeKeepPlan(plan({
      rebaseSources: [{ source: 'desc', dests: ['keeper00aabbccdd'] }],
      bookmarkRepoints: [{ name: 'feat', targetCommitId: 't' }],
    }))

    expect(results).toHaveLength(3)
    expect(results[0]?.warnings).toBe('Warning: conflict in foo.go')
    expect(results[1]?.output).toBe('abandoned')
    expect(results[2]?.output).toBe('moved')
  })

  it('text reflects what actually ran', async () => {
    const { text: minimal } = await executeKeepPlan(plan({ abandonCommitIds: ['x'] }))
    expect(minimal).toBe('Resolved divergence — kept keeper00')

    const { text: full } = await executeKeepPlan(plan({
      rebaseSources: [{ source: 'a', dests: ['k'] }, { source: 'b', dests: ['k'] }],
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
      keptCommitIds: [keeper0, keeper1],
      abandonCommitIds: [loser0, loser1, empty],
      rebaseSources: [{ source: desc, dests: [keeper1] }],
      bookmarkRepoints: [{ name: 'feat', targetCommitId: keeper1 }],
      seenCommitIds: seen,
    })

    it('the first step checks every commit of the group, so a moved group is refused before anything runs', async () => {
      await executeKeepPlan(full())
      expect(mockRebase.mock.calls[0][4]).toEqual({ expect: bound(...seen) })
    })

    // An outside rewrite can land between the steps, too: each later step
    // checks the commits it names by id. None of them is one lightjj's own
    // earlier steps rewrote (keepSteps names those by change id).
    it('later steps check the commits they name, and the kept versions', async () => {
      await executeKeepPlan(full())
      expect(mockAbandon).toHaveBeenCalledWith([loser0, loser1, empty], false, bound(loser0, loser1, empty, keeper0, keeper1))
      expect(mockBookmarkSet).toHaveBeenCalledWith(keeper1, 'feat', bound(keeper1, keeper0))
    })

    it('a later step refused as changed stops the plan: KeepStopped says what was done and what was left', async () => {
      const refused = new ApiError('aaab0000 changed since you opened it', 409, 'revision_changed')
      mockRebase.mockResolvedValue({ output: '', warnings: 'Warning: conflict in d.txt' })
      mockBookmarkSet.mockRejectedValue(refused)
      const err = await executeKeepPlan(full()).catch(e => e)
      expect(err).toBeInstanceOf(KeepStopped)
      expect(err.done).toEqual(['rebased 1 descendant onto the kept version', 'abandoned 3 commits'])
      expect(err.left).toEqual(['move bookmark feat'])
      expect(err.failure).toBe(refused)
      expect(err.results.map((r: { warnings?: string }) => r.warnings)).toEqual(['Warning: conflict in d.txt', undefined])
      expect(err.message).toBe('Keep stopped partway: rebased 1 descendant onto the kept version, abandoned 3 commits; not done: move bookmark feat.')
    })

    // The abandon (--retain-bookmarks) already moved feat off the dropped
    // loser0, onto its parent: that's where it stays.
    it('stopped after the abandon, it says where each bookmark it didn\'t move is', async () => {
      const trunk = id('7777')
      mockBookmarkSet.mockRejectedValue(new ApiError('changed', 409, 'revision_changed'))
      const err = await executeKeepPlan({ ...full(), entries: [
        e({ change_id: 'x', commit_id: loser0, parent_commit_ids: [trunk], bookmarks: ['feat'] }),
        e({ change_id: 'x', commit_id: keeper0, parent_commit_ids: [trunk] }),
      ] }).catch(e => e)
      expect(err).toBeInstanceOf(KeepStopped)
      expect(err.abandoned).toBe(true)
      expect(err.stranded).toEqual([{ name: 'feat', at: [trunk] }])
    })

    // feat's step ran, top's was refused: only top is where the abandon left it.
    it('a bookmark whose step ran isn\'t named', async () => {
      const trunk = id('7777')
      mockBookmarkSet.mockResolvedValueOnce({ output: '' }).mockRejectedValueOnce(new ApiError('changed', 409, 'revision_changed'))
      const err = await executeKeepPlan({
        ...full(),
        bookmarkRepoints: [{ name: 'feat', targetCommitId: keeper0 }, { name: 'top', targetCommitId: keeper1 }],
        entries: [
          e({ change_id: 'x', commit_id: loser0, parent_commit_ids: [trunk], bookmarks: ['feat'] }),
          e({ change_id: 'y', commit_id: loser1, parent_commit_ids: [loser0], bookmarks: ['top'] }),
        ],
      }).catch(e => e)
      expect(err).toBeInstanceOf(KeepStopped)
      expect(err.done).toContain('moved bookmark feat')
      expect(err.stranded).toEqual([{ name: 'top', at: [trunk] }])
    })

    it('stopped before the abandon, no bookmark has moved', async () => {
      mockAbandon.mockRejectedValueOnce(new Error('jj exploded'))
      const err = await executeKeepPlan({ ...full(), entries: [e({ commit_id: loser0, parent_commit_ids: [id('7777')], bookmarks: ['feat'] })] }).catch(e => e)
      expect(err.abandoned).toBe(false)
      expect(err.stranded).toEqual([])
    })

    it('any failure after the first step is a KeepStopped; at the first, the error itself', async () => {
      mockAbandon.mockRejectedValueOnce(new Error('jj exploded'))
      const err = await executeKeepPlan(full()).catch(e => e)
      expect(err).toBeInstanceOf(KeepStopped)
      expect(err.left).toEqual(['abandon 3 commits', 'move bookmark feat'])
      expect(mockBookmarkSet).not.toHaveBeenCalled()
    })

    // It may have run: it is neither done nor "not done", and nothing more is sent.
    it.each([
      ['rebase', 0, 'rebase 1 descendant onto the kept version', ['abandon 3 commits', 'move bookmark feat'], []],
      ['abandon', 1, 'abandon 3 commits', ['move bookmark feat'], ['feat']],
      ['bookmark', 2, 'move bookmark feat', [], ['feat']],
    ] as const)('no answer to the %s: that step is unknown', async (_name, at, step, left, bookmarks) => {
      const lost = new ApiError('The connection was lost', 0, 'answer_cut')
      const mocks = [mockRebase, mockAbandon, mockBookmarkSet]
      mocks[at].mockRejectedValueOnce(lost)
      const err = await executeKeepPlan({ ...full(), entries: [
        e({ change_id: 'x', commit_id: loser0, parent_commit_ids: [id('7777')], bookmarks: ['feat'] }),
      ] }).catch(e => e)
      expect(err).toBeInstanceOf(KeepStopped)
      expect(err.unknown).toEqual({ step, bookmarks })
      expect(err.left).toEqual(left)
      expect(err.done).toHaveLength(at)
      expect(err.stranded).toEqual([]) // where it is isn't known
      expect(mocks.slice(at + 1).every(m => m.mock.calls.length === 0)).toBe(true)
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

  })
})

// The two refusals that mean the repo changed outside lightjj under a Keep:
// a bound commit id rewritten, and a change id it names (for a commit its own
// earlier step rewrote) made divergent or gone. Any other error is not.
describe('changedOutside', () => {
  it('revision_changed and not_one_revision; nothing else', () => {
    expect(changedOutside(new ApiError('x', 409, 'revision_changed'))).toBe(true)
    expect(changedOutside(new ApiError('x', 409, 'not_one_revision'))).toBe(true)
    expect(changedOutside(new ApiError('x', 409, 'content_changed'))).toBe(false)
    expect(changedOutside(new ApiError('x', 500))).toBe(false)
    expect(changedOutside(new Error('x'))).toBe(false)
  })
})

describe('keepStoppedText', () => {
  const stopped = (stranded: { name: string; at: string[] }[], abandoned: boolean) =>
    new KeepStopped(['abandoned 2 commits'], ['move bookmark feat'], [], new Error('x'), stranded, abandoned)

  it('before the abandon: the divergence is still there to open again', () => {
    expect(keepStoppedText(new KeepStopped(['rebased 1 descendant onto the kept version'], ['abandon 2 commits'], [], new Error('x')), 'Why.'))
      .toBe('Keep stopped partway: rebased 1 descendant onto the kept version; not done: abandon 2 commits. Why. Open the divergence again to see it as it is now.')
  })

  it('after it: where the bookmark is, and no divergence to open', () => {
    expect(keepStoppedText(stopped([{ name: 'feat', at: ['7777aaaabbbbcccc'] }], true), 'Why.'))
      .toBe('Keep stopped partway: abandoned 2 commits; not done: move bookmark feat. Why. Bookmark feat is on 7777aaaa, where the abandon left it, not on the kept version: set it before you push.')
  })

  it('a step without an answer: may or may not be done, and what to check', () => {
    const lost = new ApiError('x', 0, 'answer_cut')
    expect(keepStoppedText(new KeepStopped([], ['abandon 2 commits', 'move bookmark feat'], [], lost, [], false,
      { step: 'rebase 1 descendant onto the kept version', bookmarks: [] }), 'Why.'))
      .toBe('Keep stopped partway: may or may not be done: rebase 1 descendant onto the kept version; not done: abandon 2 commits, move bookmark feat. Why. '
        + 'If the divergence is still there, open it again to see it as it is now.')
    expect(keepStoppedText(new KeepStopped(['abandoned 2 commits'], [], [], lost, [], true,
      { step: 'move bookmark feat', bookmarks: ['feat'] }), 'Why.'))
      .toBe('Keep stopped partway: abandoned 2 commits; may or may not be done: move bookmark feat. Why. Check where bookmark feat is before you push.')
  })

  it('a bookmark left on two commits is conflicted', () => {
    expect(keepStoppedText(stopped([{ name: 'feat', at: ['7777aaaabbbb', '8888aaaabbbb'] }], true), 'Why.'))
      .toContain('Bookmark feat is conflicted, on 7777aaaa and 8888aaaa, where the abandon left it: set it before you push.')
  })
})

// The shape the review of #143 reproduced on jj 0.40 and 0.48: x and y are a
// divergent stack (x1→y1 kept, x2→y2 dropped); on the dropped side sit D, a
// merge M of D and y2, and S, which shares D's destination and is listed
// first. The rebase that moves S and D also moves M; sending M's old commit id
// to the next rebase brought the hidden M back (two copies of M), and that
// rebase, setting M's parents to y1 alone, dropped D from M's tree.
describe('executeKeepPlan — a collateral merge', () => {
  const id = (p: string) => p.padEnd(40, '0')
  const [x1, x2, y1, y2, d, m, sib] = ['aaa1', 'aaa2', 'bbb1', 'bbb2', 'ddd0', 'eee0', 'fff0'].map(id)
  const changeOf: Record<string, string> = { [x1]: 'xchange', [x2]: 'xchange', [y1]: 'ychange', [y2]: 'ychange', [d]: 'dchange', [id('0')]: 'zzzzroot' }
  const node = (change: string, commit: string, parents: string[], divergent: boolean) =>
    e({ change_id: change, commit_id: commit, parent_commit_ids: parents, parent_change_ids: parents.map(p => changeOf[p]), divergent })
  const entries = [ // jj's emission order
    node('schange', sib, [x2], false),
    node('mchange', m, [d, y2], false),
    node('dchange', d, [x2], false),
    node('ychange', y1, [x1], true), node('ychange', y2, [x2], true),
    node('xchange', x1, [id('0')], true), node('xchange', x2, [id('0')], true),
  ]
  const keepFirstColumn = () => {
    const groups = classify(entries)
    expect(groups.map(g => g.changeIds)).toEqual([['xchange', 'ychange']])
    const [group] = groups
    // The panel's "Rebase onto keeper" (confirmRebaseDescendants).
    return buildKeepPlan(group, 0, 'rebase')
  }

  it('M keeps D as a parent, and is named by change id once the first rebase has moved it', async () => {
    await executeKeepPlan(keepFirstColumn())
    expect(mockRebase.mock.calls.map(c => [c[0], c[1]])).toEqual([
      [[sib, d], [x1]],
      [['mchange'], ['dchange', y1]],
    ])
    // The second rebase binds the kept x1 and y1 only: M and D are lightjj's own rewrites by then.
    expect(mockRebase.mock.calls[1][4]).toEqual({ expect: { [y1]: y1.slice(0, 12), [x1]: x1.slice(0, 12) } })
    expect(mockAbandon).toHaveBeenCalledWith([x2, y2], false, { [x2]: x2.slice(0, 12), [y2]: y2.slice(0, 12), [x1]: x1.slice(0, 12), [y1]: y1.slice(0, 12) })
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
