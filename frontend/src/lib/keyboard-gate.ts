// Gate-priority router for the global keydown handler. Extracted from
// App.svelte so the ORDER can be table-tested — gate placement has been the
// highest-regression surface (bug_005 merge-Escape, bug_030 Cmd+F-behind-
// overlay, the inlineMode-leaks-into-rebase class).
//
// The router encodes ORDER only. Handlers encode their own entry conditions
// and return whether they handled the key. "Try X, fall through if not" is
// the shape — a pure state→target function would have to duplicate each
// handler's entry predicate, which drifts.

export type ActiveView = 'log' | 'branches' | 'merge' | 'doc'

/** Is this keydown a chord (Ctrl/⌘/Alt + key) rather than a plain key? A
 *  chord must never run a single-key binding. The one rule for every
 *  keyboard surface — call this, don't re-spell `e.ctrlKey || e.metaKey …`.
 *
 *  Ctrl and ⌘ always chord. Alt chords unless it TYPED a symbol: macOS
 *  layouts type punctuation with Option (German Option+L = `@`, Option+5/6
 *  = `[` `]`, Option+7 = `|`, Option+8/9 = `{` `}`), and those keys must
 *  still reach their bindings. So Alt + one character that isn't an ASCII
 *  letter or digit is that character. Alt + an ASCII letter or digit is a
 *  chord: Option never types one (Option+F is `ƒ`, Option+U a dead key),
 *  while on Windows and Linux Alt leaves the key alone — Alt+P arrives as
 *  `p` and would push. Alt+Space is a chord for the same reason (Option+
 *  Space types a no-break space, never ' '). Alt + a named key (Enter,
 *  ArrowLeft, Dead) is a chord too; no layout types those.
 *
 *  AltGraph (`getModifierState('AltGraph')`) gets the same rule as Alt:
 *  AltGraph + one character that isn't an ASCII letter, digit or space is
 *  that character; AltGraph + a letter, digit, Space or named key is a
 *  chord. Windows implements AltGr as Ctrl+Alt, but browsers report it as
 *  AltGraph with ctrlKey and altKey CLEARED, in two cases:
 *  - every key while the physical AltGr (right Alt) is held on a layout
 *    that has AltGr, whether or not the key types anything; a key with no
 *    AltGr character falls back to its plain value (Chromium
 *    events_win_utils.cc GetModifiersFromKeyState + platform_key_map_win.cc
 *    DomKeyFromKeyboardCodeImpl; Firefox KeyboardLayout.cpp
 *    ModifierKeyState::Update, bug 1596916);
 *  - left Ctrl + left Alt + a key that types a character on the layout
 *    (Chromium ReplaceControlAndAltWithAltGraph; Firefox bug 900750).
 *  So German AltGr+Q arrives as `@` + AltGraph (the symbol: reaches `@`),
 *  and German AltGr+P, which types nothing, as `p` + AltGraph (a chord:
 *  without this it would push). Linux AltGr (ISO_Level3_Shift) reports
 *  AltGraph too. Left Ctrl + left Alt + a key that types nothing (any key
 *  on a US layout) keeps both flags: a chord via ctrlKey. Never add a
 *  ctrlKey && altKey "AltGr" exception — it only lets real Ctrl+Alt chords
 *  through.
 *
 *  Cost, accepted on purpose: a layout that types an ASCII letter or digit
 *  ONLY through AltGr loses that key's binding. In xkb (Linux) these include
 *  the default Lithuanian `lt` (the digit row types ą č ę ė į …, AltGr the
 *  digits: views/drawers 1–5, GitModal's push-bookmark 1–9), Indic, Persian,
 *  Arabic-digit and Kazakh-ext layouts (digits), and Hausa (d m w), Turkmen
 *  (c v), Ewe (c j), Esperanto, Sámi, Lithuanian IBM, Latvian adapted (w),
 *  whose key types a letter with a diacritic and AltGr the plain letter.
 *  No rule gives those back without reopening AltGr+P, because the events
 *  are identical: Lithuanian AltGr+1 types `1`, German AltGr+1 on Windows
 *  types nothing and falls back to `1`; Hausa AltGr+D types `d`, German
 *  AltGr+D falls back to `d`, same `code` too (and on AZERTY a
 *  fallback's `code` doesn't even match: Windows French AltGr+A arrives as
 *  `a` on KeyQ). Exempting digits alone isn't safe either — GitModal's 1–9
 *  push a bookmark at once.
 *  Those users still have the numpad, O/E for the drawers and the toolbar.
 *
 *  Known gap: on Windows/Linux, Alt+`[` arrives as `[` and still steps a
 *  hunk — indistinguishable from Option-typed `[` without sniffing the
 *  platform, and harmless. */
export function isChord(
  e: Pick<KeyboardEvent, 'key' | 'ctrlKey' | 'metaKey' | 'altKey'> & Partial<Pick<KeyboardEvent, 'getModifierState'>>,
): boolean {
  if (e.ctrlKey || e.metaKey) return true
  if (!e.altKey && !e.getModifierState?.('AltGraph')) return false
  const typedSymbol = [...e.key].length === 1 && !/^[a-z0-9 ]$/i.test(e.key)
  return !typedSymbol
}

/** Is `t` somewhere that takes keys as input? No single-key binding runs there. */
export function isInInput(t: Element): boolean {
  return t.tagName === 'INPUT' || t.tagName === 'TEXTAREA' || (t as HTMLElement).isContentEditable || !!t.closest('.cm-editor')
}
/** The same, for text: not a checkbox, a slider and the like. */
export function isTextField(t: Element | null): boolean {
  return !!t && isInInput(t) && !(t instanceof HTMLInputElement && /^(checkbox|radio|range|button|submit|color|file)$/.test(t.type))
}

/** How soon after a letter typed in a text field a key still belongs to it. Longer
 *  than the gap between two letters of steady typing, shorter than the pause before
 *  a deliberate shortcut. */
export const STRAY_KEY_MS = 1000
const NOT_A_KEY = new Set(['Shift', 'Control', 'Alt', 'AltGraph', 'Meta', 'CapsLock', 'Dead', 'Process', 'Unidentified'])

/** The last line of defence for typing: when a text field goes while someone types
 *  in it, whatever took it, the letters typed on must not run as shortcuts (`n`, `u`
 *  and `p` make a revision, undo and push). No reload should take a field away (App's
 *  idInEdit); this is for the way that nobody thought of.
 *
 *  A key that types goes nowhere when it arrives outside every text field within
 *  STRAY_KEY_MS of the last one typed inside one, and so does the next: a pause ends
 *  it. So does anything a person leaves a field by: Escape, Tab, an arrow, a chord,
 *  Enter in a one-line field, a press of the mouse.
 *
 *  Installed once, by AppShell: it has to outlive the App of a tab. */
export function guardStrayKeys(): () => void {
  let typedAt = -Infinity
  const keydown = (e: KeyboardEvent) => {
    if (NOT_A_KEY.has(e.key) || e.isComposing) return
    const target = e.target instanceof Element ? e.target : null
    const inField = isTextField(target)
    const types = !isChord(e) && ([...e.key].length === 1 || e.key === 'Backspace' || e.key === 'Delete' || e.key === 'Enter')
    if (!types || (inField && e.key === 'Enter' && target!.tagName === 'INPUT')) { typedAt = -Infinity; return }
    const stray = !inField && e.timeStamp - typedAt < STRAY_KEY_MS
    if (inField || stray) typedAt = e.timeStamp
    if (!stray) return
    e.preventDefault()
    e.stopImmediatePropagation()
  }
  const pointerdown = () => { typedAt = -Infinity }
  window.addEventListener('keydown', keydown, true)
  window.addEventListener('pointerdown', pointerdown, true)
  return () => {
    window.removeEventListener('keydown', keydown, true)
    window.removeEventListener('pointerdown', pointerdown, true)
  }
}

export interface GateCtx {
  key: string
  /** isChord(e) — Ctrl/⌘, or Alt/AltGraph that didn't type a symbol. */
  hasModifier: boolean
  inInput: boolean
  /** e.defaultPrevented at dispatch time — element-level onkeydown may have
   *  already handled (BookmarksPanel, MergePanel swallowKeydown). */
  defaultPrevented: boolean
  fileHistoryOpen: boolean
  anyModalOpen: boolean
  inlineMode: boolean
  activeView: ActiveView
}

/** Handlers return `true` if they consumed the key. `void` handlers are
 *  terminal — nothing falls through past them. */
export interface GateHandlers {
  globalOverrides(): boolean
  /** Escape for a layer drawn in the diff panel that has lost focus (the
   *  description editor, a review comment, the compare picker, the search
   *  results list): close the topmost one. BEFORE inlineCommit — those
   *  layers sit above an inline mode, and in the log view above the escape
   *  stack's drawers and checks. */
  diffLayerEscape(): boolean
  inlineCommit(): boolean
  /** Ctrl+e/y/d/u diff-pane scroll. AFTER inInput (Ctrl+E is readline
   *  end-of-line in text fields), BEFORE hasModifier passthrough. */
  diffScroll(): boolean
  delegateFileHistory(): boolean
  inlineNav(): void
  /** Escape behind a modal whose own handler didn't take it (it isn't
   *  focused). Closes the topmost modal, so the swallow gate below can't
   *  leave the keyboard dead. */
  modalEscape(): void
  /** Delegate to branches-panel key handler; return true if consumed. Unlike
   *  the other delegates, BookmarksPanel signals via e.preventDefault() not a
   *  return value (it's dual-wired as element onkeydown). */
  delegateBranches(): boolean
  /** Exit merge view. */
  mergeEscape(): void
  delegateConflictQueue(): boolean
  docEscape(): void
  docKeys(): boolean
  escapeStack(): void
  globalKeys(): boolean
  logKeys(): void
}

// Ordering is load-bearing. Each gate's placement is deliberate:
//   - globalOverrides (Cmd+K/F) BEFORE inInput: work inside text fields.
//     Also before the modal gate, so the handler checks anyModalOpen itself
//     (Cmd+F behind a dialog would open the diff search beneath it).
//   - inlineCommit BEFORE inInput: FileSelectionPanel holds focus during
//     squash/split; Enter still executes. (cm-editor sub-filter inside.)
//     But never behind a modal/overlay: Enter there means "open this item",
//     and must not run the rebase the user left pending underneath.
//   - hasModifier AFTER globalOverrides: Cmd+C etc. pass through to browser.
//   - A handled Escape (defaultPrevented) stops right after globalOverrides:
//     one Escape closes one layer. A focused layer's own handler runs before
//     this window router and preventDefault()s the Escape it acted on; by the
//     time we run, that layer is already closed, so every gate below would
//     see the layer BENEATH it (inline mode, drawer, checks) and close that
//     too. Anything that closes on Escape outside this router must
//     preventDefault() so the router knows.
//   - diffLayerEscape BEFORE inlineCommit, never behind a modal or from a
//     text field: a layer drawn in the diff panel that lost focus (a click
//     on a row or the diff moves focus out of it) sits above the mode, the
//     drawers and the checks, so the first Escape closes it, not them. A
//     text field handles its own Escape (inInput below), as before.
//   - modalEscape at the modal swallow gate: the unfocused case — no layer's
//     own handler took the Escape, so close the modal that lost focus.
//   - inlineNav swallows EVERYTHING: no normal-mode keys leak into modes.
export function routeKeydown(c: GateCtx, h: GateHandlers): void {
  if (h.globalOverrides()) return
  if (c.key === 'Escape' && c.defaultPrevented) return
  if (c.key === 'Escape' && !c.anyModalOpen && !c.inInput && h.diffLayerEscape()) return
  if (!c.anyModalOpen && h.inlineCommit()) return
  if (c.inInput) return
  if (h.diffScroll()) return
  if (c.hasModifier) return
  if (c.fileHistoryOpen && h.delegateFileHistory()) return
  if (c.anyModalOpen) {
    if (c.key === 'Escape') h.modalEscape()
    return
  }
  if (c.inlineMode) return h.inlineNav()
  if (c.activeView === 'branches') {
    if (c.defaultPrevented) return
    if (h.delegateBranches()) return
    if (h.globalKeys()) return
    // Fall through to logKeys so Space/@/n etc work on the still-visible
    // RevisionGraph. j/k conflict is moot — BookmarksPanel claims those via
    // preventDefault() so they never reach here.
    h.logKeys()
    return
  }
  if (c.activeView === 'merge') {
    if (c.defaultPrevented) return
    if (c.key === 'Escape') return h.mergeEscape()
    if (h.delegateConflictQueue()) return
    h.globalKeys()
    return
  }
  if (c.activeView === 'doc') {
    if (c.defaultPrevented) return
    if (c.key === 'Escape') return h.docEscape()
    if (h.docKeys()) return
    h.globalKeys()
    return
  }
  // activeView === 'log' by exhaustion — branches/merge/doc returned above.
  if (c.key === 'Escape') return h.escapeStack()
  if (h.globalKeys()) return
  h.logKeys()
}
