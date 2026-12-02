package legacy

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"slices"
	"time"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/importer/legacymodel"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/service"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// requestedRescoring is a rescoring an entry of type rescorings asks for, or names.
type requestedRescoring struct {
	// NewRescoring is the rescoring as the rescoring service takes it. Its tenant is
	// decided when it is created (API.resolveTenants).
	service.NewRescoring

	// named is the tenant the entry or the request names, nil when neither does.
	named *string
}

// scopeOf returns the scope of a rescoring with what it binds, as the rescoring service
// derives it: a rescoring that names no kind is one for resources.
func scopeOf(rescoring *service.NewRescoring) triage.RescoringScope {
	resource := rescoring.Resource
	if resource.Kind == "" {
		resource.Kind = scan.KindResource
	}
	return triage.ScopeFor(resource, rescoring.Scope)
}

// newRescoring returns the rescoring an entry of type rescorings asks for, as the
// package legacymodel maps such an entry: its scope is said by the coordinates of the
// artefact the entry leaves null (odg/model.py, ArtefactMetadata.specificity), what it
// is about by data.finding and data.referenced_type. The user of the entry is not read:
// the author is who asks.
func newRescoring(e *legacymodel.Envelope) (requestedRescoring, error) {
	mapped, err := e.Rescoring()
	if err != nil {
		return requestedRescoring{}, err
	}
	resource, err := e.Resource()
	if err != nil {
		return requestedRescoring{}, err
	}
	return requestedRescoring{
		named: e.Tenant,
		NewRescoring: service.NewRescoring{
			FindingType: mapped.FindingType, Subject: mapped.Selector, Scope: mapped.Scope.Scope, Resource: resource,
			Severity: mapped.Severity, Comment: mapped.Comment, MatchingRules: mapped.MatchingRules,
			AllowedProcessingTime: mapped.AllowedProcessingTime, DueDate: mapped.DueDate,
		},
	}, nil
}

// resolveTenants returns the rescorings a request asks for, each with the tenant it is
// created for (rescoringTenant).
func (a *API) resolveTenants(ctx context.Context, caller auth.Principal, requested []requestedRescoring) ([]service.NewRescoring, error) {
	rescorings := make([]service.NewRescoring, 0, len(requested))
	for i := range requested {
		rescoring := requested[i].NewRescoring
		tenant, err := a.rescoringTenant(ctx, caller, requested[i].named, scopeOf(&rescoring))
		if err != nil {
			return nil, err
		}
		rescoring.Tenant = tenant
		rescorings = append(rescorings, rescoring)
	}
	return rescorings, nil
}

// findRescoring returns the newest rescoring in force the principal sees that equals a
// rescoring a client names: in the finding type, what it is about, the scope and its
// coordinates, the severity, the comment, the processing time and the due date, and in
// the tenant when one is given. That is what identifies a rescoring in odg-core, except
// for its author. Nil when there is none.
func (a *API) findRescoring(ctx context.Context, p auth.Principal, wanted *service.NewRescoring, tenant *string) (*store.Rescoring, error) {
	subject, err := triage.RescoringSubject(wanted.FindingType, wanted.Subject)
	if err != nil {
		// What names no finding equals no rescoring.
		return nil, nil
	}
	scope := scopeOf(wanted)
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
		if (tenant == nil || candidate.Tenant == *tenant) && candidate.Scope == scope &&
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
		existing, err := a.findRescoring(ctx, p, &rescorings[i], &rescorings[i].Tenant)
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
//
// A rescoring belongs to the tenant its entry or the parameter tenant names and applies
// to the usages of that tenant alone. Without a name it belongs to no tenant and
// applies to the usages of every tenant, as in odg-core, when the caller may write
// what belongs to no tenant; else to the one tenant the caller may write that has a
// usage the rescoring applies to; and when there is no such tenant, or several, the
// request is refused (400) and has to name one. A tenant the caller may not write is
// refused with 403.
func (a *API) createRescorings(r *http.Request, in *request) (answer, error) {
	entries, err := decodeEntries(in)
	if err != nil {
		return answer{}, err
	}
	requested := make([]requestedRescoring, 0, len(entries))
	for i := range entries {
		if entries[i].Type != legacymodel.TypeRescoring {
			return answer{}, badRequestf("rescoring.meta.type=%s", pythonRepr(entries[i].Type))
		}
		rescoring, err := newRescoring(&entries[i])
		if err != nil {
			return answer{}, badRequestf("entries[%d]: %v", i, err)
		}
		requested = append(requested, rescoring)
	}
	rescorings, err := a.resolveTenants(r.Context(), in.caller, requested)
	if err != nil {
		return answer{}, err
	}
	if err := a.createNew(r.Context(), in.caller, rescorings); err != nil {
		return answer{}, err
	}
	return emptyAnswer(http.StatusCreated), nil
}

// rescoringProposal is odg-core's RescoringProposal, with the tenant of the usage the
// findings are assessed in. Sprints and scanner writebacks do not exist in the new
// model: both are null, which is what the dashboard reads as "none".
type rescoringProposal struct {
	Tenant                   string               `json:"tenant"`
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
//
// The proposals are for the usage the tenant named by the parameter tenant has of the
// artefact. Without the parameter they are for the usage of every tenant the principal
// sees, one after the other in the order of the tenant names; each proposal says in its
// member tenant whose usage it is about.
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
	kind, err := kindOf(&legacymodel.ComponentArtefactID{ArtefactKind: &selector.Kind})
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
	// The usages the artefact names: with the version "greatest" in whichever component
	// version, of which the one the service saw last is meant.
	greatest := selector.ComponentVersion == versionGreatest
	if greatest {
		selector.ComponentVersion = ""
	}
	matched, err := a.services.Inventory.Select(ctx, in.principal, selector)
	if err != nil {
		return answer{}, err
	}
	answered := []rescoringProposal{}
	for _, tenant := range tenantsOf(matched) {
		only, err := restricted(in.principal, tenant)
		if err != nil {
			return answer{}, err
		}
		wanted := selector
		if greatest {
			var last *store.TrackedResource
			for i := range matched {
				if matched[i].Tenant == tenant && (last == nil || matched[i].LastSeenAt.After(last.LastSeenAt)) {
					last = &matched[i]
				}
			}
			wanted.ComponentVersion = last.ComponentVersion
		}
		proposals, err := a.services.Rescorings.Propose(ctx, only, []scan.Resource{wanted}, types)
		if err != nil {
			return answer{}, err
		}
		for i := range proposals {
			proposal, err := proposalOf(policy, &proposals[i])
			if err != nil {
				return answer{}, err
			}
			answered = append(answered, proposal)
		}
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
		Tenant:               proposal.Resource.Tenant,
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
