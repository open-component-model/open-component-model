package store_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// What makes a rescoring decide findings the way a decision would, member by member:
// the rule a decision that is taken over from a document is held against.
func TestRescoringDecides(t *testing.T) {
	img := usage("1.0.0", "img", 1)
	img.ExtraIdentity = map[string]string{"architecture": "amd64"}
	// The finding as a scanner reports it, and as a second scanner does that knows it
	// by another id as well.
	finding := triage.Subject{Keys: []string{"pkg:apk/alpine/openssl", "openssl"}, IDs: []string{"CVE-1"}}
	aliased := triage.Subject{Keys: []string{"pkg:apk/alpine/openssl", "openssl"}, IDs: []string{"GHSA-1", "CVE-1"}}
	decision := store.Decision{
		Tenant: "team-a", FindingType: scan.FindingTypeVulnerability, Scope: triage.ScopeFor(img, triage.ScopeSingle),
		Severity: "NONE", Justification: triage.JustificationVulnerableCodeNotInExecutePath,
	}
	// byHand is the rescoring a person made in the dashboard: it names the package by
	// its name, and has words of its own.
	byHand := func(mutate ...func(*store.Rescoring)) *store.Rescoring {
		r := &store.Rescoring{Tenant: "team-a", Origin: store.RescoringManual}
		r.FindingType, r.Scope = scan.FindingTypeVulnerability, triage.ScopeFor(img, triage.ScopeSingle)
		r.Subject = triage.Subject{Keys: []string{"openssl"}, IDs: []string{"CVE-1"}}
		r.Severity, r.Justification, r.Comment = "NONE", triage.JustificationVulnerableCodeNotInExecutePath, "not reachable"
		for _, m := range mutate {
			m(r)
		}
		return r
	}
	scoped := func(resource scan.Resource, scope triage.Scope) func(*store.Rescoring) {
		return func(r *store.Rescoring) { r.Scope = triage.ScopeFor(resource, scope) }
	}
	arm, sidecar, next, source := img, img, img, img
	arm.ExtraIdentity = map[string]string{"architecture": "arm64"}
	sidecar.Name = "sidecar"
	next.Version, next.ComponentVersion = "1.1.0", "1.1.0"
	source.Kind = scan.KindSource
	due := time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC)
	one, both := []triage.Subject{finding}, []triage.Subject{finding, aliased}

	for name, tt := range map[string]struct {
		rescoring *store.Rescoring
		findings  []triage.Subject
		want      bool
	}{
		"made by hand, by the name of the package": {byHand(), one, true},
		"made from the finding, by its package URL": {byHand(func(r *store.Rescoring) {
			r.Subject = triage.Subject{Keys: []string{"pkg:apk/alpine/openssl"}, IDs: []string{"CVE-1"}}
		}), one, true},
		"about both findings":      {byHand(), both, true},
		"imported, in other words": {byHand(func(r *store.Rescoring) { r.Origin, r.Comment = store.RescoringVEX, "VEX not_affected" }), one, true},
		"with a deadline":          {byHand(func(r *store.Rescoring) { r.DueDate, r.AllowedProcessingTime = &due, new(48*time.Hour) }), one, true},
		"revoked: not looked at":   {byHand(func(r *store.Rescoring) { r.RevokedAt = &due }), one, true},

		"no finding":                 {byHand(), nil, false},
		"another tenant":             {byHand(func(r *store.Rescoring) { r.Tenant = "team-b" }), one, false},
		"every tenant":               {byHand(func(r *store.Rescoring) { r.Tenant = "" }), one, false},
		"another finding type":       {byHand(func(r *store.Rescoring) { r.FindingType = "finding/license" }), one, false},
		"another severity":           {byHand(func(r *store.Rescoring) { r.Severity, r.Justification = "LOW", "" }), one, false},
		"another justification":      {byHand(func(r *store.Rescoring) { r.Justification = triage.JustificationComponentNotPresent }), one, false},
		"no justification":           {byHand(func(r *store.Rescoring) { r.Justification = "" }), one, false},
		"another vulnerability":      {byHand(func(r *store.Rescoring) { r.Subject.IDs = []string{"CVE-2"} }), one, false},
		"another package":            {byHand(func(r *store.Rescoring) { r.Subject.Keys = []string{"zlib"} }), one, false},
		"about one of two findings":  {byHand(func(r *store.Rescoring) { r.Subject.IDs = []string{"GHSA-1"} }), both, false},
		"the scope of the artefact":  {byHand(scoped(img, triage.ScopeArtefact)), one, false},
		"the scope of the component": {byHand(scoped(img, triage.ScopeComponent)), one, false},
		"the global scope":           {byHand(scoped(img, triage.ScopeGlobal)), one, false},
		"another extra identity":     {byHand(scoped(arm, triage.ScopeSingle)), one, false},
		"another resource":           {byHand(scoped(sidecar, triage.ScopeSingle)), one, false},
		"another version":            {byHand(scoped(next, triage.ScopeSingle)), one, false},
		"another kind of artefact":   {byHand(scoped(source, triage.ScopeSingle)), one, false},
		"any component version":      {byHand(func(r *store.Rescoring) { r.Scope.ComponentVersion = "" }), one, false},
	} {
		assert.Equal(t, tt.want, tt.rescoring.Decides(decision, tt.findings), name)
	}

	// Of the coordinates of a scope those count that a scope of its kind binds: a
	// rescoring of the component is read back without the others.
	wide := decision
	wide.Scope = triage.ScopeFor(img, triage.ScopeComponent)
	wide.Scope.ResourceName, wide.Scope.ResourceVersion = "left over", "left over"
	assert.True(t, byHand(scoped(img, triage.ScopeComponent)).Decides(wide, one))
	elsewhere := byHand(scoped(img, triage.ScopeComponent), func(r *store.Rescoring) { r.Scope.ComponentName = "example.org/other" })
	assert.False(t, elsewhere.Decides(wide, one))
}
