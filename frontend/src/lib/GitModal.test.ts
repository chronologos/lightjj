import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, fireEvent, waitFor } from '@testing-library/svelte'
import GitModal from './GitModal.svelte'

vi.mock('./api', async (importActual) => ({
  ...(await importActual<typeof import('./api')>()),
  api: {
    bookmarks: vi.fn(),
    remotes: vi.fn(),
  },
}))

import { api } from './api'
import type { Bookmark } from './api'

const mockBookmarks = api.bookmarks as ReturnType<typeof vi.fn>
const mockRemotes = api.remotes as ReturnType<typeof vi.fn>

function makeBookmark(overrides: Partial<Bookmark> = {}): Bookmark {
  return {
    name: overrides.name ?? 'main',
    local: overrides.local,
    remotes: overrides.remotes,
    conflict: overrides.conflict ?? false,
    synced: overrides.synced ?? false,
    commit_id: overrides.commit_id ?? 'aaa111',
  }
}

function defaultProps(overrides: Record<string, unknown> = {}) {
  return {
    open: true,
    currentRevisionId: null as string | null,
    currentBookmarks: [] as string[],
    onexecute: vi.fn(),
    ...overrides,
  }
}

function localBm(name: string): Bookmark {
  return makeBookmark({ name, local: { remote: '.', commit_id: 'aaa', description: '', author_name: '', author_email: '', commit_ts: 0, mine: false, tracked: false, ahead: 0, behind: 0 } })
}

// Waits for git command elements to render, then returns their text content.
// Accepts container from render() to scope queries and avoid cross-test contamination.
async function waitForCmds(container: HTMLElement): Promise<string[]> {
  await waitFor(() => {
    expect(container.querySelectorAll('.git-cmd').length).toBeGreaterThan(0)
  })
  return Array.from(container.querySelectorAll('.git-cmd')).map(c => c.textContent?.trim() ?? '')
}

describe('GitModal', () => {
  beforeEach(() => {
    mockBookmarks.mockReset()
    mockRemotes.mockReset()
  })

  describe('buildOps via rendered output', () => {
    it('no bookmarks, single remote → general push ops + flagless fetch (respects git.fetch)', async () => {
      mockBookmarks.mockResolvedValue([])
      mockRemotes.mockResolvedValue({ remotes: ['origin'], github_repo: '', forge: '', repo_url: '', repo_urls: {} })
      const { container } = render(GitModal, { props: defaultProps() })

      const cmds = await waitForCmds(container)
      expect(cmds).toContain('git push --remote origin')
      // Flagless: jj applies git.fetch config (or origin default). Single-remote
      // = behaviorally identical to --remote origin, so no explicit entry.
      expect(cmds).toContain('git fetch')
      expect(cmds).not.toContain('git fetch --remote exact:"origin"')
      expect(cmds).not.toContain('git fetch --all-remotes')
    })

    it('local bookmark → shows per-bookmark push op', async () => {
      mockBookmarks.mockResolvedValue([
        localBm('feat'),
      ])
      mockRemotes.mockResolvedValue({ remotes: ['origin'], github_repo: '', forge: '', repo_url: '', repo_urls: {} })
      const { container } = render(GitModal, { props: defaultProps() })

      const cmds = await waitForCmds(container)
      expect(cmds).toContain('git push --bookmark exact:"feat" --remote origin')
    })

    it('the pushes that select bookmarks, and only those, say that tags stay', async () => {
      mockBookmarks.mockResolvedValue([localBm('feat')])
      mockRemotes.mockResolvedValue({ remotes: ['origin'], github_repo: '', forge: '', repo_url: '', repo_urls: {} })
      const { container } = render(GitModal, { props: defaultProps({ currentRevisionId: 'abcdefghijklmnop' }) })

      await waitForCmds(container)
      const saying = Array.from(container.querySelectorAll('.git-item'))
        .filter(row => Array.from(row.querySelectorAll('.git-scope-chip')).some(c => c.textContent === 'no tags'))
        .map(row => row.querySelector('.git-cmd')?.textContent?.trim())
      expect(saying).toEqual([
        'git push --remote origin',
        'git push --all --remote origin',
        'git push --deleted --remote origin',
        'git push --tracked --remote origin',
      ])
    })

    it('currentBookmarks → those push ops sort first, hotkey 1 fires it', async () => {
      const onexecute = vi.fn()
      mockBookmarks.mockResolvedValue([localBm('aaa'), localBm('bbb'), localBm('ccc')])
      mockRemotes.mockResolvedValue({ remotes: ['origin'], github_repo: '', forge: '', repo_url: '', repo_urls: {} })
      const { container } = render(GitModal, { props: defaultProps({ currentBookmarks: ['bbb'], onexecute }) })

      const cmds = await waitForCmds(container)
      const bmCmds = cmds.filter(c => c.includes('--bookmark'))
      expect(bmCmds[0]).toBe('git push --bookmark exact:"bbb" --remote origin')
      expect(bmCmds[1]).toBe('git push --bookmark exact:"aaa" --remote origin')
      expect(bmCmds[2]).toBe('git push --bookmark exact:"ccc" --remote origin')

      const here = container.querySelectorAll('.git-here')
      expect(here.length).toBe(1)
      expect(here[0].closest('.git-item')?.querySelector('.git-bm-badge')?.textContent).toContain('bbb')

      await fireEvent.keyDown(container.querySelector('.modal')!, { key: '1' })
      expect(onexecute).toHaveBeenCalledWith('push', ['--bookmark', 'exact:"bbb"', '--remote', 'origin'])
    })

    it('multiple currentBookmarks → api order preserved within here-group', async () => {
      mockBookmarks.mockResolvedValue([localBm('aaa'), localBm('bbb'), localBm('ccc')])
      mockRemotes.mockResolvedValue({ remotes: ['origin'], github_repo: '', forge: '', repo_url: '', repo_urls: {} })
      const { container } = render(GitModal, { props: defaultProps({ currentBookmarks: ['ccc', 'aaa'] }) })

      const cmds = await waitForCmds(container)
      const bmCmds = cmds.filter(c => c.includes('--bookmark'))
      expect(bmCmds).toEqual([
        'git push --bookmark exact:"aaa" --remote origin',
        'git push --bookmark exact:"ccc" --remote origin',
        'git push --bookmark exact:"bbb" --remote origin',
      ])
      expect(container.querySelectorAll('.git-here').length).toBe(2)
    })

    it('non-local bookmark → no per-bookmark push', async () => {
      mockBookmarks.mockResolvedValue([
        makeBookmark({ name: 'feat', local: undefined }),
      ])
      mockRemotes.mockResolvedValue({ remotes: ['origin'], github_repo: '', forge: '', repo_url: '', repo_urls: {} })
      const { container } = render(GitModal, { props: defaultProps() })

      const cmds = await waitForCmds(container)
      expect(cmds.every(c => !c.includes('--bookmark feat'))).toBe(true)
    })

    it('with changeId → shows --change push op', async () => {
      mockBookmarks.mockResolvedValue([])
      mockRemotes.mockResolvedValue({ remotes: ['origin'], github_repo: '', forge: '', repo_url: '', repo_urls: {} })
      const { container } = render(GitModal, { props: defaultProps({ currentRevisionId: 'abcdefghijklmnop' }) })

      const cmds = await waitForCmds(container)
      // Raw command uses full changeId (what actually executes); short form is in the chip
      expect(cmds).toContain('git push --change abcdefghijklmnop --remote origin')
      expect(container.querySelector('.git-change-chip')?.textContent).toBe('abcdefgh')
    })

    it('without changeId → no --change push op', async () => {
      mockBookmarks.mockResolvedValue([])
      mockRemotes.mockResolvedValue({ remotes: ['origin'], github_repo: '', forge: '', repo_url: '', repo_urls: {} })
      const { container } = render(GitModal, { props: defaultProps({ currentRevisionId: null }) })

      const cmds = await waitForCmds(container)
      expect(cmds.every(c => !c.includes('--change'))).toBe(true)
    })

    it('multiple remotes → flagless fetch + explicit-remote fetch + all-remotes', async () => {
      // Fork workflow: git.fetch=["upstream","origin"]. `f` (flagless) honors
      // it. Explicit entry covers "just this one" (pill selector scopes it).
      mockBookmarks.mockResolvedValue([])
      mockRemotes.mockResolvedValue({ remotes: ['origin', 'upstream'], github_repo: '', forge: '', repo_url: '', repo_urls: {} })
      const { container } = render(GitModal, { props: defaultProps() })

      const cmds = await waitForCmds(container)
      expect(cmds).toContain('git fetch')
      expect(cmds).toContain('git fetch --remote exact:"origin"')
      expect(cmds).toContain('git fetch --all-remotes')
    })

    it('fetch from one remote quotes its name: fetch --remote takes a pattern', async () => {
      // Bare, `a|b` is remotes a OR b to jj. (Push sends the name bare and the
      // server refuses names like this one; see validatePushRemotes.)
      mockBookmarks.mockResolvedValue([])
      mockRemotes.mockResolvedValue({ remotes: ['a|b', 'a', 'b'], github_repo: '', forge: '', repo_url: '', repo_urls: {} })
      const { container } = render(GitModal, { props: defaultProps() })

      const cmds = await waitForCmds(container)
      expect(cmds).toContain('git fetch --remote exact:"a|b"')
    })

    it('single remote → flagless fetch only (no explicit, no all-remotes)', async () => {
      mockBookmarks.mockResolvedValue([])
      mockRemotes.mockResolvedValue({ remotes: ['origin'], github_repo: '', forge: '', repo_url: '', repo_urls: {} })
      const { container } = render(GitModal, { props: defaultProps() })

      const cmds = await waitForCmds(container)
      const fetches = cmds.filter(c => c.startsWith('git fetch'))
      expect(fetches).toEqual(['git fetch'])
    })

    it('common ops sort above per-bookmark pushes, scoped/rare ops below', async () => {
      mockBookmarks.mockResolvedValue([localBm('feat'), localBm('other')])
      mockRemotes.mockResolvedValue({ remotes: ['origin', 'upstream'], github_repo: '', forge: '', repo_url: '', repo_urls: {} })
      const { container } = render(GitModal, { props: defaultProps({ currentRevisionId: 'abcdefghijklmnop' }) })

      const cmds = await waitForCmds(container)
      const firstBookmarkIdx = cmds.findIndex(c => c.includes('--bookmark'))
      // Common: fetch + whole-repo pushes before the per-bookmark wall
      expect(cmds.indexOf('git fetch')).toBeLessThan(firstBookmarkIdx)
      expect(cmds.indexOf('git push --change abcdefghijklmnop --remote origin')).toBeLessThan(firstBookmarkIdx)
      expect(cmds.indexOf('git push --remote origin')).toBeLessThan(firstBookmarkIdx)
      expect(cmds.indexOf('git push --all --remote origin')).toBeLessThan(firstBookmarkIdx)
      // Other: scoped pushes + per-remote fetch variants after the wall
      expect(cmds.indexOf('git push --deleted --remote origin')).toBeGreaterThan(firstBookmarkIdx)
      expect(cmds.indexOf('git fetch --all-remotes')).toBeGreaterThan(firstBookmarkIdx)

      const headers = Array.from(container.querySelectorAll('.git-section-header')).map(h => h.textContent)
      expect(headers).toEqual(['Common', 'Bookmarks', 'Other'])
    })

    it('first remote used as default, not hardcoded origin', async () => {
      mockBookmarks.mockResolvedValue([])
      mockRemotes.mockResolvedValue({ remotes: ['github'], github_repo: '', forge: '', repo_url: '', repo_urls: {} })
      const { container } = render(GitModal, { props: defaultProps() })

      const cmds = await waitForCmds(container)
      expect(cmds).toContain('git push --remote github')
      expect(cmds.every(c => !c.includes('origin'))).toBe(true)
    })
  })

  describe('rendering states', () => {
    it('open=false → not rendered', () => {
      mockBookmarks.mockResolvedValue([])
      mockRemotes.mockResolvedValue({ remotes: [], github_repo: '', forge: '', repo_url: '', repo_urls: {} })

      const { container } = render(GitModal, { props: defaultProps({ open: false }) })
      expect(container.querySelector('.modal')).not.toBeInTheDocument()
    })

    it('loading state shows Loading...', async () => {
      mockBookmarks.mockReturnValue(new Promise(() => {}))
      mockRemotes.mockReturnValue(new Promise(() => {}))

      const { container } = render(GitModal, { props: defaultProps() })
      // createLoader defers loading=true via setTimeout(0)
      await new Promise(res => setTimeout(res, 0))
      expect(container.querySelector('.git-empty')?.textContent).toBe('Loading...')
    })

    it('error state shows error message', async () => {
      mockBookmarks.mockRejectedValue(new Error('Network error'))
      mockRemotes.mockRejectedValue(new Error('Network error'))

      const { container } = render(GitModal, { props: defaultProps() })

      await waitFor(() => {
        const empty = container.querySelector('.git-empty')
        expect(empty?.textContent).toBe('Network error')
      })
    })

    it('ops rendered with push/fetch CSS classes', async () => {
      mockBookmarks.mockResolvedValue([])
      mockRemotes.mockResolvedValue({ remotes: ['origin'], github_repo: '', forge: '', repo_url: '', repo_urls: {} })

      const { container } = render(GitModal, { props: defaultProps() })

      await waitFor(() => {
        expect(container.querySelectorAll('.git-cmd').length).toBeGreaterThan(0)
      })
      expect(container.querySelectorAll('.is-push').length).toBeGreaterThan(0)
      expect(container.querySelectorAll('.is-fetch').length).toBeGreaterThan(0)
    })
  })

  describe('keyboard navigation', () => {
    it('ArrowDown navigates down', async () => {
      mockBookmarks.mockResolvedValue([])
      mockRemotes.mockResolvedValue({ remotes: ['origin'], github_repo: '', forge: '', repo_url: '', repo_urls: {} })

      const { container } = render(GitModal, { props: defaultProps() })

      await waitFor(() => {
        expect(container.querySelectorAll('.git-item').length).toBeGreaterThan(1)
      })

      const modal = container.querySelector('.modal')!
      await fireEvent.keyDown(modal, { key: 'ArrowDown' })

      const items = container.querySelectorAll('.git-item')
      expect(items[1].classList.contains('git-item-active')).toBe(true)
    })

    it('ArrowUp navigates up', async () => {
      mockBookmarks.mockResolvedValue([])
      mockRemotes.mockResolvedValue({ remotes: ['origin'], github_repo: '', forge: '', repo_url: '', repo_urls: {} })

      const { container } = render(GitModal, { props: defaultProps() })

      await waitFor(() => {
        expect(container.querySelectorAll('.git-item').length).toBeGreaterThan(1)
      })

      const modal = container.querySelector('.modal')!
      await fireEvent.keyDown(modal, { key: 'ArrowDown' })
      await fireEvent.keyDown(modal, { key: 'ArrowDown' })
      await fireEvent.keyDown(modal, { key: 'ArrowUp' })

      const items = container.querySelectorAll('.git-item')
      expect(items[1].classList.contains('git-item-active')).toBe(true)
    })

    it('Enter executes selected op (index 0 = Fetch)', async () => {
      const onexecute = vi.fn()
      mockBookmarks.mockResolvedValue([])
      mockRemotes.mockResolvedValue({ remotes: ['origin'], github_repo: '', forge: '', repo_url: '', repo_urls: {} })

      const { container } = render(GitModal, { props: defaultProps({ onexecute }) })

      await waitFor(() => {
        expect(container.querySelectorAll('.git-item').length).toBeGreaterThan(0)
      })

      const modal = container.querySelector('.modal')!
      await fireEvent.keyDown(modal, { key: 'Enter' })

      expect(onexecute).toHaveBeenCalledTimes(1)
      expect(onexecute.mock.calls[0][0]).toBe('fetch')
      expect(onexecute.mock.calls[0][1]).toEqual([])
    })

    it('hotkey fires op directly', async () => {
      const onexecute = vi.fn()
      mockBookmarks.mockResolvedValue([localBm('feat')])
      mockRemotes.mockResolvedValue({ remotes: ['origin'], github_repo: '', forge: '', repo_url: '', repo_urls: {} })

      const { container } = render(GitModal, { props: defaultProps({ onexecute }) })
      await waitFor(() => expect(container.querySelectorAll('.git-item').length).toBeGreaterThan(0))
      const modal = container.querySelector('.modal')!

      // '1' → first bookmark push
      await fireEvent.keyDown(modal, { key: '1' })
      expect(onexecute).toHaveBeenLastCalledWith('push', ['--bookmark', 'exact:"feat"', '--remote', 'origin'])
    })

    it('scope hotkeys (a/d/f) fire matching ops', async () => {
      const onexecute = vi.fn()
      mockBookmarks.mockResolvedValue([])
      mockRemotes.mockResolvedValue({ remotes: ['origin'], github_repo: '', forge: '', repo_url: '', repo_urls: {} })

      const { container } = render(GitModal, { props: defaultProps({ onexecute }) })
      await waitFor(() => expect(container.querySelectorAll('.git-item').length).toBeGreaterThan(0))
      const modal = container.querySelector('.modal')!

      await fireEvent.keyDown(modal, { key: 'a' })
      expect(onexecute).toHaveBeenLastCalledWith('push', ['--all', '--remote', 'origin'])
    })

    it('modifier keys bypass hotkey dispatch', async () => {
      const onexecute = vi.fn()
      mockBookmarks.mockResolvedValue([])
      mockRemotes.mockResolvedValue({ remotes: ['origin'], github_repo: '', forge: '', repo_url: '', repo_urls: {} })

      const { container } = render(GitModal, { props: defaultProps({ onexecute }) })
      await waitFor(() => expect(container.querySelectorAll('.git-item').length).toBeGreaterThan(0))
      const modal = container.querySelector('.modal')!

      await fireEvent.keyDown(modal, { key: 'a', metaKey: true })
      expect(onexecute).not.toHaveBeenCalled()
    })

    // Windows/Linux Alt+L arrives as key 'l'. h/l sat before the chord check.
    it('Alt+L does not cycle the remote; plain l does', async () => {
      mockBookmarks.mockResolvedValue([])
      mockRemotes.mockResolvedValue({ remotes: ['origin', 'upstream'], github_repo: '', forge: '', repo_url: '', repo_urls: {} })
      const { container } = render(GitModal, { props: defaultProps() })
      const cmds = await waitForCmds(container)
      const target = 'git ' + 'push --remote '
      expect(cmds).toContain(target + 'origin')
      const modal = container.querySelector('.modal')!
      await fireEvent.keyDown(modal, { key: 'l', altKey: true })
      expect((await waitForCmds(container))).toContain(target + 'origin')
      await fireEvent.keyDown(modal, { key: 'l' })
      await waitFor(() => expect(Array.from(container.querySelectorAll('.git-cmd')).map(c => c.textContent?.trim()))
        .toContain(target + 'upstream'))
    })

    it('Escape closes', async () => {
      mockBookmarks.mockResolvedValue([])
      mockRemotes.mockResolvedValue({ remotes: ['origin'], github_repo: '', forge: '', repo_url: '', repo_urls: {} })

      const { container } = render(GitModal, { props: defaultProps() })

      await waitFor(() => {
        expect(container.querySelectorAll('.git-item').length).toBeGreaterThan(0)
      })

      const modal = container.querySelector('.modal')!
      await fireEvent.keyDown(modal, { key: 'Escape' })

      expect(container.querySelector('.modal')).toBeNull()
    })
  })

  it('Escape in the filter goes back to the first row, also after the arrow keys', async () => {
    mockBookmarks.mockResolvedValue([localBm('one'), localBm('two')])
    mockRemotes.mockResolvedValue({ remotes: ['origin'] })
    const { container } = render(GitModal, { props: defaultProps() })
    await waitFor(() => expect(container.textContent).toContain('two'))
    const active = () => container.querySelector('.git-item-active')?.textContent
    await fireEvent.input(container.querySelector('.modal-input')!, { target: { value: 'push' } })
    await fireEvent.keyDown(container.querySelector('.modal')!, { key: 'ArrowDown' })
    expect(active()).toContain('Push')
    await fireEvent.keyDown(container.querySelector('.modal')!, { key: 'Escape' })
    expect(active()).toContain('Fetch')
  })

  it('a digit pushes no bookmark that the filter hides', async () => {
    mockBookmarks.mockResolvedValue([localBm('one'), localBm('two'), localBm('other')])
    mockRemotes.mockResolvedValue({ remotes: ['origin'] })
    const props = defaultProps()
    const { container } = render(GitModal, { props })
    await waitFor(() => expect(container.textContent).toContain('other'))
    const modal = container.querySelector('.modal')!
    await fireEvent.input(container.querySelector('.modal-input')!, { target: { value: 'other' } })
    expect([...container.querySelectorAll('.git-bm-badge')].map(b => b.textContent)).toEqual(['⑂ other'])
    await fireEvent.keyDown(modal, { key: 'ArrowDown' }) // out of the filter, to the list
    await fireEvent.keyDown(modal, { key: '1' })
    await fireEvent.keyDown(modal, { key: '2' })
    expect(props.onexecute).not.toHaveBeenCalled()
    // The row on screen keeps the digit it shows.
    expect(container.querySelector('.git-bm-badge ~ .git-hotkey')?.textContent).toBe('3')
    await fireEvent.keyDown(modal, { key: '3' })
    expect(props.onexecute).toHaveBeenCalledExactlyOnceWith('push', ['--bookmark', 'exact:"other"', '--remote', 'origin'])
  })

  it('p says what jj pushes by default: up to the working copy, whatever the revset filter', async () => {
    mockBookmarks.mockResolvedValue([])
    mockRemotes.mockResolvedValue({ remotes: ['origin'] })
    const { container } = render(GitModal, { props: defaultProps() })
    await waitFor(() => expect(container.querySelector('.git-item')).not.toBeNull())
    const row = [...container.querySelectorAll('.git-item')].find(r => r.querySelector('.git-hotkey')?.textContent === 'p')
    expect(row?.querySelector('.git-title')?.textContent).toContain('Push tracked bookmarks up to the working copy')
    expect(row?.querySelector('.git-cmd')?.textContent).toBe('git push --remote origin')
  })

  describe('before the list is there', () => {
    const press = (c: HTMLElement, key: string) => fireEvent.keyDown(c.querySelector('.modal')!, { key })
    const rows = (c: HTMLElement) => c.querySelectorAll('.git-item').length
    const pending = () => new Promise<never>(() => {})
    const KEYS = ['1', 'c', 'p', 'a', 'd', 't', 'F', 'ArrowDown', 'ArrowDown', 'Enter']

    /** Opened, closed and opened again; the second list is still to come. */
    async function openedAgain() {
      mockBookmarks.mockResolvedValue([localBm('old')])
      mockRemotes.mockResolvedValue({ remotes: ['upstream', 'fork'] })
      const props = defaultProps()
      const { container, rerender } = render(GitModal, { props })
      await waitFor(() => expect(container.textContent).toContain('old'))
      await rerender({ ...props, open: false })
      let land!: (b: Bookmark[]) => void
      let fail!: (e: Error) => void
      mockBookmarks.mockReturnValue(new Promise((res, rej) => { land = res; fail = rej }))
      await rerender({ ...props, open: true })
      expect(container.querySelector('.git-empty')?.textContent).toBe('Loading...')
      return { props, container, land, fail }
    }

    it('a digit pushes no bookmark of the last opening, and then the first of the new list', async () => {
      const { props, container, land } = await openedAgain()
      await press(container, '1')
      expect(props.onexecute).not.toHaveBeenCalled()
      land([localBm('new'), localBm('old')])
      await waitFor(() => expect(container.textContent).toContain('new'))
      await press(container, '1')
      expect(props.onexecute).toHaveBeenCalledExactlyOnceWith('push', ['--bookmark', 'exact:"new"', '--remote', 'upstream'])
    })

    it('arrows and Enter take nothing, and the list lands on its first row', async () => {
      const { props, container, land } = await openedAgain()
      for (const key of ['ArrowDown', 'ArrowDown', 'ArrowDown', 'Enter']) await press(container, key)
      expect(props.onexecute).not.toHaveBeenCalled()
      land([localBm('new')])
      await waitFor(() => expect(container.querySelector('.git-item-active')?.textContent).toContain('Fetch'))
    })

    it('p works as soon as the remotes are known, and goes to the first', async () => {
      mockBookmarks.mockReturnValue(pending())
      mockRemotes.mockResolvedValue({ remotes: ['upstream', 'origin'] })
      const props = defaultProps()
      const { container } = render(GitModal, { props })
      await waitFor(() => expect(container.querySelector('.git-remote-pill.active')?.textContent).toBe('upstream'))
      expect(rows(container)).toBe(0)
      await press(container, 'p')
      expect(props.onexecute).toHaveBeenCalledExactlyOnceWith('push', ['--remote', 'upstream'])
    })

    it('p uses the remotes of this opening, not of the last', async () => {
      const { props, container, rerender } = await (async () => {
        mockBookmarks.mockResolvedValue([])
        mockRemotes.mockResolvedValue({ remotes: ['gone'] })
        const props = defaultProps()
        const r = render(GitModal, { props })
        await waitFor(() => expect(rows(r.container)).toBeGreaterThan(0))
        return { props, ...r }
      })()
      await rerender({ ...props, open: false })
      let land!: (r: { remotes: string[] }) => void
      mockRemotes.mockReturnValue(new Promise(res => { land = res }))
      await rerender({ ...props, open: true })
      await press(container, 'p')
      expect(props.onexecute).not.toHaveBeenCalled()
      land({ remotes: ['upstream'] })
      await waitFor(() => expect(rows(container)).toBeGreaterThan(0))
      await press(container, 'p')
      expect(props.onexecute).toHaveBeenCalledExactlyOnceWith('push', ['--remote', 'upstream'])
    })

    it('until the remotes are known only f does something', async () => {
      mockBookmarks.mockResolvedValue([localBm('main')])
      mockRemotes.mockReturnValue(pending())
      const props = defaultProps({ currentRevisionId: 'abc' })
      const { container } = render(GitModal, { props })
      await new Promise(res => setTimeout(res, 0))
      expect(container.querySelector('.git-empty')?.textContent).toBe('Loading...')
      for (const key of KEYS) await press(container, key)
      expect(props.onexecute).not.toHaveBeenCalled()
      await press(container, 'f')
      expect(props.onexecute).toHaveBeenCalledExactlyOnceWith('fetch', [])
    })

    it('the remotes could not be read: says so, pushes to no guessed remote, f and Escape work', async () => {
      mockBookmarks.mockResolvedValue([localBm('main')])
      mockRemotes.mockRejectedValue(new Error('no answer'))
      const props = defaultProps({ currentRevisionId: 'abc' })
      const { container, rerender } = render(GitModal, { props })
      await waitFor(() => expect(container.querySelector('.git-error')?.textContent).toBe('no answer'))
      for (const key of KEYS) await press(container, key)
      expect(props.onexecute).not.toHaveBeenCalled()
      await press(container, 'f')
      expect(props.onexecute).toHaveBeenCalledExactlyOnceWith('fetch', [])
      await rerender({ ...props, open: false })
      await rerender({ ...props, open: true })
      await waitFor(() => expect(container.querySelector('.git-error')).toBeInTheDocument())
      await press(container, 'Escape')
      expect(container.querySelector('.modal')).not.toBeInTheDocument()
    })

    it('the bookmarks could not be read: says so, takes none of the last opening, p still works', async () => {
      const { props, container, fail } = await openedAgain()
      fail(new Error('no answer'))
      await waitFor(() => expect(container.querySelector('.git-error')?.textContent).toBe('no answer'))
      for (const key of ['1', 'ArrowDown', 'ArrowDown', 'Enter']) await press(container, key)
      expect(props.onexecute).not.toHaveBeenCalled()
      await press(container, 'p')
      expect(props.onexecute).toHaveBeenCalledExactlyOnceWith('push', ['--remote', 'upstream'])
    })
  })
})
