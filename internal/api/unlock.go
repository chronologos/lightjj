package api

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// handleUnlockRepo removes the stale index.lock a killed git or jj left behind,
// the common cause of a persistent poll/snapshot failure in a colocated repo.
//
// The lock is the one jj takes for THIS tab's workspace, <git dir>/index.lock,
// where the git dir is what the workspace's own .git names:
//
//   - a directory, in a colocated repo's primary workspace;
//   - a file, "gitdir: <primary>/.git/worktrees/<name>", in a secondary
//     workspace that jj made a git worktree (0.46 does, 0.45 doesn't; 0.48
//     still), or in a git worktree that jj was set up in, where jj 0.40 takes no
//     index.lock and a lock is git's own;
//   - missing, in any other workspace, where jj takes no index.lock.
//
// Another workspace's lock never blocks this one (tried on jj 0.40 through 0.46
// and 0.48), so it is left alone: a live command there may hold it.
//
// No part of the path comes from the request. `removed` in the answer says
// whether there was a lock to remove; none is still success (it may have gone
// since the poll that failed), but the client must not call it a removal.
func (s *Server) handleUnlockRepo(w http.ResponseWriter, r *http.Request) {
	if err := decodeBody(w, r, &struct{}{}); err != nil {
		s.writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var removed bool
	var err error
	if s.hasLocalFS() {
		removed, err = removeIndexLock(s.RepoDir)
	} else {
		var out []byte
		out, err = s.Runner.RunRaw(r.Context(), unlockArgv)
		// The last line: an rc file may print a banner before it.
		removed = bytes.HasSuffix(bytes.TrimSpace(out), []byte(unlockRemoved))
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Clear the failure state immediately so the UI unsticks. If the real
	// problem wasn't this lockfile, the next poll will re-trigger setPollFail
	// within one tick (same self-heal logic as clearStale).
	if s.Watcher != nil {
		s.Watcher.setPollFail("")
	}
	// The MutationResult envelope (empty output) plus `removed`.
	s.writeJSON(w, r, http.StatusOK, map[string]any{"output": "", "removed": removed})
}

// gitDirPrefix starts a .git file; git and jj accept no other form.
const gitDirPrefix = "gitdir: "

// removeIndexLock removes workspace's index.lock and reports whether there was
// one.
func removeIndexLock(workspace string) (bool, error) {
	gitDir := filepath.Join(workspace, ".git")
	info, err := os.Stat(gitDir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		data, err := os.ReadFile(gitDir)
		if err != nil {
			return false, err
		}
		target, ok := strings.CutPrefix(strings.TrimRight(string(data), "\r\n"), gitDirPrefix)
		if !ok || target == "" {
			return false, fmt.Errorf("%s names no git directory", gitDir)
		}
		gitDir = filepath.FromSlash(target)
		// Not filepath.Join, here and below: it drops `link/..` from the text,
		// where git follows the link first and so may mean another directory.
		if !filepath.IsAbs(gitDir) {
			gitDir = workspace + string(filepath.Separator) + gitDir
		}
	}
	err = os.Remove(gitDir + string(filepath.Separator) + "index.lock")
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// unlockRemoved is what unlockArgv prints when it removed a lock.
const unlockRemoved = "lightjj-lock-removed"

// unlockArgv is removeIndexLock for SSH mode, run in the remote workspace
// (RunRaw). It uses no git: one that finds no .git here would search the
// parent directories and answer with another repository's. rm goes without -f,
// which calls a lock that something else just removed a success of its own; it
// can't prompt, having no terminal.
var unlockArgv = []string{"sh", "-c", `LC_ALL=C
g=.git
if [ -f .git ]; then
g=$(cat .git) || exit 1
cr=$(printf '\r')
g=${g%"$cr"}
case $g in
"` + gitDirPrefix + `"?*) g=${g#"` + gitDirPrefix + `"} ;;
*) echo ".git names no git directory" >&2; exit 1 ;;
esac
fi
l=$g/index.lock
if [ ! -e "$l" ] && [ ! -L "$l" ]; then
[ ! -d "$g" ] || [ -x "$g" ] || { echo "cannot search the git directory" >&2; exit 1; }
exit 0
fi
rm -- "$l" && echo ` + unlockRemoved + ` && exit 0
[ ! -e "$l" ] && [ ! -L "$l" ]`}
