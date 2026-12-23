// Divergence classification — pure functions over DivergenceEntry[].
// See docs/jj-divergence.md for the taxonomy and why certain heuristics fail.
//
// Input: flat list from /api/divergence in jj's index emission order.
// Output: groups (stack or single) with kind + live-hint + collateral.
//
// The classifier does NOT fetch tree deltas — that's an extra round trip the
// panel does lazily on open. Kind here is the structural classification
// (parents same/different, stack/single); "pure rebase" vs "rebase+edit"
// requires the diffRange call.

import type { DivergenceEntry, FileChange } from './api'

// Structural kind — before tree-delta refinement. The panel combines this with
// diffRange(v0,v1) to land on the final taxonomy row (see doc's table).
export type DivergenceKind =
  | 'same-parent'  // concurrent edit from same base → metadata-drift or edit-conflict depending on tree delta
  | 'diff-parent'  // one was rebased → pure-rebase or rebase+edit depending on tree delta
  | 'compound'     // 3+ versions, parents vary → group by parent, recurse (panel shows as list)

// One group = one unit of resolution. A stack resolves as one click.
export interface DivergenceGroup {
  rootChangeId: string         // the divergence root — where stacks terminate
  changeIds: string[]          // ordered root→tip; length>1 = stack
  versions: DivergenceEntry[][] // versions[i] = all copies of changeIds[i], column-aligned IF alignable
  kind: DivergenceKind
  // alignable=false means alignColumns couldn't establish a bijective
  // parent↔child mapping (arity mismatch, or a parent with 0/2+ children at
  // the next level). versions[][] is then in RAW /N ORDER — columns do NOT
  // represent descent chains. buildPlan indexing would abandon wrong commits.
  // The panel must disable Keep and direct the user to manual resolution.
  // Distinct from kind='compound': compound via classifyKind (3+ mixed-parent
  // root versions) is alignable — it's a 1-level "stack", Keep is safe.
  alignable: boolean
  liveVersion: number | null   // index into versions[0] that's WC-reachable, or null if tautological/ambiguous
  descendants: DivergenceEntry[] // non-divergent children of any version's tip — warm-merge pins etc.
  conflictedBookmarks: { name: string; changeId: string }[] // bookmarks appearing on >1 version of same change_id
  // The whole response the group was classified from (shared, not copied):
  // the commit graph below the divergence. Every descendant of a version is in
  // it (the revset is `(divergent() & mutable())::`), which is what keepSteps
  // walks to know what each step of a Keep rewrites.
  entries: DivergenceEntry[]
}

/** How to name a version to the user: jj's own `/N` for that copy. Never its
 *  index in versions[]: the entries leave out hidden and immutable copies,
 *  which jj counts, and alignColumns reorders the levels above the root. */
export function copyLabel(v: DivergenceEntry | undefined): string {
  return `/${v?.change_offset ?? '?'}`
}

export function classify(entries: DivergenceEntry[]): DivergenceGroup[] {
  const divergent = entries.filter(e => e.divergent)
  const descendants = entries.filter(e => !e.divergent)

  // Group divergent by change_id. Map preserves insertion order = jj's index
  // order = ascending /N. The index isn't the number: see copyLabel.
  const byChange = new Map<string, DivergenceEntry[]>()
  for (const e of divergent) {
    const arr = byChange.get(e.change_id) ?? []
    arr.push(e)
    byChange.set(e.change_id, arr)
  }

  // Stack detection: X inherits divergence if every version's parent COMMIT
  // is a commit in byChange[p0]. Walk up to the root.
  //
  // The commit-presence check is what makes this walk follow real DAG edges
  // and therefore terminate (minimum-depth argument: cycle's shallowest
  // commit must have a strictly-shallower parent also in the cycle →
  // contradiction). byChange.has(change_id) alone is NOT a DAG edge — it's
  // a label coincidence. byChange is filtered by `& mutable()`; a version's
  // parent can be the IMMUTABLE copy of a change whose mutable copy is in
  // byChange → byChange.has() true but edge is phantom. One phantom edge in
  // a 154-node warm-merge chain closed a cycle → stack overflow.
  //
  // Both arity guards (>=2) are semantic, not termination: stack inheritance
  // needs 2+ copies at BOTH levels. A 1-copy parent with a 2-copy child would
  // chain them, root has nVersions=1, panel shows "immutable sibling" error
  // for the user's genuinely-resolvable 2-copy click. A 1-copy child isn't
  // panel-resolvable at all.
  //
  // The commit-check subsumes the old change_id .every(): parent_commit_ids
  // and parent_change_ids are positionally aligned (same parents.map() in the
  // template); a commit_id in byChange[p0] has change_id p0 by construction.
  const rootOf = new Map<string, string>()
  const findRoot = (cid: string): string => {
    const cached = rootOf.get(cid)
    if (cached) return cached
    const vs = byChange.get(cid)!
    const p0 = vs[0].parent_change_ids[0]
    const parentCommits = new Set(byChange.get(p0)?.map(v => v.commit_id))
    const inherits = vs.length >= 2
      && parentCommits.size >= 2
      && vs.every(v => parentCommits.has(v.parent_commit_ids[0]))
    const root = inherits ? findRoot(p0) : cid
    rootOf.set(cid, root)
    return root
  }

  // Group by root, build chains root→tip.
  const chains = new Map<string, string[]>()
  for (const cid of byChange.keys()) {
    const root = findRoot(cid)
    const chain = chains.get(root) ?? []
    chain.push(cid)
    chains.set(root, chain)
  }
  // Order each chain root→tip: root has no divergent parent in this set,
  // each next link's parent is the previous. Linear topo sort.
  for (const [root, chain] of chains) {
    if (chain.length === 1) continue
    const parentCid = (c: string) => byChange.get(c)![0].parent_change_ids[0]
    const sorted = [root]
    const remaining = new Set(chain.filter(c => c !== root))
    while (remaining.size > 0) {
      const next = [...remaining].find(c => parentCid(c) === sorted[sorted.length - 1])
      if (!next) break // shouldn't happen for a true linear stack; leave remainder unsorted
      sorted.push(next)
      remaining.delete(next)
    }
    chains.set(root, [...sorted, ...remaining])
  }

  // Assemble groups.
  const groups: DivergenceGroup[] = []
  for (const [root, chain] of chains) {
    const versions = chain.map(cid => byChange.get(cid)!)

    // Column alignment: findRoot checks parent CHANGE_IDs match but /N order
    // is per-commit index-insertion — nothing guarantees versions[L][i]'s
    // parent is versions[L-1][i]. Crossed columns → buildPlan abandons the
    // wrong commits. Permute each level so column i is the actual descendant
    // chain. Arity mismatch or non-bijective mapping → bail to compound
    // (the panel falls back to list rendering, no one-click keep).
    const aligned = alignColumns(versions)
    const alignable = aligned !== null
    const finalVersions = aligned ?? versions
    const kind = alignable ? classifyKind(finalVersions[0]) : 'compound'

    const liveVersion = alignable ? detectLive(finalVersions) : null

    // Descendants: non-divergent entries whose parent_commit_id matches any
    // version's commit_id. These pin stale stacks visible.
    const allCommitIds = new Set(finalVersions.flat().map(v => v.commit_id))
    const groupDescendants = descendants.filter(d =>
      d.parent_commit_ids.some(p => allCommitIds.has(p))
    )

    // Conflicted bookmarks: same name on multiple versions of same change_id.
    const conflictedBookmarks: { name: string; changeId: string }[] = []
    for (let i = 0; i < chain.length; i++) {
      const bookmarkCounts = new Map<string, number>()
      for (const v of finalVersions[i]) {
        for (const b of v.bookmarks) {
          bookmarkCounts.set(b, (bookmarkCounts.get(b) ?? 0) + 1)
        }
      }
      for (const [name, count] of bookmarkCounts) {
        if (count > 1) conflictedBookmarks.push({ name, changeId: chain[i] })
      }
    }

    groups.push({
      rootChangeId: root,
      changeIds: chain,
      versions: finalVersions,
      kind,
      alignable,
      liveVersion,
      descendants: groupDescendants,
      conflictedBookmarks,
      entries,
    })
  }

  return groups
}

// Permutes each level so versions[L][i].parent is versions[L-1][i]. Returns
// null if alignment is impossible (arity mismatch, or a parent has 0 or 2+
// children in the next level — compound shape, not a clean stack).
function alignColumns(versions: DivergenceEntry[][]): DivergenceEntry[][] | null {
  if (versions.length === 1) return versions // single change, nothing to align
  const n = versions[0].length
  if (versions.some(l => l.length !== n)) return null // arity mismatch

  const aligned = [versions[0]] // root level keeps /N order
  for (let L = 1; L < versions.length; L++) {
    const parentLevel = aligned[L - 1]
    const thisLevel = versions[L]
    const permuted: DivergenceEntry[] = []
    const used = new Set<string>()
    for (const parent of parentLevel) {
      const child = thisLevel.find(v =>
        !used.has(v.commit_id) && v.parent_commit_ids.includes(parent.commit_id)
      )
      if (!child) return null // parent with no unclaimed child → non-bijective
      used.add(child.commit_id)
      permuted.push(child)
    }
    aligned.push(permuted)
  }
  return aligned
}

function classifyKind(rootVersions: DivergenceEntry[]): DivergenceKind {
  // Compare parent COMMIT_IDs (not change_ids — stack-inherited already
  // filtered by findRoot; at the root, parent change_ids may match but
  // commit_ids differ → that's diff-parent, a rebase).
  const p0 = rootVersions[0].parent_commit_ids.join(',')
  if (rootVersions.every(v => v.parent_commit_ids.join(',') === p0)) return 'same-parent'
  return rootVersions.length > 2 ? 'compound' : 'diff-parent'
}

// Returns the version index that `@` descends from, or null when the signal
// is tautological/ambiguous. See docs/jj-divergence.md §"jj edit inversion".
//
// wc_reachable means "ancestor of some workspace's @". If @ sits ON a
// divergent commit (is_working_copy=true), that entire column is trivially
// wc_reachable by ancestry — the signal collapses to "whichever the user last
// clicked". Strip it. The "consistently reachable" stack check below isn't
// sufficient: `jj edit b1` makes a1 reachable too (it's b1's parent), so /1
// lights up top-to-bottom and looks like a clean win.
function detectLive(versions: DivergenceEntry[][]): number | null {
  if (versions.flat().some(v => v.is_working_copy)) return null

  const nVersions = versions[0].length
  const consistentLive: number[] = []
  for (let i = 0; i < nVersions; i++) {
    // Reachable at every stack level. Stack-inherited divergence has uniform
    // arity so versions[level][i] is well-defined; if not, the i<length check
    // fails and this index drops out.
    if (versions.every(level => i < level.length && level[i].wc_reachable)) {
      consistentLive.push(i)
    }
  }
  // Exactly one → @ is on a non-divergent descendant of that column. Zero or
  // 2+ → @ moved away, or multiple workspaces each on a different column.
  return consistentLive.length === 1 ? consistentLive[0] : null
}

/** What the panel compares two copies on, from each version's own file list
 *  (api.files), `lists` in the order of `group.versions.flat()`. */
export interface ComparedFiles {
  /** Every path a version changed, under a rename's old name too: without it, a
   *  copy that still has the renamed file looks like one that doesn't. */
  union: Set<string>
  /** Per level, root first: the paths to limit its diff to; undefined for all.
   *  Copies on one parent differ only in what they changed, so there is nothing to
   *  leave out, and jj's lists needn't be trusted. On different parents trunk's
   *  changes are left out: a level has those of the files that only levels above
   *  it changed, so it is limited to what it and the levels below it changed. */
  limits: (string[] | undefined)[]
  /** `limits` may lack a file that a version changed, so finding no difference
   *  proves nothing: a version that isn't empty has an empty list (cut short),
   *  or is a merge, whose list jj leaves deletions out of (of a file that a
   *  parent renamed; jj 0.40 through 0.48). An empty merge changed nothing. */
  incomplete: boolean
}

export function comparedFiles(group: DivergenceGroup, lists: readonly FileChange[][]): ComparedFiles {
  const union = new Set<string>()
  let read = 0 // lists taken so far
  const limits = group.versions.map(level => {
    const files = lists.slice(read, read += level.length).flat()
    for (const p of files.flatMap(f => [f.path, ...f.renamed_from ?? []])) union.add(p)
    return group.kind === 'same-parent' ? undefined : [...union]
  })
  if (group.kind === 'same-parent') return { union, limits, incomplete: false }
  return {
    union,
    limits,
    incomplete: group.versions.flat().some((v, i) => !v.empty && (v.parent_commit_ids.length > 1 || lists[i].length === 0)),
  }
}

/** The difference between two copies at one level of the group. */
export interface LevelDiff {
  level: number // index into changeIds
  diff: string  // never ''
}

/** How columns `from` and `to` differ: at the top, or, where the tops are alike,
 *  at each level below that differs, root first. [] = alike at every level.
 *
 *  Alike tops say nothing about the levels below: a file that one lower copy
 *  adds and its top deletes is in no top, and goes with the copy that is
 *  dropped. Only then do the lower levels cost a request each, side by side.
 *  Columns that aren't aligned have no levels to pair, so only their tops count. */
export async function compareCopies(
  group: DivergenceGroup, from: number, to: number, limits: ComparedFiles['limits'],
  diffRange: (from: string, to: string, files?: string[]) => Promise<{ diff: string }>,
): Promise<LevelDiff[]> {
  const compare = async (level: number): Promise<LevelDiff> => {
    const files = limits[level]
    // No files is no difference, not no limit: that would show trunk's changes.
    if (files?.length === 0) return { level, diff: '' }
    const at = group.versions[level]
    return { level, diff: (await diffRange(at[from].commit_id, at[to].commit_id, files)).diff }
  }
  const top = group.versions.length - 1
  const atTop = await compare(top)
  if (atTop.diff !== '') return [atTop]
  if (!group.alignable) return []
  const below = await Promise.all(Array.from({ length: top }, (_, level) => compare(level)))
  return below.filter(l => l.diff !== '')
}

// After the panel fetches diffRange(v0, v1) and the per-version fileUnion,
// refine diff-parent into pure-rebase vs rebase+edit. Exported separately
// because it needs async data the initial classify() doesn't have.
//
// Subtraction (not one-bit presence check): remove files that neither version
// touched — those are trunk churn. If nothing remains, trees are effectively
// identical modulo trunk → pure rebase. See doc §"Failed heuristics".
export function refineRebaseKind(
  treeDeltaFiles: string[],    // from parseDiffContent(diffRange(v0,v1)).map(f => f.filePath)
  fileUnion: Set<string>,      // union of files each version changed (comparedFiles)
): 'pure-rebase' | 'rebase-edit' {
  const afterSubtraction = treeDeltaFiles.filter(f => fileUnion.has(f))
  return afterSubtraction.length === 0 ? 'pure-rebase' : 'rebase-edit'
}

// --- Refined classification (post-tree-delta) ---
// Originally extracted from DivergencePanel.svelte's $derived.by blocks so the
// decision tree is unit-testable; the panel's reactive chain shrinks to
// one-liners that call these.

/** Structural kind after the tree-delta fetch lands.
 *  'pending' = diff still loading (panel shows ..., recommend() suppresses).
 *  'unknown' = no diff to go by: it failed, or doesn't cover every copy or file.
 *  See the decision table in docs/jj-divergence.md §"Taxonomy". */
export type RefinedKind =
  | 'pending'
  | 'unknown'        // must never read as "identical": recommend() gives nothing
  | 'metadata-only'  // same-parent + empty tree delta → only description/author differ
  | 'edit-conflict'  // same-parent + non-empty delta
  | 'pure-rebase'    // diff-parent + empty delta (after fileUnion subtraction)
  | 'rebase-edit'    // diff-parent + non-empty delta
  | 'compound'       // 3+ mixed parents, or non-alignable stack

/** Compute RefinedKind from structural classification + diff state.
 *
 *  `treeDelta` is the files that differ between the two copies compared, at the
 *  levels compareCopies returned, or why there is no such list. Only a list that
 *  arrived, for files known to be all (ComparedFiles.incomplete), can say
 *  "nothing differs"; a missing one passed as [] would recommend dropping a copy
 *  that nobody compared.
 *
 *  The fileUnion-subtraction step (refineRebaseKind above) is what prevents
 *  trunk churn from being miscounted as edit-drift: a diff-parent group with
 *  ONLY trunk-touched files in its cross-diff is still pure-rebase. See
 *  docs/jj-divergence.md §"Failed heuristics" for why a one-bit "any file
 *  outside fileUnion?" check is wrong. */
export function computeRefinedKind(
  group: DivergenceGroup | null,
  treeDelta: string[] | 'pending' | 'unknown',  // parsed file paths; [] = none differs
  fileUnion: Set<string>,    // files touched by at least one version
): RefinedKind {
  if (!group) return 'pending'
  if (!group.alignable || group.kind === 'compound') return 'compound'
  if (typeof treeDelta === 'string') return treeDelta
  const treeEmpty = treeDelta.length === 0
  // Two of three or more copies being alike says nothing about the others.
  if (treeEmpty && group.versions[0].length > 2) return 'unknown'
  if (group.kind === 'same-parent') return treeEmpty ? 'metadata-only' : 'edit-conflict'
  // diff-parent: subtract trunk churn. Empty remainder → pure rebase.
  if (treeEmpty) return 'pure-rebase'
  return refineRebaseKind(treeDelta, fileUnion)
}

/** A descendant merging 2+ column tips is likely the user's manual
 *  reconciliation (`jj new keeper loser`). buildKeepPlan would silently
 *  exclude it (keeper-parent match) then abandon its OTHER parent — the merge
 *  survives but against a rewritten parent. Surface it so the panel can warn.
 *
 *  Checks TIPS only, not intermediate stack levels — a merge of root commits
 *  is unusual enough that we don't special-case it (documented gap). */
export function findCrossColumnMerge(g: DivergenceGroup): DivergenceEntry | null {
  if (g.versions[0].length < 2) return null
  const tips = g.versions[g.versions.length - 1].map(v => v.commit_id)
  return g.descendants.find(d => {
    const hits = tips.filter(t => d.parent_commit_ids.includes(t))
    return hits.length >= 2
  }) ?? null
}

// --- Resolution planning ---

// KeepPlan: everything App.svelte needs to execute a resolution. Computed by
// buildPlan() (where the group structure lives), executed in App.svelte (where
// withMutation/loadLog live). Bookmark targets are per-change_id, not the
// stack tip — a bookmark on the middle of a stack repoints to that change's
// keeper, not jumping to the tip. See docs/jj-divergence.md §"Collateral".
// Ids are the commits as the panel loaded them; keepSteps decides how each
// step names them.
export interface KeepPlan {
  keeperCommitId: string           // for the status line
  keptCommitIds: string[]          // the keeper column, root→tip: every step checks it is still there
  abandonCommitIds: string[]       // losing column + empty descendants nothing hangs on (+ the non-empty ones, 'abandon')
  // `from`: the descendant the bookmark sat on, when the plan abandons one
  // (not a version): the bookmark leaves that commit's work, so the confirm
  // names it (bookmarksOffAbandoned).
  bookmarkRepoints: { name: string; targetCommitId: string; from?: string }[]
  // Non-empty descendants are NOT in abandonCommitIds — they go through
  // confirm first ('ask'). Its answer plans again (buildKeepPlan's 'rebase'
  // or 'abandon'), which puts them in EITHER abandonCommitIds OR
  // rebaseSources (never both). A plan with nonEmptyDescendants still
  // populated never reaches onkeep — execute() is only called post-confirm.
  // rebaseDests is per-descendant: its parents with the losing ones replaced
  // by the keeper (see buildKeepPlan).
  nonEmptyDescendants: (DivergenceEntry & { rebaseDests: string[] })[]
  // Descendants to rebase BEFORE the abandon. Rebase first: if abandon ran
  // first, jj would auto-rebase D onto the loser-stack's parent (trunk), and
  // then our explicit rebase would hit a twice-rebased tree. -s mode (not -r)
  // so D's own descendants follow. dests is per-source — for the common
  // tip-only case all match; mid-stack branches and merges have their own.
  // buildKeepPlan fills it with the empty descendants something hangs on
  // (no question to ask: they hold no content), then, for the confirm's
  // "Rebase onto keeper" ('rebase'), the non-empty ones.
  rebaseSources: { source: string; dests: string[] }[]
  // Every commit the plan was computed from — all versions of the group, both
  // columns, and the descendants it moves or abandons. Executing binds to them
  // (keepSteps): if one was rewritten since the panel loaded, the plan is
  // refused before its first step.
  seenCommitIds: string[]
  // The group's entries (DivergenceGroup.entries): keepSteps walks them.
  entries: DivergenceEntry[]
}

// Whether one of targets descends from id (id itself excluded).
function descendsTo(children: Map<string, string[]>, id: string, targets: Set<string>): boolean {
  const seen = new Set<string>(), stack = [...(children.get(id) ?? [])]
  while (stack.length > 0) {
    const c = stack.pop()!
    if (targets.has(c)) return true
    if (!seen.has(c)) { seen.add(c); stack.push(...(children.get(c) ?? [])) }
  }
  return false
}

// commit_id → the commit ids of its children among entries.
function childrenOf(entries: DivergenceEntry[]): Map<string, string[]> {
  const children = new Map<string, string[]>()
  for (const e of entries) {
    for (const p of e.parent_commit_ids) {
      const c = children.get(p)
      if (c) c.push(e.commit_id)
      else children.set(p, [e.commit_id])
    }
  }
  return children
}

// What a Keep does with the non-empty descendants of the losing versions.
// 'ask' leaves them in nonEmptyDescendants for the panel's confirm; its two
// answers plan again: 'rebase' ("Rebase onto keeper") moves them onto the
// keeper, 'abandon' ("Abandon anyway") abandons them with the losers and
// counts them as losing for the rest of the plan — an empty descendant only
// they sit on holds nothing up, and a parent they leave is one of the losers'.
export type NonEmptyDescendantsChoice = 'ask' | 'rebase' | 'abandon'

// Compute the execution plan for "keep column keeperIdx, abandon the rest".
// Pure over DivergenceGroup — extracted from DivergencePanel.svelte so the
// invariants (all-level abandon, same-level bookmark repoint, keeper-tip
// descendant exclusion) are unit-testable. Wrong-column abandon = data loss,
// so every invariant below has a test in divergence.test.ts.
export function buildKeepPlan(g: DivergenceGroup, keeperIdx: number, nonEmpty: NonEmptyDescendantsChoice = 'ask'): KeepPlan {
  // Abandon every commit in the losing columns (all levels of the stack).
  const abandonCommitIds: string[] = []
  for (const level of g.versions) {
    for (let i = 0; i < level.length; i++) {
      if (i !== keeperIdx) abandonCommitIds.push(level[i].commit_id)
    }
  }
  // Descendants: non-empty ones go to confirm; empty ones are abandoned,
  // unless something hangs on them (dropped(), below), and then rebased like
  // the non-empty ones, without a question: they hold no content.
  // A descendant of ANY keeper-column commit stays valid — its parent is being
  // kept. g.descendants spans children of all levels × columns, so a branch-off
  // from the keeper's ROOT (not tip) would otherwise be miscounted as collateral.
  const keeperCommitIds = new Set(g.versions.map(level => level[keeperIdx].commit_id))
  const keeperTip = g.versions[g.versions.length - 1][keeperIdx].commit_id
  // commit_id → level index, for per-descendant rebase targeting. Same pattern
  // as bookmark repoint (keeperAtLevel below): a mid-stack branch-off rebases
  // onto the keeper's SAME level, not the tip.
  const commitIdToLevel = new Map<string, number>()
  for (let li = 0; li < g.versions.length; li++) {
    for (const v of g.versions[li]) commitIdToLevel.set(v.commit_id, li)
  }
  const collateral = g.descendants.filter(d => !d.parent_commit_ids.some(p => keeperCommitIds.has(p)))
  // "Abandon anyway": the non-empty ones are abandoned with the losers.
  const abandonedNonEmpty = nonEmpty === 'abandon' ? collateral.filter(d => !d.empty) : []
  // An empty descendant is dropped (abandoned with the losers) only when
  // nothing hangs on it: no bookmark, not a workspace's working copy, and no
  // child but the ones the plan abandons too (a losing version, a non-empty
  // descendant "Abandon anyway" abandons, another dropped descendant).
  // Abandoning one that holds work — the empty merge commit of the megamerge
  // workflow, with the work on top — made jj move the work onto its surviving
  // parents (the losing stack's base, a megamerge's other branches), off the
  // kept copy, or fail on jj < 0.48 ("merge commits with the root commit");
  // its bookmark and working copy went the same way. Rebased, what sits on it
  // follows it onto the kept copy. A working copy higher up is a child this
  // check sees, unless only what the plan abandons stands between: jj moves
  // that working copy itself then, and the empty descendant holds nothing up
  // (wc_reachable, "an ancestor of some working copy", held it up there, and
  // rebasing it rewrote the losing version on it: keepSteps refused the Keep).
  // One with a kept version above it is dropped as before: rebased onto that
  // keeper, it would sit on its own descendant.
  const children = childrenOf(g.entries)
  const reachesKept = (id: string) => descendsTo(children, id, keeperCommitIds)
  const losing = new Set([...abandonCommitIds, ...abandonedNonEmpty.map(d => d.commit_id)])
  const collateralById = new Map(collateral.map(d => [d.commit_id, d]))
  const droppedMemo = new Map<string, boolean>()
  const dropped = (d: DivergenceEntry): boolean => {
    const known = droppedMemo.get(d.commit_id)
    if (known !== undefined) return known
    const result = d.empty && (reachesKept(d.commit_id) || (
      d.bookmarks.length === 0 && !d.any_working_copy &&
      (children.get(d.commit_id) ?? []).every(c => {
        const cd = collateralById.get(c)
        return losing.has(c) || (cd !== undefined && dropped(cd))
      })))
    droppedMemo.set(d.commit_id, result)
    return result
  }
  const gone = (d: DivergenceEntry) => losing.has(d.commit_id) || dropped(d)
  // Where a moved descendant's parent leads once the plan has run: a version
  // to the keeper at its level (the level, a number); a descendant the plan
  // abandons to its own parents in turn, as jj's abandon would take it —
  // kept as a parent, the abandon would move the merge onto the losers' own
  // parents (on root(), jj 0.40 refuses the merge; on a trunk, a redundant
  // parent); anything else (trunk, another branch, a descendant that moves
  // too) to itself. Only a descendant "Abandon anyway" abandons, or one a
  // kept version sits on, can be a moved one's parent (the others are dropped
  // because nothing that stays sits on them). The latter leads to the keeper
  // alone, at its versions' level, as it did before: its other parents are
  // below the kept version that sits on it (usually that keeper; not when a
  // kept version merges it in from another level — a shape nobody builds).
  const leadsTo = (p: string): (number | string)[] => {
    const level = commitIdToLevel.get(p)
    if (level !== undefined) return [level]
    const cd = collateralById.get(p)
    if (!cd || !gone(cd)) return [p]
    const up = cd.parent_commit_ids.flatMap(leadsTo)
    return reachesKept(p) ? up.filter(u => typeof u === 'number') : up
  }
  // The kept version a descendant goes onto, given where its parents lead:
  // the keeper at the MAX level among them. If D merges level-0 and level-2,
  // D's base already includes level-0+1+2's content. Rebasing onto keeper[2]
  // preserves that; keeper[0] would drop levels 1+2 from D's base.
  const keeperUnder = (parents: (number | string)[]) =>
    g.versions[Math.max(0, ...parents.filter(p => typeof p === 'number'))][keeperIdx].commit_id
  const moved = collateral.filter(d => !gone(d)).map(d => {
    const parents = d.parent_commit_ids.flatMap(leadsTo)
    // Its parents, with the losing ones replaced by that keeper (once, where
    // the first stood): `rebase -s D -d <parent>…` sets D's whole parent set,
    // so a merge descendant keeps its other parents — another collateral
    // commit, trunk, the branches of a megamerge — instead of dropping them
    // and, with them, their content from its tree.
    const keeper = keeperUnder(parents)
    const rebaseDests: string[] = []
    for (const p of parents) {
      const dest = typeof p === 'number' ? keeper : p
      if (!rebaseDests.includes(dest)) rebaseDests.push(dest)
    }
    return { ...d, rebaseDests }
  })
  const nonEmptyDescendants = nonEmpty === 'ask' ? moved.filter(d => !d.empty) : []
  const rebaseSources = [...moved.filter(d => d.empty), ...(nonEmpty === 'rebase' ? moved.filter(d => !d.empty) : [])]
    .map(d => ({ source: d.commit_id, dests: d.rebaseDests }))
  for (const d of collateral) if (dropped(d)) abandonCommitIds.push(d.commit_id)
  for (const d of abandonedNonEmpty) abandonCommitIds.push(d.commit_id)

  // Bookmarks: repoint to the keeper at the SAME change_id level. Not the
  // stack tip. See doc §"Collateral" #2.
  //
  // ALL loser-column bookmarks, not just conflicted ones — a bookmark on
  // only ONE version of a loser commit (count=1, so not in conflictedBookmarks)
  // would otherwise get `--retain-bookmarks` auto-move to the abandoned
  // commit's parent (= trunk for a stack root). Silent cascade-to-trunk.
  // Dedup by name: conflicted bookmarks would otherwise emit N-1 repoints
  // (one per loser column); jj bookmark set is idempotent but the log noise
  // isn't worth it.
  const repointed = new Set<string>()
  const bookmarkRepoints: KeepPlan['bookmarkRepoints'] = []
  for (let levelIdx = 0; levelIdx < g.versions.length; levelIdx++) {
    const keeperAtLevel = g.versions[levelIdx][keeperIdx].commit_id
    for (let col = 0; col < g.versions[levelIdx].length; col++) {
      if (col === keeperIdx) continue
      for (const name of g.versions[levelIdx][col].bookmarks) {
        if (repointed.has(name)) continue
        repointed.add(name)
        bookmarkRepoints.push({ name, targetCommitId: keeperAtLevel })
      }
    }
  }
  // A bookmark on a descendant the plan abandons ("Abandon anyway", or an
  // empty one a kept version sits on) goes to the kept version that
  // descendant sat on: where `jj abandon --retain-bookmarks` moves a bookmark
  // (the commit's parent), with the dropped copy's place taken by the kept one,
  // as for every other commit on the losing stack. Left to the abandon, it
  // went past the whole dropped stack, onto trunk, with no step and no word in
  // the confirm; a push from there moved the remote branch back to trunk. The
  // confirm names each one (bookmarksOffAbandoned): it leaves the work it named.
  const abandonedNow = new Set(abandonCommitIds)
  for (const d of collateral) {
    if (!abandonedNow.has(d.commit_id)) continue
    const target = keeperUnder(d.parent_commit_ids.flatMap(leadsTo))
    for (const name of d.bookmarks) {
      if (repointed.has(name)) continue
      repointed.add(name)
      bookmarkRepoints.push({ name, targetCommitId: target, from: d.commit_id })
    }
  }

  return {
    keeperCommitId: keeperTip,
    keptCommitIds: g.versions.map(level => level[keeperIdx].commit_id),
    abandonCommitIds,
    bookmarkRepoints,
    nonEmptyDescendants,
    rebaseSources,
    seenCommitIds: [...g.versions.flat().map(v => v.commit_id), ...collateral.map(d => d.commit_id)],
    entries: g.entries,
  }
}

// What the plan's abandon moves without naming it: the commits that sit on
// one it abandons and that it neither abandons, keeps nor rebases — the work
// on top of the descendants "Abandon anyway" abandons. jj's abandon keeps
// them, moved onto what the abandoned commits sat on (`onto`: each abandoned
// parent replaced by its nearest ancestors the plan doesn't abandon, trunk
// for a stack's root; the other parents kept), with what sits on them. Their
// content stays, but they leave the stack, so the confirm names them.
//
// The root commit is a destination only alone: a merge whose abandoned parent
// sat on root keeps its other parents only (jj 0.48 drops root from a merge's
// new parents; jj 0.40 refuses the abandon, "merge commits with the root
// commit", and the plan's first step stops there). Each destination carries
// its first description line, read off the entry it is a parent of — trunk
// and a merge's side branch are outside the divergence revset.
export interface CarriedOnto { commitId: string; description: string; root: boolean }

export function carriedOff(plan: KeepPlan): { entry: DivergenceEntry; onto: CarriedOnto[] }[] {
  const byId = new Map(plan.entries.map(e => [e.commit_id, e]))
  const descriptions = new Map<string, string>()
  for (const e of plan.entries) e.parent_commit_ids.forEach((p, i) => descriptions.set(p, e.parent_descriptions?.[i] ?? ''))
  const abandoned = new Set(plan.abandonCommitIds)
  const stays = new Set([...plan.keptCommitIds, ...plan.rebaseSources.map(r => r.source)])
  const survivors = (id: string): string[] =>
    abandoned.has(id) ? (byId.get(id)?.parent_commit_ids ?? []).flatMap(survivors) : [id]
  const isRoot = (id: string) => /^0+$/.test(id)
  return plan.entries
    .filter(e => !abandoned.has(e.commit_id) && !stays.has(e.commit_id) && e.parent_commit_ids.some(p => abandoned.has(p)))
    .map(entry => {
      const ids = [...new Set(entry.parent_commit_ids.flatMap(survivors))]
      const onto = ids.some(id => !isRoot(id)) ? ids.filter(id => !isRoot(id)) : ids
      return { entry, onto: onto.map(commitId => ({ commitId, description: descriptions.get(commitId) ?? '', root: isRoot(commitId) })) }
    })
}

// The bookmarks a plan moves off a descendant it abandons, with that
// descendant and the kept version each goes to (KeepPlan.bookmarkRepoints'
// `from`). The confirm lists those on the commits "Abandon anyway" abandons:
// each bookmark leaves the work it named, so a push would move its remote
// branch back to the kept version.
export function bookmarksOffAbandoned(plan: KeepPlan): { name: string; from: DivergenceEntry; onto: DivergenceEntry }[] {
  const byId = new Map(plan.entries.map(e => [e.commit_id, e]))
  return plan.bookmarkRepoints.flatMap(({ name, targetCommitId, from }) => {
    const f = from === undefined ? undefined : byId.get(from)
    const onto = byId.get(targetCommitId)
    return f && onto ? [{ name, from: f, onto }] : []
  })
}

// One jj command of a Keep. Every id is as sent: a commit id, or a change id
// for a commit an earlier step rewrote. `bound` lists the commit ids the step
// expects still there, visible (commitsExpect). A bookmark step's `leftOn` is
// where the abandon before it leaves the bookmark (`--retain-bookmarks` moves
// it off a dropped copy to that copy's nearest ancestors it doesn't abandon;
// two or more → a conflicted bookmark): where it stays if the step doesn't run.
export type KeepStep = { bound: string[] } & (
  | { kind: 'rebase'; sources: string[]; dests: string[] }
  | { kind: 'abandon'; revisions: string[] }
  | { kind: 'bookmark'; name: string; target: string; leftOn: string[] }
)

// The commands that carry out a confirmed plan, in order: one `rebase -s` per
// distinct parent set (the common case, tip-only descendants, is one), the
// abandon, then one `bookmark set` per repoint. Serial — concurrent jj
// mutations → divergent op history.
//
// Each step names a commit by the id the panel loaded and binds to it, unless
// an earlier step of the plan rewrote it: a commit id names that commit even
// once hidden, and jj acts on it anyway — rebasing it, or onto it, or setting
// a bookmark on it brings it back (one more copy of the change), and abandon
// skips it. So:
//   - not rewritten yet → its commit id, bound: if a rewrite outside lightjj
//     moved it while the plan ran, the step is refused (the panel reports what
//     was done);
//   - rewritten by an earlier step (`rebase -s D` also moves D's descendants:
//     a collateral merge M of D and a loser, then rebased itself) → its change
//     id, which names its current version, unbound: the step that moved it
//     was lightjj's own. Only for a commit that isn't divergent;
//   - a divergent commit rewritten by an earlier step (a kept version that
//     descends from one being dropped) has no name that is safe → the plan
//     throws before any step runs.
// Each step also binds the kept versions (keptCommitIds) lightjj hasn't
// rewritten: dropping the other copies is only right while the kept one is
// there as the panel showed it (abandoned outside mid-plan, the abandon would
// otherwise take the change's last copy). What a step rewrites is read from
// plan.entries: every descendant of the group is in it. The first step also
// binds every commit the plan was built from (seenCommitIds), so a group that
// moved since the panel loaded is refused before anything runs.
export function keepSteps(plan: KeepPlan): KeepStep[] {
  const byId = new Map(plan.entries.map(e => [e.commit_id, e]))
  const children = childrenOf(plan.entries)
  const rewritten = new Set<string>()
  const rewrite = (ids: readonly string[]) => { // ids and all their descendants
    const stack = [...ids]
    while (stack.length > 0) {
      const id = stack.pop()!
      if (rewritten.has(id)) continue
      rewritten.add(id)
      stack.push(...(children.get(id) ?? []))
    }
  }
  const steps: KeepStep[] = []
  // Names one step's operands; returns the ids sent and the ids it binds.
  const operands = (ids: readonly string[]) => {
    const bound: string[] = []
    const sent = ids.map(id => {
      if (!rewritten.has(id)) {
        bound.push(id)
        return id
      }
      const e = byId.get(id)
      if (e && !e.divergent) return e.change_id
      throw new Error(`Keep can't resolve this divergence in one go: ${id.slice(0, 8)} would be rewritten by an earlier step before a later one acts on it (one of its versions sits on a commit the plan moves or drops). Resolve it with jj abandon.`)
    })
    return { sent, bound }
  }
  // A step's checks: what it names by commit id, and the kept versions.
  const checks = (...named: string[][]) =>
    [...new Set([...named.flat(), ...plan.keptCommitIds.filter(id => !rewritten.has(id))])]

  // A descendant can't move onto a kept version that sits on it: jj refuses
  // the loop, which, with an earlier rebase gone through, would stop the plan
  // partway. Refuse it before anything runs.
  const kept = new Set(plan.keptCommitIds)
  for (const { source, dests } of plan.rebaseSources) {
    if (descendsTo(children, source, new Set(dests))) throw new Error(`Keep can't resolve this divergence in one go: the kept version sits on ${source.slice(0, 8)}, which would have to move onto it. Resolve it with jj rebase or jj abandon.`)
  }
  const byDests = new Map<string, { sources: string[]; dests: string[] }>()
  for (const { source, dests } of plan.rebaseSources) {
    const key = dests.join(' ')
    const group = byDests.get(key)
    if (group) group.sources.push(source)
    else byDests.set(key, { sources: [source], dests })
  }
  for (const { sources, dests } of byDests.values()) {
    const s = operands(sources), d = operands(dests)
    steps.push({ kind: 'rebase', sources: s.sent, dests: d.sent, bound: checks(s.bound, d.bound) })
    rewrite(sources)
  }
  const abandon = operands(plan.abandonCommitIds)
  steps.push({ kind: 'abandon', revisions: abandon.sent, bound: checks(abandon.bound) })
  rewrite(plan.abandonCommitIds) // jj rebases their descendants
  const abandoned = new Set(plan.abandonCommitIds)
  const survivors = (id: string): string[] =>
    abandoned.has(id) ? (byId.get(id)?.parent_commit_ids ?? []).flatMap(survivors) : [id]
  // How a message names a commit once the abandon ran: by change id if lightjj
  // rewrote it, or if it is a kept version — the abandon left it its change's
  // one copy, and the step that didn't run may have been stopped by a rewrite
  // outside lightjj that gave it a new commit id.
  const nameNow = (id: string) => {
    const e = byId.get(id)
    return e && (kept.has(id) || (rewritten.has(id) && !e.divergent)) ? e.change_id : id
  }
  for (const { name, targetCommitId } of plan.bookmarkRepoints) {
    const t = operands([targetCommitId])
    const leftOn = [...new Set(plan.entries.filter(e => e.bookmarks.includes(name)).flatMap(e => survivors(e.commit_id)).map(nameNow))]
    steps.push({ kind: 'bookmark', name, target: t.sent[0], leftOn, bound: checks(t.bound) })
  }
  steps[0].bound = [...new Set([...plan.seenCommitIds, ...steps[0].bound])]
  return steps
}

/** What the panel shows for changeId, and what its buttons would do, as a
 *  comparable string: the same string from a later response means that no
 *  operation in between changed either (DivergencePanel's warning). '' when
 *  there is nothing to resolve.
 *
 *  The plans stand for the work further up, which the panel doesn't show: an
 *  edit there (an agent working on top of one copy) changes no plan, while new
 *  work on an empty commit that a Keep would have dropped does. They, and the
 *  live marker, also stand for the entries' working-copy flags: `@` moving on
 *  from a commit is no change by itself. An open Keep
 *  confirm shows more, so `confirming` compares its two answers instead, with
 *  the commits they carry off. */
export function shownState(entries: DivergenceEntry[], changeId: string, confirming = false): string {
  const g = classify(entries).find(gr => gr.changeIds.includes(changeId))
  if (!g) return ''
  const outcome = (keeperIdx: number, choice: NonEmptyDescendantsChoice) => {
    const plan = buildKeepPlan(g, keeperIdx, choice)
    let steps: KeepStep[] | string
    try { steps = keepSteps(plan) } catch (e) { steps = String(e) } // Keep refuses
    return { ...plan, entries: undefined, steps, carried: confirming ? carriedOff(plan) : undefined }
  }
  const choices: NonEmptyDescendantsChoice[] = confirming ? ['rebase', 'abandon'] : ['ask']
  const canKeep = g.alignable && g.versions[0].length > 1
  const plans = canKeep ? g.versions[0].map((_, i) => choices.map(c => outcome(i, c))) : []
  const flags = new Set(['wc_reachable', 'any_working_copy', 'is_working_copy'])
  return JSON.stringify([g.versions, g.descendants, g.liveVersion, plans], (key, value) => flags.has(key) ? undefined : value)
}
