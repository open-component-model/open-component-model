package apiv2

import (
	"net/http"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/service"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
)

// ListTriagePolicies serves listTriagePolicies.
func (a *API) ListTriagePolicies(w http.ResponseWriter, r *http.Request) {
	principal, ok := a.principal(w, r)
	if !ok {
		return
	}
	policies, err := a.services.TriagePolicies.List(r.Context(), principal)
	if err != nil {
		fail(w, r, err)
		return
	}
	answer := odgv2.TriagePolicyList{Policies: make([]odgv2.TriagePolicy, len(policies))}
	for i, policy := range policies {
		answer.Policies[i] = odgv2.TriagePolicy{
			Hash: policy.Hash, CreatedAt: policy.CreatedAt, ActivatedAt: policy.ActivatedAt, Active: policy.Active,
		}
	}
	writeJSON(w, http.StatusOK, answer)
}

// ActivateTriagePolicy serves activateTriagePolicy. It creates the operation and answers
// with it; the operation is run by the scheduler of the service.
func (a *API) ActivateTriagePolicy(w http.ResponseWriter, r *http.Request, hash string) {
	principal, ok := a.principal(w, r)
	if !ok {
		return
	}
	operation, err := a.services.TriagePolicies.Activate(r.Context(), principal, hash)
	if err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusAccepted, odgv2.OperationResult{Operation: toOperation(operation)})
}

// ListEvents serves listEvents.
func (a *API) ListEvents(w http.ResponseWriter, r *http.Request, params odgv2.ListEventsParams) {
	principal, ok := a.principal(w, r)
	if !ok {
		return
	}
	page, err := paging(params.PageSize, params.PageToken)
	if err != nil {
		invalidf(w, "%v", err)
		return
	}
	events, next, err := a.services.Events.List(r.Context(), principal, service.EventFilter{
		Kinds:            deref(params.Kind),
		PolicyID:         deref(params.PolicyID),
		ResourceIDs:      deref(params.ResourceID),
		ComponentName:    deref(params.ComponentName),
		ComponentVersion: deref(params.ComponentVersion),
		Name:             deref(params.Name),
		FindingID:        deref(params.FindingID),
		From:             deref(params.From),
		To:               deref(params.To),
	}, page)
	if err != nil {
		fail(w, r, err)
		return
	}
	answer := odgv2.EventList{Events: make([]odgv2.Event, len(events)), NextPageToken: next}
	for i := range events {
		answer.Events[i] = toEvent(&events[i])
	}
	writeJSON(w, http.StatusOK, answer)
}

// ListOperations serves listOperations.
func (a *API) ListOperations(w http.ResponseWriter, r *http.Request, params odgv2.ListOperationsParams) {
	principal, ok := a.principal(w, r)
	if !ok {
		return
	}
	page, err := paging(params.PageSize, params.PageToken)
	if err != nil {
		invalidf(w, "%v", err)
		return
	}
	var filter service.OperationFilter
	for _, kind := range deref(params.Kind) {
		if !kind.Valid() {
			invalidf(w, "kind %q is not one of triage_policy_activation, legacy_import and rematch_wave", kind)
			return
		}
		filter.Kinds = append(filter.Kinds, store.OperationKind(kind))
	}
	for _, state := range deref(params.State) {
		if !state.Valid() {
			invalidf(w, "state %q is not one of pending, running, succeeded, failed and superseded", state)
			return
		}
		filter.States = append(filter.States, store.OperationState(state))
	}
	operations, next, err := a.services.Operations.List(r.Context(), principal, filter, page)
	if err != nil {
		fail(w, r, err)
		return
	}
	answer := odgv2.OperationList{Operations: make([]odgv2.Operation, len(operations)), NextPageToken: next}
	for i := range operations {
		answer.Operations[i] = toOperation(&operations[i])
	}
	writeJSON(w, http.StatusOK, answer)
}

// GetOperation serves getOperation.
func (a *API) GetOperation(w http.ResponseWriter, r *http.Request, id int64) {
	principal, ok := a.principal(w, r)
	if !ok {
		return
	}
	operation, err := a.services.Operations.Get(r.Context(), principal, id)
	if err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, odgv2.OperationResult{Operation: toOperation(operation)})
}
