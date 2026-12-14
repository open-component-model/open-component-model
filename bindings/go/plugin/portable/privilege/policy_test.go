package privilege_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/plugin/portable/privilege"
)

const pid = "test-plugin"

func TestStartupGate_GrantedAndMissing(t *testing.T) {
	en, err := privilege.Compile(t.Context(), pid, []privilege.Grant{
		{Kind: privilege.FSTemp},
		{Kind: privilege.OCMRepositoryRead, Target: privilege.Wildcard},
	})
	require.NoError(t, err)

	// A without-resource and a with-resource grant both satisfy the startup kind check.
	ok, err := en.CheckKindGranted(pid, privilege.FSTemp)
	require.NoError(t, err)
	assert.True(t, ok, "granted without-resource kind should pass startup")

	ok, err = en.CheckKindGranted(pid, privilege.OCMRepositoryRead)
	require.NoError(t, err)
	assert.True(t, ok, "granted with-resource kind should pass startup")

	// A kind that was never granted fails the startup gate.
	ok, err = en.CheckKindGranted(pid, privilege.OCMRepositoryWrite)
	require.NoError(t, err)
	assert.False(t, ok, "ungranted kind should fail startup")
}

func TestMissingRequired(t *testing.T) {
	en, err := privilege.Compile(t.Context(), pid, []privilege.Grant{
		{Kind: privilege.FSTemp},
		{Kind: privilege.NetFetch, Target: privilege.Wildcard},
	})
	require.NoError(t, err)

	missing, err := en.MissingRequired(pid, []privilege.Kind{
		privilege.FSTemp,
		privilege.NetFetch,
		privilege.OCMRepositoryRead,
		privilege.OCMRepositoryWrite,
	})
	require.NoError(t, err)
	// Sorted: the two ocm:repository-* kinds, which were not granted.
	assert.Equal(t, []privilege.Kind{
		privilege.OCMRepositoryRead,
		privilege.OCMRepositoryWrite,
	}, missing)
}

func TestCallCheck_Wildcard(t *testing.T) {
	en, err := privilege.Compile(t.Context(), pid, []privilege.Grant{
		{Kind: privilege.OCMRepositoryRead, Target: privilege.Wildcard},
	})
	require.NoError(t, err)

	// A broad (*) grant authorizes any specific target at call time.
	for _, target := range []string{"ghcr.io/acme/repo", "example.com/x", "anything"} {
		ok, err := en.CheckCall(pid, privilege.OCMRepositoryRead, target)
		require.NoError(t, err)
		assert.Truef(t, ok, "wildcard grant should allow target %q", target)
	}

	// A kind not granted at all is denied regardless of target.
	ok, err := en.CheckCall(pid, privilege.OCMRepositoryWrite, "ghcr.io/acme/repo")
	require.NoError(t, err)
	assert.False(t, ok, "ungranted kind should be denied at call time")
}

func TestCallCheck_SpecificTarget(t *testing.T) {
	en, err := privilege.Compile(t.Context(), pid, []privilege.Grant{
		{Kind: privilege.OCMRepositoryRead, Target: "ghcr.io/acme/*"},
	})
	require.NoError(t, err)

	ok, err := en.CheckCall(pid, privilege.OCMRepositoryRead, "ghcr.io/acme/widget")
	require.NoError(t, err)
	assert.True(t, ok, "specific grant should allow a matching target")

	ok, err = en.CheckCall(pid, privilege.OCMRepositoryRead, "ghcr.io/other/widget")
	require.NoError(t, err)
	assert.False(t, ok, "specific grant should deny a non-matching target")
}

func TestCallCheck_Union(t *testing.T) {
	// Allow-only + additive: a specific grant and a wildcard grant are two
	// independent allows (union); the broad one still permits everything.
	en, err := privilege.Compile(t.Context(), pid, []privilege.Grant{
		{Kind: privilege.NetFetch, Target: "example.com"},
		{Kind: privilege.NetFetch, Target: privilege.Wildcard},
	})
	require.NoError(t, err)

	for _, target := range []string{"example.com", "other.test"} {
		ok, err := en.CheckCall(pid, privilege.NetFetch, target)
		require.NoError(t, err)
		assert.Truef(t, ok, "union of specific+wildcard should allow %q", target)
	}
}

func TestCallCheck_WithoutResourceUsesStartupGrant(t *testing.T) {
	granted, err := privilege.Compile(t.Context(), pid, []privilege.Grant{
		{Kind: privilege.FSTemp},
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
// confidentiality grant keyed on a source repository URI, with globbing, and
// supporting multiple URIs in one logical grant via GrantsForTargets.
func TestCallCheck_SeeContent(t *testing.T) {
	grants := privilege.GrantsForTargets(privilege.OCMSeeContent,
		"ghcr.io/trusted/*",
		"registry.example.com/team-a/svc",
	)
	en, err := privilege.Compile(t.Context(), pid, grants)
	require.NoError(t, err)

	// Globbed URI: any repo under ghcr.io/trusted is visible.
	ok, err := en.CheckCall(pid, privilege.OCMSeeContent, "ghcr.io/trusted/widget")
	require.NoError(t, err)
	assert.True(t, ok, "glob grant should allow a matching source repo")

	// Exact second URI from the array is visible.
	ok, err = en.CheckCall(pid, privilege.OCMSeeContent, "registry.example.com/team-a/svc")
	require.NoError(t, err)
	assert.True(t, ok, "array grant should allow each listed source repo")

	// A source repo not covered by any granted URI is denied (hard fail at the
	// call site is the caller's responsibility; here we assert the decision).
	ok, err = en.CheckCall(pid, privilege.OCMSeeContent, "ghcr.io/untrusted/evil")
	require.NoError(t, err)
	assert.False(t, ok, "content from an ungranted source repo must be denied")
}

func TestCompile_UnknownKindRejected(t *testing.T) {
	_, err := privilege.Compile(t.Context(), pid, []privilege.Grant{
		{Kind: privilege.Kind("bogus:privilege")},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unknown privilege kind")
}

func TestCheckStartupGate(t *testing.T) {
	en, err := privilege.Compile(t.Context(), pid, []privilege.Grant{
		{Kind: privilege.FSTemp},
		{Kind: privilege.OCMRepositoryRead, Target: privilege.Wildcard},
	})
	require.NoError(t, err)

	// All required kinds granted -> gate passes.
	require.NoError(t, en.CheckStartupGate(pid, []privilege.Kind{
		privilege.FSTemp, privilege.OCMRepositoryRead,
	}))

	// A missing required kind -> gate fails, error names the missing kind.
	err = en.CheckStartupGate(pid, []privilege.Kind{
		privilege.FSTemp, privilege.OCMRepositoryWrite,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), string(privilege.OCMRepositoryWrite))
}
