import { describe, it, expect } from 'vitest'
import { render } from '@testing-library/svelte'
import MessageBar from './MessageBar.svelte'
import { cssRule } from '../testutil/css-rule'

describe('MessageBar', () => {
  it('wraps a long message instead of cutting it to one line', () => {
    // The merge view's refusal ends with what to do next; at 700px a one-line
    // ellipsis cut it at "(the other version stays i…", narrower at "Save again".
    const text = 'Not saved — f.txt changed since you opened it. Save again to overwrite it (the other version stays in jj evolog).'
    const { container } = render(MessageBar, { props: { message: { kind: 'error', text }, onDismiss: () => {} } })
    expect(container.querySelector('.message-text')!.textContent).toBe(text)
    const rule = cssRule('src/lib/MessageBar.svelte', '.message-text')
    expect(rule).not.toMatch(/white-space:\s*nowrap/)
    expect(rule).not.toMatch(/text-overflow:\s*ellipsis/)
  })
})
