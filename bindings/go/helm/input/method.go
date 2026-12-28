package input

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"ocm.software/open-component-model/bindings/go/constructor"
	constructorruntime "ocm.software/open-component-model/bindings/go/constructor/runtime"
	helminternal "ocm.software/open-component-model/bindings/go/helm/internal"
	helmcreds "ocm.software/open-component-model/bindings/go/helm/spec/credentials"
	credsv1 "ocm.software/open-component-model/bindings/go/helm/spec/credentials/v1"
	helmidentity "ocm.software/open-component-model/bindings/go/helm/spec/identity"
	"ocm.software/open-component-model/bindings/go/helm/spec/input"
	"ocm.software/open-component-model/bindings/go/helm/spec/input/v1"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/oci/looseref"
	access "ocm.software/open-component-model/bindings/go/oci/spec/access"
	ocispec "ocm.software/open-component-model/bindings/go/oci/spec/access/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
)

var _ interface {
	constructor.ResourceInputMethod
} = (*InputMethod)(nil)

// InputMethod implements the ResourceInputMethod and SourceInputMethod interfaces for helm-based inputs.
// It provides functionality to process local filesystem directories, which have helm chart structure,
// as either resources or sources in the OCM constructor system.
//
// Since directories are accessed directly from the local filesystem, no credentials
// are required for any operations.
//
// The TempFolder field is used to specify a base temporary folder for processing helm charts.
// It is set by the user when creating an instance of InputMethod. If the field is empty,
// the system's default temporary directory will be used.
type InputMethod struct {
	TempFolder string
	HTTPConfig *httpv1alpha1.Config
	// WorkingDirectory is the base directory used to resolve a relative local chart path.
	// If empty, the path is resolved against the current working directory of the process.
	WorkingDirectory string
}

// LegacyHelmChartConsumerType is the type of the identity for remote helm repositories.
const LegacyHelmChartConsumerType = "HelmChartRepository"

func (i *InputMethod) GetInputMethodScheme() *runtime.Scheme {
	return input.Scheme
}

// GetResourceCredentialConsumerIdentity returns credentials consumer identity for remote helm repositories
// or [ErrLocalHelmInputDoesNotRequireCredentials] for local helm inputs.
func (i *InputMethod) GetResourceCredentialConsumerIdentity(ctx context.Context, resource *constructorruntime.Resource) (identity runtime.Identity, err error) {
	helm := v1.Helm{}
	if err := i.GetInputMethodScheme().Convert(resource.Input, &helm); err != nil {
		return nil, fmt.Errorf("error converting resource input spec: %w", err)
	}

	if helm.HelmRepository == "" {
		slog.DebugContext(ctx, "no credentials are needed for local helm charts")
		return nil, nil
	}

	// The input's helmRepository is the full chart reference (chart name included).
	return helminternal.CredentialConsumerIdentity(helm.HelmRepository, "")
}

// ProcessResource processes a helm-based resource input by converting the input specification
// to a v1.Helm format, reading from local filesystem or downloading from remote repository,
// and returning both the processed blob data and resource access information.
//
// For local charts (a path specified): Returns only ProcessedBlobData (local access)
// For remote charts (helmRepository specified): Returns both ProcessedResource (remote access) and ProcessedBlobData
func (i *InputMethod) ProcessResource(ctx context.Context, resource *constructorruntime.Resource, credentials runtime.Typed) (result *constructor.ResourceInputMethodResult, err error) {
	helm := v1.Helm{}
	if err := i.GetInputMethodScheme().Convert(resource.Input, &helm); err != nil {
		return nil, fmt.Errorf("error converting resource input spec: %w", err)
	}

	if i.TempFolder == "" {
		// we cannot delete the temp folder since it will hold the downloaded helm chart blobs
		// and we do not want to break existing fallback behavior for users who do not set the TempFolder field before
		temp, err := os.MkdirTemp("", "helm-input-*")
		if err != nil {
			return nil, fmt.Errorf("error creating temporary directory for helm input processing: %w", err)
		}
		i.TempFolder = temp
	}

	var credOpts []Option
	if credentials != nil {
		if strings.HasPrefix(helm.HelmRepository, "oci://") {
			ociCreds, err := credsv1.ConvertToOCICredentials(credentials)
			if err != nil {
				return nil, fmt.Errorf("error converting credentials: %w", err)
			}
			credOpts = append(credOpts, WithOCICredentials(ociCreds))
		} else {
			helmCreds, err := credsv1.ConvertToHelmHTTPCredentials(credentials)
			if err != nil {
				return nil, fmt.Errorf("error converting credentials: %w", err)
			}
			credOpts = append(credOpts, WithCredentials(helmCreds))
		}
	}
	if i.HTTPConfig != nil {
		credOpts = append(credOpts, WithHTTPConfig(i.HTTPConfig))
	}
	if i.WorkingDirectory != "" {
		credOpts = append(credOpts, WithWorkingDirectory(i.WorkingDirectory))
	}

	helmBlob, chart, err := GetV1HelmBlob(ctx, helm, i.TempFolder, credOpts...)
	if err != nil {
		return nil, fmt.Errorf("error getting helm blob based on resource input specification: %w", err)
	}

	result = &constructor.ResourceInputMethodResult{
		ProcessedBlobData: helmBlob,
	}

	if helm.Repository != "" {
		remoteResource, err := i.createRemoteResourceAccess(resource, helm, chart)
		if err != nil {
			return nil, fmt.Errorf("error creating remote resource access: %w", err)
		}

		res := constructorruntime.ConvertToDescriptorResource(remoteResource)
		result.ProcessedResource = res
	}

	return result, nil
}

// createRemoteResourceAccess creates a resource descriptor with remote access information
// for helm charts stored in remote repositories.
func (i *InputMethod) createRemoteResourceAccess(resource *constructorruntime.Resource, helm v1.Helm, chart *ReadOnlyChart) (*constructorruntime.Resource, error) {
	ref, err := looseref.ParseReference(helm.Repository)
	if err != nil {
		return nil, fmt.Errorf("failed to parse target access image reference %q: %w", helm.Repository, err)
	}

	if ref.Tag == "" {
		return nil, fmt.Errorf("tag is required for remote helm repository")
	}

	// If the given repository oci reference contains a tag, make sure it matches the version derived
	// from the fetched chart.
	if ref.Tag != chart.Version {
		return nil, fmt.Errorf("provided version %q does not match tag %q", ref.Tag, chart.Version)
	}

	ociAccess := &ocispec.OCIImage{
		ImageReference: ref.String(),
	}

	// set the default type for OCIImage
	if _, err := access.Scheme.DefaultType(ociAccess); err != nil {
		return nil, fmt.Errorf("error setting default type for OCIImage: %w", err)
	}

	resource.Access = ociAccess
	resource.Type = HelmRepositoryType

	return resource, nil
}

func (i *InputMethod) GetCredentialTypeScheme() *runtime.Scheme {
	return helmcreds.Scheme
}

// GetConsumerIdentityTypeScheme returns the consumer identity types this input method
// resolves credentials for (HelmChartRepository/v1 and its unversioned alias).
func (i *InputMethod) GetConsumerIdentityTypeScheme() *runtime.Scheme {
	return helmidentity.Scheme
}
