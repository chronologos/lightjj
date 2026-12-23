import { describe, it, expect } from 'vitest'
import { planReturnCheck, withoutMovedDeletions } from './squash-returned'
import { mkRevision, mkFileChange } from '../testutil/mock-api'

// What jj does, and that the warning is about moved deletions, is in
// squash-files.jj.test.ts; these are the forms a local jj there can't show.
describe('withoutMovedDeletions', () => {
  const files = [mkFileChange({ path: 'd/gone.txt', type: 'D' }), mkFileChange({ path: 'new.txt', type: 'R', renamed_from: ['old.txt'] }), mkFileChange({ path: 'x/old.txt' })]
  const sent = ['d/gone.txt', 'new.txt', 'old.txt', 'x/old.txt']
  const W = 'Warning: No matching entries for paths: ', REST = 'Rebased 1 descendant commits.'
  const shown = (names: string, rest = REST) => withoutMovedDeletions({ output: '', warnings: `${W}${names}\n${rest}` }, sent, files)

  it.each([
    ['local', 'd/gone.txt, old.txt'],
    ['over SSH', 'src/repo/d/gone.txt, src/repo/old.txt'],
    ['Windows', 'd\\gone.txt, old.txt'],
  ])('drops the line when the list shows each name as gone: %s', (_, names) => {
    expect(shown(names)).toEqual({ warnings: undefined, output: REST })
  })

  it.each([
    ['a path the list shows as changed, not gone', 'd/gone.txt, new.txt'],
    ['a path that only ends like a gone one', 'repo/x/old.txt'],
    ['a path that was not sent', 'd/gone.txt, other.txt'],
    ['a name it cannot read back', 'd/gone.txt, a, b.txt'],
  ])('keeps it for %s', (_, names) => {
    expect(shown(names).warnings).toBe(`${W}${names}\n${REST}`)
  })

  it('keeps another warning', () => {
    expect(shown('old.txt', 'Warning: something else')).toEqual({ output: '', warnings: 'Warning: something else' })
  })

  it('leaves a result without the line alone', () => {
    const r = { output: 'x', warnings: 'Warning: something else' }
    expect(withoutMovedDeletions(r, sent, files)).toBe(r)
  })
})

describe('planReturnCheck', () => {
  const commit = (id: string, ...parent_ids: string[]) => mkRevision({ change_id: 'c' + id, commit_id: 'k' + id, parent_ids })
  const del = [mkFileChange({ path: 'f', type: 'D' })]
  const plan = (into: string, log: ReturnType<typeof commit>[]) =>
    planReturnCheck(log, ['cdel'], log.find(r => r.commit.commit_id === into)!.commit, ['f'], del)
  const base = commit('base'), mid = commit('mid', 'kbase'), src = commit('del', 'kmid'), top = commit('top', 'kdel')

  it('knows the destination is below, also through a merge', () => {
    expect(plan('kbase', [top, src, mid, base])).toMatchObject({ onDest: true })
    const other = commit('other'), merge = commit('mid', 'kother', 'kbase')
    expect(plan('kbase', [top, src, merge, other, base])).toMatchObject({ onDest: true })
  })

  it('does not claim it for another branch, or when the log hides what is between', () => {
    expect(plan('kside', [top, src, mid, commit('side', 'kbase'), base])).toMatchObject({ onDest: false })
    expect(plan('kbase', [top, src, base])).toMatchObject({ onDest: false })
  })
})
