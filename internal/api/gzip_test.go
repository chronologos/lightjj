package api

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGzip_Compresses(t *testing.T) {
	payload := strings.Repeat("hello world\n", 100)
	h := Gzip(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(payload))
	}))

	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	assert.Equal(t, "gzip", w.Header().Get("Content-Encoding"))
	assert.Less(t, w.Body.Len(), len(payload), "compressed body should be smaller")

	gr, err := gzip.NewReader(w.Body)
	require.NoError(t, err)
	decompressed, err := io.ReadAll(gr)
	require.NoError(t, err)
	assert.Equal(t, payload, string(decompressed))
}

func TestGzip_SkipsWhenNotAccepted(t *testing.T) {
	h := Gzip(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("plain"))
	}))

	req := httptest.NewRequest("GET", "/", nil)
	// No Accept-Encoding header
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	assert.Empty(t, w.Header().Get("Content-Encoding"))
	assert.Equal(t, "plain", w.Body.String())
}

func TestGzip_EmptyBody(t *testing.T) {
	h := Gzip(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	assert.Equal(t, http.StatusNoContent, w.Code)
	// Lazy gzip.Writer init means no body bytes written (no gzip trailer).
	// Content-Encoding IS still set — cosmetically odd on 204 but browsers
	// don't care, and setting it pre-handler is required for http.ServeContent
	// to suppress Content-Length (see Gzip() comment).
	assert.Equal(t, 0, w.Body.Len())
}

func TestGzip_ServeContent(t *testing.T) {
	// http.ServeContent sets Content-Length from the file size. The middleware
	// must set Content-Encoding BEFORE the handler runs so ServeContent knows
	// to suppress that header (browser otherwise sees ERR_CONTENT_LENGTH_MISMATCH).
	payload := strings.Repeat("x", 1000)
	h := Gzip(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "test.txt", time.Time{}, strings.NewReader(payload))
	}))

	req := httptest.NewRequest("GET", "/test.txt", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "gzip", w.Header().Get("Content-Encoding"))
	// ServeContent should NOT have set Content-Length (it checks Content-Encoding first).
	assert.Empty(t, w.Header().Get("Content-Length"))

	gr, err := gzip.NewReader(w.Body)
	require.NoError(t, err)
	decompressed, err := io.ReadAll(gr)
	require.NoError(t, err)
	assert.Equal(t, payload, string(decompressed))
}

func TestGzip_Unwrap(t *testing.T) {
	// Locks in that Unwrap() exists — ResponseController relies on it to reach
	// the underlying writer for SetWriteDeadline on the SSE path.
	gw := &gzipWriter{ResponseWriter: httptest.NewRecorder()}
	var _ interface{ Unwrap() http.ResponseWriter } = gw
	assert.NotNil(t, gw.Unwrap())
}

// readBody decodes a recorded body the way a client does: by its
// Content-Encoding header, not by guessing.
func readBody(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	if w.Header().Get("Content-Encoding") != "gzip" {
		return w.Body.String()
	}
	gr, err := gzip.NewReader(bytes.NewReader(w.Body.Bytes()))
	require.NoError(t, err)
	b, err := io.ReadAll(gr)
	require.NoError(t, err)
	return string(b)
}

func TestGzip_HandlerDropsContentEncoding(t *testing.T) {
	// A handler that takes the header away (as net/http's file server does on
	// its error path) gets its body sent as written: compressing it anyway sent
	// gzip bytes labelled as plain text.
	h := Gzip(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Del("Content-Encoding")
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte("not here\n"))
	}))
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Empty(t, w.Header().Get("Content-Encoding"))
	assert.Equal(t, "not here\n", w.Body.String())
}

func TestGzip_HandlerSetsOtherEncoding(t *testing.T) {
	// A body the handler already encoded is not encoded again.
	h := Gzip(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "br")
		w.Write([]byte("brotli bytes"))
	}))
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Accept-Encoding", "gzip, br")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)

	assert.Equal(t, "br", w.Header().Get("Content-Encoding"))
	assert.Equal(t, "brotli bytes", w.Body.String())
}

// TestGzip_FrontendErrors is the production chain for a path no route takes
// (an untabbed /api/... included): Gzip around the frontend's file server,
// whose error replies drop Content-Encoding (Go 1.23+). Each answer must read
// back as what was sent, whatever its status; a Range request (whose
// Content-Length ServeContent sets in identity bytes) is answered uncompressed.
func TestGzip_FrontendErrors(t *testing.T) {
	files := fstest.MapFS{
		"index.html": {Data: []byte("<html>" + RunMetaPlaceholder + "</html>")},
		"app.js":     {Data: []byte(strings.Repeat("console.log(1);\n", 50))},
	}
	h := Gzip(ServeFrontend(files, "run"))

	for _, tc := range []struct {
		name, path, rng string
		code            int
		body            string
	}{
		{"missing path", "/nonexistent", "", http.StatusNotFound, "404 page not found\n"},
		{"untabbed api path", "/api/log", "", http.StatusNotFound, "404 page not found\n"},
		{"unsatisfiable range", "/app.js", "bytes=99999-", http.StatusRequestedRangeNotSatisfiable, "invalid range: failed to overlap\n"},
		{"range", "/app.js", "bytes=0-99", http.StatusPartialContent, strings.Repeat("console.log(1);\n", 50)[:100]},
		{"asset", "/app.js", "", http.StatusOK, strings.Repeat("console.log(1);\n", 50)},
		{"page", "/", "", http.StatusOK, `<html><meta name="lightjj-run" content="run"></html>`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", tc.path, nil)
			req.Header.Set("Accept-Encoding", "gzip")
			if tc.rng != "" {
				req.Header.Set("Range", tc.rng)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)

			assert.Equal(t, tc.code, w.Code)
			assert.Equal(t, tc.body, readBody(t, w))
			if cl := w.Header().Get("Content-Length"); cl != "" {
				assert.Equal(t, strconv.Itoa(w.Body.Len()), cl, "declared length matches the bytes sent")
			}
			if tc.code == http.StatusOK {
				assert.Equal(t, "gzip", w.Header().Get("Content-Encoding"), "successful answers stay compressed")
			}
		})
	}
}
