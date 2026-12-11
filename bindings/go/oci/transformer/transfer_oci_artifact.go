package transformer

import (
	"context"
	"errors"
	"fmt"

	"github.com/opencontainers/go-digest"

	"ocm.software/open-component-model/bindings/go/credentials"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	internaldigest "ocm.software/open-component-model/bindings/go/oci/internal/digest"
	"ocm.software/open-component-model/bindings/go/oci/spec/transformation/v1alpha1"
	ocistream "ocm.software/open-component-model/bindings/go/oci/stream"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/repository/integrity"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// TransferOCIArtifact is a fused transformer that streams OCI artifacts directly
// between registries using ResourceStream, bypassing tar materialization.
type TransferOCIArtifact struct {
	Scheme             *runtime.Scheme
	Repository         repository.ResourceRepository
	CredentialProvider credentials.Resolver
}

func (t *TransferOCIArtifact) Transform(ctx context.Context, step runtime.Typed) (runtime.Typed, error) {
	var transformation v1alpha1.TransferOCIArtifact
	if err := t.Scheme.Convert(step, &transformation); err != nil {
		return nil, fmt.Errorf("failed converting generic transformation to transfer oci artifact transformation: %w", err)
	}
	if transformation.Spec == nil {
		return nil, fmt.Errorf("spec is required for transfer oci artifact transformation")
	}
	if transformation.Spec.Resource == nil {
		return nil, fmt.Errorf("source resource is required")
	}
	if transformation.Spec.TargetResource == nil {
		return nil, fmt.Errorf("target resource is required")
	}
	if transformation.Output == nil {
		transformation.Output = &v1alpha1.TransferOCIArtifactOutput{}
	}

	srcResource := descriptor.ConvertFromV2Resource(transformation.Spec.Resource)
	targetResource := descriptor.ConvertFromV2Resource(transformation.Spec.TargetResource)

	// Resolve source credentials
	var srcCreds runtime.Typed
	if t.CredentialProvider != nil {
		if consumerId, err := t.Repository.GetResourceCredentialConsumerIdentity(ctx, srcResource); err == nil {
			if srcCreds, err = t.CredentialProvider.Resolve(ctx, consumerId); err != nil {
				if !errors.Is(err, credentials.ErrNotFound) {
					return nil, fmt.Errorf("failed resolving source credentials: %w", err)
				}
			}
		}
	}

	// Resolve target credentials
	var dstCreds runtime.Typed
	if t.CredentialProvider != nil {
		if consumerId, err := t.Repository.GetResourceCredentialConsumerIdentity(ctx, targetResource); err == nil {
			if dstCreds, err = t.CredentialProvider.Resolve(ctx, consumerId); err != nil {
				if !errors.Is(err, credentials.ErrNotFound) {
					return nil, fmt.Errorf("failed resolving target credentials: %w", err)
				}
			}
		}
	}

	// Try streaming path
	streamingRepo, ok := t.Repository.(ocistream.ResourceRepository)
	if !ok {
		return nil, fmt.Errorf("repository does not support streaming transfers")
	}

	stream, err := streamingRepo.DownloadResourceStream(ctx, srcResource, srcCreds)
	if err != nil {
		return nil, fmt.Errorf("failed creating resource stream for %v: %w", srcResource.ToIdentity(), err)
	}
	dropChartLayerDigest(srcResource, targetResource, stream.Root().Digest)

	updatedResource, err := streamingRepo.UploadResourceStream(ctx, targetResource, stream, dstCreds)
	if err != nil {
		return nil, fmt.Errorf("failed streaming OCI artifact %v: %w", srcResource.ToIdentity(), err)
	}

	// Convert resource back to v2 format
	v2UpdatedResource, err := descriptor.ConvertToV2Resource(t.Scheme, updatedResource)
	if err != nil {
		return nil, fmt.Errorf("failed converting resource to v2 format: %w", err)
	}

	transformation.Output.Resource = v2UpdatedResource
	return &transformation, nil
}

// dropChartLayerDigest removes the digest of target when it is the genericBlobDigest/v1 of the
// chart layer of an oci:// helm chart, as OCM v1 records it. The target store then records the
// ociArtifactDigest/v1 of root. Such a digest is the source digest and does not match root:
// the source read accepts a genericBlobDigest/v1 that does not match root only as the chart
// layer digest of root. A genericBlobDigest/v1 that matches root is the manifest digest, as OCM
// v2 before v0.21.0 records it; it is kept with its label, so a signature over it stays valid.
func dropChartLayerDigest(source, target *descriptor.Resource, root digest.Digest) {
	d := target.Digest
	if !internaldigest.IsComplete(d) || d.NormalisationAlgorithm != descriptor.GenericBlobDigestV1 {
		return
	}
	if source.Digest == nil || *source.Digest != *d {
		return
	}
	// Parsed as the source read parses it, which also accepts uppercase and prefixed values.
	if want, err := integrity.ParseDigest(d); err != nil || want == root {
		return
	}
	target.Digest = nil
}
