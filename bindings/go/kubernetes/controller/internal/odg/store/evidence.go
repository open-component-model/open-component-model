package store

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/service"
)

// MediaTypeScanReport is the media type of the evidence of a scan: the report of the
// scanner in the form of the scanner contract (ScanReport of scan/service/openapi.yaml,
// served under /v1).
const MediaTypeScanReport = "application/vnd.ocm.software.scan.report.v1+json"

// Kinds of evidence document.
const (
	// EvidenceReport is a scan report: what a scan references.
	EvidenceReport = "report"
	// EvidenceSBOM is an SBOM document a scan report carried.
	EvidenceSBOM = "sbom"
)

// digestPrefix precedes the hex form of a SHA-256 digest.
const digestPrefix = "sha256:"

// referenceLength is the length of the JSON string that stands for an SBOM document in
// the stored content of a report: the digest in quotes.
const referenceLength = len(`"`) + len(digestPrefix) + 2*sha256.Size + len(`"`)

// settingEvidenceSweep holds {"digest": <hex>, "kind": <kind>}: the document the walk of
// SweepEvidence last looked at, both empty when the walk before it reached the end.
const settingEvidenceSweep = "evidence_sweep"

// formatDigest renders a SHA-256 digest as it is shown: "sha256:<hex>".
func formatDigest(digest []byte) string {
	return digestPrefix + hex.EncodeToString(digest)
}

// Evidence is what a scanner delivered for a scan, to be kept as the evidence of that
// scan ([CommitScanParams.Evidence]). It is put into the form it is stored in only when
// a commit finds that it is needed, and then once.
type Evidence struct {
	report *scan.Report

	once      sync.Once
	documents []EvidenceDocument
	err       error
}

// ReportEvidence returns the evidence a scan report is: the report in the form of the
// scanner contract, in its canonical form.
//
// The canonical form is the wire type of the report (scan/service.ReportToWire), encoded
// by encoding/json/v2 with the options every OCM serialisation uses
// (runtime.JSONOptions): the encoding the scanner service of this module answers with.
// For a report of such a scanner these are the bytes that were received. For any other
// scanner the content is that of its report, as far as the contract defines it, in
// another notation: members are in the order of the contract, the members of a map in
// the order of their names, and white space is gone. What a scanner sends as a raw JSON
// value (the data of a finding that is no vulnerability, an SBOM document, the payload
// of what a source says about a finding) keeps the order of its members. A member the
// contract does not define is not part of the evidence: the report was decoded into the
// types of the contract before the service saw it.
//
// A report a scanner pushes and a report the service asked for become evidence by this
// one function, so the same report has the same digest whichever way it arrived.
//
// The report must not be changed afterwards. Evidence can be built only for a report
// that keeps the scanner contract (scan/service.ValidateReport).
func ReportEvidence(r *scan.Report) *Evidence {
	return &Evidence{report: r}
}

// EvidenceDocument is one document of evidence as it is stored: a row of the evidence
// table.
type EvidenceDocument struct {
	// Digest is the SHA-256 of the document. For a report it is that of the whole
	// report, with its SBOM documents in place.
	Digest []byte
	// Kind is EvidenceReport or EvidenceSBOM.
	Kind string
	// MediaType is MediaTypeScanReport, or the media type of the format of an SBOM.
	MediaType string
	// Size is the length of the document in bytes; for a report with its SBOM
	// documents in place.
	Size int64
	// Content is the document, gzip-compressed. In a report each SBOM document is
	// replaced by the JSON string "sha256:<hex of its digest>".
	Content []byte
	// Parts are the digests of the SBOM documents of a report, in the order they stand
	// in it; a document two results carry is named twice.
	Parts [][]byte
}

// Documents returns the documents the evidence is stored as: the report first, then
// each SBOM document it carries, once.
func (e *Evidence) Documents() ([]EvidenceDocument, error) {
	e.once.Do(func() { e.documents, e.err = reportDocuments(e.report) })
	return e.documents, e.err
}

// Digest returns the digest of the evidence as a scan shows it: "sha256:<hex>".
func (e *Evidence) Digest() (string, error) {
	documents, err := e.Documents()
	if err != nil {
		return "", err
	}
	return formatDigest(documents[0].Digest), nil
}

// reportDocuments puts a report into its canonical form and divides it into the
// documents it is stored as.
//
// The report is encoded with a string of the length of a reference where each SBOM
// document stands. The documents are then encoded one after the other, each as it would
// have been encoded in its place, and go into the digest of the whole report where they
// belong: the report with its SBOM documents is hashed without ever being put together.
func reportDocuments(r *scan.Report) ([]EvidenceDocument, error) {
	wire, err := service.ReportToWire(r)
	if err != nil {
		return nil, err
	}
	// The wire report is this function's own; the documents are those of r.
	var sboms []scan.SBOM
	blank := jsontext.Value(reference(make([]byte, sha256.Size)))
	for i := range wire.Results {
		if sbom := wire.Results[i].Sbom; sbom != nil {
			sboms = append(sboms, scan.SBOM{Format: string(sbom.Format), Document: []byte(sbom.Document)})
			sbom.Document = blank
		}
	}
	content, err := json.Marshal(wire, ocmruntime.JSONOptions)
	if err != nil {
		return nil, err
	}
	spans, err := documentSpans(content)
	if err != nil {
		return nil, err
	}
	if len(spans) != len(sboms) {
		return nil, fmt.Errorf("the encoded report has %d sbom documents, the report %d", len(spans), len(sboms))
	}

	documents := make([]EvidenceDocument, 1, 1+len(sboms))
	parts := make([][]byte, 0, len(sboms))
	whole := sha256.New()
	size := int64(len(content))
	rest := 0
	for i, at := range spans {
		document, err := json.Marshal(jsontext.Value(sboms[i].Document), ocmruntime.JSONOptions)
		if err != nil {
			return nil, fmt.Errorf("sbom document %d: %w", i, err)
		}
		digest := sha256.Sum256(document)
		whole.Write(content[rest:at.start])
		whole.Write(document)
		copy(content[at.start:at.end], reference(digest[:]))
		rest = at.end
		size += int64(len(document)) - int64(at.end-at.start)
		parts = append(parts, digest[:])
		if slices.ContainsFunc(documents[1:], func(d EvidenceDocument) bool { return bytes.Equal(d.Digest, digest[:]) }) {
			continue
		}
		compressed, err := compress(document)
		if err != nil {
			return nil, err
		}
		documents = append(documents, EvidenceDocument{
			Digest: digest[:], Kind: EvidenceSBOM, MediaType: sboms[i].MediaType(), Size: int64(len(document)), Content: compressed,
		})
	}
	whole.Write(content[rest:])
	compressed, err := compress(content)
	if err != nil {
		return nil, err
	}
	documents[0] = EvidenceDocument{
		Digest: whole.Sum(nil), Kind: EvidenceReport, MediaType: MediaTypeScanReport, Size: size, Content: compressed, Parts: parts,
	}
	return documents, nil
}

// reference returns the JSON string that stands for an SBOM document in the stored
// content of a report.
func reference(digest []byte) []byte {
	return []byte(`"` + formatDigest(digest) + `"`)
}

// span is a range of bytes of a document.
type span struct{ start, end int }

// documentSpans returns where the SBOM documents of a scan report in its canonical form
// stand: the values of the member "document" of the member "sbom" of each result, in
// their order. In the stored content of a report these are the references.
func documentSpans(report []byte) ([]span, error) {
	// A decoder reads from a bytes.Buffer without copying.
	decoder := jsontext.NewDecoder(bytes.NewBuffer(report))
	var spans []span
	// members calls member for the name of each member of the object that comes next;
	// member reads the value.
	members := func(member func(name string) error) error {
		if token, err := decoder.ReadToken(); err != nil {
			return err
		} else if token.Kind() != jsontext.KindBeginObject {
			return fmt.Errorf("expected an object, got %s", token.Kind())
		}
		for decoder.PeekKind() != jsontext.KindEndObject {
			name, err := decoder.ReadToken()
			if err != nil {
				return err
			}
			if err := member(name.String()); err != nil {
				return err
			}
		}
		_, err := decoder.ReadToken()
		return err
	}
	sbom := func(name string) error {
		if name != "document" {
			return decoder.SkipValue()
		}
		value, err := decoder.ReadValue()
		if err != nil {
			return err
		}
		// The value is read without the white space around it, and ends where the
		// decoder stands.
		end := int(decoder.InputOffset())
		spans = append(spans, span{start: end - len(value), end: end})
		return nil
	}
	result := func(name string) error {
		if name != "sbom" || decoder.PeekKind() != jsontext.KindBeginObject {
			return decoder.SkipValue()
		}
		return members(sbom)
	}
	err := members(func(name string) error {
		if name != "results" || decoder.PeekKind() != jsontext.KindBeginArray {
			return decoder.SkipValue()
		}
		if _, err := decoder.ReadToken(); err != nil {
			return err
		}
		for decoder.PeekKind() != jsontext.KindEndArray {
			if err := members(result); err != nil {
				return err
			}
		}
		_, err := decoder.ReadToken()
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("reading a scan report: %w", err)
	}
	return spans, nil
}

// compress returns the gzip form of a document.
func compress(document []byte) ([]byte, error) {
	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	if _, err := zw.Write(document); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return compressed.Bytes(), nil
}

// decompressTo writes the document of a gzip-compressed content to w. size is the
// length the document has; content that holds another document is an error, and no
// more than size bytes are decompressed.
func decompressTo(w io.Writer, content []byte, size int64) error {
	zr, err := gzip.NewReader(bytes.NewReader(content))
	if err != nil {
		return err
	}
	// One byte beyond the size tells a longer document from one of that size.
	written, err := io.Copy(w, io.LimitReader(zr, size+1))
	if err = errors.Join(err, zr.Close()); err != nil {
		return err
	}
	if written != size {
		return fmt.Errorf("the stored content is not the document of %d bytes it is stored as", size)
	}
	return nil
}

// storedEvidence says what keeping the evidence of a scan wrote.
type storedEvidence struct {
	digest    []byte
	documents int
	bytes     int64
}

// keepEvidence stores the documents of the evidence of a scan that are not stored yet,
// makes the scan and the scan state of the artifact reference the report, and records
// that in the history. finishedAt is the time the scan is stored with.
//
// Documents are rows that scans of every artifact share (see the package documentation
// on locks). One statement goes through them in the order of their digests and takes
// each as it finds it: a document that is not stored is inserted; one that is stored
// is locked against being removed until the transaction ends, and left as it is; one
// that another transaction is inserting, or the retention is removing, is waited for,
// and then locked or inserted. Nobody who takes several documents takes them in
// another order, and nobody goes back for one.
func (q Queries) keepEvidence(ctx context.Context, p *CommitScanParams, actor string, scanID int64, finishedAt time.Time) (storedEvidence, error) {
	documents, err := p.Evidence.Documents()
	if err != nil {
		return storedEvidence{}, &ReportError{Err: fmt.Errorf("it cannot be kept as evidence: %w", err)}
	}
	report := &documents[0]
	var (
		digests    = make([][]byte, len(documents))
		kinds      = make([]string, len(documents))
		mediaTypes = make([]string, len(documents))
		sizes      = make([]int64, len(documents))
		contents   = make([][]byte, len(documents))
		parts      = report.Parts
	)
	if parts == nil {
		parts = [][]byte{}
	}
	for i := range documents {
		d := &documents[i]
		digests[i], kinds[i], mediaTypes[i], sizes[i], contents[i] = d.Digest, d.Kind, d.MediaType, d.Size, d.Content
	}
	// The update that never happens is what locks a stored document: a row that is in
	// conflict is locked whether or not the condition of the update holds. The row of
	// the scan, and the scan state, were written before it was known that the report
	// says something new, and with that, that its evidence is needed: they are
	// completed here.
	kept := storedEvidence{digest: report.Digest}
	var referenced int
	err = q.db.QueryRow(ctx, `
WITH stored AS (
	INSERT INTO evidence AS e (digest, kind, media_type, size, content, parts)
	SELECT d.digest, d.kind, d.media_type, d.size, d.content, CASE WHEN d.kind = 'report' THEN $6::bytea[] ELSE '{}' END
	FROM unnest($1::bytea[], $2::text[], $3::text[], $4::bigint[], $5::bytea[]) AS d(digest, kind, media_type, size, content)
	ORDER BY d.digest, d.kind
	ON CONFLICT (digest, kind) DO UPDATE SET size = e.size WHERE false
	RETURNING octet_length(content) AS bytes
), state AS (
	UPDATE artifact_scans SET last_evidence_digest = $7 WHERE artifact_id = $8 AND scanner = $9
), scan AS (
	UPDATE scans SET evidence_digest = $7, evidence_scan_id = id WHERE id = $10 AND finished_at = $11
	RETURNING id
)
SELECT (SELECT count(*) FROM stored), (SELECT COALESCE(sum(bytes), 0)::bigint FROM stored), (SELECT count(*) FROM scan)`,
		digests, kinds, mediaTypes, sizes, contents, parts, report.Digest, p.ArtifactID, p.Scanner, scanID, finishedAt,
	).Scan(&kept.documents, &kept.bytes, &referenced)
	if err != nil {
		return storedEvidence{}, fmt.Errorf("storing the evidence: %w", err)
	}
	if referenced != 1 {
		return storedEvidence{}, fmt.Errorf("referencing the evidence: scan %d was not found", scanID)
	}

	sboms := make([]string, len(report.Parts))
	for i, part := range report.Parts {
		sboms[i] = formatDigest(part)
	}
	data, err := json.Marshal(struct {
		ScanID    int64    `json:"scan_id"`
		Digest    string   `json:"digest"`
		MediaType string   `json:"media_type"`
		Size      int64    `json:"size"`
		SBOMs     []string `json:"sboms,omitempty"`
	}{scanID, formatDigest(report.Digest), report.MediaType, report.Size, sboms}, ocmruntime.JSONOptions)
	if err != nil {
		return storedEvidence{}, err
	}
	err = q.AppendEvent(ctx, Event{Kind: EventScanEvidence, Actor: actor, ArtifactID: &p.ArtifactID, ScanID: &scanID, Data: data})
	if err != nil {
		return storedEvidence{}, err
	}
	return kept, nil
}

// StoredEvidence is the evidence of a scan as it is stored: what the document is, and
// what [Queries.WriteEvidence] needs to write it.
type StoredEvidence struct {
	// Digest is the digest of the document: "sha256:<hex>", the SHA-256 of the bytes
	// WriteEvidence writes.
	Digest string
	// MediaType is the media type of the document (MediaTypeScanReport).
	MediaType string
	// Size is the length of the document in bytes.
	Size int64
	// ScanID is the scan the document was delivered for: the scan that was asked
	// about when its report said something else than the one before it, otherwise the
	// last scan before it whose report did. The times in the document are those of
	// this scan.
	ScanID int64

	// content is the stored content of the report, parts the digests of its SBOM
	// documents and partSizes their lengths.
	content   []byte
	parts     [][]byte
	partSizes []int64
}

// ScanEvidence returns the evidence of a scan: what the scanner delivered, from which
// the findings of the scan were derived.
//
// ErrNotFound when the scan does not exist, is of an artifact no usage of which is
// visible, has no evidence (a scan that failed or was skipped, uploaded scan
// information, a report that was committed without), or when its evidence was removed
// by the retention.
func (q Queries) ScanEvidence(ctx context.Context, visible Tenants, scanID int64) (*StoredEvidence, error) {
	var (
		e      StoredEvidence
		digest []byte
	)
	err := q.db.QueryRow(ctx, `
		SELECT e.digest, e.media_type, e.size, e.content, e.parts, COALESCE(s.evidence_scan_id, s.id),
		       ARRAY(SELECT b.size FROM unnest(e.parts) WITH ORDINALITY AS p(digest, position)
		             JOIN evidence b ON b.digest = p.digest AND b.kind = 'sbom' ORDER BY p.position)
		FROM scans s JOIN evidence e ON e.digest = s.evidence_digest AND e.kind = 'report'
		WHERE s.id = $1 AND ($2::text[] IS NULL OR `+usageVisible("s.artifact_id", "$2")+`)`,
		scanID, visible.arg(),
	).Scan(&digest, &e.MediaType, &e.Size, &e.content, &e.parts, &e.ScanID, &e.partSizes)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("reading the evidence of scan %d: %w", scanID, err)
	}
	e.Digest = formatDigest(digest)
	return &e, nil
}

// WriteEvidence writes the document of an evidence to w: the report as it was
// delivered, with its SBOM documents in place. The bytes written are those the digest
// of the evidence is the digest of.
//
// The document is not held as a whole: a report without SBOM documents is decompressed
// to w as it is read, and the SBOM documents of one that has them are read from the
// database and decompressed to w one after the other.
func (q Queries) WriteEvidence(ctx context.Context, e *StoredEvidence, w io.Writer) error {
	if len(e.parts) != len(e.partSizes) {
		return fmt.Errorf("writing evidence %s: %d of its %d sbom documents are stored", e.Digest, len(e.partSizes), len(e.parts))
	}
	if len(e.parts) == 0 {
		if err := decompressTo(w, e.content, e.Size); err != nil {
			return fmt.Errorf("writing evidence %s: %w", e.Digest, err)
		}
		return nil
	}
	// The stored content has a reference where each SBOM document stands.
	stored := e.Size
	for _, size := range e.partSizes {
		stored += int64(referenceLength) - size
	}
	var buffer bytes.Buffer
	if err := decompressTo(&buffer, e.content, stored); err != nil {
		return fmt.Errorf("writing evidence %s: %w", e.Digest, err)
	}
	content := buffer.Bytes()
	spans, err := documentSpans(content)
	if err != nil {
		return fmt.Errorf("writing evidence %s: %w", e.Digest, err)
	}
	if len(spans) != len(e.parts) {
		return fmt.Errorf("writing evidence %s: it names %d sbom documents and has %d", e.Digest, len(e.parts), len(spans))
	}
	rest := 0
	for i, at := range spans {
		if !bytes.Equal(content[at.start:at.end], reference(e.parts[i])) {
			return fmt.Errorf("writing evidence %s: sbom document %d is not the one it names", e.Digest, i)
		}
		if _, err := w.Write(content[rest:at.start]); err != nil {
			return err
		}
		var document []byte
		err := q.db.QueryRow(ctx, `SELECT content FROM evidence WHERE digest = $1 AND kind = 'sbom'`, e.parts[i]).Scan(&document)
		if err != nil {
			return fmt.Errorf("writing evidence %s: reading sbom document %s: %w", e.Digest, formatDigest(e.parts[i]), err)
		}
		if err := decompressTo(w, document, e.partSizes[i]); err != nil {
			return fmt.Errorf("writing evidence %s: sbom document %s: %w", e.Digest, formatDigest(e.parts[i]), err)
		}
		rest = at.end
	}
	_, err = w.Write(content[rest:])
	return err
}

// EvidenceSize returns the size of the stored evidence on disk in bytes, indexes
// included.
func (q Queries) EvidenceSize(ctx context.Context) (int64, error) {
	var size int64
	if err := q.db.QueryRow(ctx, `SELECT pg_total_relation_size('evidence')`).Scan(&size); err != nil {
		return 0, fmt.Errorf("reading the size of the evidence: %w", err)
	}
	return size, nil
}

// EvidenceSweep says what one call of [Store.SweepEvidence] did.
type EvidenceSweep struct {
	// Examined is the number of documents the call looked at.
	Examined int
	// Removed is the number of documents it removed, and Bytes their compressed size.
	Removed int
	Bytes   int64
	// Complete says that the call reached the last document: the next one starts over.
	Complete bool
}

// evidenceUnreferenced is the condition under which the document e is referenced by
// nothing: a report by no retained scan and by no scan state of an artifact, an SBOM
// document by no stored report.
const evidenceUnreferenced = `CASE e.kind
	WHEN 'report' THEN NOT EXISTS (SELECT 1 FROM scans s WHERE s.evidence_digest = e.digest)
		AND NOT EXISTS (SELECT 1 FROM artifact_scans a WHERE a.last_evidence_digest = e.digest)
	ELSE NOT EXISTS (SELECT 1 FROM evidence r WHERE r.parts <> '{}' AND r.parts @> ARRAY[e.digest])
END`

// SweepEvidence is the retention of evidence. It removes documents that were first
// delivered more than olderThan ago, by the clock of the database, and that nothing
// references any more: a report that neither a scan of the scan history nor the scan
// state of an artifact references, and an SBOM document that no stored report carries.
// With olderThan zero or negative nothing is removed: the default is to keep everything.
//
// A report loses its references when the scan history is dropped (DropExpiredPartitions
// of the scans) and a later report has taken its place as what the scan state of its
// artifact names. Evidence of what is still the last report of an artifact is kept
// however old it is, also when every scan that delivered it is gone from the history:
// it is what the findings of the artifact are derived from. An SBOM document goes one
// walk after the last report that carried it.
//
// One call looks at no more than limit documents, in the order of their digests, and
// the next call continues behind them: the place is kept in the database. A caller that
// calls it regularly walks through all evidence again and again, with a bounded cost
// per call that does not depend on how much is stored. When another process is at
// partition maintenance or at this, the call does nothing.
//
// This and the queue and the login state are all that the store deletes.
func (s *Store) SweepEvidence(ctx context.Context, olderThan time.Duration, limit int) (EvidenceSweep, error) {
	if olderThan <= 0 || limit <= 0 {
		return EvidenceSweep{}, nil
	}
	var sweep EvidenceSweep
	err := s.maintain(ctx, false, func(tx pgx.Tx) error {
		sweep = EvidenceSweep{}
		var after struct {
			Digest string `json:"digest"`
			Kind   string `json:"kind"`
		}
		var cursor []byte
		err := tx.QueryRow(ctx, `SELECT value FROM settings WHERE key = $1`, settingEvidenceSweep).Scan(&cursor)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil {
			if err := json.Unmarshal(cursor, &after); err != nil {
				return fmt.Errorf("the place of the last walk: %w", err)
			}
		}
		// Every digest sorts behind the empty one.
		afterDigest, err := hex.DecodeString(after.Digest)
		if err != nil {
			return fmt.Errorf("the place of the last walk: %w", err)
		}

		// The documents of this call, and which of them nothing references: read
		// without a lock, so that documents that stay are not written to.
		rows, err := tx.Query(ctx, `
			SELECT e.digest, e.kind, e.created_at < now() - $3::interval AND `+evidenceUnreferenced+`
			FROM evidence e
			WHERE (e.digest, e.kind) > ($1, $2)
			ORDER BY e.digest, e.kind LIMIT $4`, afterDigest, after.Kind, olderThan, limit)
		if err != nil {
			return err
		}
		var (
			digests      [][]byte
			kinds        []string
			digest       []byte
			kind         string
			unreferenced bool
		)
		_, err = pgx.ForEachRow(rows, []any{&digest, &kind, &unreferenced}, func() error {
			sweep.Examined++
			after.Digest, after.Kind = hex.EncodeToString(digest), kind
			if unreferenced {
				digests, kinds = append(digests, slices.Clone(digest)), append(kinds, kind)
			}
			return nil
		})
		if err != nil {
			return err
		}
		sweep.Complete = sweep.Examined < limit

		if len(digests) > 0 {
			// A document a commit is referencing at this moment is locked by it and
			// left out. With the others locked, no commit can come to reference one of
			// them before this transaction ends, and whatever referenced one before is
			// committed and seen by the statement that removes.
			rows, err := tx.Query(ctx, `
				SELECT e.digest, e.kind FROM evidence e
				JOIN unnest($1::bytea[], $2::text[]) AS d(digest, kind) ON e.digest = d.digest AND e.kind = d.kind
				ORDER BY e.digest, e.kind
				FOR UPDATE OF e SKIP LOCKED`, digests, kinds)
			if err != nil {
				return err
			}
			digests, kinds = nil, nil
			if _, err := pgx.ForEachRow(rows, []any{&digest, &kind}, func() error {
				digests, kinds = append(digests, slices.Clone(digest)), append(kinds, kind)
				return nil
			}); err != nil {
				return err
			}
			err = tx.QueryRow(ctx, `
				WITH removed AS (
					DELETE FROM evidence e USING unnest($1::bytea[], $2::text[]) AS d(digest, kind)
					WHERE e.digest = d.digest AND e.kind = d.kind AND `+evidenceUnreferenced+`
					RETURNING octet_length(e.content) AS bytes
				)
				SELECT count(*), COALESCE(sum(bytes), 0)::bigint FROM removed`, digests, kinds).Scan(&sweep.Removed, &sweep.Bytes)
			if err != nil {
				return err
			}
		}

		if sweep.Complete {
			// The next walk starts at the first document.
			after.Digest, after.Kind = "", ""
		}
		place, err := json.Marshal(after, ocmruntime.JSONOptions)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO settings (key, value) VALUES ($1, $2)
			ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = now()`, settingEvidenceSweep, place)
		return err
	})
	if err != nil {
		return EvidenceSweep{}, fmt.Errorf("sweeping evidence: %w", err)
	}
	return sweep, nil
}
