package bdba_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/bdba"
	"ocm.software/open-component-model/bindings/go/scan/bdba/bdbatest"
)

// reader returns content for an upload, and counts how often it was asked for.
func reader(content string, asked *atomic.Int32) func() (io.ReadCloser, error) {
	return func() (io.ReadCloser, error) {
		if asked != nil {
			asked.Add(1)
		}
		return io.NopCloser(strings.NewReader(content)), nil
	}
}

func TestNewClient(t *testing.T) {
	hc := httpClient(t)
	for name, tc := range map[string]struct {
		url, token string
		hc         *http.Client
		wantErr    string
	}{
		"no scheme":    {url: "bdba.example.com", token: "t", hc: hc, wantErr: "an http or https URL with a host is needed"},
		"no host":      {url: "https:///api", token: "t", hc: hc, wantErr: "an http or https URL with a host is needed"},
		"no token":     {url: "https://bdba.example.com", hc: hc, wantErr: "no api token"},
		"no client":    {url: "https://bdba.example.com", token: "t", wantErr: "no http client"},
		"not a URL":    {url: "https://bdba.example.com/%zz", token: "t", hc: hc, wantErr: "invalid url"},
		"a server":     {url: "https://bdba.example.com/", token: "t", hc: hc},
		"below a path": {url: "https://tools.example.com:8443/bdba", token: "t", hc: hc},
	} {
		_, err := bdba.NewClient(tc.url, tc.token, tc.hc)
		if tc.wantErr == "" {
			require.NoError(t, err, name)
			continue
		}
		require.ErrorContains(t, err, tc.wantErr, name)
	}
}

func TestClientSendsTheTokenAsBearerToken(t *testing.T) {
	var seen atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Store(r.Header.Get("Authorization") + " " + r.URL.RequestURI())
		_, _ = w.Write([]byte(`{"products": []}`))
	}))
	t.Cleanup(server.Close)
	// The API of a server below a path is below that path.
	const presented = "of-the-test"
	client, err := bdba.NewClient(server.URL+"/bdba/", presented, httpClient(t))
	require.NoError(t, err)
	_, err = client.FindProducts(t.Context(), 7, map[string]string{"odg-digest": "abc", "ODG_PLATFORM": "linux/amd64"})
	require.NoError(t, err)
	require.Equal(t, strings.Join([]string{"Bearer", presented, "/bdba/api/apps/7/?q=meta%3AODG_DIGEST%3Dabc+meta%3AODG_PLATFORM%3Dlinux%2Famd64"}, " "), seen.Load(),
		"the query of the reference client: one meta term per attribute, names as bdba keeps them")
}

func TestClientFindsProductsByTheirWholeCustomData(t *testing.T) {
	// One product per page: the list is read page by page.
	fake := bdbatest.New(t, bdbatest.WithMaxPageSize(1))
	wanted := fake.AddProduct("wanted", attributes(digestHex, "linux/arm64"), zlib)
	fake.AddProduct("longer platform", attributes(digestHex, "linux/arm64/v8"))
	fake.AddProduct("longer digest", attributes(digestHex+"0", "linux/arm64"))
	fake.AddProduct("another digest", attributes(otherHex, "linux/arm64"))
	other := fake.AddProduct("another platform", attributes(digestHex, "linux/amd64"))
	client := newClient(t, fake)

	products, err := client.FindProducts(t.Context(), fake.Group, attributes(digestHex, "linux/arm64"))
	require.NoError(t, err)
	require.Equal(t, []bdba.Product{{ID: wanted, Name: "wanted", CustomData: attributes(digestHex, "linux/arm64")}}, products,
		"the query of bdba matches values that merely contain what is asked for: the client compares")
	require.Equal(t, 3, fake.Count(http.MethodGet, "/api/apps/"), "bdba found three candidates, on three pages")

	products, err = client.FindProducts(t.Context(), fake.Group, map[string]string{bdba.CustomDataDigest: digestHex})
	require.NoError(t, err)
	require.Len(t, products, 3)
	require.Equal(t, wanted, products[0].ID)
	require.Equal(t, other, products[2].ID)

	_, err = client.FindProducts(t.Context(), fake.Group+1, nil)
	require.True(t, bdba.IsNotFound(err), "%v", err)
	var failure *bdba.APIError
	require.ErrorAs(t, err, &failure)
	require.Equal(t, "/api/apps/43/", failure.Path)
	require.Contains(t, failure.Body, "No such group.")
}

func TestClientStaysOnItsHost(t *testing.T) {
	// The server names itself, in the URL of the next page, as a host that does not
	// exist: the client follows the path on the host it was given.
	fake := bdbatest.New(t, bdbatest.WithMaxPageSize(1), bdbatest.WithPublicURL("https://bdba.invalid"))
	fake.AddProduct("first", attributes(digestHex, amd64))
	fake.AddProduct("second", attributes(digestHex, arm64))

	products, err := newClient(t, fake).FindProducts(t.Context(), fake.Group, map[string]string{bdba.CustomDataDigest: digestHex})
	require.NoError(t, err, "the api token is not sent to another host")
	require.Len(t, products, 2)
}

func TestClientUpload(t *testing.T) {
	fake := bdbatest.New(t)
	client := newClient(t, fake)
	content := strings.Repeat("content ", 100_000)

	id, err := client.Upload(t.Context(), bdba.Upload{
		Name: "tool_1.0.0", Group: fake.Group,
		CustomData: map[string]string{"ODG_DIGEST": digestHex, "resource-name": "tool"},
	}, reader(content, nil))
	require.NoError(t, err)
	uploads := fake.Uploads()
	require.Len(t, uploads, 1)
	require.Equal(t, id, uploads[0].ProductID)
	require.Equal(t, "tool_1.0.0", uploads[0].Name)
	require.Equal(t, content, string(uploads[0].Content))
	require.Equal(t, map[string]string{"ODG_DIGEST": digestHex, "RESOURCE_NAME": "tool"}, uploads[0].CustomData,
		"bdba keeps the names of attributes in upper case with underscores")

	for name, upload := range map[string]bdba.Upload{
		"no name":                           {Group: fake.Group},
		"a name bdba answers 500 for":       {Name: strings.Repeat("n", bdba.MaxFileName+1), Group: fake.Group},
		"an attribute with a name of two":   {Name: "tool", Group: fake.Group, CustomData: map[string]string{"TWO WORDS": "x"}},
		"an attribute that ends the header": {Name: "tool", Group: fake.Group, CustomData: map[string]string{"NAME": "x\r\nGroup: 1"}},
		"an attribute that is not ASCII":    {Name: "tool", Group: fake.Group, CustomData: map[string]string{"NAME": "größe"}},
	} {
		_, err := client.Upload(t.Context(), upload, reader("content", nil))
		require.Error(t, err, name)
	}
	_, err = client.Upload(t.Context(), bdba.Upload{Name: "tool", Group: fake.Group}, nil)
	require.ErrorContains(t, err, "an upload needs content")
	require.Len(t, fake.Uploads(), 1, "nothing of those was sent")

	t.Run("a group the token has no access to", func(t *testing.T) {
		_, err := client.Upload(t.Context(), bdba.Upload{Name: "tool", Group: fake.Group + 1}, reader("content", nil))
		var failure *bdba.APIError
		require.ErrorAs(t, err, &failure)
		require.Equal(t, http.StatusForbidden, failure.Status)
		require.Equal(t, http.MethodPut, failure.Method)
	})

	t.Run("content that cannot be opened", func(t *testing.T) {
		_, err := client.Upload(t.Context(), bdba.Upload{Name: "tool", Group: fake.Group}, func() (io.ReadCloser, error) {
			return nil, errors.New("the blob is gone")
		})
		require.ErrorContains(t, err, "the blob is gone")
	})
}

func TestClientWaitsAsBDBAAsks(t *testing.T) {
	t.Run("a request is sent again after the time the answer names", func(t *testing.T) {
		fake := bdbatest.New(t)
		client := newClient(t, fake)
		var asked atomic.Int32

		fake.RejectNext(2, http.StatusTooManyRequests, "1")
		started := time.Now()
		_, err := client.Upload(t.Context(), bdba.Upload{Name: "tool", Group: fake.Group}, reader("content", &asked))
		require.NoError(t, err)
		require.GreaterOrEqual(t, time.Since(started), 2*time.Second)
		require.Equal(t, 2, fake.Rejected())
		require.Equal(t, int32(3), asked.Load(), "the content is opened once per attempt")
		require.Len(t, fake.Uploads(), 1)
		require.Equal(t, "content", string(fake.Uploads()[0].Content))
	})

	t.Run("a wait beyond the budget of a call makes it busy", func(t *testing.T) {
		fake := bdbatest.New(t)
		client := newClient(t, fake, bdba.WithRetryBudget(time.Second))
		fake.RejectNext(1, http.StatusServiceUnavailable, "2")
		_, err := client.FindProducts(t.Context(), fake.Group, nil)
		require.ErrorIs(t, err, scan.ErrBusy)
		require.ErrorContains(t, err, "bdba asks to wait 2s, more than the 1s a call waits in total")
		var failure *bdba.APIError
		require.ErrorAs(t, err, &failure, "what bdba answered is in the chain")
		require.Equal(t, http.StatusServiceUnavailable, failure.Status)
	})

	t.Run("a wait the context has no time for makes it busy", func(t *testing.T) {
		fake := bdbatest.New(t)
		client := newClient(t, fake)
		fake.RejectNext(1, http.StatusTooManyRequests, "")
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		started := time.Now()
		_, err := client.FindProducts(ctx, fake.Group, nil)
		require.ErrorIs(t, err, scan.ErrBusy, "without a Retry-After header the wait is 30s")
		require.Less(t, time.Since(started), 4*time.Second, "the call does not begin a wait it cannot finish")
	})

	t.Run("no budget, no wait", func(t *testing.T) {
		fake := bdbatest.New(t)
		client := newClient(t, fake, bdba.WithRetryBudget(0))
		fake.RejectNext(1, http.StatusTooManyRequests, "1")
		_, err := client.FindProducts(t.Context(), fake.Group, nil)
		require.ErrorIs(t, err, scan.ErrBusy)
	})
}

func TestClientRateLimit(t *testing.T) {
	fake := bdbatest.New(t)
	client := newClient(t, fake, bdba.WithRateLimit(2, 1))
	started := time.Now()
	for range 3 {
		_, err := client.FindProducts(t.Context(), fake.Group, nil)
		require.NoError(t, err)
	}
	require.GreaterOrEqual(t, time.Since(started), time.Second-50*time.Millisecond, "three requests at two per second with a burst of one take a second")

	t.Run("a limit that leaves no room in the time a call has makes it busy", func(t *testing.T) {
		slow := newClient(t, fake, bdba.WithRateLimit(0.01, 1))
		_, err := slow.FindProducts(t.Context(), fake.Group, nil)
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, err = slow.FindProducts(ctx, fake.Group, nil)
		require.ErrorIs(t, err, scan.ErrBusy)
	})
}

func TestClientAnalysis(t *testing.T) {
	fake := bdbatest.New(t, bdbatest.WithProcessing(1))
	fake.SetComponents(openssl, busybox)
	client := newClient(t, fake)
	id, err := client.Upload(t.Context(), bdba.Upload{Name: "tool", Group: fake.Group, CustomData: map[string]string{"A": "b"}}, reader("content", nil))
	require.NoError(t, err)

	busy, err := client.Analysis(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, bdba.StatusBusy, busy.Status)
	require.Empty(t, busy.Components, "a product that is analysed has no components yet")

	fake.Triage(id, "openssl", "CVE-2021-3711", bdbatest.Triage{Reason: "OT", Description: "not used", Scope: bdba.TriageScopeGroup, By: "jane@example.com"})
	ready, err := client.Analysis(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, bdba.StatusReady, ready.Status)
	require.Equal(t, id, ready.ProductID)
	require.Equal(t, "tool", ready.Name)
	require.Equal(t, map[string]string{"A": "b"}, ready.CustomData)
	require.True(t, ready.RescanPossible, `the member is "rescan-possible" on the wire`)
	require.False(t, ready.Stale)
	require.InDelta(t, 7, float64(*ready.BinaryBytes), 0)
	require.Contains(t, ready.ReportURL, "/products/"+strconv.Itoa(id)+"/")
	require.Len(t, ready.Components, 2)

	component := ready.Components[0]
	require.Equal(t, "openssl", component.Lib)
	require.Equal(t, "1.1.1k", component.Version)
	require.Equal(t, "OpenSSL", component.License.Name)
	require.Len(t, component.Vulnerabilities, 2)
	exact := component.Vulnerabilities[0]
	require.True(t, exact.Exact)
	require.Equal(t, "CVE-2021-3711", exact.Vuln.CVE)
	require.InDelta(t, 9.8, float64(*exact.Vuln.CVSS3Score), 0, "a score that is a string on the wire")
	require.InDelta(t, 7.5, float64(*exact.Vuln.CVSS), 0)
	require.Len(t, exact.Triages, 1)
	require.Equal(t, bdba.Triage{
		ID: 1, VulnID: "CVE-2021-3711", Component: "openssl", Version: "1.1.1k", Scope: bdba.TriageScopeGroup,
		Reason: "OT", Description: "not used", Modified: exact.Triages[0].Modified,
		User: bdba.TriageUser{Username: "jane@example.com", Email: "jane@example.com"},
	}, exact.Triages[0])
	require.False(t, component.Vulnerabilities[1].Exact, "a vulnerability of other versions of the component")
	require.Empty(t, ready.Components[1].Version, "a version that is null")
	require.Len(t, ready.Components[1].Licenses.Licenses, 2)

	_, err = client.Analysis(t.Context(), id+1)
	require.True(t, bdba.IsNotFound(err), "%v", err)

	require.NoError(t, client.Rescan(t.Context(), id))
	again, err := client.Analysis(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, bdba.StatusBusy, again.Status)
	fake.MarkStale(id, false)
	err = client.Rescan(t.Context(), id)
	var failure *bdba.APIError
	require.ErrorAs(t, err, &failure)
	require.Equal(t, http.StatusBadRequest, failure.Status)
}

func TestClientReadsWhatServersOfOtherVersionsAnswer(t *testing.T) {
	answers := map[string]string{
		// The triages under the name older servers used, a score that is a number, an
		// instant with a zone, members named with dashes at every depth.
		"/api/product/1/": `{"results": {"product_id": 1, "status": "R", "rescan-possible": true, "fail-reason": "", "binary-bytes": 10, "scanned-bytes": "9",
			"components": [{"lib": "zlib", "version": "1.2.11", "extended-objects": [{"extended-fullpath": []}],
				"vulns": [{"exact": true, "vuln": {"cve": "CVE-2018-25032", "cvss": 5, "cvss3_score": 7.5, "cvss3_vector": null},
					"triages": [{"id": 3, "vuln_id": "CVE-2018-25032", "reason": "OT", "modified": "2026-12-01T10:00:00+01:00"}]}]}]}}`,
		// No id of its own, an empty score, no triage member at all.
		"/api/product/2/": `{"results": {"status": "R", "components": [{"lib": "zlib", "version": null,
			"vulns": [{"exact": null, "vuln": {"cve": "CVE-2018-25032", "cvss": "", "cvss3_score": "n/a"}}]}]}}`,
		"/api/product/3/": `{"meta": {"code": 200}}`,
		"/api/product/4/": `<html>maintenance</html>`,
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(answers[r.URL.Path]))
	}))
	t.Cleanup(server.Close)
	client, err := bdba.NewClient(server.URL, "token", httpClient(t))
	require.NoError(t, err)

	first, err := client.Analysis(t.Context(), 1)
	require.NoError(t, err)
	require.True(t, first.RescanPossible)
	require.InDelta(t, 10, float64(*first.BinaryBytes), 0)
	require.InDelta(t, 9, float64(*first.ScannedBytes), 0)
	vulnerability := first.Components[0].Vulnerabilities[0]
	require.InDelta(t, 7.5, float64(*vulnerability.Vuln.CVSS3Score), 0)
	require.Empty(t, vulnerability.Vuln.CVSS3Vector)
	require.Len(t, vulnerability.Triages, 1)
	require.Equal(t, "OT", vulnerability.Triages[0].Reason)
	require.JSONEq(t, `[{"id": 3, "vuln_id": "CVE-2018-25032", "reason": "OT", "modified": "2026-12-01T10:00:00+01:00"}]`, string(vulnerability.Raw))

	second, err := client.Analysis(t.Context(), 2)
	require.NoError(t, err)
	require.Equal(t, 2, second.ProductID, "the id that was asked for")
	require.Nil(t, second.BinaryBytes)
	vulnerability = second.Components[0].Vulnerabilities[0]
	require.False(t, vulnerability.Exact)
	require.Zero(t, *vulnerability.Vuln.CVSS)
	require.Zero(t, *vulnerability.Vuln.CVSS3Score)
	require.Empty(t, vulnerability.Triages)
	require.Empty(t, vulnerability.Raw)

	_, err = client.Analysis(t.Context(), 3)
	require.ErrorContains(t, err, "the answer of bdba holds no results")
	_, err = client.Analysis(t.Context(), 4)
	require.ErrorContains(t, err, "something that cannot be read")
}

func TestSnakeCaseNames(t *testing.T) {
	for name, tc := range map[string]struct{ in, want string }{
		"names at every depth":   {in: `{"a-b": {"c-d": [{"e-f": 1}], "g_h": null}}`, want: `{"a_b":{"c_d":[{"e_f":1}],"g_h":null}}`},
		"values are kept":        {in: `{"k": "a-b", "n": 1.50, "big": 12345678901234567890, "l": ["x-y", true]}`, want: `{"k":"a-b","n":1.50,"big":12345678901234567890,"l":["x-y",true]}`},
		"no object":              {in: `["a-b"]`, want: `["a-b"]`},
		"a name that is escaped": {in: `{"a\u002db": 1}`, want: `{"a_b":1}`},
	} {
		got, err := bdba.SnakeCaseNames([]byte(tc.in))
		require.NoError(t, err, name)
		require.Equal(t, tc.want, string(bytes.TrimSpace(got)), name)
	}
	for name, in := range map[string]string{"nothing": ``, "half a document": `{"a-b": `, "no JSON": `<html>`} {
		_, err := bdba.SnakeCaseNames([]byte(in))
		require.Error(t, err, name)
	}
}
