// Merge-mode state + async orchestration, extracted from App.svelte so the
// gen-counter race invariants are testable (the inline block accumulated
// bug_009/013/039/040/047/048/051 — all races, all caught post-ship by
// bughunter). Follows the revision-navigator pattern: shared gen wraps
// multiple async ops so each invalidates the others.

import { api as sharedApi, type ConflictEntry } from './api'
import { bindTab } from './tab-scope'
import { notUtf8Message } from './eol'
import { reconstructSides, type MergeSides } from './conflict-extract'
import { movedWorkingCopyText, resolveConflictFile } from './conflict-resolve'
import { ANSWER_CUT, apiErrorCode } from './api-error'

export interface MergeQueueItem {
  commitId: string
  changeId: string
  path: string
  sides: number
}

export interface MergeController {
  /** Conflict queue from GET /api/conflicts. Stale-while-revalidate on re-enter. */
  readonly queue: ConflictEntry[]
  /** True while the queue fetch is in flight. */
  readonly queueLoading: boolean
  /** Selected queue item. Null = nothing selected. */
  readonly current: MergeQueueItem | null
  /** Reconstructed conflict. Null = loading, unsupported, or no selection. */
  readonly sides: MergeSides | null
  /** True while loading sides or saving a resolution. */
  readonly busy: boolean
  /** Session-local resolved set — `commitId:path` keys. Persists across enters. */
  readonly resolved: Set<string>
  /**
   * Enter merge mode: reset current/sides (NOT resolved — resume behavior),
   * fetch the queue. Returns true if fetch succeeded, false on error — caller
   * decides whether to bounce activeView (bug_013: don't clobber if user
   * navigated away during the await).
   */
  enter(): Promise<boolean>
  /**
   * Select a queue item, load its conflict sides. Bumps the shared gen so a
   * prior save's finally-block bounces (bug_048: nav-during-save). Clears
   * sides synchronously before the await (bug_047: no stale-panel flash).
   */
  selectFile(item: MergeQueueItem): void
  /**
   * Write resolved content via the unified strategy (conflict-resolve.ts,
   * shared with DiffPanel's quickResolve/saveMerge): `@` → api.fileWrite;
   * non-@ → api.mergeResolve (`jj resolve --tool cp`, does NOT move @);
   * non-@ in SSH mode (501) → explicit jj-edit + fileWrite fallback, surfaced
   * as a warning ("working copy moved"). The @-branch compares change_id,
   * NOT commit_id (bug_040: fileWrite snapshots @ → new commit_id) — except
   * for a divergent item, whose change_id `@` may share as another copy: it
   * is `@` only as the working copy's own commit, and goes by commit_id,
   * bound, as decided when its panel opened (selectFile) — to the commit it
   * was read from, then to the one each Save of its panel produced. Its write
   * to `@` is bound too (expectCommitId), so a `jj edit` onto the other copy
   * outside, before the log caught up, is refused rather than written there.
   * Returns false on error/skip so caller can leave the panel open.
   * `written` is called as soon as the content has landed, BEFORE the
   * post-save refresh: the panel marks its buffer clean there, so the refresh
   * (loadLog holds the diff while editors hold unsaved text) doesn't take the
   * just-saved text for unsaved work.
   */
  save(content: string, written?: () => void): Promise<boolean>
}

export interface MergeControllerDeps {
  onError: (e: unknown) => void
  onWarning: (text: string) => void
  withMutation: <T>(fn: () => Promise<T>) => Promise<T | undefined>
  /** The merge view was left (another view or tab) while a save was out, and the
   *  panel with its result went with it: there is no "save again" to offer. */
  panelGone?: () => boolean
  reload: () => Promise<void>
  getWorkingCopyChangeId: () => string | undefined
  /** The working copy's commit_id: decides whether a divergent item, which
   *  shares its change_id with the other copies, is `@`. */
  getWorkingCopyCommitId: () => string | undefined
}

export function createMergeController(deps: MergeControllerDeps): MergeController {
  const api = bindTab(sharedApi) // multi-request writes stay in the tab they started in
  let queue = $state<ConflictEntry[]>([])
  let queueLoading = $state(false)
  let current = $state<MergeQueueItem | null>(null)
  // Whether `current` goes by commit_id: its change was divergent in the list
  // it was picked from. Decided when the panel opens, not at Save: a refusal
  // reloads the list, and a copy abandoned outside leaves one copy there, so a
  // Save decided from that list went by change_id and resolved the other copy.
  let currentByCommitId = false
  let sides = $state<MergeSides | null>(null)
  let busy = $state(false)
  let resolved = $state(new Set<string>())

  // Shared gen across enter/selectFile/save — the load-bearing invariant.
  // Each op bumping it invalidates the others' post-await writes. Two
  // isolated createLoader instances can't express this (bug_048 would regress).
  let gen = 0
  // queueLoading has its OWN counter: `gen` is bumped by selectFile (which
  // never touches queueLoading), so gating the finally-clear on `g === gen`
  // would strand the flag when a nav lands during save()'s post-resolve
  // refetch. queueGen is bumped only by refreshQueue itself — only a
  // competing queue fetch suppresses the clear (the bug_009 invariant).
  let queueGen = 0

  // Shared queue fetch for enter() and save()'s post-resolve refresh. Caller
  // owns the gen bump; this only writes `queue` when its caller's gen is live.
  async function refreshQueue(g: number): Promise<void> {
    const qg = ++queueGen
    queueLoading = true
    try {
      const q = await api.conflicts()
      if (g !== gen) return
      queue = q
    } finally {
      if (qg === queueGen) queueLoading = false
    }
  }

  async function enter(): Promise<boolean> {
    // bug_039: reset stale panel state; keep resolved (resume behavior).
    // busy too — a selectFile suspended at await when enter() bumps gen will
    // skip its finally-clear (g !== gen), leaving busy stuck.
    current = null
    sides = null
    busy = false
    const g = ++gen
    try {
      await refreshQueue(g)
      return true
    } catch (e) {
      if (g !== gen) return true  // superseded — not an error
      deps.onError(e)
      return false
    }
  }

  async function selectFile(item: MergeQueueItem) {
    current = item
    currentByCommitId = queue.filter(e => e.change_id === item.changeId).length > 1
    // A fresh read: its panel's first Save is based on what it reads, whatever an
    // earlier panel on this item saved or was told it may overwrite.
    writeBases.delete(`${item.commitId}:${item.path}`)
    copies.delete(`${item.commitId}:${item.path}`)
    const g = ++gen
    // bug_047: clear before await so {#key} remounts to "Loading…" not stale.
    sides = null
    busy = true
    try {
      const { content, lossy } = await api.fileShow(item.commitId, item.path, true)
      if (g !== gen) return
      if (lossy) {
        deps.onWarning(notUtf8Message(item.path))
        return
      }
      const reconstructed = reconstructSides(content)
      sides = reconstructed
      if (!reconstructed) {
        deps.onWarning(`${item.path}: unsupported conflict format (N-way, git-style, or mixed line endings)`)
      }
    } catch (e) {
      if (g !== gen) return
      deps.onError(e)
    } finally {
      if (g === gen) busy = false
    }
  }

  // Base of the next write per item (`commitId:path`), @ or not: the commit its
  // conflict was read from until a write lands, then the commit that write
  // produced, so a second Save from the same panel isn't refused against the
  // first; undefined after a content_changed refusal, so the next Save
  // overwrites (FileEditor's rule).
  const writeBases = new Map<string, string | undefined>()
  // A divergent item's commit once a Save of its panel has rewritten it: where
  // the next Save goes, bound (`currentByCommitId`). Unlike its base, kept
  // after a content_changed refusal: the copy is still that commit.
  const copies = new Map<string, string>()

  async function save(content: string, written?: () => void): Promise<boolean> {
    const cur = current
    if (!cur) return false
    const key = `${cur.commitId}:${cur.path}`
    const base = writeBases.has(key) ? writeBases.get(key) : cur.commitId
    // A divergent item goes by the commit of its copy: the one it was read
    // from, or the one its panel's last Save produced (a write to `@` gives
    // the copy a new commit, and the old one is hidden).
    const copy = currentByCommitId ? (copies.get(key) ?? cur.commitId) : undefined
    // bug_048/051: shared gen + withMutation mutex.
    const g = ++gen
    const result = await deps.withMutation(async () => {
      busy = true
      try {
        // The @/non-@/SSH strategy lives in conflict-resolve.ts — the single
        // resolution path shared with DiffPanel. bug_040 (change_id, NOT
        // commit_id, decides the @ branch) is enforced inside it.
        const outcome = await resolveConflictFile(
          {
            api: { fileWrite: api.fileWrite, mergeResolve: api.mergeResolve, edit: api.edit, resolveSide: api.resolveSide },
            // A divergent item shares its change_id with the other copies, one
            // of which may be `@`: it is `@` only as the working copy's own
            // commit. One a snapshot has rewritten since the list loaded goes
            // the non-@ way, bound, and is refused rather than written to @.
            getWorkingCopyChangeId: copy
              ? () => deps.getWorkingCopyCommitId() === copy ? cur.changeId : undefined
              : deps.getWorkingCopyChangeId,
            // Shared-gen staleness: a selectFile/enter during this save's
            // await means the SSH fallback must NOT move @ for a stale target.
            isStale: () => g !== gen,
          },
          // change_id for non-@ ops: `current` keeps its pre-save commit_id (see
          // below), so re-saving the same item by commit_id would resolve a
          // hidden commit. Divergent change_ids are ambiguous → commit_id,
          // bound to it: a copy rewritten outside since the queue loaded is
          // refused (revision_changed), not brought back by `jj resolve -r` or
          // the SSH fallback's `jj edit`. Its write to `@` lands on that copy
          // or is refused (wc_moved): the change_id names every copy.
          {
            changeId: cur.changeId,
            revision: copy ?? cur.changeId,
            expectChangeId: cur.changeId,
            expectCommitId: copy,
            baseCommitId: base,
            expect: copy ? { [copy]: copy } : undefined,
            // An empty result taking a whole empty side goes to jj's :ours /
            // :theirs, which deletes a file that side deleted.
            sides: sides ?? undefined,
          },
          cur.path, content,
        )
        if (outcome.ok && outcome.commitId) {
          writeBases.set(key, outcome.commitId)
          if (copy) copies.set(key, outcome.commitId)
        }
        // A relocated working copy MUST be reported BEFORE any early return —
        // including the gen-supersede one below. By the time the SSH
        // fallback's `jj edit` has run, @ has moved on the remote; navigating
        // away (gen bump) does not undo that. The MessageBar warning is
        // app-level, not tied to the (possibly superseded) selection.
        // conflict-resolve.ts contract: "Callers MUST surface this."
        // A failed write reports it with the failure (below), in one message:
        // the second would replace the first.
        if (outcome.ok && outcome.movedWorkingCopy) {
          deps.onWarning(`Resolved ${cur.path}; working copy moved to ${cur.changeId.slice(0, 8)} (remote mode)`)
        }
        // Landed: clean before the refresh below. Over SSH the fallback's
        // `jj edit` abandons an empty @, so a refresh that still saw this
        // buffer as unsaved held the diff on that vanished @ and replaced the
        // moved-@ warning above with "your unsaved edits are kept".
        if (outcome.ok) written?.()
        if (!outcome.ok) {
          if (outcome.reason !== 'error') {
            // 'stale': over SSH a save outside @ first moves @ there, which isn't
            // done for a file the user has left. Nothing was written, and they
            // pressed Save: say so.
            deps.onError(new Error(`${cur.path} was not saved — you moved on before it could be. If it still has a conflict, open it again in the merge view.`))
            return false
          }
          const code = apiErrorCode(outcome.error)
          const msg = outcome.error instanceof Error ? outcome.error.message : String(outcome.error)
          const moved = outcome.movedWorkingCopy ? ` ${movedWorkingCopyText(cur.changeId)}` : ''
          // The panel this save came from is gone, and what the user typed in it:
          // the view was left, or came back, or shows another file by now. The
          // user still has to hear that it wasn't saved, and of which file; the
          // panel that may be open now isn't this save's to change.
          const left = g !== gen || !!deps.panelGone?.()
          const notSaved = left && !msg.includes(cur.path) ? `${cur.path} was not saved` : 'Not saved'
          /** `next` is what the user can do in the panel. */
          const refused = (next: string) => deps.onError(new Error(`${notSaved} — ${msg}.${moved} ${left
            ? 'If it still has a conflict, open it again in the merge view.' : next}`))
          if (code === ANSWER_CUT) {
            // Saved or not: the reloaded list and log show which.
            deps.onWarning(`${cur.path}: ${msg}.${moved}`)
            await deps.reload().catch(() => {})
          } else if (left) {
            refused('')
            if (code === 'wc_moved') await deps.reload().catch(() => {}) // as below
          } else if (code === 'content_changed') {
            // Changed outside since it was read (resolved by hand, `jj resolve`):
            // the panel's result was built from the old conflict.
            writeBases.set(key, undefined)
            refused('Save again to overwrite it (the other version stays in jj evolog).')
          } else if (code === 'revision_changed') {
            // The revision itself was rewritten or abandoned outside (or, for a
            // divergent item, by this panel's own earlier save): saving again
            // would be refused again. The panel (and its buffer) stays; the
            // reloaded list holds the conflicts as they are now.
            refused('The list now shows its conflicts as they are; saving this panel again would be refused.')
          } else if (code === 'wc_moved') {
            // Decided `@` from a log that hadn't caught up: something outside
            // moved the working copy (onto the other copy of a divergent
            // change, say). Nothing was written; reload the log so the next
            // Save sees where `@` is and resolves the item in place.
            refused('Save again to resolve it in its own revision.')
            await deps.reload().catch(() => {})
            return false
          } else {
            deps.onError(moved ? new Error(`${msg}.${moved}`) : outcome.error)
            return false
          }
          // Refused: the list shows what was read before the outside change
          // (a file resolved outside, a commit rewritten), so reload it — the
          // conflict as it is now is one click away. The panel stays put, as
          // after a save, so the user's result isn't lost. A failed reload
          // keeps the old list and the message above.
          await refreshQueue(gen).catch(() => {})
          return false
        }
        if (g !== gen) return false  // superseded — not an error (@ move reported above)
        resolved = new Set([...resolved, `${cur.commitId}:${cur.path}`])
        // issue #24: the resolve REWROTE cur's commit (and possibly auto-
        // resolved descendants). The queue still holds pre-rewrite commit_ids;
        // selectFile would read the pre-rewrite tree. Refetch so it gets the new id.
        // `current` is NOT remapped — it keeps the pre-rewrite id so the
        // {#key} block (and the user's just-saved result panel) stay put;
        // remapping would re-key against `sides` still loaded from C0.
        // Clicking the next queue item runs a fresh selectFile.
        await refreshQueue(g)
        await deps.reload()
        return true
      } catch (e) {
        // refreshQueue/reload failure (resolveConflictFile itself never throws).
        // Resolution already landed; surfacing the error nudges a re-enter.
        if (g === gen) deps.onError(e)
        return false
      } finally {
        if (g === gen) busy = false
      }
    })
    // withMutation returns undefined when blocked by an in-flight mutation.
    return result ?? false
  }

  return {
    get queue() { return queue },
    get queueLoading() { return queueLoading },
    get current() { return current },
    get sides() { return sides },
    get busy() { return busy },
    get resolved() { return resolved },
    enter,
    selectFile,
    save,
  }
}
