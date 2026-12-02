package service

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
)

// MaxEventWindow is the longest time window a principal that does not see every tenant
// may list events for without naming a resource or a scan policy.
const MaxEventWindow = 31 * 24 * time.Hour

// Events is the history: every change is one event, and events are never changed.
type Events struct{ *core }

// EventFilter selects events. An empty field does not restrict.
type EventFilter struct {
	Kinds    []string
	PolicyID string
	// ResourceIDs, ComponentName, ComponentVersion and Name select the history of the
	// resources they match: the events about these resources together with the events
	// about the findings of their artifacts. ComponentVersion narrows ComponentName.
	ResourceIDs      []int64
	ComponentName    string
	ComponentVersion string
	Name             string
	FindingID        int64
	// From and To bound the time of the events: From inclusive, To exclusive.
	From time.Time
	To   time.Time
}

// Event is an event with what it is about spelled out.
type Event struct {
	store.Event

	// Resource is the resource the event names, nil when it names none.
	Resource *store.Resource
	// Digest is the digest of the artifact the event names, empty when it names none.
	Digest string
}

// List returns one page of the events the principal sees, newest first. The events about
// rescorings of the empty tenant are among them for everybody who holds a reading role.
//
// A principal that does not see every tenant must bound the list: by a resource filter,
// by a scan policy, or by a time window of at most MaxEventWindow. A resource filter is
// a bound because it is bounded itself: at most MaxResourceIDs ids, and name filters
// that select at most MaxResourceIDs resources.
func (s Events) List(ctx context.Context, p auth.Principal, f EventFilter, page store.Page) ([]Event, string, error) {
	scope, visible, err := s.reading(ctx, p, readers)
	if err != nil {
		return nil, "", err
	}
	if f.ComponentVersion != "" && f.ComponentName == "" {
		return nil, "", invalidf("component_version narrows component_name, which is not given")
	}
	if !f.From.IsZero() && !f.To.IsZero() && !f.From.Before(f.To) {
		return nil, "", invalidf("from must be before to")
	}
	if len(f.ResourceIDs) > MaxResourceIDs {
		return nil, "", invalidf("resource_id: %d ids are given, at most %d are allowed", len(f.ResourceIDs), MaxResourceIDs)
	}
	byResource := len(f.ResourceIDs) > 0 || f.ComponentName != "" || f.Name != ""
	if !scope.All() && !byResource && f.PolicyID == "" {
		end := f.To
		if end.IsZero() {
			end = time.Now()
		}
		if f.From.IsZero() || end.Sub(f.From) > MaxEventWindow {
			return nil, "", invalidf("the list must be bounded: by resource_id, component_name or name, by policy_id, " +
				"or by a time window of at most 31 days (from, and to when the window does not end now)")
		}
	}

	filter := store.EventFilter{
		Visible: visible, ServiceWide: true, Kinds: f.Kinds, FindingID: f.FindingID, PolicyID: f.PolicyID, From: f.From, To: f.To,
	}
	if byResource {
		ids, err := s.historyOf(ctx, visible, f)
		if err != nil {
			return nil, "", err
		}
		if len(ids) == 0 {
			// The resource filters match nothing the principal sees.
			filter.Visible, filter.ServiceWide = store.OnlyTenants(), false
		}
		filter.ResourceIDs = ids
	}
	stored, next, err := s.store.ListEvents(ctx, filter, page)
	if err != nil {
		return nil, "", badToken(err)
	}
	events, err := s.describeEvents(ctx, stored)
	return events, next, err
}

// historyOf returns the resources the resource filters of an event list select. Ids
// that are given narrow what the name filters select; given alone they are taken as
// they are, and what of them is visible decides the list of the events. Name filters
// that select more than MaxResourceIDs visible resources are refused: an event list is
// never asked for the history of an unbounded number of resources.
func (c *core) historyOf(ctx context.Context, visible store.Tenants, f EventFilter) ([]int64, error) {
	named := slices.Clone(f.ResourceIDs)
	slices.Sort(named)
	named = slices.Compact(named)
	if f.ComponentName == "" && f.Name == "" {
		return named, nil
	}
	filter := store.ResourceFilter{Visible: visible, ComponentName: f.ComponentName, ComponentVersion: f.ComponentVersion, Name: f.Name}
	if len(named) > 0 {
		filter.IDs = named
	}
	resources, more, err := c.list(ctx, filter, MaxResourceIDs)
	if err != nil {
		return nil, err
	}
	if more {
		return nil, invalidf("component_name, component_version and name select more than %d resources; "+
			"narrow them, or name the resources with resource_id", MaxResourceIDs)
	}
	ids := make([]int64, len(resources))
	for i := range resources {
		ids[i] = resources[i].ID
	}
	return ids, nil
}

// describeEvents adds to events the resource and the digest of the artifact they name.
func (c *core) describeEvents(ctx context.Context, stored []store.Event) ([]Event, error) {
	events := make([]Event, len(stored))
	var resourceIDs []int64
	digests := map[int64]string{}
	for i := range stored {
		events[i].Event = stored[i]
		if stored[i].ResourceID != nil {
			resourceIDs = append(resourceIDs, *stored[i].ResourceID)
		}
		if stored[i].ArtifactID != nil {
			digests[*stored[i].ArtifactID] = ""
		}
	}
	var resources []store.Resource
	if len(resourceIDs) > 0 {
		slices.Sort(resourceIDs)
		var err error
		if resources, err = c.store.GetResources(ctx, slices.Compact(resourceIDs)); err != nil {
			return nil, err
		}
	}
	for id := range digests {
		artifact, err := c.store.GetArtifactByID(ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		digests[id] = artifact.Digest
	}
	for i := range events {
		if id := events[i].ResourceID; id != nil {
			at, found := slices.BinarySearchFunc(resources, *id, func(r store.Resource, id int64) int { return cmp.Compare(r.ID, id) })
			if found {
				events[i].Resource = &resources[at]
			}
		}
		if id := events[i].ArtifactID; id != nil {
			events[i].Digest = digests[*id]
		}
	}
	return events, nil
}
