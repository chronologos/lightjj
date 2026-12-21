package main

// Diff-editor re-entry. When the server handles POST /api/split-hunks it
// invokes `jj split --tool lightjj-hunks --config-file <tmp.toml>`. jj then
// materializes $left/$right and re-invokes THIS BINARY as:
//
//   lightjj --apply-hunks=<spec.json> $left $right
//
// main() sees the --apply-hunks flag is non-empty, calls applyHunkSpec,
// and exits — no server startup. The spec was synthesized by the frontend
// (hunk-apply.ts); this file is a dumb writer. All patching logic stays in
// TS where diff-parser lives.

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/chronologos/lightjj/internal/runner"
)

type hunkSpecFile struct {
	Path    string `json:"path"`
	Action  string `json:"action"`            // write | revert | delete
	Content string `json:"content,omitempty"` // write only
}

type hunkSpec struct {
	Files []hunkSpecFile `json:"files"`
}

func applyHunkSpec(specPath, leftDir, rightDir string) error {
	raw, err := os.ReadFile(specPath)
	if err != nil {
		return fmt.Errorf("read spec: %w", err)
	}
	var spec hunkSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return fmt.Errorf("parse spec: %w", err)
	}

	// Deletes run first. A path the commit turned from a link or a file into
	// a directory (or back) is two entries in jj's diff, the old path's and
	// the new one's beneath it, listed in path order: `d` (a link) before
	// `d/g.txt`. Left out whole, that is a revert of `d` and a delete of
	// `d/g.txt`, and the revert can only put `d` back once the directory is
	// gone (a delete removes the directories it empties, `d/a` too for
	// `d/a/b.txt`). Run in the other order, a delete never needs anything a
	// revert or write creates, and a revert or write never needs a path a
	// delete removes (each names a different path, a tree can't hold both a
	// path and one beneath it, and both create the directories they need).
	files := make([]hunkSpecFile, 0, len(spec.Files))
	for _, f := range spec.Files {
		if f.Action == "delete" {
			files = append(files, f)
		}
	}
	for _, f := range spec.Files {
		if f.Action != "delete" {
			files = append(files, f)
		}
	}

	for _, f := range files {
		// Reject escapes. Paths come from our own frontend (trusted boundary)
		// but the spec file sat in /tmp between write and read — defense in
		// depth against a local attacker racing the tmpfile. IsLocal refuses
		// an absolute path, one that climbs out once cleaned, and on Windows
		// a rooted (`\x`) or drive-relative (`C:x`) one too, which IsAbs
		// lets through.
		// "." (also "./" and "a/..", which IsLocal accepts) names $right
		// itself, which no action may replace. CheckLocalName (IsLocal, plus
		// on Windows the names it would read as another: "..." or ". " is
		// $right too, once Windows trims the trailing periods and spaces)
		// refuses the rest, as it does for the server's file writes.
		clean := filepath.Clean(f.Path)
		if err := runner.CheckLocalName(f.Path); err != nil || clean == "." {
			return fmt.Errorf("path escape: %q", f.Path)
		}

		right := filepath.Join(rightDir, clean)

		// Symlink escape: jj materializes tracked symlinks into $right as
		// real symlinks. A tracked `link → /etc/passwd` becomes a symlink in
		// $right, and writing through it lands outside $right. Same pattern
		// as local.go:WriteFile. This parent check covers `a/link/b.go`
		// where `link → /`, for every action. A symlink at the leaf itself
		// (`a/link.go` where `link.go → /etc/passwd`) only endangers `write`,
		// which refuses it below: `delete` and `revert` replace the leaf
		// without following it (os.Remove unlinks the link, not its target).
		if err := parentsAreDirs(rightDir, clean, "$right"); err != nil {
			return fmt.Errorf("%s: %w", f.Path, err)
		}

		switch f.Action {
		case "write":
			// A link has one hunk (its target text), so no partial selection
			// writes one; this refusal is the guard, not a path real specs take.
			if isSymlink(right) {
				return fmt.Errorf("%s: target is a symlink", f.Path)
			}
			// $right/path exists (jj materialized the current tree) —
			// os.WriteFile truncates the inode, preserving its mode bits.
			// Verified: mode arg to WriteFile is ignored when file exists.
			// MkdirAll is defensive for the A+some case where we're writing
			// a partial new file — but jj materialized the full file in
			// $right already, so the dir exists. Keeping MkdirAll anyway:
			// cheap, and makes this function correct for direct tests that
			// don't mimic jj's full materialization.
			if err := os.MkdirAll(filepath.Dir(right), 0755); err != nil {
				return fmt.Errorf("mkdir for %s: %w", f.Path, err)
			}
			if err := os.WriteFile(right, []byte(f.Content), 0644); err != nil {
				return fmt.Errorf("write %s: %w", f.Path, err)
			}

		case "revert":
			// cp $left/path → $right/path. $right may lack the file (D+none
			// case: undo a deletion — jj removed it from $right). Preserve
			// $left's mode since we might be CREATING the target.
			left := filepath.Join(leftDir, clean)
			// The read must stay inside $left too: a symlinked directory on
			// the way would make it read from wherever that link points (and
			// from a file that isn't the tree's: a tree holding a link at `d`
			// holds nothing at `d/f`). The leaf may be a symlink —
			// copyPreserve restores it as one.
			if err := parentsAreDirs(leftDir, clean, "$left"); err != nil {
				return fmt.Errorf("%s: %w", f.Path, err)
			}
			if err := copyPreserve(left, right); err != nil {
				return fmt.Errorf("revert %s: %w", f.Path, err)
			}

		case "delete":
			// A+none: don't add this file. jj put it in $right; we remove.
			// $left lacks it so revert isn't the right operation. A symlink
			// is removed itself; what it points at is untouched.
			if err := os.Remove(right); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("delete %s: %w", f.Path, err)
			}
			pruneEmptyParents(rightDir, clean)

		default:
			return fmt.Errorf("unknown action %q for %s", f.Action, f.Path)
		}
	}
	return nil
}

// isSymlink reports whether path itself is a symlink. Lstat, not Stat: we
// want to detect the link, not follow it.
func isSymlink(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.Mode()&os.ModeSymlink != 0
}

// parentsAreDirs verifies that every directory between root and the entry at
// rel (a clean, local path) that exists is a real directory: not a symlink,
// whether it points outside root or inside it. A tracked path never sits under
// a link (a tree holding a link at `d` holds nothing at `d/f`), so a link on
// the way only ever comes from a selection no tree can hold, like keeping a
// directory turned into a link while leaving out a deletion beneath it, and
// following it would read or write some other file: outside the repo, or
// another file of it. name labels root in the error.
//
// The directories from the first missing one down don't exist yet: MkdirAll
// creates them, under the last one checked, which is real. (A missing parent
// is normal: the D+none case where the whole directory was deleted.) Lstat
// reports a Windows junction as irregular, not a directory, so it is refused
// too.
func parentsAreDirs(root, rel, name string) error {
	parent := filepath.Dir(rel)
	if parent == "." {
		return nil
	}
	dir := root
	for _, part := range strings.Split(parent, string(filepath.Separator)) {
		dir = filepath.Join(dir, part)
		fi, err := os.Lstat(dir)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("a parent directory is a symlink in %s", name)
		}
		if !fi.IsDir() {
			return fmt.Errorf("a parent directory is not a directory in %s", name)
		}
	}
	return nil
}

// pruneEmptyParents removes the directories above rel that are left empty,
// deepest first, stopping at the first that still holds something and never
// removing root. A tree holds no empty directory, so jj reads $right the same
// without them, and one left behind would keep the entry a directory replaced
// from going back: a link or a file turned into `d/a/b.txt`, left out whole,
// is a delete of `d/a/b.txt` and a revert of `d`, which os.Remove can't clear
// while the empty `d/a` is still there. parentsAreDirs has checked that every
// directory on the way is real, and os.Remove never removes one that holds
// anything: a failure means the directory still holds something (any other
// error shows at the revert that needs it gone).
func pruneEmptyParents(root, rel string) {
	for dir := filepath.Dir(rel); dir != "."; dir = filepath.Dir(dir) {
		if os.Remove(filepath.Join(root, dir)) != nil {
			return
		}
	}
}

// copyPreserve restores $left's entry at src into dst. A symlink is restored
// AS a symlink: os.Open would follow it and commit the bytes of whatever it
// points at, even a file outside the repo, as a regular file in its place.
func copyPreserve(src, dst string) error {
	if fi, err := os.Lstat(src); err != nil {
		return err
	} else if fi.Mode()&os.ModeSymlink != 0 {
		return restoreSymlink(src, dst)
	}
	sf, err := os.Open(src)
	if err != nil {
		return err
	}
	defer sf.Close()

	fi, err := sf.Stat()
	if err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	// The commit may have turned this file into a symlink: remove the link
	// (not what it points at), so the file is created in its place rather
	// than written through it. Or into a directory, which the deletes before
	// this emptied and removed (applyHunkSpec runs them first, and they prune
	// the directories they empty), so os.Remove only finds one still here when
	// it holds a file the selection keeps, and refuses it.
	if fi, err := os.Lstat(dst); err == nil && (fi.Mode()&os.ModeSymlink != 0 || fi.IsDir()) {
		if err := os.Remove(dst); err != nil {
			return err
		}
	}
	// O_TRUNC: if dst exists (M+none — file present in both trees), truncate
	// keeps its mode, so it's set to $left's below; if not (D+none —
	// restoring, or the link just removed), O_CREATE uses fi.Mode(), and
	// O_EXCL refuses to follow a link that appeared there since.
	flags := os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	_, statErr := os.Lstat(dst)
	if statErr != nil {
		flags |= os.O_EXCL
	}
	df, err := os.OpenFile(dst, flags, fi.Mode())
	if err != nil {
		return err
	}
	// Reverting restores $left's mode too: the commit may have changed the
	// executable bit, and a file put back in $left's state must not carry that
	// change into the selected half (jj reads the bit back from $right).
	if statErr == nil {
		if err := df.Chmod(fi.Mode().Perm()); err != nil {
			df.Close()
			return err
		}
	}
	if _, err := io.Copy(df, sf); err != nil {
		df.Close()
		return err
	}
	// Close can fail on fsync (disk full, NFS). The bytes hit the page cache
	// during Copy so the common case is durable regardless — but swallowing
	// this would mean a full-disk write looks successful and jj commits a
	// truncated file.
	return df.Close()
}

// restoreSymlink recreates the link at src — its target text, unresolved — at
// dst, replacing what is there: a regular file (this commit turned the link
// into a file) or a link (this commit retargeted it). os.Remove unlinks a
// link without following it, and os.Symlink refuses an existing dst.
func restoreSymlink(src, dst string) error {
	target, err := os.Readlink(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	if err := os.Remove(dst); err != nil && !os.IsNotExist(err) {
		return err
	}
	return os.Symlink(target, dst)
}
