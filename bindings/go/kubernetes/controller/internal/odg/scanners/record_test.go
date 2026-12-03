package scanners_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scanners"
	"ocm.software/open-component-model/bindings/go/scan"
)

// kept keeps what the registry hands it, as the store of the service does: one
// declaration per scanner, and a revision that counts the news.
type kept struct {
	mu sync.Mutex
	// handed is every answer that was handed over, per scanner.
	handed map[string][]scan.Capabilities
	// declared is what is kept.
	declared map[string]scan.Capabilities
	revision int64
	// err fails every hand-over, recallErr every recall.
	err, recallErr error
	// recalls, when not empty, are the answers of the next recalls, in their order.
	recalls []recall
	// writeback is every answer about writing back that was handed over, per scanner.
	writeback map[string][]bool
}

type recall struct {
	declared map[string]scan.Capabilities
	revision int64
}

var _ scanners.Declarations = (*kept)(nil)

// declaration is the part of capabilities that is kept.
func declaration(answered scan.Capabilities) scan.Capabilities {
	return scan.Capabilities{
		Version: answered.Version, FindingTypes: answered.FindingTypes, ResourceTypes: answered.ResourceTypes, TargetKinds: answered.TargetKinds,
		Writeback: answered.Writeback,
	}
}

func (k *kept) SetScannerWriteback(_ context.Context, scanner string, enabled bool) (bool, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.err != nil {
		return false, k.err
	}
	if k.writeback == nil {
		k.writeback = map[string][]bool{}
	}
	before := k.writeback[scanner]
	k.writeback[scanner] = append(before, enabled)
	return enabled != (len(before) > 0 && before[len(before)-1]), nil
}

// writesBack returns what was handed over about writing back through a scanner so far.
func (k *kept) writesBack(scanner string) []bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.writeback[scanner])
}

func (k *kept) RecordScannerDeclaration(_ context.Context, scanner string, answered scan.Capabilities) (bool, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.handed == nil {
		k.handed, k.declared = map[string][]scan.Capabilities{}, map[string]scan.Capabilities{}
	}
	k.handed[scanner] = append(k.handed[scanner], answered)
	if k.err != nil {
		return false, k.err
	}
	before, known := k.declared[scanner]
	news := !known || !slices.Equal(before.FindingTypes, answered.FindingTypes) ||
		!slices.Equal(before.ResourceTypes, answered.ResourceTypes) || !slices.Equal(before.TargetKinds, answered.TargetKinds)
	k.declared[scanner] = declaration(answered)
	if news {
		k.revision++
	}
	return news, nil
}

func (k *kept) ScannerDeclarations(_ context.Context, names []string) (map[string]scan.Capabilities, int64, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.recallErr != nil {
		return nil, 0, k.recallErr
	}
	if len(k.recalls) > 0 {
		next := k.recalls[0]
		k.recalls = k.recalls[1:]
		return next.declared, next.revision, nil
	}
	declared := map[string]scan.Capabilities{}
	for _, name := range names {
		if capabilities, ok := k.declared[name]; ok {
			declared[name] = capabilities
		}
	}
	return declared, k.revision, nil
}

// of returns the answers of a scanner that were handed over so far.
func (k *kept) of(scanner string) []scan.Capabilities {
	k.mu.Lock()
	defer k.mu.Unlock()
	return slices.Clone(k.handed[scanner])
}

// change changes what is kept, as another process of the service does.
func (k *kept) change(apply func(k *kept)) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.declared == nil {
		k.handed, k.declared = map[string][]scan.Capabilities{}, map[string]scan.Capabilities{}
	}
	apply(k)
}

// TestRegistryKeepsWhetherScannersWriteBack pins what the registry hands over about
// writing triage decisions back: for a scanner the configuration enables it for, what
// the scanner declares, with every answer; for every other scanner that nothing is
// written back, whether it answers or not.
func TestRegistryKeepsWhetherScannersWriteBack(t *testing.T) {
	blackduck, bdba, trivy := newStub("blackduck"), newStub("bdba"), newStub("trivy")
	blackduck.set(func(c *scan.Capabilities) { c.Writeback = true }, nil)
	bdba.set(func(c *scan.Capabilities) { c.Writeback = true }, nil)
	blackduckService, bdbaService, trivyService := serveScanner(t, blackduck), serveScanner(t, bdba), serveScanner(t, trivy)
	hc, err := scanners.NewHTTPClient(configuration(t, blackduckService.trusting(t), bdbaService.trusting(t), trivyService.trusting(t)))
	require.NoError(t, err)
	registry, err := scanners.New(scanConfig(t,
		entry("blackduck", blackduckService.URL, "writeback: true"),
		entry("bdba", bdbaService.URL),
		entry("trivy", trivyService.URL, "writeback: true"),
		entry("gone", "http://127.0.0.1:1"),
		entry("away", "http://127.0.0.1:1", "writeback: true"),
	), hc)
	require.NoError(t, err)
	ctx := t.Context()
	declarations := &kept{}
	registry.KeepDeclarations(declarations)

	configured, ok := registry.Get("blackduck")
	require.True(t, ok)
	assert.True(t, configured.Writeback)
	assert.False(t, registry.Writeback("blackduck"), "nothing is known of what the scanner declares yet")

	for _, name := range registry.Names() {
		_, ok := registry.Poll(ctx, name)
		require.True(t, ok)
	}
	assert.Equal(t, []bool{true}, declarations.writesBack("blackduck"), "enabled and declared")
	assert.Equal(t, []bool{false}, declarations.writesBack("bdba"), "declared, and not enabled")
	assert.Equal(t, []bool{false}, declarations.writesBack("trivy"), "enabled, and not declared")
	assert.Equal(t, []bool{false}, declarations.writesBack("gone"), "not enabled: it need not answer for that")
	assert.Empty(t, declarations.writesBack("away"), "enabled, and nothing is known of what it declares")
	assert.True(t, declarations.of("blackduck")[0].Writeback, "what the scanner declares is kept as it declared it")
	assert.True(t, declarations.of("bdba")[0].Writeback)

	assert.True(t, registry.Writeback("blackduck"))
	assert.False(t, registry.Writeback("bdba"))
	assert.False(t, registry.Writeback("trivy"))
	assert.False(t, registry.Writeback("away"))
	assert.False(t, registry.Writeback("unknown"))
	for _, listed := range registry.List() {
		assert.Equal(t, listed.Name == "blackduck", listed.WritesBack(), listed.Name)
	}

	t.Run("it is handed over with every answer, and not while the scanner does not answer", func(t *testing.T) {
		blackduck.set(func(c *scan.Capabilities) { c.Writeback = false }, nil)
		_, _ = registry.Poll(ctx, "blackduck")
		blackduck.set(nil, errors.New("starting"))
		_, _ = registry.Poll(ctx, "blackduck")
		assert.Equal(t, []bool{true, false}, declarations.writesBack("blackduck"))
		assert.False(t, registry.Writeback("blackduck"), "what it declared last counts while it is away")
	})

	t.Run("a scanner that has not answered this process writes back when it declared so to another", func(t *testing.T) {
		declarations.change(func(k *kept) {
			k.declared["away"] = scan.Capabilities{Version: "1", FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability}, Writeback: true}
			k.declared["gone"] = scan.Capabilities{Version: "1", FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability}, Writeback: true}
		})
		_, err := registry.Recall(ctx)
		require.NoError(t, err)
		assert.True(t, registry.Writeback("away"))
		assert.False(t, registry.Writeback("gone"), "the configuration of this process does not enable it")
	})
}

// gated keeps what the registry hands it once a test lets it.
type gated struct {
	*kept
	// entered is sent to when an answer arrives, release is closed to let it through.
	entered chan struct{}
	release chan struct{}
}

func (g *gated) RecordScannerDeclaration(ctx context.Context, scanner string, answered scan.Capabilities) (bool, error) {
	select {
	case g.entered <- struct{}{}:
	default:
	}
	select {
	case <-g.release:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	return g.kept.RecordScannerDeclaration(ctx, scanner, answered)
}

// TestRegistryHasKeptTheFirstAnswersWhenItSaysTheScannersWereAsked pins the order a
// process of the service starts in: it waits until every scanner was asked once before
// it plans scans, and by then what the scanners answered is kept. A first answer that
// were kept a moment later would be news then, and every scan policy that was expanded
// in between would be expanded a second time for nothing.
func TestRegistryHasKeptTheFirstAnswersWhenItSaysTheScannersWereAsked(t *testing.T) {
	served := serveScanner(t, newStub("stub"))
	hc, err := scanners.NewHTTPClient(configuration(t, served.trusting(t)))
	require.NoError(t, err)
	registry, err := scanners.New(scanConfig(t, entry("stub", served.URL)), hc, scanners.WithPollInterval(time.Hour))
	require.NoError(t, err)
	declarations := &gated{kept: &kept{}, entered: make(chan struct{}, 1), release: make(chan struct{})}
	registry.KeepDeclarations(declarations)

	ctx, stop := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	go func() { ended <- registry.Run(ctx) }()
	t.Cleanup(func() {
		stop()
		select {
		case err := <-ended:
			assert.NoError(t, err)
		case <-time.After(wait):
			t.Error("the registry did not stop")
		}
	})

	select {
	case <-declarations.entered:
	case <-time.After(wait):
		require.FailNow(t, "the answer of the scanner was not handed over")
	}
	select {
	case <-registry.Polled():
		require.FailNow(t, "the registry says the scanners were asked while the first answer is still on its way to where it is kept")
	default:
	}
	assert.Empty(t, declarations.of("stub"))

	close(declarations.release)
	select {
	case <-registry.Polled():
	case <-time.After(wait):
		require.FailNow(t, "the scanner was not asked")
	}
	assert.Len(t, declarations.of("stub"), 1, "the answer is kept when the registry says the scanner was asked")
}

// TestRegistryKeepsWhatScannersDeclare pins what the registry hands to where the
// declarations are kept: every answer of a scanner, and nothing for a scanner that
// does not answer.
func TestRegistryKeepsWhatScannersDeclare(t *testing.T) {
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

	declarations := &kept{}
	registry.KeepDeclarations(nil)
	registry.KeepDeclarations(declarations)
	registry.KeepDeclarations(declarations)

	status, ok := registry.Poll(ctx, "trivy")
	require.True(t, ok)
	require.True(t, status.Healthy, status.LastError)
	handed := declarations.of("trivy")
	require.Len(t, handed, 1, "a place that is handed over twice is handed an answer once")
	assert.Equal(t, "1.0.0", handed[0].Version)
	assert.Equal(t, []scan.FindingType{scan.FindingTypeVulnerability}, handed[0].FindingTypes)
	assert.Equal(t, []string{"ociImage"}, handed[0].ResourceTypes)
	assert.Equal(t, []scan.TargetKind{scan.TargetKindOCILayout, scan.TargetKindSBOM}, handed[0].TargetKinds)

	t.Run("every answer is handed on, so that one that could not be kept is kept with the next", func(t *testing.T) {
		_, ok := registry.Poll(ctx, "trivy")
		require.True(t, ok)
		assert.Len(t, declarations.of("trivy"), 2)
	})

	t.Run("a changed declaration is handed on as it is", func(t *testing.T) {
		trivy.set(func(c *scan.Capabilities) { c.Version = "1.1.0" }, nil)
		_, ok := registry.Poll(ctx, "trivy")
		require.True(t, ok)
		handed := declarations.of("trivy")
		assert.Equal(t, "1.1.0", handed[len(handed)-1].Version)
	})

	t.Run("a scanner that does not answer declares nothing", func(t *testing.T) {
		before := len(declarations.of("trivy"))
		trivy.set(nil, errors.New("starting"))
		status, ok := registry.Poll(ctx, "trivy")
		require.True(t, ok)
		require.False(t, status.Healthy)
		assert.Len(t, declarations.of("trivy"), before)

		status, ok = registry.Poll(ctx, "gone")
		require.True(t, ok)
		require.False(t, status.Healthy)
		assert.Empty(t, declarations.of("gone"))
	})

	t.Run("another place replaces the one before, and what it keeps is taken as it is", func(t *testing.T) {
		trivy.set(nil, nil)
		// The place before is far ahead in its count of news.
		declarations.change(func(k *kept) { k.revision = 7 })
		revision, err := registry.Recall(ctx)
		require.NoError(t, err)
		require.EqualValues(t, 7, revision)
		require.Equal(t, []string{"trivy"}, registry.Accepting("ociImage"))

		other := &kept{}
		registry.KeepDeclarations(other)
		_, ok := registry.Poll(ctx, "trivy")
		require.True(t, ok)
		assert.Len(t, other.of("trivy"), 1)
		// What the new place keeps counts, although its revision is lower.
		other.change(func(k *kept) {
			k.declared["trivy"] = scan.Capabilities{Version: "2.0.0", FindingTypes: []scan.FindingType{scan.FindingTypeLicense}, ResourceTypes: []string{"helmChart"}}
		})
		revision, err = registry.Recall(ctx)
		require.NoError(t, err)
		assert.EqualValues(t, 1, revision)
		assert.Equal(t, []string{"trivy"}, registry.Accepting("helmChart"))
		assert.Empty(t, registry.Accepting("ociImage"))
	})
}

// TestRegistryPlansWithWhatIsKept pins what a scanner is selected by: what is kept as
// its declaration for all processes of the service, as far as it was recalled; what it
// answered this process only while nothing is kept for it; and not at all while neither
// is known.
func TestRegistryPlansWithWhatIsKept(t *testing.T) {
	trivy := newStub("trivy")
	trivy.set(func(c *scan.Capabilities) { c.ResourceTypes = []string{"ociImage"} }, nil)
	trivyService := serveScanner(t, trivy)
	hc, err := scanners.NewHTTPClient(configuration(t, trivyService.trusting(t)))
	require.NoError(t, err)
	ctx := t.Context()
	builtin, withLicences := triagePolicy(t, ""), triagePolicy(t, licences)
	image := scan.Resource{ComponentName: "example.org/app", ComponentVersion: "1.0.0", Name: "img", Version: "1.0.0", Type: "ociImage"}
	chart := scan.Resource{ComponentName: "example.org/app", ComponentVersion: "1.0.0", Name: "chart", Version: "1.0.0", Type: "helmChart"}
	selected := func(t *testing.T, registry *scanners.Registry, res scan.Resource) []string {
		t.Helper()
		names, err := registry.Select(res, withLicences, nil)
		require.NoError(t, err)
		return names
	}

	// What a process of the service was answered, and handed over.
	declarations := &kept{}
	answered, err := scanners.New(scanConfig(t, entry("trivy", trivyService.URL)), hc)
	require.NoError(t, err)
	answered.KeepDeclarations(declarations)
	status, ok := answered.Poll(ctx, "trivy")
	require.True(t, ok)
	require.True(t, status.Healthy, status.LastError)

	// started is the registry of a process that starts while trivy is down; never is a
	// scanner no process was ever answered by.
	started := func(t *testing.T) *scanners.Registry {
		t.Helper()
		registry, err := scanners.New(scanConfig(t, entry("trivy", "http://127.0.0.1:1"), entry("never", "http://127.0.0.1:1")), hc)
		require.NoError(t, err)
		registry.KeepDeclarations(declarations)
		for _, name := range registry.Names() {
			status, ok := registry.Poll(ctx, name)
			require.True(t, ok)
			require.False(t, status.Known())
		}
		return registry
	}

	t.Run("a scanner that has not answered this process is planned with what it declared to another", func(t *testing.T) {
		registry := started(t)
		assert.Empty(t, selected(t, registry, image), "nothing is known of the declarations before they are recalled")

		revision, err := registry.Recall(ctx)
		require.NoError(t, err)
		assert.EqualValues(t, 1, revision)
		assert.Equal(t, []string{"trivy"}, selected(t, registry, image))
		assert.Empty(t, selected(t, registry, chart), "by the resource types it declared")

		status, ok := registry.Status("trivy")
		require.True(t, ok)
		assert.False(t, status.Known(), "this process was never answered")
		assert.False(t, status.Healthy)
		assert.Equal(t, "1.0.0", status.Capabilities.Version)
		assert.Equal(t, []scan.FindingType{scan.FindingTypeVulnerability}, status.Capabilities.FindingTypes)
		assert.Equal(t, []string{"ociImage"}, status.Capabilities.ResourceTypes)
		for _, listed := range registry.List() {
			if listed.Name == "trivy" {
				assert.Equal(t, status.Capabilities, listed.Status.Capabilities)
			}
		}
		assert.Equal(t, []string{"trivy"}, registry.Accepting("ociImage"))
	})

	t.Run("a scanner that never answered any process is left out, unless it is named", func(t *testing.T) {
		registry := started(t)
		_, err := registry.Recall(ctx)
		require.NoError(t, err)
		assert.NotContains(t, selected(t, registry, image), "never")
		status, ok := registry.Status("never")
		require.True(t, ok)
		assert.Empty(t, status.Capabilities.FindingTypes)
		named, err := registry.Select(image, builtin, []string{"never"})
		require.NoError(t, err)
		assert.Equal(t, []string{"never"}, named)
	})

	t.Run("what another process handed over since counts, although this process has an answer of its own", func(t *testing.T) {
		// This process was answered: trivy scans images for vulnerabilities.
		_, err := answered.Recall(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"trivy"}, selected(t, answered, image))
		require.Empty(t, selected(t, answered, chart))

		// Another process is told by the scanner that it finds licences in charts now.
		var before scan.Capabilities
		declarations.change(func(k *kept) {
			before = k.declared["trivy"]
			k.declared["trivy"] = scan.Capabilities{
				Version: "2.0.0", FindingTypes: []scan.FindingType{scan.FindingTypeLicense}, ResourceTypes: []string{"helmChart"},
			}
			k.revision++
		})
		t.Cleanup(func() {
			declarations.change(func(k *kept) {
				k.declared["trivy"] = before
				k.revision++
			})
		})
		require.Equal(t, []string{"trivy"}, selected(t, answered, image), "as recalled last")
		revision, err := answered.Recall(ctx)
		require.NoError(t, err)
		assert.EqualValues(t, 2, revision)
		assert.Empty(t, selected(t, answered, image))
		assert.Equal(t, []string{"trivy"}, selected(t, answered, chart))

		status, ok := answered.Status("trivy")
		require.True(t, ok)
		assert.Equal(t, "1.0.0", status.Capabilities.Version, "the status is what the scanner answered this process")
	})

	t.Run("while nothing is kept for a scanner, what it answered this process counts", func(t *testing.T) {
		failing := &kept{err: errors.New("the database is not reachable")}
		registry, err := scanners.New(scanConfig(t, entry("trivy", trivyService.URL)), hc)
		require.NoError(t, err)
		registry.KeepDeclarations(failing)
		status, ok := registry.Poll(ctx, "trivy")
		require.True(t, ok)
		require.True(t, status.Healthy, "that the answer could not be kept says nothing about the scanner")
		require.Len(t, failing.of("trivy"), 1)
		_, err = registry.Recall(ctx)
		require.NoError(t, err)
		assert.Equal(t, []string{"trivy"}, selected(t, registry, image))
	})

	t.Run("the registry never goes back to older declarations", func(t *testing.T) {
		declared := map[string]scan.Capabilities{"trivy": declaration(scan.Capabilities{
			Version: "1.0.0", FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability}, ResourceTypes: []string{"ociImage"},
		})}
		// Two recalls overlap: the one that read first is answered last.
		overlapping := &kept{recalls: []recall{{declared: declared, revision: 5}, {declared: map[string]scan.Capabilities{}, revision: 4}}}
		registry, err := scanners.New(scanConfig(t, entry("trivy", "http://127.0.0.1:1")), hc)
		require.NoError(t, err)
		registry.KeepDeclarations(overlapping)

		revision, err := registry.Recall(ctx)
		require.NoError(t, err)
		assert.EqualValues(t, 5, revision)
		revision, err = registry.Recall(ctx)
		require.NoError(t, err)
		assert.EqualValues(t, 4, revision, "the caller is told the revision it read")
		assert.Equal(t, []string{"trivy"}, selected(t, registry, image), "and the registry keeps what is newer")
	})

	t.Run("a recall that fails changes nothing, and without a place there is nothing to recall", func(t *testing.T) {
		registry := started(t)
		_, err := registry.Recall(ctx)
		require.NoError(t, err)
		broken := &kept{recallErr: errors.New("the database is not reachable")}
		registry.KeepDeclarations(broken)
		_, err = registry.Recall(ctx)
		require.ErrorContains(t, err, "the database is not reachable")
		assert.Equal(t, []string{"trivy"}, selected(t, registry, image))

		alone, err := scanners.New(scanConfig(t, entry("trivy", trivyService.URL)), hc)
		require.NoError(t, err)
		revision, err := alone.Recall(ctx)
		require.NoError(t, err)
		assert.Zero(t, revision)
	})
}
