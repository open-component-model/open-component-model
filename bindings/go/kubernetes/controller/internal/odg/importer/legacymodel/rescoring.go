package legacymodel

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// Rescoring is an entry of type TypeRescoring in the model of the service: a triage
// decision.
type Rescoring struct {
	// LegacyID is the id of the entry.
	LegacyID    string
	FindingType scan.FindingType
	// Selector is the reduced finding of the entry (data.finding), Subject what it says
	// the decision is about (triage.RescoringSubject).
	Selector map[string]any
	Subject  triage.Subject
	// Scope is where the decision applies, ExtraIdentity the extra identity of the
	// artefact it is bound to: nil unless the scope binds an artefact that has one.
	Scope         triage.RescoringScope
	ExtraIdentity map[string]string
	Severity      string
	Comment       string
	// AllowedProcessingTime and DueDate are nil when the entry gives none.
	AllowedProcessingTime *time.Duration
	DueDate               *time.Time
	MatchingRules         []string
	// Author is the member data.user of the entry, a JSON object.
	Author    jsontext.Value
	CreatedAt time.Time
	// Widened says that the entry names a component version its scope does not bind:
	// odg-core compared it, the service applies the decision to every version.
	Widened bool
}

// rescoringData is the data of an entry of type TypeRescoring
// (CustomRescoring, src/odg/model.py:1026-1042).
type rescoringData struct {
	Finding               any            `json:"finding"`
	ReferencedType        any            `json:"referenced_type"`
	Severity              any            `json:"severity"`
	User                  jsontext.Value `json:"user"`
	MatchingRules         []any          `json:"matching_rules"`
	Comment               any            `json:"comment"`
	AllowedProcessingTime any            `json:"allowed_processing_time"`
	DueDate               any            `json:"due_date"`
}

func text(value any) string {
	s, _ := value.(string)
	return s
}

// Rescoring maps an entry of type TypeRescoring.
//
// The scope follows from the coordinates the entry lacks ([Entry.Scope]), as odg-core
// writes a rescoring of a scope by leaving them out (scoped_component_artefact_id,
// src/rescore/utility.py:199-222). It is bound to what odg-core compared when it looked
// for the rescorings of a finding (_iter_rescorings_for_finding,
// src/rescore/utility.py:85-134): component name, artefact name, artefact version and
// the extra identity without its version, each only when the entry has it, and for the
// scope of one usage the component version. The kind of artefact is bound when the entry
// names one. A component version on an entry of a wider scope is not kept (Widened).
//
// The subject is the one triage derives from data.finding for data.referenced_type; an
// allowed processing time is read by triage.ParseAPT, and "input" is none.
func (e *Entry) Rescoring() (Rescoring, error) {
	if e.Type != TypeRescoring {
		return Rescoring{}, fmt.Errorf("entry of type %q is not a rescoring", e.Type)
	}
	if err := e.Storable(); err != nil {
		return Rescoring{}, err
	}
	resource, err := e.Resource()
	if err != nil {
		return Rescoring{}, err
	}
	if len(e.Data) == 0 || e.Data.Kind() != '{' {
		return Rescoring{}, skipped(ReasonData, nil)
	}
	var data rescoringData
	if err := json.Unmarshal(e.Data, &data); err != nil {
		return Rescoring{}, skipped(ReasonData, err)
	}

	findingType := text(data.ReferencedType)
	if findingType == "" {
		findingType = e.ReferencedType
	}
	if findingType == "" {
		return Rescoring{}, skipped(ReasonNoReferencedType, nil)
	}
	severity := text(data.Severity)
	if severity == "" {
		return Rescoring{}, skipped(ReasonNoSeverity, nil)
	}
	selector, ok := data.Finding.(map[string]any)
	if !ok {
		return Rescoring{}, skipped(ReasonSelector, errors.New("data.finding is not a JSON object"))
	}
	subject, err := triage.RescoringSubject(scan.FindingType(findingType), selector)
	if err != nil {
		return Rescoring{}, skipped(ReasonSelector, err)
	}
	if len(subject.Keys) == 0 || len(subject.IDs) == 0 {
		return Rescoring{}, skipped(ReasonSelector, errors.New("the selector names no finding"))
	}

	scope := triage.ScopeFor(resource, e.Scope())
	binds := triage.Rank(scope.Scope) >= triage.Rank(triage.ScopeArtefact)
	if binds && (e.ArtefactKind == "" || e.ArtefactKind == kindArtefact) {
		// odg-core did not compare the kind; an entry that names none applies to any.
		scope.Kind = ""
	}
	if err := scope.Validate(); err != nil {
		return Rescoring{}, skipped(ReasonScope, err)
	}

	rescoring := Rescoring{
		LegacyID:    e.ID,
		FindingType: scan.FindingType(findingType),
		Selector:    selector,
		Subject:     subject,
		Scope:       scope,
		Severity:    severity,
		Comment:     text(data.Comment),
		Author:      data.User,
		CreatedAt:   e.Created(),
		Widened:     e.ComponentVersion != "" && scope.Scope != triage.ScopeSingle,
	}
	if binds && scope.ExtraIdentityKey != "" {
		rescoring.ExtraIdentity = resource.ExtraIdentity
	}
	if len(rescoring.Author) == 0 || rescoring.Author.Kind() != '{' {
		rescoring.Author = jsontext.Value("{}")
	}
	for _, rule := range data.MatchingRules {
		if name := text(rule); name != "" {
			rescoring.MatchingRules = append(rescoring.MatchingRules, name)
		}
	}
	// odg-core writes both as texts (CustomRescoring); anything else it never wrote.
	if _, written := data.AllowedProcessingTime.(string); data.AllowedProcessingTime != nil && !written {
		return Rescoring{}, skipped(ReasonProcessingTime, errors.New("data.allowed_processing_time is not a text"))
	}
	if _, written := data.DueDate.(string); data.DueDate != nil && !written {
		return Rescoring{}, skipped(ReasonDueDate, errors.New("data.due_date is not a text"))
	}
	if allowed := text(data.AllowedProcessingTime); allowed != "" {
		apt, err := triage.ParseAPT(allowed)
		if err != nil {
			return Rescoring{}, skipped(ReasonProcessingTime, err)
		}
		if duration, ok := apt.Duration(); ok {
			rescoring.AllowedProcessingTime = &duration
		}
	}
	if due := text(data.DueDate); due != "" {
		at, err := ParseTime(due)
		if err != nil {
			return Rescoring{}, skipped(ReasonDueDate, err)
		}
		date := time.Date(at.Year(), at.Month(), at.Day(), 0, 0, 0, 0, time.UTC)
		rescoring.DueDate = &date
	}
	return rescoring, nil
}

// Decision returns the rescoring as the triage library reads it. Its id is the id of
// the entry, so that of two decisions made at the same instant always the same one
// counts.
func (r *Rescoring) Decision() triage.Rescoring {
	return triage.Rescoring{
		ID:                    r.LegacyID,
		FindingType:           r.FindingType,
		Subject:               r.Subject,
		Scope:                 r.Scope,
		Severity:              r.Severity,
		Comment:               r.Comment,
		AllowedProcessingTime: r.AllowedProcessingTime,
		DueDate:               r.DueDate,
		MatchingRules:         r.MatchingRules,
		CreatedAt:             r.CreatedAt,
	}
}
