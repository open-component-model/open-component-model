package blackduck_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/blackduck"
	"ocm.software/open-component-model/bindings/go/scan/blackduck/blackducktest"
	"ocm.software/open-component-model/bindings/go/scan/service"
)

// listed returns what a scanner that reads no SBOM report says about the artifact of
// the tests: the findings of the list of vulnerable components alone.
func listed(t *testing.T, fake *blackducktest.Server) []scan.VulnerabilityFinding {
	t.Helper()
	report, err := listOnly(t, fake).Scan(t.Context(), request(t, digest))
	require.NoError(t, err)
	return report.Results[0].Vulnerabilities
}

func TestScanReadsTheRatingsFromTheReport(t *testing.T) {
	fake := blackducktest.New(t)
	fake.SetFindings(
		// A BDSA entry with a vector, a related CVE and a package URL.
		openssl,
		// A CVE without a vector.
		zlib,
		// No score: the report has a severity only.
		busybox,
		// A component black duck knows no version of: "Unknown" in the report.
		blackducktest.Finding{
			Component: "libfoo", ID: "CVE-2024-0200", BaseScore: new(3.1), Severity: "LOW", PackageURL: "pkg:generic/libfoo",
			Vector: "CVSS:3.1/AV:N/AC:H/PR:N/UI:N/S:U/C:L/I:N/A:N",
		},
		// One component version with two origins: twice in the report.
		blackducktest.Finding{Component: "curl", Version: "7.79.0", OriginID: "curl/7.79.0-r1", ID: "CVE-2024-0300", BaseScore: new(6.0), Severity: "MEDIUM"},
		blackducktest.Finding{Component: "curl", Version: "7.79.0", OriginID: "curl/7.79.0-r0", ID: "CVE-2024-0300", BaseScore: new(6.0), Severity: "MEDIUM"},
		// Neither score nor severity: no finding, whatever the report says.
		blackducktest.Finding{Component: "musl", Version: "1.2.2", ID: "CVE-2024-0100"},
	)
	scanner := connected(t, fake)

	req := request(t, digest)
	report, err := scanner.Scan(t.Context(), req)
	require.NoError(t, err)
	require.NoError(t, service.ValidateReport(report, &req.Target, []scan.FindingType{scan.FindingTypeVulnerability}))
	require.Equal(t, map[string]string{
		blackduck.DetailImported:          "true",
		blackduck.DetailReport:            blackduck.ReportCycloneDX16,
		blackduck.DetailReportFindings:    "5",
		scan.DetailUnratedVulnerabilities: "1",
		blackduck.DetailUnknownVersions:   "1",
		blackduck.DetailDuplicates:        "1",
	}, report.Details)
	require.Nil(t, report.Results[0].SBOM, "black duck is given SBOMs and returns none")

	findings := byID(t, report)
	require.Len(t, findings, 5)

	bdsa := findings["BDSA-2021-3475"]
	assert.Equal(t, "AV:L/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H", bdsa.CVSSVector, "the vector is in the report only")
	assert.InDelta(t, 8.4, *bdsa.CVSSScore, 0)
	assert.Equal(t, "HIGH", bdsa.Severity)
	assert.Equal(t, "A buffer overflow in the SM2 decryption.", bdsa.Summary)
	assert.Empty(t, bdsa.URLs, "no advisory is known for an id that is no CVE")
	// What the report is never asked about.
	assert.Equal(t, "OpenSSL", bdsa.PackageName)
	assert.Equal(t, "1.1.1k", bdsa.PackageVersion)
	assert.Equal(t, "pkg:generic/openssl@1.1.1k", bdsa.PURL)
	assert.Equal(t, []string{"CVE-2021-3711"}, bdsa.Aliases, "the related vulnerability is said by the list of vulnerable components")
	assert.Equal(t, "blackduck", bdsa.RatingSource)
	require.NotNil(t, bdsa.Assessment)
	assert.Equal(t, "NEW", bdsa.Assessment.Status, "the remediation is black duck's literal, not the analysis of the report")
	assert.JSONEq(t, `"`+blackducktest.DefaultUser+`"`, rawMember(t, bdsa.Assessment.Raw, "remediationUpdatedBy"))

	cve := findings["CVE-2018-25032"]
	assert.InDelta(t, 7.5, *cve.CVSSScore, 0)
	assert.Empty(t, cve.CVSSVector)
	assert.Equal(t, []string{"https://nvd.nist.gov/vuln/detail/CVE-2018-25032"}, cve.URLs, "as for every scanner whose document is read by the shared reader")

	unscored := findings["CVE-2021-42374"]
	assert.Nil(t, unscored.CVSSScore)
	assert.Equal(t, "MEDIUM", unscored.Severity)

	unversioned := findings["CVE-2024-0200"]
	assert.Equal(t, blackduck.UnknownVersion, unversioned.PackageVersion)
	assert.Equal(t, "AV:N/AC:H/PR:N/UI:N/S:U/C:L/I:N/A:N", unversioned.CVSSVector, `"Unknown" in the report is the component without a version`)

	assert.NotContains(t, findings, "CVE-2024-0100")

	t.Run("the report is asked for as the client is told, read once and removed", func(t *testing.T) {
		reports := fake.Reports()
		require.Len(t, reports, 1)
		require.Equal(t, blackducktest.Report{
			Project: project, Version: digestHex, Kind: blackduck.ReportCycloneDX16, Status: "COMPLETED", Downloaded: 1, Deleted: true,
		}, reports[0])
	})

	t.Run("everything else is what the list of vulnerable components says", func(t *testing.T) {
		plain := listed(t, fake)
		require.Len(t, plain, len(report.Results[0].Vulnerabilities))
		for i, finding := range report.Results[0].Vulnerabilities {
			finding.CVSSVector, finding.URLs = "", nil
			require.Equal(t, plain[i], finding, "black duck says the same in both places: only vector and advisories are new")
		}
	})
}

func TestScanWithoutAVulnerabilityInTheReport(t *testing.T) {
	// 2025.10: what is new, ignored or a duplicate is not in the report.
	fake := blackducktest.New(t, blackducktest.WithVersion("2025.10.1"))
	fake.SetFindings(openssl, zlib, busybox)
	scanner := connected(t, fake)

	report, err := scanner.Scan(t.Context(), request(t, digest))
	require.NoError(t, err)
	require.Equal(t, "0", report.Details[blackduck.DetailReportFindings])
	require.Equal(t, listed(t, fake), report.Results[0].Vulnerabilities, "nothing is new: the findings are those of the list")

	fake.Remediate(project, digestHex, "OpenSSL", "BDSA-2021-3475", blackducktest.Remediation{Status: "REMEDIATION_REQUIRED", By: "jane"})
	fake.Remediate(project, digestHex, "zlib", "CVE-2018-25032", blackducktest.Remediation{Status: "IGNORED", By: "jane"})
	fake.Remediate(project, digestHex, "BusyBox", "CVE-2021-42374", blackducktest.Remediation{Status: "NOT_AFFECTED", By: "jane"})
	report, err = scanner.Scan(t.Context(), request(t, digest))
	require.NoError(t, err)
	findings := byID(t, report)
	require.Len(t, findings, 3, "what the report leaves out is still a finding")
	require.Equal(t, "2", report.Details[blackduck.DetailReportFindings])
	require.NotEmpty(t, findings["BDSA-2021-3475"].CVSSVector)
	require.Equal(t, "REMEDIATION_REQUIRED", findings["BDSA-2021-3475"].Assessment.Status)
	require.Empty(t, findings["CVE-2018-25032"].URLs, "ignored: not in the report")
	require.Equal(t, "IGNORED", findings["CVE-2018-25032"].Assessment.Status)

	// Black Duck writes what is not affected into the report, with the analysis state
	// not_affected: the finding takes what the report says about it like any other.
	require.Equal(t, "NOT_AFFECTED", findings["CVE-2021-42374"].Assessment.Status)
	require.Equal(t, []string{"https://nvd.nist.gov/vuln/detail/CVE-2021-42374"}, findings["CVE-2021-42374"].URLs,
		"a vulnerability the report lists as not affected is read, not left out")
}

func TestScanDoesWithoutTheReport(t *testing.T) {
	garbage := func([]byte) []byte { return []byte("no document at all") }
	nameless := func(document []byte) []byte {
		return []byte(strings.ReplaceAll(string(document), `"name":"zlib"`, `"name":""`))
	}
	tests := []struct {
		name    string
		server  []blackducktest.Option
		scanner []blackduck.Option
		prepare func(fake *blackducktest.Server)
		reason  string
		// asked tells whether the report was requested, and so has to be removed.
		asked bool
	}{
		{name: "a server that knows no sbom reports", server: []blackducktest.Option{blackducktest.WithoutReports()}, reason: "status 404"},
		{
			name: "a server that refuses the request", reason: "status 403",
			prepare: func(fake *blackducktest.Server) {
				fake.RejectNextTo(http.MethodPost, "/sbom-reports", 1, http.StatusForbidden, "")
			},
		},
		{
			name: "a server that fails at it", reason: "status 500",
			prepare: func(fake *blackducktest.Server) {
				fake.RejectNextTo(http.MethodPost, "/sbom-reports", 1, http.StatusInternalServerError, "")
			},
		},
		{
			name: "a report black duck fails to write", reason: "black duck failed to write the CYCLONEDX_16 report", asked: true,
			prepare: func(fake *blackducktest.Server) { fake.ReportsEndIn("FAILED") },
		},
		{
			name: "a report that is not written in time", reason: "black duck did not write the report within 50ms", asked: true,
			server:  []blackducktest.Option{blackducktest.WithReportProcessing(1 << 30)},
			scanner: []blackduck.Option{blackduck.WithReportTimeout(50 * time.Millisecond)},
		},
		{
			name: "a report that is no document", reason: "the CYCLONEDX_16 report black duck wrote cannot be read", asked: true,
			prepare: func(fake *blackducktest.Server) { fake.ReportsHold(garbage) },
		},
		{
			name: "a report the shared reader cannot read", reason: "which has no name", asked: true,
			prepare: func(fake *blackducktest.Server) { fake.ReportsHold(nameless) },
		},
		{
			name: "a download that cannot be had", reason: "downloading the CYCLONEDX_16 report", asked: true,
			prepare: func(fake *blackducktest.Server) {
				fake.RejectNextTo(http.MethodGet, "/download.zip", 1, http.StatusNotFound, "")
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake := blackducktest.New(t, tc.server...)
			fake.SetFindings(openssl, zlib, busybox)
			scanner := connected(t, fake, tc.scanner...)
			// The first scan imports; the one that is looked at only reads.
			_, err := scanner.Scan(t.Context(), request(t, digest))
			require.NoError(t, err)
			before := len(fake.Reports())
			if tc.prepare != nil {
				tc.prepare(fake)
			}

			req := request(t, digest)
			report, err := scanner.Scan(t.Context(), req)
			require.NoError(t, err, "a scan does not fail for the report")
			require.NoError(t, service.ValidateReport(report, &req.Target, []scan.FindingType{scan.FindingTypeVulnerability}))
			require.Contains(t, report.Details[blackduck.DetailReportFallback], tc.reason, "the scan says that it did without the report, and why")
			require.NotContains(t, report.Details, blackduck.DetailReport)
			require.NotContains(t, report.Details, blackduck.DetailReportFindings)
			require.Equal(t, listed(t, fake), report.Results[0].Vulnerabilities, "the findings are those of the list of vulnerable components")

			reports := fake.Reports()[before:]
			if !tc.asked {
				require.Empty(t, reports)
				return
			}
			require.Len(t, reports, 1)
			require.True(t, reports[0].Deleted, "a report that was asked for is removed, also when it was of no use")
		})
	}

	t.Run("the reason is cut to what a detail holds", func(t *testing.T) {
		fake := blackducktest.New(t)
		fake.SetFindings(zlib)
		scanner := connected(t, fake)
		blackduck.SetReportParser(scanner, func(io.Reader) ([]scan.VulnerabilityFinding, int, error) {
			return nil, 0, errors.New(strings.Repeat("ä", 1000))
		})
		report, err := scanner.Scan(t.Context(), request(t, digest))
		require.NoError(t, err)
		reason := report.Details[blackduck.DetailReportFallback]
		require.LessOrEqual(t, len(reason), 300)
		require.True(t, strings.HasSuffix(reason, "ä"), "not cut within a character")
	})

	t.Run("a component the report gives no version is no reason to do without it", func(t *testing.T) {
		// Black Duck is documented to write "Unknown" for a version it does not know.
		// Should it write none, the report is read all the same.
		fake := blackducktest.New(t)
		fake.SetFindings(openssl, zlib, busybox)
		fake.ReportsHold(func(document []byte) []byte {
			return []byte(strings.ReplaceAll(string(document), `"version":"1.2.11"`, `"version":""`))
		})
		scanner := connected(t, fake)
		report, err := scanner.Scan(t.Context(), request(t, digest))
		require.NoError(t, err)
		require.NotContains(t, report.Details, blackduck.DetailReportFallback)
		require.Equal(t, blackduck.DefaultReport, report.Details[blackduck.DetailReport])
		require.Equal(t, "2", report.Details[blackduck.DetailReportFindings], "the two findings the report names as the list does")
		require.Equal(t, "1", report.Details[blackduck.DetailReportUnmatched],
			"the list knows the version of the third: what the report says about a component without one is about no finding")
		require.NotEmpty(t, byID(t, report)["BDSA-2021-3475"].CVSSVector)
	})
}

func TestScanFailsForWhatFailsEveryCall(t *testing.T) {
	setup := func(t *testing.T) (*blackducktest.Server, *blackduck.Scanner) {
		t.Helper()
		fake := blackducktest.New(t)
		fake.SetFindings(zlib)
		scanner := blackduck.New(newClient(t, fake, blackduck.WithRetryBudget(0)),
			blackduck.WithPollInterval(time.Millisecond), blackduck.WithScanTimeout(30*time.Second))
		require.NoError(t, scanner.Connect(t.Context()))
		_, err := scanner.Scan(t.Context(), request(t, digest))
		require.NoError(t, err)
		return fake, scanner
	}

	t.Run("black duck turns the request for the report away", func(t *testing.T) {
		fake, scanner := setup(t)
		fake.RejectNextTo(http.MethodPost, "/sbom-reports", 1, http.StatusTooManyRequests, "60")
		_, err := scanner.Scan(t.Context(), request(t, digest))
		require.ErrorIs(t, err, scan.ErrBusy, "a black duck that takes no requests is busy, not without reports")
	})

	t.Run("black duck refuses the api token", func(t *testing.T) {
		fake, scanner := setup(t)
		fake.RejectNextTo(http.MethodPost, "/sbom-reports", 2, http.StatusUnauthorized, "")
		_, err := scanner.Scan(t.Context(), request(t, digest))
		require.ErrorIs(t, err, blackduck.ErrNotReady)
	})

	t.Run("the scan runs out of time while the report is written", func(t *testing.T) {
		fake := blackducktest.New(t, blackducktest.WithReportProcessing(1<<30))
		fake.SetFindings(zlib)
		// The report may take longer than the scan as a whole.
		scanner := connected(t, fake, blackduck.WithScanTimeout(300*time.Millisecond), blackduck.WithReportTimeout(time.Minute))
		_, err := scanner.Scan(t.Context(), request(t, digest))
		require.ErrorIs(t, err, context.DeadlineExceeded, "the end of the scan is no reason to report without the report")
		reports := fake.Reports()
		require.Len(t, reports, 1)
		require.True(t, reports[0].Deleted, "the report nobody waits for any more is removed")
	})
}

// calls names the requests the fake server received from the given one on, each by
// its method and the kind of resource it was about.
func calls(fake *blackducktest.Server, from int) []string {
	kinds := []string{
		"/vulnerable-bom-components", "/sbom-reports", "/download.zip", "/remediation", "/latest-scan-summary",
		"/api/codelocations", "/api/projects", "/api/scan/data", "/api/tokens/authenticate",
	}
	var named []string
	for _, request := range fake.Requests()[from:] {
		kind := request.Path
		switch {
		case strings.Contains(request.Path, "/bom-status/"):
			kind = "/bom-status/{scan}"
		case strings.Contains(request.Path, "/reports/") && !strings.HasSuffix(request.Path, "/download.zip"):
			kind = "/reports/{report}"
		case strings.HasSuffix(request.Path, "/versions"):
			kind = "/versions"
		default:
			for _, suffix := range kinds {
				if strings.HasSuffix(request.Path, suffix) {
					kind = suffix
					break
				}
			}
		}
		named = append(named, request.Method+" "+kind)
	}
	return named
}

// TestCallsOfAScanAndOfAWrite pins what reading an artifact Black Duck already has, and
// writing a remediation, cost in requests: the rate limit of an installation is spent
// on them.
func TestCallsOfAScanAndOfAWrite(t *testing.T) {
	fake := blackducktest.New(t)
	fake.SetFindings(openssl, zlib)
	scanner := connected(t, fake)
	findings := scanned(t, scanner)

	from := len(fake.Requests())
	scanned(t, scanner)
	require.Equal(t, []string{
		"GET /versions",
		"GET /api/codelocations",
		"GET /latest-scan-summary",
		"GET /bom-status/{scan}",
		"GET /vulnerable-bom-components",
		"POST /sbom-reports",
		// As often as the report is not written yet, once here.
		"GET /reports/{report}",
		"GET /reports/{report}",
		"GET /download.zip",
		"DELETE /reports/{report}",
	}, calls(fake, from), "a scan that only reads, with the report")

	from = len(fake.Requests())
	_, err := listOnly(t, fake).Scan(t.Context(), request(t, digest))
	require.NoError(t, err)
	require.Equal(t, []string{
		// A scanner that has not seen the project yet looks it up, once.
		"POST /api/tokens/authenticate",
		"GET /api/current-version",
		"GET /api/projects",
		"GET /versions",
		"GET /api/codelocations",
		"GET /latest-scan-summary",
		"GET /bom-status/{scan}",
		"GET /vulnerable-bom-components",
	}, calls(fake, from), "a scan that only reads, without the report")

	from = len(fake.Requests())
	written(t, scanner, decide(t, findings["BDSA-2021-3475"], "IGNORED", odgComment), decide(t, findings["CVE-2018-25032"], "IGNORED", odgComment))
	require.Equal(t, []string{
		"GET /versions",
		"GET /vulnerable-bom-components",
		"PUT /remediation",
		"PUT /remediation",
	}, calls(fake, from), "a write: the version, what black duck holds, and one request per remediation that differs")

	from = len(fake.Requests())
	written(t, scanner, decide(t, findings["BDSA-2021-3475"], "IGNORED", odgComment))
	require.Equal(t, []string{"GET /versions", "GET /vulnerable-bom-components"}, calls(fake, from), "a write that changes nothing")
}

// TestReportReaderSeam drives the scanner with readers of the report that return what
// the test says: what the scanner does with the findings of a report, whichever reader
// of the shared package returns them.
func TestReportReaderSeam(t *testing.T) {
	score := func(value float64) *float64 { return &value }
	fake := blackducktest.New(t)
	fake.SetFindings(
		openssl, zlib, busybox,
		blackducktest.Finding{Component: "libfoo", ID: "CVE-2024-0200", BaseScore: new(3.1), Severity: "LOW"},
		blackducktest.Finding{Component: "libbar", ID: "CVE-2024-0201", BaseScore: new(3.1), Severity: "LOW"},
	)
	scanner := connected(t, fake)
	var read []byte
	blackduck.SetReportParser(scanner, func(document io.Reader) ([]scan.VulnerabilityFinding, int, error) {
		var err error
		read, err = io.ReadAll(document)
		return []scan.VulnerabilityFinding{
			// Everything a reader can say, about a finding the list has less about.
			{
				PackageName: "zlib", PackageVersion: "1.2.11", CVE: "CVE-2018-25032", PURL: "pkg:generic/zlib@1.2.11",
				Aliases: []string{"GHSA-jc36-42cf-vqwj", "CVE-2018-25032"}, CVSSScore: score(8.1), CVSSVector: "AV:N/AC:H/PR:N/UI:N/S:U/C:H/I:H/A:H",
				Severity: "CRITICAL", RatingSource: "NVD", Summary: "As the report words it.", Recommendation: "Upgrade to 1.2.12.",
				URLs: []string{"https://example.org/advisory"},
			},
			// The same finding again, as for another origin: the first one counts.
			{PackageName: "zlib", PackageVersion: "1.2.11", CVE: "CVE-2018-25032", CVSSScore: score(1.0), Severity: "LOW"},
			// A rating without a score, a description that is empty, another package URL.
			{PackageName: "OpenSSL", PackageVersion: "1.1.1k", CVE: "BDSA-2021-3475", PURL: "pkg:other/openssl@1", Severity: "LOW", CVSSVector: "AV:N"},
			// A vulnerability that is not affecting, as a reader that keeps the analysis returns it.
			{PackageName: "BusyBox", PackageVersion: "1.33.1", CVE: "CVE-2021-42374", CVSSScore: score(5.5), Severity: "MEDIUM"},
			// A component without a version, as a reader that allows them returns it, and
			// as black duck is documented to write it.
			{PackageName: "libfoo", PackageVersion: "", CVE: "CVE-2024-0200", CVSSScore: score(3.1), CVSSVector: "AV:L"},
			{PackageName: "libbar", PackageVersion: "Unknown", CVE: "CVE-2024-0201", CVSSScore: score(3.1), CVSSVector: "AV:P"},
			// Vulnerabilities the list of vulnerable components does not have.
			{PackageName: "zlib", PackageVersion: "1.2.12", CVE: "CVE-2018-25032", CVSSScore: score(7.5)},
			{PackageName: "nginx", PackageVersion: "1.21.0", CVE: "CVE-2024-1000", CVSSScore: score(9.1)},
		}, 3, err
	})

	report, err := scanner.Scan(t.Context(), request(t, digest))
	require.NoError(t, err)
	require.Contains(t, string(read), `"bomFormat":"CycloneDX"`, "the reader is given the document of the report")
	require.Equal(t, "5", report.Details[blackduck.DetailReportFindings])
	require.Equal(t, "2", report.Details[blackduck.DetailReportUnmatched], "what the report has beyond the list is counted")
	findings := byID(t, report)
	require.Len(t, findings, 5, "and is no finding")

	cve := findings["CVE-2018-25032"]
	assert.InDelta(t, 8.1, *cve.CVSSScore, 0)
	assert.Equal(t, "AV:N/AC:H/PR:N/UI:N/S:U/C:H/I:H/A:H", cve.CVSSVector)
	assert.Equal(t, "CRITICAL", cve.Severity)
	assert.Equal(t, "As the report words it.", cve.Summary)
	assert.Equal(t, "Upgrade to 1.2.12.", cve.Recommendation)
	assert.Equal(t, []string{"https://example.org/advisory"}, cve.URLs)
	assert.Equal(t, "pkg:generic/zlib@1.2.11", cve.PURL, "the list gives no package URL for it")
	assert.Equal(t, []string{"GHSA-jc36-42cf-vqwj"}, cve.Aliases, "an alias is never the id itself")
	assert.Equal(t, "blackduck", cve.RatingSource)

	bdsa := findings["BDSA-2021-3475"]
	assert.InDelta(t, 8.4, *bdsa.CVSSScore, 0, "without a score in the report the rating of the list stays as a whole")
	assert.Equal(t, "HIGH", bdsa.Severity)
	assert.Empty(t, bdsa.CVSSVector)
	assert.Equal(t, "A buffer overflow in the SM2 decryption.", bdsa.Summary)
	assert.Equal(t, "pkg:generic/openssl@1.1.1k", bdsa.PURL, "the package URL of the list stays: rescorings are matched by it")
	assert.Equal(t, []string{"CVE-2021-3711"}, bdsa.Aliases)

	assert.InDelta(t, 5.5, *findings["CVE-2021-42374"].CVSSScore, 0)
	assert.Equal(t, "AV:L", findings["CVE-2024-0200"].CVSSVector, "no version is the unknown version")
	assert.Equal(t, "AV:P", findings["CVE-2024-0201"].CVSSVector, `"Unknown" is the unknown version`)
	for id, finding := range findings {
		require.NotNil(t, finding.Assessment, id)
		require.Equal(t, "NEW", finding.Assessment.Status, "%s: the assessment is never the report's", id)
	}
}
