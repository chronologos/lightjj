package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"
)

// RequestHeader carries an id the page makes up for each thing it asks for (one
// press of a key, one save): however often a request with that id arrives, it
// runs once, and every copy gets the one answer (onceGate).
//
// Copies come from the browser itself. When a connection that has already
// carried a request drops before the answer's headers are in, Chromium sends the
// request again on another one, a POST too, and tells neither the page nor the
// server. The first copy usually did arrive: one press of Undo undid two
// operations, and a squash that had landed was reported as refused, since the
// second copy found the revision changed. The page's own second try after a lost
// answer (RequestOpts.again, api.ts) carries the same id.
//
// A request without one (`lightjj api`, curl) runs each time it is sent.
const RequestHeader = "X-Lightjj-Request"

// codeAnswerCut answers a copy whose request did run, or still runs, but whose
// answer isn't there to give. The page's own code for that (ANSWER_CUT,
// api-error.ts): it then claims neither that it worked nor that it didn't.
const codeAnswerCut = "answer_cut"

const (
	// onceRequests is how many finished requests are remembered. The page also
	// sends small ones as the user moves around (POST /api/focus), so this is
	// minutes of the busiest use; a copy arrives as soon as the browser sees
	// that the connection is gone.
	onceRequests = 4096
	// onceBytes bounds the answers kept for them, together. Past it the oldest
	// are dropped, but not the fact that their requests ran.
	onceBytes = 16 << 20
	// onceAnswerMax bounds one answer, so that a command that prints without end
	// (streamMutation) isn't held in memory. It has room for a stream whose lines
	// and done frame each hold doneOutputMax.
	onceAnswerMax = 4 << 20
	// requestIDMax bounds an id (the page's have 32 characters).
	requestIDMax = 64
)

// resendWait is how long a request goes on as if its client were still there
// after the last connection that asked for it is gone: the browser's next copy
// is on its way. Handlers stop what no one waits for when their context ends,
// and a copy that arrived after that would be told "canceled".
const resendWait = 10 * time.Second

// onceGate runs each request that carries a RequestHeader once. It sits in front
// of every route (TabManager.Handler), so a new one needs nothing.
type onceGate struct {
	wait time.Duration // resendWait, shorter in tests

	mu    sync.Mutex
	runs  map[string]*onceRun
	ended []*onceRun // the finished ones, oldest first
	bytes int        // held by their answers
}

func newOnceGate() onceGate {
	return onceGate{wait: resendWait, runs: make(map[string]*onceRun)}
}

func (g *onceGate) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(RequestHeader)
		if id == "" || r.Method == http.MethodGet || r.Method == http.MethodHead {
			next.ServeHTTP(w, r)
			return
		}
		if len(id) > requestIDMax {
			writeJSONError(w, http.StatusBadRequest, RequestHeader+" is too long")
			return
		}
		// Whole before anything runs: a request that broke off on its way here must
		// not be the one that counts. (It also lets net/http notice that the client
		// has gone, which it does only once the body is read.)
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, fileContentBodyLimit))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		// The content is part of the key, so an id used for something else as well
		// can't be given the wrong answer. Hashed whole: an address can be long too,
		// and the key is kept for as long as the request is remembered.
		sum := sha256.New()
		_, _ = fmt.Fprintf(sum, "%q %q %q ", id, r.Method, r.URL.RequestURI())
		_, _ = sum.Write(body)
		run, first := g.join(string(sum.Sum(nil)), r)
		if !first {
			run.repeat(w, r)
			return
		}
		defer g.end(run)
		r = r.WithContext(run.ctx)
		r.Body = io.NopCloser(bytes.NewReader(body))
		next.ServeHTTP(&onceWriter{w, run}, r)
		run.finish()
	})
}

// join is the run of the request with this key: a new one (first) unless a copy
// of it has been here. Either way r's client now waits for it.
func (g *onceGate) join(key string, r *http.Request) (run *onceRun, first bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	run = g.runs[key]
	if run == nil {
		first = true
		run = &onceRun{key: key, changed: make(chan struct{})}
		run.ctx, run.cancel = context.WithCancel(context.WithoutCancel(r.Context()))
		g.runs[key] = run
	}
	run.attend(r.Context(), g.wait)
	return run, first
}

// end remembers a run whose handler has returned, or panicked, and forgets what
// no longer fits.
func (g *onceGate) end(run *onceRun) {
	run.cancel()
	size := run.close()
	g.mu.Lock()
	defer g.mu.Unlock()
	g.ended = append(g.ended, run)
	g.bytes += size
	if len(g.ended) > onceRequests {
		g.bytes -= g.ended[0].drop()
		delete(g.runs, g.ended[0].key)
		g.ended = slices.Delete(g.ended, 0, 1)
	}
	for _, old := range g.ended {
		if g.bytes <= onceBytes {
			break
		}
		g.bytes -= old.drop()
	}
}

// onceRun is one request that runs, or ran, and its answer as far as it has been
// written.
type onceRun struct {
	key string
	// ctx is the context the handler runs in. It ends resendWait after the last
	// client that waits for the answer has gone, not with the first connection.
	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	clients int
	left    int           // how often the last of them has gone
	changed chan struct{} // closed, and replaced, whenever anything below changes
	status  int           // 0 until the headers are written
	header  http.Header
	body    []byte
	ended   bool
	lost    bool // the answer isn't kept: too long, dropped (onceBytes), or the handler panicked
}

// attend counts a client that waits for the answer, until ctx, its request's,
// ends: net/http ends it when the connection drops, and when the request has
// been answered. wait after the last of them, the run's own context ends.
func (o *onceRun) attend(ctx context.Context, wait time.Duration) {
	o.mu.Lock()
	o.clients++
	o.mu.Unlock()
	context.AfterFunc(ctx, func() {
		o.mu.Lock()
		o.clients--
		alone := o.clients == 0 && !o.ended
		if alone {
			o.left++
		}
		left := o.left
		o.mu.Unlock()
		if !alone {
			return
		}
		time.AfterFunc(wait, func() {
			o.mu.Lock()
			defer o.mu.Unlock()
			if o.clients == 0 && o.left == left { // or a copy came and went since: its own wait runs
				o.cancel()
			}
		})
	})
}

// update changes the run under its lock and wakes the copies that follow it.
func (o *onceRun) update(change func()) {
	o.mu.Lock()
	defer o.mu.Unlock()
	change()
	close(o.changed)
	o.changed = make(chan struct{})
}

// begin records the status and headers, once, as net/http takes them.
func (o *onceRun) begin(status int, h http.Header) {
	o.mu.Lock()
	begun := o.status != 0
	o.mu.Unlock()
	if begun {
		return
	}
	h = h.Clone()
	h.Del("Content-Encoding") // Gzip's, for the first copy's connection: each has its own
	o.update(func() { o.status, o.header = status, h })
}

func (o *onceRun) add(b []byte) {
	o.update(func() {
		if len(o.body)+len(b) > onceAnswerMax {
			o.lost, o.body = true, nil
		}
		if !o.lost {
			o.body = append(o.body, b...)
		}
	})
}

// finish marks the answer complete: the handler returned.
func (o *onceRun) finish() {
	o.update(func() { o.ended = true })
}

// close is finish for a handler that didn't get there (it panicked): what it
// wrote is no answer. It returns the size of the one that is kept.
func (o *onceRun) close() int {
	o.update(func() {
		if !o.ended {
			o.ended, o.lost, o.body = true, true, nil
		}
	})
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.body)
}

// drop lets go of the answer and returns its size.
func (o *onceRun) drop() (size int) {
	o.update(func() {
		if size = len(o.body); size > 0 {
			o.lost, o.body = true, nil
		}
	})
	return size
}

// repeat gives a copy of the request the answer of the one that ran: what is
// there of it at once, and the rest as it comes.
func (o *onceRun) repeat(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	// The server's WriteTimeout counts from when the request arrived, and this
	// may wait longer than that before it has anything to write.
	_ = rc.SetWriteDeadline(time.Time{})
	began, sent := false, 0
	for {
		o.mu.Lock()
		status, header, body, ended, lost, changed := o.status, o.header, o.body, o.ended, o.lost, o.changed
		o.mu.Unlock()
		if lost {
			if began {
				panic(http.ErrAbortHandler) // breaks the connection: the page sees an answer cut short
			}
			writeJSONErrorCode(w, http.StatusConflict, codeAnswerCut,
				"The answer was lost — the operation may have completed (check the log)")
			return
		}
		if status == 0 && ended {
			status = http.StatusOK // as net/http does for a handler that wrote nothing
		}
		if status != 0 && !began {
			began = true
			maps.Copy(w.Header(), header)
			w.WriteHeader(status)
		}
		if len(body) > sent {
			_, _ = w.Write(body[sent:])
			sent = len(body)
		}
		if ended {
			return
		}
		if began {
			_ = rc.Flush()
		}
		select {
		case <-changed:
		case <-r.Context().Done():
			return
		}
	}
}

// onceWriter is the first copy's ResponseWriter: it also records the answer.
type onceWriter struct {
	http.ResponseWriter
	run *onceRun
}

func (w *onceWriter) WriteHeader(status int) {
	if status >= 200 {
		w.run.begin(status, w.Header())
	}
	w.ResponseWriter.WriteHeader(status)
}

// Write never fails: the connection may be gone while another copy still waits,
// and an encoder that has seen an error writes nothing more.
func (w *onceWriter) Write(b []byte) (int, error) {
	w.run.begin(http.StatusOK, w.Header())
	w.run.add(b)
	_, _ = w.ResponseWriter.Write(b)
	return len(b), nil
}

func (w *onceWriter) Flush() {
	w.run.begin(http.StatusOK, w.Header())
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

// Unwrap lets http.ResponseController reach the connection (stream clears its
// write deadline).
func (w *onceWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
