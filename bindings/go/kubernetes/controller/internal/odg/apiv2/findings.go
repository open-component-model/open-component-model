package apiv2

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"math"
	"net/http"
	"time"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/service"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// QueryFindings serves queryFindings.
func (a *API) QueryFindings(w http.ResponseWriter, r *http.Request) {
	principal, ok := a.principal(w, r)
	if !ok {
		return
	}
	var body odgv2.QueryFindingsRequest
	if !decode(w, r, maxBody, &body) {
		return
	}
	page, err := paging(body.PageSize, &body.PageToken)
	if err != nil {
		invalidf(w, "%v", err)
		return
	}
	query := service.FindingQuery{
		Selectors:        fromSelectors(body.Resources),
		ResourceIDs:      body.ResourceIds,
		Tenant:           body.Tenant,
		Components:       make([]store.ComponentVersion, len(body.Components)),
		PolicyID:         body.PolicyID,
		Types:            texts[scan.FindingType](body.Types),
		Datasources:      body.Datasources,
		MinSeverityValue: deref(body.MinSeverityValue),
		IncludeResolved:  deref(body.IncludeResolved),
		AsOf:             deref(body.AsOf),
	}
	for i, component := range body.Components {
		query.Components[i] = store.ComponentVersion{Name: component.Name, Version: component.Version}
	}
	if body.DueBefore != nil {
		query.DueBefore = body.DueBefore.Time
	}
	findings, next, err := a.services.Findings.Query(r.Context(), principal, query, page)
	if err != nil {
		fail(w, r, err)
		return
	}
	answer := odgv2.FindingList{Findings: make([]odgv2.Finding, len(findings)), NextPageToken: next}
	for i := range findings {
		answer.Findings[i] = toFinding(&findings[i])
	}
	writeJSON(w, http.StatusOK, answer)
}

// ProposeRescorings serves proposeRescorings.
func (a *API) ProposeRescorings(w http.ResponseWriter, r *http.Request) {
	principal, ok := a.principal(w, r)
	if !ok {
		return
	}
	var body odgv2.ProposeRescoringsRequest
	if !decode(w, r, maxBody, &body) {
		return
	}
	proposals, err := a.services.Rescorings.ProposeFor(r.Context(), principal, service.ProposeInput{
		Selectors: fromSelectors(body.Resources), ResourceIDs: body.ResourceIds, Types: texts[scan.FindingType](body.Types),
	})
	if err != nil {
		fail(w, r, err)
		return
	}
	answer := odgv2.ProposalList{Proposals: make([]odgv2.Proposal, len(proposals))}
	for i := range proposals {
		answer.Proposals[i] = toProposal(&proposals[i])
	}
	writeJSON(w, http.StatusOK, answer)
}

// ListRescorings serves listRescorings.
func (a *API) ListRescorings(w http.ResponseWriter, r *http.Request, params odgv2.ListRescoringsParams) {
	principal, ok := a.principal(w, r)
	if !ok {
		return
	}
	page, err := paging(params.PageSize, params.PageToken)
	if err != nil {
		invalidf(w, "%v", err)
		return
	}
	rescorings, next, err := a.services.Rescorings.List(r.Context(), principal, service.RescoringFilter{
		FindingTypes:   texts[scan.FindingType](deref(params.FindingType)),
		ComponentName:  deref(params.ComponentName),
		IncludeRevoked: deref(params.IncludeRevoked),
	}, page)
	if err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, odgv2.RescoringList{Rescorings: toRescorings(rescorings), NextPageToken: next})
}

// CreateRescorings serves createRescorings. Which of the rescorings were in force
// already, and were not created, says the member existing of the answer.
func (a *API) CreateRescorings(w http.ResponseWriter, r *http.Request) {
	principal, ok := a.principal(w, r)
	if !ok {
		return
	}
	var body odgv2.CreateRescoringsRequest
	if !decode(w, r, maxBody, &body) {
		return
	}
	entries := make([]service.NewRescoring, len(body.Rescorings))
	for i := range body.Rescorings {
		entry, err := fromNewRescoring(&body.Rescorings[i])
		if err != nil {
			invalidf(w, "rescorings[%d]: %v", i, err)
			return
		}
		entries[i] = entry
	}
	created, err := a.services.Rescorings.Create(r.Context(), principal, entries)
	if err != nil {
		fail(w, r, err)
		return
	}
	batch := odgv2.RescoringBatch{Rescorings: make([]odgv2.Rescoring, len(created)), Existing: []string{}}
	for i := range created {
		batch.Rescorings[i] = toRescoring(&created[i].Rescoring)
		if created[i].Existing {
			batch.Existing = append(batch.Existing, created[i].ID)
		}
	}
	writeJSON(w, http.StatusCreated, batch)
}

// fromNewRescoring reads a rescoring to create: the members that have a form of their
// own in the contract (enumerations, the subject, the processing time).
func fromNewRescoring(in *odgv2.NewRescoring) (service.NewRescoring, error) {
	var none service.NewRescoring
	if !in.Scope.Valid() {
		return none, fmt.Errorf("scope %q is not one of global, component, artefact and single", in.Scope)
	}
	if in.Resource.Kind != "" && !in.Resource.Kind.Valid() {
		return none, fmt.Errorf("resource.kind %q is not one of resource, source and runtime", in.Resource.Kind)
	}
	if in.Justification != "" && !in.Justification.Valid() {
		return none, fmt.Errorf("justification %q is not one of the justifications of VEX "+
			"(component_not_present, vulnerable_code_not_present, vulnerable_code_not_in_execute_path, "+
			"vulnerable_code_cannot_be_controlled_by_adversary, inline_mitigations_already_exist)", in.Justification)
	}
	subject := bytes.TrimSpace(in.Subject)
	if len(subject) == 0 || subject[0] != '{' {
		return none, fmt.Errorf("subject is required: a JSON object, the reduced finding the rescoring is about")
	}
	var selector map[string]any
	if err := json.Unmarshal(subject, &selector); err != nil {
		return none, fmt.Errorf("subject: %w", err)
	}
	rescoring := service.NewRescoring{
		Tenant:      in.Tenant,
		FindingType: scan.FindingType(in.FindingType),
		Subject:     selector,
		Scope:       triage.Scope(in.Scope),
		Resource: scan.Resource{
			ComponentName:    in.Resource.ComponentName,
			ComponentVersion: in.Resource.ComponentVersion,
			Name:             in.Resource.Name,
			Version:          in.Resource.Version,
			Type:             in.Resource.Type,
			ExtraIdentity:    in.Resource.ExtraIdentity,
			Kind:             string(in.Resource.Kind),
		},
		Severity:      in.Severity,
		Comment:       in.Comment,
		Justification: triage.Justification(in.Justification),
		MatchingRules: in.MatchingRules,
	}
	if seconds := in.AllowedProcessingTimeSeconds; seconds != nil {
		if *seconds < 0 || *seconds > math.MaxInt64/int64(time.Second) {
			return none, fmt.Errorf("allowed_processing_time_seconds %d is not a number of seconds", *seconds)
		}
		allowed := time.Duration(*seconds) * time.Second
		rescoring.AllowedProcessingTime = &allowed
	}
	if in.DueDate != nil {
		rescoring.DueDate = &in.DueDate.Time
	}
	return rescoring, nil
}

// RevokeRescoring serves revokeRescoring.
func (a *API) RevokeRescoring(w http.ResponseWriter, r *http.Request, id string) {
	principal, ok := a.principal(w, r)
	if !ok {
		return
	}
	rescoring, err := a.services.Rescorings.Revoke(r.Context(), principal, id)
	if err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, odgv2.RescoringResult{Rescoring: toRescoring(rescoring)})
}
