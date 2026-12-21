package jj

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseIdentity(t *testing.T) {
	one := `{"commit_id":"aaa","change_id":"zzz","hidden":true}` + "\n"
	id, ok := ParseIdentity(one)
	assert.True(t, ok)
	assert.Equal(t, RevIdentity{CommitId: "aaa", ChangeId: "zzz", Hidden: true}, id)

	for name, out := range map[string]string{"empty": "", "two revisions": one + one, "not json": "aaa"} {
		_, ok := ParseIdentity(out)
		assert.False(t, ok, name)
	}
}

func TestExpectedIdentities(t *testing.T) {
	args := ExpectedIdentities([]Expectation{{"kxyzwvutsrqp", "0123456789ab"}, {"@", "fedcba987654"}})
	assert.Equal(t, "exactly(exactly(change_id(kxyzwvutsrqp), 1) & commit_id(0123456789ab), 1) | exactly(exactly(@, 1) & commit_id(fedcba987654), 1)", args[2])
	assert.Contains(t, args, "--ignore-working-copy")
}

func TestHiddenAmong(t *testing.T) {
	args := HiddenAmong([]string{"0123456789ab", "main@origin | x"}, true)
	assert.Equal(t, []string{"log", "-r", "((exactly(commit_id(0123456789ab), 1)) | (main@origin | x)) ~ ::visible_heads()", "--limit", "1"}, args[:5])
	assert.NotContains(t, args, "--ignore-working-copy") // it snapshots
	assert.Contains(t, HiddenAmong([]string{"@"}, false), "--ignore-working-copy")
}

func TestRemoteBookmarkTargets(t *testing.T) {
	args := RemoteBookmarkTargets("x|y", "origin", true)
	assert.Equal(t, []string{"log", "-r", `remote_bookmarks(exact:"x|y", exact:"origin")`, "--no-graph"}, args[:4])
	assert.NotContains(t, args, "--limit") // every target of a conflicted one
	assert.NotContains(t, args, "--ignore-working-copy")
	assert.Contains(t, RemoteBookmarkTargets("b", "origin", false), "--ignore-working-copy")
}

func TestIdIdentities(t *testing.T) {
	for id, revset := range map[string]string{
		"kxyz":                             "change_id(kxyz)",
		"kxyzwvutsrqpkxyzwvutsrqpkxyzwvut": "change_id(kxyzwvutsrqpkxyzwvutsrqpkxyzwvut)",
		"0123abcd":                         "commit_id(0123abcd)",
		"a":                                "commit_id(a)",
	} {
		args, ok := IdIdentities(id)
		assert.True(t, ok, id)
		assert.Equal(t, []string{"log", "-r", revset}, args[:3], id)
		assert.Contains(t, args, "--ignore-working-copy", id)
		assert.NotContains(t, args, "--limit", id) // every commit, to tell one change from several
	}
	for _, id := range []string{"", "xyzabc", "main", "@", "k|z", "a)", "0123 ", "ABC", "g"} {
		_, ok := IdIdentities(id)
		assert.False(t, ok, "%q", id)
	}
}

func TestMayNameHidden(t *testing.T) {
	assert.False(t, MayNameHidden([]string{"kxyzwvutsrqp", "kxyzwvutsrqpkxyz"}))
	for _, rev := range []string{"0123456789ab", "0123abcd", "main", "@", "kxyz", "x | y"} {
		assert.True(t, MayNameHidden([]string{"kxyzwvutsrqp", rev}), rev)
	}
}

func TestParseIdentities(t *testing.T) {
	out := `{"commit_id":"aaa","change_id":"zzz","hidden":false}` + "\n" + "Warning: noise\n" + `{"commit_id":"bbb","change_id":"yyy","hidden":true}` + "\n"
	assert.Equal(t, []RevIdentity{{CommitId: "aaa", ChangeId: "zzz"}, {CommitId: "bbb", ChangeId: "yyy", Hidden: true}}, ParseIdentities(out))
	assert.Equal(t, []RevIdentity{}, ParseIdentities(""))
}

func TestLineage(t *testing.T) {
	args := Lineage("0123456789ab")
	assert.Equal(t, []string{"evolog", "-r", "exactly(commit_id(0123456789ab), 1)"}, args[:3])
	assert.Contains(t, args, "--ignore-working-copy")
	assert.Contains(t, args[len(args)-1], "commit.hidden()")
	// Its rows are identity rows.
	out := `{"commit_id":"0123456789ab","change_id":"zzz","hidden":false}` + "\n" + `{"commit_id":"fedcba987654","change_id":"yyy","hidden":true}` + "\n"
	assert.Equal(t, []RevIdentity{{CommitId: "0123456789ab", ChangeId: "zzz"}, {CommitId: "fedcba987654", ChangeId: "yyy", Hidden: true}}, ParseIdentities(out))
}

func TestBatchExpectations(t *testing.T) {
	var expected []Expectation
	for i := range 1000 {
		// A change id as the log shows it: 12 characters of k–z.
		chg := strings.Map(func(r rune) rune { return 'k' + (r - '0') }, fmt.Sprintf("%012d", i))
		expected = append(expected, Expectation{chg, fmt.Sprintf("%012x", i)})
	}
	// The revset each batch becomes stays within the budget, and the batches
	// are expected, whole and in order.
	batches := BatchExpectations(expected, ExpectRevsetBudget)
	assert.Len(t, batches, 5, "1000 entries of 12-character ids: about 210 to a call")
	var joined []Expectation
	for _, b := range batches {
		assert.LessOrEqual(t, len(ExpectedIdentities(b)[2]), ExpectRevsetBudget)
		joined = append(joined, b...)
	}
	assert.True(t, slices.Equal(expected, joined), "every expectation once, in order")

	// A budget that fits exactly two terms; a term over budget goes alone.
	one := len(ExpectedIdentities(expected[:1])[2])
	assert.Len(t, BatchExpectations(expected[:5], 2*one+len(" | ")), 3)
	assert.Equal(t, [][]Expectation{{expected[0]}, {expected[1]}}, BatchExpectations(expected[:2], 1))
	assert.Equal(t, [][]Expectation{expected[:3]}, BatchExpectations(expected[:3], ExpectRevsetBudget))
	assert.Empty(t, BatchExpectations(nil, ExpectRevsetBudget))
}
