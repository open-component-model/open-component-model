package dispatch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/blob/inmemory"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/ocmaccess"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/service"
)

func TestOptionsHaveDefaults(t *testing.T) {
	o := Options{}.withDefaults()
	assert.Equal(t, 2*time.Second, o.IdleMin)
	assert.Equal(t, 5*time.Second, o.IdleMax)
	assert.Equal(t, 30*time.Second, o.BusyDelay)
	assert.Equal(t, time.Second, o.RateLimitDelay)
	assert.Equal(t, 2*time.Minute, o.SBOMWait)
	assert.Equal(t, time.Minute, o.RetryBackoff)
	assert.Equal(t, 2*time.Second, o.PollDelay)
	assert.Equal(t, 15*time.Second, o.MetricsTTL)

	o = Options{IdleMin: time.Second, IdleMax: time.Millisecond}.withDefaults()
	assert.Equal(t, time.Second, o.IdleMax, "the longest wait is not shorter than the shortest")
}

func TestClassify(t *testing.T) {
	answer := func(status int) error {
		return fmt.Errorf("send scan request: %w", &service.Error{Status: status, Code: "x", RetryAfter: 30 * time.Second})
	}
	for name, tc := range map[string]struct {
		err  error
		want disposition
	}{
		"the scanner is busy":                           {answer(http.StatusTooManyRequests), busy},
		"the scanner is not ready, or stopped being it": {answer(http.StatusServiceUnavailable), busy},
		"no answer": {
			fmt.Errorf("send scan request: %w: %w", service.ErrNoAnswer, &url.Error{Op: "Post", URL: "http://scanner", Err: io.ErrUnexpectedEOF}), busy,
		},
		"no answer because the client gave up":         {fmt.Errorf("%w: %w", service.ErrNoAnswer, context.DeadlineExceeded), busy},
		"a scanner in the process that is busy":        {fmt.Errorf("%w: later", scan.ErrBusy), busy},
		"a scanner in the process that is not ready":   {fmt.Errorf("%w: no database", scan.ErrNotReady), busy},
		"the scanner does not scan this":               {answer(http.StatusUnprocessableEntity), skipped},
		"the resource opts out":                        {fmt.Errorf("%w: labelled", scan.ErrSkipped), skipped},
		"unsupported":                                  {fmt.Errorf("%w: kind", scan.ErrUnsupported), skipped},
		"no sbom for a scanner that only reads sboms":  {fmt.Errorf("%w for artifact sha256:1", errNoSBOM), skipped},
		"only uploads use the artifact":                {fmt.Errorf("%w: only uploads", errNoUsage), skipped},
		"mode sbom without an sbom for every platform": {fmt.Errorf("%w: %w", scan.ErrSBOMNotAvailable, repository.ErrIncompleteSBOMCoverage), permanent},
		"a label that cannot be read":                  {fmt.Errorf("%w: resource img", scan.ErrInvalidScanPolicy), permanent},
		"the scan failed in the scanner":               {answer(http.StatusInternalServerError), retry},
		"the scan timed out in the scanner":            {answer(http.StatusGatewayTimeout), retry},
		"the scanner refused the request":              {answer(http.StatusBadRequest), retry},
		"the scan did not finish in time":              {fmt.Errorf("the scan did not finish: %w", context.DeadlineExceeded), retry},
		"the content could not be read":                {fmt.Errorf("send scan request: %w: registry down", service.ErrContent), retry},
		"anything else":                                {errors.New("descriptor not found"), retry},
		"a report the store refuses for what it says": {
			fmt.Errorf("committing the report: %w", &store.ReportError{Err: fmt.Errorf("%w: finding 3", store.ErrFindingNotKeyed)}), permanent,
		},
		"a commit that failed for another reason": {fmt.Errorf("committing the report: %w", errors.New("connection reset")), retry},
		"no usage whose tenant may read where the content is": {
			fmt.Errorf("%w: resource \"img\" is read from registry.example/secret", ocmaccess.ErrNotAllowed), skipped,
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, classify(tc.err))
		})
	}
}

func TestBusyDelay(t *testing.T) {
	asks := func(retryAfter time.Duration) error {
		return fmt.Errorf("send scan request: %w", &service.Error{Status: http.StatusTooManyRequests, Code: "busy", RetryAfter: retryAfter})
	}
	const own = 30 * time.Second
	for name, tc := range map[string]struct {
		err  error
		own  time.Duration
		want time.Duration
	}{
		"a scanner of the contract asks for half a minute":    {asks(30 * time.Second), own, own},
		"the same with a dispatcher on short waits":           {asks(30 * time.Second), 100 * time.Millisecond, 100 * time.Millisecond},
		"a scanner that asks for less is asked no sooner":     {asks(time.Second), own, own},
		"a scanner that asks for nothing":                     {asks(0), own, own},
		"a scanner that asks for longer is given the time":    {asks(2 * time.Minute), own, 2 * time.Minute},
		"also by a dispatcher on short waits":                 {asks(31 * time.Second), 100 * time.Millisecond, 31 * time.Second},
		"but not more than ten minutes":                       {asks(6 * time.Hour), own, 10 * time.Minute},
		"a scanner that did not answer names no time":         {fmt.Errorf("%w: connection refused", service.ErrNoAnswer), own, own},
		"a scanner in the process that is busy names no time": {fmt.Errorf("%w: later", scan.ErrBusy), own, own},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, busyDelay(tc.own, tc.err))
		})
	}
}

func TestRetryBackoff(t *testing.T) {
	for attempts, want := range map[int]time.Duration{
		1: 2 * time.Minute, 2: 4 * time.Minute, 3: 8 * time.Minute, 5: 32 * time.Minute, 6: time.Hour, 60: time.Hour,
	} {
		assert.Equal(t, want, retryBackoff(time.Minute, attempts), "after attempt %d", attempts)
	}
	assert.Equal(t, 4*time.Millisecond, retryBackoff(time.Millisecond, 2), "the base is what tests shorten")
}

func TestSBOMFormat(t *testing.T) {
	assert.Equal(t, scan.SBOMFormatCycloneDX, sbomFormat(repository.MediaTypeCycloneDXJSON))
	assert.Equal(t, scan.SBOMFormatSPDX, sbomFormat(repository.MediaTypeSPDXJSON))
	assert.Empty(t, sbomFormat("application/json"))
	assert.Empty(t, sbomFormat(""))
}

// plain is content that knows nothing about itself.
type plain string

func (p plain) ReadCloser() (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(string(p))), nil
}

func TestContentDigest(t *testing.T) {
	sum := sha256.Sum256([]byte("content"))
	want := "sha256:" + hex.EncodeToString(sum[:])

	t.Run("content that does not know its digest is read and hashed", func(t *testing.T) {
		digest, mediaType, err := contentDigest(plain("content"))
		require.NoError(t, err)
		assert.Equal(t, want, digest)
		assert.Empty(t, mediaType)
	})
	t.Run("content that knows its sha-256 digest is taken at its word, with its media type", func(t *testing.T) {
		digest, mediaType, err := contentDigest(inmemory.New(strings.NewReader("content"), inmemory.WithMediaType("application/yaml")))
		require.NoError(t, err)
		assert.Equal(t, want, digest)
		assert.Equal(t, "application/yaml", mediaType)
	})
	t.Run("a digest of another algorithm is not used", func(t *testing.T) {
		digest, _, err := contentDigest(otherDigest{plain("content")})
		require.NoError(t, err)
		assert.Equal(t, want, digest)
	})
}

type otherDigest struct{ plain }

func (otherDigest) Digest() (string, bool) { return "sha512:abc", true }

func TestFindResource(t *testing.T) {
	desc := &descriptor.Descriptor{Component: descriptor.Component{
		ComponentMeta: descriptor.ComponentMeta{ObjectMeta: descriptor.ObjectMeta{Name: "example.org/app", Version: "1.0.0"}},
		Resources: []descriptor.Resource{
			{ElementMeta: descriptor.ElementMeta{
				ObjectMeta:    descriptor.ObjectMeta{Name: "img", Version: "1.0.0"},
				ExtraIdentity: map[string]string{"architecture": "amd64"},
			}, Type: "ociImage"},
			{ElementMeta: descriptor.ElementMeta{
				ObjectMeta:    descriptor.ObjectMeta{Name: "img", Version: "1.0.0"},
				ExtraIdentity: map[string]string{"architecture": "arm64"},
			}, Type: "ociImage"},
		},
	}}
	usage := scan.FromDescriptor("example.org/app", "1.0.0", &desc.Component.Resources[1])
	res, err := findResource(desc, usage)
	require.NoError(t, err)
	assert.Same(t, &desc.Component.Resources[1], res, "the resource with the extra identity of the usage")

	usage.Version = "2.0.0"
	_, err = findResource(desc, usage)
	require.ErrorContains(t, err, `has no resource "img" of type "ociImage" and version "2.0.0" any more`)
}

// fixed is a scan source with fixed content.
type fixed struct {
	content blob.ReadOnlyBlob
	err     error
}

func (f fixed) Download(context.Context, *descriptor.Resource) (blob.ReadOnlyBlob, error) {
	return f.content, f.err
}

func (f fixed) SBOMs(context.Context, *descriptor.Resource) ([]repository.SBOM, error) {
	return []repository.SBOM{{Data: []byte(`{}`)}}, nil
}

func TestSpool(t *testing.T) {
	res := &descriptor.Resource{ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "img"}}}
	entries := func(dir string) []os.DirEntry {
		found, err := os.ReadDir(dir)
		require.NoError(t, err)
		return found
	}

	t.Run("what is downloaded is kept in a file below the directory, with its media type, until it is removed", func(t *testing.T) {
		root := t.TempDir()
		s := &spool{source: fixed{content: inmemory.New(strings.NewReader("layers"), inmemory.WithMediaType("application/x-tar"))}, root: root}
		content, err := s.Download(t.Context(), res)
		require.NoError(t, err)
		mediaType, known := content.(blob.MediaTypeAware).MediaType()
		assert.True(t, known)
		assert.Equal(t, "application/x-tar", mediaType)
		for range 2 { // readable more than once
			reader, err := content.ReadCloser()
			require.NoError(t, err)
			data, err := io.ReadAll(reader)
			require.NoError(t, errors.Join(err, reader.Close()))
			assert.Equal(t, "layers", string(data))
		}
		require.Len(t, entries(root), 1)

		s.remove()
		assert.Empty(t, entries(root))
		s.remove() // twice is fine
	})

	t.Run("a download that fails leaves nothing behind", func(t *testing.T) {
		root := t.TempDir()
		errRegistry := errors.New("registry down")
		s := &spool{source: fixed{err: errRegistry}, root: root}
		_, err := s.Download(t.Context(), res)
		require.ErrorIs(t, err, errRegistry)
		s.remove()
		assert.Empty(t, entries(root))
	})

	t.Run("sboms stay in memory", func(t *testing.T) {
		root := t.TempDir()
		s := &spool{source: fixed{}, root: root}
		sboms, err := s.SBOMs(t.Context(), res)
		require.NoError(t, err)
		assert.Len(t, sboms, 1)
		assert.Empty(t, entries(root))
	})
}
