//go:build !windows

package runner

import (
	"os/exec"
	"syscall"
)

// OwnSession starts cmd in a session of its own, and so in a process group of
// its own: a Ctrl-C at lightjj's terminal (SIGINT to that terminal's group)
// doesn't reach it, nor does closing that terminal, and it has none to ask anything on.
func OwnSession(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
