# lightjj agent API

lightjj's doc mode lets a human review markdown files with range-anchored
comments and accept/reject text suggestions. Agents interact with the same
comment store via plain HTTP — no ProseMirror, no special client.

This page is served at `GET /api/agent`. A minimal JSON index is at `GET /api`.

## Reaching the server

Automation harnesses often denylist `curl` / `wget` in their shell sandbox.
`lightjj api METHOD PATH [BODY]` makes the same HTTP request via the lightjj
binary itself — already on PATH wherever lightjj is running, and it discovers
the right local instance for your cwd automatically:

```sh
lightjj api GET /tab/0/api/log
```

- **METHOD** — `GET | POST | PUT | DELETE | PATCH` (case-insensitive).
- **PATH** — URL path including any query string. A tab-relative `/api/...`
  path is aimed at the tab whose repo contains your cwd (`/tab/2/api/log` if
  your cwd is tab 2's repo; stderr names the tab when it isn't tab 0). An
  explicit `/tab/{N}/...` path is sent as written.
- **BODY** — optional. A literal JSON string, `@file` to read from a file, or
  `-` to read from stdin. Sets `Content-Type: application/json` automatically.
- **`--addr host:port`** — bypass discovery. Use for SSH-tunnel endpoints or
  to disambiguate when several lightjj instances are running. Loopback only.
- **`--repo path`** — match a different repo than the cwd (discovery normally
  matches your cwd against every open tab's repo dir in each session).
- **`-H "Key: Value"`** — extra request header (repeatable).
- **`lightjj sessions`** — lists running instances (PID, addr, mode, version,
  repo, open tabs) so you can pick an `--addr`. A stderr `warning: ... one of
  them is stale` on `lightjj api` means the running server and this binary
  are different lightjj versions.

The response body always goes to **stdout** — even on 4xx/5xx, so it can be
piped to `jq`. Status and discovery errors go to **stderr**. Exit codes:
`0` HTTP 2xx, `1` discovery/connection error, `2` usage error,
`4` HTTP 4xx (request was wrong, don't retry — except a 409 whose `code` is
`server_restarted`: lightjj restarted since the session file was read and
nothing ran, so run the same command again), `5` HTTP 5xx (server error,
maybe retry — except a 503 whose `code` is `shutting_down`: lightjj is
exiting once the commands already running finish, and this one didn't run)
or a streamed command whose last line reports an error. In both, the `code`
`connection_lost` means that lightjj lost its SSH connection to the
repository's machine while the command ran: it may still be running or have
completed, so read `GET <base>/api/oplog` before you send it again (after a
file write, the file is unchanged or saved whole: read it). A
response cut off before its end exits `1`, and so does a streamed command
whose last line isn't its `{"done":true,…}` frame: its outcome is unknown.
That frame's `error`, `output` or `warnings` repeats the command's output, at
most its last 1 MiB (after a `[N bytes of earlier output not repeated here]`
line); every line came before it in a `{"line":…}` frame of its own.

Streamed commands (git push and fetch, alias runs) run to their end on the
server even when `lightjj api` stops waiting: interrupting it, or a shell
timeout killing it, loses only the output, and the command gets 10 more
minutes to finish. Read `GET <base>/api/oplog` to see whether it did, and
don't send it again until then. Give a push or fetch a timeout long enough
for the remote, so you see its outcome.

A push through lightjj never creates, moves or deletes a tag on the remote,
whatever its flags, where `jj git push --all`, `--tracked`, `--deleted` and a
bare `jj git push` do from jj 0.44 on. (Git's own `push.followTags`, if the
user turned it on, still sends annotated tags.)

Their lines come as plain text, without colour codes. An alias runs with no
terminal, and jj opens no editor for it: one that needs an editor fails with
`"code": "needs_editor"` in its last line (a script the alias runs, or an
editor it names itself, can still wait for one). To stop one that hangs, POST
`{"run": "<id>"}` to `<base>/api/alias/cancel`, with the id from its first
line, `{"run":"<id>"}`; what it already changed stays. A last line with
`"code": "alias_left_lock"` ends its output with the path of a Git lock file:
jj may fail until that is deleted, once no Git or jj command is running.
An alias that ends by itself just as it is cancelled can be reported as
cancelled. A jj that needs more than half a second after writing to Git is ended
before it has recorded that: the next jj command takes in what Git has.

A program in the alias can't ask for a password in the terminal lightjj was
started from: it fails, or uses its own password window. `sudo` fails too, even
right after you used it there. On macOS and Linux, the first Ctrl-C in that
terminal lets a local alias finish, for up to 10 minutes, and it can't be
cancelled any more then; a second Ctrl-C, or closing the terminal, ends it. A
third exits without waiting for that, and the alias ends a moment later. Ctrl-\,
or a single Ctrl-C when lightjj's messages go through a pipe (`lightjj 2>&1 | tee
log`), can stop lightjj at once and leave the alias running. With an SSH remote
lightjj exits at once and the alias keeps running there, so cancel it first.

A program that a local alias leaves running in the background (`server &`) ends
when you close that terminal, unless it was started with `nohup` or detached
itself. Ctrl-C reaches it too, but a shell has what it starts with `&` ignore
that. On an SSH remote it goes on.

**Quote query strings.** A bare `&` backgrounds the shell command:

```sh
lightjj api GET '/tab/0/api/file-show?revision=@&path=docs/DESIGN.md'
```

**Always include the `/tab/{N}/` prefix.** Nearly every route is tab-scoped:
`<base> = /tab/{N}`. Tab 0 is the repo lightjj was launched in;
`GET /tabs` lists open tabs with their paths if you need a different one.
`GET <base>/api/capabilities` returns `{api_version, jj_version, actions:
[...]}` so you can probe for endpoint availability instead of 404-handling.
The only root-mounted routes are `GET|POST /tabs`, `DELETE /tabs/{id}`,
`GET|POST|PATCH /api/config` (`GET|POST` for `/api/config/raw`), and
`GET|POST /api/state/recent-actions`. Over raw HTTP (curl), an
unprefixed `/api/...` path returns a plain-text **404** (`404 page not
found`) — if you get that, check that you didn't forget the `/tab/{N}/` prefix.
(`lightjj api` adds the prefix for you.)

lightjj only accepts requests with `Host: localhost` (DNS-rebinding
protection). If running on a different machine, use an SSH tunnel that keeps
the Host header local, then pass the tunnel port via `--addr`:

```sh
# On the machine running lightjj (forward to the remote host):
ssh -R 8080:localhost:<lightjj-port> user@remote-host
# On the remote host:
lightjj api --addr localhost:8080 GET /tab/0/api/log
```

### Fallback: raw HTTP (no `lightjj` on PATH)

If the `lightjj` binary isn't available in your sandbox, discover the server
address from the session file directly. A running lightjj writes
`{pid, addr, port, repo_dir, mode, started_at, version, run, tabs: [{id, path}]}` to
`$XDG_RUNTIME_DIR/lightjj/sessions/<pid>.json` (or
`$TMPDIR/lightjj-<uid>/sessions/<pid>.json` where `$XDG_RUNTIME_DIR` is unset
— macOS, most servers). To find the instance for the repo you're working in:

```sh
dir="${XDG_RUNTIME_DIR:-${TMPDIR:-/tmp}/lightjj-$(id -u)}"
[ -n "$XDG_RUNTIME_DIR" ] && dir="$dir/lightjj"
[ -O "$dir/sessions" ] || exit 1   # refuse a dir you don't own
jq -r --arg repo "$PWD" \
  'select(.repo_dir == $repo or any(.tabs[]?; .path == $repo)) | .addr' "$dir"/sessions/*.json
# → 127.0.0.1:54321   (the matching .tabs[].id is your /tab/{N}/ prefix)
```

On a shared `/tmp`, verify you own the directory before trusting `addr` —
lightjj refuses to *write* into a dir it doesn't own, but a planted file would
otherwise redirect your traffic. Unix only; on Windows fall back to the
`Agent hint` button in the doc-mode UI which shows the URL directly.

When `curl`-ing, set `Content-Type: application/json` explicitly on POSTs;
the server rejects bodies without it. Send the session file's `run`, when it
has one, as an `X-Lightjj-Run` header: a lightjj restarted on the same address
since the file was written then answers 409 `server_restarted` instead of
acting on whatever workspace its tab ids name now. Nothing ran: read the
session file again and resend. The doc-mode UI's **Agent hint** button
still shows the `<base>` URL for the open file if you prefer the manual route.

## Read the document

```
GET <base>/api/file-show?revision=@&path=docs/DESIGN.md
→ 200 {"content": "# Design\n\n..."}
```

`path` is repo-relative, forward slashes, no leading `./` or `/`. Use the same
form everywhere — it must byte-match across `file-show` and `doc-comments`.

`revision` (here and on every endpoint that takes one) is a revset: `@`, a
bookmark, an expression. A value that looks like an id — 12 or more characters
of a change id (`k`–`z`) or a commit id (hex), as `/api/log` and `/api/focus`
report them — is read as that id even if a tag or bookmark has the same name.
So a bookmark or tag whose name is 12+ such characters (`deadbeefcafe12`, or
all digits like `202612201200`) must be quoted: `revision="deadbeefcafe12"`;
bare, it fails as a missing revision. Inside a larger revset, write ids as
`change_id(…)` / `commit_id(…)`: there a bare id is a name like any other.

## Anchor model

Comments and suggestions are anchored by **content**, not line numbers or
byte offsets:

```jsonc
{
  "selection":     "the exact phrase you're commenting on",   // required
  "contextBefore": "up to ~40 chars immediately before it",   // optional, "" at file start
  "contextAfter":  "up to ~40 chars immediately after it"     // optional, "" at file end
}
```

Matching is **lenient on markdown syntax and whitespace**: the characters
`` * _ ` ~ [ ] ( ) ! # > | `` and all whitespace runs are normalized away
before comparison, so anchor against rendered prose and
don't worry about whether `**bold**` or a paragraph break falls inside the
window. If `selection` is unique it lands exactly; context disambiguates
duplicates; if the text was deleted the comment shows as "orphaned". A tied
context score also orphans (rather than guess).

**Anchor against what renders, not what's in the source.** Link/image URLs,
HTML comments, and table pipes are not in the matched text — only link *text*
is. For `[race.png](205-race-a.png)` in a table row, this works:

```jsonc
{ "selection": "Reference",
  "contextBefore": "solves it · race.png" }   // link text ✓
```

and this orphans:

```jsonc
{ "selection": "Reference",
  "contextBefore": "205-race-a.png) | " }     // URL + table pipe ✗
```

## Post a comment

```
POST <base>/api/doc-comments
Content-Type: application/json
```
```jsonc
{
  "id": "c-1",                       // optional — server assigns if omitted
  "filePath": "docs/DESIGN.md",      // required — repo-relative, see above
  "anchor": { "selection": "...", "contextBefore": "...", "contextAfter": "..." },
  "kind": "comment",                 // "comment" | "suggestion"
  "body": "markdown body",           // optional — rendered in the rail
  "author": "agent-name",            // optional — shown next to timestamp
  "createdAt": 1746543600000         // optional Unix epoch ms — server stamps if omitted
}
```

→ `200` with the stored record echoed (including any server-assigned `id` /
`createdAt`). `400` on missing `filePath` or path-escape.

**Upsert semantics**: POSTing an existing `id` replaces the record. The server
preserves an existing `resolution`/`resolvedAt` if your body omits them, so
re-posting to amend `body` won't clear the human's accept/reject.

## Post a suggestion

Same endpoint, `kind: "suggestion"` plus `suggestion.replacement`:

```jsonc
{
  "filePath": "docs/DESIGN.md",
  "anchor": { "selection": "single-binary", "contextBefore": "powerful, ", "contextAfter": " Jujutsu" },
  "kind": "suggestion",
  "suggestion": { "replacement": "single binary" },
  "body": "prefer hyphenless per style guide",
  "author": "agent-name"
}
```

The user sees the selection struck through with the replacement below it and
**Accept** / **Reject** buttons. Accept replaces the text in the live editor
(the file on disk updates when the user clicks Save).

## Batch post

For multiple comments at once, `POST <base>/api/doc-comments/batch` validates
the entire array before writing any (all-or-nothing):

```jsonc
{
  "filePath": "docs/DESIGN.md",
  "comments": [
    { "anchor": {"selection": "..."}, "kind": "comment", "body": "..." },
    { "anchor": {"selection": "..."}, "kind": "suggestion",
      "suggestion": {"replacement": "..."}, "body": "..." }
  ]
}
```

→ `200` with the stamped array (server-assigned `id`/`createdAt` filled in).
`400` with `comments[N].anchor.selection required` if any entry is invalid; in
that case nothing is written.

## Wire format conventions

Two field-naming styles coexist **by design** — they signal which domain an
endpoint belongs to:

- **jj-domain endpoints** (log, diff, mutations, `navigate`, `focus`) use
  **snake_case** fields: `change_id`, `file_path`, `source_mode`.
- **review-domain endpoints** (`doc-comments`, `annotations`) use
  **camelCase** fields: `filePath`, `changeId`, `lineNum`. They predate the
  snake_case convention, and renaming them would break stored review data.

Don't normalize one style to the other when constructing requests; check the
per-endpoint examples in this document.

Success-response shapes by endpoint family:

- **jj mutation POSTs** (`new`, `edit`, `abandon`, `describe`, `rebase`,
  `squash`, `split`, `resolve`, `restore`, `restore-from`, `commit`, `undo`,
  `snapshot`, `bookmark/*`, `workspace/*`, `op/*`, `git/*`) and the four
  non-jj actions `navigate`, `file-write`, `open-file`, `unlock-repo` return
  one envelope: `{"output": "...", "warnings": "..."}` — `warnings` present
  only when jj warned, `output` empty for the non-jj actions.
  `unlock-repo` adds `removed`: false means there was no git `index.lock` to
  remove in this tab's workspace.
- **Review-store POSTs return the stored record**, not the envelope:
  `POST /api/annotations` and `POST /api/doc-comments` echo the upserted
  object (with server-stamped fields like `createdAt`/`id`);
  `POST /api/doc-comments/batch` returns the stamped array.
- `POST`/`PATCH /api/config` and `POST /api/state/recent-actions` return an empty
  200 body. `POST /api/focus` echoes the stored focus state.

Errors are `{"error": "..."}` with a 4xx/5xx status everywhere.
`GET <base>/api/capabilities` reports `api_version`, which bumps when an
existing shape changes incompatibly. Currently 3: `/api/remotes` returns
`{remotes, github_repo, forge, repo_url, repo_urls}` (was a list), `/api/info` has `jj_too_old` and
`min_jj_version` instead of `features`, and some batch routes are gone
(`actions` lists what exists).

## Diff annotations

Doc-comments anchor on rendered prose; **annotations** anchor on a diff line.
Use them when reviewing a code change rather than a markdown document. They
live in a separate per-`changeId` store and use **camelCase** params (this
endpoint predates the snake_case convention used by `navigate`/`focus`).

```
GET  <base>/api/annotations?changeId=<change_id>
POST <base>/api/annotations
DELETE <base>/api/annotations?changeId=<change_id>&id=<id>
```

POST body — upserted by `id` (re-POST same `id` to edit; new `id` to add):

```jsonc
{
  "id": "a1b2c3",                    // your UUID — pick once, reuse to update
  "changeId": "wqnwkozpkmlt",        // the change — see below for the forms accepted
  "filePath": "src/handlers.go",
  "lineNum": 42,                     // 1-based, in createdAtCommitId's file; 0 = whole-file
  "side": "new",                     // "new" (default) | "old" — comment on a deleted line
  "lineContent": "func main() {",    // snapshot — used for re-anchor after rewrite
  "comment": "missing error check",
  "severity": "suggestion",          // must-fix | suggestion | question | nitpick | reviewed
  "author": "agent-name",            // optional but RECOMMENDED — see below
  "createdAtCommitId": "abc123",     // commit_id when posted — re-anchor baseline
  "createdAt": 1746543600000         // ms epoch; server-stamped if omitted
}
```

`changeId` names the change; any id of it works, here and in the query
parameter: the full id (`jj log -T change_id`), the 12-character one
`/api/log` and `/api/focus` report, a prefix unique in the repository (jj's
default log shows 8 characters), or a commit id of the change. Comments are
stored under, and read back with, the 12-character id, the one the UI uses,
so the user sees them on that change — on every copy of it, if it is
divergent. An id that names no change, or a prefix too short to name one
(jj calls it ambiguous), is a `400`: give more of it. A change id of 12 or
more characters is taken as given, without a lookup. Comments an earlier
lightjj stored under a full id or a commit id join the change's the next time
you read or write by that id; one whose `id` the change's comments already use
for a different comment joins as `<id>-<that full or commit id>`, so amend or
delete it by that. Ones stored under a shorter prefix are no longer
read: the prefix may name another change by now. They stay on disk, in
`annotations/<prefix>.json` under lightjj's config folder.

`severity` is a closed vocabulary — values outside the list above store fine
but render with no color and are filtered out of the per-severity chip bar.
A re-POST with an existing `id` preserves the stored `resolution`, `status`,
`resolvedAtCommitId`, and `createdAt` when you omit them — amending the body
won't wipe the user's accept/reject.

`author` distinguishes agent-posted from user-posted. The UI renders agent
comments with a `⟐` prefix and offers "Hide author"; without it your comments
are indistinguishable from the user's own and you can't filter on re-read.
Same contract as `DocComment.author`.

Responses on read-back have `resolution` (`"addressed"` | `"wontfix"` | absent)
and `status` set when the user resolves them — same poll loop as doc-comments.

## Steer the user's view

```
POST <base>/api/navigate
Content-Type: application/json
{"change_id": "wqnwkozp", "file_path": "src/handlers.go"}
```

→ `200` = the hint was *delivered* to a connected browser, which then switches
to that revision and scrolls the diff to that file. Delivery is best-effort,
not confirmation: if the revision isn't in the user's current log (or the ref
is ambiguous there) they see a "not in current revset" toast instead, and a
user mid-rebase/squash/merge/doc-mode gets an "ignored" toast. Confirm with
`GET /api/focus` if it matters. Use this to walk the user through a review:
post a batch of comments, then `navigate` to the first one. At least one of
`change_id`, `file_path`, `comment_id`, or `revset` is required; `line` is accepted but
currently ignored. `change_id` is matched against the user's **visible** log:
the full id (`jj log -T change_id`) or any prefix that is unique among those
rows works — prefer the full id; `navigate` does not widen the revset the way
a `?change=` link does. `503` if the server was started with `--no-watch` (no
SSE channel). `409` if no browser is subscribed to this tab's events — the UI
only listens on the tab it has open, so a navigate aimed at a background tab
can't land; ask the user to switch to it (or hand them a `?change=` link,
below) and retry. A `409` can also be transient during a browser reconnect;
one retry after a second is reasonable.

To jump straight to a specific comment, send `comment_id` (the `id` you got
back from `POST /api/doc-comments` or from a `GET` poll):

```jsonc
{"comment_id": "c-1"}
```

The server passes `comment_id` through unchanged — the frontend resolves it
against its loaded comment stores and scrolls to that thread. If the id isn't
loaded in the user's current view, nothing happens. Combine with `change_id`
or `file_path` if you want a fallback scroll target.

To change the visible graph filter first, include `revset`. A revset-only
payload updates the filter without selecting a revision; combining `revset`
with `change_id` reloads the graph and then selects that change:

```jsonc
{"revset": "trunk()..@", "change_id": "wqnwkozp"}
```

`revset` is applied exactly as if the user had typed it into the filter bar
(any open multi-check selection is cleared; a revset-only steer puts the cursor
on `@` when it is visible). `""` clears the filter back to the default view (the user's
`revsets.log`); omit the field to leave the filter alone. Keep it scoped —
`<id> | present(@) | trunk()`, `trunk()..@`, `mutable()` — never `all()`. Max
4096 bytes (`400` beyond). The server does **not** validate it: `200` still
only means delivered. An invalid revset shows jj's error in the user's message
bar, stays in the filter input, and the `change_id` is not selected; a valid
revset that doesn't contain `change_id` leaves the new filter applied with a
"not in current revset" toast (no widening). Confirm what actually applied
with `GET /api/focus` — its `revset` field reports the filter of the last
graph that loaded successfully, never a rejected one.

### Link to a change (no live push needed)

`navigate` needs a connected browser. To report a result the user can open
later, hand them a URL on the server root (host:port from `lightjj sessions`;
these are browser query params, not an API route):

```
http://127.0.0.1:54321/?change=wqnwkozp[&path=src/handlers.go][&revset=trunk()..wqnwkozp]
```

`change` is a change id or commit id — full or a unique short prefix — and is
selected without touching the user's revset when it's already in view;
otherwise the frontend widens the revset once to `<id> | @ | trunk()` and
retries; if it's still missing (or the prefix is ambiguous) the previous
revset is restored and the user sees a warning. `revset` alone replaces the filter (use
it for ranges / several changes; keep it scoped, never `all()`). `path` scrolls
the selected change's diff to that file. The params apply once to tab 0 and are
then stripped from the address bar. URL-encode revsets containing `&`/`+`/`#`.

## Read the user's current view

```
GET <base>/api/focus
→ 200 {"change_id":"wqnwkozp","commit_id":"abc123","active_view":"doc",
       "doc_file_path":"docs/DESIGN.md","revset":"trunk()..@",
       "updated_at":1746543600000}
```

The complement to `navigate`: instead of pushing the user somewhere, ask where
they are. Use it to scope a review pass to what the user is already looking at,
or to skip a `navigate` if they're already there.

- `active_view` — one of `log | branches | merge | doc | oplog | evolog`.
  `oplog`/`evolog` are reported when those drawers are open over the log view.
  When `doc`, `doc_file_path` is the open file (repo-relative, same form as
  `file-show` / `doc-comments` paths). `doc_file_path` is reported as the
  frontend sent it — don't trust it as a pre-validated path; the consumer
  endpoints (`doc-comments`, `file-show`) do their own validation.
- `change_id` / `commit_id` — the revision the diff/doc panel is showing.
  Empty when nothing is selected.
- `revset` — the filter of the last successfully loaded graph: `""` = the
  default view, absent = not reported yet (or an older lightjj). Unsubmitted
  or rejected text in the filter input never appears here, so a
  `navigate {"revset": …}` has landed iff this matches (and `updated_at` is
  newer than your POST — the report is debounced ~0.5 s).
- `updated_at` — Unix epoch **milliseconds**, **server-stamped** on every
  frontend report (the client's clock is not trusted). `0` means the frontend
  has never reported.

**Staleness**: the frontend reports on view changes AND on a ~20 s heartbeat
while the tab is visible. If `updated_at` is more than ~60 s old, assume the
report is stale (browser tab closed, machine asleep, or an older lightjj that
doesn't report focus) and fall back to `navigate` rather than acting on it.
Don't poll this aggressively — it's a snapshot, not a stream.

`POST /api/focus` is the **frontend's write path**. Agents shouldn't write to
it — a forged report just lies to the next agent that reads it (and to
yourself). It's documented here only so the contract is complete.

## Read back / poll

```
GET <base>/api/doc-comments?path=docs/DESIGN.md
→ 200 [{"id": "...", "resolution": "addressed", ...}, ...]
```

`resolution` is `"addressed"` (accepted/resolved), `"wontfix"` (rejected), or
absent (open). Note: `addressed` means the user accepted in-editor; the change
reaches disk only after they Save, so `file-show` may lag. There is no
"review finished" signal — poll until all your ids have a `resolution`, or
agree a convention with the user (e.g. they post a final comment with
`body: "done"`).

## Threading

Replies set `parentId` to the root comment's `id` and reuse the root's anchor:

```jsonc
{ "filePath": "docs/DESIGN.md", "parentId": "c-1",
  "anchor": { "selection": "...", "contextBefore": "...", "contextAfter": "..." },
  "kind": "comment", "body": "follow-up", "author": "agent-name" }
```

## Delete

```
DELETE <base>/api/doc-comments?path=docs/DESIGN.md&id=<id>
→ 200
```

`id` is **required** (400 if omitted). Deleting a root cascades to its direct
replies.
