package http_test

import (
	"errors"
	"fmt"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	ocmhttp "ocm.software/open-component-model/bindings/go/http"
)

func TestRedactURL(t *testing.T) {
	tests := []struct {
		name, in, want string
	}{
		{"query values", "https://bucket.s3/obj?X-Amz-Signature=secret&X-Amz-Expires=300", "https://bucket.s3/obj?X-Amz-Signature=REDACTED&X-Amz-Expires=REDACTED"},
		{"repeated and empty values", "https://host/p?a=1&a=2&b=", "https://host/p?a=REDACTED&a=REDACTED&b=REDACTED"},
		{"bare parameter may be the token", "https://host/p?s3cr3t&x=1", "https://host/p?REDACTED&x=REDACTED"},
		{"empty query", "https://host/p?", "https://host/p"},
		{"userinfo", "https://user:pass@host/path", "https://host/path"},
		{"fragment", "https://host/path#token=secret", "https://host/path"},
		{"clean", "https://host/path", "https://host/path"},
		{"opaque", "user:pass@host/path", "<redacted url>"},
		{"invalid", "http://[::1", "<redacted url>"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, ocmhttp.RedactURL(tt.in))
		})
	}
}

func TestRedactError(t *testing.T) {
	t.Run("redacts a url.Error and keeps the chain", func(t *testing.T) {
		r := require.New(t)
		cause := errors.New("connection refused")
		var err error = &url.Error{
			Op:  "Get",
			URL: "https://bucket.s3/obj?X-Amz-Signature=secret",
			Err: cause,
		}

		got := fmt.Errorf("download failed: %w", ocmhttp.RedactError(err))
		r.NotContains(got.Error(), "secret")
		r.Contains(got.Error(), `Get "https://bucket.s3/obj?X-Amz-Signature=REDACTED"`)
		r.ErrorIs(got, cause)
	})

	t.Run("leaves other errors unchanged", func(t *testing.T) {
		err := errors.New("other")
		require.Equal(t, err, ocmhttp.RedactError(err))
		require.NoError(t, ocmhttp.RedactError(nil))
	})
}

// net/http flattens an unparsable redirect Location into the cause text:
// failed to parse Location header "<loc>": parse "<loc>": ...
func TestRedactErrorRedactsLocationInCause(t *testing.T) {
	r := require.New(t)
	const loc = "https://bucket.s3/chart.tgz?X-Amz-Signature=S3CR3T-canary#%zz"
	perr := &url.Error{Op: "parse", URL: loc, Err: url.EscapeError("%zz")}
	var err error = &url.Error{
		Op:  "Get",
		URL: "https://repo/chart.tgz",
		// mirrors net/http client.go, which flattens the parse error with %v
		Err: fmt.Errorf("failed to parse Location header %q: %v", loc, perr), //nolint:errorlint // see above
	}

	got := ocmhttp.RedactError(err)
	r.NotContains(got.Error(), "S3CR3T-canary")
	r.Contains(got.Error(), "failed to parse Location header")
	r.Contains(got.Error(), `invalid URL escape "%zz"`)
	var urlErr *url.Error
	r.ErrorAs(got, &urlErr)
}
