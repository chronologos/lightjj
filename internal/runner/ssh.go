package runner

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"
)

// SSHRunner executes jj commands on a remote host via SSH.
// Each command is wrapped as: ssh -o LogLevel=ERROR <host> "jj -R <repoPath> <args...>"
type SSHRunner struct {
	Host     string
	RepoPath string
	local    *LocalRunner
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

func (r *SSHRunner) sshArgv(remoteCmd string) []string {
	return append(append([]string(nil), sshBaseOpts...), r.Host, remoteCmd)
}

func (r *SSHRunner) wrapArgs(jjArgs []string) []string {
	// See local.go:jjNoWrap — inject once at the runner boundary so every jj
	// builder gets wrap-safe output. SSHRunner's inner local uses Binary="ssh",
	// so local.go's prependJJFlags doesn't fire for this path.
	withFlags := append([]string{jjNoWrap}, jjArgs...)
	return r.sshArgv(fmt.Sprintf("jj -R %s %s", shellQuote(r.RepoPath), quoteAll(withFlags)))
}

func (r *SSHRunner) Run(ctx context.Context, args []string) ([]byte, error) {
	return r.local.Run(ctx, r.wrapArgs(args))
}

func (r *SSHRunner) ReadBytes(ctx context.Context, args []string) ([]byte, error) {
	return r.local.ReadBytes(ctx, r.wrapArgs(args))
}

func (r *SSHRunner) RunWithInput(ctx context.Context, args []string, stdin string) ([]byte, error) {
	return r.local.RunWithInput(ctx, r.wrapArgs(args), stdin)
}

func (r *SSHRunner) RunForMutation(ctx context.Context, args []string, stdin string) ([]byte, []byte, error) {
	return r.local.RunForMutation(ctx, r.wrapArgs(args), stdin)
}

func (r *SSHRunner) StreamCombined(ctx context.Context, args []string) (io.ReadCloser, error) {
	// Merging the local ssh process's stderr→stdout also merges the remote's:
	// ssh routes remote stderr → local stderr, remote stdout → local stdout.
	return r.local.StreamCombined(ctx, r.wrapArgs(args))
}

// wrapRaw builds an ssh invocation that runs argv in the remote repo
// directory. gh has no -R equivalent; it infers the repo from cwd, so we
// cd into RepoPath first.
func (r *SSHRunner) wrapRaw(argv []string) []string {
	return r.sshArgv(fmt.Sprintf("cd -- %s && %s", shellQuote(r.RepoPath), quoteAll(argv)))
}

func (r *SSHRunner) RunRaw(ctx context.Context, argv []string) ([]byte, error) {
	return r.local.Run(ctx, r.wrapRaw(argv))
}

// writeFileCmd builds the remote shell command for WriteFile. Split out for
// testability — argv correctness is the only thing worth unit-testing here;
// actual SSH execution is covered by integration/manual testing.
//
// `cat >` is the canonical stdin-to-file. `cd --` stops flag parsing in case
// RepoPath starts with `-`. relPath is single-quoted: no ~/$VAR expansion, so
// a file literally named `$HOME` writes as-is under RepoPath.
//
// filepath.ToSlash: the handler passes validateRepoRelativePath output,
// which goes through filepath.Clean → OS-native separators. On a Windows
// host, `src/main.go` → `src\main.go`, and `cat > 'src\main.go'` on the
// POSIX remote writes a literal backslash-in-name file at repo root. Same
// pattern as open.go:127 for the remote-editor substitution path.
func (r *SSHRunner) writeFileCmd(relPath string) string {
	return fmt.Sprintf("cd -- %s && cat > %s", shellQuote(r.RepoPath), shellQuote(filepath.ToSlash(relPath)))
}

// WriteFile pipes content to `cat > <relPath>` on the remote host, cwd set to
// RepoPath. relPath MUST be pre-validated (lexical: no `..`/`.jj`/abs/null) —
// shellQuote prevents injection but doesn't reject traversal. Symlink-escape
// is omitted: SSH mode already grants remote shell; a tracked symlink has the
// same threat model as any other remote filesystem op the user could run.
func (r *SSHRunner) WriteFile(ctx context.Context, relPath string, content []byte) error {
	_, err := r.local.RunWithInput(ctx, r.sshArgv(r.writeFileCmd(relPath)), string(content))
	return err
}

// ResolveWorkspaceRoot returns the jj workspace root for an arbitrary path on
// the remote host (NOT r.RepoPath — used for tab-open validation where path
// is user input). -R lets jj do the upward .jj search, same as the local
// `cmd.Dir = dir` approach.
func (r *SSHRunner) ResolveWorkspaceRoot(ctx context.Context, path string) (string, error) {
	out, err := r.local.Run(ctx, r.sshArgv(resolveRootCmd(path)))
	if err != nil {
		return "", fmt.Errorf("not a usable jj workspace on %s: %s", r.Host, path)
	}
	return strings.TrimSpace(string(out)), nil
}

// resolveRootCmd prints the workspace root, after the same probe as local's
// probeWorkspace: `workspace root` succeeds in a forgotten workspace, resolving @
// doesn't. Plain `&&` — the remote login shell need not be POSIX.
func resolveRootCmd(path string) string {
	p := quoteRemotePath(path)
	return fmt.Sprintf(`jj -R %s log -r @ --no-graph --ignore-working-copy --color never -T '""' && jj -R %s workspace root`, p, p)
}

// quoteRemotePath quotes a user-supplied remote path for safe shell use,
// but allows a leading ~/ to expand to the remote user's home. shellQuote
// (single-quotes) suppresses both ~ and $HOME; jj doesn't expand ~ itself.
// So we emit a double-quoted "$HOME" prefix and single-quote the rest —
// adjacent quoted strings concatenate in the shell.
func quoteRemotePath(path string) string {
	if path == "~" {
		return `"$HOME"`
	}
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		return `"$HOME"/` + shellQuote(rest)
	}
	return shellQuote(path)
}

// shellQuote makes s one literal word for the remote LOGIN shell — sshd runs
// the command as `$SHELL -c <cmd>`, so that is sh, bash or zsh, and just as
// well fish. fish's single quotes are not fully literal: `\\` and `\'` are
// escapes inside them, so a value holding a backslash was read differently
// there (`a\\b` arrived as `a\b`) and could end the quoting early. So no `'`
// or `\` is ever written inside the quotes: each goes outside, backslash-
// escaped, which every one of these shells reads as that one character.
// Byte-wise is UTF-8 safe — both are ASCII and never part of a longer rune.
func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	var b strings.Builder
	open := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\'' || c == '\\' {
			if open {
				b.WriteByte('\'')
				open = false
			}
			b.WriteByte('\\')
			b.WriteByte(c)
			continue
		}
		if !open {
			b.WriteByte('\'')
			open = true
		}
		b.WriteByte(c)
	}
	if open {
		b.WriteByte('\'')
	}
	return b.String()
}

func quoteAll(args []string) string {
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = shellQuote(a)
	}
	return strings.Join(quoted, " ")
}
