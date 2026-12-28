package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
)

// SSHRunner executes jj commands on a remote host via SSH.
//
// sshd runs the command it is given as `<login shell> -c <command>`, and the
// remote user's login shell may be sh, bash or zsh, or just as well fish,
// nushell or tcsh — which quote differently enough that no one spelling of an
// argument reads the same in all of them. So the login shell never sees an
// argument: every command is a POSIX sh script that leaves the command's argv
// in "$@", and the login shell gets only a fixed trampoline that hands the
// script to sh and runs that argv (remoteCommand). Before its first command a
// runner checks that the trampoline really delivers argv unchanged
// (checkShell), and runs nothing if it doesn't. The runners ForRepo derives
// share that check, and the ssh options (sshOptions): they depend on the
// account and the user's ssh config, not the repo.
type SSHRunner struct {
	Host     string
	RepoPath string
	local    *LocalRunner
	shellOK  *atomic.Bool // checkShell passed for Host; shared with ForRepo's runners, never reset
	opts     *sshOptions  // shared with ForRepo's runners
}

// LogLevel=ERROR suppresses SSH's own Warning:/INFO stderr lines
// ("Warning: Permanently added 'host' (ED25519) to the list of known hosts.")
// which otherwise trip hasWarningLine() in server.go and surface as amber
// MessageBar toasts for every SSH mutation. ERROR-level (auth failure,
// connection refused) still passes through and becomes a proper Go error.
// Not `ssh -q`: that silences errors too.
var sshBaseOpts = []string{"-o", "LogLevel=ERROR"}

// sshDefaults are lightjj's values for options the user's ssh config leaves
// unset, as `ssh -G <host>` prints them (key, then its value when unset).
// Options on ssh's command line win over ~/.ssh/config, so each is passed
// only where the user set nothing: a host reached through a slow jump host
// keeps the longer ConnectTimeout its user gave it.
//
// ConnectTimeout bounds the TCP connect and the banner exchange. Without one,
// a command sent during a network stall (a dropped Wi-Fi, a laptop waking up)
// waited for the network to come back and then ran, up to mutationTimeout
// later, after the browser had given up and the user may have retried: two
// clicks on New made two commits. With it the command fails before it reaches
// the remote. ServerAliveInterval (ssh's ServerAliveCountMax defaults to 3)
// ends a connection that goes silent once established after about 45s with
// no answer from the server, rather than when the network returns; the
// command has reached the remote by then and may still finish there. A long
// push that prints nothing still answers keepalives. Neither applies when
// the user's config multiplexes (ControlMaster) over a master connection
// started outside lightjj: lightjj's ssh is then a client of that master.
var sshDefaults = []struct{ key, unset, opt string }{
	{"connecttimeout", "none", "ConnectTimeout=10"},
	{"serveraliveinterval", "0", "ServerAliveInterval=15"},
}

// sshOptions are the options every ssh call gets: sshBaseOpts, then the
// sshDefaults the user's config leaves unset. They are read from `ssh -G`
// once per host (resolveOpts, before checkShell's probe), a local command
// that touches no network; until then every default applies.
type sshOptions struct {
	mu       sync.Mutex
	resolved bool
	opts     []string
}

func allSSHDefaults(set map[string]string) []string {
	opts := append([]string(nil), sshBaseOpts...)
	for _, d := range sshDefaults {
		if v, ok := set[d.key]; !ok || v == d.unset {
			opts = append(opts, "-o", d.opt)
		}
	}
	return opts
}

// current is the options to pass now, a copy the caller may append to.
func (o *sshOptions) current() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.resolved {
		return allSSHDefaults(nil)
	}
	return append([]string(nil), o.opts...)
}

// resolveOpts reads the user's ssh config for Host (`ssh -G`), once. An
// `ssh -G` that fails (a config ssh can't parse, which fails every command
// anyway, or an ssh older than 6.8 without -G) leaves every default in place
// for good; only a call whose context ran out asks again.
func (r *SSHRunner) resolveOpts(ctx context.Context) {
	r.opts.mu.Lock()
	resolved := r.opts.resolved
	r.opts.mu.Unlock()
	if resolved {
		return
	}
	out, err := r.local.Run(ctx, []string{"-G", r.Host})
	if err != nil && ctx.Err() != nil {
		return
	}
	set := map[string]string{}
	for _, line := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), " "); ok {
			set[strings.ToLower(k)] = strings.TrimSpace(v)
		}
	}
	r.opts.mu.Lock()
	r.opts.opts, r.opts.resolved = allSSHDefaults(set), true
	r.opts.mu.Unlock()
}

func NewSSHRunner(host string, repoPath string) *SSHRunner {
	return &SSHRunner{
		Host:     host,
		RepoPath: repoPath,
		local:    &LocalRunner{Binary: "ssh"},
		shellOK:  new(atomic.Bool),
		opts:     new(sshOptions),
	}
}

// ForRepo returns a runner for another repo on the same host. It shares r's
// shell check, so a new tab doesn't pay the probe's round trip again once any
// of these runners has passed it, and none skips it before then. What the
// check tests, the login shell and the sh on its PATH, belongs to the account
// Host names: sh starts before any script's cd.
func (r *SSHRunner) ForRepo(repoPath string) *SSHRunner {
	local := *r.local
	return &SSHRunner{Host: r.Host, RepoPath: repoPath, local: &local, shellOK: r.shellOK, opts: r.opts}
}

// sshArgv runs the sh script on the host.
func (r *SSHRunner) sshArgv(script string) []string {
	return append(r.opts.current(), r.Host, remoteCommand(script))
}

// remoteDir quotes a remote directory for a script's `cd --`: a leading ~/
// is the remote home (quoteRemotePath), and a relative path, relative to the
// remote home where sshd starts the script, gets "./" so cd doesn't search
// CDPATH (and print where it went, ahead of the command's output). RepoPath
// is relative only when the startup lookup of the workspace root failed and
// main.go kept the path as typed.
func remoteDir(dir string) string {
	if dir != "~" && !strings.HasPrefix(dir, "~/") && !strings.HasPrefix(dir, "/") {
		dir = "./" + dir
	}
	return quoteRemotePath(dir)
}

// jjScript sets the argv of jj on RepoPath, run from RepoPath as LocalRunner
// runs it (cmd.Dir): jj reads the repository's own config (its aliases among
// it) from the workspace it finds from its working directory, not from -R, and
// an alias that runs a program (`util exec`) runs it there. From sshd's
// starting directory, the remote home, a repository alias was an unrecognized
// subcommand and a script alias acted on ~. `-R .` still pins the workspace to
// that directory (jj doesn't search upward from it), and doesn't name RepoPath
// a second time: a relative path would be read from inside itself. A cd that
// fails stops the script (remoteCommand's `|| exit`). See local.go:jjNoWrap —
// injected once at the runner boundary so every jj builder gets wrap-safe
// output. SSHRunner's inner local uses Binary="ssh", so local.go's
// prependJJFlags doesn't fire here.
func (r *SSHRunner) jjScript(jjArgs []string) string {
	return "cd -- " + remoteDir(r.RepoPath) + " && set -- jj -R . " + quoteAll(append([]string{jjNoWrap}, jjArgs...))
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

// firstDone is what runAfterScript prints between its two commands.
const firstDone = "lightjj-first-done\n"

// runAfterScript runs jj with the args first and, if that succeeds, prints
// firstDone and sets the argv of jj with args. first runs inside the script, so
// it gets the user's LC_ALL back here, as the trampoline does for the command it
// execs (remoteCommand), and its stdout is dropped; in a subshell, so nothing it
// takes to set its argv reaches the second. A first that fails ends the script
// with its exit status and stderr.
func (r *SSHRunner) runAfterScript(first, args []string) string {
	return "( " + r.jjScript(first) + " && " +
		`if [ -z "$lightjj_lc_set" ]; then "$@"; else LC_ALL=$lightjj_lc "$@"; fi >/dev/null ) && ` +
		"echo " + strings.TrimSuffix(firstDone, "\n") + " && " + r.jjScript(args)
}

// runAfter is RunAfter in one round trip. The two are still two processes, the
// second started once the first has ended, as with two calls to Run. Which one
// failed is told by firstDone, also when the connection drops between them.
func (r *SSHRunner) runAfter(ctx context.Context, first, args []string) (out []byte, firstErr, err error) {
	if err := r.checkShell(ctx); err != nil {
		return nil, err, nil
	}
	out, err = r.local.Run(ctx, r.sshArgv(r.runAfterScript(first, args)))
	if err != nil {
		var exit *exitError
		if !errors.As(err, &exit) {
			return nil, err, nil
		}
		_, second, ok := bytes.Cut(exit.stdout, []byte(firstDone))
		if !ok {
			return nil, err, nil
		}
		if exit.output == strings.TrimSpace(string(exit.stdout)) { // no stderr
			exit.output = strings.TrimSpace(string(second)) // without firstDone
		}
		return nil, nil, err
	}
	// Run trims the newline that ends firstDone when args prints nothing.
	_, out, ok := bytes.Cut(append(out, '\n'), []byte(firstDone))
	if !ok {
		return nil, fmt.Errorf("ssh %s: the remote didn't run %s", r.Host, strings.Join(first, " ")), nil
	}
	return bytes.TrimRight(out, "\n"), nil, nil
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
	return r.local.RunWithInput(ctx, r.sshArgv(r.receiveScript(stdin)+r.jjScript(args)), stdin)
}

func (r *SSHRunner) RunForMutation(ctx context.Context, args []string, stdin string) ([]byte, []byte, error) {
	if err := r.checkShell(ctx); err != nil {
		return nil, nil, err
	}
	return r.runAnnounced(ctx, r.receiveScript(stdin)+r.jjScript(args), stdin)
}

// runAnnounced runs script, which sets a command's argv, announced: a connection
// that breaks while it runs is a connectionLostError.
func (r *SSHRunner) runAnnounced(ctx context.Context, script, stdin string) ([]byte, []byte, error) {
	stdout, stderr, err := r.local.RunForMutation(ctx, r.sshArgv(announced(script)), stdin)
	if err != nil {
		var exit *exitError
		if !errors.As(err, &exit) {
			return nil, nil, err
		}
		printed, started := cutStarted(exit.stdout)
		if exit.output == strings.TrimSpace(string(exit.stdout)) { // no stderr
			exit.output = strings.TrimSpace(string(printed)) // without startedLine
		}
		exit.stdout = printed
		if exit.code == 255 && started {
			return nil, nil, &connectionLostError{host: r.Host}
		}
		if exit.code == 255 && exit.output == "" {
			exit.output = "ssh gave no reason" // rather than a page of script
		}
		exit.code = remoteStatus(exit.code)
		return nil, nil, err
	}
	// Run trims the newline that ends startedLine when the command prints nothing.
	stdout, _ = cutStarted(append(stdout, '\n'))
	return bytes.TrimRight(stdout, "\n"), stderr, nil
}

func (r *SSHRunner) StreamCombined(ctx context.Context, args []string) (io.ReadCloser, error) {
	if err := r.checkShell(ctx); err != nil {
		return nil, err
	}
	// Merging the local ssh process's stderr→stdout also merges the remote's:
	// ssh routes remote stderr → local stderr, remote stdout → local stdout.
	rc, err := r.local.StreamCombined(ctx, r.sshArgv(announced(r.jjScript(args))))
	if err != nil {
		return nil, err
	}
	return &announcedStream{ReadCloser: rc, host: r.Host}, nil
}

// startedLine is what an announced script prints first, ahead of anything its
// command prints; the caller never sees it.
const startedLine = "lightjj-started\n"

// failed255 is the status an announced script ends with when its command
// exits with 255, so that a 255 is always ssh's own.
const failed255 = 254

// announced has script, which sets a command's argv, tell a connection that
// broke while the command ran from the other ways to fail, but for one (below).
// All that ssh says is 255, and that is also
//
//   - a connection that never opened: startedLine didn't come;
//   - jj's own status for an internal error, or an alias's program's
//     (`util exec` passes it on): it comes back as failed255;
//   - a command that a signal ended, which sshd reports without a status: the
//     sh that waits for the command turns it into one.
//
// ssh's words can't tell them apart: at LogLevel=ERROR it says nothing of a
// server that stopped answering (ServerAliveInterval), nor of one that hung up
// before the login. So a command whose startedLine was lost with the connection
// counts as not started; mostly it wasn't, since a line printed to a connection
// that sshd knows is gone ends sh (SIGPIPE).
//
// That sh outlives a signal to its whole process group: an alias's script may
// send one (`kill 0`, often in a trap that cleans up background jobs). What it
// can't tell is that signal ending the login shell, where that waits for sh
// rather than becoming it: dash, fish, tcsh and others do, bash, zsh and ksh
// don't. That counts as a lost connection, though the connection is fine. An
// `exec` in front of the trampoline would settle it, but a restricted shell
// (rbash) refuses one.
func announced(script string) string {
	return "echo " + strings.TrimSuffix(startedLine, "\n") + " || exit\n" + script + " && set -- sh -c " +
		posixQuote(fmt.Sprintf(`trap : HUP INT TERM; "$@"; s=$?; [ $s -ne 255 ] || s=%d; exit $s`, failed255)) + ` sh "$@"`
}

// cutStarted is out without its startedLine, and whether it had one. What an
// rc file prints on every ssh command comes before it.
func cutStarted(out []byte) ([]byte, bool) {
	before, after, ok := bytes.Cut(out, []byte(startedLine))
	if !ok {
		return out, false
	}
	return append(before[:len(before):len(before)], after...), true
}

// remoteStatus is the command's own status, from an announced script's.
func remoteStatus(code int) int {
	if code == failed255 {
		return 255
	}
	return code
}

type connectionLostError struct {
	host    string
	outcome string // what is known of the command, if more than that nothing is
}

func (e *connectionLostError) Error() string {
	outcome := e.outcome
	if outcome == "" {
		outcome = "the operation may still be running or have completed (check the log)"
	}
	return "SSH connection to " + e.host + " lost — " + outcome
}

// ConnectionLost reports whether err, from RunForMutation, RunRawMutation,
// WriteFile or a StreamCombined reader's Close, means that the SSH connection
// broke while the command ran: it may run on, and nobody knows how it ended.
// False for a connection that never opened and for a command that failed by
// itself, unless a signal to its whole process group ended the login shell too
// (see announced).
func ConnectionLost(err error) bool {
	var lost *connectionLostError
	return errors.As(err, &lost)
}

// announcedStream is the output of an announced script, without its startedLine,
// and with a Close that knows a lost connection.
type announcedStream struct {
	io.ReadCloser
	host    string
	held    []byte      // read, and not returned yet
	readErr error       // what ended the reading, once held is returned
	started atomic.Bool // startedLine has come; Close may run while a Read does
}

func (s *announcedStream) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for {
		// Until startedLine has come, an end of held that may be its beginning waits.
		ready := len(s.held)
		if !s.started.Load() && s.readErr == nil {
			ready -= startedPrefix(s.held)
		}
		if ready > 0 {
			n := copy(p, s.held[:ready])
			s.held = s.held[n:]
			return n, nil
		}
		if s.readErr != nil {
			return 0, s.readErr
		}
		if s.started.Load() {
			return s.ReadCloser.Read(p)
		}
		buf := make([]byte, 4096)
		n, err := s.ReadCloser.Read(buf)
		held, started := cutStarted(append(s.held, buf[:n]...))
		s.held = held
		s.started.Store(started)
		s.readErr = err
	}
}

// startedPrefix is how many bytes at the end of b may be the beginning of
// startedLine.
func startedPrefix(b []byte) int {
	for n := min(len(b), len(startedLine)-1); n > 0; n-- {
		if strings.HasPrefix(startedLine, string(b[len(b)-n:])) {
			return n
		}
	}
	return 0
}

func (s *announcedStream) Close() error {
	err := s.ReadCloser.Close()
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return err
	}
	if exit.ExitCode() == 255 && s.started.Load() {
		return &connectionLostError{host: s.host}
	}
	if exit.ExitCode() == failed255 {
		return errors.New("exit status 255") // as exec words the command's own
	}
	return err
}

// rawScript sets argv, to run in the remote repo directory. gh has no -R
// equivalent; it infers the repo from cwd, so we cd into RepoPath first.
// `cd --` stops flag parsing in case RepoPath starts with `-`.
func (r *SSHRunner) rawScript(argv []string) string {
	return "cd -- " + remoteDir(r.RepoPath) + " && set -- " + quoteAll(argv)
}

func (r *SSHRunner) RunRaw(ctx context.Context, argv []string) ([]byte, error) {
	if err := r.checkShell(ctx); err != nil {
		return nil, err
	}
	return r.local.Run(ctx, r.sshArgv(r.rawScript(argv)))
}

// writeFileScript is the remote half of WriteFile. It makes on the remote the
// checks LocalRunner's checkWriteTarget makes, with the POSIX tools there
// (writeFileCheck), and, from the file's resolved directory, points sh's own
// stdout at the file and runs cat, which copies stdin there. By then stdin is
// the whole content, on the remote (receiveScript), so this copy, a matter of
// milliseconds, no longer depends on the connection. The trap, there and here,
// is for a login manager that ends what a session leaves behind once it is over
// (KillUserProcesses). It writes into the file that is there, as local mode
// does, rather than putting a new one in its place: the file keeps its mode,
// owner, ACLs and hard links, and its directory needn't be writable. The file's
// paths are single-quoted: no ~/$VAR expansion, so a file literally named
// `$HOME` writes as-is under RepoPath (itself quoted by remoteDir, as every
// script's cd is). "./" keeps cd from searching CDPATH, and a name from
// reading as an option or operator.
//
// filepath.ToSlash: the handler passes validateRepoRelativePath output,
// which goes through filepath.Clean → OS-native separators. On a Windows
// host, `src/main.go` → `src\main.go`, and `exec > 'src\main.go'` on the
// POSIX remote writes a literal backslash-in-name file at repo root. Same
// pattern as open.go:127 for the remote-editor substitution path.
func (r *SSHRunner) writeFileScript(relPath, content string) string {
	dir, name := path.Split(filepath.ToSlash(relPath))
	return r.receiveScript(content) + "trap '' HUP TERM\nlightjj_repo=" + remoteDir(r.RepoPath) +
		" lightjj_dir=" + posixQuote("./"+dir) +
		" lightjj_file=" + posixQuote("./"+name) + "\n" +
		writeFileCheck +
		`exec >"$lightjj_file" && set -- cat`
}

// receiveScript has the remote take all of stdin before the rest of a script
// runs, and stop there if it doesn't get all of it. When a connection breaks,
// sshd closes the command's stdin, which reads as its ordinary end: cat would
// leave the part that had arrived as the whole file, and jj take it for the
// whole description. Only the length, sent ahead in the script, tells the two
// apart. (What did arrive is right: ssh authenticates every packet.)
//
// stdin waits in the repository's .jj, out of sight of jj and git, or in the
// temp directory where that can't be written; in a new file that is created for
// the user alone (mktemp: not in POSIX, but in GNU, BSD, macOS and busybox).
// The script reads it from there, as its stdin, and its name is gone before
// anything else runs, or is printed: once sshd knows that the connection is
// gone, a line printed ends sh (SIGPIPE). It is written twice: with room for
// both, a copy over the file it is meant for, on the same disk, doesn't run out
// of space halfway. A connection that goes silent leaves it there until sshd
// gives up.
//
// It must come before any cd: a relative RepoPath is relative to the remote
// home. Without stdin there is nothing to wait for.
func (r *SSHRunner) receiveScript(stdin string) string {
	if stdin == "" {
		return ""
	}
	const create = `$(mktemp "$lightjj_in/lightjj-in.XXXXXXXXXX")`
	return "trap '' HUP TERM\nlightjj_in=" + remoteDir(r.RepoPath) + "/.jj\n" +
		`[ -d "$lightjj_in" ] && [ -w "$lightjj_in" ] || lightjj_in=${TMPDIR:-/tmp}` + "\n" +
		"lightjj_1= lightjj_2= lightjj_n=\n" +
		"lightjj_1=" + create + " && lightjj_2=" + create + " &&\n" +
		`cat >"$lightjj_1" && cat "$lightjj_1" >"$lightjj_2" &&` + "\n" +
		`lightjj_n=$(wc -c <"$lightjj_1") && exec <"$lightjj_1"` + "\n" +
		`rm -f -- "$lightjj_1" "$lightjj_2"; trap - HUP TERM` + "\n" +
		`[ -n "$lightjj_n" ] || exit 1` + "\n" +
		fmt.Sprintf(`[ $lightjj_n -eq %d ] || { echo 'the content did not arrive whole' >&2; exit 1; }`, len(stdin)) + "\n"
}

// writeFileCheck refuses the write unless it lands in a working-copy file
// under the repository, as checkWriteTarget does in local mode:
//
//   - The file's directory is resolved (cd -P, pwd -P) and must lie inside
//     the resolved repository, or the write escapes it.
//   - No directory between the two, nor the file itself, may be its parent's
//     .git or .jj, compared by identity (test -ef: device and inode), as
//     local mode compares them. A file that doesn't exist yet is created
//     empty (set -C, which opens it O_EXCL) so the check sees the entry the
//     file system really made, and removed again if refused.
//   - The file may not be a symlink.
//
// The walk names each directory from the file's own, the shell's working
// directory by then (., ./.., ./../.., …), so the paths it looks at stay
// short however deep the repository lies. It fails closed: an entry it
// compares that it can't look at, a .git or .jj that is a symlink it can't
// follow, a comparison that errs, a repository path pwd -P won't print, or
// a remote whose test has no -ef (posh's builtin; the test utility on the
// PATH then stands in) refuses the write. It writes nothing to stdout,
// which the caller ignores, and its errors go to stderr, which becomes the
// error WriteFile returns. sh reads it in the C locale (see remoteCommand),
// so each ? in a pattern is one byte; "$(pwd -P && echo .)" then cutting the
// two bytes "\n." keeps a name's own trailing newlines. No pattern holds a
// quoted expansion that can be empty: bash 5.2 matches nothing with one
// (`case /a in ""/*)`), which would refuse every write in a repository at /.
const writeFileCheck = `lightjj_fail() { printf '%s\n' "$1" >&2; exit 1; }
lightjj_store() {
lightjj_why='cannot check where the file lands'
[ -e "$1" ] || return 0
for lightjj_s in .git .jj; do
lightjj_why="cannot check for $lightjj_s"
lightjj_p=${2%/}/$lightjj_s
if [ -e "$lightjj_p" ]; then
lightjj_same "$1" "$lightjj_p"
case $? in
0) lightjj_why="cannot write to a repository's $lightjj_s"; return 0 ;;
1) ;;
*) return 0 ;;
esac
elif [ -L "$lightjj_p" ]; then
return 0
fi
done
return 1
}
cd -P -- "$lightjj_repo" 2>/dev/null && lightjj_root=$(pwd -P && echo .) || lightjj_fail 'cannot resolve repository path'
cd -P -- "$lightjj_dir" 2>/dev/null && lightjj_parent=$(pwd -P && echo .) || lightjj_fail 'parent directory does not exist'
lightjj_root=${lightjj_root%??} lightjj_parent=${lightjj_parent%??}
case $lightjj_root in
/*) ;;
*) lightjj_fail 'cannot resolve repository path' ;;
esac
lightjj_pre=${lightjj_root%/}/
case $lightjj_parent in
"$lightjj_root") lightjj_rel= ;;
"$lightjj_pre"*) lightjj_rel=/${lightjj_parent#"$lightjj_pre"} ;;
*) lightjj_fail 'path escapes repository' ;;
esac
if test . -ef . 2>/dev/null; then
lightjj_same() { test "$1" -ef "$2"; }
elif env test . -ef . 2>/dev/null; then
lightjj_same() { env test "$1" -ef "$2"; }
else
lightjj_fail 'cannot compare file identities'
fi
lightjj_d=.
while [ -n "$lightjj_rel" ]; do
if lightjj_store "$lightjj_d" "$lightjj_d/.."; then lightjj_fail "$lightjj_why"; fi
lightjj_d=$lightjj_d/..
lightjj_rel=${lightjj_rel%/*}
done
[ ! -L "$lightjj_file" ] || lightjj_fail 'cannot write to symlink'
lightjj_new=
if [ ! -e "$lightjj_file" ]; then
(set -C; : >"$lightjj_file") && lightjj_new=1
[ -e "$lightjj_file" ] || exit 1
fi
if lightjj_store "$lightjj_file" .; then
[ -z "$lightjj_new" ] || rm -f -- "$lightjj_file" || lightjj_why="$lightjj_why; the empty file it created is still there"
lightjj_fail "$lightjj_why"
fi
`

// WriteFile pipes content to the remote host, which writes it to <relPath> once
// all of it is there (receiveScript) and it has checked where the write really
// lands (writeFileCheck, the same rules as LocalRunner's). A connection that
// breaks meanwhile leaves the file as it was, or holding all of content, and
// nobody here knows which (ConnectionLost). relPath MUST be pre-validated
// (lexical: no `..`/`.jj`/abs/null).
func (r *SSHRunner) WriteFile(ctx context.Context, relPath string, content []byte) error {
	if err := r.checkShell(ctx); err != nil {
		return err
	}
	_, _, err := r.runAnnounced(ctx, r.writeFileScript(relPath, string(content)), string(content))
	const outcome = "the file is either unchanged or saved whole"
	var lost *connectionLostError
	var exit *exitError
	switch {
	case errors.As(err, &lost):
		lost.outcome = outcome
	case errors.As(err, &exit) && exit.code == 255:
		// Nothing in the script exits with 255, so this is ssh, before it had
		// startedLine: the connection never opened, or broke within a round
		// trip of it, when a small file is already on its way. No code then,
		// as for every other command.
		return fmt.Errorf("SSH connection to %s failed (%s) — %s", r.Host, exit.output, outcome)
	}
	return err
}

// ResolveWorkspaceRoot returns the jj workspace root for an arbitrary path on
// the remote host (NOT r.RepoPath — used for tab-open validation where path
// is user input), which may be a directory inside the workspace: jj is run
// from it, as local mode does (`cmd.Dir = dir`), so jj searches upward for
// .jj. (With -R jj doesn't: it refuses a subdirectory, "There is no jj repo".)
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
// doesn't. The probe runs inside the script, so it gets the C locale if the
// user's LC_ALL is set (see remoteCommand); it prints nothing, and only its
// exit status is used. A relative path is relative to the remote home
// (remoteDir).
func resolveRootScript(path string) string {
	return "cd -- " + remoteDir(path) + ` && jj log -r @ --no-graph --ignore-working-copy --color never -T '""' && set -- jj workspace root`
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
// that has sh read script, which leaves a command's argv in "$@", and then
// run that argv.
//
//	sh -c 'lightjj_lc=${LC_ALL-} lightjj_lc_set=${LC_ALL+1}; LC_ALL=C;
//	  eval "$(printf "<script>")" || exit;
//	  [ -z "$lightjj_lc_set" ] || LC_ALL=$lightjj_lc exec "$@"; exec "$@"'
//
// (one line, in fact). Every byte of script outside [A-Za-z0-9 ,./:=@_+-] is
// written as a three-digit octal escape, which printf turns back into that
// byte. So the login shell sees only printable ASCII: letters, digits, those
// few marks, the trampoline's own ' " $ ( ) { } [ ] | ; and backslashes each
// followed by an octal digit — no quote, newline, `!`, `%` or doubled
// backslash inside the single quotes. Each shell family reads that literally:
// POSIX shells; fish, whose only escapes inside '…' are \\ and \'; nushell,
// whose '…' is a raw string; and csh/tcsh, which a `!` or a newline would
// break. sh then reads the decoded script in its own quoting, the one the
// script is written in, and stdin passes through untouched to the command,
// which reads it.
//
// sh reads the script in the C locale, byte by byte. In a multibyte locale
// bash and ksh93 lex characters, not bytes, and in GB18030, GBK, Big5,
// Shift_JIS or EUC-TW a byte above 0x80 can take the quote or other special
// character after it into one character, which changes or merges arguments. The command
// still gets the user's own locale: if LC_ALL was set, the assignment on exec,
// which applies after "$@" is expanded, puts its value back; if it wasn't, the
// C value was never exported. (One exception: ksh93 as sh refuses to assign an
// LC_ALL naming a locale the remote doesn't have, so the command gets C, which
// is what libc makes of the missing locale anyway.)
// `|| exit` keeps a failed script (a cd that fails) from exec'ing an empty
// "$@", which would succeed.
//
// A digit right after an escape is escaped too, so no printf can take it as a
// fourth digit. NUL is left as is: exec refuses such an argument, as it does
// for LocalRunner, rather than sending something else.
func remoteCommand(script string) string {
	var b strings.Builder
	b.WriteString(trampolineStart)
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
	b.WriteString(trampolineEnd)
	return b.String()
}

const (
	trampolineStart = `sh -c 'lightjj_lc=${LC_ALL-} lightjj_lc_set=${LC_ALL+1}; LC_ALL=C; eval "$(printf "`
	trampolineEnd   = `")" || exit; [ -z "$lightjj_lc_set" ] || LC_ALL=$lightjj_lc exec "$@"; exec "$@"'`
)

// plainByte reports whether remoteCommand writes c as itself.
func plainByte(c byte) bool {
	switch {
	case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		return true
	}
	return strings.IndexByte(" ,./:=@_+-", c) >= 0
}

// ErrLoginShell means the remote's shells did not deliver lightjj's test
// command unchanged, so lightjj runs nothing there.
var ErrLoginShell = errors.New("the remote shell changed lightjj's test command")

// ErrRemoteRefused means the remote ran lightjj's test command and it failed:
// ssh exited with a status of the remote's, not its own 255 for a connection
// that failed. Something there won't run the trampoline (no sh or printf on
// the PATH, an account or key limited to jj, a login shell that can't take
// the command), so every command would fail the same way.
var ErrRemoteRefused = errors.New("the remote refused lightjj's test command")

// probeWords are the test command's arguments. The first is every byte but
// NUL, the backquote first. A login shell that decoded the escapes itself, as
// xonsh does, would put that word's raw quotes, parentheses and backquotes
// inside the trampoline's "$(printf "…")", and sh can't parse the result (dash,
// bash, zsh, ksh93, mksh and busybox all stop at a syntax error), so not even
// the probe runs anything there. The rest, on a line of their own, put what
// real arguments hold next to each other: an escaped digit after an escape,
// valid UTF-8 before a digit, and a byte above 0x80 (or EUC-TW's 0x8E 0xA2)
// before a digit, a quote, a backslash, another character sh treats specially
// or the word's closing quote. An sh that read the script in a legacy CJK locale despite the
// trampoline's LC_ALL=C, as bash and ksh93 do without it, would change some of
// those.
var probeWords = func() []string {
	all := []byte{'`'}
	for c := 1; c < 256; c++ {
		if c != '`' {
			all = append(all, byte(c))
		}
	}
	words := []string{string(all), "'1", "1'", "日2", "ü'2"}
	for _, lead := range []string{"\x81", "\x8e\xa2", "\xa5", "\xe6\x97", "\xfe"} {
		words = append(words, lead) // the word's closing quote after it
		for _, c := range "09'\\\"$`*?&()|;<>[]{}~#!^= \t\n" {
			words = append(words, lead+string(c))
		}
	}
	return words
}()

// probeScript prints each probe word in brackets, through "$@" and exec the
// way commands get their arguments; probeWant is the output it must produce.
var (
	probeScript = "set -- printf '[%s]' " + posixQuote(probeWords[0]) + " \\\n" + quoteAll(probeWords[1:])
	probeWant   = "[" + strings.Join(probeWords, "][") + "]"
)

// refusal reports whether err is the remote's answer to the check: an exit
// status the remote's command gave, not ssh's own 255 for a connection that
// failed, not a signal's -1, and not a context that ran out, which Unix
// reports as -1 but Windows as exit code 1 (TerminateProcess).
func refusal(ctx context.Context, err error) (*exitError, bool) {
	var exit *exitError
	if errors.As(err, &exit) && exit.code >= 0 && exit.code != 255 && ctx.Err() == nil {
		return exit, true
	}
	return nil, false
}

// checkShell runs probeScript through the trampoline once per host (see
// ForRepo) and requires probeWant back. Contains, not equality: an rc file
// that prints a banner on every ssh command doesn't change what the command
// receives. Only success is remembered — a failed connection, a refusal or a
// changed result is checked again next call. Concurrent first calls may each
// probe; that is harmless. Every call reads the user's ssh options first
// (resolveOpts), which every later ssh call of the host's runners uses.
func (r *SSHRunner) checkShell(ctx context.Context) error {
	r.resolveOpts(ctx)
	if r.shellOK.Load() {
		return nil
	}
	out, err := r.local.Run(ctx, r.sshArgv(probeScript))
	if exit, ok := refusal(ctx, err); ok {
		output := exit.output
		if output == "" {
			output = "no output"
		}
		return fmt.Errorf("ssh %s: %w (exit code %d: %s), so lightjj won't run commands there. It needs a login shell that hands its command to sh as written (sh, bash, zsh, ksh, fish, nushell, tcsh and csh do), sh and printf on the remote PATH, and an account allowed to run them: one limited to running jj alone (rbash, or a ForceCommand or command= key) can't", r.Host, ErrRemoteRefused, exit.code, output)
	}
	if err != nil {
		return fmt.Errorf("ssh %s: lightjj runs nothing until it has checked that the remote shell passes its commands on unchanged, and that check failed: %w", r.Host, err)
	}
	if !bytes.Contains(out, []byte(probeWant)) {
		return fmt.Errorf("ssh %s: %w, so lightjj won't run commands there. It needs a login shell that passes a single-quoted word to sh as written (sh, bash, zsh, ksh, fish, nushell, tcsh and csh do; change it with chsh), and an sh on the PATH that reads its script byte for byte (dash, bash, zsh, ksh, mksh, posh and busybox do)", r.Host, ErrLoginShell)
	}
	r.shellOK.Store(true)
	return nil
}
