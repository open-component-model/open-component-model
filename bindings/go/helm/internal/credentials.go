package internal

import (
	"fmt"
	"path"
	"strings"

	helmaccess "ocm.software/open-component-model/bindings/go/helm/spec/access"
	"ocm.software/open-component-model/bindings/go/oci/looseref"
	ocicredentialsspecv1 "ocm.software/open-component-model/bindings/go/oci/spec/identity/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// CredentialConsumerIdentity resolves the credential consumer identity for a
// chart in the given helm repository. Returns an error if helmRepository is
// empty (e.g. for local charts).
//
// For HTTP/HTTPS repositories the identity type is HelmChartRepository and
// the identity describes the repository; chartName is ignored.
//
// For OCI-based repositories (oci:// scheme) the identity type is OCIRegistry
// and its path is the OCI repository of the chart: the repository path joined
// with chartName, without tag or digest, i.e. the repository the chart is
// pulled from (as in OCM v1). If chartName is empty, helmRepository is taken as
// the full chart reference (as in the helm input).
func CredentialConsumerIdentity(helmRepository, chartName string) (runtime.Identity, error) {
	if helmRepository == "" {
		return nil, fmt.Errorf("no helm repository specified")
	}

	identity, err := runtime.ParseURLToIdentity(helmRepository)
	if err != nil {
		return nil, fmt.Errorf("error parsing helm repository URL to identity: %w", err)
	}

	if identity[runtime.IdentityAttributeScheme] != "oci" {
		identity.SetType(runtime.NewUnversionedType(helmaccess.LegacyHelmChartConsumerType))
		return identity, nil
	}

	identity.SetType(ocicredentialsspecv1.Type)
	repo, err := ociRepository(helmRepository, chartName)
	if err != nil {
		return nil, err
	}
	if repo == "" {
		delete(identity, runtime.IdentityAttributePath)
	} else {
		identity[runtime.IdentityAttributePath] = repo
	}

	return identity, nil
}

// ociRepository returns the OCI repository of the chart, parsed with looseref
// like the chart reference that is pulled.
func ociRepository(helmRepository, chartName string) (string, error) {
	u, err := runtime.ParseURLAndAllowNoScheme(helmRepository)
	if err != nil {
		return "", fmt.Errorf("error parsing helm repository URL: %w", err)
	}
	repoPath := strings.Trim(path.Join(u.Path, chartName), "/")
	if repoPath == "" {
		// looseref reads a bare host as a repository name.
		return "", nil
	}
	ref, err := looseref.ParseReference(u.Host + "/" + repoPath)
	if err != nil {
		return "", fmt.Errorf("error parsing OCI chart reference: %w", err)
	}
	return ref.Repository, nil
}
