package service

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"

	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
	ocirepository "ocm.software/open-component-model/bindings/go/oci/spec/repository"
	"ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/ctf"
	"ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/oci"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

// repositoryScheme knows the repository types a scan policy may spell: the ones the
// service reads, under every name they have, the legacy ones (OCIRegistry) included.
var repositoryScheme = func() *ocmruntime.Scheme {
	scheme := ocmruntime.NewScheme()
	ocirepository.MustAddToScheme(scheme)
	ocirepository.MustAddLegacyToScheme(scheme)
	return scheme
}()

// repository is what the service reads off the repository specification of a scan
// policy without contacting the repository.
type repository struct {
	// specification is the specification in its normal form: the members of its type,
	// spelled with the canonical name of the type. A repository that clients spell
	// with different names of one type is stored as one document.
	specification jsontext.Value
	// registry says that the repository is an OCI registry; false for an archive on the
	// file system of the service.
	registry bool
	// location is where a registry is, as the registry allow-list of the tenants
	// compares it; the zero location for an archive and for a registry whose address
	// is no location (locationErr then says why).
	location    odgv1alpha1.Location
	locationErr error
}

// readRepository reads the repository specification of a scan policy. It is the one
// place that knows the repository types of the service: it refuses a specification of
// another type or without the form of its type, rewrites the type to its canonical name
// (the service resolves components with the current names only) and says where the
// repository is.
func readRepository(specification jsontext.Value) (repository, error) {
	var typed struct {
		Type ocmruntime.Type `json:"type"`
	}
	if err := json.Unmarshal(specification, &typed); err != nil {
		return repository{}, fmt.Errorf("it is no repository specification: %w", err)
	}
	if typed.Type.IsEmpty() {
		return repository{}, fmt.Errorf("it has no type")
	}
	if !repositoryScheme.IsRegistered(typed.Type) {
		return repository{}, fmt.Errorf("type %q is not a repository type the service reads", typed.Type)
	}
	object, err := repositoryScheme.NewObject(typed.Type)
	if err != nil {
		return repository{}, fmt.Errorf("type %q: %w", typed.Type, err)
	}
	if err := repositoryScheme.Decode(bytes.NewReader(specification), object); err != nil {
		return repository{}, fmt.Errorf("it has not the form of type %q: %w", typed.Type, err)
	}

	var read repository
	switch typed := object.(type) {
	case *oci.Repository:
		typed.SetType(ocmruntime.NewVersionedType(oci.Type, oci.Version))
		if strings.TrimSpace(typed.BaseUrl) == "" {
			return repository{}, fmt.Errorf("baseUrl is required")
		}
		if _, err := ocmruntime.ParseURLAndAllowNoScheme(typed.BaseUrl); err != nil {
			return repository{}, fmt.Errorf("invalid baseUrl: %w", err)
		}
		read.registry = true
		read.location, read.locationErr = registryLocation(typed)
	case *ctf.Repository:
		typed.SetType(ocmruntime.NewVersionedType(ctf.Type, ctf.Version))
	default:
		return repository{}, fmt.Errorf("type %q is not a repository type the service reads", typed.GetType())
	}
	if read.specification, err = json.Marshal(object, ocmruntime.JSONOptions); err != nil {
		return repository{}, fmt.Errorf("type %q: %w", typed.Type, err)
	}
	return read, nil
}

// registryLocation converts the address of an OCI registry into the location the
// allow-list compares: the host, the port when it is not the default one, and the
// sub-path. It is the one conversion of a repository specification into a location.
func registryLocation(registry *oci.Repository) (odgv1alpha1.Location, error) {
	subPath := strings.Trim(registry.SubPath, "/")
	parsed, err := ocmruntime.ParseURLAndAllowNoScheme(registry.BaseUrl)
	if err != nil {
		return odgv1alpha1.Location{}, err
	}
	if parsed.Scheme != "" {
		if subPath != "" {
			parsed = parsed.JoinPath(subPath)
		}
		return odgv1alpha1.LocationOfURL(parsed)
	}
	address := strings.TrimRight(registry.BaseUrl, "/")
	if subPath != "" {
		address += "/" + subPath
	}
	return odgv1alpha1.ParseLocation(address)
}

// permitted checks the repository of a scan policy against the registry allow-list of
// the tenant of the policy. A tenant no entry restricts may use every repository; a
// restricted one only registries at a location its entries allow, and no archive. A
// refusal is ErrRepositoryNotAllowed, whoever asks.
func (c *core) permitted(tenant string, read repository) error {
	switch {
	case !read.registry:
		if c.access.Restricted(tenant) {
			return notAllowedf("tenant %q may read registries of its allow-list only: an archive repository cannot be used", tenant)
		}
	case read.locationErr != nil:
		if c.access.Restricted(tenant) {
			return notAllowedf("tenant %q may not read the repository: its address is no location the allow-list of the tenant "+
				"can be compared with (%v)", tenant, read.locationErr)
		}
	case !c.access.Allows(tenant, read.location):
		return notAllowedf("tenant %q may not read repository %s: the location is not in the allow-list of the tenant", tenant, read.location)
	}
	return nil
}
