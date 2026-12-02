package store

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

func TestDateOf(t *testing.T) {
	t.Parallel()
	berlin := time.FixedZone("CEST", 2*3600)
	for name, c := range map[string]struct{ in, want time.Time }{
		"midnight stays":             {time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)},
		"the time of day is dropped": {time.Date(2026, 12, 1, 23, 59, 59, 999, time.UTC), time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)},
		"the day is the one in UTC":  {time.Date(2026, 12, 2, 1, 30, 0, 0, berlin), time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)},
	} {
		assert.Equal(t, c.want, dateOf(c.in), name)
	}
}

func TestAssessmentValuesEqual(t *testing.T) {
	t.Parallel()
	day := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	base := func() assessmentValues {
		return assessmentValues{
			findingType: "finding/vulnerability", datasource: "trivy", state: AssessmentOpen, severity: "HIGH", severityValue: 4,
			effective: "LOW", effectiveValue: 1, rescoringID: "id", discovered: day, due: new(day.AddDate(0, 0, 30)), policy: "hash",
		}
	}
	same := base()
	assert.True(t, same.equal(new(base())))
	for name, change := range map[string]func(*assessmentValues){
		"type":             func(v *assessmentValues) { v.findingType = "finding/license" },
		"datasource":       func(v *assessmentValues) { v.datasource = "grype" },
		"state":            func(v *assessmentValues) { v.state = AssessmentResolved },
		"severity":         func(v *assessmentValues) { v.severity = "CRITICAL" },
		"severity value":   func(v *assessmentValues) { v.severityValue = 8 },
		"effective":        func(v *assessmentValues) { v.effective = "NONE" },
		"effective value":  func(v *assessmentValues) { v.effectiveValue = 0 },
		"rescoring":        func(v *assessmentValues) { v.rescoringID = "" },
		"discovery":        func(v *assessmentValues) { v.discovered = day.AddDate(0, 0, -1) },
		"due date":         func(v *assessmentValues) { v.due = new(day) },
		"no due date":      func(v *assessmentValues) { v.due = nil },
		"policy":           func(v *assessmentValues) { v.policy = "other" },
		"external applied": func(v *assessmentValues) { v.externalApplied = true },
	} {
		other := base()
		change(&other)
		assert.False(t, same.equal(&other), name)
		assert.False(t, other.equal(&same), name)
	}
}

func TestCandidateSet(t *testing.T) {
	t.Parallel()
	rescoring := func(id string, ids ...string) triage.Rescoring {
		return triage.Rescoring{ID: id, Subject: triage.Subject{Keys: []string{"openssl"}, IDs: ids}}
	}
	set := &candidateSet{byID: map[string][]triage.Rescoring{}, tenants: map[string]string{"b": "team-b"}}
	for _, r := range []triage.Rescoring{rescoring("a", "CVE-1", "GHSA-1"), rescoring("b", "CVE-1"), rescoring("c", "CVE-2")} {
		for _, id := range r.Subject.IDs {
			set.byID[id] = append(set.byID[id], r)
		}
	}
	ids := func(list []triage.Rescoring) []string {
		out := []string{}
		for _, r := range list {
			out = append(out, r.ID)
		}
		return out
	}
	nobody, teamB, teamC := &assessedResource{}, &assessedResource{tenant: "team-b"}, &assessedResource{tenant: "team-c"}

	assert.Equal(t, []string{"a"}, ids(set.of(&assessedFinding{subjectIDs: []string{"CVE-1"}}, nobody)), "the rescoring of a tenant stays with its tenant")
	assert.Equal(t, []string{"a"}, ids(set.of(&assessedFinding{subjectIDs: []string{"CVE-1"}}, teamC)),
		"a usage of another tenant gets the rescorings of the empty tenant and not those of team-b")
	assert.Equal(t, []string{"a", "b"}, ids(set.of(&assessedFinding{subjectIDs: []string{"CVE-1"}}, teamB)))
	assert.Equal(t, []string{"a", "b"}, ids(set.of(&assessedFinding{subjectIDs: []string{"GHSA-1", "CVE-1"}}, teamB)), "a rescoring that shares two ids is one candidate")
	assert.Equal(t, []string{"a", "c"}, ids(set.of(&assessedFinding{subjectIDs: []string{"GHSA-1", "CVE-2"}}, nobody)))
	assert.Empty(t, set.of(&assessedFinding{subjectIDs: []string{"CVE-9"}}, teamB))
	assert.Empty(t, set.of(&assessedFinding{}, teamB))
	assert.Empty(t, (&candidateSet{}).of(&assessedFinding{subjectIDs: []string{"CVE-1"}}, teamB))
}

func TestUploadDigest(t *testing.T) {
	t.Parallel()
	r := scan.Resource{
		ComponentName: "example.org/app", ComponentVersion: "1.0.0", Name: "img", Version: "1.0.0", Type: "ociImage",
		ExtraIdentity: map[string]string{"architecture": "amd64", "os": "linux"},
	}
	// What the digest of an upload is must not change: the artifacts of findings that
	// were uploaded are found by it. It is the SHA-256 of the identity, its parts
	// separated by the unit separator; a tenant other than the empty one comes first.
	got := UploadDigest("", r)
	require.Equal(t, "upload:64165a9dbdf106f93cafc4314b7bd5fe70a6beed17e1abf9b058cf268452301d", got)
	ofTenant := UploadDigest("team-a", r)
	assert.Regexp(t, `^upload:[0-9a-f]{64}$`, ofTenant)
	assert.NotEqual(t, got, ofTenant, "without a digest two tenants do not share an artifact")
	assert.NotEqual(t, ofTenant, UploadDigest("team-b", r))
	assert.Equal(t, ofTenant, UploadDigest("team-a", r))
	explicit := r
	explicit.Kind = scan.KindResource
	assert.Equal(t, got, UploadDigest("", explicit), "no kind is a resource")
	withDigest := r
	withDigest.Digest = "sha256:abc"
	assert.Equal(t, got, UploadDigest("", withDigest), "the digest is not part of the identity")
	for name, change := range map[string]func(*scan.Resource){
		"component":         func(r *scan.Resource) { r.ComponentName = "example.org/other" },
		"component version": func(r *scan.Resource) { r.ComponentVersion = "1.0.1" },
		"name":              func(r *scan.Resource) { r.Name = "other" },
		"version":           func(r *scan.Resource) { r.Version = "1.0.1" },
		"type":              func(r *scan.Resource) { r.Type = "blob" },
		"kind":              func(r *scan.Resource) { r.Kind = scan.KindSource },
		"extra identity":    func(r *scan.Resource) { r.ExtraIdentity = map[string]string{"architecture": "arm64", "os": "linux"} },
	} {
		other := r
		change(&other)
		assert.NotEqual(t, got, UploadDigest("", other), name)
	}
}

func TestSumUp(t *testing.T) {
	t.Parallel()
	early, late := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	assert.Equal(t, SummaryTotals{}, SumUp(nil))
	assert.Equal(t, SummaryTotals{Open: 5, WorstSeverity: "CRITICAL", WorstValue: 8, EarliestDue: &early}, SumUp([]SummaryRow{
		{Open: 2, WorstSeverity: "HIGH", WorstValue: 4, EarliestDue: &late},
		{Open: 3, WorstSeverity: "CRITICAL", WorstValue: 8, EarliestDue: &early},
		{Open: 0, WorstSeverity: "NONE", WorstValue: 0},
	}))
	assert.Equal(t, SummaryTotals{WorstSeverity: "NONE"}, SumUp([]SummaryRow{{WorstSeverity: "NONE"}, {WorstSeverity: "CLEAN"}}),
		"of several with the same value the first one")
}

func TestPolicyCache(t *testing.T) {
	t.Parallel()
	var none *policyCache
	_, ok := none.load("x")
	assert.False(t, ok)
	none.store(triage.Policy{Hash: "x"})

	cache := new(policyCache)
	_, ok = cache.load("x")
	assert.False(t, ok)
	cache.store(triage.Policy{Hash: "x"})
	policy, ok := cache.load("x")
	assert.True(t, ok)
	assert.Equal(t, "x", policy.Hash)
}
