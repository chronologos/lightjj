package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/chronologos/lightjj/internal/jj"
)

// An alias can run anything, so one can wait for good: on an editor its script
// opens, a prompt, a server that doesn't answer. Nobody is at its terminal, so
// the page offers Cancel, which is Ctrl-C there: it stops the alias and
// everything the alias started, on the machine jj runs on.

// aliasRun is an alias run in progress (Server.aliasRuns).
type aliasRun struct {
	id    string
	abort context.CancelFunc // set by stream before the run is listed

	mu        sync.Mutex // held while a cancel is at work, so the stream reports how that went
	cancelled bool
	unstopped bool   // cancelled, but stopAlias couldn't end all of it
	locks     string // Git lock files that were still there after the cancel, one per line
}

// Codes on a failed alias run's done frame.
const (
	codeAliasCancelled  = "alias_cancelled"   // handleCancelAlias stopped it
	codeAliasNotStopped = "alias_not_stopped" // it stopped waiting, but some of it may still run
	codeAliasLeftLock   = "alias_left_lock"   // cancelled, and a Git lock file is there: its path is the output's last line
	codeNeedsEditor     = "needs_editor"      // jj wanted an editor, and got jj.NoEditor
)

// codeNotRunning answers a cancel for a run that has ended.
const codeNotRunning = "not_running"

// stopAliasTimeout bounds stopAlias: the script's own 12 s (stopAliasScript:
// late), and a round trip to a remote that may not answer.
const stopAliasTimeout = 20 * time.Second

func newAliasRun() *aliasRun {
	b := make([]byte, 16)
	_, _ = rand.Read(b)                               // never fails (crypto/rand)
	return &aliasRun{id: "r" + hex.EncodeToString(b)} // a letter first: jj reads the value as TOML
}

// failure is the code for the run's failure, "" for one of its own making, and
// its output, with what the cancel has to add to it.
func (a *aliasRun) failure(output string) (code, text string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case a.unstopped:
		return codeAliasNotStopped, output
	case a.cancelled && a.locks != "":
		return codeAliasLeftLock, strings.TrimSuffix(output, "\n") + "\n" + a.locks
	case a.cancelled:
		return codeAliasCancelled, output
	case strings.Contains(output, jj.NoEditor):
		return codeNeedsEditor, output
	}
	return "", output
}

// stopped is an error once a cancel has asked the run to end: a script can end
// with 0 then, and jj pass that on, but the run was cancelled all the same.
func (a *aliasRun) stopped() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cancelled {
		return errors.New("cancelled")
	}
	return nil
}

type cancelAliasRequest struct {
	Run string `json:"run"`
}

// handleCancelAlias stops an alias run and answers once that is done; the run's
// own stream reports how it ended.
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
	run.mu.Lock()
	defer run.mu.Unlock()
	if !run.cancelled || run.unstopped { // else a second press, with nothing left to find
		locks, err := s.stopAlias(run.id)
		if locks == aliasFinished { // the stream reports what it came to
			s.writeJSON(w, r, http.StatusOK, map[string]string{})
			return
		}
		if err != nil {
			log.Printf("cancel alias: %v", err)
		}
		run.cancelled, run.unstopped, run.locks = true, err != nil, locks
		run.abort()
	}
	s.writeJSON(w, r, http.StatusOK, map[string]string{})
}

// stopAlias ends the run's processes where they run. Cancelling the stream's
// context isn't enough: locally it kills jj and leaves what jj started (an
// editor, a script), and in SSH mode it kills the local ssh, which the remote
// jj doesn't notice. So it goes first, while jj still leads to the rest, and
// the caller cancels the context after it: that alone stops jj where the
// script can't run (Windows has no sh). An error means that some of the run
// may still be there: the script didn't run, the connection failed, it found
// nothing to stop (jj has exited, leaving a process that holds its output), or
// something didn't end. locks are the Git lock files that are there afterwards,
// or aliasFinished.
func (s *Server) stopAlias(id string) (locks string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), stopAliasTimeout)
	defer cancel()
	out, err := s.Runner.RunRaw(ctx, []string{"sh", "-c", stopAliasScript, "sh", id})
	return strings.TrimSpace(string(out)), err
}

// aliasFinished is what stopAliasScript prints for a run that came to its own end
// while it was given time to (a Git lock), and so was never asked to.
const aliasFinished = "finished"

// stopAliasScript ends the run as Ctrl-C does in a terminal: by its process
// group, which the system signals as a whole, so that nothing the run is just
// starting is missed. An alias has a group of its own (runner.StreamSession;
// over SSH, sshd makes one), led by a process whose command line holds the
// run's id: jj or, in SSH mode, the login shell that waits for it. What moved to
// another group is found by its parent, as is everything where the run has no
// group of its own. One that left both is not found, as Ctrl-C wouldn't reach it
// either. No process of the script's own holds the key and the id side by side,
// so it can't match itself.
//
//   - look lists the run's processes in $all: $rest are the ones that don't hold
//     its id, $single the ones outside its group. Those stay in the list while
//     they run ($known), also once their parent has gone, each with the group it
//     was in: an id that was given to another program comes with another one. The
//     run's group counts only while it has a member, for its number can be
//     another's after that. A ps that fails (no process left to start one) says
//     nothing: all of them stay. The second ps is busybox's, which has neither
//     option. A zombie has ended.
//   - All are asked to end (TERM) at once, and what is there after two seconds is
//     killed: git takes its lock files away, a script runs its trap. The script
//     exits 1 when some are still there after that (another user's, started
//     through sudo).
//   - A Git lock file outlives a jj that ends while it holds it (from 0.44 on it
//     nearly always deletes its own), and then every jj command that needs the
//     lock fails until someone deletes the file. So while there is one (locks)
//     and jj has nothing running under it, whose lock it would be, jj gets three
//     seconds to let go of it. The file may also be another program's. One that
//     is there at the end is printed, for the page to say so.
//   - locks looks where jj's repository says that Git's is, which also holds in
//     a secondary workspace and where .git is a file: the locks jj takes there
//     are on the index and HEAD of this workspace's own git dir, and on the
//     config, HEAD and refs that all workspaces share. Another workspace's
//     index lock is not looked for: it never blocks this one, and a live command
//     may hold it (handleUnlockRepo).
//   - It looks for a second before it gives up: in SSH mode a run that has just
//     started may not be there yet.
const stopAliasScript = `id=$1
all=
known=
group=
CDPATH=
t0=$(date +%s)
late() { [ $(($(date +%s) - t0)) -ge $1 ]; }
locks() (
  own=$(pwd)/.git
  [ -f "$own" ] && own=$(sed -n 's/^gitdir: //p' "$own")
  [ -d "$own" ] && own=$(cd "$own" && pwd)
  cd .jj || exit
  r=repo
  [ -f repo ] && r=$(cat repo)
  cd "$r/store" && g=$(cat git_target) || exit
  if [ -f "$g" ]; then cd "${g%/*}" && g=$(sed -n 's/^gitdir: //p' "${g##*/}") || exit; fi
  cd "$g" || exit
  [ -f commondir ] && { cd "$(cat commondir)" || exit; }
  g=$(pwd)
  find "$own/index.lock" "$own/HEAD.lock" "$g/HEAD.lock" "$g/config.lock" "$g/packed-refs.lock" "$g/refs" -name '*.lock' | sort -u
) 2>/dev/null
look() {
  eval "$({ ps -A -ww -o pid= -o ppid= -o pgid= -o stat= -o args= 2>/dev/null || ps -o pid,ppid,pgid,stat,args; } |
  awk -v id="$id" -v known="$known" -v group="$group" '
BEGIN { n = split(known, k, " "); for (i = 1; i <= n; i++) was[k[i]] = 1; known = "" }
$1 ~ /^[0-9]+$/ { seen = 1 }
$1 ~ /^[0-9]+$/ && $4 !~ /^Z/ {
  up[$1] = $2
  of[$1] = $3
  if (($1 ":" $3) in was) ours[$1] = 1
  if (index($0, "` + jj.AliasRunKey + `=" id)) holds[$1] = ours[$1] = 1
}
END {
  if (!seen) exit
  for (p in holds) if (of[p] > 1 && (of[p] in holds)) group = of[p]
  for (p in up) if (group != "" && of[p] == group) { ours[p] = 1; members = 1 }
  if (!members) group = ""
  do {
    more = 0
    for (p in up) if (!(p in ours) && (up[p] in ours)) more = ours[p] = 1
  } while (more)
  for (p in up) if (p in ours) {
    all = all p " "
    if (!(p in holds)) rest = rest p " "
    if (group == "" || of[p] != group) { single = single p " "; known = known p ":" of[p] " " }
  }
  printf "all=\"%s\" rest=\"%s\" single=\"%s\" known=\"%s\" group=\"%s\"", all, rest, single, known, group
}')"
}
signal() { kill -s $1 -- ${group:+-$group} $single 2>/dev/null; }
i=0
while look; [ -z "$all" ]; do
  if [ $i -ge 5 ] || late 3; then echo 'no process of the alias run found' >&2; exit 1; fi
  sleep 0.2
  i=$((i + 1))
done
i=0
while [ -n "$all" ] && [ -z "$rest" ] && [ $i -lt 30 ] && ! late 6 && [ -n "$(locks)" ]; do
  sleep 0.1
  look
  i=$((i + 1))
done
if [ -z "$all" ]; then echo ` + aliasFinished + `; exit; fi
signal TERM
i=0
while look; [ -n "$all" ]; do
  if [ $i -ge 30 ] || late 12; then echo "still running: $all" >&2; exit 1; fi
  [ $i -lt 20 ] || signal KILL
  sleep 0.1
  i=$((i + 1))
done
locks
exit 0`
