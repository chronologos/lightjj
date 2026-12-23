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

/** ApiError code: an operation was sent, and its answer was cut short or never
 *  came (connection lost, timed out). Whether it ran isn't known, so whoever
 *  handles it claims neither. The server sends it too, for a request it has run
 *  before and whose answer it no longer has (internal/api/once.go). */
export const ANSWER_CUT = 'answer_cut'

/** What an ANSWER_CUT error says. `status`: 200 when an answer began, 408 when
 *  the wait for one ended, 0 when the connection did. `outcome`: what may have
 *  become of the operation, where that isn't only "completed". */
export const answerCut = (why: string, status: number, outcome = 'have completed') =>
  new ApiError(`${why} — the operation may ${outcome} (check the log)`, status, ANSWER_CUT)

export const CONNECTION_LOST = 'The connection was lost before an answer came'

/** An operation's answer, for whoever reads it. api.ts gives undefined for one it
 *  can't read (cut short on the way): an error, as for a read (request),
 *  but the operation itself may well have run, so it says that. */
export function operationAnswer<T>(answer: T | undefined): T {
  if (answer === undefined) throw answerCut('The answer was cut short', 200)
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

/** A read that failed without lightjj saying anything about what was asked for:
 *  the connection was lost, the wait ended, the answer was cut short, or it was
 *  refused because of a restart, a closed tab or a gateway in between. What the
 *  page already shows is then as good as it was, so it stays (keepValueOnError);
 *  a real answer, such as a revset jj rejects, replaces it. */
export const noAnswer = (e: unknown): boolean => !(e instanceof ApiError)
  || e.status >= 502 || e.code === 'server_restarted' || e.code === 'tab_not_open'

export const apiErrorCode = (e: unknown): string | undefined => e instanceof ApiError ? e.code : undefined
