package legacy

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/service"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// This file holds what the legacy API writes without a domain service, because the
// services offer no operation for it: single findings, scan information and entries of
// other datatypes that a client uploads, and findings a client deletes. Each is one
// function on the store (storeUploads, resolveFindings, forgetUploads), called only
// after the principal was checked: what is uploaded belongs to no tenant, so writing it
// needs a role that permits writing for the empty tenant.

// marshal returns a value as a JSON document.
func marshal(v any) (jsontext.Value, error) {
	return json.Marshal(v, ocmruntime.JSONOptions)
}

// mayUpload reports whether the principal may write what belongs to no tenant.
func mayUpload(p auth.Principal) error {
	if !p.Scope(writeRoles...).Matches("") {
		return failf(http.StatusForbidden, "no role of the principal permits writing artefact metadata, which belongs to no tenant")
	}
	return nil
}

// uploads is what one request uploads, read and checked.
type uploads struct {
	// resources are the resources findings and scan information are about, each once.
	resources []scan.Resource
	// findings and scanInfos name their resource by its position in resources.
	findings  []uploadedFinding
	scanInfos []uploadedScanInfo
	others    []store.LegacyMetadata
	// rescorings are created through the rescoring service.
	rescorings []service.NewRescoring
	// counts says how many entries of each datatype there are.
	counts map[string]int
}

type uploadedFinding struct {
	resource    int
	datasource  string
	findingType scan.FindingType
	data        map[string]any
	// firstSeen, lastSeen and discovered are zero when the entry does not say.
	firstSeen, lastSeen, discovered time.Time
}

type uploadedScanInfo struct {
	resource   int
	datasource string
	details    jsontext.Value
}

// uploadedResource returns the resource an uploaded finding or scan information is
// about. It has to be named completely enough to be a row of the inventory.
func uploadedResource(e *entry) (scan.Resource, error) {
	resource, err := e.artefact.resource()
	if err != nil {
		return scan.Resource{}, err
	}
	if resource.ComponentName == "" || resource.Name == "" || resource.Type == "" {
		return scan.Resource{}, fmt.Errorf("an entry of type %s needs component_name, artefact_name and artefact_type", e.meta.Type)
	}
	return resource, nil
}

// instant reads an instant of the meta part of an entry; the zero time when it has none.
func instant(s *string) (time.Time, error) {
	if s == nil || *s == "" {
		return time.Time{}, nil
	}
	return parseTime(*s)
}

// readUploads sorts the entries of a request by what is done with them and checks each.
func readUploads(entries []entry) (*uploads, error) {
	read := &uploads{counts: map[string]int{}}
	positions := map[usageKey]int{}
	position := func(resource scan.Resource) int {
		key := usageKeyOf(&resource)
		at, known := positions[key]
		if !known {
			at = len(read.resources)
			positions[key] = at
			read.resources = append(read.resources, resource)
		}
		return at
	}
	for i := range entries {
		e := &entries[i]
		read.counts[e.meta.Type]++
		fail := func(err error) error { return badRequestf("entries[%d]: %v", i, err) }
		switch {
		case isFindingType(e.meta.Type):
			resource, err := uploadedResource(e)
			if err != nil {
				return nil, fail(err)
			}
			data, err := e.object()
			if err != nil {
				return nil, fail(err)
			}
			findingType := scan.FindingType(e.meta.Type)
			// Whether a finding can be kept at all is the rule of the triage library.
			if _, kept, err := triage.Observe(triage.Finding{Type: findingType, Data: data}); err != nil {
				return nil, fail(err)
			} else if !kept {
				return nil, fail(fmt.Errorf("a finding of type %s without severity cannot be categorised", findingType))
			}
			finding := uploadedFinding{
				resource: position(resource), datasource: e.meta.Datasource, findingType: findingType, data: data,
				discovered: e.discoveryDate,
			}
			if finding.firstSeen, err = instant(e.meta.CreationDate); err != nil {
				return nil, fail(fmt.Errorf("meta.creation_date: %w", err))
			}
			if finding.lastSeen, err = instant(e.meta.LastUpdate); err != nil {
				return nil, fail(fmt.Errorf("meta.last_update: %w", err))
			}
			read.findings = append(read.findings, finding)
		case e.meta.Type == typeScanInfo:
			resource, err := uploadedResource(e)
			if err != nil {
				return nil, fail(err)
			}
			if _, err := e.object(); err != nil {
				return nil, fail(err)
			}
			read.scanInfos = append(read.scanInfos, uploadedScanInfo{resource: position(resource), datasource: e.meta.Datasource, details: e.data})
		case e.meta.Type == typeRescoring:
			rescoring, err := newRescoring(e)
			if err != nil {
				return nil, fail(err)
			}
			read.rescorings = append(read.rescorings, rescoring)
		case e.meta.Type == typeComplianceSnapshot:
			return nil, fail(errors.New("datatype not supported"))
		default:
			now := formatTime(time.Now())
			if value(e.meta.CreationDate) == "" {
				e.meta.CreationDate = now
			}
			if value(e.meta.LastUpdate) == "" {
				e.meta.LastUpdate = now
			}
			other, err := uploadedMetadata(e)
			if err != nil {
				return nil, fail(err)
			}
			read.others = append(read.others, other)
		}
	}
	return read, nil
}

// putMetadata serves PUT /artefacts/metadata (metadata.py, ArtefactMetadata.put). What
// happens with an entry depends on its datatype:
//
//   - a finding is stored for the resource it names, which is recorded as an upload when
//     the service does not track it; it is categorised from its severity and assessed
//     like every finding. Findings other than the uploaded ones stay as they are.
//   - meta/artefact_scan_info records a successful scan of the resource by the
//     datasource, which is what makes its compliance state known.
//   - rescorings is a rescoring to create, as with POST /rescore.
//   - compliance/snapshots is refused: the new model has no snapshots.
//   - an entry of any other datatype is kept as it is sent, and replaces the entry with
//     the same key.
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
	if len(read.resources) > 0 || len(read.others) > 0 {
		if err := mayUpload(in.principal); err != nil {
			return answer{}, err
		}
		if err := a.storeUploads(ctx, in.principal.Actor(), read); err != nil {
			return answer{}, err
		}
	}
	// Rescorings come last: everything before them can be sent again as it is.
	if err := a.createNew(ctx, in.principal, read.rescorings); err != nil {
		return answer{}, err
	}
	if err := a.record(ctx, store.EventMetadataPut, in.principal, len(entries), read.counts); err != nil {
		return answer{}, err
	}
	return emptyAnswer(http.StatusCreated), nil
}

// storeUploads writes uploaded findings, scan information and entries of other
// datatypes. The resources and their findings are written in one transaction; a scan
// record and the other entries each replace what was there, so a request that fails
// half way is repeated as a whole.
func (a *API) storeUploads(ctx context.Context, actor string, read *uploads) error {
	artifacts := make([]int64, len(read.resources))
	// The resources are recorded in a stable order, as the store asks of its callers.
	order := make([]int, len(read.resources))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(x, y int) int {
		kx, ky := usageKeyOf(&read.resources[x]), usageKeyOf(&read.resources[y])
		return cmp.Or(
			cmp.Compare(kx.component, ky.component), cmp.Compare(kx.componentVersion, ky.componentVersion),
			cmp.Compare(kx.kind, ky.kind), cmp.Compare(kx.name, ky.name), cmp.Compare(kx.resourceType, ky.resourceType),
			cmp.Compare(kx.version, ky.version), cmp.Compare(kx.extraIdentity, ky.extraIdentity),
		)
	})
	if len(read.resources) > 0 {
		err := a.store.InTx(ctx, func(tx *store.Tx) error {
			for _, at := range order {
				ref, err := tx.UpsertUploadResource(ctx, "", read.resources[at], store.OriginUpload)
				if err != nil {
					return err
				}
				if ref.ArtifactID == nil {
					return fmt.Errorf("resource %q was recorded without an artifact", read.resources[at].Name)
				}
				artifacts[at] = *ref.ArtifactID
			}
			if len(read.findings) == 0 {
				return nil
			}
			findings := make([]store.FindingUpload, 0, len(read.findings))
			for _, finding := range read.findings {
				findings = append(findings, store.FindingUpload{
					ArtifactID: artifacts[finding.resource], Datasource: finding.datasource, Type: finding.findingType, Data: finding.data,
					FirstSeenAt: finding.firstSeen, LastSeenAt: finding.lastSeen, DiscoveredAt: finding.discovered,
				})
			}
			_, _, err := tx.UpsertFindings(ctx, findings, store.UpsertFindingsOptions{Actor: actor})
			return err
		})
		if err != nil {
			return fmt.Errorf("storing uploaded findings: %w", err)
		}
	}
	scanInfos := slices.Clone(read.scanInfos)
	slices.SortStableFunc(scanInfos, func(x, y uploadedScanInfo) int {
		return cmp.Or(cmp.Compare(artifacts[x.resource], artifacts[y.resource]), cmp.Compare(x.datasource, y.datasource))
	})
	for _, info := range scanInfos {
		if _, err := a.store.RecordScan(ctx, store.ScanRecord{
			ArtifactID: artifacts[info.resource], Scanner: info.datasource, Kind: store.ScanKindUpload,
			Status: store.ScanSucceeded, Details: info.details,
		}); err != nil {
			return fmt.Errorf("recording uploaded scan information: %w", err)
		}
	}
	if err := a.store.PutLegacyMetadata(ctx, read.others); err != nil {
		return err
	}
	return nil
}

// record appends the event of a request that changed artefact metadata. It belongs to
// no tenant, like what was changed.
func (a *API) record(ctx context.Context, kind string, p auth.Principal, entries int, counts map[string]int) error {
	data, err := marshal(map[string]any{"entries": entries, "counts_by_type": counts})
	if err != nil {
		return err
	}
	return a.store.AppendEvent(ctx, store.Event{Kind: kind, Actor: p.Actor(), Data: data})
}

// deleteMetadata serves DELETE /artefacts/metadata (metadata.py,
// ArtefactMetadata.delete). Nothing is deleted from the database:
//
//   - a finding is resolved in the artifact of every resource the entry selects that the
//     principal may write to; a scanner that still reports it opens it again;
//   - rescorings revokes the newest rescoring in force that equals the entry;
//   - meta/artefact_scan_info does nothing: the history of scans is kept;
//   - an entry of any other datatype is marked deleted.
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
	writer := in.principal
	writer.Bindings = slices.DeleteFunc(slices.Clone(writer.Bindings), func(binding auth.Binding) bool {
		return !slices.Contains(writeRoles, binding.Role())
	})
	if len(writer.Bindings) == 0 {
		return answer{}, failf(http.StatusForbidden, "no role of the principal permits deleting artefact metadata")
	}

	counts := map[string]int{}
	var (
		findings []resolvedFinding
		others   []string
		revoke   []string
	)
	for i := range entries {
		e := &entries[i]
		counts[e.meta.Type]++
		fail := func(err error) error { return badRequestf("entries[%d]: %v", i, err) }
		switch {
		case isFindingType(e.meta.Type):
			data, err := e.object()
			if err != nil {
				return answer{}, fail(err)
			}
			key, err := triage.ObservationKey(scan.FindingType(e.meta.Type), data)
			if err != nil {
				return answer{}, fail(err)
			}
			resources, err := a.selectResources(ctx, writer, []componentArtefactID{e.artefact})
			if err != nil {
				return answer{}, err
			}
			for j := range resources {
				if resources[j].ArtifactID == nil {
					continue
				}
				findings = append(findings, resolvedFinding{
					artifactID: *resources[j].ArtifactID, datasource: e.meta.Datasource, findingType: scan.FindingType(e.meta.Type), key: key,
				})
			}
		case e.meta.Type == typeRescoring:
			wanted, err := newRescoring(e)
			if err != nil {
				return answer{}, fail(err)
			}
			existing, err := a.findRescoring(ctx, writer, &wanted)
			if err != nil {
				return answer{}, err
			}
			if existing != nil {
				revoke = append(revoke, existing.ID)
			}
		case e.meta.Type == typeScanInfo:
		default:
			other, err := uploadedMetadata(e)
			if err != nil {
				return answer{}, fail(err)
			}
			others = append(others, other.ID)
		}
	}
	if len(others) > 0 {
		if err := mayUpload(in.principal); err != nil {
			return answer{}, err
		}
		if err := a.forgetUploads(ctx, others); err != nil {
			return answer{}, err
		}
	}
	if err := a.resolveFindings(ctx, in.principal.Actor(), findings); err != nil {
		return answer{}, err
	}
	for _, id := range revoke {
		if _, err := a.services.Rescorings.Revoke(ctx, in.principal, id); err != nil && !errors.Is(err, service.ErrNotFound) {
			return answer{}, err
		}
	}
	if len(entries) > 0 {
		if err := a.record(ctx, store.EventMetadataDeleted, in.principal, len(entries), counts); err != nil {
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
	for _, finding := range slices.Compact(findings) {
		stored, err := a.store.FindFinding(ctx, finding.artifactID, finding.datasource, finding.findingType, finding.key)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if stored.ResolvedAt != nil {
			continue
		}
		if _, err := a.store.ResolveFinding(ctx, stored.ID, actor); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	return nil
}

// forgetUploads marks uploaded entries of other datatypes deleted.
func (a *API) forgetUploads(ctx context.Context, ids []string) error {
	_, err := a.store.DeleteLegacyMetadata(ctx, ids)
	return err
}
