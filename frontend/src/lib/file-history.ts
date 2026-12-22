import type { LogEntry } from './api'

/** What names a revision across refetches of a file's history. */
export interface RevisionRef { commit_id: string; change_id: string }

/** Index of the revision in a newly loaded list: the same commit, else the
 *  change's current version (it was rewritten since), else -1. */
export function findRevision(list: readonly LogEntry[], ref: RevisionRef | null | undefined): number {
  if (!ref) return -1
  const same = list.findIndex(r => r.commit.commit_id === ref.commit_id)
  return same >= 0 ? same : list.findIndex(r => r.commit.change_id === ref.change_id)
}
