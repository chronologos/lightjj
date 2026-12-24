// Who holds unsaved work, and what would destroy it.
//
// Every surface with an edit buffer registers here for as long as it is mounted;
// every action that unmounts buffers asks confirmDiscard() first. Before this each
// exit had its own confirm() or none: five editors, two guarded exits.

import { getContext, setContext, onDestroy } from 'svelte'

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

export interface Unsaved {
  register(s: UnsavedSource): UnsavedHandle
  /** Would `leave` destroy anything? Imperative — not reactive. */
  any(leave: Leave): boolean
  /** True when `leave` may proceed: nothing to lose, or the user agreed. */
  confirmDiscard(leave: Leave): boolean
  /** True when dropping exactly these buffers may proceed, for an action that
   *  destroys some buffers but leaves the view (doc mode's Reload from disk).
   *  One prompt names the dirty ones. Like a handle's own confirmDiscard it
   *  leaves no "agreed" mark: the caller drops or resets them at once, and a
   *  buffer that lives on asks again next time. */
  confirmDiscardOf(handles: readonly (UnsavedHandle | null)[]): boolean
  /** Runs `work`, which reads what an editor on revision `id` opens with, and
   *  resolves with whether it opened. Until then that editor is on its way, and
   *  whatever would take an open one away has to wait for it too: the user may
   *  type already. A confirmed confirmDiscard ends that: they went elsewhere. */
  opening(id: string, work: () => Promise<boolean>): Promise<void>
  /** Is an editor on its way for revision `id`? Imperative, not reactive. */
  isOpening(id: string): boolean
}

export function createUnsaved(opts: { onRelease?: () => void } = {}): Unsaved {
  const sources = new Map<UnsavedSource, { discarded: boolean }>()
  const sourceOf = new WeakMap<UnsavedHandle, UnsavedSource>()
  const openings = new Set<{ id: string }>()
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
    confirmDiscard(leave) {
      const lost = atRisk(leave)
      if (lost.length > 0 && !ask(lost.map(([s]) => s.label()))) return false
      openings.clear()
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
    async opening(id, work) {
      const o = { id }
      openings.add(o)
      let opened = false
      try { opened = await work() } finally {
        openings.delete(o)
        if (!opened) opts.onRelease?.() // an open one says so itself, when it closes
      }
    },
    isOpening: (id) => [...openings].some((o) => o.id === id),
  }
}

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
