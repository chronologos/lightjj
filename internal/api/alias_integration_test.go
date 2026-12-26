//go:build integration && !windows

package api

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/chronologos/lightjj/internal/jj"
	"github.com/chronologos/lightjj/internal/runner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// aliasRepo is a test repo, and a user config with aliases in it.
func aliasRepo(t *testing.T, aliases map[string]string) (*runner.LocalRunner, func(...string) string) {
	t.Helper()
	r, jjExec := jjTestRepo(t)
	config := "[aliases]\n"
	for name, def := range aliases {
		config += strconv.Quote(name) + " = " + def + "\n"
	}
	file := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(file, []byte(config), 0o644))
	t.Setenv("JJ_CONFIG", file)
	return r, jjExec
}

// Every kind of alias that opens an editor fails at once, saying why, whatever
// editor the user has: here one that would sit there for a minute.
func TestIntegration_Alias_NoEditor(t *testing.T) {
	r, jjExec := aliasRepo(t, map[string]string{
		"d":   `["describe"]`,
		"c":   `["config", "edit", "--repo"]`,
		"de":  `["diffedit"]`,
		"sp":  `["split"]`,
		"sq":  `["squash", "-i"]`,
		"spe": `["sparse", "edit"]`,
		"rs":  `["resolve"]`,
	})
	for _, k := range []string{"editor", "diff-editor", "merge-editor"} {
		jjExec("config", "set", "--repo", "ui."+k, `["sleep", "60"]`)
	}
	// @ conflicts for resolve, and has a diff of its own for the diff editor.
	writeFile(t, r.RepoDir, "f", "base\n")
	jjExec("commit", "-m", "base")
	writeFile(t, r.RepoDir, "f", "one\n")
	jjExec("commit", "-m", "one")
	jjExec("new", `subject(exact:"base")`, "-m", "two")
	writeFile(t, r.RepoDir, "f", "two\n")
	jjExec("rebase", "-r", "@", "-d", `subject(exact:"one")`)
	writeFile(t, r.RepoDir, "g", "g\n")
	before := jjExec("log", "--no-graph", "-r", "all()", "-T", `commit_id ++ "\n"`)

	srv := NewServer(r, r.RepoDir)
	for _, name := range []string{"d", "c", "de", "sp", "sq", "spe", "rs"} {
		start := time.Now()
		w := apiPost(t, srv, "/api/alias", map[string]string{"name": name})
		assert.Less(t, time.Since(start), 20*time.Second, name)
		out := strings.TrimSpace(w.Body.String())
		var done map[string]any
		require.NoError(t, json.Unmarshal([]byte(out[strings.LastIndexByte(out, '\n')+1:]), &done), name)
		assert.Equal(t, "needs_editor", done["code"], "%s: %v", name, done)
	}
	assert.Equal(t, before, jjExec("log", "--no-graph", "-r", "all()", "-T", `commit_id ++ "\n"`), "nothing was rewritten")
}

func TestIntegration_Alias_PlainOutput(t *testing.T) {
	r, jjExec := aliasRepo(t, map[string]string{
		"l":  `["log", "--no-graph", "-r", "@", "-T", "label('error', 'here')"]`,
		"-x": `["log"]`,
	})
	jjExec("config", "set", "--repo", "ui.color", "always")
	srv := NewServer(r, r.RepoDir)
	assert.Contains(t, apiPost(t, srv, "/api/alias", map[string]string{"name": "l"}).Body.String(), `{"line":"here"}`)

	var list []jj.Alias
	require.NoError(t, json.Unmarshal(apiGet(t, srv, "/api/aliases").Body.Bytes(), &list))
	require.Len(t, list, 1)
	assert.Equal(t, "l", list[0].Name)
	assert.Equal(t, http.StatusBadRequest, apiPost(t, srv, "/api/alias", map[string]string{"name": "-x"}).Code)
}

// startWaitingAlias runs, over HTTP, an alias whose script starts a child that
// ignores nothing and waits for a minute, prints that child's pid and waits
// for it. It returns once the pid is known.
func startWaitingAlias(t *testing.T, ctx context.Context, url string) (run string, child int, frames *bufio.Scanner) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, "POST", url+"/api/alias", strings.NewReader(`{"name":"wait"}`))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { resp.Body.Close() })
	require.Equal(t, http.StatusOK, resp.StatusCode)
	frames = bufio.NewScanner(resp.Body)
	require.True(t, frames.Scan(), "no output")
	var line map[string]string
	require.NoError(t, json.Unmarshal(frames.Bytes(), &line))
	run = line["run"]
	require.NotEmpty(t, run, frames.Text())
	// The pid is the first line. Were it not, the test fails, but only once it
	// knows what to kill: closing the server would wait for the child's minute.
	var before []string
	for child == 0 {
		require.True(t, frames.Scan(), "no pid, only %q", before)
		require.NoError(t, json.Unmarshal(frames.Bytes(), &line))
		if child, err = strconv.Atoi(line["line"]); err != nil {
			before = append(before, line["line"])
		}
	}
	t.Cleanup(func() { _ = syscall.Kill(child, syscall.SIGKILL) })
	require.Empty(t, before, "printed before the pid")
	require.True(t, alive(child))
	return run, child, frames
}

// alive reports whether pid runs. A process that ended but that nobody reaped
// (no init in a container) is gone too.
func alive(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		// No /proc (macOS). Not the PATH's ps, which can be a stand-in (shimPs).
		stat, err := exec.Command("/bin/ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
		return err == nil && !strings.HasPrefix(string(stat), "Z")
	}
	_, after, _ := strings.Cut(string(stat), ") ")
	return !strings.HasPrefix(after, "Z")
}

// ownGroup is a command that prints its pid and waits for a minute, in a process
// group of its own (see sshTo for why no shell makes that).
const ownGroup = `perl -e '$| = 1; setpgrp; print $$, $/; exec qw(sleep 60)'`

const waitAlias = `["util", "exec", "--", "sh", "-c", "sleep 60 & echo $!; wait"]`

// sshTo returns an SSHRunner for the repo whose ssh runs the command with the
// login shell in a session of its own, as sshd does, and like a real client leaves
// it running when it is killed itself. Not by a shell's set -m, for which bash now and
// then prints "child setpgid (…): Operation not permitted" on macOS.
func sshTo(t *testing.T, repo string) *runner.SSHRunner {
	t.Helper()
	bin := t.TempDir()
	script := "#!/bin/sh\nfor last; do :; done\nperl -MPOSIX -e 'POSIX::setsid(); exec @ARGV' sh -c \"$last\" &\nwait $!\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "ssh"), []byte(script), 0o755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return runner.NewSSHRunner("host", repo)
}

func TestIntegration_Alias_Cancel(t *testing.T) {
	for _, mode := range []string{"local", "ssh"} {
		t.Run(mode, func(t *testing.T) {
			r, _ := aliasRepo(t, map[string]string{"wait": waitAlias})
			srv := NewServer(r, r.RepoDir)
			if mode == "ssh" {
				srv = NewServer(sshTo(t, r.RepoDir), "")
			}
			hs := httptest.NewServer(srv.Mux)
			t.Cleanup(hs.Close)
			run, child, frames := startWaitingAlias(t, t.Context(), hs.URL)
			// Another run of the same alias, which must not be touched.
			_, other, _ := startWaitingAlias(t, t.Context(), hs.URL)

			start := time.Now()
			w := apiPost(t, srv, "/api/alias/cancel", map[string]string{"run": run})
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			assert.False(t, alive(child), "what the alias started is gone")
			assert.True(t, alive(other), "the other run goes on")

			var done map[string]any
			for frames.Scan() {
				require.NoError(t, json.Unmarshal(frames.Bytes(), &done))
			}
			assert.Less(t, time.Since(start), 10*time.Second)
			assert.Equal(t, true, done["done"])
			assert.Equal(t, "alias_cancelled", done["code"])
			assert.NotEmpty(t, done["error"])

			w = apiPost(t, srv, "/api/alias/cancel", map[string]string{"run": run})
			assert.Equal(t, http.StatusNotFound, w.Code, "it has ended")
		})
	}
}

// An alias that leaves a process behind, holding its output, has nothing left
// for Cancel to find; the page is freed all the same, and told so. The client's
// time running out frees the server the same way.
func TestIntegration_Alias_CancelDetached(t *testing.T) {
	old := streamGrace
	streamGrace = 100 * time.Millisecond
	t.Cleanup(func() { streamGrace = old })
	r, _ := aliasRepo(t, map[string]string{"wait": `["util", "exec", "--", "sh", "-c", "sleep 60 & echo $!"]`})
	srv := NewServer(r, r.RepoDir)
	hs := httptest.NewServer(srv.Mux)
	t.Cleanup(hs.Close)
	run, _, frames := startWaitingAlias(t, t.Context(), hs.URL)
	time.Sleep(300 * time.Millisecond) // jj exits
	start := time.Now()
	require.Equal(t, http.StatusOK, apiPost(t, srv, "/api/alias/cancel", map[string]string{"run": run}).Code)
	var done map[string]any
	for frames.Scan() {
		require.NoError(t, json.Unmarshal(frames.Bytes(), &done))
	}
	assert.Less(t, time.Since(start), 10*time.Second)
	assert.Equal(t, "alias_not_stopped", done["code"])

	ctx, leave := context.WithCancel(t.Context())
	run, _, _ = startWaitingAlias(t, ctx, hs.URL)
	leave()
	assert.Eventually(t, func() bool { return srv.aliasRuns.get(run) == nil }, 10*time.Second, 50*time.Millisecond)
}

// A run that has ended before Cancel looks for it finished: nothing was left to stop.
func TestIntegration_Alias_CancelEnded(t *testing.T) {
	for _, mode := range []string{"local", "ssh"} {
		t.Run(mode, func(t *testing.T) {
			r, _ := aliasRepo(t, nil)
			srv := NewServer(r, r.RepoDir)
			if mode == "ssh" {
				srv = NewServer(sshTo(t, r.RepoDir), "")
			}
			found, err := srv.stopAlias(newAliasRun().id)
			assert.NoError(t, err)
			assert.Equal(t, aliasFinished, found)
		})
	}
}

// A process that ignores the request to end is killed, also on a machine where
// each look at the processes takes long.
func TestIntegration_Alias_CancelStubborn(t *testing.T) {
	for _, slow := range []bool{false, true} {
		t.Run(fmt.Sprintf("slow ps %v", slow), func(t *testing.T) {
			r, _ := aliasRepo(t, map[string]string{"wait": `["util", "exec", "--", "sh", "-c", "trap '' TERM; sleep 60 & echo $!; wait"]`})
			if slow {
				shimPs(t, "sleep 1")
			}
			assert.Equal(t, "alias_cancelled", cancelWaiting(t, r.RepoDir)["code"])
		})
	}
}

// shimPs puts a ps on the PATH that runs the real one, then the given lines of
// sh, in a new directory that it returns.
func shimPs(t *testing.T, after string) string {
	t.Helper()
	ps, err := exec.LookPath("ps")
	require.NoError(t, err)
	dir := t.TempDir()
	script := "#!/bin/sh\n'" + ps + "' \"$@\" || exit\ncd '" + dir + "' || exit\n" + after + "\nexit 0\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ps"), []byte(script), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

// latePid is the pid that an alias's script wrote to file.
func latePid(t *testing.T, file string) int {
	t.Helper()
	b, err := os.ReadFile(file)
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	return pid
}

// What the alias starts while Cancel is at work is stopped too: in the run's
// process group also right after the last look (the second, where nothing changes),
// in another group after the first, and what a process starts instead of ending
// when asked to.
func TestIntegration_Alias_CancelLateChild(t *testing.T) {
	for _, tt := range []struct{ name, look, script string }{
		// That ps lets the script go on, and answers once the second sleep runs.
		{"started after the last look", "2", "sleep 60 & echo $!; until [ -e go ]; do :; done; sleep 60 & echo $! > pid; mv pid late; wait"},
		{"started after the first look, in another group", "1", "sleep 60 & echo $!; until [ -e go ]; do :; done; " + ownGroup + " > pid & until [ -s pid ]; do :; done; mv pid late; wait"},
		{"started when asked to end", "", "trap 'sleep 60 & echo $! > late' TERM; sleep 60 & echo $!; while :; do wait; done"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := shimPs(t, "echo >> looks\n[ $(($(wc -l < looks))) != '"+tt.look+"' ] || { : > go; until [ -e late ]; do sleep 0.01; done; }")
			require.NoError(t, os.WriteFile(filepath.Join(dir, "script"), []byte(tt.script), 0o644))
			r, _ := aliasRepo(t, map[string]string{"wait": `["util", "exec", "--", "sh", "-c", "cd '` + dir + `' && . ./script"]`})
			srv := NewServer(r, r.RepoDir)
			hs := httptest.NewServer(srv.Mux)
			t.Cleanup(hs.Close)
			run, child, _ := startWaitingAlias(t, t.Context(), hs.URL)
			require.Equal(t, http.StatusOK, apiPost(t, srv, "/api/alias/cancel", map[string]string{"run": run}).Code)
			assert.False(t, alive(child))
			assert.False(t, alive(latePid(t, filepath.Join(dir, "late"))), "the late one is gone")
		})
	}
}

// A run that Cancel couldn't end isn't reported as cancelled. The process that
// stays is only a line in what ps prints: another user's can't be had here.
func TestIntegration_Alias_CancelUnkillable(t *testing.T) {
	dir := shimPs(t, "cat extra 2>/dev/null")
	r, _ := aliasRepo(t, map[string]string{"wait": waitAlias})
	srv := NewServer(r, r.RepoDir)
	hs := httptest.NewServer(srv.Mux)
	t.Cleanup(hs.Close)
	run, child, frames := startWaitingAlias(t, t.Context(), hs.URL)
	// No system gives out a pid that high.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "extra"), []byte("99999999 1 1 S sudo "+jj.AliasRunKey+"="+run+"\n"), 0o644))
	require.Equal(t, http.StatusOK, apiPost(t, srv, "/api/alias/cancel", map[string]string{"run": run}).Code)
	assert.False(t, alive(child))
	var done map[string]any
	for frames.Scan() {
		require.NoError(t, json.Unmarshal(frames.Bytes(), &done))
	}
	assert.Equal(t, "alias_not_stopped", done["code"])
}

// fakeJJ puts a jj on the PATH that is the real one, except that an alias runs
// the given lines of sh in its place, in a new directory that it returns.
func fakeJJ(t *testing.T, script string) string {
	t.Helper()
	jjBin, err := exec.LookPath("jj")
	require.NoError(t, err)
	dir := t.TempDir()
	text := "#!/bin/sh\ncase \"$*\" in *" + jj.AliasRunKey + "=*) ;; *) exec '" + jjBin + "' \"$@\" ;; esac\ncd '" + dir + "' || exit\n" + script + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "jj"), []byte(text), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

// cancelWaiting starts the alias "wait" in dir, cancels it and returns its done frame.
func cancelWaiting(t *testing.T, dir string) (done map[string]any) {
	t.Helper()
	srv := NewServer(runner.NewLocalRunner(dir), dir)
	hs := httptest.NewServer(srv.Mux)
	defer hs.Close()
	run, child, frames := startWaitingAlias(t, t.Context(), hs.URL)
	require.Equal(t, http.StatusOK, apiPost(t, srv, "/api/alias/cancel", map[string]string{"run": run}).Code)
	assert.False(t, alive(child))
	for frames.Scan() {
		require.NoError(t, json.Unmarshal(frames.Bytes(), &done))
	}
	return done
}

// A script that ends with 0 when asked to end was cancelled all the same, also
// while another program's lock file is there, and whether or not jj lives to pass
// the 0 on.
func TestIntegration_Alias_CancelGitLockScript(t *testing.T) {
	r, _ := aliasRepo(t, map[string]string{"wait": `["util", "exec", "--", "sh", "-c", "trap 'exit 0' TERM; echo $$; while :; do sleep 0.05; done"]`})
	lock := filepath.Join(r.RepoDir, ".git/index.lock")
	require.NoError(t, os.WriteFile(lock, nil, 0o644))
	done := cancelWaiting(t, r.RepoDir)
	assert.Equal(t, "alias_left_lock", done["code"])
	assert.FileExists(t, lock)
}

// spin has a stand-in for jj wait with nothing running under it, as jj does while
// it is at work itself: until the test program has gone, at the latest.
const spin = "while kill -0 $PPID; do :; done"

// holdLock is a stand-in for a jj that holds a Git lock, and says when it is asked to end.
func holdLock(lock string) string {
	return "trap ': > asked; exit 1' TERM\n: > '" + lock + "'\necho $$\n" + spin
}

// onceHeld calls f a second after the lock is there, before the test ends.
func onceHeld(t *testing.T, lock string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		assert.Eventually(t, func() bool { _, err := os.Stat(lock); return err == nil }, 20*time.Second, 10*time.Millisecond)
		time.Sleep(time.Second)
		f()
	}()
	t.Cleanup(func() { <-done })
}

// letGoLater has the stand-in (holdLock, in dir) let go of its lock while Cancel
// waits for that. sh would need rm for it, a process under it.
func letGoLater(t *testing.T, dir, lock string) {
	t.Helper()
	asked := filepath.Join(dir, "asked")
	t.Cleanup(func() { assert.FileExists(t, asked) })
	onceHeld(t, lock, func() {
		assert.NoFileExists(t, asked, "asked to end while it held the lock")
		assert.NoError(t, os.Remove(lock))
	})
}

// Cancelled while it holds a Git lock, jj isn't asked to end until it has let go
// of it, wherever Git's directory is. If it doesn't let go, it is asked all the
// same; if the file is there even then, the page is told.
func TestIntegration_Alias_CancelGitLock(t *testing.T) {
	r, jjExec := aliasRepo(t, map[string]string{"wait": waitAlias})
	top := t.TempDir()
	run := func(name string, args ...string) {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = top
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s %v: %s", name, args, out)
	}
	at := func(parts ...string) string { return filepath.Join(append([]string{top}, parts...)...) }
	main := r.RepoDir
	jjExec("workspace", "add", at("second"))
	run("jj", "git", "init", "--no-colocate", "plain")
	run("git", "init", "-q", "--separate-git-dir="+at("elsewhere.git"), "apart")
	run("jj", "git", "init", "--colocate", "apart")

	tests := []struct{ name, dir, lock string }{
		{"index", main, filepath.Join(main, ".git/index.lock")},
		{"ref", main, filepath.Join(main, ".git/refs/heads/a/b.lock")},
		{"secondary workspace", at("second"), filepath.Join(main, ".git/HEAD.lock")},
		{"worktree index", at("second"), filepath.Join(main, ".git/worktrees/second/index.lock")}, // jj 0.48's colocated workspace
		{"git file", at("apart"), at("elsewhere.git/index.lock")},
		{"not colocated", at("plain"), at("plain/.jj/repo/store/git/refs/heads/a.lock")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := os.Stat(at("second", ".git")); tt.name == "worktree index" && err != nil {
				t.Skip("this jj makes no worktree of a secondary workspace, so it has no index of its own")
			}
			require.NoError(t, os.MkdirAll(filepath.Dir(tt.lock), 0o755))
			letGoLater(t, fakeJJ(t, holdLock(tt.lock)), tt.lock)
			assert.Equal(t, "alias_cancelled", cancelWaiting(t, tt.dir)["code"])
		})
	}
	// It never blocks this workspace, and may be a live command's: not waited for, not named.
	t.Run("another workspace's index", func(t *testing.T) {
		lock := filepath.Join(main, ".git/worktrees/second/index.lock")
		require.NoError(t, os.MkdirAll(filepath.Dir(lock), 0o755))
		require.NoError(t, os.WriteFile(lock, nil, 0o644))
		defer os.Remove(lock)
		fakeJJ(t, "echo $$\n"+spin)
		assert.Equal(t, "alias_cancelled", cancelWaiting(t, main)["code"])
		assert.FileExists(t, lock)
	})
	for _, tt := range []struct{ name, trap, code string }{
		{"kept until asked to end", "exit 1", "alias_cancelled"},
		{"left", ":", "alias_left_lock"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			lock := tests[0].lock
			if tt.code == "alias_cancelled" {
				tt.trap = "rm '" + lock + "'; " + tt.trap
			}
			fakeJJ(t, "trap \""+tt.trap+"\" TERM\n: > '"+lock+"'\necho $$\n"+spin)
			done := cancelWaiting(t, main)
			assert.Equal(t, tt.code, done["code"])
			if tt.code == "alias_cancelled" {
				assert.NoFileExists(t, lock)
			} else {
				text, _ := done["error"].(string)
				assert.Equal(t, "index.lock", filepath.Base(text[strings.LastIndexByte(text, '\n')+1:]), text)
			}
		})
	}
}

// The login shell that waits for jj over ssh holds the run's id too: it doesn't
// make jj a program that something runs under.
func TestIntegration_Alias_CancelGitLockShell(t *testing.T) {
	r, _ := aliasRepo(t, map[string]string{"wait": waitAlias})
	lock := filepath.Join(r.RepoDir, ".git/index.lock")
	dir := fakeJJ(t, "sh ./held \"$@\" &\nwait")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "held"), []byte(holdLock(lock)), 0o644))
	letGoLater(t, dir, lock)
	assert.Equal(t, "alias_cancelled", cancelWaiting(t, r.RepoDir)["code"])
}

// A jj that ends by itself while Cancel waits for its lock wasn't cancelled: it
// finished. jj lets go of Git's locks first, and records its operation then.
func TestIntegration_Alias_CancelFinished(t *testing.T) {
	for _, letGo := range []bool{true, false} {
		t.Run(fmt.Sprintf("lets go first %v", letGo), func(t *testing.T) {
			r, _ := aliasRepo(t, map[string]string{"wait": waitAlias})
			lock := filepath.Join(r.RepoDir, ".git/index.lock")
			dir := fakeJJ(t, ": > '"+lock+"'\necho $$\nwhile [ ! -e go ]; do :; done\n: > recorded")
			onceHeld(t, lock, func() {
				if letGo {
					assert.NoError(t, os.Remove(lock))
					time.Sleep(250 * time.Millisecond)
				}
				assert.NoError(t, os.WriteFile(filepath.Join(dir, "go"), nil, 0o644))
			})
			done := cancelWaiting(t, r.RepoDir)
			assert.FileExists(t, filepath.Join(dir, "recorded"))
			assert.NotContains(t, done, "error")
			assert.NotContains(t, done, "code")
		})
	}
}

// A jj on its way out, which ps lists without its arguments, isn't taken for a
// process that runs under jj: it still counts as finished.
func TestIntegration_Alias_CancelFinishing(t *testing.T) {
	r, _ := aliasRepo(t, map[string]string{"wait": waitAlias})
	lock := filepath.Join(r.RepoDir, ".git/index.lock")
	dir := fakeJJ(t, ": > '"+lock+"'\necho $$ > pid\necho $$\nwhile [ ! -e go ]; do :; done")
	ps, err := exec.LookPath("ps")
	require.NoError(t, err)
	// Once it has ended, one more look finds it like that.
	shimPs(t, "cd '"+dir+"' && [ -e go ] && [ ! -e listed ] && case $('"+ps+"' -o stat= -p $(cat pid)) in '' | Z*) : > listed && echo \"$(cat pid) 1 $(cat pid) E (jj)\" ;; esac")
	onceHeld(t, lock, func() { assert.NoError(t, os.WriteFile(filepath.Join(dir, "go"), nil, 0o644)) })
	done := cancelWaiting(t, r.RepoDir)
	assert.FileExists(t, filepath.Join(dir, "listed"))
	assert.NotContains(t, done, "error")
	assert.NotContains(t, done, "code")
}

// One that finished then, but left a process behind that holds its output, doesn't
// keep the page waiting for that.
func TestIntegration_Alias_CancelFinishedDetached(t *testing.T) {
	r, _ := aliasRepo(t, map[string]string{"wait": waitAlias})
	lock := filepath.Join(r.RepoDir, ".git/index.lock")
	dir := fakeJJ(t, "("+ownGroup+" > pid &)\nuntil [ -s pid ]; do :; done\n: > '"+lock+"'\nread p < pid\necho $p\nwhile [ ! -e go ]; do :; done")
	onceHeld(t, lock, func() { assert.NoError(t, os.WriteFile(filepath.Join(dir, "go"), nil, 0o644)) })
	srv := NewServer(r, r.RepoDir)
	hs := httptest.NewServer(srv.Mux)
	t.Cleanup(hs.Close)
	run, child, frames := startWaitingAlias(t, t.Context(), hs.URL)
	require.Equal(t, http.StatusOK, apiPost(t, srv, "/api/alias/cancel", map[string]string{"run": run}).Code)
	start := time.Now()
	var done map[string]any
	for frames.Scan() {
		require.NoError(t, json.Unmarshal(frames.Bytes(), &done))
	}
	assert.Less(t, time.Since(start), 20*time.Second)
	assert.Equal(t, "alias_not_stopped", done["code"])
	assert.True(t, alive(child), "out of Cancel's reach")
}

// A signal that ends the script itself, before it has left lightjj's process group,
// doesn't leave the alias running.
func TestIntegration_Alias_CancelScriptKilled(t *testing.T) {
	r, _ := aliasRepo(t, map[string]string{"wait": waitAlias})
	srv := NewServer(r, r.RepoDir)
	hs := httptest.NewServer(srv.Mux)
	t.Cleanup(hs.Close)
	run, child, frames := startWaitingAlias(t, t.Context(), hs.URL)
	sh, err := exec.LookPath("sh")
	require.NoError(t, err)
	dir := t.TempDir()
	script := "#!" + sh + "\n[ -e '" + dir + "/killed' ] || { : > '" + dir + "/killed'; kill -KILL $$; }\nexec '" + sh + "' \"$@\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sh"), []byte(script), 0o755))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	require.Equal(t, http.StatusOK, apiPost(t, srv, "/api/alias/cancel", map[string]string{"run": run}).Code)
	assert.FileExists(t, filepath.Join(dir, "killed"))
	assert.False(t, alive(child))
	var done map[string]any
	for frames.Scan() {
		require.NoError(t, json.Unmarshal(frames.Bytes(), &done))
	}
	assert.Equal(t, "alias_cancelled", done["code"])
}

// Neither a process whose parent has gone nor one in another process group is missed.
func TestIntegration_Alias_CancelStrays(t *testing.T) {
	for _, tt := range []struct{ name, script string }{
		{"parent gone", "sh -c 'sleep 60 & echo $!'; sleep 60"},
		{"another group", ownGroup + " & wait"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, _ := aliasRepo(t, map[string]string{"wait": `["util", "exec", "--", "sh", "-c", "` + tt.script + `"]`})
			assert.Equal(t, "alias_cancelled", cancelWaiting(t, r.RepoDir)["code"])
		})
	}
}

// One in another process group that ignores the request to end is killed, also
// when the parent that led to it has ended.
func TestIntegration_Alias_CancelStubbornStray(t *testing.T) {
	r, _ := aliasRepo(t, map[string]string{"wait": `["util", "exec", "--", "sh", "-c", "(trap '' TERM; exec ` + ownGroup + `) & wait"]`})
	assert.Equal(t, "alias_cancelled", cancelWaiting(t, r.RepoDir)["code"])
}

// Where the run has no process group of its own, the group it is in is left
// alone: here its leader doesn't hold the run's id, and has another child.
func TestIntegration_Alias_CancelSharedGroup(t *testing.T) {
	r, _ := aliasRepo(t, nil)
	run := newAliasRun()
	cmd := exec.Command("sh", "-c", `sleep 60 & echo $!; sh -c 'sleep 60 & echo $!; wait; :' sh "$RUN"; wait`)
	cmd.Env = append(os.Environ(), "RUN="+jj.AliasRunKey+"="+run.id) // not on the leader's command line
	runner.OwnSession(cmd)
	out, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})
	var bystander, child int
	_, err = fmt.Fscan(out, &bystander, &child)
	require.NoError(t, err)
	_, err = NewServer(r, r.RepoDir).stopAlias(run.id)
	require.NoError(t, err)
	assert.False(t, alive(child))
	assert.True(t, alive(bystander), "it isn't the run's")
}

// A ps that fails doesn't read as "nothing left".
func TestIntegration_Alias_CancelBlind(t *testing.T) {
	r, _ := aliasRepo(t, map[string]string{"wait": waitAlias})
	dir := shimPs(t, "")
	ps, err := os.ReadFile(filepath.Join(dir, "ps"))
	require.NoError(t, err)
	// It works once: the script finds the run, and never learns that it ended.
	count := "#!/bin/sh\necho >> '" + dir + "/n'\n[ $(wc -l < '" + dir + "/n') -le 1 ] || exit 1\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ps"), []byte(count+strings.TrimPrefix(string(ps), "#!/bin/sh\n")), 0o755))
	assert.Equal(t, "alias_not_stopped", cancelWaiting(t, r.RepoDir)["code"])
}

// Once the page has gone, the time an alias gets to finish ends what it
// started too, not jj alone.
func TestIntegration_Alias_ExpiredAfterClientLeft(t *testing.T) {
	old := streamGrace
	streamGrace = 300 * time.Millisecond
	t.Cleanup(func() { streamGrace = old })
	r, _ := aliasRepo(t, map[string]string{"wait": waitAlias})
	hs := httptest.NewServer(NewServer(r, r.RepoDir).Mux)
	t.Cleanup(hs.Close)
	ctx, leave := context.WithCancel(t.Context())
	_, child, _ := startWaitingAlias(t, ctx, hs.URL)
	leave()
	assert.Eventually(t, func() bool { return !alive(child) }, 15*time.Second, 50*time.Millisecond)
}
