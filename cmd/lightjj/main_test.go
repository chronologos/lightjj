package main

import (
	"flag"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/chronologos/lightjj/internal/runner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --allowed-host is repeatable AND comma-separated; empty segments survive the
// split so NewHostPolicy rejects them instead of silently dropping a typo.
func TestHostListFlag(t *testing.T) {
	var hl hostList
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	fs.Var(&hl, "allowed-host", "")
	assert.NoError(t, fs.Parse([]string{"--allowed-host", "a.example,b.example", "--allowed-host=c.example", "--allowed-host", "d.example,"}))
	assert.Equal(t, hostList{"a.example", "b.example", "c.example", "d.example", ""}, hl)
}

// remoteRoot stops lightjj only when the remote refuses or changes the shell
// check's command; a connection that fails, or a path that isn't a repo, falls
// back to the path as given.
func TestRemoteRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stand-in ssh is a shell script")
	}
	// Each stand-in ssh is the remote end; runs runs the command the way sshd
	// does, with /bin/sh as the login shell.
	const runs = "for last; do :; done\nexec /bin/sh -c \"$last\"\n"
	for _, tc := range []struct {
		name, ssh, jj string
		want          string
		wantErr       error
		errHas        string
	}{
		{name: "resolves", ssh: runs, jj: `case "$*" in *"workspace root") echo /home/u/repo ;; esac`, want: "/home/u/repo"},
		{name: "not a repo", ssh: runs, jj: "echo 'Error: There is no jj repo' >&2; exit 1", want: "~/repo"},
		{name: "connection fails", ssh: "echo 'ssh: connect to host example port 22: Connection refused' >&2; exit 255", want: "~/repo"},
		{name: "no sh on the remote", ssh: "echo 'bash: line 1: sh: command not found' >&2; exit 127",
			wantErr: runner.ErrRemoteRefused, errHas: "sh: command not found"},
		{name: "key limited to jj", ssh: "echo 'only jj commands are allowed on this key' >&2; exit 1",
			wantErr: runner.ErrRemoteRefused, errHas: "only jj commands"},
		{name: "shell changes the command", ssh: "echo '[mangled]'",
			wantErr: runner.ErrLoginShell},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\n"+tc.ssh+"\n"), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(bin, "jj"), []byte("#!/bin/sh\n"+tc.jj+"\n"), 0o755))
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

			got, err := remoteRoot(runner.NewSSHRunner("example", "~/repo"), "~/repo")
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				assert.Contains(t, err.Error(), tc.errHas)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
