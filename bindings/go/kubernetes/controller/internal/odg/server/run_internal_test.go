package server

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/triage"
)

func nothing(context.Context, *Runtime) (Component, error) { return Component{}, nil }

func TestSelectComponents(t *testing.T) {
	registered := []Registration{
		{Role: odgv1alpha1.RoleAPI, Name: "apiv2", New: nothing},
		{Role: odgv1alpha1.RoleScheduler, Name: "scheduler", New: nothing},
		{Role: odgv1alpha1.RoleAPI, Name: "auth", New: nothing},
	}

	t.Run("a process runs every component of its roles, in the order of roles and registration", func(t *testing.T) {
		selected, err := selectComponents([]odgv1alpha1.Role{odgv1alpha1.RoleScheduler, odgv1alpha1.RoleAPI}, registered)
		require.NoError(t, err)
		require.Equal(t, []string{"scheduler", "apiv2", "auth"}, names(selected))

		selected, err = selectComponents([]odgv1alpha1.Role{odgv1alpha1.RoleAPI}, registered)
		require.NoError(t, err)
		require.Equal(t, []string{"apiv2", "auth"}, names(selected))
	})

	t.Run("a configured role the binary has no component for is named", func(t *testing.T) {
		_, err := selectComponents(odgv1alpha1.Roles(), registered)
		require.EqualError(t, err, `role "dispatcher" is configured in odg.config.ocm.software (roles) but this binary has no implementation of it`)

		_, err = selectComponents(odgv1alpha1.Roles(), nil)
		for _, role := range odgv1alpha1.Roles() {
			require.ErrorContains(t, err, `role "`+string(role)+`" is configured`)
		}
	})

	t.Run("a registration that cannot be right is refused", func(t *testing.T) {
		for want, broken := range map[string]Registration{
			`component "twice" is registered twice`:                                       {Role: odgv1alpha1.RoleAPI, Name: "twice", New: nothing},
			`component "x" is registered for the unknown role "worker"`:                   {Role: "worker", Name: "x", New: nothing},
			`a component of role "api" is registered without a name or without a factory`: {Role: odgv1alpha1.RoleAPI, Name: "nameless"},
		} {
			all := append([]Registration{{Role: odgv1alpha1.RoleAPI, Name: "twice", New: nothing}}, broken)
			_, err := selectComponents([]odgv1alpha1.Role{odgv1alpha1.RoleAPI}, all)
			require.ErrorContains(t, err, want)
		}
	})
}

func TestActivePolicyIsReadAtMostOncePerInterval(t *testing.T) {
	var reads int
	var failure error
	hash := "first"
	policy := &activePolicy{ttl: time.Hour, read: func(context.Context) (triage.Policy, error) {
		reads++
		return triage.Policy{Hash: hash}, failure
	}}

	got, err := policy.get(t.Context())
	require.NoError(t, err)
	require.Equal(t, "first", got.Hash)

	hash = "second"
	got, err = policy.get(t.Context())
	require.NoError(t, err)
	require.Equal(t, "first", got.Hash, "an activation is seen when the interval has passed")
	require.Equal(t, 1, reads)

	policy.ttl = 0
	got, err = policy.get(t.Context())
	require.NoError(t, err)
	require.Equal(t, "second", got.Hash)
	require.Equal(t, 2, reads)

	failure = errors.New("the database is gone")
	_, err = policy.get(t.Context())
	require.ErrorIs(t, err, failure, "a policy that cannot be read is not replaced by an old one")
}

func TestVersion(t *testing.T) {
	require.Equal(t, "1.2.3", version("1.2.3"))
	require.NotEmpty(t, version(""))
}
