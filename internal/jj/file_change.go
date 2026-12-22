package jj

import "slices"

// FileChange represents a file affected by a revision, with per-file stats and
// conflict info. Populated by ParseFilesTemplate from structured template output.
type FileChange struct {
	Type          string `json:"type"` // A (added), M (modified), D (deleted), R (renamed), C (copied)
	Path          string `json:"path"`
	Additions     int    `json:"additions"`
	Deletions     int    `json:"deletions"`
	Conflict      bool   `json:"conflict"`
	ConflictSides int    `json:"conflict_sides"` // 2 for 2-sided, 3+ for N-way merges. 0 when not conflicted.
	// The paths this file was renamed from and that the rename deletes, absent
	// for any other file. Several when several revisions each renamed one to it.
	RenamedFrom []string `json:"renamed_from,omitempty"`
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
//	{"files":[{"status","path","added","removed"},…],"renames":[{"from","to"},…],"conflicts":[{"path","sides"},…]}
//
// A path can hold a newline or any control character (git and jj accept
// them); the \x1F/\x1E/\x1D-delimited records this replaced turned such a
// path into phantom conflicted files and dropped the files after it.
//
// DiffStatEntry.path() returns the DESTINATION path for renames — no brace
// expansion needed. It has no source, so renames come from TreeDiffEntry, only
// those that delete their source: a merge that edits a file one parent had
// renamed is "renamed" too (jj 0.40 through 0.48), from a path that is already
// gone, which has no file type. A deletion is missing altogether, as it is from
// jj diff, where a merge renames a file that its parents have under different
// names (on 0.40 also under the same one).
//
// Multi-revision: `jj log -r 'X|Y'` runs the template PER-COMMIT (not
// a net combined diff like `jj diff -r 'X|Y'`), one line each.
// ParseFilesTemplate sums stats on duplicate paths so the file sidebar has no
// duplicate {#each} keys; Type and counts are approximate for files touched in
// multiple commits.
func FilesTemplate(revision string) CommandArgs {
	return []string{"log", "-r", PinRevision(revision), "--no-graph", "--color", "never",
		"--ignore-working-copy", "-T", `'{' ++ ` + filesTemplateFields + ` ++ '}' ++ "\n"`}
}

// RevisionMeta is FilesTemplate with the full description as one more key, for
// handleRevision's 3→2 subprocess merge. Single-revision only: ParseRevisionMeta
// reads one record.
func RevisionMeta(revision string) CommandArgs {
	return []string{"log", "-r", PinRevision(revision), "--no-graph", "--color", "never",
		"--ignore-working-copy", "-T", `'{"description":' ++ json(description) ++ ',' ++ ` + filesTemplateFields + ` ++ '}' ++ "\n"`}
}

// filesTemplateFields is the `"files":[…],"renames":[…],"conflicts":[…]` part of a
// FilesTemplate/RevisionMeta record; filesRecord's tags must match.
const filesTemplateFields = `'"files":[' ++ self.diff().stat(200).files().map(|f| ` +
	`'{"status":' ++ json(f.status_char()) ++ ',"path":' ++ json(f.path()) ++ ` +
	`',"added":' ++ stringify(f.lines_added()) ++ ',"removed":' ++ stringify(f.lines_removed()) ++ '}'` +
	`).join(",") ++ '],"renames":[' ++ ` +
	`self.diff().files().filter(|f| f.status() == "renamed" && f.source().file_type()).map(|f| ` +
	`'{"from":' ++ json(f.source().path()) ++ ',"to":' ++ json(f.path()) ++ '}'` +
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
	Renames []struct {
		From string `json:"from"`
		To   string `json:"to"`
	} `json:"renames"`
	Conflicts []struct {
		Path  string `json:"path"`
		Sides int    `json:"sides"`
	} `json:"conflicts"`
}

// ParseRevisionMeta parses RevisionMeta output: the first record that decodes.
// ok is false when there is none, which isn't a revision without a description:
// the description editor would open empty, and saving would drop the message.
func ParseRevisionMeta(output string) (desc string, files []FileChange, ok bool) {
	for rec := range decodeLines[filesRecord](output) {
		return rec.Description, fileChanges([]filesRecord{rec}), true
	}
	return "", []FileChange{}, false
}

// ParseFilesTemplate parses FilesTemplate output into a []FileChange.
// Conflict-only files (in conflicted_files but not in the diff — merge commits
// can have conflicts with no diff hunks) are appended with Type="M".
//
// Multi-revision revsets produce one record per commit. Stats on duplicate
// paths are summed so {#each} keys stay unique. Lines that don't decode are
// skipped.
func ParseFilesTemplate(output string) []FileChange {
	return fileChanges(slices.Collect(decodeLines[filesRecord](output)))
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

		for _, m := range rec.Renames {
			idx, ok := byPath[m.To]
			if ok && m.From != "" && !slices.Contains(changes[idx].RenamedFrom, m.From) {
				changes[idx].RenamedFrom = append(changes[idx].RenamedFrom, m.From)
			}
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
