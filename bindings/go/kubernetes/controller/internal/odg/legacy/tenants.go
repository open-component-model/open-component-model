package legacy

import (
	"context"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/service"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/triage"
)

// The wire format of odg-core has no tenant; a usage, and what is decided about its
// findings, belongs to one. This file holds how the routes bridge that:
//
//   - Every route takes the query parameter tenant. A request that names a tenant is
//     served as if the caller held its roles for that tenant alone (restricted): it
//     reads and writes the usages, rescorings and scan policies of that tenant and
//     nothing else. Naming a tenant no role of the caller covers is refused (403).
//   - A request that names none reads what every tenant of the caller has: a usage of
//     two tenants is two entries, told apart by the member tenant every answer carries.
//   - What is written without a tenant belongs to none (the empty tenant), which needs a
//     writing role that covers the empty tenant. A rescoring is the exception
//     (rescoringTenant).
//   - Findings, scan information and tasks belong to an artifact, which the usages of
//     several tenants can share. Writing them needs a writing role for every tenant
//     that has a usage of the artifact (audience), whatever tenant the request names.

// tenantParam is the query parameter that names the tenant a request is about.
const tenantParam = "tenant"

// validTenant checks a tenant a request names, with its parameter or in an entry,
// against the form the service gives the tenants of scan policies
// (service.ValidPolicyTenant). A usage or a rescoring is only ever of a tenant a policy
// could have: one of another form could never be told from, or shared with, the usages
// of a policy, and a role pattern written for tenants of the form might match it by
// accident.
func validTenant(tenant string) error {
	if !service.ValidPolicyTenant(tenant) {
		return badRequestf("%q is not the name of a tenant: it is empty, one DNS label (lower-case letters, digits and '-', "+
			"at most 63 characters), or two of them joined by '/'", tenant)
	}
	return nil
}

// The roles that permit reading and changing things.
var (
	readRoles  = []string{odgv1alpha1.AccessReader, odgv1alpha1.AccessWriter, odgv1alpha1.AccessAdmin}
	writeRoles = []string{odgv1alpha1.AccessWriter, odgv1alpha1.AccessAdmin}
)

// restricted returns the principal with the roles it holds for one tenant, for that
// tenant alone. A principal no role of which covers the tenant comes back without any
// role.
func restricted(p auth.Principal, tenant string) (auth.Principal, error) {
	only := p
	only.Bindings = nil
	pattern := regexp.QuoteMeta(tenant)
	for _, binding := range p.Bindings {
		if !binding.Matches(tenant) {
			continue
		}
		narrowed, err := auth.NewBinding(binding.Role(), pattern)
		if err != nil {
			return auth.Principal{}, err
		}
		only.Bindings = append(only.Bindings, narrowed)
	}
	return only, nil
}

// writing returns the principal with its writing roles alone: what it sees then is what
// it may change.
func writing(p auth.Principal) auth.Principal {
	p.Bindings = slices.DeleteFunc(slices.Clone(p.Bindings), func(binding auth.Binding) bool {
		return !slices.Contains(writeRoles, binding.Role())
	})
	return p
}

// tenantsOf returns the distinct tenants of usages, sorted.
func tenantsOf(resources []store.TrackedResource) []string {
	tenants := make([]string, 0, len(resources))
	for i := range resources {
		tenants = append(tenants, resources[i].Tenant)
	}
	slices.Sort(tenants)
	return slices.Compact(tenants)
}

// audience checks that the caller may write what belongs to an artifact: its findings
// and its scan state are shared by every tenant that has a usage of it, so the writing
// roles of the caller must cover all of them. The refusal names the tenants the caller
// can see, and says of the others only that there are some.
func (a *API) audience(ctx context.Context, q store.Queries, caller auth.Principal, artifactID int64, artefact string) error {
	tenants, err := q.ArtifactTenants(ctx, artifactID)
	if err != nil {
		return err
	}
	write, read := caller.Scope(writeRoles...), caller.Scope(readRoles...)
	var named []string
	hidden := false
	for _, tenant := range tenants {
		switch {
		case write.Matches(tenant):
		case read.Matches(tenant):
			named = append(named, strconv.Quote(tenant))
		default:
			hidden = true
		}
	}
	if len(named) == 0 && !hidden {
		return nil
	}
	others := "other tenants"
	if len(named) > 0 {
		others = "tenant " + strings.Join(named, ", ")
		if hidden {
			others += " and other tenants"
		}
	}
	return failf(http.StatusForbidden,
		"the content of artefact %s is also used by %s: what is written about it concerns all of them and needs a writing role for each",
		artefact, others)
}

// rescoringTenant returns the tenant of a rescoring a client creates: the tenant the
// request names; without a name no tenant when a writing role of the caller covers the
// empty tenant (the rescoring then applies to the usages of every tenant, as in
// odg-core), and else the one tenant the caller may write that has a usage the scope of
// the rescoring applies to. When there is no such tenant, or more than one, the request
// has to name it.
func (a *API) rescoringTenant(ctx context.Context, caller auth.Principal, named *string, scope triage.RescoringScope) (string, error) {
	write := caller.Scope(writeRoles...)
	if named != nil {
		return *named, nil
	}
	if write.Empty() || write.Matches("") {
		// Without a writing role the service refuses the rescoring, whatever its tenant.
		return "", nil
	}
	known, err := a.store.ListTenants(ctx)
	if err != nil {
		return "", err
	}
	var with []string
	for _, tenant := range known {
		if tenant == "" || !write.Matches(tenant) {
			continue
		}
		has, err := a.hasUsage(ctx, caller, tenant, scope)
		if err != nil {
			return "", err
		}
		if has {
			with = append(with, tenant)
		}
	}
	switch len(with) {
	case 1:
		return with[0], nil
	case 0:
		return "", badRequestf("the parameter %s is required: no role of the principal permits rescorings that belong to no tenant, "+
			"and no tenant it may write has an artefact the rescoring applies to", tenantParam)
	default:
		for i := range with {
			with[i] = strconv.Quote(with[i])
		}
		return "", badRequestf("the parameter %s is required: the rescoring applies to artefacts of the tenants %s",
			tenantParam, strings.Join(with, ", "))
	}
}

// hasUsage reports whether a tenant has a usage the scope of a rescoring applies to.
func (a *API) hasUsage(ctx context.Context, p auth.Principal, tenant string, scope triage.RescoringScope) (bool, error) {
	filter := service.ResourceFilter{
		ComponentName: scope.ComponentName, ComponentVersion: scope.ComponentVersion, Name: scope.ResourceName, Tenant: &tenant,
	}
	page := store.Page{Size: store.MaxPageSize}
	if scope.Scope == triage.ScopeGlobal {
		// It applies to every usage: one is enough.
		page.Size = 1
	}
	for {
		resources, next, err := a.services.Inventory.List(ctx, p, filter, page)
		if err != nil {
			return false, err
		}
		for i := range resources {
			if scope.Applies(resources[i].Resource.Resource) {
				return true, nil
			}
		}
		if next == "" {
			return false, nil
		}
		page.Token = next
	}
}
