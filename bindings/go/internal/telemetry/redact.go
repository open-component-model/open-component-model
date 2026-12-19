package telemetry

import (
	"net/url"
	"regexp"
	"strings"
)

// urlInText matches an absolute URL up to the next space or quote, the form
// in which net/http and oras put a URL into an error message.
var urlInText = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://[^\s"'<>]+`)

// RedactURL returns raw without its userinfo, query and fragment.
func RedactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return cutURL(raw)
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""
	return u.String()
}

// cutURL redacts a URL that does not parse, by cutting the text itself.
func cutURL(raw string) string {
	s, _, _ := strings.Cut(raw, "?")
	s, _, _ = strings.Cut(s, "#")
	scheme, rest, ok := strings.Cut(s, "://")
	if !ok {
		return s
	}
	host, path := rest, ""
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		host, path = rest[:i], rest[i:]
	}
	if i := strings.LastIndexByte(host, '@'); i >= 0 {
		host = host[i+1:]
	}
	return scheme + "://" + host + path
}

// RedactText returns s with every URL in it passed through [RedactURL].
// Punctuation that ends a sentence after a URL stays in place.
func RedactText(s string) string {
	if !strings.Contains(s, "://") {
		return s
	}
	return urlInText.ReplaceAllStringFunc(s, func(match string) string {
		trimmed := strings.TrimRight(match, ".,:;)]")
		return RedactURL(trimmed) + match[len(trimmed):]
	})
}
