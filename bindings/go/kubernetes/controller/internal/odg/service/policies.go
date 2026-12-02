package service

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/telemetry"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

// policyID is the form of the id of a scan policy.
var policyID = regexp.MustCompile(`^[a-z0-9]([a-z0-9._-]{0,251}[a-z0-9])?$`)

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

// ValidPolicyID reports whether id has the form of the id of a scan policy.
func ValidPolicyID(id string) bool {
	return policyID.MatchString(id)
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
	if f.Tenant != nil {
		visible = store.OnlyTenants()
		if scope.Matches(*f.Tenant) {
			visible = store.OnlyTenants(*f.Tenant)
		}
	}
	policies, next, err := s.store.ListPolicies(ctx, store.PolicyFilter{
		Visible:        visible,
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
// in its normal form: the one the type of the contract gives it.
func (s Policies) Put(ctx context.Context, p auth.Principal, in PolicyInput) (*store.Policy, error) {
	scope, err := scopeOf(p, writers)
	if err != nil {
		return nil, err
	}
	if !ValidPolicyID(in.ID) {
		return nil, invalidf("%q is not the id of a scan policy: lower-case letters, digits, '.', '_' and '-', "+
			"starting and ending with a letter or digit, at most 253 characters", in.ID)
	}
	spec, err := s.normalise(in.Spec)
	if err != nil {
		return nil, err
	}
	if !scope.Matches(in.Tenant) {
		return nil, deniedf("no role of the principal permits changing scan policies of tenant %q", in.Tenant)
	}
	traceparent := telemetry.Traceparent(ctx)

	var stored *store.Policy
	err = s.store.InTx(ctx, func(tx *store.Tx) error {
		policy, changed, err := tx.PutPolicy(ctx, store.PolicyInput{
			ID: in.ID, Tenant: in.Tenant, Origin: in.Origin, Spec: spec, Traceparent: traceparent,
		})
		if errors.Is(err, store.ErrTenantConflict) {
			return conflictf("scan policy %q belongs to another tenant; the tenant of a policy never changes", in.ID)
		}
		if err != nil {
			return err
		}
		stored = policy
		if !changed {
			return nil
		}
		data, err := eventData(map[string]any{"generation": policy.Generation})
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
// in, so that the same policy put twice is the same document.
func (s Policies) normalise(spec odgv2.ScanPolicySpec) (jsontext.Value, error) {
	if err := ValidateSpec(&spec); err != nil {
		return nil, err
	}
	if s.validateRepository != nil {
		if err := s.validateRepository(spec.Repository); err != nil {
			return nil, invalidf("spec.repository: %v", err)
		}
	}
	normal, err := json.Marshal(spec, ocmruntime.JSONOptions)
	if err != nil {
		return nil, fmt.Errorf("spec of a scan policy: %w", err)
	}
	return normal, nil
}

// ValidateSpec checks what the spec of a scan policy says by itself: the component, the
// form of the repository specification, the selectors, the mode and the durations.
// Whether the repository is of a type the service can read is not checked here.
func ValidateSpec(spec *odgv2.ScanPolicySpec) error {
	if spec.Component == "" {
		return invalidf("spec.component is required")
	}
	repository := bytes.TrimSpace(spec.Repository)
	if len(repository) == 0 || repository[0] != '{' || !spec.Repository.IsValid() {
		return invalidf("spec.repository is required: the specification of an OCM repository, a JSON object")
	}
	for _, version := range spec.Versions.Exact {
		if version == "" {
			return invalidf("spec.versions.exact: a version is empty")
		}
	}
	if latest := spec.Versions.Latest; latest != nil && *latest < 1 {
		return invalidf("spec.versions.latest must be at least 1")
	}
	for _, list := range []struct {
		name    string
		entries []string
	}{
		{"spec.resources.types", spec.Resources.Types},
		{"spec.resources.names", spec.Resources.Names},
		{"spec.scanners", spec.Scanners},
	} {
		if slices.Contains(list.entries, "") {
			return invalidf("%s: an entry is empty", list.name)
		}
	}
	if spec.Mode != "" && !spec.Mode.Valid() {
		return invalidf("spec.mode %q is not one of binary, sbom and sbom_with_binary_fallback", spec.Mode)
	}
	for _, duration := range []struct{ name, value string }{
		{"spec.interval", spec.Interval}, {"spec.resolve_interval", spec.ResolveInterval},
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

// ParseDuration reads a duration of the contract: what time.ParseDuration reads, and
// never negative.
func ParseDuration(value string) (time.Duration, error) {
	duration, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("%q is not a duration such as 90m or 24h", value)
	}
	if duration < 0 {
		return 0, fmt.Errorf("the duration %q is negative", value)
	}
	return duration, nil
}
