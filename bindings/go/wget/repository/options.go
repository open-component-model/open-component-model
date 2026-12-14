package repository

import (
	"net/http"
	"time"

	checksumhttpv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/checksum/http/v1alpha1/spec"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/wget/internal/download"
)

const (
	// DefaultMaxDownloadSize is the default maximum download size. Zero means
	// unlimited; see [download.DefaultMaxDownloadSize].
	DefaultMaxDownloadSize int64 = download.DefaultMaxDownloadSize
)

// Options holds configuration options for the wget resource repository.
type Options struct {
	Client          *http.Client
	MaxDownloadSize *int64
	// ChecksumConfig steers the digest processor's checksum mode. Nil means
	// "compute SHA-256 without external verification".
	ChecksumConfig *checksumhttpv1alpha1.Config
	// HTTPConfig supplies the retry settings of the digest processor. Nil keeps
	// the default number of attempts.
	HTTPConfig *httpv1alpha1.Config

	// digestRetryBackoff overrides the digest processor's retry backoff; set
	// by tests only.
	digestRetryBackoff *time.Duration
}

// Option is a function that configures Options.
type Option func(*Options)

// WithHTTPClient sets the HTTP client to use for requests. When unset, a client
// from ocmhttp.New is used, which returns response bytes unmodified.
func WithHTTPClient(client *http.Client) Option {
	return func(o *Options) {
		o.Client = client
	}
}

// WithMaxDownloadSize caps the number of bytes read from a response body.
// Zero or negative (the default) means unlimited: bodies are streamed to the
// consumer rather than held in memory or on disk.
func WithMaxDownloadSize(size int64) Option {
	return func(o *Options) {
		o.MaxDownloadSize = &size
	}
}

// WithChecksumConfig steers the digest processor's checksum mode. Passing the
// same config to both the input method and this option keeps both paths in
// sync.
func WithChecksumConfig(cfg *checksumhttpv1alpha1.Config) Option {
	return func(o *Options) {
		o.ChecksumConfig = cfg
	}
}

// WithHTTPConfig sets the HTTP configuration whose retry settings, global or
// for the host of the resource URL, bound how often the digest processor
// downloads a resource again after its body failed mid-stream. Its transport
// settings are not applied here: the client comes from [WithHTTPClient].
func WithHTTPConfig(cfg *httpv1alpha1.Config) Option {
	return func(o *Options) {
		o.HTTPConfig = cfg
	}
}
