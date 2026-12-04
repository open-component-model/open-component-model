package store

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"ocm.software/open-component-model/bindings/go/scan"
)

// TaskKind is what a task of the work queue does.
type TaskKind string

// Kinds of task.
const (
	// TaskResolve downloads a resource whose descriptor carries no digest and links it
	// to the artifact it is.
	TaskResolve TaskKind = "resolve"
	// TaskContent scans the content of an artifact a scanner has not seen yet.
	TaskContent TaskKind = "content"
	// TaskMatch scans an artifact again from its stored SBOMs.
	TaskMatch TaskKind = "match"
	// TaskWriteback writes the triage decisions that are pending for the findings of an
	// artifact to the source of a scanner (PendingWritebacks, RecordWritebacks). It is
	// no scan and has a lane of its own: there is one such task per scanner and
	// artifact beside the content or match task of the two, it is claimed with
	// ClaimWriteback and never with Claim, and the store enqueues it itself, when the
	// state a source is to hold changes. Whatever a task can be asked to do otherwise
	// (Heartbeat, Release, Fail, Retry, DeleteTasks) applies to it as to every task.
	TaskWriteback TaskKind = "writeback"
)

// TaskState is where a task is in its life. A finished task has no state: it is deleted.
type TaskState string

// States of a task.
const (
	TaskPending TaskState = "pending"
	TaskRunning TaskState = "running"
	// TaskWaiting is the state of a task an asynchronous scanner accepted: its result is
	// polled later.
	TaskWaiting TaskState = "waiting"
	TaskFailed  TaskState = "failed"
)

// Priority orders the tasks of a scanner. A higher value is claimed first.
type Priority int16

// The four priorities.
const (
	PriorityLow      Priority = 1
	PriorityMedium   Priority = 2
	PriorityHigh     Priority = 4
	PriorityCritical Priority = 8
)

// Valid reports whether p is one of the four priorities.
func (p Priority) Valid() bool {
	switch p {
	case PriorityLow, PriorityMedium, PriorityHigh, PriorityCritical:
		return true
	default:
		return false
	}
}

// String returns the name of the priority as the API spells it.
func (p Priority) String() string {
	switch p {
	case PriorityLow:
		return "low"
	case PriorityMedium:
		return "medium"
	case PriorityHigh:
		return "high"
	case PriorityCritical:
		return "critical"
	default:
		return "priority(" + strconv.Itoa(int(p)) + ")"
	}
}

// ParsePriority is the inverse of Priority.String.
func ParsePriority(name string) (Priority, error) {
	for _, p := range []Priority{PriorityLow, PriorityMedium, PriorityHigh, PriorityCritical} {
		if p.String() == name {
			return p, nil
		}
	}
	return 0, fmt.Errorf("unknown priority %q: use low, medium, high or critical", name)
}

// Causes of a task: why it was enqueued.
const (
	CauseExpansion  = "expansion"
	CauseResolve    = "resolve"
	CauseRematch    = "rematch"
	CauseResync     = "resync"
	CauseChangeFeed = "change_feed"
	CauseTrigger    = "trigger"
	CauseRetry      = "retry"
	// CauseWriteback is the cause of a write-back task, and of the match task that
	// reads an artifact again after decisions were written to the source of its scanner.
	CauseWriteback = "writeback"
)

// Task is one task of the work queue.
type Task struct {
	ID   int64
	Kind TaskKind
	// Scanner is the scanner the task is for, empty for a resolve task.
	Scanner string
	// ArtifactID is the artifact of a content or match task.
	ArtifactID *int64
	// ResourceID is the resource of a resolve task.
	ResourceID *int64
	// Digest is the digest of the artifact, empty for a resolve task.
	Digest   string
	Mode     scan.Mode
	Priority Priority
	State    TaskState
	// EnqueuedAt is since when the task has been asked for.
	EnqueuedAt time.Time
	// NotBefore is the earliest time the task is claimed.
	NotBefore time.Time
	// Attempts counts how often the work was started.
	Attempts int
	// LeaseOwner is who runs the task, empty when nobody does.
	LeaseOwner     string
	LeaseExpiresAt *time.Time
	// ExternalID is the id an asynchronous scanner gave the scan, empty when there is none.
	ExternalID string
	// Details is what whoever requested the scan under ExternalID decided then and
	// wants to find again when it reads the report: a small JSON object (see Wait).
	// Nil when there is none, and always without an ExternalID.
	Details jsontext.Value
	// Traceparent is the trace context of what caused the task.
	Traceparent string
	// TraceLink says that the task's span links to Traceparent instead of being its child.
	TraceLink bool
	Cause     string
	// Rerun says that the task was asked for again while it was running.
	Rerun bool
	// LastError is the error of the last attempt, empty when there is none.
	LastError string
}

// NewTask is a task to enqueue.
type NewTask struct {
	Kind TaskKind
	// Scanner is required for content and match tasks and empty for resolve tasks.
	Scanner string
	// ArtifactID is the artifact of a content or match task.
	ArtifactID int64
	// ResourceID is the resource of a resolve task.
	ResourceID int64
	// Mode is how a content task prepares its target; empty is scan.DefaultMode.
	Mode scan.Mode
	// ModeOfPolicy says that Mode is what a scan policy wants for the artifact, and not
	// merely what somebody asked for once: a content task that had failed and that the
	// request revives then takes Mode. Without it such a task keeps the mode it has.
	ModeOfPolicy bool
	Priority     Priority
	Cause        string
	// Traceparent is the trace context of what causes the task.
	Traceparent string
	// TraceLink makes the task's span link to Traceparent instead of becoming its child.
	TraceLink bool
	// RerunIfRunning says what happens when the task exists and is running or waiting.
	// Without it the request is satisfied by the run in progress. With it the task runs
	// once more after that run: for a request about something the run in progress cannot
	// have seen (a refreshed vulnerability database, a change the source announced).
	RerunIfRunning bool
}

// TaskFilter selects tasks. An empty field does not restrict.
type TaskFilter struct {
	// Visible restricts the list to tasks of resources the tenants may see; the zero
	// value sees nothing.
	Visible Tenants
	Scanner string
	Kind    TaskKind
	States  []TaskState
	// Digest selects the tasks of one artifact.
	Digest string
}

// TaskCount is the number of tasks of one kind, scanner and state.
type TaskCount struct {
	Kind    TaskKind
	Scanner string
	State   TaskState
	Count   int64
}

// Lane is one lane of the queue with pending work: the tasks of one kind and scanner.
type Lane struct {
	Kind    TaskKind
	Scanner string
	// EnqueuedAt is the enqueue time of the oldest pending task of the lane that is due.
	EnqueuedAt time.Time
}

const taskColumns = `t.id, t.kind, t.scanner, t.artifact_id, t.resource_id, COALESCE(a.digest, ''), t.mode, t.priority,
	t.state, t.enqueued_at, t.not_before, t.attempts, COALESCE(t.lease_owner, ''), t.lease_expires_at,
	COALESCE(t.external_id, ''), t.details, COALESCE(t.traceparent, ''), t.trace_link, t.cause, t.rerun, COALESCE(t.last_error, '')`

// taskFrom selects from the table; taskFromChanged from a CTE named t that holds rows a
// statement changed.
const (
	taskFrom        = ` FROM scan_tasks t LEFT JOIN artifacts a ON a.id = t.artifact_id`
	taskFromChanged = ` FROM t LEFT JOIN artifacts a ON a.id = t.artifact_id`
)

func scanTask(row pgx.Row) (Task, error) {
	var t Task
	err := row.Scan(&t.ID, &t.Kind, &t.Scanner, &t.ArtifactID, &t.ResourceID, &t.Digest, &t.Mode, &t.Priority,
		&t.State, &t.EnqueuedAt, &t.NotBefore, &t.Attempts, &t.LeaseOwner, &t.LeaseExpiresAt,
		&t.ExternalID, (*[]byte)(&t.Details), &t.Traceparent, &t.TraceLink, &t.Cause, &t.Rerun, &t.LastError)
	return t, err
}

// What an enqueue does to a task that exists already. A row is only written when
// something changes, so that enqueueing what is queued is cheap. The mode is that of
// the request when the request makes a match task a content task, and when it speaks
// for a scan policy ($11, NewTask.ModeOfPolicy) and revives a content task that had
// failed: a policy whose mode was changed gets its artifacts scanned in the new mode.
// A task that is queued or running keeps the mode it was queued with.
const enqueueConflict = ` DO UPDATE SET
	priority = GREATEST(q.priority, EXCLUDED.priority),
	kind = CASE WHEN q.kind = 'content' THEN 'content' ELSE EXCLUDED.kind END,
	mode = CASE WHEN EXCLUDED.kind = 'content' AND (q.kind <> 'content' OR (q.state = 'failed' AND $11)) THEN EXCLUDED.mode ELSE q.mode END,
	state = CASE WHEN q.state = 'failed' THEN 'pending' ELSE q.state END,
	attempts = CASE WHEN q.state = 'failed' THEN 0 ELSE q.attempts END,
	enqueued_at = CASE WHEN q.state = 'failed' THEN now() ELSE q.enqueued_at END,
	not_before = CASE WHEN q.state = 'failed' THEN now() ELSE q.not_before END,
	rerun = q.rerun OR ($9 AND q.state IN ('running', 'waiting')),
	cause = CASE WHEN q.state = 'failed' OR ($9 AND q.state IN ('running', 'waiting')) THEN EXCLUDED.cause ELSE q.cause END,
	traceparent = CASE WHEN q.state = 'failed' OR ($9 AND q.state IN ('running', 'waiting')) THEN EXCLUDED.traceparent ELSE q.traceparent END,
	trace_link = CASE WHEN q.state = 'failed' OR ($9 AND q.state IN ('running', 'waiting')) THEN EXCLUDED.trace_link ELSE q.trace_link END
WHERE EXCLUDED.priority > q.priority
   OR (q.kind <> 'content' AND EXCLUDED.kind = 'content')
   OR q.state = 'failed'
   OR ($9 AND q.state IN ('running', 'waiting') AND NOT q.rerun)
RETURNING *`

// taskChange is a statement that enqueues, ends or revives tasks, in its two forms: as
// it runs in a transaction, where the summaries it makes stale are marked at the commit,
// and as it runs alone, where the marks are part of it. Each is put together once.
type taskChange struct {
	inTx, alone string
}

// countTasks makes a change that reports how many tasks it changed from a WITH clause
// whose last part, t, holds the changed tasks with their artifact_id and resource_id.
func countTasks(with string) taskChange {
	return taskChange{
		inTx:  with + ` SELECT t.artifact_id, t.resource_id FROM t`,
		alone: with + markTasks + ` SELECT count(*) FROM t`,
	}
}

// returnTask makes a change of at most one task that returns the task: t holds all of
// its columns.
func returnTask(with string) taskChange {
	const task = ` SELECT ` + taskColumns + taskFromChanged
	return taskChange{inTx: with + task, alone: with + markTasks + task}
}

// changeTasks runs a statement that enqueues, ends or revives tasks and makes the
// summaries of the policies those tasks matter to stale: a summary counts the tasks that
// are open and those that failed. It returns the number of tasks that were changed.
//
// In a transaction the summaries are marked when it commits. Outside one the marks are
// part of the statement, which is then the whole change: one round trip.
func (q Queries) changeTasks(ctx context.Context, change taskChange, args ...any) (int64, error) {
	var changed int64
	if q.tx {
		rows, err := q.db.Query(ctx, change.inTx, args...)
		if err != nil {
			return 0, err
		}
		var artifactID, resourceID *int64
		_, err = pgx.ForEachRow(rows, []any{&artifactID, &resourceID}, func() error {
			q.stale.task(artifactID, resourceID)
			changed++
			return nil
		})
		return changed, err
	}
	err := q.single(ctx, func() error {
		return q.db.QueryRow(ctx, change.alone, args...).Scan(&changed)
	})
	return changed, err
}

// changeTask is changeTasks for a statement that changes at most one task: it returns
// the task, or nil when none was changed.
func (q Queries) changeTask(ctx context.Context, change taskChange, args ...any) (*Task, error) {
	if q.tx {
		task, err := one(q.db.QueryRow(ctx, change.inTx, args...), scanTask)
		if err == nil && task != nil {
			q.stale.task(task.ArtifactID, task.ResourceID)
		}
		return task, err
	}
	var task *Task
	err := q.single(ctx, func() error {
		var err error
		task, err = one(q.db.QueryRow(ctx, change.alone, args...), scanTask)
		return err
	})
	return task, err
}

// The statements of Enqueue, for the task of a scanner and an artifact and for the task
// that resolves a resource: the request, and the read of a task that the request
// changed nothing about.
const (
	enqueueInto = `
WITH t AS (
	INSERT INTO scan_tasks AS q (kind, scanner, artifact_id, resource_id, mode, priority, cause, traceparent, trace_link)
	VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $10)
	ON CONFLICT `
	enqueueMerge = enqueueConflict + `
)`
	readArtifactTask = `SELECT ` + taskColumns + taskFrom + ` WHERE t.scanner = $1 AND t.artifact_id = $2 AND t.kind <> 'writeback'`
	readResolveTask  = `SELECT ` + taskColumns + taskFrom + ` WHERE t.kind = 'resolve' AND t.resource_id = $2 AND $1 = ''`
)

var (
	enqueueArtifactTask = returnTask(enqueueInto + `(scanner, artifact_id) WHERE artifact_id IS NOT NULL AND kind <> 'writeback'` + enqueueMerge)
	enqueueResolveTask  = returnTask(enqueueInto + `(resource_id) WHERE kind = 'resolve'` + enqueueMerge)
)

// Enqueue asks for a task and returns it as it is queued afterwards.
//
// There is one task per scanner and artifact, and one resolve task per resource. When
// the task exists, the request is merged into it: the higher priority wins; a content
// task stays one and a match task becomes one when content is asked for; a failed task
// becomes pending again with its attempts reset, and, when content is asked for with
// NewTask.ModeOfPolicy, with the mode of the request. A task that is pending keeps its
// place, and a task that is running or waiting satisfies the request unless
// NewTask.RerunIfRunning asks for another run.
//
// A match task that content is asked for while a worker has it becomes a content task
// like any other, and the work in progress, which matches stored SBOMs, does not
// satisfy that: when it ends, the task runs once more, as the content task it is by
// then (FinishTask is told what the task was worked on as).
//
// A request that writes the task makes the summaries of the policies it matters to
// stale. A caller that enqueues several tasks in one transaction does so in a stable
// order, by scanner and artifact (see the package documentation on locks).
func (q Queries) Enqueue(ctx context.Context, t NewTask) (*Task, error) {
	if !t.Priority.Valid() {
		return nil, fmt.Errorf("enqueueing a %s task: invalid priority %d", t.Kind, t.Priority)
	}
	mode := t.Mode
	if mode == "" {
		mode = scan.DefaultMode
	}
	var artifactID, resourceID *int64
	var request taskChange
	var read string
	var key int64
	switch t.Kind {
	case TaskResolve:
		if t.ResourceID == 0 || t.ArtifactID != 0 || t.Scanner != "" {
			return nil, errors.New("enqueueing a resolve task: it needs a resource, and neither artifact nor scanner")
		}
		resourceID, key = &t.ResourceID, t.ResourceID
		request, read = enqueueResolveTask, readResolveTask
	case TaskContent, TaskMatch:
		if t.ArtifactID == 0 || t.ResourceID != 0 || t.Scanner == "" {
			return nil, fmt.Errorf("enqueueing a %s task: it needs an artifact and a scanner, and no resource", t.Kind)
		}
		artifactID, key = &t.ArtifactID, t.ArtifactID
		request, read = enqueueArtifactTask, readArtifactTask
	case TaskWriteback:
		return nil, errors.New("enqueueing a write-back task: the store enqueues it itself, when the state a source is to hold changes")
	default:
		return nil, fmt.Errorf("enqueueing a task: unknown kind %q", t.Kind)
	}

	// A task that exists and that the request changes nothing about is read. It may be
	// finished and gone by then: the request is then made again, and enqueues it anew.
	for range upsertRetries {
		task, err := q.changeTask(ctx, request,
			t.Kind, t.Scanner, artifactID, resourceID, mode, t.Priority, t.Cause, nullIfEmpty(t.Traceparent),
			t.RerunIfRunning, t.TraceLink, t.ModeOfPolicy)
		if err == nil && task == nil {
			task, err = one(q.db.QueryRow(ctx, read, t.Scanner, key), scanTask)
		}
		if err != nil {
			return nil, fmt.Errorf("enqueueing a %s task: %w", t.Kind, err)
		}
		if task != nil {
			return task, nil
		}
	}
	return nil, fmt.Errorf("enqueueing a %s task: it was finished as often as it was asked for", t.Kind)
}

// Claim takes the next due scan task of a scanner (for the empty scanner the next
// resolve task) for owner and returns it running, with a lease of the given duration;
// nil when no task is due. Tasks are taken by priority and then by age, or by age alone
// with oldestFirst, which is how a worker keeps low priorities from starving. It never
// takes a write-back task: those are another lane of the scanner (ClaimWriteback).
//
// Claiming a pending task counts an attempt. Claiming a waiting task, to poll the
// scanner that accepted it, does not; such a task has an ExternalID.
func (q Queries) Claim(ctx context.Context, scanner, owner string, lease time.Duration, oldestFirst bool) (*Task, error) {
	statement := claimByPriority
	if oldestFirst {
		statement = claimByAge
	}
	task, err := one(q.db.QueryRow(ctx, statement, scanner, owner, lease), scanTask)
	if err != nil {
		return nil, fmt.Errorf("claiming a task of scanner %q: %w", scanner, err)
	}
	return task, nil
}

// ClaimWriteback takes the next due write-back task of a scanner for owner and returns
// it running, with a lease of the given duration; nil when none is due. The tasks are
// taken by age. The worker that holds one reads what is to be written
// (PendingWritebacks), writes it through the scanner and records what became of it
// (RecordWritebacks), which ends the task.
func (q Queries) ClaimWriteback(ctx context.Context, scanner, owner string, lease time.Duration) (*Task, error) {
	task, err := one(q.db.QueryRow(ctx, claimWriteback, scanner, owner, lease), scanTask)
	if err != nil {
		return nil, fmt.Errorf("claiming a write-back task of scanner %q: %w", scanner, err)
	}
	return task, nil
}

// claimStatement is the statement that claims the next task of a lane ($1 scanner, $2
// owner, $3 lease): the lane is the condition that selects its tasks, which is also the
// condition of the index the claim is read from.
func claimStatement(lane, order string) string {
	return `
WITH t AS (
	UPDATE scan_tasks SET state = 'running', lease_owner = $2, lease_expires_at = now() + $3::interval,
		attempts = attempts + CASE WHEN state = 'pending' THEN 1 ELSE 0 END
	WHERE id = (
		SELECT id FROM scan_tasks
		WHERE scanner = $1 AND ` + lane + ` AND not_before <= now()
		ORDER BY ` + order + `
		LIMIT 1
		FOR UPDATE SKIP LOCKED
	)
	RETURNING *
)
SELECT ` + taskColumns + taskFromChanged
}

var (
	claimByPriority = claimStatement(`state IN ('pending', 'waiting') AND kind <> 'writeback'`, `priority DESC, enqueued_at`)
	claimByAge      = claimStatement(`state IN ('pending', 'waiting') AND kind <> 'writeback'`, `enqueued_at`)
	claimWriteback  = claimStatement(`kind = 'writeback' AND state = 'pending'`, `enqueued_at`)
)

// held turns "no row changed" of a statement that is bound to a lease into ErrLeaseLost.
func held(tag interface{ RowsAffected() int64 }, err error, action string, id int64) error {
	if err != nil {
		return fmt.Errorf("%s task %d: %w", action, id, err)
	}
	if tag.RowsAffected() == 0 {
		return ErrLeaseLost
	}
	return nil
}

// Heartbeat extends the lease of a running task. ErrLeaseLost tells the owner to stop:
// the task was reaped, claimed by another worker or deleted.
func (q Queries) Heartbeat(ctx context.Context, id int64, owner string, lease time.Duration) error {
	tag, err := q.db.Exec(ctx, `
		UPDATE scan_tasks SET lease_expires_at = now() + $3::interval
		WHERE id = $1 AND lease_owner = $2 AND state = 'running'`, id, owner, lease)
	return held(tag, err, "extending the lease of", id)
}

// Release gives a running task back to the queue, due after delay.
//
// With countAttempt the attempt stays counted and the task starts over: an ExternalID is
// dropped, and the Details that were kept with it. Without it the attempt this claim
// counted is taken back, for a run that did not get to work (the scanner was busy, the
// process shuts down), and a task with an ExternalID waits again. lastError, when not
// empty, is kept on the task.
func (q Queries) Release(ctx context.Context, id int64, owner string, delay time.Duration, countAttempt bool, lastError string) error {
	tag, err := q.db.Exec(ctx, `
UPDATE scan_tasks SET
	state = CASE WHEN external_id IS NOT NULL AND NOT $4 THEN 'waiting' ELSE 'pending' END,
	external_id = CASE WHEN $4 THEN NULL ELSE external_id END,
	details = CASE WHEN $4 THEN NULL ELSE details END,
	attempts = attempts - CASE WHEN $4 OR external_id IS NOT NULL OR attempts = 0 THEN 0 ELSE 1 END,
	not_before = now() + $3::interval,
	last_error = COALESCE(NULLIF($5, ''), last_error),
	lease_owner = NULL,
	lease_expires_at = NULL
WHERE id = $1 AND lease_owner = $2 AND state = 'running'`, id, owner, delay, countAttempt, lastError)
	return held(tag, err, "releasing", id)
}

// Wait parks a running task whose scan an asynchronous scanner accepted under
// externalID: it is claimed again after delay, to poll for the result.
//
// details is kept on the task for as long as the task waits for that scan, and comes
// back with the task when it is claimed (Task.Details): what the caller decided when it
// requested the scan and has to say about it when it commits the report, which another
// process may do, days later. It is a small JSON object, or nil for nothing. Each call
// stores what it is given: a task that is parked again after a poll is parked with the
// details it came with. Whatever ends the wait for the scan (the report, a failure, a
// start from scratch) drops them with the id.
func (q Queries) Wait(ctx context.Context, id int64, owner, externalID string, delay time.Duration, details jsontext.Value) error {
	if externalID == "" {
		return fmt.Errorf("parking task %d: the scanner's id of the scan is empty", id)
	}
	if len(details) > 0 && details.Kind() != '{' {
		return fmt.Errorf("parking task %d: the details are not a JSON object", id)
	}
	// No details are NULL, not an empty document.
	var kept []byte
	if len(details) > 0 {
		kept = details
	}
	tag, err := q.db.Exec(ctx, `
UPDATE scan_tasks SET state = 'waiting', external_id = $3, details = $5::jsonb, not_before = now() + $4::interval,
	lease_owner = NULL, lease_expires_at = NULL
WHERE id = $1 AND lease_owner = $2 AND state = 'running'`, id, owner, externalID, delay, kept)
	return held(tag, err, "parking", id)
}

// WakeTasks makes the pending tasks of the given scanners for an artifact due at once
// that are waiting out a delay (they went back to the queue with one, see Release), and
// returns how many those were. It is how a task that was put off until something it
// needs is there is told that it is: a scanner that reads the SBOMs of another scanner
// waits for that scanner's scan of the artifact, and is woken when that scan has ended.
//
// Nothing else about the tasks changes, and tasks in any other state are left alone: a
// running one, one that waits for an asynchronous scanner (its delay is when the
// scanner wants to be asked), a failed one. A task that is running at this moment and
// goes back to the queue with a delay afterwards is not woken by this call: whoever
// puts a task off for something asks, after it did, whether that is still missing.
//
// Write-back tasks are not woken: they wait for nothing a scan brings. The tasks are
// locked in the order of their scanners (see the package documentation on locks). No
// summary becomes stale: the tasks stay pending.
func (q Queries) WakeTasks(ctx context.Context, artifactID int64, scanners []string) (int64, error) {
	if len(scanners) == 0 {
		return 0, nil
	}
	var woken int64
	err := q.single(ctx, func() error {
		tag, err := q.db.Exec(ctx, `
UPDATE scan_tasks q SET not_before = now()
FROM (
	SELECT id FROM scan_tasks
	WHERE artifact_id = $1 AND scanner = ANY($2::text[]) AND state = 'pending' AND not_before > now() AND kind <> 'writeback'
	ORDER BY scanner
	FOR NO KEY UPDATE
) delayed
WHERE q.id = delayed.id`, artifactID, scanners)
		woken = tag.RowsAffected()
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("waking the tasks for artifact %d: %w", artifactID, err)
	}
	return woken, nil
}

var failTask = countTasks(`
WITH t AS (
	UPDATE scan_tasks SET state = 'failed', last_error = $3, external_id = NULL, details = NULL, rerun = false,
		lease_owner = NULL, lease_expires_at = NULL
	WHERE id = $1 AND lease_owner = $2 AND state = 'running'
	RETURNING artifact_id, resource_id
)`)

// Fail ends a running task as failed with the given error. It stays in the queue, is
// not claimed, and becomes pending again through Retry or the next Enqueue for it. The
// summaries of the policies the task matters to become stale.
func (q Queries) Fail(ctx context.Context, id int64, owner, message string) error {
	failed, err := q.changeTasks(ctx, failTask, id, owner, message)
	if err != nil {
		return fmt.Errorf("failing task %d: %w", id, err)
	}
	if failed == 0 {
		return ErrLeaseLost
	}
	return nil
}

// finishTaskWith is the WITH clause of the statements that end a task whose work is done
// ($1), for whoever asks or, when an owner is given ($2), only while that owner holds it.
// $3 is the kind the task was worked on as.
//
// The row is locked before it is decided what becomes of it: a request to run the task
// again that is being committed at that moment is waited for and then honoured. So is a
// request for the content: a task that was worked on as a match task and is a content
// task by now was asked for content meanwhile, and runs once more as that.
const finishTaskWith = `
WITH held AS MATERIALIZED (
	SELECT id, rerun, (kind = 'content' AND $3::text = 'match') AS content FROM scan_tasks
	WHERE id = $1 AND ($2::text IS NULL OR (lease_owner = $2::text AND state = 'running'))
	FOR UPDATE
), done AS (
	DELETE FROM scan_tasks q USING held WHERE q.id = held.id AND NOT held.rerun AND NOT held.content
	RETURNING q.artifact_id, q.resource_id
), again AS (
	UPDATE scan_tasks q SET
		state = 'pending',
		kind = CASE WHEN q.kind IN ('resolve', 'writeback') OR held.content THEN q.kind ELSE 'match' END,
		rerun = false, attempts = 0, not_before = now(), external_id = NULL, details = NULL, last_error = NULL,
		lease_owner = NULL, lease_expires_at = NULL
	FROM held WHERE q.id = held.id AND (held.rerun OR held.content)
	RETURNING q.artifact_id, q.resource_id
), t AS (
	SELECT artifact_id, resource_id FROM done
	UNION ALL
	SELECT artifact_id, resource_id FROM again
)`

var (
	finishTask = countTasks(finishTaskWith)
	// finishLastTask is finishTask for a transaction that ends with it: it also writes
	// the marks the transaction collected ($4 policies, $5 resources, $6 artifacts), in
	// place of the statement that would write them at the commit.
	finishLastTask = finishTaskWith + `, stale AS (` + markSummariesOf + stalePolicies("$4", "$5", "$6") + `
	UNION` + policiesOfTasks + markSummariesSet + `) SELECT count(*) FROM t`
)

// FinishTask ends a task whose work is done: it is deleted, or, when it was asked for
// again while it ran (Task.Rerun), made pending once more: a scan as a match task, a
// resolve task and a write-back task as what they are. A task that is gone already is
// not an error. The summaries of the policies the task matters to become stale.
//
// ran is the kind the task was worked on as: Task.Kind as it was claimed, or, for a
// task that waited for a scan its scanner accepted, as it was when that scan was
// requested. A task that was worked on as a match task and that content was asked for
// meanwhile (Enqueue made it a content task) is made pending once more as the content
// task it is: matching the stored SBOMs was not what was asked for.
//
// It is called in the transaction that stores the result of the work, as the last thing
// that transaction does to the queue.
func (q Queries) FinishTask(ctx context.Context, id int64, ran TaskKind) error {
	if _, err := q.changeTasks(ctx, finishTask, id, nil, ran); err != nil {
		return fmt.Errorf("finishing task %d: %w", id, err)
	}
	return nil
}

// finishHeldTask is FinishTask for the worker that holds the task: ErrLeaseLost when it
// is not running for owner any more.
//
// With last, the transaction ends with this call: the summaries the transaction made
// stale are marked by the statement that ends the task, which still locks the task
// before the marks, and nothing is left to write at the commit.
func (q Queries) finishHeldTask(ctx context.Context, id int64, owner string, ran TaskKind, last bool) error {
	var finished int64
	var err error
	if last && !q.stale.all {
		policies, resources, artifacts := q.stale.collected()
		if err = q.db.QueryRow(ctx, finishLastTask, id, owner, ran, policies, resources, artifacts).Scan(&finished); err == nil {
			*q.stale = staleSummaries{}
		}
	} else {
		finished, err = q.changeTasks(ctx, finishTask, id, owner, ran)
	}
	if err != nil {
		return fmt.Errorf("finishing task %d: %w", id, err)
	}
	if finished == 0 {
		return ErrLeaseLost
	}
	return nil
}

// readers returns the tasks to ask for after a commit that stored another inventory than
// the one that was there (CommitScanParams.Readers), ordered by scanner: of the tasks of
// the commit those whose scanner has read an inventory of the artifact, or may have.
//
// A scanner with a scan state for the artifact has been asked about it: what it made of
// it, it made of what was there before, be that an inventory or none. A scanner without
// one that a worker has a task of at this moment (running, or waiting for its scanner)
// may be reading the inventory that the commit replaced: it is asked too, but only when
// the commit replaced one. Where there was none before, such a task has found none and
// is put off until this scan has ended, and reads what it stored then. A scanner that
// was never asked about the artifact is not asked now, and one whose task waits in the
// queue reads what is stored when it runs. The caller holds the artifact.
func (q Queries) readers(ctx context.Context, p *CommitScanParams, replaced bool) ([]NewTask, error) {
	if len(p.Readers) == 0 {
		return nil, nil
	}
	named := make([]string, 0, len(p.Readers))
	for i := range p.Readers {
		named = append(named, p.Readers[i].Scanner)
	}
	rows, err := q.db.Query(ctx, `
SELECT r.scanner FROM unnest($2::text[]) AS r(scanner)
WHERE EXISTS (SELECT 1 FROM artifact_scans s WHERE s.artifact_id = $1 AND s.scanner = r.scanner)
   OR ($3 AND EXISTS (
	SELECT 1 FROM scan_tasks t
	WHERE t.artifact_id = $1 AND t.scanner = r.scanner AND t.kind <> 'writeback' AND t.state IN ('running', 'waiting')))
ORDER BY r.scanner`, p.ArtifactID, named, replaced)
	concerned, err := collect(rows, err, func(row pgx.Row) (string, error) {
		var scanner string
		err := row.Scan(&scanner)
		return scanner, err
	})
	if err != nil {
		return nil, fmt.Errorf("reading the scanners that read the sboms of %s: %w", p.Scanner, err)
	}
	concerned = slices.Compact(concerned)
	tasks := make([]NewTask, 0, len(concerned))
	for _, scanner := range concerned {
		for i := range p.Readers {
			if p.Readers[i].Scanner == scanner {
				task := p.Readers[i]
				task.RerunIfRunning = true
				tasks = append(tasks, task)
				break
			}
		}
	}
	return tasks, nil
}

// ReapExpired gives the running tasks whose lease expired back to the queue (their
// worker is gone) and returns how many. The attempt stays counted. A task with an
// ExternalID waits again, so that its scan is polled and not started anew.
//
// A task whose row another transaction holds at that moment (its worker finishing it
// after all, a request to run it again) is left for the next call: reaping waits for
// nobody.
func (q Queries) ReapExpired(ctx context.Context) (int64, error) {
	tag, err := q.db.Exec(ctx, `
UPDATE scan_tasks q SET
	state = CASE WHEN q.external_id IS NOT NULL THEN 'waiting' ELSE 'pending' END,
	lease_owner = NULL, lease_expires_at = NULL
FROM (
	SELECT id FROM scan_tasks WHERE state = 'running' AND lease_expires_at < now()
	FOR NO KEY UPDATE SKIP LOCKED
) expired
WHERE q.id = expired.id`)
	if err != nil {
		return 0, fmt.Errorf("reaping expired task leases: %w", err)
	}
	return tag.RowsAffected(), nil
}

// matchBatch is the number of artifacts EnqueueMatchForScanner handles per statement.
const matchBatch = 10000

// EnqueueMatchForScanner enqueues a low-priority match task for every tracked artifact
// the scanner has scanned successfully at least once, and returns how many tasks now
// stand for the request: the ones it inserted plus the running ones it marked to run
// again. An artifact is tracked while a scan policy selects a resource that is the
// artifact. Tasks that are queued already are left as they are.
//
// What the last scan of an artifact came to does not matter: an artifact whose last
// scan failed, for example because the scanner was down during the wave before, is
// part of this wave and of every later one. Only an artifact the scanner never scanned
// successfully is left out: it has no SBOM to match, and needs a content task (see
// ArtifactScan.SucceededAt).
//
// The tasks carry traceparent as a link (Task.TraceLink): one cause fans out into them.
// The summaries of all policies become stale. The tasks of a batch are written in the
// order of their artifacts.
func (q Queries) EnqueueMatchForScanner(ctx context.Context, scanner, traceparent string) (int64, error) {
	var total int64
	var after int64
	for {
		var enqueued, seen int64
		var last *int64
		err := q.single(ctx, func() error {
			return q.db.QueryRow(ctx, `
WITH batch AS (
	SELECT s.artifact_id FROM artifact_scans s
	WHERE s.scanner = $1 AND s.last_succeeded_at IS NOT NULL AND s.artifact_id > $2 AND `+tracked("s.artifact_id")+`
	ORDER BY s.artifact_id
	LIMIT $3
), ins AS (
	INSERT INTO scan_tasks AS q (kind, scanner, artifact_id, priority, cause, traceparent, trace_link)
	SELECT 'match', $1, artifact_id, 1, 'rematch', $4, true FROM batch
	ON CONFLICT (scanner, artifact_id) WHERE artifact_id IS NOT NULL AND kind <> 'writeback' DO UPDATE SET
		rerun = true, cause = EXCLUDED.cause, traceparent = EXCLUDED.traceparent, trace_link = true
	WHERE q.state IN ('running', 'waiting') AND NOT q.rerun
	RETURNING 1
)
SELECT (SELECT count(*) FROM ins), (SELECT count(*) FROM batch), (SELECT max(artifact_id) FROM batch)`,
				scanner, after, matchBatch, nullIfEmpty(traceparent)).Scan(&enqueued, &seen, &last)
		})
		if err != nil {
			return total, fmt.Errorf("enqueueing match tasks for scanner %q: %w", scanner, err)
		}
		total += enqueued
		if seen < matchBatch || last == nil {
			break
		}
		after = *last
	}
	if total == 0 {
		return 0, nil
	}
	// A wave reaches about every policy: all summaries are marked, once, instead of
	// working out per batch which policies its artifacts belong to. Outside a
	// transaction the batches are committed before the mark; a process that dies in
	// between leaves summaries that count too few open tasks until the first of these
	// tasks ends, which marks them again.
	if err := q.mark(ctx, func(s *staleSummaries) { s.all = true }); err != nil {
		return total, fmt.Errorf("enqueueing match tasks for scanner %q: %w", scanner, err)
	}
	return total, nil
}

// GetTask returns a task by id.
func (q Queries) GetTask(ctx context.Context, id int64) (*Task, error) {
	return found(one(q.db.QueryRow(ctx, `SELECT `+taskColumns+taskFrom+` WHERE t.id = $1`, id), scanTask))
}

const pageTasks = "tasks"

// ListTasks returns one page of the tasks matching the filter, ordered by id.
func (q Queries) ListTasks(ctx context.Context, f TaskFilter, page Page) ([]Task, string, error) {
	var c conditions
	// A task is visible with the usages it is about: those of its artifact, whatever
	// their tenant, or the one it resolves. Two conditions, so that each can use its
	// index.
	visible := c.arg(f.Visible.arg())
	c.sql = append(c.sql, "("+visible+"::text[] IS NULL"+
		" OR "+usageVisible("t.artifact_id", visible)+
		" OR EXISTS (SELECT 1 FROM resources vr WHERE vr.id = t.resource_id AND vr.tenant = ANY("+visible+"::text[])))")
	if f.Scanner != "" {
		c.add("t.scanner = ?", f.Scanner)
	}
	if f.Kind != "" {
		c.add("t.kind = ?", f.Kind)
	}
	if len(f.States) > 0 {
		c.add("t.state = ANY(?::text[])", f.States)
	}
	if f.Digest != "" {
		c.add("a.digest = ?", f.Digest)
	}
	if token, err := parsePageToken(pageTasks, page.Token, 1); err != nil {
		return nil, "", err
	} else if token != nil {
		after, err := parseTokenInt(token[0])
		if err != nil {
			return nil, "", err
		}
		c.add("t.id > ?", after)
	}

	limit := page.limit()
	rows, err := q.db.Query(ctx, `SELECT `+taskColumns+taskFrom+c.where()+` ORDER BY t.id LIMIT `+strconv.Itoa(limit+1), c.args...)
	tasks, err := collect(rows, err, scanTask)
	if err != nil {
		return nil, "", fmt.Errorf("listing tasks: %w", err)
	}
	next := ""
	if len(tasks) > limit {
		tasks = tasks[:limit]
		next = pageToken(pageTasks, strconv.FormatInt(tasks[limit-1].ID, 10))
	}
	return tasks, next, nil
}

// UpdatePriority sets the priority of a task and returns the task.
func (q Queries) UpdatePriority(ctx context.Context, id int64, priority Priority) (*Task, error) {
	if !priority.Valid() {
		return nil, fmt.Errorf("updating task %d: invalid priority %d", id, priority)
	}
	return found(one(q.db.QueryRow(ctx, `
WITH t AS (
	UPDATE scan_tasks SET priority = $2 WHERE id = $1 RETURNING *
)
SELECT `+taskColumns+taskFromChanged, id, priority), scanTask))
}

var retryTask = returnTask(`
WITH t AS (
	UPDATE scan_tasks SET state = 'pending', attempts = 0, enqueued_at = now(), not_before = now(), cause = 'retry'
	WHERE id = $1 AND state = 'failed'
	RETURNING *
)`)

// Retry makes a failed task pending again, with its attempts reset, and returns it.
// ErrNotFailed for a task in another state. The summaries of the policies the task
// matters to become stale.
func (q Queries) Retry(ctx context.Context, id int64) (*Task, error) {
	task, err := q.changeTask(ctx, retryTask, id)
	if err != nil {
		return nil, fmt.Errorf("retrying task %d: %w", id, err)
	}
	if task != nil {
		return task, nil
	}
	var exists bool
	if err := q.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM scan_tasks WHERE id = $1)`, id).Scan(&exists); err != nil {
		return nil, fmt.Errorf("retrying task %d: %w", id, err)
	}
	if !exists {
		return nil, ErrNotFound
	}
	return nil, ErrNotFailed
}

// deleteTasks locks the rows in the order every statement locks several tasks in.
var deleteTasks = countTasks(`
WITH t AS (
	DELETE FROM scan_tasks q USING (
		SELECT id FROM scan_tasks WHERE id = ANY($1::bigint[])
		ORDER BY scanner, artifact_id, resource_id
		FOR UPDATE
	) doomed
	WHERE q.id = doomed.id
	RETURNING q.artifact_id, q.resource_id
)`)

// DeleteTasks removes tasks from the queue, whatever their state, and returns how many
// existed. A worker running one of them learns of it through ErrLeaseLost. The
// summaries of the policies the tasks matter to become stale.
func (q Queries) DeleteTasks(ctx context.Context, ids []int64) (int64, error) {
	deleted, err := q.changeTasks(ctx, deleteTasks, ids)
	if err != nil {
		return 0, fmt.Errorf("deleting tasks: %w", err)
	}
	return deleted, nil
}

// CountByState returns the number of tasks per kind, scanner and state.
func (q Queries) CountByState(ctx context.Context) ([]TaskCount, error) {
	rows, err := q.db.Query(ctx, `
		SELECT kind, scanner, state, count(*) FROM scan_tasks GROUP BY kind, scanner, state ORDER BY kind, scanner, state`)
	counts, err := collect(rows, err, func(row pgx.Row) (TaskCount, error) {
		var c TaskCount
		err := row.Scan(&c.Kind, &c.Scanner, &c.State, &c.Count)
		return c, err
	})
	if err != nil {
		return nil, fmt.Errorf("counting tasks: %w", err)
	}
	return counts, nil
}

// OldestPending returns, for every lane that has a pending task that is due, the enqueue
// time of the oldest one.
func (q Queries) OldestPending(ctx context.Context) ([]Lane, error) {
	rows, err := q.db.Query(ctx, `
		SELECT kind, scanner, min(enqueued_at) FROM scan_tasks
		WHERE state = 'pending' AND not_before <= now()
		GROUP BY kind, scanner ORDER BY kind, scanner`)
	lanes, err := collect(rows, err, func(row pgx.Row) (Lane, error) {
		var l Lane
		err := row.Scan(&l.Kind, &l.Scanner, &l.EnqueuedAt)
		return l, err
	})
	if err != nil {
		return nil, fmt.Errorf("reading the oldest pending tasks: %w", err)
	}
	return lanes, nil
}

// WaveRemaining returns how many scan tasks of the scanner that were enqueued at or
// before the given time are still to be done; failed tasks do not count, nor do
// write-back tasks. A re-match wave is over when none of the tasks that existed when it
// started remains.
func (q Queries) WaveRemaining(ctx context.Context, scanner string, enqueuedBefore time.Time) (int64, error) {
	var remaining int64
	err := q.db.QueryRow(ctx, `
		SELECT count(*) FROM scan_tasks
		WHERE scanner = $1 AND artifact_id IS NOT NULL AND kind <> 'writeback' AND state <> 'failed' AND enqueued_at <= $2`,
		scanner, enqueuedBefore).Scan(&remaining)
	if err != nil {
		return 0, fmt.Errorf("counting the remaining tasks of scanner %q: %w", scanner, err)
	}
	return remaining, nil
}
