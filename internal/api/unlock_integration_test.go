//go:build integration

package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chronologos/lightjj/internal/runner"
	"github.com/chronologos/lightjj/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Unlock against the index.lock real jj stops at, in each workspace of a
// colocated repo: planted where the workspace's git dir is, it fails
// `jj util snapshot`; unlock removes it and the snapshot works. A lock that
// doesn't block a workspace is not removed from there. jj 0.46 began making a
// secondary workspace a git worktree with a lock of its own; before, it has no
// .git and takes no index.lock.
func TestIntegrationUnlockRepo(t *testing.T) {
	r, jjExec := jjTestRepo(t)
	primary := r.RepoDir
	secondary := filepath.Join(t.TempDir(), "ws two")
	jjExec("workspace", "add", "--name", "ws two", secondary)

	snapshot := func(dir, content string) (string, error) {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "edited.txt"), []byte(content), 0o644))
		cmd := exec.Command("jj", "util", "snapshot")
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	plant := func(lock string) { require.NoError(t, os.WriteFile(lock, nil, 0o644)) }
	servers := func(dir string) map[string]*Server {
		ssh := NewServer(rawInDir{testutil.NewMockRunner(t), dir}, "")
		ssh.RepoPath = dir
		return map[string]*Server{"local": NewServer(runner.NewLocalRunner(dir), dir), "ssh": ssh}
	}
	unlock := func(srv *Server) string {
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, jsonPost("/api/unlock-repo", []byte("{}")))
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		return w.Body.String()
	}
	const removed, nothing = `{"output":"","removed":true}`, `{"output":"","removed":false}`
	primaryLock := filepath.Join(primary, ".git", "index.lock")

	check := func(name, dir, lock string) {
		for mode, srv := range servers(dir) {
			plant(lock)
			out, err := snapshot(dir, name+mode+"locked")
			require.Error(t, err, "%s, %s: jj takes this lock", name, mode)
			require.Contains(t, out, "index.lock")

			assert.JSONEq(t, removed, unlock(srv), "%s, %s", name, mode)
			assert.NoFileExists(t, lock)
			out, err = snapshot(dir, name+mode+"unlocked")
			assert.NoError(t, err, out)
			assert.JSONEq(t, nothing, unlock(srv), "%s, %s", name, mode)
		}
	}
	check("primary", primary, primaryLock)

	// The secondary's own lock, on a jj that gives it one.
	if _, err := os.Stat(filepath.Join(secondary, ".git")); err == nil {
		cmd := exec.Command("git", "rev-parse", "--absolute-git-dir")
		cmd.Dir = secondary
		gitDir, err := cmd.Output()
		require.NoError(t, err)
		check("secondary", secondary, filepath.Join(strings.TrimSpace(string(gitDir)), "index.lock"))
	}

	// The primary's lock doesn't block the secondary, and stays.
	plant(primaryLock)
	out, err := snapshot(secondary, "primary locked")
	require.NoError(t, err, out)
	for mode, srv := range servers(secondary) {
		assert.JSONEq(t, nothing, unlock(srv), mode)
		assert.FileExists(t, primaryLock, mode)
	}
}
