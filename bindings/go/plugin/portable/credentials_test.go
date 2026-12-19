//go:build !wasip1

package portable_test

import (
	"cmp"
	"context"
	"testing"

	"github.com/hashicorp/go-set/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/plugin/portable"
	"ocm.software/open-component-model/bindings/go/plugin/portable/privilege"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// credContract is the contract implemented by credguest.
var credContract = portable.Contract{
	Name:    "test.Cred",
	Exports: set.TreeSetFrom([]string{"Resolve"}, cmp.Compare[string]),
}

const crID = "credguest"

// credIdentity is the consumer identity the host "resolved" the credential for.
// Its String() form (hostname=...,type=GitSSHCredentials) is what the
// ocm:use-credential grant pattern is matched against.
var credIdentity = runtime.Identity{
	runtime.IdentityAttributeType: "GitSSHCredentials",
	"hostname":                    "github.com",
}

func loadCredGuest(t *testing.T) *portable.Plugin {
	t.Helper()
	wasm := buildReactor(t, "./internal/credguest")
	runner := portable.NewRunner(t.Context())
	t.Cleanup(func() { _ = runner.Close(context.WithoutCancel(t.Context())) })
	plugin, err := runner.Load(t.Context(), crID, wasm, credContract)
	require.NoError(t, err)
	t.Cleanup(func() { _ = plugin.Close(context.WithoutCancel(t.Context())) })
	return plugin
}

// TestUseCredentialGrantedRoundTrip proves a plugin granted ocm:use-credential
// for the resolved-for identity gets the memory-only credentials filesystem: it
// reads the host-supplied input credential and writes a derived credential back,
// which the host reads from Result.CredentialOutput. The grant target is a
// consumer identity (not a glob string): identity matching, not globMatch, so
// the grant must carry the same non-path attributes the resolved identity does
// (type and hostname are matched by equality; the path attribute globs).
func TestUseCredentialGrantedRoundTrip(t *testing.T) {
	plugin := loadCredGuest(t)

	// Grant the exact resolved identity (type + hostname).
	en, err := privilege.Compile(t.Context(), crID,
		privilege.GrantsForTargets(privilege.OCMUseCredential, credIdentity.String()))
	require.NoError(t, err)

	res, err := plugin.InvokeWith(t.Context(), "Resolve", portable.Request{},
		portable.InvokeOptions{
			Enforcer:           en,
			Credential:         []byte("vault-token"),
			CredentialIdentity: credIdentity,
		})
	require.NoError(t, err)
	require.Nil(t, res.Err)

	assert.Contains(t, res.Response.Digest, "read=ok", "guest read the input credential")
	assert.Contains(t, res.Response.Digest, "write=ok", "guest wrote the output credential")
	assert.Contains(t, res.Response.Digest, "input=vault-token", "guest saw the host-supplied credential")
	assert.Equal(t, []byte("resolved:vault-token"), res.CredentialOutput,
		"the host reads back the credential the guest produced")
}

// TestUseCredentialPathGlobGrant proves path-level narrowing: a grant that adds
// a path glob to the resolved identity's attributes matches a request whose path
// falls under the glob. Path is the one attribute matched as a glob (others by
// equality), mirroring the credential graph.
func TestUseCredentialPathGlobGrant(t *testing.T) {
	plugin := loadCredGuest(t)

	req := runtime.Identity{
		runtime.IdentityAttributeType: "GitSSHCredentials",
		"hostname":                    "github.com",
		"path":                        "my-org/repo",
	}
	grant := runtime.Identity{
		runtime.IdentityAttributeType: "GitSSHCredentials",
		"hostname":                    "github.com",
		"path":                        "my-org/*",
	}
	en, err := privilege.Compile(t.Context(), crID,
		privilege.GrantsForTargets(privilege.OCMUseCredential, grant.String()))
	require.NoError(t, err)

	res, err := plugin.InvokeWith(t.Context(), "Resolve", portable.Request{},
		portable.InvokeOptions{Enforcer: en, Credential: []byte("vault-token"), CredentialIdentity: req})
	require.NoError(t, err)
	require.Nil(t, res.Err)
	assert.Equal(t, []byte("resolved:vault-token"), res.CredentialOutput)
}

// TestUseCredentialWildcardGrant proves the broad default grant (wildcard target)
// permits receiving a credential for any identity.
func TestUseCredentialWildcardGrant(t *testing.T) {
	plugin := loadCredGuest(t)

	en, err := privilege.Compile(t.Context(), crID,
		[]privilege.Grant{{Type: privilege.OCMUseCredential, Target: privilege.Wildcard}})
	require.NoError(t, err)

	res, err := plugin.InvokeWith(t.Context(), "Resolve", portable.Request{},
		portable.InvokeOptions{
			Enforcer:           en,
			Credential:         []byte("vault-token"),
			CredentialIdentity: credIdentity,
		})
	require.NoError(t, err)
	require.Nil(t, res.Err)
	assert.Equal(t, []byte("resolved:vault-token"), res.CredentialOutput)
}

// TestUseCredentialDeniedForWrongIdentity proves the identity scoping: a plugin
// granted ocm:use-credential for a DIFFERENT identity (a non-matching hostname)
// is refused before the guest runs.
func TestUseCredentialDeniedForWrongIdentity(t *testing.T) {
	plugin := loadCredGuest(t)

	wrong := runtime.Identity{
		runtime.IdentityAttributeType: "GitSSHCredentials",
		"hostname":                    "gitlab.com",
	}
	en, err := privilege.Compile(t.Context(), crID,
		privilege.GrantsForTargets(privilege.OCMUseCredential, wrong.String()))
	require.NoError(t, err)

	_, err = plugin.InvokeWith(t.Context(), "Resolve", portable.Request{},
		portable.InvokeOptions{
			Enforcer:           en,
			Credential:         []byte("vault-token"),
			CredentialIdentity: credIdentity,
		})
	require.Error(t, err, "ocm:use-credential granted for another identity must refuse")
	assert.Contains(t, err.Error(), "ocm:use-credential not granted")
}

// TestUseCredentialDeniedWhenUngranted proves the gate: a plugin with no grant
// is refused when a credential is supplied for the call.
func TestUseCredentialDeniedWhenUngranted(t *testing.T) {
	plugin := loadCredGuest(t)

	en, err := privilege.Compile(t.Context(), crID, nil)
	require.NoError(t, err)

	_, err = plugin.InvokeWith(t.Context(), "Resolve", portable.Request{},
		portable.InvokeOptions{
			Enforcer:           en,
			Credential:         []byte("vault-token"),
			CredentialIdentity: credIdentity,
		})
	require.Error(t, err, "ocm:use-credential not granted must refuse the credential mount")
	assert.Contains(t, err.Error(), "ocm:use-credential not granted")
}
