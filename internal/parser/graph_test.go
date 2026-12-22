package parser

import (
	"encoding/json"
	"testing"

	"github.com/chronologos/lightjj/internal/jj"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// node renders one node line as LogGraph emits it: gutter, marker, record.
// Unset ids are derived from the shortest prefixes so fixtures stay short.
func node(gutter string, r logRecord) string {
	if r.ChangeId == "" {
		r.ChangeId = r.ChangeShortest + "xxxxxxx"
	}
	if r.CommitId == "" {
		r.CommitId = r.CommitShortest + "0000000"
	}
	b, err := json.Marshal(r)
	if err != nil {
		panic(err)
	}
	return gutter + jj.JJUIPrefix + string(b) + "\n"
}

func TestParseGraphLog_LinearHistory(t *testing.T) {
	output := node("@  ", logRecord{ChangeShortest: "o", CommitShortest: "20", ChangeId: "oysoxutx", CommitId: "20eb6a12", CurrentWorkingCopy: true,
		Description: "my commit", ParentIds: []string{"f766300c"},
		LocalBookmarks:  []localRecord{{Name: "main", Synced: true}},
		RemoteBookmarks: []RemoteRef{{Name: "main", Remote: "origin"}}}) +
		node("○  ", logRecord{ChangeShortest: "r", CommitShortest: "f", ChangeId: "rrrtptvx", CommitId: "f766300c", Description: "ui v1", ParentIds: []string{"b6a3ed01"}}) +
		node("○  ", logRecord{ChangeShortest: "m", CommitShortest: "b", ChangeId: "mwoxvszn", CommitId: "b6a3ed01", Description: "port jjui golang code", ParentIds: []string{"00000000"}}) +
		node("◆  ", logRecord{ChangeShortest: "z", CommitShortest: "0", ChangeId: "zzzzzzzz", CommitId: "00000000", Immutable: true, ParentIds: []string{}})

	rows := ParseGraphLog(output)
	require.Len(t, rows, 4)

	assert.Equal(t, "oysoxutx", rows[0].Commit.ChangeId)
	assert.Equal(t, "20eb6a12", rows[0].Commit.CommitId)
	assert.Equal(t, 1, rows[0].Commit.ChangePrefix) // "o" = 1 char
	assert.Equal(t, 2, rows[0].Commit.CommitPrefix) // "20" = 2 chars
	assert.True(t, rows[0].Commit.IsWorkingCopy)
	assert.Equal(t, "my commit", rows[0].Description)
	assert.Equal(t, []LocalRef{{Name: "main"}}, rows[0].Bookmarks)
	assert.Equal(t, []RemoteRef{{Name: "main", Remote: "origin"}}, rows[0].RemoteBookmarks)
	assert.Equal(t, []string{"f766300c"}, rows[0].Commit.ParentIds)
	assert.Nil(t, rows[3].Commit.ParentIds) // root has no parents; omitempty on the wire

	assert.Equal(t, "rrrtptvx", rows[1].Commit.ChangeId)
	assert.Equal(t, 1, rows[1].Commit.ChangePrefix)
	assert.False(t, rows[1].Commit.IsWorkingCopy)
	assert.Equal(t, "ui v1", rows[1].Description)

	assert.Equal(t, "zzzzzzzz", rows[3].Commit.ChangeId)
	assert.False(t, rows[3].Commit.IsWorkingCopy)
	assert.True(t, rows[3].Commit.Immutable)
}

func TestParseGraphLog_MineAndAuthor(t *testing.T) {
	output := node("@  ", logRecord{ChangeShortest: "o", CommitShortest: "20", Mine: true, AuthorEmail: "me@x.com", Timestamp: "2026-01-01 10:00:00.000 +00:00", Description: "mine"}) +
		node("○  ", logRecord{ChangeShortest: "r", CommitShortest: "f", AuthorEmail: "bot@x.com", Description: "atlantis commit"}) +
		// Root commit: empty email.
		node("◆  ", logRecord{ChangeShortest: "z", CommitShortest: "0", Empty: true})

	rows := ParseGraphLog(output)
	require.Len(t, rows, 3)

	assert.True(t, rows[0].Commit.Mine)
	assert.Equal(t, "me@x.com", rows[0].Commit.AuthorEmail)
	assert.Equal(t, "2026-01-01 10:00:00.000 +00:00", rows[0].Commit.Timestamp)

	assert.False(t, rows[1].Commit.Mine)
	assert.Equal(t, "bot@x.com", rows[1].Commit.AuthorEmail)

	assert.False(t, rows[2].Commit.Mine)
	assert.Equal(t, "", rows[2].Commit.AuthorEmail)
	assert.True(t, rows[2].Commit.Empty)
}

func TestParseGraphLog_WithBranches(t *testing.T) {
	output := node("@  ", logRecord{ChangeShortest: "o", CommitShortest: "20", ChangeId: "oysoxutx", CurrentWorkingCopy: true}) +
		"│\n" +
		node("│ ○  ", logRecord{ChangeShortest: "q", CommitShortest: "5", ChangeId: "qlpymtvq"}) +
		"├─╯\n" +
		node("○  ", logRecord{ChangeShortest: "r", CommitShortest: "f", ChangeId: "rrrtptvx", Description: "ui v1"}) +
		node("○  ", logRecord{ChangeShortest: "m", CommitShortest: "b", ChangeId: "mwoxvszn", Description: "port jjui golang code"}) +
		node("◆  ", logRecord{ChangeShortest: "z", CommitShortest: "0", ChangeId: "zzzzzzzz"})

	rows := ParseGraphLog(output)
	require.Len(t, rows, 5)

	assert.Equal(t, "oysoxutx", rows[0].Commit.ChangeId)
	assert.True(t, rows[0].Commit.IsWorkingCopy)
	assert.Len(t, rows[0].GraphLines, 2)

	assert.Equal(t, "qlpymtvq", rows[1].Commit.ChangeId)
	assert.False(t, rows[1].Commit.IsWorkingCopy)
	assert.Len(t, rows[1].GraphLines, 2)
	assert.Equal(t, "│ ○  ", rows[1].GraphLines[0].Gutter)
	assert.True(t, rows[1].GraphLines[0].IsNode)
	assert.Equal(t, GraphLine{Gutter: "├─╯"}, rows[1].GraphLines[1])

	assert.Equal(t, "rrrtptvx", rows[2].Commit.ChangeId)
	assert.Equal(t, "ui v1", rows[2].Description)
}

func TestParseGraphLog_MergeCommit(t *testing.T) {
	output := node("@    ", logRecord{ChangeShortest: "x", CommitShortest: "2b", ChangeId: "xsrvltkl", CurrentWorkingCopy: true, ParentIds: []string{"20eb6a12", "50dbf764"}}) +
		"├─╮\n" +
		node("│ ○  ", logRecord{ChangeShortest: "q", CommitShortest: "5", ChangeId: "qlpymtvq"}) +
		"│ │\n" +
		node("○ │  ", logRecord{ChangeShortest: "o", CommitShortest: "20", ChangeId: "oysoxutx"}) +
		"├─╯\n" +
		node("○  ", logRecord{ChangeShortest: "r", CommitShortest: "f", ChangeId: "rrrtptvx", Description: "ui v1"})

	rows := ParseGraphLog(output)
	require.Len(t, rows, 4)

	assert.Equal(t, "xsrvltkl", rows[0].Commit.ChangeId)
	assert.True(t, rows[0].Commit.IsWorkingCopy)
	assert.Equal(t, []string{"20eb6a12", "50dbf764"}, rows[0].Commit.ParentIds)
	assert.Len(t, rows[0].GraphLines, 2)

	assert.Equal(t, "qlpymtvq", rows[1].Commit.ChangeId)
	assert.Len(t, rows[1].GraphLines, 2)

	assert.Equal(t, "oysoxutx", rows[2].Commit.ChangeId)
	assert.Len(t, rows[2].GraphLines, 2)
}

func TestParseGraphLog_PrefixLength(t *testing.T) {
	rows := ParseGraphLog(node("@  ", logRecord{ChangeShortest: "xy", CommitShortest: "abc", ChangeId: "xyzwvuts", CommitId: "abcdef12"}))
	require.Len(t, rows, 1)

	assert.Equal(t, "xyzwvuts", rows[0].Commit.ChangeId)
	assert.Equal(t, 2, rows[0].Commit.ChangePrefix) // "xy" = 2
	assert.Equal(t, 3, rows[0].Commit.CommitPrefix) // "abc" = 3
}

func TestParseGraphLog_NodeGlyphs(t *testing.T) {
	for _, glyph := range []string{"@", "○", "◆", "×", "◌"} {
		rows := ParseGraphLog(node(glyph+"  ", logRecord{ChangeShortest: "k", CommitShortest: "9"}))
		require.Len(t, rows, 1, glyph)
		assert.True(t, rows[0].GraphLines[0].IsNode, glyph)
	}
}

func TestParseGraphLog_BookmarksMultiple(t *testing.T) {
	rows := ParseGraphLog(node("@  ", logRecord{ChangeShortest: "o", CommitShortest: "20",
		LocalBookmarks: []localRecord{{Name: "main", Synced: true}, {Name: "develop", Synced: true}}}))
	require.Len(t, rows, 1)
	assert.Equal(t, []LocalRef{{Name: "main"}, {Name: "develop"}}, rows[0].Bookmarks)
}

func TestParseGraphLog_RemoteBookmarks(t *testing.T) {
	// The @git colocation remote is dropped. Names are bare (json() of a
	// RefSymbol), `@` included.
	rows := ParseGraphLog(node("○  ", logRecord{ChangeShortest: "m", CommitShortest: "1e",
		RemoteBookmarks: []RemoteRef{
			{Name: "mac-scroll-bug", Remote: "upstream"},
			{Name: "main", Remote: "git"},
			{Name: "release@v2", Remote: "origin"},
		}}))
	require.Len(t, rows, 1)
	assert.Nil(t, rows[0].Bookmarks)
	assert.Equal(t, []RemoteRef{
		{Name: "mac-scroll-bug", Remote: "upstream"},
		{Name: "release@v2", Remote: "origin"},
	}, rows[0].RemoteBookmarks)
}

func TestParseGraphLog_BookmarkNamesAreBare(t *testing.T) {
	// jj renders these quoted ("deploy@prod", "q\"uote") as text; json()
	// gives the stored name, which is what revset quoting and bookmark
	// commands need.
	rows := ParseGraphLog(node("○  ", logRecord{ChangeShortest: "m", CommitShortest: "1e",
		LocalBookmarks: []localRecord{{Name: "deploy@prod", Synced: true}, {Name: `q"uote`, Synced: true}, {Name: "a b", Synced: true}}}))
	require.Len(t, rows, 1)
	assert.Equal(t, []LocalRef{{Name: "deploy@prod"}, {Name: `q"uote`}, {Name: "a b"}}, rows[0].Bookmarks)
	assert.Nil(t, rows[0].RemoteBookmarks)
}

func TestParseGraphLog_DivergentCommit(t *testing.T) {
	rows := ParseGraphLog(node("○  ", logRecord{ChangeShortest: "d", CommitShortest: "4", ChangeId: "dddddddd", CommitId: "44444444", Divergent: true, Description: "divergent change"}))
	require.Len(t, rows, 1)
	assert.Equal(t, "dddddddd", rows[0].Commit.ChangeId)
	assert.True(t, rows[0].Commit.Divergent)
	assert.False(t, rows[0].Commit.Empty)
	assert.Equal(t, "44444444", rows[0].Commit.CommitId)
	assert.Equal(t, "divergent change", rows[0].Description)
}

// change_offset is jj's number for a copy. 0 is one (the wire must carry it),
// null is none.
func TestParseGraphLog_ChangeOffset(t *testing.T) {
	rows := ParseGraphLog(
		"@  " + jj.JJUIPrefix + `{"change_id":"other","commit_id":"c0","divergent":false,"change_offset":null}` + "\n" +
			"○  " + jj.JJUIPrefix + `{"change_id":"dddd","commit_id":"c1","divergent":true,"change_offset":1}` + "\n" +
			"○  " + jj.JJUIPrefix + `{"change_id":"dddd","commit_id":"c2","divergent":true,"change_offset":0}` + "\n")
	require.Len(t, rows, 3)
	wire := func(i int) string {
		b, err := json.Marshal(rows[i].Commit)
		require.NoError(t, err)
		return string(b)
	}
	assert.NotContains(t, wire(0), "change_offset")
	assert.Contains(t, wire(1), `"change_offset":1`)
	assert.Contains(t, wire(2), `"change_offset":0`)
}

func TestParseGraphLog_EmptyCommit(t *testing.T) {
	rows := ParseGraphLog(node("@  ", logRecord{ChangeShortest: "e", CommitShortest: "6", Empty: true}))
	require.Len(t, rows, 1)
	assert.True(t, rows[0].Commit.Empty)
	assert.False(t, rows[0].Commit.Divergent)
	assert.Equal(t, "", rows[0].Description)
}

func TestParseGraphLog_HiddenGlyph(t *testing.T) {
	rows := ParseGraphLog(node("◌  ", logRecord{ChangeShortest: "h", CommitShortest: "5", Description: "hidden change"}))
	require.Len(t, rows, 1)
	assert.True(t, rows[0].Commit.Hidden)
}

// A revset-resurrected hidden commit renders with a NORMAL `○` glyph (not `◌`),
// so glyph inference alone misses it; the self.hidden() field is what flags
// it. Without it two rows share a change_id with hidden=false → duplicate
// frontend each-keys → poisoned reactive flush → frozen app.
func TestParseGraphLog_HiddenFieldNormalGlyph(t *testing.T) {
	rows := ParseGraphLog(node("○  ", logRecord{ChangeShortest: "h", CommitShortest: "5", Hidden: true, Description: "resurrected"}) +
		node("○  ", logRecord{ChangeShortest: "v", CommitShortest: "6", Description: "visible"}))
	require.Len(t, rows, 2)
	assert.True(t, rows[0].Commit.Hidden, "self.hidden() must set Hidden even with normal ○ glyph")
	assert.False(t, rows[0].Commit.Divergent)
	assert.False(t, rows[1].Commit.Hidden, "a visible commit must not be flagged")
}

// Immutable/Conflicted/IsWorkingCopy gate mutations in the UI, so they come from
// the template fields even when the node glyph says otherwise (jj lets users
// restyle the glyphs).
func TestParseGraphLog_FlagsComeFromTemplateNotGlyph(t *testing.T) {
	rows := ParseGraphLog(node("*  ", logRecord{ChangeShortest: "a", CommitShortest: "1", Immutable: true, Conflict: true, CurrentWorkingCopy: true}) +
		node("@  ", logRecord{ChangeShortest: "b", CommitShortest: "2"}) +
		node("◆  ", logRecord{ChangeShortest: "c", CommitShortest: "3"}) +
		node("×  ", logRecord{ChangeShortest: "d", CommitShortest: "4"}))
	require.Len(t, rows, 4)
	assert.True(t, rows[0].Commit.Immutable)
	assert.True(t, rows[0].Commit.Conflicted)
	assert.True(t, rows[0].Commit.IsWorkingCopy)
	assert.False(t, rows[1].Commit.IsWorkingCopy)
	assert.False(t, rows[2].Commit.Immutable)
	assert.False(t, rows[3].Commit.Conflicted)
}

func TestParseGraphLog_WorkingCopies(t *testing.T) {
	rows := ParseGraphLog(node("@  ", logRecord{ChangeShortest: "s", CommitShortest: "a1", CurrentWorkingCopy: true, WorkingCopies: []string{"base2", "default"}}) +
		// A name with a space is one workspace (jj renders it "my ws"@ as text).
		node("○  ", logRecord{ChangeShortest: "t", CommitShortest: "a2", WorkingCopies: []string{"my ws"}}) +
		node("○  ", logRecord{ChangeShortest: "u", CommitShortest: "a3", WorkingCopies: []string{}}))
	require.Len(t, rows, 3)
	assert.Equal(t, []string{"base2", "default"}, rows[0].Commit.WorkingCopies)
	assert.Equal(t, []string{"my ws"}, rows[1].Commit.WorkingCopies)
	assert.False(t, rows[1].Commit.IsWorkingCopy) // another workspace's @, not ours
	assert.Nil(t, rows[2].Commit.WorkingCopies)
}

func TestParseGraphLog_ElidedRevisions(t *testing.T) {
	// jj outputs "~  (elided revisions)" as a connector line between commits.
	// The text should be split into Gutter ("~ ") and Content ("(elided revisions)").
	output := node("◆  ", logRecord{ChangeShortest: "k", CommitShortest: "9a", Description: "improve ui"}) +
		"~  (elided revisions)\n" +
		node("○  ", logRecord{ChangeShortest: "o", CommitShortest: "f6", Description: "child B"})

	rows := ParseGraphLog(output)
	require.Len(t, rows, 2)

	// The elided line should be a connector on the first row
	require.Len(t, rows[0].GraphLines, 2) // node line + elided connector
	assert.Equal(t, "~  ", rows[0].GraphLines[1].Gutter)
	assert.Equal(t, "(elided revisions)", rows[0].GraphLines[1].Content)
	assert.False(t, rows[0].GraphLines[1].IsNode)
}

func TestParseGraphLog_EmptyInput(t *testing.T) {
	rows := ParseGraphLog("")
	assert.NotNil(t, rows, "should return empty slice, not nil")
	assert.Len(t, rows, 0)
}

func TestParseGraphLog_OnlyBlankLines(t *testing.T) {
	rows := ParseGraphLog("\n\n\n")
	assert.Len(t, rows, 0)
}

func TestParseGraphLog_ConnectorWithoutPrecedingNode(t *testing.T) {
	// Connector lines before any node line are dropped.
	rows := ParseGraphLog("│\n" + node("@  ", logRecord{ChangeShortest: "a", CommitShortest: "1"}))
	require.Len(t, rows, 1)
	assert.Len(t, rows[0].GraphLines, 1)
}

func TestParseGraphLog_ConflictedAndUnsyncedBookmarks(t *testing.T) {
	// A conflicted bookmark appears on every commit it points at. synced is
	// stored inverted (Unsynced) so the common case is the omitted zero value.
	output := node("○  ", logRecord{ChangeShortest: "a", CommitShortest: "1",
		LocalBookmarks: []localRecord{{Name: "feat", Conflict: true}, {Name: "main", Synced: true}, {Name: "ahead"}}}) +
		node("○  ", logRecord{ChangeShortest: "b", CommitShortest: "2", LocalBookmarks: []localRecord{{Name: "feat", Conflict: true}}})
	rows := ParseGraphLog(output)
	require.Len(t, rows, 2)
	assert.Equal(t, []LocalRef{{Name: "feat", Conflict: true, Unsynced: true}, {Name: "main"}, {Name: "ahead", Unsynced: true}}, rows[0].Bookmarks)
	assert.Equal(t, []LocalRef{{Name: "feat", Conflict: true, Unsynced: true}}, rows[1].Bookmarks)
}

// Free text is JSON-escaped, so nothing in it can move a field — the bytes the
// \x1F-positional template split on, and the marker itself, included.
func TestParseGraphLog_FreeTextCannotShiftFields(t *testing.T) {
	hostile := "a\x1fb\x1ec\x1dd\x1ce " + jj.JJUIPrefix + "true\tf"
	rows := ParseGraphLog(node("○  ", logRecord{ChangeShortest: "a", CommitShortest: "1", ChangeId: "aaaaaaaa", CommitId: "11111111",
		AuthorEmail: hostile, Description: hostile, Immutable: true,
		LocalBookmarks: []localRecord{{Name: hostile, Synced: true}}, WorkingCopies: []string{hostile}}))
	require.Len(t, rows, 1)
	c := rows[0].Commit
	assert.Equal(t, "aaaaaaaa", c.ChangeId)
	assert.Equal(t, "11111111", c.CommitId)
	assert.Equal(t, hostile, c.AuthorEmail)
	assert.Equal(t, hostile, rows[0].Description)
	assert.True(t, c.Immutable)
	assert.False(t, c.IsWorkingCopy)
	assert.Equal(t, []string{hostile}, c.WorkingCopies)
	assert.Equal(t, []LocalRef{{Name: hostile}}, rows[0].Bookmarks)
	assert.Equal(t, "○  ", rows[0].GraphLines[0].Gutter)
}

// A node line whose record doesn't decode gets no row, but its gutter stays
// with the row above so the drawn graph keeps its pipes.
func TestParseGraphLog_UndecodableRecord(t *testing.T) {
	output := node("○  ", logRecord{ChangeShortest: "a", CommitShortest: "1"}) +
		"│ ○  " + jj.JJUIPrefix + "<Error: something>\n" +
		node("○  ", logRecord{ChangeShortest: "b", CommitShortest: "2"}) +
		"○  " + jj.JJUIPrefix + `{"change_id":"","commit_id":""}` + "\n"
	rows := ParseGraphLog(output)
	require.Len(t, rows, 2)
	assert.Equal(t, []GraphLine{{Gutter: "○  ", IsNode: true}, {Gutter: "│ ○  "}}, rows[0].GraphLines)
	assert.Equal(t, []GraphLine{{Gutter: "○  ", IsNode: true}, {Gutter: "○  "}}, rows[1].GraphLines)
}
