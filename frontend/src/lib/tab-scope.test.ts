import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { bindTab, requestBase, requestRun, setActiveBase, adoptRun, _resetRuns } from './tab-scope'
import { api, onStale, onTabsChanged, onRestartRefused, listTabs, setActiveTab, workspacesForTab, servedRun, trackUserInput, wireAutoRefresh, _testInternals } from './api'

beforeEach(() => { setActiveBase('/tab/0'); _resetRuns(); _testInternals.resetActions() })
afterEach(() => vi.unstubAllGlobals())

describe('bindTab', () => {
  it('pins calls to the tab active at bind time; unbound calls follow the active tab', async () => {
    const seen: string[] = []
    const client = { go: () => { seen.push(requestBase()) }, ns: { go: () => { seen.push(requestBase()) } } }
    const bound = bindTab(client)
    setActiveBase('/tab/1')
    bound.go(); bound.ns.go(); client.go()
    expect(seen).toEqual(['/tab/0', '/tab/0', '/tab/1'])
  })

  it('restores the scope when the call throws', () => {
    const bound = bindTab({ boom() { throw new Error('x') } })
    setActiveBase('/tab/1')
    expect(() => bound.boom()).toThrow('x')
    expect(requestBase()).toBe('/tab/1')
  })

  // The proxy relies on api methods resolving their URL before the first await.
  it('real api: a two-request flow that outlives a tab switch stays in its tab', async () => {
    const urls: string[] = []
    vi.stubGlobal('fetch', vi.fn(async (u: string) => {
      urls.push(u)
      return new Response(JSON.stringify({ content: 'x', output: '' }), { status: 200 })
    }))
    const bound = bindTab(api)
    const flow = (async () => {
      await bound.fileShow('c-bind-test', 'README.md')
      await bound.fileWrite('README.md', 'x')
      await bound.annotations.list('zzz')
    })()
    setActiveTab('1')
    await flow
    expect(urls).toHaveLength(3)
    expect(urls.every(u => u.startsWith('/tab/0/'))).toBe(true)
  })
})

describe('op-ids come only from the active tab', () => {
  it('a background tab\'s response does not mark this tab stale', async () => {
    vi.stubGlobal('fetch', vi.fn(async (u: string) => new Response('{}', {
      status: 200, headers: { 'X-JJ-Op-Id': u.startsWith('/tab/5') ? 'op-other-repo' : 'op-mine' },
    })))
    const cb = vi.fn()
    const off = onStale(cb)
    _testInternals.lastOpId = 'op-mine'
    await workspacesForTab('5')
    await Promise.resolve()
    expect(cb).not.toHaveBeenCalled()
    expect(_testInternals.lastOpId).toBe('op-mine')
    off()
  })

  it('a response from the previous tab cannot reseed the new one', async () => {
    let release!: () => void
    vi.stubGlobal('fetch', vi.fn(() => new Promise(r => {
      release = () => r(new Response('[]', { status: 200, headers: { 'X-JJ-Op-Id': 'op-old-tab' } }))
    })))
    const p = api.log()
    setActiveTab('1')
    release()
    await p
    expect(_testInternals.lastOpId).toBeNull()
  })
})

// The launch tab is /tab/0 in every server run. A page left open over a restart
// sends the run of the tab list it holds, and the server refuses another run's.
describe('run token', () => {
  const where = (...pairs: [string, string][]) => new Map(pairs)
  const json = (body: unknown, status = 200, headers: Record<string, string> = {}) =>
    new Response(JSON.stringify(body), { status, headers })

  it('nothing is sent until a list brings a run; then every request carries it', async () => {
    const sent: (string | null)[] = []
    vi.stubGlobal('fetch', vi.fn(async (_u: string, init?: RequestInit) => {
      sent.push(new Headers(init?.headers).get('X-Lightjj-Run'))
      return json([], 200, { 'X-Lightjj-Run': 'r1' })
    }))
    const { run } = await listTabs()
    expect(run).toBe('r1')
    expect(sent).toEqual([null])
    adoptRun(run, where(['0', '/a']))
    await api.newRevision(['@'])
    await api.gitPush(undefined, () => {}).catch(() => {}) // a stream: same header
    expect(sent).toEqual([null, 'r1', 'r1'])
  })

  it('a client bound before a restart keeps working while its tab is the same workspace', () => {
    adoptRun('r1', where(['0', '/a'], ['7', '/b']))
    const seen: (string | null)[] = []
    const client = { go: () => { seen.push(requestRun()) } }
    const onA = bindTab(client, '/tab/0')
    const onB = bindTab(client, '/tab/7')
    // Relaunched from another workspace: tab 0 is /c now, and /b came back as 9.
    adoptRun('r2', where(['0', '/c'], ['9', '/b']))
    onA.go(); onB.go(); client.go()
    expect(seen).toEqual(['r1', 'r1', 'r2'])
    // Relaunched on /a again: the client bound to /a's tab 0 is right again.
    adoptRun('r3', where(['0', '/a']))
    seen.length = 0
    onA.go()
    expect(seen).toEqual(['r3'])
  })

  // Clients bound when the App mounts, before its first tab list arrives, count as
  // bound in the run the page loaded from.
  it('a client bound before the first list belongs to the run that list is from', () => {
    const seen: (string | null)[] = []
    const onLaunch = bindTab({ go: () => { seen.push(requestRun()) } })
    adoptRun('r1', where(['0', '/a']))
    onLaunch.go()
    adoptRun('r2', where(['0', '/b']))
    onLaunch.go()
    expect(seen).toEqual(['r1', 'r1'])
  })

  // The server writes its token into the page (internal/api/frontend.go).
  it('the page reads the run that served it; Vite\'s dev server writes none', () => {
    expect(servedRun()).toBeNull()
    const meta = document.createElement('meta')
    meta.name = 'lightjj-run'
    meta.content = ''
    document.head.append(meta)
    try {
      expect(servedRun()).toBeNull()
      meta.content = 'r0'
      expect(servedRun()).toBe('r0')
    } finally { meta.remove() }
  })

  // A page served by r1 whose first list never came: it still sends r1, and a
  // client bound then is refused once a list says the server is another run.
  it('the served run is sent before any list, and a list from another run is a new one', () => {
    expect(adoptRun('r1', where())).toBe(false)
    expect(requestRun()).toBe('r1')
    const seen: (string | null)[] = []
    const onLaunch = bindTab({ go: () => { seen.push(requestRun()) } })
    expect(adoptRun('r1', where(['0', '/a']))).toBe(false) // its own run's list
    expect(adoptRun('r2', where(['0', '/a']))).toBe(true)
    onLaunch.go()
    expect(seen).toEqual(['r2']) // the list said tab 0 was /a in r1 too
    _resetRuns()
    adoptRun('r1', where()) // served, then no list from r1
    seen.length = 0
    const early = bindTab({ go: () => { seen.push(requestRun()) } })
    expect(adoptRun('r2', where(['0', '/b']))).toBe(true)
    early.go()
    expect(seen).toEqual(['r1']) // nothing says where it was bound: refused
  })

  it('a server without run tokens is sent none', () => {
    adoptRun(null, where(['0', '/a']))
    expect(requestRun()).toBeNull()
  })

  it('a refusal asks for the tab list; an action, not a read or the heartbeat, is reported', async () => {
    adoptRun('r1', where(['0', '/a']))
    const changed = vi.fn(), refused = vi.fn()
    const off = [onTabsChanged(changed), onRestartRefused(refused)]
    vi.stubGlobal('fetch', vi.fn(async () =>
      json({ error: "lightjj restarted, so this didn't run: try again", code: 'server_restarted' }, 409)))
    await expect(api.log()).rejects.toThrow("lightjj restarted, so the page couldn't reload: try again")
    await api.setFocus({ change_id: 'x' })
    expect([changed.mock.calls.length, refused.mock.calls.length]).toEqual([2, 0])
    await expect(api.newRevision(['@'])).rejects.toMatchObject({ code: 'server_restarted' })
    await expect(api.gitPush(undefined, () => {})).rejects.toMatchObject({ code: 'server_restarted' })
    expect([changed.mock.calls.length, refused.mock.calls.length]).toEqual([4, 2])
    // Background writes the user didn't make: no news to them.
    await expect(api.saveRecentActions({})).rejects.toMatchObject({ code: 'server_restarted' })
    expect([changed.mock.calls.length, refused.mock.calls.length]).toEqual([5, 2])
    off.forEach(f => f())
  })

  // The snapshot the page takes when it becomes visible again: often the very
  // first request after a restart, as the user comes back to the page.
  it('a refused focus snapshot is not reported as an action', async () => {
    adoptRun('r1', where(['0', '/a']))
    const changed = vi.fn(), refused = vi.fn()
    const off = [onTabsChanged(changed), onRestartRefused(refused)]
    vi.stubGlobal('EventSource', class extends EventTarget { readyState = 1; close() {} })
    const sent: string[] = []
    vi.stubGlobal('fetch', vi.fn(async (url: string) => {
      sent.push(url)
      return json({ error: "lightjj restarted, so this didn't run: try again", code: 'server_restarted' }, 409)
    }))
    const stop = wireAutoRefresh()
    try {
      document.dispatchEvent(new Event('visibilitychange'))
      await vi.waitFor(() => expect(changed).toHaveBeenCalled())
      expect(sent).toEqual(['/tab/0/api/snapshot'])
      expect(refused).not.toHaveBeenCalled()
    } finally {
      stop()
      off.forEach(f => f())
    }
  })

  // Whether a refused write cut an action short: an earlier write of the same
  // action (no keydown or pointerdown between, other than while a step was in
  // flight or a modifier alone) went through.
  it('a refusal says partway when the same action already wrote', async () => {
    adoptRun('r1', where(['0', '/a']))
    const refused = vi.fn()
    const off = [onRestartRefused(refused), trackUserInput()]
    let restarted = false
    let hold: Promise<void> | null = null
    vi.stubGlobal('fetch', vi.fn(async () => {
      if (hold) await hold
      return restarted
        ? json({ error: "lightjj restarted, so this didn't run: try again", code: 'server_restarted' }, 409)
        : json({ output: '' })
    }))
    const key = (k = 'n') => window.dispatchEvent(new KeyboardEvent('keydown', { key: k }))
    const click = () => window.dispatchEvent(new PointerEvent('pointerdown'))
    try {
      // One action: a rebase went through, then the restart refused the abandon.
      key()
      await api.rebase(['a'], 'b', '-s', '-d')
      restarted = true
      await expect(api.abandon(['c'])).rejects.toMatchObject({ code: 'server_restarted' })
      expect(refused.mock.calls).toEqual([[true]])
      // A new action, whatever the earlier one did: nothing of it ran.
      click()
      await expect(api.newRevision(['@'])).rejects.toMatchObject({ code: 'server_restarted' })
      expect(refused.mock.calls.at(-1)).toEqual([false])
      // Keys pressed while a step is on its way, and a modifier alone between
      // steps (Cmd+Tab to the terminal that relaunches lightjj), are part of it.
      restarted = false
      key()
      let release!: () => void
      hold = new Promise(r => { release = r })
      const first = api.rebase(['a'], 'b', '-s', '-d')
      key('j'); click()
      release(); await first
      hold = null
      key('Meta'); key('Alt')
      restarted = true
      await expect(api.abandon(['c'])).rejects.toMatchObject({ code: 'server_restarted' })
      expect(refused.mock.calls.at(-1)).toEqual([true])
      // A write the page made by itself doesn't count as the user's action.
      restarted = false
      key()
      await api.saveRecentActions({})
      restarted = true
      await expect(api.newRevision(['@'])).rejects.toMatchObject({ code: 'server_restarted' })
      expect(refused.mock.calls.at(-1)).toEqual([false])
      // Nor does a read.
      restarted = false
      key()
      await api.getFocus()
      restarted = true
      await expect(api.newRevision(['@'])).rejects.toMatchObject({ code: 'server_restarted' })
      expect(refused.mock.calls.at(-1)).toEqual([false])
    } finally {
      off.forEach(f => f())
    }
  })
})
