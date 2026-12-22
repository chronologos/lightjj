import { describe, it, expect } from 'vitest'
import * as fc from 'fast-check'
import { classify, shownState, refineRebaseKind, buildKeepPlan, bookmarksOffAbandoned, keepSteps, carriedOff, computeRefinedKind, findCrossColumnMerge, type DivergenceGroup, type RefinedKind } from './divergence'
import type { DivergenceEntry } from './api'
import { entry as e, group as g, groupEntries } from './divergence.fixtures'

// Hand-built DivergenceGroup builder — buildKeepPlan tests want empty-versions
// default (override per test), unlike the shared fixture's 2-col default.
// Shared between buildKeepPlan describe + invariant sweep describe below.
const mkGroup = (over: Partial<DivergenceGroup>): DivergenceGroup => {
  const grp = {
    rootChangeId: 'A', changeIds: ['A'], versions: [],
    kind: 'same-parent' as const, alignable: true, liveVersion: null,
    descendants: [], conflictedBookmarks: [],
    ...over,
  }
  return { ...grp, entries: over.entries ?? groupEntries(grp) }
}

describe('classify — single change', () => {
  it('same-parent: concurrent edit (--at-op case)', () => {
    // Two versions, same parent commit_id — both rewrote from same base.
    const groups = classify([
      e({ change_id: 'X', commit_id: 'a', parent_commit_ids: ['p'], parent_change_ids: ['pc'] }),
      e({ change_id: 'X', commit_id: 'b', parent_commit_ids: ['p'], parent_change_ids: ['pc'] }),
    ])
    expect(groups).toHaveLength(1)
    expect(groups[0].kind).toBe('same-parent')
    expect(groups[0].changeIds).toEqual(['X'])
  })

  it('diff-parent: rebase (fetch-after-rebase stack root)', () => {
    // Different parent commit_ids — one was rebased.
    const groups = classify([
      e({ change_id: 'X', commit_id: 'a', parent_commit_ids: ['p1'], parent_change_ids: ['pc'] }),
      e({ change_id: 'X', commit_id: 'b', parent_commit_ids: ['p2'], parent_change_ids: ['pc'] }),
    ])
    expect(groups[0].kind).toBe('diff-parent')
  })

  it('compound: 3-way with mixed parents (concurrent-edit-then-rebase shape)', () => {
    const groups = classify([
      e({ change_id: 'X', commit_id: 'a', parent_commit_ids: ['p1'], parent_change_ids: ['pc1'] }),
      e({ change_id: 'X', commit_id: 'b', parent_commit_ids: ['p1'], parent_change_ids: ['pc1'] }),
      e({ change_id: 'X', commit_id: 'c', parent_commit_ids: ['p2'], parent_change_ids: ['pc2'] }),
    ])
    expect(groups[0].kind).toBe('compound')
  })

  it('3-way all same parent → same-parent, not compound', () => {
    const groups = classify([
      e({ change_id: 'X', commit_id: 'a', parent_commit_ids: ['p'], parent_change_ids: ['pc'] }),
      e({ change_id: 'X', commit_id: 'b', parent_commit_ids: ['p'], parent_change_ids: ['pc'] }),
      e({ change_id: 'X', commit_id: 'c', parent_commit_ids: ['p'], parent_change_ids: ['pc'] }),
    ])
    expect(groups[0].kind).toBe('same-parent')
  })
})

describe('classify — stack detection', () => {
  // A→B→C→D, 2 copies each (fetch-after-rebase shape). Parent change_ids
  // chain, parent commit_ids differ per copy.
  const fourLevelStack = [
    // /0 chain (wc-reachable)
    e({ change_id: 'A', commit_id: 'a0', parent_commit_ids: ['trunk0'], parent_change_ids: ['TRUNK'], wc_reachable: true }),
    e({ change_id: 'B', commit_id: 'b0', parent_commit_ids: ['a0'],     parent_change_ids: ['A'],     wc_reachable: true }),
    e({ change_id: 'C', commit_id: 'c0', parent_commit_ids: ['b0'],     parent_change_ids: ['B'],     wc_reachable: true }),
    e({ change_id: 'D', commit_id: 'd0', parent_commit_ids: ['c0'],     parent_change_ids: ['C'],     wc_reachable: true, bookmarks: ['my/feature'] }),
    // /1 chain (stale)
    e({ change_id: 'A', commit_id: 'a1', parent_commit_ids: ['trunk1'], parent_change_ids: ['TRUNK'] }),
    e({ change_id: 'B', commit_id: 'b1', parent_commit_ids: ['a1'],     parent_change_ids: ['A'] }),
    e({ change_id: 'C', commit_id: 'c1', parent_commit_ids: ['b1'],     parent_change_ids: ['B'] }),
    e({ change_id: 'D', commit_id: 'd1', parent_commit_ids: ['c1'],     parent_change_ids: ['C'],     bookmarks: ['my/feature'] }),
    // pinning child (automated warm-merge on the stale tip)
    e({ change_id: 'WARM', commit_id: 'warm', parent_commit_ids: ['d1'], parent_change_ids: ['D'], divergent: false, empty: true }),
  ]

  it('groups 4-change stack into one group with root A', () => {
    const groups = classify(fourLevelStack)
    expect(groups).toHaveLength(1)
    expect(groups[0].rootChangeId).toBe('A')
    expect(groups[0].changeIds).toEqual(['A', 'B', 'C', 'D']) // root→tip order
  })

  it('kind comes from the root, not inherited links', () => {
    // A's parents are trunk0/trunk1 (different) → diff-parent.
    // B/C/D's parents share change_ids (A/B/C) — but that's stack inheritance,
    // not same-parent classification.
    const groups = classify(fourLevelStack)
    expect(groups[0].kind).toBe('diff-parent')
  })

  it('versions[i] preserves /N index order', () => {
    // Input order: a0,b0,c0,d0 then a1,b1,c1,d1. For change A: [a0, a1].
    const groups = classify(fourLevelStack)
    expect(groups[0].versions[0].map(v => v.commit_id)).toEqual(['a0', 'a1'])
    expect(groups[0].versions[3].map(v => v.commit_id)).toEqual(['d0', 'd1'])
  })

  it('detects live version when wc_reachable is consistent through stack', () => {
    const groups = classify(fourLevelStack)
    expect(groups[0].liveVersion).toBe(0) // /0 is wc_reachable at every level
  })

  it('attaches pinning descendant (warm-merge on stale tip)', () => {
    const groups = classify(fourLevelStack)
    expect(groups[0].descendants).toHaveLength(1)
    expect(groups[0].descendants[0].commit_id).toBe('warm')
    expect(groups[0].descendants[0].empty).toBe(true)
  })

  it('detects conflicted bookmark at its change_id (not tip)', () => {
    // Bookmark on D in both /0 and /1 → conflict at D, not at stack tip.
    // Repoint should target D's keeper, not blindly the tip.
    const groups = classify(fourLevelStack)
    expect(groups[0].conflictedBookmarks).toEqual([{ name: 'my/feature', changeId: 'D' }])
  })

  it('descendants contains ONLY direct children of divergent commits (roots, not chains)', () => {
    // D1 hangs off the divergent tip; D2 hangs off D1. Both appear in the
    // revset ((divergent()&mutable())::) but only D1's parent is in the
    // divergent set — D2's parent is D1 which is itself a descendant.
    //
    // This is what makes `jj rebase -s <rebaseSources>` safe: -s D1 -s D2
    // would FLATTEN them (both reparent to dest as siblings, chain broken).
    // -s D1 alone pulls D2 along. The classifier filter gives us roots-only
    // by construction — this test pins that so a future "let's show the
    // whole chain in the UI" refactor can't silently reintroduce flattening.
    const groups = classify([
      e({ change_id: 'X', commit_id: 'x0', parent_commit_ids: ['t0'], parent_change_ids: ['T'] }),
      e({ change_id: 'X', commit_id: 'x1', parent_commit_ids: ['t1'], parent_change_ids: ['T'] }),
      e({ change_id: 'D1', commit_id: 'd1', parent_commit_ids: ['x1'], parent_change_ids: ['X'], divergent: false, empty: false }),
      e({ change_id: 'D2', commit_id: 'd2', parent_commit_ids: ['d1'], parent_change_ids: ['D1'], divergent: false, empty: false }),
    ])
    expect(groups[0].descendants.map(d => d.commit_id)).toEqual(['d1']) // d2 excluded
  })

  it('two independent stacks → two groups', () => {
    const groups = classify([
      ...fourLevelStack,
      e({ change_id: 'Z', commit_id: 'z0', parent_commit_ids: ['other0'], parent_change_ids: ['OTHER'] }),
      e({ change_id: 'Z', commit_id: 'z1', parent_commit_ids: ['other1'], parent_change_ids: ['OTHER'] }),
    ])
    expect(groups).toHaveLength(2)
    const roots = groups.map(g => g.rootChangeId).sort()
    expect(roots).toEqual(['A', 'Z'])
  })
})

describe('classify — findRoot phantom-edge cycle guard', () => {
  // Real crash (large large repo with warm-merge train, 2026-03-05): 154-node
  // cycle → stack overflow.
  //
  // byChange is filtered by `& mutable()`. A change can be divergent with one
  // mutable copy + one immutable copy; only the mutable one enters byChange.
  // The mutable copy's parent can be the IMMUTABLE copy of another change
  // whose MUTABLE copy is also in byChange. byChange.has(parent_change_id)
  // returns true, but the actual parent commit isn't in the set → recursing
  // follows an edge that doesn't exist in our filtered view of the DAG. One
  // such phantom edge closed a 154-node cycle in a warm-merge chain.

  it('does not recurse through phantom edges (parent change in set, parent COMMIT not)', () => {
    // A's mutable copy has parent_commit=b_imm. B's mutable copy (b_mut) is
    // in byChange. byChange.has('B') is true but b_imm !== b_mut. Without
    // the commit-presence check, findRoot(A) → findRoot(B) via phantom edge.
    const groups = classify([
      e({ change_id: 'A', commit_id: 'a0', parent_commit_ids: ['b_imm'], parent_change_ids: ['B'] }),
      e({ change_id: 'A', commit_id: 'a1', parent_commit_ids: ['b_imm'], parent_change_ids: ['B'] }),
      // B's copy in byChange has a DIFFERENT commit_id than A's actual parent
      e({ change_id: 'B', commit_id: 'b_mut', parent_commit_ids: ['t'], parent_change_ids: ['T'] }),
      e({ change_id: 'B', commit_id: 'b_mut2', parent_commit_ids: ['t'], parent_change_ids: ['T'] }),
    ])
    // A and B are independent roots — NOT chained. The parent-change-id match
    // is a coincidence of change_id reuse across the mutable/immutable boundary.
    expect(groups).toHaveLength(2)
    expect(groups.find(g => g.rootChangeId === 'A')?.changeIds).toEqual(['A'])
    expect(groups.find(g => g.rootChangeId === 'B')?.changeIds).toEqual(['B'])
  })

  it('does not walk single-copy entries (immutable sibling filtered out)', () => {
    // vs.length === 1 → .every() trivially true. With 154 single-copy merges
    // whose parent_change_ids[0] form a phantom cycle, this blew the stack.
    // A single-copy change isn't stack-inherited (nothing to "all agree" on)
    // AND isn't panel-resolvable (can't abandon immutable sibling) — don't walk.
    const groups = classify([
      e({ change_id: 'A', commit_id: 'a', parent_commit_ids: ['pb'], parent_change_ids: ['B'] }),
      e({ change_id: 'B', commit_id: 'b', parent_commit_ids: ['pc'], parent_change_ids: ['C'] }),
      e({ change_id: 'C', commit_id: 'c', parent_commit_ids: ['pa'], parent_change_ids: ['A'] }), // cycle!
    ])
    // Previously: findRoot('A') → findRoot('B') → findRoot('C') → findRoot('A') → ∞
    // Now: each is its own root (vs.length < 2 bails immediately)
    expect(groups).toHaveLength(3)
    for (const g of groups) expect(g.changeIds).toHaveLength(1)
  })

  it('still walks when parent commits ARE in byChange (real stack preserved)', () => {
    // The original 4-change stack: each version's parent_commit_id IS the
    // commit_id of an entry in byChange. Real DAG edges → walk is safe.
    const groups = classify([
      e({ change_id: 'A', commit_id: 'a0', parent_commit_ids: ['t0'], parent_change_ids: ['T'] }),
      e({ change_id: 'A', commit_id: 'a1', parent_commit_ids: ['t1'], parent_change_ids: ['T'] }),
      e({ change_id: 'B', commit_id: 'b0', parent_commit_ids: ['a0'], parent_change_ids: ['A'] }),
      e({ change_id: 'B', commit_id: 'b1', parent_commit_ids: ['a1'], parent_change_ids: ['A'] }),
    ])
    expect(groups).toHaveLength(1)
    expect(groups[0].rootChangeId).toBe('A')
    expect(groups[0].changeIds).toEqual(['A', 'B'])
  })

  it('mixed: one version has in-set parent, other has phantom → NOT inherited', () => {
    // The .every() is what requires ALL versions. If b0's parent a0 is real
    // but b1's parent a_ghost is phantom, B is NOT stack-inherited — only
    // one descent chain exists, the other is into immutable land.
    // (Old code chained them — wrong output, not a crash. Pin both.)
    const groups = classify([
      e({ change_id: 'A', commit_id: 'a0', parent_commit_ids: ['t0'], parent_change_ids: ['T'] }),
      e({ change_id: 'A', commit_id: 'a1', parent_commit_ids: ['t1'], parent_change_ids: ['T'] }),
      e({ change_id: 'B', commit_id: 'b0', parent_commit_ids: ['a0'],      parent_change_ids: ['A'] }),
      e({ change_id: 'B', commit_id: 'b1', parent_commit_ids: ['a_ghost'], parent_change_ids: ['A'] }),
    ])
    expect(groups).toHaveLength(2)
  })

  it('1-copy parent + 2-copy child → child is its own root (parentCommits.size >= 2)', () => {
    // A is divergent-with-immutable-sibling (1 mutable copy). B is genuinely
    // 2-way divergent, both copies descending from A's single mutable commit.
    // With parentCommits.size > 0, findRoot chained B under A → root has
    // nVersions=1 → panel showed "immutable sibling, jj abandon {A's commit}"
    // — but the user clicked B, which IS resolvable. size >= 2 fixes: B's
    // divergence isn't inherited from A (nothing to inherit from a single
    // copy), it's B's own fork. B stays its own root.
    const groups = classify([
      e({ change_id: 'A', commit_id: 'a_only', parent_commit_ids: ['t'], parent_change_ids: ['T'] }),
      e({ change_id: 'B', commit_id: 'b0', parent_commit_ids: ['a_only'], parent_change_ids: ['A'] }),
      e({ change_id: 'B', commit_id: 'b1', parent_commit_ids: ['a_only'], parent_change_ids: ['A'] }),
    ])
    expect(groups).toHaveLength(2)
    const gB = groups.find(g => g.rootChangeId === 'B')!
    expect(gB.changeIds).toEqual(['B'])
    expect(gB.versions[0]).toHaveLength(2) // still 2-way resolvable
    expect(gB.kind).toBe('same-parent')    // both from a_only
  })
})

describe('classify — column alignment', () => {
  // Agent-found bug: findRoot checks parent CHANGE_IDs match, but /N emission
  // order is per-commit index position. Crossed columns → buildPlan abandons
  // the wrong commits. alignColumns() permutes by parent COMMIT_ID.

  it('permutes crossed columns so versions[L][i] descends from versions[L-1][i]', () => {
    // Scenario from review: A/0=A₂, A/1=A₁, B/0=B₃(parent A₁), B/1=B₂(parent A₂).
    // Emission order for B is [B₃, B₂] (index order), but B₃'s parent is A₁
    // which is column 1. Without alignment: keep(0) → keep {A₂, B₃} but B₃'s
    // parent A₁ gets abandoned → jj auto-rebases B₃ onto trunk, silently wrong.
    const groups = classify([
      e({ change_id: 'A', commit_id: 'a2', parent_commit_ids: ['t2'], parent_change_ids: ['T'] }),
      e({ change_id: 'A', commit_id: 'a1', parent_commit_ids: ['t1'], parent_change_ids: ['T'] }),
      e({ change_id: 'B', commit_id: 'b3', parent_commit_ids: ['a1'], parent_change_ids: ['A'] }), // crosses to col 1
      e({ change_id: 'B', commit_id: 'b2', parent_commit_ids: ['a2'], parent_change_ids: ['A'] }), // crosses to col 0
    ])
    expect(groups).toHaveLength(1)
    // After alignment: col 0 = [a2, b2], col 1 = [a1, b3]
    expect(groups[0].versions[0].map(v => v.commit_id)).toEqual(['a2', 'a1']) // root keeps /N order
    expect(groups[0].versions[1].map(v => v.commit_id)).toEqual(['b2', 'b3']) // permuted
    expect(groups[0].versions[1][0].parent_commit_ids).toContain('a2')         // col 0 chains
  })

  it('bails to compound + alignable=false on arity mismatch (A 2-way, B 3-way)', () => {
    // B diverged twice more than A. Columns don't align 1:1. Panel MUST
    // disable Keep — buildPlan would index versions[1][2] = undefined, or
    // worse, silently never abandon b2.
    const groups = classify([
      e({ change_id: 'A', commit_id: 'a0', parent_commit_ids: ['t0'], parent_change_ids: ['T'] }),
      e({ change_id: 'A', commit_id: 'a1', parent_commit_ids: ['t1'], parent_change_ids: ['T'] }),
      e({ change_id: 'B', commit_id: 'b0', parent_commit_ids: ['a0'], parent_change_ids: ['A'] }),
      e({ change_id: 'B', commit_id: 'b1', parent_commit_ids: ['a1'], parent_change_ids: ['A'] }),
      e({ change_id: 'B', commit_id: 'b2', parent_commit_ids: ['a0'], parent_change_ids: ['A'] }),
    ])
    expect(groups[0].kind).toBe('compound')
    expect(groups[0].alignable).toBe(false)
    expect(groups[0].liveVersion).toBeNull()
  })

  it('bails to compound + alignable=false when a parent has no child at next level', () => {
    // Both B versions descend from a0; a1 has no B child → non-bijective.
    const groups = classify([
      e({ change_id: 'A', commit_id: 'a0', parent_commit_ids: ['t0'], parent_change_ids: ['T'] }),
      e({ change_id: 'A', commit_id: 'a1', parent_commit_ids: ['t1'], parent_change_ids: ['T'] }),
      e({ change_id: 'B', commit_id: 'b0', parent_commit_ids: ['a0'], parent_change_ids: ['A'] }),
      e({ change_id: 'B', commit_id: 'b1', parent_commit_ids: ['a0'], parent_change_ids: ['A'] }),
    ])
    expect(groups[0].kind).toBe('compound')
    expect(groups[0].alignable).toBe(false)
  })

  it('compound via classifyKind (3+ mixed-parent root) is STILL alignable', () => {
    // Single-level, 3 versions, mixed parents. alignColumns trivially succeeds
    // (1 level = nothing to align). Keep is safe — each column is one commit.
    const groups = classify([
      e({ change_id: 'X', commit_id: 'a', parent_commit_ids: ['p1'], parent_change_ids: ['pc1'] }),
      e({ change_id: 'X', commit_id: 'b', parent_commit_ids: ['p1'], parent_change_ids: ['pc1'] }),
      e({ change_id: 'X', commit_id: 'c', parent_commit_ids: ['p2'], parent_change_ids: ['pc2'] }),
    ])
    expect(groups[0].kind).toBe('compound')
    expect(groups[0].alignable).toBe(true) // distinct from alignment-failure compound
  })

  it('leaves already-aligned columns untouched (emission order matches descent)', () => {
    // /N emission happens to match descent chains — no permutation needed.
    const groups = classify([
      e({ change_id: 'A', commit_id: 'a0', parent_commit_ids: ['t0'], parent_change_ids: ['T'] }),
      e({ change_id: 'A', commit_id: 'a1', parent_commit_ids: ['t1'], parent_change_ids: ['T'] }),
      e({ change_id: 'B', commit_id: 'b0', parent_commit_ids: ['a0'], parent_change_ids: ['A'] }),
      e({ change_id: 'B', commit_id: 'b1', parent_commit_ids: ['a1'], parent_change_ids: ['A'] }),
    ])
    expect(groups[0].versions[1].map(v => v.commit_id)).toEqual(['b0', 'b1'])
    expect(groups[0].kind).toBe('diff-parent')
    expect(groups[0].alignable).toBe(true)
  })
})

describe('classify — liveVersion tautology guard', () => {
  it('returns null when @ IS a divergent commit (jj edit inversion)', () => {
    // User saw divergence, jj edit'd into b1 to inspect. Physics of ::@:
    // b1 ∈ ::@ (trivially), a1 ∈ ::@ (b1's parent). a0,b0 ∉ ::@ (different
    // ancestry). So /1 is CONSISTENTLY wc_reachable — geometrically correct,
    // semantically the stale stack. is_working_copy on b1 is the trip wire.
    const groups = classify([
      e({ change_id: 'A', commit_id: 'a0', parent_commit_ids: ['t0'], parent_change_ids: ['T'] }),
      e({ change_id: 'B', commit_id: 'b0', parent_commit_ids: ['a0'], parent_change_ids: ['A'] }),
      e({ change_id: 'A', commit_id: 'a1', parent_commit_ids: ['t1'], parent_change_ids: ['T'], wc_reachable: true }),
      e({ change_id: 'B', commit_id: 'b1', parent_commit_ids: ['a1'], parent_change_ids: ['A'], wc_reachable: true, is_working_copy: true }),
    ])
    expect(groups[0].liveVersion).toBeNull()
  })

  it('returns the live index when @ is on a non-divergent DESCENDANT', () => {
    // @ is on a child of d0 (outside the divergent set). d0's column is
    // wc_reachable by ancestry, d1's is not. is_working_copy is false
    // everywhere in the set → guard doesn't fire → hint is trustworthy.
    const groups = classify([
      e({ change_id: 'D', commit_id: 'd0', parent_commit_ids: ['t0'], parent_change_ids: ['T'], wc_reachable: true }),
      e({ change_id: 'D', commit_id: 'd1', parent_commit_ids: ['t1'], parent_change_ids: ['T'] }),
    ])
    expect(groups[0].liveVersion).toBe(0)
  })

  it('returns null when both versions wc_reachable (two workspaces each on one)', () => {
    // ws1@ descends from a, ws2@ descends from b. Both legitimately live.
    const groups = classify([
      e({ change_id: 'X', commit_id: 'a', parent_commit_ids: ['p'], parent_change_ids: ['pc'], wc_reachable: true }),
      e({ change_id: 'X', commit_id: 'b', parent_commit_ids: ['p'], parent_change_ids: ['pc'], wc_reachable: true }),
    ])
    expect(groups[0].liveVersion).toBeNull()
  })

  it('returns null when neither version wc_reachable', () => {
    // @ moved away entirely — no hint available.
    const groups = classify([
      e({ change_id: 'X', commit_id: 'a', parent_commit_ids: ['p'], parent_change_ids: ['pc'] }),
      e({ change_id: 'X', commit_id: 'b', parent_commit_ids: ['p'], parent_change_ids: ['pc'] }),
    ])
    expect(groups[0].liveVersion).toBeNull()
  })

  it('returns null when @ is on a divergent commit in another group', () => {
    // Guard is per-group: @ on Y/0 doesn't poison X's hint.
    // (versions.flat() scopes to THIS group, not all entries.)
    const groups = classify([
      e({ change_id: 'X', commit_id: 'x0', parent_commit_ids: ['p'], parent_change_ids: ['pc'], wc_reachable: true }),
      e({ change_id: 'X', commit_id: 'x1', parent_commit_ids: ['p'], parent_change_ids: ['pc'] }),
      e({ change_id: 'Y', commit_id: 'y0', parent_commit_ids: ['q'], parent_change_ids: ['qc'], wc_reachable: true, is_working_copy: true }),
      e({ change_id: 'Y', commit_id: 'y1', parent_commit_ids: ['q'], parent_change_ids: ['qc'] }),
    ])
    const gX = groups.find(g => g.rootChangeId === 'X')!
    const gY = groups.find(g => g.rootChangeId === 'Y')!
    expect(gX.liveVersion).toBe(0)   // unaffected
    expect(gY.liveVersion).toBeNull() // guard fires
  })
})

describe('shownState — did an operation change what the panel shows?', () => {
  // X/0 ← work ← further ← top, X/1, and another change's copies elsewhere.
  const v0 = e({ change_id: 'X', commit_id: 'v0', change_offset: 0, parent_commit_ids: ['p'], parent_change_ids: ['P'] })
  const v1 = e({ change_id: 'X', commit_id: 'v1', change_offset: 1, parent_commit_ids: ['p'], parent_change_ids: ['P'] })
  const on = (change_id: string, commit_id: string, parent: DivergenceEntry, over: Partial<DivergenceEntry> = {}) =>
    e({ change_id, commit_id, divergent: false, parent_commit_ids: [parent.commit_id], parent_change_ids: [parent.change_id], ...over })
  const work = on('W', 'work', v0)
  const further = on('F', 'further', work)
  const top = on('T', 'top', further)
  const other = e({ change_id: 'Z', commit_id: 'z0', change_offset: 0, parent_commit_ids: ['p'], parent_change_ids: ['P'] })
  const all = [top, further, work, v1, v0, other]
  const swap = (was: DivergenceEntry, over: Partial<DivergenceEntry>) => all.map(x => x === was ? { ...x, ...over } : x)
  // `further` was edited: it and what sits on it have new commit ids.
  const editedFurther = [on('T', 'top2', { ...further, commit_id: 'further2' }), { ...further, commit_id: 'further2' }, ...all.slice(2)]

  it.each<[string, DivergenceEntry[]]>([
    ['the same response', structuredClone(all)],
    ["another change's copies rewritten", swap(other, { commit_id: 'z1', change_offset: 1 })],
    ["another change's copies gone", all.filter(x => x !== other)],
    ['an edit further up', editedFurther],
    ['new work further up', [on('N', 'new', top), ...all]],
    ['a bookmark further up', swap(top, { bookmarks: ['b'] })],
    ['@ moved from one copy to the other', swap(v0, { is_working_copy: true, any_working_copy: true, wc_reachable: true })],
    ['@ moved onto work that a Keep moves either way', swap(work, { is_working_copy: true, any_working_copy: true, wc_reachable: true })],
  ])('same: %s', (_, entries) => {
    expect(shownState(entries, 'X')).toBe(shownState(all, 'X'))
  })

  it.each<[string, DivergenceEntry[]]>([
    ['a copy rewritten', swap(v1, { commit_id: 'v2' })],
    ['a number moved', swap(v1, { change_offset: 2 })],
    ['a copy gone', all.filter(x => x !== v1)],
    ['the live marker moved', swap(v0, { wc_reachable: true })],
    ['a bookmark on a copy', swap(v0, { bookmarks: ['b'] })],
    ['work directly on a copy rewritten', swap(work, { commit_id: 'work2' })],
    ['new work on the other copy', [on('N', 'new', v1), ...all]],
    ['nothing left to resolve', []],
  ])('differs: %s', (_, entries) => {
    expect(shownState(entries, 'X')).not.toBe(shownState(all, 'X'))
  })

  it('counts new work on an empty commit that a Keep would have dropped', () => {
    const empty = all.slice(2).map(x => x === work ? { ...x, empty: true } : x)
    expect(shownState([further, ...empty], 'X')).not.toBe(shownState(empty, 'X'))
  })

  it('counts @ on an empty commit, which a Keep then moves instead of dropping it', () => {
    const at = (any_working_copy: boolean) => [{ ...work, empty: true, any_working_copy }, v1, v0]
    expect(shownState(at(true), 'X')).not.toBe(shownState(at(false), 'X'))
  })

  it('counts an edit further up while a confirm names that work', () => {
    expect(shownState(editedFurther, 'X', true)).not.toBe(shownState(all, 'X', true))
    expect(shownState(structuredClone(all), 'X', true)).toBe(shownState(all, 'X', true))
  })

  it('takes a group whose columns do not line up, and one that Keep refuses', () => {
    const w = on('W', 'w0', v0, { divergent: true, change_offset: 0 })
    const uneven = [{ ...w, commit_id: 'w1', change_offset: 1 }, w, v1, v0]
    expect(classify(uneven).find(x => x.changeIds.includes('X'))!.alignable).toBe(false)
    expect(shownState(uneven, 'X')).toBe(shownState(structuredClone(uneven), 'X'))
    expect(shownState(uneven.slice(1), 'X')).not.toBe(shownState(uneven, 'X'))
  })

  it('follows a stack from any of its changes', () => {
    const w1 = on('W', 'w1', v1, { divergent: true, change_offset: 1 })
    const stack = [{ ...work, divergent: true, change_offset: 0 }, w1, v1, v0]
    const edited = stack.map(x => x === w1 ? { ...x, commit_id: 'w2' } : x)
    for (const id of ['X', 'W']) expect(shownState(edited, id)).not.toBe(shownState(stack, id))
  })
})

describe('refineRebaseKind — fileUnion subtraction', () => {
  it('all delta files in fileUnion → rebase-edit (real changes)', () => {
    expect(refineRebaseKind(
      ['foo.py', 'bar.py'],
      new Set(['foo.py', 'bar.py']),
    )).toBe('rebase-edit')
  })

  it('no delta files in fileUnion → pure-rebase (all trunk noise)', () => {
    expect(refineRebaseKind(
      ['qux.py', 'unrelated.go'],
      new Set(['foo.py']),
    )).toBe('pure-rebase')
  })

  it('subtraction not one-bit: mixed delta still rebase-edit if any file remains', () => {
    // The adversarial case from docs/jj-divergence.md §"Failed heuristics":
    // foo.py = edit delta, qux.py = trunk churn. Old one-bit heuristic saw
    // qux.py outside fileUnion → "trunk noise, pure rebase" → WRONG, would
    // lose foo.py edit. Subtraction: remove qux.py, foo.py remains → rebase-edit.
    expect(refineRebaseKind(
      ['foo.py', 'qux.py'],
      new Set(['foo.py', 'bar.py']),
    )).toBe('rebase-edit')
  })

  it('empty tree delta → pure-rebase', () => {
    expect(refineRebaseKind([], new Set(['foo.py']))).toBe('pure-rebase')
  })
})

describe('classify — edge cases', () => {
  it('empty input → empty output', () => {
    expect(classify([])).toEqual([])
  })

  it('only non-divergent descendants (shouldn\'t happen, defensive)', () => {
    // Revset guarantees at least one divergent if descendants exist, but.
    expect(classify([
      e({ change_id: 'X', commit_id: 'a', divergent: false }),
    ])).toEqual([])
  })

  it('bookmark on only one version → not conflicted', () => {
    const groups = classify([
      e({ change_id: 'X', commit_id: 'a', parent_commit_ids: ['p'], parent_change_ids: ['pc'], bookmarks: ['feat'] }),
      e({ change_id: 'X', commit_id: 'b', parent_commit_ids: ['p'], parent_change_ids: ['pc'] }),
    ])
    expect(groups[0].conflictedBookmarks).toEqual([])
  })

  it('descendant attaches to correct group when multiple groups exist', () => {
    const groups = classify([
      e({ change_id: 'X', commit_id: 'x0', parent_commit_ids: ['p'], parent_change_ids: ['pc'] }),
      e({ change_id: 'X', commit_id: 'x1', parent_commit_ids: ['p'], parent_change_ids: ['pc'] }),
      e({ change_id: 'Y', commit_id: 'y0', parent_commit_ids: ['q'], parent_change_ids: ['qc'] }),
      e({ change_id: 'Y', commit_id: 'y1', parent_commit_ids: ['q'], parent_change_ids: ['qc'] }),
      e({ change_id: 'Kx', commit_id: 'kx', parent_commit_ids: ['x1'], parent_change_ids: ['X'], divergent: false }),
      e({ change_id: 'Ky', commit_id: 'ky', parent_commit_ids: ['y0'], parent_change_ids: ['Y'], divergent: false }),
    ])
    const gX = groups.find(g => g.rootChangeId === 'X')!
    const gY = groups.find(g => g.rootChangeId === 'Y')!
    expect(gX.descendants.map(d => d.commit_id)).toEqual(['kx'])
    expect(gY.descendants.map(d => d.commit_id)).toEqual(['ky'])
  })
})

// --- buildKeepPlan (extracted from DivergencePanel.svelte for testability) ---
// Wrong-column abandon = data loss. Every invariant here corresponds to a
// sentence in the buildKeepPlan comment block or docs/jj-divergence.md.
describe('buildKeepPlan', () => {
  it('abandons ALL levels of losing columns, keeps the keeper column', () => {
    // 3-level stack, 2 columns. Keeping column 1 → abandon {a0,b0,c0}.
    const g = mkGroup({
      changeIds: ['A', 'B', 'C'],
      versions: [
        [e({ commit_id: 'a0' }), e({ commit_id: 'a1' })],
        [e({ commit_id: 'b0' }), e({ commit_id: 'b1' })],
        [e({ commit_id: 'c0' }), e({ commit_id: 'c1' })],
      ],
    })
    const plan = buildKeepPlan(g, 1)
    expect(plan.keeperCommitId).toBe('c1')  // tip of keeper column
    // Set comparison — order is implementation detail (levels-then-cols vs
    // cols-then-levels), jj abandon doesn't care.
    expect(new Set(plan.abandonCommitIds)).toEqual(new Set(['a0', 'b0', 'c0']))
  })

  it('single-level (non-stack): abandons the N-1 losing versions', () => {
    const g = mkGroup({
      changeIds: ['X'],
      versions: [[e({ commit_id: 'v0' }), e({ commit_id: 'v1' }), e({ commit_id: 'v2' })]],
    })
    const plan = buildKeepPlan(g, 0)
    expect(plan.keeperCommitId).toBe('v0')
    // Set comparison — jj abandon takes a revset union, order is irrelevant.
    expect(new Set(plan.abandonCommitIds)).toEqual(new Set(['v1', 'v2']))
  })

  it('MIDDLE-column keeper: both sides abandoned (i !== keeperIdx, not i < or i >)', () => {
    // A bug of the form `i < keeperIdx` would abandon only the left side,
    // silently leaving v2 divergent. `i > keeperIdx` would do the opposite.
    // This is the highest-stakes invariant in buildKeepPlan — wrong-column
    // abandon = data loss OR silent non-resolution.
    const g = mkGroup({
      changeIds: ['X'],
      versions: [[e({ commit_id: 'v0' }), e({ commit_id: 'v1' }), e({ commit_id: 'v2' })]],
    })
    const plan = buildKeepPlan(g, 1)
    expect(plan.keeperCommitId).toBe('v1')
    expect(new Set(plan.abandonCommitIds)).toEqual(new Set(['v0', 'v2']))
    expect(plan.abandonCommitIds).not.toContain('v1')
  })

  it('bookmark repoints to SAME-LEVEL keeper, not the stack tip', () => {
    // Invariant from docs/jj-divergence.md §"Collateral" #2: a bookmark on
    // the MIDDLE of a stack repoints to that change_id's keeper — not jumping
    // forward to the tip. Jumping to tip would move a user's mid-stack
    // checkpoint ahead, breaking their mental model.
    //
    // buildKeepPlan scans v.bookmarks directly (not the pre-computed
    // conflictedBookmarks subset) — fixtures must populate them.
    const g = mkGroup({
      changeIds: ['A', 'B', 'C'],
      versions: [
        [e({ commit_id: 'a0' }), e({ commit_id: 'a1' })],
        [e({ commit_id: 'b0', bookmarks: ['mid-checkpoint'] }), e({ commit_id: 'b1', bookmarks: ['mid-checkpoint'] })],
        [e({ commit_id: 'c0', bookmarks: ['tip'] }), e({ commit_id: 'c1', bookmarks: ['tip'] })],
      ],
    })
    const plan = buildKeepPlan(g, 1)
    expect(plan.bookmarkRepoints).toEqual([
      { name: 'mid-checkpoint', targetCommitId: 'b1' },  // B's keeper, NOT c1
      { name: 'tip', targetCommitId: 'c1' },
    ])
  })

  it('NON-conflicted loser-column bookmark → repointed, not cascaded to trunk', () => {
    // Previously buildKeepPlan only processed conflictedBookmarks (count>1
    // across versions of a change_id). A bookmark on ONLY ONE version of a
    // loser commit (count=1) was skipped → `--retain-bookmarks` auto-moved
    // it to the abandoned commit's parent (trunk for a stack root). Silent
    // cascade-to-trunk. Now ALL loser-column bookmarks repoint.
    const g = mkGroup({
      changeIds: ['A'],
      versions: [[
        e({ commit_id: 'a0', bookmarks: ['only-on-loser'] }),  // bookmark on ONE version
        e({ commit_id: 'a1' }),                                 // keeper has no bookmark
      ]],
    })
    const plan = buildKeepPlan(g, 1)
    expect(plan.bookmarkRepoints).toEqual([
      { name: 'only-on-loser', targetCommitId: 'a1' },  // repointed to keeper
    ])
  })

  it('keeper-column bookmark → NOT repointed (it stays where it is)', () => {
    // Bookmarks on the keeper don't need repointing — the commit they point
    // to is being kept. Only loser columns are scanned.
    const g = mkGroup({
      changeIds: ['A'],
      versions: [[
        e({ commit_id: 'a0' }),
        e({ commit_id: 'a1', bookmarks: ['on-keeper'] }),  // keeper
      ]],
    })
    const plan = buildKeepPlan(g, 1)
    expect(plan.bookmarkRepoints).toEqual([])  // NOT repointed
  })

  it('descendant of KEEPER tip → excluded from collateral (stays valid)', () => {
    // c1 is the keeper tip. A descendant on c1 is still a valid ancestor chain
    // after the abandon — no reason to touch it.
    const g = mkGroup({
      changeIds: ['C'],
      versions: [[e({ commit_id: 'c0' }), e({ commit_id: 'c1' })]],
      descendants: [
        e({ commit_id: 'd_keeper', parent_commit_ids: ['c1'], divergent: false, empty: false }),
        e({ commit_id: 'd_loser', parent_commit_ids: ['c0'], divergent: false, empty: false }),
      ],
    })
    const plan = buildKeepPlan(g, 1)
    // d_keeper is NOT in abandonCommitIds NOR nonEmptyDescendants — excluded entirely.
    expect(plan.abandonCommitIds).toEqual(['c0'])  // only the loser column
    expect(plan.nonEmptyDescendants.map(d => d.commit_id)).toEqual(['d_loser'])
  })

  it('seenCommitIds: every version of both columns and the descendants the plan touches, not the keeper\'s own', () => {
    // executeKeepPlan binds its first step to these: if any was rewritten
    // outside since the panel loaded, nothing runs.
    const g = mkGroup({
      changeIds: ['A', 'B'],
      versions: [
        [e({ change_id: 'A', commit_id: 'a0' }), e({ change_id: 'A', commit_id: 'a1' })],
        [e({ change_id: 'B', commit_id: 'b0' }), e({ change_id: 'B', commit_id: 'b1' })],
      ],
      descendants: [
        e({ commit_id: 'd_keeper', parent_commit_ids: ['b1'], divergent: false, empty: false }),
        e({ commit_id: 'd_moved', parent_commit_ids: ['b0'], divergent: false, empty: false }),
        e({ commit_id: 'd_empty', parent_commit_ids: ['a0'], divergent: false, empty: true }),
      ],
    })
    const plan = buildKeepPlan(g, 1)
    expect(new Set(plan.seenCommitIds)).toEqual(new Set(['a0', 'a1', 'b0', 'b1', 'd_moved', 'd_empty']))
  })

  it('mid-stack descendant → rebased onto the keeper at SAME level, not tip', () => {
    // 3-level stack, 2 columns. D branches off level-0 of the loser column.
    // Old behavior: D rebased onto c1 (tip) — wrong, adds b+c's changes to D's base.
    // Correct: D rebases onto a1 (keeper's level 0).
    const g = mkGroup({
      changeIds: ['A', 'B', 'C'],
      versions: [
        [e({ change_id: 'A', commit_id: 'a0' }), e({ change_id: 'A', commit_id: 'a1' })],
        [e({ change_id: 'B', commit_id: 'b0' }), e({ change_id: 'B', commit_id: 'b1' })],
        [e({ change_id: 'C', commit_id: 'c0' }), e({ change_id: 'C', commit_id: 'c1' })],
      ],
      descendants: [
        e({ commit_id: 'd_root', parent_commit_ids: ['a0'], divergent: false, empty: false }),
        e({ commit_id: 'd_mid',  parent_commit_ids: ['b0'], divergent: false, empty: false }),
        e({ commit_id: 'd_tip',  parent_commit_ids: ['c0'], divergent: false, empty: false }),
      ],
    })
    const plan = buildKeepPlan(g, 1)
    const targets = Object.fromEntries(plan.nonEmptyDescendants.map(d => [d.commit_id, d.rebaseDests]))
    expect(targets.d_root).toEqual(['a1'])  // keeper's level 0
    expect(targets.d_mid).toEqual(['b1'])   // keeper's level 1
    expect(targets.d_tip).toEqual(['c1'])   // keeper's level 2 (= tip — old behavior was correct here)
  })

  it('merge descendant (parents at level 0 AND 2) → rebased onto the keeper at MAX level', () => {
    // D merges a0 (level 0) and c0 (level 2). Its base includes a+b+c's content.
    // Rebasing onto keeper[2] preserves that; keeper[0] would drop b+c from D's base.
    const g = mkGroup({
      changeIds: ['A', 'B', 'C'],
      versions: [
        [e({ change_id: 'A', commit_id: 'a0' }), e({ change_id: 'A', commit_id: 'a1' })],
        [e({ change_id: 'B', commit_id: 'b0' }), e({ change_id: 'B', commit_id: 'b1' })],
        [e({ change_id: 'C', commit_id: 'c0' }), e({ change_id: 'C', commit_id: 'c1' })],
      ],
      descendants: [
        e({ commit_id: 'd_merge', parent_commit_ids: ['a0', 'c0'], divergent: false, empty: false }),
      ],
    })
    const plan = buildKeepPlan(g, 1)
    expect(plan.nonEmptyDescendants[0].rebaseDests).toEqual(['c1'])  // MAX(0,2)=2 → keeper[2]
  })

  it('descendant of keeper ROOT (not tip) → ALSO excluded (multi-level stack)', () => {
    // 2-level stack [[a0,a1],[b0,b1]], keeperIdx=1 keeps a1+b1. A branch off
    // a1 (keeper's ROOT, not tip b1) has parent=a1 which is being KEPT — it
    // must not be abandoned. Tip-only filter would miss this (parent != b1).
    const g = mkGroup({
      changeIds: ['A', 'B'],
      versions: [
        [e({ commit_id: 'a0' }), e({ commit_id: 'a1' })],
        [e({ commit_id: 'b0' }), e({ commit_id: 'b1' })],
      ],
      descendants: [
        e({ commit_id: 'branch_off_keeper_root', parent_commit_ids: ['a1'], divergent: false, empty: true }),
        e({ commit_id: 'branch_off_loser_root', parent_commit_ids: ['a0'], divergent: false, empty: true }),
      ],
    })
    const plan = buildKeepPlan(g, 1)
    // branch_off_keeper_root must NOT be abandoned (a1 is kept).
    expect(plan.abandonCommitIds).not.toContain('branch_off_keeper_root')
    // branch_off_loser_root IS abandoned (a0 is being abandoned).
    expect(plan.abandonCommitIds).toContain('branch_off_loser_root')
  })

  it('empty descendant of loser → silent abandon (no confirm needed)', () => {
    // Empty descendants are likely auto-rebase leftovers. Abandon immediately;
    // only non-empty descendants need user confirmation.
    const g = mkGroup({
      changeIds: ['C'],
      versions: [[e({ commit_id: 'c0' }), e({ commit_id: 'c1' })]],
      descendants: [
        e({ commit_id: 'd_empty', parent_commit_ids: ['c0'], divergent: false, empty: true }),
        e({ commit_id: 'd_full', parent_commit_ids: ['c0'], divergent: false, empty: false }),
      ],
    })
    const plan = buildKeepPlan(g, 1)
    expect(new Set(plan.abandonCommitIds)).toEqual(new Set(['c0', 'd_empty']))
    expect(plan.nonEmptyDescendants.map(d => d.commit_id)).toEqual(['d_full'])
  })

  it('a non-empty descendant is not in rebaseSources until the confirm', () => {
    // buildKeepPlan produces the pre-confirm plan: its rebaseSources holds only
    // empty descendants something hangs on. Confirm either appends a non-empty
    // one to abandonCommitIds (discard) or to rebaseSources (keep) — never both.
    const g = mkGroup({
      changeIds: ['X'],
      versions: [[e({ commit_id: 'x0' }), e({ commit_id: 'x1' })]],
      descendants: [e({ commit_id: 'd', parent_commit_ids: ['x0'], divergent: false, empty: false })],
    })
    expect(buildKeepPlan(g, 1).rebaseSources).toEqual([])
  })
})
describe('buildKeepPlan — a merge descendant keeps its other parents', () => {
  // `rebase -s D -d <keeper>` would set D's whole parent set to the keeper:
  // a megamerge on the losing copy would lose its other branches, and their
  // content with them.
  it('replaces only the losing parent, in its place', () => {
    const g = mkGroup({
      changeIds: ['X'],
      versions: [[e({ commit_id: 'x0' }), e({ commit_id: 'x1' })]],
      descendants: [e({ commit_id: 'mega', parent_commit_ids: ['main', 'x0', 'feature'], divergent: false })],
    })
    expect(buildKeepPlan(g, 1).nonEmptyDescendants[0].rebaseDests).toEqual(['main', 'x1', 'feature'])
  })
  it('several losing parents become the one keeper at their deepest level', () => {
    const g = mkGroup({
      changeIds: ['A', 'B'],
      versions: [
        [e({ commit_id: 'a0' }), e({ commit_id: 'a1' })],
        [e({ commit_id: 'b0' }), e({ commit_id: 'b1' })],
      ],
      descendants: [e({ commit_id: 'm', parent_commit_ids: ['a0', 'other', 'b0'], divergent: false })],
    })
    expect(buildKeepPlan(g, 1).nonEmptyDescendants[0].rebaseDests).toEqual(['b1', 'other'])
  })
  // The empty one holds M up, so it is rebased too, and stays M's parent.
  it('an empty descendant a merge sits on is rebased, and stays its parent', () => {
    const g = mkGroup({
      changeIds: ['A', 'B'],
      versions: [
        [e({ commit_id: 'a0' }), e({ commit_id: 'a1' })],
        [e({ commit_id: 'b0', parent_commit_ids: ['a0'] }), e({ commit_id: 'b1', parent_commit_ids: ['a1'] })],
      ],
      descendants: [
        e({ commit_id: 'm', parent_commit_ids: ['empty', 'a0'], divergent: false }),
        e({ commit_id: 'empty', parent_commit_ids: ['b0'], divergent: false, empty: true }),
      ],
    })
    const plan = buildKeepPlan(g, 1)
    expect(plan.abandonCommitIds).toEqual(['a0', 'b0'])
    expect(plan.rebaseSources).toEqual([{ source: 'empty', dests: ['b1'] }])
    expect(plan.nonEmptyDescendants[0].rebaseDests).toEqual(['empty', 'a1'])
  })
  // P is dropped (the kept a1 sits on it): as a parent of M it counts as a
  // losing one — kept as a parent, the abandon would move M onto a0's own
  // parent (on root(), jj 0.40 refuses the merge).
  it('a dropped empty descendant counts as a losing parent', () => {
    const g = mkGroup({
      changeIds: ['A'],
      versions: [[e({ commit_id: 'a0' }), e({ commit_id: 'a1', parent_commit_ids: ['p'] })]],
      descendants: [
        e({ commit_id: 'p', parent_commit_ids: ['a0'], divergent: false, empty: true }),
        e({ commit_id: 'm', parent_commit_ids: ['p', 'other'], divergent: false }),
      ],
    })
    const plan = buildKeepPlan(g, 1)
    expect(plan.abandonCommitIds).toContain('p')
    expect(plan.nonEmptyDescendants[0].rebaseDests).toEqual(['a1', 'other'])
  })
  // P, dropped because the kept a1 sits on it, merges a0 with a branch b. M,
  // on P and a0, goes onto a1 alone: a1 already has b below it (through P),
  // so b as a second destination would be a redundant parent. leadsTo keeps
  // only the keeper for a descendant a kept version sits on. Classified from
  // the entries, as the panel does; TestIntegration_KeepAbandonAnyway runs
  // the plan on real jj.
  it('a dropped descendant a kept version sits on leads to the keeper alone', () => {
    const [grp] = classify([
      e({ change_id: 'A', commit_id: 'a0', parent_commit_ids: ['trunk'] }),
      e({ change_id: 'A', commit_id: 'a1', parent_commit_ids: ['p'] }),
      e({ change_id: 'P', commit_id: 'p', parent_commit_ids: ['a0', 'b'], divergent: false, empty: true }),
      e({ change_id: 'M', commit_id: 'm', parent_commit_ids: ['p', 'a0'], divergent: false }),
    ])
    const plan = buildKeepPlan(grp, 1)
    expect(plan.abandonCommitIds).toEqual(['a0', 'p'])
    expect(plan.nonEmptyDescendants.map(d => [d.commit_id, d.rebaseDests])).toEqual([['m', ['a1']]])
  })
})

// An empty descendant holds no content, but it can hold work up. Abandoned,
// jj moved what sat on it onto the losing stack's own parents (trunk, or root):
// off the kept copy, and, for the megamerge workflow's empty merge commit, out
// of the megamerge. So it's rebased like a non-empty one, with no question:
// the work follows it.
describe('buildKeepPlan — an empty descendant something hangs on', () => {
  const plan = (d: Partial<DivergenceEntry>) => buildKeepPlan(mkGroup({
    changeIds: ['X'],
    versions: [[e({ commit_id: 'x0' }), e({ commit_id: 'x1' })]],
    descendants: [e({ change_id: 'E', commit_id: 'mega', parent_commit_ids: ['x0', 'b'], divergent: false, empty: true, ...d })],
  }), 1)
  const withEntries = (extra: DivergenceEntry[]) => {
    const g = mkGroup({
      changeIds: ['X'],
      versions: [[e({ commit_id: 'x0' }), e({ commit_id: 'x1' })]],
      descendants: [e({ change_id: 'E', commit_id: 'mega', parent_commit_ids: ['x0', 'b'], divergent: false, empty: true })],
    })
    return buildKeepPlan({ ...g, entries: [...g.entries, ...extra] }, 1)
  }

  it('nothing on it: abandoned with the losers', () => {
    expect(plan({}).abandonCommitIds).toEqual(['x0', 'mega'])
    expect(plan({}).rebaseSources).toEqual([])
  })
  it('work on top: rebased, keeping its other parents, and not asked about', () => {
    const p = withEntries([e({ change_id: 'F', commit_id: 'f', parent_commit_ids: ['mega'], divergent: false })])
    expect(p.rebaseSources).toEqual([{ source: 'mega', dests: ['x1', 'b'] }])
    expect(p.abandonCommitIds).toEqual(['x0'])
    expect(p.nonEmptyDescendants).toEqual([])
  })
  it('a bookmark on it: rebased (abandoned, the bookmark went to its surviving parents)', () => {
    expect(plan({ bookmarks: ['feat'] }).rebaseSources.map(r => r.source)).toEqual(['mega'])
  })
  it('a working copy on it: rebased (abandoned, the working copy went to its surviving parents)', () => {
    expect(plan({ any_working_copy: true, is_working_copy: true }).rebaseSources.map(r => r.source)).toEqual(['mega'])
    expect(plan({ any_working_copy: true }).rebaseSources.map(r => r.source)).toEqual(['mega']) // another workspace's
  })
  // x2, a third copy, sits on E with @ on it (r_under_loser_wc in the review
  // of #149): @ reaches E only through x2, which the plan abandons — jj moves
  // @ itself. Held up by "an ancestor of some working copy", E was rebased,
  // rewriting x2 before the abandon named it: keepSteps refused the Keep.
  const underLoser = (more: DivergenceEntry[]) => {
    const g = mkGroup({
      changeIds: ['X'],
      versions: [[e({ commit_id: 'x0' }), e({ commit_id: 'x1' }), e({ commit_id: 'x2', parent_commit_ids: ['e'], wc_reachable: true, ...(more.length ? {} : { is_working_copy: true, any_working_copy: true }) })]],
      descendants: [e({ change_id: 'E', commit_id: 'e', parent_commit_ids: ['x0'], divergent: false, empty: true, wc_reachable: true }), ...more],
    })
    return buildKeepPlan(g, 1)
  }
  it('a working copy only on a losing version above it: dropped', () => {
    const p = underLoser([])
    expect(p.abandonCommitIds).toEqual(['x0', 'x2', 'e'])
    expect(p.rebaseSources).toEqual([])
    expect(() => keepSteps(p)).not.toThrow()
  })
  // ... with @ an empty commit on x2 (r_under_loser_wc_top): that one holds
  // the working copy, so it moves onto the keeper; E is dropped.
  it('a working copy on an empty commit on a losing version above it: that one is rebased, it is dropped', () => {
    const p = underLoser([e({ change_id: 'T', commit_id: 'top', parent_commit_ids: ['x2'], divergent: false, empty: true, wc_reachable: true, is_working_copy: true, any_working_copy: true })])
    expect(p.rebaseSources).toEqual([{ source: 'top', dests: ['x1'] }])
    expect(p.abandonCommitIds).toEqual(['x0', 'x2', 'e'])
    expect(() => keepSteps(p)).not.toThrow()
  })
  // x2, a third copy, sits on E: abandoned with the losers, it holds nothing
  // up. Rebasing E would rewrite x2 before the abandon names it.
  it('a losing version on it: dropped', () => {
    const p = buildKeepPlan(mkGroup({
      changeIds: ['X'],
      versions: [[e({ commit_id: 'x0' }), e({ commit_id: 'x1' }), e({ commit_id: 'x2', parent_commit_ids: ['e'] })]],
      descendants: [e({ change_id: 'E', commit_id: 'e', parent_commit_ids: ['x0'], divergent: false, empty: true })],
    }), 1)
    expect(p.abandonCommitIds).toEqual(['x0', 'x2', 'e'])
    expect(p.rebaseSources).toEqual([])
    expect(() => keepSteps(p)).not.toThrow()
  })
  const stack = (descendants: DivergenceEntry[], more: DivergenceEntry[] = []) => {
    const g = mkGroup({
      changeIds: ['X', 'Y'],
      versions: [
        [e({ change_id: 'X', commit_id: 'x0' }), e({ change_id: 'X', commit_id: 'x1' })],
        [e({ change_id: 'Y', commit_id: 'y0', parent_commit_ids: ['x0'] }), e({ change_id: 'Y', commit_id: 'y1', parent_commit_ids: ['x1'] })],
      ],
      descendants,
    })
    return buildKeepPlan({ ...g, entries: [...g.entries, ...more] }, 1)
  }
  // E2, an empty merge of E1 and y0, holds nothing up: both are dropped.
  it('only a dropped one on it: dropped too', () => {
    const p = stack([
      e({ change_id: 'E1', commit_id: 'e1', parent_commit_ids: ['x0'], divergent: false, empty: true }),
      e({ change_id: 'E2', commit_id: 'e2', parent_commit_ids: ['e1', 'y0'], divergent: false, empty: true }),
    ])
    expect(p.abandonCommitIds).toEqual(['x0', 'y0', 'e1', 'e2'])
    expect(p.rebaseSources).toEqual([])
  })
  it('a held one on it: rebased too, and stays its parent', () => {
    const p = stack([
      e({ change_id: 'E1', commit_id: 'e1', parent_commit_ids: ['x0'], divergent: false, empty: true }),
      e({ change_id: 'E2', commit_id: 'e2', parent_commit_ids: ['e1', 'y0'], divergent: false, empty: true }),
    ], [e({ change_id: 'F', commit_id: 'f', parent_commit_ids: ['e2'], divergent: false })])
    expect(p.abandonCommitIds).toEqual(['x0', 'y0'])
    expect(p.rebaseSources).toEqual([{ source: 'e1', dests: ['x1'] }, { source: 'e2', dests: ['e1', 'y1'] }])
  })
  // Rebased onto x1, P would sit on its own descendant.
  it('a kept version on it: dropped as before', () => {
    const p = buildKeepPlan(mkGroup({
      changeIds: ['X'],
      versions: [[e({ commit_id: 'x0' }), e({ commit_id: 'x1', parent_commit_ids: ['p'] })]],
      descendants: [e({ change_id: 'P', commit_id: 'p', parent_commit_ids: ['x0'], divergent: false, empty: true })],
    }), 1)
    expect(p.abandonCommitIds).toEqual(['x0', 'p'])
    expect(p.rebaseSources).toEqual([])
  })
})

// "Abandon anyway" abandons the non-empty descendants, and jj's abandon moves
// what sits on them onto what they sat on (trunk, for a stack's root). Their
// content is kept, but they leave the stack: the confirm names them, and where
// they go. The review of #151, finding 2.
describe('carriedOff — what an abandon moves without the plan naming it', () => {
  const x = (o: Partial<DivergenceEntry>) => e({ change_id: 'X', ...o })
  const plan = (more: DivergenceEntry[], choice: 'abandon' | 'rebase' = 'abandon') => {
    const grp = mkGroup({
      changeIds: ['X'],
      versions: [[x({ commit_id: 'x0', parent_commit_ids: ['trunk'] }), x({ commit_id: 'x1', parent_commit_ids: ['trunk'] })]],
      descendants: [e({ change_id: 'D', commit_id: 'd', parent_commit_ids: ['x0'], divergent: false, description: 'listed' })],
    })
    return buildKeepPlan({ ...grp, entries: [...grp.entries, ...more] }, 1, choice)
  }
  const w = (o: Partial<DivergenceEntry>) => e({ change_id: 'W', commit_id: 'w', parent_commit_ids: ['d'], divergent: false, description: 'on top', ...o })
  const ontoIds = (p: ReturnType<typeof plan>) => carriedOff(p).map(c => c.onto.map(d => d.commitId))

  it('a commit on an abandoned descendant goes where the abandon leaves it', () => {
    expect(carriedOff(plan([w({})])).map(c => [c.entry.commit_id, c.onto.map(d => d.commitId)])).toEqual([['w', ['trunk']]])
  })

  it('a merge keeps its other parents', () => {
    expect(ontoIds(plan([w({ parent_commit_ids: ['d', 'z'] })]))).toEqual([['trunk', 'z']])
  })

  // Each destination is named as the panel shows commits: its id and first
  // line, read off the entries it is a parent of (trunk and a side branch are
  // outside the divergence revset). The review of #154, finding 4.
  it('names each destination with its description', () => {
    const p = plan([w({ parent_commit_ids: ['d', 'z'], parent_descriptions: ['listed', 'side branch'] })])
    const withTrunk = { ...p, entries: p.entries.map(en => en.change_id === 'X' ? { ...en, parent_descriptions: ['trunk work'] } : en) }
    expect(carriedOff(withTrunk)[0].onto).toEqual([
      { commitId: 'trunk', description: 'trunk work', root: false },
      { commitId: 'z', description: 'side branch', root: false },
    ])
  })

  // The review of #154, finding 3: on a stack based at the root commit, a
  // merge with a side branch Z ends up on Z alone (jj 0.48 drops root from its
  // parents; jj 0.40 refuses the abandon outright). A chain still goes on root.
  it('the root commit is a destination only alone', () => {
    const root = '0'.repeat(40)
    const onRoot = (more: DivergenceEntry[]) => {
      const grp = mkGroup({
        changeIds: ['X'],
        versions: [[x({ commit_id: 'x0', parent_commit_ids: [root] }), x({ commit_id: 'x1', parent_commit_ids: [root] })]],
        descendants: [e({ change_id: 'D', commit_id: 'd', parent_commit_ids: ['x0'], divergent: false, description: 'listed' })],
      })
      return buildKeepPlan({ ...grp, entries: [...grp.entries, ...more] }, 1, 'abandon')
    }
    expect(carriedOff(onRoot([w({ parent_commit_ids: ['d', 'z'] })])).map(c => c.onto.map(d => d.commitId))).toEqual([['z']])
    expect(carriedOff(onRoot([w({})]))[0].onto).toEqual([{ commitId: root, description: '', root: true }])
  })

  it('only the first commit on top is named; what sits on it goes with it', () => {
    expect(carriedOff(plan([w({}), e({ change_id: 'V', commit_id: 'v', parent_commit_ids: ['w'], divergent: false })])).map(c => c.entry.commit_id)).toEqual(['w'])
  })

  it('nothing on top, or rebased onto the keeper (it follows): nothing to name', () => {
    expect(carriedOff(plan([]))).toEqual([])
    expect(carriedOff(plan([w({})], 'rebase'))).toEqual([])
  })

  // The kept version sitting on a dropped descendant moves too, but it is
  // what the user chose to keep.
  it('a kept version is not named', () => {
    const grp = mkGroup({
      changeIds: ['X'],
      versions: [[x({ commit_id: 'x0', parent_commit_ids: ['trunk'] }), x({ commit_id: 'x1', parent_commit_ids: ['p'] })]],
      descendants: [e({ change_id: 'P', commit_id: 'p', parent_commit_ids: ['x0'], divergent: false, empty: true })],
    })
    expect(carriedOff(buildKeepPlan(grp, 1, 'abandon'))).toEqual([])
  })
})

// A bookmark on a descendant the plan abandons (bm_on_collateral on real jj,
// divergence-keep.jj.test.ts). Left to jj's abandon (--retain-bookmarks), it
// went past the whole dropped stack to trunk, with no step and no word in the
// confirm: a push from there moved the remote branch back to trunk.
describe('buildKeepPlan — a bookmark on a descendant it abandons', () => {
  const stack = (d: Partial<DivergenceEntry>, bookmarks: { x0?: string[] } = {}) => mkGroup({
    changeIds: ['X', 'Y'],
    versions: [
      [e({ change_id: 'X', commit_id: 'x0', parent_commit_ids: ['trunk'], bookmarks: bookmarks.x0 ?? [] }), e({ change_id: 'X', commit_id: 'x1', parent_commit_ids: ['trunk'], description: 'x one' })],
      [e({ change_id: 'Y', commit_id: 'y0', parent_commit_ids: ['x0'] }), e({ change_id: 'Y', commit_id: 'y1', parent_commit_ids: ['x1'], description: 'y one' })],
    ],
    descendants: [e({ change_id: 'D', commit_id: 'd', parent_commit_ids: ['y0'], divergent: false, bookmarks: ['wip'], description: 'wip work', ...d })],
  })

  it('"Abandon anyway": a step moves it to the kept version it sat on, and the confirm names it', () => {
    const p = buildKeepPlan(stack({}), 1, 'abandon')
    expect(p.bookmarkRepoints).toEqual([{ name: 'wip', targetCommitId: 'y1', from: 'd' }])
    expect(bookmarksOffAbandoned(p).map(b => [b.name, b.from.description, b.onto.commit_id, b.onto.description])).toEqual([['wip', 'wip work', 'y1', 'y one']])
    // After the abandon; stopped before it, the bookmark is where the abandon left it.
    expect(keepSteps(p).at(-1)).toMatchObject({ kind: 'bookmark', name: 'wip', target: 'y1', leftOn: ['trunk'] })
  })

  it('on a merge of two levels: the kept version at the higher one, as its rebase would', () => {
    const p = buildKeepPlan(stack({ parent_commit_ids: ['x0', 'y0'] }), 1, 'abandon')
    expect(p.bookmarkRepoints).toEqual([{ name: 'wip', targetCommitId: 'y1', from: 'd' }])
    const low = buildKeepPlan(stack({ parent_commit_ids: ['x0', 'side'] }), 1, 'abandon')
    expect(low.bookmarkRepoints).toEqual([{ name: 'wip', targetCommitId: 'x1', from: 'd' }])
  })

  it('"Rebase onto keeper": it moves with its commit; no step, nothing to name', () => {
    const p = buildKeepPlan(stack({}), 1, 'rebase')
    expect(p.bookmarkRepoints).toEqual([])
    expect(bookmarksOffAbandoned(p)).toEqual([])
  })

  // On a dropped version too (a conflicted bookmark): that version's rule
  // decides, and the bookmark is set once.
  it('also on a dropped version: set once, to that version\'s keeper', () => {
    const p = buildKeepPlan(stack({}, { x0: ['wip'] }), 1, 'abandon')
    expect(p.bookmarkRepoints).toEqual([{ name: 'wip', targetCommitId: 'x1' }])
  })

  // An empty one a kept version sits on is abandoned without a question; its
  // bookmark goes to the kept version too. That kept version is the one the
  // abandon moves, so, as for a bookmark on the dropped x0 in this shape
  // (keepSteps' "rewritten by an earlier step"), the Keep is refused before
  // anything runs rather than leave the bookmark on trunk.
  it('an empty one a kept version sits on, abandoned unasked', () => {
    const g = mkGroup({
      changeIds: ['X'],
      versions: [[e({ change_id: 'X', commit_id: 'x0', parent_commit_ids: ['trunk'] }), e({ change_id: 'X', commit_id: 'x1', parent_commit_ids: ['p'] })]],
      descendants: [e({ change_id: 'P', commit_id: 'p', parent_commit_ids: ['x0'], divergent: false, empty: true, bookmarks: ['held'] })],
    })
    const p = buildKeepPlan(g, 1)
    expect(p.abandonCommitIds).toContain('p')
    expect(p.bookmarkRepoints).toEqual([{ name: 'held', targetCommitId: 'x1', from: 'p' }])
    expect(() => keepSteps(p)).toThrow(/rewritten by an earlier step/)
  })
})

// The confirm's two answers plan again. "Abandon anyway" counts the non-empty
// descendants as losing: patched into the asked-for plan instead, an empty
// commit only they sat on stayed behind on the kept copy, and one that stays
// kept them as a parent, so their abandon moved it onto their own parents (a
// redundant trunk parent; on root(), jj 0.40 refused the merge and the Keep
// stopped partway). The review of #149, finding 2.
describe('buildKeepPlan — the confirm\'s answers', () => {
  const stack = (descendants: DivergenceEntry[], more: DivergenceEntry[] = []) => {
    const g = mkGroup({
      changeIds: ['X', 'Y'],
      versions: [
        [e({ change_id: 'X', commit_id: 'x0' }), e({ change_id: 'X', commit_id: 'x1' })],
        [e({ change_id: 'Y', commit_id: 'y0', parent_commit_ids: ['x0'] }), e({ change_id: 'Y', commit_id: 'y1', parent_commit_ids: ['x1'] })],
      ],
      descendants,
    })
    return { ...g, entries: [...g.entries, ...more] }
  }
  // r_empty_parent_abandon: M, a merge of the empty E (on x0) and y0.
  const emptyParent = () => stack([
    e({ change_id: 'M', commit_id: 'm', parent_commit_ids: ['e', 'y0'], divergent: false }),
    e({ change_id: 'E', commit_id: 'e', parent_commit_ids: ['x0'], divergent: false, empty: true }),
  ])
  // r_mm_collateral_branch: B, non-empty on x0; E, an empty merge of y0 and B; the work F on E.
  const branch = (bParents = ['x0']) => stack([
    e({ change_id: 'B', commit_id: 'b', parent_commit_ids: bParents, divergent: false }),
    e({ change_id: 'E', commit_id: 'mega', parent_commit_ids: ['y0', 'b'], divergent: false, empty: true }),
  ], [e({ change_id: 'F', commit_id: 'f', parent_commit_ids: ['mega'], divergent: false })])

  it('asked: the non-empty ones wait for the answer, and hold up the empty ones they sit on', () => {
    const p = buildKeepPlan(emptyParent(), 1)
    expect(p.nonEmptyDescendants.map(d => [d.commit_id, d.rebaseDests])).toEqual([['m', ['e', 'y1']]])
    expect(p.rebaseSources).toEqual([{ source: 'e', dests: ['x1'] }])
    expect(p.abandonCommitIds).toEqual(['x0', 'y0'])
  })
  it('"Rebase onto keeper": the non-empty ones follow the plan\'s own rebases', () => {
    const p = buildKeepPlan(emptyParent(), 1, 'rebase')
    expect(p.nonEmptyDescendants).toEqual([])
    expect(p.rebaseSources).toEqual([{ source: 'e', dests: ['x1'] }, { source: 'm', dests: ['e', 'y1'] }])
    expect(p.abandonCommitIds).toEqual(['x0', 'y0'])
  })
  it('"Abandon anyway": an empty one only they sit on is abandoned with them', () => {
    const p = buildKeepPlan(emptyParent(), 1, 'abandon')
    expect(p.nonEmptyDescendants).toEqual([])
    expect(p.rebaseSources).toEqual([])
    expect(p.abandonCommitIds).toEqual(['x0', 'y0', 'e', 'm'])
  })
  it('"Abandon anyway": an empty one that stays leaves them out of its parents', () => {
    const p = buildKeepPlan(branch(), 1, 'abandon')
    expect(p.rebaseSources).toEqual([{ source: 'mega', dests: ['y1'] }])
    expect(p.abandonCommitIds).toEqual(['x0', 'y0', 'b'])
    expect(keepSteps(p).map(s => s.kind)).toEqual(['rebase', 'abandon'])
    // "Rebase onto keeper" keeps B, and E keeps it as a parent.
    expect(buildKeepPlan(branch(), 1, 'rebase').rebaseSources).toEqual([{ source: 'mega', dests: ['y1', 'b'] }, { source: 'b', dests: ['x1'] }])
  })
  // jj's own abandon of B would put E on B's parents that survive: another
  // branch Z that B merged in stays under E.
  it('"Abandon anyway": an empty one that stays takes their other parents in their place', () => {
    expect(buildKeepPlan(branch(['x0', 'z']), 1, 'abandon').rebaseSources).toEqual([{ source: 'mega', dests: ['y1', 'z'] }])
  })
})

describe('keepSteps', () => {
  // The plan once the confirm said "Rebase onto keeper".
  const confirmed = (g: DivergenceGroup, k: number) => buildKeepPlan(g, k, 'rebase')
  const x = (over: Partial<DivergenceEntry>) => e({ change_id: 'X', ...over })
  const versions = () => [[x({ commit_id: 'x0', bookmarks: ['feat'] }), x({ commit_id: 'x1' })]]

  it('rebase, abandon, bookmark — the first binds the whole group, each later one the commits it names and the kept versions', () => {
    const g = mkGroup({
      changeIds: ['X'], versions: versions(),
      descendants: [e({ change_id: 'D', commit_id: 'd', parent_commit_ids: ['x0'], divergent: false })],
    })
    expect(keepSteps(confirmed(g, 1))).toEqual([
      { kind: 'rebase', sources: ['d'], dests: ['x1'], bound: ['x0', 'x1', 'd'] },
      { kind: 'abandon', revisions: ['x0'], bound: ['x0', 'x1'] },
      { kind: 'bookmark', name: 'feat', target: 'x1', leftOn: [], bound: ['x1'] },
    ])
  })

  it('with nothing to rebase, the abandon is first and binds the whole group', () => {
    const g = mkGroup({ changeIds: ['X'], versions: versions() })
    expect(keepSteps(buildKeepPlan(g, 1))[0]).toEqual({ kind: 'abandon', revisions: ['x0'], bound: ['x0', 'x1'] })
  })

  // The review of #143's shape: S and D share a destination and are listed
  // before M, a merge of D and the losing y0. The first rebase moves S, D and
  // M; M's old id names a hidden commit, and rebasing it brought it back.
  it('a commit an earlier step rewrote is named by its change id, and not bound', () => {
    const g = mkGroup({
      changeIds: ['X', 'Y'],
      versions: [
        [x({ commit_id: 'x0' }), x({ commit_id: 'x1' })],
        [e({ change_id: 'Y', commit_id: 'y0', parent_commit_ids: ['x0'] }), e({ change_id: 'Y', commit_id: 'y1', parent_commit_ids: ['x1'] })],
      ],
      descendants: [
        e({ change_id: 'S', commit_id: 's', parent_commit_ids: ['x0'], divergent: false }),
        e({ change_id: 'M', commit_id: 'm', parent_commit_ids: ['d', 'y0'], divergent: false }),
        e({ change_id: 'D', commit_id: 'd', parent_commit_ids: ['x0'], divergent: false }),
      ],
    })
    const steps = keepSteps(confirmed(g, 1))
    expect(steps.slice(0, 2)).toEqual([
      { kind: 'rebase', sources: ['s', 'd'], dests: ['x1'], bound: ['x0', 'x1', 'y0', 'y1', 's', 'm', 'd'] },
      { kind: 'rebase', sources: ['M'], dests: ['D', 'y1'], bound: ['y1', 'x1'] },
    ])
    expect(steps[2]).toEqual({ kind: 'abandon', revisions: ['x0', 'y0'], bound: ['x0', 'y0', 'x1', 'y1'] })
  })

  // jj lists M before D unless another source shares D's destination: M's
  // rebase runs first, by commit id, and D's rebase then moves M again.
  it('with the merge first, every step names commit ids, none rewritten yet', () => {
    const g = mkGroup({
      changeIds: ['X', 'Y'],
      versions: [
        [x({ commit_id: 'x0' }), x({ commit_id: 'x1' })],
        [e({ change_id: 'Y', commit_id: 'y0', parent_commit_ids: ['x0'] }), e({ change_id: 'Y', commit_id: 'y1', parent_commit_ids: ['x1'] })],
      ],
      descendants: [
        e({ change_id: 'M', commit_id: 'm', parent_commit_ids: ['d', 'y0'], divergent: false }),
        e({ change_id: 'D', commit_id: 'd', parent_commit_ids: ['x0'], divergent: false }),
      ],
    })
    expect(keepSteps(confirmed(g, 1)).slice(0, 2).map(s => s.kind === 'rebase' && [s.sources, s.dests])).toEqual([
      [['m'], ['d', 'y1']],
      [['d'], ['x1']],
    ])
  })

  // The megamerge workflow, the review of #146's shape: an empty merge E of
  // the dropped y0 and B, the work F on top. On main E was abandoned: F
  // landed on B alone (jj 0.48), or the abandon failed (jj 0.40).
  it('an empty megamerge with work on top is rebased onto the kept copy, keeping its other branch', () => {
    const g = mkGroup({
      changeIds: ['X', 'Y'],
      versions: [
        [x({ commit_id: 'x0' }), x({ commit_id: 'x1' })],
        [e({ change_id: 'Y', commit_id: 'y0', parent_commit_ids: ['x0'] }), e({ change_id: 'Y', commit_id: 'y1', parent_commit_ids: ['x1'] })],
      ],
      descendants: [e({ change_id: 'E', commit_id: 'mega', parent_commit_ids: ['y0', 'b'], divergent: false, empty: true })],
    })
    const plan = buildKeepPlan({ ...g, entries: [...g.entries, e({ change_id: 'F', commit_id: 'f', parent_commit_ids: ['mega'], divergent: false })] }, 1)
    expect(plan.nonEmptyDescendants).toEqual([]) // no confirm
    expect(keepSteps(plan)).toEqual([
      { kind: 'rebase', sources: ['mega'], dests: ['y1', 'b'], bound: ['x0', 'x1', 'y0', 'y1', 'mega', 'b'] },
      { kind: 'abandon', revisions: ['x0', 'y0'], bound: ['x0', 'y0', 'x1', 'y1'] },
    ])
  })

  // An empty megamerge E of the dropped x0 and B, under a merge M of E and the
  // dropped y0. On main E was abandoned and M rebased onto y1 alone: B's
  // content dropped out of M's tree.
  it('a merge on an empty megamerge keeps it, and the megamerge keeps its branch', () => {
    const g = mkGroup({
      changeIds: ['X', 'Y'],
      versions: [
        [x({ commit_id: 'x0' }), x({ commit_id: 'x1' })],
        [e({ change_id: 'Y', commit_id: 'y0', parent_commit_ids: ['x0'] }), e({ change_id: 'Y', commit_id: 'y1', parent_commit_ids: ['x1'] })],
      ],
      descendants: [
        e({ change_id: 'M', commit_id: 'm', parent_commit_ids: ['mega', 'y0'], divergent: false }),
        e({ change_id: 'E', commit_id: 'mega', parent_commit_ids: ['x0', 'b'], divergent: false, empty: true }),
      ],
    })
    expect(keepSteps(confirmed(g, 1)).map(s => s.kind === 'rebase' ? [s.sources, s.dests] : s.kind)).toEqual([
      [['mega'], ['x1', 'b']],
      [['M'], ['E', 'y1']],
      'abandon',
    ])
  })

  it('an empty descendant a rebase moved is abandoned by change id', () => {
    const g = mkGroup({
      changeIds: ['X'], versions: versions(),
      descendants: [
        e({ change_id: 'D', commit_id: 'd', parent_commit_ids: ['x0'], divergent: false }),
        e({ change_id: 'E', commit_id: 'empty', parent_commit_ids: ['d', 'x0'], divergent: false, empty: true }),
      ],
    })
    expect(keepSteps(confirmed(g, 1))[1]).toEqual({ kind: 'abandon', revisions: ['x0', 'E'], bound: ['x0', 'x1'] })
  })

  // The kept x1 sits on D, a non-empty descendant of the dropped x0: jj
  // refuses `rebase -s D -d x1` as a loop. With E's rebase first, that
  // refusal stopped the plan partway; it's refused before anything runs.
  it('throws, before anything runs, when a descendant would move onto a kept version that sits on it', () => {
    const g = mkGroup({
      changeIds: ['X'],
      versions: [[x({ commit_id: 'x0' }), x({ commit_id: 'x1', parent_commit_ids: ['d'] })]],
      descendants: [
        e({ change_id: 'E', commit_id: 'e', parent_commit_ids: ['x0'], divergent: false, empty: true, bookmarks: ['wip'] }),
        e({ change_id: 'D', commit_id: 'd', parent_commit_ids: ['x0'], divergent: false }),
      ],
    })
    expect(() => keepSteps(confirmed(g, 1))).toThrow(/the kept version sits on d/)
  })

  // No name is safe for a divergent commit lightjj rewrote: its commit id is
  // hidden by then, its change id names two copies. Here the kept x1 sits on
  // P, an empty descendant of the dropped x0: the abandon moves x1, and the
  // bookmark step would bring the old x1 back.
  it('throws, before anything runs, when a later step would name a divergent commit an earlier one rewrote', () => {
    const g = mkGroup({
      changeIds: ['X'],
      versions: [[x({ commit_id: 'x0', bookmarks: ['feat'] }), x({ commit_id: 'x1', parent_commit_ids: ['p'] })]],
      descendants: [e({ change_id: 'P', commit_id: 'p', parent_commit_ids: ['x0'], divergent: false, empty: true })],
    })
    expect(() => keepSteps(buildKeepPlan(g, 1))).toThrow(/rewritten by an earlier step/)
  })

  // The kept y1 is a merge of x1 and D, a descendant of the dropped x0: D's
  // rebase moves y1 too. Binding y1's old id at the abandon would refuse
  // lightjj's own rebase as a change made outside.
  it('a kept version an earlier step rewrote is no longer bound', () => {
    const g = mkGroup({
      changeIds: ['X', 'Y'],
      versions: [
        [x({ commit_id: 'x0' }), x({ commit_id: 'x1' })],
        [e({ change_id: 'Y', commit_id: 'y0', parent_commit_ids: ['x0'] }), e({ change_id: 'Y', commit_id: 'y1', parent_commit_ids: ['x1', 'd'] })],
      ],
      descendants: [e({ change_id: 'D', commit_id: 'd', parent_commit_ids: ['x0'], divergent: false })],
    })
    const steps = keepSteps(confirmed(g, 1))
    expect(steps[0]).toMatchObject({ kind: 'rebase', sources: ['d'], dests: ['x1'] })
    expect(steps[0].bound).toContain('y1') // the first step still checks the whole group
    expect(steps[1]).toEqual({ kind: 'abandon', revisions: ['x0', 'y0'], bound: ['x0', 'y0', 'x1'] })
  })

  // A megamerge of the dropped x0 and B, and D on x0 alone: their parent sets
  // start with the same commit but differ, so they're two rebases. One rebase
  // with the first's destinations would make D a merge with B; with the
  // second's, it would drop B from the megamerge.
  it('descendants are grouped by their whole parent set, not its first commit', () => {
    const g = mkGroup({
      changeIds: ['X'], versions: versions(),
      descendants: [
        e({ change_id: 'M', commit_id: 'mega', parent_commit_ids: ['x0', 'b'], divergent: false }),
        e({ change_id: 'D', commit_id: 'd', parent_commit_ids: ['x0'], divergent: false }),
      ],
    })
    expect(keepSteps(confirmed(g, 1)).filter(s => s.kind === 'rebase').map(s => s.kind === 'rebase' && [s.sources, s.dests])).toEqual([
      [['mega'], ['x1', 'b']],
      [['d'], ['x1']],
    ])
  })

  // `jj abandon --retain-bookmarks` moves a bookmark off a dropped copy onto
  // its nearest ancestor it doesn't abandon: trunk, under a dropped stack.
  // If the bookmark step then doesn't run, that's where the bookmark stays.
  describe('where the abandon leaves a bookmark', () => {
    const stack = (bookmarks: { x0?: string[]; x1?: string[]; y0?: string[] }) => mkGroup({
      changeIds: ['X', 'Y'],
      versions: [
        [x({ commit_id: 'x0', parent_commit_ids: ['trunk'], bookmarks: bookmarks.x0 ?? [] }), x({ commit_id: 'x1', parent_commit_ids: ['trunk'], bookmarks: bookmarks.x1 ?? [] })],
        [e({ change_id: 'Y', commit_id: 'y0', parent_commit_ids: ['x0'], bookmarks: bookmarks.y0 ?? [] }), e({ change_id: 'Y', commit_id: 'y1', parent_commit_ids: ['x1'] })],
      ],
    })
    const bookmarkSteps = (g: DivergenceGroup) => keepSteps(buildKeepPlan(g, 1)).filter(s => s.kind === 'bookmark')

    it('on the dropped stack, past every commit it drops', () => {
      expect(bookmarkSteps(stack({ y0: ['feat'] }))).toEqual([
        { kind: 'bookmark', name: 'feat', target: 'y1', leftOn: ['trunk'], bound: ['y1', 'x1'] },
      ])
    })

    // The kept version by its change id: the abandon left it the change's one
    // copy, and a rewrite outside lightjj, which is what stops the bookmark
    // step, gives it a new commit id.
    it('on the kept version too, when it was on both (a conflicted bookmark)', () => {
      expect(bookmarkSteps(stack({ x0: ['feat'], x1: ['feat'] }))[0]).toMatchObject({ name: 'feat', leftOn: ['trunk', 'X'] })
    })

    it('off a commit it drops; one a rebase moved is named by change id', () => {
      const g = mkGroup({
        changeIds: ['X'],
        versions: [[x({ commit_id: 'x0', bookmarks: ['feat'], parent_commit_ids: ['p'] }), x({ commit_id: 'x1' })]],
        descendants: [
          e({ change_id: 'E', commit_id: 'empty', parent_commit_ids: ['x0'], divergent: false, empty: true }),
          e({ change_id: 'F', commit_id: 'held', parent_commit_ids: ['x0'], divergent: false, empty: true, bookmarks: ['feat'] }),
          e({ change_id: 'D', commit_id: 'd', parent_commit_ids: ['x0'], divergent: false, bookmarks: ['feat'] }),
        ],
      })
      const steps = keepSteps(confirmed(g, 1))
      expect(steps.find(s => s.kind === 'abandon')).toMatchObject({ revisions: ['x0', 'empty'] })
      expect(steps.find(s => s.kind === 'bookmark')).toMatchObject({ leftOn: ['p', 'F', 'D'] })
    })
  })

  it('a parent outside the group is named and bound by commit id', () => {
    const g = mkGroup({
      changeIds: ['X'], versions: versions(),
      descendants: [e({ change_id: 'M', commit_id: 'mega', parent_commit_ids: ['main', 'x0'], divergent: false })],
    })
    expect(keepSteps(confirmed(g, 1))[0]).toMatchObject({ sources: ['mega'], dests: ['main', 'x1'] })
    expect(keepSteps(confirmed(g, 1))[0].bound).toContain('main')
  })
})

// --- buildKeepPlan — invariant sweeps (hand-enumerated + fast-check) ---
// The hand-picked cases document intent with named shapes. The fast-check
// block re-runs the SAME invariants over generated shapes — the win is
// shrinking: a failure reports the minimal {levels,cols,…} that breaks.
// Wrong-column abandon = data loss, so every invariant corresponds to "if
// this fails, a Keep click destroys user work".

type SweepShape = {
  levels: number; cols: number
  // held: a bookmark sits on the descendant — something hangs on it
  descendants: Array<{ parentLevel: number; parentCol: number; empty: boolean; held?: boolean }>
  bookmarksAtLevel?: Array<{ name: string; levelIdx: number }>
}

// Generate a group with {levels}×{cols} structure. Commit IDs are
// deterministic ("L{level}c{col}") so assertions can reference them.
function genGroup(shape: SweepShape): DivergenceGroup {
  const changeIds = Array.from({ length: shape.levels }, (_, i) => `CH${i}`)
  const bookmarksFor = (L: number) =>
    (shape.bookmarksAtLevel ?? []).filter(b => b.levelIdx === L).map(b => b.name)
  const versions: DivergenceEntry[][] = []
  for (let L = 0; L < shape.levels; L++) {
    const level: DivergenceEntry[] = []
    for (let c = 0; c < shape.cols; c++) {
      level.push(e({
        change_id: changeIds[L], commit_id: `L${L}c${c}`,
        parent_commit_ids: L === 0 ? [`trunk${c}`] : [`L${L-1}c${c}`],
        parent_change_ids: L === 0 ? ['TRUNK'] : [changeIds[L-1]],
        bookmarks: bookmarksFor(L),
      }))
    }
    versions.push(level)
  }
  return mkGroup({
    changeIds, versions,
    descendants: shape.descendants.map((d, i) => e({
      change_id: `D${i}`, commit_id: `desc${i}`,
      parent_commit_ids: [`L${d.parentLevel}c${d.parentCol}`],
      parent_change_ids: [changeIds[d.parentLevel]],
      divergent: false, empty: d.empty, bookmarks: d.held ? [`held${i}`] : [],
    })),
  })
}

// 8 structural invariants (4+5 also after each confirm answer). Shared by both
// sweep blocks so the property test can't drift from what the named cases assert.
function checkKeepPlanInvariants(shape: SweepShape, k: number): void {
  const g = genGroup(shape)
  const plan = buildKeepPlan(g, k)
  const keeperColumn = new Set(g.versions.map(l => l[k].commit_id))

  // 1: keeperCommitId is the tip of column k.
  expect(plan.keeperCommitId).toBe(g.versions[g.versions.length - 1][k].commit_id)
  // 2: abandonCommitIds is DISJOINT with keeper column.
  for (const id of plan.abandonCommitIds) expect(keeperColumn.has(id)).toBe(false)
  // 3: every losing-column commit IS abandoned.
  for (const level of g.versions)
    for (let i = 0; i < level.length; i++)
      if (i !== k) expect(plan.abandonCommitIds).toContain(level[i].commit_id)
  // 4+5: descendants — keeper-column appear nowhere; loser-column exactly one
  // of abandoned (empty, nothing on it) / rebased (empty, held) /
  // pending-confirm (non-empty).
  for (const [di, d] of g.descendants.entries()) {
    const inKeeper = d.parent_commit_ids.some(p => keeperColumn.has(p))
    const abandoned = plan.abandonCommitIds.includes(d.commit_id)
    const rebased = plan.rebaseSources.some(r => r.source === d.commit_id)
    const pending = plan.nonEmptyDescendants.some(n => n.commit_id === d.commit_id)
    if (inKeeper) {
      expect([abandoned, rebased, pending]).toEqual([false, false, false])
    } else {
      const held = shape.descendants[di].held ?? false
      expect([abandoned, rebased, pending]).toEqual([d.empty && !held, d.empty && held, !d.empty])
    }
  }
  // 6: bookmark repoints target SAME-LEVEL keeper (not tip).
  for (const bm of shape.bookmarksAtLevel ?? []) {
    const repoint = plan.bookmarkRepoints.find(r => r.name === bm.name)
    expect(repoint, `bookmark ${bm.name} must be repointed`).toBeDefined()
    expect(repoint!.targetCommitId).toBe(`L${bm.levelIdx}c${k}`)
  }
  // 4+5 after the confirm: each answer puts every non-empty loser-column
  // descendant in exactly one place, and asks nothing more.
  for (const answer of ['rebase', 'abandon'] as const) {
    const answered = buildKeepPlan(g, k, answer)
    expect(answered.nonEmptyDescendants).toEqual([])
    for (const [di, d] of g.descendants.entries()) {
      if (d.parent_commit_ids.some(p => keeperColumn.has(p))) continue
      const held = shape.descendants[di].held ?? false
      const abandoned = answered.abandonCommitIds.includes(d.commit_id)
      const rebased = answered.rebaseSources.some(r => r.source === d.commit_id)
      const toRebase = d.empty ? held : answer === 'rebase'
      expect([abandoned, rebased]).toEqual([!toRebase, toRebase])
    }
  }
  // 7: pre-confirm, rebaseSources holds only the held empty descendants.
  for (const r of plan.rebaseSources) expect(g.descendants.find(d => d.commit_id === r.source)?.empty).toBe(true)
  // 8: descendants rebase onto the keeper at the descendant's parent level
  // (NOT always tip) — mid-stack branch-offs land at the right height.
  for (let di = 0; di < shape.descendants.length; di++) {
    const sd = shape.descendants[di]
    if (sd.parentCol === k || (sd.empty && !sd.held)) continue
    const dests = sd.empty
      ? plan.rebaseSources.find(r => r.source === `desc${di}`)?.dests
      : plan.nonEmptyDescendants.find(n => n.commit_id === `desc${di}`)?.rebaseDests
    expect(dests).toEqual([`L${sd.parentLevel}c${k}`])
  }
}

describe('buildKeepPlan — invariant sweep (named shapes)', () => {
  const shapes: Array<SweepShape & { name: string }> = [
    { name: '1L×2C', levels: 1, cols: 2, descendants: [] },
    { name: '1L×3C', levels: 1, cols: 3, descendants: [] },
    { name: '3L×2C', levels: 3, cols: 2, descendants: [] },
    { name: '4L×2C + empty desc on loser tip', levels: 4, cols: 2,
      descendants: [{ parentLevel: 3, parentCol: 0, empty: true }] },
    { name: '3L×2C + non-empty desc on loser ROOT', levels: 3, cols: 2,
      descendants: [{ parentLevel: 0, parentCol: 0, empty: false }] },
    { name: '3L×2C + desc on keeper ROOT (when k=1)', levels: 3, cols: 2,
      descendants: [{ parentLevel: 0, parentCol: 1, empty: false }] },
    { name: '2L×2C + desc on BOTH columns', levels: 2, cols: 2,
      descendants: [
        { parentLevel: 1, parentCol: 0, empty: false },
        { parentLevel: 1, parentCol: 1, empty: false },
      ] },
    { name: '2L×3C + desc on middle col', levels: 2, cols: 3,
      descendants: [{ parentLevel: 1, parentCol: 1, empty: true }] },
    { name: '3L×2C + held empty desc mid-stack', levels: 3, cols: 2,
      descendants: [{ parentLevel: 1, parentCol: 0, empty: true, held: true }] },
    { name: '3L×2C + bookmark at mid-level', levels: 3, cols: 2, descendants: [],
      bookmarksAtLevel: [{ name: 'mid', levelIdx: 1 }] },
    { name: '4L×2C + bookmarks at root AND tip', levels: 4, cols: 2, descendants: [],
      bookmarksAtLevel: [{ name: 'r', levelIdx: 0 }, { name: 't', levelIdx: 3 }] },
  ]
  for (const shape of shapes)
    for (let k = 0; k < shape.cols; k++)
      it(`${shape.name}, keep col ${k}`, () => checkKeepPlanInvariants(shape, k))
})

describe('buildKeepPlan — property sweep (fast-check)', () => {
  const shapeArb = fc.record({
    levels: fc.integer({ min: 1, max: 5 }),
    cols: fc.integer({ min: 2, max: 4 }),
    descendants: fc.array(
      fc.record({ parentLevel: fc.nat({ max: 4 }), parentCol: fc.nat({ max: 3 }), empty: fc.boolean(), held: fc.boolean() }),
      { maxLength: 3 },
    ),
    bookmarksAtLevel: fc.array(fc.nat({ max: 4 }), { maxLength: 2 }),
  }).map(s => ({
    ...s,
    descendants: s.descendants.map(d => ({
      ...d, parentLevel: d.parentLevel % s.levels, parentCol: d.parentCol % s.cols,
    })),
    // Index-derived names — fc.string would let two entries share a name,
    // which buildKeepPlan correctly dedupes but checkKeepPlanInvariants'
    // find-by-name can't distinguish (would flake ~2-5% of runs).
    bookmarksAtLevel: s.bookmarksAtLevel.map((lv, i) => ({ name: `bm${i}`, levelIdx: lv % s.levels })),
  }))

  it('invariants 1-8 hold for all generated shapes × all keeperIdx', async () => {
    await fc.assert(fc.property(shapeArb, fc.nat({ max: 3 }), (shape, kRaw) =>
      checkKeepPlanInvariants(shape, kRaw % shape.cols)
    ), { numRuns: 200 })
  })
})

// --- classify — merge-parent gap (docs/jj-divergence.md:87 pin tests) ---
// findRoot walks parents[0] only. Divergent merge commits are a documented
// gap. These tests pin CURRENT behavior so a fix is an intentional test change,
// not a silent regression.
describe('classify — merge-parent gap (pin current behavior)', () => {
  it('merge with divergence on SECOND parent only: classified correctly (diff-parent)', () => {
    // X is a merge: parents = [A, B]. X/0 and X/1 share first parent A but
    // differ on second parent (B vs B'). classifyKind compares the full
    // parents.join(',') → different → diff-parent. CORRECT despite the gap
    // in findRoot (which isn't exercised here — A isn't divergent).
    const groups = classify([
      e({ change_id: 'X', commit_id: 'x0', parent_commit_ids: ['a', 'b0'], parent_change_ids: ['A', 'B'] }),
      e({ change_id: 'X', commit_id: 'x1', parent_commit_ids: ['a', 'b1'], parent_change_ids: ['A', 'B'] }),
    ])
    expect(groups).toHaveLength(1)
    expect(groups[0].kind).toBe('diff-parent')
    expect(groups[0].rootChangeId).toBe('X')
  })

  it('merge with divergent FIRST parent: chains via parents[0] (gap — may over-chain)', () => {
    // A is 2-way divergent. X is a merge with A as FIRST parent; X diverged
    // because A did. Current findRoot chains X under A via parents[0].
    // CORRECT for this shape. The gap: if X's divergence were on its SECOND
    // parent only (unrelated to A), findRoot would STILL chain (walks [0]
    // only) — that case is the test above which happens to work because A
    // isn't divergent there. Pin the happy-path behavior.
    const groups = classify([
      e({ change_id: 'A', commit_id: 'a0', parent_commit_ids: ['t0'], parent_change_ids: ['T'] }),
      e({ change_id: 'A', commit_id: 'a1', parent_commit_ids: ['t1'], parent_change_ids: ['T'] }),
      e({ change_id: 'X', commit_id: 'x0', parent_commit_ids: ['a0', 'b'], parent_change_ids: ['A', 'B'] }),
      e({ change_id: 'X', commit_id: 'x1', parent_commit_ids: ['a1', 'b'], parent_change_ids: ['A', 'B'] }),
    ])
    expect(groups).toHaveLength(1)
    expect(groups[0].rootChangeId).toBe('A')
    expect(groups[0].changeIds).toEqual(['A', 'X'])
  })

  it('diamond (both B copies from same A-commit): findRoot chains but alignColumns rejects', () => {
    // B is independently resolvable as same-parent (both from a0), but the
    // chain→reject path shows "compound, manual only" for both. No data loss
    // (Keep is disabled), but the user can't one-click resolve B. Future fix:
    // findRoot could add "parent commits DISTINCT across versions" to the
    // inherits check; for now, pin the safe-but-suboptimal behavior.
    const groups = classify([
      e({ change_id: 'A', commit_id: 'a0', parent_commit_ids: ['t0'], parent_change_ids: ['T'] }),
      e({ change_id: 'A', commit_id: 'a1', parent_commit_ids: ['t1'], parent_change_ids: ['T'] }),
      e({ change_id: 'B', commit_id: 'b0', parent_commit_ids: ['a0'], parent_change_ids: ['A'] }),
      e({ change_id: 'B', commit_id: 'b1', parent_commit_ids: ['a0'], parent_change_ids: ['A'] }),
    ])
    expect(groups).toHaveLength(1)
    expect(groups[0].changeIds).toEqual(['A', 'B'])  // chained
    expect(groups[0].alignable).toBe(false)           // but safely rejected
  })
})

// ── Refined classification (folded in from divergence-refined.test.ts) ──────
// computeRefinedKind decision table + findCrossColumnMerge. These lock the
// post-tree-delta taxonomy that DivergencePanel renders.

// Full decision-table — every cell. This IS the spec for computeRefinedKind.
// Rows mirror docs/jj-divergence.md §"Taxonomy" + the gating conditions.
describe('computeRefinedKind — decision table', () => {
  const table: Array<{
    name: string
    group: DivergenceGroup | null
    treeDelta: string[] | 'pending' | 'unknown'
    fileUnion: Set<string>
    expect: RefinedKind
  }> = [
    // ── Gating conditions (override everything below) ─────────────────────
    {
      name: 'group=null → pending (initial mount state)',
      group: null, treeDelta: [], fileUnion: new Set(),
      expect: 'pending',
    },
    {
      name: 'non-alignable → compound (overrides kind and a pending delta)',
      group: g({ kind: 'diff-parent', alignable: false }), treeDelta: 'pending', fileUnion: new Set(['f.go']),
      expect: 'compound',
    },
    {
      name: 'kind=compound → compound (overrides tree delta)',
      group: g({ kind: 'compound' }), treeDelta: [], fileUnion: new Set(),
      expect: 'compound',
    },
    {
      name: 'delta pending → pending (same-parent, tree delta not landed)',
      group: g({ kind: 'same-parent' }), treeDelta: 'pending', fileUnion: new Set(),
      expect: 'pending',
    },
    {
      name: 'delta pending → pending (diff-parent too — fileUnion subtraction can\'t run without delta)',
      group: g({ kind: 'diff-parent' }), treeDelta: 'pending', fileUnion: new Set(['stale.go']),
      expect: 'pending',
    },
    {
      name: 'delta unknown → unknown (same-parent: a failed diff is not an empty one)',
      group: g({ kind: 'same-parent' }), treeDelta: 'unknown', fileUnion: new Set(['f.go']),
      expect: 'unknown',
    },
    {
      name: 'delta unknown → unknown (diff-parent)',
      group: g({ kind: 'diff-parent' }), treeDelta: 'unknown', fileUnion: new Set(['f.go']),
      expect: 'unknown',
    },
    {
      name: '3 copies, the two compared alike → unknown (the third was not compared)',
      group: g({ versions: [[e({ commit_id: 'v0' }), e({ commit_id: 'v1' }), e({ commit_id: 'v2' })]] }),
      treeDelta: [], fileUnion: new Set(['f.go']),
      expect: 'unknown',
    },
    {
      name: '3 copies, the two compared differ → edit-conflict',
      group: g({ versions: [[e({ commit_id: 'v0' }), e({ commit_id: 'v1' }), e({ commit_id: 'v2' })]] }),
      treeDelta: ['f.go'], fileUnion: new Set(['f.go']),
      expect: 'edit-conflict',
    },

    // ── same-parent branch ───────────────────────────────────────────────
    {
      name: 'same-parent + empty delta → metadata-only',
      group: g({ kind: 'same-parent' }), treeDelta: [], fileUnion: new Set(),
      expect: 'metadata-only',
    },
    {
      name: 'same-parent + non-empty delta → edit-conflict',
      group: g({ kind: 'same-parent' }), treeDelta: ['f.go'], fileUnion: new Set(['f.go']),
      expect: 'edit-conflict',
    },
    {
      name: 'same-parent: fileUnion is IGNORED (no subtraction on same-parent)',
      // fileUnion is for diff-parent trunk-churn filtering. same-parent means
      // both versions came from the same commit — there IS no trunk churn.
      // Non-empty treeDelta = real edit conflict regardless of fileUnion.
      group: g({ kind: 'same-parent' }), treeDelta: ['f.go'], fileUnion: new Set(),  // empty fileUnion
      expect: 'edit-conflict',
    },

    // ── diff-parent branch (the fileUnion-subtraction row) ───────────────
    {
      name: 'diff-parent + empty delta → pure-rebase (identical trees)',
      group: g({ kind: 'diff-parent' }), treeDelta: [], fileUnion: new Set(),
      expect: 'pure-rebase',
    },
    {
      name: 'diff-parent + delta all in fileUnion → rebase-edit (real content drift)',
      group: g({ kind: 'diff-parent' }), treeDelta: ['f.go'], fileUnion: new Set(['f.go']),
      expect: 'rebase-edit',
    },
    {
      name: 'diff-parent + delta all OUTSIDE fileUnion → pure-rebase (trunk churn only)',
      // This is the subtraction: neither version touched trunk.go, but the
      // cross-diff shows it (trunk moved between the two parent commits).
      // Subtracting leaves nothing → trees are identical modulo trunk → pure.
      group: g({ kind: 'diff-parent' }), treeDelta: ['trunk.go'], fileUnion: new Set(['f.go']),
      expect: 'pure-rebase',
    },
    {
      name: 'diff-parent + MIXED delta (1 in, 1 out) → rebase-edit (adversarial from docs)',
      // docs/jj-divergence.md §"Failed heuristics" row 3: f.go is real edit,
      // trunk.go is trunk churn. The old one-bit "any file outside fileUnion"
      // check would say "trunk noise, pure rebase" — WRONG, loses f.go edit.
      // Subtraction: remove trunk.go → f.go remains → rebase-edit.
      group: g({ kind: 'diff-parent' }), treeDelta: ['f.go', 'trunk.go'], fileUnion: new Set(['f.go', 'bar.go']),
      expect: 'rebase-edit',
    },
    {
      name: 'diff-parent + delta present + EMPTY fileUnion → pure-rebase (everything subtracted)',
      // Degenerate: if fileUnion is empty (api.files returned nothing — both
      // versions are content-empty), every delta file subtracts away. This is
      // the danger path DivergencePanel.svelte:141-144 documents — which is why
      // api.files failure must BUBBLE to error, not silently leave fileUnion={}.
      // When fileUnion IS legitimately empty (rare), trunk churn is all there is.
      group: g({ kind: 'diff-parent' }), treeDelta: ['trunk.go', 'other.go'], fileUnion: new Set(),
      expect: 'pure-rebase',
    },
  ]

  for (const row of table) {
    it(row.name, () => {
      expect(computeRefinedKind(row.group, row.treeDelta, row.fileUnion))
        .toBe(row.expect)
    })
  }
})

describe('findCrossColumnMerge', () => {
  it('descendant merging both tip commits → returns it', () => {
    // `jj new tip0 tip1` — manual reconciliation. buildKeepPlan would exclude
    // this (keeper-tip parent match), then abandon the OTHER tip → merge's
    // other parent rewrites. Panel must surface this before Keep fires.
    const grp = g({
      versions: [[e({ commit_id: 'tip0' }), e({ commit_id: 'tip1' })]],
      descendants: [
        e({ commit_id: 'merge', parent_commit_ids: ['tip0', 'tip1'], divergent: false }),
      ],
    })
    expect(findCrossColumnMerge(grp)?.commit_id).toBe('merge')
  })

  it('descendant from one tip + one outside commit → NOT a cross-column merge', () => {
    // Ordinary `jj new tip0` with some unrelated second parent. Not reconciliation.
    const grp = g({
      versions: [[e({ commit_id: 'tip0' }), e({ commit_id: 'tip1' })]],
      descendants: [
        e({ commit_id: 'd', parent_commit_ids: ['tip0', 'outside'], divergent: false }),
      ],
    })
    expect(findCrossColumnMerge(grp)).toBeNull()
  })

  it('descendant from one tip only → null', () => {
    const grp = g({
      versions: [[e({ commit_id: 'tip0' }), e({ commit_id: 'tip1' })]],
      descendants: [
        e({ commit_id: 'd', parent_commit_ids: ['tip0'], divergent: false }),
      ],
    })
    expect(findCrossColumnMerge(grp)).toBeNull()
  })

  it('no descendants → null', () => {
    expect(findCrossColumnMerge(g({}))).toBeNull()
  })

  it('single-version group (immutable-sibling case) → null', () => {
    // versions[0].length < 2 guard — can't have a cross-column merge with one column.
    const grp = g({ versions: [[e({ commit_id: 'only' })]] })
    expect(findCrossColumnMerge(grp)).toBeNull()
  })

  it('3-column: merge of 2-of-3 tips → STILL returns it (>=2 not ===n)', () => {
    // Panel shows warning even for partial reconciliation. The non-merged
    // column (tip2) would still be abandoned by Keep → merge survives against
    // ONE rewritten parent (tip2) — warn on this too.
    // Pin current behavior; 3-column is rare enough that "any 2+ overlap = warn"
    // is the right conservative call.
    const grp = g({
      versions: [[e({ commit_id: 't0' }), e({ commit_id: 't1' }), e({ commit_id: 't2' })]],
      descendants: [
        e({ commit_id: 'merge', parent_commit_ids: ['t0', 't1'], divergent: false }),
      ],
    })
    expect(findCrossColumnMerge(grp)?.commit_id).toBe('merge')
  })

  it('stack: checks TIP level only (documented gap — root-level merge ignored)', () => {
    // Merge of ROOT commits, not tips. Current code only checks tips →
    // returns null. This is a documented gap: root-level reconciliation is
    // unusual (would need `jj new root0 root1` then DON'T build on it — if
    // built on, it'd be a descendant of the MERGE, not of root0/root1).
    const grp = g({
      changeIds: ['A', 'B'],
      versions: [
        [e({ commit_id: 'root0' }), e({ commit_id: 'root1' })],
        [e({ commit_id: 'tip0' }), e({ commit_id: 'tip1' })],
      ],
      descendants: [
        e({ commit_id: 'root_merge', parent_commit_ids: ['root0', 'root1'], divergent: false }),
      ],
    })
    expect(findCrossColumnMerge(grp)).toBeNull()  // pin current behavior
  })
})
