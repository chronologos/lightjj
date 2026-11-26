package api

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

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
	assert.JSONEq(t, `{"remotes":["origin"],"github_repo":"","forge":"gitlab","repo_url":"https://gitlab.com/g/r"}`, w.Body.String())
}
