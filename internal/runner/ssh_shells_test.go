package runner

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/chronologos/lightjj/internal/jj"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests run SSHRunner end to end against real login shells. A stand-in
// `ssh` does what sshd does — `cd $HOME; <login shell> -c <command>` — and on
// the "remote", `jj` and `gh` are this test binary, which prints its cwd, argv
// and stdin hex-encoded, so every comparison is byte for byte.
//
// Each shell runs where it is installed (CI has sh, dash and bash); add others
// with LIGHTJJ_TEST_SHELLS=/path/to/nu:/path/to/fish4.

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
	for _, a := range os.Args[1:] {
		fmt.Fprintf(&b, "arg %x\n", a)
	}
	b.WriteString("end\n")
	_, _ = os.Stdout.WriteString(b.String())
	os.Exit(0)
}

// dump is one run of the argv printer.
type dump struct {
	name, cwd, stdin string
	args             []string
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
// argument with the login shell from the cwd sshd uses.
const fakeSSH = `#!/bin/sh
echo call >> "$LIGHTJJ_SSH_LOG"
if [ -n "$LIGHTJJ_SSH_FAIL" ]; then
	echo 'ssh: connect to host example port 22: Connection refused' >&2
	exit 255
fi
for last; do :; done
cd "$HOME" || exit 1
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
	t.Setenv("LIGHTJJ_LOGIN_SHELL", loginShell)
	t.Setenv("LIGHTJJ_SSH_LOG", filepath.Join(root, "ssh.log"))
	t.Setenv("LIGHTJJ_SSH_FAIL", "")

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
		return append([]string{"-R", rm.repo, jjNoWrap}, args...)
	}
	runJJ := func(args []string) {
		t.Helper()
		out, err := r.Run(ctx, args)
		require.NoError(t, err)
		ds := parseDumps(t, out)
		require.Len(t, ds, 1)
		assert.Equal(t, wantJJ(args), ds[0].args)
	}

	// Hostile words, one call each, then all of them as one argv — adjacent
	// arguments are where a quote left open by one would swallow the next.
	words := append(append([]string{}, hostileWords...), injectionWords(rm.marker)...)
	for _, w := range words {
		runJJ([]string{"describe", "-m", w})
	}
	runJJ(words)
	assert.Equal(t, 1+len(words)+1, rm.calls(t), "the login shell is checked once, before the first command")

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
	ds := parseDumps(t, out)
	require.Len(t, ds, 1)
	assert.Equal(t, msg, ds[0].stdin)

	stdout, _, err := r.RunForMutation(ctx, []string{"new", "-m", "it's"}, "")
	require.NoError(t, err)
	assert.Equal(t, wantJJ([]string{"new", "-m", "it's"}), parseDumps(t, stdout)[0].args)

	b, err := r.ReadBytes(ctx, []string{"file", "show", "a b's"})
	require.NoError(t, err)
	assert.Equal(t, wantJJ([]string{"file", "show", "a b's"}), parseDumps(t, b)[0].args)

	rc, err := r.StreamCombined(ctx, []string{"git", "push", "--remote", "a'b"})
	require.NoError(t, err)
	b, err = io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
	assert.Equal(t, wantJJ([]string{"git", "push", "--remote", "a'b"}), parseDumps(t, b)[0].args)

	// RunRaw: cd into the repo, no jj flags.
	raw := append([]string{"gh", "pr", "list"}, words...)
	out, err = r.RunRaw(ctx, raw)
	require.NoError(t, err)
	ds = parseDumps(t, out)
	require.Len(t, ds, 1)
	assert.Equal(t, "gh", ds[0].name)
	assert.Equal(t, rm.repo, ds[0].cwd)
	assert.Equal(t, raw[1:], ds[0].args)

	// WriteFile: the content arrives through stdin, under a hostile name.
	name := "f 'it''s' \\ $HOME \"q\" !x ü\n.txt"
	content := make([]byte, 256)
	for i := range content {
		content[i] = byte(i)
	}
	require.NoError(t, r.WriteFile(ctx, name, content))
	got, err := os.ReadFile(filepath.Join(rm.repo, name))
	require.NoError(t, err)
	assert.Equal(t, content, got)

	// ResolveWorkspaceRoot: ~/ is the remote home, the rest literal.
	sub := "sub 'x' $y"
	out2, err := r.ResolveWorkspaceRoot(ctx, "~/"+sub)
	require.NoError(t, err)
	ds = parseDumps(t, []byte(out2+"\n"))
	require.Len(t, ds, 2)
	p := filepath.Join(rm.home, sub)
	assert.Equal(t, []string{"-R", p, "log", "-r", "@", "--no-graph", "--ignore-working-copy", "--color", "never", "-T", `""`}, ds[0].args)
	assert.Equal(t, []string{"-R", p, "workspace", "root"}, ds[1].args)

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
	// error is passed on.
	rm := newRemote(t, mangle(t, `echo "'sh' is not recognized as a command" >&2; exit 1`), "")
	err := refused(t, rm)
	assert.NotErrorIs(t, err, ErrLoginShell)
	assert.Contains(t, err.Error(), "'sh' is not recognized")
}

func TestSSHRunner_RefusesXonsh(t *testing.T) {
	// xonsh decodes Python escapes inside quotes, so sh would get the
	// decoded text. Its refusal also shows the check is harmless there: the
	// probe's backquote comes first, and sh won't parse an unclosed one.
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
	assert.False(t, errors.Is(err, ErrLoginShell))

	t.Setenv("LIGHTJJ_SSH_FAIL", "")
	out, err := rm.r.Run(context.Background(), []string{"log"})
	require.NoError(t, err)
	assert.Equal(t, []string{"-R", rm.repo, jjNoWrap, "log"}, parseDumps(t, out)[0].args)
	assert.Equal(t, 3, rm.calls(t), "failed check, check again, command")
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
