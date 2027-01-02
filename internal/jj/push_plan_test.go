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
	assert.Equal(t, []CommandArgs{
		{"git", "push", "--option", "ci.skip", "--bookmark", `exact:"feat"`, "--bookmark", `exact:"multi"`,
			"--bookmark", `exact:"q\"b"`, "--bookmark", `exact:"old"`, "--remote", "origin"},
		{"git", "push", "--option", "ci.skip", "--bookmark", `exact:"main"`, "--remote", `exact:"up|stream"`},
	}, pushes(p, "--all", "--remote", "origin", "--option", "ci.skip"))
	assert.Equal(t, []string{"multi", `"q\"b"`}, p.Parts()[0].added)
	assert.False(t, p.Parts()[1].Adds())

	p, err = ParsePushPlan(`Changes to push to origin:
  Move forward bookmark feat from 7268701c78fc to b4ab62cab05b
  Move sideways bookmark "from x to" from 7268701c78fc to b4ab62cab05b
  Add bookmark été/a.b to 99c333372a83
  Delete bookmark gone from 7268701c78fc
Dry-run requested, not pushing.
`)
	require.NoError(t, err)
	assert.Empty(t, p.Tags)
	assert.Equal(t, []CommandArgs{
		{"git", "push", "--bookmark", `exact:"feat"`, "--bookmark", `exact:"from x to"`,
			"--bookmark", `exact:"été/a.b"`, "--bookmark", `exact:"gone"`, "--remote", "origin"},
	}, pushes(p, "--deleted", "--remote=origin"))
	assert.Equal(t, []string{"été/a.b"}, p.Parts()[0].added)
}

func pushes(p PushPlan, flags ...string) []CommandArgs {
	var all []CommandArgs
	for _, part := range p.Parts() {
		all = append(all, part.Push(flags))
	}
	return all
}

// Tracked first is only what jj wouldn't create by name, and untracked again
// only what the remote still lacks.
func TestPushPart_Tracking(t *testing.T) {
	part := PushPart{remotePush{remote: "origin", bookmarks: []string{"moved", "fresh", "multi", `"q\"b"`, "already"}, added: []string{"fresh", "multi", `"q\"b"`, "already"}}}
	listed := `{"name":"already","remote":"origin","tracked":true,"present":false}
{"name":"already","remote":"up","tracked":true,"present":true}
{"name":"fresh","remote":"git","tracked":true,"present":true}
{"name":"fresh","remote":"up","tracked":false,"present":true}
{"name":"moved","remote":"up","tracked":true,"present":true}
{"name":"multi","remote":"up","tracked":true,"present":true}
{"name":"q\"b","remote":"up","tracked":true,"present":false}
Warning: No matching bookmarks for names: x
`
	need := part.NeedTracking(listed)
	assert.Equal(t, []string{"multi", `"q\"b"`}, need)
	assert.Equal(t, CommandArgs{"bookmark", "track", `exact:"multi"`, `exact:"q\"b"`, "--remote", `exact:"origin"`}, part.Track(need))
	assert.Equal(t, CommandArgs{"bookmark", "untrack", `exact:"multi"`, "--remote", `exact:"origin"`}, part.Untrack(need[:1]))

	got := `{"name":"already","remote":"origin","tracked":true,"present":false}
{"name":"multi","remote":"origin","tracked":true,"present":true}
{"name":"multi","remote":"up","tracked":true,"present":false}
{"name":"q\"b","remote":"origin","tracked":true,"present":false}
`
	assert.Equal(t, []string{`"q\"b"`}, part.StillMissing(need, got), "multi got there; already was tracked before")
}

func TestPushPlan_Only(t *testing.T) {
	part := PushPart{remotePush{remote: "origin", bookmarks: []string{"a", "b", "c", "d"}, added: []string{"a", "b"}}}
	now := PushPlan{remotes: []remotePush{
		{remote: "up", bookmarks: []string{"c"}},
		{remote: "origin", bookmarks: []string{"a", "b", "d", "later"}, added: []string{"a", "later"}},
	}}
	assert.Equal(t, PushPart{remotePush{remote: "origin", bookmarks: []string{"a", "b", "d"}, added: []string{"a"}}}, now.Only(part))
	assert.Zero(t, PushPlan{}.Only(part).Bookmarks())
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
		assert.Empty(t, p.Parts(), out)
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
		assert.ErrorContains(t, err, "can't read which bookmarks", name)
	}
}

func TestPushPlanParts_ManyBookmarks(t *testing.T) {
	var out strings.Builder
	out.WriteString("Changes to push to origin:\n")
	var want []string
	for i := range 1000 {
		name := fmt.Sprintf("team/some-longer-bookmark-name-%d", i)
		want = append(want, `exact:"`+name+`"`)
		fmt.Fprintf(&out, "  bookmark: %s [add to 7268701c78fc]\n", name)
	}
	out.WriteString("Dry-run requested, not pushing.\n")
	p, err := ParsePushPlan(out.String())
	require.NoError(t, err)
	var got []string
	parts := p.Parts()
	assert.Greater(t, len(parts), 1)
	for _, part := range parts {
		push := part.Push([]string{"--all"})
		for _, args := range []CommandArgs{push, part.Tracking(), part.Track(part.added)} {
			// Windows takes 32,767 characters; SSH mode's quoting at most triples these.
			assert.Less(t, len(strings.Join(args, " ")), 32767/3)
		}
		for i, a := range push {
			if a == "--bookmark" {
				got = append(got, push[i+1])
			}
		}
	}
	assert.Equal(t, want, got, "each once, in order")
}
