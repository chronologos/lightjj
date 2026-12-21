// PURE — completion for the revset filter bar (issue #46). `completeRevset`
// reads the text up to the caret: which word is being typed, and which function
// argument it sits in. The argument decides what may go there: a revset (names
// and functions), a string pattern (`description(substring:…)`), a date pattern
// (`committer_date(after:…)`), or free text we can't help with.
//
// The builtin table is jj's `help -k revsets` list; aliases — jj's own trunk()
// and mutable() included — come from the repo's config. jj still validates what
// is submitted, so a function newer than the user's jj only costs an error.

import { bookmarkRevset, remoteBookmarkRevset, revsetQuote } from './remote-visibility'

export type ArgKind = 'expr' | 'string' | 'bookmark' | 'tag' | 'remote' | 'date' | 'text'

export interface RevsetFunction {
  name: string
  /** Argument list as shown, without parentheses. */
  sig: string
  doc: string
  /** Kind of each argument; the last one repeats. */
  args: ArgKind[]
}

const fn = (name: string, sig: string, doc: string, ...args: ArgKind[]): RevsetFunction => ({ name, sig, doc, args })

export const REVSET_FUNCTIONS: RevsetFunction[] = [
  fn('all', '', 'All visible commits'),
  fn('ancestors', 'x, [depth]', 'x and its ancestors, like ::x', 'expr', 'text'),
  fn('at_operation', 'op, x', 'x as of an earlier operation', 'text', 'expr'),
  fn('author', 'pattern', 'Author name or email matches', 'string'),
  fn('author_date', 'pattern', 'Author date matches, e.g. after:"1 day ago"', 'date'),
  fn('author_email', 'pattern', 'Author email matches', 'string'),
  fn('author_name', 'pattern', 'Author name matches', 'string'),
  fn('bisect', 'x', 'Commits with about half of x as descendants', 'expr'),
  fn('bookmarks', '[pattern]', 'Local bookmark targets', 'bookmark'),
  fn('change_id', 'prefix', 'Commits with this change ID', 'text'),
  fn('children', 'x, [depth]', 'Children of x, like x+', 'expr', 'text'),
  fn('coalesce', 'x, y, …', 'The first argument that is not empty', 'expr'),
  fn('commit_id', 'prefix', 'Commits with this commit ID', 'text'),
  fn('committer', 'pattern', 'Committer name or email matches', 'string'),
  fn('committer_date', 'pattern', 'Committer date matches, e.g. after:"1 day ago"', 'date'),
  fn('committer_email', 'pattern', 'Committer email matches', 'string'),
  fn('committer_name', 'pattern', 'Committer name matches', 'string'),
  fn('conflicts', '', 'Commits with conflicted files'),
  fn('connected', 'x', 'x plus everything between, like x::x', 'expr'),
  fn('descendants', 'x, [depth]', 'x and its descendants, like x::', 'expr', 'text'),
  fn('description', 'pattern', 'Description matches', 'string'),
  fn('diff_lines', 'text, [files]', 'Diff has a line matching text', 'string', 'text'),
  fn('diff_lines_added', 'text, [files]', 'Diff adds a line matching text', 'string', 'text'),
  fn('diff_lines_removed', 'text, [files]', 'Diff removes a line matching text', 'string', 'text'),
  fn('divergent', '', 'Changes with several visible commits'),
  fn('empty', '', 'Commits that modify no files'),
  fn('exactly', 'x, count', 'x, or an error unless it has count commits', 'expr', 'text'),
  fn('files', 'fileset', 'Commits that modify matching paths', 'text'),
  fn('first_ancestors', 'x, [depth]', 'Ancestors through first parents only', 'expr', 'text'),
  fn('first_parent', 'x, [depth]', 'First parent of x', 'expr', 'text'),
  fn('fork_point', 'x', 'Common ancestor of x (git merge-base)', 'expr'),
  fn('forks', '', 'Commits with more than one child'),
  fn('heads', 'x', 'Commits in x with no descendants in x', 'expr'),
  fn('latest', 'x, [count]', 'Most recently committed in x', 'expr', 'text'),
  fn('merge_point', 'x', 'Common descendant of x', 'expr'),
  fn('merges', '', 'Merge commits'),
  fn('mine', '', 'Commits you authored'),
  fn('none', '', 'No commits'),
  fn('parents', 'x, [depth]', 'Parents of x, like x-', 'expr', 'text'),
  fn('present', 'x', 'x, or nothing if it does not exist', 'expr'),
  fn('reachable', 'srcs, domain', 'Everything connected to srcs within domain', 'expr'),
  fn('remote_bookmarks', '[pattern], [remote=pattern]', 'Remote bookmark targets', 'bookmark', 'remote'),
  fn('remote_tags', '[pattern], [remote=pattern]', 'Remote tag targets', 'tag', 'remote'),
  fn('root', '', 'The root commit'),
  fn('roots', 'x', 'Commits in x with no ancestors in x', 'expr'),
  fn('signed', '', 'Cryptographically signed commits'),
  fn('subject', 'pattern', 'First line of the description matches', 'string'),
  fn('tags', '[pattern]', 'Tag targets', 'tag'),
  fn('tracked_remote_bookmarks', '[pattern], [remote=pattern]', 'Tracked remote bookmark targets', 'bookmark', 'remote'),
  fn('tracked_remote_tags', '[pattern], [remote=pattern]', 'Tracked remote tag targets', 'tag', 'remote'),
  fn('untracked_remote_bookmarks', '[pattern], [remote=pattern]', 'Untracked remote bookmark targets', 'bookmark', 'remote'),
  fn('untracked_remote_tags', '[pattern], [remote=pattern]', 'Untracked remote tag targets', 'tag', 'remote'),
  fn('visible_heads', '', 'All visible heads'),
  fn('working_copies', '', 'Working copies of every workspace'),
]

const BUILTIN = new Map(REVSET_FUNCTIONS.map(f => [f.name, f]))

// jj's own aliases, which ship without a `doc`. A definition alone reads poorly.
const DEFAULT_ALIAS_DOCS: Record<string, string> = {
  'trunk()': 'Head of the main branch',
  'mutable()': 'Commits you can rewrite',
  'immutable()': 'Commits jj protects from rewriting',
  'immutable_heads()': 'Heads of the immutable set',
  'visible()': 'Visible commits',
  'hidden()': 'Hidden commits',
}

const PATTERNS: [string, string][] = [
  ['substring:', 'contains'],
  ['exact:', 'equals'],
  ['glob:', 'shell wildcards (the default)'],
  ['regex:', 'regular expression'],
  ['substring-i:', 'contains, ignoring case'],
  ['exact-i:', 'equals, ignoring case'],
  ['glob-i:', 'shell wildcards, ignoring case'],
  ['regex-i:', 'regular expression, ignoring case'],
]
const DATE_PATTERNS: [string, string][] = [['after:', 'at or after'], ['before:', 'before']]
const DATES = ['"1 day ago"', '"1 week ago"', '"1 month ago"', '"yesterday"']

export interface RevsetAliasSymbol { name: string; definition: string; doc?: string }

export const aliasDoc = (a: RevsetAliasSymbol) => a.doc || DEFAULT_ALIAS_DOCS[a.name] || a.definition

export interface RevsetSources {
  aliases: RevsetAliasSymbol[]
  bookmarks: { name: string; local: boolean; remotes: string[] }[]
  tags: string[]
  remotes: string[]
  workspaces: string[]
  /** Loaded revisions, matched by change-ID prefix only. */
  revisions: { id: string; description: string }[]
}

export type CompletionKind = 'function' | 'alias' | 'pattern' | 'bookmark' | 'remote' | 'tag' | 'workspace' | 'revision' | 'date'

export interface Completion {
  kind: CompletionKind
  label: string
  detail: string
  insert: string
  /** Caret position within `insert` after accepting. */
  caret: number
}

export interface CompletionResult {
  /** Text range the accepted completion replaces. */
  from: number
  to: number
  items: Completion[]
}

const MAX_ITEMS = 50
// jj's identifier: parts joined by single `.`, `-` or `+`, so `a..b` is an operator.
const BARE = /^[\p{XIDC}_/]+(?:[.\-+][\p{XIDC}_/]+)*$/u
// The word under the caret, including a half-typed separator (`feat-`, `main@`).
const WORD = /(?:[\p{XIDC}_/]+(?:[.\-+@][\p{XIDC}_/]+)*[.\-+@]?)$/u

/** A name as a revset symbol. Quoted when jj would read it as an expression, or
 *  as the alias that shares its name. */
function symbol(name: string, aliasNames: Set<string>): string {
  return BARE.test(name) && !aliasNames.has(name) ? name : revsetQuote(name)
}

/** A name as a string-pattern argument that matches exactly it. */
function pattern(name: string, afterKind: boolean): string {
  if (BARE.test(name)) return name
  return afterKind ? revsetQuote(name) : `exact:${revsetQuote(name)}`
}

/** Argument kind at the end of `text`, or null inside a string literal. */
export function argKindAt(text: string): ArgKind | null {
  const stack: { args: ArgKind[]; index: number }[] = []
  let word = ''
  for (let i = 0; i < text.length; i++) {
    const c = text[i]
    if (c === '"' || c === "'") {
      let j = i + 1
      while (j < text.length && text[j] !== c) j += c === '"' && text[j] === '\\' ? 2 : 1
      if (j >= text.length) return null
      i = j
      word = ''
      continue
    }
    if (c === '(') {
      // A grouping paren keeps the kind around it: `description(a | (b`.
      const outer = stack.at(-1)
      stack.push(word
        ? { args: BUILTIN.get(word)?.args ?? ['expr'], index: 0 }
        : { args: [outer ? kindOf(outer) : 'expr'], index: 0 })
    } else if (c === ')') stack.pop()
    else if (c === ',' && stack.length) stack.at(-1)!.index++
    word = /[\p{XIDC}_]/u.test(c) ? word + c : ''
  }
  const top = stack.at(-1)
  return top ? kindOf(top) : 'expr'
}

function kindOf(f: { args: ArgKind[]; index: number }): ArgKind {
  return f.args[Math.min(f.index, f.args.length - 1)] ?? 'text'
}

/** 0 = prefix, 1 = prefix of a later part, 2 = anywhere; -1 = no match. */
function score(query: string, label: string): number {
  if (!query) return 0
  const at = label.toLowerCase().indexOf(query)
  if (at <= 0) return at
  if (new RegExp(`[^\\p{L}\\p{N}]${query.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')}`, 'u').test(label.toLowerCase())) return 1
  return query.length > 1 ? 2 : -1
}

/** Completions at `caret`. `explicit` (Ctrl+Space) lists everything even before
 *  a word is typed; otherwise an empty word only offers pattern kinds. */
export function completeRevset(text: string, caret: number, src: RevsetSources, explicit = false): CompletionResult | null {
  const before = text.slice(0, caret)
  const kind = argKindAt(before)
  if (kind === null) return null
  const word = WORD.exec(before)?.[0] ?? ''
  const from = caret - word.length
  const to = caret + /^[\p{XIDC}_]*/u.exec(text.slice(caret))![0].length
  const query = word.toLowerCase()
  const lead = text.slice(0, from)
  // `exact:wo|` — the value of a pattern (but `::wo|` is the range operator).
  const patternKind = /(?:^|[^:])\b([\w-]+):$/.exec(lead)?.[1]
  const keyword = /\b(\w+)=\s*$/.exec(lead)?.[1]
  const calls = text[to] === '('

  const out: Completion[] = []
  const add = (k: CompletionKind, label: string, detail: string, insert = label, caretAt = insert.length) =>
    out.push({ kind: k, label, detail, insert, caret: caretAt })
  const addFunction = (k: CompletionKind, name: string, sig: string, doc: string) => {
    if (calls) add(k, `${name}(${sig})`, doc, name)
    else add(k, `${name}(${sig})`, doc, `${name}()`, name.length + (sig ? 1 : 2))
  }

  if (patternKind === 'after' || patternKind === 'before') {
    for (const d of DATES) add('date', d, '')
  } else if (kind === 'date') {
    for (const [p, d] of DATE_PATTERNS) add('pattern', p, d)
  } else if (kind === 'expr' && patternKind === undefined) {
    const symbolAliases = new Set<string>()
    const aliasNames = new Set<string>()
    for (const a of src.aliases) {
      const call = /^([^(]+)\((.*)\)$/.exec(a.name)
      aliasNames.add(call ? call[1] : a.name)
      if (!call) symbolAliases.add(a.name)
    }
    for (const a of src.aliases) {
      const doc = aliasDoc(a)
      const call = /^([^(]+)\((.*)\)$/.exec(a.name)
      const pat = /^([^:]+):\w+$/.exec(a.name)
      if (call) addFunction('alias', call[1], call[2], doc)
      else if (pat) add('alias', `${pat[1]}:`, doc)
      else add('alias', a.name, doc)
    }
    for (const f of REVSET_FUNCTIONS) if (!aliasNames.has(f.name)) addFunction('function', f.name, f.sig, f.doc)
    // A bookmark that shares its name with a tag goes in by function: jj
    // resolves the symbol to the tag first (remote-visibility.ts).
    const tagNames = new Set(src.tags)
    for (const b of src.bookmarks) {
      const name = symbol(b.name, symbolAliases)
      const shadowed = tagNames.has(b.name)
      if (b.local) add('bookmark', b.name, '', shadowed ? bookmarkRevset(b.name) : name)
      for (const r of b.remotes) add('remote', `${b.name}@${r}`, '',
        shadowed ? remoteBookmarkRevset(b.name, r) : `${name}@${symbol(r, symbolAliases)}`)
    }
    for (const t of src.tags) add('tag', t, '', symbol(t, symbolAliases))
    for (const w of src.workspaces) add('workspace', `${w}@`, 'working copy', `${symbol(w, symbolAliases)}@`)
  } else if (kind === 'remote' || keyword === 'remote') {
    if (keyword === undefined && patternKind === undefined) add('pattern', 'remote=', 'only these remotes')
    for (const r of src.remotes) add('remote', r, '', pattern(r, patternKind !== undefined))
  } else if (kind === 'string' || kind === 'bookmark' || kind === 'tag') {
    if (patternKind === undefined) for (const [p, d] of PATTERNS) add('pattern', p, d)
    const names = kind === 'bookmark' ? src.bookmarks.map(b => b.name) : kind === 'tag' ? src.tags : []
    for (const n of names) add(kind === 'tag' ? 'tag' : 'bookmark', n, '', pattern(n, patternKind !== undefined))
  }

  if (!query && !explicit && (kind === 'expr' || kind === 'text') && patternKind === undefined) return null
  const ranked = out
    .map((item, i) => ({ item, i, s: score(query, item.label) }))
    .filter(r => r.s >= 0)
    .sort((a, b) => a.s - b.s || a.i - b.i)
    .map(r => r.item)
  // Change IDs are spelled with k-z only; two letters keep ordinary words clear.
  if (kind === 'expr' && patternKind === undefined && /^[k-z]{2,}$/.test(query)) {
    ranked.push(...src.revisions
      .filter(r => r.id.startsWith(query))
      .slice(0, 5)
      .map(r => ({ kind: 'revision' as const, label: r.id.slice(0, 8), detail: r.description, insert: r.id.slice(0, Math.max(8, query.length)), caret: Math.max(8, query.length) })))
  }
  // Nothing left to complete: the one match is what's already there.
  if (ranked.length === 0 || (ranked.length === 1 && ranked[0].insert === text.slice(from, to))) return null
  return { from, to, items: ranked.slice(0, MAX_ITEMS) }
}

export function applyCompletion(text: string, r: CompletionResult, item: Completion): { text: string; caret: number } {
  return { text: text.slice(0, r.from) + item.insert + text.slice(r.to), caret: r.from + item.caret }
}
