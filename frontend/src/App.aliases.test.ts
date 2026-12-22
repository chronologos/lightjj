// The user's jj aliases in App: which ones the command palette offers, and a
// run's progress, Cancel and failure messages. Mounts App on the api mock, as
// App.interactions.test.ts does.

import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, fireEvent, cleanup } from '@testing-library/svelte'

vi.mock('./lib/api', async (orig) => {
  const real = await orig<typeof import('./lib/api')>()
  const m = await import('./testutil/mock-api')
  return { ...real, ...m.netStubs }
})
vi.stubGlobal('fetch', async () => new Response(null, { status: 204 }))

import App from './App.svelte'
import { resetMockApi, calls, setFixtures, setApiHandler } from './testutil/mock-api'
import { waitFor } from './testutil/wait-for'
import { ApiError, StreamError } from './lib/api-error'
import { config } from './lib/config.svelte'
import { APP_VERSION } from './lib/version'
import { setActiveBase } from './lib/tab-scope'

const qs = (sel: string) => document.querySelector(sel)
const barText = () => qs('.message-text')?.textContent ?? ''
const status = () => qs('.status-item')?.textContent ?? ''
const cancelButton = () => qs('.cancel-btn') as HTMLButtonElement | null
const press = (key: string) => fireEvent.keyDown(document.body, { key })

beforeEach(() => {
  resetMockApi()
  cleanup()
  config.tutorialVersion = APP_VERSION
})

async function mountWith(aliases: Record<string, string[]>) {
  setFixtures({ aliases: Object.entries(aliases).map(([name, command]) => ({ name, command })) })
  render(App)
  await waitFor(() => document.querySelectorAll('.graph-row.node-row').length === 3)
  await waitFor(() => calls.some(c => c.method === 'aliases'))
}

/** Opens the palette on query; the labels it lists. */
async function palette(query: string): Promise<HTMLElement[]> {
  await fireEvent.keyDown(document.body, { key: 'k', metaKey: true })
  await waitFor(() => qs('.palette') !== null)
  const input = qs('.palette-input') as HTMLInputElement
  input.value = query
  await fireEvent.input(input)
  return [...document.querySelectorAll<HTMLElement>('.palette-item')]
}
/** The entry's label, without the badge beside it. */
const label = (item: Element) => item.querySelector('.palette-label')?.firstChild?.textContent?.trim()

async function pick(name: string) {
  const item = (await palette(name)).find(i => label(i) === name)
  expect(item, `${name} in the palette`).toBeDefined()
  await fireEvent.click(item!)
}

// App's list of runs outlives the App: end what a test leaves running.
let leftover: (() => void)[] = []
afterEach(() => { leftover.forEach(end => end()); leftover = [] })

/** An alias run the test ends itself. */
function heldRun() {
  let onLine!: (line: string) => void
  let resolve!: (r: { output: string }) => void
  let reject!: (e: Error) => void
  setApiHandler('runAlias', (_name, line, onStart) => {
    onLine = line as typeof onLine
    ;(onStart as (id: string) => void)('r1')
    return new Promise((res, rej) => { resolve = res; reject = rej; leftover.push(() => resolve({ output: '' })) })
  })
  return { line: (l: string) => onLine(l), end: () => resolve({ output: '' }), fail: (e: Error) => reject(e) }
}

describe('aliases in the palette', () => {
  it('lists the ones built on a common command, and hides only those that are one', async () => {
    const own = {
      retrunk: ['rebase', '-d', 'main'],
      tug: ['bookmark', 'move', '--from', 'heads(::@- & bookmarks())', '--to', '@-'],
      mylog: ['log', '-r', 'mine()'],
      sync: ['git', 'fetch', '--all-remotes'],
      script: ['util', 'exec', '--', 'x'],
    }
    await mountWith({ ...own, zznew: ['new'], zzpush: ['git', 'push'] })
    for (const name of Object.keys(own)) {
      expect((await palette(name)).map(label), name).toContain(name)
      await fireEvent.keyDown(qs('.palette-input')!, { key: 'Escape' })
      await waitFor(() => qs('.palette') === null)
    }
    for (const name of ['zznew', 'zzpush']) {
      expect((await palette(name)).map(label), name).not.toContain(name)
      await fireEvent.keyDown(qs('.palette-input')!, { key: 'Escape' })
      await waitFor(() => qs('.palette') === null)
    }
  })
})

describe('an alias run', () => {
  it('can be cancelled from the status bar, and frees the page', async () => {
    await mountWith({ wait: ['util', 'exec'] })
    const run = heldRun()
    await pick('wait')
    await waitFor(() => cancelButton() !== null)
    expect(status()).toBe('Running alias: wait…')
    run.line('x'.repeat(5000))
    await waitFor(() => status().startsWith('xxx'))
    expect(status().length).toBeLessThan(400)

    await fireEvent.click(cancelButton()!)
    await waitFor(() => cancelButton()?.textContent === 'Cancelling…')
    expect(cancelButton()!.disabled).toBe(true)
    expect(calls.filter(c => c.method === 'cancelAlias').map(c => c.args)).toEqual([['r1']])
    expect(barText()).toBe('') // the run says how it ended, not the request

    run.fail(new StreamError('Alias wait', 'so far\nsignal: terminated', 'alias_cancelled'))
    await waitFor(() => barText() === 'Cancelled alias: wait')
    expect(qs('.message-bar')!.classList.contains('kind-warning')).toBe(true)
    expect(cancelButton()).toBeNull()

    // The lock is free: the next action runs.
    await press('u')
    await waitFor(() => calls.some(c => c.method === 'undo'))
  })

  it('that goes on after a switch away and back: an operation started then has the status bar', async () => {
    await mountWith({ wait: ['util', 'exec'] })
    const run = heldRun()
    await pick('wait')
    await waitFor(() => cancelButton() !== null)
    cleanup() // the switch
    render(App)
    await waitFor(() => cancelButton() !== null)
    expect(status()).toBe('Running alias: wait…')
    let end!: (r: object) => void
    setApiHandler('undo', () => new Promise(res => { end = res as typeof end }))
    await press('u')
    await waitFor(() => status() === 'Working...')
    expect(cancelButton()).toBeNull() // it would stop the alias, not the undo
    end({ output: '' })
    await waitFor(() => cancelButton() !== null)
    run.end()
    await waitFor(() => cancelButton() === null)
  })

  it('can be cancelled from the palette', async () => {
    await mountWith({ wait: ['util', 'exec'] })
    expect((await palette('Cancel the running')).map(label)).not.toContain('Cancel the running alias')
    await fireEvent.keyDown(qs('.palette-input')!, { key: 'Escape' })
    await waitFor(() => qs('.palette') === null)
    heldRun()
    await pick('wait')
    await waitFor(() => cancelButton() !== null)
    await pick('Cancel the running alias')
    await waitFor(() => calls.some(c => c.method === 'cancelAlias'))
  })

  it('can still be cancelled after a switch to another tab and back', async () => {
    await mountWith({ wait: ['util', 'exec'] })
    const run = heldRun()
    await pick('wait')
    run.line('waiting for you')
    await waitFor(() => status() === 'waiting for you')

    cleanup()
    setActiveBase('/tab/1')
    await mountWith({})
    expect(cancelButton()).toBeNull()
    cleanup()
    setActiveBase('/tab/0')
    await mountWith({})
    expect(status()).toBe('waiting for you')
    await fireEvent.click(cancelButton()!)
    await waitFor(() => calls.some(c => c.method === 'cancelAlias'))
    run.fail(new StreamError('Alias wait', 'x', 'alias_cancelled'))
    await waitFor(() => cancelButton() === null)
  })

  it('that left a Git lock file behind names it', async () => {
    await mountWith({ wait: ['util', 'exec'] })
    const run = heldRun()
    await pick('wait')
    await waitFor(() => cancelButton() !== null)
    run.fail(new StreamError('Alias wait', 'x\n/r/.git/index.lock', 'alias_left_lock'))
    await waitFor(() => barText() === 'Cancelled alias: wait. jj may fail until this Git lock file is gone; delete it once no Git or jj command is running: /r/.git/index.lock')
  })

  it('that could not be stopped says so', async () => {
    await mountWith({ wait: ['util', 'exec'] })
    const run = heldRun()
    await pick('wait')
    await waitFor(() => cancelButton() !== null)
    run.fail(new StreamError('Alias wait', 'x', 'alias_not_stopped'))
    await waitFor(() => barText() === "Stopped waiting for alias wait, but lightjj couldn't stop it: some of it may still be running")
  })

  it('that ends just before Cancel arrives reports its own result', async () => {
    await mountWith({ wait: ['util', 'exec'] })
    const run = heldRun()
    setApiHandler('cancelAlias', async () => { throw new ApiError('that alias is not running', 404, 'not_running') })
    await pick('wait')
    await waitFor(() => cancelButton() !== null)
    await fireEvent.click(cancelButton()!)
    run.end()
    await waitFor(() => barText() === 'Ran alias: wait')
  })

  it('keeps Cancel when cancelling failed', async () => {
    await mountWith({ wait: ['util', 'exec'] })
    heldRun()
    setApiHandler('cancelAlias', async () => { throw new Error('network down') })
    await pick('wait')
    await waitFor(() => cancelButton() !== null)
    await fireEvent.click(cancelButton()!)
    await waitFor(() => barText() === 'network down')
    await waitFor(() => cancelButton()?.disabled === false)
  })

  it('that wants an editor says to run it in a terminal', async () => {
    await mountWith({ ed: ['describe', '-r', '@-'] })
    const run = heldRun()
    await pick('ed')
    await waitFor(() => cancelButton() !== null)
    run.fail(new StreamError('Alias ed', 'Error: Failed to edit description\nCaused by: x', 'needs_editor'))
    await waitFor(() => barText() === "Alias ed opens an editor, which lightjj can't do. Run it in a terminal: jj ed")
  })

  it('that fails names itself and the error, with the output in the details', async () => {
    await mountWith({ loud: ['util', 'exec'] })
    const run = heldRun()
    await pick('loud')
    await waitFor(() => cancelButton() !== null)
    const output = Array.from({ length: 50 }, (_, i) => `${i}`).join('\n') + '\nError: the real failure is here'
    run.fail(new StreamError('Alias loud', output))
    await waitFor(() => barText() === 'Alias loud failed: the real failure is here')
    await fireEvent.click(qs('.expand-badge')!)
    await waitFor(() => qs('.message-details pre')?.textContent === output)
  })

  it('that fails on a stale working copy still brings up its notice', async () => {
    await mountWith({ s: ['util', 'exec'] })
    const run = heldRun()
    await pick('s')
    await waitFor(() => cancelButton() !== null)
    run.fail(new StreamError('Alias s', 'Error: The working copy is stale (not updated since operation abc)\nHint: x\nexit 1\nError: script failed'))
    await waitFor(() => barText() === 'Alias s failed: script failed')
    await press('Escape')
    await waitFor(() => barText().startsWith('Working copy is stale'))
  })
})
