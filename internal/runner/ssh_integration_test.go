//go:build integration

package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These run SSHRunner against real jj, through the stand-in ssh of
// ssh_shells_test.go (sshd's `cd $HOME; <login shell> -c <command>`, here
// with /bin/sh), so jj starts where sshd would start it: the remote home.

// realJJRemote makes a colocated repo, whose path needs quoting, under a
// fresh home and returns an SSHRunner on it.
func realJJRemote(t *testing.T) (*SSHRunner, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in ssh is a shell script")
	}
	jjBin, err := exec.LookPath("jj")
	require.NoError(t, err, "the integration suite needs jj on PATH")
	// The physical path: macOS's TMPDIR is a symlink, and jj prints the
	// resolved one.
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	home := filepath.Join(root, "home")
	repo := filepath.Join(root, "re po 'it''s'")
	for _, d := range []string{home, repo} {
		require.NoError(t, os.MkdirAll(d, 0o755))
	}
	ssh := filepath.Join(root, "ssh")
	require.NoError(t, os.WriteFile(ssh, []byte(fakeSSH), 0o755))
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("JJ_CONFIG", "")
	t.Setenv("JJ_USER", "Test User")
	t.Setenv("JJ_EMAIL", "test@test")
	t.Setenv("LIGHTJJ_LOGIN_SHELL", "/bin/sh")
	t.Setenv("LIGHTJJ_SSH_LOG", filepath.Join(root, "ssh.log"))
	t.Setenv("LIGHTJJ_SSH_FAIL", "")

	for _, args := range [][]string{
		{"git", "init", "--colocate"},
		// A repo-level alias, and one that runs a program where it is run.
		{"config", "set", "--repo", "aliases.lightjj-here", `["log", "--no-graph", "-r", "@", "-T", "\"from the repo config\""]`},
		{"config", "set", "--repo", "aliases.lightjj-pwd", `["util", "exec", "--", "sh", "-c", "pwd -P"]`},
	} {
		cmd := exec.Command(jjBin, args...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "jj %v: %s", args, out)
	}
	r := NewSSHRunner("example", repo)
	r.local.Binary = ssh
	return r, repo
}

// jj reads the repository's own config, and so its aliases, from the
// workspace it finds from its working directory, not from -R: run from the
// remote home, a repository alias was an unrecognized subcommand, and an alias
// running a program ran it in the home directory.
func TestIntegrationSSHRunner_RepoAliases(t *testing.T) {
	r, repo := realJJRemote(t)
	ctx := context.Background()

	out, err := r.Run(ctx, []string{"lightjj-here"})
	require.NoError(t, err)
	assert.Equal(t, "from the repo config", string(out))

	out, err = r.Run(ctx, []string{"lightjj-pwd"})
	require.NoError(t, err)
	assert.Equal(t, repo, strings.TrimSuffix(string(out), "\n"))
}

// A directory inside the workspace resolves to the workspace root, as in local
// mode. jj -R refuses a subdirectory ("There is no jj repo in ...").
func TestIntegrationSSHRunner_ResolveSubdirectory(t *testing.T) {
	r, repo := realJJRemote(t)
	ctx := context.Background()
	sub := filepath.Join(repo, "dir with space", "deeper")
	require.NoError(t, os.MkdirAll(sub, 0o755))

	for _, p := range []string{repo, sub, repo + "/"} {
		got, err := r.ResolveWorkspaceRoot(ctx, p)
		require.NoError(t, err, p)
		assert.Equal(t, repo, got, p)
	}
	// From the remote home: a relative path and a ~/ path name the same place.
	rel, err := filepath.Rel(os.Getenv("HOME"), sub)
	require.NoError(t, err)
	for _, p := range []string{rel, "~/" + rel} {
		got, err := r.ResolveWorkspaceRoot(ctx, p)
		require.NoError(t, err, p)
		assert.Equal(t, repo, got, p)
	}

	_, err = r.ResolveWorkspaceRoot(ctx, os.Getenv("HOME"))
	assert.Error(t, err, "the home directory is no workspace")
	_, err = r.ResolveWorkspaceRoot(ctx, filepath.Join(repo, "missing"))
	assert.Error(t, err)
}
