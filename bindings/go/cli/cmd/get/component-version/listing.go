package componentversion

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"

	"github.com/jedib0t/go-pretty/v6/table"
	"golang.org/x/sync/errgroup"

	"ocm.software/open-component-model/bindings/go/cli/internal/render"
	"ocm.software/open-component-model/bindings/go/cli/internal/render/progress"
	ocm "ocm.software/open-component-model/bindings/go/cli/internal/repository/ocm"
	"ocm.software/open-component-model/bindings/go/repository/component/resolvers"
	"ocm.software/open-component-model/bindings/go/runtime/versioning"
)

// listEventBufferSize buffers progress events so component workers do not block
// on the tracker.
const listEventBufferSize = 16

// listConcurrency bounds the parallel per-component requests of the table and
// descriptor listings.
const listConcurrency = 4

// phase reports progress for one concurrent listing phase. A nil phase (no
// tracker) is a no-op, so the collectors work with or without a UI.
type phase struct {
	events chan progress.Event[string]
	op     progress.Operation
}

// startPhase begins a tracker operation named name over total items. When
// tracker is nil it returns a no-op phase.
func startPhase(tracker *progress.Tracker[string], name string, total int) *phase {
	if tracker == nil {
		return &phase{}
	}
	events := make(chan progress.Event[string], listEventBufferSize)
	op := tracker.StartOperation(name,
		progress.WithEvents(events, func(e progress.Event[string]) progress.Event[string] { return e }, total),
		progress.WithConcurrency[string](listConcurrency))
	return &phase{events: events, op: op}
}

func (p *phase) emit(id string, state progress.State, err error) {
	if p.events != nil {
		p.events <- progress.Event[string]{ID: id, Name: id, State: state, Err: err}
	}
}

// finish closes the event channel and finishes the operation.
func (p *phase) finish() {
	if p.events != nil {
		close(p.events)
	}
	if p.op != nil {
		p.op.Finish(nil)
	}
}

// needsDescriptors reports whether the requested output needs the component
// descriptors. The table listing reads only the catalog and the tags, so it
// never fetches a descriptor. Every other format (yaml, json, ndjson, tree,
// widetree) and --recursive render the descriptors, as on main.
//
// A pinned reference is handled separately by the caller: it always fetches the
// descriptor because that is how it checks the version exists and verifies the
// digest.
func needsDescriptors(output string, recursive bool) bool {
	if recursive {
		return true
	}
	switch output {
	case render.OutputFormatTable.String():
		return false
	default:
		return true
	}
}

// defaultOutputFormat resolves the -o value when it was not set explicitly. An
// explicit -o always wins. Without -o, a plain listing (an unpinned reference
// without recursion) uses the table, while a reference whose descriptors are
// fetched anyway uses the tree, as on main: a pinned reference
// (repo//component:version or @digest) and --recursive.
func defaultOutputFormat(output string, outputSet, pinned bool, recursive int) string {
	if outputSet {
		return output
	}
	if pinned || recursive != 0 {
		return render.OutputFormatTree.String()
	}
	return render.OutputFormatTable.String()
}

// componentVersionEntry is one row of the table listing.
type componentVersionEntry struct {
	Component string `json:"component"`
	Version   string `json:"version"`
}

// renderVersions writes the COMPONENT | VERSION table of the default listing.
func renderVersions(w io.Writer, entries []componentVersionEntry) error {
	t := table.NewWriter()
	t.SetOutputMirror(w)
	t.AppendHeader(table.Row{"Component", "Version"})
	for _, e := range entries {
		t.AppendRow(table.Row{e.Component, e.Version})
	}
	t.SetColumnConfigs([]table.ColumnConfig{{Number: 1, AutoMerge: true}})
	style := table.StyleLight
	style.Options.DrawBorder = false
	t.SetStyle(style)
	t.Render()
	return nil
}

// collectComponentVersions lists the versions of each component with bounded
// concurrency (at most listConcurrency in flight). It skips a component that
// cannot be read, logging it once, and returns an error only when every
// component fails. A component that is readable but whose versions a constraint
// excludes is a valid zero match, not a failure, so a mix of such components and
// skipped ones returns the (possibly empty) result instead of "all failed".
// Entries are sorted by component name, then version newest first using the
// registry. When tracker is non-nil, it reports one progress event per
// component.
func collectComponentVersions(ctx context.Context,
	tracker *progress.Tracker[string],
	repoProvider resolvers.ComponentVersionRepositoryResolver,
	componentNames []string,
	params Params,
	reg *versioning.Registry,
) ([]componentVersionEntry, error) {
	var (
		mu         sync.Mutex
		entries    []componentVersionEntry
		skipped    []string
		failures   []error
		underlying []error
	)

	skip := func(name string, err error) {
		mu.Lock()
		defer mu.Unlock()
		slog.ErrorContext(ctx, "skipping component that could not be read", "component", name, "error", err)
		skipped = append(skipped, name)
		failures = append(failures, fmt.Errorf("%s: %w", name, err))
		underlying = append(underlying, err)
	}

	p := startPhase(tracker, "Listing component versions", len(componentNames))

	eg, egCtx := errgroup.WithContext(ctx)
	eg.SetLimit(listConcurrency)
	for _, name := range componentNames {
		eg.Go(func() error {
			p.emit(name, progress.Running, nil)
			repo, err := repoProvider.GetComponentVersionRepositoryForComponent(egCtx, name, "")
			if err != nil {
				skip(name, err)
				p.emit(name, progress.Failed, err)
				return nil
			}
			versions, err := ocm.VersionsWithFiltering(egCtx, name, repo, ocm.VersionOptions{
				SemverConstraint: params.constraint,
				LatestOnly:       params.latestOnly,
				Registry:         reg,
				RequireVersions:  true,
			})
			if err != nil {
				skip(name, err)
				p.emit(name, progress.Failed, err)
				return nil
			}
			mu.Lock()
			for _, v := range versions {
				entries = append(entries, componentVersionEntry{Component: name, Version: v})
			}
			mu.Unlock()
			p.emit(name, progress.Completed, nil)
			return nil
		})
	}
	// The per-component goroutines never return an error (failures are skipped),
	// so a cancelled context shows only as skipped components. Check it
	// explicitly so a cancelled run fails instead of printing a partial result.
	err := eg.Wait()
	p.finish()
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Only when every component failed is nothing readable; report that as one
	// error. If at least one component was readable (even with zero matching
	// versions), return the result and log the skipped ones at WARN.
	if len(skipped) > 0 && len(skipped) == len(componentNames) {
		return nil, aggregateComponentFailures(failures, underlying)
	}
	if len(skipped) > 0 {
		slog.WarnContext(ctx, fmt.Sprintf("skipped %d of %d components that could not be read", len(skipped), len(componentNames)), "skipped", skipped)
	}

	// Order by component name, then version newest first with the configured
	// registry, so the output is deterministic and matches the descriptor order.
	if err := ocm.SortByComponentThenVersion(reg, entries, func(e componentVersionEntry) (string, string) {
		return e.Component, e.Version
	}); err != nil {
		return nil, err
	}

	return entries, nil
}

// aggregateComponentFailures turns the per-component failures into a single
// error for the "nothing could be read" case. failures holds one "<name>: <err>"
// per component and underlying holds the matching raw errors. When every
// component failed with the same underlying error, it is reported once as
// "all N components failed: <error>" instead of N identical copies; otherwise
// the per-component failures are joined. The caller must pass at least one
// failure.
func aggregateComponentFailures(failures, underlying []error) error {
	if len(underlying) > 1 {
		same := true
		first := underlying[0].Error()
		for _, e := range underlying[1:] {
			if e.Error() != first {
				same = false
				break
			}
		}
		if same {
			return fmt.Errorf("all %d components failed: %w", len(underlying), underlying[0])
		}
	}
	return fmt.Errorf("no components in the repository could be read: %w", errors.Join(failures...))
}
