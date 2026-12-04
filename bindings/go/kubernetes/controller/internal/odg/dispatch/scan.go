package dispatch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"time"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/ocmaccess"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scanners"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/clitool"
	"ocm.software/open-component-model/bindings/go/scan/service"
)

// scan works on a content or match task: it has the scanner of the task scan the
// artifact and commits the report, or parks the task when the scanner works on its own
// time. Any other end is the returned error, which settle turns into what becomes of
// the task.
func (d *Dispatcher) scan(r *run) error {
	task := r.task
	if task.ArtifactID == nil {
		return fmt.Errorf("task %d of kind %s has no artifact", task.ID, task.Kind)
	}
	scanner, ok := d.scanners.Get(task.Scanner)
	if !ok {
		return fmt.Errorf("scanner %q is not configured", task.Scanner)
	}
	status, _ := d.scanners.Status(task.Scanner)
	if !status.Known() {
		// What the scanner reports and accepts is not known before it has answered once.
		return fmt.Errorf("%w: scanner %q has not answered yet: %s", scan.ErrNotReady, task.Scanner, status.LastError)
	}
	r.capabilities = status.Capabilities

	if task.ExternalID != "" {
		return d.poll(r, scanner)
	}

	request, err := d.request(r, scanner)
	if err != nil {
		return err
	}
	d.decided(r)
	ctx, cancel := context.WithTimeout(r.ctx, scanner.Timeout)
	defer cancel()
	report, accepted, err := scanner.Client.Scan(ctx, request)
	switch {
	case err != nil && r.ctx.Err() == nil && errors.Is(ctx.Err(), context.DeadlineExceeded):
		return fmt.Errorf("the scan did not finish within the %s the scanner is given: %w", scanner.Timeout, err)
	case err != nil:
		return err
	case accepted != nil:
		return d.park(r, accepted)
	}
	// The client checked the report against the target; what the scanner declares to
	// report is known here.
	if err := service.ValidateReport(report, &request.Target, r.capabilities.FindingTypes); err != nil {
		return fmt.Errorf("the scanner answered with an invalid report: %w", err)
	}
	return d.commit(r, report)
}

// poll asks the scanner for the report of a scan it accepted earlier. How the content
// of that scan got to the scanner was decided when the scan was requested, and the task
// kept it while it waited: the details of the scan say it as they would have said it
// then, whichever process reads the report. So was what the task was when the scan was
// requested (see kept): a match task that content was asked for while it waited is a
// content task by now, and the report it waited for is still that of a match.
func (d *Dispatcher) poll(r *run, scanner scanners.Scanner) error {
	task := r.task
	r.fetch = fetchKept(task.Details)
	r.ran = ranKept(task.Details, task.Kind)
	ctx, cancel := context.WithTimeout(r.ctx, scanner.Timeout)
	defer cancel()
	report, accepted, err := scanner.Client.Poll(ctx, task.ExternalID)
	var answer *service.Error
	switch {
	case errors.As(err, &answer) && answer.Status == http.StatusNotFound:
		// The scanner forgot the scan: the task starts over.
		return fmt.Errorf("the scanner does not know scan %q any more: %w", task.ExternalID, err)
	case err != nil:
		return err
	case accepted != nil:
		return d.park(r, accepted)
	}
	// The request the report answers is not known any more: the report is checked
	// against the contract and against what the scanner declares.
	if err := service.ValidateReport(report, nil, r.capabilities.FindingTypes); err != nil {
		return fmt.Errorf("the scanner answered with an invalid report: %w", err)
	}
	r.target = report.Target
	return d.commit(r, report)
}

// request builds the scan request of a task: a usage of the artifact as context for the
// scanner, and the target.
//
// A scanner that reads SBOMs only is given the SBOMs that are stored for the artifact,
// those attached to it or those of the scanner its configuration names; it needs neither
// the content nor a registry. A match task of any other scanner is given the SBOMs the
// scanner stored with its content scan, unless they are an inventory of nothing that
// the scanner, as it is now, has not confirmed (see matched). A content task has a
// usage resolved and prepared (scan.Prepare), which downloads the content unless the
// mode and the attached SBOMs make that unnecessary.
func (d *Dispatcher) request(r *run, scanner scanners.Scanner) (scan.Request, error) {
	task := r.task
	usage, err := d.store.UsageFor(r.ctx, *task.ArtifactID)
	if errors.Is(err, store.ErrNotFound) {
		return scan.Request{}, fmt.Errorf("%w: only uploads and imports use artifact %s", errNoUsage, task.Digest)
	}
	if err != nil {
		return scan.Request{}, err
	}

	var target scan.Target
	var stored []store.StoredSBOM
	switch {
	case d.scanners.SBOMOnly(task.Scanner):
		if stored, err = d.storedSBOMs(r, scanner.SBOMFrom, store.SourceOCM, scanner.SBOMFrom); err == nil {
			target, err = sbomTarget(r, stored)
		}
	case task.Kind == store.TaskMatch:
		if stored, err = d.matched(r); err == nil {
			target, err = sbomTarget(r, stored)
		}
	default:
		usage, target, err = d.content(r, usage)
	}
	if err != nil {
		return scan.Request{}, err
	}
	r.target = target.Kind
	return scan.Request{Resource: usage.Resource, Target: target}, nil
}

// matched returns the SBOMs a match task has matched again: those the scanner stored
// with its scan of the content, or, when it stored none, those that came with the
// artifact.
//
// Without any the error is errNeedsContent: there is nothing to match, and the content
// is scanned. It is errHollow when the scanner's own SBOMs are an inventory of nothing
// (every one of them is known to hold no component) and the scanner, in the version it
// declares now, has not been asked about the content of the artifact
// (store.ArtifactScan.ContentVersion): a scan that succeeded and looked at nothing
// leaves such an inventory, and matching it again finds nothing for ever. The content
// is then scanned once more. When that scan comes to the same inventory, or is skipped,
// the version is recorded with it and the inventory stands: an artifact that truly
// holds no component (a data file, a chart) is downloaded once per version of the
// scanner, not with every wave. An inventory of unknown size is never taken for empty.
//
// The size of an inventory is read with it, from beside the document: nothing is
// parsed for the check, and the scan state is only read for an inventory that is empty.
func (d *Dispatcher) matched(r *run) ([]store.StoredSBOM, error) {
	task := r.task
	stored, err := d.storedSBOMs(r, "", task.Scanner, store.SourceOCM)
	if errors.Is(err, errNoSBOM) {
		return nil, errNeedsContent
	}
	if err != nil || !hollow(stored, task.Scanner) {
		return stored, err
	}
	states, err := d.store.ArtifactScans(r.ctx, []int64{*task.ArtifactID})
	if err != nil {
		return nil, err
	}
	for i := range states {
		if asked := states[i].ContentVersion; states[i].Scanner == task.Scanner && asked != nil && *asked == r.capabilities.Version {
			return stored, nil
		}
	}
	return nil, fmt.Errorf("%w: artifact %s, scanner %q in version %q", errHollow, task.Digest, task.Scanner, r.capabilities.Version)
}

// hollow reports whether stored SBOMs are an inventory of nothing that a scanner took
// itself: there are some, each is of the scanner (and not one that came with the
// artifact), and each is known to hold no component.
func hollow(stored []store.StoredSBOM, scanner string) bool {
	for i := range stored {
		if stored[i].Source != scanner || stored[i].Components == nil || *stored[i].Components != 0 {
			return false
		}
	}
	return len(stored) > 0
}

// sbomTarget returns the sbom target made of stored SBOMs, and notes how many
// components they hold together when that is known of each of them: the details of the
// scan say it (see commit).
func sbomTarget(r *run, stored []store.StoredSBOM) (scan.Target, error) {
	target := scan.Target{Kind: scan.TargetKindSBOM, Parts: make([]scan.Part, 0, len(stored))}
	components, counted := 0, true
	for i := range stored {
		part, err := scan.NewSBOMPart(stored[i].Platform, stored[i].SBOM)
		if err != nil {
			return scan.Target{}, fmt.Errorf("stored sbom of artifact %s from %q: %w", r.task.Digest, stored[i].Source, err)
		}
		target.Parts = append(target.Parts, part)
		if stored[i].Components == nil {
			counted = false
			continue
		}
		components += *stored[i].Components
	}
	if counted {
		r.inventory = &components
	}
	return target, nil
}

// storedSBOMs returns the SBOMs that are stored for the artifact of the task, from the
// first of the sources that has any.
//
// Without any the error is errSourcePending when waitFor names a scanner that still has
// the artifact in its queue (its content scan will store them), and errNoSBOM otherwise.
func (d *Dispatcher) storedSBOMs(r *run, waitFor string, sources ...string) ([]store.StoredSBOM, error) {
	named := make([]string, 0, len(sources))
	for _, source := range sources {
		if source != "" {
			named = append(named, source)
		}
	}
	stored, err := d.store.SBOMParts(r.ctx, *r.task.ArtifactID, named...)
	if err != nil {
		return nil, err
	}
	if len(stored) == 0 && waitFor != "" {
		// The scanner that takes the inventory still has the artifact in its queue:
		// its scan will store the SBOMs, or end without any.
		open, err := d.scanning(r.ctx, waitFor, r.task.Digest)
		if err != nil {
			return nil, err
		}
		if open {
			return nil, fmt.Errorf("%w: %q", errSourcePending, waitFor)
		}
		// The two questions were asked one after the other, and the commit of that
		// scanner answers both differently at once: it stores the SBOMs and ends the
		// task. "No SBOM" from before the commit and "no task" from after it do not add
		// up to "none is coming". Asked again now that the task is known to be gone,
		// the SBOMs of a scan that has just been committed are there.
		if stored, err = d.store.SBOMParts(r.ctx, *r.task.ArtifactID, named...); err != nil {
			return nil, err
		}
	}
	if len(stored) == 0 {
		return nil, fmt.Errorf("%w for artifact %s", errNoSBOM, r.task.Digest)
	}
	return stored, nil
}

// scanning reports whether a scanner has the artifact with a digest in its queue to
// scan it: a content or match task that is pending, running or waiting for the scanner.
// The task of the scanner's write-back lane for the artifact is no scan: it stores no
// SBOM, and nobody waits for it.
func (d *Dispatcher) scanning(ctx context.Context, scanner, digest string) (bool, error) {
	// A scanner has at most two tasks for an artifact: one that scans it and one that
	// writes back.
	open, _, err := d.store.ListTasks(ctx, store.TaskFilter{
		Visible: store.AllTenants(), Scanner: scanner, Digest: digest,
		States: []store.TaskState{store.TaskPending, store.TaskRunning, store.TaskWaiting},
	}, store.Page{Size: 2})
	return slices.ContainsFunc(open, func(task store.Task) bool { return task.Kind != store.TaskWriteback }), err
}

// supplied is called when the task of a run has ended, whichever way: its report is
// committed, the scan was skipped, or it failed for good. When it was a scan of content,
// the tasks of the scanners that read the SBOMs of its scanner need not wait for it any
// longer: those for the same artifact that were put off (errSourcePending) are made due
// at once. They find the SBOMs the scan stored, or that there are none to come.
//
// A task that could not be woken, or that this call missed because the process ended
// before it, asks again by itself when the time it was put off for has passed.
//
// That is for the scanners that have not read an inventory of the artifact yet. Those
// that have are asked again by the commit itself when the scan replaced the inventory
// they read (see rereads).
func (d *Dispatcher) supplied(ctx context.Context, r *run) {
	task := r.task
	readers := d.readers[task.Scanner]
	if r.ran != store.TaskContent || task.ArtifactID == nil || len(readers) == 0 {
		return
	}
	woken, err := d.store.WakeTasks(ctx, *task.ArtifactID, readers)
	if err != nil {
		slog.WarnContext(ctx, "the tasks that wait for the sboms of a scan could not be woken; they ask again by themselves",
			"task", task.ID, "scanner", task.Scanner, "digest", task.Digest, "error", err.Error())
		return
	}
	if woken > 0 {
		slog.DebugContext(ctx, "the tasks that waited for the sboms of a scan are due", "task", task.ID, "scanner", task.Scanner,
			"digest", task.Digest, "tasks", woken)
	}
}

// rereads returns the tasks the commit of a content scan asks for when it stores
// another inventory than the one that was there (store.CommitScanParams.Readers): a
// match task for every scanner that reads the SBOMs of the scanner of the run, with the
// priority, the cause and the trace of the task that brought the inventory. The store
// asks only for those whose scanner has to do with the artifact, in the transaction of
// the commit: a scanner that read the inventory of a scan which looked at nothing, or
// the one from before the content was scanned again, reads the new one, whatever
// becomes of this process after the commit. A scan that stores the inventory that is
// there asks for nothing.
func (d *Dispatcher) rereads(r *run) []store.NewTask {
	task := r.task
	readers := d.readers[task.Scanner]
	if r.ran != store.TaskContent || len(readers) == 0 {
		return nil
	}
	tasks := make([]store.NewTask, 0, len(readers))
	for _, reader := range readers {
		tasks = append(tasks, store.NewTask{
			Kind: store.TaskMatch, Scanner: reader, ArtifactID: *task.ArtifactID, Priority: task.Priority, Cause: task.Cause,
			Traceparent: task.Traceparent, TraceLink: task.TraceLink,
		})
	}
	return tasks
}

// waited is called when a task was put off until the scanner whose SBOMs it reads has
// scanned the artifact (errSourcePending). The end of that scan makes the tasks due
// that wait for it (supplied), but only those that are back in the queue by then: a
// scan that ended between the question this run asked and the moment its task was back
// found the task still running. So the question is asked once more, now that the task
// is back: when the other scanner has the artifact in its queue no longer, the task is
// due at once. When it still has, its end comes later and finds the task in the queue.
func (d *Dispatcher) waited(ctx context.Context, r *run) {
	task := r.task
	source := d.scanners.SBOMFrom(task.Scanner)
	if source == "" || task.ArtifactID == nil {
		return
	}
	open, err := d.scanning(ctx, source, task.Digest)
	if err == nil && !open {
		_, err = d.store.WakeTasks(ctx, *task.ArtifactID, []string{task.Scanner})
	}
	if err != nil {
		slog.WarnContext(ctx, "whether a task still has to wait for sboms could not be found out; it asks again by itself",
			"task", task.ID, "scanner", task.Scanner, "digest", task.Digest, "error", err.Error())
	}
}

// content prepares the content of the artifact of the task through one of its usages,
// and returns that usage with the target.
//
// An artifact is what several usages are, of one tenant or of several, and each names a
// place its content can be fetched from. The content is fetched only through a usage
// whose tenant may read that place (see ocmaccess.Client.For): the usage that was seen
// last when its tenant may, else the first of the others whose tenant may. That is
// asked again here although an expansion links a resource only when its tenant may read
// it: what tenants are allowed can change, and a task can be asked for by other means.
// When no usage is left the error matches ocmaccess.ErrNotAllowed, and nothing was
// fetched.
func (d *Dispatcher) content(r *run, latest *store.Resource) (*store.Resource, scan.Target, error) {
	target, refused := d.contentOf(r, latest)
	if !errors.Is(refused, ocmaccess.ErrNotAllowed) {
		return latest, target, refused
	}
	page := store.Page{Size: store.MaxPageSize}
	for {
		usages, next, err := d.store.ListResources(r.ctx, store.ResourceFilter{Visible: store.AllTenants(), Digest: r.task.Digest}, page)
		if err != nil {
			return nil, scan.Target{}, err
		}
		for i := range usages {
			usage := &usages[i].Resource
			if usage.ID == latest.ID || len(usage.Repository) == 0 {
				continue
			}
			target, err := d.contentOf(r, usage)
			if !errors.Is(err, ocmaccess.ErrNotAllowed) {
				return usage, target, err
			}
		}
		if next == "" {
			return nil, scan.Target{}, refused
		}
		page.Token = next
	}
}

// contentOf prepares the content of the artifact as one usage names it, read as the
// tenant of that usage may read: the resource is looked up in the descriptor of its
// component version, the registry host of the usage is asked for a token, and
// scan.Prepare decides what the scanner is given. What is downloaded is spooled to the
// temporary directory of the process, and removed when the work on the task ends.
//
// For a scanner the configuration has fetch content itself, nothing is downloaded when
// the scanner can be told where the content is instead (see referring).
func (d *Dispatcher) contentOf(r *run, usage *store.Resource) (scan.Target, error) {
	r.fetch = nil
	ocm := d.ocm.For(d.access, usage.Tenant)
	if err := ocm.CheckRepository(usage.Repository); err != nil {
		return scan.Target{}, err
	}
	if err := d.takeToken(r, usage.Repository); err != nil {
		return scan.Target{}, err
	}
	desc, err := ocm.Descriptor(r.ctx, usage.Repository, usage.ComponentName, usage.ComponentVersion)
	if err != nil {
		return scan.Target{}, err
	}
	res, err := findResource(desc, usage.Resource)
	if err != nil {
		return scan.Target{}, err
	}
	if err := ocm.CheckResource(r.ctx, usage.Repository, desc, res); err != nil {
		return scan.Target{}, err
	}
	// The descriptor is read again: when it names another digest than the one the task
	// is about, what would be scanned is not the artifact of the task.
	if declared := scan.DigestString(res.Digest); declared != "" && declared != r.task.Digest {
		return scan.Target{}, fmt.Errorf("resource %q of %s:%s is declared with digest %s, the task is about %s: the next expansion of its policy links it anew",
			res.Name, usage.ComponentName, usage.ComponentVersion, declared, r.task.Digest)
	}
	source, err := ocm.Source(r.ctx, usage.Repository, desc)
	if err != nil {
		return scan.Target{}, err
	}
	spooled := &spool{source: source, root: d.tempDir}
	r.cleanup = spooled.remove
	var prepared scan.Source = spooled
	if scanner, ok := d.scanners.Get(r.task.Scanner); ok && scanner.FetchByReference {
		prepared = &referring{spool: spooled, run: r, ocm: ocm, desc: desc, repository: usage.Repository}
	}

	target, err := scan.Prepare(r.ctx, prepared, res, r.task.Mode)
	if err != nil {
		return scan.Target{}, err
	}
	if target.Kind == scan.TargetKindSBOM {
		// SBOMs that came with the artifact are kept: a later match needs no registry.
		if err := d.keepSBOMs(r, target); err != nil {
			return scan.Target{}, err
		}
	}
	return target, nil
}

// takeToken takes a download token of the registry host of a repository, once for the
// work on a task. A repository that is no registry needs none.
func (d *Dispatcher) takeToken(r *run, repository []byte) error {
	host, err := d.ocm.Host(repository)
	if err != nil {
		return err
	}
	if host == "" || r.tokens[host] {
		return nil
	}
	granted, err := d.store.TakeToken(r.ctx, "registry/"+host, d.rateLimit.RequestsPerSecond, float64(d.rateLimit.Burst))
	if err != nil {
		return err
	}
	if !granted {
		d.metrics.denied(r.ctx, host)
		return fmt.Errorf("%w: %s", errRateLimited, host)
	}
	if r.tokens == nil {
		r.tokens = make(map[string]bool)
	}
	r.tokens[host] = true
	return nil
}

// findResource returns the resource of a descriptor that a usage stands for.
func findResource(desc *descriptor.Descriptor, usage scan.Resource) (*descriptor.Resource, error) {
	wanted := scan.NormaliseExtraIdentity(usage.ExtraIdentity, false)
	for i := range desc.Component.Resources {
		res := &desc.Component.Resources[i]
		candidate := scan.FromDescriptor(desc.Component.Name, desc.Component.Version, res)
		if candidate.Name == usage.Name && candidate.Version == usage.Version && candidate.Type == usage.Type &&
			scan.NormaliseExtraIdentity(candidate.ExtraIdentity, false) == wanted {
			return res, nil
		}
	}
	return nil, fmt.Errorf("component version %s:%s has no resource %q of type %q and version %q any more",
		desc.Component.Name, desc.Component.Version, usage.Name, usage.Type, usage.Version)
}

// keepSBOMs stores the parts of an sbom target that was prepared from what is attached
// to the artifact as its SBOMs of the source "ocm", one per platform.
func (d *Dispatcher) keepSBOMs(r *run, target scan.Target) error {
	for i := range target.Parts {
		part := &target.Parts[i]
		format := sbomFormat(part.MediaType)
		if format == "" {
			// Scanned as it is, but not something a later match could be given.
			slog.DebugContext(r.ctx, "an sbom of a media type without known format is not kept", "task", r.task.ID,
				"digest", r.task.Digest, "media_type", part.MediaType)
			continue
		}
		reader, err := part.Content.ReadCloser()
		if err != nil {
			return fmt.Errorf("reading the sbom of platform %q: %w", part.Platform, err)
		}
		document, err := io.ReadAll(reader)
		if err = errors.Join(err, reader.Close()); err != nil {
			return fmt.Errorf("reading the sbom of platform %q: %w", part.Platform, err)
		}
		err = d.store.PutSBOM(r.ctx, *r.task.ArtifactID, store.SourceOCM, part.Platform, scan.SBOM{Format: format, Document: document})
		if err != nil {
			return err
		}
	}
	return nil
}

// sbomFormat returns the SBOM format a media type stands for, empty for one that is no
// SBOM format the scan library knows.
func sbomFormat(mediaType string) string {
	for _, format := range []string{scan.SBOMFormatCycloneDX, scan.SBOMFormatSPDX} {
		if mediaType != "" && (scan.SBOM{Format: format}).MediaType() == mediaType {
			return format
		}
	}
	return ""
}

// commit commits the report of the task's scan, which ends the task. The report, as
// the scanner delivered it, is kept as the evidence of the scan. What the service
// itself has to say about the scan is added to its details, and is no part of the
// evidence: for a scanner the configuration has fetch content itself, how the content
// got to it (DetailFetch, DetailFetchFallback); and for a scan of stored SBOMs, how
// many components they hold (clitool.DetailComponents, as a scanner says it for the
// inventory it takes of content), unless the scanner said it. Every scan row of a
// scanner whose inventories are counted then says what the scan had to look at, and a
// zero says that it was nothing.
//
// The evidence is put together when the store knows that it is needed, from the report
// it was made of: what is committed with other details is therefore a copy of the
// report, and the report itself stays as the scanner delivered it.
func (d *Dispatcher) commit(r *run, report *scan.Report) error {
	task := r.task
	ctx, cancel := r.settling(max(2*d.lease, minCommitTimeout))
	defer cancel()
	started := time.Now()
	evidence := store.ReportEvidence(report)
	if _, said := report.Details[clitool.DetailComponents]; r.fetch != nil || (r.inventory != nil && !said) {
		details := make(map[string]string, len(report.Details)+3)
		maps.Copy(details, report.Details)
		if r.fetch != nil {
			maps.Copy(details, r.fetch.details())
		}
		if r.inventory != nil && !said {
			details[clitool.DetailComponents] = strconv.Itoa(*r.inventory)
		}
		detailed := *report
		detailed.Details = details
		report = &detailed
	}
	result, err := d.store.CommitScan(ctx, store.CommitScanParams{
		ArtifactID:     *task.ArtifactID,
		Scanner:        task.Scanner,
		ScannerVersion: r.capabilities.Version,
		Kind:           store.ScanKind(r.ran),
		Cause:          task.Cause,
		Report:         report,
		FindingTypes:   r.capabilities.FindingTypes,
		Task:           &store.TaskLease{ID: task.ID, Owner: d.owner},
		Evidence:       evidence,
		Readers:        d.rereads(r),
	})
	if err != nil {
		return fmt.Errorf("committing the report: %w", err)
	}
	d.supplied(ctx, r)
	if len(result.ReadersAsked) > 0 {
		slog.InfoContext(ctx, "the scan stored another inventory than the one that was there; the scanners that read it are asked again",
			"task", task.ID, "scanner", task.Scanner, "digest", task.Digest, "sboms", result.SBOMsStored, "readers", result.ReadersAsked)
	}

	d.metrics.scanned(ctx, r, store.ScanSucceeded)
	d.metrics.kept(ctx, task.Scanner, result.EvidenceStored, result.EvidenceBytes)
	for _, change := range result.ExternalChanges {
		d.metrics.externalChange(ctx, task.Scanner, change)
	}
	// A resync found something the change feed of the scanner had not announced.
	if task.Cause == store.CauseResync && r.capabilities.ChangeFeed && !result.Unchanged {
		d.metrics.silentChange(ctx, task.Scanner)
	}
	if result.Skipped > 0 {
		slog.WarnContext(ctx, "the report holds findings that can never be categorised; they were left out",
			"task", task.ID, "scanner", task.Scanner, "digest", task.Digest, "findings", result.Skipped)
	}
	// An unchanged report is the steady state of every wave: it is not worth a line.
	level := slog.LevelInfo
	if result.Unchanged {
		level = slog.LevelDebug
	}
	slog.Log(ctx, level, "scan committed", "task", task.ID, "kind", r.ran, "scanner", task.Scanner, "digest", task.Digest,
		"cause", task.Cause, "unchanged", result.Unchanged, "observations", result.Observations, "opened", result.Opened,
		"changed", result.Changed, "reopened", result.Reopened, "resolved", result.Resolved,
		"assessed", result.Assessed.Changed, "commit", time.Since(started).Round(time.Millisecond).String())
	return nil
}
