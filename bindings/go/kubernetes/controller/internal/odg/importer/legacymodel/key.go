package legacymodel

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"slices"
	"strconv"
	"strings"

	"ocm.software/open-component-model/bindings/go/scan"
)

// absent is what odg-core writes into a key for a part that is not there
// (_as_key, src/odg/model.py:24-29).
const absent = "None"

// asKey joins the parts of a key as odg-core does. A nil part is absent.
func asKey(parts ...*string) string {
	texts := make([]string, len(parts))
	for i, part := range parts {
		if part == nil {
			texts[i] = absent
		} else {
			texts[i] = *part
		}
	}
	return strings.Join(texts, "|")
}

// optional is a text column in a key: absent when it is empty.
func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// member is a member of a JSON object in a key: absent when it is missing or null, and
// a number as Python prints it.
func member(object map[string]any, name string) *string {
	switch value := object[name].(type) {
	case string:
		return &value
	case float64:
		text := strconv.FormatFloat(value, 'f', -1, 64)
		return &text
	case bool:
		text := "False"
		if value {
			text = "True"
		}
		return &text
	default:
		return nil
	}
}

// cryptoPropertiesKey is the key of the properties of a crypto asset, by the type of
// the asset (src/odg/model.py:813-894).
func cryptoPropertiesKey(assetType string, properties map[string]any) *string {
	var key string
	switch assetType {
	case "algorithm":
		key = asKey(member(properties, "name"), member(properties, "primitive"),
			member(properties, "parameter_set_identifier"), member(properties, "curve"), member(properties, "padding"))
	case "certificate":
		// validity_years goes through str() there, which prints None as the absent part.
		key = asKey(member(properties, "kind"), member(properties, "validity_years"),
			member(properties, "signature_algorithm_ref"), member(properties, "subject_public_key_ref"))
	case "library":
		parts := []*string{member(properties, "name"), member(properties, "version")}
		var settings []string
		if list, ok := properties["crypto_settings"].([]any); ok {
			for _, setting := range list {
				if text, ok := setting.(string); ok {
					settings = append(settings, text)
				}
			}
		}
		slices.Sort(settings)
		for i := range settings {
			parts = append(parts, &settings[i])
		}
		key = asKey(parts...)
	case "protocol":
		key = asKey(member(properties, "type"), member(properties, "version"))
	case "related-crypto-material":
		key = asKey(member(properties, "type"), member(properties, "algorithm_ref"), member(properties, "curve"),
			member(properties, "size"))
	default:
		return nil
	}
	return &key
}

// dataKey is the key of the data of an entry among the entries of its type, datasource
// and artefact: the property "key" of the class odg-core reads the data of the type
// into, and the member "key" for a type it reads into no class. Nil when the data has
// none, which makes the entry the only one of its type, datasource and artefact.
//
// Finding types and rescorings are not listed: the service keeps them in tables of
// their own and derives their keys with the triage library.
func dataKey(datatype string, data map[string]any) *string {
	var key string
	switch datatype {
	case TypeStructureInfo:
		// StructureInfo.key, src/odg/model.py:458-460.
		key = asKey(member(data, "package_name"), member(data, "package_version"))
	case TypeResponsibles:
		// ResponsibleInfo.key, src/odg/model.py:1590-1592.
		key = asKey(member(data, "referenced_type"))
	case TypeCryptoAsset:
		// CryptoAsset.key, src/odg/model.py:910-912.
		properties, _ := data["properties"].(map[string]any)
		assetType, _ := data["asset_type"].(string)
		key = asKey(member(data, "asset_type"), cryptoPropertiesKey(assetType, properties))
	case TypeScannerWriteback:
		// LicenseScannerWriteback.key and PackageVersionScannerWriteback.key,
		// src/odg/model.py:1616-1624 and 1681-1688, told apart by sub_type as
		// _decode_scanner_writeback does (src/odg/model.py:1961-1967).
		if subType, _ := data["sub_type"].(string); subType == "license" {
			key = asKey(member(data, "sub_type"), member(data, "package_name"), member(data, "package_version"),
				member(data, "license_from"), member(data, "license_to"))
		} else {
			subType := "package-version"
			key = asKey(&subType, member(data, "package_name"), member(data, "package_version_from"),
				member(data, "package_version_to"))
		}
	default:
		// A type without class keeps its data as a dict; its key is the member "key"
		// (ArtefactMetadata.key, src/odg/model.py:1861-1870).
		text, ok := data["key"].(string)
		if !ok {
			return nil
		}
		key = text
	}
	return &key
}

// Key returns the key of the entry: what makes it one entry in odg-core, so that
// writing an entry with the same key replaces it (ArtefactMetadata.key,
// src/odg/model.py:1861-1870, with ComponentArtefactId.key, :296-309, and
// LocalArtefactId.key, :245-252). References of an artefact are not part of a row and
// therefore not of the key.
func (e *Entry) Key() (string, error) {
	extra, err := e.ExtraID()
	if err != nil {
		return "", err
	}
	normalised := scan.NormaliseExtraIdentity(extra, false)
	artefact := asKey(optional(e.ArtefactName), optional(e.ArtefactVersion), optional(e.ArtefactType), &normalised)
	references := ""
	component := asKey(optional(e.ComponentName), optional(e.ComponentVersion), &artefact, optional(e.ArtefactKind), &references)

	var data map[string]any
	if len(e.Data) > 0 && e.Data.Kind() == '{' {
		if data, err = e.DataObject(); err != nil {
			return "", err
		}
	}
	return asKey(&component, optional(e.Datasource), optional(e.Type), dataKey(e.Type, data)), nil
}

// MetadataID returns the id an entry is kept under when the service stores it as it is
// (the table legacy_metadata): the SHA-256 of its key, in hexadecimal. odg-core hashes
// the same key with BLAKE2s (ArtefactMetadata.id, src/odg/model.py:1872-1878), which is
// no approved algorithm; the ids differ, what they identify is the same.
func (e *Entry) MetadataID() (string, error) {
	key, err := e.Key()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:]), nil
}

// Kept is an entry of a datatype the service has no table for, as the service keeps it
// (the table legacy_metadata): the three members of its envelope as they are, under the
// id of its key, with the coordinates of its artefact beside them.
type Kept struct {
	// ID is [Entry.MetadataID].
	ID         string
	Type       string
	Datasource string

	ComponentName    string
	ComponentVersion string
	ArtefactKind     string
	ArtefactName     string
	ArtefactVersion  string
	ArtefactType     string
	// ExtraIdentityKey is the normalised extra identity of the artefact.
	ExtraIdentityKey string
	ReferencedType   string

	// Artefact is [Entry.Artefact]; Meta and Data are those of the entry.
	Artefact jsontext.Value
	Meta     jsontext.Value
	Data     jsontext.Value
}

// Kept returns the entry as the service keeps one it has no table for. An imported row
// and an envelope a client uploads that are the same entry to odg-core get the same id,
// so that the one replaces the other.
func (e *Entry) Kept() (Kept, error) {
	if err := e.Storable(); err != nil {
		return Kept{}, err
	}
	id, err := e.MetadataID()
	if err != nil {
		return Kept{}, err
	}
	extra, err := e.ExtraID()
	if err != nil {
		return Kept{}, err
	}
	artefact, err := e.Artefact()
	if err != nil {
		return Kept{}, err
	}
	return Kept{
		ID:               id,
		Type:             e.Type,
		Datasource:       e.Datasource,
		ComponentName:    e.ComponentName,
		ComponentVersion: e.ComponentVersion,
		ArtefactKind:     e.ArtefactKind,
		ArtefactName:     e.ArtefactName,
		ArtefactVersion:  e.ArtefactVersion,
		ArtefactType:     e.ArtefactType,
		ExtraIdentityKey: scan.NormaliseExtraIdentity(extra, false),
		ReferencedType:   e.ReferencedType,
		Artefact:         artefact,
		Meta:             e.Meta,
		Data:             e.Data,
	}, nil
}
