package transformer

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/oras-project/oras-go/v3/content/memory"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	v2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	"ocm.software/open-component-model/bindings/go/oci/repository/provider"
	ctfspec "ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/ctf"
	"ocm.software/open-component-model/bindings/go/oci/spec/transformation/v1alpha1"
	ocistream "ocm.software/open-component-model/bindings/go/oci/stream"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// helmChartStream pushes an oci:// helm chart into an in-memory store and returns a stream
// rooted at its manifest, with the manifest digest and the chart layer digest.
func helmChartStream(t *testing.T, layers ...[2]string) (stream *ocistream.OCIResourceStream, manifest, layer digest.Digest) {
	t.Helper()
	r := require.New(t)
	store := memory.New()
	push := func(mediaType string, data []byte) ocispec.Descriptor {
		desc := content.NewDescriptorFromBytes(mediaType, data)
		r.NoError(store.Push(t.Context(), desc, bytes.NewReader(data)))
		return desc
	}
	config := push("application/vnd.cncf.helm.config.v1+json", []byte(`{"name":"mychart","version":"0.1.0"}`))
	chart := push("application/vnd.cncf.helm.chart.content.v1.tar+gzip", []byte("chart archive"))
	all := []ocispec.Descriptor{chart}
	for _, l := range layers {
		all = append(all, push(l[0], []byte(l[1])))
	}
	raw, err := json.Marshal(ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    config,
		Layers:    all,
	})
	r.NoError(err)
	root := push(ocispec.MediaTypeImageManifest, raw)
	return &ocistream.OCIResourceStream{ReadOnlyGraphStorage: store, Descriptor: root, TempDir: t.TempDir()}, root.Digest, chart.Digest
}

// chartDigestCases are the digests an oci:// chart carries, with the digest the target must
// record. A genericBlobDigest/v1 manifest digest (OCM v2 before v0.22.0) is kept with its
// label, so a signature over it stays valid. A chart layer digest (OCM v1) is replaced by the
// ociArtifactDigest/v1 of the manifest. A genericBlobDigest/v1 that names neither fails the copy.
func chartDigestCases(manifest, layer digest.Digest) []struct {
	name       string
	digest     *v2.Digest
	wantDigest *v2.Digest
	wantError  string
} {
	ociArtifact := &v2.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: descriptor.OCIArtifactDigestV1, Value: manifest.Encoded()}
	genericManifest := &v2.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: descriptor.GenericBlobDigestV1, Value: manifest.Encoded()}
	prefixedManifest := &v2.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: descriptor.GenericBlobDigestV1, Value: manifest.String()}
	chartLayer := &v2.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: descriptor.GenericBlobDigestV1, Value: layer.Encoded()}
	upperChartLayer := &v2.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: descriptor.GenericBlobDigestV1, Value: strings.ToUpper(layer.Encoded())}
	movedTag := &v2.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: descriptor.GenericBlobDigestV1, Value: digest.FromString("another chart").Encoded()}
	return []struct {
		name       string
		digest     *v2.Digest
		wantDigest *v2.Digest
		wantError  string
	}{
		{name: "manifest digest", digest: ociArtifact, wantDigest: ociArtifact},
		{name: "manifest digest labelled genericBlobDigest/v1 is kept", digest: genericManifest, wantDigest: genericManifest},
		{name: "prefixed manifest digest labelled genericBlobDigest/v1 is kept", digest: prefixedManifest, wantDigest: prefixedManifest},
		{name: "chart layer digest is replaced", digest: chartLayer, wantDigest: ociArtifact},
		{name: "uppercase chart layer digest is replaced", digest: upperChartLayer, wantDigest: ociArtifact},
		{name: "digest of a chart the tag no longer points to fails", digest: movedTag, wantError: "digest value mismatch"},
	}
}

func chartResource(d *v2.Digest, access *runtime.Raw) *v2.Resource {
	return &v2.Resource{
		ElementMeta: v2.ElementMeta{ObjectMeta: v2.ObjectMeta{Name: "mychart", Version: "0.1.0"}},
		Type:        "helmChart",
		Relation:    v2.ExternalRelation,
		Access:      access,
		Digest:      d.DeepCopy(),
	}
}

func chartOCIAccess() *runtime.Raw {
	return &runtime.Raw{
		Type: runtime.NewVersionedType("ociArtifact", "v1"),
		Data: []byte(`{"type":"ociArtifact/v1","imageReference":"ghcr.io/charts/mychart:0.1.0"}`),
	}
}

// lastLayerDigest is an InnerDigestVerifier that accepts the digest of the last layer.
func lastLayerDigest(ctx context.Context, store content.Fetcher, root ocispec.Descriptor, want digest.Digest) error {
	raw, err := content.FetchAll(ctx, store, root)
	if err != nil {
		return err
	}
	var m ocispec.Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return err
	}
	if len(m.Layers) == 0 || m.Layers[len(m.Layers)-1].Digest != want {
		return fmt.Errorf("digest value mismatch: expected %s", want)
	}
	return nil
}

// streamingRepository serves stream and records the resource uploaded with it. The upload
// completes a missing digest from the stream root, as the OCI repository does.
type streamingRepository struct {
	ocistream.ResourceRepository
	stream   ocistream.ResourceStream
	uploaded *descriptor.Resource
}

func (s *streamingRepository) DownloadResourceStream(context.Context, *descriptor.Resource, runtime.Typed) (ocistream.ResourceStream, error) {
	return s.stream, nil
}

func (s *streamingRepository) UploadResourceStream(_ context.Context, res *descriptor.Resource, _ ocistream.ResourceStream, _ runtime.Typed) (*descriptor.Resource, error) {
	s.uploaded = res.DeepCopy()
	res = res.DeepCopy()
	if res.Digest == nil {
		res.Digest = &descriptor.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: descriptor.OCIArtifactDigestV1, Value: s.stream.Root().Digest.Encoded()}
	}
	return res, nil
}

// TestTransferOCIArtifact_ChartDigest checks the digest the target of a separate OCI artifact
// records for an oci:// chart.
func TestTransferOCIArtifact_ChartDigest(t *testing.T) {
	stream, manifest, layer := helmChartStream(t)
	for _, tc := range chartDigestCases(manifest, layer) {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			repo := &streamingRepository{stream: stream}
			scheme := runtime.NewScheme()
			scheme.MustRegisterScheme(v1alpha1.Scheme)
			out, err := (&TransferOCIArtifact{Scheme: scheme, Repository: repo, InnerDigestVerifier: lastLayerDigest}).Transform(t.Context(), &v1alpha1.TransferOCIArtifact{
				Type: v1alpha1.TransferOCIArtifactV1alpha1,
				Spec: &v1alpha1.TransferOCIArtifactSpec{
					Resource:       chartResource(tc.digest, chartOCIAccess()),
					TargetResource: chartResource(tc.digest, chartOCIAccess()),
				},
			})
			if tc.wantError != "" {
				r.ErrorContains(err, tc.wantError)
				return
			}
			r.NoError(err)
			r.Equal(tc.wantDigest, out.(*v1alpha1.TransferOCIArtifact).Output.Resource.Digest)
		})
	}
}

// layoutBlobRepository serves the stream as the layout blob the OCI repository downloads,
// without checking a digest, as a repository that cannot stream.
type layoutBlobRepository struct {
	repository.ResourceRepository
	stream *ocistream.OCIResourceStream
}

func (l *layoutBlobRepository) DownloadResource(ctx context.Context, _ *descriptor.Resource, _ runtime.Typed) (blob.ReadOnlyBlob, error) {
	return ocistream.NewLayoutBlob(ctx, l.stream), nil
}

// streamingLayoutRepository serves the stream to a streaming download.
type streamingLayoutRepository struct {
	ocistream.ResourceRepository
	stream *ocistream.OCIResourceStream
}

func (s *streamingLayoutRepository) DownloadResourceStream(context.Context, *descriptor.Resource, runtime.Typed) (ocistream.ResourceStream, error) {
	return s.stream, nil
}

// TestTransferOCIArtifactToLocalBlob_ChartDigest checks the digest a CTF local blob records
// for an oci:// chart. The CTF store verifies a complete digest against the manifest.
func TestTransferOCIArtifactToLocalBlob_ChartDigest(t *testing.T) {
	stream, manifest, layer := helmChartStream(t)
	for _, tc := range chartDigestCases(manifest, layer) {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			targetSpec := ctfspec.Repository{
				Type:       runtime.NewVersionedType(ctfspec.Type, ctfspec.Version),
				FilePath:   t.TempDir(),
				AccessMode: ctfspec.AccessModeReadWrite + "|" + ctfspec.AccessModeCreate,
			}
			scheme := runtime.NewScheme()
			scheme.MustRegisterScheme(v1alpha1.Scheme)
			transformer := &TransferOCIArtifactToLocalBlob{
				Scheme:              scheme,
				RepoProvider:        provider.NewComponentVersionRepositoryProvider(),
				Repository:          &layoutBlobRepository{stream: stream},
				StreamingRepository: &streamingLayoutRepository{stream: stream},
				InnerDigestVerifier: lastLayerDigest,
			}
			localBlob := &runtime.Raw{}
			r.NoError(v2.Scheme.Convert(&v2.LocalBlob{
				Type:          runtime.NewVersionedType(v2.LocalBlobAccessType, v2.LocalBlobAccessTypeVersion),
				ReferenceName: "charts/mychart:0.1.0",
			}, localBlob))
			out, err := transformer.Transform(t.Context(), &v1alpha1.TransferOCIArtifactToCTFLocalBlob{
				Type: v1alpha1.TransferOCIArtifactToCTFLocalBlobV1alpha1,
				Spec: &v1alpha1.TransferOCIArtifactToCTFLocalBlobSpec{
					Resource:       chartResource(tc.digest, chartOCIAccess()),
					Repository:     targetSpec,
					Component:      "ocm.software/test",
					Version:        "1.0.0",
					TargetResource: chartResource(tc.digest, localBlob),
				},
			})
			if tc.wantError != "" {
				r.ErrorContains(err, tc.wantError)
				return
			}
			r.NoError(err)
			r.Equal(tc.wantDigest, out.(*v1alpha1.TransferOCIArtifactToCTFLocalBlob).Output.Resource.Digest)
		})
	}
}

// TestTransferOCIArtifact_WithoutInnerDigestVerifier checks that without a verifier a digest
// must name the manifest: a chart layer digest fails the copy.
func TestTransferOCIArtifact_WithoutInnerDigestVerifier(t *testing.T) {
	r := require.New(t)
	stream, _, layer := helmChartStream(t)
	d := &v2.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: descriptor.GenericBlobDigestV1, Value: layer.Encoded()}
	scheme := runtime.NewScheme()
	scheme.MustRegisterScheme(v1alpha1.Scheme)
	repo := &streamingRepository{stream: stream}
	_, err := (&TransferOCIArtifact{Scheme: scheme, Repository: repo}).Transform(t.Context(), &v1alpha1.TransferOCIArtifact{
		Type: v1alpha1.TransferOCIArtifactV1alpha1,
		Spec: &v1alpha1.TransferOCIArtifactSpec{
			Resource:       chartResource(d, chartOCIAccess()),
			TargetResource: chartResource(d, chartOCIAccess()),
		},
	})
	r.NoError(err, "the fake upload does not check the digest")
	r.Equal(descriptor.ConvertFromV2Digest(d), repo.uploaded.Digest, "the chart layer digest must reach the upload, which checks it against the manifest")
}

// TestTransferOCIArtifactToLocalBlob_NonStreamingRepository checks that without a streaming
// repository the download of Repository is used, which checks the digest itself.
func TestTransferOCIArtifactToLocalBlob_NonStreamingRepository(t *testing.T) {
	r := require.New(t)
	stream, manifest, _ := helmChartStream(t)
	d := &v2.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: descriptor.OCIArtifactDigestV1, Value: manifest.Encoded()}
	scheme := runtime.NewScheme()
	scheme.MustRegisterScheme(v1alpha1.Scheme)
	localBlob := &runtime.Raw{}
	r.NoError(v2.Scheme.Convert(&v2.LocalBlob{
		Type:          runtime.NewVersionedType(v2.LocalBlobAccessType, v2.LocalBlobAccessTypeVersion),
		ReferenceName: "charts/mychart:0.1.0",
	}, localBlob))
	out, err := (&TransferOCIArtifactToLocalBlob{
		Scheme:       scheme,
		RepoProvider: provider.NewComponentVersionRepositoryProvider(),
		Repository:   &layoutBlobRepository{stream: stream},
	}).Transform(t.Context(), &v1alpha1.TransferOCIArtifactToCTFLocalBlob{
		Type: v1alpha1.TransferOCIArtifactToCTFLocalBlobV1alpha1,
		Spec: &v1alpha1.TransferOCIArtifactToCTFLocalBlobSpec{
			Resource: chartResource(d, chartOCIAccess()),
			Repository: ctfspec.Repository{
				Type:       runtime.NewVersionedType(ctfspec.Type, ctfspec.Version),
				FilePath:   t.TempDir(),
				AccessMode: ctfspec.AccessModeReadWrite + "|" + ctfspec.AccessModeCreate,
			},
			Component:      "ocm.software/test",
			Version:        "1.0.0",
			TargetResource: chartResource(d, localBlob),
		},
	})
	r.NoError(err)
	r.Equal(d, out.(*v1alpha1.TransferOCIArtifactToCTFLocalBlob).Output.Resource.Digest)
}
