//go:build darwin || (linux && !mips && !mipsle && !mips64 && !mips64le)

package runner

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const ended, soon = 10 * time.Second, 10 * time.Millisecond

// needs skips a test where a program is missing, as in the sandbox of the Nix build.
// GitHub's Go jobs have them all.
func needs(t *testing.T, programs ...string) {
	t.Helper()
	for _, name := range programs {
		if _, err := exec.LookPath(name); err != nil {
			if ci := os.Getenv("CI"); ci != "" && ci != "false" {
				t.Fatal(err)
			}
			t.Skip(err)
		}
	}
}

// startSession runs an sh script as StreamSession does an alias, in a directory
// of its own.
func startSession(t *testing.T, ctx context.Context, script string) (*Session, string) {
	t.Helper()
	dir := t.TempDir()
	rc, err := StreamSession(ctx, &LocalRunner{Binary: "sh", RepoDir: dir}, []string{"-c", script})
	require.NoError(t, err)
	s := rc.(*Session)
	t.Cleanup(func() {
		_ = s.Close()
		s.Signal(syscall.SIGKILL)
		assert.Eventually(t, func() bool { Reap([]*Session{s}); return s.Reaped() }, ended, soon)
	})
	return s, dir
}

// waiter is an sh command that runs until the file name.stop is there, for a
// minute at most, and then makes name.ended. It holds none of the script's output.
func waiter(name string) string {
	return "sh -c 'i=0; : > " + name + ".up; while [ ! -e " + name + ".stop ] && [ $i -lt 600 ]; do sleep 0.1; i=$((i+1)); done; : > " + name + ".ended' >/dev/null 2>&1"
}

func up(t *testing.T, dir, name string) {
	t.Helper()
	require.Eventually(t, func() bool { return exists(dir, name+".up") }, ended, soon)
	t.Cleanup(func() { _ = os.WriteFile(filepath.Join(dir, name+".stop"), nil, 0o644) })
}

func exists(dir, name string) bool {
	_, err := os.Stat(filepath.Join(dir, name))
	return err == nil
}

// runsOn has a waiter end by itself, which shows that nothing else ended it.
func runsOn(t *testing.T, dir, name string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, name+".stop"), nil, 0o644))
	assert.Eventually(t, func() bool { return exists(dir, name+".ended") }, ended, soon, "%s was ended", name)
}

// Close reports how the command ended as StreamCombined's does, and again when
// asked again.
func TestSession_ExitStatus(t *testing.T) {
	for script, want := range map[string]string{
		"echo out": "", "echo out; exit 3": "exit status 3", "echo out; exit 255": "exit status 255", "echo out; kill -KILL $$": "signal: killed",
	} {
		t.Run(script, func(t *testing.T) {
			s, dir := startSession(t, t.Context(), script)
			out, err := io.ReadAll(s)
			require.NoError(t, err)
			assert.Equal(t, "out\n", string(out))
			plain, err := (&LocalRunner{Binary: "sh", RepoDir: dir}).StreamCombined(t.Context(), []string{"-c", script})
			require.NoError(t, err)
			_, _ = io.Copy(io.Discard, plain)
			for range 2 {
				if want == "" {
					assert.NoError(t, s.Close())
					assert.NoError(t, plain.Close())
				} else {
					assert.EqualError(t, s.Close(), want)
					assert.EqualError(t, plain.Close(), want)
				}
			}
		})
	}
}

// A cancelled context still ends the command.
func TestSession_ContextEndsIt(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	s, _ := startSession(t, ctx, "echo up; while :; do sleep 0.05; done")
	_, err := io.ReadFull(s, make([]byte, 3))
	require.NoError(t, err)
	cancel()
	assert.EqualError(t, s.Close(), "signal: killed")
}

// A signal ends what the command left in its process group, once the command itself
// has ended. What ignores it (nohup) or moved to a group of its own goes on, and so
// does another session.
func TestSession_Signal(t *testing.T) {
	needs(t, "ps", "perl")
	_, other := startSession(t, t.Context(), waiter("other"))
	up(t, other, "other")
	s, dir := startSession(t, t.Context(), waiter("left")+" & nohup "+waiter("nohup")+" & "+
		"perl -e 'setpgrp; exec @ARGV' "+waiter("moved")+" & until [ -e go ]; do sleep 0.01; done")
	for _, name := range []string{"left", "nohup", "moved"} {
		up(t, dir, name)
	}
	s.Signal(syscall.SIGHUP)
	assert.True(t, liveGroups()[s.cmd.Process.Pid])
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go"), nil, 0o644))
	require.NoError(t, s.Close(), "not signalled while the command runs")

	Reap([]*Session{s})
	require.False(t, s.Reaped(), "something is left")
	s.Signal(syscall.SIGHUP)
	runsOn(t, dir, "nohup")
	runsOn(t, dir, "moved")
	runsOn(t, other, "other")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "left.stop"), nil, 0o644))
	assert.Eventually(t, func() bool { Reap([]*Session{s}); return s.Reaped() }, ended, soon)
	assert.False(t, exists(dir, "left.ended"), "it got the signal")
}

// However often Signal is called, each signal is sent once.
// (Each handler has a file handle of its own: HUP can interrupt INT's.)
func TestSession_SignalOnce(t *testing.T) {
	needs(t, "ps", "perl")
	s, dir := startSession(t, t.Context(), `perl -e '
		$SIG{$_} = sub { open my $f, ">>", "got"; print $f "$_[0] "; close $f } for qw(INT HUP);
		open F, ">", "left.up"; close F;
		for (1 .. 600) { last if -e "left.stop"; select undef, undef, undef, 0.1 }' &
		until [ -e left.up ]; do sleep 0.01; done`)
	up(t, dir, "left")
	require.NoError(t, s.Close())
	got := func() []string {
		b, _ := os.ReadFile(filepath.Join(dir, "got"))
		return strings.Fields(string(b))
	}
	for range 2 {
		s.Signal(syscall.SIGINT)
		s.Signal(syscall.SIGHUP)
		assert.Eventually(t, func() bool { return len(got()) >= 2 }, ended, soon)
	}
	time.Sleep(300 * time.Millisecond)
	assert.ElementsMatch(t, []string{"INT", "HUP"}, got())
}

// The command is reaped when nothing is left of it, and that ends the signals.
func TestSession_Reaped(t *testing.T) {
	needs(t, "ps")
	s, dir := startSession(t, t.Context(), waiter("left")+" &")
	up(t, dir, "left")
	require.NoError(t, s.Close())
	Reap([]*Session{s})
	pid := s.cmd.Process.Pid
	exited, _, err := waitExit(pid, syscall.WNOHANG)
	require.True(t, exited && err == nil, "kept while something is left: %v", err)
	runsOn(t, dir, "left")
	require.Eventually(t, func() bool { Reap([]*Session{s}); return s.Reaped() }, ended, soon)
	_, _, err = waitExit(pid, syscall.WNOHANG)
	assert.Equal(t, syscall.ECHILD, err)
	assert.False(t, signalLeft(pid, 0))
	s.Signal(syscall.SIGHUP)
	assert.Empty(t, s.told)
}

// A signal takes a child of this process that has exited and wasn't reaped.
func TestSignalLeft_TakesAnExitedChild(t *testing.T) {
	running := exec.Command("sleep", "60")
	OwnSession(running)
	require.NoError(t, running.Start())
	defer func() { _ = running.Process.Kill(); _ = running.Wait() }()
	reaped := exec.Command("true")
	OwnSession(reaped)
	require.NoError(t, reaped.Run())
	out, err := exec.Command("sh", "-c", "perl -e 'setpgrp; exec @ARGV' sleep 5 >/dev/null 2>&1 & echo $!").Output()
	require.NoError(t, err)
	other, err := strconv.Atoi(strings.TrimSpace(string(out)))
	require.NoError(t, err)

	for name, pid := range map[string]int{
		"one": 1, "zero": 0, "negative": -1, "the test's group": syscall.Getpgrp(), "itself": os.Getpid(), "parent": os.Getppid(),
		"still running": running.Process.Pid, "reaped": reaped.Process.Pid, "not a child": other, "no process": 99999999,
	} {
		assert.False(t, signalLeft(pid, 0), "%s (%d)", name, pid)
	}
}

// Without a ps that answers, nothing is kept, and nothing signalled.
func TestSession_NoPs(t *testing.T) {
	s, dir := startSession(t, t.Context(), waiter("left")+" &")
	up(t, dir, "left")
	require.NoError(t, s.Close())
	path := os.Getenv("PATH")
	t.Setenv("PATH", t.TempDir())
	Reap([]*Session{s})
	t.Setenv("PATH", path)
	require.True(t, s.Reaped())
	s.Signal(syscall.SIGHUP)
	runsOn(t, dir, "left")
}
