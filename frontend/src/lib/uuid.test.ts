import { describe, it, expect, vi, afterEach } from 'vitest'
import { newId } from './uuid'

const V4 = /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/

describe('newId', () => {
  afterEach(() => vi.unstubAllGlobals())

  it('uses crypto.randomUUID when the context provides it', () => {
    expect(newId()).toMatch(V4)
  })

  it('falls back to getRandomValues outside a secure context (no randomUUID)', () => {
    // Plain-http pages on a non-localhost name have crypto without randomUUID.
    vi.stubGlobal('crypto', { getRandomValues: crypto.getRandomValues.bind(crypto) })
    const a = newId()
    expect(a).toMatch(V4)
    expect(newId()).not.toBe(a)
  })
})
