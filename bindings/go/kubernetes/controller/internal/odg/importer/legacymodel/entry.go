package legacymodel

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// Datatypes of odg-core that are mapped by name (src/odg/model.py:32-60). Every type
// that starts with FindingPrefix is a finding.
const (
	TypeArtefactScanInfo    = "meta/artefact_scan_info"
	TypeComplianceSnapshots = "compliance/snapshots"
	TypeRescoring           = "rescorings"
	TypeResponsibles        = "meta/responsibles"
	TypeScannerWriteback    = "meta/scanner_writeback"
	TypeStructureInfo       = "structure_info"
	TypeCryptoAsset         = "crypto_asset"

	FindingPrefix = "finding/"
)

// kindArtefact is the artefact kind of odg-core that names no kind in particular
// (src/odg/model.py:277-281).
const kindArtefact = "artefact"

// Reasons an entry is not mapped.
const (
	ReasonUnknownKind      = "unknown artefact kind"
	ReasonExtraIdentity    = "invalid extra identity"
	ReasonData             = "data is not a JSON object"
	ReasonNoDatasource     = "no datasource"
	ReasonNotCategorisable = "cannot be categorised by any policy"
	ReasonFinding          = "invalid finding data"
	ReasonNoTimestamp      = "no timestamp"
	ReasonNoReferencedType = "no referenced type"
	ReasonNoSeverity       = "no severity"
	ReasonSelector         = "invalid finding selector"
	ReasonScope            = "invalid scope"
	ReasonProcessingTime   = "invalid allowed processing time"
	ReasonDueDate          = "invalid due date"
	ReasonNUL              = "text with a NUL character"
)

// SkipError says why an entry cannot be mapped.
type SkipError struct {
	// Reason is one of the Reason constants.
	Reason string
	// Detail says what exactly is wrong with the entry; it may be nil.
	Detail error
}

func (s *SkipError) Error() string {
	if s.Detail == nil {
		return s.Reason
	}
	return s.Reason + ": " + s.Detail.Error()
}

func (s *SkipError) Unwrap() error { return s.Detail }

func skipped(reason string, detail error) error {
	return &SkipError{Reason: reason, Detail: detail}
}

// Storable refuses an entry one of whose JSON documents holds a NUL character in a
// text or a name. odg-core keeps them in columns of type json, which can; the service
// keeps JSON in columns of type jsonb, which cannot.
func (e *Entry) Storable() error {
	for _, document := range []jsontext.Value{e.ExtraIdentity, e.Meta, e.Data} {
		// Written as an escape, or it could not be in a column of PostgreSQL at all.
		if !bytes.Contains(document, []byte(`\u0000`)) {
			continue
		}
		var value any
		if err := json.Unmarshal(document, &value); err == nil && holdsNUL(value) {
			return skipped(ReasonNUL, nil)
		}
	}
	return nil
}

func holdsNUL(value any) bool {
	switch value := value.(type) {
	case string:
		return strings.ContainsRune(value, 0)
	case []any:
		return slices.ContainsFunc(value, holdsNUL)
	case map[string]any:
		for name, member := range value {
			if strings.ContainsRune(name, 0) || holdsNUL(member) {
				return true
			}
		}
	}
	return false
}

// IsFinding reports whether a datatype of odg-core is a finding type.
func IsFinding(datatype string) bool {
	return strings.HasPrefix(datatype, FindingPrefix)
}

// Entry is one artefact metadata entry of odg-core: a row of its table
// artefact_metadata (src/deliverydb/model.py:18-62). A text column that is NULL is the
// empty string here: odg-core treats both as "not given".
type Entry struct {
	// ID is the primary key of the row.
	ID string
	// Type is the datatype (meta.type), Datasource who wrote the entry (meta.datasource).
	Type       string
	Datasource string

	ComponentName    string
	ComponentVersion string
	// ArtefactKind is resource, source, runtime, or artefact for no kind in particular.
	ArtefactKind    string
	ArtefactName    string
	ArtefactVersion string
	ArtefactType    string
	// ExtraIdentity is the column artefact_extra_id: a JSON object of strings, or null.
	ExtraIdentity jsontext.Value
	// ReferencedType is the datatype the entry is about, for entries about other entries.
	ReferencedType string

	Meta jsontext.Value
	Data jsontext.Value

	// CreationDate is the column creation_date, the zero time when it is NULL.
	CreationDate time.Time
	// DiscoveryDate is the column discovery_date, the zero time when it is NULL.
	DiscoveryDate time.Time
	// AllowedProcessingTime is the column of that name: what a finding was allowed when
	// it was written, as "<seconds>s".
	AllowedProcessingTime string
}

// ExtraID returns the extra identity of the artefact, nil when it has none.
func (e *Entry) ExtraID() (map[string]string, error) {
	if len(e.ExtraIdentity) == 0 || e.ExtraIdentity.Kind() == 'n' {
		return nil, nil
	}
	var extra map[string]string
	if err := json.Unmarshal(e.ExtraIdentity, &extra); err != nil {
		return nil, skipped(ReasonExtraIdentity, err)
	}
	if len(extra) == 0 {
		return nil, nil
	}
	return extra, nil
}

// kind maps the artefact kind of odg-core. Without a kind, and with the kind that names
// none, an artefact is a resource, as a resource without kind is everywhere in the
// service.
func (e *Entry) kind() (string, error) {
	switch e.ArtefactKind {
	case "", kindArtefact, scan.KindResource:
		return scan.KindResource, nil
	case scan.KindSource, scan.KindRuntime:
		return e.ArtefactKind, nil
	default:
		return "", skipped(ReasonUnknownKind, fmt.Errorf("%q", e.ArtefactKind))
	}
}

// Resource returns the usage the entry is about. Coordinates the entry does not have
// are empty.
func (e *Entry) Resource() (scan.Resource, error) {
	kind, err := e.kind()
	if err != nil {
		return scan.Resource{}, err
	}
	extra, err := e.ExtraID()
	if err != nil {
		return scan.Resource{}, err
	}
	return scan.Resource{
		ComponentName:    e.ComponentName,
		ComponentVersion: e.ComponentVersion,
		Name:             e.ArtefactName,
		Version:          e.ArtefactVersion,
		Type:             e.ArtefactType,
		ExtraIdentity:    extra,
		Kind:             kind,
	}, nil
}

// Scope returns how widely the entry applies, by the coordinates it lacks
// (ArtefactMetadata.specificity, src/odg/model.py:1881-1897): without a component name
// everywhere, without an artefact name in the component, without an artefact version in
// every version of the artefact, and else in the one usage.
func (e *Entry) Scope() triage.Scope {
	switch {
	case e.ComponentName == "":
		return triage.ScopeGlobal
	case e.ArtefactName == "":
		return triage.ScopeComponent
	case e.ArtefactVersion == "":
		return triage.ScopeArtefact
	default:
		return triage.ScopeSingle
	}
}

// DataObject returns the data of the entry as a JSON object.
func (e *Entry) DataObject() (map[string]any, error) {
	if len(e.Data) == 0 || e.Data.Kind() != '{' {
		return nil, skipped(ReasonData, nil)
	}
	var data map[string]any
	if err := json.Unmarshal(e.Data, &data); err != nil {
		return nil, skipped(ReasonData, err)
	}
	return data, nil
}

// meta is what is read of the member meta of an entry (Metadata, src/odg/model.py:367-374).
type meta struct {
	CreationDate any `json:"creation_date"`
	LastUpdate   any `json:"last_update"`
}

func (e *Entry) meta() meta {
	var m meta
	if len(e.Meta) > 0 && e.Meta.Kind() == '{' {
		// A meta that cannot be read gives no times; the columns still do.
		_ = json.Unmarshal(e.Meta, &m)
	}
	return m
}

// timeLayouts are the forms datetime.isoformat() of Python writes, with and without
// offset, and a plain date.
var timeLayouts = []string{
	"2006-01-02T15:04:05Z07:00",
	"2006-01-02T15:04:05",
	"2006-01-02 15:04:05Z07:00",
	"2006-01-02 15:04:05",
	time.DateOnly,
}

// ParseTime reads a time as odg-core wrote it. A time without offset is UTC
// (normalise_date, src/util.py:282-299).
func ParseTime(s string) (time.Time, error) {
	for _, layout := range timeLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("%q is not a time", s)
}

func timeOf(value any) time.Time {
	text, ok := value.(string)
	if !ok || text == "" {
		return time.Time{}
	}
	t, err := ParseTime(text)
	if err != nil {
		return time.Time{}
	}
	return t
}

// Created returns when the entry was created: the column creation_date, which odg-core
// fills from meta.creation_date (src/deliverydb/util.py:58), else that member. The zero
// time when the entry has neither.
func (e *Entry) Created() time.Time {
	if !e.CreationDate.IsZero() {
		return e.CreationDate.UTC()
	}
	return timeOf(e.meta().CreationDate)
}

// Updated returns when the entry was last written: meta.last_update, and the creation
// time when it has none or one before its creation.
func (e *Entry) Updated() time.Time {
	created := e.Created()
	if updated := timeOf(e.meta().LastUpdate); updated.After(created) {
		return updated
	}
	return created
}

// Finding is a finding entry in the model of the service.
type Finding struct {
	// Resource is the usage the finding was reported for.
	Resource   scan.Resource
	Datasource string
	// Finding is the type and the data as odg-core stored it, with its severity.
	triage.Finding
	// Key is the key of the finding (triage.ObservationKey).
	Key string
	// FirstSeenAt and LastSeenAt are when the entry was created and last written.
	FirstSeenAt time.Time
	LastSeenAt  time.Time
	// DiscoveredAt is the discovery date of the entry, else the day it was created.
	DiscoveredAt time.Time
}

// Finding maps an entry of a finding type. The data is kept as it is, severity included:
// a finding without score, and every finding that is no vulnerability, is categorised by
// it. An entry no policy can ever categorise (triage.Observe) is refused with the reason
// ReasonNotCategorisable.
func (e *Entry) Finding() (Finding, error) {
	if !IsFinding(e.Type) {
		return Finding{}, fmt.Errorf("entry of type %q is not a finding", e.Type)
	}
	if err := e.Storable(); err != nil {
		return Finding{}, err
	}
	resource, err := e.Resource()
	if err != nil {
		return Finding{}, err
	}
	if e.Datasource == "" {
		return Finding{}, skipped(ReasonNoDatasource, nil)
	}
	data, err := e.DataObject()
	if err != nil {
		return Finding{}, err
	}
	finding := triage.Finding{Type: scan.FindingType(e.Type), Data: data}
	observation, ok, err := triage.Observe(finding)
	if err != nil {
		return Finding{}, skipped(ReasonFinding, err)
	}
	if !ok {
		return Finding{}, skipped(ReasonNotCategorisable, nil)
	}
	// What the store derives from the data beside the key must be derivable as well.
	if _, err := triage.FindingSubject(finding.Type, data); err != nil {
		return Finding{}, skipped(ReasonFinding, err)
	}
	if _, err := triage.LineageSubject(finding.Type, data); err != nil {
		return Finding{}, skipped(ReasonFinding, err)
	}

	created := e.Created()
	discovered := e.DiscoveryDate
	if discovered.IsZero() && !created.IsZero() {
		discovered = time.Date(created.Year(), created.Month(), created.Day(), 0, 0, 0, 0, time.UTC)
	}
	return Finding{
		Resource:     resource,
		Datasource:   e.Datasource,
		Finding:      finding,
		Key:          observation.Key,
		FirstSeenAt:  created,
		LastSeenAt:   e.Updated(),
		DiscoveredAt: discovered,
	}, nil
}

// ScanInfo is an entry of type TypeArtefactScanInfo in the model of the service: a
// scanner looked at a usage.
type ScanInfo struct {
	Resource scan.Resource
	Scanner  string
	// At is when the scanner last looked: when the entry was last written.
	At time.Time
	// Details is the data of the entry, a JSON object.
	Details jsontext.Value
}

// ScanInfo maps an entry of type TypeArtefactScanInfo
// (artefact_scan_info, src/odg/model.py:1985-2018).
func (e *Entry) ScanInfo() (ScanInfo, error) {
	if err := e.Storable(); err != nil {
		return ScanInfo{}, err
	}
	resource, err := e.Resource()
	if err != nil {
		return ScanInfo{}, err
	}
	if e.Datasource == "" {
		return ScanInfo{}, skipped(ReasonNoDatasource, nil)
	}
	at := e.Updated()
	if at.IsZero() {
		return ScanInfo{}, skipped(ReasonNoTimestamp, nil)
	}
	details := e.Data
	switch {
	case len(details) == 0 || details.Kind() == 'n':
		details = jsontext.Value("{}")
	case details.Kind() != '{':
		return ScanInfo{}, skipped(ReasonData, nil)
	}
	return ScanInfo{Resource: resource, Scanner: e.Datasource, At: at, Details: details}, nil
}

// Artefact returns the member artefact of the envelope of the entry, as odg-core
// renders a row (db_artefact_metadata_to_dict, src/deliverydb/util.py:64-87).
func (e *Entry) Artefact() (jsontext.Value, error) {
	optional := func(s string) *string {
		if s == "" {
			return nil
		}
		return &s
	}
	extra := e.ExtraIdentity
	if len(extra) == 0 {
		extra = jsontext.Value("null")
	}
	type local struct {
		Name    *string        `json:"artefact_name"`
		Version *string        `json:"artefact_version"`
		Type    *string        `json:"artefact_type"`
		ExtraID jsontext.Value `json:"artefact_extra_id"`
	}
	artefact, err := json.Marshal(struct {
		ComponentName    *string `json:"component_name"`
		ComponentVersion *string `json:"component_version"`
		ArtefactKind     *string `json:"artefact_kind"`
		Artefact         local   `json:"artefact"`
	}{
		ComponentName:    optional(e.ComponentName),
		ComponentVersion: optional(e.ComponentVersion),
		ArtefactKind:     optional(e.ArtefactKind),
		Artefact: local{
			Name: optional(e.ArtefactName), Version: optional(e.ArtefactVersion), Type: optional(e.ArtefactType), ExtraID: extra,
		},
	}, ocmruntime.JSONOptions)
	if err != nil {
		return nil, skipped(ReasonExtraIdentity, err)
	}
	return artefact, nil
}

// AsSkipError returns the reason err refuses an entry with, and whether it is such an
// error.
func AsSkipError(err error) (*SkipError, bool) {
	var s *SkipError
	ok := errors.As(err, &s)
	return s, ok
}
