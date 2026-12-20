package jj

import (
	"strconv"
	"strings"
)

type BookmarkRemote struct {
	Remote      string `json:"remote"`
	CommitId    string `json:"commit_id"`
	Description string `json:"description"`  // first line
	AuthorName  string `json:"author_name"`  // tip commit author (whose work this is)
	AuthorEmail string `json:"author_email"` // tip commit author email (filter target)
	CommitTs    int64  `json:"commit_ts"`    // committer timestamp, epoch seconds (sort key; frontend derives relative age)
	Mine        bool   `json:"mine"`         // author email == my email → UI suppresses the author label
	Tracked     bool   `json:"tracked"`
	// Ahead = commits on remote not in local (pull needed).
	// Behind = commits in local not on remote (push needed).
	// Only meaningful when Tracked; zero otherwise.
	Ahead  int `json:"ahead"`
	Behind int `json:"behind"`
}

type Bookmark struct {
	Name    string           `json:"name"`
	Local   *BookmarkRemote  `json:"local,omitempty"` // nil = remote-only OR deleted-local
	Remotes []BookmarkRemote `json:"remotes,omitempty"`
	// AddedTargets: "+" sides of a conflict. For non-conflict, single
	// element equal to CommitId. Source of truth for conflict resolution UI.
	AddedTargets []string `json:"added_targets,omitempty"`
	Conflict     bool     `json:"conflict"`
	// Synced: true iff local matches all tracked remotes.
	Synced   bool   `json:"synced"`
	CommitId string `json:"commit_id"` // empty when Conflict
}

// bookmarkRecord is one line of bookmarkListTemplate (commands.go) output.
type bookmarkRecord struct {
	Name         string   `json:"name"`
	Remote       *string  `json:"remote"` // nil = the local ref
	Tracked      bool     `json:"tracked"`
	Conflict     bool     `json:"conflict"`
	CommitId     string   `json:"commit_id"` // empty when conflict or deleted-local
	AddedTargets []string `json:"added_targets"`
	Ahead        int      `json:"ahead"`
	Behind       int      `json:"behind"`
	Synced       bool     `json:"synced"`
	Description  string   `json:"description"`
	AuthorName   string   `json:"author_name"`
	AuthorEmail  string   `json:"author_email"`
	CommitTs     int64    `json:"commit_ts"`
	Mine         bool     `json:"mine"`
}

// ParseBookmarkListOutput parses BookmarkList/BookmarkListAll output (one
// JSON object per ref). Lines that don't decode (jj warnings) are skipped.
// defaultRemote is sorted to the front of each bookmark's Remotes slice.
func ParseBookmarkListOutput(output string, defaultRemote string) []Bookmark {
	bookmarkMap := make(map[string]*Bookmark)
	var orderedNames []string

	for rec := range decodeLines[bookmarkRecord](output) {
		if rec.Name == "" {
			continue
		}
		if rec.Remote != nil && *rec.Remote == "git" {
			continue
		}

		bookmark, exists := bookmarkMap[rec.Name]
		if !exists {
			bookmark = &Bookmark{
				Name:     rec.Name,
				Conflict: rec.Conflict,
				CommitId: rec.CommitId,
			}
			bookmarkMap[rec.Name] = bookmark
			orderedNames = append(orderedNames, rec.Name)
		}

		if rec.Remote == nil {
			// Deleted-local: jj emits a local line with no normal_target and
			// no added_targets. Skip — the bookmark is remote-only now.
			// (Conflict case: commitId is also empty but addedTargets has
			// the "+" sides, so this correctly doesn't drop conflicts.)
			if rec.CommitId == "" && len(rec.AddedTargets) == 0 {
				continue
			}
			bookmark.Local = &BookmarkRemote{
				Remote:      ".",
				CommitId:    rec.CommitId,
				Description: rec.Description,
				AuthorName:  rec.AuthorName,
				AuthorEmail: rec.AuthorEmail,
				CommitTs:    rec.CommitTs,
				Mine:        rec.Mine,
				Tracked:     rec.Tracked,
			}
			bookmark.CommitId = rec.CommitId
			bookmark.Conflict = rec.Conflict
			bookmark.AddedTargets = rec.AddedTargets
			bookmark.Synced = rec.Synced
		} else {
			remote := BookmarkRemote{
				Remote:      *rec.Remote,
				Tracked:     rec.Tracked,
				CommitId:    rec.CommitId,
				Description: rec.Description,
				AuthorName:  rec.AuthorName,
				AuthorEmail: rec.AuthorEmail,
				CommitTs:    rec.CommitTs,
				Mine:        rec.Mine,
				Ahead:       rec.Ahead,
				Behind:      rec.Behind,
			}
			if remote.Remote == defaultRemote {
				bookmark.Remotes = append([]BookmarkRemote{remote}, bookmark.Remotes...)
				// Remote-only bookmark: prefer defaultRemote's commit for
				// jump-to. The first line encountered (which set CommitId at
				// construction) may have been a non-default remote.
				if bookmark.Local == nil {
					bookmark.CommitId = rec.CommitId
				}
			} else {
				bookmark.Remotes = append(bookmark.Remotes, remote)
				// Remote-only after a skipped deleted-local line, which
				// set the empty CommitId: fall back to this remote's.
				if bookmark.Local == nil && bookmark.CommitId == "" {
					bookmark.CommitId = rec.CommitId
				}
			}
		}
	}

	bookmarks := make([]Bookmark, len(orderedNames))
	for i, name := range orderedNames {
		bookmarks[i] = *bookmarkMap[name]
	}
	return bookmarks
}

// ParseRemoteListOutput parses `jj git remote list` (or `git remote -v`
// fallback) output into remote names. git emits two lines per remote
// (fetch+push) — seen-set dedups; jj emits one (no-op dedup).
func ParseRemoteListOutput(output string, defaultRemote string) []string {
	remotes := []string{}
	seen := map[string]bool{}
	for line := range strings.SplitSeq(strings.TrimSpace(output), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		if name := remoteName(f[0]); !seen[name] {
			seen[name] = true
			remotes = append(remotes, name)
		}
	}
	// Move defaultRemote to front if present
	for i, r := range remotes {
		if r == defaultRemote {
			remotes = append([]string{defaultRemote}, append(remotes[:i], remotes[i+1:]...)...)
			break
		}
	}
	return remotes
}

// ParseRemoteURLs returns remote name → URL. Accepts both `jj git remote list`
// ("name url") and `git remote -v` ("name\turl (fetch)") — Fields() splits on
// any whitespace, the trailing "(fetch)"/"(push)" is just ignored. Used by
// ghRepo; the git form is a fallback for repos with refspecs jj can't
// parse (negative globs like ^refs/heads/ci/*).
func ParseRemoteURLs(output string) map[string]string {
	m := map[string]string{}
	for line := range strings.SplitSeq(strings.TrimSpace(output), "\n") {
		f := strings.Fields(line)
		// First-write-wins: git emits (fetch) before (push), and a distinct
		// push URL (git remote set-url --push) is possible. The fetch URL is
		// what PR badges need — that's where PRs live.
		if len(f) >= 2 {
			name := remoteName(f[0])
			if _, seen := m[name]; !seen {
				m[name] = f[1]
			}
		}
	}
	return m
}

// remoteName reads the name column of a remote listing. jj 0.48 prints a name
// that isn't a plain symbol in quoted form (`"a|b"`, `"ünï"`, `"x\"y"`); jj
// 0.40 and `git remote -v` print every name raw. Unquoting gives callers the
// name jj takes back as a remote, the same one `bookmark list` reports. The
// cost: under 0.40, a raw name that itself starts and ends with `"` loses them.
func remoteName(field string) string {
	if len(field) >= 2 && field[0] == '"' && field[len(field)-1] == '"' {
		if name, err := strconv.Unquote(field); err == nil {
			return name
		}
	}
	return field
}
