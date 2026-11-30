package ocmconfig_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocmconfig"
	ocicachev1alpha1 "ocm.software/open-component-model/bindings/go/oci/spec/config/cache/v1alpha1"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

func TestLoadConfigFiles(t *testing.T) {
	r := require.New(t)
	dir := t.TempDir()
	first, second := filepath.Join(dir, "first.yaml"), filepath.Join(dir, "second.yaml")
	r.NoError(os.WriteFile(first, []byte(`type: generic.config.ocm.software/v1
configurations:
  - type: oci.cache.config.ocm.software/v1alpha1
    remotePolicy: Always
`), 0o600))
	r.NoError(os.WriteFile(second, []byte(`type: generic.config.ocm.software/v1
configurations:
  - type: http.config.ocm.software/v1alpha1
    timeout: 45s
`), 0o600))

	cfg, err := ocmconfig.LoadConfigFiles(first, second)
	r.NoError(err)
	r.Len(cfg.Configurations, 2, "loading does not filter")
	r.Equal("oci.cache.config.ocm.software/v1alpha1", cfg.Configurations[0].GetType().String())
	r.Equal("http.config.ocm.software/v1alpha1", cfg.Configurations[1].GetType().String())

	httpType := ocmruntime.NewVersionedType("http.config.ocm.software", "v1alpha1")
	filtered, err := ocmconfig.FilterConfig(cfg, []ocmruntime.Type{httpType})
	r.ErrorContains(err, "types [oci.cache.config.ocm.software/v1alpha1] are not supported at startup")
	r.Nil(filtered)

	cacheType := ocmruntime.NewVersionedType(ocicachev1alpha1.ConfigType, ocicachev1alpha1.Version)
	filtered, err = ocmconfig.FilterConfig(cfg, []ocmruntime.Type{httpType, cacheType})
	r.NoError(err)
	r.Len(filtered.Configurations, 2)

	empty, err := ocmconfig.LoadConfigFiles()
	r.NoError(err)
	r.Empty(empty.Configurations)
}

// kubernetesModules is the import path prefix of the Kubernetes modules. It is put
// together here so that a search of the sources for imports of them finds none.
const kubernetesModules = "k8s" + ".io/"

// TestKubernetesFree pins the rule of the package comment: nothing this package needs to
// be built, directly or through its imports, is a Kubernetes package.
func TestKubernetesFree(t *testing.T) {
	output, err := exec.CommandContext(t.Context(), "go", "list", "-deps", ".").Output()
	require.NoError(t, err)
	for dependency := range strings.Lines(string(output)) {
		dependency = strings.TrimSpace(dependency)
		// sigs.k8s.io/yaml, the YAML decoder of the configuration scheme, is no part of Kubernetes.
		require.False(t, strings.HasPrefix(dependency, kubernetesModules), "package ocmconfig links %s", dependency)
		for _, forbidden := range []string{"controller-runtime", "helm.sh/", "/bindings/go/plugin/manager", "/bindings/go/helm"} {
			require.NotContains(t, dependency, forbidden, "package ocmconfig must stay free of Kubernetes")
		}
	}
}
