import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { readdirSync, readFileSync } from 'node:fs'
import { routeKeydown, isChord, guardStrayKeys, STRAY_KEY_MS, type GateCtx, type GateHandlers } from './keyboard-gate'

// Spy-handler harness: each handler records its name when called. `handled`
// maps handler-name → return value so tests can model "X doesn't handle,
// falls through to Y".
function harness(handled: Partial<Record<keyof GateHandlers, boolean>> = {}) {
  const calls: string[] = []
  const spy = <K extends keyof GateHandlers>(name: K): GateHandlers[K] =>
    (() => { calls.push(name); return handled[name] ?? false }) as GateHandlers[K]
  const h: GateHandlers = {
    globalOverrides: spy('globalOverrides'),
    diffLayerEscape: spy('diffLayerEscape'),
    inlineCommit: spy('inlineCommit'),
    diffScroll: spy('diffScroll'),
    delegateFileHistory: spy('delegateFileHistory'),
    inlineNav: spy('inlineNav'),
    modalEscape: spy('modalEscape'),
    delegateBranches: spy('delegateBranches'),
    mergeEscape: spy('mergeEscape'),
    delegateConflictQueue: spy('delegateConflictQueue'),
    docEscape: spy('docEscape'),
    docKeys: spy('docKeys'),
    escapeStack: spy('escapeStack'),
    globalKeys: spy('globalKeys'),
    logKeys: spy('logKeys'),
  }
  return { h, calls }
}

const base: GateCtx = {
  key: 'j', hasModifier: false, inInput: false, defaultPrevented: false,
  fileHistoryOpen: false, anyModalOpen: false, inlineMode: false, activeView: 'log',
}

const ctx = (over: Partial<GateCtx>): GateCtx => ({ ...base, ...over })

// Try-handlers that fire before each swallow gate. PRE_INPUT = before inInput
// returns; PRE_MOD = before hasModifier returns (adds diffScroll, which sits
// between the two).
const PRE_INPUT = ['globalOverrides', 'inlineCommit']
const PRE_MOD = [...PRE_INPUT, 'diffScroll']

describe('routeKeydown — gate priority', () => {
  // The ORDER invariants from the :1742-1750 comment. Each row asserts the
  // LAST handler called — earlier handlers in the chain return false (default).
  it.each<[string, Partial<GateCtx>, keyof GateHandlers]>([
    ['plain j in log view → logKeys', {}, 'logKeys'],
    ['j in branches → logKeys (delegate + globalKeys fall through)', { activeView: 'branches' }, 'logKeys'],
    ['j in merge → globalKeys (after delegate falls through)', { activeView: 'merge' }, 'globalKeys'],
    ['Escape in log → escapeStack', { key: 'Escape' }, 'escapeStack'],
    ['Escape in merge → mergeEscape (NOT escapeStack)', { key: 'Escape', activeView: 'merge' }, 'mergeEscape'],
    ['Escape in doc → docEscape (NOT escapeStack)', { key: 'Escape', activeView: 'doc' }, 'docEscape'],
    ['} in doc → globalKeys (docKeys falls through)', { key: '}', activeView: 'doc' }, 'globalKeys'],
    ['j in inline mode → inlineNav (swallows, never reaches logKeys)', { inlineMode: true }, 'inlineNav'],
  ])('%s', (_, over, terminal) => {
    const { h, calls } = harness()
    routeKeydown(ctx(over), h)
    expect(calls.at(-1)).toBe(terminal)
  })

  // Swallow gates — no handler called past the try-handlers.
  it.each<[string, Partial<GateCtx>, string[]]>([
    ['j in input → swallowed', { inInput: true }, PRE_INPUT],
    ['Cmd+j → swallowed (modifier passthrough)', { hasModifier: true }, PRE_MOD],
    ['j behind modal → swallowed', { anyModalOpen: true }, ['globalOverrides', 'diffScroll']],
    // Enter on a Files-overlay row must not run the rebase pending behind it.
    ['Enter behind modal in inline mode → never commits', { key: 'Enter', anyModalOpen: true, inlineMode: true }, ['globalOverrides', 'diffScroll']],
    // Escape the modal's own focused handler didn't take goes to modalEscape
    // (closes an unfocused panel) — and still never cancels the mode beneath.
    ['Escape behind modal in inline mode → modalEscape, never cancels the mode', { key: 'Escape', anyModalOpen: true, inlineMode: true }, ['globalOverrides', 'diffScroll', 'modalEscape']],
    ['Escape behind modal → modalEscape', { key: 'Escape', anyModalOpen: true }, ['globalOverrides', 'diffScroll', 'modalEscape']],
    // An Escape a focused layer already took (DivergencePanel, Oplog/Evolog
    // drawer) closed exactly that layer — nothing beneath may close too.
    ['Escape a focused modal already handled → swallowed', { key: 'Escape', anyModalOpen: true, defaultPrevented: true }, ['globalOverrides']],
    ['Escape already handled, inline mode beneath → never cancels the mode', { key: 'Escape', inlineMode: true, defaultPrevented: true }, ['globalOverrides']],
    ['Escape already handled in log → never reaches escapeStack', { key: 'Escape', defaultPrevented: true }, ['globalOverrides']],
    ['j in branches with defaultPrevented → swallowed', { activeView: 'branches', defaultPrevented: true }, PRE_MOD],
    ['j in merge with defaultPrevented → swallowed', { activeView: 'merge', defaultPrevented: true }, PRE_MOD],
  ])('%s', (_, over, expected) => {
    const { h, calls } = harness()
    routeKeydown(ctx(over), h)
    expect(calls).toEqual(expected)
  })

  // The load-bearing orderings — these are the regression locks.
  describe('ordering invariants', () => {
    it('docKeys BEFORE globalKeys — }/{ handled in doc, never reaches view-switch', () => {
      const { h, calls } = harness({ docKeys: true })
      routeKeydown(ctx({ key: '}', activeView: 'doc' }), h)
      expect(calls.at(-1)).toBe('docKeys')
      expect(calls).not.toContain('globalKeys')
    })

    it('globalOverrides BEFORE inInput — Cmd+K works in text fields', () => {
      const { h, calls } = harness({ globalOverrides: true })
      routeKeydown(ctx({ hasModifier: true, key: 'k', inInput: true }), h)
      expect(calls).toEqual(['globalOverrides'])
    })

    it('inlineCommit BEFORE inInput — Enter executes squash while FileSelectionPanel focused', () => {
      const { h, calls } = harness({ inlineCommit: true })
      routeKeydown(ctx({ key: 'Enter', inInput: true, inlineMode: true }), h)
      expect(calls).toEqual(['globalOverrides', 'inlineCommit'])
    })

    // A diff-panel layer that lost focus (review comment, compare picker,
    // search results, description editor) sits above the mode and the
    // drawers: the first Escape closes it and nothing beneath.
    it('diffLayerEscape BEFORE inlineCommit — Escape closes an unfocused comment, not the mode', () => {
      const { h, calls } = harness({ diffLayerEscape: true, inlineCommit: true })
      routeKeydown(ctx({ key: 'Escape', inlineMode: true }), h)
      expect(calls).toEqual(['globalOverrides', 'diffLayerEscape'])
    })

    it('diffLayerEscape BEFORE escapeStack — Escape closes the search results, not the drawer', () => {
      const { h, calls } = harness({ diffLayerEscape: true })
      routeKeydown(ctx({ key: 'Escape' }), h)
      expect(calls).toEqual(['globalOverrides', 'diffLayerEscape'])
    })

    it('with no diff-panel layer open, Escape in an inline mode still cancels it', () => {
      const { h, calls } = harness({ inlineCommit: true })
      routeKeydown(ctx({ key: 'Escape', inlineMode: true }), h)
      expect(calls).toEqual(['globalOverrides', 'diffLayerEscape', 'inlineCommit'])
    })

    it.each<[string, Partial<GateCtx>]>([
      ['from a text field (it handles its own Escape)', { inInput: true, inlineMode: true }],
      ['behind a modal (the modal is above it)', { anyModalOpen: true, inlineMode: true }],
      ['already handled by a focused layer', { defaultPrevented: true, inlineMode: true }],
    ])('diffLayerEscape is not consulted %s', (_, over) => {
      const { h, calls } = harness({ diffLayerEscape: true })
      routeKeydown(ctx({ key: 'Escape', ...over }), h)
      expect(calls).not.toContain('diffLayerEscape')
    })

    it('diffLayerEscape only for Escape — Enter in an inline mode commits', () => {
      const { h, calls } = harness({ diffLayerEscape: true, inlineCommit: true })
      routeKeydown(ctx({ key: 'Enter', inlineMode: true }), h)
      expect(calls).toEqual(['globalOverrides', 'inlineCommit'])
    })

    it('hasModifier AFTER globalOverrides — Cmd+C passes through to browser', () => {
      const { h, calls } = harness()
      routeKeydown(ctx({ hasModifier: true, key: 'c' }), h)
      expect(calls).toEqual(PRE_MOD)  // none handle → hasModifier swallows
    })

    it('diffScroll AFTER inInput — Ctrl+E in a text field is readline end-of-line, not diff scroll', () => {
      const { h, calls } = harness({ diffScroll: true })
      routeKeydown(ctx({ hasModifier: true, key: 'e', inInput: true }), h)
      expect(calls).toEqual(PRE_INPUT)
    })

    it('diffScroll BEFORE hasModifier — Ctrl+E claims the key instead of passthrough', () => {
      const { h, calls } = harness({ diffScroll: true })
      routeKeydown(ctx({ hasModifier: true, key: 'e' }), h)
      expect(calls.at(-1)).toBe('diffScroll')
    })

    it('inlineNav swallows EVERYTHING — t does not toggle theme in rebase mode', () => {
      const { h, calls } = harness()
      routeKeydown(ctx({ key: 't', inlineMode: true }), h)
      expect(calls.at(-1)).toBe('inlineNav')
      expect(calls).not.toContain('globalKeys')
    })

    it('fileHistory delegate BEFORE anyModalOpen — j/k work in overlay', () => {
      const { h, calls } = harness({ delegateFileHistory: true })
      routeKeydown(ctx({ fileHistoryOpen: true, anyModalOpen: true }), h)
      expect(calls.at(-1)).toBe('delegateFileHistory')
    })

    it('fileHistory delegate falls through to modal swallow on non-handled key', () => {
      const { h, calls } = harness({ delegateFileHistory: false })
      routeKeydown(ctx({ fileHistoryOpen: true, anyModalOpen: true }), h)
      expect(calls).toEqual(['globalOverrides', 'diffScroll', 'delegateFileHistory'])  // then swallowed
    })

    it('merge Escape BEFORE conflictQueue delegate — Escape always exits', () => {
      const { h, calls } = harness({ delegateConflictQueue: true })
      routeKeydown(ctx({ key: 'Escape', activeView: 'merge' }), h)
      expect(calls.at(-1)).toBe('mergeEscape')
      expect(calls).not.toContain('delegateConflictQueue')
    })

    it('branches delegate BEFORE globalKeys — d/f/t handled by panel, not theme-toggle', () => {
      const { h, calls } = harness({ delegateBranches: true })
      routeKeydown(ctx({ key: 't', activeView: 'branches' }), h)
      expect(calls.at(-1)).toBe('delegateBranches')
      expect(calls).not.toContain('globalKeys')
    })
  })

  describe('fall-through chains', () => {
    it('log view: globalKeys handles → logKeys NOT called', () => {
      const { h, calls } = harness({ globalKeys: true })
      routeKeydown(ctx({ key: '2' }), h)
      expect(calls.at(-1)).toBe('globalKeys')
      expect(calls).not.toContain('logKeys')
    })

    it('branches: delegate falls through → globalKeys → logKeys (Space on visible graph)', () => {
      const { h, calls } = harness()
      routeKeydown(ctx({ activeView: 'branches' }), h)
      expect(calls).toEqual([...PRE_MOD, 'delegateBranches', 'globalKeys', 'logKeys'])
    })

    it('branches: globalKeys handles → logKeys NOT called', () => {
      const { h, calls } = harness({ globalKeys: true })
      routeKeydown(ctx({ key: '2', activeView: 'branches' }), h)
      expect(calls.at(-1)).toBe('globalKeys')
      expect(calls).not.toContain('logKeys')
    })

    it('merge: delegate falls through → globalKeys terminal', () => {
      const { h, calls } = harness()
      routeKeydown(ctx({ activeView: 'merge' }), h)
      expect(calls).toEqual([...PRE_MOD, 'delegateConflictQueue', 'globalKeys'])
    })
  })
})

describe('isChord', () => {
  const k = (key: string, m: { ctrlKey?: boolean; metaKey?: boolean; altKey?: boolean } = {}) =>
    isChord({ key, ctrlKey: false, metaKey: false, altKey: false, ...m })

  it.each([
    // Plain keys and Shift are never chords.
    ['p', {}, false], ['P', {}, false], ['@', {}, false], ['Enter', {}, false],
    // Ctrl and ⌘ always are, whatever the key.
    ['p', { ctrlKey: true }, true], ['k', { metaKey: true }, true], ['[', { metaKey: true }, true],
    ['Enter', { ctrlKey: true }, true],
    // Ctrl+Alt that types nothing (Ctrl+Alt+[ on a US layout) keeps both
    // flags: a chord. AltGr-typed symbols arrive with neither — see the
    // Windows AltGr tests in App.chords.test.ts.
    ['[', { ctrlKey: true, altKey: true }, true], ['@', { ctrlKey: true, altKey: true }, true],
    // Alt + an ASCII letter or digit: Windows/Linux Alt+P arrives as 'p'.
    ['p', { altKey: true }, true], ['U', { altKey: true }, true], ['4', { altKey: true }, true],
    // Alt + a named key: no layout types these.
    ['Enter', { altKey: true }, true], ['ArrowLeft', { altKey: true }, true],
    ['Escape', { altKey: true }, true], ['Dead', { altKey: true }, true],
    // Alt+Space: Option+Space types a no-break space, so ' ' with Alt is a chord.
    [' ', { altKey: true }, true], [' ', {}, false], ['\u00a0', { altKey: true }, false],
    // Alt + a symbol: Option-typed on macOS (German Option+L, Option+5..9).
    ['@', { altKey: true }, false], ['[', { altKey: true }, false], [']', { altKey: true }, false],
    ['{', { altKey: true }, false], ['}', { altKey: true }, false], ['|', { altKey: true }, false],
    // US Option+F / Option+P: non-ASCII letters reach no binding either way.
    ['ƒ', { altKey: true }, false], ['π', { altKey: true }, false],
  ] as const)('%s %o → %s', (key, mods, want) => {
    expect(k(key, mods)).toBe(want)
  })

  // AltGraph (Windows AltGr, Linux ISO_Level3_Shift) follows the Alt rule.
  const ag = (key: string) => isChord({
    key, ctrlKey: false, metaKey: false, altKey: false,
    getModifierState: (m: string) => m === 'AltGraph',
  })
  it.each([
    // German AltGr+Q/8/9/<, AltGr+E: the typed symbol, not a chord.
    ['@', false], ['[', false], ['}', false], ['|', false], ['€', false], ['ł', false],
    // Physical AltGr + a key that types nothing arrives as the bare key.
    // The `4` and `p` rows also pin the accepted cost (see isChord's comment):
    // a digit or letter that a layout types ONLY through AltGr stays a chord.
    // Linux Lithuanian AltGr+4 types `4`, the same event as German AltGr+4's
    // fallback on Windows. No digit exception: GitModal's 1–9 push a bookmark
    // at once.
    ['p', true], ['P', true], ['4', true], [' ', true], ['Enter', true], ['Dead', true],
  ] as const)('AltGraph + %s → %s', (key, want) => {
    expect(ag(key)).toBe(want)
  })
})

// CLAUDE.md: chords go through isChord, never a re-spelled
// `e.ctrlKey || e.metaKey || e.altKey` (#99's bookmark guards were written
// that way while isChord was in review, and drifted from it).
describe('no re-spelled chord checks', () => {
  // Ctrl, ⌘ and Alt OR-ed together (any order, any event name), or the
  // negated AND form, in code (comments may quote the rule). Not a negated
  // first flag (`!e.ctrlKey || e.metaKey || e.altKey || e.shiftKey` is App's
  // "Ctrl alone" check), and not a Shift alongside, before or after ("any
  // modifier", a different question).
  const F = String.raw`\w+\.(?:ctrlKey|metaKey|altKey)`
  const S = String.raw`\w+\.shiftKey`
  const respelled = [
    new RegExp(String.raw`(?<![!\w.])(?<!${S}\s*\|\|\s*)${F}\s*\|\|\s*${F}\s*\|\|\s*${F}(?!\s*\|\|\s*${S})`),
    new RegExp(String.raw`(?<!!${S}\s*&&\s*)!${F}\s*&&\s*!${F}\s*&&\s*!${F}(?!\s*&&\s*!${S})`),
  ]
  // Block comments, and line comments that don't start inside a URL (`://`),
  // in ONE pass so whichever opens first wins: a `/*` inside a `//` comment
  // (`// @lezer/*`) must not start a block that swallows code up to the next
  // `*/`. Strings aren't parsed — fine for a tripwire.
  const stripComments = (src: string) =>
    src.replace(/\/\*[\s\S]*?\*\/|(^|[^:])\/\/.*$/gm, (_m, p: string | undefined) => p ?? '')
  const isRespelled = (src: string) => respelled.some(r => r.test(stripComments(src)))
  const sources = readdirSync('src', { recursive: true })
    .filter(f => /\.(svelte|ts)$/.test(f) && !/\.test\.ts$/.test(f))

  it.each([
    ['if (e.ctrlKey || e.metaKey || e.altKey) return', true],
    ['if (ev.altKey || ev.ctrlKey || ev.metaKey) return', true],
    ['if (!e.ctrlKey && !e.metaKey && !e.altKey) act()', true],
    ['if (e.ctrlKey ||\n      e.metaKey || e.altKey) return', true],
    ["const u = 'https://x'; if (e.ctrlKey || e.metaKey || e.altKey) return", true],
    ['if (e.metaKey || e.ctrlKey) return', false],
    ['if (!e.ctrlKey || e.metaKey || e.altKey || e.shiftKey) return false', false],
    ['if (!e.ctrlKey || e.metaKey || e.shiftKey || e.altKey) return false', false],
    ['if (e.ctrlKey || e.metaKey || e.altKey || e.shiftKey) return', false],
    ['if (e.shiftKey || e.ctrlKey || e.metaKey || e.altKey) return', false],
    ['if (!e.shiftKey && !e.ctrlKey && !e.metaKey && !e.altKey) act()', false],
    ['// never re-spell e.ctrlKey || e.metaKey || e.altKey', false],
    ['/** never re-spell `e.ctrlKey || e.metaKey || e.altKey` */', false],
    // A `/*` inside a line comment opens no block: the code after it is scanned.
    ['// @lezer/* packages\nif (e.ctrlKey || e.metaKey || e.altKey) return\n/* x */', true],
  ] as const)('pattern: %j → %s', (src, want) => {
    expect(isRespelled(src)).toBe(want)
  })

  it('no source re-spells isChord', () => {
    expect(sources).toContain('App.svelte')
    const offenders = sources.filter(f => isRespelled(readFileSync(`src/${f}`, 'utf8')))
    expect(offenders).toEqual([])
  })
})

describe('guardStrayKeys', () => {
  let now = 0, off: () => void
  const ran = vi.fn()
  const shortcut = (e: Event) => ran((e as KeyboardEvent).key)
  beforeEach(() => {
    now = 1e6
    ran.mockClear()
    document.body.innerHTML = '<textarea></textarea><input id="line"><input id="check" type="checkbox"><div class="cm-editor"><div id="code"></div></div><button></button>'
    off = guardStrayKeys()
    window.addEventListener('keydown', shortcut)
  })
  afterEach(() => { off(); window.removeEventListener('keydown', shortcut); document.body.innerHTML = '' })
  /** A key at `on` (the page itself when null), `after` ms after the last. True: it went through. */
  function key(k: string, on: string | null, after = 80, mods: KeyboardEventInit = {}) {
    now += after
    const e = new KeyboardEvent('keydown', { key: k, bubbles: true, cancelable: true, ...mods })
    Object.defineProperty(e, 'timeStamp', { value: now })
    ran.mockClear()
    ;(on ? document.querySelector(on)! : document.body).dispatchEvent(e)
    expect(e.defaultPrevented).toBe(ran.mock.calls.length === 0)
    return ran.mock.calls.length === 1
  }

  it.each(['textarea', '#line', '#code'])('letters typed on after %s went do nothing, until a pause', at => {
    expect(key('a', at)).toBe(true)
    for (const k of ['n', 'u', 'P', ' ', 'Enter', 'Backspace', 'p']) expect(key(k, null, STRAY_KEY_MS - 1)).toBe(false)
    expect(key('n', null, STRAY_KEY_MS)).toBe(true)
    expect(key('u', null)).toBe(true)
  })

  it('a button that has the focus by then is not pressed', () => {
    key('a', 'textarea')
    expect(key(' ', 'button')).toBe(false)
  })

  it('holding Shift for a capital is part of typing', () => {
    key('a', 'textarea')
    expect(key('Shift', null)).toBe(true)
    expect(key('N', null)).toBe(false)
  })

  it.each<[string, KeyboardEventInit?]>([['Escape'], ['Tab'], ['ArrowDown'], ['Enter', { ctrlKey: true }], ['k', { metaKey: true }]])(
    'a field left by %s is left: the next key is a shortcut', (k, mods) => {
      key('a', 'textarea')
      expect(key(k, 'textarea', 80, mods)).toBe(true)
      expect(key('n', null)).toBe(true)
    })

  it('Enter submits a one-line field, and is a letter like any other in a longer one', () => {
    key('a', '#line'); key('Enter', '#line')
    expect(key('n', null)).toBe(true)
    key('a', 'textarea'); key('Enter', 'textarea')
    expect(key('n', null)).toBe(false)
  })

  it('so is one left by a press of the mouse', () => {
    key('a', 'textarea')
    document.body.dispatchEvent(new Event('pointerdown', { bubbles: true }))
    expect(key('n', null)).toBe(true)
  })

  it('Escape and chords get through right after the field went', () => {
    key('a', 'textarea')
    expect(key('Escape', null)).toBe(true)
    key('a', 'textarea')
    expect(key('k', null, 80, { ctrlKey: true })).toBe(true)
  })

  it('a checkbox and a shortcut are no typing', () => {
    expect(key(' ', '#check')).toBe(true)
    expect(key('j', null)).toBe(true)
    expect(key('j', null)).toBe(true)
  })
})
