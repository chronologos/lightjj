package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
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

// stopAliasTimeout bounds stopAlias: the script's own 14 s (stopAliasScript:
// late), and a round trip
// to a remote that may not answer.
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
// something didn't end. locks are the Git lock files that are there afterwards.
func (s *Server) stopAlias(id string) (locks string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), stopAliasTimeout)
	defer cancel()
	out, err := s.Runner.RunRaw(ctx, []string{"sh", "-c", stopAliasScript, "sh", id})
	return strings.TrimSpace(string(out)), err
}

// stopAliasScript finds the processes whose command line holds the run's id
// (jj; in SSH mode also the login shell that started it, if it waits) and all
// their descendants, and ends them: jj and that shell at once, the rest on
// request, with two seconds before they are killed (git takes its lock files
// away, a script runs its trap). It exits 1 when some are still there after
// that (another user's, started through sudo). One that detached itself from
// its parent is not found, as Ctrl-C wouldn't reach it either. No process of
// the script's own holds the key and the id side by side, so it can't match
// itself.
//
//   - look lists them in $all: those of the last look that still run, and what
//     descends from them, also once jj has gone. So a process id that was freed
//     and given to another program isn't carried along. $own are the ones that
//     hold the id, and $moving says that some aren't stopped. A ps that fails
//     (no process left to start one) says nothing: all of them stay. The second
//     ps is busybox's, which has neither option. A zombie has ended.
//   - freeze stops them (as Ctrl-Z does) and looks again until nobody new turns
//     up: a process started between a look and the signal would outlive its
//     parent, and the run would be reported as cancelled. The look that counts
//     is one that began with all of them stopped ($was, the $moving of the look
//     before it, is empty), since one that is just starting another when the
//     signal comes finishes that first. One that can't be stopped ends the wait
//     after 20 looks or some seconds (late): locally the script is itself killed
//     after stopAliasTimeout, which must not find them frozen. The kill needs
//     all this as much as the request to end does: a parent that ignored the
//     request went on. What was stopped stays in $all whatever the last look
//     said, so that nothing is left frozen.
//   - $own is killed while it is frozen. jj handles the request to end in a
//     thread of its own (0.40, 0.48): woken up for it, it could still start the
//     alias's command, and a run that was only just starting sometimes missed
//     the request altogether. The others are woken before that, since the
//     system hangs up on stopped processes that lose their parent.
//   - But a Git lock file outlives the jj that took it, and then every jj
//     command that needs the lock fails until someone deletes the file. So
//     while there is one (locks), jj goes on for a moment at a time, until it
//     has let go of it. It isn't asked to end meanwhile, so it can't be gone
//     before what it starts is seen. If the file is still there after some three
//     seconds, jj is asked to end, for from 0.44 on it then deletes its own,
//     nearly always. The file may also be another program's. One that is there
//     at the end is printed, for the page to say so. What a killed jj leaves
//     otherwise is temporary files.
//   - A jj that has something running under it ($rest) isn't woken for a lock:
//     it waits for the alias's command and holds none itself. That command may
//     end with 0 when asked to, which a woken jj would pass on, so that the run
//     would be reported as a success.
//   - Only $jj is woken for that, not a login shell that waits for it, which
//     holds the id too: fish takes a stopped jj for one that is done, and ends
//     with 0, so that the run would be reported as a success.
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
own=
jj=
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
  moving=1
  eval "$({ ps -A -ww -o pid= -o ppid= -o stat= -o args= 2>/dev/null || ps -o pid,ppid,stat,args; } |
  awk -v id="$id" -v known="$all" '
BEGIN { n = split(known, k, " "); for (i = 1; i <= n; i++) ours[k[i]] = 1 }
$1 ~ /^[0-9]+$/ { seen = 1 }
$1 ~ /^[0-9]+$/ && $3 !~ /^Z/ {
  up[$1] = $2
  if ($3 !~ /^T/) running[$1] = 1
  if (index($0, "` + jj.AliasRunKey + `=" id)) { ours[$1] = 1; own = own $1 " "; shell[$2] = 1 }
  if ($1 in ours) all = all $1 " "
}
END {
  if (!seen) exit
  do {
    more = 0
    for (p in up) if (!(p in ours) && (up[p] in ours)) { ours[p] = 1; all = all p " "; more = 1 }
  } while (more)
  for (p in running) if (p in ours) moving = 1
  n = split(own, k, " ")
  for (i = 1; i <= n; i++) if (!(k[i] in shell)) jj = jj k[i] " "
  printf "all=\"%s\" own=\"%s\" jj=\"%s\" moving=%s", all, own, jj, moving
}')"
}
freeze() {
  held=' '
  was=1
  n=0
  while :; do
    new=
    for p in $all; do case $held in *" $p "*) ;; *) new="$new$p " ;; esac; done
    [ -n "$new$was" ] || break
    held=$held$new
    if [ $n -ge 20 ] || late $1; then break; fi
    kill -STOP $held 2>/dev/null
    was=$moving
    look
    n=$((n + 1))
  done
  all=$held
}
gone() {
  i=0
  while look; [ -n "$all" ]; do
    if [ $i -ge $1 ] || late $2; then return 1; fi
    sleep 0.1
    i=$((i + 1))
  done
}
i=0
while look; [ -z "$all" ]; do
  if [ $i -ge 5 ] || late 3; then echo 'no process of the alias run found' >&2; exit 1; fi
  sleep 0.2
  i=$((i + 1))
done
asked=' '
i=0
while :; do
  freeze 8
  rest=
  new=
  for p in $all; do case " $own" in *" $p "*) ;; *)
    rest="$rest$p "
    case $asked in *" $p "*) ;; *) new="$new$p " ;; esac
  esac; done
  kill -TERM $new 2>/dev/null
  kill -CONT $rest 2>/dev/null
  asked=$asked$new
  if [ -z "$own" ] || [ -n "$rest" ] || [ -z "$(locks)" ]; then break; fi
  kill -CONT $jj 2>/dev/null
  if [ $i -ge 20 ] || late 7; then
    kill -TERM $jj 2>/dev/null
    gone 5 8
    break
  fi
  sleep 0.1
  i=$((i + 1))
done
kill -KILL $own 2>/dev/null
if ! gone 20 10; then
  freeze 12
  kill -KILL $all 2>/dev/null
  gone 10 14 || { echo "still running: $all" >&2; exit 1; }
fi
locks
exit 0`
