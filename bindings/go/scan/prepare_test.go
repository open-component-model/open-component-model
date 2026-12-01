package scan_test

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/blob/direct"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/oci/spec/layout"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
)

// source is a scan.Source that returns what it is given and counts how often it is asked.
type source struct {
	content  blob.ReadOnlyBlob
	download error
	sboms    []repository.SBOM
	discover error

	downloads, discoveries int
}

func (s *source) Download(context.Context, *descriptor.Resource) (blob.ReadOnlyBlob, error) {
	s.downloads++
	return s.content, s.download
}

func (s *source) SBOMs(context.Context, *descriptor.Resource) ([]repository.SBOM, error) {
	s.discoveries++
	return s.sboms, s.discover
}

// plainBlob is a blob that knows no media type.
type plainBlob struct{ data string }

func (b *plainBlob) ReadCloser() (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(b.data)), nil
}

func content(mediaType string) blob.ReadOnlyBlob {
	return direct.NewFromBytes([]byte("content"), direct.WithMediaType(mediaType))
}

func image(labels ...descriptor.Label) *descriptor.Resource {
	return &descriptor.Resource{
		ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "image", Version: "1.0.0", Labels: labels}},
		Type:        "ociImage",
	}
}

func sbom(os, architecture, predicateType, data string) repository.SBOM {
	return repository.SBOM{
		Platform:      repository.Platform{OS: os, Architecture: architecture},
		PredicateType: predicateType,
		Data:          []byte(data),
	}
}

func read(t *testing.T, b blob.ReadOnlyBlob) string {
	t.Helper()
	rc, err := b.ReadCloser()
	require.NoError(t, err)
	defer func() { require.NoError(t, rc.Close()) }()
	data, err := io.ReadAll(rc)
	require.NoError(t, err)
	return string(data)
}

var (
	arm64      = repository.Platform{OS: "linux", Architecture: "arm64"}
	incomplete = &repository.IncompleteSBOMCoverageError{Missing: []repository.Platform{arm64}}
	errBroken  = errors.New("registry unavailable")
)

func TestPrepare_Content(t *testing.T) {
	tests := []struct {
		name      string
		mode      scan.Mode
		mediaType string
		plain     bool
		want      scan.TargetKind
	}{
		{name: "an OCI layout", mode: scan.ModeBinary, mediaType: layout.MediaTypeOCIImageLayoutTarV1, want: scan.TargetKindOCILayout},
		{name: "a compressed OCI layout", mode: scan.ModeBinary, mediaType: layout.MediaTypeOCIImageLayoutTarGzipV1, want: scan.TargetKindOCILayout},
		{name: "the default mode is binary", mode: "", mediaType: layout.MediaTypeOCIImageLayoutTarV1, want: scan.TargetKindOCILayout},
		{name: "a tar", mode: scan.ModeBinary, mediaType: "application/x-tar", want: scan.TargetKindArchive},
		{name: "a compressed tar", mode: scan.ModeBinary, mediaType: "application/vnd.oci.image.layer.v1.tar+gzip", want: scan.TargetKindArchive},
		{name: "anything else", mode: scan.ModeBinary, mediaType: "application/octet-stream", want: scan.TargetKindFile},
		{name: "no media type", mode: scan.ModeBinary, plain: true, want: scan.TargetKindFile},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			// A discovery in mode binary would fail the test through the error it returns.
			src := &source{content: content(tt.mediaType), discover: errBroken}
			if tt.plain {
				src.content = &plainBlob{data: "content"}
			}

			target, err := scan.Prepare(t.Context(), src, image(), tt.mode)
			r.NoError(err)
			r.Equal(tt.want, target.Kind)
			r.Len(target.Parts, 1)
			r.Empty(target.Parts[0].Platform, "content is never narrowed to a platform")
			r.Equal(tt.mediaType, target.Parts[0].MediaType)
			r.Same(src.content, target.Parts[0].Content)
			r.Equal(1, src.downloads)
			r.Zero(src.discoveries, "mode binary never looks for sboms")
		})
	}
}

func TestPrepare_SBOMs(t *testing.T) {
	ociLayout := content(layout.MediaTypeOCIImageLayoutTarV1)

	t.Run("every platform attested gives one part per platform, ordered by platform", func(t *testing.T) {
		for _, mode := range []scan.Mode{scan.ModeSBOMWithBinaryFallback, scan.ModeSBOM} {
			t.Run(string(mode), func(t *testing.T) {
				r := require.New(t)
				src := &source{content: ociLayout, sboms: []repository.SBOM{
					sbom("linux", "arm64", repository.PredicateTypeSPDX, "arm64 spdx"),
					sbom("linux", "arm64", repository.PredicateTypeCycloneDX, "arm64 cyclonedx"),
					sbom("linux", "arm64", repository.PredicateTypeCycloneDX, "arm64 second cyclonedx"),
					sbom("linux", "amd64", repository.PredicateTypeSPDX, "amd64 spdx"),
					sbom("linux", "amd64", repository.PredicateTypeSPDX, "amd64 second spdx"),
				}}

				target, err := scan.Prepare(t.Context(), src, image(), mode)
				r.NoError(err)
				r.Equal(scan.TargetKindSBOM, target.Kind)
				r.Len(target.Parts, 2)

				r.Equal("linux/amd64", target.Parts[0].Platform)
				r.Equal(repository.MediaTypeSPDXJSON, target.Parts[0].MediaType)
				r.Equal("amd64 spdx", read(t, target.Parts[0].Content))

				r.Equal("linux/arm64", target.Parts[1].Platform)
				r.Equal(repository.MediaTypeCycloneDXJSON, target.Parts[1].MediaType)
				r.Equal("arm64 cyclonedx", read(t, target.Parts[1].Content), "CycloneDX is preferred over SPDX")

				r.Equal(1, src.discoveries)
				r.Zero(src.downloads, "attached sboms replace the content")
			})
		}
	})

	t.Run("sboms that name no platform give one part", func(t *testing.T) {
		r := require.New(t)
		src := &source{sboms: []repository.SBOM{{PredicateType: repository.PredicateTypeCycloneDX, Data: []byte("{}")}}}

		target, err := scan.Prepare(t.Context(), src, image(), scan.ModeSBOM)
		r.NoError(err)
		r.Equal(scan.TargetKindSBOM, target.Kind)
		r.Len(target.Parts, 1)
		r.Empty(target.Parts[0].Platform)
	})

	t.Run("without full coverage the fallback mode scans the content", func(t *testing.T) {
		tests := []struct {
			name     string
			sboms    []repository.SBOM
			discover error
		}{
			{name: "no sbom"},
			{name: "one platform unattested", discover: incomplete},
			{name: "one platform with a document of unknown format", sboms: []repository.SBOM{
				sbom("linux", "amd64", repository.PredicateTypeCycloneDX, "{}"),
				sbom("linux", "arm64", "https://example.org/other", "{}"),
			}},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				r := require.New(t)
				src := &source{content: ociLayout, sboms: tt.sboms, discover: tt.discover}

				target, err := scan.Prepare(t.Context(), src, image(), scan.ModeSBOMWithBinaryFallback)
				r.NoError(err)
				r.Equal(scan.TargetKindOCILayout, target.Kind)
				r.Len(target.Parts, 1)
				r.Same(ociLayout, target.Parts[0].Content)
				r.Equal(1, src.discoveries)
				r.Equal(1, src.downloads)
			})
		}
	})

	t.Run("without full coverage mode sbom fails and downloads nothing", func(t *testing.T) {
		t.Run("no sbom", func(t *testing.T) {
			r := require.New(t)
			src := &source{content: ociLayout}

			_, err := scan.Prepare(t.Context(), src, image(), scan.ModeSBOM)
			r.ErrorIs(err, scan.ErrSBOMNotAvailable)
			r.NotErrorIs(err, repository.ErrIncompleteSBOMCoverage)
			r.NotErrorIs(err, scan.ErrSkipped)
			r.Zero(src.downloads)
		})

		t.Run("one platform unattested", func(t *testing.T) {
			r := require.New(t)
			src := &source{content: ociLayout, discover: incomplete}

			_, err := scan.Prepare(t.Context(), src, image(), scan.ModeSBOM)
			r.ErrorIs(err, scan.ErrSBOMNotAvailable)
			r.ErrorIs(err, repository.ErrIncompleteSBOMCoverage)
			r.ErrorContains(err, "linux/arm64")
			var coverage *repository.IncompleteSBOMCoverageError
			r.ErrorAs(err, &coverage)
			r.Equal([]repository.Platform{arm64}, coverage.Missing)
			r.Zero(src.downloads)
		})

		t.Run("one platform with a document of unknown format", func(t *testing.T) {
			r := require.New(t)
			src := &source{content: ociLayout, sboms: []repository.SBOM{
				sbom("linux", "amd64", repository.PredicateTypeCycloneDX, "{}"),
				sbom("linux", "arm64", "", "{}"),
			}}

			_, err := scan.Prepare(t.Context(), src, image(), scan.ModeSBOM)
			r.ErrorIs(err, scan.ErrSBOMNotAvailable)
			r.ErrorContains(err, "linux/arm64")
			r.NotContains(err.Error(), "linux/amd64")
			r.Zero(src.downloads)
		})
	})

	t.Run("a failing discovery fails in both sbom modes", func(t *testing.T) {
		for _, mode := range []scan.Mode{scan.ModeSBOMWithBinaryFallback, scan.ModeSBOM} {
			t.Run(string(mode), func(t *testing.T) {
				r := require.New(t)
				src := &source{content: ociLayout, discover: errBroken}

				_, err := scan.Prepare(t.Context(), src, image(), mode)
				r.ErrorIs(err, errBroken)
				r.NotErrorIs(err, scan.ErrSBOMNotAvailable)
				r.Zero(src.downloads, "a registry failure must not be papered over by scanning content")
			})
		}
	})
}

func TestPrepare_SBOMResource(t *testing.T) {
	tests := []struct {
		name          string
		extraIdentity runtime.Identity
		platform      string
	}{
		{name: "for the artifact as a whole", platform: ""},
		{name: "for a platform", extraIdentity: runtime.Identity{"os": "linux", "architecture": "arm64"}, platform: "linux/arm64"},
		{name: "for a platform variant", extraIdentity: runtime.Identity{"os": "linux", "architecture": "arm", "variant": "v7"}, platform: "linux/arm/v7"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// An sbom resource is its own target in every mode.
			for _, mode := range []scan.Mode{scan.ModeBinary, scan.ModeSBOM, scan.ModeSBOMWithBinaryFallback} {
				r := require.New(t)
				src := &source{content: content(repository.MediaTypeCycloneDXJSON), discover: errBroken}
				res := &descriptor.Resource{
					ElementMeta: descriptor.ElementMeta{
						ObjectMeta:    descriptor.ObjectMeta{Name: "image-sbom", Version: "1.0.0"},
						ExtraIdentity: tt.extraIdentity,
					},
					Type: "sbom",
				}

				target, err := scan.Prepare(t.Context(), src, res, mode)
				r.NoError(err)
				r.Equal(scan.TargetKindSBOM, target.Kind)
				r.Len(target.Parts, 1)
				r.Equal(tt.platform, target.Parts[0].Platform)
				r.Equal(repository.MediaTypeCycloneDXJSON, target.Parts[0].MediaType)
				r.Same(src.content, target.Parts[0].Content)
				r.Equal(1, src.downloads)
				r.Zero(src.discoveries)
			}
		})
	}
}

func TestPrepare_ScanPolicyLabel(t *testing.T) {
	label := func(value string) descriptor.Label {
		return descriptor.Label{Name: scan.LabelBinaryScanPolicy, Value: jsontext.Value(value)}
	}
	other := descriptor.Label{Name: "example.org/other", Value: jsontext.Value(`{"policy":"skip"}`)}

	t.Run("skip", func(t *testing.T) {
		for _, mode := range []scan.Mode{scan.ModeBinary, scan.ModeSBOM, scan.ModeSBOMWithBinaryFallback} {
			r := require.New(t)
			src := &source{content: content("application/x-tar")}

			target, err := scan.Prepare(t.Context(), src, image(other, label(`{"policy":"skip"}`)), mode)
			r.ErrorIs(err, scan.ErrSkipped)
			r.Empty(target)
			r.Zero(src.downloads)
			r.Zero(src.discoveries)
		}
	})

	t.Run("scan, and labels of other names, change nothing", func(t *testing.T) {
		r := require.New(t)
		src := &source{content: content("application/x-tar")}

		target, err := scan.Prepare(t.Context(), src, image(other, label(`{"policy":"scan"}`)), scan.ModeBinary)
		r.NoError(err)
		r.Equal(scan.TargetKindArchive, target.Kind)
	})

	t.Run("a value that cannot be understood is an error, not a decision", func(t *testing.T) {
		for _, value := range []string{`{"policy":"never"}`, `{}`, `"skip"`, `{"policy":`} {
			r := require.New(t)
			src := &source{content: content("application/x-tar")}

			_, err := scan.Prepare(t.Context(), src, image(label(value)), scan.ModeBinary)
			r.ErrorContains(err, scan.LabelBinaryScanPolicy, value)
			r.NotErrorIs(err, scan.ErrSkipped)
			r.ErrorIs(err, scan.ErrInvalidScanPolicy, "preparing it again would fail the same way: %s", value)
			r.Zero(src.downloads)
		}
	})
}

func TestPrepare_Errors(t *testing.T) {
	t.Run("no resource", func(t *testing.T) {
		_, err := scan.Prepare(t.Context(), &source{}, nil, scan.ModeBinary)
		require.ErrorContains(t, err, "without a resource")
	})

	t.Run("unknown mode", func(t *testing.T) {
		r := require.New(t)
		src := &source{content: content("application/x-tar")}
		_, err := scan.Prepare(t.Context(), src, image(), "content")
		r.ErrorContains(err, `unknown scan mode "content"`)
		r.Zero(src.downloads)
	})

	t.Run("download fails", func(t *testing.T) {
		r := require.New(t)
		_, err := scan.Prepare(t.Context(), &source{download: errBroken}, image(), scan.ModeBinary)
		r.ErrorIs(err, errBroken)
		r.ErrorContains(err, `failed to download resource "image"`)
	})

	t.Run("download returns nothing", func(t *testing.T) {
		_, err := scan.Prepare(t.Context(), &source{}, image(), scan.ModeBinary)
		require.ErrorContains(t, err, "returned no content")
	})
}

// recorder is a tracer provider that keeps what Prepare tells its span.
type recorder struct {
	noop.TracerProvider

	tracer string
	spans  []*recordedSpan
}

func (r *recorder) Tracer(name string, _ ...trace.TracerOption) trace.Tracer {
	r.tracer = name
	return recordingTracer{recorder: r}
}

type recordingTracer struct {
	noop.Tracer

	recorder *recorder
}

func (t recordingTracer) Start(ctx context.Context, name string, _ ...trace.SpanStartOption) (context.Context, trace.Span) {
	span := &recordedSpan{name: name, attributes: map[attribute.Key]string{}}
	t.recorder.spans = append(t.recorder.spans, span)
	return ctx, span
}

type recordedSpan struct {
	noop.Span

	name       string
	attributes map[attribute.Key]string
	status     codes.Code
	errs       []error
	ended      bool
}

func (s *recordedSpan) SetAttributes(attributes ...attribute.KeyValue) {
	for _, kv := range attributes {
		s.attributes[kv.Key] = kv.Value.AsString()
	}
}

func (s *recordedSpan) SetStatus(code codes.Code, _ string) { s.status = code }

func (s *recordedSpan) RecordError(err error, _ ...trace.EventOption) { s.errs = append(s.errs, err) }

func (s *recordedSpan) End(...trace.SpanEndOption) { s.ended = true }

func TestPrepare_Span(t *testing.T) {
	record := func(t *testing.T) *recorder {
		t.Helper()
		rec := &recorder{}
		otel.SetTracerProvider(rec)
		t.Cleanup(func() { otel.SetTracerProvider(noop.NewTracerProvider()) })
		return rec
	}

	t.Run("a prepared target", func(t *testing.T) {
		r := require.New(t)
		rec := record(t)

		_, err := scan.Prepare(t.Context(), &source{content: content(layout.MediaTypeOCIImageLayoutTarV1)}, image(), "")
		r.NoError(err)

		r.Equal(scan.TracerName, rec.tracer)
		r.Len(rec.spans, 1)
		span := rec.spans[0]
		r.Equal("scan.prepare", span.name)
		r.Equal(map[attribute.Key]string{
			"ocm.resource.name":    "image",
			"ocm.resource.version": "1.0.0",
			"scan.mode":            "binary",
			"scan.target":          "oci_layout",
		}, span.attributes)
		r.Equal(codes.Unset, span.status)
		r.Empty(span.errs)
		r.True(span.ended)
	})

	t.Run("a failure is recorded", func(t *testing.T) {
		r := require.New(t)
		rec := record(t)

		_, err := scan.Prepare(t.Context(), &source{}, image(), scan.ModeSBOM)
		r.ErrorIs(err, scan.ErrSBOMNotAvailable)

		r.Len(rec.spans, 1)
		span := rec.spans[0]
		r.Equal("sbom", span.attributes["scan.mode"])
		r.NotContains(span.attributes, attribute.Key("scan.target"))
		r.Equal(codes.Error, span.status)
		r.Len(span.errs, 1)
		r.True(span.ended)
	})

	t.Run("a skipped resource is no failure", func(t *testing.T) {
		r := require.New(t)
		rec := record(t)

		skip := descriptor.Label{Name: scan.LabelBinaryScanPolicy, Value: jsontext.Value(`{"policy":"skip"}`)}
		_, err := scan.Prepare(t.Context(), &source{}, image(skip), scan.ModeBinary)
		r.ErrorIs(err, scan.ErrSkipped)

		r.Len(rec.spans, 1)
		r.Equal(codes.Unset, rec.spans[0].status)
		r.Empty(rec.spans[0].errs)
		r.True(rec.spans[0].ended)
	})
}
