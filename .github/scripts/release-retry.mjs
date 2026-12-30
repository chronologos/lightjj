// Decides whether a timed run of release.yml may try an unpublished version
// again. Its check-version job runs this only on the timer, and only when the
// version has no tag yet; a push, or a person's re-run, never comes here.
//
// GitHub is often short of Macs: a macOS test job that gets none within 15
// minutes is cancelled, and the release with it. Nothing failed then, so the
// timer may try again. Anything else that went wrong waits for a person.
//
// It looks at the newest release run that a push to main started and every run
// since, whatever their commit: update-nix-hashes.yml commits to main without
// starting a run, and such a commit must not hide a failure before it. A new
// push does start afresh, as it always has.
//
// Tests: release-retry.test.mjs beside this file (test.yml runs them).
import { appendFileSync } from 'node:fs'
import { pathToFileURL } from 'node:url'

// Jobs whose result says nothing about the version, by their name in the API.
// The first job tests nothing: it fails when GitHub's API doesn't answer, or
// when this script says stop. The Windows trial blocks no release (test.yml).
export const FIRST_JOB = 'check-version'
export const TRIAL_JOB = 'test / go (windows-latest, unit tests, trial)'
export const PUBLISH_JOB = 'release'

// How GitHub's API shows a job that waited for a machine and never got one.
// A time-out is also "cancelled", but has a runner. A job skipped because an
// earlier one didn't pass has no runner either, and is "skipped".
const gotNoMachine = job => job.conclusion === 'cancelled' && !job.runner_id && !job.steps?.length

// Why a finished run rules out another try, or '' if it doesn't.
function objection(run, jobs) {
  const judged = jobs.filter(j => j.name !== FIRST_JOB && j.name !== TRIAL_JOB)
  const bad = judged.find(j => !['success', 'skipped'].includes(j.conclusion) && !gotNoMachine(j))
  if (bad) return `"${bad.name}" ended as "${bad.conclusion}", and not for want of a machine`
  if (run.conclusion === 'success') return ''
  // A job that got no machine ends its run as "failure". The run itself is
  // "cancelled" only when a person cancels it: release.yml's queue drops none.
  if (run.conclusion !== 'failure') return `it ended as "${run.conclusion}"`
  const explained = judged.some(gotNoMachine) || jobs.some(j => j.name === FIRST_JOB && j.conclusion !== 'success')
  return explained ? '' : 'it failed, and none of its jobs says why'
}

// runs: every release run but this one, newest first, back to the newest one
// started by a push. jobsOf(run): its jobs, from all attempts.
// → go: try again; stop: a person has to look (the run goes red).
export async function decide(runs, jobsOf) {
  const unfinished = runs.find(r => r.status !== 'completed')
  if (unfinished) return { go: false, why: `Release run ${unfinished.id} hasn't finished, so this one leaves the version to it.` }

  const seen = []
  for (const run of runs) seen.push({ run, jobs: await jobsOf(run) })

  for (const { run, jobs } of seen) {
    if (jobs.some(j => j.name === PUBLISH_JOB && j.conclusion === 'success')) {
      return { go: false, why: `Release run ${run.id} published this version, and its tag is gone since. The timer doesn't publish it a second time.` }
    }
  }
  for (const { run, jobs } of seen) {
    const why = objection(run, jobs)
    if (why) return { go: false, stop: true, why: `Release run ${run.id} needs a person: ${why}. Re-run it, or merge a fix. The timer waits for the next push to main.` }
  }
  // A first job that failed is no reason to stop, and none to go on either.
  const waiting = seen.find(({ jobs }) => jobs.some(j => j.name !== FIRST_JOB && j.name !== TRIAL_JOB && gotNoMachine(j)))
  if (!waiting) return { go: false, why: 'No release run is waiting for another try.' }
  return { go: true, why: `Trying again: a job of release run ${waiting.run.id} never got a machine, and nothing failed.` }
}

// All items of a list that GitHub's API sends in pages, one by one. A list
// that ends before its own total is an error: the missing job could be the one
// that failed.
export async function* paged(get, path, key) {
  let seen = 0
  for (let page = 1; ; page++) {
    const body = await get(`${path}${path.includes('?') ? '&' : '?'}per_page=100&page=${page}`)
    const items = body?.[key]
    if (!Array.isArray(items) || !Number.isInteger(body.total_count)) throw new Error(`Unexpected answer for ${path}`)
    yield* items
    seen += items.length
    if (seen >= body.total_count) return
    if (items.length === 0) throw new Error(`${path} ended after ${seen} of ${body.total_count}`)
  }
}

// get(path): the parsed answer of GitHub's API for a path in this repository.
export async function retry(get, ownId) {
  const runs = []
  let sawPush = false
  for await (const run of paged(get, '/actions/workflows/release.yml/runs', 'workflow_runs')) {
    if (String(run.id) === String(ownId)) continue
    // A pull request or branch that edits release.yml's triggers can add runs
    // of its own to this list.
    if (run.head_branch !== 'main' || !['push', 'schedule'].includes(run.event)) continue
    runs.push(run)
    sawPush = run.event === 'push'
    if (sawPush) break
  }
  if (!sawPush) throw new Error('Found no release run started by a push to main')
  return decide(runs, async run => {
    const jobs = []
    for await (const job of paged(get, `/actions/runs/${run.id}/jobs?filter=all`, 'jobs')) jobs.push(job)
    return jobs
  })
}

async function main() {
  const { GITHUB_API_URL, GITHUB_REPOSITORY, GITHUB_RUN_ID, GITHUB_OUTPUT, GH_TOKEN } = process.env
  const get = async path => {
    const res = await fetch(`${GITHUB_API_URL}/repos/${GITHUB_REPOSITORY}${path}`, {
      headers: { accept: 'application/vnd.github+json', authorization: `Bearer ${GH_TOKEN}` },
    })
    if (!res.ok) throw new Error(`GitHub's API answered ${res.status} for ${path}`)
    return res.json()
  }
  const { go, stop, why } = await retry(get, GITHUB_RUN_ID)
  // Escaped as GitHub's workflow commands ask, so a name can't start another.
  const text = why.replace(/%/g, '%25').replace(/\r/g, '%0D').replace(/\n/g, '%0A')
  console.log(`::${stop ? 'error' : 'notice'} title=Release::${text}`)
  appendFileSync(GITHUB_OUTPUT, `go=${go}\n`)
  if (stop) process.exitCode = 1
}

if (import.meta.url === pathToFileURL(process.argv[1] ?? '').href) await main()
