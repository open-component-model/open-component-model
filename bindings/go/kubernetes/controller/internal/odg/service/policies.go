package service

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"time"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scheduler/plan"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/telemetry"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

// Policies are the scan policies: what to scan.
type Policies struct{ *core }

// PolicyFilter selects scan policies. An empty field does not restrict.
type PolicyFilter struct {
	// Tenant narrows the list to the policies of exactly this tenant.
	Tenant *string
	// OriginCluster selects the policies mirrored from custom resources of a cluster.
	OriginCluster string
	// SinceRevision selects the policies whose summary revision is greater.
	SinceRevision *int64
	// IncludeDeleted also lists deleted policies.
	IncludeDeleted bool
}

// PolicyInput is a scan policy to put.
type PolicyInput struct {
	ID     string
	Tenant string
	Origin store.PolicyOrigin
	Spec   odgv2.ScanPolicySpec
}

// ValidPolicyID reports whether id has the form of the id of a scan policy
// ([odgv2.ValidPolicyID]). A policy that is put has an id of one of the narrower forms
// of ValidatePolicyIdentity.
func ValidPolicyID(id string) bool {
	return odgv2.ValidPolicyID(id)
}

// ValidPolicyTenant reports whether tenant has the form of the tenant of a scan policy
// ([odgv2.ValidTenant]): empty, one DNS label, or two DNS labels joined by '/'.
func ValidPolicyTenant(tenant string) bool {
	return odgv2.ValidTenant(tenant)
}

// ValidatePolicyIdentity checks that the id, the tenant and the origin of a scan policy
// belong together. The rule is the one of the contract and lives beside it
// ([odgv2.ValidatePolicyIdentity]); what breaks it is an invalid argument.
func ValidatePolicyIdentity(id, tenant string, origin store.PolicyOrigin) error {
	err := odgv2.ValidatePolicyIdentity(id, tenant, odgv2.Origin{
		Cluster:    origin.Cluster,
		ClusterUID: origin.ClusterUID,
		Namespace:  origin.Namespace,
		Name:       origin.Name,
	})
	if err != nil {
		return invalidf("%s", err.Error())
	}
	return nil
}

// List returns one page of the scan policies the principal sees, ordered by summary
// revision and id.
func (s Policies) List(ctx context.Context, p auth.Principal, f PolicyFilter, page store.Page) ([]store.Policy, string, error) {
	scope, visible, err := s.reading(ctx, p, readers)
	if err != nil {
		return nil, "", err
	}
	if f.SinceRevision != nil && *f.SinceRevision < 0 {
		return nil, "", invalidf("since_revision must not be negative")
	}
	policies, next, err := s.store.ListPolicies(ctx, store.PolicyFilter{
		Visible:        narrowed(scope, visible, f.Tenant),
		OriginCluster:  f.OriginCluster,
		SinceRevision:  f.SinceRevision,
		IncludeDeleted: f.IncludeDeleted,
	}, page)
	return policies, next, badToken(err)
}

// Get returns a scan policy the principal sees, also a deleted one.
func (s Policies) Get(ctx context.Context, p auth.Principal, id string) (*store.Policy, error) {
	scope, err := scopeOf(p, readers)
	if err != nil {
		return nil, err
	}
	if !ValidPolicyID(id) {
		return nil, invalidf("%q is not the id of a scan policy", id)
	}
	policy, err := s.policyVisible(ctx, id, scope)
	if err != nil {
		return nil, err
	}
	if policy == nil {
		return nil, notFoundf("scan policy %q does not exist", id)
	}
	return policy, nil
}

// Put creates a scan policy or replaces the spec and origin of an existing one, and
// returns it as it is stored. Putting what is stored changes nothing. The spec is stored
// in its normal form: the one the type of the contract gives it, with the repository
// specification spelled with the canonical name of its type.
//
// The id, the tenant and the origin must belong together (ValidatePolicyIdentity). The
// tenant must be one a writing role of the principal covers (ErrPermissionDenied), and
// one that may read the repository: a repository outside the registry allow-list the
// service configuration gives the tenant is ErrRepositoryNotAllowed, whoever asks. A
// policy that is stored with a cluster uid is not taken over by a put that names another
// one (ErrConflict, decided by the store on the row as it is when it writes, so that
// two first puts cannot both pass); a put that names none keeps the stored one.
func (s Policies) Put(ctx context.Context, p auth.Principal, in PolicyInput) (*store.Policy, error) {
	scope, err := scopeOf(p, writers)
	if err != nil {
		return nil, err
	}
	if err := ValidatePolicyIdentity(in.ID, in.Tenant, in.Origin); err != nil {
		return nil, err
	}
	spec, read, err := s.normalise(in.Spec)
	if err != nil {
		return nil, err
	}
	if !scope.Matches(in.Tenant) {
		return nil, deniedf("no role of the principal permits changing scan policies of tenant %q", in.Tenant)
	}
	if err := s.permitted(in.Tenant, read); err != nil {
		return nil, err
	}
	traceparent := telemetry.Traceparent(ctx)

	var stored *store.Policy
	err = s.store.InTx(ctx, func(tx *store.Tx) error {
		// The store decides both conflicts on the row as it is when it writes, so that
		// two puts that arrive together cannot both pass.
		policy, changed, err := tx.PutPolicy(ctx, store.PolicyInput{
			ID: in.ID, Tenant: in.Tenant, Origin: in.Origin, Spec: spec, Traceparent: traceparent,
		})
		switch {
		case errors.Is(err, store.ErrTenantConflict):
			return conflictf("scan policy %q exists and cannot be put with this tenant; the tenant of a policy never changes", in.ID)
		case errors.Is(err, store.ErrClusterConflict):
			return conflictf("scan policy %q is mirrored from a cluster with another uid: two clusters are configured "+
				"with the cluster id %q", in.ID, in.Origin.Cluster)
		}
		if err != nil {
			return err
		}
		stored = policy
		if !changed {
			return nil
		}
		// The history shows what the policy said, not only that it changed.
		data, err := eventData(map[string]any{"generation": policy.Generation, "spec": policy.Spec, "origin": policy.Origin})
		if err != nil {
			return err
		}
		return tx.AppendEvent(ctx, store.Event{
			Kind: store.EventScanPolicyPut, Actor: p.Actor(), Tenant: policy.Tenant, PolicyID: policy.ID, Data: data,
		})
	})
	if err != nil {
		return nil, err
	}
	return stored, nil
}

// Delete marks a scan policy deleted: it is no longer scheduled and selects nothing, and
// everything that was found for it stays. Deleting a deleted policy does nothing.
func (s Policies) Delete(ctx context.Context, p auth.Principal, id string) error {
	write, err := scopeOf(p, writers)
	if err != nil {
		return err
	}
	if !ValidPolicyID(id) {
		return invalidf("%q is not the id of a scan policy", id)
	}
	policy, err := s.policyVisible(ctx, id, p.Scope(readers...))
	if err != nil {
		return err
	}
	if policy == nil {
		return notFoundf("scan policy %q does not exist", id)
	}
	if !write.Matches(policy.Tenant) {
		return deniedf("no role of the principal permits changing scan policies of tenant %q", policy.Tenant)
	}
	if policy.DeletedAt != nil {
		return nil
	}
	return s.store.InTx(ctx, func(tx *store.Tx) error {
		ended, err := tx.DeletePolicy(ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			// Somebody else deleted it meanwhile.
			return nil
		}
		if err != nil {
			return err
		}
		data, err := eventData(map[string]any{"resources": len(ended)})
		if err != nil {
			return err
		}
		return tx.AppendEvent(ctx, store.Event{
			Kind: store.EventScanPolicyDeleted, Actor: p.Actor(), Tenant: policy.Tenant, PolicyID: policy.ID, Data: data,
		})
	})
}

// normalise checks the spec of a scan policy and returns it in the one form it is stored
// in, so that the same policy put twice is the same document, together with what its
// repository specification says. What can be checked without contacting the repository
// is checked here, so that a mistake is the error of the put and not, later, the last
// error of the policy: the form of the spec, the type and form of the repository, the
// version constraint and the names of the scanners.
func (s Policies) normalise(spec odgv2.ScanPolicySpec) (jsontext.Value, repository, error) {
	if err := checkSpecForm(&spec); err != nil {
		return nil, repository{}, err
	}
	read, err := readRepository(spec.Repository)
	if err != nil {
		return nil, repository{}, invalidf("spec.repository: %v", err)
	}
	spec.Repository = read.specification
	if err := s.versioning.ValidateConstraint(spec.Versions.Constraint); err != nil {
		return nil, repository{}, invalidf("spec.versions.constraint %q is no version constraint: %v", spec.Versions.Constraint, err)
	}
	for _, name := range spec.Scanners {
		if _, ok := s.scanners.Get(name); !ok {
			return nil, repository{}, invalidf("spec.scanners: scanner %q is not configured", name)
		}
	}
	normal, err := decodable(&spec)
	if err != nil {
		return nil, repository{}, err
	}
	return normal, read, nil
}

// decodable returns the spec as it is stored, after checking that the service can work
// with it: it is read the way the scheduler and the dispatcher read a stored spec
// (plan.Decode), which is where the component, the selectors, the mode and the defaults
// of absent members are known. Nothing of that is checked a second time here.
func decodable(spec *odgv2.ScanPolicySpec) (jsontext.Value, error) {
	normal, err := json.Marshal(spec, ocmruntime.JSONOptions)
	if err != nil {
		return nil, fmt.Errorf("spec of a scan policy: %w", err)
	}
	if _, err := plan.Decode(normal); err != nil {
		return nil, invalidf("spec: %v", err)
	}
	return normal, nil
}

// checkSpecForm checks what the contract says about the form of a spec and reading a
// stored spec does not: that the repository specification is a JSON object, that no
// entry of a list is empty, that an identity has attributes, and that a duration is
// written as the contract writes durations.
func checkSpecForm(spec *odgv2.ScanPolicySpec) error {
	repository := bytes.TrimSpace(spec.Repository)
	if len(repository) == 0 || repository[0] != '{' || !spec.Repository.IsValid() {
		return invalidf("spec.repository is required: the specification of an OCM repository, a JSON object")
	}
	for _, list := range []struct {
		name    string
		entries []string
	}{
		{"spec.versions.exact", spec.Versions.Exact},
		{"spec.resources.types", spec.Resources.Types},
		{"spec.resources.names", spec.Resources.Names},
		{"spec.scanners", spec.Scanners},
	} {
		if slices.Contains(list.entries, "") {
			return invalidf("%s: an entry is empty", list.name)
		}
	}
	for i, identity := range spec.Resources.Identities {
		if len(identity) == 0 {
			return invalidf("spec.resources.identities[%d] has no attribute: it would match every resource", i)
		}
		for attribute := range identity {
			if attribute == "" {
				return invalidf("spec.resources.identities[%d]: the name of an attribute is empty", i)
			}
		}
	}
	for _, duration := range []struct{ name, value string }{
		{"spec.interval", spec.Interval}, {"spec.rescan_interval", spec.RescanInterval},
	} {
		if duration.value == "" {
			continue
		}
		if _, err := ParseDuration(duration.value); err != nil {
			return invalidf("%s: %v", duration.name, err)
		}
	}
	return nil
}

// ValidateSpec checks what the spec of a scan policy says by itself: the component, the
// form of the repository specification, the selectors, the mode and the durations.
// Whether the repository is of a type the service can read, whether the version
// constraint parses and whether the scanners are configured is not checked here.
func ValidateSpec(spec *odgv2.ScanPolicySpec) error {
	if err := checkSpecForm(spec); err != nil {
		return err
	}
	_, err := decodable(spec)
	return err
}

// ParseDuration reads a duration of the contract: exactly the strings the Duration
// pattern of the contract matches and whose value time.ParseDuration can hold. That is
// narrower than what time.ParseDuration reads: a sign, a zero without unit and a number
// without a digit on either side of its point are refused.
func ParseDuration(value string) (time.Duration, error) {
	return plan.ParseDuration(value)
}
