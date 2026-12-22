// The alias runs this page is waiting for. An alias can wait for good (a
// prompt, an editor its script opens), so whichever tab started it must be able
// to cancel it, also after a switch to another tab and back: the switch mounts a
// new App, while the old one's request goes on. So they are kept here, by tab.

export interface AliasRun {
  /** The tab it runs in (tab-scope's active base when it started). */
  readonly base: string
  /** The server's id for it: null until it has started, when nothing can cancel it yet. */
  id: string | null
  /** The status bar's text: the last line it printed. */
  status: string
  /** Cancel was pressed and it hasn't ended yet. */
  cancelling: boolean
}

const runs: AliasRun[] = $state([])

/** Lists a run for as long as run's promise is pending. */
export async function trackAliasRun<T>(base: string, name: string, run: (r: AliasRun) => Promise<T>): Promise<T> {
  runs.push({ base, id: null, status: `Running alias: ${name}…`, cancelling: false })
  const r = runs[runs.length - 1] // the reactive one
  try {
    return await run(r)
  } finally {
    runs.splice(runs.indexOf(r), 1)
  }
}

/** The latest run in the tab, if any. */
export const aliasRunIn = (base: string): AliasRun | undefined => runs.findLast(r => r.base === base)
