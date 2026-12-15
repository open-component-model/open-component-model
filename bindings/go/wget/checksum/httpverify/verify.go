// Package httpverify runs a resolved [checksum.Policy] over a downloaded body
// or a source's advertised response headers (RFC 9530 Content-Digest and the
// x-checksum-* family). Verify checks a fully read response body against its
// headers; Peek issues a single credentialed HEAD, and requests the SHA-256
// checksum file next to the artifact when the headers advertise nothing. Both the
// wget input method and the access resource repository use it so both paths
// verify identically.
package httpverify

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"

	checksumhttpv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/checksum/http/v1alpha1/spec"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/wget/checksum"
	"ocm.software/open-component-model/bindings/go/wget/httpauth"
	"ocm.software/open-component-model/bindings/go/wget/internal/download"
)

// Verify resolves policy against a fully read response body. header is the
// response header and computed the digests of the body keyed by OCM name (see
// [DigestAlgorithms]). A checksum advertised in header whose value mismatches the
// body is a hard error.
func Verify(ctx context.Context, artifactURL string, policy checksum.Policy, header http.Header, computed download.Computed) error {
	_, _, err := checksum.Resolve(ctx, policy, checksum.Input{
		URL:      artifactURL,
		Headers:  header,
		Computed: computed.Content,
	})
	return err
}

// PeekRequest mirrors the artifact download's representation-selecting inputs
// so the HEAD probes the same representation the body download would fetch.
type PeekRequest struct {
	URL        string
	Header     map[string][]string
	Body       []byte
	NoRedirect bool
}

// Peek resolves policy against the source WITHOUT downloading the body: a
// single credentialed HEAD harvests response headers and returns the first
// advertised digest whose algorithm appears in prefer (empty means
// [checksum.All]). When the headers advertise nothing and prefer allows SHA-256,
// the SHA-256 checksum file next to the artifact (<artifact URL>.sha256, the
// Maven convention) is requested the same way. Redirects are refused when
// NoRedirect is set or credentials are attached, so a 3xx cannot forward
// Authorization across an origin change.
func Peek(
	ctx context.Context,
	baseClient *http.Client,
	credentials runtime.Typed,
	req PeekRequest,
	policy checksum.Policy,
	prefer []checksum.Algorithm,
) (checksum.Expected, bool, error) {
	if baseClient == nil {
		baseClient = http.DefaultClient
	}

	// newRequest builds a request with the artifact request's headers,
	// credentials and redirect policy.
	newRequest := func(method, target string, body []byte) (*http.Client, *http.Request, error) {
		var r io.Reader
		if len(body) > 0 {
			r = bytes.NewReader(body)
		}
		httpReq, err := http.NewRequestWithContext(ctx, method, target, r)
		if err != nil {
			return nil, nil, fmt.Errorf("cannot build %s request for %q: %w", method, target, err)
		}
		for k, vals := range req.Header {
			for _, v := range vals {
				httpReq.Header.Add(k, v)
			}
		}
		client := baseClient
		if credentials != nil {
			if err := httpauth.Apply(ctx, httpReq, &client, credentials); err != nil {
				return nil, nil, fmt.Errorf("cannot apply credentials for checksum peek: %w", err)
			}
		}
		if req.NoRedirect || credentials != nil {
			clone := *client
			clone.CheckRedirect = func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			}
			client = &clone
		}
		return client, httpReq, nil
	}

	// HEAD the artifact URL to harvest response headers. A failure (e.g. 405)
	// is not fatal: fall through with empty headers so ResolveAdvertised can
	// report "nothing advertised".
	headers := http.Header{}
	client, httpReq, err := newRequest(http.MethodHead, req.URL, req.Body)
	if err != nil {
		return checksum.Expected{}, false, err
	}
	if resp, herr := client.Do(httpReq); herr == nil {
		headers = resp.Header
		_ = resp.Body.Close()
	} else {
		slog.DebugContext(ctx, "httpverify: HEAD failed; falling through with empty headers",
			"url", req.URL, "err", herr)
	}

	exp, ok, err := checksum.ResolveAdvertised(ctx, policy, checksum.Input{
		URL:     req.URL,
		Headers: headers,
	}, prefer)
	// A checksum file describes the file at a URL, not a response selected by a
	// request body.
	if err != nil || ok || len(req.Body) > 0 || (len(prefer) > 0 && !slices.Contains(prefer, checksum.SHA256)) {
		return exp, ok, err
	}
	if value, found := checksumFile(ctx, newRequest, req.URL); found {
		return checksum.Expected{Algorithm: checksum.SHA256, Value: value}, true, nil
	}
	return exp, ok, nil
}

// checksumFile returns the SHA-256 in <artifactURL>.sha256. found is false when
// the file cannot be read or holds no SHA-256 as its first field.
func checksumFile(
	ctx context.Context,
	newRequest func(method, target string, body []byte) (*http.Client, *http.Request, error),
	artifactURL string,
) (string, bool) {
	u, err := url.Parse(artifactURL)
	if err != nil || u.Path == "" {
		return "", false
	}
	u.Path += ".sha256"
	if u.RawPath != "" {
		u.RawPath += ".sha256"
	}
	client, httpReq, err := newRequest(http.MethodGet, u.String(), nil)
	if err != nil {
		return "", false
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		slog.DebugContext(ctx, "httpverify: checksum file request failed", "url", artifactURL, "err", err)
		return "", false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	if err != nil {
		return "", false
	}
	fields := strings.Fields(string(body))
	if len(fields) == 0 || len(fields[0]) != hex.EncodedLen(checksum.SHA256.Hash.Size()) {
		return "", false
	}
	if _, err := hex.DecodeString(fields[0]); err != nil {
		return "", false
	}
	slog.DebugContext(ctx, "httpverify: digest read from checksum file", "url", artifactURL)
	return strings.ToLower(fields[0]), true
}

// PolicyForMode adapts a wire [checksumhttpv1alpha1.ChecksumMode] to a body-
// verification Policy: Require fails when nothing is advertised, Prefer records
// SHA-256 unverified, Skip performs no verification (ok=false). Empty is Prefer.
func PolicyForMode(mode checksumhttpv1alpha1.ChecksumMode) (checksum.Policy, bool) {
	switch mode.Normalize() {
	case checksumhttpv1alpha1.ChecksumModeRequire:
		return checksum.Policy{Sources: checksum.BuiltinSources(), OnMissing: checksum.Fail}, true
	case checksumhttpv1alpha1.ChecksumModePrefer:
		return checksum.Policy{Sources: checksum.BuiltinSources(), OnMissing: checksum.Compute}, true
	default: // Skip
		return checksum.Policy{}, false
	}
}

// DigestAlgorithms maps a policy's required algorithms to download digest
// options keyed by OCM name, so the download computes them all in one pass.
func DigestAlgorithms(policy checksum.Policy) []download.DigestAlgorithm {
	required := checksum.RequiredAlgorithms(policy)
	out := make([]download.DigestAlgorithm, 0, len(required))
	for _, alg := range required {
		out = append(out, download.DigestAlgorithm{
			Name: alg.OCMName,
			New:  alg.New,
		})
	}
	return out
}
