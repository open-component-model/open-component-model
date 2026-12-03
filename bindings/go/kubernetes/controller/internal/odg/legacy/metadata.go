package legacy

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"slices"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/importer/legacymodel"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/service"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// selectResources returns the usages the principal sees that one of the ids selects,
// ordered by id: those of every tenant the principal sees. An id is a filter (see
// selects); it has to name a component or an artefact.
func (a *API) selectResources(ctx context.Context, p auth.Principal, ids []legacymodel.ComponentArtefactID) ([]store.TrackedResource, error) {
	// The resources are listed once per component version, or per artefact name for
	// ids without component, and the ids are matched against what was listed.
	var filters []service.ResourceFilter
	for i := range ids {
		id := &ids[i]
		if _, err := kindOf(id); err != nil {
			return nil, badRequestf("entries[%d]: %v", i, err)
		}
		filter := service.ResourceFilter{ComponentName: value(id.ComponentName), ComponentVersion: value(id.ComponentVersion)}
		if filter.ComponentName == "" {
			filter = service.ResourceFilter{Name: value(id.Local().Name)}
			if filter.Name == "" {
				return nil, badRequestf("entries[%d]: an entry has to name a component or an artefact", i)
			}
		}
		if !slices.ContainsFunc(filters, func(f service.ResourceFilter) bool {
			return f.ComponentName == filter.ComponentName && f.Name == filter.Name &&
				(f.ComponentVersion == "" || f.ComponentVersion == filter.ComponentVersion)
		}) {
			filters = append(filters, filter)
		}
	}
	selected := map[int64]store.TrackedResource{}
	for _, filter := range filters {
		page := store.Page{Size: store.MaxPageSize}
		for {
			resources, next, err := a.services.Inventory.List(ctx, p, filter, page)
			if err != nil {
				return nil, err
			}
			for i := range resources {
				if _, seen := selected[resources[i].ID]; seen {
					continue
				}
				if slices.ContainsFunc(ids, func(id legacymodel.ComponentArtefactID) bool { return selects(&id, &resources[i].Resource.Resource) }) {
					selected[resources[i].ID] = resources[i]
				}
			}
			if next == "" {
				break
			}
			page.Token = next
		}
	}
	resources := make([]store.TrackedResource, 0, len(selected))
	for _, resource := range selected {
		resources = append(resources, resource)
	}
	slices.SortFunc(resources, func(x, y store.TrackedResource) int { return cmp.Compare(x.ID, y.ID) })
	return resources, nil
}

// queryMetadata serves POST /artefacts/metadata/query (metadata.py, class
// ArtefactMetadataQuery): the entries of the datatypes named by type (every datatype
// when none is named) about the artefacts of the body, narrowed by datasource and
// referenced_type.
//
//   - A finding type returns the open findings of the usages the artefacts select, each
//     as it is assessed in one usage. As in odg-core for findings kept across component
//     versions, the envelope names no component version.
//   - meta/artefact_scan_info returns one entry per scanner that scanned the artifact of
//     such a usage successfully.
//   - rescorings returns the rescorings in force that apply to the artefacts, the one
//     that decides first; all of them when the body names no artefact.
//   - Every other datatype returns what was uploaded under it.
//
// Findings and scan information are only returned for artefacts: a request for them has
// to name some.
//
// Every entry says in its member tenant whose it is. Without the parameter tenant the
// usages of every tenant the principal sees are read: an artefact two of them use gives
// its findings and its scan information once per tenant. With it only the usages of
// that tenant are read. A rescoring is returned once, with the tenant it belongs to
// (empty for one that applies to every tenant), and only when it applies to a usage
// that was selected: when it is of no tenant or of the tenant of that usage. What was
// uploaded under another datatype belongs to no tenant.
func (a *API) queryMetadata(r *http.Request, in *request) (answer, error) {
	ctx := r.Context()
	var body struct {
		Entries []legacymodel.ComponentArtefactID `json:"entries"`
	}
	if err := in.decode(&body); err != nil {
		return answer{}, err
	}
	types := in.query["type"]
	referencedTypes := in.query["referenced_type"]
	datasources := in.query["datasource"]

	var findingTypes []scan.FindingType
	var otherTypes []string
	for _, datatype := range types {
		switch {
		case legacymodel.IsFinding(datatype):
			findingTypes = append(findingTypes, scan.FindingType(datatype))
		case datatype != legacymodel.TypeArtefactScanInfo && datatype != legacymodel.TypeRescoring && datatype != legacymodel.TypeComplianceSnapshots:
			otherTypes = append(otherTypes, datatype)
		}
	}
	all := len(types) == 0
	// Only rescorings and uploaded entries refer to a datatype: a filter on the
	// referenced type leaves nothing else.
	wantFindings := (all || len(findingTypes) > 0) && len(referencedTypes) == 0
	wantScanInfos := (all || slices.Contains(types, legacymodel.TypeArtefactScanInfo)) && len(referencedTypes) == 0
	wantRescorings := (all || slices.Contains(types, legacymodel.TypeRescoring)) &&
		(len(datasources) == 0 || slices.Contains(datasources, datasourceDashboard))
	wantOthers := all || len(otherTypes) > 0

	entries := []any{}
	var resources []store.TrackedResource
	if wantFindings || wantScanInfos || (wantRescorings && len(body.Entries) > 0) {
		if len(body.Entries) == 0 {
			if !all {
				return answer{}, badRequestf("findings and scan information are returned for artefacts: entries must name some")
			}
			wantFindings, wantScanInfos = false, false
		} else {
			var err error
			if resources, err = a.selectResources(ctx, in.principal, body.Entries); err != nil {
				return answer{}, err
			}
		}
	}
	if wantFindings && len(resources) > 0 {
		found, err := a.findingEntries(ctx, in.principal, resources, findingTypes, datasources)
		if err != nil {
			return answer{}, err
		}
		entries = append(entries, found...)
	}
	if wantScanInfos {
		found, err := a.scanInfoEntries(ctx, in.principal, resources, datasources)
		if err != nil {
			return answer{}, err
		}
		entries = append(entries, found...)
	}
	if wantRescorings {
		found, err := a.rescoringEntries(ctx, in, body.Entries, resources, referencedTypes)
		if err != nil {
			return answer{}, err
		}
		entries = append(entries, found...)
	}
	if wantOthers {
		found, err := a.uploadedEntries(ctx, in.principal, store.LegacyMetadataFilter{
			Types: otherTypes, Datasources: datasources, ReferencedTypes: referencedTypes,
		}, body.Entries)
		if err != nil {
			return answer{}, err
		}
		entries = append(entries, found...)
	}
	return jsonAnswer(http.StatusOK, entries)
}

// findingEntries returns the open findings of resources as entries.
func (a *API) findingEntries(
	ctx context.Context, p auth.Principal, resources []store.TrackedResource, types []scan.FindingType, datasources []string,
) ([]any, error) {
	policy, err := a.policy(ctx)
	if err != nil {
		return nil, err
	}
	// The findings are asked for by component version, which is how the resources
	// were listed, and narrowed to the resources afterwards.
	wanted := make(map[int64]bool, len(resources))
	var versions []store.ComponentVersion
	for i := range resources {
		wanted[resources[i].ID] = true
		version := store.ComponentVersion{Name: resources[i].ComponentName, Version: resources[i].ComponentVersion}
		if !slices.Contains(versions, version) {
			versions = append(versions, version)
		}
	}
	// An entry of versions without version stands for every version: a resource
	// without component version is asked for by its coordinates instead.
	query := service.FindingQuery{Types: types, Datasources: datasources}
	for _, version := range versions {
		if version.Version != "" {
			query.Components = append(query.Components, version)
		}
	}
	var entries []any
	collect := func(query service.FindingQuery) error {
		page := store.Page{Size: store.MaxPageSize}
		for {
			findings, next, err := a.services.Findings.Query(ctx, p, query, page)
			if err != nil {
				return err
			}
			for i := range findings {
				if !wanted[findings[i].ResourceID] {
					continue
				}
				envelope, err := findingEnvelope(policy, &findings[i])
				if err != nil {
					return err
				}
				entries = append(entries, envelope)
			}
			if next == "" {
				return nil
			}
			page.Token = next
		}
	}
	if len(query.Components) > 0 {
		if err := collect(query); err != nil {
			return nil, err
		}
	}
	for i := range resources {
		if resources[i].ComponentVersion != "" {
			continue
		}
		selector := resources[i].Resource.Resource
		selector.Digest = ""
		before := len(entries)
		if err := collect(service.FindingQuery{Resources: []scan.Resource{selector}, Types: types, Datasources: datasources}); err != nil {
			return nil, err
		}
		// A selector without component version also matches the resource in every
		// version; only the resource itself is meant.
		kept := entries[:before]
		for _, envelope := range entries[before:] {
			if envelope.(findingEntry).resourceID == resources[i].ID {
				kept = append(kept, envelope)
			}
		}
		entries = kept
	}
	return entries, nil
}

// findingEntry is the envelope of a finding with the resource it is assessed in.
type findingEntry struct {
	legacymodel.ArtefactMetadata

	resourceID int64
}

// findingEnvelope returns a finding as odg-core stores one: its data with the severity
// its source reports, when it was discovered, and the processing time the policy allows
// for that severity.
func findingEnvelope(policy triage.Policy, finding *service.Finding) (findingEntry, error) {
	var data map[string]any
	if err := json.Unmarshal(finding.Finding.Data, &data); err != nil {
		return findingEntry{}, fmt.Errorf("data of finding %d: %w", finding.Finding.ID, err)
	}
	if data == nil {
		data = map[string]any{}
	}
	data["severity"] = finding.Severity
	document, err := json.Marshal(data, ocmruntime.JSONOptions)
	if err != nil {
		return findingEntry{}, err
	}
	artefact := legacymodel.ArtefactOf(&finding.Resource)
	artefact.ComponentVersion = nil
	envelope := legacymodel.ArtefactMetadata{
		Artefact: artefact,
		Tenant:   finding.Tenant,
		Meta: legacymodel.Metadata{
			Datasource: finding.Finding.Datasource, Type: string(finding.Finding.Type),
			CreationDate: formatTime(finding.Finding.FirstSeenAt), LastUpdate: formatTime(finding.Finding.LastSeenAt),
			Responsibles: jsonNull,
		},
		Data:          document,
		DiscoveryDate: formatDate(finding.DiscoveredAt),
	}
	if config, ok := policy.Config(finding.Finding.Type); ok {
		if categorisation, ok := config.CategorisationByID(finding.Severity); ok {
			envelope.AllowedProcessingTime = orNull(categorisation.AllowedProcessingTime.String())
		}
	}
	return findingEntry{ArtefactMetadata: envelope, resourceID: finding.ResourceID}, nil
}

// scanInfoEntries returns, for every resource and every scanner that scanned its
// artifact successfully, the scan information odg-core keeps for a scan: when it was,
// and the details of that scan as its data.
func (a *API) scanInfoEntries(ctx context.Context, p auth.Principal, resources []store.TrackedResource, datasources []string) ([]any, error) {
	// details holds the details of the last succeeded scan per artifact and scanner.
	type scanKey struct {
		digest, scanner string
	}
	details := map[scanKey]jsontext.Value{}
	read := map[string]bool{}
	var entries []any
	for i := range resources {
		resource := &resources[i]
		for j := range resource.LastScans {
			last := &resource.LastScans[j]
			if last.SucceededAt == nil || (len(datasources) > 0 && !slices.Contains(datasources, last.Scanner)) {
				continue
			}
			if !read[resource.Digest] {
				read[resource.Digest] = true
				scans, _, err := a.services.Scans.List(ctx, p, service.ScanFilter{Digest: resource.Digest}, store.Page{Size: store.MaxPageSize})
				if err != nil {
					return nil, err
				}
				// Newest first: the first succeeded scan of a scanner is its last.
				for k := range scans {
					key := scanKey{resource.Digest, scans[k].Scanner}
					if _, seen := details[key]; !seen && scans[k].Status == store.ScanSucceeded {
						details[key] = scans[k].Details
					}
				}
			}
			data := details[scanKey{resource.Digest, last.Scanner}]
			if isNull(data) {
				data = jsontext.Value("{}")
			}
			entries = append(entries, legacymodel.ArtefactMetadata{
				Artefact: legacymodel.ArtefactOf(&resource.Resource.Resource),
				Tenant:   resource.Tenant,
				Meta: legacymodel.Metadata{
					Datasource: last.Scanner, Type: legacymodel.TypeArtefactScanInfo,
					CreationDate: formatTime(*last.SucceededAt), LastUpdate: formatTime(*last.SucceededAt),
					Responsibles: jsonNull,
				},
				Data: data,
			})
		}
	}
	return entries, nil
}

// rescoringEntries returns the rescorings in force the principal sees, for the given
// referenced types, the most specific scope first and within a scope the newest first:
// the order in which they decide. With artefacts they are those that apply to a usage
// the artefacts select, or to an artefact as the request names it.
//
// A rescoring applies to a usage when its scope does and it is of no tenant or of the
// tenant of the usage: a rescoring of one tenant is never listed for the usage another
// tenant has of the same artefact. An artefact as the request names it is no usage and
// has no tenant: rescorings of no tenant apply to it, and those of the tenant the
// request names.
func (a *API) rescoringEntries(
	ctx context.Context, in *request, ids []legacymodel.ComponentArtefactID, resources []store.TrackedResource, referencedTypes []string,
) ([]any, error) {
	filter := service.RescoringFilter{}
	for _, referenced := range referencedTypes {
		filter.FindingTypes = append(filter.FindingTypes, scan.FindingType(referenced))
	}
	rescorings, err := a.listRescorings(ctx, in.principal, filter)
	if err != nil {
		return nil, err
	}
	if len(ids) > 0 {
		named := make([]scan.Resource, 0, len(ids))
		for i := range ids {
			selector, err := selectorOf(&ids[i])
			if err != nil {
				return nil, badRequestf("entries[%d]: %v", i, err)
			}
			named = append(named, selector)
		}
		rescorings = slices.DeleteFunc(rescorings, func(rescoring store.Rescoring) bool {
			if slices.ContainsFunc(resources, func(usage store.TrackedResource) bool {
				return (rescoring.Tenant == "" || rescoring.Tenant == usage.Tenant) && rescoring.Scope.Applies(usage.Resource.Resource)
			}) {
				return false
			}
			if rescoring.Tenant != "" && (in.tenant == nil || *in.tenant != rescoring.Tenant) {
				return true
			}
			return !slices.ContainsFunc(named, rescoring.Scope.Applies)
		})
	}
	slices.SortStableFunc(rescorings, func(x, y store.Rescoring) int {
		return cmp.Or(
			cmp.Compare(triage.Rank(y.Scope.Scope), triage.Rank(x.Scope.Scope)),
			y.CreatedAt.Compare(x.CreatedAt),
		)
	})
	entries := make([]any, 0, len(rescorings))
	for i := range rescorings {
		envelope, err := rescoringEnvelope(&rescorings[i])
		if err != nil {
			return nil, err
		}
		entries = append(entries, envelope.ArtefactMetadata)
	}
	return entries, nil
}

// listRescorings returns every rescoring in force the principal sees that the filter
// selects, newest first.
func (a *API) listRescorings(ctx context.Context, p auth.Principal, filter service.RescoringFilter) ([]store.Rescoring, error) {
	var all []store.Rescoring
	page := store.Page{Size: store.MaxPageSize}
	for {
		rescorings, next, err := a.services.Rescorings.List(ctx, p, filter, page)
		if err != nil {
			return nil, err
		}
		all = append(all, rescorings...)
		if next == "" {
			return all, nil
		}
		page.Token = next
	}
}

// rescoringData is odg-core's CustomRescoring, the data of a rescoring entry, with two
// members odg-core does not have: why the findings do not affect the artefact
// (justification, null when the rescoring gives none) and how the decision came in
// (origin: manual or vex), as the rescorings of /api/v2 say them. A client of odg-core
// does not know them and reads the entry as before; the entries it sends are read
// without them.
type rescoringData struct {
	Finding               jsontext.Value `json:"finding"`
	ReferencedType        string         `json:"referenced_type"`
	Severity              string         `json:"severity"`
	User                  jsontext.Value `json:"user"`
	MatchingRules         []string       `json:"matching_rules"`
	Comment               *string        `json:"comment"`
	AllowedProcessingTime *string        `json:"allowed_processing_time"`
	DueDate               *string        `json:"due_date"`
	Justification         *string        `json:"justification"`
	Origin                string         `json:"origin"`
}

// rescoringEnvelope returns a rescoring as odg-core stores one. Its scope is said by the
// coordinates of the artefact that are null. The artefact type and the datasource are
// not kept by the new model: the type is null and the datasource the dashboard's.
func rescoringEnvelope(rescoring *store.Rescoring) (identifiedMetadata, error) {
	scope := rescoring.Scope
	extra := map[string]string{}
	for name, attribute := range rescoring.ExtraIdentity {
		extra[name] = attribute
	}
	user, err := legacyUser(rescoring.Author)
	if err != nil {
		return identifiedMetadata{}, fmt.Errorf("author of rescoring %s: %w", rescoring.ID, err)
	}
	rules := rescoring.MatchingRules
	if rules == nil {
		rules = []string{}
	}
	data := rescoringData{
		Finding: rescoring.Selector, ReferencedType: string(rescoring.FindingType), Severity: rescoring.Severity,
		User: user, MatchingRules: rules, Comment: orNull(rescoring.Comment),
		Justification: orNull(string(rescoring.Justification)), Origin: rescoring.Origin,
	}
	if isNull(data.Finding) {
		data.Finding = jsontext.Value("{}")
	}
	if rescoring.AllowedProcessingTime != nil {
		data.AllowedProcessingTime = orNull(triage.APTSeconds(int64(rescoring.AllowedProcessingTime.Seconds())).String())
	}
	if rescoring.DueDate != nil {
		data.DueDate = formatDate(*rescoring.DueDate)
	}
	document, err := json.Marshal(data, ocmruntime.JSONOptions)
	if err != nil {
		return identifiedMetadata{}, err
	}
	return identifiedMetadata{
		ID: rescoring.ID,
		ArtefactMetadata: legacymodel.ArtefactMetadata{
			Tenant: rescoring.Tenant,
			Artefact: legacymodel.ComponentArtefactID{
				ComponentName:    orNull(scope.ComponentName),
				ComponentVersion: orNull(scope.ComponentVersion),
				ArtefactKind:     orNull(scope.Kind),
				Artefact: &legacymodel.LocalArtefactID{
					Name: orNull(scope.ResourceName), Version: orNull(scope.ResourceVersion), ExtraID: extra,
				},
				References: []legacymodel.ComponentArtefactID{},
			},
			Meta: legacymodel.Metadata{
				Datasource: datasourceDashboard, Type: legacymodel.TypeRescoring,
				CreationDate: formatTime(rescoring.CreatedAt), LastUpdate: formatTime(rescoring.CreatedAt),
				Responsibles: jsonNull,
			},
			Data: document,
		},
	}, nil
}

// legacyUser returns the author of a rescoring as odg-core's User: an object with a
// username and a type. An author that is such an object already, as an import keeps it,
// is returned as it is.
func legacyUser(author jsontext.Value) (jsontext.Value, error) {
	var members map[string]any
	if !isNull(author) {
		if err := json.Unmarshal(author, &members); err != nil {
			return nil, err
		}
	}
	if _, ok := members["username"].(string); ok {
		return author, nil
	}
	user := map[string]any{"username": "", "type": "user"}
	for _, member := range []string{"display_name", "email", "subject", "id"} {
		if name, _ := members[member].(string); name != "" {
			user["username"] = name
			break
		}
	}
	if issuer, _ := members["issuer"].(string); issuer != "" {
		user["type"], user["issuer"] = "oidc-user", issuer
	}
	return json.Marshal(user, ocmruntime.JSONOptions)
}

// uploadedEntries returns the entries of other datatypes the service keeps as they are,
// uploaded or imported. They belong to no tenant: a principal that does not see the
// empty tenant sees none.
func (a *API) uploadedEntries(
	ctx context.Context, p auth.Principal, filter store.LegacyMetadataFilter, ids []legacymodel.ComponentArtefactID,
) ([]any, error) {
	if !p.Scope(readRoles...).Matches("") {
		return nil, nil
	}
	for i := range ids {
		id := &ids[i]
		local := id.Local()
		artefact := store.LegacyArtefact{
			ComponentName: value(id.ComponentName), ComponentVersion: value(id.ComponentVersion), ArtefactKind: value(id.ArtefactKind),
			ArtefactName: value(local.Name), ArtefactVersion: value(local.Version), ArtefactType: value(local.Type),
		}
		if len(local.ExtraID) > 0 {
			key := scan.NormaliseExtraIdentity(local.ExtraID, false)
			artefact.ExtraIdentityKey = &key
		}
		filter.Artefacts = append(filter.Artefacts, artefact)
	}
	var entries []any
	page := store.Page{Size: store.MaxPageSize}
	for {
		stored, next, err := a.store.ListLegacyMetadata(ctx, filter, page)
		if err != nil {
			return nil, err
		}
		for i := range stored {
			envelope, err := legacymodel.StoredEnvelope(stored[i].Artefact, stored[i].Meta, stored[i].Data)
			if err != nil {
				return nil, fmt.Errorf("kept entry %s: %w", stored[i].ID, err)
			}
			entries = append(entries, envelope)
		}
		if next == "" {
			return entries, nil
		}
		page.Token = next
	}
}
