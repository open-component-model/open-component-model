package ocmplugins_test

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocmplugins"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocmplugins/ocmpluginstest"
	"ocm.software/open-component-model/bindings/go/oci/repository/provider"
	ociaccessv1 "ocm.software/open-component-model/bindings/go/oci/spec/access/v1"
	ocicachev1alpha1 "ocm.software/open-component-model/bindings/go/oci/spec/config/cache/v1alpha1"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

// configuration decodes a generic configuration made of the given entries.
func configuration(t *testing.T, entries ...string) *genericv1.Config {
	t.Helper()
	var generic genericv1.Config
	document := "type: generic.config.ocm.software/v1\nconfigurations:\n" + strings.Join(entries, "")
	require.NoError(t, genericv1.Scheme.Decode(strings.NewReader(document), &generic), document)
	return &generic
}

func newPluginManager(t *testing.T, cfg *genericv1.Config, opts ...ocmplugins.Option) *manager.PluginManager {
	t.Helper()
	opts = append([]ocmplugins.Option{ocmplugins.WithTempDir(t.TempDir())}, opts...)
	pm, err := ocmplugins.NewPluginManager(t.Context(), cfg, slog.New(slog.DiscardHandler), opts...)
	require.NoError(t, err)
	return pm
}

// TestPluginSet pins what a process without Kubernetes can read: every line of
// testdata/plugins.txt is a type one of the built-in plugins serves. A plugin added to
// or taken from NewPluginManager changes the file; so does a binding that gains a type.
func TestPluginSet(t *testing.T) {
	golden, err := os.ReadFile(filepath.Join("testdata", "plugins.txt"))
	require.NoError(t, err)
	want := strings.Split(strings.TrimSpace(string(golden)), "\n")

	got := ocmpluginstest.Inventory(t, newPluginManager(t, nil))
	require.Equal(t, want, got, "the plugin set changed; the complete list is:\n%s", strings.Join(got, "\n"))

	for _, line := range got {
		require.False(t, strings.HasPrefix(line, "digest-processor ") && strings.Contains(strings.ToLower(line), "helm"),
			"the Helm digest processor links the Kubernetes client and is registered by the controller only: %s", line)
	}
}

// registryRequests is an HTTP server standing in for an OCI registry that has nothing:
// it records the User-Agent of what it is asked.
type registryRequests struct {
	mu         sync.Mutex
	userAgents map[string]int
}

func (r *registryRequests) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	r.userAgents[req.UserAgent()]++
	r.mu.Unlock()
	http.NotFound(w, req)
}

func (r *registryRequests) seen() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	agents := make([]string, 0, len(r.userAgents))
	for agent := range r.userAgents {
		agents = append(agents, agent)
	}
	return agents
}

// TestUserAgent pins who the process says it is when it talks to a registry: for the
// component version repository and for the download of an OCI resource alike.
func TestUserAgent(t *testing.T) {
	tests := []struct {
		name string
		opts []ocmplugins.Option
		want string
	}{
		{name: "the given one", opts: []ocmplugins.Option{ocmplugins.WithUserAgent("ocm-example")}, want: "ocm-example"},
		{name: "the default of the oci binding without one", want: provider.DefaultCreator},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			requests := &registryRequests{userAgents: map[string]int{}}
			registry := httptest.NewServer(requests)
			t.Cleanup(registry.Close)
			address := registry.Listener.Addr().String()

			pm := newPluginManager(t, configuration(t, fmt.Sprintf(
				"  - type: http.config.ocm.software/v1alpha1\n    hosts:\n      %q:\n        plainHTTP: true\n", address)), tc.opts...)

			t.Run("component version repository", func(t *testing.T) {
				specification := &ocmruntime.Raw{
					Type: ocmruntime.NewVersionedType("OCIRepository", "v1"),
					Data: fmt.Appendf(nil, `{"type": "OCIRepository/v1", "baseUrl": "http://%s"}`, address),
				}
				repo, err := pm.ComponentVersionRepositoryRegistry.GetComponentVersionRepository(t.Context(), specification, nil)
				require.NoError(t, err)
				_, err = repo.GetComponentVersion(t.Context(), "example.org/app", "1.0.0")
				require.Error(t, err, "the registry has no component version")
				require.Equal(t, []string{tc.want}, requests.seen())
			})

			t.Run("oci resource", func(t *testing.T) {
				image := &descriptor.Resource{
					ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "image", Version: "1.0.0"}},
					Type:        "ociImage",
					Relation:    descriptor.ExternalRelation,
					Access: &ociaccessv1.OCIImage{
						Type:           ocmruntime.NewVersionedType("OCIImage", "v1"),
						ImageReference: address + "/images/app:1.0.0",
					},
				}
				before := requests.count()
				_, err := pm.ResourcePluginRegistry.DownloadResource(t.Context(), image, nil)
				require.Error(t, err, "the registry has no image")
				require.Greater(t, requests.count(), before, "the download did not ask the registry")
				require.Equal(t, []string{tc.want}, requests.seen())
			})
		})
	}
}

func (r *registryRequests) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	total := 0
	for _, n := range r.userAgents {
		total += n
	}
	return total
}

func TestNewBlobCache(t *testing.T) {
	t.Run("the cache lives below the temporary directory", func(t *testing.T) {
		dir := t.TempDir()
		cache, err := ocmplugins.NewBlobCache(dir, nil)
		require.NoError(t, err)
		require.NotNil(t, cache)
		require.DirExists(t, filepath.Join(dir, "ocm-oci-cas"))

		// A plugin manager takes it.
		newPluginManager(t, nil, ocmplugins.WithBlobCache(cache))
	})

	t.Run("with a cache configuration", func(t *testing.T) {
		cache, err := ocmplugins.NewBlobCache(t.TempDir(), &ocicachev1alpha1.Config{RemotePolicy: ocicachev1alpha1.RemotePolicyAlways})
		require.NoError(t, err)
		require.NotNil(t, cache)
	})
}

// kubernetesModules is the import path prefix of the Kubernetes modules. It is put
// together here so that a search of the sources for imports of them finds none.
const kubernetesModules = "k8s" + ".io/"

// TestKubernetesFree pins the rule of the package comment: nothing this package needs to
// be built, directly or through its imports, is a Kubernetes package or a package of
// Helm.
func TestKubernetesFree(t *testing.T) {
	output, err := exec.CommandContext(t.Context(), "go", "list", "-deps", ".").Output()
	require.NoError(t, err)
	for dependency := range strings.Lines(string(output)) {
		dependency = strings.TrimSpace(dependency)
		// sigs.k8s.io/yaml, the YAML decoder of the configuration scheme, is no part of Kubernetes.
		require.False(t, strings.HasPrefix(dependency, kubernetesModules), "package ocmplugins links %s", dependency)
		for _, forbidden := range []string{"controller-runtime", "helm.sh/"} {
			require.NotContains(t, dependency, forbidden, "package ocmplugins must stay free of Kubernetes")
		}
	}
}
