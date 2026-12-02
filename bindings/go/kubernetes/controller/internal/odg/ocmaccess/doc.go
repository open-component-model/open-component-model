// Package ocmaccess is how the Open Delivery Gear service reads OCM repositories: the
// versions of a component, component descriptors, the transitive closure of a component
// version, and the content and SBOMs of resources as a [scan.Source].
//
// A [Client] is built once per process from the OCM configuration, the plugin manager
// and the one credential graph of the process. Every call names the repository it is
// about by its specification, the JSON document a scan policy carries and the store
// keeps with a resource ({"type": "OCIRepository/v1", "baseUrl": "ghcr.io/acme"}). The
// repository types are the ones of the plugin manager, as for the controller.
//
// # Which repository a component is read from
//
// The repository of a call is the catch-all, not the only repository: a component that
// a resolver of resolvers.config.ocm.software names is read from the repository of that
// resolver, every other one from the repository of the call. This holds for every
// method alike, so a component version that was found through a repository
// specification is found again through the same one, also when it is a transitive
// reference that lives somewhere else. A resolver that names the component of a policy
// therefore wins over the repository the policy names.
//
// # Credentials
//
// Repositories and resources are accessed with the credentials the credential graph has
// for them, and anonymously when it has none.
//
// # Tenants
//
// The configuration of the service can restrict tenants to repositories
// (odg.config.ocm.software, tenants). [Client.For] returns the client as one tenant may
// use it: before a request is sent, and before something is handed out from a cache,
// it asks whether the tenant may read the place, and refuses with [ErrNotAllowed]. The
// place of a repository or of the access of a resource is its location (Location of
// the configuration package),
// and [LocationOf] is the one conversion to it: the registry and repository of an OCI
// reference, the host and path of a URL, and for content that is stored with a
// component version the repository that component version is read from
// ([Client.ResourceLocation]). What has no location, an archive or an access type that
// names no host, is read by tenants without restriction only.
//
// # Caches
//
// Resolvers are kept for 30 minutes (100 repositories) and descriptors for 10 minutes
// (1 000 component versions); a descriptor that changed in the repository is seen after
// that time. Cached descriptors are shared by all callers and must not be modified.
package ocmaccess
