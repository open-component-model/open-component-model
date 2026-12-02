package importer

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

// Defaults of Options.
const (
	// DefaultBatchSize is the number of legacy rows, or of findings in their usages,
	// one transaction imports.
	DefaultBatchSize = 5000
	// DefaultLease is how long an import stays with a process after each batch.
	DefaultLease = 2 * time.Minute
)

// The phases of an import, in order, as they are named in the position of its
// operation.
const (
	// PhaseRows reads the legacy table and stores what its rows are.
	PhaseRows = "rows"
	// PhaseReassess assesses every finding in every usage.
	PhaseReassess = "reassess"
	// PhaseLegacyEffective records the effective state every imported finding had in
	// odg-core.
	PhaseLegacyEffective = "legacy_effective"
	// phaseDone is the position after the last phase.
	phaseDone = "done"
)

// The passes of the phase rows, in order. Each reads one part of the table from its
// start to its end.
const (
	passRescorings = "rescorings"
	passScanInfos  = "scan_infos"
	passEntries    = "entries"
)

// releaseTimeout bounds giving the import back when a run ends before the import does.
const releaseTimeout = 5 * time.Second

// ErrRunning says that the import of the source is running in another process: a
// second one does not run beside it.
var ErrRunning = errors.New("the legacy import is running in another process")

// ErrOtherImport says that the import of another source was begun and never finished.
// Imports are run one after the other.
var ErrOtherImport = errors.New("the import of another legacy database is unfinished")

// Options configures an import.
type Options struct {
	// Store is the database of the service, migrated and with a triage policy in force.
	Store *store.Store
	// Source is the legacy database.
	Source *Source
	// Owner names this process as the holder of the import's lease (server.Environment.Owner).
	Owner string
	// BatchSize is the number of rows per transaction; DefaultBatchSize when it is not
	// positive.
	BatchSize int
	// DryRun reads and maps everything and writes nothing.
	DryRun bool
	// Force imports a source again that was imported before, and starts an import over
	// that was begun and not finished.
	Force bool
	// Lease is how long the import stays with this process after each batch;
	// DefaultLease when it is not positive. A process that dies keeps other runs out
	// for that long.
	Lease time.Duration
	// Progress, when set, is called after every batch that was committed, in the
	// goroutine of Run.
	Progress func(Progress)
}

// Progress is how far an import is.
type Progress struct {
	// Operation is the id of the operation, 0 for a dry run.
	Operation int64
	// Phase is the phase the batch belongs to that was committed, Pass its pass of the
	// phase rows.
	Phase string
	Pass  string
	// Processed and Total count legacy rows (phases rows and legacy_effective) and
	// findings in their usages (phase reassess) together. Total grows while the phase
	// reassess runs: how many there are is known when they are assessed.
	Processed int64
	Total     int64
}

// cursor is the position of an import: the member cursor of its operation. It is
// written in the transaction of the batch it follows.
type cursor struct {
	// Phase is the phase to continue with.
	Phase string `json:"phase"`
	// Pass is the pass of the phase rows to continue with.
	Pass string `json:"pass,omitempty"`
	// LastID is the primary key of the last legacy row that was read in the pass, or in
	// the phase legacy_effective; empty at their start.
	LastID string `json:"last_id,omitempty"`
	// ResourceID and FindingID are the last pair that was assessed in the phase reassess
	// (store.Pair); zero at its start.
	ResourceID int64 `json:"resource_id,omitzero"`
	FindingID  int64 `json:"finding_id,omitzero"`
	// Counts is what the import did up to this position.
	Counts Counts `json:"counts"`
}

// run is one run of an import.
type run struct {
	o   Options
	op  *store.Operation
	cur cursor
	// processed and total are the progress of the operation as of the last commit.
	processed int64
	total     int64
	// known are the rescorings the service holds, by what they say (see decisionKey).
	known   map[decisionKey]struct{}
	skips   skipLog
	timings []PhaseTiming
}

// Run imports the legacy database of o.Source into the database of the service and
// returns what it did. See the package documentation for what is imported and how.
//
// The import is one operation of kind legacy_import whose subject is the fingerprint of
// the source. A source that was imported is not imported again (Report.AlreadyImported)
// unless o.Force is set. An import that was interrupted continues after the last batch
// it committed. While a process runs it, another one gets ErrRunning.
//
// When the context ends, or anything fails, the operation keeps its position and the
// next run continues there.
func Run(ctx context.Context, o Options) (*Report, error) {
	if o.Store == nil || o.Source == nil {
		return nil, errors.New("legacy import: the store and the source are required")
	}
	if o.BatchSize <= 0 {
		o.BatchSize = DefaultBatchSize
	}
	if o.Lease <= 0 {
		o.Lease = DefaultLease
	}
	r := &run{o: o}
	if o.DryRun {
		return r.dryRun(ctx)
	}
	if o.Owner == "" {
		return nil, errors.New("legacy import: the owner is empty")
	}

	// Rescorings are made, and findings assessed, under the triage policy in force.
	if _, err := o.Store.ActiveTriagePolicy(ctx); errors.Is(err, store.ErrNotFound) {
		return nil, errors.New("legacy import: no triage policy is in force yet: a process of the service puts the first one in force when it starts")
	} else if err != nil {
		return nil, err
	}
	size, err := o.Source.extent(ctx)
	if err != nil {
		return nil, err
	}
	report, err := r.begin(ctx, size)
	if err != nil || report != nil {
		return report, err
	}
	resumed := r.processed > 0 || r.cur.Phase != PhaseRows || r.cur.Pass != passRescorings || r.cur.LastID != ""

	err = r.phases(ctx, size)
	if err == nil {
		err = o.Store.FinishOperation(ctx, r.op.ID, o.Owner, store.OperationSucceeded, "")
	}
	switch {
	case err == nil:
	case errors.Is(err, store.ErrLeaseLost):
		return nil, fmt.Errorf("legacy import (operation %d): another process took it over: %w", r.op.ID, err)
	default:
		r.release(ctx)
		return nil, fmt.Errorf("legacy import (operation %d) stopped in phase %s; it continues there when it is run again: %w",
			r.op.ID, r.cur.Phase, err)
	}
	return &Report{
		Source: o.Source.Name(), Operation: r.op.ID, Resumed: resumed, Counts: r.cur.Counts, Phases: r.timings,
	}, nil
}

// begin finds or creates the operation of the import and takes its lease. It returns a
// report instead when there is nothing to do.
func (r *run) begin(ctx context.Context, size extent) (*Report, error) {
	db, subject := r.o.Store, r.o.Source.Fingerprint()
	kinds := []store.OperationKind{store.OperationLegacyImport}
	for {
		operations, _, err := db.ListOperations(ctx, store.OperationFilter{Kinds: kinds, Subject: subject}, store.Page{Size: 1})
		if err != nil {
			return nil, err
		}
		var last *store.Operation
		if len(operations) > 0 {
			last = &operations[0]
		}
		active := last != nil && (last.State == store.OperationPending || last.State == store.OperationRunning)

		if last != nil && last.State == store.OperationSucceeded && !r.o.Force {
			var done cursor
			if err := json.Unmarshal(last.Cursor, &done); err != nil {
				return nil, fmt.Errorf("legacy import: position of operation %d: %w", last.ID, err)
			}
			return &Report{Source: r.o.Source.Name(), Operation: last.ID, AlreadyImported: true, Counts: done.Counts}, nil
		}
		if !active {
			first, err := json.Marshal(cursor{Phase: PhaseRows, Pass: passRescorings}, ocmruntime.JSONOptions)
			if err != nil {
				return nil, err
			}
			total := size.rows + size.findings
			if _, err = db.CreateOperation(ctx, store.NewOperation{
				Kind: store.OperationLegacyImport, Subject: subject, Cursor: first, Total: &total,
			}); err != nil && !errors.Is(err, store.ErrOperationActive) {
				return nil, err
			}
			// Created here or, at the same moment, by another process: who runs it is
			// decided by the claim, as for one that was there before. It is the import
			// that was asked for, forced or not.
			r.o.Force = false
			continue
		}

		claimed, err := db.ClaimOperation(ctx, kinds, r.o.Owner, r.o.Lease)
		if err != nil {
			return nil, err
		}
		switch {
		case claimed == nil:
			return nil, fmt.Errorf("%w (operation %d, held by %s): run the command again when it has ended, or when its lease of %s has run out",
				ErrRunning, last.ID, last.LeaseOwner, r.o.Lease)
		case claimed.ID != last.ID:
			// The claim takes the oldest unfinished import, and that is one of another source.
			r.op = claimed
			r.processed = claimed.Processed
			r.release(ctx)
			return nil, fmt.Errorf("%w (operation %d): run the command with its --from first, to its end", ErrOtherImport, claimed.ID)
		}
		r.op = claimed
		if r.o.Force {
			// What was begun is given up; the import starts over with a new operation.
			if err := db.FinishOperation(ctx, claimed.ID, r.o.Owner, store.OperationFailed, "started over with --force"); err != nil {
				return nil, err
			}
			r.op, r.o.Force = nil, false
			continue
		}
		if err := json.Unmarshal(claimed.Cursor, &r.cur); err != nil {
			return nil, fmt.Errorf("legacy import: position of operation %d: %w", claimed.ID, err)
		}
		if r.cur.Phase == "" {
			r.cur.Phase, r.cur.Pass = PhaseRows, passRescorings
		}
		r.processed = claimed.Processed
		if claimed.Total != nil {
			r.total = *claimed.Total
		}
		slog.InfoContext(ctx, "legacy import", "operation", claimed.ID, "source", r.o.Source.Name(),
			"phase", r.cur.Phase, "processed", r.processed, "total", r.total)
		return nil, nil
	}
}

// release gives the import back, so that the next run need not wait for the lease to
// run out. It is the best that can be done on the way out: when it fails, the lease
// runs out by itself.
func (r *run) release(ctx context.Context) {
	if r.op == nil {
		return
	}
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
	defer cancel()
	// A lease that ended an hour ago has run out whatever the clock of the database does
	// in the next moment.
	err := r.o.Store.AdvanceOperation(releaseCtx, r.op.ID, r.o.Owner, store.OperationProgress{Processed: r.processed}, -time.Hour)
	if err != nil && !errors.Is(err, store.ErrLeaseLost) {
		slog.WarnContext(ctx, "the legacy import could not be given back; it can be continued when its lease has run out",
			"operation", r.op.ID, "error", err)
	}
}

// phases runs the phases that are left.
func (r *run) phases(ctx context.Context, size extent) error {
	if err := r.ensurePartitions(ctx, size); err != nil {
		return err
	}
	for {
		var phase func(context.Context) error
		switch r.cur.Phase {
		case PhaseRows:
			phase = r.rows
		case PhaseReassess:
			phase = r.reassess
		case PhaseLegacyEffective:
			phase = r.legacyEffective
		case phaseDone:
			return nil
		default:
			return fmt.Errorf("the position of the import names the unknown phase %q", r.cur.Phase)
		}
		name, before, started := r.cur.Phase, r.processed, time.Now()
		err := phase(ctx)
		timing := PhaseTiming{Phase: name, Items: r.processed - before, Duration: time.Since(started)}
		r.timings = append(r.timings, timing)
		if err != nil {
			return err
		}
		slog.InfoContext(ctx, "legacy import: phase finished", "operation", r.op.ID, "phase", name,
			"items", timing.Items, "seconds", timing.Duration.Seconds(), "per_second", timing.Rate())
	}
}

// ensurePartitions creates the monthly partitions of the scan and event history for the
// time the import writes rows of, so that none of them lands in a default partition:
// from the month of the oldest legacy row to the present one. Scan information is
// recorded with the time the scanner looked, which is never before its row was
// created; events are written at the present time.
//
// A partition cannot be created while rows of its month sit in the default partition.
// The import then does not start: it would put more rows there.
func (r *run) ensurePartitions(ctx context.Context, size extent) error {
	now := time.Now().UTC()
	for table, first := range map[string]time.Time{store.TableScans: size.firstScan, store.TableEvents: size.first} {
		if first.IsZero() || first.After(now) {
			first = now
		}
		if err := r.o.Store.EnsurePartitionsRange(ctx, table, first, now); err != nil {
			return fmt.Errorf("the months the import writes rows of need partitions of their own: %w", err)
		}
	}
	return nil
}

// commit runs one batch as one transaction: write does what the batch has to do, and
// the position after it is stored with it. Either both are committed or neither, so an
// import that continues from the stored position repeats nothing and leaves nothing out.
//
// write gets the position before the batch and makes the one after it of it: where to
// continue, and the counts with what the batch added. It returns how far the batch
// moved the progress of the operation (processed) and how much it added to its total
// (found). It may run more than once (store.Store.InTx), each time on a fresh copy of
// the position: nothing it counted in a run that was rolled back is kept.
func (r *run) commit(ctx context.Context, write func(tx *store.Tx, next *cursor) (processed, found int64, err error)) error {
	var (
		committed        cursor
		processed, found int64
	)
	phase, pass := r.cur.Phase, r.cur.Pass
	err := r.o.Store.InTx(ctx, func(tx *store.Tx) error {
		committed = r.cur
		committed.Counts = r.cur.Counts.clone()
		var err error
		if processed, found, err = write(tx, &committed); err != nil {
			return err
		}
		position, err := json.Marshal(committed, ocmruntime.JSONOptions)
		if err != nil {
			return err
		}
		total := r.total + found
		return tx.AdvanceOperation(ctx, r.op.ID, r.o.Owner,
			store.OperationProgress{Cursor: position, Processed: r.processed + processed, Total: &total}, r.o.Lease)
	})
	if err != nil {
		return err
	}
	r.cur, r.processed, r.total = committed, r.processed+processed, r.total+found
	r.progress(phase, pass)
	return nil
}

func (r *run) progress(phase, pass string) {
	if r.o.Progress == nil {
		return
	}
	p := Progress{Phase: phase, Pass: pass, Processed: r.processed, Total: r.total}
	if r.op != nil {
		p.Operation = r.op.ID
	}
	r.o.Progress(p)
}

// reassess is the phase that assesses every finding in every usage, batch by batch, with
// the cause "upload": the imported findings were stored unassessed. Each batch is
// counted when it was assessed, which is when the number of pairs is known: it moves the
// progress and the total of the operation alike.
func (r *run) reassess(ctx context.Context) error {
	for r.cur.Phase == PhaseReassess {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := r.commit(ctx, func(tx *store.Tx, next *cursor) (int64, int64, error) {
			after := store.Pair{ResourceID: next.ResourceID, FindingID: next.FindingID}
			last, result, err := tx.ReassessAll(ctx, after, r.o.BatchSize, store.AssessUpload, store.ActorSystem)
			if err != nil {
				return 0, 0, err
			}
			next.ResourceID, next.FindingID = last.ResourceID, last.FindingID
			if result.Pairs < int64(r.o.BatchSize) {
				*next = cursor{Phase: PhaseLegacyEffective, Counts: next.Counts}
			}
			next.Counts.Assessed += result.Pairs
			next.Counts.AssessmentsChanged += result.Changed
			next.Counts.Unassessed += result.Kept
			return result.Pairs, result.Pairs, nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}
