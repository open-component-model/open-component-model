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
	// reportsCheckInterval is how often the reports of the cluster are looked through
	// without a reason to (see inspect), and with it the bound on how long a report
	// stays missing that somebody deleted: at most this long and one poll interval,
	// plus the reconciliation that writes it again. It is also how long the reports
	// of a ScanPolicy that is gone can stay, in a store that came back with them.
	// Every time, the metadata of all reports of the controller is listed once.
	reportsCheckInterval = 10 * time.Minute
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
// since the publication before it, and of no others: the service gives every resource a
// revision that is another one exactly when a reader of the resource and its findings
// would see something else, and chunk 0 of a resource is marked with the revision its
// reports were published for (see resourceChanged). The service gives the summary of
// the policy a new revision whenever one of those does, which is what has the
// ScanPolicy reconciled. In the cluster a publication writes only what changed: every
// report carries the digest of its content as an annotation, the reports of a resource
// whose digests add up to what the service says now are not even read, and of a
// resource that changed only the chunks that changed are written (see assign).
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
// deleted (see inspect): a ScanPolicy that was deleted while the cluster did not
// serve the API, or served another store, left its reports behind.
//
// # Reports that are gone
//
// What a ScanPolicy says about its reports (the condition ReportsPublished and
// status.reportsRevision) is a note of what a reconciliation did, and outlives the
// reports: a store can lose them without a sign, a restore can bring back older ones,
// anybody who may can delete one. The note is therefore believed only together with
// what this process has seen for itself:
//
//   - A Reports believes the note of a ScanPolicy once it has compared the reports of
//     the object with the resources of its scan policy, and remembers how many reports
//     and results that left (see confirm). A new process has compared nothing: the
//     first reconciliation of every object does, when the controller starts.
//   - What it remembers is void for every object when the cluster answers for the API
//     again after it did not, when the API appears, and when the reports changed their
//     store; and for one object when the reports that are there are not as many as
//     it left, which is looked for every reportsCheckInterval (see inspect). The
//     object is reconciled then.
//
// The comparison costs one list of the metadata of the reports of the object and one
// page of resource reports per 500 resources, and reads no finding while nothing is
// missing: a resource is taken to be published as long as its chunk 0 is there, is
// marked with the revision the resource has, and names as many reports as the resource
// has in the cluster (see resourceChanged). Only when the store changed, or the API
// appeared, is every result compared.
//
// While a ScanPolicy says Published about reports that are found not to be there, or
// that could not be compared when they had to be, it is made to say Unknown instead
// (see Reconciler.publishReports).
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
	// left is what the reports of a ScanPolicy were found or made to be by this
	// process, for the objects whose note about their reports is believed (see
	// confirm): how many there are, and how many results they say they hold.
	left map[client.ObjectKey]tally
	// scopes is the UID of the object the reports of a ScanPolicy name as their scope,
	// as the publication that ended well last in this process left them.
	scopes map[client.ObjectKey]types.UID
	// pending are the ScanPolicy objects that are still to be reconciled one by one:
	// their reports are not what was left.
	pending map[client.ObjectKey]struct{}
	// inspectDue says that the reports of the cluster are to be looked through with
	// the next poll (see inspect): from the start, and again whenever doubt is raised.
	// inspectedAt is when they were looked through last.
	inspectDue  bool
	inspectedAt time.Time
	// canary is the UID of the ClusterReport about the scanners as it was read or
	// written last, "" before there was one.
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
		api:        o.API,
		reader:     o.Reader,
		writer:     o.Writer,
		objects:    o.Objects,
		discovery:  o.Discovery,
		limit:      o.MaxResultsPerReport,
		timeout:    requestTimeout,
		now:        time.Now,
		doubted:    map[client.ObjectKey]struct{}{},
		left:       map[client.ObjectKey]tally{},
		pending:    map[client.ObjectKey]struct{}{},
		scopes:     map[client.ObjectKey]types.UID{},
		inspectDue: true,
	}, nil
}

// tally counts the reports of a ScanPolicy that are in the cluster, and the results
// they say they hold (annotationResults). unsure says that one of them does not say.
type tally struct {
	reports, results int
	unsure           bool
}

// published is what a publication left in the cluster, and what it did for it: the
// reports it wrote and deleted, and those it only marked with a new revision.
type published struct {
	resources, reports, results int
	written, deleted, marked    int
}

// tally is what the publication left, as an inspection counts it.
func (p *published) tally() tally {
	return tally{reports: p.reports, results: p.results}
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
// about the scan policy with the given id. scope is the UID of the Component or
// Resource object the ScanPolicy refers to, which the reports name as their scope.
//
// The findings are read for the resources that changed since their reports were
// published (see resourceChanged). The reports of the others are neither read nor
// written: they are counted by what their annotations say. That needs reports that can
// be trusted to be those of a complete publication for the ScanPolicy as it is now:
// without trusted, every resource is read and its reports are compared with what they
// are to say. The error matches errNotServed in a cluster that does not serve the API.
//
// differs, when given, is called once, before the first resource whose reports are
// missing or not those of its revision is published and before the first report is
// deleted: for a caller that has to say so before the reports are what they are to be.
// A publication that finds every report in place does not call it. Its error ends the
// publication.
func (r *Reports) publish(
	ctx context.Context,
	policy *v1alpha1.ScanPolicy,
	id string,
	scope types.UID,
	trusted bool,
	differs func(ctx context.Context) error,
) (published, error) {
	var done published
	if served, err := r.isServed(ctx); err != nil {
		return done, err
	} else if !served {
		return done, errNotServed
	}
	told := differs == nil
	tell := func() error {
		if told {
			return nil
		}
		told = true
		return differs(ctx)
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
			if results, counted := resultsOf(chunks); trusted && counted && !resourceChanged(report, chunks, scope) {
				done.add(published{resources: 1, reports: len(chunks), results: results})
				delete(existing, report.ResourceID)
				continue
			}
			changed = append(changed, report)
		}
		if len(changed) > 0 {
			if err := tell(); err != nil {
				return done, err
			}
		}
		for batch := range batches(changed) {
			findings, err := r.findings(ctx, batch)
			if err != nil {
				return done, err
			}
			for _, report := range batch {
				results := slices.Concat(findings[report.ResourceID], scanStateResults(report))
				one, err := r.publishResource(ctx, policy, report, scope, results, existing[report.ResourceID])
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
	if len(strays) > 0 {
		if err := tell(); err != nil {
			return done, err
		}
	}
	for _, stray := range strays {
		if err := r.delete(ctx, stray.GetNamespace(), stray.GetName()); err != nil {
			return done, err
		}
		done.deleted++
	}
	r.mu.Lock()
	r.scopes[client.ObjectKeyFromObject(policy)] = scope
	r.mu.Unlock()
	return done, nil
}

// resourceChanged decides whether the findings of a resource have to be read: whether
// the service may say something else about the resource than what its reports in the
// cluster, chunks, were written from.
//
// What tells is the revision of the resource (odgv2.ResourceReport.Revision): a text
// that is another one whenever its findings, their assessments (also a rescoring that
// changes no count), a due date or a justification, its scan state or the final state
// of its tasks are, and that stays as it is through a scan that reports what was
// reported before. It is opaque, and only ever compared for being the same. A
// publication writes it on chunk 0 of the resource (annotationRevision) with the last
// write for the resource; the resource changed when that mark is another one than the
// revision it has now, or when there is none. A service that tells no revision tells
// nothing to go by: the resource is read.
//
// The same mark is what tells that reports of the resource are gone, whoever removed
// them: chunk 0 is not there, or it names another number of reports than the resource
// has in the cluster (annotationReports). Such a resource is read and its reports are
// written again, whatever its revision.
//
// So is a resource whose reports name another object as their scope than the one with
// the UID scope, which chunk 0 says as well (annotationScope): the Component or
// Resource of the ScanPolicy was created anew, or the reports are from before they
// named a UID.
func resourceChanged(report *odgv2.ResourceReport, chunks map[int]*chunkMeta, scope types.UID) bool {
	first, published := chunks[0]
	if !published || report.Revision == "" {
		return true
	}
	marks := first.GetAnnotations()
	return marks[annotationRevision] != report.Revision || marks[annotationReports] != strconv.Itoa(len(chunks)) ||
		marks[annotationScope] != string(scope)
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
	scope types.UID,
	results []openreportsv1alpha1.ReportResult,
	existing map[int]*chunkMeta,
) (published, error) {
	done := published{resources: 1, results: len(results)}
	pass := passed(report, results)
	// frame is the chunk with the given number, said to hold that many results, without
	// them.
	frame := func(chunk, results int) *openreportsv1alpha1.Report {
		frame := reportFrame(policy, report, scope, chunk, results, r.limit)
		if chunk == 0 {
			frame.Summary.Pass = pass
		}
		return frame
	}

	identify(policy, report.ResourceID, results)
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
			marked, err := r.remember(ctx, existing[0], report.Revision, len(existing))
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
			desired.Annotations[annotationRevision] = report.Revision
			desired.Annotations[annotationReports] = strconv.Itoa(len(chunks))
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
	// marked with the revision the reports are published for and with their number, and
	// a publication that ends half way must not leave those marks behind.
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
	marked, err := r.remember(ctx, unchanged, report.Revision, len(chunks))
	if marked {
		done.marked++
	}
	return done, err
}

// remember marks chunk 0 of a resource, first, with the revision the reports of the
// resource are published for and with the number of those reports, unless it is marked
// so already, and returns whether it wrote the marks. Nothing else of the report is
// sent or changed: the marks are no part of what a report says (see frameDigest).
func (r *Reports) remember(ctx context.Context, first metav1.Object, revision string, reports int) (bool, error) {
	marks := map[string]string{annotationRevision: revision, annotationReports: strconv.Itoa(reports)}
	if has := first.GetAnnotations(); has[annotationRevision] == marks[annotationRevision] && has[annotationReports] == marks[annotationReports] {
		return false, nil
	}
	marked := &chunkMeta{}
	marked.SetGroupVersionKind(openreportsv1alpha1.SchemeGroupVersion.WithKind("Report"))
	marked.SetNamespace(first.GetNamespace())
	marked.SetName(first.GetName())
	unmarked := client.MergeFrom(marked.DeepCopy())
	marked.SetAnnotations(marks)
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
		r.forget(client.ObjectKeyFromObject(policy))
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

// inspect looks through the reports of the cluster that carry the labels of the
// controller, listed without their results, for what no reconciliation would find.
//
// Reports of ScanPolicy objects that no longer exist: they are deleted, and counted in
// deleted. A ScanPolicy takes its reports with it (see remove), unless the cluster did
// not serve the API when it was deleted, or served it from another store than the one
// the reports are in: an aggregated server that was stopped, and brings them back when
// it returns. Nothing else would delete them: they would say for good what a policy
// found that is gone.
//
// Reports that are gone: found counts, for every ScanPolicy that has reports, how many
// there are and how many results they say they hold. A ScanPolicy whose reports were
// compared by this process left a known number of both (see confirm), and nothing but
// a publication changes them: another number means that somebody deleted a report, or
// wrote one (see inspected).
func (r *Reports) inspect(ctx context.Context) (found map[client.ObjectKey]tally, deleted int, err error) {
	exists := map[client.ObjectKey]bool{}
	found = map[client.ObjectKey]tally{}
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
			return nil, deleted, fmt.Errorf("failed to list the reports of the cluster: %w", err)
		}
		for i := range list.Items {
			report := &list.Items[i]
			owner := client.ObjectKey{Namespace: report.GetNamespace(), Name: report.GetLabels()[labelPolicy]}
			there, known := exists[owner]
			if !known {
				err := r.objects.Get(ctx, owner, &v1alpha1.ScanPolicy{})
				if client.IgnoreNotFound(err) != nil {
					return nil, deleted, fmt.Errorf("failed to look up scan policy object %s: %w", owner, err)
				}
				there = err == nil
				exists[owner] = there
			}
			if there {
				count := found[owner]
				count.reports++
				if held, counted := resultCount(report); counted {
					count.results += held
				} else {
					count.unsure = true
				}
				found[owner] = count
				continue
			}
			if err := r.delete(ctx, report.GetNamespace(), report.GetName()); err != nil {
				return nil, deleted, err
			}
			deleted++
		}
		if token = list.GetContinue(); token == "" {
			return found, deleted, nil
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
// the report that is there is not the one that was read or written last: it is another
// object, or it was gone and could be written, as it is when the cluster serves the
// reports from another store or from one that was emptied.
//
// A report that is not found and cannot be written either says nothing of the kind:
// reports-server answers "not found" for every report while its database is away or
// has lost its tables, and its reports may all be there when the database is back. The
// report that was seen last then stays the one to compare the next with.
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
	if exists {
		moved = r.sawCanary(stored.GetUID())
	}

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
	// The answer to a write is the object as the cluster keeps it: the one that was
	// there, or a new one in place of one that is gone.
	if r.sawCanary(desired.GetUID()) {
		moved = true
	}
	return moved, nil
}

// sawCanary notes the UID the ClusterReport about the scanners has now, and returns
// whether it had another one before.
func (r *Reports) sawCanary(uid types.UID) (moved bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	moved = r.canary != "" && r.canary != uid
	r.canary = uid
	return moved
}

// tick is what the Poller has Reports do after every poll: ask again whether the
// cluster serves the API while it does not, keep the ClusterReport of the scanners,
// have the ScanPolicy objects reconciled whose reports may no longer be what they say,
// and look through the reports of the cluster when that is due (see inspect). wake has
// the ScanPolicy with the given key reconciled. Nothing of it fails the poller: an
// error is logged and the next poll tries again.
//
// The ClusterReport is read with every poll, which is also how a poll finds out two
// things about the cluster. That it does not answer for an API it serves: the server
// behind an APIService is away. A publication or a deletion that fails for that is
// repeated with a backoff of minutes; the wake-up has it repeated with the poll that
// finds the server back, and has the reports compared that it may be back without.
// And that the reports are in another store than before (see publishScanners): every
// result of every ScanPolicy is then compared with what it is to say.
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
		if moved && ctx.Err() == nil {
			logger.Info("the cluster serves other reports than before, or lost them: comparing the reports of every ScanPolicy with what they are to say")
			r.raiseDoubt()
		}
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
	case ctx.Err() != nil:
		return
	default:
		// The service is away, as the poll before this found: nothing is known of its
		// scanners, and nothing new of the cluster.
		logger.Error(err, "failed to publish the report of the scanners")
	}

	if believed, due := r.inspectionDue(); due {
		switch found, deleted, err := r.inspect(ctx); {
		case err != nil && ctx.Err() == nil:
			// Looked through again with the next poll.
			logger.Error(err, "failed to look through the reports of the cluster", "deleted", deleted)
		case err == nil:
			if deleted > 0 {
				logger.Info("deleted the reports of ScanPolicy objects that are gone", "reports", deleted)
			}
			if missing := r.inspected(believed, found); len(missing) > 0 {
				logger.Info("reports are gone from the cluster, or are not the ones that were published: publishing them again",
					"scanPolicies", len(missing), "first", missing[0].String())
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
// ScanPolicy is owed a reconciliation: what failed meanwhile is done now, and what the
// objects say about their reports is believed again only when the reports were
// compared: a server that was away may have come back without them.
func (r *Reports) answered(ctx context.Context) {
	r.mu.Lock()
	back := r.away
	if back {
		r.away, r.owed = false, true
		clear(r.left)
	}
	r.mu.Unlock()
	if back {
		log.FromContext(ctx).WithName("scanpolicy-reports").Info(
			"the cluster answers for the OpenReports API again: reconciling every ScanPolicy and comparing its reports")
	}
}

// raiseDoubt records that the reports in the cluster may not be what the ScanPolicy
// objects say: every one is to be reconciled without trusting what it says, and the
// reports of objects that are gone are to be looked for.
func (r *Reports) raiseDoubt() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.owed, r.doubt, r.inspectDue = true, true, true
	clear(r.left)
}

// inspectionDue reports whether the reports of the cluster are to be looked through
// now: when that is owed, and every reportsCheckInterval. believed is what the
// ScanPolicy objects are known to have left at this moment, before the reports are
// listed.
func (r *Reports) inspectionDue() (believed map[client.ObjectKey]tally, due bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.inspectDue && r.now().Sub(r.inspectedAt) < reportsCheckInterval {
		return nil, false
	}
	return maps.Clone(r.left), true
}

// inspected records that the reports of the cluster were looked through, and compares
// what was found with what the ScanPolicy objects were believed to have left when the
// list began. An object whose reports are not as many, or do not say they hold as many
// results, is no longer believed, and is to be reconciled: its keys are returned. An
// object a publication ended for meanwhile is left alone: what that left is newer than
// the list.
func (r *Reports) inspected(believed, found map[client.ObjectKey]tally) []client.ObjectKey {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.inspectDue, r.inspectedAt = false, r.now()
	var missing []client.ObjectKey
	for key, was := range believed {
		if now, still := r.left[key]; !still || now != was || found[key] == was {
			continue
		}
		delete(r.left, key)
		r.pending[key] = struct{}{}
		missing = append(missing, key)
	}
	slices.SortFunc(missing, func(a, b client.ObjectKey) int { return cmp.Compare(a.String(), b.String()) })
	return missing
}

// isDoubted reports whether the reports of the ScanPolicy with the key are still to be
// compared with what they are to say, whatever the object says about them.
func (r *Reports) isDoubted(key client.ObjectKey) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, doubted := r.doubted[key]
	return doubted
}

// isCompared reports whether this process has compared the reports of the ScanPolicy
// with the key with what they are to say, and nothing since has made that void: only
// then is what the object says about its reports believed without looking.
func (r *Reports) isCompared(key client.ObjectKey) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, compared := r.left[key]
	return compared
}

// begin records that a publication for the ScanPolicy with the key starts: what the
// one before it left no longer holds, and what this one leaves is not known before it
// ended well.
func (r *Reports) begin(key client.ObjectKey) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.left, key)
}

// confirm records that the reports of the ScanPolicy with the key are what they are to
// say, and what a publication left of them.
func (r *Reports) confirm(key client.ObjectKey, left tally) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.doubted, key)
	r.left[key] = left
}

// forget drops what is known of the reports of the ScanPolicy with the key: the object
// is gone.
func (r *Reports) forget(key client.ObjectKey) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.doubted, key)
	delete(r.left, key)
	delete(r.pending, key)
	delete(r.scopes, key)
}

// hasScope reports whether the reports of the ScanPolicy with the key name the object
// with the given UID as their scope, as far as this process knows: the publication
// that ended well last for it was made for that object.
func (r *Reports) hasScope(key client.ObjectKey, scope types.UID) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	left, known := r.scopes[key]
	return known && left == scope
}

// wakeOwed has every ScanPolicy reconciled when that is owed, and otherwise those
// whose reports an inspection found to be gone. What could not be done stays owed to
// the next poll.
func (r *Reports) wakeOwed(ctx context.Context, wake func(ctx context.Context, key client.ObjectKey) error) {
	r.mu.Lock()
	owed, doubt := r.owed, r.doubt
	pending := slices.SortedFunc(maps.Keys(r.pending), func(a, b client.ObjectKey) int { return cmp.Compare(a.String(), b.String()) })
	r.mu.Unlock()
	if !owed {
		for _, key := range pending {
			if err := wake(ctx, key); err != nil {
				return
			}
			r.mu.Lock()
			delete(r.pending, key)
			r.mu.Unlock()
		}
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
	// Every object was woken, those of pending among them.
	clear(r.pending)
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
// and of the generation of the object, and this process has seen them to be (see
// Reports.isCompared): a reconciliation that finds nothing new costs nothing. Without
// a Reports the object carries no such condition.
//
// An object that says Published for the summary revision the policy has now, about
// reports that turn out to be gone or to be others, is made to say Unknown (reason
// Unverified) before the first of them is written: flush writes the status as it is
// then. A comparison that finds every report in place writes nothing, neither a report
// nor the status.
//
// The error is that of a publication that is to be repeated. A cluster that does not
// serve the API is none: the Poller has the object reconciled when it does.
func (r *Reconciler) publishReports(
	ctx context.Context,
	policy *v1alpha1.ScanPolicy,
	remote *odgv2.ScanPolicy,
	scope types.UID,
	flush func(ctx context.Context) error,
) error {
	if r.Reports == nil {
		status.RemoveCondition(policy, v1alpha1.ReportsPublishedCondition)
		policy.Status.ReportsRevision = 0
		return nil
	}
	// The reports that are in the cluster can be trusted to be those of a complete
	// publication when the object says that they were published for what it says now
	// (also when it says that this is to be verified), and nothing since has cast doubt
	// on them (see Reports.tick). Then a publication leaves alone the resources whose
	// reports are there and are marked with the revision they have now. There is none
	// to make at all while the summary has the revision they were published for and
	// this process has compared them: the service gives the summary a new one whenever
	// a resource of the policy has a new one, and reports that are gone are looked for
	// by the Reports.
	key := client.ObjectKeyFromObject(policy)
	condition := status.FindCondition(policy, v1alpha1.ReportsPublishedCondition)
	claimed := condition != nil && condition.ObservedGeneration == policy.GetGeneration() &&
		(condition.Status == metav1.ConditionTrue || condition.Reason == v1alpha1.ReportsUnverifiedReason)
	trusted := claimed && !r.Reports.isDoubted(key)
	current := policy.Status.ReportsRevision == remote.SummaryRevision
	// That holds only while the object the reports name as their scope is the one they
	// were left with: a Component or Resource that was deleted and created again has
	// the name it had and another UID, and the reports are written for it.
	if trusted && current && r.Reports.isCompared(key) && r.Reports.hasScope(key, scope) {
		return nil
	}

	var differs func(ctx context.Context) error
	if claimed && current && condition.Status == metav1.ConditionTrue {
		differs = func(ctx context.Context) error {
			setReportsUnverified(policy, fmt.Sprintf("reports are gone from the cluster, or are not the ones that were published "+
				"for summary revision %d: they are being published again", remote.SummaryRevision))
			return flush(ctx)
		}
	}
	r.Reports.begin(key)
	done, err := r.Reports.publish(ctx, policy, remote.ID, scope, trusted, differs)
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

	r.Reports.confirm(key, done.tally())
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

// setReportsUnverified makes the condition ReportsPublished say that it is not known
// whether the reports in the cluster are the ones that were published. The generation
// the condition was observed for stays: the publication it speaks of was made for it.
func setReportsUnverified(policy *v1alpha1.ScanPolicy, message string) {
	generation := policy.GetGeneration()
	if condition := status.FindCondition(policy, v1alpha1.ReportsPublishedCondition); condition != nil {
		generation = condition.ObservedGeneration
	}
	status.SetCondition(policy, metav1.Condition{
		Type:               v1alpha1.ReportsPublishedCondition,
		Status:             metav1.ConditionUnknown,
		ObservedGeneration: generation,
		Reason:             v1alpha1.ReportsUnverifiedReason,
		Message:            truncate(message),
	})
}

// doubtReports ends a reconciliation that did not get to the reports of the object:
// the service could not be asked, or the object cannot be mirrored as it is. What the
// object says about its reports stays, as long as it is believed (see
// Reports.isCompared). An object that says Published about reports that are due to be
// compared, after the controller started, the cluster answered for the API again or
// the reports changed their store, is made to say Unknown (reason Unverified) until a
// reconciliation has compared them.
func (r *Reconciler) doubtReports(ctx context.Context, policy *v1alpha1.ScanPolicy) {
	if r.Reports == nil || ctx.Err() != nil || !policy.GetDeletionTimestamp().IsZero() {
		return
	}
	condition := status.FindCondition(policy, v1alpha1.ReportsPublishedCondition)
	if condition == nil || condition.Status != metav1.ConditionTrue || r.Reports.isCompared(client.ObjectKeyFromObject(policy)) {
		return
	}
	setReportsUnverified(policy, fmt.Sprintf("it is not known whether the reports in the cluster are still the ones that were published "+
		"for summary revision %d: they are to be compared with what the service found, which this reconciliation did not get to "+
		"(see the condition Ready)", policy.Status.ReportsRevision))
}
