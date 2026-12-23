package runner

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests use sh as the binary to exercise exit-code handling without
// requiring jj on the test host. LocalRunner's error formatting is agnostic
// to which binary produced the error.

func shRunner() *LocalRunner {
	return &LocalRunner{Binary: "sh", RepoDir: ""}
}

func TestLocalRunner_Run_Success(t *testing.T) {
	r := shRunner()
	out, err := r.Run(context.Background(), []string{"-c", "echo hello"})
	require.NoError(t, err)
	assert.Equal(t, "hello", string(out))
}

func TestLocalRunner_Run_GrandchildHoldsPipe_WaitDelaySwallowed(t *testing.T) {
	if testing.Short() {
		t.Skip("3s WaitDelay wall time")
	}
	// sh exits 0 immediately; backgrounded sleep inherits stdout fd → Wait()
	// hangs on pipe drain. WaitDelay force-closes after 3s → ErrWaitDelay.
	// This is the SSH ControlMaster scenario: mux master inherits pipe fds
	// after ssh client exits. Without the errors.Is(ErrWaitDelay) normalization
	// in runSeparate, valid output is discarded with a spurious error.
	r := shRunner()
	start := time.Now()
	out, err := r.Run(context.Background(), []string{"-c", "echo ok; sleep 30 &"})
	require.NoError(t, err)
	assert.Equal(t, "ok", string(out))
	// Bounded by WaitDelay (~3s), not sleep 30.
	assert.Less(t, time.Since(start), 5*time.Second)
}

func TestLocalRunner_Run_StderrIsNeverData(t *testing.T) {
	// Run's callers parse stdout. An empty description/diff plus a stderr
	// warning (jj config warning, remote-shell locale noise) must stay empty:
	// composeSquashMessage feeds this straight into `jj squash -m`.
	r := shRunner()
	out, err := r.Run(context.Background(), []string{"-c", "echo 'Warning: noise' >&2"})
	require.NoError(t, err)
	assert.Empty(t, string(out))
}

func TestLocalRunner_Run_SuccessStdoutWinsOverStderr(t *testing.T) {
	// Read commands (diff, log) may emit progress to stderr while producing
	// their real output on stdout. Stdout must always win when non-empty.
	r := shRunner()
	out, err := r.Run(context.Background(), []string{"-c", "echo 'progress...' >&2; echo 'diff output'"})
	require.NoError(t, err)
	assert.Equal(t, "diff output", string(out))
}

func TestLocalRunner_Run_ExitWithStderr(t *testing.T) {
	r := shRunner()
	_, err := r.Run(context.Background(), []string{"-c", "echo boom >&2; exit 3"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exit code 3")
	assert.Contains(t, err.Error(), "boom")
}

func TestLocalRunner_Run_ExitWithStdoutOnly(t *testing.T) {
	// Some jj errors print to stdout instead of stderr (e.g., parse errors
	// in some versions). The fallback should surface stdout when stderr is empty.
	r := shRunner()
	_, err := r.Run(context.Background(), []string{"-c", "echo problem; exit 2"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exit code 2")
	assert.Contains(t, err.Error(), "problem")
}

func TestLocalRunner_Run_ExitSilent(t *testing.T) {
	// Triple-empty: no stderr, no stdout. Error must include args so the
	// user knows which command failed.
	r := shRunner()
	_, err := r.Run(context.Background(), []string{"-c", "exit 5"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exit code 5")
	assert.Contains(t, err.Error(), "sh -c exit 5")
	assert.Contains(t, err.Error(), "no output")
}

func TestLocalRunner_Run_ExitSilentLongCommand(t *testing.T) {
	// A silent failure names the command, but only its start: an SSH
	// command's script is kilobytes of octal escapes. The cut keeps UTF-8 whole.
	r := shRunner()
	long := "exit 5 #  " + strings.Repeat("日", 2000) // byte 300 is inside a 日
	_, err := r.Run(context.Background(), []string{"-c", long})
	require.Error(t, err)
	msg := err.Error()
	assert.True(t, strings.HasPrefix(msg, "sh -c exit 5 #  日日"), msg)
	assert.Contains(t, msg, "…: exit code 5 (no output)")
	assert.Less(t, len(msg), maxErrorCmd+50)
	assert.True(t, utf8.ValidString(msg))
}

func TestLocalRunner_Run_BinaryNotFound(t *testing.T) {
	// Non-ExitError path (ENOENT). Original error must be preserved.
	r := &LocalRunner{Binary: "definitely-not-a-real-binary-name-xyz"}
	_, err := r.Run(context.Background(), []string{"arg"})
	require.Error(t, err)
	// Don't assert exact message (OS-specific), just that it's not our formatted error
	assert.NotContains(t, err.Error(), "exit code")
}

func TestLocalRunner_RunWithInput_StdinPassed(t *testing.T) {
	r := shRunner()
	out, err := r.RunWithInput(context.Background(), []string{"-c", "cat"}, "piped input")
	require.NoError(t, err)
	assert.Equal(t, "piped input", string(out))
}

func TestLocalRunner_RunWithInput_SharesErrorHandling(t *testing.T) {
	// RunWithInput delegates to the same run() helper — verify it gets
	// the same error formatting.
	r := shRunner()
	_, err := r.RunWithInput(context.Background(), []string{"-c", "echo err >&2; exit 1"}, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exit code 1: err")
}

func TestLocalRunner_RunRaw(t *testing.T) {
	// RunRaw execs argv[0] directly (not "jj"), with the same error
	// formatting as Run. Use a shRunner whose Binary is "sh" — RunRaw
	// must ignore that and use argv[0] instead.
	r := shRunner()
	out, err := r.RunRaw(context.Background(), []string{"printf", "raw"})
	require.NoError(t, err)
	assert.Equal(t, "raw", string(out))
}

func TestLocalRunner_RunRaw_PreservesErrorFormatting(t *testing.T) {
	r := shRunner()
	_, err := r.RunRaw(context.Background(), []string{"sh", "-c", "echo nope >&2; exit 4"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exit code 4: nope")
}

func TestCommandMissing(t *testing.T) {
	r := NewLocalRunner(t.TempDir())
	_, err := r.RunRaw(context.Background(), []string{"lightjj-no-such-program", "pr", "list"})
	require.Error(t, err)
	assert.True(t, CommandMissing(err), err)
	assert.False(t, CommandMissing(&exitError{code: 1, output: "HTTP 502: Bad Gateway"}))
	assert.False(t, CommandMissing(&exitError{code: 255, output: "ssh: connect to host"}))
	assert.False(t, CommandMissing(nil))
}

func TestLocalRunner_RunRaw_HonorsRepoDir(t *testing.T) {
	// gh infers owner/repo from cwd. If RunRaw doesn't propagate RepoDir
	// to cmd.Dir, gh runs wherever lightjj was started and returns PRs
	// for the wrong repo (or none).
	// The tool is this test binary, which prints its cwd (TestMain): a shell's
	// pwd prints Git Bash's /tmp/... view of the directory on Windows.
	dir := t.TempDir()
	self, err := os.Executable()
	require.NoError(t, err)
	t.Setenv(argvDumpEnv, "1")
	r := &LocalRunner{Binary: "jj", RepoDir: dir}
	out, err := r.RunRaw(context.Background(), []string{self})
	require.NoError(t, err)
	ds := parseDumps(t, out)
	require.Len(t, ds, 1)
	// SameFile, not the names: darwin's TMPDIR is a symlink (/var → /private/var).
	want, err := os.Stat(dir)
	require.NoError(t, err)
	got, err := os.Stat(ds[0].cwd)
	require.NoError(t, err, "cwd %q", ds[0].cwd)
	assert.True(t, os.SameFile(want, got), "ran in %q, want %q", ds[0].cwd, dir)
}

func TestLocalRunner_Run_TrimsTrailingNewlines(t *testing.T) {
	r := shRunner()
	out, err := r.Run(context.Background(), []string{"-c", "printf 'line\n\n\n'"})
	require.NoError(t, err)
	assert.Equal(t, "line", string(out))
	assert.False(t, strings.HasSuffix(string(out), "\n"))
}

func TestLocalRunner_ReadBytes_PreservesTrailingNewline(t *testing.T) {
	// Contrast with Run_TrimsTrailingNewlines above — this is the point.
	// `jj file show` output is the file's byte content; trimming it corrupts
	// the merge-editor round trip (saved file loses its final \n).
	r := shRunner()
	out, err := r.ReadBytes(context.Background(), []string{"-c", "printf 'line1\nline2\n'"})
	require.NoError(t, err)
	assert.Equal(t, "line1\nline2\n", string(out))
}

func TestLocalRunner_ReadBytes_PreservesCRLF(t *testing.T) {
	// CRLF file ending through Run() would strip only the \n, leaving a lone
	// \r — which CM6 normalizes to \n (phantom line) while JS split('\n')
	// doesn't. ReadBytes must not touch it.
	r := shRunner()
	// printf makes the CR: a literal CR in the script is dropped by Git
	// Bash's sh on Windows, which reads scripts as text.
	out, err := r.ReadBytes(context.Background(), []string{"-c", `printf 'line\r\n'`})
	require.NoError(t, err)
	assert.Equal(t, "line\r\n", string(out))
}

func TestLocalRunner_ReadBytes_ExitWithStderr(t *testing.T) {
	r := shRunner()
	_, err := r.ReadBytes(context.Background(), []string{"-c", "echo oops >&2; exit 1"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exit code 1")
	assert.Contains(t, err.Error(), "oops")
}

func TestLocalRunner_prependJJFlags(t *testing.T) {
	// jj binary → inject --config=ui.log-word-wrap=false at argv[0]. Every
	// builder in internal/jj emits wrap-susceptible single-line templates;
	// injecting once here keeps per-builder args clean.
	jj := &LocalRunner{Binary: "jj"}
	got := jj.prependJJFlags([]string{"log", "-r", "@"})
	assert.Equal(t, []string{"--config=ui.log-word-wrap=false", "log", "-r", "@"}, got)

	// Absolute path to jj must also match — users with non-PATH installs.
	abs := &LocalRunner{Binary: "/usr/local/bin/jj"}
	assert.Equal(t, []string{"--config=ui.log-word-wrap=false", "log"}, abs.prependJJFlags([]string{"log"}))

	// Non-jj binary (RunRaw path for gh) → untouched. A jj flag in gh's argv
	// would make gh error out.
	gh := &LocalRunner{Binary: "gh"}
	assert.Equal(t, []string{"pr", "list"}, gh.prependJJFlags([]string{"pr", "list"}))
}

// ResolveWorkspaceRoot / probeWorkspace tests — these exec "jj" by PATH
// lookup, so a fake jj script installed ahead of the real one makes them
// hermetic (no real repo, no real jj needed). The fake's behavior is keyed on
// $1: "workspace" (the root resolution) vs anything else (the validity probe).

// fakeJJOnPath installs a fake `jj` shell script at the front of PATH for the
// duration of the test.
func fakeJJOnPath(t *testing.T, script string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in jj is a shell script, which Windows won't run as jj")
	}
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "jj"), []byte("#!/bin/sh\n"+script), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestResolveWorkspaceRoot_UsableWorkspace(t *testing.T) {
	root := t.TempDir()
	// `jj workspace root` resolves; the probe (`jj log -r @ ...`) succeeds.
	fakeJJOnPath(t, "if [ \"$1\" = workspace ]; then echo '"+root+"'; fi\nexit 0\n")

	got, err := ResolveWorkspaceRoot(root)
	require.NoError(t, err)
	assert.Equal(t, root, got)
}

func TestResolveWorkspaceRoot_ForgottenWorkspaceRejected(t *testing.T) {
	// `jj workspace root` exits 0 inside a FORGOTTEN workspace's directory,
	// but `@` doesn't resolve there. Without the probe, tab create/restore
	// mounts a tab where every request fails — and the startup restore loop
	// re-creates that broken tab on every launch.
	root := t.TempDir()
	fakeJJOnPath(t, "if [ \"$1\" = workspace ]; then echo '"+root+"'; exit 0; fi\n"+
		"echo 'Error: The current workspace has no working-copy commit' >&2\nexit 1\n")

	_, err := ResolveWorkspaceRoot(root)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "working-copy commit")
	assert.Contains(t, err.Error(), root)
}

func TestResolveWorkspaceRoot_NotARepo(t *testing.T) {
	fakeJJOnPath(t, "exit 1\n")
	_, err := ResolveWorkspaceRoot(t.TempDir())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a jj repository")
}

func TestResolveWorkspaceRoot_ProbeFailureWithoutStderr(t *testing.T) {
	// Probe failure with empty stderr falls back to the exec error so the
	// message is never blank.
	root := t.TempDir()
	fakeJJOnPath(t, "if [ \"$1\" = workspace ]; then echo '"+root+"'; exit 0; fi\nexit 7\n")

	_, err := ResolveWorkspaceRoot(root)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a usable jj workspace")
}

func TestResolveLocalTabPath_ForgottenWorkspaceRejected(t *testing.T) {
	// The TabResolve entry point (tab creation + startup restore) must reject
	// forgotten workspaces too — it delegates to ResolveWorkspaceRoot.
	root := t.TempDir()
	fakeJJOnPath(t, "if [ \"$1\" = workspace ]; then echo '"+root+"'; exit 0; fi\n"+
		"echo 'Error: The current workspace has no working-copy commit' >&2\nexit 1\n")

	_, err := ResolveLocalTabPath(root)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "working-copy commit")
}

// WriteFile symlink-escape tests — moved from handler tests when the check
// migrated from handleFileWrite to LocalRunner.WriteFile (SSH-mode file-write
// support). The handler does lexical validation; the runner owns filesystem
// reality checks.

func TestLocalRunner_WriteFile_Success(t *testing.T) {
	dir := t.TempDir()
	r := &LocalRunner{RepoDir: dir}

	err := r.WriteFile(context.Background(), "hello.txt", []byte("content"))
	require.NoError(t, err)

	got, err := os.ReadFile(filepath.Join(dir, "hello.txt"))
	require.NoError(t, err)
	assert.Equal(t, "content", string(got))
}

func TestLocalRunner_WriteFile_ParentSymlinkEscape(t *testing.T) {
	// A tracked symlink inside the repo (`escape/ -> /tmp/outside`) passes
	// lexical checks (path is `escape/evil.txt` — relative, no `..`) but
	// resolves outside the repo tree. EvalSymlinks on the parent catches it.
	dir := t.TempDir()
	outside := t.TempDir()
	require.NoError(t, os.Symlink(outside, filepath.Join(dir, "escape")))
	r := &LocalRunner{RepoDir: dir}

	err := r.WriteFile(context.Background(), "escape/evil.txt", []byte("pwned"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "escapes repository")

	_, statErr := os.Stat(filepath.Join(outside, "evil.txt"))
	assert.True(t, os.IsNotExist(statErr), "file should not have been written outside repo")
}

func TestLocalRunner_WriteFile_LeafSymlinkEscape(t *testing.T) {
	// A symlink AT the target file level (`link.txt -> /tmp/stolen`) passes
	// the parent check (parent IS the repo) but would follow the link to an
	// arbitrary path. Lstat on the target catches it.
	dir := t.TempDir()
	stolen := filepath.Join(t.TempDir(), "stolen.txt")
	require.NoError(t, os.Symlink(stolen, filepath.Join(dir, "link.txt")))
	r := &LocalRunner{RepoDir: dir}

	err := r.WriteFile(context.Background(), "link.txt", []byte("pwned"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "symlink")

	_, statErr := os.Stat(stolen)
	assert.True(t, os.IsNotExist(statErr), "file should not have been written via symlink")
}

func TestLocalRunner_WriteFile_NonexistentParent(t *testing.T) {
	// Unlike os.WriteFile (which would ENOENT), we surface "parent directory
	// does not exist" — EvalSymlinks fails on missing paths. Handler
	// translates this to 500, not 400; jj's tracked files always have
	// existing parents so this is a "shouldn't happen" guard.
	dir := t.TempDir()
	r := &LocalRunner{RepoDir: dir}

	err := r.WriteFile(context.Background(), "does/not/exist.txt", []byte("x"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "parent directory does not exist")
}

// mkdirs creates each of dirs under root.
func mkdirs(t *testing.T, root string, dirs ...string) {
	t.Helper()
	for _, d := range dirs {
		require.NoError(t, os.MkdirAll(filepath.Join(root, filepath.FromSlash(d)), 0o755))
	}
}

func TestLocalRunner_WriteFile_RefusesRepositoryStores(t *testing.T) {
	// No write may land in a .git or .jj, at any depth and however the path
	// reaches it: they hold the hooks and config git and jj run. The repo has
	// a colocated .git and .jj, a nested repository in sub/, a directory whose
	// .git is a file (a git worktree's), and symlinks into the stores, as a
	// tracked symlink would be checked out.
	dir := t.TempDir()
	mkdirs(t, dir, ".git/hooks", ".jj/repo", "sub/.git/hooks", "sub/.jj/repo", "worktree", "plain")
	gitFile := filepath.Join(dir, "worktree", ".git")
	require.NoError(t, os.WriteFile(gitFile, []byte("gitdir: elsewhere\n"), 0o644))
	require.NoError(t, os.Symlink(".git", filepath.Join(dir, "to-git")))
	require.NoError(t, os.Symlink(filepath.Join(".jj", "repo"), filepath.Join(dir, "to-jj-repo")))
	require.NoError(t, os.Symlink(filepath.Join(dir, ".git", "hooks"), filepath.Join(dir, "to-hooks")))
	r := &LocalRunner{RepoDir: dir}

	for _, c := range []struct{ path, lands string }{
		{"to-git/hooks/pre-commit", ".git/hooks/pre-commit"},
		{"to-jj-repo/config.toml", ".jj/repo/config.toml"},
		{"to-hooks/pre-commit", ".git/hooks/pre-commit"},
		{"sub/.git/hooks/pre-commit", "sub/.git/hooks/pre-commit"},
		{"sub/.jj/repo/config.toml", "sub/.jj/repo/config.toml"},
		{"plain/.git", "plain/.git"},
		{"plain/.jj", "plain/.jj"},
	} {
		t.Run(c.path, func(t *testing.T) {
			err := r.WriteFile(context.Background(), filepath.FromSlash(c.path), []byte("pwned"))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "cannot write to a repository's")
			_, statErr := os.Lstat(filepath.Join(dir, filepath.FromSlash(c.lands)))
			assert.True(t, os.IsNotExist(statErr), "nothing may be left at %s", c.lands)
		})
	}

	t.Run("worktree/.git", func(t *testing.T) {
		err := r.WriteFile(context.Background(), filepath.Join("worktree", ".git"), []byte("gitdir: /x\n"))
		require.Error(t, err)
		got, readErr := os.ReadFile(gitFile)
		require.NoError(t, readErr)
		assert.Equal(t, "gitdir: elsewhere\n", string(got))
	})
}

func TestLocalRunner_WriteFile_OrdinaryPathsStillWrite(t *testing.T) {
	// The store check refuses only the stores: names that merely start like
	// one, the working tree of a nested repository, and a directory symlink
	// that stays inside the repo all write as before.
	dir := t.TempDir()
	mkdirs(t, dir, ".git/hooks", ".jj/repo", ".github/workflows", "sub/.git", "src", "documentation")
	require.NoError(t, os.Symlink("documentation", filepath.Join(dir, "docs")))
	r := &LocalRunner{RepoDir: dir}

	for _, c := range []struct{ path, lands string }{
		{".gitignore", ".gitignore"},
		{".gitmodules", ".gitmodules"},
		{".jjconfig.toml", ".jjconfig.toml"},
		{".github/workflows/ci.yml", ".github/workflows/ci.yml"},
		{"src/.gitkeep", "src/.gitkeep"},
		{"sub/README.md", "sub/README.md"},
		{"docs/guide.md", "documentation/guide.md"},
	} {
		t.Run(c.path, func(t *testing.T) {
			require.NoError(t, r.WriteFile(context.Background(), filepath.FromSlash(c.path), []byte(c.path)))
			got, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(c.lands)))
			require.NoError(t, err)
			assert.Equal(t, c.path, string(got))
		})
	}
}

func TestLocalRunner_WriteFile_RepoDirThroughSymlink(t *testing.T) {
	// RepoDir as spelled may go through a symlink (macOS's TMPDIR does, and a
	// user may open the repo by a linked path): both sides of the containment
	// check are resolved, so it still contains its own files, and its stores
	// are still found.
	repoDir := t.TempDir()
	mkdirs(t, repoDir, ".git", "src")
	link := filepath.Join(t.TempDir(), "repo")
	require.NoError(t, os.Symlink(repoDir, link))
	r := &LocalRunner{RepoDir: link}

	require.NoError(t, r.WriteFile(context.Background(), filepath.Join("src", "a.go"), []byte("package a\n")))
	got, err := os.ReadFile(filepath.Join(repoDir, "src", "a.go"))
	require.NoError(t, err)
	assert.Equal(t, "package a\n", string(got))

	err = r.WriteFile(context.Background(), filepath.Join(".git", "config"), []byte("x"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot write to a repository's .git")
}

func TestCheckFile_RefusesALinkAsTheFile(t *testing.T) {
	// checkWriteTarget refuses a link before it creates anything, but not one
	// put there since, which is why checkFile looks again: it refuses any
	// entry that leads elsewhere.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	mkdirs(t, dir, "src", "docs")
	src := filepath.Join(dir, "src")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "docs", "a"), []byte("a"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(src, "plain"), []byte("p"), 0o644))
	require.NoError(t, os.Symlink(filepath.Join("..", "docs", "a"), filepath.Join(src, "link")))

	_, err = checkFile(filepath.Join(src, "link"), src, src)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot write to a link")
	_, err = checkFile(filepath.Join(src, "plain"), src, src)
	assert.NoError(t, err)
}

func TestCheckLocalName_POSIX(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows refuses these; local_windows_test.go")
	}
	// Elsewhere a colon, a Windows device name and a trailing space or period
	// are all part of an ordinary file name, which a POSIX checkout can hold.
	for _, p := range []string{"src/a.go:x", "aa:b/c", "nul", "src/con", "src/a.go.", "src /a.go", ".. /x", "...", "..data/x"} {
		assert.NoError(t, CheckLocalName(filepath.FromSlash(p)), p)
	}
}

func TestLocalRunner_WriteFile_KeepsNamesEndingInASpaceOrPeriod(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows drops a trailing space or period; local_windows_test.go")
	}
	// Elsewhere a trailing space or period, or a name that begins with dots,
	// is part of the name, and such a file saves under exactly that name.
	dir := t.TempDir()
	mkdirs(t, dir, "x ", "x.", "...", "..data")
	r := &LocalRunner{RepoDir: dir}

	for _, p := range []string{"x /probe", "x./probe", "probe.", "probe ", ".../probe", "..data/probe", "..probe"} {
		p = filepath.FromSlash(p)
		require.NoError(t, r.WriteFile(context.Background(), p, []byte(p)), p)
		got, err := os.ReadFile(filepath.Join(dir, p))
		require.NoError(t, err, p)
		assert.Equal(t, p, string(got))
	}
}

// otherNames, where set (Windows), returns more names the file system keeps for
// path than the ones respell makes.
var otherNames func(path string) []string

// respell returns other ways to write the name of an entry that some file
// systems resolve to that entry. Which of them do is up to the file system,
// so tests keep only those that os.SameFile confirms (sameEntryNames).
func respell(name string) []string {
	return []string{strings.ToUpper(name), name + "."}
}

// sameEntryNames returns the names, other than its own, under which this file
// system finds the existing entry at path.
func sameEntryNames(t *testing.T, path string) []string {
	t.Helper()
	want, err := os.Stat(path)
	require.NoError(t, err)
	candidates := respell(filepath.Base(path))
	if otherNames != nil {
		candidates = append(candidates, otherNames(path)...)
	}
	var names []string
	for _, c := range candidates {
		if got, err := os.Stat(filepath.Join(filepath.Dir(path), c)); err == nil && os.SameFile(got, want) {
			names = append(names, c)
		}
	}
	return names
}

func TestLocalRunner_WriteFile_RefusesStoresByAnyName(t *testing.T) {
	// The store check compares identities, so it holds for every name the file
	// system accepts for a store, not just the one the validator spells out.
	// Linux file systems accept none but its own; macOS's and Windows' accept
	// several by default, which is where this test has something to check.
	dir := t.TempDir()
	mkdirs(t, dir, ".git/hooks", ".jj/repo", "sub/.git/hooks", "plain")
	r := &LocalRunner{RepoDir: dir}
	tried := 0

	for _, store := range []string{".git", ".jj", filepath.Join("sub", ".git")} {
		for _, name := range sameEntryNames(t, filepath.Join(dir, store)) {
			p := filepath.Join(filepath.Dir(store), name, "probe")
			tried++
			t.Run(p, func(t *testing.T) {
				require.Error(t, r.WriteFile(context.Background(), p, []byte("pwned")))
				// On Windows WriteFile refuses a name ending in a period
				// first; the store check behind that must refuse it too.
				_, err := checkWriteTarget(dir, filepath.Join(dir, p))
				require.Error(t, err)
				assert.Contains(t, err.Error(), "cannot write to a repository's")
				_, statErr := os.Stat(filepath.Join(dir, store, "probe"))
				assert.True(t, os.IsNotExist(statErr), "nothing may be written in %s", store)
			})
		}
	}

	// An entry that doesn't exist yet: a name the file system turns into a
	// store's as it creates it. Only respellings that hold for the existing
	// stores above can be expected to.
	for _, store := range []string{".git", ".jj"} {
		accepted := sameEntryNames(t, filepath.Join(dir, store))
		for _, name := range respell(store) {
			if !slices.Contains(accepted, name) {
				continue
			}
			p := filepath.Join("plain", name)
			tried++
			t.Run(p, func(t *testing.T) {
				require.Error(t, r.WriteFile(context.Background(), p, []byte("gitdir: /x\n")))
				// On Windows WriteFile refuses a name ending in a period
				// first; the store check behind that must refuse it too.
				_, err := checkWriteTarget(dir, filepath.Join(dir, p))
				require.Error(t, err)
				assert.Contains(t, err.Error(), "cannot write to a repository's")
				_, statErr := os.Lstat(filepath.Join(dir, "plain", store))
				assert.True(t, os.IsNotExist(statErr), "nothing may be left in plain/")
			})
		}
	}

	if tried == 0 {
		// Windows always accepts other names; a CI Mac's default APFS volume
		// ignores letter case. Anywhere else there may be nothing to try.
		ci := os.Getenv("CI")
		if runtime.GOOS == "windows" || (runtime.GOOS == "darwin" && ci != "" && ci != "false") {
			t.Fatal("this file system accepted no other name for a store; the test checked nothing")
		}
		t.Skip("this file system accepts no other name for a store")
	}
}

// literalName, where set (Windows), spells path so the file system takes its
// last name exactly as written.
var literalName = func(path string) string { return path }

func TestLocalRunner_WriteFile_LandsInTheDirectoryItChecked(t *testing.T) {
	// The checks resolve the parent's path and compare names, but the write
	// opens the path as given, and a file system can read a name differently
	// from both. Whatever the names, the write lands in the directory the
	// checks looked at, or nowhere.
	base := t.TempDir()
	dir := filepath.Join(base, "work")
	mkdirs(t, dir, ".git/hooks", "src", "x/hooks")
	r := &LocalRunner{RepoDir: dir}

	t.Run("sibling", func(t *testing.T) {
		sibling := filepath.Join(base, "wor\u212A")
		if err := os.Mkdir(sibling, 0o755); errors.Is(err, fs.ErrExist) {
			if runtime.GOOS == "windows" {
				t.Fatal("NTFS took the two names for one directory; the test checked nothing")
			}
			t.Skip("this file system takes the two names for one directory")
		} else {
			require.NoError(t, err)
		}
		mkdirs(t, sibling, "src")
		require.NoError(t, os.Symlink(sibling, filepath.Join(dir, "to-sibling")))
		require.NoError(t, os.Symlink(filepath.Join(sibling, "src"), filepath.Join(dir, "to-sibling-src")))

		for _, c := range []struct{ path, lands string }{
			{filepath.Join("to-sibling", "probe"), filepath.Join(sibling, "probe")},
			{filepath.Join("to-sibling-src", "probe"), filepath.Join(sibling, "src", "probe")},
		} {
			err := r.WriteFile(context.Background(), c.path, []byte("x"))
			require.Error(t, err, c.path)
			_, statErr := os.Lstat(c.lands)
			assert.True(t, os.IsNotExist(statErr), "nothing may be written at %s", c.lands)
		}
	})

	t.Run("trailing space", func(t *testing.T) {
		mkdirs(t, dir, ".git/sub")
		require.NoError(t, os.Symlink(".git", literalName(filepath.Join(dir, "x "))))
		require.NoError(t, os.Symlink(filepath.Join("..", ".git", "linked"), filepath.Join(dir, "x", "linked")))
		require.NoError(t, os.Symlink(filepath.Join("..", ".git", "sub"), filepath.Join(dir, "x", "sub")))
		for _, c := range []struct {
			path  string
			never []string
		}{
			{"hooks/pre-commit", []string{".git/hooks/pre-commit", "x/hooks/pre-commit"}},
			{"probe", []string{".git/probe", "x/probe"}},
			{"linked", []string{".git/linked"}},
			{"sub/probe", []string{".git/sub/probe"}},
		} {
			p := filepath.Join("x ", filepath.FromSlash(c.path))
			assert.Error(t, r.WriteFile(context.Background(), p, []byte("x")), p)
			// On Windows WriteFile refuses the name itself first; the checks
			// behind that must refuse the path too.
			_, err := checkWriteTarget(dir, filepath.Join(dir, p))
			assert.Error(t, err, p)
			for _, at := range c.never {
				_, statErr := os.Lstat(filepath.Join(dir, filepath.FromSlash(at)))
				assert.True(t, os.IsNotExist(statErr), "nothing may be written at %s", at)
			}
		}
	})
}

func TestLocalRunner_WriteFile_ReportsAFileItCouldNotRemove(t *testing.T) {
	// A refused file that the write created is removed again. If that fails
	// (Windows refuses while another program holds the file open), the error
	// says so as well as why the write was refused.
	dir := t.TempDir()
	mkdirs(t, dir, "plain")
	removeFile = func(string) error { return errors.New("file is held open") }
	t.Cleanup(func() { removeFile = os.Remove })
	r := &LocalRunner{RepoDir: dir}

	err := r.WriteFile(context.Background(), filepath.Join("plain", ".git"), []byte("gitdir: /x\n"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot write to a repository's .git")
	assert.Contains(t, err.Error(), "file is held open")
}

func TestLocalRunner_WriteFile_ARefusedSaveLeavesOtherFilesAlone(t *testing.T) {
	// A refused save removes the empty file it made, and nothing else: not a
	// file or a link that another program has put there meanwhile.
	rename := func(content string) func(t *testing.T, dir, target string) {
		return func(t *testing.T, dir, target string) {
			tmp := filepath.Join(dir, "tmp")
			require.NoError(t, os.WriteFile(tmp, []byte(content), 0o644))
			require.NoError(t, os.Rename(tmp, target))
		}
	}
	for _, c := range []struct {
		name string
		put  func(t *testing.T, dir, target string)
		want string
	}{
		{"a file", rename("theirs"), "theirs"},
		{"an empty file", rename(""), ""},
		{"a link", func(t *testing.T, dir, target string) {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "linked"), []byte("theirs"), 0o644))
			require.NoError(t, os.Remove(target)) // the link may get the freed inode
			require.NoError(t, os.Symlink(filepath.Join(dir, "linked"), target))
		}, "theirs"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			mkdirs(t, dir, "plain")
			target := filepath.Join(dir, "plain", ".git") // refused whatever it is
			create := createEmpty
			createEmpty = func(path string) (os.FileInfo, error) {
				made, err := create(path)
				c.put(t, dir, target)
				return made, err
			}
			t.Cleanup(func() { createEmpty = create })

			r := &LocalRunner{RepoDir: dir}
			require.Error(t, r.WriteFile(context.Background(), filepath.Join("plain", ".git"), []byte("gitdir: /x\n")))
			got, err := os.ReadFile(target)
			require.NoError(t, err, "the other program's entry stays")
			assert.Equal(t, c.want, string(got))
		})
	}
}

// beforeOpen runs change before each of the next opens WriteFile makes for the
// content, after its checks; change gets the open's number, from 1.
func beforeOpen(t *testing.T, change func(n int)) *int {
	t.Helper()
	n := 0
	openFile = func(name string, flag int, perm os.FileMode) (*os.File, error) {
		n++
		change(n)
		return os.OpenFile(name, flag, perm)
	}
	t.Cleanup(func() { openFile = os.OpenFile })
	return &n
}

func TestLocalRunner_WriteFile_WritesOnlyTheFileItChecked(t *testing.T) {
	// The path may name another entry by the time the write opens it. The
	// save then goes to a file that passed the checks, or nowhere.
	const old = "old, and longer than the new content"
	setup := func(t *testing.T) (r *LocalRunner, src, other string) {
		dir := t.TempDir()
		mkdirs(t, dir, "src", "docs")
		src, other = filepath.Join(dir, "src"), filepath.Join(dir, "docs", "a.go")
		require.NoError(t, os.WriteFile(filepath.Join(src, "a.go"), []byte(old), 0o644))
		require.NoError(t, os.WriteFile(other, []byte("other"), 0o644))
		return &LocalRunner{RepoDir: dir}, src, other
	}
	contents := func(t *testing.T, path string) string {
		t.Helper()
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		return string(got)
	}
	save := func(r *LocalRunner, name string) error {
		return r.WriteFile(context.Background(), filepath.Join("src", name), []byte("new"))
	}

	t.Run("a link in the file's place", func(t *testing.T) {
		for _, name := range []string{"a.go", "added.go"} {
			r, src, other := setup(t)
			beforeOpen(t, func(n int) {
				if n == 1 {
					require.NoError(t, os.Remove(filepath.Join(src, name)))
					require.NoError(t, os.Symlink(other, filepath.Join(src, name)))
				}
			})
			assert.ErrorContains(t, save(r, name), "symlink", name)
			assert.Equal(t, "other", contents(t, other), name)
		}
	})

	t.Run("a link in the directory's place", func(t *testing.T) {
		r, src, other := setup(t)
		// Only while the file is opened, so the checks see the directory.
		openFile = func(name string, flag int, perm os.FileMode) (*os.File, error) {
			require.NoError(t, os.Rename(src, src+".moved"))
			require.NoError(t, os.Symlink(filepath.Dir(other), src))
			f, err := os.OpenFile(name, flag, perm)
			require.NoError(t, os.Remove(src))
			require.NoError(t, os.Rename(src+".moved", src))
			return f, err
		}
		t.Cleanup(func() { openFile = os.OpenFile })
		assert.ErrorIs(t, save(r, "a.go"), errReplaced)
		assert.Equal(t, "other", contents(t, other))
		assert.Equal(t, old, contents(t, filepath.Join(src, "a.go")))
	})

	t.Run("a new file each time", func(t *testing.T) {
		r, src, _ := setup(t)
		replace := func(int) {
			tmp := filepath.Join(src, "tmp")
			require.NoError(t, os.WriteFile(tmp, []byte("theirs"), 0o644))
			require.NoError(t, os.Rename(tmp, filepath.Join(src, "a.go")))
		}
		n := beforeOpen(t, replace)
		assert.ErrorIs(t, save(r, "a.go"), errReplaced)
		assert.Equal(t, 2, *n, "checked again once, not for as long as it takes")
		assert.Equal(t, "theirs", contents(t, filepath.Join(src, "a.go")))
	})

	t.Run("a new file, as an editor saves", func(t *testing.T) {
		r, src, _ := setup(t)
		beforeOpen(t, func(n int) {
			if n == 1 {
				tmp := filepath.Join(src, "tmp")
				require.NoError(t, os.WriteFile(tmp, []byte("theirs"), 0o644))
				require.NoError(t, os.Rename(tmp, filepath.Join(src, "a.go")))
			}
		})
		require.NoError(t, save(r, "a.go"))
		assert.Equal(t, "new", contents(t, filepath.Join(src, "a.go")))
	})

	t.Run("no file", func(t *testing.T) {
		r, src, _ := setup(t)
		beforeOpen(t, func(n int) {
			if n == 1 {
				require.NoError(t, os.Remove(filepath.Join(src, "a.go")))
			}
		})
		require.NoError(t, save(r, "a.go"))
		assert.Equal(t, "new", contents(t, filepath.Join(src, "a.go")))
	})
}

func TestLocalRunner_WriteFile_KeepsTheFile(t *testing.T) {
	// A save replaces what the file holds, not the file: its mode and its
	// other hard links stay, and the content lands byte for byte.
	dir := t.TempDir()
	p, linked := filepath.Join(dir, "run.sh"), filepath.Join(dir, "linked.sh")
	require.NoError(t, os.WriteFile(p, []byte("a much longer old content"), 0o644))
	require.NoError(t, os.Chmod(p, 0o750))
	require.NoError(t, os.Link(p, linked))
	r := &LocalRunner{RepoDir: dir}

	content := "one\r\ntwo\nthree\rno end"
	require.NoError(t, r.WriteFile(context.Background(), "run.sh", []byte(content)))
	got, err := os.ReadFile(linked)
	require.NoError(t, err)
	assert.Equal(t, content, string(got))
	if runtime.GOOS != "windows" { // Windows keeps only a read-only flag
		fi, err := os.Stat(p)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o750), fi.Mode().Perm())
	}

	require.NoError(t, r.WriteFile(context.Background(), "run.sh", nil))
	fi, err := os.Stat(p)
	require.NoError(t, err)
	assert.Zero(t, fi.Size())
}
