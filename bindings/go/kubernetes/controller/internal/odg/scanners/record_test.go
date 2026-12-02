package scanners_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scanners"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// recorder keeps what the registry hands it, as the store of the service does.
type recorder struct {
	mu       sync.Mutex
	declared map[string][]scan.Capabilities
	err      error
}

func (r *recorder) RecordScannerDeclaration(_ context.Context, scanner string, declared scan.Capabilities) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.declared == nil {
		r.declared = map[string][]scan.Capabilities{}
	}
	r.declared[scanner] = append(r.declared[scanner], declared)
	return r.err
}

func (r *recorder) of(scanner string) []scan.Capabilities {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]scan.Capabilities(nil), r.declared[scanner]...)
}

// TestRegistryRecordsWhatScannersDeclare pins what the registry hands a recorder: every
// answer of a scanner, and nothing for a scanner that does not answer. The registry
// itself never learns anything from a record: a scanner that has not answered this
// process is not selected for a scan, whatever is recorded for it.
func TestRegistryRecordsWhatScannersDeclare(t *testing.T) {
	trivy := newStub("trivy")
	trivy.set(func(c *scan.Capabilities) {
		c.ResourceTypes = []string{"ociImage"}
		c.TargetKinds = []scan.TargetKind{scan.TargetKindOCILayout, scan.TargetKindSBOM}
	}, nil)
	trivyService := serveScanner(t, trivy)
	hc, err := scanners.NewHTTPClient(configuration(t, trivyService.trusting(t)))
	require.NoError(t, err)
	registry, err := scanners.New(scanConfig(t, entry("trivy", trivyService.URL), entry("gone", "http://127.0.0.1:1")), hc)
	require.NoError(t, err)
	ctx := t.Context()

	kept, failing := &recorder{}, &recorder{err: errors.New("the database is not reachable")}
	registry.RecordDeclarations(nil)
	registry.RecordDeclarations(failing)
	registry.RecordDeclarations(kept)
	registry.RecordDeclarations(kept)

	status, ok := registry.Poll(ctx, "trivy")
	require.True(t, ok)
	require.True(t, status.Healthy, status.LastError)
	recorded := kept.of("trivy")
	require.Len(t, recorded, 1, "a recorder that is registered twice is handed an answer once")
	assert.Equal(t, "1.0.0", recorded[0].Version)
	assert.Equal(t, []scan.FindingType{scan.FindingTypeVulnerability}, recorded[0].FindingTypes)
	assert.Equal(t, []string{"ociImage"}, recorded[0].ResourceTypes)
	assert.Equal(t, []scan.TargetKind{scan.TargetKindOCILayout, scan.TargetKindSBOM}, recorded[0].TargetKinds)
	assert.Len(t, failing.of("trivy"), 1, "a recorder that fails does not keep the others from being handed the answer")

	t.Run("every answer is handed on, so that a record that was lost is written again", func(t *testing.T) {
		_, ok := registry.Poll(ctx, "trivy")
		require.True(t, ok)
		assert.Len(t, kept.of("trivy"), 2)
	})

	t.Run("a changed declaration is handed on as it is", func(t *testing.T) {
		trivy.set(func(c *scan.Capabilities) { c.Version = "1.1.0" }, nil)
		_, ok := registry.Poll(ctx, "trivy")
		require.True(t, ok)
		recorded := kept.of("trivy")
		assert.Equal(t, "1.1.0", recorded[len(recorded)-1].Version)
	})

	t.Run("a scanner that does not answer declares nothing", func(t *testing.T) {
		before := len(kept.of("trivy"))
		trivy.set(nil, errors.New("starting"))
		status, ok := registry.Poll(ctx, "trivy")
		require.True(t, ok)
		require.False(t, status.Healthy)
		assert.Len(t, kept.of("trivy"), before)

		status, ok = registry.Poll(ctx, "gone")
		require.True(t, ok)
		require.False(t, status.Healthy)
		assert.Empty(t, kept.of("gone"))
	})

	t.Run("nothing is selected on what is recorded", func(t *testing.T) {
		policy, err := triage.NewPolicy(triage.DefaultConfig(), nil)
		require.NoError(t, err)
		// A registry of a process that starts while the scanner is down, with a
		// recorder that holds what the scanner declared to another process.
		restarted, err := scanners.New(scanConfig(t, entry("trivy", "http://127.0.0.1:1")), hc)
		require.NoError(t, err)
		restarted.RecordDeclarations(kept)
		status, ok := restarted.Poll(ctx, "trivy")
		require.True(t, ok)
		require.False(t, status.Known())
		assert.Empty(t, status.Capabilities.FindingTypes)
		selected, err := restarted.Select(scan.Resource{Name: "img", Type: "ociImage"}, policy, nil)
		require.NoError(t, err)
		assert.Empty(t, selected, "a scanner that has not answered this process is not asked about a resource")
	})
}
