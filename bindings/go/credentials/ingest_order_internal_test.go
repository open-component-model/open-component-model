package credentials

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	cfgRuntime "ocm.software/open-component-model/bindings/go/credentials/spec/config/runtime"
	v1 "ocm.software/open-component-model/bindings/go/credentials/spec/config/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
)

func TestCanonicalConsumersKeepEachIdentityOnItsFirstEntry(t *testing.T) {
	r := require.New(t)

	id := runtime.Identity{runtime.IdentityAttributeType: "OCIRegistry", runtime.IdentityAttributeHostname: "ghcr.io"}
	other := runtime.Identity{runtime.IdentityAttributeType: "OCIRegistry", runtime.IdentityAttributeHostname: "quay.io"}
	creds := []runtime.Typed{&v1.DirectCredentials{Type: runtime.NewVersionedType(v1.CredentialsType, v1.Version)}}

	g := &Graph{syncedDag: newSyncedDag()}
	consumers := canonicalConsumers(t.Context(), g, &cfgRuntime.Config{Consumers: []cfgRuntime.Consumer{
		// The same identity twice in one entry collapses into one.
		{Identities: []runtime.Identity{id, id}, Credentials: creds},
		{Identities: []runtime.Identity{other, id}, Credentials: creds},
	}})

	r.Len(consumers, 2)
	r.Equal([]runtime.Identity{id}, consumers[0].identities)
	r.Equal([]runtime.Identity{other}, consumers[1].identities, "the later duplicate must be dropped")
}

func TestIngestWarnsAboutShadowedConsumers(t *testing.T) {
	credsType := runtime.NewVersionedType(v1.CredentialsType, v1.Version)
	entry := func(attrs ...string) cfgRuntime.Consumer {
		id := runtime.Identity{runtime.IdentityAttributeType: "OCIRegistry", runtime.IdentityAttributeHostname: "ghcr.io"}
		for i := 0; i+1 < len(attrs); i += 2 {
			id[attrs[i]] = attrs[i+1]
		}
		return cfgRuntime.Consumer{
			Identities:  []runtime.Identity{id},
			Credentials: []runtime.Typed{&v1.DirectCredentials{Type: credsType, Properties: map[string]string{"username": "u"}}},
		}
	}
	hostOnly := entry()
	orgGlob := entry(runtime.IdentityAttributePath, "my-org/*")
	orgDeep := entry(runtime.IdentityAttributePath, "my-org/**")
	teamGlob := entry(runtime.IdentityAttributePath, "my-org/team/*")
	port443 := entry(runtime.IdentityAttributePort, "443")

	for _, tc := range []struct {
		name      string
		consumers []cfgRuntime.Consumer
		shadowed  int
	}{
		{"catch-all before path entry", []cfgRuntime.Consumer{hostOnly, orgGlob}, 1},
		{"path entry before catch-all", []cfgRuntime.Consumer{orgGlob, hostOnly}, 0},
		{"catch-all before port entry", []cfgRuntime.Consumer{hostOnly, port443}, 1},
		{"any-depth glob before nested glob", []cfgRuntime.Consumer{orgDeep, teamGlob}, 1},
		{"single-segment glob before nested glob", []cfgRuntime.Consumer{orgGlob, teamGlob}, 0},
		{"one report per shadowed identity", []cfgRuntime.Consumer{hostOnly, orgDeep, teamGlob}, 2},
		// Identities of one entry are alternatives for the same credentials, not
		// competing entries.
		{"identities of the same entry", []cfgRuntime.Consumer{{
			Identities:  append(hostOnly.Identities, orgGlob.Identities...),
			Credentials: hostOnly.Credentials,
		}}, 0},
		// A duplicate identity is dropped from the later entry, so it is not reported
		// as shadowed on top of that.
		{"duplicate identity", []cfgRuntime.Consumer{hostOnly, hostOnly}, 0},
		// An entry without credentials is not part of the lookup, so it hides nothing.
		{"entry without credentials before path entry", []cfgRuntime.Consumer{{Identities: hostOnly.Identities}, orgGlob}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			var logs bytes.Buffer
			defaultLogger := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(defaultLogger) })

			_, err := ToGraph(t.Context(), &cfgRuntime.Config{Consumers: tc.consumers}, Options{})
			r.NoError(err)
			r.Equal(tc.shadowed, strings.Count(logs.String(), "is shadowed by an earlier entry"), logs.String())
		})
	}
}
