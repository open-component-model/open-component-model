package credentialgraph_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	"ocm.software/open-component-model/bindings/go/credentials"
	credentialsv1 "ocm.software/open-component-model/bindings/go/credentials/spec/config/v1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scannerapp/credentialgraph"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

func TestNew(t *testing.T) {
	r := require.New(t)
	var cfg genericv1.Config
	r.NoError(genericv1.Scheme.Decode(strings.NewReader(`
type: generic.config.ocm.software/v1
configurations:
  - type: credentials.config.ocm.software
    consumers:
      - identity:
          type: Example/v1
          hostname: example.org
        credentials:
          - type: Credentials/v1
            properties:
              tenant: blue
`), &cfg))

	graph, err := credentialgraph.New(t.Context(), &cfg)
	r.NoError(err)

	resolved, err := graph.Resolve(t.Context(), ocmruntime.Identity{"type": "Example/v1", "hostname": "example.org"})
	r.NoError(err)
	direct, ok := resolved.(*credentialsv1.DirectCredentials)
	r.True(ok, "got %T", resolved)
	r.Equal(map[string]string{"tenant": "blue"}, direct.Properties)

	_, err = graph.Resolve(t.Context(), ocmruntime.Identity{"type": "Example/v1", "hostname": "other.example.org"})
	r.ErrorIs(err, credentials.ErrNotFound)

	t.Run("without credentials configuration nothing is found", func(t *testing.T) {
		graph, err := credentialgraph.New(t.Context(), &genericv1.Config{})
		require.NoError(t, err)
		_, err = graph.Resolve(t.Context(), ocmruntime.Identity{"type": "Example/v1", "hostname": "example.org"})
		require.ErrorIs(t, err, credentials.ErrNotFound)
	})
}
