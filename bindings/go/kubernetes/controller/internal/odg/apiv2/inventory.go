package apiv2

import (
	"net/http"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/service"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
)

// ListScanPolicies serves listScanPolicies.
func (a *API) ListScanPolicies(w http.ResponseWriter, r *http.Request, params odgv2.ListScanPoliciesParams) {
	principal, ok := a.principal(w, r)
	if !ok {
		return
	}
	page, err := paging(params.PageSize, params.PageToken)
	if err != nil {
		invalidf(w, "%v", err)
		return
	}
	policies, next, err := a.services.Policies.List(r.Context(), principal, service.PolicyFilter{
		Tenant:         params.Tenant,
		OriginCluster:  deref(params.OriginCluster),
		SinceRevision:  params.SinceRevision,
		IncludeDeleted: deref(params.IncludeDeleted),
	}, page)
	if err != nil {
		fail(w, r, err)
		return
	}
	answer := odgv2.ScanPolicyList{Policies: make([]odgv2.ScanPolicy, len(policies)), NextPageToken: next}
	for i := range policies {
		if answer.Policies[i], err = toPolicy(&policies[i]); err != nil {
			fail(w, r, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, answer)
}

// PutScanPolicy serves putScanPolicy.
func (a *API) PutScanPolicy(w http.ResponseWriter, r *http.Request, id odgv2.ScanPolicyID) {
	principal, ok := a.principal(w, r)
	if !ok {
		return
	}
	var body odgv2.PutScanPolicyRequest
	if !decode(w, r, maxBody, &body) {
		return
	}
	stored, err := a.services.Policies.Put(r.Context(), principal, service.PolicyInput{
		ID:     id,
		Tenant: body.Tenant,
		Origin: store.PolicyOrigin{
			Cluster: body.Origin.Cluster, ClusterUID: body.Origin.ClusterUID,
			Namespace: body.Origin.Namespace, Name: body.Origin.Name,
		},
		Spec: body.Spec,
	})
	if err != nil {
		fail(w, r, err)
		return
	}
	a.writePolicy(w, r, stored)
}

// GetScanPolicy serves getScanPolicy.
func (a *API) GetScanPolicy(w http.ResponseWriter, r *http.Request, id odgv2.ScanPolicyID) {
	principal, ok := a.principal(w, r)
	if !ok {
		return
	}
	policy, err := a.services.Policies.Get(r.Context(), principal, id)
	if err != nil {
		fail(w, r, err)
		return
	}
	a.writePolicy(w, r, policy)
}

func (a *API) writePolicy(w http.ResponseWriter, r *http.Request, policy *store.Policy) {
	answer, err := toPolicy(policy)
	if err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, answer)
}

// DeleteScanPolicy serves deleteScanPolicy.
func (a *API) DeleteScanPolicy(w http.ResponseWriter, r *http.Request, id odgv2.ScanPolicyID) {
	principal, ok := a.principal(w, r)
	if !ok {
		return
	}
	if err := a.services.Policies.Delete(r.Context(), principal, id); err != nil {
		fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ListResources serves listResources.
func (a *API) ListResources(w http.ResponseWriter, r *http.Request, params odgv2.ListResourcesParams) {
	principal, ok := a.principal(w, r)
	if !ok {
		return
	}
	page, err := paging(params.PageSize, params.PageToken)
	if err != nil {
		invalidf(w, "%v", err)
		return
	}
	resources, next, err := a.services.Inventory.List(r.Context(), principal, service.ResourceFilter{
		PolicyID:         deref(params.PolicyID),
		ComponentName:    deref(params.ComponentName),
		ComponentVersion: deref(params.ComponentVersion),
		Name:             deref(params.Name),
		Digest:           deref(params.Digest),
		Tenant:           params.Tenant,
	}, page)
	if err != nil {
		fail(w, r, err)
		return
	}
	answer := odgv2.ResourceList{Resources: make([]odgv2.TrackedResource, len(resources)), NextPageToken: next}
	for i := range resources {
		answer.Resources[i] = toTracked(&resources[i])
	}
	writeJSON(w, http.StatusOK, answer)
}

// GetArtifactSbom serves getArtifactSbom. The stored document is written as it is.
func (a *API) GetArtifactSbom(w http.ResponseWriter, r *http.Request, digest string, params odgv2.GetArtifactSbomParams) {
	principal, ok := a.principal(w, r)
	if !ok {
		return
	}
	sbom, err := a.services.Inventory.SBOM(r.Context(), principal, digest, deref(params.Source), params.Platform)
	if err != nil {
		fail(w, r, err)
		return
	}
	writeBody(w, http.StatusOK, sbom.Document)
}

// ListResourceReports serves listResourceReports.
func (a *API) ListResourceReports(w http.ResponseWriter, r *http.Request, params odgv2.ListResourceReportsParams) {
	principal, ok := a.principal(w, r)
	if !ok {
		return
	}
	page, err := paging(params.PageSize, params.PageToken)
	if err != nil {
		invalidf(w, "%v", err)
		return
	}
	reports, next, err := a.services.ResourceReports.List(r.Context(), principal, service.ReportFilter{
		PolicyID:        deref(params.PolicyID),
		Tenant:          params.Tenant,
		OriginCluster:   deref(params.OriginCluster),
		OriginNamespace: deref(params.OriginNamespace),
		OriginName:      deref(params.OriginName),
	}, page)
	if err != nil {
		fail(w, r, err)
		return
	}
	answer := odgv2.ResourceReportList{Reports: make([]odgv2.ResourceReport, len(reports)), NextPageToken: next}
	for i := range reports {
		answer.Reports[i] = toReport(&reports[i])
	}
	writeJSON(w, http.StatusOK, answer)
}

// GetResourceReport serves getResourceReport.
func (a *API) GetResourceReport(w http.ResponseWriter, r *http.Request, policyID string, resourceID int64) {
	principal, ok := a.principal(w, r)
	if !ok {
		return
	}
	report, err := a.services.ResourceReports.Get(r.Context(), principal, policyID, resourceID)
	if err != nil {
		fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, odgv2.ResourceReportResult{Report: toReport(report)})
}
