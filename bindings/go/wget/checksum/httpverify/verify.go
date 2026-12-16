// Package httpverify runs a resolved [checksum.Policy] over a downloaded body
// or a source's advertised response headers (RFC 9530 Content-Digest and the
// x-checksum-* family). BodyVerifier resolves a checksum before reading a
// response and verifies its streamed bytes, falling back to the SHA-256
// checksum file next to the artifact when headers advertise nothing. Peek uses
// HEAD and the same checksum file to pin an access digest without an artifact
// download.
package httpverify

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"

	checksumhttpv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/checksum/http/v1alpha1/spec"
	ocmhttp "ocm.software/open-component-model/bindings/go/http"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/wget/checksum"
	"ocm.software/open-component-model/bindings/go/wget/httpauth"
	"ocm.software/open-component-model/bindings/go/wget/internal/download"
)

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
// [checksum.All]). When the headers advertise nothing, policy has no stream
// source, and prefer allows SHA-256, the SHA-256 checksum file next to the
// artifact (<artifact URL>.sha256, the Maven convention) is requested the same
// way, unless the request has a body or HEAD did not return 2xx, 405, or 501.
// Callers must use this fast path only for artifacts fetched with GET.
// Redirects are refused when NoRedirect is set, credentials are attached, or
// auth headers (Authorization, Proxy-Authorization, Cookie) are present, so a
// 3xx cannot forward credentials across an origin change or scheme downgrade.
func Peek(
	ctx context.Context,
	baseClient *http.Client,
	credentials runtime.Typed,
	req PeekRequest,
	policy checksum.Policy,
	prefer []checksum.Algorithm,
) (checksum.Expected, bool, error) {
	newRequest := newRequestBuilder(ctx, baseClient, credentials, req)
	safeURL := sanitizeURL(req.URL)

	// HEAD the artifact URL to harvest response headers. A failure (e.g. 405)
	// is not fatal: fall through with empty headers so ResolveAdvertised can
	// report "nothing advertised".
	headers := http.Header{}
	var headStatus int
	client, httpReq, err := newRequest(http.MethodHead, req.URL, req.Body)
	if err != nil {
		return checksum.Expected{}, false, err
	}
	if resp, herr := client.Do(httpReq); herr == nil {
		headers = resp.Header
		headStatus = resp.StatusCode
		_ = resp.Body.Close()
	} else {
		slog.DebugContext(ctx, "httpverify: HEAD failed; falling through with empty headers",
			"url", safeURL, "err", sanitizeError(herr, safeURL))
	}

	exp, ok, err := checksum.ResolveAdvertised(ctx, policy, checksum.Input{
		URL:     safeURL,
		Headers: headers,
	}, prefer)
	// A checksum file describes the file at a URL, not a response selected by a
	// request body.
	if err != nil || ok || len(req.Body) > 0 || !checksumFileAllowed(policy, prefer) {
		return exp, ok, err
	}
	if !headAllowsChecksumFile(headStatus) {
		slog.DebugContext(ctx, "httpverify: skipping checksum file after artifact HEAD",
			"url", safeURL, "status", headStatus)
		return exp, false, nil
	}
	if value, found := checksumFile(ctx, newRequest, req.URL); found {
		return checksum.Expected{Algorithm: checksum.SHA256, Value: value}, true, nil
	}
	return exp, ok, nil
}

// headAllowsChecksumFile reports whether the artifact HEAD status permits
// falling back to the adjacent checksum file: 2xx confirms the artifact exists,
// while 405 and 501 mean the server does not support HEAD.
func headAllowsChecksumFile(status int) bool {
	return (status >= 200 && status < 300) ||
		status == http.StatusMethodNotAllowed ||
		status == http.StatusNotImplemented
}

// checksumFileAllowed reports whether policy and prefer permit falling back to
// a SHA-256 checksum file. A stream source stops resolution before any fallback.
func checksumFileAllowed(policy checksum.Policy, prefer []checksum.Algorithm) bool {
	if len(prefer) > 0 && !slices.Contains(prefer, checksum.SHA256) {
		return false
	}
	for _, src := range policy.Sources {
		if src.Type == checksum.SourceStream {
			return false
		}
	}
	return true
}

// sanitizeURL strips userinfo, query parameters and fragment so credentials
// and presigned tokens are not written to logs or error messages.
func sanitizeURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<invalid-url>"
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

// sanitizeError redacts the URL carried by a *url.Error so query tokens and
// userinfo are not written to logs.
func sanitizeError(err error, safeURL string) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		urlErr.URL = safeURL
	}
	return err
}

type requestBuilder func(method, target string, body []byte) (*http.Client, *http.Request, error)

func newRequestBuilder(ctx context.Context, baseClient *http.Client, credentials runtime.Typed, req PeekRequest) requestBuilder {
	if baseClient == nil {
		baseClient = http.DefaultClient
	}
	return func(method, target string, body []byte) (*http.Client, *http.Request, error) {
		var r io.Reader
		if len(body) > 0 {
			r = bytes.NewReader(body)
		}
		httpReq, err := http.NewRequestWithContext(ctx, method, target, r)
		if err != nil {
			return nil, nil, fmt.Errorf("cannot build %s request for %q: %w", method, sanitizeURL(target), ocmhttp.RedactError(err))
		}
		for k, vals := range req.Header {
			for _, v := range vals {
				httpReq.Header.Add(k, v)
			}
		}
		client := baseClient
		if credentials != nil {
			if err := httpauth.Apply(ctx, httpReq, &client, credentials); err != nil {
				return nil, nil, fmt.Errorf("cannot apply credentials for checksum request: %w", err)
			}
		}
		if req.NoRedirect || credentials != nil || hasAuthHeader(httpReq.Header) {
			clone := *client
			clone.CheckRedirect = func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			}
			client = &clone
		}
		return client, httpReq, nil
	}
}

func hasAuthHeader(h http.Header) bool {
	return h.Get("Authorization") != "" ||
		h.Get("Proxy-Authorization") != "" ||
		h.Get("Cookie") != ""
}

// checksumFile returns the SHA-256 in <artifactURL>.sha256. found is false when
// the file cannot be read or holds no usable SHA-256 entry.
func checksumFile(
	ctx context.Context,
	newRequest func(method, target string, body []byte) (*http.Client, *http.Request, error),
	artifactURL string,
) (string, bool) {
	u, err := url.Parse(artifactURL)
	if err != nil || u.Path == "" || strings.HasSuffix(u.Path, "/") {
		return "", false
	}
	artifactName := path.Base(u.Path)
	u.Path += ".sha256"
	if u.RawPath != "" {
		u.RawPath += ".sha256"
	}
	checksumURL := u.String()
	safeArtifactURL := sanitizeURL(artifactURL)
	safeChecksumURL := sanitizeURL(checksumURL)
	client, httpReq, err := newRequest(http.MethodGet, checksumURL, nil)
	if err != nil {
		slog.DebugContext(ctx, "httpverify: cannot build checksum file request", "url", safeChecksumURL, "err", err)
		return "", false
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		slog.DebugContext(ctx, "httpverify: checksum file request failed", "url", safeChecksumURL,
			"err", sanitizeError(err, safeChecksumURL))
		return "", false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		slog.DebugContext(ctx, "httpverify: checksum file unavailable", "url", safeChecksumURL,
			"status", resp.StatusCode, "reason", "not-200")
		return "", false
	}
	// Read one extra byte to distinguish EOF from a token cut off at the limit.
	const limit = 4 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		slog.DebugContext(ctx, "httpverify: cannot read checksum file", "url", safeChecksumURL,
			"status", resp.StatusCode, "reason", "read", "err", err)
		return "", false
	}
	value, ok := parseChecksumFile(body, limit, artifactName)
	if !ok {
		slog.DebugContext(ctx, "httpverify: invalid checksum file", "url", safeChecksumURL,
			"status", resp.StatusCode, "reason", "malformed")
		return "", false
	}
	slog.DebugContext(ctx, "httpverify: digest read from checksum file", "url", safeArtifactURL, "checksumURL", safeChecksumURL)
	return value, true
}

// parseChecksumFile extracts a lowercase SHA-256 hex digest from a checksum
// file body (read up to limit+1 bytes). Single-entry files accept a bare hash
// or sha256sum line; multi-entry files select the entry whose filename matches
// artifactName and reject ambiguous or unmatched files.
func parseChecksumFile(body []byte, limit int, artifactName string) (string, bool) {
	text := string(body)
	rawLines := strings.Split(text, "\n")
	lastTruncated := len(body) > limit && !strings.HasSuffix(text, "\n")

	type entry struct {
		fields    []string
		raw       string
		truncated bool
	}
	var entries []entry
	for i, line := range rawLines {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		entries = append(entries, entry{
			fields:    fields,
			raw:       line,
			truncated: lastTruncated && i == len(rawLines)-1,
		})
	}
	if len(entries) == 0 {
		return "", false
	}
	// Only treat a single entry as a single-entry file when the full file was
	// read or it has no newline (e.g. a single line with a very long filename).
	// A bounded prefix with a newline may be an oversized multi-line list, so
	// require filename matching below instead of accepting an unrelated entry.
	if len(entries) == 1 && (len(body) <= limit || len(rawLines) == 1) {
		e := entries[0]
		if e.truncated && len(e.fields) == 1 && strings.HasSuffix(e.raw, e.fields[0]) {
			return "", false
		}
		if !isValidSHA256Hex(e.fields[0]) {
			return "", false
		}
		return strings.ToLower(e.fields[0]), true
	}

	var matched string
	for _, e := range entries {
		if e.truncated || len(e.fields) < 2 || !isValidSHA256Hex(e.fields[0]) {
			continue
		}
		idx := strings.Index(e.raw, e.fields[0])
		name := strings.TrimSpace(e.raw[idx+len(e.fields[0]):])
		name = strings.TrimPrefix(name, "*")
		name = strings.ReplaceAll(name, "\\", "/")
		if path.Base(name) != artifactName {
			continue
		}
		h := strings.ToLower(e.fields[0])
		if matched != "" && matched != h {
			return "", false
		}
		matched = h
	}
	if matched == "" {
		return "", false
	}
	return matched, true
}

func isValidSHA256Hex(s string) bool {
	if len(s) != hex.EncodedLen(checksum.SHA256.Hash.Size()) {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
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
