package importer

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/importer/legacymodel"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// LegacyEffective is the data of an import.legacy_effective event: the effective state
// a finding had in odg-core when it was imported. The service decides between
// rescorings by scope first; odg-core took the newest. Where that gives another result,
// this is what a report made before the migration showed.
type LegacyEffective struct {
	// Severity is the severity the scanner gave the finding (data.severity).
	Severity string `json:"severity"`
	// EffectiveSeverity is the severity of the newest rescoring odg-core applied to the
	// finding, and Severity as the triage policy categorises it when there was none.
	EffectiveSeverity string `json:"effective_severity"`
	// Rescoring is the rescoring odg-core applied, null when there was none.
	Rescoring *LegacyEffectiveRescoring `json:"rescoring"`
	// DueDate is when the finding was due in that state (YYYY-MM-DD), null when it had
	// no deadline or the triage policy does not categorise the state.
	DueDate *string `json:"due_date"`
	// DiscoveryDate is the discovery date the deadline counts from (YYYY-MM-DD).
	DiscoveryDate string `json:"discovery_date,omitzero"`
	// AllowedProcessingTime is the column of that name of the finding's row: what
	// odg-core allowed the finding when it was written.
	AllowedProcessingTime string `json:"allowed_processing_time,omitzero"`
	// TriagePolicy is the hash of the triage policy the state was categorised with.
	TriagePolicy string `json:"triage_policy"`
}

// LegacyEffectiveRescoring is the rescoring of a LegacyEffective.
type LegacyEffectiveRescoring struct {
	// LegacyID is the primary key of the rescoring's row.
	LegacyID string `json:"legacy_id"`
	// CreationDate is when it was made, which is what odg-core decided by.
	CreationDate time.Time    `json:"creation_date"`
	Severity     string       `json:"severity"`
	Scope        triage.Scope `json:"scope"`
}

// candidates are legacy rescorings, findable by what they are about.
type candidates struct {
	rescorings []triage.Rescoring
	// byID are the positions of the rescorings of a finding type that name an id.
	byID map[scan.FindingType]map[string][]int
}

func (c *candidates) add(rescoring triage.Rescoring) {
	if c.byID == nil {
		c.byID = map[scan.FindingType]map[string][]int{}
	}
	ofType := c.byID[rescoring.FindingType]
	if ofType == nil {
		ofType = map[string][]int{}
		c.byID[rescoring.FindingType] = ofType
	}
	at := len(c.rescorings)
	c.rescorings = append(c.rescorings, rescoring)
	for _, id := range rescoring.Subject.IDs {
		ofType[id] = append(ofType[id], at)
	}
}

// load adds the rescorings of the source that are bound to one of the components, or,
// without components, those bound to none. Rows that are no rescoring to the service
// were left out when the rows were imported, and are left out here.
func (c *candidates) load(ctx context.Context, source *Source, components []string) error {
	return source.rescorings(ctx, components, func(e *legacymodel.Entry) {
		if rescoring, err := e.Rescoring(); err == nil {
			c.add(rescoring.Decision())
		}
	})
}

// about appends the rescorings that share an id with the subject of a finding. A
// rescoring that shares none is about another finding (triage.Subject.Matches); which
// of the others odg-core applied is for triage.SelectLegacyRescoring to say.
func (c *candidates) about(findingType scan.FindingType, ids []string, into []triage.Rescoring) []triage.Rescoring {
	ofType := c.byID[findingType]
	if ofType == nil {
		return into
	}
	var seen map[int]struct{}
	for _, id := range ids {
		for _, at := range ofType[id] {
			if len(ids) > 1 {
				if seen == nil {
					seen = map[int]struct{}{}
				}
				if _, ok := seen[at]; ok {
					continue
				}
				seen[at] = struct{}{}
			}
			into = append(into, c.rescorings[at])
		}
	}
	return into
}

// legacyState returns the effective state a finding had in odg-core: the rescoring
// odg-core applied (triage.SelectLegacyRescoring: of those that match, the newest,
// whatever its scope) and what the triage policy makes of the finding with that
// rescoring alone.
func legacyState(policy *triage.Policy, e *legacymodel.Entry, f *legacymodel.Finding, about []triage.Rescoring) (LegacyEffective, error) {
	state := LegacyEffective{AllowedProcessingTime: e.AllowedProcessingTime, TriagePolicy: policy.Hash}
	state.Severity, _ = f.Data["severity"].(string)
	state.EffectiveSeverity = state.Severity
	if !f.DiscoveredAt.IsZero() {
		state.DiscoveryDate = f.DiscoveredAt.UTC().Format(time.DateOnly)
	}

	selected, err := triage.SelectLegacyRescoring(f.Resource, f.Finding, about)
	if err != nil {
		return LegacyEffective{}, err
	}
	var applied []triage.Rescoring
	if selected != nil {
		applied = []triage.Rescoring{*selected}
		state.EffectiveSeverity = selected.Severity
		state.Rescoring = &LegacyEffectiveRescoring{
			LegacyID: selected.ID, CreationDate: selected.CreatedAt.UTC(), Severity: selected.Severity, Scope: selected.Scope.Scope,
		}
	}
	assessment, ok, err := policy.Assess(f.Resource, f.Finding, applied, nil, f.DiscoveredAt)
	switch {
	case errors.Is(err, triage.ErrUnknownCategorisation):
		// The rescoring names a categorisation the policy does not have: the state is
		// what the rescoring says, and nothing can be said about a deadline.
		return state, nil
	case err != nil:
		return LegacyEffective{}, err
	case !ok || (selected != nil && assessment.Rescoring == nil):
		// The policy does not report the finding, or reads the rescoring otherwise than
		// odg-core did.
		return state, nil
	}
	state.EffectiveSeverity = assessment.EffectiveSeverity
	if !assessment.DueDate.IsZero() {
		due := assessment.DueDate.UTC().Format(time.DateOnly)
		state.DueDate = &due
	}
	return state, nil
}

// legacyEffective is the phase that records, for every finding that was imported, the
// effective state it had in odg-core, as one import.legacy_effective event about the
// finding in its usage.
//
// It reads the findings of the legacy table again, in the order of the primary key and
// a batch at a time, and with them the rescorings of the legacy table that odg-core
// would have read for them: those bound to no component are read once, those of the
// components of a batch with the batch.
func (r *run) legacyEffective(ctx context.Context) error {
	policy, err := r.o.Store.ActiveTriagePolicy(ctx)
	if err != nil {
		return fmt.Errorf("the triage policy in force: %w", err)
	}
	var global candidates
	if err := global.load(ctx, r.o.Source, nil); err != nil {
		return err
	}

	for r.cur.Phase == PhaseLegacyEffective {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := r.o.Source.entries(ctx, selectFindings, r.cur.LastID, r.o.BatchSize)
		if err != nil {
			return err
		}
		// What was no finding to the service when the rows were imported is none now.
		type imported struct {
			entry   *legacymodel.Entry
			finding legacymodel.Finding
		}
		var (
			findings   []imported
			resources  = map[string]scan.Resource{}
			components = map[string]struct{}{}
		)
		for i := range entries {
			finding, err := entries[i].Finding()
			if err != nil {
				continue
			}
			findings = append(findings, imported{entry: &entries[i], finding: finding})
			resources[identity(finding.Resource)] = finding.Resource
			if finding.Resource.ComponentName != "" {
				components[finding.Resource.ComponentName] = struct{}{}
			}
		}
		var local candidates
		if len(components) > 0 {
			if err := local.load(ctx, r.o.Source, slices.Sorted(maps.Keys(components))); err != nil {
				return err
			}
		}

		err = r.commit(ctx, func(tx *store.Tx, next *cursor) (int64, int64, error) {
			refs, err := upsertResources(ctx, tx.Queries, resources)
			if err != nil {
				return 0, 0, err
			}
			// The findings of the batch are read by what identifies them, all at once.
			keys := make([]store.FindingKey, 0, len(findings))
			for i := range findings {
				f := &findings[i].finding
				keys = append(keys, store.FindingKey{
					ArtifactID: *refs[identity(f.Resource)].ArtifactID, Datasource: f.Datasource, Type: f.Type, Key: f.Key,
				})
			}
			found, err := tx.FindFindings(ctx, keys)
			if err != nil {
				return 0, 0, err
			}
			ids := make(map[store.FindingKey]int64, len(found))
			for i := range found {
				ids[store.FindingKey{
					ArtifactID: found[i].ArtifactID, Datasource: found[i].Datasource, Type: found[i].Type, Key: found[i].Key,
				}] = found[i].ID
			}
			// Rows that are one finding in one usage to the service get one event: that
			// of the last row, whose data the finding has.
			type pair struct{ resource, finding int64 }
			position := map[pair]int{}
			var (
				events   []store.Event
				rescored []bool
				about    []triage.Rescoring
			)
			for i := range findings {
				f := &findings[i].finding
				ref := refs[identity(f.Resource)]
				findingID, stored := ids[keys[i]]
				if !stored {
					continue
				}
				subject, err := triage.FindingSubject(f.Type, f.Data)
				if err != nil {
					return 0, 0, fmt.Errorf("legacy finding %s: %w", findings[i].entry.ID, err)
				}
				about = global.about(f.Type, subject.IDs, about[:0])
				about = local.about(f.Type, subject.IDs, about)
				state, err := legacyState(&policy, findings[i].entry, f, about)
				if err != nil {
					return 0, 0, fmt.Errorf("legacy finding %s: %w", findings[i].entry.ID, err)
				}
				data, err := json.Marshal(state, ocmruntime.JSONOptions)
				if err != nil {
					return 0, 0, err
				}
				event := store.Event{
					Kind: store.EventImportLegacyEffective, Actor: store.ActorSystem,
					ArtifactID: ref.ArtifactID, ResourceID: &ref.ID, FindingID: &findingID, Data: data,
				}
				if at, ok := position[pair{ref.ID, findingID}]; ok {
					events[at], rescored[at] = event, state.Rescoring != nil
					continue
				}
				position[pair{ref.ID, findingID}] = len(events)
				events, rescored = append(events, event), append(rescored, state.Rescoring != nil)
			}
			if err := tx.AppendEvents(ctx, events); err != nil {
				return 0, 0, err
			}
			next.Counts.LegacyStates += int64(len(events))
			for _, with := range rescored {
				if with {
					next.Counts.LegacyRescored++
				}
			}
			if len(entries) > 0 {
				next.LastID = entries[len(entries)-1].ID
			}
			processed := int64(len(entries))
			if len(entries) < r.o.BatchSize {
				*next = cursor{Phase: phaseDone, Counts: next.Counts}
				// The total was an estimate while rows could still come and go: in the
				// end it is what was processed.
				return processed, r.processed + processed - r.total, nil
			}
			return processed, 0, nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}
