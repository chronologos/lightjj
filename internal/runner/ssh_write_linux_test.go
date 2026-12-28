package runner

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setDefaultACL gives dir a default access list with which its new files are
// open to everyone.
func setDefaultACL(t *testing.T, dir string) {
	t.Helper()
	acl := binary.LittleEndian.AppendUint32(nil, 2)  // the format's version
	for _, tag := range []uint16{0x01, 0x04, 0x20} { // owner, group, others
		acl = binary.LittleEndian.AppendUint16(acl, tag)
		acl = binary.LittleEndian.AppendUint16(acl, 7)
		acl = binary.LittleEndian.AppendUint32(acl, 0xffffffff)
	}
	err := syscall.Setxattr(dir, "system.posix_acl_default", acl, 0)
	if errors.Is(err, syscall.ENOTSUP) {
		t.Skip("this file system has no access lists")
	}
	require.NoError(t, err)
	probe := filepath.Join(dir, "probe")
	require.NoError(t, os.WriteFile(probe, nil, 0o666))
	info, err := os.Stat(probe)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o666), info.Mode().Perm(), "the access list has no effect")
	require.NoError(t, os.Remove(probe))
}

func TestSSHRunner_ReceivesForTheUserAlone(t *testing.T) {
	// The files that stdin waits in are the user's alone from the start,
	// whatever the directory gives its new files.
	const first, rest = "the first part, ", "and the rest\n"
	eachRemoteSh(t, func(t *testing.T, rm *remote) {
		for _, where := range []string{".jj", "temp"} {
			t.Run(where, func(t *testing.T) {
				dir := t.TempDir()
				if where == ".jj" {
					t.Setenv("TMPDIR", t.TempDir())
					dir = filepath.Join(rm.repo, ".jj")
					mkdirs(t, rm.repo, ".jj")
					defer os.RemoveAll(dir)
				} else {
					t.Setenv("TMPDIR", dir)
				}
				setDefaultACL(t, dir)

				cmd := exec.Command("sh", "-c", rm.r.receiveScript(first+rest)+"exec cat")
				var out, stderr strings.Builder
				cmd.Stdout, cmd.Stderr = &out, &stderr
				stdin, err := cmd.StdinPipe()
				require.NoError(t, err)
				require.NoError(t, cmd.Start())
				_, err = io.WriteString(stdin, first)
				require.NoError(t, err)

				// Both are there, and the first part is in one of them.
				var modes []os.FileMode
				assert.Eventually(t, func() bool {
					modes = nil
					var size int64
					entries, err := os.ReadDir(dir)
					if err != nil {
						return false
					}
					for _, e := range entries {
						if info, err := e.Info(); err == nil {
							modes = append(modes, info.Mode().Perm())
							size += info.Size()
						}
					}
					return len(modes) == 2 && size == int64(len(first))
				}, 10*time.Second, 5*time.Millisecond)
				for _, m := range modes {
					assert.Equal(t, os.FileMode(0o600), m)
				}

				_, err = io.WriteString(stdin, rest)
				require.NoError(t, err)
				require.NoError(t, stdin.Close())
				require.NoError(t, cmd.Wait(), stderr.String())
				assert.Equal(t, first+rest, out.String())
				assert.Empty(t, received(t, rm))
			})
		}
	})
}
