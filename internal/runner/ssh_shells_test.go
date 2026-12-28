package runner

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/chronologos/lightjj/internal/jj"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests run SSHRunner end to end against real login shells. A stand-in
// `ssh` does what sshd does — `cd $HOME; <login shell> -c <command>` — and on
// the "remote", `jj` and `gh` are this test binary, which prints its cwd, argv,
// stdin and LC_ALL hex-encoded, so every comparison is byte for byte.
//
// Each shell runs where it is installed (on Linux CI, test.yml installs every
// one apt has); add others with LIGHTJJ_TEST_SHELLS=/path/to/nu:/path/to/fish4.

const argvDumpEnv = "LIGHTJJ_TEST_ARGV_DUMP"

func TestMain(m *testing.M) {
	if os.Getenv(argvDumpEnv) != "" {
		dumpArgv()
	}
	os.Exit(m.Run())
}

func dumpArgv() {
	var b strings.Builder
	wd, _ := os.Getwd()
	in, _ := io.ReadAll(os.Stdin)
	fmt.Fprintf(&b, "name %x\ncwd %x\nstdin %x\n", filepath.Base(os.Args[0]), wd, in)
	if v, ok := os.LookupEnv("LC_ALL"); ok {
		fmt.Fprintf(&b, "lc_all %x\n", v)
	}
	for _, a := range os.Args[1:] {
		fmt.Fprintf(&b, "arg %x\n", a)
	}
	b.WriteString("end\n")
	// jj's own arguments follow -R <repo> and jjNoWrap.
	if len(os.Args) > 4 && os.Args[4] == firstArg {
		_ = os.WriteFile(os.Getenv("LIGHTJJ_TEST_FIRST_LOG"), []byte(b.String()), 0o644)
	}
	if len(os.Args) > 5 && os.Args[4] == failArg {
		fmt.Fprintln(os.Stdout, "said on stdout")
		fmt.Fprintln(os.Stderr, os.Args[5])
		os.Exit(3)
	}
	if len(os.Args) > 4 && os.Args[4] == silentArg {
		if len(os.Args) > 5 {
			os.Exit(3)
		}
		os.Exit(0)
	}
	_, _ = os.Stdout.WriteString(b.String())
	os.Exit(0)
}

// First arguments the argv printer acts on: log the dump to
// LIGHTJJ_TEST_FIRST_LOG as well, fail with the next argument on stderr, print
// nothing (and fail, if another argument follows).
const firstArg, failArg, silentArg = "test-first", "test-fail", "test-silent"

// dump is one run of the argv printer.
type dump struct {
	name, cwd, stdin string
	args             []string
	lcAll            *string // nil: LC_ALL unset
}

func parseDumps(t *testing.T, out []byte) []dump {
	t.Helper()
	var ds []dump
	var cur dump
	for _, line := range strings.Split(string(out), "\n") {
		key, val, _ := strings.Cut(line, " ")
		b, err := hex.DecodeString(val)
		require.NoError(t, err, "line %q", line)
		switch key {
		case "name":
			cur = dump{name: string(b), args: []string{}}
		case "cwd":
			cur.cwd = string(b)
		case "stdin":
			cur.stdin = string(b)
		case "arg":
			cur.args = append(cur.args, string(b))
		case "lc_all":
			v := string(b)
			cur.lcAll = &v
		case "end":
			ds = append(ds, cur)
		case "":
		default:
			t.Fatalf("unexpected output line %q", line)
		}
	}
	return ds
}

// fakeSSH stands in for ssh + sshd: it logs the call, then runs the last
// argument with the login shell from the cwd sshd uses. `ssh -G`, which reads
// the local ssh config and reaches no remote, prints $LIGHTJJ_SSH_CONFIG and
// is logged apart, as a config read. With LIGHTJJ_SSH_CUT the connection
// breaks once the command has had that many bytes of stdin: its stdin ends
// there, as when sshd closes it, and ssh exits with 255.
const fakeSSH = `#!/bin/sh
if [ "$1" = -G ]; then
	echo config >> "$LIGHTJJ_SSH_LOG"
	printf '%s\n' "$LIGHTJJ_SSH_CONFIG"
	exit 0
fi
echo call >> "$LIGHTJJ_SSH_LOG"
if [ -n "$LIGHTJJ_SSH_FAIL" ]; then
	echo 'ssh: connect to host example port 22: Connection refused' >&2
	exit 255
fi
for last; do :; done
cd "$HOME" || exit 1
if [ -n "$LIGHTJJ_SSH_CUT" ]; then
	head -c "$LIGHTJJ_SSH_CUT" | "$LIGHTJJ_LOGIN_SHELL" -c "$last"
	exit 255
fi
exec "$LIGHTJJ_LOGIN_SHELL" -c "$last"
`

type remote struct {
	r      *SSHRunner
	repo   string
	home   string
	marker string // created only if a shell ran injected text
	log    string
}

// calls is how many times ssh has run.
func (rm *remote) calls(t *testing.T) int {
	b, err := os.ReadFile(rm.log)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	require.NoError(t, err)
	return strings.Count(string(b), "call\n")
}

// newRemote sets up the stand-in remote with loginShell as the account's
// shell; innerSh, if set, is what `sh` on the remote PATH runs.
func newRemote(t *testing.T, loginShell, innerSh string) *remote {
	t.Helper()
	if runtime.GOOS == "windows" {
		// lightjj's SSH remotes are POSIX hosts; this one can't be stood up
		// on Windows.
		t.Skip("the stand-in ssh is a shell script, and the repo path holds characters Windows can't put in a file name")
	}
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	home := filepath.Join(root, "home")
	// A repo path with every character that quoting has to get right.
	repo := filepath.Join(root, "re po 'it''s' \\ $HOME \"q\" !x ü")
	for _, d := range []string{bin, home, repo} {
		require.NoError(t, os.MkdirAll(d, 0o755))
	}
	self, err := os.Executable()
	require.NoError(t, err)
	for _, name := range []string{"jj", "gh"} {
		require.NoError(t, os.Symlink(self, filepath.Join(bin, name)))
	}
	if innerSh != "" {
		require.NoError(t, os.Symlink(innerSh, filepath.Join(bin, "sh")))
	}
	ssh := filepath.Join(root, "ssh")
	require.NoError(t, os.WriteFile(ssh, []byte(fakeSSH), 0o755))

	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv(argvDumpEnv, "1")
	// The stand-in remote starts this test binary as jj for every command. A
	// race-enabled binary sleeps a second on exit by default, which takes
	// `go test -race` on this package past its 10-minute timeout.
	t.Setenv("GORACE", strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0"))
	t.Setenv("LIGHTJJ_LOGIN_SHELL", loginShell)
	t.Setenv("LIGHTJJ_SSH_LOG", filepath.Join(root, "ssh.log"))
	t.Setenv("LIGHTJJ_SSH_FAIL", "")
	t.Setenv("LIGHTJJ_SSH_CUT", "")

	r := NewSSHRunner("example", repo)
	r.local.Binary = ssh
	return &remote{r: r, repo: repo, home: home, marker: filepath.Join(root, "marker"), log: filepath.Join(root, "ssh.log")}
}

// injectionWords try to end the quoting and run `touch marker` in each
// shell family's syntax. They must arrive as plain arguments.
func injectionWords(marker string) []string {
	m := "touch " + marker
	return []string{
		"'; " + m + "; '", `"; ` + m + `; "`, "$(" + m + ")", "`" + m + "`", "\n" + m + "\n",
		"a\\\n" + m, `\'; ` + m + `; echo \'`, `x\`, `'; ` + m + ` #`, `'"'"'; ` + m + ` #`,
		`\\'; ` + m + `; '`, `'\''; ` + m + `; '\''`, `\047; ` + m + `; \047`, `\042; ` + m,
		`") ; ` + m + ` ; ("`, `'); ` + m + `; ('`, "'\n" + m + "\n'", "!\n" + m, `$'\x27'; ` + m,
		`%s'; ` + m + `; '`, `\x27; ` + m + `; \x27`, `" + (` + m + `) + "`, `'; ^` + m + `; '`,
	}
}

// exercise drives every SSHRunner method through the remote and checks what
// arrives.
func exercise(t *testing.T, rm *remote) {
	ctx := context.Background()
	r := rm.r
	wantJJ := func(args []string) []string {
		return append([]string{"-R", ".", jjNoWrap}, args...)
	}
	// The command runs with the caller's own LC_ALL, set or not, whatever
	// locale sh read the script in.
	lcAll, lcAllSet := os.LookupEnv("LC_ALL")
	dumps := func(out []byte) []dump {
		t.Helper()
		ds := parseDumps(t, out)
		for _, d := range ds {
			if lcAllSet {
				if assert.NotNil(t, d.lcAll, "LC_ALL was dropped") {
					assert.Equal(t, lcAll, *d.lcAll)
				}
			} else {
				assert.Nil(t, d.lcAll, "LC_ALL leaked into the command")
			}
		}
		return ds
	}
	runJJ := func(args []string) {
		t.Helper()
		out, err := r.Run(ctx, args)
		require.NoError(t, err)
		ds := dumps(out)
		require.Len(t, ds, 1)
		assert.Equal(t, wantJJ(args), ds[0].args)
		// From the repo, as in local mode: jj reads the repo's aliases from
		// its working directory, and a script alias runs there.
		assert.Equal(t, rm.repo, ds[0].cwd)
	}

	// Hostile words, one call each, then all of them as one argv — adjacent
	// arguments are where a quote left open by one would swallow the next.
	inject := injectionWords(rm.marker)
	words := append(append(append([]string{}, hostileWords...), localeWords...), inject...)
	for _, w := range words {
		runJJ([]string{"describe", "-m", w})
	}
	runJJ(words)
	assert.Equal(t, 1+len(words)+1, rm.calls(t), "the login shell is checked once, before the first command")

	// Each injection word between two localeWords, which put a byte above
	// 0x80 next to a digit, a quote or a backslash.
	var mixed []string
	for i, w := range inject {
		mixed = append(mixed, localeWords[i%len(localeWords)], w)
	}
	runJJ(append(mixed, localeWords[0]))

	// 40 random words per command; LIGHTJJ_TEST_RANDOM_BATCHES runs more.
	batches := 8
	if v, err := strconv.Atoi(os.Getenv("LIGHTJJ_TEST_RANDOM_BATCHES")); err == nil {
		batches = v
	}
	rng := rand.New(rand.NewPCG(3, 4))
	for range batches {
		args := make([]string, 40)
		for i := range args {
			args[i] = randomWord(rng)
		}
		runJJ(args)
	}

	// Real builder argv: the log template (quotes, parens, `\n`) and a
	// multi-line message with backslashes.
	runJJ(jj.LogGraph("all()", 50))
	runJJ(jj.CommitWorkingCopy("fix: match \\d+ in C:\\Users\nsecond 'line' $HOME !x\n"))

	// stdin reaches jj (describe --stdin).
	msg := "line 1\nline 'two' \\ $HOME\n\x01\xff"
	out, err := r.RunWithInput(ctx, []string{"describe", "--stdin"}, msg)
	require.NoError(t, err)
	ds := dumps(out)
	require.Len(t, ds, 1)
	assert.Equal(t, msg, ds[0].stdin)

	assert.Equal(t, rm.repo, ds[0].cwd)

	stdout, _, err := r.RunForMutation(ctx, []string{"new", "-m", "it's"}, "")
	require.NoError(t, err)
	ds = dumps(stdout)
	assert.Equal(t, wantJJ([]string{"new", "-m", "it's"}), ds[0].args)
	assert.Equal(t, rm.repo, ds[0].cwd)

	// RunAfter: both commands arrive as given, in one ssh call, and only the
	// second one's output comes back. The first one logs what it got.
	runLog := filepath.Join(rm.home, "first")
	t.Setenv("LIGHTJJ_TEST_FIRST_LOG", runLog)
	first := append([]string{firstArg}, inject...) // not all words twice: csh caps the length of a command
	calls := rm.calls(t)
	out, firstErr, err := RunAfter(ctx, r, first, localeWords)
	require.NoError(t, firstErr)
	require.NoError(t, err)
	assert.Equal(t, calls+1, rm.calls(t), "one round trip")
	ds = dumps(out)
	require.Len(t, ds, 1)
	assert.Equal(t, wantJJ(localeWords), ds[0].args)
	ran, err := os.ReadFile(runLog)
	require.NoError(t, err)
	ds = dumps(ran)
	require.Len(t, ds, 1)
	assert.Equal(t, wantJJ(first), ds[0].args)

	b, err := r.ReadBytes(ctx, []string{"file", "show", "a b's"})
	require.NoError(t, err)
	ds = dumps(b)
	assert.Equal(t, wantJJ([]string{"file", "show", "a b's"}), ds[0].args)
	assert.Equal(t, rm.repo, ds[0].cwd)

	rc, err := r.StreamCombined(ctx, []string{"git", "push", "--remote", "a'b"})
	require.NoError(t, err)
	b, err = io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	ds = dumps(b)
	assert.Equal(t, wantJJ([]string{"git", "push", "--remote", "a'b"}), ds[0].args)
	assert.Equal(t, rm.repo, ds[0].cwd)

	// RunRaw: cd into the repo, no jj flags.
	raw := append([]string{"gh", "pr", "list"}, words...)
	out, err = r.RunRaw(ctx, raw)
	require.NoError(t, err)
	ds = dumps(out)
	require.Len(t, ds, 1)
	assert.Equal(t, "gh", ds[0].name)
	assert.Equal(t, rm.repo, ds[0].cwd)
	assert.Equal(t, raw[1:], ds[0].args)

	// WriteFile: the content arrives through stdin, under a hostile name,
	// once the remote has checked where it lands (ssh_write_test.go), here
	// beside a repository's stores.
	for _, store := range []string{".git", ".jj"} {
		require.NoError(t, os.MkdirAll(filepath.Join(rm.repo, store), 0o755))
	}
	name := "f 'it''s' \\ $HOME \"q\" !x ü\n.txt"
	content := make([]byte, 256)
	for i := range content {
		content[i] = byte(i)
	}
	require.NoError(t, r.WriteFile(ctx, name, content))
	got, err := os.ReadFile(filepath.Join(rm.repo, name))
	require.NoError(t, err)
	assert.Equal(t, content, got)
	require.NoError(t, os.Symlink(".git", filepath.Join(rm.repo, "g")))
	err = r.WriteFile(ctx, "g/x", content)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot write to a repository's .git")
	_, err = os.Lstat(filepath.Join(rm.repo, ".git", "x"))
	assert.True(t, errors.Is(err, os.ErrNotExist), "nothing may be written in .git")

	// ResolveWorkspaceRoot: ~/ is the remote home, the rest literal, and jj
	// runs from there (it searches upward for the workspace). Its first jj
	// runs inside the script (see resolveRootScript), so only the second is
	// checked for LC_ALL.
	sub := "sub 'x' $y"
	p := filepath.Join(rm.home, sub)
	require.NoError(t, os.MkdirAll(p, 0o755))
	out2, err := r.ResolveWorkspaceRoot(ctx, "~/"+sub)
	require.NoError(t, err)
	ds = parseDumps(t, []byte(out2+"\n"))
	require.Len(t, ds, 2)
	dumps([]byte(strings.SplitAfter(out2, "end\n")[1] + "\n"))
	assert.Equal(t, []string{"log", "-r", "@", "--no-graph", "--ignore-working-copy", "--color", "never", "-T", `""`}, ds[0].args)
	assert.Equal(t, []string{"workspace", "root"}, ds[1].args)
	assert.Equal(t, p, ds[0].cwd)
	assert.Equal(t, p, ds[1].cwd)

	_, err = os.Stat(rm.marker)
	assert.True(t, errors.Is(err, os.ErrNotExist), "a shell ran injected text")
}

// loginShells are the shells exercised where installed. All of them must
// pass the trampoline through unchanged.
var loginShells = []string{
	"sh", "dash", "bash", "zsh", "ksh", "mksh", "posh", "yash", "fish", "tcsh", "csh", "nu", "elvish",
}

func shellsToTest(names []string, extra string) map[string]string {
	found := map[string]string{}
	for _, name := range names {
		if p, err := exec.LookPath(name); err == nil {
			found[name] = p
		}
	}
	for _, p := range filepath.SplitList(extra) {
		if p != "" {
			found[filepath.Base(p)+" ("+p+")"] = p
		}
	}
	return found
}

func TestSSHRunner_LoginShells(t *testing.T) {
	for name, path := range shellsToTest(loginShells, os.Getenv("LIGHTJJ_TEST_SHELLS")) {
		t.Run(name, func(t *testing.T) {
			exercise(t, newRemote(t, path, ""))
		})
	}
}

// TestSSHRunner_RemoteSh varies the remote's own sh, which reads the script
// and decodes it with its printf (dash on Debian, bash on macOS and Fedora,
// busybox on Alpine).
func TestSSHRunner_RemoteSh(t *testing.T) {
	login, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("needs bash")
	}
	for name, path := range shellsToTest([]string{"dash", "bash", "zsh", "ksh", "mksh", "posh", "yash", "busybox"}, "") {
		t.Run(name, func(t *testing.T) {
			rm := newRemote(t, login, path)
			if name == "yash" {
				// yash won't parse invalid UTF-8, even inside quotes, so as
				// the remote's sh it can't carry every argument; the check
				// refuses it. (As a login shell it is fine: the trampoline
				// is ASCII.)
				refused(t, rm)
				return
			}
			exercise(t, rm)
		})
	}
}

// mangle stands in for a login shell that changes the command before sh sees
// it; `$2` is the command (`-c` is `$1`).
func mangle(t *testing.T, script string) string {
	p := filepath.Join(t.TempDir(), "mangler")
	require.NoError(t, os.WriteFile(p, []byte("#!/bin/sh\n"+script+"\n"), 0o755))
	return p
}

// refused checks that the runner runs nothing on rm, and returns its error.
func refused(t *testing.T, rm *remote) error {
	ctx := context.Background()
	_, err := rm.r.Run(ctx, injectionWords(rm.marker))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ssh example")
	_, err2 := rm.r.Run(ctx, []string{"log"})
	assert.Equal(t, err.Error(), err2.Error())
	_, err2 = rm.r.RunRaw(ctx, []string{"gh", "x"})
	assert.Error(t, err2)
	assert.Error(t, rm.r.WriteFile(ctx, "f", []byte("x")))
	_, err2 = rm.r.ResolveWorkspaceRoot(ctx, "~")
	assert.Error(t, err2)
	_, statErr := os.Stat(filepath.Join(rm.repo, "f"))
	assert.True(t, errors.Is(statErr, os.ErrNotExist), "WriteFile wrote through a refused shell")
	_, statErr = os.Stat(rm.marker)
	assert.True(t, errors.Is(statErr, os.ErrNotExist), "a shell ran injected text")
	// Only the check ran, once per call: it is retried, never skipped.
	assert.Equal(t, 5, rm.calls(t))
	return err
}

func TestSSHRunner_RefusesShellThatChangesTheCommand(t *testing.T) {
	// Exit 0 with altered output: one escape rewritten.
	rm := newRemote(t, mangle(t, `exec /bin/sh -c "$(printf '%s' "$2" | sed 's/\\001/\\002/')"`), "")
	err := refused(t, rm)
	assert.ErrorIs(t, err, ErrLoginShell)
	assert.Contains(t, err.Error(), "chsh")
}

func TestSSHRunner_RefusesShellThatCannotRunIt(t *testing.T) {
	// A login shell that fails the check outright (no sh, no -c): its own
	// error is passed on, as a refusal, which main.go exits on at startup.
	rm := newRemote(t, mangle(t, `echo "'sh' is not recognized as a command" >&2; exit 1`), "")
	err := refused(t, rm)
	assert.ErrorIs(t, err, ErrRemoteRefused)
	assert.NotErrorIs(t, err, ErrLoginShell)
	assert.Contains(t, err.Error(), "exit code 1: 'sh' is not recognized")
}

func TestSSHRunner_CommandMissing(t *testing.T) {
	sh, err := exec.LookPath("sh")
	require.NoError(t, err)
	rm := newRemote(t, sh, "")
	_, err = rm.r.RunRaw(context.Background(), []string{"lightjj-no-such-program", "pr", "list"})
	require.Error(t, err)
	assert.True(t, CommandMissing(err), err)
}

func TestSSHRunner_RefusesRemoteWithoutSh(t *testing.T) {
	// The login shell runs, but finds no sh (an rbash PATH or a ForceCommand
	// gate fails the same way): a refusal, not a lost connection.
	sh, err := exec.LookPath("sh")
	require.NoError(t, err)
	rm := newRemote(t, sh, "")
	empty := t.TempDir()
	t.Setenv("PATH", empty) // the stand-in ssh starts the login shell by its full path
	err = refused(t, rm)
	assert.ErrorIs(t, err, ErrRemoteRefused)
	assert.Contains(t, err.Error(), "exit code 127")
}

func TestSSHRunner_RefusesXonsh(t *testing.T) {
	// xonsh decodes Python escapes inside quotes, so sh would get the
	// decoded text. Its refusal also shows the check is harmless there: the
	// decoded probe puts raw quotes, parentheses and backquotes inside the
	// trampoline's "$(printf "…")", and sh stops at a syntax error before
	// running anything (see probeWords).
	p, err := exec.LookPath("xonsh")
	if err != nil {
		t.Skip("xonsh not installed")
	}
	refused(t, newRemote(t, p, ""))
}

func TestSSHRunner_RetriesCheckAfterConnectionFailure(t *testing.T) {
	sh, err := exec.LookPath("sh")
	require.NoError(t, err)
	rm := newRemote(t, sh, "")
	t.Setenv("LIGHTJJ_SSH_FAIL", "1")
	_, err = rm.r.Run(context.Background(), []string{"log"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Connection refused")
	assert.NotErrorIs(t, err, ErrLoginShell)
	assert.NotErrorIs(t, err, ErrRemoteRefused, "ssh's own 255 is a lost connection")

	t.Setenv("LIGHTJJ_SSH_FAIL", "")
	out, err := rm.r.Run(context.Background(), []string{"log"})
	require.NoError(t, err)
	assert.Equal(t, []string{"-R", ".", jjNoWrap, "log"}, parseDumps(t, out)[0].args)
	assert.Equal(t, 3, rm.calls(t), "failed check, check again, command")
}

func TestSSHRunner_TimeoutIsNotARefusal(t *testing.T) {
	// A check that runs out of time is a lost connection, not the remote's
	// answer, wherever the killed process's exit status comes from.
	rm := newRemote(t, mangle(t, "exec sleep 5"), "")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := rm.r.Run(ctx, []string{"log"})
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrRemoteRefused)
	assert.NotErrorIs(t, err, ErrLoginShell)
}

// A repo path that isn't absolute, as main.go keeps one typed at startup when
// the workspace root couldn't be looked up (a network down), names the same
// place from every command: a relative path from the remote home, where sshd
// starts, and ~/ the remote home. jj runs there with `-R .`, gh and the write
// check start there, and a CDPATH the remote exports changes nothing (cd
// would go to the decoy, and print its name, ahead of the output).
func TestSSHRunner_RelativeRepoPath(t *testing.T) {
	sh, err := exec.LookPath("sh")
	require.NoError(t, err)
	rm := newRemote(t, sh, "")
	rel := "code/it's a repo"
	abs := filepath.Join(rm.home, rel)
	require.NoError(t, os.MkdirAll(abs, 0o755))
	decoy := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(decoy, rel), 0o755))
	t.Setenv("CDPATH", decoy)
	ctx := context.Background()

	for _, p := range []string{rel, "~/" + rel} {
		r := rm.r.ForRepo(p)
		out, err := r.Run(ctx, []string{"log"})
		require.NoError(t, err, p)
		ds := parseDumps(t, out)
		require.Len(t, ds, 1, p)
		assert.Equal(t, []string{"-R", ".", jjNoWrap, "log"}, ds[0].args, p)
		assert.Equal(t, abs, ds[0].cwd, p)

		out, err = r.RunRaw(ctx, []string{"gh", "pr", "list"})
		require.NoError(t, err, p)
		ds = parseDumps(t, out)
		require.Len(t, ds, 1, p)
		assert.Equal(t, abs, ds[0].cwd, p)

		require.NoError(t, r.WriteFile(ctx, "f.txt", []byte(p)), p)
		got, err := os.ReadFile(filepath.Join(abs, "f.txt"))
		require.NoError(t, err, p)
		assert.Equal(t, p, string(got))
	}
	_, err = os.Stat(filepath.Join(decoy, rel, "f.txt"))
	assert.ErrorIs(t, err, os.ErrNotExist, "a write followed CDPATH")
}

func TestSSHRunner_ForRepoSharesTheCheck(t *testing.T) {
	// Tabs on one host share one check: once any runner's has passed, the
	// others skip it, and none skips it before then.
	sh, err := exec.LookPath("sh")
	require.NoError(t, err)
	rm := newRemote(t, sh, "")
	other := filepath.Join(t.TempDir(), "other repo")
	require.NoError(t, os.Mkdir(other, 0o755))
	tab := rm.r.ForRepo(other)
	ctx := context.Background()

	t.Setenv("LIGHTJJ_SSH_FAIL", "1")
	_, err = rm.r.Run(ctx, []string{"log"})
	require.Error(t, err)
	_, err = tab.Run(ctx, []string{"log"})
	require.Error(t, err)
	assert.Equal(t, 2, rm.calls(t), "a failed check is shared with no one")

	t.Setenv("LIGHTJJ_SSH_FAIL", "")
	out, err := tab.Run(ctx, []string{"log"})
	require.NoError(t, err)
	ds := parseDumps(t, out)
	assert.Equal(t, []string{"-R", ".", jjNoWrap, "log"}, ds[0].args)
	assert.Equal(t, other, ds[0].cwd)
	assert.Equal(t, 4, rm.calls(t), "check, then the tab's command")

	out, err = rm.r.Run(ctx, []string{"log"})
	require.NoError(t, err)
	assert.Equal(t, []string{"-R", ".", jjNoWrap, "log"}, parseDumps(t, out)[0].args)
	assert.Equal(t, 5, rm.calls(t), "the tab's check counts for the first runner")
	newTab := rm.r.ForRepo(other)
	_, err = newTab.Run(ctx, []string{"log"})
	require.NoError(t, err)
	assert.Equal(t, 6, rm.calls(t), "and for a tab opened after it")
}

// RunAfter over SSH answers as two calls to Run would: which of the two failed,
// and with the same error text.
func TestSSHRunner_RunAfter(t *testing.T) {
	sh, err := exec.LookPath("sh")
	require.NoError(t, err)
	rm := newRemote(t, sh, "")
	ctx := context.Background()
	runLog := filepath.Join(rm.home, "second")
	t.Setenv("LIGHTJJ_TEST_FIRST_LOG", runLog)
	fail := func(msg string) []string { return []string{failArg, msg} }
	runErr := func(args []string) string {
		_, err := rm.r.Run(ctx, args)
		require.Error(t, err)
		return err.Error()
	}

	t.Run("the first fails: its error, and the second never runs", func(t *testing.T) {
		out, firstErr, err := RunAfter(ctx, rm.r, fail("Error: it's stale"), []string{firstArg})
		assert.Empty(t, out)
		assert.NoError(t, err)
		require.Error(t, firstErr)
		assert.Equal(t, "exit code 3: Error: it's stale", firstErr.Error())
		assert.Equal(t, runErr(fail("Error: it's stale")), firstErr.Error())
		_, statErr := os.Stat(runLog)
		assert.ErrorIs(t, statErr, os.ErrNotExist)
	})
	t.Run("the second fails: not the first's error", func(t *testing.T) {
		out, firstErr, err := RunAfter(ctx, rm.r, []string{"util", "snapshot"}, fail("Error: no such revision"))
		assert.Empty(t, out)
		assert.NoError(t, firstErr)
		require.Error(t, err)
		assert.Equal(t, runErr(fail("Error: no such revision")), err.Error())
	})
	t.Run("the second fails with nothing on stderr: as from Run, without firstDone", func(t *testing.T) {
		_, firstErr, err := RunAfter(ctx, rm.r, []string{"util", "snapshot"}, fail(""))
		assert.NoError(t, firstErr)
		assert.EqualError(t, err, "exit code 3: said on stdout")
		assert.Equal(t, runErr(fail("")), err.Error())

		silent := []string{silentArg, "fail"}
		_, firstErr, err = RunAfter(ctx, rm.r, []string{"util", "snapshot"}, silent)
		assert.NoError(t, firstErr)
		assert.ErrorContains(t, err, "exit code 3 (no output)")
		assert.Contains(t, runErr(silent), "exit code 3 (no output)")
		assert.NotContains(t, err.Error(), strings.TrimSpace(firstDone))
	})
	t.Run("the second prints nothing", func(t *testing.T) {
		out, firstErr, err := RunAfter(ctx, rm.r, []string{"util", "snapshot"}, []string{silentArg})
		assert.NoError(t, firstErr)
		assert.NoError(t, err)
		assert.Empty(t, out)
	})
	t.Run("no connection: the first's error", func(t *testing.T) {
		t.Setenv("LIGHTJJ_SSH_FAIL", "1")
		_, firstErr, err := RunAfter(ctx, rm.r, []string{"util", "snapshot"}, []string{"log"})
		assert.NoError(t, err)
		require.Error(t, firstErr)
		assert.Contains(t, firstErr.Error(), "Connection refused")
	})
	t.Run("a remote that ran neither, and exited 0", func(t *testing.T) {
		t.Setenv("LIGHTJJ_LOGIN_SHELL", mangle(t, "exit 0"))
		_, firstErr, err := RunAfter(ctx, rm.r, []string{"util", "snapshot"}, []string{"log"})
		assert.NoError(t, err)
		require.Error(t, firstErr)
		assert.Contains(t, firstErr.Error(), "didn't run util snapshot")
	})
}

func TestSSHRunner_NULIsRefused(t *testing.T) {
	// No process can receive a NUL in an argument. Like LocalRunner, exec
	// refuses it, rather than anything sending a shortened argument.
	sh, err := exec.LookPath("sh")
	require.NoError(t, err)
	rm := newRemote(t, sh, "")
	_, err = rm.r.Run(context.Background(), []string{"log", "a\x00b"})
	require.Error(t, err)
	assert.Equal(t, 1, rm.calls(t), "only the check ran")
}

// legacyLocales are multibyte locales in which a byte above 0x80 can take the
// byte after it, a quote or a backslash, into one character. alters names the
// shells that change words there when they read a script in the locale
// (glibc's locales; other platforms' may differ). macOS is what `locale
// charmap` reports for macOS's own locale of that name, "" where macOS has
// none: it ships four of them, and its localedef has no sources to build
// any (fopen fails), so EUC-TW can't be had there.
var legacyLocales = []legacyLocale{
	{"zh_CN.GB18030", "zh_CN", "GB18030", "GB18030", []string{"bash", "ksh"}},
	{"zh_CN.GBK", "zh_CN", "GBK", "GBK", []string{"ksh"}},
	{"zh_TW.BIG5", "zh_TW", "BIG5", "BIG5", []string{"ksh"}},
	{"ja_JP.SJIS", "ja_JP", "SHIFT_JIS", "SJIS", []string{"ksh"}},
	{"zh_TW.EUC-TW", "zh_TW", "EUC-TW", "", []string{"bash"}},
}

type legacyLocale struct {
	name, source, charmap, macOS string
	alters                       []string
}

// loaded reports whether `locale charmap` said this locale is in effect.
func (l legacyLocale) loaded(said string) bool {
	return said == l.charmap || (runtime.GOOS == "darwin" && l.macOS != "" && said == l.macOS)
}

// onCI reports whether a CI runner must have this locale, so that an image
// without it can't drop the coverage unnoticed: every one on Linux, where
// test.yml installs them with glibc's localedef, and the ones macOS ships.
func (l legacyLocale) onCI() bool {
	switch runtime.GOOS {
	case "linux":
		return true
	case "darwin":
		return l.macOS != ""
	}
	return false
}

// findLocale returns the LOCPATH under which locale name works: "" if it is
// installed, else dir, after building it there with localedef (no root
// needed). ok is false where neither works.
func findLocale(t *testing.T, dir string, loc legacyLocale) (locpath string, ok bool) {
	t.Helper()
	name, source, charmap := loc.name, loc.source, loc.charmap
	tool, err := exec.LookPath("locale")
	if err != nil {
		return "", false
	}
	// works reports whether the locale loads, and what `locale charmap` said.
	works := func(locpath string) (bool, string) {
		var env []string
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, "LOCPATH=") && !strings.HasPrefix(kv, "LC_ALL=") {
				env = append(env, kv)
			}
		}
		env = append(env, "LC_ALL="+name)
		if locpath != "" {
			env = append(env, "LOCPATH="+locpath)
		}
		cmd := exec.Command(tool, "charmap")
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		said := strings.TrimSpace(string(out))
		return err == nil && loc.loaded(said), fmt.Sprintf("%q (%v)", said, err)
	}
	if ok, _ := works(""); ok {
		return "", true
	}
	if def, err := exec.LookPath("localedef"); err == nil {
		// Exit status 1 is only warnings (Shift_JIS's yen sign); check the result instead.
		out, _ := exec.Command(def, "-i", source, "-f", charmap, filepath.Join(dir, name)).CombinedOutput()
		ok, said := works(dir)
		if ok {
			return dir, true
		}
		t.Logf("localedef -i %s -f %s: %s; then locale charmap: %s", source, charmap, bytes.TrimSpace(out), said)
	}
	return "", false
}

// TestSSHRunner_LegacyLocales runs the exercise with the remote's shells in
// those locales. bash and ksh93 change words in some of them when they read
// the script in the locale (alters); sh reads it in the C locale, so
// every sh must deliver every argument exactly, and the command must still
// get the caller's locale.
func TestSSHRunner_LegacyLocales(t *testing.T) {
	login, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("needs bash")
	}
	dir := t.TempDir()
	shs := shellsToTest([]string{"bash", "ksh", "dash", "zsh", "mksh", "posh", "busybox"}, "")
	tested := 0
	for _, loc := range legacyLocales {
		locpath, ok := findLocale(t, dir, loc)
		if !ok {
			if ci := os.Getenv("CI"); ci != "" && ci != "false" && loc.onCI() {
				t.Errorf("%s: not installed, and localedef couldn't build it", loc.name)
			} else {
				t.Logf("%s: not installed, and localedef couldn't build it", loc.name)
			}
			continue
		}
		setLocale := func(t *testing.T, lcAll bool) {
			if locpath != "" {
				t.Setenv("LOCPATH", locpath)
			}
			if lcAll {
				t.Setenv("LC_ALL", loc.name)
				return
			}
			t.Setenv("LC_ALL", "")
			require.NoError(t, os.Unsetenv("LC_ALL"))
			t.Setenv("LANG", loc.name)
			t.Setenv("LC_CTYPE", loc.name)
		}
		for name, sh := range shs {
			// The others don't lex this way at all; GB18030 is enough for them.
			if loc.charmap != "GB18030" && name != "bash" && name != "ksh" {
				continue
			}
			t.Run(loc.name+"/LC_ALL/"+name, func(t *testing.T) {
				setLocale(t, true)
				exercise(t, newRemote(t, login, sh))
			})
			tested++
			if name == "bash" || name == "ksh" {
				t.Run(loc.name+"/LANG/"+name, func(t *testing.T) {
					setLocale(t, false)
					exercise(t, newRemote(t, login, sh))
				})
			}
		}
		// An sh that ignored the trampoline's LC_ALL=C would read the script
		// in the locale. The check must refuse it rather than let a command
		// through altered: a login shell that drops the assignment stands in
		// for one, in front of the shells that alter words without it.
		for _, name := range loc.alters {
			sh, ok := shs[name]
			if !ok || runtime.GOOS != "linux" {
				continue
			}
			t.Run(loc.name+"/without the C locale/"+name, func(t *testing.T) {
				setLocale(t, true)
				drop := mangle(t, `exec /bin/sh -c "$(printf '%s' "$2" | sed 's/LC_ALL=C; //')"`)
				assert.ErrorIs(t, refused(t, newRemote(t, drop, sh)), ErrLoginShell)
			})
		}
	}
	if tested == 0 {
		t.Skip("no legacy locale available")
	}
}
