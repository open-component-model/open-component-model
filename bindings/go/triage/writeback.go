package triage

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"

	"ocm.software/open-component-model/bindings/go/scan"
)

// WritebackSource says how a triage policy writes decisions back to one source that
// keeps a triage state of its own per finding, for example the remediation status of
// Black Duck: which status of the source a decision becomes.
//
// A source holds one state per finding of an artifact, whoever uses the artifact. What
// is written is therefore decided over every usage of the artifact (Policy.WritebackFor).
// A policy without an entry for a source writes nothing to it.
type WritebackSource struct {
	// Source is the datasource of the findings the entry is for, for example "blackduck".
	Source string `json:"source"`
	// Open is the status literal the source uses for a finding nobody decided about: what
	// a finding is set back to when it is not decided the same way in every usage (any
	// more). It may be empty, for a source whose undecided state is that it holds no
	// triage at all; an entry that does not name it has the empty literal.
	Open string `json:"open"`
	// Statuses maps the id of the categorisation a rescoring gave a finding to the status
	// literal the source is to hold for it. A decision for a categorisation that is not
	// listed is not written: the finding counts as undecided.
	Statuses map[string]string `json:"statuses"`
}

// Validate checks the entry by itself: it names its source, and no decision is mapped
// to the status that says nobody decided, or to none. That the keys of Statuses are
// categorisations of the policy is checked where the policy is made (NewPolicy,
// ParsePolicy).
func (s *WritebackSource) Validate() error {
	if s.Source == "" {
		return errors.New("writeback source without source")
	}
	var errs []error
	for _, id := range slices.Sorted(maps.Keys(s.Statuses)) {
		switch status := s.Statuses[id]; status {
		case "":
			errs = append(errs, fmt.Errorf("categorisation %q: mapped to no status", id))
		case s.Open:
			errs = append(errs, fmt.Errorf("categorisation %q: mapped to %q, the status of a finding nobody decided about (open)", id, status))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("writeback source %q: %w", s.Source, err)
	}
	return nil
}

// PolicyOption adds to the policy NewPolicy makes.
type PolicyOption func(*policyDocument)

// WithWriteback makes the policy write decisions back to the given sources, one entry
// per source. A policy made without it writes nothing back: there are no built-in
// entries.
func WithWriteback(sources ...WritebackSource) PolicyOption {
	return func(doc *policyDocument) {
		doc.Writeback = append(doc.Writeback, sources...)
	}
}

// normalisedWriteback returns the entries as a policy holds them: ordered by source,
// each with a map of its own that is never nil. Nil for no entries, so that a policy
// that writes nothing back has no "writeback" member.
func normalisedWriteback(sources []WritebackSource) []WritebackSource {
	if len(sources) == 0 {
		return nil
	}
	normalised := make([]WritebackSource, len(sources))
	for i, source := range sources {
		source.Statuses = maps.Clone(source.Statuses)
		if source.Statuses == nil {
			source.Statuses = map[string]string{}
		}
		normalised[i] = source
	}
	slices.SortStableFunc(normalised, func(a, b WritebackSource) int { return cmp.Compare(a.Source, b.Source) })
	return normalised
}

// validateWriteback checks the write-back entries of a policy against its finding
// configurations.
func validateWriteback(sources []WritebackSource, cfgs []FindingConfig) error {
	if len(sources) == 0 {
		return nil
	}
	categorisations := map[string]struct{}{}
	for i := range cfgs {
		for j := range cfgs[i].Categorisations {
			categorisations[cfgs[i].Categorisations[j].ID] = struct{}{}
		}
	}
	var errs []error
	seen := make(map[string]struct{}, len(sources))
	for i := range sources {
		source := &sources[i]
		if err := source.Validate(); err != nil {
			errs = append(errs, err)
			continue
		}
		if _, ok := seen[source.Source]; ok {
			errs = append(errs, fmt.Errorf("more than one writeback source %q", source.Source))
		}
		seen[source.Source] = struct{}{}
		for _, id := range slices.Sorted(maps.Keys(source.Statuses)) {
			if _, ok := categorisations[id]; !ok {
				errs = append(errs, fmt.Errorf("writeback source %q: %q is no categorisation of a finding configuration of the policy", source.Source, id))
			}
		}
	}
	return errors.Join(errs...)
}

// WritebackSourceFor returns the write-back entry of the policy for a source.
func (p Policy) WritebackSourceFor(source string) (*WritebackSource, bool) {
	for i := range p.Writeback {
		if p.Writeback[i].Source == source {
			return &p.Writeback[i], true
		}
	}
	return nil, false
}

// WritebackUsage is the assessment of a finding in one usage of its artifact, as far as
// writing it back looks at it.
type WritebackUsage struct {
	// EffectiveSeverity is the id of the categorisation that counts for the finding in
	// the usage (Assessment.EffectiveSeverity). Empty when the finding has no open
	// assessment there: it is resolved, or the policy does not report it for the usage.
	EffectiveSeverity string
	// RescoringID is the id of the rescoring that decided EffectiveSeverity
	// (Assessment.Rescoring). Empty when none did: the categorisation is the one the
	// source reports, or it follows from an external assessment the policy accepts.
	RescoringID string
	// RescoringComment is the comment of that rescoring.
	RescoringComment string
}

// WritebackState is the triage state a source is to hold for a finding.
type WritebackState struct {
	// Status is the status literal of the source: the one the policy maps the decision
	// to, or the source's literal for a finding nobody decided about (WritebackSource.Open).
	Status string
	// Comment is the comment the source is to hold with the status. It starts with
	// scan.WrittenAssessmentPrefix; it is empty when the finding is not decided.
	Comment string
	// Decided says that the finding is decided the same way in every usage, so that
	// Status is that decision. Otherwise Status is the undecided state.
	Decided bool
}

// writebackUndisclosed is the comment of a decision several rescorings made: it says
// nothing of what any of them says.
const writebackUndisclosed = scan.WrittenAssessmentPrefix + " decided in Open Delivery Gear"

// WritebackFor returns the state the source is to hold for one of its findings, given
// the assessments of the finding in every usage of its artifact, whatever tenant a usage
// belongs to. It reports false, and nothing is to be written, when the policy has no
// write-back entry for the source.
//
// A source holds one state per finding of an artifact. A decision is therefore written
// only when it holds for every usage:
//
//   - The finding is decided (WritebackState.Decided) when there is at least one usage,
//     every usage has it decided by a rescoring (WritebackUsage.RescoringID), and the
//     entry maps the effective categorisation of every usage to one and the same status
//     of the source. The state is then that status. A categorisation that follows from
//     what the source itself says (an accepted external assessment) is no decision to
//     write back to it.
//   - In every other case the state is the status of the entry for a finding nobody
//     decided about (WritebackSource.Open), without a comment: no usage; a usage without
//     a rescoring that decides, or without an open assessment; a decision the entry maps
//     to no status; decisions that map to different statuses.
//
// That way the decision of one tenant never reaches another tenant through the source:
// as long as a usage of the artifact is undecided, the source says undecided.
//
// The comment of a decided state starts with scan.WrittenAssessmentPrefix, which marks
// the state as written back. When one and the same rescoring decides every usage, it
// goes on with the id of that rescoring and its comment, "[ODG] rescoring <id>: <comment>",
// the id first so that a source that cuts comments short keeps it: such a rescoring is
// either service-wide or of the one tenant that uses the artifact, and says nothing a
// usage's tenant does not know. When several rescorings decide, of whichever tenants,
// the comment names none of them and none of what they say: "[ODG] decided in Open
// Delivery Gear".
//
// Only which assessments there are counts, not how many usages have each: giving the
// same WritebackUsage twice changes nothing, so a caller may pass the distinct ones.
func (p Policy) WritebackFor(source string, usages []WritebackUsage) (WritebackState, bool) {
	entry, ok := p.WritebackSourceFor(source)
	if !ok {
		return WritebackState{}, false
	}
	undecided := WritebackState{Status: entry.Open}
	if len(usages) == 0 {
		return undecided, true
	}
	status := ""
	one := true
	for i := range usages {
		usage := &usages[i]
		if usage.RescoringID == "" {
			return undecided, true
		}
		mapped, ok := entry.Statuses[usage.EffectiveSeverity]
		if !ok || (i > 0 && mapped != status) {
			return undecided, true
		}
		status = mapped
		one = one && usage.RescoringID == usages[0].RescoringID
	}
	decided := WritebackState{Status: status, Comment: writebackUndisclosed, Decided: true}
	if one {
		decided.Comment = scan.WrittenAssessmentPrefix + " rescoring " + usages[0].RescoringID
		if comment := usages[0].RescoringComment; comment != "" {
			decided.Comment += ": " + comment
		}
	}
	return decided, true
}
