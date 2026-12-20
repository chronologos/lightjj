//go:build integration

package jj_test

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/chronologos/lightjj/internal/jj"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A tag or bookmark named like a revision's id must not stand in for that
// revision: jj resolves a bare symbol tag → bookmark → id, and a tag can come
// from someone else's remote. Every builder below gets the id of `target` while
// a tag and a bookmark with those very names point at `other`.
func TestBuilders_IdShadowedByTagAndBookmark(t *testing.T) {
	dir := t.TempDir()
	run := jjIn(t, dir)
	run("git", "init")
	write := func(content string) {
		require.NoError(t, os.WriteFile(dir+"/f", []byte(content), 0o644))
	}
	write("target\n")
	run("describe", "-m", "target")
	run("new", "root()", "-m", "other")
	write("other\n")
	run("new", "root()") // keep @ off both
	chg, cmt := idsOf(run, "description(substring:target)")
	_, otherCmt := idsOf(run, "description(substring:other)")

	// Short (12) and full ids, as tags and as bookmarks, all on `other`.
	fullChg := strings.TrimSpace(run("log", "--no-graph", "--ignore-working-copy", "-r", "description(substring:target)", "-T", "change_id"))
	fullCmt := strings.TrimSpace(run("log", "--no-graph", "--ignore-working-copy", "-r", "description(substring:target)", "-T", "commit_id"))
	run("tag", "set", "-r", otherCmt, chg, fullCmt)
	run("bookmark", "create", "-r", otherCmt, cmt, fullChg)
	// The premise: bare, every one of them names `other`.
	for _, id := range []string{chg, cmt, fullChg, fullCmt} {
		_, got := idsOf(run, id)
		require.Equal(t, otherCmt, got, "jj no longer lets %s shadow the id — revisit PinRevision", id)
	}

	runArgs := func(args jj.CommandArgs) string { return run(args...) }
	for _, id := range []string{chg, cmt, fullChg, fullCmt} {
		got, ok := jj.ParseIdentity(runArgs(jj.SnapshotIdentity(id)))
		require.True(t, ok, id)
		assert.Equal(t, cmt, got.CommitId, "SnapshotIdentity(%s)", id)
		assert.Equal(t, "target\n", runArgs(jj.FileShow(id, "f", false)), "FileShow(%s)", id)
		assert.Equal(t, "target\n", runArgs(jj.GetDescription(id)), "GetDescription(%s)", id)
		diff := runArgs(jj.Diff(id, "", "never"))
		assert.Contains(t, diff, "target", "Diff(%s)", id)
		assert.NotContains(t, diff, "other", "Diff(%s)", id)
	}

	// Mutations act on target, and leave other alone.
	args, stdin := jj.SetDescription(chg, "renamed")
	out, err := jjRaw(dir, stdin, args...)
	require.NoError(t, err, out)
	assert.Equal(t, "renamed\n", runArgs(jj.GetDescription(chg)))
	assert.Equal(t, "other\n", runArgs(jj.GetDescription(otherCmt)))

	runArgs(jj.Abandon(jj.FromIDs([]string{chg}), false))
	assert.Empty(t, strings.TrimSpace(run("log", "--no-graph", "--ignore-working-copy", "-r", "description(substring:renamed)", "-T", "commit_id")))
	assert.Equal(t, "other\n", runArgs(jj.GetDescription(otherCmt)), "abandon must not touch the tagged commit")
}

// A change id names one revision, as a bare id did: once the change has become
// divergent, a mutation fails instead of acting on every copy.
func TestBuilders_PinnedChangeIdRefusesDivergent(t *testing.T) {
	dir := t.TempDir()
	run := jjIn(t, dir)
	run("git", "init")
	run("describe", "-m", "x")
	chg, _ := idsOf(run, "@")
	run("--at-op", "@", "describe", "-m", "x1")
	run("--at-op", "@-", "describe", "-m", "x2")
	require.Equal(t, 2, strings.Count(run("log", "--no-graph", "--ignore-working-copy", "-r", "divergent()", "-T", `"c\n"`), "c"))

	out, err := jjRaw(dir, "", jj.Abandon(jj.FromIDs([]string{chg}), false)...)
	assert.Error(t, err, out)
	assert.True(t, jj.NotOneRevision(out), "the server maps this to revision_changed; jj's text changed: %s", out)
	assert.Equal(t, 2, strings.Count(run("log", "--no-graph", "--ignore-working-copy", "-r", "divergent()", "-T", `"c\n"`), "c"), "both copies must survive")

	// A change with no visible commit (abandoned since the client read it).
	run("new", "root()", "-m", "gone")
	gone, _ := idsOf(run, "@")
	run("abandon", "@")
	out, err = jjRaw(dir, "", jj.Abandon(jj.FromIDs([]string{gone}), false)...)
	assert.Error(t, err, out)
	assert.True(t, jj.NotOneRevision(out), "the server maps this to revision_changed; jj's text changed: %s", out)
}

// jjRaw runs jj in dir and returns its combined output and error, for the
// commands that take stdin or are expected to fail.
func jjRaw(dir, stdin string, args ...string) (string, error) {
	cmd := exec.Command("jj", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "JJ_CONFIG=", "NO_COLOR=1", "JJ_USER=Test", "JJ_EMAIL=test@test")
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	return string(out), err
}
