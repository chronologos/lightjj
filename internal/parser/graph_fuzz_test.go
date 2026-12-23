package parser

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/chronologos/lightjj/internal/jj"
)

// Fuzz targets for ParseGraphLog. `go test` runs their seeds (below and
// testdata/fuzz/<name>/, real jj 0.40 output among them); to fuzz one:
// go test ./internal/parser -run '^$' -fuzz '^FuzzParseGraphLog$' -fuzztime 10m

// FuzzParseGraphLog: no input may panic, the result is never nil, every row
// carries both ids (the frontend keys rows on them), and every row starts with
// its node line.
func FuzzParseGraphLog(f *testing.F) {
	f.Add("")
	f.Add(node("@  ", logRecord{ChangeShortest: "o", CommitShortest: "2", Description: "d\x1fx"}) + "│\n~  (elided revisions)\n")
	f.Add("○  " + jj.JJUIPrefix + "<Error: x>\n│ ○  " + jj.JJUIPrefix + `{"change_id":"a","commit_id":"b"}` + "\n├─╯\n")
	f.Add(jj.JJUIPrefix + jj.JJUIPrefix + "{}\n(\n")
	f.Fuzz(func(t *testing.T, s string) {
		rows := ParseGraphLog(s)
		if rows == nil {
			t.Fatal("nil rows")
		}
		lines := 0
		for _, l := range strings.Split(s, "\n") {
			if l != "" {
				lines++
			}
		}
		total := 0
		for _, r := range rows {
			if r.Commit.ChangeId == "" || r.Commit.CommitId == "" {
				t.Fatalf("row without ids: %+v", r.Commit)
			}
			if len(r.GraphLines) == 0 || strings.Contains(r.GraphLines[0].Gutter, jj.JJUIPrefix) {
				t.Fatalf("row's first line isn't its node gutter: %+v", r.GraphLines)
			}
			total += len(r.GraphLines)
		}
		if total > lines {
			t.Fatalf("%d graph lines from %d input lines", total, lines)
		}
	})
}

// FuzzGraphRoundTrip puts arbitrary text in every free-text field of a node
// record, renders the line the way LogGraph does, and requires the row to
// come back with exactly those values. With the \x1F-positional template this
// failed for any description, email or name holding \x1F, \x1E, \x1D, the
// _PREFIX: marker, or (for workspace names) a space.
func FuzzGraphRoundTrip(f *testing.F) {
	f.Add("○  ", "one\x1ftwo\x1ethree _PREFIX:true", "ev_PREFIX:true\x1fil@x", "a b", "my ws", uint8(0b1010))
	f.Add("│ @  ", "", "", "main", "default", uint8(0xff))
	f.Add("◌ ", "(elided", "x@y", `q"uote`, `"n\nl"`, uint8(1))
	f.Fuzz(func(t *testing.T, gutter, text, email, bookmark, workspace string, flags uint8) {
		// jj draws the gutter; it never holds the marker or a newline.
		if strings.Contains(gutter, jj.JJUIPrefix) || strings.Contains(gutter, "\n") || gutter == "" {
			t.Skip()
		}
		text, email, bookmark, workspace = valid(text), valid(email), valid(bookmark), valid(workspace)
		bit := func(i uint) bool { return flags&(1<<i) != 0 }
		offset := int(flags)
		rec := logRecord{
			ChangeOffset:   &offset,
			ChangeShortest: "k", CommitShortest: "c", ChangeId: "kkkkkkkk", CommitId: "cccccccc",
			Divergent: bit(0), Empty: bit(1), Mine: bit(2), Hidden: bit(3), Immutable: bit(4), Conflict: bit(5), CurrentWorkingCopy: bit(6),
			AuthorEmail: email, Timestamp: text, Description: text,
			WorkingCopies:   []string{workspace},
			ParentIds:       []string{"p1", "p2"},
			LocalBookmarks:  []localRecord{{Name: bookmark, Conflict: bit(7), Synced: bit(1)}},
			RemoteBookmarks: []RemoteRef{{Name: bookmark, Remote: text}},
		}
		var line strings.Builder
		enc := json.NewEncoder(&line)
		enc.SetEscapeHTML(false) // as jj's json()
		if err := enc.Encode(rec); err != nil {
			t.Fatal(err)
		}
		rows := ParseGraphLog(gutter + jj.JJUIPrefix + line.String())
		if len(rows) != 1 {
			t.Fatalf("%d rows", len(rows))
		}
		want := jj.Commit{
			ChangeOffset: &offset,
			ChangeId:     "kkkkkkkk", CommitId: "cccccccc", ChangePrefix: 1, CommitPrefix: 1,
			IsWorkingCopy: bit(6), Hidden: bit(3) || strings.ContainsRune(gutter, '◌'), Immutable: bit(4), Conflicted: bit(5),
			Divergent: bit(0), Empty: bit(1), Mine: bit(2), AuthorEmail: email, Timestamp: text,
			WorkingCopies: []string{workspace}, ParentIds: []string{"p1", "p2"},
		}
		r := rows[0]
		if !reflect.DeepEqual(r.Commit, want) {
			t.Fatalf("commit:\n got %+v\nwant %+v", r.Commit, want)
		}
		if r.Description != text {
			t.Fatalf("description %q", r.Description)
		}
		if !reflect.DeepEqual(r.Bookmarks, []LocalRef{{Name: bookmark, Conflict: bit(7), Unsynced: !bit(1)}}) {
			t.Fatalf("bookmarks %+v", r.Bookmarks)
		}
		var wantRemote []RemoteRef
		if text != "git" {
			wantRemote = []RemoteRef{{Name: bookmark, Remote: text}}
		}
		if !reflect.DeepEqual(r.RemoteBookmarks, wantRemote) {
			t.Fatalf("remote bookmarks %+v", r.RemoteBookmarks)
		}
		if r.GraphLines[0].Gutter != gutter {
			t.Fatalf("gutter %q", r.GraphLines[0].Gutter)
		}
	})
}

// valid is s as JSON carries it: encoding/json writes U+FFFD for each byte
// that isn't UTF-8, and so does this. (jj's strings are UTF-8 already.)
func valid(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return strings.Map(func(r rune) rune { return r }, s)
}
