// Package redact removes credentials and presigned parameters from the errors of
// failed registry requests.
package redact

import (
	"errors"
	"net/url"

	"github.com/oras-project/oras-go/v3/registry/remote/errcode"

	ocmhttp "ocm.software/open-component-model/bindings/go/http"
)

// Error redacts the request URL of a failed registry request in place and
// returns err: the *url.Error of a transport failure (see
// [ocmhttp.RedactError]) and the URL of an oras *errcode.ErrorResponse. A
// registry may redirect a blob to a presigned URL, and both carry the redirect
// target. Call it on the error oras returns, before wrapping it.
func Error(err error) error {
	err = ocmhttp.RedactError(err)
	var resp *errcode.ErrorResponse
	if errors.As(err, &resp) && resp.URL != nil {
		if u, perr := url.Parse(ocmhttp.RedactURL(resp.URL.String())); perr == nil {
			resp.URL = u
		}
	}
	return err
}
