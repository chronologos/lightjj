package runner

import (
	"errors"
	"fmt"
	"os"
)

// Replacing the contents of a file that was looked at first. A path can name
// another file by the time it is opened, so these hold the open file to the
// one the caller checked before they empty it. LocalRunner.WriteFile uses
// them, and so do cmd/lightjj's writes into jj's temp dirs.

// errReplaced is RewriteChecked's refusal when path names another file than
// the one the caller looked at.
var errReplaced = errors.New("was replaced while being written")

// openFile is os.OpenFile; a var so tests can change the path just before
// RewriteChecked opens it.
var openFile = os.OpenFile

// OpenForRewrite opens path to take new content: a regular file there is
// truncated in place (its inode, and so its mode, kept), and with nothing
// there a file is created with perm. Anything else is refused, a symlink above
// all: the truncate and the write would land on whatever it points at.
// existed reports which case it was.
func OpenForRewrite(path string, perm os.FileMode) (f *os.File, existed bool, err error) {
	fi, err := os.Lstat(path)
	if os.IsNotExist(err) {
		// O_EXCL: a link that appears here after the Lstat is refused, not
		// followed.
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
		return f, false, err
	}
	if err != nil {
		return nil, false, err
	}
	f, err = RewriteChecked(path, fi)
	return f, true, err
}

// RewriteChecked opens the regular file at path, which the caller's Lstat
// reported as fi, for writing, and truncates it. It refuses when path no
// longer names that file, so a symlink put in its place after the Lstat is
// never written through. The open itself writes nothing (no O_TRUNC); the
// truncate goes through the handle once it is known to be fi's file. This is
// what O_NOFOLLOW does at the open, which Go offers only on Unix.
func RewriteChecked(path string, fi os.FileInfo) (*os.File, error) {
	if fi.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s is a symlink", path)
	}
	// ModeIrregular: Windows reports a file kept by a sync client or a
	// container layer so, and it takes a write like any other.
	if fi.Mode()&(os.ModeType&^os.ModeIrregular) != 0 {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	f, err := openFile(path, os.O_WRONLY, 0)
	if err != nil {
		return nil, err
	}
	got, err := f.Stat()
	if err == nil && !os.SameFile(fi, got) {
		err = fmt.Errorf("%s %w", path, errReplaced)
	}
	if err == nil {
		err = f.Truncate(0)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// WriteAndClose writes data to f and closes it, reporting the first error.
// Close can fail on fsync (disk full, NFS): swallowing that would let a
// truncated file look written.
func WriteAndClose(f *os.File, data []byte) error {
	_, err := f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
