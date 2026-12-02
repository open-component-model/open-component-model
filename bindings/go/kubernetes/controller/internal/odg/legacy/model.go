package legacy

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"time"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/importer/legacymodel"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
)

// The envelope of odg-core, its artefact ids, the datatypes and what an entry is in the
// model of the service are those of the package legacymodel, which the import of an
// odg-core database maps with as well: an envelope a client uploads and a row that was
// imported are the same entry by the same rules. This file holds what only the routes
// need: an artefact id used as a filter, and the forms of what is answered.

// datasourceDashboard is the datasource odg-core's dashboard gives the rescorings it
// creates. The new model keeps no datasource with a rescoring.
const datasourceDashboard = "delivery-dashboard"

// kindArtefact is the artefact kind of odg-core that names no kind in particular.
const kindArtefact = "artefact"

// identifiedMetadata is an envelope with the id of what it describes, as odg-core adds
// it to the rescorings of a proposal.
type identifiedMetadata struct {
	legacymodel.ArtefactMetadata

	ID string `json:"id"`
}

// jsonNull is the document of a member that has no value.
var jsonNull = jsontext.Value("null")

// isNull reports whether a document is absent or null.
func isNull(value jsontext.Value) bool {
	return len(value) == 0 || value.Kind() == 'n'
}

// marshal returns a value as a JSON document.
func marshal(v any) (jsontext.Value, error) {
	return json.Marshal(v, ocmruntime.JSONOptions)
}

// decodeEntries reads the envelopes of a request body {"entries": [...]}. An envelope
// may name the tenant it is about; one that names another tenant than the request does
// with its parameter is refused.
func decodeEntries(in *request) ([]legacymodel.Envelope, error) {
	var body struct {
		Entries []jsontext.Value `json:"entries"`
	}
	if err := in.decode(&body); err != nil {
		return nil, err
	}
	now := time.Now()
	entries := make([]legacymodel.Envelope, 0, len(body.Entries))
	for i, document := range body.Entries {
		decoded, err := legacymodel.ReadEnvelope(document, now)
		if err != nil {
			return nil, badRequestf("entries[%d]: %v", i, err)
		}
		switch {
		case decoded.Tenant == nil:
			decoded.Tenant = in.tenant
		case in.tenant != nil && *in.tenant != *decoded.Tenant:
			return nil, badRequestf("entries[%d]: the entry names tenant %q, the parameter %s names %q", i, *decoded.Tenant, tenantParam, *in.tenant)
		default:
			if err := validTenant(*decoded.Tenant); err != nil {
				return nil, badRequestf("entries[%d]: %v", i, err)
			}
		}
		entries = append(entries, decoded)
	}
	return entries, nil
}

// value returns what a pointer points to, the zero value for nil.
func value[T any](p *T) T {
	if p == nil {
		var zero T
		return zero
	}
	return *p
}

// orNull returns a pointer to s, nil for the empty string: the member is then null.
func orNull(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// kindOf returns the kind of an id used as a filter, as the new model names it: empty
// for an id that names none, or the kind "artefact" of odg-core, which stands for no
// kind in particular.
func kindOf(id *legacymodel.ComponentArtefactID) (string, error) {
	kind := value(id.ArtefactKind)
	switch {
	case kind == "" || kind == kindArtefact:
		return "", nil
	case scan.ValidKind(kind):
		return kind, nil
	}
	return "", fmt.Errorf("artefact_kind %q is not one of artefact, resource, runtime and source", kind)
}

// selectorOf returns an id as a selector of resources of the new model. Members the id
// does not name are empty and do not narrow.
func selectorOf(id *legacymodel.ComponentArtefactID) (scan.Resource, error) {
	kind, err := kindOf(id)
	if err != nil {
		return scan.Resource{}, err
	}
	local := id.Local()
	resource := scan.Resource{
		ComponentName:    value(id.ComponentName),
		ComponentVersion: value(id.ComponentVersion),
		Kind:             kind,
		Name:             value(local.Name),
		Version:          value(local.Version),
		Type:             value(local.Type),
	}
	if len(local.ExtraID) > 0 {
		resource.ExtraIdentity = local.ExtraID
	}
	return resource, nil
}

// selects reports whether an id, used as a filter, selects a resource: the resource
// equals the id in every member the id names. The extra identity is compared without
// its version, as odg-core compares it for everything that is kept across versions.
func selects(id *legacymodel.ComponentArtefactID, resource *scan.Resource) bool {
	kind, err := kindOf(id)
	if err != nil {
		return false
	}
	local := id.Local()
	matches := func(wanted, actual string) bool { return wanted == "" || wanted == actual }
	switch {
	case !matches(value(id.ComponentName), resource.ComponentName),
		!matches(value(id.ComponentVersion), resource.ComponentVersion),
		!matches(kind, resource.EffectiveKind()),
		!matches(value(local.Name), resource.Name),
		!matches(value(local.Version), resource.Version),
		!matches(value(local.Type), resource.Type):
		return false
	}
	if len(local.ExtraID) == 0 {
		return true
	}
	return scan.NormaliseExtraIdentity(local.ExtraID, true) == scan.NormaliseExtraIdentity(resource.ExtraIdentity, true)
}

// formatTime writes an instant the way every client of odg-core reads it.
func formatTime(t time.Time) *string {
	return new(legacymodel.FormatTime(t))
}

// formatDate writes a day.
func formatDate(t time.Time) *string {
	return new(t.UTC().Format(time.DateOnly))
}
