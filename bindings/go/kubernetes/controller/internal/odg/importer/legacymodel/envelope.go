package legacymodel

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"time"

	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
)

// The types of this file are the envelope of an artefact metadata entry as the HTTP API
// of odg-core reads and writes it. An envelope a client sends becomes an [Entry]
// ([ReadEnvelope]), which is the one thing everything else of this package maps: what a
// row of the legacy table is and what an uploaded envelope is, is decided by the same
// rules, and both get the same key.

// LocalArtefactID is odg-core's LocalArtefactId: an artefact within a component
// (src/odg/model.py:235). A member that is null was None in odg-core.
type LocalArtefactID struct {
	Name    *string           `json:"artefact_name"`
	Type    *string           `json:"artefact_type"`
	Version *string           `json:"artefact_version"`
	ExtraID map[string]string `json:"artefact_extra_id"`
}

// ComponentArtefactID is odg-core's ComponentArtefactId (src/odg/model.py:289).
type ComponentArtefactID struct {
	ComponentName    *string               `json:"component_name"`
	ComponentVersion *string               `json:"component_version"`
	Artefact         *LocalArtefactID      `json:"artefact"`
	ArtefactKind     *string               `json:"artefact_kind"`
	References       []ComponentArtefactID `json:"references"`
}

// Metadata is odg-core's Metadata: where an entry comes from and what it is
// (src/odg/model.py:368).
type Metadata struct {
	Datasource   string         `json:"datasource"`
	Type         string         `json:"type"`
	CreationDate *string        `json:"creation_date"`
	LastUpdate   *string        `json:"last_update"`
	Responsibles jsontext.Value `json:"responsibles"`
	AssigneeMode *string        `json:"assignee_mode"`
}

// ArtefactMetadata is odg-core's ArtefactMetadata, the envelope of every entry
// (src/odg/model.py:1826), with the one member the service adds: the tenant the entry
// belongs to. The empty tenant is that of what belongs to none.
type ArtefactMetadata struct {
	Artefact              ComponentArtefactID `json:"artefact"`
	Meta                  Metadata            `json:"meta"`
	Data                  jsontext.Value      `json:"data"`
	DiscoveryDate         *string             `json:"discovery_date"`
	AllowedProcessingTime *string             `json:"allowed_processing_time"`
	Tenant                string              `json:"tenant"`
}

// Local returns the artefact part of an id, an empty one when the id has none.
func (id *ComponentArtefactID) Local() LocalArtefactID {
	if id.Artefact == nil {
		return LocalArtefactID{}
	}
	return *id.Artefact
}

// Normalise gives an id the lists and objects odg-core writes where a client, or a row,
// left them out.
func (id *ComponentArtefactID) Normalise() {
	if id.References == nil {
		id.References = []ComponentArtefactID{}
	}
	for i := range id.References {
		id.References[i].Normalise()
	}
	if id.Artefact != nil && id.Artefact.ExtraID == nil {
		id.Artefact.ExtraID = map[string]string{}
	}
}

// ArtefactOf returns the id of a usage.
func ArtefactOf(resource *scan.Resource) ComponentArtefactID {
	extra := map[string]string{}
	maps.Copy(extra, resource.ExtraIdentity)
	kind := resource.EffectiveKind()
	return ComponentArtefactID{
		ComponentName:    optional(resource.ComponentName),
		ComponentVersion: optional(resource.ComponentVersion),
		ArtefactKind:     &kind,
		Artefact: &LocalArtefactID{
			Name:    optional(resource.Name),
			Type:    optional(resource.Type),
			Version: optional(resource.Version),
			ExtraID: extra,
		},
		References: []ComponentArtefactID{},
	}
}

// FormatTime writes an instant the way every client of odg-core reads it.
func FormatTime(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.999999Z07:00")
}

// rawEnvelope is an envelope as a client sends it. Its members are read one by one: a
// member the envelope does not have is an error, as it is in odg-core, while the
// artefact and the meta part may carry more than is read.
type rawEnvelope struct {
	Artefact              jsontext.Value `json:"artefact"`
	Meta                  jsontext.Value `json:"meta"`
	Data                  jsontext.Value `json:"data"`
	DiscoveryDate         *string        `json:"discovery_date"`
	AllowedProcessingTime jsontext.Value `json:"allowed_processing_time"`
	Tenant                *string        `json:"tenant"`
}

// Envelope is an envelope a client sent, read.
type Envelope struct {
	// Entry is the entry the envelope is: what a row of odg-core's table would hold of
	// it. Its ID is empty.
	Entry
	// Artefact is the artefact of the envelope as it was sent.
	Artefact ComponentArtefactID
	// Tenant is the tenant the envelope names, nil when it names none.
	Tenant *string
}

func isNull(value jsontext.Value) bool {
	return len(value) == 0 || value.Kind() == 'n'
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// ReadEnvelope reads one envelope a client sent. It has the members of odg-core's
// ArtefactMetadata and may name a tenant; any other member is an error. Artefact and
// meta are required, and of meta the datasource and the type.
//
// An entry that carries no creation date, or no last update, gets now, as odg-core
// gives every entry that is written (_fill_default_values, src/metadata.py:1534-1544):
// the meta part of the entry is the one the envelope has, with these two.
func ReadEnvelope(document jsontext.Value, now time.Time) (Envelope, error) {
	var raw rawEnvelope
	if err := json.Unmarshal(document, &raw, json.RejectUnknownMembers(true)); err != nil {
		return Envelope{}, fmt.Errorf("not an artefact metadata entry: %w", err)
	}
	if isNull(raw.Artefact) || isNull(raw.Meta) {
		return Envelope{}, errors.New("artefact and meta are required")
	}
	read := Envelope{Tenant: raw.Tenant}
	if err := json.Unmarshal(raw.Artefact, &read.Artefact); err != nil {
		return Envelope{}, fmt.Errorf("artefact: %w", err)
	}
	var meta Metadata
	if err := json.Unmarshal(raw.Meta, &meta); err != nil {
		return Envelope{}, fmt.Errorf("meta: %w", err)
	}
	if meta.Type == "" || meta.Datasource == "" {
		return Envelope{}, errors.New("meta.type and meta.datasource are required")
	}
	for _, instant := range []struct {
		name  string
		value **string
	}{{"creation_date", &meta.CreationDate}, {"last_update", &meta.LastUpdate}} {
		if deref(*instant.value) == "" {
			*instant.value = new(FormatTime(now))
			continue
		}
		if _, err := ParseTime(**instant.value); err != nil {
			return Envelope{}, fmt.Errorf("meta.%s: %w", instant.name, err)
		}
	}
	if isNull(meta.Responsibles) {
		meta.Responsibles = jsontext.Value("null")
	}
	metaDocument, err := json.Marshal(meta, ocmruntime.JSONOptions)
	if err != nil {
		return Envelope{}, fmt.Errorf("meta: %w", err)
	}

	local := read.Artefact.Local()
	entry := Entry{
		Type:             meta.Type,
		Datasource:       meta.Datasource,
		ComponentName:    deref(read.Artefact.ComponentName),
		ComponentVersion: deref(read.Artefact.ComponentVersion),
		ArtefactKind:     deref(read.Artefact.ArtefactKind),
		ArtefactName:     deref(local.Name),
		ArtefactVersion:  deref(local.Version),
		ArtefactType:     deref(local.Type),
		Meta:             metaDocument,
		Data:             raw.Data,
	}
	if len(local.ExtraID) > 0 {
		if entry.ExtraIdentity, err = json.Marshal(local.ExtraID, ocmruntime.JSONOptions); err != nil {
			return Envelope{}, fmt.Errorf("artefact_extra_id: %w", err)
		}
	}
	if isNull(entry.Data) {
		entry.Data = jsontext.Value("{}")
	}
	if entry.Data.Kind() == '{' {
		var data struct {
			ReferencedType any `json:"referenced_type"`
		}
		if err := json.Unmarshal(entry.Data, &data); err != nil {
			return Envelope{}, fmt.Errorf("data: %w", err)
		}
		entry.ReferencedType = text(data.ReferencedType)
	}
	if entry.CreationDate, err = ParseTime(*meta.CreationDate); err != nil {
		return Envelope{}, fmt.Errorf("meta.creation_date: %w", err)
	}
	if discovery := deref(raw.DiscoveryDate); discovery != "" {
		at, err := ParseTime(discovery)
		if err != nil {
			return Envelope{}, fmt.Errorf("discovery_date: %w", err)
		}
		entry.DiscoveryDate = time.Date(at.Year(), at.Month(), at.Day(), 0, 0, 0, 0, time.UTC)
	}
	if !isNull(raw.AllowedProcessingTime) && raw.AllowedProcessingTime.Kind() == '"' {
		if err := json.Unmarshal(raw.AllowedProcessingTime, &entry.AllowedProcessingTime); err != nil {
			return Envelope{}, fmt.Errorf("allowed_processing_time: %w", err)
		}
	}
	read.Entry = entry
	return read, nil
}

// StoredEnvelope returns an entry that is kept as it is in the envelope odg-core answers
// with: the artefact and the meta part as they are stored ([Entry.Artefact] and the
// meta of the entry, which is how an import and an upload store them), normalised, and
// the data. Such an entry belongs to no tenant.
func StoredEnvelope(artefact, meta, data jsontext.Value) (ArtefactMetadata, error) {
	var envelope ArtefactMetadata
	if err := json.Unmarshal(artefact, &envelope.Artefact); err != nil {
		return ArtefactMetadata{}, fmt.Errorf("artefact: %w", err)
	}
	if err := json.Unmarshal(meta, &envelope.Meta); err != nil {
		return ArtefactMetadata{}, fmt.Errorf("meta: %w", err)
	}
	envelope.Artefact.Normalise()
	if isNull(envelope.Meta.Responsibles) {
		envelope.Meta.Responsibles = jsontext.Value("null")
	}
	envelope.Data = data
	return envelope, nil
}
