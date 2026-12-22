package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCopyOver(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
	require.NoError(t, os.WriteFile(src, []byte("new\r\n\xff"), 0o600))
	require.NoError(t, os.WriteFile(dst, []byte("a much longer old content"), 0o640))
	require.NoError(t, os.Chmod(dst, 0o640)) // WriteFile's mode is masked by the umask
	require.NoError(t, copyOver(src, dst))
	got, err := os.ReadFile(dst)
	require.NoError(t, err)
	assert.Equal(t, "new\r\n\xff", string(got))
	if runtime.GOOS != "windows" { // Windows keeps only a read-only flag, which Go reports as 0444 or 0666
		fi, _ := os.Stat(dst)
		assert.Equal(t, os.FileMode(0o640), fi.Mode().Perm())
	}

	assert.Error(t, copyOver(src, filepath.Join(dir, "missing")), "jj creates $output; anything else is a mistake")
	assert.NoFileExists(t, filepath.Join(dir, "missing"))
	assert.Error(t, copyOver(src, dir))
	link := filepath.Join(dir, "link")
	require.NoError(t, os.Symlink(dst, link))
	assert.Error(t, copyOver(src, link))
	assert.Error(t, copyOver(filepath.Join(dir, "nope"), dst))
}

// A symlink put at the target after the caller's check must not be written
// through: the truncate would empty whatever it points at.
func TestRewriteChecked_RefusesFileReplacedSinceCheck(t *testing.T) {
	dir := t.TempDir()
	dst, other := filepath.Join(dir, "dst"), filepath.Join(dir, "other")
	require.NoError(t, os.WriteFile(dst, []byte("old"), 0o644))
	require.NoError(t, os.WriteFile(other, []byte("keep me"), 0o644))
	fi, err := os.Lstat(dst)
	require.NoError(t, err)
	// What the target looked like at the check; now a link stands there.
	require.NoError(t, os.Remove(dst))
	if err := os.Symlink(other, dst); err != nil {
		t.Skip("symlinks unavailable:", err)
	}

	f, err := rewriteChecked(dst, fi)
	if err == nil {
		f.Close()
	}
	assert.Error(t, err)
	got, err := os.ReadFile(other)
	require.NoError(t, err)
	assert.Equal(t, "keep me", string(got))

	// A link the check itself saw is refused up front.
	lfi, err := os.Lstat(dst)
	require.NoError(t, err)
	_, err = rewriteChecked(dst, lfi)
	assert.ErrorContains(t, err, "is a symlink")
}

func TestOpenForRewrite(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "f")
	f, existed, err := openForRewrite(p, 0o600)
	require.NoError(t, err)
	assert.False(t, existed)
	require.NoError(t, writeAndClose(f, []byte("first, longer")))

	f, existed, err = openForRewrite(p, 0o600)
	require.NoError(t, err)
	assert.True(t, existed)
	require.NoError(t, writeAndClose(f, []byte("second")))
	got, err := os.ReadFile(p)
	require.NoError(t, err)
	assert.Equal(t, "second", string(got), "truncated, not overwritten in place")

	_, _, err = openForRewrite(dir, 0o600)
	assert.ErrorContains(t, err, "not a regular file")
}
