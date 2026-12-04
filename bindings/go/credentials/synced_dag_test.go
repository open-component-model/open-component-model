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
	_, err := dag.addConsumer(id)
	require.NoError(t, err)

	vertex, err := dag.matchAnyNode(id)
	require.NoError(t, err)
	assert.Equal(t, id.String(), vertex.ID)
}

func Test_matchAnyNode_WildcardMatch(t *testing.T) {
	dag := newSyncedDag()
	wildcard := runtime.Identity{"type": "OCIRegistry", "hostname": "docker.io", "path": "my-org/*"}
	_, err := dag.addConsumer(wildcard)
	require.NoError(t, err)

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

func Test_matchAnyNode_FirstConsumerInLookupOrderWins(t *testing.T) {
	// A hostname-only identity and the same host scoped to an explicit port both match
	// an https path-bearing lookup on port 443. The lookup order decides which one is
	// selected, in either direction.
	hostnameOnly := runtime.Identity{"type": "OCIRegistry", "hostname": "ghcr.io"}
	portScoped := runtime.Identity{"type": "OCIRegistry", "hostname": "ghcr.io", "port": "443"}
	lookup := runtime.Identity{"type": "OCIRegistry", "hostname": "ghcr.io", "scheme": "https", "port": "443", "path": "org/repo"}

	// Guard the premise: the lookup must match both entries, otherwise the test
	// would not exercise selection between overlapping matches.
	require.True(t, lookup.Match(hostnameOnly), "lookup must match the hostname-only entry")
	require.True(t, lookup.Match(portScoped), "lookup must match the port-scoped entry")

	for _, tc := range []struct {
		name  string
		first runtime.Identity
		last  runtime.Identity
	}{
		{"hostname-only entry first", hostnameOnly, portScoped},
		{"port-scoped entry first", portScoped, hostnameOnly},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dag := newSyncedDag()
			for _, identity := range []runtime.Identity{tc.first, tc.last} {
				_, err := dag.addConsumer(identity)
				require.NoError(t, err)
			}

			vertex, err := dag.matchAnyNode(lookup)
			require.NoError(t, err)
			assert.Equal(t, tc.first.String(), vertex.ID)
		})
	}
}

func Test_matchAnyNode_IgnoresVertexThatIsNoConsumer(t *testing.T) {
	// A vertex that no consumer entry configures, such as the target of a plugin edge,
	// is never selected, even though it matches and was added first.
	target := runtime.Identity{"type": "OCIRegistry", "hostname": "ghcr.io", "path": "*/*"}
	consumer := runtime.Identity{"type": "OCIRegistry", "hostname": "ghcr.io", "path": "my-org/*"}
	lookup := runtime.Identity{"type": "OCIRegistry", "hostname": "ghcr.io", "path": "my-org/repo"}
	require.True(t, lookup.Match(target), "test premise: the lookup matches the plugin edge target")

	dag := newSyncedDag()
	require.NoError(t, dag.addIdentity(target))
	_, err := dag.addConsumer(consumer)
	require.NoError(t, err)

	vertex, err := dag.matchAnyNode(lookup)
	require.NoError(t, err)
	assert.Equal(t, consumer.String(), vertex.ID)

	withoutConsumer := newSyncedDag()
	require.NoError(t, withoutConsumer.addIdentity(target))
	_, err = withoutConsumer.matchAnyNode(lookup)
	require.ErrorIs(t, err, ErrNoDirectCredentials)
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
