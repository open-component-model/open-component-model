package triage

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"time"

	"sigs.k8s.io/yaml"

	"ocm.software/open-component-model/bindings/go/scan"
)

// Rescoring is a triage decision: findings with a subject get another categorisation in
// the usages a scope covers.
type Rescoring struct {
	// ID identifies the rescoring. It may be empty for rescorings that are not stored.
	ID string
	// FindingType is the type of the findings the rescoring is about.
	FindingType scan.FindingType
	// Subject says which findings of that type it is about. See RescoringSubject.
	Subject Subject
	// Scope says in which usages it applies. See ScopeFor.
	Scope RescoringScope
	// Severity is the id of the categorisation the findings get.
	Severity string
	// Comment explains the decision.
	Comment string
	// Justification says why what the findings are about does not affect the usages the
	// rescoring covers, in the terms of VEX. Empty when the decision gives none; it
	// belongs to a rescoring to a categorisation of value 0.
	Justification Justification
	// AllowedProcessingTime, when set, replaces the allowed processing time of the
	// categorisation.
	AllowedProcessingTime *time.Duration
	// DueDate, when set, is the deadline whatever the discovery date.
	DueDate *time.Time
	// MatchingRules names the rules the rescoring follows, "custom-rescoring" for a
	// decision of a person.
	MatchingRules []string
	// CreatedAt is when the rescoring was made.
	CreatedAt time.Time
}

// rescoringEntry is a rescoring in the field names of the /api/v2 Rescoring schema.
type rescoringEntry struct {
	ID          string           `json:"id"`
	FindingType scan.FindingType `json:"finding_type"`
	Subject     map[string]any   `json:"subject"`
	Scope       Scope            `json:"scope"`
	Resource    struct {
		ComponentName    string            `json:"component_name"`
		ComponentVersion string            `json:"component_version"`
		Name             string            `json:"name"`
		Version          string            `json:"version"`
		Type             string            `json:"type"`
		ExtraIdentity    map[string]string `json:"extra_identity"`
		Kind             string            `json:"kind"`
	} `json:"resource"`
	ArtefactKind                 string     `json:"artefact_kind"`
	Severity                     string     `json:"severity"`
	Comment                      string     `json:"comment"`
	Justification                string     `json:"justification"`
	AllowedProcessingTimeSeconds *int64     `json:"allowed_processing_time_seconds"`
	DueDate                      string     `json:"due_date"`
	MatchingRules                []string   `json:"matching_rules"`
	CreatedAt                    *time.Time `json:"created_at"`
	RevokedAt                    *time.Time `json:"revoked_at"`
}

// LoadRescorings reads rescorings from a YAML or JSON document that is either a list of
// rescorings or an object {"rescorings": [...]}, so that the answer of GET
// /api/v2/rescorings can be used as it is.
//
// An entry has the members finding_type, subject (the selector, see RescoringSubject),
// scope (global, component, artefact or single), resource (component_name,
// component_version, name, version, extra_identity, kind: the usage the scope is taken
// from), severity, and optionally id, comment, justification (one of Justifications),
// allowed_processing_time_seconds, due_date (YYYY-MM-DD), created_at and
// matching_rules. The kind of the artefact
// (resource, source or runtime) is read from resource.kind or from the member
// artefact_kind of the entry, and is a resource when neither is given. Other members
// are ignored. An entry with revoked_at is left out.
func LoadRescorings(r io.Reader) ([]Rescoring, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("failed to read rescorings: %w", err)
	}
	document, err := yaml.YAMLToJSON(data)
	if err != nil {
		return nil, fmt.Errorf("failed to parse rescorings: %w", err)
	}

	var entries []rescoringEntry
	if jsontext.Value(document).Kind() == '{' {
		var list struct {
			Rescorings []rescoringEntry `json:"rescorings"`
		}
		err = json.Unmarshal(document, &list)
		entries = list.Rescorings
	} else {
		err = json.Unmarshal(document, &entries)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to decode rescorings: %w", err)
	}

	rescorings := make([]Rescoring, 0, len(entries))
	var errs []error
	for i := range entries {
		if entries[i].RevokedAt != nil {
			continue
		}
		rescoring, err := entries[i].toRescoring()
		if err != nil {
			errs = append(errs, fmt.Errorf("rescorings[%d]: %w", i, err))
			continue
		}
		rescorings = append(rescorings, rescoring)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return rescorings, nil
}

func (e *rescoringEntry) toRescoring() (Rescoring, error) {
	if e.FindingType == "" {
		return Rescoring{}, errors.New("finding_type is required")
	}
	if e.Severity == "" {
		return Rescoring{}, errors.New("severity is required")
	}
	if !e.Scope.Valid() {
		return Rescoring{}, fmt.Errorf("unknown scope %q, must be one of %q, %q, %q, %q",
			e.Scope, ScopeGlobal, ScopeComponent, ScopeArtefact, ScopeSingle)
	}
	subject, err := RescoringSubject(e.FindingType, e.Subject)
	if err != nil {
		return Rescoring{}, fmt.Errorf("subject: %w", err)
	}
	kind := e.ArtefactKind
	if e.Resource.Kind != "" {
		if kind != "" && kind != e.Resource.Kind {
			return Rescoring{}, fmt.Errorf("artefact_kind %q and resource.kind %q differ", e.ArtefactKind, e.Resource.Kind)
		}
		kind = e.Resource.Kind
	}
	scope := ScopeFor(scan.Resource{
		ComponentName:    e.Resource.ComponentName,
		ComponentVersion: e.Resource.ComponentVersion,
		Name:             e.Resource.Name,
		Version:          e.Resource.Version,
		Type:             e.Resource.Type,
		ExtraIdentity:    e.Resource.ExtraIdentity,
		Kind:             kind,
	}, e.Scope)
	if !scan.ValidKind(kind) {
		// Also for a scope that does not bind the kind.
		return Rescoring{}, fmt.Errorf("unknown artefact kind %q, must be one of %q, %q, %q", kind, scan.KindResource, scan.KindSource, scan.KindRuntime)
	}
	if err := scope.Validate(); err != nil {
		return Rescoring{}, err
	}
	justification := Justification(e.Justification)
	if err := justification.Validate(); err != nil {
		return Rescoring{}, err
	}

	rescoring := Rescoring{
		ID:            e.ID,
		FindingType:   e.FindingType,
		Subject:       subject,
		Scope:         scope,
		Severity:      e.Severity,
		Comment:       e.Comment,
		Justification: justification,
		MatchingRules: e.MatchingRules,
	}
	if e.AllowedProcessingTimeSeconds != nil {
		if *e.AllowedProcessingTimeSeconds < 0 || *e.AllowedProcessingTimeSeconds > maxAPTSeconds {
			return Rescoring{}, fmt.Errorf("invalid allowed_processing_time_seconds %d", *e.AllowedProcessingTimeSeconds)
		}
		rescoring.AllowedProcessingTime = new(time.Duration(*e.AllowedProcessingTimeSeconds) * time.Second)
	}
	if e.DueDate != "" {
		due, err := parseDate(e.DueDate)
		if err != nil {
			return Rescoring{}, fmt.Errorf("invalid due_date %q: must be of the form YYYY-MM-DD", e.DueDate)
		}
		rescoring.DueDate = &due
	}
	if e.CreatedAt != nil {
		rescoring.CreatedAt = *e.CreatedAt
	}
	return rescoring, nil
}

// parseDate reads a date. A date that is not quoted in YAML arrives as a timestamp.
func parseDate(s string) (time.Time, error) {
	if date, err := time.Parse(time.DateOnly, s); err == nil {
		return date, nil
	}
	return time.Parse(time.RFC3339, s)
}

// Validate checks that the scope is a defined one and names the coordinates it binds.
func (s RescoringScope) Validate() error {
	rank := Rank(s.Scope)
	switch {
	case rank < 0:
		return fmt.Errorf("unknown scope %q", s.Scope)
	case !scan.ValidKind(s.Kind):
		return fmt.Errorf("unknown artefact kind %q, must be one of %q, %q, %q", s.Kind, scan.KindResource, scan.KindSource, scan.KindRuntime)
	case rank >= Rank(ScopeComponent) && s.ComponentName == "":
		return fmt.Errorf("scope %q needs a component name", s.Scope)
	case rank >= Rank(ScopeArtefact) && s.ResourceName == "":
		return fmt.Errorf("scope %q needs a resource name", s.Scope)
	case rank >= Rank(ScopeSingle) && s.ResourceVersion == "":
		return fmt.Errorf("scope %q needs a resource version", s.Scope)
	default:
		return nil
	}
}

// SelectLegacyRescoring returns the rescoring odg-core would have applied to the finding
// f in the usage res: of the candidates that are for the finding's type, have the key
// odg-core grouped by (LineageSubject) and a scope that applies, the one created last,
// whatever its scope. Nil when none applies.
//
// It exists for reproducing the state of data imported from odg-core. The rule that is
// in force is SelectRescoring.
func SelectLegacyRescoring(res scan.Resource, f Finding, candidates []Rescoring) (*Rescoring, error) {
	return selectRescoring(&res, f, candidates, true, nil)
}
