// Which tab's backend a request goes to. Each tab is a full Server mounted at
// /tab/{id}/; `activeBase` follows the tab the user is looking at.
//
// A flow with more than one request must NOT follow it: the {#key} remount
// destroys a tab's components but not its suspended async functions, so a save
// that awaits between two requests would send the second to whichever tab is
// active by then — writing one repo's file into another. bindTab() pins a client
// to the tab that was active when the flow's owner was created.
//
// Which server run a request is meant for. The server answers GET /tabs with its
// run token (tabs.go RunHeader) and refuses a request carrying another run's: a
// page left open over a restart holds tab ids that may name other workspaces now
// (the launch tab is /tab/0 in every run). The page adopts a run together with
// the tab list it came with (adoptRun), and sends that token on every request —
// unless the request comes from a client bound before a restart to a tab that now
// names another workspace, which sends its own run's token and is refused.

let activeBase = '/tab/0'

/** A bound client's tab: its base, and the run epoch it was bound in. */
interface Binding { base: string; epoch: number }
let pinned: Binding | null = null

// One epoch per server run the page has seen, with the run's token and where each
// of its tab bases pointed (TabInfo host + path, tab-groups.ts tabWhere) as of the
// latest list from that run. Epoch 0 is the run the page loaded from: clients
// bound before its first list are counted in it.
const runs: (string | null)[] = [null]
const wheres: Map<string, string>[] = [new Map()]
const epoch = () => runs.length - 1

export const getActiveBase = () => activeBase
export const setActiveBase = (base: string) => { activeBase = base }

/** Base for a request being issued right now. Must be read synchronously. */
export const requestBase = () => pinned?.base ?? activeBase

/** The server run a tab list came from, with where each of its tabs points
 *  (id → where; empty for the run the page itself was served by, before its first
 *  list). A list from a new run starts a new epoch, and adoptRun says so (true);
 *  null (a server without run tokens, Vite's dev server) changes nothing. */
export function adoptRun(run: string | null, whereById: ReadonlyMap<string, string>): boolean {
  if (run === null) return false
  const bases = new Map([...whereById].map(([id, where]) => ['/tab/' + id, where]))
  const now = epoch()
  if (runs[now] === null || runs[now] === run) {
    runs[now] = run
    wheres[now] = bases
    return false
  }
  runs.push(run)
  wheres.push(bases)
  return true
}

/** Run token for a request being issued right now (null: send none). Must be read
 *  synchronously, like requestBase. A bound client keeps the current token while
 *  its tab still points where it did when it was bound; otherwise it sends its own
 *  run's, which the server refuses. */
export function requestRun(): string | null {
  const now = epoch()
  if (!pinned || pinned.epoch === now) return runs[now]
  const then = wheres[pinned.epoch].get(pinned.base)
  return then !== undefined && then === wheres[now].get(pinned.base) ? runs[now] : runs[pinned.epoch]
}

/** Wrap an api client so every call goes to `base`, whatever tab is active by
 *  then. Works because api methods resolve their URL synchronously, before the
 *  first await. Nested namespaces (api.annotations.*) are wrapped too. */
export function bindTab<T extends object>(client: T, base: string = activeBase): T {
  return bound(client, { base, epoch: epoch() })
}

function bound<T extends object>(client: T, binding: Binding): T {
  return new Proxy(client, {
    get(target, prop) {
      const v = Reflect.get(target, prop)
      if (typeof v === 'function') {
        return (...args: unknown[]) => {
          const prev = pinned
          pinned = binding
          try { return v.apply(target, args) } finally { pinned = prev }
        }
      }
      return v !== null && typeof v === 'object' ? bound(v as object, binding) : v
    },
  })
}

/** Tests only: forget every run seen. */
export function _resetRuns() {
  runs.length = 1
  runs[0] = null
  wheres.length = 1
  wheres[0] = new Map()
}
