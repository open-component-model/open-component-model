package apiv2

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"time"

	openapi_types "github.com/oapi-codegen/runtime/types"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/service"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
)

// emptyObject is what a free-form member is when there is nothing to say.
var emptyObject = jsontext.Value("{}")

// object returns a stored JSON object, "{}" for one that is absent.
func object(value jsontext.Value) jsontext.Value {
	if len(bytes.TrimSpace(value)) == 0 {
		return emptyObject
	}
	return value
}

// list returns a slice that is written as an array also when it is empty: an array the
// contract requires is never null.
func list[T any](values []T) []T {
	if values == nil {
		return []T{}
	}
	return values
}

// texts converts a slice of a string type into one of another.
func texts[To, From ~string](values []From) []To {
	converted := make([]To, len(values))
	for i, value := range values {
		converted[i] = To(value)
	}
	return converted
}

// optional returns nil for the zero time.
func optional(at time.Time) *time.Time {
	if at.IsZero() {
		return nil
	}
	return &at
}

// day returns a day of the contract.
func day(at time.Time) openapi_types.Date {
	return openapi_types.Date{Time: at}
}

// optionalDay returns nil for no day.
func optionalDay(at *time.Time) *openapi_types.Date {
	if at == nil {
		return nil
	}
	return &openapi_types.Date{Time: *at}
}

// toResource returns a usage in the form of the contract: its identity and the tenant
// it belongs to.
func toResource(tenant string, r scan.Resource) odgv2.Resource {
	kind := odgv2.ResourceKind(r.Kind)
	if kind == "" {
		kind = odgv2.ResourceKindResource
	}
	return odgv2.Resource{
		Tenant:           tenant,
		ComponentName:    r.ComponentName,
		ComponentVersion: r.ComponentVersion,
		Digest:           r.Digest,
		ExtraIdentity:    r.ExtraIdentity,
		Kind:             kind,
		Name:             r.Name,
		Type:             r.Type,
		Version:          r.Version,
	}
}

// fromSelector reads a selector of resources: its coordinates and the tenant it names.
func fromSelector(r odgv2.UsageSelector) service.Selector {
	return service.Selector{
		Resource: scan.Resource{
			ComponentName:    r.ComponentName,
			ComponentVersion: r.ComponentVersion,
			Name:             r.Name,
			Version:          r.Version,
			Type:             r.Type,
			ExtraIdentity:    r.ExtraIdentity,
			Digest:           r.Digest,
			Kind:             string(r.Kind),
		},
		Tenant: r.Tenant,
	}
}

// fromSelectors reads selectors of resources.
func fromSelectors(selectors []odgv2.UsageSelector) []service.Selector {
	converted := make([]service.Selector, len(selectors))
	for i := range selectors {
		converted[i] = fromSelector(selectors[i])
	}
	return converted
}

func toOrigin(o store.PolicyOrigin) odgv2.Origin {
	return odgv2.Origin{Cluster: o.Cluster, ClusterUID: o.ClusterUID, Namespace: o.Namespace, Name: o.Name}
}

// toPolicy returns a scan policy in the form of the contract. The stored spec and
// summary are documents of the contract; one that does not read as such is an error.
func toPolicy(p *store.Policy) (odgv2.ScanPolicy, error) {
	policy := odgv2.ScanPolicy{
		ID:                 p.ID,
		Tenant:             p.Tenant,
		Origin:             toOrigin(p.Origin),
		Generation:         p.Generation,
		ExpandedGeneration: p.ExpandedGeneration,
		SummaryGeneration:  p.SummaryGeneration,
		LastExpandedAt:     p.LastExpandedAt,
		LastError:          p.LastError,
		SummaryRevision:    p.SummaryRevision,
		CreatedAt:          p.CreatedAt,
		UpdatedAt:          p.UpdatedAt,
		DeletedAt:          p.DeletedAt,
	}
	if err := json.Unmarshal(p.Spec, &policy.Spec); err != nil {
		return policy, fmt.Errorf("the stored spec of scan policy %q: %w", p.ID, err)
	}
	if summary := bytes.TrimSpace(p.Summary); len(summary) > 0 && !bytes.Equal(summary, emptyObject) {
		policy.Summary = &odgv2.PolicySummary{}
		if err := json.Unmarshal(summary, policy.Summary); err != nil {
			return policy, fmt.Errorf("the stored summary of scan policy %q: %w", p.ID, err)
		}
		policy.Summary.Findings = list(policy.Summary.Findings)
		policy.Summary.Versions = list(policy.Summary.Versions)
		for i := range policy.Summary.Versions {
			policy.Summary.Versions[i].Worst = list(policy.Summary.Versions[i].Worst)
		}
	}
	return policy, nil
}

func toScanState(s *store.ArtifactScan) odgv2.ArtifactScanState {
	return odgv2.ArtifactScanState{
		Scanner:     s.Scanner,
		Status:      odgv2.ScanStatus(s.Status),
		FinishedAt:  s.FinishedAt,
		SucceededAt: s.SucceededAt,
		DBUpdatedAt: s.DBUpdatedAt,
		Platforms:   list(s.Platforms),
	}
}

func toTracked(r *store.TrackedResource) odgv2.TrackedResource {
	tracked := odgv2.TrackedResource{
		ID:          r.ID,
		Resource:    toResource(r.Tenant, r.Resource.Resource),
		LinkError:   r.LinkError,
		Policies:    list(r.Policies),
		LastScans:   make([]odgv2.ArtifactScanState, len(r.LastScans)),
		Summary:     make([]odgv2.ResourceFindingSummary, len(r.Summary)),
		FirstSeenAt: r.FirstSeenAt,
		LastSeenAt:  r.LastSeenAt,
	}
	for i := range r.LastScans {
		tracked.LastScans[i] = toScanState(&r.LastScans[i])
	}
	for i, row := range r.Summary {
		severity, _ := service.WorstOpen(row.Open, row.WorstSeverity, row.WorstValue)
		tracked.Summary[i] = odgv2.ResourceFindingSummary{
			Type: string(row.Type), Datasource: row.Datasource, Severity: severity, Open: row.Open,
		}
	}
	return tracked
}

func toFinding(f *service.Finding) odgv2.Finding {
	finding := odgv2.Finding{
		ID:                     f.Finding.ID,
		ResourceID:             f.ResourceID,
		Resource:               toResource(f.Tenant, f.Resource),
		Type:                   string(f.Finding.Type),
		Datasource:             f.Finding.Datasource,
		Key:                    f.Finding.Key,
		Platforms:              list(f.Finding.Platforms),
		State:                  odgv2.AssessmentState(f.State),
		Severity:               f.Severity,
		SeverityValue:          f.SeverityValue,
		EffectiveSeverity:      f.EffectiveSeverity,
		EffectiveSeverityValue: f.EffectiveValue,
		DiscoveredAt:           day(f.DiscoveredAt),
		DueDate:                optionalDay(f.DueDate),
		TriagePolicy:           f.TriagePolicy,
		FirstSeenAt:            f.Finding.FirstSeenAt,
		LastSeenAt:             f.Finding.LastSeenAt,
		ResolvedAt:             f.Finding.ResolvedAt,
		Data:                   object(f.Finding.Data),
		Justification:          odgv2.Justification(f.Justification),
	}
	if f.RescoringID != "" {
		finding.RescoringID = &f.RescoringID
	}
	if external := f.External; external != nil {
		finding.ExternalAssessment = &odgv2.ExternalAssessment{
			Source:          external.Source,
			Status:          external.Status,
			Meaning:         odgv2.ExternalMeaning(f.Meaning),
			Comment:         external.Comment,
			Automated:       external.Automated,
			Applied:         f.ExternalApplied,
			SourceUpdatedAt: external.SourceUpdatedAt,
			ObservedAt:      external.ObservedAt,
		}
	}
	if writeback := f.Writeback; writeback != nil {
		finding.SourceWriteback = &odgv2.SourceWriteback{
			DesiredStatus: writeback.DesiredStatus,
			WrittenAt:     writeback.WrittenAt,
			Error:         writeback.LastError,
		}
		if writeback.WrittenAt != nil {
			finding.SourceWriteback.WrittenStatus = &writeback.WrittenStatus
		}
	}
	return finding
}

func toRescoring(r *store.Rescoring) odgv2.Rescoring {
	rescoring := odgv2.Rescoring{
		ID:          r.ID,
		Tenant:      r.Tenant,
		FindingType: string(r.FindingType),
		Subject:     object(r.Selector),
		Scope:       odgv2.RescoringScope(r.Scope.Scope),
		Resource: odgv2.RescoringResource{
			ComponentName:    r.Scope.ComponentName,
			ComponentVersion: r.Scope.ComponentVersion,
			Name:             r.Scope.ResourceName,
			Version:          r.Scope.ResourceVersion,
			ExtraIdentity:    r.ExtraIdentity,
			Kind:             odgv2.RescoringResourceKind(r.Scope.Kind),
		},
		Severity:      r.Severity,
		Comment:       r.Comment,
		Justification: odgv2.Justification(r.Justification),
		Origin:        odgv2.RescoringOrigin(r.Origin),
		DueDate:       optionalDay(r.DueDate),
		MatchingRules: list(r.MatchingRules),
		TriagePolicy:  r.TriagePolicy,
		Evidence:      object(r.Evidence),
		Author:        object(r.Author),
		CreatedAt:     r.CreatedAt,
		RevokedAt:     r.RevokedAt,
		RevokedBy:     r.RevokedBy,
	}
	if r.AllowedProcessingTime != nil {
		seconds := int64(*r.AllowedProcessingTime / time.Second)
		rescoring.AllowedProcessingTimeSeconds = &seconds
	}
	return rescoring
}

func toRescorings(rescorings []store.Rescoring) []odgv2.Rescoring {
	converted := make([]odgv2.Rescoring, len(rescorings))
	for i := range rescorings {
		converted[i] = toRescoring(&rescorings[i])
	}
	return converted
}

func toProposal(p *service.Proposal) odgv2.Proposal {
	return odgv2.Proposal{
		ResourceID:           p.Resource.ID,
		Resource:             toResource(p.Resource.Tenant, p.Resource.Resource),
		FindingType:          string(p.FindingType),
		Finding:              object(p.Finding),
		PackageVersions:      list(p.PackageVersions),
		CurrentSeverity:      p.CurrentSeverity,
		ProposedSeverity:     p.ProposedSeverity,
		MatchingRules:        list(p.MatchingRules),
		ApplicableRescorings: toRescorings(p.ApplicableRescorings),
		DiscoveredAt:         day(p.DiscoveredAt),
		DueDate:              optionalDay(p.DueDate),
	}
}

func toTask(t *service.Task) odgv2.ScanTask {
	task := odgv2.ScanTask{
		ID:             t.ID,
		Kind:           odgv2.TaskKind(t.Kind),
		Scanner:        t.Scanner,
		Digest:         t.Digest,
		Mode:           odgv2.ScanMode(t.Mode),
		Priority:       odgv2.Priority(t.Priority.String()),
		State:          odgv2.TaskState(t.State),
		Cause:          odgv2.TaskCause(t.Cause),
		Attempts:       t.Attempts,
		Rerun:          t.Rerun,
		EnqueuedAt:     t.EnqueuedAt,
		NotBefore:      t.NotBefore,
		LeaseOwner:     t.LeaseOwner,
		LeaseExpiresAt: t.LeaseExpiresAt,
		ExternalID:     t.ExternalID,
		LastError:      t.LastError,
	}
	if t.Resource != nil {
		resource := toResource(t.Resource.Tenant, t.Resource.Resource)
		task.Resource, task.ResourceID = &resource, &t.Resource.ID
	}
	return task
}

func toTasks(tasks []service.Task) []odgv2.ScanTask {
	converted := make([]odgv2.ScanTask, len(tasks))
	for i := range tasks {
		converted[i] = toTask(&tasks[i])
	}
	return converted
}

func toScan(s *store.Scan) odgv2.Scan {
	listed := odgv2.Scan{
		ID:             s.ID,
		Digest:         s.Digest,
		Scanner:        s.Scanner,
		Kind:           odgv2.ScanKind(s.Kind),
		Status:         odgv2.ScanStatus(s.Status),
		Cause:          s.Cause,
		Platforms:      list(s.Platforms),
		Target:         s.Target,
		ScannerVersion: s.ScannerVersion,
		DBUpdatedAt:    s.DBUpdatedAt,
		StartedAt:      s.StartedAt,
		FinishedAt:     s.FinishedAt,
		Details:        object(s.Details),
		Error:          s.Error,
		EvidenceScanID: s.EvidenceScanID,
	}
	if s.EvidenceDigest != "" {
		listed.EvidenceDigest = &s.EvidenceDigest
	}
	return listed
}

func toScanner(s *service.Scanner) odgv2.Scanner {
	capabilities := s.Status.Capabilities
	scanner := odgv2.Scanner{
		Name:          s.Name,
		Endpoint:      s.Endpoint,
		Healthy:       s.Status.Healthy,
		LastError:     s.Status.LastError,
		Version:       capabilities.Version,
		DBUpdatedAt:   optional(capabilities.DBUpdatedAt),
		FindingTypes:  texts[string](capabilities.FindingTypes),
		ResourceTypes: capabilities.ResourceTypes,
		TargetKinds:   texts[string](capabilities.TargetKinds),
		SbomFrom:      s.SBOMFrom,
		ChangeFeed:    capabilities.ChangeFeed,
		Writeback:     s.WritesBack(),
		CheckedAt:     optional(s.Status.CheckedAt),
		SucceededAt:   optional(s.Status.SucceededAt),
		Pending:       s.Pending,
		Running:       s.Running,
		Waiting:       s.Waiting,
		Failed:        s.Failed,
	}
	if capabilities.ChangeFeed {
		scanner.ChangeFeedCheckedAt = s.State.CursorCheckedAt
	}
	return scanner
}

func toEvent(e *service.Event) odgv2.Event {
	event := odgv2.Event{
		ID:          e.ID,
		At:          e.At,
		Kind:        e.Kind,
		Actor:       e.Actor,
		Tenant:      e.Tenant,
		PolicyID:    e.PolicyID,
		ResourceID:  e.ResourceID,
		Digest:      e.Digest,
		FindingID:   e.FindingID,
		RescoringID: e.RescoringID,
		Data:        object(e.Data),
	}
	if e.Resource != nil {
		resource := toResource(e.Resource.Tenant, e.Resource.Resource)
		event.Resource = &resource
	}
	return event
}

func toOperation(o *store.Operation) odgv2.Operation {
	return odgv2.Operation{
		ID:         o.ID,
		Kind:       odgv2.OperationKind(o.Kind),
		Subject:    o.Subject,
		State:      odgv2.OperationState(o.State),
		Processed:  o.Processed,
		Total:      o.Total,
		Actor:      o.Actor,
		CreatedAt:  o.CreatedAt,
		StartedAt:  o.StartedAt,
		FinishedAt: o.FinishedAt,
		Error:      o.Error,
	}
}

func toReport(r *store.PolicyResource) odgv2.ResourceReport {
	totals := store.SumUp(r.Summary)
	report := odgv2.ResourceReport{
		PolicyID:        r.PolicyID,
		Tenant:          r.Tenant,
		Origin:          toOrigin(r.Origin),
		ResourceID:      r.ID,
		Resource:        toTracked(&r.TrackedResource),
		Tasks:           make([]odgv2.ReportTask, len(r.Tasks)),
		Open:            totals.Open,
		EarliestDueDate: optionalDay(totals.EarliestDue),
		Revision:        r.Revision,
	}
	report.WorstSeverity, report.WorstSeverityValue = service.WorstOpen(totals.Open, totals.WorstSeverity, totals.WorstValue)
	for i := range r.Tasks {
		task := &r.Tasks[i]
		report.Tasks[i] = odgv2.ReportTask{
			ID:        task.ID,
			Kind:      odgv2.TaskKind(task.Kind),
			Scanner:   task.Scanner,
			State:     odgv2.TaskState(task.State),
			Attempts:  task.Attempts,
			NotBefore: task.NotBefore,
			LastError: task.LastError,
		}
	}
	return report
}
