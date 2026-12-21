import { describe, it, expect } from 'vitest'
import { StreamError, apiErrorCode } from './api-error'
import { errorMessage } from './MessageBar.svelte'

describe('StreamError', () => {
  const text = (output: string) => new StreamError('Alias x', output).message

  it("shows jj's error, wherever the output before it ends", () => {
    expect(text('1\n2\n3\nError: the real failure is here')).toBe('Alias x failed: the real failure is here')
    expect(text('Error: early\nretrying\nError: No such remote\nHint: add one\n'))
      .toBe('Alias x failed: No such remote Hint: add one')
    expect(text("error: unexpected argument '-z' found")).toBe("Alias x failed: unexpected argument '-z' found")
  })

  it('without one, shows the last line printed', () => {
    expect(text('compiling\n\nmake: *** [all] Error 2\n\n')).toBe('Alias x failed: make: *** [all] Error 2')
    expect(text('exit status 128')).toBe('Alias x failed: exit status 128')
  })

  it('is short, however long the line', () => {
    expect(text('x'.repeat(1 << 20)).length).toBeLessThan(330)
  })

  it('carries the code', () => {
    expect(apiErrorCode(new StreamError('Alias x', 'y', 'needs_editor'))).toBe('needs_editor')
  })
})

describe('errorMessage', () => {
  it('puts the output of a streamed command in the details, unless the text has it all', () => {
    const output = 'pushing\nError: rejected'
    expect(errorMessage(new StreamError('git push', output)))
      .toEqual({ kind: 'error', text: 'git push failed: rejected', details: output })
    expect(errorMessage(new StreamError('git push', 'Error: rejected')))
      .toEqual({ kind: 'error', text: 'git push failed: rejected' })
    const long = 'x'.repeat(1000)
    expect(errorMessage(new StreamError('git push', long)).details).toBe(long)
    expect(errorMessage(new Error('boom'))).toEqual({ kind: 'error', text: 'boom' })
  })
})
