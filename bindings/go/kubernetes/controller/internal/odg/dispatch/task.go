package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/ocmaccess"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/telemetry"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/service"
)

// Why a task is not scanned now although nothing failed. The flows return them, and
// settle turns each into what becomes of the task.
var (
	// errLeaseLost ends the work on a task that is no longer this worker's.
	errLeaseLost = errors.New("the lease of the task is lost")
	// errRateLimited: the registry host of the content has no token left.
	errRateLimited = errors.New("the registry host has no download token left")
	// errSourcePending: the scanner whose SBOMs this scanner reads has not scanned the
	// artifact yet.
	errSourcePending = errors.New("the scanner the sboms are taken from has not scanned the artifact yet")
	// errNoSBOM: a scanner that only reads SBOMs has none to read, and none will come.
	errNoSBOM = errors.New("no sbom available")
	// errNoUsage: nothing says where the content of the artifact can be fetched.
	errNoUsage = errors.New("no resolvable usage")
	// errNeedsContent: a match task found no stored SBOM to match.
	errNeedsContent = errors.New("no sbom is stored for the artifact: its content is scanned instead")
)

// disposition is what becomes of a task after an error.
type disposition int

const (
	// retry: the attempt failed; the task is tried again later, or stays failed after
	// the last attempt.
	retry disposition = iota
	// busy: the scanner could not take the scan; the attempt does not count.
	busy
	// skipped: there is nothing to scan for this scanner.
	skipped
	// permanent: the attempt failed and another one cannot end differently.
	permanent
)

// classify says what an error of preparing or running a scan, or of writing triage
// decisions back, means for the task.
//
// The order matters: a request that got no answer also matches the error of a deadline
// when the HTTP client gave up, and is safe to repeat either way.
func classify(err error) disposition {
	var answer *service.Error
	var refused *store.ReportError
	switch {
	case errors.Is(err, errNotWritable):
		// The scanner says that it cannot write for the artifact, whatever is to be
		// written: asking again changes nothing. The error wraps the answer of the
		// scanner, which for a scan would mean that there is nothing to scan (below).
		return permanent
	case errors.As(err, &refused):
		// The store refuses the report for what it says. The scanner would say the same
		// about the same artifact again, and the store would refuse it again.
		return permanent
	case errors.Is(err, service.ErrNoAnswer), errors.Is(err, scan.ErrBusy), errors.Is(err, scan.ErrNotReady):
		return busy
	case errors.As(err, &answer):
		switch answer.Status {
		case http.StatusTooManyRequests, http.StatusServiceUnavailable:
			return busy
		case http.StatusUnprocessableEntity:
			return skipped
		default:
			return retry
		}
	case errors.Is(err, scan.ErrSkipped), errors.Is(err, scan.ErrUnsupported), errors.Is(err, errNoSBOM), errors.Is(err, errNoUsage),
		errors.Is(err, ocmaccess.ErrNotAllowed):
		// Also an artifact none of whose usages may be read by its tenant: there is
		// nothing the service may give the scanner.
		return skipped
	case errors.Is(err, scan.ErrSBOMNotAvailable), errors.Is(err, scan.ErrInvalidScanPolicy):
		return permanent
	default:
		// Also service.ErrContent (the content could not be read) and a scan that did
		// not finish in time.
		return retry
	}
}

// busyDelay returns how long a task waits after its scanner could not take it: the
// delay of the dispatcher, or what the scanner asks for with Retry-After when that is
// longer than DefaultBusyDelay, up to MaxBusyDelay. The scanners of the contract ask for
// DefaultBusyDelay, which leaves the delay the dispatcher's own; a scanner that knows
// it is out for longer is not asked again every half minute.
func busyDelay(own time.Duration, err error) time.Duration {
	var answer *service.Error
	if errors.As(err, &answer) && answer.RetryAfter > DefaultBusyDelay {
		return min(answer.RetryAfter, MaxBusyDelay)
	}
	return own
}

// run is a task while a worker works on it.
type run struct {
	task *store.Task
	// claimedAt is when the worker got the task, by the clock of this process.
	claimedAt time.Time
	// process is the context of the worker: it is done when the process is stopping.
	process context.Context
	// ctx is what the work on the task runs under: it carries the span of the task and
	// is done when the process is stopping or the lease is lost.
	ctx context.Context
	// capabilities is what the scanner of the task last said about itself.
	capabilities scan.Capabilities
	// target is the kind of target that was prepared, empty before there is one.
	target scan.TargetKind
	// cleanup removes what the work spooled to disk.
	cleanup func()
	// tokens are the registry hosts a download token was taken of for this work.
	tokens map[string]bool
	// fetch is how the content of the scan gets to the scanner, for a scanner the
	// configuration has fetch content itself; nil for every other scanner, and before
	// that is decided.
	fetch *fetched
}

// lost reports whether the lease of the task is lost.
func (r *run) lost() bool {
	return errors.Is(context.Cause(r.ctx), errLeaseLost)
}

// spanOfScan and spanOfWriteback name the span of a task: a task of the write-back lane
// has a name of its own, every other task is, or leads to, a scan.
const (
	spanOfScan      = "odg.scan_task"
	spanOfWriteback = "odg.writeback_task"
)

// work works on a claimed task until it is ended, parked or put back.
func (d *Dispatcher) work(ctx context.Context, task *store.Task) {
	claimedAt := time.Now()
	parent, options := spanOf(ctx, task)
	name := spanOfScan
	if task.Kind == store.TaskWriteback {
		name = spanOfWriteback
	}
	spanCtx, span := telemetry.Tracer().Start(parent, name, options...)
	defer span.End()

	// The lease is extended for as long as the task is this worker's, also while the
	// process is stopping and the task is put back.
	leaseCtx, stopHeartbeat := context.WithCancel(context.WithoutCancel(spanCtx))
	taskCtx, cancelTask := context.WithCancelCause(spanCtx)
	extended := d.heartbeat(leaseCtx, task, cancelTask)
	r := &run{task: task, claimedAt: claimedAt, process: ctx, ctx: taskCtx, cleanup: func() {}}
	defer func() {
		r.cleanup()
		stopHeartbeat()
		<-extended
		cancelTask(nil)
	}()

	var err error
	switch task.Kind {
	case store.TaskResolve:
		err = d.resolve(r)
	case store.TaskWriteback:
		err = d.writeBack(r)
	case store.TaskContent, store.TaskMatch:
		err = d.scan(r)
	default:
		err = fmt.Errorf("task %d is of kind %q, which no worker knows", task.ID, task.Kind)
	}
	if err != nil {
		span.RecordError(err)
	}
	if settled := d.settle(r, err); settled != nil {
		span.SetStatus(codes.Error, settled.Error())
		slog.WarnContext(spanCtx, "what became of a task could not be recorded; it is taken up again when its lease has run out",
			"task", task.ID, "kind", task.Kind, "scanner", task.Scanner, "error", settled.Error())
	}
}

// spanOf returns what the span of a task is started with. It continues the trace of what
// caused the task; a task of a cause that fans out into many tasks (a re-match wave)
// starts a trace of its own that links to the cause.
func spanOf(ctx context.Context, task *store.Task) (context.Context, []trace.SpanStartOption) {
	options := []trace.SpanStartOption{trace.WithAttributes(
		attribute.String("odg.task.kind", string(task.Kind)),
		attribute.String("odg.scanner", task.Scanner),
		attribute.Int64("odg.task.id", task.ID),
		attribute.String("odg.task.priority", task.Priority.String()),
		attribute.Int("odg.task.attempt", task.Attempts),
		attribute.String("odg.task.cause", task.Cause),
		attribute.String("odg.artifact.digest", task.Digest),
	)}
	cause := telemetry.ContextWithTraceparent(ctx, task.Traceparent)
	if !task.TraceLink {
		return cause, options
	}
	if link := trace.LinkFromContext(cause); link.SpanContext.IsValid() {
		options = append(options, trace.WithLinks(link))
	}
	return ctx, append(options, trace.WithNewRoot())
}

// heartbeat extends the lease of the task until ctx is done. When the lease is lost it
// ends the work on the task. The returned channel is closed when it has stopped.
func (d *Dispatcher) heartbeat(ctx context.Context, task *store.Task, cancelTask context.CancelCauseFunc) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(d.lease / 3)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			err := d.store.Heartbeat(ctx, task.ID, d.owner, d.lease)
			switch {
			case errors.Is(err, store.ErrLeaseLost):
				cancelTask(errLeaseLost)
				return
			case err != nil && ctx.Err() == nil:
				slog.WarnContext(ctx, "the lease of a task could not be extended", "task", task.ID, "error", err.Error())
			}
		}
	}()
	return done
}

// settling returns a context for the statement that says what became of a task. It
// outlives the work on the task, which may have ended because the process is stopping.
func (r *run) settling(timeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(r.ctx), timeout)
}

// settle decides what becomes of a task whose work ended with err, and records it. A
// nil error means the work settled the task itself (its report is committed, it waits
// for its scanner, it is finished). It returns the error of recording.
func (d *Dispatcher) settle(r *run, err error) error {
	task := r.task
	ctx, cancel := r.settling(settleTimeout)
	defer cancel()

	var settled error
	switch {
	case err == nil:
		return nil
	case r.lost(), errors.Is(err, store.ErrLeaseLost):
		// The task is another worker's now: nothing of this run is written.
		slog.WarnContext(ctx, "the lease of a task was lost while it was worked on; the work is given up",
			"task", task.ID, "kind", task.Kind, "scanner", task.Scanner)
		return nil
	case r.process.Err() != nil:
		settled = d.release(ctx, r, 0, false, telemetry.ReasonShutdown, "")
	case errors.Is(err, errRateLimited):
		settled = d.release(ctx, r, d.o.RateLimitDelay, false, telemetry.ReasonRateLimited, "")
	case errors.Is(err, errSourcePending):
		// The scanner is kept waiting by another one. It was not asked, so this is no
		// release of a busy scanner: the alert on scanners that take no scans counts
		// those only. The delay is the longest the task waits: the end of the scan it
		// waits for makes it due (supplied), and so does finding, now that the task is
		// back in the queue, that the scan has ended meanwhile (waited).
		if settled = d.release(ctx, r, d.o.SBOMWait, false, telemetry.ReasonSBOMWait, err.Error()); settled == nil {
			d.waited(ctx, r)
		}
	case errors.Is(err, errNeedsContent):
		settled = d.upgrade(ctx, r)
	case task.Kind == store.TaskWriteback && errors.Is(err, scan.ErrUnsupported):
		// The scanner writes nothing back (any more). That is no failure of the task,
		// and asking again changes nothing before the scanner says otherwise.
		settled = d.unwritten(ctx, r, err)
	default:
		switch classify(err) {
		case busy:
			settled = d.release(ctx, r, busyDelay(d.o.BusyDelay, err), false, telemetry.ReasonBusy, err.Error())
		case skipped:
			settled = d.skip(ctx, r, err.Error())
		case permanent:
			settled = d.fail(ctx, r, err, false)
		case retry:
			settled = d.fail(ctx, r, err, true)
		}
	}
	if errors.Is(settled, store.ErrLeaseLost) {
		return nil
	}
	return settled
}

// release gives the task back to the queue.
func (d *Dispatcher) release(ctx context.Context, r *run, delay time.Duration, countAttempt bool, reason, message string) error {
	if err := d.store.Release(ctx, r.task.ID, d.owner, delay, countAttempt, message); err != nil {
		return err
	}
	d.metrics.released(ctx, r.task.Scanner, reason)
	slog.DebugContext(ctx, "task went back to the queue", "task", r.task.ID, "scanner", r.task.Scanner, "reason", reason,
		"delay", delay.String(), "message", message)
	return nil
}

// upgrade turns a match task that found no stored SBOM into a content task and gives
// it back to the queue at once: its next claim scans the content.
func (d *Dispatcher) upgrade(ctx context.Context, r *run) error {
	task := r.task
	err := d.store.InTx(ctx, func(tx *store.Tx) error {
		_, err := tx.Enqueue(ctx, store.NewTask{
			Kind: store.TaskContent, Scanner: task.Scanner, ArtifactID: *task.ArtifactID, Mode: task.Mode,
			Priority: task.Priority, Cause: task.Cause, Traceparent: task.Traceparent, TraceLink: task.TraceLink,
		})
		if err != nil {
			return err
		}
		return tx.Release(ctx, task.ID, d.owner, 0, false, "")
	})
	if err != nil {
		return err
	}
	slog.InfoContext(ctx, "no sbom is stored for the artifact of a match task; its content is scanned", "task", task.ID,
		"scanner", task.Scanner, "digest", task.Digest)
	return nil
}

// scans reports whether the work on a task is a scan of an artifact, which has an entry
// in the scan history however it ends. A task that finds out a digest has no artifact
// yet, and a write-back is no scan.
func scans(task *store.Task) bool {
	return task.ArtifactID != nil && task.Kind != store.TaskWriteback
}

// skip records that there was nothing to scan and ends the task.
func (d *Dispatcher) skip(ctx context.Context, r *run, reason string) error {
	task := r.task
	err := d.store.InTx(ctx, func(tx *store.Tx) error {
		if scans(task) {
			if _, err := tx.RecordScan(ctx, d.record(r, store.ScanSkipped, reason)); err != nil {
				return err
			}
		}
		return d.finish(ctx, tx, task)
	})
	if err != nil {
		return err
	}
	d.supplied(ctx, r)
	d.metrics.scanned(ctx, r, store.ScanSkipped)
	slog.InfoContext(ctx, "scan skipped", "task", task.ID, "scanner", task.Scanner, "digest", task.Digest, "reason", reason)
	return nil
}

// finish ends a task of this worker in a transaction that has stored the result of its
// work. The lease is checked on the row of the task, which the transaction holds from
// then on: a task that went to another worker is not ended by this one.
func (d *Dispatcher) finish(ctx context.Context, tx *store.Tx, task *store.Task) error {
	if err := tx.Heartbeat(ctx, task.ID, d.owner, d.lease); err != nil {
		return err
	}
	return tx.FinishTask(ctx, task.ID)
}

// fail records a failed attempt. With again the task is tried again after a delay that
// grows with every attempt, until the last attempt is used up; without it, or then, it
// stays failed until someone retries it or it is asked for again.
func (d *Dispatcher) fail(ctx context.Context, r *run, cause error, again bool) error {
	task := r.task
	message := cause.Error()
	again = again && task.Attempts < d.maxAttempts
	delay := retryBackoff(d.o.RetryBackoff, task.Attempts)
	err := d.store.InTx(ctx, func(tx *store.Tx) error {
		// A task that finds out a digest has no artifact a scan could be recorded for,
		// and a write-back is no scan: their error is kept on the task.
		if scans(task) {
			if _, err := tx.RecordScan(ctx, d.record(r, store.ScanFailed, message)); err != nil {
				return err
			}
		}
		if again {
			return tx.Release(ctx, task.ID, d.owner, delay, true, message)
		}
		return tx.Fail(ctx, task.ID, d.owner, message)
	})
	if err != nil {
		return err
	}
	d.metrics.scanned(ctx, r, store.ScanFailed)
	if again {
		d.metrics.released(ctx, task.Scanner, telemetry.ReasonError)
		slog.WarnContext(ctx, "attempt failed; the task is tried again", "task", task.ID, "kind", task.Kind, "scanner", task.Scanner,
			"digest", task.Digest, "attempt", task.Attempts, "retry_in", delay.String(), "error", message)
		return nil
	}
	d.supplied(ctx, r)
	slog.ErrorContext(ctx, "task failed", "task", task.ID, "kind", task.Kind, "scanner", task.Scanner, "digest", task.Digest,
		"attempts", task.Attempts, "error", message)
	return nil
}

// record is the entry of the scan history for a scan of the task that has no report.
func (d *Dispatcher) record(r *run, status, message string) store.ScanRecord {
	return store.ScanRecord{
		ArtifactID:     *r.task.ArtifactID,
		Scanner:        r.task.Scanner,
		ScannerVersion: r.capabilities.Version,
		Kind:           store.ScanKind(r.task.Kind),
		Status:         status,
		Cause:          r.task.Cause,
		Target:         string(r.target),
		StartedAt:      r.claimedAt,
		Details:        fetchDetails(r),
		Error:          message,
	}
}

// park makes the task wait for a scan its scanner accepted. What the details of the
// scan say about how its content got to the scanner waits with it (store.Task.Details):
// the run that reads the report knows the request no more.
func (d *Dispatcher) park(r *run, accepted *service.Accepted) error {
	id := accepted.ID
	if id == "" {
		id = r.task.ExternalID
	}
	if id == "" {
		return fmt.Errorf("the scanner accepted the scan without naming it")
	}
	ctx, cancel := r.settling(settleTimeout)
	defer cancel()
	delay := min(max(accepted.RetryAfter, d.o.PollDelay), MaxRetryBackoff)
	if err := d.store.Wait(ctx, r.task.ID, d.owner, id, delay, fetchDetails(r)); err != nil {
		return err
	}
	slog.DebugContext(ctx, "the scanner accepted the scan for later", "task", r.task.ID, "scanner", r.task.Scanner, "scan", id,
		"poll_in", delay.String())
	return nil
}
