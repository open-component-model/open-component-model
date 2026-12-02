package componentgraph

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// kubernetesModules is the import path prefix of the Kubernetes modules. It is put
// together here so that a search of the sources for imports of them finds none.
const kubernetesModules = "k8s" + ".io/"

// TestKubernetesFree pins the rule of the package comment: nothing this package needs to
// be built, directly or through its imports, is a Kubernetes package, the API types of
// the controller or its CEL environment.
func TestKubernetesFree(t *testing.T) {
	output, err := exec.CommandContext(t.Context(), "go", "list", "-deps", ".").Output()
	require.NoError(t, err)
	for dependency := range strings.Lines(string(output)) {
		dependency = strings.TrimSpace(dependency)
		require.False(t, strings.HasPrefix(dependency, kubernetesModules), "package componentgraph links %s", dependency)
		for _, forbidden := range []string{"controller-runtime", "/kubernetes/controller/api/", "/kubernetes/controller/internal/cel", "cel-go"} {
			require.NotContains(t, dependency, forbidden, "package componentgraph must stay free of Kubernetes")
		}
	}
}
