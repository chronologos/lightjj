// crypto.randomUUID only exists in secure contexts (https, or http on
// localhost). lightjj is also served over plain http under other names
// (--addr on a VPN address + --allowed-host), where calling it throws and every
// write that mints a client-side id (annotations, reviewed markers, doc
// comments) silently fails. crypto.getRandomValues has no such restriction.

/** A random RFC 4122 version-4 UUID, in any browsing context. */
export function newId(): string {
  if (typeof crypto.randomUUID === 'function') return crypto.randomUUID()
  const b = crypto.getRandomValues(new Uint8Array(16))
  b[6] = (b[6] & 0x0f) | 0x40 // version 4
  b[8] = (b[8] & 0x3f) | 0x80 // variant 10xx
  const h = Array.from(b, x => x.toString(16).padStart(2, '0')).join('')
  return `${h.slice(0, 8)}-${h.slice(8, 12)}-${h.slice(12, 16)}-${h.slice(16, 20)}-${h.slice(20)}`
}
