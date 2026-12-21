import '@testing-library/jest-dom/vitest'
import { AsyncLocalStorage } from 'node:async_hooks'
import { afterAll, afterEach, aroundEach } from 'vitest'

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
//
// "Raised" follows async context, not the clock. Each test runs in its own
// AsyncLocalStorage context (aroundEach: the test and its each-hooks, nothing of
// the runner's), which every timer, promise and microtask it starts carries along, so a warning fired by work a test left running after it ended
// isn't charged to whichever test runs then: it fails the file at its end,
// naming the test that started that work. A warning raised outside any test's
// context goes to the test that ends next, or else to the file.
// warning-guard.test.ts runs this hook on a fixture file to prove both.
type Origin = { id: string, name: string }
const origin = new AsyncLocalStorage<Origin>()
let svelteWarnings: { text: string, from?: Origin }[] = []
const warn = console.warn.bind(console)
console.warn = (...args: unknown[]) => {
  const first = args[0]
  if (typeof first === 'string' && first.includes('[svelte] ')) {
    svelteWarnings.push({ text: first.replace(/%c/g, '').split('\n')[0], from: origin.getStore() })
  }
  warn(...args)
}
aroundEach((runTest, { task }) => origin.run({ id: task.id, name: task.name }, runTest))
afterEach(({ task }) => {
  const raised = svelteWarnings.filter(w => !w.from || w.from.id === task.id)
  if (raised.length === 0) return
  svelteWarnings = svelteWarnings.filter(w => !raised.includes(w))
  throw new Error(`Svelte warned during this test (run with --silent=false for the text): ${raised.map(w => w.text).join(', ')}`)
})
// Captured now: a file may leave fake timers installed, and a faked setTimeout
// would never fire here.
const realSetTimeout = globalThis.setTimeout
afterAll(async () => {
  // One macrotask turn, so what the last test left queued runs before the file ends.
  await new Promise(resolve => realSetTimeout(resolve, 0))
  if (svelteWarnings.length === 0) return
  const late = svelteWarnings.splice(0)
  throw new Error(`Svelte warned after a test ended (run with --silent=false for the text): ${late.map(w => w.from ? `${w.text} (from "${w.from.name}")` : w.text).join(', ')}`)
})
