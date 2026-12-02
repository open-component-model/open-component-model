package scheduler

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scheduler/plan"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/telemetry"
)

// changeFeed is one round of the change-feed trigger for a scanner: it asks a scanner
// that has a change feed which artifacts changed at its source since the recorded
// cursor, enqueues a match task for those the service follows, and moves the cursor.
//
// Several processes may read the same stretch of the feed. Their tasks are the same
// tasks (there is one per scanner and artifact), and the cursor is moved by a
// compare-and-set that one of them wins. A read that fails leaves the cursor where it
// is: the next round reads the stretch again.
func (s *Scheduler) changeFeed(ctx context.Context, scanner string) error {
	status, ok := s.scanners.Status(scanner)
	if !ok || !status.Known() || !status.Capabilities.ChangeFeed {
		return nil
	}
	client, ok := s.scanners.Client(scanner)
	if !ok {
		return nil
	}
	state, err := s.store.GetScannerState(ctx, scanner)
	if err != nil {
		return err
	}

	readCtx, cancel := context.WithTimeout(ctx, s.o.ChangeFeedTimeout)
	digests, next, err := client.Changes(readCtx, state.Cursor)
	cancel()
	if err != nil {
		return fmt.Errorf("reading the change feed of scanner %q: %w", scanner, err)
	}
	artifacts, err := s.store.TrackedDigests(ctx, scanner, digests)
	if err != nil {
		return err
	}
	if len(artifacts) > 0 {
		if err := s.enqueueChanged(ctx, scanner, artifacts); err != nil {
			return err
		}
	}
	// Recorded after every read, also when nothing moved: it is how the service knows
	// when the feed was last read.
	if _, err := s.store.SetScannerCursor(ctx, scanner, state.Cursor, next); err != nil {
		return err
	}
	s.metrics.changeFeed.Record(ctx, float64(time.Now().Unix()), metric.WithAttributes(attribute.String(telemetry.AttrScanner, scanner)))
	return nil
}

// enqueueChanged enqueues a match task for every artifact a change feed announced, in
// the order of the artifacts. A task that is running is asked to run once more: its run
// may have read the source before the change.
func (s *Scheduler) enqueueChanged(ctx context.Context, scanner string, artifacts []int64) error {
	ctx, span := telemetry.Tracer().Start(ctx, "odg.change_feed", trace.WithNewRoot(), trace.WithAttributes(
		attribute.String("odg.scanner", scanner), attribute.Int("odg.change_feed.artifacts", len(artifacts))))
	defer span.End()
	traceparent := telemetry.Traceparent(ctx)

	err := s.store.InTx(ctx, func(tx *store.Tx) error {
		for _, artifact := range artifacts {
			_, err := tx.Enqueue(ctx, store.NewTask{
				Kind: store.TaskMatch, Scanner: scanner, ArtifactID: artifact, Priority: plan.PriorityChange,
				Cause: store.CauseChangeFeed, Traceparent: traceparent, TraceLink: true, RerunIfRunning: true,
			})
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		span.RecordError(err)
		return err
	}
	slog.InfoContext(ctx, "the source of a scanner announced changes", "scanner", scanner, "artifacts", len(artifacts))
	return nil
}
