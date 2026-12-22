package jj

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"
)

// Fuzz targets for the parsers of jj template output. `go test` runs their
// seeds (below and testdata/fuzz/<name>/, real jj 0.40 output among them); to
// fuzz one: go test ./internal/jj -run '^$' -fuzz '^FuzzParsers$' -fuzztime 10m

// FuzzParsers feeds arbitrary bytes to every parser: none may panic, and none
// may hand the API a nil slice (JSON null where the frontend expects []) or a
// record without the ids the frontend keys on.
func FuzzParsers(f *testing.F) {
	for _, s := range []string{
		"",
		"\n\n",
		`{"name":"main","remote":null,"tracked":false,"conflict":false,"commit_id":"abc","added_targets":["abc"],"ahead":0,"behind":0,"synced":true,"description":"d","author_name":"a","author_email":"e","commit_ts":1,"mine":true}`,
		`{"files":[{"status":"M","path":"a\nb","added":1,"removed":2}],"conflicts":[{"path":"c","sides":3}]}`,
		`{"description":"x","files":[],"conflicts":[]}`,
		`{"commit_id":"a","time":"t","operation":"o","predecessor_ids":[],"diff":"d\u001e"}`,
		`{"commit_id":"a","change_id":"b","description":"d","files":[{"path":"p","sides":2}]}`,
		`{"name":"my ws","change_id":"a","commit_id":"b","current":true,"path":<Error: gone>}`,
		`{"change_id":"a","commit_id":"b","divergent":true,"parent_commit_ids":[],"parent_change_ids":[],"wc_reachable":false,"any_working_copy":true,"bookmarks":["x"],"description":"","empty":false,"is_working_copy":false}`,
		`{"change_id":"a","commit_id":"b","local_bookmarks":[],"remote_bookmarks":["m@o"],"is_head":true,"description":""}`,
		`{"id":"a","description":"d","time":"t","current":true}`,
		`{"key":"aliases.\"a.b\".doc","value":"x"}` + "\n" + `{"key":"aliases.'q'","value":["a"]}`,
		`{"commit_id":"a","change_id":"b","hidden":false}`,
		"null\n[]\n{}\n\"s\"\n",
		"jj 0.40.0",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		for _, b := range ParseBookmarkListOutput(s, "origin") {
			if b.Name == "" {
				t.Fatal("bookmark without a name")
			}
		}
		if ParseRemoteListOutput(s, "origin") == nil || ParseRemoteURLs(s) == nil {
			t.Fatal("nil remotes")
		}
		for _, e := range nonNilSlice(t, "evolog", ParseEvolog(s)) {
			if e.CommitId == "" || e.PredecessorIds == nil {
				t.Fatalf("evolog entry %+v", e)
			}
		}
		for _, e := range nonNilSlice(t, "conflicts", ParseConflictList(s)) {
			if e.CommitId == "" || e.Files == nil {
				t.Fatalf("conflict entry %+v", e)
			}
			for _, f := range e.Files {
				if f == nil || f.Path == "" {
					t.Fatalf("conflict file %+v", f)
				}
			}
		}
		for _, ws := range nonNilSlice(t, "workspaces", ParseWorkspaceList(s)) {
			if ws.Name == "" {
				t.Fatal("workspace without a name")
			}
		}
		checkFiles(t, ParseFilesTemplate(s))
		desc, files, ok := ParseRevisionMeta(s)
		checkFiles(t, files)
		if !ok && (desc != "" || len(files) != 0) {
			t.Fatalf("revision meta without a record: %q %+v", desc, files)
		}
		for _, e := range nonNilSlice(t, "divergence", ParseDivergence(s)) {
			if e.ChangeId == "" || e.CommitId == "" || e.ParentCommitIds == nil || e.ParentChangeIds == nil || e.ParentDescriptions == nil || e.Bookmarks == nil {
				t.Fatalf("divergence entry %+v", e)
			}
		}
		stale := nonNilSlice(t, "stale", ParseStaleImmutable(s))
		for _, e := range stale {
			if e.ChangeId == "" || e.CommitId == "" || e.LocalBookmarks == nil || e.RemoteBookmarks == nil {
				t.Fatalf("stale entry %+v", e)
			}
		}
		nonNilSlice(t, "stale groups", GroupStaleImmutable(stale))
		nonNilSlice(t, "oplog", ParseOpLog(s))
		nonNilSlice(t, "tags", ParseTagNames(s))
		for _, f := range nonNilSlice(t, "file list", ParseFileList(s)) {
			if f.Path == "" || f.Type == "" {
				t.Fatalf("tree file %+v", f)
			}
		}
		nonNilSlice(t, "aliases", ParseAliases(s))
		nonNilSlice(t, "revset aliases", ParseRevsetAliases(s))
		if id, ok := ParseIdentity(s); ok && id.CommitId == "" {
			t.Fatal("identity without a commit id")
		}
		for _, id := range nonNilSlice(t, "identities", ParseIdentities(s)) {
			if id.CommitId == "" {
				t.Fatal("identity without a commit id")
			}
		}
		ParseSemver(s)
	})
}

func nonNilSlice[T any](t *testing.T, what string, s []T) []T {
	t.Helper()
	if s == nil {
		t.Fatalf("%s: nil slice", what)
	}
	return s
}

func checkFiles(t *testing.T, files []FileChange) {
	t.Helper()
	seen := map[string]bool{}
	for _, f := range nonNilSlice(t, "files", files) {
		if f.Path == "" || seen[f.Path] {
			t.Fatalf("file %q empty or listed twice (duplicate {#each} key)", f.Path)
		}
		seen[f.Path] = true
	}
}

// FuzzRecordRoundTrip puts arbitrary text in every free-text field of every
// record, encodes the records the way jj's json() does, and requires each
// parser to give back exactly those values. With the \x1F-positional
// templates this failed on any text holding a delimiter byte.
func FuzzRecordRoundTrip(f *testing.F) {
	f.Add("one\x1ftwo\x1ethree\x1dfour\x1cfive", "nl\nname.txt", "my ws", "Evil\x1fName <ev_PREFIX:true\x1fil@x>", 3, true)
	f.Add("", "a", "default", "", 0, false)
	f.Add("<Error: x>", `"q\"uote"`, `,"path":`, "日本", -1, true)
	f.Fuzz(func(t *testing.T, text, path, name, person string, n int, flag bool) {
		// jj's strings are UTF-8 (it refuses invalid paths; text is decoded
		// lossily), and an id or path is never empty.
		text, path, name, person = valid(text), valid(path), valid(name), valid(person)
		if path == "" || name == "" {
			t.Skip()
		}

		// BookmarkList: a local ref and one remote ref.
		remote := name
		bms := ParseBookmarkListOutput(jsonLines(
			bookmarkRecord{Name: name, CommitId: "c1", AddedTargets: []string{"c1"}, Synced: flag, Description: text, AuthorName: person, AuthorEmail: person, CommitTs: int64(n), Mine: flag},
			bookmarkRecord{Name: name, Remote: &remote, Tracked: true, CommitId: "c2", AddedTargets: []string{"c2"}, Ahead: n, Description: text, AuthorName: person},
		), "origin")
		wantLocal := &BookmarkRemote{Remote: ".", CommitId: "c1", Description: text, AuthorName: person, AuthorEmail: person, CommitTs: int64(n), Mine: flag}
		if len(bms) != 1 || bms[0].Name != name || !reflect.DeepEqual(bms[0].Local, wantLocal) {
			t.Fatalf("bookmarks: %+v", bms)
		}
		if remote != "git" && (len(bms[0].Remotes) != 1 || bms[0].Remotes[0].Remote != remote || bms[0].Remotes[0].Ahead != n || bms[0].Remotes[0].Description != text) {
			t.Fatalf("bookmark remotes: %+v", bms[0].Remotes)
		}

		// FilesTemplate / RevisionMeta.
		var rec filesRecord
		rec.Description = text
		rec.Files = append(rec.Files, struct {
			Status  string `json:"status"`
			Path    string `json:"path"`
			Added   int    `json:"added"`
			Removed int    `json:"removed"`
		}{"M", path, n, 1})
		rec.Conflicts = append(rec.Conflicts, struct {
			Path  string `json:"path"`
			Sides int    `json:"sides"`
		}{path, 2})
		wantFiles := []FileChange{{Type: "M", Path: path, Additions: n, Deletions: 1, Conflict: true, ConflictSides: 2}}
		if got := ParseFilesTemplate(jsonLines(rec)); !reflect.DeepEqual(got, wantFiles) {
			t.Fatalf("files: %+v", got)
		}
		if desc, got, ok := ParseRevisionMeta(jsonLines(rec)); !ok || desc != text || !reflect.DeepEqual(got, wantFiles) {
			t.Fatalf("revision meta: %q %+v", desc, got)
		}

		// Evolog: the diff is file content.
		evo := EvologEntry{CommitId: "c1", Time: text, Operation: text, PredecessorIds: []string{"p"}, Diff: text + path}
		if got := ParseEvolog(jsonLines(evo, evo)); len(got) != 2 || !reflect.DeepEqual(got[1], evo) {
			t.Fatalf("evolog: %+v", got)
		}

		// ConflictList.
		ce := ConflictEntry{CommitId: "c1", ChangeId: "k1", Description: text, Files: []*ConflictFile{{Path: path, Sides: n}}}
		if got := ParseConflictList(jsonLines(ce)); len(got) != 1 || !reflect.DeepEqual(*got[0], ce) {
			t.Fatalf("conflicts: %+v", got)
		}

		// WorkspaceList, with a path, and with jj < 0.47's error text in its
		// place (which holds the raw name).
		ws := Workspace{Name: name, ChangeId: "k1", CommitId: "c1", Current: flag, Path: path}
		head := strings.TrimSuffix(jsonLines(Workspace{Name: name, ChangeId: "k1", CommitId: "c1", Current: flag}), "}\n")
		broken := head + `,"path":<Error: Failed to resolve workspace root: ` + strings.ReplaceAll(name+text, "\n", " ") + ">}\n"
		got := ParseWorkspaceList(jsonLines(ws) + broken)
		ws.Path = ""
		if len(got) != 2 || got[0].Path != path || !reflect.DeepEqual(got[1], ws) {
			t.Fatalf("workspaces: %+v", got)
		}

		// Divergence / StaleImmutable.
		offset := len(text)
		de := DivergenceEntry{ChangeId: "k1", CommitId: "c1", Divergent: flag, ChangeOffset: &offset, ParentCommitIds: []string{"p"}, ParentChangeIds: []string{"q"}, ParentDescriptions: []string{text}, AnyWorkingCopy: flag, Bookmarks: []string{name, text}, Description: text}
		if got := ParseDivergence(jsonLines(de)); len(got) != 1 || !reflect.DeepEqual(got[0], de) {
			t.Fatalf("divergence: %+v", got)
		}
		se := StaleImmutableEntry{ChangeId: "k1", CommitId: "c1", LocalBookmarks: []string{name}, RemoteBookmarks: []string{name + "@" + text}, IsHead: flag, Description: text}
		if got := ParseStaleImmutable(jsonLines(se)); len(got) != 1 || !reflect.DeepEqual(got[0], se) {
			t.Fatalf("stale: %+v", got)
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

// jsonLines encodes records one per line, as the json() templates emit them
// (jj doesn't escape <, > and &).
func jsonLines(recs ...any) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	for _, r := range recs {
		if err := enc.Encode(r); err != nil {
			panic(err)
		}
	}
	return b.String()
}
