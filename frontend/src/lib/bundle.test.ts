import { describe, it, expect } from 'vitest'
// @ts-ignore — @types/node not installed; vitest runs in Node so these resolve at runtime
import { statSync, readFileSync, existsSync, readdirSync } from 'node:fs'
import { FEATURES } from './tutorial-content'

// Startup-bundle regression guard: the CodeMirror editor (and anything else
// lazy) must stay out of the JS the browser loads before first paint.
//
// "Startup JS" is what the built index.html makes the browser fetch: the entry
// <script type="module"> plus every <link rel="modulepreload"> (Vite lists the
// entry's whole static-import closure there). Measuring the entry chunk alone
// was wrong both ways: how modules are split across those chunks is the
// bundler's choice (Vite 8.4 folds the Svelte runtime into the entry, +88K to
// the entry for zero extra bytes loaded), and a leak that lands in its own
// preloaded chunk went unseen — statically importing FileEditor.svelte from
// main.ts put @codemirror/view in a separate 252K chunk and passed the old test.
//
// Skipped when there is no build output (dev mode / fresh clone); run
// `pnpm run build` first to exercise it locally. CI's frontend job builds
// before `pnpm test`, so in CI it always runs.
const DIST = '../cmd/lightjj/frontend-dist'
const INDEX = `${DIST}/index.html`

// Strings only CodeMirror's editor (@codemirror/view) puts in a bundle. Both
// are string literals, which minifiers leave alone:
// - 'cm-scroller': the class EditorView's constructor gives its scroll
//   container, and a selector in its base theme. Part of CodeMirror's public
//   styling API (every theme targets it), so it is the stable one. App code
//   may only use it in lazily-loaded files (cm-shared.ts's theme does).
// - 'EditorView': the class itself is renamed by the minifier; the word
//   survives only in two error messages ("Calls to EditorView.update are not
//   allowed while an update is in progress", and the same for setState).
// A leak is any startup chunk containing either. The positive control below
// requires one built chunk to contain both, so a CodeMirror release that
// drops either fails this test loudly instead of making the guard blind.
const EDITOR_MARKERS = ['cm-scroller', 'EditorView']
const hasMarker = (src: string, m: string) => new RegExp(`\\b${m}\\b`).test(src)
const runIf = existsSync(INDEX) ? describe : describe.skip

function startupScripts(): string[] {
  const html: string = readFileSync(INDEX, 'utf-8')
  const tags: string[] = html.match(/<(script|link)\b[^>]*>/g) ?? []
  const attr = (tag: string, name: string) =>
    tag.match(new RegExp(`\\b${name}="([^"]*)"`))?.[1]
  const files: string[] = []
  for (const tag of tags) {
    const url = tag.startsWith('<script')
      ? attr(tag, 'type') === 'module' && attr(tag, 'src')
      : attr(tag, 'rel') === 'modulepreload' && attr(tag, 'href')
    // Only same-origin build assets; base is '/' so they're root-relative.
    if (url && url.startsWith('/')) files.push(`${DIST}${url}`)
  }
  return files
}

runIf('startup bundle', () => {
  const files = existsSync(INDEX) ? startupScripts() : []

  it('index.html loads an entry script that exists', () => {
    // A parse miss must fail loudly, not measure zero bytes.
    expect(files.length).toBeGreaterThan(0)
    for (const f of files) expect(existsSync(f), f).toBe(true)
  })

  // Measured 28 Dec 2026: 840K, so 900K leaves 60K to grow. The room is less
  // than what any lazy part adds when it is imported statically: the release
  // notes 61K, MarkdownPreview 104K, EditorView alone 217K, DocView 299K,
  // FileEditor 307K. At the limit, measure what grew before raising it (build
  // with --sourcemap and add up the bytes per source): in Dec 2026 it was the
  // release notes, 60K that only the What's New dialog shows. Keep the room
  // under 100K, or a leaked MarkdownPreview fits in it.
  it('startup JS under 900K', () => {
    const total = files.reduce((sum, f) => sum + statSync(f).size, 0)
    expect(total).toBeLessThan(900_000)
  })

  it('the release notes are in a chunk of their own', () => {
    // They grow with every release. Found by the title of the last entry, an old one.
    const title = FEATURES.at(-1)!.title
    const having = readdirSync(`${DIST}/assets`)
      .filter((n: string) => n.endsWith('.js') && readFileSync(`${DIST}/assets/${n}`, 'utf-8').includes(title))
      .map((n: string) => `${DIST}/assets/${n}`)
    expect(having, `no chunk contains "${title}"`).toHaveLength(1)
    expect(files).not.toContain(having[0])
  })

  it('the editor markers still identify CodeMirror\'s editor chunk', () => {
    // If this fails after a CodeMirror upgrade, find strings that are again
    // in the editor chunk (dist-*.js holding @codemirror/view) and in no
    // startup chunk, and update EDITOR_MARKERS.
    const chunks = readdirSync(`${DIST}/assets`).filter((n: string) => n.endsWith('.js'))
    const editor = chunks.filter((n: string) => {
      const src = readFileSync(`${DIST}/assets/${n}`, 'utf-8')
      return EDITOR_MARKERS.every(m => hasMarker(src, m))
    })
    expect(editor.length, `no chunk contains all of ${EDITOR_MARKERS.join(', ')}`).toBeGreaterThan(0)
  })

  it('startup JS has no CodeMirror editor code', () => {
    // Assert on the offending file names: matching against the source would
    // print hundreds of KB of minified JS on failure.
    const leaked = files.flatMap(f => {
      const src = readFileSync(f, 'utf-8')
      return EDITOR_MARKERS.filter(m => hasMarker(src, m)).map(m => `${f}: ${m}`)
    })
    expect(leaked).toEqual([])
  })
})
