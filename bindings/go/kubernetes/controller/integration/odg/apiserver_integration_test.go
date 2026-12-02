package odg_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json/v2"
	"io"
	"net"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/apiserver/pkg/authentication/request/anonymous"
	"k8s.io/apiserver/pkg/authentication/request/bearertoken"
	"k8s.io/apiserver/pkg/authentication/request/union"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizer"
	"k8s.io/client-go/dynamic"
	restclient "k8s.io/client-go/rest"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	scanv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/scan/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/apiclient"
	clientv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/client/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odgapiserver"
	"ocm.software/open-component-model/bindings/go/scan"
)

// The tests of the aggregated API server against the service itself: the service runs
// with the api role (the harness of the tests of /api/v2), the aggregated API server
// reads from it through the client the odg-apiserver binary builds, and a Kubernetes
// client reads from the aggregated API server. What a kube-apiserver does in between
// (authenticating the user, forwarding the request) is done by an authenticator and an
// authorizer of the test.

const (
	// aggCluster is the cluster id of the cluster of the test.
	aggCluster = "kind"
	// aggIdentity is the principal the aggregated API server calls the service as: a
	// reader of the tenants of its cluster and of what belongs to no tenant.
	aggIdentity = "odg-apiserver"

	// aggViewer may read the resource reports of the namespaces team-a and team-b.
	aggViewer = "viewer-of-two-namespaces"
	// aggOperator may read everything.
	aggOperator = "operator-of-the-service"
)

// aggServer is a running aggregated API server.
type aggServer struct {
	base string
	ca   []byte
}

// aggAs adds the header that names the principal of a request to the service.
type aggAs struct {
	principal string
	next      http.RoundTripper
}

func (a aggAs) RoundTrip(request *http.Request) (*http.Response, error) {
	request = request.Clone(request.Context())
	request.Header.Set(apiPrincipalHeader, a.principal)
	return a.next.RoundTrip(request)
}

// aggStart runs the aggregated API server of the cluster of the test on the service.
func aggStart(t *testing.T, env *apiEnv) aggServer {
	t.Helper()
	env.as(aggIdentity, "reader:"+aggCluster+"/.*", "reader:")
	client, err := apiclient.New(t.Context(), &clientv1alpha1.Config{Endpoint: env.service.URL, ClusterID: aggCluster}, nil, nil,
		"ocm-"+odgapiserver.Name, apiclient.WithTransportWrapper(func(next http.RoundTripper) http.RoundTripper {
			return aggAs{principal: aggIdentity, next: next}
		}))
	require.NoError(t, err)

	authentication := union.New(
		bearertoken.New(authenticator.TokenFunc(func(_ context.Context, token string) (*authenticator.Response, bool, error) {
			if token != aggViewer && token != aggOperator {
				return nil, false, nil
			}
			return &authenticator.Response{User: &user.DefaultInfo{Name: token, Groups: []string{user.AllAuthenticated}}}, true, nil
		})),
		anonymous.NewAuthenticator(nil),
	)
	// What RBAC decides in a cluster: the viewer was given the viewer role in two
	// namespaces, the operator reads everything.
	authorization := authorizer.AuthorizerFunc(func(_ context.Context, a authorizer.Attributes) (authorizer.Decision, string, error) {
		name := a.GetUser().GetName()
		switch {
		case !a.IsResourceRequest() && (name == aggViewer || name == aggOperator || a.GetPath() == "/readyz"):
			return authorizer.DecisionAllow, "", nil
		case name == aggOperator:
			return authorizer.DecisionAllow, "", nil
		case name == aggViewer && a.GetResource() == scanv1alpha1.ResourceReports &&
			(a.GetNamespace() == "team-a" || a.GetNamespace() == "team-b"):
			return authorizer.DecisionAllow, "", nil
		}
		return authorizer.DecisionNoOpinion, "not allowed in the cluster of the test", nil
	})

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server, err := odgapiserver.New(odgapiserver.Options{
		Client: client, ClusterID: aggCluster, Listener: listener, Authenticator: authentication, Authorizer: authorization,
	})
	require.NoError(t, err)
	certificate, _ := server.SecureServingInfo.Cert.CurrentCertKeyContent()
	started := aggServer{base: "https://" + listener.Addr().String(), ca: certificate}

	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	done := make(chan error, 1)
	go func() { done <- server.PrepareRun().RunWithContext(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			assert.NoError(t, err)
		case <-time.After(wait):
			t.Error("the aggregated API server did not stop")
		}
	})
	require.Eventually(t, func() bool {
		status, _ := started.aggGet(t, "", "/readyz", "")
		return status == http.StatusOK
	}, wait, 50*time.Millisecond)
	return started
}

// aggClient returns a Kubernetes client of the aggregated API server for a user.
func (s aggServer) aggClient(t *testing.T, user string) dynamic.Interface {
	t.Helper()
	client, err := dynamic.NewForConfig(&restclient.Config{
		Host: s.base, BearerToken: user, TLSClientConfig: restclient.TLSClientConfig{CAData: s.ca},
	})
	require.NoError(t, err)
	return client
}

// aggGet reads a path as a user; accept is the Accept header, or empty.
func (s aggServer) aggGet(t *testing.T, user, path, accept string) (int, []byte) {
	t.Helper()
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(s.ca))
	client := &http.Client{Timeout: wait, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}
	defer client.CloseIdleConnections()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, s.base+path, nil)
	require.NoError(t, err)
	if user != "" {
		request.Header.Set("Authorization", "Bearer "+user)
	}
	if accept != "" {
		request.Header.Set("Accept", accept)
	}
	response, err := client.Do(request)
	if err != nil {
		// Not listening yet.
		return 0, nil
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response.StatusCode, body
}

// aggNames returns the names of the items of a list.
func aggNames(list *unstructured.UnstructuredList) []string {
	names := make([]string, 0, len(list.Items))
	for i := range list.Items {
		names = append(names, list.Items[i].GetName())
	}
	return names
}

// Test_Integration_AggregatedAPI reads what the service knows the way kubectl does: a
// scan policy of a namespace of the cluster with one scanned resource and a finding is
// one resource report in that namespace, with the finding on a get, and nothing in
// another namespace; scanners, the queue and operations are listed for the cluster.
func Test_Integration_AggregatedAPI(t *testing.T) {
	env := startAPI(t)
	ctx := t.Context()

	// What a ScanPolicy "app" in namespace team-a of this cluster is mirrored as, with
	// one resource, scanned, with one critical finding.
	const policy = aggCluster + ".team-a.app"
	env.putPolicy(policy, aggCluster+"/team-a", "example.org/app", odgv2.Origin{Cluster: aggCluster, Namespace: "team-a", Name: "app"})
	resource := apiResource("example.org/app", "1.0.0", "img", "1.0.0", 1)
	ids := env.expand(policy, "", resource)
	env.commit("trivy", 1, store.ScanKindContent, env.apiReport(scan.PlatformResult{
		Platform: "linux/amd64", Vulnerabilities: []scan.VulnerabilityFinding{apiVulnerability("CVE-2024-0001", 9.8)},
	}))
	// Another cluster mirrors a policy of the same name in a namespace of the same
	// name, for the same resource: its usage, and its report, are its own.
	env.putPolicy("other.team-a.app", "other/team-a", "example.org/app", odgv2.Origin{Cluster: "other", Namespace: "team-a", Name: "app"})
	env.expand("other.team-a.app", "", resource)
	// A scan that was asked for and waits in the queue: nothing dispatches in this test.
	triggered, err := env.admin.TriggerScansWithResponse(ctx, odgv2.TriggerScansRequest{ResourceIds: ids})
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, triggered.StatusCode(), "%s", triggered.Body)
	require.Len(t, triggered.JSON201.Tasks, 1)
	task := triggered.JSON201.Tasks[0]

	server := aggStart(t, env)
	viewer, operator := server.aggClient(t, aggViewer), server.aggClient(t, aggOperator)
	reports := scanv1alpha1.SchemeGroupVersion.WithResource(scanv1alpha1.ResourceReports)
	reportName := "app." + strconv.FormatInt(ids[0], 10)

	t.Run("the namespace of the policy has one report, with counts", func(t *testing.T) {
		r := require.New(t)
		list, err := viewer.Resource(reports).Namespace("team-a").List(ctx, metav1.ListOptions{})
		r.NoError(err)
		r.Equal([]string{reportName}, aggNames(list))
		report := list.Items[0]
		r.Equal("team-a", report.GetNamespace())
		r.Equal(map[string]string{scanv1alpha1.LabelPolicy: "app"}, report.GetLabels())

		status, found, err := unstructured.NestedMap(report.Object, "status")
		r.NoError(err)
		r.True(found)
		r.Equal("app", status["policy"])
		r.Equal(policy, status["policyID"])
		r.Equal(ids[0], status["resourceID"])
		r.Equal("example.org/app", status["component"])
		r.Equal("1.0.0", status["version"])
		r.Equal(apiDigest(1), status["digest"])
		r.EqualValues(1, status["open"])
		r.Equal("CRITICAL", status["worstSeverity"])
		r.NotEmpty(status["earliestDueDate"])
		r.NotContains(status, "findings", "a list carries no findings")

		scans, _, err := unstructured.NestedSlice(report.Object, "status", "lastScans")
		r.NoError(err)
		r.Len(scans, 1)
		lastScan, ok := scans[0].(map[string]any)
		r.True(ok)
		r.Equal("trivy", lastScan["scanner"])
		r.Equal("succeeded", lastScan["status"])
		r.Equal([]any{"linux/amd64"}, lastScan["platforms"])

		summary, _, err := unstructured.NestedSlice(report.Object, "status", "summary")
		r.NoError(err)
		r.Equal([]any{map[string]any{"type": "finding/vulnerability", "datasource": "trivy", "severity": "CRITICAL", "open": int64(1)}}, summary)

		tasks, _, err := unstructured.NestedSlice(report.Object, "status", "tasks")
		r.NoError(err)
		r.Len(tasks, 1, "the scan that was asked for")
	})

	t.Run("a get of the report has its findings", func(t *testing.T) {
		r := require.New(t)
		report, err := viewer.Resource(reports).Namespace("team-a").Get(ctx, reportName, metav1.GetOptions{})
		r.NoError(err)
		findings, _, err := unstructured.NestedSlice(report.Object, "status", "findings")
		r.NoError(err)
		r.Len(findings, 1)
		finding, ok := findings[0].(map[string]any)
		r.True(ok)
		r.Equal("finding/vulnerability", finding["type"])
		r.Equal("trivy", finding["datasource"])
		r.Equal("openssl|1.1.1|CVE-2024-0001", finding["key"])
		r.Equal("CRITICAL", finding["severity"])
		r.Equal("CRITICAL", finding["effectiveSeverity"])
		r.Equal([]any{"linux/amd64"}, finding["platforms"])
		r.NotEmpty(finding["discoveredAt"])
		r.NotEmpty(finding["dueDate"])
		truncated, _, _ := unstructured.NestedBool(report.Object, "status", "findingsTruncated")
		r.False(truncated)

		_, err = viewer.Resource(reports).Namespace("team-a").Get(ctx, "app.987654321", metav1.GetOptions{})
		r.True(apierrors.IsNotFound(err), "%v", err)
	})

	t.Run("another namespace has nothing of it", func(t *testing.T) {
		r := require.New(t)
		list, err := viewer.Resource(reports).Namespace("team-b").List(ctx, metav1.ListOptions{})
		r.NoError(err)
		r.Empty(list.Items)
		_, err = viewer.Resource(reports).Namespace("team-b").Get(ctx, reportName, metav1.GetOptions{})
		r.True(apierrors.IsNotFound(err), "%v", err)

		// A namespace the user was given nothing in, and the cluster as a whole.
		_, err = viewer.Resource(reports).Namespace("team-c").List(ctx, metav1.ListOptions{})
		r.True(apierrors.IsForbidden(err), "%v", err)
		_, err = viewer.Resource(reports).List(ctx, metav1.ListOptions{})
		r.True(apierrors.IsForbidden(err), "%v", err)
	})

	t.Run("all namespaces are those of this cluster", func(t *testing.T) {
		r := require.New(t)
		list, err := operator.Resource(reports).List(ctx, metav1.ListOptions{})
		r.NoError(err)
		r.Equal([]string{reportName}, aggNames(list), "the report of the other cluster is not one of this cluster")
		r.Equal("team-a", list.Items[0].GetNamespace())
	})

	t.Run("kubectl prints the report as a table", func(t *testing.T) {
		r := require.New(t)
		status, body := server.aggGet(t, aggViewer,
			"/apis/"+scanv1alpha1.GroupName+"/"+scanv1alpha1.Version+"/namespaces/team-a/resourcereports",
			"application/json;as=Table;v=v1;g=meta.k8s.io,application/json")
		r.Equal(http.StatusOK, status, string(body))
		var table struct {
			Rows []struct {
				Cells []any `json:"cells"`
			} `json:"rows"`
		}
		r.NoError(json.Unmarshal(body, &table))
		r.Len(table.Rows, 1)
		r.Equal([]any{reportName, "example.org/app", "1.0.0", "img", "CRITICAL", float64(1)}, table.Rows[0].Cells[:6])
		r.EqualValues(1, table.Rows[0].Cells[7], "one task is pending")
	})

	t.Run("scanners, the queue and operations are listed for the cluster", func(t *testing.T) {
		r := require.New(t)
		version := scanv1alpha1.SchemeGroupVersion

		scanners, err := operator.Resource(version.WithResource(scanv1alpha1.Scanners)).List(ctx, metav1.ListOptions{})
		r.NoError(err)
		r.Equal([]string{"trivy"}, aggNames(scanners))
		pending, _, err := unstructured.NestedInt64(scanners.Items[0].Object, "status", "pending")
		r.NoError(err)
		r.EqualValues(1, pending)

		taskName := strconv.FormatInt(task.ID, 10)
		tasks, err := operator.Resource(version.WithResource(scanv1alpha1.ScanTasks)).List(ctx, metav1.ListOptions{})
		r.NoError(err)
		r.Equal([]string{taskName}, aggNames(tasks))
		queued, err := operator.Resource(version.WithResource(scanv1alpha1.ScanTasks)).Get(ctx, taskName, metav1.GetOptions{})
		r.NoError(err)
		status, _, err := unstructured.NestedMap(queued.Object, "status")
		r.NoError(err)
		r.Equal(string(task.Kind), status["kind"])
		r.Equal("trivy", status["scanner"])
		r.Equal("pending", status["state"])
		r.Equal(apiDigest(1), status["digest"])
		// The task of the artifact names the usage of this cluster: the server sees no other.
		usage, ok := status["resource"].(map[string]any)
		r.True(ok)
		r.Equal(aggCluster+"/team-a", usage["tenant"])
		r.Equal(ids[0], usage["id"])
		r.Equal(map[string]string{
			scanv1alpha1.LabelKind: string(task.Kind), scanv1alpha1.LabelScanner: "trivy", scanv1alpha1.LabelState: "pending",
		}, queued.GetLabels())

		selected, err := operator.Resource(version.WithResource(scanv1alpha1.ScanTasks)).List(ctx, metav1.ListOptions{
			LabelSelector: scanv1alpha1.LabelState + "=failed",
		})
		r.NoError(err)
		r.Empty(selected.Items)

		// What the service lists as its operations, the aggregated API lists: the
		// activation of the triage policy at the first start of the service.
		known, err := env.admin.ListOperationsWithResponse(ctx, &odgv2.ListOperationsParams{})
		r.NoError(err)
		r.Equal(http.StatusOK, known.StatusCode(), "%s", known.Body)
		r.NotEmpty(known.JSON200.Operations)
		want := make([]string, 0, len(known.JSON200.Operations))
		for _, operation := range known.JSON200.Operations {
			want = append(want, strconv.FormatInt(operation.ID, 10))
		}
		operations, err := operator.Resource(version.WithResource(scanv1alpha1.Operations)).List(ctx, metav1.ListOptions{})
		r.NoError(err)
		r.Equal(want, aggNames(operations))
		kind, _, err := unstructured.NestedString(operations.Items[len(operations.Items)-1].Object, "status", "kind")
		r.NoError(err)
		r.Equal(string(odgv2.OperationKindTriagePolicyActivation), kind)

		// None of it is for a user of a namespace.
		_, err = viewer.Resource(version.WithResource(scanv1alpha1.ScanTasks)).List(ctx, metav1.ListOptions{})
		r.True(apierrors.IsForbidden(err), "%v", err)
	})
}
