import { describe, it, expect, vi, afterEach } from 'vitest'
// @ts-ignore — @types/node not installed (see bundle.test.ts); vitest runs in Node
import { readdirSync, readFileSync } from 'node:fs'
import { api, closeTab, openTab, setActiveTab } from './api'
import { REQUEST_HEADER, requestId } from './request-id'

afterEach(() => { vi.unstubAllGlobals(); setActiveTab('0') })

/** Answers every request with `answer`, and notes the id each one carried. */
function record(answer: () => Promise<Response> = async () => new Response('{"output":""}')) {
  const sent: (string | null)[] = []
  vi.stubGlobal('fetch', vi.fn((_url: string, init?: RequestInit) => {
    sent.push(new Headers(init?.headers).get(REQUEST_HEADER))
    return answer()
  }))
  return sent
}

describe('request ids', () => {
  it('each is new, and long enough never to come up twice', () => {
    const ids = Array.from({ length: 1000 }, requestId)
    expect(new Set(ids).size).toBe(1000)
    for (const id of ids) expect(id).toMatch(/^[0-9a-f]{32}$/)
  })

  it('every write carries one of its own, a stream and a DELETE too', async () => {
    const sent = record()
    await api.undo()
    await api.undo()
    await api.newRevision(['@'])
    await api.gitPush(undefined, () => {}).catch(() => {}) // no done frame here
    await openTab('/repo')
    await closeTab('7')
    expect(sent).toHaveLength(6)
    for (const id of sent) expect(id).toMatch(/^[0-9a-f]{32}$/)
    expect(new Set(sent).size).toBe(6)
  })

  it('a read carries none', async () => {
    const sent = record(async () => new Response('[]'))
    await api.log('all()')
    expect(sent).toEqual([null])
  })

  // The server then answers the second try from the first (internal/api/once.go).
  it("the page's own second try carries the same one", async () => {
    let n = 0
    const sent = record(() => ++n === 1 ? Promise.reject(new TypeError('Failed to fetch')) : Promise.resolve(new Response('{"output":""}')))
    await api.fileWrite('a.txt', 'text', { expectChangeId: 'z1', baseCommitId: 'c1' })
    expect(sent).toHaveLength(2)
    expect(sent[0]).toMatch(/^[0-9a-f]{32}$/)
    expect(sent[1]).toBe(sent[0])
  })
})

// api.ts adds the id to whatever goes through it. A raw fetch elsewhere that
// writes has to do it itself.
describe('raw fetches', () => {
  /** The fetch calls in src that send something and carry no id. */
  const bare = (src: string) =>
    src.split(/\bfetch\(/).slice(1).map(call => call.slice(0, 400).split(/\n\s*\n/)[0])
      .filter(call => /\bmethod:/.test(call) && !call.includes('[REQUEST_HEADER]'))

  it.each([
    ["await fetch('/x', { method: 'POST', headers: { [REQUEST_HEADER]: requestId() } })", 0],
    ["await fetch('/x', {\n  method: 'POST',\n  body,\n})", 1],
    ["await fetch('/x')", 0],
  ])('pattern: %j → %i', (src, want) => {
    expect(bare(src)).toHaveLength(want)
  })

  it('every one that writes carries an id', () => {
    const files = (readdirSync('src', { recursive: true }) as string[])
      .filter(f => /\.(ts|svelte)$/.test(f) && !/\.test\.ts$/.test(f) && !/lib[\\/]api\.ts$/.test(f))
    expect(files.some(f => f.endsWith('ConfigModal.svelte'))).toBe(true)
    expect(files.filter(f => bare(readFileSync(`src/${f}`, 'utf8')).length > 0)).toEqual([])
  })
})
