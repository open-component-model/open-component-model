//go:build !odg_ui

package ui

import (
	"io"
	"net/http"
)

// Built reports whether the binary carries the dashboard.
const Built = false

// Handler says at / that the binary was built without the dashboard, and knows no other
// path.
func Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !readOnly(w, r) {
			return
		}
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		header := w.Header()
		header.Set("Content-Type", "text/plain; charset=utf-8")
		header.Set("Cache-Control", cacheRevalidate)
		header.Set("X-Content-Type-Options", "nosniff")
		if r.Method == http.MethodHead {
			return
		}
		_, _ = io.WriteString(w, NotBuiltHint+"\n")
	})
}
