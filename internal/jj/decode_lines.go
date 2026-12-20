package jj

import (
	"encoding/json"
	"iter"
	"strings"
)

// decodeLines yields, in order, each line of output that decodes as a T. It is
// how a parser reads a template that prints one json() record per line (see
// CLAUDE.md's json() rule): range over it, check the fields the caller needs,
// keep the record.
//
// A line that doesn't decode is skipped: the empty line after the final
// newline, a blank line, or anything jj printed that isn't a record. Decoding
// is json.Unmarshal's, so a line of `null` yields T's zero value, and keys
// missing from a line leave their fields zero; a parser that must not keep
// such a record checks its id.
func decodeLines[T any](output string) iter.Seq[T] {
	return func(yield func(T) bool) {
		for line := range strings.SplitSeq(output, "\n") {
			var v T
			if json.Unmarshal([]byte(line), &v) == nil && !yield(v) {
				return
			}
		}
	}
}

// nonNil turns a list a record left out (decoded as nil) into an empty one, so
// it serializes as [] rather than null.
func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
