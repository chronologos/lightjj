package runner

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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

	f, err := RewriteChecked(dst, fi)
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
	_, err = RewriteChecked(dst, lfi)
	assert.ErrorContains(t, err, "is a symlink")
}

func TestOpenForRewrite(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "f")
	f, existed, err := OpenForRewrite(p, 0o600)
	require.NoError(t, err)
	assert.False(t, existed)
	require.NoError(t, WriteAndClose(f, []byte("first, longer")))

	f, existed, err = OpenForRewrite(p, 0o600)
	require.NoError(t, err)
	assert.True(t, existed)
	require.NoError(t, WriteAndClose(f, []byte("second")))
	got, err := os.ReadFile(p)
	require.NoError(t, err)
	assert.Equal(t, "second", string(got), "truncated, not overwritten in place")

	_, _, err = OpenForRewrite(dir, 0o600)
	assert.ErrorContains(t, err, "not a regular file")
}

func TestRewriteChecked_IrregularFile(t *testing.T) {
	// Windows reports files a sync client keeps as irregular; those are
	// opened like any other and held to the same identity check.
	p := filepath.Join(t.TempDir(), "f")
	require.NoError(t, os.WriteFile(p, []byte("old"), 0o644))
	fi, err := os.Lstat(p)
	require.NoError(t, err)

	_, err = RewriteChecked(p, irregularInfo{fi})
	assert.ErrorIs(t, err, errReplaced, "past the file-type check, then not the same file: only os's own FileInfo has an identity")
	got, err := os.ReadFile(p)
	require.NoError(t, err)
	assert.Equal(t, "old", string(got))
}

type irregularInfo struct{ os.FileInfo }

func (irregularInfo) Mode() os.FileMode { return os.ModeIrregular | 0o644 }
