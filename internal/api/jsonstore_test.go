package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/chronologos/lightjj/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// storeItem is a minimal hasID type exercising every jsonCollection hook:
// Note uses preserve-on-empty merge, CreatedAt is server-stamped, Parent
// drives a cascade deleteMatch.
type storeItem struct {
	ID        string `json:"id"`
	Parent    string `json:"parent,omitempty"`
	Body      string `json:"body,omitempty"`
	Note      string `json:"note,omitempty"`
	CreatedAt int64  `json:"createdAt,omitempty"`
}

func (it storeItem) GetID() string { return it.ID }

const stampedAt = int64(42)

func newTestCollection(t *testing.T) (*jsonCollection[storeItem], string) {
	t.Helper()
	dir := t.TempDir()
	col := &jsonCollection[storeItem]{
		pathFor: func(key string) (string, error) {
			if key == "" {
				return "", errors.New("invalid key")
			}
			return filepath.Join(dir, key+".json"), nil
		},
		merge: func(existing, incoming storeItem) storeItem {
			if incoming.Note == "" {
				incoming.Note = existing.Note
			}
			if incoming.CreatedAt == 0 {
				incoming.CreatedAt = existing.CreatedAt
			}
			return incoming
		},
		stamp: func(it *storeItem) {
			if it.CreatedAt == 0 {
				it.CreatedAt = stampedAt
			}
		},
	}
	return col, dir
}

func TestJSONCollection_UpsertStampsAndMerges(t *testing.T) {
	col, _ := newTestCollection(t)

	// New item without CreatedAt → server-stamped.
	stored, err := col.Upsert("k", storeItem{ID: "a", Body: "v1", Note: "keep me"})
	require.NoError(t, err)
	assert.Equal(t, stampedAt, stored.CreatedAt)

	// Re-upsert same ID omitting Note and CreatedAt → both preserved from the
	// existing record (merge runs before stamp, so the preserved CreatedAt is
	// not overwritten by a fresh stamp).
	stored, err = col.Upsert("k", storeItem{ID: "a", Body: "v2"})
	require.NoError(t, err)
	assert.Equal(t, "v2", stored.Body)
	assert.Equal(t, "keep me", stored.Note)
	assert.Equal(t, stampedAt, stored.CreatedAt)

	// The returned item matches what was persisted.
	items, err := col.List("k")
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, stored, items[0])
}

func TestJSONCollection_ListInvalidKey(t *testing.T) {
	col, _ := newTestCollection(t)
	_, err := col.List("")
	require.Error(t, err)
	assert.Equal(t, http.StatusBadRequest, storeErrStatus(err))
	assert.Equal(t, "invalid key", err.Error())

	// Non-store errors map to 500.
	assert.Equal(t, http.StatusInternalServerError, storeErrStatus(errors.New("boom")))
}

func TestJSONCollection_ListMissingFileIsEmptyNotNil(t *testing.T) {
	col, _ := newTestCollection(t)
	items, err := col.List("nothing-here")
	require.NoError(t, err)
	assert.NotNil(t, items)
	assert.Empty(t, items)
}

func TestJSONCollection_DeleteDefaultMatch(t *testing.T) {
	col, dir := newTestCollection(t)
	for _, id := range []string{"a", "b"} {
		_, err := col.Upsert("k", storeItem{ID: id})
		require.NoError(t, err)
	}

	require.NoError(t, col.Delete("k", "a"))
	items, err := col.List("k")
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "b", items[0].ID)

	// Deleting the last item removes the file instead of writing [].
	require.NoError(t, col.Delete("k", "b"))
	_, statErr := os.Stat(filepath.Join(dir, "k.json"))
	assert.True(t, os.IsNotExist(statErr))
}

func TestJSONCollection_DeleteCascade(t *testing.T) {
	col, _ := newTestCollection(t)
	col.deleteMatch = func(it storeItem, id string) bool {
		return it.ID == id || it.Parent == id
	}
	for _, it := range []storeItem{
		{ID: "root"},
		{ID: "reply", Parent: "root"},
		{ID: "other"},
	} {
		_, err := col.Upsert("k", it)
		require.NoError(t, err)
	}

	require.NoError(t, col.Delete("k", "root"))
	items, err := col.List("k")
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "other", items[0].ID)
}

func TestJSONCollection_DeleteAll(t *testing.T) {
	col, dir := newTestCollection(t)
	_, err := col.Upsert("k", storeItem{ID: "a"})
	require.NoError(t, err)

	require.NoError(t, col.DeleteAll("k"))
	_, statErr := os.Stat(filepath.Join(dir, "k.json"))
	assert.True(t, os.IsNotExist(statErr))

	// Clearing an already-missing file is success (best-effort).
	require.NoError(t, col.DeleteAll("k"))
}

func TestJSONCollection_UpsertBatch(t *testing.T) {
	col, _ := newTestCollection(t)

	// Seed an existing record whose Note must survive a batch re-upsert.
	_, err := col.Upsert("k", storeItem{ID: "a", Note: "decision"})
	require.NoError(t, err)

	stored, err := col.UpsertBatch("k", []storeItem{
		{ID: "a", Body: "amended"},
		{ID: "b", Body: "new"},
	})
	require.NoError(t, err)
	require.Len(t, stored, 2)
	assert.Equal(t, "decision", stored[0].Note, "merge applies per batch item")
	assert.Equal(t, stampedAt, stored[1].CreatedAt, "stamp applies per batch item")

	items, err := col.List("k")
	require.NoError(t, err)
	assert.Len(t, items, 2)

	// Invalid key writes nothing and surfaces a 400-status error.
	_, err = col.UpsertBatch("", []storeItem{{ID: "x"}})
	require.Error(t, err)
	assert.Equal(t, http.StatusBadRequest, storeErrStatus(err))
}

// TestStores_DiskLayout locks the on-disk layouts both collections inherited
// from the pre-jsonCollection implementations. Existing store files written
// before the refactor must keep resolving to the same paths — a silent
// derivation change would orphan every store on disk.
//
//   - annotations: <config>/lightjj/annotations/{changeId}.json
//   - doc-comments: <config>/lightjj/doc-comments/{sha256(RepoPath|cleanPath)[:16]}.json
//
// Both hold a JSON array of their item type.
func TestStores_DiskLayout(t *testing.T) {
	withConfigDir(t)
	runner := testutil.NewMockRunner(t)
	t.Cleanup(func() { runner.Verify() })
	srv := NewServer(runner, "")
	srv.RepoPath = "/repo"
	configDir, err := userConfigDir()
	require.NoError(t, err)

	// Annotation store path: the change's 12-character id is the filename.
	annBody, _ := json.Marshal(Annotation{ID: "a1", ChangeId: "kmzvwtqpslnyxwvu", Comment: "x"})
	w := httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/annotations", annBody))
	require.Equal(t, http.StatusOK, w.Code)

	annFile := filepath.Join(configDir, "lightjj", "annotations", "kmzvwtqpslny.json")
	annData, err := os.ReadFile(annFile)
	require.NoError(t, err, "annotation store must live at annotations/{changeId}.json")
	var anns []Annotation
	require.NoError(t, json.Unmarshal(annData, &anns))
	require.Len(t, anns, 1)
	assert.Equal(t, "a1", anns[0].ID)

	// Doc-comment store path: sha256(RepoPath + "|" + cleanedPath)[:16] is the
	// filename.
	docBody, _ := json.Marshal(DocComment{ID: "c1", FilePath: "docs/design.md", Kind: "comment", Anchor: DocAnchor{Selection: "x"}})
	w = httptest.NewRecorder()
	srv.Mux.ServeHTTP(w, jsonPost("/api/doc-comments", docBody))
	require.Equal(t, http.StatusOK, w.Code)

	h := sha256.Sum256([]byte("/repo|docs/design.md"))
	docFile := filepath.Join(configDir, "lightjj", "doc-comments", hex.EncodeToString(h[:])[:16]+".json")
	docData, err := os.ReadFile(docFile)
	require.NoError(t, err, "doc-comment store must live at the sha256-derived path")
	var docs []DocComment
	require.NoError(t, json.Unmarshal(docData, &docs))
	require.Len(t, docs, 1)
	assert.Equal(t, "c1", docs[0].ID)
}

// TestJSONCollection_ConcurrentUpserts locks the reason the mutex exists:
// concurrent read-modify-write cycles on the same key must not lose updates
// (atomicWriteJSON alone prevents torn files, not lost updates).
func TestJSONCollection_ConcurrentUpserts(t *testing.T) {
	col, _ := newTestCollection(t)
	const n = 20
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := col.Upsert("k", storeItem{ID: fmt.Sprintf("id-%d", i)})
			assert.NoError(t, err)
		}(i)
	}
	wg.Wait()

	items, err := col.List("k")
	require.NoError(t, err)
	assert.Len(t, items, n, "no upsert may be lost to a concurrent write")
}

// skipUnlessChmodDenies skips a test that makes a file unreadable or a
// directory unwritable with chmod where that denies nothing: as root, and on
// Windows, where chmod only sets a file's read-only flag (a directory ignores
// it, and nothing makes a file unreadable).
func skipUnlessChmodDenies(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("chmod can't deny reading a file, or writing a directory, on Windows")
	}
	if os.Geteuid() == 0 {
		t.Skip("root ignores file modes")
	}
}

// "Couldn't read it" must never become "it was empty": the next write would
// replace every stored comment with the one being posted.
func TestJSONCollection_UnreadableFileIsNeverOverwritten(t *testing.T) {
	skipUnlessChmodDenies(t)
	col, dir := newTestCollection(t)
	_, err := col.Upsert("k", storeItem{ID: "a", Body: "keep"})
	require.NoError(t, err)
	path := filepath.Join(dir, "k.json")
	require.NoError(t, os.Chmod(path, 0o000))
	t.Cleanup(func() { _ = os.Chmod(path, 0o644) })

	_, err = col.List("k")
	assert.Error(t, err)
	_, err = col.Upsert("k", storeItem{ID: "b"})
	assert.Equal(t, http.StatusInternalServerError, storeErrStatus(err))
	assert.Error(t, col.Delete("k", "a"))

	require.NoError(t, os.Chmod(path, 0o644))
	items, err := col.List("k")
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "keep", items[0].Body)
}

// A store file without its write bit is neither removed (deleting its last
// item) nor, when it doesn't parse, moved aside for a fresh writable one — the
// same rule that keeps atomicWriteFile from replacing it. Even as root.
func TestJSONCollection_ReadOnlyFileIsNeverRemovedOrMoved(t *testing.T) {
	col, dir := newTestCollection(t)
	path := filepath.Join(dir, "k.json")

	_, err := col.Upsert("k", storeItem{ID: "a", Body: "keep"})
	require.NoError(t, err)
	require.NoError(t, os.Chmod(path, 0o444))
	err = col.Delete("k", "a")
	assert.ErrorContains(t, err, "read-only")
	assert.Error(t, col.DeleteAll("k"))
	items, err := col.List("k")
	require.NoError(t, err)
	assert.Equal(t, []storeItem{{ID: "a", Body: "keep", CreatedAt: stampedAt}}, items)

	require.NoError(t, os.Chmod(path, 0o644))
	require.NoError(t, os.WriteFile(path, []byte("{not json"), 0o444))
	require.NoError(t, os.Chmod(path, 0o444))
	_, err = col.Upsert("k", storeItem{ID: "b"})
	assert.ErrorContains(t, err, "read-only")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "{not json", string(data))
	backups, _ := filepath.Glob(path + ".corrupt-*")
	assert.Empty(t, backups)
	fi, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o444), fi.Mode().Perm())
}

func TestJSONCollection_ZeroByteFileIsFresh(t *testing.T) {
	col, dir := newTestCollection(t)
	path := filepath.Join(dir, "k.json")
	require.NoError(t, os.WriteFile(path, nil, 0o644))
	items, err := col.List("k")
	require.NoError(t, err)
	assert.Equal(t, []storeItem{}, items)
	_, err = col.Upsert("k", storeItem{ID: "a"})
	require.NoError(t, err)
	backups, _ := filepath.Glob(path + ".corrupt-*")
	assert.Empty(t, backups)
}

// A config.json symlinked from a dotfiles repo stays a symlink: the save goes
// to the file it points to (comments and mode intact), not over the link.
func TestMergeAndWriteConfig_WritesThroughSymlink(t *testing.T) {
	path := withConfigDir(t)
	dotfiles := filepath.Join(t.TempDir(), "dotfiles")
	target := filepath.Join(dotfiles, "config.json")
	seedConfig(t, target, "{\n  // mine\n  \"theme\": \"dark\"\n}\n")
	require.NoError(t, os.Chmod(target, 0o640))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	rel, err := filepath.Rel(filepath.Dir(path), target) // stow makes relative links
	require.NoError(t, err)
	require.NoError(t, os.Symlink(rel, path))

	require.NoError(t, mergeAndWriteConfig(path, map[string]json.RawMessage{"theme": json.RawMessage(`"light"`)}))

	fi, err := os.Lstat(path)
	require.NoError(t, err)
	assert.NotZero(t, fi.Mode()&os.ModeSymlink, "config.json is still the symlink")
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, "{\n  // mine\n  \"theme\": \"light\"\n}\n", string(data))
	fi, err = os.Stat(target)
	require.NoError(t, err)
	if runtime.GOOS != "windows" { // Windows keeps only a read-only flag, which Go reports as 0444 or 0666
		assert.Equal(t, os.FileMode(0o640), fi.Mode().Perm())
	}
	entries, err := os.ReadDir(dotfiles)
	require.NoError(t, err)
	assert.Len(t, entries, 1, "no temp file left beside the target")
}

// A link to a missing file is refused, not replaced by a regular file.
func TestAtomicWriteFile_DanglingSymlink(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "config.json")
	require.NoError(t, os.Symlink(filepath.Join(dir, "gone", "config.json"), link))

	assert.ErrorContains(t, atomicWriteFile(link, []byte("{}")), "symlink")
	fi, err := os.Lstat(link)
	require.NoError(t, err)
	assert.NotZero(t, fi.Mode()&os.ModeSymlink)
}

// Rewriting a file keeps its permission bits.
func TestAtomicWriteFile_KeepsMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps only a read-only flag, which Go reports as 0444 or 0666")
	}
	path := filepath.Join(t.TempDir(), "state.json")
	require.NoError(t, os.WriteFile(path, []byte("{}"), 0o644))
	require.NoError(t, atomicWriteFile(path, []byte(`{"a":1}`)))
	fi, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o644), fi.Mode().Perm())
}

// The temp file reaches the disk before the rename publishes it, and the rename
// is synced after: a power cut can't leave the name pointing at an empty file
// (which config.go reads as a fresh install). Only the order is testable here;
// that the disk honours the syncs takes a power cut to check.
func TestAtomicWriteFile_SyncsBeforeAndAfterRename(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	require.NoError(t, os.WriteFile(path, []byte("old"), 0o644))
	type syncCall struct{ name, onDisk string }
	var calls []syncCall
	orig := syncFile
	syncFile = func(f *os.File) error {
		data, _ := os.ReadFile(path)
		calls = append(calls, syncCall{f.Name(), string(data)})
		return orig(f)
	}
	t.Cleanup(func() { syncFile = orig })

	require.NoError(t, atomicWriteFile(path, []byte("new")))

	require.GreaterOrEqual(t, len(calls), 1)
	assert.Equal(t, dir, filepath.Dir(calls[0].name))
	assert.True(t, strings.HasPrefix(filepath.Base(calls[0].name), ".lightjj-"), "first sync is the temp file: %q", calls[0].name)
	assert.Equal(t, "old", calls[0].onDisk, "the temp file is synced before the rename")
	if runtime.GOOS != "windows" {
		require.Len(t, calls, 2)
		assert.Equal(t, syncCall{dir, "new"}, calls[1], "then the directory, after the rename")
	}
}

// A temp file that can't be synced is never renamed over the old file.
func TestAtomicWriteFile_SyncFailureKeepsOldFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	require.NoError(t, os.WriteFile(path, []byte("old"), 0o644))
	orig := syncFile
	syncFile = func(*os.File) error { return errors.New("EIO") }
	t.Cleanup(func() { syncFile = orig })

	assert.ErrorContains(t, atomicWriteFile(path, []byte("new")), "EIO")

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "old", string(data))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, entries, 1, "no temp file left behind")
}

// A file without its write bit is refused, not replaced — even where the
// directory allows the rename, and even as root (sudo lightjj).
func TestAtomicWriteFile_ReadOnlyFileKept(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	require.NoError(t, os.WriteFile(path, []byte("old"), 0o444))

	err := atomicWriteFile(path, []byte("new"))
	assert.True(t, isReadOnly(err), "got %v", err)
	assert.ErrorIs(t, err, fs.ErrPermission)
	data, rerr := os.ReadFile(path)
	require.NoError(t, rerr)
	assert.Equal(t, "old", string(data))
	entries, rerr := os.ReadDir(dir)
	require.NoError(t, rerr)
	assert.Len(t, entries, 1, "no temp file left behind")
}

// A rename refused for a reason the mode bits don't show (an immutable file, a
// sticky directory where someone else owns the file) is read-only too, named
// by the target rather than the temp file.
func TestAtomicWriteFile_RenameRefusedIsReadOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	require.NoError(t, os.WriteFile(path, []byte("old"), 0o644))
	orig := renameFile
	renameFile = func(from, to string) error {
		return &os.LinkError{Op: "rename", Old: from, New: to, Err: syscall.EPERM}
	}
	t.Cleanup(func() { renameFile = orig })

	err := atomicWriteFile(path, []byte("new"))
	var ro *readOnlyError
	require.ErrorAs(t, err, &ro)
	assert.Equal(t, path, ro.path)
	assert.NotContains(t, err.Error(), ".tmp")
	entries, rerr := os.ReadDir(dir)
	require.NoError(t, rerr)
	assert.Len(t, entries, 1, "no temp file left behind")
}

// A filesystem that can't sync at all (EINVAL/ENOTSUP) still saves.
func TestAtomicWriteFile_UnsupportedSyncStillWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	orig := syncFile
	syncFile = func(*os.File) error { return &fs.PathError{Op: "sync", Path: "x", Err: syscall.EINVAL} }
	t.Cleanup(func() { syncFile = orig })

	require.NoError(t, atomicWriteFile(path, []byte("new")))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "new", string(data))
}

// foldItem drops only an item held as it is, and otherwise walks ID, ID-from,
// ID-from-from, … to the first ID that is free or holds the item as it is.
func TestFoldItem(t *testing.T) {
	setID := func(it *storeItem, id string) { it.ID = id }
	held := []storeItem{{ID: "a1", Body: "x"}, {ID: "a1-f", Body: "y"}}
	for _, tc := range []struct {
		name string
		item storeItem
		want []storeItem
	}{
		{"free id", storeItem{ID: "a2", Body: "z"}, append(slices.Clone(held), storeItem{ID: "a2", Body: "z"})},
		{"held as it is", storeItem{ID: "a1", Body: "x"}, held},
		{"moved before", storeItem{ID: "a1", Body: "y"}, held},
		{"taken twice", storeItem{ID: "a1", Body: "z"}, append(slices.Clone(held), storeItem{ID: "a1-f-f", Body: "z"})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, foldItem(slices.Clone(held), tc.item, "f", setID))
		})
	}
}
