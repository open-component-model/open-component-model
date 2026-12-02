package service

import (
	"context"
	"errors"
	"slices"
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
	// Tenant narrows the list to what is visible with exactly this tenant; the empty
	// tenant selects uploads and imports.
	Tenant *string
}

// List returns one page of the resources the principal sees, ordered by id.
func (s Inventory) List(ctx context.Context, p auth.Principal, f ResourceFilter, page store.Page) ([]store.TrackedResource, string, error) {
	scope, visible, err := s.reading(ctx, p, readers)
	if err != nil {
		return nil, "", err
	}
	if f.Tenant != nil {
		visible = store.OnlyTenants()
		if scope.Matches(*f.Tenant) {
			visible = store.OnlyTenants(*f.Tenant)
		}
	}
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

// Select returns the resources the principal sees that a selector matches, ordered by
// id. A selector is a resource used as a filter: a resource matches when it equals the
// selector in every member the selector gives (component name and version, name,
// version, type, extra identity, kind, digest); name and type are required.
func (s Inventory) Select(ctx context.Context, p auth.Principal, selector scan.Resource) ([]store.TrackedResource, error) {
	_, visible, err := s.reading(ctx, p, readers)
	if err != nil {
		return nil, err
	}
	return s.match(ctx, visible, selector)
}

// selectorFilter returns the filter of a selector.
func selectorFilter(selector scan.Resource) (store.ResourceFilter, error) {
	if selector.Name == "" || selector.Type == "" {
		return store.ResourceFilter{}, invalidf("a resource needs a name and a type")
	}
	if selector.Kind != "" && !scan.ValidKind(selector.Kind) {
		return store.ResourceFilter{}, invalidf("resource %q: kind %q is not one of resource, source and runtime", selector.Name, selector.Kind)
	}
	filter := store.ResourceFilter{
		ComponentName:    selector.ComponentName,
		ComponentVersion: selector.ComponentVersion,
		Kind:             selector.Kind,
		Name:             selector.Name,
		Type:             selector.Type,
		Version:          selector.Version,
		Digest:           selector.Digest,
	}
	if len(selector.ExtraIdentity) > 0 {
		key := scan.NormaliseExtraIdentity(selector.ExtraIdentity, false)
		filter.ExtraIdentityKey = &key
	}
	return filter, nil
}

// match returns every visible resource a selector matches.
func (c *core) match(ctx context.Context, visible store.Tenants, selector scan.Resource) ([]store.TrackedResource, error) {
	filter, err := selectorFilter(selector)
	if err != nil {
		return nil, err
	}
	filter.Visible = visible
	var matched []store.TrackedResource
	page := store.Page{Size: store.MaxPageSize}
	for {
		resources, next, err := c.store.ListResources(ctx, filter, page)
		if err != nil {
			return nil, err
		}
		matched = append(matched, resources...)
		if next == "" {
			return matched, nil
		}
		page.Token = next
	}
}

// describe names a selector in an error.
func describe(selector scan.Resource) string {
	var name strings.Builder
	if selector.ComponentName != "" {
		name.WriteString(selector.ComponentName)
		if selector.ComponentVersion != "" {
			name.WriteString(":" + selector.ComponentVersion)
		}
		name.WriteString(" ")
	}
	name.WriteString(selector.Name)
	if selector.Version != "" {
		name.WriteString(":" + selector.Version)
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
