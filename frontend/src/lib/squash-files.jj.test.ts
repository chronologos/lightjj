// Squash mode's file list on real jj: which paths a selection sends
// (withRenameSources over /api/files), what jj then moves, and the check for
// deleted files that are back above the squash (squash-returned.ts). Each shape
// is a fresh repo behind a lightjj server, taken through the real api client as
// App's enterSquashMode and executeSquash do. What a merge's file list calls a
// rename, and where a deletion goes, is jj's; mocks can only repeat a belief.
// Last, what Doc and Open in editor take for a changed file with several
// revisions checked (file-actions' openOwnFile).
//
// Skipped unless LIGHTJJ_BIN names a lightjj binary, with `jj` on PATH the
// version under test (see divergence-keep.jj.test.ts, which CI runs beside it).
import { describe, test, expect, afterAll } from 'vitest'
// @ts-ignore — @types/node not installed (see bundle.test.ts); vitest runs in Node
import { execFile, spawn } from 'node:child_process'
// @ts-ignore
import { mkdirSync, mkdtempSync, realpathSync, rmSync, writeFileSync } from 'node:fs'
// @ts-ignore
import { tmpdir } from 'node:os'
// @ts-ignore
import { join } from 'node:path'
import { api, effectiveId, idRevset, multiRevset, type LogEntry } from './api'
import { bindTab, getActiveBase, setActiveBase } from './tab-scope'
import { createFileActions } from './file-actions.svelte'
import { withRenameSources } from './diff-parser'
import { planReturnCheck, afterSquash, returnedFiles, withoutMovedDeletions } from './squash-returned'

declare const process: { env: Record<string, string | undefined> }
const BIN = process.env.LIGHTJJ_BIN
const JJ_ENV = { ...process.env, JJ_CONFIG: '', NO_COLOR: '1', JJ_USER: 'Test User', JJ_EMAIL: 'test@test' }
const tmpRoot: string = BIN ? realpathSync(mkdtempSync(join(tmpdir(), 'lightjj-squash-'))) : ''
afterAll(() => { if (tmpRoot) rmSync(tmpRoot, { recursive: true, force: true }) })

/** What a revision does: path → content, or null to delete it. */
type Files = Record<string, string | null>
interface Shape {
  name: string
  /** In order; `on` defaults to the one before. The working copy is an empty
   *  revision on the last, or the last itself with `wc`. */
  revs: { name: string; on?: string[]; files: Files }[]
  wc?: true
  from: string[]
  into: string
  /** The rows unticked; the list the mode offers must hold them. */
  untick?: string[]
  /** The list, where the shape is about it: `old → new` for a rename. */
  list?: string[]
  /** Revision → files that must or (null) must not be in it afterwards. */
  after: Record<string, Files>
  /** The files said to be back; none unless given. */
  back?: string[]
  /** They are back because a revision that stayed adds them again. */
  readded?: true
  /** jj says "No matching entries for paths", about deletions that do move. */
  unmatched?: true
  /** The squash leaves a conflict. */
  conflicts?: true
  /** Nothing may be asked of jj for that. */
  free?: true
}

const text = Array.from({ length: 20 }, (_, i) => `line ${i}\n`).join('')
const edited = text + 'more\n'

const shapes: Shape[] = [
  { name: 'a rename moves as a whole', revs: [
    { name: 'base', files: { 'old.txt': text } }, { name: 'x', files: { 'old.txt': null, 'new.txt': text, 'other.txt': 'o\n' } }],
    from: ['x'], into: 'base', untick: ['other.txt'], unmatched: true, list: ['old.txt → new.txt', 'other.txt'], free: true,
    after: { base: { 'old.txt': null, 'new.txt': text, 'other.txt': null }, x: { 'other.txt': 'o\n' } } },
  { name: 'an unticked file stays, though a ticked one was renamed from it', revs: [
    { name: 'base', files: { 'old.txt': text } }, { name: 'a', files: { 'old.txt': edited, 'a.txt': 'a\n' } },
    { name: 'b', files: { 'old.txt': null, 'new.txt': edited } }],
    from: ['a', 'b'], into: 'base', untick: ['old.txt'], free: true,
    after: { base: { 'old.txt': text, 'new.txt': edited, 'a.txt': 'a\n' }, a: { 'old.txt': edited }, b: { 'old.txt': null, 'new.txt': edited } } },
  { name: 'renamed twice: the first name stays with the step that is unticked', revs: [
    { name: 'base', files: { 'one.txt': text } }, { name: 'a', files: { 'one.txt': null, 'two.txt': text } },
    { name: 'b', files: { 'two.txt': null, 'three.txt': text } }],
    from: ['a', 'b'], into: 'base', untick: ['two.txt'], list: ['one.txt → two.txt', 'two.txt → three.txt'], free: true,
    after: { base: { 'one.txt': text, 'two.txt': null, 'three.txt': text }, a: { 'one.txt': null, 'two.txt': text } } },
  { name: 'renamed in one revision, edited in the next', revs: [
    { name: 'base', files: { 'old.txt': text } }, { name: 'a', files: { 'old.txt': null, 'new.txt': text, 'a.txt': 'a\n' } },
    { name: 'b', files: { 'new.txt': edited, 'b.txt': 'b\n' } }],
    from: ['a', 'b'], into: 'base', untick: ['a.txt', 'b.txt'], list: ['a.txt', 'b.txt', 'old.txt → new.txt'], free: true,
    after: { base: { 'old.txt': null, 'new.txt': edited, 'a.txt': null }, a: { 'a.txt': 'a\n' }, b: { 'b.txt': 'b\n' } } },
  { name: 'an unticked file stays, though the merge settles on the other branch\'s new name', revs: [
    { name: 'base', files: { 'old.txt': text } }, { name: 'a', files: { 'old.txt': edited, 'a.txt': 'a\n' } },
    { name: 'b', on: ['base'], files: { 'old.txt': null, 'new.txt': text } },
    { name: 'm', on: ['a', 'b'], files: { 'old.txt': null, 'new.txt': edited, 'm.txt': 'm\n' } }],
    from: ['a', 'm'], into: 'base', untick: ['new.txt', 'old.txt'],
    after: { base: { 'old.txt': text, 'new.txt': null, 'a.txt': 'a\n', 'm.txt': 'm\n' }, a: { 'old.txt': edited } } },
  // The diff of the two takes the unchecked branch in, and shows the file as
  // added under its new name: the old name's deletion was left in the merge.
  { name: 'a merge that renames a file of its unchecked branch', revs: [
    { name: 'base', files: { 'k.txt': 'k\n' } }, { name: 'a', files: { 'a.txt': 'a\n' } },
    { name: 'b', on: ['base'], files: { 'old.txt': text } },
    { name: 'm', on: ['a', 'b'], files: { 'old.txt': null, 'new.txt': text, 'm.txt': 'm\n' } }],
    from: ['a', 'm'], into: 'b', untick: ['a.txt', 'm.txt'], list: ['a.txt', 'm.txt', 'old.txt → new.txt'],
    after: { b: { 'old.txt': null, 'new.txt': text }, m: { 'old.txt': null, 'new.txt': text, 'm.txt': 'm\n' } } },
  // jj calls new.txt renamed in the merge too, from a name that is gone from it.
  { name: 'a merge that edits a file its other branch renamed', revs: [
    { name: 'base', files: { 'old.txt': text } }, { name: 'a', files: { 'a.txt': 'a\n' } },
    { name: 'b', on: ['base'], files: { 'old.txt': null, 'new.txt': text } },
    { name: 'm', on: ['a', 'b'], files: { 'new.txt': edited, 'm.txt': 'm\n' } }],
    from: ['m'], into: 'b', untick: ['m.txt'], list: ['m.txt', 'new.txt'],
    after: { b: { 'new.txt': edited }, m: { 'm.txt': 'm\n', 'new.txt': edited } } },

  { name: 'back: a merge deletes a file that only its other parent has', revs: [
    { name: 'base', files: { 'k.txt': 'k\n' } }, { name: 'a', files: { 'a.txt': 'a\n' } },
    { name: 'b', on: ['base'], files: { 'f.txt': 'f\n' } }, { name: 'm', on: ['a', 'b'], files: { 'f.txt': null } },
    { name: 'top', files: { 't.txt': 't\n' } }],
    from: ['m'], into: 'base', back: ['f.txt'], after: { base: { 'f.txt': null }, top: { 'f.txt': 'f\n' } } },
  { name: 'back: a merge and one parent, renaming the other\'s file', revs: [
    { name: 'base', files: { 'k.txt': 'k\n' } }, { name: 'a', files: { 'a.txt': 'a\n' } },
    { name: 'b', on: ['base'], files: { 'old.txt': text } }, { name: 'm', on: ['a', 'b'], files: { 'old.txt': null, 'new.txt': text } },
    { name: 'top', files: { 't.txt': 't\n' } }],
    from: ['a', 'm'], into: 'base', back: ['old.txt'], after: { base: { 'new.txt': text }, top: { 'old.txt': text, 'new.txt': text } } },
  { name: 'back: past the revision that added the file, the source being the working copy', wc: true, revs: [
    { name: 'base', files: { 'k.txt': 'k\n' } }, { name: 'add', files: { 'f.txt': 'f\n' } }, { name: 'del', files: { 'f.txt': null } }],
    from: ['del'], into: 'base', back: ['f.txt'], after: { base: { 'f.txt': null }, '@': { 'f.txt': 'f\n' } } },
  { name: 'back: only the deletion ticked', revs: [
    { name: 'base', files: { 'k.txt': 'k\n' } }, { name: 'add', files: { 'f.txt': 'f\n' } }, { name: 'del', files: { 'f.txt': null, 'd.txt': 'd\n' } }],
    from: ['del'], into: 'base', untick: ['d.txt'], back: ['f.txt'], after: { del: { 'f.txt': 'f\n', 'd.txt': 'd\n' } } },
  { name: 'back: the destination has the file, and revisions that stay delete it and add it again', revs: [
    { name: 'base', files: { 'f.txt': 'f\n' } }, { name: 'gone', files: { 'f.txt': null } },
    { name: 'again', files: { 'f.txt': 'f\n' } }, { name: 'del', files: { 'f.txt': null } }],
    from: ['del'], into: 'base', back: ['f.txt'], readded: true, after: { base: { 'f.txt': null }, again: { 'f.txt': 'f\n' }, '@': { 'f.txt': 'f\n' } } },
  { name: 'back: the destination has one of the files, and lacks the other', revs: [
    { name: 'base', files: { 'f.txt': 'f\n' } }, { name: 'gone', files: { 'f.txt': null } },
    { name: 'again', files: { 'f.txt': 'f\n', 'g.txt': 'g\n' } }, { name: 'del', files: { 'f.txt': null, 'g.txt': null } }],
    from: ['del'], into: 'base', back: ['f.txt', 'g.txt'], readded: true, after: { base: { 'f.txt': null, 'g.txt': null }, '@': { 'f.txt': 'f\n', 'g.txt': 'g\n' } } },
  { name: 'a deletion and a rename move, though jj says no path matches', unmatched: true, revs: [
    { name: 'base', files: { 'f.txt': 'f\n', 'old.txt': text } },
    { name: 'x', files: { 'f.txt': null, 'old.txt': null, 'new.txt': text, 'o.txt': 'o\n' } }],
    from: ['x'], into: 'base', untick: ['o.txt'], free: true,
    after: { base: { 'f.txt': null, 'old.txt': null, 'new.txt': text, 'o.txt': null }, x: { 'o.txt': 'o\n' } } },
  { name: 'not back: the deletion stays unticked', revs: [
    { name: 'base', files: { 'k.txt': 'k\n' } }, { name: 'add', files: { 'f.txt': 'f\n' } }, { name: 'del', files: { 'f.txt': null, 'd.txt': 'd\n' } }],
    from: ['del'], into: 'base', untick: ['f.txt'], free: true, after: { base: { 'd.txt': 'd\n' }, del: { 'f.txt': null } } },
  { name: 'not back: the destination has the file', revs: [
    { name: 'base', files: { 'f.txt': 'f\n' } }, { name: 'mid', files: { 'k.txt': 'k\n' } }, { name: 'del', files: { 'f.txt': null } }],
    from: ['del'], into: 'base', after: { base: { 'f.txt': null }, mid: { 'f.txt': null } } },
  { name: 'not back: into the merge\'s parent that has it', revs: [
    { name: 'base', files: { 'k.txt': 'k\n' } }, { name: 'a', files: { 'a.txt': 'a\n' } },
    { name: 'b', on: ['base'], files: { 'f.txt': 'f\n' } }, { name: 'm', on: ['a', 'b'], files: { 'f.txt': null } }],
    from: ['m'], into: 'b', after: { b: { 'f.txt': null }, '@': { 'f.txt': null } } },
  { name: 'not back: the revision that added it moves too', revs: [
    { name: 'base', files: { 'k.txt': 'k\n' } }, { name: 'add', files: { 'f.txt': 'f\n' } }, { name: 'del', files: { 'f.txt': null } }],
    from: ['add', 'del'], into: 'base', free: true, after: { base: { 'f.txt': null }, '@': { 'f.txt': null } } },
  { name: 'not back: a deletion moved to another branch', revs: [
    { name: 'base', files: { 'f.txt': 'f\n' } }, { name: 'side', files: { 's.txt': 's\n' } },
    { name: 'del', on: ['base'], files: { 'f.txt': null } }],
    from: ['del'], into: 'side', after: { side: { 'f.txt': null }, '@': { 'f.txt': 'f\n' } } },
  { name: 'not back: the revision above sits on another source, and had the file all along', wc: true, revs: [
    { name: 'base', files: { 'k.txt': 'k\n' } }, { name: 'add', files: { 'f.txt': 'f\n' } },
    { name: 'del', files: { 'f.txt': null } }, { name: 'x', on: ['add'], files: { 'x.txt': 'x\n' } }, { name: 'up', files: { 'u.txt': 'u\n' } }],
    from: ['del', 'x'], into: 'base', after: { up: { 'f.txt': 'f\n' } } },
  { name: 'not back: a conflict in the file says it', conflicts: true, revs: [
    { name: 'base', files: { 'k.txt': 'k\n' } }, { name: 'add', files: { 'f.txt': text } },
    { name: 'edit', files: { 'f.txt': edited } }, { name: 'del', on: ['add'], files: { 'f.txt': null } }],
    from: ['edit', 'del'], into: 'base', after: {} },
  { name: 'not back: the destination keeps the file, since another branch that moves too adds it', revs: [
    { name: 'base', files: { 'f.txt': 'f\n' } }, { name: 'gone', files: { 'f.txt': null } }, { name: 'again', files: { 'f.txt': 'f\n' } },
    { name: 'del', on: ['base'], files: { 'f.txt': null } }, { name: 'up', files: { 'u.txt': 'u\n' } }],
    from: ['again', 'del'], into: 'base', after: { base: { 'f.txt': 'f\n' }, up: { 'f.txt': 'f\n' } } },
  { name: 'not back: into a revision above', revs: [
    { name: 'base', files: { 'f.txt': 'f\n' } }, { name: 'del', files: { 'f.txt': null } }, { name: 'up', files: { 'u.txt': 'u\n' } }],
    from: ['del'], into: 'up', after: { base: { 'f.txt': 'f\n' }, up: { 'f.txt': null } } },
]

function serve(repoDir: string, home: string): Promise<{ url: string; proc: { kill(): void } }> {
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
    proc.on('error', reject)
  })
}

async function check(s: Shape, i: number) {
  const home = join(tmpRoot, String(i)), dir = join(home, 'repo')
  mkdirSync(dir, { recursive: true })
  const jj = (...args: string[]) => new Promise<string>((resolve, reject) => execFile('jj', args, { cwd: dir, env: JJ_ENV },
    (err: Error | null, stdout: string, stderr: string) => err ? reject(new Error(`jj ${args.join(' ')}: ${stderr || err.message}`)) : resolve(stdout)))
  const rev = (name: string) => name === '@' ? '@' : `description(exact:${JSON.stringify(name + '\n')})`
  await jj('git', 'init')
  for (const [n, r] of s.revs.entries()) {
    if (n === 0) await jj('describe', '-m', r.name)
    else await jj('new', '-m', r.name, ...(r.on ?? [s.revs[n - 1].name]).map(rev))
    for (const [p, c] of Object.entries(r.files)) c === null ? rmSync(join(dir, p)) : writeFileSync(join(dir, p), c)
    await jj('status') // snapshots
  }
  if (!s.wc) await jj('new', '-m', 'wc')

  const server = await serve(dir, home)
  try {
    const c = bindTab(api, server.url + '/tab/0')
    const log = await c.log('all()')
    const commit = (name: string): LogEntry['commit'] => log.find(r => r.description === name)!.commit
    const sources = s.from.map(n => effectiveId(commit(n)))
    const files = await c.files(s.from.map(n => idRevset(commit(n).commit_id)).join('|'))
    const list = files.map(f => (f.renamed_from ? f.renamed_from.join(', ') + ' → ' : '') + f.path).sort()
    if (s.list) expect(list, 'the list').toEqual(s.list)
    for (const p of s.untick ?? []) expect(files.map(f => f.path), 'a row to untick').toContain(p)
    const ticked = files.map(f => f.path).filter(p => !s.untick?.includes(p))
    const sent = withRenameSources(ticked, files)
    const plan = planReturnCheck(log, sources, commit(s.into), sent, files)
    if (s.free) expect(plan, 'a question to jj').toBeUndefined()
    const result = await c.squash(sources, effectiveId(commit(s.into)), { files: s.untick && sent })
    if (s.unmatched) {
      expect(result.warnings, 'jj\'s warning').toContain('No matching entries for paths')
      expect(withoutMovedDeletions(result, sent, files).warnings, 'the warning shown').toBeUndefined()
      // A path that no source has or touches gets the same line, and keeps it.
      const typo = await c.squash([effectiveId(commit(s.from[0]))], effectiveId(commit(s.into)), { files: ['none.txt'] })
      expect(withoutMovedDeletions(typo, ['none.txt'], files).warnings).toContain('No matching entries for paths: none.txt')
    }

    for (const [name, want] of Object.entries(s.after)) for (const [p, content] of Object.entries(want)) {
      const got = await jj('file', 'show', '-r', rev(name), `root-file:${JSON.stringify(p)}`).catch(() => null)
      expect(got, `${p} in ${name}`).toBe(content)
    }
    const count = async (revset: string) => (await jj('log', '--no-graph', '-r', revset, '-T', '"x"')).length
    expect([await count('divergent()'), await count('conflicts()') > 0], 'divergent, conflicted').toEqual([0, !!s.conflicts])
    const now = plan && afterSquash(plan, await c.log('all()'))
    if (plan) expect(now, 'the revision above, and the destination').toBeDefined()
    const back = plan && now ? await returnedFiles(c, plan, now) : { files: [], absent: true }
    expect(back.files, 'said to be back').toEqual(s.back ?? [])
    if (s.back) expect(back.absent, 'the destination had none').toBe(!s.readded)
  } finally {
    server.proc.kill()
  }
}

describe.skipIf(!BIN)('squash of some files, on real jj', () => {
  test.concurrent.each(shapes.map((s, i) => [s.name, s, i] as const))('%s', async (_name, s, i) => { await check(s, i) }, 60_000)
})

// The list of several revisions is each one's own changes. Their one diff can hold
// a file that is in none of them: here one revision renames `x.txt`, and the other
// is above an edit of it, which isn't checked.
test.skipIf(!BIN)('several checked: a file only their one diff has opens, an unchanged one does not', async () => {
  const home = join(tmpRoot, 'own'), dir = join(home, 'repo')
  mkdirSync(dir, { recursive: true })
  const jj = (...args: string[]) => new Promise<void>((resolve, reject) => execFile('jj', args, { cwd: dir, env: JJ_ENV }, (err: Error | null) => err ? reject(err) : resolve()))
  const put = async (files: Files) => {
    for (const [p, c] of Object.entries(files)) c === null ? rmSync(join(dir, p)) : writeFileSync(join(dir, p), c)
    await jj('status')
  }
  const on = (name: string) => `description(exact:${JSON.stringify(name + '\n')})`
  await jj('git', 'init')
  await jj('describe', '-m', 'base')
  await put({ 'x.txt': text, 'same.txt': 's\n' })
  await jj('new', '-m', 'renames')
  await put({ 'x.txt': null, 'y.txt': text })
  await jj('new', '-m', 'edits', on('base'))
  await put({ 'x.txt': edited })
  await jj('new', '-m', 'above')
  await put({ 'z.txt': 'z\n' })

  const server = await serve(dir, home), before = getActiveBase()
  try {
    setActiveBase(server.url + '/tab/0')
    const c = bindTab(api)
    const ids = (await c.log('all()')).filter(r => ['renames', 'above'].includes(r.description)).map(r => r.commit.commit_id)
    const revset = multiRevset(ids)
    expect((await c.files(revset)).map(f => f.path).sort(), 'the list').toEqual(['y.txt', 'z.txt'])
    expect((await c.diff(revset)).diff, 'the diff').toContain(' b/x.txt')
    const fa = createFileActions({
      getDiffTarget: () => ({ kind: 'multi', revset, commitIds: ids }),
      getMutationLock: () => undefined, getOnFileSaved: () => undefined, revealFile: () => {}, setScrollTop: () => {},
    })
    const opened: string[] = []
    for (const p of ['x.txt', 'z.txt', 'same.txt']) await fa.openOwnFile(p, 'Doc', () => opened.push(p))
    expect(opened).toEqual(['x.txt', 'z.txt'])
    expect(fa.editError).toContain('same.txt')
  } finally {
    setActiveBase(before)
    server.proc.kill()
  }
}, 60_000)
