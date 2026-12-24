# Frontend Caching

Inventories every revision-data cache and the coherence invariants each
relies on. See [ARCHITECTURE.md](ARCHITECTURE.md) for the system overview.

## The keying decision

**jj's commit_id is content-addressed.** Cache entries keyed by commit_id (or a
string embedding commit_ids) need zero invalidation logic — a rewrite mints a
new commit_id, stale entries simply never match again. They sit in the LRU
until evicted, dead but harmless. We call this **self-invalidating**. The
canonical statement lives in the comment above `MAX_CACHE_SIZE` in api.ts.

Entries keyed by **change_id** survive rewrites. Those caches either store data
that is *intentionally* rewrite-stable (collapse preferences, annotations) or
need explicit invalidation. Every cache in this doc falls into one of these two
key-type buckets; when adding a new one, decide which and document why.

Corollary: **op-id changes never touch the response cache.** They feed the
frontend's staleness model (below) — graph refresh, never cache invalidation —
and commit_id-keyed entries stay valid across arbitrary operations. The one
exception is the aliases/remotes promise memos (#2), which ARE dropped on
op-id change: they're keyed by repo identity, not commit_id, so "an operation
happened" is the only signal that they might have changed.

---

## Inventory

| # | Cache | Location | Key format | Keyed by | Size | Invalidation |
|---|---|---|---|---|---|---|
| 1 | `cache` (response) | api.ts module | `diff:${cid}` · `files:${cid}` · `desc:${cid}` · `diff:${id}:${file}:ctx${n}` · `range:${from}\x1F${to}\x1F${sortedFiles}` · `range:${multiRevset}` | commit_id | `MAX_CACHE_SIZE` | self-invalidating |
| 2 | `_remotes`/`_aliases`/`_info` | api.ts module | promise memo | repo identity | single-slot | `clearSessionMemos()` on tab-switch / hard-refresh; `_remotes`/`_aliases` (NOT `_info`) also dropped on op-id change |
| 3 | Browser HTTP disk cache | browser | `/api/revision-meta?...&immutable=1` URL | commit_id | browser-managed | `Cache-Control: immutable` — never |
| 4 | `derivedCache` | diff-cache.ts | `diffTargetKey(t)` = commit_id OR multiRevset's `roots(…)-..heads(…)` | commit_id-embedding | `DERIVED_CACHE_SIZE` | self-invalidating · `clearDiffCaches()` on hard-refresh |
| 5 | `parsedDiffCache` | diff-cache.ts | raw diff string | content | `DERIVED_CACHE_SIZE` | self-invalidating (same content → same parse) · `clearDiffCaches()` |
| 6 | `collapseStateCache` | diff-cache.ts | **change_id** | change_id | `COLLAPSE_CACHE_SIZE` | none — preferences intentionally survive rewrites · `clearDiffCaches()` |

**Explicitly uncached:** `api.evolog()`, `api.divergence()`, `api.annotations()`,
`api.log()` — see the code comment above each for why.

**Out of scope:** `config.svelte.ts` (user prefs, `/api/config` + localStorage
write-through + `storage` event cross-tab sync) and `recent-actions.svelte.ts`
(last-used timestamps, stored server-side in state.json via
`/api/state/recent-actions`) are preference stores, not revision caches — no
coherence relationship with commit_id/op-id.

---

## Per-cache notes

### 1. Response cache

Three prefixes (`diff:`, `files:`, `desc:`) can be populated by **multiple
callers**:

| Prefix | Populated by |
|---|---|
| `diff:${cid}` | `api.diff()` |
| `files:${cid}` | `api.files()`, `fetchRevisionMeta()` |
| `desc:${cid}` | `api.description()`, `fetchRevisionMeta()` |
| `range:${from}\x1F${to}\x1F...` | `api.diffRange()` — uses `\x1F` delimiter since paths can contain `:`; file list sorted via `[...files].sort()` so caller argument order doesn't matter |
| `range:${multiRevset}` | `api.rangeCommitIds()` — the commit_ids that revset names, not the log rows they came in (bookmarks and flags change without a new commit_id). No `\x1F`, so it can't meet a `diffRange()` key |

**Shape coherence.** `fetchRevisionMeta()` must seed each key with the shape the
individual endpoint returns. If `/api/files` adds a field but
`/api/revision-meta`'s `files` array doesn't, consumers get different shapes
depending on which path populated the slot.

**LRU mechanics.** `storeInCache` does delete-then-set so rewrites bump
recency (`Map.set` on an existing key does not reorder). A body that
can't be read (cut short on the way) is an error and is never stored: a retry
asks the server again.

**Cross-tab.** Module-global, shared across all tabs. commit_id is SHA-256 —
collision across repos is cryptographically negligible. `setActiveTab` does
NOT clear it; switching back to a tab serves cached diffs instantly.

### 2. Promise memos

Session-stable repo config. The *Promise* is memoized (not the resolved
value) so concurrent callers share one request. Error path clears the slot:
`.catch(e => { _remotes = undefined; throw e })` — otherwise a transient
network error memoizes a rejected Promise and every future call rejects until
hard-refresh. Tested (`api.test.ts`: "retries remotes() after failure").

**Op-id invalidation (aliases/remotes only).** `notifyOpId` drops `_remotes`
and `_aliases` whenever the op-id changes: a CLI `jj config set` or
`git remote add` doesn't itself advance the op-id, but the user's *next*
operation does, and at that point "session-stable" is no longer a safe
assumption. Bounded staleness instead of forever-staleness; the next consumer
(GitModal open, App's throttled mirror refresh) refetches. `_info` is NOT
dropped — repo identity / SSH mode can't change for a running server. Tested (`api.test.ts`: "op-id change drops the aliases/remotes
session memos", "does NOT drop the info memo").

### 3. Browser HTTP cache

Frontend sends `?immutable=1` on `/api/revision-meta` requests (only it knows the
`revision` param is a commit_id). Backend sets `Cache-Control: max-age=31536000,
immutable`. Two backend-side invariants (both tested in `handlers_test.go`):

- **Immutable responses omit `X-JJ-Op-Id`** (`writeJSON` suppresses when
  `Cache-Control` already set). Otherwise a year-old op-id in disk cache
  ping-pongs `lastOpId` on reload.
- **Degraded responses skip the immutable header** (`handleRevisionMeta` only
  calls `maybeCacheForever` on success). Otherwise
  `description: ""` caches for a year.

### 4. `derivedCache` (highlights + word-diffs)

App-lifetime (lives in `diff-cache.ts`) — survives DiffPanel unmount
(DivergencePanel replaces it via `{#if}`). Key is `diffTargetKey(diffTarget)`:
commit_id for single-rev, revset string for multi-check — both embed commit_ids,
both self-invalidate.

Both derivations share one LRU bucket via `readMemo`/`writeMemo` accessors so
they evict together. Memo writes store the local accumulator (`done`), not the
live `$state` ref — see `diff-derivation.svelte.ts` for why.

`multiRevset()` sorts ids before joining, so the same set produces the same
key regardless of input order. (The only caller already iterates `revisions`
in log order, so this was never manifest — but the sort makes the function
caller-agnostic at no cost.)

### 5. `parsedDiffCache`

Maps raw diff string → `DiffFile[]`. On A→B→A navigation, returns the same
`DiffFile[]` reference → `DiffFileView`'s `file` prop is ref-equal → its
`$derived` chains stay quiet.

`parseDiffSettled` returns that same array unless the diff leaves a file's path
open (`settlePaths`, diff-parser.ts). Then the answer also depends on the file
list, and the last one is kept beside the parsed array (a WeakMap), so it goes
with it.

**Lifetime.** In normal navigation each parsed diff corresponds to ≥3 api.ts
cache writes (diff + files + desc), so parsedDiffCache's tighter window
(`DERIVED_CACHE_SIZE`) evicts first. Pathological sequences — heavy context
expansion without navigation — can desync the two LRUs; worst case leaks
~`DERIVED_CACHE_SIZE` diff strings. Not observed in practice.

### 6. `collapseStateCache`

**The one change_id-keyed cache.** Collapse preferences should survive
rewrites — if you collapsed `big_generated_file.go` at commit X, you probably
still want it collapsed after describing (commit → Y). Multi-check collapse
state is not saved (`lastCollapseCacheKey` is null).

After a rewrite that renames files, the cached `Set` contains paths that no
longer exist in the diff → they silently never match. Acceptable — the file
list changed, so losing the preference for that file is correct behavior.

---

## Race-safety layer: generation counters

Not caches, but the mechanism that keeps async writes from clobbering state.

| Counter | Location | Protects |
|---|---|---|
| `loader.generation` | `createLoader()` | result application — `set()` bumps so in-flight `load()` loses |
| `derivation.generation` | `createDiffDerivation()` | per-file writes + memo-write; `update`/`clear`/`tryRestore` all bump |
| `previewGen` | DiffPanel | barrier-gen — bumped once per identity-change to invalidate ALL in-flight per-file fetches; no single `.value`, so not a `createLoader` candidate |
| `mergeGen` | App (merge mode) | `loadMergeFile`/`saveMergeResult` against rapid j/k in `ConflictQueue` |
| `saveGen` | config.svelte.ts | `saveRemote`'s `onError` callback — overlapping flushes resolving out-of-order would let a stale 422 stomp a fresh ok's null-clear |

### Tagged content — content-matches-target invariant

`loadedTarget` flips synchronously at navigate; content lags the fetch. The
navigator stores each loaded value together with the target it was loaded for
(`Content`, `Meta` in revision-navigator.svelte.ts), so everything that used to be
a separately maintained marker is a comparison:

- `diffContentKey` = the key of the content's own target. DiffPanel's derivation
  effect gates on `diffContentKey === activeRevisionId`; running in the gap would
  write `derivedCache[newKey]` with old files and poison the memo.
- `diffPending` = nothing presentable for this target, and it hasn't failed.
  Same-change content IS presentable (stale-while-revalidate), which is the third
  state a presence-in-map design can't express (see Rejected designs).
- `ready` = content AND file list belong to exactly this target.

Files and description are fetched by one loader, started together with the diff,
so there is no await between deciding to load and calling `load()` — the loader's
own generation is the only race guard needed.

### `getCached` all-or-nothing

`getCached(commitId)` returns null if *any* of `diff:X`/`files:X`/`desc:X`
is missing. LRU eviction is per-key; the three can evict independently. When
one is evicted but two survive, `getCached` → null → full batch refetch —
self-healing, costs one redundant HTTP round-trip. Rare at current LRU size.

### Tab-switch op-id reset

`setActiveTab(B)` sets `lastOpId = null` so tab B's first response seeds it
cleanly. `request()` ingests an op-id only when the response came from the
active tab, so an in-flight request from tab A (or a background-tab fetch)
can't seed another repo's op-id. The
**cache write** from that in-flight request is always correct — commit_id-keyed
data is valid regardless of which tab fetched it.

---

## Staleness model

How the frontend decides "this rendered server data no longer reflects the
repo." Not a cache (nothing is stored) but the coherence mechanism that drives
every non-explicit refresh.

**Staleness is derived state, never an event — and it is owned per resource by
`createOpSync` (lib/op-sync.svelte.ts).** Every repo-scoped server resource is a
`createLoader` (owns value/loading/error + generation supersede) paired with an
op-sync (owns refresh policy). App.svelte holds exactly one piece of shared
state: `currentOpId`, written by the `onStale` subscription (record-only — all
policy lives in the syncs).

| Sync | Loader | Policy |
|---|---|---|
| `logSync` | `log` | eager; `run` = `loadLog()` (fetch + cursor reconciliation + diff chase + evolog chain + prefetch) |
| `workspacesSync` | `workspaces` | eager |
| `oplogSync` / `bookmarksSync` | panel loaders | eager, `enabled:` panel-open predicates (op-id staleness while open); panel-open itself calls `refresh()` explicitly so the gate can't defer the first paint |
| `prsSync` / `aliasesSync` / `remotesSync` | mirror loaders | throttled 60s (per-resource timestamps) |
| `revsetSymbolsSync` | `revsetSymbols.load()` | throttled 60s; enabled while the revset filter is focused or its help is open. `bookmarksSync` is also enabled while it is focused |
| `staleImmSync` | `staleImm` | throttled 60s + `startFresh` (the scan never runs at mount) |
| `historySync` (FileHistoryRail) | a file's `history` | eager, with its own `onStale` subscription and no gate: App's holds while a modal is open, and the history overlay is one |

Throttled means at most one auto refresh per window, never a dropped one: an
op-id that lands inside the window is fetched when the window ends (for
`staleImmSync`, the first window starts at mount).

**The evolog has NO op-sync** — it is *selection-scoped* per-revision data (the
other identity granularity). Every op-id change refreshes the log, and `loadLog`
chains the evolog **after** cursor reconciliation so it always follows the
post-refresh selection; an op-sync run thunk would read the pre-reconciliation
selection and stamp the wrong load as fresh. Its loads are all explicit:
toggle-open, the 50ms selection-follow debounce, the loadLog chain, and one more
try once the event stream is back, when it alone had failed.

Per sync, the staleness comparison is
`!hasApplied || (currentOpId !== null && currentOpId !== reflectsOpId)`:

- **`reflectsOpId`** — op-id captured at the **start** of the last applied run
  (a lower bound: the response is at least that fresh, since op-ids only
  advance). An op-id arriving mid-fetch leaves the sync stale → exactly one
  more refresh. Conservative, never lossy.
- **`hasApplied`** — a never-loaded resource is stale by definition. This is
  what makes a panel's first open fetch even though `currentOpId` is still
  null (api.ts treats the first observed op-id as the baseline and only fires
  `onStale` on *changes*).
- **`attempted`** (non-reactive on purpose) — one auto attempt per op-id, so a
  persistently failing fetch doesn't retry-loop, and the deferred re-check
  (a macrotask later, or when the throttle window ends) can skip the
  duplicate when a post-mutation flow already called `refresh()` explicitly.
- **`failed`** (non-reactive) with **`reconnects`** — the exception: when the
  event stream comes back after a loss, a run that failed is tried once more. The
  operation whose reload was lost may be the last one for hours, so waiting for
  the next op-id would leave the list as it was before it.

The auto-refresh `$effect` is suppressed by the gate
(`loading || mutating || otherModalOpen || inlineMode`, or the divergence panel
holding the graph, below) and the `enabled`
predicate — but suppression retains staleness: the gates are dependencies only
while stale, so the effect re-fires the moment one clears. **Explicit
`refresh()` bypasses gate/enabled/throttle** (post-mutation refreshes run while
`mutating` is still true) and resolves only after the value is applied, so
callers can read the mirror right after the await.

**A held-back refresh whose old value can mislead must say so, and only then.**
jj renumbers a divergent change's copies on any rewrite of one, so while the
divergence panel is open an old `/N` in the graph or the panel can name the other
copy. The panel doesn't reload by itself, because its columns are a choice the
user is making. Its op-sync fetches the data again after each operation and
compares it with what is on screen (`shownState`, divergence.ts). The panel is
part of the shared gate (`holdsGraph()`):

- nothing changed → the gate opens and the graph refreshes beside the panel, with
  no warning (most operations; one after each would teach people to ignore it);
- something changed → the gate stays shut, and a warning offers Reload: a new
  mount plus `logSync.refresh()`;
- it can't tell (the check failed, or it and the graph's refresh haven't both
  landed after 5 seconds) → the same warning, until a later check settles it.

The graph's side of that is `logSync.stale`: the same comparison, for display only
(a graph emptied by a rejected revset shows nothing old).

**A reload that gets no answer changes nothing on screen** (`noAnswer`,
api-error.ts; `keepValueOnError`): the rows, the diff and an open editor stay, and
the failure is added to the message about the operation before it, not put in its
place (App's `showLoadError`). Once the list has loaded, that addition goes again.
Nothing is left over for the next load that succeeds, either: a new filter, a jump or
a lookup that got no answer is given up (`keepRowsFilter`), so `revsetFilter` goes back
to the filter of the rows, the input keeps the new text for Enter, and the message says
so. Kept, it would swap the rows or move the cursor whenever the connection came back,
under whatever is being typed by then. An eye in the Branches panel has moved by then,
so the list still follows the next one (`unansweredRevset`).

**A reload that does get its answer never takes an editor away**, however late it is and
whoever asked for it: a filter, a preset, a jump, an eye here or in another window, an
agent, an operation in a terminal. The answer isn't withheld, so the list and its filter
agree. But if an editor in the diff panel is in use when it arrives (App's `idInEdit`: it
holds typed text, or the focus, or was asked for and still reads its text, while what is
typed goes to its stand-in, `unsaved.opening`), the cursor, the diff and the header stay on
the edited revision (`held`), and what the list wants of them waits until the editor closes
(`releaseHeld`): a jump's target is selected then; otherwise the cursor stays, or goes to
the working copy if the revision is no longer in the list. Until then the message bar says that a jump waits,
or that the revision is out of view, and in the latter case no row has the cursor, so no
key acts on another revision than the panel shows. `held` is set before the loader applies
the rows (the `landed` callback), since the render that takes them would already unmount
the editor. An editor still open but no longer in use (nothing typed, the focus elsewhere)
goes with the next reload, which then takes the jump that waited, unless the user has
submitted another filter; a reload without an answer changes nothing, so it doesn't let go
of one either.

**Nor does one that lands beneath a mode or a dialog move the cursor** (`cursorInUse`),
with or without an editor, and nor does the editor's closing: the cursor's row is a
squash's or a rebase's destination, and what "Abandon selected revision" in the palette
abandons. What the list wants of the cursor waits until the mode or the dialog has ended
(`held.due`). If the row has left the list, no row has the cursor until the user picks
one, and Enter in a rebase or squash says so (`pickedDestination`). The Git and bookmark
dialogs also keep the row they opened on (`dialogRow`), since they name its bookmarks.
A new filter's move of the cursor to the working copy is spent by the load that lands
(`pendingResetSelection`), so an `r` in between doesn't lose it.
The palette closes before the editor it was used for has opened, so that one counts as in
use from the press on: a jump that went ahead in between would call it off. Asking for
another list or revision with an editor open lets go of it, after the question about
unsaved text, until something is typed in it again.

**The checked revisions stay too** (`dropChecks`, `checksInUse`): with none checked, New,
Abandon, Rebase and Squash take the cursor's row, so a check that went by itself beneath
the palette would put another revision there. Three things take checks off without the
user: a list without them, an operation that has used them (`doneWithChecks`) and a new
filter. While the palette, a dialog or a mode is open, all three wait until it closes. A
check whose revision has been abandoned by then is sent all the same, and refused. The
rest that is read only when an action runs is remembered at the opening as well: where `@`
was, for a push of the bookmarks up to it (`wcOnOpen`) and "Add as parent of @", and what
the diff or the evolog showed, for their menus (`menuOver`). The highlight in the palette
follows its command, not its place (`key` in `createListCursor`), since a list that lands
changes the commands. The Git and bookmark dialogs read theirs at each opening, behind
"Loading...", so there it is a place, and starts at the first entry. After an await,
nothing selects a revision again: the cursor stays on a slid one by its identity.

**Critical implementation rule: the effect reads its staleness inputs RAW**
(`opId()`, `reflectsOpId`, the completion `epoch`) — never through a memoized
boolean `$derived`. A derived that recomputes true→true does not advance its
write version, so dependent effects do not re-run; folding staleness into a
boolean would silently drop every op-id that arrives while already stale.
Tested: `op-sync.svelte.test.ts` `describe('the three review races')`.

The cursor survives log refreshes because selection is identity-keyed:
`selectedId` (effectiveId) is the `$state`, `selectedIndex` is derived from it
against the current `revisions` list, and `loadLog`'s reconciliation falls
back to the working-copy row only when the selected revision disappeared.
Tested: `App.interactions.test.ts` `describe('staleness + identity cursor')`.

---

## Rejected designs

Documented so they don't get re-proposed. Both were assessed against svelte
5.55 reactivity source during the op-sync design review.

**Reactive content-keyed read-model for the revision navigator** ("replace
`revGen`/`diffContentKey` with a `SvelteMap` keyed by commit_id; displayed diff
= `$derived(map.get(key))`"). The map mechanics are fine — SvelteMap tracks
per-key for present keys and wakes missing-key readers on insertion, and
propagation is synchronous. What kills it: presence-in-map is a **two-state**
signal, but DiffPanel's stale-while-revalidate behavior (snapshot refresh:
show old content, no spinner, scroll preserved — the `isRefresh` path) needs
the **three-state** distinction that `diffContentKey`/`diffPending` encode.
Rebuilding that on top of a keyed map reinvents `diffContentKey` as an "SWR
fallback marker" and deletes nothing. Also: optimistic writes
(`description.set(draft)`) would poison a content-addressed store — `jj undo`
resurrects the old commit_id and the map would serve a never-committed draft.

**Making the api.ts response cache itself reactive** (C16 unification). The
LRU bumps recency on read via delete+reinsert; under SvelteMap that is 2
structural changes × 3 keys = 6 whole-map invalidations per `getCached` hit —
on the cache-hit j/k path whose flagship invariant is **zero** reactive
updates. Eviction would also become user-visible (evicting the displayed key
blanks the screen). The plain-Map cache + loader value slots stay.

---

## Gaps

None currently open.
