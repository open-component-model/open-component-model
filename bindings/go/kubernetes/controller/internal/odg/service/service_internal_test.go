package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/runtime/versioning"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

func TestNewNeedsWhatTheServicesWorkWith(t *testing.T) {
	_, err := New(Options{})
	require.ErrorContains(t, err, "a store is required")
}

func TestErrorsMatchTheirKindAndSayWhatIsWrong(t *testing.T) {
	for kind, err := range map[error]error{
		ErrInvalidArgument:  invalidf("page_size must be between %d and %d", 1, 500),
		ErrPermissionDenied: deniedf("no role permits %s", "it"),
		ErrNotFound:         notFoundf("task %d does not exist", 7),
		ErrConflict:         conflictf("task %d has not failed", 7),
	} {
		require.ErrorIs(t, err, kind)
		for _, other := range []error{ErrInvalidArgument, ErrPermissionDenied, ErrNotFound, ErrConflict} {
			if !errors.Is(other, kind) {
				require.NotErrorIs(t, err, other)
			}
		}
		assert.NotContains(t, err.Error(), "%")
	}
	assert.Equal(t, "task 7 does not exist", notFoundf("task %d does not exist", 7).Error())
	require.ErrorIs(t, badToken(store.ErrInvalidPageToken), ErrInvalidArgument, "a token the list did not issue is the caller's mistake")
	require.NoError(t, badToken(nil))
	other := errors.New("the database is gone")
	assert.Same(t, other, badToken(other))
}

func TestScopeOfRefusesAPrincipalWithoutAPermittingRole(t *testing.T) {
	reader, err := auth.NewBinding("reader", "a/.*")
	require.NoError(t, err)
	p := auth.Principal{Bindings: []auth.Binding{reader}}

	scope, err := scopeOf(p, readers)
	require.NoError(t, err)
	assert.True(t, scope.Matches("a/x"))

	for name, roles := range map[string][]string{"writers": writers, "admins": admins, "pushers": pushers} {
		_, err = scopeOf(p, roles)
		require.ErrorIs(t, err, ErrPermissionDenied, name)
	}
	_, err = scopeOf(p, everyone)
	require.NoError(t, err)
	_, err = scopeOf(auth.Principal{}, everyone)
	require.ErrorIs(t, err, ErrPermissionDenied, "a principal without any role")
}

func TestValidPolicyID(t *testing.T) {
	for id, want := range map[string]bool{
		"app": true, "a": true, "prod-eu-1.default.my-policy": true, "a_b.c-d": true, "0": true,
		strings.Repeat("a", 253): true,
		"":                       false, "App": false, "-app": false, "app-": false, ".app": false, "a/b": false, "a b": false,
		strings.Repeat("a", 254): false,
	} {
		assert.Equal(t, want, ValidPolicyID(id), "%q", id)
	}
}

// TestValidatePolicyIdentity pins the three forms that tie the id of a scan policy to
// its tenant, and that no id fits two tenants.
func TestValidatePolicyIdentity(t *testing.T) {
	origin := store.PolicyOrigin{Cluster: "prod", Namespace: "team-a", Name: "app.v2"}
	for name, tt := range map[string]struct {
		id, tenant string
		origin     store.PolicyOrigin
		wantErr    string
	}{
		"the empty tenant: one label":                {id: "app"},
		"the empty tenant: no dots":                  {id: "prod.app", wantErr: "one DNS label"},
		"the empty tenant: not the id of a mirror":   {id: "prod.team-a.app", wantErr: "one DNS label"},
		"the empty tenant: no underscore":            {id: "my_app", wantErr: "one DNS label"},
		"a tenant of one label":                      {id: "ci.app", tenant: "ci"},
		"a tenant of one label: its prefix":          {id: "app", tenant: "ci", wantErr: `"ci." followed by one DNS label`},
		"a tenant of one label: another's prefix":    {id: "cd.app", tenant: "ci", wantErr: `"ci." followed by one DNS label`},
		"a tenant of one label: no nested id":        {id: "ci.team.app", tenant: "ci", wantErr: `"ci." followed by one DNS label`},
		"a tenant of two labels":                     {id: "prod.team-a.app", tenant: "prod/team-a"},
		"a tenant of two labels: no dotted name":     {id: "prod.team-a.app.v2", tenant: "prod/team-a", wantErr: `"prod.team-a." followed by one DNS label`},
		"a tenant of two labels: another namespace":  {id: "prod.team-b.app", tenant: "prod/team-a", wantErr: `"prod.team-a." followed by one DNS label`},
		"a tenant of three labels":                   {id: "a.b.c.app", tenant: "a/b/c", wantErr: "not the tenant of a scan policy"},
		"a tenant with a dot":                        {id: "a.b.app", tenant: "a.b", wantErr: "not the tenant of a scan policy"},
		"a tenant in upper case":                     {id: "Prod.app", tenant: "Prod", wantErr: "not the id of a scan policy"},
		"a tenant that ends with a slash":            {id: "prod.app", tenant: "prod/", wantErr: "not the tenant of a scan policy"},
		"an id that is none":                         {id: "-app", wantErr: "not the id of a scan policy"},
		"an origin":                                  {id: "prod.team-a.app.v2", tenant: "prod/team-a", origin: origin},
		"an origin with a uid":                       {id: "prod.team-a.app.v2", tenant: "prod/team-a", origin: store.PolicyOrigin{Cluster: "prod", Namespace: "team-a", Name: "app.v2", ClusterUID: "uid-1"}},
		"an origin: the tenant of another namespace": {id: "prod.team-a.app.v2", tenant: "prod/team-b", origin: origin, wantErr: `has the tenant <cluster>/<namespace>: "prod/team-a"`},
		"an origin: the empty tenant":                {id: "prod.team-a.app.v2", origin: origin, wantErr: `has the tenant <cluster>/<namespace>: "prod/team-a"`},
		"an origin: another id":                      {id: "prod.team-a.other", tenant: "prod/team-a", origin: origin, wantErr: `has the id <cluster>.<namespace>.<name>: "prod.team-a.app.v2"`},
		"an origin without name":                     {id: "prod.team-a.app", tenant: "prod/team-a", origin: store.PolicyOrigin{Cluster: "prod", Namespace: "team-a"}, wantErr: "origin is complete or absent"},
		"an origin without cluster":                  {id: "prod.team-a.app", tenant: "prod/team-a", origin: store.PolicyOrigin{Namespace: "team-a", Name: "app"}, wantErr: "origin is complete or absent"},
		"a uid without origin":                       {id: "prod.team-a.app", tenant: "prod/team-a", origin: store.PolicyOrigin{ClusterUID: "uid-1"}, wantErr: "cluster_uid is given without an origin"},
		"an origin whose cluster has a dot":          {id: "a.b.ns.app", tenant: "a.b/ns", origin: store.PolicyOrigin{Cluster: "a.b", Namespace: "ns", Name: "app"}, wantErr: "not the tenant of a scan policy"},
		"an origin whose namespace is none":          {id: "prod.team_a.app", tenant: "prod/team-a", origin: store.PolicyOrigin{Cluster: "prod", Namespace: "team_a", Name: "app"}, wantErr: "origin.namespace"},
		"an origin whose name is none":               {id: "prod.team-a.app", tenant: "prod/team-a", origin: store.PolicyOrigin{Cluster: "prod", Namespace: "team-a", Name: "app..x"}, wantErr: "origin.name"},
		"an origin whose uid is too long":            {id: "prod.team-a.app", tenant: "prod/team-a", origin: store.PolicyOrigin{Cluster: "prod", Namespace: "team-a", Name: "app", ClusterUID: strings.Repeat("u", 64)}, wantErr: "origin.cluster_uid"},
	} {
		t.Run(name, func(t *testing.T) {
			err := ValidatePolicyIdentity(tt.id, tt.tenant, tt.origin)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrInvalidArgument)
			require.ErrorContains(t, err, tt.wantErr)
		})
	}

	t.Run("an id belongs to one tenant", func(t *testing.T) {
		tenants := []string{"", "a", "b", "a/b", "a/c", "b/a"}
		for _, id := range []string{"x", "a.x", "b.x", "a.b", "a.b.x", "a.c.x", "b.a.x", "a.b.c.x"} {
			var owners []string
			for _, tenant := range tenants {
				if ValidatePolicyIdentity(id, tenant, store.PolicyOrigin{}) == nil {
					owners = append(owners, tenant)
				}
			}
			assert.LessOrEqual(t, len(owners), 1, "id %q fits the tenants %q", id, owners)
		}
		// A mirror of a custom resource has the id a policy of the same tenant could have,
		// never that of another tenant.
		require.NoError(t, ValidatePolicyIdentity("a.b.x", "a/b", store.PolicyOrigin{Cluster: "a", Namespace: "b", Name: "x"}))
		require.Error(t, ValidatePolicyIdentity("a.b.x", "a", store.PolicyOrigin{}))
	})
}

func TestParseDuration(t *testing.T) {
	for value, want := range map[string]time.Duration{
		"0s": 0, "90m": 90 * time.Minute, "24h": 24 * time.Hour, "1h30m": 90 * time.Minute, "1.5h": 90 * time.Minute,
		"250ms": 250 * time.Millisecond, "5µs": 5 * time.Microsecond, "5us": 5 * time.Microsecond, "7ns": 7,
	} {
		got, err := ParseDuration(value)
		require.NoError(t, err, value)
		assert.Equal(t, want, got, value)
	}
	// What the pattern of the contract refuses is refused, also where time.ParseDuration
	// would read it.
	for _, value := range []string{"", "1d", "soon", "-5m", "5", "0", "+1h", ".5h", "1.h", "1h ", " 1h", "1H", "5μs", "9999999999h"} {
		_, err := ParseDuration(value)
		require.Error(t, err, "%q", value)
	}
}

func TestValidateSpec(t *testing.T) {
	valid := func() odgv2.ScanPolicySpec {
		return odgv2.ScanPolicySpec{Repository: []byte(`{"type":"OCIRepository/v1","baseUrl":"ghcr.io"}`), Component: "example.org/app"}
	}
	require.NoError(t, ValidateSpec(new(valid())))

	zero, two := 0, 2
	for name, tt := range map[string]struct {
		change  func(spec *odgv2.ScanPolicySpec)
		wantErr string
	}{
		"no component":                   {func(s *odgv2.ScanPolicySpec) { s.Component = "" }, "component is empty"},
		"no repository":                  {func(s *odgv2.ScanPolicySpec) { s.Repository = nil }, "spec.repository is required"},
		"a repository that is null":      {func(s *odgv2.ScanPolicySpec) { s.Repository = []byte(`null`) }, "spec.repository is required"},
		"a repository that is text":      {func(s *odgv2.ScanPolicySpec) { s.Repository = []byte(`"ghcr.io"`) }, "spec.repository is required"},
		"a repository that is cut":       {func(s *odgv2.ScanPolicySpec) { s.Repository = []byte(`{"type":`) }, "spec.repository is required"},
		"an empty exact version":         {func(s *odgv2.ScanPolicySpec) { s.Versions.Exact = []string{"1.0.0", ""} }, "spec.versions.exact"},
		"latest below one":               {func(s *odgv2.ScanPolicySpec) { s.Versions.Latest = &zero }, "versions.latest is 0, must be at least 1"},
		"an empty resource type":         {func(s *odgv2.ScanPolicySpec) { s.Resources.Types = []string{""} }, "spec.resources.types"},
		"an empty resource name":         {func(s *odgv2.ScanPolicySpec) { s.Resources.Names = []string{"a", ""} }, "spec.resources.names"},
		"an empty scanner name":          {func(s *odgv2.ScanPolicySpec) { s.Scanners = []string{""} }, "spec.scanners"},
		"an identity without attribute":  {func(s *odgv2.ScanPolicySpec) { s.Resources.Identities = []map[string]string{{"name": "img"}, {}} }, "spec.resources.identities[1] has no attribute"},
		"an identity with a nameless":    {func(s *odgv2.ScanPolicySpec) { s.Resources.Identities = []map[string]string{{"": "img"}} }, "spec.resources.identities[0]"},
		"an unknown mode":                {func(s *odgv2.ScanPolicySpec) { s.Mode = "source" }, "mode"},
		"a rescan interval that is none": {func(s *odgv2.ScanPolicySpec) { s.RescanInterval = "daily" }, "spec.rescan_interval"},
		"a negative rescan interval":     {func(s *odgv2.ScanPolicySpec) { s.RescanInterval = "-1h" }, "spec.rescan_interval"},
		"an interval in days":            {func(s *odgv2.ScanPolicySpec) { s.Interval = "1d" }, "spec.interval"},
		"an interval without unit":       {func(s *odgv2.ScanPolicySpec) { s.Interval = "0" }, "spec.interval"},
		"an interval with a sign":        {func(s *odgv2.ScanPolicySpec) { s.Interval = "+1h" }, "spec.interval"},
	} {
		t.Run(name, func(t *testing.T) {
			spec := valid()
			tt.change(&spec)
			err := ValidateSpec(&spec)
			require.ErrorIs(t, err, ErrInvalidArgument)
			require.ErrorContains(t, err, tt.wantErr)
		})
	}

	t.Run("everything a spec can say", func(t *testing.T) {
		spec := valid()
		spec.Versions = odgv2.VersionSelector{Constraint: ">=1.0.0", Latest: &two, ReleasedAfter: new(time.Now())}
		spec.Resources = odgv2.ResourceSelector{Types: []string{"ociImage"}, Names: []string{"img"}, Identities: []map[string]string{{"name": "img"}}}
		spec.Scanners, spec.Mode, spec.RescanInterval, spec.Interval = []string{"trivy"}, odgv2.ScanModeSbom, "24h", "1h30m"
		spec.Recursive, spec.Suspend = new(false), new(true)
		require.NoError(t, ValidateSpec(&spec))
	})
}

// TestSpecHasOneStoredForm pins that a spec is stored the same however it was sent: what
// the generated client writes for an empty selector is left out, and a repository
// specification is spelled with the canonical name of its type, whatever name the client
// used.
func TestSpecHasOneStoredForm(t *testing.T) {
	policies := Policies{&core{versioning: versioning.Default()}}
	terse := odgv2.ScanPolicySpec{Repository: []byte(`{"type":"OCIRepository/v1","baseUrl":"ghcr.io"}`), Component: "example.org/app"}
	verbose := terse
	verbose.Versions, verbose.Resources = odgv2.VersionSelector{Exact: []string{}}, odgv2.ResourceSelector{Types: []string{}, Identities: []map[string]string{}}
	verbose.Scanners, verbose.Mode, verbose.Interval = []string{}, "", ""

	first, _, err := policies.normalise(terse)
	require.NoError(t, err)
	second, _, err := policies.normalise(verbose)
	require.NoError(t, err)
	assert.Equal(t, string(first), string(second))
	assert.JSONEq(t, `{"component":"example.org/app","repository":{"type":"OCIRepository/v1","baseUrl":"ghcr.io"}}`, string(first))

	// What is given stays, also when it is the default.
	explicit := terse
	explicit.Recursive, explicit.Mode, explicit.RescanInterval = new(true), odgv2.ScanModeBinary, "0s"
	third, _, err := policies.normalise(explicit)
	require.NoError(t, err)
	assert.JSONEq(t, `{"component":"example.org/app","repository":{"type":"OCIRepository/v1","baseUrl":"ghcr.io"},"recursive":true,"mode":"binary","rescan_interval":"0s"}`, string(third))

	// Every name of the type of a registry is the same repository.
	for _, name := range []string{"OCIRepository", "OCI/v1", "OCI", "oci/v1", "oci", "OCIRegistry/v1", "OCIRegistry", "ociRegistry/v1", "ociRegistry"} {
		spelled := terse
		spelled.Repository = []byte(`{"baseUrl":"ghcr.io", "type":"` + name + `"}`)
		normal, read, err := policies.normalise(spelled)
		require.NoError(t, err, name)
		assert.Equal(t, string(first), string(normal), name)
		assert.True(t, read.registry, name)
	}

	for name, tt := range map[string]struct {
		change  func(spec *odgv2.ScanPolicySpec)
		wantErr string
	}{
		"a type the service does not read": {func(s *odgv2.ScanPolicySpec) { s.Repository = []byte(`{"type":"S3/v1","bucket":"b"}`) }, `spec.repository: type "S3/v1" is not a repository type the service reads`},
		"no type":                          {func(s *odgv2.ScanPolicySpec) { s.Repository = []byte(`{"baseUrl":"ghcr.io"}`) }, "spec.repository: it has no type"},
		"a registry without address":       {func(s *odgv2.ScanPolicySpec) { s.Repository = []byte(`{"type":"OCIRepository/v1"}`) }, "spec.repository: baseUrl is required"},
		"a constraint that is none":        {func(s *odgv2.ScanPolicySpec) { s.Versions.Constraint = ">=1.0.0 <" }, "spec.versions.constraint"},
	} {
		t.Run(name, func(t *testing.T) {
			spec := terse
			tt.change(&spec)
			_, _, err := policies.normalise(spec)
			require.ErrorIs(t, err, ErrInvalidArgument)
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

// TestRepositoryLocation pins the one conversion of a repository specification into the
// location the registry allow-list compares.
func TestRepositoryLocation(t *testing.T) {
	for specification, want := range map[string]string{
		`{"type":"OCIRepository/v1","baseUrl":"ghcr.io"}`:                                         "ghcr.io",
		`{"type":"OCIRepository/v1","baseUrl":"ghcr.io","subPath":"acme/ocm"}`:                    "ghcr.io/acme/ocm",
		`{"type":"OCIRepository/v1","baseUrl":"GHCR.io/acme/","subPath":"/ocm/"}`:                 "ghcr.io/acme/ocm",
		`{"type":"OCIRegistry","baseUrl":"https://registry.example.org:443","subPath":"ocm"}`:     "registry.example.org/ocm",
		`{"type":"oci","baseUrl":"http://registry.example.org:5000"}`:                             "registry.example.org:5000",
		`{"type":"OCIRepository/v1","baseUrl":"oci://registry.example.org:5000/a","subPath":"b"}`: "registry.example.org:5000/a/b",
		`{"type":"OCIRepository/v1","baseUrl":"registry.example.org:5000","subPath":"ocm"}`:       "registry.example.org:5000/ocm",
	} {
		read, err := readRepository([]byte(specification))
		require.NoError(t, err, specification)
		require.NoError(t, read.locationErr, specification)
		assert.True(t, read.registry, specification)
		assert.Equal(t, want, read.location.String(), specification)
	}

	archive, err := readRepository([]byte(`{"type":"CTF","filePath":"/data/archive.ctf"}`))
	require.NoError(t, err)
	assert.False(t, archive.registry)
	assert.True(t, archive.location.IsZero())
	assert.Contains(t, string(archive.specification), `"CommonTransportFormat/v1"`)

	// An address that is no location is still a repository; who may use it decides the
	// allow-list.
	odd, err := readRepository([]byte(`{"type":"OCIRepository/v1","baseUrl":"ghcr.io","subPath":"a/../b"}`))
	require.NoError(t, err)
	require.Error(t, odd.locationErr)
	assert.True(t, odd.location.IsZero())
}

// TestPermitted pins what the registry allow-list of a tenant makes of the repository
// of a scan policy.
func TestPermitted(t *testing.T) {
	access, err := odgv1alpha1.CompileAccess([]odgv1alpha1.Tenant{
		{Pattern: "prod/team-a", Repositories: []string{"ghcr.io/acme", "registry.example.org:5000"}},
		{Pattern: "sandbox/.*", Repositories: []string{}},
		{Pattern: "prod/platform", Repositories: []string{"*"}},
	})
	require.NoError(t, err)
	restricted, open := &core{access: access}, &core{}
	const (
		allowed  = `{"type":"OCIRepository/v1","baseUrl":"ghcr.io","subPath":"acme/ocm"}`
		sibling  = `{"type":"OCIRepository/v1","baseUrl":"ghcr.io","subPath":"acme-evil/ocm"}`
		ported   = `{"type":"OCIRegistry","baseUrl":"http://registry.example.org:5000"}`
		archive  = `{"type":"CTF","filePath":"/data/archive.ctf"}`
		unlocate = `{"type":"OCIRepository/v1","baseUrl":"ghcr.io","subPath":"acme/../other"}`
	)
	for name, tt := range map[string]struct {
		tenant, repository string
		wantErr            string
	}{
		"a location of the list":                {"prod/team-a", allowed, ""},
		"a location of the list, with its port": {"prod/team-a", ported, ""},
		"a location beside the list":            {"prod/team-a", sibling, `tenant "prod/team-a" may not read repository ghcr.io/acme-evil/ocm`},
		"an archive":                            {"prod/team-a", archive, "an archive repository cannot be used"},
		"an address that is no location":        {"prod/team-a", unlocate, "its address is no location"},
		"a tenant that may read nothing":        {"sandbox/x", allowed, `tenant "sandbox/x" may not read repository ghcr.io/acme/ocm`},
		"a tenant that may read everything":     {"prod/platform", sibling, ""},
		"its archive":                           {"prod/platform", archive, ""},
		"a tenant no entry names":               {"prod/team-b", sibling, ""},
		"its archive too":                       {"prod/team-b", archive, ""},
		"the empty tenant":                      {"", unlocate, ""},
	} {
		t.Run(name, func(t *testing.T) {
			read, err := readRepository([]byte(tt.repository))
			require.NoError(t, err)
			require.NoError(t, open.permitted(tt.tenant, read), "without an allow-list nobody is restricted")
			err = restricted.permitted(tt.tenant, read)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrRepositoryNotAllowed, "the refusal is about the repository, whoever asks")
			require.NotErrorIs(t, err, ErrPermissionDenied)
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestSelectorFilter(t *testing.T) {
	tenant := "prod/team-a"
	filter, err := selectorFilter(Selector{Tenant: &tenant, Resource: scan.Resource{
		ComponentName: "example.org/app", ComponentVersion: "1.0.0", Name: "img", Version: "1.2.3", Type: "ociImage",
		ExtraIdentity: map[string]string{"os": "linux", "architecture": "amd64"}, Digest: "sha256:abc", Kind: "source",
	}})
	require.NoError(t, err)
	require.NotNil(t, filter.ExtraIdentityKey)
	assert.Equal(t, scan.NormaliseExtraIdentity(map[string]string{"os": "linux", "architecture": "amd64"}, false), *filter.ExtraIdentityKey)
	filter.ExtraIdentityKey = nil
	assert.Equal(t, store.ResourceFilter{
		Tenant: &tenant, ComponentName: "example.org/app", ComponentVersion: "1.0.0", Kind: "source", Name: "img", Type: "ociImage",
		Version: "1.2.3", Digest: "sha256:abc",
	}, filter)

	// What a selector does not give does not narrow, with one exception: the extra
	// identity is compared as a whole, so none selects resources without one.
	for name, identity := range map[string]map[string]string{"absent": nil, "empty": {}} {
		filter, err = selectorFilter(Selector{Resource: scan.Resource{Name: "img", Type: "ociImage", ExtraIdentity: identity}})
		require.NoError(t, err, name)
		require.NotNil(t, filter.ExtraIdentityKey, name)
		assert.Empty(t, *filter.ExtraIdentityKey, name)
		filter.ExtraIdentityKey = nil
		assert.Equal(t, store.ResourceFilter{Name: "img", Type: "ociImage"}, filter, name)
	}

	for name, selector := range map[string]scan.Resource{
		"no name":         {Type: "ociImage"},
		"no type":         {Name: "img"},
		"an unknown kind": {Name: "img", Type: "ociImage", Kind: "binary"},
	} {
		_, err := selectorFilter(Selector{Resource: selector})
		require.ErrorIs(t, err, ErrInvalidArgument, name)
	}
	assert.Equal(t, "example.org/app:1.0.0 img:1.2.3", describe(Selector{Resource: scan.Resource{
		ComponentName: "example.org/app", ComponentVersion: "1.0.0", Name: "img", Version: "1.2.3",
	}}))
	assert.Equal(t, "img", describe(Selector{Resource: scan.Resource{Name: "img"}}))
	assert.Equal(t, "img (architecture:arm64)", describe(Selector{Resource: scan.Resource{Name: "img", ExtraIdentity: map[string]string{"architecture": "arm64"}}}))
}

// TestRequestLimits pins the limits of the contract on what a request names.
func TestRequestLimits(t *testing.T) {
	named := make([]Selector, 0, MaxSelectors+1)
	for range MaxSelectors {
		named = append(named, Selector{Resource: scan.Resource{Name: "img", Type: "ociImage"}})
	}
	require.NoError(t, checkSelectors(named))
	err := checkSelectors(append(named, named[0]))
	require.ErrorIs(t, err, ErrInvalidArgument)
	require.ErrorContains(t, err, "201 resources are named, at most 200")

	require.NoError(t, checkIDs(make([]int64, MaxResourceIDs)))
	err = checkIDs(make([]int64, MaxResourceIDs+1))
	require.ErrorIs(t, err, ErrInvalidArgument)
	require.ErrorContains(t, err, "1001 ids are given, at most 1000")

	assert.Len(t, selectors([]scan.Resource{{Name: "a"}}, []Selector{{Resource: scan.Resource{Name: "b"}}}), 2)
}

// TestAmbiguous pins what a selector that should name one resource is told when it
// matches several: the tenants, when it is the same resource in each of them.
func TestAmbiguous(t *testing.T) {
	usage := func(tenant, version string) store.TrackedResource {
		var tracked store.TrackedResource
		tracked.Tenant = tenant
		tracked.Resource.Resource = scan.Resource{ComponentName: "example.org/app", ComponentVersion: "1.0.0", Name: "img", Type: "ociImage", Version: version}
		return tracked
	}
	selector := Selector{Resource: scan.Resource{ComponentName: "example.org/app", Name: "img", Type: "ociImage"}}

	err := ambiguous(selector, []store.TrackedResource{usage("prod/team-b", "1"), usage("", "1"), usage("prod/team-a", "1")}, false)
	require.ErrorIs(t, err, ErrInvalidArgument)
	assert.Equal(t, `resource example.org/app img exists in the tenants "", "prod/team-a", "prod/team-b"; say which is meant with tenant, `+
		`or name the resource by its id (resource_ids)`, err.Error())

	err = ambiguous(selector, []store.TrackedResource{usage("prod/team-a", "1"), usage("prod/team-a", "2")}, false)
	require.ErrorIs(t, err, ErrInvalidArgument)
	require.ErrorContains(t, err, "matches 2 resources; name the component version, the version, the kind or the tenant")

	err = ambiguous(selector, []store.TrackedResource{usage("a", "1"), usage("b", "1")}, true)
	require.ErrorContains(t, err, "matches more than 2 resources", "what was not read may be anything")
}

func TestWorstOpen(t *testing.T) {
	severity, value := WorstOpen(3, "HIGH", 4)
	assert.Equal(t, "HIGH", severity)
	assert.Equal(t, 4, value)
	severity, value = WorstOpen(0, "HIGH", 4)
	assert.Equal(t, SummaryClean, severity, "nothing open is clean, whatever was the worst")
	assert.Zero(t, value)
}

// licencePolicy is the built-in triage policy with a configuration for licences whose
// "postpone" categorisation takes its deadline from the decision.
func licencePolicy(t *testing.T) triage.Policy {
	t.Helper()
	added, err := triage.Load(strings.NewReader(`
- type: finding/license
  categorisations:
    - {id: NONE, display_name: None, value: 0, rescoring: manual}
    - {id: LATER, display_name: Later, value: 1, allowed_processing_time: input, rescoring: manual}
    - {id: AUTO, display_name: Auto, value: 2, rescoring: automatic}
    - {id: BLOCKER, display_name: Blocker, value: 16, allowed_processing_time: 0, selector: {license_names: ["GPL-.*"]}}
`))
	require.NoError(t, err)
	policy, err := triage.NewPolicy(append(triage.DefaultConfig(), added...), nil)
	require.NoError(t, err)
	return policy
}

func TestPrepareRescoring(t *testing.T) {
	policy := licencePolicy(t)
	usage := scan.Resource{
		ComponentName: "example.org/app", ComponentVersion: "1.0.0", Name: "img", Version: "1.2.3", Type: "ociImage",
		ExtraIdentity: map[string]string{"architecture": "amd64", "version": "1.2.3"},
	}
	valid := func() NewRescoring {
		return NewRescoring{
			Tenant: "a/x", FindingType: scan.FindingTypeVulnerability, Subject: map[string]any{"package_name": "openssl", "cve": "CVE-2024-0001"},
			Scope: triage.ScopeArtefact, Resource: usage, Severity: "NONE", Comment: "not reachable",
		}
	}

	t.Run("what the scope binds is taken from the resource", func(t *testing.T) {
		for scope, want := range map[triage.Scope]triage.RescoringScope{
			triage.ScopeGlobal:    {Scope: triage.ScopeGlobal},
			triage.ScopeComponent: {Scope: triage.ScopeComponent, ComponentName: "example.org/app"},
			triage.ScopeArtefact: {
				Scope: triage.ScopeArtefact, ComponentName: "example.org/app", ResourceName: "img", ExtraIdentityKey: "architecture:amd64", Kind: scan.KindResource,
			},
			triage.ScopeSingle: {
				Scope: triage.ScopeSingle, ComponentName: "example.org/app", ResourceName: "img", ExtraIdentityKey: "architecture:amd64",
				Kind: scan.KindResource, ResourceVersion: "1.2.3", ComponentVersion: "1.0.0",
			},
		} {
			in := valid()
			in.Scope = scope
			got, err := prepareRescoring(policy, in)
			require.NoError(t, err, scope)
			assert.Equal(t, want, got.Scope, scope)
			// The store wants the extra identity the key was made of, and none for a scope
			// that binds no resource.
			assert.Equal(t, got.Scope.ExtraIdentityKey, scan.NormaliseExtraIdentity(got.ExtraIdentity, true), scope)
			if triage.Rank(scope) < triage.Rank(triage.ScopeArtefact) {
				assert.Nil(t, got.ExtraIdentity, scope)
			}
			assert.Equal(t, "a/x", got.Tenant)
			assert.Equal(t, []string{RuleCustomRescoring}, got.MatchingRules, "a decision of a person")
			assert.Equal(t, map[string]any{"package_name": "openssl", "cve": "CVE-2024-0001"}, got.Selector)
		}
	})

	t.Run("what is given is kept", func(t *testing.T) {
		in := valid()
		due, allowed := time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC), 48*time.Hour
		in.Resource.Kind, in.MatchingRules, in.DueDate, in.AllowedProcessingTime = scan.KindSource, []string{"rule-1"}, &due, &allowed
		got, err := prepareRescoring(policy, in)
		require.NoError(t, err)
		assert.Equal(t, scan.KindSource, got.Scope.Kind)
		assert.Equal(t, []string{"rule-1"}, got.MatchingRules)
		assert.Equal(t, &due, got.DueDate)
		assert.Equal(t, &allowed, got.AllowedProcessingTime)
	})

	negative := -time.Second
	someday := time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC)
	for name, tt := range map[string]struct {
		change  func(in *NewRescoring)
		wantErr string
	}{
		"no finding type":                 {func(in *NewRescoring) { in.FindingType = "" }, "finding_type is required"},
		"a type the policy does not have": {func(in *NewRescoring) { in.FindingType = "finding/malware" }, `does not configure finding type "finding/malware"`},
		"no severity":                     {func(in *NewRescoring) { in.Severity = "" }, "severity is required"},
		"a severity of another type":      {func(in *NewRescoring) { in.Severity = "BLOCKER" }, `severity "BLOCKER" is not a categorisation of finding/vulnerability`},
		"a severity nobody may choose": {func(in *NewRescoring) {
			in.FindingType, in.Subject, in.Severity = scan.FindingTypeLicense, map[string]any{"package_name": "busybox", "license": map[string]any{"name": "GPL-2.0"}}, "BLOCKER"
		}, `cannot be chosen by a person`},
		"a severity only a rule set may choose": {func(in *NewRescoring) {
			in.FindingType, in.Subject, in.Severity = scan.FindingTypeLicense, map[string]any{"package_name": "busybox", "license": map[string]any{"name": "GPL-2.0"}}, "AUTO"
		}, `cannot be chosen by a person`},
		"a deadline that is to be given": {func(in *NewRescoring) {
			in.FindingType, in.Subject, in.Severity = scan.FindingTypeLicense, map[string]any{"package_name": "busybox", "license": map[string]any{"name": "GPL-2.0"}}, "LATER"
		}, "due_date is required"},
		"no comment":                   {func(in *NewRescoring) { in.Comment = "  " }, "comment is required"},
		"a negative processing time":   {func(in *NewRescoring) { in.AllowedProcessingTime = &negative }, "must not be negative"},
		"an unknown scope":             {func(in *NewRescoring) { in.Scope = "universe" }, `scope "universe"`},
		"an unknown kind":              {func(in *NewRescoring) { in.Resource.Kind = "binary" }, `resource.kind "binary"`},
		"a scope without its resource": {func(in *NewRescoring) { in.Resource = scan.Resource{ComponentName: "example.org/app"} }, `does not name what scope "artefact" binds`},
		"a component scope without it": {func(in *NewRescoring) { in.Scope, in.Resource = triage.ScopeComponent, scan.Resource{} }, `does not name what scope "component" binds`},
		"a subject that names nothing": {func(in *NewRescoring) { in.Subject = map[string]any{"package_name": "openssl"} }, "subject"},
		"no subject":                   {func(in *NewRescoring) { in.Subject = nil }, "subject"},
	} {
		t.Run(name, func(t *testing.T) {
			in := valid()
			tt.change(&in)
			_, err := prepareRescoring(policy, in)
			require.ErrorIs(t, err, ErrInvalidArgument)
			require.ErrorContains(t, err, tt.wantErr)
		})
	}

	t.Run("a deadline that is given with the decision", func(t *testing.T) {
		in := valid()
		in.FindingType, in.Subject, in.Severity = scan.FindingTypeLicense, map[string]any{"package_name": "busybox", "license": map[string]any{"name": "GPL-2.0"}}, "LATER"
		in.DueDate = &someday
		_, err := prepareRescoring(policy, in)
		require.NoError(t, err)
	})
}

func TestAuthorOf(t *testing.T) {
	author, err := authorOf(auth.Principal{
		UserID: "0b8f8a52-6f0c-4b0e-9d9c-1f6f3a2e4d5c", Issuer: "https://idp.example.org", Subject: "sub-1", Email: "a@example.org", DisplayName: "A",
	})
	require.NoError(t, err)
	assert.JSONEq(t, `{"id":"0b8f8a52-6f0c-4b0e-9d9c-1f6f3a2e4d5c","issuer":"https://idp.example.org","subject":"sub-1","email":"a@example.org","display_name":"A"}`, string(author))
	author, err = authorOf(auth.Anonymous())
	require.NoError(t, err)
	assert.JSONEq(t, `{"id":"anonymous","subject":"anonymous","display_name":"anonymous"}`, string(author))
}

// TestRuleSetProposal pins when the rescoring rule set of the policy has something to
// propose: for a vulnerability with a vector, when a rule matches the risk profile.
func TestRuleSetProposal(t *testing.T) {
	policy := licencePolicy(t)
	public := triage.RiskProfile{NetworkExposure: triage.NetworkExposurePublic}
	private := triage.RiskProfile{NetworkExposure: triage.NetworkExposurePrivate}
	vulnerability := func(vector map[string]any) *group {
		g := &group{findingType: scan.FindingTypeVulnerability, data: map[string]any{"package_name": "openssl", "cve": "CVE-2024-0001", "cvss": vector}}
		g.first.Severity = "CRITICAL"
		return g
	}
	network := map[string]any{
		"access_vector": "N", "attack_complexity": "L", "privileges_required": "N", "user_interaction": "N",
		"scope": "U", "confidentiality": "H", "integrity": "H", "availability": "H",
	}

	severity, rules, ok := ruleSetProposal(context.Background(), policy, private, vulnerability(network))
	if assert.True(t, ok, "a vulnerability that needs the network is less severe where nothing is exposed") {
		assert.Equal(t, "NONE", severity)
		assert.Equal(t, []string{"network-exposure-private"}, rules)
	}

	_, _, ok = ruleSetProposal(context.Background(), policy, public, vulnerability(network))
	assert.False(t, ok, "no rule lowers what is reachable from where it is exposed")
	_, _, ok = ruleSetProposal(context.Background(), policy, private, vulnerability(nil))
	assert.False(t, ok, "without a vector the rule set has nothing to go by")
	_, _, ok = ruleSetProposal(context.Background(), policy, triage.RiskProfile{}, vulnerability(network))
	assert.False(t, ok, "an empty profile matches no rule")
	licence := &group{findingType: scan.FindingTypeLicense, data: map[string]any{"package_name": "busybox"}}
	_, _, ok = ruleSetProposal(context.Background(), policy, private, licence)
	assert.False(t, ok, "the type has no rule set")
}

func TestRiskProfileComesFromTheLabelsOfTheResource(t *testing.T) {
	profile, ok := riskProfile(context.Background(), store.Resource{
		Labels: []byte(`[{"name":"other","value":1},{"name":"security.ocm.software/risk-profile","value":{"network_exposure":"private","user_interaction":"gardener-operator"}}]`),
	})
	require.True(t, ok)
	assert.Equal(t, triage.NetworkExposurePrivate, profile.NetworkExposure)
	assert.Equal(t, triage.UserInteractionOperator, profile.UserInteraction)

	for name, labels := range map[string]string{
		"no labels":              ``,
		"no profile":             `[{"name":"other","value":1}]`,
		"labels that are none":   `{"name":"x"}`,
		"a profile that is none": `[{"name":"security.ocm.software/risk-profile","value":"public"}]`,
	} {
		_, ok := riskProfile(context.Background(), store.Resource{Labels: []byte(labels)})
		assert.False(t, ok, name)
	}
}
