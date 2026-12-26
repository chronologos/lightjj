package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// LocalRunner executes jj commands as local subprocesses.
type LocalRunner struct {
	// Binary is the command to execute (default: "jj").
	Binary string
	// RepoDir is the working directory for jj commands.
	// Always resolved to the workspace root so all commands produce
	// repo-root-relative paths (prevents path mismatches when started
	// from a subdirectory).
	RepoDir string
}

func NewLocalRunner(repoDir string) *LocalRunner {
	// Resolve jj workspace root so all commands produce consistent paths.
	// Error swallowed: if dir isn't a repo, RepoDir stays as-is and the first
	// jj command surfaces a clear error. Callers that need to fail fast (tab
	// opening) should call ResolveWorkspaceRoot explicitly first.
	if root, err := ResolveWorkspaceRoot(repoDir); err == nil {
		repoDir = root
	}
	return &LocalRunner{Binary: "jj", RepoDir: repoDir}
}

// jjNoWrap disables ui.log-word-wrap globally for jj invocations. User config
// with log-word-wrap=true splits single-line template output across graph
// lines — every parser in internal/jj (LogGraph, OpLog, Divergence,
// StaleImmutable, GetDescription, …) splits on \n and either drops rows with
// the wrong field count or injects spurious newlines into editor prefill.
// Applied once at the runner boundary so per-builder overrides aren't needed.
const jjNoWrap = "--config=ui.log-word-wrap=false"

// prependJJFlags injects jjNoWrap when Binary resolves to jj. Skipped for
// RunRaw paths (gh, etc.) and for SSHRunner's internal ssh invocations (the
// flag is prepended to jj args inside wrapArgs before the ssh wrap).
// filepath.Base so absolute paths (`/usr/local/bin/jj`) match too.
func (r *LocalRunner) prependJJFlags(args []string) []string {
	if filepath.Base(r.Binary) != "jj" {
		return args
	}
	return append([]string{jjNoWrap}, args...)
}

// waitDelay force-closes pipes when a grandchild process (SSH ControlMaster
// mux master) inherits them — ctx expiry kills the direct child, but Wait()
// blocks in awaitGoroutines until the pipe-copier sees EOF. Applied to every
// exec.CommandContext path below. ResolveWorkspaceRoot/probeWorkspace are
// excluded: local `jj workspace root` / `jj log` probes have no SSH, no ctx,
// no grandchild that could hold fds.
// Observed 2026-03-17: Tailscale down → ssh hangs → 10s ctx fires → process
// stuck 90+s at ResolveWorkspaceRoot (the SSH-mode caller of runSeparate).
const waitDelay = 3 * time.Second

// ResolveWorkspaceRoot returns the jj workspace root for dir, or an error if
// dir is not inside a usable jj workspace. Used for tab-open validation (fail
// fast with a 400 instead of constructing a Server that errors on every request)
// and canonical-path dedup (opening /repo/src/ and /repo/ should be one tab).
//
// "Usable" matters: `jj workspace root` still exits 0 inside a FORGOTTEN
// workspace's directory (jj leaves the dir and its .jj on disk; only the repo's
// tracking is removed). Without probeWorkspace, both tab creation and the
// startup tab-restore loop would mount a tab whose every request fails — and
// restore would re-create that broken tab on every launch.
func ResolveWorkspaceRoot(dir string) (string, error) {
	cmd := exec.Command("jj", "workspace", "root")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("not a jj repository: %s", dir)
	}
	root := strings.TrimSpace(string(out))
	if err := probeWorkspace(root); err != nil {
		return "", err
	}
	return root, nil
}

// probeWorkspace checks that the workspace at root can resolve `@` — a cheap
// validity probe that catches forgotten workspaces ("doesn't have a working-copy
// commit") and similar untracked-but-on-disk states. --ignore-working-copy keeps
// it read-only and off the working-copy lock; output is discarded.
func probeWorkspace(root string) error {
	cmd := exec.Command("jj", "log", "-r", "@", "-n", "1",
		"--no-graph", "--ignore-working-copy", "--color", "never", "-T", "commit_id.short()")
	cmd.Dir = root
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("not a usable jj workspace (forgotten?): %s: %s", root, msg)
	}
	return nil
}

// ResolveLocalTabPath is the local-mode TabResolve: ~ expansion, abs check,
// then ResolveWorkspaceRoot. Lives here (not main.go) so it's testable and
// sits next to its sibling — both take user input → canonical root.
func ResolveLocalTabPath(path string) (string, error) {
	if path == "~" || strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			path = filepath.Join(home, path[1:])
		}
	}
	if !filepath.IsAbs(path) {
		return "", errors.New("path must be absolute")
	}
	return ResolveWorkspaceRoot(path)
}

func (r *LocalRunner) Run(ctx context.Context, args []string) ([]byte, error) {
	return r.run(ctx, args, "", nil)
}

func (r *LocalRunner) RunWithInput(ctx context.Context, args []string, stdin string) ([]byte, error) {
	return r.run(ctx, args, stdin, nil)
}

// runSeparate executes a jj command and returns stdout and stderr separately
// on success. On non-zero exit, stderr is baked into the error message
// (stdout/stderr are nil). prepare, when not nil, gets the command before it starts.
func (r *LocalRunner) runSeparate(ctx context.Context, args []string, stdin string, prepare func(*exec.Cmd)) ([]byte, []byte, error) {
	args = r.prependJJFlags(args)
	cmd := exec.CommandContext(ctx, r.Binary, args...)
	cmd.Dir = r.RepoDir
	cmd.WaitDelay = waitDelay
	// Always set stdin (even for ""). SSHRunner.WriteFile pipes file content
	// here; the empty-content path should go through the same machinery as
	// non-empty rather than relying on nil→/dev/null to accidentally produce
	// the right outcome.
	cmd.Stdin = bytes.NewReader([]byte(stdin))
	// Capture stderr separately so we can surface jj's advisory warnings on
	// exit-0 commands. `jj git push` with no tracked bookmarks prints
	// "Warning: Refusing to create new remote bookmark... Nothing changed."
	// to stderr and exits 0 — without this, the UI shows "Push complete"
	// with empty output and the user never sees why nothing happened.
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if prepare != nil {
		prepare(cmd)
	}
	output, err := cmd.Output()
	// ErrWaitDelay = process exited 0 but pipe-drain timed out. Only
	// returned on clean exit (process killed → ExitError instead). output
	// has everything the process wrote before exit; the copier was just
	// waiting on a grandchild's inherited fd (SSH mux master). Normalize
	// to nil so it falls through to the single success return below.
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			// Empty stderr — include stdout (some jj errors print there).
			// Neither: the message names the command instead.
			msg := strings.TrimSpace(stderr.String())
			if msg == "" {
				msg = strings.TrimSpace(string(output))
			}
			return nil, nil, &exitError{code: exitErr.ExitCode(), output: msg, stdout: output, cmd: r.Binary + " " + strings.Join(args, " ")}
		}
		return nil, nil, err
	}
	return bytes.TrimRight(output, "\n"), bytes.TrimRight(stderr.Bytes(), "\n"), nil
}

// exitError is a command's non-zero exit as runSeparate reports it: its
// output when it printed any, else the command it ran, which ends at
// maxErrorCmd bytes (an SSH command's script is kilobytes of octal escapes).
// code is -1 when a signal ended the process (a cancelled context, on Unix;
// Windows terminates it with exit code 1).
type exitError struct {
	code   int
	output string // stderr, else stdout, trimmed
	stdout []byte // as printed, which output leaves out when there is stderr
	cmd    string // binary and args
}

const maxErrorCmd = 300

func (e *exitError) Error() string {
	if e.output != "" {
		return fmt.Sprintf("exit code %d: %s", e.code, e.output)
	}
	cmd := e.cmd
	if len(cmd) > maxErrorCmd {
		n := maxErrorCmd
		for n > 0 && !utf8.RuneStart(cmd[n]) {
			n--
		}
		cmd = cmd[:n] + "…"
	}
	return fmt.Sprintf("%s: exit code %d (no output)", cmd, e.code)
}

// CommandMissing reports whether err, from RunRaw, means the program isn't
// installed where the repo lives: not on this machine's PATH, or, over SSH, the
// remote sh's "command not found" status.
func CommandMissing(err error) bool {
	var exit *exitError
	return errors.Is(err, exec.ErrNotFound) || errors.As(err, &exit) && exit.code == 127
}

// Killed reports whether err, from RunRaw or RunSession on this machine, means that
// a signal ended the program (exitError: code).
func Killed(err error) bool {
	var exit *exitError
	return errors.As(err, &exit) && exit.code == -1
}

func (r *LocalRunner) run(ctx context.Context, args []string, stdin string, prepare func(*exec.Cmd)) ([]byte, error) {
	stdout, _, err := r.runSeparate(ctx, args, stdin, prepare)
	return stdout, err
}

func (r *LocalRunner) RunForMutation(ctx context.Context, args []string, stdin string) ([]byte, []byte, error) {
	return r.runSeparate(ctx, args, stdin, nil)
}

// ReadBytes executes a jj command and returns stdout byte-exact. Unlike Run,
// no trailing-newline trim. Stderr is discarded on success (file content
// queries shouldn't warn; if they did, mixing warnings into the byte stream
// would corrupt it anyway).
func (r *LocalRunner) ReadBytes(ctx context.Context, args []string) ([]byte, error) {
	args = r.prependJJFlags(args)
	cmd := exec.CommandContext(ctx, r.Binary, args...)
	cmd.Dir = r.RepoDir
	cmd.WaitDelay = waitDelay
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil // see runSeparate — clean exit, output is valid
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			msg := strings.TrimSpace(stderr.String())
			if msg == "" {
				msg = strings.TrimSpace(string(out))
			}
			return nil, fmt.Errorf("exit code %d: %s", exitErr.ExitCode(), msg)
		}
		return nil, err
	}
	return out, nil
}

func (r *LocalRunner) RunRaw(ctx context.Context, argv []string) ([]byte, error) {
	return r.raw(ctx, argv, nil)
}

func (r *LocalRunner) raw(ctx context.Context, argv []string, prepare func(*exec.Cmd)) ([]byte, error) {
	// Fresh struct rather than mutating r.Binary — Server.Runner is shared
	// across HTTP handler goroutines. Reuses run()'s exit-code/stderr handling.
	sub := &LocalRunner{Binary: argv[0], RepoDir: r.RepoDir}
	return sub.run(ctx, argv[1:], "", prepare)
}

// WriteFile writes content to relPath under RepoDir. relPath MUST be
// pre-validated (lexical checks: no `..`, no absolute, no `.jj`/`.git` at the
// top) — this layer checks what the file system says the path names
// (checkWriteTarget), which no check of its spelling can.
func (r *LocalRunner) WriteFile(_ context.Context, relPath string, content []byte) error {
	if err := CheckLocalName(relPath); err != nil {
		return err
	}
	target := filepath.Join(r.RepoDir, relPath)
	f, err := openWriteTarget(r.RepoDir, target)
	if errors.Is(err, errReplaced) || errors.Is(err, fs.ErrNotExist) {
		// Check again, once, what is there now. An editor may have saved by
		// putting a new file in place, or be about to. And an overlay file
		// system (a container's) gives some files a new identity when they
		// are first opened for writing.
		f, err = openWriteTarget(r.RepoDir, target)
	}
	if err != nil {
		return err
	}
	return WriteAndClose(f, content)
}

// openWriteTarget opens target for a write, emptied, once checkWriteTarget
// has accepted it, and only if the file it opened is the one checked.
func openWriteTarget(root, target string) (*os.File, error) {
	checked, err := checkWriteTarget(root, target)
	if err != nil {
		return nil, err
	}
	return RewriteChecked(target, checked)
}

// CheckLocalName refuses a repo-relative path, already through the API's
// lexical checks, that this machine's file system would not read as the
// working-copy file it spells. Everything that writes or opens a file on
// this machine by such a path (WriteFile; the editor open in local mode)
// goes through it, so they refuse the same names.
//
// On Unix it adds nothing to the API's checks. On Windows it refuses:
//   - a colon, which marks a drive or a stream inside another file;
//   - a device name (NUL, CON, COM1, …) as any part of the path;
//   - a part that ends in a space or a period (trimmedOnWindows).
//
// None of these is a working-copy file there. Each gets its own message;
// filepath.IsLocal stays the final word on what is refused.
func CheckLocalName(relPath string) error {
	if runtime.GOOS == "windows" {
		if strings.ContainsRune(relPath, ':') {
			return fmt.Errorf("invalid path: Windows reads a colon in a name as a drive or a stream")
		}
		for _, name := range strings.Split(filepath.Clean(relPath), string(filepath.Separator)) {
			if name != "" && name != "." && name != ".." && !filepath.IsLocal(name) {
				return fmt.Errorf("invalid path: %q is a device name on Windows", name)
			}
		}
	}
	if !filepath.IsLocal(relPath) {
		return fmt.Errorf("invalid path")
	}
	if trimmedOnWindows(relPath) {
		return fmt.Errorf("invalid path: Windows drops a name's trailing space or period")
	}
	return nil
}

// trimmedOnWindows reports whether relPath has a part that ends in a space or
// a period, on Windows; elsewhere it is false. Windows trims those from a
// path's last name, and a lone trailing period from any, so such a path can
// name another entry than the one it spells (`a.` is `a`), or none. No such
// name is a working-copy file there. CheckLocalName refuses colons first:
// filepath.Clean puts a `.` part in front of a path whose first part holds
// one, which this would read as a trailing period.
func trimmedOnWindows(relPath string) bool {
	if runtime.GOOS != "windows" {
		return false
	}
	for _, name := range strings.Split(filepath.Clean(relPath), string(filepath.Separator)) {
		if strings.HasSuffix(name, " ") || strings.HasSuffix(name, ".") {
			return true
		}
	}
	return false
}

// checkWriteTarget refuses a write to target unless it lands in a working-copy
// file under root. A path's spelling can't settle that: a symlink in the tree
// (`src/link → /`) leads elsewhere, and a file system may accept more than one
// name for the same directory. So:
//
//   - the parent is resolved (EvalSymlinks) and must lie inside the resolved
//     root, or the write escapes the repository; and the directory the checks
//     walked to, and then the file in it, must be, by identity, the ones the
//     write opens (sameEntry). Every directory walked must be a plain one,
//     not a link or a junction.
//   - no directory between the two, nor the file itself, may be its parent's
//     .git or .jj, at any depth, as jj refuses for the paths it checks out
//     (it tracks nothing in a nested repository's store either). They are
//     compared by identity (os.SameFile), never by name, so every name the
//     file system accepts for a store, and every symlink leading into one,
//     counts. A file that doesn't exist yet is created empty first, so the
//     check sees the entry the file system really made, and that file is
//     removed again if refused (an error if that fails).
//   - the file may not be a link of any kind (`link.txt → /etc/shadow`, or a
//     junction): looked at as itself (os.Lstat) and through it (os.Stat), it
//     must be one entry.
//
// It returns the file it accepted, for the caller to hold the one it opens to.
func checkWriteTarget(root, target string) (os.FileInfo, error) {
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, fmt.Errorf("cannot resolve repository path")
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(target))
	if err != nil {
		return nil, fmt.Errorf("parent directory does not exist")
	}
	rel, err := filepath.Rel(resolvedRoot, parent)
	if err != nil || !filepath.IsLocal(rel) {
		return nil, fmt.Errorf("path escapes repository")
	}
	dir := resolvedRoot
	if rel != "." {
		for _, name := range strings.Split(rel, string(filepath.Separator)) {
			below := filepath.Join(dir, name)
			// Resolving left no link in the parent, so a walked name that
			// isn't a plain directory (a link, or a junction, which resolving
			// keeps as the last name) was read differently from the path
			// resolving followed, or leads where the walk can't check.
			if l, err := os.Lstat(below); err != nil {
				return nil, err
			} else if !l.IsDir() {
				return nil, fmt.Errorf("cannot write through a link")
			}
			info, err := os.Stat(below)
			if err != nil {
				return nil, err
			}
			if err := notStore(info, dir); err != nil {
				return nil, err
			}
			dir = below
		}
	}
	// The checks above went by the resolved parent and compared names, but
	// the write opens target as spelled, and a file system can read a name
	// differently from both. So the directory checked must be, by identity,
	// the one the write opens; the file itself is held to the same once it
	// exists, below.
	opens, err := os.Stat(filepath.Dir(target))
	if err != nil {
		return nil, err
	}
	if same, err := sameEntry(os.Stat, opens, dir); err != nil {
		return nil, err
	} else if !same {
		return nil, fmt.Errorf("path escapes repository")
	}

	if self, err := os.Lstat(target); err == nil {
		if self.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("cannot write to symlink")
		}
		// Nor any other link (a junction): refused before the create below,
		// which can fail on one for its own reasons.
		if _, err := throughOneEntry(target, self); err != nil {
			return nil, err
		}
	}
	made, err := createEmpty(target)
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	checked, err := checkFile(target, parent, dir)
	if err != nil && made != nil {
		if rmErr := removeCreated(target, made); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w (and the empty file it created stays: %w)", err, rmErr)
		}
	}
	return checked, err
}

// createEmpty creates an empty file at path, never opening an existing entry
// (O_EXCL), and returns the file it made; a var so tests can change the path
// right after.
var createEmpty = func(path string) (os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.Stat()
}

// removeCreated removes made, the empty file checkWriteTarget created at
// target. Another file there by now, one that a program saved by putting it in
// place, stays. That one can have made's identity, if made was deleted first
// (a file system uses a freed inode again), so one that isn't empty stays too.
func removeCreated(target string, made os.FileInfo) error {
	now, err := os.Lstat(target)
	if err != nil {
		return err
	}
	if same, err := sameIdentity(made, now); err != nil || !same || now.Size() != 0 {
		return err
	}
	return removeFile(target)
}

// checkFile holds target, which exists now, to checkWriteTarget's rules for
// the file itself: parent is its resolved directory, dir the one the walk
// reached. It returns the file it checked.
func checkFile(target, parent, dir string) (os.FileInfo, error) {
	// Once more now that it exists: a file that was new had no entry for
	// the test before the create to look at.
	self, err := os.Lstat(target)
	if err != nil {
		return nil, err
	}
	info, err := throughOneEntry(target, self)
	if err != nil {
		return nil, err
	}
	if err := notStore(info, parent); err != nil {
		return nil, err
	}
	// A name can read differently as the last in a path than inside one,
	// so the directory check can't speak for the file's own directory.
	// Lstat: the entry itself, not where a link there leads.
	if same, err := sameEntry(os.Lstat, self, filepath.Join(dir, filepath.Base(target))); err != nil {
		return nil, err
	} else if !same {
		return nil, fmt.Errorf("the file the write opens is not the one checked (it may have been replaced meanwhile)")
	}
	return info, nil
}

// throughOneEntry refuses target, whose own entry is self (os.Lstat), unless
// the entry a write opens through it (os.Stat, returned) is that one: a link
// of any kind leads elsewhere.
func throughOneEntry(target string, self os.FileInfo) (os.FileInfo, error) {
	info, err := os.Stat(target)
	if err != nil {
		return nil, err
	}
	if same, err := sameIdentity(self, info); err != nil {
		return nil, err
	} else if !same {
		return nil, fmt.Errorf("cannot write to a link")
	}
	return info, nil
}

// removeFile is os.Remove; a var so tests can make the removal fail.
var removeFile = os.Remove

// sameEntry reports whether opens, the entry a write opens, is the one at
// checked, the path the checks looked at, itself looked at with stat; they are
// compared by identity. A checked path that doesn't exist names another; one
// whose identity the file system won't give is an error, so the check fails
// closed.
func sameEntry(stat func(string) (os.FileInfo, error), opens os.FileInfo, checked string) (bool, error) {
	at, err := stat(checked)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return sameIdentity(opens, at)
}

// sameIdentity reports whether a and b are one file. One whose identity the
// file system won't give is an error, so the check fails closed.
func sameIdentity(a, b os.FileInfo) (bool, error) {
	// SameFile also says false when it can't read an identity (Windows reads
	// them lazily); comparing each with itself tells the two apart.
	if !os.SameFile(a, a) || !os.SameFile(b, b) {
		return false, fmt.Errorf("cannot check where the write lands: no file identity")
	}
	return os.SameFile(a, b), nil
}

// notStore refuses info if it is dir's .git or .jj, compared by identity: any
// name the file system resolves to them, or a symlink to them, counts. One that
// can't be looked at, or whose identity the file system won't give, counts
// too, since the write can't be shown to miss it.
func notStore(info os.FileInfo, dir string) error {
	for _, name := range [...]string{".git", ".jj"} {
		store, err := os.Stat(filepath.Join(dir, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("cannot check for %s: %w", name, err)
		}
		// SameFile also says false when it can't read an identity (Windows
		// reads them lazily); comparing each with itself tells the two apart.
		if !os.SameFile(info, info) || !os.SameFile(store, store) {
			return fmt.Errorf("cannot check for %s: no file identity", name)
		}
		if os.SameFile(info, store) {
			return fmt.Errorf("cannot write to a repository's %s", name)
		}
	}
	return nil
}

func (r *LocalRunner) StreamCombined(ctx context.Context, args []string) (io.ReadCloser, error) {
	pipe, cmd, err := r.start(ctx, args, nil)
	if err != nil {
		return nil, err
	}
	return &streamCloser{ReadCloser: pipe, cmd: cmd}, nil
}

// start starts a jj command and returns its combined output; prepare, when not
// nil, gets the command before it starts.
func (r *LocalRunner) start(ctx context.Context, args []string, prepare func(*exec.Cmd)) (io.ReadCloser, *exec.Cmd, error) {
	args = r.prependJJFlags(args)
	cmd := exec.CommandContext(ctx, r.Binary, args...)
	cmd.Dir = r.RepoDir
	// StdoutPipe case: the hang is in the CALLER's Scanner.Read (grandchild
	// holds write-end → no EOF), not in Wait. WaitDelay still helps the
	// ctx-cancel path — Go's closeDescriptors(parentIOPipes) includes
	// StdoutPipe, so Scanner sees closed pipe after ctx-done + delay.
	cmd.WaitDelay = waitDelay
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, err
	}
	// StdoutPipe() set cmd.Stdout to the pipe's write end — reuse it
	// for stderr so both fds write to the same pipe. OS-level dup;
	// both close on process exit.
	cmd.Stderr = cmd.Stdout
	if prepare != nil {
		prepare(cmd)
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	return pipe, cmd, nil
}

type streamCloser struct {
	io.ReadCloser
	cmd  *exec.Cmd
	once sync.Once
	err  error
}

// Close is idempotent so callers can `defer rc.Close()` as a panic safety net
// AND explicitly close to capture the exit error. Second call returns cached err.
func (s *streamCloser) Close() error {
	s.once.Do(func() {
		_ = s.ReadCloser.Close()
		s.err = s.cmd.Wait()
	})
	return s.err
}
