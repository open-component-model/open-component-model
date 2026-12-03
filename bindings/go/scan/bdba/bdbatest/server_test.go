package bdbatest_test

import (
	"encoding/json/v2"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan/bdba/bdbatest"
)

// call sends a request with the API token of the server and returns the status, the
// headers and the answer as a JSON object.
func call(t *testing.T, fake *bdbatest.Server, method, target string, header map[string]string, body string) (int, http.Header, map[string]any) {
	t.Helper()
	if !strings.HasPrefix(target, "http") {
		target = fake.URL + target
	}
	request, err := http.NewRequestWithContext(t.Context(), method, target, strings.NewReader(body))
	require.NoError(t, err)
	request.Header.Set("Authorization", "Bearer "+fake.APIToken)
	for name, value := range header {
		request.Header.Set(name, value)
	}
	response, err := http.DefaultClient.Do(request)
	require.NoError(t, err)
	defer func() { require.NoError(t, response.Body.Close()) }()
	content, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	var answer map[string]any
	require.NoError(t, json.Unmarshal(content, &answer), "the server answers with JSON: %s", content)
	return response.StatusCode, response.Header, answer
}

// upload uploads content and returns the id of the product.
func upload(t *testing.T, fake *bdbatest.Server, name, content string, header map[string]string) int {
	t.Helper()
	all := map[string]string{"Group": strconv.Itoa(fake.Group)}
	for key, value := range header {
		all[key] = value
	}
	status, _, answer := call(t, fake, http.MethodPut, "/api/upload/"+name, all, content)
	require.Equal(t, http.StatusOK, status, "%v", answer)
	return int(answer["results"].(map[string]any)["product_id"].(float64))
}

func results(t *testing.T, fake *bdbatest.Server, id int) map[string]any {
	t.Helper()
	status, _, answer := call(t, fake, http.MethodGet, "/api/product/"+strconv.Itoa(id)+"/", nil, "")
	require.Equal(t, http.StatusOK, status, "%v", answer)
	return answer["results"].(map[string]any)
}

var zlib = bdbatest.Component{
	Name: "zlib", Version: "1.2.11", Licenses: []string{"Zlib"},
	Vulnerabilities: []bdbatest.Vulnerability{
		{CVE: "CVE-2018-25032", CVSS2: 5, CVSS3: 7.5, Vector3: "AV:N/AC:L/PR:N/UI:N/S:U/C:N/I:N/A:H", Summary: "Memory corruption."},
		{CVE: "CVE-2002-0059", CVSS2: 7.5, Historical: true},
	},
}

func TestEveryRequestNeedsTheToken(t *testing.T) {
	fake := bdbatest.New(t, bdbatest.WithAPIToken("of-this-test"), bdbatest.WithGroup(7))
	require.Equal(t, "of-this-test", fake.APIToken)
	require.Equal(t, 7, fake.Group)

	for _, target := range []string{"/api/apps/7/", "/api/product/1/"} {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, fake.URL+target, nil)
		require.NoError(t, err)
		response, err := http.DefaultClient.Do(request)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		require.Equal(t, http.StatusUnauthorized, response.StatusCode, target)
	}
	status, _, _ := call(t, fake, http.MethodGet, "/api/apps/7/", nil, "")
	require.Equal(t, http.StatusOK, status)

	fake.SetAPIToken("another")
	status, _, _ = call(t, fake, http.MethodGet, "/api/apps/7/", nil, "")
	require.Equal(t, http.StatusUnauthorized, status, "the token was revoked")

	status, _, _ = call(t, fake, http.MethodGet, "/api/nothing", nil, "")
	require.Equal(t, http.StatusNotFound, status)
}

func TestAnUploadIsAnalysedOverTime(t *testing.T) {
	fake := bdbatest.New(t, bdbatest.WithProcessing(2))
	fake.SetComponents(zlib)

	id := upload(t, fake, "tool_1.0.0", "content", map[string]string{"META-ODG-DIGEST": "abc", "meta-resource-name": "tool", "META-EMPTY": ""})
	require.Equal(t, []bdbatest.Upload{{
		ProductID: id, Name: "tool_1.0.0", Group: fake.Group,
		CustomData: map[string]string{"ODG_DIGEST": "abc", "RESOURCE_NAME": "tool"},
		Content:    []byte("content"),
	}}, fake.Uploads(), "attributes are kept in upper case with underscores; one that is set to nothing is not kept")
	require.Equal(t, []bdbatest.Product{{ID: id, Name: "tool_1.0.0", CustomData: map[string]string{"ODG_DIGEST": "abc", "RESOURCE_NAME": "tool"}, Status: "B"}},
		fake.Products(map[string]string{"ODG_DIGEST": "abc"}))

	for range 2 {
		busy := results(t, fake, id)
		require.Equal(t, "B", busy["status"])
		require.Empty(t, busy["components"])
		require.NotContains(t, busy, "binary_bytes")
	}
	ready := results(t, fake, id)
	require.Equal(t, "R", ready["status"])
	require.InDelta(t, 7, ready["binary_bytes"], 0)
	require.Equal(t, true, ready["rescan-possible"], "named with a dash, as a real server was seen to")
	require.Equal(t, false, ready["stale"])
	require.Equal(t, map[string]any{"ODG_DIGEST": "abc", "RESOURCE_NAME": "tool"}, ready["custom_data"])
	require.Equal(t, fake.URL+"/products/"+strconv.Itoa(id)+"/", ready["report_url"])

	components := ready["components"].([]any)
	require.Len(t, components, 1)
	component := components[0].(map[string]any)
	require.Equal(t, "zlib", component["lib"])
	require.Equal(t, map[string]any{"name": "Zlib", "type": nil, "url": nil}, component["license"])
	vulnerabilities := component["vulns"].([]any)
	require.Len(t, vulnerabilities, 2)
	first := vulnerabilities[0].(map[string]any)
	require.Equal(t, true, first["exact"])
	require.Equal(t, "7.5", first["vuln"].(map[string]any)["cvss3_score"], "scores are strings")
	require.Empty(t, first["triage"])
	second := vulnerabilities[1].(map[string]any)
	require.Equal(t, false, second["exact"], "a historical vulnerability is not exact")
	require.Equal(t, "0", second["vuln"].(map[string]any)["cvss3_score"], "a score bdba lacks is 0")

	t.Run("what is uploaded later finds what bdba knows then", func(t *testing.T) {
		fake.SetComponents()
		later := upload(t, fake, "tool_2.0.0", "content", nil)
		fake.FinishAnalyses()
		require.Empty(t, results(t, fake, later)["components"])
		require.Len(t, results(t, fake, id)["components"], 1, "products that exist keep what was found in them")
	})

	t.Run("a product can be given other results", func(t *testing.T) {
		fake.Triage(id, "zlib", "CVE-2018-25032", bdbatest.Triage{Reason: "OT"})
		changed := zlib
		changed.Vulnerabilities = append([]bdbatest.Vulnerability{{CVE: "CVE-2026-0001", CVSS3: 9}}, zlib.Vulnerabilities...)
		fake.SetProductComponents(id, changed)
		vulnerabilities := results(t, fake, id)["components"].([]any)[0].(map[string]any)["vulns"].([]any)
		require.Len(t, vulnerabilities, 3)
		require.Len(t, vulnerabilities[1].(map[string]any)["triage"], 1, "the triage of a vulnerability that is still there is kept")
	})

	t.Run("a product can be deleted", func(t *testing.T) {
		fake.Delete(id)
		status, _, _ := call(t, fake, http.MethodGet, "/api/product/"+strconv.Itoa(id)+"/", nil, "")
		require.Equal(t, http.StatusNotFound, status)
	})
}

func TestUploadsTheServerRefuses(t *testing.T) {
	fake := bdbatest.New(t)
	status, _, _ := call(t, fake, http.MethodPut, "/api/upload/"+strings.Repeat("n", bdbatest.MaxFileName+1), map[string]string{"Group": strconv.Itoa(fake.Group)}, "content")
	require.Equal(t, http.StatusInternalServerError, status, "a real server answers 500 for a name of more than 241 bytes")
	status, _, _ = call(t, fake, http.MethodPut, "/api/upload/tool", map[string]string{"Group": "1"}, "content")
	require.Equal(t, http.StatusForbidden, status, "a group the token has no access to")
	status, _, _ = call(t, fake, http.MethodPut, "/api/upload/tool", nil, "content")
	require.Equal(t, http.StatusForbidden, status, "no group")
	require.Empty(t, fake.Uploads())
}

func TestAnalysesThatFail(t *testing.T) {
	fake := bdbatest.New(t, bdbatest.WithProcessing(0))
	fake.AnalysesEndIn(bdbatest.StatusFailed, "Unsupported file format")
	failed := results(t, fake, upload(t, fake, "tool", "content", nil))
	require.Equal(t, "F", failed["status"])
	require.Equal(t, "Unsupported file format", failed["fail-reason"])
	require.Empty(t, failed["components"])

	snake := bdbatest.New(t, bdbatest.WithProcessing(0), bdbatest.WithSnakeCaseNames())
	snake.SetComponents(zlib)
	ready := results(t, snake, upload(t, snake, "tool", "content", nil))
	require.Equal(t, true, ready["rescan_possible"], "the other spelling")
	score := ready["components"].([]any)[0].(map[string]any)["vulns"].([]any)[0].(map[string]any)["vuln"].(map[string]any)["cvss3_score"]
	require.InDelta(t, 7.5, score, 0, "and scores as numbers")
}

func TestProductsAreListedPageByPage(t *testing.T) {
	fake := bdbatest.New(t, bdbatest.WithMaxPageSize(2))
	first := fake.AddProduct("first", map[string]string{"ODG_DIGEST": "abc", "ODG_PLATFORM": "linux/amd64"})
	second := fake.AddProduct("second", map[string]string{"ODG_DIGEST": "abcd", "ODG_PLATFORM": "linux/arm64"})
	third := fake.AddProduct("third", map[string]string{"ODG_DIGEST": "abc", "ODG_PLATFORM": "linux/arm64"})
	fake.AddProduct("other", map[string]string{"ODG_DIGEST": "xyz"})

	ids := func(answer map[string]any) []int {
		var listed []int
		for _, product := range answer["products"].([]any) {
			listed = append(listed, int(product.(map[string]any)["product_id"].(float64)))
		}
		return listed
	}

	status, _, page := call(t, fake, http.MethodGet, "/api/apps/"+strconv.Itoa(fake.Group)+"/?q=meta%3AODG_DIGEST%3Dabc", nil, "")
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, []int{first, second}, ids(page), "a value that merely contains what is asked for matches")
	next, ok := page["next"].(string)
	require.True(t, ok, "a page names the next one")
	_, _, page = call(t, fake, http.MethodGet, next, nil, "")
	require.Equal(t, []int{third}, ids(page))
	require.Nil(t, page["next"])

	_, _, page = call(t, fake, http.MethodGet, "/api/apps/"+strconv.Itoa(fake.Group)+"/?q=meta%3AODG_DIGEST%3Dabc+meta%3AODG_PLATFORM%3Dlinux%2Farm64", nil, "")
	require.Equal(t, []int{second, third}, ids(page), "every term has to match")
	_, _, page = call(t, fake, http.MethodGet, "/api/apps/"+strconv.Itoa(fake.Group)+"/", nil, "")
	require.Len(t, ids(page), 2, "without a query: all, page by page")

	status, _, _ = call(t, fake, http.MethodGet, "/api/apps/1/", nil, "")
	require.Equal(t, http.StatusNotFound, status)

	behindProxy := bdbatest.New(t, bdbatest.WithMaxPageSize(1), bdbatest.WithPublicURL("https://bdba.example.com/"))
	behindProxy.AddProduct("first", nil)
	behindProxy.AddProduct("second", nil)
	_, _, page = call(t, behindProxy, http.MethodGet, "/api/apps/"+strconv.Itoa(behindProxy.Group)+"/", nil, "")
	require.Equal(t, "https://bdba.example.com/api/apps/42/?page=2", page["next"], "the server names itself as it was told")
}

func TestTriages(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	fake := bdbatest.New(t, bdbatest.WithClock(func() time.Time { return now }))
	id := fake.AddProduct("tool", nil, zlib)
	triages := func() []any {
		return results(t, fake, id)["components"].([]any)[0].(map[string]any)["vulns"].([]any)[0].(map[string]any)["triage"].([]any)
	}

	fake.Triage(id, "zlib", "CVE-2018-25032", bdbatest.Triage{Reason: "OT", Description: "not used"})
	fake.Triage(id, "zlib", "CVE-2018-25032", bdbatest.Triage{Reason: "VP", Description: "patched", Scope: "FN", By: "jane@example.com"})
	recorded := triages()
	require.Len(t, recorded, 2)
	first, second := recorded[0].(map[string]any), recorded[1].(map[string]any)
	require.Equal(t, map[string]any{
		"id": float64(1), "vuln_id": "CVE-2018-25032", "component": "zlib", "vendor": nil, "codetype": "NA", "version": "1.2.11",
		"modified": "2026-12-01T09:00:00.000000", "scope": "R", "reason": "OT", "description": "not used",
		"user": map[string]any{"id": float64(7), "email": bdbatest.DefaultUser, "firstname": "", "lastname": "", "username": bdbatest.DefaultUser},
	}, first, "the shape a real server was seen to answer in; the instant has no zone")
	require.Equal(t, "FN", second["scope"])
	require.Equal(t, "2026-12-01T09:00:00.001000", second["modified"], "a later triage is later, whatever the clock says")
	require.Equal(t, "jane@example.com", second["user"].(map[string]any)["username"])

	fake.Untriage(id, "zlib", "CVE-2018-25032")
	require.Empty(t, triages())
}

func TestStaleProductsCanBeAnalysedAgain(t *testing.T) {
	fake := bdbatest.New(t, bdbatest.WithProcessing(1))
	id := fake.AddProduct("tool", nil)
	require.Equal(t, "R", results(t, fake, id)["status"], "a product that was added is done")

	fake.SetComponents(zlib)
	fake.MarkStale(id, true)
	require.Equal(t, true, results(t, fake, id)["stale"])
	status, _, _ := call(t, fake, http.MethodPost, "/api/product/"+strconv.Itoa(id)+"/rescan", nil, "")
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "B", results(t, fake, id)["status"])
	again := results(t, fake, id)
	require.Equal(t, "R", again["status"])
	require.Equal(t, false, again["stale"])
	require.Len(t, again["components"], 1, "analysed with what bdba knows now")

	fake.MarkStale(id, false)
	require.Equal(t, false, results(t, fake, id)["rescan-possible"])
	status, _, _ = call(t, fake, http.MethodPost, "/api/product/"+strconv.Itoa(id)+"/rescan", nil, "")
	require.Equal(t, http.StatusBadRequest, status, "the server does not have the content any more")
}

func TestRequestsCanBeTurnedAway(t *testing.T) {
	fake := bdbatest.New(t)
	fake.RejectNext(2, http.StatusTooManyRequests, "7")
	for range 2 {
		status, header, _ := call(t, fake, http.MethodGet, "/api/apps/42/", nil, "")
		require.Equal(t, http.StatusTooManyRequests, status)
		require.Equal(t, "7", header.Get("Retry-After"))
	}
	status, _, _ := call(t, fake, http.MethodGet, "/api/apps/42/", nil, "")
	require.Equal(t, http.StatusOK, status)

	fake.RejectNextUploads(1, http.StatusServiceUnavailable, "")
	status, _, _ = call(t, fake, http.MethodGet, "/api/apps/42/", nil, "")
	require.Equal(t, http.StatusOK, status, "only uploads are turned away")
	status, header, _ := call(t, fake, http.MethodPut, "/api/upload/tool", map[string]string{"Group": "42"}, "content")
	require.Equal(t, http.StatusServiceUnavailable, status)
	require.Empty(t, header.Get("Retry-After"))
	require.Empty(t, fake.Uploads(), "an upload that was turned away became no product")
	upload(t, fake, "tool", "content", nil)

	require.Equal(t, 3, fake.Rejected())
	require.Equal(t, 4, fake.Count(http.MethodGet, "/api/apps/"))
	require.Equal(t, 2, fake.Count(http.MethodPut, "/api/upload/"))
	require.Len(t, fake.Requests(), 6)
	require.Equal(t, bdbatest.Request{Method: http.MethodGet, Path: "/api/apps/42/", Query: map[string][]string{}}, fake.Requests()[0])
}
