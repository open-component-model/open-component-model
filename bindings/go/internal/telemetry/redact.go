package telemetry

import (
	"net/url"
	"regexp"
	"strings"
)

// urlInText matches an absolute URL up to the next space or quote, the form
// in which net/http and oras put a URL into an error message.
var urlInText = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://[^\s"'<>]+`)

// referencePrefix matches the optional "type::" and "scheme://" in front of the
// host of an OCM reference. A type holds no ":" or "@", so a "::" inside a
// password or an IPv6 host behind userinfo does not end it.
var referencePrefix = regexp.MustCompile(`^(?:[^:@]+::)?(?:[a-zA-Z][a-zA-Z0-9+.-]*://)?`)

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

// RedactReference returns the OCM component or repository reference ref without
// its userinfo, query and fragment. Unlike [RedactText] it also finds userinfo
// in a reference without a scheme, such as "oci::user:pass@registry.example/repo".
// An "@" after the first "/" stays, because it starts a digest or is part of a path.
func RedactReference(ref string) string {
	// Cut the userinfo before the query: a password may hold "?" or "#".
	ref = strings.Replace(ref, userinfoOf(ref), "", 1)
	if i := strings.IndexAny(ref, "?#"); i >= 0 {
		ref = ref[:i]
	}
	return ref
}

// userinfoOf returns the userinfo of ref with its closing "@", or "" if ref has none.
func userinfoOf(ref string) string {
	host, _, _ := strings.Cut(ref[len(referencePrefix.FindString(ref)):], "/")
	if i := strings.LastIndexByte(host, '@'); i > 0 {
		return host[:i+1]
	}
	return ""
}
