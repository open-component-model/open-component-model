package ui

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/server"
)

// PathConfig is where the dashboard loads its configuration from, before its own code.
const PathConfig = "/dynamic/config.js"

// configVariable is the global the dashboard reads the base URL of the API from.
const configVariable = "window.REACT_APP_DELIVERY_SERVICE_API_URL"

// NotBuiltHint is what a binary built without the dashboard answers where it would be.
const NotBuiltHint = "UI not built; build with -tags odg_ui"

// New returns the part of the service that serves the dashboard and its configuration.
// It belongs to the api role. Its routes are not traced.
func New(_ context.Context, rt *server.Runtime) (server.Component, error) {
	if rt == nil || rt.ODG == nil || rt.ODG.Server == nil {
		return server.Component{}, errors.New("the dashboard needs the server section of odg.config.ocm.software")
	}
	config := ConfigScript(rt.ODG.Server.URL())
	dashboard := Handler()

	return server.Component{
		Mount: func(router server.Router) error {
			router.HandleUntraced("GET "+PathConfig, config)
			// "GET /" and not "/": a request with another method for a path nothing
			// else serves is then answered 405 by the router, not with a page.
			router.HandleUntraced("GET /", dashboard)
			return nil
		},
	}, nil
}

// ConfigScript serves the script that tells the dashboard the base URL of the API:
//
//	window.REACT_APP_DELIVERY_SERVICE_API_URL = '<baseURL>';
func ConfigScript(baseURL string) http.Handler {
	script := configVariable + " = " + quoteJS(baseURL) + ";\n"

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !readOnly(w, r) {
			return
		}
		header := w.Header()
		header.Set("Content-Type", "text/javascript; charset=utf-8")
		header.Set("Content-Length", strconv.Itoa(len(script)))
		header.Set("Cache-Control", cacheRevalidate)
		header.Set("X-Content-Type-Options", "nosniff")
		if r.Method == http.MethodHead {
			return
		}
		_, _ = io.WriteString(w, script)
	})
}

// quoteJS returns a value as a single-quoted JavaScript string literal. Besides the
// quote and the backslash it escapes what ends a line in JavaScript, control
// characters, and "<", so that the literal cannot close a script element either.
func quoteJS(value string) string {
	const hex = "0123456789abcdef"

	var quoted strings.Builder
	quoted.Grow(len(value) + 2)
	quoted.WriteByte('\'')
	for _, char := range value {
		switch {
		case char == '\'' || char == '\\':
			quoted.WriteByte('\\')
			quoted.WriteRune(char)
		case char == '\n':
			quoted.WriteString(`\n`)
		case char == '\r':
			quoted.WriteString(`\r`)
		case char == '\u2028':
			quoted.WriteString(`\u2028`)
		case char == '\u2029':
			quoted.WriteString(`\u2029`)
		case char < 0x20 || char == '<':
			quoted.WriteString(`\x`)
			quoted.WriteByte(hex[char>>4])
			quoted.WriteByte(hex[char&0xf])
		default:
			quoted.WriteRune(char)
		}
	}
	quoted.WriteByte('\'')
	return quoted.String()
}
