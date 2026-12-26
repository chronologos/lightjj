//go:build integration && unix

package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests run the lightjj binary, since what they test is the process
// exiting: main's shutdown on a signal and on --auto-shutdown. Unix only
// (signals).

var lightjjBin struct {
	once sync.Once
	path string
	err  error
}

// lightjjBinary builds cmd/lightjj once per test run.
func lightjjBinary(t *testing.T) string {
	t.Helper()
	lightjjBin.once.Do(func() {
		dir, err := os.MkdirTemp("", "lightjj-bin-")
		if err != nil {
			lightjjBin.err = err
			return
		}
		lightjjBin.path = filepath.Join(dir, "lightjj")
		out, err := exec.Command("go", "build", "-o", lightjjBin.path, "github.com/chronologos/lightjj/cmd/lightjj").CombinedOutput()
		if err != nil {
			lightjjBin.err = errors.New(err.Error() + ": " + string(out))
		}
	})
	require.NoError(t, lightjjBin.err)
	return lightjjBin.path
}

// lockedBuffer is a bytes.Buffer the process writes to while the test reads.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

type lightjjProc struct {
	url    string
	cmd    *exec.Cmd
	out    *lockedBuffer
	exited chan struct{} // closed when the process has exited; then err is its Wait result
	err    error
}

// startLightjj runs lightjj on repo with its own home, config, state and
// session dirs, and waits for it to listen. env is added to the environment.
func startLightjj(t *testing.T, repo string, env []string, args ...string) *lightjjProc {
	t.Helper()
	return startLightjjIn(t, repo, nil, env, args...)
}

// startLightjjIn is startLightjj with attr for the process: a group of its own, say.
func startLightjjIn(t *testing.T, repo string, attr *syscall.SysProcAttr, env []string, args ...string) *lightjjProc {
	t.Helper()
	home := t.TempDir()
	p := &lightjjProc{out: &lockedBuffer{}, exited: make(chan struct{})}
	p.cmd = exec.Command(lightjjBinary(t), append([]string{"-R", repo, "--addr", "127.0.0.1:0", "--no-browser", "--snapshot-interval", "0"}, args...)...)
	p.cmd.Env = append(os.Environ(), "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, "config"),
		"XDG_STATE_HOME="+filepath.Join(home, "state"), "XDG_RUNTIME_DIR="+filepath.Join(home, "run"))
	p.cmd.Env = append(p.cmd.Env, env...)
	p.cmd.Stdout, p.cmd.Stderr = p.out, p.out
	p.cmd.SysProcAttr = attr
	require.NoError(t, p.cmd.Start())
	go func() { p.err = p.cmd.Wait(); close(p.exited) }()
	t.Cleanup(func() {
		_ = p.cmd.Process.Kill()
		<-p.exited
	})
	listening := regexp.MustCompile(`listening on (http://\S+)`)
	require.Eventually(t, func() bool {
		m := listening.FindStringSubmatch(p.out.String())
		if m != nil {
			p.url = m[1]
		}
		return m != nil
	}, 30*time.Second, 10*time.Millisecond, "lightjj never listened: %s", p.out.String())
	return p
}

func (p *lightjjProc) running() bool {
	select {
	case <-p.exited:
		return false
	default:
		return true
	}
}

// waitExit waits for the process to exit and returns its exit code.
func (p *lightjjProc) waitExit(t *testing.T, within time.Duration) int {
	t.Helper()
	select {
	case <-p.exited:
	case <-time.After(within):
		t.Fatalf("lightjj didn't exit within %v: %s", within, p.out.String())
	}
	var exit *exec.ExitError
	if errors.As(p.err, &exit) {
		return exit.ExitCode()
	}
	require.NoError(t, p.err)
	return 0
}

// heldPushRepo makes a repo with one described change and a bare remote
// "origin" whose pre-receive hook holds a push until release is called.
func heldPushRepo(t *testing.T) (repo, changeId, commitId string, jjExec func(args ...string) string, release func()) {
	t.Helper()
	r, jjExec := jjTestRepo(t)
	remote := t.TempDir()
	out, err := exec.Command("git", "init", "-q", "--bare", remote).CombinedOutput()
	require.NoError(t, err, string(out))
	gone := filepath.Join(t.TempDir(), "release")
	hook := "#!/bin/sh\ni=0\nwhile [ ! -e '" + gone + "' ] && [ $i -lt 600 ]; do sleep 0.1; i=$((i+1)); done\n"
	require.NoError(t, os.WriteFile(filepath.Join(remote, "hooks", "pre-receive"), []byte(hook), 0o755))
	jjExec("git", "remote", "add", "origin", remote)
	writeFile(t, r.RepoDir, "a.txt", "a\n")
	jjExec("describe", "-m", "c")
	ids := strings.Fields(jjExec("log", "--no-graph", "--ignore-working-copy", "-r", "@", "-T", `change_id ++ " " ++ commit_id`))
	require.Len(t, ids, 2)
	var once sync.Once
	release = func() { once.Do(func() { require.NoError(t, os.WriteFile(gone, nil, 0o644)) }) }
	t.Cleanup(release) // never leave a hook waiting
	return r.RepoDir, ids[0], ids[1], jjExec, release
}

// startPush starts a push of change through p's tab 0 and returns its stream,
// once jj's first line (before git's push, which the hook holds) has come.
func startPush(t *testing.T, p *lightjjProc, change string) *bufio.Reader {
	t.Helper()
	body, err := json.Marshal(gitFlagsRequest{Flags: []string{"--change", change, "--remote", "origin"}})
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodPost, p.url+"/tab/0/api/git/push", bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { resp.Body.Close() })
	require.Equal(t, http.StatusOK, resp.StatusCode)
	stream := bufio.NewReader(resp.Body)
	first, err := stream.ReadString('\n')
	require.NoError(t, err, first)
	require.Contains(t, first, `"line"`)
	return stream
}

// lastFrame reads the stream to its clean end (a cut connection fails, as it
// makes `lightjj api` report the outcome unknown) and returns its last frame.
func lastFrame(t *testing.T, stream *bufio.Reader) map[string]any {
	t.Helper()
	var last string
	for {
		line, err := stream.ReadString('\n')
		if strings.TrimSpace(line) != "" {
			last = line
		}
		if err != nil {
			require.ErrorIs(t, err, io.EOF, "the stream ended cleanly")
			break
		}
	}
	var frame map[string]any
	require.NoError(t, json.Unmarshal([]byte(last), &frame), "last frame: %q", last)
	return frame
}

// pushedTo is the commit jj has recorded for the push bookmark on origin, ""
// until it has. The bookmark is named for the change's short id.
func pushedTo(jjExec func(args ...string) string) string {
	return strings.TrimSpace(jjExec("log", "--no-graph", "--ignore-working-copy",
		"-r", `remote_bookmarks(glob:"push-*", exact:"origin")`, "-T", "commit_id"))
}

// SIGTERM (a service manager stopping lightjj, `kill`) while a push runs:
// lightjj waits for the push, refusing new writes meanwhile, and the page gets
// jj's answer; then it exits 0. It used to exit at once: jj ran on orphaned,
// and the page's stream was cut with no answer.
func TestIntegrationShutdown_SignalWaitsForPush(t *testing.T) {
	t.Parallel()
	repo, change, commit, jjExec, release := heldPushRepo(t)
	p := startLightjj(t, repo, nil)
	stream := startPush(t, p, change)

	require.NoError(t, p.cmd.Process.Signal(syscall.SIGTERM))
	require.Eventually(t, func() bool { return strings.Contains(p.out.String(), "waiting up to") || !p.running() },
		30*time.Second, 10*time.Millisecond)
	require.True(t, p.running(), "lightjj exited under a running push: %s", p.out.String())
	assert.Contains(t, p.out.String(), "POST /tab/0/api/git/push")

	// A write that comes now is refused; it didn't run.
	resp, err := http.Post(p.url+"/tab/0/api/undo", "application/json", strings.NewReader(`{}`))
	require.NoError(t, err)
	var refusal map[string]string
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&refusal))
	resp.Body.Close()
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	assert.Equal(t, ErrCodeShuttingDown, refusal["code"])

	release()
	frame := lastFrame(t, stream)
	assert.Equal(t, true, frame["done"], "the page got the push's answer: %v", frame)
	assert.Nil(t, frame["error"], "%v", frame)
	assert.Equal(t, 0, p.waitExit(t, 60*time.Second), p.out.String())
	assert.Equal(t, commit, pushedTo(jjExec), "jj recorded the push")
	assert.Contains(t, jjExec("op", "log", "--no-graph", "--ignore-working-copy", "-n", "1", "-T", "description"), "push")
}

// A second signal while lightjj waits exits at once (code 1), for whoever
// doesn't want to wait. jj isn't killed: it runs on, orphaned, as it did on
// every exit before.
func TestIntegrationShutdown_SecondSignalExitsNow(t *testing.T) {
	t.Parallel()
	repo, change, commit, jjExec, release := heldPushRepo(t)
	p := startLightjj(t, repo, nil)
	startPush(t, p, change)

	require.NoError(t, p.cmd.Process.Signal(syscall.SIGTERM))
	require.Eventually(t, func() bool { return strings.Contains(p.out.String(), "waiting up to") || !p.running() },
		30*time.Second, 10*time.Millisecond)
	require.True(t, p.running(), "lightjj exited under a running push: %s", p.out.String())
	require.NoError(t, p.cmd.Process.Signal(syscall.SIGTERM))
	assert.Equal(t, 1, p.waitExit(t, 30*time.Second), p.out.String())
	assert.Contains(t, p.out.String(), "second signal")

	release()
	assert.Eventually(t, func() bool { return pushedTo(jjExec) == commit }, 60*time.Second, 50*time.Millisecond,
		"the orphaned jj finished the push and recorded it")
}

// Neither Ctrl-C at lightjj's terminal nor closing it reaches an alias, which has
// a session of its own: so lightjj ends it before it exits. The first Ctrl-C waits.
func TestIntegrationShutdown_EndsAliases(t *testing.T) {
	for _, tt := range []struct {
		name string
		sigs []syscall.Signal
	}{
		{"second Ctrl-C", []syscall.Signal{syscall.SIGINT, syscall.SIGINT}},
		{"terminal closed", []syscall.Signal{syscall.SIGHUP}},
		{"terminal closed while it waits", []syscall.Signal{syscall.SIGINT, syscall.SIGHUP}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if slices.Contains(tt.sigs, syscall.SIGHUP) && signal.Ignored(syscall.SIGHUP) {
				t.Skip("under nohup, which lightjj respects")
			}
			r, _ := aliasRepo(t, map[string]string{"wait": waitAlias})
			p := startLightjj(t, r.RepoDir, nil)
			_, child, _ := startWaitingAlias(t, t.Context(), p.url+"/tab/0")
			for i, sig := range tt.sigs {
				if i > 0 {
					require.Eventually(t, func() bool { return strings.Contains(p.out.String(), "waiting up to") || !p.running() },
						30*time.Second, 10*time.Millisecond)
					require.True(t, p.running() && alive(child), "the first signal waits: %s", p.out.String())
				}
				require.NoError(t, p.cmd.Process.Signal(sig))
			}
			assert.Equal(t, 1, p.waitExit(t, 30*time.Second), p.out.String())
			assert.False(t, alive(child))
		})
	}
}

// leaveBehind runs an alias that leaves a program running in the background, and
// returns that one's pid once the alias has finished; with holds, the program holds
// the alias's output, so that the page sees the alias go on. perl forks it, since
// one that sh starts with & ignores Ctrl-C.
func leaveBehind(t *testing.T, url, repo string, holds bool) (pid int) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), "POST", url+"/api/alias", strings.NewReader(`{"name":"leave"}`))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { resp.Body.Close() })
	require.Equal(t, http.StatusOK, resp.StatusCode)
	if !holds {
		out, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Contains(t, string(out), `"done":true`)
		require.NotContains(t, string(out), `"error"`)
	}
	pid = leftPid(t, repo)
	require.True(t, alive(pid))
	return pid
}

// leftPid is the pid of what leaveAlias left running. It ends by itself after
// a minute.
func leftPid(t *testing.T, repo string) int {
	t.Helper()
	var pid int
	require.Eventually(t, func() bool {
		b, _ := os.ReadFile(filepath.Join(repo, ".jj", "left"))
		n, err := fmt.Sscanf(string(b), "%d\n", &pid)
		return n == 1 && err == nil && strings.HasSuffix(string(b), "\n")
	}, 30*time.Second, 10*time.Millisecond)
	return pid
}

// leaveAlias is an alias that runs the given lines of sh and then leaves a program
// in the background, once that has run the given lines of perl.
func leaveAlias(redirect, sh, perl string) string {
	return `["util", "exec", "--", "sh", "-c", "` + sh + `exec perl -e 'exit if fork; ` + perl +
		`open F, q(>), q(.jj/left); print F $$, $/; close F; exec qw(sleep 60)' ` + redirect + `"]`
}

// What the terminal sends to its programs, an alias's background programs get too,
// though they aren't in lightjj's process group: they end when it is closed and on
// Ctrl-C, but not when lightjj alone is asked to end, and not under nohup.
func TestIntegrationShutdown_LeftByAlias(t *testing.T) {
	const quiet = ">/dev/null 2>&1"
	for _, tt := range []struct {
		name, alias string
		holds       bool
		sig         syscall.Signal
		ends        bool
	}{
		{"terminal closed", leaveAlias(quiet, "", ""), false, syscall.SIGHUP, true},
		{"terminal closed, output held", leaveAlias("", "", ""), true, syscall.SIGHUP, true},
		{"terminal closed, nohup", leaveAlias(quiet, "", "$SIG{HUP} = q(IGNORE); "), false, syscall.SIGHUP, false},
		{"terminal closed, own group", leaveAlias(quiet, "", "setpgrp; "), false, syscall.SIGHUP, false},
		{"Ctrl-C", leaveAlias(quiet, "", ""), false, syscall.SIGINT, true},
		{"Ctrl-C, output held", leaveAlias("", "", ""), true, syscall.SIGINT, true},
		{"kill", leaveAlias(quiet, "", ""), false, syscall.SIGTERM, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.sig == syscall.SIGHUP && signal.Ignored(syscall.SIGHUP) {
				t.Skip("under nohup, which lightjj respects")
			}
			r, _ := aliasRepo(t, map[string]string{"leave": tt.alias})
			p := startLightjjIn(t, r.RepoDir, &syscall.SysProcAttr{Setpgid: true}, nil)
			pid := leaveBehind(t, p.url+"/tab/0", r.RepoDir, tt.holds)
			require.NoError(t, syscall.Kill(-p.cmd.Process.Pid, tt.sig))
			p.waitExit(t, 30*time.Second)
			if tt.ends {
				assert.Eventually(t, func() bool { return !alive(pid) }, 5*time.Second, 10*time.Millisecond)
			} else {
				assert.Never(t, func() bool { return !alive(pid) }, 500*time.Millisecond, 20*time.Millisecond)
			}
		})
	}
}

// Ctrl-C also ends what an alias leaves that finishes only while lightjj waits for
// it, also when that holds the alias's output: lightjj would wait for it too.
func TestIntegrationShutdown_LeftWhileWaiting(t *testing.T) {
	for name, redirect := range map[string]string{"quiet": ">/dev/null 2>&1", "output held": ""} {
		t.Run(name, func(t *testing.T) {
			r, _ := aliasRepo(t, map[string]string{"leave": leaveAlias(redirect, ": > .jj/up; until [ -e .jj/go ]; do sleep 0.01; done; ", "")})
			p := startLightjj(t, r.RepoDir, nil)
			go func() {
				resp, err := http.Post(p.url+"/tab/0/api/alias", "application/json", strings.NewReader(`{"name":"leave"}`))
				if assert.NoError(t, err) {
					resp.Body.Close()
				}
			}()
			require.Eventually(t, func() bool { _, err := os.Stat(filepath.Join(r.RepoDir, ".jj", "up")); return err == nil },
				30*time.Second, 10*time.Millisecond)
			require.NoError(t, p.cmd.Process.Signal(syscall.SIGINT))
			require.Eventually(t, func() bool { return strings.Contains(p.out.String(), "waiting up to") }, 30*time.Second, 10*time.Millisecond)
			require.NoError(t, os.WriteFile(filepath.Join(r.RepoDir, ".jj", "go"), nil, 0o644))
			assert.Equal(t, 0, p.waitExit(t, 30*time.Second), p.out.String())
			pid := leftPid(t, r.RepoDir)
			assert.Eventually(t, func() bool { return !alive(pid) }, 5*time.Second, 10*time.Millisecond)
		})
	}
}

// While a closed terminal's aliases are being ended, nothing new is begun: neither
// another write, nor an alias whose request came before.
func TestIntegrationShutdown_NothingNewWhileEnding(t *testing.T) {
	if signal.Ignored(syscall.SIGHUP) {
		t.Skip("under nohup, which lightjj respects")
	}
	r, jjExec := aliasRepo(t, map[string]string{"wait": waitAlias, "late": `["util", "exec", "--", "sh", "-c", ": > .jj/late"]`})
	dir := heldAliasList(t)
	looking, release := heldPs(t)
	p := startLightjj(t, r.RepoDir, nil)
	startWaitingAlias(t, t.Context(), p.url+"/tab/0")
	before := jjExec("log", "--no-graph", "-r", "all()", "-T", `commit_id ++ "\n"`)

	holdList(t, dir)
	post := func(path, body string) <-chan string {
		code := make(chan string, 1)
		go func() {
			resp, err := http.Post(p.url+"/tab/0/api/"+path, "application/json", strings.NewReader(body))
			if err != nil {
				code <- err.Error()
				return
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(resp.Body)
			code <- string(b)
		}()
		return code
	}
	late := post("alias", `{"name":"late"}`)
	listHeld(t, dir)
	require.NoError(t, p.cmd.Process.Signal(syscall.SIGHUP))
	looking()
	assert.Contains(t, <-post("new", `{"revisions":["@"]}`), ErrCodeShuttingDown)
	letGoList(t, dir)
	assert.Contains(t, <-late, ErrCodeShuttingDown)
	release()
	assert.Equal(t, 1, p.waitExit(t, 30*time.Second), p.out.String())
	assert.NoFileExists(t, filepath.Join(r.RepoDir, ".jj", "late"))
	assert.Equal(t, before, jjExec("log", "--no-graph", "-r", "all()", "-T", `commit_id ++ "\n"`))
}

// heldAliasList puts a jj on the PATH whose list of aliases, which a run is checked
// against first, waits between holdList and letGoList.
func heldAliasList(t *testing.T) (dir string) {
	t.Helper()
	jjBin, err := exec.LookPath("jj")
	require.NoError(t, err)
	dir = t.TempDir()
	script := "#!/bin/sh\ncase \"$*\" in *'config list'*aliases*) [ ! -e '" + dir + "/hold' ] || { : > '" + dir + "/held'; while [ -e '" + dir + "/hold' ]; do sleep 0.01; done; } ;; esac\nexec '" + jjBin + "' \"$@\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "jj"), []byte(script), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

func holdList(t *testing.T, dir string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "hold"), nil, 0o644))
	t.Cleanup(func() { _ = os.Remove(filepath.Join(dir, "hold")) })
}

func listHeld(t *testing.T, dir string) {
	t.Helper()
	require.Eventually(t, func() bool { _, err := os.Stat(filepath.Join(dir, "held")); return err == nil }, 30*time.Second, 5*time.Millisecond)
}

func letGoList(t *testing.T, dir string) {
	t.Helper()
	require.NoError(t, os.Remove(filepath.Join(dir, "hold")))
}

// An alias whose tab is closed in the moment it starts is ended with the others.
func TestIntegrationShutdown_AliasOfTabClosedMeanwhile(t *testing.T) {
	r, _ := aliasRepo(t, map[string]string{"wait": waitAlias})
	dir := heldAliasList(t)
	tm := NewTabManager(nil, nil)
	tm.AddTab(NewServer(r, r.RepoDir), r.RepoDir)
	tab := tm.AddTab(NewServer(r, r.RepoDir), r.RepoDir)
	hs := httptest.NewServer(tm.Mux)
	t.Cleanup(hs.Close)

	holdList(t, dir)
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		listHeld(t, dir)
		req, err := http.NewRequest(http.MethodDelete, hs.URL+"/tabs/"+tab.ID, nil)
		assert.NoError(t, err)
		resp, err := http.DefaultClient.Do(req)
		if assert.NoError(t, err) {
			resp.Body.Close()
			assert.Equal(t, http.StatusOK, resp.StatusCode)
		}
		letGoList(t, dir)
	}()
	_, child, _ := startWaitingAlias(t, t.Context(), hs.URL+"/tab/"+tab.ID)
	<-closed
	tm.StopAliases()
	assert.False(t, alive(child))
}

// heldPs has the script that ends an alias wait in its first look until release is
// called; looking waits for that look.
func heldPs(t *testing.T) (looking, release func()) {
	t.Helper()
	dir := shimPs(t, ": > looking; until [ -e go ]; do sleep 0.01; done")
	looking = func() {
		t.Helper()
		require.Eventually(t, func() bool { _, err := os.Stat(filepath.Join(dir, "looking")); return err == nil },
			30*time.Second, 5*time.Millisecond)
	}
	return looking, func() { require.NoError(t, os.WriteFile(filepath.Join(dir, "go"), nil, 0o644)) }
}

// What the terminal sends goes to lightjj's whole process group, and can come while
// an alias is being ended: a closing terminal sends SIGHUP more than once. The
// script that ends the alias isn't in that group.
func TestIntegrationShutdown_SignalWhileEndingAlias(t *testing.T) {
	for _, tt := range []struct {
		name   string
		cancel bool // what is at work: Cancel, or else the first signal's end of the alias
		sig    syscall.Signal
	}{
		{"terminal closed", false, syscall.SIGHUP},
		{"Ctrl-C while Cancel is at work", true, syscall.SIGINT},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.sig == syscall.SIGHUP && signal.Ignored(syscall.SIGHUP) {
				t.Skip("under nohup, which lightjj respects")
			}
			r, _ := aliasRepo(t, map[string]string{"wait": waitAlias})
			looking, release := heldPs(t)
			p := startLightjjIn(t, r.RepoDir, &syscall.SysProcAttr{Setpgid: true}, nil)
			run, child, _ := startWaitingAlias(t, t.Context(), p.url+"/tab/0")
			if tt.cancel {
				go func() {
					resp, err := http.Post(p.url+"/tab/0/api/alias/cancel", "application/json", strings.NewReader(`{"run":"`+run+`"}`))
					if err == nil {
						resp.Body.Close()
					}
				}()
			} else {
				require.NoError(t, syscall.Kill(-p.cmd.Process.Pid, tt.sig))
			}
			looking()
			for range 2 { // more than once: Cancel tries again when a signal has ended the script
				assert.NoError(t, syscall.Kill(-p.cmd.Process.Pid, tt.sig))
				time.Sleep(300 * time.Millisecond)
			}
			release()
			assert.Equal(t, 1, p.waitExit(t, 30*time.Second), p.out.String())
			assert.False(t, alive(child))
		})
	}
}

// A third Ctrl-C doesn't wait for the alias to end; it ends all the same.
func TestIntegrationShutdown_ThirdSignalExitsNow(t *testing.T) {
	r, _ := aliasRepo(t, map[string]string{"wait": waitAlias})
	looking, release := heldPs(t)
	p := startLightjj(t, r.RepoDir, nil)
	_, child, _ := startWaitingAlias(t, t.Context(), p.url+"/tab/0")
	require.NoError(t, p.cmd.Process.Signal(syscall.SIGINT))
	require.Eventually(t, func() bool { return strings.Contains(p.out.String(), "waiting up to") }, 30*time.Second, 10*time.Millisecond)
	require.NoError(t, p.cmd.Process.Signal(syscall.SIGINT))
	looking()
	require.True(t, p.running() && alive(child))
	require.NoError(t, p.cmd.Process.Signal(syscall.SIGINT))
	select {
	case <-p.exited:
	case <-time.After(10 * time.Second): // half of what the script gets
		t.Error("lightjj waited for the alias")
	}
	release()
	assert.Equal(t, 1, p.waitExit(t, 30*time.Second), p.out.String())
	assert.Eventually(t, func() bool { return !alive(child) }, 30*time.Second, 10*time.Millisecond)
}

// Under nohup, lightjj and its aliases go on when the terminal is closed.
func TestIntegrationShutdown_Nohup(t *testing.T) {
	if !signal.Ignored(syscall.SIGHUP) {
		signal.Ignore(syscall.SIGHUP) // lightjj inherits it
		t.Cleanup(func() { signal.Reset(syscall.SIGHUP) })
	}
	r, _ := aliasRepo(t, map[string]string{"wait": waitAlias})
	p := startLightjj(t, r.RepoDir, nil)
	_, child, _ := startWaitingAlias(t, t.Context(), p.url+"/tab/0")
	require.NoError(t, p.cmd.Process.Signal(syscall.SIGHUP))
	assert.Never(t, func() bool { return !p.running() || !alive(child) }, time.Second, 20*time.Millisecond)
}

// An alias on an SSH remote goes on when lightjj exits, as when the connection breaks.
func TestIntegrationShutdown_LeavesSSHAliases(t *testing.T) {
	r, _ := aliasRepo(t, map[string]string{"wait": waitAlias})
	tm := NewTabManager(nil, nil)
	tm.AddTab(NewServer(sshTo(t, r.RepoDir), ""), r.RepoDir)
	hs := httptest.NewServer(tm.Mux)
	t.Cleanup(hs.Close)
	_, child, _ := startWaitingAlias(t, t.Context(), hs.URL+"/tab/0")
	tm.StopAliases()
	assert.True(t, alive(child))
}

// Nor does lightjj leave an alias behind when it has waited long enough, one of
// a closed tab included. (main waits with the same call, for ShutdownWait.)
func TestIntegrationShutdown_WaitOverEndsAliases(t *testing.T) {
	r, _ := aliasRepo(t, map[string]string{"wait": waitAlias})
	other, _ := aliasRepo(t, map[string]string{"wait": waitAlias})
	tm := NewTabManager(nil, nil)
	tm.AddTab(NewServer(r, r.RepoDir), r.RepoDir)
	closed := tm.AddTab(NewServer(other, other.RepoDir), other.RepoDir)
	hs := httptest.NewServer(tm.Mux)
	t.Cleanup(hs.Close)
	_, child, frames := startWaitingAlias(t, t.Context(), hs.URL+"/tab/0")
	_, closedChild, _ := startWaitingAlias(t, t.Context(), hs.URL+"/tab/"+closed.ID)
	req, err := http.NewRequest(http.MethodDelete, hs.URL+"/tabs/"+closed.ID, nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.True(t, alive(closedChild), "closing its tab doesn't end it")

	assert.Len(t, tm.Drain(100*time.Millisecond), 2)
	assert.False(t, alive(child))
	assert.False(t, alive(closedChild))
	var done map[string]any
	for frames.Scan() {
		require.NoError(t, json.Unmarshal(frames.Bytes(), &done))
	}
	assert.Equal(t, "alias_cancelled", done["code"], "the page is told")
}

// --auto-shutdown fires when the last browser tab has gone, here while a push
// it started still runs (the tab was closed right after pressing Push): the
// push finishes and is recorded before lightjj exits.
func TestIntegrationShutdown_IdleWaitsForPush(t *testing.T) {
	t.Parallel()
	repo, change, commit, jjExec, release := heldPushRepo(t)
	p := startLightjj(t, repo, nil, "--auto-shutdown", "200ms")

	// A browser tab: its event stream holds off the idle shutdown.
	ctx, closeTab := context.WithCancel(context.Background())
	defer closeTab()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.url+"/tab/0/api/events", nil)
	require.NoError(t, err)
	events, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_, err = bufio.NewReader(events.Body).ReadString('\n') // connected
	require.NoError(t, err)
	stream := startPush(t, p, change)
	closeTab()
	events.Body.Close()

	require.Eventually(t, func() bool { return strings.Contains(p.out.String(), "waiting up to") || !p.running() },
		30*time.Second, 10*time.Millisecond)
	require.True(t, p.running(), "lightjj exited under a running push: %s", p.out.String())
	assert.Contains(t, p.out.String(), "no browser connected")

	release()
	frame := lastFrame(t, stream)
	assert.Equal(t, true, frame["done"], "%v", frame)
	assert.Nil(t, frame["error"], "%v", frame)
	assert.Equal(t, 0, p.waitExit(t, 60*time.Second), p.out.String())
	assert.Equal(t, commit, pushedTo(jjExec), "jj recorded the push")
}

// heldJJ puts a jj first on PATH that holds `jj new` until the returned release
// is called (started is created once it holds), then runs the real jj.
func heldJJ(t *testing.T) (env []string, started string, release func()) {
	t.Helper()
	real, err := exec.LookPath("jj")
	require.NoError(t, err)
	dir := t.TempDir()
	started, gate := filepath.Join(dir, "started"), filepath.Join(dir, "release")
	shim := "#!/bin/sh\nfor a in \"$@\"; do\n  if [ \"$a\" = new ]; then\n    : > '" + started + "'\n" +
		"    i=0; while [ ! -e '" + gate + "' ] && [ $i -lt 600 ]; do sleep 0.05; i=$((i+1)); done\n    break\n  fi\ndone\n" +
		"exec '" + real + "' \"$@\"\n"
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "bin"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bin", "jj"), []byte(shim), 0o755))
	var once sync.Once
	release = func() { once.Do(func() { require.NoError(t, os.WriteFile(gate, nil, 0o644)) }) }
	t.Cleanup(release)
	return []string{"PATH=" + filepath.Join(dir, "bin") + string(os.PathListSeparator) + os.Getenv("PATH")}, started, release
}

// An ordinary (not streamed) write running at SIGTERM: its answer reaches the
// client whole, gzipped as browsers and `lightjj api` ask for it. Counting the
// write done when its handler returned let lightjj exit before the gzip writer
// and net/http had sent the answer, so about one in six arrived as a closed
// connection; so the shutdown also waits for every response to leave. A race,
// so it runs several times.
func TestIntegrationShutdown_SignalDeliversWriteAnswer(t *testing.T) {
	t.Parallel()
	r, jjExec := jjTestRepo(t)
	for i := range 12 {
		env, started, release := heldJJ(t)
		p := startLightjj(t, r.RepoDir, env)
		type result struct {
			resp *http.Response
			body []byte
			err  error
		}
		answered := make(chan result, 1)
		go func() {
			// The default transport asks for gzip and inflates the answer.
			resp, err := http.Post(p.url+"/tab/0/api/new", "application/json", strings.NewReader(`{"revisions":["@"]}`))
			if err != nil {
				answered <- result{err: err}
				return
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			answered <- result{resp, body, err}
		}()
		require.Eventually(t, func() bool { _, err := os.Stat(started); return err == nil }, 30*time.Second, 5*time.Millisecond)

		require.NoError(t, p.cmd.Process.Signal(syscall.SIGTERM))
		require.Eventually(t, func() bool { return strings.Contains(p.out.String(), "waiting up to") || !p.running() },
			30*time.Second, 5*time.Millisecond)
		require.True(t, p.running(), "lightjj exited under a running write: %s", p.out.String())
		release()

		res := <-answered
		require.NoError(t, res.err, "run %d: the answer arrived whole", i)
		assert.Equal(t, http.StatusOK, res.resp.StatusCode, "run %d: %s", i, res.body)
		assert.True(t, res.resp.Uncompressed, "run %d: the answer came gzipped", i)
		var out map[string]string
		require.NoError(t, json.Unmarshal(res.body, &out), "run %d: %q", i, res.body)
		assert.Contains(t, out, "output", "run %d", i)
		assert.Equal(t, 0, p.waitExit(t, 30*time.Second), p.out.String())
	}
	// Each run made one new commit on top of the last.
	assert.Len(t, strings.Fields(jjExec("log", "--no-graph", "--ignore-working-copy", "-r", "::@ & ~root()", "-T", `commit_id ++ "\n"`)), 13)
}
