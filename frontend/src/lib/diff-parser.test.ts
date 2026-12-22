import { describe, it, expect } from 'vitest'
import { parseDiffContent, filePathFromHeader, newSideAddedLines, expandTabs, hunkIndexForLine, oldCount, withRenameSources, fileChangesOf, settlePaths } from './diff-parser'
import type { FileChange } from './api'

/** A new file with no content to show, under another name than its parent has. */
const empty = (from: string, to: string) => `diff --git a/${from} b/${to}\nnew file mode 100644\nindex 0000000000..e69de29bb2\n`
const change = (path: string): FileChange => ({ type: 'A', path, additions: 0, deletions: 0, conflict: false, conflict_sides: 0 })

describe('expandTabs', () => {
  it('passes through tab-free strings unchanged', () => {
    expect(expandTabs('hello world')).toBe('hello world')
    expect(expandTabs('')).toBe('')
  })

  it('expands leading tab to full width at column 0', () => {
    expect(expandTabs('\tfoo')).toBe('    foo')
    expect(expandTabs('\t\tfoo')).toBe('        foo')
  })

  it('expands mid-line tab to next tab stop', () => {
    expect(expandTabs('a\tb')).toBe('a   b')
    expect(expandTabs('ab\tc')).toBe('ab  c')
    expect(expandTabs('abc\td')).toBe('abc d')
    expect(expandTabs('abcd\te')).toBe('abcd    e')
  })

  it('respects custom tab width', () => {
    expect(expandTabs('\tx', 8)).toBe('        x')
    expect(expandTabs('ab\tx', 2)).toBe('ab  x')
  })
})

describe('parseDiffContent tab expansion', () => {
  it('expands tabs in source content, not in the diff marker (issue #9)', () => {
    const raw = [
      'Modified regular file main.go:',
      '@@ -1,2 +1,2 @@',
      '+\tfoo',
      '-\t\tbar',
      ' \tbaz',
      '+nospace',
    ].join('\n')
    const lines = parseDiffContent(raw)[0].hunks[0].lines
    expect(lines[0]).toEqual({ type: 'add', content: '+    foo', raw: '+\tfoo' })
    expect(lines[1]).toEqual({ type: 'remove', content: '-        bar', raw: '-\t\tbar' })
    expect(lines[2]).toEqual({ type: 'context', content: '     baz', raw: ' \tbaz' })
    expect(lines[3]).toEqual({ type: 'add', content: '+nospace' }) // no raw when no tabs
  })
})

describe('parseDiffContent', () => {
  it('returns empty array for empty input', () => {
    expect(parseDiffContent('')).toEqual([])
  })

  it('returns empty array for newline-only input', () => {
    // The trailing-'' pop guard short-circuits the degenerate single-newline
    // case to an empty array, same as empty input.
    expect(parseDiffContent('\n')).toEqual([])
  })

  it('parses a single file with one hunk', () => {
    const raw = `Modified regular file src/main.go:
@@ -1,3 +1,4 @@
 line1
+added
 line2
 line3`
    const files = parseDiffContent(raw)
    expect(files).toHaveLength(1)
    expect(files[0].header).toBe('Modified regular file src/main.go:')
    expect(files[0].hunks).toHaveLength(1)
    expect(files[0].hunks[0].header).toBe('@@ -1,3 +1,4 @@')
    expect(files[0].hunks[0].lines).toHaveLength(4)
    expect(files[0].hunks[0].lines[1]).toEqual({ type: 'add', content: '+added' })
  })

  it('parses multiple files', () => {
    const raw = `Modified regular file a.go:
@@ -1,2 +1,2 @@
-old
+new
Added regular file b.go:
@@ -0,0 +1,1 @@
+content`
    const files = parseDiffContent(raw)
    expect(files).toHaveLength(2)
    expect(files[0].header).toBe('Modified regular file a.go:')
    expect(files[1].header).toBe('Added regular file b.go:')
  })

  it('attaches --- and +++ lines to file header', () => {
    const raw = `diff --git a/foo.ts b/foo.ts
--- a/foo.ts
+++ b/foo.ts
@@ -1 +1 @@
-old
+new`
    const files = parseDiffContent(raw)
    expect(files[0].header).toContain('--- a/foo.ts')
    expect(files[0].header).toContain('+++ b/foo.ts')
  })

  it('classifies context lines correctly', () => {
    const raw = `Modified regular file f.go:
@@ -1,3 +1,3 @@
 context
-removed
+added`
    const files = parseDiffContent(raw)
    const lines = files[0].hunks[0].lines
    expect(lines[0].type).toBe('context')
    expect(lines[1].type).toBe('remove')
    expect(lines[2].type).toBe('add')
  })

  it('handles multiple hunks in one file', () => {
    const raw = `Modified regular file f.go:
@@ -1,2 +1,2 @@
-a
+b
@@ -10,2 +10,2 @@
-c
+d`
    const files = parseDiffContent(raw)
    expect(files[0].hunks).toHaveLength(2)
  })

  it('creates (unknown file) fallback when hunk appears without file header', () => {
    const raw = `@@ -1,1 +1,1 @@
-old
+new`
    const files = parseDiffContent(raw)
    expect(files).toHaveLength(1)
    expect(files[0].header).toBe('(unknown file)')
    expect(files[0].filePath).toBe('(unknown file)')
  })

  it('handles binary file headers (no hunks)', () => {
    const raw = `Added regular file image.png:
Binary file differs`
    const files = parseDiffContent(raw)
    expect(files).toHaveLength(1)
    expect(files[0].header).toContain('Added regular file image.png:')
    expect(files[0].header).toContain('Binary file differs')
    expect(files[0].hunks).toHaveLength(0)
    expect(files[0].filePath).toBe('image.png')
    expect(files[0].isBinary).toBe(true)
  })

  it('populates filePath on parsed files', () => {
    const raw = `Modified regular file src/main.go:
@@ -1,1 +1,1 @@
-old
+new`
    const files = parseDiffContent(raw)
    expect(files[0].filePath).toBe('src/main.go')
    expect(files[0].isBinary).toBe(false)
  })

  it('populates filePath with spaces in path', () => {
    const raw = `Modified regular file path with spaces/file.go:
@@ -1,1 +1,1 @@
-old
+new`
    const files = parseDiffContent(raw)
    expect(files[0].filePath).toBe('path with spaces/file.go')
  })

  it('parses hunk line numbers from @@ header', () => {
    // newCount is reconciled from actual parsed lines (not the header's
    // claimed count) — context-expand uses newStart+newCount for gap bounds.
    const raw = `Modified regular file src/main.go:
@@ -10,5 +12,3 @@
 context
+added
 trailing`
    const files = parseDiffContent(raw)
    expect(files[0].hunks[0].newStart).toBe(12)
    expect(files[0].hunks[0].newCount).toBe(3)
  })

  it('parses hunk line numbers without count (defaults to 1)', () => {
    const raw = `Modified regular file src/main.go:
@@ -1 +1 @@
-old
+new`
    const files = parseDiffContent(raw)
    expect(files[0].hunks[0].newStart).toBe(1)
    expect(files[0].hunks[0].newCount).toBe(1)
  })

  it('parses new file hunk @@ -0,0 +1,5 @@', () => {
    const raw = `Added regular file new.go:
@@ -0,0 +1,5 @@
+line1
+line2
+line3
+line4
+line5`
    const files = parseDiffContent(raw)
    expect(files[0].hunks[0].newStart).toBe(1)
    expect(files[0].hunks[0].newCount).toBe(5)
  })

  // --- Context expansion: hunk line number parsing ---

  it('parses multiple hunks with gaps between them', () => {
    const raw = `Modified regular file src/main.go:
@@ -1,3 +1,4 @@
 line1
+added1
 line2
 line3
@@ -20,3 +21,4 @@
 line20
+added2
 line21
 line22`
    const files = parseDiffContent(raw)
    expect(files).toHaveLength(1)
    expect(files[0].hunks).toHaveLength(2)
    // First hunk starts at line 1 in new file
    expect(files[0].hunks[0].newStart).toBe(1)
    expect(files[0].hunks[0].newCount).toBe(4)
    // Second hunk starts at line 21 — gap of lines 5..20 between hunks
    expect(files[0].hunks[1].newStart).toBe(21)
    expect(files[0].hunks[1].newCount).toBe(4)
  })

  it('parses first hunk not starting at line 1 (gap above)', () => {
    const raw = `Modified regular file src/main.go:
@@ -10,3 +10,4 @@
 line10
+added
 line11
 line12`
    const files = parseDiffContent(raw)
    expect(files[0].hunks).toHaveLength(1)
    // Hunk starts at line 10 — lines 1..9 are not shown (gap above)
    expect(files[0].hunks[0].newStart).toBe(10)
    expect(files[0].hunks[0].newCount).toBe(4)
  })

  it('parses consecutive hunks with no gap (adjacent)', () => {
    // First hunk: newStart=1, newCount=3 → covers lines 1..3
    // Second hunk: newStart=4, newCount=3 → covers lines 4..6 (immediately adjacent)
    const raw = `Modified regular file src/main.go:
@@ -1,3 +1,3 @@
-old1
+new1
 line2
 line3
@@ -4,3 +4,3 @@
 line4
-old5
+new5
 line6`
    const files = parseDiffContent(raw)
    expect(files[0].hunks).toHaveLength(2)
    expect(files[0].hunks[0].newStart).toBe(1)
    expect(files[0].hunks[0].newCount).toBe(3)
    expect(files[0].hunks[1].newStart).toBe(4)
    expect(files[0].hunks[1].newCount).toBe(3)
    // No gap: hunk[0] ends at line 3, hunk[1] starts at line 4
    const hunk0End = files[0].hunks[0].newStart + files[0].hunks[0].newCount
    expect(hunk0End).toBe(files[0].hunks[1].newStart)
  })

  it('parses hunk with large newStart (e.g., line 500)', () => {
    const raw = `Modified regular file src/big.go:
@@ -498,5 +500,6 @@
 line500
 line501
+added
 line502
 line503
 line504`
    const files = parseDiffContent(raw)
    expect(files[0].hunks).toHaveLength(1)
    expect(files[0].hunks[0].newStart).toBe(500)
    expect(files[0].hunks[0].newCount).toBe(6)
    expect(files[0].hunks[0].lines).toHaveLength(6)
  })
})

describe('filePathFromHeader', () => {
  it('extracts path from jj-style Modified header', () => {
    expect(filePathFromHeader('Modified regular file src/main.go:')).toBe('src/main.go')
  })

  it('extracts path from jj-style Added header', () => {
    expect(filePathFromHeader('Added regular file new.go:')).toBe('new.go')
  })

  it('extracts path from jj-style Deleted header', () => {
    expect(filePathFromHeader('Deleted regular file old.go:')).toBe('old.go')
  })

  it('extracts path from git-style header', () => {
    expect(filePathFromHeader('diff --git a/src/foo.ts b/src/foo.ts')).toBe('src/foo.ts')
  })

  it('returns first line for unrecognized format', () => {
    expect(filePathFromHeader('something unexpected')).toBe('something unexpected')
  })

  it('handles multi-line header (uses first line only)', () => {
    expect(filePathFromHeader('Modified regular file f.go:\n--- a/f.go')).toBe('f.go')
  })

  it('extracts path from Renamed header', () => {
    expect(filePathFromHeader('Renamed regular file old.go:')).toBe('old.go')
  })

  it('extracts path from Copied header', () => {
    expect(filePathFromHeader('Copied regular file copy.go:')).toBe('copy.go')
  })

  it('extracts path with spaces', () => {
    expect(filePathFromHeader('Modified regular file path with spaces/file.go:')).toBe('path with spaces/file.go')
  })

  it('parses sourcePath from git-style rename header', () => {
    // Pure rename: jj diff --tool :git emits `rename from`/`rename to` with no hunks.
    // sourcePath feeds Discard — passing only dest to `jj restore -c` would
    // delete the new path without restoring the old one.
    const raw = `diff --git a/src/old.go b/src/new.go
rename from src/old.go
rename to src/new.go`
    const files = parseDiffContent(raw)
    expect(files).toHaveLength(1)
    expect(files[0].filePath).toBe('src/new.go')
    expect(files[0].sourcePath).toBe('src/old.go')
    expect(files[0].hunks).toHaveLength(0)
    expect(files[0].header).toContain('rename from src/old.go')
  })

  it('parses sourcePath for rename-with-edits (real jj 0.45 shape: rename lines, then index/---/+++/hunks)', () => {
    // Captured verbatim (content trimmed) from `jj diff --git` on jj 0.45.1
    // after `mv edited.txt renamed-edited.txt` + a one-line edit: the rename
    // record is NOT decomposed into D+A — it carries both paths and a hunk.
    const raw = `diff --git a/edited.txt b/renamed-edited.txt
rename from edited.txt
rename to renamed-edited.txt
index 1d615085d7..d7d63235bd 100644
--- a/edited.txt
+++ b/renamed-edited.txt
@@ -19,3 +19,3 @@
 line 19
-line 20
+line twenty CHANGED
 line 21
diff --git a/long.ts b/long.ts
index 804fcd6fc6..6d509b8f6d 100644
--- a/long.ts
+++ b/long.ts
@@ -1 +1 @@
-a
+b
`
    const files = parseDiffContent(raw)
    expect(files.map(f => f.filePath)).toEqual(['renamed-edited.txt', 'long.ts'])
    expect(files[0].sourcePath).toBe('edited.txt')
    expect(files[0].hunks).toHaveLength(1)
    expect(files[0].hunks[0].lines.map(l => l.type)).toEqual(['context', 'remove', 'add', 'context'])
    // The following, non-renamed file must not inherit the previous sourcePath.
    expect(files[1].sourcePath).toBeUndefined()
  })

  it('parses copySource for a copy, not sourcePath (real jj 0.40/0.48 shape)', () => {
    // Captured from `jj diff --git` on jj 0.48.0 (0.40.0 identical): h.txt is
    // new and resembles f.txt, which the same commit edits. The copy's hunks
    // are numbered against the source; the source keeps its own entry.
    const raw = `diff --git a/f.txt b/f.txt
index e8823e1766..018f76918e 100644
--- a/f.txt
+++ b/f.txt
@@ -5,1 +5,1 @@
-5
+X
diff --git a/f.txt b/h.txt
copy from f.txt
copy to h.txt
index e8823e1766..d7d5d43e0c 100644
--- a/f.txt
+++ b/h.txt
@@ -9,1 +9,1 @@
-9
+Y
`
    const files = parseDiffContent(raw)
    expect(files.map(f => f.filePath)).toEqual(['f.txt', 'h.txt'])
    expect(files[1].copySource).toBe('f.txt')
    // Not a rename: Discard and file-level split must not touch the source.
    expect(files[1].sourcePath).toBeUndefined()
    expect(files[1].hunks).toHaveLength(1)
    expect(files[0].copySource).toBeUndefined()
  })

  it('keeps raw (unquoted) rename paths with spaces, quotes and non-ASCII', () => {
    // jj does not C-quote paths the way git does — verified on jj 0.45.1.
    const raw = `diff --git a/dir with space/ünï cödé.txt b/dir with space/rënamed "fïle".txt
rename from dir with space/ünï cödé.txt
rename to dir with space/rënamed "fïle".txt
`
    const [f] = parseDiffContent(raw)
    expect(f.filePath).toBe('dir with space/rënamed "fïle".txt')
    expect(f.sourcePath).toBe('dir with space/ünï cödé.txt')
  })

  it('leaves sourcePath undefined for non-rename diffs', () => {
    const raw = `diff --git a/foo.ts b/foo.ts
--- a/foo.ts
+++ b/foo.ts
@@ -1 +1 @@
-old
+new`
    const files = parseDiffContent(raw)
    expect(files[0].sourcePath).toBeUndefined()
  })

  it('uses destination (b/) path for git-style copy/rename headers', () => {
    // Copies produce "diff --git a/source b/destination" where source != destination.
    // Using the b/ path avoids duplicate keys when the same source is copied to multiple destinations.
    expect(filePathFromHeader('diff --git a/src/old.go b/pkg/new.go')).toBe('pkg/new.go')
  })

  it('extracts git-style path with spaces', () => {
    expect(filePathFromHeader('diff --git a/path with spaces/file.ts b/path with spaces/file.ts')).toBe('path with spaces/file.ts')
  })

  // jj writes paths raw, so a path holding " b/" (a directory named "a b")
  // makes the `diff --git` line ambiguous. Taking the first " b/" read
  // `a b/c` as `c b/a b/c`: hunk review then failed ("No such path"), and
  // every per-file action (Discard, Edit, review comments) named a file that
  // doesn't exist. Output of `jj diff --git`, jj 0.40.0 and 0.48.0.
  describe('a path holding " b/"', () => {
    const diff = [
      'diff --git a/a b/bin b/a b/bin',
      'Binary files a/a b/bin and b/a b/bin differ',
      'diff --git a/a b/c b/a b/c',
      'index 8a1218a102..b414108e81 100644',
      '--- a/a b/c',
      '+++ b/a b/c',
      '@@ -3,3 +3,4 @@',
      ' 3',
      ' 4',
      ' 5',
      '+6',
      'diff --git a/a b/mode b/a b/mode',
      'old mode 100644',
      'new mode 100755',
      'diff --git a/n b/added b/n b/added',
      'new file mode 100644',
      'index 0000000000..cc1ab308c5',
      '--- /dev/null',
      '+++ b/n b/added',
      '@@ -0,0 +1,2 @@ totally',
      '+totally',
      '+different',
      'diff --git a/x b/del b/x b/del',
      'deleted file mode 100644',
      'index ae31c3a616..0000000000',
      '--- a/x b/del',
      '+++ /dev/null',
      '@@ -1,1 +0,0 @@ unique deleted text',
      '-unique deleted text',
      'diff --git a/r b/old b/r b/new b/z',
      'rename from r b/old',
      'rename to r b/new b/z',
      '',
    ].join('\n')

    it('names each file by its own path', () => {
      const files = parseDiffContent(diff)
      expect(files.map(f => f.filePath)).toEqual(['a b/bin', 'a b/c', 'a b/mode', 'n b/added', 'x b/del', 'r b/new b/z'])
      expect(files[5].sourcePath).toBe('r b/old')
    })

    it('reads a rename\'s or copy\'s destination from its own line', () => {
      expect(filePathFromHeader('diff --git a/r b/old b/r b/new\nrename from r b/old\nrename to r b/new')).toBe('r b/new')
      expect(filePathFromHeader('diff --git a/s b/x b/s b/y\ncopy from s b/x\ncopy to s b/y')).toBe('s b/y')
    })

    it('a path that is " b/" twice over', () => {
      expect(filePathFromHeader('diff --git a/q b/q b/q b/q b/q b/q')).toBe('q b/q b/q')
    })
  })

  // A path holding a newline: jj writes it raw over two lines or more, in the
  // `diff --git` line and every line that names it. Output of `jj diff --git`,
  // jj 0.48.0 (0.40.0 differs only in the hunk headers' context text).
  describe('a path holding a newline', () => {
    const diff = [
      "diff --git a/e",
      "",
      "e b/e",
      "",
      "e",
      "new file mode 100644",
      "index 0000000000..d905d9da82",
      "--- /dev/null",
      "+++ b/e",
      "",
      "e",
      "@@ -0,0 +1,1 @@",
      "+e",
      "diff --git a/n",
      "index 1 b/n",
      "index 1",
      "new file mode 100644",
      "index 0000000000..8ba3a16384",
      "--- /dev/null",
      "+++ b/n",
      "index 1",
      "@@ -0,0 +1,1 @@",
      "+n",
      "diff --git a/s",
      "\\ back b/s",
      "\\ back",
      "new file mode 100644",
      "index 0000000000..b4785957bc",
      "--- /dev/null",
      "+++ b/s",
      "\\ back",
      "@@ -0,0 +1,1 @@",
      "+s",
      "diff --git a/x b/x",
      "more b/x b/x",
      "more",
      "new file mode 100644",
      "index 0000000000..6178079822",
      "--- /dev/null",
      "+++ b/x b/x",
      "more",
      "@@ -0,0 +1,1 @@",
      "+b",
      "diff --git a/bin",
      "b b/bin",
      "b",
      "index bdc955b7b2..8835708590 100644",
      "Binary files a/bin",
      "b and b/bin",
      "b differ",
      "diff --git a/src",
      "s b/cp",
      "c",
      "copy from src",
      "s",
      "copy to cp",
      "c",
      "index e8823e1766..d983fe09bb 100644",
      "--- a/src",
      "s",
      "+++ b/cp",
      "c",
      "@@ -6,7 +6,7 @@ NINE",
      " 6",
      " 7",
      " 8",
      "-9",
      "+NINE",
      " 10",
      " 11",
      " 12",
      "@@ -17,7 +17,7 @@ NINE",
      " 17",
      " 18",
      " 19",
      "-20",
      "+TWENTY",
      " 21",
      " 22",
      " 23",
      "diff --git a/del",
      "d b/del",
      "d",
      "deleted file mode 100644",
      "index 587be6b4c3..0000000000",
      "--- a/del",
      "d",
      "+++ /dev/null",
      "@@ -1,1 +0,0 @@ x",
      "-x",
      "diff --git a/mode",
      "m b/mode",
      "m",
      "old mode 100644",
      "new mode 100755",
      "diff --git a/r",
      "old b/r",
      "new",
      "rename from r",
      "old",
      "rename to r",
      "new",
      "index e8823e1766..d88749b242 100644",
      "--- a/r",
      "old",
      "+++ b/r",
      "new",
      "@@ -2,7 +2,7 @@ FIVE",
      " 2",
      " 3",
      " 4",
      "-5",
      "+FIVE",
      " 6",
      " 7",
      " 8",
      "diff --git a/src",
      "s b/src",
      "s",
      "index e8823e1766..e1615c7f97 100644",
      "--- a/src",
      "s",
      "+++ b/src",
      "s",
      "@@ -6,7 +6,7 @@ NINE",
      " 6",
      " 7",
      " 8",
      "-9",
      "+NINE",
      " 10",
      " 11",
      " 12",
      ""
    ].join('\n')

    it('names each file by its whole path', () => {
      const files = parseDiffContent(diff)
      expect(files.map(f => f.filePath)).toEqual([
        'e\n\ne', 'n\nindex 1', 's\n\\ back', 'x b/x\nmore', 'bin\nb', 'cp\nc', 'del\nd', 'mode\nm', 'r\nnew', 'src\ns',
      ])
      expect(files.find(f => f.filePath === 'r\nnew')?.sourcePath).toBe('r\nold')
      expect(files.find(f => f.filePath === 'cp\nc')?.copySource).toBe('src\ns')
      expect(files.filter(f => f.sourcePath || f.copySource).length).toBe(2)
      expect(files.find(f => f.filePath === 'bin\nb')?.isBinary).toBe(true)
    })

    it('keeps each file\'s hunks whole', () => {
      const files = parseDiffContent(diff)
      expect(files.map(f => f.hunks.length)).toEqual([1, 1, 1, 1, 0, 2, 1, 0, 1, 1])
      expect(files.find(f => f.filePath === 's\n\\ back')?.hunks[0].lines).toEqual([{ type: 'add', content: '+s' }])
    })

    // Lines in a path that look like the header lines jj writes after it.
    it('reads a path line that begins like a header line', () => {
      const [idx] = parseDiffContent('diff --git a/x b/x\nindex y b/x b/x\nindex y\nnew file mode 100644\nindex 0000000000..8ba3a16384\n--- /dev/null\n+++ b/x b/x\nindex y\n@@ -0,0 +1,1 @@\n+n\n')
      expect(idx.filePath).toBe('x b/x\nindex y')
      const [ren] = parseDiffContent('diff --git a/x\nrename from y b/x\nrename from y\nnew file mode 100644\nindex 0000000000..8ba3a16384\n--- /dev/null\n+++ b/x\nrename from y\n@@ -0,0 +1,1 @@\n+n\n')
      expect(ren.filePath).toBe('x\nrename from y')
      expect(ren.sourcePath).toBeUndefined()
      const [mode] = parseDiffContent('diff --git a/a\nBinary files b\nc differ b/a\nBinary files b\nc differ\nold mode 100644\nnew mode 100755\n')
      expect(mode.filePath).toBe('a\nBinary files b\nc differ')
      expect(mode.isBinary).toBe(false)
    })

    // A path that holds a header's lines as jj writes them, around another file's
    // name: read to anywhere but the header's end, it is that file, `g.txt`.
    describe.each([
      ['a new file\'s', 'g.txt\nnew file mode 100644\nindex 1..2\n--- /dev/null\n+++ b/g.txt'],
      ['an edited file\'s', 'g.txt\nindex 1..2 100644\n--- a/g.txt\n+++ b/g.txt'],
      ['a binary file\'s', 'g.txt\nnew file mode 100644\nindex 1..2\nBinary files /dev/null and b/g.txt'],
      ['a renamed file\'s', 'g.txt b/g.txt\nrename from g.txt\nrename to g.txt\nq'],
      ['only the first line and an index line of', 'g.txt b/g.txt\nindex 1..2\nq'],
    ])('a path that holds %s header lines', (_name, p) => {
      const index = 'index 0000000000..45b983be36'
      it.each([
        ['added', `new file mode 100644\n${index}\n--- /dev/null\n+++ b/${p}\n@@ -0,0 +1,1 @@\n+hi\n`],
        ['edited', `${index} 100644\n--- a/${p}\n+++ b/${p}\n@@ -1,1 +1,1 @@\n-ho\n+hi\n`],
        ['deleted', `deleted file mode 100644\n${index}\n--- a/${p}\n+++ /dev/null\n@@ -1,1 +0,0 @@\n-hi\n`],
        ['made executable', 'old mode 100644\nnew mode 100755\n'],
        ['made executable and edited', `old mode 100644\nnew mode 100755\n${index}\n--- a/${p}\n+++ b/${p}\n@@ -1,1 +1,1 @@\n-ho\n+hi\n`],
        ['added empty', `new file mode 100644\n${index}\n`],
        ['an edited binary', `${index} 100644\nBinary files a/${p} and b/${p} differ\n`],
        // jj gives a conflict no hash of its own, so there is no index line.
        ['in conflict on both sides', `--- a/${p}\n+++ b/${p}\n@@ -1,1 +1,1 @@\n-ho\n+hi\n`],
        ['in conflict on both sides, the same text', ''],
      ])('%s', (_kind, rest) => {
        const files = parseDiffContent(`diff --git a/${p} b/${p}\n${rest}`)
        expect(files.map(f => f.filePath)).toEqual([p])
        expect(files[0].sourcePath).toBeUndefined()
      })

      it('renamed to', () => {
        const [f] = parseDiffContent(`diff --git a/old b/${p}\nrename from old\nrename to ${p}\n${index} 100644\n--- a/old\n+++ b/${p}\n@@ -1,1 +1,1 @@\n-ho\n+hi\n`)
        expect([f.sourcePath, f.filePath]).toEqual(['old', p])
      })

      it('a new file under another name than its parent has', () => {
        const rest = (d: string) => `new file mode 100644\n${index}\n--- /dev/null\n+++ b/${d}\n@@ -0,0 +1,1 @@\n+hi\n`
        expect(parseDiffContent(`diff --git a/old b/${p}\n${rest(p)}`)[0].filePath).toBe(p)
        expect(parseDiffContent(`diff --git a/${p} b/new\n${rest('new')}`)[0].filePath).toBe('new')
      })
    })

    it('reads a header with a line jj doesn\'t write after the first', () => {
      expect(filePathFromHeader('diff --git a/x\ny b/x\ny\nsome new line')).toBe('x\ny')
    })
  })

  // Usually a merge that takes a file from one parent under a new name, when another
  // parent has renamed or deleted it: the old name is in the first line alone,
  // and no `rename from` follows. The form of `jj diff --git` on such merges, jj
  // 0.40.0 and 0.48.0 (0.40.0 differs only in the hunk headers' context text).
  describe('a merge\'s new file under another name than its parent has', () => {
    it.each([
      ['ordinary names', 'old.txt', 'new.txt'],
      ['spaces', 'old one', 'new one'],
      ['the old name in a directory "x b"', 'x b/old.txt', 'new.txt'],
      ['the new name in a directory "x b"', 'old.txt', 'x b/n t.txt'],
      ['both in a directory "x b"', 'x b/old', 'x b/new'],
      ['a line break in the old name', 'old\nname.txt', 'new.txt'],
      ['a line break in the new name', 'old.txt', 'new\nname.txt'],
      ['a line break in both', 'o\nld', 'n\new'],
      ['a line in the new name like one of the header', 'old', 'n\nnew file mode 100644\nindex 1..2'],
      ['a first line that also fits one file, "q b/q"', 'q b/q b/q', 'q'],
    ])('%s', (_name, from, to) => {
      const files = parseDiffContent(
        `diff --git a/${from} b/${to}\nnew file mode 100644\nindex 0000000000..45b983be36\n--- /dev/null\n+++ b/${to}\n@@ -0,0 +1,1 @@ hi\n+hi\n` +
        'diff --git a/z b/z\nindex 587be6b4c3..975fbec8e2 100644\n--- a/z\n+++ b/z\n@@ -1,1 +1,1 @@ y\n-x\n+y\n')
      expect(files.map(f => f.filePath)).toEqual([to, 'z'])
      expect(files[0].hunks).toHaveLength(1)
      // Not in the merged parents: Discard has nothing to restore there.
      expect(files[0].sourcePath).toBeUndefined()
      expect(fileChangesOf(files, [])[0].type).toBe('A')
    })

    it('a binary file', () => {
      const [f] = parseDiffContent('diff --git a/x b/old b/x b/n\new\nnew file mode 100644\nindex 0000000000..850e05ef50\nBinary files /dev/null and b/x b/n\new differ\n')
      expect(f.filePath).toBe('x b/n\new')
      expect(f.isBinary).toBe(true)
    })

    // An empty file is a plain new one when its directory was there before.
    it('an empty file, under one name', () => {
      const [f] = parseDiffContent('diff --git a/x b/n\new b/x b/n\new\nnew file mode 100644\nindex 0000000000..e69de29bb2\n')
      expect(f.filePath).toBe('x b/n\new')
    })

    // jj pairs an empty file in a directory its parent doesn't have with any empty
    // file that is gone, and a file in conflict because one side made it executable
    // and the other deleted it with its old name. Nothing follows `index`, so the
    // new name is in the first line alone: read right unless " b/" is in either, when
    // only the file list tells (settlePaths).
    it.each([
      ['ordinary names', 'dir/empty.txt', 'moved/empty.txt'],
      ['a line break in the old name', 'o\nld/e', 'moved/e'],
      ['a line break in the new name', 'dir/e', 'mo\nved/e'],
      ['the old name as the first line of the new one', 'a.md', 'a.md\nz/e.md'],
    ])('a file under two names with no content to show: %s', (_name, from, to) => {
      const [f] = parseDiffContent(empty(from, to))
      expect([f.filePath, f.pathUnclear]).toEqual([to, undefined])
    })

    it.each([
      ['" b/" in the new name', 'dir/e', 'x b/e'],
      ['" b/" in the old name', 'x b/e', 'moved/e'],
      ['" b/" in both, and line breaks', 'x b/o\nld', 'y b/n\new'],
    ])('a file under two names with no content to show, unclear: %s', (_name, from, to) => {
      const parsed = parseDiffContent(empty(from, to))
      expect([parsed[0].filePath, parsed[0].pathUnclear]).toEqual([`${from} b/${to}`, true])
      expect(settlePaths(parsed, [change('k.txt'), change(to)]).map(f => [f.filePath, f.pathUnclear])).toEqual([[to, undefined]])
    })

    it('a deleted file under two names', () => {
      const [f] = parseDiffContent('diff --git a/x b/old b/x b/mid\ndeleted file mode 100644\nindex 45b983be36..0000000000\n--- a/x b/old\n+++ /dev/null\n@@ -1,1 +0,0 @@\n-hi\n')
      expect([f.filePath, f.pathUnclear]).toEqual(['x b/mid', undefined])
    })
  })

  describe('settlePaths', () => {
    const edited = (p: string) => `diff --git a/${p} b/${p}\nindex 587be6b4c3..975fbec8e2 100644\n--- a/${p}\n+++ b/${p}\n@@ -1,1 +1,1 @@\n-x\n+y\n`
    const settle = (raw: string, ...listed: string[]) => settlePaths(parseDiffContent(raw), listed.map(change)).map(f => f.pathUnclear ? ['unclear', f.filePath] : f.filePath)

    it('returns the same array when every path is clear', () => {
      const parsed = parseDiffContent(edited('a') + empty('d/e', 'm/e'))
      expect(settlePaths(parsed, [])).toBe(parsed)
    })

    it('leaves a path unclear while the list is missing, or says nothing about it', () => {
      expect(settle(empty('x b/e', 'm/e'))).toEqual([['unclear', 'x b/e b/m/e']])
      expect(settle(empty('x b/e', 'm/e'), 'other')).toEqual([['unclear', 'x b/e b/m/e']])
    })

    it('never takes the name of another file of the diff', () => {
      // "e b/m/e" fits too, but has its own entry.
      expect(settle(edited('e b/m/e') + empty('x b/e', 'm/e'), 'e b/m/e', 'm/e')).toEqual(['e b/m/e', 'm/e'])
      expect(settle(edited('e b/m/e') + empty('x b/e', 'm/e'), 'e b/m/e')).toEqual(['e b/m/e', ['unclear', 'x b/e b/m/e']])
    })

    it('leaves it unclear when several listed names fit', () => {
      expect(settle(empty('x b/e', 'm/e'), 'e b/m/e', 'm/e')).toEqual([['unclear', 'x b/e b/m/e']])
    })

    it('settles one by what another turns out to be', () => {
      expect(settle(empty('x', 'e b/m/e') + empty('q b/z', 'm/e'), 'e b/m/e', 'm/e')).toEqual(['e b/m/e', 'm/e'])
    })

    it('gives files with the same header one listed name each, and different names without a list', () => {
      const two = empty('a b/c', 'd') + empty('a', 'c b/d')
      expect(settle(two, 'd', 'c b/d')).toEqual(['d', 'c b/d'])
      expect(new Set(settlePaths(parseDiffContent(two), []).map(f => f.filePath)).size).toBe(2)
    })

    it('an unclear path is never another file\'s', () => {
      const files = settlePaths(parseDiffContent(edited('x b/e b/m/e') + empty('x b/e', 'm/e')), [])
      expect(new Set(files.map(f => f.filePath)).size).toBe(2)
    })
  })
})

// Real `jj diff --tool :git` output captured from a scratch repo. Covers the
// extended-header / metadata-line shapes that the jj-style "Modified regular
// file" tests above don't reach. These are what production actually parses
// (handlers.go always passes --tool :git).
describe('parseDiffContent — :git extended headers', () => {
  it('drops "\\ No newline at end of file" marker (not a content line)', () => {
    // Mis-parsing this as context inflates newCount → context-expand inserts
    // a phantom gap row.
    const raw = `diff --git a/no-newline.txt b/no-newline.txt
index e64015c0c3..26e4ff4f04 100644
--- a/no-newline.txt
+++ b/no-newline.txt
@@ -1,3 +1,3 @@
 line1
-line2
+MODIFIED
 line3
\\ No newline at end of file`
    const f = parseDiffContent(raw)[0]
    expect(f.filePath).toBe('no-newline.txt')
    expect(f.hunks[0].lines).toHaveLength(4)
    expect(f.hunks[0].newCount).toBe(3) // line1, MODIFIED, line3 — NOT 4
    expect(f.hunks[0].lines.map(l => l.type)).toEqual(['context', 'remove', 'add', 'context'])
  })

  it('mode-change-only: old/new mode lines, no hunks', () => {
    const raw = `diff --git a/mode.sh b/mode.sh
old mode 100644
new mode 100755`
    const f = parseDiffContent(raw)[0]
    expect(f.filePath).toBe('mode.sh')
    expect(f.hunks).toHaveLength(0)
    expect(f.header).toContain('old mode 100644')
    expect(f.header).toContain('new mode 100755')
  })

  it('git-style binary marker (different from jj-style "Binary file differs")', () => {
    const raw = `diff --git a/image.bin b/image.bin
index f6aa613aa0..e99cea4cf6 100644
Binary files a/image.bin and b/image.bin differ`
    const f = parseDiffContent(raw)[0]
    expect(f.filePath).toBe('image.bin')
    expect(f.hunks).toHaveLength(0)
    expect(f.header).toContain('Binary files a/image.bin and b/image.bin differ')
    expect(f.isBinary).toBe(true)
  })

  it('new file: new file mode + --- /dev/null', () => {
    const raw = `diff --git a/newfile.txt b/newfile.txt
new file mode 100644
index 0000000000..03a0d6dfaf
--- /dev/null
+++ b/newfile.txt
@@ -0,0 +1,1 @@
+NEW`
    const f = parseDiffContent(raw)[0]
    expect(f.filePath).toBe('newfile.txt')
    expect(f.header).toContain('new file mode 100644')
    expect(f.header).toContain('--- /dev/null')
    expect(f.hunks[0].lines).toEqual([{ type: 'add', content: '+NEW' }])
  })

  it('deleted file: deleted file mode + +++ /dev/null', () => {
    const raw = `diff --git a/deleted.txt b/deleted.txt
deleted file mode 100644
index ce01362503..0000000000
--- a/deleted.txt
+++ /dev/null
@@ -1,1 +0,0 @@
-hello`
    const f = parseDiffContent(raw)[0]
    expect(f.filePath).toBe('deleted.txt')
    expect(f.header).toContain('deleted file mode 100644')
    expect(f.header).toContain('+++ /dev/null')
    expect(f.hunks[0].lines).toEqual([{ type: 'remove', content: '-hello' }])
  })

  it('hunk header with trailing function context', () => {
    // jj :git includes the surrounding line after the second @@; the regex
    // is start-anchored only so the trailer is ignored for newStart/newCount.
    const raw = `diff --git a/f.go b/f.go
--- a/f.go
+++ b/f.go
@@ -47,2 +47,2 @@ func Fragment(node, context) {
-old
+new`
    const h = parseDiffContent(raw)[0].hunks[0]
    expect(h.newStart).toBe(47)
    expect(h.newCount).toBe(1)
    expect(h.header).toBe('@@ -47,2 +47,2 @@ func Fragment(node, context) {')
  })

  it('UTF-8 path (jj emits raw, not C-quoted)', () => {
    const raw = `diff --git a/üñî.txt b/üñî.txt
index ce01362503..14be0d41c6 100644
--- a/üñî.txt
+++ b/üñî.txt
@@ -1,1 +1,1 @@
-hello
+hello2`
    expect(parseDiffContent(raw)[0].filePath).toBe('üñî.txt')
  })

  it('index line attaches to header (not swallowed into hunk)', () => {
    const raw = `diff --git a/f.txt b/f.txt
index abc123..def456 100644
--- a/f.txt
+++ b/f.txt
@@ -1 +1 @@
-a
+b`
    const f = parseDiffContent(raw)[0]
    expect(f.header).toContain('index abc123..def456 100644')
    expect(f.hunks[0].lines).toHaveLength(2)
  })

  it('removed line whose content starts with -- is a hunk line, not a file marker', () => {
    // `--counter`, Lua/SQL/Haskell `--` comments etc render as `---…` in
    // unified diff. The `---`/`+++` file-marker branch must be gated on
    // !currentHunk or these lines disappear from the diff and skew newCount.
    const raw = `diff --git a/f.lua b/f.lua
--- a/f.lua
+++ b/f.lua
@@ -1,3 +1,2 @@
 keep
--- a comment was here
 keep2`
    const f = parseDiffContent(raw)[0]
    expect(f.hunks[0].lines).toHaveLength(3)
    expect(f.hunks[0].lines[1]).toEqual({ type: 'remove', content: '--- a comment was here' })
    expect(f.hunks[0].newCount).toBe(2)
    // Real file markers (before @@) still attach to the header.
    expect(f.header).toContain('--- a/f.lua')
    expect(f.header).toContain('+++ b/f.lua')
    expect(f.header).not.toContain('a comment was here')
  })

  it('added line whose content starts with ++ is a hunk line, not a file marker', () => {
    const raw = `Modified regular file f.c:
@@ -1,2 +1,3 @@
 keep
+++counter;
 keep2`
    const f = parseDiffContent(raw)[0]
    expect(f.hunks[0].lines).toHaveLength(3)
    expect(f.hunks[0].lines[1]).toEqual({ type: 'add', content: '+++counter;' })
    expect(f.hunks[0].newCount).toBe(3)
  })

  it('drops the trailing empty string from a newline-terminated diff', () => {
    // jj's `--tool :git` output is newline-terminated; raw.split('\n') leaves
    // a final '' that previously fell through to the hunk branch as a phantom
    // {type:'context', content:''} line, over-counting newCount by 1 in the
    // last hunk and shifting context-expand's trailing-gap boundary.
    const raw = 'Modified regular file f.go:\n@@ -1,2 +1,2 @@\n-old\n+new\n line2\n'
    const f = parseDiffContent(raw)[0]
    expect(f.hunks[0].lines).toHaveLength(3)
    expect(f.hunks[0].lines.map(l => l.type)).toEqual(['remove', 'add', 'context'])
    expect(f.hunks[0].newCount).toBe(2)
  })

  it('does not drop a trailing added-blank-line', () => {
    // `+` alone is a real added blank line. It precedes the trailing '' from
    // the terminating newline; only the latter should be dropped.
    const raw = 'Modified regular file f.go:\n@@ -1,1 +1,2 @@\n keep\n+\n'
    const f = parseDiffContent(raw)[0]
    expect(f.hunks[0].lines).toHaveLength(2)
    expect(f.hunks[0].lines[1]).toEqual({ type: 'add', content: '+' })
    expect(f.hunks[0].newCount).toBe(2)
  })

  it('parse(raw + "\\n") deep-equals parse(raw) — pop is a pure normalization', () => {
    // Locks the invariant: the trailing-newline pop only removes the spurious
    // '' from split() and never alters the parse of the actual content.
    const raw = `diff --git a/f.lua b/f.lua
--- a/f.lua
+++ b/f.lua
@@ -1,3 +1,2 @@
 keep
--- a comment was here
 keep2`
    expect(parseDiffContent(raw + '\n')).toEqual(parseDiffContent(raw))
  })

  it('--/++ content as the LAST hunk line of a newline-terminated diff', () => {
    // The only place the trailing-newline pop and the !currentHunk gate
    // interact: the '' after the final `---…` content line must be dropped,
    // and the `---…` line itself must not be misclassified as a file marker.
    const raw = '@@ -1,2 +1,1 @@\n keep\n--- comment\n'
    const f = parseDiffContent(raw)[0]
    expect(f.hunks[0].lines).toHaveLength(2)
    expect(f.hunks[0].lines[1]).toEqual({ type: 'remove', content: '--- comment' })
    expect(f.hunks[0].newCount).toBe(1)
  })
})

describe('parseDiffContent — mode changes', () => {
  it('reads old and new mode from the git header (jj 0.40/0.48)', () => {
    const files = parseDiffContent([
      'diff --git a/mode.sh b/mode.sh', 'old mode 100644', 'new mode 100755',
      'diff --git a/tofile b/tofile', 'old mode 100644', 'new mode 120000', 'index 6a69f92020..f98eb10ae8',
      '--- a/tofile', '+++ b/tofile', '@@ -1,1 +1,1 @@ elsewhere', '-f', '+elsewhere', '\\ No newline at end of file',
      'diff --git a/new.sh b/new.sh', 'new file mode 100755', 'index 0000000000..3e757656cf', '--- /dev/null', '+++ b/new.sh', '@@ -0,0 +1,1 @@', '+x', '',
    ].join('\n'))
    expect(files.map(f => [f.filePath, f.modeChange])).toEqual([
      ['mode.sh', { from: '100644', to: '100755' }],
      ['tofile', { from: '100644', to: '120000' }],
      ['new.sh', undefined],
    ])
    expect(files[0].hunks).toEqual([])
  })
})

describe('newSideAddedLines', () => {
  const hunk = (newStart: number, types: ('add' | 'remove' | 'context')[]) => ({
    header: '@@', oldStart: 1, newStart, newCount: 0,
    lines: types.map(type => ({ type, content: '' })),
  })

  it('collects add lines, advances on context, skips remove', () => {
    // newStart=5: ctx@5, add@6, rem(no advance), add@7, ctx@8
    const s = newSideAddedLines([hunk(5, ['context', 'add', 'remove', 'add', 'context'])])
    expect([...s].sort()).toEqual([6, 7])
  })

  it('handles multi-hunk — counter resets per hunk', () => {
    const s = newSideAddedLines([
      hunk(1, ['add', 'context']),       // add@1
      hunk(10, ['context', 'add']),      // add@11
    ])
    expect([...s].sort((a, b) => a - b)).toEqual([1, 11])
  })

  it('all-removed hunk yields empty set', () => {
    expect(newSideAddedLines([hunk(1, ['remove', 'remove'])]).size).toBe(0)
  })

  it('empty hunks → empty set', () => {
    expect(newSideAddedLines([]).size).toBe(0)
  })
})

describe('hunkIndexForLine', () => {
  const mk = (oldStart: number, newStart: number, types: ('add' | 'remove' | 'context')[]) => ({
    header: '@@', oldStart, newStart,
    newCount: types.filter(t => t !== 'remove').length,
    lines: types.map(type => ({ type, content: '' })),
  })
  // Hunk 0: old 5-7 (rem,ctx,ctx), new 5-7 (ctx,ctx,add). Hunk 1: old 20-20, new 20-21.
  const hunks = [
    mk(5, 5, ['remove', 'context', 'context', 'add']),
    mk(20, 20, ['context', 'add']),
  ]

  it('new-side: line in first hunk', () => {
    expect(hunkIndexForLine(hunks, 6, 'new')).toBe(0)
  })
  it('new-side: line in second hunk', () => {
    expect(hunkIndexForLine(hunks, 21, 'new')).toBe(1)
  })
  it('new-side: line between hunks → -1', () => {
    expect(hunkIndexForLine(hunks, 15, 'new')).toBe(-1)
  })
  it('new-side: default param is new', () => {
    expect(hunkIndexForLine(hunks, 21)).toBe(1)
  })
  it('old-side uses oldStart + oldCount', () => {
    expect(oldCount(hunks[0])).toBe(3) // rem + ctx + ctx
    expect(hunkIndexForLine(hunks, 5, 'old')).toBe(0)
    expect(hunkIndexForLine(hunks, 7, 'old')).toBe(0)
    expect(hunkIndexForLine(hunks, 8, 'old')).toBe(-1)
  })
  it('empty hunks → -1', () => {
    expect(hunkIndexForLine([], 1)).toBe(-1)
  })
})

describe('withRenameSources', () => {
  const file = (path: string, renamed_from?: string[]): FileChange =>
    ({ type: renamed_from ? 'R' : 'M', path, additions: 1, deletions: 0, conflict: false, conflict_sides: 0, renamed_from })
  const files = [file('new.ts', ['old.ts']), file('c.ts')]

  it('adds the source path of a selected rename so both halves move together', () => {
    expect(withRenameSources(['new.ts'], files)).toEqual(['old.ts', 'new.ts'])
  })
  it('leaves ordinary and unknown paths alone', () => {
    expect(withRenameSources(['c.ts', 'nope.ts'], files)).toEqual(['c.ts', 'nope.ts'])
  })
  // One revision edits old.ts, another renames it: old.ts has a row of its own.
  it('leaves a source with a row of its own to that row', () => {
    const both = [...files, file('old.ts')]
    expect(withRenameSources(['new.ts'], both)).toEqual(['new.ts'])
    expect(withRenameSources(['new.ts', 'old.ts'], both)).toEqual(['new.ts', 'old.ts'])
  })
  it('names each source once, and all of a file that several revisions renamed to', () => {
    const several = [file('x.ts', ['a.ts', 'b.ts']), file('y.ts', ['a.ts'])]
    expect(withRenameSources(['x.ts', 'y.ts'], several)).toEqual(['a.ts', 'b.ts', 'x.ts', 'y.ts'])
  })
})

describe('fileChangesOf', () => {
  // jj 0.40/0.48 `diff --git` output, one file of each kind.
  const raw = [
    'diff --git a/added.txt b/added.txt', 'new file mode 100644', 'index 0000000000..3e757656cf', '--- /dev/null', '+++ b/added.txt', '@@ -0,0 +1,2 @@', '+new', '+line',
    'diff --git a/blob.bin b/blob.bin', 'index 677273046b..e59aa70e7c 100644', 'Binary files a/blob.bin and b/blob.bin differ',
    'diff --git a/copysrc.txt b/copied.txt', 'copy from copysrc.txt', 'copy to copied.txt',
    'diff --git a/del.txt b/del.txt', 'deleted file mode 100644', 'index 286c5f5776..0000000000', '--- a/del.txt', '+++ /dev/null', '@@ -1,1 +0,0 @@', '-gone',
    'diff --git a/empty.txt b/empty.txt', 'new file mode 100644', 'index 0000000000..e69de29bb2',
    'diff --git a/mode.sh b/mode.sh', 'old mode 100644', 'new mode 100755',
    'diff --git a/mid.txt b/mid.txt', 'index 190423f88f..05669bd84d 100644', '--- a/mid.txt', '+++ b/mid.txt', '@@ -1,3 +1,3 @@', ' 1', '-2', '+two', ' 3',
    'diff --git a/ren.txt b/ren2.txt', 'rename from ren.txt', 'rename to ren2.txt', '',
  ].join('\n')
  const mk = (path: string, type: string, additions: number, deletions: number, conflict = false) =>
    ({ type, path, additions, deletions, conflict, conflict_sides: conflict ? 2 : 0 })

  it('reads status from the header and counts from the hunks, as jj diff --stat does', () => {
    expect(fileChangesOf(parseDiffContent(raw), [])).toEqual([
      mk('added.txt', 'A', 2, 0), mk('blob.bin', 'M', 0, 0), mk('copied.txt', 'C', 0, 0), mk('del.txt', 'D', 0, 1),
      mk('empty.txt', 'A', 0, 0), mk('mode.sh', 'M', 0, 0), mk('mid.txt', 'M', 1, 1), mk('ren2.txt', 'R', 0, 0),
    ])
  })

  it('lists only what the diff holds: a per-commit file list summed over several revisions does not', () => {
    // multiA adds g.txt and mf.txt; multiB deletes g.txt and edits mf.txt.
    // /api/files over both lists g.txt, and mf.txt as modified (+2) from multiB.
    const combined = [
      'diff --git a/mf.txt b/mf.txt', 'new file mode 100644', 'index 0000000000..b5692e52ea', '--- /dev/null', '+++ b/mf.txt', '@@ -0,0 +1,2 @@', '+m1', '+m2', '',
    ].join('\n')
    const perCommit = [mk('g.txt', 'D', 1, 1), mk('mf.txt', 'M', 2, 0)]
    expect(fileChangesOf(parseDiffContent(combined), perCommit)).toEqual([mk('mf.txt', 'A', 2, 0)])
  })

  it('keeps conflict state, and conflicted files the diff does not hold, after the rest', () => {
    const known = [mk('conf.txt', 'M', 0, 0, true), mk('mid.txt', 'M', 9, 9, true)]
    const got = fileChangesOf(parseDiffContent(raw), known)
    expect(got.find(f => f.path === 'mid.txt')).toEqual(mk('mid.txt', 'M', 1, 1, true))
    expect(got.at(-1)).toEqual(known[0])
  })
})
