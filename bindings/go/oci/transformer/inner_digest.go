package transformer

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/content"

	"ocm.software/open-component-model/bindings/go/blob"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	internaldigest "ocm.software/open-component-model/bindings/go/oci/internal/digest"
	ociaccess "ocm.software/open-component-model/bindings/go/oci/spec/access"
	accessv1 "ocm.software/open-component-model/bindings/go/oci/spec/access/v1"
	ocistream "ocm.software/open-component-model/bindings/go/oci/stream"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/repository/integrity"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// InnerDigestVerifier checks want, the genericBlobDigest/v1 a resource records, against a blob
// inside the OCI artifact at root in store, for a format that records such a digest instead of
// the manifest digest. OCM v1 does that for an oci:// helm chart: it records its chart layer.
// It fails if want names no such blob. The binding of the format supplies it, so this package
// knows no format.
type InnerDigestVerifier func(ctx context.Context, store content.Fetcher, root ocispec.Descriptor, want digest.Digest) error

// verifyInnerDigest reports whether the digest of source names a blob inside the artifact at the
// root of stream, as verify checks it, and not the root. The target cannot keep such a digest:
// its store records the ociArtifactDigest/v1 of the root instead, which breaks a signature over
// the source digest. A genericBlobDigest/v1 of the root (OCM v2 before v0.22.0) is kept, so a
// signature over it stays valid. Without verify, every digest must name the root.
func verifyInnerDigest(ctx context.Context, verify InnerDigestVerifier, source *descriptor.Resource, stream ocistream.ResourceStream) (bool, error) {
	if verify == nil || !isGenericBlobDigest(source.Digest) {
		return false, nil
	}
	want, err := integrity.ParseDigest(source.Digest)
	if err != nil {
		return false, fmt.Errorf("resource %q: %w", source.Name, err)
	}
	if want == "" || want == stream.Root().Digest {
		return false, nil
	}
	if err := verify(ctx, stream, stream.Root(), want); err != nil {
		return false, fmt.Errorf("resource %q: %w", source.Name, err)
	}
	return true, nil
}

func isGenericBlobDigest(d *descriptor.Digest) bool {
	return internaldigest.IsComplete(d) && d.NormalisationAlgorithm == descriptor.GenericBlobDigestV1
}

// downloadOCIArtifact downloads the OCI artifact of source from repo. Only an OCI image whose
// genericBlobDigest/v1 may name a blob inside it (see verifyInnerDigest) is read from
// streamingRepo instead: that check needs the manifest first, while a download checks the
// digest against the manifest only.
func downloadOCIArtifact(ctx context.Context, repo repository.ResourceRepository, streamingRepo ocistream.ResourceRepository, verify InnerDigestVerifier, source *descriptor.Resource, creds runtime.Typed) (_ blob.ReadOnlyBlob, inner bool, _ error) {
	if streamingRepo == nil || verify == nil || !isGenericBlobDigest(source.Digest) || !isOCIImage(source.Access) {
		content, err := repo.DownloadResource(ctx, source, creds)
		return content, false, err
	}
	stream, err := streamingRepo.DownloadResourceStream(ctx, source, creds)
	if err != nil {
		return nil, false, err
	}
	if inner, err = verifyInnerDigest(ctx, verify, source, stream); err != nil {
		return nil, false, err
	}
	if !inner {
		if err := integrity.VerifyOCIArtifact(ctx, source.Digest, stream.Root().Digest, integrity.WithLogAttrs(slog.Any("resource", source.ToIdentity()))); err != nil {
			return nil, false, fmt.Errorf("resource %q: %w", source.Name, err)
		}
	}
	content, err := stream.Materialize(ctx)
	return content, inner, err
}

// isOCIImage reports whether access is an OCI image, which can be streamed, unlike a layer.
func isOCIImage(access runtime.Typed) bool {
	if access == nil {
		return false
	}
	typed, err := ociaccess.Scheme.NewObject(access.GetType())
	if err != nil {
		return false
	}
	_, ok := typed.(*accessv1.OCIImage)
	return ok
}
