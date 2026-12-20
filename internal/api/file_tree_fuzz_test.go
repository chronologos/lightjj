package api

import (
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/chronologos/lightjj/internal/jj"
)

// FuzzBuildFileTree builds the directory index from a `jj file list` (paths
// NUL-separated in the input, since no path holds a NUL) and searches it.
// Arbitrary listings must not panic; a listing jj could emit (unique paths,
// no empty or dot components, no file that is also a directory) must index
// every file exactly once, under its own directory, with correct counts.
// `go test` runs the seeds; to fuzz:
// go test ./internal/api -run '^$' -fuzz '^FuzzBuildFileTree$' -fuzztime 10m
func FuzzBuildFileTree(f *testing.F) {
	f.Add("a/b/c.go\x00a/d.go\x00README.md", "c")
	f.Add("nl\nname.txt\x00us\x1fname.txt\x00日本/İ.txt\x00Z", "i ı")
	f.Add("a\x00a/b\x00/x\x00y//z\x00", "")
	f.Fuzz(func(t *testing.T, listing, query string) {
		var files []jj.TreeFile
		for p := range strings.SplitSeq(listing, "\x00") {
			files = append(files, jj.TreeFile{Path: p, Type: "file"})
		}
		tree := buildFileTree(files, false)
		matches, total := tree.search(query, 5)
		if len(matches) > 5 || total < len(matches) {
			t.Fatalf("search: %d matches, total %d", len(matches), total)
		}
		if !jjListing(files) {
			return
		}

		placed := map[string]int{}
		for dir, kids := range tree.dirs {
			names := map[string]bool{}
			for i, k := range kids {
				if names[k.Name] {
					t.Fatalf("dir %q lists %q twice", dir, k.Name)
				}
				names[k.Name] = true
				if i > 0 && compareTreeChild(kids[i-1], k) > 0 {
					t.Fatalf("dir %q out of order at %q", dir, k.Name)
				}
				if want := path.Join(dir, k.Name); k.Path != want {
					t.Fatalf("child path %q, want %q", k.Path, want)
				}
				if k.Type == "dir" {
					if _, ok := tree.dirs[k.Path]; !ok {
						t.Fatalf("dir %q has no listing", k.Path)
					}
					n := 0
					for _, f := range files {
						if strings.HasPrefix(f.Path, k.Path+"/") {
							n++
						}
					}
					if k.Files != n {
						t.Fatalf("dir %q counts %d files, has %d", k.Path, k.Files, n)
					}
				} else {
					placed[k.Path]++
				}
			}
		}
		if len(placed) != len(files) {
			t.Fatalf("%d of %d files indexed", len(placed), len(files))
		}
		for _, f := range files {
			if placed[f.Path] != 1 {
				t.Fatalf("file %q indexed %d times", f.Path, placed[f.Path])
			}
		}
	})
}

// jjListing reports whether files could be a `jj file list`: unique paths,
// every component non-empty and not . or .., and no path both a file and a
// directory (a file/directory conflict lists as the one conflicted path).
func jjListing(files []jj.TreeFile) bool {
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = f.Path
		for _, c := range strings.Split(f.Path, "/") {
			if c == "" || c == "." || c == ".." {
				return false
			}
		}
	}
	slices.Sort(paths) // jj's order is per component; the index doesn't depend on it
	for i := 1; i < len(paths); i++ {
		if paths[i] == paths[i-1] {
			return false
		}
	}
	for _, p := range paths {
		for _, q := range paths {
			if strings.HasPrefix(q, p+"/") {
				return false
			}
		}
	}
	return true
}
