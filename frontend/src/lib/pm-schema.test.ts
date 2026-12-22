import { describe, it, expect } from 'vitest'
import { readFileSync, existsSync } from 'node:fs'
import { join } from 'node:path'
import { DOMParser, DOMSerializer, type Node } from 'prosemirror-model'
import { parseMarkdown, serializeMarkdown, docSchema } from './pm-schema'

const rt = (md: string) => serializeMarkdown(parseMarkdown(md))

function renderToDOM(md: string): HTMLElement | DocumentFragment {
  const doc = parseMarkdown(md)
  return DOMSerializer.fromSchema(docSchema).serializeFragment(doc.content)
}

describe('pm-schema XSS guards', () => {
  it.each([
    ['javascript:alert(1)', '#'],
    ['JAVASCRIPT:alert(1)', '#'],
    ['vbscript:msgbox(1)', '#'],
    ['data:text/html,<script>alert(1)</script>', '#'],
    ['https://example.com', 'https://example.com'],
    ['http://example.com', 'http://example.com'],
    ['mailto:a@b.co', 'mailto:a@b.co'],
    ['#anchor', '#anchor'],
    ['./relative.md', './relative.md'],
    ['/abs/path', '/abs/path'],
  ])('link scheme gate: %s → %s', (href, expected) => {
    const frag = renderToDOM(`[x](${href})`)
    const a = frag.querySelector('a')!
    expect(a.getAttribute('href')).toBe(expected)
    expect(a.getAttribute('rel')).toBe('noopener noreferrer nofollow')
  })

  it('unsafe href survives serialize round-trip (only DOM is neutered)', () => {
    const md = '[x](javascript:alert(1))\n'
    expect(rt(md)).toBe(md)
  })

  it('passthrough renders raw as TEXT not HTML', () => {
    const frag = renderToDOM('<script>alert(1)</script>')
    expect(frag.querySelector('script')).toBeNull()
    expect(frag.querySelector('.pm-passthrough')?.textContent).toContain('<script>')
  })

  it('inline HTML renders as TEXT not HTML', () => {
    const frag = renderToDOM('Text <img src=x onerror="alert(1)"> end')
    expect(frag.querySelector('img')).toBeNull()
    expect(frag.querySelector('.pm-raw-html')?.textContent).toBe('<img src=x onerror="alert(1)">')
  })

  it.each([
    ['javascript:alert(1)', ''],
    ['data:text/html,x', ''],
    ['https://example.com/x.png', 'https://example.com/x.png'],
    ['./local.png', './local.png'],
  ])('image src scheme gate: %s → %s', (src, expected) => {
    const frag = renderToDOM(`![alt](${src})`)
    expect(frag.querySelector('img')?.getAttribute('src')).toBe(expected)
  })
})

describe('pm-schema GFM extensions', () => {
  it('table round-trips', () => {
    const md = '| a | b |\n| --- | --- |\n| 1 | 2 |\n| 3 | 4 |\n'
    expect(rt(md)).toBe(md)
  })

  it('table with alignment', () => {
    const md = '| l | c | r |\n| :--- | :---: | ---: |\n| 1 | 2 | 3 |\n'
    expect(rt(md)).toBe(md)
  })

  it('table cell with pipe escaped', () => {
    const md = '| a |\n| --- |\n| x\\|y |\n'
    expect(rt(md)).toBe(md)
  })

  it('strikethrough', () => {
    expect(rt('text ~~gone~~ here\n')).toBe('text ~~gone~~ here\n')
  })

  it('image', () => {
    expect(rt('![alt](src.png)\n')).toBe('![alt](src.png)\n')
    expect(rt('![alt](src.png "Title")\n')).toBe('![alt](src.png "Title")\n')
  })

  it('image inside link', () => {
    const md = '[![alt](img.png)](https://example.com)\n'
    expect(rt(md)).toBe(md)
  })
})

describe('pm-schema escapeInline', () => {
  it.each([
    ['change_id stays unescaped', 'the change_id field\n', 'the change_id field\n'],
    ['intraword underscore safe', 'foo_bar_baz\n', 'foo_bar_baz\n'],
    ['__dunder__ escapes outer', '\\_\\_init\\_\\_\n', '\\_\\_init\\_\\_\n'],
    ['leading _word escaped', '\\_foo bar\n', '\\_foo bar\n'],
    ['a*b escapes star', 'a\\*b\n', 'a\\*b\n'],
    ['] not escaped, [ escaped', 'see \\[ref] here\n', 'see \\[ref] here\n'],
    ['~~ escaped, single ~ not', 'a~b \\~~c\n', 'a~b \\~~c\n'],
  ])('%s', (_label, md, expected) => {
    expect(rt(md)).toBe(expected)
  })

  it('the headline case: change_id round-trips clean', () => {
    const md = 'Use `change_id` not commit_id for identity.\n'
    expect(rt(md)).toBe(md)
  })

  it('literal ! before a link does not become an image', () => {
    // Input: escaped-! then link. Output must keep the escape so re-parse
    // doesn't see ![...](...).
    const md = '\\![text](url)\n'
    const out = rt(md)
    expect(out).toBe(md)
    expect(rt(out)).toBe(out)
  })
})

describe('pm-schema unit', () => {
  it('heading + paragraph + marks', () => {
    const md = '# Title\n\npara **bold** and *em* and `code` and [link](url)\n'
    expect(rt(md)).toBe(md)
  })

  it('nested bullet list', () => {
    const md = '- a\n  - nested\n- b\n'
    expect(rt(md)).toBe(md)
  })

  it('ordered list preserves start', () => {
    const md = '3. third\n4. fourth\n'
    expect(rt(md)).toBe(md)
  })

  it('fenced code block with lang', () => {
    const md = '```js\nconst s = `x`\n```\n'
    expect(rt(md)).toBe(md)
  })

  it('code span with internal backtick uses symmetric N+1 delimiters', () => {
    expect(rt('``foo`bar`` here\n')).toBe('``foo`bar`` here\n')
    expect(rt('``` `` ``` more\n')).toBe('``` `` ``` more\n')
  })

  it('code fence grows when content has line-start backticks', () => {
    const md = '````\n```\nnested fence\n```\n````\n'
    expect(rt(md)).toBe(md)
  })

  it('task list', () => {
    const md = '- [ ] todo\n- [x] done\n'
    expect(rt(md)).toBe(md)
  })

  it('blockquote', () => {
    const md = '> quoted **text**\n> \n> second para\n'
    expect(rt(md)).toBe(md)
  })

  it('link with title', () => {
    const md = '[text](http://x "Title")\n'
    expect(rt(md)).toBe(md)
  })

  it('link title with quote escapes', () => {
    const md = '[x](url "say \\"hi\\"")\n'
    expect(rt(md)).toBe(md)
  })

  it('href with space wraps in angle brackets', () => {
    const md = '[x](<http://a/b c>)\n'
    expect(rt(md)).toBe(md)
  })

  it('paragraph starting N) escapes so it does not become a list', () => {
    // Can't test via rt() — markdown source `1) foo` IS a list. Build the PM
    // doc directly to simulate the user typing `1) foo` in WYSIWYG.
    // The escape goes on the `)`: `\1)` is no escape, and read back as a
    // literal backslash in the text.
    const p = docSchema.node('paragraph', null, [docSchema.text('1) not a list')])
    const out = serializeMarkdown(docSchema.node('doc', null, [p]))
    expect(out).toBe('1\\) not a list\n')
    expect(parseMarkdown(out).firstChild?.type.name).toBe('paragraph')
    expect(parseMarkdown(out).textContent).toBe('1) not a list')
  })

  it('hr', () => {
    expect(rt('---\n')).toBe('---\n')
  })

  it('hard break', () => {
    expect(rt('a\\\nb\n')).toBe('a\\\nb\n')
  })

  it('idempotent: rt(rt(x)) === rt(x)', () => {
    const samples = [
      '# H\n\n- a\n- b\n',
      '```\ncode\n```\n',
      '> a\n',
      'plain *em* text\n',
    ]
    for (const s of samples) {
      const once = rt(s)
      expect(rt(once)).toBe(once)
    }
  })

  it('parses to a valid PM doc (schema check)', () => {
    const doc = parseMarkdown('# H\n\n- a\n  - b\n\n```js\nx\n```\n')
    expect(() => doc.check()).not.toThrow()
    expect(doc.type).toBe(docSchema.nodes.doc)
  })
})

// The import notice promises a save only normalizes formatting ("no content
// change"). Each of these read back as a different document: front matter
// became a rule and a heading, footnotes stopped being footnotes, an indented
// code block grew a line per save, an escaped line start turned the line into
// a heading, a quote or a list, two lists merged into one.
describe('pm-schema: a save keeps what the document says', () => {
  const json = (md: string) => JSON.stringify(parseMarkdown(md).toJSON())

  it.each([
    ['YAML front matter', '---\ntitle: Guide\ntags: [a, b]\n---\n\n# Guide\n\nBody *text*.\n'],
    ['YAML front matter closed by ...', '---\ntitle: x\n...\n\nBody\n'],
    ['empty front matter', '---\n---\n\nBody\n'],
    ['TOML front matter', '+++\ntitle = "x_y *z*"\ntags = ["a"]\n[params]\nk = 1\n+++\n\nBody\n'],
    ['YAML front matter with a list and a comment', '---\ntitle: x\ntags:\n  - a\n  - b\n# comment\nempty:\n---\n\nBody\n'],
    ['front matter whose opening line ends in a space', '--- \ntitle: x\n---\n\nBody\n'],
    ['front matter after a byte order mark', '\uFEFF---\ntitle: x\n---\n\nBody\n'],
    ['a footnote and its definition', 'Text with a note[^1].\n\n[^1]: The footnote.\n'],
    ['a named footnote', 'See[^my-note] here.\n\n[^my-note]: Body.\n'],
    ['a footnote whose text is one word (a link definition to marked)', 'A[^n].\n\n[^n]: Word.\n'],
    ['a footnote whose text is a URL', 'A[^n].\n\n[^n]: https://example.com\n'],
    ['two footnotes side by side', 'Claim[^1][^2].\n\n[^1]: Smith, 2020.\n\n[^2]: Jones, 2021.\n'],
    ['two footnotes side by side, the second a URL', 'Claim[^1][^2].\n\n[^1]: Smith, 2020.\n\n[^2]: https://example.com/paper\n'],
    ['an ATX heading that starts like a list item', '## 1. Setup\n'],
    ['table cells that look like block openers', '| # | Cache |\n| --- | --- |\n| - | x |\n'],
    ['inline HTML with * and _ in it', 'Text <span title="_x*y">z</span> end.\n'],
    ['inline HTML across a line break', 'Text <abbr title="Section\n2. Overview">S2</abbr> end.\n'],
    ['an empty fenced code block', '```\n```\n'],
    ['a fenced code block ending in a blank line', '```\na\n\n```\n'],
    ['a link whose text is inline HTML', 'See note[<sup>1</sup>](#fn1).\n'],
    ['a link holding a kbd tag', 'Press [<kbd>Ctrl</kbd>](#k) now.\n'],
    ['an escaped tag in prose', 'Run jj edit \\<rev> to go back.\n'],
    ['YAML front matter with a flow list closed at the line start', '---\ntags: [\n  "a",\n  "b"\n]\n---\n\nBody\n'],
    ['YAML front matter whose first key holds a colon', '---\nog:image: /x.png\ntitle: x\n---\n\nBody\n'],
    ['TOML front matter with a multi-line string', '+++\ndescription = """\nHow to use *this*\n- with [links](x)\n---\n"""\n"my key" = 1\n+++\n\nBody\n'],
    ['YAML front matter with an indented first key', '---\n  title: x\n---\n\nBody\n'],
    ['YAML front matter with a block scalar', '---\ntitle: x\ndescription: |\n  Some *text*\n  - not a list\n---\n\nBody\n'],
    ['a link around a code span', 'See [`jj rebase`](docs/x.md) now.\n'],
    ['a link holding emphasis', '[a *b* c](u)\n'],
    ['a link opening with bold', '[**bold** link](u)\n'],
    ['a link holding a code span', '[a `b` c](u)\n'],
    ['a link holding a hard break', 'a [b\\\nc](u) d\n'],
    ['emphasis holding a hard break', '*a\\\nb*\n'],
    ['a < that opens nothing', 'a<b and List<T is open\n'],
    ['bold opening between kbd tags', 'Press <kbd>Ctrl</kbd>**<kbd>C</kbd> now**\n'],
    ['emphasis opening with a tag after a <br>', 'x<br>*<b>bold</b> text*\n'],
    ['a link opening with an img tag after a <br>', 'Get it:<br>[<img src="i.png"> Download](u)\n'],
    ['a link holding a b tag, in a sup tag', '<sup>[<b>1</b>](#fn)</sup>\n'],
    ['strikethrough opening with an s tag', '<br>~~<s>x</s> y~~\n'],
    ['bold kept across a hard break, emphasis opening before a comment', '**a \\\n*<!-- c -->* b**\n'],
    ['a link kept across a hard break, emphasis opening before a div tag', '[a\\\n*<div>* b](u)\n'],
    ['bold kept across a hard break, emphasis opening before a div tag', '**a\\\n*<div>* b**\n'],
    ['a comment indented after a hard break', 'a\\\n    <!-- x -->\n'],
    ['a comment indented on a wrapped line', 'a\n    <!-- x -->\n'],
    ['emphasis in emphasis', '*_a_*\n'],
    ['two emphases in emphasis', '*_Dune_ and _Emma_*\n'],
    ['an image whose alt holds an escaped <?php, ?> after it', '![\\<?php](p.png) ?> x\n'],
    ['an image whose alt holds an escaped <!DOCTYPE, > after it', '![\\<!DOCTYPE html](d.png) -> see\n'],
    ['an image in a link titled -->, its alt holding an escaped <!--', '[![a \\<!-- b](i.png)](u "-->")\n'],
    ['an image alt whose second line starts with an escaped <!--', '![a\n\\<!-- b](i.png)\n'],
    ['an image alt whose second line starts with an escaped #', '![a\n\\# b](i.png)\n'],
    ['a link holding a hard break, then a kbd tag', '[a\\\n<kbd>b</kbd>](u)\n'],
    ['an escaped <!-- before a link whose title holds -->', 'a \\<!-- [y](u "-->")\n'],
    ['an escaped tag before an image whose alt is >', 'a \\<b x=![>](u.png)\n'],
    ['an escaped autolink-like < before an image whose alt is >', 'a \\<foo:a![>](u.png)\n'],
    ['an image whose alt holds an escaped <!-- and whose title holds -->', '![a \\<!-- b](u.png "-->")\n'],
    ['YAML front matter with a block scalar holding a fence', '---\ntitle: Install\ndescription: |\n  Run this:\n  ```sh\n  npm i\n  ```\n---\n\nBody\n'],
  ])('%s: byte for byte', (_, md) => {
    expect(rt(md)).toBe(md)
  })

  it('front matter survives an edit to the body, whatever the line endings', () => {
    const doc = parseMarkdown('---\r\ntitle: x\r\n---\r\n\r\nBody\r\n')
    expect(doc.firstChild!.type.name).toBe('passthrough')
    const edited = docSchema.node('doc', null, [doc.firstChild!, docSchema.node('paragraph', null, [docSchema.text('Bodies')])])
    expect(serializeMarkdown(edited)).toBe('---\ntitle: x\n---\n\nBodies\n')
  })

  it('front matter with no blank line after it only gains one', () => {
    expect(rt('---\ntitle: x\n---\n# H\n')).toBe('---\ntitle: x\n---\n\n# H\n')
  })

  // Read as front matter, the first swallowed a heading into a raw block; the
  // second ended at the `---` inside the code block, which left its closing
  // fence to open a block that ran to the end of the file and gained a fence;
  // the ones after it hid a link definition from the rest of the page, or
  // ended inside an indented fence.
  it.each([
    ['a rule, then a setext heading', '---\nIntro text\n---\n\nBody\n', ['horizontal_rule', 'heading', 'paragraph']],
    ['a rule, then prose and a code block holding ---', '---\nIntro.\n\n```yaml\na: 1\n---\nb: 2\n```\n\nTail *text*.\n', ['horizontal_rule', 'paragraph', 'code_block', 'paragraph']],
    ['YAML opened with --- and closed with +++', '---\ntitle: x\n+++\n\nBody\n', ['horizontal_rule', 'paragraph', 'paragraph']],
    ['a rule, a heading and a link definition', '---\n# Release notes\n\nSee [the docs][d] first.\n\n[d]: https://example.com/docs\n\n---\n\nRead [the docs][d].\n', ['horizontal_rule', 'heading', 'paragraph', 'passthrough', 'horizontal_rule', 'paragraph']],
    ['a rule, a task and a link definition', '---\n- [x] done\n---\n\nBody [l][d]\n\n[d]: u\n', ['horizontal_rule', 'bullet_list', 'horizontal_rule', 'paragraph', 'passthrough']],
    ['a rule, then a key-like line and an indented fence holding ---', '---\nNote: example\n ```\n---\n ```\n\nMore *text*.\n', ['horizontal_rule', 'paragraph', 'code_block', 'paragraph']],
    ['a rule, a comment-like heading and a rule', '---\n# Title\n---\n\nBody\n', ['horizontal_rule', 'heading', 'horizontal_rule', 'paragraph']],
  ])('%s is markdown, not front matter', (_, md, types) => {
    const doc = parseMarkdown(md)
    expect(doc.children.map((n) => n.type.name)).toEqual(types)
    const once = rt(md)
    expect(json(once)).toBe(json(md))
    expect(rt(once)).toBe(once)
    expect(once.split('```').length).toBe(md.split('```').length)
  })

  it('a comment line ending in | opens no block scalar', () => {
    expect(parseMarkdown('---\ntitle: x\n# eg: |\n  ```\n---\n\n_a_\n').firstChild!.type.name).toBe('horizontal_rule')
  })

  it('a rule followed by a blank line is still a rule', () => {
    const md = '---\n\nIntro.\n\n---\n\nMore.\n'
    expect(parseMarkdown(md).firstChild!.type.name).toBe('horizontal_rule')
    expect(rt(md)).toBe(md)
  })

  it.each([
    ['an indented code block that ends the file', 'para\n\n    code line\n'],
    ['two indented blocks joined by a blank line, ending the file', '    a\n\n    b\n'],
    ['an escaped # starting a wrapped line', 'The value is\n\\# not a heading\n'],
    ['an escaped > starting a wrapped line', 'A\n\\> not a quote\n'],
    ['an escaped - after a hard break', 'a\\\n\\- not a list\n'],
    ['an escaped 1. starting a wrapped line', 'We shipped\n1\\. that day\n'],
    ['an escaped === under a line', 'Not a title\n\\===\n'],
    ['an escaped --- paragraph', 'para\n\n\\---\n'],
    ['an escaped # alone', '\\#\n'],
    ['a quote marker with no space', '\\>quoted\n'],
    ['a heading ending in an escaped #', '# Use \\#\n'],
    ['a heading that is only hashes', '## \\##\n'],
    ['a two-line setext heading', 'Title\nmore\n=====\n\ntext\n'],
    ['a ] in link text', '[a\\]b](https://x.com)\n'],
    ['two lists with different markers', '- a\n- b\n\n* c\n* d\n'],
    ['two ordered lists', '1. a\n2. b\n\n1) c\n2) d\n'],
    ['three bullet lists', '- a\n\n* b\n\n- c\n'],
    ['a footnote-like reference inside link text', '[see [^1]](u)\n\n[^1]: A note here.\n'],
    ['an image alt with *', '![a*b](x.png)\n'],
    ['an image alt with an escaped *', '![a\\*b](x.png)\n'],
    ['an image alt with brackets', '![a [b] c](x.png)\n'],
    ['an ATX heading ending in a backslash', '### a\\\nb\n'],
    ['a setext heading ending in a backslash', 'a\\\n===\n'],
    ['emphasis in emphasis, two delimiters', '*_Dune_ by Herbert*\n'],
    ['bold opening with a comment after a hard break', '**Note**\\\n**<!-- todo --> fix**\n'],
    ['bold opening with a div tag after a hard break', '**a**\\\n**<div> b**\n'],
    ['a link holding emphasis in emphasis', '[*_a_ b*](u)\n'],
    ['emphasis in emphasis ending inside a word', '*the *Dune*s*\n'],
    ['emphasis in emphasis ending before the outer one', '*_a_*b\n'],
    ['emphasis in emphasis, underscores', '__a_ b_\n'],
    ['emphasis in emphasis, one delimiter', '*a *b* c*\n'],
  ])('%s: reads back as the same document, and saving again changes nothing', (_, md) => {
    const once = rt(md)
    expect(json(once)).toBe(json(md))
    expect(rt(once)).toBe(once)
  })

  // A hard break in a heading: Shift+Enter in a paragraph, then `### `, or
  // pasted. The ATX form wrote a backslash and a line break into the heading,
  // so the rest became a paragraph; trailing breaks left `\\` behind.
  it('a heading holding hard breaks reads back as one heading', () => {
    const h = (level: number, ...content: Node[]) => docSchema.node('doc', null, [docSchema.node('heading', { level }, content)])
    const br = () => docSchema.node('hard_break')
    const t = (x: string) => docSchema.text(x)
    const cases: [Node, Node][] = []
    for (const level of [1, 2, 3, 6]) {
      cases.push([h(level, t('a'), br(), t('b')), level <= 2 ? h(level, t('a'), br(), t('b')) : h(level, t('a b'))])
      cases.push([h(level, t('a'), br(), t('- b')), level <= 2 ? h(level, t('a'), br(), t('- b')) : h(level, t('a - b'))])
      cases.push([h(level, t('a'), br()), h(level, t('a'))])
      cases.push([h(level, t('a'), br(), br()), h(level, t('a'))])
    }
    cases.push([h(3, br(), t('a')), h(3, t('a'))])
    for (const [doc, want] of cases) {
      const out = serializeMarkdown(doc)
      expect(json(out), out).toBe(JSON.stringify(want.toJSON()))
      expect(serializeMarkdown(parseMarkdown(out)), out).toBe(out)
    }
  })

  // Shift+Enter last in a paragraph or a table cell, or a break and then a
  // space in a heading: written as a hard break, the first left a backslash
  // that the next save doubled, the second split the row, the third ended a
  // setext heading early.
  it("a hard break where a line can't break reads back without it", () => {
    const p = (...content: Node[]) => docSchema.node('paragraph', null, content)
    const br = () => docSchema.node('hard_break')
    const t = (x: string) => docSchema.text(x)
    const doc = (...blocks: Node[]) => docSchema.node('doc', null, blocks)
    const cell = (...content: Node[]) => docSchema.node('table_cell', { header: false, align: null }, content)
    const head = (...content: Node[]) => docSchema.node('table_cell', { header: true, align: null }, content)
    const table = docSchema.node('table', null, [
      docSchema.node('table_row', null, [head(t('h'))]),
      docSchema.node('table_row', null, [cell(t('a'), br(), t('b'))]),
    ])
    for (const d of [doc(p(t('a'), br())), doc(p(t('a'), br(), t('  '))), doc(docSchema.node('heading', { level: 1 }, [t('a'), br(), t(' ')])), doc(table)]) {
      const out = serializeMarkdown(d)
      expect(serializeMarkdown(parseMarkdown(out)), out).toBe(out)
      expect(parseMarkdown(out).firstChild!.type.name, out).toBe(d.firstChild!.type.name)
    }
    expect(serializeMarkdown(doc(p(t('a'), br())))).toBe('a\n')
    expect(serializeMarkdown(doc(table))).toBe('| h |\n| --- |\n| a<br>b |\n')
  })

  it('typed text that looks like a tag stays text', () => {
    for (const text of ['use <rev> here', '<!-- not a comment', 'a <b>c</b> d', 'x < y']) {
      const d = docSchema.node('doc', null, [docSchema.node('paragraph', null, [docSchema.text(text)])])
      const out = serializeMarkdown(d)
      expect(json(out), `${text} → ${out}`).toBe(JSON.stringify(d.toJSON()))
    }
  })

  // ProseMirror's clipboard goes through the DOM: a copy and paste inside the
  // editor must keep inline HTML as source, or it is escaped like prose.
  it('inline HTML survives a copy and paste through the DOM', () => {
    const md = 'Text <a href="/foo_/[1]" title="_x*y">z</a> end.\n'
    const frag = DOMSerializer.fromSchema(docSchema).serializeFragment(parseMarkdown(md).content)
    const host = document.createElement('div')
    host.appendChild(frag)
    const pasted = DOMParser.fromSchema(docSchema).parse(host)
    expect(serializeMarkdown(pasted)).toBe(md)
  })

  it('a typed line that looks like a block opener stays text', () => {
    for (const text of ['# heading?', '#', '> quote?', '>x', '- item?', '-', '+ item?', '2024. a year', '---', '===', '- - -']) {
      const doc = docSchema.node('doc', null, [docSchema.node('paragraph', null, [docSchema.text(text)])])
      const out = serializeMarkdown(doc)
      expect(json(out), `${text} → ${out}`).toBe(JSON.stringify(doc.toJSON()))
    }
  })
  // Written bare, `\[^1]` is a footnote reference, or at a line start a
  // footnote definition: the backslash is the difference.
  it.each([
    ['an escaped footnote definition', '\\[^1]: not a note, but text\n'],
    ['an escaped footnote definition on a wrapped line', 'Text\n\\[^1]: not a note\n'],
    ['an escaped footnote reference', 'See \\[^1] here.\n\n[^1]: A note.\n'],
    ['an escaped footnote reference in a table cell', '| a |\n| --- |\n| \\[^1] |\n\n[^1]: A note.\n'],
    ['a footnote definition with its caret escaped', '[\\^1]: not a note, but text\n'],
    ['a footnote reference with its caret escaped', 'See [\\^1] here.\n\n[^1]: A note.\n'],
  ])('%s keeps its backslash', (_, md) => {
    expect(rt(md)).toBe(md)
    expect(rt(md + 'edit\n')).toBe(md + 'edit\n')
  })

  it('a footnote definition with both escaped keeps the first backslash', () => {
    expect(rt('\\[\\^1]: not a note, but text\n')).toBe('\\[^1]: not a note, but text\n')
  })

  it('a footnote definition and reference still save bare', () => {
    const md = 'See [^1] here.\n\n[^1]: A note, two words.\n'
    expect(rt(md)).toBe(md)
  })

  // A line holding only `>`: the quote has no blocks, which the schema refused,
  // so the whole file failed to open in doc mode.
  it.each([
    ['an empty quote', '>\n'],
    ['an empty quote between paragraphs', 'a\n\n>\n\nb\n'],
    ['an empty quote in a list item', '- >\n'],
    ['a quote holding only blank lines', '>\n>\n'],
  ])('%s opens, and saves as an empty quote', (_, md) => {
    const doc = parseMarkdown(md)
    let quotes = 0
    doc.descendants((n) => { if (n.type.name === 'blockquote') quotes++ })
    expect(quotes).toBe(1)
    const once = serializeMarkdown(doc)
    expect(json(once)).toBe(JSON.stringify(doc.toJSON()))
    expect(rt(once)).toBe(once)
  })

  // Two runs of the same formatting on either side of a hard break are two
  // runs: written as one (`*a\` + `b*`), they read back as one.
  it.each([
    ['emphasis on both sides of a hard break', '*a*\\\n*b*\n'],
    ['bold on both sides of a hard break', '**a**\\\n**b**\n'],
    ['the same link on both sides of a hard break', '[a](u)\\\n[b](u)\n'],
    ['emphasis across a hard break', '*a\\\nb*\n'],
    ['a link across a hard break', '[a\\\nb](u)\n'],
    ['bold across a hard break, emphasis after it', '**a\\\n*b***\n'],
  ])('%s saves as it was', (_, md) => {
    expect(rt(md)).toBe(md)
  })

  // Shift+Enter in bold text (ProseMirror gives the break the marks there)
  // keeps the line after it bold.
  it('a typed hard break in bold text stays in the bold', () => {
    const b = [docSchema.mark('strong')]
    const doc = docSchema.node('doc', null, [docSchema.node('paragraph', null, [
      docSchema.text('a', b), docSchema.node('hard_break', null, [], b), docSchema.text('b', b),
    ])])
    expect(serializeMarkdown(doc)).toBe('**a\\\nb**\n')
  })

  // A space typed at the edge of bold, italic or struck text: a delimiter with
  // whitespace on its inner side opens or closes nothing, so `**bold **` was
  // literal asterisks and `* lead*` a list item. The space goes outside.
  it.each<[string, [string, string[]][], string]>([
    ['a space ending bold text', [['a ', []], ['bold ', ['strong']], ['c', []]], 'a **bold** c\n'],
    ['a space ending bold text that ends the paragraph', [['a ', []], ['bold ', ['strong']]], 'a **bold** \n'],
    ['a space starting emphasis', [['x', []], [' lead', ['em']]], 'x *lead*\n'],
    ['a space starting emphasis that starts the paragraph', [[' lead', ['em']], ['x', []]], '*lead*x\n'],
    ['spaces on both sides of struck text', [['a', []], [' gone ', ['del']], ['b', []]], 'a ~~gone~~ b\n'],
    ['bold that is only a space', [['a', []], [' ', ['strong']], ['b', []]], 'a b\n'],
    ['a space ending bold inside emphasis', [['x ', ['em']], ['y ', ['em', 'strong']], ['z', ['em']]], '*x **y** z*\n'],
    ['a space ending emphasis in a link', [['a ', ['link', 'em']], ['b', ['link']]], '[*a* b](u)\n'],
    ['a line break ending bold text', [['a\n', ['strong']], ['b', []]], '**a**\nb\n'],
    ['a space ending emphasis in emphasis', [['x ', ['em']], ['y ', ['em', 'em']], ['z', ['em']]], '*x _y_ z*\n'],
  ])('%s', (_, runs, want) => {
    const mark = (name: string) => name === 'link' ? docSchema.mark('link', { href: 'u' }) : docSchema.mark(name)
    const doc = docSchema.node('doc', null, [docSchema.node('paragraph', null,
      runs.map(([text, marks]) => docSchema.text(text, marks.map(mark))))])
    const out = serializeMarkdown(doc)
    expect(out).toBe(want)
    // Every character that isn't whitespace keeps its formatting.
    const back = parseMarkdown(out).firstChild!
    const shape = (p: Node) => {
      const chars: string[] = []
      p.forEach((n) => { for (const c of n.text ?? '') if (/\S/.test(c)) chars.push(c + n.marks.map((m) => m.type.name).join('+')) })
      return chars
    }
    expect(shape(back)).toEqual(shape(doc.firstChild!))
    expect(rt(out)).toBe(out)
  })

  // Whitespace-only runs at the edge of emphasis, and a hard break inside it:
  // a delimiter written next to the whitespace was literal, or `* b` at the
  // start of a line a list item.
  it.each<[string, ([string, string[]] | ['br', string[]])[], string]>([
    ['emphasis holding a hard break and a space', [['a', ['em']], ['br', ['em']], [' ', ['em']], ['b', []]], '*a*\\\nb\n'],
    ['emphasis ending in a hard break and a space', [['a', ['em']], ['br', ['em']], [' ', ['em']]], '*a*\n'],
    ['bold that is only a space inside emphasis', [['a', ['em']], [' ', ['em', 'strong']], ['b', []]], '*a* b\n'],
    ['struck text that is only a space inside bold', [['a', ['strong']], [' ', ['strong', 'del']], ['b', []]], '**a** b\n'],
    ['emphasis and bold that are only spaces', [['x', []], [' ', ['em']], [' ', ['em', 'strong']], ['y', []]], 'x  y\n'],
    ['emphasis that begins with spaces before bold', [['x', []], [' ', ['em']], [' b', ['em', 'strong']]], 'x  ***b***\n'],
    ['a no-break space starting emphasis', [['\u00a0x', ['em']]], '\u00a0*x*\n'],
  ])('%s', (_, runs, want) => {
    const doc = docSchema.node('doc', null, [docSchema.node('paragraph', null, runs.map(([text, marks]) => {
      const ms = marks.map((name) => docSchema.mark(name))
      return text === 'br' ? docSchema.node('hard_break', null, [], ms) : docSchema.text(text, ms)
    }))])
    const out = serializeMarkdown(doc)
    expect(out).toBe(want)
    const shape = (p: Node) => {
      const chars: string[] = []
      p.forEach((n) => { for (const c of n.text ?? '') if (/[^ \t\n]/.test(c)) chars.push(c + n.marks.map((m) => m.type.name).join('+')) })
      return chars
    }
    const back = parseMarkdown(out)
    expect(back.childCount).toBe(1)
    expect(shape(back.firstChild!)).toEqual(shape(doc.firstChild!).map((c) => c.startsWith('\u00a0') ? '\u00a0' : c))
    expect(rt(out)).toBe(out)
  })

  // An escaped backslash before a `!` leaves the `!` bare: a link after it
  // made it an image.
  it('a backslash and a ! before a link stay text', () => {
    const doc = docSchema.node('doc', null, [docSchema.node('paragraph', null, [
      docSchema.text('x\\!'), docSchema.text('a', [docSchema.mark('link', { href: 'u' })]),
    ])])
    const out = serializeMarkdown(doc)
    expect(out).toBe('x\\\\\\![a](u)\n')
    expect(json(out)).toBe(JSON.stringify(doc.toJSON()))
  })

  // Inside a list item, marked keeps up to 3 columns of a line's extra
  // indentation as text. A save wrote it back before plain text but dropped it
  // before a code span, a link or emphasis: lines the user didn't touch changed.
  // (A loose item's blank lines are written `  `, so the inputs hold them so.)
  it.each([
    ['before a code span', '- a\n  \n    `x` y\n'],
    ['before a link', '- a\n  \n    [l](u) y\n'],
    ['before emphasis', '- a\n  \n    *x* y\n'],
    ['before plain text', '- a\n  \n    b\n'],
    ['on a wrapped line, before a code span', '- a\n    `x` y\n'],
    ['in an ordered item', '1. a\n   \n     `x` y\n'],
  ])('indentation in a list item %s: byte for byte', (_, md) => {
    expect(rt(md)).toBe(md)
  })

  // ...but not where it would move the paragraph: after the item's marker (the
  // item's text moves right), after a nested list (it joins that list's last
  // item, whose indentation a save normalizes), or reaching 4 columns at a
  // paragraph's start (an indented code block).
  it.each<[string, Node, string]>([
    ['after the marker', docSchema.node('doc', null, [docSchema.node('bullet_list', null, [
      docSchema.node('list_item', null, [docSchema.node('paragraph', null, [docSchema.text('  '), docSchema.text('x', [docSchema.mark('code')])])]),
    ])]), '- `x`\n'],
    ['after a nested list', parseMarkdown('* a\n    * b\n\n    `x` y\n'), '- a\n  \n  - b\n  \n  `x` y\n'],
    ['four spaces starting a paragraph', docSchema.node('doc', null, [docSchema.node('paragraph', null, [docSchema.text('    x')])]), 'x\n'],
    ['four spaces before a code span', docSchema.node('doc', null, [docSchema.node('paragraph', null, [docSchema.text('    '), docSchema.text('x', [docSchema.mark('code')])])]), '`x`\n'],
  ])('indentation %s is dropped', (_, doc, want) => {
    const out = serializeMarkdown(doc)
    expect(out).toBe(want)
    expect(rt(out)).toBe(out)
  })

  // guardBang read the backslashes before a `!` from the last 16 characters
  // written: 8 or more (16 written) looked like an odd run, and the link after
  // the `!` became an image.
  it.each([1, 8, 9, 16, 40])('%i backslashes and a ! before a link stay text', (n) => {
    const doc = docSchema.node('doc', null, [docSchema.node('paragraph', null, [
      docSchema.text('x' + '\\'.repeat(n) + '!'), docSchema.text('a', [docSchema.mark('link', { href: 'u' })]),
    ])])
    expect(json(serializeMarkdown(doc))).toBe(JSON.stringify(doc.toJSON()))
  })

  // An escaped footnote reference before a link, or a bare URL (written back as
  // `[url](url)`): `[^1]` followed by `[` is no footnote reference, so the escape
  // was read as plain text and dropped, on the first save or the second.
  it.each([
    ['before a link', 'See \\[^1][x](u)\n', 'See \\[^1][x](u)\n'],
    ['before a bare URL', 'See \\[^1]http://x.y\n', 'See \\[^1][http://x.y](http://x.y)\n'],
    ['with its caret escaped, before a bare URL', 'See [\\^1]http://x.y\n', 'See [\\^1][http://x.y](http://x.y)\n'],
  ])('an escaped footnote reference %s keeps its backslash', (_, md, once) => {
    expect(rt(md)).toBe(once)
    expect(rt(once)).toBe(once)
  })

  // Serializing read the end of the string it was building once per inline
  // node, copying all of it each time: one 200 KB paragraph took seconds.
  it('a paragraph of 50,000 inline nodes saves in linear time', () => {
    const em = [docSchema.mark('em')]
    const runs: Node[] = []
    for (let i = 0; i < 50_000; i++) runs.push(docSchema.text(`w${i} `, i % 2 ? em : []))
    const doc = docSchema.node('doc', null, [docSchema.node('paragraph', null, runs)])
    const start = performance.now()
    serializeMarkdown(doc)
    expect(performance.now() - start).toBeLessThan(2000)
  })
})

describe('pm-schema round-trip on real docs', () => {
  const root = join(__dirname, '../../..')
  const docs = [
    'README.md',
    'BACKLOG.md',
    'docs/ARCHITECTURE.md',
    'docs/CONFIG.md',
    'docs/ANNOTATIONS.md',
  ].filter((p) => existsSync(join(root, p)))

  function lineDiff(a: string, b: string) {
    const al = a.split('\n')
    const bl = b.split('\n')
    let same = 0
    const max = Math.max(al.length, bl.length)
    for (let i = 0; i < max; i++) if (al[i] === bl[i]) same++
    // Content metric: source lines that don't appear ANYWHERE in output —
    // ignores position shifts from blank-line normalization, surfaces real
    // content changes (escaping, table reflow).
    const bset = new Set(bl)
    const lost = al.filter((ln) => !bset.has(ln)).length
    return { total: max, same, diff: max - same, lost }
  }

  for (const path of docs) {
    it(`${path}`, () => {
      const src = readFileSync(join(root, path), 'utf8')
      const once = rt(src)
      const twice = rt(once)
      const d = lineDiff(src, once)
      // Report-only: log stats; assert idempotence + non-empty
      // eslint-disable-next-line no-console
      console.log(
        `[round-trip] ${path}: ${d.total} lines, ${d.diff} pos-differ ` +
          `(${((100 * d.diff) / d.total).toFixed(1)}%), ${d.lost} content-changed ` +
          `(${((100 * d.lost) / d.total).toFixed(1)}%), idempotent=${once === twice}`
      )
      expect(once.length).toBeGreaterThan(0)
      expect(twice).toBe(once) // idempotence is the hard requirement
    })
  }
})
