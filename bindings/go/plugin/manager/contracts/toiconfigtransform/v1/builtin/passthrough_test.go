package builtin

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	v1 "ocm.software/open-component-model/bindings/go/plugin/manager/contracts/toiconfigtransform/v1"
	"ocm.software/open-component-model/bindings/go/plugin/manager/types"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// TestPassThroughReturnsUserInputUnchanged proves the stub plumbing against the SAME
// local-file Location mechanism the real code uses: a materialized local file is passed
// as the user input and returned unchanged as the transformed parameters, ignoring
// credentials, transform resources, and metadata.
func TestPassThroughReturnsUserInputUnchanged(t *testing.T) {
	r := require.New(t)

	// Materialize a real local file, as OCM would before calling the plugin.
	dir := t.TempDir()
	userInputPath := filepath.Join(dir, "parameters")
	r.NoError(os.WriteFile(userInputPath, []byte("config:\n  setup:\n    mcpName: m\n"), 0o600))

	userInput := types.Location{LocationType: types.LocationTypeLocalFile, Value: userInputPath}

	pt := New()
	resp, err := pt.TransformConfig(t.Context(), &v1.TransformConfigRequest[runtime.Typed]{
		UserInput: v1.TransformInput{Location: userInput},
		TransformResources: []v1.TransformInput{
			{
				Location:     types.Location{LocationType: types.LocationTypeLocalFile, Value: filepath.Join(dir, "ignored-lib")},
				Identity:     runtime.Identity{"name": "toi-package-library"},
				ResourceType: "file",
			},
		},
	}, nil)

	r.NoError(err)
	r.Equal(userInput, resp.Location)
	r.Equal(types.LocationTypeLocalFile, resp.Location.LocationType)
}

// TestPassThroughPingAndIdentity covers the base-plugin surface of the stub.
func TestPassThroughPingAndIdentity(t *testing.T) {
	r := require.New(t)

	pt := New()
	r.NoError(pt.Ping(t.Context()))

	id, err := pt.GetIdentity(t.Context(), &v1.GetIdentityRequest[runtime.Typed]{})
	r.NoError(err)
	r.Empty(id.Identity)
}
