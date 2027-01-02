//go:build integration && !windows

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chronologos/lightjj/internal/runner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cutSSH stands in for ssh and a remote whose connection the test can cut, in
// the directory it is written to. The remote's side runs in a session of its
// own and runs on when the connection breaks. As the real one does, ssh exits
// with 255 then, and also when a signal ended the command, for which sshd sends
// no status, and when it can't connect. Each command has a directory call.*,
// which holds the file "ended" once the remote's side has ended.
//   - cut: the connection breaks while the command runs; holds what ssh says,
//     which is nothing when the server stopped answering.
//   - refuse: no connection opens.
const cutSSH = `#!/bin/sh
[ "$1" != -G ] || exit 0
cd "${0%/*}" || exit
if [ -e refuse ]; then echo 'ssh: connect to host host port 22: Connection refused' >&2; exit 255; fi
if [ $# != 0 ]; then
	# Without arguments from here on: the script that ends an alias would take this
	# for one of the alias's processes, which in life are on another machine.
	for last; do :; done
	CALL=$(mktemp -d ./call.XXXXXX)
	printf %s "$last" > "$CALL/command"
	export CALL
	exec "./${0##*/}"
fi
mkfifo "$CALL/out"
exec 3<&0
perl -MPOSIX -e '
	open F, "<", "$ENV{CALL}/command"; local $/; $command = <F>;
	$pid = fork; if (!$pid) { POSIX::setsid(); exec "sh", "-c", $command }
	waitpid $pid, 0; $s = $?; open E, ">", "$ENV{CALL}/ended";
	exit($s & 127 ? 255 : $s >> 8)' <&3 >"$CALL/out" 2>&1 &
remote=$!
cat "$CALL/out" &
relay=$!
while kill -0 $relay 2>/dev/null; do
	if [ -e cut ]; then
		cat "$CALL/out" >/dev/null 2>&1 & # sshd reads on until it knows
		kill $relay
		cat cut >&2
		exit 255
	fi
	sleep 0.02
done
wait $remote
`

// waitingJJ is a jj that is the real one ($REAL), but that waits before it runs a
// command of the kind the file "hold" names, until the file "go" is there.
const waitingJJ = `#!/bin/sh
dir=${0%/*}
if [ -s "$dir/hold" ]; then
	case " $* " in *" $(cat "$dir/hold") "*)
		: > "$dir/started"
		until [ -e "$dir/go" ]; do sleep 0.02; done ;;
	esac
fi
exec "$REAL" "$@"
`

// cuttableRemote is a server in SSH mode on a test repo, through cutSSH and
// waitingJJ, and the directory that holds their files. The test's directories
// go only once every command on the remote has ended: jj writes to the repo
// until then, also after what the command changes can be seen.
func cuttableRemote(t *testing.T, aliases map[string]string) (srv *Server, jjExec func(...string) string, repo, dir string) {
	t.Helper()
	r, jjExec := aliasRepo(t, aliases)
	jjBin, err := exec.LookPath("jj")
	require.NoError(t, err)
	dir = t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ssh"), []byte(cutSSH), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "jj"), []byte(waitingJJ), 0o755))
	t.Setenv("REAL", jjBin)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Cleanup(func() { remoteEnded(t, dir) })
	srv = NewServer(runner.NewSSHRunner("host", r.RepoDir), "")
	require.Equal(t, http.StatusOK, apiGet(t, srv, "/api/log").Code)
	return srv, jjExec, r.RepoDir, dir
}

// remoteEnded waits until every command that cutSSH ran in dir has ended.
func remoteEnded(t *testing.T, dir string) {
	t.Helper()
	assert.Eventually(t, func() bool {
		calls, _ := filepath.Glob(filepath.Join(dir, "call.*"))
		ended, _ := filepath.Glob(filepath.Join(dir, "call.*", "ended"))
		return len(ended) == len(calls)
	}, 20*time.Second, 10*time.Millisecond, "a command on the remote didn't end")
}

// answerOf is a response's JSON: a stream's last line, or all of it.
func answerOf(t *testing.T, w *httptest.ResponseRecorder) (frame map[string]any) {
	t.Helper()
	out := strings.TrimSpace(w.Body.String())
	require.NoError(t, json.Unmarshal([]byte(out[strings.LastIndexByte(out, '\n')+1:]), &frame), out)
	return frame
}

const outcomeUnknown = "SSH connection to host lost — the operation may still be running or have completed (check the log)"

// A connection that breaks while a command runs isn't reported as the command's
// failure: it runs on, on the remote, and completes here once the answer is out.
// One that never opened makes no such claim.
func TestIntegration_ConnectionLost(t *testing.T) {
	const saysNothing, saysClosed = "", "Connection to host closed by remote host.\r\n"
	for _, tt := range []struct {
		name, path string
		body       any
		hold       string // the word in jj's arguments that tells the command
		ssh        string // what ssh says when the connection breaks
		completed  func(jjExec func(...string) string, origin string) bool
	}{
		{"alias", "/api/alias", map[string]string{"name": "mark"}, "mark", saysNothing,
			func(jjExec func(...string) string, _ string) bool {
				return strings.Contains(jjExec("bookmark", "list"), "marked")
			}},
		{"push", "/api/git/push", map[string][]string{"flags": {"--bookmark", "main"}}, "push", saysNothing,
			func(_ func(...string) string, origin string) bool {
				return exec.Command("git", "-C", origin, "rev-parse", "--verify", "-q", "refs/heads/main").Run() == nil
			}},
		// Its dry run and the tracking are over by then (streamBookmarkPush).
		{"push all", "/api/git/push", map[string][]string{"flags": {"--all"}}, "--bookmark", saysNothing,
			func(_ func(...string) string, origin string) bool {
				return exec.Command("git", "-C", origin, "rev-parse", "--verify", "-q", "refs/heads/main").Run() == nil
			}},
		{"fetch", "/api/git/fetch", map[string][]string{"flags": {}}, "fetch", saysClosed,
			func(jjExec func(...string) string, _ string) bool {
				return strings.Contains(jjExec("bookmark", "list", "--all"), "theirs")
			}},
		{"describe", "/api/describe", map[string]string{"revision": "@", "description": "- said anyway"}, "describe", saysNothing,
			func(jjExec func(...string) string, _ string) bool {
				return strings.Contains(jjExec("log", "-r", "@", "--ignore-working-copy"), "- said anyway")
			}},
		{"new", "/api/new", map[string][]string{"revisions": {"main"}}, "new", saysClosed,
			func(jjExec func(...string) string, _ string) bool {
				out := jjExec("log", "--no-graph", "-r", "children(main)", "--ignore-working-copy", "-T", `"child "`)
				return strings.Count(out, "child") > 1
			}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv, jjExec, repo, dir := cuttableRemote(t, map[string]string{"mark": `["bookmark", "create", "marked", "-r", "main"]`})
			file := func(name, content string) {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
			}
			origin := filepath.Join(t.TempDir(), "origin.git")
			git := func(args ...string) {
				out, err := exec.Command("git", args...).CombinedOutput()
				require.NoError(t, err, "git %v: %s", args, out)
			}
			git("init", "-q", "--bare", origin)
			writeFile(t, repo, "f", "one\n")
			jjExec("commit", "-m", "one")
			writeFile(t, repo, "f", "two\n") // @ has content, so new leaves it there
			jjExec("bookmark", "create", "main", "-r", "@-")
			jjExec("git", "remote", "add", "origin", origin)
			// Fetched at the origin: with a push from the repo, git 2.56 would record
			// origin's branch in the repo right away.
			git("-C", origin, "fetch", "-q", repo, "main:refs/heads/theirs")

			file("refuse", "")
			frame := answerOf(t, apiPost(t, srv, tt.path, tt.body))
			if tt.name != "alias" { // whose name couldn't be looked up
				assert.Contains(t, frame["error"], "Connection refused")
			}
			assert.NotContains(t, frame["error"], "may still be running")
			assert.NotContains(t, frame, "code")
			require.NoError(t, os.Remove(filepath.Join(dir, "refuse")))

			file("hold", tt.hold)
			answer := make(chan *httptest.ResponseRecorder, 1)
			go func() { answer <- apiPost(t, srv, tt.path, tt.body) }()
			require.Eventually(t, func() bool { _, err := os.Stat(filepath.Join(dir, "started")); return err == nil },
				20*time.Second, 10*time.Millisecond, "jj didn't start")
			t.Cleanup(func() { file("go", "") })
			file("cut.new", tt.ssh)
			require.NoError(t, os.Rename(filepath.Join(dir, "cut.new"), filepath.Join(dir, "cut")))
			var w *httptest.ResponseRecorder
			select {
			case w = <-answer:
			case <-time.After(20 * time.Second):
				t.Fatal("no answer once the connection was gone")
			}
			frame = answerOf(t, w)
			assert.Equal(t, "connection_lost", frame["code"], "%v", frame)
			msg, _ := frame["error"].(string)
			assert.True(t, strings.HasSuffix(msg, outcomeUnknown), "%q", msg)

			// jj itself, not the held one.
			require.NoError(t, os.Remove(filepath.Join(dir, "hold")))
			assert.False(t, tt.completed(jjExec, origin), "it completed before the connection was cut: this shows nothing")
			file("go", "")
			remoteEnded(t, dir)
			assert.True(t, tt.completed(jjExec, origin), "the command went on without the connection")
		})
	}
}

// The connection breaks during a push of a bookmark that lightjj had to track
// first: the push may get through, so the tracking stays, and the answer says so.
func TestIntegration_ConnectionLost_PushTracked(t *testing.T) {
	srv, jjExec, repo, dir := cuttableRemote(t, nil)
	writeFile(t, repo, "f", "one\n")
	jjExec("commit", "-m", "one")
	jjExec("bookmark", "create", "main", "-r", "@-")
	for _, remote := range []string{"origin", "up"} {
		bare := filepath.Join(t.TempDir(), remote+".git")
		out, err := exec.Command("git", "init", "-q", "--bare", bare).CombinedOutput()
		require.NoError(t, err, string(out))
		jjExec("git", "remote", "add", remote, bare)
	}
	jjExec("bookmark", "track", "main", "--remote", "up")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "hold"), []byte("--bookmark"), 0o644))
	t.Cleanup(func() { _ = os.WriteFile(filepath.Join(dir, "go"), nil, 0o644) })
	go func() {
		for range 1000 {
			if _, err := os.Stat(filepath.Join(dir, "started")); err == nil {
				_ = os.WriteFile(filepath.Join(dir, "cut"), nil, 0o644)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	frame := answerOf(t, apiPost(t, srv, "/api/git/push", map[string][]string{"flags": {"--all", "--remote", "origin"}}))
	assert.Equal(t, "connection_lost", frame["code"], "%v", frame)
	assert.Contains(t, frame["error"], outcomeUnknown+". main may now be marked as tracked on origin: unless it is there, p or Push tracked would publish it. To stop that: jj bookmark untrack NAME --remote origin")
}

// A command that fails by itself keeps its own words, also with the status that
// ssh has for a lost connection: jj's for an internal error, and an alias's
// program's.
func TestIntegration_ConnectionKept(t *testing.T) {
	srv, _, _, _ := cuttableRemote(t, map[string]string{
		"own1":   `["log", "-r", "nowhere"]`,
		"own255": `["util", "exec", "--", "sh", "-c", "echo out of luck; exit 255"]`,
		"silent": `["util", "exec", "--", "sh", "-c", "exit 255"]`,
		"killed": `["util", "exec", "--", "sh", "-c", "echo $$; kill -9 $PPID; sleep 0.1"]`,
	})
	run := func(name string) map[string]any {
		return answerOf(t, apiPost(t, srv, "/api/alias", map[string]string{"name": name}))
	}
	assert.Equal(t, "out of luck", run("own255")["error"])
	assert.Equal(t, "exit status 255", run("silent")["error"])
	for _, name := range []string{"own255", "silent", "killed"} {
		frame := run(name)
		assert.NotContains(t, frame, "code", name)
		assert.NotContains(t, frame["error"], "connection", name)
	}
	frame := run("own1")
	assert.NotContains(t, frame, "code")
	assert.Contains(t, frame["error"], "nowhere")
}

// An alias that is cancelled ends by a signal, which ssh reports as it does a
// lost connection. It was cancelled all the same.
func TestIntegration_ConnectionKept_Cancel(t *testing.T) {
	srv, _, _, _ := cuttableRemote(t, map[string]string{"wait": waitAlias})
	hs := httptest.NewServer(srv.Mux)
	t.Cleanup(hs.Close)
	run, child, frames := startWaitingAlias(t, t.Context(), hs.URL)
	require.Equal(t, http.StatusOK, apiPost(t, srv, "/api/alias/cancel", map[string]string{"run": run}).Code)
	assert.False(t, alive(child))
	var done map[string]any
	for frames.Scan() {
		require.NoError(t, json.Unmarshal(frames.Bytes(), &done))
	}
	assert.Equal(t, "alias_cancelled", done["code"])
	assert.NotContains(t, done["error"], "connection")
}

// inputCutSSH stands in for ssh and a remote in the directory it is written to.
// While the file "cut" is there, the connection breaks once the command has had
// that many bytes of its input: sshd closes the command's stdin then, and ssh
// exits with 255.
const inputCutSSH = `#!/bin/sh
[ "$1" != -G ] || exit 0
for last; do :; done
cut=${0%/*}/cut
[ -e "$cut" ] || exec sh -c "$last"
head -c "$(cat "$cut")" | sh -c "$last"
exit 255
`

// A connection that breaks while a file or a description is on its way leaves the
// old one, whole, and sending it again saves it.
func TestIntegration_ConnectionLost_InputCut(t *testing.T) {
	r, jjExec := aliasRepo(t, nil)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ssh"), []byte(inputCutSSH), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	srv := NewServer(runner.NewSSHRunner("host", r.RepoDir), "")
	require.Equal(t, http.StatusOK, apiGet(t, srv, "/api/log").Code)

	cut := filepath.Join(dir, "cut")
	oldText, newText := strings.Repeat("old\n", 50000), strings.Repeat("new\n", 50000)
	writeFile(t, r.RepoDir, "f", oldText)
	jjExec("describe", "-m", "the old description")
	describe := map[string]string{"revision": "@", "description": newText[:4000]}
	save := map[string]string{"path": "f", "content": newText}
	description := func() string {
		return jjExec("log", "--no-graph", "-r", "@", "-T", "description")
	}

	require.NoError(t, os.WriteFile(cut, []byte("3000"), 0o644))
	frame := answerOf(t, apiPost(t, srv, "/api/file-write", save))
	assert.Equal(t, "connection_lost", frame["code"], "%v", frame)
	assert.Equal(t, "failed to write f: SSH connection to host lost — the file is either unchanged or saved whole", frame["error"])
	frame = answerOf(t, apiPost(t, srv, "/api/describe", describe))
	assert.Equal(t, "connection_lost", frame["code"], "%v", frame)
	got, err := os.ReadFile(filepath.Join(r.RepoDir, "f"))
	require.NoError(t, err)
	assert.True(t, oldText == string(got), "the file has %d bytes, not the %d of its old text", len(got), len(oldText))
	assert.Equal(t, "the old description", strings.TrimSpace(description()))
	left, err := filepath.Glob(filepath.Join(r.RepoDir, ".jj", "lightjj-*"))
	require.NoError(t, err)
	assert.Empty(t, left)

	require.NoError(t, os.Remove(cut))
	require.Equal(t, http.StatusOK, apiPost(t, srv, "/api/file-write", save).Code)
	require.Equal(t, http.StatusOK, apiPost(t, srv, "/api/describe", describe).Code)
	got, err = os.ReadFile(filepath.Join(r.RepoDir, "f"))
	require.NoError(t, err)
	assert.True(t, newText == string(got))
	assert.Equal(t, strings.TrimSpace(newText[:4000]), strings.TrimSpace(description()))
}
