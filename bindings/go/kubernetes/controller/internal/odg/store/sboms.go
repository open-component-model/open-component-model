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
	// SBOM is the document and its format: what scan.NewSBOMPart takes.
	scan.SBOM
}

// PutSBOM stores the SBOM a source has for one platform of an artifact, replacing the
// one that is there. The document is stored compressed.
//
// Like everything that writes what belongs to an artifact it locks the artifact first:
// a caller that stores SBOMs in a transaction does so before it assesses or enqueues.
// ErrNotFound when the artifact does not exist.
func (q Queries) PutSBOM(ctx context.Context, artifactID int64, source, platform string, sbom scan.SBOM) error {
	if source == "" || sbom.Format == "" || len(sbom.Document) == 0 {
		return fmt.Errorf("storing an sbom of artifact %d: source, format and document are required", artifactID)
	}
	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	if _, err := zw.Write(sbom.Document); err != nil {
		return fmt.Errorf("storing an sbom of artifact %d: %w", artifactID, err)
	}
	if err := zw.Close(); err != nil {
		return fmt.Errorf("storing an sbom of artifact %d: %w", artifactID, err)
	}
	tag, err := q.db.Exec(ctx, `
		WITH art AS MATERIALIZED (
			SELECT a.id FROM artifacts a WHERE a.id = $1 FOR NO KEY UPDATE
		)
		INSERT INTO artifact_sboms (artifact_id, source, platform, format, content)
		SELECT art.id, $2, $3, $4, $5 FROM art
		ON CONFLICT (artifact_id, source, platform) DO UPDATE
			SET format = EXCLUDED.format, content = EXCLUDED.content, created_at = now()`,
		artifactID, source, platform, sbom.Format, compressed.Bytes())
	if err != nil {
		return fmt.Errorf("storing the sbom of artifact %d from %q: %w", artifactID, source, err)
	}
	if tag.RowsAffected() == 0 {
		return fmt.Errorf("storing the sbom of artifact %d from %q: the artifact: %w", artifactID, source, ErrNotFound)
	}
	return nil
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
		SELECT b.source, b.platform, b.format, b.content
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
		if err := row.Scan(&part.Source, &part.Platform, &part.Format, &compressed); err != nil {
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
		return part, nil
	})
	if err != nil {
		return nil, fmt.Errorf("reading the sboms of artifact %d: %w", artifactID, err)
	}
	return parts, nil
}
