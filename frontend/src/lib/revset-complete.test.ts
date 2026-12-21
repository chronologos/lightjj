import { describe, it, expect } from 'vitest'
import * as fc from 'fast-check'
import { applyCompletion, argKindAt, completeRevset, REVSET_FUNCTIONS, type RevsetSources } from './revset-complete'

const SRC: RevsetSources = {
  aliases: [
    { name: 'trunk()', definition: 'main@origin' },
    { name: 'mutable()', definition: '~immutable()' },
    { name: 'user(x)', definition: 'author(x) | committer(x)', doc: 'by user' },
    { name: 'HEAD', definition: '@-' },
    { name: 'grep:x', definition: 'description(regex:x)' },
    { name: 'claude', definition: 'author_name(Claude)' },
  ],
  bookmarks: [
    { name: 'main', local: true, remotes: ['origin'] },
    { name: 'feat/docs', local: true, remotes: [] },
    { name: 'x|y', local: true, remotes: ['origin'] },
    { name: 'claude', local: true, remotes: [] },
    { name: 'gone', local: false, remotes: ['origin'] },
  ],
  tags: ['v1.42.0'],
  remotes: ['origin', 'my fork'],
  workspaces: ['default', 'ws two'],
  revisions: [{ id: 'kspqrstvwxyz', description: 'fix docs' }],
}

/** `|` marks the caret. */
function at(marked: string, explicit = false) {
  const caret = marked.indexOf('|')
  const text = marked.slice(0, caret) + marked.slice(caret + 1)
  return { text, r: completeRevset(text, caret, SRC, explicit) }
}
const labels = (marked: string, explicit = false) => at(marked, explicit).r?.items.map(i => i.label) ?? []
/** Accept the item labelled `label`; result with the caret marked. */
function accept(marked: string, label: string) {
  const { text, r } = at(marked)
  const item = r?.items.find(i => i.label === label)
  if (!r || !item) throw new Error(`${label} not offered: ${r?.items.map(i => i.label)}`)
  const out = applyCompletion(text, r, item)
  return out.text.slice(0, out.caret) + '|' + out.text.slice(out.caret)
}

describe('argKindAt', () => {
  it.each([
    ['', 'expr'],
    ['mine() & ', 'expr'],
    ['ancestors(', 'expr'],
    ['ancestors(ma', 'expr'],
    ['ancestors(main, ', 'text'],
    ['description(', 'string'],
    ['description(a | (', 'string'],       // grouping keeps the kind
    ['(description(a) | ', 'expr'],
    ['present(@) & committer_date(', 'date'],
    ['files(', 'text'],
    ['remote_bookmarks(main, ', 'remote'],
    ['user(', 'expr'],                      // alias: unknown, assume a revset
    ['description("a (b', null],            // inside a string
    ['description("a\\"', null],
    ["description('a\\') & ", 'expr'],      // raw string: no escapes
    ['description("a (b") & ', 'expr'],
    ['mine(', 'text'],
  ])('%j → %s', (text, kind) => expect(argKindAt(text)).toBe(kind))
})

describe('completeRevset', () => {
  it('functions and aliases by prefix; the caret lands inside the parentheses', () => {
    expect(labels('anc|')[0]).toBe('ancestors(x, [depth])')
    expect(accept('anc|', 'ancestors(x, [depth])')).toBe('ancestors(|)')
    expect(accept('min|', 'mine()')).toBe('mine()|')
    expect(accept('mine() & mut|', 'mutable()')).toBe('mine() & mutable()|')
    expect(accept('us|', 'user(x)')).toBe('user(|)')
    expect(accept('HE|', 'HEAD')).toBe('HEAD|')
    expect(accept('gre|', 'grep:x'.replace('x', ''))).toBe('grep:|')
  })

  it('keeps an existing call and replaces the rest of the word', () => {
    expect(accept('anc|(main)', 'ancestors(x, [depth])')).toBe('ancestors|(main)')
    expect(accept('mi|ne_x & y', 'mine()')).toBe('mine()| & y')
  })

  it('operators delimit words', () => {
    expect(accept('trunk()..ma|', 'main')).toBe('trunk()..main|')
    expect(accept('main..fea|', 'feat/docs')).toBe('main..feat/docs|')
    expect(accept('::ma|', 'main')).toBe('::main|')
    expect(accept('~ma|', 'main')).toBe('~main|')
  })

  it('names jj would read as an expression are quoted', () => {
    expect(accept('x|', 'x|y')).toBe('"x|y"|')
    expect(accept('x|', 'x|y@origin')).toBe('"x|y"@origin|')
    expect(accept('cla|', 'claude')).toMatch(/^claude\|$/) // the alias, listed first
    // …and the bookmark that shares the alias's name must not resolve to it.
    expect(at('cla|').r!.items.filter(i => i.label === 'claude').map(i => i.insert)).toEqual(['claude', '"claude"'])
    expect(accept('ws|', 'ws two@')).toBe('"ws two"@|')
  })

  it('remote bookmarks, tags and change IDs', () => {
    expect(accept('main@|', 'main@origin')).toBe('main@origin|')
    expect(labels('gon|')).toEqual(['gone@origin']) // no local bookmark of that name
    expect(accept('v1|', 'v1.42.0')).toBe('v1.42.0|')
    expect(accept('ksp|', 'kspqrstv')).toBe('kspqrstv|')
    expect(labels('k|')).not.toContain('kspqrstv')
  })

  // jj resolves a symbol tag first: a bookmark sharing a tag's name (a fetch
  // brings tags) goes in by function, so the completion names the bookmark.
  it('a bookmark that shares its name with a tag is inserted by function', () => {
    const src: RevsetSources = { ...SRC, bookmarks: [{ name: 'rel', local: true, remotes: ['origin'] }], tags: ['rel'] }
    const r = completeRevset('re', 2, src, false)!
    expect(r.items.filter(i => i.label.startsWith('rel')).map(i => [i.label, i.insert])).toEqual([
      ['rel', 'bookmarks(exact:"rel")'],
      ['rel@origin', 'remote_bookmarks(exact:"rel", exact:"origin")'],
      ['rel', 'rel'], // the tag itself stays a symbol
    ])
  })

  it('string patterns open with the parenthesis', () => {
    expect(labels('description(|)').slice(0, 2)).toEqual(['substring:', 'exact:'])
    expect(accept('description(sub|)', 'substring:')).toBe('description(substring:|)')
    expect(labels('description(main|)')).toEqual([]) // not a bookmark context
    expect(labels('description(substring:ma|)')).toEqual([])
  })

  it('bookmark patterns offer names, exactly', () => {
    expect(accept('bookmarks(ma|)', 'main')).toBe('bookmarks(main|)')
    expect(accept('bookmarks(x|)', 'x|y')).toBe('bookmarks(exact:"x|y"|)')
    expect(accept('bookmarks(exact:x|)', 'x|y')).toBe('bookmarks(exact:"x|y"|)')
    expect(accept('remote_bookmarks(remote=my|)', 'my fork')).toBe('remote_bookmarks(remote=exact:"my fork"|)')
    expect(labels('remote_bookmarks(main, |)')).toEqual(['remote=', 'origin', 'my fork'])
  })

  it('date patterns (the issue’s own example)', () => {
    expect(labels('present(@) & committer_date(|)')).toEqual(['after:', 'before:'])
    expect(accept('committer_date(after:|)', '"1 day ago"')).toBe('committer_date(after:"1 day ago"|)')
  })

  it('stays out of the way: empty input, inside strings, free text, finished words', () => {
    for (const t of ['|', 'mine() |', 'description("ma|")', 'files(ma|)', 'ancestors(@, 2|)', 'v1.42.0|', '@-|', 'zzz|']) {
      expect(labels(t), t).toEqual([])
    }
  })

  it('explicit request lists everything, capped', () => {
    expect(labels('|', true).length).toBe(50)
  })

  it('every function is offered by its full name', () => {
    for (const f of REVSET_FUNCTIONS) expect(labels(`${f.name}|`), f.name).toContain(`${f.name}(${f.sig})`)
  })

  it('never throws, and only ever replaces text around the caret', async () => {
    const piece = fc.constantFrom('(', ')', '"', "'", '\\', ',', ':', '=', '..', '::', '@', '-', ' ', '[', '*', 'main', 'description', 'remote', 'é')
    await fc.assert(fc.property(fc.array(piece, { maxLength: 12 }), fc.nat(), fc.boolean(), (parts, n, explicit) => {
      const text = parts.join('')
      const caret = text.length ? n % (text.length + 1) : 0
      const r = completeRevset(text, caret, SRC, explicit)
      if (!r) return
      expect(r.from).toBeLessThanOrEqual(caret)
      expect(r.to).toBeGreaterThanOrEqual(caret)
      for (const item of r.items) {
        const out = applyCompletion(text, r, item)
        expect(out.text.startsWith(text.slice(0, r.from))).toBe(true)
        expect(out.text.endsWith(text.slice(r.to))).toBe(true)
        expect(out.caret).toBeLessThanOrEqual(out.text.length)
      }
    }))
  })
})
