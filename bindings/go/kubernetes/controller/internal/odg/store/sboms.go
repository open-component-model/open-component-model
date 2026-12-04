package store

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/jackc/pgx/v5"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/clitool"
)

// SourceOCM is the source of SBOMs that were discovered with the artifact (attached by
// its producer, with proven coverage of every platform). Every other source is the name
// of the scanner that took the inventory.
const SourceOCM = "ocm"

// StoredSBOM is the SBOM of one platform of an artifact.
type StoredSBOM struct {
	// Source is a scanner name or SourceOCM.
	Source string
	// Platform is "os/arch[/variant]", empty for an SBOM that is not specific to one.
	Platform string
	// Components is the number of components the document holds, nil when they are not
	// counted: the document is of a format other than CycloneDX, or cannot be read. It
	// is counted when the document is stored, and read with it from then on; a document
	// that was stored without its count is counted when it is read. A count of zero is
	// an inventory of nothing: a scan that succeeded and looked at nothing stores one
	// (see ArtifactScan.ContentVersion).
	Components *int
	// SBOM is the document and its format: what scan.NewSBOMPart takes.
	scan.SBOM
}

// components returns the number of components of an SBOM as StoredSBOM.Components says
// it: that of a CycloneDX document that can be read, and nil for every other document.
func components(sbom scan.SBOM) *int {
	if sbom.Format != scan.SBOMFormatCycloneDX {
		return nil
	}
	count, err := clitool.Components(sbom.Document)
	if err != nil {
		return nil
	}
	return &count
}

// PutSBOM stores the SBOM a source has for one platform of an artifact, replacing the
// one that is there. The document is stored compressed, with the number of its
// components beside it (StoredSBOM.Components). A document that is stored already is
// left as it is.
//
// Like everything that writes what belongs to an artifact it locks the artifact first:
// a caller that stores SBOMs in a transaction does so before it assesses or enqueues.
// ErrNotFound when the artifact does not exist.
func (q Queries) PutSBOM(ctx context.Context, artifactID int64, source, platform string, sbom scan.SBOM) error {
	_, _, err := q.putSBOM(ctx, artifactID, source, platform, sbom)
	return err
}

// putSBOM is PutSBOM, and reports whether the document was stored (it is the first of
// the source for the platform, or another one than the one that was there) and, of a
// document that was stored, whether it replaced one.
func (q Queries) putSBOM(ctx context.Context, artifactID int64, source, platform string, sbom scan.SBOM) (stored, replaced bool, err error) {
	if source == "" || sbom.Format == "" || len(sbom.Document) == 0 {
		return false, false, fmt.Errorf("storing an sbom of artifact %d: source, format and document are required", artifactID)
	}
	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	if _, err := zw.Write(sbom.Document); err != nil {
		return false, false, fmt.Errorf("storing an sbom of artifact %d: %w", artifactID, err)
	}
	if err := zw.Close(); err != nil {
		return false, false, fmt.Errorf("storing an sbom of artifact %d: %w", artifactID, err)
	}
	// The same document compresses to the same bytes: a document that is there is
	// recognised by them and not written again. That is decided on the row as it is
	// when the artifact is held, not as the statement saw it before it waited for that.
	// A row that the statement inserted was deleted by nobody (its xmax is zero); one it
	// wrote over an existing row carries the transaction that did.
	var exists bool
	err = q.db.QueryRow(ctx, `
		WITH art AS MATERIALIZED (
			SELECT a.id FROM artifacts a WHERE a.id = $1 FOR NO KEY UPDATE
		), put AS (
			INSERT INTO artifact_sboms AS b (artifact_id, source, platform, format, content, components)
			SELECT art.id, $2, $3, $4, $5, $6 FROM art
			ON CONFLICT (artifact_id, source, platform) DO UPDATE
				SET format = EXCLUDED.format, content = EXCLUDED.content, components = EXCLUDED.components, created_at = now()
				WHERE b.format <> EXCLUDED.format OR b.content <> EXCLUDED.content
			RETURNING (b.xmax::text <> '0') AS replaced
		)
		SELECT EXISTS (SELECT 1 FROM art), EXISTS (SELECT 1 FROM put), COALESCE((SELECT replaced FROM put), false)`,
		artifactID, source, platform, sbom.Format, compressed.Bytes(), components(sbom)).Scan(&exists, &stored, &replaced)
	if err != nil {
		return false, false, fmt.Errorf("storing the sbom of artifact %d from %q: %w", artifactID, source, err)
	}
	if !exists {
		return false, false, fmt.Errorf("storing the sbom of artifact %d from %q: the artifact: %w", artifactID, source, ErrNotFound)
	}
	return stored, replaced, nil
}

// SBOMParts returns the stored SBOMs of an artifact from the first of the sources that
// has any: one per platform, ordered by platform. It returns none when no source has one.
//
// SBOMs of different sources are never mixed: an inventory is only complete as the set
// of platforms one source took.
func (q Queries) SBOMParts(ctx context.Context, artifactID int64, sources ...string) ([]StoredSBOM, error) {
	if len(sources) == 0 {
		return nil, nil
	}
	rows, err := q.db.Query(ctx, `
		SELECT b.source, b.platform, b.format, b.content, b.components
		FROM artifact_sboms b
		WHERE b.artifact_id = $1 AND b.source = (
			SELECT s.source FROM unnest($2::text[]) WITH ORDINALITY AS s(source, position)
			WHERE EXISTS (SELECT 1 FROM artifact_sboms x WHERE x.artifact_id = $1 AND x.source = s.source)
			ORDER BY s.position LIMIT 1
		)
		ORDER BY b.platform`, artifactID, sources)
	parts, err := collect(rows, err, func(row pgx.Row) (StoredSBOM, error) {
		var part StoredSBOM
		var compressed []byte
		if err := row.Scan(&part.Source, &part.Platform, &part.Format, &compressed, &part.Components); err != nil {
			return StoredSBOM{}, err
		}
		zr, err := gzip.NewReader(bytes.NewReader(compressed))
		if err != nil {
			return StoredSBOM{}, fmt.Errorf("sbom of platform %q from %q: %w", part.Platform, part.Source, err)
		}
		document, err := io.ReadAll(zr)
		if err = errors.Join(err, zr.Close()); err != nil {
			return StoredSBOM{}, fmt.Errorf("sbom of platform %q from %q: %w", part.Platform, part.Source, err)
		}
		part.Document = document
		if part.Components == nil {
			// Stored without its count, or not counted: a document that can be counted
			// is, from what was read anyway.
			part.Components = components(part.SBOM)
		}
		return part, nil
	})
	if err != nil {
		return nil, fmt.Errorf("reading the sboms of artifact %d: %w", artifactID, err)
	}
	return parts, nil
}
