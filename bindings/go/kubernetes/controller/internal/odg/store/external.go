package store

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// ExternalAssessment is what the source of a finding says about it: the triage state a
// system ODG does not control keeps, for example a remediation status of Black Duck. It
// is stored beside the finding, as the source reports it. What it means, and whether it
// changes the effective state, decides the triage policy (triage.Policy.ExternalFor).
type ExternalAssessment struct {
	// Source is the datasource of the finding.
	Source string
	// Status is the status literal of the source.
	Status  string
	Comment string
	// Automated says that the automation of the source set the status, not a person.
	Automated bool
	// SourceUpdatedAt is when the source says the status was set, nil when it gives none.
	SourceUpdatedAt *time.Time
	// ObservedAt is when ODG first saw this state.
	ObservedAt time.Time
	// Raw is the payload of the source, a JSON object.
	Raw jsontext.Value
}

// SourceAssessment returns the assessment in the form triage reads
// (triage.Policy.ExternalFor); nil for a nil assessment.
func (e *ExternalAssessment) SourceAssessment() *scan.SourceAssessment {
	if e == nil {
		return nil
	}
	source := &scan.SourceAssessment{Status: e.Status, Comment: e.Comment, Automated: e.Automated, Raw: e.Raw}
	if e.SourceUpdatedAt != nil {
		source.UpdatedAt = *e.SourceUpdatedAt
	}
	return source
}

// externalInput is the assessment a report carries for one finding.
type externalInput struct {
	Type            string         `json:"type"`
	Key             string         `json:"key"`
	Status          string         `json:"status"`
	Comment         string         `json:"comment"`
	Automated       bool           `json:"automated"`
	SourceUpdatedAt *time.Time     `json:"source_updated_at"`
	Raw             jsontext.Value `json:"raw"`
}

// putExternalAssessments stores the assessments the observations of a report carry for
// the findings of an artifact. A row is written, with the time it was observed and an
// external_assessment.changed event holding the state before, only when status, comment,
// automated or the time the source gives differ from what is stored or nothing is
// stored. An observation without assessment leaves what is stored alone.
func (q Queries) putExternalAssessments(
	ctx context.Context, artifactID int64, source, actor string, scanID int64, observations []triage.Observation,
) ([]ExternalChange, error) {
	var input []externalInput
	for i := range observations {
		o := &observations[i]
		if o.Assessment == nil {
			continue
		}
		entry := externalInput{
			Type: string(o.Type), Key: o.Key, Status: o.Assessment.Status, Comment: o.Assessment.Comment,
			Automated: o.Assessment.Automated, SourceUpdatedAt: timeOrNil(o.Assessment.UpdatedAt), Raw: o.Assessment.Raw,
		}
		if len(entry.Raw) == 0 {
			entry.Raw = jsontext.Value("{}")
		}
		input = append(input, entry)
	}
	if len(input) == 0 {
		return nil, nil
	}
	document, err := json.Marshal(input, ocmruntime.JSONOptions)
	if err != nil {
		return nil, fmt.Errorf("storing external assessments: %w", err)
	}
	rows, err := q.db.Query(ctx, `
WITH input AS MATERIALIZED (
	SELECT f.id AS finding_id, i.status, i.comment, i.automated, i.source_updated_at, i.raw
	FROM jsonb_to_recordset($3::jsonb) AS i(type text, key text, status text, comment text, automated boolean,
		source_updated_at timestamptz, raw jsonb)
	JOIN findings f ON f.artifact_id = $1 AND f.datasource = $2 AND f.type = i.type AND f.key = i.key
), before AS MATERIALIZED (
	SELECT e.finding_id, e.status, e.comment, e.automated, e.source_updated_at
	FROM external_assessments e JOIN input i ON i.finding_id = e.finding_id
	WHERE e.source = $2
), written AS (
	INSERT INTO external_assessments AS e (finding_id, source, status, comment, automated, source_updated_at, raw)
	SELECT i.finding_id, $2, i.status, i.comment, i.automated, i.source_updated_at, i.raw FROM input i
	ORDER BY i.finding_id
	ON CONFLICT (finding_id, source) DO UPDATE SET
		status = EXCLUDED.status, comment = EXCLUDED.comment, automated = EXCLUDED.automated,
		source_updated_at = EXCLUDED.source_updated_at, raw = EXCLUDED.raw, observed_at = now()
	WHERE (e.status, e.comment, e.automated, e.source_updated_at)
	      IS DISTINCT FROM (EXCLUDED.status, EXCLUDED.comment, EXCLUDED.automated, EXCLUDED.source_updated_at)
	RETURNING e.finding_id, e.status, e.comment, e.automated, e.source_updated_at
), recorded AS (
	INSERT INTO events (kind, actor, artifact_id, finding_id, scan_id, data)
	SELECT $4, $5, $1, w.finding_id, $6, jsonb_build_object(
		'source', $2::text,
		'previous', CASE WHEN b.finding_id IS NULL THEN NULL ELSE jsonb_build_object(
			'status', b.status, 'comment', b.comment, 'automated', b.automated, 'source_updated_at', b.source_updated_at) END,
		'status', w.status, 'comment', w.comment, 'automated', w.automated, 'source_updated_at', w.source_updated_at)
	FROM written w LEFT JOIN before b ON b.finding_id = w.finding_id
)
SELECT finding_id, status, automated FROM written ORDER BY finding_id`,
		artifactID, source, document, EventExternalAssessmentChanged, actor, scanID)
	changes, err := collect(rows, err, func(row pgx.Row) (ExternalChange, error) {
		var change ExternalChange
		err := row.Scan(&change.FindingID, &change.Status, &change.Automated)
		return change, err
	})
	if err != nil {
		return nil, fmt.Errorf("storing external assessments: %w", err)
	}
	return changes, nil
}
