package api

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/chronologos/lightjj/testutil"
)

// A run that came to its own end under a cancel stays one that finished when its
// output ended too, however long the stream then takes for its last frame; if
// something still holds the output, the stream is freed.
func TestCancelRun_Finished(t *testing.T) {
	for _, outputEnds := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			run := newAliasRun()
			aborted := false
			run.abort = func() { aborted = true }
			mock := testutil.NewMockRunner(t)
			mock.Expect([]string{"sh", "-c", stopAliasScript, "sh", run.id}).SetOutput([]byte(aliasFinished + "\n"))
			defer mock.Verify()
			s := NewServer(mock, "")
			s.cancelRun(run)
			if outputEnds {
				run.end()
				s.Runner = testutil.NewMockRunner(t) // too late to cancel: no command may run
				s.cancelRun(run)
			}
			time.Sleep(finishedGrace + time.Second)
			synctest.Wait()
			assert.Equal(t, !outputEnds, aborted)
			code, _ := run.failure("")
			if outputEnds {
				assert.NoError(t, run.stopped())
				assert.Empty(t, code)
			} else {
				assert.Error(t, run.stopped())
				assert.Equal(t, codeAliasNotStopped, code)
			}
		})
	}
}
