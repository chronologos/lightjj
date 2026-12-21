// vitest-setup.ts fails a test that raises a Svelte warning. This runs that hook
// on late.fixture.ts in a child vitest and checks who gets the blame: a warning
// fired by a timer a test left behind must not fail the test that happens to be
// running when it fires, and one fired after the file's last test must not be lost.
import { afterAll, expect, test } from 'vitest'
import { spawnSync } from 'node:child_process'
import { mkdtempSync, readFileSync, rmSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'

declare const process: { execPath: string, env: Record<string, string | undefined> }

type Report = {
  testResults: {
    status: string
    message: string
    assertionResults: { title: string, status: string, failureMessages: string[] }[]
  }[]
}

const frontend = join(__dirname, '..', '..', '..')
const dir = mkdtempSync(join(tmpdir(), 'warning-guard-'))
afterAll(() => rmSync(dir, { recursive: true, force: true }))

test('a warning is blamed on the test whose work raised it', () => {
  const output = join(dir, 'report.json')
  // The child is a vitest of its own, not a worker of this one.
  const env = Object.fromEntries(Object.entries(process.env).filter(([k]) => !k.startsWith('VITEST')))
  const run = spawnSync(process.execPath, [
    join(frontend, 'node_modules', 'vitest', 'vitest.mjs'), 'run',
    '--root', frontend, '--config', join(__dirname, 'vitest.config.ts'),
    '--reporter=json', `--outputFile=${output}`,
  ], { encoding: 'utf8', env })
  expect(run.status, run.stderr).toBe(1)

  const [file] = (JSON.parse(readFileSync(output, 'utf8')) as Report).testResults
  const status = Object.fromEntries(file.assertionResults.map(t => [t.title, t.status]))
  expect(status).toEqual({
    'warns': 'failed',
    'first in group': 'failed', // its describe's beforeAll warned
    'leaves a timer': 'passed', // it had ended when its timer warned
    'innocent': 'passed', // running when that timer fired, but not its own
    'last, leaves a timer': 'passed',
  })
  expect(file.assertionResults[0].failureMessages[0]).toContain('[svelte] in_test')
  expect(file.assertionResults[1].failureMessages[0]).toContain('[svelte] in_beforeAll')
  // The file fails instead, naming the tests the late warnings came from.
  expect(file.status).toBe('failed')
  expect(file.message).toContain('[svelte] from_timer (from "leaves a timer")')
  expect(file.message).toContain('[svelte] after_last (from "last, leaves a timer")')
  expect(file.message).not.toContain('in_beforeAll')
}, 60_000)
