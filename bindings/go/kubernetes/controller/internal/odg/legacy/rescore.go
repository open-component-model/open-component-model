package legacy

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/service"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// newRescoring returns the rescoring an entry of type rescorings asks for. Its scope is
// said by the coordinates of the artefact the entry leaves null (odg/model.py,
// ArtefactMetadata.specificity): without component name it is global, without artefact
// name it is bound to the component, without artefact version to the artefact, and
// otherwise to that one version. The user of the entry is not read: the author is who
// asks. It belongs to no tenant.
func newRescoring(e *entry) (service.NewRescoring, error) {
	var data struct {
		Finding               map[string]any `json:"finding"`
		ReferencedType        string         `json:"referenced_type"`
		Severity              string         `json:"severity"`
		MatchingRules         []string       `json:"matching_rules"`
		Comment               *string        `json:"comment"`
		AllowedProcessingTime jsontext.Value `json:"allowed_processing_time"`
		DueDate               *string        `json:"due_date"`
	}
	if err := json.Unmarshal(e.data, &data); err != nil {
		return service.NewRescoring{}, fmt.Errorf("data of a rescoring: %w", err)
	}
	if data.Finding == nil {
		return service.NewRescoring{}, errors.New("data.finding of a rescoring is required")
	}
	resource, err := e.artefact.resource()
	if err != nil {
		return service.NewRescoring{}, err
	}
	scope := triage.ScopeSingle
	switch {
	case resource.ComponentName == "":
		scope = triage.ScopeGlobal
	case resource.Name == "":
		scope = triage.ScopeComponent
	case resource.Version == "":
		scope = triage.ScopeArtefact
	}
	rescoring := service.NewRescoring{
		FindingType: scan.FindingType(data.ReferencedType), Subject: data.Finding, Scope: scope, Resource: resource,
		Severity: data.Severity, Comment: value(data.Comment), MatchingRules: data.MatchingRules,
	}
	if !isNull(data.AllowedProcessingTime) {
		var written string
		if err := json.Unmarshal(data.AllowedProcessingTime, &written); err != nil {
			return service.NewRescoring{}, errors.New(`data.allowed_processing_time must be a string such as "2592000s", "input" or null`)
		}
		allowed, err := triage.ParseAPT(written)
		if err != nil {
			return service.NewRescoring{}, fmt.Errorf("data.allowed_processing_time: %w", err)
		}
		if duration, ok := allowed.Duration(); ok {
			rescoring.AllowedProcessingTime = &duration
		}
	}
	if data.DueDate != nil && *data.DueDate != "" {
		due, err := parseTime(*data.DueDate)
		if err != nil {
			return service.NewRescoring{}, fmt.Errorf("data.due_date: %w", err)
		}
		rescoring.DueDate = new(dateOf(due))
	}
	return rescoring, nil
}

// findRescoring returns the newest rescoring in force the principal sees that equals a
// rescoring a client names: in the finding type, what it is about, the scope and its
// coordinates, the severity, the comment, the processing time and the due date. That is
// what identifies a rescoring in odg-core, except for its author. Nil when there is none.
func (a *API) findRescoring(ctx context.Context, p auth.Principal, wanted *service.NewRescoring) (*store.Rescoring, error) {
	subject, err := triage.RescoringSubject(wanted.FindingType, wanted.Subject)
	if err != nil {
		// What names no finding equals no rescoring.
		return nil, nil
	}
	resource := wanted.Resource
	if resource.Kind == "" {
		resource.Kind = scan.KindResource
	}
	scope := triage.ScopeFor(resource, wanted.Scope)
	rescorings, err := a.listRescorings(ctx, p, service.RescoringFilter{FindingTypes: []scan.FindingType{wanted.FindingType}})
	if err != nil {
		return nil, err
	}
	sameTime := func(x, y *time.Time) bool {
		return (x == nil) == (y == nil) && (x == nil || x.Equal(*y))
	}
	sameDuration := func(x, y *time.Duration) bool {
		return (x == nil) == (y == nil) && (x == nil || *x == *y)
	}
	for i := range rescorings {
		candidate := &rescorings[i]
		if candidate.Tenant == wanted.Tenant && candidate.Scope == scope &&
			candidate.Severity == wanted.Severity && candidate.Comment == wanted.Comment &&
			slices.Equal(candidate.Subject.Keys, subject.Keys) && slices.Equal(candidate.Subject.IDs, subject.IDs) &&
			sameDuration(candidate.AllowedProcessingTime, wanted.AllowedProcessingTime) && sameTime(candidate.DueDate, wanted.DueDate) {
			return candidate, nil
		}
	}
	return nil, nil
}

// createNew creates the rescorings that are not in force already. In odg-core a
// rescoring that is sent again replaces itself; here it is not created a second time.
func (a *API) createNew(ctx context.Context, p auth.Principal, rescorings []service.NewRescoring) error {
	var fresh []service.NewRescoring
	for i := range rescorings {
		existing, err := a.findRescoring(ctx, p, &rescorings[i])
		if err != nil {
			return err
		}
		if existing == nil {
			fresh = append(fresh, rescorings[i])
		}
	}
	if len(fresh) == 0 {
		return nil
	}
	_, err := a.services.Rescorings.Create(ctx, p, fresh)
	return err
}

// createRescorings serves POST /rescore (rescore/artefacts.py, Rescore.post): the
// entries, all of type rescorings, become rescorings, all or none. The answer is 201.
func (a *API) createRescorings(r *http.Request, in *request) (answer, error) {
	entries, err := decodeEntries(in)
	if err != nil {
		return answer{}, err
	}
	rescorings := make([]service.NewRescoring, 0, len(entries))
	for i := range entries {
		if entries[i].meta.Type != typeRescoring {
			return answer{}, badRequestf("rescoring.meta.type=%s", pythonRepr(entries[i].meta.Type))
		}
		rescoring, err := newRescoring(&entries[i])
		if err != nil {
			return answer{}, badRequestf("entries[%d]: %v", i, err)
		}
		rescorings = append(rescorings, rescoring)
	}
	if err := a.createNew(r.Context(), in.principal, rescorings); err != nil {
		return answer{}, err
	}
	return emptyAnswer(http.StatusCreated), nil
}

// rescoringProposal is odg-core's RescoringProposal. Sprints and scanner writebacks do
// not exist in the new model: both are null, which is what the dashboard reads as "none".
type rescoringProposal struct {
	Finding                  map[string]any       `json:"finding"`
	FindingType              string               `json:"finding_type"`
	Severity                 string               `json:"severity"`
	MatchingRules            []string             `json:"matching_rules"`
	ApplicableRescorings     []identifiedMetadata `json:"applicable_rescorings"`
	DiscoveryDate            *string              `json:"discovery_date"`
	DueDate                  *string              `json:"due_date"`
	Sprint                   any                  `json:"sprint"`
	PendingScannerWritebacks any                  `json:"pending_scanner_writebacks"`
}

// proposeRescorings serves GET /rescore (rescore/artefacts.py, Rescore.get): for one
// artefact, the open findings grouped by what a rescoring would be about, each with the
// severity that is proposed and the rescorings that apply, the one that decides first.
func (a *API) proposeRescorings(r *http.Request, in *request) (answer, error) {
	ctx := r.Context()
	var selector scan.Resource
	for _, required := range []struct {
		name   string
		target *string
	}{
		{"componentName", &selector.ComponentName},
		{"componentVersion", &selector.ComponentVersion},
		{"artefactKind", &selector.Kind},
		{"artefactName", &selector.Name},
		{"artefactVersion", &selector.Version},
		{"artefactType", &selector.Type},
	} {
		written, err := in.param(required.name)
		if err != nil {
			return answer{}, err
		}
		*required.target = written
	}
	id := componentArtefactID{ArtefactKind: &selector.Kind}
	kind, err := id.kind()
	if err != nil {
		return answer{}, badRequestf("%v", err)
	}
	selector.Kind = kind
	if in.query.Has("artefactExtraId") && in.query.Get("artefactExtraId") != "" {
		if err := json.Unmarshal([]byte(in.query.Get("artefactExtraId")), &selector.ExtraIdentity); err != nil {
			return answer{}, badRequestf("The value of the artefactExtraId parameter is not allowed: %s", in.query.Get("artefactExtraId"))
		}
	}
	policy, err := a.policy(ctx)
	if err != nil {
		return answer{}, err
	}
	var types []scan.FindingType
	for _, datatype := range in.query["type"] {
		findingType := scan.FindingType(datatype)
		if _, configured := policy.Config(findingType); !configured {
			return answer{}, notFoundf("No configuration for finding type %q found", datatype)
		}
		types = append(types, findingType)
	}
	if selector.ComponentVersion == versionGreatest {
		// No version is named: the proposals are for the resource in the component
		// version the service saw last.
		selector.ComponentVersion = ""
		matched, err := a.services.Inventory.Select(ctx, in.principal, selector)
		if err != nil {
			return answer{}, err
		}
		for i := range matched {
			if i == 0 || matched[i].LastSeenAt.After(matched[0].LastSeenAt) {
				matched[0] = matched[i]
			}
		}
		if len(matched) > 0 {
			selector.ComponentVersion = matched[0].ComponentVersion
		}
	}

	proposals, err := a.services.Rescorings.Propose(ctx, in.principal, []scan.Resource{selector}, types)
	if err != nil {
		return answer{}, err
	}
	answered := make([]rescoringProposal, 0, len(proposals))
	for i := range proposals {
		proposal, err := proposalOf(policy, &proposals[i])
		if err != nil {
			return answer{}, err
		}
		answered = append(answered, proposal)
	}
	return jsonAnswer(http.StatusOK, answered)
}

// proposalOf returns a proposal in the shape of odg-core.
func proposalOf(policy triage.Policy, proposal *service.Proposal) (rescoringProposal, error) {
	var data map[string]any
	if err := json.Unmarshal(proposal.Finding, &data); err != nil {
		return rescoringProposal{}, fmt.Errorf("data of a proposed finding: %w", err)
	}
	rules := proposal.MatchingRules
	if rules == nil {
		rules = []string{}
	}
	answered := rescoringProposal{
		Finding:              reducedFinding(policy, proposal, data),
		FindingType:          string(proposal.FindingType),
		Severity:             proposal.ProposedSeverity,
		MatchingRules:        rules,
		ApplicableRescorings: make([]identifiedMetadata, 0, len(proposal.ApplicableRescorings)),
		DiscoveryDate:        formatDate(proposal.DiscoveredAt),
	}
	if proposal.DueDate != nil {
		answered.DueDate = formatDate(*proposal.DueDate)
	}
	for i := range proposal.ApplicableRescorings {
		envelope, err := rescoringEnvelope(&proposal.ApplicableRescorings[i])
		if err != nil {
			return rescoringProposal{}, err
		}
		answered.ApplicableRescorings = append(answered.ApplicableRescorings, envelope)
	}
	return answered, nil
}

// reducedFinding returns the finding of a proposal as odg-core shows it: for
// vulnerabilities, licences and IP findings the group of findings over the versions of
// one package (rescore/artefacts.py, VulnerabilityFinding, LicenseFinding, IPFinding),
// for every other type the data of the finding. The severity is the one the source of
// the finding reports. File system paths are not known to the new model: the list is
// empty.
func reducedFinding(policy triage.Policy, proposal *service.Proposal, data map[string]any) map[string]any {
	severity := proposal.CurrentSeverity
	if written, ok := data["severity"].(string); ok && written != "" {
		severity = written
	}
	if categorisation, ok := policy.Categorise(triage.Finding{Type: proposal.FindingType, Data: data}); ok {
		severity = categorisation.ID
	}
	versions := proposal.PackageVersions
	if versions == nil {
		versions = []string{}
	}
	list := func(member string) any {
		if items, ok := data[member].([]any); ok {
			return items
		}
		return []any{}
	}
	switch proposal.FindingType {
	case scan.FindingTypeVulnerability:
		var vector any
		if parsed, ok := triage.CVSSv3FromData(data); ok {
			vector = parsed.String()
		}
		return map[string]any{
			"package_name": data["package_name"], "package_versions": versions, "severity": severity, "cve": data["cve"],
			"cvss_score": data["cvss_score"], "cvss_v3_score": data["cvss_score"], "cvss": vector,
			"rating_source": data["rating_source"], "summary": data["summary"], "recommendation": data["recommendation"],
			"urls": list("urls"), "filesystem_paths": []any{},
		}
	case triage.FindingTypeLicense:
		return map[string]any{
			"package_name": data["package_name"], "package_versions": versions, "severity": severity,
			"license": data["license"], "filesystem_paths": []any{},
		}
	case triage.FindingTypeIP:
		return map[string]any{
			"package_name": data["package_name"], "package_versions": versions, "severity": severity,
			"licenses": []any{data["license"]}, "policy_violations": []any{data["policy_violation"]}, "labels": list("labels"),
		}
	}
	reduced := map[string]any{}
	for name, v := range data {
		reduced[name] = v
	}
	reduced["severity"] = severity
	return reduced
}
