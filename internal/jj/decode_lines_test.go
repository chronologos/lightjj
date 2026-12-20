package jj

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDecodeLines(t *testing.T) {
	type rec struct {
		ID string `json:"id"`
	}
	ids := func(output string) []string {
		var got []string
		for r := range decodeLines[rec](output) {
			got = append(got, r.ID)
		}
		return got
	}

	assert.Empty(t, ids(""))
	assert.Empty(t, ids("\n\n"))
	// Trailing newline, blank lines, CRLF and surrounding spaces: one record each.
	assert.Equal(t, []string{"a", "b", "c"}, ids("{\"id\":\"a\"}\n\n  {\"id\":\"b\"}\r\n{\"id\":\"c\"}\n"))
	// A line that isn't JSON (a jj warning, a broken record) is skipped; the
	// lines around it still decode.
	assert.Equal(t, []string{"a", "c"}, ids("{\"id\":\"a\"}\nWarning: x\n{\"id\":\"b\",\n{\"id\":\"c\"}"))
	// A value inside a record may hold an escaped newline; it doesn't split.
	assert.Equal(t, []string{"a\nb"}, ids(`{"id":"a\nb"}`))
	// Zero records pass through: the caller checks the id.
	assert.Equal(t, []string{"", "", "x"}, ids("null\n{}\n{\"other\":1,\"id\":\"x\"}"))

	// Breaking out stops the iterator (Go panics if it yields again).
	n := 0
	for range decodeLines[rec]("{\"id\":\"a\"}\n{\"id\":\"b\"}") {
		n++
		break
	}
	assert.Equal(t, 1, n)
}
