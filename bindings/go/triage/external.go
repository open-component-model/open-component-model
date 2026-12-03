package triage

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"ocm.software/open-component-model/bindings/go/scan"
)

// ExternalMeaning is what a status of an external source means for a finding.
type ExternalMeaning string

const (
	// ExternalOpen means the source has not concluded anything. It is the meaning of every
	// status a policy does not list.
	ExternalOpen ExternalMeaning = "open"
	// ExternalNotAffected means the source says the artifact is not affected.
	ExternalNotAffected ExternalMeaning = "not_affected"
	// ExternalFixed means the source says the issue was fixed.
	ExternalFixed ExternalMeaning = "fixed"
	// ExternalSuppressed means the finding was silenced in the source without a claim
	// about the artifact.
	ExternalSuppressed ExternalMeaning = "suppressed"
)

// valid reports whether m is one of the defined meanings.
func (m ExternalMeaning) valid() bool {
	switch m {
	case ExternalOpen, ExternalNotAffected, ExternalFixed, ExternalSuppressed:
		return true
	default:
		return false
	}
}

// ExternalSource says how a triage policy reads the assessments of one source that keeps
// a triage state of its own, for example the remediation status of Black Duck.
type ExternalSource struct {
	// Source is the datasource of the findings the entry is for, for example "blackduck".
	Source string `json:"source"`
	// Statuses maps the status literals of the source to their meaning. A literal that is
	// not listed means ExternalOpen.
	Statuses map[string]ExternalMeaning `json:"statuses"`
	// Accept lists the meanings that change the effective state of a finding. An
	// assessment of any other meaning is recorded and shown, and changes nothing.
	Accept []ExternalAccept `json:"accept"`
}

// ExternalAccept accepts the assessments of one meaning.
type ExternalAccept struct {
	// Meaning is the accepted meaning. ExternalOpen cannot be accepted.
	Meaning ExternalMeaning `json:"meaning"`
	// Automated says whether a status set by the automation of the source is accepted as
	// well. When false, only a status set by a person is.
	Automated bool `json:"automated"`
}

// Validate checks the entry.
func (s *ExternalSource) Validate() error {
	if s.Source == "" {
		return errors.New("external source without source")
	}
	var errs []error
	for _, status := range slices.Sorted(maps.Keys(s.Statuses)) {
		if meaning := s.Statuses[status]; !meaning.valid() {
			errs = append(errs, fmt.Errorf("status %q: unknown meaning %q", status, meaning))
		}
	}
	for _, accept := range s.Accept {
		if !accept.Meaning.valid() || accept.Meaning == ExternalOpen {
			errs = append(errs, fmt.Errorf("accept: meaning %q cannot be accepted, must be one of %q, %q, %q",
				accept.Meaning, ExternalNotAffected, ExternalFixed, ExternalSuppressed))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("external source %q: %w", s.Source, err)
	}
	return nil
}

// accepts reports whether an assessment of the given meaning changes the effective state.
func (s *ExternalSource) accepts(meaning ExternalMeaning, automated bool) bool {
	for _, accept := range s.Accept {
		if accept.Meaning == meaning && (accept.Automated || !automated) {
			return true
		}
	}
	return false
}

// ExternalAssessment is the assessment a source made of a finding, read through a triage
// policy.
type ExternalAssessment struct {
	// Source is the datasource of the finding.
	Source string
	// Status is the status literal of the source.
	Status string
	// Meaning is what the policy takes Status to mean.
	Meaning ExternalMeaning
	// Comment is the comment of the source on the status.
	Comment string
	// Automated says that the status was set by the automation of the source, not by a
	// person.
	Automated bool
	// UpdatedAt is when the source says the status was set. Zero when it gives none.
	UpdatedAt time.Time
}

// DefaultExternalSources returns the built-in external sources, ordered by source.
// NewPolicy adds each of them to a new policy unless it is given an entry of its own
// for that source. A policy that was stored (ParsePolicy) has the sources it was stored
// with and no others.
//
// There are two. Both accept what says that the artifact is not affected or that the
// issue is fixed when a person set it; everything the source sets on its own is
// recorded and changes nothing.
//
//   - Black Duck: the remediation status of a vulnerability. Suppressions are recorded
//     and change nothing.
//   - BDBA: what BDBA says about a vulnerability it was triaged for; a vulnerability
//     nobody triaged has the status "". The status is the state of the analysis BDBA
//     exports for the vulnerability, one of the states CycloneDX knows: "not_affected"
//     and "false_positive" are not affected, "resolved" and "resolved_with_pedigree"
//     are fixed, "exploitable" and "in_triage" are open. Where BDBA exports no
//     analysis, the status is the reason of the triage, in the two-letter literals of
//     its REST API. BDBA knows no status of its own there: a triage says that the
//     vulnerability does not count for the product, and its reason says why. Not
//     affected are "NA" (not affected), "FP" (false positive), "FD" (feature
//     disabled), "MI" (mitigated) and "OT" (other: the reason the triages of the
//     former Open Delivery Gear carry, read as it was then); fixed are "PA" (patched)
//     and "VP" (vendor patched); "IG" (ignored) and "WF" (won't fix) are suppressions,
//     and "CO" (comment) decides nothing.
func DefaultExternalSources() []ExternalSource {
	return []ExternalSource{{
		Source: "bdba",
		Statuses: map[string]ExternalMeaning{
			"":   ExternalOpen,
			"CO": ExternalOpen,
			"NA": ExternalNotAffected,
			"FP": ExternalNotAffected,
			"FD": ExternalNotAffected,
			"MI": ExternalNotAffected,
			"OT": ExternalNotAffected,
			"PA": ExternalFixed,
			"VP": ExternalFixed,
			"IG": ExternalSuppressed,
			"WF": ExternalSuppressed,

			"exploitable":            ExternalOpen,
			"in_triage":              ExternalOpen,
			"not_affected":           ExternalNotAffected,
			"false_positive":         ExternalNotAffected,
			"resolved":               ExternalFixed,
			"resolved_with_pedigree": ExternalFixed,
		},
		Accept: []ExternalAccept{
			{Meaning: ExternalFixed, Automated: false},
			{Meaning: ExternalNotAffected, Automated: false},
		},
	}, {
		Source: "blackduck",
		Statuses: map[string]ExternalMeaning{
			"NEW":                  ExternalOpen,
			"NEEDS_REVIEW":         ExternalOpen,
			"REMEDIATION_REQUIRED": ExternalOpen,
			"AFFECTED":             ExternalOpen,
			"UNDER_INVESTIGATION":  ExternalOpen,
			"NOT_AFFECTED":         ExternalNotAffected,
			"MITIGATED":            ExternalNotAffected,
			"PATCHED":              ExternalFixed,
			"REMEDIATION_COMPLETE": ExternalFixed,
			"IGNORED":              ExternalSuppressed,
			"DUPLICATE":            ExternalSuppressed,
		},
		Accept: []ExternalAccept{
			{Meaning: ExternalFixed, Automated: false},
			{Meaning: ExternalNotAffected, Automated: false},
		},
	}}
}

// withBuiltInSources returns the external sources of a policy: the given ones, a built-in
// one for every source that is not given, ordered by source, each with its accepted
// meanings in a fixed order. It does not change its argument.
func withBuiltInSources(external []ExternalSource) []ExternalSource {
	sources := make([]ExternalSource, 0, len(external)+1)
	for _, source := range external {
		source.Accept = slices.Clone(source.Accept)
		sources = append(sources, source)
	}
	for _, builtIn := range DefaultExternalSources() {
		if !slices.ContainsFunc(external, func(s ExternalSource) bool { return s.Source == builtIn.Source }) {
			sources = append(sources, builtIn)
		}
	}
	slices.SortStableFunc(sources, func(a, b ExternalSource) int {
		return cmp.Compare(a.Source, b.Source)
	})
	for i := range sources {
		if sources[i].Statuses == nil {
			sources[i].Statuses = map[string]ExternalMeaning{}
		}
		if sources[i].Accept == nil {
			sources[i].Accept = []ExternalAccept{}
		}
		slices.SortFunc(sources[i].Accept, func(a, b ExternalAccept) int {
			if c := cmp.Compare(a.Meaning, b.Meaning); c != 0 {
				return c
			}
			if a.Automated == b.Automated {
				return 0
			}
			if b.Automated {
				return -1
			}
			return 1
		})
		sources[i].Accept = slices.Compact(sources[i].Accept)
	}
	return sources
}

// ExternalSourceFor returns the entry of the policy for a source.
func (p Policy) ExternalSourceFor(source string) (*ExternalSource, bool) {
	for i := range p.External {
		if p.External[i].Source == source {
			return &p.External[i], true
		}
	}
	return nil, false
}

// ExternalFor reads the assessment a source made of a finding through the policy. It
// returns nil when the source made none (a is nil) or the policy has no entry for the
// source.
func (p Policy) ExternalFor(source string, a *scan.SourceAssessment) *ExternalAssessment {
	if a == nil {
		return nil
	}
	entry, ok := p.ExternalSourceFor(source)
	if !ok {
		return nil
	}
	meaning, ok := entry.Statuses[a.Status]
	if !ok {
		meaning = ExternalOpen
	}
	return &ExternalAssessment{
		Source:    source,
		Status:    a.Status,
		Meaning:   meaning,
		Comment:   a.Comment,
		Automated: a.Automated,
		UpdatedAt: a.UpdatedAt,
	}
}

// accepts reports whether the policy lets an external assessment change the effective
// state of its finding.
func (p Policy) accepts(external *ExternalAssessment) bool {
	if external == nil {
		return false
	}
	entry, ok := p.ExternalSourceFor(external.Source)
	return ok && entry.accepts(external.Meaning, external.Automated)
}
