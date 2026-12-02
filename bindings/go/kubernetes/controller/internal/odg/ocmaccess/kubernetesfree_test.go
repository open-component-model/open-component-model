package ocmaccess_test

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// kubernetesModules is the import path prefix of the Kubernetes modules. It is put
// together here so that a search of the sources for imports of them finds none.
const kubernetesModules = "k8s" + ".io/"

// TestKubernetesFree pins that reading component versions links no Kubernetes package:
// the service uses no Kubernetes API, and the API types of the controller or its CEL
// environment imported on the way would add several hundred packages to the binary.
func TestKubernetesFree(t *testing.T) {
	output, err := exec.CommandContext(t.Context(), "go", "list", "-deps", ".").Output()
	require.NoError(t, err)
	for dependency := range strings.Lines(string(output)) {
		dependency = strings.TrimSpace(dependency)
		// sigs.k8s.io/yaml, the YAML decoder of the configuration scheme, is no part of Kubernetes.
		require.False(t, strings.HasPrefix(dependency, kubernetesModules), "package ocmaccess links %s", dependency)
		require.NotContains(t, dependency, "controller-runtime", "package ocmaccess links %s", dependency)
	}
}
