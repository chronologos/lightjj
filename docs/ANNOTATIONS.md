# Inline Diff Annotations

Per-line review comments for agent-iteration workflows. Supports the loop: user reviews → leaves feedback → exports → agent iterates → annotations auto-re-anchor → loop.

## The jj model

**Agent mutates the same revision** (same `change_id`, new `commit_id` per edit). jj's evolog captures every iteration:

```
change_id: xyz (stable)
├── commit abc123 (evolog step 1: agent's first attempt)
├── commit def456 (evolog step 2: after user feedback round 1)
└── commit ghi789 (evolog step 3: current)
```

Annotations are keyed by `change_id` — they survive iterations. `createdAtCommitId` attributes each annotation to a specific evolog step, and is the `from` side of the re-anchor inter-diff.

## Data flow

```
┌─────────────────────────────────────────────────────────────┐
│                                                             │
│  DiffPanel $effect tracks diffTarget.{changeId, commitId}   │
│      │                                                      │
│      ▼                                                      │
│  annotations.load(changeId, commitId)                       │
│      │                                                      │
│      ├─► GET /api/annotations?changeId=X                    │
│      │       ($XDG_CONFIG_HOME/lightjj/annotations/X.json)  │
│      │                                                      │
│      ├─► Group by createdAtCommitId                         │
│      │                                                      │
│      ├─► For each group: diffRange(createdAt, current)      │
│      │       (one call per snapshot, scoped to files)       │
│      │                                                      │
│      ├─► reanchor(ann, hunks) → {lineNum, status}           │
│      │                                                      │
│      └─► placement (session-only; never written back)       │
│                                                             │
│  Agent iterates → fsnotify → SSE → onStale → loadLog()      │
│      → diffTarget.commitId changes → effect fires → reload  │
│                                                             │
└─────────────────────────────────────────────────────────────┘
```

## Re-anchoring (`annotations.svelte.ts:reanchor`)

The stored `lineNum` is relative to `createdAtCommitId` and never changes; the current line and orphan status are recomputed on every load into a session-only `placement`. (Writing the moved line back against the unmoved baseline re-applied the same delta on every visit.) Exports read `store.effective`.

Two stages, composed:

### Stage 1: diff-delta adjustment
For each hunk in `diffRange(createdAtCommitId, currentCommitId)` that ends **above** the annotation's original line (old side), accumulate `hunkDelta = adds - removes`. Pure arithmetic — exact for insertions/deletions above the annotated line.

### Stage 2: content verification
If the hunk **spans** the annotation's line, search its new-side lines for `ann.lineContent` (exact match). Handles moves/rewrites within a hunk.

If delta-adjusted line's content doesn't match the snapshot and no spanning hunk found it, scan ±5 lines (fuzzy window). If still no match → orphaned (for this session).

**Orphaned ≈ addressed.** The agent deleted or rewrote the line — likely fixed what the comment asked for. Surfaced in a "possibly addressed" panel for one-click resolve.

## Storage

`$XDG_CONFIG_HOME/lightjj/annotations/{changeId}.json`, where `changeId` is the change's 12-character id (jj's `.short()`, as the log shows it). The server keys every request by it (`annotationKey`, annotations.go), whatever id names the change: the full change id, a unique prefix, or a commit id of the change — the UI sends a divergent or hidden row's commit id (`effectiveId`), so a divergent change's comments show on every copy and outlive the divergence. Earlier builds kept a file per id form (`{fullId}.json`, `{commitId}.json`, `{prefix}.json`); such a file moves into the change's the first time a request names the change by that same id, if the id is 12 or more characters. A comment whose id the change's file already holds for a different comment (agents choose their ids) moves in as `<id>-<old file's id>`, so both are kept. A shorter prefix's file stays where it is, and nothing reads it any more: the prefix may name a different change by now. So does a file that is write-protected, unreadable, corrupt or can't be removed (each logged): moved out of a file that stays, its comments would come back after every delete.

**Why server-side, not localStorage:** originally because workspace spawning ran child processes on different ports (isolated localStorage per origin). Workspaces are now in-process tabs (single origin), but server-side storage is still right — survives `localStorage.clear()`, works across browsers. SSH mode stores annotations on the **local** machine (`os.UserConfigDir()` — same as config) — only jj commands are proxied over SSH.

**Path safety:** a `changeId` that isn't a change id or a commit id (k–z or hex, at most 64 characters) is refused before jj or the filesystem sees it, and the key is checked again against `^[a-z0-9]{1,64}$` before embedding in the path. Blocks `../`, null bytes, revset syntax, etc.

**GC:** Last annotation deleted → file removed. `jj abandon` of the change leaves a stranded file; manual cleanup or future `jj abandon` hook.

## UX surfaces

| Surface | Trigger | Location |
|---|---|---|
| 💬 Gutter badge | Line has annotations | `DiffFileView` — right-edge absolute positioned, severity-colored, dashed outline = orphaned |
| Context menu "💬 Annotate" | Right-click diff line | `DiffPanel:openDiffLineContextMenu` — single-rev + single-line only |
| `AnnotationBubble` popup | Click badge / Annotate menu | Overlay dialog: severity select + textarea + ⌘Enter save |
| Summary bar | `openAnns.length > 0` | Between file-list-bar and diff-toolbar. Clickable chips + "Export ↗" button |
| Palette commands | "Export annotations (markdown/JSON)" | `App.svelte:staticCommands` — copies to clipboard |

## Export formats

**Markdown** (for text-prompt agents): groups by file, sorts by line, skips resolved, notes orphaned.

**JSON** (programmatic): `{changeId, commitId, annotations: [{file, line, context, comment, severity, status}]}`

## API

| Method | Endpoint | |
|---|---|---|
| `GET` | `/api/annotations?changeId=X` | → `Annotation[]` (empty if missing; 500 if unreadable or corrupt). `X` (here and below): any id of the change, or a commit id of it; 400 if it names no change or is a prefix jj calls ambiguous (a change id of 12+ characters is taken as given) |
| `POST` | `/api/annotations` | Upsert by `id` within `changeId` file. A corrupt file is moved to `<file>.corrupt-<ts>` first, never overwritten |
| `DELETE` | `/api/annotations?changeId=X&id=Y` | Remove by id; file deleted if last |
| `DELETE` | `/api/annotations?changeId=X` | Clear all (remove file) |

## Deferred (follow-up)

- **Evolog badge counts** — `💬 5→3` per evolog step showing how many annotations each iteration addressed
- **Levenshtein re-anchor** — current `reanchor()` does exact content match only; edited-but-similar lines orphan
- **Inline bubble** — currently overlay popup. True inline insertion between diff lines needs `DiffFileView` hunk-loop changes
