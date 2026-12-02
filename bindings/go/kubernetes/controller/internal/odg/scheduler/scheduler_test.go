package scheduler

import (
	"encoding/json/v2"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scanners"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scheduler/plan"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// oneScanner is a registry with one scanner that scans everything and has no resync
// interval of its own.
type oneScanner string

func (s oneScanner) Select(scan.Resource, triage.Policy, []string) ([]string, error) {
	return []string{string(s)}, nil
}

func (s oneScanner) Get(name string) (scanners.Scanner, bool) {
	return scanners.Scanner{Name: name}, name == string(s)
}

// TestIntervalsOfASpec pins which interval of a scan policy drives what: `interval` is
// how often the policy is expanded and nothing else, `rescan_interval` is how often its
// artifacts are scanned again and nothing else.
func TestIntervalsOfASpec(t *testing.T) {
	const id = "prod.team-a.app"
	s := &Scheduler{resolveInterval: time.Hour}
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	scanned := now.Add(-2 * time.Hour)
	states := []store.ArtifactScan{{ArtifactID: 7, Scanner: "trivy", SucceededAt: &scanned}}
	decode := func(t *testing.T, intervals string) plan.Spec {
		t.Helper()
		spec, err := plan.Decode([]byte(`{"repository": {"type": "OCIRepository/v1", "baseUrl": "ghcr.io"}, "component": "example.org/app"` + intervals + `}`))
		require.NoError(t, err)
		return spec
	}
	rescans := func(t *testing.T, spec plan.Spec) []store.NewTask {
		t.Helper()
		tasks, err := plan.ArtifactTasks(oneScanner("trivy"), triage.Policy{}, spec, scan.Resource{Name: "img", Type: "ociImage"}, 7, states, now, store.CauseExpansion)
		require.NoError(t, err)
		return tasks
	}

	t.Run("interval is how often the policy is expanded", func(t *testing.T) {
		spec := decode(t, `, "interval": "10h"`)
		assert.Equal(t, jittered(10*time.Hour, id), s.nextExpansion(id, spec))
		assert.Empty(t, rescans(t, spec), "it makes no artifact due for a scan, though the last one is older than it would allow")

		short := decode(t, `, "interval": "1m"`)
		assert.Empty(t, rescans(t, short))
	})

	t.Run("rescan_interval is how often an artifact is scanned again", func(t *testing.T) {
		spec := decode(t, `, "rescan_interval": "1h"`)
		assert.Equal(t, []store.NewTask{{
			Kind: store.TaskMatch, Scanner: "trivy", ArtifactID: 7, Priority: plan.PriorityResync, Cause: store.CauseResync,
		}}, rescans(t, spec))
		assert.Equal(t, jittered(time.Hour, id), s.nextExpansion(id, spec), "the policy is expanded at the interval of the service")

		long := decode(t, `, "rescan_interval": "10h"`)
		assert.Empty(t, rescans(t, long), "not before it has passed")
		assert.Equal(t, jittered(time.Hour, id), s.nextExpansion(id, long), "and it does not put off the expansion")
	})

	t.Run("both together keep apart", func(t *testing.T) {
		spec := decode(t, `, "interval": "10h", "rescan_interval": "1h"`)
		assert.Equal(t, jittered(10*time.Hour, id), s.nextExpansion(id, spec))
		assert.Len(t, rescans(t, spec), 1)
	})
}

func TestOptionsHaveDefaults(t *testing.T) {
	o := Options{}.withDefaults()
	assert.Equal(t, 4, o.ExpansionWorkers)
	assert.Equal(t, 5*time.Second, o.ExpansionPoll)
	assert.Equal(t, 30*time.Second, o.RematchInterval)
	assert.Equal(t, time.Minute, o.ChangeFeedInterval)
	assert.Equal(t, 2*time.Second, o.SummaryInterval)
	assert.Equal(t, 5*time.Second, o.SummaryDebounce)
	assert.Equal(t, time.Minute, o.MaintenanceInterval)
	assert.Equal(t, 5*time.Second, o.OperationsPoll)
	assert.Equal(t, 2*time.Minute, o.OperationLease)
	assert.Equal(t, 15*time.Second, o.MetricsTTL)

	o = Options{SummaryDebounce: -1, ExpansionPoll: time.Millisecond}.withDefaults()
	assert.Zero(t, o.SummaryDebounce, "a negative debounce computes at once")
	assert.Equal(t, time.Millisecond, o.ExpansionPoll)
}

func TestNewestVersions(t *testing.T) {
	listed := []string{"3.0.0", "2.1.0", "2.0.0", "1.0.0"}
	number := func(n int) *int { return &n }
	for name, tc := range map[string]struct {
		selector odgv2.VersionSelector
		want     []string
	}{
		"without number and constraint the newest alone": {odgv2.VersionSelector{}, []string{"3.0.0"}},
		"the newest n":                    {odgv2.VersionSelector{Latest: number(2)}, []string{"3.0.0", "2.1.0"}},
		"more than there are":             {odgv2.VersionSelector{Latest: number(9)}, listed},
		"a constraint alone cuts nothing": {odgv2.VersionSelector{Constraint: ">=1.0.0"}, listed},
		"a constraint and a number":       {odgv2.VersionSelector{Constraint: ">=1.0.0", Latest: number(1)}, []string{"3.0.0"}},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, newest(listed, tc.selector))
		})
	}
	assert.Empty(t, newest(nil, odgv2.VersionSelector{}), "a component without versions selects nothing")
}

func TestCreatedBefore(t *testing.T) {
	at := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	created := func(text string) *descriptor.Descriptor {
		return &descriptor.Descriptor{Component: descriptor.Component{CreationTime: text}}
	}
	assert.True(t, createdBefore(created("2026-05-31T23:59:59Z"), at))
	assert.False(t, createdBefore(created("2026-06-01T00:00:00Z"), at), "created at the time itself is not before it")
	assert.False(t, createdBefore(created("2026-07-01T00:00:00+02:00"), at))
	assert.False(t, createdBefore(created(""), at), "a version that does not say when it was created is not known to be older")
	assert.False(t, createdBefore(created("last week"), at))
}

func resource(name, resourceType, version string, extra map[string]string) descriptor.Resource {
	return descriptor.Resource{
		ElementMeta: descriptor.ElementMeta{
			ObjectMeta:    descriptor.ObjectMeta{Name: name, Version: version},
			ExtraIdentity: extra,
		},
		Type: resourceType,
	}
}

func TestSelects(t *testing.T) {
	image := resource("img", "ociImage", "1.0.0", map[string]string{"architecture": "amd64"})
	for name, tc := range map[string]struct {
		selector odgv2.ResourceSelector
		want     bool
	}{
		"no list selects everything":      {odgv2.ResourceSelector{}, true},
		"its type":                        {odgv2.ResourceSelector{Types: []string{"blob", "ociImage"}}, true},
		"another type":                    {odgv2.ResourceSelector{Types: []string{"blob"}}, false},
		"its name":                        {odgv2.ResourceSelector{Names: []string{"img"}}, true},
		"another name":                    {odgv2.ResourceSelector{Names: []string{"chart"}}, false},
		"every list has to match":         {odgv2.ResourceSelector{Types: []string{"ociImage"}, Names: []string{"chart"}}, false},
		"an identity by name":             {odgv2.ResourceSelector{Identities: []map[string]string{{"name": "img"}}}, true},
		"an identity by name and version": {odgv2.ResourceSelector{Identities: []map[string]string{{"name": "img", "version": "1.0.0"}}}, true},
		"an identity of another version":  {odgv2.ResourceSelector{Identities: []map[string]string{{"name": "img", "version": "2.0.0"}}}, false},
		"an identity with an attribute of the extra identity": {
			odgv2.ResourceSelector{Identities: []map[string]string{{"name": "img", "architecture": "amd64"}}}, true,
		},
		"an identity with an attribute the resource lacks": {
			odgv2.ResourceSelector{Identities: []map[string]string{{"name": "img", "os": "linux"}}}, false,
		},
		"one of several identities": {
			odgv2.ResourceSelector{Identities: []map[string]string{{"name": "chart"}, {"architecture": "amd64"}}}, true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, selects(tc.selector, &image))
		})
	}
}

func TestSelectResources(t *testing.T) {
	digest := &descriptor.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: "genericBlobDigest/v1", Value: strings.Repeat("ab", 32)}
	labelled := resource("img", "ociImage", "1.0.0", nil)
	labelled.Digest = digest
	labelled.Labels = []descriptor.Label{{Name: "security.ocm.software/risk-profile", Value: []byte(`{"network_exposure":"public"}`)}}
	app := &descriptor.Descriptor{Component: descriptor.Component{
		ComponentMeta: descriptor.ComponentMeta{ObjectMeta: descriptor.ObjectMeta{Name: "example.org/app", Version: "1.0.0"}},
		Resources:     []descriptor.Resource{resource("chart", "helmChart", "1.0.0", nil), labelled},
	}}
	base := &descriptor.Descriptor{Component: descriptor.Component{
		ComponentMeta: descriptor.ComponentMeta{ObjectMeta: descriptor.ObjectMeta{Name: "example.org/base", Version: "3.1.0"}},
		Resources:     []descriptor.Resource{resource("os", "ociImage", "3.1.0", nil)},
	}}

	seen := map[string]bool{}
	first, err := selectResources(odgv2.ResourceSelector{Types: []string{"ociImage"}}, []*descriptor.Descriptor{base, app}, seen)
	require.NoError(t, err)
	require.Len(t, first, 2)
	assert.Equal(t, "example.org/app", first[0].resource.ComponentName, "resources are recorded in the order of their identity")
	assert.Equal(t, scan.Resource{
		ComponentName: "example.org/app", ComponentVersion: "1.0.0", Kind: scan.KindResource,
		Name: "img", Version: "1.0.0", Type: "ociImage", Digest: "sha256:" + strings.Repeat("ab", 32),
	}, first[0].resource)
	assert.JSONEq(t, `[{"name": "security.ocm.software/risk-profile", "value": {"network_exposure": "public"}}]`, string(first[0].labels))
	assert.Equal(t, "os", first[1].resource.Name)
	assert.JSONEq(t, `[]`, string(first[1].labels), "a resource without labels has an empty list of them, which replaces what was stored")
	assert.Empty(t, first[1].resource.Digest)

	// The component version another covered version references as well is recorded once.
	again, err := selectResources(odgv2.ResourceSelector{}, []*descriptor.Descriptor{base, app}, seen)
	require.NoError(t, err)
	require.Len(t, again, 1)
	assert.Equal(t, "chart", again[0].resource.Name)
}

func TestExpansionBackoff(t *testing.T) {
	for failures, want := range map[int]time.Duration{
		0: time.Minute, 1: 2 * time.Minute, 2: 4 * time.Minute, 5: 32 * time.Minute, 6: time.Hour, 7: time.Hour, 1000: time.Hour,
	} {
		assert.Equal(t, want, expansionBackoff(time.Minute, failures), "after %d failures before", failures)
	}
	assert.Equal(t, 40*time.Millisecond, expansionBackoff(10*time.Millisecond, 2), "the base is what tests shorten")
}

func TestExpansionsAreSpreadByPolicy(t *testing.T) {
	seen := map[time.Duration]bool{}
	for _, id := range []string{"kind.default.app", "kind.default.base", "prod.team-a.frontend", "prod.team-b.backend", "a", "b"} {
		wait := jittered(time.Hour, id)
		assert.GreaterOrEqual(t, wait, 54*time.Minute, id)
		assert.Less(t, wait, 66*time.Minute, id)
		assert.Equal(t, wait, jittered(time.Hour, id), "a policy keeps its rhythm")
		seen[wait] = true
	}
	assert.Greater(t, len(seen), 3, "policies do not stay due together")
}

func TestErrorTextIsBounded(t *testing.T) {
	assert.Equal(t, "boom", errorText(errors.New("boom")))
	long := errorText(errors.New(strings.Repeat("x", 3*maxErrorText)))
	assert.LessOrEqual(t, len(long), maxErrorText+8)
	assert.True(t, strings.HasSuffix(long, "…"))
}

func TestNotScannedError(t *testing.T) {
	reason := func(n int) string {
		return "location not allowed for the tenant: resource \"img-" + string(rune('a'+n)) + "\" of example.org/app:1.0.0 is read from registry.example/secret"
	}
	one := &notScannedError{selected: 3, reasons: []string{reason(0)}}
	assert.Equal(t, "1 of 3 selected resources are not scanned: "+reason(0), one.Error())

	many := &notScannedError{selected: 40}
	for n := range maxRefusalsNamed + 4 {
		many.reasons = append(many.reasons, reason(n))
	}
	text := many.Error()
	assert.True(t, strings.HasPrefix(text, "9 of 40 selected resources are not scanned: "+reason(0)+"; "+reason(1)))
	assert.Contains(t, text, reason(maxRefusalsNamed-1))
	assert.NotContains(t, text, reason(maxRefusalsNamed), "only the first few are named")
	assert.True(t, strings.HasSuffix(text, "; and 4 more"))

	var left *notScannedError
	require.ErrorAs(t, error(many), &left)
}

func TestWaveDatabase(t *testing.T) {
	at := time.Date(2026, 12, 1, 6, 0, 0, 0, time.UTC)
	cursor, err := json.Marshal(waveCursor{DBUpdatedAt: at}, ocmruntime.JSONOptions)
	require.NoError(t, err)
	got, ok := waveDatabase(&store.Operation{Cursor: cursor})
	require.True(t, ok)
	assert.True(t, got.Equal(at))

	_, ok = waveDatabase(&store.Operation{Cursor: []byte(`{}`)})
	assert.False(t, ok)
	_, ok = waveDatabase(&store.Operation{Cursor: []byte(`{"db_updated_at": 7}`)})
	assert.False(t, ok)
}

func TestSummarise(t *testing.T) {
	at := func(hour int) time.Time { return time.Date(2026, 12, 1, hour, 0, 0, 0, time.UTC) }
	pointer := func(hour int) *time.Time {
		v := at(hour)
		return &v
	}
	id := func(n int64) *int64 { return &n }

	t.Run("a policy that selects nothing", func(t *testing.T) {
		summary := Summarise(&store.PolicySummaryData{})
		assert.Zero(t, summary.Resources)
		assert.NotNil(t, summary.Findings, "an empty list is written as an array")
		assert.NotNil(t, summary.Versions)
		raw, err := json.Marshal(summary, ocmruntime.JSONOptions)
		require.NoError(t, err)
		assert.JSONEq(t, `{"resources":0,"artifacts":0,"scanned":0,"pending":0,"failed":0,"findings":[],"versions":[]}`, string(raw))
	})

	t.Run("resources are counted, not tasks or scans", func(t *testing.T) {
		data := &store.PolicySummaryData{
			Usages: []store.PolicyUsage{
				// Two usages of one artifact: scanned by two scanners, one task pending.
				{
					ResourceID: 1, ComponentName: "example.org/app", ComponentVersion: "1.0.0", ArtifactID: id(10), LastSeenAt: at(1),
					ScansSucceeded: 2, LastScanAt: pointer(5), TasksPending: 1, OldestPendingAt: pointer(7),
				},
				{
					ResourceID: 2, ComponentName: "example.org/app", ComponentVersion: "1.1.0", ArtifactID: id(10), LastSeenAt: at(2),
					ScansSucceeded: 2, LastScanAt: pointer(5), TasksPending: 1, OldestPendingAt: pointer(7),
				},
				// Scanned and failed at once: tasks of different scanners.
				{
					ResourceID: 3, ComponentName: "example.org/app", ComponentVersion: "1.1.0", ArtifactID: id(11), LastSeenAt: at(2),
					ScansSucceeded: 1, ScansFailed: 1, LastScanAt: pointer(6), TasksFailed: 1, TasksRunning: 1, OldestPendingAt: pointer(4),
				},
				// No digest yet: its resolve task is pending.
				{ResourceID: 4, ComponentName: "example.org/base", ComponentVersion: "3.1.0", LastSeenAt: at(2), TasksPending: 1},
			},
			Findings: []store.SummaryRow{
				{ResourceID: 1, Type: "finding/vulnerability", Datasource: "trivy", Findings: 3, Open: 2, WorstSeverity: "HIGH", WorstValue: 4},
				{ResourceID: 1, Type: "finding/vulnerability", Datasource: "grype", Findings: 1, Open: 1, WorstSeverity: "CRITICAL", WorstValue: 8},
				{ResourceID: 2, Type: "finding/vulnerability", Datasource: "trivy", Findings: 3, Open: 2, WorstSeverity: "HIGH", WorstValue: 4},
				// Everything of this type is rescored to nothing: it is clean.
				{ResourceID: 2, Type: "finding/license", Datasource: "license", Findings: 2, Open: 0, WorstSeverity: "NONE", WorstValue: 0},
				{ResourceID: 3, Type: "finding/vulnerability", Datasource: "trivy", Findings: 1, Open: 1, WorstSeverity: "BLOCKER", WorstValue: 8},
			},
		}
		summary := Summarise(data)
		assert.Equal(t, 4, summary.Resources)
		assert.Equal(t, 2, summary.Artifacts)
		assert.Equal(t, 3, summary.Scanned)
		assert.Equal(t, 4, summary.Pending)
		assert.Equal(t, 1, summary.Failed)
		require.NotNil(t, summary.LastScanAt)
		assert.Equal(t, at(6), *summary.LastScanAt)
		require.NotNil(t, summary.OldestPendingAt)
		assert.Equal(t, at(4), *summary.OldestPendingAt)
		assert.Equal(t, []odgv2.FindingSummary{
			{Type: "finding/license", Severity: SeverityClean, Open: 0},
			// Of two categorisations with the highest value the one whose id sorts first.
			{Type: "finding/vulnerability", Severity: "BLOCKER", Open: 6},
		}, summary.Findings)
		assert.Equal(t, []odgv2.VersionSummary{
			{Component: "example.org/app", Version: "1.0.0", Resources: 1, Worst: []odgv2.FindingSummary{
				{Type: "finding/vulnerability", Severity: "CRITICAL", Open: 3},
			}},
			{Component: "example.org/app", Version: "1.1.0", Resources: 2, Worst: []odgv2.FindingSummary{
				{Type: "finding/license", Severity: SeverityClean, Open: 0},
				{Type: "finding/vulnerability", Severity: "BLOCKER", Open: 3},
			}},
			{Component: "example.org/base", Version: "3.1.0", Resources: 1, Worst: []odgv2.FindingSummary{}},
		}, summary.Versions)
	})

	t.Run("a resource nothing is going to scan counts as failed", func(t *testing.T) {
		summary := Summarise(&store.PolicySummaryData{Usages: []store.PolicyUsage{
			// Linked and scanned.
			{ResourceID: 1, ComponentName: "example.org/app", ComponentVersion: "1.0.0", ArtifactID: id(10), ScansSucceeded: 1},
			// Not linked, and no task finds out its digest: its tenant may not read it.
			{ResourceID: 2, ComponentName: "example.org/app", ComponentVersion: "1.0.0"},
			// Not linked yet: the task that finds out its digest is in the queue.
			{ResourceID: 3, ComponentName: "example.org/app", ComponentVersion: "1.0.0", TasksPending: 1},
			{ResourceID: 4, ComponentName: "example.org/app", ComponentVersion: "1.0.0", TasksRunning: 1},
			// Not linked: the task that was to find out its digest failed, which counts once.
			{ResourceID: 5, ComponentName: "example.org/app", ComponentVersion: "1.0.0", TasksFailed: 1},
			// Linked and never scanned, with nothing in the queue: a scan that was skipped.
			{ResourceID: 6, ComponentName: "example.org/app", ComponentVersion: "1.0.0", ArtifactID: id(11), ScansSkipped: 1},
		}})
		assert.Equal(t, 6, summary.Resources)
		assert.Equal(t, 1, summary.Scanned)
		assert.Equal(t, 2, summary.Pending)
		assert.Equal(t, 2, summary.Failed, "the one without link and task, and the one whose task failed")
	})

	t.Run("the component versions that were seen last are listed, in the order of their names", func(t *testing.T) {
		data := &store.PolicySummaryData{}
		for n := range 60 {
			data.Usages = append(data.Usages, store.PolicyUsage{
				ResourceID: int64(n + 1), ComponentName: "example.org/app",
				ComponentVersion: "1." + string(rune('A'+n)) + ".0",
				// The later a version sorts, the longer ago it was seen.
				LastSeenAt: at(0).Add(-time.Duration(n) * time.Hour),
			})
		}
		summary := Summarise(data)
		assert.Equal(t, 60, summary.Resources)
		require.Len(t, summary.Versions, maxSummaryVersions)
		assert.Equal(t, "1.A.0", summary.Versions[0].Version)
		assert.Equal(t, "1."+string(rune('A'+maxSummaryVersions-1))+".0", summary.Versions[maxSummaryVersions-1].Version)
	})
}
