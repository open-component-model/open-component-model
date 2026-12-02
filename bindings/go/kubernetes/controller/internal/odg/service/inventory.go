package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
)

// Inventory is what the service tracks: resources and the artifacts they are.
type Inventory struct{ *core }

// ResourceFilter selects tracked resources. An empty field does not restrict.
type ResourceFilter struct {
	// PolicyID selects the resources a scan policy selects at present.
	PolicyID         string
	ComponentName    string
	ComponentVersion string
	Name             string
	// Digest selects the resources that are one artifact.
	Digest string
	// Tenant narrows the list to the resources of exactly this tenant; the empty tenant
	// selects uploads and imports that named none.
	Tenant *string
}

// Selector names resources by their coordinates. A resource matches when it equals the
// selector in every member the selector gives (component name and version, name,
// version, type, kind, digest); name and type are required. The extra identity is
// compared as a whole: a selector without one matches only resources that have none.
type Selector struct {
	// Resource holds the coordinates.
	Resource scan.Resource
	// Tenant narrows the selector to the resources of exactly this tenant, the empty
	// string being the empty tenant. Nil matches the resources of every tenant the
	// principal sees.
	Tenant *string
}

// selectors returns selectors without tenant followed by selectors that may name one,
// as the requests carry them in two fields.
func selectors(resources []scan.Resource, more []Selector) []Selector {
	all := make([]Selector, 0, len(resources)+len(more))
	for _, resource := range resources {
		all = append(all, Selector{Resource: resource})
	}
	return append(all, more...)
}

// List returns one page of the resources the principal sees, ordered by id.
func (s Inventory) List(ctx context.Context, p auth.Principal, f ResourceFilter, page store.Page) ([]store.TrackedResource, string, error) {
	scope, visible, err := s.reading(ctx, p, readers)
	if err != nil {
		return nil, "", err
	}
	visible = narrowed(scope, visible, f.Tenant)
	if f.PolicyID != "" {
		// A policy the principal does not see selects nothing.
		policy, err := s.policyVisible(ctx, f.PolicyID, scope)
		if err != nil {
			return nil, "", err
		}
		if policy == nil {
			visible = store.OnlyTenants()
		}
	}
	resources, next, err := s.store.ListResources(ctx, store.ResourceFilter{
		Visible:          visible,
		PolicyID:         f.PolicyID,
		ComponentName:    f.ComponentName,
		ComponentVersion: f.ComponentVersion,
		Name:             f.Name,
		Digest:           f.Digest,
	}, page)
	return resources, next, badToken(err)
}

// Select returns the resources the principal sees that a selector without tenant
// matches (see Selector), ordered by id.
func (s Inventory) Select(ctx context.Context, p auth.Principal, selector scan.Resource) ([]store.TrackedResource, error) {
	return s.Find(ctx, p, Selector{Resource: selector})
}

// Find returns the resources the principal sees that a selector matches, ordered by id.
// A selector that matches more than MaxSelectedResources resources is refused.
func (s Inventory) Find(ctx context.Context, p auth.Principal, selector Selector) ([]store.TrackedResource, error) {
	_, visible, err := s.reading(ctx, p, readers)
	if err != nil {
		return nil, err
	}
	matched, more, err := s.match(ctx, visible, selector, MaxSelectedResources)
	if err != nil {
		return nil, err
	}
	if more {
		return nil, invalidf("resource %s matches more than %d resources; name more of it", describe(selector), MaxSelectedResources)
	}
	return matched, nil
}

// selectorFilter returns the filter of a selector.
func selectorFilter(selector Selector) (store.ResourceFilter, error) {
	resource := selector.Resource
	if resource.Name == "" || resource.Type == "" {
		return store.ResourceFilter{}, invalidf("a resource needs a name and a type")
	}
	if resource.Kind != "" && !scan.ValidKind(resource.Kind) {
		return store.ResourceFilter{}, invalidf("resource %q: kind %q is not one of resource, source and runtime", resource.Name, resource.Kind)
	}
	// The extra identity is compared as a whole: none selects resources without one.
	key := scan.NormaliseExtraIdentity(resource.ExtraIdentity, false)
	return store.ResourceFilter{
		Tenant:           selector.Tenant,
		ComponentName:    resource.ComponentName,
		ComponentVersion: resource.ComponentVersion,
		Kind:             resource.Kind,
		Name:             resource.Name,
		Type:             resource.Type,
		Version:          resource.Version,
		ExtraIdentityKey: &key,
		Digest:           resource.Digest,
	}, nil
}

// checkSelectors checks the form and the number of the selectors of a request.
func checkSelectors(all []Selector) error {
	if len(all) > MaxSelectors {
		return invalidf("resources: %d resources are named, at most %d are allowed", len(all), MaxSelectors)
	}
	for _, selector := range all {
		if _, err := selectorFilter(selector); err != nil {
			return err
		}
	}
	return nil
}

// checkIDs checks the number of the resource ids of a request.
func checkIDs(ids []int64) error {
	if len(ids) > MaxResourceIDs {
		return invalidf("resource_ids: %d ids are given, at most %d are allowed", len(ids), MaxResourceIDs)
	}
	return nil
}

// match returns up to limit of the visible resources a selector matches, ordered by id,
// and whether there are more. A caller that needs one resource asks for few: nothing
// beyond the limit is read.
func (c *core) match(ctx context.Context, visible store.Tenants, selector Selector, limit int) ([]store.TrackedResource, bool, error) {
	filter, err := selectorFilter(selector)
	if err != nil {
		return nil, false, err
	}
	filter.Visible = visible
	return c.list(ctx, filter, limit)
}

// list returns up to limit of the resources a filter selects, ordered by id, and
// whether there are more.
func (c *core) list(ctx context.Context, filter store.ResourceFilter, limit int) ([]store.TrackedResource, bool, error) {
	var matched []store.TrackedResource
	page := store.Page{}
	for {
		page.Size = min(limit-len(matched)+1, store.MaxPageSize)
		resources, next, err := c.store.ListResources(ctx, filter, page)
		if err != nil {
			return nil, false, err
		}
		matched = append(matched, resources...)
		if len(matched) > limit {
			return matched[:limit], true, nil
		}
		if next == "" {
			return matched, false, nil
		}
		page.Token = next
	}
}

// byIDs returns the visible resources with the given ids, ordered by id.
func (c *core) byIDs(ctx context.Context, visible store.Tenants, ids []int64) ([]store.TrackedResource, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	ids = slices.Clone(ids)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	resources, _, err := c.list(ctx, store.ResourceFilter{Visible: visible, IDs: ids}, len(ids))
	return resources, err
}

// ambiguityShown is how many matches of a selector that should name one resource are
// read to say what makes it ambiguous.
const ambiguityShown = 20

// ambiguous is the error of a selector that must name one resource and matches several.
// When the matches are the same resource in several tenants it names the tenants.
func ambiguous(selector Selector, matched []store.TrackedResource, more bool) error {
	same := !more
	tenants := make([]string, 0, len(matched))
	for i := range matched {
		same = same && coordinates(matched[i].Resource.Resource) == coordinates(matched[0].Resource.Resource)
		tenants = append(tenants, strconv.Quote(matched[i].Tenant))
	}
	if same {
		slices.Sort(tenants)
		return invalidf("resource %s exists in the tenants %s; say which is meant with tenant, or name the resource by its id (resource_ids)",
			describe(selector), strings.Join(tenants, ", "))
	}
	count := strconv.Itoa(len(matched))
	if more {
		count = "more than " + count
	}
	return invalidf("resource %s matches %s resources; name the component version, the version, the kind or the tenant, "+
		"or name the resource by its id (resource_ids)", describe(selector), count)
}

// coordinates is what identifies a resource within a tenant, as one string.
func coordinates(r scan.Resource) string {
	kind := r.Kind
	if kind == "" {
		kind = scan.KindResource
	}
	return strings.Join([]string{
		r.ComponentName, r.ComponentVersion, kind, r.Name, r.Type, r.Version, scan.NormaliseExtraIdentity(r.ExtraIdentity, false),
	}, "\x00")
}

// describe names a selector in an error.
func describe(selector Selector) string {
	resource := selector.Resource
	var name strings.Builder
	if resource.ComponentName != "" {
		name.WriteString(resource.ComponentName)
		if resource.ComponentVersion != "" {
			name.WriteString(":" + resource.ComponentVersion)
		}
		name.WriteString(" ")
	}
	name.WriteString(resource.Name)
	if resource.Version != "" {
		name.WriteString(":" + resource.Version)
	}
	if len(resource.ExtraIdentity) > 0 {
		fmt.Fprintf(&name, " (%s)", scan.NormaliseExtraIdentity(resource.ExtraIdentity, false))
	}
	return name.String()
}

// SBOM returns one stored SBOM of an artifact the principal sees. source is the scanner
// that took the inventory, or store.SourceOCM; without one it is the first of the
// configured scanners, in the order of the configuration, that has an SBOM of the
// artifact, then store.SourceOCM. platform selects one of the platforms the source has
// SBOMs for; nil is right when it has one.
func (s Inventory) SBOM(ctx context.Context, p auth.Principal, digest, source string, platform *string) (*store.StoredSBOM, error) {
	_, visible, err := s.reading(ctx, p, readers)
	if err != nil {
		return nil, err
	}
	artifact, err := s.store.GetArtifact(ctx, digest)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	seen := false
	if err == nil {
		if seen, err = s.artifactVisible(ctx, digest, visible); err != nil {
			return nil, err
		}
	}
	if !seen {
		return nil, notFoundf("no artifact with digest %q is known", digest)
	}

	sources := []string{source}
	if source == "" {
		sources = append(s.scanners.Names(), store.SourceOCM)
	}
	parts, err := s.store.SBOMParts(ctx, artifact.ID, sources...)
	if err != nil {
		return nil, err
	}
	if len(parts) == 0 {
		if source == "" {
			return nil, notFoundf("no SBOM is stored for artifact %q", digest)
		}
		return nil, notFoundf("source %q has no SBOM for artifact %q", source, digest)
	}
	if platform != nil {
		for i := range parts {
			if parts[i].Platform == *platform {
				return &parts[i], nil
			}
		}
		return nil, notFoundf("source %q has no SBOM of platform %q for artifact %q", parts[0].Source, *platform, digest)
	}
	if len(parts) > 1 {
		platforms := make([]string, 0, len(parts))
		for _, part := range parts {
			platforms = append(platforms, part.Platform)
		}
		slices.Sort(platforms)
		return nil, invalidf("source %q has SBOMs of several platforms for artifact %q: name one with platform (%s)",
			parts[0].Source, digest, strings.Join(platforms, ", "))
	}
	return &parts[0], nil
}
