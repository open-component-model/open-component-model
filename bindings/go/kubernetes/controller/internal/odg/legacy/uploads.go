package legacy

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/importer/legacymodel"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/service"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// This file holds what the legacy API writes without a domain service, because the
// services offer no operation for it: single findings, scan information and entries of
// other datatypes that a client uploads, and findings a client deletes. Each is one
// function on the store (storeUploads, resolveFindings, forgetUploads), called only
// after the caller was checked.
//
// What an uploaded envelope is, is said by the package legacymodel, as for a row of an
// imported database. Whose it is, is said by the request (tenants.go):
//
//   - A finding and scan information are about the usage the tenant of the entry has of
//     the artefact, which is recorded as an upload when that tenant has none. The tenant
//     is the one the entry or the request names, else the empty one. The caller needs a
//     writing role for it. A usage no scan policy linked to its content stands for
//     content of its own (store.UploadDigest), which no other tenant shares; one that
//     is linked shares its artifact with the usages of other tenants, and the caller
//     then needs a writing role for each of them (audience).
//   - An entry of a datatype the service only keeps belongs to no tenant.
//   - A rescoring is created through the rescoring service (rescore.go).

// usage is a usage findings or scan information are uploaded for.
type usage struct {
	tenant   string
	resource scan.Resource
}

// usageID identifies a usage: the tenant and the resource of a component version.
type usageID struct {
	tenant string
	usageKey
}

// uploads is what one request uploads, read and checked.
type uploads struct {
	// usages are the usages findings and scan information are about, each once.
	usages []usage
	// findings and scanInfos name their usage by its position in usages.
	findings  []uploadedFinding
	scanInfos []uploadedScanInfo
	others    []store.LegacyMetadata
	// rescorings are created through the rescoring service.
	rescorings []requestedRescoring
	// counts says how many entries of each datatype there are, by tenant.
	counts map[string]map[string]int
}

type uploadedFinding struct {
	usage int
	legacymodel.Finding
}

type uploadedScanInfo struct {
	usage      int
	datasource string
	details    jsontext.Value
}

// uploadedResource checks the resource an uploaded finding or scan information is
// about: it has to be named completely enough to be a row of the inventory.
func uploadedResource(datatype string, resource scan.Resource) error {
	if resource.ComponentName == "" || resource.Name == "" || resource.Type == "" {
		return fmt.Errorf("an entry of type %s needs component_name, artefact_name and artefact_type", datatype)
	}
	return nil
}

// count counts an entry of a datatype for a tenant.
func (u *uploads) count(tenant, datatype string) {
	if u.counts == nil {
		u.counts = map[string]map[string]int{}
	}
	if u.counts[tenant] == nil {
		u.counts[tenant] = map[string]int{}
	}
	u.counts[tenant][datatype]++
}

// noTenant refuses an entry of a datatype the service only keeps that names a tenant:
// such an entry belongs to none.
func noTenant(e *legacymodel.Envelope) error {
	if tenant := value(e.Tenant); tenant != "" {
		return fmt.Errorf("an entry of type %s belongs to no tenant, the request names tenant %q", e.Type, tenant)
	}
	return nil
}

// kept returns an entry of a datatype the service has no table for as the store keeps
// it.
func kept(e *legacymodel.Envelope) (store.LegacyMetadata, error) {
	entry, err := e.Kept()
	if err != nil {
		return store.LegacyMetadata{}, err
	}
	return store.LegacyMetadata{
		ID:               entry.ID,
		Type:             entry.Type,
		Datasource:       entry.Datasource,
		ComponentName:    entry.ComponentName,
		ComponentVersion: entry.ComponentVersion,
		ArtefactKind:     entry.ArtefactKind,
		ArtefactName:     entry.ArtefactName,
		ArtefactVersion:  entry.ArtefactVersion,
		ArtefactType:     entry.ArtefactType,
		ExtraIdentityKey: entry.ExtraIdentityKey,
		ReferencedType:   entry.ReferencedType,
		Artefact:         entry.Artefact,
		Meta:             entry.Meta,
		Data:             entry.Data,
	}, nil
}

// readUploads sorts the entries of a request by what is done with them and checks each.
func readUploads(entries []legacymodel.Envelope) (*uploads, error) {
	read := &uploads{}
	positions := map[usageID]int{}
	position := func(tenant string, resource scan.Resource) int {
		id := usageID{tenant, usageKeyOf(&resource)}
		at, known := positions[id]
		if !known {
			at = len(read.usages)
			positions[id] = at
			read.usages = append(read.usages, usage{tenant: tenant, resource: resource})
		}
		return at
	}
	for i := range entries {
		e := &entries[i]
		tenant := value(e.Tenant)
		fail := func(err error) error { return badRequestf("entries[%d]: %v", i, err) }
		switch {
		case legacymodel.IsFinding(e.Type), e.Type == legacymodel.TypeArtefactScanInfo:
			resource, err := e.Resource()
			if err != nil {
				return nil, fail(err)
			}
			if err := uploadedResource(e.Type, resource); err != nil {
				return nil, fail(err)
			}
			if e.Type == legacymodel.TypeArtefactScanInfo {
				info, err := e.ScanInfo()
				if err != nil {
					return nil, fail(err)
				}
				read.scanInfos = append(read.scanInfos, uploadedScanInfo{
					usage: position(tenant, info.Resource), datasource: info.Scanner, details: info.Details,
				})
				break
			}
			// Whether a finding can be kept at all is the rule of the triage library,
			// which the mapping asks.
			finding, err := e.Finding()
			if err != nil {
				return nil, fail(err)
			}
			read.findings = append(read.findings, uploadedFinding{usage: position(tenant, finding.Resource), Finding: finding})
		case e.Type == legacymodel.TypeRescoring:
			rescoring, err := newRescoring(e)
			if err != nil {
				return nil, fail(err)
			}
			read.rescorings = append(read.rescorings, rescoring)
		case e.Type == legacymodel.TypeComplianceSnapshots:
			return nil, fail(errors.New("datatype not supported"))
		default:
			if err := noTenant(e); err != nil {
				return nil, fail(err)
			}
			other, err := kept(e)
			if err != nil {
				return nil, fail(err)
			}
			read.others = append(read.others, other)
		}
		if e.Type != legacymodel.TypeRescoring {
			// A rescoring is counted for the tenant it is created for, which is decided
			// when it is.
			read.count(tenant, e.Type)
		}
	}
	return read, nil
}

// putMetadata serves PUT /artefacts/metadata (metadata.py, ArtefactMetadata.put). What
// happens with an entry depends on its datatype:
//
//   - a finding is stored for the usage it names, which is recorded as an upload when
//     the service does not track it; it is categorised from its severity and assessed
//     like every finding. Findings other than the uploaded ones stay as they are.
//   - meta/artefact_scan_info records a successful scan of the usage by the datasource,
//     which is what makes its compliance state known.
//   - rescorings is a rescoring to create, as with POST /rescore.
//   - compliance/snapshots is refused: the new model has no snapshots.
//   - an entry of any other datatype is kept as it is sent, and replaces the entry with
//     the same key, also one that was imported from an odg-core database.
//
// The tenant of an entry is the one its member tenant names, else the one the parameter
// tenant names (both must agree), else none: see the head of this file for what that
// means per datatype, and rescoringTenant for a rescoring. A tenant the caller may not
// write, and content other tenants use that the caller may not write for, is refused
// with 403.
//
// Everything is checked before anything is written. A request without entries does
// nothing and is answered 200; otherwise 201.
func (a *API) putMetadata(r *http.Request, in *request) (answer, error) {
	ctx := r.Context()
	entries, err := decodeEntries(in)
	if err != nil {
		return answer{}, err
	}
	if len(entries) == 0 {
		return emptyAnswer(http.StatusOK), nil
	}
	read, err := readUploads(entries)
	if err != nil {
		return answer{}, err
	}
	write := in.caller.Scope(writeRoles...)
	for i := range read.usages {
		if !write.Matches(read.usages[i].tenant) {
			return answer{}, failf(http.StatusForbidden, "no role of the principal permits writing artefact metadata of tenant %q", read.usages[i].tenant)
		}
	}
	if len(read.others) > 0 && !write.Matches("") {
		return answer{}, failf(http.StatusForbidden, "no role of the principal permits writing artefact metadata that belongs to no tenant")
	}
	rescorings, err := a.resolveTenants(ctx, in.caller, read.rescorings)
	if err != nil {
		return answer{}, err
	}
	for i := range rescorings {
		read.count(rescorings[i].Tenant, legacymodel.TypeRescoring)
	}
	if len(read.usages) > 0 || len(read.others) > 0 {
		if err := a.storeUploads(ctx, in.caller, read); err != nil {
			return answer{}, err
		}
	}
	// Rescorings come last: everything before them can be sent again as it is.
	if err := a.createNew(ctx, in.caller, rescorings); err != nil {
		return answer{}, err
	}
	if err := a.record(ctx, store.EventMetadataPut, in.caller, read.counts); err != nil {
		return answer{}, err
	}
	return emptyAnswer(http.StatusCreated), nil
}

// describeUsage names a usage in an error.
func describeUsage(resource *scan.Resource) string {
	name := resource.ComponentName
	if resource.ComponentVersion != "" {
		name += ":" + resource.ComponentVersion
	}
	name += " " + resource.Name
	if resource.Version != "" {
		name += ":" + resource.Version
	}
	return name
}

// storeUploads writes uploaded findings, scan information and entries of other
// datatypes. The usages and their findings are written in one transaction, which is
// given up when the caller may not write for every tenant that shares the content of
// one of them; a scan record and the other entries each replace what was there, so a
// request that fails half way is repeated as a whole.
func (a *API) storeUploads(ctx context.Context, caller auth.Principal, read *uploads) error {
	artifacts := make([]int64, len(read.usages))
	// The usages are recorded in a stable order, as the store asks of its callers.
	order := make([]int, len(read.usages))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(x, y int) int {
		kx, ky := usageKeyOf(&read.usages[x].resource), usageKeyOf(&read.usages[y].resource)
		return cmp.Or(
			cmp.Compare(kx.component, ky.component), cmp.Compare(kx.componentVersion, ky.componentVersion),
			cmp.Compare(kx.kind, ky.kind), cmp.Compare(kx.name, ky.name), cmp.Compare(kx.resourceType, ky.resourceType),
			cmp.Compare(kx.version, ky.version), cmp.Compare(kx.extraIdentity, ky.extraIdentity),
			cmp.Compare(read.usages[x].tenant, read.usages[y].tenant),
		)
	})
	if len(read.usages) > 0 {
		err := a.store.InTx(ctx, func(tx *store.Tx) error {
			for _, at := range order {
				uploaded := &read.usages[at]
				ref, err := tx.UpsertUploadResource(ctx, uploaded.tenant, uploaded.resource, store.OriginUpload)
				if err != nil {
					return err
				}
				if ref.ArtifactID == nil {
					return fmt.Errorf("resource %q was recorded without an artifact", uploaded.resource.Name)
				}
				artifacts[at] = *ref.ArtifactID
				if err := a.audience(ctx, tx.Queries, caller, *ref.ArtifactID, describeUsage(&uploaded.resource)); err != nil {
					return err
				}
			}
			if len(read.findings) == 0 {
				return nil
			}
			findings := make([]store.FindingUpload, 0, len(read.findings))
			for i := range read.findings {
				finding := &read.findings[i]
				findings = append(findings, store.FindingUpload{
					ArtifactID: artifacts[finding.usage], Datasource: finding.Datasource, Type: finding.Type, Data: finding.Data,
					FirstSeenAt: finding.FirstSeenAt, LastSeenAt: finding.LastSeenAt, DiscoveredAt: finding.DiscoveredAt,
				})
			}
			_, _, err := tx.UpsertFindings(ctx, findings, store.UpsertFindingsOptions{Actor: caller.Actor()})
			return err
		})
		var refused *failure
		if errors.As(err, &refused) {
			return refused
		}
		if err != nil {
			return fmt.Errorf("storing uploaded findings: %w", err)
		}
	}
	scanInfos := slices.Clone(read.scanInfos)
	slices.SortStableFunc(scanInfos, func(x, y uploadedScanInfo) int {
		return cmp.Or(cmp.Compare(artifacts[x.usage], artifacts[y.usage]), cmp.Compare(x.datasource, y.datasource))
	})
	for _, info := range scanInfos {
		// The scan is recorded with the time of the upload, whatever the entry says:
		// the history of scans is kept by month.
		if _, err := a.store.RecordScan(ctx, store.ScanRecord{
			ArtifactID: artifacts[info.usage], Scanner: info.datasource, Kind: store.ScanKindUpload,
			Status: store.ScanSucceeded, Details: info.details,
		}); err != nil {
			return fmt.Errorf("recording uploaded scan information: %w", err)
		}
	}
	return a.store.PutLegacyMetadata(ctx, read.others)
}

// record appends the events of a request that changed artefact metadata, one per tenant
// something of was changed: it is visible to who sees that tenant.
func (a *API) record(ctx context.Context, kind string, p auth.Principal, counts map[string]map[string]int) error {
	events := make([]store.Event, 0, len(counts))
	for _, tenant := range slices.Sorted(maps.Keys(counts)) {
		entries := 0
		for _, n := range counts[tenant] {
			entries += n
		}
		data, err := marshal(map[string]any{"entries": entries, "counts_by_type": counts[tenant]})
		if err != nil {
			return err
		}
		events = append(events, store.Event{Kind: kind, Actor: p.Actor(), Tenant: tenant, Data: data})
	}
	return a.store.AppendEvents(ctx, events)
}

// deleteMetadata serves DELETE /artefacts/metadata (metadata.py,
// ArtefactMetadata.delete). Nothing is deleted from the database:
//
//   - a finding is resolved in the artifact of every usage the entry selects that the
//     caller may write to; a scanner that still reports it opens it again;
//   - rescorings revokes the newest rescoring in force that equals the entry;
//   - meta/artefact_scan_info does nothing: the history of scans is kept;
//   - an entry of any other datatype is marked deleted.
//
// The usages an entry selects are those of the tenant the entry or the request names,
// and without a name those of every tenant the caller may write for. A finding belongs
// to the artifact of the usage: when other tenants use that content too, the caller
// needs a writing role for each of them, or the request is refused (403) before
// anything is changed. A rescoring is looked for among those of the named tenant, and
// without a name among all the caller may write. An entry of another datatype belongs
// to no tenant.
//
// An entry that names nothing that exists is ignored, as in odg-core. The answer is 204.
func (a *API) deleteMetadata(r *http.Request, in *request) (answer, error) {
	ctx := r.Context()
	entries, err := decodeEntries(in)
	if err != nil {
		return answer{}, err
	}
	// What a principal may delete is what it may write: it is asked for with the
	// bindings of the writing roles alone.
	writer := writing(in.caller)
	if len(writer.Bindings) == 0 {
		return answer{}, failf(http.StatusForbidden, "no role of the principal permits deleting artefact metadata")
	}

	var (
		counted  uploads
		findings []resolvedFinding
		others   []string
		revoke   []string
	)
	for i := range entries {
		e := &entries[i]
		fail := func(err error) error { return badRequestf("entries[%d]: %v", i, err) }
		// The usages and rescorings of the tenant the entry names, or of every tenant.
		within := writer
		if e.Tenant != nil {
			if within, err = restricted(writer, *e.Tenant); err != nil {
				return answer{}, err
			}
			if len(within.Bindings) == 0 {
				return answer{}, failf(http.StatusForbidden, "no role of the principal permits deleting artefact metadata of tenant %q", *e.Tenant)
			}
		}
		switch {
		case legacymodel.IsFinding(e.Type):
			data, err := e.DataObject()
			if err != nil {
				return answer{}, fail(err)
			}
			key, err := triage.ObservationKey(scan.FindingType(e.Type), data)
			if err != nil {
				return answer{}, fail(err)
			}
			resources, err := a.selectResources(ctx, within, []legacymodel.ComponentArtefactID{e.Artefact})
			if err != nil {
				return answer{}, err
			}
			for j := range resources {
				if resources[j].ArtifactID == nil {
					continue
				}
				if err := a.audience(ctx, a.store.Queries, in.caller, *resources[j].ArtifactID, describeUsage(&resources[j].Resource.Resource)); err != nil {
					return answer{}, err
				}
				findings = append(findings, resolvedFinding{
					artifactID: *resources[j].ArtifactID, datasource: e.Datasource, findingType: scan.FindingType(e.Type), key: key,
				})
			}
		case e.Type == legacymodel.TypeRescoring:
			wanted, err := newRescoring(e)
			if err != nil {
				return answer{}, fail(err)
			}
			existing, err := a.findRescoring(ctx, within, &wanted.NewRescoring, e.Tenant)
			if err != nil {
				return answer{}, err
			}
			if existing != nil {
				revoke = append(revoke, existing.ID)
				counted.count(existing.Tenant, e.Type)
				continue
			}
		case e.Type == legacymodel.TypeArtefactScanInfo:
		default:
			if err := noTenant(e); err != nil {
				return answer{}, fail(err)
			}
			other, err := kept(e)
			if err != nil {
				return answer{}, fail(err)
			}
			others = append(others, other.ID)
		}
		counted.count(value(e.Tenant), e.Type)
	}
	if len(others) > 0 {
		if !writer.Scope(writeRoles...).Matches("") {
			return answer{}, failf(http.StatusForbidden, "no role of the principal permits deleting artefact metadata that belongs to no tenant")
		}
		if err := a.forgetUploads(ctx, others); err != nil {
			return answer{}, err
		}
	}
	if err := a.resolveFindings(ctx, in.caller.Actor(), findings); err != nil {
		return answer{}, err
	}
	for _, id := range revoke {
		if _, err := a.services.Rescorings.Revoke(ctx, in.caller, id); err != nil && !errors.Is(err, service.ErrNotFound) {
			return answer{}, err
		}
	}
	if len(entries) > 0 {
		if err := a.record(ctx, store.EventMetadataDeleted, in.caller, counted.counts); err != nil {
			return answer{}, err
		}
	}
	return emptyAnswer(http.StatusNoContent), nil
}

// resolvedFinding names a finding to resolve.
type resolvedFinding struct {
	artifactID  int64
	datasource  string
	findingType scan.FindingType
	key         string
}

// resolveFindings resolves findings on request, each once, in a stable order.
func (a *API) resolveFindings(ctx context.Context, actor string, findings []resolvedFinding) error {
	slices.SortFunc(findings, func(x, y resolvedFinding) int {
		return cmp.Or(cmp.Compare(x.artifactID, y.artifactID), cmp.Compare(x.datasource, y.datasource),
			cmp.Compare(x.findingType, y.findingType), cmp.Compare(x.key, y.key))
	})
	findings = slices.Compact(findings)
	keys := make([]store.FindingKey, 0, len(findings))
	for _, finding := range findings {
		keys = append(keys, store.FindingKey{ArtifactID: finding.artifactID, Datasource: finding.datasource, Type: finding.findingType, Key: finding.key})
	}
	stored, err := a.store.FindFindings(ctx, keys)
	if err != nil {
		return err
	}
	for i := range stored {
		if stored[i].ResolvedAt != nil {
			continue
		}
		if _, err := a.store.ResolveFinding(ctx, stored[i].ID, actor); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	return nil
}

// forgetUploads marks kept entries of other datatypes deleted.
func (a *API) forgetUploads(ctx context.Context, ids []string) error {
	_, err := a.store.DeleteLegacyMetadata(ctx, ids)
	return err
}
