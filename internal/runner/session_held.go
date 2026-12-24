//go:build darwin || (linux && !mips && !mipsle && !mips64 && !mips64le)

package runner

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// waitExit is waitid(2) for the child pid, without reaping it: whether it has
// exited, and how (nil for status 0; the texts are os.ProcessState's). An error
// means that pid isn't a child of this process waiting to be reaped.
func waitExit(pid, options int) (exited bool, how error, err error) {
	const pPid = 1           // P_PID
	var info [32]int32       // siginfo_t: 128 bytes on Linux, 104 on macOS
	const code, field = 2, 5 // si_code; si_status
	for {
		_, _, errno := syscall.Syscall6(syscall.SYS_WAITID, pPid, uintptr(pid), uintptr(unsafe.Pointer(&info)),
			uintptr(syscall.WEXITED|syscall.WNOWAIT|options), 0, 0)
		if errno == syscall.EINTR {
			continue
		}
		if errno != 0 {
			return false, nil, errno
		}
		break
	}
	status := info[field]
	if runtime.GOOS == "linux" && unsafe.Sizeof(uintptr(0)) == 8 {
		status = info[field+1] // the union after si_code is aligned to 8 bytes
	}
	switch info[code] {
	case 1: // CLD_EXITED
		if status != 0 {
			how = fmt.Errorf("exit status %d", status)
		}
		return true, how, nil
	case 2, 3: // CLD_KILLED, CLD_DUMPED
		return true, errors.New("signal: " + syscall.Signal(status).String()), nil
	}
	return false, nil, nil // WNOHANG, or macOS telling of a stop (golang/go#19314)
}

// awaitExit waits until the child pid has exited, and leaves it to be reaped. ok
// is false when the system can't do that.
func awaitExit(pid int) (how error, ok bool) {
	for {
		exited, how, err := waitExit(pid, 0)
		if err != nil {
			return nil, false
		}
		if exited {
			return how, true
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// signalLeft sends sig to the process group of leader, a child of this process that
// has exited and not been reaped, and reports whether it did. It asks the system
// for that each time, right before, whatever the caller knows.
func signalLeft(leader int, sig syscall.Signal) bool {
	if leader <= 1 || leader == syscall.Getpgrp() {
		return false // no child's group
	}
	if exited, _, err := waitExit(leader, syscall.WNOHANG); err != nil || !exited {
		return false
	}
	_ = syscall.Kill(-leader, sig) // fails when all of it has ended
	return true
}

// liveGroups are the process groups in which something runs: a zombie has ended.
// Empty when ps can't say (the second one is busybox's, without the options): what
// is left then goes on, rather than one zombie staying for each command.
func liveGroups() map[int]bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-A", "-o", "pgid=", "-o", "stat=").Output()
	if err != nil {
		out, _ = exec.CommandContext(ctx, "ps", "-o", "pgid,stat").Output()
	}
	groups := map[int]bool{}
	for line := range strings.Lines(string(out)) {
		f := strings.Fields(line)
		if len(f) != 2 || strings.HasPrefix(f[1], "Z") {
			continue
		}
		if pgid, err := strconv.Atoi(f[0]); err == nil {
			groups[pgid] = true
		}
	}
	return groups
}
