// Package runner defines the CommandRunner interface for executing jj commands.
// Production code uses LocalRunner (or SSHRunner for remote repos).
// Tests use testutil.MockRunner.
package runner

import (
	"context"
	"io"
)

// CommandRunner abstracts jj command execution.
// This is the key seam between the web API layer and the jj CLI.
type CommandRunner interface {
	// Run executes a jj command synchronously and returns its output.
	// Trailing newlines are stripped — output is display-oriented text.
	// For byte-exact content (file bodies), use ReadBytes.
	// Stdout ONLY, even when it is empty: callers parse this as data, and an
	// empty description/diff is a legitimate result that a stray stderr warning
	// must never stand in for. Callers that want stderr use RunForMutation or
	// StreamCombined.
	Run(ctx context.Context, args []string) ([]byte, error)

	// ReadBytes executes a jj command and returns stdout byte-exact, no
	// trailing-newline stripping. Use for `jj file show` — file content
	// is data, not display text; a stripped trailing newline breaks the
	// merge-editor round trip (saved file loses its final \n → spurious
	// "\ No newline at end of file" diff).
	ReadBytes(ctx context.Context, args []string) ([]byte, error)

	// RunWithInput executes a jj command with stdin input.
	RunWithInput(ctx context.Context, args []string, stdin string) ([]byte, error)

	// RunForMutation is RunWithInput but returns stdout and stderr separately.
	// Only server.runMutation uses this — `jj rebase` prints rebased commits
	// to stdout AND "Warning: conflicts created" to stderr on exit-0. Run()
	// drops stderr; mutations need both.
	RunForMutation(ctx context.Context, args []string, stdin string) (stdout, stderr []byte, err error)

	// StreamCombined executes a jj command and returns a streaming reader for
	// combined stdout+stderr. `jj git push`/`fetch` write all progress to
	// stderr (stdout is empty). Close() returns the process exit error and
	// is idempotent — safe to defer alongside an explicit close.
	StreamCombined(ctx context.Context, args []string) (io.ReadCloser, error)

	// RunRaw executes an arbitrary command (argv[0] is the binary) in the
	// repo's working directory. Unlike Run, this does NOT prepend "jj".
	// Used for sidecar tooling (gh) that must run where the repo lives —
	// in SSH mode that means on the remote host.
	RunRaw(ctx context.Context, argv []string) ([]byte, error)

	// WriteFile writes content to relPath under the repo root. relPath is
	// ASSUMED lexically-validated (the handler does `..`/`.jj`/absolute
	// checks). Both check where the write really lands first (no escape
	// from the repo, no .git/.jj at any depth, by identity): local with
	// os.SameFile, then writing only to the file it checked
	// (RewriteChecked); SSH on the remote with its POSIX tools (cd -P,
	// pwd -P, test -ef), once all of content is there, then has `cat` copy it
	// to the file. An SSH connection that breaks leaves the file unchanged or
	// written whole (ConnectionLost).
	WriteFile(ctx context.Context, relPath string, content []byte) error
}

// RunAfter runs two jj commands on r, one after the other: first, for its
// effect, and args only if first worked. It returns what r.Run returns for
// args, and first's own error apart, as firstErr. For a check that snapshots
// and then looks: SSHRunner makes one round trip of the two (runAfter), every
// other runner calls Run twice. In one round trip, a warning from first comes
// along in args' error.
func RunAfter(ctx context.Context, r CommandRunner, first, args []string) (out []byte, firstErr, err error) {
	if ssh, ok := r.(*SSHRunner); ok {
		return ssh.runAfter(ctx, first, args)
	}
	if _, firstErr = r.Run(ctx, first); firstErr != nil {
		return nil, firstErr, nil
	}
	out, err = r.Run(ctx, args)
	return out, nil, err
}

// RunRawMutation is r.RunRaw for a command that changes something: over SSH, a
// connection that breaks while it runs is told from its failure
// (ConnectionLost), as RunForMutation does.
func RunRawMutation(ctx context.Context, r CommandRunner, argv []string) ([]byte, error) {
	if ssh, ok := r.(*SSHRunner); ok {
		if err := ssh.checkShell(ctx); err != nil {
			return nil, err
		}
		out, _, err := ssh.runAnnounced(ctx, ssh.rawScript(argv), "")
		return out, err
	}
	return r.RunRaw(ctx, argv)
}

// StreamSession is r.StreamCombined for a command that gets a session of its own
// on this machine (OwnSession), so that it can be ended together with all it
// starts, by process group. Over SSH the remote's sshd makes one for every command.
// On this machine the result is a *Session, which the caller has to Reap.
func StreamSession(ctx context.Context, r CommandRunner, args []string) (io.ReadCloser, error) {
	if local, ok := r.(*LocalRunner); ok {
		pipe, cmd, err := local.start(ctx, args, OwnSession)
		if err != nil {
			return nil, err
		}
		return &Session{out: pipe, cmd: cmd}, nil
	}
	return r.StreamCombined(ctx, args)
}

// RunSession is r.RunRaw for a command that must outlive a Ctrl-C at lightjj's
// terminal, or its closing: on this machine it gets a session of its own (OwnSession).
func RunSession(ctx context.Context, r CommandRunner, argv []string) ([]byte, error) {
	if local, ok := r.(*LocalRunner); ok {
		return local.raw(ctx, argv, OwnSession)
	}
	return r.RunRaw(ctx, argv)
}
