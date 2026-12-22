// Minimal ambient typings for the handful of Node APIs our tests touch
// (pm-schema.test.ts and themes.test.ts read fixture files off disk;
// keyboard-gate.test.ts scans src/ for re-spelled chord checks;
// vitest-setup.ts and warning-guard.test.ts track and test its warning hook).
// Deliberately NOT @types/node: that package (plus its undici-types
// transitive) would type-check nothing else here — vitest runs the code,
// this only has to satisfy svelte-check. Extend when a test needs more.
declare module 'node:fs' {
  export function readFileSync(path: string, encoding: 'utf8' | 'utf-8'): string
  export function readFileSync(path: string): Uint8Array
  export function existsSync(path: string): boolean
  export function readdirSync(path: string, options?: { recursive?: boolean }): string[]
  export function mkdtempSync(prefix: string): string
  export function rmSync(path: string, options?: { recursive?: boolean, force?: boolean }): void
}
declare module 'node:os' {
  export function tmpdir(): string
}
declare module 'node:child_process' {
  export function spawnSync(command: string, args: string[], options?: { encoding?: 'utf8', env?: Record<string, string | undefined> }): { status: number | null, stdout: string, stderr: string }
}
declare module 'node:async_hooks' {
  export class AsyncLocalStorage<T> {
    getStore(): T | undefined
    run<R>(store: T, fn: () => R): R
  }
}
declare module 'node:path' {
  export function join(...parts: string[]): string
}
declare const __dirname: string
