// The units a settings save is made of. Most config keys hold one value, saved
// whole. Two hold many separate choices: remoteVisibility, one per repo and
// remote, and hiddenCommentAuthors, one per author. Instances sharing one
// config.json each know only the choices it had when their page loaded, so
// saving such a key whole erased what the others had chosen since. Each choice
// is its own slot instead: changed, saved, refused and reset by itself.
//
// A slot's name is the config key, or the JSON path of a choice below it
// (`["remoteVisibility","/repo","origin"]`). An absent choice has no slot.

import type { RemoteVisibilityByRepo } from './api'

export type Slots = Map<string, unknown>

/** The two keys made of choices, as they are with none. */
const noChoices = () => ({ remoteVisibility: {} as RemoteVisibilityByRepo, hiddenCommentAuthors: [] as string[] })

export const hasChoices = (key: string): boolean => key in noChoices()

const isObject = (v: unknown): v is Record<string, unknown> =>
  typeof v === 'object' && v !== null && !Array.isArray(v)

/** The slots of a config: the page's own, or what a file holds (a partial one,
 *  edited by hand). An absent key has none, nor has a choice of the wrong shape. */
export function toSlots(config: object): Slots {
  const { remoteVisibility, hiddenCommentAuthors, ...single } = config as Record<string, unknown>
  const slots: Slots = new Map(Object.entries(single).filter(([, v]) => v !== undefined))
  if (isObject(remoteVisibility)) {
    for (const [repo, remotes] of Object.entries(remoteVisibility)) {
      if (!isObject(remotes)) continue
      for (const [remote, entry] of Object.entries(remotes)) {
        if (isObject(entry)) slots.set(JSON.stringify(['remoteVisibility', repo, remote]), entry)
      }
    }
  }
  if (Array.isArray(hiddenCommentAuthors)) {
    for (const author of hiddenCommentAuthors) {
      if (typeof author === 'string') slots.set(JSON.stringify(['hiddenCommentAuthors', author]), true)
    }
  }
  return slots
}

const pathOf = (slot: string): string[] => slot.startsWith('[') ? JSON.parse(slot) as string[] : [slot]

/** The config key a slot belongs to. */
export const keyOf = (slot: string): string => pathOf(slot)[0]

/** The config those slots make up. The keys made of choices are always in it. */
export function fromSlots(slots: Slots): Record<string, unknown> {
  const choices = noChoices()
  const out: Record<string, unknown> = { ...choices }
  for (const [slot, value] of slots) {
    const [key, name, remote] = pathOf(slot)
    if (key === 'remoteVisibility') (choices.remoteVisibility[name] ??= {})[remote] = value as RemoteVisibilityByRepo[string][string]
    else if (key === 'hiddenCommentAuthors') choices.hiddenCommentAuthors.push(name)
    else out[key] = value
  }
  return out
}

/** What POST /api/config gets for these changed slots: a choice at its path,
 *  null for one that is gone. The server's half is mergeChoices (config_jsonc.go). */
export function saveBody(changed: Iterable<string>, slots: Slots): Record<string, unknown> {
  const body: Record<string, unknown> = {}
  for (const slot of changed) {
    const path = pathOf(slot)
    let at = body
    for (const step of path.slice(0, -1)) at = (at[step] ??= {}) as Record<string, unknown>
    at[path.at(-1)!] = slots.get(slot) ?? null
  }
  return body
}
