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

	// Resolve once — either dir might sit under a symlink (macOS /tmp →
	// /private/tmp). All per-file containment checks are against these.
	resolvedRight, err := filepath.EvalSymlinks(rightDir)
	if err != nil {
		return fmt.Errorf("resolve $right: %w", err)
	}
	resolvedLeft, err := filepath.EvalSymlinks(leftDir)
	if err != nil {
		return fmt.Errorf("resolve $left: %w", err)
	}

	for _, f := range spec.Files {
		// Reject escapes. Paths come from our own frontend (trusted boundary)
		// but the spec file sat in /tmp between write and read — defense in
		// depth against a local attacker racing the tmpfile. IsLocal refuses
		// an absolute path, one that climbs out once cleaned, and on Windows
		// a rooted (`\x`) or drive-relative (`C:x`) one too, which IsAbs
		// lets through.
		if !filepath.IsLocal(f.Path) {
			return fmt.Errorf("path escape: %q", f.Path)
		}
		clean := filepath.Clean(f.Path)

		right := filepath.Join(rightDir, clean)

		// Symlink escape: jj materializes tracked symlinks into $right as
		// real symlinks. A tracked `link → /etc/passwd` becomes a symlink in
		// $right, and writing through it lands outside $right. Same pattern
		// as local.go:WriteFile. This parent check covers `a/link/b.go`
		// where `link → /`, for every action. A symlink at the leaf itself
		// (`a/link.go` where `link.go → /etc/passwd`) only endangers `write`,
		// which refuses it below: `delete` and `revert` replace the leaf
		// without following it (os.Remove unlinks the link, not its target).
		if err := parentWithin(right, resolvedRight, "$right"); err != nil {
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
			// the way would make it read from wherever that link points. The
			// leaf may be a symlink — copyPreserve restores it as one.
			if err := parentWithin(left, resolvedLeft, "$left"); err != nil {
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

// parentWithin verifies target's directories resolve inside root, following
// any symlinks among them; name labels root in the error. root must already
// be EvalSymlinks-resolved (callers resolve once, check per file).
func parentWithin(target, root, name string) error {
	// The NEAREST EXISTING ancestor decides where the write lands: the
	// directories below it don't exist yet, and MkdirAll creates them under
	// it. A missing parent alone proves nothing — for `link/new/f` with
	// `link → /elsewhere`, `link/new` is missing and MkdirAll follows `link`.
	// (A missing parent is otherwise normal: the D+none case where the whole
	// dir was deleted.) A dangling symlink on the way also reads as missing;
	// MkdirAll then refuses it, since it exists and isn't a directory.
	dir := filepath.Dir(target)
	resolved, err := filepath.EvalSymlinks(dir)
	for os.IsNotExist(err) && filepath.Dir(dir) != dir {
		dir = filepath.Dir(dir)
		resolved, err = filepath.EvalSymlinks(dir)
	}
	if err != nil {
		return err
	}
	sep := string(filepath.Separator)
	if resolved != root && !strings.HasPrefix(resolved+sep, root+sep) {
		return fmt.Errorf("parent escapes %s", name)
	}
	return nil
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
	// than written through it.
	if isSymlink(dst) {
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
