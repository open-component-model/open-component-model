package credentials

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/runtime"
)

func Test_matchAnyNode_ExactMatch(t *testing.T) {
	dag := newSyncedDag()
	id := runtime.Identity{"type": "OCIRegistry", "hostname": "docker.io"}
	require.NoError(t, dag.addIdentity(id))

	vertex, err := dag.matchAnyNode(id)
	require.NoError(t, err)
	assert.Equal(t, id.String(), vertex.ID)
}

func Test_matchAnyNode_WildcardMatch(t *testing.T) {
	dag := newSyncedDag()
	wildcard := runtime.Identity{"type": "OCIRegistry", "hostname": "docker.io", "path": "my-org/*"}
	require.NoError(t, dag.addIdentity(wildcard))

	specific := runtime.Identity{"type": "OCIRegistry", "hostname": "docker.io", "path": "my-org/my-repo"}
	vertex, err := dag.matchAnyNode(specific)
	require.NoError(t, err)
	assert.Equal(t, wildcard.String(), vertex.ID)
}

func Test_matchAnyNode_NotFound(t *testing.T) {
	dag := newSyncedDag()
	id := runtime.Identity{"type": "OCIRegistry", "hostname": "docker.io"}

	_, err := dag.matchAnyNode(id)
	require.Error(t, err)
	require.ErrorIs(t, err, ErrNoDirectCredentials)
}

func Test_matchAnyNode_OverlappingEntriesAreDeterministic(t *testing.T) {
	// A hostname-only entry and the same host scoped to an explicit port both match
	// an https path-bearing lookup on port 443. The vertices live in a Go map, so
	// without an explicit selection the result follows map iteration order.
	hostnameOnly := runtime.Identity{"type": "OCIRegistry", "hostname": "ghcr.io"}
	portScoped := runtime.Identity{"type": "OCIRegistry", "hostname": "ghcr.io", "port": "443"}
	lookup := runtime.Identity{"type": "OCIRegistry", "hostname": "ghcr.io", "scheme": "https", "port": "443", "path": "org/repo"}

	// Guard the premise: the lookup must match both entries, otherwise the test
	// would not exercise selection between overlapping matches.
	require.True(t, lookup.Match(hostnameOnly), "lookup must match the hostname-only entry")
	require.True(t, lookup.Match(portScoped), "lookup must match the port-scoped entry")

	want := min(hostnameOnly.String(), portScoped.String())
	for _, order := range [][]runtime.Identity{{hostnameOnly, portScoped}, {portScoped, hostnameOnly}} {
		// A fresh map per run gives a fresh iteration order.
		for range 50 {
			dag := newSyncedDag()
			for _, id := range order {
				require.NoError(t, dag.addIdentity(id))
			}
			vertex, err := dag.matchAnyNode(lookup)
			require.NoError(t, err)
			assert.Equal(t, want, vertex.ID)
		}
	}
}

func Test_matchAnyNode_PrefersVertexThatCanSupplyCredentials(t *testing.T) {
	// A dependency-only vertex has no credentials and no resolution edge. It must not
	// win over a matching vertex with credentials, even if its ID sorts first.
	dependencyOnly := runtime.Identity{"type": "OCIRegistry", "hostname": "ghcr.io", "path": "*/*"}
	withCredentials := runtime.Identity{"type": "OCIRegistry", "hostname": "ghcr.io", "path": "my-org/*"}
	lookup := runtime.Identity{"type": "OCIRegistry", "hostname": "ghcr.io", "path": "my-org/repo"}

	require.True(t, lookup.Match(dependencyOnly), "lookup must match the dependency-only entry")
	require.True(t, lookup.Match(withCredentials), "lookup must match the entry with credentials")
	require.Less(t, dependencyOnly.String(), withCredentials.String(), "test premise: dependency-only ID sorts first")

	for range 50 {
		dag := newSyncedDag()
		require.NoError(t, dag.addIdentity(dependencyOnly))
		require.NoError(t, dag.addIdentity(withCredentials))
		dag.setCredentials(withCredentials.String(), &runtime.Raw{Type: runtime.NewVersionedType("Credentials", "v1")})

		vertex, err := dag.matchAnyNode(lookup)
		require.NoError(t, err)
		assert.Equal(t, withCredentials.String(), vertex.ID)
	}
}

func Test_addIdentity_StoresAndRetrieves(t *testing.T) {
	dag := newSyncedDag()
	id := runtime.Identity{"type": "OCIRegistry", "hostname": "docker.io"}
	require.NoError(t, dag.addIdentity(id))

	stored, ok := dag.getIdentity(id.String())
	require.True(t, ok)
	assert.Equal(t, id, stored)
}

func Test_addIdentity_Idempotent(t *testing.T) {
	dag := newSyncedDag()
	id := runtime.Identity{"type": "OCIRegistry", "hostname": "docker.io"}
	require.NoError(t, dag.addIdentity(id))
	require.NoError(t, dag.addIdentity(id)) // second add is a no-op
	assert.Len(t, dag.dag.Vertices, 1)
}
