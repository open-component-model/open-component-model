package redact_test

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/oras-project/oras-go/v3/registry/remote/errcode"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/oci/redact"
)

func TestError(t *testing.T) {
	const secret = "S3CR3T-canary"

	t.Run("registry error response", func(t *testing.T) {
		r := require.New(t)
		target, err := url.Parse("https://bucket.s3/blob?X-Amz-Signature=" + secret)
		r.NoError(err)
		resp := &errcode.ErrorResponse{Method: http.MethodGet, URL: target, StatusCode: http.StatusInternalServerError}

		got := fmt.Errorf("fetch: %w", redact.Error(resp))
		r.NotContains(got.Error(), secret)
		r.Contains(got.Error(), "X-Amz-Signature=REDACTED")
		var errResp *errcode.ErrorResponse
		r.ErrorAs(got, &errResp)
		r.Equal(http.StatusInternalServerError, errResp.StatusCode)
	})

	t.Run("transport error", func(t *testing.T) {
		err := redact.Error(&url.Error{Op: "Get", URL: "https://bucket.s3/blob?X-Amz-Signature=" + secret, Err: errors.New("refused")})
		require.NotContains(t, err.Error(), secret)
	})

	t.Run("other errors and nil", func(t *testing.T) {
		err := errors.New("other")
		require.Equal(t, err, redact.Error(err))
		require.NoError(t, redact.Error(nil))
	})
}
