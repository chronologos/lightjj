//go:build integration

package api

import (
	"context"
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chronologos/lightjj/internal/jj"
	"github.com/chronologos/lightjj/internal/runner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pushRepo is a repo beside its remotes, two bare folders. On origin: main,
// feat and gone, and the tags moved and deleted; on upstream: multi and the tag
// theirs, which has been fetched. Since then main and feat moved on, feat on a
// branch of its own, gone was deleted, fresh is new, and multi has never been on
// origin. The tag moved moved too, deleted is gone, and new is new.
func pushRepo(t *testing.T) (r *runner.LocalRunner, jjExec func(...string) string, refs func(remote string) map[string]string) {
	t.Helper()
	r, jjExec = jjTestRepo(t)
	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-c", "user.name=T", "-c", "user.email=t@test"}, args...)...).CombinedOutput()
		require.NoError(t, err, "git %v: %s", args, out)
		return string(out)
	}
	seed := filepath.Join(dir, "seed")
	git("init", "-q", "-b", "main", seed)
	writeFile(t, seed, "a", "a\n")
	git("-C", seed, "add", "a")
	git("-C", seed, "commit", "-qm", "first")
	for remote, names := range map[string]struct{ branches, tags []string }{
		"origin":   {[]string{"feat", "gone"}, []string{"moved", "deleted"}},
		"upstream": {[]string{"multi"}, []string{"theirs"}},
	} {
		bare := filepath.Join(dir, remote+".git")
		git("clone", "-q", "--bare", seed, bare)
		for _, b := range names.branches {
			git("-C", bare, "branch", b)
		}
		git("-C", bare, "symbolic-ref", "HEAD", "refs/heads/"+names.branches[0]) // git refuses to delete that one
		for _, tag := range names.tags {
			git("-C", bare, "tag", tag)
		}
		jjExec("git", "remote", "add", remote, bare)
		jjExec("git", "fetch", "--remote", remote)
	}
	for _, b := range []string{"main", "feat", "gone"} {
		jjExec("bookmark", "track", b, "--remote", "origin")
	}
	jjExec("bookmark", "track", "multi", "--remote", "upstream")

	jjExec("new", "main@origin", "-m", "second")
	writeFile(t, r.RepoDir, "b", "b\n")
	jjExec("bookmark", "set", "main", "-r", "@")
	jjExec("bookmark", "create", "fresh", "-r", "@")
	jjExec("bookmark", "delete", "gone")
	jjExec("new", "feat@origin", "-m", "second, beside")
	writeFile(t, r.RepoDir, "c", "c\n")
	jjExec("bookmark", "set", "feat", "-r", "@")
	jjExec("tag", "set", "moved", "new", "-r", "main", "--allow-move")
	jjExec("tag", "delete", "deleted")
	jjExec("new", "main", "-m", "top")

	return r, jjExec, func(remote string) map[string]string {
		t.Helper()
		got := map[string]string{}
		for line := range strings.Lines(git("-C", filepath.Join(dir, remote+".git"), "for-each-ref", "--format=%(refname:lstrip=1) %(subject)")) {
			name, subject, _ := strings.Cut(strings.TrimSpace(line), " ")
			got[name] = subject
		}
		return got
	}
}

func pushed(t *testing.T, srv *Server, flags ...string) string {
	t.Helper()
	w := apiPost(t, srv, "/api/git/push", gitFlagsRequest{Flags: flags})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	frame := answerOfStream(t, w.Body.String())
	require.NotContains(t, frame, `"error"`)
	return frame
}

func answerOfStream(t *testing.T, body string) string {
	t.Helper()
	body = strings.TrimSpace(body)
	frame := body[strings.LastIndexByte(body, '\n')+1:]
	require.Contains(t, frame, `"done":true`)
	return frame
}

// Every push that doesn't name its bookmarks pushes the ones jj would, and no
// tag: jj 0.44 and later publish, move and delete tags with the same flags. Also
// the test that jj's dry run still reads as ParsePushPlan expects.
func TestIntegrationGitPush_LeavesTags(t *testing.T) {
	first := map[string]string{
		"heads/main": "first", "heads/feat": "first", "heads/gone": "first", "tags/moved": "first", "tags/deleted": "first",
	}
	for _, tt := range []struct {
		name    string
		flags   []string
		changed map[string]string // "" is deleted
	}{
		{"all", []string{"--all", "--remote", "origin"},
			map[string]string{"heads/main": "second", "heads/feat": "second, beside", "heads/fresh": "second", "heads/multi": "first"}},
		{"tracked", []string{"--tracked", "--remote", "origin"},
			map[string]string{"heads/main": "second", "heads/feat": "second, beside"}},
		{"deleted", []string{"--deleted", "--remote", "origin"}, map[string]string{"heads/gone": ""}},
		{"up to @", []string{"--remote", "origin"}, map[string]string{"heads/main": "second"}},
		{"nothing said", nil, map[string]string{"heads/main": "second"}},
		{"a dry run", []string{"--all", "--dry-run", "--remote", "origin"}, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, _, refs := pushRepo(t)
			t.Parallel()
			require.Equal(t, first, refs("origin"))
			upstream := refs("upstream")
			srv := NewServer(r, r.RepoDir)
			out := pushed(t, srv, tt.flags...)

			want := map[string]string{}
			for name, subject := range first {
				want[name] = subject
			}
			for name, subject := range tt.changed {
				want[name] = subject
				if subject == "" {
					delete(want, name)
				}
			}
			assert.Equal(t, want, refs("origin"), out)
			assert.Equal(t, upstream, refs("upstream"))
			assert.NotContains(t, out, "  tag: ", "the list of what goes")
		})
	}
}

// What jj skips by itself is skipped, and said, and the rest goes (jj 0.43 on;
// before, jj refuses the whole push).
func TestIntegrationGitPush_SkipsWhatJJSkips(t *testing.T) {
	r, jjExec, refs := pushRepo(t)
	t.Parallel()
	jjExec("new", "main")
	writeFile(t, r.RepoDir, "z", "z\n")
	jjExec("bookmark", "create", "wip", "-r", "@")
	w := apiPost(t, NewServer(r, r.RepoDir), "/api/git/push", gitFlagsRequest{Flags: []string{"--all", "--remote", "origin"}})
	frame := answerOfStream(t, w.Body.String())
	assert.Contains(t, frame, "no description")
	got := refs("origin")
	assert.NotContains(t, got, "heads/wip")
	if strings.Contains(frame, `"error"`) {
		assert.Equal(t, "first", got["heads/main"], "refused as a whole")
	} else {
		assert.Equal(t, "second", got["heads/main"])
	}
}

// meanwhile runs act once the push's dry run has ended, before what follows it.
type meanwhile struct {
	*runner.LocalRunner
	act func()
}

func (m *meanwhile) StreamCombined(ctx context.Context, args []string) (io.ReadCloser, error) {
	if act := m.act; act != nil && !strings.Contains(strings.Join(args, " "), "--dry-run") {
		m.act = nil
		act()
	}
	return m.LocalRunner.StreamCombined(ctx, args)
}

// The push reads the repository again after its dry run.
func TestIntegrationGitPush_ChangedSinceTheDryRun(t *testing.T) {
	for _, tt := range []struct {
		name string
		act  []string
		main string // where origin has main then
	}{
		{"a tag was set", []string{"tag", "set", "late", "-r", "main"}, "second"},
		{"the bookmark moved on", []string{"bookmark", "set", "main", "-r", "@"}, "top"},
		{"@ moved", []string{"new", "feat"}, "second"},
		// As its own row in the dialog does with a bookmark that is gone by then.
		{"the bookmark was deleted", []string{"bookmark", "delete", "main"}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, jjExec, refs := pushRepo(t)
			t.Parallel()
			acted := false
			pushed(t, NewServer(&meanwhile{r, func() { acted = true; jjExec(tt.act...) }}, r.RepoDir), "--remote", "origin")
			got := refs("origin")
			assert.True(t, acted)
			assert.Equal(t, tt.main, got["heads/main"])
			assert.NotContains(t, got, "tags/late")
			assert.Equal(t, "first", got["tags/moved"])
			assert.Equal(t, "first", got["heads/feat"], "only what the dry run listed")
		})
	}
}

// Dry-run text that this lightjj can't read: nothing is pushed, and the answer
// says what still works.
func TestIntegrationGitPush_UnreadableDryRun(t *testing.T) {
	r, _, refs := pushRepo(t)
	t.Parallel()
	before := refs("origin")
	w := apiPost(t, NewServer(rewordedPlan{r}, r.RepoDir), "/api/git/push", gitFlagsRequest{Flags: []string{"--all", "--remote", "origin"}})
	frame := answerOfStream(t, w.Body.String())
	assert.Contains(t, frame, `"error":"Nothing was pushed`)
	assert.Contains(t, frame, "from its own row in the Git dialog")
	assert.Equal(t, before, refs("origin"))
	pushed(t, NewServer(rewordedPlan{r}, r.RepoDir), "--bookmark", `exact:"main"`, "--remote", "origin")
	assert.Equal(t, "second", refs("origin")["heads/main"], "the bookmark's own row still works")
}

type rewordedPlan struct{ *runner.LocalRunner }

func (r rewordedPlan) StreamCombined(ctx context.Context, args []string) (io.ReadCloser, error) {
	rc, err := r.LocalRunner.StreamCombined(ctx, args)
	if err != nil || strings.Join(args, " ") != strings.Join(jj.GitPushPlan("--all", "--remote", "origin"), " ") {
		return rc, err
	}
	out, err := readAndClose(rc)
	return io.NopCloser(strings.NewReader(strings.ReplaceAll(string(out), "Changes to push to", "Will push to"))), err
}
