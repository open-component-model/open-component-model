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
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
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

func TestParseDuration(t *testing.T) {
	for value, want := range map[string]time.Duration{"0s": 0, "90m": 90 * time.Minute, "24h": 24 * time.Hour, "1h30m": 90 * time.Minute, "1.5h": 90 * time.Minute} {
		got, err := ParseDuration(value)
		require.NoError(t, err, value)
		assert.Equal(t, want, got, value)
	}
	for _, value := range []string{"", "1d", "soon", "-5m", "5"} {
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
		"no component":                   {func(s *odgv2.ScanPolicySpec) { s.Component = "" }, "spec.component is required"},
		"no repository":                  {func(s *odgv2.ScanPolicySpec) { s.Repository = nil }, "spec.repository is required"},
		"a repository that is null":      {func(s *odgv2.ScanPolicySpec) { s.Repository = []byte(`null`) }, "spec.repository is required"},
		"a repository that is text":      {func(s *odgv2.ScanPolicySpec) { s.Repository = []byte(`"ghcr.io"`) }, "spec.repository is required"},
		"a repository that is cut":       {func(s *odgv2.ScanPolicySpec) { s.Repository = []byte(`{"type":`) }, "spec.repository is required"},
		"an empty exact version":         {func(s *odgv2.ScanPolicySpec) { s.Versions.Exact = []string{"1.0.0", ""} }, "spec.versions.exact"},
		"latest below one":               {func(s *odgv2.ScanPolicySpec) { s.Versions.Latest = &zero }, "spec.versions.latest must be at least 1"},
		"an empty resource type":         {func(s *odgv2.ScanPolicySpec) { s.Resources.Types = []string{""} }, "spec.resources.types"},
		"an empty resource name":         {func(s *odgv2.ScanPolicySpec) { s.Resources.Names = []string{"a", ""} }, "spec.resources.names"},
		"an empty scanner name":          {func(s *odgv2.ScanPolicySpec) { s.Scanners = []string{""} }, "spec.scanners"},
		"an unknown mode":                {func(s *odgv2.ScanPolicySpec) { s.Mode = "source" }, `spec.mode "source"`},
		"a rescan interval that is none": {func(s *odgv2.ScanPolicySpec) { s.RescanInterval = "daily" }, "spec.rescan_interval"},
		"a negative rescan interval":     {func(s *odgv2.ScanPolicySpec) { s.RescanInterval = "-1h" }, "spec.rescan_interval"},
		"an interval in days":            {func(s *odgv2.ScanPolicySpec) { s.Interval = "1d" }, "spec.interval"},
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
// the generated client writes for an empty selector is left out.
func TestSpecHasOneStoredForm(t *testing.T) {
	policies := Policies{&core{validateRepository: func(specification []byte) error {
		if strings.Contains(string(specification), "OCIRegistry") {
			return errors.New("unsupported type OCIRegistry/v1")
		}
		return nil
	}}}
	terse := odgv2.ScanPolicySpec{Repository: []byte(`{"type":"OCIRepository/v1","baseUrl":"ghcr.io"}`), Component: "example.org/app"}
	verbose := terse
	verbose.Versions, verbose.Resources = odgv2.VersionSelector{Exact: []string{}}, odgv2.ResourceSelector{Types: []string{}, Identities: []map[string]string{}}
	verbose.Scanners, verbose.Mode, verbose.Interval = []string{}, "", ""

	first, err := policies.normalise(terse)
	require.NoError(t, err)
	second, err := policies.normalise(verbose)
	require.NoError(t, err)
	assert.Equal(t, string(first), string(second))
	assert.JSONEq(t, `{"component":"example.org/app","repository":{"type":"OCIRepository/v1","baseUrl":"ghcr.io"}}`, string(first))

	// What is given stays, also when it is the default.
	explicit := terse
	explicit.Recursive, explicit.Mode, explicit.RescanInterval = new(true), odgv2.ScanModeBinary, "0s"
	third, err := policies.normalise(explicit)
	require.NoError(t, err)
	assert.JSONEq(t, `{"component":"example.org/app","repository":{"type":"OCIRepository/v1","baseUrl":"ghcr.io"},"recursive":true,"mode":"binary","rescan_interval":"0s"}`, string(third))

	legacy := terse
	legacy.Repository = []byte(`{"type":"OCIRegistry/v1","baseUrl":"ghcr.io"}`)
	_, err = policies.normalise(legacy)
	require.ErrorIs(t, err, ErrInvalidArgument)
	require.ErrorContains(t, err, "spec.repository: unsupported type OCIRegistry/v1")
}

func TestSelectorFilter(t *testing.T) {
	filter, err := selectorFilter(scan.Resource{
		ComponentName: "example.org/app", ComponentVersion: "1.0.0", Name: "img", Version: "1.2.3", Type: "ociImage",
		ExtraIdentity: map[string]string{"os": "linux", "architecture": "amd64"}, Digest: "sha256:abc", Kind: "source",
	})
	require.NoError(t, err)
	require.NotNil(t, filter.ExtraIdentityKey)
	assert.Equal(t, scan.NormaliseExtraIdentity(map[string]string{"os": "linux", "architecture": "amd64"}, false), *filter.ExtraIdentityKey)
	filter.ExtraIdentityKey = nil
	assert.Equal(t, store.ResourceFilter{
		ComponentName: "example.org/app", ComponentVersion: "1.0.0", Kind: "source", Name: "img", Type: "ociImage", Version: "1.2.3", Digest: "sha256:abc",
	}, filter)

	filter, err = selectorFilter(scan.Resource{Name: "img", Type: "ociImage"})
	require.NoError(t, err)
	assert.Equal(t, store.ResourceFilter{Name: "img", Type: "ociImage"}, filter, "what a selector does not give does not narrow")

	for name, selector := range map[string]scan.Resource{
		"no name":         {Type: "ociImage"},
		"no type":         {Name: "img"},
		"an unknown kind": {Name: "img", Type: "ociImage", Kind: "binary"},
	} {
		_, err := selectorFilter(selector)
		require.ErrorIs(t, err, ErrInvalidArgument, name)
	}
	assert.Equal(t, "example.org/app:1.0.0 img:1.2.3", describe(scan.Resource{ComponentName: "example.org/app", ComponentVersion: "1.0.0", Name: "img", Version: "1.2.3"}))
	assert.Equal(t, "img", describe(scan.Resource{Name: "img"}))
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
