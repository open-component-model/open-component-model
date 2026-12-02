package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

// TestRegistryRequestsNameTheService pins that the plugins of the service tell a
// registry who is asking: the User-Agent of the service, not the one of the controller
// whose plugin set it shares.
func TestRegistryRequestsNameTheService(t *testing.T) {
	var mu sync.Mutex
	userAgents := map[string]int{}
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		userAgents[req.UserAgent()]++
		mu.Unlock()
		http.NotFound(w, req)
	}))
	t.Cleanup(registry.Close)
	address := registry.Listener.Addr().String()

	var cfg genericv1.Config
	require.NoError(t, genericv1.Scheme.Decode(strings.NewReader(fmt.Sprintf(
		"type: generic.config.ocm.software/v1\nconfigurations:\n"+
			"  - type: http.config.ocm.software/v1alpha1\n    hosts:\n      %q:\n        plainHTTP: true\n", address)), &cfg))

	env := &Environment{Config: &cfg, TempDir: t.TempDir()}
	require.NoError(t, env.plugins(t.Context()))
	t.Cleanup(func() { require.NoError(t, env.Close()) })
	require.NotNil(t, env.Credentials)

	repo, err := env.Plugins.ComponentVersionRepositoryRegistry.GetComponentVersionRepository(t.Context(), &ocmruntime.Raw{
		Type: ocmruntime.NewVersionedType("OCIRepository", "v1"),
		Data: fmt.Appendf(nil, `{"type": "OCIRepository/v1", "baseUrl": "http://%s"}`, address),
	}, nil)
	require.NoError(t, err)
	_, err = repo.GetComponentVersion(t.Context(), "example.org/app", "1.0.0")
	require.Error(t, err, "the registry has no component version")

	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, map[string]int{UserAgent: userAgents[UserAgent]}, userAgents)
	require.Positive(t, userAgents[UserAgent], "the registry was not asked")
}
