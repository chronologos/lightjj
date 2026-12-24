import { describe, it, expect, vi, beforeEach } from 'vitest'
import { createMergeController, type MergeControllerDeps, type MergeQueueItem } from './merge-controller.svelte'
import { api, type MutationResult } from './api'
import { ApiError } from './api-error'

vi.mock('./api', async (orig) => {
  const actual = await orig<typeof import('./api')>()
  return { ...actual, api: { ...actual.api, conflicts: vi.fn(), fileShow: vi.fn(), fileWrite: vi.fn(), mergeResolve: vi.fn(), resolveSide: vi.fn(), edit: vi.fn() } }
})
vi.mock('./conflict-extract', () => ({
  reconstructSides: vi.fn((c: string) => c.startsWith('UNSUPPORTED') ? null
    : c === 'THEIRS_DELETED' ? { base: 'b', ours: 'o', theirs: '', oursRef: null, theirsRef: null }
    : { base: 'b', ours: 'o', theirs: 't', oursRef: null, theirsRef: null }),
}))

const mockApi = vi.mocked(api)

// Manual resolver capture — the revision-navigator test pattern for
// deterministic race reproduction.
function deferred<T>() {
  let resolve!: (v: T) => void
  let reject!: (e: unknown) => void
  const p = new Promise<T>((res, rej) => { resolve = res; reject = rej })
  return { p, resolve, reject }
}

const flush = () => new Promise(r => setTimeout(r, 0))

const item = (path: string, changeId = 'zzz'): MergeQueueItem =>
  ({ commitId: `c_${path}`, changeId, path, sides: 2 })

const onError = vi.fn()
const onWarning = vi.fn()
const withMutation = vi.fn((fn: () => Promise<unknown>) => fn()) as MergeControllerDeps['withMutation'] & ReturnType<typeof vi.fn>
const reload = vi.fn().mockResolvedValue(undefined)
let wcChangeId: string | undefined
let wcCommitId: string | undefined
const deps: MergeControllerDeps = {
  onError, onWarning, withMutation, reload,
  getWorkingCopyChangeId: () => wcChangeId,
  getWorkingCopyCommitId: () => wcCommitId,
}

beforeEach(() => {
  wcChangeId = 'zzz'
  wcCommitId = undefined
  onError.mockClear()
  onWarning.mockClear()
  withMutation.mockClear()
  reload.mockClear()
  mockApi.conflicts.mockReset().mockResolvedValue([])
  mockApi.fileShow.mockReset().mockResolvedValue({ content: 'ok' })
  mockApi.fileWrite.mockReset().mockResolvedValue({ output: '' })
  mockApi.mergeResolve.mockReset().mockResolvedValue({ output: '', warnings: '' })
  mockApi.resolveSide.mockReset().mockResolvedValue({ output: '', warnings: '' })
  mockApi.edit.mockReset().mockResolvedValue({ output: '', warnings: '' })
})

describe('enter()', () => {
  it('bug_039: resets current/sides but preserves resolved', async () => {
    const mc = createMergeController(deps)
    mc.selectFile(item('a.go'))
    await flush()
    expect(mc.current).not.toBeNull()
    expect(mc.sides).not.toBeNull()
    await mc.save('fixed')
    expect(mc.resolved.has('c_a.go:a.go')).toBe(true)

    await mc.enter()
    expect(mc.current).toBeNull()
    expect(mc.sides).toBeNull()
    expect(mc.resolved.has('c_a.go:a.go')).toBe(true)  // survives
  })

  it('bug_009: double enter() — first resolve does not clear second loading', async () => {
    const mc = createMergeController(deps)
    const d1 = deferred<[]>()
    const d2 = deferred<[]>()
    mockApi.conflicts.mockImplementationOnce(() => d1.p).mockImplementationOnce(() => d2.p)

    mc.enter()
    mc.enter()
    expect(mc.queueLoading).toBe(true)

    d1.resolve([])
    await flush()
    expect(mc.queueLoading).toBe(true)  // still loading — second in flight

    d2.resolve([])
    await flush()
    expect(mc.queueLoading).toBe(false)
  })

  it('bug_013: enter() rejects → returns false (caller decides activeView)', async () => {
    const mc = createMergeController(deps)
    mockApi.conflicts.mockRejectedValueOnce(new Error('boom'))
    const ok = await mc.enter()
    expect(ok).toBe(false)
    expect(onError).toHaveBeenCalled()
  })

  it('bug_013: superseded reject returns true (not an error — stale)', async () => {
    const mc = createMergeController(deps)
    const d = deferred<never>()
    mockApi.conflicts.mockImplementationOnce(() => d.p).mockResolvedValueOnce([])

    const p1 = mc.enter()
    mc.enter()  // supersedes
    d.reject(new Error('stale'))
    expect(await p1).toBe(true)
    expect(onError).not.toHaveBeenCalled()
  })
})

describe('selectFile()', () => {
  it('bug_047: clears sides synchronously before await', async () => {
    const mc = createMergeController(deps)
    mc.selectFile(item('a.go'))
    await flush()
    expect(mc.sides).not.toBeNull()

    const d = deferred<{ content: string }>()
    mockApi.fileShow.mockImplementationOnce(() => d.p)
    mc.selectFile(item('b.go'))
    expect(mc.sides).toBeNull()  // cleared BEFORE resolve
    expect(mc.busy).toBe(true)

    d.resolve({ content: 'ok' })
    await flush()
    expect(mc.sides).not.toBeNull()
  })

  it('rapid j/k: out-of-order resolve — A then B started, A resolves late → B wins', async () => {
    const mc = createMergeController(deps)
    const dA = deferred<{ content: string }>()
    mockApi.fileShow
      .mockImplementationOnce(() => dA.p)
      .mockResolvedValueOnce({ content: 'B-content' })

    mc.selectFile(item('a.go'))
    mc.selectFile(item('b.go'))
    await flush()
    expect(mc.current?.path).toBe('b.go')
    expect(mc.busy).toBe(false)  // B's finally cleared it

    dA.resolve({ content: 'A-content' })
    await flush()
    expect(mc.current?.path).toBe('b.go')  // A bounced, didn't clobber
    expect(mc.busy).toBe(false)
  })

  it('unsupported format → onWarning, sides stays null', async () => {
    const mc = createMergeController(deps)
    mockApi.fileShow.mockResolvedValueOnce({ content: 'UNSUPPORTED' })
    mc.selectFile(item('a.go'))
    await flush()
    expect(mc.sides).toBeNull()
    expect(onWarning).toHaveBeenCalledWith(expect.stringContaining('unsupported'))
  })
})

describe('save()', () => {
  it('an empty result taking the side that deleted the file: jj resolve :theirs, not a zero-byte write', async () => {
    // The panel can't tell deleted from emptied (jj materializes both as no
    // lines); jj's :theirs keeps the file as that side has it.
    mockApi.fileShow.mockResolvedValueOnce({ content: 'THEIRS_DELETED' })
    mockApi.resolveSide.mockResolvedValueOnce({ output: '', commit_id: 'c2' })
    const mc = createMergeController(deps)
    mc.selectFile(item('a.go'))  // @ (wcChangeId 'zzz')
    await flush()
    expect(await mc.save('')).toBe(true)
    expect(mockApi.resolveSide).toHaveBeenCalledWith('zzz', 'a.go', 'theirs', { baseCommitId: 'c_a.go' }, undefined)
    expect(mockApi.fileWrite).not.toHaveBeenCalled()
    expect(mc.resolved.has('c_a.go:a.go')).toBe(true)
    // The next Save is based on the commit the resolve produced.
    await mc.save('o')
    expect(mockApi.fileWrite).toHaveBeenCalledWith('a.go', 'o', { expectChangeId: 'zzz', baseCommitId: 'c2' })
  })

  it('an empty result where neither side is empty is written as typed', async () => {
    const mc = createMergeController(deps)
    mc.selectFile(item('a.go'))
    await flush()
    await mc.save('')
    expect(mockApi.fileWrite).toHaveBeenCalledWith('a.go', '', { expectChangeId: 'zzz', baseCommitId: 'c_a.go' })
    expect(mockApi.resolveSide).not.toHaveBeenCalled()
  })

  it('@ branch (change_id matches wc) → fileWrite', async () => {
    // bug_040: gates on change_id, not commit_id (fileWrite snapshots @).
    const mc = createMergeController(deps)
    mc.selectFile(item('a.go', 'zzz'))  // changeId matches wc
    await flush()
    const ok = await mc.save('fixed')
    expect(ok).toBe(true)
    expect(mockApi.fileWrite).toHaveBeenCalledWith('a.go', 'fixed', { expectChangeId: 'zzz', baseCommitId: 'c_a.go' })
    expect(mockApi.mergeResolve).not.toHaveBeenCalled()
  })

  it('a file changed outside since it was read is not overwritten; Save again overwrites', async () => {
    // Resolved by hand in an editor (or `jj resolve` in a terminal) while the
    // panel was open: its result was built from the old conflict.
    mockApi.fileWrite.mockRejectedValueOnce(new ApiError('a.go changed since you opened it', 409, 'content_changed'))
    const mc = createMergeController(deps)
    mc.selectFile(item('a.go'))
    await flush()
    expect(await mc.save('fixed')).toBe(false)
    expect(mockApi.fileWrite).toHaveBeenLastCalledWith('a.go', 'fixed', { expectChangeId: 'zzz', baseCommitId: 'c_a.go' })
    expect(onError).toHaveBeenCalledWith(expect.objectContaining({ message: expect.stringContaining('Save again to overwrite') }))
    expect(mc.resolved.has('c_a.go:a.go')).toBe(false)
    expect(await mc.save('fixed')).toBe(true)
    expect(mockApi.fileWrite).toHaveBeenLastCalledWith('a.go', 'fixed', { expectChangeId: 'zzz' })
  })

  it.each(['content_changed', 'revision_changed', 'wc_moved'])('refused (%s) once the panel is gone: no second save is offered', async (code) => {
    mockApi.fileWrite.mockRejectedValueOnce(new ApiError('a.go changed since you opened it', 409, code))
    const mc = createMergeController({ ...deps, panelGone: () => true })
    mc.selectFile(item('a.go'))
    await flush()
    expect(await mc.save('fixed')).toBe(false)
    expect(onError).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({
      message: 'Not saved — a.go changed since you opened it. If it still has a conflict, open it again in the merge view.',
    }))
    expect(reload).toHaveBeenCalledTimes(code === 'wc_moved' ? 1 : 0) // the list was behind
  })

  it('non-@: a conflict changed outside since it was read is not replaced; Save again overwrites', async () => {
    // `jj resolve -r` at a revision other than @: a parent rewritten outside
    // (the conflict now holds other sides), or the file resolved there by hand.
    mockApi.mergeResolve.mockRejectedValueOnce(new ApiError('a.go changed since you opened it', 409, 'content_changed'))
    const mc = createMergeController(deps)
    mc.selectFile(item('a.go', 'aaa'))
    await flush()
    expect(await mc.save('fixed')).toBe(false)
    expect(mockApi.mergeResolve).toHaveBeenLastCalledWith('aaa', 'a.go', 'fixed', { baseCommitId: 'c_a.go' }, undefined)
    expect(onError).toHaveBeenCalledWith(expect.objectContaining({
      message: 'Not saved — a.go changed since you opened it. Save again to overwrite it (the other version stays in jj evolog).',
    }))
    expect(mc.resolved.has('c_a.go:a.go')).toBe(false)
    expect(mockApi.fileWrite).not.toHaveBeenCalled()
    expect(await mc.save('fixed')).toBe(true)
    expect(mockApi.mergeResolve).toHaveBeenLastCalledWith('aaa', 'a.go', 'fixed', { baseCommitId: undefined }, undefined)
  })

  it('re-selecting an item reads it afresh and guards its Save again', async () => {
    // A refusal lets the NEXT Save of that panel overwrite; a panel opened later
    // on the same item must not inherit that.
    mockApi.fileWrite.mockRejectedValueOnce(new ApiError('a.go changed since you opened it', 409, 'content_changed'))
    const mc = createMergeController(deps)
    mc.selectFile(item('a.go'))
    await flush()
    expect(await mc.save('fixed')).toBe(false)
    mc.selectFile(item('b.go'))
    await flush()
    mc.selectFile(item('a.go'))
    await flush()
    await mc.save('fixed')
    expect(mockApi.fileWrite).toHaveBeenLastCalledWith('a.go', 'fixed', { expectChangeId: 'zzz', baseCommitId: 'c_a.go' })
  })

  it('a second Save from the same panel is based on the first', async () => {
    mockApi.fileWrite.mockResolvedValueOnce({ output: '', commit_id: 'c_saved' } as MutationResult)
    const mc = createMergeController(deps)
    mc.selectFile(item('a.go'))
    await flush()
    expect(await mc.save('one')).toBe(true)
    expect(await mc.save('two')).toBe(true)
    expect(mockApi.fileWrite).toHaveBeenLastCalledWith('a.go', 'two', { expectChangeId: 'zzz', baseCommitId: 'c_saved' })
  })

  it('non-@ branch (change_id mismatch) → mergeResolve by change_id', async () => {
    // Replaces the old "warning, no write" — non-@ now resolves via
    // jj resolve --tool cp. change_id follows rewrites: the panel's own commit_id
    // goes hidden on its first save.
    const mc = createMergeController(deps)
    mc.selectFile(item('a.go', 'aaa'))  // NOT wc's change_id
    await flush()
    const ok = await mc.save('fixed')
    expect(ok).toBe(true)
    expect(mockApi.fileWrite).not.toHaveBeenCalled()
    expect(mockApi.mergeResolve).toHaveBeenCalledWith('aaa', 'a.go', 'fixed', { baseCommitId: 'c_a.go' }, undefined)
  })

  it('non-@ SSH 501 → explicit jj-edit fallback: resolves, warns "working copy moved"', async () => {
    // Strategy unification (conflict-resolve.ts): instead of bouncing with a
    // "run jj edit yourself" hint, the SSH fallback runs jj edit + fileWrite
    // and REPORTS the moved working copy — same semantics as DiffPanel's
    // resolution path, never silent.
    mockApi.mergeResolve.mockRejectedValueOnce(
      new Error('501: merge-resolve requires local mode'),
    )
    const mc = createMergeController(deps)
    mc.selectFile(item('a.go', 'aaa'))
    await flush()
    const ok = await mc.save('fixed')
    expect(ok).toBe(true)
    expect(mockApi.edit).toHaveBeenCalledWith('aaa', false, undefined)
    expect(mockApi.fileWrite).toHaveBeenCalledWith('a.go', 'fixed', { expectChangeId: 'aaa', baseCommitId: 'c_a.go' })
    expect(onError).not.toHaveBeenCalled()
    expect(onWarning).toHaveBeenCalledWith(expect.stringContaining('working copy moved'))
    expect(mc.resolved.has('c_a.go:a.go')).toBe(true)
    expect(reload).toHaveBeenCalled()
  })

  // The panel marks its text clean on `written`; the reload that follows must
  // not find it unsaved (it held the diff on the @ that `jj edit` abandoned and
  // replaced the moved-@ warning with "your unsaved edits are kept").
  it('reports the landed write before the post-save reload', async () => {
    mockApi.mergeResolve.mockRejectedValueOnce(
      new Error('501: merge-resolve requires local mode'),
    )
    const order: string[] = []
    reload.mockImplementationOnce(async () => { order.push('reload') })
    const mc = createMergeController(deps)
    mc.selectFile(item('a.go', 'aaa'))
    await flush()
    expect(await mc.save('fixed', () => order.push('written'))).toBe(true)
    expect(order).toEqual(['written', 'reload'])
  })

  it('a failed write is never reported as written', async () => {
    mockApi.fileWrite.mockRejectedValueOnce(new Error('boom'))
    const written = vi.fn()
    const mc = createMergeController(deps)
    mc.selectFile(item('a.go', 'zzz'))
    await flush()
    expect(await mc.save('fixed', written)).toBe(false)
    expect(written).not.toHaveBeenCalled()
  })

  it('non-@ SSH 501 + superseding selectFile during save → fallback does NOT move @ (stale)', async () => {
    // The isStale hook (shared gen) gates the fallback's jj edit — the point
    // of no return. A nav during the failed mergeResolve await must not let
    // the fallback move @ for a target the user already left.
    const dResolve = deferred<never>()
    mockApi.mergeResolve.mockImplementationOnce(() => dResolve.p)
    const mc = createMergeController(deps)
    mc.selectFile(item('a.go', 'aaa'))
    await flush()

    const savePromise = mc.save('fixed')
    await flush()
    mc.selectFile(item('b.go', 'bbb'))  // bumps shared gen mid-save
    await flush()

    dResolve.reject(new Error('501: merge-resolve requires local mode'))
    expect(await savePromise).toBe(false)
    expect(mockApi.edit).not.toHaveBeenCalled()
    expect(mc.resolved.has('c_a.go:a.go')).toBe(false)
    expect(onError).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({
      message: 'a.go was not saved — you moved on before it could be. If it still has a conflict, open it again in the merge view.' }))
  })

  it('non-@ SSH 501 + supersede AFTER the fallback edit ran → moved @ is still reported', async () => {
    // Once the fallback's `jj edit` has run, the working copy HAS moved on
    // the remote — a gen bump (user navigated to the next conflict) cannot
    // undo that. The supersede early-return must not swallow the
    // movedWorkingCopy warning: it goes to App's MessageBar, which is
    // app-level, not selection-level.
    mockApi.mergeResolve.mockRejectedValueOnce(
      new Error('501: merge-resolve requires local mode'),
    )
    const dWrite = deferred<MutationResult>()
    mockApi.fileWrite.mockImplementationOnce(() => dWrite.p)

    const mc = createMergeController(deps)
    mc.selectFile(item('a.go', 'aaa'))
    await flush()

    const savePromise = mc.save('fixed')
    await flush()  // mergeResolve 501s → isStale passes → edit runs → fileWrite pending
    expect(mockApi.edit).toHaveBeenCalledWith('aaa', false, undefined)  // @ has already moved

    mc.selectFile(item('b.go', 'bbb'))  // supersede AFTER the point of no return
    await flush()

    dWrite.resolve({ output: '' })
    expect(await savePromise).toBe(false)  // superseded — no resolved-add, no reload for it
    // ...but the relocated working copy is reported, never silent:
    expect(onWarning).toHaveBeenCalledWith(expect.stringContaining('working copy moved'))
    expect(mc.resolved.has('c_a.go:a.go')).toBe(false)
  })

  it('bug_051: save goes through withMutation', async () => {
    const mc = createMergeController(deps)
    mc.selectFile(item('a.go'))
    await flush()
    await mc.save('x')
    expect(withMutation).toHaveBeenCalledOnce()
  })

  it('bug_048: selectFile during save → stale save bounces (no resolved-add, no stuck busy)', async () => {
    const mc = createMergeController(deps)
    mc.selectFile(item('a.go'))
    await flush()

    const dWrite = deferred<MutationResult>()
    mockApi.fileWrite.mockImplementationOnce(() => dWrite.p)
    const savePromise = mc.save('fixed')
    await flush()  // withMutation entered, busy=true
    expect(mc.busy).toBe(true)

    mc.selectFile(item('b.go'))  // bumps shared gen
    await flush()

    dWrite.resolve({ output: '' })
    await savePromise
    expect(mc.resolved.has('c_a.go:a.go')).toBe(false)  // stale bounced
    expect(mc.busy).toBe(false)  // selectFile's finally cleared; save's didn't stick
  })

  it('save marks resolved and triggers reload', async () => {
    const mc = createMergeController(deps)
    mc.selectFile(item('a.go'))
    await flush()
    await mc.save('fixed')
    expect(mc.resolved.has('c_a.go:a.go')).toBe(true)
    expect(reload).toHaveBeenCalledOnce()
  })

  it('issue #24: save refetches queue so next file targets the rewritten commit_id', async () => {
    // Non-@ commit with two conflicted files. First save rewrites C0 → C1.
    // Without the post-save refresh, queue still holds C0; the second
    // selectFile+save would `jj resolve -r C0` → divergent rewrite.
    const mc = createMergeController(deps)
    mockApi.conflicts.mockResolvedValueOnce([
      { commit_id: 'C0', change_id: 'aaa', description: 'feat', files: [
        { path: 'a.go', sides: 2 }, { path: 'b.go', sides: 2 },
      ] },
    ])
    await mc.enter()
    expect(mc.queue[0].commit_id).toBe('C0')

    mc.selectFile({ commitId: 'C0', changeId: 'aaa', path: 'a.go', sides: 2 })
    await flush()
    // Post-save refetch: a.go resolved → gone; commit rewritten C0→C1.
    mockApi.conflicts.mockResolvedValueOnce([
      { commit_id: 'C1', change_id: 'aaa', description: 'feat', files: [
        { path: 'b.go', sides: 2 },
      ] },
    ])
    mockApi.mergeResolve.mockResolvedValueOnce({ output: '', commit_id: 'C1' })
    expect(await mc.save('fixed-a')).toBe(true)
    expect(mockApi.mergeResolve).toHaveBeenCalledWith('aaa', 'a.go', 'fixed-a', { baseCommitId: 'C0' }, undefined)
    // Queue refreshed → b.go now carries C1. ConflictQueue derives flat from
    // this; the next click hands selectFile a C1 item, not stale C0.
    expect(mc.queue).toHaveLength(1)
    expect(mc.queue[0].commit_id).toBe('C1')
    expect(mc.queue[0].files).toEqual([{ path: 'b.go', sides: 2 }])
    // current is NOT remapped — panel keeps showing the just-saved result;
    // remapping would re-key MergePanel against sides still loaded from C0.
    expect(mc.current?.commitId).toBe('C0')
    // …so re-saving the same item must not operate on C0, now hidden.
    expect(await mc.save('fixed-a again')).toBe(true)
    // …and is guarded by the commit the first save produced, not refused against C0.
    expect(mockApi.mergeResolve).toHaveBeenLastCalledWith('aaa', 'a.go', 'fixed-a again', { baseCommitId: 'C1' }, undefined)
  })

  it('a divergent change_id in the queue resolves by commit_id', async () => {
    const mc = createMergeController(deps)
    const files = [{ path: 'a.go', sides: 2 }]
    mockApi.conflicts.mockResolvedValueOnce([
      { commit_id: 'D1', change_id: 'ddd', description: '', files },
      { commit_id: 'D2', change_id: 'ddd', description: '', files },
    ])
    await mc.enter()
    mc.selectFile({ commitId: 'D2', changeId: 'ddd', path: 'a.go', sides: 2 })
    await flush()
    await mc.save('x')
    expect(mockApi.mergeResolve).toHaveBeenCalledWith('D2', 'a.go', 'x', { baseCommitId: 'D2' }, { D2: 'D2' })
  })

  it('a divergent copy is bound to its commit_id: the SSH fallback edit too, and a refusal reloads the list', async () => {
    // The commit_id names its commit even once a rewrite outside has hidden it;
    // `jj resolve -r` or `jj edit` on it would bring it back as a third copy.
    const mc = createMergeController(deps)
    const files = [{ path: 'a.go', sides: 2 }]
    mockApi.conflicts.mockResolvedValue([
      { commit_id: 'D1', change_id: 'ddd', description: '', files },
      { commit_id: 'D2', change_id: 'ddd', description: '', files },
    ])
    await mc.enter()
    mc.selectFile({ commitId: 'D2', changeId: 'ddd', path: 'a.go', sides: 2 })
    await flush()
    mockApi.mergeResolve.mockRejectedValueOnce(new Error('501: merge-resolve requires local mode'))
    await mc.save('x')
    expect(mockApi.edit).toHaveBeenCalledWith('D2', false, { D2: 'D2' })

    mockApi.conflicts.mockClear()
    mockApi.mergeResolve.mockRejectedValueOnce(new ApiError('D2 changed since you opened it', 409, 'revision_changed'))
    expect(await mc.save('x')).toBe(false)
    expect(onError).toHaveBeenLastCalledWith(expect.objectContaining({
      message: 'Not saved — D2 changed since you opened it. The list now shows its conflicts as they are; saving this panel again would be refused.',
    }))
    expect(mockApi.conflicts).toHaveBeenCalledOnce()  // the list as it is now
    expect(mc.current?.commitId).toBe('D2')            // the panel and its buffer stay
  })

  // Whether an item goes by commit id is decided when its panel opens, from
  // the list the user picked it in. Decided at Save from a list reloaded by a
  // refusal, a copy abandoned outside left one copy in it: Save again went by
  // change id and resolved the other copy, against the message's "saving
  // this panel again would be refused".
  it('a divergent item stays bound to its copy after a refusal reloads the list with one copy', async () => {
    const mc = createMergeController(deps)
    const files = [{ path: 'a.go', sides: 2 }]
    mockApi.conflicts.mockResolvedValueOnce([
      { commit_id: 'D1', change_id: 'ddd', description: '', files },
      { commit_id: 'D2', change_id: 'ddd', description: '', files },
    ])
    await mc.enter()
    mc.selectFile({ commitId: 'D2', changeId: 'ddd', path: 'a.go', sides: 2 })
    await flush()
    mockApi.mergeResolve.mockRejectedValue(new ApiError('D2 changed since you opened it', 409, 'revision_changed'))
    mockApi.conflicts.mockResolvedValueOnce([{ commit_id: 'D1', change_id: 'ddd', description: '', files }])
    expect(await mc.save('x')).toBe(false)
    expect(mc.queue).toHaveLength(1)
    expect(await mc.save('x')).toBe(false)
    expect(mockApi.mergeResolve).toHaveBeenLastCalledWith('D2', 'a.go', 'x', { baseCommitId: 'D2' }, { D2: 'D2' })
  })

  // `@` is one copy of a divergent change and the conflict is in the other:
  // their change ids match, but the resolution belongs to the copy it was
  // read from, not to `@`.
  it('a divergent item is `@` only if it is the working copy\'s own commit', async () => {
    const mc = createMergeController(deps)
    const files = [{ path: 'a.go', sides: 2 }]
    mockApi.conflicts.mockResolvedValue([
      { commit_id: 'D1', change_id: 'ddd', description: '', files },
      { commit_id: 'D2', change_id: 'ddd', description: '', files },
    ])
    wcChangeId = 'ddd'
    wcCommitId = 'D1'
    await mc.enter()
    mc.selectFile({ commitId: 'D2', changeId: 'ddd', path: 'a.go', sides: 2 })
    await flush()
    await mc.save('x')
    expect(mockApi.fileWrite).not.toHaveBeenCalled()
    expect(mockApi.mergeResolve).toHaveBeenCalledWith('D2', 'a.go', 'x', { baseCommitId: 'D2' }, { D2: 'D2' })

    mc.selectFile({ commitId: 'D1', changeId: 'ddd', path: 'a.go', sides: 2 })
    await flush()
    await mc.save('y')
    expect(mockApi.fileWrite).toHaveBeenCalledWith('a.go', 'y', { expectChangeId: 'ddd', expectCommitId: 'D1', baseCommitId: 'D1' })
  })

  // The log still shows `@` = D2 when something outside moves it onto D1: the
  // change id and the conflict's bytes match there too, so only the commit
  // keeps the write off D1. Refused, the log is reloaded, and Save again
  // resolves D2 in place.
  it('a divergent `@` item whose `@` moved outside onto the other copy is refused, not written there', async () => {
    const mc = createMergeController(deps)
    const files = [{ path: 'a.go', sides: 2 }]
    mockApi.conflicts.mockResolvedValue([
      { commit_id: 'D1', change_id: 'ddd', description: '', files },
      { commit_id: 'D2', change_id: 'ddd', description: '', files },
    ])
    wcChangeId = 'ddd'
    wcCommitId = 'D2'
    await mc.enter()
    mc.selectFile({ commitId: 'D2', changeId: 'ddd', path: 'a.go', sides: 2 })
    await flush()
    mockApi.fileWrite.mockRejectedValueOnce(new ApiError('the working copy is no longer at D2', 409, 'wc_moved'))
    reload.mockImplementationOnce(async () => { wcCommitId = 'D1' })
    expect(await mc.save('x')).toBe(false)
    expect(mockApi.fileWrite).toHaveBeenCalledWith('a.go', 'x', { expectChangeId: 'ddd', expectCommitId: 'D2', baseCommitId: 'D2' })
    expect(onError).toHaveBeenLastCalledWith(expect.objectContaining({
      message: 'Not saved — the working copy is no longer at D2. Save again to resolve it in its own revision.',
    }))
    expect(reload).toHaveBeenCalledOnce()
    expect(mc.resolved.has('D2:a.go')).toBe(false)

    expect(await mc.save('x')).toBe(true)
    expect(mockApi.mergeResolve).toHaveBeenLastCalledWith('D2', 'a.go', 'x', { baseCommitId: 'D2' }, { D2: 'D2' })
  })

  // A Save to `@` gives the copy a new commit and hides the one the panel
  // opened: the next Save goes to the new one, at `@`, not to the hidden one
  // (refused as rewritten).
  it('a second Save of a divergent `@` item goes to the commit the first produced', async () => {
    const mc = createMergeController(deps)
    const files = [{ path: 'a.go', sides: 2 }]
    mockApi.conflicts.mockResolvedValue([
      { commit_id: 'D1', change_id: 'ddd', description: '', files },
      { commit_id: 'D2', change_id: 'ddd', description: '', files },
    ])
    wcChangeId = 'ddd'
    wcCommitId = 'D2'
    await mc.enter()
    mc.selectFile({ commitId: 'D2', changeId: 'ddd', path: 'a.go', sides: 2 })
    await flush()
    mockApi.fileWrite.mockResolvedValueOnce({ output: '', commit_id: 'D2s' } as MutationResult)
    reload.mockImplementationOnce(async () => { wcCommitId = 'D2s' })
    expect(await mc.save('one')).toBe(true)
    expect(await mc.save('two')).toBe(true)
    expect(mockApi.mergeResolve).not.toHaveBeenCalled()
    expect(mockApi.fileWrite).toHaveBeenLastCalledWith('a.go', 'two', { expectChangeId: 'ddd', expectCommitId: 'D2s', baseCommitId: 'D2s' })

    // Opened afresh, the item is read again and bound to what it was read from.
    mc.selectFile({ commitId: 'D2', changeId: 'ddd', path: 'a.go', sides: 2 })
    await flush()
    await mc.save('three')
    expect(mockApi.mergeResolve).toHaveBeenLastCalledWith('D2', 'a.go', 'three', { baseCommitId: 'D2' }, { D2: 'D2' })
  })

  it('a refused save reloads the conflict list', async () => {
    // Resolved by hand outside: the list still offered the file until the
    // user re-entered the view.
    const mc = createMergeController(deps)
    mockApi.conflicts.mockResolvedValueOnce([{ commit_id: 'C0', change_id: 'aaa', description: '', files: [{ path: 'a.go', sides: 2 }] }])
    await mc.enter()
    mc.selectFile({ commitId: 'C0', changeId: 'aaa', path: 'a.go', sides: 2 })
    await flush()
    mockApi.mergeResolve.mockRejectedValueOnce(new ApiError('a.go changed since you opened it', 409, 'content_changed'))
    mockApi.conflicts.mockResolvedValueOnce([])
    expect(await mc.save('fixed')).toBe(false)
    expect(mc.queue).toEqual([])
    expect(mc.queueLoading).toBe(false)
    expect(onError).toHaveBeenCalledWith(expect.objectContaining({ message: expect.stringContaining('Save again to overwrite') }))
    expect(reload).not.toHaveBeenCalled()
  })

  it('a refused save whose list reload fails keeps the refusal message', async () => {
    const mc = createMergeController(deps)
    mc.selectFile(item('a.go', 'aaa'))
    await flush()
    mockApi.mergeResolve.mockRejectedValueOnce(new ApiError('a.go changed since you opened it', 409, 'content_changed'))
    mockApi.conflicts.mockRejectedValueOnce(new Error('network'))
    expect(await mc.save('fixed')).toBe(false)
    expect(onError).toHaveBeenCalledOnce()
    expect(onError).toHaveBeenCalledWith(expect.objectContaining({ message: expect.stringContaining('Not saved') }))
  })

  // Leaving the view and coming back, or opening another file, supersedes the
  // save: its panel is gone, but the refusal is still news to the user.
  const LEAVE: [string, (mc: ReturnType<typeof createMergeController>) => unknown][] = [
    ['coming back to the view', mc => mc.enter()],
    ['coming back and opening it again', async mc => { await mc.enter(); mc.selectFile(item('a.go', 'aaa')) }],
    ['opening another file', mc => mc.selectFile(item('b.go', 'bbb'))],
  ]
  it.each(LEAVE)('refused after %s: says so, reloads the list, and leaves the open panel alone', async (_name, leave) => {
    const d = deferred<never>()
    mockApi.mergeResolve.mockReturnValueOnce(d.p)
    const mc = createMergeController(deps)
    mc.selectFile(item('a.go', 'aaa'))
    await flush()
    const saving = mc.save('fixed')
    await flush()
    await leave(mc)
    await flush()
    const { current, sides } = mc
    const lists = mockApi.conflicts.mock.calls.length
    d.reject(new ApiError('a.go changed since you opened it', 409, 'content_changed'))
    expect(await saving).toBe(false)
    expect(onError).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({
      message: 'Not saved — a.go changed since you opened it. If it still has a conflict, open it again in the merge view.' }))
    expect(mockApi.conflicts.mock.calls.length).toBe(lists + 1)
    expect(mc.queueLoading).toBe(false)
    expect(mc.current).toEqual(current)
    expect(mc.sides).toEqual(sides)
    // A panel opened on it since is still checked against what it read.
    if (current?.path === 'a.go') {
      await mc.save('again')
      expect(mockApi.mergeResolve).toHaveBeenLastCalledWith('aaa', 'a.go', 'again', { baseCommitId: 'c_a.go' }, undefined)
    }
  })

  it('refused after leaving, in words that name no file: names it', async () => {
    const d = deferred<never>()
    mockApi.mergeResolve.mockReturnValueOnce(d.p)
    const mc = createMergeController(deps)
    mc.selectFile(item('a.go', 'aaa'))
    await flush()
    const saving = mc.save('fixed')
    await flush()
    await mc.enter()
    d.reject(new Error('jj: internal error'))
    await saving
    expect(onError).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({
      message: 'a.go was not saved — jj: internal error. If it still has a conflict, open it again in the merge view.' }))
  })

  // One message: the notice of the move used to be replaced by the refusal at once.
  it.each([
    ['content_changed', false, 'Not saved — a.go changed since you opened it. The working copy was moved to aaa (remote mode). Save again to overwrite it (the other version stays in jj evolog).'],
    ['content_changed', true, 'Not saved — a.go changed since you opened it. The working copy was moved to aaa (remote mode). If it still has a conflict, open it again in the merge view.'],
    [undefined, false, 'a.go changed since you opened it. The working copy was moved to aaa (remote mode).'],
  ])('SSH: a write refused (%s) after `jj edit` moved @ says both at once (panel gone: %s)', async (code, gone, message) => {
    mockApi.mergeResolve.mockRejectedValueOnce(new Error('501: merge-resolve requires local mode'))
    mockApi.fileWrite.mockRejectedValueOnce(new ApiError('a.go changed since you opened it', 409, code))
    const mc = createMergeController({ ...deps, panelGone: () => gone })
    mc.selectFile(item('a.go', 'aaa'))
    await flush()
    expect(await mc.save('fixed')).toBe(false)
    expect(onError).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ message }))
    expect(onWarning).not.toHaveBeenCalled()
  })

  it('no answer: says that it may be saved, and reloads the list and the log', async () => {
    mockApi.mergeResolve.mockRejectedValueOnce(new ApiError('No answer — the operation may have completed (check the log)', 0, 'answer_cut'))
    const mc = createMergeController(deps)
    mc.selectFile(item('a.go', 'aaa'))
    await flush()
    expect(await mc.save('fixed')).toBe(false)
    expect(onWarning).toHaveBeenCalledExactlyOnceWith('a.go: No answer — the operation may have completed (check the log).')
    expect(onError).not.toHaveBeenCalled()
    expect(reload).toHaveBeenCalledOnce()
    expect(mockApi.conflicts).toHaveBeenCalledOnce()
    expect(mc.current?.path).toBe('a.go') // the typed result stays
  })

  it('any other failure leaves the list alone', async () => {
    const mc = createMergeController(deps)
    mc.selectFile(item('a.go', 'aaa'))
    await flush()
    mockApi.mergeResolve.mockRejectedValueOnce(new Error('jj: internal error'))
    expect(await mc.save('fixed')).toBe(false)
    expect(mockApi.conflicts).not.toHaveBeenCalled()
  })

  it('issue #24: nav during post-save queue refresh → stale queue write bounces, queueLoading clears', async () => {
    const mc = createMergeController(deps)
    mc.selectFile({ commitId: 'C0', changeId: 'aaa', path: 'a.go', sides: 2 })
    await flush()
    const dQ = deferred<typeof mc.queue>()
    mockApi.conflicts.mockImplementationOnce(() => dQ.p)
    const savePromise = mc.save('fixed')
    await flush()  // mergeResolve resolved; refreshQueue pending
    expect(mc.queueLoading).toBe(true)
    mc.selectFile({ commitId: 'C0', changeId: 'aaa', path: 'b.go', sides: 2 })  // bumps gen, NOT queueGen
    await flush()
    dQ.resolve([{ commit_id: 'C1', change_id: 'aaa', description: '', files: [{ path: 'a.go', sides: 2 }] }])
    expect(await savePromise).toBe(true)   // resolution itself succeeded
    expect(mc.queue).toEqual([])           // gen-guarded queue write bounced
    expect(mc.current?.path).toBe('b.go')
    // queueLoading uses its OWN counter — selectFile's gen bump must not strand it.
    expect(mc.queueLoading).toBe(false)
  })

  it('save() returns false when withMutation is blocked', async () => {
    const mc = createMergeController({ ...deps, withMutation: async () => undefined })
    mc.selectFile(item('a.go'))
    await flush()
    expect(await mc.save('x')).toBe(false)
  })

  it('save() catches fileWrite errors → onError, returns false, no unhandled rejection', async () => {
    const mc = createMergeController(deps)
    mc.selectFile(item('a.go'))
    await flush()
    mockApi.fileWrite.mockRejectedValueOnce(new Error('disk full'))
    expect(await mc.save('x')).toBe(false)
    expect(onError).toHaveBeenCalled()
    expect(mc.resolved.size).toBe(0)
  })
})

describe('shared gen — cross-op invalidation', () => {
  it('enter() invalidates in-flight selectFile', async () => {
    const mc = createMergeController(deps)
    const d = deferred<{ content: string }>()
    mockApi.fileShow.mockImplementationOnce(() => d.p)

    mc.selectFile(item('a.go'))
    expect(mc.busy).toBe(true)

    await mc.enter()
    d.resolve({ content: 'stale' })
    await flush()
    expect(mc.sides).toBeNull()  // enter cleared it; stale resolve bounced
    expect(mc.busy).toBe(false)  // enter's gen bump means selectFile finally is no-op
  })

})
