package jj

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPushNamesBookmarks(t *testing.T) {
	for _, flags := range [][]string{
		{"--bookmark", "main", "--remote", "origin"}, {"--bookmark=main"}, {"--remote", "origin", "--change", "abc"}, {"--change=abc"},
	} {
		assert.True(t, PushNamesBookmarks(flags), "%q", flags)
	}
	for _, flags := range [][]string{
		nil, {}, {"--remote", "origin"}, {"--all"}, {"--tracked", "--remote=origin"}, {"--deleted"}, {"--option", "x"},
	} {
		assert.False(t, PushNamesBookmarks(flags), "%q", flags)
	}
}

func TestGitPushPlan(t *testing.T) {
	assert.Equal(t, CommandArgs{"git", "push", "--all", "--remote", "origin", "--dry-run", "--color", "never", "--config", "ui.quiet=false"},
		GitPushPlan("--all", "--dry-run", "--remote", "origin"), "jj refuses --dry-run twice")
}

// The two wordings, as jj printed them.
func TestParsePushPlan(t *testing.T) {
	const newer = `Warning: Refusing to push deleted bookmark gone
Hint: Push deleted bookmarks with --deleted or forget the bookmark to suppress this warning.
Warning: Won't push bookmark wip: commit 133a688f4270 has no description
  lmvolzup 133a688f wip | (no description set)
Warning: Refusing to push deleted tag deleted
Hint: Push deleted tags with --deleted.
Warning: Won't push tag new: commit 005df18786dd has no description
  llywqrxk 005df187 (empty) (no description set)
Changes to push to origin:
  bookmark: feat [move forward from 7268701c78fc to a0b1672b093a]
  bookmark: multi [add to 7268701c78fc]
  bookmark: "q\"b" [add to 7815d5c4cda0]
  bookmark: old [delete from 7268701c78fc]
  tag: fromupstream [add to 7268701c78fc]
  tag: "v 1" [move sideways from 7268701c78fc to 7815d5c4cda0]
Changes to push to "up|stream":
  tag: fromupstream [add to 7268701c78fc]
  bookmark: main [move backward from 7268701c78fc to 7815d5c4cda0]
Dry-run requested, not pushing.
`
	p, err := ParsePushPlan(newer)
	require.NoError(t, err)
	assert.Equal(t, []string{`fromupstream`, `"v 1"`}, p.Tags)
	assert.Equal(t, strings.Split(newer, "\n")[:4], p.Notes, "nothing about tags")
	assert.NotContains(t, strings.Join(p.Changes, "\n"), "tag")
	assert.Equal(t, []PushStep{
		{CommandArgs{"bookmark", "track", `exact:"multi"`, `exact:"q\"b"`, "--remote", `exact:"origin"`}, true},
		{CommandArgs{"git", "push", "--option", "ci.skip", "--bookmark", `exact:"feat"`, "--bookmark", `exact:"multi"`,
			"--bookmark", `exact:"q\"b"`, "--bookmark", `exact:"old"`, "--remote", "origin"}, false},
		{CommandArgs{"git", "push", "--option", "ci.skip", "--bookmark", `exact:"main"`, "--remote", `exact:"up|stream"`}, false},
	}, p.Commands([]string{"--all", "--remote", "origin", "--option", "ci.skip"}))

	p, err = ParsePushPlan(`Changes to push to origin:
  Move forward bookmark feat from 7268701c78fc to b4ab62cab05b
  Move sideways bookmark "from x to" from 7268701c78fc to b4ab62cab05b
  Add bookmark été/a.b to 99c333372a83
  Delete bookmark gone from 7268701c78fc
Dry-run requested, not pushing.
`)
	require.NoError(t, err)
	assert.Empty(t, p.Tags)
	assert.Equal(t, []PushStep{
		{CommandArgs{"bookmark", "track", `exact:"été/a.b"`, "--remote", `exact:"origin"`}, true},
		{CommandArgs{"git", "push", "--bookmark", `exact:"feat"`, "--bookmark", `exact:"from x to"`,
			"--bookmark", `exact:"été/a.b"`, "--bookmark", `exact:"gone"`, "--remote", "origin"}, false},
	}, p.Commands([]string{"--deleted", "--remote=origin"}))
}

func TestParsePushPlan_NothingToPush(t *testing.T) {
	for _, out := range []string{
		"Nothing changed.\n",                // jj 0.40 to 0.45
		"Dry-run requested, not pushing.\n", // later
		"Warning: No bookmarks/tags found in the default push revset: remote_bookmarks(remote=origin)..@\nNothing changed.\n",
		"Done importing changes from the underlying Git repo.\nWarning: Won't push bookmark wip: commit 133a is private\n  lmvo 133a wip\nDry-run requested, not pushing.\n",
		"Changes to push to origin:\n  tag: v1 [delete from 9d4e6ecaabd0]\nDry-run requested, not pushing.\n",
	} {
		p, err := ParsePushPlan(out)
		require.NoError(t, err, out)
		assert.Empty(t, p.Commands([]string{"--all"}), out)
	}
}

// Text it doesn't know is never skipped: nothing is pushed then.
func TestParsePushPlan_RefusesWhatItCannotRead(t *testing.T) {
	const head, end = "Changes to push to origin:\n", "Dry-run requested, not pushing.\n"
	for name, out := range map[string]string{
		"nothing":            "",
		"no end":             head + "  bookmark: main [add to 7268701c78fc]\n",
		"another kind":       head + "  note: x [add to 7268701c78fc]\n" + end,
		"another action":     head + "  bookmark: main [rename from 7268701c78fc to 7268701c78fc]\n" + end,
		"another wording":    head + "  main: 7268701c78fc -> 99c333372a83\n" + end,
		"another header":     "To be pushed to origin:\n  bookmark: main [add to 7268701c78fc]\n" + end,
		"another, no colon":  "Hint: x\nWarning: y\nPushing\n  bookmark: main [add to 7268701c78fc]\n" + end,
		"more after the end": head + "  bookmark: main [add to 7268701c78fc]\n" + end + "Changes: 1\n",
		"a remote twice":     head + "  bookmark: a [add to 7268701c78fc]\n" + head + "  bookmark: b [add to 7268701c78fc]\n" + end,
		"a line among them":  head + "Warning: what is this\n  bookmark: main [add to 7268701c78fc]\n" + end,
	} {
		_, err := ParsePushPlan(out)
		assert.ErrorContains(t, err, "Nothing was pushed", name)
	}
}

func TestPushPlanCommands_ManyBookmarks(t *testing.T) {
	var out strings.Builder
	out.WriteString("Changes to push to origin:\n")
	var want []string
	for i := range 1000 {
		name := fmt.Sprintf("team/some-longer-bookmark-name-%d", i)
		want = append(want, `exact:"`+name+`"`)
		fmt.Fprintf(&out, "  bookmark: %s [delete from 7268701c78fc]\n", name)
	}
	out.WriteString("Dry-run requested, not pushing.\n")
	p, err := ParsePushPlan(out.String())
	require.NoError(t, err)
	var got []string
	steps := p.Commands([]string{"--deleted"})
	assert.Greater(t, len(steps), 1)
	for _, s := range steps {
		// Windows takes 32,767 characters; SSH mode's quoting at most triples these.
		assert.Less(t, len(strings.Join(s.Args, " ")), 32767/3)
		for i, a := range s.Args {
			if a == "--bookmark" {
				got = append(got, s.Args[i+1])
			}
		}
	}
	assert.Equal(t, want, got, "each once, in order")
}
