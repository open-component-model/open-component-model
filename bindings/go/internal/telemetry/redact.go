package telemetry

import (
	"net/url"
	"regexp"
	"strings"
)

// urlInText matches an absolute URL up to the next space or double quote, the
// form in which net/http and oras put a URL into an error message. It does not
// stop at an apostrophe, because a URL path may hold one before the query.
var urlInText = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://[^\s"<>]+`)

// userinfoInURL matches the "://" of a URL and the userinfo after it.
var userinfoInURL = regexp.MustCompile(`://[^/]*@`)

// queryInText matches the query or fragment of a relative URL up to the next
// space or double quote. net/http quotes such a URL when a Location header does
// not parse. The "key=" is required, so a question mark in prose or a reference
// like "owner/repo#12" stays.
var queryInText = regexp.MustCompile(`[?#][^\s"<>=]+=[^\s"<>]*`)

// urlTrailer holds the characters that end a sentence or a quote, not a URL.
const urlTrailer = ".,:;)]'"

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

// RedactText returns s with every absolute URL in it passed through [RedactURL],
// and with the query and fragment of every relative URL cut.
// Punctuation and a closing single quote after a URL stay in place.
func RedactText(s string) string {
	s = urlInText.ReplaceAllStringFunc(s, func(match string) string {
		trimmed := strings.TrimRight(match, urlTrailer)
		// A match may hold several URLs, such as "'https://a','https://b'", and
		// RedactURL finds only the userinfo of the first.
		redacted := userinfoInURL.ReplaceAllString(RedactURL(trimmed), "://")
		return redacted + match[len(trimmed):]
	})
	return queryInText.ReplaceAllStringFunc(s, func(match string) string {
		return match[len(strings.TrimRight(match, urlTrailer)):]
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
