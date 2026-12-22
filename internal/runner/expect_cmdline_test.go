package runner

import (
	"math/rand"
	"strings"
	"testing"

	"github.com/chronologos/lightjj/internal/jj"
	"github.com/stretchr/testify/assert"
)

// windowsCmdLineMax is the most characters CreateProcess takes for a whole
// command line, its terminating NUL included.
const windowsCmdLineMax = 32767

// windowsCmdLineLen is the length of the command line os/exec builds from argv
// on Windows (syscall.makeCmdLine: each argument through EscapeArg, joined by
// spaces). It rounds up where EscapeArg is shorter: an argument with a quote
// but no space or tab isn't wrapped in quotes there, and its trailing
// backslashes aren't doubled.
func windowsCmdLineLen(argv []string) int {
	n := len(argv) - 1 // the spaces between arguments
	for _, a := range argv {
		if a != "" && !strings.ContainsAny(a, " \t\"") {
			n += len(a)
			continue
		}
		n += 2 // the quotes around it
		slashes := 0
		for i := 0; i < len(a); i++ {
			switch a[i] {
			case '\\':
				slashes++
			case '"':
				n += slashes + 1 // the backslashes before it doubled, and its own
				slashes = 0
			default:
				slashes = 0
			}
			n++
		}
		n += slashes // trailing backslashes doubled before the closing quote
	}
	return n
}

// The X-JJ-Expect check splits a header into jj calls of at most
// jj.ExpectRevsetBudget bytes of revset each, so that every call fits a
// Windows command line. In SSH mode the whole jj command is one argument of
// ssh, and remoteCommand writes each ( ) | & ' of the revset, and the run of
// digits right after one, as four-byte escapes: every batch of a full header
// must still fit there, and in local mode.
func TestExpectationBatchesFitWindowsCommandLine(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	id := func(alphabet string) string {
		b := make([]byte, 12) // the log's short ids
		for i := range b {
			b[i] = alphabet[rnd.Intn(len(alphabet))]
		}
		return string(b)
	}
	const hex, changeAlphabet = "0123456789abcdef", "klmnopqrstuvwxyz"
	repo := "/home/someone/" + strings.Repeat("src/", 20) + "a-repository"
	ssh := NewSSHRunner("someone@a-host-name.example.com", repo)
	local := &LocalRunner{Binary: "jj"}
	longPath := `C:\Users\someone\AppData\Local\` + strings.Repeat(`Programs\`, 20)

	for _, tc := range []struct {
		name string
		rev  func() string
	}{
		// A divergent row is named by its commit id, whose digits escape most.
		{"commit-id operands", func() string { return id(hex) }},
		{"change-id operands", func() string { return id(changeAlphabet) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expected := make([]jj.Expectation, 1000) // the api's maxExpect
			for i := range expected {
				expected[i] = jj.Expectation{Rev: tc.rev(), CommitId: id(hex)}
			}
			batches := jj.BatchExpectations(expected, jj.ExpectRevsetBudget)
			assert.Greater(t, len(batches), 1)
			for _, batch := range batches {
				args := jj.ExpectedIdentities(batch)
				// The first batch's command line, which holds the snapshot too.
				sshArgv := append([]string{longPath + `OpenSSH\ssh.exe`}, ssh.sshArgv(ssh.runAfterScript(jj.DebugSnapshot(), args))...)
				assert.Less(t, windowsCmdLineLen(sshArgv), windowsCmdLineMax, "SSH mode")
				localArgv := append([]string{longPath + `jj\jj.exe`}, local.prependJJFlags(args)...)
				assert.Less(t, windowsCmdLineLen(localArgv), windowsCmdLineMax, "local mode")
			}
		})
	}
}
