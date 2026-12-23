# jj Divergence — Taxonomy & Resolution Design

Stress-tested 2026-03-04. See "Failed heuristics" for what NOT to use.

## What divergence is

A **divergent change** = one change_id, 2+ visible commit_ids. Happens when a commit is rewritten and the old version stays visible (not hidden by the rewrite).

**Visibility is the only trigger.** `jj undo` and `jj op restore` do NOT cause divergence — they replace the view wholesale, so the rewritten commit becomes hidden. Only op-log **merges** produce divergence: `fetch` (remote rewrote independently) or `--at-op` (you rewrote from a pinned stale view).

### `/N` offset ordering — NOT timestamp

`xyz/0` = lowest offset = most recently **inserted into jj's index** (`lib/src/index.rs:217-221`, `GlobalCommitPosition` descending). This is "when jj learned about the commit", not `committer_ts`. A fetch can bring in a commit with newer committer_ts that gets `/1` because the local rewrite was indexed first. **Do not sort by committer_ts to match jj's `/N`.** **Do not count the copies either:** ask jj, with the `change_offset` template keyword (jj 0.40 and 0.48). Counting goes wrong because

- `jj log` with a graph puts the working copy's branch first, so its order isn't index order (`--no-graph`'s is);
- hidden copies count: after `jj undo` of a describe, the visible commit is `/1` and the undone one `/0`, and a later divergence can have `/0` and `/2` visible;
- so do copies that the revset leaves out: the other one when a filter hides it, an immutable one in the panel's `& mutable()`.

lightjj shows `/N` where jj's log does, on divergent and hidden commits. A change with one visible commit is named by its bare change id, whatever that commit's number.

## Empirical findings

### Large large repo case study (2026-03-04)

- **42** divergent change_ids, **4 mutable**. The 38 immutable are old trunk rewrites. Immutable divergence **never clears** — both copies are ancestors of visible heads, `jj util gc` only prunes unreachable. Filter `& mutable()` in the UI revset and never show them.
- The 4 mutable form **one 4-change stack × 2 copies**. Inter-stack tree diff: 2 files, +3/-2 — `/0` has edits `/1` doesn't.
- `contained_in("::working_copies()")` correctly discriminates: all of `/0` = Y, all of `/1` = N.
- `/1`'s tip has a non-divergent child (an automated warm-merge) pinning the stack visible.
- One **4-way immutable**: 2 share a parent, 2 don't → concurrent edit that later rebased twice. 2×2 product.

### `--at-op` forced concurrent rewrite (scratch repo)

- Two copies, **same parent**, tree-identical (0-file diff), descriptions differ
- `committer_ts` on the `--at-op` copy is **newer** — `--at-op` stamps `now()`, not at-op-time

### `jj abandon` resolves single-level divergence

Abandoning one copy immediately makes the survivor non-divergent (`index.rs:245-247`: `is_divergent()` = count-of-visible > 1). **Stack-inherited divergence does NOT auto-resolve** — abandoning the root auto-rebases only ONE of its two children. The full losing stack must be abandoned.

## Discriminators (the ones that work)

| Signal | Template | Meaning |
|---|---|---|
| **Parents match?** | `parents.map(\|p\| p.commit_id()).join(",")` — compare client-side | Same → both rewrote from same base (concurrent edit). Different → one was rebased. |
| **Tree delta empty?** | `api.diffRange(v1, v2)` | Empty → only metadata differs. Non-empty → content at stake. No answer (the request failed) is neither: the copies count as not compared, and nothing is recommended. |
| **WC-reachable?** | `if(self.contained_in("::working_copies()"), "1", "")` | See "jj edit inversion" below — must be guarded. |

### `::working_copies()` guard — the `jj edit` inversion

The WC-reachable signal means "ancestors of wherever `@` sits right now", NOT "the version you've been iterating on". If the user runs `jj edit xyz/1` to inspect the stale version (the single most natural reaction to seeing a divergence warning), the signal inverts: `/1` becomes WC-reachable, `/0` doesn't.

**Suppression rule:** if `working_copies() & change_id(X)` is non-empty — i.e., `@` IS one of the divergent versions — the signal is tautological. Strip it. Show neutral badges.

Without the guard, the UI would recommend keeping whichever version the user most recently clicked on.

## Failed heuristics (do not use)

| Heuristic | Why it fails |
|---|---|
| **Later `committer_ts` = intentional** | `--at-op` stamps `now()`, so it's ALWAYS the newer ts, and it's ALWAYS the rewrite from the oldest view. Structurally inverted, not clock skew. Plus clock skew across workspaces/machines is also possible. |
| **commit_id sort matches jj's `/N`** | `/N` is index-insertion order (`GlobalCommitPosition`). commit_id is a content hash — unrelated. An early `DivergencePanel` revision sorted by commit_id and mislabeled; current code preserves jj's emission order. |
| **Tree delta has files outside `fileUnion` → trunk noise → reclassify as pure rebase** | One-bit test poisons a multi-file delta. If trunk touched one unrelated file AND the stale version has a real edit, the real edit gets classified as "trunk noise" too. Correct: **subtract** outside-fileUnion files from the delta, then check if remainder is empty. |
| **Limiting the diff to the paths in each copy's file list** | A renamed file is listed under its new name only. A copy that renamed `old` to `new` and one that kept `old` and added the same `new` came out identical, and on different parents with "Keep", high confidence. `comparedFiles` adds the old names (`renamed_from`), and sets no limit for copies on the same parent, where there is no trunk churn to leave out. |
| **An empty diff over a merge's listed files = no difference** | jj leaves a deletion out of a merge's own file list when one of its parents renamed that file (0.40 through 0.48), and nothing in the list tells. For copies on different parents, a non-empty merge without a difference is "not compared". |
| **Alike tops = alike stacks** | A file that one copy's lower change adds and its top change deletes is in neither top. The stacks came out identical, with "Keep", high confidence, and dropping that copy dropped the only visible commit with the file. When the tops are alike, `compareCopies` compares every level below them too. |
| **"Will clear on its own" for immutable** | Never clears. Trunk ancestry is permanent. |

## Taxonomy

| Parents | Tree Δ | Kind | Safe auto-action? |
|---|---|---|---|
| Same | empty | **Metadata drift** | No — can't tell which description was the intended one. Show both, single-click per side. |
| Same | non-empty | **Edit conflict** | No — both may have wanted changes. Show diff, manual pick. |
| Different | empty | **Pure rebase** | Weak yes — trees identical, question is which trunk point. "Fresher trunk" = parent closer to `trunk()`. |
| Different | non-empty (after subtracting outside-`fileUnion` files) | **Rebase + edit** | No — WC-reachable is a hint (when not tautological), but warn on content delta. |
| Different | empty after subtraction | **Pure rebase** (misfiled above) | See row 3. |
| Different | empty, but the list of files compared may lack one (`ComparedFiles.incomplete`) | **Not compared** | No — nothing is recommended. |
| Mixed (N>2 copies) | — | **Compound** | No — group by parent, recurse into 2-way subcases. |

**In a stack, "Tree Δ" is that of the tops, or, when it is empty, those of all the levels below** (`compareCopies`), so an empty one means alike at every level. A lower level is compared on the files that it and the levels below it changed: a file that only a level above changed still has trunk's edits there. A stack of n changes costs n − 1 more `jj diff` calls, side by side, when the panel opens (over SSH a round trip each), and only when its tops are alike. The panel shows the levels that differ, since the diff of the tops is empty. When the tops differ, the panel shows their diff and says that the levels below weren't compared: a file that only a lower change has isn't in that diff. It says so too when the tops are alike but the columns aren't lines of descent.

**No case is "High confidence, zero content at risk" for one-click auto-resolve.** The safest thing a UI can do is show the right information and make the right action one click — not pick the side.

## Stack detection

Change X is **stack-inherited** if `parent(X/0).change_id == parent(X/1).change_id` AND that parent is itself divergent. Walk up until parents don't share a change_id = divergence root. Resolve the whole chain as one unit (abandoning the root alone doesn't cascade — verified empirically).

```
findRoot(C):
  v0, v1 = versions of C  # index order — use jj's emission order, not ts-sort
  p0, p1 = v0.parents[0], v1.parents[0]
  if p0.change_id == p1.change_id and p0.divergent:
    return findRoot(p0.change_id)
  return C

stacks = groupBy(mutableDivergentChanges, findRoot)
```

**Gap:** assumes single-parent commits. Divergent merges need full parent-set comparison.

### Phantom-edge cycle (crash found 2026-03-05)

The naive check — "parent change_id agrees and is in byChange" — can loop forever. `byChange` is filtered by `& mutable()`. A commit's parent can be the **immutable** copy of a change whose **mutable** copy is in byChange. `byChange.has(parent_change_id)` returns true but the actual parent commit was filtered out. Recursing follows an edge that doesn't exist in our view of the DAG.

Observed in a large repo with an automated warm-merge train: 154 merge commits, each divergent (mutable + immutable copy), forming a chain. One commit's parent was the immutable copy of a change further up → phantom edge closed the loop → `findRoot` stack overflow.

Fix (`divergence.ts:56-78`): require `vs.length >= 2` (single-copy entries aren't stack-inherited — nothing to "all agree" on) AND each version's `parent_commit_ids[0]` must be a commit_id present in `byChange.get(p0)`. This constrains the walk to real commit-DAG edges, which are acyclic. The panel separately rejects single-version groups as "divergent with immutable sibling, cannot resolve" — can't abandon immutable copies.

## Collateral — what "Keep A" must also do

### 1. Non-divergent descendants of the losing stack

Revset: `(stale_root::):: ~ ::keeper_tip ~ divergent()` — finds them correctly. But **do not silently abandon**:

- If all found descendants are `empty` → abandon without prompt (warm-merge noise) — unless something hangs on one: a commit, a bookmark or a working copy (some workspace's `@` is that commit — `any_working_copy`, the `working_copies()` revset: the commit's `working_copies` keyword is empty in a single-workspace repo; a working copy higher up is a commit on it, unless only what the plan abandons stands between: jj moves that working copy itself). Such a one is rebased onto the keeper like a non-empty descendant, without the prompt (it holds no content to decide about), and what sits on it follows. Abandoning it made jj move what sat on it onto the abandoned commits' surviving parents: in the megamerge workflow (an empty merge of the stack and other branches, the work on top), the work landed on the other branches alone, without the kept change (jj 0.48), or the abandon failed ("merge commits with the root commit", jj 0.40); a bookmark or `@` on it went to its surviving parents the same way (a merge's: a conflicted bookmark, `@` on their merge). An empty descendant on which only what the plan abandons sits (a losing version, another such empty descendant, a non-empty one the confirm's [Abandon anyway] abandons) is abandoned too. One with a kept version above it is still abandoned: rebased onto that keeper, it would sit on its own descendant.
- If ANY is non-empty → enumerate in a confirm modal: `"This will also abandon: abc12345 'fix the thing' (+340/-12)"` with [Rebase onto keeper] / [Abandon anyway] / [Cancel]. The first is usually what the user wants — `jj rebase -s <descendant> -d <keeper_at_same_level>` before the abandon. **Same level, not tip** — a branch-off from the stack's root rebases onto the keeper's root; landing on the tip would add the intermediate levels' changes to its base. Same pattern as bookmark repoint below. A merge descendant keeps its other parents: `-d` sets the whole parent set, so the rebase names each of them, with the losing ones replaced by the keeper (`-d <other parent> -d <keeper>`); a bare `-d <keeper>` dropped the rest, and their content, from its tree. Either answer plans the Keep again (`buildKeepPlan(group, keeperIdx, 'rebase' | 'abandon')`): [Abandon anyway] counts the descendants as losing, so an empty descendant only they sat on is abandoned with them, and one that stays takes their parents in their place — the keeper for a losing version among them, any other parent as it is, as jj's abandon would keep it (kept as its parent, their abandon moved it onto the losing stack's base: a redundant trunk parent, or on `root()` a merge jj 0.40 refuses, which stopped the Keep partway).

### 2. Conflicted bookmarks

`jj bookmark set <name> -r <keeper_version_of_same_change_id>` — NOT `<keeper_tip>`. A bookmark on the stack's middle commit (change_id B) should repoint to B's keeper, not jump to D. Map by change_id.

A bookmark on a descendant the plan abandons ([Abandon anyway], or an empty one a kept version sits on) goes to the kept version that descendant sat on (the highest level, as its rebase would), and the confirm names each one with where it goes: its own commit is gone, so it can't stay on its change. Left to `jj abandon --retain-bookmarks`, it moved to the descendant's parent, a dropped copy too, and so past the whole losing stack to trunk, with no step and nothing in the confirm; a push from there moved the remote branch back to trunk (found by the real-jj test, jj 0.40 and 0.48). The kept version is where the abandon would have put it if the losing copy had been the kept one, and it is the line the user chose to keep. Deleting it instead would make a push delete the remote branch, which nobody asked for. When the kept version it goes to sits on a commit the abandon drops (the abandon moves it), keepSteps refuses the Keep before anything runs, as it does for a bookmark on a dropped copy in that shape: no name for it is safe after the abandon.

## Strategy recommendations (shipped 2026-03-10)

Maps the taxonomy above into a ranked `Strategy[]` — what the panel recommends, not just what it classifies. Strategies mirror the jj guide's four (docs.jj-vcs.dev/guides/divergence); we implement three, the fourth (accept/do-nothing for immutable-vs-immutable) is the implicit null.

| jj-guide strategy | jj command | lightjj strategy kind |
|---|---|---|
| 1: Abandon | `jj abandon <loser-id>` | `keep` (keeps the winner, abandons others) |
| 2: Split identity | `jj metaedit --update-change-id <id>` | `split-identity` |
| 3: Squash | `jj squash --from <loser> --into <keeper>` | `squash` |
| 4: Accept | — | Empty recommendation list |

`recommend(group, refinedKind)` returns ranked list; `[0]` renders as the primary card, `[1..]` as secondary pills. Confidence capped at `medium` for anything content-at-risk — `high` reserved for pure-rebase + live-hint (picking wrong is a provable near-no-op).

| RefinedKind | liveVersion | → primary | confidence |
|---|---|---|---|
| `pure-rebase` | set | keep live | **high** |
| `pure-rebase` | null | keep (no target — user picks) | medium |
| `metadata-only` | any | keep (no target) | low |
| `edit-conflict` | any | squash (into live if set); for a stack: keep live if set, else nothing | medium (keep: low) |
| `rebase-edit` | set | keep live (+ warn) | medium |
| `rebase-edit` | null | squash (no target); for a stack: nothing | low |
| `compound` / non-alignable / N>2 | — | *(empty — manual only)* | — |
| `pending` / `unknown` (comparison not in, failed, or of files that may not be all) | — | *(empty)* | — |

**Immutable-sibling** (1-copy group, the other filtered by `& mutable()`): two hardcoded buttons — NOT routed through `Strategy[]` (would overload `'keep'` with inverted semantics). Split-identity primary (preserves mutable work as a new change); abandon-mutable secondary ("accept trunk's version").

**Not implemented:** fresher-trunk heuristic for pure-rebase+null-live. Design: lazy `jj log -r 'heads(P0|P1)'` fetch → the column whose parent is the sole head is the freshly-rebased one. Needs a `heads()` API wrapper first.

## Implementation (shipped 2026-03-05)

- Template/parser: `internal/jj/divergence.go` — 11 fields, NO `committer.timestamp` (see §"Failed heuristics")
- Endpoint: `GET /api/divergence` (`handlers.go`)
- Classifier: `frontend/src/lib/divergence.ts` — `classify()` + `alignColumns()` + `comparedFiles()` + `compareCopies()` + `refineRebaseKind()`
- **Strategy engine (2026-03-10):** `frontend/src/lib/divergence-strategy.ts` — `recommend()` pure function; `POST /api/metaedit-change-id` for split-identity
- Panel: `DivergencePanel.svelte` — unified column rendering + strategy card; `{#key}` in parent makes every load, Reload included, a fresh mount
- 45 frontend tests, 11 backend

### Column alignment (found during review, not in initial design)

`findRoot` checks parent **change_ids** match, but `/N` emission is per-commit index position. A 4-step rebase-then-describe sequence produces crossed columns: `A/0=A₂, A/1=A₁, B/0=B₃(parent A₁), B/1=B₂(parent A₂)`. Without alignment, `buildPlan(0)` keeps `{A₂, B₃}` but abandons B₃'s parent — jj auto-rebases B₃ onto trunk, silently wrong. `alignColumns()` permutes by parent **commit_id**; returns `null` on arity mismatch or non-bijective mapping → `alignable: false` → panel disables Keep.

### Acting on what the panel showed (2026-12)

The panel loads once, and its actions name commits by full commit id. If a copy is rewritten outside lightjj (the CLI, an agent, another workspace) while the panel is open, that id names a hidden commit, and jj acts on it anyway: `jj rebase`, `jj bookmark set`, `jj metaedit` and `jj squash --into` bring it back as one more copy of the change, and `jj abandon` skips it and exits 0 (jj 0.40 and 0.48). So every action sends its commits in `X-JJ-Expect` (`commitsExpect`: the full id as the revision, its 12-character short id as the commit). Keep's plan is bound to the whole group it was built from (`KeepPlan.seenCommitIds`: every version of every column, and the descendants it moves or abandons): its first step checks them all, so a group that moved is refused before anything runs. Each later step (`keepSteps`) checks the commits it names by commit id and the kept versions, so a rewrite outside landing between steps is refused too: unchecked, it brought the old kept copy back at the bookmark step, made the abandon skip a dropped copy that had been rewritten, or (the kept copy abandoned outside) dropped the change's last copy (jj 0.40 and 0.48). The plan's own steps rewrite commits too — `rebase -s D` also moves a collateral merge M of D and a loser — and a check can't tell lightjj's own rewrite from one outside, so a step never names by commit id what an earlier step rewrote: it names it by change_id (unbound; what moved it was lightjj's own step). Named by its old commit id, the next rebase brought the hidden M back as a second copy (and, on jj 0.40, made the abandon fail). A divergent commit an earlier step rewrote (a kept version sitting on a dropped one) has no safe name, so such a plan is refused before it starts. A step that names a commit by change_id is refused the same way when a rewrite outside makes that change divergent mid-plan: jj refuses the pinned id (`exactly(…, 1)`), and the server answers that with 409 `not_one_revision` (runMutation, `jj.NotOneRevision`) rather than jj's raw "more than the expected 1 revisions". The Keep reads it as a change outside, like `revision_changed` (`changedOutside`): every id it sends is one lightjj read or rewrote. The code is its own because elsewhere the id can be one a person typed, where nothing changed. A refusal closes the panel (a retry would be refused again): before the first step it says the divergence changed; after it, it says which steps were done and which weren't. Until the abandon has run, opening the panel again loads the divergence as it is now. After it, the divergence is gone, and a bookmark whose `bookmark set` didn't run is where `jj abandon --retain-bookmarks` left it: on the dropped copy's nearest ancestor that wasn't dropped (trunk, under a dropped stack), or conflicted across several (a dropped merge; jj 0.40 and 0.48). The message names that commit (`KeepStep.leftOn`), since a push from there would move the remote bookmark back.

### Tested on real jj (2026-12)

The unit tests pin the plan and its requests; where jj's rebase and abandon then put commits, bookmarks and working copies only real jj says. `frontend/src/lib/divergence-keep.jj.test.ts` builds each shape a review checked by hand (#146, #149, #151 each found a real bug that way) in a fresh repo, runs the real planner against a lightjj server, and checks the result with invariants that don't depend on the shape: nothing the user didn't confirm is lost, nothing hidden comes back, no new divergence, bookmarks and working copies on their change. CI runs it on the oldest and newest supported jj (test.yml), and daily on jj's newest release (jj-latest.yml). A new shape is a few lines there; run it after changing `divergence.ts` or `divergence-actions.ts`.

## Stale immutable detection (shipped 2026-03-10)

Force-push from another machine creates immutable divergence: both copies are in trunk, neither clearable by `jj util gc`. The `divergent() & mutable()` revset misses them entirely.

**Detection:** `GET /api/stale-immutable` runs `jj log -r 'divergent() & immutable()'`, groups by change_id, filters to actionable pairs (exactly 2 copies, bookmark asymmetry — one has bookmarks, the other doesn't). The bookmarked copy is the keeper (remote considers it canonical after force-push).

**Trigger:** Right after a git fetch or push from lightjj, and, throttled, after any other operation, including ones run outside lightjj.

**Resolution:** MessageBar warning with "Clean up" button → `POST /api/abandon` with `ignore_immutable: true` and the stale commit_ids. Reuses the existing abandon endpoint — jj accepts commit_id prefixes in `-r` flags, which disambiguates divergent copies that share a change_id.

**Why bookmark asymmetry works:** `jj git fetch` moves remote-tracking bookmarks to the newly imported commit. The old local copy loses its bookmark — it's an orphan. Verified empirically with force-push of tagged release.

## Open questions

- **Divergent merge commits** — `parents[0]` comparison is wrong. Compare full parent sets? Rare enough to punt.
- **"Fresher trunk" for pure-rebase recommendation** — `parent.contained_in("::trunk()")` one-bit check: if one parent is in trunk ancestry and the other isn't, the in-ancestry one is stale (trunk moved past it). Both in ancestry → need ancestor-distance. Not implemented; pure-rebase just shows "trees identical, either is safe" without picking.
- ~~**"Rebase onto keeper" in non-empty-descendant confirm**~~ — shipped (and taken without the confirm for an empty descendant that holds something up, §1). Before the abandon, one `jj rebase -s <descendants> -d <dest> -d …` per distinct parent set: each descendant keeps its parents, with a losing one replaced by the keeper at its level and one the plan abandons too (a dropped empty descendant, or what [Abandon anyway] abandons) by its own parents in turn (`rebaseDests`), so a merge keeps its other parents. `g.descendants` holds the direct children of the versions, so `-s D1` pulls D1's chain along; a descendant can still sit on another one — a merge M of D1 and a dropped copy — and the rebase that moves D1 moves M too, which is why `keepSteps` names M by change_id at its own rebase (see "Acting on what the panel showed").
