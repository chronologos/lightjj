package runner

import (
	"io"
	"os/exec"
	"slices"
	"sync"
	"syscall"
)

// Session is a command that StreamSession started in a session of its own
// (OwnSession), and with it the programs that the command leaves running: they
// are in its process group, unless they moved to another.
//
// The command's process id is the group's too. So the command isn't reaped when it
// exits, but only when nothing is left in the group (Reap): until then it stays a
// zombie, which keeps that id taken.
type Session struct {
	out io.ReadCloser
	cmd *exec.Cmd

	once sync.Once
	err  error

	mu     sync.Mutex // held over a signal too, so that Reap waits for it
	reaped bool
	told   []syscall.Signal // the signals sent
}

func (s *Session) Read(p []byte) (int, error) { return s.out.Read(p) }

// Close waits for the command and returns its exit error, as StreamCombined's
// does, but leaves it to Reap to free its process id. Idempotent.
func (s *Session) Close() error {
	s.once.Do(func() {
		_ = s.out.Close()
		var ok bool
		if s.err, ok = awaitExit(s.cmd.Process.Pid); !ok {
			s.mu.Lock()
			defer s.mu.Unlock()
			s.err = s.cmd.Wait()
			s.reaped = true
		}
	})
	return s.err
}

// Reap frees the process ids of those sessions that have nothing left running
// (Reaped). Each must have been closed.
func Reap(sessions []*Session) {
	live := liveGroups()
	for _, s := range sessions {
		s.mu.Lock()
		if !s.reaped && !live[s.cmd.Process.Pid] {
			_ = s.cmd.Wait() // Close has its result
			s.reaped = true
		}
		s.mu.Unlock()
	}
}

func (s *Session) Reaped() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reaped
}

// Signal sends sig to what the command left running, as a terminal does to the
// process group in its foreground. It does nothing while the command itself still
// runs, once nothing is left (Reap), and when sig was sent before.
func (s *Session) Signal(sig syscall.Signal) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reaped || slices.Contains(s.told, sig) {
		return
	}
	if signalLeft(s.cmd.Process.Pid, sig) {
		s.told = append(s.told, sig)
	}
}
