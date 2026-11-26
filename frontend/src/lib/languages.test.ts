import { describe, it, expect } from 'vitest'
import { highlightLines } from './highlighter'
import { detectLanguage, ensureLegacyParsers, LANGUAGES, PARSERS } from './languages'

// Registry-level behavior of individual LANGUAGES entries, observed through
// highlightLines (the only consumer that matters for the diff view). The
// symbol-hover (GET /api/symbol) is reachable for a language only if its
// identifiers come out as tok-variableName/typeName/propertyName/className
// spans — highlighter.ts stamps data-sym on exactly those — so these tests pin
// identifier classing, not just "something got colored".

const sym = (name: string, tok: string) => new RegExp(`class="tok-${tok}[^"]*" data-sym>${name}<`)

describe('svelte: nested TS/CSS parsing', () => {
  it('script bodies parse as TypeScript — identifiers are classed and hoverable', () => {
    const out = highlightLines([
      '<script lang="ts">',
      '  const foo: number = 1',
      '  function bar() { return foo }',
      '</script>',
    ], 'svelte')
    expect(out).toHaveLength(4)
    expect(out[0]).toMatch(/tok-typeName[^>]*>script/) // tag shell still HTML
    expect(out[1]).toContain('tok-keyword')             // const — was plain text before nesting
    expect(out[1]).toMatch(sym('foo', 'variableName'))
    expect(out[1]).toMatch(/tok-typeName[^>]*>number/)
    expect(out[2]).toMatch(sym('bar', 'variableName'))
  })

  it('plain <script> (no lang attr) also nests', () => {
    const out = highlightLines(['<script>', 'let x = 1', '</script>'], 'svelte')
    expect(out[1]).toContain('tok-keyword')
    expect(out[1]).toMatch(sym('x', 'variableName'))
  })

  it('style bodies parse as CSS', () => {
    const out = highlightLines(['<style>.card { color: red }</style>'], 'svelte')
    expect(out[0]).toMatch(/tok-className[^>]*>card/)
    expect(out[0]).toMatch(/tok-propertyName[^>]*>color/)
  })

  it('selfClosing dialect: <Component /> parses as a tag, markup after it still highlights', () => {
    const out = highlightLines(['<Foo bind:x={y} />', '<div class="a">{z}</div>'], 'svelte')
    expect(out[0]).toMatch(/tok-typeName[^>]*>Foo/)
    expect(out[1]).toMatch(/tok-typeName[^>]*>div/)
    expect(out[1]).toContain('tok-string') // "a"
    expect(out[1]).toContain('{z}')        // interpolation stays plain
  })

  it('known limitation: a hunk inside <script> without the opener in view stays plain', () => {
    // Per-hunk highlighting feeds only the hunk's lines; with no <script> tag
    // the HTML grammar sees text. Pinned so a future fix (or regression of the
    // opener case above) is visible — flip this when hunk highlighting learns
    // the enclosing block.
    const out = highlightLines(['  const foo = 1'], 'svelte')
    expect(out[0]).not.toContain('tok-keyword')
  })

  it('typescript entry shares the same TS-dialect parser instance', () => {
    expect(PARSERS.typescript).toBe(LANGUAGES.typescript.parser)
    const out = highlightLines(['const x: string = "hi"'], 'typescript')
    expect(out[0]).toMatch(/tok-typeName[^>]*>string/)
  })
})

describe('zig: identifiers are classed (symbol-hover reachability)', () => {
  it('TitleCase → typeName, other identifiers → variableName, both data-sym', async () => {
    await ensureLegacyParsers()
    const out = highlightLines([
      'const Point = struct {',
      'pub fn init(alloc: Allocator) Self {',
      '    self.count += 1;',
      'const std = @import("std");',
    ], 'zig')
    expect(out).toHaveLength(4)
    expect(out[0]).toMatch(sym('Point', 'typeName'))
    expect(out[0]).toContain('tok-keyword') // const / struct unchanged
    expect(out[0]).not.toMatch(/data-sym>(const|struct)</)
    expect(out[1]).toMatch(sym('init', 'variableName'))
    expect(out[1]).toMatch(sym('alloc', 'variableName'))
    expect(out[1]).toMatch(sym('Allocator', 'typeName'))
    expect(out[1]).toMatch(sym('Self', 'typeName'))
    expect(out[2]).toMatch(sym('self', 'variableName'))
    expect(out[2]).toMatch(sym('count', 'variableName'))
    expect(out[3]).toMatch(sym('std', 'variableName'))
    expect(out[3]).toContain('tok-string')
  })

  it('keywords, primitive types, atoms and @builtins keep their classes', async () => {
    await ensureLegacyParsers()
    const out = highlightLines(['var n: u32 = if (true) @sizeOf(u8) else undefined;'], 'zig')
    expect(out[0]).toMatch(/tok-keyword[^>]*>var/)
    expect(out[0]).toMatch(/tok-keyword[^>]*>if/)
    expect(out[0]).toMatch(/tok-typeName[^>]*>u32/)
    expect(out[0]).toMatch(/tok-atom[^>]*>true/)
    expect(out[0]).toMatch(/tok-atom[^>]*>undefined/)
    expect(out[0]).toMatch(/tok-variableName[^>]*>@sizeOf/)
    expect(out[0]).toMatch(sym('n', 'variableName'))
  })
})

describe('csharp', () => {
  it('keywords, types, strings and comments are classed; identifiers are not skipped', async () => {
    await ensureLegacyParsers()
    expect(detectLanguage('src/Program.cs')).toBe('csharp')
    const out = highlightLines([
      'public record Person(string Name); // note',
      'var greeting = "hi";',
      'if (x == null) return true;',
    ], 'csharp')
    expect(out[0]).toMatch(/tok-keyword[^>]*>public/)
    expect(out[0]).toMatch(/tok-typeName[^>]*>string/)
    expect(out[0]).toMatch(/tok-comment[^>]*>\/\/ note/)
    expect(out[1]).toMatch(/tok-string[^>]*>"hi"/)
    expect(out[2]).toMatch(/tok-atom[^>]*>null/)
  })
})

describe('markdown', () => {
  const md = async (...lines: string[]) => {
    await ensureLegacyParsers()
    const out = highlightLines(lines, 'markdown')
    expect(out).toHaveLength(lines.length)
    for (const l of out) expect(l).not.toContain('data-sym') // prose is never a symbol
    return out
  }

  it('detects .md / .mdx', () => {
    expect(detectLanguage('README.md')).toBe('markdown')
    expect(detectLanguage('page.mdx')).toBe('markdown')
  })

  it('block markers: headings, lists, quotes, rules, tables', async () => {
    const out = await md('## Title', '- [x] done', '1. one', '> - quoted', '---', '| a | b |', '|---|:-:|', '#hashtag')
    expect(out[0]).toBe('<span class="tok-heading">## Title</span>')
    expect(out[1]).toMatch(/tok-keyword">- \[x\]</)
    expect(out[2]).toMatch(/tok-keyword">1\.</)
    expect(out[3]).toMatch(/tok-meta">&gt;<.*tok-keyword">-</)
    expect(out[4]).toMatch(/tok-meta">---</)
    expect(out[5]).toMatch(/tok-punctuation">\|</)
    expect(out[6]).toMatch(/tok-punctuation">\|---\|:-:\|</)
    expect(out[7]).toBe('#hashtag')
  })

  it('inline: strong, emphasis, code, links, urls', async () => {
    const [l] = await md('a **b** *c* _d_ `e*f` ![g](h.png "t") <https://i.j> [k][l]')
    expect(l).toMatch(/tok-strong">\*\*b\*\*</)
    expect(l).toMatch(/tok-emphasis">\*c\*</)
    expect(l).toMatch(/tok-emphasis">_d_</)
    expect(l).toMatch(/tok-string">`e\*f`</)
    expect(l).toMatch(/tok-link">!\[g\]</)
    expect(l).toMatch(/tok-url">\(h\.png "t"\)</)
    expect(l).toMatch(/tok-url">&lt;https:\/\/i\.j&gt;</)
    expect(l).toMatch(/tok-link">\[k\]\[l\]</)
  })

  it('leaves literal markers alone: snake_case, 2 * 3, escapes, unbalanced runs', async () => {
    const lines = ['some_snake_case_name', '2 * 3 * 4', '\\*not em\\*', 'open **never closed', 'a_b and c_d']
    expect(await md(...lines)).toEqual(lines)
  })

  it('fenced code is not parsed as markdown, and an unbalanced marker stops at its line', async () => {
    const out = await md('```js', '# not a heading', '```ts', '```', '# heading', '**open', '# again')
    expect(out[0]).toMatch(/tok-meta/)
    expect(out[1]).toBe('# not a heading')
    expect(out[2]).toBe('```ts') // a closer carries no info string
    expect(out[3]).toMatch(/tok-meta/)
    expect(out[4]).toMatch(/tok-heading/)
    expect(out[6]).toMatch(/tok-heading/)
  })

  it('HTML comments span lines', async () => {
    const out = await md('a <!-- x', '# y', 'z --> **b**')
    expect(out[0]).toMatch(/tok-comment">&lt;!-- x</)
    expect(out[1]).toMatch(/tok-comment"># y</)
    expect(out[2]).toMatch(/tok-comment">z --&gt;<.*tok-strong/)
  })
})
