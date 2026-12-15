package repository

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	slogcontext "github.com/veqryn/slog-context"

	"ocm.software/open-component-model/bindings/go/blob"
	checksumhttpv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/checksum/http/v1alpha1/spec"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	ocmhttp "ocm.software/open-component-model/bindings/go/http"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/repository/integrity"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/wget/checksum"
	"ocm.software/open-component-model/bindings/go/wget/checksum/httpverify"
	"ocm.software/open-component-model/bindings/go/wget/internal/download"
	accessspec "ocm.software/open-component-model/bindings/go/wget/spec/access"
	v1 "ocm.software/open-component-model/bindings/go/wget/spec/access/v1"
	wgetcreds "ocm.software/open-component-model/bindings/go/wget/spec/credentials"
	wgetidentity "ocm.software/open-component-model/bindings/go/wget/spec/identity"
	identityv1 "ocm.software/open-component-model/bindings/go/wget/spec/identity/v1"
)

const (
	hashAlgorithmSHA256 = "SHA-256"
	// genericBlobDigestV1 is the normalisation algorithm for a plain
	// downloaded blob.
	genericBlobDigestV1 = "genericBlobDigest/v1"

	// defaultRestartAttempts bounds how often a download is started when its
	// body keeps failing transiently mid-stream and the HTTP configuration sets
	// no retry count. It matches the transfer retry policy. Only a reader that
	// can discard what it read restarts a download; here that is the digest
	// processor. Other readers rely on the resume of the HTTP client or on a
	// retry of their caller.
	defaultRestartAttempts = 3
	// defaultRestartBackoff is the wait before the second download; it doubles
	// per restart, bounded by the retry wait limits.
	defaultRestartBackoff = time.Second
	// defaultRestartMinWait and defaultRestartMaxWait bound the wait between
	// restarts when the HTTP configuration sets no retry.minWait or
	// retry.maxWait. They are the defaults of the HTTP client retry.
	defaultRestartMinWait = 200 * time.Millisecond
	defaultRestartMaxWait = 3 * time.Second
)

var _ repository.ResourceRepository = (*ResourceRepository)(nil)

// ResourceRepository implements repository.ResourceRepository for wget access
// types.
type ResourceRepository struct {
	client          *http.Client
	maxDownloadSize int64
	// checksumConfig steers the digest processor's [checksumhttpv1alpha1.ChecksumMode].
	// Nil means "compute from stream without external verification".
	checksumConfig *checksumhttpv1alpha1.Config
	// httpConfig supplies the restart count and wait limits per host.
	httpConfig *httpv1alpha1.Config
}

// NewResourceRepository builds a wget resource repository.
func NewResourceRepository(opts ...Option) *ResourceRepository {
	options := &Options{}
	for _, opt := range opts {
		opt(options)
	}
	client := options.Client
	if client == nil {
		// Without an explicit client, build it from the HTTP configuration so its
		// TLS, timeout and retry settings apply. A nil configuration yields the
		// default client.
		client = ocmhttp.New(ocmhttp.WithConfig(options.HTTPConfig))
	}
	var maxSize int64
	if options.MaxDownloadSize != nil {
		maxSize = *options.MaxDownloadSize
	} else {
		maxSize = DefaultMaxDownloadSize
	}
	return &ResourceRepository{
		client:          client,
		maxDownloadSize: maxSize,
		checksumConfig:  options.ChecksumConfig,
		httpConfig:      options.HTTPConfig,
	}
}

func (r *ResourceRepository) GetResourceRepositoryScheme() *runtime.Scheme {
	return accessspec.Scheme
}

func (r *ResourceRepository) GetResourceCredentialConsumerIdentity(ctx context.Context, resource *descriptor.Resource) (runtime.Identity, error) {
	if resource == nil {
		return nil, fmt.Errorf("resource is required")
	}
	if resource.Access == nil {
		return nil, fmt.Errorf("resource access is required")
	}

	wget := v1.Wget{}
	if err := r.GetResourceRepositoryScheme().Convert(resource.Access, &wget); err != nil {
		return nil, fmt.Errorf("error converting resource access spec: %w", err)
	}

	if wget.URL == "" {
		return nil, fmt.Errorf("url is required")
	}

	identity, err := identityv1.IdentityFromURL(wget.URL)
	if err != nil {
		return nil, fmt.Errorf("error parsing wget URL to identity: %w", err)
	}

	return identity, nil
}

// DownloadResource returns a blob streaming the resource and enforces the
// configured checksum policy over the transferred bytes. This is the by-value
// transfer path (access → local blob), so it re-runs the source-side
// verification rules: under Require the advertised checksum must verify (and
// must exist), under Prefer it verifies when advertised, and Skip performs no
// verification. No request is sent here: Require with nothing advertised fails
// the blob's reader before the body is read, and a checksum mismatch fails it at
// the end of the body (its last Read and its Close).
func (r *ResourceRepository) DownloadResource(ctx context.Context, resource *descriptor.Resource, credentials runtime.Typed) (blob.ReadOnlyBlob, error) {
	if resource == nil {
		return nil, fmt.Errorf("resource is required")
	}
	url := policyURL(resource)
	policy, hasPolicy := httpverify.PolicyForMode(r.checksumConfig.ModeForURL(url))

	var extra []download.Option
	if hasPolicy {
		extra = append(extra,
			download.WithHeaderCheck(func(header http.Header) error {
				if _, _, err := checksum.Expect(ctx, policy, checksum.Input{URL: url, Headers: header}, nil); err != nil {
					return fmt.Errorf("checksum verification failed for wget access %q: %w", url, err)
				}
				return nil
			}),
			download.WithDigestAlgorithms(httpverify.DigestAlgorithms(policy)...),
			download.WithVerifier(func(header http.Header, computed download.Computed) error {
				if err := httpverify.Verify(ctx, url, policy, header, computed); err != nil {
					return fmt.Errorf("checksum verification failed for wget access %q: %w", url, err)
				}
				return nil
			}),
		)
	}
	b, _, err := r.download(ctx, resource, credentials, extra...)
	if err != nil {
		return nil, err
	}
	// The body streams, so the content is bound to the resource digest when it is read.
	verified, err := integrity.Verify(ctx, resource.Digest, b,
		integrity.WithLogAttrs(slog.Any("resource", resource.ToIdentity())))
	if err != nil {
		return nil, fmt.Errorf("resource %q from %q: %w", resource.Name, url, err)
	}
	return verified, nil
}

// download prepares the resource download and returns the streaming blob plus
// the decoded access spec. Extra options are appended after the repository
// defaults so callers can check and verify the stream via
// [download.WithHeaderCheck], [download.WithDigestAlgorithms] and
// [download.WithVerifier].
func (r *ResourceRepository) download(ctx context.Context, resource *descriptor.Resource, credentials runtime.Typed, extra ...download.Option) (*download.Blob, *v1.Wget, error) {
	if resource == nil {
		return nil, nil, fmt.Errorf("resource is required")
	}
	if resource.Access == nil {
		return nil, nil, fmt.Errorf("resource access is required")
	}

	wget := &v1.Wget{}
	if err := accessspec.Scheme.Convert(resource.Access, wget); err != nil {
		return nil, nil, fmt.Errorf("error converting resource access spec: %w", err)
	}

	opts := append([]download.Option{
		download.WithClient(r.client),
		download.WithMaxDownloadSize(r.maxDownloadSize),
		download.WithCredentials(credentials),
	}, extra...)

	b, err := download.Download(ctx, download.Request{
		URL:        wget.URL,
		MediaType:  wget.MediaType,
		Header:     wget.Header,
		Verb:       wget.Verb,
		Body:       wget.Body,
		NoRedirect: wget.NoRedirect,
	}, opts...)
	if err != nil {
		return nil, nil, err
	}
	return b, wget, nil
}

// UploadResource is not supported for wget access types.
func (r *ResourceRepository) UploadResource(ctx context.Context, res *descriptor.Resource, content blob.ReadOnlyBlob, credentials runtime.Typed) (*descriptor.Resource, error) {
	return nil, fmt.Errorf("upload is not supported for wget access type")
}

// GetResourceDigestProcessorCredentialConsumerIdentity reuses the download
// identity so credentials apply to both paths.
func (r *ResourceRepository) GetResourceDigestProcessorCredentialConsumerIdentity(ctx context.Context, resource *descriptor.Resource) (runtime.Identity, error) {
	return r.GetResourceCredentialConsumerIdentity(ctx, resource)
}

// ProcessResourceDigest establishes a wget access resource's digest, either by
// pinning from source-advertised response headers via a single HEAD (Require,
// Prefer) or by downloading and hashing SHA-256 (Skip, or Prefer with nothing
// advertised). A pinned Digest must agree with whichever authority was used.
func (r *ResourceRepository) ProcessResourceDigest(ctx context.Context, resource *descriptor.Resource, credentials runtime.Typed) (*descriptor.Resource, error) {
	url := policyURL(resource)
	mode := r.checksumConfig.ModeForURL(url)

	switch mode {
	case checksumhttpv1alpha1.ChecksumModeRequire, checksumhttpv1alpha1.ChecksumModePrefer:
		policy := checksum.Policy{Sources: checksum.BuiltinSources(), OnMissing: checksum.Compute}
		if mode == checksumhttpv1alpha1.ChecksumModeRequire {
			policy.OnMissing = checksum.Fail
		}
		result, done, err := r.processDigestViaPeek(ctx, resource, credentials, policy)
		if err != nil {
			return nil, err
		}
		if done {
			return result, nil
		}
		slog.DebugContext(ctx, "wget: no source-advertised checksum; downloading and hashing SHA-256", "url", url)
	case checksumhttpv1alpha1.ChecksumModeSkip:
		// Never consult source checksums; always download and hash.
	}

	// Download-and-hash path (Skip, or Prefer that found nothing advertised).
	data, _, err := r.download(ctx, resource, credentials)
	if err != nil {
		return nil, fmt.Errorf("error downloading resource for digest processing: %w", err)
	}
	sha, err := r.hashWithRetry(ctx, data, r.restartPolicy(policyURL(resource)))
	if err != nil {
		return nil, fmt.Errorf("error reading resource for digest processing: %w", err)
	}

	resource = resource.DeepCopy()
	if resource.Digest == nil {
		resource.Digest = &descriptor.Digest{
			HashAlgorithm:          hashAlgorithmSHA256,
			NormalisationAlgorithm: genericBlobDigestV1,
			Value:                  sha,
		}
		slog.DebugContext(ctx, "wget: digest recorded from downloaded bytes", "url", data.SafeURL(), "value", sha)
		return resource, nil
	}

	if resource.Digest.HashAlgorithm != hashAlgorithmSHA256 {
		return nil, fmt.Errorf("unsupported hash algorithm: expected %s, got %s", hashAlgorithmSHA256, resource.Digest.HashAlgorithm)
	}
	if resource.Digest.NormalisationAlgorithm != genericBlobDigestV1 {
		return nil, fmt.Errorf("unsupported normalisation algorithm: expected %s, got %s", genericBlobDigestV1, resource.Digest.NormalisationAlgorithm)
	}
	want := strings.TrimPrefix(resource.Digest.Value, "sha256:")
	if !strings.EqualFold(want, sha) {
		return nil, fmt.Errorf("digest mismatch: expected %s, got %s", resource.Digest.Value, sha)
	}
	slog.DebugContext(ctx, "wget: pinned digest matches downloaded bytes", "url", data.SafeURL(), "value", sha)

	return resource, nil
}

// hashWithRetry downloads data and returns its hex SHA-256.
//
// The transport retry of the HTTP client only covers a request up to its
// response headers, so a body that fails mid-stream (an HTTP/2 stream reset by
// a CDN, a cut connection) surfaces here. Such a transient body failure reads
// the blob again, which sends a fresh request, with a fresh hasher, as often as
// policy allows. Failures before the response headers are not retried here,
// since the transport has already retried them, and neither are other failures
// (status codes, size limits, cancellation) or downloads whose request may not
// be sent again (a method other than GET or HEAD).
func (r *ResourceRepository) hashWithRetry(ctx context.Context, data *download.Blob, policy restartPolicy) (string, error) {
	for attempt := 1; ; attempt++ {
		sha, err := hashBlob(data)
		if err == nil {
			return sha, nil
		}
		if !retryableBodyError(err) || !data.Repeatable() || ctx.Err() != nil {
			return "", err
		}
		if attempt >= policy.attempts {
			if attempt == 1 {
				return "", err
			}
			return "", fmt.Errorf("after %d attempts: %w", attempt, err)
		}
		wait := policy.wait(attempt)
		slogcontext.FromCtx(ctx).WarnContext(ctx, "wget: retrying download for digest processing after transient error",
			"url", data.SafeURL(), "attempt", attempt, "maxAttempts", policy.attemptsString(), "backoff", wait, "error", err)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", fmt.Errorf("%w after attempt %d failed with: %w", ctx.Err(), attempt, err)
		case <-timer.C:
		}
	}
}

// restartPolicy bounds how often a download is started when its body keeps
// failing transiently, and how long to wait between the starts.
type restartPolicy struct {
	// attempts is the number of downloads in total; math.MaxInt is unlimited.
	attempts int
	// minWait and maxWait bound every wait.
	minWait, maxWait time.Duration
}

// wait returns the wait after the given failed attempt (1-based): it starts at
// [defaultRestartBackoff] and doubles per attempt, bounded by minWait and
// maxWait, with maxWait taking precedence like in the HTTP client retry.
func (p restartPolicy) wait(attempt int) time.Duration {
	d := defaultRestartBackoff
	for i := 1; i < attempt && d < p.maxWait; i++ {
		d *= 2
	}
	return min(max(d, p.minWait), p.maxWait)
}

func (p restartPolicy) attemptsString() string {
	if p.attempts == math.MaxInt {
		return "unlimited"
	}
	return strconv.Itoa(p.attempts)
}

// restartPolicy returns the restart policy for a download of rawURL. It follows
// the retry section of the HTTP configuration in effect for the host of
// rawURL, the same settings that bound the transport retry. retry.maxRetries
// sets the downloads after the first: -1 disables the restart, 0 restarts until
// the context ends, n allows n restarts; without it there are
// [defaultRestartAttempts] downloads. retry.minWait and retry.maxWait bound the
// waits, [defaultRestartMinWait] and [defaultRestartMaxWait] without them.
func (r *ResourceRepository) restartPolicy(rawURL string) restartPolicy {
	var host string
	if u, err := url.Parse(rawURL); err == nil {
		host = u.Host
	}
	policy := restartPolicy{attempts: defaultRestartAttempts, minWait: defaultRestartMinWait, maxWait: defaultRestartMaxWait}
	retry := r.httpConfig.ResolveHost(host).Retry
	if retry == nil {
		return policy
	}
	if retry.MaxRetries != nil {
		switch n := *retry.MaxRetries; {
		case n < 0:
			policy.attempts = 1
		case n == 0, n == math.MaxInt:
			// n == math.MaxInt would overflow n + 1; both mean unlimited.
			policy.attempts = math.MaxInt
		default:
			policy.attempts = n + 1
		}
	}
	if retry.MinWait != nil {
		policy.minWait = time.Duration(*retry.MinWait)
	}
	if retry.MaxWait != nil {
		policy.maxWait = time.Duration(*retry.MaxWait)
	}
	return policy
}

// retryableBodyError reports whether err is a transient network failure of a
// response body that was already streaming.
//
// A [download.BodyError] proves that the error came from the network, so a
// truncated body (io.ErrUnexpectedEOF) counts as transient even when the client
// is not an ocmhttp client and its transport did not mark the body read.
func retryableBodyError(err error) bool {
	var bodyErr *download.BodyError
	if !errors.As(err, &bodyErr) {
		return false
	}
	if errors.Is(bodyErr.Err, context.Canceled) || errors.Is(bodyErr.Err, context.DeadlineExceeded) {
		return false
	}
	return ocmhttp.IsTransientError(bodyErr.Err) || errors.Is(bodyErr.Err, io.ErrUnexpectedEOF)
}

// hashBlob reads data once and returns its hex SHA-256.
func hashBlob(data *download.Blob) (string, error) {
	rc, err := data.ReadCloser()
	if err != nil {
		return "", err
	}
	h := checksum.StorageAlgorithm.New()
	_, copyErr := blob.CopyReader(h, rc)
	closeErr := rc.Close()
	if copyErr != nil {
		return "", errors.Join(copyErr, without(closeErr, copyErr))
	}
	if closeErr != nil {
		return "", closeErr
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// without returns err with every occurrence of the error value target removed,
// looking into errors joined by [errors.Join]. Close of a download reader
// returns its terminal error again, joined with the error of closing the
// response body; dropping the repeated value reports the failure once while
// keeping any other close error.
func without(err, target error) error {
	// Identity, not errors.Is: a wrapper around target carries context to keep.
	if err == nil || err == target { //nolint:errorlint // see above
		return nil
	}
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok {
		return err
	}
	var rest []error
	for _, e := range joined.Unwrap() {
		if e = without(e, target); e != nil {
			rest = append(rest, e)
		}
	}
	return errors.Join(rest...)
}

func (r *ResourceRepository) GetCredentialTypeScheme() *runtime.Scheme {
	return wgetcreds.Scheme
}

// GetConsumerIdentityTypeScheme returns the scheme with the consumer identity types the
// wget resource repository resolves credentials for, including the HTTP aliases.
func (r *ResourceRepository) GetConsumerIdentityTypeScheme() *runtime.Scheme {
	return wgetidentity.Scheme
}

// processDigestViaPeek runs the no-download fast path. done=true means the
// digest is established; done=false signals "fall back to download".
func (r *ResourceRepository) processDigestViaPeek(
	ctx context.Context,
	resource *descriptor.Resource,
	credentials runtime.Typed,
	policy checksum.Policy,
) (*descriptor.Resource, bool, error) {
	url := policyURL(resource)
	// The access-side pin becomes the resource digest, which OCM/OCI storage
	// and signing accept only as SHA-256 or SHA-512. A source advertising only
	// a weaker algorithm (MD5, SHA-1) is treated as "not advertised", so Require
	// fails and Prefer falls through to download-and-hash SHA-256 — a weak
	// algorithm never leaks into the descriptor. SHA-256 wins when both offered.
	prefer := []checksum.Algorithm{checksum.SHA256, checksum.SHA512}
	slog.DebugContext(ctx, "wget: peeking source-advertised checksum", "url", url, "prefer", []string{checksum.SHA256.OCMName, checksum.SHA512.OCMName})

	// HEAD must mirror the download's inputs and redirect policy so it probes
	// the same bytes and never forwards credentials across a redirect.
	wget := v1.Wget{}
	if err := accessspec.Scheme.Convert(resource.Access, &wget); err != nil {
		return nil, false, fmt.Errorf("error converting resource access spec: %w", err)
	}
	exp, ok, err := httpverify.Peek(ctx, r.client, credentials, httpverify.PeekRequest{
		URL:        wget.URL,
		Header:     wget.Header,
		Body:       wget.Body,
		NoRedirect: wget.NoRedirect,
	}, policy, prefer)
	if err != nil {
		return nil, false, fmt.Errorf("checksum peek failed for wget access %q: %w", url, err)
	}
	if !ok {
		if policy.OnMissing == checksum.Fail {
			return nil, false, fmt.Errorf("no advertised checksum for wget access %q and onMissing is %q", url, policy.OnMissing)
		}
		return nil, false, nil
	}
	slog.DebugContext(ctx, "wget: source advertised digest",
		"url", url, "algorithm", exp.Algorithm.OCMName, "value", exp.Value)

	out := resource.DeepCopy()
	if out.Digest != nil {
		if !strings.EqualFold(out.Digest.HashAlgorithm, exp.Algorithm.OCMName) {
			return nil, false, fmt.Errorf("pinned digest algorithm %q does not match the source-advertised algorithm %q", out.Digest.HashAlgorithm, exp.Algorithm.OCMName)
		}
		if out.Digest.NormalisationAlgorithm != "" && out.Digest.NormalisationAlgorithm != genericBlobDigestV1 {
			return nil, false, fmt.Errorf("unsupported normalisation algorithm: expected %s, got %s", genericBlobDigestV1, out.Digest.NormalisationAlgorithm)
		}
		// Pinned value may be bare hex or go-digest form ("sha256:<hex>").
		pinnedHex := strings.ToLower(out.Digest.Value)
		if idx := strings.IndexByte(pinnedHex, ':'); idx >= 0 {
			pinnedHex = pinnedHex[idx+1:]
		}
		if !strings.EqualFold(pinnedHex, exp.Value) {
			return nil, false, fmt.Errorf("pinned digest %s does not match source-advertised %s digest %s", out.Digest.Value, exp.Algorithm.OCMName, exp.Value)
		}
	}
	out.Digest = &descriptor.Digest{
		HashAlgorithm:          exp.Algorithm.OCMName,
		NormalisationAlgorithm: genericBlobDigestV1,
		Value:                  exp.Value,
	}
	slog.DebugContext(ctx, "wget: digest pinned from source-advertised checksum", "url", url, "algorithm", exp.Algorithm.OCMName, "value", exp.Value)
	return out, true, nil
}

// policyURL returns the URL used for wget-config host matching, or "" for a
// missing or non-wget access.
func policyURL(resource *descriptor.Resource) string {
	if resource == nil || resource.Access == nil {
		return ""
	}
	wget := v1.Wget{}
	if err := accessspec.Scheme.Convert(resource.Access, &wget); err != nil {
		return ""
	}
	return wget.URL
}
