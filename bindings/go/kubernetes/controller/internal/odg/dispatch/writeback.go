package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scanners"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/telemetry"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/service"
)

// Why the work on a write-back task ends as a failure of the task.
var (
	// errStatesFailed: the scanner answered, and its source did not take every state.
	errStatesFailed = errors.New("the source did not take every state")
	// errNotWritable: the scanner says that it cannot write for the artifact at all.
	errNotWritable = errors.New("the scanner cannot write assessments for the artifact")
)

const (
	// writerIndex tells the worker of a write-back lane from the workers that scan for
	// the same scanner, where the waits of workers are spread (idle).
	writerIndex = -1
	// maxWritebackBytes bounds what the states of one request weigh before they are
	// written as JSON: half of what a scanner reads of such a request, which leaves
	// room for the request around them and for what escaping adds to a comment.
	maxWritebackBytes = service.MaxAssessmentsRequestSize / 2
	// writebackFraming is what a state weighs besides its data, its status and its
	// comment: the names of its members and its type.
	writebackFraming = 128
)

// writer claims and works off the tasks of the write-back lane of one scanner, one
// after the other.
//
// A process runs one such worker per scanner the configuration enables write-back for,
// whatever the concurrency of the scanner's scans. A task writes every pending state of
// an artifact with one request (or a few, for very many states), and decisions are made
// by people: the lane is short. What makes it long is a change that touches many
// artifacts at once (a triage policy that is put in force, write-back that is switched
// on), and then one request at a time per process is what a source with a rate limit of
// its own, which the scans of the same scanner use as well, is asked to take. More
// dispatcher processes are more writers.
//
// The worker asks for a task only while the scanner declares that it writes back
// (scanners.Registry.Writeback: what it answered this process, or before that what is
// kept of its declaration): a scanner that stopped declaring it has its tasks removed
// by whoever notices (store.Store.SetScannerWriteback), and is not asked.
func (d *Dispatcher) writer(ctx context.Context, scanner string) {
	d.metrics.writes(ctx, scanner)
	for claim := uint64(1); ctx.Err() == nil; claim++ {
		var task *store.Task
		var err error
		if d.scanners.Writeback(scanner) {
			task, err = d.store.ClaimWriteback(ctx, scanner, d.owner, d.lease)
		}
		switch {
		case err != nil:
			if ctx.Err() == nil {
				slog.WarnContext(ctx, "no write-back task could be claimed; it is tried again", "scanner", scanner, "error", err.Error())
			}
			d.idle(ctx, scanner, writerIndex, claim)
		case task == nil:
			d.idle(ctx, scanner, writerIndex, claim)
		default:
			d.work(ctx, task)
		}
	}
}

// writeBack works on a write-back task: it has the scanner of the task write the triage
// states that are pending for the findings of the artifact to its source, and records
// what became of each, which ends the task. Any other end is the returned error, which
// settle turns into what becomes of the task.
//
// What is pending is read once and sent in as few requests as the contract of the
// scanners allows (writebackChunks). The answer to each request is recorded before the
// next is sent, whoever holds the task by then: what was written was written. The
// store ends the task with the answers to the last request, and asks for the scan that
// reads back what the source holds now when something was written. A state the source
// has no finding for (scan.AssessmentNotFound) is recorded and not tried again. When
// the source did not take a state, the task is not ended: it is an attempt that
// failed, for all that the other states were written and recorded.
func (d *Dispatcher) writeBack(r *run) error {
	task := r.task
	if task.ArtifactID == nil {
		return fmt.Errorf("task %d of kind %s has no artifact", task.ID, task.Kind)
	}
	scanner, ok := d.scanners.Get(task.Scanner)
	if !ok {
		return fmt.Errorf("scanner %q is not configured", task.Scanner)
	}
	pending, err := d.store.PendingWritebacks(r.ctx, *task.ArtifactID, task.Scanner)
	if err != nil {
		return err
	}
	held := &store.TaskLease{ID: task.ID, Owner: d.owner}
	if len(pending) == 0 {
		// The states went back to what the source holds, or the triage policy in force
		// writes nothing to the source any more.
		slog.DebugContext(r.ctx, "nothing is to be written back any more", "task", task.ID, "scanner", task.Scanner, "digest", task.Digest)
		return d.recordWritebacks(r, nil, held)
	}

	counts := map[scan.AssessmentOutcome]int{}
	refusal := ""
	chunks := writebackChunks(pending)
	for i, chunk := range chunks {
		if r.ctx.Err() != nil {
			return context.Cause(r.ctx)
		}
		results, err := d.write(r, scanner, chunk)
		if err != nil {
			return err
		}
		outcomes := make([]store.WritebackOutcome, len(chunk))
		answered := map[scan.AssessmentOutcome]int{}
		for j := range chunk {
			outcomes[j] = store.WritebackOutcome{
				FindingID: chunk[j].FindingID, Status: chunk[j].Status, Comment: chunk[j].Comment,
				Outcome: results[j].Outcome, Message: results[j].Message,
			}
			if results[j].Outcome == scan.AssessmentFailed && refusal == "" {
				refusal = results[j].Message
			}
			answered[results[j].Outcome]++
		}
		for outcome, states := range answered {
			counts[outcome] += states
			d.metrics.wrote(r.ctx, task.Scanner, outcome, states)
		}
		// The task ends with what is recorded last, unless a state failed: then it is
		// put back, or stays failed, as every task whose attempt failed.
		var ending *store.TaskLease
		if i == len(chunks)-1 && counts[scan.AssessmentFailed] == 0 {
			ending = held
		}
		if err := d.recordWritebacks(r, outcomes, ending); err != nil {
			return err
		}
	}

	trace.SpanFromContext(r.ctx).SetAttributes(
		attribute.Int("odg.writeback.written", counts[scan.AssessmentWritten]),
		attribute.Int("odg.writeback.unchanged", counts[scan.AssessmentUnchanged]),
		attribute.Int("odg.writeback.not_found", counts[scan.AssessmentNotFound]),
		attribute.Int("odg.writeback.failed", counts[scan.AssessmentFailed]),
	)
	if failed := counts[scan.AssessmentFailed]; failed > 0 {
		return fmt.Errorf("%w: %d of %d states for artifact %s were not written: %s", errStatesFailed, failed, len(pending), task.Digest, refusal)
	}
	slog.InfoContext(r.ctx, "triage decisions written back", "task", task.ID, "scanner", task.Scanner, "digest", task.Digest,
		"written", counts[scan.AssessmentWritten], "unchanged", counts[scan.AssessmentUnchanged],
		"not_found", counts[scan.AssessmentNotFound])
	return nil
}

// write has the scanner write a part of the pending states of the task's artifact and
// returns its answers, one per state.
//
// The scanner is told the artifact by its digest and nothing else: the state of a
// finding at its source holds for the artifact, whoever uses it, and no usage of one
// tenant stands for it.
//
// An error is returned as it is when the attempt does not count (the scanner is busy
// or not reachable, the process is stopping, the lease is lost) and when the scanner
// writes nothing back. A request that failed otherwise is a failed attempt to write
// every state of it: that is recorded with each of them, where whoever looks at the
// finding sees it, before the error is returned.
func (d *Dispatcher) write(r *run, scanner scanners.Scanner, chunk []store.PendingWriteback) ([]scan.AssessmentResult, error) {
	decisions := make([]scan.AssessmentDecision, len(chunk))
	for i := range chunk {
		decisions[i] = chunk[i].Decision()
	}
	ctx, cancel := context.WithTimeout(r.ctx, scanner.Timeout)
	defer cancel()
	results, err := scanner.Client.WriteAssessments(ctx, scan.Resource{Digest: r.task.Digest}, decisions)
	var answer *service.Error
	switch {
	case err == nil:
		d.notWriting.Delete(scanner.Name)
		return results, nil
	case r.ctx.Err() != nil:
		return nil, err
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		err = fmt.Errorf("the write did not finish within the %s the scanner is given: %w", scanner.Timeout, err)
	case errors.Is(err, scan.ErrUnsupported), classify(err) == busy:
		return nil, err
	case errors.As(err, &answer) && answer.Status == http.StatusUnprocessableEntity:
		err = fmt.Errorf("%w: %w", errNotWritable, err)
	}

	failed := make([]store.WritebackOutcome, len(chunk))
	for i := range chunk {
		failed[i] = store.WritebackOutcome{
			FindingID: chunk[i].FindingID, Status: chunk[i].Status, Comment: chunk[i].Comment,
			Outcome: scan.AssessmentFailed, Message: err.Error(),
		}
	}
	d.metrics.wrote(r.ctx, scanner.Name, scan.AssessmentFailed, len(chunk))
	if recordErr := d.recordWritebacks(r, failed, nil); recordErr != nil {
		slog.WarnContext(r.ctx, "that a write-back failed could not be recorded with the findings; the task keeps the error",
			"task", r.task.ID, "scanner", scanner.Name, "digest", r.task.Digest, "error", recordErr.Error())
	}
	return nil, err
}

// recordWritebacks records what became of states the scanner was asked to write. With
// ending the task ends with it; that it could not be ended is the lease that was lost.
func (d *Dispatcher) recordWritebacks(r *run, outcomes []store.WritebackOutcome, ending *store.TaskLease) error {
	// Like the commit of a report, it is not given up because the process is stopping:
	// the source holds what was written.
	ctx, cancel := r.settling(minCommitTimeout)
	defer cancel()
	recorded, err := d.store.RecordWritebacks(ctx, store.RecordWritebacksParams{
		ArtifactID:  *r.task.ArtifactID,
		Scanner:     r.task.Scanner,
		Outcomes:    outcomes,
		Task:        ending,
		Traceparent: telemetry.Traceparent(r.ctx),
	})
	if err != nil {
		return fmt.Errorf("recording what was written back: %w", err)
	}
	if ending != nil && !recorded.TaskEnded {
		return store.ErrLeaseLost
	}
	return nil
}

// unwritten ends a write-back task whose scanner says that it writes nothing back. That
// is no failure and nothing a later attempt changes: the scanner stopped declaring
// write-back after the task was asked for. What is pending stays pending, and is asked
// for again when the scanner declares write-back again (store.Store.SetScannerWriteback).
// It is said once per scanner, not once per task.
func (d *Dispatcher) unwritten(ctx context.Context, r *run, cause error) error {
	task := r.task
	recorded, err := d.store.RecordWritebacks(ctx, store.RecordWritebacksParams{
		ArtifactID: *task.ArtifactID, Scanner: task.Scanner, Task: &store.TaskLease{ID: task.ID, Owner: d.owner},
	})
	if err != nil {
		return err
	}
	if !recorded.TaskEnded {
		return store.ErrLeaseLost
	}
	level := slog.LevelWarn
	if _, said := d.notWriting.LoadOrStore(task.Scanner, struct{}{}); said {
		level = slog.LevelDebug
	}
	slog.Log(ctx, level, "a scanner that is to write triage decisions back says that it writes none; its write-back tasks are dropped, "+
		"and what is pending is written when it declares write-back again", "task", task.ID, "scanner", task.Scanner,
		"digest", task.Digest, "answer", cause.Error())
	return nil
}

// writebackChunks cuts the pending states of an artifact into the parts that go into
// one request each: at most service.MaxAssessments states, and no more than a scanner
// reads of a request (maxWritebackBytes; a single state that weighs more goes alone,
// and is the scanner's to refuse). The order of the states is kept.
func writebackChunks(pending []store.PendingWriteback) [][]store.PendingWriteback {
	var chunks [][]store.PendingWriteback
	start, weight := 0, 0
	for i := range pending {
		state := len(pending[i].Data) + len(pending[i].Status) + len(pending[i].Comment) + writebackFraming
		if i > start && (i-start == service.MaxAssessments || weight+state > maxWritebackBytes) {
			chunks = append(chunks, pending[start:i])
			start, weight = i, 0
		}
		weight += state
	}
	if start < len(pending) {
		chunks = append(chunks, pending[start:])
	}
	return chunks
}
