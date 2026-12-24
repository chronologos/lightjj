import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { flushSync } from 'svelte'

// config.svelte.ts delegates recentActions to the recent-actions store; mock
// it so this test exercises config persistence only (no api.ts in the graph).
vi.mock('./recent-actions.svelte', () => ({
  recentActionsStore: { all: {} },
}))

interface FetchCall { url: string; method: string; body?: string }

let fetchCalls: FetchCall[]
let remoteConfig: Record<string, unknown>

// vi.resetModules() per test → fresh config singleton (the module hydrates at
// load time via fetch('/api/config')).
async function loadConfig() {
  const mod = await import('./config.svelte')
  await mod.config.ready
  flushSync() // run the post-hydration save effect
  return mod.config
}

beforeEach(() => {
  vi.resetModules()
  vi.useFakeTimers()
  fetchCalls = []
  remoteConfig = { theme: 'nord', splitView: true, fontSize: 15 }
  vi.stubGlobal('fetch', vi.fn(async (url: string, init?: RequestInit) => {
    const method = init?.method ?? 'GET'
    fetchCalls.push({ url: String(url), method, body: init?.body as string | undefined })
    return {
      ok: true,
      status: 200,
      headers: { get: () => null },
      json: () => Promise.resolve(method === 'GET' ? remoteConfig : {}),
    }
  }))
})

afterEach(() => {
  vi.useRealTimers()
  vi.unstubAllGlobals()
})

const posts = () => fetchCalls.filter(c => c.method === 'POST')
const saves = () => fetchCalls.filter(c => c.method !== 'GET')

describe('config dirty-key saves (cross-instance lost-update fix)', () => {
  it('hydration applies remote values without POSTing anything back', async () => {
    const config = await loadConfig()
    expect(config.theme).toBe('nord')
    expect(config.splitView).toBe(true)

    await vi.advanceTimersByTimeAsync(1000) // let any debounced flush fire
    expect(posts()).toHaveLength(0)
  })

  it('POSTs only the locally-changed key, never the full snapshot', async () => {
    const config = await loadConfig()

    config.theme = 'dark'
    flushSync()
    await vi.advanceTimersByTimeAsync(1000)

    expect(posts()).toHaveLength(1)
    const body = JSON.parse(posts()[0].body!) as Record<string, unknown>
    // The core property: a flush carries ONLY this instance's changes.
    // A second instance's concurrent change to splitView/fontSize/etc. can no
    // longer be reverted by this instance's stale hydrated values.
    expect(body).toEqual({ theme: 'dark' })
  })

  it('accumulates multiple changed keys into one partial flush', async () => {
    const config = await loadConfig()

    config.theme = 'dark'
    config.fontSize = 12
    flushSync()
    await vi.advanceTimersByTimeAsync(1000)

    expect(posts()).toHaveLength(1)
    const body = JSON.parse(posts()[0].body!) as Record<string, unknown>
    expect(Object.keys(body).sort()).toEqual(['fontSize', 'theme'])
    expect(body.theme).toBe('dark')
    expect(body.fontSize).toBe(12)
  })

  it('keys dirtied after a flush start a fresh dirty set', async () => {
    const config = await loadConfig()

    config.theme = 'dark'
    flushSync()
    await vi.advanceTimersByTimeAsync(1000)

    config.revisionPanelWidth = 500
    flushSync()
    await vi.advanceTimersByTimeAsync(1000)

    expect(posts()).toHaveLength(2)
    const second = JSON.parse(posts()[1].body!) as Record<string, unknown>
    expect(second).toEqual({ revisionPanelWidth: 500 }) // theme NOT re-sent
  })

  it('applySavedFile (ConfigModal live-apply) does not POST', async () => {
    const config = await loadConfig()

    config.applySavedFile({ theme: 'gruvbox-dark', fontSize: 13 }, remoteConfig)
    flushSync()
    await vi.advanceTimersByTimeAsync(1000)

    expect(config.theme).toBe('gruvbox-dark')
    expect(posts()).toHaveLength(0) // values are already on disk — no echo
  })
})

// The file is the authority once read. Keys it lacked used to keep the value
// cached in localStorage for good: deleting one in Edit config did nothing, and
// an instance on another port (no cache) disagreed.
describe('a key config.json lacks is at its default', () => {
  const cached = () => JSON.parse(localStorage.getItem('lightjj-config')!) as Record<string, unknown>
  /** Answers every save with `status`; loads get remoteConfig. */
  function stubSaves(status: number) {
    vi.stubGlobal('fetch', vi.fn(async (url: string, init?: RequestInit) => {
      const method = init?.method ?? 'GET'
      fetchCalls.push({ url: String(url), method, body: init?.body as string | undefined })
      return new Response(JSON.stringify(method === 'GET' ? remoteConfig : {}), { status: method === 'GET' ? 200 : status })
    }))
  }
  /** A page load: a fresh module over the same localStorage. */
  async function reload() {
    vi.resetModules()
    return loadConfig()
  }
  async function settle() {
    flushSync()
    await vi.advanceTimersByTimeAsync(1000)
  }
  beforeEach(() => localStorage.clear())
  afterEach(() => localStorage.clear())

  it('on load, over a cached value, without saving anything', async () => {
    localStorage.setItem('lightjj-config', JSON.stringify({ theme: 'light', fontSize: 11, splitView: true }))
    remoteConfig = { splitView: true }
    const config = await loadConfig()
    expect([config.theme, config.fontSize, config.splitView]).toEqual(['dark', 14, true])
    await settle()
    expect(cached()).toMatchObject({ theme: 'dark', fontSize: 14, splitView: true })
    expect(posts()).toHaveLength(0)
  })

  it('after the user deletes it in Edit config, also when its own save was still pending', async () => {
    const config = await loadConfig()
    config.fontSize = 11
    flushSync()
    config.applySavedFile({ splitView: true }, remoteConfig) // opened with theme and fontSize
    expect([config.theme, config.fontSize, config.splitView]).toEqual(['dark', 14, true])
    await settle()
    expect(posts()).toHaveLength(0) // posting fontSize would put the deleted key back
  })

  // The syntax-error notice sends the user to the editor just when their
  // earlier changes were refused. Fixing the file there isn't deleting a key
  // that its text never had.
  it.each([422, 500, 409])('but a change refused with %i is saved after an Edit config save that never showed its key', async status => {
    remoteConfig = { splitView: true, fontSize: 11 }
    stubSaves(status)
    let config = await loadConfig()
    config.theme = 'light'
    config.fontSize = 15
    await settle()
    expect(posts()).toHaveLength(1)

    stubSaves(200)
    config.applySavedFile({ splitView: true }, remoteConfig)
    // fontSize was there and the user deleted it: default, refused change or not.
    expect([config.theme, config.fontSize]).toEqual(['light', 14])
    await settle()
    expect(posts().slice(1).map(p => JSON.parse(p.body!))).toEqual([{ theme: 'light' }])

    remoteConfig = { splitView: true } // saved, then deleted from the file by hand
    config = await reload()
    expect([config.theme, config.fontSize]).toEqual(['dark', 14])
  })

  it('but the cached copy stays when the file could not be read', async () => {
    localStorage.setItem('lightjj-config', JSON.stringify({ theme: 'light' }))
    vi.stubGlobal('fetch', async () => new Response('{"error":"cannot read config"}', { status: 500 }))
    expect((await loadConfig()).theme).toBe('light')
  })

  it('but a change made before the load answered is kept, and saved', async () => {
    const { config } = await import('./config.svelte')
    config.theme = 'light'
    config.revisionPanelWidth = 500
    await config.ready
    expect([config.theme, config.revisionPanelWidth]).toEqual(['light', 500])
    await settle()
    expect(JSON.parse(posts()[0].body!)).toEqual({ theme: 'light', revisionPanelWidth: 500 })
  })

  // A read-only config.json (home-manager) never gets the change, so the cache
  // is all there is: a reload must not reset it, or What's New comes back on
  // every page load.
  it('but a change the file never accepted survives reloads until a save goes through', async () => {
    remoteConfig = { theme: 'nord' }
    stubSaves(409)
    let config = await loadConfig()
    config.tutorialVersion = '1.2.3'
    config.theme = 'light'
    await settle()
    for (let i = 0; i < 2; i++) {
      config = await reload()
      expect(config.tutorialVersion).toBe('1.2.3')
      expect(config.theme).toBe('nord') // the file's own value wins
      await settle()
    }

    stubSaves(200)
    config.tutorialVersion = '1.2.4'
    await settle()
    // Saved, then deleted from the file: back to the default.
    expect((await reload()).tutorialVersion).toBe('')
  })
})

// Two instances on one config.json each know only the choices it had when their
// page loaded. Saving the whole map erased what the other had chosen since. The
// server's half: TestHandleConfigSet_ChoicesMergeIntoTheFile.
describe('remote eyes and hidden authors are saved one choice at a time', () => {
  const on = { visible: true }, off = { visible: false }
  let status: number
  const bodies = () => saves().map(p => JSON.parse(p.body!) as unknown)
  async function settle() {
    flushSync()
    await vi.advanceTimersByTimeAsync(1000)
  }
  async function reload() {
    vi.resetModules()
    return loadConfig()
  }
  beforeEach(() => {
    localStorage.clear()
    status = 200
    remoteConfig = {
      remoteVisibility: { '/a': { origin: on, gone: on }, '/b': { origin: on } },
      hiddenCommentAuthors: ['bot'],
    }
    vi.stubGlobal('fetch', async (url: string, init?: RequestInit) => {
      const method = init?.method ?? 'GET'
      fetchCalls.push({ url: String(url), method, body: init?.body as string | undefined })
      return new Response(JSON.stringify(method === 'GET' ? remoteConfig : {}), { status: method === 'GET' ? 200 : status })
    })
  })
  afterEach(() => localStorage.clear())

  it('posts the eye that moved, not the other repos and remotes', async () => {
    const config = await loadConfig()
    config.remoteVisibility = { ...config.remoteVisibility, '/a': { ...config.remoteVisibility['/a'], origin: off } }
    await settle()
    expect(bodies()).toEqual([{ remoteVisibility: { '/a': { origin: off } } }])
    expect(config.remoteVisibility).toEqual({ '/a': { origin: off, gone: on }, '/b': { origin: on } })
  })

  it('posts the author hidden or shown again, and null for a choice that is gone', async () => {
    const config = await loadConfig()
    config.hiddenCommentAuthors = [...config.hiddenCommentAuthors, 'al']
    await settle()
    config.hiddenCommentAuthors = config.hiddenCommentAuthors.filter(a => a !== 'bot')
    config.remoteVisibility = { '/b': { origin: on } }
    await settle()
    expect(bodies()).toEqual([
      { hiddenCommentAuthors: { al: true } },
      { hiddenCommentAuthors: { bot: null }, remoteVisibility: { '/a': { origin: null, gone: null } } },
    ])
    expect(config.hiddenCommentAuthors).toEqual(['al'])
  })

  it('a refused choice survives reloads beside the choices the file has, and is dropped once saved', async () => {
    status = 409
    let config = await loadConfig()
    config.remoteVisibility = { ...config.remoteVisibility, '/c': { origin: on } }
    await settle()
    config = await reload()
    expect(config.remoteVisibility).toEqual({ '/a': { origin: on, gone: on }, '/b': { origin: on }, '/c': { origin: on } })

    status = 200
    config.remoteVisibility = { ...config.remoteVisibility, '/c': { origin: off } }
    await settle()
    expect((await reload()).remoteVisibility).toEqual(remoteConfig.remoteVisibility) // deleted by hand since
  })

  it('a refused choice goes along with the next change to its key after a reload, and only with that', async () => {
    status = 500
    let config = await loadConfig()
    config.hiddenCommentAuthors = [...config.hiddenCommentAuthors, 'al']
    config.remoteVisibility = { ...config.remoteVisibility, '/c': { origin: on } }
    config.tutorialVersion = '1.2.3'
    await settle()
    config = await reload()
    status = 200
    fetchCalls = []
    config.theme = 'light'
    await settle()
    config.hiddenCommentAuthors = [...config.hiddenCommentAuthors, 'bo']
    await settle()
    config.hiddenCommentAuthors = [...config.hiddenCommentAuthors, 'cy']
    await settle()
    expect(bodies()).toEqual([
      { theme: 'light' },
      { hiddenCommentAuthors: { al: true, bo: true } },
      { hiddenCommentAuthors: { cy: true } }, // 'al' is saved now
    ])
  })

  it('Edit config decides the choices in its text; a refused one it never showed is posted again', async () => {
    status = 422
    const config = await loadConfig()
    config.remoteVisibility = { '/a': { origin: off, gone: on }, '/b': { origin: on }, '/c': { origin: on } }
    await settle()
    status = 200
    config.applySavedFile({ remoteVisibility: { '/b': { origin: on } } } as never, remoteConfig) // '/a' deleted
    expect(config.remoteVisibility).toEqual({ '/b': { origin: on }, '/c': { origin: on } })
    expect(config.hiddenCommentAuthors).toEqual([])
    await settle()
    expect(bodies().slice(1)).toEqual([{ remoteVisibility: { '/c': { origin: on } } }])
  })

  // An older lightjj started on this page's port: it writes a POSTed choice over
  // the whole key, so choices take a route that it doesn't have.
  describe.each([404, 405])('on a server that answers PATCH with %i', refusal => {
    let older: boolean
    beforeEach(() => {
      older = true
      vi.stubGlobal('fetch', async (url: string, init?: RequestInit) => {
        const method = init?.method ?? 'GET'
        fetchCalls.push({ url: String(url), method, body: init?.body as string | undefined })
        if (older && method === 'PATCH') return new Response('404 page not found', { status: refusal })
        if (method === 'POST') await new Promise(r => setTimeout(r, 50)) // the refusal comes first
        return new Response(JSON.stringify(method === 'GET' ? remoteConfig : {}))
      })
    })
    const sent = () => saves().map(s => [s.method, JSON.parse(s.body!) as unknown])

    it('no choice is posted, the page says so, and whole values are still saved', async () => {
      const config = await loadConfig()
      config.hiddenCommentAuthors = [...config.hiddenCommentAuthors, 'al']
      config.remoteVisibility = { ...config.remoteVisibility, '/a': { ...config.remoteVisibility['/a'], origin: off } }
      config.theme = 'light'
      await settle()
      expect(sent()).toEqual([
        ['POST', { theme: 'light' }],
        ['PATCH', { hiddenCommentAuthors: { al: true }, remoteVisibility: { '/a': { origin: off } } }],
      ])
      expect(config.choicesRefused).toBe(true)
      expect(config.lastError).toBeNull()
      expect(JSON.parse(localStorage.getItem('lightjj-config-unsaved')!)).toHaveLength(2) // the theme isn't one

      // A later whole value goes through and doesn't take the notice away.
      config.theme = 'dark'
      await settle()
      expect(posts().map(p => JSON.parse(p.body!) as unknown)).toEqual([{ theme: 'light' }, { theme: 'dark' }])
      expect(config.choicesRefused).toBe(true)
    })

    it('a save of choices that goes through clears the notice and sends what was refused', async () => {
      const config = await loadConfig()
      config.hiddenCommentAuthors = [...config.hiddenCommentAuthors, 'al']
      await settle()
      expect(config.choicesRefused).toBe(true)
      older = false
      config.hiddenCommentAuthors = [...config.hiddenCommentAuthors, 'bo']
      await settle()
      expect(sent().at(-1)).toEqual(['PATCH', { hiddenCommentAuthors: { al: true, bo: true } }])
      expect(config.choicesRefused).toBe(false)
      expect(localStorage.getItem('lightjj-config-unsaved')).toBe('[]')
    })

    it('once dismissed, the notice stays away', async () => {
      const config = await loadConfig()
      config.hiddenCommentAuthors = [...config.hiddenCommentAuthors, 'al']
      await settle()
      config.dismissChoicesRefused()
      expect(config.choicesRefused).toBe(false)
      config.hiddenCommentAuthors = [...config.hiddenCommentAuthors, 'bo']
      await settle()
      expect(saves()).toHaveLength(2)
      expect(config.choicesRefused).toBe(false)
    })
  })

  it('hand-edited values of the wrong shape read as no choices', async () => {
    remoteConfig = { remoteVisibility: { '/a': null, '/b': { origin: null, up: on } }, hiddenCommentAuthors: null }
    const config = await loadConfig()
    expect(config.remoteVisibility).toEqual({ '/b': { up: on } })
    expect(config.hiddenCommentAuthors).toEqual([])
  })
})

describe('config read-only notice (409 config_read_only)', () => {
  // POSTs answer with `post`; GETs keep the default remote config.
  function stubPosts(post: () => { status: number; body: unknown }) {
    vi.stubGlobal('fetch', vi.fn(async (url: string, init?: RequestInit) => {
      const method = init?.method ?? 'GET'
      fetchCalls.push({ url: String(url), method, body: init?.body as string | undefined })
      const { status, body } = method === 'GET' ? { status: 200, body: remoteConfig } : post()
      return {
        ok: status >= 200 && status < 300,
        status,
        headers: { get: () => null },
        json: () => Promise.resolve(body),
      }
    }))
  }
  const readOnly = { status: 409, body: { error: 'config.json links to /nix/store/x, which is read-only', code: 'config_read_only' } }

  async function change(config: Awaited<ReturnType<typeof loadConfig>>, theme: string) {
    config.theme = theme
    flushSync()
    await vi.advanceTimersByTimeAsync(1000)
  }

  it('a refused save surfaces the server message, not a syntax error', async () => {
    stubPosts(() => readOnly)
    const config = await loadConfig()
    await change(config, 'dark')

    expect(config.readOnlyError).toBe(readOnly.body.error)
    expect(config.lastError).toBeNull()
  })

  it('once dismissed, later refused saves stay quiet', async () => {
    stubPosts(() => readOnly)
    const config = await loadConfig()
    await change(config, 'dark')
    config.dismissReadOnly()
    expect(config.readOnlyError).toBeNull()

    await change(config, 'light')
    expect(posts()).toHaveLength(2)
    expect(config.readOnlyError).toBeNull()
  })

  it('other failures (500, a 409 without the code) are not read-only', async () => {
    let next = { status: 500, body: { error: 'disk full' } as unknown }
    stubPosts(() => next)
    const config = await loadConfig()
    await change(config, 'dark')
    next = { status: 409, body: { error: 'something else' } }
    await change(config, 'light')

    expect(posts()).toHaveLength(2)
    expect(config.readOnlyError).toBeNull()
  })

  it('a refused save clears a stale syntax-error warning: the file parsed', async () => {
    let next = { status: 422, body: { error: 'syntax error at 1:2' } } as { status: number; body: unknown }
    stubPosts(() => next)
    const config = await loadConfig()
    await change(config, 'dark')
    expect(config.lastError).toBe('syntax error at 1:2')

    next = readOnly
    await change(config, 'light')
    expect(config.lastError).toBeNull()
    expect(config.readOnlyError).toBe(readOnly.body.error)
  })

  it('a save that goes through clears the notice', async () => {
    let next = readOnly as { status: number; body: unknown }
    stubPosts(() => next)
    const config = await loadConfig()
    await change(config, 'dark')
    expect(config.readOnlyError).not.toBeNull()

    next = { status: 200, body: {} }
    await change(config, 'light')
    expect(config.readOnlyError).toBeNull()
  })
})
