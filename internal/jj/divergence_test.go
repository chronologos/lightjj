package jj

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// list splits a fixture list ("" = empty).
func list(s, sep string) []string {
	if s == "" {
		return []string{}
	}
	return strings.Split(s, sep)
}

func jsonLine(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b) + "\n"
}

// divLines builds Divergence output from rows written as 10 of the template's
// fields in order (any_working_copy is left false), \x1F-separated for
// brevity: change_id, commit_id, divergent ("1"), parent commit ids
// (comma-joined), parent change ids, wc_reachable ("1"), bookmarks
// (\x1E-joined), description, empty ("1"), is_working_copy ("1"). Each row
// becomes the JSON record the template emits.
func divLines(rows ...string) string {
	var out string
	for _, r := range rows {
		f := strings.Split(r, "\x1F")
		out += jsonLine(DivergenceEntry{
			ChangeId: f[0], CommitId: f[1], Divergent: f[2] == "1",
			ParentCommitIds: list(f[3], ","), ParentChangeIds: list(f[4], ","),
			WCReachable: f[5] == "1", Bookmarks: list(f[6], "\x1E"), Description: f[7],
			Empty: f[8] == "1", IsWorkingCopy: f[9] == "1",
		})
	}
	return out
}

// staleLines is divLines for StaleImmutable's 6 fields: change_id, commit_id,
// local bookmarks (\x1E-joined), remote bookmarks, is_head ("1"), description.
func staleLines(rows ...string) string {
	var out string
	for _, r := range rows {
		f := strings.Split(r, "\x1F")
		out += jsonLine(StaleImmutableEntry{
			ChangeId: f[0], CommitId: f[1], LocalBookmarks: list(f[2], "\x1E"),
			RemoteBookmarks: list(f[3], "\x1E"), IsHead: f[4] == "1", Description: f[5],
		})
	}
	return out
}

func TestDivergence(t *testing.T) {
	got := Divergence()
	assert.Equal(t, "log", got[0])
	assert.Contains(t, got, "(divergent() & mutable())::")
	assert.Contains(t, got, "--no-graph")
	assert.Contains(t, got, "--ignore-working-copy")
	// Template is the last arg after -T
	tmpl := got[len(got)-1]
	assert.Contains(t, tmpl, `contained_in("::working_copies()")`)
	assert.Contains(t, tmpl, `local_bookmarks`)
	assert.Contains(t, tmpl, `current_working_copy`)
	assert.NotContains(t, tmpl, `committer.timestamp`) // doc §"Failed heuristics" — don't add back
	// Full commit_id — flows into jj abandon/rebase, short prefixes risk
	// ambiguity between fetch and Keep. Same fix staleImmutableTemplate already has.
	assert.NotContains(t, tmpl, `commit_id.short()`)
	assert.NotContains(t, tmpl, `p.commit_id().short()`)
	// Free text goes through json(), so no byte in it can shift a field.
	assert.Contains(t, tmpl, `json(description.first_line())`)
	assert.Contains(t, tmpl, `json(b.name())`)
}

func TestParseDivergence(t *testing.T) {
	// 2 divergent versions of one change + 1 non-divergent pinning child.
	// /0 is WC-reachable with a bookmark, /1 is stale, child is empty.
	output := divLines(
		// /0: live, bookmarked, non-empty, not @ itself (wc_reachable via descendant)
		"xyzabcde\x1F1db4ac84\x1F1\x1F58fd0b2d\x1Fppparent\x1F1\x1Fmy-feature\x1Fauth status\x1F\x1F",
		// /1: stale, no bookmark, non-empty
		"xyzabcde\x1Ff9eb6a69\x1F1\x1Fc4cc6bfc\x1Fppparent\x1F\x1F\x1Fauth status\x1F\x1F",
		// pinning child: not divergent, empty (safe-abandon case)
		"warmmerg\x1Fe3b51f8b\x1F\x1Fe479d0f0\x1Ftipchild\x1F\x1F\x1FMerge warm\x1F1\x1F",
	)

	got := ParseDivergence(output)
	assert.Len(t, got, 3)

	assert.Equal(t, "xyzabcde", got[0].ChangeId)
	assert.Equal(t, "1db4ac84", got[0].CommitId)
	assert.True(t, got[0].Divergent)
	assert.Equal(t, []string{"58fd0b2d"}, got[0].ParentCommitIds)
	assert.Equal(t, []string{"ppparent"}, got[0].ParentChangeIds)
	assert.True(t, got[0].WCReachable)
	assert.Equal(t, []string{"my-feature"}, got[0].Bookmarks)
	assert.Equal(t, "auth status", got[0].Description)
	assert.False(t, got[0].Empty)

	assert.False(t, got[1].WCReachable)
	assert.Equal(t, []string{}, got[1].Bookmarks) // empty, not [""]

	assert.False(t, got[2].Divergent)
	assert.True(t, got[2].Empty)
	assert.False(t, got[0].IsWorkingCopy) // wc_reachable but @ is elsewhere
}

func TestParseDivergence_IsWorkingCopy(t *testing.T) {
	// @ is ON this divergent commit (user jj edit'd into it) — the tautology
	// trigger. wc_reachable=1 is trivially true; is_working_copy=1 distinguishes.
	output := divLines("X\x1Fabc\x1F1\x1Fp\x1Fpc\x1F1\x1F\x1F\x1F\x1F1")
	got := ParseDivergence(output)
	assert.True(t, got[0].WCReachable)
	assert.True(t, got[0].IsWorkingCopy)
}

func TestParseDivergence_ChangeOffset(t *testing.T) {
	// The number is jj's, not the position: /0 is a copy the revset left out.
	got := ParseDivergence(`{"change_id":"X","commit_id":"a","divergent":true,"change_offset":1}` + "\n" +
		`{"change_id":"X","commit_id":"b","divergent":true,"change_offset":2}` + "\n" +
		`{"change_id":"D","commit_id":"d","divergent":false,"change_offset":null}` + "\n")
	require.Len(t, got, 3)
	require.NotNil(t, got[0].ChangeOffset)
	require.NotNil(t, got[1].ChangeOffset)
	assert.Equal(t, []int{1, 2}, []int{*got[0].ChangeOffset, *got[1].ChangeOffset})
	assert.Nil(t, got[2].ChangeOffset)
}

func TestParseDivergence_AnyWorkingCopy(t *testing.T) {
	// Some workspace's @, the current one or not: Keep holds an empty
	// descendant up on it (buildKeepPlan). The revset, not the working_copies
	// keyword, which is empty in a single-workspace repo.
	got := ParseDivergence(jsonLine(DivergenceEntry{ChangeId: "E", CommitId: "e", AnyWorkingCopy: true}))
	require.Len(t, got, 1)
	assert.True(t, got[0].AnyWorkingCopy)
	assert.Contains(t, Divergence()[len(Divergence())-1], `json(self.contained_in("working_copies()"))`)
}

func TestParseDivergence_PreservesOrder(t *testing.T) {
	// Order = jj's index emission = /N offsets. Must NOT sort.
	// Deliberately emit commit_ids out of lex order.
	output := divLines("X\x1Fzzz\x1F1\x1Fp\x1Fq\x1F\x1F\x1F\x1F\x1F", "X\x1Faaa\x1F1\x1Fp\x1Fq\x1F\x1F\x1F\x1F\x1F")
	got := ParseDivergence(output)
	assert.Equal(t, "zzz", got[0].CommitId) // NOT sorted to aaa first
	assert.Equal(t, "aaa", got[1].CommitId)
}

func TestParseDivergence_MergeCommit(t *testing.T) {
	// Divergent merges: parents.map().join(",") → multi-element arrays.
	output := divLines("M\x1Fabc\x1F1\x1Fp1,p2\x1Fpc1,pc2\x1F\x1F\x1F\x1F\x1F")
	got := ParseDivergence(output)
	assert.Equal(t, []string{"p1", "p2"}, got[0].ParentCommitIds)
	assert.Equal(t, []string{"pc1", "pc2"}, got[0].ParentChangeIds)
	assert.Equal(t, []string{}, got[0].ParentDescriptions, "absent → [], not null")
}

func TestParseDivergence_Empty(t *testing.T) {
	// No divergence in repo → empty revset → empty output. Must be [] not nil
	// so JSON serialization gives [] not null.
	got := ParseDivergence("")
	assert.NotNil(t, got)
	assert.Len(t, got, 0)
}

func TestParseDivergence_MalformedLine(t *testing.T) {
	// Not JSON, or no ids → skipped, doesn't kill the good line. Lists a
	// record leaves out come back as [], not null.
	output := "bad\x1Ftoo\x1Ffew\n" + `{"change_id":"G"}` + "\n" + `{"change_id":"G","commit_id":"good"}` + "\n"
	got := ParseDivergence(output)
	require.Len(t, got, 1)
	assert.Equal(t, "good", got[0].CommitId)
	assert.Equal(t, []string{}, got[0].Bookmarks)
	assert.Equal(t, []string{}, got[0].ParentCommitIds)
}

func TestParseStaleImmutable(t *testing.T) {
	output := staleLines("spzmpxnu\x1Fa4eecdf2f0dccfcec69fb4ec1e71fda4b0da6a36\x1F\x1F\x1F1\x1Fv0.8.0: tab persistence",
		"spzmpxnu\x1F9d3d2a067c6c5e9cc72c3c422ee5416d0c89f765\x1Fv0.8.0\x1Fv0.8.0@origin\x1F\x1Fv0.8.0: tab persistence")
	got := ParseStaleImmutable(output)
	assert.Equal(t, 2, len(got))
	assert.Equal(t, "spzmpxnu", got[0].ChangeId)
	assert.Equal(t, "a4eecdf2f0dccfcec69fb4ec1e71fda4b0da6a36", got[0].CommitId)
	assert.Equal(t, []string{}, got[0].LocalBookmarks)
	assert.Equal(t, []string{}, got[0].RemoteBookmarks)
	assert.True(t, got[0].IsHead)
	assert.Equal(t, "v0.8.0: tab persistence", got[0].Description)
	assert.Equal(t, []string{"v0.8.0"}, got[1].LocalBookmarks)
	assert.Equal(t, []string{"v0.8.0@origin"}, got[1].RemoteBookmarks)
	assert.False(t, got[1].IsHead)
}

func TestParseStaleImmutable_Empty(t *testing.T) {
	got := ParseStaleImmutable("")
	assert.Equal(t, []StaleImmutableEntry{}, got)
}

func TestParseStaleImmutable_CommaInBookmarkName(t *testing.T) {
	// Commas are valid in git refs; a JSON list keeps `fix,bug` intact.
	output := staleLines("spzmpxnu\x1Fabc\x1Ffix,bug\x1Emain\x1F\x1F\x1Fdesc")
	got := ParseStaleImmutable(output)
	assert.Equal(t, []string{"fix,bug", "main"}, got[0].LocalBookmarks)
}

func TestParseStaleImmutable_MalformedLine(t *testing.T) {
	got := ParseStaleImmutable("only\x1Ftwo-fields\n" + `{"change_id":"x"}` + "\n")
	assert.Equal(t, []StaleImmutableEntry{}, got)
}

func TestGroupStaleImmutable_ActionablePair(t *testing.T) {
	entries := []StaleImmutableEntry{
		{ChangeId: "abc", CommitId: "111", LocalBookmarks: []string{}, RemoteBookmarks: []string{}, IsHead: true, Description: "v1"},
		{ChangeId: "abc", CommitId: "222", LocalBookmarks: []string{"main"}, RemoteBookmarks: []string{"main@origin"}, Description: "v1"},
	}
	groups := GroupStaleImmutable(entries)
	assert.Equal(t, 1, len(groups))
	assert.Equal(t, "abc", groups[0].ChangeId)
	assert.Equal(t, "111", groups[0].Stale.CommitId)
	assert.Equal(t, "222", groups[0].Keeper.CommitId)
	assert.True(t, groups[0].Safe)
}

func TestGroupStaleImmutable_StaleHasChildren_Unsafe(t *testing.T) {
	// issue #21: stale copy with descendants — `jj abandon --ignore-immutable`
	// would rebase those onto stale's parent (wrong destination; the user's
	// work should go onto Keeper). Group is still emitted (so the bar warns)
	// but Safe=false so the frontend's Clean up skips it.
	entries := []StaleImmutableEntry{
		{ChangeId: "abc", CommitId: "111", IsHead: false, Description: "v1"},
		{ChangeId: "abc", CommitId: "222", LocalBookmarks: []string{"main"}, Description: "v1"},
	}
	groups := GroupStaleImmutable(entries)
	assert.Equal(t, 1, len(groups))
	assert.Equal(t, "111", groups[0].Stale.CommitId)
	assert.False(t, groups[0].Safe)
}

func TestGroupStaleImmutable_SymmetricBookmarks_NotActionable(t *testing.T) {
	entries := []StaleImmutableEntry{
		{ChangeId: "abc", CommitId: "111", LocalBookmarks: []string{"main"}, RemoteBookmarks: []string{}, Description: "v1"},
		{ChangeId: "abc", CommitId: "222", LocalBookmarks: []string{}, RemoteBookmarks: []string{"main@origin"}, Description: "v1"},
	}
	groups := GroupStaleImmutable(entries)
	assert.Equal(t, 0, len(groups))
}

func TestGroupStaleImmutable_ThreeCopies_NotActionable(t *testing.T) {
	entries := []StaleImmutableEntry{
		{ChangeId: "abc", CommitId: "111", Description: "v1"},
		{ChangeId: "abc", CommitId: "222", LocalBookmarks: []string{"main"}, Description: "v1"},
		{ChangeId: "abc", CommitId: "333", Description: "v1"},
	}
	groups := GroupStaleImmutable(entries)
	assert.Equal(t, 0, len(groups))
}

func TestGroupStaleImmutable_MultiplePairs(t *testing.T) {
	entries := []StaleImmutableEntry{
		{ChangeId: "abc", CommitId: "111", Description: "feat A"},
		{ChangeId: "abc", CommitId: "222", LocalBookmarks: []string{"feat-a"}, Description: "feat A"},
		{ChangeId: "xyz", CommitId: "333", Description: "feat B"},
		{ChangeId: "xyz", CommitId: "444", RemoteBookmarks: []string{"feat-b@origin"}, Description: "feat B"},
	}
	groups := GroupStaleImmutable(entries)
	assert.Equal(t, 2, len(groups))
}

func TestGroupStaleImmutable_NeitherHasBookmarks_NotActionable(t *testing.T) {
	entries := []StaleImmutableEntry{
		{ChangeId: "abc", CommitId: "111", Description: "v1"},
		{ChangeId: "abc", CommitId: "222", Description: "v1"},
	}
	groups := GroupStaleImmutable(entries)
	assert.Equal(t, 0, len(groups))
}

func TestGroupStaleImmutable_Empty(t *testing.T) {
	groups := GroupStaleImmutable([]StaleImmutableEntry{})
	assert.Equal(t, []StaleImmutableGroup{}, groups)
}

func TestStaleImmutable(t *testing.T) {
	got := StaleImmutable()
	assert.Equal(t, "log", got[0])
	assert.Contains(t, got, "divergent() & immutable()")
	assert.Contains(t, got, "--no-graph")
	assert.Contains(t, got, "--ignore-working-copy")
}

func TestNonNil(t *testing.T) {
	assert.Equal(t, []string{}, nonNil(nil))
	assert.Equal(t, []string{"a"}, nonNil([]string{"a"}))
}
