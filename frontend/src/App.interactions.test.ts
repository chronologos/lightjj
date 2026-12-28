// In-process keyboard-interaction tests for App.svelte — the frontend
// equivalent of Go's MockRunner-backed handler tests. Mounts App with the
// real Svelte runtime + a mocked api.ts module, dispatches keydown on
// `window` (App uses `<svelte:window onkeydown>`), asserts via DOM markers.
//
// Covers the keyboard-gate.ts ORDER invariants from the App side, not just
// the routeKeydown unit. Bombadil stays for SSE/tab-remount/real-jj e2e.

import { describe, it, expect, vi, beforeAll, beforeEach, afterAll, afterEach, onTestFinished } from 'vitest'
import { render, fireEvent, cleanup } from '@testing-library/svelte'

// Partial mock: pure helpers (effectiveId, diffTargetKey, multiRevset, etc.)
// come from the real module; network-touching exports are overridden via
// netStubs. The dynamic import inside the factory reads the mock-api module
// AFTER vitest's module graph is up — sidesteps vi.mock hoisting.
vi.mock('./lib/api', async (orig) => {
  const real = await orig<typeof import('./lib/api')>()
  const m = await import('./testutil/mock-api')
  return { ...real, ...m.netStubs }
})

// config.svelte.ts uses raw fetch('/api/config') (not the api object) at
// module init AND in a 500ms-debounced save-effect. The api mock doesn't
// cover it. 204 = "backend can't resolve config dir" → config falls through
// to defaults; the save-effect's POST sees ok=false and stays silent.
vi.stubGlobal('fetch', async () => new Response(null, { status: 204 }))

import App from './App.svelte'
import {
  resetMockApi, calls, triggerNavigate, triggerStale, triggerPollFail, triggerSSEState,
  setFixtures, defaultFixtures, mkRevision, setLogHandler, setEvologHandler, setMutationError, setApiDelay, setApiHandler, mkInfo, mkFileChange,
} from './testutil/mock-api'
import { multiRevset, idRevset, type LogEntry, type PullRequest } from './lib/api'
import { waitFor, waitForFrame } from './testutil/wait-for'
import { EditorView } from '@codemirror/view'
import { ApiError, answerCut } from './lib/api-error'
import { config } from './lib/config.svelte'
import { APP_VERSION } from './lib/version'
import { setActiveBase } from './lib/tab-scope'

// Dispatch on body, not window: event.target must be an HTMLElement for
// App's isInInput(t) (calls t.closest). The event bubbles to window so
// `<svelte:window onkeydown>` still receives it. Mirrors a real keypress
// with nothing focused (browser sets target = document.body).
const press = (key: string) => fireEvent.keyDown(document.body, { key })

const qs = (sel: string) => document.querySelector(sel)
const selectedEntry = () => qs('.graph-row.node-row.selected')?.getAttribute('data-entry')
// Squash's question to jj on entering with several checks (commit ids, in log
// order): what lies between them. Matched whole, so a mock answers no other
// question. ownFiles: the revset it reads their own files by.
const ownFiles = (...ids: string[]) => ids.map(idRevset).join('|')
const gapQuery = (...ids: string[]) => `connected(${ownFiles(...ids)}) ~ (${ownFiles(...ids)})`

async function mountApp() {
  const r = render(App)
  // loadLog() is fired at module-body level; wait for the graph to render.
  // The working copy (entry 0 in defaultFixtures) becomes the cursor fallback.
  await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === 3)
  return r
}

beforeEach(() => {
  resetMockApi()
  cleanup()
  // A tutorialVersion older than this build makes the first App mount in the
  // module open the welcome modal, which takes every key. Only whichever test
  // ran first saw it: alone, or first in a shuffled order, a test's keys did
  // nothing and it timed out.
  config.tutorialVersion = APP_VERSION
})

// Fixture with one divergent change (two rows of cmid), for DivergencePanel.
async function mountDivergent() {
  const f = defaultFixtures()
  setFixtures({ revisions: [f.revisions[0],
    mkRevision({ change_id: 'cmid', commit_id: 'kmid2', divergent: true }),
    mkRevision({ change_id: 'cmid', commit_id: 'kmid3', divergent: true }), f.revisions[2]] })
  render(App)
  await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === 4)
}

describe('App.svelte interactions', () => {
  it('mounts with the fixture log and selects the working copy', async () => {
    await mountApp()
    expect(document.querySelectorAll('.graph-row.node-row')).toHaveLength(3)
    expect(selectedEntry()).toBe('0')
    expect(calls.some(c => c.method === 'log')).toBe(true)
    expect(calls.some(c => c.method === 'info')).toBe(true)
  })

  it('j/k move the selection cursor', async () => {
    await mountApp()
    expect(selectedEntry()).toBe('0')
    await press('j')
    await waitFor(() => selectedEntry() === '1')
    await press('j')
    await waitFor(() => selectedEntry() === '2')
    await press('k')
    await waitFor(() => selectedEntry() === '1')
  })

  it('Space toggles the checked state on the selected revision', async () => {
    await mountApp()
    expect(qs('.graph-row[data-entry="0"].checked')).toBeNull()
    await press(' ')
    await waitFor(() => qs('.graph-row[data-entry="0"].checked') !== null)
    await press(' ')
    await waitFor(() => qs('.graph-row[data-entry="0"].checked') === null)
  })

  // Locks keyboard-gate.ts: `if (c.inlineMode) return h.inlineNav()` is
  // TERMINAL — globalKeys (e.g. '2' switch-view) and logKeys (e.g. Space
  // toggle-check) do NOT fire while a mode is active. j/k can't distinguish
  // (inlineNav.rebase ALSO calls navKey→selectRevision for the dest cursor).
  it('R enters rebase mode; inlineNav swallows globalKeys+logKeys; Escape cancels', async () => {
    await mountApp()
    expect(qs('.statusbar.rebase-active')).toBeNull()

    await press('R')
    await waitFor(() => qs('.statusbar.rebase-active') !== null)
    expect(qs('.statusbar .mode-badge')?.textContent).toBe('rebase')

    // inlineNav.rebase routes j/k → selectRevision (destination cursor): j
    // DOES move .selected. Asserting this guards against j becoming dead.
    await press('j')
    await waitFor(() => selectedEntry() === '1')

    // globalKeys: '2' would switch to branches view in normal mode.
    await press('2')
    expect(qs('.bp-list')).toBeNull()
    expect(qs('.statusbar.rebase-active')).not.toBeNull()
    // logKeys: Space would toggle .checked in normal mode.
    await press(' ')
    expect(qs('.graph-row.checked')).toBeNull()

    await press('Escape')
    await waitFor(() => qs('.statusbar.rebase-active') === null)
    // Out of rebase mode, '2' works again.
    await press('2')
    await waitFor(() => qs('.bp-list') !== null)
  })

  // Megamerge (M): edit the cursor revision's parent set in place. Seeded from
  // parent_ids (commit_ids matched against rows' commit_id). Space toggles the
  // cursor row's commit_id in/out; Enter runs ONE plural api.rebase; Escape
  // cancels with no mutation.
  const rebaseCalls = () => calls.filter(c => c.method === 'rebase')

  it('M on the working copy enters megamerge seeded with its current parent', async () => {
    await mountApp()
    // @ (entry 0, cwc) has parent_ids [kmid]. Its parent row is entry 1 (cmid/kmid).
    await press('M')
    await waitFor(() => qs('.statusbar.megamerge-active') !== null)
    expect(qs('.statusbar .mode-badge')?.textContent).toBe('megamerge')
    // Seeded parent (kmid) renders exactly one parent badge.
    await waitFor(() => document.querySelectorAll('.badge-target').length === 1)
    expect(qs('.mm-parent-count')?.textContent).toContain('1 parent')
  })

  it('Space toggles a parent; Enter runs one plural rebase with the new set', async () => {
    await mountApp()
    await press('M')
    await waitFor(() => qs('.statusbar.megamerge-active') !== null)
    // Cursor is on @ (entry 0). Move to trunk (entry 2, ktrunk) and add it.
    await press('j'); await press('j')
    await waitFor(() => selectedEntry() === '2')
    await press(' ')
    // Now two parents: seeded kmid + newly-added ktrunk.
    await waitFor(() => document.querySelectorAll('.badge-target').length === 2)

    const before = rebaseCalls().length
    await press('Enter')
    await waitFor(() => rebaseCalls().length > before)
    const call = rebaseCalls().at(-1)!
    // api.rebase(revisions, destinations, '-r', '-d') — destinations is an array
    // containing the full new parent set (kmid + ktrunk).
    expect(call.args[0]).toEqual(['cwc'])
    expect(new Set(call.args[1] as string[])).toEqual(new Set(['cmid', 'ctrunk']))
    // Mode exits after execute.
    await waitFor(() => qs('.statusbar.megamerge-active') === null)
  })

  it('Escape cancels megamerge without a mutation', async () => {
    await mountApp()
    const before = rebaseCalls().length
    await press('M')
    await waitFor(() => qs('.statusbar.megamerge-active') !== null)
    await press('j'); await press('j'); await press(' ') // toggle a change
    await press('Escape')
    await waitFor(() => qs('.statusbar.megamerge-active') === null)
    expect(rebaseCalls().length).toBe(before)
  })

  it('Enter with an unchanged parent set is a no-op exit (no rebase)', async () => {
    await mountApp()
    const before = rebaseCalls().length
    await press('M')
    await waitFor(() => qs('.statusbar.megamerge-active') !== null)
    // Do not toggle anything — parent set equals the seed.
    await press('Enter')
    await waitFor(() => qs('.statusbar.megamerge-active') === null)
    expect(rebaseCalls().length).toBe(before)
  })

  // The RevisionHeader "Edit parents" button — the mouse-discoverable entry
  // point (and the one Bombadil's Click action can drive). Gated on mutability.
  it('RevisionHeader "Edit parents" button enters megamerge (mutable @)', async () => {
    await mountApp()
    // @ (cwc) is mutable and the single-revision target → button shows.
    await waitFor(() => qs('.edit-parents-btn') !== null)
    await fireEvent.click(qs('.edit-parents-btn')!)
    await waitFor(() => qs('.statusbar.megamerge-active') !== null)
    expect(qs('.statusbar .mode-badge')?.textContent).toBe('megamerge')
  })

  it('"Edit parents" button is hidden for an immutable revision', async () => {
    await mountApp()
    await waitFor(() => qs('.edit-parents-btn') !== null)
    // Navigate to the immutable trunk (entry 2, ctrunk).
    await press('j'); await press('j')
    await waitFor(() => qs('.detail-change-id')?.textContent === 'ctrunk')
    expect(qs('.edit-parents-btn')).toBeNull()
  })

  // Full-tree browser (issue #39): F opens the overlay for the DISPLAYED
  // revision; while open, keys go to the panel (j/k don't move the graph
  // cursor beneath — anyModalOpen) and Escape closes it.
  it('F opens the file-tree overlay; keys stay inside; Escape closes', async () => {
    await mountApp()
    await waitFor(() => qs('.detail-change-id') !== null)
    await press('F')
    await waitFor(() => qs('.ft-root') !== null)
    expect(calls.some(c => c.method === 'fileTree' && c.args[0] === 'kwc' && c.args[1] === '')).toBe(true)
    await waitFor(() => qs('.ft-row .ft-name')?.textContent === 'README.md')
    await press('j')
    expect(selectedEntry()).toBe('0') // graph cursor untouched beneath the overlay
    await press('Escape')
    await waitFor(() => qs('.ft-root') === null)
  })

  // The tree's revision often didn't change the file. History used to pin the
  // newest row then, without a word; and it never saw a later operation, since
  // App's own refreshes hold while an overlay is open.
  it("H in the file tree pins the version the tree showed, and the open history refreshes", async () => {
    const [wc, mid, trunk] = defaultFixtures().revisions
    let rows = [mid, trunk]
    setApiHandler('fileHistory', async () => rows)
    setApiHandler('fileHistoryAt', async () => [trunk])
    await mountApp()
    await waitFor(() => qs('.detail-change-id') !== null)
    await press('F')
    await waitFor(() => qs('.ft-row .ft-name')?.textContent === 'README.md')
    await press('j')
    await waitFor(() => qs('.ft-root')!.textContent!.includes('History'))
    await press('H')
    await waitFor(() => qs('.fh-pinned')?.getAttribute('data-idx') === '1')
    expect(calls.filter(c => c.method === 'fileHistoryAt').map(c => c.args)).toEqual([['README.md', 'kwc']])

    rows = [wc, mid, trunk]
    triggerStale('op-outside')
    await waitFor(() => document.querySelectorAll('.fh-row').length === 3)
    await waitFor(() => qs('.fh-pinned')?.getAttribute('data-idx') === '2')
  })

  it('RevisionHeader "Files" button opens the file-tree overlay', async () => {
    await mountApp()
    await waitFor(() => qs('.browse-files-btn') !== null)
    await fireEvent.click(qs('.browse-files-btn')!)
    await waitFor(() => qs('.ft-root') !== null)
  })

  // App-level Escape fallback closes the oplog/evolog drawers (they're opened
  // via 4/5 without focus, so the panel's own Escape handler can't fire). Guards
  // the soft-trap the e2e noModalTraps property (now escapeUnwindsLayers) caught.
  it('Escape closes the oplog drawer opened via keyboard', async () => {
    await mountApp()
    expect(qs('.oplog-panel')).toBeNull()
    await press('4')
    await waitFor(() => qs('.oplog-panel') !== null)
    await press('Escape')
    await waitFor(() => qs('.oplog-panel') === null)
  })

  describe('j/k with a drawer open', () => {
    const op = (id: string) => ({ id, description: id, time: 'now', is_current: id === 'op1' })
    const selectedOp = () => qs('.oplog-entry.selected .oplog-id')?.textContent
    const on = (selector: string, key: string) => fireEvent.keyDown(qs(selector)!, { key })
    async function openOplog() {
      setApiHandler('oplog', async () => [op('op1'), op('op2'), op('op3')])
      await mountApp()
      await press('4')
      await waitFor(() => document.activeElement === qs('.oplog-content') && selectedOp() === undefined)
    }

    it('the focused operation log: only its own cursor moves', async () => {
      await openOplog()
      await on('.oplog-content', 'j')
      await on('.oplog-content', 'j')
      expect([selectedOp(), selectedEntry()]).toEqual(['op2', '0'])
      await fireEvent.click(qs('.graph-row.node-row[data-entry="1"]')!)
      await on('.oplog-content', 'k')
      await on('.oplog-content', 'k') // clamped at the first operation
      expect([selectedOp(), selectedEntry()]).toEqual(['op1', '1'])
    })

    it('focus on the graph: the revision moves, the operation log stays', async () => {
      await openOplog()
      await on('.oplog-content', 'j')
      await on('.graph-row.node-row[data-entry="0"]', 'j')
      expect([selectedOp(), selectedEntry()]).toEqual(['op1', '1'])
      await press('k')
      expect([selectedOp(), selectedEntry()]).toEqual(['op1', '0'])
    })

    it('no operation listed: the revision moves', async () => {
      setApiHandler('oplog', async () => [])
      await mountApp()
      await press('4')
      await waitFor(() => qs('.oplog-content') !== null)
      await on('.oplog-content', 'j')
      expect(selectedEntry()).toBe('1')
    })

    it('rebase started from the operation log still gets j for its destination', async () => {
      await openOplog()
      await on('.oplog-content', 'R')
      await on('.oplog-content', 'j')
      expect(selectedEntry()).toBe('1')
    })

    it('the focused evolution log: j moves the revision and the log follows, ArrowDown steps its versions', async () => {
      const entry = (commit_id: string) => ({ commit_id, time: '', operation: '', predecessor_ids: [], diff: '' })
      setEvologHandler(async id => [entry(`v-${id}`), entry(`old-${id}`)])
      await mountApp()
      await press('5')
      const listed = (id: string) => waitFor(() =>
        qs('.entry-id')?.textContent === `v-${id}` && document.activeElement === qs('.entry-list'))
      await listed('cwc')
      await on('.entry-list', 'ArrowDown')
      expect([qs('.evolog-entry.selected .entry-id')?.textContent, selectedEntry()]).toEqual(['v-cwc', '0'])
      await on('.entry-list', 'j')
      expect(selectedEntry()).toBe('1')
      await listed('cmid')
    })
  })

  it("'2' switches to branches view, '1' returns to log", async () => {
    await mountApp()
    expect(qs('.bp-list')).toBeNull()
    await press('2')
    await waitFor(() => qs('.bp-list') !== null)
    // '2' → switchToBranchesView → explicit bookmarksSync.refresh(): the fetch
    // starts synchronously (bypasses the op-sync gate), so it has been recorded
    // by the time the view renders.
    expect(calls.some(c => c.method === 'bookmarks')).toBe(true)
    await press('1')
    await waitFor(() => qs('.bp-list') === null)
  })

  // Locks keyboard-gate.ts:64-71 — branches view falls through delegateBranches
  // → globalKeys → logKeys, so Space/@/n still act on the still-visible
  // RevisionGraph. delegateBranches doesn't claim Space (no preventDefault).
  it('Space in branches view falls through to logKeys (toggles check)', async () => {
    await mountApp()
    await press('2')
    await waitFor(() => qs('.bp-list') !== null)
    expect(qs('.graph-row.checked')).toBeNull()
    await press(' ')
    await waitFor(() => qs('.graph-row[data-entry="0"].checked') !== null)
  })

  // Merge-boundary lock: B added stepAnnotation/{/ } in handleLogKeys; this
  // verifies the empty-state message path (defaultFixtures has no annotations).
  it("'}' with no annotations shows the warning message", async () => {
    await mountApp()
    await press('}')
    await waitFor(() => qs('.message-text')?.textContent === 'No annotations on this revision')
  })

  // Merge-boundary lock: A's onNavigate gate must refuse during inline modes
  // (and doc/merge views) so an agent can't yank the user out of half-done
  // work. The HIGH bug was that doc-mode wasn't gated; rebase is the cheap
  // proxy here (doc-mode mount needs a docSession fixture).
  it('agent navigate is ignored during rebase mode and applied after', async () => {
    await mountApp()
    await press('R')
    await waitFor(() => qs('.statusbar.rebase-active') !== null)

    triggerNavigate({ change_id: 'cmid' })
    await waitFor(() => qs('.message-text')?.textContent?.includes('Agent navigate ignored') === true)
    expect(selectedEntry()).toBe('0')

    await press('Escape')
    await waitFor(() => qs('.statusbar.rebase-active') === null)

    triggerNavigate({ change_id: 'cmid' })
    await waitFor(() => selectedEntry() === '1')
  })

  // Agents send whatever `jj log` printed — a unique prefix must land the same
  // as the exact short id (same matcher as ?change= URLs). 'cm' uniquely
  // prefixes 'cmid' among cwc/cmid/ctrunk.
  it('agent navigate accepts a unique change_id prefix', async () => {
    await mountApp()
    triggerNavigate({ change_id: 'cm' })
    await waitFor(() => selectedEntry() === '1')
    expect(qs('.message-text')?.textContent ?? '').not.toContain('not in current revset')
  })

  // The load-bearing half: pendingNavScroll must be stamped with the matched
  // ROW's id, not the agent's ref — else the scroll effect's identity check
  // (effectiveId(selected) === pending.changeId) never matches and the file
  // scroll is silently dropped for every non-exact ref.
  it('agent navigate by prefix WITH file_path scrolls that file into view', async () => {
    setFixtures({ diffs: { kwc: '', ktrunk: '', kmid: [
      'diff --git a/src/main.ts b/src/main.ts',
      '--- a/src/main.ts', '+++ b/src/main.ts',
      '@@ -1,1 +1,1 @@', '-a', '+b', '',
    ].join('\n') } })
    const spy = vi.spyOn(Element.prototype, 'scrollIntoView')
    try {
      await mountApp()
      triggerNavigate({ change_id: 'cm', file_path: 'src/main.ts' })
      await waitFor(() => selectedEntry() === '1')
      await waitFor(() => spy.mock.contexts.some(
        el => (el as Element).getAttribute?.('data-file-path') === 'src/main.ts'))
    } finally { spy.mockRestore() }
  })

  // Bidirectional matcher: a ref LONGER than the row's short id (what
  // `jj log -T change_id` prints) resolves via "row id is a prefix of ref".
  it('agent navigate accepts a full-length id longer than the row\'s short id', async () => {
    await mountApp()
    triggerNavigate({ change_id: 'cmidqklmnopqrstuvwxyzklmnopqrstu' })
    await waitFor(() => selectedEntry() === '1')
  })

  it("agent navigate to a change_id not in the revset shows 'not in current revset'", async () => {
    await mountApp()
    triggerNavigate({ change_id: 'cnonexistent' })
    await waitFor(() => qs('.message-text')?.textContent?.includes('not in current revset') === true)
    expect(selectedEntry()).toBe('0')
  })

  // /api/pull-requests now returns colleagues' same-repo PRs too (mine:false)
  // so their branches badge; the "PRs" chip must still count only YOUR PRs or
  // a busy repo's recent window swamps it.
  it('PRs chip counts only mine; a colleague\'s PR still badges its local bookmark', async () => {
    const f = defaultFixtures()
    f.revisions[1].bookmarks = [{ name: 'them/b' }]
    setFixtures({ revisions: f.revisions, pullRequests: [
      { forge: 'github', bookmark: 'me/a', url: 'https://github.com/o/r/pull/1', number: 1, is_draft: false, mine: true },
      { forge: 'github', bookmark: 'them/b', url: 'https://github.com/o/r/pull/2', number: 2, is_draft: false, mine: false, author: 'bob' },
      { forge: 'github', bookmark: 'them/c', url: 'https://github.com/o/r/pull/3', number: 3, is_draft: true, mine: false },
    ] })
    await mountApp()
    await waitFor(() => qs('.preset-chip .chip-count') !== null)
    expect(qs('.preset-chip .chip-count')!.textContent).toBe('1')
    // …while bob's PR #2 badges the row carrying local bookmark them/b.
    await waitFor(() => qs('.graph-row[data-entry="1"] .pr-badge') !== null)
    const badge = qs('.graph-row[data-entry="1"] .pr-badge') as HTMLAnchorElement
    expect(badge.getAttribute('href')).toBe('https://github.com/o/r/pull/2')
    expect(badge.title).toContain('PR #2 by bob')
  })

  it('a PR kept through a failed listing says so on its badge and on the PRs chip', async () => {
    const f = defaultFixtures()
    f.revisions[1].bookmarks = [{ name: 'me/a' }]
    setFixtures({ revisions: f.revisions, pullRequests: [
      { forge: 'github', bookmark: 'me/a', url: 'https://github.com/o/r/pull/1', number: 1, is_draft: false, mine: true, stale: true },
    ] })
    await mountApp()
    await waitFor(() => qs('.pr-badge') !== null)
    expect((qs('.pr-badge') as HTMLElement).title).toContain('PR #1 (may be out of date)')
    const chip = [...document.querySelectorAll<HTMLElement>('.preset-chip')].find(c => c.textContent?.startsWith('PRs'))
    expect(chip?.title).toContain('may be out of date')
  })

  // The remotes name another repository now, and gh can't list it: the badges
  // are the old one's. Any other failure (a proxy's 502 among them) says nothing.
  it('drops the PR badges only when the server knows no listing for the repository', async () => {
    const f = defaultFixtures()
    f.revisions[1].bookmarks = [{ name: 'me/a' }]
    setFixtures({ revisions: f.revisions, pullRequests: [
      { forge: 'github', bookmark: 'me/a', url: 'https://github.com/o/r/pull/1', number: 1, is_draft: false, mine: true },
    ] })
    await mountApp()
    await waitFor(() => qs('.pr-badge') !== null)
    const listings = () => calls.filter(c => c.method === 'pullRequests').length
    // A push from the git modal asks for the listing again.
    async function pushAndList(e: ApiError) {
      setApiHandler('pullRequests', async () => { throw e })
      const n = listings()
      await press('g')
      await waitFor(() => qs('.modal[aria-label="Git operations"]') !== null)
      await fireEvent.keyDown(qs('.modal[aria-label="Git operations"]')!, { key: 'c' })
      await waitFor(() => listings() > n)
      await new Promise(r => setTimeout(r, 20))
    }
    await pushAndList(new ApiError('Bad Gateway', 502))
    expect(qs('.pr-badge')).not.toBeNull()
    await pushAndList(new ApiError('listing o/moved pull requests failed: exit code 1', 502, 'no_pr_list'))
    expect(qs('.pr-badge')).toBeNull()
  })

  it('agent navigate can apply a revset before selecting a change', async () => {
    await mountApp()

    await press(' ')
    expect(qs('.graph-row.checked')).not.toBeNull()

    triggerNavigate({ revset: 'trunk()..@', change_id: 'cmid' })

    await waitFor(() => selectedEntry() === '1')
    expect(calls.some(c => c.method === 'log' && c.args[0] === 'trunk()..@')).toBe(true)
    expect((qs('.revset-input') as HTMLInputElement | null)?.value).toBe('trunk()..@')
    expect(qs('.graph-row.checked')).toBeNull()
  })

  // ── Agent revset steering (POST /api/navigate {revset}) ──
  const navRevsetInput = () => (qs('.revset-input') as HTMLInputElement | null)?.value
  const logArgs = () => calls.filter(c => c.method === 'log').map(c => c.args[0])
  const lastFocus = () => [...calls].reverse().find(c => c.method === 'setFocus')?.args[0] as
    { revset?: string; change_id?: string } | undefined

  it('agent navigate revset-only replaces the filter, cursor falls back to @, focus reports it', async () => {
    await mountApp()
    await press('j')
    await waitFor(() => selectedEntry() === '1')

    triggerNavigate({ revset: 'mutable()' })

    await waitFor(() => logArgs().includes('mutable()'))
    await waitFor(() => selectedEntry() === '0') // resetSelection, like a typed revset
    expect(navRevsetInput()).toBe('mutable()')
    expect(qs('.message-bar')).toBeNull()
    // Focus reports the APPLIED revset (500ms debounced heartbeat).
    await waitFor(() => lastFocus()?.revset === 'mutable()', { timeout: 1500 })
  })

  it('agent navigate {revset:""} clears the filter back to the default log', async () => {
    await mountApp()
    triggerNavigate({ revset: 'mutable()' })
    await waitFor(() => navRevsetInput() === 'mutable()')
    await waitFor(() => logArgs().at(-1) === 'mutable()')

    triggerNavigate({ revset: '' })

    await waitFor(() => navRevsetInput() === '')
    await waitFor(() => logArgs().length >= 3 && logArgs().at(-1) === undefined)
    await waitFor(() => lastFocus()?.revset === '', { timeout: 1500 })
  })

  it('agent navigate with an invalid revset surfaces jj\'s error and does not select the change', async () => {
    setLogHandler(async (revset) => {
      if (revset === 'bad((') throw new ApiError('Failed to parse revset: bad((', 500)
      return defaultFixtures().revisions
    })
    await mountApp()

    triggerNavigate({ revset: 'bad((', change_id: 'cmid' })

    await waitFor(() => qs('.message-bar.kind-error')?.textContent?.includes('Failed to parse revset') === true)
    // Same as a user-typed bad revset: the text stays in the filter bar so it
    // can be fixed, and the log loader empties the graph (no keepValueOnError).
    // No "not in current revset" follow-up — the steer stops at the error.
    expect(navRevsetInput()).toBe('bad((')
    expect(document.querySelectorAll('.graph-row.node-row')).toHaveLength(0)
    expect(qs('.message-text')?.textContent ?? '').not.toContain('not in current revset')

    // The failed steer's target must not select on a LATER load: the user
    // fixes the revset themselves → cursor stays at the @ fallback.
    const input = qs('.revset-input') as HTMLInputElement
    input.value = 'mine()'
    await fireEvent.input(input)
    await fireEvent.keyDown(input, { key: 'Enter' })
    await waitFor(() => logArgs().at(-1) === 'mine()')
    await new Promise(r => setTimeout(r, 40))
    expect(selectedEntry()).toBe('0')
    // Focus never claimed the rejected revset.
    await waitFor(() => lastFocus()?.revset === 'mine()', { timeout: 1500 })
    expect(calls.some(c => c.method === 'setFocus' && (c.args[0] as { revset?: string }).revset === 'bad((')).toBe(false)
  })

  it('agent navigate revset + change_id NOT in the new revset: filter applied, warns, cursor at @', async () => {
    const f = defaultFixtures()
    setLogHandler(async (revset) => revset === 'trunk()..@' ? [f.revisions[0]] : f.revisions)
    await mountApp()

    triggerNavigate({ revset: 'trunk()..@', change_id: 'ctrunk' })

    await waitFor(() => qs('.message-text')?.textContent?.includes('ctrunk not in current revset') === true)
    expect(navRevsetInput()).toBe('trunk()..@')
    expect(document.querySelectorAll('.graph-row.node-row')).toHaveLength(1)
    expect(selectedEntry()).toBe('0')
  })

  it('agent navigate with a revset is ignored during an inline mode (filter + log untouched)', async () => {
    await mountApp()
    await press('R')
    await waitFor(() => qs('.statusbar.rebase-active') !== null)
    const before = logArgs().length

    triggerNavigate({ revset: 'mutable()', change_id: 'cmid' })

    await waitFor(() => qs('.message-text')?.textContent?.includes('Agent navigate ignored') === true)
    expect(navRevsetInput()).toBe('')
    expect(logArgs()).toHaveLength(before)
    expect(qs('.statusbar.rebase-active')).not.toBeNull()
  })
})

// ── Staleness model + identity-keyed cursor ─────────────────────────────────
// Locks the App-side behavior of the derived staleness design: each server
// resource's op-sync compares the op-id its value reflects against the latest
// reported op-id (lib/op-sync.svelte.ts), so a refresh suppressed by an inline
// mode/modal/mutation fires when the gate clears instead of being dropped. And
// the cursor is identity-keyed (selectedId → derived selectedIndex), so a
// refresh that shifts row positions cannot silently re-bind the cursor (and the
// diff panel) to a different revision.
// A remote's eye adds its bookmarks to the default log; it used to replace the
// log, so the working copy and every local stack dropped out of the graph.
describe('App remote visibility', () => {
  afterEach(() => { config.remoteVisibility = {} })

  it('a visible remote keeps the configured log and adds its bookmarks', async () => {
    setFixtures({ info: mkInfo({ log_revset: 'builtin_log()' }) })
    config.remoteVisibility = { '/test/repo': { origin: { visible: true } } }
    await mountApp()
    const want = '(builtin_log()) | ancestors(remote_bookmarks(remote=exact:"origin"), 2)'
    await waitFor(() => calls.some(c => c.method === 'log' && c.args[0] === want))
    expect(calls.filter(c => c.method === 'log' && String(c.args[0]).includes('remote_bookmarks')).map(c => c.args[0]))
      .toEqual([want])
  })

  const remoteBm = (name: string) => ({ name, conflict: false, synced: true, commit_id: 'kmid',
    remotes: [{ remote: 'origin', commit_id: 'kmid', description: '', author_name: '', author_email: '', commit_ts: 0, mine: false, tracked: false, ahead: 0, behind: 0 }] })
  const bpRow = (name: string) => [...document.querySelectorAll('.bp-row')]
    .find(r => r.querySelector('.bp-name')?.textContent?.trim() === name) as HTMLElement | undefined
  const visLogs = () => calls.filter(c => c.method === 'log' && String(c.args[0]).includes('remote_bookmarks')).map(c => c.args[0])

  // One bookmark's eye on a hidden remote: the log revset used to list every
  // visible remote bookmark by name, so a fetch that added or removed one
  // resubmitted it — cursor back to @, checks cleared, a half-typed draft
  // replaced — and the eye had been saved as "all the others hidden", so
  // the fetched branch joined the log by itself.
  it('a fetch that changes the remote bookmarks leaves the cursor, checks, draft and revset alone', async () => {
    setFixtures({ info: mkInfo({ log_revset: 'builtin_log()' }), bookmarks: [remoteBm('main'), remoteBm('old')] })
    await mountApp()
    await press('2')
    await waitFor(() => bpRow('main') !== undefined)
    await fireEvent.click(bpRow('main')!.querySelector('.bp-eye')!)
    const want = '(builtin_log()) | ancestors(remote_bookmarks(exact:"main", exact:"origin"), 2)'
    await waitFor(() => visLogs().includes(want))

    await press('1')
    await waitFor(() => qs('.bp-list') === null)
    await press('j')
    await waitFor(() => selectedEntry() === '1')
    await press(' ')
    await waitFor(() => qs('.graph-row[data-entry="1"].checked') !== null)
    const input = qs('.revset-input') as HTMLInputElement
    await fireEvent.focus(input)
    input.value = 'mine() & '
    await fireEvent.input(input)

    // Outside fetch: `fresh` arrives, `old` is gone. The focused revset input
    // keeps the bookmark list in step (its completions), so it reloads.
    setFixtures({ info: mkInfo({ log_revset: 'builtin_log()' }), bookmarks: [remoteBm('main'), remoteBm('fresh')] })
    const bookmarkLoads = calls.filter(c => c.method === 'bookmarks').length
    const logLoads = calls.filter(c => c.method === 'log').length
    triggerStale('op-fetch')
    await waitFor(() => calls.filter(c => c.method === 'bookmarks').length > bookmarkLoads)
    await waitFor(() => calls.filter(c => c.method === 'log').length > logLoads)
    await new Promise(r => setTimeout(r, 50))

    expect(input.value).toBe('mine() & ')
    expect(selectedEntry()).toBe('1')
    expect(qs('.graph-row[data-entry="1"].checked')).not.toBeNull()
    expect(visLogs()).toEqual([want, want])  // the op-id refresh, same revset
    // The pick is an allow-list: `fresh` is not in the revset, and never will be.
    expect(config.remoteVisibility['/test/repo']).toEqual({ origin: { visible: false, shown: ['main'] } })
  })
})

describe('staleness + identity cursor', () => {
  const logCalls = () => calls.filter(c => c.method === 'log').length

  it('an external op-id change refreshes the log', async () => {
    await mountApp()
    const before = logCalls()
    triggerStale('op-ext-1')
    await waitFor(() => logCalls() > before)
  })

  it('staleness during rebase mode is deferred — refresh fires on Escape, not dropped', async () => {
    await mountApp()
    await press('R')
    await waitFor(() => qs('.statusbar.rebase-active') !== null)

    const before = logCalls()
    triggerStale('op-ext-2')
    // Must NOT refresh while the mode is active. Real-time wait covers the
    // effect's macrotask deferral window (it re-checks gates and bails).
    await new Promise(r => setTimeout(r, 50))
    expect(logCalls()).toBe(before)

    // Exiting the mode flips a gate the (still-stale) effect depends on →
    // the refresh fires now. This is the fact the old event-callback model
    // dropped permanently.
    await press('Escape')
    await waitFor(() => qs('.statusbar.rebase-active') === null)
    await waitFor(() => logCalls() > before)
  })

  it('cursor follows revision identity when a refresh shifts row positions', async () => {
    await mountApp()
    await press('j')
    await waitFor(() => selectedEntry() === '1') // on cmid

    // External op inserts a new revision between @ and cmid → rows shift.
    const f = defaultFixtures()
    setFixtures({
      revisions: [
        f.revisions[0],
        mkRevision({ change_id: 'cnew', commit_id: 'knew', description: 'external work', parent_ids: ['kmid'] }),
        f.revisions[1],
        f.revisions[2],
      ],
    })
    triggerStale('op-ext-3')

    await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === 4)
    // cmid now sits at entry 2. An index-keyed cursor would have stayed at
    // entry 1 — the unrelated external revision — and loaded its diff.
    await waitFor(() => selectedEntry() === '2')
  })

  it('cursor falls back to the working copy when its revision disappears', async () => {
    await mountApp()
    await press('j')
    await waitFor(() => selectedEntry() === '1') // on cmid

    // External op abandons cmid.
    const f = defaultFixtures()
    setFixtures({ revisions: [f.revisions[0], f.revisions[2]] })
    triggerStale('op-ext-4')

    await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === 2)
    await waitFor(() => selectedEntry() === '0') // back on @
  })

  // Tab-switch snapshot contract (AppShell getState → initialState round-trip).
  it('getState() snapshots the cursor as identity, not index', async () => {
    const { component } = await mountApp()
    await press('j')
    await waitFor(() => selectedEntry() === '1')
    expect(component.getState().selectedId).toBe('cmid')
  })

  it('initialState.selectedId restores the cursor onto the same revision', async () => {
    render(App, { props: { initialState: {
      selectedId: 'cmid', revsetFilter: '', activeView: 'log', diffScrollTop: 0,
    } } })
    await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === 3)
    await waitFor(() => selectedEntry() === '1')
  })
})

// Tab/workspace surface: the `w`-key retarget + Cmd+K "Switch to repo" entries.
// The menu itself is hosted by AppShell (not App), so App's job is to (a) route
// `w` to the onOpenWorkspaceMenu callback and (b) surface one palette entry per
// distinct open repo group from the `tabs` prop.
describe('App tab/workspace integration', () => {
  const mkTab = (id: string, name: string) => ({
    id, kind: 'repo', name, path: '/x/' + name, repoRoot: '/x/' + name, wsName: 'default',
  })

  async function mountWith(props: Record<string, unknown>) {
    const r = render(App, { props })
    await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === 3)
    return r
  }

  it("'w' calls onOpenWorkspaceMenu and the old toolbar dropdown is gone", async () => {
    const onOpenWorkspaceMenu = vi.fn()
    await mountWith({ onOpenWorkspaceMenu })
    // The toolbar workspace dropdown was removed entirely.
    expect(qs('.toolbar-ws-dropdown')).toBeNull()
    expect(qs('.toolbar-workspace')).toBeNull()
    await press('w')
    expect(onOpenWorkspaceMenu).toHaveBeenCalledTimes(1)
  })

  it('Cmd+K surfaces "Switch to repo: <name>" per group; clicking fires onSwitchTab', async () => {
    const onSwitchTab = vi.fn()
    await mountWith({
      tabs: [mkTab('0', 'alpha'), mkTab('1', 'beta')],
      onSwitchTab,
    })
    // Open the command palette (Cmd+K).
    await fireEvent.keyDown(document.body, { key: 'k', metaKey: true })
    await waitFor(() => qs('.palette') !== null)

    const input = qs('.palette-input') as HTMLInputElement
    input.value = 'Switch to repo: beta'
    await fireEvent.input(input)

    await waitFor(() => Array.from(document.querySelectorAll('.palette-label'))
      .some(el => el.textContent?.includes('Switch to repo: beta')))
    const item = Array.from(document.querySelectorAll('.palette-item'))
      .find(el => el.querySelector('.palette-label')?.textContent?.includes('Switch to repo: beta'))!
    await fireEvent.click(item)
    expect(onSwitchTab).toHaveBeenCalledWith('1')
  })
})

// Routable URL (issue #35): AppShell parses `?change=&revset=&path=` into the
// launch tab's initialState (revsetFilter + one-shot selectRef/selectPath).
// App's job: the FIRST log load uses the revset, the ref (full or unique
// prefix) is selected off the first APPLIED load, a miss widens the revset
// exactly once via locatorRevset, and a final miss / jj error restores the
// previous revset. The slot is consumed only by applied loads, so a superseded
// first load can't trigger a spurious widen.
describe('App routable-URL initial selection', () => {
  const logCalls = () => calls.filter(c => c.method === 'log')
  const logRevsets = () => logCalls().map(c => c.args[0])
  const state = (over: Record<string, unknown>) => ({ props: { initialState: {
    selectedId: null, revsetFilter: '', activeView: 'log' as const, diffScrollTop: 0, ...over,
  } } })
  const rows = () => document.querySelectorAll('.graph-row.node-row').length
  const revsetInput = () => (qs('.revset-input') as HTMLInputElement | null)?.value
  const settle = () => new Promise(r => setTimeout(r, 40))
  // A target that is NOT in the default 3-row log. Ids chosen to pass
  // isRevisionIdLike: change id from jj's k–z alphabet, commit id hex.
  const TARGET_CHANGE = 'xtrst'
  const LOCATOR = `present(change_id(${TARGET_CHANGE})) | present(@) | present(trunk())`
  const withTarget = (): LogEntry[] =>
    [...defaultFixtures().revisions, mkRevision({ change_id: TARGET_CHANGE, commit_id: 'ff00aa', description: 'the target' })]
  function deferred<T>() {
    let resolve!: (v: T) => void, reject!: (e: unknown) => void
    const promise = new Promise<T>((res, rej) => { resolve = res; reject = rej })
    return { promise, resolve, reject }
  }

  it('selectRef (full change_id) selects that row off the first load — one log call', async () => {
    render(App, state({ selectRef: 'cmid' }))
    await waitFor(() => rows() === 3)
    await waitFor(() => selectedEntry() === '1')
    expect(logCalls()).toHaveLength(1)
    expect(qs('.message-bar.kind-warning')).toBeNull()
  })

  it('selectRef accepts a unique commit_id prefix (short ids agents print)', async () => {
    render(App, state({ selectRef: 'ktr' }))   // prefix of ktrunk
    await waitFor(() => rows() === 3)
    await waitFor(() => selectedEntry() === '2')
    expect(logCalls()).toHaveLength(1)
  })

  it('revsetFilter from the URL drives the FIRST log call (no double load)', async () => {
    render(App, state({ revsetFilter: 'mine()', selectRef: 'cwc' }))
    await waitFor(() => rows() === 3)
    await waitFor(() => selectedEntry() === '0')
    expect(logCalls()).toHaveLength(1)
    expect(logCalls()[0].args[0]).toBe('mine()')
  })

  it('(a) miss → widen ONCE via locatorRevset → FOUND: target selected, locator stays, no warning', async () => {
    setLogHandler(async (revset) => revset === LOCATOR ? withTarget() : defaultFixtures().revisions)
    render(App, state({ selectRef: TARGET_CHANGE }))
    await waitFor(() => rows() === 4)
    await waitFor(() => selectedEntry() === '3')
    await settle()
    expect(logRevsets()).toEqual([undefined, LOCATOR])
    expect(revsetInput()).toBe(LOCATOR)
    expect(qs('.message-bar.kind-warning')).toBeNull()
  })

  it('(b) first load superseded by a load that CONTAINS the target → no widen, no third call, target selected', async () => {
    const first = deferred<LogEntry[]>()
    setLogHandler((revset) => revset === undefined ? first.promise : Promise.resolve(withTarget()))
    render(App, state({ selectRef: TARGET_CHANGE }))
    await waitFor(() => logCalls().length === 1)
    // User submits a revset while load #1 is still in flight → load #2 supersedes it.
    const input = qs('.revset-input') as HTMLInputElement
    input.value = 'mine()'
    await fireEvent.input(input)
    await fireEvent.keyDown(input, { key: 'Enter' })
    await waitFor(() => rows() === 4)
    // Load #1 lands late (superseded) WITHOUT the target — must not widen.
    first.resolve(defaultFixtures().revisions)
    await waitFor(() => selectedEntry() === '3')
    await settle()
    expect(logRevsets()).toEqual([undefined, 'mine()'])
    expect(revsetInput()).toBe('mine()')
    expect(qs('.message-bar.kind-warning')).toBeNull()
  })

  it.each([
    ['ERRORS (ambiguous prefix)', new ApiError('Commit ID prefix "00ff" is ambiguous', 500), 'ambiguous', ['mine()']],
    // The rows are still the previous revset's: nothing to load.
    ['gets no answer', new TypeError('Failed to fetch'), "The lookup of 00ff got no answer, so the list stays as it was. The revision list couldn't load", []],
  ])('(c) widen load %s → previous revset restored, the reason kept, no not-found overwrite', async (_, error, said, reload) => {
    const AMBIG = '00ff'
    const loc = `present(commit_id(${AMBIG})) | present(@) | present(trunk())`
    setLogHandler(async (revset) => {
      if (revset === loc) throw error
      return defaultFixtures().revisions
    })
    render(App, state({ revsetFilter: 'mine()', selectRef: AMBIG }))
    await waitFor(() => qs('.message-bar') !== null)
    await waitFor(() => rows() === 3)
    await settle()
    expect(logRevsets()).toEqual(['mine()', loc, ...reload])
    expect(revsetInput()).toBe('mine()')
    expect(qs('.message-bar.kind-error')?.textContent).toContain(said)
    expect(qs('.message-bar.kind-warning')).toBeNull()
    expect(selectedEntry()).toBe('0') // fell back to @
  })

  it('(d) miss → widen → still missing: previous revset restored + warning, exactly one widen', async () => {
    setLogHandler(async () => defaultFixtures().revisions)
    render(App, state({ revsetFilter: 'mine()', selectRef: 'zzzz' }))
    await waitFor(() => logCalls().length === 3)
    await waitFor(() => qs('.message-bar.kind-warning') !== null)
    await settle()
    expect(logRevsets()).toEqual(['mine()', 'present(change_id(zzzz)) | present(@) | present(trunk())', 'mine()'])
    expect(revsetInput()).toBe('mine()')
    expect(qs('.message-bar.kind-warning')?.textContent).toContain('zzzz')
    expect(selectedEntry()).toBe('0')
  })

  it('(d′) user replaces our locator mid-widen — their revset wins: no restore, no stale warning', async () => {
    const widen = deferred<LogEntry[]>()
    const loc = 'present(change_id(zzzz)) | present(@) | present(trunk())'
    setLogHandler((revset) => revset === loc ? widen.promise : Promise.resolve(defaultFixtures().revisions))
    render(App, state({ selectRef: 'zzzz' }))
    await waitFor(() => logCalls().length === 2) // widen in flight
    const input = qs('.revset-input') as HTMLInputElement
    input.value = 'trunk()'
    await fireEvent.input(input)
    await fireEvent.keyDown(input, { key: 'Enter' }) // userRevsetSubmit drops the spent slot
    await waitFor(() => logCalls().length === 3)
    widen.resolve(defaultFixtures().revisions) // superseded — ignored
    await waitFor(() => rows() === 3)
    await settle()
    expect(logRevsets()).toEqual([undefined, loc, 'trunk()']) // no restore reload
    expect(revsetInput()).toBe('trunk()')
    // The locator load never landed, so "not found (also tried …)" would be a
    // lie about the user's unrelated view — nothing is shown.
    expect(qs('.message-bar.kind-warning')).toBeNull()
  })

  it('(f) an armed slot that outlives an ERRORED first load never widens over the user\'s next revset', async () => {
    setLogHandler(async (revset) => {
      if (revset === 'bad(') throw new ApiError('syntax error', 500)
      return defaultFixtures().revisions // no zzzz anywhere
    })
    render(App, state({ revsetFilter: 'bad(', selectRef: 'zzzz' }))
    await waitFor(() => qs('.message-bar.kind-error') !== null)
    const input = qs('.revset-input') as HTMLInputElement
    input.value = 'mine()'
    await fireEvent.input(input)
    await fireEvent.keyDown(input, { key: 'Enter' })
    await waitFor(() => rows() === 3)
    await settle()
    // Demoted to plain: a miss ends silently — no locator load, filter kept.
    expect(logRevsets()).toEqual(['bad(', 'mine()'])
    expect(revsetInput()).toBe('mine()')
    expect(qs('.message-bar.kind-warning')).toBeNull()
  })

  it('(e) ?change=main (a bookmark, not an id) → "use ?revset=" warning, no revset built', async () => {
    render(App, state({ selectRef: 'main' }))
    await waitFor(() => rows() === 3)
    await waitFor(() => qs('.message-bar.kind-warning') !== null)
    expect(qs('.message-bar.kind-warning')?.textContent).toContain('?revset=')
    await settle()
    expect(logRevsets()).toEqual([undefined])
    expect(revsetInput()).toBe('')
  })

  it('?path= alone arms a scroll against @ without any extra load', async () => {
    render(App, state({ selectPath: 'src/main.ts' }))
    await waitFor(() => rows() === 3)
    await waitFor(() => selectedEntry() === '0')
    await settle()
    expect(logCalls()).toHaveLength(1)
    expect(qs('.message-bar.kind-warning')).toBeNull()
  })

  // End-to-end through AppShell: parse location.search → seed → strip.
  it('AppShell: ?change=<prefix>&revset= selects the row, drives the first log, strips the URL', async () => {
    history.replaceState(null, '', '/?keep=1&change=cmi&revset=mine()')
    const { default: AppShell } = await import('./AppShell.svelte')
    render(AppShell)
    // Stripped synchronously at boot, unrelated params preserved.
    expect(location.search).toBe('?keep=1')
    await waitFor(() => rows() === 3)
    await waitFor(() => selectedEntry() === '1')
    expect(logCalls()[0].args[0]).toBe('mine()')
    history.replaceState(null, '', '/')
  })

  it('a non-id ref (revset syntax) is never interpolated into a revset — warns without widening', async () => {
    render(App, state({ selectRef: 'main@origin' }))
    await waitFor(() => rows() === 3)
    await waitFor(() => qs('.message-bar.kind-warning') !== null)
    expect(qs('.message-bar.kind-warning')?.textContent).toContain('?revset=')
    expect(logCalls()).toHaveLength(1)
  })
})

// ── The connection to lightjj is lost ───────────────────────────────────────
// The reload after an operation gets no answer either. It emptied the graph, took
// an open description editor with it, and replaced what was said of the operation.
describe('App while the connection is down', () => {
  const sleep = (ms: number) => new Promise(r => setTimeout(r, ms))
  const MAYBE = 'No answer — the operation may have completed (check the log)'
  const UNREAD = "The revision list couldn't load: Failed to fetch"
  const shown = () => document.querySelectorAll('.graph-row.node-row').length
  const text = () => qs('.message-text')?.textContent
  const logs = () => calls.filter(c => c.method === 'log').length
  const lost = async () => { throw new TypeError('Failed to fetch') }
  const editor = () => qs('.desc-editor textarea') as HTMLTextAreaElement | null
  /** Its text, typed on cmid (row 1), sent and lost. */
  async function describeLost() {
    await mountApp()
    await fireEvent.click(qs('.graph-row.node-row[data-entry="1"]')!)
    await waitFor(() => selectedEntry() === '1')
    await press('e')
    await waitFor(() => editor() !== null)
    editor()!.value = 'TYPED'
    await fireEvent.input(editor()!)
    setMutationError('describe', answerCut('No answer', 0))
    setLogHandler(lost)
    await fireEvent.keyDown(editor()!, { key: 'Enter', metaKey: true })
  }

  it('keeps the list, the editor and what was said of the save; once back, reloads the list', async () => {
    await describeLost()
    await waitFor(() => text() === `${MAYBE}. ${UNREAD}`)
    expect(qs('.message-bar')!.className).toContain('kind-warning')
    expect([shown(), editor()?.value, selectedEntry()]).toEqual([3, 'TYPED', '1'])
    // Failing again doesn't say it twice.
    triggerSSEState(false)
    triggerSSEState(true)
    await waitFor(() => logs() === 3)
    await sleep(20)
    expect(text()).toBe(`${MAYBE}. ${UNREAD}`)
    setLogHandler(async () => [...defaultFixtures().revisions, mkRevision({ change_id: 'cnew', commit_id: 'knew' })])
    triggerSSEState(false)
    triggerSSEState(true)
    await waitFor(() => shown() === 4)
    expect([text(), editor()?.value]).toEqual([MAYBE, 'TYPED'])
    // Nothing failed since: nothing to try again.
    triggerSSEState(false)
    triggerSSEState(true)
    await sleep(20)
    expect(logs()).toBe(4)
  })

  it('a reload refused after a restart keeps them too, and says so', async () => {
    await describeLost()
    await waitFor(() => text() === `${MAYBE}. ${UNREAD}`)
    setLogHandler(async () => { throw new ApiError("lightjj restarted, so this didn't run: try again", 409, 'server_restarted') })
    triggerStale('op-1')
    await waitFor(() => text() === `${MAYBE}. lightjj restarted, so the revision list couldn't load: try again`)
    expect([shown(), editor()?.value]).toEqual([3, 'TYPED'])
  })

  it('an operation that was answered is still reported', async () => {
    await mountApp()
    setLogHandler(lost)
    await press('u')
    await waitFor(() => text()?.includes(UNREAD) === true)
    expect(text()).not.toBe(UNREAD)
    expect(qs('.message-bar')!.className).toContain('kind-warning')
    expect(shown()).toBe(3)
  })

  it('a refresh says that it failed, and nothing more once the list is back', async () => {
    await mountApp()
    setLogHandler(lost)
    await press('r')
    await waitFor(() => text() === UNREAD)
    expect(shown()).toBe(3)
    setLogHandler(null)
    triggerSSEState(false)
    triggerSSEState(true)
    await waitFor(() => qs('.message-bar') === null)
  })

  it('what is said after a failed load outlives the next good one', async () => {
    await mountApp()
    setLogHandler(lost)
    await press('r')
    await waitFor(() => text() === UNREAD)
    await press('u')
    await waitFor(() => text()?.endsWith(UNREAD) === true && text() !== UNREAD)
    const undone = text()!.slice(0, -`. ${UNREAD}`.length)
    setLogHandler(null)
    triggerSSEState(false)
    triggerSSEState(true)
    await waitFor(() => text()?.includes(UNREAD) === false)
    expect(text()).toBe(undone)
  })

  // What was asked of the list with a load that got no answer. Kept for the next
  // good one, it swapped the rows or moved the cursor under what was being typed by
  // then: the editor went, and the letters after it ran as shortcuts.
  describe('what got no answer is given up', () => {
    afterEach(() => { config.remoteVisibility = {} })
    const far = () => mkRevision({ change_id: 'cfar', commit_id: 'kfar' })
    const ref = { remote: '', commit_id: 'kfar', description: '', author_name: '', author_email: '', commit_ts: 0, mine: true, tracked: false, ahead: 0, behind: 0 }
    const input = () => qs('.revset-input') as HTMLInputElement
    const lastLog = () => calls.filter(c => c.method === 'log').at(-1)!.args[0]
    const EYES = '(builtin_log()) | ancestors(remote_bookmarks(remote=exact:"origin"), 2)'
    const JUMP = 'ancestors(bookmarks(exact:"far"), 20) | @'
    const kept = (what: string) => `${what} got no answer, so the list stays as it was`
    async function submit(revset: string) {
      await fireEvent.input(input(), { target: { value: revset } })
      await fireEvent.keyDown(input(), { key: 'Enter' })
    }
    async function branches() {
      await press('2')
      await waitFor(() => qs('.bp-row .bp-name') !== null)
    }
    const eye = () => fireEvent.click(qs('.bp-eye')!)
    const jump = () => fireEvent.click(qs('.bp-row')!)
    /** A log for each filter: `applied` keeps its rows, with the jump's target now among them. */
    const answers = (applied: string | undefined) => setLogHandler(async revset =>
      revset === applied ? [...defaultFixtures().revisions, far()] : [far()])
    function back() {
      triggerSSEState(false)
      triggerSSEState(true)
    }

    it.each<{ name: string; first?: () => Promise<unknown>; ask: () => unknown; applied?: string; what?: string; draft: string }>([
      { name: 'a typed filter', ask: () => submit('none()'), draft: 'none()' },
      { name: 'a preset', ask: () => fireEvent.click([...document.querySelectorAll('.preset-chip')].find(c => c.textContent === 'WIP')!), draft: 'trunk()..@' },
      { name: 'a cleared filter', first: () => submit('mine()'), ask: () => fireEvent.keyDown(input(), { key: 'Escape' }), applied: 'mine()', draft: '' },
      { name: 'a jump', first: branches, ask: jump, what: 'The jump', draft: JUMP },
      { name: 'a jump under its own filter', first: async () => { await submit(JUMP); await branches() }, ask: jump, applied: JUMP, what: 'The jump', draft: JUMP },
      { name: "an agent's filter", ask: () => triggerNavigate({ revset: 'none()', change_id: 'cfar' }), what: 'The jump', draft: 'none()' },
      { name: "a remote's eye", first: branches, ask: eye, draft: EYES },
      { name: "a remote's eye in another window", ask: () => { config.remoteVisibility = { '/test/repo': { origin: { visible: true } } } }, draft: EYES },
    ])('$name', async ({ first, ask, applied, what = 'The new filter', draft }) => {
      setFixtures({ info: mkInfo({ log_revset: 'builtin_log()' }), bookmarks: [
        { name: 'far', conflict: false, synced: false, commit_id: 'kfar', local: ref, remotes: [{ ...ref, remote: 'origin' }] }] })
      await mountApp()
      await waitFor(() => calls.some(c => c.method === 'info'))
      await sleep(0)
      await first?.()
      await waitFor(() => lastLog() === applied)
      await sleep(20)
      setLogHandler(lost)
      await ask()
      await waitFor(() => text() === `${kept(what)}. ${UNREAD}`)
      expect(input().value).toBe(draft) // Enter asks again
      await press('1')
      await fireEvent.click(qs('.graph-row.node-row[data-entry="1"]')!)
      await waitFor(() => selectedEntry() === '1')
      await press('e')
      await waitFor(() => editor() !== null)
      await fireEvent.input(editor()!, { target: { value: 'TYPED' } })
      answers(applied)
      back()
      await waitFor(() => shown() !== 3)
      await sleep(20)
      expect([lastLog(), shown(), selectedEntry(), editor()?.value]).toEqual([applied, 4, '1', 'TYPED'])
      expect([text(), input().value]).toEqual([kept(what), draft])
    })

    it('Enter asks for the filter again', async () => {
      await mountApp()
      setLogHandler(lost)
      await submit('none()')
      await waitFor(() => text() === `${kept('The new filter')}. ${UNREAD}`)
      answers(undefined)
      await fireEvent.keyDown(input(), { key: 'Enter' })
      await waitFor(() => shown() === 1)
      expect([lastLog(), qs('.message-bar')]).toEqual(['none()', null])
    })

    it('an operation pressed while the filter was out is still reported', async () => {
      await mountApp()
      const drop: (() => void)[] = []
      setLogHandler(() => new Promise((_, no) => { drop.push(() => no(new TypeError('Failed to fetch'))) }))
      await submit('none()')
      await waitFor(() => drop.length === 1)
      input().blur()
      await press('u')
      await waitFor(() => drop.length === 2)
      const undone = text()
      expect(undone).toBeTruthy()
      drop[1]()
      await waitFor(() => text()?.includes(UNREAD) === true)
      expect(text()).toBe(`${undone}. ${kept('The new filter')}. ${UNREAD}`)
    })

    // No rows are kept, so none can be swapped: the filter waits for the connection.
    it('a filter asked for over an empty list loads by itself', async () => {
      await mountApp()
      setLogHandler(async () => [])
      await submit('none()')
      await waitFor(() => shown() === 0)
      setLogHandler(lost)
      await submit('mine()')
      await waitFor(() => text() === UNREAD)
      setLogHandler(null)
      back()
      await waitFor(() => shown() === 3)
      expect([lastLog(), qs('.message-bar')]).toEqual(['mine()', null])
    })

    // The eye itself has moved: the list follows the next one, wherever it is pressed.
    it.each<[string, () => unknown]>([
      ['here', eye],
      ['in another window', () => { config.remoteVisibility = { '/test/repo': { origin: { visible: false, shown: ['far'] } } } }],
    ])('the list still follows the eyes, pressed %s', async (where, next) => {
      setFixtures({ info: mkInfo({ log_revset: 'builtin_log()' }), bookmarks: [
        { name: 'far', conflict: false, synced: false, commit_id: 'kfar', local: ref, remotes: [{ ...ref, remote: 'origin' }] }] })
      await mountApp()
      await branches()
      setLogHandler(lost)
      await eye()
      await waitFor(() => text() === `${kept('The new filter')}. ${UNREAD}`)
      answers(undefined)
      const before = logs()
      await next()
      await waitFor(() => logs() > before)
      const now = where === 'here' ? '' : '(builtin_log()) | ancestors(remote_bookmarks(exact:"far", exact:"origin"), 2)'
      expect([lastLog() ?? '', input().value]).toEqual([now, now])
    })

    it('a cleared input no longer follows the eyes', async () => {
      setFixtures({ info: mkInfo({ log_revset: 'builtin_log()' }), bookmarks: [
        { name: 'far', conflict: false, synced: false, commit_id: 'kfar', local: ref, remotes: [{ ...ref, remote: 'origin' }] }] })
      await mountApp()
      await branches()
      setLogHandler(lost)
      await eye()
      await waitFor(() => text() === `${kept('The new filter')}. ${UNREAD}`)
      await fireEvent.keyDown(input(), { key: 'Escape' })
      expect(input().value).toBe('')
      const before = logs()
      await eye()
      await sleep(30)
      expect(logs()).toBe(before)
    })
  })

  it('the operation log and the bookmarks keep their rows', async () => {
    setApiHandler('oplog', async () => [{ id: 'op1', description: 'an op', time: 'now', is_current: true }])
    setFixtures({ bookmarks: [{ name: 'feat', conflict: false, synced: false, commit_id: 'kmid',
      local: { remote: '', commit_id: 'kmid', description: '', author_name: '', author_email: '', commit_ts: 0, mine: true, tracked: false, ahead: 0, behind: 0 } }] })
    await mountApp()
    await press('4')
    await waitFor(() => document.querySelectorAll('.oplog-entry').length === 1)
    setApiHandler('oplog', lost)
    triggerStale('op-1')
    await waitFor(() => qs('.oplog-panel [role=alert]') !== null)
    expect(document.querySelectorAll('.oplog-entry')).toHaveLength(1)
    await press('2')
    await waitFor(() => document.querySelectorAll('.bp-row').length === 1)
    setApiHandler('bookmarks', lost)
    triggerStale('op-2')
    await waitFor(() => qs('.bp-list [role=alert]') !== null)
    expect(document.querySelectorAll('.bp-row')).toHaveLength(1)
  })

  it("the evolution log keeps a revision's versions, never another's", async () => {
    setEvologHandler(async id => [{ commit_id: `v-${id}`, time: '', op: '', predecessor_ids: [] } as never])
    await mountApp()
    await press('5')
    const versions = () => [...document.querySelectorAll('.entry-id')].map(e => e.textContent)
    await waitFor(() => versions().join() === 'v-cwc')
    setEvologHandler(lost)
    triggerStale('op-1')
    await waitFor(() => text() === "The evolution log couldn't load: Failed to fetch")
    expect(versions()).toEqual(['v-cwc'])
    await fireEvent.click(qs('.graph-row.node-row[data-entry="1"]')!)
    await waitFor(() => versions().length === 0)
  })

  it('the evolution log alone failed: it loads again, and what was said of it goes', async () => {
    setEvologHandler(lost)
    await mountApp()
    await press('5')
    await waitFor(() => text() === "The evolution log couldn't load: Failed to fetch")
    setEvologHandler(async id => [{ commit_id: `v-${id}`, time: '', op: '', predecessor_ids: [] } as never])
    const before = logs()
    triggerSSEState(false)
    triggerSSEState(true)
    await waitFor(() => qs('.entry-id')?.textContent === 'v-cwc')
    await waitFor(() => qs('.message-bar') === null)
    expect(logs()).toBe(before)
  })

  it('the evolution log is asked for once when the revision list failed too', async () => {
    const asked = vi.fn(lost)
    setEvologHandler(asked)
    await mountApp()
    await press('5')
    setLogHandler(lost)
    await press('r')
    await waitFor(() => text()?.includes(UNREAD) === true)
    const before = asked.mock.calls.length
    setLogHandler(null)
    triggerSSEState(false)
    triggerSSEState(true)
    await waitFor(() => asked.mock.calls.length > before)
    await sleep(20)
    expect(asked.mock.calls.length).toBe(before + 1)
  })

  it('an evolution log that loads leaves what was said of the diff', async () => {
    await mountApp()
    setApiHandler('diff', lost)
    await fireEvent.click(qs('.graph-row.node-row[data-entry="1"]')!)
    await waitFor(() => text() === "The diff couldn't load: Failed to fetch")
    setEvologHandler(async id => [{ commit_id: `v-${id}`, time: '', op: '', predecessor_ids: [] } as never])
    await press('5')
    await waitFor(() => qs('.entry-id')?.textContent === 'v-cmid')
    await sleep(20)
    expect(text()).toBe("The diff couldn't load: Failed to fetch")
  })
})

// ── Write targets are bound when a surface opens ────────────────────────────
// Each of these used to resolve its target from the live cursor at SUBMIT time,
// so a click, refresh, or agent navigate in between redirected the write.
describe('App write targets', () => {
  const sleep = (ms: number) => new Promise(r => setTimeout(r, ms))
  const row = (i: number) => qs(`.graph-row.node-row[data-entry="${i}"]`)!
  const editor = () => qs('.desc-editor textarea') as HTMLTextAreaElement | null
  const label = () => qs('.desc-label')?.textContent?.trim()
  const writes = () => calls.filter(c => ['describe', 'commit', 'bookmarkSet', 'rebase', 'squash', 'split', 'restoreFrom'].includes(c.method))
  const save = () => fireEvent.keyDown(editor()!, { key: 'Enter', metaKey: true })
  async function type(text: string) {
    editor()!.value = text
    await fireEvent.input(editor()!)
  }
  /** Open the describe editor on cmid (row 1) with a dirty draft. */
  async function draftOnCmid() {
    await mountApp()
    await fireEvent.click(row(1))
    await waitFor(() => selectedEntry() === '1')
    await press('e')
    await waitFor(() => editor() !== null)
    await type('DRAFT')
  }

  it('commit editor never leaks into a later describe', async () => {
    await mountApp()
    await press('c')
    await waitFor(() => label()?.startsWith('Commit cwc') === true)
    await fireEvent.click(row(1))
    await waitFor(() => editor() === null)
    await press('e')
    await waitFor(() => label()?.startsWith('Description for cmid') === true)
    await type('new text')
    await save()
    await waitFor(() => writes().length === 1)
    expect(writes()[0]).toMatchObject({ method: 'describe', args: ['cmid', 'new text', 'kmid', {}] })
  })

  // The save carries the commit the editor read its text from, and the server
  // refuses it (409 content_changed) when the description changed outside since
  // (CLI, agent, another tab). Found with jj describe run while the editor was
  // open: the outside text was overwritten without a word.
  it.each([
    ['describe', 'Not saved', async () => { await draftOnCmid() }, ['cmid', 'DRAFT']],
    ['commit', 'Not committed', async () => {
      await mountApp()
      await press('c')
      await waitFor(() => editor() !== null)
      await type('DRAFT')
    }, ['DRAFT']],
  ] as const)('%s refused for an outside change keeps the draft; the next save overwrites', async (method, notDone, open, args) => {
    setMutationError(method, new ApiError('the description of x changed since you opened it', 409, 'content_changed'))
    await open()
    const base = method === 'describe' ? 'kmid' : 'kwc'
    await save()
    await waitFor(() => qs('.message-text')?.textContent?.includes(notDone) === true)
    expect(qs('.message-text')!.textContent).toContain('save again to overwrite')
    expect(editor()!.value).toBe('DRAFT')
    const bound = method === 'describe' ? [{}] : [{ expectChangeId: 'cwc' }] // cmid goes by change_id: nothing to bind
    expect(writes()).toMatchObject([{ method, args: [...args, base, ...bound] }])
    await save()
    await waitFor(() => writes().length === 2)
    expect(writes()[1]).toMatchObject({ method, args: [...args, undefined, ...bound] })
  })

  // The log row holds only the first line. Opened with that when the full text
  // couldn't be read, the editor saved it over the whole message.
  it.each([
    ['e', 'cmid', 'kmid', 'Description for cmid'],
    ['c', 'cwc', 'kwc', 'Commit cwc'],
  ])("'%s' opens no editor when the description can't be read; pressing it again asks again", async (key, id, commit, title) => {
    const whole = 'first line\n\nthe body\n'
    setFixtures({ descriptions: { ...defaultFixtures().descriptions, [commit]: whole } })
    let broken = true
    setApiHandler('description', () => broken ? Promise.reject(new Error('jj said no')) : Promise.resolve({ description: whole }))
    await mountApp()
    await fireEvent.click(row(1))
    await waitFor(() => selectedEntry() === '1')
    const reads = () => calls.filter(c => c.method === 'description' && c.args[0] === commit).length
    for (let i = 0; i < 2; i++) {
      const before = reads()
      await press(key)
      await waitFor(() => reads() > before)
      await waitFor(() => qs('.message-text')?.textContent?.includes(`Couldn't read the description of ${id}`) === true)
      expect(qs('.message-text')!.textContent).toContain('jj said no')
      await sleep(30)
      expect(editor()).toBeNull()
    }
    broken = false
    await press(key)
    await waitFor(() => editor() !== null)
    expect(label()).toBe(title)
    expect(editor()!.value).toBe(whole)
    expect(qs('.message-text')).toBeNull() // the failure's message went with it
    expect(writes()).toEqual([])
  })

  // A draft typed for another revision is replaced only by an editor that opens.
  it("a description that can't be read leaves a draft for another revision alone", async () => {
    await draftOnCmid()
    setApiHandler('description', () => Promise.reject(new Error('jj said no')))
    await press('c')
    await waitFor(() => qs('.message-text')?.textContent?.includes("Couldn't read the description of cwc") === true)
    expect(editor()).toBeNull()
    await fireEvent.click(row(1))
    await waitFor(() => editor()?.value === 'DRAFT')
  })

  /** Choose a command from the palette, the one way to it while the editor has focus. */
  async function palette(query: string) {
    await fireEvent.keyDown(document.activeElement ?? document.body, { key: 'k', metaKey: true })
    await waitFor(() => qs('.palette') !== null)
    const input = qs('.palette-input') as HTMLInputElement
    input.value = query
    await fireEvent.input(input)
    await waitFor(() => qs('.palette-item')?.textContent?.includes(query) === true)
    await fireEvent.keyDown(input, { key: 'Enter' })
    await waitFor(() => qs('.palette') === null)
  }
  const DESCRIBE = { key: 'e', command: 'Edit description', title: 'Description for cwc', method: 'describe', saved: ['cwc', 'TYPED', 'kwc', {}] }
  const COMMIT = { key: 'c', command: 'Commit working copy', title: 'Commit cwc', method: 'commit', saved: ['TYPED', 'kwc', { expectChangeId: 'cwc' }] }
  const SWITCHES = [['Describe to Commit', DESCRIBE, COMMIT], ['Commit to Describe', COMMIT, DESCRIBE]] as const

  // Describe and Commit edit the same message. Choosing one over the other used
  // to replace typed text with the saved message, without a word.
  it.each(SWITCHES)('%s keeps the typed text, still bound to the commit it was read from', async (_, from, to) => {
    await mountApp()
    await press(from.key)
    await waitFor(() => label() === from.title)
    await type('TYPED')
    // Rewritten meanwhile: a save bound to this commit would overwrite its text unasked.
    const [wc, ...rest] = defaultFixtures().revisions
    setFixtures({ revisions: [{ ...wc, commit: { ...wc.commit, commit_id: 'kwc2' } }, ...rest] })
    triggerStale('op-rewritten')
    await waitFor(() => calls.filter(c => c.method === 'log').length > 1)
    await sleep(30)
    await palette(to.command)
    await waitFor(() => label() === to.title)
    expect(editor()!.value).toBe('TYPED')
    await waitFor(() => document.activeElement === editor())
    await save()
    await waitFor(() => writes().length === 1)
    expect(writes()[0]).toMatchObject({ method: to.method, args: to.saved })
    await waitFor(() => editor() === null)
  })

  it.each(SWITCHES)('%s keeps text typed while the message was being read', async (_, from, to) => {
    await mountApp()
    await press(from.key)
    await waitFor(() => label() === from.title)
    const [wc, ...rest] = defaultFixtures().revisions
    setFixtures({ revisions: [{ ...wc, commit: { ...wc.commit, commit_id: 'kwc2' } }, ...rest] })
    let land: (() => void) | undefined
    setApiHandler('description', () => new Promise(r => { land = () => r({ description: 'old' }) }))
    triggerStale('op-rewritten')
    await waitFor(() => calls.filter(c => c.method === 'log').length > 1)
    await sleep(30)
    await palette(to.command)
    await waitFor(() => land !== undefined)
    await type('TYPED')
    land!()
    await waitFor(() => label() === to.title)
    expect(editor()!.value).toBe('TYPED')
  })

  it('a draft left on @ comes back, focused, in the commit editor', async () => {
    await mountApp()
    await press('e')
    await waitFor(() => editor() !== null)
    await type('TYPED')
    await fireEvent.click(row(1))
    await waitFor(() => editor() === null)
    // The header, and the editor in it, mounts only once @'s diff lands.
    const [wc, ...rest] = defaultFixtures().revisions
    setFixtures({ revisions: [{ ...wc, commit: { ...wc.commit, commit_id: 'kwc2' } }, ...rest] })
    triggerStale('op-rewritten')
    await waitFor(() => calls.filter(c => c.method === 'log').length > 1)
    await sleep(30)
    setApiDelay('diff', 100)
    await press('c')
    await waitFor(() => label() === 'Commit cwc')
    expect(editor()!.value).toBe('TYPED')
    await sleep(50)
    expect(document.activeElement).toBe(editor())
  })

  it('Commit chosen while a describe is being saved stays open, with nothing left to lose', async () => {
    await mountApp()
    await press('e')
    await waitFor(() => editor() !== null)
    await type('TYPED')
    let land: (() => void) | undefined
    setApiHandler('describe', () => new Promise(r => { land = () => r({ output: '' }) }))
    await save()
    await waitFor(() => land !== undefined)
    await palette('Commit working copy')
    const [wc, ...rest] = defaultFixtures().revisions
    setFixtures({ revisions: [{ ...wc, commit: { ...wc.commit, commit_id: 'kwc2' } }, ...rest] })
    land!()
    await sleep(50)
    expect(label()).toBe('Commit cwc')
    expect(editor()!.value).toBe('TYPED')
    await save()
    await waitFor(() => writes().length === 2)
    expect(writes()[1]).toMatchObject({ method: 'commit', args: ['TYPED', 'kwc2', { expectChangeId: 'cwc' }] })
  })

  // `jj commit` takes whatever @ is, and the log can be behind it: `jj new` in
  // a terminal, then Commit at once, gave the new change the old one's message.
  it.each([
    ['its change', {}, 'cwc', { expectChangeId: 'cwc' }],
    ['its commit when divergent', { divergent: true }, 'kwc', { expectCommitId: 'kwc' }],
  ])('a commit names @ by %s; refused because @ moved, it keeps the text', async (_, extra, id, at) => {
    const [wc, ...rest] = defaultFixtures().revisions
    setFixtures({ revisions: [{ ...wc, commit: { ...wc.commit, ...extra } }, ...rest] })
    await mountApp()
    await press('c')
    await waitFor(() => editor() !== null)
    await type('TYPED')
    setMutationError('commit', new ApiError(`the working copy is no longer at ${id}`, 409, 'wc_moved'))
    // Pressing again is refused the same way, not taken as "commit anyway".
    for (let n = 1; n <= 2; n++) {
      await save()
      await waitFor(() => writes().length === n)
      expect(writes()[n - 1]).toMatchObject({ method: 'commit', args: ['TYPED', 'kwc', at] })
      await waitFor(() => qs('.message-text')?.textContent === `Not committed — the working copy is no longer at ${id}. Your text is still here: choose Describe to save it there.`)
      expect(editor()!.value).toBe('TYPED')
    }
    // What the message offers.
    await fireEvent.click(qs('.describe-btn')!)
    await waitFor(() => label() === 'Description for cwc')
    await save()
    await waitFor(() => writes().length === 3)
    expect(writes()[2]).toMatchObject({ method: 'describe', args: [id, 'TYPED', 'kwc', 'divergent' in extra ? { kwc: 'kwc' } : {}] })
  })

  // The commit has probably run, so @ is a new change by then: pressing again
  // must not commit that one with the same message.
  it('a commit whose answer is cut short keeps the text, and pressing again stays bound to its change', async () => {
    await mountApp()
    await press('c')
    await waitFor(() => editor() !== null)
    await type('TYPED')
    setApiHandler('commit', async () => undefined)
    await save()
    await waitFor(() => qs('.message-text')?.textContent === 'The answer was cut short — the operation may have completed (check the log)')
    expect(editor()!.value).toBe('TYPED')
    // The list is still behind: the server refuses it.
    setMutationError('commit', new ApiError('the working copy is no longer at cwc', 409, 'wc_moved'))
    await save()
    await waitFor(() => qs('.message-text')?.textContent?.includes('It may have been committed already — the working copy is no longer at cwc') === true)
    expect(writes().map(w => w.args)).toEqual(Array(2).fill(['TYPED', 'kwc', { expectChangeId: 'cwc' }]))
    // The list shows the new @: nothing is sent.
    const [wc, ...rest] = defaultFixtures().revisions
    setFixtures({ revisions: [mkRevision({ change_id: 'cnew', commit_id: 'knew', is_working_copy: true }),
      { ...wc, commit: { ...wc.commit, commit_id: 'kwc2', is_working_copy: false } }, ...rest] })
    triggerStale('op-committed')
    await waitFor(() => qs('.graph-row.wc.node-row')?.textContent?.includes('cnew') === true)
    await save()
    await sleep(30)
    expect(qs('.message-text')?.textContent).not.toContain('Not committed')
    expect(writes()).toHaveLength(2)
    expect(editor()!.value).toBe('TYPED')
  })

  /** The list once `jj commit` has run: the change is described, @ a new one on it. */
  function committed(text: string) {
    const f = defaultFixtures()
    const [wc, ...rest] = f.revisions
    setFixtures({
      revisions: [mkRevision({ change_id: 'cnew', commit_id: 'knew', is_working_copy: true, parent_ids: ['kwc2'] }),
        { ...wc, commit: { ...wc.commit, commit_id: 'kwc2', is_working_copy: false } }, ...rest],
      descriptions: { ...f.descriptions, kwc2: text },
    })
  }

  // The log tells: no second press is needed, and none can be sent astray.
  it('a commit that went through though its answer was cut short closes the editor and says so', async () => {
    await mountApp()
    await press('c')
    await waitFor(() => editor() !== null)
    await type('TYPED')
    setApiHandler('commit', async () => { committed('TYPED\n'); return undefined })
    await save()
    await waitFor(() => editor() === null)
    expect(qs('.message-bar.kind-warning .message-text')?.textContent)
      .toBe('Committed working copy, but the answer was lost, so a warning may be missing (check the log)')
  })

  // The list couldn't be read either (the connection is down). Pressing again
  // used to advise Describe, though the text was saved.
  it('a commit whose answer and list were both lost is settled by the next press, not sent again', async () => {
    await mountApp()
    await press('c')
    await waitFor(() => editor() !== null)
    await type('TYPED')
    setMutationError('commit', answerCut('No answer', 0))
    await save()
    await waitFor(() => qs('.message-text')?.textContent?.startsWith('No answer') === true)
    expect(editor()!.value).toBe('TYPED')
    committed('TYPED\n')
    setMutationError('commit', new ApiError('the working copy is no longer at cwc', 409, 'wc_moved'))
    await save()
    await waitFor(() => editor() === null)
    expect(qs('.message-text')?.textContent).toContain('Committed working copy, but the answer was lost')
    expect(writes().every(w => w.method === 'commit')).toBe(true)
  })

  it.each([['content_changed', 'content_changed'], ['revision_changed', 'revision_changed']])(
    'a describe after an unanswered one, refused (%s): it may have been saved; not said of other text', async (_, code) => {
      await draftOnCmid()
      setMutationError('describe', answerCut('No answer', 0))
      await save()
      await waitFor(() => qs('.message-text')?.textContent?.startsWith('No answer') === true)
      setMutationError('describe', new ApiError('REFUSED', 409, code))
      await save()
      await waitFor(() => qs('.message-text')?.textContent?.startsWith('It may have been saved already — ') === true)
      await type('DRAFT and more')
      await save()
      await waitFor(() => writes().length === 3)
      await waitFor(() => /^(Not saved|Cancelled) — /.test(qs('.message-text')?.textContent ?? ''))
    })

  // The commit closed the editor whatever had been typed since.
  it('text typed while a commit runs stays, as a new description of the committed change', async () => {
    await mountApp()
    await press('c')
    await waitFor(() => editor() !== null)
    await type('TYPED')
    let land: (() => void) | undefined
    setApiHandler('commit', () => new Promise(r => { land = () => r({ output: '' }) }))
    await save()
    await waitFor(() => land !== undefined)
    await type('TYPED and more')
    const [wc, ...rest] = defaultFixtures().revisions
    setFixtures({ revisions: [mkRevision({ change_id: 'cnew', commit_id: 'knew', is_working_copy: true }),
      { ...wc, commit: { ...wc.commit, commit_id: 'kwc2', is_working_copy: false } }, ...rest] })
    land!()
    await waitFor(() => label() === 'Description for cwc')
    expect(editor()!.value).toBe('TYPED and more')
    await save()
    await waitFor(() => writes().length === 2)
    expect(writes()[1]).toMatchObject({ method: 'describe', args: ['cwc', 'TYPED and more', 'kwc2', {}] })
  })

  // Reopened before the log shows the saved commit, the editor reads the old
  // text. Bound to the new commit, its save replaced the text just saved.
  it.each([['describe', 'e'], ['commit', 'c']])('an editor opened right after a %s stays bound to the text it read', async (_, key) => {
    await mountApp()
    await press(key)
    await waitFor(() => editor() !== null)
    await type('TYPED')
    let land: (() => void) | undefined
    const [wc, ...rest] = defaultFixtures().revisions
    setLogHandler(() => new Promise(r => { land = () => r([{ ...wc, commit: { ...wc.commit, commit_id: 'kwc2' } }, ...rest]) }))
    await save()
    await waitFor(() => land !== undefined && editor() === null)
    await press('e')
    await waitFor(() => editor() !== null)
    land!()
    await sleep(50)
    await type('AGAIN')
    await save()
    await waitFor(() => writes().length === 2)
    expect(writes()[1]).toMatchObject({ method: 'describe', args: ['cwc', 'AGAIN', 'kwc', {}] })
  })

  it('text typed during a save stays bound when its revision is out of view after it', async () => {
    await draftOnCmid()
    let land: (() => void) | undefined
    setApiHandler('describe', () => new Promise(r => { land = () => r({ output: '' }) }))
    await save()
    await waitFor(() => land !== undefined)
    await type('DRAFT and more')
    const f = defaultFixtures()
    setFixtures({ revisions: [f.revisions[0], f.revisions[2]] })
    land!()
    await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === 2)
    await sleep(30)
    expect(editor()?.value).toBe('DRAFT and more')
    expect(label()).toBe('Description for cmid')
    await save()
    await waitFor(() => writes().length === 2)
    expect(writes()[1]).toMatchObject({ method: 'describe', args: ['cmid', 'DRAFT and more', 'kmid', {}] })
  })

  it("'c' off @ opens the commit editor on @, with @'s own description", async () => {
    await mountApp()
    await fireEvent.click(row(1))
    await waitFor(() => selectedEntry() === '1')
    await press('c')
    await waitFor(() => editor() !== null)
    expect(label()).toBe('Commit cwc')
    expect(editor()!.value).toBe('')
    expect(selectedEntry()).toBe('0')
    // The header remounts when the newly selected diff lands; focus must survive
    // it, or the commit message is typed into global hotkeys.
    await sleep(150)
    expect(document.activeElement).toBe(editor())
  })

  it('refuses to commit when @ moved while the editor was open', async () => {
    await mountApp()
    await press('c')
    await waitFor(() => editor() !== null)
    await type('msg')
    const [wc, mid, trunk] = defaultFixtures().revisions
    setFixtures({ revisions: [
      { ...wc, commit: { ...wc.commit, is_working_copy: false } },
      { ...mid, commit: { ...mid.commit, is_working_copy: true } }, trunk,
    ] })
    triggerStale('op-moved')
    await waitFor(() => calls.filter(c => c.method === 'log').length > 1)
    await sleep(30)
    await save()
    await waitFor(() => qs('.message-text')?.textContent?.includes('Not committed') === true)
    expect(writes()).toEqual([])
    expect(editor()!.value).toBe('msg')
  })

  it.each<[string, () => void]>([
    ['abandoned externally', () => {
      const f = defaultFixtures()
      setFixtures({ revisions: [f.revisions[0], f.revisions[2]] })
    }],
    ['became divergent', () => {
      const f = defaultFixtures()
      setFixtures({ revisions: [f.revisions[0],
        mkRevision({ change_id: 'cmid', commit_id: 'kmid2', divergent: true }),
        mkRevision({ change_id: 'cmid', commit_id: 'kmid3', divergent: true }), f.revisions[2]] })
    }],
  ])('a draft whose revision was %s stays open and bound to it, never re-bound to @', async (_, change) => {
    await draftOnCmid()
    change()
    triggerStale('op-gone')
    await waitFor(() => qs('.message-text')?.textContent?.startsWith('cmid is no longer in view') === true)
    await sleep(60)
    expect([editor()?.value, label()]).toEqual(['DRAFT', 'Description for cmid'])
    expect(writes()).toEqual([])
    await save()
    await waitFor(() => writes().length === 1)
    expect(writes()[0]).toMatchObject({ method: 'describe', args: ['cmid', 'DRAFT', 'kmid', {}] })
  })

  it('a draft left for another row is hidden, with its text, when its revision goes', async () => {
    await draftOnCmid()
    await fireEvent.click(row(0))
    await waitFor(() => editor() === null)
    const f = defaultFixtures()
    setFixtures({ revisions: [f.revisions[0], f.revisions[2]] })
    triggerStale('op-gone')
    await waitFor(() => qs('.message-text')?.textContent?.includes('Description draft for cmid is hidden') === true)
    expect(selectedEntry()).toBe('0')
    expect(editor()).toBeNull()
  })

  it('a dirty draft survives navigation and still saves to its own revision', async () => {
    await draftOnCmid()
    await fireEvent.click(row(0))
    await waitFor(() => editor() === null)
    await fireEvent.click(row(1))
    await waitFor(() => editor()?.value === 'DRAFT')
    expect(document.activeElement).not.toBe(editor()) // j/k onto it stays j/k
    await save()
    await waitFor(() => writes().length === 1)
    expect(writes()[0]).toMatchObject({ method: 'describe', args: ['cmid', 'DRAFT', 'kmid', {}] })
  })

  it('agent navigate is refused while a description is being edited', async () => {
    await draftOnCmid()
    triggerNavigate({ revset: 'all()' })
    await waitFor(() => qs('.message-text')?.textContent?.includes('Agent navigate ignored') === true)
    expect(selectedEntry()).toBe('1')
    expect(editor()!.value).toBe('DRAFT')
  })

  it('agent navigate is refused behind the bookmark input; the name lands on the original revision', async () => {
    await mountApp()
    await fireEvent.click(row(1))
    await waitFor(() => selectedEntry() === '1')
    await press('B')
    await waitFor(() => qs('.bm-set-input') !== null)
    triggerNavigate({ change_id: 'cwc' })
    await waitFor(() => qs('.message-text')?.textContent?.includes('Agent navigate ignored') === true)
    const input = qs('.bm-set-input') as HTMLInputElement
    input.value = 'bm'
    await fireEvent.input(input)
    await fireEvent.keyDown(input, { key: 'Enter' })
    await waitFor(() => writes().length === 1)
    expect(writes()[0]).toMatchObject({ method: 'bookmarkSet', args: ['cmid', 'bm', {}] })
  })

  it('Enter in the Files overlay does not execute the rebase pending behind it', async () => {
    await mountApp()
    await press('R')
    await waitFor(() => qs('.statusbar.rebase-active') !== null)
    await press('j') // a real destination: rebasing onto the source is refused anyway
    await waitFor(() => selectedEntry() === '1')
    await fireEvent.click(qs('.browse-files-btn')!)
    await waitFor(() => qs('.ft-root') !== null)
    await fireEvent.keyDown(qs('.ft-root')!, { key: 'Enter' })
    await sleep(20)
    expect(writes()).toEqual([])
    expect(qs('.statusbar.rebase-active')).not.toBeNull()
  })

  it('a divergent badge clicked in the branches view opens the panel instead of trapping the keyboard', async () => {
    const f = defaultFixtures()
    setFixtures({ revisions: [f.revisions[0],
      mkRevision({ change_id: 'cmid', commit_id: 'kmid2', divergent: true }),
      mkRevision({ change_id: 'cmid', commit_id: 'kmid3', divergent: true }), f.revisions[2]] })
    render(App)
    await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === 4)
    await press('2')
    await waitFor(() => qs('.bp-root') !== null)
    await fireEvent.click(row(1).querySelector('.alert-badge-click')!)
    await waitFor(() => qs('.divergence-panel') !== null)
    expect(qs('.bp-root')).toBeNull()
  })

  // The panel closes itself on Escape only while it holds focus, and the
  // keyboard gate swallows every key while it is open. Once focus moved
  // elsewhere (the revset input, a row in an inline mode), Escape reached
  // nothing and the keyboard stayed dead until the × was clicked.
  it('Escape closes the divergence panel after focus has left it', async () => {
    await mountDivergent()
    await fireEvent.click(row(1).querySelector('.alert-badge-click')!)
    await waitFor(() => qs('.divergence-panel') !== null)
    ;(document.activeElement as HTMLElement | null)?.blur()
    await press('Escape')
    await waitFor(() => qs('.divergence-panel') === null)
  })

  // Any rewrite of a copy renumbers them in jj: the old numbers must not stand
  // unannounced. The panel looks after each operation, warns if what it shows
  // changed (the graph then keeps its rows too), and otherwise lets the graph
  // refresh as always.
  describe('an outside operation while the divergence panel is open', () => {
    const copy = (commit_id: string, change_offset: number, parent = 'ktrunk') => ({
      change_id: 'cmid', commit_id, change_offset, divergent: true, parent_commit_ids: [parent], parent_change_ids: ['ctrunk'],
      wc_reachable: false, bookmarks: [], description: commit_id, empty: false, is_working_copy: false,
    })
    const child = { ...copy('kchild', 0, 'kold'), change_id: 'cchild', change_offset: null, divergent: false, parent_change_ids: ['cmid'] }
    // The graph and the panel's data, as the server would answer from now on.
    function serve(copies: [string, number][], extra: unknown[] = [], wc = 'kwc') {
      const f = defaultFixtures()
      f.revisions[0].commit.commit_id = wc
      setFixtures({ revisions: [f.revisions[0],
        ...copies.map(([commit_id, change_offset]) => copies.length > 1
          ? mkRevision({ change_id: 'cmid', commit_id, change_offset, divergent: true })
          : mkRevision({ change_id: 'cmid', commit_id })),
        f.revisions[2]] })
      setApiHandler('divergence', async () => copies.length > 1 ? [...copies.map(c => copy(...c)), ...extra] : [])
    }
    const texts = (sel: string) => [...document.querySelectorAll(sel)].map(el => el.textContent?.trim())
    const warning = () => qs('.divergence-panel .out-of-date')
    const count = (method: string) => calls.filter(c => c.method === method).length
    async function openPanel(extra: unknown[] = []) {
      serve([['kold', 1], ['kother', 0]], extra)
      render(App)
      await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === 4)
      await fireEvent.click(row(1).querySelector('.alert-badge-click')!)
      await waitFor(() => document.querySelectorAll('.version-col').length === 2)
      expect(warning()).toBeNull()
    }

    it('says that the numbers may be wrong, moves nothing, and Reload brings the new ones', async () => {
      await openPanel()
      const logs = count('log')
      serve([['knew', 0], ['kother', 1]]) // a snapshot of an edited file
      triggerStale('op-snap')
      await waitFor(() => warning() !== null)
      await sleep(50)
      expect([count('log'), count('divergence')]).toEqual([logs, 2]) // the second is the check
      expect(texts('.col-idx')).toEqual(['/1', '/0'])

      await fireEvent.click(warning()!.querySelector('button')!)
      await waitFor(() => texts('.col-idx').join() === '/0,/1')
      await waitFor(() => warning() === null)
      expect(texts('.div-offset')).toEqual(['/0', '/1'])
      expect(texts('.version-cell .cell-commit-id')).toEqual(['knew', 'kother'])

      // The next one is announced again.
      serve([['knew2', 1], ['kother', 0]])
      triggerStale('op-snap-2')
      await waitFor(() => warning() !== null)
    })

    it('says nothing when the operation changed neither copy, and refreshes the graph', async () => {
      await openPanel()
      serve([['kold', 1], ['kother', 0]], [], 'kwcb') // the working copy, elsewhere, was edited
      triggerStale('op-snap')
      await waitFor(() => texts('.graph-row .commit-id')[0] === 'kwcb')
      await sleep(50)
      expect(warning()).toBeNull()
      expect(texts('.col-idx')).toEqual(['/1', '/0'])
      expect(count('divergence')).toBe(2)

      // The next one, which does renumber them, is announced.
      serve([['knew', 0], ['kother', 1]], [], 'kwcb')
      triggerStale('op-snap-2')
      await waitFor(() => warning() !== null)
      expect(texts('.div-offset')).toEqual(['/1', '/0'])
    })

    it('warns when its check fails, and the graph keeps its rows', async () => {
      await openPanel()
      const logs = count('log')
      setApiHandler('divergence', async () => { throw new Error('jj failed') })
      triggerStale('op-snap')
      await waitFor(() => warning() !== null)
      await sleep(50)
      expect(count('log')).toBe(logs)
    })

    // Reload would only fail again, and no old number is left in the graph.
    it('says nothing about a graph that is empty because its load failed', async () => {
      await openPanel()
      setLogHandler(async () => { throw new ApiError('bad revset', 500) })
      triggerStale('op-1')
      await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === 0)
      triggerStale('op-2')
      await waitFor(() => count('divergence') === 3)
      await sleep(5300) // past the panel's patience with a graph that stays behind
      expect(warning()).toBeNull()
    }, 10_000)

    // The rows stay when no answer came, so an old number may be among them.
    it('warns when the graph keeps its rows because the reload got no answer', async () => {
      await openPanel()
      setLogHandler(async () => { throw new TypeError('Failed to fetch') })
      triggerStale('op-1')
      await waitFor(() => qs('.message-text')?.textContent?.includes("The revision list couldn't load") === true)
      expect(warning()).toBeNull()
      await sleep(5300)
      expect(warning()).not.toBeNull()
    }, 10_000)

    it('refreshes a graph that fell behind before the panel opened', async () => {
      serve([['kold', 1], ['kother', 0]])
      render(App)
      await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === 4)
      await fireEvent.contextMenu(row(1))
      await waitFor(() => qs('.ctx-menu') !== null)
      serve([['knew', 0], ['kother', 1]])
      triggerStale('op-snap') // held back: the menu is open
      await sleep(20)
      expect(texts('.div-offset')).toEqual(['/1', '/0'])
      const item = [...document.querySelectorAll<HTMLElement>('.ctx-item')].find(b => b.textContent?.includes('Resolve divergence'))!
      await fireEvent.click(item)
      await waitFor(() => document.querySelectorAll('.version-col').length === 2)
      expect(texts('.col-idx')).toEqual(['/0', '/1'])
      await waitFor(() => texts('.div-offset').join() === '/0,/1')
      expect(warning()).toBeNull()
    })

    it('when the panel cannot load: Try again loads it', async () => {
      serve([['kold', 1], ['kother', 0]])
      setApiHandler('divergence', async () => { throw new Error('jj failed') })
      render(App)
      await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === 4)
      await fireEvent.click(row(1).querySelector('.alert-badge-click')!)
      await waitFor(() => qs('.divergence-panel .error-message')?.textContent === 'jj failed')
      serve([['kold', 1], ['kother', 0]])
      await fireEvent.click(qs('.divergence-panel .retry')!)
      await waitFor(() => document.querySelectorAll('.version-col').length === 2)
      expect(qs('.divergence-panel .error-message')).toBeNull()
      expect(document.activeElement).toBe(qs('.divergence-panel')) // Escape still closes it
    })

    it('with a Keep confirm open: the confirm stays as it was, and Reload drops it', async () => {
      await openPanel([child])
      await fireEvent.click(document.querySelectorAll('.keep-btn')[1])
      await waitFor(() => qs('.confirm-overlay') !== null)
      serve([['knew', 0], ['kother', 1]], [{ ...child, parent_commit_ids: ['knew'] }])
      triggerStale('op-snap')
      await waitFor(() => warning() !== null)
      expect(texts('.confirm-id')).toEqual(['kchild'])
      expect(texts('.version-cell .cell-commit-id').slice(0, 1)).toEqual(['kold'])
      await fireEvent.click(warning()!.querySelector('button')!)
      await waitFor(() => texts('.version-cell .cell-commit-id')[0] === 'knew')
      expect(qs('.confirm-overlay')).toBeNull()
      expect(writes()).toEqual([])
    })

    it('with a Keep running: refused by the server, the panel closes and the graph is refreshed', async () => {
      await openPanel()
      let refuse!: () => void
      setApiHandler('abandon', () => new Promise((_, reject) => {
        refuse = () => reject(new ApiError('a revision changed', 409, 'revision_changed'))
      }))
      await fireEvent.click(document.querySelectorAll('.keep-btn')[1])
      await waitFor(() => refuse !== undefined)
      serve([['knew', 0], ['kother', 1]])
      triggerStale('op-snap')
      await sleep(20)
      expect(warning()).toBeNull()
      refuse()
      await waitFor(() => qs('.divergence-panel') === null)
      await waitFor(() => texts('.div-offset').join() === '/0,/1')
      expect(qs('.message-text')?.textContent).toContain('this divergence changed')
    })

    it('when one copy is left: Reload says that nothing is left to resolve', async () => {
      await openPanel()
      serve([['kother', 0]])
      triggerStale('op-abandon')
      await waitFor(() => warning() !== null)
      await fireEvent.click(warning()!.querySelector('button')!)
      await waitFor(() => qs('.divergence-panel .error-message')?.textContent?.includes('already resolved') === true)
      await waitFor(() => warning() === null)
      expect(texts('.div-offset')).toEqual([])
      expect(document.querySelectorAll('.graph-row.node-row')).toHaveLength(3)
    })
  })

  it('with an inline mode beneath, Escape closes the divergence panel first, then the mode', async () => {
    await mountDivergent()
    await sleep(120)
    await press('R')
    await waitFor(() => qs('.statusbar.rebase-active') !== null)
    await fireEvent.click(row(1).querySelector('.alert-badge-click')!)
    await waitFor(() => qs('.divergence-panel') !== null)
    ;(document.activeElement as HTMLElement | null)?.blur()
    await press('Escape')
    await waitFor(() => qs('.divergence-panel') === null)
    expect(qs('.statusbar.rebase-active')).not.toBeNull() // one Escape, one layer
    await press('Escape')
    await waitFor(() => qs('.statusbar.rebase-active') === null)
    expect(writes()).toEqual([])
  })

  it('evolog restore targets the revision whose entries are shown, not the cursor', async () => {
    const entry = (id: string) => ({ commit_id: id, time: '2026-01-01T00:00:00', operation: 'snapshot', predecessor_ids: ['p'], diff: '' })
    setEvologHandler(id => id === 'cmid'
      ? Promise.resolve([entry('kmid'), entry('kmidold')])
      : new Promise(() => {})) // any other revision never finishes loading
    await mountApp()
    await fireEvent.click(row(1))
    await waitFor(() => selectedEntry() === '1')
    await press('5')
    await waitFor(() => document.querySelectorAll('.evolog-entry').length === 2)
    await fireEvent.click(row(2))
    await waitFor(() => selectedEntry() === '2')
    await fireEvent.contextMenu(document.querySelectorAll('.evolog-entry')[1])
    const item = await vi.waitFor(() => {
      const el = [...document.querySelectorAll('.ctx-item')].find(b => b.textContent?.includes('Restore this version'))
      expect(el).toBeTruthy()
      return el!
    })
    await fireEvent.click(item)
    await waitFor(() => writes().length === 1)
    // Bound to the version the list showed as current, not whatever cmid is by now.
    // own_changes: the version's own changes, on the parents cmid has now.
    expect(writes()[0]).toMatchObject({ method: 'restoreFrom', args: ['kmidold', 'cmid', { cmid: 'kmid' }, true] })
  })

  it('evolog restore that needs a merge with the new parents: refused, says why', async () => {
    // A file both the version and the parents it was rebased onto changed:
    // only a merge gives its content, and the message names jj's way to it.
    const entry = (id: string) => ({ commit_id: id, time: '2026-01-01T00:00:00', operation: 'snapshot', predecessor_ids: ['p'], diff: '' })
    setEvologHandler(() => Promise.resolve([entry('kmid'), entry('kmidold')]))
    setMutationError('restoreFrom', new ApiError('"a" changed in the parents cmid has now (rebased since version kmidold), and in cmid\'s own changes too (in that version or since), so bringing the version back on them needs a merge, which a restore can\'t do. To merge it with jj: jj duplicate kmidold --onto cmid-', 409, 'parents_changed'))
    await mountApp()
    await fireEvent.click(row(1))
    await waitFor(() => selectedEntry() === '1')
    await press('5')
    await waitFor(() => document.querySelectorAll('.evolog-entry').length === 2)
    await fireEvent.contextMenu(document.querySelectorAll('.evolog-entry')[1])
    const item = await vi.waitFor(() => {
      const el = [...document.querySelectorAll('.ctx-item')].find(b => b.textContent?.includes('Restore this version'))
      expect(el).toBeTruthy()
      return el!
    })
    await fireEvent.click(item)
    await waitFor(() => qs('.message-text')?.textContent?.startsWith('Not restored — "a" changed in the parents cmid has now') === true)
  })

  it('evolog restore refused as changed: says so and reloads', async () => {
    // A snapshot or a rewrite outside since the list loaded — or the divergent
    // copy it was loaded for rewritten, which `jj restore --to` would bring back.
    const entry = (id: string) => ({ commit_id: id, time: '2026-01-01T00:00:00', operation: 'snapshot', predecessor_ids: ['p'], diff: '' })
    setEvologHandler(() => Promise.resolve([entry('kmid'), entry('kmidold')]))
    setMutationError('restoreFrom', new ApiError('cmid changed since you opened it', 409, 'revision_changed'))
    await mountApp()
    await fireEvent.click(row(1))
    await waitFor(() => selectedEntry() === '1')
    await press('5')
    await waitFor(() => document.querySelectorAll('.evolog-entry').length === 2)
    const logsBefore = calls.filter(c => c.method === 'log').length
    await fireEvent.contextMenu(document.querySelectorAll('.evolog-entry')[1])
    const item = await vi.waitFor(() => {
      const el = [...document.querySelectorAll('.ctx-item')].find(b => b.textContent?.includes('Restore this version'))
      expect(el).toBeTruthy()
      return el!
    })
    await fireEvent.click(item)
    await waitFor(() => qs('.message-text')?.textContent?.includes('revision changed underneath') === true)
    await waitFor(() => calls.filter(c => c.method === 'log').length > logsBefore)
  })

  // On @ the refusal is usually a snapshot of edits the list didn't show yet,
  // and it repeats for as long as something keeps writing to the working copy
  // (a dev server, an agent): the message says so instead of "review it again".
  it('evolog restore on the working copy refused as changed: says the working copy is changing', async () => {
    const entry = (id: string) => ({ commit_id: id, time: '2026-01-01T00:00:00', operation: 'snapshot', predecessor_ids: ['p'], diff: '' })
    setEvologHandler(() => Promise.resolve([entry('kwc'), entry('kwcold')]))
    setMutationError('restoreFrom', new ApiError('cwc changed since you opened it', 409, 'revision_changed'))
    await mountApp()
    await fireEvent.click(row(0))
    await waitFor(() => selectedEntry() === '0')
    await press('5')
    await waitFor(() => document.querySelectorAll('.evolog-entry').length === 2)
    const logsBefore = calls.filter(c => c.method === 'log').length
    await fireEvent.contextMenu(document.querySelectorAll('.evolog-entry')[1])
    const item = await vi.waitFor(() => {
      const el = [...document.querySelectorAll('.ctx-item')].find(b => b.textContent?.includes('Restore this version'))
      expect(el).toBeTruthy()
      return el!
    })
    await fireEvent.click(item)
    expect(writes()[0]).toMatchObject({ method: 'restoreFrom', args: ['kwcold', 'cwc', { cwc: 'kwc' }, true] })
    await waitFor(() => qs('.message-text')?.textContent?.includes('working copy changed') === true)
    expect(qs('.message-text')?.textContent).toBe('Not restored — the working copy changed since its history was listed. The list now shows it as it is: restore again. If it keeps changing, stop whatever is writing to it first.')
    await waitFor(() => calls.filter(c => c.method === 'log').length > logsBefore)
  })

  // The diff panel's Discard on a divergent row names it by commit id; once
  // that copy is rewritten outside, `jj restore` would bring it back.
  async function discardOnDivergentRow(): Promise<Element> {
    const f = defaultFixtures()
    setFixtures({
      revisions: [f.revisions[0],
        mkRevision({ change_id: 'cmid', commit_id: 'kmid2', divergent: true }),
        mkRevision({ change_id: 'cmid', commit_id: 'kmid3', divergent: true }), f.revisions[2]],
      files: { ...f.files, kmid2: [mkFileChange({ path: 'a.ts' })] },
      diffs: { ...f.diffs, kmid2: 'diff --git a/a.ts b/a.ts\n--- a/a.ts\n+++ b/a.ts\n@@ -1 +1 @@\n-a\n+b\n' },
    })
    render(App)
    await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === 4)
    await fireEvent.click(row(1))
    await waitFor(() => selectedEntry() === '1')
    const discard = await vi.waitFor(() => {
      const el = [...document.querySelectorAll('.diff-file button')].find(b => b.textContent?.trim() === 'Discard')
      expect(el).toBeTruthy()
      return el!
    })
    return discard
  }

  it("the diff panel's Discard on a divergent row sends its commit", async () => {
    await fireEvent.click(await discardOnDivergentRow())
    await waitFor(() => calls.some(c => c.method === 'restore'))
    expect(calls.find(c => c.method === 'restore')!.args).toEqual(['kmid2', ['a.ts'], { kmid2: 'kmid2' }])
  })

  it("the diff panel's Discard refused as changed: App says so and reloads", async () => {
    setMutationError('restore', new ApiError('kmid2 changed since you opened it', 409, 'revision_changed'))
    const discard = await discardOnDivergentRow()
    const logsBefore = calls.filter(c => c.method === 'log').length
    await fireEvent.click(discard)
    await waitFor(() => qs('.message-text')?.textContent?.includes('revision changed underneath') === true)
    await waitFor(() => calls.filter(c => c.method === 'log').length > logsBefore)
    expect(qs('.edit-error-banner')).toBeNull()
  })

  it('squashing part of a commit with a rename moves both halves of the rename', async () => {
    const f = defaultFixtures()
    setFixtures({
      files: { ...f.files, kmid: [mkFileChange({ path: 'new.ts', type: 'R', renamed_from: ['old.ts'] }), mkFileChange({ path: 'c.ts' })] },
      diffs: { ...f.diffs, kmid: 'diff --git a/old.ts b/new.ts\nrename from old.ts\nrename to new.ts\ndiff --git a/c.ts b/c.ts\n--- a/c.ts\n+++ b/c.ts\n@@ -1 +1 @@\n-a\n+b\n' },
    })
    await mountApp()
    await fireEvent.click(row(1))
    await waitFor(() => selectedEntry() === '1')
    await sleep(120)
    await press('S')
    await waitFor(() => qs('.statusbar.squash-active') !== null)
    const rows = [...document.querySelectorAll('.file-select-row')]
    await fireEvent.click(rows.find(r => r.textContent?.includes('c.ts'))!)
    await press('Enter')
    await waitFor(() => writes().length === 1)
    expect(writes()[0].args[2]).toMatchObject({ files: ['old.ts', 'new.ts'] })
  })

  // Checked together: one revision edits old.ts, the next renames it. The diff
  // of the two shows only the rename, and old.ts went along though unticked.
  // What jj then does is in squash-files.jj.test.ts.
  it('squash leaves an unticked file where it is, though a ticked one was renamed from it', async () => {
    const trunk = defaultFixtures().revisions[2]
    const a = mkRevision({ change_id: 'ca', commit_id: 'ka', description: 'edits', parent_ids: ['ktrunk'] })
    const b = mkRevision({ change_id: 'cb', commit_id: 'kb', description: 'renames', parent_ids: ['ka'] })
    const wc = mkRevision({ change_id: 'cwc', commit_id: 'kwc', is_working_copy: true, parent_ids: ['kb'] })
    const log = [wc, b, a, trunk]
    const own = [mkFileChange({ path: 'new.ts', type: 'R', renamed_from: ['old.ts'] }), mkFileChange({ path: 'old.ts' }), mkFileChange({ path: 'a.ts' })]
    setFixtures({
      revisions: log, files: { [multiRevset(['kb', 'ka'])]: own, [ownFiles('kb', 'ka')]: own },
      diffs: { [multiRevset(['kb', 'ka'])]: 'diff --git a/old.ts b/new.ts\nrename from old.ts\nrename to new.ts\n' },
    })
    setLogHandler(async revset => revset === gapQuery('kb', 'ka') ? [] : log)
    render(App)
    await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === 4)
    for (const i of [1, 2]) {
      await fireEvent.click(row(i))
      await waitFor(() => selectedEntry() === String(i))
      await press(' ')
    }
    await sleep(120)
    await press('S')
    await waitFor(() => qs('.statusbar.squash-active') !== null)
    const rows = [...document.querySelectorAll('.file-select-row')]
    expect(rows.map(r => r.querySelector('.file-select-path')!.textContent)).toEqual(['old.ts → new.ts', 'old.ts', 'a.ts'])
    await fireEvent.click(rows[1])
    await press('Enter')
    await waitFor(() => writes().length === 1)
    expect(writes()[0].args[2]).toMatchObject({ files: ['new.ts', 'a.ts'] })
  })

  // A merge deletes a file that only one parent has: squashed into a revision
  // without it, the deletion has nothing to act on, and the file is back above.
  describe('squash that drops a deletion', () => {
    const FROM_B = 'diff --git a/f.ts b/f.ts\nnew file mode 100644\n--- /dev/null\n+++ b/f.ts\n@@ -0,0 +1 @@\n+f\n'
    async function squashMerge(into: number, gone = ['f.ts']) {
      const trunk = defaultFixtures().revisions[2]
      const a = mkRevision({ change_id: 'ca', commit_id: 'ka', description: 'side a', parent_ids: ['ktrunk'] })
      const b = mkRevision({ change_id: 'cb', commit_id: 'kb', description: 'side b', parent_ids: ['ktrunk'] })
      const merge = mkRevision({ change_id: 'cm', commit_id: 'km', description: 'merge', parent_ids: ['ka', 'kb'] })
      const top = mkRevision({ change_id: 'ctop', commit_id: 'ktop', is_working_copy: true, parent_ids: ['km'] })
      const top2 = mkRevision({ change_id: 'ctop', commit_id: 'ktop2', is_working_copy: true, parent_ids: ['ka', 'kb'] })
      const trunk2 = { ...trunk, commit: { ...trunk.commit, commit_id: 'ktrunk2' } }
      setFixtures({ revisions: [top, merge, b, a, trunk], files: { km: [...gone.map(path => mkFileChange({ path, type: 'D' })), mkFileChange({ path: 'm.ts' })] } })
      setLogHandler(async () => calls.some(c => c.method === 'undo') || !writes().length ? [top, merge, b, a, trunk] : [top2, b, a, trunk2])
      render(App)
      await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === 5)
      await fireEvent.click(row(1))
      await waitFor(() => selectedEntry() === '1')
      await sleep(120)
      await press('S')
      await waitFor(() => qs('.statusbar.squash-active') !== null)
      await fireEvent.click(row(into))
      await waitFor(() => selectedEntry() === String(into))
    }
    const asked = () => calls.filter(c => c.method === 'diffRange').map(c => c.args)
    const text = () => qs('.message-text')?.textContent ?? ''

    it('says that the file is back', async () => {
      setApiHandler('diffRange', async () => ({ diff: FROM_B }))
      await squashMerge(4)
      await press('Enter')
      await waitFor(() => qs('.message-bar.kind-warning') !== null)
      expect(text()).toContain("Squashed cm into ctrunk, but f.ts is back in the revisions above: ctrunk doesn't have it")
      expect(asked()).toEqual([['ktop', 'ktop2', ['f.ts']], ['ktrunk2', 'ktop2', ['f.ts']], ['ktrunk', 'ktop2', ['f.ts']]])
    })

    it('says nothing when it is not', async () => {
      setApiHandler('diffRange', async () => ({ diff: '' }))
      await squashMerge(4)
      await press('Enter')
      await waitFor(() => asked().length === 1)
      await sleep(50)
      expect(text()).toBe('Squashed cm into ctrunk')
    })

    it('asks nothing when the deletion is unticked', async () => {
      await squashMerge(4)
      await fireEvent.click([...document.querySelectorAll('.file-select-row')].find(r => r.textContent?.includes('f.ts'))!)
      await press('Enter')
      await waitFor(() => text() === 'Squashed cm into ctrunk')
      await sleep(50)
      expect(asked()).toEqual([])
    })

    // Another source on another branch adds it, say.
    it('says nothing when the destination has the file afterwards', async () => {
      setApiHandler('diffRange', async (from) => ({ diff: from === 'ktrunk2' ? '' : FROM_B }))
      await squashMerge(4)
      await press('Enter')
      await waitFor(() => asked().length === 3)
      await sleep(50)
      expect(text()).toBe('Squashed cm into ctrunk')
    })

    // The destination had it, and a revision in between adds it again.
    it('says so when a revision that stayed adds the file again', async () => {
      setApiHandler('diffRange', async (from) => ({ diff: from === 'ktrunk' ? '' : FROM_B }))
      await squashMerge(4)
      await press('Enter')
      await waitFor(() => qs('.message-bar.kind-warning') !== null)
      expect(text()).toContain('but f.ts is back in the revisions above: a revision that stayed adds it. u undoes')
    })

    it('says "at least" when it did not ask about every file', async () => {
      const gone = Array.from({ length: 60 }, (_, i) => `f${i + 10}.ts`)
      setApiHandler('diffRange', async (_from, _to, files) => ({ diff: (files as string[]).map(f => FROM_B.replaceAll('f.ts', f)).join('') }))
      await squashMerge(4, gone)
      await press('Enter')
      await waitFor(() => qs('.message-bar.kind-warning') !== null)
      expect(text()).toContain("but f10.ts and at least 49 more are back in the revisions above: ctrunk doesn't have them")
    })

    it("keeps jj's own warning beside it", async () => {
      setApiHandler('diffRange', async () => ({ diff: FROM_B }))
      setApiHandler('squash', async () => ({ output: '', warnings: 'Rebased 1 descendant commits.\nWarning: There are unresolved conflicts at these paths:\nc.txt    2-sided conflict' }))
      await squashMerge(4)
      await press('Enter')
      await waitFor(() => text().includes('f.ts is back'))
      expect(text()).toContain('u undoes the squash — Warning: There are unresolved conflicts at these paths:')
    })

    // jj names every deletion of a partial squash as a path that matches nothing.
    it('leaves out jj\'s warning about a deletion that moved', async () => {
      setApiHandler('diffRange', async () => ({ diff: '' }))
      setApiHandler('squash', async () => ({ output: '', warnings: 'Warning: No matching entries for paths: f.ts\nRebased 1 descendant commits.' }))
      await squashMerge(4)
      await fireEvent.click([...document.querySelectorAll('.file-select-row')].find(r => r.textContent?.includes('m.ts'))!)
      await press('Enter')
      await waitFor(() => asked().length === 1)
      await sleep(50)
      expect(text()).toBe('Squashed cm into ctrunk')
      expect(qs('.message-bar.kind-warning')).toBeNull()
    })

    // A success message clears itself, so the bar being empty says nothing about
    // what ran since; `u` would undo that instead.
    it('says nothing once another operation has run', async () => {
      const answers: ((v: unknown) => void)[] = []
      setApiHandler('diffRange', () => new Promise(r => { answers.push(r) }))
      await squashMerge(4)
      await press('Enter')
      await waitFor(() => answers.length === 1)
      triggerStale('op-later')
      answers[0]({ diff: FROM_B })
      await waitFor(() => answers.length === 3)
      answers.slice(1).forEach(answer => answer({ diff: FROM_B }))
      await sleep(50)
      expect(text()).not.toContain('is back')
    })

    it('says nothing once the squash is undone', async () => {
      let answer!: (v: unknown) => void
      setApiHandler('diffRange', () => new Promise(r => { answer = r }))
      await squashMerge(4)
      await press('Enter')
      await waitFor(() => asked().length === 1)
      await press('u')
      await waitFor(() => calls.some(c => c.method === 'undo'))
      await sleep(50)
      answer({ diff: FROM_B })
      await sleep(50)
      expect(text()).not.toContain('is back')
    })
  })

  // jj squash's destination is the parent. The cursor used to start on the row
  // under the source, which is the parent only in a straight line: here a
  // sibling branch's commit, so S Enter squashed into the other branch.
  it('squash starts on the source\'s parent, not on the row under it', async () => {
    const f = defaultFixtures()
    const side = mkRevision({ change_id: 'cside', commit_id: 'kside', description: 'side branch', parent_ids: ['ktrunk'] })
    setFixtures({ revisions: [f.revisions[0], side, f.revisions[1], f.revisions[2]], files: { ...f.files, kside: [mkFileChange({ path: 's.ts' })] } })
    render(App)
    await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === 4)
    await fireEvent.click(row(1))
    await waitFor(() => selectedEntry() === '1')
    await sleep(120)
    await press('S')
    await waitFor(() => qs('.statusbar.squash-active') !== null)
    await waitFor(() => selectedEntry() === '3')
    await press('Enter')
    await waitFor(() => writes().length === 1)
    expect(writes()[0].args.slice(0, 2)).toEqual([['cside'], 'ctrunk'])
  })

  // jj refuses to squash a merge without a destination: S on one doesn't pick
  // a parent for it (it used to start on the first, so S Enter squashed into it).
  it('squash on a merge leaves the cursor where it is', async () => {
    const f = defaultFixtures()
    const side = mkRevision({ change_id: 'cside', commit_id: 'kside', description: 'side branch', parent_ids: ['ktrunk'] })
    const merge = mkRevision({ change_id: 'cmerge', commit_id: 'kmerge', description: 'merge', parent_ids: ['kmid', 'kside'] })
    setFixtures({ revisions: [merge, f.revisions[1], side, f.revisions[2]], files: { ...f.files, kmerge: [mkFileChange({ path: 'm.ts' })] } })
    render(App)
    await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === 4)
    await fireEvent.click(row(0))
    await waitFor(() => selectedEntry() === '0')
    await sleep(120)
    await press('S')
    await waitFor(() => qs('.statusbar.squash-active') !== null)
    await sleep(50)
    expect(selectedEntry()).toBe('0')
    await press('Enter')
    await waitFor(() => qs('.message-text')?.textContent?.includes('Cannot squash into source revision') === true)
    expect(writes()).toEqual([])
  })

  // Checks with a revision between them: the diff fills the gap (multiRevset),
  // so the file list offered the middle revision's files "to move", but squash
  // sends only the checked revisions, and those files stayed.
  it('squash refuses checked revisions with an unchecked one between them', async () => {
    const trunk = defaultFixtures().revisions[2]
    const low = mkRevision({ change_id: 'clow', commit_id: 'klow', description: 'low', parent_ids: ['ktrunk'] })
    const mid = mkRevision({ change_id: 'cmid', commit_id: 'kmid', description: 'mid', parent_ids: ['klow'] })
    const top = mkRevision({ change_id: 'ctop', commit_id: 'ktop', description: 'top', parent_ids: ['kmid'] })
    const wc = mkRevision({ change_id: 'cwc', commit_id: 'kwc', is_working_copy: true, parent_ids: ['ktop'] })
    setFixtures({ revisions: [wc, top, mid, low, trunk] })
    setLogHandler(async revset => revset === gapQuery('ktop', 'klow') ? [mid]
      : revset === gapQuery('ktop', 'kmid', 'klow') ? [] : [wc, top, mid, low, trunk])
    render(App)
    await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === 5)
    await fireEvent.click(row(1))
    await waitFor(() => selectedEntry() === '1')
    await press(' ')
    await fireEvent.click(row(3))
    await waitFor(() => selectedEntry() === '3')
    await press(' ')
    await waitFor(() => document.querySelectorAll('.graph-row.node-row.checked').length === 2)
    await sleep(120)
    await press('S')
    await waitFor(() => qs('.message-bar.kind-warning') !== null)
    expect(qs('.message-text')?.textContent).toContain('1 unchecked revision between the checked ones')
    expect(qs('.statusbar.squash-active')).toBeNull()
    // Checking the one between makes it a squash of all three.
    await fireEvent.click(row(2))
    await waitFor(() => selectedEntry() === '2')
    await press(' ')
    await waitFor(() => document.querySelectorAll('.graph-row.node-row.checked').length === 3)
    await sleep(120)
    await press('S')
    await waitFor(() => qs('.statusbar.squash-active') !== null)
  })

  // The same with the revision between hidden by the revset: no row shows it,
  // but the diff still fills it in, so its files were listed "to
  // move" and stayed. jj is asked what lies between.
  it('squash refuses checked revisions with one between them that the revset hides', async () => {
    const trunk = defaultFixtures().revisions[2]
    const low = mkRevision({ change_id: 'clow', commit_id: 'klow', description: 'low', parent_ids: ['ktrunk'] })
    const mid = mkRevision({ change_id: 'cmid', commit_id: 'kmid', description: 'mid', parent_ids: ['klow'] })
    const top = mkRevision({ change_id: 'ctop', commit_id: 'ktop', description: 'top', parent_ids: ['kmid'] })
    const wc = mkRevision({ change_id: 'cwc', commit_id: 'kwc', is_working_copy: true, parent_ids: ['ktop'] })
    const gapQueries: string[] = []
    setFixtures({ revisions: [wc, top, low, trunk] })
    setLogHandler(async revset => {
      if (!revset?.includes(') ~ (')) return [wc, top, low, trunk]
      gapQueries.push(revset)
      return [mid]
    })
    render(App)
    await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === 4)
    await fireEvent.click(row(1))
    await waitFor(() => selectedEntry() === '1')
    await press(' ')
    await fireEvent.click(row(2))
    await waitFor(() => selectedEntry() === '2')
    await press(' ')
    await waitFor(() => document.querySelectorAll('.graph-row.node-row.checked').length === 2)
    expect(document.querySelectorAll('.graph-row.node-row.implied').length).toBe(0)
    await sleep(120)
    await press('S')
    await waitFor(() => qs('.message-bar.kind-warning') !== null)
    expect(qs('.message-text')?.textContent).toContain('between the checked ones that the revset hides')
    expect(qs('.statusbar.squash-active')).toBeNull()
    expect(gapQueries).toEqual(['connected(change_id(ktop)|change_id(klow)) ~ (change_id(ktop)|change_id(klow))'])
    expect(writes()).toEqual([])
  })

  // A merge checked with one of its parents. jj squashes both and leaves the
  // other parent alone, though the diff takes it in: the list offers the files
  // of the two checked, not the diff's.
  it('squash moves a merge and one of its parents, and offers only their files', async () => {
    const trunk = defaultFixtures().revisions[2]
    const a = mkRevision({ change_id: 'ca', commit_id: 'ka', description: 'side a', parent_ids: ['ktrunk'] })
    const b = mkRevision({ change_id: 'cb', commit_id: 'kb', description: 'side b', parent_ids: ['ktrunk'] })
    const merge = mkRevision({ change_id: 'cm', commit_id: 'km', description: 'merge', parent_ids: ['ka', 'kb'] })
    const wc = mkRevision({ change_id: 'cwc', commit_id: 'kwc', is_working_copy: true, parent_ids: ['km'] })
    const log = [wc, merge, b, a, trunk]
    const range = multiRevset(['ka', 'km'])
    const [fa, fb, fm] = ['a.ts', 'b.ts', 'm.ts'].map(path => mkFileChange({ path }))
    setFixtures({ revisions: log, files: { [range]: [fm, fb, fa], [ownFiles('km', 'ka')]: [fm, fa] } })
    setLogHandler(async revset => revset === gapQuery('km', 'ka') ? [] : log)
    setApiHandler('rangeCommitIds', async revset => revset === range ? ['km', 'kb', 'ka'] : [])
    render(App)
    await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === 5)
    for (const i of [1, 3]) {
      await fireEvent.click(row(i))
      await waitFor(() => selectedEntry() === String(i))
      await press(' ')
    }
    // What the diff takes in is marked and counted.
    await waitFor(() => qs('.graph-row.node-row.implied')?.getAttribute('data-entry') === '2')
    expect(qs('.diff-panel .panel-title')?.textContent?.replace(/\s+/g, ' ')).toContain('2 checked revisions and 1 other')
    await sleep(120)
    await press('S')
    await waitFor(() => qs('.statusbar.squash-active') !== null)
    const rows = [...document.querySelectorAll('.file-select-row')]
    expect(rows.map(r => ['a.ts', 'b.ts', 'm.ts'].find(p => r.textContent?.includes(p)))).toEqual(['m.ts', 'a.ts'])
    await press('Enter')
    await waitFor(() => writes().length === 1)
    expect(writes()[0].args.slice(0, 2)).toEqual([['cm', 'ca'], 'ctrunk'])
    expect(writes()[0].args[2]).toMatchObject({ files: undefined, expect: { cm: 'km', ca: 'ka' } })
  })

  // The marks are jj's answer, not a walk of the log's rows: here 'far' is below
  // the checked ones, but only through a commit the log hides, so a walk took it
  // for a part of the diff that the merge brings in.
  it("marks what jj says the checked revisions' diff takes in", async () => {
    const far = mkRevision({ change_id: 'cfar', commit_id: 'kfar', description: 'far', immutable: true })
    const a = mkRevision({ change_id: 'ca', commit_id: 'ka', description: 'side a', parent_ids: ['khidden'] })
    const merge = mkRevision({ change_id: 'cm', commit_id: 'km', description: 'merge', is_working_copy: true, parent_ids: ['ka', 'kfar'] })
    setFixtures({ revisions: [merge, a, far] })
    setApiHandler('rangeCommitIds', async () => ['km', 'ka'])
    render(App)
    await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === 3)
    for (const i of [0, 1]) {
      await fireEvent.click(row(i))
      await waitFor(() => selectedEntry() === String(i))
      await press(' ')
    }
    await waitFor(() => calls.some(c => c.method === 'rangeCommitIds'))
    await sleep(50)
    expect(qs('.graph-row.implied')).toBeNull()
  })

  it('squash with several checks says why it does not open while an operation runs', async () => {
    const f = defaultFixtures()
    setLogHandler(async revset => revset === gapQuery('kwc', 'kmid') ? [] : f.revisions)
    await mountApp()
    for (const i of [0, 1]) {
      await fireEvent.click(row(i))
      await waitFor(() => selectedEntry() === String(i))
      await press(' ')
    }
    await sleep(120)
    const undo = Promise.withResolvers<object>()
    setApiHandler('undo', () => undo.promise)
    await press('u')
    await waitFor(() => calls.some(c => c.method === 'undo'))
    await press('S')
    await waitFor(() => qs('.message-bar.kind-warning') !== null)
    expect(qs('.message-text')?.textContent).toContain('Operation in progress')
    expect(qs('.statusbar.squash-active')).toBeNull()
    undo.resolve({ output: '' })
  })

  it("squash's check of what lies between is dropped once the checks change", async () => {
    const f = defaultFixtures()
    const answer = Promise.withResolvers<LogEntry[]>()
    setLogHandler(revset => revset === gapQuery('kwc', 'kmid') ? answer.promise : Promise.resolve(f.revisions))
    await mountApp()
    await fireEvent.click(row(0))
    await waitFor(() => selectedEntry() === '0')
    await press(' ')
    await fireEvent.click(row(1))
    await waitFor(() => selectedEntry() === '1')
    await press(' ')
    await waitFor(() => document.querySelectorAll('.graph-row.node-row.checked').length === 2)
    await sleep(120)
    await press('S')
    await waitFor(() => calls.some(c => c.method === 'log' && c.args[0] === gapQuery('kwc', 'kmid')))
    await press(' ') // unchecks the second while jj is asked
    await waitFor(() => document.querySelectorAll('.graph-row.node-row.checked').length === 1)
    answer.resolve([])
    await sleep(100)
    expect(qs('.statusbar.squash-active')).toBeNull()
  })

  it("squash's check of what lies between is dropped once the view changes", async () => {
    const f = defaultFixtures()
    const answer = Promise.withResolvers<LogEntry[]>()
    setLogHandler(revset => revset === gapQuery('kwc', 'kmid') ? answer.promise : Promise.resolve(f.revisions))
    await mountApp()
    await fireEvent.click(row(0))
    await waitFor(() => selectedEntry() === '0')
    await press(' ')
    await fireEvent.click(row(1))
    await waitFor(() => selectedEntry() === '1')
    await press(' ')
    await waitFor(() => document.querySelectorAll('.graph-row.node-row.checked').length === 2)
    await sleep(120)
    await press('S')
    await waitFor(() => calls.some(c => c.method === 'log' && c.args[0] === gapQuery('kwc', 'kmid')))
    await press('2') // the branches view, while jj is asked
    await waitFor(() => qs('nav.seg .seg-btn.active')?.textContent?.includes('Branches') === true)
    answer.resolve([])
    await sleep(100)
    expect(qs('.statusbar.squash-active')).toBeNull()
    expect(qs('nav.seg .seg-btn.active')?.textContent).toContain('Branches')
  })

  it('squash sends the commits it was opened on; revision_changed cancels the mode and refreshes', async () => {
    // The file list is a snapshot of the source; a file landing in it while the
    // mode is open (an editor save, a CLI command) must not be moved unseen.
    const f = defaultFixtures()
    setFixtures({ files: { ...f.files, kmid: [mkFileChange({ path: 'a.ts' }), mkFileChange({ path: 'b.ts' })] } })
    setMutationError('squash', new ApiError('cmid changed since you opened it', 409, 'revision_changed'))
    await mountApp()
    await fireEvent.click(row(1))
    await waitFor(() => selectedEntry() === '1')
    await sleep(120)
    await press('S')
    await waitFor(() => qs('.statusbar.squash-active') !== null)
    const logsBefore = calls.filter(c => c.method === 'log').length
    await press('Enter')
    await waitFor(() => qs('.message-text')?.textContent?.includes('revision changed underneath') === true)
    expect(calls.find(c => c.method === 'squash')!.args[2]).toMatchObject({ expect: { cmid: 'kmid' } })
    expect(qs('.statusbar.squash-active')).toBeNull()
    await waitFor(() => calls.filter(c => c.method === 'log').length > logsBefore)
  })

  // The page used to say "Cannot read properties of undefined (reading
  // 'warnings')", and stayed in squash mode as if nothing had been squashed.
  it('a squash whose answer is cut short says that it may be done, ends the mode and refreshes', async () => {
    setApiHandler('squash', async () => undefined)
    await mountApp()
    await fireEvent.click(row(1))
    await waitFor(() => selectedEntry() === '1')
    await sleep(120)
    await press('S')
    await waitFor(() => qs('.statusbar.squash-active') !== null)
    const logsBefore = calls.filter(c => c.method === 'log').length
    await press('Enter')
    await waitFor(() => qs('.message-bar.kind-warning') !== null)
    expect(qs('.message-text')?.textContent).toBe('The answer was cut short — the operation may have completed (check the log)')
    expect(qs('.statusbar.squash-active')).toBeNull()
    await waitFor(() => calls.filter(c => c.method === 'log').length > logsBefore)
  })

  // The answer's landing used to blur whatever had the focus: the next letters
  // typed into the empty filter field ran as shortcuts.
  it.each([
    ['squash', 'S', 'lands'], ['squash', 'S', 'is refused'], ['squash', 'S', 'is cut short'],
    ['split', 's', 'lands'], ['split', 's', 'is refused'],
    ['splitHunks', 'v', 'lands'],
  ])('%s (%s) that %s leaves the focus in the field it was moved to', async (method, key, how) => {
    const f = defaultFixtures()
    setFixtures({
      files: { ...f.files, kmid: [mkFileChange({ path: 'a.ts' }), mkFileChange({ path: 'b.ts' })] },
      diffs: { ...f.diffs, kmid: ['a.ts', 'b.ts'].map(p => `diff --git a/${p} b/${p}\n--- a/${p}\n+++ b/${p}\n@@ -1 +1 @@\n-a\n+b\n@@ -9 +9 @@\n-c\n+d\n`).join('') },
    })
    let answer!: () => void
    setApiHandler(method, () => new Promise((resolve, reject) => { answer = () =>
      how === 'lands' ? resolve({ output: '' }) : how === 'is refused' ? reject(new ApiError('cmid changed since you opened it', 409, 'revision_changed')) : resolve(undefined) }))
    await mountApp()
    await fireEvent.click(row(1))
    await waitFor(() => selectedEntry() === '1')
    await sleep(120)
    await press(key)
    const bar = method === 'squash' ? '.statusbar.squash-active' : '.statusbar.split-active'
    await waitFor(() => qs(bar) !== null)
    if (method === 'split') await fireEvent.click(qs('.file-select-row')!)
    if (method === 'splitHunks') await press(' ')
    await press('Enter')
    await waitFor(() => answer !== undefined)
    const field = qs('.revset-input') as HTMLInputElement
    field.focus()
    answer()
    await waitFor(() => qs(bar) === null)
    await waitFor(() => qs('.message-bar') !== null)
    await sleep(50)
    expect(document.activeElement).toBe(field)
  })

  // Escape closes the mode while its answer is out, and another may be open by then.
  it.each([['whole', { output: '' }], ['cut short', undefined]])('a squash answered (%s) after another mode was opened leaves that mode alone', async (_, result) => {
    let answer!: (v: unknown) => void
    setApiHandler('squash', () => new Promise(r => { answer = r }))
    await mountApp()
    await fireEvent.click(row(1))
    await waitFor(() => selectedEntry() === '1')
    await sleep(120)
    await press('S')
    await waitFor(() => qs('.statusbar.squash-active') !== null)
    await press('Enter')
    await waitFor(() => answer !== undefined)
    await press('Escape')
    await waitFor(() => qs('.statusbar.squash-active') === null)
    await press('R')
    await waitFor(() => qs('.statusbar.rebase-active') !== null)
    answer(result)
    await waitFor(() => qs('.message-bar') !== null)
    await sleep(50)
    expect(qs('.statusbar.rebase-active')).not.toBeNull()
  })

  it('editing the parents of @: an answer cut short says that it may be done, and reloads', async () => {
    setApiHandler('rebase', async () => undefined)
    await mountApp()
    await press('M')
    await waitFor(() => qs('.statusbar.megamerge-active') !== null)
    await press('j'); await press('j')
    await waitFor(() => selectedEntry() === '2')
    await press(' ')
    await waitFor(() => document.querySelectorAll('.badge-target').length === 2)
    const logsBefore = calls.filter(c => c.method === 'log').length
    await press('Enter')
    await waitFor(() => qs('.message-bar') !== null)
    expect(qs('.message-bar.kind-warning .message-text')?.textContent).toBe('The answer was cut short — the operation may have completed (check the log)')
    await waitFor(() => calls.filter(c => c.method === 'log').length > logsBefore)
  })

  it('adding a parent from the menu: an answer cut short says that it may be done, and reloads', async () => {
    setApiHandler('rebase', async () => undefined)
    await mountApp()
    await fireEvent.contextMenu(row(2))
    await waitFor(() => [...document.querySelectorAll('.ctx-item')].some(b => b.textContent?.includes('Add as parent of @')))
    const logsBefore = calls.filter(c => c.method === 'log').length
    await fireEvent.click([...document.querySelectorAll('.ctx-item')].find(b => b.textContent?.includes('Add as parent of @'))!)
    await waitFor(() => qs('.message-bar') !== null)
    expect(qs('.message-bar.kind-warning .message-text')?.textContent).toBe('The answer was cut short — the operation may have completed (check the log)')
    await waitFor(() => calls.filter(c => c.method === 'log').length > logsBefore)
  })

  it.each([['undo', 'u'], ['newRevision', 'n'], ['rebase', 'J']])('%s: an answer cut short says that it may be done', async (method, key) => {
    setApiHandler(method, async () => undefined)
    await mountApp()
    await press(key)
    await waitFor(() => qs('.message-bar') !== null)
    expect(qs('.message-text')?.textContent).toBe('The answer was cut short — the operation may have completed (check the log)')
  })

  it('a squash that fails for another reason keeps the mode for a retry', async () => {
    setMutationError('squash', new Error('boom'))
    await mountApp()
    await fireEvent.click(row(1))
    await waitFor(() => selectedEntry() === '1')
    await sleep(120)
    await press('S')
    await waitFor(() => qs('.statusbar.squash-active') !== null)
    await press('Enter')
    await waitFor(() => calls.some(c => c.method === 'squash'))
    await sleep(50)
    expect(qs('.statusbar.squash-active')).not.toBeNull()
  })

  // A destination typed in the / box that names no single revision (a typo, a
  // divergent change) is refused as not_one_revision. Nothing changed: the
  // mode and its file selection stay for a retry, and the message is the
  // server's, not "changed underneath" (review of #164).
  it('a squash refused as not_one_revision keeps the mode and says why', async () => {
    setMutationError('squash', new ApiError("a revision it names isn't exactly one commit: a change that is divergent or gone, or a conflicted bookmark", 409, 'not_one_revision'))
    await mountApp()
    await fireEvent.click(row(1))
    await waitFor(() => selectedEntry() === '1')
    await sleep(120)
    await press('S')
    await waitFor(() => qs('.statusbar.squash-active') !== null)
    await press('Enter')
    await waitFor(() => qs('.message-text')?.textContent?.includes('divergent or gone, or a conflicted bookmark') === true)
    expect(qs('.message-text')?.textContent).not.toContain('changed underneath')
    expect(qs('.statusbar.squash-active')).not.toBeNull()
  })

  // A destination that names a hidden commit (one rewritten or abandoned) —
  // typed in the / box by its commit id or a prefix, or a hidden row the log
  // shows — is refused by the server before jj brings it back (checkHidden,
  // expect.go). Nothing changed: squash keeps its mode and file selection.
  it('a squash refused as hidden_revision keeps the mode and its files, and says why', async () => {
    const f = defaultFixtures()
    setFixtures({ files: { ...f.files, kmid: [mkFileChange({ path: 'a.ts' }), mkFileChange({ path: 'b.ts' })] } })
    setMutationError('squash', new ApiError('0123456789ab is a hidden commit (rewritten or abandoned), and jj would bring it back', 409, 'hidden_revision'))
    await mountApp()
    await fireEvent.click(row(1))
    await waitFor(() => selectedEntry() === '1')
    await sleep(120)
    await press('S')
    await waitFor(() => qs('.statusbar.squash-active') !== null)
    await fireEvent.click(document.querySelectorAll('.file-select-row')[0])
    await waitFor(() => qs('.statusbar')?.textContent?.includes('1/2') === true)
    await press('Enter')
    await waitFor(() => qs('.message-text')?.textContent?.includes('a hidden commit (rewritten or abandoned)') === true)
    expect(qs('.message-text')?.textContent).not.toContain('changed underneath')
    expect(qs('.statusbar.squash-active')?.textContent).toContain('1/2')
  })

  // Some files of a revision and its child, where jj would leave what is above
  // on the old copies (checkSquashSplit, expect.go): the refusal says to press e
  // and squash again, so the mode, its files and that key have to be there.
  it('a squash refused as squash_splits_history goes through with e and Enter', async () => {
    const f = defaultFixtures()
    setFixtures({ files: { ...f.files, kmid: [mkFileChange({ path: 'a.ts' }), mkFileChange({ path: 'b.ts' })] } })
    setMutationError('squash', new ApiError('Nothing was squashed: this would empty llllllll but only part of a revision below it', 409, 'squash_splits_history'))
    await mountApp()
    await fireEvent.click(row(1))
    await waitFor(() => selectedEntry() === '1')
    await sleep(120)
    await press('S')
    await waitFor(() => qs('.statusbar.squash-active') !== null)
    await fireEvent.click(document.querySelectorAll('.file-select-row')[0])
    await waitFor(() => qs('.statusbar')?.textContent?.includes('1/2') === true)
    await press('Enter')
    await waitFor(() => qs('.message-text')?.textContent?.includes('Nothing was squashed') === true)
    expect(qs('.statusbar.squash-active')?.textContent).toContain('1/2')
    setMutationError('squash', null)
    await press('e')
    await press('Enter')
    await waitFor(() => calls.filter(c => c.method === 'squash').length === 2)
    const [refused, again] = calls.filter(c => c.method === 'squash').map(c => c.args)
    expect(refused[2]).toMatchObject({ files: ['b.ts'], keepEmptied: undefined })
    expect(again).toEqual([refused[0], refused[1], { ...(refused[2] as object), keepEmptied: true }])
    await waitFor(() => qs('.statusbar.squash-active') === null)
  })

  // jj split --message sets the first commit's description: the one that keeps
  // the change id and the checked files. Sent empty, the revision that stayed
  // lost its description (only the split-off child had it).
  it('split keeps the source\'s description on the commit that stays, wherever the cursor went', async () => {
    const f = defaultFixtures()
    setFixtures({ files: { ...f.files, kmid: [mkFileChange({ path: 'a.ts' }), mkFileChange({ path: 'b.ts' })] } })
    await mountApp()
    await fireEvent.click(row(1))
    await waitFor(() => selectedEntry() === '1')
    await sleep(120)
    await press('s')
    await waitFor(() => qs('.statusbar.split-active') !== null)
    await fireEvent.click(document.querySelectorAll('.file-select-row')[0])
    await fireEvent.click(row(0)) // the cursor moves, the split stays on cmid
    await waitFor(() => selectedEntry() === '0')
    await press('Enter')
    await waitFor(() => writes().length === 1)
    expect(writes()[0].args).toEqual(['cmid', ['b.ts'], undefined, { cmid: 'kmid' }, 'feature work'])
  })

  it('split sends the commit it was opened on; revision_changed cancels the mode and refreshes', async () => {
    const f = defaultFixtures()
    setFixtures({ files: { ...f.files, kmid: [mkFileChange({ path: 'a.ts' }), mkFileChange({ path: 'b.ts' })] } })
    setMutationError('split', new ApiError('cmid changed since you opened it', 409, 'revision_changed'))
    await mountApp()
    await fireEvent.click(row(1))
    await waitFor(() => selectedEntry() === '1')
    await sleep(120)
    await press('s')
    await waitFor(() => qs('.statusbar.split-active') !== null)
    await fireEvent.click(document.querySelectorAll('.file-select-row')[0])
    const logsBefore = calls.filter(c => c.method === 'log').length
    await press('Enter')
    await waitFor(() => qs('.message-text')?.textContent?.includes('revision changed underneath') === true)
    expect(calls.find(c => c.method === 'split')!.args[3]).toEqual({ cmid: 'kmid' })
    expect(qs('.statusbar.split-active')).toBeNull()
    await waitFor(() => calls.filter(c => c.method === 'log').length > logsBefore)
  })

  it('squash sends every source it was opened on, past the 32 the server once took', async () => {
    // A chain of 41 mutable revisions under the working copy: the top 40 are
    // checked and squashed into the 41st. jsdom has no layout, so the log's
    // windower would render only a first window of rows: give it a tall viewport.
    const tall = vi.spyOn(HTMLElement.prototype, 'clientHeight', 'get').mockReturnValue(5000)
    onTestFinished(() => tall.mockRestore())
    const n = 40
    const chain = Array.from({ length: n + 1 }, (_, i) => mkRevision({ change_id: `cs${i}`, commit_id: `ks${i}`, parent_ids: i < n ? [`ks${i + 1}`] : [] }))
    const wc = mkRevision({ change_id: 'cwc', commit_id: 'kwc', is_working_copy: true, parent_ids: ['ks0'] })
    setFixtures({ revisions: [wc, ...chain], files: {} })
    setLogHandler(async revset => revset === gapQuery(...chain.slice(0, n).map(r => r.commit.commit_id)) ? [] : [wc, ...chain])
    render(App)
    await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === n + 2)
    for (let i = 1; i <= n; i++) {
      await press('j')
      await waitFor(() => selectedEntry() === String(i))
      await press(' ')
    }
    await waitFor(() => document.querySelectorAll('.graph-row.node-row.checked').length === n)
    await sleep(120)
    await press('S')
    await waitFor(() => qs('.statusbar.squash-active') !== null)
    for (let i = 0; i < n + 1 && selectedEntry() !== String(n + 1); i++) await press('j')
    expect(selectedEntry()).toBe(String(n + 1))
    await press('Enter')
    await waitFor(() => calls.some(c => c.method === 'squash'))
    const call = calls.find(c => c.method === 'squash')!
    expect(call.args[1]).toBe(`cs${n}`)
    expect((call.args[2] as { expect: Record<string, string> }).expect)
      .toEqual(Object.fromEntries(chain.slice(0, n).map(r => [r.commit.change_id, r.commit.commit_id])))
  }, 20_000)

  // Rebase moves a change, so a change_id operand needs no guard: jj resolves it
  // to the change's current version. A divergent row is sent by commit_id, which
  // names that commit even after an outside rewrite hides it, and rebasing it
  // would bring it back.
  it('rebase sends the commits of divergent sources and destination; revision_changed reloads', async () => {
    setMutationError('rebase', new ApiError('one of 2 revisions changed since you opened it', 409, 'revision_changed'))
    await mountDivergent()
    await fireEvent.click(row(1)) // cmid as kmid2
    await waitFor(() => selectedEntry() === '1')
    await press('R')
    await waitFor(() => qs('.statusbar.rebase-active') !== null)
    await press('j') // onto cmid as kmid3
    await waitFor(() => selectedEntry() === '2')
    const logsBefore = calls.filter(c => c.method === 'log').length
    await press('Enter')
    await waitFor(() => qs('.message-text')?.textContent?.includes('revision changed underneath') === true)
    const call = calls.find(c => c.method === 'rebase')!
    expect(call.args.slice(0, 2)).toEqual([['kmid2'], 'kmid3'])
    expect(call.args[4]).toMatchObject({ expect: { kmid2: 'kmid2', kmid3: 'kmid3' } })
    await waitFor(() => calls.filter(c => c.method === 'log').length > logsBefore)
  })

  // A hidden row the log shows (a revset naming an old commit id) is no
  // destination: its expect has no entry, and the server refuses it
  // (hidden_revision, checkHidden) with its own message.
  it('rebase onto a destination refused as hidden says why', async () => {
    setMutationError('rebase', new ApiError('kmid3 is a hidden commit (rewritten or abandoned), and jj would bring it back', 409, 'hidden_revision'))
    await mountDivergent()
    await fireEvent.click(row(1))
    await waitFor(() => selectedEntry() === '1')
    await press('R')
    await waitFor(() => qs('.statusbar.rebase-active') !== null)
    await press('j')
    await waitFor(() => selectedEntry() === '2')
    await press('Enter')
    await waitFor(() => qs('.message-text')?.textContent?.includes('a hidden commit (rewritten or abandoned)') === true)
    expect(qs('.message-text')?.textContent).not.toContain('changed underneath')
  })

  it('squash into a divergent row sends its commit with the sources', async () => {
    await mountDivergent()
    await press('S') // the working copy; its parent kmid isn't in the log, so the cursor stays
    await waitFor(() => qs('.statusbar.squash-active') !== null)
    await sleep(50)
    expect(selectedEntry()).toBe('0')
    await press('j') // into the row under it: cmid as kmid2
    await waitFor(() => selectedEntry() === '1')
    await press('Enter')
    await waitFor(() => calls.some(c => c.method === 'squash'))
    const call = calls.find(c => c.method === 'squash')!
    expect(call.args[1]).toBe('kmid2')
    expect((call.args[2] as { expect: object }).expect).toEqual({ cwc: 'kwc', kmid2: 'kmid2' })
  })

  it.each([
    ['a divergent parent in view', 0, { kdiva: 'kdiva' }],
    ['a divergent target', 1, { kdiva: 'kdiva' }],
  ] as const)('megamerge sends the commit of %s', async (_, entry, want) => {
    const f = defaultFixtures()
    const a = mkRevision({ change_id: 'cdiv', commit_id: 'kdiva', divergent: true, parent_ids: ['kmid'] })
    const b = mkRevision({ change_id: 'cdiv', commit_id: 'kdivb', divergent: true, parent_ids: ['kmid'] })
    const wc = mkRevision({ change_id: 'cwc', commit_id: 'kwc', is_working_copy: true, parent_ids: ['kdiva'] })
    setFixtures({ revisions: [wc, a, b, f.revisions[1], f.revisions[2]] })
    render(App)
    await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === 5)
    if (entry === 1) {
      await fireEvent.click(row(1))
      await waitFor(() => selectedEntry() === '1')
      await sleep(120)
    }
    await press('M')
    await waitFor(() => qs('.statusbar.megamerge-active') !== null)
    for (let i = 0; i < 4 && selectedEntry() !== '4'; i++) await press('j') // add trunk as a parent
    expect(selectedEntry()).toBe('4')
    await press(' ')
    await waitFor(() => document.querySelectorAll('.badge-target').length === 2)
    await press('Enter')
    await waitFor(() => calls.some(c => c.method === 'rebase'))
    expect((calls.find(c => c.method === 'rebase')!.args[4] as { expect: object }).expect).toEqual(want)
  })

  // A divergent @ goes by its commit_id: once a snapshot or an outside rewrite
  // hides that commit, rebasing it would bring it back.
  it('adding a parent to a divergent @ sends its commit', async () => {
    const f = defaultFixtures()
    const wcA = mkRevision({ change_id: 'cwc', commit_id: 'kwca', is_working_copy: true, divergent: true, parent_ids: ['kmid'] })
    const wcB = mkRevision({ change_id: 'cwc', commit_id: 'kwcb', divergent: true, parent_ids: ['kmid'] })
    setFixtures({ revisions: [wcA, wcB, f.revisions[1], f.revisions[2]] })
    render(App)
    await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === 4)
    await fireEvent.contextMenu(row(3)) // trunk
    const item = await vi.waitFor(() => {
      const el = [...document.querySelectorAll('.ctx-item')].find(b => b.textContent?.includes('Add as parent of @'))
      expect(el).toBeTruthy()
      return el!
    })
    await fireEvent.click(item)
    await waitFor(() => calls.some(c => c.method === 'rebase'))
    const call = calls.find(c => c.method === 'rebase')!
    expect(call.args.slice(0, 4)).toEqual([['kwca'], ['cmid', 'ctrunk'], '-r', '-d'])
    expect(call.args[4]).toEqual({ expect: { kwca: 'kwca' } })
  })

  it('rebase of revisions named by change_id sends no expectation', async () => {
    await mountApp()
    await fireEvent.click(row(1))
    await waitFor(() => selectedEntry() === '1')
    await press('R')
    await waitFor(() => qs('.statusbar.rebase-active') !== null)
    await press('j')
    await waitFor(() => selectedEntry() === '2')
    await press('Enter')
    await waitFor(() => calls.some(c => c.method === 'rebase'))
    expect((calls.find(c => c.method === 'rebase')!.args[4] as { expect: object }).expect).toEqual({})
  })

  it('slide sends the commits of a divergent row and its neighbour', async () => {
    const f = defaultFixtures()
    const a = mkRevision({ change_id: 'cdiv', commit_id: 'kdiva', divergent: true, parent_ids: ['kmid'] })
    const b = mkRevision({ change_id: 'cdiv', commit_id: 'kdivb', divergent: true, parent_ids: ['kmid'] })
    const wc = mkRevision({ change_id: 'cwc', commit_id: 'kwc', is_working_copy: true, parent_ids: ['kdiva'] })
    setFixtures({ revisions: [wc, a, b, f.revisions[1], f.revisions[2]] })
    render(App)
    await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === 5)
    await press('J') // the working copy down past kdiva
    await waitFor(() => calls.some(c => c.method === 'rebase'))
    const call = calls.find(c => c.method === 'rebase')!
    expect(call.args.slice(0, 4)).toEqual([['cwc'], 'kdiva', '-r', '--insert-before'])
    expect(call.args[4]).toEqual({ expect: { kdiva: 'kdiva' } })
  })

  // New, Edit, Abandon and the other one-shot actions name a divergent row by
  // commit_id too. Once an outside rewrite hides that commit, jj new / edit /
  // describe / bookmark set / workspace add bring it back as one more copy of
  // the change, and jj abandon does nothing while lightjj reports success.
  const menuItem = (text: string) => vi.waitFor(() => {
    const el = [...document.querySelectorAll('.ctx-item')].find(b => b.textContent?.includes(text))
    expect(el).toBeTruthy()
    return el as HTMLElement
  })
  const expectArg = (method: string): unknown => {
    const call = calls.find(c => c.method === method)!
    return call.args[{ newRevision: 1, edit: 2, abandon: 2, describe: 3, bookmarkSet: 2, workspaceAdd: 2 }[method]!]
  }

  it.each([
    ['New revision', 'newRevision'],
    ['Edit working copy', 'edit'],
    ['Abandon', 'abandon'],
  ] as const)('%s on a divergent row sends its commit', async (item, method) => {
    await mountDivergent()
    await fireEvent.contextMenu(row(1)) // cmid as kmid2
    await fireEvent.click(await menuItem(item))
    await waitFor(() => calls.some(c => c.method === method))
    expect(calls.find(c => c.method === method)!.args[0]).toEqual(method === 'edit' ? 'kmid2' : ['kmid2'])
    expect(expectArg(method)).toEqual({ kmid2: 'kmid2' })
  })

  it.each([
    ['New revision', 'newRevision'],
    ['Abandon', 'abandon'],
  ] as const)('%s on a row named by change_id sends no expectation', async (item, method) => {
    await mountApp()
    await fireEvent.contextMenu(row(1))
    await fireEvent.click(await menuItem(item))
    await waitFor(() => calls.some(c => c.method === method))
    expect(expectArg(method)).toEqual({})
  })

  it("'n' on a divergent row sends its commit; revision_changed says so and reloads", async () => {
    setMutationError('newRevision', new ApiError('kmid2 changed since you opened it', 409, 'revision_changed'))
    await mountDivergent()
    await fireEvent.click(row(1))
    await waitFor(() => selectedEntry() === '1')
    await sleep(120)
    const logsBefore = calls.filter(c => c.method === 'log').length
    await press('n')
    await waitFor(() => qs('.message-text')?.textContent?.includes('revision changed underneath') === true)
    expect(expectArg('newRevision')).toEqual({ kmid2: 'kmid2' })
    await waitFor(() => calls.filter(c => c.method === 'log').length > logsBefore)
  })

  // A hidden row (a revset naming an old commit id) is sent by its commit id
  // with no expectation: the server refuses the hidden commit itself
  // (hidden_revision, checkHidden), and the message says why — nothing changed
  // underneath, so the log isn't reloaded for it.
  it("'n' on a hidden row refused as hidden_revision says why", async () => {
    setMutationError('newRevision', new ApiError('khid1 is a hidden commit (rewritten or abandoned), and jj would bring it back', 409, 'hidden_revision'))
    const f = defaultFixtures()
    const hidden = mkRevision({ change_id: 'cmid', commit_id: 'khid1' })
    hidden.commit.hidden = true
    setFixtures({ revisions: [f.revisions[0], hidden, f.revisions[2]] })
    render(App)
    await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === 3)
    await fireEvent.click(row(1))
    await waitFor(() => selectedEntry() === '1')
    await sleep(120)
    await press('n')
    await waitFor(() => qs('.message-text')?.textContent?.includes('a hidden commit (rewritten or abandoned)') === true)
    expect(qs('.message-text')?.textContent).not.toContain('changed underneath')
    expect(calls.find(c => c.method === 'newRevision')!.args[0]).toEqual(['khid1'])
    expect(expectArg('newRevision')).toEqual({})
  })

  it.each([
    ['new', 'newRevision', async () => { await press('n') }],
    ['abandon', 'abandon', async () => { await fireEvent.click(qs('.btn.btn-danger[title="Abandon checked"]')!) }],
  ] as const)('%s from checked rows sends the commits of the divergent ones', async (_, method, act) => {
    await mountDivergent()
    for (const i of [1, 2, 3]) {
      await fireEvent.click(row(i))
      await waitFor(() => selectedEntry() === String(i))
      await press(' ')
    }
    await waitFor(() => document.querySelectorAll('.graph-row.node-row.checked').length === 3)
    await act()
    await waitFor(() => calls.some(c => c.method === method))
    expect(calls.find(c => c.method === method)!.args[0]).toEqual(['kmid2', 'kmid3', 'ctrunk'])
    expect(expectArg(method)).toEqual({ kmid2: 'kmid2', kmid3: 'kmid3' })
  })

  it('describing a divergent row sends its commit', async () => {
    await mountDivergent()
    await fireEvent.click(row(1))
    await waitFor(() => selectedEntry() === '1')
    await press('e')
    await waitFor(() => qs('.desc-editor textarea') !== null)
    const editor = qs('.desc-editor textarea') as HTMLTextAreaElement
    editor.value = 'new text'
    await fireEvent.input(editor)
    await fireEvent.keyDown(editor, { key: 'Enter', metaKey: true })
    await waitFor(() => calls.some(c => c.method === 'describe'))
    expect(calls.find(c => c.method === 'describe')!.args.slice(0, 2)).toEqual(['kmid2', 'new text'])
    expect(expectArg('describe')).toEqual({ kmid2: 'kmid2' })
  })

  it('setting a bookmark on a divergent row sends its commit', async () => {
    await mountDivergent()
    await fireEvent.click(row(1))
    await waitFor(() => selectedEntry() === '1')
    await press('B')
    await waitFor(() => qs('.bm-set-input') !== null)
    const input = qs('.bm-set-input') as HTMLInputElement
    input.value = 'bm'
    await fireEvent.input(input)
    await fireEvent.keyDown(input, { key: 'Enter' })
    await waitFor(() => calls.some(c => c.method === 'bookmarkSet'))
    expect(calls.find(c => c.method === 'bookmarkSet')!.args.slice(0, 2)).toEqual(['kmid2', 'bm'])
    expect(expectArg('bookmarkSet')).toEqual({ kmid2: 'kmid2' })
  })

  it.each([
    ['move', 'bookmarkMove', 'Enter'],
    ['advance', 'bookmarkAdvance', 'a'],
  ] as const)('%s of a bookmark onto a divergent row sends its commit', async (_, method, key) => {
    const f = defaultFixtures()
    setFixtures({ bookmarks: [{ name: 'feat', conflict: false, synced: false, commit_id: 'ktrunk' }], revisions: [f.revisions[0],
      mkRevision({ change_id: 'cmid', commit_id: 'kmid2', divergent: true }),
      mkRevision({ change_id: 'cmid', commit_id: 'kmid3', divergent: true }), f.revisions[2]] })
    render(App)
    await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === 4)
    await fireEvent.click(row(1))
    await waitFor(() => selectedEntry() === '1')
    await sleep(120)
    await press('b')
    await waitFor(() => document.querySelector('.modal [data-idx]') !== null)
    await fireEvent.keyDown(qs('.modal')!, { key })
    await waitFor(() => calls.some(c => c.method === method))
    expect(calls.find(c => c.method === method)!.args).toEqual(['feat', 'kmid2', { kmid2: 'kmid2' }])
  })

  it('adding a workspace on a divergent row sends its commit; revision_changed says so', async () => {
    const prompt = vi.spyOn(window, 'prompt').mockReturnValue('ws2')
    onTestFinished(() => prompt.mockRestore())
    setMutationError('workspaceAdd', new ApiError('kmid2 changed since you opened it', 409, 'revision_changed'))
    await mountDivergent()
    await fireEvent.contextMenu(row(1))
    await fireEvent.click(await menuItem('Add workspace here'))
    await waitFor(() => qs('.message-text')?.textContent?.includes('revision changed underneath') === true)
    expect(calls.find(c => c.method === 'workspaceAdd')!.args.slice(0, 2)).toEqual(['ws2', 'kmid2'])
    expect(expectArg('workspaceAdd')).toEqual({ kmid2: 'kmid2' })
  })

  it('adding a workspace: an answer cut short says that it may be done', async () => {
    const prompt = vi.spyOn(window, 'prompt').mockReturnValue('ws2')
    onTestFinished(() => prompt.mockRestore())
    setApiHandler('workspaceAdd', async () => undefined)
    await mountDivergent()
    await fireEvent.contextMenu(row(1))
    await fireEvent.click(await menuItem('Add workspace here'))
    await waitFor(() => qs('.message-bar.kind-warning') !== null)
    expect(qs('.message-text')?.textContent).toBe('The answer was cut short — the operation may have completed (check the log)')
  })

  // The panel's actions are bound to the commits it loaded (divergence-actions.ts).
  // Refused, a retry from the same panel would be refused again: it closes, and
  // says why.
  it.each([
    ['revision_changed', 'kmid2000 changed since you opened it'],
    ['not_one_revision', "a revision it names isn't exactly one commit: a change that is divergent or gone, or a conflicted bookmark"],
  ])('a divergence-panel action refused as changed (%s) closes the panel and says so', async (code, serverText) => {
    setApiHandler('divergence', async () => [{
      change_id: 'cmid', commit_id: 'kmid2'.padEnd(40, '0'), divergent: true, parent_commit_ids: ['ktrunk'.padEnd(40, '0')],
      parent_change_ids: ['ctrunk'], wc_reachable: false, bookmarks: [], description: 'mid', empty: false, is_working_copy: false,
    }])
    setMutationError('abandon', new ApiError(serverText, 409, code))
    await mountDivergent()
    await fireEvent.click(row(1).querySelector('.alert-badge-click')!)
    await waitFor(() => qs('.divergence-panel .strategy-pill') !== null)
    await fireEvent.click(qs('.divergence-panel .strategy-pill')!) // Abandon mutable
    await waitFor(() => qs('.divergence-panel') === null)
    expect(qs('.message-text')!.textContent).toContain('this divergence changed since the panel opened')
    const full = 'kmid2'.padEnd(40, '0')
    expect(calls.find(c => c.method === 'abandon')!.args).toEqual([[full], false, { [full]: full.slice(0, 12) }])
  })

  /** Keeps kmid2 and drops kmid3, which has a bookmark: an abandon, then a bookmark move. */
  async function keepFirst(bookmarks = ['feat']) {
    const version = (commit: string, bookmarks: string[]) => ({
      change_id: 'cmid', commit_id: commit.padEnd(40, '0'), divergent: true, parent_commit_ids: ['ktrunk'.padEnd(40, '0')],
      parent_change_ids: ['ctrunk'], wc_reachable: false, bookmarks, description: 'mid', empty: false, is_working_copy: false,
    })
    setApiHandler('divergence', async () => [version('kmid2', []), version('kmid3', bookmarks)])
    await mountDivergent()
    await fireEvent.click(row(1).querySelector('.alert-badge-click')!)
    await waitFor(() => qs('.divergence-panel .keep-btn') !== null)
    await fireEvent.click(qs('.divergence-panel .keep-btn')!)
    await waitFor(() => qs('.divergence-panel') === null)
  }

  // A Keep refused after some of its steps went through (a commit it names
  // moved outside lightjj while it ran): the panel's plan no longer matches
  // the repo, so it closes, and the message says what was done and what wasn't.
  // A change id it names (for a commit its own earlier step rewrote) made
  // divergent outside is refused as not_one_revision: a change outside too,
  // not the server's "divergent or gone" (changedOutside, divergence-actions.ts).
  it.each([
    ['revision_changed', 'kmid2000 changed since you opened it'],
    ['not_one_revision', "a revision it names isn't exactly one commit: a change that is divergent or gone, or a conflicted bookmark"],
  ])('a Keep stopped partway (%s) closes the panel and says what was done', async (code, serverText) => {
    setMutationError('bookmarkSet', new ApiError(serverText, 409, code))
    await keepFirst()
    expect(qs('.message-text')!.textContent).toBe(
      'Keep stopped partway: abandoned 1 commit; not done: move bookmark feat. A commit it acts on changed outside lightjj while it ran. '
      + 'Bookmark feat is on ktrunk00, where the abandon left it, not on the kept version: set it before you push.')
    const kept = 'kmid2'.padEnd(40, '0')
    expect(calls.find(c => c.method === 'bookmarkSet')!.args).toEqual([kept, 'feat', { [kept]: kept.slice(0, 12) }])
  })

  it('a Keep stopped partway after an answer cut short still says what was done', async () => {
    setApiHandler('abandon', async () => undefined)
    setMutationError('bookmarkSet', new ApiError('kmid2000 changed since you opened it', 409, 'revision_changed'))
    await keepFirst()
    await waitFor(() => qs('.message-bar') !== null)
    expect(qs('.message-text')!.textContent).toContain('Keep stopped partway: abandoned 1 commit; not done: move bookmark feat.')
  })

  // One step, so nothing was stopped partway; the panel's versions may be gone.
  it('a Keep of a single step that gets no answer closes the panel and says that it may be done', async () => {
    setMutationError('abandon', answerCut('No answer', 0))
    await keepFirst([])
    await waitFor(() => qs('.message-bar.kind-warning') !== null)
    expect(qs('.message-text')!.textContent).toBe('No answer — the operation may have completed (check the log)')
  })

  // The server answers 200 only once the step has run, so all of them did.
  it("a Keep with an answer cut short runs to its end, says so, and keeps the other steps' warnings", async () => {
    setApiHandler('abandon', async () => undefined)
    setApiHandler('bookmarkSet', async () => ({ output: '', warnings: 'Warning: from the bookmark' }))
    await keepFirst()
    await waitFor(() => qs('.message-bar.kind-warning') !== null)
    expect(qs('.message-text')!.textContent).toBe(
      'Resolved divergence — kept kmid2000 (every step ran, but an answer was cut short, so a warning may be missing: check the log) — Warning: from the bookmark')
  })

  it.each([
    ['its first step', 'abandon', 'Keep stopped partway: may or may not be done: abandon 1 commit; not done: move bookmark feat. No answer came to that step: check the log. '
      + 'Check where bookmark feat is before you push. If the divergence is still there, open it again to see it as it is now.'],
    ['its last step', 'bookmarkSet', 'Keep stopped partway: abandoned 1 commit; may or may not be done: move bookmark feat. No answer came to that step: check the log. '
      + 'Check where bookmark feat is before you push.'],
  ])('a Keep that gets no answer to %s claims neither, and closes the panel', async (_, method, text) => {
    setMutationError(method, answerCut('No answer', 0))
    await keepFirst()
    await waitFor(() => qs('.message-bar') !== null)
    expect(qs('.message-text')!.textContent).toBe(text)
  })
})

// ── What's displayed vs what's loaded ───────────────────────────────────────
describe('App diff readiness', () => {
  const sleep = (ms: number) => new Promise(r => setTimeout(r, ms))
  const row = (i: number) => qs(`.graph-row.node-row[data-entry="${i}"]`)!
  const spinner = () => qs('.diff-panel .spinner')
  const squashes = () => calls.filter(c => c.method === 'squash')
  const twoFiles = () => {
    const f = defaultFixtures()
    setFixtures({ files: { ...f.files, kmid: [mkFileChange({ path: 'a.ts' }), mkFileChange({ path: 'b.ts' })] } })
  }

  it.each<[string, () => Promise<unknown>]>([
    ['j', () => press('j')],
    ['1', () => press('1')],
    ['R', () => press('R')],
  ])('Space then %s before the multi-diff lands does not strand the spinner', async (_, second) => {
    await mountApp()
    setApiDelay('diff', 120)
    await press(' ')
    await press('j'); await sleep(200) // settle, then check a second one
    await press(' ')
    await sleep(10)
    await second()
    await sleep(500)
    expect(spinner()).toBeNull()
  })

  it('S before the file list lands is refused, not read as "squash everything"', async () => {
    twoFiles()
    await mountApp()
    setApiDelay('files', 150)
    await press('j')
    await sleep(90) // diff landed, files pending
    await press('S')
    await waitFor(() => qs('.message-text')?.textContent?.includes('Still loading') === true)
    expect(qs('.statusbar.squash-active')).toBeNull()
    await sleep(200)
    await press('S')
    await waitFor(() => qs('.statusbar.squash-active') !== null)
    expect(document.querySelectorAll('.file-select-row')).toHaveLength(2)
  })

  it('a preset chip during squash is refused: source, files and cursor stay put', async () => {
    twoFiles()
    await mountApp()
    await press('j')
    await sleep(120)
    await press('S')
    await waitFor(() => qs('.statusbar.squash-active') !== null)
    const cursor = selectedEntry()
    const logs = calls.filter(c => c.method === 'log').length
    await fireEvent.click(qs('.preset-chip')!)
    await waitFor(() => qs('.message-text')?.textContent?.includes('Finish or Esc') === true)
    await sleep(60)
    expect(selectedEntry()).toBe(cursor)
    expect(calls.filter(c => c.method === 'log')).toHaveLength(logs)
    expect((qs('.revset-input') as HTMLInputElement).value).toBe('')
    expect(document.querySelectorAll('.file-select-row')).toHaveLength(2)
    expect(squashes()).toEqual([])
  })

  it('Esc from squash brings the diff back to the cursor', async () => {
    twoFiles()
    await mountApp()
    await press('j')
    await sleep(120)
    await press('S')
    await waitFor(() => qs('.statusbar.squash-active') !== null)
    const onDest = calls.filter(c => c.method === 'diff').length
    await press('Escape')
    await sleep(30)
    expect(selectedEntry()).toBe('2') // cursor stays where destination-picking left it
    expect(calls.filter(c => c.method === 'diff').slice(onDest).map(c => c.args[0])).toEqual(['ktrunk'])
  })

  it('changing the revset keeps the diff body mounted while the log loads', async () => {
    const f = defaultFixtures()
    setFixtures({ diffs: { ...f.diffs, kwc: 'diff --git a/x b/x\n--- a/x\n+++ b/x\n@@ -1 +1 @@\n-a\n+b\n' } })
    await mountApp()
    await waitFor(() => document.querySelectorAll('.diff-file').length === 1)
    const body = qs('.diff-file')
    let release!: () => void
    setLogHandler(() => new Promise(r => { release = () => r(defaultFixtures().revisions) }))
    await fireEvent.click(qs('.preset-chip')!)
    await sleep(30)
    expect(qs('.diff-file')).toBe(body) // blanking it unmounts open editors
    release()
    await sleep(50)
    expect(qs('.diff-file')).toBe(body)
  })

  it('a revset that matches nothing clears the diff instead of keeping an orphan', async () => {
    const f = defaultFixtures()
    setFixtures({ diffs: { ...f.diffs, kwc: 'diff --git a/x b/x\n--- a/x\n+++ b/x\n@@ -1 +1 @@\n-a\n+b\n' } })
    await mountApp()
    await waitFor(() => document.querySelectorAll('.diff-file').length === 1)
    setLogHandler(async () => [])
    await fireEvent.click(qs('.preset-chip')!)
    await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === 0)
    await sleep(30)
    expect(qs('.diff-file')).toBeNull()
    expect(spinner()).toBeNull()
  })
})

// ── Unsaved work ────────────────────────────────────────────────────────────
describe('App unsaved edits', () => {
  const sleep = (ms: number) => new Promise(r => setTimeout(r, ms))
  const row = (i: number) => qs(`.graph-row.node-row[data-entry="${i}"]`)!
  const cm = () => qs('.cm-editor') as HTMLElement | null
  const text = () => EditorView.findFromDOM(cm()!)!.state.doc.toString()
  const DIFF = 'diff --git a/x.ts b/x.ts\n--- a/x.ts\n+++ b/x.ts\n@@ -1 +1 @@\n-a\n+b\n'
  let confirmSpy: ReturnType<typeof vi.spyOn>
  beforeEach(() => { confirmSpy = vi.spyOn(window, 'confirm').mockReturnValue(false) as never })
  afterEach(() => confirmSpy.mockRestore())

  /** Editor open on the working copy's x.ts. */
  async function openEditor(dirty = true) {
    const f = defaultFixtures()
    setFixtures({ diffs: { ...f.diffs, kwc: DIFF }, files: { ...f.files, kwc: [mkFileChange({ path: 'x.ts' })] } })
    const r = await mountApp()
    await waitFor(() => qs('.diff-file') !== null)
    await waitFor(() => [...document.querySelectorAll('.diff-file button')].some(b => b.textContent?.trim() === 'Edit'))
    await fireEvent.click([...document.querySelectorAll('.diff-file button')].find(b => b.textContent?.trim() === 'Edit')!)
    await waitFor(() => cm() !== null)
    if (dirty) EditorView.findFromDOM(cm()!)!.dispatch({ changes: { from: 0, insert: 'MINE' } })
    return r
  }

  const exits: [string, () => Promise<unknown>][] = [
    ['row click', () => fireEvent.click(row(1))],
    ['j', () => press('j')],
    ['Space (check)', () => press(' ')],
    ['2 (branches)', () => press('2')],
    ['3 (merge)', () => press('3')],
    ['row context menu → Rebase', async () => {
      await fireEvent.contextMenu(row(1))
      await waitFor(() => qs('.ctx-item') !== null)
      await fireEvent.click([...document.querySelectorAll('.ctx-item')].find(b => b.textContent?.includes('Rebase'))!)
    }],
  ]

  it.each(exits)('%s: declining keeps the editor, its text and the selection', async (_, exit) => {
    await openEditor()
    const el = cm()
    await exit()
    await sleep(150)
    expect(confirmSpy).toHaveBeenCalledTimes(1)
    expect(confirmSpy).toHaveBeenCalledWith('Discard unsaved changes to x.ts?')
    expect(cm()).toBe(el)
    expect(text()).toBe('MINE')
    expect(selectedEntry()).toBe('0')
    expect(qs('.statusbar.rebase-active')).toBeNull() // and never acts on the row it didn't select
  })

  it.each(exits)('%s: an untouched editor never prompts', async (_, exit) => {
    await openEditor(false)
    await exit()
    await sleep(60)
    expect(confirmSpy).not.toHaveBeenCalled()
  })

  it('a chip that would move off the edited revision asks; one that stays on @ does not', async () => {
    await openEditor() // editing @, and the revset reset lands on @
    const el = cm()
    await fireEvent.click(qs('.preset-chip')!)
    await sleep(100)
    expect(confirmSpy).not.toHaveBeenCalled()
    expect(cm()).toBe(el)
  })

  it('accepting discards, moves on, and asks once', async () => {
    confirmSpy.mockReturnValue(true as never)
    await openEditor()
    await fireEvent.click(row(1))
    await waitFor(() => cm() === null)
    expect(selectedEntry()).toBe('1')
    expect(confirmSpy).toHaveBeenCalledTimes(1)
  })

  it('agent navigate is refused, without a prompt', async () => {
    await openEditor()
    triggerNavigate({ change_id: 'cmid' })
    await waitFor(() => qs('.message-text')?.textContent?.includes('Agent navigate ignored') === true)
    expect(confirmSpy).not.toHaveBeenCalled()
    expect(text()).toBe('MINE')
  })

  it('tab switch and page unload are guarded; a description draft counts there but not for row clicks', async () => {
    const { component } = await mountApp()
    const unload = () => { const e = new Event('beforeunload', { cancelable: true }); window.dispatchEvent(e); return e.defaultPrevented }
    expect(unload()).toBe(false)
    expect(component.confirmLeaveTab()).toBe(true)
    await press('e')
    await waitFor(() => qs('.desc-editor textarea') !== null)
    const ta = qs('.desc-editor textarea') as HTMLTextAreaElement
    ta.value = 'draft'
    await fireEvent.input(ta)
    await fireEvent.click(row(1))
    await sleep(60)
    expect(confirmSpy).not.toHaveBeenCalled()
    expect(selectedEntry()).toBe('1')
    expect(unload()).toBe(true)
    expect(component.confirmLeaveTab()).toBe(false)
    expect(confirmSpy).toHaveBeenCalledWith('Discard unsaved changes to the description?')
  })

  it('the edited revision vanishing externally keeps the editor; cancelling it releases the panel', async () => {
    await openEditor()
    const el = cm()
    const f = defaultFixtures()
    setFixtures({ revisions: [mkRevision({ change_id: 'cnew', commit_id: 'knew', is_working_copy: true }), f.revisions[1], f.revisions[2]] })
    triggerStale('op-vanish')
    await waitFor(() => qs('.message-text')?.textContent === 'cwc is no longer in view — its editor stays open until you save or cancel')
    expect(cm()).toBe(el)
    expect(text()).toBe('MINE')
    expect(confirmSpy).not.toHaveBeenCalled() // nobody asked for this; nothing to agree to

    confirmSpy.mockReturnValue(true as never)
    await fireEvent.click([...document.querySelectorAll('.diff-file button')].find(b => b.textContent?.trim() === 'Cancel')!)
    await waitFor(() => selectedEntry() === '0')
    expect(cm()).toBeNull()
  })

  it('Cancel on a dirty editor asks', async () => {
    await openEditor()
    await fireEvent.click([...document.querySelectorAll('.diff-file button')].find(b => b.textContent?.trim() === 'Cancel')!)
    expect(confirmSpy).toHaveBeenCalledTimes(1)
    expect(text()).toBe('MINE')
  })

  // The description editor's cancel paths: the Cancel button, Escape in its
  // textarea, and an Escape pressed with focus elsewhere (App's closeDiffLayer).
  // The last one used to drop a typed draft silently — found by the E2E fuzz,
  // with focus on the graph and the oplog drawer open beneath.
  describe('description draft', () => {
    const ta = () => qs('.desc-editor textarea') as HTMLTextAreaElement | null
    async function openDraft(draft = 'my message') {
      await mountApp()
      await press('e')
      await waitFor(() => ta() !== null)
      if (draft !== '') {
        ta()!.value = draft
        await fireEvent.input(ta()!)
      }
    }
    const cancelButton = () => [...document.querySelectorAll('.desc-editor button')].find(b => b.textContent?.trim() === 'Cancel')!
    const cancels: [string, () => Promise<unknown>][] = [
      ['Escape with focus elsewhere', async () => { ta()!.blur(); await press('Escape') }],
      ['Escape in the textarea', () => fireEvent.keyDown(ta()!, { key: 'Escape' })],
      ['the Cancel button', () => fireEvent.click(cancelButton())],
    ]

    it.each(cancels)('%s: declining keeps the editor and its draft', async (_, cancel) => {
      await openDraft()
      await cancel()
      await sleep(30)
      expect(confirmSpy).toHaveBeenCalledTimes(1)
      expect(confirmSpy).toHaveBeenCalledWith('Discard unsaved changes to the description?')
      expect(ta()?.value).toBe('my message')
    })

    it.each(cancels)('%s: accepting closes the editor', async (_, cancel) => {
      confirmSpy.mockReturnValue(true as never)
      await openDraft()
      await cancel()
      await waitFor(() => ta() === null)
      expect(confirmSpy).toHaveBeenCalledTimes(1)
    })

    it.each(cancels)('%s: an untouched draft closes without asking', async (_, cancel) => {
      await openDraft('')
      await cancel()
      await waitFor(() => ta() === null)
      expect(confirmSpy).not.toHaveBeenCalled()
    })
  })

  // The review-comment composer (Alt+click a diff line). Its text used to go
  // with no question on Escape, ×, j or a row click — found by the E2E fuzz.
  describe('review comment', () => {
    const TWO = 'diff --git a/x.ts b/x.ts\n--- a/x.ts\n+++ b/x.ts\n@@ -1,2 +1,2 @@\n-a\n-c\n+bee\n+dee\n'
    const bubble = () => qs('.annotation-bubble') as HTMLElement | null
    const ta = () => (bubble()?.querySelector('textarea') ?? null) as HTMLTextAreaElement | null
    const cancelButton = () => [...bubble()!.querySelectorAll('button')].find(b => b.textContent?.trim() === 'Cancel')!
    const line = (t: string) => [...document.querySelectorAll('.diff-line')].find(l => l.textContent?.includes(t))!
    async function openComposer(typed = 'half a thought') {
      const f = defaultFixtures()
      setFixtures({ diffs: { ...f.diffs, kwc: TWO }, files: { ...f.files, kwc: [mkFileChange({ path: 'x.ts' })] } })
      await mountApp()
      await waitFor(() => qs('.diff-line') !== null && line('bee') !== undefined)
      await fireEvent.click(line('bee'), { altKey: true })
      await waitFor(() => ta() !== null)
      if (typed !== '') await fireEvent.input(ta()!, { target: { value: typed } })
    }
    const exits: [string, () => Promise<unknown>][] = [
      ['j', () => press('j')],
      ['row click', () => fireEvent.click(row(1))],
      ['Escape in it', () => fireEvent.keyDown(ta()!, { key: 'Escape' })],
      ['Escape after focus left it', () => { (document.activeElement as HTMLElement | null)?.blur(); return press('Escape') }],
      ['the × button', () => fireEvent.click(bubble()!.querySelector('.close-btn')!)],
      ['the Cancel button', () => fireEvent.click(cancelButton())],
      ['a comment on another line', () => fireEvent.click(line('dee'), { altKey: true })],
    ]

    it.each(exits)('%s: declining keeps the comment and the selection', async (_, exit) => {
      await openComposer()
      await exit()
      await sleep(60)
      expect(confirmSpy).toHaveBeenCalledTimes(1)
      expect(confirmSpy).toHaveBeenCalledWith('Discard unsaved changes to the review comment?')
      expect(ta()?.value).toBe('half a thought')
      expect(selectedEntry()).toBe('0')
    })

    it.each(exits)('%s: an empty composer goes without asking', async (_, exit) => {
      await openComposer('')
      await exit()
      await sleep(60)
      expect(confirmSpy).not.toHaveBeenCalled()
    })

    // Its own Escape works only while it has focus. After a click on a row or
    // the diff, Escape reached nothing and the composer stayed until × or Cancel.
    it('Escape after focus has left it closes the composer, and not the drawer beneath', async () => {
      await openComposer('')
      ;(document.activeElement as HTMLElement | null)?.blur()
      await press('4')
      await waitFor(() => qs('.oplog-content') !== null)
      await press('Escape')
      await waitFor(() => bubble() === null)
      expect(qs('.oplog-content')).not.toBeNull() // one Escape, one layer
      await press('Escape')
      await waitFor(() => qs('.oplog-content') === null)
    })

    it('accepting j moves on and drops the comment', async () => {
      confirmSpy.mockReturnValue(true as never)
      await openComposer()
      await press('j')
      await waitFor(() => selectedEntry() === '1')
      await waitFor(() => ta() === null) // once revision 1's diff replaces the panel
      // and the next opening starts clean: nothing left registered as dirty
      confirmSpy.mockClear()
      await fireEvent.click(row(0))
      await waitFor(() => selectedEntry() === '0')
      expect(confirmSpy).not.toHaveBeenCalled()
    })

    it('saving it asks nothing', async () => {
      await openComposer()
      await fireEvent.keyDown(ta()!, { key: 'Enter', ctrlKey: true })
      await waitFor(() => ta() === null)
      await fireEvent.click(row(1))
      await waitFor(() => selectedEntry() === '1')
      expect(confirmSpy).not.toHaveBeenCalled()
    })
  })

  // Squash, split and Edit parents keep the diff on their source while the
  // cursor sits elsewhere. Ending one moves the diff to the cursor, which
  // unmounts the source's review comment and file editors. Enter (the refresh
  // after the squash, split or rebase) and Escape (with no diff-panel layer
  // open to close first) did that without asking, and Edit config from the
  // palette cancelled the mode outright, leaving the next refresh to do it.
  describe('leaving squash, split or Edit parents', () => {
    const TWO = 'diff --git a/x.ts b/x.ts\n--- a/x.ts\n+++ b/x.ts\n@@ -1,2 +1,2 @@\n-a\n-c\n+bee\n+dee\n'
    const ta = () => qs('.annotation-bubble textarea') as HTMLTextAreaElement | null
    const line = (t: string) => [...document.querySelectorAll('.diff-line')].find(l => l.textContent?.includes(t))
    const modeBadge = () => qs('.mode-badge')
    const writes = () => calls.filter(c => ['squash', 'split', 'rebase'].includes(c.method)).map(c => c.method)
    async function mountWithDiff() {
      const f = defaultFixtures()
      setFixtures({ diffs: { ...f.diffs, kwc: TWO }, files: { ...f.files, kwc: [mkFileChange({ path: 'x.ts' }), mkFileChange({ path: 'y.ts' })] } })
      await mountApp()
      await waitFor(() => line('bee') !== undefined)
    }
    async function enterMode(key: string) {
      await press(key)
      await waitFor(() => modeBadge() !== null)
      await waitFor(() => line('bee') !== undefined)
    }
    // A comment typed on the source's diff, then focus leaves it (a click
    // elsewhere), so Enter reaches the mode.
    async function typeComment() {
      await fireEvent.click(line('bee')!, { altKey: true })
      await waitFor(() => ta() !== null)
      await fireEvent.input(ta()!, { target: { value: 'half a thought' } })
      ;(document.activeElement as HTMLElement | null)?.blur()
    }
    // Each mode set up so that Enter runs it with the cursor off the source.
    const modes: [string, () => Promise<unknown>, string][] = [
      ['squash into the parent', () => enterMode('S'), 'squash'],
      ['split after a click on another row', async () => {
        await enterMode('s')
        await fireEvent.click(document.querySelectorAll('.file-select-row')[0]) // keep one file
        await fireEvent.click(row(1))
      }, 'split'],
      ['Edit parents with a parent added', async () => {
        await enterMode('M')
        await press('j'); await press('j'); await press(' ')
      }, 'rebase'],
    ]

    it.each(modes)('%s: Enter asks first; declining runs nothing and keeps the comment and the mode', async (_, setup) => {
      await mountWithDiff()
      await setup()
      await typeComment()
      await press('Enter')
      await sleep(100)
      expect(confirmSpy).toHaveBeenCalledTimes(1)
      expect(confirmSpy).toHaveBeenCalledWith('Discard unsaved changes to the review comment?')
      expect(writes()).toEqual([])
      expect(ta()?.value).toBe('half a thought')
      expect(modeBadge()).not.toBeNull()
    })

    it.each(modes)('%s: accepting runs it, then the diff follows the cursor', async (_, setup, method) => {
      confirmSpy.mockReturnValue(true as never)
      await mountWithDiff()
      await setup()
      await typeComment()
      await press('Enter')
      await waitFor(() => writes().length === 1)
      expect(writes()).toEqual([method])
      await waitFor(() => ta() === null)
      expect(confirmSpy).toHaveBeenCalledTimes(1)
    })

    // Control: the split keeps its change, and the cursor stayed on it, so the
    // diff doesn't move and there is nothing to ask about.
    it('split with the cursor still on its source asks nothing and keeps the comment', async () => {
      await mountWithDiff()
      await enterMode('s')
      await fireEvent.click(document.querySelectorAll('.file-select-row')[0])
      await typeComment()
      await press('Enter')
      await waitFor(() => writes().length === 1)
      await sleep(100)
      expect(confirmSpy).not.toHaveBeenCalled()
      expect(ta()?.value).toBe('half a thought')
    })

    it('Escape from squash with a changed file editor asks first; declining keeps both', async () => {
      await openEditor()
      ;(document.activeElement as HTMLElement | null)?.blur()
      const el = cm()
      await press('S')
      await waitFor(() => modeBadge() !== null)
      await press('Escape')
      await sleep(100)
      expect(confirmSpy).toHaveBeenCalledTimes(1)
      expect(confirmSpy).toHaveBeenCalledWith('Discard unsaved changes to x.ts?')
      expect(cm()).toBe(el)
      expect(text()).toBe('MINE')
      expect(modeBadge()).not.toBeNull()

      confirmSpy.mockReturnValue(true as never)
      await press('Escape')
      await waitFor(() => modeBadge() === null)
      await waitFor(() => cm() === null) // the diff went back to the cursor
      expect(selectedEntry()).toBe('1')
    })

    it('Edit config from the palette leaves the squash and the comment in place', async () => {
      await mountWithDiff()
      await enterMode('S')
      await typeComment()
      await fireEvent.keyDown(document.body, { key: 'k', metaKey: true })
      await waitFor(() => qs('.palette') !== null)
      const input = qs('.palette-input') as HTMLInputElement
      input.value = 'Edit config (JSON)'
      await fireEvent.input(input)
      await waitFor(() => qs('.palette-item') !== null)
      await fireEvent.keyDown(input, { key: 'Enter' })
      await waitFor(() => qs('.config-modal') !== null)
      expect(modeBadge()).not.toBeNull()
      expect(ta()?.value).toBe('half a thought')
      expect(confirmSpy).not.toHaveBeenCalled()
    })
  })

  // Squash, split and Edit parents keep the diff on their source while the
  // cursor moves. Two ways left the diff off that rule: the palette's "Jump to
  // working copy (@)" (the palette works inside a mode) moved the diff to @
  // while the mode went on, so its execute read rename sources from the wrong
  // diff; and a squash `/` destination equal to the source ended the mode with
  // the diff still on the source and the cursor elsewhere.
  describe('the diff in squash, split or Edit parents', () => {
    const SRC = 'diff --git a/x.ts b/x.ts\n--- a/x.ts\n+++ b/x.ts\n@@ -1,2 +1,2 @@\n-a\n-c\n+bee\n+dee\n'
    const WC = 'diff --git a/w.ts b/w.ts\n--- a/w.ts\n+++ b/w.ts\n@@ -1 +1 @@\n-a\n+wcline\n'
    const TRUNK = 'diff --git a/t.ts b/t.ts\n--- a/t.ts\n+++ b/t.ts\n@@ -1 +1 @@\n-a\n+trunkline\n'
    const ta = () => qs('.annotation-bubble textarea') as HTMLTextAreaElement | null
    const line = (t: string) => [...document.querySelectorAll('.diff-line')].find(l => l.textContent?.includes(t))
    const modeBadge = () => qs('.mode-badge')
    const writes = () => calls.filter(c => ['squash', 'split', 'rebase'].includes(c.method)).map(c => c.method)
    /** The mode entered on `mid` (entry 1, not @), the diff on it. */
    async function enterModeOnMid(key: string) {
      const f = defaultFixtures()
      setFixtures({
        diffs: { ...f.diffs, kwc: WC, kmid: SRC, ktrunk: TRUNK },
        files: { ...f.files, kwc: [mkFileChange({ path: 'w.ts' })], kmid: [mkFileChange({ path: 'x.ts' }), mkFileChange({ path: 'y.ts' })] },
      })
      await mountApp()
      await waitFor(() => line('wcline') !== undefined)
      await press('j')
      await waitFor(() => line('bee') !== undefined)
      await press(key)
      await waitFor(() => modeBadge() !== null)
    }
    async function typeComment() {
      await fireEvent.click(line('bee')!, { altKey: true })
      await waitFor(() => ta() !== null)
      await fireEvent.input(ta()!, { target: { value: 'half a thought' } })
      ;(document.activeElement as HTMLElement | null)?.blur()
    }
    async function jumpToWorkingCopy() {
      await fireEvent.keyDown(document.body, { key: 'k', metaKey: true })
      await waitFor(() => qs('.palette') !== null)
      const input = qs('.palette-input') as HTMLInputElement
      input.value = 'Jump to working copy'
      await fireEvent.input(input)
      await waitFor(() => qs('.palette-item') !== null)
      await fireEvent.keyDown(input, { key: 'Enter' })
      await waitFor(() => qs('.palette') === null)
    }
    const frozen: [string, string][] = [['squash', 'S'], ['split', 's'], ['Edit parents', 'M']]

    it.each(frozen)('%s: the palette jump to @ moves the cursor and leaves the diff on the source', async (_, key) => {
      await enterModeOnMid(key)
      await jumpToWorkingCopy()
      await waitFor(() => selectedEntry() === '0')
      await sleep(150)
      expect(line('bee')).toBeDefined()
      expect(line('wcline')).toBeUndefined()
      expect(modeBadge()).not.toBeNull()
    })

    it.each(frozen)('%s: with a comment typed, the palette jump asks nothing and keeps it', async (_, key) => {
      await enterModeOnMid(key)
      await typeComment()
      await jumpToWorkingCopy()
      await waitFor(() => selectedEntry() === '0')
      await sleep(100)
      expect(confirmSpy).not.toHaveBeenCalled()
      expect(ta()?.value).toBe('half a thought')
      expect(modeBadge()).not.toBeNull()
    })

    // The header above the diff named the CURSOR's row (change id, bookmarks,
    // buttons) over the source's diff and description, so in squash its
    // Describe opened the destination's description and saved it there.
    it.each(frozen)('%s: the diff header names the source, not the cursor, and starts nothing', async (_, key) => {
      await enterModeOnMid(key)
      await jumpToWorkingCopy()
      await waitFor(() => selectedEntry() === '0')
      await sleep(100)
      expect(qs('.detail-change-id')?.textContent).toBe('cmid')
      expect(qs('.detail-description-inline')?.textContent).toBe('feature work')
      expect((qs('.describe-btn') as HTMLButtonElement).disabled).toBe(true)
      expect((qs('.edit-parents-btn') as HTMLButtonElement).disabled).toBe(true)
    })

    /** A dirty description draft typed on @, then left there. */
    async function draftOnWorkingCopy(text: string) {
      const f = defaultFixtures()
      setFixtures({
        diffs: { ...f.diffs, kwc: WC, kmid: SRC, ktrunk: TRUNK },
        files: { ...f.files, kwc: [mkFileChange({ path: 'w.ts' })], kmid: [mkFileChange({ path: 'x.ts' }), mkFileChange({ path: 'y.ts' })] },
      })
      await mountApp()
      await waitFor(() => line('wcline') !== undefined)
      await press('e')
      await waitFor(() => qs('.desc-editor textarea') !== null)
      const ed = qs('.desc-editor textarea') as HTMLTextAreaElement
      ed.value = text
      await fireEvent.input(ed)
      ed.blur()
    }

    // A dirty draft is kept, hidden, when the cursor leaves its revision, and
    // showed again when the cursor came back to it. In a frozen mode the
    // cursor comes back while the header names the source, so the draft for
    // the destination showed under the source's change id, and saving it
    // described the destination.
    it.each(frozen)('%s: a draft left on the destination does not show over the source', async (_, key) => {
      await draftOnWorkingCopy('DRAFT FOR WC')
      await fireEvent.click(qs('.graph-row.node-row[data-entry="1"]')!)
      await waitFor(() => line('bee') !== undefined)
      expect(qs('.desc-editor')).toBeNull()
      await press(key)
      await waitFor(() => modeBadge() !== null)
      await jumpToWorkingCopy()
      await waitFor(() => selectedEntry() === '0')
      await sleep(100)
      expect(qs('.detail-change-id')?.textContent).toBe('cmid')
      expect(qs('.desc-editor')).toBeNull()
    })

    it('rebase: the header follows the cursor with the diff, and starts nothing either', async () => {
      await enterModeOnMid('R')
      await jumpToWorkingCopy()
      await waitFor(() => line('wcline') !== undefined)
      expect(qs('.detail-change-id')?.textContent).toBe('cwc')
      expect((qs('.describe-btn') as HTMLButtonElement).disabled).toBe(true)
      await press('Escape')
      await waitFor(() => modeBadge() === null)
      expect((qs('.describe-btn') as HTMLButtonElement).disabled).toBe(false)
    })

    // Control: in rebase the diff follows the cursor (it previews the
    // destination), and so does the jump.
    it('rebase: the palette jump to @ moves the diff with the cursor', async () => {
      await enterModeOnMid('R')
      await jumpToWorkingCopy()
      await waitFor(() => line('wcline') !== undefined)
      expect(selectedEntry()).toBe('0')
      expect(modeBadge()).not.toBeNull()
    })

    async function squashIntoItself() {
      await waitFor(() => selectedEntry() === '2') // squash put the cursor on mid's parent
      await press('/')
      const picker = () => qs('.bm-set-input') as HTMLInputElement | null
      await waitFor(() => picker() !== null && document.activeElement === picker())
      picker()!.value = 'cmid'
      await fireEvent.input(picker()!)
      await fireEvent.keyDown(picker()!, { key: 'Enter' })
    }

    it('squash into a typed destination that is its source ends the mode with the diff on the cursor', async () => {
      await enterModeOnMid('S')
      await squashIntoItself()
      await waitFor(() => modeBadge() === null)
      expect(qs('.message-bar.kind-warning')?.textContent).toContain('Cannot squash into source revision')
      await waitFor(() => line('trunkline') !== undefined)
      expect(line('bee')).toBeUndefined()
      expect(selectedEntry()).toBe('2')
      expect(writes()).toEqual([])
    })

    it('squash into a typed destination that is its source asks about a typed comment; declining keeps both', async () => {
      await enterModeOnMid('S')
      await typeComment()
      await squashIntoItself()
      await sleep(100)
      expect(confirmSpy).toHaveBeenCalledTimes(1)
      expect(confirmSpy).toHaveBeenCalledWith('Discard unsaved changes to the review comment?')
      expect(qs('.message-bar.kind-warning')?.textContent).toContain('Cannot squash into source revision')
      expect(modeBadge()).not.toBeNull()
      expect(ta()?.value).toBe('half a thought')
      expect(writes()).toEqual([])
    })
  })

  // A `/` destination is a revset, so the source has more names than the one
  // the self-destination guard matched as text: a change_id prefix, its
  // commit_id, a bookmark on it, `@` for the working copy. jj takes a squash
  // into its own source as a no-op ("Nothing changed.", exit 0), and lightjj
  // reported "Squashed X into X". The guard now compares what the text names.
  describe('a typed destination that names the source another way', () => {
    const sleep = (ms: number) => new Promise(r => setTimeout(r, ms))
    const modeBadge = () => qs('.mode-badge')
    const writes = () => calls.filter(c => ['squash', 'rebase'].includes(c.method))
    const picker = () => qs('.bm-set-input') as HTMLInputElement | null
    const f = defaultFixtures()
    const [wc, mid, trunk] = f.revisions
    // The repo's revset resolution: every spelling below names one revision.
    const NAMES: Record<string, LogEntry> = {
      cmi: mid, cmid0000: mid, kmid: mid, km: mid, '"feat"': mid, '@': wc, cw: wc, ctr: trunk,
      // mid's 12-character commit id, which a same-named tag on trunk shadows
      // when it is resolved bare; the backend pins it, so the action means mid.
      'exactly(commit_id(c0ffee000012), 1)': mid, c0ffee000012: trunk,
    }
    function resolveLike(revset: string | undefined): Promise<LogEntry[]> {
      if (revset === undefined) return Promise.resolve(f.revisions)
      if (revset in NAMES) return Promise.resolve([NAMES[revset]])
      return Promise.reject(new Error(`Revision \`${revset}\` doesn't exist`))
    }
    async function typeDest(text: string) {
      await press('/')
      await waitFor(() => picker() !== null && document.activeElement === picker())
      picker()!.value = text
      await fireEvent.input(picker()!)
      await fireEvent.keyDown(picker()!, { key: 'Enter' })
    }
    const diffOf = (text: string) => `diff --git a/${text}.ts b/${text}.ts\n--- a/${text}.ts\n+++ b/${text}.ts\n@@ -1 +1 @@\n-a\n+${text}line\n`
    const line = (t: string) => [...document.querySelectorAll('.diff-line')].find(l => l.textContent?.includes(t))
    /** The mode entered on @ (entry 0) or mid (entry 1), the diff on it. */
    async function enterOn(entry: '0' | '1', key: string) {
      setFixtures({
        diffs: { ...f.diffs, kwc: diffOf('wc'), kmid: diffOf('mid') },
        files: { ...f.files, kwc: [mkFileChange({ path: 'wc.ts' })], kmid: [mkFileChange({ path: 'mid.ts' })] },
      })
      setLogHandler(resolveLike)
      await mountApp()
      await waitFor(() => line('wcline') !== undefined)
      if (entry === '1') {
        await press('j')
        await waitFor(() => line('midline') !== undefined)
      }
      await press(key)
      await waitFor(() => modeBadge() !== null)
    }

    // cmid0000 stands in for the full change id (the log shows a short form).
    it.each(['cmi', 'cmid0000', 'kmid', 'km', '"feat"'])('squash into %s ends the mode like the exact id, and runs nothing', async (text) => {
      await enterOn('1', 'S')
      await typeDest(text)
      await waitFor(() => modeBadge() === null)
      expect(qs('.message-bar.kind-warning')?.textContent).toContain('Cannot squash into source revision')
      await sleep(30)
      expect(writes()).toEqual([])
      expect(qs('.message-bar.kind-success')).toBeNull()
    })

    it('a 12-character id is looked up as the id, as the action will send it — not as a same-named tag', async () => {
      await enterOn('1', 'S')
      await typeDest('c0ffee000012')
      await waitFor(() => modeBadge() === null)
      expect(qs('.message-bar.kind-warning')?.textContent).toContain('Cannot squash into source revision')
      await sleep(30)
      expect(writes()).toEqual([])
    })

    it('squash of the working copy into `@` ends the mode and runs nothing', async () => {
      await enterOn('0', 'S')
      await typeDest('@')
      await waitFor(() => modeBadge() === null)
      expect(qs('.message-bar.kind-warning')?.textContent).toContain('Cannot squash into source revision')
      expect(writes()).toEqual([])
    })

    it('squash into a typed destination that names another revision still squashes, by the typed text', async () => {
      await enterOn('1', 'S')
      await typeDest('ctr')
      await waitFor(() => writes().length === 1)
      expect(writes()[0].args.slice(0, 2)).toEqual([['cmid'], 'ctr'])
    })

    // jj, not the lookup, reports a destination that names nothing.
    it('squash into text that resolves to nothing still goes to jj, which reports it', async () => {
      await enterOn('1', 'S')
      await typeDest('nosuch')
      await waitFor(() => writes().length === 1)
      expect(writes()[0].args.slice(0, 2)).toEqual([['cmid'], 'nosuch'])
    })

    it('Escape while the destination is being looked up leaves the mode, and nothing runs', async () => {
      await enterOn('1', 'S')
      let land!: () => void
      setLogHandler((revset) => revset === 'ctr'
        ? new Promise(r => { land = () => r([trunk]) })
        : resolveLike(revset))
      await typeDest('ctr')
      await waitFor(() => land !== undefined)
      await press('Escape')
      await waitFor(() => modeBadge() === null)
      land()
      await sleep(30)
      expect(writes()).toEqual([])
    })

    /** Enters squash or rebase on mid, holds the lookup of `ctr`, and types it. */
    async function typeHeld(key: string) {
      await enterOn('1', key)
      let land!: () => void
      setLogHandler((revset) => revset === 'ctr'
        ? new Promise(r => { land = () => r([trunk]) })
        : resolveLike(revset))
      await typeDest('ctr')
      await waitFor(() => land !== undefined)
      return () => land()
    }

    // The {#key} tab remount destroys App, not its suspended execute: once the
    // lookup lands, an unpinned request would go to whichever tab is active.
    it.each([['squash', 'S'], ['rebase', 'R']])('%s: a tab switch while the destination is looked up runs nothing', async (_, key) => {
      const land = await typeHeld(key)
      cleanup()
      land()
      await sleep(30)
      expect(writes()).toEqual([])
    })

    // The same, with the remount's `destroyed` stop taken out of the way: the
    // active tab moves while App stays mounted, so only bindTab keeps the write
    // in the tab where Enter was pressed. Without it the write follows the
    // active tab — one repo's revisions squashed or rebased in another's.
    // The lookup is sent before execute's first await, so it can't reach
    // another tab with or without bindTab: its check is only a precondition.
    it.each([['squash', 'S'], ['rebase', 'R']])('%s: the write goes to the tab where Enter was pressed, though the tab changes while the destination is looked up', async (method, key) => {
      const land = await typeHeld(key)
      const lookup = calls.find(c => c.method === 'log' && c.args[0] === 'ctr')
      expect(lookup?.base).toBe('/tab/0')
      setActiveBase('/tab/1')
      try {
        land()
        await waitFor(() => writes().length === 1)
      } finally {
        setActiveBase('/tab/0')
      }
      expect(writes()[0]).toMatchObject({ method, base: '/tab/0' })
      expect(writes()[0].args.slice(0, 2)).toEqual([['cmid'], 'ctr'])
    })

    // The lookup holds the mutation lock: an Enter on the cursor row meanwhile
    // ran a squash there and dropped the typed destination. Squash's cursor
    // starts on mid's parent, so one k puts it on the source itself, two on @.
    it.each([['squash', 'S', 1], ['squash', 'S', 2], ['rebase', 'R', 1]])('%s (%s, then k ×%i): Enter while the destination is looked up runs nothing in its place', async (method, key, ks) => {
      const land = await typeHeld(key as string)
      for (let i = 0; i < (ks as number); i++) await press('k')
      await press('Enter')
      await sleep(30)
      expect(writes()).toEqual([])
      expect(qs('.message-bar.kind-warning')?.textContent).toContain('Operation in progress')
      land()
      await waitFor(() => writes().length === 1)
      expect(writes()[0].method).toBe(method)
      expect(writes()[0].args.slice(0, 2)).toEqual([['cmid'], 'ctr'])
    })

    // jj refuses -r/-s onto a source, but takes -b and --insert-after/before
    // onto one as a no-op and exits 0: "Rebased X after X".
    it.each([['onto', ''], ['after', 'a']])('rebase %s a prefix of its source warns, stays in the mode and runs nothing', async (_, targetKey) => {
      await enterOn('1', 'R')
      if (targetKey) await press(targetKey)
      await typeDest('cmi')
      await waitFor(() => qs('.message-bar.kind-warning') !== null)
      expect(qs('.message-bar.kind-warning')?.textContent).toContain('Cannot rebase onto source revision')
      expect(modeBadge()?.textContent).toBe('rebase')
      await sleep(30)
      expect(writes()).toEqual([])
    })

    it('rebase onto a typed destination that names another revision still rebases', async () => {
      await enterOn('1', 'R')
      await typeDest('ctr')
      await waitFor(() => writes().length === 1)
      expect(writes()[0].args.slice(0, 2)).toEqual([['cmid'], 'ctr'])
    })

    // A picked bookmark goes as the bookmark, not its name: jj resolves a
    // symbol tag first, so `"feat"` would mean a tag named feat if there is
    // one. The message names the bookmark.
    it('rebase onto a picked bookmark sends the bookmark revset and names it', async () => {
      const dest = 'exactly(bookmarks(exact:"feat"), 1)'
      setFixtures({ bookmarks: [{ name: 'feat', conflict: false, synced: false, commit_id: 'ktr' }] })
      setLogHandler(async (revset) => revset === dest ? [trunk] : resolveLike(revset))
      await mountApp()
      await press('j')
      await waitFor(() => selectedEntry() === '1')
      await press('R')
      await waitFor(() => modeBadge() !== null)
      await press('/')
      await waitFor(() => picker() !== null && document.querySelectorAll('.bm-set-suggestion').length === 1)
      picker()!.value = 'feat'
      await fireEvent.input(picker()!)
      await fireEvent.keyDown(picker()!, { key: 'Enter' })
      await waitFor(() => writes().length === 1)
      expect(writes()[0].args.slice(0, 2)).toEqual([['cmid'], dest])
      await waitFor(() => qs('.message-text')?.textContent?.includes('Rebased cmid onto feat') === true)
    })
  })

  // The divergence panel takes the diff's place, so opening it unmounts every
  // editor there. All three ways in used to drop a dirty editor without asking.
  describe('opening the divergence panel', () => {
    const panel = () => qs('.divergence-panel')
    /** Editor open on a divergent working copy: rows 0 (kwc, @) and 1 (kwc2). */
    async function openDivergentEditor(dirty = true) {
      const f = defaultFixtures()
      setFixtures({
        revisions: [
          mkRevision({ change_id: 'cwc', commit_id: 'kwc', is_working_copy: true, divergent: true, parent_ids: ['kmid'] }),
          mkRevision({ change_id: 'cwc', commit_id: 'kwc2', divergent: true, parent_ids: ['kmid'] }),
          f.revisions[1], f.revisions[2]],
        diffs: { ...f.diffs, kwc: DIFF }, files: { ...f.files, kwc: [mkFileChange({ path: 'x.ts' })] },
      })
      render(App)
      await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === 4)
      await waitFor(() => [...document.querySelectorAll('.diff-file button')].some(b => b.textContent?.trim() === 'Edit'))
      await fireEvent.click([...document.querySelectorAll('.diff-file button')].find(b => b.textContent?.trim() === 'Edit')!)
      await waitFor(() => cm() !== null)
      if (dirty) EditorView.findFromDOM(cm()!)!.dispatch({ changes: { from: 0, insert: 'MINE' } })
    }
    const ways: [string, () => Promise<unknown>][] = [
      ['row context menu → Resolve divergence', async () => {
        await fireEvent.contextMenu(row(0))
        await waitFor(() => qs('.ctx-item') !== null)
        await fireEvent.click([...document.querySelectorAll('.ctx-item')].find(b => b.textContent?.includes('Resolve divergence'))!)
      }],
      ['the graph badge', () => fireEvent.click(row(0).querySelector('.alert-badge-click')!)],
      ['the header button', () => fireEvent.click(qs('button[title="Resolve divergent commit"]')!)],
    ]

    it.each(ways)('%s: declining keeps the editor, its text and the diff', async (_, open) => {
      await openDivergentEditor()
      const el = cm()
      await open()
      await sleep(60)
      expect(confirmSpy).toHaveBeenCalledTimes(1)
      expect(confirmSpy).toHaveBeenCalledWith('Discard unsaved changes to x.ts?')
      expect(panel()).toBeNull()
      expect(cm()).toBe(el)
      expect(text()).toBe('MINE')
      expect(selectedEntry()).toBe('0')
    })

    it.each(ways)('%s: accepting opens the panel, asking once', async (_, open) => {
      confirmSpy.mockReturnValue(true as never)
      await openDivergentEditor()
      await open()
      await waitFor(() => panel() !== null)
      expect(cm()).toBeNull()
      expect(confirmSpy).toHaveBeenCalledTimes(1)
    })

    it.each(ways)('%s: an untouched editor opens the panel without asking', async (_, open) => {
      await openDivergentEditor(false)
      await open()
      await waitFor(() => panel() !== null)
      expect(confirmSpy).not.toHaveBeenCalled()
    })

    // The review-comment composer is a 'selection' buffer too, so the same
    // guard covers it; this pins that.
    it.each(ways)('%s: a typed review comment is asked about too', async (_, open) => {
      const TWO = 'diff --git a/x.ts b/x.ts\n--- a/x.ts\n+++ b/x.ts\n@@ -1,2 +1,2 @@\n-a\n-c\n+bee\n+dee\n'
      const f = defaultFixtures()
      setFixtures({
        revisions: [
          mkRevision({ change_id: 'cwc', commit_id: 'kwc', is_working_copy: true, divergent: true, parent_ids: ['kmid'] }),
          mkRevision({ change_id: 'cwc', commit_id: 'kwc2', divergent: true, parent_ids: ['kmid'] }),
          f.revisions[1], f.revisions[2]],
        diffs: { ...f.diffs, kwc: TWO }, files: { ...f.files, kwc: [mkFileChange({ path: 'x.ts' })] },
      })
      render(App)
      const line = (t: string) => [...document.querySelectorAll('.diff-line')].find(l => l.textContent?.includes(t))
      await waitFor(() => line('bee') !== undefined)
      await fireEvent.click(line('bee')!, { altKey: true })
      const ta = () => qs('.annotation-bubble textarea') as HTMLTextAreaElement | null
      await waitFor(() => ta() !== null)
      await fireEvent.input(ta()!, { target: { value: 'half a thought' } })
      await open()
      await sleep(60)
      expect(confirmSpy).toHaveBeenCalledTimes(1)
      expect(confirmSpy).toHaveBeenCalledWith('Discard unsaved changes to the review comment?')
      expect(panel()).toBeNull()
      expect(ta()?.value).toBe('half a thought')
    })

    // The badge selects its row first; a declined selection stops it there
    // rather than asking a second time.
    it("another row's badge: declining asks once and keeps everything", async () => {
      await openDivergentEditor()
      const el = cm()
      await fireEvent.click(row(1).querySelector('.alert-badge-click')!)
      await sleep(60)
      expect(confirmSpy).toHaveBeenCalledTimes(1)
      expect(panel()).toBeNull()
      expect(cm()).toBe(el)
      expect(selectedEntry()).toBe('0')
    })
  })

  it('a saved editor does not prompt afterwards', async () => {
    await openEditor()
    await fireEvent.click([...document.querySelectorAll('.diff-file button')].find(b => b.textContent?.trim() === 'Save')!)
    await waitFor(() => cm() === null)
    await fireEvent.click(row(1))
    await waitFor(() => selectedEntry() === '1')
    expect(confirmSpy).not.toHaveBeenCalled()
  })
})

describe('App revset input', () => {
  const sleep = (ms: number) => new Promise(r => setTimeout(r, ms))
  const input = () => qs('.revset-input') as HTMLInputElement
  const logArgs = () => calls.filter(c => c.method === 'log').map(c => c.args[0])

  it('a background refresh never submits a half-typed revset', async () => {
    await mountApp()
    input().focus()
    input().value = 'mine() &'
    await fireEvent.input(input())
    triggerStale('op-bg')
    await waitFor(() => logArgs().length === 2)
    await sleep(30)
    expect(logArgs()).toEqual([undefined, undefined])
    expect(input().value).toBe('mine() &')
    await fireEvent.keyDown(input(), { key: 'Enter' })
    await waitFor(() => logArgs().length === 3)
    expect(logArgs()[2]).toBe('mine() &')
  })

  it('a background refresh does not take focus from an empty commit message', async () => {
    await mountApp()
    await press('c')
    await waitFor(() => qs('.desc-editor textarea') !== null)
    await sleep(50)
    const ta = qs('.desc-editor textarea')
    expect(document.activeElement).toBe(ta)
    triggerStale('op-bg2')
    await waitFor(() => logArgs().length === 2)
    await sleep(30)
    expect(document.activeElement).toBe(ta)
  })

  // A reload in flight when `/` opens the rebase destination picker: the
  // picker's input is empty when the log lands, and blurring it sent the next
  // keys to the mode (`a` flipped it to insert-after, Enter rebased onto the
  // cursor row instead of the destination being typed).
  it('a reload that lands after `/` opened the destination picker leaves focus in it', async () => {
    await mountApp()
    let land!: () => void
    setLogHandler(() => new Promise(r => { land = () => r(defaultFixtures().revisions) }))
    triggerStale('op-bg3')
    await waitFor(() => logArgs().length === 2)
    await press('R')
    await waitFor(() => qs('.statusbar.rebase-active') !== null)
    await press('/')
    const picker = () => qs('.bm-set-input') as HTMLInputElement | null
    await waitFor(() => picker() !== null && document.activeElement === picker())
    land()
    await sleep(30)
    expect(document.activeElement).toBe(picker())
    await fireEvent.keyDown(picker()!, { key: 'Escape' })
    await waitFor(() => picker() === null)
    expect(qs('.statusbar.rebase-active')).not.toBeNull()
    expect(calls.some(c => c.method === 'rebase')).toBe(false)
  })

  // The press (`e`) comes BEFORE the reload starts, and the editor takes focus
  // only once the description arrives, while the reload is out. No press falls
  // inside the reload, yet the focus is the user's: blurring the empty
  // textarea turned what they typed next into single-key shortcuts.
  it('a reload keeps focus that a key pressed before it moved while it was out', async () => {
    await mountApp()
    let giveDesc!: () => void
    setApiHandler('description', () => new Promise(r => { giveDesc = () => r({ description: '' }) }))
    await press('e')
    await waitFor(() => giveDesc !== undefined)
    let land!: () => void
    setLogHandler(() => new Promise(r => { land = () => r(defaultFixtures().revisions) }))
    triggerStale('op-bg4')
    await waitFor(() => land !== undefined)
    giveDesc()
    const ta = () => qs('.desc-editor textarea')
    await waitFor(() => ta() !== null && document.activeElement === ta())
    // focusDescEditor's rAF focus runs first: landing before it, its late
    // .focus() would undo a wrong blur and the test would pass on main.
    await waitForFrame()
    land()
    await sleep(30)
    expect(document.activeElement).toBe(ta())
  })

  // What the blur is for: a re-render that leaves focus on an input (the
  // revset input after a mutation, 3bb369b) silently swallows every shortcut.
  // Stand-in for such a render: the input takes focus synchronously while
  // Svelte removes the dropped third row, inside the reload's own flush.
  it('a reload still drops focus that its own render moved onto an empty input', async () => {
    await mountApp()
    const [a, b] = defaultFixtures().revisions
    setLogHandler(() => Promise.resolve([a, b]))
    const rows = () => document.querySelectorAll('.graph-row.node-row').length
    const remove = Element.prototype.remove
    let focused = false
    const spy = vi.spyOn(Element.prototype, 'remove').mockImplementation(function (this: Element) {
      const wasRow = this.matches('.graph-row.node-row') || this.querySelector('.graph-row.node-row') !== null
      remove.call(this)
      if (wasRow && !focused) {
        focused = true
        input().focus()
      }
    })
    try {
      triggerStale('op-bg5')
      await waitFor(() => rows() === 2)
      await sleep(30)
    } finally {
      spy.mockRestore()
    }
    expect(focused).toBe(true)
    expect(document.activeElement).not.toBe(input())
  })
})

describe('App jj version floor', () => {
  it.each([[true, 'jj 0.39.0 is not supported — lightjj needs jj 0.40 or newer'], [false, null]])('jj_too_old=%s', async (old, want) => {
    setFixtures({ info: mkInfo({ jj_version: 'jj 0.39.0', jj_too_old: old, min_jj_version: '0.40' }) })
    await mountApp()
    await new Promise(r => setTimeout(r, 30))
    expect(qs('.message-text')?.textContent?.trim() ?? null).toBe(want)
  })
})

describe('App revset completion', () => {
  it('names load on focus, a suggestion only edits the draft, Enter submits it', async () => {
    setFixtures({ revsetSymbols: { aliases: [{ name: 'mywork()', definition: 'mutable()' }], tags: [] } })
    await mountApp()
    expect(calls.some(c => c.method === 'revsetSymbols')).toBe(false)
    const input = qs('.revset-input') as HTMLInputElement
    input.focus()
    await waitFor(() => calls.some(c => c.method === 'revsetSymbols') && calls.some(c => c.method === 'bookmarks'))
    const logs = () => calls.filter(c => c.method === 'log')
    const before = logs().length
    input.value = 'mywo'
    input.setSelectionRange(4, 4)
    await fireEvent.input(input)
    await waitFor(() => qs('.rs-label')?.textContent === 'mywork()')
    await fireEvent.keyDown(input, { key: 'Tab' })
    await waitFor(() => input.value === 'mywork()')
    expect(logs()).toHaveLength(before)
    await fireEvent.keyDown(input, { key: 'Enter' })
    await waitFor(() => logs().at(-1)?.args[0] === 'mywork()')
  })
})

describe('App Create PR affordance', () => {
  const badge = { name: 'feat', remote: 'origin' }
  it.each([['a/b', true], ['', false]])('github_repo=%j → offered: %s', async (githubRepo, offered) => {
    const [wc, ...rest] = defaultFixtures().revisions
    setFixtures({ githubRepo, revisions: [{ ...wc, bookmarks: [{ name: 'feat' }], remote_bookmarks: [badge] } as LogEntry, ...rest] })
    await mountApp()
    await new Promise(r => setTimeout(r, 30))
    await fireEvent.keyDown(document.body, { key: 'k', metaKey: true })
    await waitFor(() => qs('.palette') !== null)
    const input = qs('.palette-input') as HTMLInputElement
    input.value = 'feat'
    await fireEvent.input(input)
    const labels = [...document.querySelectorAll('.palette-label')].map(l => l.textContent)
    expect(labels.some(l => l?.includes('Create PR for feat'))).toBe(offered)
  })

  // origin is the user's fork, upstream the repository PRs go to.
  const fork = { githubRepo: 'acme/widget', remotes: ['origin', 'upstream'], remoteRepos: { origin: 'me/widget' } }
  const bobs: PullRequest = { forge: 'github', bookmark: 'feat', url: 'https://github.com/acme/widget/pull/20', number: 20, is_draft: false, mine: false, author: 'bob' }
  const mine: PullRequest = { ...bobs, url: 'https://github.com/acme/widget/pull/5', number: 5, mine: true, author: 'me' }
  const featOn = (...on: string[]) => {
    const [wc, ...rest] = defaultFixtures().revisions
    return [{ ...wc, bookmarks: [{ name: 'feat' }], remote_bookmarks: on.map(remote => ({ name: 'feat', remote })) } as LogEntry, ...rest]
  }
  const menuItem = (text: string) =>
    [...document.querySelectorAll('.ctx-item')].find(b => b.textContent?.includes(text)) as HTMLElement | undefined

  it.each([
    [['origin'], 'https://github.com/me/widget/pull/new/feat'],
    [['origin', 'upstream'], 'https://github.com/acme/widget/compare/feat?expand=1'],
  ])('a branch on %j opens %s', async (on, url) => {
    setFixtures({ ...fork, revisions: featOn(...on) })
    const open = vi.spyOn(window, 'open').mockReturnValue(null)
    try {
      await mountApp()
      await waitFor(() => qs('.bookmark-badge') !== null)
      await waitFor(() => calls.some(c => c.method === 'remotes'))
      await new Promise(r => setTimeout(r, 30))
      await fireEvent.contextMenu(qs('.bookmark-badge')!)
      await waitFor(() => menuItem('Create PR') !== undefined)
      await fireEvent.click(menuItem('Create PR')!)
      expect(open).toHaveBeenCalledWith(url, '_blank', 'noopener')
    } finally {
      open.mockRestore()
    }
  })

  it('a colleague\'s PR from a same-named branch never takes your PR\'s badge', async () => {
    setFixtures({ ...fork, revisions: featOn('origin', 'upstream'), pullRequests: [mine, bobs] })
    await mountApp()
    await waitFor(() => qs('.pr-badge') !== null)
    expect(qs('.pr-badge .pr-number')!.textContent).toBe('#5')
  })

  it('a colleague\'s PR from upstream leaves Create PR on the same-named branch in your fork', async () => {
    setFixtures({ ...fork, revisions: featOn('origin'), pullRequests: [bobs] })
    await mountApp()
    await waitFor(() => qs('.pr-badge') !== null)
    await new Promise(r => setTimeout(r, 30))
    await fireEvent.contextMenu(qs('.pr-badge')!)
    await waitFor(() => menuItem('Create PR') !== undefined)
    expect(menuItem('Open PR #20 by bob')).toBeDefined()
  })
})

// One Escape closes exactly the topmost layer, wherever focus is. A layer's
// own focused handler that takes Escape marks it handled (preventDefault), and
// App's window router must then leave the layers beneath alone; a layer that
// has lost focus must still close.
describe('App Escape closes one layer', () => {
  const sleep = (ms: number) => new Promise(r => setTimeout(r, ms))
  const row = (i: number) => qs(`.graph-row.node-row[data-entry="${i}"]`)!
  const writes = () => calls.filter(c => ['describe', 'commit', 'bookmarkSet', 'rebase', 'squash', 'split', 'abandon'].includes(c.method))
  const escapeOnFocused = () => fireEvent.keyDown(document.activeElement ?? document.body, { key: 'Escape' })
  async function checkWorkingCopy() {
    await press(' ')
    await waitFor(() => qs('.graph-row[data-entry="0"].checked') !== null)
  }

  it('Escape on the focused divergence panel closes it and leaves the rebase beneath', async () => {
    await mountDivergent()
    await press('R')
    await waitFor(() => qs('.statusbar.rebase-active') !== null)
    await fireEvent.click(row(1).querySelector('.alert-badge-click')!)
    await waitFor(() => document.activeElement?.classList.contains('divergence-panel') === true)
    await escapeOnFocused()
    await waitFor(() => qs('.divergence-panel') === null)
    expect(qs('.statusbar.rebase-active')).not.toBeNull()
    await press('Escape')
    await waitFor(() => qs('.statusbar.rebase-active') === null)
    expect(writes()).toEqual([])
  })

  it('Escape on the focused oplog drawer closes it and keeps the checked revisions', async () => {
    await mountApp()
    await checkWorkingCopy()
    await press('4')
    await waitFor(() => qs('.oplog-content') !== null)
    ;(qs('.oplog-content') as HTMLElement).focus()
    await escapeOnFocused()
    await waitFor(() => qs('.oplog-panel') === null)
    expect(qs('.graph-row[data-entry="0"].checked')).not.toBeNull()
  })

  it('Escape in the revset input with no filter applied keeps the cursor, the checks and the log', async () => {
    await mountApp()
    await press('j')
    await waitFor(() => selectedEntry() === '1')
    await press(' ')
    await waitFor(() => qs('.graph-row[data-entry="1"].checked') !== null)
    const logs = calls.filter(c => c.method === 'log').length
    const input = qs('.revset-input') as HTMLInputElement
    input.focus()
    await fireEvent.input(input, { target: { value: 'mine(' } }) // a draft, never submitted
    await fireEvent.keyDown(input, { key: 'Escape' })
    await sleep(20)
    expect(input.value).toBe('')
    expect(selectedEntry()).toBe('1')
    expect(qs('.graph-row[data-entry="1"].checked')).not.toBeNull()
    expect(calls.filter(c => c.method === 'log').length).toBe(logs)
  })

  it('Escape closes the revset help popover and keeps the checked revisions', async () => {
    await mountApp()
    await checkWorkingCopy()
    await fireEvent.click(qs('.revset-help')!)
    await waitFor(() => qs('.revset-help-popover') !== null)
    await sleep(10) // the popover's listeners attach on the next macrotask
    await press('Escape')
    await waitFor(() => qs('.revset-help-popover') === null)
    expect(qs('.graph-row[data-entry="0"].checked')).not.toBeNull()
  })

  it('with the revset help open beneath the file-tree overlay, Escape closes the overlay first', async () => {
    await mountApp()
    await fireEvent.click(qs('.revset-help')!)
    await waitFor(() => qs('.revset-help-popover') !== null)
    await sleep(10)
    await waitFor(() => qs('.detail-change-id') !== null)
    await press('F')
    await waitFor(() => qs('.ft-root') !== null)
    await press('Escape')
    await waitFor(() => qs('.ft-root') === null)
    expect(qs('.revset-help-popover')).not.toBeNull() // one Escape, one layer
    await press('Escape')
    await waitFor(() => qs('.revset-help-popover') === null)
  })

  // The merge and doc views hide the filter bar. A popover left open there
  // used to keep its document listener, which took the Escape meant to leave
  // the view — and closed something nobody could see.
  async function openRevsetHelp() {
    await fireEvent.click(qs('.revset-help')!)
    await waitFor(() => qs('.revset-help-popover') !== null)
    await sleep(10) // the popover's listeners attach on the next macrotask
  }

  it('with the revset help open, 3 then one Escape leaves the merge view', async () => {
    await mountApp()
    await openRevsetHelp()
    await press('3')
    await waitFor(() => qs('.merge-mode-layout') !== null)
    await press('Escape')
    await waitFor(() => qs('.merge-mode-layout') === null)
    // Back in the log: the help went away with the view switch, like a click on the tab.
    expect(qs('.revset-help')).not.toBeNull()
    expect(qs('.revset-help-popover')).toBeNull()
  })

  it('with the revset help open, the doc view from the palette leaves with one Escape', async () => {
    const promptSpy = vi.spyOn(window, 'prompt').mockReturnValue('README.md')
    try {
      await mountApp()
      await openRevsetHelp()
      await fireEvent.keyDown(document.body, { key: 'k', metaKey: true })
      await waitFor(() => qs('.palette') !== null)
      const input = qs('.palette-input') as HTMLInputElement
      input.value = 'Open file as document'
      await fireEvent.input(input)
      await waitFor(() => qs('.palette-item') !== null)
      await fireEvent.keyDown(input, { key: 'Enter' }) // a click would close the help itself
      await waitFor(() => qs('.palette') === null && qs('.revset-help') === null)
      await press('Escape')
      await waitFor(() => qs('.revset-help') !== null)
      expect(qs('.revset-help-popover')).toBeNull()
    } finally {
      promptSpy.mockRestore()
    }
  })

  it('with the revset help open beside an unfocused divergence panel, Escape closes the help first', async () => {
    await mountDivergent()
    await fireEvent.click(row(1).querySelector('.alert-badge-click')!)
    await waitFor(() => qs('.divergence-panel') !== null)
    await openRevsetHelp()
    ;(document.activeElement as HTMLElement | null)?.blur()
    await press('Escape')
    await waitFor(() => qs('.revset-help-popover') === null)
    expect(qs('.divergence-panel')).not.toBeNull() // one Escape, one layer
    await press('Escape')
    await waitFor(() => qs('.divergence-panel') === null)
  })

  // Each dialog below closes itself on Escape only while it holds focus, and
  // the keyboard gate swallows every key while one is open. Focus leaves a
  // dialog easily (Tab, a click on its body), and then Escape reached nothing:
  // the keyboard stayed dead until a click on the backdrop.
  async function blurThenEscape() {
    ;(document.activeElement as HTMLElement | null)?.blur()
    await press('Escape')
  }
  async function runPaletteCommand(label: string) {
    await fireEvent.keyDown(document.body, { key: 'k', metaKey: true })
    await waitFor(() => qs('.palette') !== null)
    const input = qs('.palette-input') as HTMLInputElement
    input.value = label
    await fireEvent.input(input)
    await waitFor(() => qs('.palette-item') !== null)
    await fireEvent.keyDown(input, { key: 'Enter' })
    await waitFor(() => qs('.palette') === null)
  }

  it('Escape closes the command palette after focus has left it, and not the rebase beneath', async () => {
    await mountApp()
    await press('R')
    await waitFor(() => qs('.statusbar.rebase-active') !== null)
    await fireEvent.keyDown(document.body, { key: 'k', metaKey: true })
    await waitFor(() => qs('.palette') !== null)
    await blurThenEscape()
    await waitFor(() => qs('.palette') === null)
    expect(qs('.statusbar.rebase-active')).not.toBeNull() // one Escape, one layer
    await press('Escape')
    await waitFor(() => qs('.statusbar.rebase-active') === null)
    expect(writes()).toEqual([])
  })

  for (const [name, key] of [['git', 'g'], ['bookmark', 'b'], ['set-bookmark', 'B']] as const) {
    it(`Escape closes the ${name} dialog after focus has left it`, async () => {
      await mountApp()
      await waitFor(() => qs('.detail-change-id') !== null)
      await press(key)
      await waitFor(() => qs('.modal-backdrop') !== null)
      await sleep(10) // the dialog focuses itself after a tick
      await blurThenEscape()
      await waitFor(() => qs('.modal-backdrop') === null)
      expect(writes()).toEqual([])
    })
  }

  // The `/` destination picker sits over a rebase. Unfocused, its keys went to
  // the mode: Enter rebased onto the cursor row and left the picker open for
  // good, since only cancelling the mode closed it.
  it('with focus out of the destination picker, Enter runs nothing and Escape closes the picker, then the rebase', async () => {
    await mountApp()
    await press('R')
    await waitFor(() => qs('.statusbar.rebase-active') !== null)
    await press('j') // the destination cursor, off the source
    await waitFor(() => selectedEntry() === '1')
    await press('/')
    await waitFor(() => document.activeElement === qs('.bm-set-input'))
    ;(document.activeElement as HTMLElement).blur()
    await press('a')
    await press('Enter')
    await sleep(30)
    expect(writes()).toEqual([])
    expect(qs('.bm-set-input')).not.toBeNull()
    expect(qs('.statusbar .mode-badge')?.textContent).toBe('rebase')
    await press('Escape')
    await waitFor(() => qs('.bm-set-input') === null)
    expect(qs('.statusbar.rebase-active')).not.toBeNull() // one Escape, one layer
    await press('Escape')
    await waitFor(() => qs('.statusbar.rebase-active') === null)
    expect(writes()).toEqual([])
  })

  it('Escape closes the config editor after focus has left it', async () => {
    await mountApp()
    await runPaletteCommand('Edit config (JSON)')
    await waitFor(() => qs('.modal-backdrop') !== null)
    await sleep(10)
    await blurThenEscape()
    await waitFor(() => qs('.modal-backdrop') === null)
  })

  it('Escape closes the welcome dialog after focus has left it', async () => {
    await mountApp()
    await runPaletteCommand('Show welcome / keyboard shortcuts')
    await waitFor(() => qs('.welcome-modal') !== null)
    await blurThenEscape()
    await waitFor(() => qs('.welcome-modal') === null)
  })

  it('dismissing About raises an older tutorialVersion, never lowers a newer one', async () => {
    const dismissAbout = async () => {
      await runPaletteCommand('About lightjj')
      await waitFor(() => qs('.welcome-feature') !== null) // its notes have loaded
      await fireEvent.click(qs('.welcome-backdrop')!)
      await waitFor(() => qs('.welcome-backdrop') === null)
    }
    await mountApp()
    config.tutorialVersion = '999.0.0'
    await dismissAbout()
    expect(config.tutorialVersion).toBe('999.0.0')

    config.tutorialVersion = '0.0.1'
    await dismissAbout()
    expect(config.tutorialVersion).toBe(APP_VERSION)
  })

  it('Escape closes a context menu that has lost focus, and nothing beneath it', async () => {
    await mountApp()
    await checkWorkingCopy()
    await fireEvent.contextMenu(row(1))
    await waitFor(() => document.activeElement === qs('.ctx-menu'))
    ;(document.activeElement as HTMLElement).blur()
    await press('Escape')
    await waitFor(() => qs('.ctx-menu') === null)
    expect(qs('.graph-row[data-entry="0"].checked')).not.toBeNull()
  })

  // The compare picker (file header → Compare to…) closes itself on Escape
  // only while it holds focus. A click elsewhere in the diff moves focus out
  // of it, and Escape then closed nothing until its × was clicked.
  it('Escape closes the compare picker after focus has left it, then the drawer beneath', async () => {
    const f = defaultFixtures()
    setFixtures({ diffs: { ...f.diffs, kwc: 'diff --git a/x b/x\n--- a/x\n+++ b/x\n@@ -1 +1 @@\n-a\n+b\n' } })
    await mountApp()
    await press('4')
    await waitFor(() => qs('.oplog-content') !== null)
    await waitFor(() => qs('.diff-file-header') !== null)
    await fireEvent.contextMenu(qs('.diff-file-header')!)
    await waitFor(() => qs('.ctx-menu') !== null)
    await fireEvent.click([...document.querySelectorAll('.ctx-menu button')].find(b => b.textContent?.includes('Compare to'))!)
    await waitFor(() => document.activeElement === qs('.fcp-root'))
    ;(document.activeElement as HTMLElement).blur()
    await press('Escape')
    await waitFor(() => qs('.fcp-root') === null)
    expect(qs('.oplog-content')).not.toBeNull() // one Escape, one layer
    await press('Escape')
    await waitFor(() => qs('.oplog-content') === null)
  })

  // Layers drawn in the diff panel (the search results list, a review comment,
  // the compare picker) close on an unfocused Escape before anything beneath
  // them: a drawer, or an inline mode. The mode's own Escape used to run first,
  // so in rebase/squash/split/Edit parents the first Escape cancelled the mode
  // and left the comment or picker open; the search results list never closed
  // on Escape at all once focus had left the search input.
  describe('diff-panel layers sit above drawers and inline modes', () => {
    const DIFF = 'diff --git a/x.ts b/x.ts\n--- a/x.ts\n+++ b/x.ts\n@@ -1,2 +1,2 @@\n-a\n-c\n+bee\n+dee\n'
    const line = (t: string) => [...document.querySelectorAll('.diff-line')].find(l => l.textContent?.includes(t))!
    const modeBadge = () => qs('.mode-badge')
    const MODES: [string, string][] = [['rebase', 'R'], ['squash', 'S'], ['split', 's'], ['Edit parents', 'M']]

    async function mountWithDiff() {
      const f = defaultFixtures()
      setFixtures({ diffs: { ...f.diffs, kwc: DIFF }, files: { ...f.files, kwc: [mkFileChange({ path: 'x.ts' })] } })
      await mountApp()
      await waitFor(() => qs('.diff-line') !== null && line('bee') !== undefined)
    }
    async function enterMode(key: string) {
      await press(key)
      await waitFor(() => modeBadge() !== null)
      await waitFor(() => line('bee') !== undefined)
    }
    // Ctrl+F, a query, then a click on a result row: focus leaves the input
    // for the row (tabindex=-1), as it does in a browser.
    async function openSearchResultsAndClickARow() {
      await fireEvent.keyDown(document.body, { key: 'f', ctrlKey: true })
      await waitFor(() => qs('.search-input') !== null)
      await fireEvent.input(qs('.search-input')!, { target: { value: 'ee' } })
      await waitFor(() => qs('.sr-row') !== null)
      const r = qs('.sr-row') as HTMLElement
      r.focus()
      await fireEvent.click(r)
      expect(document.activeElement).toBe(r)
    }
    async function openCommentThenBlur() {
      await fireEvent.click(line('bee'), { altKey: true })
      await waitFor(() => qs('.annotation-bubble textarea') !== null)
      ;(document.activeElement as HTMLElement | null)?.blur()
    }
    async function openComparePickerThenBlur() {
      await fireEvent.contextMenu(qs('.diff-file-header')!)
      await waitFor(() => qs('.ctx-menu') !== null)
      await fireEvent.click([...document.querySelectorAll('.ctx-menu button')].find(b => b.textContent?.includes('Compare to'))!)
      await waitFor(() => document.activeElement === qs('.fcp-root'))
      ;(document.activeElement as HTMLElement).blur()
    }
    const escapeOnFocused = () => fireEvent.keyDown(document.activeElement ?? document.body, { key: 'Escape' })

    it('the search results list closes before the oplog drawer', async () => {
      await mountWithDiff()
      await press('4')
      await waitFor(() => qs('.oplog-content') !== null)
      await openSearchResultsAndClickARow()
      await escapeOnFocused()
      await waitFor(() => qs('.sr-dropdown') === null)
      expect(qs('.oplog-content')).not.toBeNull() // one Escape, one layer
      expect(qs('.search-input')).not.toBeNull() // the bar stays: only its input's Escape closes it
      await press('Escape')
      await waitFor(() => qs('.oplog-content') === null)
    })

    it('the search results list closes before the rebase is cancelled', async () => {
      await mountWithDiff()
      await enterMode('R')
      await openSearchResultsAndClickARow()
      await escapeOnFocused()
      await waitFor(() => qs('.sr-dropdown') === null)
      expect(modeBadge()).not.toBeNull()
      await press('Escape')
      await waitFor(() => modeBadge() === null)
      expect(calls.some(c => c.method === 'rebase')).toBe(false)
    })

    it.each(MODES)('in %s mode, an unfocused review comment closes before the mode', async (_, key) => {
      await mountWithDiff()
      await enterMode(key)
      await openCommentThenBlur()
      await press('Escape')
      await waitFor(() => qs('.annotation-bubble') === null)
      expect(modeBadge()).not.toBeNull() // one Escape, one layer
      await press('Escape')
      await waitFor(() => modeBadge() === null)
    })

    it.each(MODES)('in %s mode, an unfocused compare picker closes before the mode', async (_, key) => {
      await mountWithDiff()
      await enterMode(key)
      await openComparePickerThenBlur()
      await press('Escape')
      await waitFor(() => qs('.fcp-root') === null)
      expect(modeBadge()).not.toBeNull() // one Escape, one layer
      await press('Escape')
      await waitFor(() => modeBadge() === null)
    })

    // The description editor is a diff-panel layer too (it lives in the diff
    // header). Split keeps the cursor on the revision, so the editor stays
    // drawn in the mode.
    it('in split mode, an unfocused description editor closes before the mode', async () => {
      await mountWithDiff()
      await press('e')
      await waitFor(() => qs('.desc-editor textarea') !== null)
      ;(document.activeElement as HTMLElement | null)?.blur()
      await enterMode('s')
      expect(qs('.desc-editor')).not.toBeNull()
      await press('Escape')
      await waitFor(() => qs('.desc-editor') === null)
      expect(modeBadge()).not.toBeNull() // one Escape, one layer
      await press('Escape')
      await waitFor(() => modeBadge() === null)
    })

    // The mode still gets the Escape when no diff-panel layer is open.
    it.each(MODES)('in %s mode with nothing open in the diff, Escape cancels the mode', async (_, key) => {
      await mountWithDiff()
      await enterMode(key)
      await press('Escape')
      await waitFor(() => modeBadge() === null)
    })
  })
})

// Where a line has no row for the inline composer (split view, a rendered
// preview), the review comment opens as a popup with a backdrop over the whole
// app. App didn't count it as a modal, so keys went to what was behind it:
// Ctrl+F opened the diff search and took focus out of the comment, j moved to
// another revision, and Enter ran a squash pending underneath.
describe('App review comment popup', () => {
  const sleep = (ms: number) => new Promise(r => setTimeout(r, ms))
  const TWO = 'diff --git a/x.ts b/x.ts\n--- a/x.ts\n+++ b/x.ts\n@@ -1,2 +1,2 @@\n-a\n-c\n+bee\n+dee\n'
  const bubble = () => qs('.annotation-bubble') as HTMLElement | null
  const ta = () => (bubble()?.querySelector('textarea') ?? null) as HTMLTextAreaElement | null
  const line = (t: string) => [...document.querySelectorAll('.diff-line')].find(l => l.textContent?.includes(t))
  const modeBadge = () => qs('.mode-badge')
  const writes = () => calls.filter(c => ['squash', 'split', 'rebase'].includes(c.method))
  let confirmSpy: ReturnType<typeof vi.spyOn>
  beforeEach(() => { confirmSpy = vi.spyOn(window, 'confirm').mockReturnValue(false) as never })
  afterEach(() => { confirmSpy.mockRestore(); config.splitView = false })

  async function openPopup(modeKey?: string) {
    config.splitView = true
    const f = defaultFixtures()
    setFixtures({ diffs: { ...f.diffs, kwc: TWO }, files: { ...f.files, kwc: [mkFileChange({ path: 'x.ts' })] } })
    await mountApp()
    await waitFor(() => line('bee') !== undefined)
    if (modeKey) {
      await press(modeKey)
      await waitFor(() => modeBadge() !== null)
      await waitFor(() => line('bee') !== undefined)
    }
    await fireEvent.click(line('bee')!, { altKey: true })
    await waitFor(() => document.activeElement === ta() && ta() !== null)
    expect(bubble()!.classList.contains('inline')).toBe(false) // the popup, not the inline row
    await fireEvent.input(ta()!, { target: { value: 'half a thought' } })
  }
  // A click on the popup's header moves focus onto its body (tabindex=-1).
  const focusBody = () => bubble()!.focus()

  it('Ctrl+F in its text stays in the comment and is left to the browser', async () => {
    await openPopup()
    expect(await fireEvent.keyDown(ta()!, { key: 'f', ctrlKey: true })).toBe(true) // not preventDefault'ed
    await sleep(50)
    expect(qs('.search-input')).toBeNull()
    expect(document.activeElement).toBe(ta())
  })

  it('j on its body moves nothing behind it', async () => {
    await openPopup()
    focusBody()
    await fireEvent.keyDown(bubble()!, { key: 'j' })
    await sleep(100)
    expect(selectedEntry()).toBe('0')
    expect(confirmSpy).not.toHaveBeenCalled()
    expect(ta()?.value).toBe('half a thought')
  })

  it('Enter on its body does not run the squash beneath', async () => {
    await openPopup('S')
    focusBody()
    await fireEvent.keyDown(bubble()!, { key: 'Enter' })
    await sleep(100)
    expect(writes()).toEqual([])
    expect(confirmSpy).not.toHaveBeenCalled()
    expect(ta()?.value).toBe('half a thought')
    expect(modeBadge()).not.toBeNull()
  })

  // Control for the modal gate: once focus has left the popup, Escape still
  // closes it (asking about the typed text) and only it.
  it('Escape after focus left it asks, then closes the popup and not the squash beneath', async () => {
    await openPopup('S')
    ;(document.activeElement as HTMLElement | null)?.blur()
    await press('Escape')
    await sleep(50)
    expect(confirmSpy).toHaveBeenCalledTimes(1)
    expect(ta()?.value).toBe('half a thought')
    confirmSpy.mockReturnValue(true as never)
    await press('Escape')
    await waitFor(() => bubble() === null)
    expect(modeBadge()).not.toBeNull() // one Escape, one layer
    await press('Escape')
    await waitFor(() => modeBadge() === null)
  })
})

// Over SSH, resolving a conflict that is not @ runs `jj edit` and writes the
// file, and says "working copy moved" — jj also abandons the empty @ it left.
// The refresh after the save used to see the merge panel's just-saved text as
// unsaved work, hold the diff on that vanished @ and replace the notice with
// "your unsaved edits are kept. Save or cancel them" (found by a fake-ssh run).
describe('merge view over SSH', () => {
  // The merge panel's editors stay mounted here long enough for CodeMirror's
  // measure frame, which reads Range rects — jsdom has none.
  const rangeProto = Range.prototype as Partial<Pick<Range, 'getClientRects' | 'getBoundingClientRect'>>
  const own = { rects: rangeProto.getClientRects, box: rangeProto.getBoundingClientRect }
  beforeAll(() => {
    rangeProto.getClientRects ??= () => [] as unknown as DOMRectList
    rangeProto.getBoundingClientRect ??= () => new DOMRect()
  })
  afterAll(() => {
    if (own.rects) rangeProto.getClientRects = own.rects; else delete rangeProto.getClientRects
    if (own.box) rangeProto.getBoundingClientRect = own.box; else delete rangeProto.getBoundingClientRect
  })

  const conflict = [
    '<<<<<<< Conflict 1 of 1',
    '%%%%%%% Changes from base to side #1',
    '-base',
    '+ours',
    '+++++++ Contents of side #2',
    'theirs',
    '>>>>>>> Conflict 1 of 1 ends',
    '',
  ].join('\n')

  // The palette opens over the merge view, where the graph rebase works on is hidden.
  it('Cmd+K Rebase, then keeping the unsaved merge result, starts no rebase', async () => {
    const confirmSpy = vi.spyOn(window, 'confirm').mockReturnValue(false)
    try {
      setApiHandler('conflicts', async () => [
        { commit_id: 'kmid', change_id: 'cmid', description: 'feature work', files: [{ path: 'a.go', sides: 2 }] },
      ])
      setApiHandler('fileShow', async () => ({ content: conflict }))
      await mountApp()
      const rebaseFromPalette = async () => {
        await fireEvent.keyDown(document.body, { key: 'k', metaKey: true })
        await waitFor(() => qs('.palette-input') !== null)
        await fireEvent.input(qs('.palette-input')!, { target: { value: 'Rebase revision' } })
        await fireEvent.keyDown(qs('.palette-input')!, { key: 'Enter' })
        await waitFor(() => qs('.palette-input') === null)
      }
      await press('3')
      await waitFor(() => qs('.cq-item') !== null)
      await fireEvent.click(qs('.cq-item')!)
      await waitFor(() => qs('.merge-btn-ours') !== null)
      await fireEvent.click(qs('.merge-btn-ours')!)
      await rebaseFromPalette()
      expect(confirmSpy).toHaveBeenCalledTimes(1)
      expect(qs('.merge-panel')).not.toBeNull()
      expect(qs('.mode-badge')).toBeNull()
      // Agreeing to discard goes to the graph and starts it there.
      confirmSpy.mockReturnValue(true)
      await rebaseFromPalette()
      await waitFor(() => qs('.mode-badge') !== null)
      expect(qs('.merge-panel')).toBeNull()
    } finally { confirmSpy.mockRestore() }
  })

  it('a save refused after the merge view was left offers no second save', async () => {
    const confirmSpy = vi.spyOn(window, 'confirm').mockReturnValue(true)
    onTestFinished(() => confirmSpy.mockRestore())
    setApiHandler('conflicts', async () => [
      { commit_id: 'kmid', change_id: 'cmid', description: 'feature work', files: [{ path: 'a.go', sides: 2 }] },
    ])
    setApiHandler('fileShow', async () => ({ content: conflict }))
    let refuse!: (e: Error) => void
    setApiHandler('mergeResolve', () => new Promise((_, reject) => { refuse = reject }))
    await mountApp()
    await press('3')
    await waitFor(() => qs('.cq-item') !== null)
    await fireEvent.click(qs('.cq-item')!)
    await waitFor(() => qs('.merge-btn-ours') !== null)
    await fireEvent.click(qs('.merge-btn-ours')!)
    await fireEvent.click(qs('.merge-panel .btn-success')!)
    await waitFor(() => calls.some(c => c.method === 'mergeResolve'))
    await press('1')
    await waitFor(() => qs('.merge-panel') === null)
    refuse(new ApiError('a.go changed since you opened it', 409, 'content_changed'))
    await waitFor(() => qs('.message-bar') !== null)
    expect(qs('.message-text')?.textContent).toBe('Not saved — a.go changed since you opened it. If it still has a conflict, open it again in the merge view.')
  })

  it('a resolve that moved @ keeps its notice, and the saved text is not held as unsaved', async () => {
    const f = defaultFixtures()
    const [, mid, trunk] = f.revisions
    let moved = false
    // After `jj edit cmid`: the empty @ (cwc) is gone and cmid is the working copy.
    setLogHandler(async () => moved
      ? [{ ...mid, commit: { ...mid.commit, commit_id: 'kmid2', is_working_copy: true } }, trunk]
      : f.revisions)
    setApiHandler('conflicts', async () => moved ? [] : [
      { commit_id: 'kmid', change_id: 'cmid', description: 'feature work', files: [{ path: 'a.go', sides: 2 }] },
    ])
    setApiHandler('fileShow', async () => ({ content: conflict }))
    setMutationError('mergeResolve', new Error('merge-resolve requires local mode'))
    setApiHandler('edit', async () => { moved = true; return { output: '' } })

    await mountApp()
    await press('3')
    await waitFor(() => qs('.cq-item') !== null)
    await fireEvent.click(qs('.cq-item')!)
    await waitFor(() => qs('.merge-btn-ours') !== null)
    await fireEvent.click(qs('.merge-btn-ours')!)   // an edit: the panel holds unsaved text
    const logsBefore = calls.filter(c => c.method === 'log').length
    await fireEvent.click(qs('.merge-panel .btn-success')!)
    await waitFor(() => calls.some(c => c.method === 'fileWrite'))
    await waitFor(() => calls.filter(c => c.method === 'log').length > logsBefore)
    await new Promise(r => setTimeout(r, 20))
    const text = qs('.message-text')?.textContent ?? ''
    expect(text).toContain('working copy moved')
    expect(text).not.toContain('no longer in view')
    // The cursor follows @ onto the resolved change instead of staying on the vanished one.
    await press('1')
    await waitFor(() => qs('.graph-row.node-row.selected')?.textContent?.includes('feature work') === true)
  })
})

// Which ambient notice the message bar shows when several hold at once. A
// passing message wins over all of them; below it: poll failure, a config
// syntax error, a stale working copy (which needs acting on), the read-only
// config notice, then stale immutable commits (which can sit there for good
// and would hide the read-only notice for the whole session).
describe('App message bar: notice order', () => {
  const barText = () => qs('.message-text')?.textContent ?? ''
  // config.svelte.ts saves with raw fetch, debounced 500ms: answer its POSTs
  // with `post`, its load with 204 (no config dir), as the file-level stub does.
  let post: () => Response
  let theme: typeof config.theme
  beforeEach(() => {
    theme = config.theme
    post = () => new Response(null, { status: 204 })
    vi.stubGlobal('fetch', async (_url: string, init?: RequestInit) =>
      init?.method === 'POST' ? post() : new Response(null, { status: 204 }))
  })
  afterEach(() => {
    vi.stubGlobal('fetch', async () => new Response(null, { status: 204 }))
    config.theme = theme
  })
  const json = (status: number, body: unknown) => () =>
    new Response(JSON.stringify(body), { status, headers: { 'Content-Type': 'application/json' } })
  /** Changes a config key (the theme) so the next debounced save POSTs, and waits for its answer to show. */
  async function saveAnd(shows: string) {
    await press('t')
    await waitFor(() => barText().startsWith(shows), { timeout: 3000 })
  }

  // A lock gone since the poll that reported it, or one the server found none
  // of, must not read as deleted.
  it.each([
    [true, 'Deleted the git lockfile'],
    [false, 'No git lockfile found — it may already be gone'],
  ])('Delete git lockfile with removed: %s says so', async (removed, text) => {
    setApiHandler('unlockRepo', async () => ({ output: '', removed }))
    await mountApp()
    triggerPollFail("Could not acquire lock for index file: '/r/.git/worktrees/ws/index.lock'")
    await waitFor(() => barText().startsWith('Auto-refresh failing'))
    await fireEvent.click([...document.querySelectorAll('.message-bar button')].find(b => b.textContent === 'Delete git lockfile')!)
    await waitFor(() => barText() === text)
  })

  it('stale working copy > read-only config > stale immutable; a config syntax error above all three', async () => {
    setApiHandler('staleImmutable', async () => [{
      change_id: 'cold',
      stale: { commit_id: 'kold1', description: 'old', local_bookmarks: [], remote_bookmarks: ['main@origin'] },
      keeper: { commit_id: 'kold2', description: 'old', local_bookmarks: ['main'], remote_bookmarks: [] },
      safe: true,
    }])
    await mountApp()
    // A fetch is what rescans for stale immutable commits; its success toast
    // wins until dismissed.
    await press('f')
    await waitFor(() => barText() === 'Git fetch complete')
    await press('Escape')
    await waitFor(() => barText().startsWith('1 stale immutable commit'))

    post = json(409, { error: 'config.json links to /nix/store/x, which is read-only', code: 'config_read_only' })
    await saveAnd('Config file is read-only')

    // A mutation refused because the working copy is stale raises its notice
    // once the error itself is dismissed.
    setMutationError('undo', new Error('Error: The working copy is stale (not updated since operation abc)'))
    await press('u')
    await waitFor(() => barText().includes('working copy is stale'))
    await press('Escape')
    await waitFor(() => barText().startsWith('Working copy is stale'))

    post = json(422, { error: 'config.json: syntax error at line 3' })
    await saveAnd('Config has a syntax error')

    // A save that goes through clears both config notices.
    post = json(200, {})
    await saveAnd('Working copy is stale')
    setApiHandler('workspaceUpdateStale', async () => ({ output: '' }))
    await fireEvent.click([...document.querySelectorAll('.message-bar button')].find(b => b.textContent === 'Update stale')!)
    await waitFor(() => barText() === 'Working copy updated')
    await press('Escape')
    await waitFor(() => barText().startsWith('1 stale immutable commit'))

    // Dismissing the read-only notice uncovers the stale immutable one.
    post = json(409, { error: 'config.json links to /nix/store/x, which is read-only', code: 'config_read_only' })
    await saveAnd('Config file is read-only')
    await fireEvent.click([...document.querySelectorAll('.message-bar button')].find(b => b.textContent === 'Dismiss')!)
    await waitFor(() => barText().startsWith('1 stale immutable commit'))
  })

  it('a choice that an older lightjj on this port refuses is said not to be saved', async () => {
    vi.stubGlobal('fetch', async (_url: string, init?: RequestInit) =>
      init?.method === 'PATCH' ? new Response('404 page not found', { status: 404 }) : new Response(null, { status: 204 }))
    const hidden = config.hiddenCommentAuthors
    try {
      await mountApp()
      config.hiddenCommentAuthors = [...hidden, 'some bot']
      await waitFor(() => barText().startsWith("Hidden authors and remotes aren't saved"), { timeout: 3000 })
      await fireEvent.click([...document.querySelectorAll('.message-bar button')].find(b => b.textContent === 'Dismiss')!)
      await waitFor(() => barText() === '')
    } finally {
      vi.stubGlobal('fetch', async () => new Response(null, { status: 204 }))
      config.hiddenCommentAuthors = hidden
    }
  })
})

// A push that names nothing takes the bookmarks up to @, wherever @ is by then.
// After `jj edit` in a terminal, before the list showed it, that was another
// branch's bookmark. The page says which change @ was when the user looked.
describe('a push that names nothing is bound to the working copy on screen', () => {
  const pushes = () => calls.filter(c => c.method === 'gitPush').map(c => [c.args[0], c.args[2]])
  const settled = () => waitFor(() => qs('.message-text')?.textContent?.includes('Git push complete') === true)
  const openDialog = async () => {
    await press('g')
    await waitFor(() => qs('.modal .git-item') !== null)
  }
  const inDialog = (key: string) => fireEvent.keyDown(qs('.modal[aria-label="Git operations"]')!, { key })
  const openPalette = async () => {
    await fireEvent.keyDown(document.body, { key: 'k', metaKey: true })
    await waitFor(() => qs('.palette-input') !== null)
  }
  const chooseInPalette = async () => {
    const input = qs('.palette-input') as HTMLInputElement
    input.value = 'Git push'
    await fireEvent.input(input)
    await waitFor(() => qs('.palette-item')?.textContent?.includes('Git push') === true)
    await fireEvent.keyDown(input, { key: 'Enter' })
  }
  const WAYS = [
    ['p', async () => {}, () => press('p'), []],
    ['the palette', openPalette, chooseInPalette, []],
    ['the Git dialog', openDialog, () => inDialog('p'), ['--remote', 'origin']],
  ] as const
  /** The list as it is once @ is on cmid. */
  const moveTo = (id: string) => {
    const { revisions } = defaultFixtures()
    setFixtures({ revisions: revisions.map(r => ({ ...r, commit: { ...r.commit, is_working_copy: r.commit.change_id === id } })) })
  }
  const shown = () => qs('.graph-row.wc.node-row')?.getAttribute('data-entry')

  it.each(WAYS)('%s: refused once @ moved; the list reloads and the next press goes', async (_, open, go, flags) => {
    await mountApp()
    moveTo('cmid') // the page hasn't heard
    let refusals = 1
    setApiHandler('gitPush', async () => {
      if (refusals-- > 0) throw new ApiError('the working copy is no longer at cwc', 409, 'wc_moved')
      return { output: '' }
    })
    await open()
    await go()
    await waitFor(() => qs('.message-text')?.textContent === 'Not pushed — the working copy is no longer at cwc, and this pushes the bookmarks up to it. Push again to push from where it is now.')
    expect(pushes()).toEqual([[flags, { expectChangeId: 'cwc' }]])
    await waitFor(() => shown() === '1')
    await open()
    await go()
    await settled()
    expect(pushes()[1]).toEqual([flags, { expectChangeId: 'cmid' }])
  })

  // The list doesn't reload beneath a dialog, however long that is open.
  it.each(WAYS.slice(1))('%s: @ moves while it is open: names the one still shown', async (_, open, go, flags) => {
    await mountApp()
    await open()
    moveTo('cmid')
    triggerStale('op-moved-beneath')
    await new Promise(r => setTimeout(r, 50))
    expect(shown()).toBe('0')
    await go()
    await settled()
    expect(pushes()).toEqual([[flags, { expectChangeId: 'cwc' }]])
  })

  it('a divergent @ goes by its commit', async () => {
    const [wc, ...rest] = defaultFixtures().revisions
    setFixtures({ revisions: [{ ...wc, commit: { ...wc.commit, divergent: true } }, ...rest] })
    await mountApp()
    await press('p')
    await settled()
    expect(pushes()).toEqual([[[], { expectCommitId: 'kwc' }]])
  })

  it('@ not in the list: nothing on screen to hold it to', async () => {
    moveTo('none')
    await mountApp()
    await press('p')
    await settled()
    expect(pushes()).toEqual([[[], undefined]])
  })

  it.each([
    ['a', ['--all']],
    ['t', ['--tracked']],
    ['c', ['--change', 'cwc']],
    ['1', ['--bookmark', 'exact:"feat"']],
  ])('dialog %s says what to push: it goes wherever @ is', async (key, flags) => {
    setFixtures({ bookmarks: [{ name: 'feat', local: { is_tracked: false } } as never] })
    await mountApp()
    await openDialog()
    await inDialog(key)
    await settled()
    expect(pushes()).toEqual([[[...flags, '--remote', 'origin'], undefined]])
  })
})

// "Push current change" sends the row's effectiveId: a divergent row's change
// id names every copy (jj refuses it), so its commit id goes instead. A hidden
// row gets no entry: pushing it would revive it as a divergent copy, and its
// change id names the visible version, a different commit than the one shown.
describe('Git modal: push current change', () => {
  const pushes = () => calls.filter(c => c.method === 'gitPush').map(c => c.args[0])
  const modal = () => qs('.modal[aria-label="Git operations"]') as HTMLElement | null
  const entry = () => [...document.querySelectorAll('.modal .git-title')]
    .find(e => e.textContent?.includes('Push current change'))

  async function openOn(i: number) {
    await fireEvent.click(qs(`.graph-row.node-row[data-entry="${i}"]`)!)
    await waitFor(() => selectedEntry() === String(i))
    await press('g')
    await waitFor(() => modal() !== null)
  }

  it('pushes a plain row by its change id', async () => {
    await mountApp()
    await openOn(1)
    await fireEvent.keyDown(modal()!, { key: 'c' })
    await waitFor(() => pushes().length === 1)
    expect(pushes()[0]).toEqual(['--change', 'cmid', '--remote', 'origin'])
  })

  it('pushes a divergent row by its commit id', async () => {
    await mountDivergent()
    await openOn(2)
    await fireEvent.keyDown(modal()!, { key: 'c' })
    await waitFor(() => pushes().length === 1)
    expect(pushes()[0]).toEqual(['--change', 'kmid3', '--remote', 'origin'])
  })

  it('offers no push for a hidden row', async () => {
    const f = defaultFixtures()
    setFixtures({ revisions: [f.revisions[0],
      mkRevision({ change_id: 'cmid', commit_id: 'kold', hidden: true }), f.revisions[2]] })
    render(App)
    await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === 3)
    await openOn(1)
    expect(qs('.modal .git-results')).not.toBeNull()
    expect(entry()).toBeUndefined()
    await fireEvent.keyDown(modal()!, { key: 'c' })
    await new Promise(r => setTimeout(r, 20))
    expect(pushes()).toEqual([])
  })
})

// Update all workspaces sends one update-stale per workspace, one after another
// (seconds each over SSH). A tab switch meanwhile moves the active tab: every
// one of them still goes to the tab it was started in, not to the new one.
describe('App Update all workspaces across a tab change', () => {
  it('sends every update-stale to the tab it started in', async () => {
    setFixtures({ workspaces: { current: 'default', workspaces: [
      { name: 'default', change_id: 'cwc', commit_id: 'kwc', path: '/r' },
      { name: 'ws2', change_id: 'c2', commit_id: 'k2', path: '/r-ws2' },
    ] } })
    let land!: () => void
    setApiHandler('workspaceUpdateStale', () => new Promise(r => { land = () => r({ output: '' }) }))
    await mountApp()
    await fireEvent.keyDown(document.body, { key: 'k', metaKey: true })
    await waitFor(() => qs('.palette-input') !== null)
    const input = qs('.palette-input') as HTMLInputElement
    input.value = 'Update all workspaces'
    await fireEvent.input(input)
    await waitFor(() => qs('.palette-item')?.textContent?.includes('Update all workspaces') === true)
    await fireEvent.keyDown(input, { key: 'Enter' })
    await waitFor(() => land !== undefined)
    setActiveBase('/tab/1')
    try {
      land()
      await waitFor(() => calls.some(c => c.method === 'updateStaleWorkspace'))
    } finally {
      setActiveBase('/tab/0')
    }
    expect(calls.find(c => c.method === 'updateStaleWorkspace')).toMatchObject({ args: ['ws2'], base: '/tab/0' })
  })
})

// Hunk review with a partly accepted file reads the parent's version of it,
// then splits: a tab switch during the read must not send the split to the tab
// opened meanwhile.
describe('App hunk review across a tab change', () => {
  it('sends the split to the tab it started in', async () => {
    const f = defaultFixtures()
    setFixtures({
      diffs: { ...f.diffs, kwc: 'diff --git a/x.ts b/x.ts\n--- a/x.ts\n+++ b/x.ts\n@@ -1,1 +1,1 @@\n-a\n+b\n@@ -10,1 +10,1 @@\n-c\n+d\n' },
      files: { ...f.files, kwc: [mkFileChange({ path: 'x.ts' })] },
    })
    let land!: () => void
    const left = ['a', '2', '3', '4', '5', '6', '7', '8', '9', 'c', ''].join('\n')
    setApiHandler('fileShow', () => new Promise(r => { land = () => r({ content: left }) }))
    await mountApp()
    await waitFor(() => qs('.diff-file') !== null)
    await press('v')
    await press(' ') // reject the first hunk: x.ts is now partly accepted
    await press('Enter')
    await waitFor(() => land !== undefined)
    setActiveBase('/tab/1')
    try {
      land()
      await waitFor(() => calls.some(c => c.method === 'splitHunks'))
    } finally {
      setActiveBase('/tab/0')
    }
    expect(calls.find(c => c.method === 'splitHunks')?.base).toBe('/tab/0')
  })
})

describe('App hunk review and file names', () => {
  const oneHunk = (p: string) => `diff --git a/${p} b/${p}\n--- a/${p}\n+++ b/${p}\n@@ -1,1 +1,1 @@\n-a\n+b\n`
  const open = async (diff: string, paths: string[]) => {
    const f = defaultFixtures()
    setFixtures({ diffs: { ...f.diffs, kwc: diff }, files: { ...f.files, kwc: paths.map(path => mkFileChange({ path })) } })
    await mountApp()
    await waitFor(() => qs('.diff-file') !== null)
    await press('v')
  }

  it('keeps a file by the name the file list gives it, where the diff leaves it open', async () => {
    await open(oneHunk('x.ts') + 'diff --git a/x b/e b/m/e\nnew file mode 100644\nindex 0000000000..e69de29bb2\n' + oneHunk('y.ts'), ['x.ts', 'm/e', 'y.ts'])
    await press(' ') // leave out x.ts
    await press('Enter')
    await waitFor(() => calls.some(c => c.method === 'split'))
    expect(calls.find(c => c.method === 'split')?.args[1]).toEqual(['m/e', 'y.ts'])
  })

  it('does not start on a diff that names a file the revision does not change', async () => {
    await open(oneHunk('x.ts') + oneHunk('other.ts'), ['x.ts'])
    expect(qs('.message-bar.kind-warning')?.textContent).toContain("Can't review by hunks")
    await press('Enter')
    expect(calls.some(c => c.method === 'split' || c.method === 'splitHunks')).toBe(false)
  })
})

// ◀ Ours / Theirs ▶ reads the file, then writes the side picked. Leaving the
// diff panel during the read (Branches here; a tab switch in AppShell.test)
// unmounts it: the resolution still lands, on the revision clicked, and says so.
describe('App Ours/Theirs when the diff panel goes during the read', () => {
  const conflict = ['<<<<<<<', '+++++++ s1', 'OURS', '------- base', 'BASE', '+++++++ s2', 'THEIRS', '>>>>>>>'].join('\n')

  it('resolves the revision clicked and says so after a switch to Branches', async () => {
    const f = defaultFixtures()
    setFixtures({
      diffs: { ...f.diffs, kmid: 'diff --git a/x.ts b/x.ts\n--- a/x.ts\n+++ b/x.ts\n@@ -1 +1 @@\n-a\n+b\n' },
      files: { ...f.files, kmid: [mkFileChange({ path: 'x.ts', conflict: true, conflict_sides: 2 })] },
    })
    let land: (() => void) | undefined
    setApiHandler('fileShow', () => new Promise(r => { land = () => r({ content: conflict }) }))
    await mountApp()
    await press('j')
    await waitFor(() => selectedEntry() === '1')
    const theirs = () => [...document.querySelectorAll('.resolve-quick')].find(b => b.textContent?.trim() === 'Theirs ▶') as HTMLElement | undefined
    await waitFor(() => theirs() !== undefined)
    await fireEvent.click(theirs()!)
    await waitFor(() => land !== undefined)
    await press('2')
    await waitFor(() => qs('.diff-file') === null)
    land!()
    await waitFor(() => calls.some(c => c.method === 'mergeResolve'))
    expect(calls.find(c => c.method === 'mergeResolve')?.args.slice(0, 3)).toEqual(['cmid', 'x.ts', 'THEIRS'])
    await waitFor(() => qs('.message-bar.kind-success') !== null)
    expect(qs('.message-bar.kind-success')?.textContent).toContain('Resolved x.ts')
  })
})
