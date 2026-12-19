import { describe, it, expect } from 'vitest'
// @ts-ignore — @types/node not installed; vitest runs in Node so these resolve at runtime
import { statSync, readFileSync, existsSync } from 'node:fs'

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
// Skipped when there is no build output (dev mode / fresh clone). Run
// `pnpm run build` first to exercise it. CI's frontend job does not build
// before `pnpm test` yet, so in CI this guard is skipped until it does.
const DIST = '../cmd/lightjj/frontend-dist'
const INDEX = `${DIST}/index.html`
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

  // Measured Dec 2026: ~810K on Vite 8.3 and 8.4. Leaking the editor adds
  // 217K (EditorView imported in main.ts) to 307K (FileEditor.svelte imported
  // statically), so 900K keeps ~90K of growth room and still trips on a leak.
  it('startup JS under 900K', () => {
    const total = files.reduce((sum, f) => sum + statSync(f).size, 0)
    expect(total).toBeLessThan(900_000)
  })

  it('startup JS has no CodeMirror editor code', () => {
    // EditorView is a class name that survives minification as property access.
    // Assert on the offending file names: matching against the source would
    // print hundreds of KB of minified JS on failure.
    const leaked = files.filter(f => /\bEditorView\b/.test(readFileSync(f, 'utf-8')))
    expect(leaked).toEqual([])
  })
})
