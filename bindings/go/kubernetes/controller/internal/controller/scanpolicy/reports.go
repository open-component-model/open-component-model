package scanpolicy

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	openreportsv1alpha1 "github.com/openreports/reports-api/apis/openreports.io/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/status"
)

const (
	// reportsPageSize is the number of resource reports, findings and report objects
	// asked for at once: the most the service gives.
	reportsPageSize = 500
	// The findings of the resources of a policy are read for some resources at a time,
	// so that what is held in memory does not grow with the policy: for at most
	// batchResources resources, and fewer when they have about batchFindings open
	// findings between them.
	batchResources = 100
	batchFindings  = 2000
	// apiRecheckInterval is how long the answer "the cluster does not serve the
	// OpenReports API" is taken for granted by a reconciliation. The poller asks at
	// every poll.
	apiRecheckInterval = time.Minute
	// orphanSweepInterval is how often the reports of ScanPolicy objects that are gone
	// are looked for without a reason to (see sweepOrphans): a store that comes back
	// with reports of objects that were deleted meanwhile gives no sign of it.
	orphanSweepInterval = time.Hour
)

// errNotServed is the error of a publication in a cluster that does not serve the
// OpenReports API.
var errNotServed = errors.New("the cluster does not serve " + openreportsv1alpha1.SchemeGroupVersion.String() +
	": install the OpenReports custom resource definitions or an aggregated server for them (reports-server)")

// Reports publishes what the Open Delivery Gear service found as OpenReports objects
// (openreports.io/v1alpha1): the findings of the resources of a ScanPolicy as Report
// objects in its namespace, and the health of the scanners as one ClusterReport. What
// is written is described with the mapping (see reportSource).
//
// The cluster stores the objects wherever it stores that API group: in etcd with the
// custom resource definitions, or in the database of an aggregated server. Reports
// reads them from the cluster itself and keeps no copy: no informer, no cache.
//
// # Writing little
//
// A publication reads the open findings of the resources of the policy that changed
// since the publication before it, which today are all of them whenever the summary of
// the policy has a new revision: the service has no sign of a change of one resource
// yet (see resourceChanged). In the cluster it writes only what changed: every report
// carries the digest of its content as an annotation, the reports of a resource whose
// digests add up to what the service says now are not even read, and of a resource
// that changed only the chunks that changed are written (see assign).
//
// # A cluster without the API, and one that does not answer for it
//
// Whether the cluster serves the API is found out through discovery, remembered, and
// asked again at every poll of the Poller while the answer is no. When the API appears,
// every ScanPolicy is reconciled; when a write shows that it is gone, the question is
// open again.
//
// A cluster that serves the API and does not answer for it (the server behind its
// APIService is away) is another matter: the publication fails, says so on the
// ScanPolicy and is repeated, and a ScanPolicy that is being deleted is kept until its
// reports can be deleted (see remove). A poll notices that as well, and has every
// ScanPolicy reconciled when the cluster answers again.
//
// # A cluster that changes where it keeps the reports
//
// The reports a cluster serves need not stay the ones the controller wrote. An
// aggregated server that stops hands the API back to the custom resource definitions,
// if the cluster has them, and takes it over again when it is back (reports-server
// does both); a store can be emptied or restored. The ScanPolicy objects then say that
// their reports are published, about reports that are not there or not those.
//
// The ClusterReport about the scanners is how that is noticed: it is read with every
// poll, and when it is gone, or another object than the one that was read or written
// last, the reports are in another store. Every ScanPolicy is then reconciled and its
// reports are compared with what they are to say, whatever the object says about
// them. That is also when the reports of ScanPolicy objects that no longer exist are
// deleted (see sweepOrphans): a ScanPolicy that was deleted while the cluster did not
// serve the API, or served another store, left its reports behind.
type Reports struct {
	api       odgv2.ClientWithResponsesInterface
	reader    client.Reader
	writer    client.Writer
	objects   client.Reader
	discovery discovery.ServerResourcesInterface
	limit     int
	// timeout bounds one request to the service or to the cluster.
	timeout time.Duration
	now     func() time.Time

	mu sync.Mutex
	// served says whether the cluster serves the API, as of checkedAt; known is false
	// before the first answer.
	served, known bool
	checkedAt     time.Time
	// away says that the cluster did not answer the last poll's request for the API.
	away bool
	// owed says that every ScanPolicy is still to be reconciled: the API appeared, the
	// cluster answers for it again, or the reports are in another store.
	owed bool
	// doubt says that the reconciliations that are owed are not to trust what the
	// objects say about their reports: the API appeared, or the store changed.
	doubt bool
	// doubted are the ScanPolicy objects whose reports are still to be compared with
	// what they are to say, although the object may say that they are published.
	doubted map[client.ObjectKey]struct{}
	// orphans says that the reports of ScanPolicy objects that are gone are still to
	// be looked for: from the start, and again whenever doubt is raised. sweptAt is
	// when they were looked for last.
	orphans bool
	sweptAt time.Time
	// canary is the UID of the ClusterReport about the scanners as it was read or
	// written last, "" while there is none.
	canary types.UID
}

// ReportsOptions is what a Reports needs.
type ReportsOptions struct {
	// API is the client of the service.
	API odgv2.ClientWithResponsesInterface
	// Reader reads report objects. It must read the cluster itself: a cache would hold
	// every report of the cluster, and would not start without the API.
	Reader client.Reader
	// Writer writes report objects.
	Writer client.Writer
	// Objects lists the ScanPolicy objects that are reconciled when the API appears;
	// the cache of the manager.
	Objects client.Reader
	// Discovery answers whether the cluster serves the API.
	Discovery discovery.ServerResourcesInterface
	// MaxResultsPerReport is the largest number of results of one Report.
	MaxResultsPerReport int
}

// NewReports returns a Reports. It is given to the Reconciler, which publishes the
// reports of a ScanPolicy when its summary changed, and to the Poller (WithReports),
// which looks for the API and keeps the ClusterReport of the scanners.
func NewReports(o ReportsOptions) (*Reports, error) {
	switch {
	case o.API == nil:
		return nil, errors.New("the client of the Open Delivery Gear service is required")
	case o.Reader == nil || o.Writer == nil || o.Objects == nil:
		return nil, errors.New("a reader and a writer of report objects and a reader of ScanPolicy objects are required")
	case o.Discovery == nil:
		return nil, errors.New("the discovery client is required")
	case o.MaxResultsPerReport < 1:
		return nil, fmt.Errorf("invalid number of results per report %d: must be at least 1", o.MaxResultsPerReport)
	}
	return &Reports{
		api:       o.API,
		reader:    o.Reader,
		writer:    o.Writer,
		objects:   o.Objects,
		discovery: o.Discovery,
		limit:     o.MaxResultsPerReport,
		timeout:   requestTimeout,
		now:       time.Now,
		doubted:   map[client.ObjectKey]struct{}{},
		orphans:   true,
	}, nil
}

// published is what a publication left in the cluster, and what it did for it: the
// reports it wrote and deleted, and those it only marked with a new revision.
type published struct {
	resources, reports, results int
	written, deleted, marked    int
}

func (p *published) add(other published) {
	p.resources += other.resources
	p.reports += other.reports
	p.results += other.results
	p.written += other.written
	p.deleted += other.deleted
	p.marked += other.marked
}

// chunkMeta is a report of the cluster as a publication first sees it: without results.
type chunkMeta = metav1.PartialObjectMetadata

// publish makes the reports of a ScanPolicy in the cluster say what the service says
// about the scan policy with the given id, whose summary has the given revision.
//
// The findings are read for the resources that changed since their reports were
// published (see resourceChanged). The reports of the others are neither read nor
// written: they are counted by what their annotations say. That needs reports that can
// be trusted to be those of a complete publication for the ScanPolicy as it is now:
// without trusted, every resource is read and its reports are compared with what they
// are to say. The error matches errNotServed in a cluster that does not serve the API.
func (r *Reports) publish(ctx context.Context, policy *v1alpha1.ScanPolicy, id string, revision int64, trusted bool) (published, error) {
	var done published
	if served, err := r.isServed(ctx); err != nil {
		return done, err
	} else if !served {
		return done, errNotServed
	}

	existing, strays, err := r.existing(ctx, policy)
	if err != nil {
		if notServed(err) {
			r.lost(ctx)
			return done, errNotServed
		}
		return done, fmt.Errorf("failed to list the reports of the scan policy: %w", err)
	}

	token := ""
	for {
		page, err := r.resourceReports(ctx, id, token)
		if err != nil {
			return done, err
		}
		changed := make([]*odgv2.ResourceReport, 0, len(page.Reports))
		for i := range page.Reports {
			report := &page.Reports[i]
			chunks := existing[report.ResourceID]
			// Reports that do not say how many results they hold are none the
			// controller wrote like this: they are read, and written anew.
			if results, counted := resultsOf(chunks); trusted && counted && !resourceChanged(report, chunks, revision) {
				done.add(published{resources: 1, reports: len(chunks), results: results})
				delete(existing, report.ResourceID)
				continue
			}
			changed = append(changed, report)
		}
		for batch := range batches(changed) {
			findings, err := r.findings(ctx, batch)
			if err != nil {
				return done, err
			}
			for _, report := range batch {
				results := slices.Concat(findings[report.ResourceID], scanStateResults(report))
				one, err := r.publishResource(ctx, policy, report, resourceRevision(report, revision), results, existing[report.ResourceID])
				if err != nil {
					return done, fmt.Errorf("resource %d: %w", report.ResourceID, err)
				}
				delete(existing, report.ResourceID)
				done.add(one)
			}
		}
		if token = page.NextPageToken; token == "" {
			break
		}
	}

	// What is left belongs to resources the policy no longer selects.
	for _, chunks := range existing {
		for _, chunk := range chunks {
			strays = append(strays, chunk)
		}
	}
	for _, stray := range strays {
		if err := r.delete(ctx, stray.GetNamespace(), stray.GetName()); err != nil {
			return done, err
		}
		done.deleted++
	}
	return done, nil
}

// resourceRevision is what tells that a resource changed since its reports were
// published. A publication writes it on chunk 0 of the resource (annotationRevision)
// and compares it there the next time: it is opaque, and only ever compared for being
// the same.
//
// Today it is the summary revision of the scan policy, which moves when the summary of
// any resource of the policy does, so that all of them count as changed together.
// odgv2.ResourceReport.Revision is to replace it, with this function returning
// report.Revision and nothing else changing: a string that changes with the findings of
// the resource, their assessments (also a rescoring that changes no count), due dates
// and justifications, its scan state and the final state of its tasks, and with nothing
// else. A publication then reads the findings of the resources that changed, and of no
// others.
func resourceRevision(_ *odgv2.ResourceReport, summaryRevision int64) string {
	return strconv.FormatInt(summaryRevision, 10)
}

// resourceChanged decides whether the findings of a resource have to be read: whether
// the service may say something else about the resource than what its reports in the
// cluster, chunks, were written from. That is so when they are not marked with the
// revision the resource has now (see resourceRevision), or when there are none.
func resourceChanged(report *odgv2.ResourceReport, chunks map[int]*chunkMeta, summaryRevision int64) bool {
	first, published := chunks[0]
	return !published || first.GetAnnotations()[annotationRevision] != resourceRevision(report, summaryRevision)
}

// resultsOf adds up the results the reports of a resource hold, as their annotations
// say (see annotationResults). counted is false when one of them does not say.
func resultsOf(chunks map[int]*chunkMeta) (results int, counted bool) {
	for _, chunk := range chunks {
		held, ok := resultCount(chunk)
		if !ok {
			return 0, false
		}
		results += held
	}
	return results, true
}

// resultCount reads the number of results a report says it holds.
func resultCount(chunk *chunkMeta) (int, bool) {
	held, err := strconv.Atoi(chunk.GetAnnotations()[annotationResults])
	return held, err == nil && held >= 0
}

// batches cuts the resource reports whose findings are to be read into the groups they
// are read in.
func batches(reports []*odgv2.ResourceReport) func(yield func([]*odgv2.ResourceReport) bool) {
	return func(yield func([]*odgv2.ResourceReport) bool) {
		start, open := 0, 0
		for i := range reports {
			open += reports[i].Open
			if i-start+1 < batchResources && open < batchFindings {
				continue
			}
			if !yield(reports[start : i+1]) {
				return
			}
			start, open = i+1, 0
		}
		if start < len(reports) {
			yield(reports[start:])
		}
	}
}

// existing lists the reports of the policy that are in the cluster, by resource id and
// chunk, without their results. strays are reports that carry the label of the policy
// and not the labels of a chunk: nothing the controller wrote, and deleted.
func (r *Reports) existing(ctx context.Context, policy *v1alpha1.ScanPolicy) (byResource map[int64]map[int]*chunkMeta, strays []*chunkMeta, err error) {
	byResource = map[int64]map[int]*chunkMeta{}
	token := ""
	for {
		list := &metav1.PartialObjectMetadataList{}
		list.SetGroupVersionKind(openreportsv1alpha1.SchemeGroupVersion.WithKind("ReportList"))
		if err := r.bounded(ctx, func(ctx context.Context) error {
			return r.reader.List(ctx, list,
				client.InNamespace(policy.GetNamespace()),
				client.MatchingLabels{labelPolicy: policy.GetName()},
				client.Limit(reportsPageSize),
				client.Continue(token))
		}); err != nil {
			return nil, nil, err
		}
		for i := range list.Items {
			item := &list.Items[i]
			resourceID, errID := strconv.ParseInt(item.GetLabels()[labelResourceID], 10, 64)
			chunk, errChunk := strconv.Atoi(item.GetLabels()[labelChunk])
			if errID != nil || errChunk != nil || item.GetName() != reportName(policy.GetName(), resourceID, chunk) {
				strays = append(strays, item)
				continue
			}
			if byResource[resourceID] == nil {
				byResource[resourceID] = map[int]*chunkMeta{}
			}
			byResource[resourceID][chunk] = item
		}
		if token = list.GetContinue(); token == "" {
			return byResource, strays, nil
		}
	}
}

// publishResource makes the reports of one resource say what results says.
func (r *Reports) publishResource(
	ctx context.Context,
	policy *v1alpha1.ScanPolicy,
	report *odgv2.ResourceReport,
	revision string,
	results []openreportsv1alpha1.ReportResult,
	existing map[int]*chunkMeta,
) (published, error) {
	done := published{resources: 1, results: len(results)}
	pass := passed(report, results)
	// frame is the chunk with the given number, said to hold that many results, without
	// them.
	frame := func(chunk, results int) *openreportsv1alpha1.Report {
		frame := reportFrame(policy, report, chunk, results, r.limit)
		if chunk == 0 {
			frame.Summary.Pass = pass
		}
		return frame
	}

	sortResults(results)
	byID := make(map[string]*openreportsv1alpha1.ReportResult, len(results))
	wanted := make([]string, 0, len(results))
	var sum digest
	for i := range results {
		id := results[i].Properties[propertyID]
		byID[id] = &results[i]
		wanted = append(wanted, id)
		sum.add(resultDigest(&results[i]))
	}

	// The reports that are there say exactly this when their digests add up to the
	// digest of the results and of the frames of the chunks that are there, each
	// holding as many results as it says.
	if _, ok := existing[0]; ok {
		var written digest
		same := true
		for chunk, meta := range existing {
			was, ok := parseDigest(meta.GetAnnotations()[annotationDigest])
			held, counted := resultCount(meta)
			if !ok || !counted {
				same = false
				break
			}
			written.add(was)
			sum.add(frameDigest(frame(chunk, held)))
		}
		if same && written == sum {
			done.reports = len(existing)
			marked, err := r.remember(ctx, existing[0], revision)
			if marked {
				done.marked++
			}
			return done, err
		}
	}

	// Something differs: the reports are read, for what is in which chunk.
	current := make(map[int]*openreportsv1alpha1.Report, len(existing))
	previous := make(map[int][]string, len(existing))
	for chunk, meta := range existing {
		stored := &openreportsv1alpha1.Report{}
		err := r.bounded(ctx, func(ctx context.Context) error {
			return r.reader.Get(ctx, client.ObjectKeyFromObject(meta), stored)
		})
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return done, fmt.Errorf("failed to read report %s: %w", meta.GetName(), err)
		}
		current[chunk] = stored
		for i := range stored.Results {
			if id := stored.Results[i].Properties[propertyID]; id != "" {
				previous[chunk] = append(previous[chunk], id)
			}
		}
	}

	chunks := assign(previous, wanted, r.limit)
	// put makes the report of a chunk say what the chunk is to hold, and returns the
	// report that is there for it, nil when it was only just created or written.
	put := func(chunk int) (unchanged *openreportsv1alpha1.Report, err error) {
		desired := frame(chunk, len(chunks[chunk]))
		desired.Results = make([]openreportsv1alpha1.ReportResult, 0, len(chunks[chunk]))
		for _, id := range chunks[chunk] {
			desired.Results = append(desired.Results, *byID[id])
		}
		sortResults(desired.Results)
		desired.Summary = summarise(desired.Results, desired.Summary.Pass)
		desired.Annotations[annotationDigest] = reportDigest(desired).String()
		if chunk == 0 {
			desired.Annotations[annotationRevision] = revision
		}
		done.reports++

		stored, ok := current[chunk]
		switch {
		case !ok:
			if err := r.bounded(ctx, func(ctx context.Context) error { return r.writer.Create(ctx, desired) }); err != nil {
				return nil, fmt.Errorf("failed to create report %s: %w", desired.GetName(), err)
			}
		// A report says what it is to say when it has the digest of that. One that
		// lost the number of its results is written all the same: no publication
		// could count by it, and every one would read it.
		case stored.GetAnnotations()[annotationDigest] == desired.Annotations[annotationDigest] &&
			stored.GetAnnotations()[annotationResults] == desired.Annotations[annotationResults]:
			return stored, nil
		default:
			keepIdentity(desired, stored)
			if err := r.bounded(ctx, func(ctx context.Context) error { return r.writer.Update(ctx, desired) }); err != nil {
				return nil, fmt.Errorf("failed to update report %s: %w", desired.GetName(), err)
			}
		}
		done.written++
		return nil, nil
	}

	// Chunk 0 comes last, after the chunks that are no longer needed are gone: it is
	// marked with the revision the reports are published for, and a publication that
	// ends half way must not leave that mark behind.
	for _, chunk := range slices.Sorted(maps.Keys(chunks)) {
		if chunk == 0 {
			continue
		}
		if _, err := put(chunk); err != nil {
			return done, err
		}
	}
	for chunk, meta := range existing {
		if _, ok := chunks[chunk]; ok {
			continue
		}
		if err := r.delete(ctx, meta.GetNamespace(), meta.GetName()); err != nil {
			return done, err
		}
		done.deleted++
	}
	unchanged, err := put(0)
	if err != nil || unchanged == nil {
		return done, err
	}
	marked, err := r.remember(ctx, unchanged, revision)
	if marked {
		done.marked++
	}
	return done, err
}

// remember marks chunk 0 of a resource, first, with the revision the reports of the
// resource are published for, unless it is marked so already, and returns whether it
// wrote the mark. Nothing else of the report is sent or changed: the mark is no part of
// what a report says (see frameDigest).
func (r *Reports) remember(ctx context.Context, first metav1.Object, revision string) (bool, error) {
	if first.GetAnnotations()[annotationRevision] == revision {
		return false, nil
	}
	marked := &chunkMeta{}
	marked.SetGroupVersionKind(openreportsv1alpha1.SchemeGroupVersion.WithKind("Report"))
	marked.SetNamespace(first.GetNamespace())
	marked.SetName(first.GetName())
	unmarked := client.MergeFrom(marked.DeepCopy())
	marked.SetAnnotations(map[string]string{annotationRevision: revision})
	if err := r.bounded(ctx, func(ctx context.Context) error { return r.writer.Patch(ctx, marked, unmarked) }); err != nil {
		return false, fmt.Errorf("failed to mark report %s with the revision it is published for: %w", first.GetName(), err)
	}
	return true, nil
}

// keepIdentity gives an object that replaces a stored one what the cluster keeps of an
// object for as long as it exists: its UID, when it was created, its generation and its
// finalizers, and the resource version the write is based on. A kube-apiserver keeps
// them whatever an update says; a server that stores what it is sent (reports-server
// does) would lose them.
func keepIdentity(desired, stored metav1.Object) {
	desired.SetResourceVersion(stored.GetResourceVersion())
	desired.SetUID(stored.GetUID())
	desired.SetCreationTimestamp(stored.GetCreationTimestamp())
	desired.SetGeneration(stored.GetGeneration())
	desired.SetFinalizers(stored.GetFinalizers())
}

// delete deletes a report. One that is gone is as good as deleted.
func (r *Reports) delete(ctx context.Context, namespace, name string) error {
	report := &openreportsv1alpha1.Report{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
	err := r.bounded(ctx, func(ctx context.Context) error { return r.writer.Delete(ctx, report) })
	if client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("failed to delete report %s: %w", name, err)
	}
	return nil
}

// remove deletes every report of a ScanPolicy that is being deleted, and returns how
// many there were.
//
// The reports name the ScanPolicy as their owner, and a cluster that stores them itself
// collects them with it. An aggregated server need not be known to the garbage
// collector of the cluster (reports-server is not), so they are deleted here as well.
//
// What holds the object, and what does not: in a cluster that does not serve the API
// there is nothing to delete, also when it served it before and no longer does (the
// custom resource definitions or the APIService were removed, and with them what they
// stored or reached). An error is returned, and the caller keeps the object, only while
// the cluster serves the API and a request for it fails: its server is away, or does
// not let the controller delete. Reports that are left behind then would never be
// deleted by anything, and a cluster in that state does not finish the deletion of a
// namespace either. It ends when the server answers again or the API is removed.
func (r *Reports) remove(ctx context.Context, policy *v1alpha1.ScanPolicy) (int, error) {
	deleted, err := r.removeReports(ctx, policy)
	if err == nil {
		// The object goes: nothing of it is left to be compared.
		r.confirm(client.ObjectKeyFromObject(policy))
	}
	return deleted, err
}

func (r *Reports) removeReports(ctx context.Context, policy *v1alpha1.ScanPolicy) (int, error) {
	if served, err := r.isServed(ctx); err != nil {
		return 0, err
	} else if !served {
		return 0, nil
	}
	existing, strays, err := r.existing(ctx, policy)
	if err != nil {
		if notServed(err) {
			r.lost(ctx)
			return 0, nil
		}
		return 0, fmt.Errorf("failed to list the reports of the scan policy: %w", err)
	}
	for _, chunks := range existing {
		for _, chunk := range chunks {
			strays = append(strays, chunk)
		}
	}
	for _, report := range strays {
		if err := r.delete(ctx, report.GetNamespace(), report.GetName()); err != nil {
			return 0, err
		}
	}
	return len(strays), nil
}

// sweepOrphans deletes the reports of ScanPolicy objects that no longer exist, and
// returns how many it deleted.
//
// A ScanPolicy takes its reports with it (see remove), unless the cluster did not serve
// the API when it was deleted, or served it from another store than the one the reports
// are in: an aggregated server that was stopped, and brings them back when it returns.
// Nothing else would delete them: they would say for good what a policy found that is
// gone. The reports of the cluster that carry the labels of the controller are listed,
// without their results, and those whose ScanPolicy is not there are deleted.
func (r *Reports) sweepOrphans(ctx context.Context) (int, error) {
	exists := map[client.ObjectKey]bool{}
	deleted := 0
	token := ""
	for {
		list := &metav1.PartialObjectMetadataList{}
		list.SetGroupVersionKind(openreportsv1alpha1.SchemeGroupVersion.WithKind("ReportList"))
		if err := r.bounded(ctx, func(ctx context.Context) error {
			return r.reader.List(ctx, list,
				client.MatchingLabels{labelManagedBy: managedBy},
				client.HasLabels{labelPolicy},
				client.Limit(reportsPageSize),
				client.Continue(token))
		}); err != nil {
			return deleted, fmt.Errorf("failed to list the reports of the cluster: %w", err)
		}
		for i := range list.Items {
			report := &list.Items[i]
			owner := client.ObjectKey{Namespace: report.GetNamespace(), Name: report.GetLabels()[labelPolicy]}
			there, known := exists[owner]
			if !known {
				err := r.objects.Get(ctx, owner, &v1alpha1.ScanPolicy{})
				if client.IgnoreNotFound(err) != nil {
					return deleted, fmt.Errorf("failed to look up scan policy object %s: %w", owner, err)
				}
				there = err == nil
				exists[owner] = there
			}
			if there {
				continue
			}
			if err := r.delete(ctx, report.GetNamespace(), report.GetName()); err != nil {
				return deleted, err
			}
			deleted++
		}
		if token = list.GetContinue(); token == "" {
			return deleted, nil
		}
	}
}

// resourceReports reads one page of what the scan policy reports about its resources.
func (r *Reports) resourceReports(ctx context.Context, id, token string) (*odgv2.ResourceReportList, error) {
	params := &odgv2.ListResourceReportsParams{PolicyID: &id, PageSize: new(reportsPageSize)}
	if token != "" {
		params.PageToken = &token
	}
	var response *odgv2.ListResourceReportsResponse
	err := r.bounded(ctx, func(ctx context.Context) (err error) {
		response, err = r.api.ListResourceReportsWithResponse(ctx, params)
		return err
	})
	if err == nil && response.JSON200 == nil {
		err = responseError(response.StatusCode(), response.Body)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to list the resource reports of scan policy %s: %w", id, err)
	}
	return response.JSON200, nil
}

// findings reads the open findings of the resources, page by page, and returns them as
// results by resource id.
func (r *Reports) findings(ctx context.Context, reports []*odgv2.ResourceReport) (map[int64][]openreportsv1alpha1.ReportResult, error) {
	request := odgv2.QueryFindingsRequest{PageSize: new(reportsPageSize), ResourceIds: make([]int64, 0, len(reports))}
	for i := range reports {
		request.ResourceIds = append(request.ResourceIds, reports[i].ResourceID)
	}
	results := make(map[int64][]openreportsv1alpha1.ReportResult, len(reports))
	for {
		var response *odgv2.QueryFindingsResponse
		err := r.bounded(ctx, func(ctx context.Context) (err error) {
			response, err = r.api.QueryFindingsWithResponse(ctx, request)
			return err
		})
		if err == nil && response.JSON200 == nil {
			err = responseError(response.StatusCode(), response.Body)
		}
		if err != nil {
			return nil, fmt.Errorf("failed to read the findings of %d resource(s): %w", len(reports), err)
		}
		for i := range response.JSON200.Findings {
			finding := &response.JSON200.Findings[i]
			results[finding.ResourceID] = append(results[finding.ResourceID], findingResult(finding))
		}
		if request.PageToken = response.JSON200.NextPageToken; request.PageToken == "" {
			return results, nil
		}
	}
}

// listScanners reads the scanners of the service.
func (r *Reports) listScanners(ctx context.Context) ([]odgv2.Scanner, error) {
	var response *odgv2.ListScannersResponse
	err := r.bounded(ctx, func(ctx context.Context) (err error) {
		response, err = r.api.ListScannersWithResponse(ctx)
		return err
	})
	if err == nil && response.JSON200 == nil {
		err = responseError(response.StatusCode(), response.Body)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to list the scanners: %w", err)
	}
	return response.JSON200.Scanners, nil
}

// publishScanners makes the ClusterReport about the scanners say what the service says
// about them now. It is written only when it would say something else. moved says that
// the report that is there is not the one that was read or written last: it is gone, or
// another object, as it is when the cluster serves the reports from another store.
// The errors are those of the cluster.
func (r *Reports) publishScanners(ctx context.Context, scanners []odgv2.Scanner) (moved bool, err error) {
	stored := &openreportsv1alpha1.ClusterReport{}
	exists := true
	if err := r.bounded(ctx, func(ctx context.Context) error {
		return r.reader.Get(ctx, client.ObjectKey{Name: scannersReport}, stored)
	}); err != nil {
		if !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("failed to read cluster report %s: %w", scannersReport, err)
		}
		exists = false
	}
	// An object that is not there has no UID.
	moved = r.sawCanary(stored.GetUID())

	results := scannerResults(scanners, stored.Results, r.now())
	desired := &openreportsv1alpha1.ClusterReport{
		ObjectMeta: metav1.ObjectMeta{
			Name:        scannersReport,
			Labels:      map[string]string{labelManagedBy: managedBy},
			Annotations: map[string]string{},
		},
		Source:  reportSource,
		Results: results,
		Summary: summarise(results, 0),
	}
	// A ClusterReport says what a Report says, and has the digest of one.
	desired.Annotations[annotationDigest] = reportDigest(&openreportsv1alpha1.Report{
		ObjectMeta: desired.ObjectMeta, Source: desired.Source, Results: desired.Results,
	}).String()

	switch {
	case !exists:
		err = r.bounded(ctx, func(ctx context.Context) error { return r.writer.Create(ctx, desired) })
	case stored.GetAnnotations()[annotationDigest] == desired.Annotations[annotationDigest]:
		return moved, nil
	default:
		keepIdentity(desired, stored)
		err = r.bounded(ctx, func(ctx context.Context) error { return r.writer.Update(ctx, desired) })
	}
	if err != nil {
		return moved, fmt.Errorf("failed to write cluster report %s: %w", scannersReport, err)
	}
	// The answer to a write is the object as the cluster keeps it.
	r.sawCanary(desired.GetUID())
	return moved, nil
}

// sawCanary notes the UID the ClusterReport about the scanners has now, "" for none,
// and returns whether there was another one before.
func (r *Reports) sawCanary(uid types.UID) (moved bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	moved = r.canary != "" && r.canary != uid
	r.canary = uid
	return moved
}

// tick is what the Poller has Reports do after every poll: ask again whether the
// cluster serves the API while it does not, keep the ClusterReport of the scanners,
// have every ScanPolicy reconciled when the reports may no longer be what the objects
// say, and delete the reports of objects that are gone. wake has the ScanPolicy with
// the given key reconciled. Nothing of it fails the poller: an error is logged and the
// next poll tries again.
//
// The ClusterReport is read with every poll, which is also how a poll finds out two
// things about the cluster. That it does not answer for an API it serves: the server
// behind an APIService is away. A publication or a deletion that fails for that is
// repeated with a backoff of minutes; the wake-up has it repeated with the poll that
// finds the server back. And that the reports are in another store than before (see
// publishScanners): the reports of every ScanPolicy are then compared with what they
// are to say.
func (r *Reports) tick(ctx context.Context, wake func(ctx context.Context, key client.ObjectKey) error) {
	logger := log.FromContext(ctx).WithName("scanpolicy-reports")
	appeared, served, err := r.check(ctx)
	if err != nil {
		if ctx.Err() == nil {
			r.unanswered(ctx, err)
		}
		return
	}
	if appeared {
		r.raiseDoubt()
	}
	if !served {
		return
	}

	scanners, err := r.listScanners(ctx)
	switch {
	case err == nil:
		moved, err := r.publishScanners(ctx, scanners)
		switch {
		case err == nil:
			r.answered(ctx)
		case ctx.Err() != nil:
			return
		case notServed(err):
			r.lost(ctx)
			return
		default:
			r.unanswered(ctx, err)
			return
		}
		if moved {
			logger.Info("the cluster serves other reports than before, or lost them: comparing the reports of every ScanPolicy with what they are to say")
			r.raiseDoubt()
		}
	case ctx.Err() != nil:
		return
	default:
		// The service is away, as the poll before this found: nothing is known of its
		// scanners, and nothing new of the cluster.
		logger.Error(err, "failed to publish the report of the scanners")
	}

	if r.orphansDue() {
		switch deleted, err := r.sweepOrphans(ctx); {
		case err != nil && ctx.Err() == nil:
			// Looked for again with the next poll.
			logger.Error(err, "failed to delete the reports of ScanPolicy objects that are gone", "deleted", deleted)
		case err == nil:
			r.orphansSwept()
			if deleted > 0 {
				logger.Info("deleted the reports of ScanPolicy objects that are gone", "reports", deleted)
			}
		}
	}
	r.wakeOwed(ctx, wake)
}

// unanswered records that the cluster did not answer a request for the API. It is said
// once, not at every poll.
func (r *Reports) unanswered(ctx context.Context, err error) {
	r.mu.Lock()
	first := !r.away
	r.away = true
	r.mu.Unlock()
	if first {
		log.FromContext(ctx).WithName("scanpolicy-reports").Error(err,
			"the cluster does not answer for the OpenReports API: reports are published and deleted when it does")
	}
}

// answered records that the cluster answered for the API. After it did not, every
// ScanPolicy is owed a reconciliation: what failed meanwhile is done now.
func (r *Reports) answered(ctx context.Context) {
	r.mu.Lock()
	back := r.away
	if back {
		r.away, r.owed = false, true
	}
	r.mu.Unlock()
	if back {
		log.FromContext(ctx).WithName("scanpolicy-reports").Info(
			"the cluster answers for the OpenReports API again: reconciling every ScanPolicy")
	}
}

// raiseDoubt records that the reports in the cluster may not be what the ScanPolicy
// objects say: every one is to be reconciled without trusting what it says, and the
// reports of objects that are gone are to be looked for.
func (r *Reports) raiseDoubt() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.owed, r.doubt, r.orphans = true, true, true
}

// orphansDue reports whether the reports of ScanPolicy objects that are gone are to be
// looked for now: when that is owed, and every orphanSweepInterval.
func (r *Reports) orphansDue() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.orphans || r.now().Sub(r.sweptAt) >= orphanSweepInterval
}

func (r *Reports) orphansSwept() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.orphans, r.sweptAt = false, r.now()
}

// isDoubted reports whether the reports of the ScanPolicy with the key are still to be
// compared with what they are to say, whatever the object says about them.
func (r *Reports) isDoubted(key client.ObjectKey) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, doubted := r.doubted[key]
	return doubted
}

// confirm records that the reports of the ScanPolicy with the key are what they are to
// say, or that the object is gone.
func (r *Reports) confirm(key client.ObjectKey) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.doubted, key)
}

// wakeOwed has every ScanPolicy reconciled when that is owed. What could not be done
// stays owed to the next poll.
func (r *Reports) wakeOwed(ctx context.Context, wake func(ctx context.Context, key client.ObjectKey) error) {
	r.mu.Lock()
	owed, doubt := r.owed, r.doubt
	r.mu.Unlock()
	if !owed {
		return
	}
	list := &v1alpha1.ScanPolicyList{}
	if err := r.objects.List(ctx, list); err != nil {
		log.FromContext(ctx).WithName("scanpolicy-reports").Error(err, "failed to list the ScanPolicy objects to publish reports for")
		return
	}
	if doubt {
		// Before any of them is woken: the reconciliation of an object asks for it.
		r.mu.Lock()
		for i := range list.Items {
			r.doubted[client.ObjectKeyFromObject(&list.Items[i])] = struct{}{}
		}
		r.mu.Unlock()
	}
	for i := range list.Items {
		if err := wake(ctx, client.ObjectKeyFromObject(&list.Items[i])); err != nil {
			return
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.owed, r.doubt = false, false
}

// isServed reports whether the cluster serves the API, from what is remembered: the
// answer yes for good, the answer no for apiRecheckInterval.
func (r *Reports) isServed(ctx context.Context) (bool, error) {
	r.mu.Lock()
	known, served, age := r.known, r.served, r.now().Sub(r.checkedAt)
	r.mu.Unlock()
	if known && (served || age < apiRecheckInterval) {
		return served, nil
	}
	_, served, err := r.check(ctx)
	return served, err
}

// check asks the cluster whether it serves the API, unless it is known to. appeared
// says that the answer was no before and is yes now.
func (r *Reports) check(ctx context.Context) (appeared, served bool, err error) {
	r.mu.Lock()
	if r.known && r.served {
		r.mu.Unlock()
		return false, true, nil
	}
	r.mu.Unlock()

	// The discovery client takes no context: the request is bounded by the timeout of
	// its configuration.
	resources, err := r.discovery.ServerResourcesForGroupVersion(openreportsv1alpha1.SchemeGroupVersion.String())
	switch {
	case apierrors.IsNotFound(err):
		served = false
	case err != nil:
		return false, false, fmt.Errorf("failed to discover %s: %w", openreportsv1alpha1.SchemeGroupVersion, err)
	default:
		names := make([]string, 0, len(resources.APIResources))
		for _, resource := range resources.APIResources {
			names = append(names, resource.Name)
		}
		served = slices.Contains(names, "reports") && slices.Contains(names, "clusterreports")
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	wasKnown, wasServed := r.known, r.served
	r.known, r.served, r.checkedAt = true, served, r.now()
	logger := log.FromContext(ctx).WithName("scanpolicy-reports")
	switch {
	case served && wasKnown && !wasServed:
		logger.Info("the cluster serves the OpenReports API now: publishing the reports of every ScanPolicy")
		return true, true, nil
	case !served && (!wasKnown || wasServed):
		// Said once, not at every poll.
		logger.Info("the cluster does not serve the OpenReports API: no reports are published until it does", "reason", errNotServed.Error())
	}
	return false, served, nil
}

// lost records that the cluster turned out not to serve the API after all.
func (r *Reports) lost(ctx context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.known && r.served {
		log.FromContext(ctx).WithName("scanpolicy-reports").Info(
			"the cluster no longer serves the OpenReports API: no reports are published until it does", "reason", errNotServed.Error())
	}
	r.known, r.served, r.checkedAt = true, false, r.now()
}

// notServed reports whether the error of a request for report objects says that the
// cluster does not serve them: the client finds no such kind, or the kube-apiserver no
// such resource.
func notServed(err error) bool {
	if meta.IsNoMatchError(err) {
		return true
	}
	var status apierrors.APIStatus
	if !errors.As(err, &status) || status.Status().Code != http.StatusNotFound {
		return false
	}
	// A report that is not there is named in the details of the answer; a resource the
	// server does not have is not.
	details := status.Status().Details
	return details == nil || details.Name == ""
}

// bounded runs a request with the timeout of one request.
func (r *Reports) bounded(ctx context.Context, request func(ctx context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(r.timeout, requestTimeout))
	defer cancel()
	return request(ctx)
}

// publishReports brings the reports of a ScanPolicy up to the summary of its scan
// policy, as the service stores it, and says in the condition ReportsPublished how that
// went. Nothing is read or written while the reports are those of the summary revision
// and of the generation of the object: a reconciliation that finds nothing new costs
// nothing. Without a Reports the object carries no such condition.
//
// The error is that of a publication that is to be repeated. A cluster that does not
// serve the API is none: the Poller has the object reconciled when it does.
func (r *Reconciler) publishReports(ctx context.Context, policy *v1alpha1.ScanPolicy, remote *odgv2.ScanPolicy) error {
	if r.Reports == nil {
		status.RemoveCondition(policy, v1alpha1.ReportsPublishedCondition)
		policy.Status.ReportsRevision = 0
		return nil
	}
	// The reports that are in the cluster can be trusted to be those of a complete
	// publication when the object says that they were published for what it says now,
	// and nothing since has cast doubt on them (see Reports.tick). Then a publication
	// leaves alone what is marked with the revision it has now, and there is none to
	// make at all while the summary has the revision they were published for.
	key := client.ObjectKeyFromObject(policy)
	condition := status.FindCondition(policy, v1alpha1.ReportsPublishedCondition)
	trusted := condition != nil && condition.Status == metav1.ConditionTrue &&
		condition.ObservedGeneration == policy.GetGeneration() && !r.Reports.isDoubted(key)
	if trusted && policy.Status.ReportsRevision == remote.SummaryRevision {
		return nil
	}

	done, err := r.Reports.publish(ctx, policy, remote.ID, remote.SummaryRevision, trusted)
	switch {
	case errors.Is(err, errNotServed):
		setReportsPublished(policy, metav1.ConditionFalse, v1alpha1.OpenReportsNotInstalledReason, err.Error())
		return nil
	case err != nil && ctx.Err() != nil:
		// The controller is stopping: nothing is known, and nothing is said.
		return err
	case err != nil:
		err = fmt.Errorf("failed to publish the reports of scan policy %s: %w", remote.ID, err)
		setReportsPublished(policy, metav1.ConditionFalse, v1alpha1.PublishFailedReason, err.Error())
		return err
	}

	r.Reports.confirm(key)
	policy.Status.ReportsRevision = remote.SummaryRevision
	setReportsPublished(policy, metav1.ConditionTrue, v1alpha1.PublishedReason,
		fmt.Sprintf("%d result(s) of %d resource(s) in %d report(s)", done.results, done.resources, done.reports))
	if done.written+done.deleted > 0 {
		log.FromContext(ctx).Info("published the reports of the scan policy", "policy", remote.ID, "summaryRevision", remote.SummaryRevision,
			"resources", done.resources, "reports", done.reports, "results", done.results, "written", done.written, "deleted", done.deleted)
	}
	return nil
}

// setReportsPublished sets the condition ReportsPublished for the generation of the
// object.
func setReportsPublished(policy *v1alpha1.ScanPolicy, state metav1.ConditionStatus, reason, message string) {
	status.SetCondition(policy, metav1.Condition{
		Type:               v1alpha1.ReportsPublishedCondition,
		Status:             state,
		ObservedGeneration: policy.GetGeneration(),
		Reason:             reason,
		Message:            truncate(message),
	})
}
