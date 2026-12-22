import type { LogEntry } from './api'

/** What names a revision across refetches of a file's history. */
export interface RevisionRef { commit_id: string; change_id: string }

/** Index of the revision in a newly loaded list: the same commit, else the
 *  change's current version (it was rewritten since), else -1. A divergent
 *  change has several versions, and nothing says which this one became: -1. */
export function findRevision(list: readonly LogEntry[], ref: RevisionRef | null | undefined): number {
  if (!ref) return -1
  const same = list.findIndex(r => r.commit.commit_id === ref.commit_id)
  if (same >= 0) return same
  const versions = list.flatMap((r, i) => r.commit.change_id === ref.change_id ? [i] : [])
  return versions.length === 1 ? versions[0] : -1
}
