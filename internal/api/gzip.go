package api

import (
	"compress/gzip"
	"net/http"
	"strings"
)

// gzipWriter wraps ResponseWriter to transparently compress the body.
// Lazy gzip.Writer init so 204/304 responses stay empty (no gzip trailer bytes).
//
// Whether to compress is decided when the headers go out (the first
// WriteHeader, Write or Flush), from the Content-Encoding the handler left:
// still "gzip" → compress; anything else → the body is sent as written. A
// handler may take the header away after Gzip set it — net/http's file server
// does on every error reply (serveError, Go 1.23+: a 404 for a path no route
// takes, a 403, a 500) — and compressing that body anyway sent gzip bytes
// labelled as plain text, which a client reads as garbage.
type gzipWriter struct {
	http.ResponseWriter
	gz       *gzip.Writer
	decided  bool
	compress bool
}

func (w *gzipWriter) decide() {
	if w.decided {
		return
	}
	w.decided = true
	w.compress = w.Header().Get("Content-Encoding") == "gzip"
}

func (w *gzipWriter) WriteHeader(code int) {
	w.decide()
	w.ResponseWriter.WriteHeader(code)
}

func (w *gzipWriter) Write(b []byte) (int, error) {
	w.decide()
	if !w.compress {
		return w.ResponseWriter.Write(b)
	}
	if w.gz == nil {
		w.gz = gzip.NewWriter(w.ResponseWriter)
	}
	return w.gz.Write(b)
}

// Unwrap lets http.ResponseController reach the underlying writer. Without
// this, the SSE handler's SetWriteDeadline(time.Time{}) fails silently and
// main.go's 120s WriteTimeout kills SSE connections every 2 minutes.
func (w *gzipWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// Flush supports SSE streaming — handleEvents type-asserts to http.Flusher
// and calls Flush() after each event write. gzip's Flush() emits a sync block
// that browsers decompress incrementally. A Flush before any write sends the
// headers, so it decides too.
func (w *gzipWriter) Flush() {
	w.decide()
	if w.gz != nil {
		w.gz.Flush()
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *gzipWriter) close() {
	if w.gz != nil {
		w.gz.Close()
	}
}

// Gzip wraps a handler with transparent response compression when the client
// advertises Accept-Encoding: gzip. Primarily benefits SSH proxy mode where
// diff/log payloads traverse the network uncompressed otherwise.
func Gzip(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A Range request is answered uncompressed: http.ServeContent sets the
		// range's Content-Length (and Content-Range) in identity bytes, so a
		// compressed body came out shorter than its declared length.
		if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") || r.Header.Get("Range") != "" {
			next.ServeHTTP(w, r)
			return
		}
		// Set BEFORE next.ServeHTTP — http.ServeContent reads Content-Encoding
		// to decide whether to set Content-Length. Setting it lazily in Write()
		// is too late: ServeContent has already called WriteHeader with the
		// uncompressed length → browser sees ERR_CONTENT_LENGTH_MISMATCH.
		// The handler may still remove it; gzipWriter then doesn't compress.
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Del("Content-Length")
		gw := &gzipWriter{ResponseWriter: w}
		defer gw.close()
		next.ServeHTTP(gw, r)
	})
}
