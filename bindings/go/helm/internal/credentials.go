package internal

import (
	"fmt"
	"net/url"
	"path"
	"strings"

	helmaccess "ocm.software/open-component-model/bindings/go/helm/spec/access"
	"ocm.software/open-component-model/bindings/go/http/redact"
	"ocm.software/open-component-model/bindings/go/oci/looseref"
	ocicredentialsspecv1 "ocm.software/open-component-model/bindings/go/oci/spec/identity/v1"
	ocirepositoryv1 "ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/oci"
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
func CredentialConsumerIdentity(secretURL redact.SecretURL, chartName string) (runtime.Identity, error) {
	helmRepository := string(secretURL)
	if helmRepository == "" {
		return nil, fmt.Errorf("no helm repository specified")
	}

	u, err := runtime.ParseURLAndAllowNoScheme(helmRepository)
	if err != nil {
		return nil, fmt.Errorf("error parsing helm repository URL to identity: %w", redact.Error(err))
	}

	if u.Scheme == "oci" {
		return ociCredentialConsumerIdentity(u, chartName)
	}

	identity, err := runtime.ParseURLToIdentity(helmRepository)
	if err != nil {
		return nil, fmt.Errorf("error parsing helm repository URL to identity: %w", redact.Error(err))
	}
	identity.SetType(runtime.NewUnversionedType(helmaccess.LegacyHelmChartConsumerType))
	return identity, nil
}

// ociCredentialConsumerIdentity builds the identity of the chart's OCI
// repository the way the OCI resource repository does for an OCI image
// reference: parsed with looseref, registry as base URL, repository as sub path.
func ociCredentialConsumerIdentity(u *url.URL, chartName string) (runtime.Identity, error) {
	repository := &ocirepositoryv1.Repository{BaseUrl: u.Scheme + "://" + u.Host}
	// looseref reads a bare host as a repository name, so only a path is parsed.
	if repoPath := strings.Trim(path.Join(u.Path, chartName), "/"); repoPath != "" {
		ref, err := looseref.ParseReference(repository.BaseUrl + "/" + repoPath)
		if err != nil {
			return nil, fmt.Errorf("error parsing OCI chart reference %q: %w", repository.BaseUrl+"/"+repoPath, err)
		}
		repository.BaseUrl = ref.RegistryWithScheme()
		repository.SubPath = ref.Repository
	}
	return ocicredentialsspecv1.IdentityFromOCIRepository(repository)
}
