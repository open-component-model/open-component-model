package legacy

import (
	"cmp"
	"maps"
	"net/http"
	"slices"
	"strconv"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/service"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// legacyDatasource is the datasource odg-core names in the compliance summary of a
// finding type (odg/model.py, Datatype.datasource). It is what an entry names when no
// configured scanner reports the type and no finding says where it comes from.
var legacyDatasource = map[scan.FindingType]string{
	triage.FindingTypeCodeQL:      "codeql",
	triage.FindingTypeCrypto:      "crypto",
	triage.FindingTypeDiki:        "diki",
	triage.FindingTypeFalco:       "falco",
	triage.FindingTypeGHAS:        "ghas",
	triage.FindingTypeInventory:   "inventory",
	triage.FindingTypeIP:          "blackduck",
	triage.FindingTypeKyverno:     "kyverno",
	triage.FindingTypeLicense:     "bdba",
	triage.FindingTypeMalware:     "clamav",
	triage.FindingTypeOSID:        "osid",
	triage.FindingTypeSAST:        "sast",
	scan.FindingTypeVulnerability: "bdba",
}

// summaryEntry is odg-core's ComplianceSummaryEntry.
type summaryEntry struct {
	Type           string `json:"type"`
	Source         string `json:"source"`
	Categorisation string `json:"categorisation"`
	Value          int    `json:"value"`
	ScanStatus     string `json:"scanStatus"`
}

// artefactSummary is odg-core's ArtefactComplianceSummary.
type artefactSummary struct {
	Artefact componentArtefactID `json:"artefact"`
	Entries  []summaryEntry      `json:"entries"`
}

// componentIdentity is the ComponentIdentity of the OCM library odg-core uses.
type componentIdentity struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// componentSummary is odg-core's ComponentComplianceSummary.
type componentSummary struct {
	ComponentID componentIdentity `json:"componentId"`
	Entries     []summaryEntry    `json:"entries"`
	Artefacts   []artefactSummary `json:"artefacts"`
}

// usageKey identifies a resource of a component version.
type usageKey struct {
	component, componentVersion, kind, name, version, resourceType, extraIdentity string
}

func usageKeyOf(resource *scan.Resource) usageKey {
	return usageKey{
		component: resource.ComponentName, componentVersion: resource.ComponentVersion, kind: resource.EffectiveKind(),
		name: resource.Name, version: resource.Version, resourceType: resource.Type,
		extraIdentity: scan.NormaliseExtraIdentity(resource.ExtraIdentity, false),
	}
}

// complianceSummary serves GET /components/compliance-summary (components.py, class
// ComplianceSummary; compliance_summary.py): for a component version and what it
// references, down to recursion_depth references, the worst effective categorisation
// per finding type of every artefact, and of the component as a whole.
//
// The artefacts are those of the descriptors. What the service knows about one is what
// service.Findings.Summary says; an artefact it does not track was never scanned.
// ocm_repo_url and profile are accepted and change nothing.
func (a *API) complianceSummary(r *http.Request, in *request) (answer, error) {
	ctx := r.Context()
	depth := -1
	if in.query.Has("recursion_depth") {
		parsed, err := strconv.Atoi(in.query.Get("recursion_depth"))
		if err != nil {
			return answer{}, badRequestf("The value of the recursion_depth parameter is not allowed: %s", in.query.Get("recursion_depth"))
		}
		depth = parsed
	}
	cv, err := a.componentVersionOf(ctx, in, true)
	if err != nil {
		return answer{}, err
	}

	var closure []*descriptor.Descriptor
	if depth == 0 {
		var root *descriptor.Descriptor
		if root, err = a.components.Descriptor(ctx, cv.repository, cv.name, cv.version); err == nil {
			closure = []*descriptor.Descriptor{root}
		}
	} else {
		closure, err = a.components.Closure(ctx, cv.repository, cv.name, cv.version)
	}
	if err != nil {
		if ctx.Err() != nil {
			return answer{}, err
		}
		return answer{}, failf(http.StatusUnprocessableEntity, "%v", err)
	}
	if depth > 0 {
		distances := depths(closure)
		kept := closure[:0:0]
		for i, desc := range closure {
			if distances[i] >= 0 && distances[i] <= depth {
				kept = append(kept, desc)
			}
		}
		closure = kept
	}

	versions := make([]store.ComponentVersion, 0, len(closure))
	for _, desc := range closure {
		versions = append(versions, store.ComponentVersion{Name: desc.Component.Name, Version: desc.Component.Version})
	}
	summaries, err := a.services.Findings.Summary(ctx, in.principal, versions)
	if err != nil {
		return answer{}, err
	}
	known := make(map[usageKey]*service.ResourceSummary, len(summaries))
	for i := range summaries {
		known[usageKeyOf(&summaries[i].Resource.Resource)] = &summaries[i]
	}
	policy, err := a.policy(ctx)
	if err != nil {
		return answer{}, err
	}
	sources, err := a.summarySources(r, in, policy)
	if err != nil {
		return answer{}, err
	}

	result := make([]componentSummary, 0, len(closure))
	for _, desc := range closure {
		summary := componentSummary{
			ComponentID: componentIdentity{Name: desc.Component.Name, Version: desc.Component.Version},
			Artefacts:   []artefactSummary{},
		}
		worst := map[string]summaryEntry{}
		for _, artefact := range artefactsOf(desc) {
			var entries []summaryEntry
			if tracked, ok := known[usageKeyOf(&artefact)]; ok {
				for _, e := range tracked.Entries {
					entry := summaryEntry{
						Type: string(e.Type), Source: e.Source, Categorisation: e.Categorisation, Value: e.Value, ScanStatus: e.ScanStatus,
					}
					if entry.Source == "" {
						entry.Source = sources[e.Type]
					}
					entries = append(entries, entry)
				}
			} else {
				entries = untracked(policy, &artefact, sources)
			}
			if len(entries) == 0 {
				// No finding type is assessed for the artefact: odg-core leaves it out.
				continue
			}
			summary.Artefacts = append(summary.Artefacts, artefactSummary{Artefact: artefactOf(&artefact), Entries: entries})
			for _, entry := range entries {
				if current, seen := worst[entry.Type]; !seen || entry.Value > current.Value {
					worst[entry.Type] = entry
				}
			}
		}
		summary.Entries = slices.SortedFunc(maps.Values(worst), func(x, y summaryEntry) int { return cmp.Compare(x.Type, y.Type) })
		if summary.Entries == nil {
			summary.Entries = []summaryEntry{}
		}
		result = append(result, summary)
	}
	return jsonAnswer(http.StatusOK, map[string]any{"complianceSummary": result})
}

// summarySources returns, per finding type of the policy, the datasource an entry names
// when no finding does: the first configured scanner that reports the type, else the
// datasource odg-core has for it.
func (a *API) summarySources(r *http.Request, in *request, policy triage.Policy) (map[scan.FindingType]string, error) {
	scanners, err := a.services.Scanners.List(r.Context(), in.principal)
	if err != nil {
		return nil, err
	}
	sources := make(map[scan.FindingType]string, len(policy.Findings))
	for i := range policy.Findings {
		findingType := policy.Findings[i].Type
		sources[findingType] = legacyDatasource[findingType]
		for _, scanner := range scanners {
			if slices.Contains(scanner.Status.Capabilities.FindingTypes, findingType) {
				sources[findingType] = scanner.Name
				break
			}
		}
	}
	return sources, nil
}

// untracked returns the entries of an artefact the service does not track: every finding
// type the policy assesses for it is unknown.
func untracked(policy triage.Policy, artefact *scan.Resource, sources map[scan.FindingType]string) []summaryEntry {
	var entries []summaryEntry
	for i := range policy.Findings {
		config := &policy.Findings[i]
		if !config.Matches(*artefact) {
			continue
		}
		entries = append(entries, summaryEntry{
			Type: string(config.Type), Source: sources[config.Type], Categorisation: service.SummaryUnknown,
			Value: service.SummaryUnknownValue, ScanStatus: service.ScanStatusNoData,
		})
	}
	slices.SortFunc(entries, func(x, y summaryEntry) int { return cmp.Compare(x.Type, y.Type) })
	return entries
}

// artefactsOf returns the artefacts of a component version: its resources, then its
// sources.
func artefactsOf(desc *descriptor.Descriptor) []scan.Resource {
	component := &desc.Component
	artefacts := make([]scan.Resource, 0, len(component.Resources)+len(component.Sources))
	for i := range component.Resources {
		artefact := scan.FromDescriptor(component.Name, component.Version, &component.Resources[i])
		artefact.Digest = ""
		artefacts = append(artefacts, artefact)
	}
	for i := range component.Sources {
		source := &component.Sources[i]
		artefact := scan.Resource{
			ComponentName: component.Name, ComponentVersion: component.Version, Kind: scan.KindSource,
			Name: source.Name, Version: source.Version, Type: source.Type,
		}
		for name, attribute := range source.ExtraIdentity {
			if name == "name" {
				continue
			}
			if artefact.ExtraIdentity == nil {
				artefact.ExtraIdentity = map[string]string{}
			}
			artefact.ExtraIdentity[name] = attribute
		}
		artefacts = append(artefacts, artefact)
	}
	return artefacts
}
