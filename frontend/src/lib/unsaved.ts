// Who holds unsaved work, and what would destroy it.
//
// Every surface with an edit buffer registers here for as long as it is mounted;
// every action that unmounts buffers asks confirmDiscard() first. Before this each
// exit had its own confirm() or none: five editors, two guarded exits.

import { getContext, setContext, onDestroy, tick } from 'svelte'
import { isTextField } from './keyboard-gate'

/** What the user is about to do, weakest first. Each destroys everything the one
 *  before it does. */
export type Leave = 'selection' | 'view' | 'tab'
const RANK: Record<Leave, number> = { selection: 0, view: 1, tab: 2 }

export interface UnsavedSource {
  /** Shown in the prompt: "Discard unsaved changes to <label>?" */
  label: () => string
  /** Weakest action that destroys this buffer. */
  lostOn: Leave
  dirty: () => boolean
}

export interface UnsavedHandle {
  /** The buffer changed again — a previously accepted discard no longer covers it. */
  touch(): void
  /** True when discarding THIS buffer alone may proceed (its Cancel): clean, or
   *  the user agreed. Same prompt as the registry's. */
  confirmDiscard(): boolean
  dispose(): void
}

/** An editor that was asked for and has yet to take its place: its text is being
 *  read, or its code loaded. TypeAhead.svelte stands in for it and holds the
 *  focus, so what is typed meanwhile is text from the first key on. */
export interface OnItsWay {
  /** Which editor (EDITOR_KEY): what arrived() names. */
  readonly key: string
  /** Shown to the user, there and in the discard prompt. */
  readonly label: string
  /** What was typed so far. */
  typed: string
  /** Its stand-in takes the focus: just asked for, or back in front because the one
   *  that had the focus failed. Else one that comes back to the front leaves it. */
  asked: boolean
}
/** What a mounted editor lets the text typed ahead of it do. */
export interface Arrival { focus: () => void; insert: (text: string) => void }
export const EDITOR_KEY = { description: 'description', file: (path: string) => `file:${path}` }

export interface Unsaved {
  register(s: UnsavedSource): UnsavedHandle
  /** Would `leave` destroy anything? Imperative — not reactive. */
  any(leave: Leave): boolean
  /** True when `leave` may proceed: nothing to lose, or the user agreed.
   *  `arriving`: the editor that is taking the place of the others, which isn't lost. */
  confirmDiscard(leave: Leave, arriving?: string): boolean
  /** True when dropping exactly these buffers may proceed, for an action that
   *  destroys some buffers but leaves the view (doc mode's Reload from disk).
   *  One prompt names the dirty ones. Like a handle's own confirmDiscard it
   *  leaves no "agreed" mark: the caller drops or resets them at once, and a
   *  buffer that lives on asks again next time. */
  confirmDiscardOf(handles: readonly (UnsavedHandle | null)[]): boolean
  /** Runs `work`, which reads what an editor on revision `id` opens with, and
   *  resolves with whether it opened. Until it has arrived() that editor is on its
   *  way, and whatever would take an open one away has to wait for it too: the user
   *  may type already. A confirmed confirmDiscard ends that (they went elsewhere),
   *  and so does callOff: `wanted` is false from then on, and nothing may open.
   *  Without `editor`, no editor is expected (Ours, Doc): nothing takes the keys.
   *  When it doesn't open, text typed for it stays in the stand-in, and the next try
   *  for the same editor goes on with it. */
  opening(id: string, work: (wanted: () => boolean) => Promise<boolean>, editor?: { key: string; label: string }): Promise<void>
  /** The editor `key` is on the page: it takes the focus, unless the user is in
   *  another text field or something `covers` it, then the text typed in its
   *  stand-in. False when it wasn't on its way (a remount): then nothing happens.
   *  Until it has `left`, asking for it again gives it both the same way. */
  arrived(key: string, editor: Arrival): boolean
  left(editor: Arrival): void
  /** Escape for the editor on its way, asking first if text was typed for it.
   *  False when there is none. */
  callOff(): boolean
  /** Is an editor on its way for revision `id`? Imperative, not reactive. */
  isOpening(id: string): boolean
}

export function createUnsaved(opts: {
  onRelease?: () => void
  /** The editor on its way that has the keys, the one asked for last; null = none.
   *  `failed`: it isn't coming, and is only here for the text typed for it. */
  onItsWay?: (editor: OnItsWay | null, failed: boolean) => void
  /** Asked when an editor that has the keys arrives: true when something above it
   *  has them now, and gives them to `editor` once it closes. */
  covers?: (editor: { focus: () => void }) => boolean
} = {}): Unsaved {
  const sources = new Map<UnsavedSource, { discarded: boolean }>()
  const sourceOf = new WeakMap<UnsavedHandle, UnsavedSource>()
  interface Opening { id: string; failed: boolean; editor?: OnItsWay; source?: UnsavedSource }
  const openings = new Set<Opening>()
  const there = new Map<string, Arrival>()
  const front = () => [...openings].findLast((o) => o.editor)
  const tell = () => { const o = front(); opts.onItsWay?.(o?.editor ?? null, !!o?.failed) }
  function end(o: Opening) {
    openings.delete(o)
    if (o.source) sources.delete(o.source)
    tell()
  }
  function handOver(key: string, editor: Arrival): boolean {
    const mine = [...openings].filter((o) => o.editor?.key === key)
    if (mine.length === 0) return false
    const at = document.activeElement
    // The focus first: it ends a composition (IME) in the stand-in, whose text then counts.
    if (mine.includes(front()!) && !opts.covers?.(editor) && (!isTextField(at) || at!.closest('.type-ahead'))) editor.focus()
    const typed = mine.map((o) => o.editor!.typed).join('')
    mine.forEach(end)
    if (typed) editor.insert(typed)
    return true
  }
  const atRisk = (leave: Leave) => [...sources].filter(([s, st]) =>
    !st.discarded && RANK[s.lostOn] <= RANK[leave] && s.dirty())
  const ask = (labels: string[]) => confirm(`Discard unsaved changes to ${labels.join(', ')}?`)

  return {
    register(s) {
      const st = { discarded: false }
      sources.set(s, st)
      const h: UnsavedHandle = {
        touch() { st.discarded = false },
        confirmDiscard: () => st.discarded || !s.dirty() || ask([s.label()]),
        dispose() { if (sources.delete(s)) opts.onRelease?.() },
      }
      sourceOf.set(h, s)
      return h
    },
    any: (leave) => atRisk(leave).length > 0,
    confirmDiscard(leave, arriving) {
      const stays = [...openings].filter((o) => arriving !== undefined && o.editor?.key === arriving)
      const lost = atRisk(leave).filter(([s]) => !stays.some((o) => o.source === s))
      if (lost.length > 0 && !ask(lost.map(([s]) => s.label()))) return false
      for (const o of openings) if (!stays.includes(o)) end(o)
      // Agreed to: the action that follows may take a moment to unmount them.
      for (const [, st] of lost) st.discarded = true
      return true
    },
    confirmDiscardOf(handles) {
      const lost = handles.flatMap((h) => {
        const s = h && sourceOf.get(h)
        const st = s && sources.get(s)
        return s && st && !st.discarded && s.dirty() ? [s] : []
      })
      return lost.length === 0 || ask(lost.map((s) => s.label()))
    },
    async opening(id, work, editor) {
      const o: Opening = { id, failed: false }
      if (editor) {
        const kept = [...openings].find((k) => k.failed && k.editor!.key === editor.key)
        const e = o.editor = { ...editor, typed: kept?.editor!.typed ?? '', asked: true }
        if (kept) { openings.delete(kept); sources.delete(kept.source!) }
        o.source = { label: () => e.label, lostOn: 'selection', dirty: () => e.typed !== '' }
        sources.set(o.source, { discarded: false })
      }
      openings.add(o)
      tell()
      let opened = false
      try {
        opened = await work(() => openings.has(o))
        // One that was there already doesn't mount again; one that it replaces goes first.
        if (opened && editor) {
          await tick()
          const e = openings.has(o) && there.get(editor.key)
          if (e) handOver(editor.key, e)
        }
      } finally {
        if (openings.has(o) && !(opened && editor)) {
          if (o.editor?.typed) { o.failed = true; tell() }
          else {
            const typing = o === front() && document.activeElement?.closest('.type-ahead')
            openings.delete(o)
            // Typing goes on in the text kept for another editor, not as shortcuts beside it.
            if (typing && front()) front()!.editor!.asked = true
            end(o)
          }
        }
        if (!opened) opts.onRelease?.() // an open one says so itself, when it closes
      }
    },
    arrived(key, editor) {
      there.set(key, editor)
      return handOver(key, editor)
    },
    left(editor) {
      for (const [key, e] of there) if (e === editor) there.delete(key)
    },
    callOff() {
      const o = front()
      if (!o) return false
      if (o.editor!.typed === '' || ask([o.editor!.label])) {
        end(o)
        opts.onRelease?.()
      }
      return true
    },
    isOpening: (id) => [...openings].some((o) => o.id === id),
  }
}

/** `arrived`'s editor, for a plain text field: the text goes in where the caret is,
 *  as if it had been typed there. */
export const textareaArrival = (el: HTMLTextAreaElement): Arrival => ({
  focus: () => el.focus(),
  insert(text: string) {
    // The browser's own way to type it, which undo takes back; it needs the focus.
    if (document.activeElement === el && document.execCommand?.('insertText', false, text)) return
    el.setRangeText(text, el.selectionStart, el.selectionEnd, 'end')
    el.dispatchEvent(new Event('input', { bubbles: true }))
  },
})

export const UNSAVED_KEY = Symbol('unsaved')
export const provideUnsaved = (u: Unsaved) => setContext(UNSAVED_KEY, u)

/** Register the calling component's buffer until it unmounts. No-op handle when no
 *  registry is provided (isolated component tests). */
export function registerUnsaved(s: UnsavedSource): UnsavedHandle {
  const handle = getContext<Unsaved | undefined>(UNSAVED_KEY)?.register(s) ?? { touch() {}, confirmDiscard: () => true, dispose() {} }
  onDestroy(() => handle.dispose())
  return handle
}
/** The registry itself, for components that perform a destroying action. */
export const useUnsaved = (): Unsaved | undefined => getContext<Unsaved | undefined>(UNSAVED_KEY)
