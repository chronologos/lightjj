package jj

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// bml builds BookmarkList output from rows written as the template's 14
// fields in order, \x1F-separated for brevity: name, remote ("." = local),
// tracked, conflict, commitId, addedTargets (comma-joined), ahead, behind,
// synced, description, authorName, authorEmail, committerTs (epoch seconds),
// mine. Missing trailing fields are empty. Each row becomes the JSON record
// the template emits.
func bml(lines ...string) string {
	var out []string
	for _, l := range lines {
		f := strings.Split(l, "\x1f")
		for len(f) < 14 {
			f = append(f, "")
		}
		rec := bookmarkRecord{
			Name: f[0], Tracked: f[2] == "true", Conflict: f[3] == "true", CommitId: f[4],
			AddedTargets: []string{}, Synced: f[8] == "true", Description: f[9],
			AuthorName: f[10], AuthorEmail: f[11], Mine: f[13] == "true",
		}
		if f[1] != "." {
			rec.Remote = &f[1]
		}
		if f[5] != "" {
			rec.AddedTargets = strings.Split(f[5], ",")
		}
		rec.Ahead, _ = strconv.Atoi(f[6])
		rec.Behind, _ = strconv.Atoi(f[7])
		rec.CommitTs, _ = strconv.ParseInt(f[12], 10, 64)
		b, err := json.Marshal(rec)
		if err != nil {
			panic(err)
		}
		out = append(out, string(b))
	}
	return strings.Join(out, "\n") + "\n"
}

func TestParseBookmarkListOutput(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  []Bookmark
	}{
		{
			name:  "empty",
			input: "",
			want:  []Bookmark{},
		},
		{
			name:  "single local",
			input: bml("feat-1\x1f.\x1ffalse\x1ffalse\x1f9\x1f9\x1f0\x1f0\x1ftrue"),
			want: []Bookmark{
				{
					Name:         "feat-1",
					Local:        &BookmarkRemote{Remote: ".", CommitId: "9"},
					AddedTargets: []string{"9"},
					Synced:       true,
					CommitId:     "9",
				},
			},
		},
		{
			name: "local + tracked remote",
			input: bml(
				"feature\x1f.\x1ffalse\x1ffalse\x1fb\x1fb\x1f0\x1f0\x1ftrue",
				"feature\x1forigin\x1ftrue\x1ffalse\x1fb\x1fb\x1f0\x1f0\x1ftrue",
			),
			want: []Bookmark{
				{
					Name:         "feature",
					Local:        &BookmarkRemote{Remote: ".", CommitId: "b"},
					Remotes:      []BookmarkRemote{{Remote: "origin", CommitId: "b", Tracked: true}},
					AddedTargets: []string{"b"},
					Synced:       true,
					CommitId:     "b",
				},
			},
		},
		{
			name: "git remote filtered out",
			input: bml(
				"test--bm\x1f.\x1ffalse\x1ffalse\x1f7\x1f7\x1f0\x1f0\x1ffalse",
				"test--bm\x1fgit\x1ftrue\x1ffalse\x1f7\x1f7\x1f0\x1f0\x1ftrue",
				"test--bm\x1forigin\x1ftrue\x1ffalse\x1f6\x1f6\x1f0\x1f0\x1ffalse",
			),
			want: []Bookmark{
				{
					Name:         "test--bm",
					Local:        &BookmarkRemote{Remote: ".", CommitId: "7"},
					Remotes:      []BookmarkRemote{{Remote: "origin", CommitId: "6", Tracked: true}},
					AddedTargets: []string{"7"},
					CommitId:     "7",
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ParseBookmarkListOutput(tt.input, "origin"))
		})
	}
}

func TestParseBookmarkListOutput_DeletedLocal(t *testing.T) {
	// Deleted local, origin still has it → jj emits a "." line with empty
	// commitId AND empty added_targets. Parser must skip — bookmark is
	// remote-only now (tracked: delete-staged). Local must be nil so
	// classifyBookmark reports {kind: remote-only, tracked: true}.
	input := bml(
		"feat\x1f.\x1ffalse\x1ffalse\x1f\x1f\x1f0\x1f0\x1ffalse",
		"feat\x1forigin\x1ftrue\x1ffalse\x1f5acb918b\x1f5acb918b\x1f2\x1f0\x1ffalse",
	)
	bms := ParseBookmarkListOutput(input, "origin")
	assert.Len(t, bms, 1)
	assert.Nil(t, bms[0].Local, "deleted-local must not populate Local")
	assert.Equal(t, "5acb918b", bms[0].CommitId)
	assert.Len(t, bms[0].Remotes, 1)
	assert.True(t, bms[0].Remotes[0].Tracked)
	assert.Equal(t, 2, bms[0].Remotes[0].Ahead)
}

// Same, but no remote is the default one: the jump target is the first
// remote's commit, in jj's (alphabetical) order. It was "", set by the skipped
// local line. A later non-default remote doesn't replace it.
func TestParseBookmarkListOutput_DeletedLocalNonDefaultRemote(t *testing.T) {
	input := bml(
		"feat\x1f.\x1ffalse\x1ffalse\x1f\x1f\x1f0\x1f0\x1ffalse",
		"feat\x1forigin\x1ftrue\x1ffalse\x1f5acb918b\x1f5acb918b\x1f2\x1f0\x1ffalse",
		"feat\x1fzzz\x1ffalse\x1ffalse\x1f9b24d090\x1f9b24d090\x1f0\x1f0\x1ffalse",
	)
	bms := ParseBookmarkListOutput(input, "upstream")
	require.Len(t, bms, 1)
	assert.Nil(t, bms[0].Local)
	assert.Equal(t, "5acb918b", bms[0].CommitId)
	require.Len(t, bms[0].Remotes, 2)
	assert.Equal(t, "origin", bms[0].Remotes[0].Remote)
	assert.Equal(t, "zzz", bms[0].Remotes[1].Remote)
}

func TestParseBookmarkListOutput_Conflict(t *testing.T) {
	// Conflicted local: commitId empty (template if-guard), added_targets has
	// multiple sides. @git filtered out.
	input := bml(
		"t2\x1f.\x1ffalse\x1ftrue\x1f\x1fa3f4719d,9b24d090\x1f0\x1f0\x1ffalse",
		"t2\x1fgit\x1ftrue\x1ffalse\x1fa3f4719d\x1fa3f4719d\x1f0\x1f1\x1ffalse",
	)
	bms := ParseBookmarkListOutput(input, "origin")
	assert.Len(t, bms, 1)
	bm := bms[0]
	assert.True(t, bm.Conflict)
	assert.Empty(t, bm.CommitId)
	assert.Equal(t, []string{"a3f4719d", "9b24d090"}, bm.AddedTargets)
	assert.NotNil(t, bm.Local)
	assert.False(t, bm.Synced)
	assert.Empty(t, bm.Remotes) // @git filtered
}

func TestParseBookmarkListOutput_AheadBehind(t *testing.T) {
	// Local ahead of remote: remote.behind > 0 (we have unpushed commits).
	// Remote ahead of local: remote.ahead > 0 (we need to fetch/rebase).
	input := bml(
		"feat\x1f.\x1ffalse\x1ffalse\x1fabc\x1fabc\x1f0\x1f0\x1ffalse",
		"feat\x1forigin\x1ftrue\x1ffalse\x1fdef\x1fdef\x1f3\x1f1\x1ffalse",
	)
	bms := ParseBookmarkListOutput(input, "origin")
	assert.Len(t, bms, 1)
	r := bms[0].Remotes[0]
	assert.Equal(t, 3, r.Ahead)
	assert.Equal(t, 1, r.Behind)
	assert.False(t, bms[0].Synced)
}

func TestParseBookmarkListOutput_AuthorAndTimestamp(t *testing.T) {
	// Full 14-field rows: author name/email + epoch-seconds committer ts + mine
	// flow onto both the local ref and each remote ref. The local tip is mine
	// (true), the remote tip is someone else's (false).
	input := bml("feat\x1f.\x1ffalse\x1ffalse\x1fabc\x1fabc\x1f0\x1f0\x1ffalse\x1fAdd feature\x1fAda Lovelace\x1fada@example.com\x1f1780326757\x1ftrue",
		"feat\x1forigin\x1ftrue\x1ffalse\x1fdef\x1fdef\x1f0\x1f1\x1ffalse\x1fAdd feature\x1fGrace Hopper\x1fgrace@example.com\x1f1780000000\x1ffalse")
	bms := ParseBookmarkListOutput(input, "origin")
	assert.Len(t, bms, 1)

	require.NotNil(t, bms[0].Local)
	assert.Equal(t, "Ada Lovelace", bms[0].Local.AuthorName)
	assert.Equal(t, "ada@example.com", bms[0].Local.AuthorEmail)
	assert.Equal(t, int64(1780326757), bms[0].Local.CommitTs)
	assert.True(t, bms[0].Local.Mine)

	require.Len(t, bms[0].Remotes, 1)
	assert.Equal(t, "Grace Hopper", bms[0].Remotes[0].AuthorName)
	assert.Equal(t, int64(1780000000), bms[0].Remotes[0].CommitTs)
	assert.False(t, bms[0].Remotes[0].Mine)
}

func TestParseBookmarkListOutput_EmptyTimestampIsZero(t *testing.T) {
	// No target timestamp (the template emits 0) and no author.
	bms := ParseBookmarkListOutput(bml("solo\x1f.\x1ffalse\x1ffalse\x1fabc\x1fabc\x1f0\x1f0\x1ftrue"), "origin")
	assert.Len(t, bms, 1)
	require.NotNil(t, bms[0].Local)
	assert.Equal(t, int64(0), bms[0].Local.CommitTs)
	assert.Empty(t, bms[0].Local.AuthorName)
}

func TestParseBookmarkListOutput_RemoteOnly(t *testing.T) {
	// Untracked remote bookmark — no local line, Local nil, CommitId from
	// the first line encountered (remote's).
	input := bml("alpha\x1forigin\x1ffalse\x1ffalse\x1f2\x1f2\x1f0\x1f0\x1ffalse")
	bms := ParseBookmarkListOutput(input, "origin")
	assert.Len(t, bms, 1)
	assert.Nil(t, bms[0].Local)
	assert.Equal(t, "2", bms[0].CommitId)
	assert.Len(t, bms[0].Remotes, 1)
	assert.False(t, bms[0].Remotes[0].Tracked)
}

func TestParseBookmarkListOutput_RemoteOnlyMultiRemote_PrefersDefault(t *testing.T) {
	// jj may emit non-default remote first. CommitId should be overridden
	// to defaultRemote's commit so jump-to-revision targets the right one.
	input := bml(
		"feat\x1fupstream\x1ffalse\x1ffalse\x1fupstreamcid\x1fupstreamcid\x1f0\x1f0\x1ffalse",
		"feat\x1forigin\x1ffalse\x1ffalse\x1forigincid\x1forigincid\x1f0\x1f0\x1ffalse",
	)
	bms := ParseBookmarkListOutput(input, "origin")
	assert.Len(t, bms, 1)
	assert.Nil(t, bms[0].Local)
	assert.Equal(t, "origincid", bms[0].CommitId)
	assert.Equal(t, "origin", bms[0].Remotes[0].Remote)
}

func TestParseBookmarkListOutput_MultipleRemotes(t *testing.T) {
	// defaultRemote sorted to front regardless of input order
	input := bml(
		"main\x1f.\x1ffalse\x1ffalse\x1fabc\x1fabc\x1f0\x1f0\x1ftrue",
		"main\x1fupstream\x1ftrue\x1ffalse\x1fdef\x1fdef\x1f0\x1f0\x1ftrue",
		"main\x1forigin\x1ftrue\x1ffalse\x1fghi\x1fghi\x1f0\x1f0\x1ftrue",
	)
	bms := ParseBookmarkListOutput(input, "origin")
	assert.Len(t, bms, 1)
	assert.Len(t, bms[0].Remotes, 2)
	assert.Equal(t, "origin", bms[0].Remotes[0].Remote)
	assert.Equal(t, "upstream", bms[0].Remotes[1].Remote)

	bms = ParseBookmarkListOutput(input, "upstream")
	assert.Equal(t, "upstream", bms[0].Remotes[0].Remote)
	assert.Equal(t, "origin", bms[0].Remotes[1].Remote)
}

func TestParseBookmarkListOutput_NonLocal(t *testing.T) {
	input := bml(
		"alpha\x1forigin\x1ffalse\x1ffalse\x1f2\x1f2\x1f0\x1f0\x1ffalse",
		"main\x1f.\x1ffalse\x1ffalse\x1fb\x1fb\x1f0\x1f0\x1ftrue",
		"main\x1fgit\x1ftrue\x1ffalse\x1fb\x1fb\x1f0\x1f0\x1ftrue",
		"main\x1forigin\x1ftrue\x1ffalse\x1fb\x1fb\x1f0\x1f0\x1ftrue",
		"zeta\x1forigin\x1ffalse\x1ffalse\x1fc\x1fc\x1f0\x1f0\x1ffalse",
	)
	bookmarks := ParseBookmarkListOutput(input, "origin")
	assert.Len(t, bookmarks, 3)

	alpha := bookmarks[slices.IndexFunc(bookmarks, func(b Bookmark) bool { return b.Name == "alpha" })]
	assert.Nil(t, alpha.Local)
	assert.Len(t, alpha.Remotes, 1)

	main := bookmarks[slices.IndexFunc(bookmarks, func(b Bookmark) bool { return b.Name == "main" })]
	assert.NotNil(t, main.Local)
	assert.Len(t, main.Remotes, 1) // git filtered
}

func TestParseRemoteListOutput(t *testing.T) {
	tests := []struct {
		name          string
		output        string
		defaultRemote string
		want          []string
	}{
		{"single", "origin https://example.com/r.git\n", "origin", []string{"origin"}},
		{"multi, default to front", "upstream https://u.git\norigin https://o.git\n", "origin", []string{"origin", "upstream"}},
		{"empty", "", "origin", []string{}},
		{"extra spaces", "  origin   https://o.git  \n  upstream   https://u.git  \n", "origin", []string{"origin", "upstream"}},
		{"non-origin default", "origin https://o.git\nupstream https://u.git\n", "upstream", []string{"upstream", "origin"}},
		// git remote -v emits (fetch) and (push) lines per remote — dedup.
		{"git remote -v dedup", "origin\tgit@h:a/b (fetch)\norigin\tgit@h:a/b (push)\nup\tu (fetch)\nup\tu (push)\n", "origin", []string{"origin", "up"}},
		// jj 0.48 quotes a name that isn't a plain symbol; 0.40 prints it raw.
		// Either way the result is the name jj takes back.
		{"jj 0.48 quoted names", "\"a|b\" u1\n\"x\\\"y\" u2\n\"ünï\" u3\norigin u4\n", "origin", []string{"origin", "a|b", `x"y`, "ünï"}},
		{"jj 0.40 raw names", "a|b u1\nx\"y u2\nünï u3\n", "origin", []string{"a|b", `x"y`, "ünï"}},
		{"quoted default remote", "o u1\n\"a@b\" u2\n", "a@b", []string{"a@b", "o"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ParseRemoteListOutput(tt.output, tt.defaultRemote))
		})
	}
}

func TestParseRemoteURLs(t *testing.T) {
	tests := []struct {
		name   string
		output string
		want   map[string]string
	}{
		{"single", "origin https://github.com/x/y.git\n", map[string]string{"origin": "https://github.com/x/y.git"}},
		{"multi", "origin https://o.git\nupstream git@github.com:a/b.git\n",
			map[string]string{"origin": "https://o.git", "upstream": "git@github.com:a/b.git"}},
		{"extra whitespace", "  origin   https://o.git  \n\n  upstream  git@u:/p  \n",
			map[string]string{"origin": "https://o.git", "upstream": "git@u:/p"}},
		// git remote -v: tab separator, "(fetch)"/"(push)" suffix. Fields()
		// ignores field[2]. First-write-wins → fetch URL (emitted first).
		{"git remote -v format", "origin\tgit@github.com:a/b.git (fetch)\norigin\tgit@github.com:a/b.git (push)\n",
			map[string]string{"origin": "git@github.com:a/b.git"}},
		// git remote set-url --push can set a distinct push URL. PR badges need
		// the fetch URL (that's where PRs live).
		{"distinct push URL → fetch wins", "origin\tgit@github.com:a/b.git (fetch)\norigin\tgit@internal:mirror (push)\n",
			map[string]string{"origin": "git@github.com:a/b.git"}},
		{"empty", "", map[string]string{}},
		{"jj 0.48 quoted name", "\"a@b\" https://github.com/x/y.git\n", map[string]string{"a@b": "https://github.com/x/y.git"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, ParseRemoteURLs(tt.output))
		})
	}
}
