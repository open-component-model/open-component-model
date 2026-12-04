package componentversion

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/runtime/versioning"
)

func TestDefaultOutputFormat(t *testing.T) {
	tests := []struct {
		name      string
		output    string
		outputSet bool
		pinned    bool
		recursive int
		want      string
	}{
		{name: "pinned unset uses tree", output: "table", pinned: true, want: "tree"},
		{name: "recursive unset uses tree", output: "table", recursive: -1, want: "tree"},
		{name: "repository unset uses table", output: "table", want: "table"},
		{name: "repo//comp unset uses table", output: "table", want: "table"},
		{name: "explicit output wins for a pinned reference", output: "yaml", outputSet: true, pinned: true, want: "yaml"},
		{name: "explicit table wins over recursive", output: "table", outputSet: true, recursive: -1, want: "table"},
		{name: "explicit json wins for a listing", output: "json", outputSet: true, want: "json"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, defaultOutputFormat(tt.output, tt.outputSet, tt.pinned, tt.recursive))
		})
	}
}

func TestNeedsDescriptors(t *testing.T) {
	tests := []struct {
		name      string
		output    string
		recursive bool
		want      bool
	}{
		{name: "table does not fetch", output: "table", want: false},
		{name: "yaml fetches", output: "yaml", want: true},
		{name: "json fetches", output: "json", want: true},
		{name: "ndjson fetches", output: "ndjson", want: true},
		{name: "tree fetches", output: "tree", want: true},
		{name: "widetree fetches", output: "widetree", want: true},
		{name: "recursive forces fetch even for table", output: "table", recursive: true, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, needsDescriptors(tt.output, tt.recursive))
		})
	}
}

func TestRenderVersions(t *testing.T) {
	entries := []componentVersionEntry{
		{Component: "ocm.software/a", Version: "1.0.0"},
		{Component: "ocm.software/a", Version: "0.9.0"},
	}
	var buf strings.Builder
	require.NoError(t, renderVersions(&buf, entries))
	out := buf.String()
	assert.Contains(t, out, "ocm.software/a")
	assert.Contains(t, out, "1.0.0")
	assert.Contains(t, out, "0.9.0")
	// The table has no PROVIDER column.
	assert.NotContains(t, strings.ToUpper(out), "PROVIDER")
}

// A cancelled context must fail the listing instead of returning the
// components that finished before the cancellation as a complete result.
func TestListingRepository_CancelledContextFails(t *testing.T) {
	captureLogs(t)
	resolver := &fakeResolver{
		repos: map[string]repository.ComponentVersionRepository{
			"comp/a": &fakeCVRepo{versions: []string{"1.0.0"}},
		},
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	t.Run("versions", func(t *testing.T) {
		entries, err := collectComponentVersions(ctx, nil, resolver, []string{"comp/a"}, Params{}, versioning.Default())
		require.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, entries)
	})
	t.Run("full", func(t *testing.T) {
		roots, err := getIDsForComponentsFromRepository(ctx, nil, resolver, []string{"comp/a"}, Params{}, versioning.Default())
		require.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, roots)
	})
}

func TestCollectComponentVersions_SkipsUnreadableAndOrders(t *testing.T) {
	captureLogs(t)

	repoA := &fakeCVRepo{versions: []string{"1.9.0", "1.10.0"}}
	repoB := &fakeCVRepo{versions: []string{"2.0.0"}}
	resolver := &fakeResolver{
		repos: map[string]repository.ComponentVersionRepository{
			"comp/a": repoA,
			"comp/b": repoB,
		},
		errs: map[string]error{"no/access": &unauthorizedError{}},
	}

	entries, err := collectComponentVersions(t.Context(), nil, resolver,
		[]string{"comp/b", "comp/a", "no/access"}, Params{}, versioning.Default())
	require.NoError(t, err)

	// Ordered by component name, then version newest first.
	require.Equal(t, []componentVersionEntry{
		{Component: "comp/a", Version: "1.10.0"},
		{Component: "comp/a", Version: "1.9.0"},
		{Component: "comp/b", Version: "2.0.0"},
	}, entries)

	// The versions level must not fetch descriptors.
	assert.False(t, repoA.getCalled.Load(), "versions level must not call GetComponentVersion")
	assert.False(t, repoB.getCalled.Load(), "versions level must not call GetComponentVersion")
}

func TestCollectComponentVersions_AllFail(t *testing.T) {
	captureLogs(t)
	// Every component fails with the same underlying error, so it is reported
	// once instead of once per component.
	resolver := &fakeResolver{errs: map[string]error{
		"a": &unauthorizedError{},
		"b": &unauthorizedError{},
	}}
	_, err := collectComponentVersions(t.Context(), nil, resolver, []string{"a", "b"}, Params{}, versioning.Default())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "all 2 components failed")
	assert.Contains(t, err.Error(), "401 unauthorized")
	assert.NotContains(t, err.Error(), "a:")
}

func TestCollectComponentVersions_AllFailDifferentErrors(t *testing.T) {
	captureLogs(t)
	// Different underlying errors are joined so each component is reported.
	resolver := &fakeResolver{errs: map[string]error{
		"a": &unauthorizedError{},
		"b": errors.New("not found"),
	}}
	_, err := collectComponentVersions(t.Context(), nil, resolver, []string{"a", "b"}, Params{}, versioning.Default())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "a:")
	assert.Contains(t, err.Error(), "b:")
}

// TestCollectComponentVersions_ZeroMatchAndUnreadableIsNotAllFailed is the B2
// regression: a readable component whose versions a constraint excludes (a valid
// zero match) together with an unreadable component must not be reported as "all
// components failed". The listing returns the empty result and logs the skipped
// component at WARN.
func TestCollectComponentVersions_ZeroMatchAndUnreadableIsNotAllFailed(t *testing.T) {
	logs := captureLogs(t)
	resolver := &fakeResolver{
		repos: map[string]repository.ComponentVersionRepository{
			// 0.1.0 exists but the constraint excludes it: a valid zero match.
			"ok/component": &fakeCVRepo{versions: []string{"0.1.0"}},
		},
		errs: map[string]error{"no/access": &unauthorizedError{}},
	}
	entries, err := collectComponentVersions(t.Context(), nil, resolver,
		[]string{"ok/component", "no/access"},
		Params{constraint: ">=1.0.0"}, versioning.Default())
	require.NoError(t, err)
	assert.Empty(t, entries)

	out := logs.String()
	assert.Contains(t, out, "no/access")
	assert.Contains(t, out, "skipped 1 of 2 components")
}

// TestGetIDsForComponentsFromRepository_ZeroMatchAndUnreadableIsNotAllFailed is
// the B2 regression for the descriptor listing.
func TestGetIDsForComponentsFromRepository_ZeroMatchAndUnreadableIsNotAllFailed(t *testing.T) {
	logs := captureLogs(t)
	resolver := &fakeResolver{
		repos: map[string]repository.ComponentVersionRepository{
			"ok/component": &fakeCVRepo{versions: []string{"0.1.0"}},
		},
		errs: map[string]error{"no/access": &unauthorizedError{}},
	}
	roots, err := getIDsForComponentsFromRepository(t.Context(), nil, resolver,
		[]string{"ok/component", "no/access"},
		Params{constraint: ">=1.0.0"}, versioning.Default())
	require.NoError(t, err)
	assert.Empty(t, roots)

	out := logs.String()
	assert.Contains(t, out, "no/access")
	assert.Contains(t, out, "skipped 1 of 2 components")
}
