package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// Fixture builder: writes a mini $left/$right tree pair under t.TempDir().
// jj materializes only the CHANGED files into these dirs (not the whole
// repo tree), so fixtures are small.
type tree map[string]string // path → content; "" value = file absent

func mkTree(t *testing.T, root string, files tree) {
	t.Helper()
	// jj always creates $left/ and $right/ even when one side is empty
	// (D+none materializes an empty $right, A+none an empty $left). Tests
	// with only-absent files ({"f": ""}) still need the root to exist.
	if err := os.MkdirAll(root, 0755); err != nil {
		t.Fatal(err)
	}
	for path, content := range files {
		if content == "" {
			continue // "absent" sentinel — don't create
		}
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
}

func writeSpec(t *testing.T, files []hunkSpecFile) string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "spec-*.json")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := json.NewEncoder(f).Encode(hunkSpec{Files: files}); err != nil {
		t.Fatal(err)
	}
	return f.Name()
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

func assertAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected %s absent, got err=%v", path, err)
	}
}

// ─── Action × tree-shape decision table ──────────────────────────────────────
// Mirrors the TS planHunkSpec table but from the Go tool's perspective: given
// a spec action + the $left/$right shape jj would materialize, verify $right
// ends up in the expected state. This is the table a future reader checks
// when jj's materialization behavior changes.

func TestApplyHunkSpec_Actions(t *testing.T) {
	type row struct {
		name       string
		left       tree // what jj puts in $left
		right      tree // what jj puts in $right
		action     hunkSpecFile
		wantRight  string // expected $right/f content after; "" = absent
		wantAbsent bool
	}

	table := []row{
		{
			name:   "write M+some — overwrite $right with synthesized content",
			left:   tree{"f": "a\nb\nc\n"},
			right:  tree{"f": "a\nBB\nCC\n"},                                        // full change
			action: hunkSpecFile{Path: "f", Action: "write", Content: "a\nBB\nc\n"}, // partial: BB yes, CC no
			// The Go tool doesn't look at $left for `write` — content is
			// pre-synthesized by applyHunks() in TS. $left is there for `revert`.
			wantRight: "a\nBB\nc\n",
		},
		{
			name:      "revert M+none — cp $left → $right (both exist, overwrite)",
			left:      tree{"f": "old\n"},
			right:     tree{"f": "new\n"},
			action:    hunkSpecFile{Path: "f", Action: "revert"},
			wantRight: "old\n",
		},
		{
			name: "revert D+none — undo deletion: $right LACKS the file, $left has it",
			// This is the case where copyPreserve CREATES $right/f. Mode comes
			// from $left/f's stat — jj preserves the committed mode there.
			left:      tree{"f": "resurrected\n"},
			right:     tree{"f": ""}, // absent — jj materialized the deletion
			action:    hunkSpecFile{Path: "f", Action: "revert"},
			wantRight: "resurrected\n",
		},
		{
			name:       "delete A+none — don't add: $right has it, $left doesn't",
			left:       tree{"f": ""}, // absent — file is NEW
			right:      tree{"f": "brand-new\n"},
			action:     hunkSpecFile{Path: "f", Action: "delete"},
			wantAbsent: true,
		},
		{
			name: "delete is idempotent — already-absent doesn't error",
			// Shouldn't happen in practice (spec comes from our frontend which
			// only emits `delete` for A+none where $right HAS the file) but
			// os.IsNotExist guard makes re-runs safe.
			left:       tree{"f": ""},
			right:      tree{"f": ""},
			action:     hunkSpecFile{Path: "f", Action: "delete"},
			wantAbsent: true,
		},
	}

	for _, tc := range table {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			leftDir := filepath.Join(dir, "left")
			rightDir := filepath.Join(dir, "right")
			mkTree(t, leftDir, tc.left)
			mkTree(t, rightDir, tc.right)

			spec := writeSpec(t, []hunkSpecFile{tc.action})
			if err := applyHunkSpec(spec, leftDir, rightDir); err != nil {
				t.Fatalf("applyHunkSpec: %v", err)
			}

			target := filepath.Join(rightDir, "f")
			if tc.wantAbsent {
				assertAbsent(t, target)
			} else {
				if got := readFile(t, target); got != tc.wantRight {
					t.Errorf("$right/f\n got: %q\nwant: %q", got, tc.wantRight)
				}
			}
		})
	}
}

func TestApplyHunkSpec_Subdirs(t *testing.T) {
	// Paths preserve directory structure. jj materializes $left/src/x.go and
	// $right/src/x.go — not flattened. The MkdirAll in `write` and
	// copyPreserve handles the case where revert needs to CREATE src/ in
	// $right (whole-dir deletion being undone).
	dir := t.TempDir()
	leftDir := filepath.Join(dir, "left")
	rightDir := filepath.Join(dir, "right")
	mkTree(t, leftDir, tree{"src/a/b.go": "left\n"})
	// right has NO src/ dir at all — simulates "jj commit deleted src/a/b.go
	// and it was the only file in src/a/"
	os.MkdirAll(rightDir, 0755)

	spec := writeSpec(t, []hunkSpecFile{{Path: "src/a/b.go", Action: "revert"}})
	if err := applyHunkSpec(spec, leftDir, rightDir); err != nil {
		t.Fatalf("applyHunkSpec: %v", err)
	}
	if got := readFile(t, filepath.Join(rightDir, "src/a/b.go")); got != "left\n" {
		t.Errorf("got %q", got)
	}
}

func TestApplyHunkSpec_RevertPreservesMode_Create(t *testing.T) {
	// The CREATE path (D+none — file absent in $right, copyPreserve makes
	// it). O_CREATE uses fi.Mode() from $left's stat. If that arg were
	// dropped, restored executables lose +x — jj commits a script that
	// won't run. TestApplyHunkSpec_PreservesMode covers the TRUNCATE path;
	// this covers the CREATE path.
	if runtime.GOOS == "windows" {
		t.Skip("no execute or group bits to preserve: Windows keeps only a read-only flag, which Go reports as 0444 or 0666")
	}
	dir := t.TempDir()
	leftDir := filepath.Join(dir, "left")
	rightDir := filepath.Join(dir, "right")
	os.MkdirAll(leftDir, 0755)
	os.MkdirAll(rightDir, 0755)
	leftFile := filepath.Join(leftDir, "run.sh")
	os.WriteFile(leftFile, []byte("#!/bin/sh\n"), 0755)
	// An unusual mode, so a hard-coded 0755 (or 0644) in the code can't
	// pass by coinciding with the fixture. Chmod isn't masked by the umask.
	if err := os.Chmod(leftFile, 0750); err != nil {
		t.Fatal(err)
	}
	// $right intentionally has no run.sh — commit deleted it

	spec := writeSpec(t, []hunkSpecFile{{Path: "run.sh", Action: "revert"}})
	if err := applyHunkSpec(spec, leftDir, rightDir); err != nil {
		t.Fatal(err)
	}

	fi, err := os.Stat(filepath.Join(rightDir, "run.sh"))
	if err != nil {
		t.Fatal(err)
	}
	// O_CREATE's mode is masked by the umask; want 0750 under it.
	if want := 0750 & umaskedPerm(t); fi.Mode().Perm() != want {
		t.Errorf("mode = %v, want %v ($left's 0750 under the umask; O_CREATE should use $left's mode)", fi.Mode().Perm(), want)
	}
}

func TestApplyHunkSpec_RevertRestoresMode_Truncate(t *testing.T) {
	// The TRUNCATE path (M+none) when the commit also changed the mode: the
	// file is rejected whole, so $right must get $left's mode back with its
	// content. Truncating alone kept $right's, and jj committed the new
	// executable bit in the selected half (jj 0.40, 0.48).
	if runtime.GOOS == "windows" {
		t.Skip("no execute bit: Windows keeps only a read-only flag")
	}
	for _, c := range []struct {
		name        string
		left, right os.FileMode
	}{
		{"made executable", 0644, 0755},
		{"made not executable", 0755, 0644},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			leftDir := filepath.Join(dir, "left")
			rightDir := filepath.Join(dir, "right")
			os.MkdirAll(leftDir, 0755)
			os.MkdirAll(rightDir, 0755)
			left, right := filepath.Join(leftDir, "x.sh"), filepath.Join(rightDir, "x.sh")
			os.WriteFile(left, []byte("old\n"), 0644)
			os.WriteFile(right, []byte("new\n"), 0644)
			if err := os.Chmod(left, c.left); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(right, c.right); err != nil {
				t.Fatal(err)
			}

			spec := writeSpec(t, []hunkSpecFile{{Path: "x.sh", Action: "revert"}})
			if err := applyHunkSpec(spec, leftDir, rightDir); err != nil {
				t.Fatal(err)
			}

			fi, err := os.Stat(right)
			if err != nil {
				t.Fatal(err)
			}
			if fi.Mode().Perm() != c.left {
				t.Errorf("mode = %v, want $left's %v", fi.Mode().Perm(), c.left)
			}
			if got := readFile(t, right); got != "old\n" {
				t.Errorf("content = %q", got)
			}
		})
	}
}

// umaskedPerm returns the permission bits a file created with 0777 actually
// gets, i.e. 0777 with the process umask cleared. Probing with a file keeps
// the test portable (no syscall.Umask, which would also race other tests).
func umaskedPerm(t *testing.T) os.FileMode {
	t.Helper()
	probe := filepath.Join(t.TempDir(), "probe")
	f, err := os.OpenFile(probe, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0777)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	fi, err := os.Stat(probe)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

func TestApplyHunkSpec_SymlinkEscape(t *testing.T) {
	// jj materializes tracked symlinks into $right as real symlinks. A
	// tracked `link → /tmp/escape` becomes a real link; WriteFile follows.
	// The containment checks reject before the write.
	dir := t.TempDir()
	rightDir := filepath.Join(dir, "right")
	os.MkdirAll(rightDir, 0755)

	escapeDir := t.TempDir()
	escapeTarget := filepath.Join(escapeDir, "victim")
	os.WriteFile(escapeTarget, []byte("original"), 0644)

	t.Run("leaf symlink", func(t *testing.T) {
		os.Symlink(escapeTarget, filepath.Join(rightDir, "leaf"))
		spec := writeSpec(t, []hunkSpecFile{{Path: "leaf", Action: "write", Content: "pwned"}})
		err := applyHunkSpec(spec, dir, rightDir)
		if err == nil {
			t.Fatal("expected symlink error")
		}
		if got, _ := os.ReadFile(escapeTarget); string(got) != "original" {
			t.Fatalf("escape target was modified: %q", got)
		}
	})

	t.Run("parent-dir symlink", func(t *testing.T) {
		os.Symlink(escapeDir, filepath.Join(rightDir, "linkdir"))
		spec := writeSpec(t, []hunkSpecFile{{Path: "linkdir/victim", Action: "write", Content: "pwned"}})
		err := applyHunkSpec(spec, dir, rightDir)
		if err == nil {
			t.Fatal("expected parent-escape error")
		}
		if got, _ := os.ReadFile(escapeTarget); string(got) != "original" {
			t.Fatalf("escape target was modified: %q", got)
		}
	})

	// The symlink is a GRANDparent and the directory below it doesn't exist
	// yet: the parent is missing, and MkdirAll would follow the link to create
	// it outside $right. Both actions that create directories.
	t.Run("symlinked ancestor of a missing directory", func(t *testing.T) {
		for _, action := range []string{"write", "revert"} {
			// A fresh pair per action, so neither leaves anything the other's
			// check would catch instead of its own.
			dir := t.TempDir()
			leftDir, rightDir := filepath.Join(dir, "left"), filepath.Join(dir, "right")
			mkTree(t, leftDir, tree{"ancestor/newsub/f": "from-left"})
			mkTree(t, rightDir, tree{})
			escapeDir := t.TempDir()
			os.Symlink(escapeDir, filepath.Join(rightDir, "ancestor"))
			spec := writeSpec(t, []hunkSpecFile{{Path: "ancestor/newsub/f", Action: action, Content: "pwned"}})
			if err := applyHunkSpec(spec, leftDir, rightDir); err == nil {
				t.Errorf("%s: expected parent-escape error", action)
			}
			assertAbsent(t, filepath.Join(escapeDir, "newsub"))
		}
	})

	// The read side of revert: a symlinked directory in $left must not make
	// it copy a file from outside $left into $right.
	t.Run("revert through a symlinked directory in $left", func(t *testing.T) {
		dir := t.TempDir()
		leftDir, rightDir := filepath.Join(dir, "left"), filepath.Join(dir, "right")
		mkTree(t, leftDir, tree{})
		mkTree(t, rightDir, tree{"d/other": "x"})
		outside := t.TempDir()
		os.WriteFile(filepath.Join(outside, "f"), []byte("outside the repo"), 0644)
		os.Symlink(outside, filepath.Join(leftDir, "d"))
		spec := writeSpec(t, []hunkSpecFile{{Path: "d/f", Action: "revert"}})
		if err := applyHunkSpec(spec, leftDir, rightDir); err == nil {
			t.Error("expected parent-escape error")
		}
		assertAbsent(t, filepath.Join(rightDir, "d", "f"))
	})

	// A link that stays inside $left is refused too: a tree holding a link at
	// `d` holds nothing at `d/f`, so reading through it would put another
	// file's content (real/f's) at d/f.
	t.Run("revert through a symlinked directory inside $left", func(t *testing.T) {
		dir := t.TempDir()
		leftDir, rightDir := filepath.Join(dir, "left"), filepath.Join(dir, "right")
		mkTree(t, leftDir, tree{"real/f": "from-left"})
		mkTree(t, rightDir, tree{"d/other": "x"})
		os.Symlink("real", filepath.Join(leftDir, "d"))
		spec := writeSpec(t, []hunkSpecFile{{Path: "d/f", Action: "revert"}})
		if err := applyHunkSpec(spec, leftDir, rightDir); err == nil {
			t.Error("expected a parent-symlink error")
		}
		assertAbsent(t, filepath.Join(rightDir, "d", "f"))
	})
}

// A link among a path's parents that points inside $right is refused like one
// that points out of it. The selection that reaches it is one no tree can
// hold: the commit turned directory d into a link to x, and the review keeps
// the link but leaves out the deletion of d/g.txt. Followed, the revert would
// write d/g.txt's old content into x/g.txt, a file of the selected half.
func TestApplyHunkSpec_SymlinkParentInsideRight(t *testing.T) {
	for _, action := range []string{"revert", "write", "delete"} {
		t.Run(action, func(t *testing.T) {
			dir := t.TempDir()
			leftDir, rightDir := filepath.Join(dir, "left"), filepath.Join(dir, "right")
			mkTree(t, leftDir, tree{"d/g.txt": "old d/g\n"})
			mkTree(t, rightDir, tree{"x/g.txt": "x g\n"})
			if err := os.Symlink("x", filepath.Join(rightDir, "d")); err != nil {
				t.Skip("symlinks unavailable:", err)
			}
			spec := writeSpec(t, []hunkSpecFile{{Path: "d/g.txt", Action: action, Content: "written\n"}})
			if err := applyHunkSpec(spec, leftDir, rightDir); err == nil {
				t.Fatal("expected a parent-symlink error")
			}
			if got := readFile(t, filepath.Join(rightDir, "x", "g.txt")); got != "x g\n" {
				t.Errorf("x/g.txt = %q, written through the link", got)
			}
		})
	}
}

// The commit turned a path from one kind into another, with a path beneath it
// (a link or a file into a directory, or the reverse), and the review leaves
// both entries out. jj lists them in path order, the shallower first; the
// deletes have to run before the revert can put the old entry back.
func TestApplyHunkSpec_KindChangeLeftOut(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(t *testing.T, leftDir, rightDir string)
		spec  []hunkSpecFile
		check func(t *testing.T, rightDir string)
	}{
		{"link turned into a directory", func(t *testing.T, l, r string) {
			if err := os.Symlink("target", filepath.Join(l, "d")); err != nil {
				t.Skip("symlinks unavailable:", err)
			}
			mkTree(t, r, tree{"d/g.txt": "new\n", "d/h.txt": "new\n"})
		}, []hunkSpecFile{{Path: "d", Action: "revert"}, {Path: "d/g.txt", Action: "delete"}, {Path: "d/h.txt", Action: "delete"}},
			func(t *testing.T, r string) {
				if got, err := os.Readlink(filepath.Join(r, "d")); err != nil || got != "target" {
					t.Errorf("d → %q (%v), want the link back", got, err)
				}
			}},
		{"file turned into a directory", func(t *testing.T, l, r string) {
			mkTree(t, l, tree{"f": "a file\n"})
			mkTree(t, r, tree{"f/x": "new\n"})
		}, []hunkSpecFile{{Path: "f", Action: "revert"}, {Path: "f/x", Action: "delete"}},
			func(t *testing.T, r string) {
				if got := readFile(t, filepath.Join(r, "f")); got != "a file\n" {
					t.Errorf("f = %q", got)
				}
			}},
		// The new directory holds a subdirectory: the deletes remove the
		// directories they empty, so the old entry can go back.
		{"link turned into a directory with a subdirectory", func(t *testing.T, l, r string) {
			if err := os.Symlink("target", filepath.Join(l, "d")); err != nil {
				t.Skip("symlinks unavailable:", err)
			}
			mkTree(t, r, tree{"d/a/b/g.txt": "new\n", "d/h.txt": "new\n"})
		}, []hunkSpecFile{{Path: "d", Action: "revert"}, {Path: "d/a/b/g.txt", Action: "delete"}, {Path: "d/h.txt", Action: "delete"}},
			func(t *testing.T, r string) {
				if got, err := os.Readlink(filepath.Join(r, "d")); err != nil || got != "target" {
					t.Errorf("d → %q (%v), want the link back", got, err)
				}
			}},
		{"file turned into a directory with a subdirectory", func(t *testing.T, l, r string) {
			mkTree(t, l, tree{"f": "a file\n"})
			mkTree(t, r, tree{"f/a/x": "new\n"})
		}, []hunkSpecFile{{Path: "f", Action: "revert"}, {Path: "f/a/x", Action: "delete"}},
			func(t *testing.T, r string) {
				if got := readFile(t, filepath.Join(r, "f")); got != "a file\n" {
					t.Errorf("f = %q", got)
				}
			}},
		// A rename up into a directory's place, and one down beneath a file's.
		{"rename of a/b to a, left out", func(t *testing.T, l, r string) {
			mkTree(t, l, tree{"a/b": "old\n"})
			mkTree(t, r, tree{"a": "old\n"})
		}, []hunkSpecFile{{Path: "a/b", Action: "revert"}, {Path: "a", Action: "delete"}},
			func(t *testing.T, r string) {
				if got := readFile(t, filepath.Join(r, "a", "b")); got != "old\n" {
					t.Errorf("a/b = %q", got)
				}
			}},
		{"rename of a to a/b, left out", func(t *testing.T, l, r string) {
			mkTree(t, l, tree{"a": "old\n"})
			mkTree(t, r, tree{"a/b": "old\n"})
		}, []hunkSpecFile{{Path: "a", Action: "revert"}, {Path: "a/b", Action: "delete"}},
			func(t *testing.T, r string) {
				if got := readFile(t, filepath.Join(r, "a")); got != "old\n" {
					t.Errorf("a = %q", got)
				}
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			leftDir, rightDir := filepath.Join(dir, "left"), filepath.Join(dir, "right")
			mkTree(t, leftDir, tree{})
			mkTree(t, rightDir, tree{})
			c.setup(t, leftDir, rightDir)
			if err := applyHunkSpec(writeSpec(t, c.spec), leftDir, rightDir); err != nil {
				t.Fatal(err)
			}
			c.check(t, rightDir)
		})
	}

	// A file turned into a directory, the file left out but a file of the
	// directory kept: copyPreserve won't remove a directory that holds one.
	t.Run("file left out, a file of the directory kept", func(t *testing.T) {
		dir := t.TempDir()
		leftDir, rightDir := filepath.Join(dir, "left"), filepath.Join(dir, "right")
		mkTree(t, leftDir, tree{"f": "a file\n"})
		mkTree(t, rightDir, tree{"f/x": "new\n"})
		if err := applyHunkSpec(writeSpec(t, []hunkSpecFile{{Path: "f", Action: "revert"}}), leftDir, rightDir); err == nil {
			t.Fatal("expected the revert to be refused")
		}
		if got := readFile(t, filepath.Join(rightDir, "f", "x")); got != "new\n" {
			t.Errorf("f/x = %q", got)
		}
	})

	// Pruning stops at a directory that still holds something: a file kept
	// deeper down still refuses the revert, and stays.
	t.Run("file left out, a file of a subdirectory kept", func(t *testing.T) {
		dir := t.TempDir()
		leftDir, rightDir := filepath.Join(dir, "left"), filepath.Join(dir, "right")
		mkTree(t, leftDir, tree{"f": "a file\n"})
		mkTree(t, rightDir, tree{"f/a/x": "new\n", "f/a/y": "kept\n"})
		spec := []hunkSpecFile{{Path: "f", Action: "revert"}, {Path: "f/a/x", Action: "delete"}}
		if err := applyHunkSpec(writeSpec(t, spec), leftDir, rightDir); err == nil {
			t.Fatal("expected the revert to be refused")
		}
		if got := readFile(t, filepath.Join(rightDir, "f", "a", "y")); got != "kept\n" {
			t.Errorf("f/a/y = %q", got)
		}
	})

	// Leaving out the old entry but keeping a file of the new directory is a
	// selection no tree can hold: refused, and the kept file stays.
	t.Run("link left out, a file of the directory kept", func(t *testing.T) {
		dir := t.TempDir()
		leftDir, rightDir := filepath.Join(dir, "left"), filepath.Join(dir, "right")
		mkTree(t, leftDir, tree{})
		mkTree(t, rightDir, tree{"d/g.txt": "new\n"})
		if err := os.Symlink("target", filepath.Join(leftDir, "d")); err != nil {
			t.Skip("symlinks unavailable:", err)
		}
		if err := applyHunkSpec(writeSpec(t, []hunkSpecFile{{Path: "d", Action: "revert"}}), leftDir, rightDir); err == nil {
			t.Fatal("expected the revert to be refused")
		}
		if got := readFile(t, filepath.Join(rightDir, "d", "g.txt")); got != "new\n" {
			t.Errorf("d/g.txt = %q", got)
		}
	})
}

// A delete removes the directories it leaves empty, deepest first, and stops
// at one that still holds something. $right itself stays, even emptied.
func TestApplyHunkSpec_DeletePrunesEmptyDirs(t *testing.T) {
	dir := t.TempDir()
	leftDir, rightDir := filepath.Join(dir, "left"), filepath.Join(dir, "right")
	mkTree(t, leftDir, tree{})
	mkTree(t, rightDir, tree{"top.txt": "x\n", "a/b/c/gone.txt": "x\n", "a/keep.txt": "x\n"})
	spec := []hunkSpecFile{{Path: "a/b/c/gone.txt", Action: "delete"}, {Path: "top.txt", Action: "delete"}}
	if err := applyHunkSpec(writeSpec(t, spec), leftDir, rightDir); err != nil {
		t.Fatal(err)
	}
	assertAbsent(t, filepath.Join(rightDir, "a", "b"))
	if got := readFile(t, filepath.Join(rightDir, "a", "keep.txt")); got != "x\n" {
		t.Errorf("a/keep.txt = %q", got)
	}
	entries, err := os.ReadDir(rightDir)
	if err != nil {
		t.Fatal("$right:", err)
	}
	if len(entries) != 1 || entries[0].Name() != "a" {
		t.Errorf("$right holds %v, want only a", entries)
	}

	// Every file deleted: the prune empties the tree up to $right and stops
	// there. jj reads $right back as the selected half, so it must survive.
	dir = t.TempDir()
	leftDir, rightDir = filepath.Join(dir, "left"), filepath.Join(dir, "right")
	mkTree(t, leftDir, tree{})
	mkTree(t, rightDir, tree{"top.txt": "x\n", "a/b/gone.txt": "x\n", "a/keep.txt": "x\n"})
	spec = []hunkSpecFile{
		{Path: "a/b/gone.txt", Action: "delete"},
		{Path: "a/keep.txt", Action: "delete"},
		{Path: "top.txt", Action: "delete"},
	}
	if err := applyHunkSpec(writeSpec(t, spec), leftDir, rightDir); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(rightDir)
	if err != nil {
		t.Fatal("$right was removed:", err)
	}
	if !fi.IsDir() {
		t.Fatalf("$right is %v, want a directory", fi.Mode())
	}
	if entries, err := os.ReadDir(rightDir); err != nil || len(entries) != 0 {
		t.Errorf("$right holds %v (%v), want nothing", entries, err)
	}
}

func TestApplyHunkSpec_RevertSymlink(t *testing.T) {
	// The commit deleted a symlink (or turned it into a file) and the hunk
	// review keeps it: revert must put the LINK back, not the bytes of what
	// it points at — that would commit a file from outside the repo.
	outside := filepath.Join(t.TempDir(), "secret")
	os.WriteFile(outside, []byte("outside the repo"), 0644)

	for _, rightHas := range []string{"", "now a regular file\n"} {
		dir := t.TempDir()
		leftDir := filepath.Join(dir, "left")
		rightDir := filepath.Join(dir, "right")
		os.MkdirAll(leftDir, 0755)
		mkTree(t, rightDir, tree{"cfg": rightHas})
		os.Symlink(outside, filepath.Join(leftDir, "cfg"))

		spec := writeSpec(t, []hunkSpecFile{{Path: "cfg", Action: "revert"}})
		if err := applyHunkSpec(spec, leftDir, rightDir); err != nil {
			t.Fatalf("right %q: %v", rightHas, err)
		}
		fi, err := os.Lstat(filepath.Join(rightDir, "cfg"))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("right %q: cfg restored as %v, want a symlink", rightHas, fi.Mode())
		}
		if got, _ := os.Readlink(filepath.Join(rightDir, "cfg")); got != outside {
			t.Errorf("right %q: link target %q, want %q", rightHas, got, outside)
		}
	}
}

// A symlink in $right that the review leaves out: the commit added it,
// retargeted it, or turned a file into it. delete and revert replace the link
// itself, and never touch what it points at — the protection the write path's
// refusal gives, without refusing the split.
func TestApplyHunkSpec_SymlinkInRightLeftOut(t *testing.T) {
	for _, c := range []struct {
		name   string
		left   func(leftDir string) // $left's entry at "l"; nil = absent
		action string
		check  func(t *testing.T, right string)
		toDir  bool // the link points at the victim's directory, not the file
	}{
		{"added link, delete", nil, "delete", func(t *testing.T, right string) {
			if _, err := os.Lstat(right); !os.IsNotExist(err) {
				t.Fatalf("link still there: %v", err)
			}
		}, false},
		{"file turned into a link, revert", func(l string) {
			os.WriteFile(filepath.Join(l, "l"), []byte("a file\n"), 0644)
		}, "revert", func(t *testing.T, right string) {
			if fi, err := os.Lstat(right); err != nil || !fi.Mode().IsRegular() {
				t.Fatalf("l is not a regular file: %v", err)
			}
			if got := readFile(t, right); got != "a file\n" {
				t.Errorf("l = %q", got)
			}
		}, false},
		{"retargeted link, revert", func(l string) {
			os.Symlink("old-target", filepath.Join(l, "l"))
		}, "revert", func(t *testing.T, right string) {
			if got, err := os.Readlink(right); err != nil || got != "old-target" {
				t.Errorf("l → %q (%v), want old-target", got, err)
			}
		}, false},
		{"added link to a directory, delete", nil, "delete", func(t *testing.T, right string) {
			if _, err := os.Lstat(right); !os.IsNotExist(err) {
				t.Fatalf("link still there: %v", err)
			}
		}, true},
		{"file turned into a link to a directory, revert", func(l string) {
			os.WriteFile(filepath.Join(l, "l"), []byte("a file\n"), 0644)
		}, "revert", func(t *testing.T, right string) {
			if got := readFile(t, right); got != "a file\n" {
				t.Errorf("l = %q", got)
			}
		}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			leftDir, rightDir := filepath.Join(dir, "left"), filepath.Join(dir, "right")
			mkTree(t, leftDir, tree{})
			mkTree(t, rightDir, tree{})
			if c.left != nil {
				c.left(leftDir)
			}
			// $right's link points outside $right, at a file (or its
			// directory) that must survive with its content and mode.
			victim := filepath.Join(t.TempDir(), "victim")
			os.WriteFile(victim, []byte("original"), 0644)
			before, err := os.Stat(victim) // Windows reports 0666, not 0644
			if err != nil {
				t.Fatal(err)
			}
			target := victim
			if c.toDir {
				target = filepath.Dir(victim)
			}
			if err := os.Symlink(target, filepath.Join(rightDir, "l")); err != nil {
				t.Skip("symlinks unavailable:", err)
			}
			spec := writeSpec(t, []hunkSpecFile{{Path: "l", Action: c.action}})
			if err := applyHunkSpec(spec, leftDir, rightDir); err != nil {
				t.Fatal(err)
			}
			c.check(t, filepath.Join(rightDir, "l"))
			if got := readFile(t, victim); got != "original" {
				t.Errorf("link target modified: %q", got)
			}
			if fi, err := os.Stat(victim); err != nil || fi.Mode() != before.Mode() {
				t.Errorf("link target's mode changed: %v → %v (%v)", before.Mode(), fi.Mode(), err)
			}
		})
	}
}

func TestApplyHunkSpec_TSContract(t *testing.T) {
	// Cross-language JSON contract pin. The TS `SpecAction` union and Go
	// `hunkSpecFile` share JSON key names ONLY by convention (TS property
	// name == Go `json:"..."` tag). If either side renames (action→op,
	// content→body), Go tests that construct `hunkSpecFile` structs directly
	// still pass — the drift shows up at runtime as "unknown action".
	// This test feeds a TS-SHAPED literal JSON blob, the exact bytes
	// `JSON.stringify(resolvePlan(...))` produces.
	dir := t.TempDir()
	leftDir := filepath.Join(dir, "left")
	rightDir := filepath.Join(dir, "right")
	mkTree(t, leftDir, tree{"r.txt": "L\n"})
	mkTree(t, rightDir, tree{"w.txt": "OLD\n", "r.txt": "R\n", "d.txt": "X\n"})

	// Exact output shape of hunk-apply.ts resolvePlan — all three action
	// variants in one spec. If you change a key name in SpecAction, update
	// this literal AND the Go struct tag.
	tsShaped := `{"files":[` +
		`{"path":"w.txt","action":"write","content":"NEW\n"},` +
		`{"path":"r.txt","action":"revert"},` +
		`{"path":"d.txt","action":"delete"}]}`

	specPath := filepath.Join(t.TempDir(), "ts.json")
	os.WriteFile(specPath, []byte(tsShaped), 0600)

	if err := applyHunkSpec(specPath, leftDir, rightDir); err != nil {
		t.Fatalf("TS-shaped JSON failed: %v — SpecAction/hunkSpecFile key drift?", err)
	}
	if got := readFile(t, filepath.Join(rightDir, "w.txt")); got != "NEW\n" {
		t.Errorf("write: got %q", got)
	}
	if got := readFile(t, filepath.Join(rightDir, "r.txt")); got != "L\n" {
		t.Errorf("revert: got %q", got)
	}
	assertAbsent(t, filepath.Join(rightDir, "d.txt"))
}

func TestApplyHunkSpec_PreservesMode(t *testing.T) {
	// The O_TRUNC-preserves-mode behavior is the reason `write` doesn't
	// stat $right first. Verified empirically; pin it so a Go stdlib change
	// doesn't silently break executable bits on scripts.
	dir := t.TempDir()
	rightDir := filepath.Join(dir, "right")
	os.MkdirAll(rightDir, 0755)
	target := filepath.Join(rightDir, "script.sh")
	os.WriteFile(target, []byte("#!/bin/sh\necho old\n"), 0755)
	os.Chmod(target, 0755) // WriteFile's mode is masked by the umask

	spec := writeSpec(t, []hunkSpecFile{{
		Path: "script.sh", Action: "write", Content: "#!/bin/sh\necho new\n",
	}})
	if err := applyHunkSpec(spec, dir, rightDir); err != nil {
		t.Fatal(err)
	}

	fi, _ := os.Stat(target)
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0755 { // Windows keeps only a read-only flag, which Go reports as 0444 or 0666
		t.Errorf("mode = %v, want 0755", fi.Mode().Perm())
	}
	if got := readFile(t, target); got != "#!/bin/sh\necho new\n" {
		t.Errorf("content = %q", got)
	}
}

func TestApplyHunkSpec_PathEscape(t *testing.T) {
	// Spec file sits in /tmp between handler-write and jj-invoke. A local
	// attacker could swap it. We trust our own frontend but not the
	// filesystem gap.
	cases := []string{
		"../etc/passwd",
		"/etc/passwd",
		"a/../../etc/passwd",
		// $right itself: a revert would replace it with a file (#181 follow-up review).
		".", "./", "a/..",
	}
	if runtime.GOOS == "windows" {
		// Windows trims a name's trailing periods and spaces: "..." and ". "
		// are $right itself.
		cases = append(cases, `\etc\passwd`, `C:\x`, "C:x", `\\srv\share\x`, "...", ". ", `a\...`)
	}
	for _, bad := range cases {
		t.Run(bad, func(t *testing.T) {
			for _, action := range []string{"delete", "revert"} {
				dir := t.TempDir()
				leftDir, rightDir := filepath.Join(dir, "left"), filepath.Join(dir, "right")
				mkTree(t, leftDir, tree{})
				mkTree(t, rightDir, tree{})
				spec := writeSpec(t, []hunkSpecFile{{Path: bad, Action: action}})
				if err := applyHunkSpec(spec, leftDir, rightDir); err == nil {
					t.Fatalf("%s: expected path-escape error", action)
				}
				if fi, err := os.Lstat(rightDir); err != nil || !fi.IsDir() {
					t.Fatalf("%s: $right replaced: %v", action, err)
				}
			}
		})
	}
}

func TestApplyHunkSpec_UnknownAction(t *testing.T) {
	dir := t.TempDir()
	spec := writeSpec(t, []hunkSpecFile{{Path: "f", Action: "chmod"}})
	if err := applyHunkSpec(spec, dir, dir); err == nil {
		t.Fatal("expected error for unknown action")
	}
}

func TestApplyHunkSpec_MultipleFiles(t *testing.T) {
	// Independent actions on unrelated paths. jj commits the whole $right
	// tree after tool exit; the only order that matters is deletes first
	// (TestApplyHunkSpec_KindChangeLeftOut), and the first failure stops the
	// loop.
	dir := t.TempDir()
	leftDir := filepath.Join(dir, "left")
	rightDir := filepath.Join(dir, "right")
	mkTree(t, leftDir, tree{"keep.go": "L\n", "revert.go": "L\n"})
	mkTree(t, rightDir, tree{"keep.go": "R\n", "revert.go": "R\n", "rm.go": "R\n"})

	spec := writeSpec(t, []hunkSpecFile{
		{Path: "keep.go", Action: "write", Content: "W\n"},
		{Path: "revert.go", Action: "revert"},
		{Path: "rm.go", Action: "delete"},
	})
	if err := applyHunkSpec(spec, leftDir, rightDir); err != nil {
		t.Fatal(err)
	}

	if got := readFile(t, filepath.Join(rightDir, "keep.go")); got != "W\n" {
		t.Errorf("keep.go = %q", got)
	}
	if got := readFile(t, filepath.Join(rightDir, "revert.go")); got != "L\n" {
		t.Errorf("revert.go = %q", got)
	}
	assertAbsent(t, filepath.Join(rightDir, "rm.go"))
}
