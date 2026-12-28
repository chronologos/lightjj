package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// SSH mode's WriteFile checks on the remote where a write lands, by the rules
// LocalRunner's checkWriteTarget applies (local_test.go). These tests run the
// check through the stand-in remote of ssh_shells_test.go, under each remote
// sh installed, since it is the remote's sh and its test that do the work.

// skipWithoutStandIn skips where newRemote can't stand up a remote.
func skipWithoutStandIn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in remote can't run on Windows (see newRemote)")
	}
}

// eachRemoteSh runs f against a stand-in remote for the remote's own sh and
// each other sh installed.
func eachRemoteSh(t *testing.T, f func(t *testing.T, rm *remote)) {
	skipWithoutStandIn(t)
	login, err := exec.LookPath("sh")
	require.NoError(t, err)
	shs := shellsToTest([]string{"dash", "bash", "zsh", "ksh", "mksh", "posh", "busybox"}, "")
	shs["sh"] = "" // the remote's own
	for name, sh := range shs {
		t.Run(name, func(t *testing.T) {
			f(t, newRemote(t, login, sh))
		})
	}
}

func TestSSHRunner_WriteFile_RefusesRepositoryStores(t *testing.T) {
	// The cases of TestLocalRunner_WriteFile_RefusesRepositoryStores, plus a
	// directory whose name ends in a newline, under the stand-in remote's
	// repository path, which holds quotes, a backslash, $HOME and non-ASCII.
	eachRemoteSh(t, func(t *testing.T, rm *remote) {
		dir := rm.repo
		mkdirs(t, dir, ".git/hooks", ".jj/repo", "sub/.git/hooks", "sub/.jj/repo", "worktree", "plain", "nl\n\n/.git")
		gitFile := filepath.Join(dir, "worktree", ".git")
		require.NoError(t, os.WriteFile(gitFile, []byte("gitdir: elsewhere\n"), 0o644))
		require.NoError(t, os.Symlink(".git", filepath.Join(dir, "to-git")))
		require.NoError(t, os.Symlink(filepath.Join(".jj", "repo"), filepath.Join(dir, "to-jj-repo")))
		require.NoError(t, os.Symlink(filepath.Join(dir, ".git", "hooks"), filepath.Join(dir, "to-hooks")))
		ctx := context.Background()

		for _, c := range []struct{ path, lands string }{
			{"to-git/hooks/pre-commit", ".git/hooks/pre-commit"},
			{"to-jj-repo/config.toml", ".jj/repo/config.toml"},
			{"to-hooks/pre-commit", ".git/hooks/pre-commit"},
			{"sub/.git/hooks/pre-commit", "sub/.git/hooks/pre-commit"},
			{"sub/.jj/repo/config.toml", "sub/.jj/repo/config.toml"},
			{"nl\n\n/.git/config", "nl\n\n/.git/config"},
			{"plain/.git", "plain/.git"},
			{"plain/.jj", "plain/.jj"},
		} {
			err := rm.r.WriteFile(ctx, c.path, []byte("x"))
			if assert.Error(t, err, c.path) {
				assert.Contains(t, err.Error(), "cannot write to a repository's", c.path)
			}
			_, statErr := os.Lstat(filepath.Join(dir, c.lands))
			assert.True(t, os.IsNotExist(statErr), "nothing may be left at %q", c.lands)
		}

		err := rm.r.WriteFile(ctx, "worktree/.git", []byte("gitdir: /x\n"))
		assert.Error(t, err)
		got, readErr := os.ReadFile(gitFile)
		require.NoError(t, readErr)
		assert.Equal(t, "gitdir: elsewhere\n", string(got))
	})
}

func TestSSHRunner_WriteFile_StaysInTheRepository(t *testing.T) {
	// The cases of local mode's escape tests: a directory symlink that leads
	// out of the repository, a file that is a symlink, and a directory that
	// isn't there.
	eachRemoteSh(t, func(t *testing.T, rm *remote) {
		outside := t.TempDir()
		require.NoError(t, os.Symlink(outside, filepath.Join(rm.repo, "escape")))
		stolen := filepath.Join(outside, "stolen.txt")
		require.NoError(t, os.Symlink(stolen, filepath.Join(rm.repo, "link.txt")))
		ctx := context.Background()

		for path, want := range map[string]string{
			"escape/evil.txt":    "path escapes repository",
			"link.txt":           "cannot write to symlink",
			"does/not/exist.txt": "parent directory does not exist",
		} {
			err := rm.r.WriteFile(ctx, path, []byte("x"))
			if assert.Error(t, err, path) {
				assert.Contains(t, err.Error(), want, path)
			}
		}
		entries, err := os.ReadDir(outside)
		require.NoError(t, err)
		assert.Empty(t, entries, "nothing may be written outside the repository")

		// A repository path is matched as written, never as a pattern: its
		// sibling here matches it read as one.
		root := filepath.Dir(rm.repo)
		globRepo := filepath.Join(root, "g[l]ob*?")
		sibling := filepath.Join(root, "glob-sibling")
		mkdirs(t, root, filepath.Base(globRepo), filepath.Join(filepath.Base(sibling), "sub"))
		require.NoError(t, os.Symlink(sibling, filepath.Join(globRepo, "next-door")))
		for _, p := range []string{"next-door/f.txt", "next-door/sub/f.txt"} {
			err = rm.r.ForRepo(globRepo).WriteFile(ctx, p, []byte("x"))
			if assert.Error(t, err, p) {
				assert.Contains(t, err.Error(), "path escapes repository", p)
			}
		}
		for _, p := range []string{"f.txt", "sub/f.txt"} {
			_, statErr := os.Lstat(filepath.Join(sibling, p))
			assert.True(t, os.IsNotExist(statErr), "nothing may be written in the sibling")
		}
	})
}

func TestSSHRunner_WriteFile_OrdinaryPathsStillWrite(t *testing.T) {
	// The cases of TestLocalRunner_WriteFile_OrdinaryPathsStillWrite, plus a
	// directory with quotes, a backslash, $HOME and a newline in its name,
	// and an existing file, which is replaced and keeps its mode.
	eachRemoteSh(t, func(t *testing.T, rm *remote) {
		t.Setenv("TMPDIR", t.TempDir())
		dir := rm.repo
		odd := "d 'q' \\ $HOME ü\n"
		mkdirs(t, dir, ".git/hooks", ".jj/repo", ".github/workflows", "sub/.git", "src", "documentation", odd)
		require.NoError(t, os.Symlink("documentation", filepath.Join(dir, "docs")))
		existing := filepath.Join(dir, "src", "main.go")
		require.NoError(t, os.WriteFile(existing, []byte("a longer file than the one written over it\n"), 0o600))
		linked := filepath.Join(dir, "src", "linked")
		require.NoError(t, os.Link(existing, linked))
		ctx := context.Background()

		for _, c := range []struct{ path, lands string }{
			{".gitignore", ".gitignore"},
			{".gitmodules", ".gitmodules"},
			{".jjconfig.toml", ".jjconfig.toml"},
			{".github/workflows/ci.yml", ".github/workflows/ci.yml"},
			{"src/.gitkeep", "src/.gitkeep"},
			{"src/main.go", "src/main.go"},
			{"sub/README.md", "sub/README.md"},
			{"docs/guide.md", "documentation/guide.md"},
			{odd + "/f 'x'.txt", odd + "/f 'x'.txt"},
		} {
			if !assert.NoError(t, rm.r.WriteFile(ctx, c.path, []byte(c.path)), c.path) {
				continue
			}
			got, err := os.ReadFile(filepath.Join(dir, c.lands))
			require.NoError(t, err)
			assert.Equal(t, c.path, string(got))
		}
		info, err := os.Stat(existing)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
		link, err := os.Stat(linked)
		require.NoError(t, err)
		assert.True(t, os.SameFile(info, link), "the file itself is written, not put in its place")
		assert.Empty(t, received(t, rm))
	})
}

// received is what receiveScript has left on the remote, which should be nothing.
// The test has to have a TMPDIR of its own: other tests' content waits there too.
func received(t *testing.T, rm *remote) []string {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(os.Getenv("TMPDIR"), "lightjj-in*"))
	require.NoError(t, err)
	entries, err := os.ReadDir(filepath.Join(rm.repo, ".jj")) // no Glob: the path holds a backslash
	if !os.IsNotExist(err) {
		require.NoError(t, err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "lightjj-in") {
			left = append(left, e.Name())
		}
	}
	return left
}

func TestSSHRunner_WriteFile_CutMidway(t *testing.T) {
	// However much of a save arrives before the connection breaks, the file is
	// the old one or the new one, a file that wasn't there isn't there in part,
	// and nothing is left behind.
	const old = "the old text\n"
	content := strings.Repeat("the new text, line after line\n", 5000)
	eachRemoteSh(t, func(t *testing.T, rm *remote) {
		t.Setenv("TMPDIR", t.TempDir())
		mkdirs(t, rm.repo, ".jj")
		file, added := filepath.Join(rm.repo, "f"), filepath.Join(rm.repo, "new")
		ctx := context.Background()
		require.NoError(t, rm.r.checkShell(ctx))

		for _, arrived := range []int{0, 1, 70000, len(content) - 1, len(content)} {
			whole := arrived == len(content)
			require.NoError(t, os.WriteFile(file, []byte(old), 0o755))
			t.Setenv("LIGHTJJ_SSH_CUT", strconv.Itoa(arrived))
			for _, name := range []string{"f", "new"} {
				err := rm.r.WriteFile(ctx, name, []byte(content))
				assert.EqualError(t, err, "SSH connection to example lost — the file is either unchanged or saved whole")
				assert.True(t, ConnectionLost(err))
			}

			got, err := os.ReadFile(file)
			require.NoError(t, err)
			want := old
			if whole {
				want = content
			}
			assert.True(t, want == string(got), "%d bytes arrived: the file has %d bytes, not the %d of its old or new text", arrived, len(got), len(want))
			got, err = os.ReadFile(added)
			if whole {
				require.NoError(t, err)
				assert.True(t, content == string(got), "%d bytes in the new file", len(got))
			} else {
				assert.True(t, os.IsNotExist(err), "%d bytes arrived: a new file of %d bytes is there", arrived, len(got))
				_ = os.Remove(added)
			}
			assert.Empty(t, received(t, rm))
		}
	})
}

func TestSSHRunner_WriteFile_ReceivesInTheTempDir(t *testing.T) {
	// Where the repository has no .jj to write to, the content waits in the
	// temp directory.
	eachRemoteSh(t, func(t *testing.T, rm *remote) {
		tmp := filepath.Join(t.TempDir(), "a tmp")
		require.NoError(t, os.Mkdir(tmp, 0o700))
		t.Setenv("TMPDIR", tmp)
		require.NoError(t, rm.r.WriteFile(context.Background(), "f", []byte("text\n")))
		got, err := os.ReadFile(filepath.Join(rm.repo, "f"))
		require.NoError(t, err)
		assert.Equal(t, "text\n", string(got))
		assert.Empty(t, received(t, rm))

		// Nor there: refused, and the file is untouched.
		t.Setenv("TMPDIR", filepath.Join(tmp, "missing"))
		require.Error(t, rm.r.WriteFile(context.Background(), "f", []byte("other\n")))
		got, err = os.ReadFile(filepath.Join(rm.repo, "f"))
		require.NoError(t, err)
		assert.Equal(t, "text\n", string(got))
	})
}

func TestSSHRunner_InputCutMidway(t *testing.T) {
	// jj doesn't run on a part of its input: describe --stdin would take it for
	// the whole description.
	eachRemoteSh(t, func(t *testing.T, rm *remote) {
		t.Setenv("TMPDIR", t.TempDir())
		mkdirs(t, rm.repo, ".jj")
		ctx := context.Background()
		require.NoError(t, rm.r.checkShell(ctx))
		ran := filepath.Join(rm.home, "ran")
		t.Setenv("LIGHTJJ_TEST_FIRST_LOG", ran)
		const text = "a description\n\nof some length\n"

		for _, arrived := range []int{0, 5, len(text)} {
			t.Setenv("LIGHTJJ_SSH_CUT", strconv.Itoa(arrived))
			_, _, err := rm.r.RunForMutation(ctx, []string{firstArg}, text)
			assert.True(t, ConnectionLost(err), "%v", err)
			b, err := os.ReadFile(ran)
			if arrived < len(text) {
				assert.True(t, os.IsNotExist(err), "jj ran with %d bytes of its input", arrived)
				_ = os.Remove(ran)
				continue
			}
			require.NoError(t, err)
			ds := parseDumps(t, b)
			require.Len(t, ds, 1)
			assert.Equal(t, text, ds[0].stdin)
		}
		assert.Empty(t, received(t, rm))
	})
}

func TestSSHRunner_WriteFile_RepoPathThroughSymlink(t *testing.T) {
	// As TestLocalRunner_WriteFile_RepoDirThroughSymlink: both sides of the
	// containment check are resolved, so a repository opened by a linked
	// path still contains its own files, and its stores are still found.
	eachRemoteSh(t, func(t *testing.T, rm *remote) {
		mkdirs(t, rm.repo, ".git", "src")
		link := filepath.Join(t.TempDir(), "repo")
		require.NoError(t, os.Symlink(rm.repo, link))
		r := rm.r.ForRepo(link)
		ctx := context.Background()

		require.NoError(t, r.WriteFile(ctx, "src/a.go", []byte("package a\n")))
		got, err := os.ReadFile(filepath.Join(rm.repo, "src", "a.go"))
		require.NoError(t, err)
		assert.Equal(t, "package a\n", string(got))

		err = r.WriteFile(ctx, ".git/config", []byte("x"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot write to a repository's .git")
	})
}

func TestSSHRunner_WriteFile_RepositoryAtRoot(t *testing.T) {
	// A repository at / contains every path: its files are written as any
	// other repository's, and a store deep below it is still refused.
	eachRemoteSh(t, func(t *testing.T, rm *remote) {
		mkdirs(t, rm.repo, ".git", "src")
		r := rm.r.ForRepo("/")
		rel := strings.TrimPrefix(filepath.ToSlash(rm.repo), "/")
		ctx := context.Background()

		require.NoError(t, r.WriteFile(ctx, rel+"/src/a.go", []byte("package a\n")))
		got, err := os.ReadFile(filepath.Join(rm.repo, "src", "a.go"))
		require.NoError(t, err)
		assert.Equal(t, "package a\n", string(got))

		err = r.WriteFile(ctx, rel+"/.git/config", []byte("x"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "cannot write to a repository's .git")
		_, statErr := os.Lstat(filepath.Join(rm.repo, ".git", "config"))
		assert.True(t, os.IsNotExist(statErr), "nothing may be left in .git")
	})
}

func TestSSHRunner_WriteFile_RefusesStoresByAnyName(t *testing.T) {
	// As TestLocalRunner_WriteFile_RefusesStoresByAnyName, on the stand-in
	// remote, whose file system is this one: the names it accepts for a
	// store are refused like the store's own. Linux file systems accept none
	// but its own; a Mac's default volume ignores letter case.
	eachRemoteSh(t, func(t *testing.T, rm *remote) {
		dir := rm.repo
		mkdirs(t, dir, ".git/hooks", ".jj/repo", "sub/.git/hooks", "plain")
		ctx := context.Background()
		tried := 0

		for _, store := range []string{".git", ".jj", "sub/.git"} {
			for _, name := range sameEntryNames(t, filepath.Join(dir, store)) {
				// The name, and a symlink to it: the directory the remote
				// resolves to then goes by that name too.
				link := filepath.Join(filepath.Dir(store), "link"+strconv.Itoa(tried))
				require.NoError(t, os.Symlink(name, filepath.Join(dir, link)))
				for _, p := range []string{filepath.Join(filepath.Dir(store), name, "probe"), filepath.Join(link, "probe")} {
					tried++
					err := rm.r.WriteFile(ctx, p, []byte("x"))
					if assert.Error(t, err, p) {
						assert.Contains(t, err.Error(), "cannot write to a repository's", p)
					}
					_, statErr := os.Stat(filepath.Join(dir, store, "probe"))
					assert.True(t, os.IsNotExist(statErr), "nothing may be written in %s", store)
				}
			}
		}
		for _, store := range []string{".git", ".jj"} {
			accepted := sameEntryNames(t, filepath.Join(dir, store))
			for _, name := range respell(store) {
				if !slices.Contains(accepted, name) {
					continue
				}
				p := filepath.Join("plain", name)
				tried++
				err := rm.r.WriteFile(ctx, p, []byte("gitdir: /x\n"))
				if assert.Error(t, err, p) {
					assert.Contains(t, err.Error(), "cannot write to a repository's", p)
				}
				_, statErr := os.Lstat(filepath.Join(dir, "plain", store))
				assert.True(t, os.IsNotExist(statErr), "nothing may be left in plain/")
			}
		}

		if tried == 0 {
			ci := os.Getenv("CI")
			if runtime.GOOS == "darwin" && ci != "" && ci != "false" {
				t.Fatal("this file system accepted no other name for a store; the test checked nothing")
			}
			t.Skip("this file system accepts no other name for a store")
		}
	})
}

// shWith is a remote sh that runs the command in the system's sh after
// defining functions, which take the place of its builtins of those names.
// Inside them, $0 is the file at log.
func shWith(t *testing.T, functions string) (sh, log string) {
	t.Helper()
	skipWithoutStandIn(t)
	real, err := exec.LookPath("sh")
	require.NoError(t, err)
	dir := t.TempDir()
	sh, log = filepath.Join(dir, "sh"), filepath.Join(dir, "log")
	// Called as sh -c <command> [<name> [<argument>...]].
	inner := functions + "\n" + `lightjj_c=$1; shift; [ $# -eq 0 ] || shift; eval "$lightjj_c"`
	script := "#!" + real + "\nshift\nexec " + real + " -c " + posixQuote(inner) + " " + posixQuote(log) + ` "$@"` + "\n"
	require.NoError(t, os.WriteFile(sh, []byte(script), 0o755))
	return sh, log
}

// noEfSh is a remote sh whose builtin test has no -ef, as posh's hasn't. It
// notes in the file at refusals each time it refuses the operator.
func noEfSh(t *testing.T) (sh, refusals string) {
	return shWith(t, `test() {
	case " $* " in *" -ef "*) echo refused >>"$0"; echo "test: -ef: unexpected operator" >&2; return 2 ;; esac
	command test "$@"
}`)
}

func TestSSHRunner_WriteFile_TestUtilityStandsIn(t *testing.T) {
	// Where sh's own test can't compare identities, the test utility on the
	// PATH does, and the check works as everywhere else.
	noEf, refusals := noEfSh(t)
	sh, err := exec.LookPath("sh")
	require.NoError(t, err)
	rm := newRemote(t, sh, noEf)
	mkdirs(t, rm.repo, ".git/hooks", "src")
	require.NoError(t, os.Symlink(".git", filepath.Join(rm.repo, "to-git")))
	ctx := context.Background()

	require.NoError(t, rm.r.WriteFile(ctx, "src/a.go", []byte("package a\n")))
	got, err := os.ReadFile(filepath.Join(rm.repo, "src", "a.go"))
	require.NoError(t, err)
	assert.Equal(t, "package a\n", string(got))

	err = rm.r.WriteFile(ctx, "to-git/config", []byte("x"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot write to a repository's .git")

	// sh's own test really was asked first, and refused.
	b, err := os.ReadFile(refusals)
	require.NoError(t, err)
	assert.Contains(t, string(b), "refused")
}

func TestSSHRunner_WriteFile_RefusesWithoutFileIdentity(t *testing.T) {
	// Where the check can't show that a write misses a store, it refuses the
	// write, and writes nothing: when neither sh's test nor the test utility
	// can compare identities at all, and when a comparison errs.
	for name, utility := range map[string]string{
		"no comparison": `for a; do [ "$a" != -ef ] || { echo "test: unknown operator -ef" >&2; exit 2; }; done
exit 2`,
		"comparison errs": `[ "$*" = ". -ef ." ] && exit 0
echo "test: cannot compare" >&2
exit 2`,
	} {
		t.Run(name, func(t *testing.T) {
			noEfShell, _ := noEfSh(t)
			sh, err := exec.LookPath("sh")
			require.NoError(t, err)
			rm := newRemote(t, sh, noEfShell)
			test := "#!" + sh + "\n" + utility + "\n"
			require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(rm.log), "bin", "test"), []byte(test), 0o755))
			mkdirs(t, rm.repo, ".jj", "src")

			err = rm.r.WriteFile(context.Background(), "src/a.go", []byte("package a\n"))
			require.Error(t, err)
			assert.Regexp(t, "cannot compare file identities|cannot check for .jj", err.Error())
			_, statErr := os.Lstat(filepath.Join(rm.repo, "src", "a.go"))
			assert.True(t, os.IsNotExist(statErr), "nothing may be written")
		})
	}
}

func TestSSHRunner_WriteFile_RefusesWithoutRepositoryPath(t *testing.T) {
	// A pwd -P that prints an empty line, as dash's and busybox's do when
	// getcwd fails (a path longer than PATH_MAX), leaves nothing to contain
	// the write in, so it is refused.
	emptyPwd, _ := shWith(t, `pwd() { echo; }`)
	sh, err := exec.LookPath("sh")
	require.NoError(t, err)
	rm := newRemote(t, sh, emptyPwd)
	mkdirs(t, rm.repo, "src")

	err = rm.r.WriteFile(context.Background(), "src/a.go", []byte("package a\n"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot resolve repository path")
	_, statErr := os.Lstat(filepath.Join(rm.repo, "src", "a.go"))
	assert.True(t, os.IsNotExist(statErr), "nothing may be written")
}
