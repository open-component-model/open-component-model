package fetch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"ocm.software/open-component-model/bindings/go/blob/filesystem"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/clitool"
	"ocm.software/open-component-model/bindings/go/scan/ocilayout"
)

// failure is an error of a fetch that says what kind of failure it is. Every failure
// matches scan.ErrFetch.
type failure struct{ text string }

func (f *failure) Error() string { return f.text }

// Is makes every failure of a fetch match scan.ErrFetch.
func (f *failure) Is(target error) bool { return target == scan.ErrFetch }

var (
	// ErrDigestMismatch is matched by the error of a fetch whose content does not have
	// the digest it is named by, or not the size its manifest names. Nothing of it was
	// kept, and nothing is scanned. It matches scan.ErrFetch as well.
	ErrDigestMismatch error = &failure{"what was fetched is not what the reference names"}
	// ErrCredentialExpired is matched by the error of a fetch whose credential had
	// expired before the fetch was done. It matches scan.ErrFetch as well.
	ErrCredentialExpired error = &failure{"the credential of the reference has expired"}
	// ErrCredentialRefused is matched by the error of a fetch whose credential the
	// place of the content did not accept, or that needed a credential and had none.
	// It matches scan.ErrFetch as well.
	ErrCredentialRefused error = &failure{"the place of the content refused the request"}
)

// TooLargeError is the error of a fetch whose content is larger than the fetcher takes
// ([WithMaxBytes]). It matches scan.ErrFetch.
type TooLargeError struct {
	// Limit is the number of bytes that was allowed.
	Limit int64
}

func (e *TooLargeError) Error() string {
	return fmt.Sprintf("the content is larger than the %d bytes that are fetched", e.Limit)
}

// Is makes the error match scan.ErrFetch.
func (e *TooLargeError) Is(target error) bool { return target == scan.ErrFetch }

// Fetcher fetches the content of references. It is safe for concurrent use.
type Fetcher struct {
	client    *http.Client
	plainHTTP func(host string) bool
	maxBytes  int64
	now       func() time.Time
}

// Option configures a [Fetcher].
type Option func(*Fetcher)

// WithHTTPClient sets the client every request of a fetch is sent with: its TLS trust
// and its timeouts are those of the fetch. It must follow redirects as the standard
// client does, which drops the credential when a redirect leaves the host. Default: a
// client of its own without timeout; the context of a fetch bounds it.
func WithHTTPClient(client *http.Client) Option {
	return func(f *Fetcher) {
		if client != nil {
			f.client = client
		}
	}
}

// WithPlainHTTP sets which registry hosts ("host" or "host:port") are read without
// TLS. Default: none. It is for registries of a development setup; a credential sent
// to such a host travels in the clear. A reference by URL is always read with TLS.
func WithPlainHTTP(plainHTTP func(host string) bool) Option {
	return func(f *Fetcher) {
		if plainHTTP != nil {
			f.plainHTTP = plainHTTP
		}
	}
}

// WithMaxBytes bounds what one fetch downloads: the manifests, configs and layers of
// every platform of an OCI artifact together, or the document of a URL. Content beyond
// it fails the fetch with a [*TooLargeError], for an OCI artifact before the first
// layer is asked for. Zero, the default, is no limit: the file system is the bound, as
// it is for content a scanner is sent.
func WithMaxBytes(n int64) Option {
	return func(f *Fetcher) { f.maxBytes = n }
}

// New returns a fetcher.
func New(opts ...Option) *Fetcher {
	f := &Fetcher{
		client:    &http.Client{},
		plainHTTP: func(string) bool { return false },
		now:       time.Now,
	}
	for _, opt := range opts {
		opt(f)
	}
	return f
}

// PlainHTTP reports whether the fetcher reads a registry host without TLS.
func (f *Fetcher) PlainHTTP(host string) bool {
	return f.plainHTTP(host)
}

// MaxBytes returns the bound of [WithMaxBytes], zero for none.
func (f *Fetcher) MaxBytes() int64 {
	return f.maxBytes
}

// fail makes err the error of a fetch of ref: it matches scan.ErrFetch, names where
// the content was to come from, and says that the credential had expired when that is
// what explains it. The error of a context that ended stays in the chain.
func (f *Fetcher) fail(ref *scan.Reference, err error) error {
	if err == nil {
		return nil
	}
	if ref.Credential != nil && ref.Credential.Expired(f.now()) && !errors.Is(err, ErrDigestMismatch) && !errors.Is(err, ErrCredentialExpired) {
		err = fmt.Errorf("%w (at %s): %w", ErrCredentialExpired, ref.Credential.ExpiresAt.UTC().Format(time.RFC3339), err)
	}
	if errors.Is(err, scan.ErrFetch) {
		return fmt.Errorf("fetch %s: %w", ref, err)
	}
	return fmt.Errorf("%w: fetch %s: %w", scan.ErrFetch, ref, err)
}

// reference returns the reference of a reference target after checking both.
func reference(t scan.Target) (*scan.Reference, error) {
	switch {
	case t.Kind != scan.TargetKindReference:
		return nil, fmt.Errorf("%w: a target of kind %q names no reference", scan.ErrUnsupported, t.Kind)
	case len(t.Parts) != 1:
		return nil, fmt.Errorf("%s target has %d parts, exactly one is expected", t.Kind, len(t.Parts))
	case t.Parts[0].Reference == nil:
		return nil, fmt.Errorf("the part of the %s target names no reference", t.Kind)
	}
	if err := t.Parts[0].Reference.Validate(); err != nil {
		return nil, err
	}
	return t.Parts[0].Reference, nil
}

// Units returns the units to run a tool on for the target t, in the order results are
// reported in, laid out in a new directory under tempDir ("" is the system's). It is
// clitool.Units for every target: the content of a target of kind reference is fetched
// first, every other target is laid out as it is.
//
//   - A reference to an OCI artifact is fetched into an OCI image layout with every
//     image of the artifact; the units are those of that layout: one of kind oci_layout
//     per image, sorted by platform, attestation manifests left out, each with the
//     platform and the manifest digest of its image.
//   - A reference to a URL is fetched into a file. With a media type that names tar
//     it is unpacked and the unit is of kind archive, otherwise the unit is the file,
//     of kind file.
//
// The kind of a unit is therefore never reference: a driver runs its tool on a fetched
// unit as on one it was sent. opts bound what archives unpack to, as for clitool.Units.
//
// cleanup removes everything Units created and is never nil. The error of a fetch
// matches scan.ErrFetch, and the more specific errors of this package.
func (f *Fetcher) Units(ctx context.Context, t scan.Target, tempDir string, opts ...ocilayout.ExtractOption) (units []clitool.Unit, cleanup func(), err error) {
	if t.Kind != scan.TargetKindReference {
		return clitool.Units(ctx, t, tempDir, opts...)
	}
	nothing := func() {}
	ref, err := reference(t)
	if err != nil {
		return nil, nothing, err
	}
	created, err := os.MkdirTemp(tempDir, "scan-fetch-")
	if err != nil {
		return nil, nothing, fmt.Errorf("fetch %s: %w", ref, err)
	}
	dir, err := filepath.Abs(created)
	if err != nil {
		_ = os.RemoveAll(created)
		return nil, nothing, fmt.Errorf("fetch %s: %w", ref, err)
	}
	remove := func() { _ = os.RemoveAll(dir) }

	if ref.OCI != "" {
		layout := filepath.Join(dir, "layout")
		if _, err := f.Layout(ctx, *ref, layout); err != nil {
			remove()
			return nil, nothing, err
		}
		units, err := clitool.LayoutUnits(layout)
		if err != nil {
			remove()
			return nil, nothing, fmt.Errorf("fetch %s: %w", ref, err)
		}
		return units, remove, nil
	}

	file := filepath.Join(dir, "download")
	if err := f.File(ctx, *ref, file); err != nil {
		remove()
		return nil, nothing, err
	}
	content, err := filesystem.GetBlobFromOSPath(file)
	if err != nil {
		remove()
		return nil, nothing, fmt.Errorf("fetch %s: %w", ref, err)
	}
	// What Prepare decides for content it downloads, decided for content that was
	// fetched: a media type naming tar is an archive, anything else a file.
	fetched := scan.Target{Kind: scan.TargetKindFile, Parts: []scan.Part{{
		Platform: t.Parts[0].Platform, MediaType: t.Parts[0].MediaType, Content: content,
	}}}
	if strings.Contains(t.Parts[0].MediaType, "tar") {
		fetched.Kind = scan.TargetKindArchive
	}
	// The units are laid out below dir: removing it removes them.
	units, _, err = clitool.Units(ctx, fetched, dir, opts...)
	if err != nil {
		remove()
		return nil, nothing, fmt.Errorf("fetch %s: %w", ref, err)
	}
	// What was laid out is a copy, or what the archive unpacked to.
	_ = os.Remove(file)
	return units, remove, nil
}
