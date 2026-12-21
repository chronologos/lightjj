// Run by warning-guard.test.ts, through vitest-setup.ts's Svelte-warning hook.
import { test } from 'vitest'

const svelteWarning = (name: string) => console.warn(`[svelte] ${name}\nhttps://svelte.dev/e/${name}`)

test('warns', () => { svelteWarning('in_test') })
test('leaves a timer', () => { setTimeout(() => svelteWarning('from_timer'), 0) })
test('innocent', async () => { await new Promise(resolve => setTimeout(resolve, 20)) })
test('last, leaves a timer', () => { setTimeout(() => svelteWarning('after_last'), 0) })
