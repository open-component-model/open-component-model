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

// BodyChecks resolves a checksum before reading a response and verifies its
// streamed bytes. Headers take precedence over the SHA-256 checksum file, which
// is fetched lazily at most once per blob when checksumFile is true, only for
// GET requests without a body. Each response's headers are resolved
// independently, so concurrent readers cannot overwrite each other's expected
// checksum. The client must permit a checksum-file request while the artifact
// response is still open.
func BodyChecks(ctx context.Context, client *http.Client, credentials runtime.Typed, req download.Request, policy checksum.Policy, allowChecksumFile bool) (download.HeaderCheck, download.Verifier) {
	if client == nil {
		client = ocmhttp.New()
	}
	newRequest := newRequestBuilder(ctx, client, credentials, PeekRequest{
		Header: req.Header, NoRedirect: req.NoRedirect,
	})
	file := sync.OnceValues(func() (string, bool) {
		return checksumFile(ctx, newRequest, req.URL)
	})
	fileAllowed := allowChecksumFile && (req.Verb == "" || req.Verb == http.MethodGet) && len(req.Body) == 0 && checksumFileAllowed(policy, nil)
	expect := func(header http.Header) (checksum.Expected, bool, error) {
		in := checksum.Input{URL: sanitizeURL(req.URL), Headers: header}
		exp, ok, err := checksum.ResolveAdvertised(ctx, policy, in, nil)
		if err != nil || ok {
			return exp, ok, err
		}
		if fileAllowed {
			if value, found := file(); found {
				return checksum.Expected{Algorithm: checksum.SHA256, Value: value}, true, nil
			}
		}
		return checksum.Expect(ctx, policy, in, nil)
	}
	check := func(header http.Header) error {
		_, _, err := expect(header)
		return err
	}
	verify := func(header http.Header, computed download.Computed) error {
		exp, ok, err := expect(header)
		if err != nil || !ok {
			return err
		}
		return checksum.Verify(computed.Content, exp)
	}
	return check, verify
}
