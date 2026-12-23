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
	"time"

	"github.com/chronologos/lightjj/internal/jj"
	"github.com/chronologos/lightjj/internal/runner"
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

// repoURLs maps each remote on f's forge to its repository's web page. Hosts are
// compared without a port, which an ssh remote can't tell (it gets f's), and f's
// own repository gets f's spelling: both forges ignore case in paths.
func (f forgeRepo) repoURLs(remotes map[string]string) map[string]string {
	hostname := func(r forgeRepo) string { name, _, _ := strings.Cut(r.host, ":"); return name }
	urls := map[string]string{} // never nil: JSON {}
	for name, remote := range remotes {
		on := forgeRepoFromURL(remote)
		if on.kind == "" || on.kind != f.kind || hostname(on) != hostname(f) {
			continue
		}
		if strings.EqualFold(on.path, f.path) {
			on = f
		} else if on.host == hostname(on) {
			on.host = f.host
		}
		urls[name] = on.url()
	}
	return urls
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
	// Stale: kept from an earlier listing because the newest one failed
	// (listPRs) — it may have been merged or closed since.
	Stale bool `json:"stale,omitempty"`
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
// Two shapes, both issued per fetch (see listPRs): mine=true is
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

var (
	// A GitHub repository through a download mirror, https://<mirror>/github.com/o/r
	// or https://<mirror>/https://github.com/o/r: its PRs are on GitHub.
	githubMirrorRe = regexp.MustCompile(`^https?://[^/]+/(?:.*/)?(github\.com/.+)$`)

	scpRemoteRe   = regexp.MustCompile(`^(?:[^@/:]+@)?([^@/:]+):([^/].*)$`) // [user@]host:path
	forgePathRe   = regexp.MustCompile(`^[\w.-]+(/[\w.-]+)+$`)
	githubHostRe  = regexp.MustCompile(`^((ssh|www)\.)?github\.com(:[0-9]+)?$|^github\.com-`)
	gitlabHostRe  = regexp.MustCompile(`^[a-z0-9-]+(\.[a-z0-9-]+)+(:[0-9]+)?$`)
	gitlabAliasRe = regexp.MustCompile(`^(altssh\.gitlab\.com|gitlab\.com-.*)$`)
)

// splitRemoteURL reads a git remote, URL or [user@]host:path, as the host
// (lower case) and the repository path without its slashes and ".git"; "", ""
// for anything else, a local path included.
func splitRemoteURL(remote string) (host, path string) {
	if strings.Contains(remote, "://") {
		u, err := url.Parse(remote)
		if err != nil {
			return "", ""
		}
		switch u.Scheme {
		case "https", "http":
			host = u.Host // the web port, if any; never the userinfo (may hold a token)
		case "ssh", "git+ssh", "ssh+git", "git":
			host = u.Hostname() // an SSH port says nothing about the web one
		}
		path = u.Path
	} else if m := scpRemoteRe.FindStringSubmatch(remote); m != nil {
		host, path = m[1], m[2]
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	if host == "" || !forgePathRe.MatchString(path) {
		return "", ""
	}
	return strings.ToLower(host), path
}

// githubRepoFromURL extracts "owner/repo" from a GitHub remote, "" for any
// other. Besides github.com itself, the host may be ssh.github.com (SSH over
// port 443), www.github.com, or an ssh_config alias like github.com-personal.
func githubRepoFromURL(remote string) string {
	if m := githubMirrorRe.FindStringSubmatch(remote); m != nil {
		remote = "https://" + m[1]
	}
	host, path := splitRemoteURL(remote)
	// Must be exactly "owner/repo" — anything else is ambiguous.
	if !githubHostRe.MatchString(host) || strings.Count(path, "/") != 1 {
		return ""
	}
	return path
}

// gitlabRepoFromURL recognizes a GitLab remote: gitlab.com, or a self-hosted
// instance whose host name contains "gitlab". Any other host name could be any
// forge, and guessing would offer a Create-MR link to nowhere. ok=false = not
// GitLab.
func gitlabRepoFromURL(remote string) (f forgeRepo, ok bool) {
	host, path := splitRemoteURL(remote)
	if gitlabAliasRe.MatchString(host) { // ssh-over-443, or an ssh_config alias
		host = "gitlab.com"
	}
	if !strings.Contains(host, "gitlab") || !gitlabHostRe.MatchString(host) {
		return f, false
	}
	return forgeRepo{forgeGitLab, host, path}, true
}

// forgeRepoFromURL is the repository a remote names; zero = not on a
// recognized forge.
func forgeRepoFromURL(remote string) forgeRepo {
	if repo := githubRepoFromURL(remote); repo != "" {
		return forgeRepo{forgeGitHub, "github.com", repo}
	}
	f, _ := gitlabRepoFromURL(remote)
	return f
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
	for _, kind := range []string{forgeGitHub, forgeGitLab} {
		for _, name := range names {
			if f := forgeRepoFromURL(urls[name]); f.kind == kind {
				return f
			}
		}
	}
	return forgeRepo{}
}

// prListTimeout is less than the page waits for a read (READ_TIMEOUT_MS,
// api.ts), so a CLI that hangs still gets it the last answer. Var for tests.
var prListTimeout = 25 * time.Second

// listPRs lists f's open requests: the user's own and colleagues'.
//
// A failing CLI (network, rate limit, expired login) says nothing about which
// requests are open, and an answer without them brings "Create PR" back on
// branches that have one. So while it fails, the last answer stands, marked
// Stale: all of it when the user's own listing fails, colleagues' entries when
// only theirs does. With no answer yet, the user's own listing failing is an
// error. A CLI that isn't installed is no failure: there are no badges then.
func (s *Server) listPRs(ctx context.Context, f forgeRepo) ([]PullRequest, error) {
	// Both shapes concurrently — each is a ~0.5–1s network round trip and the
	// endpoint is already throttled + op-id-driven client-side.
	var mine, others []listedPR
	var mineErr, othersErr error
	var wg sync.WaitGroup
	ctx, cancel := context.WithTimeout(ctx, prListTimeout)
	defer cancel()
	wg.Go(func() { mine, mineErr = s.prList(ctx, f, true) })
	wg.Go(func() { others, othersErr = s.prList(ctx, f, false) })
	wg.Wait()

	s.lastPRsMu.Lock()
	defer s.lastPRsMu.Unlock()
	if s.lastPRsRepo != f {
		s.lastPRs, s.lastPRsRepo = nil, f
	}
	switch {
	case runner.CommandMissing(mineErr):
		if !s.noForgeCLI { // once: the page asks again and again
			s.noForgeCLI = true
			log.Printf("pull-requests: no badges, the %s CLI isn't installed: %v", f.kind, mineErr)
		}
		s.lastPRs = nil
		return []PullRequest{}, nil
	case mineErr != nil:
		// The @me leg is authoritative: without it we can't tell the user's
		// own PRs from colleagues', and serving `others` alone would flip
		// every own PR to mine=false (PRs chip/revset vanish). Treat as the
		// whole fetch failing.
		log.Printf("pull-requests: %s listing failed: %v", f.kind, mineErr)
		if s.lastPRs == nil {
			return nil, mineErr
		}
		s.lastPRs = stalePRs(s.lastPRs)
	case othersErr != nil:
		log.Printf("pull-requests: %s all-authors listing failed: %v", f.kind, othersErr)
		own := mergePRLists(f.urlPrefix(), mine, nil)
		theirs := slices.DeleteFunc(stalePRs(s.lastPRs), func(p PullRequest) bool {
			return p.Mine || slices.ContainsFunc(own, func(o PullRequest) bool { return o.Number == p.Number })
		})
		s.lastPRs = append(own, theirs...)
	default:
		s.lastPRs = mergePRLists(f.urlPrefix(), mine, others)
	}
	return s.lastPRs, nil
}

// stalePRs is a copy of prs, marked Stale.
func stalePRs(prs []PullRequest) []PullRequest {
	stale := make([]PullRequest, len(prs))
	for i, p := range prs {
		p.Stale = true
		stale[i] = p
	}
	return stale
}

// codeNoPRList: the listing failed and none is known for the repository that the
// remotes name now, so what the page still shows may be another's.
const codeNoPRList = "no_pr_list"

func (s *Server) handlePullRequests(w http.ResponseWriter, r *http.Request) {
	remoteList, err := s.remoteListOutput(r.Context())
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	f := s.forgeRepo(remoteList)
	if f.kind == "" {
		// No recognized forge → no PR badges. Silent — such repos are
		// normal, not an error worth logging.
		s.writeJSON(w, r, http.StatusOK, []PullRequest{})
		return
	}
	prs, err := s.listPRs(r.Context(), f)
	if err != nil {
		writeJSONErrorCode(w, http.StatusBadGateway, codeNoPRList, fmt.Sprintf("listing %s pull requests failed: %v", f.path, err))
		return
	}
	s.writeJSON(w, r, http.StatusOK, prs)
}
