// Markdown tokenizer for diffs and editors (issue #47). legacy-modes has no
// Markdown mode, and @lezer/markdown parses whole documents while DiffPanel
// hands us bare hunks with removed and added lines interleaved. So everything
// here is line-local except fences and HTML comments: an unbalanced `*` or `_`
// in a hunk can't restyle the lines after it. A hunk that STARTS inside a fence
// still reads its closer as an opener (same limit as any per-hunk grammar).
//
// Tokens map to classHighlighter's tok-* classes. None of them is an
// identifier class, so prose never becomes a symbol-hover target.

import type { StreamParser, StringStream } from '@codemirror/language'

interface MdState {
  /** Opening fence marker while inside a fenced block. */
  fence: string | null
  comment: boolean
  /** Just consumed `[text]` of an inline link; its `(url)` comes next. */
  url: boolean
}

const FENCE_OPEN = /^\s*(?:[-*+]\s+|\d+[.)]\s+|>\s?)*(`{3,}(?=[^`]*$)|~{3,})/
const INLINE: [RegExp, string | null][] = [
  [/^\\[!-/:-@[-`{-~]/, null],
  [/^(`+)(?!`).*?[^`]\1(?!`)/, 'string'],
  [/^\*\*(?=\S)(?:\\.|[^\\*]|\*(?!\*))+\*\*/, 'strong'],
  [/^\*(?=[^\s*])(?:\\.|[^\\*])+\*(?!\*)/, 'emphasis'],
  [/^~~(?=\S)[^~]+~~/, 'comment'],
  [/^<https?:\/\/[^>\s]+>/, 'url'],
  [/^https?:\/\/[^\s<>)\]]+/, 'url'],
  [/^<\/?[a-zA-Z][^<>]*>/, 'meta'],
  [/^\[\^?(?:\\.|[^\]\\[])+\](?:\[[^\]]*\])?/, 'link'],
  [/^\|/, 'punctuation'],
]
// `_` only emphasizes at a word boundary: snake_case_names stay plain.
const UNDERSCORE: [RegExp, string][] = [
  [/^__(?=\S)(?:\\.|[^\\_]|_(?!_))+__(?!\w)/, 'strong'],
  [/^_(?=[^\s_])(?:\\.|[^\\_]|_(?=\w))+_(?!\w)/, 'emphasis'],
]

function endComment(stream: StringStream, state: MdState): string {
  state.comment = !stream.skipTo('-->')
  if (state.comment) stream.skipToEnd()
  else stream.match('-->')
  return 'comment'
}

function blockStart(stream: StringStream, state: MdState): string | null {
  const fence = stream.string.match(FENCE_OPEN)
  if (fence) {
    state.fence = fence[1]
    stream.skipToEnd()
    return 'meta'
  }
  if (stream.match(/^ {0,3}#{1,6}(?=\s|$)/)) { stream.skipToEnd(); return 'heading' }
  if (stream.match(/^ {0,3}([-*_])(?:\s*\1){2,}\s*$/)) return 'meta'
  if (stream.match(/^\s*\|?\s*:?-+:?\s*(?:\|\s*:?-+:?\s*)+\|?\s*$/)) return 'punctuation'
  return null
}

export const markdownMode: StreamParser<MdState> = {
  name: 'markdown',
  startState: () => ({ fence: null, comment: false, url: false }),
  copyState: s => ({ ...s }),
  token(stream, state) {
    if (state.fence) {
      // A closer is the same character, at least as long, with nothing after it.
      const close = stream.string.match(/^[\s>]*(`{3,}|~{3,})\s*$/)?.[1]
      stream.skipToEnd()
      if (!close || close[0] !== state.fence[0] || close.length < state.fence.length) return null
      state.fence = null
      return 'meta'
    }
    if (state.comment) return endComment(stream, state)
    if (stream.sol()) {
      state.url = false
      const block = blockStart(stream, state)
      if (block) return block
    }
    if (/^[\s>]*$/.test(stream.string.slice(0, stream.pos))) {
      if (stream.eatSpace()) return null
      if (stream.match(/^>/)) return 'meta'
      if (stream.match(/^(?:[-*+]|\d+[.)])(?=\s)(?:\s+\[[ xX]\](?=\s))?/)) return 'keyword'
    }
    if (state.url) {
      state.url = false
      if (stream.match(/^\((?:[^()]|\([^()]*\))*\)/)) return 'url'
    }
    if (stream.match('<!--')) return endComment(stream, state)
    if (stream.match(/^!?\[(?:\\.|[^\]\\])*\](?=\()/)) { state.url = true; return 'link' }
    for (const [re, token] of INLINE) if (stream.match(re)) return token
    if (!/\w/.test(stream.string[stream.pos - 1] ?? '')) {
      for (const [re, token] of UNDERSCORE) if (stream.match(re)) return token
    }
    // Plain text up to the next character that could start something. A word
    // is consumed whole so a `_` inside it is never at a boundary.
    if (!stream.match(/^\w+/)) stream.next()
    return null
  },
}
