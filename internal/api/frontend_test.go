package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServeFrontend_PageCarriesRun(t *testing.T) {
	files := fstest.MapFS{
		"index.html":           {Data: []byte("<head>" + RunMetaPlaceholder + "</head>")},
		"assets/app-1.js":      {Data: []byte("js")},
		"manifest.webmanifest": {Data: []byte("{}")},
	}
	h := ServeFrontend(files, "abc123")
	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		return w
	}

	page := get("/")
	require.Equal(t, http.StatusOK, page.Code)
	assert.Equal(t, `<head><meta name="lightjj-run" content="abc123"></head>`, page.Body.String())
	assert.Equal(t, "text/html; charset=utf-8", page.Header().Get("Content-Type"))
	// A cached page would carry an earlier run's token.
	assert.Equal(t, "no-store", page.Header().Get("Cache-Control"))

	// FileServer sends /index.html to "/", which carries the token.
	redirect := get("/index.html")
	assert.Equal(t, http.StatusMovedPermanently, redirect.Code)
	assert.Equal(t, "./", redirect.Header().Get("Location"))

	asset := get("/assets/app-1.js")
	require.Equal(t, http.StatusOK, asset.Code)
	assert.Equal(t, "js", asset.Body.String())
	assert.Empty(t, asset.Header().Get("Cache-Control"))
	assert.Equal(t, http.StatusNotFound, get("/missing.js").Code)
}

// The token the page is served with is the one GET /tabs sends and the one the
// dispatcher checks: a page from an earlier run is refused before its first list.
func TestServeFrontend_RunOfTheManager(t *testing.T) {
	withConfigDir(t)
	files := fstest.MapFS{"index.html": {Data: []byte(RunMetaPlaceholder)}}
	tm := NewTabManager(nil, nil)
	tm.Mux.Handle("/", ServeFrontend(files, tm.Run()))
	w := httptest.NewRecorder()
	tm.Mux.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	list := httptest.NewRecorder()
	tm.Mux.ServeHTTP(list, httptest.NewRequest("GET", "/tabs", nil))
	assert.Equal(t, `<meta name="lightjj-run" content="`+list.Header().Get(RunHeader)+`">`, w.Body.String())
}

// The placeholder build govulncheck runs embeds no index.html: serve what is there.
func TestServeFrontend_NoIndex(t *testing.T) {
	h := ServeFrontend(fstest.MapFS{"a.txt": {Data: []byte("a")}}, "abc")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/a.txt", nil))
	assert.Equal(t, "a", w.Body.String())
}

// The placeholder lives in frontend/index.html; without it the page would never
// get its token, and nothing else would notice.
func TestFrontendIndexHasRunPlaceholder(t *testing.T) {
	data, err := os.ReadFile("../../frontend/index.html")
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(string(data), RunMetaPlaceholder))
}
