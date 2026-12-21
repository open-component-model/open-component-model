package credentialplugin

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/credentials"
	"ocm.software/open-component-model/bindings/go/plugin/internal/dummytype"
	dummyv1 "ocm.software/open-component-model/bindings/go/plugin/internal/dummytype/v1"
	credentialpluginv1 "ocm.software/open-component-model/bindings/go/plugin/manager/contracts/credentialplugin/v1"
	mtypes "ocm.software/open-component-model/bindings/go/plugin/manager/types"
	"ocm.software/open-component-model/bindings/go/runtime"
)

func TestRegisterInternalCredentialPlugin(t *testing.T) {
	ctx := t.Context()
	r := require.New(t)

	reg := NewRegistry(ctx)
	plugin := &mockCredentialPlugin{}
	r.NoError(reg.RegisterInternalCredentialPlugin(plugin))

	tests := []struct {
		name string
		spec runtime.Typed
		err  require.ErrorAssertionFunc
	}{
		{
			name: "prototype",
			spec: &dummyv1.Repository{},
			err:  require.NoError,
		},
		{
			name: "canonical type",
			spec: &runtime.Raw{
				Type: runtime.Type{
					Name:    dummyv1.Type,
					Version: dummyv1.Version,
				},
			},
			err: require.NoError,
		},
		{
			name: "short type",
			spec: &runtime.Raw{
				Type: runtime.Type{
					Name:    dummyv1.ShortType,
					Version: dummyv1.Version,
				},
			},
			err: require.NoError,
		},
		{
			name: "invalid type",
			spec: &runtime.Raw{
				Type: runtime.Type{
					Name:    "NonExistingType",
					Version: "v1",
				},
			},
			err: require.Error,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := reg.GetCredentialPlugin(ctx, tc.spec)
			tc.err(t, err)
			if err != nil {
				return
			}
			r.NotNil(got)
			r.Equal(plugin, got)

			identity, err := got.GetConsumerIdentity(ctx, tc.spec)
			require.NoError(t, err)
			require.Equal(t, runtime.Identity{"type": "stub"}, identity)
			require.True(t, plugin.identityCalled)

			creds, err := got.Resolve(ctx, identity, nil)
			require.NoError(t, err)
			require.NotNil(t, creds)
			require.True(t, plugin.resolveCalled)

			plugin.identityCalled = false
			plugin.resolveCalled = false
		})
	}
}

func TestRegistry_LookupUnregisteredType(t *testing.T) {
	r := require.New(t)
	reg := NewRegistry(t.Context())

	raw := &runtime.Raw{}
	raw.SetType(runtime.NewVersionedType("Unknown", "v1"))
	_, err := reg.GetCredentialPlugin(t.Context(), raw)
	r.Error(err)
	r.Contains(err.Error(), "no credential plugin registered")
}

// TestRegistry_LookupUnregisteredTypeWithRawPrototype verifies that a credential with a type
// that no plugin supports is not defaulted to the type of a plugin that registered
// *runtime.Raw as its prototype. Defaulting it would route the credential to that plugin.
func TestRegistry_LookupUnregisteredTypeWithRawPrototype(t *testing.T) {
	r := require.New(t)
	reg := NewRegistry(t.Context())
	r.NoError(reg.RegisterInternalCredentialPlugin(&rawPrototypeCredentialPlugin{}))

	unknown := runtime.NewVersionedType("OCICredentials", "v7")
	raw := &runtime.Raw{Type: unknown, Data: []byte(`{"type":"OCICredentials/v7"}`)}
	_, err := reg.GetCredentialPlugin(t.Context(), raw)
	r.ErrorContains(err, "no credential plugin registered for type OCICredentials/v7")
	r.Equal(unknown, raw.GetType(), "lookup must not change the type of the credential")

	_, err = reg.GetCredentialPlugin(t.Context(), &runtime.Raw{Type: rawPrototypeType})
	r.NoError(err, "a registered type must still resolve")
}

func TestRegistry_LookupNilTyped(t *testing.T) {
	r := require.New(t)
	reg := NewRegistry(t.Context())

	_, err := reg.GetCredentialPlugin(t.Context(), nil)
	r.Error(err)
	r.Contains(err.Error(), "non-nil")
}

func TestRegistry_LookupEmptyType(t *testing.T) {
	r := require.New(t)
	reg := NewRegistry(t.Context())

	raw := &runtime.Raw{}
	_, err := reg.GetCredentialPlugin(t.Context(), raw)
	r.Error(err)
	r.Contains(err.Error(), "requires a type")
}

func TestRegistry_RegisterNilPlugin(t *testing.T) {
	r := require.New(t)
	reg := NewRegistry(t.Context())

	err := reg.RegisterInternalCredentialPlugin(nil)
	r.Error(err)
	r.Contains(err.Error(), "nil credential plugin")
}

func TestRegistry_RegisterDuplicatePlugin(t *testing.T) {
	r := require.New(t)
	reg := NewRegistry(t.Context())

	plugin := &mockCredentialPlugin{}
	r.NoError(reg.RegisterInternalCredentialPlugin(plugin))

	err := reg.RegisterInternalCredentialPlugin(plugin)
	r.Error(err)
	r.Contains(err.Error(), "failed to register provider type")
}

func TestRegistry_AddPlugin(t *testing.T) {
	dummyType := runtime.NewVersionedType(dummyv1.Type, dummyv1.Version)

	makeSpec := func() runtime.Typed {
		return &credentialpluginv1.CapabilitySpec{
			Type:                           runtime.NewUnversionedType(string(credentialpluginv1.CredentialPluginType)),
			SupportedCredentialPluginTypes: []mtypes.Type{{Type: dummyType}},
		}
	}

	t.Run("success", func(t *testing.T) {
		r := require.New(t)
		reg := NewRegistry(t.Context())
		r.NoError(reg.AddPlugin(mtypes.Plugin{ID: "plugin-a"}, makeSpec()))
	})

	t.Run("duplicate plugin ID is rejected", func(t *testing.T) {
		r := require.New(t)
		reg := NewRegistry(t.Context())
		r.NoError(reg.AddPlugin(mtypes.Plugin{ID: "plugin-a"}, makeSpec()))

		err := reg.AddPlugin(mtypes.Plugin{ID: "plugin-a"}, makeSpec())
		r.Error(err)
		r.Contains(err.Error(), "plugin with ID plugin-a already registered")
	})

	t.Run("duplicate type across plugins is rejected", func(t *testing.T) {
		r := require.New(t)
		reg := NewRegistry(t.Context())
		r.NoError(reg.AddPlugin(mtypes.Plugin{ID: "plugin-a"}, makeSpec()))

		err := reg.AddPlugin(mtypes.Plugin{ID: "plugin-b"}, makeSpec())
		r.Error(err)
		r.Contains(err.Error(), "already registered with ID: plugin-a")
	})

	t.Run("non-convertible spec is rejected", func(t *testing.T) {
		r := require.New(t)
		reg := NewRegistry(t.Context())
		// A spec whose type is not registered in credentialpluginv1.Scheme cannot
		// be converted to CapabilitySpec.
		bogus := &runtime.Raw{Type: runtime.NewVersionedType("Unknown", "v1")}
		err := reg.AddPlugin(mtypes.Plugin{ID: "plugin-a"}, bogus)
		r.Error(err)
		r.Contains(err.Error(), "failed to convert object")
	})
}

var rawPrototypeType = runtime.NewVersionedType("RawPrototype", "v1")

// rawPrototypeCredentialPlugin registers *runtime.Raw as the prototype for its type.
type rawPrototypeCredentialPlugin struct{}

var _ credentials.CredentialPlugin = (*rawPrototypeCredentialPlugin)(nil)

func (p *rawPrototypeCredentialPlugin) GetCredentialPluginScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	scheme.MustRegisterWithAlias(&runtime.Raw{}, rawPrototypeType)
	return scheme
}

func (p *rawPrototypeCredentialPlugin) GetConsumerIdentity(context.Context, runtime.Typed) (runtime.Identity, error) {
	return runtime.Identity{"type": "stub"}, nil
}

func (p *rawPrototypeCredentialPlugin) Resolve(context.Context, runtime.Identity, runtime.Typed) (runtime.Typed, error) {
	return nil, nil
}

type mockCredentialPlugin struct {
	identityCalled bool
	resolveCalled  bool
}

var _ credentials.CredentialPlugin = (*mockCredentialPlugin)(nil)

func (m *mockCredentialPlugin) GetCredentialPluginScheme() *runtime.Scheme {
	return dummytype.Scheme
}

func (m *mockCredentialPlugin) GetConsumerIdentity(_ context.Context, _ runtime.Typed) (runtime.Identity, error) {
	m.identityCalled = true
	return runtime.Identity{"type": "stub"}, nil
}

func (m *mockCredentialPlugin) Resolve(_ context.Context, _ runtime.Identity, _ runtime.Typed) (runtime.Typed, error) {
	m.resolveCalled = true
	return &runtime.Raw{Type: runtime.NewVersionedType(dummyv1.Type, "v1"), Data: []byte(`{"token":"resolved"}`)}, nil
}
