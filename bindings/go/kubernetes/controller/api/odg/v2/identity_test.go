package odgv2_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
)

func TestPolicyIDAndTenantHaveAnInverse(t *testing.T) {
	id := odgv2.PolicyID("prod", "team-a", "web.scan")
	tenant := odgv2.Tenant("prod", "team-a")
	assert.Equal(t, "prod.team-a.web.scan", id)
	assert.Equal(t, "prod/team-a", tenant)

	cluster, namespace, ok := odgv2.SplitTenant(tenant)
	require.True(t, ok)
	assert.Equal(t, "prod", cluster)
	assert.Equal(t, "team-a", namespace)

	namespace, ok = odgv2.NamespaceOfTenant("prod", tenant)
	require.True(t, ok)
	assert.Equal(t, "team-a", namespace)

	name, ok := odgv2.PolicyName("prod", "team-a", id)
	require.True(t, ok)
	assert.Equal(t, "web.scan", name)

	require.NoError(t, odgv2.ValidatePolicyIdentity(id, tenant, odgv2.Origin{Cluster: "prod", Namespace: "team-a", Name: "web.scan"}))
}

func TestSplitTenant(t *testing.T) {
	long := "prod/" + strings.Repeat("a", 64)
	for tenant, want := range map[string]bool{
		"prod/team-a": true,
		"a/b":         true,
		"":            false,
		"prod":        false,
		"prod/":       false,
		"/team-a":     false,
		"prod/a/b":    false,
		"Prod/team-a": false,
		"prod/team.a": false,
		"prod/team_a": false,
		"prod/-a":     false,
		long:          false,
	} {
		_, _, ok := odgv2.SplitTenant(tenant)
		assert.Equal(t, want, ok, "%q", tenant)
	}
}

func TestNamespaceOfTenant(t *testing.T) {
	tests := []struct {
		name, cluster, tenant, want string
		ok                          bool
	}{
		{name: "a namespace of the cluster", cluster: "prod", tenant: "prod/team-a", want: "team-a", ok: true},
		{name: "another cluster", cluster: "prod", tenant: "test/team-a"},
		{name: "a cluster whose id begins the same", cluster: "prod", tenant: "prod-eu/team-a"},
		{name: "the tenant of the cluster itself", cluster: "prod", tenant: "prod"},
		{name: "the empty tenant", cluster: "prod", tenant: ""},
		{name: "more than a namespace", cluster: "prod", tenant: "prod/team-a/x"},
		{name: "no namespace", cluster: "prod", tenant: "prod/"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			namespace, ok := odgv2.NamespaceOfTenant(tt.cluster, tt.tenant)
			assert.Equal(t, tt.ok, ok)
			assert.Equal(t, tt.want, namespace)
		})
	}
}

func TestPolicyName(t *testing.T) {
	tests := []struct {
		name, id, want string
		ok             bool
	}{
		{name: "a label", id: "prod.team-a.web", want: "web", ok: true},
		{name: "a subdomain", id: "prod.team-a.web.v2", want: "web.v2", ok: true},
		{name: "another namespace", id: "prod.team-b.web"},
		{name: "a namespace whose name begins the same", id: "prod.team-a-x.web"},
		{name: "another cluster", id: "test.team-a.web"},
		{name: "no name", id: "prod.team-a."},
		{name: "only the prefix", id: "prod.team-a"},
		{name: "a name that is no subdomain", id: "prod.team-a.web..v2"},
		{name: "an upper-case name", id: "prod.team-a.Web"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name, ok := odgv2.PolicyName("prod", "team-a", tt.id)
			assert.Equal(t, tt.ok, ok)
			assert.Equal(t, tt.want, name)
		})
	}
}

func TestValidForms(t *testing.T) {
	long := strings.Repeat("a", 63)
	assert.True(t, odgv2.ValidLabel(long))
	assert.False(t, odgv2.ValidLabel(long+"a"))
	assert.False(t, odgv2.ValidLabel(""))
	assert.False(t, odgv2.ValidLabel("a.b"))
	assert.False(t, odgv2.ValidLabel("-a"))

	assert.True(t, odgv2.ValidTenant(""))
	assert.True(t, odgv2.ValidTenant("team"))
	assert.True(t, odgv2.ValidTenant("prod/team"))
	assert.False(t, odgv2.ValidTenant("prod/team/x"))
	assert.False(t, odgv2.ValidTenant("prod.eu/team"))

	assert.True(t, odgv2.ValidPolicyID("prod.team.web_1"))
	assert.False(t, odgv2.ValidPolicyID(""))
	assert.False(t, odgv2.ValidPolicyID("prod/team"))
	assert.False(t, odgv2.ValidPolicyID(strings.Repeat("a", 254)))
}

func TestValidatePolicyIdentity(t *testing.T) {
	origin := odgv2.Origin{Cluster: "prod", Namespace: "team-a", Name: "web"}
	tests := []struct {
		name, id, tenant string
		origin           odgv2.Origin
		wantErr          string
	}{
		{name: "mirrored", id: "prod.team-a.web", tenant: "prod/team-a", origin: origin},
		{name: "mirrored with a uid", id: "prod.team-a.web", tenant: "prod/team-a", origin: odgv2.Origin{Cluster: "prod", ClusterUID: "u-1", Namespace: "team-a", Name: "web"}},
		{name: "of a tenant", id: "prod.team-a.nightly", tenant: "prod/team-a"},
		{name: "of a tenant of one label", id: "team.nightly", tenant: "team"},
		{name: "of the empty tenant", id: "nightly"},
		{name: "no id", id: "Nightly", wantErr: "is not the id of a scan policy"},
		{name: "no tenant", id: "nightly", tenant: "a/b/c", wantErr: "is not the tenant of a scan policy"},
		{name: "the empty tenant with a dotted id", id: "a.b", wantErr: "one DNS label"},
		{name: "a tenant with the id of another", id: "prod.team-b.nightly", tenant: "prod/team-a", wantErr: `"prod.team-a." followed by one DNS label`},
		{name: "a tenant with a dotted name", id: "prod.team-a.x.y", tenant: "prod/team-a", wantErr: "followed by one DNS label"},
		{name: "a uid without origin", id: "nightly", origin: odgv2.Origin{ClusterUID: "u-1"}, wantErr: "cluster_uid is given without an origin"},
		{name: "half an origin", id: "prod.team-a.web", tenant: "prod/team-a", origin: odgv2.Origin{Cluster: "prod", Name: "web"}, wantErr: "complete or absent"},
		{name: "a cluster that is no label", id: "p.q.team-a.web", tenant: "prod/team-a", origin: odgv2.Origin{Cluster: "p.q", Namespace: "team-a", Name: "web"}, wantErr: "origin.cluster"},
		{name: "a namespace that is no label", id: "prod.a.b.web", tenant: "prod/team-a", origin: odgv2.Origin{Cluster: "prod", Namespace: "a.b", Name: "web"}, wantErr: "origin.namespace"},
		{name: "a name that is no subdomain", id: "prod.team-a.web", tenant: "prod/team-a", origin: odgv2.Origin{Cluster: "prod", Namespace: "team-a", Name: "web_1"}, wantErr: "origin.name"},
		{name: "a long uid", id: "prod.team-a.web", tenant: "prod/team-a", origin: odgv2.Origin{Cluster: "prod", ClusterUID: strings.Repeat("u", odgv2.MaxClusterUID+1), Namespace: "team-a", Name: "web"}, wantErr: "cluster_uid is longer"},
		{name: "an origin with another tenant", id: "prod.team-a.web", tenant: "prod/team-b", origin: origin, wantErr: "has the tenant <cluster>/<namespace>"},
		{name: "an origin with another id", id: "prod.team-a.api", tenant: "prod/team-a", origin: origin, wantErr: "has the id <cluster>.<namespace>.<name>"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := odgv2.ValidatePolicyIdentity(tt.id, tt.tenant, tt.origin)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}
