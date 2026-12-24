package api

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// onceServer serves h as POST and DELETE /tab/0/api/act, the way main serves a
// tab: behind the TabManager's gate, inside Gzip.
func onceServer(t *testing.T, h http.HandlerFunc) (*TabManager, *httptest.Server) {
	t.Helper()
	tm, _ := newTestTab(t)
	tm.tabs[LaunchTabID].srv.Mux.HandleFunc("/api/act", h)
	ts := httptest.NewServer(Gzip(tm.Handler()))
	t.Cleanup(ts.Close)
	return tm, ts
}

// sendRaw sends one POST on a TCP connection of its own, which the caller can
// break (dropConn) before the answer comes, as a tunnel or a proxy does.
func sendRaw(t *testing.T, ts *httptest.Server, id, body string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", ts.Listener.Addr().String())
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	_, err = fmt.Fprintf(conn, "POST /tab/0/api/act HTTP/1.1\r\nHost: localhost\r\nContent-Type: application/json\r\n%s: %s\r\nContent-Length: %d\r\n\r\n%s",
		RequestHeader, id, len(body), body)
	require.NoError(t, err)
	return conn
}

// hold keeps a handler running until the test lets it go, or has failed and
// closed the connections (net/http looks for that once the body is read).
func hold(r *http.Request, release <-chan struct{}) {
	_, _ = io.Copy(io.Discard, r.Body)
	select {
	case <-release:
	case <-r.Context().Done():
	}
}

func dropConn(t *testing.T, conn net.Conn) {
	t.Helper()
	require.NoError(t, conn.(*net.TCPConn).SetLinger(0)) // a reset, not a polite close
	require.NoError(t, conn.Close())
}

func readRaw(t *testing.T, conn net.Conn) (*http.Response, string) {
	t.Helper()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(idleFireWait)))
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return res, string(body)
}

// The connection really drops while the operation runs, and the request arrives
// again: it runs once, and the second copy gets its answer.
func TestOnce_ConnectionDropsWhileItRuns(t *testing.T) {
	var ran atomic.Int32
	gone, started, release := make(chan error, 9), make(chan struct{}, 9), make(chan struct{})
	_, ts := onceServer(t, func(w http.ResponseWriter, r *http.Request) {
		n := ran.Add(1)
		body, _ := io.ReadAll(r.Body)
		started <- struct{}{}
		hold(r, release)
		gone <- r.Context().Err()
		w.Header().Set("X-JJ-Op-Id", "op1")
		writeJSONErrorCode(w, http.StatusConflict, "some_code", fmt.Sprintf("run %d of %s", n, body))
	})
	first := sendRaw(t, ts, "press-1", `{"a":1}`)
	<-started
	dropConn(t, first)
	second := sendRaw(t, ts, "press-1", `{"a":1}`)
	select {
	case <-started:
		t.Error("the second copy ran beside the first")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	res, body := readRaw(t, second)
	assert.Equal(t, http.StatusConflict, res.StatusCode)
	assert.Equal(t, "op1", res.Header.Get("X-JJ-Op-Id"))
	assert.JSONEq(t, `{"code":"some_code","error":"run 1 of {\"a\":1}"}`, body)
	assert.NoError(t, <-gone, "the handler's context outlives the connection")
	assert.EqualValues(t, 1, ran.Load())
}

// It dropped once the operation had ended, its answer on the way: the copy gets
// that answer, and so does every later one.
func TestOnce_CopyAfterItEnded(t *testing.T) {
	var ran atomic.Int32
	_, ts := onceServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(ran.Add(1))
	})
	res, body := readRaw(t, sendRaw(t, ts, "press-1", `{}`))
	require.Equal(t, http.StatusOK, res.StatusCode)
	assert.Equal(t, "1\n", body)
	for range 3 {
		res, body = readRaw(t, sendRaw(t, ts, "press-1", `{}`))
		assert.Equal(t, http.StatusOK, res.StatusCode)
		assert.Equal(t, "1\n", body)
	}
}

func onceCall(h http.Handler, method, path, id, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if id != "" {
		r.Header.Set(RequestHeader, id)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// What counts as the same request.
func TestOnce_WhichRequestsAreCopies(t *testing.T) {
	const act = "/tab/0/api/act"
	for _, c := range []struct {
		name                   string
		method, path, id, body string
		runs                   int32
	}{
		{"the same", "POST", act, "p1", `{"a":1}`, 1},
		{"another press", "POST", act, "p2", `{"a":1}`, 2},
		{"no id (lightjj api, curl)", "POST", act, "", `{"a":1}`, 2},
		{"the id used for something else", "POST", act, "p1", `{"a":2}`, 2},
		{"another query", "POST", act + "?x=1", "p1", `{"a":1}`, 2},
		{"another method", "DELETE", act, "p1", `{"a":1}`, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			var ran atomic.Int32
			tm, _ := onceServer(t, func(http.ResponseWriter, *http.Request) { ran.Add(1) })
			require.Equal(t, http.StatusOK, onceCall(tm.Handler(), "POST", act, "p1", `{"a":1}`).Code)
			if c.id == "" { // both without one
				require.Equal(t, http.StatusOK, onceCall(tm.Handler(), "POST", act, "", c.body).Code)
				c.runs++
			}
			w := onceCall(tm.Handler(), c.method, c.path, c.id, c.body)
			assert.Equal(t, http.StatusOK, w.Code)
			assert.Empty(t, w.Body.String())
			assert.Equal(t, c.runs, ran.Load())
		})
	}
	for _, method := range []string{"GET", "HEAD"} {
		t.Run("a "+method+" is served each time", func(t *testing.T) {
			var ran atomic.Int32
			tm, _ := onceServer(t, func(http.ResponseWriter, *http.Request) { ran.Add(1) })
			for range 2 {
				onceCall(tm.Handler(), method, act, "p1", "")
			}
			assert.EqualValues(t, 2, ran.Load())
		})
	}
	t.Run("an id too long is refused", func(t *testing.T) {
		tm, _ := onceServer(t, func(http.ResponseWriter, *http.Request) { t.Error("it ran") })
		assert.Equal(t, http.StatusBadRequest, onceCall(tm.Handler(), "POST", act, strings.Repeat("x", requestIDMax+1), "").Code)
	})
	// The gate reads the body before any route's own limit applies.
	t.Run("a body too long is refused", func(t *testing.T) {
		tm, _ := onceServer(t, func(http.ResponseWriter, *http.Request) { t.Error("it ran") })
		r := httptest.NewRequest("POST", act, io.LimitReader(zeros{}, fileContentBodyLimit+1))
		r.Header.Set(RequestHeader, "p1")
		w := httptest.NewRecorder()
		tm.Handler().ServeHTTP(w, r)
		assert.Equal(t, http.StatusBadRequest, w.Code)
		assert.Empty(t, tm.once.runs)
	})
	t.Run("a long address isn't kept", func(t *testing.T) {
		tm, _ := onceServer(t, func(http.ResponseWriter, *http.Request) {})
		onceCall(tm.Handler(), "POST", act+"?x="+strings.Repeat("y", 100_000), "p1", "")
		for key := range tm.once.runs {
			assert.Less(t, len(key), 100)
		}
		assert.Len(t, tm.once.runs, 1)
	})
}

type zeros struct{}

func (zeros) Read(b []byte) (int, error) { clear(b); return len(b), nil }

// The connection breaks while the request itself is on its way: that copy
// doesn't run, and isn't the one that counts.
func TestOnce_RequestCutShortDoesNotCount(t *testing.T) {
	var ran atomic.Int32
	_, ts := onceServer(t, func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(ran.Add(1)) })
	conn, err := net.Dial("tcp", ts.Listener.Addr().String())
	require.NoError(t, err)
	_, err = fmt.Fprintf(conn, "POST /tab/0/api/act HTTP/1.1\r\nHost: localhost\r\n%s: press-1\r\nContent-Length: 100\r\n\r\n{\"half", RequestHeader)
	require.NoError(t, err)
	require.NoError(t, conn.(*net.TCPConn).CloseWrite())
	res, _ := readRaw(t, conn)
	assert.Equal(t, http.StatusBadRequest, res.StatusCode)
	_, body := readRaw(t, sendRaw(t, ts, "press-1", `{"half": "whole"}`))
	assert.Equal(t, "1\n", body)
}

// A streamed answer (push, fetch): the copy gets the lines so far at once, and
// the rest as they come. The dead connection doesn't stop the encoder.
func TestOnce_Stream(t *testing.T) {
	var ran atomic.Int32
	started, next := make(chan struct{}, 9), make(chan struct{})
	_, ts := onceServer(t, func(w http.ResponseWriter, r *http.Request) {
		ran.Add(1)
		enc := json.NewEncoder(w)
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.(http.Flusher).Flush()
		_ = enc.Encode("one")
		w.(http.Flusher).Flush()
		started <- struct{}{}
		for _, line := range []string{"two", "three", "four", "five"} {
			hold(r, next)
			_ = enc.Encode(line)
			w.(http.Flusher).Flush()
		}
	})
	first := sendRaw(t, ts, "press-1", `{}`)
	<-started
	require.NoError(t, first.SetReadDeadline(time.Now().Add(idleFireWait)))
	res, err := http.ReadResponse(bufio.NewReader(first), nil)
	require.NoError(t, err)
	line, err := bufio.NewReader(res.Body).ReadString('\n')
	require.NoError(t, err, "the first copy gets each line as it comes, too")
	assert.Equal(t, "\"one\"\n", line)
	dropConn(t, first)
	time.Sleep(50 * time.Millisecond) // the server has seen it: after a few more, writes to it fail

	second := sendRaw(t, ts, "press-1", `{}`)
	require.NoError(t, second.SetReadDeadline(time.Now().Add(idleFireWait)))
	res, err = http.ReadResponse(bufio.NewReader(second), nil)
	require.NoError(t, err)
	assert.Equal(t, "application/x-ndjson", res.Header.Get("Content-Type"))
	lines := bufio.NewReader(res.Body)
	for _, want := range []string{"one", "two", "three", "four", "five"} {
		if want != "one" {
			select { // only now is there a next line: the last one came as it was written
			case next <- struct{}{}:
			case <-time.After(idleFireWait):
				t.Fatal("the command isn't running")
			}
		}
		line, err := lines.ReadString('\n')
		require.NoError(t, err)
		assert.Equal(t, `"`+want+`"`+"\n", line)
	}
	_, err = lines.ReadString('\n')
	assert.ErrorIs(t, err, io.EOF, "a clean end")
	assert.EqualValues(t, 1, ran.Load())
}

// Each copy's answer is compressed, or not, for the connection it goes to.
func TestOnce_Gzip(t *testing.T) {
	_, ts := onceServer(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "the answer") })
	for i, first := range []string{"gzip", "identity"} {
		for _, encoding := range []string{first, "identity", "gzip"} {
			r, err := http.NewRequest("POST", ts.URL+"/tab/0/api/act", nil)
			require.NoError(t, err)
			r.Header.Set(RequestHeader, fmt.Sprint("press-", i))
			r.Header.Set("Accept-Encoding", encoding) // set by hand, the client leaves the body as it came
			res, err := http.DefaultClient.Do(r)
			require.NoError(t, err)
			var body io.Reader = res.Body
			if encoding == "gzip" {
				assert.Equal(t, "gzip", res.Header.Get("Content-Encoding"))
				body, err = gzip.NewReader(res.Body)
				require.NoError(t, err)
			} else {
				assert.Empty(t, res.Header.Get("Content-Encoding"))
			}
			got, err := io.ReadAll(body)
			res.Body.Close()
			require.NoError(t, err)
			assert.Equal(t, "the answer", string(got))
		}
	}
}

// A copy may wait longer for the answer than the server gives a request that
// writes nothing (main's WriteTimeout).
func TestOnce_CopyOutlastsWriteTimeout(t *testing.T) {
	started, release := make(chan struct{}, 9), make(chan struct{})
	tm, _ := newTestTab(t)
	tm.tabs[LaunchTabID].srv.Mux.HandleFunc("/api/act", func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		hold(r, release)
		_, _ = io.WriteString(w, "done")
	})
	ts := httptest.NewUnstartedServer(Gzip(tm.Handler()))
	ts.Config.WriteTimeout = 100 * time.Millisecond
	ts.Start()
	t.Cleanup(ts.Close)
	first := sendRaw(t, ts, "press-1", `{}`)
	<-started
	dropConn(t, first)
	second := sendRaw(t, ts, "press-1", `{}`)
	time.Sleep(300 * time.Millisecond)
	close(release)
	_, body := readRaw(t, second)
	assert.Equal(t, "done", body)
}

// A stream runs for longer than that too: it takes the deadline off its own
// connection (Server.stream), which it reaches through the gate's writer.
func TestOnce_StreamOutlastsWriteTimeout(t *testing.T) {
	tm, _ := newTestTab(t)
	tm.tabs[LaunchTabID].srv.Mux.HandleFunc("/api/act", func(w http.ResponseWriter, _ *http.Request) {
		assert.NoError(t, http.NewResponseController(w).SetWriteDeadline(time.Time{}))
		_, _ = io.WriteString(w, "one ")
		w.(http.Flusher).Flush()
		time.Sleep(300 * time.Millisecond)
		_, _ = io.WriteString(w, "two")
	})
	ts := httptest.NewUnstartedServer(Gzip(tm.Handler()))
	ts.Config.WriteTimeout = 100 * time.Millisecond
	ts.Start()
	t.Cleanup(ts.Close)
	_, body := readRaw(t, sendRaw(t, ts, "press-1", `{}`))
	assert.Equal(t, "one two", body)
}

// A copy whose client leaves stops waiting; the operation goes on for the others.
func TestOnce_CopyLeaves(t *testing.T) {
	started, release := make(chan struct{}, 9), make(chan struct{})
	tm, ts := onceServer(t, func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		hold(r, release)
		_, _ = io.WriteString(w, "done")
	})
	first := sendRaw(t, ts, "press-1", `{}`)
	<-started
	ctx, leave := context.WithCancel(t.Context())
	left := make(chan struct{})
	go func() {
		defer close(left)
		r := httptest.NewRequest("POST", "/tab/0/api/act", strings.NewReader(`{}`)).WithContext(ctx)
		r.Header.Set(RequestHeader, "press-1")
		tm.Handler().ServeHTTP(httptest.NewRecorder(), r)
	}()
	select {
	case <-left:
		t.Fatal("it didn't wait")
	case <-time.After(50 * time.Millisecond):
	}
	leave()
	select {
	case <-left:
	case <-time.After(idleFireWait):
		t.Error("still waiting for nobody")
	}
	close(release)
	_, body := readRaw(t, first)
	assert.Equal(t, "done", body)
}

// The handler's context ends with the last client that waits, not with the first
// connection, and only once a copy has had time to arrive.
func TestOnce_ContextEndsWithTheLastClient(t *testing.T) {
	started, ended := make(chan struct{}, 9), make(chan time.Time, 9)
	tm, ts := onceServer(t, func(_ http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		hold(r, nil)
		ended <- time.Now()
	})
	tm.once.wait = 300 * time.Millisecond
	first := sendRaw(t, ts, "press-1", `{}`)
	<-started
	dropConn(t, first)
	second := sendRaw(t, ts, "press-1", `{}`)
	select {
	case <-ended:
		t.Fatal("ended while the second copy waited")
	case <-time.After(600 * time.Millisecond):
	}
	left := time.Now()
	dropConn(t, second)
	select {
	case at := <-ended:
		assert.GreaterOrEqual(t, at.Sub(left), 300*time.Millisecond)
	case <-time.After(idleFireWait):
		t.Fatal("never ended")
	}
}

// A copy that comes during the wait and is lost as well starts the wait anew:
// the next copy is on its way from then.
func TestOnce_EachLossStartsTheWaitAnew(t *testing.T) {
	const wait = 500 * time.Millisecond
	started, ended := make(chan struct{}, 9), make(chan time.Time, 9)
	tm, ts := onceServer(t, func(_ http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		hold(r, nil)
		ended <- time.Now()
	})
	tm.once.wait = wait
	first := sendRaw(t, ts, "press-1", `{}`)
	<-started
	dropConn(t, first)
	time.Sleep(wait / 2)
	second := sendRaw(t, ts, "press-1", `{}`)
	time.Sleep(wait / 5)
	left := time.Now()
	dropConn(t, second)
	select {
	case at := <-ended:
		assert.GreaterOrEqual(t, at.Sub(left), wait)
	case <-time.After(idleFireWait):
		t.Fatal("never ended")
	}
}

// An answer that isn't there to repeat: the copy doesn't run, and is told that
// the operation may have completed.
func TestOnce_AnswerNotKept(t *testing.T) {
	lost := func(t *testing.T, w *httptest.ResponseRecorder) {
		t.Helper()
		assert.Equal(t, http.StatusConflict, w.Code)
		var e map[string]string
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &e))
		assert.Equal(t, codeAnswerCut, e["code"])
		assert.Contains(t, e["error"], "may have completed")
	}
	t.Run("too long", func(t *testing.T) {
		var ran atomic.Int32
		tm, _ := onceServer(t, func(w http.ResponseWriter, _ *http.Request) {
			ran.Add(1)
			for range 5 {
				_, _ = w.Write(make([]byte, onceAnswerMax/4))
			}
		})
		assert.Equal(t, 5*(onceAnswerMax/4), onceCall(tm.Handler(), "POST", "/tab/0/api/act", "p", "").Body.Len(), "the first copy gets all of it")
		lost(t, onceCall(tm.Handler(), "POST", "/tab/0/api/act", "p", ""))
		assert.EqualValues(t, 1, ran.Load())
		assert.Zero(t, tm.once.bytes)
	})
	t.Run("the handler panicked", func(t *testing.T) {
		var ran atomic.Int32
		tm, _ := onceServer(t, func(w http.ResponseWriter, _ *http.Request) {
			ran.Add(1)
			_, _ = w.Write([]byte("half"))
			panic(http.ErrAbortHandler)
		})
		assert.Panics(t, func() { onceCall(tm.Handler(), "POST", "/tab/0/api/act", "p", "") })
		lost(t, onceCall(tm.Handler(), "POST", "/tab/0/api/act", "p", ""))
		assert.EqualValues(t, 1, ran.Load())
	})
	t.Run("becomes too long under a copy: cut, not ended", func(t *testing.T) {
		started, release := make(chan struct{}, 9), make(chan struct{})
		_, ts := onceServer(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("begin"))
			w.(http.Flusher).Flush()
			started <- struct{}{}
			hold(r, release)
			_, _ = w.Write(make([]byte, onceAnswerMax))
		})
		dropConn(t, func() net.Conn { c := sendRaw(t, ts, "p", ""); <-started; return c }())
		second := sendRaw(t, ts, "p", "")
		require.NoError(t, second.SetReadDeadline(time.Now().Add(idleFireWait)))
		res, err := http.ReadResponse(bufio.NewReader(second), nil)
		require.NoError(t, err)
		_, err = io.ReadFull(res.Body, make([]byte, len("begin")))
		require.NoError(t, err)
		close(release)
		_, err = io.ReadAll(res.Body)
		assert.Error(t, err)
	})
}

// What is remembered is bounded. Answers go first: that a request ran is
// remembered for longer than what it answered.
func TestOnce_Bounded(t *testing.T) {
	var ran atomic.Int32
	size := 1 << 20
	tm, _ := onceServer(t, func(w http.ResponseWriter, _ *http.Request) {
		ran.Add(1)
		_, _ = w.Write(make([]byte, size))
	})
	call := func(i int) int {
		return onceCall(tm.Handler(), "POST", "/tab/0/api/act", fmt.Sprint("p", i), "").Code
	}
	n := onceBytes/size + 2
	for i := range n {
		require.Equal(t, http.StatusOK, call(i))
	}
	assert.Equal(t, onceBytes, tm.once.bytes)
	assert.Equal(t, http.StatusConflict, call(0), "its answer made room")
	assert.Equal(t, http.StatusConflict, call(1))
	assert.Equal(t, http.StatusOK, call(2))
	assert.EqualValues(t, n, ran.Load(), "none of the copies ran")

	size = 1
	for i := range onceRequests {
		call(n + i)
	}
	assert.Len(t, tm.once.ended, onceRequests)
	assert.Len(t, tm.once.runs, onceRequests)
	assert.Equal(t, onceRequests, tm.once.bytes)
	ran.Store(0)
	call(n)
	assert.Zero(t, ran.Load(), "the oldest one still remembered")
	call(n - 1)
	assert.EqualValues(t, 1, ran.Load(), "forgotten")
}

// While lightjj waits for the running writes to end, a new one is refused, but a
// copy of one that runs is that one: it gets the answer.
func TestOnce_CopyDuringShutdown(t *testing.T) {
	started, release := make(chan struct{}, 9), make(chan struct{})
	tm, ts := onceServer(t, func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		hold(r, release)
		_, _ = io.WriteString(w, "done")
	})
	first := sendRaw(t, ts, "press-1", `{}`)
	<-started
	drained := make(chan []string)
	go func() { drained <- tm.Drain(time.Minute) }()
	require.Eventually(t, func() bool {
		return onceCall(tm.Handler(), "POST", "/tab/0/api/undo", "", `x`).Code == http.StatusServiceUnavailable
	}, idleFireWait, time.Millisecond)
	dropConn(t, first)
	second := sendRaw(t, ts, "press-1", `{}`)
	time.Sleep(50 * time.Millisecond)
	close(release)
	res, body := readRaw(t, second)
	assert.Equal(t, http.StatusOK, res.StatusCode)
	assert.Equal(t, "done", body)
	assert.Empty(t, <-drained)
}

// A command that was waiting only for its client keeps the values of its
// request's context (the allowed hosts, hostgate.go).
func TestOnce_KeepsContextValues(t *testing.T) {
	type key struct{}
	var ctx context.Context
	tm, _ := onceServer(t, func(w http.ResponseWriter, r *http.Request) {
		ctx = r.Context()
		_, _ = fmt.Fprint(w, ctx.Value(key{}))
	})
	r := httptest.NewRequest("POST", "/tab/0/api/act", nil).WithContext(context.WithValue(t.Context(), key{}, "kept"))
	r.Header.Set(RequestHeader, "p")
	w := httptest.NewRecorder()
	tm.Handler().ServeHTTP(w, r)
	assert.Equal(t, "kept", w.Body.String())
	assert.Error(t, ctx.Err(), "over with the request, as net/http's is")
}
