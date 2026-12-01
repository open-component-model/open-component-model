package store

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

// LegacyMetadata is an artefact metadata entry of the legacy API whose datatype the new
// model has no table for. It is stored as it was sent. The coordinates are copies of
// members of Artefact, kept in columns so that entries can be looked up by them; an
// empty coordinate was absent in the entry.
type LegacyMetadata struct {
	// ID is the legacy id of the entry: 64 hexadecimal characters the caller computes
	// from the entry's key, so that sending an entry again replaces it.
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
	// ReferencedType is the datatype the entry refers to, for entries about other entries.
	ReferencedType string

	// Artefact, Meta and Data are the three members of the legacy envelope.
	Artefact jsontext.Value
	Meta     jsontext.Value
	Data     jsontext.Value

	// CreatedAt and UpdatedAt are set by the store.
	CreatedAt time.Time
	UpdatedAt time.Time
	// DeletedAt is when the entry was deleted, nil while it is not.
	DeletedAt *time.Time
}

// LegacyArtefact selects legacy metadata by the artefact it is about. An empty field
// does not restrict.
type LegacyArtefact struct {
	ComponentName    string
	ComponentVersion string
	ArtefactKind     string
	ArtefactName     string
	ArtefactVersion  string
	ArtefactType     string
	// ExtraIdentityKey restricts to one extra identity; nil does not restrict.
	ExtraIdentityKey *string
}

// LegacyMetadataFilter selects legacy metadata. An empty field does not restrict.
type LegacyMetadataFilter struct {
	Types           []string
	Datasources     []string
	ReferencedTypes []string
	// Artefacts selects the entries about one of the artefacts.
	Artefacts []LegacyArtefact
	// IncludeDeleted also returns deleted entries.
	IncludeDeleted bool
}

const legacyColumns = `m.id, m.type, m.datasource, COALESCE(m.component_name, ''), COALESCE(m.component_version, ''),
	COALESCE(m.artefact_kind, ''), COALESCE(m.artefact_name, ''), COALESCE(m.artefact_version, ''),
	COALESCE(m.artefact_type, ''), m.extra_identity_key, COALESCE(m.referenced_type, ''),
	m.artefact, m.meta, m.data, m.created_at, m.updated_at, m.deleted_at`

func scanLegacyMetadata(row pgx.Row) (LegacyMetadata, error) {
	var m LegacyMetadata
	err := row.Scan(&m.ID, &m.Type, &m.Datasource, &m.ComponentName, &m.ComponentVersion, &m.ArtefactKind,
		&m.ArtefactName, &m.ArtefactVersion, &m.ArtefactType, &m.ExtraIdentityKey, &m.ReferencedType,
		(*[]byte)(&m.Artefact), (*[]byte)(&m.Meta), (*[]byte)(&m.Data), &m.CreatedAt, &m.UpdatedAt, &m.DeletedAt)
	return m, err
}

// legacyIDLength is the length of a legacy id: a SHA-256 in hexadecimal.
const legacyIDLength = 64

// PutLegacyMetadata stores entries, replacing those with the same id and bringing back
// deleted ones.
func (q Queries) PutLegacyMetadata(ctx context.Context, entries []LegacyMetadata) error {
	if len(entries) == 0 {
		return nil
	}
	n := len(entries)
	var (
		ids, types, datasources               = make([]string, n), make([]string, n), make([]string, n)
		componentNames, componentVersions     = make([]*string, n), make([]*string, n)
		kinds, names, versions, artefactTypes = make([]*string, n), make([]*string, n), make([]*string, n), make([]*string, n)
		extraIdentityKeys, referencedTypes    = make([]string, n), make([]*string, n)
		artefacts, metas, datas               = make([]string, n), make([]string, n), make([]string, n)
	)
	for i := range entries {
		e := &entries[i]
		if len(e.ID) != legacyIDLength {
			return fmt.Errorf("storing legacy metadata: id %q of entry %d is not %d characters long", e.ID, i, legacyIDLength)
		}
		ids[i], types[i], datasources[i] = e.ID, e.Type, e.Datasource
		componentNames[i], componentVersions[i] = nullIfEmpty(e.ComponentName), nullIfEmpty(e.ComponentVersion)
		kinds[i], names[i] = nullIfEmpty(e.ArtefactKind), nullIfEmpty(e.ArtefactName)
		versions[i], artefactTypes[i] = nullIfEmpty(e.ArtefactVersion), nullIfEmpty(e.ArtefactType)
		extraIdentityKeys[i], referencedTypes[i] = e.ExtraIdentityKey, nullIfEmpty(e.ReferencedType)
		artefacts[i] = string(jsonOr(e.Artefact, "{}"))
		metas[i] = string(jsonOr(e.Meta, "{}"))
		datas[i] = string(jsonOr(e.Data, "{}"))
	}
	_, err := q.db.Exec(ctx, `
INSERT INTO legacy_metadata AS m (id, type, datasource, component_name, component_version, artefact_kind, artefact_name,
	artefact_version, artefact_type, extra_identity_key, referenced_type, artefact, meta, data)
SELECT e.id, e.type, e.datasource, e.component_name, e.component_version, e.artefact_kind, e.artefact_name,
	e.artefact_version, e.artefact_type, e.extra_identity_key, e.referenced_type, e.artefact::jsonb, e.meta::jsonb, e.data::jsonb
FROM unnest($1::text[], $2::text[], $3::text[], $4::text[], $5::text[], $6::text[], $7::text[], $8::text[], $9::text[],
            $10::text[], $11::text[], $12::text[], $13::text[], $14::text[])
     AS e(id, type, datasource, component_name, component_version, artefact_kind, artefact_name, artefact_version,
          artefact_type, extra_identity_key, referenced_type, artefact, meta, data)
ON CONFLICT (id) DO UPDATE SET
	type = EXCLUDED.type, datasource = EXCLUDED.datasource,
	component_name = EXCLUDED.component_name, component_version = EXCLUDED.component_version,
	artefact_kind = EXCLUDED.artefact_kind, artefact_name = EXCLUDED.artefact_name,
	artefact_version = EXCLUDED.artefact_version, artefact_type = EXCLUDED.artefact_type,
	extra_identity_key = EXCLUDED.extra_identity_key, referenced_type = EXCLUDED.referenced_type,
	artefact = EXCLUDED.artefact, meta = EXCLUDED.meta, data = EXCLUDED.data,
	updated_at = now(), deleted_at = NULL`,
		ids, types, datasources, componentNames, componentVersions, kinds, names, versions, artefactTypes,
		extraIdentityKeys, referencedTypes, artefacts, metas, datas)
	if err != nil {
		return fmt.Errorf("storing %d legacy metadata entries: %w", n, err)
	}
	return nil
}

// GetLegacyMetadata returns an entry by id, also a deleted one.
func (q Queries) GetLegacyMetadata(ctx context.Context, id string) (*LegacyMetadata, error) {
	return found(one(q.db.QueryRow(ctx, `SELECT `+legacyColumns+` FROM legacy_metadata m WHERE m.id = $1`, id), scanLegacyMetadata))
}

// DeleteLegacyMetadata marks entries deleted and returns how many it marked. The rows
// stay.
func (q Queries) DeleteLegacyMetadata(ctx context.Context, ids []string) (int64, error) {
	tag, err := q.db.Exec(ctx, `
		UPDATE legacy_metadata SET deleted_at = now(), updated_at = now() WHERE id = ANY($1::bpchar[]) AND deleted_at IS NULL`, ids)
	if err != nil {
		return 0, fmt.Errorf("deleting legacy metadata: %w", err)
	}
	return tag.RowsAffected(), nil
}

const pageLegacyMetadata = "legacy-metadata"

// ListLegacyMetadata returns one page of the entries matching the filter, ordered by id.
func (q Queries) ListLegacyMetadata(ctx context.Context, f LegacyMetadataFilter, page Page) ([]LegacyMetadata, string, error) {
	var c conditions
	if !f.IncludeDeleted {
		c.sql = append(c.sql, "m.deleted_at IS NULL")
	}
	if len(f.Types) > 0 {
		c.add("m.type = ANY(?::text[])", f.Types)
	}
	if len(f.Datasources) > 0 {
		c.add("m.datasource = ANY(?::text[])", f.Datasources)
	}
	if len(f.ReferencedTypes) > 0 {
		c.add("m.referenced_type = ANY(?::text[])", f.ReferencedTypes)
	}
	if n := len(f.Artefacts); n > 0 {
		var (
			componentNames, componentVersions     = make([]string, n), make([]string, n)
			kinds, names, versions, artefactTypes = make([]string, n), make([]string, n), make([]string, n), make([]string, n)
			extraIdentityKeys                     = make([]*string, n)
		)
		allComponents, allNames := true, true
		for i, a := range f.Artefacts {
			componentNames[i], componentVersions[i] = a.ComponentName, a.ComponentVersion
			kinds[i], names[i], versions[i], artefactTypes[i] = a.ArtefactKind, a.ArtefactName, a.ArtefactVersion, a.ArtefactType
			extraIdentityKeys[i] = a.ExtraIdentityKey
			allComponents = allComponents && a.ComponentName != ""
			allNames = allNames && a.ArtefactName != ""
		}
		// The condition below is exact but no index can serve it. When every artefact names
		// its component, or its artefact, that alone narrows the rows through the index.
		if allComponents {
			c.add("m.component_name = ANY(?::text[])", componentNames)
		}
		if allNames {
			c.add("m.artefact_name = ANY(?::text[])", names)
		}
		c.sql = append(c.sql, `EXISTS (
			SELECT 1 FROM unnest(`+c.arg(componentNames)+`::text[], `+c.arg(componentVersions)+`::text[], `+
			c.arg(kinds)+`::text[], `+c.arg(names)+`::text[], `+c.arg(versions)+`::text[], `+
			c.arg(artefactTypes)+`::text[], `+c.arg(extraIdentityKeys)+`::text[])
				AS e(component_name, component_version, kind, name, version, type, extra_identity_key)
			WHERE (e.component_name = '' OR m.component_name = e.component_name)
			  AND (e.component_version = '' OR m.component_version = e.component_version)
			  AND (e.kind = '' OR m.artefact_kind = e.kind)
			  AND (e.name = '' OR m.artefact_name = e.name)
			  AND (e.version = '' OR m.artefact_version = e.version)
			  AND (e.type = '' OR m.artefact_type = e.type)
			  AND (e.extra_identity_key IS NULL OR m.extra_identity_key = e.extra_identity_key)
		)`)
	}
	if token, err := parsePageToken(pageLegacyMetadata, page.Token, 1); err != nil {
		return nil, "", err
	} else if token != nil {
		c.add("m.id > ?", token[0])
	}

	limit := page.limit()
	rows, err := q.db.Query(ctx, `SELECT `+legacyColumns+` FROM legacy_metadata m`+c.where()+
		` ORDER BY m.id LIMIT `+strconv.Itoa(limit+1), c.args...)
	entries, err := collect(rows, err, scanLegacyMetadata)
	if err != nil {
		return nil, "", fmt.Errorf("listing legacy metadata: %w", err)
	}
	next := ""
	if len(entries) > limit {
		entries = entries[:limit]
		next = pageToken(pageLegacyMetadata, entries[limit-1].ID)
	}
	return entries, next, nil
}
