package transformer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"

	"go.opentelemetry.io/otel/attribute"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/blob/filesystem"
	blobv1alpha1 "ocm.software/open-component-model/bindings/go/blob/filesystem/spec/access/v1alpha1"
	"ocm.software/open-component-model/bindings/go/credentials"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/oci"
	"ocm.software/open-component-model/bindings/go/oci/spec/transformation/v1alpha1"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// GetLocalResource is a transformer that retrieves local resource blobs from component versions
// in OCI and CTF repositories and buffers them to files.
type GetLocalResource struct {
	Scheme             *runtime.Scheme
	RepoProvider       repository.ComponentVersionRepositoryProvider
	CredentialProvider credentials.Resolver
	// TempDir is the directory content is buffered in when the spec sets no output path.
	// Empty means the default temporary directory of the operating system.
	TempDir string
}

func (t *GetLocalResource) Transform(ctx context.Context, step runtime.Typed) (_ runtime.Typed, err error) {
	transformation, err := t.Scheme.NewObject(step.GetType())
	if err != nil {
		return nil, fmt.Errorf("failed creating get local resource transformation object: %w", err)
	}
	if err := t.Scheme.Convert(step, transformation); err != nil {
		return nil, fmt.Errorf("failed converting generic transformation to get local resource transformation: %w", err)
	}

	var repoSpec runtime.Typed
	var component, version string
	var resourceIdentity runtime.Identity
	var pin string
	var outputPath string
	var output interface{}

	switch tr := transformation.(type) {
	case *v1alpha1.OCIGetLocalResource:
		repoSpec = &tr.Spec.Repository
		component = tr.Spec.Component
		version = tr.Spec.Version
		pin = tr.Spec.Digest
		resourceIdentity = tr.Spec.ResourceIdentity
		outputPath = tr.Spec.OutputPath
		if tr.Output == nil {
			tr.Output = &v1alpha1.OCIGetLocalResourceOutput{}
		}
		output = tr.Output
	case *v1alpha1.CTFGetLocalResource:
		repoSpec = &tr.Spec.Repository
		component = tr.Spec.Component
		version = tr.Spec.Version
		pin = tr.Spec.Digest
		resourceIdentity = tr.Spec.ResourceIdentity
		outputPath = tr.Spec.OutputPath
		if tr.Output == nil {
			tr.Output = &v1alpha1.CTFGetLocalResourceOutput{}
		}
		output = tr.Output
	default:
		return nil, fmt.Errorf("unexpected transformation type: %T", transformation)
	}

	// Validate inputs
	if component == "" {
		return nil, fmt.Errorf("component name is required")
	}
	if version == "" {
		return nil, fmt.Errorf("component version is required")
	}
	if len(resourceIdentity) == 0 {
		return nil, fmt.Errorf("resource identity is required")
	}

	var creds runtime.Typed
	if t.CredentialProvider != nil {
		if consumerId, err := t.RepoProvider.GetComponentVersionRepositoryCredentialConsumerIdentity(ctx, repoSpec); err == nil {
			if creds, err = t.CredentialProvider.Resolve(ctx, consumerId); err != nil {
				if !errors.Is(err, credentials.ErrNotFound) {
					return nil, fmt.Errorf("failed resolving credentials: %w", err)
				}
			}
		}
	}

	// Get repository
	repo, err := inSpan(ctx, SpanGetRepository, repositoryAttrs(repoSpec), func(ctx context.Context) (repository.ComponentVersionRepository, error) {
		return t.RepoProvider.GetComponentVersionRepository(ctx, repoSpec, creds)
	})
	if err != nil {
		return nil, fmt.Errorf("failed getting component version repository: %w", err)
	}
	if repo, err = repository.PinRepository(repo, component, version, pin); err != nil {
		return nil, err
	}

	// Get local resource
	var runtimeResource *descriptor.Resource
	blobContent, err := inSpan(ctx, SpanGetLocalResource, append(identityAttrs(resourceIdentity),
		attribute.String(oci.AttrComponentName, component),
		attribute.String(oci.AttrComponentVersion, version),
	), func(ctx context.Context) (_ blob.ReadOnlyBlob, err error) {
		var b blob.ReadOnlyBlob
		b, runtimeResource, err = repo.GetLocalResource(ctx, component, version, resourceIdentity)
		return b, err
	})
	if err != nil {
		return nil, fmt.Errorf("failed getting local resource %v from component %s:%s: %w",
			resourceIdentity, component, version, err)
	}

	// Determine output path
	if outputPath, err = filesystem.BufferFile(outputPath, t.TempDir, "resource"); err != nil {
		return nil, fmt.Errorf("failed determining output path: %w", err)
	}
	// BufferFile creates the file; retain it on success for the output, remove it on failure.
	defer func() {
		if err != nil {
			if removeErr := os.Remove(outputPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				slog.WarnContext(ctx, "failed to clean up local resource output file after error", "path", outputPath, "err", removeErr)
			}
		}
	}()

	// Buffer blob to file
	fileSpec, err := inSpan(ctx, SpanBufferBlob, nil, func(context.Context) (*blobv1alpha1.File, error) {
		return filesystem.BlobToSpec(blobContent, outputPath)
	})
	if err != nil {
		return nil, fmt.Errorf("failed buffering blob to file: %w", err)
	}

	// Convert resource to v2 format
	v2Resource, err := descriptor.ConvertToV2Resource(t.Scheme, runtimeResource)
	if err != nil {
		return nil, fmt.Errorf("failed converting resource to v2 format: %w", err)
	}

	// Populate output based on type
	switch out := output.(type) {
	case *v1alpha1.OCIGetLocalResourceOutput:
		out.File = *fileSpec
		out.Resource = v2Resource
	case *v1alpha1.CTFGetLocalResourceOutput:
		out.File = *fileSpec
		out.Resource = v2Resource
	default:
		return nil, fmt.Errorf("unexpected output type: %T", output)
	}

	return transformation, nil
}
