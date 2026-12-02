package validate

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strings"

	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/content"

	"ocm.software/open-component-model/bindings/go/oci/spec/annotations"
	componentConfig "ocm.software/open-component-model/bindings/go/oci/spec/config/component"
	"ocm.software/open-component-model/bindings/go/oci/spec/repository/path"
)

// ErrInvalidComponentVersion indicates that an OCI descriptor does not represent
// a valid OCM component version (wrong media type, missing annotation, or
// component name mismatch).
var ErrInvalidComponentVersion = errors.New("not an OCM component version")

// ComponentVersionDescriptor validates whether a pre-resolved OCI descriptor
// references a valid OCM component version for the given component. It fetches the
// manifest or index content and checks for the OCM component version annotation.
//
// This function supports both legacy (pre-2024) and current OCM manifest formats.
// For legacy manifests without annotations, it falls back to checking the config media type.
//
// The ref parameter is used for error messages and should identify the descriptor being validated.
//
// Returns the validated version string, or an error wrapping [ErrInvalidComponentVersion]
// if the descriptor does not represent a valid OCM component version.
func ComponentVersionDescriptor(
	ctx context.Context,
	fetcher content.Fetcher,
	desc ociImageSpecV1.Descriptor,
	component,
	ref string,
) (string, error) {
	if err := checkMediaType(desc, ref); err != nil {
		return "", err
	}
	data, err := fetcher.Fetch(ctx, desc)
	if err != nil {
		return "", fmt.Errorf("failed to fetch descriptor for reference %q: %w", ref, err)
	}
	return ComponentVersionContent(desc, data, component, ref)
}

// ComponentVersionContent works like [ComponentVersionDescriptor], but for a
// manifest or index whose content the caller already fetched, for example with
// a single GET by tag. It always closes data.
func ComponentVersionContent(
	desc ociImageSpecV1.Descriptor,
	data io.ReadCloser,
	component,
	ref string,
) (_ string, err error) {
	defer func() {
		if cerr := data.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("failed to close descriptor reader for reference %q: %w", ref, cerr)
		}
	}()
	if err := checkMediaType(desc, ref); err != nil {
		return "", err
	}

	var (
		manifestAnnotations    map[string]string
		oldOCMComponentVersion bool
	)
	switch desc.MediaType {
	case ociImageSpecV1.MediaTypeImageManifest:
		var manifest ociImageSpecV1.Manifest
		if err := json.UnmarshalRead(data, &manifest); err != nil {
			return "", fmt.Errorf("failed to decode manifest for reference %q: %w", ref, err)
		}
		manifestAnnotations = manifest.Annotations
		// Checks for old component versions pre-2024 which didn't have an annotation.
		// In that case, we check if the manifest has a config of type ocm config and if yes, we can just return
		// the tag as valid. We only do this for manifest layers and not index layers because pre-2024 component versions
		// didn't have indexes. The legacy cnudie config media types identify component versions published by
		// pre-OCM Gardener tooling, which also carry no annotation (see issue #2889).
		oldOCMComponentVersion = manifest.Config.MediaType == componentConfig.MediaType ||
			manifest.Config.MediaType == componentConfig.LegacyMediaType ||
			manifest.Config.MediaType == componentConfig.Legacy2MediaType
	case ociImageSpecV1.MediaTypeImageIndex:
		var index ociImageSpecV1.Index
		if err := json.UnmarshalRead(data, &index); err != nil {
			return "", fmt.Errorf("failed to decode index for reference %q: %w", ref, err)
		}
		manifestAnnotations = index.Annotations
	}

	annotation, ok := manifestAnnotations[annotations.OCMComponentVersion]
	if !ok {
		if oldOCMComponentVersion {
			return ref, nil
		}

		return "", fmt.Errorf("failed to find %q annotation for tag %q: %w", annotations.OCMComponentVersion, ref, ErrInvalidComponentVersion)
	}

	candidate, version, err := annotations.ParseComponentVersionAnnotation(annotation)
	if err != nil {
		return "", fmt.Errorf("failed to parse component version annotation: %w", err)
	}

	if strings.HasPrefix(component, path.DefaultComponentDescriptorPath+"/") {
		component = strings.TrimPrefix(component, path.DefaultComponentDescriptorPath+"/")
	}

	if candidate != component {
		return "", fmt.Errorf("component %q from annotation does not match %q: %w", candidate, component, ErrInvalidComponentVersion)
	}

	return version, nil
}

// checkMediaType rejects a descriptor that is neither an OCI manifest nor an
// OCI index, so callers do not fetch content they cannot validate.
func checkMediaType(desc ociImageSpecV1.Descriptor, ref string) error {
	switch desc.MediaType {
	case ociImageSpecV1.MediaTypeImageManifest, ociImageSpecV1.MediaTypeImageIndex:
		return nil
	default:
		return fmt.Errorf("unsupported media type %q for reference %q: %w", desc.MediaType, ref, ErrInvalidComponentVersion)
	}
}
