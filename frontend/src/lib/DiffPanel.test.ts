import { describe, it, expect, vi, beforeEach, afterEach, type Mock } from 'vitest'
import { render, fireEvent } from '@testing-library/svelte'
import { SvelteSet } from 'svelte/reactivity'

// Mock api before importing DiffPanel — createAnnotationStore captures api.*
// at module eval time. importOriginal preserves pure helpers (diffTargetKey).
vi.mock('./api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('./api')>()
  return {
    ...actual,
    api: {
      ...actual.api,
      edit: vi.fn(),
      files: vi.fn(async () => { throw new Error('not mocked') }),
      fileShow: vi.fn(),
      fileWrite: vi.fn(),
      mergeResolve: vi.fn(),
      resolveSide: vi.fn(),
      restore: vi.fn(),
      diff: vi.fn(),
      // Namespaced annotation client — mirrors the real api.annotations shape.
      annotations: {
        list: vi.fn().mockResolvedValue([]),
        save: vi.fn(),
        remove: vi.fn(),
        clear: vi.fn(),
      },
      diffRange: vi.fn().mockResolvedValue({ diff: '' }),
      fileHistory: vi.fn().mockResolvedValue([]),
    },
  }
})

import DiffPanel from './DiffPanel.svelte'
import { EditorView } from '@codemirror/view'
import { createUnsaved, UNSAVED_KEY } from './unsaved'
import { api, diffTargetKey, type DiffTarget, type FileChange } from './api'
import { clearDiffCaches, derivedCache } from './diff-cache'
import { createCommentVisibility } from './comment-visibility.svelte'
import { waitFor } from '../testutil/wait-for'
import { cssRule } from '../testutil/css-rule'

const mockEdit = api.edit as Mock
const mockFileShow = api.fileShow as Mock

// settle: two macrotasks — covers loader.svelte.ts's setTimeout(0) deferred
// loading-flag write AND the subsequent microtask flush.
const settle = async () => { await new Promise(r => setTimeout(r, 0)); await new Promise(r => setTimeout(r, 0)) }

function target(commitId: string, changeId: string, overrides: Partial<Extract<DiffTarget, { kind: 'single' }>> = {}): DiffTarget {
  return { kind: 'single', commitId, changeId, isWorkingCopy: false, immutable: false, ...overrides }
}

function mkFile(path: string, overrides: Partial<FileChange> = {}): FileChange {
  return { type: 'M', path, additions: 1, deletions: 0, conflict: false, conflict_sides: 0, ...overrides }
}

// Minimal unified diff — one file, one line added. parseDiffContent produces
// a DiffFile with one hunk → DiffFileView renders → Edit button appears.
const tinyDiff = (path: string) =>
  `diff --git a/${path} b/${path}\n--- a/${path}\n+++ b/${path}\n@@ -0,0 +1 @@\n+x\n`

function props(overrides: Record<string, unknown> = {}) {
  // diffContentKey is a required prop. Default it to match diffTarget
  // ("content has caught up") so fixtures that don't exercise the
  // content/target mismatch keep working; tests that do exercise it pass
  // diffContentKey explicitly and the override below wins.
  const diffTarget = ('diffTarget' in overrides
    ? overrides.diffTarget
    : target('co-A', 'ch-A')) as DiffTarget | undefined
  return {
    diffContent: tinyDiff('a.go'),
    changedFiles: [mkFile('a.go')],
    diffTarget,
    diffContentKey: diffTarget ? diffTargetKey(diffTarget) : '',
    diffLoading: false,
    splitView: false,
    vis: createCommentVisibility(),
    fileSelectionMode: false as const,
    selectedFiles: new SvelteSet<string>(),
    ontogglefile: vi.fn(),
    ...overrides,
  }
}

beforeEach(() => {
  vi.clearAllMocks()
  // Module-scoped caches survive test unmounts (that's the point of them).
  // Without this, tests leak collapse/derived state into each other.
  clearDiffCaches()
})

// --- Helper queries via DiffFileView DOM ---
// editing=true → Save/Cancel buttons render; editing=false + onedit → Edit button.
// These are the only externally observable signals for the edit state (it lives
// inside DiffPanel's file-actions factory, not on the component).
function headerBtn(c: HTMLElement, ...labels: string[]) {
  return [...c.querySelectorAll('.diff-file-header .btn')]
    .find(b => labels.includes(b.textContent ?? '')) as HTMLButtonElement | undefined
}
const editBtn = (c: HTMLElement) => headerBtn(c, 'Edit')
const previewBtn = (c: HTMLElement) => headerBtn(c, 'Preview', 'Source')
function saveBtn(c: HTMLElement) {
  return c.querySelector('.diff-file-header .btn-primary') as HTMLButtonElement | null
}

describe('DiffPanel', () => {
  describe('startEdit race guard — file-actions.svelte.ts post-await identity guards', () => {
    it('navigation during api.edit await → editor does NOT appear', async () => {
      let resolveEdit!: () => void
      mockEdit.mockReturnValue(new Promise<void>(r => { resolveEdit = r }))
      mockFileShow.mockResolvedValue({ content: 'stale file body' })

      const { container, rerender } = render(DiffPanel, { props: props() })
      await settle()

      // Click Edit → startEdit captures revId='ch-A', suspends at api.edit.
      const btn = editBtn(container)
      expect(btn).toBeDefined()
      await fireEvent.click(btn!)
      await vi.waitFor(() => expect(mockEdit).toHaveBeenCalledWith('ch-A', false, {})) // content is read first

      // User navigates to B while edit is pending.
      await rerender(props({
        diffTarget: target('co-B', 'ch-B'),
        diffContent: tinyDiff('a.go'),
      }))
      await settle()

      // A's api.edit resolves; the post-await guard compares live diffTarget.changeId
      // ('ch-B') against captured revId ('ch-A') → bails.
      resolveEdit()
      await settle()

      expect(saveBtn(container)).toBeNull() // editor never opened
    })

    it('navigation during api.fileShow await → stale content NOT written', async () => {
      mockEdit.mockResolvedValue({ output: '' })
      let resolveShow!: (v: { content: string }) => void
      mockFileShow.mockReturnValue(new Promise(r => { resolveShow = r }))

      const { container, rerender } = render(DiffPanel, { props: props() })
      await settle()

      await fireEvent.click(editBtn(container)!)
      await settle() // api.edit resolves, fileShow fires, suspends

      // Read by commit_id (issue #16) — fileShow caches by the id it's given;
      // change_id survives rewrites so it must never be a fileShow cache key.
      expect(mockFileShow).toHaveBeenCalledWith('co-A', 'a.go')

      // Navigate away BEFORE fileShow resolves.
      await rerender(props({
        diffTarget: target('co-B', 'ch-B'),
        diffContent: tinyDiff('a.go'),
      }))
      await settle()

      // Stale fileShow resolves — the post-await guard bails, editFileContents NOT set.
      resolveShow({ content: 'stale' })
      await settle()

      expect(saveBtn(container)).toBeNull()
    })

    it('no navigation → editor opens normally (happy path)', async () => {
      mockEdit.mockResolvedValue({ output: '' })
      mockFileShow.mockResolvedValue({ content: 'file body' })

      const { container } = render(DiffPanel, { props: props() })
      await settle()

      await fireEvent.click(editBtn(container)!)
      await settle()

      expect(saveBtn(container)).not.toBeNull() // editing=true → Save renders
    })
  })

  // `jj restore`, `jj edit` and `jj resolve` on a hidden commit bring it back
  // as one more copy of the change (jj 0.40 and 0.48): a hidden row is
  // read-only, as an immutable one is.
  it.each([false, true])('a hidden row offers no Edit, Discard or resolution (conflicted: %s)', async (conflict) => {
    const files = [mkFile('a.go', conflict ? { conflict: true, conflict_sides: 2 } : {})]
    const { container, rerender } = render(DiffPanel, { props: props({ changedFiles: files }) })
    await settle()
    const labels = () => [...container.querySelectorAll('.diff-file-header button')].map(b => b.textContent?.trim())
    const writes = conflict ? ['◀ Ours', 'Theirs ▶', '⧉ Merge'] : ['Edit', 'Discard']
    expect(labels()).toEqual(expect.arrayContaining(writes))
    await rerender(props({ changedFiles: files, diffTarget: target('co-H', 'co-H', { hidden: true }) }))
    await settle()
    for (const w of writes) expect(labels()).not.toContain(w)
  })

  // In the scrolling part it went out of sight with the first file, and a refused
  // save further down looked like one that worked.
  it('a failed save is said outside the part that scrolls, and goes with a save that works', async () => {
    mockFileShow.mockResolvedValue({ content: 'x\n' })
    const mockFileWrite = api.fileWrite as Mock
    mockFileWrite.mockRejectedValueOnce(new Error('disk full')).mockResolvedValue({ output: '' })
    const { container } = render(DiffPanel, { props: props({ diffTarget: target('co-A', 'ch-A', { isWorkingCopy: true }) }) })
    const banner = () => container.querySelector('.edit-error-banner')
    await settle()
    await fireEvent.click(editBtn(container)!)
    await waitFor(() => container.querySelector('.cm-editor') !== null && !saveBtn(container)!.disabled)
    await fireEvent.click(saveBtn(container)!)
    await waitFor(() => banner() !== null)

    expect(banner()!.getAttribute('role')).toBe('alert')
    expect(banner()!.closest('.panel-content')).toBeNull()
    expect(banner()!.nextElementSibling!.matches('.panel-content')).toBe(true) // above it: the sticky header holds Save
    expect(banner()!.textContent).toContain('Save a.go failed: disk full')
    // A long one wraps and scrolls by itself, leaving the file most of the panel.
    expect(cssRule('src/lib/DiffPanel.svelte', '.edit-error-banner')).toMatch(/max-height/)
    expect(cssRule('src/lib/DiffPanel.svelte', '.edit-error-text')).toMatch(/overflow-y:\s*auto;\s*overflow-wrap:\s*anywhere/)

    await fireEvent.click(saveBtn(container)!)
    await waitFor(() => container.querySelector('.cm-editor') === null)
    expect(mockFileWrite).toHaveBeenCalledTimes(2)
    expect(banner()).toBeNull()
  })

  // Discard, which doesn't ask, comes to lie where the first click was: the files move up
  // when the message goes or a file does, and it takes the place of the editor's Cancel.
  describe('a double click whose first click moves the files', () => {
    const mockRestore = api.restore as Mock
    const discardBtn = (c: HTMLElement, path: string) =>
      [...c.querySelectorAll(`[data-file-path="${path}"] .diff-file-header .btn`)].find(b => b.textContent === 'Discard')!
    let clock = 0 // 200 ms from click to click
    const click = (el: Element, detail = 1, x = 900, after = 200) => {
      const e = new MouseEvent('click', { bubbles: true, cancelable: true, detail, clientX: x, clientY: 200 })
      Object.defineProperty(e, 'timeStamp', { value: clock += after })
      return fireEvent(el, e)
    }
    const dismiss = (c: HTMLElement) => c.querySelector('.edit-error-dismiss')!
    async function refused() {
      mockRestore.mockReset().mockResolvedValue({ output: '' })
      mockFileShow.mockResolvedValue({ content: 'x', lossy: true }) // Edit is refused
      const { container } = render(DiffPanel, { props: props({
        diffTarget: target('co-A', 'ch-A', { isWorkingCopy: true }), diffContent: tinyDiff('a.go') + tinyDiff('b.go'), changedFiles: [mkFile('a.go'), mkFile('b.go')],
      }) })
      await settle()
      await fireEvent.click(editBtn(container)!)
      await waitFor(() => container.querySelector('.edit-error-banner') !== null)
      return container
    }

    it.each([[2, 903, 200], [1, 900, 200], [1, 920, 200], [1, 900, 900]])('on its ×: nothing beneath is pressed (click count %i, at %i, after %i ms), nor by the next', async (detail, x, after) => {
      const c = await refused()
      await click(dismiss(c))
      expect(c.querySelector('.edit-error-banner')).toBeNull()
      await click(discardBtn(c, 'a.go'), detail, x, after)
      await click(discardBtn(c, 'a.go'), detail, x, after)
      expect(mockRestore).not.toHaveBeenCalled()
    })

    it.each([200, 900])("on the editor's Cancel: the file isn't discarded (after %i ms), and is once that is asked for", async after => {
      mockRestore.mockReset().mockResolvedValue({ output: '' })
      mockFileShow.mockResolvedValue({ content: 'x\n' })
      const { container: c } = render(DiffPanel, { props: props({ diffTarget: target('co-A', 'ch-A', { isWorkingCopy: true }) }) })
      await settle()
      await click(editBtn(c)!, 1, 700)
      await waitFor(() => c.querySelector('.cm-editor') !== null && !saveBtn(c)!.disabled)
      await click(headerBtn(c, 'Cancel')!)
      expect(c.querySelector('.cm-editor')).toBeNull()
      await click(discardBtn(c, 'a.go'), 1, 900, after)
      expect(mockRestore).not.toHaveBeenCalled()
      await click(discardBtn(c, 'a.go'), 1, 900, 1000)
      expect(mockRestore).toHaveBeenCalledTimes(1)
    })

    it.each([200, 900])("on a file's Discard, with no message: the next file's isn't pressed (after %i ms)", async after => {
      mockRestore.mockReset().mockResolvedValue({ output: '' })
      const { container: c, rerender } = render(DiffPanel, { props: props({ diffContent: tinyDiff('a.go') + tinyDiff('b.go'), changedFiles: [mkFile('a.go'), mkFile('b.go')] }) })
      await settle()
      await click(discardBtn(c, 'a.go'))
      await rerender(props({ diffTarget: target('co-B', 'ch-A'), diffContent: tinyDiff('b.go'), changedFiles: [mkFile('b.go')] }))
      await settle()
      expect(c.querySelector('[data-file-path="a.go"]')).toBeNull()
      await click(discardBtn(c, 'b.go'), 1, 900, after)
      expect(mockRestore.mock.calls.map(a => a[1])).toEqual([['a.go']])
    })

    it('on a button outside the panel that goes with its layer (a drawer, a menu): nothing beneath is pressed', async () => {
      const c = await refused()
      const close = document.body.appendChild(document.createElement('button'))
      await click(close)
      close.remove()
      await click(discardBtn(c, 'a.go'))
      expect(mockRestore).not.toHaveBeenCalled()
    })

    it("on a file's Discard: the next file's isn't pressed", async () => {
      const c = await refused()
      await click(discardBtn(c, 'a.go'))
      expect(c.querySelector('.edit-error-banner')).toBeNull()
      await click(discardBtn(c, 'b.go'), 2)
      await settle()
      expect(mockRestore.mock.calls.map(a => a[1])).toEqual([['a.go']])
    })

    it.each([['the pointer elsewhere', 1, 800, 200], ['the keyboard', 0, 900, 200], ['a pause', 1, 900, 1000]])('Discard still works right after it, with %s', async (_name, detail, x, after) => {
      const c = await refused()
      await click(dismiss(c))
      await click(discardBtn(c, 'a.go'), detail, x, after)
      expect(mockRestore).toHaveBeenCalledTimes(1)
    })

    it('Save, pressed again where it is, saves again', async () => {
      const c = await refused()
      mockFileShow.mockResolvedValue({ content: 'x\n' })
      const write = (api.fileWrite as Mock).mockReset().mockRejectedValue(new Error('disk full'))
      await click(editBtn(c)!, 1, 700)
      await waitFor(() => c.querySelector('.cm-editor') !== null && !saveBtn(c)!.disabled)
      for (const n of [1, 2, 3]) {
        await click(saveBtn(c)!)
        await waitFor(() => c.querySelector('.edit-error-banner') !== null && !saveBtn(c)!.disabled)
        expect(write).toHaveBeenCalledTimes(n)
      }
    })
  })

  describe('discardFile busy-guard — file-actions.svelte.ts editBusy hold', () => {
    // The race documented at discardFile in file-actions.svelte.ts: startEdit
    // releases the mutation lock after api.edit resolves, then awaits fileShow
    // holding only editBusy. A Discard click during that window must no-op —
    // otherwise restore succeeds, then the resumed fileShow writes pre-discard
    // content.
    it('Discard while startEdit has editBusy → no-op (restore NOT called)', async () => {
      mockEdit.mockResolvedValue({ output: '' })
      let resolveShow!: (v: { content: string }) => void
      mockFileShow.mockReturnValue(new Promise(r => { resolveShow = r }))
      const mockRestore = api.restore as Mock

      const { container } = render(DiffPanel, { props: props() })
      await settle()

      // Start edit → api.edit resolves immediately, now suspended in fileShow.
      // editBusy.has('a.go') is true for the rest of this test until resolve.
      await fireEvent.click(editBtn(container)!)
      await settle()

      expect(mockFileShow).toHaveBeenCalled()

      // Click Discard while editBusy is held → the editBusy guard bails.
      const discard = headerBtn(container, 'Discard')
      expect(discard).toBeDefined()
      await fireEvent.click(discard!)
      await settle()

      expect(mockRestore).not.toHaveBeenCalled()

      resolveShow({ content: 'body' })
      await settle()
    })

    // Regression: onjjmutation=withMutation holds mutating=true through
    // res.json(), so the log op-sync's auto-refresh defers until the gate
    // clears. Explicit onfilesaved is the IMMEDIATE refresh path (the
    // op-sync's attempted-op-id dedup skips the deferred pass). Same
    // mechanism saveFile/saveMerge use.
    it('successful discard → onfilesaved called (explicit refresh)', async () => {
      const mockRestore = api.restore as Mock
      mockRestore.mockResolvedValue({ warnings: '' })
      const onfilesaved = vi.fn().mockResolvedValue(undefined)

      const { container } = render(DiffPanel, { props: props({ onfilesaved }) })
      await settle()

      await fireEvent.click(headerBtn(container, 'Discard')!)
      await settle()

      expect(mockRestore).toHaveBeenCalledWith('ch-A', ['a.go'], {})
      expect(onfilesaved).toHaveBeenCalledOnce()
    })

    it('navigation during discard await → onfilesaved NOT called', async () => {
      const mockRestore = api.restore as Mock
      let resolveRestore!: (v: unknown) => void
      mockRestore.mockReturnValue(new Promise(r => { resolveRestore = r }))
      const onfilesaved = vi.fn().mockResolvedValue(undefined)

      const { container, rerender } = render(DiffPanel, { props: props({ onfilesaved }) })
      await settle()

      await fireEvent.click(headerBtn(container, 'Discard')!)

      // Navigate away while restore is pending
      await rerender(props({ diffTarget: target('co-B', 'ch-B'), onfilesaved }))
      await settle()

      resolveRestore({ warnings: '' })
      await settle()

      // Identity guard: diffTarget.changeId (ch-B) !== captured revId (ch-A)
      expect(onfilesaved).not.toHaveBeenCalled()
    })
  })

  describe('reset effect — DiffPanel nav-identity reset', () => {
    it('navigation clears editing state', async () => {
      mockEdit.mockResolvedValue({ output: '' })
      mockFileShow.mockResolvedValue({ content: 'body' })

      const { container, rerender } = render(DiffPanel, { props: props() })
      await settle()

      await fireEvent.click(editBtn(container)!)
      await settle()
      expect(saveBtn(container)).not.toBeNull() // editing=true

      // Navigate → reset effect clears editingFiles.
      await rerender(props({
        diffTarget: target('co-B', 'ch-B'),
        diffContent: tinyDiff('a.go'),
      }))
      await settle()

      expect(saveBtn(container)).toBeNull()
      expect(editBtn(container)).toBeDefined() // back to Edit button
    })

    it('search survives navigation (searchOpen stays, query clears)', async () => {
      const { container, component, rerender } = render(DiffPanel, { props: props() })
      await settle()

      // openSearch is exported for bind:this; testing-library's `component`
      // is the instance. Calling directly matches App.svelte:1076.
      component.openSearch()
      await settle()

      const input = container.querySelector('.search-input') as HTMLInputElement
      expect(input).toBeInTheDocument()
      await fireEvent.input(input, { target: { value: 'foo' } })
      expect(input.value).toBe('foo')

      // Navigate. Reset effect at :562 does:
      //   if (searchOpen) { searchQuery = ''; currentMatchIdx = 0 }
      // — does NOT set searchOpen = false. Bar stays visible so user can
      // re-type for the new revision without re-opening. A factory `close()`
      // would have changed this behavior.
      await rerender(props({
        diffTarget: target('co-B', 'ch-B'),
        diffContent: tinyDiff('a.go'),
      }))
      await settle()

      const inputAfter = container.querySelector('.search-input') as HTMLInputElement
      expect(inputAfter).toBeInTheDocument() // bar still open
      expect(inputAfter.value).toBe('') // query cleared
    })

    it('highlights apply on post-lag parsedDiff update when cacheKey already advanced', async () => {
      // Root cause: activeRevisionId updates sync at nav; diff.value (→
      // diffContent → parsedDiff) lags the async fetch. Pre-fix the $effect
      // would fire with STALE parsedDiff under the NEW cacheKey, writeMemo
      // poisoning derivedCache[newCacheKey] with stale-file entries. When
      // fresh parsedDiff later arrived, tryRestore hit the poisoned memo
      // (non-empty → looks like a hit), skipped the real run, and the new
      // file rendered without tok-* spans until a manual update() call
      // (context-expand) seeded them. Go/zig symptom in the wild, nothing
      // language-specific.
      //
      // Scenario needs TWO files in the outgoing rev → ONE file in the new
      // rev so single-file-delta (:835) doesn't mask the bug via update().
      const twoFile = tinyDiff('a.go') + tinyDiff('b.go')
      // Real Go keywords → tok-keyword spans if highlighting runs.
      const newGo = (path: string) =>
        `diff --git a/${path} b/${path}\n--- a/${path}\n+++ b/${path}\n` +
        `@@ -0,0 +1,2 @@\n+package foo\n+var x int\n`

      const { container, rerender } = render(DiffPanel, {
        props: props({
          diffContent: twoFile,
          changedFiles: [mkFile('a.go'), mkFile('b.go')],
          diffTarget: target('co-A', 'ch-A'),
          diffContentKey: 'co-A',
        }),
      })
      await settle()

      // Nav to B: cacheKey flips sync, diffContent still lags. diffPending=true
      // AND diffContentKey='co-A' both signal the mismatch — either would
      // suffice here. (The isRefresh sibling test below exercises the gap
      // where only diffContentKey is load-bearing.)
      await rerender(props({
        diffContent: twoFile, // stale
        changedFiles: [mkFile('a.go'), mkFile('b.go')],
        diffTarget: target('co-B', 'ch-B'),
        diffContentKey: 'co-A',
        diffPending: true,
      }))
      await settle()

      // Diff arrives: parsedDiff now has c.go (not in stale files → single-
      // file-delta misses, full-run path).
      await rerender(props({
        diffContent: newGo('c.go'),
        changedFiles: [mkFile('c.go')],
        diffTarget: target('co-B', 'ch-B'),
        diffContentKey: 'co-B',
        diffPending: false,
      }))
      await settle()

      // Post-fix: run executed for c.go → tok-keyword on "package" / "var".
      // Pre-fix: tryRestore hit poisoned memo → c.go absent from byFile →
      // DiffFileView falls through to plain render (no .highlighted class).
      const cFile = container.querySelector('[data-file-path="c.go"]')
      expect(cFile).not.toBeNull()
      expect(cFile!.querySelector('.diff-line.highlighted')).not.toBeNull()
    })

    it('highlights apply on same-change snapshot refresh (isRefresh path, diffPending stays false)', async () => {
      // The isRefresh branch in revision-navigator.svelte.ts:111-117 deliberately
      // skips `diffPending=true` to keep stale-while-revalidate content visible.
      // But commit_id (= activeRevisionId in single-rev mode) still advances,
      // opening the same memo-poisoning gap. Covered by contentMatchesTarget
      // (diffContentKey === activeRevisionId), not by diffPending alone.
      //
      // 2-file outgoing → 1-file incoming so single-file-delta doesn't mask it.
      const twoFile = tinyDiff('a.go') + tinyDiff('b.go')
      const newGo = (path: string) =>
        `diff --git a/${path} b/${path}\n--- a/${path}\n+++ b/${path}\n` +
        `@@ -0,0 +1,2 @@\n+package foo\n+var x int\n`

      const { container, rerender } = render(DiffPanel, {
        props: props({
          diffContent: twoFile,
          changedFiles: [mkFile('a.go'), mkFile('b.go')],
          diffTarget: target('co-A1', 'ch-A'),
          diffContentKey: 'co-A1',
        }),
      })
      await settle()

      // Snapshot → new commit_id, SAME change_id → isRefresh=true in the nav,
      // diffPending stays false. activeRevisionId advances, diffContentKey
      // trails until diff.load resolves.
      await rerender(props({
        diffContent: twoFile, // stale
        changedFiles: [mkFile('a.go'), mkFile('b.go')],
        diffTarget: target('co-A2', 'ch-A'),
        diffContentKey: 'co-A1', // still the old key
        diffPending: false,
      }))
      await settle()

      // Fresh diff arrives at new commit_id. contentMatchesTarget goes true.
      await rerender(props({
        diffContent: newGo('c.go'),
        changedFiles: [mkFile('c.go')],
        diffTarget: target('co-A2', 'ch-A'),
        diffContentKey: 'co-A2',
        diffPending: false,
      }))
      await settle()

      const cFile = container.querySelector('[data-file-path="c.go"]')
      expect(cFile).not.toBeNull()
      expect(cFile!.querySelector('.diff-line.highlighted')).not.toBeNull()
    })

    it('collapse state saved for outgoing revision, restored on return (change_id-keyed)', async () => {
      // Two files so we have something to collapse.
      const twoDiff = tinyDiff('a.go') + tinyDiff('b.go')
      const propsA = () => props({
        diffContent: twoDiff,
        changedFiles: [mkFile('a.go'), mkFile('b.go')],
        diffTarget: target('co-A', 'ch-A'),
      })
      const propsB = () => props({
        diffContent: tinyDiff('c.go'),
        changedFiles: [mkFile('c.go')],
        diffTarget: target('co-B', 'ch-B'),
      })

      const { container, rerender } = render(DiffPanel, { props: propsA() })
      await settle()

      // Collapse a.go.
      const fileHeader = container.querySelector('[data-file-path="a.go"] .diff-file-header')!
      await fireEvent.click(fileHeader)
      await settle()

      // DiffFileView's collapsed state: hunks are {#if !isCollapsed}-gated.
      // Presence of .diff-line proves expanded; absence proves collapsed.
      const aFile = container.querySelector('[data-file-path="a.go"]')!
      expect(aFile.querySelector('.diff-line')).toBeNull() // collapsed

      // Navigate to B. Reset effect saves {'a.go'} under 'ch-A'.
      await rerender(propsB())
      await settle()

      // Navigate back to A — SAME change_id, DIFFERENT commit_id (rewrite).
      // collapseStateCache is change_id-keyed so the collapse restores.
      await rerender(props({
        diffContent: twoDiff,
        changedFiles: [mkFile('a.go'), mkFile('b.go')],
        diffTarget: target('co-A2', 'ch-A'), // new commit_id, same change_id
      }))
      await settle()

      const aRestored = container.querySelector('[data-file-path="a.go"]')!
      const bRestored = container.querySelector('[data-file-path="b.go"]')!
      expect(aRestored.querySelector('.diff-line')).toBeNull() // still collapsed
      expect(bRestored.querySelector('.diff-line')).not.toBeNull() // still expanded
    })
  })

  describe('conflictFetch — createLoader replaces hand-rolled effect', () => {
    // conflict-only file: in changedFiles with conflict=true but NOT in
    // parsedDiff (empty diffContent → parsedDiff=[]). This is what triggers
    // the fetch. The old 44-line effect had conflictMapRevId + untrack +
    // post-await guard; the loader's gen counter subsumes all of it.
    const conflictProps = (commitId: string) => props({
      diffTarget: target(commitId, 'ch-X'),
      diffContent: '',  // empty → no files in parsedDiff → conflict.go is conflict-only
      changedFiles: [mkFile('conflict.go', { conflict: true, conflict_sides: 2 })],
    })

    it('fetches once per commitId — dedup across fresh diffTarget objects', async () => {
      // The regression this locks in: loadLog → nav.loadDiffAndFiles writes a
      // FRESH diffTarget object (singleTarget() creates new) with the SAME
      // commitId. The $effect fires (prop identity changed), but
      // conflictLoadedFor gates the refetch. Without the gate, every loadLog
      // = one wasted api.fileShow per conflict file.
      mockFileShow.mockResolvedValue({ content: 'conflict body' })

      const { rerender } = render(DiffPanel, { props: conflictProps('co-A') })
      await settle()
      expect(mockFileShow).toHaveBeenCalledTimes(1)
      expect(mockFileShow).toHaveBeenCalledWith('co-A', 'conflict.go')

      // Fresh diffTarget object, SAME commitId — no refetch.
      await rerender(conflictProps('co-A'))
      await settle()
      expect(mockFileShow).toHaveBeenCalledTimes(1)

      // Different commitId — refetch.
      await rerender(conflictProps('co-B'))
      await settle()
      expect(mockFileShow).toHaveBeenCalledTimes(2)
      expect(mockFileShow).toHaveBeenLastCalledWith('co-B', 'conflict.go')
    })

    it('stale resolve after nav does NOT land — loader gen guard', async () => {
      // The M3/M7 bug: hand-rolled version relied on commitId post-await check
      // AND effect-ordering (declared before reset effect → read pre-reset
      // map → same-path skip). Loader gen counter doesn't care about any of
      // that — the SECOND load() call bumped gen, so the first's resolve sees
      // gen mismatch and discards. Effect ordering is irrelevant.
      let resolveA!: (v: { content: string }) => void
      mockFileShow
        .mockReturnValueOnce(new Promise(r => { resolveA = r }))
        .mockResolvedValueOnce({ content: 'B content' })

      const { container, rerender } = render(DiffPanel, { props: conflictProps('co-A') })
      await settle()

      // Navigate A→B while A's fetch is pending.
      await rerender(conflictProps('co-B'))
      await settle()

      // A resolves late. Loader gen discards it — only B's content lands.
      resolveA({ content: 'A content (stale)' })
      await settle()

      // The conflict-only template branch renders conflictFetch.value.get(path).
      // If A's stale resolve landed, we'd see A's content. We should see B's.
      const bodyText = container.textContent ?? ''
      expect(bodyText).toContain('B content')
      expect(bodyText).not.toContain('A content')
    })

    it('renders like any file, minus what needs a diff', async () => {
      mockFileShow.mockResolvedValue({ content: 'one needle\ntwo\n' })
      const { container, component } = render(DiffPanel, { props: props({
        diffTarget: target('co-A', 'ch-X', { isWorkingCopy: true }),
        diffContent: tinyDiff('a.go'),
        changedFiles: [mkFile('a.go'), mkFile('conflict.go', { conflict: true, conflict_sides: 2 })],
        hunkReview: { selected: new Set(), cursor: null, toggle: () => {} },
      }) })
      await settle()
      const el = container.querySelector('[data-file-path="conflict.go"]')!
      expect(el.textContent).toContain('one needle')
      expect(el.querySelector('.hunk-check')).toBeNull()   // no fake hunk to accept
      expect(el.querySelector('.expand-btn')).toBeNull()   // nothing behind it
      const labels = [...el.querySelectorAll('button')].map(b => b.textContent?.trim())
      expect(labels).not.toContain('Edit')
      expect(labels).not.toContain('Discard')
      expect(labels).toContain('◀ Ours')
      component.openSearch()
      await settle()
      const input = container.querySelector('input') as HTMLInputElement
      input.value = 'needle'
      await fireEvent.input(input)
      await settle()
      expect(container.querySelector('[data-file-path="conflict.go"] [data-search-match-current]')).not.toBeNull()
    })

    it('a conflicted file in the diff takes its marker width from the whole file', async () => {
      // jj 0.48: a descendant of a conflicted commit replaces line 38 with a
      // 9-wide lookalike. Its markers, 16 wide for the 12-wide lookalike on
      // line 20, are unchanged and outside the one hunk, whose only `<` run is
      // the new lookalike: read from the hunk alone, that is a conflict.
      const m = (ch: string) => ch.repeat(16)
      const n = (from: number, to: number) => Array.from({ length: to - from + 1 }, (_, i) => `line ${from + i}`)
      const whole = [
        'line 1',
        `${m('<')} conflict 1 of 1`,
        `${m('%')} diff from: srotsmvx 4d7ce075 "base" (parents of rebased revision)`,
        `${m('\\')}        to: lnskwszn ece124e9 "left" (rebase destination)`,
        '-line 2', '+left 2',
        `${m('+')} vyymkmkl 41df57b2 "right" (rebased revision)`,
        'right 2',
        `${m('>')} conflict 1 of 1 ends`,
        ...n(3, 19), '<<<<<<<<<<<<', ...n(21, 37), '<<<<<<<<< sample text', ...n(39, 40), '',
      ].join('\n')
      const diffContent = [
        'diff --git a/f.txt b/f.txt', '--- a/f.txt', '+++ b/f.txt', '@@ -42,6 +42,6 @@ line 35',
        ' line 35', ' line 36', ' line 37', '-line 38', '+<<<<<<<<< sample text', ' line 39', ' line 40', '',
      ].join('\n')
      mockFileShow.mockResolvedValue({ content: whole })
      const { container } = render(DiffPanel, { props: props({
        diffTarget: target('co-A', 'ch-X'),
        diffContent,
        changedFiles: [mkFile('f.txt', { conflict: true, conflict_sides: 2 })],
      }) })
      await settle()
      expect(mockFileShow).toHaveBeenCalledWith('co-A', 'f.txt')
      const el = container.querySelector('[data-file-path="f.txt"]')!
      expect(el.querySelector('.conflict-indicator')?.textContent).toContain('conflicted')
      expect(el.querySelector('.conflict-indicator')?.textContent).not.toContain('1 conflict')
      expect(el.querySelectorAll('.conflict-region-start')).toHaveLength(0)
      const shown = [...el.querySelectorAll('.diff-line')].map(e => e.textContent ?? '')
      expect(shown.some(t => t.includes('<<<<<<<<< sample text'))).toBe(true)
    })

    it('partial failure — allSettled keeps successful entries', async () => {
      mockFileShow
        .mockResolvedValueOnce({ content: 'good file' })
        .mockRejectedValueOnce(new Error('file missing'))

      const { container } = render(DiffPanel, {
        props: props({
          diffTarget: target('co-A', 'ch-X'),
          diffContent: '',
          changedFiles: [
            mkFile('good.go', { conflict: true, conflict_sides: 2 }),
            mkFile('bad.go', { conflict: true, conflict_sides: 2 }),
          ],
        }),
      })
      await settle()

      // good.go renders (fulfilled), bad.go stays at Loading (rejected, no entry in map).
      expect(container.textContent).toContain('good file')
    })
  })

  describe('conflicted file shown from the tree', () => {
    // `jj file show` of conf.txt in a merge of two edits (jj 0.40/0.48, the
    // default "diff" conflict style), newline-terminated like every file.
    const content = [
      'l1', '<<<<<<< conflict 1 of 1', '%%%%%%% diff from: base', '\\'.repeat(7) + '        to: sideA',
      '-foo common', '+alpha common', '+++++++ sideB', 'beta common', '>>>>>>> conflict 1 of 1 ends', 'l3', '',
    ].join('\n')
    const conflictProps = () => props({
      diffContent: '',
      changedFiles: [mkFile('conf.txt', { conflict: true, conflict_sides: 2 })],
    })

    it('ends at the last line: a final newline adds no empty line', async () => {
      mockFileShow.mockResolvedValue({ content })
      const { container } = render(DiffPanel, { props: conflictProps() })
      await settle()
      const nums = [...container.querySelectorAll('.diff-line .line-num')].map(n => n.textContent).filter(Boolean)
      expect(nums.at(-1)).toBe('10')
      expect([...container.querySelectorAll('.diff-line')].at(-1)!.textContent).toContain('l3')
    })

    it('search marks the matched text, in its diff section too', async () => {
      mockFileShow.mockResolvedValue({ content })
      const { container, component } = render(DiffPanel, { props: conflictProps() })
      await settle()
      component.openSearch()
      await settle()
      const input = container.querySelector('.search-input') as HTMLInputElement
      await fireEvent.input(input, { target: { value: 'common' } })
      await settle()
      const marks = [...container.querySelectorAll('.diff-line mark.search-match')].map(m => m.textContent)
      expect(marks).toEqual(['common', 'common', 'common'])
    })
  })

  describe('conflict-only files follow the large-file rules', () => {
    // jj's diff-style markers around one region, then `extra` plain lines.
    const conflictBody = (extra: number) => [
      '<<<<<<< Conflict 1 of 1',
      '%%%%%%% Changes from base to side #1',
      '-line 2',
      '+left 2',
      '+++++++ Contents of side #2',
      'right 2',
      '>>>>>>> Conflict 1 of 1 ends',
      ...Array.from({ length: extra }, (_, i) => `line ${i + 3}`),
    ].join('\n') + '\n'
    const manyFiles = (n: number, lines: number) => Array.from({ length: n }, (_, f) =>
      `diff --git a/f${f}.go b/f${f}.go\n--- a/f${f}.go\n+++ b/f${f}.go\n@@ -0,0 +1,${lines} @@\n` +
      Array.from({ length: lines }, (_, i) => `+v${i}`).join('\n') + '\n').join('')
    const fileEl = (c: HTMLElement, path: string) => c.querySelector(`[data-file-path="${path}"]`)!
    const expandedAttr = (c: HTMLElement, path: string) =>
      fileEl(c, path).querySelector('.diff-file-header')!.getAttribute('aria-expanded')

    it('one past the line limit arrives collapsed, keeps its conflict count, and opens on demand', async () => {
      // A lockfile the selected commit doesn't touch, conflicted in its parent.
      mockFileShow.mockResolvedValue({ content: conflictBody(600) })
      const { container, component } = render(DiffPanel, { props: props({
        diffTarget: target('co-A', 'ch-X'),
        diffContent: '',
        changedFiles: [mkFile('big.lock', { conflict: true, conflict_sides: 2 })],
      }) })
      await settle()
      const big = fileEl(container, 'big.lock')
      expect(expandedAttr(container, 'big.lock')).toBe('false')
      expect(big.querySelector('.diff-line')).toBeNull()                       // header only
      expect(big.querySelector('.conflict-indicator')!.textContent).toContain('1 conflict')
      // Expand-all is offered even though the commit's own diff is empty.
      expect(container.querySelector('.diff-toolbar button[aria-label="Expand all files"]')).not.toBeNull()

      await fireEvent.click(big.querySelector('.diff-file-header')!)
      await settle()
      expect(big.querySelector('.diff-line')).not.toBeNull()

      // A programmatic jump (file tab, search, annotation) reveals it too.
      await fireEvent.click(big.querySelector('.diff-file-header')!)
      await settle()
      expect(big.querySelector('.diff-line')).toBeNull()
      component.scrollToFile('big.lock')
      await settle()
      expect(big.querySelector('.diff-line')).not.toBeNull()
    })

    it('count toward the total only for themselves: diff files on screen stay open', async () => {
      // 4 × 400 = 1600 diff lines (each file and the total under the limits),
      // plus a 457-line conflict-only file: 2057 in all, over the 2000 total.
      mockFileShow.mockResolvedValue({ content: conflictBody(450) })
      const { container } = render(DiffPanel, { props: props({
        diffTarget: target('co-A', 'ch-X'),
        diffContent: manyFiles(4, 400),
        changedFiles: [
          ...[0, 1, 2, 3].map(f => mkFile(`f${f}.go`, { additions: 400 })),
          mkFile('c.txt', { conflict: true, conflict_sides: 2 }),
        ],
      }) })
      await settle()
      // aria-expanded, not body rows: c.txt is past the eager-mount budget, so an
      // open body would still be a placeholder here.
      expect(expandedAttr(container, 'c.txt')).toBe('false')   // over the total
      for (const f of [0, 1, 2, 3]) expect(expandedAttr(container, `f${f}.go`)).toBe('true') // not snapped shut
    })

    it('a small one still renders open', async () => {
      mockFileShow.mockResolvedValue({ content: conflictBody(10) })
      const { container } = render(DiffPanel, { props: props({
        diffTarget: target('co-A', 'ch-X'),
        diffContent: '',
        changedFiles: [mkFile('c.txt', { conflict: true, conflict_sides: 2 })],
      }) })
      await settle()
      expect(expandedAttr(container, 'c.txt')).toBe('true')
      expect(fileEl(container, 'c.txt').querySelector('.diff-line')).not.toBeNull()
    })
  })

  describe('auto-collapse by char count', () => {
    // Giant one-liner (minified JS, lockfile): 1 line but 20k+ chars.
    // Line-count triggers miss these; char-count catches them.
    it('single-line >20k chars triggers collapse (line-count would miss)', async () => {
      const hugeLine = '+' + 'x'.repeat(21_000)
      const hugeDiff = `diff --git a/bundle.min.js b/bundle.min.js\n--- a/bundle.min.js\n+++ b/bundle.min.js\n@@ -0,0 +1,1 @@\n${hugeLine}\n`
      const { container } = render(DiffPanel, {
        props: props({
          diffContent: hugeDiff,
          changedFiles: [mkFile('bundle.min.js', { additions: 1 })],
        }),
      })
      await settle()
      const file = container.querySelector('[data-file-path="bundle.min.js"]')!
      expect(file.querySelector('.diff-line')).toBeNull() // collapsed (not rendered)
    })
  })

  describe('compute caps decoupled from collapse limits', () => {
    // COLLAPSE thresholds (chars/lines) and COMPUTE caps (highlight/word-diff)
    // are independent: a normal multi-hundred-line code file trips the 20k-char
    // collapse limit but must still get syntax highlighting when expanded.
    // Regression guard for the old conflation where isOversize() also fed
    // highlights.skip — those files rendered plain forever after expand.
    const manyLineFile = (path: string, lines: number, pad = '') =>
      `diff --git a/${path} b/${path}\n--- a/${path}\n+++ b/${path}\n@@ -0,0 +1,${lines} @@\n` +
      Array.from({ length: lines }, (_, i) => `+var v${i} = ${i} // ${pad}`).join('\n') + '\n'

    it('>20k-char normal-line file: auto-collapses but expands HIGHLIGHTED', async () => {
      // 700 lines × ~50 chars ≈ 35k chars: over the collapse char limit,
      // well under the 5000-line highlight cap.
      const diff = manyLineFile('big.go', 700, 'padding padding padding padding')
      const { container } = render(DiffPanel, {
        props: props({ diffContent: diff, changedFiles: [mkFile('big.go', { additions: 700 })] }),
      })
      await settle()
      const file = container.querySelector('[data-file-path="big.go"]')!
      expect(file.querySelector('.diff-line')).toBeNull() // auto-collapsed (char limit)

      await fireEvent.click(file.querySelector('.diff-file-header')!)
      await settle()
      expect(file.querySelector('.diff-line')).not.toBeNull() // expanded
      expect(file.querySelector('.diff-line.highlighted')).not.toBeNull() // compute NOT skipped
    })

    it('>5000-line file skips highlighting (memo contract) and renders header-only, no transient body', async () => {
      // 5103 total lines: under the (now extreme) hide gate, so the file list
      // renders — but huge.go is auto-collapsed by the DERIVED decision, so
      // its body is never built (the old post-render auto-collapse effect
      // would have transiently created ~5k .diff-line divs here, which in
      // jsdom blows straight past the test timeout — speed IS the regression
      // signal). Highlight skip asserted via the derivedCache memo (the
      // observable contract for what got highlighted).
      const diff = manyLineFile('small.go', 3) + manyLineFile('huge.go', 5100)
      const { container } = render(DiffPanel, {
        props: props({
          diffContent: diff,
          changedFiles: [mkFile('small.go', { additions: 3 }), mkFile('huge.go', { additions: 5100 })],
        }),
      })
      await settle()
      const huge = container.querySelector('[data-file-path="huge.go"]')
      expect(huge).not.toBeNull()                            // file list rendered (not hidden)
      expect(huge!.querySelector('.diff-line')).toBeNull()   // collapsed from the first render
      const entry = derivedCache.get('co-A')
      expect(entry?.highlights.has('small.go')).toBe(true)   // under the line cap → highlighted
      expect(entry?.highlights.has('huge.go')).toBe(false)   // over the line cap → skipped
    })

    it('>500k-char file skips highlighting via the char cap even when far under the line cap', async () => {
      // 30 lines × 17k chars ≈ 510k chars: minified-bundle shape. The line cap
      // (5000) never fires; only HIGHLIGHT_SKIP_CHAR_LIMIT protects the main
      // thread here. .go extension so a detected language is what gets skipped
      // (a no-language file would "pass" without exercising the cap).
      const fatLine = 'x'.repeat(17_000)
      const fatDiff = `diff --git a/fat.go b/fat.go\n--- a/fat.go\n+++ b/fat.go\n@@ -0,0 +1,30 @@\n` +
        Array.from({ length: 30 }, () => `+${fatLine}`).join('\n') + '\n'
      const { container } = render(DiffPanel, {
        props: props({
          diffContent: tinyDiff('small.go') + fatDiff,
          changedFiles: [mkFile('small.go'), mkFile('fat.go', { additions: 30 })],
        }),
      })
      await settle()
      expect(container.querySelector('[data-file-path="fat.go"]')).not.toBeNull()
      const entry = derivedCache.get('co-A')
      expect(entry?.highlights.has('small.go')).toBe(true)   // sibling proves the run happened
      expect(entry?.highlights.has('fat.go')).toBe(false)    // char cap → skipped
    })
  })

  describe('deferred body mounting', () => {
    // Files past the eager window (~600 cumulative lines) render an
    // estimated-height placeholder instead of line DOM until revealed.
    const tenFiles = () => {
      let diff = ''
      const changed: FileChange[] = []
      for (let i = 0; i < 10; i++) {
        const path = `src/f${i}.go`
        diff += `diff --git a/${path} b/${path}\n--- a/${path}\n+++ b/${path}\n@@ -0,0 +1,100 @@\n` +
          Array.from({ length: 100 }, (_, n) => `+var v${n} = ${n}`).join('\n') + '\n'
        changed.push(mkFile(path, { additions: 100 }))
      }
      return { diff, changed }
    }

    it('files beyond the eager window render a placeholder; near files render bodies', async () => {
      const { diff, changed } = tenFiles()
      const { container } = render(DiffPanel, {
        props: props({ diffContent: diff, changedFiles: changed }),
      })
      await settle()
      const first = container.querySelector('[data-file-path="src/f0.go"]')!
      const far = container.querySelector('[data-file-path="src/f9.go"]')!
      expect(first.querySelector('.diff-line')).not.toBeNull()          // eager: real body
      expect(far.querySelector('.diff-line')).toBeNull()                // deferred: no line DOM
      expect(far.querySelector('.diff-body-placeholder')).not.toBeNull()
      // Placeholder claims the estimated height (100 lines × 18 + 1 hunk × 24).
      expect((far.querySelector('.diff-body-placeholder') as HTMLElement).style.height).toBe('1824px')
    })

    it('scrollToFile force-mounts a deferred file (the programmatic-jump contract)', async () => {
      const { diff, changed } = tenFiles()
      const { container, component } = render(DiffPanel, {
        props: props({ diffContent: diff, changedFiles: changed }),
      })
      await settle()
      expect(container.querySelector('[data-file-path="src/f9.go"] .diff-line')).toBeNull()
      component.scrollToFile('src/f9.go', { smooth: false })
      await settle()
      const far = container.querySelector('[data-file-path="src/f9.go"]')!
      expect(far.querySelector('.diff-body-placeholder')).toBeNull()
      expect(far.querySelector('.diff-line')).not.toBeNull()
    })

    it('search Enter on a match in a deferred far file reveals AND mounts it (scrollToMatch path)', async () => {
      // The needle exists only in the last file, which sits past the eager
      // window and renders as a placeholder. searchMatches walks the parsed
      // model (mount-independent); jumping to the match must go through
      // revealFile so the body actually exists to scroll to.
      let diff = ''
      const changed: FileChange[] = []
      for (let i = 0; i < 10; i++) {
        const path = `src/f${i}.go`
        diff += `diff --git a/${path} b/${path}\n--- a/${path}\n+++ b/${path}\n@@ -0,0 +1,100 @@\n` +
          Array.from({ length: 100 }, (_, n) =>
            i === 9 && n === 50 ? '+var needle_zz = 50' : `+var v${n} = ${n}`).join('\n') + '\n'
        changed.push(mkFile(path, { additions: 100 }))
      }
      const { container, component } = render(DiffPanel, {
        props: props({ diffContent: diff, changedFiles: changed }),
      })
      await settle()
      const far = () => container.querySelector('[data-file-path="src/f9.go"]')!
      expect(far().querySelector('.diff-body-placeholder')).not.toBeNull() // deferred

      component.openSearch()
      await settle()
      const input = container.querySelector('.search-input') as HTMLInputElement
      await fireEvent.input(input, { target: { value: 'needle_zz' } })
      await settle()
      await fireEvent.keyDown(input, { key: 'Enter' })
      await settle()

      expect(far().querySelector('.diff-body-placeholder')).toBeNull()
      expect(far().querySelector('.diff-line')).not.toBeNull()
      expect(far().querySelector('[data-search-match-current="true"]')).not.toBeNull()
    })
  })

  describe('hide gate — file-count limit', () => {
    it('>300 files hides the diff with an opt-in; "Show anyway" renders it', async () => {
      // 301 one-line files: total lines (~301) is nowhere near the 50k line
      // gate, so this isolates the HIDE_DIFF_FILE_LIMIT branch (per-file
      // header/tab cost is what that guard bounds).
      let diff = ''
      const changed: FileChange[] = []
      for (let i = 0; i < 301; i++) {
        const p = `f${i}.go`
        diff += tinyDiff(p)
        changed.push(mkFile(p))
      }
      const { container } = render(DiffPanel, {
        props: props({ diffContent: diff, changedFiles: changed }),
      })
      await settle()
      expect(container.querySelector('[data-file-path="f0.go"]')).toBeNull() // nothing rendered
      const show = [...container.querySelectorAll('button')]
        .find(b => b.textContent === 'Show anyway') as HTMLButtonElement
      expect(show).toBeDefined()

      await fireEvent.click(show)
      await settle()
      expect(container.querySelector('[data-file-path="f0.go"]')).not.toBeNull()
      expect(container.querySelector('[data-file-path="f300.go"]')).not.toBeNull()
    })
  })

  describe('auto-collapse suppression on cache restore', () => {
    // Cache-restore path (reset effect :569-573) sets lastAutoCollapseDiff
    // Contract: explicit collapse/expand choices are change_id-keyed and
    // stick on return; files the user never touched follow the live
    // auto-collapse predicate (a big file is still big).
    it('restoring saved collapse state suppresses auto-collapse on big files', async () => {
      // >500 lines triggers AUTO_COLLAPSE_LINE_LIMIT.
      const bigHunk = Array.from({ length: 510 }, (_, i) => `+line${i}`).join('\n')
      const bigDiff = `diff --git a/big.go b/big.go\n--- a/big.go\n+++ b/big.go\n@@ -0,0 +1,510 @@\n${bigHunk}\n`
      const twoDiff = bigDiff + tinyDiff('b.go')
      const propsA = (commitId: string) => props({
        diffContent: twoDiff,
        changedFiles: [mkFile('big.go', { additions: 510 }), mkFile('b.go')],
        diffTarget: target(commitId, 'ch-A'),
      })

      const { container, rerender } = render(DiffPanel, { props: propsA('co-A') })
      await settle()

      // big.go auto-collapsed on load. Expand it; collapse b.go so both
      // intent sets are non-empty at nav time (→ cache saves).
      const big = () => container.querySelector('[data-file-path="big.go"]')!
      const b = () => container.querySelector('[data-file-path="b.go"]')!
      expect(big().querySelector('.diff-line')).toBeNull() // auto-collapsed
      await fireEvent.click(big().querySelector('.diff-file-header')!)
      await fireEvent.click(b().querySelector('.diff-file-header')!)
      await settle()

      // Navigate away → saves {'b.go'} under 'ch-A'.
      await rerender(props({
        diffTarget: target('co-B', 'ch-B'),
        diffContent: tinyDiff('c.go'),
        changedFiles: [mkFile('c.go')],
      }))
      await settle()

      // Return (same change_id, new commit_id — a rewrite). Cache hit →
      // restores {'b.go'} + sets lastAutoCollapseDiff → auto-collapse bails.
      await rerender(propsA('co-A2'))
      await settle()

      expect(big().querySelector('.diff-line')).not.toBeNull() // NOT re-auto-collapsed
      expect(b().querySelector('.diff-line')).toBeNull() // manual collapse restored
    })
  })

  describe('collapse intent — pinned reveals vs persisted choices', () => {
    const bigDiff = (path: string) =>
      `diff --git a/${path} b/${path}\n--- a/${path}\n+++ b/${path}\n@@ -0,0 +1,510 @@\n` +
      Array.from({ length: 510 }, (_, i) => `+line${i}`).join('\n') + '\n'
    const bigPlusSmall = (commitId: string, changeId = 'ch-A') => props({
      diffContent: bigDiff('big.go') + tinyDiff('b.go'),
      changedFiles: [mkFile('big.go', { additions: 510 }), mkFile('b.go')],
      diffTarget: target(commitId, changeId),
    })
    const elsewhere = () => props({
      diffTarget: target('co-Z', 'ch-Z'),
      diffContent: tinyDiff('z.go'),
      changedFiles: [mkFile('z.go')],
    })

    it('programmatic reveal is session-only — revealed big file re-collapses on revisit', async () => {
      // scrollToFile/scrollToMatch/scrollToHunk all route through revealFile,
      // which pins via pinnedExpanded — NOT userExpanded — so a search jump
      // into a 5k-line file doesn't permanently disable its auto-collapse.
      const { container, component, rerender } = render(DiffPanel, { props: bigPlusSmall('co-A') })
      await settle()
      const big = () => container.querySelector('[data-file-path="big.go"]')!
      expect(big().querySelector('.diff-line')).toBeNull() // auto-collapsed

      component.scrollToFile('big.go', { smooth: false })
      await settle()
      expect(big().querySelector('.diff-line')).not.toBeNull() // revealed for this visit

      // Navigate away (no explicit choices → nothing persisted) and back.
      await rerender(elsewhere())
      await settle()
      await rerender(bigPlusSmall('co-A2'))
      await settle()
      expect(big().querySelector('.diff-line')).toBeNull() // auto-collapse applies again
    })

    it('Expand all is explicit intent — persists across revisits even with nothing collapsed', async () => {
      // Regression for the old "save only when something is collapsed" rule:
      // here userCollapsed stays empty and only CollapseMemo.expanded carries
      // the choice across the round trip.
      const { container, rerender } = render(DiffPanel, { props: bigPlusSmall('co-A') })
      await settle()
      const big = () => container.querySelector('[data-file-path="big.go"]')!
      expect(big().querySelector('.diff-line')).toBeNull() // auto-collapsed

      await fireEvent.click(container.querySelector('[aria-label="Expand all files"]')!)
      await settle()
      expect(big().querySelector('.diff-line')).not.toBeNull()

      await rerender(elsewhere())
      await settle()
      await rerender(bigPlusSmall('co-A2')) // same change_id, new commit_id (rewrite)
      await settle()
      expect(big().querySelector('.diff-line')).not.toBeNull() // expanded intent restored
    })

    it('same-change snapshot pins currently-expanded files — growth past a threshold does not snap them shut', async () => {
      // a.go starts small (expanded, NO explicit intent). A snapshot rewrites @
      // (new commit_id, same change_id) and the edit pushes a.go over
      // AUTO_COLLAPSE_LINE_LIMIT. Production order: commit_id flips first,
      // diffContent lags — the sameChange branch pins what was on screen.
      const { container, rerender } = render(DiffPanel, {
        props: props({ diffTarget: target('co-1', 'ch-X'), diffContentKey: 'co-1' }),
      })
      await settle()
      const a = () => container.querySelector('[data-file-path="a.go"]')!
      expect(a().querySelector('.diff-line')).not.toBeNull()

      // Snapshot: commit_id advances, content still the outgoing small a.go.
      await rerender(props({ diffTarget: target('co-2', 'ch-X'), diffContentKey: 'co-1' }))
      await settle()
      // Fresh diff lands: a.go is now 510 lines (over the collapse limit).
      await rerender(props({
        diffContent: bigDiff('a.go'),
        changedFiles: [mkFile('a.go', { additions: 510 })],
        diffTarget: target('co-2', 'ch-X'),
        diffContentKey: 'co-2',
      }))
      await settle()
      expect(a().querySelector('.diff-line')).not.toBeNull() // still open — pinned, not snapped shut
    })
  })

  describe('CRLF lines: Copy reference and Annotate', () => {
    // jj 0.40/0.48 `diff --git` of a CRLF file: every line ends in "\r".
    const crlfDiff = 'diff --git a/crlf.txt b/crlf.txt\nindex 1..2 100644\n--- a/crlf.txt\n+++ b/crlf.txt\n@@ -1,3 +1,3 @@\n one\r\n-two\r\n+TWO\r\n three\r\n'
    const crlfProps = (o = {}) => props({ diffContent: crlfDiff, changedFiles: [mkFile('crlf.txt')], ...o })
    const row = (c: HTMLElement, text: string) => [...c.querySelectorAll('.diff-line')].find(l => l.textContent?.includes(text))!
    const menuOn = async (c: HTMLElement, el: Element, oncontextmenu: Mock) => {
      await fireEvent.contextMenu(el)
      return oncontextmenu.mock.calls.at(-1)![0] as { label?: string; action?: () => void }[]
    }
    const saveComment = async (text: string) => {
      const ta = document.querySelector('.annotation-bubble textarea') as HTMLTextAreaElement
      await fireEvent.input(ta, { target: { value: text } })
      await fireEvent.keyDown(ta, { key: 'Enter', ctrlKey: true })
      await settle()
    }

    it('Copy reference copies each line once, without its line ending', async () => {
      const writeText = vi.fn().mockResolvedValue(undefined)
      Object.assign(navigator, { clipboard: { writeText } })
      const oncontextmenu = vi.fn()
      const { container } = render(DiffPanel, { props: crlfProps({ oncontextmenu }) })
      await settle()
      const rows = container.querySelectorAll('[data-file-path="crlf.txt"] .diff-line')
      const range = document.createRange()
      range.setStart(rows[0], 0)
      range.setEnd(rows[3], rows[3].childNodes.length)
      window.getSelection()!.removeAllRanges()
      window.getSelection()!.addRange(range)
      const items = await menuOn(container, rows[0], oncontextmenu)
      window.getSelection()!.removeAllRanges()
      items.find(i => i.label === 'Copy reference')!.action!()
      expect(writeText).toHaveBeenCalledWith('crlf.txt:1-3 @ ch-A\none\ntwo\nTWO\nthree')
    })

    it('Annotate from the menu stores the line as Alt+click does, ending included (reanchor compares it)', async () => {
      const save = api.annotations.save as Mock
      save.mockImplementation(async (a: unknown) => a)
      const oncontextmenu = vi.fn()
      const { container } = render(DiffPanel, { props: crlfProps({ oncontextmenu }) })
      await settle()
      const items = await menuOn(container, row(container, 'TWO'), oncontextmenu)
      items.find(i => i.label === '💬 Annotate')!.action!()
      await settle()
      await saveComment('from the menu')
      await fireEvent.click(row(container, 'three'), { altKey: true })
      await settle()
      await saveComment('from alt-click')
      const stored = save.mock.calls.map(c => (c[0] as { lineContent: string }).lineContent)
      expect(stored).toEqual(['TWO\r', 'three\r'])
    })
  })

  describe('reviewed checkbox — collapse on check, no expand on uncheck', () => {
    it('checking collapses the file; unchecking leaves it collapsed', async () => {
      const { container } = render(DiffPanel, { props: props() })
      await settle()
      const file = () => container.querySelector('[data-file-path="a.go"]')!
      expect(file().querySelector('.diff-line')).not.toBeNull()

      const check = () => file().querySelector('.reviewed-check') as HTMLButtonElement
      expect(check()).toBeTruthy()
      await fireEvent.click(check())
      await settle()
      // Confirmed check (setReviewed resolved true) → file collapses.
      expect(file().querySelector('.diff-line')).toBeNull()

      // Uncheck removes the marker but does NOT surprise-expand.
      await fireEvent.click(check())
      await settle()
      expect(file().querySelector('.diff-line')).toBeNull()
    })
  })

  describe('stepFile — keyboard [/] navigation', () => {
    // activeFilePath is IntersectionObserver-driven; mock observer in
    // vitest-setup is a no-op → stays null → tests exercise the null-start
    // branch (forward→first, back→last). Clamp-at-end needs private state
    // write, skipped.
    const files3 = [mkFile('a.go'), mkFile('b.go'), mkFile('c.go')]
    const diff3 = files3.map(f => tinyDiff(f.path)).join('')

    // scrollToFile wraps the DOM query in requestAnimationFrame — must flush
    // rAF explicitly since settle() only drains macrotasks.
    const raf = () => new Promise(r => requestAnimationFrame(() => r(undefined)))

    let scrolledPaths: string[]
    beforeEach(() => {
      scrolledPaths = []
      Element.prototype.scrollIntoView = vi.fn(function (this: Element) {
        const p = this.closest('[data-file-path]')?.getAttribute('data-file-path')
        if (p) scrolledPaths.push(p)
      })
    })

    it('forward from null start → first file', async () => {
      const { component } = render(DiffPanel, { props: props({ changedFiles: files3, diffContent: diff3 }) })
      await settle()
      component.stepFile(1)
      await raf()
      expect(scrolledPaths).toEqual(['a.go'])
    })

    it('backward from null start → last file', async () => {
      const { component } = render(DiffPanel, { props: props({ changedFiles: files3, diffContent: diff3 }) })
      await settle()
      component.stepFile(-1)
      await raf()
      expect(scrolledPaths).toEqual(['c.go'])
    })

    it('empty changedFiles → no-op', async () => {
      const { component } = render(DiffPanel, { props: props({ changedFiles: [], diffContent: '' }) })
      await settle()
      component.stepFile(1)
      await raf()
      expect(scrolledPaths).toEqual([])
    })
  })

  describe('a file whose name only the file list tells', () => {
    // jj's header for an empty file that a merge has under another name.
    const unclear = (from: string, to: string) => `diff --git a/${from} b/${to}\nnew file mode 100644\nindex 0000000000..e69de29bb2\n`
    const names = (c: HTMLElement) => [...c.querySelectorAll('.diff-file')].map(f => f.getAttribute('data-file-path'))
    const discardBtn = (c: HTMLElement) => headerBtn(c, 'Discard')

    it('shows it under its own name, and Edit opens that file', async () => {
      mockEdit.mockResolvedValue({ output: '' })
      mockFileShow.mockResolvedValue({ content: '' })
      const { container } = render(DiffPanel, { props: props({ diffContent: unclear('x b/e', 'm/e'), changedFiles: [mkFile('m/e', { type: 'R' })] }) })
      await settle()
      expect(names(container)).toEqual(['m/e'])
      await fireEvent.click(editBtn(container)!)
      await waitFor(() => saveBtn(container) !== null)
      expect(mockFileShow).toHaveBeenCalledWith('co-A', 'm/e')
    })

    it('offers neither Edit nor Discard until the list tells, on that file alone', async () => {
      const diffContent = unclear('x b/e', 'm/e') + tinyDiff('a.go')
      const { container, rerender } = render(DiffPanel, { props: props({ diffContent, changedFiles: [] }) })
      await settle()
      const buttons = () => [...container.querySelectorAll('.diff-file')].map(f => [...f.querySelectorAll('.diff-file-header .btn')].map(b => b.textContent).filter(t => t === 'Edit' || t === 'Discard'))
      expect(buttons()).toEqual([[], ['Edit', 'Discard']])
      await rerender(props({ diffContent, changedFiles: [mkFile('m/e', { type: 'R' }), mkFile('a.go')] }))
      await settle()
      expect(names(container)).toEqual(['m/e', 'a.go'])
      expect(buttons()).toEqual([['Edit', 'Discard'], ['Edit', 'Discard']])
    })

    it('shows the diff when the first line also fits a file changed beside it', async () => {
      const diffContent = tinyDiff('e b/m/e') + unclear('x b/e', 'm/e')
      const { container, rerender } = render(DiffPanel, { props: props({ diffContent, changedFiles: [] }) })
      await settle()
      expect(names(container)).toHaveLength(2)
      await rerender(props({ diffContent, changedFiles: [mkFile('e b/m/e'), mkFile('m/e', { type: 'R' })] }))
      await settle()
      expect(names(container)).toEqual(['e b/m/e', 'm/e'])
      expect(discardBtn(container)).toBeDefined()
    })
  })

  describe('Doc and Open in editor, by a name the diff gives', () => {
    const files = api.files as Mock
    const several: DiffTarget = { kind: 'multi', revset: 'roots(co-A|co-B)-..heads(co-A|co-B)', commitIds: ['co-A', 'co-B'] }
    const mount = async (over: Record<string, unknown>) => {
      const onopendoc = vi.fn(), onopenfile = vi.fn(), oncontextmenu = vi.fn()
      const { container } = render(DiffPanel, { props: props({ diffContent: tinyDiff('own.md') + tinyDiff('misread.md'), changedFiles: [mkFile('own.md'), mkFile('misread.md')], onopendoc, onopenfile, oncontextmenu, ...over }) })
      await settle()
      const file = (path: string) => container.querySelector(`.diff-file[data-file-path="${path}"]`)!
      const docBtn = (path: string) => [...file(path).querySelectorAll('.diff-file-header .btn')].find(b => b.textContent?.trim() === 'Doc')
      const menu = async (path: string, on: string) => {
        await fireEvent.contextMenu(file(path).querySelector(on)!)
        return oncontextmenu.mock.calls.at(-1)![0] as { label?: string; disabled?: boolean; action?: () => void }[]
      }
      return { container, onopendoc, onopenfile, docBtn, menu }
    }
    afterEach(() => files.mockImplementation(async () => { throw new Error('not mocked') }))

    it.each([['one revision', target('co-A', 'ch-A')], ['several', several]] as const)('%s: every way in reaches the changed file and no other', async (_name, diffTarget) => {
      files.mockResolvedValue([mkFile('own.md')])
      ;(api.diff as Mock).mockResolvedValue({ diff: '' })
      const { container, onopendoc, onopenfile, docBtn, menu } = await mount({ diffTarget })
      for (const path of ['misread.md', 'own.md']) {
        await fireEvent.click(docBtn(path)!)
        ;(await menu(path, '.diff-file-header')).find(i => i.label === 'Open as document')!.action!()
        ;(await menu(path, '.diff-file-header')).find(i => i.label === 'Open in editor')!.action!()
        ;(await menu(path, '.diff-line')).find(i => i.label === 'Open in editor')!.action!()
        await settle()
        if (path === 'misread.md') expect(container.querySelector('.edit-error-banner')?.textContent).toContain('misread.md')
      }
      expect(onopendoc.mock.calls).toEqual([['own.md'], ['own.md']])
      expect(onopenfile.mock.calls).toEqual([['own.md', undefined], ['own.md', 1]])
      expect(container.querySelector('.edit-error-banner')).toBeNull()
    })

    it('neither is offered on a name that only the file list could tell', async () => {
      const diffContent = 'diff --git a/x b/e.md b/m/e.md\nnew file mode 100644\nindex 0000000000..e69de29bb2\n' + tinyDiff('own.md')
      const { container, menu } = await mount({ diffTarget: several, diffContent, changedFiles: [] })
      expect([...container.querySelectorAll('.diff-file')].map(f => f.querySelector('.diff-file-header')!.textContent!.includes('Doc'))).toEqual([false, true])
      const items = await menu(container.querySelector('.diff-file')!.getAttribute('data-file-path')!, '.diff-file-header')
      expect(items.some(i => i.label === 'Open as document')).toBe(false)
      expect(items.find(i => i.label === 'Open in editor')?.disabled).toBe(true)
    })
  })

  describe('file list of several checked revisions', () => {
    // multiA adds g.txt and mf.txt; multiB deletes g.txt and appends to mf.txt.
    // /api/files sums each revision's own changes (what squash moves); the
    // diff shown is the combined one (jj 0.40/0.48 output below).
    const multi: DiffTarget = { kind: 'multi', revset: 'roots(co-A|co-B)-..heads(co-A|co-B)', commitIds: ['co-A', 'co-B'] }
    const perCommit = [mkFile('g.txt', { type: 'D', additions: 1, deletions: 1 }), mkFile('mf.txt', { additions: 2 })]
    const combined = 'diff --git a/mf.txt b/mf.txt\nnew file mode 100644\nindex 0000000000..b5692e52ea\n--- /dev/null\n+++ b/mf.txt\n@@ -0,0 +1,2 @@\n+m1\n+m2\n'
    const tabs = (c: HTMLElement) => [...c.querySelectorAll('.file-tab')].map(t => t.textContent!.replace(/\s+/g, ' ').trim())

    it('lists the files, kinds and counts of the combined diff it shows', async () => {
      const { container } = render(DiffPanel, { props: props({ diffTarget: multi, changedFiles: perCommit, diffContent: combined }) })
      await settle()
      expect(tabs(container)).toEqual(['mf.txt +2'])
      expect(container.querySelector('.file-list-label')!.textContent).toContain('(1)')
      expect(container.querySelector('.file-tab .file-dot')!.classList.contains('dot-A')).toBe(true)
      expect(container.querySelector('.total-stats')!.textContent!.replace(/\s+/g, '')).toBe('+2')
      expect(container.querySelector('.diff-file-header .file-type-badge, .diff-file-header [class*="badge"]')?.textContent?.trim()).toBe('A')
    })

    it('lists nothing until the combined diff has loaded', async () => {
      const { container } = render(DiffPanel, { props: props({ diffTarget: multi, changedFiles: perCommit, diffContent: '', diffContentKey: 'co-Z' }) })
      await settle()
      expect(tabs(container)).toEqual([])
    })

    it('the header counts the revisions the diff takes in besides the checked ones', async () => {
      const title = (c: HTMLElement) => c.querySelector('.panel-title')!.textContent!.replace(/\s+/g, ' ').trim()
      const base = { diffTarget: multi, changedFiles: perCommit, diffContent: combined }
      const { container, rerender } = render(DiffPanel, { props: props(base) })
      expect(title(container)).toBe('Changes in 2 checked revisions')
      await rerender(props({ ...base, pulledInCount: 1 }))
      expect(title(container)).toBe('Changes in 2 checked revisions and 1 other')
      await rerender(props({ ...base, pulledInCount: 998 })) // jj was asked for 1000 at most
      expect(title(container)).toBe('Changes in 2 checked revisions and 998+ others')
      await rerender(props({ ...base, pulledInCount: 0, pulledInFailed: true }))
      expect(title(container)).toBe('Changes in 2 checked revisions and maybe others')
    })

    it('a single revision keeps its own file list', async () => {
      const { container } = render(DiffPanel, { props: props({ changedFiles: perCommit, diffContent: combined }) })
      await settle()
      expect(tabs(container)).toEqual(['g.txt +1 -1', 'mf.txt +2'])
    })
  })

  describe('stepHunk with context revealed', () => {
    // Three one-line changes at lines 10, 30 and 50 of a 60-line file.
    const changed = [10, 30, 50]
    const hunk = (n: number) => `@@ -${n - 1},3 +${n - 1},3 @@\n l${n - 1}\n-old${n}\n+new${n}\n l${n + 1}\n`
    const head = 'diff --git a/x.go b/x.go\n--- a/x.go\n+++ b/x.go\n'
    const diff = head + changed.map(hunk).join('')
    const full = head + '@@ -1,60 +1,60 @@\n' + Array.from({ length: 60 }, (_, i) => i + 1)
      .map(n => changed.includes(n) ? `-old${n}\n+new${n}\n` : ` l${n}\n`).join('')
    const raf = () => new Promise(r => requestAnimationFrame(() => r(undefined)))

    it.each([false, true])('every press lands on the next change (split=%s)', async (splitView) => {
      const targets: string[] = []
      Element.prototype.scrollIntoView = vi.fn(function (this: Element) { targets.push(this.textContent ?? '') })
      ;(api.diff as Mock).mockResolvedValue({ diff: full })
      const { container, component } = render(DiffPanel, { props: props({ splitView, diffContent: diff, changedFiles: [mkFile('x.go')] }) })
      await settle()
      if (splitView) {
        await fireEvent.click(container.querySelector('.expand-btn')!) // full context
      } else {
        await fireEvent.click(container.querySelectorAll('.expand-btn')[1]) // between changes 1 and 2
      }
      await settle()
      for (let i = 0; i < 4; i++) { component.stepHunk(1); await raf() }
      component.stepHunk(-1); await raf()
      expect(targets.map(t => /new(\d+)/.exec(t)?.[1])).toEqual(['10', '30', '50', '50', '30'])
      expect(targets.every(t => !t.includes('l2'))).toBe(true) // a row, not the merged hunk
    })
  })

  describe('comment composer', () => {
    const popup = () => document.querySelector('.annotation-bubble:not(.inline)')
    const inline = () => document.querySelector('.annotation-bubble.inline')
    const lineWith = (c: HTMLElement, text: string) => [...c.querySelectorAll('.diff-line')].find(l => l.textContent?.includes(text))!
    const open = async (el: Element) => { await fireEvent.click(el, { altKey: true }); await settle() }
    const bodyDiff = 'diff --git a/README.md b/README.md\n--- a/README.md\n+++ b/README.md\n@@ -0,0 +1,3 @@\n+# Title\n+\n+para text\n'
    const mdProps = (o = {}) => props({ diffContent: bodyDiff, changedFiles: [mkFile('README.md')], ...o })

    const CONFLICT = '<<<<<<< conflict 1 of 1\n%%%%%%% diff from: base\n-base\n+mine\n+++++++ side 2\ntheirs\n>>>>>>> conflict 1 of 1 ends\n'
    const conflictDiff = 'diff --git a/c.go b/c.go\n--- a/c.go\n+++ b/c.go\n@@ -0,0 +1,7 @@\n' + CONFLICT.split('\n').slice(0, -1).map(l => '+' + l).join('\n') + '\n'
    const withConflict = (o = {}) => props({
      diffContent: bodyDiff + conflictDiff,
      changedFiles: [mkFile('README.md'), mkFile('c.go', { conflict: true, conflict_sides: 2 })],
      ...o,
    })
    const mergeBtn = (c: HTMLElement) => [...c.querySelectorAll('[data-file-path="c.go"] .resolve-btn')].find(b => b.textContent?.includes('Merge'))!
    const cancelMerge = (c: HTMLElement) => fireEvent.click(c.querySelector('.merge-panel button[title="Cancel (Esc)"]')!)

    // App's Escape fallback asks closeCommentComposer() whether a composer
    // took the Escape. While ⧉ Merge covers the diff there is none to close.
    it('closeCommentComposer answers only while a composer is mounted', async () => {
      mockFileShow.mockResolvedValue({ content: CONFLICT })
      const { container, component } = render(DiffPanel, { props: withConflict() })
      await settle()
      expect(component.closeCommentComposer()).toBe(false) // nothing open
      await open(lineWith(container, 'para text'))
      expect(inline()).not.toBeNull()
      expect(component.closeCommentComposer()).toBe(true) // empty: closes unasked
      await settle()
      expect(inline()).toBeNull()
      await open(lineWith(container, 'para text'))
      await fireEvent.click(mergeBtn(container))
      await vi.waitFor(() => expect(container.querySelector('.merge-panel')).not.toBeNull())
      expect(inline()).toBeNull()
      expect(component.closeCommentComposer()).toBe(false)
    })

    // ⧉ Merge asks before it covers a typed comment (unsaved.ts 'selection').
    // Agreed: the comment is gone for good, not just hidden until Merge closes.
    // Declined: Merge doesn't open and the comment keeps its text.
    it.each([true, false])('⧉ Merge over a typed comment, discard agreed=%s', async (agree) => {
      mockFileShow.mockResolvedValue({ content: CONFLICT })
      const { container } = render(DiffPanel, { props: withConflict(), context: new Map([[UNSAVED_KEY, createUnsaved()]]) })
      await settle()
      await open(lineWith(container, 'para text'))
      await fireEvent.input(inline()!.querySelector('textarea')!, { target: { value: 'half a thought' } })
      const confirmSpy = vi.spyOn(window, 'confirm').mockReturnValue(agree)
      await fireEvent.click(mergeBtn(container))
      await vi.waitFor(() => expect(confirmSpy).toHaveBeenCalledExactlyOnceWith('Discard unsaved changes to the review comment?'))
      await settle()
      confirmSpy.mockRestore()
      if (agree) {
        await vi.waitFor(() => expect(container.querySelector('.merge-panel')).not.toBeNull())
        await cancelMerge(container)
        await vi.waitFor(() => expect(container.querySelector('.merge-panel')).toBeNull())
        await settle()
        expect(inline()).toBeNull()
        expect(popup()).toBeNull()
      } else {
        expect(container.querySelector('.merge-panel')).toBeNull()
        expect((inline()!.querySelector('textarea') as HTMLTextAreaElement).value).toBe('half a thought')
      }
    })

    // The question comes once the file is read, right before Merge covers the
    // diff: a comment typed while the read is in flight is asked about, and a
    // "no" keeps it.
    it.each([true, false])('a comment typed during Merge\'s read is asked about, agreed=%s', async (agree) => {
      let resolve!: (v: { content: string }) => void
      mockFileShow.mockReturnValue(new Promise(r => { resolve = r }))
      const { container } = render(DiffPanel, { props: withConflict(), context: new Map([[UNSAVED_KEY, createUnsaved()]]) })
      await settle()
      const confirmSpy = vi.spyOn(window, 'confirm').mockReturnValue(agree)
      await fireEvent.click(mergeBtn(container)) // nothing typed yet
      await open(lineWith(container, 'para text'))
      await fireEvent.input(inline()!.querySelector('textarea')!, { target: { value: 'typed during read' } })
      expect(confirmSpy).not.toHaveBeenCalled()
      resolve({ content: CONFLICT })
      await vi.waitFor(() => expect(confirmSpy).toHaveBeenCalledExactlyOnceWith('Discard unsaved changes to the review comment?'))
      await settle()
      confirmSpy.mockRestore()
      if (agree) {
        await vi.waitFor(() => expect(container.querySelector('.merge-panel')).not.toBeNull()) // its import is lazy
        await cancelMerge(container)
        await vi.waitFor(() => expect(container.querySelector('.merge-panel')).toBeNull())
        await settle()
        expect(inline()).toBeNull()
      } else {
        expect(container.querySelector('.merge-panel')).toBeNull()
        expect((inline()!.querySelector('textarea') as HTMLTextAreaElement).value).toBe('typed during read')
      }
    })

    // Merge never opened (here the read fails): it asked nothing and discarded
    // nothing, so the comment stays and leaving it still asks.
    it('⧉ Merge that fails to open keeps the comment, and leaving it still asks', async () => {
      mockFileShow.mockRejectedValue(new Error('network down'))
      const { container } = render(DiffPanel, { props: withConflict(), context: new Map([[UNSAVED_KEY, createUnsaved()]]) })
      await settle()
      await open(lineWith(container, 'para text'))
      await fireEvent.input(inline()!.querySelector('textarea')!, { target: { value: 'half a thought' } })
      const confirmSpy = vi.spyOn(window, 'confirm').mockReturnValue(true)
      await fireEvent.click(mergeBtn(container))
      await vi.waitFor(() => expect(container.querySelector('.edit-error-banner')?.textContent).toContain('network down'))
      expect(confirmSpy).not.toHaveBeenCalled()
      expect(container.querySelector('.merge-panel')).toBeNull()
      expect((inline()!.querySelector('textarea') as HTMLTextAreaElement).value).toBe('half a thought')
      confirmSpy.mockReturnValue(false)
      await fireEvent.keyDown(inline()!, { key: 'Escape' })
      await settle()
      expect(confirmSpy).toHaveBeenCalledExactlyOnceWith('Discard unsaved changes to the review comment?')
      expect((inline()!.querySelector('textarea') as HTMLTextAreaElement).value).toBe('half a thought')
      confirmSpy.mockRestore()
    })

    it('opens under a line of the unified diff', async () => {
      const { container } = render(DiffPanel, { props: mdProps() })
      await settle()
      await open(lineWith(container, 'para text'))
      expect(inline()).not.toBeNull()
      expect(popup()).toBeNull()
    })

    it('opens on a rendered markdown preview', async () => {
      mockFileShow.mockResolvedValue({ content: '# Title\n\npara text\n' })
      const { container } = render(DiffPanel, { props: mdProps() })
      await settle()
      await fireEvent.click(previewBtn(container)!)
      await vi.waitFor(() => expect(container.querySelector('[data-src-line="3"]')).not.toBeNull())
      await open(container.querySelector('[data-src-line="3"]')!)
      expect(popup()).not.toBeNull()
      expect(popup()!.textContent).toContain('README.md:3')
    })

    // Conflicted files are shown unified whatever the setting.
    it.each([false, true])('opens on a conflict line (split=%s)', async (splitView) => {
      const diffContent = 'diff --git a/c.go b/c.go\n--- a/c.go\n+++ b/c.go\n@@ -0,0 +1,6 @@\n+<<<<<<< conflict 1 of 1\n+%%%%%%% diff from: base\n++mine\n++++++++ side 2\n+theirs\n+>>>>>>> conflict 1 of 1 ends\n'
      // The file as `jj file show` reads it: DiffPanel takes the marker width from it.
      mockFileShow.mockResolvedValue({ content: diffContent.split('\n').slice(4).map(l => l.slice(1)).join('\n') })
      const { container } = render(DiffPanel, { props: props({ splitView, diffContent, changedFiles: [mkFile('c.go', { conflict: true, conflict_sides: 2 })] }) })
      await settle()
      await open(container.querySelector('.conflict-line.conflict-snap-line .diff-line')!)
      expect(inline()?.textContent).toContain('c.go:5')
      expect(popup()).toBeNull()
    })

    it('pops up in a side-by-side diff', async () => {
      const { container } = render(DiffPanel, { props: mdProps({ splitView: true }) })
      await settle()
      await open(lineWith(container, 'para text'))
      expect(popup()).not.toBeNull()
      expect(inline()).toBeNull()
    })

    it('keeps the text when the line stops being hostable', async () => {
      mockFileShow.mockResolvedValue({ content: '# Title\n\npara text\n' })
      const { container } = render(DiffPanel, { props: mdProps() })
      await settle()
      await open(lineWith(container, 'para text'))
      await fireEvent.input(inline()!.querySelector('textarea')!, { target: { value: 'half a thought' } })
      await fireEvent.click(previewBtn(container)!)
      await settle()
      expect((popup()!.querySelector('textarea') as HTMLTextAreaElement).value).toBe('half a thought')
      // Closed and reopened elsewhere, it starts empty.
      await fireEvent.keyDown(popup()!, { key: 'Escape' })
      await vi.waitFor(() => expect(container.querySelector('[data-src-line="1"]')).not.toBeNull())
      await open(container.querySelector('[data-src-line="1"]')!)
      expect((popup()!.querySelector('textarea') as HTMLTextAreaElement).value).toBe('')
    })
  })

  describe('markdown preview persistence — file-actions.svelte.ts previewGen barrier', () => {
    const mdProps = (commitId: string, changeId: string) => props({
      diffTarget: target(commitId, changeId),
      diffContent: tinyDiff('README.md'),
      changedFiles: [mkFile('README.md')],
    })

    it('same changeId (snapshot/amend) → preview stays open, content refreshed at new commitId', async () => {
      mockFileShow.mockResolvedValue({ content: '# doc' })
      const { container, rerender } = render(DiffPanel, { props: mdProps('co-1', 'ch-X') })
      await settle()

      await fireEvent.click(previewBtn(container)!)
      await settle()
      expect(mockFileShow).toHaveBeenCalledWith('co-1', 'README.md')
      expect(previewBtn(container)?.textContent).toBe('Source')

      // SSE snapshot: new commit_id, SAME change_id.
      await rerender(mdProps('co-2', 'ch-X'))
      await settle()

      expect(previewBtn(container)?.textContent).toBe('Source')
      expect(mockFileShow).toHaveBeenCalledWith('co-2', 'README.md')
    })

    it('different changeId (j/k nav) → preview cleared', async () => {
      mockFileShow.mockResolvedValue({ content: '# doc' })
      const { container, rerender } = render(DiffPanel, { props: mdProps('co-1', 'ch-X') })
      await settle()

      await fireEvent.click(previewBtn(container)!)
      await settle()
      expect(previewBtn(container)?.textContent).toBe('Source')

      mockFileShow.mockClear()
      await rerender(mdProps('co-9', 'ch-Y'))
      await settle()

      expect(previewBtn(container)?.textContent).toBe('Preview')
      expect(mockFileShow).not.toHaveBeenCalled()
    })

    it('refresh in flight, j/k nav → stale refresh bounces (previewGen guard)', async () => {
      mockFileShow.mockResolvedValueOnce({ content: '# v1' })
      const { container, rerender } = render(DiffPanel, { props: mdProps('co-1', 'ch-X') })
      await settle()
      await fireEvent.click(previewBtn(container)!)
      await settle()

      let resolveRefresh!: (v: { content: string }) => void
      mockFileShow.mockReturnValueOnce(new Promise(r => { resolveRefresh = r }))
      await rerender(mdProps('co-2', 'ch-X'))
      await settle()
      expect(previewBtn(container)?.textContent).toBe('Source')

      // User navigates away mid-refresh.
      await rerender(mdProps('co-9', 'ch-Y'))
      await settle()
      expect(previewBtn(container)?.textContent).toBe('Preview')

      resolveRefresh({ content: '# v2' })
      await settle()
      // Gen guard: refresh result discarded, preview stays closed.
      expect(previewBtn(container)?.textContent).toBe('Preview')
    })

    it('user closes preview mid-refresh → does NOT resurrect (has-path guard)', async () => {
      mockFileShow.mockResolvedValueOnce({ content: '# v1' })
      const { container, rerender } = render(DiffPanel, { props: mdProps('co-1', 'ch-X') })
      await settle()
      await fireEvent.click(previewBtn(container)!)
      await settle()

      let resolveRefresh!: (v: { content: string }) => void
      mockFileShow.mockReturnValueOnce(new Promise(r => { resolveRefresh = r }))
      await rerender(mdProps('co-2', 'ch-X'))
      await settle()
      expect(previewBtn(container)?.textContent).toBe('Source')

      // User clicks Source → closePreview (no gen bump) while refresh in flight.
      await fireEvent.click(previewBtn(container)!)
      await settle()
      expect(previewBtn(container)?.textContent).toBe('Preview')

      resolveRefresh({ content: '# v2' })
      await settle()
      // has(path) guard: refresh result discarded, preview stays closed.
      expect(previewBtn(container)?.textContent).toBe('Preview')
    })

    it('refresh fileShow rejects (transient error) → preview stays open with stale content', async () => {
      mockFileShow.mockResolvedValueOnce({ content: '# doc' })
      const { container, rerender } = render(DiffPanel, { props: mdProps('co-1', 'ch-X') })
      await settle()
      await fireEvent.click(previewBtn(container)!)
      await settle()
      expect(previewBtn(container)?.textContent).toBe('Source')

      mockFileShow.mockRejectedValueOnce(new Error('WC lock'))
      await rerender(mdProps('co-2', 'ch-X'))
      await settle()

      // Briefly-stale beats vanished — keep showing old content.
      expect(previewBtn(container)?.textContent).toBe('Source')
    })
  })

  describe('quickResolve — one-click whole-file conflict resolution', () => {
    const mockFileWrite = api.fileWrite as Mock
    const mockMergeResolve = api.mergeResolve as Mock
    // jj Snapshot-style conflict: reconstructSides → ours="OURS", theirs="THEIRS".
    const conflictContent = [
      '<<<<<<<', '+++++++ s1', 'OURS', '------- base', 'BASE', '+++++++ s2', 'THEIRS', '>>>>>>>',
    ].join('\n')
    const quickBtn = (c: HTMLElement, label: string) =>
      [...c.querySelectorAll('.resolve-quick')].find(b => b.textContent?.trim() === label) as HTMLButtonElement | undefined
    const conflictProps = (o = {}) => props({ changedFiles: [mkFile('a.go', { conflict: true, conflict_sides: 2 })], ...o })

    it('renders Ours/Theirs only for single mutable targets (not multi/immutable)', async () => {
      const { container, rerender } = render(DiffPanel, { props: conflictProps() })
      await settle()
      expect(quickBtn(container, '◀ Ours')).toBeTruthy()
      expect(quickBtn(container, 'Theirs ▶')).toBeTruthy()

      // immutable → canMutateFiles false → buttons gone (only ⧉ Merge logic gated the same).
      await rerender(conflictProps({ diffTarget: target('co-A', 'ch-A', { immutable: true }) }))
      await settle()
      expect(quickBtn(container, '◀ Ours')).toBeFalsy()

      // multi-revision target → kind !== 'single' → canMutateFiles false → buttons gone.
      const multi: DiffTarget = { kind: 'multi', revset: 'co-A|co-B', commitIds: ['co-A', 'co-B'] }
      await rerender(conflictProps({ diffTarget: multi }))
      await settle()
      expect(quickBtn(container, '◀ Ours')).toBeFalsy()
    })

    it('"◀ Ours" on a non-@ target resolves via mergeResolve — @ does NOT move', async () => {
      // Strategy unification (conflict-resolve.ts): resolution no longer
      // auto-runs `jj edit` on non-@ targets. The write goes through
      // `jj resolve -r <commit_id>` (api.mergeResolve), leaving @ alone.
      mockFileShow.mockResolvedValue({ content: conflictContent })
      mockMergeResolve.mockResolvedValue({ output: '' })
      const onfilesaved = vi.fn()
      const { container } = render(DiffPanel, { props: conflictProps({ onfilesaved }) })
      await settle()

      await fireEvent.click(quickBtn(container, '◀ Ours')!)
      await settle()

      expect(mockEdit).not.toHaveBeenCalled()                 // @ untouched
      expect(mockFileWrite).not.toHaveBeenCalled()
      expect(mockMergeResolve).toHaveBeenCalledWith('ch-A', 'a.go', 'OURS', { baseCommitId: 'co-A' }, {})  // follows rewrites; guarded by what was read
      expect(onfilesaved).toHaveBeenCalled()
    })

    it('non-@ target in SSH mode (mergeResolve 501) → explicit jj-edit fallback + banner', async () => {
      // The only resolution path that still moves @ — and it says so.
      mockFileShow.mockResolvedValue({ content: conflictContent })
      mockMergeResolve.mockRejectedValue(new Error('merge-resolve requires local mode'))
      mockEdit.mockResolvedValue({ output: '' })
      mockFileWrite.mockResolvedValue({ ok: true })
      const onfilesaved = vi.fn()
      const { container } = render(DiffPanel, { props: conflictProps({ onfilesaved }) })
      await settle()

      await fireEvent.click(quickBtn(container, '◀ Ours')!)
      await settle()

      expect(mockEdit).toHaveBeenCalledWith('ch-A', false, {})            // fallback moves @ ...
      expect(mockFileWrite).toHaveBeenCalledWith('a.go', 'OURS', { expectChangeId: 'ch-A', baseCommitId: 'co-A' })
      expect(onfilesaved).toHaveBeenCalled()
      // ... and surfaces it — never silent.
      expect(container.querySelector('.edit-error-banner')?.textContent).toContain('working copy moved')
    })

    it('the open 3-pane merge shows its failed save itself, once', async () => {
      mockFileShow.mockResolvedValue({ content: conflictContent })
      mockFileWrite.mockRejectedValueOnce(new Error('disk full'))
      const { container } = render(DiffPanel, { props: conflictProps({ diffTarget: target('co-A', 'ch-A', { isWorkingCopy: true }) }) })
      await settle()
      await fireEvent.click([...container.querySelectorAll('.resolve-btn')].find(b => b.textContent?.includes('⧉ Merge'))!)
      await waitFor(() => container.querySelector('.merge-panel') !== null)
      await fireEvent.click([...container.querySelectorAll('.merge-toolbar button')].find(b => b.textContent?.trim().startsWith('Save'))!)
      await waitFor(() => container.querySelector('.merge-error') !== null)
      expect(container.querySelector('.merge-error')!.textContent).toContain('disk full')
      expect(container.querySelector('.edit-error-banner')).toBeNull()
    })

    it('"Theirs ▶" writes sides.theirs; no jj edit when target is @', async () => {
      mockFileShow.mockResolvedValue({ content: conflictContent })
      mockFileWrite.mockResolvedValue({ ok: true })
      const { container } = render(DiffPanel, {
        props: conflictProps({ diffTarget: target('co-A', 'ch-A', { isWorkingCopy: true }) }),
      })
      await settle()

      await fireEvent.click(quickBtn(container, 'Theirs ▶')!)
      await settle()

      expect(mockEdit).not.toHaveBeenCalled()                // already @
      expect(mockFileWrite).toHaveBeenCalledWith('a.go', 'THEIRS', { expectChangeId: 'ch-A', baseCommitId: 'co-A' })
    })

    it('hides resolve buttons while the file is open in the editor (bug_001 — no stale-buffer Save)', async () => {
      // Data-loss guard: resolving writes fresh content + reloads, but the reset
      // $effect is change_id-keyed and a resolve only bumps commit_id — so an
      // open editor's stale conflict-marker buffer would survive and a later
      // Save would re-introduce the resolved-away conflict. Gating on !editing
      // makes that click impossible.
      mockEdit.mockResolvedValue({ output: '' })
      mockFileShow.mockResolvedValue({ content: conflictContent })
      const { container } = render(DiffPanel, { props: conflictProps() })
      await settle()
      expect(quickBtn(container, '◀ Ours')).toBeTruthy()   // visible when not editing

      await fireEvent.click(editBtn(container)!)            // open in inline editor
      await settle()

      expect(quickBtn(container, '◀ Ours')).toBeFalsy()
      expect(quickBtn(container, 'Theirs ▶')).toBeFalsy()
    })

    it('unparseable conflict (N-way / git-style) → falls back to editor, no fileWrite', async () => {
      mockEdit.mockResolvedValue({ output: '' })
      // Git-style markers — reconstructSides returns null.
      mockFileShow.mockResolvedValue({ content: '<<<<<<< ours\nA\n=======\nB\n>>>>>>> theirs\n' })
      mockFileWrite.mockResolvedValue({ ok: true })
      const { container } = render(DiffPanel, { props: conflictProps() })
      await settle()

      await fireEvent.click(quickBtn(container, '◀ Ours')!)
      await settle()

      expect(mockFileWrite).not.toHaveBeenCalled()           // no blind write of bad content
    })

    it('conflict-ONLY file: N-way fallback opens the inline editor, not a dead-end (bug_003)', async () => {
      // conflicted.go is conflicted but absent from the diff (a.go is the diff) →
      // must render the editor too, or openFileEditor (the N-way fallback) sets
      // editingFiles and nothing appears.
      mockEdit.mockResolvedValue({ output: '' })
      // Git-style markers → reconstructSides null → fallback. Serves both the
      // conflictFetch display-load and quickResolve's re-fetch.
      mockFileShow.mockResolvedValue({ content: '<<<<<<< ours\nA\n=======\nB\n>>>>>>> theirs\n' })
      mockFileWrite.mockResolvedValue({ ok: true })
      const onfilesaved = vi.fn()
      const { container } = render(DiffPanel, {
        props: props({
          diffTarget: target('co-A', 'ch-A', { isWorkingCopy: true }),
          changedFiles: [mkFile('a.go'), mkFile('conflicted.go', { conflict: true, conflict_sides: 2 })],
          onfilesaved,
        }),
      })
      await settle()

      const fileEl = container.querySelector('[data-file-path="conflicted.go"]') as HTMLElement
      expect(fileEl).toBeTruthy()                              // conflict-only file rendered
      const ours = [...fileEl.querySelectorAll('.resolve-quick')].find(b => b.textContent?.trim() === '◀ Ours') as HTMLButtonElement
      expect(ours).toBeTruthy()

      await fireEvent.click(ours)
      await settle()

      // Fallback: no blind write, and the actual EDITING SURFACE renders — not
      // just the Save button. Asserting `.split-editor` (the editor column) is
      // the real check: conflicted files force unified view, so if that won over
      // editing the editor column would never mount → editorRef undefined → Save
      // permanently disabled. (The Save button alone gates on `editing`, so it
      // appeared even when the surface was a dead-end — the false-confidence trap.)
      expect(mockFileWrite).not.toHaveBeenCalled()
      expect(fileEl.querySelector('.split-editor')).toBeTruthy()
    })

    it('modify/delete conflict: taking the deleted (empty) side is jj\'s own :theirs — no zero-byte fileWrite', async () => {
      // jj's default "diff" marker style materializes the deleted side as a
      // %%%%%%% section whose lines are all '-'-prefixed → reconstructSides
      // yields '' for that side, as it does for a side that emptied the file.
      // Writing '' would "resolve" to an empty file (M with the empty blob, not
      // D); jj's :theirs deletes or empties it as that side has it.
      const deleteConflictContent = [
        '<<<<<<< Conflict 1 of 1',
        '+++++++ Contents of side #1',
        'OURS',
        '%%%%%%% Changes from base to side #2',
        '-BASE',
        '>>>>>>> Conflict 1 of 1 ends',
      ].join('\n')
      mockFileShow.mockResolvedValue({ content: deleteConflictContent })
      mockFileWrite.mockResolvedValue({ ok: true })
      const mockResolveSide = api.resolveSide as Mock
      mockResolveSide.mockReset().mockResolvedValue({ output: '', commit_id: 'co-B' })
      const { container } = render(DiffPanel, {
        props: conflictProps({ diffTarget: target('co-A', 'ch-A', { isWorkingCopy: true }) }),
      })
      await settle()

      await fireEvent.click(quickBtn(container, 'Theirs ▶')!)
      await settle()

      expect(mockFileWrite).not.toHaveBeenCalled()
      expect(mockResolveSide).toHaveBeenCalledWith('ch-A', 'a.go', 'theirs', { baseCommitId: 'co-A' }, {})
      expect(container.querySelector('.edit-error-banner')).toBeNull()
    })

    it.each([true, false])('an open editor survives every view change, unasked (split=%s)', async (start) => {
      mockFileShow.mockResolvedValue({ content: 'line1\nline2\n' })
      const p = (over = {}) => props({ diffTarget: target('co-A', 'ch-A', { isWorkingCopy: true }), diffContent: tinyDiff('a.go') + tinyDiff('b.go'), changedFiles: [mkFile('a.go'), mkFile('b.go')], splitView: start, ...over })
      const { container, rerender } = render(DiffPanel, { props: p(), context: new Map([[UNSAVED_KEY, createUnsaved()]]) })
      await settle()
      await fireEvent.click(editBtn(container)!)
      // The editor is lazy-loaded ({#await import('./FileEditor.svelte')} in
      // DiffFileView): a cold import takes longer than settle()'s two
      // macrotasks, so wait for it rather than rely on an earlier test having
      // loaded the module (run alone, or after a reorder, the editor wasn't
      // there yet).
      await waitFor(() => container.querySelector('.cm-editor') !== null)
      const el = container.querySelector('.cm-editor') as HTMLElement
      EditorView.findFromDOM(el)!.dispatch({ changes: { from: 0, insert: 'MINE' } })
      const confirmSpy = vi.spyOn(window, 'confirm').mockReturnValue(false)
      const kept = () => {
        expect(container.querySelector('.cm-editor')).toBe(el)
        expect(EditorView.findFromDOM(el)!.state.doc.toString()).toContain('MINE')
      }
      await fireEvent.click(container.querySelector('[aria-label^="Switch to "]')!) // this window's toggle
      await settle(); kept()
      await rerender(p({ splitView: !start }))                                       // another window's setting
      await settle(); kept()
      const other = container.querySelector('[data-file-path="b.go"]')!
      expect(other.querySelector('.split-left') !== null).toBe(!start) // other files still follow it
      await rerender(p({ splitView: start, hunkReview: { selected: new Set(), cursor: null, toggle: () => {} } }))
      await settle(); kept()
      expect(confirmSpy).not.toHaveBeenCalled()
      confirmSpy.mockRestore()
    })
  })

  // App's Escape fallback asks closeComparePicker() whether a picker took the
  // Escape. ⧉ Merge replaces the whole diff while the picker's path stays set,
  // so an answer copied from the path (or the template's conditions) said yes
  // with no picker on screen, and that Escape closed nothing visible.
  describe('closeComparePicker — App Escape fallback', () => {
    const CONFLICT = '<<<<<<< conflict 1 of 1\n%%%%%%% diff from: base\n-base\n+mine\n+++++++ side 2\ntheirs\n>>>>>>> conflict 1 of 1 ends\n'
    const conflictDiff = 'diff --git a/c.go b/c.go\n--- a/c.go\n+++ b/c.go\n@@ -0,0 +1,7 @@\n' + CONFLICT.split('\n').slice(0, -1).map(l => '+' + l).join('\n') + '\n'

    it('answers only while a picker is mounted, not while ⧉ Merge covers it', async () => {
      mockFileShow.mockResolvedValue({ content: CONFLICT })
      const oncontextmenu = vi.fn()
      const { container, component } = render(DiffPanel, { props: props({
        diffContent: tinyDiff('b.go') + conflictDiff,
        changedFiles: [mkFile('b.go'), mkFile('c.go', { conflict: true, conflict_sides: 2 })],
        oncontextmenu,
      }) })
      await settle()
      expect(component.closeComparePicker()).toBe(false) // nothing open

      // Right-click b.go's header → Compare to…
      await fireEvent.contextMenu(container.querySelector('[data-file-path="b.go"] .diff-file-header')!)
      const items = oncontextmenu.mock.calls.at(-1)![0] as { label?: string; action?: () => void }[]
      items.find(i => i.label === 'Compare to…')!.action!()
      await settle()
      expect(container.querySelector('.fcp-root')).not.toBeNull()

      // ⧉ Merge on c.go takes over the panel: the picker is gone from the DOM.
      const mergeBtn = [...container.querySelectorAll('[data-file-path="c.go"] .resolve-btn')].find(b => b.textContent?.includes('Merge'))!
      await fireEvent.click(mergeBtn)
      await vi.waitFor(() => expect(container.querySelector('.merge-panel')).not.toBeNull())
      expect(container.querySelector('.fcp-root')).toBeNull()
      expect(component.closeComparePicker()).toBe(false)

      // Cancel the merge: the diff and the still-open picker come back.
      await fireEvent.click(container.querySelector('.merge-panel button[title="Cancel (Esc)"]')!)
      await vi.waitFor(() => expect(container.querySelector('.fcp-root')).not.toBeNull())
      expect(component.closeComparePicker()).toBe(true)
      await settle()
      expect(container.querySelector('.fcp-root')).toBeNull()
    })
  })
})
