package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func init() {
	otherNames = shortName
	literalName = func(path string) string { return `\\?\` + path }
}

// shortName returns the other name Windows keeps for path, if it keeps one
// that differs.
func shortName(path string) []string {
	long, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil
	}
	buf := make([]uint16, syscall.MAX_PATH)
	n, err := syscall.GetShortPathName(long, &buf[0], uint32(len(buf)))
	if err != nil || n == 0 || int(n) > len(buf) {
		return nil
	}
	short := filepath.Base(syscall.UTF16ToString(buf[:n]))
	if short == filepath.Base(path) {
		return nil
	}
	return []string{short}
}

func TestLocalRunner_WriteFile_RefusesNamesThatAreNotFiles(t *testing.T) {
	// A name with a colon is a stream inside another file, and NUL is a
	// device. Neither is a working-copy file, and refusing one may leave
	// nothing behind.
	dir := t.TempDir()
	mkdirs(t, dir, "plain")
	r := &LocalRunner{RepoDir: dir}

	for _, p := range []string{`plain\notes.txt:extra`, `plain\nul`, `nul`} {
		err := r.WriteFile(context.Background(), p, []byte("x"))
		require.Error(t, err, p)
		assert.Contains(t, err.Error(), "invalid path")
	}
	entries, err := os.ReadDir(filepath.Join(dir, "plain"))
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestLocalRunner_WriteFile_RefusesAJunctionOnTheWay(t *testing.T) {
	// A junction leads somewhere the walk never went, so a write may not go
	// through one, even where it leads somewhere harmless.
	dir := t.TempDir()
	mkdirs(t, dir, ".git/hooks", "src", "docs")
	r := &LocalRunner{RepoDir: dir}
	for _, j := range []struct{ name, to string }{
		{filepath.Join("src", "j"), filepath.Join(".git", "hooks")},
		{filepath.Join("src", "k"), "docs"},
	} {
		out, err := exec.Command("cmd", "/c", "mklink", "/J", filepath.Join(dir, j.name), filepath.Join(dir, j.to)).CombinedOutput()
		require.NoError(t, err, string(out))
		p := filepath.Join(j.name, "probe")
		require.Error(t, r.WriteFile(context.Background(), p, []byte("x")), p)
		_, statErr := os.Lstat(filepath.Join(dir, j.to, "probe"))
		assert.True(t, os.IsNotExist(statErr), "nothing may be written in %s", j.to)
	}
}
