package api

import (
	"bytes"
	"html"
	"io/fs"
	"net/http"
)

// RunMetaPlaceholder is the tag frontend/index.html carries for the run token
// (RunHeader). ServeFrontend fills it in, so a page has its run from its first
// byte: one whose first tab-list fetch failed still sends a token, and a page
// loaded from one run is refused by the next even before it has seen a list.
// Vite's dev server serves the file as written, so in dev mode the page sends
// no token until its first list (as every page did before).
const RunMetaPlaceholder = `<meta name="lightjj-run" content="">`

// ServeFrontend serves the built frontend in files, with this run's token
// (TabManager.Run) in the page at "/". The page is a per-run document, so it is
// sent no-store: a cached copy would carry an earlier run's token. That copy
// would only be refused, never act on another workspace, but each refusal costs
// the user a retry. (no-store may also keep the page out of a browser's
// back/forward cache; a page restored from it carries its own run's token and is
// refused by a later run like any other.)
// Everything else (hashed assets, icons, the manifest) is served from files as
// is, and so is everything when files has no index.html.
func ServeFrontend(files fs.FS, run string) http.Handler {
	static := http.FileServer(http.FS(files))
	index, err := fs.ReadFile(files, "index.html")
	if err != nil {
		return static
	}
	index = bytes.Replace(index, []byte(RunMetaPlaceholder),
		[]byte(`<meta name="lightjj-run" content="`+html.EscapeString(run)+`">`), 1)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// "/index.html" too would be the page, but FileServer redirects it to
		// "./", so it lands here.
		if r.URL.Path != "/" {
			static.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(index)
	})
}
