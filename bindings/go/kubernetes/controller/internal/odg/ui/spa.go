package ui

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"time"
)

const (
	// indexFile is the entry page of the dashboard.
	indexFile = "index.html"
	// hashedDir holds the files whose names carry the hash of their content.
	hashedDir = "assets/"

	// cacheImmutable is for files whose name changes with their content.
	cacheImmutable = "public, max-age=31536000, immutable"
	// cacheRevalidate is for everything a new build replaces under the same name: it
	// may be stored, and is asked for again before it is used.
	cacheRevalidate = "no-cache"
)

// servicePrefixes are the paths that belong to the API surfaces of the service. A path
// below them that no route answers does not exist; it is never the dashboard.
func servicePrefixes() []string {
	return []string{"/api/", "/auth/", "/dynamic/"}
}

// newHandler serves a build of the dashboard.
//
// A file of the build is served as it is: cacheable for good below assets/, where the
// build names files by the hash of their content, to be revalidated otherwise. A path
// that is no file is answered with the entry page, because the dashboard routes in the
// browser, but only where a browser navigates: the request accepts HTML, the path names
// no file (it has no extension) and is not one of the service. Everything else is 404,
// so that a client of the API never gets a page where it expects an error.
func newHandler(files fs.FS) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !readOnly(w, r) {
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")

		requested := path.Clean("/" + r.URL.Path)
		name := strings.TrimPrefix(requested, "/")
		if name == "" {
			name = indexFile
		}

		err := serveFile(w, r, files, name)
		if !errors.Is(err, fs.ErrNotExist) {
			if err != nil {
				http.Error(w, "the dashboard cannot be read", http.StatusInternalServerError)
			}
			return
		}

		if !navigation(r, requested) {
			http.NotFound(w, r)
			return
		}
		if err := serveFile(w, r, files, indexFile); err != nil {
			http.NotFound(w, r)
		}
	})
}

// readOnly reports whether a request reads; any other is answered here.
func readOnly(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	w.Header().Set("Allow", "GET, HEAD")
	http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
	return false
}

// navigation reports whether a request for a path that is no file is a browser opening
// a page of the dashboard.
func navigation(r *http.Request, requested string) bool {
	if path.Ext(requested) != "" {
		return false
	}
	for _, prefix := range servicePrefixes() {
		if strings.HasPrefix(requested+"/", prefix) {
			return false
		}
	}
	for _, accepted := range r.Header.Values("Accept") {
		if strings.Contains(strings.ToLower(accepted), "text/html") {
			return true
		}
	}
	return false
}

// serveFile answers with a file of the build. It returns an error matching
// [fs.ErrNotExist], and has written nothing, when the build has no such file.
func serveFile(w http.ResponseWriter, r *http.Request, files fs.FS, name string) error {
	file, err := files.Open(name)
	if err != nil {
		if errors.Is(err, fs.ErrInvalid) {
			return fs.ErrNotExist
		}
		return err
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return err
	}
	if info.IsDir() {
		return fs.ErrNotExist
	}

	content, ok := file.(io.ReadSeeker)
	if !ok {
		data, err := io.ReadAll(file)
		if err != nil {
			return err
		}
		content = bytes.NewReader(data)
	}

	cache := cacheRevalidate
	if strings.HasPrefix(name, hashedDir) {
		cache = cacheImmutable
	}
	w.Header().Set("Cache-Control", cache)
	// The build has no modification times: without one, no Last-Modified is sent.
	http.ServeContent(w, r, name, time.Time{}, content)
	return nil
}
