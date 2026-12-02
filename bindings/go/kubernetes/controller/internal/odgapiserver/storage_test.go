package odgapiserver

import (
	"net/http"
	"net/url"
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metainternalversion "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"

	scanv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/scan/v1alpha1"
	identityv1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/identity/v1"
)

// storageOf returns the storage of a resource of a server that reads from the fake.
func storageOf(t *testing.T, f *fakeService, resource string, timeout time.Duration) *Storage {
	t.Helper()
	all, err := newStorage(Options{Client: f.client(t), ClusterID: testCluster, UpstreamTimeout: timeout})
	require.NoError(t, err)
	storage, ok := all[resource].(*Storage)
	require.True(t, ok, "no storage for %s", resource)
	return storage
}

// listOptions are the options of a list as a Kubernetes client writes them.
type listOptions struct {
	limit         int64
	continueToken string
	labels        string
	fields        string
}

func list(t *testing.T, s *Storage, namespace string, o listOptions) (runtime.Object, error) {
	t.Helper()
	options := &metainternalversion.ListOptions{Limit: o.limit, Continue: o.continueToken}
	if o.labels != "" {
		selector, err := labels.Parse(o.labels)
		require.NoError(t, err)
		options.LabelSelector = selector
	}
	if o.fields != "" {
		selector, err := fields.ParseSelector(o.fields)
		require.NoError(t, err)
		options.FieldSelector = selector
	}
	return s.List(genericapirequest.WithNamespace(t.Context(), namespace), options)
}

// names returns "<namespace>/<name>" of the items of a list, and the name alone for
// items without namespace.
func names(t *testing.T, listed runtime.Object) []string {
	t.Helper()
	items, err := meta.ExtractList(listed)
	require.NoError(t, err)
	result := make([]string, 0, len(items))
	for _, item := range items {
		object, err := meta.Accessor(item)
		require.NoError(t, err)
		if object.GetNamespace() != "" {
			result = append(result, object.GetNamespace()+"/"+object.GetName())
			continue
		}
		result = append(result, object.GetName())
	}
	return result
}

func continueOf(t *testing.T, listed runtime.Object) string {
	t.Helper()
	accessor, err := meta.ListAccessor(listed)
	require.NoError(t, err)
	return accessor.GetContinue()
}

func TestResourceReportsAreReadByTenant(t *testing.T) {
	f := newFakeService(t)
	storage := storageOf(t, f, scanv1alpha1.ResourceReports, 0)

	t.Run("the reports of a namespace are those of its tenant", func(t *testing.T) {
		r := require.New(t)
		f.taken()
		listed, err := list(t, storage, "team-a", listOptions{})
		r.NoError(err)
		r.Equal([]seen{{Method: http.MethodGet, Path: "/api/v2/resource-reports", Query: url.Values{
			"tenant": {"prod/team-a"}, "page_size": {"500"},
		}}}, f.taken())
		r.Equal([]string{"team-a/app.7", "team-a/web.frontend.8"}, names(t, listed))
		r.Empty(continueOf(t, listed))

		reports, ok := listed.(*scanv1alpha1.ResourceReportList)
		r.True(ok)
		report := reports.Items[0]
		r.Equal(map[string]string{scanv1alpha1.LabelPolicy: "app"}, report.Labels)
		r.Equal(objectUID("resourcereports", "team-a", "app.7"), report.UID)
		r.Empty(report.ResourceVersion)
		r.Equal("2026-11-29T08:00:00Z", report.CreationTimestamp.UTC().Format(time.RFC3339))

		status := report.Status
		r.Equal("app", status.Policy)
		r.Equal("prod.team-a.app", status.PolicyID)
		r.EqualValues(7, status.ResourceID)
		r.Equal("example.org/app", status.Component)
		r.Equal("1.2.0", status.Version)
		r.Equal(scanv1alpha1.ReportedResource{
			Kind: "resource", Name: "img", Version: "1.2.0", Type: "ociImage", ExtraIdentity: map[string]string{"architecture": "amd64"},
		}, status.Resource)
		r.Equal("sha256:1111111111111111111111111111111111111111111111111111111111111111", status.Digest)
		r.EqualValues(3, status.Open)
		r.Equal("CRITICAL", status.WorstSeverity)
		r.Equal("2026-12-29", status.EarliestDueDate)
		r.Equal([]scanv1alpha1.FindingSummary{{Type: "finding/vulnerability", Datasource: "trivy", Severity: "CRITICAL", Open: 3}}, status.Summary)

		r.Len(status.LastScans, 2)
		r.Equal("grype", status.LastScans[0].Scanner)
		r.Equal("failed", status.LastScans[0].Status)
		r.Nil(status.LastScans[0].SucceededAt)
		r.Equal("trivy", status.LastScans[1].Scanner)
		r.Equal([]string{"linux/amd64", "linux/arm64"}, status.LastScans[1].Platforms)
		r.Equal("2026-11-30T06:00:00Z", status.LastScans[1].DBUpdatedAt.UTC().Format(time.RFC3339))

		r.Len(status.Tasks, 2)
		r.EqualValues(101, status.Tasks[0].ID)
		r.Equal("pending", status.Tasks[0].State)
		r.Equal("scanner failed", status.Tasks[1].LastError)
		r.EqualValues(5, status.Tasks[1].Attempts)

		r.Nil(status.Findings, "a list carries no findings")
		r.False(status.FindingsTruncated)
	})

	t.Run("all namespaces are the policies mirrored from this cluster", func(t *testing.T) {
		r := require.New(t)
		f.taken()
		listed, err := list(t, storage, "", listOptions{})
		r.NoError(err)
		r.Equal([]seen{{Method: http.MethodGet, Path: "/api/v2/resource-reports", Query: url.Values{
			"origin_cluster": {"prod"}, "page_size": {"500"},
		}}}, f.taken())
		r.Equal([]string{"team-a/app.7", "team-a/web.frontend.8", "team-b/app.9"}, names(t, listed))
	})

	t.Run("a selector on the policy label narrows the request", func(t *testing.T) {
		for _, tc := range []struct {
			name, namespace, selector string
			query                     url.Values
			want                      []string
		}{
			{
				name: "in a namespace by policy id", namespace: "team-a", selector: scanv1alpha1.LabelPolicy + "=web.frontend",
				query: url.Values{"tenant": {"prod/team-a"}, "policy_id": {"prod.team-a.web.frontend"}, "page_size": {"500"}},
				want:  []string{"team-a/web.frontend.8"},
			},
			{
				name: "across namespaces by the name of the object", selector: scanv1alpha1.LabelPolicy + "=app",
				query: url.Values{"origin_cluster": {"prod"}, "origin_name": {"app"}, "page_size": {"500"}},
				want:  []string{"team-a/app.7", "team-b/app.9"},
			},
			{
				name: "several policies are selected from the page", namespace: "team-a", selector: scanv1alpha1.LabelPolicy + " in (app,other)",
				query: url.Values{"tenant": {"prod/team-a"}, "page_size": {"500"}},
				want:  []string{"team-a/app.7"},
			},
			{
				name: "a negation is applied to the page", namespace: "team-a", selector: scanv1alpha1.LabelPolicy + "!=app",
				query: url.Values{"tenant": {"prod/team-a"}, "page_size": {"500"}},
				want:  []string{"team-a/web.frontend.8"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f.taken()
				listed, err := list(t, storage, tc.namespace, listOptions{labels: tc.selector})
				require.NoError(t, err)
				requests := f.taken()
				require.Len(t, requests, 1)
				assert.Equal(t, tc.query, requests[0].Query)
				assert.Equal(t, tc.want, names(t, listed))
			})
		}

		f.taken()
		listed, err := list(t, storage, "team-a", listOptions{labels: scanv1alpha1.LabelPolicy + "="})
		require.NoError(t, err)
		assert.Empty(t, names(t, listed))
		assert.Empty(t, f.taken(), "no policy has an empty name: the service is not asked")
	})
}

// TestReportsOfAnotherClusterAreNeverShown pins that the server shows a report only when
// its tenant and the id of its policy are those of a namespace of this cluster, whatever
// the service answers.
func TestReportsOfAnotherClusterAreNeverShown(t *testing.T) {
	f := newFakeService(t)
	f.mu.Lock()
	f.reports = append(f.reports,
		// A report of another cluster, answered for this one.
		fakeReport{tenant: "other/team-a", policyID: "other.team-a.app", originCluster: "prod", originName: "app", id: 20},
		// A tenant of this cluster with the policy id of another namespace.
		fakeReport{tenant: "prod/team-a", policyID: "prod.team-b.app", originCluster: "prod", originName: "app", id: 21},
		// A policy id of this namespace with the tenant of another cluster.
		fakeReport{tenant: "other/team-a", policyID: "prod.team-a.app", originCluster: "prod", originName: "app", id: 22},
		// Tenants that are no namespace of a cluster.
		fakeReport{tenant: "prod", policyID: "prod.app", originCluster: "prod", originName: "app", id: 23},
		fakeReport{tenant: "", policyID: "app", originCluster: "prod", originName: "app", id: 24},
		// A cluster whose id only starts like this one's.
		fakeReport{tenant: "production/team-a", policyID: "production.team-a.app", originCluster: "prod", originName: "app", id: 25},
	)
	f.mu.Unlock()
	storage := storageOf(t, f, scanv1alpha1.ResourceReports, 0)

	listed, err := list(t, storage, "", listOptions{})
	require.NoError(t, err)
	assert.Equal(t, []string{"team-a/app.7", "team-a/web.frontend.8", "team-b/app.9"}, names(t, listed))

	listed, err = list(t, storage, "team-a", listOptions{})
	require.NoError(t, err)
	assert.Equal(t, []string{"team-a/app.7", "team-a/web.frontend.8"}, names(t, listed))

	// The service answers the get: the policy id is the one asked for, the tenant is not.
	_, err = storage.Get(genericapirequest.WithNamespace(t.Context(), "team-a"), "app.22", &metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "%v", err)
}

func TestGetResourceReport(t *testing.T) {
	f := newFakeService(t)
	storage := storageOf(t, f, scanv1alpha1.ResourceReports, 0)
	get := func(t *testing.T, namespace, name string) (*scanv1alpha1.ResourceReport, error) {
		t.Helper()
		obj, err := storage.Get(genericapirequest.WithNamespace(t.Context(), namespace), name, &metav1.GetOptions{})
		if err != nil {
			return nil, err
		}
		report, ok := obj.(*scanv1alpha1.ResourceReport)
		require.True(t, ok)
		return report, nil
	}

	t.Run("with the findings of that one usage", func(t *testing.T) {
		r := require.New(t)
		f.taken()
		report, err := get(t, "team-a", "app.7")
		r.NoError(err)

		requests := f.taken()
		r.Len(requests, 2)
		r.Equal(seen{Method: http.MethodGet, Path: "/api/v2/resource-reports/prod.team-a.app/7", Query: url.Values{}}, requests[0])
		r.Equal(http.MethodPost, requests[1].Method)
		r.Equal("/api/v2/findings/query", requests[1].Path)
		r.JSONEq(`{"resource_ids":[7],"tenant":"prod/team-a","page_size":500}`, requests[1].Body)

		r.Equal("team-a", report.Namespace)
		r.Equal("app.7", report.Name)
		r.Len(report.Status.Findings, 3)
		r.False(report.Status.FindingsTruncated)
		r.Equal(scanv1alpha1.ReportedFinding{
			ID: 1, Type: "finding/vulnerability", Datasource: "trivy", Key: "openssl|1.1.1|CVE-2024-0001", Platforms: []string{"linux/amd64"},
			Severity: "CRITICAL", EffectiveSeverity: "HIGH", DiscoveredAt: "2026-11-29", DueDate: "2026-12-29",
		}, report.Status.Findings[0])
		r.True(report.Status.Findings[1].Rescored)
		r.Empty(report.Status.Findings[1].DueDate)
		r.Equal("NOT_AFFECTED", report.Status.Findings[2].ExternalStatus)
	})

	t.Run("more findings than a report holds", func(t *testing.T) {
		f.mu.Lock()
		f.reports[0].findings = MaxFindings + 1
		f.mu.Unlock()
		t.Cleanup(func() {
			f.mu.Lock()
			f.reports[0].findings = 3
			f.mu.Unlock()
		})
		report, err := get(t, "team-a", "app.7")
		require.NoError(t, err)
		assert.Len(t, report.Status.Findings, MaxFindings)
		assert.True(t, report.Status.FindingsTruncated)
	})

	t.Run("a name that is no report name is not asked for", func(t *testing.T) {
		for _, name := range []string{"policy.x", "app", ".7", "app.", "app.07", "app.+7", "app.0", "app.-7", "app.7.x"} {
			f.taken()
			_, err := get(t, "team-a", name)
			assert.True(t, apierrors.IsNotFound(err), "%s: %v", name, err)
			assert.Empty(t, f.taken(), name)
		}
	})

	t.Run("a report the policy does not have", func(t *testing.T) {
		for _, tc := range []struct{ namespace, name string }{
			{"team-a", "app.99"}, {"team-a", "unknown.7"}, {"team-b", "app.7"}, {"team-c", "app.7"},
		} {
			f.taken()
			_, err := get(t, tc.namespace, tc.name)
			require.True(t, apierrors.IsNotFound(err), "%v: %v", tc, err)
			var status apierrors.APIStatus
			require.ErrorAs(t, err, &status)
			assert.Equal(t, scanv1alpha1.GroupName, status.Status().Details.Group)
			assert.Equal(t, "resourcereports", status.Status().Details.Kind)
			assert.Len(t, f.taken(), 1, "the findings are not asked for")
		}
	})
}

func TestPaging(t *testing.T) {
	f := newFakeService(t)
	storage := storageOf(t, f, scanv1alpha1.ScanTasks, 0)
	r := require.New(t)

	f.taken()
	first, err := list(t, storage, "", listOptions{limit: 1})
	r.NoError(err)
	r.Equal([]string{"100"}, names(t, first))
	r.Equal("1", continueOf(t, first), "metadata.continue is the token of the service")
	r.Equal(url.Values{"page_size": {"1"}}, f.taken()[0].Query)

	second, err := list(t, storage, "", listOptions{limit: 2, continueToken: continueOf(t, first)})
	r.NoError(err)
	r.Equal([]string{"101", "102"}, names(t, second))
	r.Equal("3", continueOf(t, second))
	r.Equal(url.Values{"page_size": {"2"}, "page_token": {"1"}}, f.taken()[0].Query)

	last, err := list(t, storage, "", listOptions{limit: 9999, continueToken: "3"})
	r.NoError(err)
	r.Equal([]string{"103"}, names(t, last))
	r.Empty(continueOf(t, last))
	r.Equal(url.Values{"page_size": {"500"}, "page_token": {"3"}}, f.taken()[0].Query, "a page is never larger than the service returns")

	_, err = list(t, storage, "", listOptions{continueToken: "not-a-token"})
	r.True(apierrors.IsBadRequest(err), "%v", err)
	r.ErrorContains(err, "invalid page_token")

	// A page the selector empties still says that there is more.
	filtered, err := list(t, storage, "", listOptions{limit: 1, labels: scanv1alpha1.LabelState + "!=pending"})
	r.NoError(err)
	r.Empty(names(t, filtered))
	r.Equal("1", continueOf(t, filtered))
}

func TestLabelSelectors(t *testing.T) {
	f := newFakeService(t)
	const kind, scanner, state = scanv1alpha1.LabelKind, scanv1alpha1.LabelScanner, scanv1alpha1.LabelState

	for _, tc := range []struct {
		name, resource, selector string
		// query is what the service is asked; nil when it is not asked at all.
		query url.Values
		want  []string
	}{
		{
			name: "an equality becomes a filter", resource: scanv1alpha1.ScanTasks, selector: state + "=failed",
			query: url.Values{"state": {"failed"}, "page_size": {"500"}}, want: []string{"101", "103"},
		},
		{
			name: "a negation is applied to the page", resource: scanv1alpha1.ScanTasks, selector: state + "!=failed",
			query: url.Values{"page_size": {"500"}}, want: []string{"100", "102"},
		},
		{
			name: "a set becomes a repeated filter", resource: scanv1alpha1.ScanTasks, selector: state + " in (pending,failed)",
			query: url.Values{"state": {"failed", "pending"}, "page_size": {"500"}}, want: []string{"100", "101", "103"},
		},
		{
			name: "a value the service does not know selects nothing", resource: scanv1alpha1.ScanTasks, selector: state + "=bogus",
			want: []string{},
		},
		{
			name: "several labels", resource: scanv1alpha1.ScanTasks, selector: kind + "=match," + scanner + "=trivy",
			query: url.Values{"kind": {"match"}, "scanner": {"trivy"}, "page_size": {"500"}}, want: []string{"101"},
		},
		{
			name: "the tasks without scanner", resource: scanv1alpha1.ScanTasks, selector: scanner + "=",
			query: url.Values{"page_size": {"500"}}, want: []string{"103"},
		},
		{
			name: "the service filters tasks by one kind", resource: scanv1alpha1.ScanTasks, selector: kind + " in (match,resolve)",
			query: url.Values{"page_size": {"500"}}, want: []string{"101", "102", "103"},
		},
		{
			name: "a label the objects do not carry", resource: scanv1alpha1.ScanTasks, selector: "team=a",
			query: url.Values{"page_size": {"500"}}, want: []string{},
		},
		{
			name: "operations by kind and states", resource: scanv1alpha1.Operations,
			selector: kind + "=rematch_wave," + state + " in (running,superseded)",
			query:    url.Values{"kind": {"rematch_wave"}, "state": {"running", "superseded"}, "page_size": {"500"}}, want: []string{"3", "2"},
		},
		{
			name: "an operation kind the service does not know", resource: scanv1alpha1.Operations, selector: kind + "=nonsense",
			want: []string{},
		},
		{
			name: "scanners carry no labels", resource: scanv1alpha1.Scanners, selector: state + "=failed",
			query: url.Values{}, want: []string{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			storage := storageOf(t, f, tc.resource, 0)
			f.taken()
			listed, err := list(t, storage, "", listOptions{labels: tc.selector})
			require.NoError(t, err)
			assert.Equal(t, tc.want, names(t, listed))
			requests := f.taken()
			if tc.query == nil {
				assert.Empty(t, requests)
				return
			}
			require.Len(t, requests, 1)
			assert.Equal(t, tc.query, requests[0].Query)
		})
	}
}

func TestFieldSelectors(t *testing.T) {
	f := newFakeService(t)

	for _, tc := range []struct {
		name, resource, namespace, selector string
		// requests are the paths the service is asked for.
		requests []string
		want     []string
	}{
		{
			name: "a task by name is a get", resource: scanv1alpha1.ScanTasks, selector: "metadata.name=101",
			requests: []string{"/api/v2/scan-tasks/101"}, want: []string{"101"},
		},
		{
			name: "a task that does not exist", resource: scanv1alpha1.ScanTasks, selector: "metadata.name=999",
			requests: []string{"/api/v2/scan-tasks/999"}, want: []string{},
		},
		{
			name: "a name no task has", resource: scanv1alpha1.ScanTasks, selector: "metadata.name=abc",
			want: []string{},
		},
		{
			name: "every task but one", resource: scanv1alpha1.ScanTasks, selector: "metadata.name!=101",
			requests: []string{"/api/v2/scan-tasks"}, want: []string{"100", "102", "103"},
		},
		{
			name: "a namespace on a cluster-scoped resource selects nothing", resource: scanv1alpha1.ScanTasks, selector: "metadata.namespace=team-a",
			requests: []string{"/api/v2/scan-tasks"}, want: []string{},
		},
		{
			name: "an operation by name", resource: scanv1alpha1.Operations, selector: "metadata.name=2",
			requests: []string{"/api/v2/operations/2"}, want: []string{"2"},
		},
		{
			name: "a scanner by name", resource: scanv1alpha1.Scanners, selector: "metadata.name=grype",
			requests: []string{"/api/v2/scanners"}, want: []string{"grype"},
		},
		{
			name: "a report by name in its namespace, without its findings", resource: scanv1alpha1.ResourceReports, namespace: "team-a",
			selector: "metadata.name=app.7", requests: []string{"/api/v2/resource-reports/prod.team-a.app/7"}, want: []string{"team-a/app.7"},
		},
		{
			name: "a report by name across namespaces is selected from the pages", resource: scanv1alpha1.ResourceReports,
			selector: "metadata.name=app.9", requests: []string{"/api/v2/resource-reports"}, want: []string{"team-b/app.9"},
		},
		{
			name: "a namespace across namespaces is the list of that namespace", resource: scanv1alpha1.ResourceReports,
			selector: "metadata.namespace=team-b", requests: []string{"/api/v2/resource-reports"}, want: []string{"team-b/app.9"},
		},
		{
			name: "another namespace than the one asked in", resource: scanv1alpha1.ResourceReports, namespace: "team-a",
			selector: "metadata.namespace=team-b", requests: []string{"/api/v2/resource-reports"}, want: []string{},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			storage := storageOf(t, f, tc.resource, 0)
			f.taken()
			listed, err := list(t, storage, tc.namespace, listOptions{fields: tc.selector})
			require.NoError(t, err)
			assert.Equal(t, tc.want, names(t, listed))
			var paths []string
			for _, request := range f.taken() {
				paths = append(paths, request.Path)
			}
			assert.Equal(t, tc.requests, paths)
		})
	}

	t.Run("the namespace of a selector is asked for by tenant", func(t *testing.T) {
		storage := storageOf(t, f, scanv1alpha1.ResourceReports, 0)
		f.taken()
		_, err := list(t, storage, "", listOptions{fields: "metadata.namespace=team-b"})
		require.NoError(t, err)
		assert.Equal(t, url.Values{"tenant": {"prod/team-b"}, "page_size": {"500"}}, f.taken()[0].Query)
	})

	t.Run("another field", func(t *testing.T) {
		storage := storageOf(t, f, scanv1alpha1.ScanTasks, 0)
		f.taken()
		_, err := list(t, storage, "", listOptions{fields: "status.state=failed"})
		assert.True(t, apierrors.IsBadRequest(err), "%v", err)
		assert.Empty(t, f.taken())
	})
}

func TestGetClusterScoped(t *testing.T) {
	f := newFakeService(t)
	get := func(t *testing.T, resource, name string) (runtime.Object, error) {
		t.Helper()
		return storageOf(t, f, resource, 0).Get(genericapirequest.WithNamespace(t.Context(), ""), name, &metav1.GetOptions{})
	}

	t.Run("scan task", func(t *testing.T) {
		r := require.New(t)
		obj, err := get(t, scanv1alpha1.ScanTasks, "102")
		r.NoError(err)
		task, ok := obj.(*scanv1alpha1.ScanTask)
		r.True(ok)
		r.Equal("102", task.Name)
		r.Empty(task.Namespace)
		r.Equal(map[string]string{
			scanv1alpha1.LabelKind: "match", scanv1alpha1.LabelScanner: "grype", scanv1alpha1.LabelState: "running",
		}, task.Labels)
		r.Equal("2026-11-30T09:00:00Z", task.CreationTimestamp.UTC().Format(time.RFC3339))
		status := task.Status
		r.Equal("match", status.Kind)
		r.Equal("grype", status.Scanner)
		r.Equal("running", status.State)
		r.Equal("binary", status.Mode)
		r.Equal("high", status.Priority)
		r.Equal("expansion", status.Cause)
		r.EqualValues(2, status.Attempts)
		r.Equal("dispatcher-1", status.LeaseOwner)
		r.NotNil(status.LeaseExpiresAt)
		r.Equal(&scanv1alpha1.TaskResource{
			ID: 7, Tenant: "prod/team-a", Component: "example.org/app", ComponentVersion: "1.2.0",
			Kind: "resource", Name: "img", Version: "1.2.0", Type: "ociImage",
		}, status.Resource)

		obj, err = get(t, scanv1alpha1.ScanTasks, "103")
		r.NoError(err)
		task, ok = obj.(*scanv1alpha1.ScanTask)
		r.True(ok)
		r.Empty(task.Status.Digest, "a resolve task has no digest")
		r.Empty(task.Labels[scanv1alpha1.LabelScanner])
		r.Equal("scanner failed", task.Status.LastError)
		r.Nil(task.Status.LeaseExpiresAt)

		f.taken()
		_, err = get(t, scanv1alpha1.ScanTasks, "999")
		r.True(apierrors.IsNotFound(err), "%v", err)
		r.Len(f.taken(), 1)
		_, err = get(t, scanv1alpha1.ScanTasks, "trivy-1")
		r.True(apierrors.IsNotFound(err), "%v", err)
		r.Empty(f.taken(), "a name that is no id is not asked for")
	})

	t.Run("scanner", func(t *testing.T) {
		r := require.New(t)
		obj, err := get(t, scanv1alpha1.Scanners, "grype")
		r.NoError(err)
		scanner, ok := obj.(*scanv1alpha1.Scanner)
		r.True(ok)
		r.Equal("grype", scanner.Name)
		r.Equal("http://grype-scanner:8080", scanner.Status.Endpoint)
		r.False(scanner.Status.Healthy)
		r.Equal("0.76.2", scanner.Status.Version)
		r.Equal([]string{"finding/vulnerability"}, scanner.Status.FindingTypes)
		r.EqualValues(20, scanner.Status.Pending)
		r.EqualValues(2, scanner.Status.Failed)
		r.Nil(scanner.Status.ChangeFeedCheckedAt)
		r.True(scanner.CreationTimestamp.IsZero())

		_, err = get(t, scanv1alpha1.Scanners, "clair")
		r.True(apierrors.IsNotFound(err), "%v", err)
	})

	t.Run("operation", func(t *testing.T) {
		r := require.New(t)
		obj, err := get(t, scanv1alpha1.Operations, "3")
		r.NoError(err)
		operation, ok := obj.(*scanv1alpha1.Operation)
		r.True(ok)
		r.Equal("3", operation.Name)
		r.Equal(map[string]string{scanv1alpha1.LabelKind: "rematch_wave", scanv1alpha1.LabelState: "running"}, operation.Labels)
		r.Equal("rematch_wave", operation.Status.Kind)
		r.Equal("trivy", operation.Status.Subject)
		r.EqualValues(120, operation.Status.Processed)
		r.Nil(operation.Status.Total)
		r.Nil(operation.Status.FinishedAt)
		r.Equal("system", operation.Status.Actor)

		_, err = get(t, scanv1alpha1.Operations, "9")
		r.True(apierrors.IsNotFound(err), "%v", err)
	})
}

// TestUpstreamErrors is the table of what a Kubernetes client is told when the service
// does not answer as expected.
func TestUpstreamErrors(t *testing.T) {
	f := newFakeService(t)
	tasks := storageOf(t, f, scanv1alpha1.ScanTasks, 0)

	for _, tc := range []struct {
		name          string
		status        int
		header        http.Header
		code, message string
		// is tells the kind of error a list and a get answer with.
		is func(error) bool
		// isGet, when set, is the kind of error of a get where it differs.
		isGet      func(error) bool
		retryAfter int32
		contains   string
	}{
		{
			name: "a request the service refuses", status: http.StatusBadRequest, code: "invalid_argument", message: "invalid page_token",
			is: apierrors.IsBadRequest, contains: "invalid page_token",
		},
		{
			// The service understood the request and refuses what it names. A reader
			// submitted no object that could be "invalid": it is told that its request
			// cannot be answered, with the code and the reason of the service.
			name: "a request the service understands and refuses", status: http.StatusUnprocessableEntity, code: "repository_not_allowed",
			message: "tenant prod/team-a may not read registry.example/secret",
			is:      apierrors.IsBadRequest, contains: "repository_not_allowed: tenant prod/team-a may not read registry.example/secret",
		},
		{
			name: "a 422 of a proxy", status: http.StatusUnprocessableEntity,
			is: apierrors.IsBadRequest, contains: "the Open Delivery Gear service refused the request",
		},
		{
			name: "the identity of the server is not known", status: http.StatusUnauthorized, code: "unauthenticated", message: "the token is expired",
			is: apierrors.IsInternalError, contains: "401 unauthenticated: the token is expired",
		},
		{
			name: "the identity of the server has no role", status: http.StatusForbidden, code: "permission_denied", message: "no role permits the operation",
			is: apierrors.IsInternalError, contains: "does not accept the identity of the aggregated API server (403 permission_denied",
		},
		{
			name: "not found", status: http.StatusNotFound, code: "not_found", message: "the task does not exist",
			is: apierrors.IsInternalError, isGet: apierrors.IsNotFound,
		},
		{
			name: "busy", status: http.StatusTooManyRequests, header: http.Header{"Retry-After": {"7"}}, code: "busy", message: "too many requests",
			is: apierrors.IsTooManyRequests, retryAfter: 7,
		},
		{
			name: "busy without saying for how long", status: http.StatusTooManyRequests, code: "busy", message: "too many requests",
			is: apierrors.IsTooManyRequests, retryAfter: defaultRetryAfter,
		},
		{
			name: "busy for longer than a client is made to wait", status: http.StatusTooManyRequests, header: http.Header{"Retry-After": {"86400"}},
			code: "busy", message: "too many requests", is: apierrors.IsTooManyRequests, retryAfter: maxRetryAfter,
		},
		{
			name: "the service failed", status: http.StatusInternalServerError, code: "internal", message: "the database is not reachable",
			is: apierrors.IsServiceUnavailable, contains: "500 internal: the database is not reachable",
		},
		{
			name: "a proxy without the service behind it", status: http.StatusBadGateway,
			is: apierrors.IsServiceUnavailable, contains: "502 Bad Gateway",
		},
		{
			name: "the service is starting", status: http.StatusServiceUnavailable, header: http.Header{"Retry-After": {"3"}},
			is: apierrors.IsServiceUnavailable, retryAfter: 3,
		},
		{
			name: "an answer the contract does not have", status: http.StatusTeapot,
			is: apierrors.IsInternalError, contains: "418",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.answerWith(t, tc.status, tc.header, tc.code, tc.message)
			isGet := tc.is
			if tc.isGet != nil {
				isGet = tc.isGet
			}

			_, listErr := list(t, tasks, "", listOptions{})
			_, getErr := tasks.Get(genericapirequest.WithNamespace(t.Context(), ""), "101", &metav1.GetOptions{})
			require.Error(t, listErr)
			require.Error(t, getErr)
			assert.True(t, tc.is(listErr), "list: %v", listErr)
			assert.True(t, isGet(getErr), "get: %v", getErr)
			for _, err := range []error{listErr, getErr} {
				assert.NotContains(t, err.Error(), serverIdentity)
				assert.NotContains(t, err.Error(), "Bearer")
				if isGet(err) && !tc.is(err) {
					continue
				}
				if tc.contains != "" {
					require.ErrorContains(t, err, tc.contains)
				}
				seconds, _ := apierrors.SuggestsClientDelay(err)
				assert.EqualValues(t, tc.retryAfter, seconds)
			}
		})
	}

	t.Run("a failing service is asked again before a client is told", func(t *testing.T) {
		// The client of the contract repeats a request the service fails, as its HTTP
		// configuration says (five times by default, with pauses of up to 3 s). What a
		// Kubernetes client is told is made of the last answer.
		f.answerWith(t, http.StatusServiceUnavailable, nil, "", "")
		patient, err := newStorage(Options{
			Client: f.clientWith(t, "retry: {maxRetries: 2, minWait: 1ms, maxWait: 5ms}",
				staticCredentials{identityv1.CredentialBearerToken: serverIdentity}),
			ClusterID: testCluster,
		})
		require.NoError(t, err)
		scanners, ok := patient[scanv1alpha1.Scanners].(*Storage)
		require.True(t, ok)
		f.taken()
		_, err = list(t, scanners, "", listOptions{})
		assert.True(t, apierrors.IsServiceUnavailable(err), "%v", err)
		assert.Len(t, f.taken(), 3)
	})

	t.Run("the server has no identity the service knows", func(t *testing.T) {
		// A client without credentials: the fake answers 401 as the service does.
		all, err := newStorage(Options{Client: f.anonymousClient(t), ClusterID: testCluster})
		require.NoError(t, err)
		scanners, ok := all[scanv1alpha1.Scanners].(*Storage)
		require.True(t, ok)
		_, err = list(t, scanners, "", listOptions{})
		assert.True(t, apierrors.IsInternalError(err), "%v", err)
		assert.ErrorContains(t, err, "401 unauthenticated")
	})

	t.Run("the service does not answer in time", func(t *testing.T) {
		release := make(chan struct{})
		f.setOverride(func(_ http.ResponseWriter, r *http.Request) bool {
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return true
		})
		t.Cleanup(func() {
			close(release)
			f.setOverride(nil)
		})
		slow := storageOf(t, f, scanv1alpha1.Operations, 50*time.Millisecond)
		_, err := list(t, slow, "", listOptions{})
		assert.True(t, apierrors.IsTimeout(err), "%v", err)
		_, err = slow.Get(genericapirequest.WithNamespace(t.Context(), ""), "1", &metav1.GetOptions{})
		assert.True(t, apierrors.IsTimeout(err), "%v", err)
	})

	t.Run("the service cannot be reached", func(t *testing.T) {
		gone := newFakeService(t)
		storage := storageOf(t, gone, scanv1alpha1.ResourceReports, 0)
		address := gone.server.URL
		gone.server.Close()

		_, err := list(t, storage, "team-a", listOptions{})
		require.True(t, apierrors.IsServiceUnavailable(err), "%v", err)
		assert.NotContains(t, err.Error(), address[len("http://"):], "addresses of the process are logged, not answered")
		_, err = storage.Get(genericapirequest.WithNamespace(t.Context(), "team-a"), "app.7", &metav1.GetOptions{})
		assert.True(t, apierrors.IsServiceUnavailable(err), "%v", err)
	})
}

func TestTables(t *testing.T) {
	f := newFakeService(t)
	headers := func(table *metav1.Table) (all, wide []string) {
		for _, column := range table.ColumnDefinitions {
			all = append(all, column.Name)
			if column.Priority > 0 {
				wide = append(wide, column.Name)
			}
		}
		return all, wide
	}
	// How long ago something was depends on the day the test runs.
	ago := regexp.MustCompile(`^\d+[smhdy]`)

	for _, tc := range []struct {
		resource, namespace string
		columns, wide       []string
		row                 []any
		// ages are the columns that hold how long ago something was.
		ages []int
	}{
		{
			resource: scanv1alpha1.ResourceReports, namespace: "team-a",
			columns: []string{"Name", "Component", "Version", "Resource", "Worst", "Open", "Due", "Pending", "Last Scan", "Reason"},
			wide:    []string{"Reason"},
			row:     []any{"app.7", "example.org/app", "1.2.0", "img", "CRITICAL", int64(3), "2026-12-29", int64(1), nil, "grype: scanner failed"},
			ages:    []int{8},
		},
		{
			resource: scanv1alpha1.ScanTasks,
			columns:  []string{"Name", "Kind", "Scanner", "State", "Priority", "Attempts", "Age", "Digest", "Lease Owner", "Error"},
			wide:     []string{"Digest", "Lease Owner", "Error"},
			row: []any{
				"100", "content", "trivy", "pending", "high", int64(2), nil,
				"sha256:1111111111111111111111111111111111111111111111111111111111111111", "", "",
			},
			ages: []int{6},
		},
		{
			resource: scanv1alpha1.Scanners,
			columns:  []string{"Name", "Healthy", "Version", "DB Updated", "Pending", "Running", "Waiting", "Failed"},
			row:      []any{"trivy", true, "0.76.2", nil, int64(10), int64(1), int64(0), int64(2)},
			ages:     []int{3},
		},
		{
			resource: scanv1alpha1.Operations,
			columns:  []string{"Name", "Kind", "Subject", "State", "Progress", "Started", "Finished"},
			row:      []any{"3", "rematch_wave", "trivy", "running", "120", nil, nil},
			ages:     []int{5},
		},
	} {
		t.Run(tc.resource, func(t *testing.T) {
			r := require.New(t)
			storage := storageOf(t, f, tc.resource, 0)
			listed, err := list(t, storage, tc.namespace, listOptions{limit: 1})
			r.NoError(err)
			table, err := storage.ConvertToTable(t.Context(), listed, &metav1.TableOptions{})
			r.NoError(err)

			columns, wide := headers(table)
			r.Equal(tc.columns, columns)
			r.Equal(tc.wide, wide)
			r.Equal(continueOf(t, listed), table.Continue)
			r.Len(table.Rows, 1)
			cells := table.Rows[0].Cells
			r.Len(cells, len(tc.columns))
			for _, column := range tc.ages {
				r.Regexp(ago, cells[column], "column %s", tc.columns[column])
				cells[column] = nil
			}
			r.Equal(tc.row, cells)
			r.NotNil(table.Rows[0].Object.Object)

			// A single object is a table of one row; without headers when asked so.
			items, err := meta.ExtractList(listed)
			r.NoError(err)
			single, err := storage.ConvertToTable(t.Context(), items[0], &metav1.TableOptions{NoHeaders: true})
			r.NoError(err)
			r.Len(single.Rows, 1)
			r.Empty(single.ColumnDefinitions)
		})
	}

	t.Run("what is not known is no cell", func(t *testing.T) {
		operations := storageOf(t, f, scanv1alpha1.Operations, 0)
		listed, err := list(t, operations, "", listOptions{labels: scanv1alpha1.LabelState + "=succeeded"})
		require.NoError(t, err)
		table, err := operations.ConvertToTable(t.Context(), listed, nil)
		require.NoError(t, err)
		assert.Equal(t, "120/120", table.Rows[0].Cells[4])

		running, err := list(t, operations, "", listOptions{labels: scanv1alpha1.LabelState + "=running"})
		require.NoError(t, err)
		table, err = operations.ConvertToTable(t.Context(), running, nil)
		require.NoError(t, err)
		assert.Nil(t, table.Rows[0].Cells[6], "an operation that has not finished")
	})
}

func TestObjectUID(t *testing.T) {
	uid := string(objectUID("resourcereports", "team-a", "app.7"))
	assert.Regexp(t, `^[0-9a-f]{8}-[0-9a-f]{4}-8[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`, uid, "a UUID of version 8")
	assert.Equal(t, uid, string(objectUID("resourcereports", "team-a", "app.7")), "the same in every answer")
	assert.NotEqual(t, uid, string(objectUID("resourcereports", "team-b", "app.7")))
	assert.NotEqual(t, uid, string(objectUID("scantasks", "", "7")))
}

func TestNewStorageRequiresClientAndCluster(t *testing.T) {
	f := newFakeService(t)
	_, err := newStorage(Options{ClusterID: testCluster})
	require.ErrorContains(t, err, "client")
	_, err = newStorage(Options{Client: f.client(t)})
	require.ErrorContains(t, err, "cluster id")
}
