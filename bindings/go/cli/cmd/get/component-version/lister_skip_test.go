package componentversion

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"regexp"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/repository/component/resolvers"
	"ocm.software/open-component-model/bindings/go/runtime/versioning"
)

// fakeCVRepo implements the two repository.ComponentVersionRepository methods
// that ListComponentVersions needs. The embedded interface is nil; any other
// method would panic, which never happens in these tests.
type fakeCVRepo struct {
	repository.ComponentVersionRepository
	versions   []string
	descriptor *descriptor.Descriptor
	listErr    error
	getErr     error
	// getCalled is set by concurrent fetch workers, so it must be atomic.
	getCalled atomic.Bool
}

func (f *fakeCVRepo) ListComponentVersions(_ context.Context, _ string) ([]string, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.versions, nil
}

func (f *fakeCVRepo) GetComponentVersion(_ context.Context, name, version string) (*descriptor.Descriptor, error) {
	f.getCalled.Store(true)
	if f.getErr != nil {
		return nil, f.getErr
	}
	if f.descriptor != nil {
		return f.descriptor, nil
	}
	return descFor(name, version), nil
}

// fakeResolver returns a preconfigured repository (or error) per component. The
// embedded interface is nil; only GetComponentVersionRepositoryForComponent is
// used by the code under test.
type fakeResolver struct {
	resolvers.ComponentVersionRepositoryResolver
	repos map[string]repository.ComponentVersionRepository
	errs  map[string]error
}

func (f *fakeResolver) GetComponentVersionRepositoryForComponent(_ context.Context, component, _ string) (repository.ComponentVersionRepository, error) {
	if err, ok := f.errs[component]; ok {
		return nil, err
	}
	return f.repos[component], nil
}

func descFor(name, version string) *descriptor.Descriptor {
	d := &descriptor.Descriptor{}
	d.Component.Name = name
	d.Component.Version = version
	return d
}

// captureLogs redirects the default slog logger to a buffer for the test.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return buf
}

// errUnsupportedSchema stands in for a descriptor that cannot be decoded.
var errUnsupportedSchema = errors.New("unsupported component descriptor schema")

func TestGetIDsForComponentsFromRepository_SkipsUnreadable(t *testing.T) {
	logs := captureLogs(t)

	resolver := &fakeResolver{
		repos: map[string]repository.ComponentVersionRepository{
			"ok/component":   &fakeCVRepo{versions: []string{"v1.0.0"}, descriptor: descFor("ok/component", "v1.0.0")},
			"broken/schema":  &fakeCVRepo{versions: []string{"v1.0.0"}, getErr: errUnsupportedSchema},
			"empty/identity": &fakeCVRepo{versions: []string{"v1.0.0"}, descriptor: descFor("", "")},
		},
		errs: map[string]error{
			"no/access": &unauthorizedError{},
		},
	}

	roots, err := getIDsForComponentsFromRepository(t.Context(), nil, resolver,
		[]string{"ok/component", "no/access", "broken/schema", "empty/identity"},
		Params{latestOnly: true}, versioning.Default())
	require.NoError(t, err)
	require.Len(t, roots, 1)
	assert.Contains(t, roots[0], "ok/component")

	out := logs.String()
	assert.Contains(t, out, "no/access")
	assert.Contains(t, out, "broken/schema")
	assert.Contains(t, out, "empty/identity")
	assert.Contains(t, out, "skipped 3 of 4 components")
}

func TestGetIDsForComponentsFromRepository_AllFail(t *testing.T) {
	captureLogs(t)

	resolver := &fakeResolver{
		errs: map[string]error{
			"a": &unauthorizedError{},
			"b": errUnsupportedSchema,
		},
	}

	_, err := getIDsForComponentsFromRepository(t.Context(), nil, resolver,
		[]string{"a", "b"}, Params{latestOnly: true}, versioning.Default())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "a:")
	assert.Contains(t, err.Error(), "b:")
	require.ErrorIs(t, err, errUnsupportedSchema)
}

// When every descriptor fetch fails, the returned error keeps the fetch error
// as its cause instead of only "no readable versions".
func TestGetIDsForComponentsFromRepository_AllDescriptorFetchesFail(t *testing.T) {
	captureLogs(t)

	resolver := &fakeResolver{
		repos: map[string]repository.ComponentVersionRepository{
			"a": &fakeCVRepo{versions: []string{"v1.0.0"}, getErr: errUnsupportedSchema},
			"b": &fakeCVRepo{versions: []string{"v1.0.0"}, getErr: &unauthorizedError{}},
		},
	}

	_, err := getIDsForComponentsFromRepository(t.Context(), nil, resolver,
		[]string{"a", "b"}, Params{latestOnly: true}, versioning.Default())
	require.ErrorIs(t, err, errUnsupportedSchema)
	var unauthorized *unauthorizedError
	require.ErrorAs(t, err, &unauthorized)
	assert.Contains(t, err.Error(), "no readable versions")
	assert.Contains(t, err.Error(), "v1.0.0")
}

// unauthorizedError stands in for a 401/403 pull error.
type unauthorizedError struct{}

func (*unauthorizedError) Error() string { return "401 unauthorized" }

func TestGetIDsForComponentsFromRepository_UsesCustomVersionScheme(t *testing.T) {
	captureLogs(t)

	// A scheme that orders by the minor group only, so 1.5 is newer than 2.1,
	// the opposite of semver.
	scheme := versioning.NewRegexScheme("minor-only",
		regexp.MustCompile(`^(?P<x>\d+)\.(?P<y>\d+)$`), []string{"y"})
	reg := versioning.NewRegistry(scheme)

	resolver := &fakeResolver{
		repos: map[string]repository.ComponentVersionRepository{
			"comp/a": &fakeCVRepo{versions: []string{"2.1", "1.5"}},
		},
	}

	roots, err := getIDsForComponentsFromRepository(t.Context(), nil, resolver,
		[]string{"comp/a"}, Params{}, reg)
	require.NoError(t, err)
	require.Len(t, roots, 2)

	// Under the custom scheme 1.5 (minor 5) sorts before 2.1 (minor 1).
	assert.Contains(t, roots[0], "version=1.5")
	assert.Contains(t, roots[1], "version=2.1")
}

func TestGetIDsForComponentsFromRepository_EqualVersionsOrderByNameDeterministically(t *testing.T) {
	captureLogs(t)

	resolver := &fakeResolver{
		repos: map[string]repository.ComponentVersionRepository{
			"comp/b": &fakeCVRepo{versions: []string{"1.0.0"}},
			"comp/a": &fakeCVRepo{versions: []string{"1.0.0"}},
		},
	}

	// Same version across components: the tie breaks by component name, the same
	// on every run.
	for range 5 {
		roots, err := getIDsForComponentsFromRepository(t.Context(), nil, resolver,
			[]string{"comp/b", "comp/a"}, Params{}, versioning.Default())
		require.NoError(t, err)
		require.Len(t, roots, 2)
		assert.Contains(t, roots[0], "comp/a")
		assert.Contains(t, roots[1], "comp/b")
	}
}

func TestGetIDsForComponentsFromRepository_OrdersByComponentThenVersion(t *testing.T) {
	captureLogs(t)

	resolver := &fakeResolver{
		repos: map[string]repository.ComponentVersionRepository{
			// Text sorting would order 1.10.0 before 1.9.0; the registry sort must not.
			"comp/a": &fakeCVRepo{versions: []string{"1.9.0", "1.10.0"}},
			"comp/b": &fakeCVRepo{versions: []string{"2.0.0"}},
		},
	}

	roots, err := getIDsForComponentsFromRepository(t.Context(), nil, resolver,
		[]string{"comp/b", "comp/a"}, Params{}, versioning.Default())
	require.NoError(t, err)
	require.Len(t, roots, 3)

	// Ordered by component name ascending, then version newest first.
	assert.Contains(t, roots[0], "comp/a")
	assert.Contains(t, roots[0], "1.10.0")
	assert.Contains(t, roots[1], "comp/a")
	assert.Contains(t, roots[1], "1.9.0")
	assert.Contains(t, roots[2], "comp/b")
	assert.Contains(t, roots[2], "2.0.0")
}

func TestGetIDsForComponentsFromRepository_OrdersByNameThenCustomScheme(t *testing.T) {
	captureLogs(t)

	// A scheme that orders by the minor group only, so 1.5 is newer than 2.1.
	scheme := versioning.NewRegexScheme("minor-only",
		regexp.MustCompile(`^(?P<x>\d+)\.(?P<y>\d+)$`), []string{"y"})
	reg := versioning.NewRegistry(scheme)

	resolver := &fakeResolver{
		repos: map[string]repository.ComponentVersionRepository{
			"comp/a": &fakeCVRepo{versions: []string{"2.1", "1.5"}},
			"comp/b": &fakeCVRepo{versions: []string{"1.2", "1.9"}},
		},
	}

	// Run several times to prove the order is stable.
	for range 5 {
		roots, err := getIDsForComponentsFromRepository(t.Context(), nil, resolver,
			[]string{"comp/b", "comp/a"}, Params{}, reg)
		require.NoError(t, err)
		// Name ascending, then newest by the custom scheme (higher minor first).
		require.Len(t, roots, 4)
		assert.Contains(t, roots[0], "comp/a")
		assert.Contains(t, roots[0], "1.5")
		assert.Contains(t, roots[1], "comp/a")
		assert.Contains(t, roots[1], "2.1")
		assert.Contains(t, roots[2], "comp/b")
		assert.Contains(t, roots[2], "1.9")
		assert.Contains(t, roots[3], "comp/b")
		assert.Contains(t, roots[3], "1.2")
	}
}

// A catalog entry whose tags are not OCM descriptors lists as an empty version
// list without an error. It is skipped as unreadable with or without a
// constraint, also with the CLI default constraint. Only a component whose
// existing versions a constraint excludes is a valid, silent no match.
func TestListingRepository_ComponentWithoutVersions(t *testing.T) {
	// Each listing level returns the component names it produced.
	levels := map[string]func(t *testing.T, resolver *fakeResolver, params Params) []string{
		"full": func(t *testing.T, resolver *fakeResolver, params Params) []string {
			t.Helper()
			roots, err := getIDsForComponentsFromRepository(t.Context(), nil, resolver,
				[]string{"ok/component", "other/component"}, params, versioning.Default())
			require.NoError(t, err)
			return roots
		},
		"versions": func(t *testing.T, resolver *fakeResolver, params Params) []string {
			t.Helper()
			entries, err := collectComponentVersions(t.Context(), nil, resolver,
				[]string{"ok/component", "other/component"}, params, versioning.Default())
			require.NoError(t, err)
			names := make([]string, 0, len(entries))
			for _, e := range entries {
				names = append(names, e.Component)
			}
			return names
		},
	}

	tests := []struct {
		name          string
		params        Params
		otherVersions []string
		wantSkipped   bool
	}{
		{name: "without constraint skips as unreadable", params: Params{latestOnly: true}, wantSkipped: true},
		{name: "with CLI default constraint skips as unreadable", params: Params{constraint: "> 0.0.0-0"}, wantSkipped: true},
		{name: "with explicit constraint skips as unreadable", params: Params{constraint: ">=1.0.0", constraintSet: true}, wantSkipped: true},
		{name: "constraint excluding existing versions omits without skip", params: Params{constraint: ">=1.0.0", constraintSet: true}, otherVersions: []string{"v0.1.0"}, wantSkipped: false},
	}

	for level, list := range levels {
		for _, tc := range tests {
			t.Run(level+"/"+tc.name, func(t *testing.T) {
				logs := captureLogs(t)
				resolver := &fakeResolver{
					repos: map[string]repository.ComponentVersionRepository{
						"ok/component":    &fakeCVRepo{versions: []string{"v1.0.0"}},
						"other/component": &fakeCVRepo{versions: tc.otherVersions},
					},
				}

				got := list(t, resolver, tc.params)
				require.Len(t, got, 1)
				assert.Contains(t, got[0], "ok/component")

				out := logs.String()
				if tc.wantSkipped {
					assert.Contains(t, out, "no readable component versions")
					assert.Contains(t, out, "skipped 1 of 2 components")
				} else {
					assert.NotContains(t, out, "other/component")
					assert.NotContains(t, out, "skipped")
				}
			})
		}
	}
}
