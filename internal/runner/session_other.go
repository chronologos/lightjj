//go:build !darwin && (!linux || mips || mipsle || mips64 || mips64le)

package runner

import "syscall"

// Here a command is reaped as it exits, and what it left running goes on. Windows
// has no process groups of this kind anyway.

func awaitExit(int) (how error, ok bool) { return nil, false }

func signalLeft(int, syscall.Signal) bool { return false }

func liveGroups() map[int]bool { return nil }
