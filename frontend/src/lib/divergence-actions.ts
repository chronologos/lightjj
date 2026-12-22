// Execution side of divergence resolution. Execution member of the family:
//   divergence.ts         — classify() + buildKeepPlan() + computeRefinedKind()  (plan/analyze, pure)
//   divergence-strategy.ts— recommend()                   (recommend, pure)
//   divergence-actions.ts — executeKeepPlan() etc         (execute, api.*)
//
// These are the inner bodies that App.svelte's runDivergenceResolution wraps.
// Zero App-state reads — just api calls and the plan they operate on. The
// wrapper stays in App (it owns withMutation/setMessage/loadLog closures).
import { api as sharedApi, commitsExpect, type MutationResult } from './api'
import { bindTab } from './tab-scope'
import { ANSWER_CUT, apiErrorCode } from './api-error'
import { keepSteps, type KeepPlan, type KeepStep } from './divergence'

export interface DivergenceActionResult {
  text: string
  /** undefined for a step whose answer was cut short (operationAnswer): the
   *  server answers 200 only once the step has run. */
  results: (MutationResult | undefined)[]
}

// Keep (Strategy 1): abandon the losing columns, rebase their descendants
// onto the keeper. buildKeepPlan() computed what goes where, keepSteps() the
// commands; this runs them.
//
// ORDER is load-bearing:
//   1. Rebase — moves descendants to the keeper first: the confirmed non-empty
//      ones, and the empty ones something hangs on.
//      If abandon ran first, jj would auto-rebase D onto the loser-stack's
//      parent (trunk); our explicit rebase would then hit a twice-rebased
//      tree. -s (not -r) so D's descendants follow.
//   2. Abandon — losing columns + empty descendants nothing hangs on. Stale stack now has
//      no children pinning it visible.
//   3. Bookmarks — per-change_id repoint, not stack tip.
// Serial throughout: concurrent jj mutations → divergent op history.
//
// Accumulate warnings from each step — divergence rebase is MORE likely
// than average to conflict (moving commits between stacks).
//
// Bound to what the panel showed (keepSteps): the first step checks every
// commit the plan was built from, so a group rewritten outside lightjj since
// the panel loaded is refused (409 revision_changed) before anything runs;
// each later step checks the commits it names that lightjj hasn't rewritten
// itself. A step that fails after others went through throws KeepStopped,
// which says what was done: the panel's plan no longer matches the repo, so
// it can't simply be retried. So does a step whose answer never came: it may
// have run, and going on would need to know. (One whose answer began, but was cut
// short, did run: the Keep goes on, and says so at the end.)
export async function executeKeepPlan(plan: KeepPlan): Promise<DivergenceActionResult> {
  const api = bindTab(sharedApi) // rebase → abandon → repoint must all hit one repo
  const steps = keepSteps(plan) // throws, before anything runs, on a shape it can't name safely
  const results: DivergenceActionResult['results'] = []
  for (let i = 0; i < steps.length; i++) {
    const step = steps[i]
    const expect = commitsExpect(step.bound)
    try {
      results.push(await (
        step.kind === 'rebase' ? api.rebase(step.sources, step.dests, '-s', '-d', { expect })
        : step.kind === 'abandon' ? api.abandon(step.revisions, false, expect)
        : api.bookmarkSet(step.target, step.name, expect)))
    } catch (e) {
      const unanswered = apiErrorCode(e) === ANSWER_CUT
      if (i === 0 && !(unanswered && steps.length > 1)) throw e
      const done = steps.slice(0, i), left = steps.slice(unanswered ? i + 1 : i)
      const abandoned = done.some(s => s.kind === 'abandon')
      const bookmarks = (of: KeepStep[]) => of.flatMap(s => s.kind === 'bookmark' ? [{ name: s.name, at: s.leftOn }] : [])
      throw new KeepStopped(
        done.map(s => stepLabel(s).done), left.map(s => stepLabel(s).todo), results, e,
        abandoned ? bookmarks(left) : [],
        abandoned,
        unanswered ? { step: stepLabel(step).todo, bookmarks: bookmarks(step.kind === 'abandon' ? left : [step]).map(b => b.name) } : undefined,
      )
    }
  }
  const parts = [`kept ${plan.keeperCommitId.slice(0, 8)}`]
  if (plan.rebaseSources.length > 0) parts.push(`rebased ${plan.rebaseSources.length}`)
  if (plan.abandonCommitIds.length > 1) parts.push(`abandoned ${plan.abandonCommitIds.length}`)
  return { text: `Resolved divergence — ${parts.join(', ')}`, results }
}

const plural = (n: number, one: string) => `${n} ${one}${n === 1 ? '' : 's'}`

function stepLabel(s: KeepStep): { done: string; todo: string } {
  switch (s.kind) {
    case 'rebase': {
      const what = `${plural(s.sources.length, 'descendant')} onto the kept version`
      return { done: `rebased ${what}`, todo: `rebase ${what}` }
    }
    case 'abandon': {
      const what = plural(s.revisions.length, 'commit')
      return { done: `abandoned ${what}`, todo: `abandon ${what}` }
    }
    case 'bookmark':
      return { done: `moved bookmark ${s.name}`, todo: `move bookmark ${s.name}` }
  }
}

/** Whether a Keep was refused because the repo changed outside lightjj since
 *  the panel loaded or while the plan ran: a commit id it binds was rewritten
 *  (409 revision_changed), or a change id it names, for a commit its own
 *  earlier step rewrote, became divergent or went away (409 not_one_revision:
 *  every id a Keep sends is one lightjj read or rewrote, so here it means a
 *  change outside, not a mistyped id). */
export function changedOutside(e: unknown): boolean {
  const code = apiErrorCode(e)
  return code === 'revision_changed' || code === 'not_one_revision'
}

/** A Keep that failed after some of its steps went through. `done` and `left`
 *  are the steps as the user reads them; `failure` is what stopped it (a 409
 *  revision_changed when a commit the step names moved while the plan ran).
 *  Once the abandon has run (`abandoned`) the dropped copies are gone, and a
 *  bookmark whose step didn't run sits where the abandon left it (`stranded`):
 *  the dropped copy's parent, trunk for a stack's root — a push from there
 *  would move the remote branch back. `unknown`: the step whose answer never
 *  came, in neither list, with the bookmarks whose place depends on it. */
export class KeepStopped extends Error {
  constructor(
    readonly done: string[],
    readonly left: string[],
    readonly results: DivergenceActionResult['results'],
    readonly failure: unknown,
    readonly stranded: { name: string; at: string[] }[] = [],
    readonly abandoned = false,
    readonly unknown?: { step: string; bookmarks: string[] },
  ) {
    super(`Keep stopped partway: ${[
      ...(done.length > 0 ? [done.join(', ')] : []),
      ...(unknown ? [`may or may not be done: ${unknown.step}`] : []),
      ...(left.length > 0 ? [`not done: ${left.join(', ')}`] : []),
    ].join('; ')}.`)
    this.name = 'KeepStopped'
  }
}

/** What the user reads when a Keep stops: what was done and wasn't, `why`,
 *  where each bookmark it didn't move sits, and — while the divergence is
 *  still there (the abandon didn't run) — to open it again. */
export function keepStoppedText(e: KeepStopped, why: string): string {
  const parts = [e.message, why]
  for (const { name, at } of e.stranded) {
    const ids = at.map(id => id.slice(0, 8))
    parts.push(ids.length === 1
      ? `Bookmark ${name} is on ${ids[0]}, where the abandon left it, not on the kept version: set it before you push.`
      : `Bookmark ${name} is conflicted, on ${ids.join(' and ')}, where the abandon left it: set it before you push.`)
  }
  for (const name of e.unknown?.bookmarks ?? []) parts.push(`Check where bookmark ${name} is before you push.`)
  if (!e.abandoned) parts.push(e.unknown ? 'If the divergence is still there, open it again to see it as it is now.' : 'Open the divergence again to see it as it is now.')
  return parts.join(' ')
}

// Split-identity (Strategy 2): reroll one commit's change_id. Single-command
// resolution — no abandons, no bookmark repoint. The re-id'd commit's
// descendants auto-rebase (metaedit is a rewrite).
//
// Like squashDivergent and abandonMutable below, bound to the commit(s) the
// panel showed: refused if rewritten since.
export async function splitIdentity(commitId: string): Promise<DivergenceActionResult> {
  const result = await sharedApi.metaeditChangeId(commitId, commitsExpect([commitId]))
  return {
    text: `Split identity — ${commitId.slice(0, 8)} now has a new change_id`,
    results: [result],
  }
}

// Squash (Strategy 3): fold one version's content into the other. jj handles
// the conflict markers if trees clash; the user resolves those in the normal
// diff/merge flow. from-side is left emptied → abandoned automatically
// (not --keep-emptied).
export async function squashDivergent(from: string, into: string): Promise<DivergenceActionResult> {
  const result = await sharedApi.squash([from], into, { expect: commitsExpect([from, into]) })
  return {
    text: `Squashed ${from.slice(0, 8)} → ${into.slice(0, 8)}`,
    results: [result],
  }
}

// Immutable-sibling "accept trunk" — abandon the mutable copy.
// --retain-bookmarks (baked into jj.Abandon) moves any bookmarks to parent.
export async function abandonMutable(commitId: string): Promise<DivergenceActionResult> {
  const result = await sharedApi.abandon([commitId], false, commitsExpect([commitId]))
  return {
    text: `Abandoned mutable ${commitId.slice(0, 8)} — accepting trunk's version`,
    results: [result],
  }
}
