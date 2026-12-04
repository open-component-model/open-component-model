package dispatch

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/telemetry"
	"ocm.software/open-component-model/bindings/go/scan"
)

// stored is a stored SBOM of a source with the given number of components; a negative
// number stands for an SBOM that is not counted.
func stored(source, platform string, components int) store.StoredSBOM {
	sbom := store.StoredSBOM{
		Source: source, Platform: platform,
		SBOM: scan.SBOM{Format: scan.SBOMFormatCycloneDX, Document: []byte(`{"bomFormat":"CycloneDX","components":[]}`)},
	}
	if components >= 0 {
		sbom.Components = &components
	}
	return sbom
}

func TestHollow(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		stored []store.StoredSBOM
		want   bool
	}{
		"an inventory of nothing":                   {[]store.StoredSBOM{stored("trivy", "", 0)}, true},
		"of nothing on every platform":              {[]store.StoredSBOM{stored("trivy", "linux/amd64", 0), stored("trivy", "linux/arm64", 0)}, true},
		"an inventory with components":              {[]store.StoredSBOM{stored("trivy", "", 134)}, false},
		"one platform holds something":              {[]store.StoredSBOM{stored("trivy", "linux/amd64", 0), stored("trivy", "linux/arm64", 3)}, false},
		"an inventory that is not counted":          {[]store.StoredSBOM{stored("trivy", "", -1)}, false},
		"one platform is not counted":               {[]store.StoredSBOM{stored("trivy", "linux/amd64", 0), stored("trivy", "linux/arm64", -1)}, false},
		"sboms that came with the artifact":         {[]store.StoredSBOM{stored(store.SourceOCM, "", 0)}, false},
		"the inventory of another scanner":          {[]store.StoredSBOM{stored("grype", "", 0)}, false},
		"no inventory at all":                       {nil, false},
		"an inventory of nothing, by a longer name": {[]store.StoredSBOM{stored("trivy-nightly", "", 0)}, false},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, hollow(tt.stored, "trivy"))
		})
	}
}

func TestSBOMTargetNotesTheSizeOfTheInventory(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		stored []store.StoredSBOM
		want   *int
	}{
		"the sum over the platforms":       {[]store.StoredSBOM{stored("trivy", "linux/amd64", 134), stored("trivy", "linux/arm64", 130)}, new(264)},
		"zero is a size":                   {[]store.StoredSBOM{stored("trivy", "", 0)}, new(0)},
		"unknown when one is not counted":  {[]store.StoredSBOM{stored("trivy", "linux/amd64", 134), stored("trivy", "linux/arm64", -1)}, nil},
		"unknown when nothing is counted":  {[]store.StoredSBOM{stored(store.SourceOCM, "", -1)}, nil},
		"of whatever source the sboms are": {[]store.StoredSBOM{stored(store.SourceOCM, "", 7)}, new(7)},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := &run{task: &store.Task{Digest: "sha256:1"}}
			target, err := sbomTarget(r, tt.stored)
			require.NoError(t, err)
			assert.Equal(t, scan.TargetKindSBOM, target.Kind)
			require.Len(t, target.Parts, len(tt.stored))
			for i := range tt.stored {
				assert.Equal(t, tt.stored[i].Platform, target.Parts[i].Platform)
			}
			assert.Equal(t, tt.want, r.inventory)
		})
	}

	_, err := sbomTarget(&run{task: &store.Task{Digest: "sha256:1"}}, []store.StoredSBOM{{Source: "trivy", SBOM: scan.SBOM{Format: "plist", Document: []byte("x")}}})
	require.ErrorContains(t, err, `stored sbom of artifact sha256:1 from "trivy"`)
}

// TestKept pins what a task keeps while it waits for a scan its scanner accepted, and
// that the run that reads the report knows from it what the task was when the scan was
// requested: content can be asked of a match task while it waits.
func TestKept(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		run  *run
		want map[string]string
	}{
		"a match":   {&run{ran: store.TaskMatch}, map[string]string{"kind": "match"}},
		"a content": {&run{ran: store.TaskContent}, map[string]string{"kind": "content"}},
		"a content whose scanner fetches itself": {
			&run{ran: store.TaskContent, fetch: &fetched{reference: true, reason: telemetry.ReasonEligible}},
			map[string]string{"kind": "content", DetailFetch: telemetry.FetchReference},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			details := kept(tt.run)
			var members map[string]string
			require.NoError(t, json.Unmarshal(details, &members))
			assert.Equal(t, tt.want, members)

			// The task is a content task by the time the report is read.
			assert.Equal(t, tt.run.ran, ranKept(details, store.TaskContent))
			assert.Equal(t, tt.run.fetch != nil, fetchKept(details) != nil, "what was decided about fetching is kept beside it")
		})
	}

	// A task that was parked before the kind was kept, or that kept something else, is
	// worked on as what it was claimed as.
	for _, details := range []string{``, `null`, `{}`, `{"fetch":"reference"}`, `{"kind":"resolve"}`, `{"kind":7}`, `[]`} {
		assert.Equal(t, store.TaskMatch, ranKept([]byte(details), store.TaskMatch), details)
		assert.Equal(t, store.TaskContent, ranKept([]byte(details), store.TaskContent), details)
	}
}
