# Architecture

## Overview

lightjj is a browser-based UI for the Jujutsu (jj) version control system. It follows a two-process model: a Go backend that shells out to `jj` CLI, and a Svelte SPA frontend served as embedded static files.

```mermaid
%%{init: {'theme': 'base', 'themeVariables': {
  'primaryColor':'#F2F0E5',
  'primaryTextColor':'#100F0F',
  'primaryBorderColor':'#6F6E69',
  'secondaryColor':'#E6E4D9',
  'tertiaryColor':'#DAD8CE',
  'lineColor':'#6F6E69',
  'textColor':'#100F0F'
}}}%%
flowchart TD
    classDef blue fill:#E1ECEB,stroke:#205EA6,color:#205EA6
    classDef green fill:#EDEECF,stroke:#66800B,color:#66800B
    classDef orange fill:#FFE7CE,stroke:#BC5215,color:#BC5215
    classDef purple fill:#F0EAEC,stroke:#5E409D,color:#5E409D
    classDef cyan fill:#DDF1E4,stroke:#24837B,color:#24837B

    subgraph browser["Browser"]
        components["Svelte Components<br/><small>RevisionGraph · DiffPanel · DiffFileView</small>"]:::blue
        api["api.ts<br/><small>commit_id LRU cache · op-id tracking</small>"]:::orange
        components --> api
    end

    subgraph go["Go Binary — single process, //go:embed frontend-dist/"]
        handlers["HTTP Handlers<br/><small>internal/api</small>"]:::blue
        builders["Command Builders<br/><small>internal/jj — pure, []string out</small>"]:::green
        parsers["Output Parsers<br/><small>ParseGraphLog · ParseFilesTemplate · ParseBookmarks</small>"]:::green
        runner["CommandRunner interface<br/><small>internal/runner</small>"]:::purple
        local["LocalRunner<br/><small>exec jj</small>"]:::purple
        ssh["SSHRunner<br/><small>exec ssh host jj</small>"]:::purple
        mock["MockRunner<br/><small>testutil — Expect/Verify</small>"]:::purple

        handlers --> builders
        handlers --> parsers
        handlers --> runner
        runner --> local
        runner --> ssh
        runner -.-> mock
    end

    jjlocal[("jj CLI<br/><small>local .jj</small>")]:::cyan
    jjremote[("jj CLI<br/><small>remote host</small>")]:::cyan

    api <==>|"JSON + X-JJ-Op-Id"| handlers
    local --> jjlocal
    ssh --> jjremote
```

**API endpoints:**

*Drift-checked by `TestArchitectureEndpointTableInSync` (internal/api/architecture_doc_test.go): every route registered in `routes()` must appear here and every `/api` row here must be a registered route. Update both together (see CLAUDE.md "Adding a new operation").*

**Log & revision data**

| Method | Path | Purpose |
|--------|------|---------|
| GET | `/api/log` | Graph log for a revset (with limit) |
| GET | `/api/revision-meta` | Files + description without diff (progressive rendering) |
| GET | `/api/description` | Commit description text |
| GET | `/api/divergence` | Divergent commits + descendants dataset (classified client-side) |
| GET | `/api/stale-immutable` | Immutable divergent commits (force-push leftovers), grouped |

**Files & diffs**

| Method | Path | Purpose |
|--------|------|---------|
| GET | `/api/diff` | Unified diff for a revision or revset |
| GET | `/api/diff-range` | Diff between two commits (`--from`/`--to`) |
| GET | `/api/files` | File list + stats + conflict status (one `FilesTemplate` call) |
| GET | `/api/file-show` | File content at a revision (conflict view, inline editor) |
| GET | `/api/file-raw` | Raw bytes with Content-Type (markdown images; CSP-hardened) |
| GET | `/api/file-history` | Log scoped to commits touching one file (`full=1` drops the mutable() scope; `at=<rev>` returns only the newest at or before that revision, one per side of a merge that combined several) |
| GET | `/api/file-tree` | One directory's children in a revision's FULL tree (dirs first; per-commit cached `jj file list` index) |
| GET | `/api/file-tree/search` | Ranked fuzzy path search over a revision's full tree (same cached index) |
| POST | `/api/index-paths` | Build jj's changed-path index (streamed output) |
| POST | `/api/file-write` | Write file to working copy (path-validated). Optional `expect_change_id` / `expect_commit_id` (one copy of a divergent change: `@` is that commit or a later version of it that no other copy also comes from) / `base_commit_id` preconditions → 409 `wc_moved` / `content_changed`; a file that already holds `content` is no conflict, so a save can be sent again; one runs at a time; returns the resulting `commit_id` |
| POST | `/api/open-file` | Open file in the user's editor (`{file}`/`{urlpath}`/`{line}` substitution) |

**Mutations**

| Method | Path | Purpose |
|--------|------|---------|
| POST | `/api/new` | Create child revision (`jj new`) |
| POST | `/api/edit` | Check out a revision (`jj edit`) |
| POST | `/api/abandon` | Abandon revisions |
| POST | `/api/metaedit-change-id` | Assign fresh change-id (divergence "split identity") |
| POST | `/api/describe` | Set description (stdin via `RunWithInput`); optional `base_commit_id` refuses it if the description changed since (409 `content_changed`), unless it is already the one sent; one runs at a time |
| POST | `/api/restore` | Reset listed files to parent content |
| POST | `/api/restore-from` | Restore content from one revision into another (its whole tree). Optional `own_changes` (the evolog's restore): `from`'s own changes on `to`'s current parents, keeping what they brought → 409 `parents_changed` where that needs a merge (a path both the parents and either version changed, or another number of parents) |
| POST | `/api/rebase` | Rebase (`-r`/`-s`/`-b` × `-d`/`--insert-after`/`--insert-before`); `destination` (single) or `destinations[]` (megamerge edit-parents — repeated `-d` per parent); a source or destination naming a hidden commit is 409 `hidden_revision` |
| POST | `/api/squash` | Squash selected files into a target revision; `description_mode` (destination/source/combine) picks which description survives; a source or destination naming a hidden commit is 409 `hidden_revision`; some files of several revisions, where jj would leave what is above on the old copies, is 409 `squash_splits_history` (`checkSquashSplit`) unless `keep_emptied` |
| POST | `/api/split` | Split revision by file selection; `description` goes to the commit that keeps the listed files (and the change id) |
| POST | `/api/split-hunks` | Hunk-level split via `jj split --tool` re-entry (local-only) |
| POST | `/api/undo` | Undo the last operation; 409 when it is another workspace's or a working-copy snapshot (undo.go) |
| POST | `/api/commit` | Commit working copy with a message; optional `base_commit_id` as for describe, and `expect_change_id` / `expect_commit_id` (which change `@` must still be) as for file-write → 409 `wc_moved` |
| POST | `/api/snapshot` | On-demand working-copy snapshot (tab focus) |
| POST | `/api/unlock-repo` | Remove the workspace's stale git `index.lock`; `removed` says whether there was one |

A revision a mutation rewrites, builds on or lands on that names a hidden commit (rewritten or abandoned) is 409 `hidden_revision`: jj would bring it back, as one more copy of its change when it was rewritten. That covers new, edit, describe, metaedit-change-id, restore, restore-from's `to`, split, split-hunks, resolve, merge-resolve (without `base_commit_id`, which refuses it as `revision_changed`), rebase and squash (sources and destinations), workspace add's `revision`, bookmark set/move/advance, and git push's `--change` values (`streamMutationOn`, before the stream starts) (`checkHidden`, expect.go). Bookmark track and set-to-remote land the local bookmark on the remote bookmark's target (`jj.RemoteBookmark`: `remote_bookmarks(exact:"name", exact:"remote")`, not the symbol `"name"@"remote"`, which from jj 0.48 names a same-named remote tag first), which after a pushed commit is rewritten locally is the old, hidden version: `checkRemoteTarget` (expect.go) refuses that with the same code, naming `name@remote`, answers set-to-remote's missing remote bookmark with 409 `no_remote_bookmark` and its conflicted one (several targets) with 409 `not_one_revision` (track of a bookmark not yet on the remote is jj's "not created yet" tracking, and goes; track of a conflicted one goes too, and the local bookmark takes on the conflict). Not abandon (jj skips a hidden revision and says so), not restore-from's `from` (the evolog restores old versions, which are hidden), and not untrack, which moves no bookmark.

In SSH mode, an error with the code `connection_lost` (500, or on a streamed command's last line) doesn't mean that the command failed: the SSH connection broke while it ran, and it may still be running or have completed (`runner.ConnectionLost`). After a file-write the file is either unchanged or saved whole; so it is after one that failed with `SSH connection to … failed` and no code, when ssh lost the connection before the remote's first answer or never had one. The exception is an alias whose script signals its own process group (`kill 0`) on a remote whose login shell isn't bash, zsh or ksh: it gets the code too, though the connection is fine and the script has ended, because the signal also ends a login shell such as dash or fish, and ssh reports both alike. A connection that never opened has no code: nothing ran.

A file path that restore or split by files names and that matches no file is 409 `paths_unmatched`, naming the paths (whole, and escaped where a character doesn't print or a space sits at an edge, a newline included, though jj prints them raw) and saying whether anything changed: jj only warns and exits 0, and then changes nothing (restore) or makes an empty commit (split). Both look in the revision's tree and its parent's, so the warning means a client bug (a misread diff header, a stale file list), never what was asked (`unmatchedPaths`, server.go). Squash is left alone: it looks only in what it takes from each source, so it gives the same warning about a deletion, or a rename's source, that it did move.

**Bookmarks**

| Method | Path | Purpose |
|--------|------|---------|
| GET | `/api/bookmarks` | Local + remote bookmark list with sync state |
| POST | `/api/bookmark/set` | Create or set bookmark at a revision |
| POST | `/api/bookmark/delete` | Delete bookmark (deletes remote on next push) |
| POST | `/api/bookmark/move` | Move bookmark (`--allow-backwards`) |
| POST | `/api/bookmark/advance` | Advance bookmark to a revision |
| POST | `/api/bookmark/forget` | Forget bookmark (no remote deletion) |
| POST | `/api/bookmark/track` | Track a remote bookmark |
| POST | `/api/bookmark/untrack` | Untrack a remote bookmark |
| POST | `/api/bookmark/set-to-remote` | Reset local bookmark to its remote position |

**Git**

| Method | Path | Purpose |
|--------|------|---------|
| GET | `/api/remotes` | Git remotes + the forge (`github`/`gitlab`) and web URL of the repo PRs go to (empty if none), and of each remote on that forge (`repo_urls`), for new-PR/MR URLs |
| POST | `/api/git/push` | `jj git push` (streamed; flag-whitelisted); a `--change` naming a hidden commit is 409 `hidden_revision`, before the stream starts; one whose change is gone or divergent ends the stream with the code `not_one_revision`. Naming no bookmark or revision pushes the bookmarks up to `@`, so the UI then sends `expect_change_id` / `expect_commit_id` (which change `@` must still be) as for commit → 409 `wc_moved`, also before it. Bookmarks only: a push that names none (`--all`, `--tracked`, `--deleted` or no such flag) runs jj's dry run first and then pushes the bookmarks it lists by name, since jj 0.44 and later would push tags too |
| POST | `/api/git/fetch` | `jj git fetch` (streamed; flag-whitelisted) |

**Conflicts & merge**

| Method | Path | Purpose |
|--------|------|---------|
| GET | `/api/conflicts` | Conflicted files across mutable commits (merge view) |
| POST | `/api/resolve` | Resolve a conflicted file with `:ours`/`:theirs` |
| POST | `/api/merge-resolve` | Apply MergePanel result via `jj resolve --tool` (local-only), or with `side` (`ours`/`theirs`, no `content`) resolve to that whole side with jj's `:ours`/`:theirs` (either mode; deletes the file where that side deleted it). Optional `base_commit_id` (the commit the conflict was read from) → 409 `content_changed` if the file at the revision changed since, `revision_changed` if the revision is gone or hidden (a failed snapshot is 500 with jj's error); returns the revision's resulting `commit_id` |

**Operation & evolution log**

| Method | Path | Purpose |
|--------|------|---------|
| GET | `/api/oplog` | Operation log entries |
| GET | `/api/op/show` | Single operation detail (`jj op show`) |
| POST | `/api/op/undo` | Undo a specific operation |
| POST | `/api/op/restore` | Restore repo to an operation |
| GET | `/api/evolog` | Evolution log with predecessor commit IDs (per-step diffs via `/api/diff-range`) |

**Annotations & doc comments**

| Method | Path | Purpose |
|--------|------|---------|
| GET | `/api/annotations` | List review comments for a change |
| POST | `/api/annotations` | Upsert a review comment |
| DELETE | `/api/annotations` | Delete one comment, or all for a change |
| GET | `/api/doc-comments` | List doc-mode comments for a path |
| POST | `/api/doc-comments` | Upsert a doc-mode comment |
| DELETE | `/api/doc-comments` | Delete a doc-mode comment (cascades to replies) |
| POST | `/api/doc-comments/batch` | Upsert many doc comments atomically (all-or-nothing) |

**Workspaces & tabs**

| Method | Path | Purpose |
|--------|------|---------|
| GET | `/api/workspaces` | Current workspace + list with paths |
| POST | `/api/workspace/add` | Create sibling-directory workspace (local-only); optional `revision` parent |
| POST | `/api/workspace/forget` | Stop tracking a workspace by name (dir left on disk); 409 if the workspace is open as another tab |
| POST | `/api/workspace/rename` | Rename the current workspace |
| POST | `/api/workspace/update-stale` | Recover a stale working copy (current workspace) |
| POST | `/api/workspace/update-stale-other` | Recover a stale working copy of a sibling workspace by `name` (RunRawMutation `-R path`) |

Tab routes are host-level (registered by `TabManager` in `tabs.go`, not in `routes()`):

| Method | Path | Purpose |
|--------|------|---------|
| GET | `/tabs` | List open tabs |
| POST | `/tabs` | Open a repo path as a new tab (`TabResolve` validates/canonicalizes) |
| DELETE | `/tabs/{id}` | Close a tab (refuses the last one) |
| any | `/tab/{id}/*` | Dispatch to that tab's per-repo Server routes |

**Config**

| Method | Path | Purpose |
|--------|------|---------|
| GET | `/api/config` | Parsed config values (JSON) |
| POST | `/api/config` | Patch config keys (comment-preserving merge) |
| PATCH | `/api/config` | The same. The page saves single choices of `remoteVisibility` and `hiddenCommentAuthors` this way, so that a server too old to merge them refuses instead of overwriting the key |
| GET | `/api/config/raw` | Raw JSONC config text (ConfigModal) |
| POST | `/api/config/raw` | Save raw JSONC config text |

**Machine state** (state.json — values lightjj writes itself; never mixed into the human-edited config.json)

| Method | Path | Purpose |
|--------|------|---------|
| GET | `/api/state/recent-actions` | Recency timestamps (namespace → key → ms) for recency-sorted UI |
| POST | `/api/state/recent-actions` | Replace the recency-timestamp map |

`openTabs` also lives in state.json but has no HTTP surface — it is written by the tab manager (`AddOpenTab`/`RemoveOpenTab`, one entry at a time) and read at startup (`ReadPersistedTabs`).

**Metadata & integrations**

| Method | Path | Purpose |
|--------|------|---------|
| GET | `/api/info` | Hostname, repo path, mode, default remote, jj version + whether it is below the supported floor (`jj_too_old`, `min_jj_version`) |
| GET | `/api/aliases` | User-configured jj aliases |
| GET | `/api/revset-symbols` | Revset aliases (jj's built-in ones included) and local tag names, for filter-bar completion |
| POST | `/api/alias` | Run a configured alias (validated against config; streamed output; jj opens no editor for it: one that wants one fails with `code: needs_editor`, unless it names its own or a script it runs opens it). It has no terminal, so no program in it can ask for a password in lightjj's, and on macOS and Linux Ctrl-C there doesn't reach it: lightjj ends it before exiting (`TabManager.StopAliases`), and passes Ctrl-C and the terminal's closing on to what it left running in the background (`SignalLeft`), but not on an SSH remote. Its first line, `{"run":id}`, is what cancels it |
| POST | `/api/alias/cancel` | Stop an alias run by that id, and everything it started (404 `not_running` once it has ended); its stream ends with `code: alias_cancelled`, `alias_left_lock` when a Git lock file is there afterwards (its path is the output's last line), or `alias_not_stopped` when some of it may still run |
| GET | `/api/pull-requests` | Open PR/MR info per bookmark via `gh` or `glab` (own `@me` set ∪ recent same-repo PRs; `mine` flag). While the CLI fails, the last listing with `stale` set; 502 `no_pr_list` if there is none yet for the repository the remotes name |
| GET | `/api/symbol` | rg-backed symbol definition lookup |

**Agent & automation**

| Method | Path | Purpose |
|--------|------|---------|
| GET | `/api` | Discovery index pointing at docs + capabilities |
| GET | `/api/agent` | Embedded agent API documentation (markdown) |
| GET | `/api/capabilities` | API version + registered action list |
| POST | `/api/navigate` | Broadcast navigation hint (change/file/comment and/or graph `revset`) to connected UIs (via SSE); 409 when no browser views this tab |
| GET | `/api/focus` | Last view reported by the frontend (incl. applied `revset`) |
| POST | `/api/focus` | Frontend reports its current view |

**Events (SSE)**

| Method | Path | Purpose |
|--------|------|---------|
| GET | `/api/events` | SSE stream: `state` (op-id, stale working copy, poll error, revision of `GET /tabs`) and `nav` hints |

## Layer Responsibilities

### Command Builders (`internal/jj/`)

Pure functions with zero side effects. Each function takes parameters and returns a `[]string` of jj CLI arguments. No execution, no I/O.

```go
func Rebase(from SelectedRevisions, to string, ...) CommandArgs
// Returns: ["rebase", "-r", "abc", "-d", "def"]
```

Also contains data models and parsers:
- `Commit` — includes `ChangePrefix`/`CommitPrefix` for highlighted IDs, `Immutable` bool (from `◆` glyph), `Divergent` bool (from template `divergent` expression), `WorkingCopies []string` (for multi-workspace display)
- `Bookmark` — bookmark model + output parsers
- `FileChange` — file change model with `ConflictSides int`. `FilesTemplate`/`ParseFilesTemplate` combine `self.diff().stat().files()` (status char, destination path, exact `lines_added`/`lines_removed` integers) and `conflicted_files.map()` (path + `conflict_side_count`) in a single `jj log -T` call. Multi-revision revsets emit the template per-commit; the parser sums stats on duplicate paths and keeps the first-seen type (newest commit in jj's default order).
- `SelectedRevisions` — multi-revision selection helper
- `Workspace` — workspace model; `WorkspaceList` builder uses `WorkspaceRef.name()` + `.target()` template methods in a json() record (no `": "` delimiter parsing; names come back bare, not quoted)

**Template-based structured output** — When jj exposes a template method for the data you need, use it instead of parsing human-readable output. `FilesTemplate` replaced three separate subprocesses (`DiffSummary`, `DiffStat`, `ConflictedFiles`) plus a `\d+ \| \d+ [+-]*` regex and a `{src => dst}` brace-expansion resolver — the template gives you integers and destination paths directly, exits 0 on clean revisions, and tolerates arbitrary filenames. See `jj help -k templates` before adding text-based parsers.

### Command Runner (`internal/runner/`)

The single seam between HTTP handlers and subprocess execution:

```go
type CommandRunner interface {
    Run(ctx, args)                 → ([]byte, error)        // jj subcommand
    RunWithInput(ctx, args, stdin) → ([]byte, error)        // jj subcommand + stdin
    RunForMutation(ctx, args, stdin) → (stdout, stderr, err) // separate stderr for warning detection
    StreamCombined(ctx, args)      → (io.ReadCloser, error) // jj subcommand, streaming
    RunRaw(ctx, argv)              → ([]byte, error)        // non-jj binary (gh)
}
```

Two implementations:
- **LocalRunner** — executes `jj <args>` as a local subprocess with `Dir` set to the repo path. `RunRaw` execs `argv[0]` directly in the same dir.
- **SSHRunner** — runs jj commands as the sh script `cd -- <path> && set -- jj -R . <args>`, delegating to LocalRunner with `Binary: "ssh"`. `RunRaw` runs `cd -- <path> && set -- <argv>` — `gh` has no `-R` equivalent, it infers the repo from cwd. The remote login shell never reads the script itself: it gets a fixed `sh -c` trampoline holding the script as printf octal escapes (`remoteCommand`); sh reads it in the C locale and then execs `"$@"` with the user's own locale. Before the first command, a probe checks that the remote passes it through unchanged, and nothing runs where it doesn't; runners for one host (`ForRepo`, one per tab) share that check. At startup, a remote that changes the probe or refuses to run it (`ErrLoginShell`, `ErrRemoteRefused`) stops lightjj with the reason; a lost connection or a timeout doesn't.

`RunRaw` exists so sidecar tooling runs **where the repo lives**. `gh pr list` on your laptop against an SSH-remote repo would look for a `.git` in the wrong place; routing it through the runner sends the command to the remote host with its `gh auth` state.

### API Layer (`internal/api/`)

Thin HTTP handlers. Each handler: parses request → calls command builder → executes via runner → returns JSON. No business logic — just plumbing.

**Generic mutation factory.** Handlers whose body is exactly decode→validate→build→`runMutation` don't exist as named functions: the route line in `routes()` is the handler, via `mutation[Req](s, validate, build)` (handlers.go). Each request struct carries `validate()`/`build()` methods; the route line passes them as method expressions (`mutation(s, newRequest.validate, newRequest.build)`). Families that share one request shape (op undo/restore, the bookmark operations) keep thin adapter factories (`opMutation`, `bookmarkMutation`, …) that delegate to `mutation()`. Handlers with extra behavior — stdin (describe), streaming (git push/fetch, alias), runner-backed validation (alias), non-400 guard statuses (workspace forget), server-state-dependent builds (workspace add), post-mutation side effects (snapshot, file-write) — stay hand-rolled. A request struct with an `operands()` method names the revisions the command rewrites, builds on or lands on; the factory hands them to `runMutationOn`, which refuses one that names a hidden commit (`checkHidden`, 409 `hidden_revision`).

**One success envelope.** Every mutation POST returns the `MutationResult` shape `{output, warnings?}`; non-jj actions (navigate, file-write, open-file, unlock-repo) return it with an empty `output`. Errors are `{error}` with a 4xx/5xx status. `/api/capabilities`'s `api_version` bumps when an existing shape changes incompatibly.

**Multi-tab routing.** `TabManager` (`tabs.go`) owns the top-level mux; each tab is a complete `Server` mounted at `/tab/{id}/` via a pre-built `http.StripPrefix` handler. The launch tab is always `0`; every other id counts up from the start time in microseconds, so no id is reused across runs and a page left open over a restart gets 404 for its old id (`tab_not_open`, as for a closed tab: the page says an action that outlived its tab didn't run) (the frontend then follows its workspace to the new one — AppShell `applyTabs`) instead of reaching whatever workspace a new run gave that number. The launch tab's id can't change, and a relaunch from another workspace of the same repo (`-R` defaults to the current directory) puts that workspace at `/tab/0`, so each run also has a random **run token** (`RunHeader`, `X-Lightjj-Run`): `GET /tabs` answers with it, the page sends back the token of the tab list it holds on every request, and `refuseStaleRun` answers another run's token with 409 `server_restarted` on `/tab/{id}/…`, `POST /tabs` and `DELETE /tabs/{id}` before any tab sees it. `GET /tabs` and every JSON error are no-store, so a browser going Back can't replay an earlier run's list or refusal. The page has its run's token from its first byte: `ServeFrontend` (`frontend.go`) writes it into index.html, served no-store, so a page whose first `GET /tabs` failed is still refused by a later run. The agent CLI sends the token its session file records (`run`). A request without the token (curl, an older session file, Vite's dev server before its first list) is served as before. `Server` stays tab-agnostic except for one injected closure: `Server.OpenTabRoots` (set by `addLocked` on every mounted Server, startup tab included) reports all open tab roots so the workspace-forget handler can return 409 instead of orphaning a tab that's viewing the workspace being forgotten. Tab construction is mode-agnostic via two injected closures: `TabResolve` (user path → canonical workspace root; `jj workspace root` locally or over SSH — the local resolver also probes that `@` resolves, rejecting forgotten-workspace dirs that would otherwise mount as permanently broken tabs and be re-restored broken on every launch) and `TabFactory` (canonical root → `Server`; `LocalRunner`+fsnotify or `SSHRunner`+op-id polling). The factory runs **outside** the write lock; double-check dedup under lock, shut down the orphan if a concurrent create won. Workspaces are just repo paths — the workspace dropdown opens a tab via `POST /tabs` with `ws.path`. Host-scoped routes — `/tabs`, `/api/config`, `/api/state/*`, static files — live on `TabManager.Mux` directly. The `/api/` URL prefix is the frontend's per-tab discriminant: `tabScoped()` in `api.ts` prefixes `/api/*` with `/tab/{id}` and leaves `/tabs` unchanged. One constraint this imposes: **all `Server.routes()` paths must start with `/api/`** — anything else 404s in production (tests hit `srv.Mux` directly and won't catch it).

The server includes an operation ID cache that tracks jj's current operation, encapsulated behind `getOpId()`/`setOpId()`/`casOpId()` (server.go) — `casOpId` is the compare-and-swap the SSH poll loop uses so a poll result captured before a concurrent mutation's refresh can't regress the cache. Every JSON response includes an `X-JJ-Op-Id` header. Mutation endpoints refresh the cache synchronously via `runMutation()`, which centralizes the post-mutation pattern (run command → refresh op ID → return output).

`refreshOpId()` reads `.jj/repo/op_heads/heads/` directly when `hasLocalFS()` — the op-id IS the filename (128 hex chars, truncated to 12 for `short()`), and jj atomically swaps that file on every operation. `os.ReadDir` is <1ms vs ~15-20ms for a `jj op log` subprocess. In a secondary workspace `.jj/repo` is a pointer file to the primary's store (relative since jj 0.39, absolute in older workspaces); `repoStorePath()` follows it, resolving symlinks as jj does, for this read and for the watcher. Falls back to the subprocess for SSH mode or divergent op heads (>1 file). `hasLocalFS()`/`isSSHMode()` are the two mode-check helpers — tests have neither (no `RepoDir`, no `SSHHost`), so each site picks the check that matches its semantic.

Handlers use `httptest.NewRecorder` + `testutil.MockRunner` for testing, so they never touch a real jj process in tests.

### Graph Parser (`internal/parser/`)

Parses `jj log` graph output into `[]GraphRow` structs. Each node line is jj's graph gutter, the `_PREFIX:` marker, then one JSON object composed from named fields (`logGraphTemplate`, commands.go) — so no description, email or name can shift a field. Each row holds the gutter lines and the parsed commit data. The immutable/conflict/working-copy/hidden flags come from template fields, not node glyphs (`◌` is only OR-ed into hidden); `divergent` is its own field (not a `??` suffix on the change ID). A record that doesn't decode yields no row; its gutter stays as a connector so the drawn graph keeps its pipes.

**Bookmark split** — The template emits `local_bookmarks` and `remote_bookmarks` as separate lists (NOT the merged `bookmarks` keyword — that collapses tracked-and-synced remotes into the local form, so `main@upstream` vanishes when local `main` is at the same commit). Remote entries are `{name, remote}` objects; the parser filters the `@git` colocation synthetic remote and emits `GraphRow.Bookmarks []LocalRef` (local only) + `GraphRow.RemoteBookmarks []RemoteRef{Name, Remote}`. Names are bare (json() of a RefSymbol), so a git-created branch name containing `@` or `"` needs no unquoting. This replaces a single mixed `name@remote` array where naive `@` splitting broke on such names.

### Frontend (`frontend/`)

Svelte 5 SPA using runes (`$state`, `$derived`). Built with Vite, output goes to `cmd/lightjj/frontend-dist/`. In production, files are embedded in the Go binary via `//go:embed`. In development, Vite's dev server proxies `/api`, `/tab`, and `/tabs` to the Go backend.

`src/lib/api.ts` is a typed client that mirrors the Go API endpoints 1:1. It tracks the `X-JJ-Op-Id` header from responses and fires stale callbacks when the operation ID changes, triggering automatic cache invalidation and log refresh.

**One request runs once.** A browser that loses a connection before an answer begins sends the request again by itself, a POST too, so the server can't take each arrival for a new press. Everything the page sends but reads carries an `X-Lightjj-Request` id; `onceGate` (`once.go`), in front of the top-level mux, runs the first copy and gives every other one its answer, live or remembered. That is why handlers may assume that a request is one thing the user asked for, and why a second try of the page's own is safe under the same id. A request without an id runs each time it arrives. The memory is bounded and lives as long as the process: after a restart, the run token above refuses a copy.

**Tab switching** is `{#key mountGen}<App/>` in `AppShell.svelte` — a full remount (`mount()` bumps the counter with `activeTabId`; it is a counter so a page that kept unsaved work over a restart can stay mounted while acting on no tab). `setActiveTab()` sets the active base (`tab-scope.ts`) and clears per-repo memos (`_remotes`/`_aliases`/`_info`) + `lastOpId` before `activeTabId` changes, so the remounted App's top-level fetches hit the new prefix. The commit_id cache is **not** cleared: `commit_id` is a SHA-256 content hash (tree + parents + message), collision across repos is cryptographically negligible, so switching back to a tab serves cached diffs instantly. The highlight/word-diff `derivedCache` in `DiffPanel` is also commit_id-keyed and survives for the same reason.

## Data Flow

### Write path + state sync (e.g., rebase)

The full mutation → op-id detection → cache invalidation → auto-refresh cycle:

```mermaid
%%{init: {'theme': 'base', 'themeVariables': {
  'primaryColor':'#F2F0E5',
  'primaryTextColor':'#100F0F',
  'primaryBorderColor':'#205EA6',
  'lineColor':'#6F6E69',
  'textColor':'#100F0F',
  'actorBkg':'#E1ECEB',
  'actorTextColor':'#205EA6',
  'actorBorder':'#205EA6',
  'signalColor':'#100F0F',
  'noteBkgColor':'#FFE7CE',
  'noteTextColor':'#BC5215',
  'noteBorderColor':'#BC5215',
  'activationBkgColor':'#F2F0E5',
  'activationBorderColor':'#6F6E69'
}}}%%
sequenceDiagram
    autonumber
    actor U as User
    participant S as Svelte
    participant A as api.ts
    participant H as Go Handler
    participant R as Runner
    participant J as jj CLI

    U->>S: press Enter (rebase mode)
    S->>A: api.rebase({revisions, dest, ...})
    A->>H: POST /api/rebase
    H->>H: decodeBody + validate
    H->>H: jj.Rebase(...) → ["rebase","-r","abc","-d","def"]
    H->>R: runMutation(args)
    R->>J: exec jj rebase -r abc -d def
    J-->>R: stdout
    R-->>H: output

    par async refresh (doesn't block response)
        H->>H: os.ReadDir(.jj/repo/op_heads/heads)
        Note over H: filename[:12] = "op2"<br/>(<1ms, no subprocess)
        H->>H: cachedOp = "op2"
    end

    H-->>A: 200 {output} + X-JJ-Op-Id: op2

    Note over A: trackOpId sees op1 → op2
    Note over A: cache NOT cleared —<br/>commit_id-keyed entries<br/>stay valid across ops

    A->>S: fire staleCallbacks()
    S->>A: api.log()  (auto-refresh)
    A->>H: GET /api/log
    H->>R: jj log --template ...
    R->>J: exec
    J-->>R: graph output
    H-->>A: []GraphRow + X-JJ-Op-Id: op2
    Note over A: op2 == lastOpId, no invalidation
    A-->>S: render fresh log
```

**Read path** is the lower half of this sequence without the preceding mutation. Key difference: the read path uses `cachedRequest()` which may return cached data immediately with zero subprocess spawns — see the commit_id cache section below.

### State synchronization

Every API response carries an `X-JJ-Op-Id` header with jj's current operation ID. The frontend tracks this value; when it changes (due to mutations from the UI, external CLI usage, or an SSE push from the fsnotify watcher), the API client fires stale callbacks that trigger a log refresh. **The per-revision cache is never cleared on op-id change** — it's keyed by commit_id, which is a content hash. If a commit_id still exists after the operation, its cached diff/files/description are provably still valid.

### Divergence resolution

Divergent commits (multiple commits sharing the same change ID) are detected via the `Divergent` field on the `Commit` struct. The frontend uses `effectiveId(commit)` — which falls back to `commit_id` for divergent/hidden commits — for all identity operations (DOM keys, checked sets, mutation API calls), since `change_id` is ambiguous for divergent commits.

```
User selects divergent commit → "Divergence" button appears in RevisionHeader
  → Click opens DivergencePanel (replaces DiffPanel)
  → Panel fetches api.log('change_id(X)') → all divergent versions
  → Fetches api.files(commitId) for each version in parallel → computes file union
  → Fetches api.log('parents(commitId)') for each version → shows parent info
  → User selects two versions to compare → api.diffRange(from, to, unionFiles)
  → Cross-version diff rendered with DiffFileView (reuses existing diff infrastructure)
  → "Keep" button abandons all other versions, resolves bookmark conflicts
```

The `diff-range` endpoint (`GET /api/diff-range?from=X&to=Y&files=a&files=b`) compares two arbitrary commits — including hidden commits from the evolog. File filtering uses repeated query params (not comma-separated) to handle paths with commas. Version cards are color-coded to match the diff: red for the "from" (deletions) side, green for the "to" (additions) side.

### Evolution log diffs

`jj evolog` tracks every working-copy snapshot as a hidden commit addressable by `jj diff`. The `Evolog()` builder uses `CommitEvolutionEntry` template methods (`.commit()`, `.operation()`, `.predecessors()`) to emit structured entries. `EvologPanel` renders these as a clickable list; clicking an entry calls `api.diffRange(predecessor_id, commit_id)` and renders the result through the existing `DiffFileView`. Zero new state tracking on either end — jj's object store is the state. `{#key selectedRevision?.commit.change_id}` in App.svelte remounts the panel on revision change to reset selection state.

The `Evolog()` template embeds `self.inter_diff().git()` per entry — rebase-safe (diffs each version's contribution relative to its own parents, same as `jj evolog -p`), so the inline diffs are correct even when parents changed between snapshots.

### Inline rebase UX

Rebase does not use a modal. Instead, pressing `R` activates an inline rebase mode directly in the revision graph. The source commit is marked with a badge; `j`/`k` move a destination cursor through the graph (also badged); Enter fires the API call. Source mode (`-r`/`-s`/`-b`) and target mode (`-d`/`--insert-after`/`--insert-before`) are toggled with keyboard shortcuts while in rebase mode. Escape cancels without any API call.

### Conflict resolution UX

Conflicts are detected via the `conflicted_files` template (`Commit.conflicted_files()` + `TreeEntry.conflict_side_count()`) — structured output, no regex parsing, exits 0 on clean revisions. `FileChange.ConflictSides` carries the authoritative arity (2 = resolvable with `:ours`/`:theirs`, 3+ = N-way, buttons hidden).

**Letter-badge spatial correspondence** — commit descriptions are opaque to users ("Conflict resolution" doesn't describe the code). Instead of matching labels, the UI uses `[A]`/`[B]` badges on **both** buttons and section tabs: "Keep [A]" button visually corresponds to the "[A] commit-description" tab. Hover preview applies amber glow to the kept side and diagonal redaction stripes to the discarded side. No mental mapping required.

**Label semantics** — for `%%%%%%%` diff-style sides, the `\\\\\\\` "to:" sub-marker overwrites the `%%%%%%%` "from:" label. `:ours`/`:theirs` keeps the *result* (to-state), not the base (from-state), so the button label must name what you actually get. `conflict-parser.ts` handles this rewrite.

**Merge view** (`activeView='merge'`) — Top-level view alongside log/branches (a *view*, not a mode — "mode" is reserved for the inline rebase/squash/split states). `switchToMergeView()` fetches `GET /api/conflicts` (jj log over `conflicts()` revset emitting per-commit conflicted files + side counts). `ConflictQueue.svelte` renders the left rail: flat file list grouped by commit, ○/● resolved dots, N-way badges, j/k navigation. Selecting a file loads it into `MergePanel` via `{#key commitId:path}` remount. RevisionGraph is hidden entirely in merge view — the queue + 3-pane editor need full width.

**3-pane merge editor** (`MergePanel.svelte`) — Per-file conflict editor. Raw marker content from `api.fileShow(rev, path, true)` (the `?snapshot=1` param forces `ui.conflict-marker-style=snapshot` so base is byte-exact in `-------` sections, no `%%%%%%%` diff reconstruction; opt-in only for the merge view — hunk-review must match user's style) goes through `conflict-extract.ts:reconstructSides()` which parses jj-native markers (`Diff`/`Snapshot` styles; `Git` style + 3+ sides fall through to raw FileEditor) into `{base, ours, theirs, blocks}`. The `blocks` array — one `ChangeBlock` per `<<<<<<<`/`>>>>>>>` region — is recorded at parse time; no LCS needed since the marker state machine already knows the boundaries. Three CM6 `EditorView`s (ours | result | theirs): flanks read-only, center seeded with `theirs` and editable. Arrow buttons copy flank content into the center at the tracked block position (`planTake` / `planTakeBoth` in `merge-surgery.ts`). A `blockTracker` StateField holds each block's center position as a LINE range (1-based half-open — never char offsets, which alias before/on/after a blank line); a take carries the target's new range plus a line `delta` shifting every later block (no `mapPos`), "All ours/theirs" is ONE composed transaction (one Cmd+Z), and hand-edits remap through `remapBlock`'s line-survival model (whole lines, never annexes an untouched shared neighbour) + `normalizeBlocks` (in-bounds/ordered/disjoint). `planTake` picks the `\n` separator by line arithmetic (source K=0 = delete + one separator — not `!insert`, blank lines are valid content). Every doc-changing transaction records a whole-tracker `restoreAll` snapshot via `invertedEffects`, so Cmd+Z/redo restore text AND every block's range/source exactly (joined history groups included — oldest snapshot wins). `[`/`]` block nav + "N of M" pill + minimap. Cmd+S → `merge-controller.save()`: `@` via `POST /api/file-write` (SSH-compatible), non-@ via `POST /api/merge-resolve` (`jj resolve --tool cp`, local-only — 501 in SSH). Both send the commit the conflict was read from as `base_commit_id`, so a file changed outside in between is refused, not replaced. An empty result that is a whole empty side (jj materializes a side that deleted the file like one that emptied it) goes to `merge-resolve` with `side` instead, at `@` too: jj's `:ours`/`:theirs` deletes the file where that side deleted it.

**File history** (`FileHistoryPanel.svelte`) — Two-cursor compare overlay. Right-click a diff line → "View history" → `api.fileHistory(path)` populates a `FileHistoryRail` (extracted two-tier loader: mutable-scoped first for speed, full-history on demand via `jj debug index-changed-paths`). j/k moves cursor B, Space pins cursor A, `api.diffRange(older, newer, [path])` renders the right-side diff via `createLoader`. `FileComparePicker` provides the same rail inline in DiffPanel for ad-hoc comparison without the overlay.

### Inline file editing

`FileEditor.svelte` wraps CodeMirror 6 in the split-view right column. A file with an open editor always renders split, whatever the view setting. Indent detection scans the first 200 indented lines to configure `indentUnit` (tabs vs N-spaces); `tabSize=4` matches `.diff-line { tab-size: 4 }` so columns align. Hunk folding collapses unchanged regions with 3 lines of context. `POST /api/file-write` writes directly to the filesystem — no jj command. The snapshot loop (`watcher.go`, 5s interval) picks up the write via `jj debug snapshot`, which advances op_heads → fsnotify fires → SSE pushes the new op-id → frontend reloads. Editing is capability-gated on `diffTarget.kind === 'single'` — in multi-check mode the cursor position isn't what's being diffed, so `api.edit(cursor's changeId)` would target the wrong revision.

## Testing Strategy

```mermaid
%%{init: {'theme': 'base', 'themeVariables': {
  'primaryColor':'#F2F0E5',
  'primaryTextColor':'#100F0F',
  'primaryBorderColor':'#6F6E69',
  'lineColor':'#6F6E69',
  'textColor':'#100F0F'
}}}%%
flowchart TD
    classDef green fill:#EDEECF,stroke:#66800B,color:#66800B
    classDef blue fill:#E1ECEB,stroke:#205EA6,color:#205EA6
    classDef orange fill:#FFE7CE,stroke:#BC5215,color:#BC5215
    classDef purple fill:#F0EAEC,stroke:#5E409D,color:#5E409D

    integ["Go Integration<br/><small>go test -tags integration<br/>real jj in tmpdir</small>"]:::purple
    handlers["API Handler Tests<br/><small>MockRunner + httptest<br/>Expect(args) → SetOutput → Verify()</small>"]:::blue
    gounit["Go Unit Tests<br/><small>command builders · parsers · models<br/>pure input→output, no I/O</small>"]:::green
    fedom["Component Tests (Vitest + testing-library)<br/><small>render · fireEvent · query DOM<br/>RevisionGraph · DiffFileView · modals</small>"]:::orange
    felogic["Frontend Logic Tests (Vitest)<br/><small>api.ts · diff-parser · word-diff · loader<br/>fetch mocking · generation counters</small>"]:::orange

    integ --> handlers
    handlers --> gounit
    fedom --> felogic
    fedom -.-> handlers

    gounit -.- |"command builders feed<br/>handler expectations"| handlers
```

| Layer | Count (v1.12) | Coverage |
|-------|-------|----------|
| Go unit | ~180 | Command builders, parsers (FilesTemplate, BookmarkList, GraphLog, WorkspaceList), models (`Commit.GetChangeId`, `SelectedRevisions`), runner arg-escaping |
| Go handlers | ~260 | Every endpoint's happy path + validation (400) + runner error (500) via `runnerErrorTest` helper |
| Go integration | ~35 | Build-tagged. CRUD journey, divergence resolution, diff-range file filtering, bookmark lifecycle |
| Frontend pure logic | ~950 | **Extract-and-pin** modules (below) + api.ts cache/op-id, diff-parser, word-diff LCS, split-view alignment, loader races, mode factories, keyboard-gate ordering |
| Frontend component | ~350 | testing-library/svelte: render + fireEvent + DOM queries. Badge visibility, keyboard handlers, mode state, ARIA attrs |

**Extract-and-pin.** The frontend mirror of "command builders are pure": when a Svelte component grows nontrivial position-math or decision logic, extract it to a zero-import-from-Svelte `.ts` module and pin it with invariant tests. The component shrinks to wire-up; the extracted function gets tested at a density the component never could. `merge-surgery.ts` (`planTake`/`remapBlock` — CM6 `Text` in, `{change, newTrack}` out; 51 tests including a take-ours→take-theirs round-trip that found a shipped separator-math bug on first run) and `divergence.ts` (`computeRefinedKind` — full decision table IS the spec) are the canonical examples. `divergence.ts:buildKeepPlan` has a generative sweep: 10 shapes × every valid `keeperIdx` × 7 structural invariants. `divergence.fixtures.ts` dedups the 11-field `DivergenceEntry` builder across 4 test files — adding a field is one edit, not four.

**No E2E tests** — there's no Playwright/Cypress against a real backend. The closest is Go integration tests exercising the HTTP API directly, and component tests mounting individual Svelte components in jsdom.

The `testutil.MockRunner` uses an expect/verify pattern:

```go
runner := testutil.NewMockRunner(t)
runner.Expect(jj.Abandon(revs, false)).SetOutput([]byte("ok"))
defer runner.Verify()  // asserts all expectations called
```

## Key Design Decisions

1. **Shell out to jj, don't link it** — jj is written in Rust with no stable library API. Shelling out is what jjui does too, and it works well. The CommandRunner interface makes this testable.

2. **Structured output with graph parsing** — The backend uses `jj log` with a custom `--template` that outputs one JSON record per node after the graph gutter. The graph parser (`internal/parser/`) parses both the graph gutter characters and the structured field data from each line. This gives us the full DAG visualization from jj's own graph renderer, combined with structured commit data.

3. **Embed frontend in binary** — Single binary deployment via `//go:embed`. No Node runtime needed in production. Static files registered at `"/"` (all-methods subtree), **not** `"GET /"` — Go 1.22 ServeMux rejects patterns where neither is strictly more specific, and `"GET /"` is method-narrower but path-wider than `/tab/{id}/`.

4. **Two runner implementations, one interface** — Local and SSH execution are swappable at startup. The API layer doesn't know or care which is active.

5. **Multi-tab = N Servers, one process** — A tab is a full `Server` mounted at a URL prefix. No per-request `repoDir` parameter, no map-of-runners in handlers — `Server` is untouched, tests stay byte-identical. The `TabFactory` closure in `main.go` captures flag values so the startup repo and dynamically-opened repos get identical config; `makeServer()` unifies the two construction paths. Dispatch overhead is ~363ns/608B per request (dominated by `http.StripPrefix`'s shallow `*http.Request` clone) — noise next to a 15ms `jj` subprocess.

6. **`--tool :git` for diffs** — Users may have external diff tools configured (e.g., difftastic with `--color=always`). The web API forces jj's git-format diff output to get clean, parseable output.

7. **`--ignore-working-copy` on reads** — Without it, every `jj log`/`file show` re-stats every tracked file (~485ms in a large repo, measured). `watcher.go` already snapshots every `--snapshot-interval` — `snapshotLoop` via `jj util snapshot` locally, `sshPollLoop` via `PollOpId` (implicit snapshot) in `--remote` mode — so read-path snapshots are redundant work that also contends on the WC lock. Concurrent snapshotting commands serialize (measured 85% CPU for 5 parallel logs); `--ignore-working-copy` commands parallelize freely (221% CPU). Worst case: an external file edit is visible ≤5s late before the SSE correction arrives — the same contract every other read already has. Both loops are standard jj commands — with `snapshot.auto-update-stale` on (jj's default is off) a stale WC is checked out before snapshotting; otherwise the snapshot fails and the watcher raises the stale banner.

8. **Immutable commit detection via graph glyphs** — The graph parser checks for `◆` vs `○` vs `@` when parsing node rows. `◆` sets `Immutable: true` on the `Commit` struct. The frontend uses this to dim immutable commits and color gutter symbols (`○` blue, `@` green) without needing a separate API call.

9. **Per-remote visibility** — BookmarksPanel (key `2`) groups bookmarks by remote with per-group and per-bookmark eye toggles. Toggling a remote builds an `ancestors(remote_bookmarks(remote=exact:"X"), 2)` revset; per-bookmark enumeration emits `remote_bookmarks(exact:"name", exact:"remote")` (`remoteBookmarkRevset` — not the symbol `"name"@"remote"`, which from jj 0.48 names a same-named remote tag first). The resulting revset auto-populates the graph filter only when the user hasn't typed a custom query (tracked via `prevVisibilityRevset` comparison — not `viewMode`, which would lazy-recompute with new visibility + old filter and stall on `'custom'`). Replaces the old Log/Tracked toggle.

10. **Op-ID staleness detection** — Every response carries `X-JJ-Op-Id`. The frontend detects operation changes and auto-refreshes. Mutation endpoints refresh the cached op-id asynchronously to avoid adding latency.

11. **Divergent commit identity** — Divergent commits share the same `change_id`, so the frontend uses `effectiveId()` (falls back to `commit_id`) for identity operations. The `change_id()` revset function (not `all:` which doesn't exist in jj 0.38) resolves all divergent versions. The number of a copy (`/0`, `/1`) is jj's own, from the `change_offset` template keyword in both `/api/log` and `/api/divergence`. The frontend never counts it from the rows: that would mislabel which copy `jj restore --from abc/0` names. The DivergencePanel is self-fetching — it receives only a `changeId` and manages its own data loading with separate generation counters for version fetching and diff fetching.

12. **Host allow-list is the security boundary (no auth)** — lightjj has no authentication; it trusts whoever can address it. `HostPolicy` (`internal/api/hostgate.go`) wraps the whole mux: requests whose `Host` isn't `localhost`/`127.0.0.1`/`::1` get 403 (DNS-rebinding defense), and the same policy — carried in the request context, so later-opened tabs and the package-level config/state handlers need no per-`Server` plumbing — gates the browser `Origin` on cross-origin-reachable writes (`POST`/`PATCH /api/config`, `/api/config/raw`, `/api/state/recent-actions`, `/api/open-file`; missing `Origin` = non-browser client, allowed). `--allowed-host` (issue #45, reverse proxies) adds exact, case-insensitive hostnames to both checks; no wildcards or allow-all, since that would re-open rebinding. It does not change the bind address. The frontend uses root-absolute URLs (`/tab/{id}/api/…`, `/api/config`, `/tabs`), so a proxy must serve lightjj at the root of its origin — sub-path mounting is unsupported.

## Frontend Performance Patterns

The rule-level checklist lives in [CLAUDE.md](../CLAUDE.md#svelte-frontend-performance), with per-rule rationale in [design-notes/frontend-perf.md](design-notes/frontend-perf.md); this section covers the architectural patterns behind several of those rules.

**Per-file prop scoping** — `DiffPanel` passes per-file slices of global state to each `DiffFileView` rather than the full dataset. This localizes reactive invalidation:

```mermaid
%%{init: {'theme': 'base', 'themeVariables': {
  'primaryColor':'#F2F0E5',
  'primaryTextColor':'#100F0F',
  'primaryBorderColor':'#6F6E69',
  'lineColor':'#6F6E69',
  'textColor':'#100F0F'
}}}%%
flowchart LR
    classDef blue fill:#E1ECEB,stroke:#205EA6,color:#205EA6
    classDef orange fill:#FFE7CE,stroke:#BC5215,color:#BC5215
    classDef green fill:#EDEECF,stroke:#66800B,color:#66800B
    classDef gray fill:#E6E4D9,stroke:#6F6E69,color:#6F6E69
    classDef empty fill:#F2F0E5,stroke:#B7B5AC,color:#B7B5AC,stroke-dasharray: 3 3

    subgraph panel["DiffPanel"]
        hlMap["highlightsByFile<br/><small>Map&lt;path, Map&lt;key,html&gt;&gt;</small>"]:::orange
        wdMap["wordDiffsByFile<br/><small>Map&lt;path, Map&lt;hunk,spans&gt;&gt;</small>"]:::orange
        smMap["matchesByFile<br/><small>groupByWithIndex()</small>"]:::orange
    end

    subgraph progressive["Progressive Async Workers"]
        hl["highlights.run()<br/><small>Lezer, sync/file</small>"]:::blue
        word["wordDiffs.run()<br/><small>LCS, yield/file</small>"]:::blue
    end

    hl -->|"publishes one file<br/>at a time"| hlMap
    word -->|"publishes one file<br/>at a time"| wdMap

    subgraph views["DiffFileView instances"]
        dfv1["file: a.go"]:::green
        dfv2["file: b.go"]:::gray
        dfv3["file: c.go<br/><small>not yet highlighted</small>"]:::empty
    end

    hlMap -->|"new ref"| dfv1
    hlMap -->|"same ref — skipped"| dfv2
    hlMap -->|"EMPTY_HL singleton"| dfv3
    wdMap --> dfv1
    smMap --> dfv1

    note["Only a.go re-renders.<br/>b.go and c.go get same Map reference<br/>→ Svelte skips them."]
```

- `highlightsByFile: Map<filePath, Map<key, html>>` — per-file inner Maps published as each file finishes. Already-done files keep their inner Map reference, so only the newly-highlighted `DiffFileView` re-renders. Stable `EMPTY_HL` singleton for not-yet-highlighted files.
- `wordDiffsByFile: Map<filePath, Map<hunkIdx, Map<lineIdx, spans>>>` — same progressive pattern. LCS computation yields between files; single-file context expansion only recomputes that file's entry. Stable `EMPTY_WD` singleton.
- `matchesByFile` — search matches pre-grouped by `filePath` via `groupByWithIndex()`, preserving global indices so `currentMatchIdx` comparison still works. Match-free files receive `EMPTY_MATCHES` (stable singleton), so their `lineMatchMap` `$derived` never reads `currentMatchIdx` → no dependency → no recompute on Enter/Shift+Enter.

**commit_id-keyed cache** — `api.ts` maintains a single 500-entry LRU Map keyed by `diff:<commit_id>` / `files:<commit_id>` / `desc:<commit_id>`. A commit_id is a content hash of tree + parents + message — if it hasn't changed, the cached data is provably valid. No op-id suffix, no clear-on-mutation, no concurrent-request staleness guard. `jj new` / `jj abandon` (leaf) / `jj undo` leave existing commit_ids unchanged → **zero** cache invalidation. Only rewrites (describe, rebase, squash) change commit_ids, and then only for the rewritten commit and its descendants — the rest stay warm. `clearAllCaches()` is reserved for explicit user-triggered hard refresh. See [CACHING.md](CACHING.md) for the full cache inventory and the invariants each depends on.

```mermaid
%%{init: {'theme': 'base', 'themeVariables': {
  'primaryColor':'#F2F0E5',
  'primaryTextColor':'#100F0F',
  'primaryBorderColor':'#6F6E69',
  'lineColor':'#6F6E69',
  'textColor':'#100F0F'
}}}%%
flowchart TD
    classDef green fill:#EDEECF,stroke:#66800B,color:#66800B
    classDef orange fill:#FFE7CE,stroke:#BC5215,color:#BC5215
    classDef blue fill:#E1ECEB,stroke:#205EA6,color:#205EA6
    classDef purple fill:#F0EAEC,stroke:#5E409D,color:#5E409D

    start(["cachedRequest('diff:' + commit_id, url)"])
    start --> check{cache has<br/>key?}
    check -->|yes| bumpLRU["LRU bump<br/><small>delete + re-insert</small>"]:::green
    bumpLRU --> hit["return cached ✓"]:::green

    check -->|no| fetch["fetch(url)"]:::blue
    fetch --> store["storeInCache<br/><small>delete-first, evict oldest if >500</small>"]:::orange
    store --> ret[return result]

    opchange["— op-id changes —<br/><small>(mutation, external jj, SSE push)</small>"]:::purple
    opchange --> fire["fire staleCallbacks()<br/><small>→ loadLog()</small>"]:::purple
    opchange -.->|"no effect"| keep["cache untouched<br/><small>commit_id-keyed entries<br/>stay valid across ops</small>"]:::green
```

**Derived-computation cache** — `diff-cache.ts` holds `derivedCache` (30-entry LRU) mapping `activeRevisionId → {highlightsByFile, wordDiffsByFile}`. Without this cache, revisiting a commit re-runs Lezer + word-diff LCS even though the diff text is already cached in api.ts. App-lifetime scope survives DiffPanel unmount (DivergencePanel takes its slot via `{#if}`) and is reachable from hard-refresh via `clearDiffCaches()`. Highlight HTML uses `tok-*` CSS class names rather than inline styles, so the cache is theme-agnostic — theme toggle is a pure CSS var swap, no invalidation.

**`createLoader()` factory** — `loader.svelte.ts` encapsulates the generation-counter async pattern. Each `load()` supersedes any in-flight call; only the latest-started result is applied. The `loading` flag is deferred via `setTimeout(0)` so microtask-fast cache hits never flip it, preventing reactive-update cascades during cached j/k navigation. Exposes `.error` (cleared on successful load/set/reset) for inline error display. App.svelte declares 6 loaders instead of 6 hand-rolled load functions + 6 generation counters + 11 `$state` vars.

**`untrack()` for factory-internal `$state` reads** — when a factory's methods are called from inside a `$effect`, any `$state` read in the method's sync path becomes an effect dependency. `diff-derivation.svelte.ts` `update()` does `new Map(byFile)` to copy the current output; without `untrack()` the effect depends on its own output → `schedule_possible_effect_self_invalidation` → `effect_update_depth_exceeded` (visible since Svelte 5.44 batching change, PR #17145). `readByFile = () => untrack(() => byFile)` severs the link. Writes don't need untrack — the `untracking` flag doesn't affect `mark_reactions`. Memo writes use the local accumulator (`done`) not `byFile` — aliasing the live `$state` ref into an external cache risks an equality-check no-op on restore.

**Stale-while-revalidate** — `DiffPanel` shows the loading spinner only on **initial** load (`diffLoading && parsedDiff.length === 0`). For refreshes, the old content stays visible until the new diff arrives — the keyed `{#each parsedDiff as file (file.filePath)}` preserves `DiffFileView` instances across the swap, so scroll position survives. Previously the spinner branch unmounted everything → scroll jumped to top on every save.

**Mode objects over individual props** — `RevisionGraph` and `StatusBar` receive `{rebase, squash, split}` mode objects (from `modes.svelte.ts` factories with reactive getters) instead of 11+ individual props. Reactivity is preserved (Svelte tracks `.active`, `.sources`, etc. access); prop count drops 31→23 / 12→8.

**`mousemove`-driven hover over `:hover`** — `RevisionGraph` tracks `hoveredIndex` via a delegated `mousemove` handler (`closest('.graph-row')` → `dataset.entry`). `mousemove` fires only on physical pointer movement; `:hover`/`mouseenter` recompute on every paint and "slide" when layout shifts (error bar mount, `scrollIntoView`, post-rebase reshuffle) — phantom highlight under a stationary mouse while j/k moves `.selected` elsewhere. Building on `mousemove` makes this structurally impossible: no event fires during layout shift → state can't change. Side benefit: `hoveredIndex` shares `entryIndex` domain with `selectedIndex`, so all rows of a revision get `class:hovered` from one equality check — replaces 8 sibling-chain `:has()` CSS rules with one.

**`$derived` over `@const` for expensive template computations** — `toSplitView`, `computeSplitLineNumbers`, `computeLineNumbers` moved from `{@const}` (re-evaluates every render) to `$derived` (recomputes only when `file.hunks`/`splitView` change). This matters because `highlightedLines` updates trigger template re-renders without those dependencies changing.

**Bounded log fetch** — `GET /api/log` defaults to `--limit 500`, caps at 1000. Prevents unbounded payload/DOM on large repos.

**Serial mutations** — Concurrent jj mutations can produce divergent operation history (jj auto-reconciles, but avoidable). Multi-step flows (e.g., abandon N divergent versions → set N bookmarks) run serially. The perf cost is negligible for rare manual actions.

## Syntax Highlighting

Both read-only diffs and the inline editor use Lezer grammars. `highlighter.ts` calls `@lezer/highlight`'s `highlightCode()` with `classHighlighter`, which walks a parsed `Tree` and emits `tok-*` CSS class names (`tok-keyword`, `tok-string`, …). Parse + highlight for 500 lines runs in ~9ms, so there is no chunking or abort machinery — `highlightLines()` has a synchronous body.

**Theme-independent output.** `classHighlighter` emits class names, not inline styles. `theme.css` maps `tok-*` → `--syn-*` CSS vars, and each theme block (`:root` / `:root.light`) sets those vars. Theme toggle swaps the vars; cached HTML stays valid.

**Language coverage.** First-party `@lezer/*` grammars cover TS/JS, Go, Python, Rust, CSS, HTML, JSON, YAML. Bash and TOML wrap `@codemirror/legacy-modes` tokenizers via `StreamLanguage.define()` — the wrapper produces a Lezer `Parser` whose tree feeds `highlightCode` like any first-party grammar. Svelte has no Lezer grammar; `PARSERS['svelte']` maps to the HTML parser (tags/attrs/strings highlighted, `{interpolation}` and `<script>` bodies plain).

Every CM6 editor (`FileEditor` — also behind ConfigModal — and the three `MergePanel` panes) shares the same `@lezer/*` grammars via `@codemirror/lang-*`'s `LanguageSupport` and renders through `cmHighlight` = `syntaxHighlighting(classHighlighter)` (cm-shared.ts), so editors emit the same `tok-*` classes as diff HTML and follow every theme via the same CSS vars — a live theme switch never touches the editor. (They used `defaultHighlightStyle` until issue #40: its baked-in light-theme colors rendered navy/maroon syntax on every dark theme.) `cmTheme` additionally out-specifies the CM base-theme `&light` rules that would otherwise leak (CM tags our editors with its light scope because no theme registers `{dark: true}`).

## Graph View

The graph view uses jj's own graph output, parsed into DOM rows:

- Each graph line (node or connector) is its own DOM row at identical height
- Node lines show commit IDs + description on a second line
- Description lines get a continuation gutter (`│` extended from the node)
- Working copy `@` detected from graph characters, not template functions
- Connector lines are just gutter characters maintaining visual continuity

This approach gives pixel-perfect graph rendering by leveraging jj's graph layout algorithm directly, rather than reimplementing DAG layout in the frontend.
