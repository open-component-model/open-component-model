package http

import (
	"errors"
	"net/url"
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
// itself be the token and is replaced whole. A URL that can't be parsed, or an
// opaque one ("user:pass@host/path" parses with "user" as the scheme and keeps
// the rest verbatim), is replaced whole.
func RedactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" {
		return redactedURL
	}
	u.User = nil
	u.RawQuery = redactQuery(u.RawQuery)
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""
	return u.String()
}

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
