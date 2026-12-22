package runner

import "os/exec"

// OwnSession does nothing on Windows, which has no sessions of this kind: what
// lightjj starts outlives it there all the same, and Ctrl-C goes to one process.
func OwnSession(_ *exec.Cmd) {}
