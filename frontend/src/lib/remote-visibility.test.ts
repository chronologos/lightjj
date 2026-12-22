import { describe, it, expect } from 'vitest'
import { revsetQuote, bookmarkRevset, remoteBookmarkRevset, buildVisibilityRevset, isRemoteBookmarkVisible, syncVisibility } from './remote-visibility'
import type { RemoteVisibility } from './api'

describe('revsetQuote', () => {
  it('wraps in double-quotes', () => {
    expect(revsetQuote('main')).toBe('"main"')
  })

  it('escapes embedded double-quotes', () => {
    // Remote names are user-chosen, no git-check-ref-format restriction.
    // A remote named `my"repo` must not produce a syntax-invalid revset.
    expect(revsetQuote('my"repo')).toBe('"my\\"repo"')
  })

  it('escapes backslashes', () => {
    expect(revsetQuote('path\\like')).toBe('"path\\\\like"')
  })

  it('escapes both (backslash first so escaped-quotes are not re-escaped)', () => {
    // If quote-escape ran first, its output `\"` would have its `\` doubled
    // by the backslash-escape pass → `\\"` → jj sees a literal backslash
    // followed by a quote → parse error. Order matters.
    expect(revsetQuote('a\\b"c')).toBe('"a\\\\b\\"c"')
  })
})

// By function, never a symbol: jj resolves `"x"` and `"x"@"o"` to a tag of
// that name first. Name and remote are each an exact, quoted pattern.
describe('bookmarkRevset / remoteBookmarkRevset', () => {
  it('name a bookmark by function, each name quoted as an exact pattern', () => {
    expect(bookmarkRevset('main')).toBe('bookmarks(exact:"main")')
    expect(bookmarkRevset('x|y')).toBe('bookmarks(exact:"x|y")')
    expect(remoteBookmarkRevset('main', 'origin')).toBe('remote_bookmarks(exact:"main", exact:"origin")')
    expect(remoteBookmarkRevset('a@b', 'r"x')).toBe('remote_bookmarks(exact:"a@b", exact:"r\\"x")')
  })
})

describe('buildVisibilityRevset', () => {
  // The eyes add to the log the user gets with no filter: with a visible
  // remote the working copy and local stacks used to drop out of the graph.
  it('a base log revset is kept, the remote bookmarks added to it', () => {
    const vis: RemoteVisibility = { origin: { visible: true } }
    expect(buildVisibilityRevset(vis, 'builtin_log()'))
      .toBe('(builtin_log()) | ancestors(remote_bookmarks(remote=exact:"origin"), 2)')
    // operators in the base bind inside its parentheses
    expect(buildVisibilityRevset(vis, 'present(@) | trunk()'))
      .toBe('(present(@) | trunk()) | ancestors(remote_bookmarks(remote=exact:"origin"), 2)')
    // nothing visible → '' (the plain log), base or not
    expect(buildVisibilityRevset({ origin: { visible: false } }, 'builtin_log()')).toBe('')
  })

  it('empty config → empty revset', () => {
    expect(buildVisibilityRevset({})).toBe('')
  })

  it('all remotes hidden → empty revset', () => {
    const vis: RemoteVisibility = { origin: { visible: false }, upstream: { visible: false } }
    expect(buildVisibilityRevset(vis)).toBe('')
  })

  it('visible remote, no hidden list → remote_bookmarks(remote=...)', () => {
    const vis: RemoteVisibility = { origin: { visible: true } }
    expect(buildVisibilityRevset(vis)).toBe('ancestors(remote_bookmarks(remote=exact:"origin"), 2)')
    // Empty-array is treated same as undefined.
    expect(buildVisibilityRevset({ origin: { visible: true, hidden: [] } }))
      .toBe('ancestors(remote_bookmarks(remote=exact:"origin"), 2)')
  })

  // --- Each list goes to jj as a name pattern, never enumerated ---
  // The revset used to list every visible bookmark of a remote with a hidden
  // list by name, so it changed whenever a fetch added or removed one, and
  // the log was resubmitted under the user. It now reads the config alone.
  it('a hidden list is a negated name pattern on the remote', () => {
    const vis: RemoteVisibility = { upstream: { visible: true, hidden: ['a', 'b'] } }
    expect(buildVisibilityRevset(vis))
      .toBe('ancestors(remote_bookmarks(~(exact:"a" | exact:"b"), exact:"upstream"), 2)')
  })

  it('a shown list (bookmarks picked on a hidden remote) names only those', () => {
    const vis: RemoteVisibility = { upstream: { visible: false, shown: ['main', 'feat'] } }
    expect(buildVisibilityRevset(vis))
      .toBe('ancestors(remote_bookmarks(exact:"main" | exact:"feat", exact:"upstream"), 2)')
    // Never a symbol: `"main"@"upstream"` names a remote tag `main` first from jj 0.48.
    expect(buildVisibilityRevset(vis)).not.toContain('"main"@"upstream"')
  })

  it('each list matters only in its own mode', () => {
    // A legacy entry turned off with its hidden list kept shows nothing; a
    // shown list on a visible remote is ignored (the whole remote shows).
    expect(buildVisibilityRevset({ upstream: { visible: false, hidden: ['a'] } })).toBe('')
    expect(buildVisibilityRevset({ upstream: { visible: false, shown: [] } })).toBe('')
    expect(buildVisibilityRevset({ upstream: { visible: true, shown: ['a'] } }))
      .toBe('ancestors(remote_bookmarks(remote=exact:"upstream"), 2)')
  })

  it('names with revset and pattern syntax stay inside their quotes', () => {
    // `x|y` unquoted would be the pattern exact:x OR the glob y; `@` would be
    // the remote operator; a quote or backslash must be escaped.
    const vis: RemoteVisibility = { up: { visible: false, shown: ['x|y', 'release@v2', 'q"\\'] } }
    expect(buildVisibilityRevset(vis))
      .toBe('ancestors(remote_bookmarks(exact:"x|y" | exact:"release@v2" | exact:"q\\"\\\\", exact:"up"), 2)')
  })

  it('multiple visible remotes → parts joined with |', () => {
    const vis: RemoteVisibility = {
      origin: { visible: true },
      upstream: { visible: true, hidden: ['x'] },
      fork: { visible: false, shown: ['y'] },
    }
    expect(buildVisibilityRevset(vis))
      .toBe('ancestors(remote_bookmarks(remote=exact:"origin") | remote_bookmarks(~(exact:"x"), exact:"upstream") | remote_bookmarks(exact:"y", exact:"fork"), 2)')
  })
})

describe('isRemoteBookmarkVisible', () => {
  it('a visible remote shows all but its hidden list, a branch it never saw included', () => {
    const e = { visible: true, hidden: ['a'] }
    expect(isRemoteBookmarkVisible(e, 'a')).toBe(false)
    expect(isRemoteBookmarkVisible(e, 'b')).toBe(true)
    expect(isRemoteBookmarkVisible(e, 'fetched-later')).toBe(true)
  })

  it('a hidden remote shows only its picks: a branch fetched later stays hidden', () => {
    const e = { visible: false, shown: ['main'] }
    expect(isRemoteBookmarkVisible(e, 'main')).toBe(true)
    expect(isRemoteBookmarkVisible(e, 'fetched-later')).toBe(false)
  })

  it('no entry, or an entry off with no picks → hidden', () => {
    expect(isRemoteBookmarkVisible(undefined, 'main')).toBe(false)
    expect(isRemoteBookmarkVisible({ visible: false, hidden: ['x'] }, 'main')).toBe(false)
  })
})

describe('syncVisibility', () => {
  // Sequence helper: thread prev through a series of (vr, filter) steps,
  // collecting the apply decision at each step. This tests TRANSITIONS,
  // not just individual calls — the prev threading is load-bearing.
  function run(steps: { vr: string; filter: string }[]) {
    let prev: string | undefined = undefined
    return steps.map(({ vr, filter }) => {
      const { nextPrev, apply } = syncVisibility(vr, prev, filter)
      prev = nextPrev
      return { prev, apply }
    })
  }

  // ─── Single-step transition table ───
  //   vr:     '' | non-empty
  //   prev:   undefined | '' | non-empty (matching filter or not)
  //   filter: '' | matching prev | custom
  const U = undefined
  it.each([
    // vr,       prev,    filter,   → nextPrev, apply,    scenario
    ['',         U,       '',       '',         null,     'first fire, no visibility config'],
    ['anc(a)',   U,       '',       'anc(a)',   null,     'first fire with config already there'],
    ['anc(a)',   '',      '',       'anc(a)',   'anc(a)', 'saved eyes arrive (repoPath) / first toggle from blank'],
    ['anc(b)',   'anc(a)', 'anc(a)', 'anc(b)',  'anc(b)', 'user tracking, visibility changed'],
    ['anc(b)',   'anc(a)', '',       'anc(b)',  null,     'user cleared, visibility changes — DO NOT reapply'],
    ['anc(b)',   'anc(a)', 'mine()', 'anc(b)',  null,     'user custom, visibility changes — DO NOT stomp'],
    ['',         'anc(a)', 'anc(a)', '',        '',       'visibility turned off while tracking — clear filter'],
    ['',         'anc(a)', 'mine()', '',        null,     'visibility off, user has custom'],
    ['anc(b)',   'anc(a)', 'anc(b)', 'anc(b)',  null,     'the eye already submitted it (onVisibilityChange) — nothing to do'],
  ] as const)('vr=%j prev=%j filter=%j → nextPrev=%j apply=%j (%s)', (vr, prev, filter, expNext, expApply, _scenario) => {
    const result = syncVisibility(vr, prev, filter)
    expect(result.nextPrev).toBe(expNext)
    expect(result.apply).toBe(expApply)
  })

  // ─── Sequence tests — prev threading across multiple fires ───

  it('mount with saved eyes: repoPath arrives async, the eyes apply once', () => {
    // repoPath='' → vis={} → vr=''; loadInfo → the saved eyes. A hidden list
    // used to make vr unknown until the bookmark list loaded, and saved eyes
    // with one were never applied at mount.
    const results = run([
      { vr: '', filter: '' },
      { vr: 'anc(saved)', filter: '' },
    ])
    expect(results.map(r => r.apply)).toEqual([null, 'anc(saved)'])
  })

  it('no-saved-config flow: mount blank, visibility changes tracked', () => {
    const results = run([
      { vr: '', filter: '' },           // mount, no visibility config
      { vr: 'anc(a)', filter: '' },     // enabled elsewhere — apply
      { vr: 'anc(a|b)', filter: 'anc(a)' }, // tracks
      { vr: '', filter: 'anc(a|b)' },   // disabled — clears
    ])
    expect(results.map(r => r.apply)).toEqual([null, 'anc(a)', 'anc(a|b)', ''])
  })

  it('user clears then visibility changes — effect goes dormant', () => {
    const results = run([
      { vr: '', filter: '' },
      { vr: 'anc(a)', filter: '' },     // apply
      { vr: 'anc(a)', filter: '' },     // user cleared filter
      { vr: 'anc(b)', filter: '' },     // visibility changes — user cleared, DON'T reapply
    ])
    expect(results.map(r => r.apply)).toEqual([null, 'anc(a)', null, null])
  })

  it('user types custom revset — effect goes dormant, stays dormant', () => {
    const results = run([
      { vr: '', filter: '' },
      { vr: 'anc(a)', filter: '' },     // apply
      { vr: 'anc(b)', filter: 'mine()' }, // user typed custom — don't stomp
      { vr: 'anc(c)', filter: 'mine()' }, // still custom — still dormant
      { vr: '', filter: 'mine()' },     // visibility off — still dormant
    ])
    expect(results.map(r => r.apply)).toEqual([null, 'anc(a)', null, null, null])
  })

  it('tab-switch restore: filter rehydrated, prev fresh — tracking resumes', () => {
    // AppShell preserves revsetFilter via initialState, but prev is plain
    // `let` — resets on per-tab {#key} remount.
    const results = run([
      { vr: '', filter: 'anc(a)' },       // remount: vis={}, filter RESTORED
      { vr: 'anc(a)', filter: 'anc(a)' }, // loadInfo: same revset as the restored filter
      { vr: 'anc(b)', filter: 'anc(a)' }, // visibility changes — prev matches filter
    ])
    expect(results.map(r => r.apply)).toEqual([null, null, 'anc(b)'])
  })
})
