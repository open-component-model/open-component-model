package privilege_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/plugin/portable/privilege"
	"ocm.software/open-component-model/bindings/go/runtime"
)

const pid = "test-plugin"

func TestStartupGate_GrantedAndMissing(t *testing.T) {
	en, err := privilege.Compile(t.Context(), pid, []privilege.Grant{
		{Type: privilege.FSTemp},
		{Type: privilege.OCMRepositoryRead, Target: privilege.Wildcard},
	})
	require.NoError(t, err)

	// A without-resource and a with-resource grant both satisfy the startup kind check.
	ok, err := en.CheckTypeGranted(pid, privilege.FSTemp)
	require.NoError(t, err)
	assert.True(t, ok, "granted without-resource kind should pass startup")

	ok, err = en.CheckTypeGranted(pid, privilege.OCMRepositoryRead)
	require.NoError(t, err)
	assert.True(t, ok, "granted with-resource kind should pass startup")

	// A kind that was never granted fails the startup gate.
	ok, err = en.CheckTypeGranted(pid, privilege.OCMRepositoryWrite)
	require.NoError(t, err)
	assert.False(t, ok, "ungranted kind should fail startup")
}

func TestMissingRequired(t *testing.T) {
	en, err := privilege.Compile(t.Context(), pid, []privilege.Grant{
		{Type: privilege.FSTemp},
		{Type: privilege.OutboundConnection, Target: privilege.Wildcard},
	})
	require.NoError(t, err)

	missing, err := en.MissingRequired(pid, []privilege.Type{
		privilege.FSTemp,
		privilege.OutboundConnection,
		privilege.OCMRepositoryRead,
		privilege.OCMRepositoryWrite,
	})
	require.NoError(t, err)
	// Sorted: the two ocm:repository-* kinds, which were not granted.
	assert.Equal(t, []privilege.Type{
		privilege.OCMRepositoryRead,
		privilege.OCMRepositoryWrite,
	}, missing)
}

func TestCallCheck_Wildcard(t *testing.T) {
	en, err := privilege.Compile(t.Context(), pid, []privilege.Grant{
		{Type: privilege.OCMRepositoryRead, Target: privilege.Wildcard},
	})
	require.NoError(t, err)

	// A broad (*) grant authorizes any specific target identity at call time.
	for _, target := range []runtime.Identity{
		{runtime.IdentityAttributeType: "OCIRegistry", runtime.IdentityAttributeHostname: "ghcr.io", runtime.IdentityAttributePath: "acme/repo"},
		{runtime.IdentityAttributeType: "OCIRegistry", runtime.IdentityAttributeHostname: "example.com"},
	} {
		ok, err := en.CheckCall(pid, privilege.OCMRepositoryRead, target.String())
		require.NoError(t, err)
		assert.Truef(t, ok, "wildcard grant should allow target %q", target.String())
	}

	// A kind not granted at all is denied regardless of target.
	denied := runtime.Identity{runtime.IdentityAttributeType: "OCIRegistry", runtime.IdentityAttributeHostname: "ghcr.io"}
	ok, err := en.CheckCall(pid, privilege.OCMRepositoryWrite, denied.String())
	require.NoError(t, err)
	assert.False(t, ok, "ungranted kind should be denied at call time")
}

func TestCallCheck_SpecificTarget(t *testing.T) {
	// Default-chain identity match: non-path attributes by equality, the path
	// attribute by glob. A grant with a path glob matches a request path under it.
	grant := runtime.Identity{runtime.IdentityAttributeType: "OCIRegistry", runtime.IdentityAttributeHostname: "ghcr.io", runtime.IdentityAttributePath: "acme/*"}
	en, err := privilege.Compile(t.Context(), pid, []privilege.Grant{
		{Type: privilege.OCMRepositoryRead, Target: grant.String()},
	})
	require.NoError(t, err)

	match := runtime.Identity{runtime.IdentityAttributeType: "OCIRegistry", runtime.IdentityAttributeHostname: "ghcr.io", runtime.IdentityAttributePath: "acme/widget"}
	ok, err := en.CheckCall(pid, privilege.OCMRepositoryRead, match.String())
	require.NoError(t, err)
	assert.True(t, ok, "specific grant should allow a matching target")

	nonMatch := runtime.Identity{runtime.IdentityAttributeType: "OCIRegistry", runtime.IdentityAttributeHostname: "ghcr.io", runtime.IdentityAttributePath: "other/widget"}
	ok, err = en.CheckCall(pid, privilege.OCMRepositoryRead, nonMatch.String())
	require.NoError(t, err)
	assert.False(t, ok, "specific grant should deny a non-matching target")
}

func TestCallCheck_Union(t *testing.T) {
	// Allow-only + additive: a specific grant and a wildcard grant are two
	// independent allows (union); the broad one still permits everything.
	specific := runtime.Identity{runtime.IdentityAttributeType: "OCIRegistry", runtime.IdentityAttributeHostname: "example.com"}
	en, err := privilege.Compile(t.Context(), pid, []privilege.Grant{
		{Type: privilege.OCMRepositoryRead, Target: specific.String()},
		{Type: privilege.OCMRepositoryRead, Target: privilege.Wildcard},
	})
	require.NoError(t, err)

	for _, target := range []runtime.Identity{
		{runtime.IdentityAttributeType: "OCIRegistry", runtime.IdentityAttributeHostname: "example.com"},
		{runtime.IdentityAttributeType: "OCIRegistry", runtime.IdentityAttributeHostname: "other.test"},
	} {
		ok, err := en.CheckCall(pid, privilege.OCMRepositoryRead, target.String())
		require.NoError(t, err)
		assert.Truef(t, ok, "union of specific+wildcard should allow %q", target.String())
	}
}

func TestCallCheck_WithoutResourceUsesStartupGrant(t *testing.T) {
	granted, err := privilege.Compile(t.Context(), pid, []privilege.Grant{
		{Type: privilege.FSTemp},
	})
	require.NoError(t, err)

	// A without-resource kind is authorized at call time by its (targetless) grant.
	ok, err := granted.CheckCall(pid, privilege.FSTemp, "")
	require.NoError(t, err)
	assert.True(t, ok)

	// The same kind, when NOT granted, is denied at call time.
	ungranted, err := privilege.Compile(t.Context(), pid, nil)
	require.NoError(t, err)
	ok, err = ungranted.CheckCall(pid, privilege.FSTemp, "")
	require.NoError(t, err)
	assert.False(t, ok, "ungranted without-resource kind denied")
}

// TestCallCheck_SeeContent exercises the ocm:see-content privilege: a
// confidentiality grant keyed on a source-repository IDENTITY, matched with the
// default chain (path glob), supporting multiple identities in one logical grant
// via GrantsForTargets.
func TestCallCheck_SeeContent(t *testing.T) {
	trusted := runtime.Identity{runtime.IdentityAttributeType: "OCIRegistry", runtime.IdentityAttributeHostname: "ghcr.io", runtime.IdentityAttributePath: "trusted/*"}
	exact := runtime.Identity{runtime.IdentityAttributeType: "OCIRegistry", runtime.IdentityAttributeHostname: "registry.example.com", runtime.IdentityAttributePath: "team-a/svc"}
	grants := privilege.GrantsForTargets(privilege.OCMSeeContent, trusted.String(), exact.String())
	en, err := privilege.Compile(t.Context(), pid, grants)
	require.NoError(t, err)

	// Path glob: any repo under ghcr.io/trusted is visible.
	match := runtime.Identity{runtime.IdentityAttributeType: "OCIRegistry", runtime.IdentityAttributeHostname: "ghcr.io", runtime.IdentityAttributePath: "trusted/widget"}
	ok, err := en.CheckCall(pid, privilege.OCMSeeContent, match.String())
	require.NoError(t, err)
	assert.True(t, ok, "glob grant should allow a matching source repo")

	// Exact second identity from the array is visible.
	ok, err = en.CheckCall(pid, privilege.OCMSeeContent, exact.String())
	require.NoError(t, err)
	assert.True(t, ok, "array grant should allow each listed source repo")

	// A source repo not covered by any granted identity is denied.
	untrusted := runtime.Identity{runtime.IdentityAttributeType: "OCIRegistry", runtime.IdentityAttributeHostname: "ghcr.io", runtime.IdentityAttributePath: "untrusted/evil"}
	ok, err = en.CheckCall(pid, privilege.OCMSeeContent, untrusted.String())
	require.NoError(t, err)
	assert.False(t, ok, "content from an ungranted source repo must be denied")
}

// TestCallCheck_UseCredential exercises the identity-match family: ocm:use-credential
// targets are matched as consumer identities (runtime.Identity.Match), not globs.
// Non-path attributes (type, hostname) match by equality; the path attribute globs;
// and the Wildcard target matches any identity.
func TestCallCheck_UseCredential(t *testing.T) {
	grantExact := runtime.Identity{runtime.IdentityAttributeType: "GitSSHCredentials", "hostname": "github.com"}
	grantPath := runtime.Identity{runtime.IdentityAttributeType: "GitSSHCredentials", "hostname": "github.com", "path": "my-org/*"}

	en, err := privilege.Compile(t.Context(), pid, privilege.GrantsForTargets(
		privilege.OCMUseCredential, grantExact.String(), grantPath.String()))
	require.NoError(t, err)

	// Exact non-path attributes match.
	ok, err := en.CheckCall(pid, privilege.OCMUseCredential,
		runtime.Identity{runtime.IdentityAttributeType: "GitSSHCredentials", "hostname": "github.com"}.String())
	require.NoError(t, err)
	assert.True(t, ok, "an identity grant must match an identical resolved identity")

	// Path glob narrows: a request path under the glob matches.
	ok, err = en.CheckCall(pid, privilege.OCMUseCredential,
		runtime.Identity{runtime.IdentityAttributeType: "GitSSHCredentials", "hostname": "github.com", "path": "my-org/repo"}.String())
	require.NoError(t, err)
	assert.True(t, ok, "a path-glob grant must match a request path under the glob")

	// Different hostname (non-path attribute) does not match by equality.
	ok, err = en.CheckCall(pid, privilege.OCMUseCredential,
		runtime.Identity{runtime.IdentityAttributeType: "GitSSHCredentials", "hostname": "gitlab.com"}.String())
	require.NoError(t, err)
	assert.False(t, ok, "a non-path attribute mismatch (hostname) must be denied")

	// Different type does not match.
	ok, err = en.CheckCall(pid, privilege.OCMUseCredential,
		runtime.Identity{runtime.IdentityAttributeType: "OtherCredentials", "hostname": "github.com"}.String())
	require.NoError(t, err)
	assert.False(t, ok, "a credential-type mismatch must be denied")
}

// TestCallCheck_UseCredentialWildcard proves a Wildcard ocm:use-credential grant
// matches any resolved identity, via the m3 short-circuit (so identityMatch never
// parses "*").
func TestCallCheck_UseCredentialWildcard(t *testing.T) {
	en, err := privilege.Compile(t.Context(), pid,
		[]privilege.Grant{{Type: privilege.OCMUseCredential, Target: privilege.Wildcard}})
	require.NoError(t, err)

	ok, err := en.CheckCall(pid, privilege.OCMUseCredential,
		runtime.Identity{runtime.IdentityAttributeType: "AnyCreds", "hostname": "anywhere.example"}.String())
	require.NoError(t, err)
	assert.True(t, ok, "a wildcard grant must match any identity")
}

// TestCallCheck_OutboundConnection exercises the subset-matched
// OutboundConnection privilege: a type-only grant permits any connection, and
// adding attributes (hostname/port/transportEncryption) narrows it. The grant
// identity must be a SUBSET of the connection identity.
func TestCallCheck_OutboundConnection(t *testing.T) {
	conn := func(host, port, enc string) string {
		return runtime.Identity{
			runtime.IdentityAttributeType:          string(privilege.OutboundConnection),
			runtime.IdentityAttributeHostname:      host,
			runtime.IdentityAttributePort:          port,
			privilege.AttributeTransportEncryption: enc,
		}.String()
	}

	// Type-only grant: permits any connection.
	broad, err := privilege.Compile(t.Context(), pid,
		[]privilege.Grant{{Type: privilege.OutboundConnection, Target: runtime.Identity{runtime.IdentityAttributeType: string(privilege.OutboundConnection)}.String()}})
	require.NoError(t, err)
	ok, err := broad.CheckCall(pid, privilege.OutboundConnection, conn("github.com", "443", privilege.TransportEncryptionTLS))
	require.NoError(t, err)
	assert.True(t, ok, "type-only OutboundConnection grant permits any connection")

	// Host-scoped grant: only that host (subset of the connection identity).
	hostGrant := runtime.Identity{runtime.IdentityAttributeType: string(privilege.OutboundConnection), runtime.IdentityAttributeHostname: "github.com"}
	scoped, err := privilege.Compile(t.Context(), pid,
		[]privilege.Grant{{Type: privilege.OutboundConnection, Target: hostGrant.String()}})
	require.NoError(t, err)

	ok, err = scoped.CheckCall(pid, privilege.OutboundConnection, conn("github.com", "443", privilege.TransportEncryptionTLS))
	require.NoError(t, err)
	assert.True(t, ok, "host-scoped grant permits that host (grant is a subset)")

	ok, err = scoped.CheckCall(pid, privilege.OutboundConnection, conn("gitlab.com", "443", privilege.TransportEncryptionTLS))
	require.NoError(t, err)
	assert.False(t, ok, "host-scoped grant denies a different host")

	// Encryption-scoped grant: tls only.
	tlsGrant := runtime.Identity{runtime.IdentityAttributeType: string(privilege.OutboundConnection), privilege.AttributeTransportEncryption: privilege.TransportEncryptionTLS}
	tlsOnly, err := privilege.Compile(t.Context(), pid,
		[]privilege.Grant{{Type: privilege.OutboundConnection, Target: tlsGrant.String()}})
	require.NoError(t, err)
	ok, err = tlsOnly.CheckCall(pid, privilege.OutboundConnection, conn("github.com", "443", privilege.TransportEncryptionTLS))
	require.NoError(t, err)
	assert.True(t, ok, "tls-scoped grant permits a tls connection")
	ok, err = tlsOnly.CheckCall(pid, privilege.OutboundConnection, conn("github.com", "80", privilege.TransportEncryptionNone))
	require.NoError(t, err)
	assert.False(t, ok, "tls-scoped grant denies a plain-tcp connection")
}

func TestCompile_UnknownKindRejected(t *testing.T) {
	_, err := privilege.Compile(t.Context(), pid, []privilege.Grant{
		{Type: privilege.Type("bogus:privilege")},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown privilege kind")
}

func TestCheckStartupGate(t *testing.T) {
	en, err := privilege.Compile(t.Context(), pid, []privilege.Grant{
		{Type: privilege.FSTemp},
		{Type: privilege.OCMRepositoryRead, Target: privilege.Wildcard},
	})
	require.NoError(t, err)

	// All required kinds granted -> gate passes.
	require.NoError(t, en.CheckStartupGate(pid, []privilege.Type{
		privilege.FSTemp, privilege.OCMRepositoryRead,
	}))

	// A missing required kind -> gate fails, error names the missing kind.
	err = en.CheckStartupGate(pid, []privilege.Type{
		privilege.FSTemp, privilege.OCMRepositoryWrite,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), string(privilege.OCMRepositoryWrite))
}
