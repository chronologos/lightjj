import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, fireEvent, cleanup } from '@testing-library/svelte'
import { EditorView } from '@codemirror/view'
import ConfigModal from './ConfigModal.svelte'
import { config } from './config.svelte'
import { createUnsaved, UNSAVED_KEY } from './unsaved'
import { waitFor } from '../testutil/wait-for'
import { parse as parseJsonc } from 'jsonc-parser'

describe('jsonc-parser integration', () => {
  it('parses JSONC with comments and trailing commas', () => {
    const text = `{
      // my comment
      "theme": "dark",
      "splitView": true, // trailing
    }`
    const obj = parseJsonc(text)
    expect(obj.theme).toBe('dark')
    expect(obj.splitView).toBe(true)
  })

  it('surfaces errors via the errors array for malformed input', () => {
    // jsonc-parser 3.3.1's default parse swallows errors and returns `{}`
    // (not undefined) on a fundamentally broken document — the save path
    // therefore MUST pass an errors array and check errors.length > 0 to
    // distinguish "valid empty object" from "broken input".
    const errors: Array<{ error: number; offset: number; length: number }> = []
    const obj = parseJsonc('{not json', errors)
    expect(obj).toEqual({})
    expect(errors.length).toBeGreaterThan(0)
  })
})

describe('saving', () => {
  // `raw` is the text the editor opens with; settings saves answer `status`.
  let raw: string, status: number, saves: Record<string, unknown>[]
  beforeEach(() => {
    saves = []
    config.theme = 'dark' // whatever the test before left: setting it to what it is saves nothing
    vi.stubGlobal('fetch', async (url: string, init?: RequestInit) => {
      if (init?.method !== 'POST') return new Response(raw)
      if (url === '/api/config/raw') return new Response(null)
      saves.push(JSON.parse(init.body as string))
      return new Response('{"error": "refused"}', { status })
    })
  })
  afterEach(() => { cleanup(); vi.unstubAllGlobals() })

  /** Opens the editor on `raw`, replaces its text and saves. */
  async function editTo(text: string) {
    const onclose = vi.fn()
    const r = render(ConfigModal, { props: { open: true, onclose, onerror: vi.fn() } })
    await waitFor(() => r.container.querySelector('.cm-editor') !== null)
    const view = EditorView.findFromDOM(r.container.querySelector('.cm-editor') as HTMLElement)!
    view.dispatch({ changes: { from: 0, to: view.state.doc.length, insert: text } })
    await fireEvent.click([...r.container.querySelectorAll('button')].find(b => b.textContent === 'Save')!)
    await waitFor(() => onclose.mock.calls.length === 1)
  }

  it('text typed during a save stays, and is saved by the next one', async () => {
    raw = '{}'; status = 200
    const answer = fetch
    const texts: string[] = []
    let land: (() => void) | undefined
    vi.stubGlobal('fetch', async (url: string, init?: RequestInit) => {
      if (init?.method === 'POST' && url === '/api/config/raw') {
        texts.push(init.body as string)
        await new Promise<void>(r => { land = r })
      }
      return answer(url, init)
    })
    const onclose = vi.fn()
    const r = render(ConfigModal, { props: { open: true, onclose, onerror: vi.fn() } })
    await waitFor(() => r.container.querySelector('.cm-editor') !== null)
    const view = EditorView.findFromDOM(r.container.querySelector('.cm-editor') as HTMLElement)!
    const type = (insert: string) => view.dispatch({ changes: { from: 0, to: view.state.doc.length, insert } })
    const save = () => fireEvent.click([...r.container.querySelectorAll('button')].find(b => b.textContent === 'Save')!)
    type('{"fontSize": 15}')
    await save()
    await waitFor(() => land !== undefined)
    type('{"fontSize": 16}')
    land!()
    await waitFor(() => [...r.container.querySelectorAll('button')].some(b => b.textContent === 'Save' && !b.disabled))
    expect(onclose).not.toHaveBeenCalled()
    expect([view.dom.isConnected, view.state.doc.toString()]).toEqual([true, '{"fontSize": 16}'])
    land = undefined
    await save()
    await waitFor(() => land !== undefined)
    land!()
    await waitFor(() => onclose.mock.calls.length === 1)
    expect(texts).toEqual(['{"fontSize": 15}', '{"fontSize": 16}'])
    expect(config.fontSize).toBe(16)
  })

  it('a key deleted from the text goes back to its default at once', async () => {
    status = 200
    raw = '{ "theme": "light", "splitView": true }'
    config.theme = 'light'
    await editTo('{ "splitView": true }')
    expect([config.theme, config.splitView]).toEqual(['dark', true])
  })

  // "Config has a syntax error — open the editor to fix": the theme picked
  // before that was refused, and the text never had it.
  it('fixing a syntax error keeps, and saves, a change it had refused', async () => {
    status = 422
    raw = '{ "splitView": true }}'
    config.theme = 'light'
    await waitFor(() => saves.length === 1 && config.lastError === 'refused', { timeout: 3000 })

    status = 200
    await editTo('{ "splitView": true }')
    expect(config.theme).toBe('light')
    await waitFor(() => saves.length === 2, { timeout: 3000 })
    expect(saves[1]).toEqual({ theme: 'light' })
  })

  it('a key deleted while fixing a syntax error goes back to its default', async () => {
    status = 422
    raw = '{ "theme": "nord", "splitView": true }}'
    config.theme = 'light'
    config.fontSize = 12
    await waitFor(() => saves.length === 1 && config.lastError === 'refused', { timeout: 3000 })

    status = 200
    await editTo('{ "splitView": true }')
    expect([config.theme, config.fontSize]).toEqual(['dark', 12])
    await waitFor(() => saves.length === 2, { timeout: 3000 })
    expect(saves[1]).toEqual({ fontSize: 12 })
  })
})

// The editor read the file while the change still waited for its debounce, so
// its text didn't have it and saving that text took the change back.
describe('a setting changed just before the editor opens', () => {
  afterEach(() => { cleanup(); vi.unstubAllGlobals() })

  it('reaches the file before the editor reads it, and survives the save', async () => {
    config.theme = 'dark'
    await config.settled()
    const calls: string[] = []
    let file: Record<string, unknown> = { splitView: true }
    let answer = () => {}
    vi.stubGlobal('fetch', async (url: string, init?: RequestInit) => {
      calls.push(`${init?.method ?? 'GET'} ${url}`)
      if (init?.method !== 'POST') return new Response(JSON.stringify(file))
      if (url === '/api/config/raw') { file = JSON.parse(init.body as string); return new Response(null) }
      await new Promise<void>(r => { answer = r }) // a save that takes its time
      file = { ...file, ...JSON.parse(init.body as string) }
      return new Response(null)
    })

    config.theme = 'light'
    const onclose = vi.fn()
    const r = render(ConfigModal, { props: { open: true, onclose, onerror: vi.fn() } })
    await waitFor(() => calls.length > 0)
    expect(calls).toEqual(['POST /api/config'])
    answer()
    await waitFor(() => r.container.querySelector('.cm-editor') !== null)
    expect(calls).toEqual(['POST /api/config', 'GET /api/config/raw'])

    await fireEvent.click([...r.container.querySelectorAll('button')].find(b => b.textContent === 'Save')!)
    await waitFor(() => onclose.mock.calls.length === 1)
    expect(file).toEqual({ splitView: true, theme: 'light' })
    expect(config.theme).toBe('light')
  })
})

describe('closing with changed text', () => {
  let confirmSpy: ReturnType<typeof vi.spyOn>
  beforeEach(() => {
    vi.stubGlobal('fetch', async () => new Response('{"a": 1}'))
    confirmSpy = vi.spyOn(window, 'confirm').mockReturnValue(false) as never
  })
  afterEach(() => { cleanup(); confirmSpy.mockRestore(); vi.unstubAllGlobals() })

  async function open(edit: boolean) {
    const onclose = vi.fn(), unsaved = createUnsaved()
    const r = render(ConfigModal, { props: { open: true, onclose, onerror: vi.fn() }, context: new Map([[UNSAVED_KEY, unsaved]]) })
    await waitFor(() => r.container.querySelector('.cm-editor') !== null)
    if (edit) EditorView.findFromDOM(r.container.querySelector('.cm-editor') as HTMLElement)!.dispatch({ changes: { from: 0, insert: ' ' } })
    const ways: [string, () => unknown][] = [
      ['backdrop', () => fireEvent.click(r.container.querySelector('.modal-backdrop')!)],
      ['Cancel', () => fireEvent.click([...r.container.querySelectorAll('button')].find(b => b.textContent === 'Cancel')!)],
      ['requestClose', () => (r.component as unknown as { requestClose(): boolean }).requestClose()],
    ]
    return { onclose, unsaved, ways }
  }

  it('asks, stays open when declined, closes when accepted; counts for tab switch and reload only', async () => {
    const { onclose, unsaved, ways } = await open(true)
    expect([unsaved.any('selection'), unsaved.any('view'), unsaved.any('tab')]).toEqual([false, false, true])
    for (const [, close] of ways) await close()
    expect(confirmSpy).toHaveBeenCalledTimes(ways.length)
    expect(onclose).not.toHaveBeenCalled()
    confirmSpy.mockReturnValue(true as never)
    await ways[0][1]()
    expect(onclose).toHaveBeenCalledTimes(1)
  })

  it('untouched text closes without asking', async () => {
    const { onclose, ways } = await open(false)
    for (const [, close] of ways) await close()
    expect(confirmSpy).not.toHaveBeenCalled()
    expect(onclose).toHaveBeenCalledTimes(ways.length)
  })
})
