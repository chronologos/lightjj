package runner

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every ssh invocation is sshBaseOpts, then host, then the trampoline.
// Indices: [0..len(sshBaseOpts)-1]=opts, [n]=host, [n+1]=remote command.
var n = len(sshBaseOpts)

func TestSSHRunner_sshArgv(t *testing.T) {
	r := NewSSHRunner("user@host", "/home/user/repo")
	got := r.wrapArgs([]string{"log", "-r", "@"})

	assert.Equal(t, sshBaseOpts, got[:n])
	assert.Equal(t, "user@host", got[n])
	assert.Equal(t, remoteCommand(r.jjScript([]string{"log", "-r", "@"})), got[n+1])
	assert.Len(t, got, n+2)
}

func TestSSHRunner_jjScript(t *testing.T) {
	r := NewSSHRunner("user@host", "/home/user/repo")
	// jjNoWrap injected at the runner boundary so every jj command gets
	// wrap-safe output without per-builder overrides.
	// It runs from the repo, as LocalRunner does: jj finds the repo's own
	// config (its aliases) from its working directory, not from -R.
	assert.Equal(t,
		"cd -- '/home/user/repo' && set -- jj -R '/home/user/repo' '--config=ui.log-word-wrap=false' 'log' '-r' '@'",
		r.jjScript([]string{"log", "-r", "@"}))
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
	// the file's own directory.
	r := NewSSHRunner("user@host", "/repo")
	for rel, vars := range map[string]string{
		"src/main.go":   `lightjj_repo='/repo' lightjj_dir='./src/' lightjj_file='./main.go'`,
		"README":        `lightjj_repo='/repo' lightjj_dir='./' lightjj_file='./README'`,
		"foo; rm -rf ~": `lightjj_repo='/repo' lightjj_dir='./' lightjj_file='./foo; rm -rf ~'`,
		"a b/it's.txt":  `lightjj_repo='/repo' lightjj_dir='./a b/' lightjj_file='./it'\''s.txt'`,
	} {
		assert.Equal(t, vars+"\n"+writeFileCheck+`exec >"$lightjj_file" && set -- cat`, r.writeFileScript(rel))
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
	assert.True(t, strings.HasPrefix(r.writeFileScript(`src\main.go`), `lightjj_repo='/repo' lightjj_dir='./src/' lightjj_file='./main.go'`+"\n"))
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
	scripts := append([]string{probeScript, NewSSHRunner("h", "/r").writeFileScript("a/b")}, hostileWords...)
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
