import { describe, it, expect } from 'vitest'
import { classifyBookmark, syncPriority, fmtCount, syncLabel, syncLabelAction, trackOptions, compareBookmarks, bookmarkSortTs, authorMatch, matchBookmark, canCreatePR, prHeadRepo, bookmarkHeadRepo, matchPRs, prCompareUrl, forgetOp, forgetRemotes, type SortEntry } from './bookmark-sync'
import type { Bookmark, BookmarkRemote, PullRequest, RemotesResponse } from './api'

const mkRemote = (over: Partial<BookmarkRemote> = {}): BookmarkRemote => ({
  remote: 'origin', commit_id: 'abc', description: '', author_name: '', author_email: '', commit_ts: 0, mine: false, tracked: true, ahead: 0, behind: 0, ...over,
})

const mkBm = (over: Partial<Bookmark> = {}): Bookmark => ({
  name: 'feat', conflict: false, synced: false, commit_id: 'abc', ...over,
})

describe('classifyBookmark', () => {
  it('synced: local + tracked remote, both zero', () => {
    const bm = mkBm({ local: mkRemote({ remote: '.' }), remotes: [mkRemote()], synced: true })
    expect(classifyBookmark(bm)).toEqual({ kind: 'synced' })
  })

  it('ahead: remote.behind > 0 (we have unpushed commits)', () => {
    const bm = mkBm({ local: mkRemote({ remote: '.' }), remotes: [mkRemote({ behind: 3 })] })
    expect(classifyBookmark(bm)).toEqual({ kind: 'ahead', by: 3 })
  })

  it('behind: remote.ahead > 0 (remote moved past us)', () => {
    const bm = mkBm({ local: mkRemote({ remote: '.' }), remotes: [mkRemote({ ahead: 5 })] })
    expect(classifyBookmark(bm)).toEqual({ kind: 'behind', by: 5 })
  })

  it('diverged: both nonzero', () => {
    const bm = mkBm({ local: mkRemote({ remote: '.' }), remotes: [mkRemote({ ahead: 7392, behind: 1 })] })
    expect(classifyBookmark(bm)).toEqual({ kind: 'diverged', ahead: 1, behind: 7392 })
  })

  it('local-only: local but no tracked remote', () => {
    const bm = mkBm({ local: mkRemote({ remote: '.' }) })
    expect(classifyBookmark(bm)).toEqual({ kind: 'local-only' })
  })

  it('local-only: remotes present but all untracked', () => {
    const bm = mkBm({ local: mkRemote({ remote: '.' }), remotes: [mkRemote({ tracked: false })] })
    expect(classifyBookmark(bm)).toEqual({ kind: 'local-only' })
  })

  it('remote-only untracked: no local, untracked remote', () => {
    const bm = mkBm({ remotes: [mkRemote({ tracked: false })] })
    expect(classifyBookmark(bm)).toEqual({ kind: 'remote-only', tracked: false })
  })

  it('remote-only tracked: no local, tracked remote (delete-staged)', () => {
    const bm = mkBm({ remotes: [mkRemote({ tracked: true })] })
    expect(classifyBookmark(bm)).toEqual({ kind: 'remote-only', tracked: true })
  })

  it('uses first TRACKED remote (skips untracked even if first)', () => {
    // origin sorted to front but untracked; upstream is tracked with ahead
    const bm = mkBm({
      local: mkRemote({ remote: '.' }),
      remotes: [
        mkRemote({ remote: 'origin', tracked: false }),
        mkRemote({ remote: 'upstream', tracked: true, ahead: 2 }),
      ],
    })
    expect(classifyBookmark(bm)).toEqual({ kind: 'behind', by: 2 })
  })

  it('conflict: wins over everything else', () => {
    const bm = mkBm({ conflict: true, added_targets: ['a', 'b', 'c'], local: mkRemote({ remote: '.' }), remotes: [mkRemote()] })
    expect(classifyBookmark(bm)).toEqual({ kind: 'conflict', sides: 3 })
  })

  it('synced on default remote + secondary out of sync → secondary with remote + counts', () => {
    // origin (default) is 0/0 (synced) but upstream has behind=107 — we're
    // 107 ahead of upstream. Label should name upstream instead of the old
    // generic "other remote out of sync" sentinel.
    const bm = mkBm({
      local: mkRemote({ remote: '.' }),
      remotes: [
        mkRemote({ remote: 'origin', tracked: true }),
        mkRemote({ remote: 'upstream', tracked: true, behind: 107 }),
      ],
      synced: false,
    })
    // user-perspective: r.behind (= 107) → weAhead
    expect(classifyBookmark(bm)).toEqual({ kind: 'secondary', remote: 'upstream', ahead: 107, behind: 0 })
    // Scoped to origin reports ONLY origin's state — `secondary` is a
    // cross-remote signal, never emitted from the per-remote-group path.
    expect(classifyBookmark(bm, 'origin')).toEqual({ kind: 'synced' })
  })

  it('multiple secondaries → picks worst offender (diverged > behind > ahead, ties by magnitude)', () => {
    // origin synced; upstream behind=5 (we ahead 5, rank 0); fork ahead=2
    // behind=3 (we ahead 3 + behind 2, diverged, rank 2). fork wins despite
    // upstream's higher single count because diverged outranks ahead.
    const bm = mkBm({
      local: mkRemote({ remote: '.' }),
      remotes: [
        mkRemote({ remote: 'origin', tracked: true }),
        mkRemote({ remote: 'upstream', tracked: true, behind: 5 }),
        mkRemote({ remote: 'fork', tracked: true, ahead: 2, behind: 3 }),
      ],
      synced: false,
    })
    expect(classifyBookmark(bm)).toEqual({ kind: 'secondary', remote: 'fork', ahead: 3, behind: 2 })
  })

  it('multiple secondaries same rank → ties broken by magnitude', () => {
    const bm = mkBm({
      local: mkRemote({ remote: '.' }),
      remotes: [
        mkRemote({ remote: 'origin', tracked: true }),
        mkRemote({ remote: 'a', tracked: true, behind: 3 }),
        mkRemote({ remote: 'b', tracked: true, behind: 10 }),
      ],
      synced: false,
    })
    expect(classifyBookmark(bm)).toEqual({ kind: 'secondary', remote: 'b', ahead: 10, behind: 0 })
  })

  it('secondary diverged (both ahead and behind) reports both', () => {
    const bm = mkBm({
      local: mkRemote({ remote: '.' }),
      remotes: [
        mkRemote({ remote: 'origin', tracked: true }),
        mkRemote({ remote: 'upstream', tracked: true, ahead: 3, behind: 5 }),
      ],
      synced: false,
    })
    expect(classifyBookmark(bm)).toEqual({ kind: 'secondary', remote: 'upstream', ahead: 5, behind: 3 })
  })

  it('synced=false but no tracked offender → defensive secondary("?") fallback', () => {
    // Defensive: backend cannot emit synced:false with only untracked
    // secondaries off (synced ignores untracked per bookmark.go); covers the
    // inconsistent-data fallback. Amber/priority-4, not red/priority-1.
    const bm = mkBm({
      local: mkRemote({ remote: '.' }),
      remotes: [
        mkRemote({ remote: 'origin', tracked: true }),
        mkRemote({ remote: 'upstream', tracked: false }),
      ],
      synced: false,
    })
    expect(classifyBookmark(bm)).toEqual({ kind: 'secondary', remote: '?', ahead: 0, behind: 0 })
  })
})

// --- scopeRemote param (remote-group rows in BookmarksPanel) ---
// Regression suite for bughunt findings — per-remote row sync MUST scope to
// that remote, not the first-tracked one. Display and action must agree.
describe('classifyBookmark — scopeRemote', () => {
  it('scoped lookup selects named remote, not first-tracked', () => {
    // origin is the first-tracked (ahead), upstream is behind. Unscoped → ahead.
    // Scoped to upstream → behind.
    const bm = mkBm({
      local: mkRemote({ remote: '.' }),
      remotes: [
        mkRemote({ remote: 'origin', tracked: true, behind: 3 }),
        mkRemote({ remote: 'upstream', tracked: true, ahead: 5 }),
      ],
    })
    expect(classifyBookmark(bm)).toEqual({ kind: 'ahead', by: 3 })              // unscoped
    expect(classifyBookmark(bm, 'upstream')).toEqual({ kind: 'behind', by: 5 }) // scoped
  })

  it('scoped UNTRACKED remote → local-only (NOT synced from 0/0 sentinel)', () => {
    // THE BUG (bughunt round 2 #1): scoped lookup finds the remote, reads
    // ahead/behind = 0/0, falls through to { kind: 'synced' } — green dot for
    // an unknown relationship. The `if (!r.tracked)` gate prevents this: we
    // have a local ref but no tracking relationship with THIS remote → the
    // 0/0 is a sentinel, not real data. 'local-only' is accurate per-remote.
    const bm = mkBm({
      local: mkRemote({ remote: '.' }),
      remotes: [
        mkRemote({ remote: 'origin', tracked: true, behind: 2 }),
        mkRemote({ remote: 'upstream', tracked: false }),  // 0/0 sentinel
      ],
    })
    expect(classifyBookmark(bm, 'upstream')).toEqual({ kind: 'local-only' })
    // NOT this:
    expect(classifyBookmark(bm, 'upstream')).not.toEqual({ kind: 'synced' })
  })

  it('scoped tracked 0/0 → synced (genuine sync, sentinel check is on tracked)', () => {
    // Contrast with the untracked case above: tracked + 0/0 IS real.
    const bm = mkBm({
      local: mkRemote({ remote: '.' }),
      remotes: [
        mkRemote({ remote: 'origin', tracked: true, behind: 2 }),
        mkRemote({ remote: 'upstream', tracked: true }),  // tracked 0/0 = synced
      ],
      synced: false,  // all-remotes check would say diverged — scoped skips it
    })
    expect(classifyBookmark(bm, 'upstream')).toEqual({ kind: 'synced' })
  })

  it('scoped synced skips bm.synced all-remotes check (that is LOCAL-group concern)', () => {
    // Scoped classification reports THIS remote's state only. The unscoped
    // version downgrades 0/0 to secondary("?") when bm.synced=false (some
    // OTHER remote is out of sync). Scoped does not — an UPSTREAM row showing
    // "upstream: other remote out of sync" would be nonsense.
    const bm = mkBm({
      local: mkRemote({ remote: '.' }),
      remotes: [mkRemote({ remote: 'origin', tracked: true })],
      synced: false,
    })
    expect(classifyBookmark(bm)).toEqual({ kind: 'secondary', remote: '?', ahead: 0, behind: 0 })  // unscoped downgrades
    expect(classifyBookmark(bm, 'origin')).toEqual({ kind: 'synced' })                             // scoped reports truth
  })

  it('scoped remote absent from bm.remotes → local-only (no r found)', () => {
    // UPSTREAM group row for a bookmark that was tracked only on origin.
    // Shouldn't happen in normal panelRows construction (filter excludes it),
    // but the function is defensive: `if (!r) return local-only`.
    const bm = mkBm({
      local: mkRemote({ remote: '.' }),
      remotes: [mkRemote({ remote: 'origin', tracked: true })],
    })
    expect(classifyBookmark(bm, 'upstream')).toEqual({ kind: 'local-only' })
  })

  it('scoped remote-only (no local) → uses scoped remote tracked state', () => {
    // No local ref. Scoped to origin (untracked) vs upstream (tracked) must
    // differ — the row represents that remote's relationship, not the first-
    // tracked one's. The unscoped case uses `r` (first-tracked or fallback
    // [0]), so with upstream tracked the unscoped case reports tracked=true
    // too — the scopeRemote distinction matters when scoping to the UNTRACKED
    // remote, not the tracked one.
    const bm = mkBm({
      remotes: [
        mkRemote({ remote: 'origin', tracked: false }),
        mkRemote({ remote: 'upstream', tracked: true }),
      ],
    })
    expect(classifyBookmark(bm, 'origin')).toEqual({ kind: 'remote-only', tracked: false })
    expect(classifyBookmark(bm, 'upstream')).toEqual({ kind: 'remote-only', tracked: true })
  })
})

describe('syncPriority', () => {
  it('conflict < diverged < ahead < behind < secondary < local-only < remote-only < synced', () => {
    const states = [
      classifyBookmark(mkBm({ local: mkRemote({ remote: '.' }), remotes: [mkRemote()], synced: true })),
      classifyBookmark(mkBm({ remotes: [mkRemote({ tracked: false })] })),
      classifyBookmark(mkBm({ local: mkRemote({ remote: '.' }) })),
      // secondary: origin synced, upstream behind
      classifyBookmark(mkBm({
        local: mkRemote({ remote: '.' }),
        remotes: [
          mkRemote({ remote: 'origin', tracked: true }),
          mkRemote({ remote: 'upstream', tracked: true, behind: 1 }),
        ],
        synced: false,
      })),
      classifyBookmark(mkBm({ local: mkRemote({ remote: '.' }), remotes: [mkRemote({ ahead: 1 })] })),
      classifyBookmark(mkBm({ local: mkRemote({ remote: '.' }), remotes: [mkRemote({ behind: 1 })] })),
      classifyBookmark(mkBm({ local: mkRemote({ remote: '.' }), remotes: [mkRemote({ ahead: 1, behind: 1 })] })),
      classifyBookmark(mkBm({ conflict: true, added_targets: ['a', 'b'] })),
    ]
    const sorted = [...states].sort((a, b) => syncPriority(a) - syncPriority(b))
    expect(sorted.map(s => s.kind)).toEqual([
      'conflict', 'diverged', 'ahead', 'behind', 'secondary', 'local-only', 'remote-only', 'synced',
    ])
  })
})

describe('fmtCount', () => {
  it.each([
    [0, '0'], [1, '1'], [999, '999'],
    [1000, '1.0k'], [7392, '7.4k'], [9999, '10.0k'],
    [10000, '10k'], [130774, '131k'],
  ])('%d → %s', (n, want) => {
    expect(fmtCount(n)).toBe(want)
  })
})

describe('syncLabel', () => {
  it.each([
    [{ kind: 'synced' as const }, 'origin', 'origin'],
    [{ kind: 'ahead' as const, by: 3 }, 'origin', 'origin ↑3'],
    [{ kind: 'behind' as const, by: 7392 }, 'origin', 'origin ↓7.4k'],
    [{ kind: 'diverged' as const, ahead: 1, behind: 130774 }, 'origin', 'origin ↑1 ↓131k'],
    [{ kind: 'secondary' as const, remote: '?', ahead: 0, behind: 0 }, 'origin', 'other remote out of sync'],
    [{ kind: 'secondary' as const, remote: 'upstream', ahead: 107, behind: 0 }, 'origin', 'upstream ↑107'],
    [{ kind: 'secondary' as const, remote: 'upstream', ahead: 0, behind: 7392 }, 'origin', 'upstream ↓7.4k'],
    [{ kind: 'secondary' as const, remote: 'upstream', ahead: 3, behind: 5 }, 'origin', 'upstream ↑3 ↓5'],
    [{ kind: 'local-only' as const }, 'origin', 'local only'],
    [{ kind: 'remote-only' as const, tracked: true }, 'origin', 'deleted @origin'],
    [{ kind: 'remote-only' as const, tracked: false }, 'origin', 'untracked @origin'],
    [{ kind: 'conflict' as const, sides: 3 }, 'origin', 'conflict (3 sides)'],
  ])('%j @ %s → %s', (state, remote, want) => {
    expect(syncLabel(state, remote)).toBe(want)
  })
})

describe('trackOptions', () => {
  it('toggles tracked state for each existing remote', () => {
    const bm = mkBm({
      local: mkRemote({ remote: '.' }),
      remotes: [mkRemote({ remote: 'origin', tracked: true }), mkRemote({ remote: 'upstream', tracked: false })],
    })
    expect(trackOptions(bm)).toEqual([
      { action: 'untrack', remote: 'origin' },
      { action: 'track', remote: 'upstream' },
    ])
  })

  it('does NOT offer track for remotes the bookmark is absent from', () => {
    // `jj bookmark track foo --remote upstream` when foo@upstream doesn't
    // exist is a no-op with "Warning: No matching remotes". Offering it would
    // be a lying menu entry — user clicks, warning appears, nothing changes.
    const bm = mkBm({
      local: mkRemote({ remote: '.' }),
      remotes: [mkRemote({ remote: 'origin', tracked: true })],
    })
    expect(trackOptions(bm)).toEqual([{ action: 'untrack', remote: 'origin' }])
  })

  it('remote-only bookmark: toggles the one remote it exists on', () => {
    const bm = mkBm({ remotes: [mkRemote({ remote: 'origin', tracked: false })] })
    expect(trackOptions(bm)).toEqual([{ action: 'track', remote: 'origin' }])
  })

  it('local-only bookmark (no remotes at all) → empty', () => {
    const bm = mkBm({ local: mkRemote({ remote: '.' }) })
    expect(trackOptions(bm)).toEqual([])
  })
})

describe('syncLabelAction', () => {
  it('behind → fast-forward to shownRemote (the canonical "fork lagging upstream" case)', () => {
    expect(syncLabelAction({ kind: 'behind', by: 118 }, 'upstream'))
      .toEqual({ kind: 'fast-forward', remote: 'upstream' })
  })

  it('ahead → push to shownRemote (the "local main ahead of fork origin" case)', () => {
    expect(syncLabelAction({ kind: 'ahead', by: 118 }, 'origin'))
      .toEqual({ kind: 'push', remote: 'origin' })
  })

  it('behind/ahead with no shownRemote (defensive) → null', () => {
    expect(syncLabelAction({ kind: 'behind', by: 5 }, undefined)).toBeNull()
    expect(syncLabelAction({ kind: 'ahead', by: 5 }, undefined)).toBeNull()
  })

  it('secondary behind-only → fast-forward to that secondary remote', () => {
    // origin synced, upstream behind 118 → secondary carries upstream.
    expect(syncLabelAction(
      { kind: 'secondary', remote: 'upstream', ahead: 0, behind: 118 }, 'origin',
    )).toEqual({ kind: 'fast-forward', remote: 'upstream' })
  })

  it('secondary ahead-only → push to that secondary remote', () => {
    // The "local synced to upstream, fork-origin behind" mirror — local is
    // AHEAD of the secondary, so push.
    expect(syncLabelAction(
      { kind: 'secondary', remote: 'origin', ahead: 118, behind: 0 }, 'upstream',
    )).toEqual({ kind: 'push', remote: 'origin' })
  })

  it('secondary diverged (both nonzero) → null — no single obvious action', () => {
    expect(syncLabelAction(
      { kind: 'secondary', remote: 'upstream', ahead: 3, behind: 118 }, 'origin',
    )).toBeNull()
  })

  it('secondary with sentinel remote "?" → null (defensive — no real remote)', () => {
    expect(syncLabelAction(
      { kind: 'secondary', remote: '?', ahead: 0, behind: 5 }, 'origin',
    )).toBeNull()
  })

  it('no-action states → null', () => {
    expect(syncLabelAction({ kind: 'synced' }, 'origin')).toBeNull()
    expect(syncLabelAction({ kind: 'diverged', ahead: 2, behind: 5 }, 'origin')).toBeNull()
    expect(syncLabelAction({ kind: 'conflict', sides: 2 }, 'origin')).toBeNull()
    expect(syncLabelAction({ kind: 'local-only' }, 'origin')).toBeNull()
    expect(syncLabelAction({ kind: 'remote-only', tracked: true }, 'origin')).toBeNull()
  })
})

// --- Sorting (issue #19) ---
describe('compareBookmarks', () => {
  // Build a SortEntry; sync is only consulted in 'priority' mode.
  const e = (name: string, ts: number, conflict = false, sync: SortEntry['sync'] = { kind: 'synced' }): SortEntry =>
    ({ bm: mkBm({ name, conflict }), sync, ts })

  it('recent: newest commit_ts first, name tiebreak', () => {
    const entries = [e('old', 100), e('new', 300), e('mid', 200)]
    entries.sort((a, b) => compareBookmarks('recent', a, b))
    expect(entries.map(x => x.bm.name)).toEqual(['new', 'mid', 'old'])
  })

  it('recent: equal ts falls back to alphabetical name', () => {
    const entries = [e('zeta', 100), e('alpha', 100)]
    entries.sort((a, b) => compareBookmarks('recent', a, b))
    expect(entries.map(x => x.bm.name)).toEqual(['alpha', 'zeta'])
  })

  it('name: pure alphabetical, ignores ts and sync', () => {
    const entries = [e('charlie', 999), e('alpha', 1), e('bravo', 500)]
    entries.sort((a, b) => compareBookmarks('name', a, b))
    expect(entries.map(x => x.bm.name)).toEqual(['alpha', 'bravo', 'charlie'])
  })

  it('priority: sync severity first, then name', () => {
    const entries = [
      e('z-synced', 100, false, { kind: 'synced' }),
      e('a-ahead', 100, false, { kind: 'ahead', by: 1 }),
      e('b-diverged', 100, false, { kind: 'diverged', ahead: 1, behind: 1 }),
    ]
    entries.sort((a, b) => compareBookmarks('priority', a, b))
    expect(entries.map(x => x.bm.name)).toEqual(['b-diverged', 'a-ahead', 'z-synced'])
  })

  it('conflicts pin to the top in EVERY mode', () => {
    for (const mode of ['recent', 'name', 'priority'] as const) {
      const entries = [
        e('zzz-newest', 999, false),
        e('conflict', 0, true, { kind: 'conflict', sides: 2 }),
        e('aaa', 500, false),
      ]
      entries.sort((a, b) => compareBookmarks(mode, a, b))
      expect(entries[0].bm.name, mode).toBe('conflict')
    }
  })
})

describe('bookmarkSortTs', () => {
  it('unscoped: prefers local ref ts', () => {
    const bm = mkBm({ local: mkRemote({ remote: '.', commit_ts: 42 }), remotes: [mkRemote({ commit_ts: 99 })] })
    expect(bookmarkSortTs(bm)).toBe(42)
  })
  it('scoped: keys on the named remote ts', () => {
    const bm = mkBm({ remotes: [mkRemote({ remote: 'origin', commit_ts: 7 }), mkRemote({ remote: 'upstream', commit_ts: 88 })] })
    expect(bookmarkSortTs(bm, 'upstream')).toBe(88)
  })
  it('returns 0 when no ref has a timestamp', () => {
    expect(bookmarkSortTs(mkBm({ conflict: true }))).toBe(0)
  })
})

// --- Filtering by author (issue #19) ---
describe('authorMatch', () => {
  const bm = mkBm({
    local: mkRemote({ remote: '.', author_name: 'Ada Lovelace', author_email: 'ada@example.com' }),
    remotes: [mkRemote({ author_name: 'Grace Hopper', author_email: 'grace@navy.mil' })],
  })
  it('matches author name substring, case-insensitive', () => {
    expect(authorMatch(bm, 'ada')).toBe(true)
    expect(authorMatch(bm, 'LOVELACE')).toBe(true)
  })
  it('matches author email substring', () => {
    expect(authorMatch(bm, 'navy.mil')).toBe(true)
  })
  it('matches any ref (local OR remote)', () => {
    expect(authorMatch(bm, 'grace')).toBe(true)
  })
  it('no match returns false', () => {
    expect(authorMatch(bm, 'turing')).toBe(false)
  })
})

describe('matchBookmark', () => {
  const fuzzy = (q: string, s: string) => s.toLowerCase().includes(q.toLowerCase())
  const bm = mkBm({ name: 'feature-x', local: mkRemote({ remote: '.', author_name: 'Ada', author_email: 'ada@x.com' }) })

  it('empty query matches everything', () => {
    expect(matchBookmark('', bm, fuzzy)).toBe(true)
    expect(matchBookmark('   ', bm, fuzzy)).toBe(true)
  })
  it('plain query matches name OR author', () => {
    expect(matchBookmark('feature', bm, fuzzy)).toBe(true) // name
    expect(matchBookmark('ada', bm, fuzzy)).toBe(true)     // author
    expect(matchBookmark('nope', bm, fuzzy)).toBe(false)
  })
  it('author: prefix restricts to author, ignores name', () => {
    expect(matchBookmark('author:ada', bm, fuzzy)).toBe(true)
    expect(matchBookmark('author:feature', bm, fuzzy)).toBe(false) // name no longer matches
  })
})

const acme = 'https://github.com/acme/widget'
const fork = 'https://github.com/me/widget'
/** origin = the user's fork, upstream = where PRs go, nas = on no forge. */
const remotes: RemotesResponse = {
  remotes: ['origin', 'nas', 'upstream'], github_repo: 'acme/widget', forge: 'github',
  repo_url: acme, repo_urls: { origin: fork, upstream: acme },
}

const pr = (number: number, mine: boolean, bookmark = 'fix'): PullRequest =>
  ({ forge: 'github', bookmark, url: `${acme}/pull/${number}`, number, is_draft: false, mine, author: mine ? 'me' : 'bob' })

describe('canCreatePR', () => {
  const ok = { hasLocalRef: true, headRepo: acme, pr: undefined }
  it('eligible: local ref, on the forge, no open PR', () => {
    expect(canCreatePR(ok, remotes)).toBe(true)
  })
  it('not eligible: not on the forge, no local ref, or already has an open PR', () => {
    expect(canCreatePR({ ...ok, headRepo: '' }, remotes)).toBe(false)
    expect(canCreatePR({ ...ok, hasLocalRef: false }, remotes)).toBe(false)
    expect(canCreatePR({ ...ok, pr: pr(5, true) }, remotes)).toBe(false)
    expect(canCreatePR({ ...ok, pr: pr(20, false) }, remotes)).toBe(false)
  })
  it('a branch in your fork: only a PR of yours counts, a colleague\'s is from another branch', () => {
    expect(canCreatePR({ ...ok, headRepo: fork, pr: pr(20, false) }, remotes)).toBe(true)
    expect(canCreatePR({ ...ok, headRepo: fork, pr: pr(5, true) }, remotes)).toBe(false)
  })
})

describe('prHeadRepo', () => {
  it.each<[string[], string]>([
    [['upstream'], acme],
    [['origin'], fork],
    [['origin', 'upstream'], acme],
    [['nas'], ''], // pushed, but not to the forge
    [['nas', 'origin'], fork],
    [[], ''],
  ])('on %j → %s', (on, want) => {
    expect(prHeadRepo(remotes, on)).toBe(want)
  })
  it('several forks: the default remote first', () => {
    const r = { ...remotes, remotes: ['origin', 'alt'], repo_urls: { alt: 'https://github.com/alt/widget', origin: fork } }
    expect(prHeadRepo(r, ['alt', 'origin'])).toBe(fork)
  })
  it('a remote off the forge named like a member of every object → none', () => {
    expect(prHeadRepo({ ...remotes, remotes: ['constructor', 'toString'] }, ['constructor', 'toString'])).toBe('')
  })
  it('no recognized forge → none', () => {
    expect(prHeadRepo({ remotes: ['origin'], github_repo: '', forge: '', repo_url: '', repo_urls: {} }, ['origin'])).toBe('')
  })
})

describe('bookmarkHeadRepo', () => {
  const local = mkRemote({ remote: '.' })
  it('tracked, or untracked at the same commit, counts as pushed', () => {
    expect(bookmarkHeadRepo(mkBm({ local, remotes: [mkRemote()] }), remotes)).toBe(fork)
    expect(bookmarkHeadRepo(mkBm({ local, remotes: [mkRemote({ tracked: false })] }), remotes)).toBe(fork)
  })
  it('somebody else\'s same-named branch upstream doesn\'t', () => {
    const theirs = mkRemote({ remote: 'upstream', tracked: false, commit_id: 'def' })
    expect(bookmarkHeadRepo(mkBm({ local, remotes: [mkRemote(), theirs] }), remotes)).toBe(fork)
    expect(bookmarkHeadRepo(mkBm({ local, remotes: [theirs] }), remotes)).toBe('')
  })
  it('ahead on the fork of a branch it also tracks upstream: the fork, as in the log', () => {
    const behind = mkRemote({ remote: 'upstream', commit_id: 'old' })
    expect(bookmarkHeadRepo(mkBm({ local, remotes: [mkRemote(), behind] }), remotes)).toBe(fork)
    expect(bookmarkHeadRepo(mkBm({ local, remotes: [behind] }), remotes)).toBe(acme)
  })
  it('never pushed, tracked but not created yet included → none', () => {
    expect(bookmarkHeadRepo(mkBm({ local }), remotes)).toBe('')
    const absent = mkRemote({ remote: 'upstream', commit_id: '' })
    expect(bookmarkHeadRepo(mkBm({ local, remotes: [absent] }), remotes)).toBe('')
    expect(bookmarkHeadRepo(mkBm({ local, remotes: [absent, mkRemote()] }), remotes)).toBe(fork)
  })
})

describe('matchPRs', () => {
  const shown = (...prs: PullRequest[]) => matchPRs(prs).get('fix')?.number
  it('yours before a colleague\'s, in either order', () => {
    expect(shown(pr(5, true), pr(20, false))).toBe(5)
    expect(shown(pr(20, false), pr(5, true))).toBe(5)
  })
  it('otherwise the first listed, the newest', () => {
    expect(shown(pr(9, true), pr(3, true))).toBe(9)
    expect(shown(pr(20, false), pr(7, false), pr(1, false, 'other'))).toBe(20)
  })
})

describe('prCompareUrl', () => {
  it('a branch in the repository PRs go to: its expand=1 compare page', () => {
    expect(prCompareUrl(remotes, acme, 'feature')).toBe(`${acme}/compare/feature?expand=1`)
  })
  it('a branch in a fork: the fork\'s new-PR page, not upstream\'s compare page', () => {
    expect(prCompareUrl(remotes, fork, 'alice/feature x')).toBe(`${fork}/pull/new/alice/feature%20x`)
  })
  it('preserves slashes in namespaced branch names, encodes each segment', () => {
    expect(prCompareUrl(remotes, acme, 'alice/feature x')).toBe(`${acme}/compare/alice/feature%20x?expand=1`)
  })
  it('GitLab: the branch is a fully encoded query parameter, in the project that has it', () => {
    const gl: RemotesResponse = { ...remotes, forge: 'gitlab', repo_url: 'https://gitlab.com/g/sub/r' }
    const q = '/-/merge_requests/new?merge_request%5Bsource_branch%5D=alice%2Fa%26b'
    expect(prCompareUrl(gl, 'https://gitlab.com/g/sub/r', 'alice/a&b')).toBe('https://gitlab.com/g/sub/r' + q)
    expect(prCompareUrl(gl, 'https://gitlab.com/me/r', 'alice/a&b')).toBe('https://gitlab.com/me/r' + q)
  })
})

describe('forgetOp / forgetRemotes', () => {
  it('a local bookmark: plain forget, reaching no remote bookmark', () => {
    const bm = mkBm({ local: mkRemote({ remote: '.' }), remotes: [mkRemote(), mkRemote({ remote: 'upstream' })] })
    expect(forgetOp(bm)).toEqual({ action: 'forget', bookmark: 'feat' })
    expect(forgetRemotes(bm)).toEqual([])
  })

  it('no local ref: forgets the remote bookmarks, on every remote it is on', () => {
    const bm = mkBm({ remotes: [mkRemote(), mkRemote({ remote: 'upstream', tracked: false })] })
    expect(forgetOp(bm)).toEqual({ action: 'forget', bookmark: 'feat', includeRemotes: true })
    expect(forgetRemotes(bm)).toEqual(['origin', 'upstream'])
  })
})
