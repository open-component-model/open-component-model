package triage_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

func TestScopeFor(t *testing.T) {
	res := usage()
	tests := []struct {
		scope triage.Scope
		rank  int
		want  triage.RescoringScope
	}{
		{scope: triage.ScopeGlobal, rank: 0, want: triage.RescoringScope{Scope: triage.ScopeGlobal}},
		{scope: triage.ScopeComponent, rank: 1, want: triage.RescoringScope{Scope: triage.ScopeComponent, ComponentName: "example.org/app"}},
		{scope: triage.ScopeArtefact, rank: 2, want: triage.RescoringScope{
			Scope: triage.ScopeArtefact, ComponentName: "example.org/app", ResourceName: "img", ExtraIdentityKey: "architecture:amd64", Kind: scan.KindResource,
		}},
		{scope: triage.ScopeSingle, rank: 3, want: triage.RescoringScope{
			Scope: triage.ScopeSingle, ComponentName: "example.org/app", ResourceName: "img", ExtraIdentityKey: "architecture:amd64",
			ResourceVersion: "1.1.0", ComponentVersion: "1.1.0", Kind: scan.KindResource,
		}},
	}
	for _, tt := range tests {
		t.Run(string(tt.scope), func(t *testing.T) {
			assert.Equal(t, tt.rank, triage.Rank(tt.scope))
			assert.True(t, tt.scope.Valid())
			got := triage.ScopeFor(res, tt.scope)
			assert.Equal(t, tt.want, got)
			require.NoError(t, got.Validate())
			assert.True(t, got.Applies(res))
		})
	}
	assert.Equal(t, -1, triage.Rank("universe"))
	assert.False(t, triage.Scope("universe").Valid())
	assert.False(t, triage.RescoringScope{Scope: "universe"}.Applies(res))
}

func TestScopeApplies(t *testing.T) {
	change := func(change func(r *scan.Resource)) scan.Resource {
		r := usage()
		change(&r)
		return r
	}
	otherComponent := change(func(r *scan.Resource) { r.ComponentName = "example.org/other" })
	otherComponentVersion := change(func(r *scan.Resource) { r.ComponentVersion = "1.2.0" })
	noComponentVersion := change(func(r *scan.Resource) { r.ComponentVersion = "" })
	otherName := change(func(r *scan.Resource) { r.Name = "sidecar" })
	otherVersion := change(func(r *scan.Resource) {
		r.Version = "1.2.0"
		r.ExtraIdentity = map[string]string{"architecture": "amd64", "version": "1.2.0"}
	})
	otherArchitecture := change(func(r *scan.Resource) { r.ExtraIdentity = map[string]string{"architecture": "arm64"} })
	otherType := change(func(r *scan.Resource) { r.Type = "helmChart" })

	tests := []struct {
		name  string
		scope triage.Scope
		res   scan.Resource
		want  bool
	}{
		{name: "global applies anywhere", scope: triage.ScopeGlobal, res: otherComponent, want: true},
		{name: "component: another component", scope: triage.ScopeComponent, res: otherComponent, want: false},
		{name: "component: another resource of it", scope: triage.ScopeComponent, res: otherName, want: true},
		{name: "component: another version of it", scope: triage.ScopeComponent, res: otherComponentVersion, want: true},
		{name: "artefact: another resource", scope: triage.ScopeArtefact, res: otherName, want: false},
		{name: "artefact: another version of the resource", scope: triage.ScopeArtefact, res: otherVersion, want: true},
		{name: "artefact: the same name with another extra identity", scope: triage.ScopeArtefact, res: otherArchitecture, want: false},
		{name: "artefact: the resource type is not compared", scope: triage.ScopeArtefact, res: otherType, want: true},
		{name: "single: another version of the resource", scope: triage.ScopeSingle, res: otherVersion, want: false},
		{name: "single: the same resource version in another component version", scope: triage.ScopeSingle, res: otherComponentVersion, want: false},
		{name: "single: a usage that names no component version", scope: triage.ScopeSingle, res: noComponentVersion, want: true},
		{name: "single: the usage itself", scope: triage.ScopeSingle, res: usage(), want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, triage.ScopeFor(usage(), tt.scope).Applies(tt.res))
		})
	}

	t.Run("a scope without extra identity applies to every extra identity of the resource", func(t *testing.T) {
		plain := usage()
		plain.ExtraIdentity = nil
		scope := triage.ScopeFor(plain, triage.ScopeArtefact)
		assert.Empty(t, scope.ExtraIdentityKey)
		assert.True(t, scope.Applies(usage()))
		assert.True(t, scope.Applies(otherArchitecture))
	})
}

func TestScopeValidate(t *testing.T) {
	require.ErrorContains(t, triage.RescoringScope{Scope: "universe"}.Validate(), `unknown scope "universe"`)
	require.ErrorContains(t, triage.RescoringScope{Scope: triage.ScopeComponent}.Validate(), "needs a component name")
	require.ErrorContains(t, triage.RescoringScope{Scope: triage.ScopeArtefact, ComponentName: "c"}.Validate(), "needs a resource name")
	require.ErrorContains(t, triage.RescoringScope{Scope: triage.ScopeSingle, ComponentName: "c", ResourceName: "r"}.Validate(), "needs a resource version")
	require.ErrorContains(t, triage.RescoringScope{Scope: triage.ScopeGlobal, Kind: "binary"}.Validate(), `unknown artefact kind "binary"`)
	require.NoError(t, triage.RescoringScope{Scope: triage.ScopeGlobal}.Validate())
}

// TestScopeBindsTheKind: a rescoring of a source does not apply to a resource of the
// same name, and the other way round. Scopes that name no artefact bind no kind.
func TestScopeBindsTheKind(t *testing.T) {
	source := usage()
	source.Kind = scan.KindSource
	running := usage()
	running.Kind = scan.KindRuntime
	explicit := usage()
	explicit.Kind = scan.KindResource

	for _, scope := range []triage.Scope{triage.ScopeArtefact, triage.ScopeSingle} {
		ofSource := triage.ScopeFor(source, scope)
		assert.Equal(t, scan.KindSource, ofSource.Kind, scope)
		require.NoError(t, ofSource.Validate())
		assert.True(t, ofSource.Applies(source), scope)
		assert.False(t, ofSource.Applies(usage()), scope)
		assert.False(t, ofSource.Applies(running), scope)

		ofResource := triage.ScopeFor(usage(), scope)
		assert.Equal(t, scan.KindResource, ofResource.Kind, "a kind that is not set is a resource")
		assert.True(t, ofResource.Applies(explicit), scope)
		assert.False(t, ofResource.Applies(source), scope)

		anyKind := ofResource
		anyKind.Kind = ""
		assert.True(t, anyKind.Applies(source), "a scope that names no kind applies to every kind")
	}
	for _, scope := range []triage.Scope{triage.ScopeGlobal, triage.ScopeComponent} {
		ofSource := triage.ScopeFor(source, scope)
		assert.Empty(t, ofSource.Kind, scope)
		assert.True(t, ofSource.Applies(usage()), scope)
	}
}

func TestLoadRescoringsWithArtefactKind(t *testing.T) {
	const head = `"finding_type": "finding/codeql", "subject": {"codeql_status": "not-enabled", "repo_url": "github.com/org/repo", "language": "go"}, "severity": "accepted", "scope": `
	const repo = `"component_name": "example.org/app", "name": "repo"`
	tests := []struct {
		name string
		doc  string
		want string
	}{
		{name: "as the member of the entry", doc: `[{` + head + `"artefact", "artefact_kind": "source", "resource": {` + repo + `}}]`, want: scan.KindSource},
		{name: "as the kind of the resource", doc: `[{` + head + `"artefact", "resource": {` + repo + `, "kind": "runtime"}}]`, want: scan.KindRuntime},
		{name: "both, saying the same", doc: `[{` + head + `"artefact", "artefact_kind": "source", "resource": {` + repo + `, "kind": "source"}}]`, want: scan.KindSource},
		{name: "neither: a resource", doc: `[{` + head + `"artefact", "resource": {` + repo + `}}]`, want: scan.KindResource},
		{name: "a scope that binds no kind", doc: `[{` + head + `"component", "artefact_kind": "source", "resource": {` + repo + `}}]`, want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rescorings, err := triage.LoadRescorings(strings.NewReader(tt.doc))
			require.NoError(t, err)
			require.Len(t, rescorings, 1)
			assert.Equal(t, tt.want, rescorings[0].Scope.Kind)
		})
	}
}

// rescoringsDocument is an answer of GET /api/v2/rescorings, with members LoadRescorings
// does not need.
const rescoringsDocument = `{
  "rescorings": [
    {
      "id": "4f1c1f8e-0000-4000-8000-000000000001",
      "finding_type": "finding/vulnerability",
      "subject": {"package_name": "openssl", "cve": "CVE-2024-0001"},
      "scope": "artefact",
      "resource": {"component_name": "example.org/app", "component_version": "1.1.0", "name": "img", "version": "1.1.0",
                   "type": "ociImage", "extra_identity": {"architecture": "amd64", "version": "1.1.0"}, "digest": "sha256:00"},
      "tenant": "",
      "severity": "NONE",
      "comment": "not reachable",
      "allowed_processing_time_seconds": 604800,
      "due_date": "2027-03-01",
      "matching_rules": ["custom-rescoring"],
      "author": {"username": "jane"},
      "created_at": "2026-06-01T12:00:00Z",
      "revoked_at": null,
      "triage_policy": "abc",
      "evidence": {"cvss_score": 9.8}
    },
    {
      "id": "4f1c1f8e-0000-4000-8000-000000000002",
      "finding_type": "finding/vulnerability",
      "subject": {"package_name": "zlib", "cve": "CVE-2023-0002"},
      "scope": "global",
      "resource": {},
      "severity": "LOW",
      "created_at": "2026-05-01T00:00:00Z",
      "revoked_at": "2026-05-02T00:00:00Z"
    },
    {
      "finding_type": "finding/license",
      "subject": {"package_name": "readline", "license": {"name": "GPL-3.0"}},
      "scope": "global",
      "severity": "OK"
    }
  ],
  "next_page_token": ""
}`

func TestLoadRescorings(t *testing.T) {
	rescorings, err := triage.LoadRescorings(strings.NewReader(rescoringsDocument))
	require.NoError(t, err)
	require.Len(t, rescorings, 2, "the revoked one is left out")

	assert.Equal(t, triage.Rescoring{
		ID:          "4f1c1f8e-0000-4000-8000-000000000001",
		FindingType: scan.FindingTypeVulnerability,
		Subject:     triage.Subject{Keys: []string{"openssl"}, IDs: []string{"CVE-2024-0001"}},
		Scope: triage.RescoringScope{
			Scope: triage.ScopeArtefact, ComponentName: "example.org/app", ResourceName: "img", ExtraIdentityKey: "architecture:amd64", Kind: scan.KindResource,
		},
		Severity:              "NONE",
		Comment:               "not reachable",
		AllowedProcessingTime: new(7 * 24 * time.Hour),
		DueDate:               new(time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)),
		MatchingRules:         []string{"custom-rescoring"},
		CreatedAt:             created,
	}, rescorings[0])

	assert.Equal(t, triage.Rescoring{
		FindingType: triage.FindingTypeLicense,
		Subject:     triage.Subject{Keys: []string{"readline"}, IDs: []string{"GPL-3.0"}},
		Scope:       triage.RescoringScope{Scope: triage.ScopeGlobal},
		Severity:    "OK",
	}, rescorings[1])

	// What was loaded is what Assess takes.
	assessment, ok, err := defaultPolicy(t).Assess(usage(), critical(), rescorings, nil, discovered)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "NONE", assessment.EffectiveSeverity)
}

func TestLoadRescoringsFromAYAMLList(t *testing.T) {
	rescorings, err := triage.LoadRescorings(strings.NewReader(`
- finding_type: finding/vulnerability
  subject:
    package_name: openssl
    purl: pkg:apk/alpine/openssl@1.1.1
    cve: CVE-2024-0001
    aliases: [GHSA-x]
  scope: single
  resource:
    component_name: example.org/app
    component_version: 1.1.0
    name: img
    version: 1.1.0
  severity: MEDIUM
  due_date: 2027-03-01
  created_at: 2026-06-01T12:00:00Z
`))
	require.NoError(t, err)
	require.Len(t, rescorings, 1)
	assert.Equal(t, triage.Subject{Keys: []string{"pkg:apk/alpine/openssl"}, IDs: []string{"CVE-2024-0001", "GHSA-x"}}, rescorings[0].Subject)
	assert.Equal(t, triage.RescoringScope{
		Scope: triage.ScopeSingle, ComponentName: "example.org/app", ResourceName: "img", ResourceVersion: "1.1.0", ComponentVersion: "1.1.0", Kind: scan.KindResource,
	}, rescorings[0].Scope)
	require.NotNil(t, rescorings[0].DueDate)
	assert.True(t, rescorings[0].DueDate.Equal(time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)), "a date that YAML reads as a timestamp")
	assert.True(t, rescorings[0].CreatedAt.Equal(created))
	assert.Nil(t, rescorings[0].AllowedProcessingTime)
}

func TestLoadRescoringsEmpty(t *testing.T) {
	for _, doc := range []string{"", "[]", `{"rescorings": []}`, "{}"} {
		rescorings, err := triage.LoadRescorings(strings.NewReader(doc))
		require.NoError(t, err, doc)
		assert.Empty(t, rescorings, doc)
	}
}

func TestLoadRescoringsRejects(t *testing.T) {
	entry := func(members string) string { return "[{" + members + "}]" }
	const subject = `"finding_type": "finding/vulnerability", "subject": {"package_name": "a", "cve": "CVE-1"}`
	tests := []struct {
		name    string
		doc     string
		wantErr string
	}{
		{name: "no finding type", doc: entry(`"scope": "global", "severity": "NONE"`), wantErr: "rescorings[0]: finding_type is required"},
		{name: "no severity", doc: entry(subject + `, "scope": "global"`), wantErr: "severity is required"},
		{name: "no scope", doc: entry(subject + `, "severity": "NONE"`), wantErr: `unknown scope ""`},
		{name: "a subject that identifies nothing", doc: entry(`"finding_type": "finding/vulnerability", "subject": {"cve": "CVE-1"}, "scope": "global", "severity": "NONE"`), wantErr: "subject: vulnerability without package_name"},
		{name: "a scope without its coordinates", doc: entry(subject + `, "scope": "artefact", "severity": "NONE", "resource": {"component_name": "c"}`), wantErr: `scope "artefact" needs a resource name`},
		{name: "a due date that is none", doc: entry(subject + `, "scope": "global", "severity": "NONE", "due_date": "next week"`), wantErr: `invalid due_date "next week"`},
		{name: "a negative processing time", doc: entry(subject + `, "scope": "global", "severity": "NONE", "allowed_processing_time_seconds": -1`), wantErr: "invalid allowed_processing_time_seconds"},
		{name: "an artefact kind that is none", doc: entry(subject + `, "scope": "global", "severity": "NONE", "artefact_kind": "binary"`), wantErr: `unknown artefact kind "binary"`},
		{name: "two artefact kinds that differ", doc: entry(subject + `, "scope": "global", "severity": "NONE", "artefact_kind": "source", "resource": {"kind": "runtime"}`), wantErr: `artefact_kind "source" and resource.kind "runtime" differ`},
		{name: "not a list", doc: `"rescorings"`, wantErr: "failed to decode rescorings"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := triage.LoadRescorings(strings.NewReader(tt.doc))
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

// TestSelectLegacyRescoring: odg-core applied the newest rescoring whatever its scope,
// and matched on package name and CVE alone.
func TestSelectLegacyRescoring(t *testing.T) {
	older, newer := created, created.Add(time.Hour)
	candidates := []triage.Rescoring{
		rescoring(t, "artefact", triage.ScopeArtefact, "MEDIUM", older),
		rescoring(t, "global", triage.ScopeGlobal, "NONE", newer),
	}

	legacy, err := triage.SelectLegacyRescoring(usage(), critical(), candidates)
	require.NoError(t, err)
	require.NotNil(t, legacy)
	assert.Equal(t, "global", legacy.ID)

	current, err := triage.SelectRescoring(usage(), critical(), candidates)
	require.NoError(t, err)
	assert.Equal(t, "artefact", current.ID)

	t.Run("the legacy rule knows no aliases and no package URLs", func(t *testing.T) {
		renamed := critical()
		renamed.Data["cve"] = "GHSA-x"
		renamed.Data["aliases"] = []any{"CVE-2024-0001"}

		legacy, err := triage.SelectLegacyRescoring(usage(), renamed, candidates)
		require.NoError(t, err)
		assert.Nil(t, legacy)

		current, err := triage.SelectRescoring(usage(), renamed, candidates)
		require.NoError(t, err)
		assert.NotNil(t, current)
	})

	t.Run("a scope that does not apply is left out by the legacy rule too", func(t *testing.T) {
		other := usage()
		other.Name = "sidecar"
		legacy, err := triage.SelectLegacyRescoring(other, critical(), candidates[:1])
		require.NoError(t, err)
		assert.Nil(t, legacy)
	})

	t.Run("a finding type without package", func(t *testing.T) {
		finding := triage.Finding{Type: triage.FindingTypeSAST, Data: map[string]any{"sast_status": "no-linter", "sub_type": "local-linting", "severity": "BLOCKER"}}
		subject, err := triage.RescoringSubject(triage.FindingTypeSAST, finding.Data)
		require.NoError(t, err)
		candidate := triage.Rescoring{ID: "sast", FindingType: triage.FindingTypeSAST, Subject: subject, Scope: triage.RescoringScope{Scope: triage.ScopeGlobal}}

		legacy, err := triage.SelectLegacyRescoring(usage(), finding, []triage.Rescoring{candidate})
		require.NoError(t, err)
		require.NotNil(t, legacy)
		assert.Equal(t, "sast", legacy.ID)
	})
}
