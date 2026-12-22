// Shared test fixtures for divergence tests — imported by divergence.test.ts,
// divergence-strategy.test.ts, DivergencePanel.test.ts.
// DivergenceEntry has 12 required fields; every test redefining a builder
// violates DRY and makes field additions painful (miss one test file → type error).

import type { DivergenceEntry } from './api'
import type { DivergenceGroup } from './divergence'

/** Minimal DivergenceEntry builder. Defaults to a mutable divergent commit
 *  with empty parents/bookmarks. Tests override only the fields they assert on. */
export function entry(over: Partial<DivergenceEntry>): DivergenceEntry {
  return {
    change_id: '', commit_id: '', divergent: true, change_offset: null,
    parent_commit_ids: [], parent_change_ids: [], parent_descriptions: [],
    wc_reachable: false, any_working_copy: false, bookmarks: [], description: '', empty: false,
    is_working_copy: false,
    ...over,
  }
}

/** Minimal DivergenceGroup builder. Defaults to a 2-col same-parent single-
 *  change group. Used by buildKeepPlan tests and invariant sweeps. */
export function group(over: Partial<DivergenceGroup>): DivergenceGroup {
  const g = {
    rootChangeId: 'X', changeIds: ['X'],
    versions: [[entry({ commit_id: 'v0', change_offset: 0 }), entry({ commit_id: 'v1', change_offset: 1 })]],
    kind: 'same-parent' as const, alignable: true, liveVersion: null,
    descendants: [], conflictedBookmarks: [],
    ...over,
  }
  return { ...g, entries: over.entries ?? groupEntries(g) }
}

/** The entries a hand-built group stands for: its versions and descendants
 *  (DivergenceGroup.entries, which classify fills with the whole response). */
export function groupEntries(g: Pick<DivergenceGroup, 'versions' | 'descendants'>): DivergenceEntry[] {
  return [...g.versions.flat(), ...g.descendants]
}
