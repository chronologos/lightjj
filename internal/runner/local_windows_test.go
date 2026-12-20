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

func TestCheckLocalName_Windows(t *testing.T) {
	// Every name Windows reads as something other than the working-copy file
	// it spells is refused, each with a message that says why. A colon is
	// refused as a colon even where filepath.Clean puts a `.` part in front
	// of the path, which would otherwise read as a trailing period.
	for _, c := range []struct{ path, want string }{
		{`src\a.go:x`, "colon"},
		{`a.go::$DATA`, "colon"},
		{`aa:b\c`, "colon"},
		{`..:x`, "colon"},
		{`nul`, `"nul" is a device name`},
		{`src\con`, `"con" is a device name`},
		{`COM1\x`, `"COM1" is a device name`},
		{`src\a.go.`, "trailing space or period"},
		{`src \a.go`, "trailing space or period"},
		{`.. \x`, "trailing space or period"},
		{`...`, "trailing space or period"},
	} {
		err := CheckLocalName(c.path)
		if assert.Error(t, err, c.path) {
			assert.Contains(t, err.Error(), "invalid path", c.path)
			assert.Contains(t, err.Error(), c.want, c.path)
		}
	}
	for _, p := range []string{`a.go`, `src\a.go`, `..data\x`, `..x`, `null`, `nul_x\a`, `.gitignore`} {
		assert.NoError(t, CheckLocalName(p), p)
	}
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

func TestLocalRunner_WriteFile_RefusesNamesWindowsTrims(t *testing.T) {
	// Windows drops a trailing space or period from a name, so a path spelled
	// with one can name another entry than the one it spells. Such a save is
	// refused before anything is created, and nothing is written anywhere.
	dir := t.TempDir()
	mkdirs(t, dir, "x")
	keep := filepath.Join(dir, "x", "probe")
	require.NoError(t, os.WriteFile(keep, []byte("keep"), 0o644))
	r := &LocalRunner{RepoDir: dir}

	for _, p := range []string{
		`x\probe.`, `x\probe `, `x\new.`, `x\new `,
		`x \probe`, `x.\probe`, `x \new`, `x.\new`,
		`...\probe`, `.. \probe`,
	} {
		err := r.WriteFile(context.Background(), p, []byte("x"))
		if assert.Error(t, err, p) {
			assert.Contains(t, err.Error(), "trailing space or period", p)
		}
	}
	got, err := os.ReadFile(keep)
	require.NoError(t, err)
	assert.Equal(t, "keep", string(got))
	for _, d := range []string{dir, filepath.Join(dir, "x")} {
		entries, err := os.ReadDir(d)
		require.NoError(t, err)
		assert.Len(t, entries, 1, "nothing new may be in %s", d)
	}
}

func TestLocalRunner_WriteFile_RefusesAJunctionAsTheFile(t *testing.T) {
	// The file itself may not be a link of any kind, even one to a harmless
	// place: the entry the write opens must be the entry its name names.
	dir := t.TempDir()
	mkdirs(t, dir, "src", "docs")
	out, err := exec.Command("cmd", "/c", "mklink", "/J", filepath.Join(dir, "src", "j"), filepath.Join(dir, "docs")).CombinedOutput()
	require.NoError(t, err, string(out))
	r := &LocalRunner{RepoDir: dir}

	err = r.WriteFile(context.Background(), filepath.Join("src", "j"), []byte("x"))
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "cannot write to a link")
	}
	entries, err := os.ReadDir(filepath.Join(dir, "docs"))
	require.NoError(t, err)
	assert.Empty(t, entries)
}
