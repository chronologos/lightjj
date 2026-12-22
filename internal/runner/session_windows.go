package runner

import "os/exec"

// OwnSession does nothing on Windows, which has no sessions of this kind. What
// lightjj starts outlives it there all the same, but Ctrl-C in lightjj's console
// reaches every process attached to it.
func OwnSession(_ *exec.Cmd) {}
