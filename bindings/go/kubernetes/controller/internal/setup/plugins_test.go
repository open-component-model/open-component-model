package setup_test

import (
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocmplugins"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocmplugins/ocmpluginstest"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/setup"
)

// helmDigestProcessor is what the plugin manager of the controller serves on top of the
// plugin set every binary below kubernetes/controller shares.
var helmDigestProcessor = []string{
	"digest-processor Helm *helm/digest.DigestProcessor",
	"digest-processor Helm/v1 *helm/digest.DigestProcessor",
	"digest-processor helm *helm/digest.DigestProcessor",
	"digest-processor helm/v1 *helm/digest.DigestProcessor",
}

// TestPluginSet pins what the controller registers: the plugin set of ocmplugins, which
// is listed in its testdata/plugins.txt, and the Helm digest processor. Credential and
// consumer identity types are part of the comparison, so the Helm digest processor adds
// none the shared set does not know.
func TestPluginSet(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)

	shared, err := ocmplugins.NewPluginManager(t.Context(), nil, logger, ocmplugins.WithTempDir(t.TempDir()))
	require.NoError(t, err)
	want := append(ocmpluginstest.Inventory(t, shared), helmDigestProcessor...)
	slices.Sort(want)

	controller, err := setup.NewPluginManager(t.Context(), nil, logger, setup.WithTempDir(t.TempDir()))
	require.NoError(t, err)
	got := ocmpluginstest.Inventory(t, controller)

	require.Equal(t, want, got, "the plugin set of the controller is:\n%s", strings.Join(got, "\n"))
}
