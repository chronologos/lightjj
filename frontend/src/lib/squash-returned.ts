// A deletion that a squash drops. jj applies each source's changes to the
// destination, and where the destination hasn't got a file, "delete it" changes
// nothing there. The source is gone, so if the file came from a revision that
// didn't move (a merge's other parent, or one the squash jumped over), it is
// back in everything above, and jj reports neither a conflict nor a warning
// (jj 0.40 through 0.48). It is what was asked of jj, so the squash isn't
// refused; App says what happened, and undo reverts it.
//
// The same goes for an edit that restored a file to what the destination has,
// and for an addition of a file that the destination has and a revision in
// between deletes: nothing changes in the destination, and above, the file is
// as that revision left it (gone, in the second case). Neither is looked for:
// every squash past a revision would cost a question, where this one costs none
// unless it moves a deletion.
//
// jj's own warning about the same deletions is the other half of this file:
// withoutMovedDeletions.
import { effectiveId, type FileChange, type LogEntry, type MutationResult } from './api'
import { fileChangesOf, parseDiffContent } from './diff-parser'

type Commit = LogEntry['commit']

/** Paths asked about: they go in one URL and one jj command line. */
const MAX_PATHS = 50

export interface ReturnCheck {
  /** Paths the squash was to delete: the first MAX_PATHS. */
  deleted: string[]
  /** There were more. */
  cut: boolean
  /** The destination before the squash. */
  into: Commit
  /** A revision on a source, as it was; undefined = nothing was on one, and the
   *  working copy was a source: jj leaves a new one in its place. */
  above?: Commit
  /** The commit_id to compare it with: its own, or the working copy's. */
  before: string
  /** That revision has the destination below it, as far as the log shows. */
  onDest: boolean
}

/** The paths a squash of `files` takes away: deleted, or renamed from. */
const goneFrom = (files: readonly FileChange[]) =>
  new Set(files.flatMap(f => [...(f.type === 'D' ? [f.path] : []), ...(f.renamed_from ?? [])]))

/** What to ask once the squash is done; undefined when no file can come back,
 *  as in every squash into the only parent. `log` is the log before it, `moved`
 *  the paths it takes, of `files` (withRenameSources). */
export function planReturnCheck(
  log: readonly LogEntry[], sources: readonly string[], into: Commit, moved: readonly string[], files: readonly FileChange[],
): ReturnCheck | undefined {
  const gone = goneFrom(files)
  const deleted = moved.filter(p => gone.has(p))
  if (deleted.length === 0) return
  const from = log.map(r => r.commit).filter(c => sources.includes(effectiveId(c)))
  const ids = new Set(from.map(c => c.commit_id))
  // With nothing under the sources but each other and the destination, what is
  // above them afterwards sits on the destination alone.
  if (from.every(c => (c.parent_ids ?? []).every(p => ids.has(p) || p === into.commit_id))) return
  const above = log.find(r => !ids.has(r.commit.commit_id) && r.commit.parent_ids?.some(p => ids.has(p)))?.commit
  const before = above ?? from.find(c => c.is_working_copy)
  return before && {
    deleted: deleted.slice(0, MAX_PATHS), cut: deleted.length > MAX_PATHS,
    into, above, before: before.commit_id, onDest: isBelow(log, into.commit_id, before),
  }
}

/** Whether `id` is an ancestor of `of`, through revisions the log shows. */
function isBelow(log: readonly LogEntry[], id: string, of: Commit): boolean {
  const parents = new Map(log.map(r => [r.commit.commit_id, r.commit.parent_ids ?? []]))
  const reached = new Set(of.parent_ids)
  for (const p of reached) for (const pp of parents.get(p) ?? []) reached.add(pp) // a Set visits what is added
  return reached.has(id)
}

/** The revision above and the destination in the log after the squash, if it
 *  shows both. */
export function afterSquash(check: ReturnCheck, log: readonly LogEntry[]): { above: Commit; dest: Commit } | undefined {
  const find = (id: string) => log.find(r => effectiveId(r.commit) === id)?.commit
  const above = check.above ? find(effectiveId(check.above)) : log.find(r => r.commit.is_working_copy)?.commit
  const dest = find(effectiveId(check.into))
  return above && dest && { above, dest }
}

export interface Returned {
  files: string[]
  /** The destination had none of them, so there was nothing to delete there.
   *  Otherwise it had some, and a revision between adds them again. */
  absent: boolean
}

/** The files that are back: in `above` now and not before, and not in the
 *  destination. When it has one, another source brought it there (one branch
 *  deletes it, another adds it), or an edit that moved along put a conflict in
 *  it. A file that the destination had is back only with the destination below:
 *  its deletion went there, and a revision that stayed adds it again on the way
 *  up. Above another branch it is there because the deletion left, which is
 *  what moving it means. */
export async function returnedFiles(
  client: { diffRange(from: string, to: string, files: string[]): Promise<{ diff: string }> }, check: ReturnCheck,
  { above, dest }: { above: Commit; dest: Commit },
): Promise<Returned> {
  // A conflict there says it already, and can be the file.
  if (above.conflicted) return { files: [], absent: false }
  const newSince = async (from: string, files: string[]) => {
    const { diff } = await client.diffRange(from, above.commit_id, files)
    return fileChangesOf(parseDiffContent(diff), []).filter(f => f.type !== 'M' && f.type !== 'D').map(f => f.path)
  }
  const appeared = await newSince(check.before, check.deleted)
  if (appeared.length === 0) return { files: [], absent: false } // as a rule
  const [notInDest, neverInDest] = await Promise.all([dest.commit_id, check.into.commit_id].map(id => newSince(id, appeared)))
  const absent = notInDest.filter(p => neverInDest.includes(p))
  const files = check.onDest ? notInDest : absent
  return { files, absent: files.length === absent.length }
}

const UNMATCHED = 'Warning: No matching entries for paths: '

/** A squash's result without jj's "No matching entries for paths" where that is
 *  about deletions it moved. jj looks for each path in what it takes from the
 *  sources, and a file that a source deletes (or renames away) isn't in there,
 *  so jj names it although the deletion moves (0.40 through 0.48). It names a
 *  path that no source has or touches just the same; the list tells the two
 *  apart, since a row in it is a change that a source makes. So the line goes
 *  only when each name in it is a path sent (`sent`) that `files` shows as gone,
 *  and stays when any isn't, or can't be read back (a name holding ", " or a
 *  newline). `files` must be the list of the very commits squashed: App binds
 *  them (`expect`). jj shows paths relative to where it runs: `repo/p` over SSH,
 *  backslashes on Windows. */
export function withoutMovedDeletions(result: MutationResult, sent: readonly string[], files: readonly FileChange[]): MutationResult {
  const lines = result.warnings?.split('\n') ?? []
  const at = lines.findIndex(l => l.startsWith(UNMATCHED))
  if (at < 0) return result
  const gone = goneFrom(files)
  const slashed = (p: string) => p.replaceAll('\\', '/')
  const longestFirst = [...sent].sort((a, b) => b.length - a.length)
  const moved = slashed(lines[at].slice(UNMATCHED.length)).split(', ').every(name => {
    const path = longestFirst.find(p => name === slashed(p) || name.endsWith('/' + slashed(p)))
    return path !== undefined && gone.has(path)
  })
  if (!moved) return result
  lines.splice(at, 1)
  if (lines.some(l => l.startsWith('Warning:'))) return { ...result, warnings: lines.join('\n') }
  return { ...result, warnings: undefined, output: [...lines, result.output].filter(Boolean).join('\n') }
}
