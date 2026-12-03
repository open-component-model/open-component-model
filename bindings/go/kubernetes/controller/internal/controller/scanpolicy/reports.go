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
// A publication reads every open finding of the policy from the service; the contract
// has no smaller question to ask. In the cluster it writes only what changed: every
// report carries the digest of its content as an annotation, the reports of a resource
// whose digests add up to what the service says now are not even read, and of a
// resource that changed only the chunks that changed are written (see assign).
//
// # A cluster without the API
//
// Whether the cluster serves the API is found out through discovery, remembered, and
// asked again at every poll of the Poller while the answer is no. When the API appears,
// every ScanPolicy is reconciled; when a write shows that it is gone, the question is
// open again.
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
	}, nil
}

// published is what a publication left in the cluster, and what it did for it.
type published struct {
	resources, reports, results int
	written, deleted            int
}

func (p *published) add(other published) {
	p.resources += other.resources
	p.reports += other.reports
	p.results += other.results
	p.written += other.written
	p.deleted += other.deleted
}

// chunkMeta is a report of the cluster as a publication first sees it: without results.
type chunkMeta = metav1.PartialObjectMetadata

// publish makes the reports of a ScanPolicy in the cluster say what the service says
// about the scan policy with the given id. The error matches errNotServed in a cluster
// that does not serve the API.
func (r *Reports) publish(ctx context.Context, policy *v1alpha1.ScanPolicy, id string) (published, error) {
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
		for batch := range batches(page.Reports) {
			findings, err := r.findings(ctx, batch)
			if err != nil {
				return done, err
			}
			for i := range batch {
				report := &batch[i]
				results := append(findings[report.ResourceID], scanStateResults(report)...)
				one, err := r.publishResource(ctx, policy, report, results, existing[report.ResourceID])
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

// batches cuts the resource reports of a page into the groups their findings are read
// in.
func batches(reports []odgv2.ResourceReport) func(yield func([]odgv2.ResourceReport) bool) {
	return func(yield func([]odgv2.ResourceReport) bool) {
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
	results []openreportsv1alpha1.ReportResult,
	existing map[int]*chunkMeta,
) (published, error) {
	done := published{resources: 1, results: len(results)}
	pass := passed(report, results)
	frame := func(chunk int) *openreportsv1alpha1.Report {
		frame := reportFrame(policy, report, chunk, r.limit)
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
	// digest of the results and of the frames of the chunks that are there.
	if _, ok := existing[0]; ok {
		var written digest
		same := true
		for chunk, meta := range existing {
			was, ok := parseDigest(meta.GetAnnotations()[annotationDigest])
			if !ok {
				same = false
				break
			}
			written.add(was)
			sum.add(frameDigest(frame(chunk)))
		}
		if same && written == sum {
			done.reports = len(existing)
			return done, nil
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
	for _, chunk := range slices.Sorted(maps.Keys(chunks)) {
		desired := frame(chunk)
		desired.Results = make([]openreportsv1alpha1.ReportResult, 0, len(chunks[chunk]))
		for _, id := range chunks[chunk] {
			desired.Results = append(desired.Results, *byID[id])
		}
		sortResults(desired.Results)
		desired.Summary = summarise(desired.Results, desired.Summary.Pass)
		desired.Annotations[annotationDigest] = reportDigest(desired).String()
		done.reports++

		stored, ok := current[chunk]
		switch {
		case !ok:
			if err := r.bounded(ctx, func(ctx context.Context) error { return r.writer.Create(ctx, desired) }); err != nil {
				return done, fmt.Errorf("failed to create report %s: %w", desired.GetName(), err)
			}
		case stored.GetAnnotations()[annotationDigest] == desired.Annotations[annotationDigest]:
			continue
		default:
			keepIdentity(desired, stored)
			if err := r.bounded(ctx, func(ctx context.Context) error { return r.writer.Update(ctx, desired) }); err != nil {
				return done, fmt.Errorf("failed to update report %s: %w", desired.GetName(), err)
			}
		}
		done.written++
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
	return done, nil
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
// In a cluster that does not serve the API there is nothing to delete.
func (r *Reports) remove(ctx context.Context, policy *v1alpha1.ScanPolicy) (int, error) {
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
func (r *Reports) findings(ctx context.Context, reports []odgv2.ResourceReport) (map[int64][]openreportsv1alpha1.ReportResult, error) {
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

// publishScanners makes the ClusterReport about the scanners say what the service says
// about them now. It is written only when it would say something else.
func (r *Reports) publishScanners(ctx context.Context) error {
	var response *odgv2.ListScannersResponse
	err := r.bounded(ctx, func(ctx context.Context) (err error) {
		response, err = r.api.ListScannersWithResponse(ctx)
		return err
	})
	if err == nil && response.JSON200 == nil {
		err = responseError(response.StatusCode(), response.Body)
	}
	if err != nil {
		return fmt.Errorf("failed to list the scanners: %w", err)
	}

	stored := &openreportsv1alpha1.ClusterReport{}
	exists := true
	if err := r.bounded(ctx, func(ctx context.Context) error {
		return r.reader.Get(ctx, client.ObjectKey{Name: scannersReport}, stored)
	}); err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to read cluster report %s: %w", scannersReport, err)
		}
		exists = false
	}

	results := scannerResults(response.JSON200.Scanners, stored.Results, r.now())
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
		return nil
	default:
		keepIdentity(desired, stored)
		err = r.bounded(ctx, func(ctx context.Context) error { return r.writer.Update(ctx, desired) })
	}
	if err != nil {
		return fmt.Errorf("failed to write cluster report %s: %w", scannersReport, err)
	}
	return nil
}

// tick is what the Poller has Reports do after every poll: ask again whether the
// cluster serves the API while it does not, reconcile every ScanPolicy when the API
// appeared, and keep the ClusterReport of the scanners. wake has the ScanPolicy with
// the given key reconciled. Nothing of it fails the poller: an error is logged and the
// next poll tries again.
func (r *Reports) tick(ctx context.Context, wake func(ctx context.Context, key client.ObjectKey) error) {
	logger := log.FromContext(ctx).WithName("scanpolicy-reports")
	appeared, served, err := r.check(ctx)
	if err != nil {
		if ctx.Err() == nil {
			logger.Error(err, "failed to find out whether the cluster serves the OpenReports API")
		}
		return
	}
	if appeared {
		list := &v1alpha1.ScanPolicyList{}
		if err := r.objects.List(ctx, list); err != nil {
			logger.Error(err, "failed to list the ScanPolicy objects to publish reports for")
			// The policies are woken with the poll after the next answer "served".
			r.lost(ctx)
			return
		}
		for i := range list.Items {
			if err := wake(ctx, client.ObjectKeyFromObject(&list.Items[i])); err != nil {
				return
			}
		}
	}
	if !served {
		return
	}
	if err := r.publishScanners(ctx); err != nil && ctx.Err() == nil {
		if notServed(err) {
			r.lost(ctx)
			return
		}
		logger.Error(err, "failed to publish the report of the scanners")
	}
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
	if condition := status.FindCondition(policy, v1alpha1.ReportsPublishedCondition); condition != nil &&
		condition.Status == metav1.ConditionTrue &&
		condition.ObservedGeneration == policy.GetGeneration() &&
		policy.Status.ReportsRevision == remote.SummaryRevision {
		return nil
	}

	done, err := r.Reports.publish(ctx, policy, remote.ID)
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
