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

// Type identifies a privilege. The string values double as the casbin "action"
// token during policy synthesis, but callers should treat them as opaque
// identifiers.
type Type string

const (
	// FSTemp allows the plugin to use a host-provided temporary directory.
	// Has no resource (withoutResource).
	FSTemp Type = "fs:temp"
	// OutboundConnection allows the plugin to open a host-brokered outbound
	// connection. Its resource is an IDENTITY describing the connection:
	// {type: OutboundConnection, hostname, port, transportEncryption}. The host
	// builds this identity from the path the guest opens under the networking
	// filesystem (/net/tcp/<host:port> -> transportEncryption=none,
	// /net/tls/<host:port> -> transportEncryption=tls). The grant is matched by
	// SUBSET: a grant identity is satisfied when it is a subset of the connection
	// identity, so a type-only grant ({type: OutboundConnection}) permits any
	// connection and adding attributes (hostname/port/transportEncryption)
	// narrows it.
	OutboundConnection Type = "OutboundConnection"
	// OCMSeeContent allows a plugin to SEE (be fed) content that originated from
	// a particular source repository, even though the plugin never fetches it
	// itself (the host does all I/O). It is the inbound, confidentiality dual of
	// OutboundConnection: it gates whose data may flow into the plugin's view.
	// Its resource is a source-repository IDENTITY, matched with the default
	// runtime.Identity.Match chain (path glob + URL defaulting + equality).
	OCMSeeContent Type = "ocm:see-content"
	// OCMRepositoryRead allows host-brokered reads of an OCM repository. Its
	// resource is a repository IDENTITY, matched with the default chain.
	OCMRepositoryRead Type = "ocm:repository-read"
	// OCMRepositoryWrite allows host-brokered writes to an OCM repository. Its
	// resource is a repository IDENTITY, matched with the default chain.
	OCMRepositoryWrite Type = "ocm:repository-write"
	// OCMUseCredential allows a plugin to be HANDED a credential the host
	// resolved, for the residual cases where the host cannot perform the
	// credentialed operation on the plugin's behalf (a custom access/repository
	// type the core cannot interpret, a remote signer, or a credential-provider
	// plugin). It does NOT let the guest initiate resolution of an arbitrary
	// identity: the host resolves the identity the plugin declared (exactly as
	// for native plugins) and this privilege gates whether the resolved secret
	// may cross into the guest. Its resource is a credential IDENTITY, matched
	// with the default runtime.Identity.Match chain (non-path attributes by
	// equality, the path attribute by glob). This privilege gates the
	// memory-only /credentials filesystem.
	OCMUseCredential Type = "ocm:use-credential"
)

// hasResource records, per privilege kind, whether it is scoped to a
// resource. This is a fixed property of the kind, not something a grant
// chooses.
var hasResource = map[Type]bool{
	FSTemp:             false,
	OutboundConnection: true,
	OCMSeeContent:      true,
	OCMRepositoryRead:  true,
	OCMRepositoryWrite: true,
	OCMUseCredential:   true,
}

// Known reports whether k is a privilege kind this package recognizes.
func Known(t Type) bool {
	_, ok := hasResource[t]
	return ok
}

// HasResource reports whether k is scoped to a resource (decided at call
// time) rather than fully decidable at startup.
func HasResource(t Type) bool {
	return hasResource[t]
}

// Identity attribute keys specific to the portable privilege model. The common
// keys (type, hostname, port, scheme, path) are runtime.IdentityAttribute*
// constants; transportEncryption is plugin-specific and lives here rather than
// widening the runtime vocabulary.
const (
	// AttributeTransportEncryption is the OutboundConnection identity attribute
	// recording whether the host-brokered connection is plain TCP or TLS.
	AttributeTransportEncryption = "transportEncryption"
	// TransportEncryptionNone marks a plain-TCP (/net/tcp) connection.
	TransportEncryptionNone = "none"
	// TransportEncryptionTLS marks a host-terminated TLS (/net/tls) connection.
	TransportEncryptionTLS = "tls"
)

// usesSubsetMatch records which with-resource kinds are matched by SUBSET
// (runtime.IdentitySubset via Identity.Match) rather than by the default
// Identity.Match chain. Only OutboundConnection uses subset matching: a grant
// identity is satisfied when it is a subset of the connection identity, so a
// type-only grant permits any connection. Every other with-resource kind
// (ocm:see-content, ocm:repository-read/-write, ocm:use-credential) uses the
// default chain (path glob + URL defaulting + equality).
var usesSubsetMatch = map[Type]bool{
	OutboundConnection: true,
}

// UsesSubsetMatch reports whether k's target is matched by IdentitySubset rather
// than by the default Identity.Match chain. See usesSubsetMatch.
func UsesSubsetMatch(t Type) bool {
	return usesSubsetMatch[t]
}

// Wildcard is the target that matches any resource for a with-resource
// privilege.
// A broad grant (the default written by `--grant`) uses it; a narrowed grant
// names a specific resource instead.
const Wildcard = "*"

// Grant is one privilege granted to a plugin. For a Type without a resource,
// Target is ignored. For a Type with a resource, Target is either Wildcard
// ("*", broad) or a specific resource identifier; an empty ("") Target on a
// with-resource grant is normalized to Wildcard by the Compiler. A specific
// (non-wildcard) Target is an identity string in runtime.Identity.String()
// format ("key=value,key2=value2", keys sorted, round-trips through
// runtime.ParseIdentity) -- the repository, credential, or connection identity
// scoping the grant, per Type.
type Grant struct {
	// Type is the privilege being granted.
	Type Type
	// Target scopes a with-resource grant: Wildcard ("*"), "" (normalized to
	// Wildcard), or an identity string (runtime.Identity.String() format).
	// Ignored for types without a resource.
	Target string
}

// GrantsForTargets expands a single logical grant that names multiple targets
// (for example an ocm:see-content grant listing several repository URIs) into
// one Grant per target. This supports the config model where a user provides a
// single privilege spec with an array of (optionally globbed) URIs; because the
// policy is allow-only and additive, the resulting grants are a union. Passing
// no targets yields a single broad (Wildcard) grant.
func GrantsForTargets(typ Type, targets ...string) []Grant {
	if len(targets) == 0 {
		return []Grant{{Type: typ, Target: Wildcard}}
	}
	grants := make([]Grant, 0, len(targets))
	for _, t := range targets {
		grants = append(grants, Grant{Type: typ, Target: t})
	}
	return grants
}
