package triage

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"ocm.software/open-component-model/bindings/go/scan"
)

// ErrUnknownCategorisation is matched by the error Assess returns when the outcome of an
// assessment would be a categorisation the policy does not have: the severity of the
// rescoring that applies, or the categorisation of value 0 an accepted external
// assessment leads to.
var ErrUnknownCategorisation = errors.New("categorisation is not part of the triage policy")

// Finding is a finding as it is assessed: its type and its data.
type Finding struct {
	// Type is the finding type.
	Type scan.FindingType
	// Data is the finding in the shape odg-core stores for its type, for a vulnerability
	// for example {package_name, package_version, cve, cvss_score, …}. It holds what a
	// JSON object decodes to: strings, float64 numbers, booleans, nil, []any and
	// map[string]any. Lists of strings may also be a []string.
	Data map[string]any
}

// Assessment is the effective state of a finding in one usage: what its source says,
// and what remains of that after rescorings and external assessments.
type Assessment struct {
	// Severity is the id of the categorisation the finding has as its source reports it.
	Severity string
	// SeverityValue is the value of that categorisation.
	SeverityValue int
	// EffectiveSeverity is the id of the categorisation that counts.
	EffectiveSeverity string
	// EffectiveValue is the value of that categorisation. Zero: nothing is to be done.
	EffectiveValue int
	// Rescoring is the rescoring that decided the effective categorisation. Nil when none
	// applies. It points into the candidates Assess was given.
	Rescoring *Rescoring
	// Justification is the justification of that rescoring: why the finding does not
	// affect the usage. Empty without a rescoring, and for one that gives none.
	Justification Justification
	// External is the assessment of the finding's source, as Assess was given it. It is
	// set whether or not it changed anything.
	External *ExternalAssessment
	// ExternalApplied says that the effective categorisation comes from External.
	ExternalApplied bool
	// DueDate is when the finding has to be dealt with. It is the zero time when there is
	// no deadline: the effective value is zero, or nothing sets a processing time.
	DueDate time.Time
}

// Categorise returns the categorisation the finding has as its source reports it. See
// FindingConfig.Categorise for the rules. It reports false when the policy has no
// configuration for the finding type or the finding fits no categorisation.
func (p Policy) Categorise(f Finding) (*Categorisation, bool) {
	cfg, ok := p.Config(f.Type)
	if !ok {
		return nil, false
	}
	return cfg.Categorise(f.Data)
}

// SelectRescoring returns the rescoring among the candidates that decides about the
// finding f in the usage res: the first of ApplicableRescorings. Nil when none applies.
//
// The result points into candidates. Candidates that are not about the finding cost
// little, so a caller may pass the rescorings of a whole batch of findings.
func SelectRescoring(res scan.Resource, f Finding, candidates []Rescoring) (*Rescoring, error) {
	return selectRescoring(&res, f, candidates, false, nil)
}

// ApplicableRescorings returns the rescorings among the candidates that apply to the
// finding f in the usage res, the one that decides first. Empty when none applies.
//
// A candidate applies when it is for the finding's type, its subject matches the
// subject of the finding (Subject.Matches) and its scope applies to res
// (RescoringScope.Applies). They are ordered by precedence: the most specific scope
// first (single, then artefact, component, global); among equals the one created last,
// and of those the one with the greater ID. This is the one order rescorings have:
// SelectRescoring and Assess take its first element.
//
// The results point into candidates.
func ApplicableRescorings(res scan.Resource, f Finding, candidates []Rescoring) ([]*Rescoring, error) {
	var applicable []*Rescoring
	if _, err := selectRescoring(&res, f, candidates, false, &applicable); err != nil {
		return nil, err
	}
	// Stable: candidates that are equal in everything the order looks at keep the order
	// they were given in, of which selectRescoring takes the first.
	slices.SortStableFunc(applicable, func(a, b *Rescoring) int {
		switch {
		case a.precedes(b, false):
			return -1
		case b.precedes(a, false):
			return 1
		default:
			return 0
		}
	})
	return applicable, nil
}

// selectRescoring walks the candidates once and returns the one that decides: the first
// of the applicable ones in the order of precedes. When all is not nil, every candidate
// that applies is appended to it as well, in the order of the candidates.
//
// It is the one place that says which rescorings apply. It is what every assessment
// runs, which is why it builds no list unless asked to, and why the loop is written out
// here instead of calling something per candidate.
func selectRescoring(res *scan.Resource, f Finding, candidates []Rescoring, legacy bool, all *[]*Rescoring) (*Rescoring, error) {
	var (
		best        *Rescoring
		subject     Subject
		lineage     string
		haveSubject bool
		extraID     lazyVersionlessExtraID
	)
	for i := range candidates {
		candidate := &candidates[i]
		if candidate.FindingType != f.Type {
			continue
		}
		if !haveSubject {
			var err error
			if legacy {
				lineage, err = LineageSubject(f.Type, f.Data)
			} else {
				subject, err = FindingSubject(f.Type, f.Data)
			}
			if err != nil {
				return nil, fmt.Errorf("finding of type %s: %w", f.Type, err)
			}
			haveSubject = true
		}
		if legacy {
			if candidate.Subject.legacyKey() != lineage {
				continue
			}
		} else if !candidate.Subject.Matches(subject) {
			continue
		}
		if !scopeApplies(&candidate.Scope, res, &extraID) {
			continue
		}
		if all != nil {
			*all = append(*all, candidate)
		}
		if best == nil || candidate.precedes(best, legacy) {
			best = candidate
		}
	}
	return best, nil
}

// precedes reports whether r decides instead of other when both apply. It is the order
// of ApplicableRescorings.
func (r *Rescoring) precedes(other *Rescoring, legacy bool) bool {
	if !legacy {
		if rank, otherRank := Rank(r.Scope.Scope), Rank(other.Scope.Scope); rank != otherRank {
			return rank > otherRank
		}
	}
	if !r.CreatedAt.Equal(other.CreatedAt) {
		return r.CreatedAt.After(other.CreatedAt)
	}
	return r.ID > other.ID
}

// Assess returns the effective state of the finding f in the usage res.
//
// candidates are the rescorings that may apply; SelectRescoring picks the one that does.
// external is the assessment of the finding's source as the policy reads it
// (Policy.ExternalFor), nil when there is none. discoveredAt is when the finding was
// first discovered in the lineage of res; deadlines count from it.
//
// It reports false, and nothing is to be reported for the finding, when the policy has
// no configuration for the finding type, the configuration's filter does not include
// res, or the finding fits no categorisation.
//
// The effective categorisation is, in this order:
//
//  1. the severity of the rescoring that applies;
//  2. without one, the categorisation of value 0 when the policy accepts the external
//     assessment (ExternalApplied is then set);
//  3. else the categorisation of the finding as its source reports it.
//
// The due date is the one the rescoring sets; else discoveredAt plus the allowed
// processing time of the rescoring, else of the effective categorisation. There is none
// when the effective value is 0, when an external assessment was applied, or when
// nothing gives a processing time.
//
// An error matching ErrUnknownCategorisation says that the outcome is a categorisation
// the policy does not have; the finding then keeps the state it had.
func (p Policy) Assess(
	res scan.Resource, f Finding, candidates []Rescoring, external *ExternalAssessment, discoveredAt time.Time,
) (Assessment, bool, error) {
	cfg, ok := p.Config(f.Type)
	if !ok || !cfg.Matches(res) {
		return Assessment{}, false, nil
	}
	categorisation, ok := cfg.Categorise(f.Data)
	if !ok {
		return Assessment{}, false, nil
	}
	assessment := Assessment{
		Severity:      categorisation.ID,
		SeverityValue: categorisation.Value,
		External:      external,
	}

	effective := categorisation
	if len(candidates) > 0 {
		rescoring, err := selectRescoring(&res, f, candidates, false, nil)
		if err != nil {
			return Assessment{}, false, err
		}
		if rescoring != nil {
			if effective, ok = cfg.CategorisationByID(rescoring.Severity); !ok {
				return Assessment{}, false, fmt.Errorf("%w: %q of rescoring %q for %s",
					ErrUnknownCategorisation, rescoring.Severity, rescoring.ID, f.Type)
			}
			assessment.Rescoring = rescoring
			assessment.Justification = rescoring.Justification
		}
	}
	if assessment.Rescoring == nil && p.accepts(external) {
		if effective, ok = cfg.NoneCategorisation(); !ok {
			return Assessment{}, false, fmt.Errorf("%w: %s has none of value 0 for the accepted assessment %q of %s",
				ErrUnknownCategorisation, f.Type, external.Status, external.Source)
		}
		assessment.ExternalApplied = true
	}

	assessment.EffectiveSeverity = effective.ID
	assessment.EffectiveValue = effective.Value
	assessment.DueDate = computeDueDate(effective, assessment.Rescoring, discoveredAt)
	return assessment, true, nil
}

// computeDueDate returns when a finding of the effective categorisation is due, the zero time
// when it has no deadline.
func computeDueDate(effective *Categorisation, rescoring *Rescoring, discoveredAt time.Time) time.Time {
	if effective.Value == 0 {
		return time.Time{}
	}
	if rescoring != nil {
		if rescoring.DueDate != nil {
			return *rescoring.DueDate
		}
		if rescoring.AllowedProcessingTime != nil {
			return discoveredAt.Add(*rescoring.AllowedProcessingTime)
		}
	}
	if allowed, ok := effective.AllowedProcessingTime.Duration(); ok {
		return discoveredAt.Add(allowed)
	}
	return time.Time{}
}
