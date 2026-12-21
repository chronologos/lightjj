package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/chronologos/lightjj/internal/jj"
)

// An alias can run anything, so one can wait for good: on an editor its script
// opens, a prompt, a server that doesn't answer. Nobody is at its terminal, so
// the page offers Cancel, which is Ctrl-C there: it stops the alias and
// everything the alias started, on the machine jj runs on.

// aliasRun is an alias run in progress (Server.aliasRuns).
type aliasRun struct {
	id        string
	abort     context.CancelFunc // set by stream before the run is listed
	cancelled atomic.Bool
	unstopped atomic.Bool // cancelled, but stopAlias couldn't tell its processes to end
}

// Codes on a failed alias run's done frame.
const (
	codeAliasCancelled  = "alias_cancelled"   // handleCancelAlias stopped it
	codeAliasNotStopped = "alias_not_stopped" // it stopped waiting, but some of it may still run
	codeNeedsEditor     = "needs_editor"      // jj wanted an editor, and got jj.NoEditor
)

// codeNotRunning answers a cancel for a run that has ended.
const codeNotRunning = "not_running"

// stopAliasTimeout bounds stopAlias: the script's own 3 s, and a round trip
// to a remote that may not answer.
const stopAliasTimeout = 15 * time.Second

func newAliasRun() *aliasRun {
	b := make([]byte, 16)
	_, _ = rand.Read(b)                               // never fails (crypto/rand)
	return &aliasRun{id: "r" + hex.EncodeToString(b)} // a letter first: jj reads the value as TOML
}

// errorCode is the code for the run's failure, "" for one of its own making.
func (a *aliasRun) errorCode(output string) string {
	switch {
	case a.unstopped.Load():
		return codeAliasNotStopped
	case a.cancelled.Load():
		return codeAliasCancelled
	case strings.Contains(output, jj.NoEditor):
		return codeNeedsEditor
	}
	return ""
}

type cancelAliasRequest struct {
	Run string `json:"run"`
}

// handleCancelAlias stops an alias run and answers once it has been told to
// stop; the run's own stream reports how it ended.
func (s *Server) handleCancelAlias(w http.ResponseWriter, r *http.Request) {
	var req cancelAliasRequest
	if err := decodeBody(w, r, &req); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Run == "" {
		s.writeError(w, http.StatusBadRequest, "run is required")
		return
	}
	v, ok := s.aliasRuns.Load(req.Run)
	if !ok {
		writeJSONErrorCode(w, http.StatusNotFound, codeNotRunning, "that alias is not running")
		return
	}
	run := v.(*aliasRun)
	run.cancelled.Store(true)
	if err := s.stopAlias(run.id); err != nil {
		log.Printf("cancel alias: %v", err)
		run.unstopped.Store(true)
	}
	run.abort()
	s.writeJSON(w, r, http.StatusOK, map[string]string{})
}

// stopAlias ends the run's processes where they run. Cancelling the stream's
// context isn't enough: locally it kills jj and leaves what jj started (an
// editor, a script), and in SSH mode it kills the local ssh, which the remote
// jj doesn't notice. So it goes first, while jj still leads to the rest, and
// the caller cancels the context after it: that alone stops jj where the
// script can't run (Windows has no sh). An error means that some of the run
// may still be there: the script didn't run, the connection failed, or it
// found nothing to stop (jj has exited, leaving a process that holds its output).
func (s *Server) stopAlias(id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), stopAliasTimeout)
	defer cancel()
	_, err := s.Runner.RunRaw(ctx, []string{"sh", "-c", stopAliasScript, "sh", id})
	return err
}

// stopAliasScript finds the processes whose command line holds the run's id
// (jj; in SSH mode also the login shell that started it, if it waits) and all
// their descendants, and asks them to end, then kills what is left after two
// seconds. One that detached itself from its parent is not found, as Ctrl-C
// wouldn't reach it either. No process of the script's own holds the key and
// the id side by side, so it can't match itself. The second ps is busybox's,
// which has neither option. It looks for a second before it gives up: in SSH
// mode a run that has just started may not be there yet.
const stopAliasScript = `find_run() { { ps -A -ww -o pid= -o ppid= -o args= 2>/dev/null || ps -o pid,ppid,args; } |
awk -v id="$1" '
{ up[$1] = $2; if (index($0, "` + jj.AliasRunKey + `=" id)) ours[$1] = 1 }
END {
  do { more = 0; for (p in up) if (!(p in ours) && (up[p] in ours)) { ours[p] = 1; more = 1 } } while (more)
  for (p in ours) printf "%s ", p
}'; }
i=0
while pids=$(find_run "$1"); [ -z "$pids" ]; do
  [ $i -lt 5 ] || { echo 'no process of the alias run found' >&2; exit 1; }
  sleep 0.2
  i=$((i + 1))
done
kill -TERM $pids 2>/dev/null
i=0
while [ $i -lt 20 ]; do
  left=
  for p in $pids; do kill -0 $p 2>/dev/null && left="$left $p"; done
  [ -n "$left" ] || exit 0
  sleep 0.1
  i=$((i + 1))
done
kill -KILL $left 2>/dev/null
exit 0`
