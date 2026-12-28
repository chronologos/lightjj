package runner

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSSHRunner_sshArgv(t *testing.T) {
	// Every ssh invocation is the options, then host, then the trampoline.
	// Before the user's ssh config has been read, every default applies.
	r := NewSSHRunner("user@host", "/home/user/repo")
	got := r.wrapArgs([]string{"log", "-r", "@"})

	opts := []string{"-o", "LogLevel=ERROR", "-o", "ConnectTimeout=10", "-o", "ServerAliveInterval=15"}
	n := len(opts)
	assert.Equal(t, opts, got[:n])
	assert.Equal(t, "user@host", got[n])
	assert.Equal(t, remoteCommand(r.jjScript([]string{"log", "-r", "@"})), got[n+1])
	assert.Len(t, got, n+2)
}

func TestSSHRunner_jjScript(t *testing.T) {
	// jjNoWrap injected at the runner boundary so every jj command gets
	// wrap-safe output without per-builder overrides.
	// It runs from the repo, as LocalRunner does: jj finds the repo's own
	// config (its aliases) from its working directory, not from -R. `-R .`
	// pins the workspace there without naming the path again: a relative
	// one (kept as typed when startup couldn't resolve it) would be read
	// from inside itself.
	for repo, cd := range map[string]string{
		"/home/user/repo": `cd -- '/home/user/repo'`,
		"code/it's":       `cd -- './code/it'\''s'`, // from the remote home; "./" keeps cd off CDPATH
		"~/code/proj":     `cd -- "$HOME"/'code/proj'`,
	} {
		assert.Equal(t,
			cd+" && set -- jj -R . '--config=ui.log-word-wrap=false' 'log' '-r' '@'",
			NewSSHRunner("user@host", repo).jjScript([]string{"log", "-r", "@"}), repo)
	}
}

func TestSSHRunner_rawScript(t *testing.T) {
	// cd into the repo so gh can infer owner/repo from the git remote.
	// -- terminates option parsing in case RepoPath starts with a dash.
	// RunRaw is for non-jj binaries (gh): no jj flag is prepended.
	r := NewSSHRunner("user@host", "/home/user/it's mine")
	assert.Equal(t,
		`cd -- '/home/user/it'\''s mine' && set -- 'gh' 'pr' 'list' '--author' '@me'`,
		r.rawScript([]string{"gh", "pr", "list", "--author", "@me"}))
}

func TestSSHRunner_writeFileScript(t *testing.T) {
	// The paths come first, single-quoted: ;|&$`* are literals for sh, and a
	// ' is closed, escaped, reopened. Then the check, then the write, from
	// the file's own directory. (What comes before it when there is content is
	// receiveScript's, which TestSSHRunner_WriteFile_CutMidway runs.)
	r := NewSSHRunner("user@host", "/repo")
	for rel, vars := range map[string]string{
		"src/main.go":   `lightjj_repo='/repo' lightjj_dir='./src/' lightjj_file='./main.go'`,
		"README":        `lightjj_repo='/repo' lightjj_dir='./' lightjj_file='./README'`,
		"foo; rm -rf ~": `lightjj_repo='/repo' lightjj_dir='./' lightjj_file='./foo; rm -rf ~'`,
		"a b/it's.txt":  `lightjj_repo='/repo' lightjj_dir='./a b/' lightjj_file='./it'\''s.txt'`,
	} {
		assert.Equal(t, "trap '' HUP TERM\n"+vars+"\n"+writeFileCheck+`exec >"$lightjj_file" && set -- cat`, r.writeFileScript(rel, ""))
	}
}

func TestSSHRunner_writeFileScript_ToSlash(t *testing.T) {
	// filepath.ToSlash is a no-op unless the host separator is '\' — so this
	// test only exercises the conversion on Windows. Scenario: filepath.Clean
	// on the handler side turns `src/main.go` into `src\main.go` on Windows;
	// writeFileScript must undo that so the POSIX remote doesn't create a file
	// literally named `src\main.go` at repo root. Same pattern as open.go:127.
	if filepath.Separator == '/' {
		t.Skip("filepath.ToSlash is a no-op on this platform; conversion only applies on Windows")
	}
	r := NewSSHRunner("user@host", "/repo")
	assert.True(t, strings.Contains(r.writeFileScript(`src\main.go`, ""), `lightjj_repo='/repo' lightjj_dir='./src/' lightjj_file='./main.go'`+"\n"))
}

func TestQuoteRemotePath(t *testing.T) {
	// ~/ expands to "$HOME"/ (double-quoted so sh evaluates it); the rest is
	// single-quoted. Adjacent quoted strings concatenate.
	assert.Equal(t, `"$HOME"`, quoteRemotePath("~"))
	assert.Equal(t, `"$HOME"/'repo'`, quoteRemotePath("~/repo"))
	assert.Equal(t, `"$HOME"/'repo/sub dir'`, quoteRemotePath("~/repo/sub dir"))
	// Absolute paths: plain posixQuote, no expansion.
	assert.Equal(t, `'/abs/path'`, quoteRemotePath("/abs/path"))
	// ~user/ form is NOT expanded (bash-specific, not POSIX). Falls through
	// to posixQuote — jj will error with a clear message, which is fine.
	assert.Equal(t, `'~alice/repo'`, quoteRemotePath("~alice/repo"))
}

func TestResolveRootScript(t *testing.T) {
	// jj runs from the path, not with -R, so that it searches upward for the
	// workspace (with -R it refuses a subdirectory). The @ probe comes first:
	// `workspace root` alone succeeds in a forgotten workspace.
	probe := ` && jj log -r @ --no-graph --ignore-working-copy --color never -T '""' && set -- jj workspace root`
	for path, cd := range map[string]string{
		"~/re po":    `cd -- "$HOME"/'re po'`,
		"~":          `cd -- "$HOME"`,
		"/abs/it's":  `cd -- '/abs/it'\''s'`,
		"rel/dir":    `cd -- './rel/dir'`, // from the remote home; "./" keeps cd off CDPATH
		"-dash":      `cd -- './-dash'`,
		"~alice/rep": `cd -- './~alice/rep'`, // not expanded, as before: relative
	} {
		assert.Equal(t, cd+probe, resolveRootScript(path), path)
	}
}

// TestSSHRunner_StalledConnectFails runs the real ssh client against a server
// that accepts the connection and never answers, as a stalled network or a
// frozen sshd does. The command must fail within ssh's connect timeout, not
// wait for the network to come back and run then, after the browser gave up.
func TestSSHRunner_StalledConnectFails(t *testing.T) {
	ssh, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("no ssh client")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	var held []net.Conn
	var mu sync.Mutex
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			held = append(held, c) // never written to: no banner
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		for _, c := range held {
			_ = c.Close()
		}
	})

	// A shorter ConnectTimeout than lightjj's own, so the test doesn't wait
	// out ten seconds; it is passed the same way.
	saved := sshDefaults
	t.Cleanup(func() { sshDefaults = saved })
	sshDefaults = append(sshDefaults[:0:0], sshDefaults...)
	for i := range sshDefaults {
		if sshDefaults[i].key == "connecttimeout" {
			sshDefaults[i].opt = "ConnectTimeout=2"
		}
	}

	r := NewSSHRunner("ssh://lightjj-test@"+ln.Addr().String(), "/repo")
	r.local.Binary = ssh
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	start := time.Now()
	_, err = r.Run(ctx, []string{"new"})
	require.Error(t, err)
	assert.NoError(t, ctx.Err(), "ssh waited for the stalled server until the caller gave up")
	assert.Less(t, time.Since(start), 30*time.Second)
}

// The user's own ssh config wins: lightjj adds ConnectTimeout and
// ServerAliveInterval only where `ssh -G` shows them unset, so a host behind
// a slow jump host keeps its longer timeout. `ssh -G` runs once per host,
// for every runner ForRepo derives.
func TestSSHRunner_RespectsUserSSHConfig(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in ssh is a shell script")
	}
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo")
	require.NoError(t, os.Mkdir(repo, 0o755))
	bin := filepath.Join(dir, "bin")
	require.NoError(t, os.Mkdir(bin, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(bin, "jj"), []byte("#!/bin/sh\nexit 0\n"), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	// The stand-in logs each `ssh -G` and keeps the options of the last
	// other call, then runs it as sshd would.
	ssh := filepath.Join(dir, "ssh")
	require.NoError(t, os.WriteFile(ssh, []byte(`#!/bin/sh
if [ "$1" = -G ]; then
	echo G >> "$LIGHTJJ_TEST_DIR/g.log"
	[ -z "$LIGHTJJ_TEST_G_FAIL" ] || exit 255
	printf '%s\n' "$LIGHTJJ_TEST_CONFIG"
	exit 0
fi
printf '%s\n' "$@" > "$LIGHTJJ_TEST_DIR/argv"
for last; do :; done
exec /bin/sh -c "$last"
`), 0o755))
	t.Setenv("LIGHTJJ_TEST_DIR", dir)

	unset := "user u\nhostname h\nserveralivecountmax 3\nserveraliveinterval 0\nconnecttimeout none"
	for _, tc := range []struct {
		name, config string
		gFails       bool
		want, absent []string
	}{
		{name: "nothing set", config: unset,
			want: []string{"LogLevel=ERROR", "ConnectTimeout=10", "ServerAliveInterval=15"}},
		{name: "the user's ConnectTimeout", config: strings.Replace(unset, "connecttimeout none", "connecttimeout 30", 1),
			want: []string{"LogLevel=ERROR", "ServerAliveInterval=15"}, absent: []string{"ConnectTimeout=10"}},
		{name: "the user's ServerAliveInterval", config: strings.Replace(unset, "serveraliveinterval 0", "serveraliveinterval 60", 1),
			want: []string{"LogLevel=ERROR", "ConnectTimeout=10"}, absent: []string{"ServerAliveInterval=15"}},
		{name: "ssh -G fails", gFails: true,
			want: []string{"LogLevel=ERROR", "ConnectTimeout=10", "ServerAliveInterval=15"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_ = os.Remove(filepath.Join(dir, "g.log"))
			t.Setenv("LIGHTJJ_TEST_CONFIG", tc.config)
			t.Setenv("LIGHTJJ_TEST_G_FAIL", map[bool]string{true: "1"}[tc.gFails])
			r := NewSSHRunner("example", repo)
			r.local.Binary = ssh
			tab := r.ForRepo(repo)
			for _, rr := range []*SSHRunner{r, tab, r} {
				_, err := rr.Run(context.Background(), []string{"log"})
				require.NoError(t, err)
				b, err := os.ReadFile(filepath.Join(dir, "argv"))
				require.NoError(t, err)
				argv := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
				host := slices.Index(argv, "example")
				require.Positive(t, host, "%q", argv)
				var opts []string
				for i := 0; i+1 < host; i += 2 {
					assert.Equal(t, "-o", argv[i])
					opts = append(opts, argv[i+1])
				}
				assert.Equal(t, tc.want, opts)
				for _, a := range tc.absent {
					assert.NotContains(t, opts, a)
				}
			}
			g, err := os.ReadFile(filepath.Join(dir, "g.log"))
			require.NoError(t, err)
			assert.Equal(t, "G\n", string(g), "ssh -G runs once for the host's runners")
		})
	}
}

func TestPosixQuote(t *testing.T) {
	assert.Equal(t, "''", posixQuote(""))
	assert.Equal(t, "'simple'", posixQuote("simple"))
	assert.Equal(t, `'it'\''s'`, posixQuote("it's"))
	assert.Equal(t, `'a\b'`, posixQuote(`a\b`))
	assert.Equal(t, "'a\nb'", posixQuote("a\nb"))
}

func TestRemoteCommand(t *testing.T) {
	// sh reads the script in the C locale, then the command runs with the
	// user's LC_ALL: put back if it was set, never exported if it wasn't.
	assert.Equal(t,
		`sh -c 'lightjj_lc=${LC_ALL-} lightjj_lc_set=${LC_ALL+1}; LC_ALL=C; eval "$(printf "set -- jj")" || exit; [ -z "$lightjj_lc_set" ] || LC_ALL=$lightjj_lc exec "$@"; exec "$@"'`,
		remoteCommand("set -- jj"))
	body := func(s string) string {
		return strings.TrimSuffix(strings.TrimPrefix(remoteCommand(s), trampolineStart), trampolineEnd)
	}
	// ' is \047, a newline \012, % \045, \ \134, ! \041, ü two bytes.
	assert.Equal(t, `\047a\012b\045s\134\041\303\274\047`, body("'a\nb%s\\!ü'"))
	// A digit after an escape is escaped too: "\0471" could read as \0471.
	assert.Equal(t, `\047\061\062\062a1`, body("'122a1"))
}

// trampolineRe is the whole of what remoteCommand may hand the login shell.
var trampolineRe = regexp.MustCompile("^" + regexp.QuoteMeta(trampolineStart) +
	`((?:[A-Za-z0-9 ,./:=@_+-]|\\[0-3][0-7][0-7])*)` + regexp.QuoteMeta(trampolineEnd) + "$")

// TestRemoteCommand_Shape pins, without any shell installed, what every login
// shell is given: inside the one pair of single quotes, the trampoline's fixed
// text, letters, digits, a few marks and backslash-octal escapes — no quote
// (ends it anywhere), no backslash-backslash or backslash-quote (fish's
// escapes), no newline or `!` (csh/tcsh). The shell tests in
// ssh_shells_test.go then check it against the real shells, where they are
// installed.
func TestRemoteCommand_Shape(t *testing.T) {
	fixed := strings.TrimPrefix(trampolineStart, "sh -c '") + strings.TrimSuffix(trampolineEnd, "'")
	for _, bad := range []string{"'", `\`, "!", "\n", "%", "`"} {
		assert.NotContains(t, fixed, bad)
	}
	scripts := append([]string{probeScript, NewSSHRunner("h", "/r").writeFileScript("a/b", "x")}, hostileWords...)
	scripts = append(scripts, localeWords...)
	rng := rand.New(rand.NewPCG(1, 2))
	for range 500 {
		scripts = append(scripts, randomWord(rng))
	}
	for _, s := range scripts {
		if strings.IndexByte(s, 0) >= 0 {
			continue // NUL stays raw, for exec to refuse; see TestSSHRunner_NULIsRefused
		}
		got := remoteCommand(s)
		m := trampolineRe.FindStringSubmatch(got)
		if !assert.NotNil(t, m, "remoteCommand(%q) = %s", s, got) {
			continue
		}
		body := m[1]
		assert.NotRegexp(t, `\\[0-7]{3}[0-9]`, body, "a digit follows an escape: %s", got)
		for _, bad := range []string{"'", `\\`, "!", "\n", "%"} {
			assert.NotContains(t, body, bad, "remoteCommand(%q)", s)
		}
	}
}

// hostileWords are values the remote must receive byte for byte. Commit
// messages, file names and descriptions reach the remote command line, and
// git accepts every one of these characters in them.
var hostileWords = []string{
	``, `it's`, `a\b`, `a\\b`, `tail\`, `\`, `'`, `''`, `x\'y`, `a"b`, `"`, `"'"`, `'"'"'`,
	`$HOME`, "`id`", `$(id)`, `(id)`, `;`, `#c`, `a b`, "a\nb", "a\r\nb", "\t", `{a,b}`, `~`, `*`, `?`,
	`[a]`, `^x`, `!`, `!!`, `!$`, `a!b`, `ü`, `日本`, "🙂", "\xff\xfe", "\x80", "\x1b[31m", "\x7f",
	`-n`, `-e`, `--`, `%s`, `%`, `%%`, `%b`, `\n`, `\x41`, `\101`, `\0`, `\c`, `\u00e9`,
	`$'x'`, `$"x"`, `r'x'`, `'x'r`, `a&&b`, `a||b`, `a|b`, `a>b`, `<a`, `$PWD`, `${HOME}`, `$0`,
	`@`, `=x`, `x=y`, `#`, `a #b`, `{`, `}`, `(`, `)`, `^`,
}

// localeWords put a byte above 0x80 before a digit, a quote or a backslash,
// next to each other and to quotes: in GB18030, GBK, Big5 and Shift_JIS such a
// byte starts a two- or four-byte character, and an sh that read the script
// in that locale (bash and ksh93 would, but for the trampoline's C locale)
// takes the quote into the character and merges words.
var localeWords = []string{
	"日2", "日2'", "'日2", "\xa52", "\xa52'", "x\x810", "\x810'", "\x81\x30\x81\x30", "'\xa5", "\xa5'",
	"\x83\\", "\x83\\'", "\xa5\\", "\xa5\\'", "\x81'", "\x81\\'", "\xfe9'", "'9\xfe", "\xe6\x97", "\xe6\x97'",
	"\x8e\xa1'", "a\x81", "\x81 '", "\xa52\xa52", "ü'2", "\xa5$x", "\xa5`x`", "\xa5\"x",
}

// randomWord draws from the characters shells treat specially, plus plain
// text, control bytes, multi-byte UTF-8 and invalid UTF-8, and, as in
// localeWords, bytes that start a character in a legacy CJK locale — never
// NUL.
func randomWord(rng *rand.Rand) string {
	pieces := []string{
		`'`, `"`, `\`, `$`, "`", `!`, "\n", "\r", "\t", `*`, `?`, `[`, `]`, `{`, `}`, `~`, `#`,
		`;`, `&`, `|`, `(`, `)`, `<`, `>`, ` `, `-`, `%`, `^`, `=`, `@`, `,`, `.`, `/`, `:`,
		"a", "Z", "0", "7", "9", "n", "x", "ü", "日", "🙂", "\x01", "\x1b", "\x7f", "\x80", "\xc3", "\xff",
		`\n`, `\x41`, `\101`, `%s`, `$(`, `'\''`, `"'"`,
		"\x81", "\x83", "\xa5", "\xfe", "日2", "\x810",
	}
	var b strings.Builder
	for range rng.IntN(24) {
		if rng.IntN(8) == 0 {
			b.WriteByte(byte(1 + rng.IntN(255)))
			continue
		}
		b.WriteString(pieces[rng.IntN(len(pieces))])
	}
	return b.String()
}

func TestRefusal(t *testing.T) {
	// Only the remote's own exit status, while the context is live, is a
	// refusal. Windows reports a process the context killed as exit code 1,
	// so a done context is never one, whatever the code (Unix reports -1).
	live := context.Background()
	done, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name string
		ctx  context.Context
		err  error
		want bool
	}{
		{"remote exit 1", live, &exitError{code: 1, output: "gate"}, true},
		{"remote exit 127", live, fmt.Errorf("wrapped: %w", &exitError{code: 127}), true},
		{"ssh's own 255", live, &exitError{code: 255}, false},
		{"signal", live, &exitError{code: -1}, false},
		{"context done, Windows' exit 1", done, &exitError{code: 1}, false},
		{"context done, exit 127", done, &exitError{code: 127}, false},
		{"not an exit", live, errors.New("exec: ssh: not found"), false},
		{"no error", live, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exit, got := refusal(tc.ctx, tc.err)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.want, exit != nil)
		})
	}
}
