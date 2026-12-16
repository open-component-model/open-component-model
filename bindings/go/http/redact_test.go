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
		{"query", "https://bucket.s3/obj?X-Amz-Signature=secret", "https://bucket.s3/obj"},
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
		r.Contains(got.Error(), `Get "https://bucket.s3/obj"`)
		r.ErrorIs(got, cause)
	})

	t.Run("leaves other errors unchanged", func(t *testing.T) {
		err := errors.New("other")
		require.Equal(t, err, ocmhttp.RedactError(err))
		require.NoError(t, ocmhttp.RedactError(nil))
	})
}
