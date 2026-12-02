package plan_test

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scanners"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scheduler/plan"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

func TestDecode(t *testing.T) {
	t.Run("a spec with only what is required has every default", func(t *testing.T) {
		spec, err := plan.Decode([]byte(`{"repository": {"type": "OCIRepository/v1", "baseUrl": "ghcr.io"}, "component": "example.org/app"}`))
		require.NoError(t, err)
		assert.Equal(t, "example.org/app", spec.Component)
		assert.JSONEq(t, `{"type": "OCIRepository/v1", "baseUrl": "ghcr.io"}`, string(spec.Repository))
		assert.True(t, spec.Recursive, "a policy covers what its component references unless it says otherwise")
		assert.False(t, spec.Suspended)
		assert.Equal(t, scan.ModeBinary, spec.Mode, "the default mode is the content")
		assert.Zero(t, spec.Interval)
		assert.Zero(t, spec.RescanInterval)
		assert.Empty(t, spec.Scanners)
	})

	t.Run("every member is read", func(t *testing.T) {
		spec, err := plan.Decode([]byte(`{
			"repository": {"type": "oci", "baseUrl": "registry.example"},
			"component": "example.org/app",
			"versions": {"constraint": ">=1.0.0", "latest": 3, "released_after": "2026-01-02T03:04:05Z"},
			"resources": {"types": ["ociImage"], "names": ["img"], "identities": [{"name": "img", "architecture": "amd64"}]},
			"recursive": false,
			"scanners": ["trivy", "license"],
			"mode": "sbom_with_binary_fallback",
			"interval": "90m",
			"rescan_interval": "24h",
			"suspend": true
		}`))
		require.NoError(t, err)
		assert.False(t, spec.Recursive)
		assert.True(t, spec.Suspended)
		assert.Equal(t, scan.ModeSBOMWithBinaryFallback, spec.Mode)
		assert.Equal(t, 90*time.Minute, spec.Interval, "interval is how often the policy is expanded")
		assert.Equal(t, 24*time.Hour, spec.RescanInterval, "rescan_interval is how often its artifacts are scanned again")
		assert.Equal(t, []string{"trivy", "license"}, spec.Scanners)
		assert.Equal(t, ">=1.0.0", spec.Versions.Constraint)
		require.NotNil(t, spec.Versions.Latest)
		assert.Equal(t, 3, *spec.Versions.Latest)
		require.NotNil(t, spec.Versions.ReleasedAfter)
		assert.Equal(t, time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), spec.Versions.ReleasedAfter.UTC())
		assert.Equal(t, []string{"ociImage"}, spec.Resources.Types)
		assert.Equal(t, []map[string]string{{"name": "img", "architecture": "amd64"}}, spec.Resources.Identities)
	})

	for name, tc := range map[string]struct {
		spec, want string
	}{
		"no document":            {`not json`, "invalid scan policy spec"},
		"no component":           {`{"repository": {"type": "oci"}}`, "component is empty"},
		"no repository":          {`{"component": "example.org/app"}`, "repository is empty"},
		"an unknown mode":        {`{"repository": {}, "component": "c", "mode": "fast"}`, `mode: unknown scan mode "fast"`},
		"an unreadable interval": {`{"repository": {}, "component": "c", "rescan_interval": "daily"}`, "rescan_interval:"},
		"a negative interval":    {`{"repository": {}, "component": "c", "interval": "-1h"}`, `interval: "-1h" is not a duration`},
		"a zero without unit":    {`{"repository": {}, "component": "c", "interval": "0"}`, `interval: "0" is not a duration`},
		"no version at all":      {`{"repository": {}, "component": "c", "versions": {"latest": 0}}`, "versions.latest is 0"},
	} {
		t.Run("a spec with "+name+" is refused", func(t *testing.T) {
			_, err := plan.Decode([]byte(tc.spec))
			require.ErrorContains(t, err, tc.want)
		})
	}
}

// registry is the part of the scanner registry planning asks.
type registry struct {
	selected []string
	err      error
	resync   map[string]time.Duration
	// sbomFrom names, per scanner, the scanner whose SBOMs it reads.
	sbomFrom map[string]string
	// version is the version each scanner reports now; none for a scanner that never
	// answered.
	version map[string]string
	// asked records the scanners the policy asked for.
	asked []string
}

func (r *registry) Status(name string) (scanners.Status, bool) {
	return scanners.Status{Capabilities: scan.Capabilities{Name: name, Version: r.version[name]}}, true
}

// TestParseDuration pins the one reading of a duration of the contract: what the
// pattern of the schema matches, and nothing else that time.ParseDuration would read.
func TestParseDuration(t *testing.T) {
	for text, want := range map[string]time.Duration{
		"90m": 90 * time.Minute, "24h": 24 * time.Hour, "1h30m": 90 * time.Minute, "0s": 0, "1.5h": 90 * time.Minute, "250ms": 250 * time.Millisecond,
	} {
		got, err := plan.ParseDuration(text)
		require.NoError(t, err, text)
		assert.Equal(t, want, got, text)
	}
	for _, text := range []string{"", "0", "-1h", "+1h", "1", "h", ".5h", "1.h", "1d", "1h ", " 1h", "daily"} {
		_, err := plan.ParseDuration(text)
		require.ErrorContains(t, err, "is not a duration", text)
	}
	_, err := plan.ParseDuration("99999999999999h")
	require.ErrorContains(t, err, "not a duration the service can hold")
}

func (r *registry) Select(_ scan.Resource, _ triage.Policy, requested []string) ([]string, error) {
	r.asked = requested
	return r.selected, r.err
}

func (r *registry) Get(name string) (scanners.Scanner, bool) {
	return scanners.Scanner{Name: name, ResyncInterval: r.resync[name], SBOMFrom: r.sbomFrom[name]}, true
}

func TestArtifactTasks(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) *time.Time {
		at := now.Add(-d)
		return &at
	}
	const artifact = int64(7)
	resource := scan.Resource{ComponentName: "example.org/app", ComponentVersion: "1.0.0", Name: "img", Type: "ociImage"}
	content := func(scanner string) store.NewTask {
		return store.NewTask{
			Kind: store.TaskContent, Scanner: scanner, ArtifactID: artifact, Mode: scan.ModeSBOM, ModeOfPolicy: true,
			Priority: store.PriorityHigh, Cause: store.CauseExpansion,
		}
	}
	resync := func(scanner string) store.NewTask {
		return store.NewTask{Kind: store.TaskMatch, Scanner: scanner, ArtifactID: artifact, Priority: store.PriorityLow, Cause: store.CauseResync}
	}

	for name, tc := range map[string]struct {
		selected []string
		resync   map[string]time.Duration
		sbomFrom map[string]string
		version  map[string]string
		interval time.Duration
		states   []store.ArtifactScan
		want     []store.NewTask
	}{
		"a scanner that never scanned the artifact scans its content": {
			selected: []string{"trivy"},
			want:     []store.NewTask{content("trivy")},
		},
		"a scan that failed is no success, but the content is not asked for again right away": {
			selected: []string{"trivy"},
			states:   []store.ArtifactScan{{ArtifactID: artifact, Scanner: "trivy", Status: store.ScanFailed, FinishedAt: *ago(23 * time.Hour)}},
		},
		"nor after a scan that was skipped": {
			selected: []string{"trivy"},
			states:   []store.ArtifactScan{{ArtifactID: artifact, Scanner: "trivy", Status: store.ScanSkipped, FinishedAt: *ago(time.Minute)}},
		},
		"a day after a scan failed or was skipped the content is asked for again": {
			selected: []string{"grype", "trivy"},
			states: []store.ArtifactScan{
				{ArtifactID: artifact, Scanner: "grype", Status: store.ScanSkipped, FinishedAt: *ago(24 * time.Hour)},
				{ArtifactID: artifact, Scanner: "trivy", Status: store.ScanFailed, FinishedAt: *ago(25 * time.Hour)},
			},
			want: []store.NewTask{content("grype"), content("trivy")},
		},
		"the resync interval of the scanner says when instead": {
			selected: []string{"blackduck", "trivy"},
			resync:   map[string]time.Duration{"blackduck": time.Hour, "trivy": 48 * time.Hour},
			states: []store.ArtifactScan{
				{ArtifactID: artifact, Scanner: "blackduck", Status: store.ScanSkipped, FinishedAt: *ago(2 * time.Hour)},
				{ArtifactID: artifact, Scanner: "trivy", Status: store.ScanFailed, FinishedAt: *ago(25 * time.Hour)},
			},
			want: []store.NewTask{content("blackduck")},
		},
		"and the rescan interval of the policy before that": {
			selected: []string{"blackduck", "trivy"},
			resync:   map[string]time.Duration{"blackduck": time.Hour},
			interval: 6 * time.Hour,
			states: []store.ArtifactScan{
				{ArtifactID: artifact, Scanner: "blackduck", Status: store.ScanSkipped, FinishedAt: *ago(2 * time.Hour)},
				{ArtifactID: artifact, Scanner: "trivy", Status: store.ScanFailed, FinishedAt: *ago(7 * time.Hour)},
			},
			want: []store.NewTask{content("trivy")},
		},
		"a scan that failed after one that succeeded is the business of the next wave or resync": {
			selected: []string{"trivy"},
			states: []store.ArtifactScan{
				{ArtifactID: artifact, Scanner: "trivy", Status: store.ScanFailed, FinishedAt: *ago(48 * time.Hour), SucceededAt: ago(72 * time.Hour)},
			},
		},
		"a scanner that was skipped for want of the SBOMs of another is asked again once that one has scanned": {
			selected: []string{"grype", "license"},
			sbomFrom: map[string]string{"grype": "trivy", "license": "trivy"},
			states: []store.ArtifactScan{
				{ArtifactID: artifact, Scanner: "grype", Status: store.ScanSkipped, FinishedAt: *ago(2 * time.Hour)},
				// Skipped after the other scanner had scanned: for another reason.
				{ArtifactID: artifact, Scanner: "license", Status: store.ScanSkipped, FinishedAt: *ago(30 * time.Minute)},
				{ArtifactID: artifact, Scanner: "trivy", Status: store.ScanSucceeded, FinishedAt: *ago(time.Hour), SucceededAt: ago(time.Hour)},
			},
			want: []store.NewTask{content("grype")},
		},
		"and not while that one has not": {
			selected: []string{"grype"},
			sbomFrom: map[string]string{"grype": "trivy"},
			states: []store.ArtifactScan{
				{ArtifactID: artifact, Scanner: "grype", Status: store.ScanSkipped, FinishedAt: *ago(2 * time.Hour)},
				{ArtifactID: artifact, Scanner: "trivy", Status: store.ScanFailed, FinishedAt: *ago(time.Hour)},
			},
		},
		"the state of another artifact or scanner does not count": {
			selected: []string{"trivy"},
			states: []store.ArtifactScan{
				{ArtifactID: artifact + 1, Scanner: "trivy", SucceededAt: ago(time.Minute)},
				{ArtifactID: artifact, Scanner: "grype", SucceededAt: ago(time.Minute)},
			},
			want: []store.NewTask{content("trivy")},
		},
		"a scanner that reports another version than the one that skipped or failed is asked again at once": {
			selected: []string{"grype", "trivy"},
			version:  map[string]string{"grype": "0.123.0", "trivy": "0.77.0"},
			states: []store.ArtifactScan{
				{ArtifactID: artifact, Scanner: "grype", Status: store.ScanSkipped, FinishedAt: *ago(time.Minute), ScannerVersion: "0.122.1"},
				{ArtifactID: artifact, Scanner: "trivy", Status: store.ScanFailed, FinishedAt: *ago(time.Minute), ScannerVersion: "0.76.2"},
			},
			want: []store.NewTask{content("grype"), content("trivy")},
		},
		"and not one that reports the same version, or none, or whose last scan recorded none": {
			selected: []string{"blackduck", "grype", "trivy"},
			version:  map[string]string{"grype": "0.122.1", "trivy": "0.77.0"},
			states: []store.ArtifactScan{
				{ArtifactID: artifact, Scanner: "blackduck", Status: store.ScanSkipped, FinishedAt: *ago(time.Minute), ScannerVersion: "2026.1"},
				{ArtifactID: artifact, Scanner: "grype", Status: store.ScanSkipped, FinishedAt: *ago(time.Minute), ScannerVersion: "0.122.1"},
				{ArtifactID: artifact, Scanner: "trivy", Status: store.ScanFailed, FinishedAt: *ago(time.Minute)},
			},
		},
		"another version is no reason to scan what was scanned successfully again": {
			selected: []string{"trivy"},
			version:  map[string]string{"trivy": "0.77.0"},
			states: []store.ArtifactScan{
				{ArtifactID: artifact, Scanner: "trivy", Status: store.ScanFailed, FinishedAt: *ago(time.Minute), SucceededAt: ago(time.Hour), ScannerVersion: "0.76.2"},
			},
		},
		"a scanner that succeeded and has no interval is only asked again when it says so": {
			selected: []string{"trivy"},
			states:   []store.ArtifactScan{{ArtifactID: artifact, Scanner: "trivy", SucceededAt: ago(1000 * time.Hour)}},
		},
		"the resync interval of the scanner makes it due again": {
			selected: []string{"blackduck"},
			resync:   map[string]time.Duration{"blackduck": 24 * time.Hour},
			states:   []store.ArtifactScan{{ArtifactID: artifact, Scanner: "blackduck", SucceededAt: ago(25 * time.Hour)}},
			want:     []store.NewTask{resync("blackduck")},
		},
		"and not before it has passed": {
			selected: []string{"blackduck"},
			resync:   map[string]time.Duration{"blackduck": 24 * time.Hour},
			states:   []store.ArtifactScan{{ArtifactID: artifact, Scanner: "blackduck", SucceededAt: ago(23 * time.Hour)}},
		},
		"the interval of the policy wins over that of the scanner": {
			selected: []string{"blackduck"},
			resync:   map[string]time.Duration{"blackduck": 24 * time.Hour},
			interval: time.Hour,
			states:   []store.ArtifactScan{{ArtifactID: artifact, Scanner: "blackduck", SucceededAt: ago(2 * time.Hour)}},
			want:     []store.NewTask{resync("blackduck")},
		},
		"the tasks come in the order of the scanners": {
			selected: []string{"trivy", "grype", "blackduck"},
			interval: time.Hour,
			states:   []store.ArtifactScan{{ArtifactID: artifact, Scanner: "grype", SucceededAt: ago(2 * time.Hour)}},
			want:     []store.NewTask{content("blackduck"), resync("grype"), content("trivy")},
		},
	} {
		t.Run(name, func(t *testing.T) {
			reg := &registry{selected: tc.selected, resync: tc.resync, sbomFrom: tc.sbomFrom, version: tc.version}
			// The interval at which the policy is expanded is none of the business of a scan:
			// it is set to a value under which every case would be due, and changes nothing.
			spec := plan.Spec{Mode: scan.ModeSBOM, RescanInterval: tc.interval, Interval: time.Minute, Scanners: []string{"asked"}}
			tasks, err := plan.ArtifactTasks(reg, triage.Policy{}, spec, resource, artifact, tc.states, now, store.CauseExpansion)
			require.NoError(t, err)
			assert.Equal(t, tc.want, tasks)
			assert.Equal(t, []string{"asked"}, reg.asked, "the selection is asked with the scanners the policy names")
		})
	}

	t.Run("a policy that names a scanner the service does not have is an error", func(t *testing.T) {
		errUnknown := errors.New(`scanner "nessus" is not registered`)
		_, err := plan.ArtifactTasks(&registry{err: errUnknown}, triage.Policy{}, plan.Spec{}, resource, artifact, nil, now, store.CauseExpansion)
		require.ErrorIs(t, err, errUnknown)
	})
}
