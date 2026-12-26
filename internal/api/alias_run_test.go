package api

import (
	"context"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/chronologos/lightjj/internal/jj"
	"github.com/chronologos/lightjj/internal/runner"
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

// lateOpId is a runner whose alias prints a line and ends, and whose look at the
// newest operation, which the stream takes after that, runs atOpId.
type lateOpId struct {
	runner.CommandRunner
	atOpId func()
}

func (r lateOpId) StreamCombined(context.Context, []string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("out\n")), nil
}

func (r lateOpId) Run(context.Context, []string) ([]byte, error) {
	r.atOpId()
	return []byte("op"), nil
}

// A cancel that comes when the run's output has ended, but before its last frame,
// has nothing to stop: the run is still listed, and reported as done.
func TestStream_CancelAfterOutput(t *testing.T) {
	mock := testutil.NewMockRunner(t) // the script that ends an alias may not run
	run := newAliasRun()
	var s *Server
	listed := false
	s = NewServer(lateOpId{mock, func() {
		if got := s.aliasRuns.get(run.id); got != nil {
			listed = true
			s.cancelRun(got)
		}
	}}, "")
	w := httptest.NewRecorder()
	s.stream(w, jsonPost("/api/alias", nil), jj.RunAlias("a", run.id), nil, run)
	assert.True(t, listed)
	assert.Contains(t, w.Body.String(), `"output":"out"`)
	assert.NotContains(t, w.Body.String(), "error")
	assert.Nil(t, s.aliasRuns.get(run.id))
}
