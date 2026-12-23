// Persistent user preferences, reactive via Svelte 5 runes.
import { tick } from 'svelte'
import type { RemoteVisibilityByRepo, RecentActionsState } from './api'
import { recentActionsStore } from './recent-actions.svelte'
import { fromSlots, hasChoices, keyOf, saveBody, toSlots, type Slots } from './config-slots'
import { REQUEST_HEADER, requestId } from './request-id'
//
// Primary storage: $XDG_CONFIG_HOME/lightjj/config.json via the backend.
// Survives port changes — spawned workspace instances on different ports
// share one config (localStorage is origin-keyed and would give each port
// a blank slate).
//
// localStorage stays as a write-through cache: instant initial paint (no
// flash of default theme while the GET is in flight) + fallback when the
// backend is unreachable. Once the file has been read it is the authority: a
// key it lacks is at its default, whatever the cache says. The exception is a
// change the file never got (UNSAVED_KEY).
//
// Machine-written state is NOT here: recentActions lives in
// recent-actions.svelte.ts (state.json via /api/state/recent-actions), and
// openTabs is backend-only. This store covers only the keys a human might
// also edit by hand in config.json.

const STORAGE_KEY = 'lightjj-config'
// Names of the cached slots (a key, or one choice in it: config-slots.ts) whose
// last change config.json hasn't accepted: a read-only file (home-manager), a
// page closed mid-save. The cache is the only place that has them, so a load that
// finds no such slot in the file keeps the cached value — it isn't one the user
// deleted from the file.
const UNSAVED_KEY = 'lightjj-config-unsaved'

// 18px graph-row height is the hard ceiling — see theme.css and CLAUDE.md.
export const FONT_SIZE_MIN = 10
export const FONT_SIZE_MAX = 16
export const FONT_SIZE_DEFAULT = 14

interface Config {
  theme: string  // matches THEMES[].id in themes.ts; legacy 'dark'|'light' values are valid ids
  splitView: boolean
  /** Base font size in px. The --fs-* scale derives from this. Clamped to
   *  [10,16] at apply time — beyond that --fs-md overflows the fixed 18px
   *  graph row height (virtualization arithmetic assumes it). */
  fontSize: number
  /** CSS font-family stack for UI text. Empty → theme.css default. */
  fontUI: string
  /** CSS font-family stack for code/diffs. Empty → theme.css default. */
  fontMono: string
  /** Markdown prose body font (preview AND doc mode — both use .prose).
   *  Empty → system-ui. */
  fontMdBody: string
  /** Markdown prose heading font (h2..h6). Empty → falls back to fontMdBody so
   *  one-face configs (the common case) need only set the body. */
  fontMdHeading: string
  /** Markdown prose display/title font (h1 only — the big editorial title
   *  voice, e.g. a high-contrast serif over a sans body). Empty → falls back
   *  to fontMdHeading, which falls back to fontMdBody. */
  fontMdDisplay: string
  /** Markdown prose code font (inline code and ``` blocks). Empty → falls
   *  back to fontMono so the diff view and prose code blocks match unless you
   *  want them to differ (e.g. a lighter mono in long-form text). */
  fontMdCode: string
  revisionPanelWidth: number
  evologPanelHeight: number
  tutorialVersion: string
  /** Pre-split argv for "open in editor". See docs/CONFIG.md for placeholders.
   *  Empty → open-in-editor disabled. */
  editorArgs: string[]
  /** Same, but used when lightjj is in --remote mode. */
  editorArgsRemote: string[]
  /** Keyed by repo_path (from /api/info). Different tabs = different repos
   *  = independent visibility. Pre-1.0 stored this flat (keyed by remote name);
   *  old entries become orphaned keys that no repo_path will match — harmless. */
  remoteVisibility: RemoteVisibilityByRepo
  /** Authors whose review comments render as hidden/stub. Cross-repo by
   *  design (hiding a bot in one repo hides it everywhere). */
  hiddenCommentAuthors: string[]
}

const defaults: Config = {
  theme: 'dark',
  splitView: false,
  fontSize: 14,
  fontUI: '',
  fontMono: '',
  fontMdBody: '',
  fontMdHeading: '',
  fontMdDisplay: '',
  fontMdCode: '',
  revisionPanelWidth: 420,
  evologPanelHeight: 360,
  tutorialVersion: '',
  editorArgs: [],
  editorArgsRemote: [],
  remoteVisibility: {},
  hiddenCommentAuthors: [],
}

function loadLocal(): Partial<Config> {
  try {
    const raw = JSON.parse(localStorage.getItem(STORAGE_KEY) || '{}') as Record<string, unknown>
    // Keep only known keys. Stray keys (e.g. recentActions cached by versions
    // that stored it in config) would otherwise ride along in every snapshot
    // and localStorage write forever.
    const out: Partial<Config> = {}
    for (const k of Object.keys(defaults) as (keyof Config)[]) {
      if (k in raw) (out as Record<string, unknown>)[k] = raw[k]
    }
    return out
  } catch {
    return {}
  }
}

function saveLocal(c: Config) {
  try {
    localStorage.setItem(STORAGE_KEY, JSON.stringify(c))
  } catch { /* private mode, quota */ }
}

function loadUnsaved(): Set<string> {
  try {
    return new Set(JSON.parse(localStorage.getItem(UNSAVED_KEY) || '[]') as string[])
  } catch {
    return new Set()
  }
}

// Read-modify-write, not a copy held in memory: tabs of one origin share it.
function markUnsaved(slots: Iterable<string>, unsaved: boolean) {
  const set = loadUnsaved()
  for (const s of slots) unsaved ? set.add(s) : set.delete(s)
  try {
    localStorage.setItem(UNSAVED_KEY, JSON.stringify([...set]))
  } catch { /* private mode, quota */ }
}

// Raw fetch (not api.ts) for config reads/writes — /api/config is host-scoped
// (TabManager routes it without a tab prefix) and we don't want op-id
// tracking on a non-jj endpoint. (recent-actions.svelte.ts, imported above
// for the recentActions delegation, does use api.ts — its endpoint is
// registered per-tab too, so the prefix is harmless there.)
//
// loadRemote returns { config, error }. 422 = file exists but has a syntax
// error — config is null (don't clobber in-memory state with defaults), error
// is the parser message so the UI can surface a warning with "Edit config".
// Other non-ok statuses + network failures return { null, null } (leave state
// alone without user-visible noise).
interface LoadResult { config: Partial<Config> | null; error: string | null }

// writeJSONError emits {"error":"...", "code"?:"..."} — unwrap for
// MessageBar.details so the user sees the bare hujson line:column message
// instead of JSON noise. ConfigModal's raw save reads it the same way.
export async function readConfigError(res: Response): Promise<{ error: string; code?: string }> {
  try {
    const body = await res.json() as { error?: string; code?: string }
    return { error: body.error ?? `HTTP ${res.status}`, code: body.code }
  } catch { return { error: `HTTP ${res.status}` } }
}
const readError = async (res: Response) => (await readConfigError(res)).error

/** Code of the 409 a save gets when config.json (or the file it links to) is
 *  in a read-only place — home-manager links it into the Nix store. */
export const CONFIG_READ_ONLY = 'config_read_only'

// What a save's answer tells the store: a syntax error in the user's file (422),
// null when it was saved, a file that can't be written at all (409
// config_read_only), or a server that has no such route (404, 405).
interface SaveErrors {
  onError: (msg: string | null) => void
  onReadOnly: (msg: string) => void
  onNoRoute: () => void
}

async function loadRemote(): Promise<LoadResult> {
  try {
    const res = await fetch('/api/config')
    if (res.status === 204) return { config: null, error: null } // backend can't resolve config dir
    if (res.status === 422) return { config: null, error: await readError(res) }
    if (!res.ok) return { config: null, error: null }
    return { config: await res.json(), error: null }
  } catch {
    return { config: null, error: null }
  }
}

// saveRemote captures 422 → lastError and a read-only file → onReadOnly via
// the callbacks. Other failures are silent (network blip != syntax error;
// localStorage is the durable cache).
// Takes a PARTIAL config (saveBody) — only the slots dirtied locally since the
// last flush. The backend merges it (mergeAndWriteConfig), so a partial save
// is safe and is what prevents the cross-instance lost update (see dirtySlots).
// Whole values go by POST. The choices of the two keys that hold many go by
// PATCH, which a server too old to merge them doesn't have: this page may still
// be open when an older lightjj is started on its port, and by POST that one
// would write the few choices sent here over the whole key.
// Returns true only when the server accepted the write. Callers use the
// false/indeterminate result to keep the affected slots dirty for retry —
// otherwise a transient failure would silently drop those values from the
// server config until the user changes them again.
async function saveRemote(
  method: 'POST' | 'PATCH',
  c: Record<string, unknown>,
  { onError, onReadOnly, onNoRoute }: SaveErrors,
): Promise<boolean> {
  try {
    const res = await fetch('/api/config', {
      method,
      headers: { 'Content-Type': 'application/json', [REQUEST_HEADER]: requestId() },
      body: JSON.stringify(c),
    })
    if (res.status === 422) {
      onError(await readError(res))
      return false
    } else if (res.status === 409) {
      const { error, code } = await readConfigError(res)
      if (code === CONFIG_READ_ONLY) onReadOnly(error)
      return false
    } else if (res.status === 404 || res.status === 405) {
      onNoRoute()
      return false
    } else if (res.ok) {
      onError(null)
      return true
    }
    // Other non-ok statuses: don't clobber lastError. A 500 (disk full) isn't
    // actionable in the UI the same way a syntax error is.
    return false
  } catch { /* backend down — localStorage already has it */ return false }
}

function createConfig() {
  // Start with localStorage for instant paint; remote merges over it async.
  let state = $state<Config>({ ...defaults, ...loadLocal() })

  // Suppress the save-effect until the remote load completes. Without this,
  // the effect's initial fire writes localStorage-derived values back to
  // disk before the real disk values arrive — disk config becomes
  // unreachable. Reactive so the effect re-runs when it flips to true,
  // guaranteeing one post-hydration flush: it refreshes localStorage with the
  // merged view but POSTs nothing (hydration marks no keys dirty).
  let hydrated = $state(false)
  let resolveReady: () => void
  const ready = new Promise<void>(r => { resolveReady = r })

  // Set when the backend reports the on-disk config has a JSONC syntax error
  // (422). App wires this into MessageBar as a non-dismissable warning with
  // an "Edit config" action. Cleared on successful load/save.
  let lastError = $state<string | null>(null)

  // Set when a save was refused because config.json can't be written (a
  // home-manager link into the Nix store): the change isn't saved to the file,
  // whose values win at the next load.
  // App shows it once; after the user dismisses it, later refused saves stay
  // quiet for the rest of the session — each one would say the same thing.
  let readOnlyError = $state<string | null>(null)
  let readOnlyDismissed = false

  // Set when the server has no route for saving choices: an older lightjj was
  // started where this page's was. Shown and dismissed as readOnlyError is.
  let choicesRefused = $state(false)
  let choicesRefusedDismissed = false

  // Per-key typed assignment — the `keyof Config` cast on Object.keys() is
  // correct (iterating defaults, not the untrusted remote), but TS can't track
  // that state[k] and remote[k] are compatibly typed for THIS k. The generic
  // binds the type per key.
  const applyKey = <K extends keyof Config>(k: K, v: Config[K]) => { state[k] = v }

  // Slots changed by LOCAL setters since the last flush: a key, or one choice of
  // the two keys that hold many (config-slots.ts). The debounced save POSTs only
  // these (the backend merges them), never the full snapshot. Two lightjj
  // instances (different ports, same config.json) each hydrate at startup; if
  // instance A then changes fontSize while instance B changes theme,
  // full-snapshot flushes would have each instance silently reverting the
  // other's key to its own stale hydrated value (lost update). Dirty-slot
  // flushes make the instances converge instead.
  //
  // applyKey (applyFile, cross-tab storage sync)
  // deliberately does NOT mark dirty: those values came FROM disk or are
  // already ON disk — re-posting them is exactly the stale-overwrite this
  // mechanism exists to prevent.
  const dirtySlots = new Set<string>()
  const setKey = <K extends keyof Config>(k: K, v: Config[K]) => {
    if (hasChoices(k)) {
      const before = toSlots({ [k]: state[k] }), after = toSlots({ [k]: v })
      for (const slot of new Set([...before.keys(), ...after.keys()])) {
        if (JSON.stringify(before.get(slot)) !== JSON.stringify(after.get(slot))) dirtySlots.add(slot)
      }
    } else {
      dirtySlots.add(k)
    }
    state[k] = v
  }

  // Takes over what config.json holds, from a load or a raw save. The file is
  // the whole truth: a known key it lacks goes back to its default (skipping it
  // kept the cached value of a deleted key for good), and so does a choice.
  // Unknown keys are ignored; the backend preserves them. Two kinds of slot are
  // kept as they are: one changed here since (dirty), and one the file never
  // accepted (UNSAVED_KEY).
  // Clears lastError: the file just parsed.
  // The state writes trigger the debounced save-effect, whose flush refreshes
  // localStorage (cross-tab sync) but doesn't POST: applyKey marks nothing dirty.
  function applyFile(file: Partial<Config>) {
    const inFile = toSlots(file)
    const here = toSlots($state.snapshot(state))
    const next: Slots = new Map([...toSlots(defaults), ...inFile])
    const kept = [...loadUnsaved()].filter(slot => !inFile.has(slot))
    for (const slot of [...kept, ...dirtySlots]) {
      if (here.has(slot)) next.set(slot, here.get(slot))
      else next.delete(slot) // a choice taken back
    }
    const config = fromSlots(next) as unknown as Config
    for (const k of Object.keys(defaults) as (keyof Config)[]) applyKey(k, config[k])
    // The file has a value for these after all, and it won.
    markUnsaved(inFile.keys(), false)
    lastError = null
  }

  // The user saved the whole file by hand, so it also wins over a change that
  // hadn't reached it, for each slot they had in front of them: one in the saved
  // text, or in the text the editor opened with (posting that change now would
  // put back a key they deleted). A change to a slot in neither text stays, and
  // is posted by the flush these state writes trigger: "open the editor to fix"
  // a syntax error is just when earlier saves have been refused.
  function applySavedFile(file: Partial<Config>, opened: Partial<Config>) {
    const decided = [...toSlots(file).keys(), ...toSlots(opened).keys()]
    for (const slot of decided) dirtySlots.delete(slot)
    markUnsaved(decided, false)
    applyFile(file)
  }

  loadRemote().then(({ config: remote, error }) => {
    if (remote) applyFile(remote)
    lastError = error
    // Set AFTER the property writes so Svelte's microtask-batched effect
    // sees hydrated=true alongside the new values. On 422 `remote` is null
    // so in-memory state stays on localStorage — we do NOT overwrite with
    // defaults (the whole point of this correction).
    hydrated = true
    resolveReady()
  })

  let saveTimer: ReturnType<typeof setTimeout> | undefined
  let pendingSnap: Config | undefined
  let saveGen = 0
  // Resolves once every save sent so far has its answer.
  let sent: Promise<unknown> = Promise.resolve()
  const flush = () => {
    clearTimeout(saveTimer)
    if (!pendingSnap) return
    // localStorage gets the FULL snapshot (it's this browser's cache of the
    // whole config); the network write gets only the dirty slots.
    saveLocal(pendingSnap)
    const here = toSlots(pendingSnap)
    const flushed = new Set(dirtySlots)
    // A choice the file never accepted, known only to this browser since a
    // reload, goes along with the next change to its key.
    const keys = new Set([...dirtySlots].map(keyOf).filter(hasChoices))
    for (const slot of loadUnsaved()) if (here.has(slot) && keys.has(keyOf(slot))) flushed.add(slot)
    dirtySlots.clear()
    pendingSnap = undefined
    // Nothing locally changed (hydration / raw save / storage-sync write)
    // → no POST. This also kills the old "one post-hydration save" echo.
    if (flushed.size === 0) return
    // Before the POST: a closing page never sees its answer.
    markUnsaved(flushed, true)
    // Gen-guard: overlapping flushes (panel-drag burst) resolving out-of-order
    // would let a stale 422 stomp a fresh ok's null-clear, leaving the warning
    // up after the user fixed their file.
    const gen = ++saveGen
    const save = (method: 'POST' | 'PATCH', slots: string[]) => slots.length > 0 && saveRemote(method, saveBody(slots, here), {
      onError: msg => {
        if (gen !== saveGen) return
        lastError = msg
        if (msg !== null) return
        readOnlyError = null // saved: the file is writable now
        if (method === 'PATCH') choicesRefused = false
      },
      onReadOnly: msg => {
        if (gen !== saveGen) return
        lastError = null // the file parsed: whatever syntax error it had is gone
        if (!readOnlyDismissed) readOnlyError = msg
      },
      onNoRoute: () => {
        if (gen === saveGen && method === 'PATCH' && !choicesRefusedDismissed) choicesRefused = true
      },
    })
      .then(accepted => {
        // A failed/indeterminate write keeps its slots dirty so they ride along
        // with the NEXT flush that has a snapshot (i.e. the next config
        // change; the unload flush bails early when nothing new changed).
        // Without this, clearing dirtySlots above would make a transient
        // network failure silently drop these values from the server config
        // forever. localStorage still has them either way.
        if (!accepted) for (const slot of slots) dirtySlots.add(slot)
        markUnsaved(slots, !accepted)
      })
    const isChoice = (slot: string) => hasChoices(keyOf(slot))
    sent = Promise.all([
      sent,
      save('POST', [...flushed].filter(slot => !isChoice(slot))),
      save('PATCH', [...flushed].filter(isChoice)),
    ])
  }
  // Sends a change still waiting for its debounce, and resolves once every save
  // has its answer. ConfigModal waits for it before it reads the file: text read
  // before the change landed doesn't have it, and saving that text took it back.
  async function settled() {
    await ready
    await tick() // a change made just now has its snapshot
    flush()
    await sent
  }
  // Flush on unload so a mid-drag close doesn't lose the last 500ms of writes.
  // saveLocal (sync localStorage) is the one that matters here — saveRemote
  // fire-and-forgets into a dying page but localStorage is durable.
  addEventListener('beforeunload', flush)

  // Cross-tab sync. The `storage` event fires in OTHER tabs when localStorage
  // changes (never in the writing tab). Without this, two tabs diverge until
  // reload. `suppressSave` stops the effect from echoing the incoming write
  // back out — the other tab already persisted it, and an unconditional echo
  // would ping-pong between tabs at 500ms intervals.
  let suppressSave = false
  addEventListener('storage', (e) => {
    if (e.key !== STORAGE_KEY || !e.newValue) return
    try {
      const incoming = JSON.parse(e.newValue) as Partial<Config>
      suppressSave = true
      for (const k of Object.keys(defaults) as (keyof Config)[]) {
        if (k in incoming && incoming[k] !== undefined) {
          applyKey(k, incoming[k] as Config[typeof k])
        }
      }
    } catch { /* malformed — leave state as-is */ }
  })
  $effect.root(() => {
    $effect(() => {
      const snap = $state.snapshot(state)
      if (!hydrated) return
      if (suppressSave) {
        suppressSave = false
        // Drop any pending write too — it holds a PRE-sync snapshot. Letting
        // it flush would regress the other tab's change and trigger the echo
        // we're here to prevent. Easy to hit during panel-resize drags
        // (60 writes/s into a 500ms window). Dirty slots go with it: the other
        // tab's write already persisted the merged view of those.
        clearTimeout(saveTimer)
        pendingSnap = undefined
        dirtySlots.clear()
        return
      }
      // Debounce BOTH saves. Panel-resize drags set revisionPanelWidth on
      // every mousemove (~60×/s) — 60 sync localStorage.setItem/sec is jank,
      // 60 POST/sec each doing read-merge-write-rename on disk is worse.
      pendingSnap = snap
      clearTimeout(saveTimer)
      saveTimer = setTimeout(flush, 500)
    })
  })

  // All public setters go through setKey (state write + dirty mark) so the
  // debounced flush knows which keys this instance actually changed.
  return {
    get theme() { return state.theme },
    set theme(v: Config['theme']) { setKey('theme', v) },

    get splitView() { return state.splitView },
    set splitView(v: boolean) { setKey('splitView', v) },

    // Getter clamps so every read site (CSS var, palette label, ±1 arithmetic)
    // sees a sane value regardless of how it was loaded — applyKey/loadLocal
    // write state directly, bypassing the setter. Number() coerces "14" and
    // rejects "14px"/{} → NaN → default.
    get fontSize() {
      const n = Number(state.fontSize)
      return Number.isFinite(n)
        ? Math.min(FONT_SIZE_MAX, Math.max(FONT_SIZE_MIN, n))
        : FONT_SIZE_DEFAULT
    },
    set fontSize(v: number) { setKey('fontSize', v) },

    get fontUI() { return state.fontUI },
    set fontUI(v: string) { setKey('fontUI', v) },

    get fontMono() { return state.fontMono },
    set fontMono(v: string) { setKey('fontMono', v) },

    get fontMdBody() { return state.fontMdBody },
    set fontMdBody(v: string) { setKey('fontMdBody', v) },

    get fontMdHeading() { return state.fontMdHeading },
    set fontMdHeading(v: string) { setKey('fontMdHeading', v) },

    get fontMdDisplay() { return state.fontMdDisplay },
    set fontMdDisplay(v: string) { setKey('fontMdDisplay', v) },

    get fontMdCode() { return state.fontMdCode },
    set fontMdCode(v: string) { setKey('fontMdCode', v) },

    get revisionPanelWidth() { return state.revisionPanelWidth },
    set revisionPanelWidth(v: number) { setKey('revisionPanelWidth', v) },

    get evologPanelHeight() { return state.evologPanelHeight },
    set evologPanelHeight(v: number) { setKey('evologPanelHeight', v) },

    get tutorialVersion() { return state.tutorialVersion },
    set tutorialVersion(v: string) { setKey('tutorialVersion', v) },

    get editorArgs() { return state.editorArgs },
    set editorArgs(v: string[]) { setKey('editorArgs', v) },

    get editorArgsRemote() { return state.editorArgsRemote },
    set editorArgsRemote(v: string[]) { setKey('editorArgsRemote', v) },

    get remoteVisibility() { return state.remoteVisibility },
    set remoteVisibility(v: RemoteVisibilityByRepo) { setKey('remoteVisibility', v) },

    get hiddenCommentAuthors() { return state.hiddenCommentAuthors },
    set hiddenCommentAuthors(v: string[]) { setKey('hiddenCommentAuthors', v) },

    /** Back-compat surface: recentActions moved to the machine-state store
     *  (state.json via /api/state/recent-actions; see recent-actions.svelte.ts).
     *  These delegate so existing readers/writers keep working — the value is
     *  NOT part of the config save path and never reaches config.json. */
    get recentActions(): RecentActionsState { return recentActionsStore.all },
    set recentActions(v: RecentActionsState) { recentActionsStore.all = v },

    /** Resolves when the remote config has been loaded and merged. Callers that
     *  need the "real" config (not just localStorage defaults) should await this
     *  before reading — e.g., the tutorial/what's-new check. */
    ready,

    /** Take over the parsed text of a config.json the user just saved whole
     *  (ConfigModal), so its values apply without a reload — and the keys it no
     *  longer has go back to their defaults. `opened` is the parsed text the
     *  editor started from: it tells a deleted key from one that was never there. */
    applySavedFile,

    settled,

    /** Non-null when the on-disk config has a JSONC syntax error (422 from
     *  /api/config). App wires this into MessageBar so the user gets a warning
     *  with "Edit config" action instead of silently reseeding. */
    get lastError() { return lastError },

    /** Non-null when a save was refused because the config file is read-only
     *  (409 config_read_only): the server's message names the file and where
     *  to make the change instead. App shows it until dismissReadOnly(). */
    get readOnlyError() { return readOnlyError },
    dismissReadOnly() {
      readOnlyDismissed = true
      readOnlyError = null
    },

    get choicesRefused() { return choicesRefused },
    dismissChoicesRefused() {
      choicesRefusedDismissed = true
      choicesRefused = false
    },
  }
}

export const config = createConfig()
