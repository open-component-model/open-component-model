package bdbatest_test

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan/bdba/bdbatest"
)

// asTriage are the headers of a request that writes a triage.
var asTriage = map[string]string{"Accept": bdbatest.MediaTypeTriage, "Content-Type": "application/json"}

// triageOf is a request for a triage of zlib of the given reason for a product.
func triageOf(product int, rationale, description string) string {
	return `{"componentName":"zlib","componentVersion":"1.2.11","vulnId":"CVE-2018-25032","scope":"SCAN","rationale":"` + rationale +
		`","description":"` + description + `","product":{"id":` + strconv.Itoa(product) + `}}`
}

// listTriages lists the triages of the server with the given query.
func listTriages(t *testing.T, fake *bdbatest.Server, query string) (items []any, collection map[string]any) {
	t.Helper()
	status, header, answer := call(t, fake, http.MethodGet, "/api-v2/triages"+query, map[string]string{"Accept": bdbatest.MediaTypeTriageList}, "")
	require.Equal(t, http.StatusOK, status, "%v", answer)
	require.Equal(t, bdbatest.MediaTypeTriageList, header.Get("Content-Type"))
	return answer["_items"].([]any), answer["_collection"].(map[string]any)
}

func TestTriagesOfTheNewerAPI(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	fake := bdbatest.New(t, bdbatest.WithClock(func() time.Time { return now }))
	id := fake.AddProduct("tool", nil, zlib)
	other := fake.AddProduct("another", nil, zlib)
	fake.Triage(id, "zlib", "CVE-2018-25032", bdbatest.Triage{Reason: "NA", Description: "not built in", By: "jane@example.com"})
	fake.Triage(other, "zlib", "CVE-2018-25032", bdbatest.Triage{Reason: "WF", Description: "accepted", Scope: "FN"})

	status, header, created := call(t, fake, http.MethodPost, "/api-v2/triages", asTriage, triageOf(id, "OTHER", "not used"))
	require.Equal(t, http.StatusCreated, status, "%v", created)
	require.Equal(t, bdbatest.MediaTypeTriage, header.Get("Content-Type"))
	require.Equal(t, map[string]any{
		"_type": "triage", "componentName": "zlib", "componentVersion": "1.2.11", "vulnId": "CVE-2018-25032",
		"scope": "SCAN", "rationale": "OT", "description": "not used", "vexJustification": "",
		"group": nil, "product": map[string]any{"id": float64(id), "name": "tool", "href": fake.URL + "/api-v2/products/" + strconv.Itoa(id)},
		"fileHash": "", "fileName": "", "user": map[string]any{"username": bdbatest.APIUser, "href": fake.URL + "/api-v2/users/7"},
		"configFile": false, "modified": "2026-12-01T09:00:00.001Z",
		"_links": []any{map[string]any{"rel": "self", "method": "GET", "href": fake.URL + "/api-v2/triages/3"}},
	}, created, "a request names the reason in words, the answer by its literal; the id is the end of the link of the triage to itself")
	require.Equal(t, []bdbatest.RecordedTriage{
		{
			ID: 1, ProductID: id, Component: "zlib", Version: "1.2.11", CVE: "CVE-2018-25032", Modified: now,
			Triage: bdbatest.Triage{Reason: "NA", Description: "not built in", Scope: bdbatest.ScopeProduct, By: "jane@example.com"},
		},
		{
			ID: 3, ProductID: id, Component: "zlib", Version: "1.2.11", CVE: "CVE-2018-25032", Modified: now.Add(time.Millisecond),
			Triage: bdbatest.Triage{Reason: "OT", Description: "not used", Scope: bdbatest.ScopeProduct, By: bdbatest.APIUser},
		},
	}, fake.Triages(id))

	t.Run("the list", func(t *testing.T) {
		items, collection := listTriages(t, fake, "")
		require.Len(t, items, 3)
		require.EqualValues(t, 3, collection["itemCount"])
		require.Equal(t, created["_links"], items[0].(map[string]any)["_links"], "the newest first")

		items, _ = listTriages(t, fake, "?product="+strconv.Itoa(id)+"&scope=SCAN")
		require.Len(t, items, 2)
		items, _ = listTriages(t, fake, "?product="+strconv.Itoa(other))
		require.Empty(t, items, "the triage of the other product is for its file name: none that is for the product alone")
		items, _ = listTriages(t, fake, "?scope=FILENAME")
		require.Len(t, items, 1)
		require.Nil(t, items[0].(map[string]any)["product"])
		require.Equal(t, "another", items[0].(map[string]any)["fileName"])

		items, collection = listTriages(t, fake, "?_limit=2&_offset=2")
		require.Len(t, items, 1, "the last page")
		require.EqualValues(t, 2, collection["pageCount"])
		require.EqualValues(t, 2, collection["currentPage"])
	})

	t.Run("a change", func(t *testing.T) {
		status, _, changed := call(t, fake, http.MethodPatch, "/api-v2/triages/3", asTriage, `{"rationale":"MITIGATED","description":"behind a proxy"}`)
		require.Equal(t, http.StatusOK, status, "%v", changed)
		require.Equal(t, "MI", changed["rationale"])
		require.Equal(t, "behind a proxy", changed["description"])
		require.Equal(t, "2026-12-01T09:00:00.002Z", changed["modified"], "a change is later than what was there")
		status, _, _ = call(t, fake, http.MethodPatch, "/api-v2/triages/99", asTriage, `{"description":"nothing"}`)
		require.Equal(t, http.StatusNotFound, status)
	})

	t.Run("a removal", func(t *testing.T) {
		status, _ := send(t, fake, http.MethodDelete, "/api-v2/triages/3", bdbatest.MediaTypeTriage)
		require.Equal(t, http.StatusNoContent, status)
		require.Len(t, fake.Triages(id), 1)
		status, _ = send(t, fake, http.MethodDelete, "/api-v2/triages/3", bdbatest.MediaTypeTriage)
		require.Equal(t, http.StatusNotFound, status)
	})
}

func TestTriagesTheServerRefuses(t *testing.T) {
	fake := bdbatest.New(t, bdbatest.WithDescriptionLimit(10))
	id := fake.AddProduct("tool", nil, zlib)

	tests := []struct {
		name, body string
		header     map[string]string
		status     int
		says       string
	}{
		{name: "a request that does not name the media type of its answer", body: triageOf(id, "OTHER", ""), header: map[string]string{"Content-Type": "application/json"}, status: http.StatusNotAcceptable, says: "Accept"},
		{name: "a reason by its literal", body: triageOf(id, "OT", ""), status: http.StatusBadRequest, says: `rationale: "OT" is not a valid choice.`},
		{name: "a reason the api takes from nobody", body: triageOf(id, "NOT_AFFECTED", ""), status: http.StatusBadRequest, says: "rationale"},
		{name: "a description beyond the limit", body: triageOf(id, "OTHER", "eleven char"), status: http.StatusBadRequest, says: "no more than 10 characters"},
		{name: "a product the server does not have", body: triageOf(id+1, "OTHER", ""), status: http.StatusBadRequest, says: "product"},
		{name: "a wider scope", body: strings.Replace(triageOf(id, "OTHER", ""), `"SCAN"`, `"GROUP"`, 1), status: http.StatusBadRequest, says: "for one product only"},
		{name: "a version the product does not have", body: strings.Replace(triageOf(id, "OTHER", ""), "1.2.11", "1.3", 1), status: http.StatusBadRequest, says: "no such vulnerability"},
		{name: "no version at all", body: strings.Replace(triageOf(id, "OTHER", ""), `"componentVersion":"1.2.11",`, "", 1), status: http.StatusBadRequest, says: "componentVersion: This field is required."},
		{name: "no JSON", body: "zlib", status: http.StatusBadRequest, says: "JSON parse error"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			header := tc.header
			if header == nil {
				header = asTriage
			}
			status, _, answer := call(t, fake, http.MethodPost, "/api-v2/triages", header, tc.body)
			require.Equal(t, tc.status, status, "%v", answer)
			require.Contains(t, answer["detail"], tc.says)
			require.Empty(t, fake.Triages(id))
		})
	}

	t.Run("a server without the newer api", func(t *testing.T) {
		old := bdbatest.New(t, bdbatest.WithoutAPIv2())
		status, _, _ := call(t, old, http.MethodGet, "/api-v2/triages", map[string]string{"Accept": bdbatest.MediaTypeTriageList}, "")
		require.Equal(t, http.StatusNotFound, status)
	})

	t.Run("the next requests of one kind can be turned away", func(t *testing.T) {
		fake.RejectNextTo(http.MethodPost, "/api-v2/triages", 1, http.StatusServiceUnavailable, "7")
		items, _ := listTriages(t, fake, "")
		require.Empty(t, items, "another request is answered")
		status, header, _ := call(t, fake, http.MethodPost, "/api-v2/triages", asTriage, triageOf(id, "OTHER", ""))
		require.Equal(t, http.StatusServiceUnavailable, status)
		require.Equal(t, "7", header.Get("Retry-After"))
		status, _, _ = call(t, fake, http.MethodPost, "/api-v2/triages", asTriage, triageOf(id, "OTHER", ""))
		require.Equal(t, http.StatusCreated, status)
	})
}
