package ocmaccess

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	v2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	gitaccess "ocm.software/open-component-model/bindings/go/git/spec/access"
	gitv1 "ocm.software/open-component-model/bindings/go/git/spec/access/v1"
	githubaccess "ocm.software/open-component-model/bindings/go/github/spec/access"
	githubv1 "ocm.software/open-component-model/bindings/go/github/spec/access/v1"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/oci/looseref"
	ociaccess "ocm.software/open-component-model/bindings/go/oci/spec/access"
	ociaccessv1 "ocm.software/open-component-model/bindings/go/oci/spec/access/v1"
	ocirepository "ocm.software/open-component-model/bindings/go/oci/spec/repository"
	ociv1 "ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/oci"
	"ocm.software/open-component-model/bindings/go/repository/component/resolvers"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	s3access "ocm.software/open-component-model/bindings/go/s3/spec/access"
	s3v1 "ocm.software/open-component-model/bindings/go/s3/spec/access/v1"
	s3v2 "ocm.software/open-component-model/bindings/go/s3/spec/access/v2"
	wgetaccess "ocm.software/open-component-model/bindings/go/wget/spec/access"
	wgetv1 "ocm.software/open-component-model/bindings/go/wget/spec/access/v1"
)

// ErrNoLocation is matched by the error for a specification that names no place the
// repositories of a tenant could be compared with: an archive on the file system, a
// reference without registry, an access type this package does not know how to read.
// Only a tenant that is not restricted may read what has no location.
var ErrNoLocation = errors.New("no location")

// ErrNotAllowed is matched by the error of everything a [Client] refuses to read for
// the tenant it reads for (see [Client.For]): a repository or the access of a resource
// outside the repositories the configuration of the service allows the tenant. Its text
// is the reason the service shows for what was not scanned because of it.
var ErrNotAllowed = errors.New("location not allowed for the tenant")

// locatable are the schemes of the specifications LocationOf can read: the repository
// types of the service and the access types whose content a plugin of the service reads
// from somewhere else than the repository of the component version.
var locatable = []*ocmruntime.Scheme{
	ocirepository.Scheme, ociaccess.Scheme, wgetaccess.Scheme, gitaccess.Scheme, githubaccess.Scheme, s3access.Scheme,
}

// localBlobs classifies the accesses whose content is stored with the component version.
var localBlobs = ocmruntime.NewScheme()

func init() {
	v2.MustAddToScheme(localBlobs)
}

// LocationOf returns the place a specification points to, as the repositories a tenant
// is allowed are matched against it (odg.config.ocm.software, tenants). It is the one
// conversion of the service from a repository specification or the access of a resource
// to a location:
//
//   - an OCI repository: the host and port of its base URL, and its path with the sub
//     path;
//   - an OCI image or an OCI image layer: the registry and the repository of its
//     reference, without tag and digest;
//   - a wget, git or GitHub access: the host and the path of its URL;
//   - an S3 access with an endpoint: the host of the endpoint, the bucket and the key.
//
// Everything else has no location, and the error matches ErrNoLocation: an archive
// (CommonTransportFormat), a reference without registry, an S3 object without endpoint
// (which host it is read from is decided by the AWS configuration of the process), a
// URL the configuration package refuses to make a location of (a user, an encoded
// slash, ".." in the path), and every type that is not listed here. An access that is
// stored with its component version (a local blob, a relative OCI reference) has no
// location of its own either: where it is read from depends on the repository of the
// component version, which [Client.ResourceLocation] knows.
func LocationOf(specification ocmruntime.Typed) (odgv1alpha1.Location, error) {
	if specification == nil || specification.GetType().IsEmpty() {
		return odgv1alpha1.Location{}, fmt.Errorf("%w: the specification has no type", ErrNoLocation)
	}
	typed, err := concrete(specification)
	if err != nil {
		return odgv1alpha1.Location{}, err
	}
	switch spec := typed.(type) {
	case *ociv1.Repository:
		return registryLocation(spec.BaseUrl, spec.SubPath)
	case *ociaccessv1.OCIImage:
		return referenceLocation(spec.ImageReference)
	case *ociaccessv1.OCIImageLayer:
		return referenceLocation(spec.Reference)
	case *wgetv1.Wget:
		return urlLocation(spec.URL)
	case *gitv1.Git:
		return urlLocation(spec.Repository)
	case *githubv1.GitHub:
		return urlLocation(spec.RepoURL)
	case *s3v1.S3, *s3v2.S3:
		object, err := s3access.ConvertToV2(spec)
		if err != nil {
			return odgv1alpha1.Location{}, fmt.Errorf("%w: %w", ErrNoLocation, err)
		}
		if object.Endpoint == "" {
			return odgv1alpha1.Location{}, fmt.Errorf("%w: an S3 object without endpoint is read from where the AWS configuration says", ErrNoLocation)
		}
		return urlLocation(strings.TrimRight(object.Endpoint, "/") + "/" + object.BucketName + "/" + object.ObjectKey)
	default:
		return odgv1alpha1.Location{}, fmt.Errorf("%w: a specification of type %s names no host", ErrNoLocation, specification.GetType())
	}
}

// concrete returns the specification as the object of its type.
func concrete(specification ocmruntime.Typed) (ocmruntime.Typed, error) {
	for _, scheme := range locatable {
		if !scheme.IsRegistered(specification.GetType()) {
			continue
		}
		typed, err := scheme.NewObject(specification.GetType())
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrNoLocation, err)
		}
		if err := scheme.Convert(specification, typed); err != nil {
			return nil, fmt.Errorf("%w: invalid specification of type %s: %w", ErrNoLocation, specification.GetType(), err)
		}
		return typed, nil
	}
	return nil, fmt.Errorf("%w: it is not known where a specification of type %s points to", ErrNoLocation, specification.GetType())
}

// RepositoryLocation returns the location of the repository with the given
// specification, the JSON document a scan policy carries (see LocationOf). The error
// matches ErrNoRepository without a specification and ErrNoLocation for a repository
// that has no location.
func RepositoryLocation(repositorySpecification []byte) (odgv1alpha1.Location, error) {
	raw, _, err := parse(repositorySpecification)
	if errors.Is(err, ErrNoRepository) {
		return odgv1alpha1.Location{}, err
	}
	if err != nil {
		return odgv1alpha1.Location{}, fmt.Errorf("%w: %w", ErrNoLocation, err)
	}
	return LocationOf(raw)
}

// registryLocation is the location of an OCI registry below a path. Nothing of the path
// is cleaned: what a registry makes of ".." is not known here, and the configuration
// package refuses it.
func registryLocation(baseURL, subPath string) (odgv1alpha1.Location, error) {
	joined := strings.TrimRight(baseURL, "/")
	if subPath = strings.Trim(subPath, "/"); subPath != "" {
		joined += "/" + subPath
	}
	parsed, err := ocmruntime.ParseURLAndAllowNoScheme(joined)
	if err != nil {
		return odgv1alpha1.Location{}, fmt.Errorf("%w: invalid base URL: %w", ErrNoLocation, err)
	}
	return located(odgv1alpha1.LocationOfURL(parsed))
}

// referenceLocation is the location of an OCI reference: its registry and repository.
// The reference is read as the OCI plugin of the service reads it, which is what
// decides where a download goes; a reference without registry has no location.
func referenceLocation(reference string) (odgv1alpha1.Location, error) {
	ref, err := looseref.ParseReference(reference)
	if err != nil {
		return odgv1alpha1.Location{}, fmt.Errorf("%w: invalid reference %q: %w", ErrNoLocation, reference, err)
	}
	if ref.Registry == "" {
		return odgv1alpha1.Location{}, fmt.Errorf("%w: reference %q names no registry", ErrNoLocation, reference)
	}
	scheme := ref.Scheme
	if scheme != "http" {
		// "oci" and no scheme are read with TLS: the default port is that of https.
		scheme = "https"
	}
	return located(odgv1alpha1.LocationOfURL(&url.URL{Scheme: scheme, Host: ref.Registry, Path: "/" + ref.Repository}))
}

// urlLocation is the location of a URL; one without scheme is read with https.
func urlLocation(raw string) (odgv1alpha1.Location, error) {
	parsed, err := ocmruntime.ParseURLAndAllowNoScheme(raw)
	if err != nil {
		return odgv1alpha1.Location{}, fmt.Errorf("%w: invalid URL: %w", ErrNoLocation, err)
	}
	return located(odgv1alpha1.LocationOfURL(parsed))
}

// located makes every error of the configuration package one that matches ErrNoLocation.
func located(location odgv1alpha1.Location, err error) (odgv1alpha1.Location, error) {
	if err != nil {
		return odgv1alpha1.Location{}, fmt.Errorf("%w: %w", ErrNoLocation, err)
	}
	return location, nil
}

// componentLocation returns the location of the repository a component version is read
// from: the one a resolver of the configuration names for the component, or else the
// repository of the call.
func componentLocation(ctx context.Context, resolver resolvers.ComponentVersionRepositoryResolver, component, version string) (odgv1alpha1.Location, ocmruntime.Typed, error) {
	specification, err := resolver.GetRepositorySpecificationForComponent(ctx, component, version)
	if err != nil {
		return odgv1alpha1.Location{}, nil, fmt.Errorf("repository of component %s: %w", component, err)
	}
	location, err := LocationOf(specification)
	return location, specification, err
}

// resourceLocation returns where the content of a resource of a component version is
// read from: for an access that is stored with the component version, the repository of
// the component version (a relative OCI reference: the repository it names in the
// registry of that repository); for every other access, what the access names.
func resourceLocation(ctx context.Context, resolver resolvers.ComponentVersionRepositoryResolver, desc *descriptor.Descriptor, res *descriptor.Resource) (odgv1alpha1.Location, error) {
	if res == nil || res.Access == nil || res.Access.GetType().IsEmpty() {
		return odgv1alpha1.Location{}, fmt.Errorf("%w: the resource has no access", ErrNoLocation)
	}
	local, relative := localBlobs.IsRegistered(res.Access.GetType()), ociaccess.IsRelativeOCIReference(res.Access)
	if !local && !relative {
		return LocationOf(res.Access)
	}
	location, specification, err := componentLocation(ctx, resolver, desc.Component.Name, desc.Component.Version)
	if err != nil || local {
		return location, err
	}

	// A relative reference is resolved against the root of the registry of the
	// repository, never against its sub path.
	var reference ociaccessv1.RelativeOCIReference
	if err := ociaccess.Scheme.Convert(res.Access, &reference); err != nil {
		return odgv1alpha1.Location{}, fmt.Errorf("%w: invalid relative reference: %w", ErrNoLocation, err)
	}
	if err := reference.Validate(); err != nil {
		return odgv1alpha1.Location{}, fmt.Errorf("%w: %w", ErrNoLocation, err)
	}
	typed, err := concrete(specification)
	if err != nil {
		return odgv1alpha1.Location{}, err
	}
	registry, ok := typed.(*ociv1.Repository)
	if !ok {
		return odgv1alpha1.Location{}, fmt.Errorf("%w: a relative reference in a repository of type %s", ErrNoLocation, specification.GetType())
	}
	base, err := ocmruntime.ParseURLAndAllowNoScheme(registry.BaseUrl)
	if err != nil {
		return odgv1alpha1.Location{}, fmt.Errorf("%w: invalid base URL: %w", ErrNoLocation, err)
	}
	root := base.Host + "/" + reference.Reference
	if base.Scheme != "" {
		root = base.Scheme + "://" + root
	}
	return referenceLocation(root)
}
