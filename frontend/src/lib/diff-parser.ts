// Diff parsing utilities — extracts structured data from unified diff output

import type { FileChange } from './api'

export interface DiffLine {
  type: 'add' | 'remove' | 'context' | 'header'
  /** Display-ready: tabs expanded to spaces (issue #9). */
  content: string
  /** Original line including diff marker — only set when it differs from
   *  content (i.e., line had tabs). Write-back paths must prefer this. */
  raw?: string
}

export interface DiffHunk {
  header: string
  oldStart: number  // line number where this hunk starts in the old file
  newStart: number  // line number where this hunk starts in the new file
  newCount: number  // number of lines in the new file version
  lines: DiffLine[]
}

export interface DiffFile {
  header: string
  filePath: string
  // Source path of a rename (from `rename from <path>` in the git-diff header).
  // jj emits it for pure renames AND rename-with-edits (verified on jj 0.45:
  // `rename from/to` then `index`/`---`/`+++`/hunks); a rewrite too dissimilar
  // to be detected as a rename decomposes into separate D+A entries instead,
  // and a new file resembling one that stays is a copy (copySource below).
  // Paths are raw (jj does not C-quote spaces/quotes/tabs/non-ASCII). Display
  // + write-back only — filePath (the destination) stays the identity. Used by
  // the header's `old → new`, by hunk review's planner (hunk-apply.ts: the
  // left content lives at the source), and by Discard to pass BOTH paths to
  // `jj restore -c`: dest-only would delete the new path without restoring the
  // source, turning the rename into a delete.
  sourcePath?: string
  // Source path of a copy (from `copy from <path>`). jj (0.40 through 0.48)
  // reports an ADDED file that resembles a file modified in the same commit as
  // a copy of it: `copy from`/`copy to`, with hunks numbered against the
  // source. Unlike a rename the source stays, with its own diff entry, so this
  // is NOT sourcePath: Discard and file-level split take the destination
  // alone. Read by hunk review's planner (hunk-apply.ts), for the left
  // content of a partly selected copy, and by DiffFileView, for ImageDiff's
  // before side.
  copySource?: string
  hunks: DiffHunk[]
  // `old mode`/`new mode` of the git header: an executable bit set or cleared,
  // or a file turned into a symlink (120000). A mode-only change has no hunks.
  modeChange?: { from: string; to: string }
  // The new side is a symlink (mode 120000): its "content" is the link's
  // target, which `jj file show` doesn't print, and no editor can write.
  symlink?: boolean
  // The header fits several names, and filePath is none of them: it is the
  // header's own text for both, "OLD b/NEW", which settlePaths replaces once the
  // file list tells which one is meant. Until then nothing may write by it.
  pathUnclear?: true
  // True when the file has 0 hunks and the header carries a binary marker
  // (jj-style "Binary file differs" or git-style "Binary files a/x and b/x
  // differ"). Detected once at parse time so DiffFileView can render a
  // placeholder instead of an empty body.
  isBinary: boolean
}

export function expandTabs(s: string, width = 4): string {
  if (!s.includes('\t')) return s
  let out = ''
  let col = 0
  for (const ch of s) {
    if (ch === '\t') {
      const n = width - (col % width)
      out += ' '.repeat(n)
      col += n
    } else {
      out += ch
      col++
    }
  }
  return out
}

// Multiline so the marker matches as its own header line, not mid-string. Its
// paths may hold newlines (jj writes them raw), so the marker may span lines.
const MODE_CHANGE_RE = /\nold mode ([0-7]+)\nnew mode ([0-7]+)(?:\n|$)/
const SYMLINK_RE = /\n(?:new mode|new file mode|index [0-9a-f]+\.\.[0-9a-f]+) 120000(?:\n|$)/
const BINARY_MARKER_RE = /^(?:Binary files (?:a\/|\/dev\/null)[\s\S]*? and (?:b\/|\/dev\/null)[\s\S]*? differ|Binary file differs)$/m

export function parseDiffContent(raw: string): DiffFile[] {
  if (!raw) return []

  const files: DiffFile[] = []
  const lines = raw.split('\n')
  // jj's `diff --tool :git` output is newline-terminated; split() leaves a
  // trailing '' that would otherwise fall through to the hunk branch as a
  // phantom `{type:'context', content:''}` line in the LAST hunk of the LAST
  // file — newCount over-counts by 1, hunkIndexForLine maps one line past the
  // hunk into it, and context-expand's trailing-gap boundary shifts. A real
  // hunk line is never the empty string (every content line carries a
  // ` `/`+`/`-` prefix), so dropping it is unconditionally safe. (`!raw`
  // already returned above, so `lines` is non-empty.)
  if (lines[lines.length - 1] === '') lines.pop()
  let currentFile: DiffFile | null = null
  let currentHunk: DiffHunk | null = null

  for (const line of lines) {
    if (line.startsWith('diff --git') || line.startsWith('=== ') || line.startsWith('Modified ') || line.startsWith('Added ') || line.startsWith('Deleted ') || line.startsWith('Copied ') || line.startsWith('Renamed ')) {
      // jj uses different diff headers than git
      currentFile = { header: line, filePath: '', hunks: [], isBinary: false }
      files.push(currentFile)
      currentHunk = null
    } else if (line.startsWith('@@')) {
      const hunkMatch = line.match(/^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,(\d+))? @@/)
      currentHunk = {
        header: line,
        oldStart: hunkMatch ? parseInt(hunkMatch[1]) : 1,
        newStart: hunkMatch ? parseInt(hunkMatch[2]) : 1,
        newCount: hunkMatch ? parseInt(hunkMatch[3] ?? '1') : 1,
        lines: [],
      }
      if (currentFile) {
        currentFile.hunks.push(currentHunk)
      } else {
        currentFile = { header: '(unknown file)', filePath: '(unknown file)', hunks: [currentHunk], isBinary: false }
        files.push(currentFile)
      }
    } else if (!currentHunk && (line.startsWith('---') || line.startsWith('+++'))) {
      // File markers — attach to current file header. Gated on !currentHunk:
      // real `---`/`+++` markers only appear between `diff --git` and the
      // first `@@`. Inside a hunk, a removed line whose CONTENT starts with
      // `--` (C/JS `--x`, Lua/SQL/Haskell `--` comments) renders as `---…`
      // and would otherwise be silently swallowed into the header — losing
      // the diff row and skewing the newCount reconciliation below.
      // Safe because every file-header branch above resets currentHunk=null,
      // so by the time `---`/`+++` arrive between files it's always null.
      // (Combined-diff `@@@` headers never match the `@@` regex and were
      // already unparsed; this gate doesn't change that.)
      if (currentFile) {
        currentFile.header += '\n' + line
      }
    } else if (currentFile && line.startsWith('rename from ')) {
      currentFile.sourcePath = line.slice('rename from '.length)
      currentFile.header += '\n' + line
    } else if (currentFile && line.startsWith('copy from ')) {
      currentFile.copySource = line.slice('copy from '.length)
      currentFile.header += '\n' + line
    } else if (currentHunk && line.startsWith('\\')) {
      // `\ No newline at end of file` — metadata, not a content line. Would
      // otherwise fall into the hunk branch as a context line and inflate
      // newCount → wrong context-expand gap boundaries. (Only ever inside a
      // hunk: before the first, a line starting with `\` is part of a path.)
    } else if (currentHunk) {
      // Expand tabs in the SOURCE portion (after the +/-/space marker) for
      // display. CSS tab stops are measured from the block's content edge, so
      // the gutter width eats into the first tab and renders it ~1ch wide
      // (issue #9). `raw` preserves the original for write-back paths
      // (hunk-apply) — set only when expansion actually changed the string.
      const src = line.slice(1)
      const expanded = expandTabs(src)
      const dl: DiffLine = { type: 'context', content: (line[0] ?? '') + expanded }
      if (line.startsWith('+')) dl.type = 'add'
      else if (line.startsWith('-')) dl.type = 'remove'
      if (expanded !== src) dl.raw = line
      currentHunk.lines.push(dl)
    } else if (currentFile && (line.trim() || currentFile.header.startsWith('diff --git '))) {
      // Lines between file header and first hunk (e.g. "Binary file..." or
      // index lines). In a git header, an empty one too: jj writes paths raw,
      // so a path holding a newline goes on over the next lines, and one
      // holding "\n\n" has an empty line in it.
      currentFile.header += '\n' + line
    }
  }

  // Compute filePath for each file now that headers are fully assembled
  for (const file of files) {
    if (!file.filePath) {
      // A git header read whole names a rename's or copy's source too, where
      // the line-by-line reading above stops at a newline in the path.
      const git = gitHeaderPaths(file.header)
      if (git) {
        file.filePath = git.path
        if (git.renamedFrom !== undefined) file.sourcePath = git.renamedFrom
        else delete file.sourcePath
        if (git.copiedFrom !== undefined) file.copySource = git.copiedFrom
        else delete file.copySource
        if (git.unclear) file.pathUnclear = true
      } else {
        file.filePath = filePathFromHeader(file.header)
      }
    }
    // Binary detection: 0 hunks + a binary marker in the (now fully-assembled)
    // header. Covers jj-style "Binary file differs" and git-style
    // "Binary files a/x and b/x differ". Run once here so consumers never
    // re-scan the header text.
    if (file.hunks.length === 0 && BINARY_MARKER_RE.test(file.header)) {
      file.isBinary = true
    }
    const mode = MODE_CHANGE_RE.exec(file.header)
    if (mode) file.modeChange = { from: mode[1], to: mode[2] }
    if (SYMLINK_RE.test(file.header)) file.symlink = true
    // Reconcile newCount with actual parsed lines. context-expand.ts uses
    // newStart+newCount for gap boundaries; a header/content mismatch
    // (truncated diff, malformed input) would duplicate lines on expand.
    for (const h of file.hunks) {
      h.newCount = h.lines.filter(l => l.type !== 'remove').length
    }
  }

  return files
}

// jj writes paths raw (0.40 through 0.48): no quoting, so `diff --git a/a b/c
// b/a b/c` is one file `a b/c`, and a path holding a newline goes on over the
// header's next lines. Read whole, the header still names each path, because
// each appears twice or more:
//   - one name: `diff --git a/P b/P`, then jj's own lines (gitRest, after
//     `new file mode` or `deleted file mode` for those), each only where it
//     applies: between two conflicts there is no `index`;
//   - a rename or copy: `diff --git a/S b/D`, then at once `rename from S` (or
//     `copy from S`), `rename to D` (`copy to D`) and gitRest;
//   - a new file under two names: `diff --git a/S b/D`, `new file mode`,
//     `index`, then D again. Usually on a merge, which takes a file from one
//     parent under a new name when another parent renamed or deleted it: jj
//     calls that a rename, but the old file S is already gone from the merged
//     parents, so there is no `rename from`;
//   - a deleted file under two names (seen with sibling revisions selected
//     together): the same with `deleted file mode`, then S again.
// The backreferences pin each path where it repeats, across lines and with
// " b/" in it. A path can hold lines like the header's own too, so each pattern
// accounts for the header to its end: one that stopped early, or took the last
// " b/" that fits, would read the tail of such a name as the whole of it.
// GIT_SAME_ANY_RE, the shortest P followed by any line, reads a header line jj
// doesn't write today. A path line that itself begins like a line the parser
// acts on (`diff --git `, `@@`, a jj-style `Modified ` header) still splits the
// file: no line-based reading can tell it apart. So file-actions and App's hunk
// review also check a name against the file list before they write by it.
// With no content to show, the last two end at `index`, and hold D in the first
// line alone (GIT_TWO_RE). jj writes the new one for an empty file in a directory
// its parent doesn't have, paired with any empty file that is gone (not only when
// the directory moved), and for a conflict between making the file executable and
// deleting it. D is all that follows " b/" when there is only one; with several,
// only the file list can tell (settlePaths).
const GIT_MODES = String.raw`old mode [0-7]+\nnew mode [0-7]+`
const GIT_INDEX = String.raw`index [0-9a-f]+\.\.[0-9a-f]+(?: [0-7]+)?`
const gitContent = (a: string, b: string) => String.raw`(?:--- ${a}\n\+\+\+ ${b}|Binary files ${a} and ${b} differ)`
const gitRest = (a: string, b: string) => String.raw`(?:\n${GIT_MODES})?(?:\n${GIT_INDEX})?(?:\n${gitContent(a, b)})?$`
const GIT_ONE_RE = new RegExp(String.raw`^diff --git a/([\s\S]*) b/\1(?:\n(?:new|deleted) file mode [0-7]+)?${gitRest('(?:a/\\1|/dev/null)', '(?:b/\\1|/dev/null)')}`)
const GIT_MOVED_RE = new RegExp(String.raw`^diff --git a/([\s\S]*) b/([\s\S]*)\n(?:similarity index \d+%\n)?(rename|copy) from \1\n\3 to \2${gitRest('a/\\1', 'b/\\2')}`)
const GIT_NEW_RE = new RegExp(String.raw`^diff --git a/[\s\S]*? b/([\s\S]*)\nnew file mode [0-7]+\n${GIT_INDEX}\n${gitContent('/dev/null', 'b/\\1')}$`)
const GIT_GONE_RE = new RegExp(String.raw`^diff --git a/([\s\S]*) b/([\s\S]*)\ndeleted file mode [0-7]+\n${GIT_INDEX}\n${gitContent('a/\\1', '/dev/null')}$`)
const GIT_TWO_END = String.raw`\n(?:new|deleted) file mode [0-7]+\n${GIT_INDEX}$`
const GIT_TWO_RE = new RegExp(String.raw`^diff --git a/([\s\S]+? b/([\s\S]*))${GIT_TWO_END}`)
const GIT_TWO_END_RE = new RegExp('^' + GIT_TWO_END)
const GIT_SAME_ANY_RE = /^diff --git a\/([\s\S]*?) b\/\1(?:$|\n)/

/** A git header's paths, or undefined when it fits none of the shapes above (the
 *  caller falls back to the first line alone). A new file's S isn't returned: it
 *  is not in the merged parents, so nothing of it is there to restore with D. */
function gitHeaderPaths(header: string): { path: string; renamedFrom?: string; copiedFrom?: string; unclear?: true } | undefined {
  const one = GIT_ONE_RE.exec(header)
  if (one) return { path: one[1] }
  const moved = GIT_MOVED_RE.exec(header)
  if (moved) return moved[3] === 'rename' ? { path: moved[2], renamedFrom: moved[1] } : { path: moved[2], copiedFrom: moved[1] }
  const fresh = GIT_NEW_RE.exec(header)
  if (fresh) return { path: fresh[1] }
  const gone = GIT_GONE_RE.exec(header)
  if (gone) return { path: gone[2] }
  const two = GIT_TWO_RE.exec(header)
  if (two) return two[2].includes(' b/') ? { path: two[1], unclear: true } : { path: two[2] }
  // Last: the old name can be the new one's first line, which this would take.
  const same = GIT_SAME_ANY_RE.exec(header)
  return same ? { path: same[1] } : undefined
}

/** `files` with each unclear path settled by the revision's file list: it is the
 *  listed path that fits the header and that no other file of the diff has. Files
 *  with the same header are alike, so any order will do for them. One that the
 *  list doesn't settle (not loaded yet, or several fit) stays unclear, under a
 *  path no other file has: the panel keys its rows by path. Returns `files`
 *  itself when all are clear, as nearly always. */
export function settlePaths(files: DiffFile[], listed: readonly FileChange[]): DiffFile[] {
  if (!files.some(f => f.pathUnclear)) return files
  const taken = new Set(files.filter(f => !f.pathUnclear).map(f => f.filePath))
  const free = new Set(listed.map(f => f.path).filter(p => !taken.has(p)))
  const open = Map.groupBy(files.filter(f => f.pathUnclear), f => f.header)
  const settled = new Map<DiffFile, string>()
  // One settled file can leave a single path for another, so go on until none is.
  for (let before = -1; before !== settled.size;) {
    before = settled.size
    for (const [header, alike] of open) {
      const fits = [...free].filter(p => fitsTwoNames(header, p))
      if (fits.length !== alike.length) continue
      alike.forEach((f, i) => { settled.set(f, fits[i]); taken.add(fits[i]); free.delete(fits[i]) })
      open.delete(header)
    }
  }
  return files.map(f => {
    if (!f.pathUnclear) return f
    const path = settled.get(f)
    if (path !== undefined) return { ...f, filePath: path, pathUnclear: undefined }
    let own = f.filePath
    while (taken.has(own)) own += ' '
    taken.add(own)
    return own === f.filePath ? f : { ...f, filePath: own }
  })
}

/** Whether an unclear header (GIT_TWO_RE) can be the one of a file now at `path`. */
function fitsTwoNames(header: string, path: string): boolean {
  const at = header.lastIndexOf(` b/${path}\n`)
  return at > 'diff --git a/'.length && GIT_TWO_END_RE.test(header.slice(at + ` b/${path}`.length))
}

// Extract file path from diff header for matching with changedFiles.
// Uses the b/ (destination) path from git-style headers to handle copies/renames
// correctly — the a/ path is the source and can appear in multiple diff entries.
export function filePathFromHeader(header: string): string {
  // jj headers: "Modified regular file src/main.go:" or "Added regular file new.go:" etc.
  // Also git-style: "diff --git a/file b/file"
  const firstLine = header.split('\n', 1)[0]
  // Match jj-style: "Modified regular file path/to/file:"
  const jjMatch = firstLine.match(/^(?:Modified|Added|Deleted|Copied|Renamed)\s+(?:regular\s+)?file\s+(.+?)(?::)?$/)
  if (jjMatch) return jjMatch[1]
  const git = gitHeaderPaths(header)
  if (git) return git.path
  // Match git-style: "diff --git a/source b/destination"
  // Use b/ (destination) to avoid duplicate keys on copies/renames
  const gitMatch = firstLine.match(/^diff --git a\/.+? b\/(.+)$/)
  if (gitMatch) return gitMatch[1]
  return firstLine
}

/** Old-file line span of a hunk. DiffHunk doesn't carry oldCount; recompute
 *  from line types (remove + context = lines that exist in the old file). */
export function oldCount(h: DiffHunk): number {
  let n = 0
  for (const l of h.lines) if (l.type === 'remove' || l.type === 'context') n++
  return n
}

/** Index into `hunks` of the hunk covering 1-based `line` on the given side,
 *  or -1 if the line falls between hunks / out of range. Powers annotation
 *  jump (`{`/`}`) — scroll target is a hunk header, not a line element. */
export function hunkIndexForLine(hunks: readonly DiffHunk[], line: number, side: 'old' | 'new' = 'new'): number {
  for (let i = 0; i < hunks.length; i++) {
    const h = hunks[i]
    const start = side === 'new' ? h.newStart : h.oldStart
    const count = side === 'new' ? h.newCount : oldCount(h)
    if (line >= start && line < start + count) return i
  }
  return -1
}

/** New-side number of the hunk's first changed line; for a removal, of the line after
 *  it (which is where the change shows). */
export function firstChangedLine(h: DiffHunk): number {
  let n = h.newStart
  for (const l of h.lines) {
    if (l.type !== 'context') return n
    n++
  }
  return h.newStart
}

// New-side line numbers that are additions. Same hunk-walk as lineContentAt
// (annotations.svelte.ts): count from newStart, advance on add/context, skip
// remove. Used by markdown preview's diff gutter — preview renders the NEW
// content, so removed lines don't exist to mark; only "added" is meaningful.
export function newSideAddedLines(hunks: readonly DiffHunk[]): Set<number> {
  const s = new Set<number>()
  for (const h of hunks) {
    let n = h.newStart
    for (const l of h.lines) {
      if (l.type === 'add') s.add(n++)
      else if (l.type === 'context') n++
    }
  }
  return s
}

/** The file list of a parsed diff: status from its git header, counts from its
 *  hunks, as jj's own stats count them (a binary or mode-only change has none).
 *  For a diff of several revisions at once (multiRevset, api.ts), whose
 *  per-commit file list (/api/files) sums each revision's own changes: a file
 *  added in one and deleted in a later one isn't in the combined diff, one
 *  added and then edited is an addition. Conflict state comes from `known`,
 *  and its conflicted files the diff doesn't hold are kept, after the rest:
 *  they render from the tree (DiffPanel's conflict-only files). */
export function fileChangesOf(files: readonly DiffFile[], known: readonly FileChange[]): FileChange[] {
  const byPath = new Map(known.map(f => [f.path, f]))
  const out: FileChange[] = files.map(f => {
    let additions = 0, deletions = 0
    for (const h of f.hunks) for (const l of h.lines) {
      if (l.type === 'add') additions++
      else if (l.type === 'remove') deletions++
    }
    const k = byPath.get(f.filePath)
    return {
      type: fileStatus(f), path: f.filePath, additions, deletions,
      conflict: k?.conflict ?? false, conflict_sides: k?.conflict_sides ?? 0,
    }
  })
  const listed = new Set(out.map(f => f.path))
  for (const k of known) if (k.conflict && !listed.has(k.path)) out.push(k)
  return out
}

function fileStatus(f: DiffFile): string {
  if (f.sourcePath !== undefined) return 'R'
  if (f.copySource !== undefined) return 'C'
  if (/\nnew file mode [0-7]+(?:\n|$)/.test(f.header)) return 'A'
  if (/\ndeleted file mode [0-7]+(?:\n|$)/.test(f.header)) return 'D'
  return 'M'
}

/** `paths` and the old name of every renamed file among them, for a command that
 *  takes some of `files`' files. jj filesets match ONE path, so moving/splitting
 *  only a rename's destination tears it: the add moves, the delete of the source
 *  stays behind. A source that has a row of its own in the list keeps that row's
 *  selection: with several revisions, one can edit the file another renames, and
 *  unticked it must stay. `files` is the list the user chose from, each revision's
 *  own changes: a diff of several revisions at once shows other renames than they
 *  hold (it skips the steps between, and what a merge does to a file only an
 *  unchecked parent has). */
export function withRenameSources(paths: readonly string[], files: readonly FileChange[]): string[] {
  const byPath = new Map(files.map(f => [f.path, f]))
  return [...new Set(paths.flatMap(p => [...(byPath.get(p)?.renamed_from ?? []).filter(src => !byPath.has(src)), p]))]
}
