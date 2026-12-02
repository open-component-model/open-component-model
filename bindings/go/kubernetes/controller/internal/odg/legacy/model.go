package legacy

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
	"time"

	"ocm.software/open-component-model/bindings/go/scan"
)

// The datatypes of odg-core that are no finding types (odg/model.py, Datatype).
const (
	typeScanInfo           = "meta/artefact_scan_info"
	typeRescoring          = "rescorings"
	typeComplianceSnapshot = "compliance/snapshots"
	typeResponsibles       = "meta/responsibles"
	typeScannerWriteback   = "meta/scanner_writeback"
	typeStructureInfo      = "structure_info"
	typeCryptoAsset        = "crypto_asset"
	// findingPrefix starts the name of every finding type.
	findingPrefix = "finding/"
)

// datasourceDashboard is the datasource odg-core's dashboard gives the rescorings it
// creates. The new model keeps no datasource with a rescoring.
const datasourceDashboard = "delivery-dashboard"

// kindArtefact is the artefact kind of odg-core that names no kind in particular.
const kindArtefact = "artefact"

// isFindingType reports whether a datatype is a finding type.
func isFindingType(datatype string) bool {
	return strings.HasPrefix(datatype, findingPrefix)
}

// localArtefactID is odg-core's LocalArtefactId: an artefact within a component. A
// member that is null was None in odg-core.
type localArtefactID struct {
	Name    *string           `json:"artefact_name"`
	Type    *string           `json:"artefact_type"`
	Version *string           `json:"artefact_version"`
	ExtraID map[string]string `json:"artefact_extra_id"`
}

// componentArtefactID is odg-core's ComponentArtefactId.
type componentArtefactID struct {
	ComponentName    *string               `json:"component_name"`
	ComponentVersion *string               `json:"component_version"`
	Artefact         *localArtefactID      `json:"artefact"`
	ArtefactKind     *string               `json:"artefact_kind"`
	References       []componentArtefactID `json:"references"`
}

// metadata is odg-core's Metadata: where an entry comes from and what it is.
type metadata struct {
	Datasource   string         `json:"datasource"`
	Type         string         `json:"type"`
	CreationDate *string        `json:"creation_date"`
	LastUpdate   *string        `json:"last_update"`
	Responsibles jsontext.Value `json:"responsibles"`
	AssigneeMode *string        `json:"assignee_mode"`
}

// artefactMetadata is odg-core's ArtefactMetadata, the envelope of every entry.
type artefactMetadata struct {
	Artefact              componentArtefactID `json:"artefact"`
	Meta                  metadata            `json:"meta"`
	Data                  jsontext.Value      `json:"data"`
	DiscoveryDate         *string             `json:"discovery_date"`
	AllowedProcessingTime *string             `json:"allowed_processing_time"`
}

// identifiedMetadata is an envelope with the id of what it describes, as odg-core adds
// it to the rescorings of a proposal.
type identifiedMetadata struct {
	artefactMetadata

	ID string `json:"id"`
}

// rawMetadata is an envelope as a client sends it. Its members are read one by one: a
// member the envelope does not have is an error, as it is in odg-core, while the
// artefact and the meta part may carry more than is read.
type rawMetadata struct {
	Artefact              jsontext.Value `json:"artefact"`
	Meta                  jsontext.Value `json:"meta"`
	Data                  jsontext.Value `json:"data"`
	DiscoveryDate         *string        `json:"discovery_date"`
	AllowedProcessingTime jsontext.Value `json:"allowed_processing_time"`
}

// jsonNull is the document of a member that has no value.
var jsonNull = jsontext.Value("null")

// isNull reports whether a document is absent or null.
func isNull(value jsontext.Value) bool {
	return len(value) == 0 || value.Kind() == 'n'
}

// entry is an uploaded envelope that was read.
type entry struct {
	artefact componentArtefactID
	meta     metadata
	// data is the data member, an object for every datatype this package looks into.
	data jsontext.Value
	// discoveryDate is the zero time when the entry has none.
	discoveryDate time.Time
}

// decodeEntries reads the envelopes of a request body {"entries": [...]}.
func decodeEntries(in *request) ([]entry, error) {
	var body struct {
		Entries []jsontext.Value `json:"entries"`
	}
	if err := in.decode(&body); err != nil {
		return nil, err
	}
	entries := make([]entry, 0, len(body.Entries))
	for i, document := range body.Entries {
		decoded, err := decodeEntry(document)
		if err != nil {
			return nil, badRequestf("entries[%d]: %v", i, err)
		}
		entries = append(entries, decoded)
	}
	return entries, nil
}

// decodeEntry reads one envelope.
func decodeEntry(document jsontext.Value) (entry, error) {
	var raw rawMetadata
	if err := json.Unmarshal(document, &raw, json.RejectUnknownMembers(true)); err != nil {
		return entry{}, fmt.Errorf("not an artefact metadata entry: %w", err)
	}
	if isNull(raw.Artefact) || isNull(raw.Meta) {
		return entry{}, fmt.Errorf("artefact and meta are required")
	}
	decoded := entry{data: raw.Data}
	if err := json.Unmarshal(raw.Artefact, &decoded.artefact); err != nil {
		return entry{}, fmt.Errorf("artefact: %w", err)
	}
	if err := json.Unmarshal(raw.Meta, &decoded.meta); err != nil {
		return entry{}, fmt.Errorf("meta: %w", err)
	}
	if decoded.meta.Type == "" || decoded.meta.Datasource == "" {
		return entry{}, fmt.Errorf("meta.type and meta.datasource are required")
	}
	if isNull(decoded.data) {
		decoded.data = jsontext.Value("{}")
	}
	if raw.DiscoveryDate != nil && *raw.DiscoveryDate != "" {
		date, err := parseTime(*raw.DiscoveryDate)
		if err != nil {
			return entry{}, fmt.Errorf("discovery_date: %w", err)
		}
		decoded.discoveryDate = dateOf(date)
	}
	return decoded, nil
}

// object returns the data of an entry as an object.
func (e *entry) object() (map[string]any, error) {
	var data map[string]any
	if err := json.Unmarshal(e.data, &data); err != nil || data == nil {
		return nil, fmt.Errorf("data of an entry of type %s must be an object", e.meta.Type)
	}
	return data, nil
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

// local returns the artefact part of an id, an empty one when the id has none.
func (id *componentArtefactID) local() localArtefactID {
	if id.Artefact == nil {
		return localArtefactID{}
	}
	return *id.Artefact
}

// kind returns the kind of an id as the new model names it: empty for an id that names
// none, or the kind "artefact" of odg-core, which stands for no kind in particular.
func (id *componentArtefactID) kind() (string, error) {
	kind := value(id.ArtefactKind)
	switch {
	case kind == "" || kind == kindArtefact:
		return "", nil
	case scan.ValidKind(kind):
		return kind, nil
	}
	return "", fmt.Errorf("artefact_kind %q is not one of artefact, resource, runtime and source", kind)
}

// resource returns the id as a resource of the new model. Members the id does not name
// are empty.
func (id *componentArtefactID) resource() (scan.Resource, error) {
	kind, err := id.kind()
	if err != nil {
		return scan.Resource{}, err
	}
	local := id.local()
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
func (id *componentArtefactID) selects(resource *scan.Resource) bool {
	kind, err := id.kind()
	if err != nil {
		return false
	}
	local := id.local()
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

// artefactOf returns the id of a resource of the new model.
func artefactOf(resource *scan.Resource) componentArtefactID {
	extra := map[string]string{}
	for name, attribute := range resource.ExtraIdentity {
		extra[name] = attribute
	}
	kind := resource.EffectiveKind()
	return componentArtefactID{
		ComponentName:    orNull(resource.ComponentName),
		ComponentVersion: orNull(resource.ComponentVersion),
		ArtefactKind:     &kind,
		Artefact: &localArtefactID{
			Name:    orNull(resource.Name),
			Type:    orNull(resource.Type),
			Version: orNull(resource.Version),
			ExtraID: extra,
		},
		References: []componentArtefactID{},
	}
}

// The forms of an instant Python's datetime.isoformat writes and fromisoformat reads.
// One without offset is UTC, as odg-core's normalise_date reads it.
var timeLayouts = []string{
	time.RFC3339Nano,
	"2006-01-02T15:04:05.999999999",
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05.999999999",
	time.DateOnly,
}

// parseTime reads an instant or a date.
func parseTime(s string) (time.Time, error) {
	for _, layout := range timeLayouts {
		if t, err := time.ParseInLocation(layout, s, time.UTC); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("%q is neither an ISO 8601 instant nor a date", s)
}

// dateOf returns the day of an instant, as a time at its start in UTC.
func dateOf(t time.Time) time.Time {
	year, month, day := t.UTC().Date()
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
}

// formatTime writes an instant the way every client of odg-core reads it.
func formatTime(t time.Time) *string {
	s := t.UTC().Format("2006-01-02T15:04:05.999999Z07:00")
	return &s
}

// formatDate writes a day.
func formatDate(t time.Time) *string {
	s := t.UTC().Format(time.DateOnly)
	return &s
}
