package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync/atomic"
)

// SSHRunner executes jj commands on a remote host via SSH.
//
// sshd runs the command it is given as `<login shell> -c <command>`, and the
// remote user's login shell may be sh, bash or zsh, or just as well fish,
// nushell or tcsh — which quote differently enough that no one spelling of an
// argument reads the same in all of them. So the login shell never sees an
// argument: every command is a POSIX sh script, and the login shell gets only
// a fixed trampoline that hands it to sh (remoteCommand). Before its first
// command a runner checks that the login shell really passes the trampoline
// through unchanged (checkShell), and runs nothing if it doesn't.
type SSHRunner struct {
	Host     string
	RepoPath string
	local    *LocalRunner
	shellOK  atomic.Bool // checkShell passed; never reset
}

// LogLevel=ERROR suppresses SSH's own Warning:/INFO stderr lines
// ("Warning: Permanently added 'host' (ED25519) to the list of known hosts.")
// which otherwise trip hasWarningLine() in server.go and surface as amber
// MessageBar toasts for every SSH mutation. ERROR-level (auth failure,
// connection refused) still passes through and becomes a proper Go error.
// Not `ssh -q`: that silences errors too.
var sshBaseOpts = []string{"-o", "LogLevel=ERROR"}

func NewSSHRunner(host string, repoPath string) *SSHRunner {
	return &SSHRunner{
		Host:     host,
		RepoPath: repoPath,
		local:    &LocalRunner{Binary: "ssh"},
	}
}

// sshArgv runs the sh script on the host.
func (r *SSHRunner) sshArgv(script string) []string {
	return append(append([]string(nil), sshBaseOpts...), r.Host, remoteCommand(script))
}

// jjScript runs jj on RepoPath. See local.go:jjNoWrap — injected once at the
// runner boundary so every jj builder gets wrap-safe output. SSHRunner's inner
// local uses Binary="ssh", so local.go's prependJJFlags doesn't fire here.
func (r *SSHRunner) jjScript(jjArgs []string) string {
	return "exec jj -R " + posixQuote(r.RepoPath) + " " + quoteAll(append([]string{jjNoWrap}, jjArgs...))
}

func (r *SSHRunner) wrapArgs(jjArgs []string) []string {
	return r.sshArgv(r.jjScript(jjArgs))
}

func (r *SSHRunner) Run(ctx context.Context, args []string) ([]byte, error) {
	if err := r.checkShell(ctx); err != nil {
		return nil, err
	}
	return r.local.Run(ctx, r.wrapArgs(args))
}

func (r *SSHRunner) ReadBytes(ctx context.Context, args []string) ([]byte, error) {
	if err := r.checkShell(ctx); err != nil {
		return nil, err
	}
	return r.local.ReadBytes(ctx, r.wrapArgs(args))
}

func (r *SSHRunner) RunWithInput(ctx context.Context, args []string, stdin string) ([]byte, error) {
	if err := r.checkShell(ctx); err != nil {
		return nil, err
	}
	return r.local.RunWithInput(ctx, r.wrapArgs(args), stdin)
}

func (r *SSHRunner) RunForMutation(ctx context.Context, args []string, stdin string) ([]byte, []byte, error) {
	if err := r.checkShell(ctx); err != nil {
		return nil, nil, err
	}
	return r.local.RunForMutation(ctx, r.wrapArgs(args), stdin)
}

func (r *SSHRunner) StreamCombined(ctx context.Context, args []string) (io.ReadCloser, error) {
	if err := r.checkShell(ctx); err != nil {
		return nil, err
	}
	// Merging the local ssh process's stderr→stdout also merges the remote's:
	// ssh routes remote stderr → local stderr, remote stdout → local stdout.
	return r.local.StreamCombined(ctx, r.wrapArgs(args))
}

// rawScript runs argv in the remote repo directory. gh has no -R equivalent;
// it infers the repo from cwd, so we cd into RepoPath first. `cd --` stops
// flag parsing in case RepoPath starts with `-`.
func (r *SSHRunner) rawScript(argv []string) string {
	return "cd -- " + posixQuote(r.RepoPath) + " && exec " + quoteAll(argv)
}

func (r *SSHRunner) RunRaw(ctx context.Context, argv []string) ([]byte, error) {
	if err := r.checkShell(ctx); err != nil {
		return nil, err
	}
	return r.local.Run(ctx, r.sshArgv(r.rawScript(argv)))
}

// writeFileScript is the remote half of WriteFile: `cat >` is the canonical
// stdin-to-file. relPath is single-quoted: no ~/$VAR expansion, so a file
// literally named `$HOME` writes as-is under RepoPath.
//
// filepath.ToSlash: the handler passes validateRepoRelativePath output,
// which goes through filepath.Clean → OS-native separators. On a Windows
// host, `src/main.go` → `src\main.go`, and `cat > 'src\main.go'` on the
// POSIX remote writes a literal backslash-in-name file at repo root. Same
// pattern as open.go:127 for the remote-editor substitution path.
func (r *SSHRunner) writeFileScript(relPath string) string {
	return "cd -- " + posixQuote(r.RepoPath) + " && exec cat > " + posixQuote(filepath.ToSlash(relPath))
}

// WriteFile pipes content to `cat > <relPath>` on the remote host, cwd set to
// RepoPath. relPath MUST be pre-validated (lexical: no `..`/`.jj`/abs/null) —
// quoting prevents injection but doesn't reject traversal. Symlink-escape
// is omitted: SSH mode already grants remote shell; a tracked symlink has the
// same threat model as any other remote filesystem op the user could run.
func (r *SSHRunner) WriteFile(ctx context.Context, relPath string, content []byte) error {
	if err := r.checkShell(ctx); err != nil {
		return err
	}
	_, err := r.local.RunWithInput(ctx, r.sshArgv(r.writeFileScript(relPath)), string(content))
	return err
}

// ResolveWorkspaceRoot returns the jj workspace root for an arbitrary path on
// the remote host (NOT r.RepoPath — used for tab-open validation where path
// is user input). -R lets jj do the upward .jj search, same as the local
// `cmd.Dir = dir` approach.
func (r *SSHRunner) ResolveWorkspaceRoot(ctx context.Context, path string) (string, error) {
	if err := r.checkShell(ctx); err != nil {
		return "", err
	}
	out, err := r.local.Run(ctx, r.sshArgv(resolveRootScript(path)))
	if err != nil {
		return "", fmt.Errorf("not a usable jj workspace on %s: %s", r.Host, path)
	}
	return strings.TrimSpace(string(out)), nil
}

// resolveRootScript prints the workspace root, after the same probe as local's
// probeWorkspace: `workspace root` succeeds in a forgotten workspace, resolving @
// doesn't.
func resolveRootScript(path string) string {
	p := quoteRemotePath(path)
	return "jj -R " + p + ` log -r @ --no-graph --ignore-working-copy --color never -T '""' && exec jj -R ` + p + " workspace root"
}

// quoteRemotePath quotes a user-supplied remote path for sh, but lets a
// leading ~/ expand to the remote user's home: jj doesn't expand ~ itself,
// and single quotes suppress it. So `~` becomes "$HOME" and the rest is
// single-quoted — adjacent quoted strings concatenate.
func quoteRemotePath(path string) string {
	if path == "~" {
		return `"$HOME"`
	}
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		return `"$HOME"/` + posixQuote(rest)
	}
	return posixQuote(path)
}

// posixQuote makes s one literal word for sh: inside '…' every byte is
// literal, and each ' closes the quotes, is written \', and reopens them.
// Only sh reads it — see remoteCommand.
func posixQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func quoteAll(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = posixQuote(a)
	}
	return strings.Join(quoted, " ")
}

// remoteCommand is the command sshd hands the login shell: a fixed trampoline
// that has sh run script.
//
//	sh -c 'eval "$(printf "<script>")"'
//
// Every byte of script outside [A-Za-z0-9 ,./:=@_+-] is written as a
// three-digit octal escape, which printf turns back into that byte. So the
// login shell sees only printable ASCII: letters, digits, those few marks,
// the trampoline's own ' " $ ( ), and backslashes each followed by an octal
// digit — no quote, newline, `!`, `%` or doubled backslash inside the single
// quotes. Each shell family reads that literally: POSIX shells; fish, whose
// only escapes inside '…' are \\ and \'; nushell, whose '…' is a raw string;
// and csh/tcsh, which a `!` or a newline would break. sh then reads the
// decoded script in its own quoting, the one the script is written in, and
// stdin passes through untouched to the command, which reads it.
//
// A digit right after an escape is escaped too, so no printf can take it as a
// fourth digit. NUL is left as is: exec refuses such an argument, as it does
// for LocalRunner, rather than sending something else.
func remoteCommand(script string) string {
	var b strings.Builder
	b.WriteString(`sh -c 'eval "$(printf "`)
	afterEscape := false
	for i := 0; i < len(script); i++ {
		c := script[i]
		digit := '0' <= c && c <= '9'
		if c == 0 || plainByte(c) && !(afterEscape && digit) {
			b.WriteByte(c)
			afterEscape = false
			continue
		}
		fmt.Fprintf(&b, `\%03o`, c)
		afterEscape = true
	}
	b.WriteString(`")"'`)
	return b.String()
}

// plainByte reports whether remoteCommand writes c as itself.
func plainByte(c byte) bool {
	switch {
	case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		return true
	}
	return strings.IndexByte(" ,./:=@_+-", c) >= 0
}

// ErrLoginShell means the remote login shell did not pass lightjj's test
// command through to sh unchanged, so lightjj runs nothing there.
var ErrLoginShell = errors.New("the remote login shell changed lightjj's test command")

// probeBytes is every byte but NUL, the backquote first: a shell that decoded
// the escapes itself would hand sh an unclosed backquote, which sh refuses to
// parse, so not even the probe runs anything there.
var probeBytes = func() string {
	b := []byte{'`'}
	for c := 1; c < 256; c++ {
		if c != '`' {
			b = append(b, byte(c))
		}
	}
	return string(b)
}()

// probeScript prints probeBytes from one single-quoted word, the way
// commands carry their arguments.
var probeScript = "printf '%s' " + posixQuote(probeBytes)

// checkShell runs probeScript through the trampoline once per runner and
// requires probeBytes back. Contains, not equality: an rc file that prints
// a banner on every ssh command doesn't change what the command receives.
// Only success is remembered — a failed connection is retried next call.
// Concurrent first calls may each probe; that is harmless.
func (r *SSHRunner) checkShell(ctx context.Context) error {
	if r.shellOK.Load() {
		return nil
	}
	out, err := r.local.Run(ctx, r.sshArgv(probeScript))
	if err != nil {
		return fmt.Errorf("ssh %s: lightjj runs nothing until it has checked that the login shell passes its commands to sh unchanged, and that check failed: %w", r.Host, err)
	}
	if !bytes.Contains(out, []byte(probeBytes)) {
		return fmt.Errorf("ssh %s: %w, so lightjj won't run commands there. It needs a login shell that passes a single-quoted word to sh as written; sh, bash, zsh, ksh, fish, nushell, tcsh and csh all do. Change the account's login shell (chsh) to one of those", r.Host, ErrLoginShell)
	}
	r.shellOK.Store(true)
	return nil
}
