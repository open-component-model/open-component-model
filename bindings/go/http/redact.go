package http

import (
	"errors"
	"net/url"
	"regexp"
	"strings"
)

// redactedURL replaces a URL that can't be parsed into a safe form.
const redactedURL = "<redacted url>"

// redactedValue replaces each query parameter value.
const redactedValue = "REDACTED"

// RedactURL returns raw without userinfo and fragment and with every query
// parameter value replaced by REDACTED, so credentials and presigned parameters
// never reach logs or errors while the parameter names stay visible for
// debugging. Names keep their order and escaping; a parameter without "=" may
// itself be the token and is replaced whole. A reference without a scheme
// ("TOKEN@github.com/o/r", "localhost:5000/repo:tag") is parsed as if it had
// one, like runtime.ParseURLAndAllowNoScheme does, and returned without it. A
// URL that can't be parsed is replaced whole.
func RedactURL(raw string) string {
	if raw == "" {
		return ""
	}
	noScheme := !leadingScheme.MatchString(raw) && !strings.HasPrefix(raw, "/")
	toParse := raw
	if noScheme {
		toParse = noSchemePrefix + raw
	}
	u, err := url.Parse(toParse)
	if err != nil || u.Opaque != "" {
		return redactedURL
	}
	u.User = nil
	u.RawQuery = redactQuery(u.RawQuery)
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""
	if noScheme {
		return strings.TrimPrefix(u.String(), noSchemePrefix)
	}
	return u.String()
}

// noSchemePrefix lets url.Parse read the host of a reference without a scheme.
const noSchemePrefix = "dummy://"

// leadingScheme matches a scheme (RFC 3986) at the start; "://" later in the
// query or fragment doesn't make a reference absolute.
var leadingScheme = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*://`)

// redactQuery keeps the names of a raw query and replaces the values.
func redactQuery(rawQuery string) string {
	if rawQuery == "" {
		return ""
	}
	params := strings.Split(rawQuery, "&")
	for i, param := range params {
		if name, _, ok := strings.Cut(param, "="); ok {
			params[i] = name + "=" + redactedValue
		} else {
			params[i] = redactedValue
		}
	}
	return strings.Join(params, "&")
}

// RedactError redacts the URL of the first *url.Error in err's chain in place and
// returns err. http.Client.Do returns such an error carrying the full request URL;
// after a redirect that is the redirect target, often a presigned URL that no
// caller-side sanitizing covers. net/http masks only the password, not the query.
// Call it on the error Do returns, before wrapping it: fmt.Errorf renders the
// message when it wraps, so redacting afterwards doesn't change the text.
// Other errors and nil are returned unchanged.
//
// The cause is not redacted: for an unparsable redirect Location, net/http
// quotes the Location verbatim into the cause text ("failed to parse Location
// header %q: %v"). That needs a broken server and leaks a short-lived,
// server-issued signature; go-containerregistry's redact.Error leaves it too.
func RedactError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		urlErr.URL = RedactURL(urlErr.URL)
	}
	return err
}
