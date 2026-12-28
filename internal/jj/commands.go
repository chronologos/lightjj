// Package jj provides pure functions that build jj CLI argument lists.
// These functions have no side effects — they only construct []string slices.
// Execution is handled by the runner package.
//
// Ported from github.com/idursun/jjui/internal/jj/commands.go
package jj

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

const (
	JJUIPrefix = "_PREFIX:"
)

type CommandArgs = []string

// pinGitDiffPrefix locks jj's git-format diff output to include the a/ b/
// path prefixes diff-parser.ts:filePathFromHeader anchors on. jj 0.41 added
// diff.git.show-path-prefix; a user who sets it false globally would emit
// `diff --git path path` and the header regex falls through to the raw-line
// fallback (wrong file keys, no highlight). Unknown --config keys are silently
// accepted on older jj, so no version gate. Same defensive class as --tool :git
// (defeats difftastic) and --color never (defeats ANSI).
const pinGitDiffPrefix = "diff.git.show-path-prefix=true"

// Version returns args for `jj --version`. Output format: `jj 0.39.0`.
func Version() CommandArgs {
	return []string{"--version"}
}

// EscapeFileName wraps a path as a jj fileset pattern. Uses root-file: (not
// file:) — callers pass paths from diff/template output, which are workspace-
// root-relative. file: is cwd-relative, so it names the file only while jj runs
// from the workspace root; from elsewhere (SSH mode once ran jj from the remote
// home) jj walks .. → "Invalid component '..' in repo-relative path". Not
// root: — that's prefix-recursive (root:"a" matches a/ too), not exact-file.
func EscapeFileName(fileName string) string {
	fileName = strings.ReplaceAll(fileName, "\\", "\\\\")
	fileName = strings.ReplaceAll(fileName, "\"", "\\\"")
	return fmt.Sprintf("root-file:\"%s\"", fileName)
}

func escapeFiles(files []string) []string {
	escaped := make([]string, len(files))
	for i, f := range files {
		escaped[i] = EscapeFileName(f)
	}
	return escaped
}

// LogGraph builds args for `jj log` WITH graph topology.
// Output includes graph characters (│, ○, @, ├─╮, etc.) and _PREFIX: markers
// for extracting commit data. The graph characters encode the DAG topology
// which jj computes for us — we just parse it.
//
// Uses --ignore-working-copy: the snapshot loop (watcher.go) already runs
// `jj util snapshot` every 5s. Without this flag, every log fetch re-stats
// every tracked file (~485ms on medium repos) AND contends on the WC lock
// with the snapshot loop. With it: ~33ms. Worst case: an external file edit
// seen ≤5s late before SSE corrects — same contract as every other read.
func LogGraph(revset string, limit int) CommandArgs {
	// graph.style/log_node are pinned: the parser and GraphSvg read the gutter
	// glyphs (│ ○ ├─╮), so a user's ascii style or custom node template must not
	// reach this output.
	args := []string{"log", "--color", "never", "--quiet", "--ignore-working-copy",
		"--config", "ui.graph.style=curved", "--config", "templates.log_node=builtin_log_node"}
	if revset != "" {
		args = append(args, "-r", revset)
	}
	if limit > 0 {
		args = append(args, "--limit", strconv.Itoa(limit))
	}
	args = append(args, "-T", logGraphTemplate)
	return args
}

// logGraphTemplate emits, per node line, the graph gutter (jj's), then
// JJUIPrefix, then ONE JSON object composed from named fields (the json()
// template rule, CLAUDE.md) — ParseGraphLog (parser/graph.go) decodes it into
// its logRecord, whose tags must match these keys.
//
// Every free-text value — description, author email, bookmark and workspace
// names — goes through json(), so no byte in it can shift a field: the
// \x1F-positional template this replaced let a commit whose author email or
// first description line contained \x1F or "_PREFIX:" (git accepts both, so a
// fetched commit can carry them) shift every later field — wrong change/commit
// ids, and immutable/working-copy flags read from the wrong position. json()
// of a RefSymbol (bookmark, workspace name) is the bare name; rendered as text
// it is jj's quoted form ("my ws"), which split workspace names at spaces and
// left escapes in bookmark names.
//
// local_bookmarks + remote_bookmarks are separate lists — `bookmarks` alone
// collapses tracked-and-synced remotes into the local form (main@upstream
// vanishes when local main is at the same commit). The parser drops the @git
// colocation remote.
//
// The immutable/conflict/current_working_copy flags gate mutations in the UI,
// so they come from the template, never from the node glyph (user-configurable
// in jj; pinned above anyway). self.hidden() is REQUIRED, not enrichment: a
// hidden commit resurrected by an explicit revset reference (e.g.
// `ancestors(OLD, 20) | @`) renders with a NORMAL `○` glyph, so without it two
// rows can share a change_id yet both report divergent=false && hidden=false →
// identical effectiveId() → duplicate Svelte each-keys → crashed reactive flush.
//
// change_offset is the N of the `/N` that tells a change's copies apart (see
// Commit.ChangeOffset). It is asked of jj, never counted from the rows.
const logGraphTemplate = `'` + JJUIPrefix + `{"change_shortest":' ++ json(change_id.shortest().prefix()) ++ ` +
	`',"commit_shortest":' ++ json(commit_id.shortest().prefix()) ++ ` +
	`',"change_id":' ++ json(change_id.short()) ++ ` +
	`',"commit_id":' ++ json(commit_id.short()) ++ ` +
	`',"divergent":' ++ json(divergent) ++ ` +
	`',"change_offset":' ++ if(divergent || self.hidden(), json(change_offset), "null") ++ ` +
	`',"empty":' ++ json(empty) ++ ` +
	`',"mine":' ++ json(mine) ++ ` +
	`',"author_email":' ++ json(author.email()) ++ ` +
	`',"timestamp":' ++ json(stringify(committer.timestamp())) ++ ` +
	`',"hidden":' ++ json(self.hidden()) ++ ` +
	`',"immutable":' ++ json(self.immutable()) ++ ` +
	`',"conflict":' ++ json(self.conflict()) ++ ` +
	`',"current_working_copy":' ++ json(self.current_working_copy()) ++ ` +
	`',"description":' ++ json(description.first_line()) ++ ` +
	`',"working_copies":[' ++ working_copies.map(|w| json(w.name())).join(",") ++ ` +
	`'],"parent_ids":[' ++ parents.map(|p| json(p.commit_id().short())).join(",") ++ ` +
	`'],"local_bookmarks":[' ++ local_bookmarks.map(|b| '{"name":' ++ json(b.name()) ++ ',"conflict":' ++ json(b.conflict()) ++ ',"synced":' ++ json(b.synced()) ++ '}').join(",") ++ ` +
	`'],"remote_bookmarks":[' ++ remote_bookmarks.map(|b| '{"name":' ++ json(b.name()) ++ ',"remote":' ++ json(b.remote()) ++ '}').join(",") ++ ` +
	`']}' ++ "\n"`

func New(revisions SelectedRevisions) CommandArgs {
	args := []string{"new"}
	args = append(args, revisions.AsArgs()...)
	return args
}

// CommitWorkingCopy: the message is glued to its flag (`--message=…`), never a
// separate argument — a separate one that begins with "-" (a "- fix typo" bullet
// line) is parsed as a flag, and jj refuses the whole command. Same for every
// free-text value below (SplitWithTool, Squash, WorkspaceAdd's name).
func CommitWorkingCopy(message string) CommandArgs {
	return []string{"commit", "--message=" + message}
}

func Edit(changeId string, ignoreImmutable bool) CommandArgs {
	args := []string{"edit", "-r", PinRevision(changeId)}
	if ignoreImmutable {
		args = append(args, "--ignore-immutable")
	}
	return args
}

// Split splits revision by files: the files given stay in it, the rest move to
// a new commit (its child, or with parallel its sibling). With files,
// `--message=` suppresses jj's description editor and sets the FIRST commit's
// description: the one that keeps the change id and the files given. The
// second keeps the original automatically. Callers pass the original, which is
// what jj's own editor pre-fills for the first commit; `-m ""` left the
// revision that stayed with an empty description.
func Split(revision string, files []string, parallel bool, description string) CommandArgs {
	args := []string{"split", "-r", PinRevision(revision)}
	if parallel {
		args = append(args, "--parallel")
	}
	if len(files) > 0 {
		args = append(args, "--message="+description)
	}
	args = append(args, escapeFiles(files)...)
	return args
}

// SplitWithTool invokes `jj split` with a diff-editor tool defined in an
// ephemeral --config-file. The tool is our own binary re-entering via
// --apply-hunks (cmd/lightjj/apply_hunks.go). `--message=` both suppresses jj's
// description-editor (without it jj opens vim → request hangs) AND sets
// the FIRST (selected=accepted) commit's description. The SECOND commit
// keeps the original. Caller passes the original description so the
// accepted hunks — the work that matters — keep the message.
// No --parallel: hunk-review produces parent→child (reviewing ≠ forking).
func SplitWithTool(revision, configFile, description string) CommandArgs {
	return []string{"split", "-r", PinRevision(revision), "--message=" + description,
		"--config-file", configFile, "--tool", "lightjj-hunks"}
}

func SetDescription(revision string, description string) (CommandArgs, string) {
	return []string{"describe", "-r", PinRevision(revision), "--stdin"}, description
}

// GetDescription reads one revision's description as a json() record, so it
// comes back byte for byte: the runner trims trailing newlines from what jj
// prints, which took a bare description's trailing blank lines with them.
// ParseDescription reads it.
func GetDescription(revision string) CommandArgs {
	return []string{"log", "-r", PinRevision(revision), "--template", `'{"description":' ++ json(description) ++ "}\n"`, "--no-graph", "--ignore-working-copy", "--color", "never", "--quiet"}
}

// ParseDescription reads GetDescription's output: ok only for exactly one record.
func ParseDescription(output string) (string, bool) {
	var descs []string
	for rec := range decodeLines[struct {
		Description *string `json:"description"`
	}](output) {
		if rec.Description != nil {
			descs = append(descs, *rec.Description)
		}
	}
	if len(descs) != 1 {
		return "", false
	}
	return descs[0], true
}

// MetaeditUpdateChangeId gives one commit a fresh change_id — the jj-guide
// "split identity" divergence resolution. Divergence = two commits sharing a
// change_id; rerolling one commit's change_id breaks the link without touching
// content. Primary use case: divergent-with-immutable-sibling where abandon
// would discard the user's mutable work and Keep can't abandon the trunk copy.
func MetaeditUpdateChangeId(commitId string) CommandArgs {
	return []string{"metaedit", "-r", PinRevision(commitId), "--update-change-id"}
}

func Abandon(revisions SelectedRevisions, ignoreImmutable bool) CommandArgs {
	args := []string{"abandon", "--retain-bookmarks"}
	args = append(args, revisions.AsArgs()...)
	if ignoreImmutable {
		args = append(args, "--ignore-immutable")
	}
	return args
}

func Diff(revision string, fileName string, color string, extraArgs ...string) CommandArgs {
	if color == "" {
		color = "always"
	}
	args := []string{"diff", "-r", PinRevision(revision), "--color", color, "--ignore-working-copy", "--config", pinGitDiffPrefix}
	if fileName != "" {
		args = append(args, EscapeFileName(fileName))
	}
	args = append(args, extraArgs...)
	return args
}

// Restore resets the named files in `revision` to their content at `revision`'s
// parent(s) — undoes this revision's changes to those files. Uses `-c` (changes-in)
// which is `--from rev- --into rev` for single-parent revisions, or restore-to-merge
// for merge commits. Callers must pass at least one file; `jj restore -c X` with
// no files empties the whole revision, which is abandon's job.
func Restore(revision string, files []string) CommandArgs {
	args := []string{"restore", "-c", PinRevision(revision)}
	args = append(args, escapeFiles(files)...)
	return args
}

func Undo() CommandArgs {
	return []string{"undo"}
}

// OpRevert applies the inverse of a specific operation. Unlike Undo() (latest-op
// shorthand), this targets an arbitrary op — the oplog right-click flow.
// (`jj op undo` was the same command; jj 0.39 removed it.)
func OpRevert(id string) CommandArgs {
	return []string{"op", "revert", id}
}

// OpRestore resets the repo state to what it was at the given operation.
// This is the "time-travel" restore — everything after `id` is discarded.
func OpRestore(id string) CommandArgs {
	return []string{"op", "restore", id}
}

// OpShow returns args for `jj op show` — the human-formatted operation-diff
// (Changed commits +/-, Changed working copy, Changed bookmarks). There's no
// template surface for this; jj renders it from the Transaction internally.
// Returned verbatim to the frontend as a <pre> block — the one place where
// passing human output through is correct rather than lazy.
func OpShow(id string) CommandArgs {
	return []string{"op", "show", "--no-graph", "--color", "never", "--ignore-working-copy", id}
}

// RestoreFromTo copies the full tree from `from` into `to` — the evolog
// "restore this version" action. No file filter (full-tree by design);
// file-scoped restore is Restore()'s job.
func RestoreFromTo(from, to string) CommandArgs {
	return []string{"restore", "--from", PinRevision(from), "--to", PinRevision(to)}
}

// RestorePathsFromTo is RestoreFromTo for the named paths only. No paths
// restores nothing (`none()`), never the whole tree, as a restore naming no
// path would.
func RestorePathsFromTo(from, to string, paths []string) CommandArgs {
	args := RestoreFromTo(from, to)
	if len(paths) == 0 {
		return append(args, "none()")
	}
	return append(args, escapeFiles(paths)...)
}

// exactName is the string pattern matching exactly one bookmark name.
//
// jj's bookmark move/advance/delete/forget/track/untrack and git push -b treat
// NAMES as pattern EXPRESSIONS: globs by default (`feat-*` would match every feat-
// bookmark), with operators — `exact:x|y` means exact:x or y, so deleting a bookmark
// called `x|y` deleted `x` and `y`. Both the prefix and the quotes are needed.
// Mirrored by bookmarkPushFlags in the frontend.
func exactName(name string) string {
	return "exact:" + QuoteSymbol(name)
}

// QuoteSymbol makes a revset string literal, so a name is never parsed as revset or
// pattern syntax. Mirrors revsetQuote in the frontend.
func QuoteSymbol(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// IsBareSymbol reports whether jj reads s, unquoted, as one plain symbol:
// parts of letters, digits, marks, `_` and `/`, joined by single `.`, `-` or
// `+` (jj's identifier; BARE in revset-complete.ts). Anything else is quoted
// or an expression (`a|b`, `(x)`). Go has no XID_Continue table, so the parts
// use the letter/digit/mark categories; a non-ASCII rune they misjudge can only
// make jj fail to parse the name, never read it as an operator — those are ASCII.
func IsBareSymbol(s string) bool {
	part := false // inside a part: a separator may follow
	for _, r := range s {
		switch {
		case r == '_' || r == '/' || unicode.IsLetter(r) || unicode.IsDigit(r) ||
			unicode.In(r, unicode.Mn, unicode.Mc, unicode.Nl, unicode.Pc):
			part = true
		case (r == '.' || r == '-' || r == '+') && part:
			part = false
		default:
			return false
		}
	}
	return part
}

// BookmarkSet: `bookmark set` creates by literal name (no globs), but still parses
// the argument as a symbol, so it is quoted too. "Set bookmark here" offers an
// existing bookmark as a move to the revision, wherever it points now, so it
// passes --allow-backwards like the move route: jj ≤0.47 refuses a backward or
// sideways set without it, while 0.48 always moves (see BookmarkSetToRemote).
func BookmarkSet(revision string, name string) CommandArgs {
	return []string{"bookmark", "set", "-r", PinRevision(revision), QuoteSymbol(name), "--allow-backwards"}
}

// BookmarkSetToRemote snaps a (typically conflicted) local bookmark to its
// remote-tracking ref name@remote (RemoteBookmark). Always passes --allow-backwards because
// the whole point of this command is "override whatever local state is, match
// remote": a conflicted bookmark has multiple targets that aren't in any
// ancestry relation, and even non-conflicted overrides may move backwards.
//
// --allow-backwards (here, in BookmarkSet and on the bookmark-move route) is required up to jj
// 0.47 and a hidden no-op from 0.48, where set/move always allow it and print
// "Warning: Moving bookmarks backwards or sideways" instead. jj plans to delete
// the flag ("0.54+"); drop it when jj.MinVersion reaches 0.48 (BACKLOG.md).
//
// jj fails it when the remote bookmark doesn't exist or is conflicted (more
// than one target); checkRemoteTarget (internal/api) refuses both first.
func BookmarkSetToRemote(name string, remote string) CommandArgs {
	return []string{"bookmark", "set", "-r", RemoteBookmark(name, remote), QuoteSymbol(name), "--allow-backwards"}
}

// RemoteBookmark is the revset of the remote bookmark name@remote's targets:
// none when there is no such remote bookmark, more than one when it is
// conflicted, hidden ones included. Not the symbol `"name"@"remote"`: from jj
// 0.48, which imports remote tags, that resolves a remote tag of the same name
// before the bookmark (jj 0.40 has no remote tags). remote_bookmarks() selects
// by bookmark and remote name only (jj 0.40–0.48), each an exact pattern.
func RemoteBookmark(name, remote string) string {
	return "remote_bookmarks(" + exactName(name) + ", " + exactName(remote) + ")"
}

func BookmarkMove(revision string, bookmark string, extraFlags ...string) CommandArgs {
	args := []string{"bookmark", "move", exactName(bookmark), "--to", PinRevision(revision)}
	args = append(args, extraFlags...)
	return args
}

// BookmarkAdvance is move restricted to forward-only (ancestor→descendant).
// jj 0.39's built-in `jj tug`. Unlike move, this refuses sideways/backwards
// moves — so accidentally hitting the wrong bookmark is safe. No
// --allow-backwards; that's the point.
func BookmarkAdvance(revision string, bookmark string) CommandArgs {
	return []string{"bookmark", "advance", exactName(bookmark), "--to", PinRevision(revision)}
}

func BookmarkDelete(name string) CommandArgs {
	return []string{"bookmark", "delete", exactName(name)}
}

// BookmarkForget forgets the local bookmark; jj then untracks its remote
// bookmarks but keeps them. includeRemotes forgets those too: for a bookmark
// with no local ref (only on a remote, or deleted locally) a plain forget has
// nothing to forget (jj: "Nothing changed.", exit 0), or only untracks.
func BookmarkForget(name string, includeRemotes bool) CommandArgs {
	args := []string{"bookmark", "forget", exactName(name)}
	if includeRemotes {
		args = append(args, "--include-remotes")
	}
	return args
}

// BookmarkTrack: --remote is a string pattern too, like the name — a remote
// called `a|b` would otherwise select remotes a and b — so it is exact-quoted.
func BookmarkTrack(name string, remote string) CommandArgs {
	args := []string{"bookmark", "track", exactName(name)}
	if remote != "" {
		args = append(args, "--remote", exactName(remote))
	}
	return args
}

func BookmarkUntrack(name string, remote string) CommandArgs {
	args := []string{"bookmark", "untrack", exactName(name)}
	if remote != "" {
		args = append(args, "--remote", exactName(remote)) // see BookmarkTrack
	}
	return args
}

func Squash(from SelectedRevisions, destination string, files []string, keepEmptied bool, ignoreImmutable bool, message string) CommandArgs {
	args := []string{"squash"}
	args = append(args, from.AsPrefixedArgs("--from")...)
	args = append(args, "--into", PinRevision(destination))
	if keepEmptied {
		args = append(args, "--keep-emptied")
	}
	// Description handling (issue #22). jj would otherwise open an editor when
	// both source and destination have descriptions, and the web UI has no way
	// to compose one interactively. A non-empty message is the combined text
	// the caller already composed (source / destination+source) — pass it via
	// -m, the non-interactive equivalent of the combine-editor. Empty message =
	// the "Destination" mode (and the empty-result fallback): keep the
	// destination's description, discard the source's.
	if message != "" {
		args = append(args, "--message="+message) // see CommitWorkingCopy
	} else {
		args = append(args, "--use-destination-message")
	}
	if ignoreImmutable {
		args = append(args, "--ignore-immutable")
	}
	if len(files) > 0 {
		args = append(args, escapeFiles(files)...)
	}
	return args
}

// SquashLeavesOldCopies lists, as identity rows (ParseIdentities reads them),
// the sources a squash of files would empty in the shape jj gets wrong (jj 0.40
// through 0.48, the newest; https://github.com/jj-vcs/jj/issues/9785). None:
// the squash is safe. --keep-emptied avoids it, as does one source at a time.
//
// jj rewrites every source that keeps something, abandons every one it empties,
// then rebases what is above, parents first. To order that it follows a rewrite
// one step only: a revision on an emptied source (gone, replaced by its parent)
// isn't seen to depend on the new copy of that parent. It lands there before
// the copy itself is rebased, and so stays on the old destination: the kept
// source and the destination end up divergent, and in a straight line the
// files that moved vanish from everything above, @ included. It takes
//
//   - a source that keeps part of itself (kept) and will itself be rebased: the
//     destination or another source it changes is among its ancestors. A
//     destination above a source is written after everything else has been
//     rebased, so it doesn't count (moved);
//   - on it, an emptied source, or several in a row (stranding). A source that
//     changes nothing counts as emptied, whatever the files: jj abandons it;
//   - above those, a revision that isn't a source.
//
// Without files every source is emptied and none is kept, so a whole squash is
// never affected. One case is listed though jj happens to get it right: when
// what is above can also be reached another way (a merge with the kept source
// itself, an older branch off it), jj may visit the copy in time. That depends
// on the order the commits were made in, which no revset tells.
//
// files() compares with the parents as squash does, and tells a rename as its
// two paths, as squash's file arguments do. The parts are --config aliases, so
// that each revision and file is written once: this command is about as long as
// the squash itself. An alias's value isn't TOML (it begins with a parenthesis),
// so jj takes it as the string it is. snapshot false adds
// --ignore-working-copy, for a caller that has just taken one.
func SquashLeavesOldCopies(from SelectedRevisions, destination string, files []string, snapshot bool) CommandArgs {
	sources := make([]string, len(from.Revisions))
	for i, rev := range from.Revisions {
		sources[i] = "(" + PinRevision(rev.GetChangeId()) + ")"
	}
	args := []string{"log", "-r", "lightjj_stranding & ::(lightjj_stranding:: ~ lightjj_moved)",
		"--no-graph", "--color", "never", "-T", identityTemplate}
	args = append(args, filesAlias("lightjj_files", files)...)
	for _, alias := range [][2]string{
		{"into", PinRevision(destination)},
		{"from", "(" + strings.Join(sources, "|") + ") ~ lightjj_into"},
		{"more", "lightjj_from & files(~lightjj_files)"}, // changes files that stay
		{"emptied", "lightjj_from ~ lightjj_more"},
		{"kept", "lightjj_more & files(lightjj_files)"},
		{"moved", "lightjj_emptied | lightjj_kept | (lightjj_into ~ lightjj_from::)"},
		{"rebased", "lightjj_kept & (lightjj_moved+)::"},
		{"stranding", "reachable(lightjj_rebased+ & lightjj_emptied, lightjj_emptied) & lightjj_rebased::"},
	} {
		args = append(args, "--config", "revset-aliases.lightjj_"+alias[0]+"=("+alias[1]+")")
	}
	if !snapshot {
		args = append(args, "--ignore-working-copy")
	}
	return args
}

// maxFilesAlias is where filesAlias begins another alias: Linux takes at most
// 128 KiB in one argument, however long the command line may be.
const maxFilesAlias = 64 << 10

// filesAlias defines name as the union of files, as --config arguments; more
// than fit in one go in parts (name_1, name_2, …) that name puts together.
func filesAlias(name string, files []string) []string {
	parts := []string{""}
	for _, f := range escapeFiles(files) {
		last := &parts[len(parts)-1]
		switch {
		case *last == "":
			*last = f
		case len(*last)+len(f) < maxFilesAlias:
			*last += "|" + f
		default:
			parts = append(parts, f)
		}
	}
	var args, names []string
	define := func(name, value string) {
		args = append(args, "--config", "fileset-aliases."+name+"=("+value+")")
	}
	if len(parts) == 1 {
		define(name, parts[0])
		return args
	}
	for i, part := range parts {
		names = append(names, fmt.Sprintf("%s_%d", name, i+1))
		define(names[i], part)
	}
	define(name, strings.Join(names, "|"))
	return args
}

// DiffRange builds args for `jj diff --from X --to Y` to compare two specific commits.
func DiffRange(from, to string, files []string) CommandArgs {
	args := []string{"diff", "--from", PinRevision(from), "--to", PinRevision(to), "--tool", ":git", "--color", "never", "--ignore-working-copy", "--config", pinGitDiffPrefix}
	if len(files) > 0 {
		args = append(args, escapeFiles(files)...)
	}
	return args
}

// bookmarkListTemplate emits one JSON object per ref, composed from named
// fields (the json() template rule, CLAUDE.md); ParseBookmarkListOutput's
// bookmarkRecord tags must match these keys. Every string goes through json():
// the \x1F-positional template this replaced shifted the author, email, time
// and "mine" of any ref whose tip's first description line or author name held
// a \x1F (git accepts both), and left jj's quoting in names (json() of a
// RefSymbol is the bare name; `q"uote` came out as `q\"uote`).
//
// Guards: if(normal_target, ...) because normal_target is absent for BOTH
// conflicted AND deleted-local refs (conflict=false in the latter, so
// if(conflict, ...) alone leaks "<Error: No Commit available>").
// if(tracked, ...) because self.tracking_*_count() errors on non-tracked refs.
// self. prefix is required on tracking_* methods. remote is null for the
// local ref.
//
// added_targets: jj 0.48 lists an absent "+" side (a bookmark deleted on one
// side and moved on the other, e.g. a fetch of a remote branch deletion after
// a local move); calling commit_id() on it renders an inline <Error:>, which
// makes the record undecodable and the bookmark vanish. jj 0.40 omits that
// side and types the elements as Commit, not Option<Commit>, so `if(c, …)`
// doesn't parse there. json(c) is "null" exactly for an absent side on both,
// so the filter drops it without matching error text. Only the comparison
// sees json(c): what lands in the record is still the one json() field. A
// normal target's added_targets is just that target, so it skips the filter,
// whose json(c) serializes the whole commit (+20% on 3000 bookmarks).
//
// .short() (no arg) matches the log template so commit_id strings compare
// equal across endpoints (jumpToBookmark findIndex depends on this).
// commit_ts is the committer timestamp in epoch seconds, 0 without a target.
const bookmarkListTemplate = `'{"name":' ++ json(name) ++ ` +
	`',"remote":' ++ if(remote, json(remote), "null") ++ ` +
	`',"tracked":' ++ json(tracked) ++ ` +
	`',"conflict":' ++ json(conflict) ++ ` +
	`',"commit_id":' ++ if(normal_target, json(normal_target.commit_id().short()), '""') ++ ` +
	`',"added_targets":[' ++ if(normal_target, json(normal_target.commit_id().short()), ` +
	`added_targets.filter(|c| json(c) != "null").map(|c| json(c.commit_id().short())).join(",")) ++ ` +
	`'],"ahead":' ++ if(tracked, stringify(self.tracking_ahead_count().lower()), "0") ++ ` +
	`',"behind":' ++ if(tracked, stringify(self.tracking_behind_count().lower()), "0") ++ ` +
	`',"synced":' ++ json(synced) ++ ` +
	`',"description":' ++ if(normal_target, json(normal_target.description().first_line()), '""') ++ ` +
	`',"author_name":' ++ if(normal_target, json(normal_target.author().name()), '""') ++ ` +
	`',"author_email":' ++ if(normal_target, json(normal_target.author().email()), '""') ++ ` +
	`',"commit_ts":' ++ if(normal_target, normal_target.committer().timestamp().format("%s"), "0") ++ ` +
	`',"mine":' ++ if(normal_target, json(normal_target.mine()), "false") ++ ` +
	`'}' ++ "\n"`

func BookmarkList(revset string) CommandArgs {
	return []string{"bookmark", "list", "-a", "-r", revset, "--template", bookmarkListTemplate, "--color", "never", "--ignore-working-copy"}
}

func BookmarkListAll() CommandArgs {
	return []string{"bookmark", "list", "-a", "--template", bookmarkListTemplate, "--color", "never", "--ignore-working-copy"}
}

// TagList emits local tag names, one JSON string per line (ParseTagNames).
func TagList() CommandArgs {
	return []string{"tag", "list", "--color", "never", "--ignore-working-copy",
		"-T", `if(remote, "", json(name) ++ "\n")`}
}

func ParseTagNames(output string) []string {
	names := []string{}
	for name := range decodeLines[string](output) {
		names = append(names, name)
	}
	return names
}

func GitFetch(flags ...string) CommandArgs {
	args := []string{"git", "fetch"}
	args = append(args, flags...)
	return args
}

// GitPush passes flags through, except that a revision a flag names (`--change
// x`, `--change=x`, `-c x`, and the same for --revision/--revisions/-r) goes
// through PinRevision: a bare change id would push whatever tag or bookmark
// carries that name instead of the revision the user picked.
func GitPush(flags ...string) CommandArgs {
	return append([]string{"git", "push"}, mapGitPushRevisions(flags, func(_, rev string) string { return PinRevision(rev) })...)
}

// GitPushChanges returns the revisions git push's --change/-c flags name, read
// as GitPush reads them. jj creates a push bookmark on each, and on a hidden
// commit that brings it back as one more copy of its change (jj 0.40, 0.48), so
// the server refuses a hidden one (checkHidden). --revision/-r is not one: it
// pushes only the local bookmarks (and, in 0.48, tags) already on a revision,
// which never sit on a hidden commit.
func GitPushChanges(flags []string) []string {
	revs := []string{}
	mapGitPushRevisions(flags, func(flag, rev string) string {
		if flag == "--change" || flag == "-c" {
			revs = append(revs, rev)
		}
		return rev
	})
	return revs
}

// mapGitPushRevisions returns flags with each value a revision flag names
// (`--change x`, `--change=x`, `-c x`, and the same for
// --revision/--revisions/-r) replaced by fn(flag, value).
func mapGitPushRevisions(flags []string, fn func(flag, rev string) string) []string {
	out := make([]string, 0, len(flags))
	for i := 0; i < len(flags); i++ {
		f := flags[i]
		if gitPushRevisionFlags[f] && i+1 < len(flags) {
			out = append(out, f, fn(f, flags[i+1]))
			i++
			continue
		}
		if flag, value, ok := strings.Cut(f, "="); ok && gitPushRevisionFlags[flag] {
			f = flag + "=" + fn(flag, value)
		}
		out = append(out, f)
	}
	return out
}

// gitPushRevisionFlags is every spelling of a git push flag whose value is a
// revision, in jj 0.40 through 0.48: --change/-c, and --revision with its alias
// --revisions and its short -r. Not --named NAME=REVISION, whose value isn't a
// bare revision, so GitPush doesn't pin it. The server admits only some of
// these (allowedGitPushFlags, internal/api), and must admit no flag naming a
// revision that GitPush doesn't pin (TestAllowedGitPushFlags_RevisionsPinned).
var gitPushRevisionFlags = map[string]bool{"--change": true, "-c": true, "--revision": true, "--revisions": true, "-r": true}

func GitRemoteList() CommandArgs {
	return []string{"git", "remote", "list", "--color", "never", "--ignore-working-copy"}
}

// RebaseOptions' zero value = no extra flags. Struct instead of trailing bools
// so adding the next flag won't churn every test call site.
type RebaseOptions struct {
	SkipEmptied     bool
	IgnoreImmutable bool
	SimplifyParents bool
}

// Rebase emits `jj rebase <source> <from...> <target> <dest> [<target> <dest> …]`.
// A single destination is the common case (rebase/squash/slide); multiple
// destinations rewrite a commit's whole parent set in place — the megamerge
// edit-parents operation. Repeating the target flag per destination mirrors
// `jj new -r a -r b` (New + FromIDs) and is how jj models a merge's parents.
func Rebase(from SelectedRevisions, destinations []string, source, target string, opts RebaseOptions) CommandArgs {
	args := []string{"rebase"}
	args = append(args, from.AsPrefixedArgs(source)...)
	for _, dest := range destinations {
		args = append(args, target, PinRevision(dest))
	}
	if opts.IgnoreImmutable {
		args = append(args, "--ignore-immutable")
	}
	if opts.SkipEmptied {
		args = append(args, "--skip-emptied")
	}
	if opts.SimplifyParents {
		args = append(args, "--simplify-parents")
	}
	return args
}

// Evolog emits one JSON object per entry (the json() template rule,
// CLAUDE.md), including the rebase-safe inter_diff in git format. inter_diff()
// diffs the patch each version contributes relative to its own parents (like
// `jj evolog -p`) — a `diff --from pred --to cur` would instead show parent
// churn when the revision was rebased between snapshots. The diff is file
// content, so it can hold any byte: the \x1E-separated records this replaced
// were cut short at the first \x1E in a file or path, dropping the rest of
// that diff and the entries after it. An entry whose operation was abandoned
// (`jj op abandon`) has no operation: jj renders that as an inline <Error:>,
// which would make the record undecodable, so it falls back to "".
func Evolog(revision string) CommandArgs {
	tmpl := `'{"commit_id":' ++ json(commit.commit_id().short(12)) ++ ` +
		`',"time":' ++ json(stringify(commit.committer().timestamp())) ++ ` +
		`',"operation":' ++ if(operation, json(operation.description()), '""') ++ ` +
		`',"predecessor_ids":[' ++ predecessors.map(|p| json(p.commit_id().short(12))).join(",") ++ ` +
		`'],"diff":' ++ json(stringify(self.inter_diff().git())) ++ ` +
		`'}' ++ "\n"`
	return []string{"evolog", "-r", PinRevision(revision), "--no-graph", "--color", "never", "--ignore-working-copy", "--config", pinGitDiffPrefix, "-T", tmpl}
}

type EvologEntry struct {
	CommitId       string   `json:"commit_id"`
	Time           string   `json:"time"`
	Operation      string   `json:"operation"`
	PredecessorIds []string `json:"predecessor_ids"`
	Diff           string   `json:"diff"`
}

// ParseEvolog parses Evolog output; the record keys are EvologEntry's tags.
// Lines that don't decode, or carry no commit id, are skipped.
func ParseEvolog(output string) []EvologEntry {
	entries := []EvologEntry{}
	for e := range decodeLines[EvologEntry](output) {
		if e.CommitId == "" {
			continue
		}
		e.PredecessorIds = nonNil(e.PredecessorIds)
		entries = append(entries, e)
	}
	return entries
}

// CurrentOpId returns the short ID of the most recent operation.
func CurrentOpId() CommandArgs {
	return []string{"op", "log", "--no-graph", "--color", "never", "--ignore-working-copy",
		"--limit", "1", "-T", `self.id().short()`}
}

// PollOpId is CurrentOpId WITHOUT --ignore-working-copy — it snapshots first.
// SSH mode has no fs-watcher and no snapshotLoop: this IS the snapshot path.
// Without it, remote editor saves are invisible (diff/log use
// --ignore-working-copy, nothing else snapshots). One SSH round trip does
// snapshot + op-id read.
func PollOpId() CommandArgs {
	return []string{"op", "log", "--no-graph", "--color", "never",
		"--limit", "1", "-T", `self.id().short()`}
}

// DebugSnapshot asks jj to snapshot the working copy. Advances op_heads only
// if the WC actually differs. Used by the filesystem watcher to catch raw file
// edits that jj hasn't observed yet.
//
// Was `debug snapshot` until jj 0.39 promoted it to `util snapshot` (the old
// form is deprecated, removed in v0.45). Function name kept for call-site
// stability — the periodic loop fires this every 5s, so the deprecation
// warning would have been a log-spam firehose.
func DebugSnapshot() CommandArgs {
	return []string{"util", "snapshot"}
}

type OpEntry struct {
	ID          string `json:"id"`
	Description string `json:"description"`
	Time        string `json:"time"`
	IsCurrent   bool   `json:"is_current"`
}

// OpLog is the reference for the "new jj output parsing uses json() templates" rule
// (CLAUDE.md, Go conventions). One JSON object per line with a schema WE
// define in the template:
//
//	{"id": ..., "description": ..., "time": ..., "current": ...}
//
// Why this shape and not json(self): whole-object serialization has whatever
// schema jj's internal type happens to serialize to, which can change between
// releases. Composing named fields keeps the wire schema under our control.
//
// Why this beats a \x1F-positional template: json() escapes
// embedded newlines/quotes/control characters, so no delimiter hierarchy, no
// SplitN position counting, and free-text fields can never shift columns.
// Booleans use the proven if(...) form ("true"/"false" are valid bare JSON
// values); json() is only relied on for what it must do — escape strings.
func OpLog(limit int) CommandArgs {
	args := []string{"op", "log", "--no-graph", "--color", "never", "--ignore-working-copy"}
	if limit > 0 {
		args = append(args, "--limit", strconv.Itoa(limit))
	}
	tmpl := `'{"id":' ++ json(self.id().short()) ++ ',"description":' ++ json(self.description()) ++ ',"time":' ++ json(stringify(self.time().start())) ++ ',"current":' ++ if(self.current_operation(), "true", "false") ++ '}' ++ "\n"`
	args = append(args, "-T", tmpl)
	return args
}

// ParseOpLog parses OpLog output (one JSON object per line). Lines that don't
// decode are skipped. Returns an empty slice, never nil.
func ParseOpLog(output string) []OpEntry {
	type opRecord struct {
		ID          string `json:"id"`
		Description string `json:"description"`
		Time        string `json:"time"`
		Current     bool   `json:"current"`
	}
	entries := []OpEntry{}
	for rec := range decodeLines[opRecord](output) {
		entries = append(entries, OpEntry{
			ID:          rec.ID,
			Description: rec.Description,
			Time:        rec.Time,
			IsCurrent:   rec.Current,
		})
	}
	return entries
}

// OpInfo is one operation as UndoTarget reads it.
type OpInfo struct {
	ID          string // full hex id
	Description string
	// Workspace is the bare name of the workspace the operation was made in,
	// "" when it wasn't made from one.
	Workspace string
	// Snapshot: the operation only recorded files changed on disk.
	Snapshot bool
}

// OpAt reads the newest operation, or with at the operation `at` (a full or
// short hex id), as one OpInfo record (ParseOpInfo).
func OpAt(at string) CommandArgs {
	args := []string{"op", "log", "--no-graph", "--color", "never", "--ignore-working-copy", "--limit", "1"}
	if at != "" {
		args = append(args, "--at-op", at)
	}
	tmpl := `'{"id":' ++ json(self.id()) ++ ',"description":' ++ json(self.description()) ++ ',"workspace":' ++ json(self.workspace_name()) ++ ',"snapshot":' ++ json(self.snapshot()) ++ '}' ++ "\n"`
	return append(args, "-T", tmpl)
}

// ParseOpInfo parses OpAt output; false when it holds no record with an id.
func ParseOpInfo(output string) (OpInfo, bool) {
	type opRecord struct {
		ID          string `json:"id"`
		Description string `json:"description"`
		Workspace   string `json:"workspace"`
		Snapshot    bool   `json:"snapshot"`
	}
	for rec := range decodeLines[opRecord](output) {
		if rec.ID == "" {
			continue
		}
		return OpInfo{ID: rec.ID, Description: rec.Description, Workspace: opWorkspaceName(rec.Workspace), Snapshot: rec.Snapshot}, true
	}
	return OpInfo{}, false
}

// opWorkspaceName turns the template's workspace_name() back into the name.
// jj renders it as the name's revset symbol plus "@" (0.40 through 0.48): bare
// when the name is a plain identifier, else a string literal — `"my ws"@` —
// escaped by jj's escape_string (`\"`, `\\`, `\t`, `\r`, `\n`, `\0`, `\xHH`
// for other ASCII control characters). An escape it doesn't know is kept as
// written, so such a name can only fail to match, never match another.
func opWorkspaceName(s string) string {
	s = strings.TrimSuffix(s, "@")
	if len(s) < 2 || s[0] != '"' || s[len(s)-1] != '"' {
		return s
	}
	s = s[1 : len(s)-1]
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 == len(s) {
			b.WriteByte(s[i])
			continue
		}
		i++
		switch s[i] {
		case '"', '\\':
			b.WriteByte(s[i])
		case 't':
			b.WriteByte('\t')
		case 'r':
			b.WriteByte('\r')
		case 'n':
			b.WriteByte('\n')
		case '0':
			b.WriteByte(0)
		case 'x':
			if i+2 < len(s) {
				if n, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
					b.WriteByte(byte(n))
					i += 2
					continue
				}
			}
			b.WriteString(`\x`)
		default:
			b.WriteByte('\\')
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// undoDescPrefix begins the description jj gives an undo: "undo: restore to
// operation <full hex id>" (UNDO_OP_DESC_PREFIX in jj's cli/src/commands/undo.rs,
// the same from 0.40 through 0.48). jj undo reads it back to grow its stack.
const undoDescPrefix = "undo: restore to operation "

// UndoStackTarget reports which operation `jj undo` undoes when the newest
// operation has this description: for an undo, the operation it restored to
// (so repeated undos walk back); for anything else, the newest one itself
// (ok false). The id comes from an operation's description, so it is checked
// to be hex before it can reach a command line.
func UndoStackTarget(description string) (opId string, ok bool) {
	id, found := strings.CutPrefix(description, undoDescPrefix)
	if !found || id == "" || strings.Trim(id, "0123456789abcdef") != "" {
		return "", false
	}
	return id, true
}

// ConfigGet returns args to read a single jj config key. Exits non-zero if
// the key is unset — caller treats that as "not configured".
func ConfigGet(key string) CommandArgs {
	return []string{"config", "get", key, "--color", "never", "--ignore-working-copy"}
}

// FileShow returns args for `jj file show` to get a file's content at a revision.
// Uses EscapeFileName for consistency and to prevent dash-prefix flag injection.
//
// snapshotMarkers forces ui.conflict-marker-style=snapshot so reconstructSides()
// sees byte-exact base in `-------` sections. ONLY merge-controller wants this —
// hunk-review (App.svelte executeHunkReview) needs FileShow to match Diff() and
// `jj split --tool`'s $left, which both use the user's configured style; a
// mismatch shifts applyHunks line offsets and silently commits corrupted output.
func FileShow(revision string, path string, snapshotMarkers bool) CommandArgs {
	args := []string{"file", "show", "-r", PinRevision(revision), "--ignore-working-copy"}
	if snapshotMarkers {
		args = append(args, "--config", "ui.conflict-marker-style=snapshot")
	}
	return append(args, EscapeFileName(path))
}

// ResolveApply commits a resolved file at any mutable revision via
// `jj resolve --tool`, where the "tool" is lightjj itself copying resultPath over
// $output (`--copy-file`, cmd/lightjj/copy_file.go) — not `cp`, which Windows lacks.
// jj materializes $base/$left/$right/$output as temp files, runs the tool, and on
// exit 0 commits whatever's in $output. Inline --config (no temp TOML) so the only
// filesystem dependency is resultPath itself. %q is TOML-basic-string compatible
// for paths.
//
// Local-only — both paths must be readable by the jj subprocess. SSH mode
// should 501 at the handler (matching handleSplitHunks).
func ResolveApply(rev, selfBinary, resultPath, repoRelPath string) CommandArgs {
	return []string{
		"resolve", "-r", PinRevision(rev),
		"--config", fmt.Sprintf(`merge-tools.ljjcp.program=%q`, selfBinary),
		"--config", fmt.Sprintf(`merge-tools.ljjcp.merge-args=[%q,"$output"]`, "--copy-file="+resultPath),
		"--tool", "ljjcp",
		"--", EscapeFileName(repoRelPath),
	}
}

// Resolve returns args for `jj resolve` to resolve a conflicted file with a tool.
func Resolve(revision string, file string, tool string) CommandArgs {
	return []string{"resolve", "--tool", tool, "-r", PinRevision(revision), EscapeFileName(file)}
}

// FileLog returns LogGraph args scoped to commits touching path. Thin wrapper
// — the revset does all the work. Kept server-side so EscapeFileName's quote
// handling stays the single source of truth (paths can contain " and \).
//
// The mutable() intersection is a fallback for repos where the changed-path
// index hasn't been built: files() without the index is O(commits×tree-diff),
// 20+s on large repos. mutable() evaluates first (cheap) so files() only runs
// on those commits. full=true drops the scope — caller must ensure the index
// is built first (frontend hits /api/index-paths separately; handleFileHistory
// does NOT build inline — that exceeds the 30s read timeout on large repos).
func FileLog(path string, limit int, full bool) CommandArgs {
	revset := "files(" + EscapeFileName(path) + ")"
	if !full {
		revset = "mutable() & " + revset
	}
	return LogGraph(revset, limit)
}

// FileLogAt returns LogGraph args for the revision whose version of path a
// revision shows: the newest one at or before it that touched the file. That is
// the revision itself when it changed the file; a merge can name one on each
// side. Same cost caveat as FileLog's full tier, so build the index first.
func FileLogAt(path, revision string) CommandArgs {
	return LogGraph("heads(::("+PinRevision(revision)+") & files("+EscapeFileName(path)+"))", 0)
}

// IndexChangedPaths builds jj's changed-path index (per-commit path Bloom
// filter, .jj/repo/index/changed_paths/). Once built, files() revsets use it
// automatically — ~70× speedup on merge-heavy repos per jj#4674. The index is
// segment-based and persists; re-running appends new commits only. Under
// `debug` because jj hasn't promoted it to stable yet (jj#7250).
func IndexChangedPaths() CommandArgs {
	return []string{"debug", "index-changed-paths"}
}

// ConflictList returns args for a jj log call emitting every conflicted
// commit in revset with its conflicted-files list + side counts. Used by
// the merge-mode conflict queue to show all conflicts in one fetch.
//
// One JSON object per commit (the json() template rule, CLAUDE.md); the keys
// are ConflictEntry's/ConflictFile's tags. A path can hold a newline or any
// control character and so can a description, which shifted or split the
// \x1E/\x1F/\x1D-delimited records this replaced.
//
// This omits diff stats (additions/deletions) — the queue
// only needs path + side_count for the list UI.
func ConflictList(revset string) CommandArgs {
	if revset == "" {
		// `& mutable()` is a 60× speedup on large repos — jj evaluates the
		// cheap mutable() filter first, then checks conflicts only on those.
		// conflicts() alone scans every commit. Also semantically correct:
		// the user can only RESOLVE mutable conflicts anyway.
		revset = "conflicts() & mutable()"
	}
	tmpl := `'{"commit_id":' ++ json(self.commit_id().short()) ++ ` +
		`',"change_id":' ++ json(self.change_id().short()) ++ ` +
		`',"description":' ++ json(self.description().first_line()) ++ ` +
		`',"files":[' ++ conflicted_files.map(|f| '{"path":' ++ json(f.path()) ++ ',"sides":' ++ stringify(f.conflict_side_count()) ++ '}').join(",") ++ ` +
		`']}' ++ "\n"`
	return []string{"log", "-r", revset,
		"--no-graph", "--color", "never", "--ignore-working-copy", "-T", tmpl}
}

// ConflictEntry is one commit's conflicted files from ConflictList.
type ConflictEntry struct {
	CommitId    string          `json:"commit_id"`
	ChangeId    string          `json:"change_id"`
	Description string          `json:"description"`
	Files       []*ConflictFile `json:"files"`
}

// ConflictFile is a single conflicted file with its N-way side count.
type ConflictFile struct {
	Path  string `json:"path"`
	Sides int    `json:"sides"`
}

// ParseConflictList parses ConflictList template output into an ordered slice.
// Order preserves jj log emission order (topological, descendants-first).
// Lines that don't decode, or carry no commit id, are skipped.
func ParseConflictList(output string) []*ConflictEntry {
	entries := []*ConflictEntry{}
	for e := range decodeLines[ConflictEntry](output) {
		if e.CommitId == "" {
			continue
		}
		files := []*ConflictFile{}
		for _, f := range e.Files {
			if f != nil && f.Path != "" {
				files = append(files, f)
			}
		}
		e.Files = files
		entries = append(entries, &e)
	}
	return entries
}

// WorkspaceAdd returns args for `jj workspace add <dest> --name <name> [-r <revision>]`.
// Destination is an absolute path; jj refuses if it already exists with content.
// Name is optional (jj defaults to basename(dest)) but always passed here so
// callers see the same name in working_copies output as they typed.
//
// revision (optional) becomes the PARENT of the new workspace's working-copy
// commit — `jj new <revision>` semantics, not a checkout. Used by "Add
// workspace here" on a revision context menu so the new workspace starts atop
// that rev.
//
// Empty means the current workspace's @ parents, and is always sent as `-r @-`
// rather than left to jj: jj 0.48 changed the implicit default to the closest
// immutable ancestor of @ (`revsets.workspace-add`, default
// `heads(::@ & immutable())` — usually trunk), so leaving
// it out would make "New workspace" start somewhere different depending on the
// installed jj. Two differences from the pre-0.48 implicit default: a merge @
// gets its parents in revset order rather than @'s own order, and a workspace
// with no working-copy commit now errors instead of falling back to root (as
// jj 0.48 itself does). The cost: a user's own `revsets.workspace-add` is not
// consulted here.
func WorkspaceAdd(dest, name, revision string) CommandArgs {
	args := []string{"workspace", "add", dest}
	if name != "" {
		args = append(args, "--name="+name) // see CommitWorkingCopy: the add regex admits a leading "-"
	}
	if revision == "" {
		revision = "@-"
	}
	return append(args, "-r", PinRevision(revision))
}

// WorkspaceForget returns args for `jj workspace forget -- <name>`.
// Stops tracking the named workspace's working-copy commit. The on-disk
// directory is NOT touched (jj leaves it for the user to delete). Takes a name
// so any workspace can be forgotten from the shared repo store — unlike rename/
// update-stale which only act on the current workspace.
//
// The "--" separator is load-bearing: without it, a name like "--quiet" is
// parsed by jj as a flag and `jj workspace forget --quiet` forgets the CURRENT
// workspace instead of erroring (same precedent as ResolveApply's file arg).
func WorkspaceForget(name string) CommandArgs {
	return []string{"workspace", "forget", "--", name}
}

// WorkspaceRename returns args for `jj workspace rename -- <newName>`.
// jj renames the CURRENT workspace (the one `-R` points at) — there is no
// argument to select which workspace, so callers must already be operating in
// the workspace they want to rename. "--" prevents flag-like names from being
// parsed as flags (see WorkspaceForget).
func WorkspaceRename(newName string) CommandArgs {
	return []string{"workspace", "rename", "--", newName}
}

// WorkspaceUpdateStale returns args for `jj workspace update-stale`.
// Recovers a workspace whose working-copy commit was rewritten by another
// workspace. jj snapshots any uncommitted edits into a new commit first, then
// checks out the current view's @ — no data loss, but files change on disk.
func WorkspaceUpdateStale() CommandArgs {
	return []string{"workspace", "update-stale"}
}

// WorkspaceUpdateStaleAt returns `jj workspace update-stale` args scoped to
// ANOTHER workspace via -R <path> (issue #21: recover a sibling workspace
// without switching tabs). The caller MUST run this through RunRaw or
// runner.RunRawMutation, prepending "jj" — NOT Run/RunForMutation. In SSH mode
// those inject the tab's own -R (SSHRunner.wrapArgs), and jj rejects two --repository flags as a hard error;
// RunRaw passes argv verbatim (local: cwd=RepoDir, the explicit -R overrides;
// SSH: `cd RepoPath && <argv>`, the explicit -R targets the sibling).
// Idempotent: a fresh workspace prints "Attempted recovery, but the working
// copy is not stale" and exits 0, so it is safe to run unconditionally.
func WorkspaceUpdateStaleAt(path string) CommandArgs {
	return []string{"-R", path, "workspace", "update-stale"}
}

// WorkspaceList returns args for `jj workspace list` with a template.
// WorkspaceRef.name() + .target() (Commit) — structured output, no parsing
// of "default: skpssuxl a14ce848 desc" human format (which broke on
// workspace names containing ": ").
//
// target.current_working_copy() is "is this workspace's target commit MY @?"
// — NOT "is this the current workspace". Two workspaces pointing at the same
// commit both report true (observed: user opened default workspace, selector
// showed a secondary workspace because both were on the same commit and the
// secondary sorted last). handleWorkspaces breaks ties via path-match
// against RepoDir. Path-matching was the ORIGINAL approach but broke in SSH
// mode where --remote path isn't canonical; the hybrid keeps ws.Current as
// primary signal (works in SSH) and only path-matches on collision.
//
// One JSON object per workspace (the json() template rule, CLAUDE.md); the
// keys are Workspace's tags. json(name) is the bare name: rendered as text jj
// quotes a name like `my ws` ("my ws"), which no command taking a workspace
// name accepts back. path is LAST — see ParseWorkspaceList.
func WorkspaceList() CommandArgs {
	tmpl := `'{"name":' ++ json(name) ++ ` +
		`',"change_id":' ++ json(target.change_id().short()) ++ ` +
		`',"commit_id":' ++ json(target.commit_id().short()) ++ ` +
		`',"current":' ++ json(target.current_working_copy()) ++ ` +
		`',"path":' ++ json(self.root()) ++ ` +
		`'}' ++ "\n"`
	return []string{"workspace", "list", "--color", "never", "--ignore-working-copy", "-T", tmpl}
}

// Workspace represents a jj workspace entry.
type Workspace struct {
	Name     string `json:"name"`
	ChangeId string `json:"change_id"`
	CommitId string `json:"commit_id"`
	Current  bool   `json:"current"`
	// Path is the absolute root, or empty when jj doesn't know it: workspaces
	// created before jj recorded paths were never backfilled.
	Path string `json:"path,omitempty"`
}

// ParseWorkspaceList parses WorkspaceList template output. Lines that don't
// decode, or carry no name, are skipped. It reads lines itself rather than
// through decodeLines, which drops the lines it must repair.
func ParseWorkspaceList(output string) []Workspace {
	workspaces := []Workspace{}
	for line := range strings.SplitSeq(output, "\n") {
		var ws Workspace
		if json.Unmarshal([]byte(line), &ws) != nil {
			// jj < 0.47 renders an unknown root (none recorded, or the
			// directory is gone) INTO the output as `<Error: …>`, which isn't
			// JSON; newer jj gives the path, or "". path is the last key and
			// everything before it is JSON, where a `"` inside a string is
			// escaped — so the first `,"path":` is ours. Keep the workspace,
			// without a path.
			head, tail, ok := strings.Cut(line, `,"path":`)
			if !ok || !strings.HasPrefix(tail, "<Error:") || json.Unmarshal([]byte(head+"}"), &ws) != nil {
				continue
			}
			ws.Path = ""
		}
		if ws.Name == "" {
			continue
		}
		workspaces = append(workspaces, ws)
	}
	return workspaces
}
