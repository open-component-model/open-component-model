package bdba_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/bdba"
	"ocm.software/open-component-model/bindings/go/scan/bdba/bdbatest"
	"ocm.software/open-component-model/bindings/go/scan/cyclonedx"
)

// exchanges returns the requests the server received after the first n, as "METHOD
// path".
func exchanges(fake *bdbatest.Server, n int) []string {
	var sent []string
	for _, request := range fake.Requests()[n:] {
		sent = append(sent, request.Method+" "+request.Path)
	}
	return sent
}

// export returns the requests of the export of a product whose reports are ready when
// they are first asked for: the two reports it is made of have the given ids.
func export(product, first int) []string {
	sent := []string{
		"POST /api-v2/products/" + strconv.Itoa(product) + "/report",
		"POST /api-v2/products/" + strconv.Itoa(product) + "/report",
	}
	for _, report := range []string{strconv.Itoa(first), strconv.Itoa(first + 1)} {
		sent = append(sent, "GET /api-v2/reports/"+report, "GET /api-v2/reports/"+report+"/download", "DELETE /api-v2/reports/"+report)
	}
	return sent
}

func TestRequestsOfAScan(t *testing.T) {
	// A server that has everything done when it is first asked: the fewest requests a
	// scan makes.
	fake := bdbatest.New(t, bdbatest.WithProcessing(0), bdbatest.WithReportProcessing(0))
	fake.SetComponents(openssl, zlib)
	scanner := connected(t, fake)
	target, _ := layout(t, 2)

	before := len(fake.Requests())
	report, err := scanner.Scan(t.Context(), request(digest, target))
	require.NoError(t, err)
	first := []string{
		"GET /api/apps/42/",
		"PUT /api/upload/image_1.0.0_linux_amd64_0123456789ab",
		"PUT /api/upload/image_1.0.0_linux_arm64_0123456789ab",
		"GET /api/product/1001/",
		"GET /api/product/1002/",
	}
	first = append(append(first, export(1001, 1)...), export(1002, 3)...)
	require.Equal(t, first, exchanges(fake, before), "a first scan: one list, and per product an upload, the analysis and the export")
	require.Len(t, first, 1+2*10)

	rematch, err := scan.SBOMTarget(report.Results)
	require.NoError(t, err)
	before = len(fake.Requests())
	_, err = scanner.Scan(t.Context(), request(digest, rematch))
	require.NoError(t, err)
	again := []string{"GET /api/apps/42/", "GET /api/product/1001/", "GET /api/product/1002/"}
	again = append(append(again, export(1001, 5)...), export(1002, 7)...)
	require.Equal(t, again, exchanges(fake, before), "a reading: one list, and per product the analysis and a fresh export")
	require.Len(t, again, 1+2*9)

	for _, made := range fake.Reports() {
		wanted := map[string]any{"includeAutomaticRemediations": true}
		if made.Type == bdbatest.ReportCycloneDX {
			wanted = map[string]any{"format": "JSON", "specVersion": "1.6", "vulnerabilityFilter": "ALL", "vulnerabilityFilterCvssVersion": "3", "includePaths": false}
		}
		require.Equal(t, wanted, made.Options, "report %d (%s)", made.ID, made.Type)
		require.True(t, made.Deleted, "report %d", made.ID)
	}
}

// The export of a product a test writes itself: what a server may export that the test
// server does not.
const (
	// A component by its purl, licences as an id and as an expression, a component
	// without a version that the analysis of bdba does not know, a rating without a
	// source, and analyses in the document of the product itself.
	writtenProduct = `{"bomFormat":"CycloneDX","specVersion":"1.6","version":1,
		"components":[
			{"type":"library","bom-ref":"a","name":"openssl","version":"1.1.1k","purl":"pkg:generic/openssl@1.1.1k","licenses":[{"license":{"id":"OpenSSL"}}]},
			{"type":"library","bom-ref":"b","name":"zlib","version":"1.2.11","licenses":[{"expression":"Zlib OR MIT"}]},
			{"type":"library","bom-ref":"c","name":"libfoo"}],
		"vulnerabilities":[
			{"id":"CVE-2021-3711","ratings":[{"score":9.8,"severity":"critical","method":"CVSSv31","vector":"CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H"}],
				"affects":[{"ref":"a"}],"analysis":{"state":"in_triage"}},
			{"id":"CVE-2014-0160","ratings":[{"score":7.5,"severity":"high","method":"CVSSv3"}],"affects":[{"ref":"a"}]},
			{"id":"CVE-2018-25032","ratings":[{"score":7.5,"severity":"high","method":"CVSSv31"}],"affects":[{"ref":"b"}],
				"analysis":{"detail":"only a comment","lastUpdated":"2026-11-30T08:00:00+01:00"}},
			{"id":"CVE-2020-0001","ratings":[{"severity":"low"}],"affects":[{"ref":"c"}],
				"analysis":{"state":"not_affected","justification":"code_not_present","detail":"not shipped","firstIssued":"2026-11-01T00:00:00Z"}}]}`
	// A statement about one of the vulnerabilities, with a time of its own.
	writtenTriages = `{"bomFormat":"CycloneDX","specVersion":"1.6","version":1,
		"components":[{"type":"library","bom-ref":"x","name":"openssl","version":"1.1.1k"}],
		"vulnerabilities":[{"id":"CVE-2021-3711","affects":[{"ref":"x"}],
			"analysis":{"state":"resolved","response":["update"],"detail":"fixed by the vendor","lastUpdated":"2026-11-30T12:00:00Z"}}]}`
)

func TestWhatTheExportSaysAndWhatTheAnalysisAdds(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	fake := bdbatest.New(t, bdbatest.WithClock(func() time.Time { return now }))
	id := fake.AddProduct("image", attributes(digestHex, bdba.NoPlatform), openssl, zlib)
	fake.Triage(id, "openssl", "CVE-2021-3711", bdbatest.Triage{Reason: "VP", Description: "patched downstream"})
	fake.Triage(id, "zlib", "CVE-2018-25032", bdbatest.Triage{Reason: "CO", Description: "looking into it"})
	fake.ReportsHold(bdbatest.ReportCycloneDX, []byte(writtenProduct))
	fake.ReportsHold(bdbatest.ReportTriages, []byte(writtenTriages))
	scanner := connected(t, fake)

	report, err := scanner.Scan(t.Context(), request(digest, sboms("")))
	require.NoError(t, err)
	result := report.Results[0]
	findings := byCVE(t, result)
	require.Len(t, findings, 3)
	require.NotContains(t, findings, "CVE-2014-0160",
		"the export lists it, and bdba says in its own format that it affects other versions only: it is left out")
	require.Equal(t, map[string]string{
		bdba.DetailProducts:        strconv.Itoa(id),
		bdba.DetailHistorical:      "1",
		bdba.DetailUnknownVersions: "1",
	}, report.Details)

	patched := findings["CVE-2021-3711"]
	require.Equal(t, "pkg:generic/openssl@1.1.1k", patched.PURL, "the export names components by purl; the format of bdba itself does not")
	require.Equal(t, bdba.RatingSource, patched.RatingSource, "a rating without a source is the one bdba shows")
	require.Equal(t, "CRITICAL", patched.Severity)
	require.Equal(t, &scan.SourceAssessment{
		Status: "VP", Comment: "patched downstream",
		UpdatedAt: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC),
		Raw:       patched.Assessment.Raw,
	}, patched.Assessment, "the triage on record in the format of bdba, with its reason as the status; the statement of the report of triages gives its time")
	require.Contains(t, string(patched.Assessment.Raw), `{"analysis":{"state":"resolved","response":["update"],"detail":"fixed by the vendor","lastUpdated":"2026-11-30T12:00:00Z"},"triage":[{`)
	require.Contains(t, string(patched.Assessment.Raw), `"reason":"VP"`)

	commented := findings["CVE-2018-25032"]
	require.Equal(t, "CO", commented.Assessment.Status)
	require.Equal(t, "looking into it", commented.Assessment.Comment, "the description of the triage, not what the analysis in the report of the product says")
	require.Equal(t, time.Date(2026, 11, 30, 7, 0, 0, 0, time.UTC), commented.Assessment.UpdatedAt)
	require.False(t, commented.Assessment.Automated)

	unknown := findings["CVE-2020-0001"]
	require.Equal(t, scan.VulnerabilityFinding{
		PackageName: "libfoo", PackageVersion: bdba.UnknownVersion, CVE: "CVE-2020-0001",
		Severity: "LOW", RatingSource: bdba.RatingSource, URLs: []string{"https://nvd.nist.gov/vuln/detail/CVE-2020-0001"},
		Assessment: &scan.SourceAssessment{
			Status: cyclonedx.AnalysisNotAffected, Comment: "not shipped", Automated: true,
			UpdatedAt: time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC),
			Raw:       []byte(`{"analysis":{"state":"not_affected","justification":"code_not_present","detail":"not shipped","firstIssued":"2026-11-01T00:00:00Z"},"triage":[]}`),
		},
	}, unknown, "not affected, and reported with that; nobody is on record for it in bdba, so it is no decision of a person")

	require.Equal(t, []string{
		`{"package_name":"openssl","package_version":"1.1.1k","license":{"name":"OpenSSL"}}`,
		`{"package_name":"zlib","package_version":"1.2.11","license":{"name":"Zlib OR MIT"}}`,
	}, licences(t, result), "an id, and an expression as bdba writes it")
}

func TestWhatBDBADecidesOnItsOwn(t *testing.T) {
	fake := bdbatest.New(t, bdbatest.WithHistoricalInExport())
	id := fake.AddProduct("image", attributes(digestHex, bdba.NoPlatform), openssl, zlib)
	fake.Remediate(id, "zlib", "CVE-2018-25032", "The vulnerability affects another architecture.")
	scanner := connected(t, fake)

	report, err := scanner.Scan(t.Context(), request(digest, sboms("")))
	require.NoError(t, err)
	findings := byCVE(t, report.Results[0])
	require.Len(t, findings, 2, "the server exports the vulnerability of other versions of openssl as well; it is no finding")
	require.Equal(t, "1", report.Details[bdba.DetailHistorical])

	remediated := findings["CVE-2018-25032"].Assessment
	require.Equal(t, cyclonedx.AnalysisNotAffected, remediated.Status)
	require.Equal(t, "The vulnerability affects another architecture.", remediated.Comment)
	require.True(t, remediated.Automated, "bdba made it itself: nobody recorded a triage")
	require.True(t, remediated.UpdatedAt.IsZero(), "and nothing says when")
	require.JSONEq(t, `{"analysis":{"state":"not_affected","justification":"code_not_present","detail":"The vulnerability affects another architecture."},"triage":[]}`, string(remediated.Raw))
	require.Equal(t, bdba.StatusUntriaged, findings["CVE-2021-3711"].Assessment.Status)
}

func TestScanReportsFromTheAnalysisWhenBDBAExportsNothing(t *testing.T) {
	tests := []struct {
		name    string
		client  []bdba.ClientOption
		arrange func(fake *bdbatest.Server)
	}{
		{name: "a report bdba fails to make", arrange: func(fake *bdbatest.Server) {
			fake.ReportsEndIn(bdbatest.ReportCycloneDX, bdbatest.ReportFailed, "Out of memory")
		}},
		{name: "a report bdba does not make in time", client: []bdba.ClientOption{bdba.WithReportTimeout(20 * time.Millisecond)}, arrange: func(fake *bdbatest.Server) {
			fake.ReportsEndIn(bdbatest.ReportCycloneDX, bdbatest.ReportBusy, "")
		}},
		{name: "a document that is no CycloneDX", arrange: func(fake *bdbatest.Server) {
			fake.ReportsHold(bdbatest.ReportCycloneDX, []byte(`{"results":{"components":[]}}`))
		}},
		{name: "a document the reader of CycloneDX refuses", arrange: func(fake *bdbatest.Server) {
			fake.ReportsHold(bdbatest.ReportCycloneDX, []byte(`{"bomFormat":"CycloneDX","vulnerabilities":[{"ratings":[{"score":5}]}]}`))
		}},
		{name: "a document that is no JSON", arrange: func(fake *bdbatest.Server) {
			fake.ReportsHold(bdbatest.ReportCycloneDX, []byte(`<bom xmlns="http://cyclonedx.org/schema/bom/1.6"/>`))
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake := bdbatest.New(t)
			fake.AddProduct("image_amd64", attributes(digestHex, amd64), openssl)
			fake.AddProduct("image_arm64", attributes(digestHex, arm64), openssl)
			scanner := bdba.New(newClient(t, fake, tc.client...), fake.Group, bdba.WithPollInterval(time.Millisecond), bdba.WithScanTimeout(30*time.Second))
			require.NoError(t, scanner.Connect(t.Context()))
			target := sboms(amd64, arm64)

			tc.arrange(fake)
			report, err := scanner.Scan(t.Context(), request(digest, target))
			require.NoError(t, err, "the scan reports what bdba says in its own format")
			require.Equal(t, map[string]string{
				bdba.DetailProducts:      "1001,1002",
				bdba.DetailHistorical:    "2",
				bdba.DetailWithoutExport: "2",
			}, report.Details, "and says for how many products")
			for _, result := range report.Results {
				require.Len(t, result.Vulnerabilities, 1)
				require.Equal(t, bdba.RatingSource, result.Vulnerabilities[0].RatingSource, "read from the format of bdba itself")
				require.Len(t, result.Other, 1)
			}
			for _, made := range fake.Reports() {
				require.True(t, made.Deleted, "report %d (%s) is not left behind", made.ID, made.Type)
			}

			// What was wrong is over: the next scan reads the export again.
			fake.ReportsEndIn(bdbatest.ReportCycloneDX, bdbatest.ReportReady, "")
			fake.ReportsHold(bdbatest.ReportCycloneDX, nil)
			report, err = scanner.Scan(t.Context(), request(digest, target))
			require.NoError(t, err)
			require.NotContains(t, report.Details, bdba.DetailWithoutExport)
			require.Equal(t, "NVD", report.Results[0].Vulnerabilities[0].RatingSource)
		})
	}
}

func TestScanReadsTriagesFromTheAnalysisWhenBDBAExportsNone(t *testing.T) {
	fake := bdbatest.New(t)
	id := fake.AddProduct("image", attributes(digestHex, bdba.NoPlatform), openssl)
	fake.Triage(id, "openssl", "CVE-2021-3711", bdbatest.Triage{Reason: "NA", Description: "not built in"})
	fake.ReportsEndIn(bdbatest.ReportTriages, bdbatest.ReportFailed, "Out of memory")
	scanner := connected(t, fake)

	report, err := scanner.Scan(t.Context(), request(digest, sboms("")))
	require.NoError(t, err)
	require.Equal(t, "1", report.Details[bdba.DetailWithoutTriageExport])
	require.NotContains(t, report.Details, bdba.DetailWithoutExport)
	finding := report.Results[0].Vulnerabilities[0]
	require.Equal(t, "NVD", finding.RatingSource, "the finding is read from the export")
	require.Equal(t, "NA", finding.Assessment.Status, "and its triage from the format of bdba itself, with the reason as its status")
	require.Equal(t, "not built in", finding.Assessment.Comment)
	require.False(t, finding.Assessment.Automated)

	fake.ReportsEndIn(bdbatest.ReportTriages, bdbatest.ReportReady, "")
	report, err = scanner.Scan(t.Context(), request(digest, sboms("")))
	require.NoError(t, err)
	require.NotContains(t, report.Details, bdba.DetailWithoutTriageExport)
	require.Equal(t, "NA", report.Results[0].Vulnerabilities[0].Assessment.Status, "the same status with the report of triages as without")
	require.Contains(t, string(report.Results[0].Vulnerabilities[0].Assessment.Raw), `"state":"not_affected"`, "what bdba exports is in the raw form")
}

// TestScanThatRunsOutOfTimeWhileBDBAExports pins what a scan leaves behind that is cut
// off after BDBA has analysed the content, while it exports: the product, which the
// next scan finds and reads without an upload, and no report.
func TestScanThatRunsOutOfTimeWhileBDBAExports(t *testing.T) {
	// BDBA analyses at once, and makes no report however long it is asked.
	fake := bdbatest.New(t, bdbatest.WithProcessing(0))
	fake.SetComponents(zlib)
	fake.ReportsEndIn("", bdbatest.ReportBusy, "")
	// An export first asks about its reports after a second. A scan that may take less
	// runs out of time when the export begins to wait, at once and whatever the clock
	// does; the timeout only has to leave room for the upload.
	impatient := connected(t, fake, bdba.WithScanTimeout(900*time.Millisecond), bdba.WithPollInterval(time.Hour))
	target := file(scan.TargetKindArchive, "an archive")
	deleted := func(t *testing.T, reports int) {
		t.Helper()
		require.Len(t, fake.Reports(), reports)
		for _, made := range fake.Reports() {
			require.True(t, made.Deleted, "report %d (%s) is left behind at bdba", made.ID, made.Type)
		}
	}

	_, err := impatient.Scan(t.Context(), request(digest, target))
	require.ErrorIs(t, err, context.DeadlineExceeded, "the scan timed out: that is no export that failed")
	require.ErrorContains(t, err, "the scan ran out of time (scan timeout 900ms): bdba exports product 1001")
	require.Len(t, fake.Uploads(), 1, "the content was uploaded and analysed before the export")
	deleted(t, 2)

	// BDBA makes reports again, and the scan is repeated with the time it needs: it
	// finds the product, uploads nothing and leaves no report behind either.
	fake.ReportsEndIn("", bdbatest.ReportReady, "")
	patient := connected(t, fake)
	report, err := patient.Scan(t.Context(), request(digest, target))
	require.NoError(t, err)
	require.Len(t, fake.Uploads(), 1, "what was cut off was the export: the product is there, and it is read")
	require.Equal(t, map[string]string{bdba.DetailProducts: "1001"}, report.Details)
	require.Len(t, report.Results[0].Vulnerabilities, 1)
	deleted(t, 4)
}

func TestClientExport(t *testing.T) {
	fake := bdbatest.New(t, bdbatest.WithReportProcessing(3))
	id := fake.AddProduct("tool", nil, openssl, zlib)
	fake.Triage(id, "zlib", "CVE-2018-25032", bdbatest.Triage{Reason: "FP", Description: "another zlib"})
	client := newClient(t, fake)

	exported, err := client.Export(t.Context(), id, time.Millisecond)
	require.NoError(t, err)
	require.NoError(t, exported.NoTriages)
	found, skipped, err := cyclonedx.ParseVulnerabilitiesWithAnalysis(bytes.NewReader(exported.Document))
	require.NoError(t, err, "the document of the product is CycloneDX with vulnerabilities")
	require.Zero(t, skipped)
	require.Len(t, found, 2)
	require.Nil(t, found[0].Analysis, "the server writes analyses into the report of triages only")
	statements, _, err := cyclonedx.ParseVulnerabilitiesWithAnalysis(bytes.NewReader(exported.Triages), cyclonedx.IncludeUnrated())
	require.NoError(t, err)
	require.Len(t, statements, 1)
	require.Equal(t, "zlib", statements[0].PackageName)
	require.Equal(t, &cyclonedx.Analysis{State: cyclonedx.AnalysisFalsePositive, Detail: "another zlib"}, statements[0].Analysis)

	require.Equal(t, 4, fake.Count(http.MethodGet, "/api-v2/reports/1")-1, "asked until the report was made, then downloaded")
	require.Equal(t, 2, fake.Count(http.MethodDelete, "/api-v2/reports/"), "both reports are deleted")

	_, err = client.Export(t.Context(), id+1, time.Millisecond)
	require.ErrorIs(t, err, bdba.ErrNoExport, "a product bdba does not have")
	require.True(t, bdba.IsNotFound(err))
}

func TestClientExportFailures(t *testing.T) {
	t.Run("a server without the newer api", func(t *testing.T) {
		fake := bdbatest.New(t, bdbatest.WithoutAPIv2())
		id := fake.AddProduct("tool", nil, zlib)
		_, err := newClient(t, fake).Export(t.Context(), id, time.Millisecond)
		require.ErrorIs(t, err, bdba.ErrNoExport)
		require.True(t, bdba.IsNotFound(err), "%v", err)
		require.ErrorContains(t, err, "exporting product 1001")
		require.Equal(t, 1, fake.Count(http.MethodPost, "/api-v2/"), "asked once: not for the triages, and not again")
	})

	t.Run("a server without the report of triages gives the document of the product", func(t *testing.T) {
		fake := bdbatest.New(t, bdbatest.WithoutTriageReport())
		id := fake.AddProduct("tool", nil, zlib)
		exported, err := newClient(t, fake).Export(t.Context(), id, time.Millisecond)
		require.NoError(t, err)
		require.NotEmpty(t, exported.Document)
		require.Nil(t, exported.Triages)
		require.ErrorIs(t, exported.NoTriages, bdba.ErrNoExport)
		require.ErrorContains(t, exported.NoTriages, "status 400")
	})

	t.Run("a report of triages that fails gives the document of the product", func(t *testing.T) {
		fake := bdbatest.New(t)
		id := fake.AddProduct("tool", nil, zlib)
		fake.ReportsEndIn(bdbatest.ReportTriages, bdbatest.ReportFailed, "Out of memory")
		exported, err := newClient(t, fake).Export(t.Context(), id, time.Millisecond)
		require.NoError(t, err)
		require.NotEmpty(t, exported.Document)
		require.ErrorIs(t, exported.NoTriages, bdba.ErrNoExport)
		require.ErrorContains(t, exported.NoTriages, "bdba failed to make report 2: Out of memory")
		require.True(t, fake.Reports()[1].Deleted, "a report that failed is deleted as well")
	})

	t.Run("a report of the product that fails", func(t *testing.T) {
		fake := bdbatest.New(t)
		id := fake.AddProduct("tool", nil, zlib)
		fake.ReportsEndIn(bdbatest.ReportCycloneDX, bdbatest.ReportFailed, "Out of memory")
		_, err := newClient(t, fake).Export(t.Context(), id, time.Millisecond)
		require.ErrorIs(t, err, bdba.ErrNoExport)
		require.ErrorContains(t, err, "bdba failed to make report 1: Out of memory")
		for _, made := range fake.Reports() {
			require.True(t, made.Deleted, "report %d (%s): the report of triages was asked for and is not read", made.ID, made.Type)
			require.Zero(t, made.Downloads)
		}
	})

	t.Run("a report that is not made in time", func(t *testing.T) {
		fake := bdbatest.New(t)
		id := fake.AddProduct("tool", nil, zlib)
		fake.ReportsEndIn("", bdbatest.ReportCreated, "")
		started := time.Now()
		_, err := newClient(t, fake, bdba.WithReportTimeout(50*time.Millisecond)).Export(t.Context(), id, time.Millisecond)
		require.ErrorIs(t, err, bdba.ErrNoExport)
		require.NotErrorIs(t, err, context.DeadlineExceeded, "the call has time left: it is the report that took too long")
		require.ErrorContains(t, err, `bdba has not made report 1 within 50ms (status "CREATED")`)
		require.GreaterOrEqual(t, time.Since(started), 40*time.Millisecond)
		require.True(t, fake.Reports()[0].Deleted)
		require.True(t, fake.Reports()[1].Deleted)
	})

	t.Run("a call that runs out of time while the report is made", func(t *testing.T) {
		fake := bdbatest.New(t)
		id := fake.AddProduct("tool", nil, zlib)
		fake.ReportsEndIn("", bdbatest.ReportBusy, "")
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		_, err := newClient(t, fake).Export(ctx, id, time.Millisecond)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NotErrorIs(t, err, bdba.ErrNoExport, "nothing says that bdba would not have made the report")
		require.True(t, fake.Reports()[0].Deleted, "the report is deleted although the call is over")
		require.True(t, fake.Reports()[1].Deleted)
	})

	t.Run("a token bdba refuses", func(t *testing.T) {
		fake := bdbatest.New(t)
		id := fake.AddProduct("tool", nil, zlib)
		fake.SetAPIToken("another")
		_, err := newClient(t, fake).Export(t.Context(), id, time.Millisecond)
		require.ErrorIs(t, err, bdba.ErrUnauthorized)
		require.NotErrorIs(t, err, bdba.ErrNoExport, "nothing can be read with that token, in any format")
	})

	t.Run("a server that fails", func(t *testing.T) {
		fake := bdbatest.New(t)
		id := fake.AddProduct("tool", nil, zlib)
		fake.RejectNext(1, http.StatusInternalServerError, "")
		_, err := newClient(t, fake).Export(t.Context(), id, time.Millisecond)
		var failure *bdba.APIError
		require.ErrorAs(t, err, &failure)
		require.Equal(t, http.StatusInternalServerError, failure.Status)
		require.NotErrorIs(t, err, bdba.ErrNoExport, "a server that fails is not one that has no export")
	})

	t.Run("a server that turns requests away for longer than the call waits", func(t *testing.T) {
		fake := bdbatest.New(t)
		id := fake.AddProduct("tool", nil, zlib)
		fake.RejectNext(1, http.StatusTooManyRequests, "3600")
		_, err := newClient(t, fake).Export(t.Context(), id, time.Millisecond)
		require.ErrorIs(t, err, scan.ErrBusy)
		require.NotErrorIs(t, err, bdba.ErrNoExport)
	})

	t.Run("a request that is turned away is sent again", func(t *testing.T) {
		fake := bdbatest.New(t)
		id := fake.AddProduct("tool", nil, zlib)
		fake.RejectNext(1, http.StatusServiceUnavailable, "1")
		exported, err := newClient(t, fake).Export(t.Context(), id, time.Millisecond)
		require.NoError(t, err)
		require.NotEmpty(t, exported.Document)
		require.Len(t, fake.Reports(), 2, "the request that was turned away made no report")
	})
}

func TestClientExportOfAnswersItCannotRead(t *testing.T) {
	var (
		mu      sync.Mutex
		lengths []int64
		chunked []bool
		answers = map[string]string{}
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodPost {
			lengths = append(lengths, r.ContentLength)
			chunked = append(chunked, len(r.TransferEncoding) > 0)
		}
		_, _ = w.Write([]byte(answers[r.Method+" "+r.URL.Path]))
	}))
	t.Cleanup(server.Close)
	client, err := bdba.NewClient(server.URL, "token", httpClient(t))
	require.NoError(t, err)
	answer := func(request, with string) {
		mu.Lock()
		defer mu.Unlock()
		answers[request] = with
	}

	answer("POST /api-v2/products/1/report", `{"_links":[]}`)
	_, err = client.Export(t.Context(), 1, time.Millisecond)
	require.ErrorIs(t, err, bdba.ErrNoExport)
	require.ErrorContains(t, err, "names no report")

	answer("POST /api-v2/products/1/report", `<html>maintenance</html>`)
	_, err = client.Export(t.Context(), 1, time.Millisecond)
	require.ErrorIs(t, err, bdba.ErrNoExport)
	require.ErrorContains(t, err, "something that cannot be read")

	answer("POST /api-v2/products/1/report", `{"reportId":7}`)
	answer("GET /api-v2/reports/7", `[]`)
	_, err = client.Export(t.Context(), 1, time.Millisecond)
	require.ErrorIs(t, err, bdba.ErrNoExport)
	require.ErrorContains(t, err, "bdba answered GET /api-v2/reports/7 with something that cannot be read")

	// A status that is no end is one of a report on its way; whatever the download
	// holds is the document.
	answer("GET /api-v2/reports/7", `{"status":"READY"}`)
	answer("GET /api-v2/reports/7/download", `{"bomFormat":"CycloneDX"}`)
	exported, err := client.Export(t.Context(), 1, time.Millisecond)
	require.NoError(t, err)
	require.JSONEq(t, `{"bomFormat":"CycloneDX"}`, string(exported.Document))
	require.JSONEq(t, `{"bomFormat":"CycloneDX"}`, string(exported.Triages))

	mu.Lock()
	defer mu.Unlock()
	for i, length := range lengths {
		require.Positive(t, length, "request %d for a report says how long it is", i)
		require.False(t, chunked[i], "and is not sent in chunks")
	}
}
