import { describe, it, expect, vi, beforeEach } from 'vitest'
import { answerCut } from './api-error'
import { resolveConflictFile, isLocalOnlyError, emptySideTaken, type ResolveConflictDeps } from './conflict-resolve'

// Pure DI — no api.ts / network mocking needed. These tests are the spec for
// the strategy table both resolution surfaces (merge-controller save,
// DiffPanel quickResolve/saveMerge) rely on.

const localModeError = () => new Error('merge-resolve requires local mode')

const fileWrite = vi.fn()
const mergeResolve = vi.fn()
const edit = vi.fn()
const resolveSide = vi.fn()
let wcChangeId: string | undefined

function deps(over: Partial<ResolveConflictDeps> = {}): ResolveConflictDeps {
  return {
    api: { fileWrite, mergeResolve, edit, resolveSide },
    getWorkingCopyChangeId: () => wcChangeId,
    ...over,
  }
}

const target = { changeId: 'qqqqqqqq', revision: 'cafe1234' }

beforeEach(() => {
  wcChangeId = 'zzzzzzzz'
  fileWrite.mockReset().mockResolvedValue({ ok: true })
  mergeResolve.mockReset().mockResolvedValue({ output: '' })
  edit.mockReset().mockResolvedValue({ output: '' })
  resolveSide.mockReset().mockResolvedValue({ output: '', commit_id: 'c2' })
})

describe('resolveConflictFile — strategy table', () => {
  it('@ target (change_id matches working copy) → fileWrite only', async () => {
    wcChangeId = 'qqqqqqqq'
    const r = await resolveConflictFile(deps(), target, 'a.go', 'fixed')
    expect(r).toEqual({ ok: true, movedWorkingCopy: false })
    expect(fileWrite).toHaveBeenCalledWith('a.go', 'fixed', { expectChangeId: undefined })
    expect(mergeResolve).not.toHaveBeenCalled()
    expect(edit).not.toHaveBeenCalled()
  })

  it('passes expectChangeId so the server re-checks a stale @ decision', async () => {
    wcChangeId = 'qqqqqqqq'
    await resolveConflictFile(deps(), { ...target, expectChangeId: 'qqqqqqqq' }, 'a.go', 'fixed')
    expect(fileWrite).toHaveBeenCalledWith('a.go', 'fixed', { expectChangeId: 'qqqqqqqq' })
  })

  it('passes expectCommitId so the write lands on that copy of a divergent change', async () => {
    wcChangeId = 'qqqqqqqq'
    await resolveConflictFile(deps(), { ...target, expectChangeId: 'qqqqqqqq', expectCommitId: 'copy2' }, 'a.go', 'fixed')
    expect(fileWrite).toHaveBeenCalledWith('a.go', 'fixed', { expectChangeId: 'qqqqqqqq', expectCommitId: 'copy2' })
  })

  it('passes baseCommitId for the working-copy write and returns the new @ commit', async () => {
    wcChangeId = 'qqqqqqqq'
    fileWrite.mockResolvedValueOnce({ output: '', commit_id: 'newcommit' })
    const r = await resolveConflictFile(deps(), { ...target, expectChangeId: 'qqqqqqqq', baseCommitId: 'readfrom' }, 'a.go', 'fixed')
    expect(fileWrite).toHaveBeenCalledWith('a.go', 'fixed', { expectChangeId: 'qqqqqqqq', baseCommitId: 'readfrom' })
    expect(r).toEqual({ ok: true, commitId: 'newcommit', movedWorkingCopy: false })
  })

  it('passes baseCommitId to jj resolve at a non-@ target and returns its new commit', async () => {
    mergeResolve.mockResolvedValueOnce({ output: '', commit_id: 'rewritten' })
    const r = await resolveConflictFile(deps(), { ...target, baseCommitId: 'readfrom' }, 'a.go', 'fixed')
    expect(mergeResolve).toHaveBeenCalledWith('cafe1234', 'a.go', 'fixed', { baseCommitId: 'readfrom' }, undefined)
    expect(fileWrite).not.toHaveBeenCalled()
    expect(r).toEqual({ ok: true, commitId: 'rewritten', movedWorkingCopy: false })
  })

  it("a non-@ refusal (content_changed) comes back as the caller's error, nothing else tried", async () => {
    const refused = Object.assign(new Error('a.go changed since you opened it'), { code: 'content_changed' })
    mergeResolve.mockRejectedValueOnce(refused)
    const r = await resolveConflictFile(deps(), { ...target, baseCommitId: 'readfrom' }, 'a.go', 'fixed')
    expect(r).toEqual({ ok: false, reason: 'error', error: refused })
    expect(edit).not.toHaveBeenCalled()
    expect(fileWrite).not.toHaveBeenCalled()
  })

  it('@ comparison is by change_id — a stale/different commit_id does not break it', async () => {
    // The documented rule: fileWrite snapshots @ → new commit_id, so targets
    // captured pre-snapshot can never match by commit_id. Only change_id is
    // stable across snapshots.
    wcChangeId = 'qqqqqqqq'
    const r = await resolveConflictFile(
      deps(),
      { changeId: 'qqqqqqqq', revision: 'pre-snapshot-commit-id' },
      'a.go', 'x',
    )
    expect(r.ok).toBe(true)
    expect(fileWrite).toHaveBeenCalled()
    expect(mergeResolve).not.toHaveBeenCalled()
  })

  it('non-@ target, local mode → mergeResolve at the revision; @ never moves', async () => {
    const r = await resolveConflictFile(deps(), target, 'a.go', 'fixed')
    expect(r).toEqual({ ok: true, movedWorkingCopy: false })
    expect(mergeResolve).toHaveBeenCalledWith('cafe1234', 'a.go', 'fixed', { baseCommitId: undefined }, undefined)
    expect(fileWrite).not.toHaveBeenCalled()
    expect(edit).not.toHaveBeenCalled()
  })

  it('non-@ target, SSH mode (501) → explicit jj-edit fallback, movedWorkingCopy reported', async () => {
    mergeResolve.mockRejectedValueOnce(localModeError())
    const r = await resolveConflictFile(deps(), target, 'a.go', 'fixed')
    expect(r).toEqual({ ok: true, movedWorkingCopy: true })
    expect(edit).toHaveBeenCalledWith('cafe1234', false, undefined)
    expect(fileWrite).toHaveBeenCalledWith('a.go', 'fixed', { expectChangeId: undefined })
    // Order matters: edit BEFORE write (the write lands in @ = the target).
    expect(edit.mock.invocationCallOrder[0]).toBeLessThan(fileWrite.mock.invocationCallOrder[0])
  })

  it("a target's expect binds both non-@ ops: jj resolve and the SSH fallback's jj edit", async () => {
    const bound = { cafe1234: 'cafe1234' }
    await resolveConflictFile(deps(), { ...target, expect: bound }, 'a.go', 'fixed')
    expect(mergeResolve).toHaveBeenLastCalledWith('cafe1234', 'a.go', 'fixed', { baseCommitId: undefined }, bound)
    mergeResolve.mockRejectedValueOnce(localModeError())
    await resolveConflictFile(deps(), { ...target, expect: bound }, 'a.go', 'fixed')
    expect(edit).toHaveBeenCalledWith('cafe1234', false, bound)
  })

  it('the fallback edit refused (the revision changed): no write, @ not reported moved', async () => {
    mergeResolve.mockRejectedValueOnce(localModeError())
    const refused = new Error('cafe1234 changed since you opened it')
    edit.mockRejectedValueOnce(refused)
    const r = await resolveConflictFile(deps(), { ...target, expect: { cafe1234: 'cafe1234' } }, 'a.go', 'fixed')
    expect(r).toEqual({ ok: false, reason: 'error', error: refused })
    expect(fileWrite).not.toHaveBeenCalled()
  })
})

describe('resolveConflictFile — race protection (isStale hook)', () => {
  it('stale before the SSH fallback → no jj edit, no write, reason "stale"', async () => {
    // The point of no return: moving @ for a target the user navigated away
    // from is worse than not resolving at all.
    mergeResolve.mockRejectedValueOnce(localModeError())
    const r = await resolveConflictFile(deps({ isStale: () => true }), target, 'a.go', 'x')
    expect(r).toEqual({ ok: false, reason: 'stale' })
    expect(edit).not.toHaveBeenCalled()
    expect(fileWrite).not.toHaveBeenCalled()
  })

  it('isStale is NOT consulted on the happy paths (@ and local non-@)', async () => {
    // Callers check staleness before calling; the first internal await is the
    // mutation itself. Consulting isStale here would let a gen bump cancel a
    // write the user already committed to.
    const isStale = vi.fn(() => true)
    wcChangeId = 'qqqqqqqq'
    expect((await resolveConflictFile(deps({ isStale }), target, 'a.go', 'x')).ok).toBe(true)
    wcChangeId = 'zzzzzzzz'
    expect((await resolveConflictFile(deps({ isStale }), target, 'a.go', 'x')).ok).toBe(true)
    expect(isStale).not.toHaveBeenCalled()
  })

  it('stale flips true only after edit ran → write still completes (no half-state)', async () => {
    // Once @ has moved, completing the write is strictly better than aborting
    // (moved @ + still-conflicted file). The caller's own post-await guards
    // handle UI side effects; the data operation finishes.
    mergeResolve.mockRejectedValueOnce(localModeError())
    let stale = false
    edit.mockImplementationOnce(async () => { stale = true })
    const r = await resolveConflictFile(deps({ isStale: () => stale }), target, 'a.go', 'x')
    expect(r).toEqual({ ok: true, movedWorkingCopy: true })
    expect(fileWrite).toHaveBeenCalled()
  })
})

describe('resolveConflictFile — error handling (never throws)', () => {
  it('@ fileWrite failure → ok:false error outcome', async () => {
    wcChangeId = 'qqqqqqqq'
    const boom = new Error('disk full')
    fileWrite.mockRejectedValueOnce(boom)
    const r = await resolveConflictFile(deps(), target, 'a.go', 'x')
    expect(r).toEqual({ ok: false, reason: 'error', error: boom })
  })

  it('non-@ mergeResolve failure that is NOT the 501 → error outcome, no fallback', async () => {
    // e.g. jj's "no conflict at path" — falling back to jj edit here would
    // move @ for an operation that was never going to succeed.
    const boom = new Error('no conflict at a.go')
    mergeResolve.mockRejectedValueOnce(boom)
    const r = await resolveConflictFile(deps(), target, 'a.go', 'x')
    expect(r).toEqual({ ok: false, reason: 'error', error: boom })
    expect(edit).not.toHaveBeenCalled()
    expect(fileWrite).not.toHaveBeenCalled()
  })

  it('SSH fallback: edit failure → error outcome, no write', async () => {
    mergeResolve.mockRejectedValueOnce(localModeError())
    const boom = new Error('jj edit failed')
    edit.mockRejectedValueOnce(boom)
    const r = await resolveConflictFile(deps(), target, 'a.go', 'x')
    expect(r).toEqual({ ok: false, reason: 'error', error: boom })
    expect(fileWrite).not.toHaveBeenCalled()
  })

  // The write is never sent, so the file isn't saved; only the move is unknown.
  it("SSH fallback: jj edit's answer lost → not saved, @ may have moved", async () => {
    mergeResolve.mockRejectedValueOnce(localModeError())
    edit.mockRejectedValueOnce(answerCut('No answer', 0))
    expect(await resolveConflictFile(deps(), target, 'a.go', 'x')).toMatchObject({ ok: false, reason: 'error', error: {
      code: 'answer_cut',
      message: 'not saved, and the working copy may have moved to qqqqqqqq: the answer to that step was lost (check the log)',
    } })
    expect(fileWrite).not.toHaveBeenCalled()
  })

  it('SSH fallback: fileWrite failure after edit → error outcome CARRIES movedWorkingCopy (@ has moved)', async () => {
    mergeResolve.mockRejectedValueOnce(localModeError())
    const boom = new Error('write failed')
    fileWrite.mockRejectedValueOnce(boom)
    const r = await resolveConflictFile(deps(), target, 'a.go', 'x')
    // The edit already ran, so the failure outcome must report the moved
    // working copy — callers append it to their error message; without the
    // flag the user is left with a silently relocated @ + a conflicted file.
    expect(r).toEqual({ ok: false, reason: 'error', error: boom, movedWorkingCopy: true })
    expect(edit).toHaveBeenCalled()
  })
})

describe('isLocalOnlyError', () => {
  it.each([
    [new Error('merge-resolve requires local mode'), true],
    [new Error('501: merge-resolve requires local mode'), true],
    [new Error('no conflict at path'), false],
    ['local mode', false],          // not an Error instance
    [undefined, false],
  ])('%s → %s', (e, expected) => {
    expect(isLocalOnlyError(e)).toBe(expected)
  })
})

describe('an empty result that is a whole empty side (modify/delete)', () => {
  // jj materializes a side that deleted the file, and one that emptied it, as
  // no lines: the result '' is that side, and jj's own :ours/:theirs keeps it as
  // that side has it — deleted, or a zero-byte file. A plain write of '' left a
  // zero-byte file at @ and "\n" through merge-resolve where the side deleted it.
  const sides = { ours: 'x\nLEFT\n', theirs: '' }

  it.each([true, false])('goes to jj resolve :theirs, @ or not (working copy: %s)', async (atWC) => {
    wcChangeId = atWC ? target.changeId : 'zzzzzzzz'
    const out = await resolveConflictFile(deps(), { ...target, baseCommitId: 'c1', expect: { cafe1234: 'cafe1234' }, sides }, 'd.txt', '')
    expect(out).toEqual({ ok: true, commitId: 'c2', movedWorkingCopy: false })
    expect(resolveSide).toHaveBeenCalledWith('cafe1234', 'd.txt', 'theirs', { baseCommitId: 'c1' }, { cafe1234: 'cafe1234' })
    expect(fileWrite).not.toHaveBeenCalled()
    expect(mergeResolve).not.toHaveBeenCalled()
    expect(edit).not.toHaveBeenCalled()
  })

  it('a refusal comes back as an error outcome', async () => {
    const refused = new Error('d.txt changed since you opened it')
    resolveSide.mockRejectedValueOnce(refused)
    const out = await resolveConflictFile(deps(), { ...target, sides }, 'd.txt', '')
    expect(out).toEqual({ ok: false, reason: 'error', error: refused })
  })

  it('any other result is written as before', async () => {
    wcChangeId = target.changeId
    await resolveConflictFile(deps(), { ...target, sides }, 'd.txt', 'x\nLEFT\n')
    expect(fileWrite).toHaveBeenCalledWith('d.txt', 'x\nLEFT\n', { expectChangeId: undefined })
    expect(resolveSide).not.toHaveBeenCalled()
  })

  it('emptySideTaken: only an empty result, only a side that is itself empty', () => {
    expect(emptySideTaken({ ours: '', theirs: 'T' }, '')).toBe('ours')
    expect(emptySideTaken({ ours: 'O', theirs: '' }, '')).toBe('theirs')
    expect(emptySideTaken({ ours: 'O', theirs: '' }, 'O')).toBeUndefined()
    expect(emptySideTaken({ ours: 'O', theirs: 'T' }, '')).toBeUndefined() // emptied by hand: written as ''
    expect(emptySideTaken(undefined, '')).toBeUndefined()
  })
})
