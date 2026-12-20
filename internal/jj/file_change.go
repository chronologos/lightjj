package jj

import (
	"encoding/json"
	"strings"
)

// FileChange represents a file affected by a revision, with per-file stats and
// conflict info. Populated by ParseFilesTemplate from structured template output.
type FileChange struct {
	Type          string `json:"type"` // A (added), M (modified), D (deleted), R (renamed)
	Path          string `json:"path"`
	Additions     int    `json:"additions"`
	Deletions     int    `json:"deletions"`
	Conflict      bool   `json:"conflict"`
	ConflictSides int    `json:"conflict_sides"` // 2 for 2-sided, 3+ for N-way merges. 0 when not conflicted.
}

// FilesTemplate returns a single jj log template call that emits file stats
// (status char, path, +/- line counts) AND conflict side-counts for one
// revision. Replaces the prior DiffSummary + DiffStat + ConflictedFiles
// three-subprocess pipeline with one call and structured output (no regex,
// no brace-syntax expansion, exact line counts — DiffStatEntry gives integers,
// not proportional ASCII bars).
//
// One JSON object per commit (the json() template rule, CLAUDE.md):
//
//	{"files":[{"status","path","added","removed"},…],"conflicts":[{"path","sides"},…]}
//
// A path can hold a newline or any control character (git and jj accept
// them); the \x1F/\x1E/\x1D-delimited records this replaced turned such a
// path into phantom conflicted files and dropped the files after it.
//
// DiffStatEntry.path() returns the DESTINATION path for renames — no brace
// expansion needed.
//
// Multi-revision: `jj log -r 'X|Y'` runs the template PER-COMMIT (not
// a net combined diff like `jj diff -r 'X|Y'`), one line each.
// ParseFilesTemplate sums stats on duplicate paths so the file sidebar has no
// duplicate {#each} keys; Type and counts are approximate for files touched in
// multiple commits.
func FilesTemplate(revision string) CommandArgs {
	return []string{"log", "-r", revision, "--no-graph", "--color", "never",
		"--ignore-working-copy", "-T", `'{' ++ ` + filesTemplateFields + ` ++ '}' ++ "\n"`}
}

// RevisionMeta is FilesTemplate with the full description as one more key, for
// handleRevision's 3→2 subprocess merge. Single-revision only: ParseRevisionMeta
// reads one record.
func RevisionMeta(revision string) CommandArgs {
	return []string{"log", "-r", revision, "--no-graph", "--color", "never",
		"--ignore-working-copy", "-T", `'{"description":' ++ json(description) ++ ',' ++ ` + filesTemplateFields + ` ++ '}' ++ "\n"`}
}

// filesTemplateFields is the `"files":[…],"conflicts":[…]` part of a
// FilesTemplate/RevisionMeta record; filesRecord's tags must match.
const filesTemplateFields = `'"files":[' ++ self.diff().stat(200).files().map(|f| ` +
	`'{"status":' ++ json(f.status_char()) ++ ',"path":' ++ json(f.path()) ++ ` +
	`',"added":' ++ stringify(f.lines_added()) ++ ',"removed":' ++ stringify(f.lines_removed()) ++ '}'` +
	`).join(",") ++ '],"conflicts":[' ++ ` +
	`conflicted_files.map(|f| '{"path":' ++ json(f.path()) ++ ',"sides":' ++ stringify(f.conflict_side_count()) ++ '}').join(",") ++ ']'`

type filesRecord struct {
	Description string `json:"description"` // RevisionMeta only
	Files       []struct {
		Status  string `json:"status"`
		Path    string `json:"path"`
		Added   int    `json:"added"`
		Removed int    `json:"removed"`
	} `json:"files"`
	Conflicts []struct {
		Path  string `json:"path"`
		Sides int    `json:"sides"`
	} `json:"conflicts"`
}

// ParseRevisionMeta parses RevisionMeta output: the first record that decodes.
func ParseRevisionMeta(output string) (desc string, files []FileChange) {
	for line := range strings.SplitSeq(output, "\n") {
		var rec filesRecord
		if json.Unmarshal([]byte(line), &rec) == nil {
			return rec.Description, fileChanges([]filesRecord{rec})
		}
	}
	return "", []FileChange{}
}

// ParseFilesTemplate parses FilesTemplate output into a []FileChange.
// Conflict-only files (in conflicted_files but not in the diff — merge commits
// can have conflicts with no diff hunks) are appended with Type="M".
//
// Multi-revision revsets produce one record per commit. Stats on duplicate
// paths are summed so {#each} keys stay unique. Lines that don't decode are
// skipped.
func ParseFilesTemplate(output string) []FileChange {
	var recs []filesRecord
	for line := range strings.SplitSeq(output, "\n") {
		var rec filesRecord
		if json.Unmarshal([]byte(line), &rec) == nil {
			recs = append(recs, rec)
		}
	}
	return fileChanges(recs)
}

func fileChanges(recs []filesRecord) []FileChange {
	changes := []FileChange{}
	byPath := make(map[string]int) // path → index in changes (for dedup/merge)

	for _, rec := range recs {
		for _, f := range rec.Files {
			if f.Path == "" {
				continue
			}
			// Sum stats on duplicate paths (multi-rev). Type from the FIRST
			// occurrence (newest commit in jj log's default newest-first order).
			if idx, ok := byPath[f.Path]; ok {
				changes[idx].Additions += f.Added
				changes[idx].Deletions += f.Removed
				continue
			}
			byPath[f.Path] = len(changes)
			changes = append(changes, FileChange{
				Type: f.Status, Path: f.Path, Additions: f.Added, Deletions: f.Removed,
			})
		}

		for _, c := range rec.Conflicts {
			if c.Path == "" {
				continue
			}
			if idx, ok := byPath[c.Path]; ok {
				changes[idx].Conflict = true
				changes[idx].ConflictSides = c.Sides
			} else {
				// Conflict-only file (merge commit, no diff hunks). Deduped via
				// byPath so multi-revision revsets don't produce duplicate entries.
				byPath[c.Path] = len(changes)
				changes = append(changes, FileChange{
					Type: "M", Path: c.Path, Conflict: true, ConflictSides: c.Sides,
				})
			}
		}
	}

	return changes
}
