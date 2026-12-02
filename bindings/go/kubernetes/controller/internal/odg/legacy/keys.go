package legacy

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
)

// The keys below are those of odg-core (odg/model.py): an entry is identified by its
// artefact, datasource, datatype and a key of its data, so that sending an entry again
// replaces it. odg-core hashes the key with BLAKE2s; the id here is its SHA-256, which is
// what the store keeps.

// absent is what odg-core's _as_key writes for None.
const absent = "None"

// asKey is odg-core's _as_key: the parts joined by "|", None written out.
func asKey(parts ...*string) string {
	written := make([]string, len(parts))
	for i, part := range parts {
		written[i] = absent
		if part != nil {
			written[i] = *part
		}
	}
	return strings.Join(written, "|")
}

// key is LocalArtefactId.key.
func (id *localArtefactID) key() string {
	extra := scan.NormaliseExtraIdentity(id.ExtraID, false)
	return asKey(id.Name, id.Version, id.Type, &extra)
}

// key is ComponentArtefactId.key.
func (id *componentArtefactID) key() string {
	var artefact *string
	if id.Artefact != nil {
		key := id.Artefact.key()
		artefact = &key
	}
	references := make([]string, 0, len(id.References))
	for i := range id.References {
		references = append(references, id.References[i].key())
	}
	slices.Sort(references)
	joined := strings.Join(references, "|")
	return asKey(id.ComponentName, id.ComponentVersion, artefact, id.ArtefactKind, &joined)
}

// member returns a member of an object as odg-core's keys write it: a string as it is,
// a number or a boolean the way Python prints it, nil for an absent or null member.
func member(object map[string]any, name string) *string {
	switch v := object[name].(type) {
	case nil:
		return nil
	case string:
		return &v
	case bool:
		s := "False"
		if v {
			s = "True"
		}
		return &s
	default:
		s := fmt.Sprint(v)
		return &s
	}
}

// printed is str() of a member that may be None.
func printed(object map[string]any, name string) *string {
	s := absent
	if written := member(object, name); written != nil {
		s = *written
	}
	return &s
}

// dataKey returns the key of the data of an entry of a datatype the new model keeps as
// it is sent: the key property of the payload class odg-core decodes the datatype into,
// the member "key" for a datatype without class, nil when the data has no key. One
// entry is then kept per artefact, datasource and datatype.
func dataKey(datatype string, data map[string]any) *string {
	var key string
	switch datatype {
	case typeStructureInfo:
		key = asKey(member(data, "package_name"), member(data, "package_version"))
	case typeResponsibles:
		key = asKey(member(data, "referenced_type"))
	case typeScannerWriteback:
		if subType, _ := data["sub_type"].(string); subType == "license" {
			key = asKey(member(data, "sub_type"), member(data, "package_name"), member(data, "package_version"),
				member(data, "license_from"), member(data, "license_to"))
		} else {
			key = asKey(member(data, "sub_type"), member(data, "package_name"), member(data, "package_version_from"),
				member(data, "package_version_to"))
		}
	case typeCryptoAsset:
		properties, _ := data["properties"].(map[string]any)
		key = asKey(member(data, "asset_type"), cryptoPropertiesKey(data, properties))
	default:
		return member(data, "key")
	}
	return &key
}

// cryptoPropertiesKey is the key of the properties of a crypto asset, which depends on
// the type of the asset.
func cryptoPropertiesKey(data, properties map[string]any) *string {
	var key string
	switch assetType, _ := data["asset_type"].(string); assetType {
	case "algorithm":
		key = asKey(member(properties, "name"), member(properties, "primitive"), member(properties, "parameter_set_identifier"),
			member(properties, "curve"), member(properties, "padding"))
	case "certificate":
		key = asKey(member(properties, "kind"), printed(properties, "validity_years"), member(properties, "signature_algorithm_ref"),
			member(properties, "subject_public_key_ref"))
	case "library":
		parts := []*string{member(properties, "name"), member(properties, "version")}
		settings, _ := properties["crypto_settings"].([]any)
		sorted := make([]string, 0, len(settings))
		for _, setting := range settings {
			sorted = append(sorted, fmt.Sprint(setting))
		}
		slices.Sort(sorted)
		for i := range sorted {
			parts = append(parts, &sorted[i])
		}
		key = asKey(parts...)
	case "protocol":
		key = asKey(member(properties, "type"), member(properties, "version"))
	case "related-crypto-material":
		key = asKey(member(properties, "type"), member(properties, "algorithm_ref"), member(properties, "curve"), printed(properties, "size"))
	default:
		return nil
	}
	return &key
}

// uploadedMetadata returns an entry of a datatype the new model has no table for as the
// store keeps it, under the id of its key.
func uploadedMetadata(e *entry) (store.LegacyMetadata, error) {
	data, err := e.object()
	if err != nil {
		return store.LegacyMetadata{}, err
	}
	artefact := e.artefact
	normalise(&artefact)
	artefactDocument, err := marshal(artefact)
	if err != nil {
		return store.LegacyMetadata{}, err
	}
	meta := e.meta
	if isNull(meta.Responsibles) {
		meta.Responsibles = jsonNull
	}
	metaDocument, err := marshal(meta)
	if err != nil {
		return store.LegacyMetadata{}, err
	}
	key := asKey(new(artefact.key()), &meta.Datasource, &meta.Type, dataKey(meta.Type, data))
	sum := sha256.Sum256([]byte(key))
	local := artefact.local()
	referenced, _ := data["referenced_type"].(string)
	return store.LegacyMetadata{
		ID:               hex.EncodeToString(sum[:]),
		Type:             meta.Type,
		Datasource:       meta.Datasource,
		ComponentName:    value(artefact.ComponentName),
		ComponentVersion: value(artefact.ComponentVersion),
		ArtefactKind:     value(artefact.ArtefactKind),
		ArtefactName:     value(local.Name),
		ArtefactVersion:  value(local.Version),
		ArtefactType:     value(local.Type),
		ExtraIdentityKey: scan.NormaliseExtraIdentity(local.ExtraID, false),
		ReferencedType:   referenced,
		Artefact:         artefactDocument,
		Meta:             metaDocument,
		Data:             e.data,
	}, nil
}
