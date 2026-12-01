//go:build odg_ui

package ui

import (
	"embed"
	"io/fs"
	"net/http"
)

// dist is the build of the dashboard ("task ui/build").
//
//go:embed all:dist
var dist embed.FS

// Built reports whether the binary carries the dashboard.
const Built = true

// Handler serves the embedded dashboard: its files, and its entry page for every other
// path a browser navigates to.
func Handler() http.Handler {
	files, err := fs.Sub(dist, "dist")
	if err != nil {
		// "dist" is a constant, valid path: fs.Sub cannot refuse it.
		panic(err)
	}
	return newHandler(files)
}
