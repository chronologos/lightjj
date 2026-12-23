package api

import (
	"encoding/json"
	"errors"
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

// The expect check's jj commands, in order, and what each outcome answers. A
// snapshot that fails must not read as a revision that changed.
func TestCheckExpect_Commands(t *testing.T) {
	const src, commit = "kxyzwvutsrqp", "fedcba987654"
	exp := []jj.Expectation{{Rev: src, CommitId: commit}}
	look := jj.ExpectedIdentities(exp)
	squash := jj.Squash(jj.FromIDs([]string{src}), "kzzzzzzzzzzz", nil, false, false, "")
	held := `{"commit_id":"` + commit + `","change_id":"` + src + `","hidden":false}`
	stale := errors.New("exit code 1: Error: The working copy is stale (not updated since operation 0123456789ab).")
	notOne := errors.New("exit code 1: Error: The revset has more than the expected 1 revisions")

	for _, tc := range []struct {
		name    string
		replies []runReply // the check's commands, then the op-id refresh
		ran     [][]string
		status  int
		code    string
		msg     string
	}{
		{"holds", []runReply{{}, {out: held}, {}}, [][]string{jj.DebugSnapshot(), look}, http.StatusOK, "", ""},
		{"another commit now", []runReply{{}, {err: notOne}, {}}, [][]string{jj.DebugSnapshot(), look},
			http.StatusConflict, codeRevisionChanged, "changed since you opened it"},
		{"hidden now", []runReply{{}, {out: strings.Replace(held, "false", "true", 1)}, {}}, [][]string{jj.DebugSnapshot(), look},
			http.StatusConflict, codeRevisionChanged, "changed since you opened it"},
		{"the snapshot fails", []runReply{{err: stale}}, [][]string{jj.DebugSnapshot()},
			http.StatusInternalServerError, "", stale.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &replyRunner{MockRunner: testutil.NewMockRunner(t), replies: tc.replies}
			if tc.status == http.StatusOK {
				r.Expect(squash).SetOutput(nil) // and otherwise the mock fails on it
			}
			body, _ := json.Marshal(squashRequest{Revisions: []string{src}, Destination: "kzzzzzzzzzzz"})
			req := jsonPost("/api/squash", body)
			req.Header.Set(expectHeader, src+"="+commit)
			w := httptest.NewRecorder()
			NewServer(r, "").Mux.ServeHTTP(w, req)
			r.Verify()

			assert.Equal(t, tc.status, w.Code, w.Body.String())
			var resp map[string]string
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			assert.Equal(t, tc.code, resp["code"])
			assert.Contains(t, resp["error"], tc.msg)
			ran := slices.DeleteFunc(r.ran, func(a []string) bool { return slices.Equal(a, jj.CurrentOpId()) })
			assert.Equal(t, tc.ran, ran)
		})
	}

	// More entries than one command line takes: one snapshot, before the first.
	t.Run("several batches: one snapshot", func(t *testing.T) {
		many := slices.Repeat(exp, 300)
		batches := jj.BatchExpectations(many, jj.ExpectRevsetBudget)
		require.Len(t, batches, 2)
		r := &replyRunner{MockRunner: testutil.NewMockRunner(t), replies: []runReply{{}, {out: held}, {out: held}, {}}}
		r.Expect(squash).SetOutput(nil)
		body, _ := json.Marshal(squashRequest{Revisions: []string{src}, Destination: "kzzzzzzzzzzz"})
		req := jsonPost("/api/squash", body)
		req.Header.Set(expectHeader, strings.TrimSuffix(strings.Repeat(src+"="+commit+",", 300), ","))
		w := httptest.NewRecorder()
		NewServer(r, "").Mux.ServeHTTP(w, req)
		r.Verify()
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal(t, [][]string{jj.DebugSnapshot(), jj.ExpectedIdentities(batches[0]), jj.ExpectedIdentities(batches[1])}, r.ran[:3])
	})
}
