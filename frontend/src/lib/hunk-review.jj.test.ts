// Hunk review (split mode's per-hunk selection) on real jj. Each shape builds a
// commit in a fresh repo, starts a lightjj server on it, and runs what App's
// executeHunkReview runs: the diff through diff-parser, a selection, then
// planHunkSpec → the left contents read with api.fileShow → resolvePlan →
// api.splitHunks. jj then re-enters the lightjj binary as its diff editor
// (--apply-hunks, cmd/lightjj/apply_hunks.go). The unit tests pin each half
// (hunk-apply.test.ts, apply_hunks_test.go); only real jj says what each tree
// holds after `jj split` reads $right back, and the first run of this harness
// by hand found three bugs neither half's tests could see.
//
// Every shape checks:
//   - jj reports exactly the copies the shape names (no more, no fewer);
//   - the selected half (the split's first commit) holds exactly the files,
//     contents, executable bits and link targets the shape says;
//   - the change as a whole is untouched: the second commit's tree is the
//     original commit's, file for file and mode for mode;
//   - the file and the directory outside the repo that the symlink shapes
//     point at are unchanged.
// A shape whose selection no tree can hold is refused instead: the commit is
// left as it was, and nothing outside the repo changes.
//
// Skipped unless LIGHTJJ_BIN names a lightjj binary (`go build ./cmd/lightjj`),
// with `jj` on PATH the version under test. CI runs it beside
// divergence-keep.jj.test.ts, on the oldest and newest jj it supports.
import { describe, test, expect, afterAll } from 'vitest'
// @ts-ignore — @types/node not installed (see bundle.test.ts); vitest runs in Node
import { execFileSync, spawn } from 'node:child_process'
// @ts-ignore
import { chmodSync, copyFileSync, lstatSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, readlinkSync, realpathSync, renameSync, rmdirSync, rmSync, symlinkSync, unlinkSync, writeFileSync } from 'node:fs'
// @ts-ignore
import { tmpdir } from 'node:os'
// @ts-ignore
import { dirname, join } from 'node:path'
import { api } from './api'
import { bindTab } from './tab-scope'
import { parseDiffContent, settlePaths } from './diff-parser'
import { hunkKey, normalizeFileType, planHunkSpec, resolvePlan } from './hunk-apply'

declare const process: { env: Record<string, string | undefined> }
const BIN = process.env.LIGHTJJ_BIN
const JJ_ENV = { ...process.env, JJ_CONFIG: '', NO_COLOR: '1', JJ_USER: 'Test User', JJ_EMAIL: 'test@test' }
const JJ_VERSION = BIN ? execFileSync('jj', ['--version'], { env: JJ_ENV }).toString().trim() : ''
const tmpRoot = BIN ? mkdtempSync(join(realpathSync(tmpdir()), 'lightjj-hunks-')) : ''
afterAll(() => { if (tmpRoot) rmSync(tmpRoot, { recursive: true, force: true }) })
// A file outside every repo, that the symlink shapes point at: no split may
// write through a link to it.
const outside = tmpRoot && join(tmpRoot, 'outside.txt')
if (outside) writeFileSync(outside, 'outside the repo\n')
// A directory outside every repo, that the shapes with a directory link point
// at: no split may write, delete or chmod anything in it.
const outsideDir = tmpRoot && join(tmpRoot, 'outside-dir')
if (outsideDir) {
  mkdirSync(join(outsideDir, 'sub'), { recursive: true })
  writeFileSync(join(outsideDir, 'g.txt'), 'outside g\n')
  writeFileSync(join(outsideDir, 'sub', 'deep.txt'), 'deep\n')
  chmodSync(join(outsideDir, 'g.txt'), 0o640)
}
/** Every entry under p, with its mode and content or link target. */
function snapshot(p: string): string[] {
  const st = lstatSync(p)
  if (st.isSymbolicLink()) return [`${p} → ${readlinkSync(p)}`]
  if (!st.isDirectory()) return [`${p} ${st.mode.toString(8)} ${readFileSync(p, 'utf8')}`]
  return [`${p}/ ${st.mode.toString(8)}`, ...readdirSync(p).sort().flatMap((e: string) => snapshot(join(p, e)))]
}
const outsideBefore = outsideDir ? snapshot(outsideDir) : []

const jj = (dir: string, ...args: string[]): string =>
  execFileSync('jj', args, { cwd: dir, env: JJ_ENV, maxBuffer: 64 << 20, stdio: ['ignore', 'pipe', 'pipe'] }).toString()

/** path → content (and the executable bit) of every file in rev's tree. */
function tree(dir: string, rev: string): Record<string, string> {
  const out: Record<string, string> = {}
  // json(): a path may hold a newline.
  for (const p of jj(dir, 'file', 'list', '-r', rev, '-T', 'json(path) ++ "\\n"').split('\n').filter(Boolean).map(l => JSON.parse(l) as string)) {
    const content = execFileSync('jj', ['file', 'show', '-r', rev, `root-file:${JSON.stringify(p)}`], { cwd: dir, env: JJ_ENV, stdio: ['ignore', 'pipe', 'pipe'] }).toString('latin1')
    out[p] = content
  }
  // Executable bits and symlinks, which file show doesn't tell: the git diff
  // from the root names every file's mode, and gives a link's target as its
  // one added line (file show prints nothing for a link).
  for (const section of jj(dir, 'diff', '--git', '--from', 'root()', '--to', rev).split(/^(?=diff --git )/m)) {
    const m = /^diff --git a\/.* b\/(.*)\nnew file mode (\d+)/.exec(section)
    if (!m || m[2] === '100644') continue
    out[m[1]] = m[2] === '120000' ? `[120000] → ${/^@@.*\n\+(.*)$/m.exec(section)?.[1]}` : `[${m[2]}] ${out[m[1]]}`
  }
  return out
}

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

/** A file's content, `null` to remove it, or an executable / a symlink. */
type Entry = string | null | { exec: string } | { link: string }
type Files = Record<string, Entry>

function put(dir: string, files: Files) {
  for (const [p, e] of Object.entries(files)) {
    const f = join(dir, p)
    // A file or link, or the empty directory a shape's earlier entry left.
    try { unlinkSync(f) } catch { try { rmdirSync(f) } catch { /* absent */ } }
    if (e === null) continue
    mkdirSync(dirname(f), { recursive: true })
    if (typeof e === 'string') writeFileSync(f, e)
    else if ('exec' in e) { writeFileSync(f, e.exec); chmodSync(f, 0o755) }
    else symlinkSync(e.link, f)
  }
}

interface Shape {
  name: string
  before: Files
  /** Renames done before `after` is written, so jj sees them as renames. */
  renames?: [string, string][]
  /** Copies made before `after` is written. jj reports one as a copy when its
   *  source is edited in the same commit (else as an added file). */
  copies?: [string, string][]
  after: Files
  /** Whether hunk idx of the file at path (the destination of a rename) is selected. */
  pick: (path: string, idx: number) => boolean
  /** The selected half's tree, as tree() renders it. */
  first?: Record<string, string>
  /** The split is refused, with an error matching this, and changes nothing. */
  refused?: RegExp
}

let n = 0
async function review(s: Shape) {
  const home = join(tmpRoot, String(n++))
  const dir = join(home, 'repo')
  mkdirSync(dir, { recursive: true })
  jj(dir, 'git', 'init')
  put(dir, s.before)
  jj(dir, 'commit', '-m', 'base')
  for (const [a, b] of s.renames ?? []) renameSync(join(dir, a), join(dir, b))
  for (const [a, b] of s.copies ?? []) copyFileSync(join(dir, a), join(dir, b))
  put(dir, s.after)
  jj(dir, 'describe', '-m', 'target')
  const whole = tree(dir, '@')
  const changeId = jj(dir, 'log', '--no-graph', '-r', '@', '-T', 'change_id.short()').trim()
  const commitId = jj(dir, 'log', '--no-graph', '-r', '@', '-T', 'commit_id.short()').trim()
  const parentId = jj(dir, 'log', '--no-graph', '-r', '@-', '-T', 'commit_id.short()').trim()

  const server = await serve(dir, home)
  try {
    const c = bindTab(api, server.url + '/tab/0')
    // As executeHunkReview: types from the file list, lefts at the parent.
    const parsed = parseDiffContent((await c.diff(commitId)).diff)
    // A shape names the copies jj reports: one jj no longer reports would
    // pass without testing it, and the planner leaves a copy out by deleting
    // it, which is right only because jj reports a copy for an added file
    // alone (the overwrite shape below pins that).
    expect(parsed.filter(f => f.copySource).map(f => [f.copySource, f.filePath]), 'the copies jj reports').toEqual(s.copies ?? [])
    const files = await c.files(commitId)
    const selected = new Set<string>()
    for (const f of parsed) f.hunks.forEach((_, i) => { if (s.pick(f.filePath, i)) selected.add(hunkKey(f.filePath, i)) })
    const plan = planHunkSpec(parsed, selected, p => normalizeFileType(files.find(f => f.path === p)?.type ?? 'M'))
    expect(plan.partials.length + plan.resolved.length, 'the selection leaves something out').toBeGreaterThan(0)
    const lefts = new Map<string, string>()
    for (const p of plan.partials.filter(p => !p.leftIsEmpty)) lefts.set(p.leftPath, (await c.fileShow(parentId, p.leftPath)).content)
    const split = c.splitHunks(changeId, resolvePlan(plan, lefts), 'target', { [changeId]: commitId })
    if (s.refused) await expect(split, 'the split').rejects.toThrow(s.refused)
    else await split
  } finally {
    server.proc.kill()
  }
  expect(readFileSync(outside, 'utf8'), 'the file a link points at').toBe('outside the repo\n')
  expect(snapshot(outsideDir), 'the directory a link points at').toEqual(outsideBefore)
  if (s.refused) {
    expect(jj(dir, 'log', '--no-graph', '-r', changeId, '-T', 'commit_id.short()').trim(), 'the commit').toBe(commitId)
    return
  }

  // The selected half keeps the change id; the rest is its one child.
  const rest = jj(dir, 'log', '--no-graph', '-r', `${changeId}+`, '-T', 'commit_id').trim()
  expect(jj(dir, 'log', '--no-graph', '-r', changeId, '-T', 'description').trim(), 'the selected half').toBe('target')
  expect(tree(dir, changeId), 'the selected half').toEqual(s.first)
  expect(tree(dir, rest), 'the whole change, after the split').toEqual(whole)
}

const lines = (k: number, f = (i: number) => `line ${i}`) => Array.from({ length: k }, (_, i) => f(i)).join('\n') + '\n'
/** s with the lines at the given (0-based) indexes replaced. */
const edit = (s: string, m: Record<number, string>) => s.split('\n').map((l, i) => m[i] ?? l).join('\n')
const base = lines(30)
const both = edit(base, { 1: 'CHANGED 1', 25: 'CHANGED 25' })
const firstEdit = edit(base, { 1: 'CHANGED 1' })
const first = (_p: string, i: number) => i === 0
const headerLines = '\nnew file mode 100644\nindex 1..2\n--- /dev/null\n+++ b/f.txt'
const f0 = (p: string, i: number) => p === 'f.txt' && i === 0
const crlf = (s: string) => s.replace(/\n/g, '\r\n')
const tabbed = lines(30, i => `\tx${i}\t= ${i}`)
const dashes = lines(30, i => `-- c${i}`)
const blanks = lines(30, i => i % 3 ? '' : `l${i}`)
const slashes = lines(30, i => `\\ No newline at end of file ${i}`)

const shapes: Shape[] = [
  { name: 'first of two hunks', before: { 'f.txt': base }, after: { 'f.txt': both }, pick: first, first: { 'f.txt': firstEdit } },
  { name: 'second of two hunks', before: { 'f.txt': base }, after: { 'f.txt': both }, pick: (_p, i) => i === 1,
    first: { 'f.txt': edit(base, { 25: 'CHANGED 25' }) } },
  { name: 'CRLF line endings', before: { 'f.txt': crlf(base) }, after: { 'f.txt': crlf(both) }, pick: first, first: { 'f.txt': crlf(firstEdit) } },
  { name: 'tabs', before: { 't.go': tabbed }, after: { 't.go': edit(tabbed, { 2: '\tCH\t1', 26: '\tCH\t2' }) }, pick: first,
    first: { 't.go': edit(tabbed, { 2: '\tCH\t1' }) } },
  { name: 'lines that look like diff headers', before: { 'q.sql': dashes }, after: { 'q.sql': edit(dashes, { 2: '++ x', 26: '--- y' }) },
    pick: (_p, i) => i === 1, first: { 'q.sql': edit(dashes, { 26: '--- y' }) } },
  { name: 'lines that look like no-newline markers', before: { 'b.txt': slashes }, after: { 'b.txt': edit(slashes, { 1: '\\ A', 28: '\\ B' }) },
    pick: first, first: { 'b.txt': edit(slashes, { 1: '\\ A' }) } },
  { name: 'empty lines', before: { 'e.txt': blanks }, after: { 'e.txt': edit(blanks, { 1: 'A', 28: 'B' }) }, pick: first,
    first: { 'e.txt': edit(blanks, { 1: 'A' }) } },
  { name: 'a path with a leading dash and non-ASCII', before: { '-dash é.txt': base }, after: { '-dash é.txt': both }, pick: first,
    first: { '-dash é.txt': firstEdit } },
  { name: 'an added file left out', before: { 'f.txt': base }, after: { 'f.txt': both, 'new.txt': 'hello\n' },
    pick: (p, i) => p === 'f.txt' && i === 0, first: { 'f.txt': firstEdit } },
  { name: 'a deletion left out', before: { 'f.txt': base, 'gone.txt': 'bye\n' }, after: { 'f.txt': both, 'gone.txt': null },
    pick: (p, i) => p === 'f.txt' && i === 0, first: { 'f.txt': firstEdit, 'gone.txt': 'bye\n' } },
  { name: 'a symlink turned into a file, left out', before: { l: { link: 'target' }, 'f.txt': base }, after: { l: 'now a file\n', 'f.txt': both },
    pick: (p, i) => p === 'f.txt' && i === 0, first: { 'f.txt': firstEdit, l: '[120000] → target' } },
  // The executable bit goes with the file's content: a file left out whole
  // keeps its old mode (it went into the selected half), one partly selected
  // takes the new one.
  { name: 'a file made executable, left out', before: { 'x.sh': base, 'f.txt': base }, after: { 'x.sh': { exec: both }, 'f.txt': both },
    pick: (p, i) => p === 'f.txt' && i === 0, first: { 'f.txt': firstEdit, 'x.sh': base } },
  { name: 'a file made executable, partly selected', before: { 'x.sh': base }, after: { 'x.sh': { exec: both } }, pick: first,
    first: { 'x.sh': `[100755] ${firstEdit}` } },
  { name: 'an executable made plain, left out', before: { 'x.sh': { exec: base }, 'f.txt': base }, after: { 'x.sh': both, 'f.txt': both },
    pick: (p, i) => p === 'f.txt' && i === 0, first: { 'f.txt': firstEdit, 'x.sh': `[100755] ${base}` } },
  // A rename with edits: $left has the source, $right the destination, and
  // the hunks are numbered against the source.
  { name: 'a renamed file, partly selected', before: { 'old.txt': base }, renames: [['old.txt', 'new.txt']], after: { 'new.txt': both },
    pick: first, first: { 'new.txt': firstEdit } },
  { name: 'a renamed file, left out', before: { 'old.txt': base, 'f.txt': base }, renames: [['old.txt', 'new.txt']],
    after: { 'new.txt': both, 'f.txt': both }, pick: (p, i) => p === 'f.txt' && i === 0, first: { 'f.txt': firstEdit, 'old.txt': base } },
  // A copy with edits: a new file that jj reports as a copy of a file the
  // commit also edits. $left lacks the copy; its hunks are numbered against
  // the source, which keeps its own entry and selection.
  { name: 'a copied file, left out', before: { 'src.txt': base }, copies: [['src.txt', 'cp.txt']],
    after: { 'src.txt': both, 'cp.txt': edit(base, { 10: 'COPY 10' }) }, pick: (p, i) => p === 'src.txt' && i === 0,
    first: { 'src.txt': firstEdit } },
  { name: 'a copied file, partly selected', before: { 'src.txt': base }, copies: [['src.txt', 'cp.txt']],
    after: { 'src.txt': edit(base, { 10: 'SRC 10' }), 'cp.txt': both }, pick: (p, i) => p === 'src.txt' || i === 0,
    first: { 'src.txt': edit(base, { 10: 'SRC 10' }), 'cp.txt': firstEdit } },
  // A file overwritten with the content of a file the commit edits: jj reports
  // it as modified, not as a copy, so leaving it out restores it.
  { name: 'a file overwritten with an edited file\'s content, left out', before: { 'src.txt': base, 'g.txt': lines(30, i => `g ${i}`) },
    after: { 'src.txt': both, 'g.txt': edit(base, { 10: 'G 10' }) }, pick: (p, i) => p === 'src.txt' && i === 0,
    first: { 'src.txt': firstEdit, 'g.txt': lines(30, i => `g ${i}`) } },
  // A symlink in $right, left out: removed or put back as $left had it.
  // Its target outside the repo is never written through.
  { name: 'a symlink retargeted, left out', before: { l: { link: 't1' }, 'f.txt': base }, after: { l: { link: outside }, 'f.txt': both },
    pick: (p, i) => p === 'f.txt' && i === 0, first: { 'f.txt': firstEdit, l: '[120000] → t1' } },
  { name: 'a symlink added, left out', before: { 'f.txt': base }, after: { l: { link: outside }, 'f.txt': both },
    pick: (p, i) => p === 'f.txt' && i === 0, first: { 'f.txt': firstEdit } },
  { name: 'a file turned into a symlink, left out', before: { l: 'a file\n', 'f.txt': base }, after: { l: { link: outside }, 'f.txt': both },
    pick: (p, i) => p === 'f.txt' && i === 0, first: { 'f.txt': firstEdit, l: 'a file\n' } },
  // A path that changes kind, with a path beneath it: jj lists the old entry
  // and the new one, the shallower first, and leaving both out puts the old
  // one back only once the new directory is emptied.
  { name: 'a symlink turned into a directory, left out', before: { d: { link: outsideDir }, 'f.txt': base },
    after: { d: null, 'd/g.txt': 'new\n', 'f.txt': both }, pick: f0, first: { 'f.txt': firstEdit, d: `[120000] → ${outsideDir}` } },
  { name: 'a file turned into a directory, left out', before: { d: 'a file\n', 'f.txt': base },
    after: { d: null, 'd/g.txt': 'new\n', 'f.txt': both }, pick: f0, first: { 'f.txt': firstEdit, d: 'a file\n' } },
  // The new directory holds a subdirectory, which the deletes must remove too.
  { name: 'a symlink turned into a directory with a subdirectory, left out', before: { d: { link: outsideDir }, 'f.txt': base },
    after: { d: null, 'd/a/b.txt': 'new\n', 'd/c.txt': 'new\n', 'f.txt': both }, pick: f0,
    first: { 'f.txt': firstEdit, d: `[120000] → ${outsideDir}` } },
  { name: 'a file turned into a directory with a subdirectory, left out', before: { d: 'a file\n', 'f.txt': base },
    after: { d: null, 'd/a/b.txt': 'new\n', 'f.txt': both }, pick: f0, first: { 'f.txt': firstEdit, d: 'a file\n' } },
  // Leaving the file out but keeping a file of the subdirectory is a selection
  // no tree can hold (d a file, and d/a/b.txt beneath it): refused.
  { name: 'a file turned into a directory with a subdirectory, a file beneath kept', before: { d: 'a file\n', 'f.txt': base },
    after: { d: null, 'd/a/b.txt': 'new\n', 'd/a/c.txt': 'new\n', 'f.txt': both }, pick: (p, i) => f0(p, i) || p === 'd/a/b.txt',
    refused: /directory not empty/ },
  { name: 'a directory turned into a symlink, left out', before: { 'd/g.txt': 'old\n', 'f.txt': base },
    after: { 'd/g.txt': null, d: { link: outsideDir }, 'f.txt': both }, pick: f0, first: { 'f.txt': firstEdit, 'd/g.txt': 'old\n' } },
  // Keeping the link but leaving out a deletion beneath it is a selection no
  // tree can hold (d is a link, and d/g.txt a file): refused, whether the link
  // points out of the repo or at a directory of it, which would otherwise
  // take the old d/g.txt's content as x/g.txt's.
  { name: 'a directory turned into a symlink out of the repo, link kept, a deletion beneath left out',
    before: { 'd/g.txt': 'old\n', 'f.txt': base }, after: { 'd/g.txt': null, d: { link: outsideDir }, 'f.txt': both },
    pick: (p, i) => f0(p, i) || p === 'd', refused: /a parent directory is a symlink/ },
  { name: 'a directory turned into a symlink in the repo, link kept, a deletion beneath left out',
    before: { 'd/g.txt': 'old d/g\n', 'x/g.txt': 'x g\n', 'f.txt': base },
    after: { 'd/g.txt': null, d: { link: 'x' }, 'x/g.txt': 'x g NEW\n', 'f.txt': both },
    pick: (p, i) => f0(p, i) || p === 'd' || p === 'x/g.txt', refused: /a parent directory is a symlink/ },
  // jj writes a path raw in the diff, a newline included.
  { name: 'a path holding a newline, partly selected', before: { 'x\ny': base }, after: { 'x\ny': both }, pick: first,
    first: { 'x\ny': firstEdit } },
  { name: 'a renamed path holding a newline, partly selected', before: { 'r\nold': base }, renames: [['r\nold', 'r\nnew']],
    after: { 'r\nnew': both }, pick: first, first: { 'r\nnew': firstEdit } },
  // Lines like a header's own in the path, around the name of another file.
  { name: 'an added path holding header lines, next to the file they name, left out', before: { 'f.txt': base },
    after: { 'f.txt': both, [`f.txt${headerLines}`]: 'hello\n' }, pick: f0, first: { 'f.txt': firstEdit } },
  { name: 'an edited path holding header lines, next to the file they name, partly selected',
    before: { 'f.txt': base, [`f.txt${headerLines}`]: base }, after: { 'f.txt': both, [`f.txt${headerLines}`]: both },
    pick: (p, i) => p !== 'f.txt' && i === 0, first: { 'f.txt': base, [`f.txt${headerLines}`]: firstEdit } },
  { name: 'an added path holding a newline, left out', before: { 'f.txt': base }, after: { 'f.txt': both, 'n\nindex 1': 'hello\n' },
    pick: f0, first: { 'f.txt': firstEdit } },
]

// A merge that takes a file from one parent under a new name, when the other
// parent renamed or deleted it. jj writes the two names in the `diff --git` line
// and a new file under it, with no `rename from`, so only the header's end says
// where one name stops and the other starts. Hunk review of a merge keeps or
// leaves out whole files, by these names, through api.split.
const merged: { name: string; from: string; to: string; deleted?: true; after?: string; unpaired?: true }[] = [
  { name: 'ordinary names', from: 'old.txt', to: 'new.txt' },
  { name: 'the old name in a directory "x b"', from: 'x b/old.txt', to: 'new.txt' },
  { name: 'the new name in a directory "x b"', from: 'old.txt', to: 'x b/new.txt' },
  { name: 'a newline in both names', from: 'o\nld', to: 'n\new' },
  { name: 'a first line that also fits one file', from: 'q b/q b/q', to: 'q' },
  { name: 'a binary file the other parent deleted', from: 'x b/old', to: 'x b/new', deleted: true, after: '\0\x01' + base },
  // jj pairs an empty file with one that is gone only in a directory its parent doesn't have.
  { name: 'an empty file, the other parent deleted one', from: 'x b/old', to: 'x b/new', deleted: true, after: '', unpaired: true },
  { name: 'an empty file, its whole directory moved', from: 'dir/e', to: 'moved/e', deleted: true, after: '' },
  // The diff leaves these names open; the file list settles them.
  { name: 'an empty file moved out of a directory "x b"', from: 'x b/e', to: 'moved/e', deleted: true, after: '' },
  { name: 'an empty file moved into a directory "x b"', from: 'dir/e', to: 'x b/n\new/e', deleted: true, after: '' },
]

async function splitMerge(s: typeof merged[number]) {
  const home = join(tmpRoot, String(n++))
  const dir = join(home, 'repo')
  mkdirSync(dir, { recursive: true })
  const id = (rev: string) => jj(dir, 'log', '--no-graph', '-r', rev, '-T', 'commit_id.short()').trim()
  const before = s.deleted ? s.after! : base
  const after = s.after ?? both
  jj(dir, 'git', 'init')
  put(dir, { [s.from]: before, 'k.txt': 'k\n' })
  const root = id('@')
  jj(dir, 'new', root)
  put(dir, { 'a.txt': 'a\n' })
  const keeps = id('@')
  jj(dir, 'new', root)
  put(dir, { [s.from]: null, ...(s.deleted ? {} : { [s.to]: before }) })
  const renames = id('@')
  jj(dir, 'new', keeps, renames, '-m', 'target')
  put(dir, { [s.to]: after, 'k.txt': 'k edited\n' })
  const commitId = id('@')
  const changeId = jj(dir, 'log', '--no-graph', '-r', '@', '-T', 'change_id.short()').trim()

  const server = await serve(dir, home)
  try {
    const c = bindTab(api, server.url + '/tab/0')
    const files = await c.files(commitId)
    const parsed = settlePaths(parseDiffContent((await c.diff(commitId)).diff), files)
    expect(parsed.map(f => f.filePath).sort(), 'the diff\'s names').toEqual(files.map(f => f.path).sort())
    const file = parsed.find(f => f.filePath !== 'k.txt')!
    expect(file.filePath).toBe(s.to)
    expect(file.header.startsWith(`diff --git a/${s.unpaired ? s.to : s.from} b/${s.to}\nnew file mode `), 'the names jj pairs').toBe(true)
    await c.split(changeId, [file.filePath], undefined, { [changeId]: commitId }, 'target')
  } finally {
    server.proc.kill()
  }
  expect(tree(dir, changeId), 'the selected half').toEqual({ 'a.txt': 'a\n', 'k.txt': 'k\n', [s.to]: after })
}

describe.skipIf(!BIN)(`Hunk review on real jj (${JJ_VERSION})`, () => {
  for (const s of shapes) test(s.name, () => review(s), 60_000)
  for (const s of merged) test(`a merge's file under a new name: ${s.name}`, () => splitMerge(s), 60_000)
})
