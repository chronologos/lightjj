//go:build embed

package main

import (
	"embed"
	"io/fs"
	"log"
	"mime"
	"net/http"

	"github.com/chronologos/lightjj/internal/api"
)

//go:embed all:frontend-dist
var embeddedFrontend embed.FS

// frontendHandler serves the embedded build, with this run's token (run) in
// the page (api.ServeFrontend).
func frontendHandler(run string) http.Handler {
	// Go's mime table doesn't know .webmanifest; without this the manifest
	// is served as text/plain (content-sniffed), which strict PWA validators flag.
	_ = mime.AddExtensionType(".webmanifest", "application/manifest+json")
	sub, err := fs.Sub(embeddedFrontend, "frontend-dist")
	if err != nil {
		log.Fatalf("failed to load frontend: %v", err)
	}
	return api.ServeFrontend(sub, run)
}
