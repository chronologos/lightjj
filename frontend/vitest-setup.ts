import '@testing-library/jest-dom/vitest'
import { afterEach } from 'vitest'

// jsdom doesn't implement scrollIntoView
Element.prototype.scrollIntoView = () => {}

// jsdom doesn't implement IntersectionObserver — DiffPanel uses it for
// file-tab active-state tracking. No-op stub: observer never fires, which
// is fine for tests (activeFilePath stays null).
globalThis.IntersectionObserver = class {
  observe() {}
  unobserve() {}
  disconnect() {}
  takeRecords() { return [] }
} as unknown as typeof IntersectionObserver

// jsdom doesn't implement ResizeObserver — virtual.svelte.ts uses it for
// viewport height tracking. No-op: tests that need viewportH set clientHeight
// on the mock element, which the factory reads synchronously on attach.
globalThis.ResizeObserver = class {
  observe() {}
  unobserve() {}
  disconnect() {}
} as unknown as typeof ResizeObserver

// Svelte's runtime dev warnings (derived_inert, state_proxy_equality_mismatch, …)
// each point at a real bug, but a passing test's console output is easy to miss
// (vitest hides it in agent sessions), and two such bugs went unseen that way.
// The test that raised one fails, naming it.
const svelteWarnings: string[] = []
const warn = console.warn.bind(console)
console.warn = (...args: unknown[]) => {
  const first = args[0]
  if (typeof first === 'string' && first.includes('[svelte] ')) {
    svelteWarnings.push(first.replace(/%c/g, '').split('\n')[0])
  }
  warn(...args)
}
afterEach(() => {
  if (svelteWarnings.length === 0) return
  const raised = svelteWarnings.splice(0)
  throw new Error(`Svelte warned during this test (run with --silent=false for the text): ${raised.join(', ')}`)
})
