// ProseMirror schema + marked-based markdown parser/serializer.
//
// This is the "yoink" path from the doc-mode design: instead of taking
// prosemirror-markdown (which hard-couples to markdown-it + 6 transitives),
// we build the PM doc from marked's Lexer tokens (marked is already a dep)
// and hand-roll the serializer. ~300 LOC in-tree vs 9 extra packages.
//
// Round-trip is normalized, not byte-identical: list markers become `-`,
// emphasis becomes `*`, indented code becomes fenced, trailing whitespace
// is stripped. The doc-mode import flow shows the normalization diff up
// front so the rewrite is never a surprise. What the document says must not
// change: the notice promises it, and pm-schema.test.ts checks that a save
// reads back as the same document.

import { Schema, Mark, type Node, type NodeSpec, type MarkSpec } from 'prosemirror-model'
import { Lexer, type Token, type Tokens } from 'marked'

// ─── Schema ───────────────────────────────────────────────────────────────

const nodes: Record<string, NodeSpec> = {
  doc: { content: 'block+' },

  paragraph: {
    group: 'block',
    content: 'inline*',
    parseDOM: [{ tag: 'p' }],
    toDOM: () => ['p', 0],
  },

  heading: {
    group: 'block',
    content: 'inline*',
    attrs: { level: { default: 1 } },
    defining: true,
    parseDOM: [1, 2, 3, 4, 5, 6].map((level) => ({ tag: `h${level}`, attrs: { level } })),
    toDOM: (n) => [`h${n.attrs.level}`, 0],
  },

  blockquote: {
    group: 'block',
    content: 'block+',
    defining: true,
    parseDOM: [{ tag: 'blockquote' }],
    toDOM: () => ['blockquote', 0],
  },

  code_block: {
    group: 'block',
    content: 'text*',
    attrs: { lang: { default: '' } },
    marks: '',
    code: true,
    defining: true,
    parseDOM: [{ tag: 'pre', preserveWhitespace: 'full' }],
    toDOM: (n) => ['pre', { 'data-lang': n.attrs.lang }, ['code', 0]],
  },

  horizontal_rule: {
    group: 'block',
    parseDOM: [{ tag: 'hr' }],
    toDOM: () => ['hr'],
  },

  // Escape hatch for block-level constructs the schema doesn't model yet
  // (tables, raw HTML, link reference definitions). Stores the raw source
  // and serializes it back verbatim, so round-trip never loses content.
  passthrough: {
    group: 'block',
    attrs: { raw: { default: '' } },
    atom: true,
    toDOM: (n) => ['pre', { class: 'pm-passthrough' }, n.attrs.raw],
  },

  bullet_list: {
    group: 'block',
    content: 'list_item+',
    attrs: { tight: { default: true } },
    parseDOM: [{ tag: 'ul' }],
    toDOM: () => ['ul', 0],
  },

  ordered_list: {
    group: 'block',
    content: 'list_item+',
    attrs: { order: { default: 1 }, tight: { default: true } },
    parseDOM: [
      {
        tag: 'ol',
        getAttrs: (dom) => ({ order: +((dom as HTMLElement).getAttribute('start') ?? 1) }),
      },
    ],
    toDOM: (n) => ['ol', n.attrs.order === 1 ? {} : { start: n.attrs.order }, 0],
  },

  list_item: {
    content: 'paragraph block*',
    attrs: { task: { default: false }, checked: { default: false } },
    defining: true,
    parseDOM: [{ tag: 'li' }],
    toDOM: () => ['li', 0],
  },

  hard_break: {
    group: 'inline',
    inline: true,
    selectable: false,
    parseDOM: [{ tag: 'br' }],
    toDOM: () => ['br'],
  },

  image: {
    group: 'inline',
    inline: true,
    attrs: { src: { default: '' }, alt: { default: '' }, title: { default: null } },
    draggable: true,
    parseDOM: [
      {
        tag: 'img[src]',
        getAttrs: (dom) => ({
          src: (dom as HTMLElement).getAttribute('src'),
          alt: (dom as HTMLElement).getAttribute('alt') ?? '',
          title: (dom as HTMLElement).getAttribute('title'),
        }),
      },
    ],
    toDOM: (n) => {
      const src = String(n.attrs.src ?? '')
      const safe = SAFE_LINK_SCHEME.test(src) ? src : ''
      return ['img', { src: safe, alt: n.attrs.alt, title: n.attrs.title }]
    },
  },

  table: {
    group: 'block',
    content: 'table_row+',
    isolating: true,
    parseDOM: [{ tag: 'table' }],
    toDOM: () => ['table', ['tbody', 0]],
  },
  table_row: {
    content: 'table_cell+',
    parseDOM: [{ tag: 'tr' }],
    toDOM: () => ['tr', 0],
  },
  table_cell: {
    content: 'inline*',
    attrs: { header: { default: false }, align: { default: null } },
    isolating: true,
    parseDOM: [
      { tag: 'th', getAttrs: () => ({ header: true }) },
      { tag: 'td', getAttrs: () => ({ header: false }) },
    ],
    toDOM: (n) => [
      n.attrs.header ? 'th' : 'td',
      n.attrs.align ? { style: `text-align:${n.attrs.align}` } : {},
      0,
    ],
  },

  text: { group: 'inline' },
}

const marks: Record<string, MarkSpec> = {
  em: {
    parseDOM: [{ tag: 'em' }, { tag: 'i' }],
    toDOM: () => ['em', 0],
  },
  strong: {
    parseDOM: [{ tag: 'strong' }, { tag: 'b' }],
    toDOM: () => ['strong', 0],
  },
  code: {
    excludes: '_',
    parseDOM: [{ tag: 'code' }],
    toDOM: () => ['code', 0],
  },
  del: {
    parseDOM: [{ tag: 'del' }, { tag: 's' }],
    toDOM: () => ['del', 0],
  },
  link: {
    attrs: { href: { default: '' }, title: { default: null } },
    inclusive: false,
    parseDOM: [
      {
        tag: 'a[href]',
        getAttrs: (dom) => ({
          href: (dom as HTMLElement).getAttribute('href'),
          title: (dom as HTMLElement).getAttribute('title'),
        }),
      },
    ],
    // toDOM bypasses the DOMPurify path that markdown-render.ts uses, so we
    // gate schemes here. Reviewing an untrusted .md (cloned repo, attacker PR)
    // with [x](javascript:...) would otherwise be a click-to-XSS. The unsafe
    // href is preserved in attrs so serializeMarkdown round-trips it; only
    // the rendered DOM is neutered.
    toDOM: (m) => {
      const href = String(m.attrs.href ?? '')
      const safe = SAFE_LINK_SCHEME.test(href) ? href : '#'
      return ['a', { href: safe, title: m.attrs.title, rel: 'noopener noreferrer nofollow' }, 0]
    },
  },
  // Inline HTML (`<span title="…">`, `<kbd>`, `<!-- … -->`), kept as the text
  // it is so a save writes it back byte for byte: escaped like prose, a `_` or
  // `*` in it grew a backslash on every save. Also an escape the serializer
  // wouldn't write again (`\[^1]`, see inlineNodes). Not inclusive, so text typed
  // after a tag isn't raw too. Parsed back from its own span, so a copy and
  // paste inside the editor keeps it (rendered as text, never as HTML: the
  // span holds the source).
  raw_html: {
    inclusive: false,
    parseDOM: [{ tag: 'span.pm-raw-html' }],
    toDOM: () => ['span', { class: 'pm-raw-html' }, 0],
  },
}

const SAFE_LINK_SCHEME = /^(?:https?:|mailto:|#|\.{0,2}\/)/i

export const docSchema = new Schema({ nodes, marks })

// ─── Parse: marked tokens → PM doc ────────────────────────────────────────

const s = docSchema

// One footnote reference, or two side by side (`[^1][^2]` reads as a full
// reference link when `[^2]: …` is a link definition to marked).
const FOOTNOTE_REF = /^(?:\[\^[^\]\s]+\]){1,2}$/

function inlineNodes(tokens: Token[] | undefined, activeMarks: readonly Mark[] = []): Node[] {
  const out: Node[] = []
  const toks = tokens ?? []
  const inLink = activeMarks.some((m) => m.type.name === 'link')
  for (const [i, tok] of toks.entries()) {
    // `\[^1]` is text, which written bare (see FOOTNOTE) would be a footnote
    // reference, or at a line start a definition: kept as the source it is.
    // Not in a link's text, where the serializer escapes every `[`.
    // `[\^1]` too: the `[` before it goes with it.
    if (tok.type === 'escape' && !inLink) {
      const after = textAfter(toks, i)
      if (tok.text === '[' && FOOTNOTE.test('[' + after)) {
        out.push(s.text(tok.raw, [...activeMarks, s.mark('raw_html')]))
        continue
      }
      const prev = out.at(-1)
      if (tok.text === '^' && FOOTNOTE.test('[^' + after) && prev?.isText && prev.text!.endsWith('[') && Mark.sameSet(prev.marks, Mark.setFrom(activeMarks))) {
        out.pop()
        if (prev.text!.length > 1) out.push(s.text(prev.text!.slice(0, -1), prev.marks))
        out.push(s.text('[' + tok.raw, [...activeMarks, s.mark('raw_html')]))
        continue
      }
    }
    switch (tok.type) {
      case 'text':
      case 'escape': {
        const t = tok as Tokens.Text
        // marked sometimes nests inline tokens under a `text` wrapper (e.g. in
        // tight list items); recurse if so, otherwise emit the literal text.
        if ('tokens' in t && t.tokens && t.tokens.length) {
          out.push(...inlineNodes(t.tokens, activeMarks))
        } else if (t.text) {
          out.push(s.text(t.text, activeMarks))
        }
        break
      }
      case 'strong':
        out.push(...inlineNodes((tok as Tokens.Strong).tokens, [...activeMarks, s.mark('strong')]))
        break
      case 'em':
        out.push(...inlineNodes((tok as Tokens.Em).tokens, [...activeMarks, s.mark('em')]))
        break
      case 'del':
        out.push(...inlineNodes((tok as Tokens.Del).tokens, [...activeMarks, s.mark('del')]))
        break
      case 'codespan': {
        const t = tok as Tokens.Codespan
        if (t.text) out.push(s.text(t.text, [...activeMarks, s.mark('code')]))
        break
      }
      case 'link': {
        const t = tok as Tokens.Link
        // `[^1]: Note.` is a valid link reference definition to marked (one
        // word is a destination), so `[^1]` resolves as a reference link —
        // which the serializer wrote inline, `[^1](Note.)`. It is a footnote
        // reference (markdown-render's, GitHub's): keep it as text.
        if (FOOTNOTE_REF.test(t.raw)) {
          out.push(s.text(t.raw, activeMarks))
          break
        }
        const link = s.mark('link', { href: t.href, title: t.title ?? null })
        out.push(...inlineNodes(t.tokens, [...activeMarks, link]))
        break
      }
      case 'br':
        // With the marks around it, so a break inside `*a\` + `b*` stays inside
        // the em and one between `*a*\` + `*b*` doesn't (see serializeInline).
        out.push(s.node('hard_break', null, [], activeMarks))
        break
      case 'image': {
        const t = tok as Tokens.Image
        // marked's alt keeps backslash escapes other than \[ and \]; the
        // serializer escapes the alt again, so `\*` grew a backslash per save.
        const alt = (t.text ?? '').replace(/\\([!-/:-@[-`{-~])/g, '$1')
        out.push(s.node('image', { src: t.href, alt, title: t.title ?? null }, [], activeMarks))
        break
      }
      case 'checkbox':
        // GFM task checkbox — captured as list_item attrs at the block level;
        // marked nests it inside the paragraph's inline tokens for loose lists.
        break
      case 'html':
        if (tok.raw) out.push(s.text(tok.raw, [...activeMarks, s.mark('raw_html')]))
        break
      default:
        // unknown inline: keep raw source so it round-trips
        if (tok.raw) out.push(s.text(tok.raw, activeMarks))
    }
  }
  return out
}

// The text after the token at index i (an escape's character, not its
// backslash), enough of it for FOOTNOTE: up to the next token that isn't text,
// which is what the serializer's own FOOTNOTE test sees (a text node's text).
// Past it, the source isn't what a save writes: a bare URL is written
// `[url](url)`, and a `\[^1]` kept as text before it (FOOTNOTE refuses
// `[^1][`) lost its backslash on the next save.
function textAfter(tokens: Token[], i: number): string {
  let text = ''
  for (let j = i + 1; j < tokens.length && text.length < 256; j++) {
    const t = tokens[j]
    if (t.type !== 'escape' && t.type !== 'text') break
    text += (t as Tokens.Text).text
  }
  return text
}

function blockNodes(tokens: Token[]): Node[] {
  const out: Node[] = []
  for (const tok of tokens) {
    switch (tok.type) {
      case 'space':
        break
      case 'heading': {
        const t = tok as Tokens.Heading
        out.push(s.node('heading', { level: t.depth }, inlineNodes(t.tokens)))
        break
      }
      case 'paragraph':
        out.push(s.node('paragraph', null, inlineNodes((tok as Tokens.Paragraph).tokens)))
        break
      case 'blockquote': {
        // An empty quote (a line holding only `>`) has no blocks, which the
        // schema refuses: the whole file failed to open.
        const children = blockNodes((tok as Tokens.Blockquote).tokens)
        out.push(s.node('blockquote', null, children.length ? children : [s.node('paragraph')]))
        break
      }
      case 'code': {
        const t = tok as Tokens.Code
        // marked keeps the last line's newline in an indented block that ends
        // the file ("    a\n" → "a\n"); the serializer adds its own before
        // the fence, so the block grew a blank line on every save.
        // A fenced block whose last line is blank comes back with one newline
        // more than its lines ("```\na\n\n```" → "a\n\n"), and an empty
        // block wrote back with a blank line: both grew a line per save.
        const text = t.codeBlockStyle === 'indented' ? t.text.replace(/\n+$/, '') : t.text.replace(/\n$/, '')
        const content = text ? [s.text(text)] : []
        out.push(s.node('code_block', { lang: t.lang ?? '' }, content))
        break
      }
      case 'hr':
        out.push(s.node('horizontal_rule'))
        break
      case 'table': {
        const t = tok as Tokens.Table
        const cell = (c: Tokens.TableCell, i: number, header: boolean) =>
          s.node('table_cell', { header, align: t.align[i] ?? null }, inlineNodes(c.tokens))
        const rows = [
          s.node('table_row', null, t.header.map((c, i) => cell(c, i, true))),
          ...t.rows.map((r) => s.node('table_row', null, r.map((c, i) => cell(c, i, false)))),
        ]
        out.push(s.node('table', null, rows))
        break
      }
      case 'list': {
        const t = tok as Tokens.List
        const items = t.items.map((it) => {
          // GFM task checkbox arrives as a leading `checkbox` token; lift it
          // into list_item attrs and drop it from the block stream.
          const body = it.tokens.filter((c) => c.type !== 'checkbox')
          const children = blockNodes(body)
          if (children.length === 0 || children[0].type.name !== 'paragraph') {
            children.unshift(s.node('paragraph'))
          }
          return s.node('list_item', { task: !!it.task, checked: !!it.checked }, children)
        })
        const listType = t.ordered ? 'ordered_list' : 'bullet_list'
        const attrs = t.ordered
          ? { order: typeof t.start === 'number' ? t.start : 1, tight: !t.loose }
          : { tight: !t.loose }
        out.push(s.node(listType, attrs, items))
        break
      }
      case 'text': {
        // Tight list items contain a block-level `text` token whose `.tokens`
        // are the inline content. Treat as a paragraph.
        const t = tok as Tokens.Text
        out.push(s.node('paragraph', null, inlineNodes(t.tokens ?? [{ ...t, tokens: undefined }])))
        break
      }
      default:
        // html, def, unknown: opaque round-trip
        out.push(s.node('passthrough', { raw: tok.raw }))
    }
  }
  return out
}

// YAML (`---`) or TOML (`+++`) front matter: the metadata block at the top of
// a page that site generators (Jekyll, Hugo, Docusaurus, MkDocs) read and
// markdown doesn't know. Lexed as markdown, `---` is a rule and the lines up to
// the closing `---` a setext heading, which the serializer wrote back as
// `## title: …`. Kept verbatim instead. A first line that is blank means a rule
// followed by a paragraph, not front matter. The closing line is the opening
// one's kind (a `---` inside a TOML string closes nothing). `+++` opens nothing
// in markdown, so TOML needs no more. `---` is a rule, and taking a page that
// opens with one for front matter hides what follows from the rest of the page
// (a link definition, a fence): so every line must be shaped like YAML (a key,
// which may hold colons, a comment, a list item, an indented or blank line, a
// flow collection's closing bracket), the first that isn't blank or a comment a
// key (front matter is a mapping), and no fence may open before the closing
// `---`, where the match would end inside a code block. A block scalar's lines
// (`key: |`, then lines indented further) are its text, fences included. Valid
// YAML of another shape (a quoted string's continuation at the start of a
// line) reads as markdown.
const TOML_FRONT_MATTER = /^\uFEFF?\+\+\+[ \t]*\n(?![ \t]*\n)(?:[\s\S]*?\n)?\+\+\+[ \t]*(?:\n|$)/
const YAML_FRONT_MATTER = /^\uFEFF?---[ \t]*\n(?![ \t]*\n)([\s\S]*?\n)?(?:---|\.\.\.)[ \t]*(?:\n|$)/
const YAML_LINE = /^(?:[ \t]*$|[ \t]|#|-(?:[ \t]|$)|[\]}]|[^\s#].*?:(?:[ \t]|$))/
const YAML_KEY = /^[ \t]*[^\s#-].*?:(?:[ \t]|$)/
const FENCE_LINE = /^ {0,3}(?:`{3,}|~{3,})/
const BLOCK_SCALAR = /(?::|^[ \t]*-)[ \t]+[|>][-+0-9]*[ \t]*(?:#.*)?$/

function frontMatter(src: string): string | null {
  const toml = TOML_FRONT_MATTER.exec(src)
  if (toml) return toml[0]
  const m = YAML_FRONT_MATTER.exec(src)
  if (!m) return null
  const lines = (m[1] ?? '').split('\n').slice(0, -1)
  const first = lines.find((l) => !/^[ \t]*(?:#|$)/.test(l))
  if (lines.length > 0 && !(first !== undefined && YAML_KEY.test(first))) return null
  let scalar = -1 // the indent of the key whose block scalar the lines are in
  for (const l of lines) {
    const indent = /^[ \t]*/.exec(l)![0].length
    if (scalar >= 0 && (indent > scalar || indent === l.length)) continue
    scalar = BLOCK_SCALAR.test(l) && l[indent] !== '#' ? indent : -1
    if (!YAML_LINE.test(l) || FENCE_LINE.test(l)) return null
  }
  return m[0]
}

export function parseMarkdown(md: string): Node {
  // marked normalizes line endings itself; the front matter match needs them too.
  const src = md.replace(/\r\n?/g, '\n')
  const fm = frontMatter(src)
  // Use a fresh Lexer instance — markdown-render.ts configures the module-level
  // `marked` singleton with footnote/stamp extensions we don't want here.
  const tokens = new Lexer({ gfm: true }).lex(fm ? src.slice(fm.length) : src)
  const blocks = blockNodes(tokens)
  if (fm) blocks.unshift(s.node('passthrough', { raw: fm }))
  if (blocks.length === 0) blocks.push(s.node('paragraph'))
  return s.node('doc', null, blocks)
}

// ─── Serialize: PM doc → markdown ─────────────────────────────────────────

const MARK_DELIM: Record<string, (m: Mark, open: boolean, text: string) => string> = {
  strong: () => '**',
  em: () => '*',
  del: () => '~~',
  code: (_m, open, text) => {
    // Use enough backticks to not collide with content; pad with one space when
    // content starts/ends with a backtick (CommonMark would otherwise merge
    // delimiter+content into one run).
    let n = 1
    const re = /`+/g
    let mt: RegExpExecArray | null
    while ((mt = re.exec(text))) if (mt[0].length >= n) n = mt[0].length + 1
    const ticks = '`'.repeat(n)
    const pad = text.startsWith('`') || text.endsWith('`') ? ' ' : ''
    return open ? ticks + pad : pad + ticks
  },
  link: (m, open) => (open ? '[' : `](${fmtHref(m.attrs.href)}${fmtTitle(m.attrs.title)})`),
  raw_html: () => '',
}

// Wrap href in <...> if it contains chars that would terminate a bare
// destination (space, control, unbalanced parens). Escape `"` in titles.
function fmtHref(href: unknown): string {
  const s = String(href ?? '')
  return /[\s<>]/.test(s) ? `<${s.replace(/[<>]/g, c => '\\' + c)}>` : s
}
function fmtTitle(title: unknown): string {
  if (title == null || title === '') return ''
  return ` "${String(title).replace(/"/g, '\\"')}"`
}

// Escape only what would actually change parse meaning. CommonMark: `*` can
// flank anywhere; `_` only flanks at word boundaries (intraword `change_id` is
// safe, `_word_` and `__dunder__` are not). `[` starts a link, `]` alone is
// inert — but ends a link's text early, so inside one it is escaped too. A
// footnote reference `[^1]` (markdown-render's, and GitHub's) is left as it is
// outside a link: escaped, it is no longer one. Not before `(` or a `[` other
// than another footnote's, which would make it a link. `~~` (GFM strike) only
// when doubled. `<` only before what would make it a tag, a comment or an
// autolink, all of which a `>` must follow (gtAfter: one does, in the block's
// later text). lineStarts false: the text is in a table cell, an ATX heading or an
// image's alt, where no line can open a block.
const WORD = /[A-Za-z0-9]/
const FOOTNOTE = /^\[\^[^\]\s]+\](?!\(|\[(?!\^))/
function escapeInline(text: string, atLineStart: boolean, inLink = false, lineStarts = true, gtAfter = false): string {
  let t = ''
  for (let i = 0; i < text.length; i++) {
    const c = text[i]
    if (c === '[' && !inLink && FOOTNOTE.test(text.slice(i))) {
      t += c
    } else if (c === '\\' || c === '`' || c === '*' || c === '[' || (c === ']' && inLink)) {
      t += '\\' + c
    } else if (c === '_') {
      const intraword = WORD.test(text[i - 1] ?? '') && WORD.test(text[i + 1] ?? '')
      t += intraword ? '_' : '\\_'
    } else if (c === '~' && text[i + 1] === '~') {
      t += '\\~'
    } else if (c === '<' && /[A-Za-z/!?]/.test(text[i + 1] ?? '') && (gtAfter || text.includes('>', i + 1))) {
      // Text, not a tag: `\<rev>` (or a typed `<rev>`) written bare is an
      // HTML tag to the next reader, which GitHub drops with its word.
      t += '\\<'
    } else {
      t += c
    }
  }
  // Every line of the text, not just the paragraph's first: a soft line break
  // (or a hard break, see serializeInline) puts the next line at the start too.
  if (!lineStarts) return t
  return t.split('\n').map((ln, i) => (i > 0 || atLineStart ? escapeLineStart(ln) : ln)).join('\n')
}

// A line that would open a block when the paragraph is read again: an ATX
// heading, a block quote, a list item, a setext underline or thematic break, or
// an HTML block, which `<!--` or `<div` opens with no `>` to follow (`*`, `_`,
// `` ` `` and `~~` are escaped wherever they are). The escape goes on
// punctuation — `\1.` is not an escape, it is a literal backslash.
function escapeLineStart(line: string): string {
  const [, indent, rest] = /^( {0,3})([\s\S]*)$/.exec(line)!
  if (/^(?:#{1,6}(?:[ \t]|$)|>|[-+](?:[ \t]|$)|(?:=+|-+)[ \t]*$|<[A-Za-z/!?])/.test(rest)) return indent + '\\' + rest
  const ordered = /^\d{1,9}(?=[.)](?:[ \t]|$))/.exec(rest)
  if (ordered) return indent + ordered[0] + '\\' + rest.slice(ordered[0].length)
  return line
}

// Inline HTML that opens an HTML block at the start of a line, even one inside
// a paragraph: CommonMark's kinds 1 to 6 (marked's list of block tags adds meta).
// Indented four spaces, such a line goes on with the paragraph instead (an
// indented code block can't interrupt one), and the indent is dropped on read.
const HTML_BLOCK_START = new RegExp(
  '^<(?:(?:script|pre|style|textarea)(?:[\\s>]|$)|!--|\\?|![A-Za-z]|!\\[CDATA\\[|/?(?:' +
    'address|article|aside|base|basefont|blockquote|body|caption|center|col|colgroup|dd|details|dialog|dir|div|dl|dt|' +
    'fieldset|figcaption|figure|footer|form|frame|frameset|h[1-6]|head|header|hr|html|iframe|legend|li|link|main|menu|' +
    'menuitem|meta|nav|noframes|ol|optgroup|option|p|param|search|section|summary|table|tbody|td|tfoot|th|thead|title|' +
    'tr|track|ul)(?:[\\s>]|/>|$))',
  'i',
)

// gtAfter: a `>` is written after the image (see serializeInline); the alt's
// `<` also sees its own destination's and title's. lineStarts: the alt can
// span lines of a paragraph, whose starts it then escapes as text's.
function imageMarkdown(a: Node['attrs'], gtAfter = false, lineStarts = false): string {
  const dest = `(${fmtHref(a.src)}${fmtTitle(a.title)})`
  return `![${escapeInline(a.alt ?? '', false, true, lineStarts, gtAfter || dest.includes('>'))}]${dest}`
}

// Emphasis and strikethrough: a delimiter with whitespace on its inner side
// opens or closes nothing (`**bold **` is literal asterisks, `* a*` a list
// item), so whitespace at the edge of their text is written outside them.
const isFlanking = (m: Mark) => m.type.name === 'em' || m.type.name === 'strong' || m.type.name === 'del'
const LEADING_SPACE = /^\s+/
const TRAILING_SPACE = /\s+$/
// How much of the end of the output serializeInline keeps at hand. A line
// start further back than this is 4 or more columns in, where nothing opens a
// block (see atLineStart).
const TAIL = 16
// The columns whitespace takes, a tab going on to the next multiple of 4.
function columns(ws: string): number {
  let c = 0
  for (const ch of ws) c = ch === '\t' ? c + 4 - (c % 4) : c + 1
  return c
}

// Whitespace starting a line, which a read drops, is written back where marked
// keeps it as text: in a list item's paragraph, up to 3 columns beyond the
// item's indentation. inItem: the text is such a paragraph, whose lines after a
// soft break keep it. firstLine: how many columns its first line keeps (see
// serializeBlocks).
function serializeInline(parent: Node, lineStarts = true, inItem = false, firstLine = 0): string {
  let out = ''
  // out's last characters. Reading the end of `out` itself (endsWith, slice)
  // flattens the string being built, a copy of all of it per inline node:
  // saving one paragraph of 25k nodes took seconds.
  let tail = ''
  // The run of backslashes ending out, however long: whether out ends in a
  // `!` that no backslash escapes (guardBang), and whether the last line break
  // written is a hard one (`\` and a newline, an odd run before it).
  let backslashes = 0
  let bareBang = false
  let hardLine = false
  let broken = false // a line break is written
  const escaped = (s: string, end: number) => {
    let run = 0
    while (run < end && s[end - 1 - run] === '\\') run++
    return (run === end ? run + backslashes : run) % 2 === 1
  }
  const write = (s: string) => {
    if (!s) return
    bareBang = s.endsWith('!') && !escaped(s, s.length - 1)
    const nl = s.lastIndexOf('\n')
    if (nl >= 0) {
      hardLine = escaped(s, nl)
      broken = true
    }
    let run = 0
    while (run < s.length && s[s.length - 1 - run] === '\\') run++
    backslashes = run === s.length ? backslashes + run : run
    out += s
    tail = s.length >= TAIL ? s.slice(-TAIL) : (tail + s).slice(-TAIL)
  }
  // At the start of the block, or of a line, with only spaces or tabs written
  // on it so far (never 4 columns of them: see writeText).
  const atLineStart = () => (out.length > TAIL ? /\n[ \t]*$/ : /(?:^|\n)[ \t]*$/).test(tail)
  // Text other than code and inline HTML, its whitespace included, written as
  // it is, except whitespace starting a line beyond what the line keeps (see
  // inItem): 4 columns open an indented code block on a block's first line, and
  // after a hard break marked drops any.
  const writeText = (s: string) => {
    if (atLineStart()) {
      const lead = /^[ \t]*/.exec(s)![0]
      const keep = !broken ? firstLine : inItem && !hardLine ? 3 : 0
      if (columns(/[ \t]*$/.exec(tail)![0] + lead) > keep) s = s.slice(lead.length)
    }
    write(s.replace(/\n([ \t]+)/g, (line, ws: string) => (inItem && columns(ws) <= 3 ? line : '\n')))
  }
  let active: readonly Mark[] = []
  // close-side delimiter per active mark — computed at open time so the code
  // mark's backtick count (which depends on content) matches on both sides.
  let closeDelim: string[] = []
  let openDelim: string[] = []
  // What isn't written yet, in the order it will be: whitespace (the end of
  // the last text, a hard break, the start of the next), then the opening
  // delimiters of the emphasis marks opened since, active[written..]. Content
  // writes all of it; an emphasis closing goes before the whitespace, and one
  // closing before any content writes nothing (its text was all whitespace).
  let space = ''
  let written = 0
  // Spaces starting a line are dropped, as a read drops them.
  const flush = () => {
    if (atLineStart()) space = space.replace(/^[ \t]+/, '')
    if (space) write(space.replace(/\n[ \t]+$/, '\n'))
    space = ''
    for (; written < active.length; written++) write(openDelim[written])
  }
  const close = (upto: number) => {
    for (let i = Math.min(written, active.length) - 1; i >= upto; i--) {
      if (!isFlanking(active[i])) {
        if (space) write(space)
        space = ''
      }
      write(closeDelim[i])
    }
    active = active.slice(0, upto)
    closeDelim = closeDelim.slice(0, upto)
    openDelim = openDelim.slice(0, upto)
    written = Math.min(written, upto)
  }
  // A literal `!` immediately before a `[` that we emit (link open or image)
  // would re-parse as an image; retroactively escape it. It is escaped already
  // after an odd run of backslashes (`\\!` is a backslash, then a bare `!`).
  const guardBang = () => {
    flush()
    if (bareBang) {
      out = out.slice(0, -1) + '\\!'
      tail = (tail.slice(0, -1) + '\\!').slice(-TAIL)
      bareBang = false
      backslashes = 0
    }
  }
  // How many siblings after index i also carry m (its copy-th copy: a mark can
  // be there twice): the further a mark runs, the further out it opens, so
  // `[**a** b](u)` stays one link and `[*_a_ b*](u)`'s inner em opens inside it.
  const copies = (marks: readonly Mark[], m: Mark) => marks.filter((x) => x.eq(m)).length
  const reach = (m: Mark, i: number, copy: number) => {
    let j = i + 1
    while (j < parent.childCount && copies(parent.child(j).marks, m) > copy) j++
    return j - i
  }
  // Whether what is written after the child at index i's text holds a `>`
  // (later text, an image, a link's destination or title, its own link's
  // included): without one, no `<` before it can open a tag, a comment or an
  // autolink.
  const linkCloses = (c: Node) => c.marks.map((m) => (m.type.name === 'link' ? MARK_DELIM.link(m, false, '') : '')).join('')
  const gtAfter: boolean[] = []
  for (let i = parent.childCount - 1, seen = false; i >= 0; i--) {
    const c = parent.child(i)
    const closes = linkCloses(c).includes('>')
    gtAfter[i] = seen || closes
    seen ||= closes || (c.type.name === 'image' ? imageMarkdown(c.attrs) : c.text ?? '').includes('>')
  }
  // next's marks besides the first n active ones, each of which must match one
  // of them: a mark can be there twice (`*_a_*` is an em in an em), and each
  // copy is a delimiter of its own. null when one doesn't match.
  const besides = (next: readonly Mark[], n: number): Mark[] | null => {
    const left = [...next]
    for (let i = 0; i < n; i++) {
      const j = left.findIndex((m) => m.eq(active[i]))
      if (j < 0) return null
      left.splice(j, 1)
    }
    return left
  }
  // Code and inline HTML are written as they are: a mark opened inside them
  // would be read as their text, or (HTML has no delimiter) nest inside it and
  // be closed and reopened where it ends. So they open innermost.
  const isVerbatim = (m: Mark) => m.type.name === 'code' || m.type.name === 'raw_html'
  // The active marks the next content keeps, outermost first, whatever their
  // order in the schema: a link stays open around an em or a code span in its
  // text (closed and reopened, `[a *b*](u)` was three links). Code and inline
  // HTML hold no markup and a code span no line break, so they close before
  // either.
  const kept = (next: readonly Mark[], lineBreak: boolean) => {
    let keep = 0
    while (keep < active.length && besides(next, keep + 1)) keep++
    const v = active.findIndex(isVerbatim)
    if (v < 0 || v >= keep) return keep
    return besides(next, keep)!.length > 0 || lineBreak ? v : keep
  }
  parent.forEach((child, _offset, index) => {
    if (child.type.name === 'hard_break') {
      // Only the marks around the break and after it stay open: `*a*\` + `*b*`
      // written as one em, `*a\` + `b*`, is another document.
      const next = index + 1 < parent.childCount ? parent.child(index + 1).marks : []
      const both = next.filter((m) => child.marks.some((b) => b.eq(m)))
      close(kept(both, true))
      space += '\\\n'
      return
    }
    const marks = child.marks
    close(kept(marks, false))
    const raw = marks.some((m) => m.type.name === 'raw_html')
    const verbatim = raw || marks.some((m) => m.type.name === 'code')
    let text = child.text ?? ''
    const opening = besides(marks, active.length)!
      .map((m, order, all) => {
        const copy = copies(active, m) + copies(all.slice(0, order), m)
        return { m, order, copy, r: isVerbatim(m) ? -1 : reach(m, index, copy) }
      })
      .sort((a, b) => b.r - a.r || a.order - b.order)
    // Leading whitespace goes before emphasis that hasn't begun, unless a link
    // (or code, inline HTML) opens here too: its text begins with it.
    if (!verbatim && (written < active.length || opening.some(({ m }) => isFlanking(m))) && opening.every(({ m }) => isFlanking(m))) {
      const lead = LEADING_SPACE.exec(text)?.[0] ?? ''
      text = text.slice(lead.length)
      space += lead
    }
    for (const { m, copy, r } of opening) {
      if (m.type.name === 'link') guardBang()
      let open = MARK_DELIM[m.type.name](m, true, child.text ?? '')
      let shut = MARK_DELIM[m.type.name](m, false, child.text ?? '')
      // Emphasis inside emphasis of its own kind (`*_a_*`) takes the other
      // delimiter: two `*` side by side read as one run, bold. `_` can't open
      // after a letter or digit, nor close before one (the outer mark going on
      // into the text after it), where the `*` stays.
      const outer = active.findLastIndex((a) => a.type === m.type)
      const after = parent.maybeChild(index + r)
      // Whitespace ending the mark's text is written after it.
      const spaced = TRAILING_SPACE.test(parent.maybeChild(index + r - 1)?.text ?? '')
      const glued = !spaced && !!after?.isText && copies(after.marks, m) >= copy && WORD.test(after.text![0])
      const before = written < active.length ? openDelim.at(-1)! : space || tail
      if ((m.type.name === 'em' || m.type.name === 'strong') && outer >= 0 && closeDelim[outer][0] === '*' && !WORD.test(before.slice(-1)) && !glued) {
        open = shut = open.replace(/\*/g, '_')
      }
      closeDelim.push(shut)
      openDelim.push(open)
      active = [...active, m]
      if (!isFlanking(m)) flush()
    }
    if (child.type.name === 'image') {
      guardBang()
      write(imageMarkdown(child.attrs, gtAfter[index], lineStarts))
      return
    }
    const trail = verbatim ? '' : TRAILING_SPACE.exec(text)?.[0] ?? ''
    const body = text.slice(0, text.length - trail.length)
    if (body) {
      flush()
      // Inline HTML starting a line after a break, where it would open an HTML
      // block: indented, it goes on with the paragraph (HTML_BLOCK_START).
      if (raw && lineStarts && /\n[ \t]*$/.test(tail) && HTML_BLOCK_START.test(body)) write('    ')
      const inLink = marks.some((m) => m.type.name === 'link')
      // At the start of the block, or of a line after a hard break.
      if (verbatim) write(body)
      else writeText(escapeInline(body, atLineStart(), inLink, lineStarts, gtAfter[index]))
    }
    // Whitespace waits only where an emphasis delimiter may be written next to
    // it. Any other text's is written with the rest of its text: held, the
    // indentation marked keeps in a list item was dropped before a code span, a
    // link or emphasis, and kept before plain text.
    if (marks.some(isFlanking)) space += trail
    else if (trail) {
      flush()
      writeText(trail)
    }
  })
  close(0)
  if (space) write(space)
  // Hard breaks ending a block (Shift+Enter last, with or without spaces after)
  // break nothing: written, they leave a literal backslash, which the next save
  // doubles, or a blank line that ends a setext heading early.
  return out.replace(/(?:\\\n[ \t]*)+$/, '')
}

function prefixLines(text: string, first: string, rest: string): string {
  const lines = text.split('\n')
  return lines.map((ln, i) => (i === 0 ? first : rest) + ln).join('\n')
}

// alt: the block directly follows a list of its own kind. Two such lists are
// two lists only while their markers differ (`-` then `*`, `.` then `)`);
// written the same, they read back as one.
function serializeBlock(node: Node, alt = false, inItem = false, firstLine = 0): string {
  switch (node.type.name) {
    case 'paragraph':
      return serializeInline(node, true, inItem, firstLine)
    case 'heading': {
      const level = node.attrs.level as number
      const flat = serializeInline(node, false)
      // A setext heading can span lines; an ATX one ends at its line, so the
      // rest would become a paragraph. Levels 1–2 keep setext form, whose
      // lines are read as a paragraph's, unless a line is blank (it would end
      // the heading); deeper ones (only an edit puts a newline there) join the
      // lines.
      if (flat.includes('\n') && level <= 2 && !/^[ \t]*$/m.test(flat)) {
        return serializeInline(node) + '\n' + (level === 1 ? '===' : '---')
      }
      // A trailing run of `#` after a space is the optional closing sequence
      // that a re-read strips from the text: escape it.
      return '#'.repeat(level) + ' ' + flat.replace(/\\?\n/g, ' ').replace(/^[ \t]+|[ \t]+$/g, '').replace(/(^|[ \t])(#+)$/, '$1\\$2')
    }
    case 'blockquote': {
      const inner = serializeBlocks(node)
      return prefixLines(inner, '> ', '> ')
    }
    case 'code_block': {
      const text = node.textContent
      let fence = '```'
      const re = /^`{3,}/gm
      let mt: RegExpExecArray | null
      while ((mt = re.exec(text))) if (mt[0].length >= fence.length) fence = '`'.repeat(mt[0].length + 1)
      return text ? `${fence}${node.attrs.lang ?? ''}\n${text}\n${fence}` : `${fence}${node.attrs.lang ?? ''}\n${fence}`
    }
    case 'horizontal_rule':
      return '---'
    case 'table': {
      const rows: string[][] = []
      const align: (string | null)[] = []
      node.forEach((row, _o, ri) => {
        const cells: string[] = []
        row.forEach((cell, _co, ci) => {
          // GFM cells can't contain `|` unescaped; serializeInline doesn't
          // know it's in a table, so post-escape. A row is one line: a hard
          // break is written as `<br>` (it split the row in two).
          cells.push(serializeInline(cell, false).replace(/\\\n/g, '<br>').replace(/\n/g, ' ').replace(/\|/g, '\\|'))
          if (ri === 0) align.push(cell.attrs.align)
        })
        rows.push(cells)
      })
      const sep = align.map((a) =>
        a === 'left' ? ':---' : a === 'right' ? '---:' : a === 'center' ? ':---:' : '---',
      )
      const fmt = (r: string[]) => '| ' + r.join(' | ') + ' |'
      return [fmt(rows[0]), fmt(sep), ...rows.slice(1).map(fmt)].join('\n')
    }
    case 'bullet_list':
    case 'ordered_list': {
      const ordered = node.type.name === 'ordered_list'
      const start = ordered ? (node.attrs.order ?? 1) : 0
      const tight = node.attrs.tight !== false
      const parts: string[] = []
      node.forEach((item, _off, i) => {
        const bullet = ordered ? `${start + i}${alt ? ')' : '.'} ` : alt ? '* ' : '- ' // see markerWidth
        const marker = bullet + (item.attrs.task ? (item.attrs.checked ? '[x] ' : '[ ] ') : '')
        const indent = ' '.repeat(bullet.length)
        const inner = serializeBlocks(item, tight ? '\n' : '\n\n', true)
        parts.push(prefixLines(inner, marker, indent))
      })
      return parts.join(tight ? '\n' : '\n\n')
    }
    case 'passthrough':
      return node.attrs.raw.replace(/\n+$/, '')
    default:
      return node.textContent
  }
}

const isList = (n: Node | null) => n?.type.name === 'bullet_list' || n?.type.name === 'ordered_list'

// inItem: parent is a list item. Whitespace starting a paragraph's first line
// is kept up to 3 columns (see serializeInline), but none after the item's
// marker, where it would move the item's content to the right, and after a
// list less than that list's marker: as far in as its last item's content, the
// paragraph would join that item (a save normalizes the list's indentation).
function serializeBlocks(parent: Node, sep = '\n\n', inItem = false): string {
  const parts: string[] = []
  let prev: Node | null = null
  let alt = false
  parent.forEach((child) => {
    const list = isList(child)
    alt = list && prev?.type === child.type ? !alt : false
    const firstLine = !inItem || !prev ? 0 : isList(prev) ? Math.min(3, markerWidth(prev) - 1) : 3
    parts.push(serializeBlock(child, alt, inItem, firstLine))
    prev = child
  })
  return parts.join(sep)
}

// The width of a list's last item's marker as serializeBlock writes it.
function markerWidth(list: Node): number {
  return list.type.name === 'ordered_list' ? String((list.attrs.order ?? 1) + list.childCount - 1).length + 2 : 2
}

export function serializeMarkdown(doc: Node): string {
  return serializeBlocks(doc) + '\n'
}
