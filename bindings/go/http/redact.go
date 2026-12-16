package http

import (
	"errors"
	"net/url"
)

// redactedURL replaces a URL that can't be parsed into a safe form.
const redactedURL = "<redacted url>"

// RedactURL returns raw without userinfo, query and fragment, so credentials and
// presigned parameters never reach logs or errors. A URL that can't be parsed, or
// an opaque one ("user:pass@host/path" parses with "user" as the scheme and keeps
// the rest verbatim), is replaced whole.
func RedactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" {
		return redactedURL
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""
	return u.String()
}

// RedactError redacts the URL of the first *url.Error in err's chain in place and
// returns err. http.Client.Do returns such an error carrying the full request URL;
// after a redirect that is the redirect target, often a presigned URL that no
// caller-side sanitizing covers. net/http masks only the password, not the query.
// Call it on the error Do returns, before wrapping it: fmt.Errorf renders the
// message when it wraps, so redacting afterwards doesn't change the text.
// Other errors and nil are returned unchanged.
func RedactError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		urlErr.URL = RedactURL(urlErr.URL)
	}
	return err
}
