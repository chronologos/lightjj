/** Error from a non-2xx response. `code` is the backend's machine-readable reason
 *  where it gives one (internal/api/expect.go) — branch on it, not the message. */
export class ApiError extends Error {
  readonly status: number
  readonly code?: string
  constructor(message: string, status: number, code?: string) {
    super(message)
    this.name = 'ApiError'
    this.status = status
    this.code = code
  }
}

/** ApiError code, never the server's: an operation's answer was cut short. */
export const ANSWER_CUT = 'answer_cut'

/** An operation's answer, for whoever reads it. api.ts gives undefined for one it
 *  can't read (cut short on the way): an error, as for a read (requestAnswer),
 *  but the operation itself may well have run, so it says that. */
export function operationAnswer<T>(answer: T | undefined): T {
  if (answer === undefined) throw new ApiError('The answer was cut short — the operation may have completed (check the log)', 200, ANSWER_CUT)
  return answer
}

/** Longest text a StreamError shows; the rest is in its output. */
const STREAM_ERROR_MAX = 300

/** A streamed command (git push or fetch, an alias) that started and failed.
 *  The message names it and says what went wrong: jj's error, from the last
 *  `Error:` line on, or else the last line printed, since a command says why it
 *  stopped at the end. `output` is all it printed (at most its last 1 MiB). */
export class StreamError extends ApiError {
  readonly output: string
  constructor(what: string, output: string, code?: string) {
    const lines = output.split('\n').map(l => l.trim()).filter(Boolean)
    const at = lines.findLastIndex(l => /^error:/i.test(l))
    const why = (at < 0 ? lines.slice(-1) : lines.slice(at)).join(' ').replace(/^error:\s*/i, '')
    super(`${what} failed: ${why.length > STREAM_ERROR_MAX ? why.slice(0, STREAM_ERROR_MAX) + '…' : why}`, 200, code)
    this.name = 'StreamError'
    this.output = output
  }
}

export const apiErrorCode = (e: unknown): string | undefined => e instanceof ApiError ? e.code : undefined
