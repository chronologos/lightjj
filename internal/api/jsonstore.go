package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"syscall"
	"time"
)

// jsonstore.go — generic keyed flat-file JSON-array store shared by
// annotations.go and doc_comments.go. Each jsonCollection[T] maps a string key
// to one JSON file holding a []T addressed by item ID, and centralizes the
// store machinery the two stores previously hand-mirrored: the
// read-modify-write mutex, merge-on-upsert (preserve-on-empty), server-side
// stamping, and delete-file-when-last-item-removed.

type hasID interface {
	GetID() string
}

// jsonCollection is a keyed store of JSON arrays: each key maps to one file
// (via pathFor), each file holds a []T addressed by item ID.
//
// Locking: each collection owns one mutex covering every read-modify-write
// cycle. Collections MUST be package-level vars, not Server fields — store
// files are shared across Server instances (tabs): annotations are keyed by
// changeId alone, so two tabs can address the same file, and a per-Server
// mutex would not prevent their lost updates. atomicWriteJSON prevents torn
// writes but not lost updates; the mutex prevents lost updates. Per-collection
// mutexes (rather than one shared global) keep the two stores' contention
// independent; either would do for flat-file CRUD. Other lightjj PROCESSES share the
// files too: lock() also takes a file lock per store directory.
type jsonCollection[T hasID] struct {
	mu sync.Mutex

	// pathFor maps a key to the absolute path of its JSON file. An error means
	// the key is invalid; it surfaces as a 400-status storeError.
	pathFor func(key string) (string, error)

	// merge reconciles an incoming upsert with the existing stored record of
	// the same ID. Implementations use preserve-on-empty semantics: a client
	// that re-POSTs without echoing back fields written by the server or by
	// another actor (resolution, createdAt) must not wipe them.
	merge func(existing, incoming T) T

	// stamp fills server-side defaults (generated ID, createdAt) on an item.
	// Runs AFTER merge so merge can detect "client omitted this" by zero value.
	stamp func(*T)

	// deleteMatch reports whether item should be removed when deleting id.
	// nil means exact ID match; doc comments override it to cascade replies.
	deleteMatch func(item T, id string) bool

	// setID gives an item another ID. Fold needs it, to move in an item whose
	// ID the destination already holds for another record.
	setID func(item *T, id string)
}

// storeError carries the HTTP status a handler should respond with: key
// validation failures → 400, disk I/O failures → 500. Handlers map it via
// storeErrStatus so the GET/POST/DELETE structure stays uniform across stores.
type storeError struct {
	status int
	msg    string
}

func (e *storeError) Error() string { return e.msg }

// storeErrStatus returns the HTTP status for a store error (500 for anything
// that isn't a *storeError).
func storeErrStatus(err error) int {
	var se *storeError
	if errors.As(err, &se) {
		return se.status
	}
	return http.StatusInternalServerError
}

func (c *jsonCollection[T]) path(key string) (string, error) {
	p, err := c.pathFor(key)
	if err != nil {
		return "", &storeError{http.StatusBadRequest, err.Error()}
	}
	return p, nil
}

// storeLockName is the lock file in each store directory. One per directory, not per
// key: keys come and go with the files they name.
const storeLockName = ".lock"

// lock resolves key's path and serializes a read-modify-write of it against this
// process (mu) and others (file lock). Reads don't need it: writes are atomic renames.
func (c *jsonCollection[T]) lock(key string) (path string, unlock func(), err error) {
	if path, err = c.path(key); err != nil {
		return "", nil, err
	}
	c.mu.Lock()
	release, err := lockFile(filepath.Join(filepath.Dir(path), storeLockName))
	if err != nil {
		c.mu.Unlock()
		return "", nil, &storeError{http.StatusInternalServerError, "lock failed: " + err.Error()}
	}
	return path, func() { release(); c.mu.Unlock() }, nil
}

// List returns the items stored under key — an empty (non-nil) slice when the
// file is missing or zero-byte. An unreadable or unparseable file is an error,
// so the UI can't present "no comments" for a file that holds some.
func (c *jsonCollection[T]) List(key string) ([]T, error) {
	path, err := c.path(key)
	if err != nil {
		return nil, err
	}
	return readJSONStore[T](path)
}

// Upsert merges item into the collection under key and returns the stored
// item (post-merge, post-stamp) so the HTTP response reflects what was
// actually written.
func (c *jsonCollection[T]) Upsert(key string, item T) (T, error) {
	stored, err := c.UpsertBatch(key, []T{item})
	if err != nil {
		return item, err
	}
	return stored[0], nil
}

// UpsertBatch merges items in order under a single lock acquisition so a
// concurrent single-item Upsert can't interleave between the read and the
// write. All-or-nothing: nothing is written if the key is invalid or the
// write fails. Callers validate item contents before calling.
func (c *jsonCollection[T]) UpsertBatch(key string, incoming []T) ([]T, error) {
	path, unlock, err := c.lock(key)
	if err != nil {
		return nil, err
	}
	defer unlock()
	items, err := readForWrite[T](path)
	if err != nil {
		return nil, err
	}
	stored := make([]T, len(incoming))
	for i, item := range incoming {
		items, stored[i] = c.mergeOne(items, item)
	}
	if err := atomicWriteJSON(path, items); err != nil {
		return nil, &storeError{http.StatusInternalServerError, "write failed: " + err.Error()}
	}
	return stored, nil
}

// mergeOne merges item against its existing record (matched by ID, if any),
// applies server stamps, and upserts it into items.
func (c *jsonCollection[T]) mergeOne(items []T, item T) ([]T, T) {
	if c.merge != nil {
		for i := range items {
			if items[i].GetID() == item.GetID() {
				item = c.merge(items[i], item)
				break
			}
		}
	}
	if c.stamp != nil {
		c.stamp(&item)
	}
	return upsertByID(items, item), item
}

// Delete removes the item(s) matching id under key (per deleteMatch). When
// the last item is removed, the file is deleted rather than left as an empty
// array.
func (c *jsonCollection[T]) Delete(key, id string) error {
	path, unlock, err := c.lock(key)
	if err != nil {
		return err
	}
	defer unlock()
	match := c.deleteMatch
	if match == nil {
		match = func(item T, id string) bool { return item.GetID() == id }
	}
	items, err := readForWrite[T](path)
	if err != nil {
		return err
	}
	items = slices.DeleteFunc(items, func(item T) bool { return match(item, id) })
	if len(items) == 0 {
		return removeStoreFile(path)
	}
	if err := atomicWriteJSON(path, items); err != nil {
		return &storeError{http.StatusInternalServerError, "write failed"}
	}
	return nil
}

// DeleteAll removes the whole file for key (clear all). A missing file is
// success — best-effort semantics.
func (c *jsonCollection[T]) DeleteAll(key string) error {
	path, unlock, err := c.lock(key)
	if err != nil {
		return err
	}
	defer unlock()
	return removeStoreFile(path)
}

// Fold moves the items stored under from into to's file, then removes from's
// file: records a key once held that now belong to another. fix runs on each
// item moved. An item to already holds as it is (a fold that a crash cut short
// before removing from) isn't added again; one whose ID to holds with other
// content moves under another ID (foldItem), since nothing says which of the
// two is the one to keep. A from file that is missing, write-protected,
// unreadable or unparseable, or that can't be removed, is left where it is,
// and nothing moves (what was written to to is taken back): items moved out of
// a file that stays would come back after each Delete. write says the fold is part of a write a client asked for, which
// moves a corrupt to file aside (readForWrite) as the write itself would; a
// read never does, and a to file it can't read is an error.
func (c *jsonCollection[T]) Fold(from, to string, fix func(*T), write bool) error {
	fromPath, err := c.path(from)
	if err != nil {
		return err
	}
	if _, err := os.Stat(fromPath); err != nil {
		return nil
	}
	toPath, unlock, err := c.lock(to)
	if err != nil {
		return err
	}
	defer unlock()
	leave := func(why error) error {
		log.Printf("%s left where it is: %v", fromPath, why)
		return nil
	}
	if err := writeProtected(fromPath); err != nil {
		return leave(err)
	}
	moved, err := readJSONStore[T](fromPath)
	if err != nil {
		return leave(err)
	}
	read := readJSONStore[T]
	if write {
		read = readForWrite[T]
	}
	items, err := read(toPath)
	if err != nil {
		return err
	}
	n := len(items)
	for _, item := range moved {
		fix(&item)
		had := len(items)
		if items = foldItem(items, item, from, c.setID); len(items) > had && items[had].GetID() != item.GetID() {
			log.Printf("%s: %q moves as %q, since %s holds another record with its ID", fromPath, item.GetID(), items[had].GetID(), toPath)
		}
	}
	if len(items) > n {
		if err := atomicWriteJSON(toPath, items); err != nil {
			return &storeError{http.StatusInternalServerError, "write failed: " + err.Error()}
		}
	}
	// Refused by what writeProtected can't see: an immutable or locked file, a
	// sticky directory, a file another program holds open.
	if err := removeFile(fromPath); err != nil && !os.IsNotExist(err) {
		if len(items) > n {
			var undo error
			if n == 0 {
				undo = os.Remove(toPath)
			} else {
				undo = atomicWriteJSON(toPath, items[:n])
			}
			if undo != nil {
				return &storeError{http.StatusInternalServerError, "remove failed, and taking back what moved failed: " + undo.Error()}
			}
		}
		return leave(err)
	}
	return nil
}

// foldItem adds item, moved out of from's file, to items unless items already
// holds it. Under its own ID when that is free; else, when the item there
// differs, under ID-from, ID-from-from, … until one is free or holds the item
// as it is. Two files can hold one ID for two different records: each id form
// of a change had its own file, and agents choose their IDs ("a1"). Dropping
// either would lose a comment; the renamed one stays visible, and can be
// deleted or amended under its new ID. The new ID depends only on from, so a
// fold that a crash cut short finds the copy it made and doesn't add another.
func foldItem[T hasID](items []T, item T, from string, setID func(*T, string)) []T {
	for id := item.GetID(); ; id += "-" + from {
		setID(&item, id)
		i := slices.IndexFunc(items, func(have T) bool { return have.GetID() == id })
		if i < 0 {
			return append(items, item)
		}
		if sameJSON(items[i], item) {
			return items
		}
	}
}

// sameJSON reports whether a and b store as the same JSON: the records a
// file holds are what they marshal to.
func sameJSON(a, b any) bool {
	ja, err := json.Marshal(a)
	if err != nil {
		return false
	}
	jb, err := json.Marshal(b)
	return err == nil && bytes.Equal(ja, jb)
}

func removeStoreFile(path string) error {
	if err := writeProtected(path); err != nil {
		return &storeError{http.StatusInternalServerError, "remove failed: " + err.Error()}
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return &storeError{http.StatusInternalServerError, "remove failed"}
	}
	return nil
}

// errCorruptStore marks a file that was read but doesn't parse — the one read
// failure readForWrite can recover from.
var errCorruptStore = errors.New("store file is not valid JSON")

// readJSONStore returns the slice stored at path: an empty (non-nil) slice when
// the file is missing or zero-byte (a truncated write is "fresh"), an error
// otherwise. These files hold human review comments, so "couldn't read it" must
// never be treated as "it was empty" — the next write would replace the file.
func readJSONStore[T any](path string) ([]T, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) || (err == nil && len(data) == 0) {
		return []T{}, nil
	}
	if err != nil {
		return nil, &storeError{http.StatusInternalServerError, "read failed: " + err.Error()}
	}
	var items []T
	if err := json.Unmarshal(data, &items); err != nil {
		return nil, fmt.Errorf("%w: %s: %v", errCorruptStore, filepath.Base(path), err)
	}
	if items == nil {
		items = []T{}
	}
	return items, nil
}

// readForWrite is readJSONStore for read-modify-write callers. A corrupt file is
// moved aside rather than overwritten: the write proceeds (the store isn't wedged
// until someone hand-edits it) and the old records stay recoverable on disk.
func readForWrite[T any](path string) ([]T, error) {
	items, err := readJSONStore[T](path)
	if !errors.Is(err, errCorruptStore) {
		return items, err
	}
	// Moved aside, a read-only file would make way for a writable new one.
	if werr := writeProtected(path); werr != nil {
		return nil, &storeError{http.StatusInternalServerError, "backup failed: " + werr.Error()}
	}
	backup := fmt.Sprintf("%s.corrupt-%d", path, time.Now().UnixNano())
	if rerr := os.Rename(path, backup); rerr != nil {
		return nil, &storeError{http.StatusInternalServerError, "backup failed: " + rerr.Error()}
	}
	log.Printf("%v — moved to %s", err, backup)
	return []T{}, nil
}

// atomicWriteJSON writes v to path via temp-file + rename so a crash mid-write
// can't leave a torn file. The parent directory is created if missing.
func atomicWriteJSON(path string, v any) error {
	out, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(path, out)
}

// atomicWriteFile writes data to path via temp-file + rename so a crash
// mid-write can't leave a torn file. The parent directory is created if
// missing. This is the single atomic-write primitive shared by the JSON
// stores (this file), config.go, and state.go — note that it prevents torn
// writes only; preventing LOST updates (concurrent read-modify-write) is the
// caller's job via a mutex held across the whole cycle.
//
// A rename replaces whatever is at the name, so a symlink is resolved first and
// the file it points to is rewritten in place of the link: a config.json linked
// from a dotfiles repo must stay linked, not turn into a detached copy. The
// rewritten file keeps its permission bits (CreateTemp makes 0600). A target
// whose directory refuses writes (a home-manager link into the Nix store) fails
// with a *readOnlyError.
//
// The temp file is synced before the rename and the directory after it. Without
// the first, a power cut soon after a save can leave the new name pointing at a
// file whose data never reached the disk — an empty config.json, which reads as
// a fresh install. Without the second, the rename itself can be lost.
func atomicWriteFile(path string, data []byte) error {
	tmp, target, err := createTempBeside(path)
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if fi, err := os.Stat(target); err == nil {
		if err := tmp.Chmod(fi.Mode().Perm()); err != nil {
			tmp.Close()
			return err
		}
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	// A filesystem that can't sync (EINVAL/ENOTSUP: some FUSE and network
	// mounts) can't be helped by refusing the save; anything else is an I/O
	// error, and the old file is better kept than replaced by a doubtful one.
	if err := syncFile(tmp); err != nil && !errors.Is(err, syscall.EINVAL) && !errors.Is(err, syscall.ENOTSUP) {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	// EPERM here is a target the mode bits don't explain: an immutable file
	// (chattr +i) or a sticky directory where someone else owns it.
	if err := renameFile(tmpPath, target); err != nil {
		return readOnly(target, err)
	}
	syncDir(filepath.Dir(target))
	return nil
}

// syncFile is (*os.File).Sync; a var so tests can see when atomicWriteFile syncs.
var syncFile = (*os.File).Sync

// renameFile is os.Rename; a var so tests can refuse the rename, which takes
// root (chattr +i) or a second user (a sticky directory) to refuse for real.
var renameFile = os.Rename

// removeFile is os.Remove; a var so tests can refuse the removal, for the
// same reason.
var removeFile = os.Remove

// syncDir makes a rename in dir durable. Best-effort: the rename has already
// happened, so the write is reported as done either way. Windows has no
// directory fsync (NTFS journals the rename itself), so it is skipped there.
func syncDir(dir string) {
	if runtime.GOOS == "windows" {
		return
	}
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	defer d.Close()
	_ = syncFile(d)
}

// createTempBeside creates the temp file a write to path goes through, in the
// directory of path's write target (resolveWriteTarget), so the rename that
// replaces the target stays on one filesystem. It returns the temp file and the
// target.
//
// A target without its owner's write bit is refused as read-only before any
// temp file exists. A rename needs only the directory's permission, so without
// this check a file the user (or Nix: store files are 0444, and a single-user
// install's store directory is the user's own) made read-only would be replaced
// anyway — even by root.
func createTempBeside(path string) (*os.File, string, error) {
	target, err := resolveWriteTarget(path)
	if err != nil {
		return nil, "", err
	}
	if err := writeProtected(target); err != nil {
		return nil, "", err
	}
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, "", readOnly(target, err)
	}
	tmp, err := os.CreateTemp(dir, ".lightjj-*.tmp")
	if err != nil {
		return nil, "", readOnly(target, err)
	}
	return tmp, target, nil
}

// writeProtected returns a *readOnlyError for a file without its owner's write
// bit, which lightjj neither replaces nor removes (see createTempBeside).
func writeProtected(path string) error {
	if fi, err := os.Stat(path); err == nil && fi.Mode().Perm()&0o200 == 0 {
		return &readOnlyError{path: path, err: fs.ErrPermission}
	}
	return nil
}

// checkWritable reports, as atomicWriteFile would, whether path can be
// replaced: nil, or the error the write would fail with (a *readOnlyError for
// a read-only location). It leaves nothing behind: the temp file it creates to
// find out is removed.
func checkWritable(path string) error {
	tmp, _, err := createTempBeside(path)
	if err != nil {
		return err
	}
	tmp.Close()
	return os.Remove(tmp.Name())
}

// readOnlyError is a write refused because the place a file lives can't be
// written: a config.json that home-manager links into the read-only Nix store,
// a read-only mount, a directory without write permission. The file can still
// be read; changing it has to happen wherever it is managed.
type readOnlyError struct {
	path string // the file that couldn't be written (the link's target, for a link)
	err  error  // the OS's reason: permission denied, read-only file system
}

func (e *readOnlyError) Error() string { return fmt.Sprintf("%s is read-only (%v)", e.path, e.err) }
func (e *readOnlyError) Unwrap() error { return e.err }

func isReadOnly(err error) bool {
	var ro *readOnlyError
	return errors.As(err, &ro)
}

// readOnly returns err as a *readOnlyError for path when the OS refused the
// write for lack of permission or a read-only filesystem, and err unchanged
// otherwise. The reason is kept without the OS error's own path, which names a
// temp or lock file rather than the file the user knows.
func readOnly(path string, err error) error {
	if !errors.Is(err, fs.ErrPermission) && !errors.Is(err, syscall.EROFS) {
		return err
	}
	reason := err
	var pe *fs.PathError
	var le *os.LinkError
	if errors.As(err, &pe) {
		reason = pe.Err
	} else if errors.As(err, &le) {
		reason = le.Err
	}
	return &readOnlyError{path: path, err: reason}
}

// resolveWriteTarget returns the file a write to path should replace: path
// itself, or the file at the end of its symlink chain. A link to a missing file
// is an error rather than something to write over — its target is the user's
// to restore.
func resolveWriteTarget(path string) (string, error) {
	fi, err := os.Lstat(path)
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		return path, nil // missing or a regular file: write it as is
	}
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("%s is a symlink whose target can't be resolved: %w", path, err)
	}
	return target, nil
}

func upsertByID[T hasID](items []T, item T) []T {
	for i := range items {
		if items[i].GetID() == item.GetID() {
			items[i] = item
			return items
		}
	}
	return append(items, item)
}
