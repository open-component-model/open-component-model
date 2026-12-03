package scan_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/oci/spec/layout"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
)

// fetchMarker stands for the token of a credential in these tests. Nothing that prints a
// credential, or a value that holds one, may show it.
const fetchMarker = "marker-of-the-token-a-scanner-fetches-with"

const (
	imageDigest    = "sha256:" + "3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6f708192a"
	imageReference = "registry.example.org/team/app@" + imageDigest
)

func TestReferenceValidate(t *testing.T) {
	long := "sha512:" + strings.Repeat("ab", 64)
	tests := []struct {
		name      string
		reference scan.Reference
		wantErr   string
	}{
		{name: "OCI reference by digest", reference: scan.Reference{OCI: imageReference}},
		{name: "OCI reference with a port and a nested repository", reference: scan.Reference{OCI: "localhost:5000/a/b/c@" + imageDigest}},
		{name: "OCI reference by a SHA-512 digest", reference: scan.Reference{OCI: "registry.example.org/app@" + long}},
		{name: "OCI reference with a credential", reference: scan.Reference{OCI: imageReference, Credential: &scan.Credential{BearerToken: fetchMarker}}},
		{name: "URL with the digest of its content", reference: scan.Reference{URL: "https://downloads.example.org/release.tar.gz", Digest: imageDigest}},
		{name: "nothing", wantErr: "names an OCI reference or a URL"},
		{name: "both", reference: scan.Reference{OCI: imageReference, URL: "https://downloads.example.org/x", Digest: imageDigest}, wantErr: "not both"},
		{name: "credential without token", reference: scan.Reference{OCI: imageReference, Credential: &scan.Credential{}}, wantErr: "no bearer token"},
		{name: "OCI reference with a digest beside it", reference: scan.Reference{OCI: imageReference, Digest: imageDigest}, wantErr: "carries its digest itself"},
		{name: "OCI reference by tag", reference: scan.Reference{OCI: "registry.example.org/team/app:1.0.0"}, wantErr: "names no digest"},
		{name: "OCI reference with tag and digest", reference: scan.Reference{OCI: "registry.example.org/team/app:1.0.0@" + imageDigest}, wantErr: "without tag"},
		{name: "OCI reference with a scheme", reference: scan.Reference{OCI: "https://registry.example.org/team/app@" + imageDigest}, wantErr: "must not have a scheme"},
		{name: "OCI reference without registry", reference: scan.Reference{OCI: "app@" + imageDigest}, wantErr: "a registry and a repository"},
		{name: "OCI reference without repository", reference: scan.Reference{OCI: "registry.example.org/@" + imageDigest}, wantErr: "a registry and a repository"},
		{name: "OCI reference with a query", reference: scan.Reference{OCI: "registry.example.org/app?x=1@" + imageDigest}, wantErr: "without tag"},
		{name: "OCI reference with a short digest", reference: scan.Reference{OCI: "registry.example.org/app@sha256:abcd"}, wantErr: "64 lower case hexadecimal digits"},
		{name: "OCI reference with an upper case digest", reference: scan.Reference{OCI: "registry.example.org/app@" + strings.ToUpper(imageDigest)}, wantErr: "not of the form"},
		{name: "OCI reference with another algorithm", reference: scan.Reference{OCI: "registry.example.org/app@blake3:" + strings.Repeat("a", 64)}, wantErr: "not of the form"},
		{name: "URL without digest", reference: scan.Reference{URL: "https://downloads.example.org/release.tar.gz"}, wantErr: "needs the digest of its content"},
		{name: "URL that is not https", reference: scan.Reference{URL: "http://downloads.example.org/release.tar.gz", Digest: imageDigest}, wantErr: "must be an https URL"},
		{name: "URL without host", reference: scan.Reference{URL: "https:///release.tar.gz", Digest: imageDigest}, wantErr: "must be an https URL"},
		{name: "URL with user information", reference: scan.Reference{URL: "https://someone@downloads.example.org/x", Digest: imageDigest}, wantErr: "must not carry user information"},
		{name: "URL that cannot be read", reference: scan.Reference{URL: "https://downloads.example.org/%zz", Digest: imageDigest}, wantErr: "invalid URL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.reference.Validate()
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

// TestReferenceValidateNamesNoLoginOfAURL: a URL that carries a login is refused
// without the login being repeated in the error.
func TestReferenceValidateNamesNoLoginOfAURL(t *testing.T) {
	for _, reference := range []scan.Reference{
		{URL: "http://someone:" + fetchMarker + "@downloads.example.org/x", Digest: imageDigest},
		{URL: "https://someone:" + fetchMarker + "@downloads.example.org/x", Digest: imageDigest},
	} {
		err := reference.Validate()
		require.Error(t, err)
		require.NotContains(t, err.Error(), fetchMarker)
	}
}

func TestSplitOCIReference(t *testing.T) {
	registry, repository, digest, err := scan.SplitOCIReference("localhost:5000/team/app@" + imageDigest)
	require.NoError(t, err)
	require.Equal(t, "localhost:5000", registry)
	require.Equal(t, "team/app", repository)
	require.Equal(t, imageDigest, digest)

	for _, reference := range []string{"", "team/app", "registry.example.org/team/app:latest", "registry.example.org/team/app@", "registry.example.org/team/app@@" + imageDigest} {
		_, _, _, err := scan.SplitOCIReference(reference)
		require.Error(t, err, reference)
	}
}

func TestCredentialExpired(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	require.False(t, scan.Credential{BearerToken: fetchMarker}.Expired(now), "a credential without expiry does not expire")
	require.False(t, scan.Credential{BearerToken: fetchMarker, ExpiresAt: now.Add(time.Second)}.Expired(now))
	require.True(t, scan.Credential{BearerToken: fetchMarker, ExpiresAt: now}.Expired(now), "a credential is expired at the moment it expires")
	require.True(t, (&scan.Credential{BearerToken: fetchMarker, ExpiresAt: now.Add(-time.Second)}).Expired(now))
}

// withCredential returns values that hold a credential, by value and by pointer, alone
// and inside what a scan is asked with.
func withCredential() map[string]any {
	credential := scan.Credential{BearerToken: fetchMarker, ExpiresAt: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)}
	unbounded := scan.Credential{BearerToken: fetchMarker}
	reference := scan.Reference{OCI: imageReference, Credential: &credential}
	byURL := scan.Reference{URL: "https://downloads.example.org/release.tar.gz", Digest: imageDigest, Credential: &unbounded}
	part := scan.Part{Reference: &reference}
	target := scan.Target{Kind: scan.TargetKindReference, Parts: []scan.Part{part}}
	request := scan.Request{Resource: scan.Resource{Name: "image", Type: "ociImage"}, Target: target}
	return map[string]any{
		"credential":                     credential,
		"pointer to a credential":        &credential,
		"credential without expiry":      unbounded,
		"reference":                      reference,
		"pointer to a reference":         &reference,
		"reference by URL":               byURL,
		"part":                           part,
		"pointer to a part":              &part,
		"target":                         target,
		"request":                        request,
		"pointer to a request":           &request,
		"slice of credentials":           []scan.Credential{credential},
		"slice of pointers":              []*scan.Credential{&credential},
		"map of references":              map[string]scan.Reference{"image": reference},
		"struct that holds a credential": struct{ C scan.Credential }{credential},
		"interface that holds a pointer": []any{&reference, &credential},
		"error made of a reference":      fmt.Errorf("fetch %v with %v: %w", reference, credential, scan.ErrFetch),
	}
}

// requireNoToken checks that text shows the token of the tests in no form a reader
// could take it from.
func requireNoToken(t *testing.T, text string) {
	t.Helper()
	require.NotContains(t, text, fetchMarker)
	require.NotContains(t, strings.ToLower(text), hex.EncodeToString([]byte(fetchMarker)))
	require.NotContains(t, text, base64.StdEncoding.EncodeToString([]byte(fetchMarker)))
	require.NotContains(t, text, base64.RawURLEncoding.EncodeToString([]byte(fetchMarker)))
	// The bytes of the token as a list of numbers, as %d and %v print a byte slice.
	require.NotContains(t, text, strings.Trim(fmt.Sprintf("%d", []byte(fetchMarker)), "[]"))
}

// TestCredentialIsNeverPrinted: whatever prints a credential, or a value that holds
// one, shows no token: every formatting verb, a logger, JSON, the text of an error.
func TestCredentialIsNeverPrinted(t *testing.T) {
	// Every verb a value can be printed with. %p is left out: it is for pointers, go vet
	// refuses it for anything else, and for a credential that is no pointer the fmt
	// package reports the wrong verb together with the fields of the value, without
	// asking the value how it prints.
	verbs := []string{"%v", "%+v", "%#v", "%s", "%q", "%d", "%x", "%X", "%T", "% x", "%10.3v", "%e", "%c", "%U", "%t", "%b", "%o"}
	for name, value := range withCredential() {
		t.Run(name, func(t *testing.T) {
			for _, verb := range verbs {
				requireNoToken(t, fmt.Sprintf(verb, value))
			}
			requireNoToken(t, fmt.Sprint(value))
			requireNoToken(t, fmt.Sprintln("scanning", value))
			if err, ok := value.(error); ok {
				requireNoToken(t, err.Error())
				requireNoToken(t, errors.Join(err, errors.New("another")).Error())
			}

			for handler, build := range map[string]func(*bytes.Buffer) slog.Handler{
				"text": func(b *bytes.Buffer) slog.Handler {
					return slog.NewTextHandler(b, &slog.HandlerOptions{Level: slog.LevelDebug})
				},
				"json": func(b *bytes.Buffer) slog.Handler {
					return slog.NewJSONHandler(b, &slog.HandlerOptions{Level: slog.LevelDebug})
				},
			} {
				var logged bytes.Buffer
				logger := slog.New(build(&logged))
				logger.Info("scan", "value", value)
				logger.With("value", value).Debug("scan", slog.Group("group", slog.Any("value", value)))
				logger.Info(fmt.Sprintf("scan of %v", value))
				require.NotEmpty(t, logged.String(), handler)
				requireNoToken(t, logged.String())
			}

			if _, isError := value.(error); !isError {
				// Marshalled by anything that walks the fields: the token is no member.
				// A part is marshalled without its content, which is no data.
				data, err := json.Marshal(value, runtime.JSONOptions)
				require.NoError(t, err)
				requireNoToken(t, string(data))
			}
		})
	}
}

// TestCredentialSaysWhatItIs: a printed credential says that it is one and until when
// it is valid; a printed reference says where it points to.
func TestCredentialSaysWhatItIs(t *testing.T) {
	credential := scan.Credential{BearerToken: fetchMarker, ExpiresAt: time.Date(2026, 12, 3, 13, 0, 0, 0, time.FixedZone("CET", 3600))}
	require.Equal(t, "bearer token [redacted] until 2026-12-03T12:00:00Z", credential.String())
	require.Equal(t, "bearer token [redacted] until 2026-12-03T12:00:00Z", fmt.Sprintf("%+v", &credential))
	require.Equal(t, "scan.Credential{bearer token [redacted] until 2026-12-03T12:00:00Z}", credential.GoString())
	require.Equal(t, "bearer token [redacted]", scan.Credential{BearerToken: fetchMarker}.String())
	require.Equal(t, "bearer token [redacted]", credential.LogValue().Resolve().String()[:len("bearer token [redacted]")])

	reference := scan.Reference{OCI: imageReference, Credential: &credential}
	require.Equal(t, imageReference, reference.String())
	require.Equal(t, imageReference, fmt.Sprintf("%+v", reference))
	require.Equal(t, "scan.Reference{"+imageReference+"}", fmt.Sprintf("%#v", reference))
	require.Equal(t, imageReference, reference.LogValue().String())
	byURL := scan.Reference{URL: "https://downloads.example.org/release.tar.gz", Digest: imageDigest}
	require.Equal(t, "https://downloads.example.org/release.tar.gz@"+imageDigest, byURL.String())
}

func TestFetchesByReference(t *testing.T) {
	tests := []struct {
		name  string
		kinds []scan.TargetKind
		want  bool
	}{
		{name: "a scanner that lists no kinds takes every kind of content, and fetches nothing", kinds: nil, want: false},
		{name: "a scanner that lists content kinds", kinds: []scan.TargetKind{scan.TargetKindSBOM, scan.TargetKindOCILayout}, want: false},
		{name: "a scanner that lists reference", kinds: []scan.TargetKind{scan.TargetKindOCILayout, scan.TargetKindReference}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			capabilities := scan.Capabilities{TargetKinds: tt.kinds}
			require.Equal(t, tt.want, capabilities.FetchesByReference())
			require.Equal(t, tt.want, capabilities.AcceptsTarget(scan.TargetKindReference))
		})
	}
	require.True(t, scan.TargetKindReference.Valid())
	require.True(t, scan.Capabilities{}.AcceptsTarget(scan.TargetKindOCILayout), "what a scanner without list accepted before, it accepts still")
	require.True(t, scan.Capabilities{}.AcceptsTarget(scan.TargetKindSBOM))
}

// referring is a source that can say where content is fetched from.
type referring struct {
	*source
	part  scan.Part
	found bool
	err   error

	asked int
}

func (s *referring) Reference(context.Context, *descriptor.Resource) (scan.Part, bool, error) {
	s.asked++
	return s.part, s.found, s.err
}

var _ scan.ReferenceSource = (*referring)(nil)

func TestPrepare_Reference(t *testing.T) {
	byImage := scan.Part{Reference: &scan.Reference{OCI: imageReference, Credential: &scan.Credential{BearerToken: fetchMarker}}}
	byURL := scan.Part{MediaType: "application/x-tar+gzip", Reference: &scan.Reference{URL: "https://downloads.example.org/release.tar.gz", Digest: imageDigest}}
	amd64SBOM := sbom("linux", "amd64", repository.PredicateTypeCycloneDX, `{"bomFormat":"CycloneDX"}`)

	tests := []struct {
		name     string
		mode     scan.Mode
		resource *descriptor.Resource
		source   *referring
		// wantKind is the kind of the target; wantErr what the error says when there is
		// no target.
		wantKind scan.TargetKind
		wantErr  string
		// wantAsked and wantDownloads say whether the source was asked for a reference
		// and how often content was downloaded.
		wantAsked, wantDownloads int
	}{
		{
			name: "a reference is named: nothing is downloaded", mode: scan.ModeBinary,
			source:   &referring{source: &source{content: content(layout.MediaTypeOCIImageLayoutTarV1)}, part: byImage, found: true},
			wantKind: scan.TargetKindReference, wantAsked: 1,
		},
		{
			name:     "the default mode asks for a reference as well",
			source:   &referring{source: &source{content: content(layout.MediaTypeOCIImageLayoutTarV1)}, part: byImage, found: true},
			wantKind: scan.TargetKindReference, wantAsked: 1,
		},
		{
			name: "a reference by URL keeps the media type of its content", mode: scan.ModeBinary,
			source:   &referring{source: &source{content: content("application/x-tar+gzip")}, part: byURL, found: true},
			wantKind: scan.TargetKindReference, wantAsked: 1,
		},
		{
			name: "no reference can be given: the image is downloaded and handed over", mode: scan.ModeBinary,
			source:   &referring{source: &source{content: content(layout.MediaTypeOCIImageLayoutTarV1)}},
			wantKind: scan.TargetKindOCILayout, wantAsked: 1, wantDownloads: 1,
		},
		{
			name: "no reference can be given: the archive is downloaded and handed over", mode: scan.ModeBinary,
			source:   &referring{source: &source{content: content("application/x-tar")}},
			wantKind: scan.TargetKindArchive, wantAsked: 1, wantDownloads: 1,
		},
		{
			name: "no reference can be given: the file is downloaded and handed over", mode: scan.ModeBinary,
			source:   &referring{source: &source{content: content("application/octet-stream")}},
			wantKind: scan.TargetKindFile, wantAsked: 1, wantDownloads: 1,
		},
		{
			name: "a source that says it named a reference and names none", mode: scan.ModeBinary,
			source:  &referring{source: &source{content: content("application/x-tar")}, part: scan.Part{}, found: true},
			wantErr: "named no reference", wantAsked: 1,
		},
		{
			name: "a reference by SBOM mode with SBOMs for every platform: the SBOMs are scanned, nobody is asked where the content is", mode: scan.ModeSBOM,
			source:   &referring{source: &source{sboms: []repository.SBOM{amd64SBOM}}, part: byImage, found: true},
			wantKind: scan.TargetKindSBOM,
		},
		{
			name: "SBOMs with fallback and SBOMs for every platform", mode: scan.ModeSBOMWithBinaryFallback,
			source:   &referring{source: &source{sboms: []repository.SBOM{amd64SBOM}}, part: byImage, found: true},
			wantKind: scan.TargetKindSBOM,
		},
		{
			name: "SBOMs with fallback and no SBOM: the content is scanned, by reference", mode: scan.ModeSBOMWithBinaryFallback,
			source:   &referring{source: &source{content: content(layout.MediaTypeOCIImageLayoutTarV1)}, part: byImage, found: true},
			wantKind: scan.TargetKindReference, wantAsked: 1,
		},
		{
			name: "SBOMs only and no SBOM: nothing is fetched in any way", mode: scan.ModeSBOM,
			source:  &referring{source: &source{content: content(layout.MediaTypeOCIImageLayoutTarV1)}, part: byImage, found: true},
			wantErr: scan.ErrSBOMNotAvailable.Error(),
		},
		{
			name: "a resource that is not scanned is not asked about", mode: scan.ModeBinary,
			resource: image(descriptor.Label{Name: scan.LabelBinaryScanPolicy, Value: []byte(`{"policy":"skip"}`)}),
			source:   &referring{source: &source{content: content(layout.MediaTypeOCIImageLayoutTarV1)}, part: byImage, found: true},
			wantErr:  scan.ErrSkipped.Error(),
		},
		{
			name: "the source fails to say where the content is", mode: scan.ModeBinary,
			source:  &referring{source: &source{content: content(layout.MediaTypeOCIImageLayoutTarV1)}, err: errBroken},
			wantErr: errBroken.Error(), wantAsked: 1,
		},
		{
			name: "a reference that names no place by digest is not handed out", mode: scan.ModeBinary,
			source: &referring{
				source: &source{content: content(layout.MediaTypeOCIImageLayoutTarV1)}, found: true,
				part: scan.Part{Reference: &scan.Reference{OCI: "registry.example.org/team/app:latest"}},
			},
			wantErr: "names no digest", wantAsked: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := tt.resource
			if res == nil {
				res = image()
			}
			target, err := scan.Prepare(t.Context(), tt.source, res, tt.mode)
			require.Equal(t, tt.wantAsked, tt.source.asked, "asked for a reference")
			require.Equal(t, tt.wantDownloads, tt.source.downloads, "downloads")
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.NotContains(t, err.Error(), fetchMarker)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantKind, target.Kind)
			if tt.wantKind != scan.TargetKindReference {
				for _, part := range target.Parts {
					require.Nil(t, part.Reference, "a part with content names no reference")
					require.NotNil(t, part.Content)
				}
				return
			}
			require.Len(t, target.Parts, 1)
			part := target.Parts[0]
			require.Nil(t, part.Content, "the part of a reference target has no content")
			require.Equal(t, tt.source.part.Reference, part.Reference)
			require.Equal(t, tt.source.part.MediaType, part.MediaType)
			require.Empty(t, part.Platform, "a reference names every platform of an image")
		})
	}
}

// TestPrepare_ReferenceWithContent: a source that names a reference and attaches
// content to its part does not get the content handed over beside the reference.
func TestPrepare_ReferenceWithContent(t *testing.T) {
	src := &referring{source: &source{}, found: true, part: scan.Part{
		Reference: &scan.Reference{OCI: imageReference}, Content: content(layout.MediaTypeOCIImageLayoutTarV1),
	}}
	target, err := scan.Prepare(t.Context(), src, image(), scan.ModeBinary)
	require.NoError(t, err)
	require.Equal(t, scan.TargetKindReference, target.Kind)
	require.Nil(t, target.Parts[0].Content)
}

// TestPrepare_SourceWithoutReferences: a source that cannot say where content is, as
// the one of the command line, is prepared from as before.
func TestPrepare_SourceWithoutReferences(t *testing.T) {
	src := &source{content: content(layout.MediaTypeOCIImageLayoutTarV1)}
	target, err := scan.Prepare(t.Context(), src, image(), scan.ModeBinary)
	require.NoError(t, err)
	require.Equal(t, scan.TargetKindOCILayout, target.Kind)
	require.Equal(t, 1, src.downloads)
}
