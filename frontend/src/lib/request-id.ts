/** Names one thing the page asks for (one press, one save), on every request that
 *  isn't a read. When a connection drops before the answer, the browser may send
 *  the request again by itself, a POST too, and the page never knows; the server
 *  runs an id once and gives every copy the same answer (internal/api/once.go).
 *  api.ts adds it to all of its requests; a raw fetch that writes adds it itself
 *  (request-id.test.ts looks for one that doesn't). */
export const REQUEST_HEADER = 'X-Lightjj-Request'

/** A new id. Not crypto.randomUUID: a page served over plain http from another
 *  host (--allowed-host) doesn't have it. */
export const requestId = (): string =>
  Array.from(crypto.getRandomValues(new Uint8Array(16)), b => b.toString(16).padStart(2, '0')).join('')
