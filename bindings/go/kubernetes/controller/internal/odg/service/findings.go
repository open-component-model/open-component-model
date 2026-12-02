package service

import (
	"cmp"
	"context"
	"slices"
	"time"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// Findings are what scanners found, as it is assessed in resources.
type Findings struct{ *core }

// FindingQuery selects findings in resources. At least one of Resources, Components and
// PolicyID is required; several of them select what all of them select. Every other
// field narrows, and an empty one does not.
type FindingQuery struct {
	// Resources are selectors (see Inventory.Select): the findings in the resources
	// they match.
	Resources []scan.Resource
	// Components selects the findings in the resources of component versions; an entry
	// without version stands for every version.
	Components []store.ComponentVersion
	// PolicyID selects the findings in the resources a scan policy selects at present.
	PolicyID    string
	Types       []scan.FindingType
	Datasources []string
	// MinSeverityValue selects findings whose effective value is at least this.
	MinSeverityValue int
	// DueBefore selects findings that are due before that day.
	DueBefore time.Time
	// IncludeResolved also returns findings in state resolved.
	IncludeResolved bool
	// AsOf returns the state at that instant instead of the present one.
	AsOf time.Time
}

// Finding is one finding as it is assessed in one resource.
type Finding struct {
	store.Assessment

	// Meaning is what the status of Assessment.External means under the triage policy
	// in force; empty when the source says nothing about the finding.
	Meaning triage.ExternalMeaning
}

// Query returns one page of the findings the query selects in resources the principal
// sees. Without FindingQuery.AsOf they are ordered by due date (those without one last),
// then by effective value descending, resource and finding; with it by resource and
// finding. A resource, component or scan policy the principal does not see selects
// nothing.
func (s Findings) Query(ctx context.Context, p auth.Principal, q FindingQuery, page store.Page) ([]Finding, string, error) {
	scope, visible, err := s.reading(ctx, p, readers)
	if err != nil {
		return nil, "", err
	}
	if len(q.Resources) == 0 && len(q.Components) == 0 && q.PolicyID == "" {
		return nil, "", invalidf("at least one of resources, components and policy_id is required")
	}
	if q.MinSeverityValue < 0 {
		return nil, "", invalidf("min_severity_value must not be negative")
	}
	for _, component := range q.Components {
		if component.Name == "" {
			return nil, "", invalidf("components: a component needs a name")
		}
	}
	for _, selector := range q.Resources {
		if _, err := selectorFilter(selector); err != nil {
			return nil, "", err
		}
	}

	// selected are the resources the query is about; nil stands for "not narrowed".
	var selected []int64
	narrow := func(ids []int64) {
		slices.Sort(ids)
		ids = slices.Compact(ids)
		if selected == nil {
			selected = append([]int64{}, ids...)
			return
		}
		selected = slices.DeleteFunc(selected, func(id int64) bool {
			_, found := slices.BinarySearch(ids, id)
			return !found
		})
	}
	if len(q.Resources) > 0 {
		var ids []int64
		for _, selector := range q.Resources {
			resources, err := s.match(ctx, visible, selector)
			if err != nil {
				return nil, "", err
			}
			for i := range resources {
				ids = append(ids, resources[i].ID)
			}
		}
		narrow(ids)
	}
	if len(q.Components) > 0 {
		resources, err := s.store.ResourcesOfComponentVersions(ctx, q.Components, nil, visible)
		if err != nil {
			return nil, "", err
		}
		ids := make([]int64, 0, len(resources))
		for i := range resources {
			ids = append(ids, resources[i].ID)
		}
		narrow(ids)
	}
	if q.PolicyID != "" {
		policy, err := s.policyVisible(ctx, q.PolicyID, scope)
		if err != nil {
			return nil, "", err
		}
		if policy == nil {
			selected = []int64{}
		}
	}

	filter := store.AssessmentFilter{
		Visible:           visible,
		ResourceIDs:       selected,
		PolicyID:          q.PolicyID,
		Types:             q.Types,
		Datasources:       q.Datasources,
		MinEffectiveValue: q.MinSeverityValue,
		DueBefore:         q.DueBefore,
		IncludeResolved:   q.IncludeResolved,
	}
	var (
		assessments []store.Assessment
		next        string
	)
	if selected != nil && len(selected) == 0 {
		// Nothing is selected. The token is still checked by the list it belongs to,
		// with a filter that shows nothing.
		filter.Visible = store.OnlyTenants()
	}
	if q.AsOf.IsZero() {
		assessments, next, err = s.store.ListAssessments(ctx, filter, page)
	} else {
		assessments, next, err = s.store.ListAssessmentsAsOf(ctx, filter, q.AsOf, page)
	}
	if err != nil {
		return nil, "", badToken(err)
	}
	findings, err := s.read(ctx, assessments)
	return findings, next, err
}

// read adds to assessments what the triage policy in force makes of the statuses of
// their sources.
func (c *core) read(ctx context.Context, assessments []store.Assessment) ([]Finding, error) {
	findings := make([]Finding, len(assessments))
	var (
		policy triage.Policy
		loaded bool
	)
	for i := range assessments {
		findings[i].Assessment = assessments[i]
		external := assessments[i].External
		if external == nil {
			continue
		}
		if !loaded {
			var err error
			if policy, err = c.policy(ctx); err != nil {
				return nil, err
			}
			loaded = true
		}
		findings[i].Meaning = triage.ExternalOpen
		if meant := policy.ExternalFor(external.Source, external.SourceAssessment()); meant != nil {
			findings[i].Meaning = meant.Meaning
		}
	}
	return findings, nil
}

// The states of the compliance summary of a resource for one finding type.
const (
	// SummaryUnknown is the categorisation of a finding type nobody scanned the
	// resource for: its value is SummaryUnknownValue.
	SummaryUnknown = "UNKNOWN"
	// SummaryClean is the categorisation of a finding type that was scanned for and has
	// no open finding something is to be done about.
	SummaryClean = "CLEAN"
	// SummaryUnknownValue is the value of SummaryUnknown.
	SummaryUnknownValue = -1
	// ScanStatusNoData says that no datasource of the finding type scanned the resource.
	ScanStatusNoData = "no_data"
	// ScanStatusOK says that one did.
	ScanStatusOK = "ok"
)

// legacyDatasources are the datasources of odg-core that report a finding type, beside
// the configured scanners that declare it.
var legacyDatasources = map[scan.FindingType][]string{
	scan.FindingTypeVulnerability: {"bdba", "trivy"},
	triage.FindingTypeLicense:     {"bdba"},
	triage.FindingTypeIP:          {"blackduck"},
	triage.FindingTypeMalware:     {"clamav"},
	triage.FindingTypeCrypto:      {"crypto"},
	triage.FindingTypeOSID:        {"osid"},
	triage.FindingTypeCodeQL:      {"codeql"},
	triage.FindingTypeDiki:        {"diki"},
	triage.FindingTypeFalco:       {"falco"},
	triage.FindingTypeGHAS:        {"ghas"},
	triage.FindingTypeInventory:   {"inventory"},
	triage.FindingTypeKyverno:     {"kyverno"},
	triage.FindingTypeSAST:        {"sast"},
}

// SummaryEntry is the compliance state of a resource for one finding type.
type SummaryEntry struct {
	Type scan.FindingType
	// Source is the datasource of the worst open finding, empty when there is none.
	Source string
	// Categorisation is the worst effective categorisation among the open findings,
	// SummaryClean when nothing is to be done, SummaryUnknown when nobody scanned.
	Categorisation string
	// Value is the value of that categorisation, 0 for SummaryClean and
	// SummaryUnknownValue for SummaryUnknown.
	Value int
	// ScanStatus is ScanStatusOK or ScanStatusNoData.
	ScanStatus string
}

// ResourceSummary is the compliance state of one resource.
type ResourceSummary struct {
	Resource store.Resource
	// Entries has one entry per finding type the triage policy in force assesses for
	// the resource, ordered by type.
	Entries []SummaryEntry
}

// Summary returns the compliance state of the resources of component versions the
// principal sees, ordered by component name, component version and resource id.
//
// A resource has one entry per finding type of the triage policy in force whose
// configuration includes the resource. The datasources of a type are the configured
// scanners that declare it and the datasources of odg-core that report it. As long as
// none of them scanned the artifact of the resource successfully the entry is unknown;
// otherwise it is clean when no open finding of the type has an effective value above 0,
// and else names the worst effective categorisation and the datasource of that finding.
func (s Findings) Summary(ctx context.Context, p auth.Principal, versions []store.ComponentVersion) ([]ResourceSummary, error) {
	_, visible, err := s.reading(ctx, p, readers)
	if err != nil {
		return nil, err
	}
	for _, version := range versions {
		if version.Name == "" {
			return nil, invalidf("a component needs a name")
		}
	}
	if len(versions) == 0 {
		return []ResourceSummary{}, nil
	}
	resources, err := s.store.ResourcesOfComponentVersions(ctx, versions, nil, visible)
	if err != nil {
		return nil, err
	}
	return s.summarise(ctx, resources)
}

// summarise computes the compliance state of resources.
func (c *core) summarise(ctx context.Context, resources []store.Resource) ([]ResourceSummary, error) {
	policy, err := c.policy(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(resources))
	var artifacts []int64
	for i := range resources {
		ids = append(ids, resources[i].ID)
		if resources[i].ArtifactID != nil {
			artifacts = append(artifacts, *resources[i].ArtifactID)
		}
	}
	slices.Sort(artifacts)
	artifacts = slices.Compact(artifacts)
	scans, err := c.store.ArtifactScans(ctx, artifacts)
	if err != nil {
		return nil, err
	}
	rows, err := c.store.SummaryRows(ctx, ids)
	if err != nil {
		return nil, err
	}

	// succeeded holds, per artifact, the scanners that scanned it successfully.
	succeeded := map[int64][]string{}
	for i := range scans {
		if scans[i].SucceededAt != nil {
			succeeded[scans[i].ArtifactID] = append(succeeded[scans[i].ArtifactID], scans[i].Scanner)
		}
	}
	byResource := map[int64][]store.SummaryRow{}
	for _, row := range rows {
		byResource[row.ResourceID] = append(byResource[row.ResourceID], row)
	}
	// datasources holds, per finding type, who reports it.
	datasources := map[scan.FindingType][]string{}
	for _, config := range policy.Findings {
		sources := slices.Clone(legacyDatasources[config.Type])
		for _, listed := range c.scanners.List() {
			if slices.Contains(listed.Status.Capabilities.FindingTypes, config.Type) {
				sources = append(sources, listed.Name)
			}
		}
		datasources[config.Type] = sources
	}

	summaries := make([]ResourceSummary, 0, len(resources))
	for i := range resources {
		resource := resources[i]
		summary := ResourceSummary{Resource: resource, Entries: []SummaryEntry{}}
		for j := range policy.Findings {
			config := &policy.Findings[j]
			if !config.Matches(resource.Resource) {
				continue
			}
			entry := SummaryEntry{Type: config.Type, Categorisation: SummaryUnknown, Value: SummaryUnknownValue, ScanStatus: ScanStatusNoData}
			scanned := false
			if resource.ArtifactID != nil {
				scanned = slices.ContainsFunc(succeeded[*resource.ArtifactID], func(scanner string) bool {
					return slices.Contains(datasources[config.Type], scanner)
				})
			}
			if scanned {
				entry.Categorisation, entry.Value, entry.ScanStatus = SummaryClean, 0, ScanStatusOK
				for _, row := range byResource[resource.ID] {
					if row.Type == config.Type && row.Open > 0 && row.WorstValue > entry.Value {
						entry.Categorisation, entry.Value, entry.Source = row.WorstSeverity, row.WorstValue, row.Datasource
					}
				}
			}
			summary.Entries = append(summary.Entries, entry)
		}
		slices.SortFunc(summary.Entries, func(a, b SummaryEntry) int { return cmp.Compare(a.Type, b.Type) })
		summaries = append(summaries, summary)
	}
	return summaries, nil
}
