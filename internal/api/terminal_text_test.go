package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/chronologos/lightjj/internal/jj"
	"github.com/chronologos/lightjj/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadTerminalLines(t *testing.T) {
	long := strings.Repeat("x", lineMax)
	for _, tc := range []struct {
		name, in     string
		shown, final []string
	}{
		{"nothing", "", nil, nil},
		{"lines", "a\n\nb", []string{"a", "", "b"}, []string{"a", "", "b"}},
		{"CRLF is one line end", "a\r\nb\r\n", []string{"a", "b"}, []string{"a", "b"}},
		{"progress redraws its line", "1%\r2%\rdone\nnext\n", []string{"1%", "2%", "done", "next"}, []string{"done", "next"}},
		{"progress that ends on a carriage return", "1%\r2%\r", []string{"1%", "2%"}, []string{"2%"}},
		{"a line cleared after progress", "1%\r\r\n", []string{"1%"}, []string{"1%"}},
		{"colours", "\x1b[31mred\x1b[0m \x1b[1;38;5;5mbold\x1b[m\ttab\n", []string{"red bold\ttab"}, []string{"red bold\ttab"}},
		{"cursor moves, title, link", "\x1b[2K\x1b[1G\x1b]0;title\x07\x1b]8;;http://x\x1b\\link\x1b]8;;\x1b\\\x1b(B\x1b=\n", []string{"link"}, []string{"link"}},
		{"a sequence cut off", "a\x1b[", []string{"a"}, []string{"a"}},
		{"other control characters", "a\x00b\x07c\x08d\x7f\n", []string{"abcd"}, []string{"abcd"}},
		{"text that isn't ASCII", "\x1b[1mé日\x1b[0m\n", []string{"é日"}, []string{"é日"}},
		{"as long as a line gets", long + "\nafter\n", []string{long, "after"}, []string{long, "after"}},
		{"too long", long + "yz\nafter\n", []string{long + "… [line cut here: 2 more bytes]", "after"}, []string{long + "… [line cut here: 2 more bytes]", "after"}},
		{"cut inside a character", long[2:] + "日!\n", []string{long[2:] + "… [line cut here: 4 more bytes]"}, []string{long[2:] + "… [line cut here: 4 more bytes]"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, r := range []io.Reader{strings.NewReader(tc.in), iotest.OneByteReader(strings.NewReader(tc.in))} {
				var shown, final []string
				err := readTerminalLines(r, func(s string) { shown = append(shown, s) }, func(s string) { final = append(final, s) })
				require.NoError(t, err)
				// Not assert.Equal on a mismatch: it would print the 1 MiB lines.
				require.True(t, equalLines(tc.shown, shown), "shown: %.200q", shown)
				require.True(t, equalLines(tc.final, final), "final: %.200q", final)
			}
		})
	}

	t.Run("a read that fails", func(t *testing.T) {
		boom := errors.New("boom")
		var final []string
		err := readTerminalLines(io.MultiReader(strings.NewReader("a\nb"), iotest.ErrReader(boom)), func(string) {}, func(s string) { final = append(final, s) })
		assert.ErrorIs(t, err, boom)
		assert.Equal(t, []string{"a", "b"}, final)
	})
}

func equalLines(a, b []string) bool {
	return strings.Join(a, "\n") == strings.Join(b, "\n") && len(a) == len(b)
}

// streamedAlias runs an alias that prints output, and returns the stream's
// {"line":…} texts and its done frame.
func streamedAlias(t *testing.T, output string, fail error) ([]string, map[string]any) {
	t.Helper()
	runner := testutil.NewMockRunner(t)
	runner.Expect(jj.ConfigListAliases()).SetOutput([]byte(`{"key":"aliases.x","value":["util","exec"]}` + "\n"))
	expectAlias(t, runner, "x").SetOutput([]byte(output)).SetError(fail)
	w := httptest.NewRecorder()
	newTestServer(runner).Mux.ServeHTTP(w, jsonPost("/api/alias", []byte(`{"name":"x"}`)))
	var lines []string
	var done map[string]any
	for raw := range strings.Lines(w.Body.String()) {
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &m))
		if m["done"] == true {
			done = m
		} else if line, ok := m["line"].(string); ok {
			lines = append(lines, line)
		}
	}
	require.NotNil(t, done)
	return lines, done
}

// A line longer than the server keeps is cut; it is not a failure of the
// command, and what came before and after it is still there.
func TestStreamMutation_OverlongLineIsNoError(t *testing.T) {
	lines, done := streamedAlias(t, "before\n"+strings.Repeat("x", 3*lineMax)+"\nafter\n", nil)
	assert.Nil(t, done["error"])
	out, _ := done["output"].(string)
	assert.True(t, strings.HasSuffix(out, "\nafter"), "ends %q", out[max(0, len(out)-80):])
	// The line's own frame has its start and says what is missing.
	require.Len(t, lines, 3)
	assert.True(t, strings.HasSuffix(lines[1], "x… [line cut here: 2097152 more bytes]"), "ends %q", lines[1][max(0, len(lines[1])-80):])
}

func TestStreamMutation_PlainText(t *testing.T) {
	lines, done := streamedAlias(t, "\x1b[31mred\x1b[0m\n33%\r66%\rdone\n\x1b[33mWarning: \x1b[0modd\n", nil)
	assert.Equal(t, []string{"red", "33%", "66%", "done", "Warning: odd"}, lines)
	assert.Equal(t, "red\ndone\nWarning: odd", done["warnings"])
}

func TestHandleRunAlias_NeedsEditor(t *testing.T) {
	jjSays := "Error: Failed to edit description\nCaused by:\n1: Failed to run editor '" + jj.NoEditor + "'\n2: No such file or directory (os error 2)"
	_, done := streamedAlias(t, jjSays+"\n", errors.New("exit status 1"))
	assert.Equal(t, "needs_editor", done["code"])
	assert.Equal(t, jjSays, done["error"])

	_, done = streamedAlias(t, "Error: no such remote\n", errors.New("exit status 1"))
	assert.NotContains(t, done, "code")
	// `config list` prints it, and succeeds.
	_, done = streamedAlias(t, `ui.editor = ["`+jj.NoEditor+`"]`+"\n", nil)
	assert.NotContains(t, done, "code")
}

func TestHandleCancelAlias_Refusals(t *testing.T) {
	srv := newTestServer(testutil.NewMockRunner(t)) // no command may run
	for body, want := range map[string]int{`{}`: 400, `{"run":""}`: 400, `nope`: 400, `{"run":"r00"}`: 404} {
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, jsonPost("/api/alias/cancel", []byte(body)))
		assert.Equal(t, want, w.Code, body)
		if want == 404 {
			assert.Contains(t, w.Body.String(), `"code":"not_running"`)
		}
	}
}

// A second press before the stream has ended finds nothing left to stop. That
// isn't a failure to stop it.
func TestHandleCancelAlias_Twice(t *testing.T) {
	mock := testutil.NewMockRunner(t)
	defer mock.Verify()
	srv := NewServer(mock, "")
	run := newAliasRun()
	run.srv, run.abort = srv, func() {}
	srv.aliasRuns.add(run)
	mock.Expect([]string{"sh", "-c", stopAliasScript, "sh", run.id})
	for range 2 {
		w := httptest.NewRecorder()
		srv.Mux.ServeHTTP(w, jsonPost("/api/alias/cancel", []byte(`{"run":"`+run.id+`"}`)))
		assert.Equal(t, 200, w.Code)
	}
	code, _ := run.failure("")
	assert.Equal(t, codeAliasCancelled, code)
}
