// Package redact removes secrets from URLs and from errors that quote URLs, so both are safe
// to write to logs, error messages and status conditions.
package redact

import (
	"log/slog"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// invalidURL stands in for a URL that cannot be reduced to its safe parts.
const invalidURL = "<invalid url>"

// URL returns raw without userinfo, query and fragment, the parts that carry credentials,
// tokens and presigned signatures.
func URL(raw string) string {
	u, err := url.Parse(raw)
	// "user:pass@host/path" parses as scheme "user" and keeps the rest in Opaque, which String prints as is.
	if err != nil || strings.Contains(u.Opaque, "@") {
		return invalidURL
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""

	return u.String()
}

// Error returns err with the URL of every *url.Error in its tree redacted in the message, as
// net/http and url.Parse report the full URL there. The result unwraps to err.
func Error(err error) error {
	if err == nil {
		return nil
	}

	var raws []string
	collect(err, &raws)
	// Longest first: a URL that is the prefix of another one must not cut it in two.
	slices.SortFunc(raws, func(a, b string) int { return len(b) - len(a) })

	msg := err.Error()
	redacted := msg
	for _, raw := range raws {
		safe := URL(raw)
		redacted = strings.ReplaceAll(redacted, raw, safe)
		// url.Error prints its URL with %q.
		quoted := strconv.Quote(raw)
		redacted = strings.ReplaceAll(redacted, quoted[1:len(quoted)-1], safe)
	}
	if redacted == msg {
		return err
	}

	return &redactedError{msg: redacted, cause: err}
}

// SecretURL is a URL that may carry credentials. fmt and slog print it as [URL] returns it,
// so the raw value is only reachable through an explicit string conversion.
type SecretURL string

type redactedError struct {
	msg   string
	cause error
}

func (u SecretURL) String() string { return URL(string(u)) }

func (u SecretURL) GoString() string { return strconv.Quote(u.String()) }

func (u SecretURL) LogValue() slog.Value { return slog.StringValue(u.String()) }

func (e *redactedError) Error() string { return e.msg }

func (e *redactedError) Unwrap() error { return e.cause }

func collect(err error, raws *[]string) {
	if err == nil {
		return
	}
	if urlErr, ok := err.(*url.Error); ok && urlErr.URL != "" { //nolint:errorlint // every level of the tree is visited below
		*raws = append(*raws, urlErr.URL)
	}
	switch wrapped := err.(type) { //nolint:errorlint // this is the unwrapping
	case interface{ Unwrap() error }:
		collect(wrapped.Unwrap(), raws)
	case interface{ Unwrap() []error }:
		for _, e := range wrapped.Unwrap() {
			collect(e, raws)
		}
	}
}
