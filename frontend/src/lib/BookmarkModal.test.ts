import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen, fireEvent, waitFor } from '@testing-library/svelte'
import BookmarkModal from './BookmarkModal.svelte'
import { tick } from 'svelte'

vi.mock('./api', () => ({
  api: {
    bookmarks: vi.fn(),
  },
}))

import { api } from './api'
import type { Bookmark } from './api'
import { config } from './config.svelte'

const mockBookmarks = api.bookmarks as ReturnType<typeof vi.fn>

function makeBookmark(overrides: Partial<Bookmark> = {}): Bookmark {
  return {
    name: 'main',
    local: undefined,
    remotes: undefined,
    conflict: false,
    synced: false,
    commit_id: 'aaa111',
    ...overrides,
  }
}

function defaultProps(overrides: Record<string, unknown> = {}) {
  return {
    open: true,
    currentCommitId: 'bbb222',
    filterBookmark: '',
    onexecute: vi.fn(),
    ...overrides,
  }
}

// Two macrotasks: createLoader defers loading=true via setTimeout(0), and
// mockResolvedValue settles in microtask. Covers both fetch-resolved and
// loading-never-flipped (cache-hit-like) paths.
async function renderSettled(props: ReturnType<typeof defaultProps>) {
  const r = render(BookmarkModal, { props })
  await new Promise(res => setTimeout(res, 0))
  await new Promise(res => setTimeout(res, 0))
  return r
}

function modal(): HTMLElement {
  return document.querySelector('.modal')!
}

function items(): NodeListOf<Element> {
  return document.querySelectorAll('.bm-item')
}

function footer(): string {
  return document.querySelector('.key-footer')!.textContent ?? ''
}

describe('BookmarkModal', () => {
  beforeEach(() => {
    mockBookmarks.mockReset()
    // recentActions persists in the config singleton across tests in this
    // file — earlier tests' record() calls would otherwise leak into the
    // sort-priority assertions.
    config.recentActions = {}
  })

  describe('rendering — one row per bookmark', () => {
    it('renders N rows for N bookmarks, not N × actions', async () => {
      mockBookmarks.mockResolvedValue([
        makeBookmark({ name: 'alpha' }),
        makeBookmark({ name: 'beta' }),
        makeBookmark({ name: 'gamma' }),
      ])
      await renderSettled(defaultProps())
      expect(items()).toHaveLength(3)
    })

    it('bookmark at current commit shows "→ here" and dims move hint', async () => {
      mockBookmarks.mockResolvedValue([makeBookmark({ name: 'feat', commit_id: 'same' })])
      await renderSettled(defaultProps({ currentCommitId: 'same' }))
      expect(screen.getByText('→ here')).toBeInTheDocument()
      const moveHint = screen.getByText('move here').closest('span')
      expect(moveHint).toHaveClass('dim')
    })

    it('bookmark elsewhere shows short commit id', async () => {
      mockBookmarks.mockResolvedValue([makeBookmark({ name: 'feat', commit_id: 'deadbeef1234' })])
      await renderSettled(defaultProps({ currentCommitId: 'other' }))
      expect(screen.getByText('deadbeef')).toBeInTheDocument()
    })

    it('tracked remote bookmark shows tracked badge', async () => {
      mockBookmarks.mockResolvedValue([
        makeBookmark({ name: 'feat', remotes: [{ remote: 'origin', commit_id: 'x', description: '', author_name: '', author_email: '', commit_ts: 0, mine: false, tracked: true, ahead: 0, behind: 0 }] }),
      ])
      await renderSettled(defaultProps())
      expect(screen.getByText('⊙ origin')).toBeInTheDocument()
    })

    it('conflict bookmark shows conflict badge', async () => {
      mockBookmarks.mockResolvedValue([makeBookmark({ name: 'feat', conflict: true })])
      await renderSettled(defaultProps())
      expect(screen.getByText('conflict')).toBeInTheDocument()
    })

    it('footer shows which remote t operates on', async () => {
      mockBookmarks.mockResolvedValue([
        makeBookmark({ name: 'feat', remotes: [{ remote: 'upstream', commit_id: 'x', description: '', author_name: '', author_email: '', commit_ts: 0, mine: false, tracked: true, ahead: 0, behind: 0 }] }),
      ])
      await renderSettled(defaultProps())
      expect(footer()).toContain('untrack')
      expect(footer()).toContain('(upstream)')
    })
  })

  describe('sort priority — conflict > recently used > nearby', () => {
    const DAY = 24 * 60 * 60 * 1000

    function names(): string[] {
      return Array.from(items()).map(el => el.querySelector('.bm-name')?.textContent ?? '')
    }

    it('recently used bookmarks sort first, most recent on top', async () => {
      mockBookmarks.mockResolvedValue([
        makeBookmark({ name: 'alpha', commit_id: 'a1' }),
        makeBookmark({ name: 'beta', commit_id: 'b1' }),
        makeBookmark({ name: 'gamma', commit_id: 'c1' }),
      ])
      config.recentActions = { 'bookmark-modal': { beta: Date.now() - 1000, gamma: Date.now() - 5000 } }
      await renderSettled(defaultProps())
      expect(names()).toEqual(['beta', 'gamma', 'alpha'])
    })

    it('nearby bookmarks rank by row distance from the selected revision', async () => {
      mockBookmarks.mockResolvedValue([
        makeBookmark({ name: 'far', commit_id: 'r5' }),
        makeBookmark({ name: 'close', commit_id: 'r2' }),
        makeBookmark({ name: 'offlog', commit_id: 'zz' }),
      ])
      await renderSettled(defaultProps({
        currentCommitId: 'r1',
        logOrder: ['r0', 'r1', 'r2', 'r3', 'r4', 'r5'],
      }))
      expect(names()).toEqual(['close', 'far', 'offlog'])
    })

    it('last-used times that land late leave the rows where they are', async () => {
      mockBookmarks.mockResolvedValue([makeBookmark({ name: 'alpha' }), makeBookmark({ name: 'beta' })])
      await renderSettled(defaultProps())
      expect(names()).toEqual(['alpha', 'beta'])
      config.recentActions = { 'bookmark-modal': { beta: Date.now() } }
      await tick()
      expect(names()).toEqual(['alpha', 'beta'])
    })

    it('entries older than the recent window do not outrank nearby bookmarks', async () => {
      mockBookmarks.mockResolvedValue([
        makeBookmark({ name: 'stale', commit_id: 'far' }),
        makeBookmark({ name: 'near', commit_id: 'n1' }),
      ])
      config.recentActions = { 'bookmark-modal': { stale: Date.now() - 30 * DAY } }
      await renderSettled(defaultProps({
        currentCommitId: 'cur',
        logOrder: ['n1', 'cur', 'x1', 'x2', 'far'],
      }))
      expect(names()).toEqual(['near', 'stale'])
    })

    it('conflicted bookmarks stay above recent and nearby ones', async () => {
      mockBookmarks.mockResolvedValue([
        makeBookmark({ name: 'recent', commit_id: 'r2' }),
        makeBookmark({ name: 'broken', conflict: true, commit_id: '' }),
      ])
      config.recentActions = { 'bookmark-modal': { recent: Date.now() } }
      await renderSettled(defaultProps({ currentCommitId: 'r1', logOrder: ['r1', 'r2'] }))
      expect(names()).toEqual(['broken', 'recent'])
    })

    it('executing an op stamps the bookmark with a last-used timestamp', async () => {
      mockBookmarks.mockResolvedValue([makeBookmark({ name: 'feat', commit_id: 'aaa' })])
      const before = Date.now()
      await renderSettled(defaultProps({ currentCommitId: 'other' }))
      await fireEvent.keyDown(modal(), { key: 'Enter' })
      expect(config.recentActions['bookmark-modal'].feat).toBeGreaterThanOrEqual(before)
    })
  })

  describe('focus on open', () => {
    it('focuses the modal (not the input) after mount', async () => {
      // Regression guard: modalEl?.focus() in the effect body runs before
      // {#if open} mounts → modalEl is undefined → optional chaining eats it
      // → action keys dead. tick() wrapper fixes this.
      mockBookmarks.mockResolvedValue([makeBookmark({ name: 'feat' })])
      await renderSettled(defaultProps())
      expect(document.activeElement).toBe(modal())
    })
  })

  describe('double-press confirmation for destructive ops', () => {
    it('first d arms, second d fires delete', async () => {
      const onexecute = vi.fn()
      mockBookmarks.mockResolvedValue([
        makeBookmark({ name: 'feat', local: { remote: '.', commit_id: 'x', description: '', author_name: '', author_email: '', commit_ts: 0, mine: false, tracked: false, ahead: 0, behind: 0 } }),
      ])
      await renderSettled(defaultProps({ onexecute }))

      await fireEvent.keyDown(modal(), { key: 'd' })
      expect(onexecute).not.toHaveBeenCalled()
      expect(footer()).toContain('again to delete')
      expect(footer()).toContain('feat')

      await fireEvent.keyDown(modal(), { key: 'd' })
      expect(onexecute).toHaveBeenCalledWith({ action: 'delete', bookmark: 'feat' })
    })

    it('first f arms, second f fires forget', async () => {
      const onexecute = vi.fn()
      mockBookmarks.mockResolvedValue([makeBookmark({ name: 'feat' })])
      await renderSettled(defaultProps({ onexecute }))

      await fireEvent.keyDown(modal(), { key: 'f' })
      expect(onexecute).not.toHaveBeenCalled()
      expect(footer()).toContain('again to forget')

      await fireEvent.keyDown(modal(), { key: 'f' })
      expect(onexecute).toHaveBeenCalledWith({ action: 'forget', bookmark: 'feat' })
    })

    it('untrack requires confirmation', async () => {
      const onexecute = vi.fn()
      mockBookmarks.mockResolvedValue([
        makeBookmark({ name: 'feat', remotes: [{ remote: 'origin', commit_id: 'x', description: '', author_name: '', author_email: '', commit_ts: 0, mine: false, tracked: true, ahead: 0, behind: 0 }] }),
      ])
      await renderSettled(defaultProps({ onexecute }))

      await fireEvent.keyDown(modal(), { key: 't' })
      expect(onexecute).not.toHaveBeenCalled()
      expect(footer()).toContain('again to untrack')
      expect(footer()).toContain('feat@origin')

      await fireEvent.keyDown(modal(), { key: 't' })
      expect(onexecute).toHaveBeenCalledWith({ action: 'untrack', bookmark: 'feat', remote: 'origin' })
    })

    it('track does NOT require confirmation (non-destructive)', async () => {
      const onexecute = vi.fn()
      mockBookmarks.mockResolvedValue([
        makeBookmark({ name: 'feat', remotes: [{ remote: 'origin', commit_id: 'x', description: '', author_name: '', author_email: '', commit_ts: 0, mine: false, tracked: false, ahead: 0, behind: 0 }] }),
      ])
      await renderSettled(defaultProps({ onexecute }))

      await fireEvent.keyDown(modal(), { key: 't' })
      expect(onexecute).toHaveBeenCalledWith({ action: 'track', bookmark: 'feat', remote: 'origin' })
    })

    it('j/k disarms', async () => {
      const onexecute = vi.fn()
      mockBookmarks.mockResolvedValue([
        makeBookmark({ name: 'alpha', local: { remote: '.', commit_id: 'x', description: '', author_name: '', author_email: '', commit_ts: 0, mine: false, tracked: false, ahead: 0, behind: 0 } }),
        makeBookmark({ name: 'beta', local: { remote: '.', commit_id: 'x', description: '', author_name: '', author_email: '', commit_ts: 0, mine: false, tracked: false, ahead: 0, behind: 0 } }),
      ])
      await renderSettled(defaultProps({ onexecute }))

      await fireEvent.keyDown(modal(), { key: 'd' }) // arm on alpha
      await fireEvent.keyDown(modal(), { key: 'j' }) // move to beta — disarms
      await fireEvent.keyDown(modal(), { key: 'd' }) // re-arms on beta, doesn't fire
      expect(onexecute).not.toHaveBeenCalled()
      expect(footer()).toContain('beta') // confirmation is for beta, not alpha
    })

    it('Escape disarms without closing', async () => {
      mockBookmarks.mockResolvedValue([
        makeBookmark({ name: 'feat', local: { remote: '.', commit_id: 'x', description: '', author_name: '', author_email: '', commit_ts: 0, mine: false, tracked: false, ahead: 0, behind: 0 } }),
      ])
      await renderSettled(defaultProps())

      await fireEvent.keyDown(modal(), { key: 'd' })
      expect(footer()).toContain('again to delete')

      await fireEvent.keyDown(modal(), { key: 'Escape' })
      expect(modal()).not.toBeNull() // still open
      expect(footer()).not.toContain('again')
    })

    it('pressing a different action key disarms and re-arms', async () => {
      const onexecute = vi.fn()
      mockBookmarks.mockResolvedValue([
        makeBookmark({ name: 'feat', local: { remote: '.', commit_id: 'x', description: '', author_name: '', author_email: '', commit_ts: 0, mine: false, tracked: false, ahead: 0, behind: 0 } }),
      ])
      await renderSettled(defaultProps({ onexecute }))

      await fireEvent.keyDown(modal(), { key: 'd' })
      expect(footer()).toContain('again to delete')

      await fireEvent.keyDown(modal(), { key: 'f' }) // different key → disarm d, arm f
      expect(onexecute).not.toHaveBeenCalled()
      expect(footer()).toContain('again to forget')
    })

    it('mousemove to a different row disarms', async () => {
      const onexecute = vi.fn()
      mockBookmarks.mockResolvedValue([
        makeBookmark({ name: 'alpha', local: { remote: '.', commit_id: 'x', description: '', author_name: '', author_email: '', commit_ts: 0, mine: false, tracked: false, ahead: 0, behind: 0 } }),
        makeBookmark({ name: 'beta' }),
      ])
      await renderSettled(defaultProps({ onexecute }))

      await fireEvent.keyDown(modal(), { key: 'd' })
      await fireEvent.mouseMove(items()[1])
      expect(footer()).not.toContain('again')
    })

    it('Enter (move) does NOT require confirmation', async () => {
      const onexecute = vi.fn()
      mockBookmarks.mockResolvedValue([makeBookmark({ name: 'feat', commit_id: 'aaa' })])
      await renderSettled(defaultProps({ currentCommitId: 'bbb', onexecute }))

      await fireEvent.keyDown(modal(), { key: 'Enter' })
      expect(onexecute).toHaveBeenCalledWith({ action: 'move', bookmark: 'feat' })
    })

    it('a (advance) fires on single press — jj refuses backwards, so no gate needed', async () => {
      const onexecute = vi.fn()
      mockBookmarks.mockResolvedValue([makeBookmark({ name: 'feat', commit_id: 'aaa' })])
      await renderSettled(defaultProps({ currentCommitId: 'bbb', onexecute }))

      await fireEvent.keyDown(modal(), { key: 'a' })
      expect(onexecute).toHaveBeenCalledWith({ action: 'advance', bookmark: 'feat' })
    })

    it('a disarms a pending destructive confirmation', async () => {
      const onexecute = vi.fn()
      mockBookmarks.mockResolvedValue([makeBookmark({ name: 'feat', local: { remote: '.', commit_id: 'x', description: '', author_name: '', author_email: '', commit_ts: 0, mine: false, tracked: false, ahead: 0, behind: 0 }, commit_id: 'aaa' })])
      await renderSettled(defaultProps({ currentCommitId: 'bbb', onexecute }))

      await fireEvent.keyDown(modal(), { key: 'd' }) // arm delete
      expect(footer()).toContain('again to delete')
      await fireEvent.keyDown(modal(), { key: 'a' }) // disarms + fires advance
      expect(onexecute).toHaveBeenCalledWith({ action: 'advance', bookmark: 'feat' })
      expect(onexecute).toHaveBeenCalledTimes(1)
    })
  })

  // ⌘A / ⌘D / ⌘F are the browser's (select all, bookmark the page, find).
  // The modal used to read them as bare a/d/f: ⌘A advanced the bookmark,
  // and a second ⌘D deleted it.
  describe('modifier chords are not actions', () => {
    const local = { remote: '.', commit_id: 'x', description: '', author_name: '', author_email: '', commit_ts: 0, mine: false, tracked: false, ahead: 0, behind: 0 }
    const chords = ['ctrlKey', 'metaKey', 'altKey'] as const

    it.each(chords)('%s with d, f or a twice fires nothing and leaves the key to the browser', async (mod) => {
      const onexecute = vi.fn()
      mockBookmarks.mockResolvedValue([makeBookmark({ name: 'feat', local, commit_id: 'aaa' })])
      await renderSettled(defaultProps({ currentCommitId: 'bbb', onexecute }))
      for (const key of ['d', 'd', 'f', 'f', 'a', 'a']) {
        const ev = new KeyboardEvent('keydown', { key, [mod]: true, cancelable: true, bubbles: true })
        modal().dispatchEvent(ev)
        expect(ev.defaultPrevented).toBe(false)
      }
      await tick()
      expect(onexecute).not.toHaveBeenCalled()
      expect(footer()).not.toContain('again to')
    })

    it.each(chords)('%s chord disarms a pending delete', async (mod) => {
      const onexecute = vi.fn()
      mockBookmarks.mockResolvedValue([makeBookmark({ name: 'feat', local })])
      await renderSettled(defaultProps({ onexecute }))
      await fireEvent.keyDown(modal(), { key: 'd' })
      expect(footer()).toContain('again to delete')
      await fireEvent.keyDown(modal(), { key: 'd', [mod]: true })
      expect(footer()).not.toContain('again to delete')
      await fireEvent.keyDown(modal(), { key: 'd' }) // arms again, doesn't fire
      expect(onexecute).not.toHaveBeenCalled()
    })
  })

  describe('action availability guards', () => {
    it('Enter is no-op when bookmark already at current commit', async () => {
      const onexecute = vi.fn()
      mockBookmarks.mockResolvedValue([makeBookmark({ name: 'feat', commit_id: 'same' })])
      await renderSettled(defaultProps({ currentCommitId: 'same', onexecute }))

      await fireEvent.keyDown(modal(), { key: 'Enter' })
      expect(onexecute).not.toHaveBeenCalled()
    })

    it('a is no-op when bookmark already at current commit (same gate as move)', async () => {
      const onexecute = vi.fn()
      mockBookmarks.mockResolvedValue([makeBookmark({ name: 'feat', commit_id: 'same' })])
      await renderSettled(defaultProps({ currentCommitId: 'same', onexecute }))

      await fireEvent.keyDown(modal(), { key: 'a' })
      expect(onexecute).not.toHaveBeenCalled()
    })

    it('d is no-op for remote-only bookmark', async () => {
      const onexecute = vi.fn()
      mockBookmarks.mockResolvedValue([makeBookmark({ name: 'feat', local: undefined })])
      await renderSettled(defaultProps({ onexecute }))

      await fireEvent.keyDown(modal(), { key: 'd' })
      await fireEvent.keyDown(modal(), { key: 'd' })
      expect(onexecute).not.toHaveBeenCalled()
      expect(footer()).not.toContain('again') // never even armed
    })

    it('t is no-op for a bookmark with no remotes entries', async () => {
      // trackOptions only offers toggles for remotes the bookmark EXISTS on.
      // Local-only bookmarks (never pushed) → nothing to track against. The
      // old speculative "offer track for any configured remote" path was a
      // lying menu entry — jj would warn "No matching remotes" and no-op.
      const onexecute = vi.fn()
      mockBookmarks.mockResolvedValue([
        makeBookmark({ name: 'feat', local: { remote: '.', commit_id: 'x', description: '', author_name: '', author_email: '', commit_ts: 0, mine: false, tracked: false, ahead: 0, behind: 0 } }),
      ])
      await renderSettled(defaultProps({ onexecute }))

      await fireEvent.keyDown(modal(), { key: 't' })
      await fireEvent.keyDown(modal(), { key: 't' })
      expect(onexecute).not.toHaveBeenCalled()
    })

    it('t opens submenu when bookmark exists on multiple remotes', async () => {
      const onexecute = vi.fn()
      const ontrackmenu = vi.fn()
      mockBookmarks.mockResolvedValue([
        makeBookmark({ name: 'main', remotes: [
          { remote: 'origin', commit_id: 'x', description: '', author_name: '', author_email: '', commit_ts: 0, mine: false, tracked: true, ahead: 0, behind: 0 },
          { remote: 'upstream', commit_id: 'y', description: '', author_name: '', author_email: '', commit_ts: 0, mine: false, tracked: false, ahead: 0, behind: 0 },
        ] }),
      ])
      await renderSettled(defaultProps({ onexecute, ontrackmenu }))

      await fireEvent.keyDown(modal(), { key: 't' })
      expect(onexecute).not.toHaveBeenCalled()
      expect(ontrackmenu).toHaveBeenCalledTimes(1)
      const [bm, opts] = ontrackmenu.mock.calls[0]
      expect(bm.name).toBe('main')
      expect(opts).toEqual([
        { action: 'untrack', remote: 'origin' },
        { action: 'track', remote: 'upstream' },
      ])
    })
  })

  describe('mouse interaction', () => {
    it('mousemove changes selection', async () => {
      mockBookmarks.mockResolvedValue([
        makeBookmark({ name: 'alpha' }),
        makeBookmark({ name: 'beta' }),
      ])
      await renderSettled(defaultProps())

      expect(items()[0]).toHaveClass('bm-item-active')
      await fireEvent.mouseMove(items()[1])
      expect(items()[1]).toHaveClass('bm-item-active')
    })

    it('click fires move', async () => {
      const onexecute = vi.fn()
      mockBookmarks.mockResolvedValue([makeBookmark({ name: 'feat', commit_id: 'aaa' })])
      await renderSettled(defaultProps({ currentCommitId: 'bbb', onexecute }))

      await fireEvent.click(items()[0])
      expect(onexecute).toHaveBeenCalledWith({ action: 'move', bookmark: 'feat' })
    })

    it('click is no-op when bookmark already here', async () => {
      const onexecute = vi.fn()
      mockBookmarks.mockResolvedValue([makeBookmark({ name: 'feat', commit_id: 'same' })])
      await renderSettled(defaultProps({ currentCommitId: 'same', onexecute }))

      await fireEvent.click(items()[0])
      expect(onexecute).not.toHaveBeenCalled()
    })
  })

  describe('navigation + filter', () => {
    it('j/k move selection', async () => {
      mockBookmarks.mockResolvedValue([
        makeBookmark({ name: 'alpha' }),
        makeBookmark({ name: 'beta' }),
      ])
      await renderSettled(defaultProps())

      expect(items()[0]).toHaveClass('bm-item-active')
      await fireEvent.keyDown(modal(), { key: 'j' })
      expect(items()[1]).toHaveClass('bm-item-active')
      await fireEvent.keyDown(modal(), { key: 'k' })
      expect(items()[0]).toHaveClass('bm-item-active')
    })

    it('action keys are inert while typing in filter', async () => {
      const onexecute = vi.fn()
      mockBookmarks.mockResolvedValue([makeBookmark({ name: 'feat' })])
      await renderSettled(defaultProps({ onexecute }))

      const input = screen.getByPlaceholderText('Filter...')
      await fireEvent.focus(input)
      await fireEvent.keyDown(modal(), { key: 'f' })
      await fireEvent.keyDown(modal(), { key: 'f' })
      expect(onexecute).not.toHaveBeenCalled()
    })

    it('Enter fires move even while input is focused', async () => {
      // Pin: filter-then-Enter is a natural flow. Enter is above the
      // inputFocused gate deliberately.
      const onexecute = vi.fn()
      mockBookmarks.mockResolvedValue([makeBookmark({ name: 'feat', commit_id: 'aaa' })])
      await renderSettled(defaultProps({ currentCommitId: 'bbb', onexecute }))

      await fireEvent.focus(screen.getByPlaceholderText('Filter...'))
      await fireEvent.keyDown(modal(), { key: 'Enter' })
      expect(onexecute).toHaveBeenCalledWith({ action: 'move', bookmark: 'feat' })
    })

    it('/ focuses the filter input', async () => {
      mockBookmarks.mockResolvedValue([makeBookmark({ name: 'feat' })])
      await renderSettled(defaultProps())

      const input = screen.getByPlaceholderText('Filter...') as HTMLInputElement
      expect(document.activeElement).not.toBe(input)

      await fireEvent.keyDown(modal(), { key: '/' })
      expect(document.activeElement).toBe(input)
    })

    it('ArrowDown from focused input blurs it and moves selection', async () => {
      mockBookmarks.mockResolvedValue([
        makeBookmark({ name: 'alpha' }),
        makeBookmark({ name: 'beta' }),
      ])
      await renderSettled(defaultProps())

      const input = screen.getByPlaceholderText('Filter...') as HTMLInputElement
      input.focus() // real focus, not fireEvent.focus — we need activeElement to move
      expect(document.activeElement).toBe(input)

      await fireEvent.keyDown(modal(), { key: 'ArrowDown' })
      expect(document.activeElement).toBe(modal())
      expect(items()[1]).toHaveClass('bm-item-active')
    })

    it('filter narrows by bookmark name', async () => {
      mockBookmarks.mockResolvedValue([
        makeBookmark({ name: 'feature-auth' }),
        makeBookmark({ name: 'bugfix-login' }),
      ])
      await renderSettled(defaultProps())

      const input = screen.getByPlaceholderText('Filter...')
      await fireEvent.input(input, { target: { value: 'auth' } })

      await waitFor(() => {
        expect(items()).toHaveLength(1)
        expect(screen.getByText('feature-auth')).toBeInTheDocument()
      })
    })

    it('filterBookmark prop pre-filters to one bookmark; action keys work', async () => {
      // Badge-click flow: click bookmark in RevisionHeader → modal opens
      // pre-filtered → press f to forget.
      const onexecute = vi.fn()
      mockBookmarks.mockResolvedValue([
        makeBookmark({ name: 'alpha' }),
        makeBookmark({ name: 'beta' }),
      ])
      await renderSettled(defaultProps({ filterBookmark: 'alpha', onexecute }))

      expect(items()).toHaveLength(1)
      await fireEvent.keyDown(modal(), { key: 'f' })
      await fireEvent.keyDown(modal(), { key: 'f' })
      expect(onexecute).toHaveBeenCalledWith({ action: 'forget', bookmark: 'alpha' })
    })

    it('Escape with non-empty query clears it — regardless of input focus', async () => {
      // Regression guard: old code checked `inInput && query`, so typing
      // then ArrowDown then Escape closed immediately with filter lost.
      mockBookmarks.mockResolvedValue([makeBookmark({ name: 'feat' })])
      await renderSettled(defaultProps())

      const input = screen.getByPlaceholderText('Filter...') as HTMLInputElement
      await fireEvent.focus(input)
      await fireEvent.input(input, { target: { value: 'x' } })
      await fireEvent.keyDown(modal(), { key: 'ArrowDown' }) // leave input
      await fireEvent.keyDown(modal(), { key: 'Escape' })

      expect(input.value).toBe('')
      expect(modal()).not.toBeNull() // still open
    })

    it('Escape with empty query and no armed key closes', async () => {
      mockBookmarks.mockResolvedValue([makeBookmark({ name: 'feat' })])
      await renderSettled(defaultProps())

      await fireEvent.keyDown(modal(), { key: 'Escape' })
      expect(modal()).toBeNull()
    })
  })

  describe('footer hints react to selection', () => {
    it('track hint label flips between track/untrack per selected bookmark', async () => {
      mockBookmarks.mockResolvedValue([
        makeBookmark({ name: 'alpha', remotes: [{ remote: 'origin', commit_id: 'x', description: '', author_name: '', author_email: '', commit_ts: 0, mine: false, tracked: true, ahead: 0, behind: 0 }] }),
        makeBookmark({ name: 'beta', remotes: [{ remote: 'origin', commit_id: 'x', description: '', author_name: '', author_email: '', commit_ts: 0, mine: false, tracked: false, ahead: 0, behind: 0 }] }),
      ])
      await renderSettled(defaultProps())

      expect(footer()).toContain('untrack')
      await fireEvent.keyDown(modal(), { key: 'j' })
      expect(footer()).toContain('track')
      expect(footer()).not.toContain('untrack')
    })
  })

  describe('states', () => {
    it('shows loading while fetching', async () => {
      mockBookmarks.mockReturnValue(new Promise(() => {}))
      render(BookmarkModal, { props: defaultProps() })
      // createLoader defers loading=true via setTimeout(0)
      await new Promise(res => setTimeout(res, 0))
      expect(screen.getByText('Loading...')).toBeInTheDocument()
    })

    it('shows error on fetch failure', async () => {
      mockBookmarks.mockRejectedValue(new Error('Network error'))
      render(BookmarkModal, { props: defaultProps() })
      await waitFor(() => expect(screen.getByText('Network error')).toBeInTheDocument())
    })

    it('shows empty message when api returns zero bookmarks', async () => {
      mockBookmarks.mockResolvedValue([])
      await renderSettled(defaultProps())
      expect(screen.getByText('No matching bookmarks')).toBeInTheDocument()
    })

    it('shows empty message when filter matches nothing', async () => {
      mockBookmarks.mockResolvedValue([makeBookmark({ name: 'feat' })])
      await renderSettled(defaultProps())

      const input = screen.getByPlaceholderText('Filter...')
      await fireEvent.input(input, { target: { value: 'zzz' } })
      await waitFor(() => expect(screen.getByText('No matching bookmarks')).toBeInTheDocument())
    })

    it('t hint dimmed when selected bookmark has no track options', async () => {
      mockBookmarks.mockResolvedValue([makeBookmark({ name: 'feat' })])
      await renderSettled(defaultProps())

      expect(items()).toHaveLength(1)
      const tHint = [...document.querySelectorAll('.key-footer > span')].find(s => s.textContent?.includes('track'))
      expect(tHint).toHaveClass('dim')
    })
  })

  describe('a11y', () => {
    it('modal has aria-modal and dialog role', async () => {
      mockBookmarks.mockResolvedValue([makeBookmark({ name: 'feat' })])
      await renderSettled(defaultProps())
      const m = modal()
      expect(m.getAttribute('role')).toBe('dialog')
      expect(m.getAttribute('aria-modal')).toBe('true')
    })

    it('listbox has aria-activedescendant pointing at selected option', async () => {
      mockBookmarks.mockResolvedValue([
        makeBookmark({ name: 'alpha' }),
        makeBookmark({ name: 'beta' }),
      ])
      await renderSettled(defaultProps())

      const listbox = document.querySelector('[role="listbox"]')!
      expect(listbox.getAttribute('aria-activedescendant')).toBe('bm-opt-0')
      await fireEvent.keyDown(modal(), { key: 'j' })
      expect(listbox.getAttribute('aria-activedescendant')).toBe('bm-opt-1')
    })

    it('collapsed input is out of the tab order', async () => {
      mockBookmarks.mockResolvedValue([makeBookmark({ name: 'feat' })])
      await renderSettled(defaultProps())

      const input = screen.getByPlaceholderText('Filter...') as HTMLInputElement
      expect(input.tabIndex).toBe(-1)
      expect(input.getAttribute('aria-hidden')).toBe('true')
    })
  })

  it('opened again, it highlights the first bookmark of the new list, and Enter moves none before that', async () => {
    mockBookmarks.mockResolvedValue([makeBookmark({ name: 'main' }), makeBookmark({ name: 'two' })])
    const props = defaultProps()
    const { rerender } = await renderSettled(props)
    await rerender({ ...props, open: false })
    let land!: (b: Bookmark[]) => void
    mockBookmarks.mockReturnValue(new Promise(res => { land = res }))
    await rerender({ ...props, open: true })
    await fireEvent.keyDown(modal(), { key: 'Enter' })
    expect(props.onexecute).not.toHaveBeenCalled()
    land([makeBookmark({ name: 'new', conflict: true }), makeBookmark({ name: 'main' }), makeBookmark({ name: 'two' })])
    await waitFor(() => expect(items()).toHaveLength(3))
    await fireEvent.keyDown(modal(), { key: 'Enter' })
    expect(props.onexecute).toHaveBeenCalledWith({ action: 'move', bookmark: 'new' })
  })

  it('opened on another row, it highlights the bookmark nearest to that one', async () => {
    mockBookmarks.mockResolvedValue([makeBookmark({ name: 'near-a', commit_id: 'a' }), makeBookmark({ name: 'near-z', commit_id: 'z' })])
    const props = defaultProps({ logOrder: ['a', 'b', 'y', 'z'], currentCommitId: 'b' })
    const { rerender } = await renderSettled(props)
    const active = () => document.querySelector('.bm-item-active')?.textContent
    expect(active()).toContain('near-a')
    await rerender({ ...props, open: false })
    await rerender({ ...props, open: true, currentCommitId: 'y' })
    await waitFor(() => expect(items()).toHaveLength(2))
    expect(active()).toContain('near-z')
  })

  it('Escape in the filter goes back to the first bookmark, also after the arrow keys', async () => {
    mockBookmarks.mockResolvedValue(['one', 'two', 'three'].map(name => makeBookmark({ name })))
    await renderSettled(defaultProps())
    const active = () => document.querySelector('.bm-item-active')?.textContent
    await fireEvent.input(document.querySelector('.modal-input')!, { target: { value: 't' } })
    await fireEvent.keyDown(modal(), { key: 'ArrowDown' })
    expect(active()).toContain('three')
    await fireEvent.keyDown(modal(), { key: 'Escape' })
    expect(items()).toHaveLength(3)
    expect(active()).toContain('one')
  })
})
