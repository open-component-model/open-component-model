package httpverify

import (
	"context"
	"net/http"
	"sync"

	ocmhttp "ocm.software/open-component-model/bindings/go/http"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/wget/checksum"
	"ocm.software/open-component-model/bindings/go/wget/internal/download"
)

// BodyVerifier resolves an expected checksum before reading a response and
// verifies its streamed bytes. Response headers take precedence over the
// SHA-256 checksum file, which is fetched lazily at most once per blob, only
// for GET requests without a body. Each response's headers are resolved
// independently, so concurrent readers cannot overwrite each other's expected
// checksum. The client must permit a checksum-file request while the artifact
// response is still open.
type BodyVerifier struct {
	client      *http.Client
	credentials runtime.Typed
	req         download.Request
	policy      checksum.Policy
	fileAllowed bool

	fileOnce  sync.Once
	fileValue string
	fileFound bool
}

// NewBodyVerifier constructs a [BodyVerifier] for req and policy.
func NewBodyVerifier(client *http.Client, credentials runtime.Typed, req download.Request, policy checksum.Policy) *BodyVerifier {
	if client == nil {
		client = ocmhttp.New()
	}
	return &BodyVerifier{
		client:      client,
		credentials: credentials,
		req:         req,
		policy:      policy,
		fileAllowed: (req.Verb == "" || req.Verb == http.MethodGet) && len(req.Body) == 0 && checksumFileAllowed(policy, nil),
	}
}

// CheckHeader verifies that header (or the fallback checksum file) satisfies
// the policy before the response body is read.
func (v *BodyVerifier) CheckHeader(ctx context.Context, header http.Header) error {
	_, _, err := v.expect(ctx, header)
	return err
}

// Verify checks computed digests against the expected checksum resolved for header.
func (v *BodyVerifier) Verify(ctx context.Context, header http.Header, computed download.Computed) error {
	exp, ok, err := v.expect(ctx, header)
	if err != nil || !ok {
		return err
	}
	return checksum.Verify(computed.Content, exp)
}

func (v *BodyVerifier) expect(ctx context.Context, header http.Header) (checksum.Expected, bool, error) {
	in := checksum.Input{URL: sanitizeURL(v.req.URL), Headers: header}
	exp, ok, err := checksum.ResolveAdvertised(ctx, v.policy, in, nil)
	if err != nil || ok {
		return exp, ok, err
	}
	if v.fileAllowed {
		if value, found := v.checksumFile(ctx); found {
			return checksum.Expected{Algorithm: checksum.SHA256, Value: value}, true, nil
		}
	}
	return checksum.Expect(ctx, v.policy, in, nil)
}

func (v *BodyVerifier) checksumFile(ctx context.Context) (string, bool) {
	v.fileOnce.Do(func() {
		newRequest := newRequestBuilder(ctx, v.client, v.credentials, PeekRequest{
			Header:     v.req.Header,
			NoRedirect: v.req.NoRedirect,
		})
		v.fileValue, v.fileFound = checksumFile(ctx, newRequest, v.req.URL)
	})
	return v.fileValue, v.fileFound
}
