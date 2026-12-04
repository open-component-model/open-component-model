package store

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// settingWritebackPrefix precedes a scanner name: {"enabled": <whether triage decisions
// are written back through the scanner>} (SetScannerWriteback).
const settingWritebackPrefix = "writeback/"

// SourceWriteback is the triage state the source of a finding is to hold, and what was
// last written there.
//
// A source that keeps a triage state of its own, such as the remediation status of
// Black Duck, holds one state per finding of an artifact, whoever uses the artifact.
// The store keeps, for every finding of a source the triage policy in force writes
// decisions back to (triage.WritebackSource), the state the source is to hold: a
// decision only when every usage of the artifact, of every tenant, has the finding
// rescored to the same status of the source, and the source's state for a finding
// nobody decided about otherwise (triage.Policy.WritebackFor decides; the store only
// reads the assessments). Whatever assesses a finding brings that state up to date in
// the same transaction, as it does the summaries.
//
// Only a state that changed is written, and only once: when the source holds something
// else afterwards, because a person changed it there, nothing is written again until
// the desired state changes. Desired and written state are both here for that reason,
// and the difference between them and what the source reports (ExternalAssessment) is
// there to be seen.
type SourceWriteback struct {
	FindingID int64
	// Source is the datasource of the finding: the scanner the state is written through.
	Source     string
	ArtifactID int64
	// DesiredStatus is the status the source is to hold: the one the policy maps the
	// decision of every usage to, or the literal of the source for a finding nobody
	// decided about. DesiredComment goes with it; it is empty for an undecided finding.
	DesiredStatus  string
	DesiredComment string
	// DesiredAt is when the desired state last changed.
	DesiredAt time.Time
	// Pending says that the desired state is still to be written: it changed to
	// something else than what was written last. A finding nothing was ever written for
	// is not set back to undecided, and a state the source has no finding for any more
	// is not tried again.
	Pending bool
	// WrittenStatus and WrittenComment are what was written last, WrittenAt when; nil
	// before the first write.
	WrittenStatus  string
	WrittenComment string
	WrittenAt      *time.Time
	// Result is how the last attempt to write the desired state ended, empty before the
	// first. scan.AssessmentNotFound is final for that state.
	Result scan.AssessmentOutcome
	// Attempts counts the attempts to write the desired state that failed, and
	// LastError is what the source said to the last one, or to a finding it does not
	// hold.
	Attempts  int
	LastError string
}

// writebackBatch is the number of findings whose desired state is worked out at a time.
const writebackBatch = 5000

// holdWritebacks makes sure that every finding ($1, in the order they are given) has a
// row and locks all of them until the transaction ends. A finding that has none yet
// gets one that says what holds while nobody decided anything: the literal of its
// source for that ($2 sources, $3 their literals), nothing pending. A row that exists
// is locked and not written: the update of the conflict clause applies to no row, and
// the clause locks every row it looks at.
const holdWritebacks = `
INSERT INTO source_writebacks AS w (finding_id, source, artifact_id, desired_status)
SELECT f.id, f.datasource, f.artifact_id, o.open
FROM unnest($1::bigint[]) WITH ORDINALITY AS i(id, position)
JOIN findings f ON f.id = i.id
JOIN unnest($2::text[], $3::text[]) AS o(source, open) ON o.source = f.datasource
ORDER BY i.position
ON CONFLICT (finding_id) DO UPDATE SET attempts = w.attempts WHERE false`

// readWritebacks reads, for the findings whose rows are held, what the rows say is
// desired and what the usages of their artifacts say: per finding the different
// assessments its usages have, as far as the rule looks at them. A usage without an
// open assessment of the finding counts with empty values; a finding without any usage
// gives one row without usage.
//
// The usages are read finding by finding, each from the usages of its artifact: the
// statement has one way to run, whatever the planner expects of the number of findings.
const readWritebacks = `
SELECT w.finding_id, w.desired_status, w.desired_comment, u.effective_severity, u.rescoring_id, u.comment
FROM unnest($1::bigint[]) AS i(id)
JOIN source_writebacks w ON w.finding_id = i.id
LEFT JOIN LATERAL (
	SELECT DISTINCT COALESCE(a.effective_severity, '') AS effective_severity,
	       COALESCE(a.rescoring_id::text, '') AS rescoring_id, COALESCE(rs.comment, '') AS comment
	FROM resources r
	LEFT JOIN LATERAL (
		SELECT ax.effective_severity, ax.rescoring_id FROM assessments ax
		WHERE ax.resource_id = r.id AND ax.finding_id = w.finding_id AND ax.state = 'open' OFFSET 0
	) a ON true
	LEFT JOIN rescorings rs ON rs.id = a.rescoring_id
	WHERE r.artifact_id = w.artifact_id
) u ON true
ORDER BY w.finding_id`

// rewriteWritebacks stores the desired states that differ from what the rows say ($1
// findings, $2 statuses, $3 comments, $4 the literal of each source for a finding nobody
// decided about) and returns the scanner and the artifact of every row for which
// something is to be written now.
//
// A state is to be written when it is not what was written last. Before the first
// write that is every state but the undecided one: a finding nothing was written for
// is not set back, whatever a person set at the source.
const rewriteWritebacks = `
WITH d AS MATERIALIZED (
	SELECT d.finding_id, d.status, d.comment, d.open
	FROM unnest($1::bigint[], $2::text[], $3::text[], $4::text[]) AS d(finding_id, status, comment, open)
)
UPDATE source_writebacks w SET
	desired_status = d.status, desired_comment = d.comment, desired_at = now(),
	pending = CASE WHEN w.written_at IS NULL THEN d.status <> d.open
	               ELSE (d.status, d.comment) IS DISTINCT FROM (w.written_status, w.written_comment) END,
	result = NULL, attempts = 0, last_error = ''
FROM d
WHERE w.finding_id = d.finding_id AND (w.desired_status, w.desired_comment) IS DISTINCT FROM (d.status, d.comment)
RETURNING w.source, w.artifact_id, w.pending`

// writebackTarget is a scanner and an artifact a write-back task is for.
type writebackTarget struct {
	scanner    string
	artifactID int64
}

// writeBack brings the states that sources are to hold up to date for the findings the
// run looked at, and asks for a write-back task for every scanner and artifact with a
// state that is to be written now. It runs inside the transaction of the run, after the
// summaries of resources and before anything is done to the queue.
//
// Like the summaries, the states are not kept in step with each assessment that
// changes: the rows of the findings are locked first, in the order of their ids, and
// the usages of their artifacts are read afterwards. That is exact whoever assessed the
// same findings meanwhile. A row is written only when the state it holds is another
// one, so a run that changes nothing about what a source is to hold, such as one a
// change at the source itself caused, queues nothing.
//
// A state that changes back to what was written last, or to the undecided state of a
// finding nothing was written for, is nothing to write any more. When that leaves a
// scanner and an artifact without anything to write, a write-back task of the two that
// had failed is removed (endSettledWritebacks): what it failed to write is no longer
// wanted.
func (a *assessment) writeBack(ctx context.Context) error {
	if len(a.writebacks) == 0 {
		return nil
	}
	sources := make([]string, len(a.policy.Writeback))
	opens := make([]string, len(a.policy.Writeback))
	for i := range a.policy.Writeback {
		sources[i], opens[i] = a.policy.Writeback[i].Source, a.policy.Writeback[i].Open
	}
	// The scanners and artifacts with a state that is to be written now, and those
	// with a state that is not to be written any more.
	targets, settled := map[writebackTarget]struct{}{}, map[writebackTarget]struct{}{}
	ids := slices.Sorted(maps.Keys(a.writebacks))
	for chunk := range slices.Chunk(ids, writebackBatch) {
		if _, err := a.q.db.Exec(ctx, holdWritebacks, chunk, sources, opens); err != nil {
			return fmt.Errorf("locking the states to write back: %w", err)
		}
		changed, err := a.desiredWritebacks(ctx, chunk)
		if err != nil {
			return err
		}
		if len(changed.findingID) == 0 {
			continue
		}
		rows, err := a.q.db.Query(ctx, rewriteWritebacks, changed.findingID, changed.status, changed.comment, changed.open)
		if err != nil {
			return fmt.Errorf("storing the states to write back: %w", err)
		}
		var (
			target  writebackTarget
			pending bool
		)
		_, err = pgx.ForEachRow(rows, []any{&target.scanner, &target.artifactID, &pending}, func() error {
			a.result.Writebacks++
			if pending {
				targets[target] = struct{}{}
			} else {
				settled[target] = struct{}{}
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("storing the states to write back: %w", err)
		}
	}
	if err := a.q.enqueueWritebacks(ctx, slices.Collect(maps.Keys(targets))); err != nil {
		return err
	}
	for target := range targets {
		delete(settled, target)
	}
	return a.q.endSettledWritebacks(ctx, slices.Collect(maps.Keys(settled)))
}

// desiredStates are the states of a batch that differ from what is stored, column by
// column.
type desiredStates struct {
	findingID []int64
	status    []string
	comment   []string
	open      []string
}

// desiredWritebacks asks the triage policy what the sources of the given findings,
// whose rows are held, are to hold, and returns the states that differ from the rows.
func (a *assessment) desiredWritebacks(ctx context.Context, findingIDs []int64) (desiredStates, error) {
	rows, err := a.q.db.Query(ctx, readWritebacks, findingIDs)
	if err != nil {
		return desiredStates{}, fmt.Errorf("reading the usages of findings to write back: %w", err)
	}
	var (
		changed desiredStates
		// The rows of a finding follow each other.
		current        int64
		status         string
		comment        string
		usages         []triage.WritebackUsage
		id             int64
		storedStatus   string
		storedComment  string
		severity       *string
		rescoringID    *string
		rescoringNotes *string
	)
	decide := func() {
		if current == 0 {
			return
		}
		source := a.writebacks[current]
		desired, ok := a.policy.WritebackFor(source, usages)
		if !ok || (desired.Status == status && desired.Comment == comment) {
			return
		}
		entry, _ := a.policy.WritebackSourceFor(source)
		changed.findingID = append(changed.findingID, current)
		changed.status = append(changed.status, desired.Status)
		changed.comment = append(changed.comment, desired.Comment)
		changed.open = append(changed.open, entry.Open)
	}
	_, err = pgx.ForEachRow(rows, []any{&id, &storedStatus, &storedComment, &severity, &rescoringID, &rescoringNotes}, func() error {
		if id != current {
			decide()
			current, status, comment, usages = id, storedStatus, storedComment, usages[:0]
		}
		if severity != nil {
			usages = append(usages, triage.WritebackUsage{
				EffectiveSeverity: *severity, RescoringID: *rescoringID, RescoringComment: *rescoringNotes,
			})
		}
		return nil
	})
	if err != nil {
		return desiredStates{}, fmt.Errorf("reading the usages of findings to write back: %w", err)
	}
	decide()
	return changed, nil
}

// writebackEnabled is the condition that triage decisions are written back through the
// scanner an expression names: what SetScannerWriteback recorded last.
func writebackEnabled(scanner string) string {
	return `EXISTS (SELECT 1 FROM settings ws WHERE ws.key = '` + settingWritebackPrefix + `' || ` + scanner +
		` AND COALESCE((ws.value->>'enabled')::boolean, false))`
}

// writebackTasks makes the statement that asks for a write-back task for every scanner
// and artifact a query selects (columns scanner and artifact_id) through which
// decisions are written back: one that does not exist is enqueued, one that had failed
// starts over, and one that is running runs once more afterwards, because it may have
// read what is pending before the request. A task that is pending is what is asked
// for; when it is waiting out a delay (it went back to the queue after an attempt that
// failed, see Release), it is due at once: what is to be written is something else
// than what failed. Its attempts stay counted, so that a task that keeps failing still
// ends as failed after the last one, however often the states change meanwhile. The
// tasks are written in the order of scanner and artifact.
func writebackTasks(targets string) string {
	return `
INSERT INTO scan_tasks AS q (kind, scanner, artifact_id, priority, cause)
SELECT 'writeback', p.scanner, p.artifact_id, 2, 'writeback'
FROM (` + targets + `) p
WHERE ` + writebackEnabled("p.scanner") + `
ORDER BY p.scanner, p.artifact_id
ON CONFLICT (scanner, artifact_id) WHERE kind = 'writeback' DO UPDATE SET
	state = CASE WHEN q.state = 'failed' THEN 'pending' ELSE q.state END,
	attempts = CASE WHEN q.state = 'failed' THEN 0 ELSE q.attempts END,
	enqueued_at = CASE WHEN q.state = 'failed' THEN now() ELSE q.enqueued_at END,
	not_before = CASE WHEN q.state = 'failed' THEN now() WHEN q.state = 'pending' THEN LEAST(q.not_before, now()) ELSE q.not_before END,
	last_error = CASE WHEN q.state = 'failed' THEN NULL ELSE q.last_error END,
	rerun = q.rerun OR q.state = 'running'
WHERE q.state = 'failed' OR (q.state = 'running' AND NOT q.rerun) OR (q.state = 'pending' AND q.not_before > now())`
}

var (
	// writebackTasksFor asks for the tasks of the given scanners ($1) and artifacts ($2).
	writebackTasksFor = writebackTasks(`SELECT DISTINCT t.scanner, t.artifact_id FROM unnest($1::text[], $2::bigint[]) AS t(scanner, artifact_id)`)
	// writebackTasksOfSources asks for the tasks of everything that is pending for the
	// given sources ($1).
	writebackTasksOfSources = writebackTasks(`SELECT DISTINCT w.source AS scanner, w.artifact_id FROM source_writebacks w
		WHERE w.pending AND w.source = ANY($1::text[])`)
)

// lockWriteback orders the transactions that enqueue write-back tasks for states that
// became pending (shared) against the one that records whether decisions are written
// back through a scanner (exclusive). It is a statement of its own: the statements
// after it see what those the lock waited for have committed.
func (q Queries) lockWriteback(ctx context.Context, exclusive bool) error {
	statement := `SELECT pg_advisory_xact_lock_shared($1)`
	if exclusive {
		statement = `SELECT pg_advisory_xact_lock($1)`
	}
	_, err := q.db.Exec(ctx, statement, lockWritebackKey)
	return err
}

// enqueueWritebacks asks for the write-back task of every target through whose scanner
// decisions are written back.
func (q Queries) enqueueWritebacks(ctx context.Context, targets []writebackTarget) error {
	if len(targets) == 0 {
		return nil
	}
	scanners := make([]string, len(targets))
	artifactIDs := make([]int64, len(targets))
	for i, target := range targets {
		scanners[i], artifactIDs[i] = target.scanner, target.artifactID
	}
	if err := q.lockWriteback(ctx, false); err != nil {
		return fmt.Errorf("enqueueing write-back tasks: %w", err)
	}
	if _, err := q.db.Exec(ctx, writebackTasksFor, scanners, artifactIDs); err != nil {
		return fmt.Errorf("enqueueing write-back tasks: %w", err)
	}
	return nil
}

// settledWritebackTasks removes the write-back tasks of the given scanners ($1) and
// artifacts ($2) that had failed and have nothing left to write: no state of the
// scanner and the artifact is pending. A task that is pending or running is not
// touched: it runs, finds nothing and ends. A failed task whose row another transaction
// holds at that moment is left as it is: the statement waits for nobody, so it can
// follow the statement that asks for tasks without an order between the two.
const settledWritebackTasks = `
DELETE FROM scan_tasks q USING (
	SELECT t.id FROM scan_tasks t
	JOIN (SELECT DISTINCT s.scanner, s.artifact_id FROM unnest($1::text[], $2::bigint[]) AS s(scanner, artifact_id)) s
		ON s.scanner = t.scanner AND s.artifact_id = t.artifact_id
	WHERE t.kind = 'writeback' AND t.state = 'failed'
		AND NOT EXISTS (SELECT 1 FROM source_writebacks w WHERE w.pending AND w.source = t.scanner AND w.artifact_id = t.artifact_id)
	ORDER BY t.scanner, t.artifact_id
	FOR UPDATE OF t SKIP LOCKED
) settled
WHERE q.id = settled.id`

// endSettledWritebacks removes the failed write-back task of every target that has
// nothing left to write. It is what a transaction does after it changed a state to
// something that is not to be written: a task that failed to write what was wanted
// before would otherwise stay in the queue as failed, with nothing that could ever
// revive it or end it. A failed task that still has something to write stays failed.
func (q Queries) endSettledWritebacks(ctx context.Context, targets []writebackTarget) error {
	if len(targets) == 0 {
		return nil
	}
	scanners := make([]string, len(targets))
	artifactIDs := make([]int64, len(targets))
	for i, target := range targets {
		scanners[i], artifactIDs[i] = target.scanner, target.artifactID
	}
	if err := q.lockWriteback(ctx, false); err != nil {
		return fmt.Errorf("ending write-back tasks that have nothing left to write: %w", err)
	}
	if _, err := q.db.Exec(ctx, settledWritebackTasks, scanners, artifactIDs); err != nil {
		return fmt.Errorf("ending write-back tasks that have nothing left to write: %w", err)
	}
	return nil
}

// enqueuePendingWritebacks asks for the write-back task of everything that is pending
// for the given sources, as far as decisions are written back through them. It is what
// a transaction does that makes pending states writable: it puts a triage policy in
// force that writes to the sources, or records that decisions are written back through
// a scanner.
func (q Queries) enqueuePendingWritebacks(ctx context.Context, sources []string) error {
	if len(sources) == 0 {
		return nil
	}
	if _, err := q.db.Exec(ctx, writebackTasksOfSources, sources); err != nil {
		return fmt.Errorf("enqueueing write-back tasks for what is pending: %w", err)
	}
	return nil
}

// ScannerWriteback reports whether triage decisions are written back through the
// scanner, as SetScannerWriteback recorded it last; false when nothing was recorded.
func (q Queries) ScannerWriteback(ctx context.Context, scanner string) (bool, error) {
	var enabled bool
	err := q.db.QueryRow(ctx, `SELECT COALESCE((SELECT (value->>'enabled')::boolean FROM settings WHERE key = $1), false)`,
		settingWritebackPrefix+scanner).Scan(&enabled)
	if err != nil {
		return false, fmt.Errorf("reading whether decisions are written back through scanner %q: %w", scanner, err)
	}
	return enabled, nil
}

// SetScannerWriteback records whether triage decisions are written back through a
// scanner: whether the scanner declares that it writes assessments back and the
// configuration of the service enables it (scan.config.ocm.software, which the store
// does not read). It reports whether that changed what was recorded. Every process that
// asks scanners calls it with every answer; a call that changes nothing, which nearly
// every call is, costs one read.
//
// It is one of the three things that have to hold for a decision to be written, and the
// only one the store has to be told: the scanner writes back (this record), the triage
// policy in force maps decisions to statuses of the source (triage.WritebackSource),
// and the state the source is to hold changed. The states are kept for every source the
// policy writes to, whether or not the scanner is enabled; the record decides whether
// they are queued to be written.
//
// When it is switched on, a write-back task is enqueued for every artifact with a state
// that is pending for the scanner: what was decided while it was off is written now.
// When it is switched off, the tasks of the scanner's write-back lane that are not
// running are removed; the states stay as they are, pending included.
//
// The method exists on the store alone: its transaction takes the lock that orders it
// against the transactions that enqueue write-back tasks first (see the package
// documentation on locks), which a caller's transaction could not promise.
func (s *Store) SetScannerWriteback(ctx context.Context, scanner string, enabled bool) (changed bool, err error) {
	recorded, err := s.ScannerWriteback(ctx, scanner)
	if err != nil {
		return false, err
	}
	if recorded == enabled {
		return false, nil
	}
	err = s.transact(ctx, func(q Queries) error {
		// The function runs again when the transaction was the victim of a deadlock.
		changed = false
		if err := q.lockWriteback(ctx, true); err != nil {
			return err
		}
		tag, err := q.db.Exec(ctx, `
INSERT INTO settings AS s (key, value) VALUES ($1, jsonb_build_object('enabled', $2::boolean))
ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = now()
WHERE COALESCE((s.value->>'enabled')::boolean, false) <> $2::boolean`, settingWritebackPrefix+scanner, enabled)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			// Another process recorded the same first.
			return nil
		}
		changed = true
		if enabled {
			return q.enqueuePendingWritebacks(ctx, []string{scanner})
		}
		_, err = q.db.Exec(ctx, `
DELETE FROM scan_tasks q USING (
	SELECT id FROM scan_tasks WHERE kind = 'writeback' AND scanner = $1 AND state <> 'running'
	ORDER BY artifact_id
	FOR UPDATE
) idle
WHERE q.id = idle.id`, scanner)
		return err
	})
	if err != nil {
		return false, fmt.Errorf("recording whether decisions are written back through scanner %q: %w", scanner, err)
	}
	return changed, nil
}

// PendingWriteback is a state that is to be written to the source of a finding, with
// what the scanner is sent to find the finding.
type PendingWriteback struct {
	FindingID int64
	// Type, Key and Data are the finding as it is stored: Data holds the members the
	// scanner reported the finding with that identify it.
	Type scan.FindingType
	Key  string
	Data jsontext.Value
	// Status and Comment are the state the source is to hold (SourceWriteback.DesiredStatus
	// and DesiredComment). They are what the outcome of the write is recorded with
	// (WritebackOutcome).
	Status  string
	Comment string
	// Attempts counts the attempts to write this state that failed.
	Attempts int
}

// Decision returns the state in the form a scanner is asked to write it
// (scan.AssessmentWriter).
func (p *PendingWriteback) Decision() scan.AssessmentDecision {
	return scan.AssessmentDecision{Type: p.Type, Data: p.Data, Status: p.Status, Comment: p.Comment}
}

// PendingWritebacks returns the states that are to be written to the source of a
// scanner for the findings of an artifact, in the order of the findings: what a
// write-back task writes. It is empty when the triage policy in force does not write to
// the source (any more): what was pending under another policy stays pending and is not
// written.
func (q Queries) PendingWritebacks(ctx context.Context, artifactID int64, scanner string) ([]PendingWriteback, error) {
	policy, err := q.ActiveTriagePolicy(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading what is to be written back for artifact %d by %s: %w", artifactID, scanner, err)
	}
	if _, ok := policy.WritebackSourceFor(scanner); !ok {
		return nil, nil
	}
	rows, err := q.db.Query(ctx, `
		SELECT w.finding_id, f.type, f.key, `+findingDataColumns+`, w.desired_status, w.desired_comment, w.attempts
		FROM source_writebacks w JOIN findings f ON f.id = w.finding_id
		WHERE w.pending AND w.source = $2 AND w.artifact_id = $1
		ORDER BY w.finding_id`, artifactID, scanner)
	pending, err := collect(rows, err, func(row pgx.Row) (PendingWriteback, error) {
		var (
			p        PendingWriteback
			advisory []byte
		)
		err := row.Scan(&p.FindingID, &p.Type, &p.Key, (*[]byte)(&p.Data), &advisory, &p.Status, &p.Comment, &p.Attempts)
		p.Data = assembleFindingData(p.Data, advisory)
		return p, err
	})
	if err != nil {
		return nil, fmt.Errorf("reading what is to be written back for artifact %d by %s: %w", artifactID, scanner, err)
	}
	return pending, nil
}

// WritebackOutcome is what became of one state a scanner was asked to write.
type WritebackOutcome struct {
	FindingID int64
	// Status and Comment are the state that was sent (PendingWriteback.Status and
	// Comment): the desired state may be another one by now.
	Status  string
	Comment string
	// Outcome is what the scanner answered, Message what it said to a state it did not
	// write.
	Outcome scan.AssessmentOutcome
	Message string
}

// RecordWritebacksParams is what a write-back task came to.
type RecordWritebacksParams struct {
	// ArtifactID and Scanner are the artifact and the scanner of the task.
	ArtifactID int64
	Scanner    string
	// Outcomes are the answers of the scanner, one per state that was sent.
	Outcomes []WritebackOutcome
	// Task is the write-back task, held by the worker that records. Nil when no task
	// is to be ended.
	Task *TaskLease
	// Actor is the actor of the events; empty is ActorSystem.
	Actor string
	// Traceparent is the trace context of the write: the task that reads the artifact
	// again carries it.
	Traceparent string
}

// RecordWritebacksResult says what recording the outcomes of a write-back did.
type RecordWritebacksResult struct {
	// Written, Unchanged, NotFound and Failed count the outcomes that were recorded:
	// those of states of the artifact and the scanner.
	Written   int
	Unchanged int
	NotFound  int
	Failed    int
	// Reread says that the artifact is read again from the scanner: a match task with
	// the cause CauseWriteback was asked for, because something was written.
	Reread bool
	// TaskEnded says that the task was ended. It is not when an outcome failed, and
	// when the task is not the worker's any more.
	TaskEnded bool
}

// RecordWritebacks records what became of the states a scanner was asked to write to
// its source, in one transaction.
//
//   - A state that was written, or that the source held already, is what was written
//     last from now on. Unless the desired state changed while it was being written, it
//     is no longer pending; when it did, the state that is desired now is written by
//     the task's next run, which is asked for here.
//   - A state whose finding the source does not hold (scan.AssessmentNotFound) is
//     recorded as that and is no longer pending: it is not tried again until the
//     desired state changes.
//   - A state that failed stays pending, with one more failed attempt and the message.
//
// For every state that was written a source_writeback.written event is appended, about
// the finding and its artifact, with the source, the status, the comment and the status
// that was written before. When something was written and the scanner has scanned the
// artifact before, a match task with the cause CauseWriteback is asked for (also when
// a scan of the artifact is running: it runs once more), so that what the source says
// now is read and stored as the external assessment of the findings.
//
// The outcomes are recorded whoever holds the task: what was written was written. The
// task is ended (FinishTask: it runs once more when a state became pending while it
// ran) when no outcome failed and it is still running for Task.Owner; otherwise it
// stays for the caller to release, with the delay of the queue, or to fail.
func (q Queries) RecordWritebacks(ctx context.Context, p RecordWritebacksParams) (RecordWritebacksResult, error) {
	if p.Scanner == "" {
		return RecordWritebacksResult{}, errors.New("recording write-backs: no scanner")
	}
	n := len(p.Outcomes)
	var (
		findingIDs = make([]int64, n)
		statuses   = make([]string, n)
		comments   = make([]string, n)
		outcomes   = make([]string, n)
		messages   = make([]string, n)
	)
	for i, outcome := range p.Outcomes {
		if !outcome.Outcome.Valid() {
			return RecordWritebacksResult{}, fmt.Errorf("recording write-backs: unknown outcome %q for finding %d", outcome.Outcome, outcome.FindingID)
		}
		findingIDs[i], statuses[i], comments[i] = outcome.FindingID, outcome.Status, outcome.Comment
		outcomes[i], messages[i] = string(outcome.Outcome), outcome.Message
	}
	actor := p.Actor
	if actor == "" {
		actor = ActorSystem
	}

	var result RecordWritebacksResult
	err := q.atomic(ctx, func(q Queries) error {
		// The function runs again when the transaction was the victim of a deadlock.
		result = RecordWritebacksResult{}
		if n > 0 {
			rows, err := q.db.Query(ctx, `
WITH o AS MATERIALIZED (
	SELECT o.finding_id, o.status, o.comment, o.result, o.message
	FROM unnest($3::bigint[], $4::text[], $5::text[], $6::text[], $7::text[]) AS o(finding_id, status, comment, result, message)
), held AS MATERIALIZED (
	SELECT w.finding_id, w.written_status AS previous_status
	FROM source_writebacks w
	WHERE w.finding_id IN (SELECT o.finding_id FROM o) AND w.source = $2 AND w.artifact_id = $1
	ORDER BY w.finding_id
	FOR NO KEY UPDATE
), recorded AS (
	UPDATE source_writebacks w SET
		result = o.result,
		written_status = CASE WHEN o.result IN ('written', 'unchanged') THEN o.status ELSE w.written_status END,
		written_comment = CASE WHEN o.result IN ('written', 'unchanged') THEN o.comment ELSE w.written_comment END,
		written_at = CASE WHEN o.result = 'written' OR (o.result = 'unchanged' AND w.written_at IS NULL) THEN now() ELSE w.written_at END,
		pending = CASE WHEN o.result = 'failed' THEN w.pending
		               ELSE (w.desired_status, w.desired_comment) IS DISTINCT FROM (o.status, o.comment) END,
		attempts = CASE WHEN o.result = 'failed' THEN w.attempts + 1 ELSE 0 END,
		last_error = CASE WHEN o.result IN ('failed', 'not_found') THEN o.message ELSE '' END
	FROM o JOIN held ON held.finding_id = o.finding_id
	WHERE w.finding_id = o.finding_id
	RETURNING w.finding_id, o.result, o.status, o.comment, held.previous_status, w.pending
), written AS (
	INSERT INTO events (kind, actor, artifact_id, finding_id, data)
	SELECT $8, $9, $1, r.finding_id, jsonb_build_object(
		'source', $2::text, 'status', r.status, 'comment', r.comment, 'previous_status', r.previous_status)
	FROM recorded r WHERE r.result = 'written'
	ORDER BY r.finding_id
)
SELECT r.result, count(*), count(*) FILTER (WHERE r.pending) FROM recorded r GROUP BY r.result`,
				p.ArtifactID, p.Scanner, findingIDs, statuses, comments, outcomes, messages, EventSourceWritebackWritten, actor)
			if err != nil {
				return err
			}
			var (
				outcome        string
				count, pending int
				overtaken      bool
			)
			_, err = pgx.ForEachRow(rows, []any{&outcome, &count, &pending}, func() error {
				// What is pending although it did not fail was changed while it was written.
				overtaken = overtaken || (pending > 0 && scan.AssessmentOutcome(outcome) != scan.AssessmentFailed)
				switch scan.AssessmentOutcome(outcome) {
				case scan.AssessmentWritten:
					result.Written = count
				case scan.AssessmentUnchanged:
					result.Unchanged = count
				case scan.AssessmentNotFound:
					result.NotFound = count
				case scan.AssessmentFailed:
					result.Failed = count
				}
				return nil
			})
			if err != nil {
				return err
			}
			if overtaken {
				if err := q.enqueueWritebacks(ctx, []writebackTarget{{scanner: p.Scanner, artifactID: p.ArtifactID}}); err != nil {
					return err
				}
			}
		}
		// Of the two tasks of a scanner and an artifact the write-back task comes
		// first, here as everywhere (see the package documentation on locks).
		if p.Task != nil && result.Failed == 0 {
			switch err := q.finishHeldTask(ctx, p.Task.ID, p.Task.Owner, TaskWriteback, false); {
			case err == nil:
				result.TaskEnded = true
			case !errors.Is(err, ErrLeaseLost):
				return err
			}
		}
		if result.Written == 0 {
			return nil
		}
		var scanned bool
		err := q.db.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM artifact_scans WHERE artifact_id = $1 AND scanner = $2 AND last_succeeded_at IS NOT NULL)`,
			p.ArtifactID, p.Scanner).Scan(&scanned)
		if err != nil || !scanned {
			return err
		}
		_, err = q.Enqueue(ctx, NewTask{
			Kind: TaskMatch, Scanner: p.Scanner, ArtifactID: p.ArtifactID, Priority: PriorityMedium,
			Cause: CauseWriteback, Traceparent: p.Traceparent, RerunIfRunning: true,
		})
		result.Reread = err == nil
		return err
	})
	if err != nil {
		return RecordWritebacksResult{}, fmt.Errorf("recording write-backs for artifact %d by %s: %w", p.ArtifactID, p.Scanner, err)
	}
	return result, nil
}

const writebackColumns = `w.finding_id, w.source, w.artifact_id, w.desired_status, w.desired_comment, w.desired_at, w.pending,
	COALESCE(w.written_status, ''), w.written_comment, w.written_at, COALESCE(w.result, ''), w.attempts, w.last_error`

func scanWriteback(row pgx.Row) (SourceWriteback, error) {
	var w SourceWriteback
	err := row.Scan(&w.FindingID, &w.Source, &w.ArtifactID, &w.DesiredStatus, &w.DesiredComment, &w.DesiredAt, &w.Pending,
		&w.WrittenStatus, &w.WrittenComment, &w.WrittenAt, &w.Result, &w.Attempts, &w.LastError)
	return w, err
}

// Writebacks returns what the sources of the given findings are to hold and what was
// written there, in the order of the findings. A finding has an entry when its source
// is one the triage policy in force writes decisions back to and its state was worked
// out at least once: findings of other sources have none, and neither have those whose
// state was kept under a policy that wrote to their source and is no longer in force.
func (q Queries) Writebacks(ctx context.Context, findingIDs []int64) ([]SourceWriteback, error) {
	if len(findingIDs) == 0 {
		return nil, nil
	}
	policy, err := q.ActiveTriagePolicy(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading the write-backs of findings: %w", err)
	}
	sources := writebackSources(policy)
	if len(sources) == 0 {
		return nil, nil
	}
	rows, err := q.db.Query(ctx, `
		SELECT `+writebackColumns+` FROM source_writebacks w
		WHERE w.finding_id = ANY($1::bigint[]) AND w.source = ANY($2::text[])
		ORDER BY w.finding_id`, findingIDs, sources)
	writebacks, err := collect(rows, err, scanWriteback)
	if err != nil {
		return nil, fmt.Errorf("reading the write-backs of findings: %w", err)
	}
	return writebacks, nil
}

// writebackSources returns the sources a policy writes decisions back to.
func writebackSources(policy triage.Policy) []string {
	sources := make([]string, len(policy.Writeback))
	for i := range policy.Writeback {
		sources[i] = policy.Writeback[i].Source
	}
	return sources
}

// WritebackCount is the number of states that are to be written to the source of one
// scanner.
type WritebackCount struct {
	Scanner string
	Pending int64
}

// PendingWritebackCounts returns how many states are pending per source the triage
// policy in force writes decisions back to, ordered by source; a source without any is
// listed with zero. It is empty when the policy writes nothing back, and when no policy
// is in force yet.
func (q Queries) PendingWritebackCounts(ctx context.Context) ([]WritebackCount, error) {
	policy, err := q.ActiveTriagePolicy(ctx)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("counting the pending write-backs: %w", err)
	}
	sources := writebackSources(policy)
	if len(sources) == 0 {
		return nil, nil
	}
	rows, err := q.db.Query(ctx, `
		SELECT s.source, (SELECT count(*) FROM source_writebacks w WHERE w.pending AND w.source = s.source)
		FROM unnest($1::text[]) AS s(source) ORDER BY s.source`, sources)
	counts, err := collect(rows, err, func(row pgx.Row) (WritebackCount, error) {
		var c WritebackCount
		err := row.Scan(&c.Scanner, &c.Pending)
		return c, err
	})
	if err != nil {
		return nil, fmt.Errorf("counting the pending write-backs: %w", err)
	}
	return counts, nil
}
