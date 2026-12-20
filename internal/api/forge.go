package api

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/chronologos/lightjj/internal/jj"
)

// Pull/merge requests: which forge a repo lives on, and its open requests via
// that forge's own CLI (gh, glab). Credentials stay with the CLI.

const (
	forgeGitHub = "github"
	forgeGitLab = "gitlab"
)

// forgeRepo identifies a repository on a forge. Zero value = none recognized.
type forgeRepo struct {
	kind string // forgeGitHub | forgeGitLab
	host string // web host
	path string // "owner/repo"; on GitLab any depth of groups
}

// url is the repository's web page, "" for the zero value.
func (f forgeRepo) url() string {
	if f.kind == "" {
		return ""
	}
	return "https://" + f.host + "/" + f.path
}

// urlPrefix: a request's URL flows into <a href> and window.open() in the UI.
// The CLIs emit canonical URLs, but in SSH mode they run on the remote host — so
// enforce the shape at the trust boundary rather than assume it (a
// `javascript:` URL would execute in lightjj's origin).
func (f forgeRepo) urlPrefix() string { return "https://" + f.host + "/" }

// PullRequest maps a GitHub PR or GitLab MR to a bookmark (branch) name.
type PullRequest struct {
	Forge    string `json:"forge"` // "github" | "gitlab"
	Bookmark string `json:"bookmark"`
	URL      string `json:"url"`
	Number   int    `json:"number"`
	IsDraft  bool   `json:"is_draft"`
	// Mine: authored by the CLI-authenticated user. Aggregate UI (the "PRs"
	// chip count + its revset, the palette entry) counts only these; per-
	// bookmark badges and Create-PR eligibility use every entry.
	Mine bool `json:"mine"`
	// Author login — shown on non-mine badges ("PR #7 by bob") so a
	// colleague's PR on a branch you have locally is visibly not yours.
	Author string `json:"author,omitempty"`
}

// listedPR is one row of either CLI's listing.
type listedPR struct {
	PullRequest
	crossRepo bool // head branch lives in a fork
}

// prListArgs builds the CLI invocation listing open requests. The explicit
// repo lets the CLI skip git-dir discovery, so this works from secondary
// workspaces (no .git/) and any cwd. f comes from the remote list, never from
// a request: it becomes arguments of the CLI, which RunRaw runs on the remote
// host in SSH mode.
//
// Two shapes, both issued per fetch (see handlePullRequests): mine=true is
// `--author @me` — guaranteed to include the user's own PRs even on repos with
// thousands open, where they'd fall outside any recency window; mine=false is
// the most-recent 100 by anyone (one API page — both CLIs' page maximum), so a
// colleague's branch you have locally (reviewing, stacked on) gets its badge
// too.
func prListArgs(f forgeRepo, mine bool) []string {
	var args []string
	if f.kind == forgeGitLab {
		// The full URL names the host too: a bare path means gitlab.com.
		args = []string{"glab", "mr", "list", "--repo", f.url(), "--output", "json", "--page", "1", "--per-page", "100"}
	} else {
		args = []string{
			"gh", "pr", "list",
			"--repo", f.path,
			"--state", "open",
			"--json", "headRefName,url,number,isDraft,isCrossRepository,author",
			"--limit", "100",
		}
	}
	if mine {
		args = append(args, "--author", "@me")
	}
	return args
}

// prList runs one prListArgs shape and parses it. Errors are returned, not
// logged — the caller decides (one shape failing shouldn't blank the other).
func (s *Server) prList(ctx context.Context, f forgeRepo, mine bool) ([]listedPR, error) {
	out, err := s.Runner.RunRaw(ctx, prListArgs(f, mine))
	if err != nil {
		return nil, err
	}
	if f.kind == forgeGitLab {
		return parseGitLabMRs(out)
	}
	return parseGitHubPRs(out)
}

func parseGitHubPRs(out []byte) ([]listedPR, error) {
	var rows []struct {
		HeadRefName       string `json:"headRefName"`
		URL               string `json:"url"`
		Number            int    `json:"number"`
		IsDraft           bool   `json:"isDraft"`
		IsCrossRepository bool   `json:"isCrossRepository"`
		Author            struct {
			Login string `json:"login"`
		} `json:"author"`
	}
	if err := json.Unmarshal(out, &rows); err != nil {
		return nil, fmt.Errorf("gh output not JSON: %w", err)
	}
	prs := make([]listedPR, len(rows))
	for i, g := range rows {
		prs[i] = listedPR{PullRequest{
			Forge: forgeGitHub, Bookmark: g.HeadRefName, URL: g.URL,
			Number: g.Number, IsDraft: g.IsDraft, Author: g.Author.Login,
		}, g.IsCrossRepository}
	}
	return prs, nil
}

// parseGitLabMRs: glab prints GitLab's REST objects as they are.
func parseGitLabMRs(out []byte) ([]listedPR, error) {
	var rows []struct {
		SourceBranch    string `json:"source_branch"`
		WebURL          string `json:"web_url"`
		IID             int    `json:"iid"`
		Draft           bool   `json:"draft"`
		SourceProjectID int    `json:"source_project_id"`
		TargetProjectID int    `json:"target_project_id"`
		Author          struct {
			Username string `json:"username"`
		} `json:"author"`
	}
	if err := json.Unmarshal(out, &rows); err != nil {
		return nil, fmt.Errorf("glab output not JSON: %w", err)
	}
	prs := make([]listedPR, len(rows))
	for i, g := range rows {
		prs[i] = listedPR{PullRequest{
			Forge: forgeGitLab, Bookmark: g.SourceBranch, URL: g.WebURL,
			Number: g.IID, IsDraft: g.Draft, Author: g.Author.Username,
		}, g.SourceProjectID != g.TargetProjectID}
	}
	return prs, nil
}

// mergePRLists: mine first (authoritative for the user's own), then others'
// SAME-repo requests not already seen — the recent window usually overlaps the
// @me set, so dedupe by number. Other people's fork branches are dropped: their
// name ("main", "fix") would false-match a same-named local bookmark. Entries
// with a URL off the forge's host are dropped. Pure; never nil (JSON `[]`).
func mergePRLists(urlPrefix string, mine, others []listedPR) []PullRequest {
	prs := make([]PullRequest, 0, len(mine)+len(others))
	seen := make(map[int]struct{}, len(mine))
	for _, p := range mine {
		if !strings.HasPrefix(p.URL, urlPrefix) {
			continue
		}
		seen[p.Number] = struct{}{}
		p.Mine = true
		prs = append(prs, p.PullRequest)
	}
	for _, p := range others {
		if _, dup := seen[p.Number]; dup || p.crossRepo || !strings.HasPrefix(p.URL, urlPrefix) {
			continue
		}
		prs = append(prs, p.PullRequest)
	}
	return prs
}

// githubRepoFromURL extracts "owner/repo" from a GitHub remote URL.
// Handles https, ssh (git@github.com:...), ssh with host alias
// (git@github.com-personal:...), and ssh:// scheme. Returns "" if the URL
// isn't a recognizable GitHub remote — caller treats that as "no PR badges".
func githubRepoFromURL(url string) string {
	const host = "github.com"
	idx := strings.Index(url, host)
	if idx < 0 {
		return ""
	}
	// Boundary check: "github.com" must start the URL or follow '@' (ssh)
	// or '/' (https). Prevents matching "notgithub.com".
	if idx > 0 && url[idx-1] != '@' && url[idx-1] != '/' {
		return ""
	}
	rest := url[idx+len(host):]
	// SSH host alias: github.com-foo — skip -foo to reach the ':' or '/'.
	if after, ok := strings.CutPrefix(rest, "-"); ok {
		i := strings.IndexAny(after, ":/")
		if i < 0 {
			return ""
		}
		rest = after[i:]
	}
	if len(rest) == 0 || (rest[0] != ':' && rest[0] != '/') {
		return ""
	}
	// Reject port-like suffix (github.com:443/...). SSH paths always
	// start with a letter (owner name); ports always start with a digit.
	if rest[0] == ':' && len(rest) > 1 && rest[1] >= '0' && rest[1] <= '9' {
		return ""
	}
	rest = strings.TrimSuffix(rest[1:], ".git")
	rest = strings.TrimSuffix(rest, "/")
	// Must be exactly "owner/repo" — anything else is ambiguous.
	if rest == "" || strings.Count(rest, "/") != 1 {
		return ""
	}
	return rest
}

var (
	scpRemoteRe   = regexp.MustCompile(`^(?:[^@/:]+@)?([^@/:]+):([^/].*)$`) // [user@]host:path
	gitlabHostRe  = regexp.MustCompile(`^[a-z0-9-]+(\.[a-z0-9-]+)+(:[0-9]+)?$`)
	gitlabPathRe  = regexp.MustCompile(`^[\w.-]+(/[\w.-]+)+$`)
	gitlabAliasRe = regexp.MustCompile(`^(altssh\.gitlab\.com|gitlab\.com-.*)$`)
)

// gitlabRepoFromURL recognizes a GitLab remote: gitlab.com, or a self-hosted
// instance whose host name contains "gitlab". Any other host name could be any
// forge, and guessing would offer a Create-MR link to nowhere. ok=false = not
// GitLab.
func gitlabRepoFromURL(remote string) (f forgeRepo, ok bool) {
	var host, path string
	if strings.Contains(remote, "://") {
		u, err := url.Parse(remote)
		if err != nil {
			return f, false
		}
		switch u.Scheme {
		case "https", "http":
			host = u.Host // the web port, if any; never the userinfo (may hold a token)
		case "ssh", "git+ssh":
			host = u.Hostname() // an SSH port says nothing about the web one
		}
		path = u.Path
	} else if m := scpRemoteRe.FindStringSubmatch(remote); m != nil {
		host, path = m[1], m[2]
	}
	host = strings.ToLower(host)
	if gitlabAliasRe.MatchString(host) { // ssh-over-443, or an ssh_config alias
		host = "gitlab.com"
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	if !strings.Contains(host, "gitlab") || !gitlabHostRe.MatchString(host) || !gitlabPathRe.MatchString(path) {
		return f, false
	}
	return forgeRepo{forgeGitLab, host, path}, true
}

// forgeRepo picks the repository for PR queries and compare URLs out of a
// remote listing; zero = no recognized forge.
//
// Remote priority: upstream > DefaultRemote > any other, by name. Fork
// workflows put PRs in upstream (origin=fork, upstream=canonical); both CLIs'
// branch-name matching works across forks as long as the query targets the
// canonical repo. A GitHub remote at any priority beats GitLab.
func (s *Server) forgeRepo(remoteList []byte) forgeRepo {
	urls := jj.ParseRemoteURLs(string(remoteList))
	names := append([]string{"upstream", s.DefaultRemote}, slices.Sorted(maps.Keys(urls))...)
	for _, name := range names {
		if repo := githubRepoFromURL(urls[name]); repo != "" {
			return forgeRepo{forgeGitHub, "github.com", repo}
		}
	}
	for _, name := range names {
		if f, ok := gitlabRepoFromURL(urls[name]); ok {
			return f
		}
	}
	return forgeRepo{}
}

func (s *Server) handlePullRequests(w http.ResponseWriter, r *http.Request) {
	empty := []PullRequest{}

	remoteList, err := s.remoteListOutput(r.Context())
	if err != nil {
		log.Printf("pull-requests: %v", err)
	}
	f := s.forgeRepo(remoteList)
	if err != nil || f.kind == "" {
		// No recognized forge → no PR badges. Silent — such repos and
		// remotes-without-a-default are normal, not an error worth logging.
		s.writeJSON(w, r, http.StatusOK, empty)
		return
	}

	// Both shapes concurrently — each is a ~0.5–1s network round trip and the
	// endpoint is already throttled + op-id-driven client-side.
	var mine, others []listedPR
	var mineErr, othersErr error
	var wg sync.WaitGroup
	wg.Go(func() { mine, mineErr = s.prList(r.Context(), f, true) })
	wg.Go(func() { others, othersErr = s.prList(r.Context(), f, false) })
	wg.Wait()
	if mineErr != nil {
		// The @me leg is authoritative: without it we can't tell the user's
		// own PRs from colleagues', and serving `others` alone would flip
		// every own PR to mine=false (PRs chip/revset vanish). Treat as the
		// whole fetch failing — same silent empty as CLI-not-installed.
		log.Printf("pull-requests: %s listing failed (badges disabled): %v", f.kind, mineErr)
		s.writeJSON(w, r, http.StatusOK, empty)
		return
	}
	if othersErr != nil {
		// Bonus leg only — degrade to the user's own PRs.
		log.Printf("pull-requests: %s all-authors listing failed, showing own PRs only: %v", f.kind, othersErr)
	}
	s.writeJSON(w, r, http.StatusOK, mergePRLists(f.urlPrefix(), mine, others))
}
