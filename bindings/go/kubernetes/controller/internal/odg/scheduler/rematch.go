package scheduler

import (
	"context"
	"encoding/json/v2"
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
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

// waveCursor is the cursor of a re-match wave operation: the vulnerability database the
// wave was started for.
type waveCursor struct {
	DBUpdatedAt time.Time `json:"db_updated_at"`
}

// waveTolerance is how much newer than the database of the newest wave the recorded
// database time must be before the wave for it counts as missing. The two times go
// through different encodings; real refreshes are hours apart.
const waveTolerance = time.Second

// waveWatch is what the loop of a scanner remembers between its rounds.
type waveWatch struct {
	// missingSince is since when the database time recorded for the scanner has had no
	// wave; zero while it has one.
	missingSince time.Time
}

// rematch is one round of the re-match trigger for a scanner. It asks the scanner for
// its capabilities, which hands what the scanner declares to where the declarations are
// kept: a declaration that is news there makes every scan policy due (see
// scanners.Registry.Select). When the vulnerability database of the scanner is newer
// than every one recorded before, this process (and no other: the store settles that)
// starts a re-match wave. Then it records the progress of the waves that are running.
func (s *Scheduler) rematch(ctx context.Context, scanner string) error {
	var errs []error
	status, ok := s.scanners.Poll(ctx, scanner)
	if ok && status.Healthy && !status.Capabilities.DBUpdatedAt.IsZero() {
		updated := status.Capabilities.DBUpdatedAt
		news, err := s.store.AdvanceScannerDB(ctx, scanner, updated)
		switch {
		case err != nil:
			errs = append(errs, err)
		case news:
			errs = append(errs, s.startWave(ctx, scanner, updated))
		}
	}
	errs = append(errs, s.recoverWave(ctx, scanner), s.trackWaves(ctx, scanner))
	return errors.Join(errs...)
}

// startWave starts the re-match wave of a scanner for the vulnerability database of the
// given time: a wave that is still running is superseded (it did not finish within one
// refresh of the database, which is the signal that re-matching does not keep up), a
// match task is enqueued for every artifact the scanner has scanned, and the wave is
// recorded as an operation whose total is the number of those tasks.
//
// The tasks link to the span of the wave instead of becoming its children: one wave is
// not one trace with a span per artifact.
func (s *Scheduler) startWave(ctx context.Context, scanner string, updated time.Time) error {
	if err := s.supersedeWaves(ctx, scanner, updated); err != nil {
		return err
	}

	ctx, span := telemetry.Tracer().Start(ctx, "odg.rematch_wave", trace.WithNewRoot(), trace.WithAttributes(
		attribute.String("odg.scanner", scanner), attribute.String("odg.scanner.db_updated_at", updated.UTC().Format(time.RFC3339))))
	defer span.End()
	failed := func(err error) error {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return err
	}
	traceparent := telemetry.Traceparent(ctx)

	enqueued, err := s.store.EnqueueMatchForScanner(ctx, scanner, traceparent)
	if err != nil {
		return failed(err)
	}
	cursor, err := json.Marshal(waveCursor{DBUpdatedAt: updated.UTC()}, ocmruntime.JSONOptions)
	if err != nil {
		return failed(err)
	}
	operation, err := s.store.CreateOperation(ctx, store.NewOperation{
		Kind: store.OperationRematchWave, Subject: scanner, State: store.OperationRunning,
		Cursor: cursor, Total: &enqueued, Traceparent: traceparent,
	})
	switch {
	case errors.Is(err, store.ErrOperationActive):
		// Another process recorded a wave for this scanner in the same moment, which
		// happens when several of them find a database time without a wave (see
		// recoverWave). The tasks are enqueued either way; those this process enqueued
		// are added to what the recorded wave counts.
		slog.InfoContext(ctx, "a re-match wave of the scanner is recorded already", "scanner", scanner, "tasks", enqueued)
		if err := s.addToWave(ctx, scanner, updated, enqueued); err != nil {
			return failed(err)
		}
	case err != nil:
		return failed(err)
	default:
		span.SetAttributes(attribute.Int64("odg.operation.id", operation.ID), attribute.Int64("odg.wave.tasks", enqueued))
		slog.InfoContext(ctx, "re-match wave started", "scanner", scanner, "db_updated_at", updated.UTC(),
			"tasks", enqueued, "operation", operation.ID)
	}
	s.waves[scanner].missingSince = time.Time{}
	return nil
}

// supersedeWaves ends the running waves of a scanner that were started for an older
// vulnerability database than the given one.
func (s *Scheduler) supersedeWaves(ctx context.Context, scanner string, updated time.Time) error {
	running, err := s.runningWaves(ctx, scanner)
	if err != nil {
		return err
	}
	for i := range running {
		operation := &running[i]
		if started, ok := waveDatabase(operation); ok && !started.Before(updated) {
			continue
		}
		err := s.store.FinishOperation(ctx, operation.ID, "", store.OperationSuperseded, "")
		switch {
		case errors.Is(err, store.ErrLeaseLost):
			// Another process ended it first, and has counted it.
		case err != nil:
			return err
		default:
			s.waveEnded(ctx, operation, telemetry.OutcomeSuperseded)
		}
	}
	return nil
}

// addToWave adds tasks to the total of the running wave of a scanner for the
// vulnerability database of the given time, which another process recorded.
func (s *Scheduler) addToWave(ctx context.Context, scanner string, updated time.Time, tasks int64) error {
	if tasks == 0 {
		return nil
	}
	running, err := s.runningWaves(ctx, scanner)
	if err != nil {
		return err
	}
	for i := range running {
		operation := &running[i]
		if started, ok := waveDatabase(operation); !ok || started.Sub(updated).Abs() > waveTolerance {
			continue
		}
		total := tasks
		if operation.Total != nil {
			total += *operation.Total
		}
		err := s.store.AdvanceOperation(ctx, operation.ID, "", store.OperationProgress{Processed: operation.Processed, Total: &total}, 0)
		if err != nil && !errors.Is(err, store.ErrLeaseLost) {
			return err
		}
	}
	return nil
}

// recoverWave starts the wave for the database time recorded for a scanner when there
// has been none for a while. The process that records a newer time starts its wave
// right away; one that dies in between leaves a time without a wave, and nothing would
// re-match until the next refresh of the database.
func (s *Scheduler) recoverWave(ctx context.Context, scanner string) error {
	watch := s.waves[scanner]
	state, err := s.store.GetScannerState(ctx, scanner)
	if err != nil {
		return err
	}
	if state.DBUpdatedAt == nil {
		watch.missingSince = time.Time{}
		return nil
	}
	newest, _, err := s.store.ListOperations(ctx, store.OperationFilter{
		Kinds: []store.OperationKind{store.OperationRematchWave}, Subject: scanner,
	}, store.Page{Size: 1})
	if err != nil {
		return err
	}
	if len(newest) > 0 {
		if started, ok := waveDatabase(&newest[0]); ok && !started.Add(waveTolerance).Before(*state.DBUpdatedAt) {
			watch.missingSince = time.Time{}
			return nil
		}
	}
	switch {
	case watch.missingSince.IsZero():
		watch.missingSince = time.Now()
		return nil
	case time.Since(watch.missingSince) < s.o.WaveRecovery:
		return nil
	}
	slog.WarnContext(ctx, "the vulnerability database recorded for a scanner has no re-match wave; it is started now",
		"scanner", scanner, "db_updated_at", *state.DBUpdatedAt)
	return s.startWave(ctx, scanner, *state.DBUpdatedAt)
}

// trackWaves records how far the running waves of a scanner are and ends those whose
// tasks are done. A wave is over when none of the tasks that were in the queue when it
// started remains; tasks that failed do not keep it open.
func (s *Scheduler) trackWaves(ctx context.Context, scanner string) error {
	running, err := s.runningWaves(ctx, scanner)
	if err != nil {
		return err
	}
	for i := range running {
		operation := &running[i]
		if operation.StartedAt == nil {
			continue
		}
		remaining, err := s.store.WaveRemaining(ctx, scanner, *operation.StartedAt)
		if err != nil {
			return err
		}
		var total int64
		if operation.Total != nil {
			total = *operation.Total
		}
		// Tasks that were queued before the wave count as remaining without being part
		// of its total.
		processed := max(total-remaining, 0)
		if processed != operation.Processed {
			err := s.store.AdvanceOperation(ctx, operation.ID, "", store.OperationProgress{Processed: processed}, 0)
			if errors.Is(err, store.ErrLeaseLost) {
				continue // ended by another process meanwhile
			}
			if err != nil {
				return err
			}
		}
		if remaining > 0 {
			continue
		}
		err = s.store.FinishOperation(ctx, operation.ID, "", store.OperationSucceeded, "")
		switch {
		case errors.Is(err, store.ErrLeaseLost):
		case err != nil:
			return err
		default:
			s.waveEnded(ctx, operation, telemetry.OutcomeCompleted)
			slog.InfoContext(ctx, "re-match wave completed", "scanner", scanner, "tasks", total, "operation", operation.ID)
		}
	}
	return nil
}

func (s *Scheduler) runningWaves(ctx context.Context, scanner string) ([]store.Operation, error) {
	running, _, err := s.store.ListOperations(ctx, store.OperationFilter{
		Kinds:   []store.OperationKind{store.OperationRematchWave},
		States:  []store.OperationState{store.OperationRunning},
		Subject: scanner,
	}, store.Page{Size: store.MaxPageSize})
	if err != nil {
		return nil, fmt.Errorf("reading the running re-match waves of scanner %q: %w", scanner, err)
	}
	return running, nil
}

// waveEnded records how long a wave took until it ended.
func (s *Scheduler) waveEnded(ctx context.Context, operation *store.Operation, outcome string) {
	if operation.StartedAt == nil {
		return
	}
	s.metrics.waveDuration.Record(ctx, max(time.Since(*operation.StartedAt).Seconds(), 0), metric.WithAttributes(
		attribute.String(telemetry.AttrScanner, operation.Subject), attribute.String(telemetry.AttrOutcome, outcome)))
}

// waveDatabase returns the time of the vulnerability database a wave was started for.
func waveDatabase(operation *store.Operation) (time.Time, bool) {
	var cursor waveCursor
	if err := json.Unmarshal(operation.Cursor, &cursor); err != nil || cursor.DBUpdatedAt.IsZero() {
		return time.Time{}, false
	}
	return cursor.DBUpdatedAt, true
}
