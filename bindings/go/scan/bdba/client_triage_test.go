package bdba_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/bdba"
	"ocm.software/open-component-model/bindings/go/scan/bdba/bdbatest"
)

func TestClientTriages(t *testing.T) {
	// A server that lists two triages at a time, whatever it is asked for.
	fake := bdbatest.New(t, bdbatest.WithMaxPageSize(2))
	id := fake.AddProduct("tool", nil, openssl, zlib, busybox)
	other := fake.AddProduct("another", nil, zlib)
	client := newClient(t, fake)
	fake.Triage(id, "zlib", "CVE-2018-25032", bdbatest.Triage{Reason: "NA", Description: "not built in"})
	fake.Triage(id, "zlib", "CVE-2018-25032", bdbatest.Triage{Reason: "WF", Description: "for every product of this name", Scope: "FN"})
	fake.Triage(other, "zlib", "CVE-2018-25032", bdbatest.Triage{Reason: "OT", Description: "of another product"})

	created, err := client.CreateTriage(t.Context(), bdba.ProductTriage{
		ProductID: id, Component: "openssl", Version: "1.1.1k", VulnID: "CVE-2021-3711", Reason: "MI", Description: "behind a proxy",
	})
	require.NoError(t, err)
	require.Equal(t, bdba.ProductTriage{
		ID: 4, ProductID: id, Component: "openssl", Version: "1.1.1k", VulnID: "CVE-2021-3711", Reason: "MI", Description: "behind a proxy",
	}, created, "with the id bdba gave it: the end of the link of the triage to itself")
	// A component bdba gives no version for is named without one.
	unversioned, err := client.CreateTriage(t.Context(), bdba.ProductTriage{ProductID: id, Component: "busybox", VulnID: "CVE-2011-2716", Reason: "FP"})
	require.NoError(t, err)
	_, err = client.CreateTriage(t.Context(), bdba.ProductTriage{ProductID: id, Component: "zlib", Version: "1.2.11", VulnID: "CVE-2018-25032", Reason: "OT", Description: "not used"})
	require.NoError(t, err)

	before := fake.Count(http.MethodGet, "/api-v2/triages")
	triages, err := client.ProductTriages(t.Context(), id)
	require.NoError(t, err)
	require.Equal(t, []bdba.ProductTriage{
		{ID: 6, ProductID: id, Component: "zlib", Version: "1.2.11", VulnID: "CVE-2018-25032", Reason: "OT", Description: "not used"},
		{ID: 5, ProductID: id, Component: "busybox", VulnID: "CVE-2011-2716", Reason: "FP"},
		{ID: 4, ProductID: id, Component: "openssl", Version: "1.1.1k", VulnID: "CVE-2021-3711", Reason: "MI", Description: "behind a proxy"},
		{ID: 1, ProductID: id, Component: "zlib", Version: "1.2.11", VulnID: "CVE-2018-25032", Reason: "NA", Description: "not built in"},
	}, triages, "the triages that are for the product alone, whoever recorded them: none of a wider scope, none of another product")
	require.Equal(t, 2, fake.Count(http.MethodGet, "/api-v2/triages")-before, "page by page, until bdba has listed as many as it says there are")
	asked := fake.Requests()[len(fake.Requests())-1]
	require.Equal(t, []string{strconv.Itoa(id)}, asked.Query["product"])
	require.Equal(t, []string{"SCAN"}, asked.Query["scope"])
	require.Equal(t, []string{"2"}, asked.Query["_offset"])

	require.NoError(t, client.UpdateTriage(t.Context(), unversioned.ID, "CO", "looking into it"))
	recorded := fake.Triages(id)
	require.Equal(t, unversioned.ID, recorded[3].ID)
	require.Equal(t, "CO", recorded[3].Reason)
	require.Equal(t, "looking into it", recorded[3].Description)
	require.Equal(t, bdbatest.ScopeProduct, recorded[3].Scope, "a triage of the client is for one product, and stays that")

	require.NoError(t, client.DeleteTriage(t.Context(), created.ID))
	require.Len(t, fake.Triages(id), 4)
	require.NoError(t, client.DeleteTriage(t.Context(), created.ID), "a triage that is gone is removed")
	err = client.UpdateTriage(t.Context(), created.ID, "OT", "")
	require.True(t, bdba.IsNotFound(err), "%v", err)

	t.Run("a reason bdba cannot be written", func(t *testing.T) {
		requests := len(fake.Requests())
		for _, reason := range []string{"NA", "PA", "IG", "OTHER", "not_affected", ""} {
			_, err := client.CreateTriage(t.Context(), bdba.ProductTriage{ProductID: id, Component: "zlib", Version: "1.2.11", VulnID: "CVE-2018-25032", Reason: reason})
			require.ErrorContains(t, err, "is no reason a triage can be written with", reason)
			require.ErrorContains(t, client.UpdateTriage(t.Context(), 1, reason, ""), "is no reason a triage can be written with", reason)
		}
		require.Len(t, fake.Requests(), requests, "nothing is sent")
		require.Equal(t, []string{"CO", "FD", "FP", "MI", "OT", "VP", "WF"}, bdba.WritableReasons())
	})

	t.Run("a write bdba refuses", func(t *testing.T) {
		_, err := client.CreateTriage(t.Context(), bdba.ProductTriage{ProductID: id, Component: "zlib", Version: "9", VulnID: "CVE-2018-25032", Reason: "OT"})
		var refused *bdba.APIError
		require.ErrorAs(t, err, &refused)
		require.Equal(t, http.StatusBadRequest, refused.Status)
		require.Contains(t, refused.Body, "no such vulnerability")
	})

	t.Run("a server without the api", func(t *testing.T) {
		old := bdbatest.New(t, bdbatest.WithoutAPIv2())
		_, err := newClient(t, old).ProductTriages(t.Context(), 1)
		require.ErrorIs(t, err, bdba.ErrNoTriageAPI)
		require.True(t, bdba.IsNotFound(err))
	})

	t.Run("a bdba that turns the list away", func(t *testing.T) {
		fake.RejectNextTo(http.MethodGet, "/api-v2/triages", 1, http.StatusTooManyRequests, "3600")
		_, err := client.ProductTriages(t.Context(), id)
		require.ErrorIs(t, err, scan.ErrBusy)
		require.NotErrorIs(t, err, bdba.ErrNoTriageAPI)
	})
}

func TestClientReadsTriagesAsServersMayListThem(t *testing.T) {
	// What the description of the API leaves open: a triage with an id of its own, a
	// reason named as a request names it, a scope in the literal of the older format,
	// a list that says no count, and triages nobody asked for.
	pages := map[string]string{
		"0": `{"_items": [
			{"id": 7, "componentName": "zlib", "componentVersion": null, "vulnId": "CVE-2018-25032", "scope": "SCAN", "rationale": "OTHER",
				"description": "[ODG] one", "product": {"id": 1}},
			{"componentName": "zlib", "componentVersion": "1.2.11", "vulnId": "CVE-2018-25032", "scope": "R", "rationale": "MI",
				"description": "two", "product": {"id": 1, "name": "tool"},
				"_links": [{"rel": "product", "href": "https://bdba.example.com/api-v2/products/1"}, {"rel": "self", "href": "https://bdba.example.com/api-v2/triages/8/"}]},
			{"componentName": "zlib", "vulnId": "CVE-2018-25032", "scope": "SCAN", "rationale": "OT", "product": {"id": 2},
				"_links": [{"rel": "self", "href": "/api-v2/triages/9"}]},
			{"componentName": "zlib", "vulnId": "CVE-2018-25032", "scope": "GROUP", "rationale": "OT", "product": null, "group": {"id": 42},
				"_links": [{"rel": "self", "href": "/api-v2/triages/10"}]}]}`,
		"4": `{"_items": [
			{"componentName": "zlib", "vulnId": "CVE-2018-25032", "scope": "SCAN", "rationale": "FP", "product": {"id": 1}, "_links": []}]}`,
		"5": `{"_items": []}`,
	}
	var mu sync.Mutex
	var offsets []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		mu.Lock()
		offsets = append(offsets, r.URL.Query().Get("_offset"))
		mu.Unlock()
		_, _ = w.Write([]byte(pages[r.URL.Query().Get("_offset")]))
	}))
	t.Cleanup(server.Close)
	client, err := bdba.NewClient(server.URL, "token", httpClient(t))
	require.NoError(t, err)

	triages, err := client.ProductTriages(t.Context(), 1)
	require.NoError(t, err)
	require.Equal(t, []bdba.ProductTriage{
		{ID: 7, ProductID: 1, Component: "zlib", VulnID: "CVE-2018-25032", Reason: "OT", Description: "[ODG] one"},
		{ID: 8, ProductID: 1, Component: "zlib", Version: "1.2.11", VulnID: "CVE-2018-25032", Reason: "MI", Description: "two"},
		{ProductID: 1, Component: "zlib", VulnID: "CVE-2018-25032", Reason: "FP"},
	}, triages, "the triages of the product, each with the id that can be told; those of another product and of a group are left out")
	require.Equal(t, []string{"0", "4", "5"}, offsets, "a list that says no count is read until a page is empty")
}
