// A deletion that a squash drops. jj applies each source's changes to the
// destination, and where the destination hasn't got a file, "delete it" changes
// nothing there. The source is gone, so if the file came from a revision that
// didn't move (a merge's other parent, or one the squash jumped over), it is
// back in everything above, and jj reports neither a conflict nor a warning
// (jj 0.40 through 0.48). It is what was asked of jj, so the squash isn't
// refused; App says what happened, and undo reverts it.
//
// The same goes for an edit that restored a file to what the destination has.
// That isn't looked for: every squash past a revision would cost a question,
// where this one costs none unless it moves a deletion.
import { effectiveId, type FileChange, type LogEntry } from './api'
import { fileChangesOf, parseDiffContent } from './diff-parser'

type Commit = LogEntry['commit']

/** Paths asked about: they go in one URL and one jj command line. */
const MAX_PATHS = 50

export interface ReturnCheck {
  /** Paths the squash was to delete. */
  deleted: string[]
  /** The destination's commit_id before the squash. */
  into: string
  /** A revision on a source, as it was; undefined = nothing was on one, and the
   *  working copy was a source: jj leaves a new one in its place. */
  above?: Commit
  /** The commit_id to compare it with: its own, or the working copy's. */
  before: string
}

/** What to ask once the squash is done; undefined when no file can come back,
 *  as in every squash into the only parent. `log` is the log before it, `moved`
 *  the paths it takes, of `files` (withRenameSources). */
export function planReturnCheck(
  log: readonly LogEntry[], sources: readonly string[], into: Commit, moved: readonly string[], files: readonly FileChange[],
): ReturnCheck | undefined {
  const gone = new Set(files.flatMap(f => [...(f.type === 'D' ? [f.path] : []), ...(f.renamed_from ?? [])]))
  const deleted = moved.filter(p => gone.has(p)).slice(0, MAX_PATHS)
  if (deleted.length === 0) return
  const from = log.map(r => r.commit).filter(c => sources.includes(effectiveId(c)))
  const ids = new Set(from.map(c => c.commit_id))
  // With nothing under the sources but each other and the destination, what is
  // above them afterwards sits on the destination alone.
  if (from.every(c => (c.parent_ids ?? []).every(p => ids.has(p) || p === into.commit_id))) return
  const above = log.find(r => !ids.has(r.commit.commit_id) && r.commit.parent_ids?.some(p => ids.has(p)))?.commit
  const before = above ?? from.find(c => c.is_working_copy)
  return before && { deleted, into: into.commit_id, above, before: before.commit_id }
}

/** The revision to look at in the log after the squash, if it shows it. */
export function revisionAbove(check: ReturnCheck, log: readonly LogEntry[]): Commit | undefined {
  const id = check.above && effectiveId(check.above)
  return log.find(r => id === undefined ? r.commit.is_working_copy : effectiveId(r.commit) === id)?.commit
}

/** The files that are back: new in `above`, though the destination never had
 *  them. One the destination had isn't: its deletion went there, and is missing
 *  above only when that is another branch, which is what moving it means. */
export async function returnedFiles(
  client: { diffRange(from: string, to: string, files: string[]): Promise<{ diff: string }> }, check: ReturnCheck, above: Commit,
): Promise<string[]> {
  // A conflict there says it already, and can be the file: when an edit to it
  // moved along with its deletion, the destination has a conflict in it now.
  if (above.conflicted) return []
  let files = check.deleted
  for (const from of [check.before, check.into]) {
    if (files.length === 0) break // usually after the first
    const { diff } = await client.diffRange(from, above.commit_id, files)
    files = fileChangesOf(parseDiffContent(diff), []).filter(f => f.type !== 'M' && f.type !== 'D').map(f => f.path)
  }
  return files
}
