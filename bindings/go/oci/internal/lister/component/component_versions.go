package component

import (
	"context"
	"errors"
	"fmt"
	"strings"

	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/oras-project/oras-go/v3/registry"

	"ocm.software/open-component-model/bindings/go/oci/internal/lister"
	"ocm.software/open-component-model/bindings/go/oci/internal/validate"
	"ocm.software/open-component-model/bindings/go/oci/spec/annotations"
	"ocm.software/open-component-model/bindings/go/oci/spec/repository/path"
)

// ReferrerAnnotationVersionResolver creates a version resolver that extracts component versions
// from OCI referrer annotations. It validates that the component name matches the expected
// component and returns the version from the annotation.
//
// The annotation format is expected to be: "annotations.DefaultComponentDescriptorPath/<component>:<version>".
// The input format can be either annotations.DefaultComponentDescriptorPath/<component> or simply <component>.
// Returns lister.ErrSkip if the annotation is not present or not in the correct format.
func ReferrerAnnotationVersionResolver(component string) lister.ReferrerVersionResolver {
	referrerResolver := func(ctx context.Context, descriptor ociImageSpecV1.Descriptor) (string, error) {
		if descriptor.Annotations == nil {
			return "", lister.ErrSkip
		}
		annotation, ok := descriptor.Annotations[annotations.OCMComponentVersion]
		if !ok {
			return "", lister.ErrSkip
		}

		candidate, version, err := annotations.ParseComponentVersionAnnotation(annotation)
		if err != nil {
			return "", fmt.Errorf("failed to parse component version annotation: %w", err)
		}

		if redundantPrefix := path.DefaultComponentDescriptorPath + "/"; strings.HasPrefix(component, redundantPrefix) {
			component = strings.TrimPrefix(component, redundantPrefix)
		}

		if candidate != component {
			return "", fmt.Errorf("component %q from annotation does not match %q: %w", candidate, component, lister.ErrSkip)
		}

		return version, nil
	}
	return referrerResolver
}

// ReferenceTagVersionResolver creates a version resolver that validates OCI tags
// by checking if they reference valid component descriptors. It supports both
// legacy and current OCI manifest formats.
//
// The resolver will:
//   - Fetch the manifest or index the tag points to
//   - Validate the descriptor's media type and the OCM component version annotation
//   - Return the version if valid, or an error if invalid
//
// When the store can fetch by reference (registry.ReferenceFetcher, as a remote
// repository can), the descriptor and the content come from a single GET by tag.
// Otherwise the tag is resolved first and the content fetched in a second call.
// Tags are mutable, so a resolve by tag always reaches the registry; the single
// GET therefore halves the requests per tag.
func ReferenceTagVersionResolver(component string, store interface {
	content.Resolver
	content.Fetcher
},
) lister.TagVersionResolver {
	tagResolver := func(ctx context.Context, tag string) (string, error) {
		version, err := resolveTagVersion(ctx, store, component, tag)
		if err != nil {
			if errors.Is(err, validate.ErrInvalidComponentVersion) {
				return "", errors.Join(err, lister.ErrSkip)
			}
			return "", err
		}
		return version, nil
	}
	return tagResolver
}

func resolveTagVersion(ctx context.Context, store interface {
	content.Resolver
	content.Fetcher
}, component, tag string,
) (string, error) {
	if fetcher, ok := store.(registry.ReferenceFetcher); ok {
		desc, data, err := fetcher.FetchReference(ctx, tag)
		if err != nil {
			return "", fmt.Errorf("failed to fetch tag %q: %w", tag, err)
		}
		return validate.ComponentVersionContent(desc, data, component, tag)
	}

	// The descriptor from Resolve does not carry the manifest annotations, so
	// the validation fetches the content in a second call.
	desc, err := store.Resolve(ctx, tag)
	if err != nil {
		return "", fmt.Errorf("failed to resolve tag %q: %w", tag, err)
	}
	return validate.ComponentVersionDescriptor(ctx, store, desc, component, tag)
}
