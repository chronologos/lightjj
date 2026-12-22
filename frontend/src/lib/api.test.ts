import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { api, isCached, getCached, onStale, onStaleWC, onPollFail, onTabsChanged, onRestartRefused, wireAutoRefresh, multiRevset, prefetchRevision, setActiveTab, listTabs, MAX_CACHE_SIZE, _testInternals, effectiveId, idRevset, pinRevision, imageBaseRevision, prLabel, guardEffectiveIdCollisions, commitIdOperandsExpect, idOperandsExpect, commitsExpect, targetExpect, type LogEntry, type DiffTarget } from './api'

// Mock fetch globally
const mockFetch = vi.fn()
vi.stubGlobal('fetch', mockFetch)

function mockResponse(data: unknown, opId: string | null = 'op1', ok = true, status = 200) {
  const headers = new Map<string, string>()
  if (opId) headers.set('X-JJ-Op-Id', opId)
  return {
    ok,
    status,
    headers: { get: (k: string) => headers.get(k) ?? null },
    json: () => Promise.resolve(data),
  }
}

beforeEach(() => {
  mockFetch.mockReset()
  _testInternals.lastOpId = null
  _testInternals.cache.clear()
  _testInternals.pending.clear() // a test that leaves a request hanging must not be joined by the next
  _testInternals.staleCallbacks.clear()
  _testInternals.refreshQueued = false
  _testInternals.resetSessionCaches()
  _testInternals.basePath = '/tab/0'
})

describe('tab routing', () => {
  it('/api/* URLs get basePath prefix; others do not', async () => {
    mockFetch.mockResolvedValue(mockResponse({ diff: '' }))
    await api.diff('abc')
    expect(mockFetch).toHaveBeenCalledWith('/tab/0/api/diff?revision=abc', expect.anything())

    mockFetch.mockResolvedValue(mockResponse([]))
    await listTabs()
    // /tabs is host-level — no prefix
    expect(mockFetch).toHaveBeenLastCalledWith('/tabs', expect.anything())
  })

  it('setActiveTab changes prefix and clears per-repo memos but NOT commit_id cache', async () => {
    mockFetch.mockResolvedValue(mockResponse({ diff: 'tab0-diff' }))
    await api.diff('sha256abc')
    expect(_testInternals.cache.has('diff:sha256abc')).toBe(true)

    mockFetch.mockResolvedValue(mockResponse({ remotes: ['origin'], github_repo: '', forge: '', repo_url: '', repo_urls: {} }))
    await api.remotes()

    setActiveTab('1')

    // commit_id cache survives — SHA-256 is globally unique across repos
    expect(_testInternals.cache.has('diff:sha256abc')).toBe(true)
    // per-repo memo cleared
    mockFetch.mockResolvedValue(mockResponse({ remotes: ['upstream'], github_repo: '', forge: '', repo_url: '', repo_urls: {} }))
    const r = await api.remotes()
    expect(r.remotes).toEqual(['upstream']) // refetched, not the tab-0 memo
    expect(mockFetch).toHaveBeenLastCalledWith('/tab/1/api/remotes', expect.anything())
  })

  it('setActiveTab resets lastOpId so first response from new tab does not fire onStale', async () => {
    const cb = vi.fn()
    onStale(cb)
    _testInternals.lastOpId = 'tab0-op' // seeded by tab 0's last response

    setActiveTab('1')
    expect(_testInternals.lastOpId).toBeNull()

    // Tab 1's first response sets lastOpId but changed=false (was null)
    mockFetch.mockResolvedValue(mockResponse({ diff: '' }, 'tab1-op'))
    await api.diff('x')
    await Promise.resolve() // flush microtask
    expect(cb).not.toHaveBeenCalled()
    expect(_testInternals.lastOpId).toBe('tab1-op')
  })
})

describe('response cache', () => {
  it('caches diff response and returns from cache on second call', async () => {
    const diffData = { diff: '+added line' }
    mockFetch.mockResolvedValue(mockResponse(diffData, 'op1'))

    // First call: seeds lastOpId and fetches
    const result1 = await api.diff('abc')
    expect(result1).toEqual(diffData)
    expect(mockFetch).toHaveBeenCalledTimes(1)

    // Second call: should hit cache, no fetch
    const result2 = await api.diff('abc')
    expect(result2).toEqual(diffData)
    expect(mockFetch).toHaveBeenCalledTimes(1) // still 1
  })

  it('caches even when op-id is unknown — commit_id keying is independent of op-id', async () => {
    const diffData = { diff: '+line' }
    mockFetch.mockResolvedValue(mockResponse(diffData, null))

    await api.diff('abc')
    await api.diff('abc')
    // Second call hits cache — op-id is irrelevant to cache validity
    expect(mockFetch).toHaveBeenCalledTimes(1)
  })

  it('cache SURVIVES op-id change — commit_id is content-addressed', async () => {
    // This is the core behavioral change: jj new / jj abandon / jj undo
    // advance the op-id but leave existing commit_ids unchanged. Their
    // cached data is still valid and should still serve.
    const diffData = { diff: '+v1' }
    mockFetch.mockResolvedValueOnce(mockResponse(diffData, 'op1'))

    await api.diff('abc')
    expect(mockFetch).toHaveBeenCalledTimes(1)
    expect(_testInternals.cache.size).toBe(1)

    // Op-id advances (e.g. jj new). Cache is NOT cleared.
    mockFetch.mockResolvedValueOnce(mockResponse([], 'op2'))
    await api.log()
    expect(_testInternals.cache.size).toBe(1) // still cached!

    // Same commit_id → cache hit, no fetch
    const result = await api.diff('abc')
    expect(result).toEqual(diffData)
    expect(mockFetch).toHaveBeenCalledTimes(2) // only log fetched
  })

  it('caches files; evolog is NOT cached (op-dependent)', async () => {
    const filesData = [{ type: 'M', path: 'a.go', additions: 1, deletions: 0 }]
    const evologData = [{ commit_id: 'abc', time: 't', operation: 'snapshot', predecessor_ids: [] }]
    mockFetch
      .mockResolvedValueOnce(mockResponse(filesData, 'op1'))
      .mockResolvedValueOnce(mockResponse(evologData, 'op1'))
      .mockResolvedValueOnce(mockResponse(evologData, 'op1'))

    await api.files('abc')
    await api.evolog('abc')
    expect(mockFetch).toHaveBeenCalledTimes(2)

    // files cached, evolog uncached (it grows with each operation)
    await api.files('abc')
    await api.evolog('abc')
    expect(mockFetch).toHaveBeenCalledTimes(3) // evolog refetched
  })

  it('caches diff with different file arguments separately', async () => {
    const diff1 = { diff: '+file1' }
    const diff2 = { diff: '+file2' }
    mockFetch
      .mockResolvedValueOnce(mockResponse(diff1, 'op1'))
      .mockResolvedValueOnce(mockResponse(diff2, 'op1'))

    await api.diff('abc', 'file1.go')
    await api.diff('abc', 'file2.go')
    expect(mockFetch).toHaveBeenCalledTimes(2)

    // Both should be cached
    const r1 = await api.diff('abc', 'file1.go')
    const r2 = await api.diff('abc', 'file2.go')
    expect(r1).toEqual(diff1)
    expect(r2).toEqual(diff2)
    expect(mockFetch).toHaveBeenCalledTimes(2)
  })

  it('does not cache mutation (POST) requests', async () => {
    const result = { output: 'done' }
    // Seed the op-id first
    _testInternals.lastOpId = 'op1'
    mockFetch
      .mockResolvedValueOnce(mockResponse(result, 'op1'))
      .mockResolvedValueOnce(mockResponse(result, 'op1'))

    await api.abandon(['abc'])
    await api.abandon(['abc'])
    // POST requests always go through, no caching
    expect(mockFetch).toHaveBeenCalledTimes(2)
  })

  it('does not cache log requests', async () => {
    const logData: never[] = []
    mockFetch
      .mockResolvedValueOnce(mockResponse(logData, 'op1'))
      .mockResolvedValueOnce(mockResponse(logData, 'op1'))

    await api.log()
    await api.log()
    expect(mockFetch).toHaveBeenCalledTimes(2)
  })

  it('rebase passes source_mode and target_mode in request body', async () => {
    const result = { output: 'rebased' }
    mockFetch.mockResolvedValueOnce(mockResponse(result, 'op1'))

    await api.rebase(['abc'], 'def', '-s', '--insert-after')

    expect(mockFetch).toHaveBeenCalledTimes(1)
    const [, init] = mockFetch.mock.calls[0]
    const body = JSON.parse(init.body)
    expect(body.revisions).toEqual(['abc'])
    expect(body.destination).toBe('def')
    expect(body.source_mode).toBe('-s')
    expect(body.target_mode).toBe('--insert-after')
  })

  it('rebase works without optional mode params', async () => {
    const result = { output: 'rebased' }
    mockFetch.mockResolvedValueOnce(mockResponse(result, 'op1'))

    await api.rebase(['abc'], 'def')

    expect(mockFetch).toHaveBeenCalledTimes(1)
    const [, init] = mockFetch.mock.calls[0]
    const body = JSON.parse(init.body)
    expect(body.revisions).toEqual(['abc'])
    expect(body.destination).toBe('def')
    expect(body.source_mode).toBeUndefined()
    expect(body.target_mode).toBeUndefined()
  })

  it('bounds cache size with LRU eviction — evicts oldest, not all', async () => {
    const MAX = MAX_CACHE_SIZE
    mockFetch.mockImplementation(() => Promise.resolve(mockResponse({ diff: '+x' }, 'op1')))

    // Fill to MAX
    for (let i = 0; i < MAX; i++) {
      await api.diff(`rev${i}`)
    }
    expect(_testInternals.cache.size).toBe(MAX)

    // One more insert evicts ONLY the oldest — verify survivors to distinguish
    // "evict one" from "clear all + reinsert" (which would also pass .size === MAX)
    await api.diff('revNew')
    expect(_testInternals.cache.size).toBe(MAX)
    expect(_testInternals.cache.has('diff:rev0')).toBe(false) // evicted
    expect(_testInternals.cache.has('diff:rev1')).toBe(true)  // survivor
    expect(_testInternals.cache.has(`diff:rev${MAX - 1}`)).toBe(true) // survivor
    expect(_testInternals.cache.has('diff:revNew')).toBe(true)
  })

  it('a second request for what is already being fetched joins it', async () => {
    // Navigating onto a revision that is being prefetched.
    const res: Array<() => void> = []
    mockFetch.mockImplementation(() => new Promise(r => res.push(() => r(mockResponse({ diff: '+x' }, 'op1')))))
    const [a1, a2, b] = [api.diff('a'), api.diff('a'), api.diff('b')]
    expect(mockFetch).toHaveBeenCalledTimes(2)
    res.forEach(r => r())
    expect(await a2).toBe(await a1)
    await b
    expect([..._testInternals.cache.keys()]).toEqual(['diff:a', 'diff:b'])
  })

  it('a failed request is not joined afterwards, nor one for another tab', async () => {
    mockFetch.mockRejectedValueOnce(new Error('down'))
    await expect(api.diff('a')).rejects.toThrow('down')
    mockFetch.mockImplementation(() => new Promise(() => {}))
    void api.diff('a')
    setActiveTab('7')
    void api.diff('a')
    expect(mockFetch.mock.calls.map(c => c[0])).toEqual(['/tab/0/api/diff?revision=a', '/tab/0/api/diff?revision=a', '/tab/7/api/diff?revision=a'])
    setActiveTab('0')
  })

  it('bumps accessed entries to end of eviction order (LRU)', async () => {
    const MAX = MAX_CACHE_SIZE
    mockFetch.mockImplementation(() => Promise.resolve(mockResponse({ diff: '+x' }, 'op1')))

    for (let i = 0; i < MAX; i++) {
      await api.diff(`rev${i}`)
    }
    // Access rev0 (cache hit — no fetch). This should bump it to end.
    await api.diff('rev0')
    expect(mockFetch).toHaveBeenCalledTimes(MAX) // no extra fetch

    // Next insert should evict rev1 (now oldest), not rev0
    await api.diff('revNew')
    expect(_testInternals.cache.has('diff:rev0')).toBe(true)  // bumped, survived
    expect(_testInternals.cache.has('diff:rev1')).toBe(false) // now oldest, evicted
  })

  it('stores entries under bare cacheId (no opId suffix)', async () => {
    const diffData = { diff: '+x' }
    mockFetch.mockResolvedValueOnce(mockResponse(diffData, 'op1'))
    await api.diff('abc')

    expect([..._testInternals.cache.keys()]).toEqual(['diff:abc'])
  })
})

describe('onStale', () => {
  it('fires callback when op-id changes', async () => {
    const cb = vi.fn()
    onStale(cb)

    // Seed op-id
    mockFetch.mockResolvedValueOnce(mockResponse([], 'op1'))
    await api.log()
    expect(cb).not.toHaveBeenCalled()

    // Op-id changes → callback should fire via microtask
    mockFetch.mockResolvedValueOnce(mockResponse([], 'op2'))
    await api.log()
    await Promise.resolve() // drain microtask queue
    expect(cb).toHaveBeenCalledTimes(1)
  })

  it('does not fire callback when op-id stays the same', async () => {
    const cb = vi.fn()
    onStale(cb)

    mockFetch.mockResolvedValue(mockResponse([], 'op1'))
    await api.log()
    await api.log()
    await Promise.resolve()
    expect(cb).not.toHaveBeenCalled()
  })

  it('supports multiple callbacks', async () => {
    const cb1 = vi.fn()
    const cb2 = vi.fn()
    onStale(cb1)
    onStale(cb2)

    mockFetch.mockResolvedValueOnce(mockResponse([], 'op1'))
    await api.log()
    mockFetch.mockResolvedValueOnce(mockResponse([], 'op2'))
    await api.log()
    await Promise.resolve()

    expect(cb1).toHaveBeenCalledTimes(1)
    expect(cb2).toHaveBeenCalledTimes(1)
  })

  it('returns unsubscribe function', async () => {
    const cb = vi.fn()
    const unsub = onStale(cb)

    mockFetch.mockResolvedValueOnce(mockResponse([], 'op1'))
    await api.log()

    unsub() // unsubscribe before op-id change

    mockFetch.mockResolvedValueOnce(mockResponse([], 'op2'))
    await api.log()
    await Promise.resolve()
    expect(cb).not.toHaveBeenCalled()
  })

  it('passes the new op-id to callbacks (consumers derive staleness from it)', async () => {
    const cb = vi.fn()
    onStale(cb)

    mockFetch.mockResolvedValueOnce(mockResponse([], 'op1'))
    await api.log()
    mockFetch.mockResolvedValueOnce(mockResponse([], 'op2'))
    await api.log()
    await Promise.resolve()

    expect(cb).toHaveBeenCalledWith('op2')
  })

  it('coalesced burst delivers the LATEST op-id, once', async () => {
    // Two op-id changes land in the same tick → one microtask-deferred
    // delivery carrying the newest value. A consumer that derives staleness
    // (rendered vs current) only needs the latest.
    const cb = vi.fn()
    onStale(cb)
    _testInternals.lastOpId = 'op1'

    mockFetch.mockResolvedValueOnce(mockResponse([], 'op2'))
    mockFetch.mockResolvedValueOnce(mockResponse([], 'op3'))
    await Promise.all([api.log(), api.log()])
    await Promise.resolve()

    expect(_testInternals.lastOpId).toBe('op3')
    expect(cb).toHaveBeenCalledTimes(1)
    expect(cb).toHaveBeenCalledWith('op3')
  })

  it('op-id change drops the aliases/remotes session memos so the next call refetches', async () => {
    // Memoize remotes under op1.
    mockFetch.mockResolvedValueOnce(mockResponse({ remotes: ['origin'], github_repo: '', forge: '', repo_url: '', repo_urls: {} }, 'op1'))
    await api.remotes()
    await api.remotes() // memo hit
    expect(mockFetch).toHaveBeenCalledTimes(1)

    // Op-id advances (external mutation observed via any response).
    mockFetch.mockResolvedValueOnce(mockResponse([], 'op2'))
    await api.log()

    // Memo was dropped → refetch picks up the externally-added remote.
    mockFetch.mockResolvedValueOnce(mockResponse({ remotes: ['origin', 'upstream'], github_repo: 'a/b' }, 'op2'))
    const r = await api.remotes()
    expect(r.remotes).toEqual(['origin', 'upstream'])
    expect(mockFetch).toHaveBeenCalledTimes(3)
  })

  it('op-id change does NOT drop the info memo ', async () => {
    mockFetch.mockResolvedValueOnce(mockResponse({ repo_path: '/r', ssh_mode: false }, 'op1'))
    await api.info()

    mockFetch.mockResolvedValueOnce(mockResponse([], 'op2'))
    await api.log()

    // Memo hit — no refetch.
    await api.info()
    expect(mockFetch).toHaveBeenCalledTimes(2)
  })
})

describe('isCached', () => {
  it('returns false when nothing cached', () => {
    expect(isCached('abc')).toBe(false)
  })

  it('returns true when diff + files + desc are all cached', () => {
    _testInternals.cache.set('diff:abc', { diff: '+x' })
    _testInternals.cache.set('files:abc', [])
    _testInternals.cache.set('desc:abc', { description: 'msg' })
    expect(isCached('abc')).toBe(true)
  })

  it('returns false when description is missing', () => {
    // Regression guard: isCached() must check all three — a partial hit
    // defeats the debounce by firing the missing fetch on every keypress.
    _testInternals.cache.set('diff:abc', { diff: '+x' })
    _testInternals.cache.set('files:abc', [])
    expect(isCached('abc')).toBe(false)
  })

  it('returns false when only diff is cached', () => {
    _testInternals.cache.set('diff:abc', { diff: '+x' })
    expect(isCached('abc')).toBe(false)
  })

  it('is independent of lastOpId — works before op-id is established', () => {
    // lastOpId is null at startup, but cache can still serve.
    expect(_testInternals.lastOpId).toBeNull()
    _testInternals.cache.set('diff:abc', { diff: '+x' })
    _testInternals.cache.set('files:abc', [])
    _testInternals.cache.set('desc:abc', { description: 'msg' })
    expect(isCached('abc')).toBe(true)
  })
})

describe('getCached', () => {
  it('returns null when nothing cached', () => {
    expect(getCached('abc')).toBeNull()
  })

  it('returns null when only partially cached', () => {
    _testInternals.cache.set('diff:abc', { diff: '+x' })
    _testInternals.cache.set('files:abc', [{ type: 'M', path: 'a.ts' }])
    expect(getCached('abc')).toBeNull()
  })

  it('returns unwrapped values when fully cached', () => {
    _testInternals.cache.set('diff:abc', { diff: '+x' })
    _testInternals.cache.set('files:abc', [{ type: 'M', path: 'a.ts' }])
    _testInternals.cache.set('desc:abc', { description: 'msg' })
    const result = getCached('abc')
    expect(result).toEqual({
      diff: '+x',
      files: [{ type: 'M', path: 'a.ts' }],
      description: 'msg',
    })
  })
})

describe('squash request body', () => {
  it('sends correct body shape with all options', async () => {
    const result = { output: 'squashed' }
    _testInternals.lastOpId = 'op1'
    mockFetch.mockResolvedValueOnce(mockResponse(result, 'op1'))

    await api.squash(['src1', 'src2'], 'dest1', {
      files: ['a.go', 'b.go'],
      keepEmptied: true,
      descriptionMode: 'combine',
    })

    expect(mockFetch).toHaveBeenCalledTimes(1)
    const [, init] = mockFetch.mock.calls[0]
    const body = JSON.parse(init.body)
    expect(body.revisions).toEqual(['src1', 'src2'])
    expect(body.destination).toBe('dest1')
    expect(body.files).toEqual(['a.go', 'b.go'])
    expect(body.keep_emptied).toBe(true)
    expect(body.description_mode).toBe('combine')
  })

  it('omits undefined fields from request body', async () => {
    const result = { output: 'squashed' }
    _testInternals.lastOpId = 'op1'
    mockFetch.mockResolvedValueOnce(mockResponse(result, 'op1'))

    await api.squash(['src1'], 'dest1')

    const [, init] = mockFetch.mock.calls[0]
    const body = JSON.parse(init.body)
    expect(body.revisions).toEqual(['src1'])
    expect(body.destination).toBe('dest1')
    expect(body.files).toBeUndefined()
    expect(body.keep_emptied).toBeUndefined()
    expect(body.description_mode).toBeUndefined()
  })
})

describe('updateStaleWorkspace request body', () => {
  it('POSTs the workspace name to /api/workspace/update-stale-other', async () => {
    _testInternals.lastOpId = 'op1'
    mockFetch.mockResolvedValueOnce(mockResponse({ output: '' }, 'op1'))

    await api.updateStaleWorkspace('feat')

    const [url, init] = mockFetch.mock.calls[0]
    expect(String(url)).toContain('/api/workspace/update-stale-other')
    expect(init.method).toBe('POST')
    expect(JSON.parse(init.body).name).toBe('feat')
  })
})

describe('diff with context param', () => {
  it('URL includes context parameter', async () => {
    const diffData = { diff: '+ctx' }
    mockFetch.mockResolvedValueOnce(mockResponse(diffData, 'op1'))

    await api.diff('abc', undefined, 5)

    const [url] = mockFetch.mock.calls[0]
    expect(url).toContain('context=5')
  })

  it('cache key includes context', async () => {
    const diffData = { diff: '+ctx3' }
    mockFetch
      .mockResolvedValueOnce(mockResponse(diffData, 'op1'))
      .mockResolvedValueOnce(mockResponse({ diff: '+ctx10' }, 'op1'))

    await api.diff('abc', undefined, 3)
    await api.diff('abc', undefined, 10)

    // Both should fetch — different context values = different cache keys
    expect(mockFetch).toHaveBeenCalledTimes(2)
  })
})

describe('fileShow', () => {
  it('fetches file content with revision and path params', async () => {
    const result = { content: 'file contents here' }
    mockFetch.mockResolvedValueOnce(mockResponse(result, 'op1'))

    const resp = await api.fileShow('abc', 'src/main.go')

    expect(resp).toEqual(result)
    expect(mockFetch).toHaveBeenCalledTimes(1)
    const [url] = mockFetch.mock.calls[0]
    expect(url).toContain('/api/file-show')
    expect(url).toContain('revision=abc')
    expect(url).toContain('path=src%2Fmain.go')
  })

  it('caches by commit_id+path (content invariant for a given commit)', async () => {
    const result = { content: 'file contents' }
    mockFetch.mockResolvedValueOnce(mockResponse(result, 'op1'))

    await api.fileShow('abc', 'src/main.go')
    await api.fileShow('abc', 'src/main.go')

    expect(mockFetch).toHaveBeenCalledTimes(1)  // second is cache hit
  })
})

describe('mutation op-id + cache invariant', () => {
  it('op-id change fires stale callback but does NOT clear commit_id-keyed cache', async () => {
    // commit_id is a content hash — entries keyed by it are valid regardless
    // of op-id. Only the stale callback (→ loadLog) should fire.
    _testInternals.lastOpId = 'op1'
    _testInternals.cache.set('diff:abc', { diff: '+cached' })

    const staleCb = vi.fn()
    onStale(staleCb)

    mockFetch.mockResolvedValueOnce(mockResponse({ output: 'done' }, 'op2'))
    await api.describe('abc', 'new desc')
    await Promise.resolve()

    expect(_testInternals.cache.size).toBe(1)
    expect(_testInternals.cache.get('diff:abc')).toEqual({ diff: '+cached' })
    expect(staleCb).toHaveBeenCalledTimes(1)
  })
})

describe('error handling', () => {
  it('throws error with server error message on non-ok response', async () => {
    mockFetch.mockResolvedValueOnce(mockResponse({ error: 'jj failed' }, 'op1', false, 500))
    await expect(api.log()).rejects.toThrow('jj failed')
  })

  it('throws fallback error when no error field in response', async () => {
    mockFetch.mockResolvedValueOnce(mockResponse({}, 'op1', false, 400))
    await expect(api.log()).rejects.toThrow('HTTP 400')
  })

  it('tracks op-id even on error responses', async () => {
    mockFetch.mockResolvedValueOnce(mockResponse([], 'op1'))
    await api.log()

    // Error response with a new op-id
    mockFetch.mockResolvedValueOnce(mockResponse({ error: 'fail' }, 'op2', false, 500))
    await api.log().catch(() => {}) // swallow the error
    expect(_testInternals.lastOpId).toBe('op2')
  })
})

describe('timeout', () => {
  it('GET request that takes too long throws Request timed out', async () => {
    vi.useFakeTimers()
    try {
      // Mock fetch that checks signal.aborted synchronously (like real fetch does)
      mockFetch.mockImplementation((_url: string, init?: RequestInit) => {
        return new Promise((resolve, reject) => {
          // Poll signal state -- in real browsers, fetch rejects immediately on abort
          const check = () => {
            if (init?.signal?.aborted) {
              reject(new DOMException('The operation was aborted', 'AbortError'))
            }
          }
          init?.signal?.addEventListener('abort', check)
        })
      })

      // Attach the rejection handler immediately so it's never "unhandled"
      const promise = api.log().catch((e: Error) => e)
      // Advance past the READ_TIMEOUT_MS (30s)
      await vi.advanceTimersByTimeAsync(31_000)

      const error = await promise
      expect(error).toBeInstanceOf(Error)
      expect((error as Error).message).toBe('Request timed out')
    } finally {
      vi.useRealTimers()
    }
  })

  it('POST mutation times out at 60s (not 30s)', async () => {
    vi.useFakeTimers()
    try {
      mockFetch.mockImplementation((_url: string, init?: RequestInit) => {
        return new Promise((_, reject) => {
          init?.signal?.addEventListener('abort', () => {
            reject(new DOMException('The operation was aborted', 'AbortError'))
          })
        })
      })

      const promise = api.abandon(['abc']).catch((e: Error) => e)
      // 31s: past READ_TIMEOUT but under MUTATION_TIMEOUT. Without this
      // mid-point liveness check, the test would pass even if POST timed out
      // at 1s — the final await would just see an already-resolved promise.
      await vi.advanceTimersByTimeAsync(31_000)
      const midpoint = await Promise.race([promise, Promise.resolve('pending')])
      expect(midpoint).toBe('pending')
      // Advance past 60s → abort fires.
      await vi.advanceTimersByTimeAsync(30_000)

      const error = await promise
      expect(error).toBeInstanceOf(Error)
      // POST timeout gets the "may have completed" suffix — SSH stall on
      // response delivery doesn't mean the jj command failed.
      expect((error as Error).message).toContain('may have completed')
      expect(error).toMatchObject({ code: 'answer_cut', status: 408 })
    } finally {
      vi.useRealTimers()
    }
  })
})

// A write whose answer never came, or came cut short. The page can't know
// whether it ran, unless the write can be sent once more.
describe('a write without an answer', () => {
  const lost = () => Promise.reject(new TypeError('Failed to fetch'))
  const cut = () => Promise.resolve(new Response('{"outp', { status: 200 }))
  const LOST = { code: 'answer_cut', status: 0, message: 'The connection was lost before an answer came — the operation may have completed (check the log)' }

  it("a lost connection says what is known, not the browser's text", async () => {
    mockFetch.mockImplementationOnce(lost)
    await expect(api.abandon(['abc'])).rejects.toMatchObject(LOST)
    expect(mockFetch).toHaveBeenCalledTimes(1)
  })

  it('a read keeps its own error: nothing was changed', async () => {
    mockFetch.mockImplementationOnce(lost)
    await expect(api.log('all()')).rejects.toThrow('Failed to fetch')
  })

  const save = () => api.fileWrite('a.txt', 'text', { expectChangeId: 'z1', baseCommitId: 'c1' })
  const describeIt = () => api.describe('z1', 'text', 'c1')
  const twice = [
    ['a file save, cut short', save, cut], ['a file save, lost', save, lost],
    ['a describe, cut short', describeIt, cut], ['a describe, lost', describeIt, lost],
  ] as const

  it.each(twice)('%s: sent once more, and that answer counts', async (_name, send, first) => {
    mockFetch.mockImplementationOnce(first)
    mockFetch.mockResolvedValueOnce(mockResponse({ output: '', commit_id: 'c2' }))
    expect(await send()).toEqual({ output: '', commit_id: 'c2' })
    expect(mockFetch).toHaveBeenCalledTimes(2)
    expect(mockFetch.mock.calls[1][0]).toBe(mockFetch.mock.calls[0][0])
    expect(mockFetch.mock.calls[1][1].body).toBe(mockFetch.mock.calls[0][1].body)
  })

  it.each(twice)('%s, twice: not known', async (_name, send, first) => {
    mockFetch.mockImplementation(first)
    await expect(send()).rejects.toMatchObject({ code: 'answer_cut' })
    expect(mockFetch).toHaveBeenCalledTimes(2)
  })

  // The first may have been saved before what the second is refused for: a file
  // changed outside since, `@` moved, lightjj restarted.
  it.each(twice.flatMap(([name, send, first]) => (['content_changed', 'wc_moved', 'server_restarted', undefined] as const)
    .map(code => [name, code, send, first] as const)))('%s, then refused (%s): not known, and nothing says that it did not run', async (_name, code, send, first) => {
    const refused = vi.fn()
    const off = onRestartRefused(refused)
    try {
      mockFetch.mockImplementationOnce(first)
      mockFetch.mockResolvedValueOnce(new Response(JSON.stringify({ error: 'refused', code }), { status: 409 }))
      await expect(send()).rejects.toMatchObject({ code: 'answer_cut', message: expect.stringContaining('may have completed') })
      expect(mockFetch).toHaveBeenCalledTimes(2)
      expect(refused).not.toHaveBeenCalled()
    } finally { off() }
  })

  it('goes to the same tab the second time, whatever tab is shown by then', async () => {
    mockFetch.mockImplementationOnce(() => { setActiveTab('7'); return lost() })
    mockFetch.mockResolvedValueOnce(mockResponse({ output: '' }))
    try {
      await save()
      expect(mockFetch.mock.calls.map(c => c[0])).toEqual(Array(2).fill('/tab/0/api/file-write'))
    } finally { setActiveTab('0') }
  })

  it('a refusal is an answer: not sent again', async () => {
    mockFetch.mockResolvedValue(new Response('{"error":"changed","code":"content_changed"}', { status: 409 }))
    await expect(save()).rejects.toMatchObject({ code: 'content_changed' })
    expect(mockFetch).toHaveBeenCalledTimes(1)
  })

  // Sent again, these could write over what came in between, or act twice.
  it.each<[string, () => Promise<unknown>]>([
    ['an overwrite (no base)', () => api.fileWrite('a.txt', 'text', { expectChangeId: 'z1' })],
    ['a describe with no base', () => api.describe('z1', 'text')],
    ['a describe bound to a commit it rewrites', () => api.describe('c1', 'text', 'c1', { c1: 'c1' })],
    ['new', () => api.newRevision(['z1'])],
    ['undo', () => api.undo()],
  ])('%s is sent once', async (_name, send) => {
    mockFetch.mockImplementation(lost)
    await expect(send()).rejects.toMatchObject({ code: 'answer_cut' })
    expect(mockFetch).toHaveBeenCalledTimes(1)
  })
})

describe('prefetchRevision', () => {
  it('warms all three keys; navigation then hits the cache', async () => {
    mockFetch.mockImplementation((url: string) => Promise.resolve(mockResponse(
      url.includes('/api/diff') ? { diff: 'd' } : { files: [], description: 'msg' }, 'op1')))
    prefetchRevision('abc')
    await new Promise(r => setTimeout(r, 0))
    expect(mockFetch.mock.calls.map(c => (c[0] as string).replace(/.*\/api/, '/api'))).toEqual([
      '/api/diff?revision=abc', '/api/revision-meta?revision=abc&immutable=1'])
    expect(getCached('abc')).toEqual({ diff: 'd', files: [], description: 'msg' })
  })

  it('skips fetch when already cached', () => {
    _testInternals.cache.set('diff:abc', { diff: '' })
    _testInternals.cache.set('files:abc', [])
    _testInternals.cache.set('desc:abc', { description: '' })
    prefetchRevision('abc')
    expect(mockFetch).not.toHaveBeenCalled()
  })

  it('swallows fetch errors silently', async () => {
    mockFetch.mockRejectedValue(new Error('network'))
    // Should not throw
    prefetchRevision('abc')
    await new Promise(r => setTimeout(r, 0)) // let rejections settle
    expect(mockFetch).toHaveBeenCalledTimes(2)
  })
})

describe('session-cached endpoints', () => {
  it('caches remotes() — second call does not fetch', async () => {
    mockFetch.mockResolvedValue(mockResponse({ remotes: ['origin', 'upstream'], github_repo: '', forge: '', repo_url: '', repo_urls: {} }))
    const r1 = await api.remotes()
    const r2 = await api.remotes()
    expect(r1.remotes).toEqual(['origin', 'upstream'])
    expect(r2).toBe(r1) // same promise resolution
    expect(mockFetch).toHaveBeenCalledTimes(1)
  })

  it('retries remotes() after failure', async () => {
    mockFetch.mockRejectedValueOnce(new Error('fail'))
    await expect(api.remotes()).rejects.toThrow('fail')
    mockFetch.mockResolvedValueOnce(mockResponse({ remotes: ['origin'], github_repo: '', forge: '', repo_url: '', repo_urls: {} }))
    const r = await api.remotes()
    expect(r.remotes).toEqual(['origin'])
    expect(mockFetch).toHaveBeenCalledTimes(2)
  })
})

describe('idRevset', () => {
  // A bare id is a symbol, and jj resolves tags and bookmarks before ids, so a
  // tag named like the id would stand in for it inside a composed revset.
  it.each([
    ['kxyzwvutsrqp', 'change_id(kxyzwvutsrqp)'],                 // change id: k–z
    ['0123456789ab', 'commit_id(0123456789ab)'],                 // commit id: hex
    ['wqnwkozp', 'change_id(wqnwkozp)'],                         // short prefixes too
    ['@', '@'], ['main', 'main'], ['trunk()', 'trunk()'], ['x-', 'x-'], ['', ''],
  ])('%s → %s', (id, want) => {
    expect(idRevset(id)).toBe(want)
  })
})

describe('pinRevision', () => {
  // Mirrors jj.PinRevision (revision_test.go): only 12+ id characters.
  it.each([
    ['kxyzwvutsrqp', 'exactly(change_id(kxyzwvutsrqp), 1)'],
    ['0123456789ab', 'exactly(commit_id(0123456789ab), 1)'],
    ['work', 'work'], ['cafe', 'cafe'], ['kxyzwvutsrq', 'kxyzwvutsrq'],
    ['@', '@'], ['main', 'main'], ['"0123456789ab"', '"0123456789ab"'], ['abcdefghijkl', 'abcdefghijkl'],
  ])('%s → %s', (rev, want) => {
    expect(pinRevision(rev)).toBe(want)
  })
})

describe('imageBaseRevision', () => {
  // Every id written into the revset is resolved as an id: a tag named like
  // it must not supply the "before" image.
  const single = (over: Partial<Extract<DiffTarget, { kind: 'single' }>> = {}): DiffTarget =>
    ({ kind: 'single', commitId: '0123456789ab', changeId: 'kxyzwvutsrqp', isWorkingCopy: false, immutable: false, ...over })
  it('one checked revision: roots of that id, as an id', () => {
    expect(imageBaseRevision({ kind: 'multi', revset: multiRevset(['0123456789ab']), commitIds: ['0123456789ab'] }))
      .toEqual({ rev: 'roots(commit_id(0123456789ab))-' })
  })
  it('several checked: roots of the diffed range', () => {
    const ids = ['0123456789ab', 'abcdef012345']
    const x = 'commit_id(0123456789ab)|commit_id(abcdef012345)'
    expect(imageBaseRevision({ kind: 'multi', revset: multiRevset(ids), commitIds: ids }))
      .toEqual({ rev: `roots(roots(${x})-..heads(${x}))-` })
  })
  it('single: the one parent (sent bare; the backend pins it), else the child-keyed revset, else a note', () => {
    expect(imageBaseRevision(single({ parentIds: ['fedcba987654'] }))).toEqual({ rev: 'fedcba987654' })
    expect(imageBaseRevision(single())).toEqual({ rev: 'commit_id(0123456789ab)-' })
    expect(imageBaseRevision(single({ parentIds: ['a', 'b'] }))).toEqual({ note: 'merge commit — no single previous version' })
    expect(imageBaseRevision(single({ parentIds: [] }))).toEqual({})
    expect(imageBaseRevision(undefined)).toEqual({})
  })
})

describe('multiRevset', () => {
  it('returns bare ID for single revision (the single target\'s cache key)', () => {
    expect(multiRevset(['0123456789ab'])).toBe('0123456789ab')
  })
  it('several: from the roots\' parents to the heads — sorted for stable cache keys', () => {
    // Not connected(): a merge checked with one of its parents leaves the
    // other parent out of connected(), and jj refuses that diff ("Cannot
    // diff revsets with gaps in").
    const x = 'commit_id(012)|commit_id(abc)|commit_id(def)'
    expect(multiRevset(['abc', 'def', '012'])).toBe(`roots(${x})-..heads(${x})`)
    expect(multiRevset(['def', '012', 'abc'])).toBe(`roots(${x})-..heads(${x})`)
  })
  it('returns empty for empty input', () => {
    expect(multiRevset([])).toBe('')
  })
})

describe('guardEffectiveIdCollisions', () => {
  // Builds a LogEntry with a given change_id/commit_id and hidden/divergent flags.
  const entry = (change_id: string, commit_id: string, flags: Partial<{ hidden: boolean; divergent: boolean }> = {}): LogEntry => ({
    commit: {
      commit_id, change_id, parent_ids: [],
      change_prefix: 1, commit_prefix: 1,
      is_working_copy: false, hidden: flags.hidden ?? false, immutable: false,
      conflicted: false, divergent: flags.divergent ?? false, empty: false, mine: true,
    },
    description: '', graph_lines: [],
  })

  it('forces hidden on the later of two same-change_id non-divergent rows', () => {
    // The exact bug: two rows, same change_id, both divergent=false && hidden=false
    // → identical effectiveId() → duplicate Svelte each-keys → poisoned flush → frozen app.
    const rows = [entry('cid', 'new_commit'), entry('cid', 'old_commit')]
    const out = guardEffectiveIdCollisions(rows)

    // First row keeps the change_id; second is forced hidden → falls back to commit_id.
    expect(out[0].commit.hidden).toBe(false)
    expect(out[1].commit.hidden).toBe(true)

    // effectiveIds are now unique — no duplicate each-keys.
    const ids = out.map((r) => effectiveId(r.commit))
    expect(ids).toEqual(['cid', 'old_commit'])
    expect(new Set(ids).size).toBe(ids.length)
  })

  it('leaves already-distinct rows untouched', () => {
    const rows = [entry('c1', 'k1'), entry('c2', 'k2')]
    const out = guardEffectiveIdCollisions(rows)
    expect(out.map((r) => r.commit.hidden)).toEqual([false, false])
    expect(out.map((r) => effectiveId(r.commit))).toEqual(['c1', 'c2'])
  })

  it('does not re-flag divergent rows (they already fall back to commit_id)', () => {
    // Divergent rows share change_id but effectiveId already returns commit_id,
    // so there is no collision to guard against and hidden stays untouched.
    const rows = [entry('cid', 'k1', { divergent: true }), entry('cid', 'k2', { divergent: true })]
    const out = guardEffectiveIdCollisions(rows)
    expect(out.map((r) => r.commit.hidden)).toEqual([false, false])
    expect(new Set(out.map((r) => effectiveId(r.commit))).size).toBe(2)
  })

  it('api.log() applies the guard to the response', async () => {
    const rows = [entry('cid', 'new_commit'), entry('cid', 'old_commit')]
    mockFetch.mockResolvedValueOnce(mockResponse(rows))
    const out = await api.log()
    expect(new Set(out.map((r) => effectiveId(r.commit))).size).toBe(2)
    expect(out[1].commit.hidden).toBe(true)
  })
})

describe('request() empty-body handling', () => {
  // DELETE /api/annotations returns 200 with no body. Before the
  // Content-Length check, res.json() threw SyntaxError → annotations.remove
  // failed silently → store's `list = list.filter()` never ran → badge stuck.

  function emptyBodyResponse() {
    return {
      ok: true,
      status: 200,
      headers: {
        get: (k: string) => k === 'Content-Length' ? '0' : null,
      },
      json: () => Promise.reject(new SyntaxError('Unexpected end of JSON input')),
    }
  }

  it('annotations.remove resolves on 200 + empty body', async () => {
    mockFetch.mockResolvedValue(emptyBodyResponse())
    await expect(api.annotations.remove('abc', 'a1')).resolves.toBeUndefined()
    expect(mockFetch).toHaveBeenCalledWith(
      '/tab/0/api/annotations?changeId=abc&id=a1',
      expect.objectContaining({ method: 'DELETE' }),
    )
  })

  it('annotations.clear resolves on 200 + empty body', async () => {
    mockFetch.mockResolvedValue(emptyBodyResponse())
    await expect(api.annotations.clear('abc')).resolves.toBeUndefined()
  })

  it('falls back gracefully when Content-Length header missing', async () => {
    // Some middleware/proxies strip Content-Length. The .catch(() => undefined)
    // fallback should handle an empty body that lacks the header.
    mockFetch.mockResolvedValue({
      ok: true,
      status: 200,
      headers: { get: () => null },
      json: () => Promise.reject(new SyntaxError('Unexpected end of JSON input')),
    })
    await expect(api.annotations.remove('abc', 'a1')).resolves.toBeUndefined()
  })

  it.each<[string, () => unknown]>([
    ['cut short', () => ({ ...mockResponse(null), json: () => Promise.reject(new SyntaxError('Unterminated string in JSON')) })],
    ['empty', () => emptyBodyResponse()],
  ])('a read whose body is %s is an error, and the next call asks again', async (_, broken) => {
    mockFetch.mockResolvedValueOnce(broken())
    await expect(api.description('k1')).rejects.toThrow('cut short')
    mockFetch.mockResolvedValueOnce(mockResponse({ description: 'first\n\nbody\n' }))
    await expect(api.description('k1')).resolves.toEqual({ description: 'first\n\nbody\n' })
  })

  it('GET with real JSON body still parses normally', async () => {
    // Regression guard: the empty-body handling must not break valid JSON responses.
    mockFetch.mockResolvedValue(mockResponse([{ id: 'a1' }]))
    const result = await api.annotations.list('abc')
    expect(result).toEqual([{ id: 'a1' }])
  })
})

describe('namespaced annotation client (api.annotations.*)', () => {
  // api.annotations mirrors api.docComments: {list, save, remove, clear}.

  it('list() GETs by changeId', async () => {
    mockFetch.mockResolvedValue(mockResponse([{ id: 'a1' }]))
    const result = await api.annotations.list('abc')
    expect(result).toEqual([{ id: 'a1' }])
    expect(mockFetch).toHaveBeenCalledWith('/tab/0/api/annotations?changeId=abc', expect.anything())
  })

  it('save() POSTs the annotation', async () => {
    mockFetch.mockResolvedValue(mockResponse({ id: 'a1' }))
    await api.annotations.save({ id: 'a1' } as Parameters<typeof api.annotations.save>[0])
    expect(mockFetch).toHaveBeenCalledWith(
      '/tab/0/api/annotations',
      expect.objectContaining({ method: 'POST', body: JSON.stringify({ id: 'a1' }) }),
    )
  })

  it('remove()/clear() DELETE the changeId-scoped URLs', async () => {
    mockFetch.mockResolvedValue(mockResponse(null))
    await api.annotations.remove('abc', 'a1')
    expect(mockFetch).toHaveBeenLastCalledWith(
      '/tab/0/api/annotations?changeId=abc&id=a1',
      expect.objectContaining({ method: 'DELETE' }),
    )
    await api.annotations.clear('abc')
    expect(mockFetch).toHaveBeenLastCalledWith(
      '/tab/0/api/annotations?changeId=abc',
      expect.objectContaining({ method: 'DELETE' }),
    )
  })
})

describe('rangeCommitIds', () => {
  it('caches the ids alone, not the rows, whose bookmarks and flags can change', async () => {
    const rows = ['k2', 'k1'].map(commit_id => ({ commit: { commit_id, change_id: 'c' + commit_id }, description: 'd', bookmarks: [] }))
    mockFetch.mockResolvedValue(mockResponse(rows))
    expect(await api.rangeCommitIds('R')).toEqual(['k2', 'k1'])
    expect(_testInternals.cache.get('range:R')).toEqual(['k2', 'k1'])
    expect(await api.rangeCommitIds('R')).toEqual(['k2', 'k1'])
    expect(mockFetch).toHaveBeenCalledTimes(1)
  })
})

function cutShort() {
  const res = mockResponse(null)
  res.json = () => Promise.reject(new SyntaxError('Unterminated string in JSON'))
  return res
}

// Handed on as undefined, it broke the divergence panel's check without a word:
// copy numbers that had swapped stayed on the page with no warning.
describe('divergence', () => {
  it('a body cut short is an error, not an answer', async () => {
    mockFetch.mockResolvedValueOnce(cutShort())
    await expect(api.divergence()).rejects.toThrow('cut short')
  })

  it('no divergence is an answer', async () => {
    mockFetch.mockResolvedValueOnce(mockResponse([]))
    await expect(api.divergence()).resolves.toEqual([])
  })
})

describe('diffRange caching', () => {
  it('caches by commit_id pair', async () => {
    mockFetch.mockResolvedValue(mockResponse({ diff: 'd1' }))
    await api.diffRange('a', 'b')
    await api.diffRange('a', 'b')
    expect(mockFetch).toHaveBeenCalledTimes(1)
  })

  it('a body cut short is an error, and the next call asks again', async () => {
    mockFetch.mockResolvedValueOnce(cutShort())
    await expect(api.diffRange('a', 'b')).rejects.toThrow('cut short')
    mockFetch.mockResolvedValueOnce(mockResponse({ diff: 'd1' }))
    await expect(api.diffRange('a', 'b')).resolves.toEqual({ diff: 'd1' })
  })

  it('file order does not affect cache key', async () => {
    mockFetch.mockResolvedValue(mockResponse({ diff: 'd1' }))
    await api.diffRange('a', 'b', ['x.ts', 'y.ts'])
    await api.diffRange('a', 'b', ['y.ts', 'x.ts'])
    expect(mockFetch).toHaveBeenCalledTimes(1)
  })

  it('does not mutate caller files array', async () => {
    mockFetch.mockResolvedValue(mockResponse({ diff: 'd1' }))
    const files = ['b.ts', 'a.ts']
    await api.diffRange('x', 'y', files)
    expect(files).toEqual(['b.ts', 'a.ts']) // unsorted
  })
})

describe('machine-state endpoints (state.json)', () => {
  it('recentActions GETs the tab-scoped state route', async () => {
    mockFetch.mockResolvedValue(mockResponse({ 'bookmark-modal': { main: 1 } }))
    const result = await api.recentActions()
    expect(mockFetch).toHaveBeenCalledWith('/tab/0/api/state/recent-actions', expect.anything())
    expect(result).toEqual({ 'bookmark-modal': { main: 1 } })
  })

  it('saveRecentActions POSTs the full map as JSON', async () => {
    mockFetch.mockResolvedValue(mockResponse({}))
    await api.saveRecentActions({ ns: { key: 42 } })
    const [url, init] = mockFetch.mock.calls[0] as [string, RequestInit]
    expect(url).toBe('/tab/0/api/state/recent-actions')
    expect(init.method).toBe('POST')
    expect(JSON.parse(init.body as string)).toEqual({ ns: { key: 42 } })
  })
})

describe('event stream', () => {
  class FakeES extends EventTarget {
    static CLOSED = 2
    static last: FakeES
    readyState = 1
    constructor(public url: string) { super(); FakeES.last = this }
    close() { this.readyState = 2 }
    emit(type: string, data: unknown) { this.dispatchEvent(new MessageEvent(type, { data: typeof data === 'string' ? data : JSON.stringify(data) })) }
  }
  const st = (over: object = {}) => ({ op_id: 'op1', stale: false, poll_error: '', ...over })
  let stop: () => void
  const ops: string[] = [], stale: boolean[] = [], poll: (string | null)[] = []
  let unsub: (() => void)[]
  beforeEach(() => {
    vi.stubGlobal('EventSource', FakeES)
    ops.length = stale.length = poll.length = 0
    unsub = [onStale(o => ops.push(o)), onStaleWC(s => stale.push(s)), onPollFail(e => poll.push(e))]
    stop = wireAutoRefresh()
  })
  afterEach(() => { stop(); unsub.forEach(f => f()); vi.unstubAllGlobals(); vi.stubGlobal('fetch', mockFetch) })

  it('first state reports everything; later ones only what changed', async () => {
    FakeES.last.emit('state', st())
    expect([stale, poll]).toEqual([[false], [null]])
    FakeES.last.emit('state', st({ op_id: 'op2' }))
    await Promise.resolve()
    expect(ops).toEqual(['op2'])
    expect([stale, poll]).toEqual([[false], [null]]) // an op is not a health change
    FakeES.last.emit('state', st({ op_id: 'op2', stale: true, poll_error: 'locked' }))
    FakeES.last.emit('state', st({ op_id: 'op2', stale: true, poll_error: 'locked' }))
    expect([stale, poll]).toEqual([[false, true], [null, 'locked']])
    FakeES.last.emit('state', st({ op_id: 'op2' }))
    expect([stale, poll]).toEqual([[false, true, false], [null, 'locked', null]])
  })

  it('a tab-list revision is reported when it changes, not on every connection', async () => {
    const changed = vi.fn()
    unsub.push(onTabsChanged(changed))
    FakeES.last.emit('state', st({ tabs_rev: 7 }))
    FakeES.last.emit('state', st({ tabs_rev: 7, op_id: 'op2' }))
    expect(changed).toHaveBeenCalledTimes(1)
    stop()
    stop = wireAutoRefresh() // another tab's stream: same manager, same number
    FakeES.last.emit('state', st({ tabs_rev: 7 }))
    expect(changed).toHaveBeenCalledTimes(1)
    FakeES.last.emit('state', st({ tabs_rev: 8 }))
    FakeES.last.emit('state', st()) // older server
    expect(changed).toHaveBeenCalledTimes(2)
  })

  // A restarted lightjj numbers its tabs afresh: the tab this stream was for can
  // be gone (404), and then no state event says that the tab list changed.
  it('a refused reconnect reports that the tab list may have changed', async () => {
    vi.useFakeTimers()
    try {
      const changed = vi.fn()
      unsub.push(onTabsChanged(changed))
      FakeES.last.emit('state', st())
      const first = FakeES.last
      first.close() // the restart cut the stream after it had served events
      first.dispatchEvent(new Event('error'))
      expect(changed).not.toHaveBeenCalled()
      await vi.advanceTimersByTimeAsync(1100)
      const second = FakeES.last
      expect(second).not.toBe(first)
      second.close() // the new server refuses this tab id
      second.dispatchEvent(new Event('error'))
      expect(changed).toHaveBeenCalledTimes(1)
    } finally { vi.useRealTimers() }
  })

  it('a request refused with 404 for its tab reports that the tab list may have changed', async () => {
    const changed = vi.fn()
    unsub.push(onTabsChanged(changed))
    mockFetch.mockResolvedValueOnce(new Response('404 page not found', { status: 404 }))
    await expect(api.oplog(5)).rejects.toThrow()
    expect(changed).toHaveBeenCalledTimes(1)
  })

  it('a reconnect reports everything again, so nothing missed while away sticks', async () => {
    vi.useFakeTimers()
    try {
      FakeES.last.emit('state', st({ stale: true }))
      const first = FakeES.last
      first.close()
      first.dispatchEvent(new Event('error'))
      await vi.advanceTimersByTimeAsync(1100)
      expect(FakeES.last).not.toBe(first)
      FakeES.last.emit('state', st())
      expect(stale).toEqual([true, false])
    } finally { vi.useRealTimers() }
  })

  it('malformed state is ignored', () => {
    FakeES.last.emit('state', '{nope')
    expect([stale, poll]).toEqual([[], []])
  })
})

describe('prLabel', () => {
  const pr = { bookmark: 'b', url: '', number: 12, is_draft: false, mine: true } as const
  it('names requests the way their forge does', () => {
    expect(prLabel({ ...pr, forge: 'github' })).toBe('PR #12')
    expect(prLabel({ ...pr, forge: 'gitlab' })).toBe('MR !12')
    expect(prLabel({ ...pr, forge: 'gitlab', is_draft: true, mine: false, author: 'bob' })).toBe('Draft MR !12 by bob')
    expect(prLabel({ ...pr, forge: 'github', stale: true })).toBe('PR #12 (may be out of date)')
  })
})

describe('commitIdOperandsExpect', () => {
  const commit = (over: Partial<LogEntry['commit']>): LogEntry['commit'] => ({
    change_id: 'cx', commit_id: 'kx', change_prefix: 1, commit_prefix: 1, is_working_copy: false,
    hidden: false, immutable: false, conflicted: false, divergent: false, empty: false, mine: true, ...over,
  })
  it('binds visible divergent rows, which go by commit_id, and nothing else', () => {
    expect(commitIdOperandsExpect([
      commit({ change_id: 'ca', commit_id: 'ka' }), // by change_id: resolves to its current version
      commit({ change_id: 'cb', commit_id: 'kb1', divergent: true }),
      commit({ change_id: 'cb', commit_id: 'kb2', divergent: true, hidden: true }), // can't change; server refuses hidden
      commit({ change_id: 'cc', commit_id: 'kc', hidden: true }),
    ])).toEqual({ kb1: 'kb1' })
  })
})

describe('idOperandsExpect', () => {
  const row = (over: Partial<LogEntry['commit']>): LogEntry => ({
    commit: {
      change_id: 'kx', commit_id: '0x', change_prefix: 1, commit_prefix: 1, is_working_copy: false,
      hidden: false, immutable: false, conflicted: false, divergent: false, empty: false, mine: true, ...over,
    },
    description: '', graph_lines: [],
  } as unknown as LogEntry)
  const rows = [
    row({ change_id: 'kaaa', commit_id: '1aaa' }),
    row({ change_id: 'kbbb', commit_id: '2bbb', divergent: true }),
    row({ change_id: 'kbbb', commit_id: '3bbb', divergent: true, hidden: true }),
  ]
  it("binds each operand by its row: a divergent one by commit, a change_id or hidden one not at all", () => {
    expect(idOperandsExpect(rows, ['kaaa', '2bbb', '3bbb'])).toEqual({ '2bbb': '2bbb' })
  })
  it('expects an operand shaped like a commit id that names no row as it is; a change_id not', () => {
    expect(idOperandsExpect(rows, ['4ccc', 'kzzz'])).toEqual({ '4ccc': '4ccc' })
  })
  // The server compares jj's 12-character short id (jj.RevIdentity): a longer
  // id expected as itself would never match, and the action would always be refused.
  it('a commit id longer than 12 characters is expected as its first 12, like commitsExpect', () => {
    const full = '0123456789abcdef0123456789abcdef01234567'
    expect(idOperandsExpect(rows, [full])).toEqual({ [full]: '0123456789ab' })
  })
})

describe('targetExpect', () => {
  const single = (over: Partial<Extract<DiffTarget, { kind: 'single' }>> = {}) =>
    ({ kind: 'single' as const, commitId: '0123456789ab', changeId: 'kxyzwvutsrqp', isWorkingCopy: false, immutable: false, ...over })
  it('a divergent target is bound to its commit_id', () => {
    expect(targetExpect(single({ changeId: '0123456789ab', divergent: true }))).toEqual({ '0123456789ab': '0123456789ab' })
  })
  it('a target named by change_id, or a hidden one, is not', () => {
    expect(targetExpect(single())).toEqual({})
    expect(targetExpect(single({ changeId: '0123456789ab' }))).toEqual({})
  })
})

describe('commitsExpect', () => {
  it('a full commit id goes in as the revision, its 12-character short id as the commit', () => {
    const full = '0123456789abcdef0123456789abcdef01234567'
    expect(commitsExpect([full])).toEqual({ [full]: '0123456789ab' })
  })
})

describe('one-shot mutations carry their expectation', () => {
  const header = () => (mockFetch.mock.calls[0][1].headers as Record<string, string>)['X-JJ-Expect']
  beforeEach(() => mockFetch.mockResolvedValue(mockResponse({ output: '' })))
  it.each([
    ['newRevision', () => api.newRevision(['k1'], { k1: 'k1' })],
    ['edit', () => api.edit('k1', false, { k1: 'k1' })],
    ['abandon', () => api.abandon(['k1'], false, { k1: 'k1' })],
    ['metaeditChangeId', () => api.metaeditChangeId('k1', { k1: 'k1' })],
    ['describe', () => api.describe('k1', 'text', undefined, { k1: 'k1' })],
    ['bookmarkSet', () => api.bookmarkSet('k1', 'bm', { k1: 'k1' })],
    ['bookmarkMove', () => api.bookmarkMove('bm', 'k1', { k1: 'k1' })],
    ['bookmarkAdvance', () => api.bookmarkAdvance('bm', 'k1', { k1: 'k1' })],
    ['workspaceAdd', () => api.workspaceAdd('ws', 'k1', { k1: 'k1' })],
    ['restore', () => api.restore('k1', ['a.go'], { k1: 'k1' })],
    ['restoreFrom', () => api.restoreFrom('k0', 'k1', { k1: 'k1' })],
    ['mergeResolve', () => api.mergeResolve('k1', 'a.go', 'x', { baseCommitId: 'k1' }, { k1: 'k1' })],
  ] as const)('%s sends X-JJ-Expect', async (_, call) => {
    await call()
    expect(header()).toBe('k1=k1')
  })
  it('an empty expectation sends no header', async () => {
    await api.newRevision(['kabc'], {})
    expect(header()).toBeUndefined()
  })
})

describe('restoreFrom', () => {
  beforeEach(() => mockFetch.mockResolvedValue(mockResponse({ output: '' })))
  const body = () => JSON.parse(mockFetch.mock.calls[0][1].body)
  it("the evolog's restore asks for the version's own changes", async () => {
    await api.restoreFrom('k0', 'k1', undefined, true)
    expect(body()).toEqual({ from: 'k0', to: 'k1', own_changes: true })
  })
  it('otherwise the whole tree', async () => {
    await api.restoreFrom('k0', 'k1')
    expect(body()).toEqual({ from: 'k0', to: 'k1' })
  })
})

describe('streamed commands', () => {
  // A stream as the server sends it: one JSON object per line.
  const stream = (frames: unknown[]) => new Response(frames.map(f => JSON.stringify(f) + '\n').join(''))

  it('runAlias hands over the run id before the first line, and cancelAlias sends it', async () => {
    const seen: string[] = []
    mockFetch.mockResolvedValueOnce(stream([{ run: 'r1' }, { line: 'a' }, { done: true, output: 'a' }]))
    const result = await api.runAlias('x', l => seen.push(`line ${l}`), id => seen.push(`run ${id}`))
    expect(seen).toEqual(['run r1', 'line a'])
    expect(result.output).toBe('a')

    mockFetch.mockResolvedValueOnce(mockResponse({}))
    await api.cancelAlias('r1')
    const [url, init] = mockFetch.mock.lastCall!
    expect([url, init.method, init.body]).toEqual(['/tab/0/api/alias/cancel', 'POST', '{"run":"r1"}'])
  })

  it('a failure names the command and carries its output and code', async () => {
    mockFetch.mockResolvedValueOnce(stream([{ done: true, error: 'one\nError: two', code: 'needs_editor' }]))
    await expect(api.runAlias('x', () => {}, () => {})).rejects.toMatchObject({
      message: 'Alias x failed: two', output: 'one\nError: two', code: 'needs_editor' })
    mockFetch.mockResolvedValueOnce(stream([{ done: true, error: 'Error: rejected' }]))
    await expect(api.gitPush([], () => {})).rejects.toThrow('git push failed: rejected')
  })

  // The server lets the command run on when the page is gone.
  it.each<[string, () => void, string]>([
    ['ends early', () => mockFetch.mockResolvedValueOnce(stream([{ line: 'a' }])), 'the answer was cut short'],
    ['breaks off', () => mockFetch.mockResolvedValueOnce(new Response(new ReadableStream({ pull: c => c.error(new TypeError('network error')) }))), 'the answer was cut short'],
    ['never begins', () => mockFetch.mockRejectedValueOnce(new TypeError('Failed to fetch')), 'the connection was lost before an answer came'],
  ])('one whose answer %s may still be running', async (_name, answer, why) => {
    answer()
    await expect(api.gitFetch([], () => {})).rejects.toMatchObject({
      code: 'answer_cut', message: `git fetch: ${why} — the operation may still be running or have completed (check the log)` })
  })
})
