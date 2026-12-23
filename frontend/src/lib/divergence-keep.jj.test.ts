// The divergence panel's Keep on real jj. Each scenario builds a shape in a
// fresh repo, starts a lightjj server on it, and runs the real planner through
// the real api client, as the panel and App do: classify → buildKeepPlan →
// the confirm's answer, which plans again → executeKeepPlan. Then it checks
// what jj did. The unit tests (divergence.test.ts, divergence-actions.test.ts)
// pin the plan's requests; only real jj says where its rebase and abandon put
// commits, bookmarks and working copies, and a hand-run harness that did this
// found real bugs in three reviews running (#146, #149, #151).
//
// Every scenario checks the same things (checkKeep, below), whatever its shape:
//   - the plan abandons only what it may, judged from the repo: the copies it
//     doesn't keep, an empty descendant nothing hangs on, and with "Abandon
//     anyway" exactly the descendants the confirm listed;
//   - nothing else is lost: each other change is still there, once, with its
//     own diff, on the changes it sat on (a dropped copy's is the kept one's),
//     and its tree has every file it had (but those of what "Abandon anyway"
//     abandoned); the work "Abandon anyway" carries off sits where the confirm
//     says (carriedOff);
//   - nothing comes back: no abandoned commit is visible, and no change is
//     divergent that wasn't, other than the group a Keep stopped before its
//     abandon left; no change is conflicted that wasn't (the file-name checks
//     above would pass a rebase that conflicted);
//   - bookmarks and working copies stay on their change (a dropped copy's on
//     the kept one; one on a descendant the plan abandons on the kept version
//     that descendant sat on, as the confirm says); a Keep stops only at the
//     step after an outside rewrite,
//     refused as rewritten, and once its abandon ran it leaves each bookmark
//     it didn't move where it says (KeepStopped.stranded);
//   - a Keep refused before it ran changed nothing.
// A scenario also checks, before the Keep, that the repo has the shape it
// describes: jj can quietly build another (a plain rebase abandons a copy that
// is already in its destination; those use --keep-divergent).
//
// Skipped unless LIGHTJJ_BIN names a lightjj binary (any build, the API is all
// it uses), with `jj` on PATH the version under test. CI runs it in test.yml's
// go job, on the oldest and newest jj it supports. By hand:
//   go build -o /tmp/lightjj ./cmd/lightjj
//   cd frontend && LIGHTJJ_BIN=/tmp/lightjj pnpm exec vitest run src/lib/divergence-keep.jj.test.ts
import { describe, test, expect, afterAll } from 'vitest'
// @ts-ignore — @types/node not installed (see bundle.test.ts); vitest runs in Node
import { execFile, execFileSync, spawn } from 'node:child_process'
// @ts-ignore
import { mkdtempSync, mkdirSync, realpathSync, rmSync, writeFileSync } from 'node:fs'
// @ts-ignore
import { tmpdir } from 'node:os'
// @ts-ignore
import { join } from 'node:path'
import { api } from './api'
import { bindTab, setActiveBase } from './tab-scope'
import { classify, buildKeepPlan, bookmarksOffAbandoned, carriedOff, comparedFiles, compareCopies, computeRefinedKind, type KeepPlan, type RefinedKind, type NonEmptyDescendantsChoice } from './divergence'
import { executeKeepPlan, KeepStopped, changedOutside } from './divergence-actions'
import { apiErrorCode } from './api-error'
import { parseDiffContent } from './diff-parser'

declare const process: { env: Record<string, string | undefined> }
const BIN = process.env.LIGHTJJ_BIN
const JJ_ENV = { ...process.env, JJ_CONFIG: '', NO_COLOR: '1', JJ_USER: 'Test User', JJ_EMAIL: 'test@test' }
const JJ_VERSION = BIN ? execFileSync('jj', ['--version'], { env: JJ_ENV }).toString().trim() : ''
const ROOT = '0'.repeat(40)

// ---- Building shapes ----

const desc = (d: string) => `description(exact:${JSON.stringify(d + '\n')})`
const pin = (id: string) => `exactly(commit_id(${id}), 1)`

class Repo {
  /** Commit ids the build names (X1, X2, …), as they were when it named them. */
  readonly v: Record<string, string> = {}
  /** An outside rewrite to run after the Keep's nth request (hook, below). */
  hook?: { after: number; run: () => Promise<unknown> }
  constructor(readonly dir: string) {}

  jj(...args: string[]): Promise<string> { return this.jjIn(this.dir, ...args) }
  jjIn(dir: string, ...args: string[]): Promise<string> {
    return new Promise((resolve, reject) => execFile('jj', args, { cwd: dir, env: JJ_ENV, maxBuffer: 16 << 20 },
      (err: Error | null, stdout: string, stderr: string) => err ? reject(new Error(`jj ${args.join(' ')}: ${stderr || err.message}`)) : resolve(stdout)))
  }
  async ids(revset: string): Promise<string[]> {
    return (await this.jj('log', '--no-graph', '--ignore-working-copy', '-r', revset, '-T', 'commit_id ++ "\\n"')).split('\n').filter(Boolean)
  }
  /** The one commit revset names; throws if it names none or several. */
  async one(revset: string): Promise<string> {
    const ids = await this.ids(revset)
    if (ids.length !== 1) throw new Error(`${revset} names ${ids.length} commits, not one`)
    return ids[0]
  }
  /** Writes a file in the working copy, without snapshotting it. */
  put(file: string, content: string) { writeFileSync(join(this.dir, file), content) }
  async op() { return (await this.jj('op', 'log', '--no-graph', '--limit', '1', '-T', 'id.short()')).trim() }
  /** A commit on parents (ids) described d; with file, it adds that file. */
  async commit(d: string, file: string, ...parents: string[]): Promise<string> {
    await this.jj('new', ...parents.map(pin), '-m', d)
    if (file) {
      this.put(file, d + '\n')
      await this.jj('log', '-r', '@', '--no-graph', '-T', '""') // snapshot
    }
    return this.one('@')
  }
  async bookmark(name: string, id: string) { await this.jj('bookmark', 'create', '-r', pin(id), name) }
  /** Asserts the build made what it meant: revset is one commit, on parents. */
  async on(revset: string, ...parents: string[]) {
    const id = await this.one(revset)
    const got = (await this.jj('log', '--no-graph', '--ignore-working-copy', '-r', pin(id), '-T', 'parents.map(|p| p.commit_id()).join(" ")')).trim()
    expect(got.split(' ').filter(Boolean), `${revset}'s parents`).toEqual(parents)
    return id
  }
}

/** Makes the commit revset names divergent: one copy per name, each described
 *  so, at the same operation (the second and later through --at-op, merged by
 *  the next command). What sits on it gets one copy on each. The empty commits
 *  left over (the working copy's, and "tmp") are abandoned. */
async function diverge(r: Repo, revset: string, names: string[]) {
  const op = await r.op()
  await r.jj('describe', '-r', revset, '-m', names[0])
  for (const n of names.slice(1)) {
    await r.jj('describe', '-r', revset, '-m', n, '--at-op', op)
    await r.jj('status')
  }
  await r.jj('abandon', 'mutable() & (description(exact:"") | description(exact:"tmp\\n")) & empty()')
  const copies = await Promise.all(names.map(n => r.one(desc(n))))
  const changes = await r.jj('log', '--no-graph', '--ignore-working-copy', '-r', copies.map(pin).join('|'), '-T', 'change_id.short() ++ if(divergent, "", " not divergent") ++ "\\n"')
  expect(new Set(changes.split('\n').filter(Boolean)).size, `${names.join(', ')} are copies of one divergent change`).toBe(1)
  expect(changes).not.toContain('not divergent')
  return copies
}

async function trunk(r: Repo) {
  await r.jj('git', 'init', '--colocate')
  r.put('t.txt', 'trunk\n')
  await r.jj('commit', '-m', 'trunk')
  r.v.T = await r.one(desc('trunk'))
}
/** A stack of commits (x → y …, each adding <name>.txt) on base, root in a new
 *  repo, made divergent at its root: "x one" (kept unless said) and "x two",
 *  each with a copy of the rest of the stack: X1, X2, Y1, Y2, … */
async function stack(r: Repo, chain: string[], base?: string) {
  if (base === undefined) await r.jj('git', 'init', '--colocate')
  await r.jj('new', pin(base ?? ROOT), '-m', chain[0])
  for (const [i, c] of chain.entries()) {
    if (i > 0) await r.jj('new', '-m', c)
    r.put(`${c}.txt`, c + '\n')
  }
  await r.jj('new', '-m', 'tmp')
  const copies = await diverge(r, desc(chain[0]), [`${chain[0]} one`, `${chain[0]} two`])
  for (const [i, c] of chain.entries()) {
    for (const n of [1, 2]) {
      r.v[c.toUpperCase() + n] = i === 0 ? copies[n - 1]
        : await r.one(`children(${pin(r.v[chain[i - 1].toUpperCase() + n])}) & ${desc(c)}`)
    }
  }
}
const initXY = (r: Repo) => stack(r, ['x', 'y'])
async function trunkXY(r: Repo) { await trunk(r); await stack(r, ['x', 'y'], r.v.T) }
/** A single divergent x on parents, root in a new repo: one copy per name
 *  ("x one", "x two" unless said), X1, X2, … */
async function x(r: Repo, parents: string[] = [], names = ['x one', 'x two']) {
  if (parents.length === 0) await r.jj('git', 'init', '--colocate')
  await r.jj('new', ...(parents.length ? parents : [ROOT]).map(pin), '-m', 'x')
  r.put('x.txt', 'x\n')
  await r.jj('new', '-m', 'tmp')
  ;(await diverge(r, desc('x'), names)).forEach((id, i) => { r.v['X' + (i + 1)] = id })
}
/** Three copies of x on root, "x three" on an empty E on "x two". */
async function underLoser(r: Repo) {
  await x(r, [], ['x one', 'x two', 'x three'])
  r.v.E = await r.commit('E', '', r.v.X2)
  // Without --keep-divergent jj abandons x three as already in the destination.
  await r.jj('rebase', '--keep-divergent', '-r', pin(r.v.X3), '-d', pin(r.v.E))
  await r.on(desc('x three'), r.v.E)
}
/** Outside rewrite after the Keep's nth request, as a terminal would make it. */
function hook(r: Repo, after: number, ...args: string[]) { r.hook = { after, run: () => r.jj(...args) } }

// ---- Scenarios ----

interface Scenario {
  name: string
  build: (r: Repo) => Promise<unknown>
  /** Runs after the build has moved @ to a new commit on root ("elsewhere"). */
  then?: (r: Repo) => Promise<unknown>
  /** The kept copy's description. */
  keep?: string
  /** The confirm's answer, when the plan has non-empty descendants ("Rebase
   *  onto keeper" unless said). Given, the plan must have them. */
  confirm?: Exclude<NonEmptyDescendantsChoice, 'ask'>
  /** The workspace lightjj runs in, when not the default one. */
  serveFrom?: (r: Repo) => string
  /** The outside rewrite makes this description's change divergent. */
  hookDiverges?: string
  outcome: 'resolved' | 'stopped' | 'refused'
  /** The code the step after the outside rewrite is refused with, when not
   *  revision_changed (a bound commit id rewritten). */
  stopCode?: 'not_one_revision'
  check?: (k: KeepRun) => Promise<unknown> | unknown
}

const s143 = async (r: Repo) => {
  await initXY(r)
  r.v.D = await r.commit('D', 'd.txt', r.v.X2)
  r.v.M = await r.commit('M', 'm.txt', r.v.D, r.v.Y2)
  r.v.S = await r.commit('S', 's.txt', r.v.X2)
}
const bookmarkLoser = async (r: Repo) => {
  await initXY(r)
  await r.bookmark('feat', r.v.X2)
  await r.bookmark('top', r.v.Y2)
  r.v.D = await r.commit('D', 'd.txt', r.v.Y2)
}
const megamergeEmptyTop = async (r: Repo) => {
  await initXY(r)
  r.v.B1 = await r.commit('B1', 'b1.txt', ROOT)
  r.v.E = await r.commit('E', '', r.v.Y2, r.v.B1)
  r.v.F = await r.commit('F', 'f.txt', r.v.E)
}
const emptyParent = async (r: Repo) => {
  await initXY(r)
  r.v.E = await r.commit('E', '', r.v.X2)
  r.v.M = await r.commit('M', 'm.txt', r.v.E, r.v.Y2)
}
const levels = async (r: Repo) => {
  await initXY(r)
  r.v.A = await r.commit('A', 'a.txt', r.v.X2)
  r.v.C = await r.commit('C', 'c.txt', r.v.Y2)
  r.v.N = await r.commit('N', 'n.txt', r.v.A, r.v.Y2)
  r.v.P = await r.commit('P', 'p.txt', r.v.C, r.v.A)
}
const stack3 = async (r: Repo) => {
  await stack(r, ['x', 'y', 'z'])
  await r.bookmark('mid', r.v.Y2)
  r.v.A = await r.commit('A', 'a.txt', r.v.X2)
  r.v.B = await r.commit('B', 'b.txt', r.v.Y2)
  r.v.N = await r.commit('N', 'n.txt', r.v.A, r.v.Z2)
  r.v.C = await r.commit('C', 'c.txt', r.v.Z2)
  r.v.P = await r.commit('P', 'p.txt', r.v.B, r.v.A)
}
const threeCols = async (r: Repo) => {
  await x(r, [], ['x one', 'x two', 'x three'])
  r.v.D = await r.commit('D', 'd.txt', r.v.X2)
  r.v.E = await r.commit('E', 'e.txt', r.v.X3)
  r.v.M = await r.commit('M', 'm.txt', r.v.D, r.v.X3)
}
const rKeptOnDesc = async (r: Repo) => {
  await x(r)
  r.v.D = await r.commit('D', 'd.txt', r.v.X2)
  r.v.E = await r.commit('E', '', r.v.X2)
  await r.bookmark('wip', r.v.E)
  await r.jj('rebase', '--keep-divergent', '-s', pin(r.v.X1), '-d', pin(r.v.D))
  await r.on(desc('x one'), r.v.D)
}
const mmCollateralBranch = async (r: Repo) => {
  await initXY(r)
  r.v.B1 = await r.commit('B1', 'b1.txt', r.v.X2)
  r.v.E = await r.commit('E', '', r.v.Y2, r.v.B1)
  r.v.F = await r.commit('F', 'f.txt', r.v.E)
}
const mmTrunkCollateral = async (r: Repo) => {
  await trunkXY(r)
  r.v.B1 = await r.commit('B1', 'b1.txt', r.v.X2)
  r.v.E = await r.commit('E', '', r.v.Y2, r.v.B1)
  r.v.F = await r.commit('F', 'f.txt', r.v.E)
}
const bookmarkTrunk = async (r: Repo) => {
  await trunk(r)
  await x(r, [r.v.T])
  await r.bookmark('feat', r.v.X2)
  hook(r, 1, 'describe', '-r', pin(r.v.X1), '-m', 'x one edited outside')
}
const wMep = async (r: Repo) => {
  await trunkXY(r)
  r.v.E = await r.commit('E', '', r.v.X2)
  r.v.M = await r.commit('M', 'm.txt', r.v.E, r.v.Y2)
  r.v.W = await r.commit('W', 'w.txt', r.v.M)
}
const ws2 = (r: Repo) => r.dir + '.ws2'
const addWs2 = (r: Repo, revset: string) => r.jj('workspace', 'add', '--name', 'ws2', '-r', revset, ws2(r))

const scenarios: Scenario[] = [
  // ---- From the review of #143 on: collateral on the dropped stack ----
  { name: 's143: D on x2, M = merge(D, y2), S on x2', build: s143, outcome: 'resolved' },
  { name: 's143, "Abandon anyway"', build: s143, confirm: 'abandon', outcome: 'resolved' },
  { name: 'megamerge: M = merge(y2, B1, B2)', outcome: 'resolved', build: async r => {
    await initXY(r)
    r.v.B1 = await r.commit('B1', 'b1.txt', ROOT)
    r.v.B2 = await r.commit('B2', 'b2.txt', ROOT)
    r.v.M = await r.commit('M', 'm.txt', r.v.Y2, r.v.B1, r.v.B2)
  } },
  { name: 'megamerge_empty_top: an empty E = merge(y2, B1), the work F on E', build: megamergeEmptyTop, outcome: 'resolved' },
  { name: 'r_mm_empty_top_keep2: the same, keeping the other copy', build: megamergeEmptyTop, keep: 'x two', outcome: 'resolved' },
  { name: 'empty_parent: an empty E on x2, M = merge(E, y2)', build: emptyParent, outcome: 'resolved' },
  { name: 'r_empty_parent_abandon: the same, "Abandon anyway"', build: emptyParent, confirm: 'abandon', outcome: 'resolved' },
  { name: 'empty_only: an empty E on y2, nothing on it', outcome: 'resolved', build: async r => { await initXY(r); await r.commit('E', '', r.v.Y2) } },
  { name: 'chain: D on x2, F on D, M = merge(F, y2)', outcome: 'resolved', build: async r => {
    await initXY(r)
    r.v.D = await r.commit('D', 'd.txt', r.v.X2)
    r.v.F = await r.commit('F', 'f.txt', r.v.D)
    r.v.M = await r.commit('M', 'm.txt', r.v.F, r.v.Y2)
  } },
  { name: 'levels: collateral at both levels and across them', build: levels, outcome: 'resolved' },
  { name: 'levels, "Abandon anyway"', build: levels, confirm: 'abandon', outcome: 'resolved' },
  { name: 'bookmark_loser: bookmarks on x2 and y2, D on y2', build: bookmarkLoser, outcome: 'resolved' },
  { name: 'wc_loser: @ on the dropped y2', build: s143, then: r => r.jj('edit', pin(r.v.Y2)), outcome: 'resolved' },
  { name: 'wc_merge: @ on M', build: s143, then: r => r.jj('edit', pin(r.v.M)), outcome: 'resolved' },
  { name: 'wc_parent: @ on D', build: s143, then: r => r.jj('edit', pin(r.v.D)), outcome: 'resolved' },
  { name: 'two_groups: a second divergent change q on D', outcome: 'resolved', build: async r => {
    await initXY(r)
    r.v.D = await r.commit('D', 'd.txt', r.v.X2)
    await r.commit('q', 'q.txt', r.v.D)
    await diverge(r, desc('q'), ['q one', 'q two'])
  } },
  { name: 'throw: the dropped y2 sits on D, a merge of x2 and D (refused)', outcome: 'refused', build: async r => {
    await initXY(r)
    r.v.D = await r.commit('D', 'd.txt', r.v.X2)
    await r.jj('rebase', '-r', pin(r.v.Y2), '-d', pin(r.v.X2), '-d', pin(r.v.D))
    await r.on(`children(${pin(r.v.D)}) & ${desc('y')}`, r.v.X2, r.v.D)
  } },
  { name: 'kept_on_collateral: the kept y1 = merge(x1, D), D on x2', outcome: 'resolved', build: async r => {
    await initXY(r)
    r.v.D = await r.commit('D', 'd.txt', r.v.X2)
    await r.jj('rebase', '-r', pin(r.v.Y1), '-d', pin(r.v.X1), '-d', pin(r.v.D))
    await r.on(`children(${pin(r.v.D)}) & ${desc('y')}`, r.v.X1, r.v.D)
  } },
  { name: 'stack3: x → y → z, collateral at each level, a bookmark mid-stack', build: stack3, outcome: 'resolved' },
  { name: 'stack3, "Abandon anyway"', build: stack3, confirm: 'abandon', outcome: 'resolved' },
  { name: 'three_cols: three copies, collateral on both dropped ones', build: threeCols, outcome: 'resolved' },
  { name: 'three_cols, "Abandon anyway"', build: threeCols, confirm: 'abandon', outcome: 'resolved' },
  { name: 'shared_first_dest: D on x2 and M = merge(x2, B1)', outcome: 'resolved', build: async r => {
    await x(r)
    r.v.B1 = await r.commit('B1', 'b1.txt', ROOT)
    r.v.D = await r.commit('D', 'd.txt', r.v.X2)
    r.v.M = await r.commit('M', 'm.txt', r.v.X2, r.v.B1)
  } },

  // ---- Rewrites outside lightjj while the Keep runs (s143: 1 rebase S, D; 2 rebase M; 3 abandon) ----
  { name: 'mid_keeper_desc: the kept y1 described after step 1', outcome: 'stopped', build: async r => {
    await s143(r); hook(r, 1, 'describe', '-r', pin(r.v.Y1), '-m', 'y edited outside')
  } },
  { name: 'mid_M_desc: M (already moved) described after step 1', outcome: 'resolved', build: async r => {
    await s143(r); hook(r, 1, 'describe', '-r', desc('M'), '-m', 'M edited outside')
  } },
  // Step 2 names the moved M by change id, which now names two commits: jj
  // refuses it, the server answers not_one_revision, and the Keep reports a
  // change outside (changedOutside), as for a bound id.
  { name: 'mid_M_divergent: M described at an operation before the Keep, after step 1', outcome: 'stopped', hookDiverges: 'M', stopCode: 'not_one_revision',
    build: s143, then: async r => { hook(r, 1, 'describe', '-r', pin(r.v.M), '-m', 'M outside', '--at-op', await r.op()) } },
  { name: 'mid_x1_abandon: the kept x1 abandoned after step 2', outcome: 'stopped', build: async r => {
    await s143(r); hook(r, 2, 'abandon', pin(r.v.X1))
  } },
  { name: 'mid_loser_desc: the dropped x2 described after step 2', outcome: 'stopped', build: async r => {
    await s143(r); hook(r, 2, 'describe', '-r', pin(r.v.X2), '-m', 'x two edited outside')
  } },
  { name: 'mid_bm_keeper: bookmark_loser, the kept x1 described after step 2', outcome: 'stopped', build: async r => {
    await bookmarkLoser(r); hook(r, 2, 'describe', '-r', pin(r.v.X1), '-m', 'x one edited outside')
  } },
  { name: 'mid_bm_second: bookmark_loser, the kept y1 described after step 3', outcome: 'stopped', build: async r => {
    await bookmarkLoser(r); hook(r, 3, 'describe', '-r', pin(r.v.Y1), '-m', 'y edited outside')
  } },

  // ---- Bookmarks a Keep stopped after its abandon leaves behind (KeepStopped.stranded) ----
  { name: 'bookmark_trunk: feat on x2 on trunk, stranded', build: bookmarkTrunk, outcome: 'stopped', check: expectStranded('feat') },
  { name: 'bm_merge: the dropped x2 is a merge of A and B: feat conflicted across them', outcome: 'stopped', check: expectStranded('feat'), build: async r => {
    await trunk(r)
    r.v.A = await r.commit('A', 'a.txt', r.v.T)
    r.v.B = await r.commit('B', 'b.txt', r.v.T)
    await x(r, [r.v.A, r.v.B])
    await r.bookmark('feat', r.v.X2)
    hook(r, 1, 'describe', '-r', pin(r.v.X1), '-m', 'x one edited outside')
  } },
  { name: 'bm_conflicted: feat set on x before it diverged, on both copies', outcome: 'stopped', check: expectStranded('feat'), build: async r => {
    await trunk(r)
    await r.jj('new', pin(r.v.T), '-m', 'x')
    r.put('x.txt', 'x\n')
    await r.jj('bookmark', 'create', '-r', '@', 'feat')
    await r.jj('new', '-m', 'tmp')
    ;[r.v.X1, r.v.X2] = await diverge(r, desc('x'), ['x one', 'x two'])
    expect((await state(r)).bookmarks.get('feat')?.targets.sort(), 'feat on both copies').toEqual([r.v.X1, r.v.X2].sort())
    hook(r, 1, 'describe', '-r', pin(r.v.X1), '-m', 'x one edited outside')
  } },
  { name: 'bm_stack_trunk: feat on the dropped y2, past both dropped commits to trunk', outcome: 'stopped', check: expectStranded('feat'), build: async r => {
    await trunkXY(r)
    await r.bookmark('feat', r.v.Y2)
    hook(r, 1, 'describe', '-r', pin(r.v.Y1), '-m', 'y edited outside')
  } },
  // A bookmark on a non-empty descendant D (no harness shape had one). "Rebase
  // onto keeper" moves it with D. "Abandon anyway" abandons D, and a step moves
  // the bookmark to the kept x1 that D sat on, which the confirm names: left to
  // jj's abandon, it went past the dropped x2 to trunk, unsaid.
  { name: 'bm_on_collateral: wip on D, D on x2 on trunk', confirm: 'rebase', outcome: 'resolved', build: async r => {
    await trunkXY(r)
    r.v.D = await r.commit('D', 'd.txt', r.v.X2)
    await r.bookmark('wip', r.v.D)
  } },
  { name: 'bm_on_collateral, "Abandon anyway"', confirm: 'abandon', outcome: 'resolved', build: async r => {
    await trunkXY(r)
    r.v.D = await r.commit('D', 'd.txt', r.v.X2)
    await r.bookmark('wip', r.v.D)
  } },
  // From the review of #164: a merge of both levels goes to the kept y1 (the
  // higher level, as its rebase would), not x1.
  { name: 'bm_merge_levels: wip on D = merge(x2, y2), "Abandon anyway"', confirm: 'abandon', outcome: 'resolved', build: async r => {
    await trunkXY(r)
    r.v.D = await r.commit('D', 'd.txt', r.v.X2, r.v.Y2)
    await r.bookmark('wip', r.v.D)
  } },
  // The kept x1 sits on an empty bookmarked E on x2: E is dropped, and its
  // bookmark's step would name x1 after the abandon moved it. Refused before
  // anything runs, not stranded on root.
  { name: 'bm_kept_on_empty: the kept x1 on an empty bookmarked E on x2 (refused)', outcome: 'refused', build: async r => {
    await x(r)
    r.v.E = await r.commit('E', '', r.v.X2)
    await r.bookmark('pr', r.v.E)
    await r.jj('rebase', '--keep-divergent', '-r', pin(r.v.X1), '-d', pin(r.v.E))
    await r.on(desc('x one'), r.v.E)
  } },

  // ---- Empty descendants something hangs on (#149) ----
  { name: 'empty_bookmark: a bookmark on an empty E on the dropped y2', outcome: 'resolved', build: async r => {
    await trunkXY(r)
    r.v.E = await r.commit('E', '', r.v.Y2)
    await r.bookmark('pr-branch', r.v.E)
  } },
  { name: 'empty_wc: @ is an empty E on y2', outcome: 'resolved',
    build: async r => { await initXY(r); r.v.E = await r.commit('E', '', r.v.Y2) }, then: r => r.jj('edit', desc('E')) },
  { name: 'empty_on_empty: an empty E on y2, @ an empty commit on E', outcome: 'resolved', build: async r => {
    await initXY(r)
    r.v.E = await r.commit('E', '', r.v.Y2)
    await r.commit('top', '', r.v.E)
  }, then: r => r.jj('edit', desc('top')) },
  { name: 'empty_chain: the work F on an empty E on y2', outcome: 'resolved', build: async r => {
    await initXY(r)
    r.v.E = await r.commit('E', '', r.v.Y2)
    r.v.F = await r.commit('F', 'f.txt', r.v.E)
  } },
  { name: 'empty_megamerge_parent: M = merge(E, y2), E an empty merge of x2 and B1', outcome: 'resolved', build: async r => {
    await initXY(r)
    r.v.B1 = await r.commit('B1', 'b1.txt', ROOT)
    r.v.E = await r.commit('E', '', r.v.X2, r.v.B1)
    r.v.M = await r.commit('M', 'm.txt', r.v.E, r.v.Y2)
  } },
  { name: 'empty_on_dropped: E1 empty on x2, E2 an empty merge of E1 and y2', outcome: 'resolved', build: async r => {
    await initXY(r)
    r.v.E1 = await r.commit('E1', '', r.v.X2)
    await r.commit('E2', '', r.v.E1, r.v.Y2)
  } },
  { name: 'r_empty_merge_chain_work: the same, with the work F on E2', outcome: 'resolved', build: async r => {
    await initXY(r)
    r.v.E1 = await r.commit('E1', '', r.v.X2)
    r.v.E2 = await r.commit('E2', '', r.v.E1, r.v.Y2)
    r.v.F = await r.commit('F', 'f.txt', r.v.E2)
  } },
  { name: 'r_mm3_empty_top: an empty E = merge(y2, B1, B2), F on E', outcome: 'resolved', build: async r => {
    await initXY(r)
    r.v.B1 = await r.commit('B1', 'b1.txt', ROOT)
    r.v.B2 = await r.commit('B2', 'b2.txt', ROOT)
    r.v.E = await r.commit('E', '', r.v.Y2, r.v.B1, r.v.B2)
    r.v.F = await r.commit('F', 'f.txt', r.v.E)
  } },
  { name: 'r_mm_trunk_empty_top: the megamerge workflow on a trunk', outcome: 'resolved', build: async r => {
    await trunkXY(r)
    r.v.B1 = await r.commit('B1', 'b1.txt', r.v.T)
    r.v.E = await r.commit('E', '', r.v.Y2, r.v.B1)
    r.v.F = await r.commit('F', 'f.txt', r.v.E)
  } },
  { name: 'r_mm_collateral_branch: B1 on x2, E = merge(y2, B1), F on E', build: mmCollateralBranch, confirm: 'rebase', outcome: 'resolved' },
  { name: 'r_mm_collateral_branch, "Abandon anyway"', build: mmCollateralBranch, confirm: 'abandon', outcome: 'resolved' },
  { name: 'r_mm_trunk_collateral: the same on a trunk', build: mmTrunkCollateral, confirm: 'rebase', outcome: 'resolved' },
  { name: 'r_mm_trunk_collateral, "Abandon anyway"', build: mmTrunkCollateral, confirm: 'abandon', outcome: 'resolved' },
  { name: 'r_branch_merge_abandon: B1 = merge(x2, Z), E = merge(y2, B1), F on E, "Abandon anyway"', confirm: 'abandon', outcome: 'resolved', build: async r => {
    await initXY(r)
    r.v.Z = await r.commit('Z', 'z.txt', ROOT)
    r.v.B1 = await r.commit('B1', 'b1.txt', r.v.X2, r.v.Z)
    r.v.E = await r.commit('E', '', r.v.Y2, r.v.B1)
    r.v.F = await r.commit('F', 'f.txt', r.v.E)
  } },
  { name: 'r_retry_after_stop: E already on y1 and B1 (B1 on x2), F on E', confirm: 'rebase', outcome: 'resolved', build: async r => {
    await initXY(r)
    r.v.B1 = await r.commit('B1', 'b1.txt', r.v.X2)
    r.v.E = await r.commit('E', '', r.v.Y1, r.v.B1)
    r.v.F = await r.commit('F', 'f.txt', r.v.E)
  } },
  { name: 'r_empty_siblings: E1 (nothing on it) and E2 (F on it) on y2', outcome: 'resolved', build: async r => {
    await initXY(r)
    await r.commit('E1', '', r.v.Y2)
    r.v.E2 = await r.commit('E2', '', r.v.Y2)
    r.v.F = await r.commit('F', 'f.txt', r.v.E2)
  } },
  { name: 'r_other_ws: another workspace\'s @ is an empty commit on y2', outcome: 'resolved',
    build: async r => { await initXY(r); await addWs2(r, pin(r.v.Y2)) } },
  { name: 'r_two_groups_empty: a second divergent change q on an empty E on x2', outcome: 'resolved', build: async r => {
    await initXY(r)
    r.v.E = await r.commit('E', '', r.v.X2)
    await r.commit('q', 'q.txt', r.v.E)
    await diverge(r, desc('q'), ['q one', 'q two'])
  } },
  { name: 'r_kept_on_desc: the kept x1 sits on D, on x2; a bookmarked empty E on x2 (refused)', build: rKeptOnDesc, outcome: 'refused' },
  { name: 'r_kept_on_desc, "Abandon anyway"', build: rKeptOnDesc, confirm: 'abandon', outcome: 'resolved' },

  // ---- Three copies, one stacked on an empty commit on another (--keep-divergent) ----
  { name: 'r_under_loser: x three on an empty E on x two', build: underLoser, outcome: 'resolved' },
  { name: 'r_under_loser_wc: @ on x three', build: underLoser, then: r => r.jj('edit', desc('x three')), outcome: 'resolved' },
  { name: 'r_under_loser_wc_top: @ an empty commit on x three', build: underLoser, then: r => r.jj('new', desc('x three'), '-m', 'top'), outcome: 'resolved' },
  { name: 'r_under_loser_ws2: another workspace\'s @ on x three', outcome: 'resolved',
    build: async r => { await underLoser(r); await addWs2(r, desc('x three')) } },
  { name: 'v_under_loser_ws2_work: another workspace\'s @ a non-empty commit on x three', outcome: 'resolved', build: async r => {
    await underLoser(r)
    await addWs2(r, desc('x three'))
    writeFileSync(join(ws2(r), 'top.txt'), 'top\n')
    await r.jjIn(ws2(r), 'describe', '-m', 'top')
  } },
  { name: 'v_under_loser_wc_E: @ is E itself (refused)', build: underLoser, then: r => r.jj('edit', desc('E')), outcome: 'refused' },
  { name: 'v_under_loser_ws2_E: another workspace\'s @ is E itself (refused)', outcome: 'refused', build: async r => {
    await underLoser(r)
    await addWs2(r, desc('E'))
    await r.jjIn(ws2(r), 'edit', desc('E'))
  } },

  // ---- Several workspaces (review of #151) ----
  { name: 'v_ws2_on_empty_mm: another workspace\'s @ is an empty E = merge(y2, B1)', outcome: 'resolved', build: async r => {
    await initXY(r)
    r.v.B1 = await r.commit('B1', 'b1.txt', ROOT)
    await r.commit('E', '', r.v.Y2, r.v.B1)
    await addWs2(r, desc('E'))
    await r.jjIn(ws2(r), 'edit', desc('E'))
  } },
  { name: 'v_ws2_top_on_E: another workspace\'s @ is an empty commit on an empty E on y2', outcome: 'resolved', build: async r => {
    await initXY(r)
    await r.commit('E', '', r.v.Y2)
    await addWs2(r, desc('E'))
  } },
  { name: 'v_server_in_ws2: lightjj runs in ws2; the default workspace\'s @ is an empty E on y2', outcome: 'resolved',
    serveFrom: ws2, build: async r => {
      await initXY(r)
      await r.commit('E', '', r.v.Y2)
      await addWs2(r, 'root()')
    }, then: r => r.jj('edit', desc('E')) },
  { name: 'v_wc_E_mm_collateral_abandon: @ is E = merge(y2, B1), B1 on x2, "Abandon anyway"', confirm: 'abandon', outcome: 'resolved', build: async r => {
    await initXY(r)
    r.v.B1 = await r.commit('B1', 'b1.txt', r.v.X2)
    await r.commit('E', '', r.v.Y2, r.v.B1)
  }, then: r => r.jj('edit', desc('E')) },

  // ---- Work on what "Abandon anyway" abandons (review of #151) ----
  { name: 'v_W_on_D_abandon: W on D on x2, on a trunk', confirm: 'abandon', outcome: 'resolved', build: async r => {
    await trunkXY(r)
    r.v.D = await r.commit('D', 'd.txt', r.v.X2)
    r.v.W = await r.commit('W', 'w.txt', r.v.D)
  } },
  { name: 'v_W_on_Mep_abandon: W on M = merge(empty E on x2, y2)', build: wMep, confirm: 'abandon', outcome: 'resolved' },
  { name: 'v_W_on_Mep_rebase: the same, "Rebase onto keeper"', build: wMep, confirm: 'rebase', outcome: 'resolved' },
  { name: 'v_W_on_DE_abandon: W on D = merge(empty E on x2, x2)', confirm: 'abandon', outcome: 'resolved', build: async r => {
    await trunkXY(r)
    r.v.E = await r.commit('E', '', r.v.X2)
    r.v.D = await r.commit('D', 'd.txt', r.v.E, r.v.X2)
    r.v.W = await r.commit('W', 'w.txt', r.v.D)
  } },
]

/** The Keep stopped after its abandon, and the bookmark is among those it
 *  says it left behind (checkKeep checks where). */
function expectStranded(name: string) {
  return (k: KeepRun) => {
    expect(k.stopped?.abandoned, 'the abandon ran').toBe(true)
    expect(k.stopped?.stranded.map(s => s.name)).toContain(name)
  }
}

// ---- Running a Keep ----

interface Commit { id: string; change: string; desc: string; divergent: boolean; empty: boolean; conflict: boolean; parents: string[]; files: string[] }
interface State {
  commits: Commit[]
  byId: Map<string, Commit>
  byChange: Map<string, Commit[]>
  bookmarks: Map<string, { conflict: boolean; targets: string[] }>
  wcs: Map<string, string> // workspace → its @'s commit id
}
interface KeepRun {
  r: Repo
  plan: KeepPlan
  before: State
  after: State
  stopped?: KeepStopped
  requests: number
  /** The non-empty descendants the confirm listed (the first plan's). */
  asked: Set<string>
}

// json() per field, never a delimiter (CLAUDE.md).
const COMMIT_T = `'{"id":' ++ json(stringify(commit_id)) ++ ',"change":' ++ json(change_id.short()) ++ ` +
  `',"desc":' ++ json(description.first_line()) ++ ',"divergent":' ++ json(divergent) ++ ',"empty":' ++ json(empty) ++ ',"conflict":' ++ json(conflict) ++ ` +
  `',"parents":[' ++ parents.map(|p| json(stringify(p.commit_id()))).join(",") ++ ` +
  `'],"files":[' ++ self.diff().stat(200).files().map(|f| json(f.path())).join(",") ++ ']}' ++ "\\n"`
const BOOKMARK_T = `if(remote, "", '{"name":' ++ json(name) ++ ',"conflict":' ++ json(conflict) ++ ',"targets":[' ++ ` +
  `if(normal_target, json(stringify(normal_target.commit_id())), ` +
  `added_targets.filter(|c| json(c) != "null").map(|c| json(stringify(c.commit_id()))).join(",")) ++ ']}' ++ "\\n")`
const WORKSPACE_T = `'{"name":' ++ json(name) ++ ',"id":' ++ json(stringify(target.commit_id())) ++ '}' ++ "\\n"`
const lines = <T>(out: string): T[] => out.split('\n').filter(Boolean).map(l => JSON.parse(l) as T)

async function state(r: Repo): Promise<State> {
  const [c, b, w] = await Promise.all([
    r.jj('log', '--no-graph', '--ignore-working-copy', '-r', 'all() ~ root()', '-T', COMMIT_T),
    r.jj('bookmark', 'list', '--ignore-working-copy', '-T', BOOKMARK_T),
    r.jj('workspace', 'list', '--ignore-working-copy', '-T', WORKSPACE_T),
  ])
  const commits = lines<Commit>(c)
  const byChange = new Map<string, Commit[]>()
  for (const x of commits) byChange.set(x.change, [...(byChange.get(x.change) ?? []), x])
  return {
    commits,
    byId: new Map(commits.map(x => [x.id, x])),
    byChange,
    bookmarks: new Map(lines<{ name: string; conflict: boolean; targets: string[] }>(b).map(x => [x.name, x])),
    wcs: new Map(lines<{ name: string; id: string }>(w).map(x => [x.name, x.id])),
  }
}

async function treeFiles(r: Repo, id: string): Promise<string[]> {
  return (await r.jj('file', 'list', '--ignore-working-copy', '-r', pin(id))).split('\n').filter(Boolean)
}

const realFetch = globalThis.fetch
// Origin of a scenario's server → its outside rewrite, run after its nth request.
const hooks = new Map<string, { after: number; run: () => Promise<unknown>; posts: number; error?: unknown }>()
if (BIN) {
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    const res = await realFetch(input, init)
    if (init?.method === 'POST') {
      const h = hooks.get(new URL(String(input)).origin)
      if (h && ++h.posts === h.after) await h.run().catch(e => { h.error = e })
    }
    return res
  }) as typeof fetch
}

interface Server { url: string; proc: { kill(): void } }
function serve(repoDir: string, home: string): Promise<Server> {
  const proc = spawn(BIN!, ['-R', repoDir, '--addr', '127.0.0.1:0', '--no-browser', '--no-watch', '--snapshot-interval', '0'], {
    env: { ...JJ_ENV, HOME: home, XDG_CONFIG_HOME: join(home, 'config'), XDG_STATE_HOME: join(home, 'state') },
    stdio: ['ignore', 'pipe', 'pipe'],
  })
  return new Promise((resolve, reject) => {
    let out = ''
    const onData = (d: { toString(): string }) => {
      out += d
      const m = /listening on (http:\/\/\S+)/.exec(out)
      if (m) resolve({ url: m[1], proc })
    }
    proc.stdout!.on('data', onData)
    proc.stderr!.on('data', onData)
    proc.on('exit', (code: number | null) => reject(new Error(`lightjj exited (${code}) before listening:\n${out}`)))
    proc.on('error', reject) // can't be started (LIGHTJJ_BIN wrong): fail now, not at the test's timeout
  })
}

const tmpRoot = BIN ? mkdtempSync(join(realpathSync(tmpdir()), 'lightjj-keep-')) : ''
afterAll(() => { if (tmpRoot) rmSync(tmpRoot, { recursive: true, force: true }) })

async function runKeep(s: Scenario, i: number) {
  const home = join(tmpRoot, String(i))
  const r = new Repo(join(home, 'repo'))
  mkdirSync(r.dir, { recursive: true })
  await s.build(r)
  await r.jj('new', 'root()', '-m', 'elsewhere')
  await s.then?.(r)
  const before = await state(r)

  const server = await serve(s.serveFrom?.(r) ?? r.dir, home)
  let requests = 0
  try {
    const base = server.url + '/tab/0'
    const origin = new URL(server.url).origin
    hooks.set(origin, { after: r.hook?.after ?? -1, run: r.hook?.run ?? (async () => {}), posts: 0 })
    const groups = classify(await bindTab(api, base).divergence())
    const keep = s.keep ?? 'x one'
    const g = groups.find(g => g.versions[0].some(v => v.description === keep))
    if (!g) throw new Error(`no divergence group with "${keep}"`)
    const k = g.versions[0].findIndex(v => v.description === keep)
    let plan = buildKeepPlan(g, k)
    // The panel asks only when the plan has non-empty descendants; its answer plans again.
    const asked = new Set(plan.nonEmptyDescendants.map(d => d.commit_id))
    if (s.confirm) expect(asked.size, 'non-empty descendants: the panel asks').toBeGreaterThan(0)
    if (asked.size > 0) plan = buildKeepPlan(g, k, s.confirm ?? 'rebase')

    let stopped: KeepStopped | undefined
    let outcome: Scenario['outcome'] = 'resolved'
    setActiveBase(base) // executeKeepPlan binds the active tab before its first await
    try {
      await executeKeepPlan(plan)
    } catch (e) {
      if (e instanceof KeepStopped) { stopped = e; outcome = 'stopped' }
      else { outcome = 'refused'; if (s.outcome !== 'refused') throw e }
    }
    const h = hooks.get(origin)!
    requests = h.posts
    hooks.delete(origin)
    const run: KeepRun = { r, plan, before, after: await state(r), stopped, requests, asked }
    try {
      expect(outcome, stopped?.message).toBe(s.outcome)
      if (r.hook) {
        // The outside rewrite ran, and a Keep it stopped stopped at the next
        // step, refused as rewritten (not a jj error, not a timeout).
        expect(h.error, 'the outside rewrite failed').toBeUndefined()
        expect(requests, 'requests sent').toBeGreaterThan(r.hook.after)
        if (stopped) {
          expect(requests, 'stopped at the step after the rewrite').toBe(r.hook.after + 1)
          expect(apiErrorCode(stopped.failure), String(stopped.failure)).toBe(s.stopCode ?? 'revision_changed')
          expect(changedOutside(stopped.failure), 'reported as a change outside').toBe(true)
        }
      } else expect(stopped, 'stopped with no outside rewrite').toBeUndefined()
      await checkKeep(s, run)
      await s.check?.(run)
    } catch (e) {
      // What jj did, for the log: each commit on its parents, with its tree.
      const show = async (st: State) => (await Promise.all(st.commits.map(async c =>
        `  ${c.desc || '(no description)'}${c.empty ? ' (empty)' : ''} on ${c.parents.map(p => p === ROOT ? 'root' : (st.byId.get(p) ?? before.byId.get(p))?.desc ?? p.slice(0, 8)).join(' + ')}: ${(await treeFiles(r, c.id)).join(' ')}`))).join('\n') +
        `\n  bookmarks: ${[...st.bookmarks].map(([n, b]) => `${n}${b.conflict ? ' (conflicted)' : ''} → ${b.targets.map(t => st.byId.get(t)?.desc ?? t.slice(0, 8)).join(', ')}`).join('; ')}` +
        `\n  working copies: ${[...st.wcs].map(([n, id]) => `${n} → ${st.byId.get(id)?.desc || id.slice(0, 8)}`).join('; ')}`
      if (e instanceof Error) e.message += `\nbefore:\n${await show(before)}\nafter (${outcome}):\n${await show(run.after)}`
      throw e
    }
  } finally {
    server.proc.kill()
  }
}

/** What every Keep must leave, whatever the shape (see the top of the file). */
async function checkKeep(s: Scenario, k: KeepRun) {
  const { plan, before, after, stopped } = k
  const resolved = s.outcome === 'resolved'
  // The abandon ran: the copies are dropped, even if a later step was refused.
  const dropped = resolved || !!stopped?.abandoned
  const changeOf = (id: string) => id === ROOT ? 'zzzzzzzzzzzz' : before.byId.get(id)?.change ?? after.byId.get(id)?.change
  if (s.outcome === 'refused') {
    // keepSteps refused the plan before anything was sent: the repo is as it was.
    expect(k.requests, 'requests sent').toBe(0)
    expect(after.commits.map(c => c.id).sort()).toEqual(before.commits.map(c => c.id).sort())
    expect([...after.bookmarks]).toEqual([...before.bookmarks])
    expect([...after.wcs]).toEqual([...before.wcs])
    return
  }
  const abandoned = new Set(plan.abandonCommitIds)
  const versions = new Set(plan.entries.filter(e => e.divergent).map(e => e.commit_id))
  const groupChanges = new Set(plan.keptCommitIds.map(changeOf))
  const hookChange = s.hookDiverges && before.commits.find(c => c.desc === s.hookDiverges)?.change

  // What the plan abandons, judged from the repo, not from the plan: the
  // copies it doesn't keep; an empty descendant nothing hangs on (no
  // bookmark, no working copy, nothing on it that stays); with "Abandon
  // anyway", the non-empty descendants of those copies. The checks below trust
  // the plan's list only once it passed this one.
  const kept = new Set(plan.keptCommitIds)
  expect(before.byId.get(plan.keptCommitIds[0])?.desc, 'the kept copy').toBe(s.keep ?? 'x one')
  plan.keptCommitIds.slice(1).forEach((id, i) => expect(before.byId.get(id)?.parents, 'the kept stack is one column').toContain(plan.keptCommitIds[i]))
  const losing = (id: string) => { const c = before.byId.get(id); return !!c && c.divergent && groupChanges.has(c.change) && !kept.has(id) }
  const bookmarked = new Set([...before.bookmarks.values()].flatMap(b => b.targets))
  const wcs = new Set(before.wcs.values())
  const childrenBefore = (id: string) => before.commits.filter(c => c.parents.includes(id))
  for (const id of abandoned) {
    const c = before.byId.get(id)!
    const holdsNothing = c.empty && !bookmarked.has(id) && !wcs.has(id) && childrenBefore(id).every(ch => abandoned.has(ch.id))
    const confirmed = s.confirm === 'abandon' && k.asked.has(id)
    expect(losing(id) || holdsNothing || confirmed, `the plan may abandon ${c.desc}`).toBe(true)
  }
  if (s.confirm === 'abandon') for (const id of k.asked) expect(abandoned.has(id), `"Abandon anyway" abandons ${before.byId.get(id)?.desc}`).toBe(true)
  else expect(carriedOff(plan).map(c => c.entry.description), 'work the abandon carries off').toEqual([])
  // Where jj's abandon leaves what sat on an abandoned commit: what that one sat on.
  const survivors = (id: string): string[] => abandoned.has(id) ? before.byId.get(id)!.parents.flatMap(survivors) : [id]

  // Changes: each one the plan keeps is still there with its own diff; a change
  // it abandons whole is gone; no change is new but a fresh working copy.
  for (const [change, commits] of before.byChange) {
    const stays = commits.filter(c => !abandoned.has(c.id))
    const now = after.byChange.get(change) ?? []
    if (stays.length === 0) {
      if (resolved) expect(now, `${commits[0].desc} (abandoned) is gone`).toEqual([])
      continue
    }
    expect(now.length, `${stays[0].desc} is still there`).toBeGreaterThan(0)
    for (const c of now) {
      expect(stays.map(b => b.files.join(' ')), `${c.desc}'s own diff`).toContain(c.files.join(' '))
    }
  }
  // Conflicts: a rebase that conflicted would pass the checks by file name.
  for (const c of after.commits) {
    expect(c.conflict && !before.byChange.get(c.change)?.some(b => b.conflict), `${c.desc || c.id} is conflicted`).toBe(false)
  }
  for (const c of after.commits) {
    if (before.byChange.has(c.change)) continue
    expect(c.empty && [...after.wcs.values()].includes(c.id), `${c.desc || c.id} is new: only a working copy may be`).toBe(true)
  }

  // Divergence: none new; the group's resolved unless the Keep stopped.
  for (const [change, commits] of after.byChange) {
    if (commits.length < 2 || change === hookChange) continue
    const was = (before.byChange.get(change)?.length ?? 0) > 1
    expect(was && (!dropped || !groupChanges.has(change)), `${commits[0].desc} is divergent`).toBe(true)
  }
  if (dropped) for (const id of abandoned) expect(after.byId.has(id), `abandoned ${before.byId.get(id)?.desc} is visible`).toBe(false)
  if (resolved) {
    // Nothing left behind: an empty commit on a dropped copy that stays holds something.
    const ancestorsBefore = (id: string): string[] => before.byId.get(id)?.parents.flatMap(p => [p, ...ancestorsBefore(p)]) ?? []
    for (const c of before.commits) {
      if (!c.empty || abandoned.has(c.id) || !ancestorsBefore(c.id).some(losing)) continue
      for (const n of after.byChange.get(c.change) ?? []) {
        const holds = after.commits.some(a => a.parents.includes(n.id)) || [...after.wcs.values()].includes(n.id) ||
          [...after.bookmarks.values()].some(b => b.targets.includes(n.id))
        expect(holds, `empty ${c.desc} left behind`).toBe(true)
      }
    }
  }

  // Trees: a commit that stays keeps every file it had, but those of the
  // descendants "Abandon anyway" abandoned, and of a dropped copy a kept one
  // sits on (the kept copy is what it is without it); the work the confirm
  // says the abandon carries off the stack sits where it says instead.
  if (resolved) {
    const carried = carriedOff(plan)
    const off = new Set<string>()
    const children = (id: string) => before.commits.filter(c => c.parents.includes(id))
    const mark = (id: string) => { if (!off.has(id)) { off.add(id); children(id).forEach(c => mark(c.id)) } }
    carried.forEach(c => mark(c.entry.commit_id))
    const ancestors = (st: State, id: string, seen = new Set<string>()): Set<string> => {
      for (const p of st.byId.get(id)?.parents ?? []) if (!seen.has(p)) { seen.add(p); ancestors(st, p, seen) }
      return seen
    }
    const filesOf = (ids: Iterable<string>) => [...ids].flatMap(a => before.byId.get(a)!.files)
    // What the kept stack itself lost: only what a dropped copy under a kept
    // one gave it (a kept copy is what it is without that), and, with it, what
    // sits on the kept stack.
    const keptNow = new Set<string>()
    const keptLacks = new Set<string>()
    for (const id of plan.keptCommitIds) {
      const [n] = after.byChange.get(changeOf(id)!)!
      keptNow.add(n.id)
      const tree = await treeFiles(k.r, n.id)
      const may = filesOf([...ancestors(before, id)].filter(a => abandoned.has(a)))
      for (const f of (await treeFiles(k.r, id)).filter(f => !tree.includes(f))) {
        expect(may, `kept ${before.byId.get(id)!.desc} lost ${f}`).toContain(f)
        keptLacks.add(f)
      }
    }
    for (const c of before.commits) {
      if (abandoned.has(c.id) || off.has(c.id) || kept.has(c.id)) continue
      const gone = filesOf([...ancestors(before, c.id)].filter(a => abandoned.has(a) && !versions.has(a)))
      const before_ = await treeFiles(k.r, c.id)
      for (const n of after.byChange.get(c.change)!.filter(n => n.files.join(' ') === c.files.join(' '))) {
        const onKept = [...ancestors(after, n.id)].some(a => keptNow.has(a))
        const want = before_.filter(f => !gone.includes(f) && !(onKept && keptLacks.has(f)))
        expect(await treeFiles(k.r, n.id), `${c.desc}'s tree`).toEqual(expect.arrayContaining(want))
      }
    }
    // Parents: a commit that stays sits on the changes it sat on (a dropped
    // copy's is the kept one's), or, for a parent the plan abandoned, on what
    // that one sat on; nothing moves onto another branch.
    for (const c of before.commits) {
      if (abandoned.has(c.id)) continue
      const may = new Set(c.parents.flatMap(p => [p, ...survivors(p)]).map(changeOf))
      for (const n of after.byChange.get(c.change)!) {
        for (const p of n.parents) expect([...may], `${c.desc} sits on ${(after.byId.get(p) ?? before.byId.get(p))?.desc ?? 'root'}`).toContain(changeOf(p))
      }
    }
    // The work the confirm names sits where it says.
    for (const { entry, onto } of carried) {
      const [now] = after.byChange.get(entry.change_id) ?? []
      expect(now.parents.map(changeOf).sort(), `${entry.description} carried onto`).toEqual(onto.map(o => changeOf(o.commitId)).sort())
    }
  }

  // Bookmarks: each stays on its change (a dropped copy's on the kept one); a
  // stopped Keep leaves the ones it didn't move where it said it would.
  const stranded = new Map((stopped?.stranded ?? []).map(b => [b.name, b.at]))
  for (const [name, b] of before.bookmarks) {
    const now = after.bookmarks.get(name)
    expect(now, `bookmark ${name}`).toBeDefined()
    if (stranded.has(name)) {
      const at = await Promise.all(stranded.get(name)!.map(id => k.r.one(/^[0-9a-f]+$/.test(id) ? pin(id) : `change_id(${id})`)))
      expect(now!.targets.sort(), `bookmark ${name} where the stop message says`).toEqual(at.sort())
      continue
    }
    const changes = [...new Set(b.targets.map(changeOf))]
    if (resolved && b.targets.every(t => abandoned.has(t) && !versions.has(t))) {
      // On a descendant the plan abandoned ("Abandon anyway"): on the kept
      // version that commit sat on (the highest level among its parents, as
      // its rebase would), where the confirm says it goes.
      const sat = new Set(b.targets.flatMap(t => before.byId.get(t)!.parents).map(changeOf))
      const keptUnder = plan.keptCommitIds.filter(id => sat.has(changeOf(id))).at(-1)
      const named = bookmarksOffAbandoned(plan).find(m => m.name === name)
      expect(named, `the confirm names bookmark ${name}`).toBeDefined()
      expect(now!.conflict, `bookmark ${name} is conflicted`).toBe(false)
      expect(changeOf(now!.targets[0]), `bookmark ${name} on the kept version it sat on`).toBe(keptUnder && changeOf(keptUnder))
      expect(changeOf(now!.targets[0]), `bookmark ${name} where the confirm says`).toBe(changeOf(named!.onto.commit_id))
      continue
    }
    expect(now!.conflict && resolved, `bookmark ${name} is conflicted`).toBe(false)
    if (!now!.conflict) expect(changes, `bookmark ${name} on its change`).toContain(changeOf(now!.targets[0]))
  }

  // Working copies: each stays on its change, or, when the plan abandoned the
  // commit it was on, moves to a new empty commit on what that one sat on.
  for (const [ws, id] of before.wcs) {
    const now = after.wcs.get(ws)!
    if (!abandoned.has(id)) { expect(changeOf(now), `${ws}@ on its change`).toBe(changeOf(id)); continue }
    expect(after.byId.get(now)?.empty, `${ws}@ on a new empty commit`).toBe(true)
    const may = survivors(id).map(changeOf)
    for (const p of after.byId.get(now)!.parents) expect(may, `${ws}@ on ${after.byId.get(p)?.desc ?? 'root'}`).toContain(changeOf(p))
  }
}

describe.skipIf(!BIN)(`Keep on real jj (${JJ_VERSION})`, () => {
  scenarios.forEach((s, i) => test.concurrent(s.name, () => runKeep(s, i), 120_000))
})

// ---- Which copies the panel calls alike ----
// Its verdict (comparedFiles → compareCopies → computeRefinedKind) rests on what
// jj's file lists hold: a rename's old name, and which deletions a merge's lacks.

/** path → content, or null to delete it. */
type Files = Record<string, string | null>
interface Copies {
  name: string
  /** Each copy of x: what it does to its parents' files. On "base" unless said;
   *  "trunk" is a commit on base that edits t.txt, "side" one that renames old.txt
   *  to side.txt, "edits" one that edits old.txt. above: what the copies of the
   *  changes stacked on x do, in order; every copy has as many. */
  copies: { on?: string[]; files: Files; above?: Files[] }[]
  kind: RefinedKind
  /** The files shown for the first two copies. */
  shown: string[]
  /** The levels (0 is x) they are shown for, if not the top. */
  levels?: number[]
}

const text = Array.from({ length: 20 }, (_, i) => `line ${i}\n`).join('')
const renamed: Files = { 'old.txt': null, 'new.txt': text }
const kept: Files = { 'new.txt': text }
const trunkCopy = { on: ['trunk'] }
const low: Files = { 'low.txt': 'low\n' }, high: Files = { 'high.txt': 'high\n' }

const comparisons: Copies[] = [
  { name: 'one renames a file, the other keeps it and adds the new one', copies: [{ files: renamed }, { files: kept }], kind: 'edit-conflict', shown: ['old.txt'] },
  { name: 'the same, on different parents', copies: [{ files: renamed }, { ...trunkCopy, files: kept }], kind: 'rebase-edit', shown: ['old.txt'] },
  { name: 'the same, the other way round', copies: [{ ...trunkCopy, files: kept }, { files: renamed }], kind: 'rebase-edit', shown: ['old.txt'] },
  { name: 'both rename it alike', copies: [{ files: renamed }, { files: renamed }], kind: 'metadata-only', shown: [] },
  { name: 'both rename it alike, on different parents', copies: [{ files: renamed }, { ...trunkCopy, files: renamed }], kind: 'pure-rebase', shown: [] },
  { name: 'each renames it to another name, on different parents', copies: [{ files: renamed }, { ...trunkCopy, files: { 'old.txt': null, 'other.txt': text } }], kind: 'rebase-edit', shown: ['other.txt'] },
  { name: 'one renames it, the other copies and edits it, on different parents', copies: [{ files: renamed }, { ...trunkCopy, files: { ...kept, 'old.txt': text + 'more\n' } }], kind: 'rebase-edit', shown: ['old.txt'] },
  { name: 'both copy it, on different parents', copies: [{ files: kept }, { ...trunkCopy, files: kept }], kind: 'pure-rebase', shown: [] },
  { name: 'one of three renames it', copies: [{ files: kept }, { files: renamed }, { files: kept }], kind: 'edit-conflict', shown: ['old.txt'] },
  { name: 'nothing changed, on different parents', copies: [{ files: {} }, { ...trunkCopy, files: {} }], kind: 'pure-rebase', shown: [] },
  // The merge's own list has "f.txt" alone: jj takes the deletion of old.txt for
  // side.txt's rename, which its other parent made.
  { name: 'a merge deletes a file that a parent renamed, the other copy keeps it', copies: [
    { on: ['edits', 'side'], files: { 'old.txt': null, 'f.txt': 'f\n' } }, { ...trunkCopy, files: { 'f.txt': 'f\n' } }], kind: 'unknown', shown: [] },
  // Stacks whose tops are alike: only the levels below tell.
  { name: 'a stack: one lower copy adds a file that its top deletes, on different parents', copies: [
    { files: { ...low, 'gone.txt': 'g\n' }, above: [{ ...high, 'gone.txt': null }] }, { ...trunkCopy, files: low, above: [high] }], kind: 'rebase-edit', shown: ['gone.txt'], levels: [0] },
  { name: 'the same, on the same parent', copies: [
    { files: { ...low, 'gone.txt': 'g\n' }, above: [{ ...high, 'gone.txt': null }] }, { files: low, above: [high] }], kind: 'edit-conflict', shown: ['gone.txt'], levels: [0] },
  { name: 'a stack of three: only the middle differs, on different parents', copies: [
    { files: low, above: [{ 'mid.txt': 'one\n' }, { ...high, 'mid.txt': 'end\n' }] },
    { ...trunkCopy, files: low, above: [{ 'mid.txt': 'two\n' }, { ...high, 'mid.txt': 'end\n' }] }], kind: 'rebase-edit', shown: ['mid.txt'], levels: [1] },
  { name: 'a stack: one lower copy renames a file that the other keeps, and both tops delete it', copies: [
    { files: renamed, above: [high] }, { ...trunkCopy, files: kept, above: [{ ...high, 'old.txt': null }] }], kind: 'rebase-edit', shown: ['old.txt'], levels: [0] },
  { name: 'a stack alike at every level, on different parents', copies: [{ files: low, above: [high] }, { ...trunkCopy, files: low, above: [high] }], kind: 'pure-rebase', shown: [] },
  { name: 'a stack alike at every level, on the same parent', copies: [{ files: low, above: [high] }, { files: low, above: [high] }], kind: 'metadata-only', shown: [] },
  // Below the top, t.txt differs by trunk's edit alone.
  { name: 'a stack alike at every level, whose tops delete a file that trunk edited', copies: [
    { files: low, above: [{ 't.txt': null }] }, { ...trunkCopy, files: low, above: [{ 't.txt': null }] }], kind: 'pure-rebase', shown: [] },
]

async function runCompare(s: Copies, i: number) {
  const home = join(tmpRoot, `compare-${i}`)
  const r = new Repo(join(home, 'repo'))
  mkdirSync(r.dir, { recursive: true })
  const write = async (files: Files) => {
    for (const [f, c] of Object.entries(files)) c === null ? rmSync(join(r.dir, f), { force: true }) : r.put(f, c)
    await r.jj('status') // snapshot
  }
  await r.jj('git', 'init', '--colocate')
  await r.jj('describe', '-m', 'base')
  await write({ 'old.txt': text, 't.txt': 't\n' })
  const base = await r.one('@')
  for (const [name, files] of [['trunk', { 't.txt': 'trunk\n' }], ['side', { 'old.txt': null, 'side.txt': text }], ['edits', { 'old.txt': 'edited\n' + text }]] as const) {
    await r.jj('new', pin(base), '-m', name)
    await write(files)
  }
  const names = s.copies.map((_, n) => `x ${n}`)
  await r.jj('new', pin(base), '-m', 'x')
  for (const i of s.copies[0].above?.keys() ?? []) await r.jj('new', '-m', `above ${i}`)
  await r.jj('new', pin(base), '-m', 'elsewhere')
  await diverge(r, desc('x'), names)
  for (const [n, c] of s.copies.entries()) {
    if (c.on) await r.jj('rebase', '--keep-divergent', '-s', desc(names[n]), ...c.on.flatMap(p => ['-d', desc(p)]))
    for (const [level, files] of [c.files, ...c.above ?? []].entries()) {
      await r.jj('edit', desc(names[n]) + '+'.repeat(level))
      await write(files)
    }
  }
  await r.jj('new', pin(base))

  const server = await serve(r.dir, home)
  try {
    const tab = bindTab(api, server.url + '/tab/0')
    const groups = classify(await tab.divergence())
    expect(groups.map(g => g.versions[0].length)).toEqual([names.length])
    const [group] = groups
    expect(group.versions.length).toBe(1 + (s.copies[0].above?.length ?? 0))
    const [from, to] = [0, 1].map(n => group.versions[0].findIndex(v => v.description === names[n]))
    const { union, limits, incomplete } = comparedFiles(group, await Promise.all(group.versions.flat().map(v => tab.files(v.commit_id))))
    const diffs = await compareCopies(group, from, to, limits, tab.diffRange)
    const shown = diffs.flatMap(d => parseDiffContent(d.diff).map(f => f.filePath))
    expect(shown).toEqual(s.shown)
    expect(diffs.map(d => d.level)).toEqual(s.levels ?? (s.shown.length > 0 ? [group.versions.length - 1] : []))
    expect(computeRefinedKind(group, diffs.length === 0 && incomplete ? 'unknown' : shown, union)).toBe(s.kind)
  } finally {
    server.proc.kill()
  }
}

describe.skipIf(!BIN)(`The panel's comparison on real jj (${JJ_VERSION})`, () => {
  comparisons.forEach((s, i) => test.concurrent(s.name, () => runCompare(s, i), 120_000))
})
