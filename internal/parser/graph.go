// Package parser parses `jj log` output with graph characters and _PREFIX: markers.
// Simplified from jjui's parser — no ANSI handling needed since we use --color never.
package parser

import (
	"encoding/json"
	"strings"

	"github.com/chronologos/lightjj/internal/jj"
)

// RemoteRef is a remote bookmark split into its name and remote components.
// The @git synthetic remote (jj's git-colocation tracking) is filtered out
// at parse time — it's not a real remote and clutters UI.
type RemoteRef struct {
	Name   string `json:"name"`
	Remote string `json:"remote"`
}

// LocalRef is a local bookmark with its conflict state. A conflicted bookmark
// (jj's "??" decorator) points at multiple commits and appears on each of them.
// Unsynced (jj's "*" decorator) means the bookmark has at least one tracked
// remote whose target differs.
type LocalRef struct {
	Name     string `json:"name"`
	Conflict bool   `json:"conflict,omitempty"`
	Unsynced bool   `json:"unsynced,omitempty"`
}

// GraphRow represents one revision in the log, with its graph lines and commit data.
type GraphRow struct {
	Commit      jj.Commit `json:"commit"`
	Description string    `json:"description"`
	// Bookmarks holds LOCAL bookmarks with conflict state, names as jj stores
	// them (json() of a RefSymbol is the bare name, never jj's quoted display
	// form).
	Bookmarks []LocalRef `json:"bookmarks,omitempty"`
	// RemoteBookmarks holds remote refs as name + remote — no `name@remote`
	// string to split (git-side branch names can contain `@`).
	RemoteBookmarks []RemoteRef `json:"remote_bookmarks,omitempty"`
	// GraphLines contains all the visual lines for this row,
	// including the node line and any connector lines below it.
	GraphLines []GraphLine `json:"graph_lines"`
}

// GraphLine is a single visual line, split into the graph gutter and content.
type GraphLine struct {
	// Gutter is the graph characters (│, ○, @, ├─╮, etc.)
	Gutter string `json:"gutter"`
	// Content is the text after the graph characters (may be empty for connector lines)
	Content string `json:"content,omitempty"`
	// IsNode is true if this line contains the revision node symbol (@, ○, ◆, ×)
	IsNode bool `json:"is_node,omitempty"`
}

// nodeRunes are the characters jj uses for revision nodes in the graph.
var nodeRunes = map[rune]bool{
	'@': true, // working copy
	'○': true, // normal commit
	'◆': true, // immutable commit
	'×': true, // conflicting commit
	'◌': true, // hidden commit
}

// containsNodeRune reports whether s contains any node symbol character.
func containsNodeRune(s string) bool {
	for _, r := range s {
		if nodeRunes[r] {
			return true
		}
	}
	return false
}

// ParseGraphLog parses the output of LogGraph into structured rows.
func ParseGraphLog(output string) []GraphRow {
	lines := strings.Split(output, "\n")
	rows := []GraphRow{}
	var current *GraphRow

	for _, line := range lines {
		if line == "" {
			continue
		}

		// A line with the marker is a node line: gutter, marker, JSON record.
		// Nothing jj draws in the gutter contains the marker, so the first one
		// is ours (the record may contain it too, inside a JSON string).
		if gutter, record, ok := strings.Cut(line, jj.JJUIPrefix); ok {
			if row, ok := parseNodeLine(gutter, record); ok {
				rows = append(rows, row)
				current = &rows[len(rows)-1]
				continue
			}
			// An undecodable record (never seen from jj — a template error
			// renders as "<Error: …>" text) gets no row: a row with empty ids
			// would collide with every other such row in the frontend. Its
			// gutter stays, as a connector, so the drawn graph stays continuous.
			line = gutter
		}
		if current == nil {
			continue
		}
		// A connector line (│, ├─╯, etc.) belonging to the current row.
		// Some lines contain text after graph chars, e.g. "~  (elided revisions)".
		// Split at the first '(' to preserve the text as Content.
		gl := GraphLine{Gutter: line}
		if idx := strings.Index(line, "("); idx > 0 {
			gl.Gutter = line[:idx]
			gl.Content = line[idx:]
		}
		current.GraphLines = append(current.GraphLines, gl)
	}

	return rows
}

// logRecord is the JSON object logGraphTemplate (jj/commands.go) emits after
// the marker. Tags must match the template's keys.
type logRecord struct {
	ChangeShortest     string        `json:"change_shortest"`
	CommitShortest     string        `json:"commit_shortest"`
	ChangeId           string        `json:"change_id"`
	CommitId           string        `json:"commit_id"`
	Divergent          bool          `json:"divergent"`
	ChangeOffset       *int          `json:"change_offset"`
	Empty              bool          `json:"empty"`
	Mine               bool          `json:"mine"`
	AuthorEmail        string        `json:"author_email"`
	Timestamp          string        `json:"timestamp"`
	Hidden             bool          `json:"hidden"`
	Immutable          bool          `json:"immutable"`
	Conflict           bool          `json:"conflict"`
	CurrentWorkingCopy bool          `json:"current_working_copy"`
	Description        string        `json:"description"`
	WorkingCopies      []string      `json:"working_copies"`
	ParentIds          []string      `json:"parent_ids"`
	LocalBookmarks     []localRecord `json:"local_bookmarks"`
	RemoteBookmarks    []RemoteRef   `json:"remote_bookmarks"`
}

type localRecord struct {
	Name     string `json:"name"`
	Conflict bool   `json:"conflict"`
	Synced   bool   `json:"synced"`
}

// parseNodeLine builds a row from a node line's gutter and JSON record.
// false when the record doesn't decode or carries no ids.
func parseNodeLine(gutter, record string) (GraphRow, bool) {
	var rec logRecord
	if json.Unmarshal([]byte(record), &rec) != nil || rec.ChangeId == "" || rec.CommitId == "" {
		return GraphRow{}, false
	}
	row := GraphRow{
		Commit: jj.Commit{
			ChangeId:      rec.ChangeId,
			CommitId:      rec.CommitId,
			ChangePrefix:  len(rec.ChangeShortest),
			CommitPrefix:  len(rec.CommitShortest),
			IsWorkingCopy: rec.CurrentWorkingCopy,
			// The `◌` glyph catches the ordinary abandoned commit; the
			// self.hidden() field also catches revset-resurrected hidden
			// commits, which jj draws with a normal `○`.
			Hidden:       rec.Hidden || strings.ContainsRune(gutter, '◌'),
			Immutable:    rec.Immutable,
			Conflicted:   rec.Conflict,
			Divergent:    rec.Divergent,
			ChangeOffset: rec.ChangeOffset,
			Empty:        rec.Empty,
			Mine:         rec.Mine,
			AuthorEmail:  rec.AuthorEmail,
			Timestamp:    rec.Timestamp,
		},
		Description: rec.Description,
		GraphLines:  []GraphLine{{Gutter: gutter, IsNode: containsNodeRune(gutter)}},
	}
	// Empty lists stay nil: the fields are omitempty on the wire.
	if len(rec.WorkingCopies) > 0 {
		row.Commit.WorkingCopies = rec.WorkingCopies
	}
	if len(rec.ParentIds) > 0 {
		row.Commit.ParentIds = rec.ParentIds
	}
	for _, b := range rec.LocalBookmarks {
		// Template emits b.synced(); store the inverse so the zero value
		// (omitted under omitempty) means "synced".
		row.Bookmarks = append(row.Bookmarks, LocalRef{Name: b.Name, Conflict: b.Conflict, Unsynced: !b.Synced})
	}
	for _, b := range rec.RemoteBookmarks {
		// @git is jj's colocation bookkeeping, not a real remote.
		if b.Remote != "git" {
			row.RemoteBookmarks = append(row.RemoteBookmarks, b)
		}
	}
	return row, true
}
