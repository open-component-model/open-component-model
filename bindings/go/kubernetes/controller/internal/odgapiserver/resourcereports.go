package odgapiserver

import (
	"context"
	"strconv"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	scanv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/scan/v1alpha1"
)

// MaxFindings is the largest number of findings a get of a resource report returns. A
// report with more says so in status.findingsTruncated.
const MaxFindings = MaxPageSize

// notLinked is what the table shows as the worst severity of a resource that is not
// linked to its artifact and has nothing open: nothing is known about it, which is not
// the same as clean.
const notLinked = "NotLinked"

// resourceReports serves resourcereports: what the scan policies of a namespace report
// about the resources they select.
//
// The scan policies of namespace N of this cluster are those of the tenant
// "<cluster id>/N"; their ids are "<cluster id>.N.<name>" (the rules of the contract,
// package odgv2). They are all that ties a report to a namespace: the name of the
// namespace and the name of the policy are read from the tenant and the policy id of a
// report, and a report whose tenant is not one of this cluster is never shown, whatever
// the service answers.
//
// Two clusters may be configured with the same cluster id by mistake. The controller
// of a cluster puts the UID of its kube-system namespace with the origin of every
// policy it mirrors, and a report of a policy whose origin carries another UID than
// the one of this cluster is of the other cluster: it is never shown either. A policy
// whose origin carries no UID (put by hand, or by a controller that knew none) is
// shown.
type resourceReports struct {
	upstream
	clusterID string
	// clusterUID is the UID of the kube-system namespace of this cluster; empty when
	// it is not known, and nothing is told apart by it then.
	clusterUID string
}

var _ Adapter = (*resourceReports)(nil)

func (a *resourceReports) New() runtime.Object     { return &scanv1alpha1.ResourceReport{} }
func (a *resourceReports) NewList() runtime.Object { return &scanv1alpha1.ResourceReportList{} }
func (a *resourceReports) NamespaceScoped() bool   { return true }
func (a *resourceReports) SingularName() string    { return "resourcereport" }

// tenant returns the tenant of the scan policies of a namespace.
func (a *resourceReports) tenant(namespace string) string {
	return odgv2.Tenant(a.clusterID, namespace)
}

// policyID returns the id of the scan policy a ScanPolicy object of a namespace is
// mirrored as.
func (a *resourceReports) policyID(namespace, policy string) string {
	return odgv2.PolicyID(a.clusterID, namespace, policy)
}

// Get returns the report with its findings.
func (a *resourceReports) Get(ctx context.Context, namespace, name string) (runtime.Object, error) {
	return a.get(ctx, namespace, name, true)
}

// get reads one report. The name of a report is "<ScanPolicy name>.<resource id>": a
// name of another shape names nothing, and the service is not asked.
func (a *resourceReports) get(ctx context.Context, namespace, name string, withFindings bool) (*scanv1alpha1.ResourceReport, error) {
	notFound := apierrors.NewNotFound(scanv1alpha1.Resource(scanv1alpha1.ResourceReports), name)
	separator := strings.LastIndexByte(name, '.')
	if namespace == "" || separator <= 0 {
		return nil, notFound
	}
	policy, id := name[:separator], name[separator+1:]
	resourceID, ok := itemID(id)
	if !ok {
		return nil, notFound
	}

	bounded, cancel := a.bounded(ctx)
	defer cancel()
	response, err := a.client.GetResourceReportWithResponse(bounded, a.policyID(namespace, policy), resourceID)
	if err != nil {
		return nil, unanswered(ctx, err)
	}
	if response.JSON200 == nil {
		return nil, refused(ctx, response.HTTPResponse, response.Body, scanv1alpha1.Resource(scanv1alpha1.ResourceReports), name)
	}
	report, ok := a.convert(&response.JSON200.Report)
	if !ok || report.Namespace != namespace || report.Name != name {
		return nil, notFound
	}
	if withFindings {
		if err := a.addFindings(ctx, report, response.JSON200.Report.Tenant); err != nil {
			return nil, err
		}
	}
	return report, nil
}

// addFindings reads the open findings of the one usage a report is about, as its tenant
// assesses them.
func (a *resourceReports) addFindings(ctx context.Context, report *scanv1alpha1.ResourceReport, tenant string) error {
	bounded, cancel := a.bounded(ctx)
	defer cancel()
	pageSize := MaxFindings
	response, err := a.client.QueryFindingsWithResponse(bounded, odgv2.QueryFindingsRequest{
		ResourceIds: []int64{report.Status.ResourceID},
		Tenant:      &tenant,
		PageSize:    &pageSize,
	})
	if err != nil {
		return unanswered(ctx, err)
	}
	if response.JSON200 == nil {
		return refused(ctx, response.HTTPResponse, response.Body, scanv1alpha1.Resource(scanv1alpha1.ResourceReports), "")
	}
	report.Status.Findings = make([]scanv1alpha1.ReportedFinding, 0, len(response.JSON200.Findings))
	for i := range response.JSON200.Findings {
		finding := &response.JSON200.Findings[i]
		reported := scanv1alpha1.ReportedFinding{
			ID:                finding.ID,
			Type:              finding.Type,
			Datasource:        finding.Datasource,
			Key:               finding.Key,
			Platforms:         finding.Platforms,
			Severity:          finding.Severity,
			EffectiveSeverity: finding.EffectiveSeverity,
			DiscoveredAt:      finding.DiscoveredAt.String(),
			DueDate:           optionalDate(finding.DueDate),
			Rescored:          finding.RescoringID != nil,
		}
		if finding.ExternalAssessment != nil {
			reported.ExternalStatus = finding.ExternalAssessment.Status
		}
		report.Status.Findings = append(report.Status.Findings, reported)
	}
	report.Status.FindingsTruncated = response.JSON200.NextPageToken != ""
	return nil
}

// List returns one page of the reports of a namespace, or of every namespace of this
// cluster.
func (a *resourceReports) List(ctx context.Context, req ListRequest) (runtime.Object, error) {
	list := &scanv1alpha1.ResourceReportList{Items: []scanv1alpha1.ResourceReport{}}

	// A report asked for by name in a namespace is read as that one report.
	if name, exact := req.Fields.RequiresExactMatch(fieldName); exact && req.Namespace != "" {
		report, err := a.get(ctx, req.Namespace, name, false)
		switch {
		case apierrors.IsNotFound(err):
			return list, nil
		case err != nil:
			return nil, err
		}
		list.Items = append(list.Items, *report)
		return list, nil
	}

	params := &odgv2.ListResourceReportsParams{PageSize: &req.Limit}
	if req.Continue != "" {
		params.PageToken = &req.Continue
	}
	policies, selectsPolicy := selected(req.Labels, scanv1alpha1.LabelPolicy)
	// Several policies cannot be asked for at once; the storage selects among what
	// the namespace has.
	onePolicy := selectsPolicy && len(policies) == 1
	if onePolicy && policies[0] == "" {
		// No policy has an empty name.
		return list, nil
	}
	if req.Namespace != "" {
		tenant := a.tenant(req.Namespace)
		params.Tenant = &tenant
		if onePolicy {
			id := a.policyID(req.Namespace, policies[0])
			params.PolicyID = &id
		}
	} else {
		// Every namespace: the policies mirrored from the ScanPolicy objects of this
		// cluster.
		params.OriginCluster = &a.clusterID
		if onePolicy {
			params.OriginName = &policies[0]
		}
	}

	bounded, cancel := a.bounded(ctx)
	defer cancel()
	response, err := a.client.ListResourceReportsWithResponse(bounded, params)
	if err != nil {
		return nil, unanswered(ctx, err)
	}
	if response.JSON200 == nil {
		return nil, refused(ctx, response.HTTPResponse, response.Body, scanv1alpha1.Resource(scanv1alpha1.ResourceReports), "")
	}
	for i := range response.JSON200.Reports {
		report, ok := a.convert(&response.JSON200.Reports[i])
		if !ok || (req.Namespace != "" && report.Namespace != req.Namespace) {
			continue
		}
		list.Items = append(list.Items, *report)
	}
	list.Continue = response.JSON200.NextPageToken
	return list, nil
}

// convert returns a report as an object of its namespace. ok is false for a report that
// does not belong to a namespace of this cluster: its tenant is not
// "<cluster id>/<namespace>", the id of its policy is not
// "<cluster id>.<namespace>.<name>", or the origin of its policy carries the UID of
// another cluster.
func (a *resourceReports) convert(report *odgv2.ResourceReport) (_ *scanv1alpha1.ResourceReport, ok bool) {
	namespace, ok := odgv2.NamespaceOfTenant(a.clusterID, report.Tenant)
	if !ok {
		return nil, false
	}
	policy, ok := odgv2.PolicyName(a.clusterID, namespace, report.PolicyID)
	if !ok {
		return nil, false
	}
	if uid := report.Origin.ClusterUID; uid != "" && a.clusterUID != "" && uid != a.clusterUID {
		return nil, false
	}

	tracked := &report.Resource
	usage := &tracked.Resource
	name := policy + "." + strconv.FormatInt(report.ResourceID, 10)
	converted := &scanv1alpha1.ResourceReport{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			UID:       objectUID(scanv1alpha1.ResourceReports, namespace, name),
			Labels:    map[string]string{scanv1alpha1.LabelPolicy: policy},
		},
		Status: scanv1alpha1.ResourceReportStatus{
			Policy:     policy,
			PolicyID:   report.PolicyID,
			ResourceID: report.ResourceID,
			Component:  usage.ComponentName,
			Version:    usage.ComponentVersion,
			Resource: scanv1alpha1.ReportedResource{
				Kind:          string(usage.Kind),
				Name:          usage.Name,
				Version:       usage.Version,
				Type:          usage.Type,
				ExtraIdentity: usage.ExtraIdentity,
			},
			Digest:          usage.Digest,
			LinkError:       tracked.LinkError,
			FirstSeenAt:     timeOf(tracked.FirstSeenAt),
			LastSeenAt:      timeOf(tracked.LastSeenAt),
			Open:            int64(report.Open),
			WorstSeverity:   report.WorstSeverity,
			EarliestDueDate: optionalDate(report.EarliestDueDate),
		},
	}
	if created := timeOf(tracked.FirstSeenAt); created != nil {
		converted.CreationTimestamp = *created
	}
	for i := range tracked.LastScans {
		scan := &tracked.LastScans[i]
		converted.Status.LastScans = append(converted.Status.LastScans, scanv1alpha1.ArtifactScan{
			Scanner:     scan.Scanner,
			Status:      string(scan.Status),
			FinishedAt:  timeOf(scan.FinishedAt),
			SucceededAt: optionalTime(scan.SucceededAt),
			DBUpdatedAt: optionalTime(scan.DBUpdatedAt),
			Platforms:   scan.Platforms,
		})
	}
	for i := range report.Tasks {
		task := &report.Tasks[i]
		converted.Status.Tasks = append(converted.Status.Tasks, scanv1alpha1.ReportTask{
			ID:        task.ID,
			Kind:      string(task.Kind),
			Scanner:   task.Scanner,
			State:     string(task.State),
			Attempts:  int64(task.Attempts),
			NotBefore: timeOf(task.NotBefore),
			LastError: task.LastError,
		})
	}
	for i := range tracked.Summary {
		summary := &tracked.Summary[i]
		converted.Status.Summary = append(converted.Status.Summary, scanv1alpha1.FindingSummary{
			Type:       summary.Type,
			Datasource: summary.Datasource,
			Severity:   summary.Severity,
			Open:       int64(summary.Open),
		})
	}
	return converted, true
}

func (a *resourceReports) Columns() []metav1.TableColumnDefinition {
	return []metav1.TableColumnDefinition{
		{Name: "Name", Type: "string", Format: "name", Description: "<ScanPolicy name>.<resource id>"},
		{Name: "Component", Type: "string", Description: "The component the resource belongs to"},
		{Name: "Version", Type: "string", Description: "The version of the component"},
		{Name: "Resource", Type: "string", Description: "The name of the resource"},
		{
			Name: "Worst", Type: "string",
			Description: "The worst effective severity among the open findings; " + notLinked +
				" for a resource that is not linked to its artifact (the wide output says why)",
		},
		{Name: "Open", Type: "integer", Description: "The number of open findings that ask for something to be done"},
		{Name: "Due", Type: "string", Description: "The earliest due date among them"},
		{Name: "Pending", Type: "integer", Description: "The number of tasks of the resource that are still to be done"},
		{Name: "Last Scan", Type: "string", Description: "How long ago the last scan of the resource finished"},
		{
			Name: "Reason", Type: "string", Priority: 1,
			Description: "Why the resource is not scanned: why it is not linked to its artifact (status.linkError), " +
				"else the error of its first failed task",
		},
	}
}

func (a *resourceReports) Cells(obj runtime.Object) []any {
	report, ok := obj.(*scanv1alpha1.ResourceReport)
	if !ok {
		return nil
	}
	status := &report.Status
	var (
		pending  int64
		lastScan *metav1.Time
		due      any
		reason   any
	)
	for i := range status.Tasks {
		task := &status.Tasks[i]
		switch {
		case task.State != string(odgv2.TaskStateFailed):
			pending++
		case reason == nil && task.LastError != "":
			reason = strings.TrimPrefix(task.Scanner+": ", ": ") + task.LastError
		}
	}
	for i := range status.LastScans {
		if finished := status.LastScans[i].FinishedAt; finished != nil && (lastScan == nil || lastScan.Before(finished)) {
			lastScan = finished
		}
	}
	if status.EarliestDueDate != "" {
		due = status.EarliestDueDate
	}
	worst := status.WorstSeverity
	if status.LinkError != "" {
		reason = status.LinkError
		if status.Open == 0 {
			worst = notLinked
		}
	}
	return []any{
		report.Name, status.Component, status.Version, status.Resource.Name, worst, status.Open,
		due, pending, age(lastScan), reason,
	}
}
