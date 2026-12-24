//go:build integration && unix

package api

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The browser's second copy of a request, against the lightjj binary and real
// jj. The first copy's connection is broken as soon as its operation is in the
// repository (landed), or while jj still runs; then the same bytes arrive on
// another connection. Each must run once, and the copy must get the answer the
// page would have had.
func TestIntegrationOnce_DroppedConnection(t *testing.T) {
	type shape struct {
		name, path string
		body       func(id func(rev, template string) string) any
		expect     string // revision whose commit goes into X-JJ-Expect
		op         string // what its operation's description begins with
		since      string // written to a.txt by something else, once the operation has landed
	}
	for _, s := range []shape{
		{name: "new", path: "/api/new", op: "new empty commit",
			body: func(id func(string, string) string) any { return newRequest{Revisions: []string{id("@", "change_id")}} }},
		{name: "undo", path: "/api/undo", op: "undo",
			body: func(func(string, string) string) any { return struct{}{} }},
		{name: "squash", path: "/api/squash", op: "squash commits", expect: "@--",
			body: func(id func(string, string) string) any {
				return squashRequest{Revisions: []string{id("@--", "change_id")}, Destination: id("@---", "change_id")}
			}},
		{name: "commit", path: "/api/commit", op: "commit",
			body: func(func(string, string) string) any { return commitRequest{Message: "done"} }},
		{name: "describe", path: "/api/describe", op: "describe commit",
			body: func(id func(string, string) string) any {
				return describeRequest{Revision: id("@-", "change_id"), Description: "text", BaseCommitId: id("@-", "commit_id")}
			}},
		{name: "describe bound to its commit", path: "/api/describe", op: "describe commit", expect: "@-",
			body: func(id func(string, string) string) any {
				return describeRequest{Revision: id("@-", "commit_id"), Description: "text"}
			}},
		{name: "file save", path: "/api/file-write", op: "snapshot",
			body: func(id func(string, string) string) any {
				return fileWriteRequest{Path: "a.txt", Content: "saved\n", BaseCommitId: id("@", "commit_id")}
			}},
		// The page sends a save again itself (RequestOpts.again, api.ts), an
		// overwrite too: that must not write over what came since.
		{name: "file save over anything", path: "/api/file-write", op: "snapshot", since: "since\n",
			body: func(func(string, string) string) any { return fileWriteRequest{Path: "a.txt", Content: "saved\n"} }},
	} {
		for _, landed := range []bool{true, false} {
			name := s.name + ", still running"
			if landed {
				name = s.name + ", landed"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				r, jjExec := jjTestRepo(t)
				for _, m := range []string{"one", "two", "three"} {
					writeFile(t, r.RepoDir, "a.txt", m+"\n")
					jjExec("commit", "-m", m)
				}
				jjExec("new", "-m", "four")
				p := startLightjj(t, r.RepoDir, nil)
				id := func(rev, template string) string {
					return strings.TrimSpace(jjExec("log", "--no-graph", "--ignore-working-copy", "-r", rev, "-T", template+".short(12)"))
				}
				ops := func() []string {
					return strings.Split(strings.TrimSpace(jjExec("op", "log", "--no-graph", "--ignore-working-copy",
						"-T", `"- " ++ description.first_line() ++ "\n"`)), "\n")
				}
				body, err := json.Marshal(s.body(id))
				require.NoError(t, err)
				expect := ""
				if s.expect != "" {
					expect = "X-JJ-Expect: " + id(s.expect, "change_id") + "=" + id(s.expect, "commit_id") + "\r\n"
				}
				request := fmt.Sprintf("POST /tab/0%s HTTP/1.1\r\nHost: localhost\r\nContent-Type: application/json\r\n%s: press-1\r\n%sContent-Length: %d\r\n\r\n%s",
					s.path, RequestHeader, expect, len(body), body)
				send := func() net.Conn {
					conn, err := net.Dial("tcp", strings.TrimPrefix(p.url, "http://"))
					require.NoError(t, err)
					t.Cleanup(func() { conn.Close() })
					_, err = io.WriteString(conn, request)
					require.NoError(t, err)
					return conn
				}

				before := ops()
				first := send()
				if landed {
					require.Eventually(t, func() bool { return len(ops()) > len(before) }, 30*time.Second, 5*time.Millisecond)
				} else {
					time.Sleep(5 * time.Millisecond)
				}
				want := "saved\n"
				if s.since != "" && landed {
					want = s.since
					writeFile(t, r.RepoDir, "a.txt", want)
				}
				dropConn(t, first)
				second := send()
				require.NoError(t, second.SetReadDeadline(time.Now().Add(60*time.Second)))
				res, err := http.ReadResponse(bufio.NewReader(second), nil)
				require.NoError(t, err)
				answer, err := io.ReadAll(res.Body)
				require.NoError(t, err)

				assert.Equal(t, http.StatusOK, res.StatusCode, string(answer))
				after := ops()
				ran := after[:len(after)-len(before)]
				if want != s.since { // else lightjj's own snapshot may have come after it
					require.Len(t, ran, 1, "%v", ran)
				}
				assert.Contains(t, ran[len(ran)-1], s.op)
				assert.Empty(t, strings.TrimSpace(jjExec("log", "--no-graph", "--ignore-working-copy", "-r", "divergent()", "-T", "change_id")))
				if s.path == "/api/file-write" {
					saved, err := os.ReadFile(filepath.Join(r.RepoDir, "a.txt"))
					require.NoError(t, err)
					assert.Equal(t, want, string(saved))
				}
			})
		}
	}
}
