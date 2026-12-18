// Package docker lists OCM component names stored in remote OCI registries
// that implement the Docker Registry HTTP API V2 (Distribution) catalog
// endpoint (GET /v2/_catalog). The catalog endpoint is not part of the OCI
// Distribution Specification, which is why the package is named after the
// Docker registry API.
//
// OCM maps a component name to an OCI repository as
// <subPath>/component-descriptors/<component-name>. This package enumerates
// the repositories of a registry through ORAS remote.Registry.Repositories and
// maps them back to component names. It keeps the repositories that start with
// the <subPath>/component-descriptors/ prefix (component-descriptors/ when
// subPath is empty), strips that prefix, and returns the remainder as the
// component name.
//
// The package has three parts:
//
//   - RepositoryCatalog is the backend contract. It yields raw repository
//     names, paginated, with the same callback shape as the component lister.
//   - ComponentLister wraps a RepositoryCatalog and implements
//     repository.ComponentLister. It does the component-name mapping.
//   - DistributionCatalog is the RepositoryCatalog implementation this
//     package provides. It lists repositories through the Distribution
//     /v2/_catalog endpoint via ORAS. NewDistributionCatalog builds it from
//     CatalogOptions.
package docker
