import { describe, it, expect, vi, beforeEach } from 'vitest'
import { createFileActions, type FileActionsDeps, type JJMutationLock } from './file-actions.svelte'
import { ApiError, answerCut } from './api-error'
import type { Message } from './MessageBar.svelte'
import { api, type DiffTarget, type FileChange } from './api'
import { waitFor } from '../testutil/wait-for'

// Mock api before importing — the factory captures api.* at module eval time.
vi.mock('./api', async (orig) => {
  const actual = await orig<typeof import('./api')>()
  return {
    ...actual,
    api: {
      ...actual.api,
      diff: vi.fn(),
      edit: vi.fn(),
      files: vi.fn(),
      fileShow: vi.fn(),
      fileWrite: vi.fn(),
      mergeResolve: vi.fn(),
      resolveSide: vi.fn(),
      restore: vi.fn(),
    },
  }
})

const mockApi = vi.mocked(api)

// Manual resolver capture — the merge-controller test pattern for
// deterministic race reproduction.
function deferred<T>() {
  let resolve!: (v: T) => void
  let reject!: (e: unknown) => void
  const p = new Promise<T>((res, rej) => { resolve = res; reject = rej })
  return { p, resolve, reject }
}

const changed = (path: string): FileChange => ({ type: 'M', path, additions: 1, deletions: 0, conflict: false, conflict_sides: 0 })

const flush = () => new Promise(r => setTimeout(r, 0))

/** Until the action has made this call. Edit and Merge load their editor's code
 *  first, which takes far longer than a flush() the first time in a file's run:
 *  any test may be that first one (shuffled, or run alone). The timeout is just
 *  under the test's own, so that a slow machine isn't what fails it. */
const reached = (call: { mock: { calls: unknown[][] } }, times = 1) =>
  waitFor(() => call.mock.calls.length >= times, { timeout: 4500 })

function target(commitId: string, changeId: string, over: Partial<Extract<DiffTarget, { kind: 'single' }>> = {}): DiffTarget {
  return { kind: 'single', commitId, changeId, isWorkingCopy: false, immutable: false, ...over }
}

// jj "diff"-style 2-sided conflict — reconstructSides → ours='OURS', theirs='THEIRS'.
const conflictContent = [
  '<<<<<<<', '+++++++ s1', 'OURS', '------- base', 'BASE', '+++++++ s2', 'THEIRS', '>>>>>>>',
].join('\n')

// Mutable test-controlled deps. Each test mutates these and the factory's
// getter-closures read the live values — same liveness as DiffPanel's props.
let liveTarget: DiffTarget | undefined
let lock: JJMutationLock | undefined
let onFileSaved: (() => Promise<void> | void) | undefined
const revealFile = vi.fn()
const setScrollTop = vi.fn()

const deps: FileActionsDeps = {
  getDiffTarget: () => liveTarget,
  getMutationLock: () => lock,
  getOnFileSaved: () => onFileSaved,
  revealFile,
  setScrollTop,
}

beforeEach(() => {
  liveTarget = target('co-A', 'ch-A')
  lock = undefined
  onFileSaved = undefined
  revealFile.mockClear()
  setScrollTop.mockClear()
  mockApi.diff.mockReset().mockResolvedValue({ diff: '' })
  mockApi.edit.mockReset().mockResolvedValue({ output: '' })
  mockApi.files.mockReset().mockResolvedValue(['a.go', 'b.go', 'other.go', 'a.ts', 'README.md'].map(changed))
  mockApi.fileShow.mockReset().mockResolvedValue({ content: 'body' })
  mockApi.fileWrite.mockReset().mockResolvedValue({ output: '' })
  mockApi.mergeResolve.mockReset().mockResolvedValue({ output: '' })
  mockApi.resolveSide.mockReset().mockResolvedValue({ output: '' })
  mockApi.restore.mockReset().mockResolvedValue({ output: '' })
})

// A diff can hold a name the parser misreads as another file's: an editor opened
// on it would save there.
describe('only the revision\'s own files are opened', () => {
  it('Edit on a file the revision does not change is refused, and @ stays', async () => {
    const fa = createFileActions(deps)
    await fa.startEdit('unlisted.go')
    expect(fa.editingFiles.size).toBe(0)
    expect(mockApi.edit).not.toHaveBeenCalled()
    expect(fa.editError).toContain('unlisted.go')
    expect(mockApi.files).toHaveBeenCalledWith('co-A')
  })

  it('neither ⧉ Merge nor Ours/Theirs reaches one', async () => {
    mockApi.fileShow.mockResolvedValue({ content: conflictContent })
    const fa = createFileActions(deps)
    await fa.startMerge('unlisted.go')
    expect(fa.mergingPath).toBeNull()
    await fa.quickResolve('unlisted.go', 'ours')
    expect(mockApi.mergeResolve).not.toHaveBeenCalled()
    expect(fa.editError).toContain('unlisted.go')
  })

  it('Edit works when the list cannot be read', async () => {
    mockApi.files.mockRejectedValue(new Error('down'))
    const fa = createFileActions(deps)
    await fa.startEdit('a.go')
    expect(fa.editingFiles.has('a.go')).toBe(true)
    expect(fa.editError).toBe('')
  })
})

describe('Doc and Open in editor open only a file the target changes', () => {
  const multi = (revset: string) => ({ kind: 'multi' as const, revset, commitIds: ['co-A', 'co-B'] })
  const several = multi('roots(a|b)-..heads(a|b)')
  const press = async (path: string) => {
    const open = vi.fn()
    const fa = createFileActions(deps)
    await fa.openOwnFile(path, 'Doc', open)
    return { opened: open.mock.calls.length, error: fa.editError }
  }

  it.each([['one revision', target('co-A', 'ch-A'), 'co-A', "this revision doesn't"], ['several', several, several.revset, "these revisions don't"]] as const)(
    '%s: a listed file opens, another is refused', async (_name, t, list, text) => {
      liveTarget = t
      expect(await press('README.md')).toEqual({ opened: 1, error: '' })
      expect(mockApi.diff).not.toHaveBeenCalled() // nothing asked beyond the list
      const { opened, error } = await press('unlisted.md')
      expect(opened).toBe(0)
      expect(error).toContain(`Doc failed: ${text} change a file named unlisted.md`)
      expect(mockApi.files.mock.calls.every(([rev]) => rev === list)).toBe(true)
    })

  // The list of several is each one's own changes; jj's one diff can hold more.
  it('several: a file that only their one diff has opens', async () => {
    liveTarget = several
    mockApi.diff.mockResolvedValue({ diff: 'diff --git a/old.md b/old.md\n' })
    expect(await press('old.md')).toEqual({ opened: 1, error: '' })
    expect(mockApi.diff).toHaveBeenCalledWith(several.revset, 'old.md')
  })

  it.each([['one revision', target('co-A', 'ch-A')], ['several', several]] as const)('%s: opens when the list cannot be read', async (_name, t) => {
    liveTarget = t
    mockApi.files.mockRejectedValue(new Error('down'))
    expect(await press('README.md')).toEqual({ opened: 1, error: '' })
  })

  it.each([
    ['one revision', target('co-A', 'ch-A'), target('co-B', 'ch-B'), 0],
    ['several, then one', several, target('co-A', 'ch-A'), 0],
    ['one revision, only snapshotted', target('co-A', 'ch-A'), target('co-A2', 'ch-A'), 1],
  ] as const)('a late list, then another target: %s', async (_name, t, next, opened) => {
    liveTarget = t
    const d = deferred<FileChange[]>()
    mockApi.files.mockReturnValue(d.p)
    const pressed = press('README.md')
    await flush()
    liveTarget = next
    d.resolve([changed('README.md')])
    expect(await pressed).toEqual({ opened, error: '' })
  })

  // Their key is their commits, which a save outside changes too: the user may
  // have done nothing but wait for the file to open.
  it('several, one of them rewritten while the list was out: says so', async () => {
    liveTarget = several
    const d = deferred<FileChange[]>()
    mockApi.files.mockReturnValue(d.p)
    const pressed = press('README.md')
    await flush()
    liveTarget = multi('roots(a2|b)-..heads(a2|b)')
    d.resolve([changed('README.md')])
    expect(await pressed).toEqual({ opened: 0, error: 'Doc: the selected revisions changed before README.md could open. Try again.' })
  })

  it('several: when neither the list nor the diff tells, says that, not that they leave the file alone', async () => {
    liveTarget = several
    mockApi.diff.mockRejectedValue(new Error('The answer was cut short'))
    expect(await press('old.md')).toEqual({ opened: 0,
      error: "Doc failed: couldn't check that these revisions change old.md (The answer was cut short). Try again." })
  })
})

describe('startEdit — post-await identity guards', () => {
  it('navigation during api.edit await → editor never opens', async () => {
    const d = deferred<{ output: string }>()
    mockApi.edit.mockReturnValueOnce(d.p)
    const fa = createFileActions(deps)

    const p = fa.startEdit('a.go')
    await reached(mockApi.edit) // content read first; suspended in edit
    expect(mockApi.edit).toHaveBeenCalledWith('ch-A', false, {})

    liveTarget = target('co-B', 'ch-B') // j/k nav while edit pending
    d.resolve({ output: '' })
    await p

    expect(fa.editingFiles.has('a.go')).toBe(false)
  })

  it('a file that is not valid UTF-8 is refused before @ moves', async () => {
    mockApi.fileShow.mockResolvedValueOnce({ content: 'caf\uFFFD', lossy: true } as never)
    const fa = createFileActions(deps)
    await fa.startEdit('a.go')
    expect(mockApi.edit).not.toHaveBeenCalled()
    expect(fa.editingFiles.has('a.go')).toBe(false)
    expect(fa.editError).toContain('not valid UTF-8')
  })

  it('navigation during fileShow await → stale content NOT written', async () => {
    const d = deferred<{ content: string }>()
    mockApi.fileShow.mockReturnValueOnce(d.p)
    const fa = createFileActions(deps)

    const p = fa.startEdit('a.go')
    await flush() // edit resolved, suspended in fileShow
    expect(mockApi.fileShow).toHaveBeenCalledWith('co-A', 'a.go')

    liveTarget = target('co-B', 'ch-B')
    d.resolve({ content: 'stale' })
    await p

    expect(fa.editingFiles.has('a.go')).toBe(false)
    expect(fa.editFileContents.has('a.go')).toBe(false)
  })

  it('happy path: opens editor (reveal, contents)', async () => {
    const fa = createFileActions(deps)
    await fa.startEdit('a.go')

    expect(fa.editingFiles.has('a.go')).toBe(true)
    expect(fa.editFileContents.get('a.go')).toBe('body')
    expect(revealFile).toHaveBeenCalledWith('a.go')
  })

  it('@ target skips api.edit (already the working copy)', async () => {
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    const fa = createFileActions(deps)
    await fa.startEdit('a.go')
    expect(mockApi.edit).not.toHaveBeenCalled()
    expect(fa.editingFiles.has('a.go')).toBe(true)
  })

  it('a snapshot landing during the read: Save is based on the commit read, not the newer one', async () => {
    // The editor holds co-A's bytes. If a write snapshotted @ to co-A2 while the
    // read was in flight, co-A2's file is a change the user never saw.
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    const d = deferred<{ content: string }>()
    mockApi.fileShow.mockReturnValueOnce(d.p)
    const fa = createFileActions(deps)
    const p = fa.startEdit('a.go')
    await flush()
    expect(mockApi.fileShow).toHaveBeenCalledWith('co-A', 'a.go')
    liveTarget = target('co-A2', 'ch-A', { isWorkingCopy: true }) // same change, new commit
    d.resolve({ content: 'body at co-A' })
    await p
    expect(fa.editFileContents.get('a.go')).toBe('body at co-A')
    await fa.saveFile('a.go', 'edited')
    expect(mockApi.fileWrite).toHaveBeenCalledWith('a.go', 'edited', { expectChangeId: 'ch-A', baseCommitId: 'co-A' })
  })

  it('the unparseable-conflict fallback editor is based on the commit read, too', async () => {
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    mockApi.fileShow.mockResolvedValueOnce({ content: 'not a conflict lightjj can split' })
    const d = deferred<{ content: string }>()
    mockApi.fileShow.mockReturnValueOnce(d.p)
    const fa = createFileActions(deps)
    const p = fa.startMerge('a.go')
    await reached(mockApi.fileShow, 2) // Merge's read, then the raw editor's: suspended there
    liveTarget = target('co-A2', 'ch-A', { isWorkingCopy: true })
    d.resolve({ content: 'raw conflict' })
    await p
    expect(fa.editingFiles.has('a.go')).toBe(true)
    await fa.saveFile('a.go', 'by hand')
    expect(mockApi.fileWrite).toHaveBeenCalledWith('a.go', 'by hand', { expectChangeId: 'ch-A', baseCommitId: 'co-A' })
  })

  it('Merge on a file whose editor is open: that keeps its text and what it was read from', async () => {
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    mockApi.fileShow.mockResolvedValueOnce({ content: 'body at co-A' })
    const fa = createFileActions(deps)
    await fa.startEdit('a.go')
    liveTarget = target('co-A2', 'ch-A', { isWorkingCopy: true })
    mockApi.fileShow.mockResolvedValue({ content: 'not a conflict lightjj can split' })
    await fa.startMerge('a.go')
    expect(fa.editFileContents.get('a.go')).toBe('body at co-A')
    await fa.saveFile('a.go', 'by hand')
    expect(mockApi.fileWrite).toHaveBeenCalledWith('a.go', 'by hand', { expectChangeId: 'ch-A', baseCommitId: 'co-A' })
  })

  it('blocked mutation lock (resolves undefined) → bail, editor never opens', async () => {
    lock = async () => undefined // withMutation: blocked
    const fa = createFileActions(deps)
    await fa.startEdit('a.go')
    expect(fa.editingFiles.has('a.go')).toBe(false)
  })

  // api.ts gives undefined for an answer cut short, and the lock gives it for
  // "blocked, and already reported": the first must not read as the second.
  it.each([['with a lock', true], ['without', false]])('an answer to jj edit cut short says so and reloads (%s)', async (_name, locked) => {
    if (locked) lock = fn => fn()
    onFileSaved = vi.fn()
    mockApi.edit.mockResolvedValueOnce(undefined as never)
    const fa = createFileActions(deps)
    await fa.startEdit('a.go')
    expect(fa.editError).toBe('Edit: The answer was cut short — the operation may have completed (check the log).')
    expect(fa.editingFiles.has('a.go')).toBe(false)
    expect(onFileSaved).toHaveBeenCalledOnce()
  })

  it('opening the editor closes an open preview for the same file (edit wins)', async () => {
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    const fa = createFileActions(deps)
    await fa.togglePreview('README.md')
    expect(fa.previewContents.has('README.md')).toBe(true)

    await fa.startEdit('README.md')
    expect(fa.previewContents.has('README.md')).toBe(false)
    expect(fa.editingFiles.has('README.md')).toBe(true)
  })

  it('a preview does not take the place of an open editor', async () => {
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    const fa = createFileActions(deps)
    await fa.startEdit('README.md')
    await fa.togglePreview('README.md')
    expect([fa.editingFiles.has('README.md'), fa.previewContents.has('README.md')]).toEqual([true, false])
  })

  it('fileShow rejection → editError set, editBusy released', async () => {
    mockApi.fileShow.mockRejectedValueOnce(new Error('boom'))
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    const fa = createFileActions(deps)
    await fa.startEdit('a.go')
    expect(fa.editError).toContain('Edit failed')
    expect(fa.editBusy.has('a.go')).toBe(false)
  })
})

describe('discardFile', () => {
  it('editBusy held (startEdit in flight) → no-op, restore NOT called', async () => {
    const d = deferred<{ content: string }>()
    mockApi.fileShow.mockReturnValueOnce(d.p)
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    const fa = createFileActions(deps)

    const editP = fa.startEdit('a.go') // suspended in fileShow, holds editBusy
    await flush()
    expect(fa.editBusy.has('a.go')).toBe(true)

    await fa.discardFile('a.go')
    expect(mockApi.restore).not.toHaveBeenCalled()

    d.resolve({ content: 'body' })
    await editP
  })

  it('success → restore called with changeId + onfilesaved fires', async () => {
    onFileSaved = vi.fn()
    const fa = createFileActions(deps)
    await fa.discardFile('a.go')
    expect(mockApi.restore).toHaveBeenCalledWith('ch-A', ['a.go'], {})
    expect(onFileSaved).toHaveBeenCalledOnce()
  })

  it('rename → both source and dest paths passed to restore', async () => {
    const fa = createFileActions(deps)
    await fa.discardFile('new.go', 'old.go')
    expect(mockApi.restore).toHaveBeenCalledWith('ch-A', ['old.go', 'new.go'], {})
  })

  it('navigation during restore await → onfilesaved NOT called', async () => {
    const d = deferred<{ output: string }>()
    mockApi.restore.mockReturnValueOnce(d.p)
    onFileSaved = vi.fn()
    const fa = createFileActions(deps)

    const p = fa.discardFile('a.go')
    liveTarget = target('co-B', 'ch-B')
    d.resolve({ output: '' })
    await p

    expect(onFileSaved).not.toHaveBeenCalled()
  })

  it('blocked lock → bail without surfacing a duplicate error', async () => {
    lock = async () => undefined
    onFileSaved = vi.fn()
    const fa = createFileActions(deps)
    await fa.discardFile('a.go')
    expect(onFileSaved).not.toHaveBeenCalled()
    expect(fa.editError).toBe('')
  })

  it('an answer cut short says that it may be done, and reloads', async () => {
    lock = fn => fn()
    onFileSaved = vi.fn()
    mockApi.restore.mockResolvedValueOnce(undefined as never)
    const fa = createFileActions(deps)
    await fa.discardFile('a.go')
    expect(fa.editError).toBe('Discard: The answer was cut short — the operation may have completed (check the log).')
    expect(onFileSaved).toHaveBeenCalledOnce()
  })

  it('jj mutation routes through the lock when present', async () => {
    const lockSpy = vi.fn((fn: () => Promise<unknown>) => fn())
    lock = lockSpy as unknown as JJMutationLock
    const fa = createFileActions(deps)
    await fa.discardFile('a.go')
    expect(lockSpy).toHaveBeenCalledOnce()
    expect(mockApi.restore).toHaveBeenCalled()
  })
})

describe('togglePreview — previewGen barrier', () => {
  it('open fetches at previewCommitId; second toggle closes without fetch', async () => {
    const fa = createFileActions(deps)
    await fa.togglePreview('README.md')
    expect(mockApi.fileShow).toHaveBeenCalledWith('co-A', 'README.md')
    expect(fa.previewContents.get('README.md')).toBe('body')

    mockApi.fileShow.mockClear()
    await fa.togglePreview('README.md')
    expect(fa.previewContents.has('README.md')).toBe(false)
    expect(mockApi.fileShow).not.toHaveBeenCalled()
  })

  it('image path → empty-string entry, no fetch', async () => {
    const fa = createFileActions(deps)
    await fa.togglePreview('logo.png')
    expect(fa.previewContents.get('logo.png')).toBe('')
    expect(mockApi.fileShow).not.toHaveBeenCalled()
  })

  it('multi target previews the newest checked commit', async () => {
    liveTarget = { kind: 'multi', revset: 'a|b', commitIds: ['co-newest', 'co-older'] }
    const fa = createFileActions(deps)
    await fa.togglePreview('README.md')
    expect(mockApi.fileShow).toHaveBeenCalledWith('co-newest', 'README.md')
  })

  it('clearPreviews (gen bump) during fetch → stale resolve bounces', async () => {
    const d = deferred<{ content: string }>()
    mockApi.fileShow.mockReturnValueOnce(d.p)
    const fa = createFileActions(deps)

    const p = fa.togglePreview('README.md')
    fa.clearPreviews() // hunk-review entry while fetch in flight
    d.resolve({ content: '# doc' })
    await p

    expect(fa.previewContents.has('README.md')).toBe(false)
  })

  it('commitId churn during fetch (no gen bump) → live previewCommitId comparison bounces it', async () => {
    const d = deferred<{ content: string }>()
    mockApi.fileShow.mockReturnValueOnce(d.p)
    const fa = createFileActions(deps)

    const p = fa.togglePreview('README.md')
    liveTarget = target('co-A2', 'ch-A') // snapshot rewrote @: same change, new commit
    d.resolve({ content: '# stale' })
    await p

    expect(fa.previewContents.has('README.md')).toBe(false)
  })

  it('fetch error → editError, but only when gen still current', async () => {
    mockApi.fileShow.mockRejectedValueOnce(new Error('nope'))
    const fa = createFileActions(deps)
    await fa.togglePreview('README.md')
    expect(fa.editError).toContain('Preview failed')

    fa.editError = ''
    const d = deferred<never>()
    mockApi.fileShow.mockReturnValueOnce(d.p)
    const p = fa.togglePreview('OTHER.md')
    fa.clearPreviews() // bump gen mid-flight
    d.reject(new Error('stale error'))
    await p
    expect(fa.editError).toBe('') // stale failure stays silent
  })
})

describe('refreshPreviews — sameChange snapshot path', () => {
  it('refreshes open previews at the new commit; restores scroll when content changed', async () => {
    const fa = createFileActions(deps)
    await fa.togglePreview('README.md')

    mockApi.fileShow.mockResolvedValueOnce({ content: '# v2' })
    await fa.refreshPreviews('co-A2', ['README.md'], 120)

    expect(mockApi.fileShow).toHaveBeenLastCalledWith('co-A2', 'README.md')
    expect(fa.previewContents.get('README.md')).toBe('# v2')
    expect(setScrollTop).toHaveBeenCalledWith(120)
  })

  it('unchanged content → no scroll restore (no {@html} swap happened)', async () => {
    const fa = createFileActions(deps)
    await fa.togglePreview('README.md') // content 'body'

    mockApi.fileShow.mockResolvedValueOnce({ content: 'body' })
    await fa.refreshPreviews('co-A2', ['README.md'], 120)
    expect(setScrollTop).not.toHaveBeenCalled()
  })

  it('user closes preview mid-refresh → has() guard prevents resurrect', async () => {
    const fa = createFileActions(deps)
    await fa.togglePreview('README.md')

    const d = deferred<{ content: string }>()
    mockApi.fileShow.mockReturnValueOnce(d.p)
    const p = fa.refreshPreviews('co-A2', ['README.md'])
    fa.closePreview('README.md') // no gen bump (per-path close)
    d.resolve({ content: '# v2' })
    await p

    expect(fa.previewContents.has('README.md')).toBe(false)
  })

  it('gen bump (nav) mid-refresh → whole refresh bounces', async () => {
    const fa = createFileActions(deps)
    await fa.togglePreview('README.md')

    const d = deferred<{ content: string }>()
    mockApi.fileShow.mockReturnValueOnce(d.p)
    const p = fa.refreshPreviews('co-A2', ['README.md'])
    fa.bumpPreviewGen()
    d.resolve({ content: '# v2' })
    await p

    expect(fa.previewContents.get('README.md')).toBe('body') // untouched
  })

  it('transient fetch error → stale content kept (preview does not vanish)', async () => {
    const fa = createFileActions(deps)
    await fa.togglePreview('README.md')

    mockApi.fileShow.mockRejectedValueOnce(new Error('WC lock'))
    await fa.refreshPreviews('co-A2', ['README.md'])
    expect(fa.previewContents.get('README.md')).toBe('body')
  })
})

describe('quickResolve — conflict resolution strategy', () => {
  beforeEach(() => {
    mockApi.fileShow.mockResolvedValue({ content: conflictContent })
  })

  it('@ target → fileWrite, no jj edit', async () => {
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    onFileSaved = vi.fn()
    const fa = createFileActions(deps)
    await fa.quickResolve('a.go', 'theirs')

    expect(mockApi.edit).not.toHaveBeenCalled()
    expect(mockApi.fileWrite).toHaveBeenCalledWith('a.go', 'THEIRS', { expectChangeId: 'ch-A', baseCommitId: 'co-A' })
    expect(onFileSaved).toHaveBeenCalled()
  })

  it('the side that deleted the file → jj resolve :ours, @ or not', async () => {
    // Snapshot-free diff style: side #1's section has only '-' lines → ours ''.
    mockApi.fileShow.mockResolvedValue({ content: [
      '<<<<<<< conflict 1 of 1', '%%%%%%% diff from base', '\\\\\\\\        to: side #1', '-BASE', '+++++++ side #2', 'THEIRS', '>>>>>>> conflict 1 of 1 ends', '',
    ].join('\n') })
    for (const isWorkingCopy of [true, false]) {
      mockApi.resolveSide.mockClear()
      liveTarget = target('co-A', 'ch-A', { isWorkingCopy })
      const fa = createFileActions(deps)
      await fa.quickResolve('a.go', 'ours')
      expect(mockApi.resolveSide).toHaveBeenCalledWith('ch-A', 'a.go', 'ours', { baseCommitId: 'co-A' }, {})
    }
    expect(mockApi.fileWrite).not.toHaveBeenCalled()
    expect(mockApi.mergeResolve).not.toHaveBeenCalled()
  })

  it('non-@ target → mergeResolve by change_id, @ does NOT move', async () => {
    onFileSaved = vi.fn()
    const fa = createFileActions(deps)
    await fa.quickResolve('a.go', 'ours')

    expect(mockApi.edit).not.toHaveBeenCalled()
    expect(mockApi.fileWrite).not.toHaveBeenCalled()
    expect(mockApi.mergeResolve).toHaveBeenCalledWith('ch-A', 'a.go', 'OURS', { baseCommitId: 'co-A' }, {})
    expect(onFileSaved).toHaveBeenCalled()
  })

  it('non-@ SSH (mergeResolve 501) → jj-edit fallback + "working copy moved" banner', async () => {
    mockApi.mergeResolve.mockRejectedValue(new Error('merge-resolve requires local mode'))
    onFileSaved = vi.fn()
    const fa = createFileActions(deps)
    await fa.quickResolve('a.go', 'ours')

    expect(mockApi.edit).toHaveBeenCalledWith('ch-A', false, {})
    expect(mockApi.fileWrite).toHaveBeenCalledWith('a.go', 'OURS', { expectChangeId: 'ch-A', baseCommitId: 'co-A' })
    expect(fa.editError).toContain('working copy moved')
    expect(onFileSaved).toHaveBeenCalled()
  })

  // The write can be refused because the file was resolved outside meanwhile.
  it('SSH fallback whose write is refused: says that @ moved, not that the file is still conflicted', async () => {
    mockApi.mergeResolve.mockRejectedValue(new Error('merge-resolve requires local mode'))
    mockApi.fileWrite.mockRejectedValueOnce(new ApiError('a.go changed since you opened it', 409, 'content_changed'))
    const fa = createFileActions(deps)
    await fa.quickResolve('a.go', 'ours')
    expect(fa.editError).toContain('a.go changed since you opened it')
    expect(fa.editError).toContain('The working copy was moved to ch-A (remote mode).')
    expect(fa.editError).not.toContain('still conflicted')
  })

  it('SSH fallback + nav during the failed mergeResolve → isStale blocks the jj edit', async () => {
    const d = deferred<never>()
    mockApi.mergeResolve.mockReturnValueOnce(d.p)
    const fa = createFileActions(deps)

    const p = fa.quickResolve('a.go', 'ours')
    await flush()
    liveTarget = target('co-B', 'ch-B') // nav away mid-resolve
    d.reject(new Error('merge-resolve requires local mode'))
    await p

    expect(mockApi.edit).not.toHaveBeenCalled() // point of no return never crossed
  })

  it('empty chosen side (modify/delete conflict) → jj resolve :theirs, no zero-byte write', async () => {
    const deleteConflict = [
      '<<<<<<< Conflict 1 of 1',
      '+++++++ Contents of side #1',
      'OURS',
      '%%%%%%% Changes from base to side #2',
      '-BASE',
      '>>>>>>> Conflict 1 of 1 ends',
    ].join('\n')
    mockApi.fileShow.mockResolvedValue({ content: deleteConflict })
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    const fa = createFileActions(deps)
    await fa.quickResolve('a.go', 'theirs')

    expect(mockApi.fileWrite).not.toHaveBeenCalled()
    expect(mockApi.resolveSide).toHaveBeenCalledWith('ch-A', 'a.go', 'theirs', { baseCommitId: 'co-A' }, {})
    expect(fa.editError).toBe('')
  })

  it('unparseable conflict (git-style) → editor fallback, no blind write', async () => {
    mockApi.fileShow.mockResolvedValue({ content: '<<<<<<< ours\nA\n=======\nB\n>>>>>>> theirs\n' })
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    const fa = createFileActions(deps)
    await fa.quickResolve('a.go', 'ours')

    expect(mockApi.fileWrite).not.toHaveBeenCalled()
    expect(fa.editingFiles.has('a.go')).toBe(true) // raw editor opened instead
  })
})

describe('startMerge / saveMerge', () => {
  beforeEach(() => {
    mockApi.fileShow.mockResolvedValue({ content: conflictContent })
  })

  it('parses sides → mergeSides/mergingPath set, no @ move (pure read)', async () => {
    const fa = createFileActions(deps)
    await fa.startMerge('a.go')

    expect(mockApi.edit).not.toHaveBeenCalled()
    expect(fa.mergingPath).toBe('a.go')
    expect(fa.mergeSides?.ours).toBe('OURS')
    expect(fa.mergeSides?.theirs).toBe('THEIRS')
  })

  it('unsaved edits: declined = no-op', async () => {
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    const fa = createFileActions({ ...deps, confirmDiscard: () => false })
    mockApi.fileShow.mockResolvedValueOnce({ content: 'plain' })
    await fa.startEdit('other.go')
    await fa.startMerge('a.go')
    expect(fa.mergingPath).toBeNull()
    expect(fa.editingFiles.has('other.go')).toBe(true) // edits survive
  })

  it('confirm accepted → all editors cleared, merge opens', async () => {
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    const fa = createFileActions(deps)
    mockApi.fileShow.mockResolvedValueOnce({ content: 'plain' })
    await fa.startEdit('other.go')

    const confirmSpy = vi.spyOn(window, 'confirm').mockReturnValue(true)
    await fa.startMerge('a.go')
    expect(fa.editingFiles.size).toBe(0)
    expect(fa.mergingPath).toBe('a.go')
    confirmSpy.mockRestore()
  })

  // The question comes after the read, right before the takeover: a read that
  // never opens Merge asks nothing, so no "agreed" mark outlives it on editors
  // that stay open; and a stale read (navigated away) never asks.
  it('asks only once Merge is about to open', async () => {
    const confirmDiscard = vi.fn(() => true)
    const fa = createFileActions({ ...deps, confirmDiscard })

    mockApi.fileShow.mockRejectedValueOnce(new Error('network down'))
    await fa.startMerge('a.go')
    expect(fa.editError).toContain('Merge failed')

    let resolve!: (v: { content: string }) => void
    mockApi.fileShow.mockReturnValueOnce(new Promise(r => { resolve = r }))
    const pending = fa.startMerge('a.go')
    expect(confirmDiscard).not.toHaveBeenCalled() // not ahead of the read
    liveTarget = target('co-B', 'ch-B')            // navigated away mid-read
    resolve({ content: conflictContent })
    await pending
    expect(fa.mergingPath).toBeNull()

    expect(confirmDiscard).not.toHaveBeenCalled()
  })

  it('raw-editor fallback asks nothing — it destroys nothing', async () => {
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    const confirmDiscard = vi.fn(() => true)
    const fa = createFileActions({ ...deps, confirmDiscard })
    mockApi.fileShow.mockResolvedValue({ content: 'no markers here' })
    await fa.startMerge('a.go')
    expect(fa.mergingPath).toBeNull()
    expect(fa.editingFiles.has('a.go')).toBe(true)
    expect(confirmDiscard).not.toHaveBeenCalled()
  })

  it('saveMerge resolves via the shared strategy, closes the panel, refreshes', async () => {
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    onFileSaved = vi.fn()
    const fa = createFileActions(deps)
    await fa.startMerge('a.go')

    await fa.saveMerge('resolved content')
    expect(mockApi.fileWrite).toHaveBeenCalledWith('a.go', 'resolved content', { expectChangeId: 'ch-A', baseCommitId: 'co-A' })
    expect(fa.mergingPath).toBeNull()
    expect(fa.mergeSides).toBeNull()
    expect(onFileSaved).toHaveBeenCalled()
  })

  it('saveMerge is based on the commit the conflict was read from: a change outside refuses it, Save again overwrites', async () => {
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    const fa = createFileActions(deps)
    await fa.startMerge('a.go')
    // The file is resolved by hand meanwhile; the snapshot gives @ a new commit.
    liveTarget = target('co-A2', 'ch-A', { isWorkingCopy: true })
    mockApi.fileWrite.mockRejectedValueOnce(new ApiError('a.go changed since you opened it', 409, 'content_changed'))
    await fa.saveMerge('resolved content')
    expect(mockApi.fileWrite).toHaveBeenLastCalledWith('a.go', 'resolved content', { expectChangeId: 'ch-A', baseCommitId: 'co-A' })
    expect(fa.mergingPath).toBe('a.go')
    expect(fa.editError).toContain('Save again to overwrite')
    await fa.saveMerge('resolved content')
    expect(mockApi.fileWrite).toHaveBeenLastCalledWith('a.go', 'resolved content', { expectChangeId: 'ch-A' })
    expect(fa.mergingPath).toBeNull()
  })

  it('non-@ saveMerge is guarded the same way: a change outside refuses it, Save again overwrites', async () => {
    // liveTarget is not the working copy: the write is `jj resolve -r` (mergeResolve).
    const fa = createFileActions(deps)
    await fa.startMerge('a.go')
    // A parent is rewritten outside meanwhile, so the conflict holds other sides.
    liveTarget = target('co-A2', 'ch-A')
    mockApi.mergeResolve.mockRejectedValueOnce(new ApiError('a.go changed since you opened it', 409, 'content_changed'))
    await fa.saveMerge('resolved content')
    expect(mockApi.mergeResolve).toHaveBeenLastCalledWith('ch-A', 'a.go', 'resolved content', { baseCommitId: 'co-A' }, {})
    expect(mockApi.fileWrite).not.toHaveBeenCalled()
    expect(fa.mergingPath).toBe('a.go')
    expect(fa.editError).toBe('Not saved — a.go changed since you opened it. Save again to overwrite it (the other version stays in jj evolog).')
    await fa.saveMerge('resolved content')
    expect(mockApi.mergeResolve).toHaveBeenLastCalledWith('ch-A', 'a.go', 'resolved content', { baseCommitId: undefined }, {})
    expect(fa.mergingPath).toBeNull()
  })

  it('quickResolve refused as changed says so, with nothing to save again', async () => {
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    const fa = createFileActions(deps)
    mockApi.fileWrite.mockRejectedValueOnce(new ApiError('a.go changed since you opened it', 409, 'content_changed'))
    await fa.quickResolve('a.go', 'theirs')
    expect(mockApi.fileWrite).toHaveBeenCalledWith('a.go', 'THEIRS', { expectChangeId: 'ch-A', baseCommitId: 'co-A' })
    expect(fa.editError).toBe('Not saved — a.go changed since you opened it.')
  })

  it.each([['at @', true], ['elsewhere', false]])('saveMerge, more typed during the save: the panel stays, with the new commit as its base (%s)', async (_, isWorkingCopy) => {
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy })
    const write = isWorkingCopy ? mockApi.fileWrite : mockApi.mergeResolve
    write.mockResolvedValueOnce({ output: '', commit_id: 'co-A2' })
    onFileSaved = vi.fn()
    const fa = createFileActions(deps)
    await fa.startMerge('a.go')
    await fa.saveMerge('one', () => false)
    expect(fa.mergingPath).toBe('a.go')
    expect(onFileSaved).toHaveBeenCalledTimes(1)
    // jj resolves a conflict once: there is no saving again to a file without one.
    expect(fa.editError).toBe(isWorkingCopy ? '' : 'Saved, without what you typed during the save. a.go has no conflict to save to any more: copy that text, then close the merge and use Edit.')
    await fa.saveMerge('one two', () => true)
    expect(JSON.stringify(write.mock.lastCall)).toContain('"baseCommitId":"co-A2"')
    expect(fa.mergingPath).toBeNull()
  })

  it('saveMerge, more typed during a save that overwrites, its commit unknown: the next one is checked again', async () => {
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    const fa = createFileActions(deps)
    await fa.startMerge('a.go')
    mockApi.fileWrite.mockRejectedValueOnce(new ApiError('a.go changed since you opened it', 409, 'content_changed'))
    await fa.saveMerge('one')
    await fa.saveMerge('one', () => false)
    expect(mockApi.fileWrite).toHaveBeenLastCalledWith('a.go', 'one', { expectChangeId: 'ch-A' })
    await fa.saveMerge('one two')
    expect(mockApi.fileWrite).toHaveBeenLastCalledWith('a.go', 'one two', { expectChangeId: 'ch-A', baseCommitId: 'co-A' })
  })

  it('saveMerge write failure → panel stays open, error surfaced', async () => {
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    const fa = createFileActions(deps)
    await fa.startMerge('a.go')

    mockApi.fileWrite.mockRejectedValueOnce(new Error('disk full'))
    await fa.saveMerge('resolved content')
    expect(fa.mergingPath).toBe('a.go') // still open for retry
    expect(fa.editError).toContain('Save failed')
  })
})

describe('saveFile', () => {
  it('writes, clears edit state, refreshes', async () => {
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    onFileSaved = vi.fn()
    const fa = createFileActions(deps)
    await fa.startEdit('a.go')

    await fa.saveFile('a.go', 'new content')
    expect(mockApi.fileWrite).toHaveBeenCalledWith('a.go', 'new content', { expectChangeId: 'ch-A', baseCommitId: 'co-A' })
    expect(fa.editingFiles.has('a.go')).toBe(false)
    expect(onFileSaved).toHaveBeenCalled()
  })

  it('base is the commit the editor was opened on, not the one a snapshot has since minted', async () => {
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    const fa = createFileActions(deps)
    await fa.startEdit('a.go')
    liveTarget = target('co-A2', 'ch-A', { isWorkingCopy: true }) // same change, new snapshot
    await fa.saveFile('a.go', 'x')
    expect(mockApi.fileWrite).toHaveBeenCalledWith('a.go', 'x', { expectChangeId: 'ch-A', baseCommitId: 'co-A' })
  })

  it('a divergent target has no usable change_id precondition', async () => {
    liveTarget = target('co-A', 'co-A', { isWorkingCopy: true })
    const fa = createFileActions(deps)
    await fa.startEdit('a.go')
    await fa.saveFile('a.go', 'x')
    expect(mockApi.fileWrite).toHaveBeenCalledWith('a.go', 'x', { expectChangeId: undefined, baseCommitId: 'co-A' })
  })

  it('content_changed → editor kept; a second Save overwrites, still bound to the change', async () => {
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    const fa = createFileActions(deps)
    await fa.startEdit('a.go')
    mockApi.fileWrite.mockRejectedValueOnce(new ApiError('a.go changed since you opened it', 409, 'content_changed'))
    await fa.saveFile('a.go', 'mine')
    expect(fa.editingFiles.has('a.go')).toBe(true)
    expect(fa.editError).toContain('Save again to overwrite')
    await fa.saveFile('a.go', 'mine')
    expect(mockApi.fileWrite).toHaveBeenLastCalledWith('a.go', 'mine', { expectChangeId: 'ch-A', baseCommitId: undefined })
    expect(fa.editingFiles.has('a.go')).toBe(false)
  })

  it('wc_moved → refused every time, never armed for overwrite', async () => {
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    const fa = createFileActions(deps)
    await fa.startEdit('a.go')
    for (let i = 0; i < 2; i++) {
      mockApi.fileWrite.mockRejectedValueOnce(new ApiError('the working copy is no longer at ch-A', 409, 'wc_moved'))
      await fa.saveFile('a.go', 'mine')
      expect(mockApi.fileWrite).toHaveBeenLastCalledWith('a.go', 'mine', { expectChangeId: 'ch-A', baseCommitId: 'co-A' })
    }
    expect(fa.editingFiles.has('a.go')).toBe(true)
    expect(fa.editError).toBe('Not saved — the working copy is no longer at ch-A. Your text in a.go is still here; jj edit back to it to save.')
  })

  it.each([['with a lock', true], ['without', false]])('an answer cut short → says so, editor and text kept (%s)', async (_name, locked) => {
    if (locked) lock = fn => fn()
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    const fa = createFileActions(deps)
    await fa.startEdit('a.go')
    mockApi.fileWrite.mockResolvedValueOnce(undefined as never)
    await fa.saveFile('a.go', 'mine')
    expect(fa.editError).toBe('Save a.go: The answer was cut short — the operation may have completed (check the log). Your text is still here; save again to make sure.')
    expect(fa.editingFiles.has('a.go')).toBe(true)
    // Still checked against what the editor was opened on.
    await fa.saveFile('a.go', 'mine')
    expect(mockApi.fileWrite).toHaveBeenLastCalledWith('a.go', 'mine', { expectChangeId: 'ch-A', baseCommitId: 'co-A' })
  })

  it.each([['content_changed', 'Save again to overwrite'], ['wc_moved', 'jj edit back']])(
    'a Save after an unanswered one, refused (%s) → it may have been saved; not said of other text', async (code, then) => {
      liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
      const fa = createFileActions(deps)
      await fa.startEdit('a.go')
      mockApi.fileWrite.mockRejectedValueOnce(answerCut('No answer', 0))
      await fa.saveFile('a.go', 'mine')
      const refusal = new ApiError('REFUSED', 409, code)
      mockApi.fileWrite.mockRejectedValueOnce(refusal)
      await fa.saveFile('a.go', 'mine')
      expect(fa.editError).toContain('It may have been saved already — REFUSED')
      expect(fa.editError).toContain(then)
      mockApi.fileWrite.mockRejectedValueOnce(refusal)
      await fa.saveFile('a.go', 'mine and more')
      expect(fa.editError).toContain('Not saved — REFUSED')
    })

  it('blocked by another mutation → nothing written, editor kept', async () => {
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    const fa = createFileActions({ ...deps, getMutationLock: () => async () => undefined })
    await fa.startEdit('a.go')
    await fa.saveFile('a.go', 'mine')
    expect(mockApi.fileWrite).not.toHaveBeenCalled()
    expect(fa.editingFiles.has('a.go')).toBe(true)
  })

  it.each([['co-A2', 'co-A2'], [undefined, 'co-A']])('more typed during the save → editor kept, and the next Save is based on what was written (%s)', async (commit_id, base) => {
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    onFileSaved = vi.fn()
    const fa = createFileActions(deps)
    await fa.startEdit('a.go')
    mockApi.fileWrite.mockResolvedValueOnce({ output: '', commit_id } as never)
    await fa.saveFile('a.go', 'one', () => false)
    expect(fa.editingFiles.has('a.go')).toBe(true)
    expect(onFileSaved).toHaveBeenCalledTimes(1)
    await fa.saveFile('a.go', 'one two', () => true)
    expect(mockApi.fileWrite).toHaveBeenLastCalledWith('a.go', 'one two', { expectChangeId: 'ch-A', baseCommitId: base })
    expect(fa.editingFiles.has('a.go')).toBe(false)
  })

  it('navigation during fileWrite await → edit state NOT cleared, no refresh', async () => {
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    onFileSaved = vi.fn()
    const fa = createFileActions(deps)
    await fa.startEdit('a.go')

    const d = deferred<{ output: string }>()
    mockApi.fileWrite.mockReturnValueOnce(d.p)
    const p = fa.saveFile('a.go', 'new content')
    liveTarget = target('co-B', 'ch-B')
    d.resolve({ output: '' })
    await p

    expect(fa.editingFiles.has('a.go')).toBe(true) // reset effect handles the clear on nav
    expect(onFileSaved).not.toHaveBeenCalled()
  })

  // It offers to save again, or says that the text is still here.
  it('closing the editor takes the message of its failed save with it, and no other', async () => {
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    const fa = createFileActions(deps)
    await fa.startEdit('a.go')
    await fa.startEdit('b.go')
    const failSave = async () => {
      mockApi.fileWrite.mockRejectedValueOnce(new Error('disk full'))
      await fa.saveFile('a.go', 'mine')
    }
    await failSave()
    fa.cancelEdit('b.go')
    expect(fa.editError).toBe('Save a.go failed: disk full')
    fa.cancelEdit('a.go')
    expect(fa.editError).toBe('')

    await fa.startEdit('a.go')
    await failSave()
    mockApi.restore.mockRejectedValueOnce(new Error('locked'))
    await fa.discardFile('b.go')
    fa.cancelEdit('a.go')
    expect(fa.editError).toBe('Discard failed: locked')
  })

  it('closing the merge takes the message of its failed save with it; one that saved says that @ moved', async () => {
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    mockApi.fileShow.mockResolvedValueOnce({ content: conflictContent }).mockResolvedValueOnce({ content: conflictContent })
    const fa = createFileActions(deps)
    await fa.startMerge('a.go')
    mockApi.fileWrite.mockRejectedValueOnce(new Error('disk full'))
    await fa.saveMerge('mine')
    expect(fa.editError).toBe('Save failed: disk full')
    fa.closeMerge()
    expect(fa.editError).toBe('')

    liveTarget = target('co-B', 'ch-B')
    await fa.startMerge('a.go')
    mockApi.mergeResolve.mockRejectedValueOnce(new ApiError('merge-resolve requires local mode', 501))
    await fa.saveMerge('mine')
    expect(fa.mergingPath).toBeNull()
    expect(fa.editError).toContain('working copy moved')
  })

  it('a preview that works takes its own failure away, and no other message', async () => {
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    const fa = createFileActions(deps)
    mockApi.fileShow.mockRejectedValueOnce(new Error('network down'))
    await fa.togglePreview('a.md')
    expect(fa.editError).toBe('Preview failed: network down')
    await fa.togglePreview('b.md')
    expect(fa.editError).toBe('Preview failed: network down') // a.md still has none
    await fa.togglePreview('a.md')
    expect(fa.editError).toBe('')

    mockApi.restore.mockRejectedValueOnce(new Error('locked'))
    await fa.discardFile('c.md')
    await fa.togglePreview('d.md')
    expect(fa.editError).toBe('Discard failed: locked')
  })

  it('cancelEdit clears the editor without writing', async () => {
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    const fa = createFileActions(deps)
    await fa.startEdit('a.go')

    fa.cancelEdit('a.go')
    expect(fa.editingFiles.has('a.go')).toBe(false)
    expect(fa.editFileContents.has('a.go')).toBe(false)
    expect(mockApi.fileWrite).not.toHaveBeenCalled()
  })

  it('edit → save → edit again fetches at the NEW commit_id (issue #16)', async () => {
    // Save snapshots @ → new commit_id, SAME change_id. The second Edit must
    // read by the new commit_id: api.fileShow caches by the id it's given, so
    // a change_id-keyed read would cache-hit the first edit's pre-save content.
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    // onFileSaved = App's logSync.refresh(): the log reload mints the new
    // commit_id into the live diffTarget before saveFile returns.
    onFileSaved = () => { liveTarget = target('co-A2', 'ch-A', { isWorkingCopy: true }) }
    const fa = createFileActions(deps)

    await fa.startEdit('a.go')
    expect(mockApi.fileShow).toHaveBeenLastCalledWith('co-A', 'a.go')

    await fa.saveFile('a.go', 'edited content')

    await fa.startEdit('a.go')
    expect(mockApi.fileShow).toHaveBeenLastCalledWith('co-A2', 'a.go')
  })
})

describe('reset / clearPreviews lifecycle', () => {
  it('reset() clears editing + preview + merge + error state', async () => {
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    const fa = createFileActions(deps)
    mockApi.fileShow.mockResolvedValueOnce({ content: 'plain' })
    await fa.startEdit('a.go')
    await fa.togglePreview('README.md')
    fa.editError = 'leftover'

    fa.reset()
    expect(fa.editingFiles.size).toBe(0)
    expect(fa.editFileContents.size).toBe(0)
    expect(fa.editBusy.size).toBe(0)
    expect(fa.previewContents.size).toBe(0)
    expect(fa.editError).toBe('')
    expect(fa.mergeSides).toBeNull()
    expect(fa.mergingPath).toBeNull()
  })

  it('reset() bumps the preview gen — in-flight preview fetch bounces', async () => {
    const d = deferred<{ content: string }>()
    mockApi.fileShow.mockReturnValueOnce(d.p)
    const fa = createFileActions(deps)

    const p = fa.togglePreview('README.md')
    fa.reset()
    d.resolve({ content: '# late' })
    await p

    expect(fa.previewContents.has('README.md')).toBe(false)
  })

  it('clearPreviews drops open previews and invalidates in-flight fetches', async () => {
    const fa = createFileActions(deps)
    await fa.togglePreview('README.md')
    expect(fa.previewContents.size).toBe(1)

    fa.clearPreviews()
    expect(fa.previewContents.size).toBe(0)
  })

  it('closePreview is per-path: does NOT cancel another file\'s in-flight fetch', async () => {
    const fa = createFileActions(deps)
    await fa.togglePreview('A.md') // open A

    const d = deferred<{ content: string }>()
    mockApi.fileShow.mockReturnValueOnce(d.p)
    const p = fa.togglePreview('B.md') // B in flight
    fa.closePreview('A.md') // closing A must not bump the gen
    d.resolve({ content: '# B' })
    await p

    expect(fa.previewContents.has('A.md')).toBe(false)
    expect(fa.previewContents.get('B.md')).toBe('# B') // B still landed
  })
})

// A divergent target is named by its commit_id, which names that commit even
// once a rewrite outside has hidden it — and jj restore/edit/resolve on a
// hidden commit brings it back as one more copy of the change. Every write
// on such a target carries it as an expectation (targetExpect); the server
// refuses with revision_changed, which App reports (the row is gone).
describe('a divergent target is bound to its commit_id', () => {
  const D = '0123456789ab'
  const bound = { [D]: D }
  beforeEach(() => { liveTarget = target(D, D, { divergent: true }) })

  it('Restore', async () => {
    const fa = createFileActions(deps)
    await fa.discardFile('a.go')
    expect(mockApi.restore).toHaveBeenCalledWith(D, ['a.go'], bound)
  })

  it("Edit's jj edit", async () => {
    const fa = createFileActions(deps)
    await fa.startEdit('a.go')
    expect(mockApi.edit).toHaveBeenCalledWith(D, false, bound)
  })

  it('a conflict resolution, and the SSH fallback that moves @', async () => {
    mockApi.fileShow.mockResolvedValue({ content: conflictContent })
    const fa = createFileActions(deps)
    await fa.quickResolve('a.go', 'ours')
    expect(mockApi.mergeResolve).toHaveBeenLastCalledWith(D, 'a.go', 'OURS', { baseCommitId: D }, bound)

    mockApi.mergeResolve.mockRejectedValue(new Error('merge-resolve requires local mode'))
    await fa.quickResolve('a.go', 'ours')
    expect(mockApi.edit).toHaveBeenCalledWith(D, false, bound)
  })

  // `@` is this copy: its change_id names the other copies too, whose file
  // holds the same bytes, so only the commit keeps a write off the other copy
  // something outside moved `@` to before the log caught up.
  it("Edit's Save on `@` lands on this copy or is refused", async () => {
    liveTarget = target(D, D, { divergent: true, isWorkingCopy: true })
    const fa = createFileActions(deps)
    await fa.startEdit('a.go')
    await fa.saveFile('a.go', 'x')
    expect(mockApi.fileWrite).toHaveBeenCalledWith('a.go', 'x', { expectChangeId: undefined, expectCommitId: D, baseCommitId: D })
  })

  it('a conflict resolution written to `@` lands on this copy or is refused', async () => {
    liveTarget = target(D, D, { divergent: true, isWorkingCopy: true })
    mockApi.fileShow.mockResolvedValue({ content: conflictContent })
    const fa = createFileActions(deps)
    await fa.quickResolve('a.go', 'ours')
    expect(mockApi.fileWrite).toHaveBeenCalledWith('a.go', 'OURS', { expectChangeId: undefined, expectCommitId: D, baseCommitId: D })
  })

  it('a hidden row (divergent false) is not bound: its commit cannot change', async () => {
    liveTarget = target(D, D)
    const fa = createFileActions(deps)
    await fa.discardFile('a.go')
    expect(mockApi.restore).toHaveBeenCalledWith(D, ['a.go'], {})
  })

  it('refused as changed: reported through onRevisionChanged, not the banner', async () => {
    const refused = new ApiError(`${D.slice(0, 8)} changed since you opened it`, 409, 'revision_changed')
    const onRevisionChanged = vi.fn()
    const fa = createFileActions({ ...deps, getOnRevisionChanged: () => onRevisionChanged })
    mockApi.restore.mockRejectedValueOnce(refused)
    await fa.discardFile('a.go')
    mockApi.edit.mockRejectedValueOnce(refused)
    await fa.startEdit('a.go')
    mockApi.fileShow.mockResolvedValue({ content: conflictContent })
    mockApi.mergeResolve.mockRejectedValueOnce(refused)
    await fa.quickResolve('a.go', 'ours')
    expect(onRevisionChanged).toHaveBeenCalledTimes(3)
    expect(onRevisionChanged).toHaveBeenCalledWith(refused)
    expect(fa.editError).toBe('')
    expect(fa.editingFiles.has('a.go')).toBe(false)
  })

  it('refused while the 3-pane merge holds a result: the banner says so, nothing goes to App', async () => {
    // The diff is held on the revision while the merge buffer is unsaved, so
    // the banner stays visible; App's reload would only call the edits kept.
    const onRevisionChanged = vi.fn()
    const fa = createFileActions({ ...deps, getOnRevisionChanged: () => onRevisionChanged })
    mockApi.fileShow.mockResolvedValue({ content: conflictContent })
    await fa.startMerge('a.go')
    expect(fa.mergingPath).toBe('a.go')
    mockApi.mergeResolve.mockRejectedValueOnce(new ApiError(`${D.slice(0, 8)} changed since you opened it`, 409, 'revision_changed'))
    expect(await fa.saveMerge('mine')).toBe(false)
    expect(onRevisionChanged).not.toHaveBeenCalled()
    expect(fa.editError).toContain('Saving again would be refused')
    expect(fa.mergingPath).toBe('a.go')
  })

  it('refused with no host hook (test mounts): the banner shows it', async () => {
    mockApi.restore.mockRejectedValueOnce(new ApiError('changed since you opened it', 409, 'revision_changed'))
    const fa = createFileActions(deps)
    await fa.discardFile('a.go')
    expect(fa.editError).toBe('Discard failed: changed since you opened it')
  })
})

// The panel destroyed while an action was out (a tab switch remounts App, and
// DiffPanel with it): its banner went with it, and its target is a dead prop.
describe('an action that lands after the panel is gone', () => {
  let gone = false
  const left: Message[] = []
  const goneDeps: FileActionsDeps = { ...deps, isGone: () => gone, leftBehind: m => left.push(m) }
  beforeEach(() => { gone = false; left.length = 0 })

  it('a failed save reports through leftBehind, naming the file', async () => {
    const d = deferred<{ output: string }>()
    mockApi.fileWrite.mockReturnValueOnce(d.p)
    const fa = createFileActions(goneDeps)
    const saving = fa.saveFile('a.ts', 'text')
    gone = true
    d.reject(new ApiError('wc moved', 409, 'wc_moved'))
    await saving
    // No "your text is still here": the editor went with the panel.
    expect(left).toEqual([{ kind: 'error', text: 'Save a.ts failed: wc moved' }])
    expect(fa.editError).toBe('')
  })

  it('a save without an answer: may be done, and no text left to save again', async () => {
    const d = deferred<{ output: string }>()
    mockApi.fileWrite.mockReturnValueOnce(d.p)
    const fa = createFileActions(goneDeps)
    const saving = fa.saveFile('a.ts', 'text')
    gone = true
    d.reject(new ApiError('No answer — the operation may have completed (check the log)', 0, 'answer_cut'))
    await saving
    expect(left).toEqual([{ kind: 'warning', text: 'Save a.ts: No answer — the operation may have completed (check the log).' }])
  })

  it('a save that lands runs no step for the dead target', async () => {
    const d = deferred<{ output: string }>()
    mockApi.fileWrite.mockReturnValueOnce(d.p)
    onFileSaved = vi.fn()
    const read = vi.fn(() => liveTarget)
    const fa = createFileActions({ ...goneDeps, getDiffTarget: read })
    const saving = fa.saveFile('a.ts', 'text')
    gone = true
    const reads = read.mock.calls.length
    d.resolve({ output: '' })
    await saving
    expect(read).toHaveBeenCalledTimes(reads)
    expect(onFileSaved).not.toHaveBeenCalled()
    // The user agreed to drop the editor's text when they left: say it landed.
    expect(left).toEqual([{ kind: 'success', text: 'Saved a.ts' }])
  })

  // Edit on a revision other than @ moves @ there first, for the editor it opens.
  it('says @ moved when the editor it was moved for is gone', async () => {
    const d = deferred<{ output: string }>()
    mockApi.edit.mockReturnValueOnce(d.p)
    const fa = createFileActions(goneDeps)
    const editing = fa.startEdit('a.ts')
    await reached(mockApi.edit)
    gone = true
    d.resolve({ output: '' })
    await editing
    expect(left).toEqual([{ kind: 'warning', text: 'Working copy moved to ch-A to edit a.ts, but its editor closed before it opened.' }])
    expect(fa.editingFiles.size).toBe(0)
  })

  it('a failed discard reports through leftBehind', async () => {
    const d = deferred<{ output: string }>()
    mockApi.restore.mockReturnValueOnce(d.p)
    const fa = createFileActions(goneDeps)
    const discarding = fa.discardFile('a.ts')
    gone = true
    d.reject(new Error('boom'))
    await discarding
    expect(left).toEqual([{ kind: 'error', text: 'Discard a.ts failed: boom' }])
  })

  it('a discard that lands says so', async () => {
    const d = deferred<{ output: string }>()
    mockApi.restore.mockReturnValueOnce(d.p)
    const fa = createFileActions(goneDeps)
    const discarding = fa.discardFile('a.ts')
    gone = true
    d.resolve({ output: '' })
    await discarding
    expect(left).toEqual([{ kind: 'success', text: 'Discarded the changes to a.ts' }])
  })
})

// Ours/Theirs and the 3-pane Save are writes the user asked for: leaving the
// panel (another tab, or Branches in the same tab) must not drop them. Each
// goes on bound to the revision it was started on (the live target is dead, or
// after a view change another revision: ch-B here, which must never be read or
// written) and reports what happened. Only opening an editor stops.
describe('a resolution whose panel goes while it runs', () => {
  let gone = false
  const left: Message[] = []
  let reads = 0
  const goneDeps: FileActionsDeps = {
    ...deps,
    // A dead panel's target must not be read: count reads made once gone.
    getDiffTarget: () => { if (gone) reads++; return liveTarget },
    isGone: () => gone,
    leftBehind: m => left.push(m),
  }
  const leave = () => { gone = true; liveTarget = target('co-B', 'ch-B') }
  beforeEach(() => {
    gone = false; left.length = 0; reads = 0
    mockApi.fileShow.mockResolvedValue({ content: conflictContent })
    onFileSaved = vi.fn()
  })
  const held = () => {
    const d = deferred<{ content: string }>()
    mockApi.fileShow.mockReturnValueOnce(d.p)
    return d
  }

  // The check after the read in fetchFileForEdit.
  it('Ours/Theirs, the panel gone during the read: resolves the revision clicked, says so', async () => {
    const d = held()
    const fa = createFileActions(goneDeps)
    const resolving = fa.quickResolve('a.go', 'theirs')
    leave()
    d.resolve({ content: conflictContent })
    await resolving
    expect(mockApi.mergeResolve).toHaveBeenCalledWith('ch-A', 'a.go', 'THEIRS', { baseCommitId: 'co-A' }, {})
    expect(left).toEqual([{ kind: 'success', text: 'Resolved a.go' }])
    expect(onFileSaved).not.toHaveBeenCalled() // its reload is for a panel no one sees
    expect(reads).toBe(0)
  })

  it('Ours/Theirs at @, the panel gone during the read: writes the working copy', async () => {
    liveTarget = target('co-A', 'ch-A', { isWorkingCopy: true })
    const d = held()
    const fa = createFileActions(goneDeps)
    const resolving = fa.quickResolve('a.go', 'ours')
    leave()
    d.resolve({ content: conflictContent })
    await resolving
    expect(mockApi.fileWrite).toHaveBeenCalledWith('a.go', 'OURS', { expectChangeId: 'ch-A', baseCommitId: 'co-A' })
    expect(left).toEqual([{ kind: 'success', text: 'Resolved a.go' }])
  })

  // isStale in writeResolution: the SSH fallback's jj edit.
  it('Ours/Theirs over SSH, the panel gone before the fallback: moves @ as asked, and says so', async () => {
    const d = deferred<never>()
    mockApi.mergeResolve.mockReturnValueOnce(d.p)
    const fa = createFileActions(goneDeps)
    const resolving = fa.quickResolve('a.go', 'ours')
    await flush()
    leave()
    d.reject(new Error('merge-resolve requires local mode'))
    await resolving
    expect(mockApi.edit).toHaveBeenCalledWith('ch-A', false, {})
    expect(mockApi.fileWrite).toHaveBeenCalledWith('a.go', 'OURS', { expectChangeId: 'ch-A', baseCommitId: 'co-A' })
    expect(left).toEqual([{ kind: 'warning', text: 'Resolved a.go; working copy moved to ch-A (remote mode).' }])
    expect(reads).toBe(0)
  })

  it('3-pane Save over SSH, the panel gone before the fallback: saves the typed result', async () => {
    const fa = createFileActions(goneDeps)
    await fa.startMerge('a.go')
    const d = deferred<never>()
    mockApi.mergeResolve.mockReturnValueOnce(d.p)
    const saving = fa.saveMerge('typed by hand')
    await flush()
    leave()
    d.reject(new Error('merge-resolve requires local mode'))
    expect(await saving).toBe(false) // nothing on screen to close
    expect(mockApi.edit).toHaveBeenCalledWith('ch-A', false, {})
    expect(mockApi.fileWrite).toHaveBeenCalledWith('a.go', 'typed by hand', { expectChangeId: 'ch-A', baseCommitId: 'co-A' })
    expect(left).toEqual([{ kind: 'warning', text: 'Resolved a.go; working copy moved to ch-A (remote mode).' }])
  })

  it('a failure is reported, naming the file', async () => {
    const d = held()
    mockApi.mergeResolve.mockRejectedValueOnce(new Error('jj said no'))
    const fa = createFileActions(goneDeps)
    const resolving = fa.quickResolve('a.go', 'ours')
    leave()
    d.resolve({ content: conflictContent })
    await resolving
    expect(left).toEqual([{ kind: 'error', text: 'Resolve a.go failed: jj said no' }])
  })

  it('blocked by another operation after the read: says it was not resolved', async () => {
    const d = held()
    lock = async () => undefined
    const fa = createFileActions(goneDeps)
    const resolving = fa.quickResolve('a.go', 'ours')
    leave()
    d.resolve({ content: conflictContent })
    await resolving
    expect(mockApi.mergeResolve).not.toHaveBeenCalled()
    expect(left).toEqual([{ kind: 'warning', text: 'a.go was not resolved: another operation was running. Resolve it again.' }])
  })

  it('a conflict only the editor can resolve: no @ move, says it was not resolved', async () => {
    const d = held()
    const fa = createFileActions(goneDeps)
    const resolving = fa.quickResolve('a.go', 'ours')
    leave()
    d.resolve({ content: '<<<<<<< ours\nA\n=======\nB\n>>>>>>> theirs\n' })
    await resolving
    expect(mockApi.edit).not.toHaveBeenCalled()
    expect(mockApi.fileWrite).not.toHaveBeenCalled()
    expect(left).toEqual([{ kind: 'warning', text: 'a.go was not resolved: it needs the editor. Open it again to resolve it.' }])
    expect(reads).toBe(0)
  })

  it('an editor stops: Edit moves no @, Merge opens nothing', async () => {
    const fa = createFileActions(goneDeps)
    for (const open of [() => fa.startEdit('a.go'), () => fa.startMerge('a.go')]) {
      const d = held()
      const opening = open()
      leave()
      d.resolve({ content: conflictContent })
      await opening
      gone = false
    }
    expect(mockApi.edit).not.toHaveBeenCalled()
    expect(fa.editingFiles.size).toBe(0)
    expect(fa.mergingPath).toBeNull()
    expect(left).toEqual([])
  })

  // Unchanged: j/k to another revision while the panel stays up drops it, as before.
  it('the panel still up on another revision: dropped, as before', async () => {
    const d = held()
    const fa = createFileActions(goneDeps)
    const resolving = fa.quickResolve('a.go', 'ours')
    liveTarget = target('co-B', 'ch-B')
    d.resolve({ content: conflictContent })
    await resolving
    expect(mockApi.mergeResolve).not.toHaveBeenCalled()
    expect(left).toEqual([])
  })
})
