package store

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

// Kinds of event. The events table is the history and the audit log of the service:
// every change of a finding, an assessment, a rescoring, a policy, a task or a login is
// one row, written in the transaction of the change.
const (
	EventFindingOpened             = "finding.opened"
	EventFindingChanged            = "finding.changed"
	EventFindingResolved           = "finding.resolved"
	EventFindingReopened           = "finding.reopened"
	EventFindingDeleted            = "finding.deleted"
	EventAssessmentChanged         = "assessment.changed"
	EventExternalAssessmentChanged = "external_assessment.changed"
	EventRescoringCreated          = "rescoring.created"
	EventRescoringRevoked          = "rescoring.revoked"
	EventScanPolicyPut             = "scan_policy.put"
	EventScanPolicyDeleted         = "scan_policy.deleted"
	EventTriagePolicyActivated     = "triage_policy.activated"
	EventScanTaskTriggered         = "scan_task.triggered"
	EventScanTaskPriorityChanged   = "scan_task.priority_changed"
	EventScanTaskRetried           = "scan_task.retried"
	EventScanTaskDeleted           = "scan_task.deleted"
	EventMetadataPut               = "metadata.put"
	EventMetadataDeleted           = "metadata.deleted"
	EventAuthLogin                 = "auth.login"
	EventAuthLogout                = "auth.logout"
	EventImportLegacyEffective     = "import.legacy_effective"
	EventOperationCreated          = "operation.created"
	EventOperationFinished         = "operation.finished"
	// EventSourceWritebackWritten: a triage decision, or its withdrawal, was written to
	// the source of a finding (RecordWritebacks). It is about the finding and its
	// artifact; data: source, status, comment, previous_status.
	EventSourceWritebackWritten = "source_writeback.written"
	// EventScanEvidence: a scan whose report said something else than the one before
	// it references what the scanner delivered as its evidence (CommitScan with
	// evidence). It is about the scan and its artifact; data: scan_id, digest,
	// media_type, size and, when the report carried SBOM documents, sboms (their
	// digests).
	EventScanEvidence = "scan.evidence"
)

// ActorSystem is the actor of an event the service caused itself.
const ActorSystem = "system"

// Event is one entry of the history. The fields naming what the event is about are set
// as far as they apply.
type Event struct {
	// ID is assigned by the store.
	ID int64
	// At is when it happened. Left zero when appending, it is the time of the transaction.
	At   time.Time
	Kind string
	// Actor is a user id, "scanner/<name>" or ActorSystem.
	Actor string
	// Tenant is the tenant the event belongs to: for an event with a ResourceID the
	// tenant of that usage, which the store sets whatever is given here; otherwise the
	// tenant of the policy or rescoring it is about, and empty for the service as a whole.
	Tenant string

	ArtifactID  *int64
	ResourceID  *int64
	FindingID   *int64
	ScanID      *int64
	RescoringID string
	PolicyID    string

	// Data is a JSON object whose members depend on the kind; empty stands for "{}".
	Data jsontext.Value
}

// EventFilter selects events. An empty field does not restrict.
type EventFilter struct {
	// Visible restricts the list to the events the tenants may see; the zero value sees
	// nothing. What decides is what an event is about:
	//
	//   - an event that names an artifact and no resource (a finding that was opened,
	//     changed or resolved, what its source says about it) is visible with every
	//     tenant that has a usage of the artifact;
	//   - every other event is visible with the tenant it carries: for an event that
	//     names a resource (the assessment of a finding in a usage) the tenant of that
	//     usage, otherwise that of the policy or rescoring it is about, and the empty
	//     tenant for what concerns the service as a whole (operations, the triage
	//     policy in force, logins).
	//
	// The tenant an event of the first kind carries is not looked at. A principal that
	// sees the empty tenant therefore does not see the history of the findings and
	// assessments of other tenants, and a principal of one tenant sees the history of
	// the findings of its own resources.
	Visible Tenants
	Kinds   []string
	// ResourceIDs selects the events about these usages: the ones that name one of them,
	// and the ones that name no resource but an artifact one of them is. The history of a
	// usage is that of its assessments together with that of the findings of its artifact.
	ResourceIDs []int64
	FindingID   int64
	PolicyID    string
	// ServiceWide also shows the events about rescorings of the empty tenant, whatever
	// Visible names: such a rescoring decides findings of every tenant, so whoever holds
	// a reading role may read its history.
	ServiceWide bool
	// From and To bound the time of the events: From inclusive, To exclusive.
	From time.Time
	To   time.Time
}

// AppendEvent appends one event to the history.
func (q Queries) AppendEvent(ctx context.Context, e Event) error {
	return q.AppendEvents(ctx, []Event{e})
}

// AppendEvents appends events to the history with one statement.
func (q Queries) AppendEvents(ctx context.Context, events []Event) error {
	if len(events) == 0 {
		return nil
	}
	n := len(events)
	var (
		at          = make([]*time.Time, n)
		kind        = make([]string, n)
		actor       = make([]string, n)
		tenant      = make([]string, n)
		artifactID  = make([]*int64, n)
		resourceID  = make([]*int64, n)
		findingID   = make([]*int64, n)
		scanID      = make([]*int64, n)
		rescoringID = make([]*string, n)
		policyID    = make([]*string, n)
		data        = make([]string, n)
	)
	for i := range events {
		e := &events[i]
		if e.Kind == "" {
			return fmt.Errorf("appending events: event %d has no kind", i)
		}
		if !e.At.IsZero() {
			at[i] = &e.At
		}
		kind[i], actor[i], tenant[i] = e.Kind, e.Actor, e.Tenant
		artifactID[i], resourceID[i], findingID[i], scanID[i] = e.ArtifactID, e.ResourceID, e.FindingID, e.ScanID
		rescoringID[i], policyID[i] = nullIfEmpty(e.RescoringID), nullIfEmpty(e.PolicyID)
		data[i] = string(jsonOr(e.Data, "{}"))
	}
	// An event that names a resource carries the tenant of that usage, whatever the
	// caller gave: its visibility is read off the event alone.
	_, err := q.db.Exec(ctx, `
INSERT INTO events (at, kind, actor, tenant, artifact_id, resource_id, finding_id, scan_id, rescoring_id, policy_id, data)
SELECT COALESCE(e.at, now()), e.kind, e.actor,
       COALESCE((SELECT r.tenant FROM resources r WHERE r.id = e.resource_id), e.tenant),
       e.artifact_id, e.resource_id, e.finding_id, e.scan_id, e.rescoring_id::uuid, e.policy_id, e.data::jsonb
FROM unnest($1::timestamptz[], $2::text[], $3::text[], $4::text[], $5::bigint[], $6::bigint[], $7::bigint[],
            $8::bigint[], $9::text[], $10::text[], $11::text[])
     AS e(at, kind, actor, tenant, artifact_id, resource_id, finding_id, scan_id, rescoring_id, policy_id, data)`,
		at, kind, actor, tenant, artifactID, resourceID, findingID, scanID, rescoringID, policyID, data)
	if err != nil {
		return fmt.Errorf("appending %d event(s): %w", n, err)
	}
	return nil
}

func scanEvent(row pgx.Row) (Event, error) {
	var e Event
	err := row.Scan(&e.ID, &e.At, &e.Kind, &e.Actor, &e.Tenant, &e.ArtifactID, &e.ResourceID, &e.FindingID, &e.ScanID,
		&e.RescoringID, &e.PolicyID, (*[]byte)(&e.Data))
	return e, err
}

const pageEvents = "events"

// ListEvents returns one page of the events matching the filter, newest first.
func (q Queries) ListEvents(ctx context.Context, f EventFilter, page Page) ([]Event, string, error) {
	var c conditions
	if !f.Visible.all {
		visible := c.arg(f.Visible.arg())
		condition := `CASE
			WHEN e.resource_id IS NULL AND e.artifact_id IS NOT NULL THEN ` + usageVisible("e.artifact_id", visible) + `
			ELSE e.tenant = ANY(` + visible + `::text[]) END`
		if f.ServiceWide {
			condition = "(" + condition + " OR (e.tenant = '' AND e.rescoring_id IS NOT NULL AND e.resource_id IS NULL AND e.artifact_id IS NULL))"
		}
		c.sql = append(c.sql, condition)
	}
	if len(f.Kinds) > 0 {
		c.add("e.kind = ANY(?::text[])", f.Kinds)
	}
	if len(f.ResourceIDs) > 0 {
		// Two conditions, so that each can use its index.
		ids := c.arg(f.ResourceIDs)
		c.sql = append(c.sql, `((e.resource_id IS NOT NULL AND e.resource_id = ANY(`+ids+`::bigint[]))
			OR (e.resource_id IS NULL AND e.artifact_id IS NOT NULL AND e.artifact_id = ANY(ARRAY(
				SELECT fr.artifact_id FROM resources fr WHERE fr.id = ANY(`+ids+`::bigint[]) AND fr.artifact_id IS NOT NULL))))`)
	}
	if f.FindingID != 0 {
		c.add("e.finding_id = ?", f.FindingID)
	}
	if f.PolicyID != "" {
		c.add("e.policy_id = ?", f.PolicyID)
	}
	if !f.From.IsZero() {
		c.add("e.at >= ?", f.From)
	}
	if !f.To.IsZero() {
		c.add("e.at < ?", f.To)
	}
	if token, err := parsePageToken(pageEvents, page.Token, 2); err != nil {
		return nil, "", err
	} else if token != nil {
		beforeAt, err := parseTokenTime(token[0])
		if err != nil {
			return nil, "", err
		}
		beforeID, err := parseTokenInt(token[1])
		if err != nil {
			return nil, "", err
		}
		at := c.arg(beforeAt)
		c.sql = append(c.sql, "(e.at, e.id) < ("+at+", "+c.arg(beforeID)+")")
	}

	limit := page.limit()
	rows, err := q.db.Query(ctx, `
		SELECT e.id, e.at, e.kind, e.actor, e.tenant, e.artifact_id, e.resource_id, e.finding_id, e.scan_id,
		       COALESCE(e.rescoring_id::text, ''), COALESCE(e.policy_id, ''), e.data
		FROM events e`+c.where()+` ORDER BY e.at DESC, e.id DESC LIMIT `+strconv.Itoa(limit+1), c.args...)
	events, err := collect(rows, err, scanEvent)
	if err != nil {
		return nil, "", fmt.Errorf("listing events: %w", err)
	}
	next := ""
	if len(events) > limit {
		events = events[:limit]
		last := events[limit-1]
		next = pageToken(pageEvents, formatTokenTime(last.At), strconv.FormatInt(last.ID, 10))
	}
	return events, next, nil
}
