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

func TestOrderConsumersWarnsAboutLaterDuplicates(t *testing.T) {
	r := require.New(t)

	var logs bytes.Buffer
	defaultLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(defaultLogger) })

	id := runtime.Identity{runtime.IdentityAttributeType: "OCIRegistry", runtime.IdentityAttributeHostname: "ghcr.io"}
	other := runtime.Identity{runtime.IdentityAttributeType: "OCIRegistry", runtime.IdentityAttributeHostname: "quay.io"}
	creds := []runtime.Typed{&v1.DirectCredentials{Type: runtime.NewVersionedType(v1.CredentialsType, v1.Version)}}

	g := &Graph{syncedDag: newSyncedDag()}
	consumers := orderConsumers(t.Context(), g, &cfgRuntime.Config{Consumers: []cfgRuntime.Consumer{
		// The same identity twice in one entry is not a conflict.
		{Identities: []runtime.Identity{id, id}, Credentials: creds},
		{Identities: []runtime.Identity{other, id}, Credentials: creds},
	}})

	r.Len(consumers, 2)
	r.Equal([]runtime.Identity{id}, consumers[0].identities)
	r.Equal([]runtime.Identity{other}, consumers[1].identities, "the later duplicate must be dropped")
	r.Equal(1, strings.Count(logs.String(), "level=WARN"))
	r.Contains(logs.String(), "configured more than once")
	r.Contains(logs.String(), "first=0 ignored=1")
}
