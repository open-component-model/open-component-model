package scheduler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/telemetry"
)

// What one round of maintenance does about evidence.
const (
	// evidenceSweepBatch is how many documents of evidence one transaction looks at.
	evidenceSweepBatch = 1000
	// evidenceSweeps is how many such transactions a round runs at most, while each of
	// them finds something to remove. A round that finds nothing costs one.
	evidenceSweeps = 20
)

// maintain is one round of maintenance. Each task stands for itself: one that fails
// does not keep the others from running, and each records when it last succeeded.
//
// Nothing here deletes what was scanned, found or decided: tasks go back to the queue,
// login state that has expired goes, and history goes only as whole partitions and only
// when a retention is configured. What scanners delivered goes only when a retention
// is configured for it, and only what the history that is kept and the state of the
// artifacts no longer reference.
func (s *Scheduler) maintain(ctx context.Context) error {
	var errs []error
	run := func(task string, do func() error) {
		if err := do(); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", task, err))
			return
		}
		s.metrics.maintenance.Record(ctx, float64(time.Now().Unix()), metric.WithAttributes(attribute.String(telemetry.AttrTask, task)))
	}

	run(telemetry.MaintenanceReap, func() error {
		reaped, err := s.store.ReapExpired(ctx)
		if reaped > 0 {
			s.metrics.reaped.Add(ctx, reaped)
			slog.WarnContext(ctx, "tasks whose worker did not extend its lease went back to the queue", "tasks", reaped)
		}
		return err
	})
	run(telemetry.MaintenanceSweepAuth, func() error {
		_, _, err := s.store.SweepAuth(ctx)
		return err
	})
	run(telemetry.MaintenanceEnsurePartitions, func() error {
		return s.store.EnsurePartitions(ctx)
	})
	run(telemetry.MaintenanceDropPartitions, func() error {
		var failed []error
		for _, table := range []string{store.TableScans, store.TableEvents} {
			// Without a retention nothing is dropped: the store does nothing for zero.
			dropped, err := s.store.DropExpiredPartitions(ctx, table, s.retention[table])
			if err != nil {
				failed = append(failed, err)
				continue
			}
			if len(dropped) > 0 {
				slog.InfoContext(ctx, "history older than the retention was dropped", "table", table,
					"retention", s.retention[table].String(), "partitions", dropped)
			}
		}
		return errors.Join(failed...)
	})
	// After the history: evidence that only dropped scans referenced can go.
	run(telemetry.MaintenanceSweepEvidence, func() error {
		var removed int
		var size int64
		for range evidenceSweeps {
			// Without a retention nothing is removed: the store does nothing for zero.
			swept, err := s.store.SweepEvidence(ctx, s.evidenceRetention, evidenceSweepBatch)
			if err != nil {
				return err
			}
			removed, size = removed+swept.Removed, size+swept.Bytes
			if swept.Removed == 0 || swept.Complete {
				break
			}
		}
		if removed > 0 {
			slog.InfoContext(ctx, "evidence older than the retention that nothing references any more was removed",
				"retention", s.evidenceRetention.String(), "documents", removed, "bytes", size)
		}
		return nil
	})
	return errors.Join(errs...)
}

// runOperations is one round of the operations runner: it runs every triage policy
// activation it can claim, one after the other. An activation is claimed when it is
// pending, or when the process that ran it did not extend its lease: it is then
// continued behind the last batch that process committed.
func (s *Scheduler) runOperations(ctx context.Context) error {
	for ctx.Err() == nil {
		operation, err := s.store.ClaimOperation(ctx, []store.OperationKind{store.OperationTriagePolicyActivation}, s.owner, s.o.OperationLease)
		if err != nil {
			return err
		}
		if operation == nil {
			return nil
		}
		s.runActivation(ctx, operation)
	}
	return nil
}

// runActivation runs a claimed triage policy activation until it has finished, the
// process is stopping or another process has taken it over.
func (s *Scheduler) runActivation(ctx context.Context, operation *store.Operation) {
	ctx, span := telemetry.Tracer().Start(telemetry.ContextWithTraceparent(ctx, operation.Traceparent), "odg.operation",
		trace.WithAttributes(
			attribute.Int64("odg.operation.id", operation.ID),
			attribute.String("odg.operation.kind", string(operation.Kind)),
			attribute.String("odg.operation.subject", operation.Subject),
		))
	defer span.End()
	slog.InfoContext(ctx, "triage policy activation is run", "operation", operation.ID, "triage_policy", operation.Subject,
		"processed", operation.Processed)

	var logged time.Time
	err := s.store.RunActivation(ctx, operation, store.ActivationOptions{
		Lease: s.o.OperationLease,
		Progress: func(processed int64, total *int64) {
			if time.Since(logged) >= progressInterval {
				logged = time.Now()
				slog.InfoContext(ctx, "triage policy activation", "operation", operation.ID, "processed", processed, "total", totalOf(total))
			}
			if s.o.Progress != nil {
				s.o.Progress(operation.ID, processed, total)
			}
		},
	})
	switch {
	case err == nil:
		slog.InfoContext(ctx, "triage policy is in force", "operation", operation.ID, "triage_policy", operation.Subject)
	case errors.Is(err, store.ErrLeaseLost):
		slog.InfoContext(ctx, "triage policy activation was taken over by another process", "operation", operation.ID)
	case ctx.Err() != nil:
		// The process is stopping. The operation stays running: when its lease has run
		// out, whoever claims it continues it.
		slog.InfoContext(ctx, "triage policy activation is interrupted; it is continued by the process that claims it next", "operation", operation.ID)
	default:
		// The operation is still this process's: it ends as failed, so that it does not
		// keep the next activation from being created.
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		slog.ErrorContext(ctx, "triage policy activation failed", "operation", operation.ID, "triage_policy", operation.Subject, "error", err.Error())
		finishCtx, cancel := finishing(ctx)
		defer cancel()
		if err := s.store.FinishOperation(finishCtx, operation.ID, s.owner, store.OperationFailed, errorText(err)); err != nil && !errors.Is(err, store.ErrLeaseLost) {
			slog.WarnContext(ctx, "the failed activation could not be recorded as failed", "operation", operation.ID, "error", err.Error())
		}
	}
}

// totalOf renders the total of an operation for a log line.
func totalOf(total *int64) any {
	if total == nil {
		return "unknown"
	}
	return *total
}
