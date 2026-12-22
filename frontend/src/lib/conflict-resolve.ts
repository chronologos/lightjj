// Single conflict-resolution strategy shared by BOTH resolution surfaces:
//   - merge-controller.svelte.ts save()      (merge view, 3-pane editor)
//   - DiffPanel.svelte quickResolve/saveMerge (diff view, ◀Ours/Theirs▶ + ⧉ Merge)
//
// Before this module the two surfaces had DIVERGENT jj semantics for the same
// user intent ("resolve this file"): the diff-view path silently ran `jj edit`
// to move the working copy onto a non-@ target, while the merge-view path
// resolved in place via `jj resolve --tool`. resolveConflictFile() owns the
// @/non-@/remote decision in ONE place:
//
//   target          | strategy            | moves @?
//   ----------------+---------------------+----------------------------------
//   @ (working copy)| api.fileWrite       | no (it IS @)
//   non-@, local    | api.mergeResolve    | no (jj resolve -r <rev>)
//   non-@, SSH (501)| api.edit + fileWrite | YES — surfaced via the result's
//                   |                      | movedWorkingCopy flag; callers
//                   |                      | MUST show it, never silent
//
// Pure dependency injection — no api.ts import — so the strategy is unit-
// testable and each caller keeps its own race protection (gen counter or
// target-identity comparison) via the isStale hook.

import { ANSWER_CUT, ApiError, apiErrorCode } from './api-error'

/** api.fileWrite's guard (FileWriteGuard in api.ts), spelled out here. */
export interface WriteGuard { expectChangeId?: string; expectCommitId?: string; baseCommitId?: string }

export interface ResolveConflictApi {
  /** Write content into the working copy (snapshots @). SSH-compatible.
   *  Resolves to the resulting @ commit_id (api.fileWrite). */
  fileWrite: (path: string, content: string, guard?: WriteGuard) => Promise<{ commit_id?: string } | undefined>
  /** `jj resolve -r <revision> --tool` apply — resolves at any mutable
   *  revision WITHOUT moving @. Local-only: rejects with a "local mode"
   *  error (HTTP 501) in SSH mode. Resolves to the revision's resulting
   *  commit_id (api.mergeResolve). */
  mergeResolve: (revision: string, path: string, content: string, guard?: { baseCommitId?: string }, expect?: Record<string, string>) => Promise<{ commit_id?: string } | undefined>
  /** `jj edit <revision>` — moves @. Only used by the SSH fallback. */
  edit: (revision: string, ignoreImmutable?: boolean, expect?: Record<string, string>) => Promise<unknown>
  /** `jj resolve -r <revision> --tool :ours|:theirs` — jj's own whole-side
   *  resolution, at any revision, @ included, in either mode; deletes the file
   *  when that side deleted it (api.resolveSide). */
  resolveSide: (revision: string, path: string, side: 'ours' | 'theirs', guard?: { baseCommitId?: string }, expect?: Record<string, string>) => Promise<{ commit_id?: string } | undefined>
}

export interface ResolveConflictDeps {
  api: ResolveConflictApi
  /** Working-copy change_id at decision time. The @/non-@ branch compares the
   *  TARGET's change_id against this — change_id, NEVER commit_id: fileWrite
   *  snapshots @ → new commit_id, so a queue/target captured pre-snapshot
   *  would never compare equal by commit_id (merge-controller bug_040).
   *  Callers that only hold a precomputed is-working-copy flag (itself
   *  change_id-derived, e.g. DiffPanel's diffTarget.isWorkingCopy) express it
   *  as `() => flag ? target.changeId : undefined`. */
  getWorkingCopyChangeId: () => string | undefined
  /** Optional staleness probe — the caller's own race guard (shared gen
   *  counter, or live-target identity comparison). Consulted ONLY before the
   *  SSH fallback's `jj edit` (the point of no return: moving @ for a target
   *  the user has navigated away from is worse than not resolving). It is NOT
   *  consulted between edit and fileWrite — once @ has moved, completing the
   *  write is strictly better than aborting (moved @ + still-conflicted file).
   *  Callers still apply their own post-await guards to UI side effects. */
  isStale?: () => boolean
}

export interface ResolveTarget {
  /** change_id of the revision being resolved — the @-comparison key. */
  changeId: string
  /** Revision argument for non-@ ops (`jj resolve -r` / `jj edit`): the change_id,
   *  so it follows rewrites — a commit_id captured earlier may be hidden by now,
   *  and resolving a hidden commit makes the change divergent (issue #24). Use
   *  the commit_id only when the change_id is already divergent. */
  revision: string
  /** Real change_id the working-copy write must land on (server-checked: the
   *  @/non-@ decision above is made from a possibly stale view). Omit when only
   *  a commit_id is known. */
  expectChangeId?: string
  /** The commit the working-copy write must land on, or a later version of it
   *  (server-checked, 409 wc_moved): set for a copy of a divergent change, which
   *  expectChangeId can't tell from the other copies. Something outside may
   *  have moved @ onto another copy since the caller decided this one is @, and
   *  copies of one conflict usually hold the same bytes, so baseCommitId
   *  wouldn't notice. */
  expectCommitId?: string
  /** The commit the conflict was read from — the resolution was built from
   *  that file. Every strategy's write is refused (409 content_changed) if the
   *  file has changed since: resolved by hand in an editor, by `jj resolve`
   *  in a terminal, by an agent, or its conflict changed by a rewritten
   *  parent. Omit to overwrite whatever is there. */
  baseCommitId?: string
  /** X-JJ-Expect entries for the non-@ ops (`jj resolve -r`, the SSH
   *  fallback's `jj edit`) when `revision` is a commit_id: that id names its
   *  commit even after a rewrite outside has hidden it, and resolving or
   *  editing a hidden commit brings it back as one more copy of the change.
   *  The server refuses (409 revision_changed) instead. */
  expect?: Record<string, string>
  /** The sides the resolution was built from (reconstructSides). An empty
   *  result that IS a whole empty side — jj materializes a side that deleted
   *  the file and one that emptied it alike, as no lines — is resolved with
   *  jj's own `:ours`/`:theirs` (deps.api.resolveSide), which deletes the file
   *  when that side deleted it. Writing '' would leave a zero-byte file there
   *  (or "\n" through merge-resolve). */
  sides?: { ours: string; theirs: string }
}

/** The side an empty result takes whole: the one that is itself empty (deleted
 *  or emptied there). Undefined for any other result. */
export function emptySideTaken(sides: { ours: string; theirs: string } | undefined, content: string): 'ours' | 'theirs' | undefined {
  if (!sides || content !== '' || sides.ours === sides.theirs) return undefined
  return sides.ours === '' ? 'ours' : sides.theirs === '' ? 'theirs' : undefined
}

export type ResolveOutcome =
  | {
      ok: true
      /** The target's commit after the write — the base for writing the same
       *  file again. Absent when the server couldn't read it back. */
      commitId?: string
      /** True when the SSH fallback ran `jj edit` — the working copy now sits
       *  at the target revision. Callers MUST surface this through their
       *  message path (e.g. "Resolved <file>; working copy moved to <rev>
       *  (remote mode)"). */
      movedWorkingCopy: boolean
    }
  | {
      ok: false
      reason: 'stale' | 'error'
      error?: unknown
      /** True when the failure happened AFTER the SSH fallback's `jj edit` —
       *  the working copy has already moved even though the resolution did
       *  not complete. Callers MUST surface this in the same message as the
       *  error (movedWorkingCopyText). */
      movedWorkingCopy?: boolean
    }

/** What a caller says of a movedWorkingCopy whose write failed. Not that the file
 *  is still conflicted: a write is refused when the file changed since, which
 *  may have resolved it. */
export const movedWorkingCopyText = (changeId: string) => `The working copy was moved to ${changeId.slice(0, 8)} (remote mode).`

/** True for the backend's "requires local mode" 501 rejection (api.ts post()
 *  surfaces the response body's error string as Error.message). */
export function isLocalOnlyError(e: unknown): boolean {
  return e instanceof Error && e.message.includes('local mode')
}

/** Resolve one conflicted file at `target` with `content`. Never throws —
 *  failures come back as `{ ok: false }` outcomes so both call patterns
 *  (gen-guarded controller, identity-guarded component) handle them uniformly.
 *  Callers own the mutation lock (wrap this call in withMutation/onjjmutation)
 *  and all UI side effects (resolved-set updates, reloads, messages). */
export async function resolveConflictFile(
  deps: ResolveConflictDeps,
  target: ResolveTarget,
  path: string,
  content: string,
): Promise<ResolveOutcome> {
  const isWorkingCopy = target.changeId === deps.getWorkingCopyChangeId()
  const guard: WriteGuard = { expectChangeId: target.expectChangeId }
  if (target.expectCommitId) guard.expectCommitId = target.expectCommitId
  if (target.baseCommitId) guard.baseCommitId = target.baseCommitId
  try {
    // A whole empty side: jj resolves it the way that side has it (deleted or
    // empty). `jj resolve -r` works at @ too and in either mode, so this needs
    // neither the working-copy write nor the SSH fallback.
    const side = emptySideTaken(target.sides, content)
    if (side) {
      const res = await deps.api.resolveSide(target.revision, path, side, { baseCommitId: target.baseCommitId }, target.expect)
      return { ok: true, commitId: res?.commit_id, movedWorkingCopy: false }
    }
    if (isWorkingCopy) {
      // @ → plain working-copy write. SSH-compatible, handles empty content
      // natively (no "\n" normalization needed).
      const res = await deps.api.fileWrite(path, content, guard)
      return { ok: true, commitId: res?.commit_id, movedWorkingCopy: false }
    }

    // Non-@ → `jj resolve --tool` at the target. The canonical strategy: does
    // NOT move @.
    try {
      const res = await deps.api.mergeResolve(target.revision, path, content, { baseCommitId: target.baseCommitId }, target.expect)
      return { ok: true, commitId: res?.commit_id, movedWorkingCopy: false }
    } catch (e) {
      if (!isLocalOnlyError(e)) throw e
      // SSH mode (the endpoint 501s) → explicit fallback: move @ onto the
      // target, then write. This is the ONLY path that moves the working
      // copy, and it reports doing so.
      if (deps.isStale?.()) return { ok: false, reason: 'stale' }
      try {
        await deps.api.edit(target.revision, false, target.expect)
      } catch (e) {
        if (apiErrorCode(e) !== ANSWER_CUT) throw e
        // Only the move may have completed: the write wasn't sent.
        throw new ApiError(`not saved, and the working copy may have moved to ${target.changeId.slice(0, 8)}: the answer to that step was lost (check the log)`, (e as ApiError).status, ANSWER_CUT)
      }
      let res: { commit_id?: string } | undefined
      try {
        res = await deps.api.fileWrite(path, content, guard)
      } catch (writeErr) {
        // @ has already moved. A failed write here is the worst state
        // (relocated working copy + still-conflicted file) — report BOTH
        // facts so the caller can tell the user, never silently.
        return { ok: false, reason: 'error', error: writeErr, movedWorkingCopy: true }
      }
      return { ok: true, commitId: res?.commit_id, movedWorkingCopy: true }
    }
  } catch (e) {
    return { ok: false, reason: 'error', error: e }
  }
}
