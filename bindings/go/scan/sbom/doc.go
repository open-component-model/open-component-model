// Package sbom is a reusable set of functions that a command or a service can use to
// discover SBOMs for a given resource.
//
// There are two strategies currently:
//
//  1. "ocm.software/artifact-references" label resolution to find SBOMs pointing
//     at the given resource.
//  2. For OCI Artifacts, we offer discovering and listing SBOMs attached and generated
//     via "docker buildx build --sbom=true". This covers artifacts still referenced in
//     their origin registry as well as ones a by-value transfer has copied into the
//     component version as a local blob.
package sbom
