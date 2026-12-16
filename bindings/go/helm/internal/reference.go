package internal

import (
	"fmt"

	ocmhttp "ocm.software/open-component-model/bindings/go/http"
)

// ReferenceError reports that ref could not be used. A reference that carries
// userinfo or a query is reported redacted and without err: parse errors such
// as looseref's quote the reference verbatim, and they are no *url.Error that
// ocmhttp.RedactError could redact.
func ReferenceError(msg, ref string, err error) error {
	if safe := ocmhttp.RedactURL(ref); safe != ref {
		return fmt.Errorf("%s %q", msg, safe)
	}
	return fmt.Errorf("%s %q: %w", msg, ref, err)
}
