import { describe, it, expect } from 'vitest'
import { groupTabs, tabGroupKey, colorFor, renumberedTabs } from './tab-groups'
import type { TabInfo } from './api'

const t = (id: string, extra: Partial<TabInfo> = {}): TabInfo =>
  ({ id, kind: 'repo', name: 'x', path: '/p' + id, ...extra })

describe('groupTabs', () => {
  it('groups tabs sharing repoRoot; key/label/tabs reflect the group', () => {
    const tabs = [
      t('0', { path: '/x/proj', repoRoot: '/x/proj', wsName: 'default' }),
      t('1', { path: '/x/proj-ws', repoRoot: '/x/proj', wsName: 'feature' }),
    ]
    const g = groupTabs(tabs)
    expect(g).toHaveLength(1)
    expect(g[0].key).toBe('/x/proj')
    expect(g[0].label).toBe('proj')
    expect(g[0].tabs).toHaveLength(2)
  })

  it('missing repoRoot falls back to path — each tab is its own group', () => {
    const g = groupTabs([t('0'), t('1')])
    expect(g).toHaveLength(2)
    expect(g[0].key).toBe('/p0')
    expect(g[1].key).toBe('/p1')
  })

  it('preserves first-seen order for interleaved [A, B, A]', () => {
    const g = groupTabs([
      t('0', { repoRoot: '/rA' }),
      t('1', { repoRoot: '/rB' }),
      t('2', { repoRoot: '/rA' }),
    ])
    expect(g.map(x => x.key)).toEqual(['/rA', '/rB'])
    expect(g[0].tabs).toHaveLength(2)
  })

  it('marks a group stale if any member tab is stale', () => {
    const g = groupTabs([
      t('0', { repoRoot: '/r' }),
      t('1', { repoRoot: '/r', stale: true }),
    ])
    expect(g[0].stale).toBe(true)
  })
})

describe('tabGroupKey', () => {
  it('is repoRoot when set, else path', () => {
    expect(tabGroupKey(t('0', { repoRoot: '/r' }))).toBe('/r')
    expect(tabGroupKey(t('0'))).toBe('/p0')
  })
})

describe('colorFor', () => {
  it('is stable and in [0, 8)', () => {
    expect(colorFor('/r')).toBe(colorFor('/r'))
    expect(colorFor('/x')).toBeGreaterThanOrEqual(0)
    expect(colorFor('/x')).toBeLessThan(8)
  })
})

describe('renumberedTabs', () => {
  const tab = (id: string, path: string, host?: string): TabInfo => ({ id, kind: 'repo', name: 'x', path, host })

  it('is empty while every id still names its workspace', () => {
    const tabs = [tab('0', '/r'), tab('1002', '/r-b')]
    expect(renumberedTabs(tabs, [...tabs, tab('1003', '/r-c')]).size).toBe(0)
  })

  // A restart gives every tab but the launch tab a new id.
  it('maps each id whose workspace moved to its new id', () => {
    const before = [tab('0', '/r'), tab('1002', '/r-b'), tab('1003', '/r-c')]
    const after = [tab('0', '/r'), tab('2001', '/r-b'), tab('2002', '/r-c')]
    expect([...renumberedTabs(before, after)]).toEqual([['1002', '2001'], ['1003', '2002']])
  })

  it('maps an id to null when its workspace is no longer open', () => {
    const before = [tab('0', '/r'), tab('1001', '/r-a'), tab('1002', '/r-b')]
    expect([...renumberedTabs(before, [tab('0', '/r'), tab('2001', '/r-b')])]).toEqual([['1001', null], ['1002', '2001']])
    // The launch tab of a restart with another -R
    expect([...renumberedTabs([tab('0', '/r')], [tab('0', '/other')])]).toEqual([['0', null]])
  })

  // Two `--remote` sessions on different hosts can serve one path on one address.
  it('tells the same path on two hosts apart', () => {
    const before = [tab('0', '/r', 'u@a'), tab('1001', '/r-b', 'u@a')]
    const after = [tab('0', '/r', 'u@b'), tab('2001', '/r-b', 'u@b')]
    expect([...renumberedTabs(before, after)]).toEqual([['0', null], ['1001', null]])
  })
})
