package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/chronologos/lightjj/internal/jj"
	"github.com/chronologos/lightjj/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGitlabRepoFromURL(t *testing.T) {
	for remote, want := range map[string]string{
		"git@gitlab.com:group/repo.git":                    "https://gitlab.com/group/repo",
		"git@gitlab.com:group/sub/deep/repo.git":           "https://gitlab.com/group/sub/deep/repo",
		"gitlab.com:group/repo":                            "https://gitlab.com/group/repo",
		"https://gitlab.com/group/repo.git":                "https://gitlab.com/group/repo",
		"https://gitlab.com/group/repo/":                   "https://gitlab.com/group/repo",
		"https://oauth2:s3cret@gitlab.com/group/repo.git":  "https://gitlab.com/group/repo", // token never leaves
		"git@gitlab.com-work:group/repo.git":               "https://gitlab.com/group/repo",
		"ssh://git@altssh.gitlab.com:443/group/repo.git":   "https://gitlab.com/group/repo",
		"ssh://git@gitlab.example.com:2222/group/repo.git": "https://gitlab.example.com/group/repo",
		"https://gitlab.example.com:8443/group/repo.git":   "https://gitlab.example.com:8443/group/repo",
		"git@GitLab.Example.com:Group/Repo.git":            "https://gitlab.example.com/Group/Repo",
		// not GitLab, or not safely usable
		"git@github.com:gitlab/repo.git":        "", // "gitlab" in the path only
		"git@gitlab:group/repo.git":             "", // ssh_config alias, web host unknown
		"git@git.example.com:group/repo.git":    "", // could be any forge
		"https://gitlab.com/repo.git":           "", // no group
		"git@gitlab.com:group/re po.git":        "",
		"git@gitlab.com:group/$(id).git":        "",
		"file:///srv/gitlab.com/group/repo.git": "",
		"/srv/gitlab.com/group/repo.git":        "",
		"":                                      "",
	} {
		f, ok := gitlabRepoFromURL(remote)
		assert.Equal(t, want, f.url(), remote)
		assert.Equal(t, want != "", ok, remote)
	}
}

func TestForgeRepo_GitLab(t *testing.T) {
	for remotes, want := range map[string]string{
		"origin git@gitlab.com:fork/r.git\nupstream git@gitlab.com:canon/r.git\n": "https://gitlab.com/canon/r",
		// A GitHub remote wins wherever it is.
		"origin git@gitlab.com:g/r.git\nmirror git@github.com:o/r.git\n": "https://github.com/o/r",
		"origin git@bitbucket.org:o/r.git\n":                             "",
	} {
		assert.Equal(t, want, newTestServer(testutil.NewMockRunner(t)).forgeRepo([]byte(remotes)).url(), remotes)
	}
}

func TestHandlePullRequests_GitLab(t *testing.T) {
	f := forgeRepo{forgeGitLab, "gitlab.example.com", "g/sub/r"}
	assert.Equal(t, []string{"glab", "mr", "list", "--repo", "https://gitlab.example.com/g/sub/r"}, prListArgs(f, true)[:5])

	const u = "https://gitlab.example.com/g/sub/r/-/merge_requests/"
	mine := `[{"iid":12,"web_url":"` + u + `12","source_branch":"me/a","draft":true,"source_project_id":9,"target_project_id":1,"author":{"username":"me"}}]`
	others := `[{"iid":12,"web_url":"` + u + `12","source_branch":"me/a","source_project_id":9,"target_project_id":1},
		{"iid":7,"web_url":"` + u + `7","source_branch":"bob/b","source_project_id":1,"target_project_id":1,"author":{"username":"bob"}},
		{"iid":8,"web_url":"` + u + `8","source_branch":"main","source_project_id":5,"target_project_id":1},
		{"iid":9,"web_url":"javascript:alert(1)","source_branch":"x","source_project_id":1,"target_project_id":1}]`
	runner := testutil.NewMockRunner(t)
	runner.Expect(prListArgs(f, true)).SetOutput([]byte(mine))
	runner.Expect(prListArgs(f, false)).SetOutput([]byte(others))
	defer runner.Verify()
	srv := prTestServer(t, runner, "git@gitlab.example.com:g/sub/r.git")

	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/pull-requests", nil))
	var prs []PullRequest
	require.NoError(t, json.NewDecoder(w.Body).Decode(&prs))
	assert.Equal(t, []PullRequest{
		{Forge: "gitlab", Bookmark: "me/a", URL: u + "12", Number: 12, IsDraft: true, Mine: true, Author: "me"},
		{Forge: "gitlab", Bookmark: "bob/b", URL: u + "7", Number: 7, Author: "bob"},
	}, prs)
}

func TestParseGitLabMRs_Empty(t *testing.T) {
	for _, out := range []string{"[]", "null"} { // glab prints a nil slice as null
		prs, err := parseGitLabMRs([]byte(out))
		require.NoError(t, err)
		assert.Empty(t, prs)
	}
	_, err := parseGitLabMRs([]byte("No open merge requests"))
	assert.Error(t, err)
}

func TestHandleRemotes_GitLab(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.GitRemoteList()).SetOutput([]byte("origin git@gitlab.com:g/r.git\n"))
	w := httptest.NewRecorder()
	newTestServer(runner).Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/remotes", nil))
	assert.JSONEq(t, `{"remotes":["origin"],"github_repo":"","forge":"gitlab","repo_url":"https://gitlab.com/g/r","repo_urls":{"origin":"https://gitlab.com/g/r"}}`, w.Body.String())
}

// repo_urls covers the remotes on the chosen repository's forge, and no other.
func TestHandleRemotes_RepoURLs(t *testing.T) {
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.GitRemoteList()).SetOutput([]byte("origin git@github.com:me/widget-fork.git\n" +
		"upstream https://github.com/acme/widget.git\nlab git@gitlab.com:me/widget.git\nnas /srv/widget.git\n"))
	w := httptest.NewRecorder()
	newTestServer(runner).Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/remotes", nil))
	var got struct {
		RepoURL  string            `json:"repo_url"`
		RepoURLs map[string]string `json:"repo_urls"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	assert.Equal(t, "https://github.com/acme/widget", got.RepoURL)
	assert.Equal(t, map[string]string{
		"origin":   "https://github.com/me/widget-fork",
		"upstream": "https://github.com/acme/widget",
	}, got.RepoURLs)
}

func TestForgeRepo_RepoURLs(t *testing.T) {
	for _, tc := range []struct {
		name          string
		f             forgeRepo
		remotes, want map[string]string
	}{
		{"a port only the https remote names", forgeRepo{forgeGitLab, "gitlab.example.com:8443", "g/r"},
			map[string]string{"upstream": "https://gitlab.example.com:8443/g/r.git", "origin": "ssh://git@gitlab.example.com:2222/me/r.git", "other": "git@gitlab.com:g/r.git"},
			map[string]string{"upstream": "https://gitlab.example.com:8443/g/r", "origin": "https://gitlab.example.com:8443/me/r"}},
		{"a port only the fork's remote names", forgeRepo{forgeGitLab, "gitlab.example.com", "g/r"},
			map[string]string{"upstream": "git@gitlab.example.com:g/r.git", "origin": "https://gitlab.example.com:8443/me/r.git"},
			map[string]string{"upstream": "https://gitlab.example.com/g/r", "origin": "https://gitlab.example.com:8443/me/r"}},
		{"one repository, two spellings", forgeRepo{forgeGitHub, "github.com", "Acme/widget"},
			map[string]string{"upstream": "https://github.com/Acme/widget", "origin": "git@github.com:acme/Widget.git"},
			map[string]string{"upstream": "https://github.com/Acme/widget", "origin": "https://github.com/Acme/widget"}},
		{"no recognized forge", forgeRepo{}, map[string]string{"origin": "/srv/r.git"}, map[string]string{}},
	} {
		assert.Equal(t, tc.want, tc.f.repoURLs(tc.remotes), tc.name)
	}
}

// hangingCLI is a runner whose RunRaw, once hang is set, answers only when its
// context ends.
type hangingCLI struct {
	*testutil.MockRunner
	hang bool
}

func (r *hangingCLI) RunRaw(ctx context.Context, argv []string) ([]byte, error) {
	if r.hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return []byte(`[{"headRefName":"me/a","url":"https://github.com/org/repo/pull/1","number":1}]`), nil
}

// A gh that hangs is given up on while the page still waits for the answer.
func TestHandlePullRequests_HangKeepsLast(t *testing.T) {
	old := prListTimeout
	t.Cleanup(func() { prListTimeout = old })

	mock := testutil.NewMockRunner(t)
	mock.Allow(jj.GitRemoteList()).SetOutput([]byte("origin git@github.com:org/repo.git"))
	srv := newTestServer(mock)
	cli := &hangingCLI{MockRunner: mock}
	srv.Runner = cli
	for _, hang := range []bool{false, true} {
		cli.hang = hang
		if hang {
			prListTimeout = 20 * time.Millisecond
		}
		page, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/pull-requests", nil).WithContext(page))
		require.NoError(t, page.Err(), "the page gave up first")
		cancel()
		var got []PullRequest
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got), w.Body)
		require.Len(t, got, 1)
		assert.Equal(t, hang, got[0].Stale)
	}
}

// The log is the only place that says why there are no badges; it says so once.
func TestHandlePullRequests_MissingCLILoggedOnce(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	var srv *Server
	for range 2 {
		runner := testutil.NewMockRunner(t)
		next := prTestServer(t, runner, "git@github.com:org/repo.git")
		if srv == nil {
			srv = next
		}
		srv.Runner = runner
		for _, own := range []bool{true, false} {
			runner.Expect(prListArgs(ghTestRepo, own)).SetError(&exec.Error{Name: "gh", Err: exec.ErrNotFound})
		}
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/pull-requests", nil))
		assert.JSONEq(t, "[]", w.Body.String())
		runner.Verify()
	}
	assert.Equal(t, 1, strings.Count(logged.String(), "the github CLI isn't installed"), logged.String())
}

// One failed listing after one that worked: the badges stay, marked stale, and
// the next listing that works replaces them.
func TestHandlePullRequests_FailureKeepsLast(t *testing.T) {
	const u = "https://github.com/org/repo/pull/"
	mine := []byte(`[{"headRefName":"me/a","url":"` + u + `1","number":1,"author":{"login":"me"}}]`)
	others := []byte(`[{"headRefName":"me/a","url":"` + u + `1","number":1,"author":{"login":"me"}},
		{"headRefName":"bob/b","url":"` + u + `7","number":7,"author":{"login":"bob"}}]`)
	own := PullRequest{Forge: "github", Bookmark: "me/a", URL: u + "1", Number: 1, Mine: true, Author: "me"}
	bob := PullRequest{Forge: "github", Bookmark: "bob/b", URL: u + "7", Number: 7, Author: "bob"}
	stale := func(p PullRequest) PullRequest { p.Stale = true; return p }
	badGateway := errors.New("exit code 1: HTTP 502: Bad Gateway")

	type leg struct {
		out []byte
		err error
	}
	type step struct {
		remote       string // "" = org/repo
		mine, others leg
		status       int
		want         []PullRequest
	}
	good := step{mine: leg{out: mine}, others: leg{out: others}, status: 200, want: []PullRequest{own, bob}}
	for name, steps := range map[string][]step{
		"both listings fail, twice, then recover": {
			good,
			{mine: leg{err: badGateway}, others: leg{err: badGateway}, status: 200, want: []PullRequest{stale(own), stale(bob)}},
			{mine: leg{err: badGateway}, others: leg{err: badGateway}, status: 200, want: []PullRequest{stale(own), stale(bob)}},
			good,
		},
		"output that isn't JSON": {
			good,
			{mine: leg{out: []byte("<html>")}, others: leg{out: []byte("<html>")}, status: 200, want: []PullRequest{stale(own), stale(bob)}},
		},
		"only colleagues' listing fails": {
			good,
			{mine: leg{out: mine}, others: leg{err: badGateway}, status: 200, want: []PullRequest{own, stale(bob)}},
			// #1 was merged: the user's own listing decides, not the kept one.
			{mine: leg{out: []byte("[]")}, others: leg{err: badGateway}, status: 200, want: []PullRequest{stale(bob)}},
		},
		"a PR of the user's that only colleagues' listing had is listed once": {
			{mine: leg{out: []byte("[]")}, others: leg{out: mine}, status: 200, want: []PullRequest{{Forge: "github", Bookmark: "me/a", URL: u + "1", Number: 1, Author: "me"}}},
			{mine: leg{out: mine}, others: leg{err: badGateway}, status: 200, want: []PullRequest{own}},
		},
		"an empty listing is one that worked": {
			{mine: leg{out: []byte("[]")}, others: leg{out: []byte("[]")}, status: 200, want: []PullRequest{}},
			{mine: leg{err: badGateway}, others: leg{err: badGateway}, status: 200, want: []PullRequest{}},
		},
		"another repository's listing isn't kept": {
			good,
			{remote: "git@github.com:org/moved.git", mine: leg{err: badGateway}, others: leg{err: badGateway}, status: 502},
		},
		"gh not installed": {
			{mine: leg{err: &exec.Error{Name: "gh", Err: exec.ErrNotFound}}, others: leg{err: exec.ErrNotFound}, status: 200, want: []PullRequest{}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var srv *Server
			for i, st := range steps {
				runner := testutil.NewMockRunner(t)
				remote, repo := "git@github.com:org/repo.git", ghTestRepo
				if st.remote != "" {
					remote, repo = st.remote, forgeRepoFromURL(st.remote)
				}
				next := prTestServer(t, runner, remote)
				if srv == nil {
					srv = next
				}
				srv.Runner = runner
				for own, l := range map[bool]leg{true: st.mine, false: st.others} {
					runner.Expect(prListArgs(repo, own)).SetOutput(l.out).SetError(l.err)
				}
				w := httptest.NewRecorder()
				srv.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/pull-requests", nil))
				runner.Verify()
				require.Equal(t, st.status, w.Code, "step %d: %s", i, w.Body)
				if st.status != http.StatusOK {
					continue
				}
				var got []PullRequest
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
				assert.Equal(t, st.want, got, "step %d", i)
			}
		})
	}
}
