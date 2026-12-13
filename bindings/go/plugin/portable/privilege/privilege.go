// Package privilege implements the portable-plugin privilege model described in
// docs/adr/0036_plugin_sandboxing_and_portability.md (section "Privilege
// evaluation model").
//
// Privileges are typed. A privilege is either withoutResource (it has no
// resource, e.g. fs:temp) or withResource (it is scoped to a resource known
// only at call time, e.g. ocm:repository-read of a specific repository). A user
// grants
// privileges to a plugin; the host enforces them at two points:
//
//   - startup: a coarse, fail-fast check that the plugin holds a grant of every
//     required privilege KIND, with no resource context available yet; and
//   - call time: the authoritative check of a specific (kind, target) against
//     the grants.
//
// Grants are expressed only as the typed values in this package (the OCM-config
// representation compiles into these). The casbin policy that actually performs
// the checks is synthesized from these values by the Compiler in policy.go;
// casbin's syntax never appears in a grant.
package privilege

// Kind identifies a privilege. The string values double as the casbin "action"
// token during policy synthesis, but callers should treat them as opaque
// identifiers.
type Kind string

const (
	// FSTemp allows the plugin to use a host-provided temporary directory.
	// Has no resource (withoutResource).
	FSTemp Kind = "fs:temp"
	// FSReadInput allows reading the host-provided input path(s). Has no
	// resource (the host chooses and scopes the path; it is not
	// user-parameterized).
	FSReadInput Kind = "fs:read-input"
	// FSWriteOutput allows writing the host-provided output path(s). Has no
	// resource.
	FSWriteOutput Kind = "fs:write-output"
	// NetFetch allows host-brokered network fetches. Has a resource: scoped to
	// a host/URL pattern known at call time.
	NetFetch Kind = "net:fetch"
	// OCMRepositoryRead allows host-brokered reads of an OCM repository. Has a
	// resource: scoped to a repository known at call time.
	OCMRepositoryRead Kind = "ocm:repository-read"
	// OCMRepositoryWrite allows host-brokered writes to an OCM repository. Has
	// a resource.
	OCMRepositoryWrite Kind = "ocm:repository-write"
	// OCMResolveCredential allows the host to resolve and apply credentials for
	// an identity on the plugin's behalf. Has a resource: scoped to an identity.
	OCMResolveCredential Kind = "ocm:resolve-credential"
)

// hasResource records, per privilege kind, whether it is scoped to a
// resource. This is a fixed property of the kind, not something a grant
// chooses.
var hasResource = map[Kind]bool{
	FSTemp:               false,
	FSReadInput:          false,
	FSWriteOutput:        false,
	NetFetch:             true,
	OCMRepositoryRead:    true,
	OCMRepositoryWrite:   true,
	OCMResolveCredential: true,
}

// Known reports whether k is a privilege kind this package recognizes.
func Known(k Kind) bool {
	_, ok := hasResource[k]
	return ok
}

// HasResource reports whether k is scoped to a resource (decided at call
// time) rather than fully decidable at startup.
func HasResource(k Kind) bool {
	return hasResource[k]
}

// Wildcard is the target that matches any resource for a with-resource
// privilege.
// A broad grant (the default written by `--grant`) uses it; a narrowed grant
// names a specific resource instead.
const Wildcard = "*"

// Grant is one privilege granted to a plugin. For a Kind without a resource,
// Target is ignored. For a Kind with a resource, Target is either Wildcard
// (broad) or a specific resource identifier; an empty Target on a
// with-resource grant is normalized to Wildcard by the Compiler.
type Grant struct {
	// Kind is the privilege being granted.
	Kind Kind
	// Target scopes a with-resource grant. Ignored for kinds without a resource.
	Target string
}
