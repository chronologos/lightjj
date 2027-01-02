// Run: node --test .github/scripts/release-retry.test.mjs
import assert from 'node:assert/strict'
import { execFile, execFileSync } from 'node:child_process'
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { createServer } from 'node:http'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { test } from 'node:test'
import { FIRST_JOB, PUBLISH_JOB, TRIAL_JOB, decide, retry } from './release-retry.mjs'

const here = import.meta.dirname
const workflow = name => readFileSync(join(here, '../workflows', name), 'utf8')

// Jobs as GitHub's API shows them, cut down to the fields that are read.
const job = (name, conclusion = 'success', runner_id = 1000010433, steps = [{ name: 'Set up job' }]) => ({ name, conclusion, runner_id, steps })
const noMachine = name => job(name, 'cancelled', 0, [])
const skipped = name => job(name, 'skipped', null, [])
const first = job(FIRST_JOB)
const MAC40 = 'test / go (macos-latest, jj v0.40.0)'
const MAC48 = 'test / go (macos-latest, jj v0.48.0)'
const LINUX = ['test / frontend', 'test / go (ubuntu-latest, jj v0.40.0)', 'test / go (ubuntu-latest, jj v0.48.0)'].map(n => job(n))
const notReached = [skipped('build'), skipped(PUBLISH_JOB)]
const tests = (mac40, mac48, trial = job(TRIAL_JOB)) => [first, ...LINUX, trial, mac40, mac48]

let id = 100
const run = (event, conclusion, jobs, more = {}) => ({ id: id++, event, head_branch: 'main', status: 'completed', conclusion, jobs, ...more })
const push = (...a) => run('push', ...a)
const timed = (...a) => run('schedule', ...a)
// Newest first, as the API lists them.
const ask = (...runs) => decide(runs, async r => r.jobs)

const noMac = (make, more) => make('failure', [...tests(noMachine(MAC40), job(MAC48)), ...notReached], more)
const realFailure = make => make('failure', [...tests(job(MAC40), job(MAC48, 'failure')), ...notReached])
const idle = () => timed('success', [first, skipped('test'), ...notReached])

const goes = d => assert.equal(d.go, true, d.why)
const stops = (d, words) => { assert.deepEqual([d.go, d.stop], [false, true], d.why); assert.match(d.why, words) }
const rests = d => assert.deepEqual([d.go, !!d.stop], [false, false], d.why)

test('a job without a machine: tries again', async () => {
  // Release run 52048757003 of 1.47.0, as recorded: jj 0.40.0 got no Mac.
  goes(await ask(noMac(push)))
  goes(await ask(push('failure', [...tests(noMachine(MAC40), noMachine(MAC48)), ...notReached])))
  goes(await ask(noMac(timed), noMac(timed), noMac(push)))
  // Any machine, the later jobs' too.
  goes(await ask(push('failure', [...tests(job(MAC40), job(MAC48)), noMachine('build'), skipped(PUBLISH_JOB)])))
})

test('a test that failed: stops for a person', async () => {
  stops(await ask(realFailure(push)), /jj v0\.48\.0.*failure/)
  // Also beside a job that got no machine, and however many tries ago.
  stops(await ask(push('failure', [...tests(noMachine(MAC40), job(MAC48, 'failure')), ...notReached])), /failure/)
  stops(await ask(noMac(timed), realFailure(timed), noMac(push)), /failure/)
  // Also when a later attempt of that run got no machine: filter=all lists both.
  stops(await ask(push('failure', [...tests(job(MAC40, 'failure'), job(MAC48)), noMachine(MAC40)])), /failure/)
})

test('a time-out: stops for a person', async () => {
  // Job 157620198648, as recorded: over its 20 minutes, "cancelled" with a runner.
  stops(await ask(push('failure', [...tests(job(MAC40, 'cancelled', 1000009608), noMachine(MAC48)), ...notReached])), /cancelled/)
  stops(await ask(push('failure', [...tests(job(MAC40, 'timed_out'), job(MAC48)), ...notReached])), /timed_out/)
  stops(await ask(push('timed_out', [first])), /timed_out/)
})

test('a failure to build or to publish: stops for a person', async () => {
  const passed = tests(job(MAC40), job(MAC48))
  stops(await ask(push('failure', [...passed, job('build', 'failure'), skipped(PUBLISH_JOB)])), /build/)
  stops(await ask(push('failure', [...passed, job('build'), job(PUBLISH_JOB, 'failure')])), /release/)
})

test('cancelled by a person: stops', async () => {
  // While a test ran.
  stops(await ask(push('cancelled', [...tests(job(MAC40, 'cancelled'), noMachine(MAC48)), ...notReached])), /cancelled/)
  // While only the Macs were waited for: the jobs look like ones without a
  // machine, but GitHub ends such a run as "failure", not "cancelled".
  stops(await ask(push('cancelled', [...tests(noMachine(MAC40), noMachine(MAC48)), ...notReached])), /ended as "cancelled"/)
  // Before it began.
  stops(await ask(timed('cancelled', []), noMac(push)), /ended as "cancelled"/)
})

test('another run is waiting or going: leaves the version to it', async () => {
  for (const status of ['queued', 'pending', 'in_progress', 'waiting']) {
    rests(await ask(push(null, [], { status }), noMac(push)))
    rests(await ask(noMac(timed), push(null, [], { status })))
  }
})

test('a version that was published and withdrawn is not published again', async () => {
  const published = make => make('success', [...tests(job(MAC40), job(MAC48)), job('build'), job(PUBLISH_JOB)])
  rests(await ask(published(push)))
  rests(await ask(idle(), published(timed), noMac(push)))
  // Withdrawn after a later push had found it published.
  rests(await ask(idle(), push('success', [first, skipped('test'), ...notReached])))
})

test('the Windows trial and the first job decide nothing', async () => {
  goes(await ask(push('failure', [...tests(noMachine(MAC40), job(MAC48), job(TRIAL_JOB, 'failure')), ...notReached])))
  const apiDown = make => make('failure', [job(FIRST_JOB, 'failure'), skipped('test'), ...notReached])
  goes(await ask(apiDown(timed), noMac(push)))
  // Alone it is no reason to try: the version may have been withdrawn before.
  rests(await ask(apiDown(timed), push('success', [first, skipped('test'), ...notReached])))
  rests(await ask(apiDown(push)))
  // Red because this script said stop: the reason is still the older failure.
  const stopped = timed('failure', [job(FIRST_JOB, 'failure'), skipped('test'), ...notReached])
  stops(await ask(stopped, stopped, realFailure(push)), /jj v0\.48\.0/)
})

test('anything it does not know stops', async () => {
  stops(await ask(push('failure', [...tests(job(MAC40), job(MAC48)), ...notReached])), /none of its jobs/)
  stops(await ask(push('failure', [])), /none of its jobs/)
  stops(await ask(push('startup_failure', [])), /startup_failure/)
  stops(await ask(push('failure', tests(job(MAC40, 'stale', 0, []), job(MAC48)))), /stale/)
  stops(await ask(push('failure', tests(job(MAC40, null, 0, []), job(MAC48)))), /null/)
})

// A stand-in for GitHub's API, which pages as GitHub does.
const api = (runs, asked = []) => async path => {
  asked.push(path)
  const url = new URL(path, 'http://x')
  const [size, page] = [url.searchParams.get('per_page'), url.searchParams.get('page')].map(Number)
  const cut = all => all.slice(size * (page - 1), size * page)
  if (url.pathname === '/actions/workflows/release.yml/runs') return { total_count: runs.length, workflow_runs: cut(runs).map(({ jobs, ...r }) => r) }
  const [, runId] = url.pathname.match(/^\/actions\/runs\/(\d+)\/jobs$/)
  assert.equal(url.searchParams.get('filter'), 'all')
  const { jobs } = runs.find(r => r.id === Number(runId))
  return { total_count: jobs.length, jobs: cut(jobs) }
}

test('looks back to the newest push, past its own run, and no further', async () => {
  const own = timed(null, [], { status: 'in_progress' })
  goes(await retry(api([own, noMac(push), realFailure(push)]), String(own.id)))
  // The hash bot's commit starts no run, so the failure before it still counts,
  // whatever commit the timer is on.
  stops(await retry(api([own, noMac(timed), realFailure(push)]), String(own.id)), /failure/)
})

test('runs of a branch or a pull request that edits release.yml do not count', async () => {
  const own = timed(null, [], { status: 'in_progress' })
  const others = [
    run('pull_request', 'action_required', [], { head_branch: 'main' }), // a fork's main
    run('pull_request', null, [], { status: 'queued', head_branch: 'x' }),
    push('failure', [job('other', 'failure')], { head_branch: 'x' }),
  ]
  goes(await retry(api([own, ...others, noMac(push)]), own.id))
  stops(await retry(api([own, noMac(push, { head_branch: 'x' }), realFailure(push)]), own.id), /failure/)
})

test('reads every page', async () => {
  const own = timed(null, [], { status: 'in_progress' })
  const tries = Array.from({ length: 150 }, () => noMac(timed))
  stops(await retry(api([own, ...tries, realFailure(push)]), own.id), /failure/)
  const manyAttempts = push('failure', [...Array.from({ length: 120 }, () => noMachine(MAC40)), job(MAC40, 'failure')])
  stops(await retry(api([own, manyAttempts]), own.id), /failure/)
})

test('an answer that is cut short or makes no sense is an error', async () => {
  const own = timed(null, [], { status: 'in_progress' })
  const good = api([own, noMac(push)])
  const spoiled = (part, change) => async path => { const a = await good(path); return path.includes(part) ? change(a) : a }
  await assert.rejects(retry(spoiled('/jobs', a => ({ ...a, total_count: a.total_count + 1 })), own.id).then(d => { throw new Error(`decided: ${d.why}`) }), /ended after/)
  await assert.rejects(retry(spoiled('/jobs', () => ({ message: 'Server Error' })), own.id), /Unexpected answer/)
  await assert.rejects(retry(api([own, noMac(timed)]), own.id), /no release run started by a push to main/)
})

// The script itself, as the workflow runs it, against a local server.
async function runScript(respond) {
  const dir = mkdtempSync(join(tmpdir(), 'release-retry-'))
  const server = createServer(async (req, res) => {
    const [status, body] = await respond(req.url, req.headers).catch(e => [500, { message: e.message }])
    res.writeHead(status, { 'content-type': 'application/json' }).end(JSON.stringify(body))
  })
  await new Promise(ok => server.listen(0, '127.0.0.1', ok))
  try {
    writeFileSync(join(dir, 'out'), '')
    const env = {
      PATH: process.env.PATH, GITHUB_API_URL: `http://127.0.0.1:${server.address().port}`, GITHUB_REPOSITORY: 'o/r',
      GITHUB_RUN_ID: '1', GITHUB_OUTPUT: join(dir, 'out'), GH_TOKEN: 'fake',
    }
    const { code, stdout } = await new Promise(ok => execFile(process.execPath, [join(here, 'release-retry.mjs')], { env }, (e, stdout) => ok({ code: e ? e.code : 0, stdout })))
    return { code, stdout, output: readFileSync(join(dir, 'out'), 'utf8') }
  } finally {
    server.close()
    rmSync(dir, { recursive: true })
  }
}

test('the script answers the workflow', async () => {
  const own = timed(null, [], { id: 1, status: 'in_progress' })
  const serve = (...runs) => async (url, headers) => {
    assert.equal(headers.authorization, 'Bearer fake')
    return [200, await api([own, ...runs])(url.replace('/repos/o/r', ''))]
  }
  const yes = await runScript(serve(noMac(push)))
  assert.deepEqual([yes.code, yes.output], [0, 'go=true\n'])
  const no = await runScript(serve(realFailure(push)))
  assert.deepEqual([no.code, no.output], [1, 'go=false\n'])
  assert.match(no.stdout, /^::error title=Release::Release run \d+ needs a person/)
  const odd = await runScript(serve(push('failure', [job('a\n::set-output name=go::true', 'failure')])))
  assert.equal(odd.stdout.trim().split('\n').length, 1)
  // An error is an error, even with an answer that would say yes.
  const answer = serve(noMac(push))
  const down = await runScript(async (...a) => [502, (await answer(...a))[1]])
  assert.deepEqual([down.code, down.output], [1, ''])
})

test('refuse-published.sh: refuses a tag that exists, and an unreachable remote', () => {
  const dir = mkdtempSync(join(tmpdir(), 'refuse-published-'))
  const git = (...args) => execFileSync('git', ['-c', 'user.name=t', '-c', 'user.email=t@example.com', ...args], { cwd: dir, stdio: 'pipe' })
  const refuses = tag => {
    try { execFileSync(join(here, 'refuse-published.sh'), [tag], { cwd: dir, stdio: 'pipe' }); return false } catch { return true }
  }
  try {
    git('init', '-q')
    git('init', '-q', '--bare', 'remote')
    git('remote', 'add', 'origin', join(dir, 'remote'))
    git('commit', '-q', '--allow-empty', '-m', 'x')
    assert.equal(refuses('v1.2.3'), false)
    // Only on the remote: another run published it after this one's checkout.
    git('--git-dir', 'remote', 'fetch', '-q', '.git', 'HEAD:refs/tags/v1.2.3')
    assert.equal(refuses('v1.2.3'), true)
    assert.equal(refuses('v1.2'), false)
    rmSync(join(dir, 'remote'), { recursive: true })
    assert.equal(refuses('v1.2'), true)
  } finally {
    rmSync(dir, { recursive: true })
  }
})

// The script knows these jobs by name only, so a rename has to fail here.
test('the workflows have the names, and the rights, that this relies on', () => {
  const release = workflow('release.yml')
  const jobText = name => release.match(new RegExp(`^  ${name}:\\n((?:    .*\\n|\\n)+)`, 'm'))?.[1] ?? assert.fail(`no job ${name}`)
  for (const name of [FIRST_JOB, 'build', PUBLISH_JOB]) assert.doesNotMatch(jobText(name), /^    (name|continue-on-error):/m)
  assert.match(release, /^concurrency:\n  group: release\n  queue: max$/m)
  assert.match(jobText(FIRST_JOB), /^    permissions:\n      contents: read\n      actions: read\b.*\n    \w/m)

  const publish = jobText(PUBLISH_JOB)
  const [check, action] = ['refuse-published.sh', 'softprops/action-gh-release@'].map(s => publish.indexOf(s))
  assert.ok(check > 0 && check < action, 'the last look comes before publishing')

  const suite = workflow('test.yml')
  assert.equal(TRIAL_JOB.replace('test / ', ''), suite.match(/^    name: (.*)\n    runs-on: windows-latest\n    continue-on-error: true$/m)?.[1])
  assert.equal(suite.match(/^\s+continue-on-error:/gm).length, 1, 'another job that may fail needs a line in release-retry.mjs')
})
