import { expect, it, vi } from 'vitest'
import { fireEvent, render } from '@testing-library/svelte'
import DocCommentRail from './DocCommentRail.svelte'

// No undo brings a deleted comment back.
it("a double click on a comment's ✕ deletes that comment, not the next one", async () => {
  const comment = (id: string) => ({
    id, anchor: { kind: 'doc', selection: id }, body: id, author: 'you', createdAt: 1, severity: 'suggestion', kind: 'comment', from: 1, to: 2,
  })
  const session = fakeSession([comment('one'), comment('two')])
  const { container, rerender } = render(DocCommentRail, { props: { session: session.value as never } })
  const cross = () => container.querySelector('.cmt button[title="Delete"]')!
  let clock = 0
  const click = (after: number) => {
    const e = new MouseEvent('click', { bubbles: true, cancelable: true, detail: 1, clientX: 900, clientY: 200 })
    Object.defineProperty(e, 'timeStamp', { value: clock += after })
    return fireEvent(cross(), e)
  }
  await click(1000)
  await rerender({ session: session.without('one') as never })
  expect(container.querySelectorAll('.cmt')).toHaveLength(1)
  await click(600)
  expect(session.removed.mock.calls).toEqual([['one']])
  await click(1000)
  expect(session.removed.mock.calls).toEqual([['one'], ['two']])
})

function fakeSession(all: { id: string }[]) {
  const removed = vi.fn()
  const of = (comments: { id: string }[]) => ({ comments, orphanedComments: [], removeComment: removed, resolveComment: vi.fn(), addComment: vi.fn() })
  return { removed, value: of(all), without: (id: string) => of(all.filter(c => c.id !== id)) }
}
