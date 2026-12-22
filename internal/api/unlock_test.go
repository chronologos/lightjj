package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/chronologos/lightjj/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rawInDir really runs RunRaw's argv in dir, as SSHRunner does on the remote.
// Any other command fails the test (MockRunner expects none).
type rawInDir struct {
	*testutil.MockRunner
	dir string
}

func (r rawInDir) RunRaw(ctx context.Context, argv []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = r.dir
	return cmd.Output()
}

// The lock removed is the one jj takes for the tab's own workspace, in local
// and SSH mode alike, and `removed` is true only when there was one.
func TestHandleUnlockRepo_WorkspaceLock(t *testing.T) {
	// The primary's git dir and the worktree's under it, as jj 0.46+ names it.
	const primaryLock = "main/.git/index.lock"
	const worktreeLock = "main/.git/worktrees/ws-two/index.lock"
	cases := []struct {
		name      string
		workspace string
		gitFile   func(root string) string // content of the workspace's .git file; nil → none
		lock      string                   // the workspace's own lock; "" → it has none
	}{
		{"primary", "main", nil, primaryLock},
		{"secondary as a git worktree", "ws two", func(root string) string {
			return "gitdir: " + filepath.ToSlash(root) + "/main/.git/worktrees/ws-two\n"
		}, worktreeLock},
		{"relative gitdir", "ws two", func(string) string {
			return "gitdir: ../main/.git/worktrees/ws-two\n"
		}, worktreeLock},
		{"gitdir ending in CRLF, as git accepts", "ws two", func(string) string {
			return "gitdir: ../main/.git/worktrees/ws-two\r\n"
		}, worktreeLock},
		{"secondary without .git (jj before 0.46)", "ws two", nil, ""},
	}
	for _, mode := range []string{"local", "ssh"} {
		for _, tc := range cases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				if mode == "ssh" && runtime.GOOS == "windows" {
					t.Skip("SSH remotes are POSIX hosts")
				}
				root := filepath.Join(t.TempDir(), "it's $HOME ü")
				dir := filepath.Join(root, tc.workspace)
				require.NoError(t, os.MkdirAll(filepath.Join(root, "main", ".jj", "repo"), 0o755))
				require.NoError(t, os.MkdirAll(filepath.Join(root, "main", ".git", "worktrees", "ws-two"), 0o755))
				if tc.workspace != "main" {
					require.NoError(t, os.MkdirAll(filepath.Join(dir, ".jj"), 0o755))
					require.NoError(t, os.WriteFile(filepath.Join(dir, ".jj", "repo"), []byte("../../main/.jj/repo"), 0o644))
				}
				if tc.gitFile != nil {
					require.NoError(t, os.WriteFile(filepath.Join(dir, ".git"), []byte(tc.gitFile(root)), 0o644))
				}
				for _, l := range []string{primaryLock, worktreeLock} {
					require.NoError(t, os.WriteFile(filepath.Join(root, l), nil, 0o644))
				}

				mock := testutil.NewMockRunner(t)
				srv := NewServer(mock, dir)
				if mode == "ssh" {
					srv = NewServer(rawInDir{mock, dir}, "")
					srv.RepoPath = dir
				}
				unlock := func() string {
					w := httptest.NewRecorder()
					srv.Mux.ServeHTTP(w, jsonPost("/api/unlock-repo", []byte("{}")))
					require.Equal(t, http.StatusOK, w.Code, w.Body.String())
					return w.Body.String()
				}

				if tc.lock != "" {
					assert.JSONEq(t, `{"output":"","removed":true}`, unlock())
				}
				assert.JSONEq(t, `{"output":"","removed":false}`, unlock(), "nothing left to remove")
				for _, l := range []string{primaryLock, worktreeLock} {
					if l == tc.lock {
						assert.NoFileExists(t, filepath.Join(root, l))
					} else {
						assert.FileExists(t, filepath.Join(root, l), "another workspace's lock")
					}
				}
			})
		}
	}
}

// `..` after a link in the gitdir leaves the directory the link leads to, as git
// reads it, not the one that holds the link.
func TestHandleUnlockRepo_GitdirThroughALink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows drops `link/..` before it follows links")
	}
	for _, mode := range []string{"local", "ssh"} {
		for _, form := range []string{"relative", "absolute"} {
			t.Run(mode+"/"+form, func(t *testing.T) {
				root := t.TempDir()
				dir := filepath.Join(root, "ws")
				for _, d := range []string{"ws", "far/sub", "far/repo", "repo"} {
					require.NoError(t, os.MkdirAll(filepath.Join(root, d), 0o755))
				}
				require.NoError(t, os.Symlink(filepath.Join(root, "far", "sub"), filepath.Join(root, "link")))
				own, other := filepath.Join(root, "far", "repo", "index.lock"), filepath.Join(root, "repo", "index.lock")
				require.NoError(t, os.WriteFile(own, nil, 0o644))
				require.NoError(t, os.WriteFile(other, nil, 0o644))
				gitdir := "../link/../repo"
				if form == "absolute" {
					gitdir = root + "/link/../repo"
				}
				require.NoError(t, os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: "+gitdir+"\n"), 0o644))

				mock := testutil.NewMockRunner(t)
				srv := NewServer(mock, dir)
				if mode == "ssh" {
					srv = NewServer(rawInDir{mock, dir}, "")
				}
				w := httptest.NewRecorder()
				srv.Mux.ServeHTTP(w, jsonPost("/api/unlock-repo", []byte("{}")))
				assert.JSONEq(t, `{"output":"","removed":true}`, w.Body.String())
				assert.NoFileExists(t, own)
				assert.FileExists(t, other, "another repository's lock")
			})
		}
	}
}

// A .git file that names no git directory is an error, not "no lock".
func TestHandleUnlockRepo_BadGitFile(t *testing.T) {
	for _, mode := range []string{"local", "ssh"} {
		t.Run(mode, func(t *testing.T) {
			if mode == "ssh" && runtime.GOOS == "windows" {
				t.Skip("SSH remotes are POSIX hosts")
			}
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: \n"), 0o644))
			mock := testutil.NewMockRunner(t)
			srv := NewServer(mock, dir)
			if mode == "ssh" {
				srv = NewServer(rawInDir{mock, dir}, "")
			}
			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, jsonPost("/api/unlock-repo", []byte("{}")))
			assert.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
		})
	}
}
