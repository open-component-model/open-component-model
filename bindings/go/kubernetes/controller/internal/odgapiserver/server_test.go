package odgapiserver

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json/v2"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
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
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	restclient "k8s.io/client-go/rest"

	scanv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/scan/v1alpha1"
)

// The users of the test cluster, by the bearer token they present.
const (
	// alice may list resourcereports in namespace team-a, and nothing else.
	aliceToken = "alice-of-team-a"
	// admin may do everything.
	adminToken = "cluster-admin"
)

// fixture is a running aggregated API server that reads from a fake service.
type fixture struct {
	base    string
	ca      []byte
	service *fakeService
}

func (f fixture) config(token string) *restclient.Config {
	return &restclient.Config{Host: f.base, BearerToken: token, TLSClientConfig: restclient.TLSClientConfig{CAData: f.ca}}
}

// do sends a request as a Kubernetes client would; an empty token is no credential.
func (f fixture) do(t *testing.T, method, path, token, accept string) (*http.Response, []byte) {
	t.Helper()
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM(f.ca))
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}
	t.Cleanup(client.CloseIdleConnections)

	var body io.Reader
	if method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch {
		body = strings.NewReader(`{"apiVersion":"scan.delivery.ocm.software/v1alpha1","kind":"ScanTask","metadata":{"name":"100"}}`)
	}
	request, err := http.NewRequestWithContext(t.Context(), method, f.base+path, body)
	require.NoError(t, err)
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if accept != "" {
		request.Header.Set("Accept", accept)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := client.Do(request)
	require.NoError(t, err)
	defer func() { _ = response.Body.Close() }()
	content, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	return response, content
}

// start runs the server with the authentication and authorization of a test cluster in
// place of the delegation to a kube-apiserver.
func start(t *testing.T, kube kubernetes.Interface) fixture {
	t.Helper()
	service := newFakeService(t)

	users := map[string]string{aliceToken: "alice", adminToken: "admin"}
	// The overrides replace the whole delegating chain, the anonymous user included.
	authentication := union.New(
		bearertoken.New(authenticator.TokenFunc(func(_ context.Context, token string) (*authenticator.Response, bool, error) {
			name, known := users[token]
			if !known {
				return nil, false, nil
			}
			return &authenticator.Response{User: &user.DefaultInfo{Name: name, Groups: []string{user.AllAuthenticated}}}, true, nil
		})),
		anonymous.NewAuthenticator(nil),
	)
	authorization := authorizer.AuthorizerFunc(func(_ context.Context, a authorizer.Attributes) (authorizer.Decision, string, error) {
		switch {
		case !a.IsResourceRequest() && slices.Contains([]string{"/healthz", "/readyz", "/livez"}, a.GetPath()):
			// What the delegating authorizer always allows.
			return authorizer.DecisionAllow, "", nil
		case a.GetUser().GetName() == "admin":
			return authorizer.DecisionAllow, "", nil
		case a.GetUser().GetName() == "alice" && !a.IsResourceRequest():
			// Discovery, as system:discovery grants it in a cluster.
			return authorizer.DecisionAllow, "", nil
		case a.GetUser().GetName() == "alice" && a.GetVerb() == "list" && a.GetAPIGroup() == scanv1alpha1.GroupName &&
			a.GetResource() == scanv1alpha1.ResourceReports && a.GetNamespace() == "team-a":
			return authorizer.DecisionAllow, "", nil
		}
		return authorizer.DecisionNoOpinion, "not allowed in the test cluster", nil
	})

	// The serving options cannot ask for port 0.
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server, err := New(Options{
		Client:        service.client(t),
		ClusterID:     testCluster,
		Listener:      listener,
		KubeClient:    kube,
		Authenticator: authentication,
		Authorizer:    authorization,
	})
	require.NoError(t, err)
	certificate, _ := server.SecureServingInfo.Cert.CurrentCertKeyContent()
	f := fixture{base: "https://" + listener.Addr().String(), ca: certificate, service: service}

	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	done := make(chan error, 1)
	go func() { done <- server.PrepareRun().RunWithContext(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			assert.NoError(t, err)
		case <-time.After(time.Minute):
			t.Error("the server did not stop")
		}
	})
	require.Eventually(t, func() bool {
		response, _ := f.do(t, http.MethodGet, "/readyz", "", "")
		return response.StatusCode == http.StatusOK
	}, time.Minute, 50*time.Millisecond)
	return f
}

// table is what a Kubernetes client reads of a table.
type table struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Continue string `json:"continue"`
	} `json:"metadata"`
	ColumnDefinitions []struct {
		Name     string `json:"name"`
		Priority int    `json:"priority"`
	} `json:"columnDefinitions"`
	Rows []struct {
		Cells  []any `json:"cells"`
		Object struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"metadata"`
		} `json:"object"`
	} `json:"rows"`
}

func (tb table) columns() []string {
	columns := make([]string, 0, len(tb.ColumnDefinitions))
	for _, column := range tb.ColumnDefinitions {
		columns = append(columns, column.Name)
	}
	return columns
}

// status is what a Kubernetes client reads of an error.
type status struct {
	Kind    string `json:"kind"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
	Code    int    `json:"code"`
}

func itemNames(list *unstructured.UnstructuredList) []string {
	result := make([]string, 0, len(list.Items))
	for i := range list.Items {
		result = append(result, list.Items[i].GetName())
	}
	return result
}

func TestServer(t *testing.T) {
	for name, kube := range map[string]kubernetes.Interface{
		// The server reads the UID of the cluster from its kube-system namespace.
		"with a kube client":    fake.NewClientset(kubeSystem(testClusterUID)),
		"without a kube client": nil,
	} {
		t.Run(name, func(t *testing.T) {
			exercise(t, start(t, kube))
		})
	}
}

func exercise(t *testing.T, f fixture) {
	t.Helper()
	const base = "/apis/" + scanv1alpha1.GroupName + "/" + scanv1alpha1.Version
	version := scanv1alpha1.SchemeGroupVersion
	reports := version.WithResource(scanv1alpha1.ResourceReports)
	tasks := version.WithResource(scanv1alpha1.ScanTasks)
	scanners := version.WithResource(scanv1alpha1.Scanners)
	operations := version.WithResource(scanv1alpha1.Operations)

	alice, err := dynamic.NewForConfig(f.config(aliceToken))
	require.NoError(t, err)
	admin, err := dynamic.NewForConfig(f.config(adminToken))
	require.NoError(t, err)

	t.Run("health needs no credentials, the API does", func(t *testing.T) {
		for _, path := range []string{"/readyz", "/livez", "/healthz"} {
			response, body := f.do(t, http.MethodGet, path, "", "")
			assert.Equal(t, http.StatusOK, response.StatusCode, "%s: %s", path, body)
		}
		response, _ := f.do(t, http.MethodGet, base, "", "")
		assert.Equal(t, http.StatusForbidden, response.StatusCode, "discovery without credentials")
		// A token nobody has is no credential: the caller is anonymous, as without one.
		response, _ = f.do(t, http.MethodGet, base+"/scantasks", "a-token-nobody-has", "")
		assert.Equal(t, http.StatusForbidden, response.StatusCode)
		response, _ = f.do(t, http.MethodGet, "/debug/pprof/", adminToken, "")
		assert.Equal(t, http.StatusNotFound, response.StatusCode, "the API port serves no profiles")
	})

	t.Run("discovery advertises exactly get and list", func(t *testing.T) {
		r := require.New(t)
		client, err := discovery.NewDiscoveryClientForConfig(f.config(aliceToken))
		r.NoError(err)
		list, err := client.ServerResourcesForGroupVersion(version.String())
		r.NoError(err)

		type resource struct {
			Kind, Singular string
			Namespaced     bool
			Verbs          []string
		}
		got := map[string]resource{}
		for _, r := range list.APIResources {
			got[r.Name] = resource{Kind: r.Kind, Singular: r.SingularName, Namespaced: r.Namespaced, Verbs: r.Verbs}
		}
		verbs := []string{"get", "list"}
		r.Equal(map[string]resource{
			"resourcereports": {Kind: "ResourceReport", Singular: "resourcereport", Namespaced: true, Verbs: verbs},
			"scantasks":       {Kind: "ScanTask", Singular: "scantask", Verbs: verbs},
			"scanners":        {Kind: "Scanner", Singular: "scanner", Verbs: verbs},
			"operations":      {Kind: "Operation", Singular: "operation", Verbs: verbs},
		}, got)

		groups, err := client.ServerGroups()
		r.NoError(err)
		r.Len(groups.Groups, 1)
		r.Equal(version.String(), groups.Groups[0].PreferredVersion.GroupVersion)

		// Aggregated discovery, which the kube-aggregator and kubectl ask for first.
		response, body := f.do(t, http.MethodGet, "/apis", aliceToken, "application/json;g=apidiscovery.k8s.io;v=v2;as=APIGroupDiscoveryList")
		r.Equal(http.StatusOK, response.StatusCode)
		r.Contains(string(body), `"APIGroupDiscoveryList"`)
		r.Equal(4, strings.Count(string(body), `"verbs":["get","list"]`), string(body))
	})

	t.Run("who may list in a namespace reads the reports of its tenant", func(t *testing.T) {
		r := require.New(t)
		f.service.taken()
		list, err := alice.Resource(reports).Namespace("team-a").List(t.Context(), metav1.ListOptions{})
		r.NoError(err)
		r.Equal([]string{"app.7", "web.frontend.8"}, itemNames(list))
		r.Equal("ResourceReportList", list.GetKind())
		r.Equal(version.String(), list.GetAPIVersion())
		r.Empty(list.GetResourceVersion())
		r.Equal("team-a", list.Items[0].GetNamespace())
		r.Equal("ResourceReport", list.Items[0].GetKind())
		open, _, err := unstructured.NestedInt64(list.Items[0].Object, "status", "open")
		r.NoError(err)
		r.EqualValues(3, open)
		_, hasFindings, _ := unstructured.NestedSlice(list.Items[0].Object, "status", "findings")
		r.False(hasFindings)
		r.Equal(url.Values{"tenant": {"prod/team-a"}, "page_size": {"500"}}, f.service.taken()[0].Query)

		// Everything else is refused before the service is asked.
		_, err = alice.Resource(reports).Namespace("team-b").List(t.Context(), metav1.ListOptions{})
		r.True(apierrors.IsForbidden(err), "another namespace: %v", err)
		_, err = alice.Resource(reports).List(t.Context(), metav1.ListOptions{})
		r.True(apierrors.IsForbidden(err), "all namespaces: %v", err)
		_, err = alice.Resource(reports).Namespace("team-a").Get(t.Context(), "app.7", metav1.GetOptions{})
		r.True(apierrors.IsForbidden(err), "get: %v", err)
		_, err = alice.Resource(tasks).List(t.Context(), metav1.ListOptions{})
		r.True(apierrors.IsForbidden(err), "the queue: %v", err)
		r.Empty(f.service.taken())
	})

	t.Run("get", func(t *testing.T) {
		r := require.New(t)
		report, err := admin.Resource(reports).Namespace("team-b").Get(t.Context(), "app.9", metav1.GetOptions{})
		r.NoError(err)
		r.Equal("ResourceReport", report.GetKind())
		r.Equal(version.String(), report.GetAPIVersion())
		r.Equal("team-b", report.GetNamespace())
		r.Empty(report.GetResourceVersion())
		r.Equal(string(objectUID("resourcereports", "team-b", "app.9")), string(report.GetUID()))
		findings, _, err := unstructured.NestedSlice(report.Object, "status", "findings")
		r.NoError(err)
		r.Len(findings, 1)

		for _, name := range []string{"app.99", "missing.9", "policy.x"} {
			_, err = admin.Resource(reports).Namespace("team-b").Get(t.Context(), name, metav1.GetOptions{})
			r.True(apierrors.IsNotFound(err), "%s: %v", name, err)
		}

		task, err := admin.Resource(tasks).Get(t.Context(), "101", metav1.GetOptions{})
		r.NoError(err)
		r.Equal("ScanTask", task.GetKind())
		scanner, err := admin.Resource(scanners).Get(t.Context(), "trivy", metav1.GetOptions{})
		r.NoError(err)
		healthy, _, err := unstructured.NestedBool(scanner.Object, "status", "healthy")
		r.NoError(err)
		r.True(healthy)
		operation, err := admin.Resource(operations).Get(t.Context(), "1", metav1.GetOptions{})
		r.NoError(err)
		r.Equal("Operation", operation.GetKind())
	})

	t.Run("lists across namespaces and of cluster-scoped kinds", func(t *testing.T) {
		r := require.New(t)
		all, err := admin.Resource(reports).List(t.Context(), metav1.ListOptions{})
		r.NoError(err)
		r.Equal([]string{"app.7", "web.frontend.8", "app.9"}, itemNames(all))
		r.Equal("team-b", all.Items[2].GetNamespace())

		listed, err := admin.Resource(scanners).List(t.Context(), metav1.ListOptions{})
		r.NoError(err)
		r.Equal([]string{"trivy", "grype"}, itemNames(listed))
		listed, err = admin.Resource(operations).List(t.Context(), metav1.ListOptions{})
		r.NoError(err)
		r.Equal([]string{"3", "2", "1"}, itemNames(listed))
	})

	t.Run("limit and continue page through the service", func(t *testing.T) {
		r := require.New(t)
		f.service.taken()
		page, err := admin.Resource(tasks).List(t.Context(), metav1.ListOptions{Limit: 1})
		r.NoError(err)
		r.Equal([]string{"100"}, itemNames(page))
		r.Equal("1", page.GetContinue())

		page, err = admin.Resource(tasks).List(t.Context(), metav1.ListOptions{Limit: 2, Continue: page.GetContinue()})
		r.NoError(err)
		r.Equal([]string{"101", "102"}, itemNames(page))
		r.Equal("3", page.GetContinue())

		requests := f.service.taken()
		r.Len(requests, 2)
		r.Equal(url.Values{"page_size": {"1"}}, requests[0].Query)
		r.Equal(url.Values{"page_size": {"2"}, "page_token": {"1"}}, requests[1].Query)

		_, err = admin.Resource(tasks).List(t.Context(), metav1.ListOptions{
			ResourceVersion: "0", ResourceVersionMatch: metav1.ResourceVersionMatchNotOlderThan,
		})
		r.NoError(err, "resource version options are accepted and mean nothing")
	})

	t.Run("selectors", func(t *testing.T) {
		r := require.New(t)
		f.service.taken()
		failed, err := admin.Resource(tasks).List(t.Context(), metav1.ListOptions{LabelSelector: scanv1alpha1.LabelState + "=failed"})
		r.NoError(err)
		r.Equal([]string{"101", "103"}, itemNames(failed))
		r.Equal(url.Values{"state": {"failed"}, "page_size": {"500"}}, f.service.taken()[0].Query)

		others, err := admin.Resource(tasks).List(t.Context(), metav1.ListOptions{LabelSelector: scanv1alpha1.LabelState + "!=failed"})
		r.NoError(err)
		r.Equal([]string{"100", "102"}, itemNames(others))
		r.Equal(url.Values{"page_size": {"500"}}, f.service.taken()[0].Query)

		named, err := admin.Resource(tasks).List(t.Context(), metav1.ListOptions{FieldSelector: "metadata.name=101"})
		r.NoError(err)
		r.Equal([]string{"101"}, itemNames(named))

		ofPolicy, err := admin.Resource(reports).Namespace("team-a").List(t.Context(), metav1.ListOptions{
			LabelSelector: scanv1alpha1.LabelPolicy + "=web.frontend",
		})
		r.NoError(err)
		r.Equal([]string{"web.frontend.8"}, itemNames(ofPolicy))

		_, err = admin.Resource(tasks).List(t.Context(), metav1.ListOptions{FieldSelector: "status.state=failed"})
		r.True(apierrors.IsBadRequest(err), "a field that cannot be selected by: %v", err)
	})

	t.Run("tables", func(t *testing.T) {
		const accept = "application/json;as=Table;v=v1;g=meta.k8s.io,application/json"
		for _, tc := range []struct {
			path    string
			columns []string
			rows    int
			first   []any
		}{
			{
				path:    base + "/namespaces/team-a/resourcereports",
				columns: []string{"Name", "Component", "Version", "Resource", "Worst", "Open", "Due", "Pending", "Last Scan", "Reason"},
				rows:    2, first: []any{"app.7", "example.org/app", "1.2.0", "img", "CRITICAL", float64(3), "2026-12-29", float64(1)},
			},
			{
				path:    base + "/namespaces/team-b/resourcereports/app.9",
				columns: []string{"Name", "Component", "Version", "Resource", "Worst", "Open", "Due", "Pending", "Last Scan", "Reason"},
				rows:    1, first: []any{"app.9"},
			},
			{
				path:    base + "/scantasks?limit=2",
				columns: []string{"Name", "Kind", "Scanner", "State", "Priority", "Attempts", "Age", "Digest", "Lease Owner", "Error"},
				rows:    2, first: []any{"100", "content", "trivy", "pending", "high", float64(2)},
			},
			{
				path:    base + "/scanners",
				columns: []string{"Name", "Healthy", "Version", "DB Updated", "Pending", "Running", "Waiting", "Failed"},
				rows:    2, first: []any{"trivy", true, "0.76.2"},
			},
			{
				path:    base + "/operations",
				columns: []string{"Name", "Kind", "Subject", "State", "Progress", "Started", "Finished"},
				rows:    3, first: []any{"3", "rematch_wave", "trivy", "running", "120"},
			},
		} {
			response, body := f.do(t, http.MethodGet, tc.path, adminToken, accept)
			require.Equal(t, http.StatusOK, response.StatusCode, "%s: %s", tc.path, body)
			var got table
			require.NoError(t, json.Unmarshal(body, &got), tc.path)
			assert.Equal(t, "Table", got.Kind, tc.path)
			assert.Equal(t, tc.columns, got.columns(), tc.path)
			require.Len(t, got.Rows, tc.rows, tc.path)
			assert.Equal(t, tc.first, got.Rows[0].Cells[:len(tc.first)], tc.path)
			assert.Equal(t, tc.first[0], got.Rows[0].Object.Metadata.Name, "a row names its object")
			if strings.Contains(tc.path, "limit=2") {
				assert.Equal(t, "2", got.Metadata.Continue)
			}
		}
	})

	t.Run("no watch and no writes", func(t *testing.T) {
		for _, tc := range []struct {
			method, path string
			want         int
		}{
			{http.MethodGet, base + "/scantasks?watch=true", http.StatusMethodNotAllowed},
			{http.MethodGet, base + "/namespaces/team-a/resourcereports?watch=true", http.StatusMethodNotAllowed},
			{http.MethodGet, base + "/watch/scantasks", http.StatusNotFound},
			{http.MethodPost, base + "/scantasks", http.StatusMethodNotAllowed},
			{http.MethodPost, base + "/namespaces/team-a/resourcereports", http.StatusMethodNotAllowed},
			{http.MethodPut, base + "/scantasks/100", http.StatusMethodNotAllowed},
			{http.MethodPatch, base + "/scantasks/100", http.StatusMethodNotAllowed},
			{http.MethodDelete, base + "/scantasks/100", http.StatusMethodNotAllowed},
			{http.MethodDelete, base + "/scantasks", http.StatusMethodNotAllowed},
			{http.MethodDelete, base + "/namespaces/team-a/resourcereports", http.StatusMethodNotAllowed},
			{http.MethodDelete, base + "/scanners/trivy", http.StatusMethodNotAllowed},
			{http.MethodPost, base + "/operations", http.StatusMethodNotAllowed},
		} {
			f.service.taken()
			response, body := f.do(t, tc.method, tc.path, adminToken, "")
			assert.Equal(t, tc.want, response.StatusCode, "%s %s: %s", tc.method, tc.path, body)
			assert.Empty(t, f.service.taken(), "%s %s reached the service", tc.method, tc.path)
		}
		_, err := admin.Resource(tasks).Watch(t.Context(), metav1.ListOptions{})
		assert.True(t, apierrors.IsMethodNotSupported(err), "watch: %v", err)
	})

	t.Run("openapi", func(t *testing.T) {
		r := require.New(t)
		response, body := f.do(t, http.MethodGet, "/openapi/v2", adminToken, "application/json")
		r.Equal(http.StatusOK, response.StatusCode)
		r.Contains(string(body), `"Open Delivery Gear"`)
		r.Contains(string(body), base+"/namespaces/{namespace}/resourcereports")

		response, body = f.do(t, http.MethodGet, "/openapi/v3", adminToken, "")
		r.Equal(http.StatusOK, response.StatusCode)
		r.Contains(string(body), "apis/"+scanv1alpha1.GroupName+"/"+scanv1alpha1.Version)

		response, body = f.do(t, http.MethodGet, "/openapi/v3/apis/"+scanv1alpha1.GroupName+"/"+scanv1alpha1.Version, adminToken, "application/json")
		r.Equal(http.StatusOK, response.StatusCode)
		document := string(body)
		for _, kind := range []string{"ResourceReport", "ScanTask", "Scanner", "Operation"} {
			r.Contains(document, `"software.ocm.delivery.scan.v1alpha1.`+kind+`"`)
		}
		r.Contains(document, `"x-kubernetes-group-version-kind"`)
		// The kinds are registered a second time under the internal version; that is
		// nothing a client is to see.
		r.NotContains(document, "__internal")
		r.NotContains(document, "/watch/", "no path watches")
	})

	t.Run("what the service answers becomes what a Kubernetes client understands", func(t *testing.T) {
		r := require.New(t)
		f.service.answerWith(t, http.StatusTooManyRequests, http.Header{"Retry-After": {"7"}}, "busy", "too many requests")
		response, body := f.do(t, http.MethodGet, base+"/scantasks", adminToken, "")
		r.Equal(http.StatusTooManyRequests, response.StatusCode, string(body))
		r.Equal("7", response.Header.Get("Retry-After"))
		var answered status
		r.NoError(json.Unmarshal(body, &answered))
		r.Equal("Status", answered.Kind)
		r.Equal(string(metav1.StatusReasonTooManyRequests), answered.Reason)

		f.service.answerWith(t, http.StatusForbidden, nil, "permission_denied", "no role permits the operation")
		response, body = f.do(t, http.MethodGet, base+"/namespaces/team-a/resourcereports", adminToken, "")
		r.Equal(http.StatusInternalServerError, response.StatusCode, string(body))
		r.Contains(string(body), "403 permission_denied")
		r.NotContains(string(body), serverIdentity)
	})

	t.Run("kubectl", func(t *testing.T) {
		kubectl(t, f)
	})

	// Last: the service goes away, and with it everything but the data.
	t.Run("without the service the server stays ready and reads answer 503", func(t *testing.T) {
		r := require.New(t)
		f.service.server.Close()

		for _, path := range []string{"/readyz", "/livez", base, "/openapi/v2"} {
			response, body := f.do(t, http.MethodGet, path, adminToken, "")
			r.Equal(http.StatusOK, response.StatusCode, "%s: %s", path, body)
		}
		_, err := admin.Resource(reports).Namespace("team-a").List(t.Context(), metav1.ListOptions{})
		r.True(apierrors.IsServiceUnavailable(err), "%v", err)
		_, err = admin.Resource(scanners).Get(t.Context(), "trivy", metav1.GetOptions{})
		r.True(apierrors.IsServiceUnavailable(err), "%v", err)
	})
}

// kubectl runs the kubectl of the machine against the server, without a cluster in
// between: what it prints for the tables, that it pages, and how it fails where the
// server offers nothing.
func kubectl(t *testing.T, f fixture) {
	t.Helper()
	binary, err := exec.LookPath("kubectl")
	if err != nil {
		t.Skip("kubectl is not on PATH")
	}
	dir := t.TempDir()
	ca := filepath.Join(dir, "ca.crt")
	require.NoError(t, os.WriteFile(ca, f.ca, 0o600))
	// An empty kubeconfig keeps the one of the machine out of the test.
	kubeconfig := filepath.Join(dir, "kubeconfig")
	require.NoError(t, os.WriteFile(kubeconfig, []byte("apiVersion: v1\nkind: Config\n"), 0o600))
	run := func(t *testing.T, args ...string) (string, error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		args = append([]string{
			"--kubeconfig", kubeconfig, "--cache-dir", filepath.Join(dir, "cache"),
			"--server", f.base, "--certificate-authority", ca, "--token", adminToken,
		}, args...)
		output, err := exec.CommandContext(ctx, binary, args...).CombinedOutput()
		t.Logf("kubectl %s\n%s", strings.Join(args[10:], " "), output)
		return string(output), err
	}

	r := require.New(t)
	output, err := run(t, "api-resources", "--api-group", scanv1alpha1.GroupName, "-o", "wide", "--no-headers")
	r.NoError(err, output)
	lines := strings.Split(strings.TrimSpace(output), "\n")
	r.Len(lines, 4, output)
	for _, line := range lines {
		r.True(strings.HasSuffix(strings.TrimSpace(line), "get,list"), line)
	}

	output, err = run(t, "get", "resourcereports", "-n", "team-a")
	r.NoError(err, output)
	r.Regexp(`NAME\s+COMPONENT\s+VERSION\s+RESOURCE\s+WORST\s+OPEN\s+DUE\s+PENDING\s+LAST SCAN`, output)
	r.Regexp(`app\.7\s+example\.org/app\s+1\.2\.0\s+img\s+CRITICAL\s+3\s+2026-12-29\s+1\s+\S+`, output)
	r.Contains(output, "web.frontend.8")

	output, err = run(t, "get", "resourcereports", "-A", "--no-headers")
	r.NoError(err, output)
	r.Regexp(`team-b\s+app\.9`, output)
	r.Len(strings.Split(strings.TrimSpace(output), "\n"), 3, output)

	output, err = run(t, "get", "resourcereport", "app.7", "-n", "team-a", "-o", "jsonpath={.status.findings[0].type}")
	r.NoError(err, output)
	r.Equal("finding/vulnerability", output)

	output, err = run(t, "get", "scantasks", "-o", "wide", "--chunk-size=2")
	r.NoError(err, output)
	r.Regexp(`NAME\s+KIND\s+SCANNER\s+STATE\s+PRIORITY\s+ATTEMPTS\s+AGE\s+DIGEST\s+LEASE OWNER\s+ERROR`, output)
	for _, name := range []string{"100", "101", "102", "103"} {
		r.Regexp(`(?m)^`+name+`\s`, output, "kubectl follows the continue token")
	}

	output, err = run(t, "get", "scantasks", "-l", scanv1alpha1.LabelState+"=failed", "--no-headers")
	r.NoError(err, output)
	r.Len(strings.Split(strings.TrimSpace(output), "\n"), 2, output)

	output, err = run(t, "get", "scanners")
	r.NoError(err, output)
	r.Regexp(`trivy\s+true\s+0\.76\.2`, output)
	output, err = run(t, "get", "operations")
	r.NoError(err, output)
	r.Regexp(`1\s+triage_policy_activation\s+trivy\s+succeeded\s+120/120`, output)

	output, err = run(t, "describe", "scanner", "grype")
	r.NoError(err, output)
	r.Contains(output, "http://grype-scanner:8080")
	output, err = run(t, "explain", "resourcereport.status.findings")
	r.NoError(err, output)
	r.Contains(output, "open findings of the resource")

	// Nothing can be watched or written. A watch prints the list first.
	output, err = run(t, "get", "scantasks", "-w", "--request-timeout=20s")
	r.Error(err, output)
	r.Contains(output, "MethodNotAllowed")
	output, err = run(t, "delete", "scantask", "100")
	r.Error(err, output)
	r.Contains(output, "MethodNotAllowed")
	output, err = run(t, "label", "scanner", "trivy", "team=a")
	r.Error(err, output)
	r.Contains(output, "MethodNotAllowed")
}

// TestDelegationNeedsTheKubeAPIServer pins what the binary relies on: without test
// overrides the server asks a kube-apiserver who a caller is and what it may do, and it
// does not start while it cannot.
func TestDelegationNeedsTheKubeAPIServer(t *testing.T) {
	// Not the pod of a cluster, wherever the test runs.
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	service := newFakeService(t)

	t.Run("outside a cluster", func(t *testing.T) {
		listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = listener.Close() })
		_, err = New(Options{Client: service.client(t), ClusterID: testCluster, Listener: listener})
		require.ErrorContains(t, err, "delegated authentication")
	})

	t.Run("a kube-apiserver that does not answer", func(t *testing.T) {
		kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
		require.NoError(t, os.WriteFile(kubeconfig, []byte(`apiVersion: v1
kind: Config
clusters: [{name: c, cluster: {server: "https://127.0.0.1:1"}}]
users: [{name: u, user: {}}]
contexts: [{name: x, context: {cluster: c, user: u}}]
current-context: x
`), 0o600))
		listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = listener.Close() })
		_, err = New(Options{Client: service.client(t), ClusterID: testCluster, Listener: listener, AuthKubeconfig: kubeconfig})
		require.ErrorContains(t, err, "delegated authentication")
		require.ErrorContains(t, err, "extension-apiserver-authentication")
	})
}

func TestNewRejectsWhatItCannotServeOn(t *testing.T) {
	service := newFakeService(t)
	for address, want := range map[string]string{
		"":             "invalid bind address",
		"8443":         "invalid bind address",
		":0":           "a port above 0 is required",
		":https":       "a port above 0 is required",
		"localhost:1":  "the host must be an IP address",
		"example.org:": "a port above 0 is required",
	} {
		_, err := New(Options{Client: service.client(t), ClusterID: testCluster, BindAddress: address})
		require.ErrorContains(t, err, want, "address %q", address)
	}
	_, err := New(Options{ClusterID: testCluster, BindAddress: ":8443"})
	require.ErrorContains(t, err, "client")
}
