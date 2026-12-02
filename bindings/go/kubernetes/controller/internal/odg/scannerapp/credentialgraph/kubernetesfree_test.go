package credentialgraph_test

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// kubernetesModules is the import path prefix of the Kubernetes modules. It is put
// together here so that a search of the sources for imports of them finds none.
const kubernetesModules = "k8s" + ".io/"

// TestKubernetesFree pins that a scanner binary with a secret links no Kubernetes
// package: it is a plain HTTP service, and a package of the controller imported on the
// way to its credential graph would add several hundred packages and tens of megabytes
// to it.
func TestKubernetesFree(t *testing.T) {
	output, err := exec.CommandContext(t.Context(), "go", "list", "-deps", ".").Output()
	require.NoError(t, err)
	for dependency := range strings.Lines(string(output)) {
		dependency = strings.TrimSpace(dependency)
		// sigs.k8s.io/yaml, the YAML decoder of the configuration scheme, is no part of Kubernetes.
		require.False(t, strings.HasPrefix(dependency, kubernetesModules), "package credentialgraph links %s", dependency)
		require.NotContains(t, dependency, "controller-runtime", "package credentialgraph links %s", dependency)
	}
}
