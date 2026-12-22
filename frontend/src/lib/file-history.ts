import type { LogEntry } from './api'

/** What names a revision across refetches of a file's history. */
export interface RevisionRef { commit_id: string; change_id: string; divergent?: boolean }

/** Index of the revision in a newly loaded list: the same commit, else the
 *  change's current version (it was rewritten since), else -1. A divergent
 *  change, then or now, has several versions and nothing says which one this
 *  became: -1. The list can't show that by itself, since a copy that doesn't
 *  touch the file has no row, so it goes by the `divergent` flags. */
export function findRevision(list: readonly LogEntry[], ref: RevisionRef | null | undefined): number {
  if (!ref) return -1
  const same = list.findIndex(r => r.commit.commit_id === ref.commit_id)
  if (same >= 0 || ref.divergent) return same
  return list.findIndex(r => r.commit.change_id === ref.change_id && !r.commit.divergent)
}
