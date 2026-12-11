package internal

import (
	"fmt"
	"path"
	"strings"

	helmaccess "ocm.software/open-component-model/bindings/go/helm/spec/access"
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
// with chartName, without tag or digest. This matches the identity of the
// same artifact accessed as an OCI image. If chartName is empty, helmRepository
// is taken as the full chart reference (as in the helm input).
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
	if repo := ociRepositoryPath(identity[runtime.IdentityAttributePath], chartName); repo != "" {
		identity[runtime.IdentityAttributePath] = repo
	} else {
		delete(identity, runtime.IdentityAttributePath)
	}

	return identity, nil
}

// ociRepositoryPath joins repoPath and chartName and strips a trailing tag or
// digest. OCI repository names cannot contain ':' or '@', so both only occur
// as reference separators.
func ociRepositoryPath(repoPath, chartName string) string {
	repo := strings.Trim(path.Join(repoPath, chartName), "/")
	repo, _, _ = strings.Cut(repo, "@")
	repo, _, _ = strings.Cut(repo, ":")
	return repo
}
