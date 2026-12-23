//go:build integration

package jj_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/chronologos/lightjj/internal/jj"
	"github.com/chronologos/lightjj/internal/parser"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Free text from a repo — descriptions, author names and emails, paths,
// bookmark and workspace names, file content — can hold any byte the
// delimiter templates used (\x1C–\x1F, \n, the _PREFIX: marker), and git and jj
// accept all of them, so a commit fetched from anyone's remote can carry them.
// These tests put them in a real repo and check that each builder's output
// parses back to exactly what jj stored. Every one of them failed with the
// \x1F-positional templates.
const (
	hostileLine  = "one\x1ftwo\x1ethree\x1dfour\x1cfive _PREFIX:six\ttab \"quoted\" back\\slash"
	hostileDesc  = hostileLine + "\nsecond\x1fline\n"
	hostileName  = "Evil\x1fName _PREFIX:x"
	hostileEmail = "ev_PREFIX:true\x1fil@example.com"
	hostileText  = "content\x1ewith\x1fseparators\x1d\n"
)

var hostilePaths = []string{"fs\x1cname.txt", "gs\x1dname.txt", "nl\nname.txt", "rs\x1ename.txt", "sp ace.txt", "us\x1fname.txt", "日本.txt"}

// hostileJJ returns a runner for jj in a fresh repo whose author name and email
// are hostile. Failing commands fail the test.
func hostileJJ(t *testing.T) (dir string, run func(args ...string) string) {
	t.Helper()
	dir = t.TempDir()
	run = jjIn(t, dir)
	run("git", "init")
	return dir, run
}

// jjIn returns a runner for jj in dir, with the hostile author.
func jjIn(t *testing.T, dir string) func(args ...string) string {
	env := append(os.Environ(), "JJ_CONFIG=", "NO_COLOR=1", "JJ_USER="+hostileName, "JJ_EMAIL="+hostileEmail)
	return func(args ...string) string {
		t.Helper()
		cmd := exec.Command("jj", args...)
		cmd.Dir, cmd.Env = dir, env
		out, err := cmd.Output()
		if err != nil {
			var stderr []byte
			if exit, ok := err.(*exec.ExitError); ok {
				stderr = exit.Stderr
			}
			t.Fatalf("jj %q: %v\n%s", args, err, stderr)
		}
		return string(out)
	}
}

func idsOf(run func(args ...string) string, rev string) (changeId, commitId string) {
	out := strings.Fields(run("log", "--no-graph", "--ignore-working-copy", "-r", rev, "-T", `change_id.short() ++ " " ++ commit_id.short()`))
	return out[0], out[1]
}

// One commit (@) holding every hostile field, three bookmarks whose names jj
// quotes, and a second workspace whose name has a space.
func TestParsers_HostileCommit(t *testing.T) {
	dir, run := hostileJJ(t)
	for _, p := range hostilePaths {
		require.NoError(t, os.WriteFile(filepath.Join(dir, p), []byte(hostileText), 0o644))
	}
	run("describe", "-m", hostileDesc) // snapshots the files too
	run("bookmark", "create", "-r", "@", `"a b"`, `"q\"uote"`, `"x@y"`)
	wsDir := filepath.Join(t.TempDir(), "ws")
	run("workspace", "add", "--name", "my ws", "-r", "@", wsDir)
	changeId, commitId := idsOf(run, "@")
	bookmarkNames := []string{"a b", "q\"uote", "x@y"}

	t.Run("LogGraph", func(t *testing.T) {
		rows := parser.ParseGraphLog(run(jj.LogGraph("all()", 0)...))
		require.Len(t, rows, 3, "@, the other workspace's commit, root")
		var found, foundWs bool
		for _, r := range rows {
			if r.Commit.ChangeId == changeId {
				found = true
				assert.Equal(t, commitId, r.Commit.CommitId)
				assert.Equal(t, hostileLine, r.Description)
				assert.Equal(t, hostileEmail, r.Commit.AuthorEmail)
				assert.True(t, r.Commit.IsWorkingCopy)
				assert.False(t, r.Commit.Immutable)
				assert.True(t, r.Commit.Mine)
				assert.Equal(t, []string{"default"}, r.Commit.WorkingCopies)
				assert.Equal(t, []string{"000000000000"}, r.Commit.ParentIds)
				var names []string
				for _, b := range r.Bookmarks {
					names = append(names, b.Name)
				}
				assert.Equal(t, bookmarkNames, names)
			}
			if slices.Equal(r.Commit.WorkingCopies, []string{"my ws"}) {
				foundWs = true
				assert.Equal(t, []string{commitId}, r.Commit.ParentIds)
			}
		}
		assert.True(t, found, "no row for @ (%s)", changeId)
		assert.True(t, foundWs, `no row with working copy "my ws"`)
	})

	t.Run("BookmarkList", func(t *testing.T) {
		bms := jj.ParseBookmarkListOutput(run(jj.BookmarkListAll()...), "origin")
		var names []string
		for _, b := range bms {
			names = append(names, b.Name)
			require.NotNil(t, b.Local, b.Name)
			assert.Equal(t, commitId, b.CommitId)
			assert.Equal(t, hostileLine, b.Local.Description)
			assert.Equal(t, hostileName, b.Local.AuthorName)
			assert.Equal(t, hostileEmail, b.Local.AuthorEmail)
			assert.Positive(t, b.Local.CommitTs)
			assert.True(t, b.Local.Mine)
		}
		assert.Equal(t, bookmarkNames, names)
	})

	t.Run("WorkspaceList", func(t *testing.T) {
		wss := jj.ParseWorkspaceList(run(jj.WorkspaceList()...))
		var names []string
		for _, ws := range wss {
			names = append(names, ws.Name)
		}
		assert.Equal(t, []string{"default", "my ws"}, names)
		// The parsed name must work as a command argument.
		run(jj.WorkspaceForget("my ws")...)
		assert.Len(t, jj.ParseWorkspaceList(run(jj.WorkspaceList()...)), 1)
	})

	t.Run("FilesTemplate", func(t *testing.T) {
		want := []jj.FileChange{}
		for _, p := range hostilePaths {
			want = append(want, jj.FileChange{Type: "A", Path: p, Additions: 1})
		}
		assert.Equal(t, want, jj.ParseFilesTemplate(run(jj.FilesTemplate(commitId)...)))
		desc, files, ok := jj.ParseRevisionMeta(run(jj.RevisionMeta(commitId)...))
		assert.True(t, ok)
		assert.Equal(t, hostileDesc, desc)
		assert.Equal(t, want, files)
	})

	t.Run("Evolog", func(t *testing.T) {
		entries := jj.ParseEvolog(run(jj.Evolog(changeId)...))
		count := strings.Count(run("evolog", "--no-graph", "--ignore-working-copy", "-r", changeId, "-T", `"x\n"`), "x\n")
		require.Len(t, entries, count)
		var diff string
		for _, e := range entries {
			diff += e.Diff
		}
		for _, p := range hostilePaths {
			assert.Contains(t, diff, "+++ b/"+p+"\n")
		}
		assert.Equal(t, len(hostilePaths), strings.Count(diff, "+content\x1ewith\x1fseparators\x1d\n"))
	})
}

// Which renames FilesTemplate reports: those that delete their source. A merge
// that edits a file one parent had renamed is a rename to jj too, from a path
// that is already gone; naming it made a split of that merge fail (jj finds no
// such file), and there is nothing of it to move.
func TestFilesTemplate_RenamedFrom(t *testing.T) {
	dir, run := hostileJJ(t)
	write := func(name, s string) { require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(s), 0o644)) }
	text := strings.Repeat("a line of the file\n", 20)
	rename := func(from, to string) { require.NoError(t, os.Rename(filepath.Join(dir, from), filepath.Join(dir, to))) }
	commit := func() string {
		run("status") // snapshots
		_, id := idsOf(run, "@")
		return id
	}
	old := "old\nname.txt"
	write(old, text)
	base := commit()
	run("new", base)
	rename(old, "new.txt")
	renames := commit()
	run("new", base)
	write("side.txt", text+"side\n")
	side := commit()
	run("new", side, renames)
	write("new.txt", text+"more\n")
	edits := commit()
	run("new", side, renames)
	rename("side.txt", "moved.txt")
	moves := commit()

	from := func(rev string) map[string][]string {
		got := map[string][]string{}
		for _, f := range jj.ParseFilesTemplate(run(jj.FilesTemplate(rev)...)) {
			got[f.Path] = f.RenamedFrom
		}
		return got
	}
	assert.Equal(t, map[string][]string{"new.txt": {old}}, from(renames))
	assert.Equal(t, map[string][]string{"new.txt": nil}, from(edits))
	assert.Equal(t, map[string][]string{"moved.txt": {"side.txt"}}, from(moves))
}

// A merge whose one conflicted file has a newline in its path, described with
// hostile text.
func TestParsers_HostileConflict(t *testing.T) {
	dir, run := hostileJJ(t)
	path := "nl\nname.txt"
	write := func(s string) { require.NoError(t, os.WriteFile(filepath.Join(dir, path), []byte(s), 0o644)) }
	write("base\n")
	run("commit", "-m", "base")
	base, _ := idsOf(run, "@-")
	write("one\n")
	run("describe", "-m", "one")
	one, _ := idsOf(run, "@")
	run("new", base)
	write("two\n")
	run("describe", "-m", "two")
	two, _ := idsOf(run, "@")
	run("new", one, two, "-m", hostileDesc)
	changeId, commitId := idsOf(run, "@")

	entries := jj.ParseConflictList(run(jj.ConflictList("")...))
	require.Len(t, entries, 1)
	assert.Equal(t, &jj.ConflictEntry{
		CommitId: commitId, ChangeId: changeId, Description: hostileLine,
		Files: []*jj.ConflictFile{{Path: path, Sides: 2}},
	}, entries[0])

	files := jj.ParseFilesTemplate(run(jj.FilesTemplate(commitId)...))
	require.Len(t, files, 1)
	assert.Equal(t, path, files[0].Path)
	assert.True(t, files[0].Conflict)
	assert.Equal(t, 2, files[0].ConflictSides)
}

// Two versions of one change, both with hostile first lines; then the same
// pair made immutable, for the stale-immutable query.
func TestParsers_HostileDivergence(t *testing.T) {
	_, run := hostileJJ(t)
	run("describe", "-m", "original")
	run("bookmark", "create", "-r", "@", `"a b"`)
	op := strings.TrimSpace(run("op", "log", "--no-graph", "--limit", "1", "-T", "self.id().short()"))
	changeId, _ := idsOf(run, "@")
	run("new")
	run("describe", "-r", changeId, "-m", hostileLine+" A")
	run("describe", "--at-op", op, "-r", changeId, "-m", hostileLine+" B")

	want := strings.Fields(run("log", "--no-graph", "--ignore-working-copy", "-r", "(divergent() & mutable())::", "-T", `commit_id ++ "\n"`))
	require.Len(t, want, 3, "two divergent versions + @ on one of them")
	entries := jj.ParseDivergence(run(jj.Divergence()...))
	var got, descs []string
	for _, e := range entries {
		got = append(got, e.CommitId)
		// The one workspace's @ (the working_copies keyword is empty here).
		assert.Equal(t, e.IsWorkingCopy, e.AnyWorkingCopy, e.Description)
		if e.Divergent {
			descs = append(descs, e.Description)
			assert.Equal(t, []string{"a b"}, e.Bookmarks)
			assert.Equal(t, []string{"zzzzzzzzzzzz"}, e.ParentChangeIds)
			assert.Equal(t, []string{""}, e.ParentDescriptions, "the root commit's")
		} else {
			// @, on one version: its parent's first line, whole.
			assert.Contains(t, []string{hostileLine + " A", hostileLine + " B"}, e.ParentDescriptions[0])
		}
	}
	assert.Equal(t, want, got)
	slices.Sort(descs)
	assert.Equal(t, []string{hostileLine + " A", hostileLine + " B"}, descs)

	// Another workspace's @, a new commit on version A: some workspace's @
	// too, though not this one's.
	run("workspace", "add", "--name", "ws2", "-r", `exactly(description(substring:" A"), 1)`, filepath.Join(t.TempDir(), "ws2"))
	var anyWC, thisWC int
	for _, e := range jj.ParseDivergence(run(jj.Divergence()...)) {
		if e.AnyWorkingCopy {
			anyWC++
		}
		if e.IsWorkingCopy {
			thisWC++
		}
	}
	assert.Equal(t, []int{2, 1}, []int{anyWC, thisWC})

	run("config", "set", "--repo", `revset-aliases."immutable_heads()"`, "all()")
	stale := jj.ParseStaleImmutable(run(jj.StaleImmutable()...))
	require.Len(t, stale, 2)
	descs = nil
	for _, e := range stale {
		descs = append(descs, e.Description)
		assert.Equal(t, []string{"a b"}, e.LocalBookmarks)
	}
	slices.Sort(descs)
	assert.Equal(t, []string{hostileLine + " A", hostileLine + " B"}, descs)
}

// Entries whose operation was abandoned (`jj op abandon`) have no operation;
// jj renders that as an inline <Error:>, which must not drop the entry.
func TestParsers_EvologAbandonedOperation(t *testing.T) {
	_, run := hostileJJ(t)
	run("describe", "-m", "first")
	run("describe", "-m", "second")
	run("op", "abandon", "..@-")
	changeId, _ := idsOf(run, "@")
	count := strings.Count(run("evolog", "--no-graph", "--ignore-working-copy", "-r", changeId, "-T", `"x\n"`), "x\n")
	entries := jj.ParseEvolog(run(jj.Evolog(changeId)...))
	require.Len(t, entries, count)
	var ops []string
	for _, e := range entries {
		ops = append(ops, e.Operation)
	}
	assert.Contains(t, ops, "")
}

// A bookmark deleted on one side and moved on the other. jj 0.48 lists the
// absent side in added_targets, and commit_id() on it renders an inline
// <Error:> that made the record undecodable, so the bookmark vanished from the
// list, local and tracked-remote entries both.
func TestParsers_BookmarkDeletedAndMoved(t *testing.T) {
	t.Run("ConcurrentOps", func(t *testing.T) {
		_, run := hostileJJ(t)
		run("describe", "-m", "A")
		run("new", "-m", "B")
		run("bookmark", "create", "delmove", "-r", "@-")
		op := strings.TrimSpace(run("op", "log", "--no-graph", "--limit", "1", "-T", "self.id().short()"))
		run("bookmark", "delete", "delmove")
		run("bookmark", "set", "delmove", "-r", "@", "--at-op", op)
		_, moved := idsOf(run, "@")

		bms := jj.ParseBookmarkListOutput(run(jj.BookmarkListAll()...), "origin")
		require.Len(t, bms, 1)
		assert.Equal(t, "delmove", bms[0].Name)
		assert.True(t, bms[0].Conflict)
		assert.Equal(t, []string{moved}, bms[0].AddedTargets)
		require.NotNil(t, bms[0].Local)
	})

	// The everyday route: a tracked branch moved locally is deleted on the
	// remote (a merged pull request), then fetched.
	t.Run("FetchedDeletion", func(t *testing.T) {
		originDir, origin := hostileJJ(t)
		origin("describe", "-m", "base")
		origin("bookmark", "create", "feat", "-r", "@")
		origin("new")

		dir := t.TempDir()
		jjIn(t, dir)("git", "clone", originDir, "a")
		run := jjIn(t, filepath.Join(dir, "a"))
		run("bookmark", "track", "feat@origin")
		run("new", "feat", "-m", "local work")
		run("bookmark", "set", "feat", "-r", "@")
		_, moved := idsOf(run, "@")
		origin("bookmark", "delete", "feat")
		run("git", "fetch")

		bms := jj.ParseBookmarkListOutput(run(jj.BookmarkListAll()...), "origin")
		var feat *jj.Bookmark
		for i := range bms {
			if bms[i].Name == "feat" {
				feat = &bms[i]
			}
		}
		require.NotNil(t, feat, "feat missing from %+v", bms)
		assert.True(t, feat.Conflict)
		assert.Equal(t, []string{moved}, feat.AddedTargets)
		require.NotNil(t, feat.Local)
		require.Len(t, feat.Remotes, 1)
		assert.Equal(t, "origin", feat.Remotes[0].Remote)
	})

	// Deleted locally only: the same absent target, which must leave no local
	// entry, just the tracked remote.
	t.Run("DeletedLocal", func(t *testing.T) {
		originDir, origin := hostileJJ(t)
		origin("describe", "-m", "base")
		origin("bookmark", "create", "gone", "-r", "@")
		origin("new")

		dir := t.TempDir()
		jjIn(t, dir)("git", "clone", originDir, "a")
		run := jjIn(t, filepath.Join(dir, "a"))
		run("bookmark", "track", "gone@origin")
		run("bookmark", "delete", "gone")

		bms := jj.ParseBookmarkListOutput(run(jj.BookmarkListAll()...), "origin")
		require.Len(t, bms, 1)
		assert.Equal(t, "gone", bms[0].Name)
		assert.Nil(t, bms[0].Local)
		assert.False(t, bms[0].Conflict)
		require.Len(t, bms[0].Remotes, 1)
		assert.Equal(t, "origin", bms[0].Remotes[0].Remote)
	})
}

// An operation's workspace comes back as the name jj stores, whatever the name
// holds: jj renders it as a quoted, escaped symbol (`"my ws"@`), and undo's
// check compares it with this tab's own name (internal/api/undo.go).
func TestParsers_OpWorkspaceName(t *testing.T) {
	_, run := hostileJJ(t)
	for i, name := range []string{"plain", "my ws", `q"\`, "x|y@z", "tab\there", "nl\nname", "us\x1fname", "日本"} {
		ws := filepath.Join(t.TempDir(), "ws")
		run("workspace", "add", "--name", name, ws)
		require.NoError(t, os.WriteFile(filepath.Join(ws, "f.txt"), []byte{byte('a' + i)}, 0o644))
		jjIn(t, ws)("util", "snapshot")

		op, ok := jj.ParseOpInfo(run(jj.OpAt("")...))
		require.True(t, ok, name)
		assert.Equal(t, name, op.Workspace)
		assert.True(t, op.Snapshot, name)
		assert.Len(t, op.ID, 128, "a full id: what --at-op and undo's description take")
	}
}
