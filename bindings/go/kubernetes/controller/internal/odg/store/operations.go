package store

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

// OperationKind is the kind of a long-running piece of work.
type OperationKind string

// Kinds of operation.
const (
	// OperationTriagePolicyActivation re-assesses everything under a new triage policy.
	// Its subject is the hash of that policy.
	OperationTriagePolicyActivation OperationKind = "triage_policy_activation"
	// OperationLegacyImport imports a legacy database. Its subject is the fingerprint of
	// the source.
	OperationLegacyImport OperationKind = "legacy_import"
	// OperationRematchWave is the wave of match tasks after a scanner's vulnerability
	// database changed. Its subject is the scanner.
	OperationRematchWave OperationKind = "rematch_wave"
)

// OperationState is the state of an operation.
type OperationState string

// States of an operation. Pending and running are the active ones.
const (
	OperationPending   OperationState = "pending"
	OperationRunning   OperationState = "running"
	OperationSucceeded OperationState = "succeeded"
	OperationFailed    OperationState = "failed"
	// OperationSuperseded is the end of a re-match wave that a newer wave overtook.
	OperationSuperseded OperationState = "superseded"
)

// Operation is long-running work with progress. Rows are history: they are never
// deleted.
type Operation struct {
	ID      int64
	Kind    OperationKind
	Subject string
	State   OperationState
	// Cursor is the position to resume from, a JSON object the kind defines. It is
	// written in the transaction of the batch it describes.
	Cursor    jsontext.Value
	Processed int64
	// Total is how much there is to process, nil when that is not known.
	Total       *int64
	Actor       string
	Traceparent string
	// LeaseOwner is the process running the operation, empty for an operation that no
	// process holds (pending, finished, or tracked rather than run, as a re-match wave).
	LeaseOwner     string
	LeaseExpiresAt *time.Time
	CreatedAt      time.Time
	StartedAt      *time.Time
	FinishedAt     *time.Time
	// Error is why the operation failed, empty otherwise.
	Error string
}

// NewOperation is an operation to create.
type NewOperation struct {
	Kind    OperationKind
	Subject string
	// State is OperationPending for work that a runner claims with ClaimOperation, or
	// OperationRunning for work its creator tracks itself; empty is OperationPending.
	State OperationState
	// Cursor is the initial cursor; empty stands for "{}".
	Cursor jsontext.Value
	Total  *int64
	// Actor is who asked for it; empty is ActorSystem.
	Actor       string
	Traceparent string
}

// OperationProgress is what AdvanceOperation records.
type OperationProgress struct {
	// Cursor replaces the stored cursor when it is not empty.
	Cursor    jsontext.Value
	Processed int64
	// Total replaces the stored total when it is not nil.
	Total *int64
}

// OperationFilter selects operations. An empty field does not restrict.
type OperationFilter struct {
	Kinds   []OperationKind
	States  []OperationState
	Subject string
}

// operationEvent is the data of the events about an operation.
type operationEvent struct {
	Kind      OperationKind  `json:"kind"`
	Subject   string         `json:"subject"`
	State     OperationState `json:"state"`
	Processed int64          `json:"processed"`
	Total     *int64         `json:"total"`
	Error     string         `json:"error"`
}

const operationColumns = `o.id, o.kind, o.subject, o.state, o.cursor, o.processed, o.total, o.actor,
	COALESCE(o.traceparent, ''), COALESCE(o.lease_owner, ''), o.lease_expires_at, o.created_at, o.started_at,
	o.finished_at, COALESCE(o.error, '')`

func scanOperation(row pgx.Row) (Operation, error) {
	var o Operation
	err := row.Scan(&o.ID, &o.Kind, &o.Subject, &o.State, (*[]byte)(&o.Cursor), &o.Processed, &o.Total, &o.Actor,
		&o.Traceparent, &o.LeaseOwner, &o.LeaseExpiresAt, &o.CreatedAt, &o.StartedAt, &o.FinishedAt, &o.Error)
	return o, err
}

func (q Queries) appendOperationEvent(ctx context.Context, kind string, o *Operation) error {
	data, err := json.Marshal(operationEvent{
		Kind: o.Kind, Subject: o.Subject, State: o.State, Processed: o.Processed, Total: o.Total, Error: o.Error,
	}, ocmruntime.JSONOptions)
	if err != nil {
		return err
	}
	return q.AppendEvent(ctx, Event{Kind: kind, Actor: o.Actor, Data: data})
}

// CreateOperation creates an operation and writes its operation.created event.
//
// There is at most one active operation per kind and subject, and at most one active
// triage policy activation whatever its subject: otherwise ErrOperationActive.
func (q Queries) CreateOperation(ctx context.Context, in NewOperation) (*Operation, error) {
	state := in.State
	if state == "" {
		state = OperationPending
	}
	if state != OperationPending && state != OperationRunning {
		return nil, fmt.Errorf("creating a %s operation: it cannot start in state %q", in.Kind, state)
	}
	actor := in.Actor
	if actor == "" {
		actor = ActorSystem
	}
	var operation *Operation
	err := q.atomic(ctx, func(q Queries) error {
		var err error
		// Without a conflict target the insert yields to either unique index.
		operation, err = one(q.db.QueryRow(ctx, `
INSERT INTO operations AS o (kind, subject, state, cursor, total, actor, traceparent, started_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, CASE WHEN $3 = 'running' THEN now() END)
ON CONFLICT DO NOTHING
RETURNING `+operationColumns,
			in.Kind, in.Subject, state, jsonOr(in.Cursor, "{}"), in.Total, actor, nullIfEmpty(in.Traceparent)), scanOperation)
		if err != nil {
			return err
		}
		if operation == nil {
			return ErrOperationActive
		}
		return q.appendOperationEvent(ctx, EventOperationCreated, operation)
	})
	if errors.Is(err, ErrOperationActive) {
		return nil, ErrOperationActive
	}
	if err != nil {
		return nil, fmt.Errorf("creating a %s operation for %q: %w", in.Kind, in.Subject, err)
	}
	return operation, nil
}

// ClaimOperation takes the oldest operation of one of the kinds that is pending, or
// running with an expired lease (its runner is gone), and returns it running and leased
// to owner; nil when there is none. The runner resumes from Operation.Cursor.
func (q Queries) ClaimOperation(ctx context.Context, kinds []OperationKind, owner string, lease time.Duration) (*Operation, error) {
	if owner == "" {
		return nil, errors.New("claiming an operation: the owner is empty")
	}
	operation, err := one(q.db.QueryRow(ctx, `
UPDATE operations o SET state = 'running', lease_owner = $2, lease_expires_at = now() + $3::interval,
	started_at = COALESCE(o.started_at, now())
WHERE o.id = (
	SELECT id FROM operations
	WHERE kind = ANY($1::text[]) AND (state = 'pending' OR (state = 'running' AND lease_expires_at < now()))
	ORDER BY id
	LIMIT 1
	FOR UPDATE SKIP LOCKED
)
RETURNING `+operationColumns, kindNames(kinds), owner, lease), scanOperation)
	if err != nil {
		return nil, fmt.Errorf("claiming an operation: %w", err)
	}
	return operation, nil
}

// ClaimOperationBySubject is ClaimOperation for the one operation of a kind and subject:
// it takes the active operation of that kind and subject when it is pending, or running
// with an expired lease, and returns it running and leased to owner; nil when there is
// none to take (no active one, or one that another runner holds). It is how a runner
// that works on one thing, such as the import of one source, takes its own operation
// and no other of the kind.
func (q Queries) ClaimOperationBySubject(ctx context.Context, kind OperationKind, subject, owner string, lease time.Duration) (*Operation, error) {
	if owner == "" {
		return nil, errors.New("claiming an operation: the owner is empty")
	}
	// At most one operation of a kind and subject is active (operations_active_idx).
	operation, err := one(q.db.QueryRow(ctx, `
UPDATE operations o SET state = 'running', lease_owner = $3, lease_expires_at = now() + $4::interval,
	started_at = COALESCE(o.started_at, now())
WHERE o.id = (
	SELECT id FROM operations
	WHERE kind = $1 AND subject = $2 AND (state = 'pending' OR (state = 'running' AND lease_expires_at < now()))
	ORDER BY id
	LIMIT 1
	FOR UPDATE SKIP LOCKED
)
RETURNING `+operationColumns, string(kind), subject, owner, lease), scanOperation)
	if err != nil {
		return nil, fmt.Errorf("claiming the %s operation for %q: %w", kind, subject, err)
	}
	return operation, nil
}

// AdvanceOperation records the progress of a running operation and extends its lease.
// Called in the transaction of a batch, it makes the batch and the position after it one
// change: a runner that resumes from the cursor repeats nothing and skips nothing.
//
// owner is the lease owner, or empty for an operation nobody holds. ErrLeaseLost means
// the operation is no longer the caller's to run (another process took it over, or it
// is finished): the batch must be rolled back and the runner stop.
func (q Queries) AdvanceOperation(ctx context.Context, id int64, owner string, progress OperationProgress, lease time.Duration) error {
	var cursor []byte
	if len(progress.Cursor) > 0 {
		cursor = progress.Cursor
	}
	tag, err := q.db.Exec(ctx, `
UPDATE operations SET
	cursor = COALESCE($3::jsonb, cursor),
	processed = $4,
	total = COALESCE($5, total),
	lease_expires_at = CASE WHEN lease_owner IS NULL THEN NULL ELSE now() + $6::interval END
WHERE id = $1 AND state = 'running' AND lease_owner IS NOT DISTINCT FROM NULLIF($2, '')`,
		id, owner, cursor, progress.Processed, progress.Total, lease)
	if err != nil {
		return fmt.Errorf("advancing operation %d: %w", id, err)
	}
	if tag.RowsAffected() == 0 {
		return ErrLeaseLost
	}
	return nil
}

// FinishOperation ends an active operation in state succeeded, failed (with errText) or
// superseded and writes its operation.finished event. owner is as for AdvanceOperation;
// ErrLeaseLost when the operation is not the caller's or not active any more.
func (q Queries) FinishOperation(ctx context.Context, id int64, owner string, state OperationState, errText string) error {
	switch state {
	case OperationSucceeded, OperationFailed, OperationSuperseded:
	default:
		return fmt.Errorf("finishing operation %d: %q is not a final state", id, state)
	}
	err := q.atomic(ctx, func(q Queries) error {
		operation, err := one(q.db.QueryRow(ctx, `
UPDATE operations o SET state = $3, error = NULLIF($4, ''), finished_at = now(), lease_owner = NULL, lease_expires_at = NULL
WHERE o.id = $1 AND o.state IN ('pending', 'running') AND o.lease_owner IS NOT DISTINCT FROM NULLIF($2, '')
RETURNING `+operationColumns, id, owner, state, errText), scanOperation)
		if err != nil {
			return err
		}
		if operation == nil {
			return ErrLeaseLost
		}
		return q.appendOperationEvent(ctx, EventOperationFinished, operation)
	})
	if errors.Is(err, ErrLeaseLost) {
		return ErrLeaseLost
	}
	if err != nil {
		return fmt.Errorf("finishing operation %d: %w", id, err)
	}
	return nil
}

// GetOperation returns an operation by id.
func (q Queries) GetOperation(ctx context.Context, id int64) (*Operation, error) {
	return found(one(q.db.QueryRow(ctx, `SELECT `+operationColumns+` FROM operations o WHERE o.id = $1`, id), scanOperation))
}

const pageOperations = "operations"

// ListOperations returns one page of the operations matching the filter, newest first.
func (q Queries) ListOperations(ctx context.Context, f OperationFilter, page Page) ([]Operation, string, error) {
	var c conditions
	if len(f.Kinds) > 0 {
		c.add("o.kind = ANY(?::text[])", kindNames(f.Kinds))
	}
	if len(f.States) > 0 {
		states := make([]string, len(f.States))
		for i, s := range f.States {
			states[i] = string(s)
		}
		c.add("o.state = ANY(?::text[])", states)
	}
	if f.Subject != "" {
		c.add("o.subject = ?", f.Subject)
	}
	if token, err := parsePageToken(pageOperations, page.Token, 1); err != nil {
		return nil, "", err
	} else if token != nil {
		before, err := parseTokenInt(token[0])
		if err != nil {
			return nil, "", err
		}
		c.add("o.id < ?", before)
	}

	limit := page.limit()
	rows, err := q.db.Query(ctx, `SELECT `+operationColumns+` FROM operations o`+c.where()+
		` ORDER BY o.id DESC LIMIT `+strconv.Itoa(limit+1), c.args...)
	operations, err := collect(rows, err, scanOperation)
	if err != nil {
		return nil, "", fmt.Errorf("listing operations: %w", err)
	}
	next := ""
	if len(operations) > limit {
		operations = operations[:limit]
		next = pageToken(pageOperations, strconv.FormatInt(operations[limit-1].ID, 10))
	}
	return operations, next, nil
}

func kindNames(kinds []OperationKind) []string {
	names := make([]string, len(kinds))
	for i, k := range kinds {
		names[i] = string(k)
	}
	return names
}
