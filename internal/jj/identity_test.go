package jj

import (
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

func TestParseIdentities(t *testing.T) {
	out := `{"commit_id":"aaa","change_id":"zzz","hidden":false}` + "\n" + "Warning: noise\n" + `{"commit_id":"bbb","change_id":"yyy","hidden":true}` + "\n"
	assert.Equal(t, []RevIdentity{{CommitId: "aaa", ChangeId: "zzz"}, {CommitId: "bbb", ChangeId: "yyy", Hidden: true}}, ParseIdentities(out))
	assert.Equal(t, []RevIdentity{}, ParseIdentities(""))
}
