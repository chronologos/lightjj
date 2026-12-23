package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/chronologos/lightjj/internal/jj"
	"github.com/chronologos/lightjj/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// routeTakesNoOperand lists every route that changes something but sends jj no
// revision it rewrites, builds on or lands on, so checkHidden has nothing to
// look at — or that sends one on purpose, with the reason.
var routeTakesNoOperand = map[string]string{
	// On purpose.
	"POST /api/abandon": "jj skips a hidden revision and says so, which is what was asked (TestCheckHidden)",

	// Act on @, which is never hidden.
	"POST /api/commit":     "@",
	"POST /api/snapshot":   "@",
	"POST /api/file-write": "@",

	// Names, not revisions.
	"POST /api/undo":                         "the last operation",
	"POST /api/op/undo":                      "an operation id",
	"POST /api/op/restore":                   "an operation id",
	"POST /api/bookmark/delete":              "a bookmark name",
	"POST /api/bookmark/forget":              "a bookmark name",
	"POST /api/bookmark/untrack":             "a bookmark and remote name: moves no bookmark",
	"POST /api/workspace/forget":             "a workspace name",
	"POST /api/workspace/rename":             "a workspace name",
	"POST /api/workspace/update-stale":       "the current workspace",
	"POST /api/workspace/update-stale-other": "a workspace name",
	"POST /api/alias":                        "an alias name: its revisions are the user's own config",
	"POST /api/alias/cancel":                 "the id of an alias run",
	"POST /api/git/fetch":                    "remotes and branches",
	"POST /api/index-paths":                  "no arguments",
	"POST /api/unlock-repo":                  "no arguments",

	// No jj command: lightjj's own files, the editor, or the UI.
	"POST /api/open-file":            "opens a working-copy file in the editor",
	"POST /api/config":               "config.json",
	"PATCH /api/config":              "config.json",
	"POST /api/config/raw":           "config.json",
	"POST /api/state/recent-actions": "state.json",
	"POST /api/annotations":          "review comments",
	"DELETE /api/annotations":        "review comments",
	"POST /api/doc-comments":         "doc comments",
	"DELETE /api/doc-comments":       "doc comments",
	"POST /api/doc-comments/batch":   "doc comments",
	"POST /api/navigate":             "moves the UI's cursor",
	"POST /api/focus":                "reports the UI's focus",
}

// Every route that changes something refuses a hidden commit (rewritten or
// abandoned) as each revision it rewrites, builds on or lands on, since jj
// would bring it back — or is in routeTakesNoOperand. A new route fails here
// until it is one or the other, so a request type with revisions but no
// operands(), or a hand-rolled handler that doesn't pass them to
// runMutationOn, can't skip checkHidden unnoticed. A route with several
// operands gets a row for each, by hand: the test enforces one per route, and
// can't see a revision field added to a request that already has a row.
func TestMutationRoutes_RefuseHiddenOperands(t *testing.T) {
	const hidden = "0123456789ab"
	const src = "kqrstuvwxyzk" // a change id: never looked at
	hiddenRow := []byte(`{"commit_id":"` + hidden + `","change_id":"kxyzwvutsrqp","hidden":true}` + "\n")
	// Routes whose look isn't checkHidden's (their rows' look is nil): what they
	// ask jj, and how they refuse.
	type ownLook struct {
		args    jj.CommandArgs
		refusal string
	}
	remoteTarget := ownLook{jj.RemoteBookmarkTargets("b", "origin", true),
		"b@origin is at " + hidden + ", a hidden commit (rewritten or abandoned), and jj would bring it back"}
	ownLooks := map[string]ownLook{
		"POST /api/bookmark/track":         remoteTarget,
		"POST /api/bookmark/set-to-remote": remoteTarget,
	}

	type row struct {
		route string
		body  any
		look  []string // what checkHidden asks jj about
	}
	rows := []row{
		{"POST /api/new", newRequest{Revisions: []string{src, hidden}}, []string{hidden}},
		{"POST /api/edit", editRequest{Revision: hidden}, []string{hidden}},
		{"POST /api/describe", describeRequest{Revision: hidden, Description: "d"}, []string{hidden}},
		{"POST /api/metaedit-change-id", metaeditChangeIdRequest{Revision: hidden}, []string{hidden}},
		{"POST /api/restore", restoreRequest{Revision: hidden, Files: []string{"f"}}, []string{hidden}},
		{"POST /api/restore-from", restoreFromRequest{From: src, To: hidden}, []string{hidden}},
		{"POST /api/restore-from", restoreFromRequest{From: src, To: hidden, OwnChanges: true}, []string{hidden}},
		{"POST /api/split", splitRequest{Revision: hidden, Files: []string{"f"}}, []string{hidden}},
		{"POST /api/split-hunks", hunkSpecRequest{Revision: hidden, Spec: json.RawMessage(`{"files":[]}`)}, []string{hidden}},
		{"POST /api/resolve", resolveRequest{Revision: hidden, File: "f", Tool: ":ours"}, []string{hidden}},
		{"POST /api/merge-resolve", mergeResolveRequest{Revision: hidden, Path: "f", Content: "x\n"}, []string{hidden}},
		{"POST /api/workspace/add", workspaceAddRequest{Name: "ws", Revision: hidden}, []string{hidden}},
		{"POST /api/bookmark/set", bookmarkRevisionRequest{Revision: hidden, Name: "b"}, []string{hidden}},
		{"POST /api/bookmark/move", bookmarkRevisionRequest{Revision: hidden, Name: "b"}, []string{hidden}},
		{"POST /api/bookmark/advance", bookmarkRevisionRequest{Revision: hidden, Name: "b"}, []string{hidden}},
		// The revision a --change puts its push bookmark on.
		{"POST /api/git/push", gitFlagsRequest{Flags: []string{"--change", hidden, "--remote", "origin"}}, []string{hidden}},
		// The remote bookmark's target, where the local one lands (checkRemoteTarget).
		{"POST /api/bookmark/track", bookmarkRemoteRequest{Name: "b", Remote: "origin"}, nil},
		{"POST /api/bookmark/set-to-remote", bookmarkRemoteRequest{Name: "b", Remote: "origin"}, nil},
		// Sources, a destination, several destinations.
		{"POST /api/rebase", rebaseRequest{Revisions: []string{"01234567", src}, Destination: "kmnopqrstuvw", SourceMode: "-s"}, []string{"01234567"}},
		{"POST /api/rebase", rebaseRequest{Revisions: []string{src}, Destination: hidden}, []string{hidden}},
		{"POST /api/rebase", rebaseRequest{Revisions: []string{src}, Destinations: []string{"kmnopqrstuvw", "01234567"}}, []string{"01234567"}},
		{"POST /api/squash", squashRequest{Revisions: []string{hidden}, Destination: "@"}, []string{hidden, "@"}},
		{"POST /api/squash", squashRequest{Revisions: []string{src}, Destination: "01234567"}, []string{"01234567"}},
	}

	// Local mode with a binary to run, so split-hunks, merge-resolve and
	// workspace add get as far as the look instead of refusing the mode.
	newServer := func(runner *testutil.MockRunner) *Server {
		runner.Allow(jj.CurrentOpId()).SetOutput([]byte("abc123"))
		runner.Allow(jj.Version()).SetOutput([]byte("jj 0.40.0"))
		srv := NewServer(runner, t.TempDir())
		srv.SelfBinary = "/nonexistent/lightjj"
		return srv
	}

	routes := newServer(testutil.NewMockRunner(t)).apiRoutes
	for _, route := range routes {
		if strings.HasPrefix(route, http.MethodGet+" ") {
			continue // reads
		}
		_, exempt := routeTakesNoOperand[route]
		checked := slices.ContainsFunc(rows, func(r row) bool { return r.route == route })
		assert.True(t, checked || exempt,
			"new route %s: if it takes a revision it rewrites, builds on or lands on, declare it (operands(), or runMutationOn) and add a row here; otherwise list it in routeTakesNoOperand, saying why", route)
		assert.False(t, checked && exempt, "%s has rows here and is in routeTakesNoOperand", route)
	}
	for route := range routeTakesNoOperand {
		assert.Contains(t, routes, route, "routeTakesNoOperand lists a route routes() doesn't register")
	}

	for _, row := range rows {
		require.Contains(t, routes, row.route)
		method, path, _ := strings.Cut(row.route, " ")
		t.Run(row.route, func(t *testing.T) {
			runner := testutil.NewMockRunner(t)
			look, refusal := jj.HiddenAmong(row.look, true), hidden+" is a hidden commit (rewritten or abandoned), and jj would bring it back"
			if own, ok := ownLooks[row.route]; ok {
				require.Nil(t, row.look, "%s asks its own look (ownLooks)", row.route)
				look, refusal = own.args, own.refusal
			}
			runner.Expect(look).SetOutput(hiddenRow)
			srv := newServer(runner)
			body, err := json.Marshal(row.body)
			require.NoError(t, err)
			req := jsonPost(path, body)
			req.Method = method
			w := httptest.NewRecorder()
			srv.Mux.ServeHTTP(w, req)
			runner.Verify() // the look ran, and nothing after it
			require.Equal(t, http.StatusConflict, w.Code, "%s %s: %s", row.route, body, w.Body.String())
			var m map[string]string
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &m))
			assert.Equal(t, codeHiddenRevision, m["code"])
			assert.Equal(t, refusal, m["error"])
		})
	}
}
