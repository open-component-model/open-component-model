package blackduck_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	typesv1 "ocm.software/open-component-model/bindings/go/configuration/types/v1"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/blackduck"
	"ocm.software/open-component-model/bindings/go/scan/blackduck/blackducktest"
	blackduckv1alpha1 "ocm.software/open-component-model/bindings/go/scan/blackduck/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/scan/cyclonedx"
	"ocm.software/open-component-model/bindings/go/scan/scantest"
	"ocm.software/open-component-model/bindings/go/scan/service"
)

func TestScannerKeepsTheScannerContract(t *testing.T) {
	servers := map[string][]blackducktest.Option{
		"with the sbom report":               nil,
		"on a server without sbom reports":   {blackducktest.WithoutReports()},
		"with a report without what is new":  {blackducktest.WithVersion("2025.10.1")},
		"with a report of an old server":     {blackducktest.WithVersion("2024.7.0")},
		"with a report that lists no issues": {blackducktest.WithoutReportVulnerabilities()},
	}
	for name, options := range servers {
		t.Run(name, func(t *testing.T) {
			newScanner := func(t *testing.T) scan.Scanner {
				t.Helper()
				fake := blackducktest.New(t, options...)
				fake.SetFindings(openssl, zlib, busybox)
				return connected(t, fake)
			}
			scantest.Run(t, newScanner, scantest.NewFixtures(t))
			status := "NOT_AFFECTED"
			if name == "with a report of an old server" {
				// The status came with 2025.1.0.
				status = "MITIGATED"
			}
			scantest.RunWriter(t, newScanner, scantest.NewFixtures(t), scantest.Writeback{Status: status})
		})
	}
}

func TestCapabilities(t *testing.T) {
	fake := blackducktest.New(t, blackducktest.WithVersion("2025.10.1"))
	scanner := newScanner(t, fake)

	_, err := scanner.Capabilities(t.Context())
	require.ErrorIs(t, err, blackduck.ErrNotReady, "not ready before the first authentication")
	require.ErrorIs(t, err, scan.ErrNotReady)
	require.ErrorContains(t, err, "it has not authenticated with black duck yet")

	require.NoError(t, scanner.Connect(t.Context()))
	requests := len(fake.Requests())
	for range 3 {
		declared, err := scanner.Capabilities(t.Context())
		require.NoError(t, err)
		require.Equal(t, scan.Capabilities{
			Name:         "blackduck",
			Version:      "2025.10.1",
			FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
			TargetKinds:  []scan.TargetKind{scan.TargetKindSBOM},
			ChangeFeed:   true,
			Writeback:    true,
		}, declared)
		require.True(t, declared.SBOMOnly())
	}
	require.Len(t, fake.Requests(), requests, "the capabilities are answered from what the connection found: no request")
}

func TestFirstScanImportsOneMergedDocumentAndWaitsUntilItIsProcessed(t *testing.T) {
	// The version appears late, the scan is read for a while, the BOM takes its time.
	fake := blackducktest.New(t, blackducktest.WithCreationDelay(2), blackducktest.WithProcessing(3, 4))
	fake.SetFindings(openssl, zlib)
	scanner := connected(t, fake)
	req := request(t, digest)

	report, err := scanner.Scan(t.Context(), req)
	require.NoError(t, err)

	imports := fake.Imports()
	require.Len(t, imports, 1, "the two platform documents are imported as one")
	require.Equal(t, project, imports[0].Project)
	require.Equal(t, digestHex, imports[0].Version, "the version is the digest of the artifact")
	require.Equal(t, blackducktest.MediaTypeCycloneDX, imports[0].MediaType)
	require.Equal(t, project+"-"+digestHex+".json", imports[0].FileName)
	require.Equal(t, project+"/"+digestHex, imports[0].ScanName, "black duck names the scan after what the document says it is about")
	merged, err := cyclonedx.Merge(project+"/"+digestHex, documents(t, req.Target)...)
	require.NoError(t, err)
	require.Equal(t, string(merged), string(imports[0].Document), "the document is the merge of the parts under the name of the scan")

	require.Equal(t, scan.TargetKindSBOM, report.Target)
	require.Equal(t, blackducktest.DefaultVersion, report.ScannerVersion)
	require.True(t, report.DBUpdatedAt.IsZero())
	require.Equal(t, map[string]string{
		blackduck.DetailImported:       "true",
		blackduck.DetailReport:         blackduck.ReportCycloneDX16,
		blackduck.DetailReportFindings: "2",
	}, report.Details)
	findings := byID(t, report)
	require.Len(t, findings, 2, "the vulnerable components are there only when the BOM is built: the scan waited")
	require.Nil(t, report.Results[0].SBOM)

	require.GreaterOrEqual(t, fake.Count(http.MethodGet, "/latest-scan-summary"), 4, "asked until the scan was read")
	require.GreaterOrEqual(t, fake.Count(http.MethodGet, "/versions"), 3, "asked until the version existed")

	t.Run("a second scan of the same digest imports nothing and reads", func(t *testing.T) {
		again, err := scanner.Scan(t.Context(), request(t, digest))
		require.NoError(t, err)
		require.Len(t, fake.Imports(), 1)
		require.Equal(t, map[string]string{blackduck.DetailReport: blackduck.ReportCycloneDX16, blackduck.DetailReportFindings: "2"},
			again.Details, "nothing imported, nothing left out")
		require.Equal(t, report.Results, again.Results)
	})

	t.Run("another digest is another version of the one project", func(t *testing.T) {
		_, err := scanner.Scan(t.Context(), request(t, "sha256:"+otherHex))
		require.NoError(t, err)
		require.Len(t, fake.Imports(), 2)
		require.Equal(t, []string{digestHex, otherHex}, fake.Versions(project))
	})
}

func TestScanAuthenticatesAgainWhenItsTokenEnded(t *testing.T) {
	fake := blackducktest.New(t)
	fake.SetFindings(zlib)
	scanner := connected(t, fake)
	first, err := scanner.Scan(t.Context(), request(t, digest))
	require.NoError(t, err)
	require.Equal(t, 1, fake.Count(http.MethodPost, "/api/tokens/authenticate"))

	// The bearer token ends between two scans: the next request is answered 401.
	fake.ExpireTokens()
	second, err := scanner.Scan(t.Context(), request(t, digest))
	require.NoError(t, err)
	require.Equal(t, first.Results, second.Results)
	require.Equal(t, 2, fake.Count(http.MethodPost, "/api/tokens/authenticate"), "authenticated again, once")
	_, err = scanner.Capabilities(t.Context())
	require.NoError(t, err, "a token that ended is no refused api token: the scanner stays ready")
}

// TestDriverLinksNoTestServer pins that the driver does not import the Black Duck
// server for tests, nor anything else that is made for tests: only test files do.
func TestDriverLinksNoTestServer(t *testing.T) {
	output, err := exec.CommandContext(t.Context(), "go", "list", "-deps", ".").Output()
	require.NoError(t, err)
	for dependency := range strings.Lines(string(output)) {
		dependency = strings.TrimSpace(dependency)
		for _, forTests := range []string{"/blackducktest", "/scantest", "net/http/httptest", "github.com/stretchr/testify"} {
			require.NotContains(t, dependency, forTests, "the driver links %s", dependency)
		}
		require.NotEqual(t, "testing", dependency, "the driver links the testing package")
	}
}

// TestFindings is about what the list of vulnerable components says: its scanner reads
// no SBOM report.
func TestFindings(t *testing.T) {
	fake := blackducktest.New(t)
	fake.SetFindings(
		// A BDSA entry with both scores and a related CVE.
		openssl,
		// Only a base score, no related entry, no package URL.
		zlib,
		// No score: the severity stands in, in upper case.
		busybox,
		// Neither score nor severity: nothing to rate it by.
		blackducktest.Finding{Component: "musl", Version: "1.2.2", ID: "CVE-2024-0100"},
		// A score that is none.
		blackducktest.Finding{Component: "musl", Version: "1.2.2", ID: "CVE-2024-0101", OverallScore: new(11.0), BaseScore: new(5.5), Severity: "MEDIUM"},
		// A component black duck does not know the version of.
		blackducktest.Finding{Component: "libfoo", ID: "CVE-2024-0200", BaseScore: new(3.1), Severity: "LOW"},
		// One component version with two origins.
		blackducktest.Finding{Component: "curl", Version: "7.79.0", OriginID: "curl/7.79.0-r1", ID: "CVE-2024-0300", BaseScore: new(6.0), Severity: "MEDIUM"},
		blackducktest.Finding{Component: "curl", Version: "7.79.0", OriginID: "curl/7.79.0-r0", ID: "CVE-2024-0300", BaseScore: new(6.0), Severity: "MEDIUM"},
	)
	scanner := listOnly(t, fake)

	report, err := scanner.Scan(t.Context(), request(t, digest))
	require.NoError(t, err)
	require.Equal(t, map[string]string{
		blackduck.DetailImported:          "true",
		scan.DetailUnratedVulnerabilities: "1",
		blackduck.DetailUnknownVersions:   "1",
		blackduck.DetailDuplicates:        "1",
	}, report.Details)

	findings := byID(t, report)
	require.Len(t, findings, 6)
	keys := make([]string, 0, len(findings))
	for _, finding := range report.Results[0].Vulnerabilities {
		keys = append(keys, finding.Key())
	}
	require.IsIncreasing(t, keys, "the findings are sorted by their key")

	bdsa := findings["BDSA-2021-3475"]
	assert.Equal(t, "OpenSSL", bdsa.PackageName)
	assert.Equal(t, "1.1.1k", bdsa.PackageVersion)
	assert.Equal(t, "pkg:generic/openssl@1.1.1k", bdsa.PURL)
	assert.Equal(t, []string{"CVE-2021-3711"}, bdsa.Aliases, "the id of the related vulnerability is the end of its URL")
	assert.InDelta(t, 8.4, *bdsa.CVSSScore, 0, "the overall score wins")
	assert.Equal(t, "HIGH", bdsa.Severity)
	assert.Equal(t, "blackduck", bdsa.RatingSource)
	assert.Equal(t, "A buffer overflow in the SM2 decryption.", bdsa.Summary)
	assert.Empty(t, bdsa.CVSSVector, "the list of vulnerable components has no vector")

	cve := findings["CVE-2018-25032"]
	assert.InDelta(t, 7.5, *cve.CVSSScore, 0, "without an overall score the base score")
	assert.Empty(t, cve.Aliases)
	assert.Empty(t, cve.PURL)

	unscored := findings["CVE-2021-42374"]
	assert.Nil(t, unscored.CVSSScore)
	assert.Equal(t, "MEDIUM", unscored.Severity, "the severity literal in upper case")

	assert.NotContains(t, findings, "CVE-2024-0100", "nothing to rate it by")
	assert.InDelta(t, 5.5, *findings["CVE-2024-0101"].CVSSScore, 0, "a number outside of 0 to 10 is no score")
	assert.Equal(t, blackduck.UnknownVersion, findings["CVE-2024-0200"].PackageVersion)
	assert.Equal(t, "7.79.0", findings["CVE-2024-0300"].PackageVersion)

	require.NoError(t, service.ValidateReport(report, new(request(t, digest).Target), []scan.FindingType{scan.FindingTypeVulnerability}))

	t.Run("of the origins of a component version the one remediated last is reported", func(t *testing.T) {
		// Both origins are changed by one call, the second a moment after the first.
		fake.Remediate(project, digestHex, "curl", "CVE-2024-0300", blackducktest.Remediation{Status: "MITIGATED", By: "jane"})
		again, err := scanner.Scan(t.Context(), request(t, digest))
		require.NoError(t, err)
		reported := byID(t, again)["CVE-2024-0300"]
		require.Equal(t, "MITIGATED", reported.Assessment.Status)
		require.Contains(t, string(reported.Assessment.Raw), "MITIGATED")
	})
}

func TestAssessments(t *testing.T) {
	human := blackducktest.Finding{Component: "nginx", Version: "1.21.0", ID: "CVE-2024-1000", BaseScore: new(9.1), Severity: "CRITICAL"}
	system := blackducktest.Finding{Component: "nginx", Version: "1.21.0", ID: "CVE-2024-1001", BaseScore: new(5.0), Severity: "MEDIUM"}
	bot := blackducktest.Finding{Component: "nginx", Version: "1.21.0", ID: "CVE-2024-1002", BaseScore: new(5.0), Severity: "MEDIUM"}
	remediate := func(t *testing.T, fake *blackducktest.Server) {
		t.Helper()
		// openssl: the security advisories of black duck remediate it on their own.
		fake.AutoRemediate(project, digestHex, "OpenSSL", "BDSA-2021-3475")
		// zlib: nobody touches it.
		// nginx: a person, the system user and an automation of the customer decide.
		fake.Remediate(project, digestHex, "nginx", "CVE-2024-1000", blackducktest.Remediation{Status: "NOT_AFFECTED", Comment: "the module is not built in", By: "jane.doe@example.com"})
		fake.Remediate(project, digestHex, "nginx", "CVE-2024-1001", blackducktest.Remediation{Status: "PATCHED", By: "blackduck_system"})
		fake.Remediate(project, digestHex, "nginx", "CVE-2024-1002", blackducktest.Remediation{Status: "IGNORED", Comment: "[triage-bot] below the threshold", By: "triage-bot"})
	}

	tests := []struct {
		name string
		opts []blackduck.Option
		want map[string]bool // id → automated
	}{
		{
			name: "by default: the comment of the advisories, never changed, and the system user are automation",
			want: map[string]bool{
				"BDSA-2021-3475": true,  // comment "BDSA Auto-remediated: …"
				"CVE-2018-25032": true,  // created and never changed
				"CVE-2024-1000":  false, // a person
				"CVE-2024-1001":  true,  // blackduck_system
				"CVE-2024-1002":  false, // unknown to the defaults
			},
		},
		{
			name: "with patterns and system users of the installation",
			opts: []blackduck.Option{
				blackduck.WithAutomatedComments(regexp.MustCompile(`^\[triage-bot\]`)),
				blackduck.WithSystemUsers("jane.doe@example.com"),
			},
			want: map[string]bool{
				"BDSA-2021-3475": false, // changed a second after it was created, and no pattern says by whom
				"CVE-2018-25032": true,
				"CVE-2024-1000":  true, // declared a system user
				"CVE-2024-1001":  false,
				"CVE-2024-1002":  true, // the comment of the bot
			},
		},
		{
			name: "without patterns and system users only what was never changed",
			opts: []blackduck.Option{blackduck.WithAutomatedComments(), blackduck.WithSystemUsers()},
			want: map[string]bool{
				"BDSA-2021-3475": false,
				"CVE-2018-25032": true,
				"CVE-2024-1000":  false,
				"CVE-2024-1001":  false,
				"CVE-2024-1002":  false,
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake := blackducktest.New(t)
			fake.SetFindings(openssl, zlib, human, system, bot)
			scanner := connected(t, fake, tc.opts...)

			first, err := scanner.Scan(t.Context(), request(t, digest))
			require.NoError(t, err)
			for id, finding := range byID(t, first) {
				require.NotNil(t, finding.Assessment, id)
				require.Equal(t, "NEW", finding.Assessment.Status, id)
				require.True(t, finding.Assessment.Automated, "%s: a state nobody set is no decision of a person", id)
				require.Empty(t, finding.Assessment.Comment, id)
				require.WithinDuration(t, time.Now(), finding.Assessment.UpdatedAt, time.Minute, id)
			}

			remediate(t, fake)
			second, err := scanner.Scan(t.Context(), request(t, digest))
			require.NoError(t, err)
			require.Len(t, fake.Imports(), 1)
			findings := byID(t, second)
			automated := map[string]bool{}
			for id, finding := range findings {
				require.NotNil(t, finding.Assessment, id)
				automated[id] = finding.Assessment.Automated
			}
			require.Equal(t, tc.want, automated)

			decided := findings["CVE-2024-1000"].Assessment
			require.Equal(t, "NOT_AFFECTED", decided.Status)
			require.Equal(t, "the module is not built in", decided.Comment)
			require.JSONEq(t, `"jane.doe@example.com"`, rawMember(t, decided.Raw, "remediationUpdatedBy"), "the remediation as black duck sent it is kept")
			require.True(t, decided.UpdatedAt.After(first.Results[0].Vulnerabilities[0].Assessment.UpdatedAt))
			require.Equal(t, "IGNORED", findings["BDSA-2021-3475"].Assessment.Status)
			require.Contains(t, findings["BDSA-2021-3475"].Assessment.Comment, "BDSA Auto-remediated:")
		})
	}
}

func TestScanRefusesWhatItCannotGiveBlackDuck(t *testing.T) {
	fake := blackducktest.New(t)
	scanner := connected(t, fake)
	spdx := `{"spdxVersion":"SPDX-2.3","name":"image","packages":[]}`

	tests := []struct {
		name    string
		change  func(*scan.Request)
		wantErr string
	}{
		{name: "content", change: func(r *scan.Request) { r.Target.Kind = scan.TargetKindOCILayout }, wantErr: `target kind "oci_layout"`},
		{name: "a resource without a digest", change: func(r *scan.Request) { r.Resource.Digest = "" }, wantErr: "sha256 digest"},
		{name: "a digest of another kind", change: func(r *scan.Request) { r.Resource.Digest = "upload:" + digestHex }, wantErr: "sha256 digest"},
		{name: "a digest that is no digest", change: func(r *scan.Request) { r.Resource.Digest = "sha256:../../other-project" }, wantErr: "sha256 digest"},
		{name: "a digest in upper case", change: func(r *scan.Request) { r.Resource.Digest = "sha256:" + otherHex[:63] + "A" }, wantErr: "sha256 digest"},
		{
			name:    "an SPDX document by its media type",
			change:  func(r *scan.Request) { r.Target.Parts[1] = part("linux/arm64", repository.MediaTypeSPDXJSON, spdx) },
			wantErr: "sbom part 1 is an SPDX document",
		},
		{
			name:    "an SPDX document by what it is",
			change:  func(r *scan.Request) { r.Target.Parts[0] = part("linux/amd64", "application/json", spdx) },
			wantErr: "only CycloneDX documents can be merged",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := request(t, digest)
			tc.change(&req)
			report, err := scanner.Scan(t.Context(), req)
			require.ErrorIs(t, err, scan.ErrUnsupported)
			require.ErrorContains(t, err, tc.wantErr)
			require.Nil(t, report)
		})
	}
	require.Empty(t, fake.Imports())

	t.Run("a document that cannot be read fails the scan", func(t *testing.T) {
		req := request(t, digest)
		req.Target.Parts[0] = part("linux/amd64", cycloneDX, `{"bomFormat":"CycloneDX"`)
		_, err := scanner.Scan(t.Context(), req)
		require.Error(t, err)
		require.NotErrorIs(t, err, scan.ErrUnsupported)
		require.ErrorContains(t, err, "document 0")
	})

	t.Run("a target without parts fails the scan", func(t *testing.T) {
		req := request(t, digest)
		req.Target.Parts = nil
		_, err := scanner.Scan(t.Context(), req)
		require.ErrorContains(t, err, "sbom target has no parts")
	})
}

func TestScanFailsWhenBlackDuckFailsOrSaysWhatIsNotKnown(t *testing.T) {
	tests := []struct {
		name              string
		opts              []blackducktest.Option
		scanState, status string
		message           string
		wantErr           string
	}{
		{name: "the scan failed", scanState: "FAILURE", status: "SUCCESS", message: "the document has no components", wantErr: `black duck failed to read the import "odg/` + digestHex + `": the document has no components`},
		{name: "an unknown state of the scan", scanState: "PAUSED", status: "SUCCESS", wantErr: `is in the state "PAUSED", which is not known`},
		{name: "the BOM failed", scanState: "SUCCESS", status: "FAILURE", wantErr: "black duck failed to build the BOM of the import"},
		{name: "an unknown state of the BOM", scanState: "SUCCESS", status: "SKIPPED", wantErr: `is in the state "SKIPPED", which is not known`},
		{
			name: "the BOM failed on a server without a status per scan",
			opts: []blackducktest.Option{blackducktest.WithoutScanBOMStatus()}, scanState: "SUCCESS", status: "FAILURE",
			wantErr: "black duck built the BOM of the version with errors (UP_TO_DATE_WITH_ERRORS)",
		},
		{
			name: "an unknown state of the BOM on a server without a status per scan",
			opts: []blackducktest.Option{blackducktest.WithoutScanBOMStatus()}, scanState: "SUCCESS", status: "ARCHIVED",
			wantErr: `the BOM of the version is in the state "ARCHIVED", which is not known`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake := blackducktest.New(t, tc.opts...)
			fake.SetFindings(zlib)
			fake.ImportsEndIn(tc.scanState, tc.status, tc.message)
			scanner := connected(t, fake)

			report, err := scanner.Scan(t.Context(), request(t, digest))
			require.ErrorContains(t, err, tc.wantErr)
			require.ErrorContains(t, err, digest, "the error names the artifact")
			require.Nil(t, report, "there are no partial reports")
			require.NotErrorIs(t, err, scan.ErrUnsupported)
			require.NotErrorIs(t, err, scan.ErrBusy)
			require.NotErrorIs(t, err, scan.ErrNotReady)

			_, err = scanner.Capabilities(t.Context())
			require.NoError(t, err, "a failed import does not make the scanner unready")
		})
	}
}

func TestScanOfSomethingBlackDuckKnowsNothingOf(t *testing.T) {
	// Without a component it knows, Black Duck builds no BOM and never says that one
	// is ready.
	fake := blackducktest.New(t)
	scanner := connected(t, fake)

	report, err := scanner.Scan(t.Context(), request(t, digest))
	require.NoError(t, err)
	require.Empty(t, byID(t, report))
	require.Len(t, fake.Imports(), 1)
	for _, sent := range fake.Requests() {
		require.NotContains(t, sent.Path, "/bom-status", "the status of a BOM that is never built is not waited for")
	}
}

func TestScanOnAServerWithoutAStatusPerScan(t *testing.T) {
	// Such a server says "up to date" once before it begins with the BOM.
	fake := blackducktest.New(t, blackducktest.WithoutScanBOMStatus(), blackducktest.WithProcessing(2, 3))
	fake.SetFindings(openssl, zlib)
	scanner := connected(t, fake)

	report, err := scanner.Scan(t.Context(), request(t, digest))
	require.NoError(t, err)
	require.Len(t, byID(t, report), 2, "the scan did not take the first \"up to date\" for the end")

	again, err := scanner.Scan(t.Context(), request(t, digest))
	require.NoError(t, err)
	require.Equal(t, report.Results, again.Results)
	require.Len(t, fake.Imports(), 1)
}

func TestScanFindsTheScanWhateverBlackDuckAppendsToItsName(t *testing.T) {
	fake := blackducktest.New(t, blackducktest.WithScanNameSuffix(" cyclonedx/sbom"))
	fake.SetFindings(zlib)
	scanner := connected(t, fake)

	for range 2 {
		report, err := scanner.Scan(t.Context(), request(t, digest))
		require.NoError(t, err)
		require.Len(t, byID(t, report), 1)
	}
	require.Len(t, fake.Imports(), 1, "the scan was found again by the beginning of its name")
}

func TestScanThatRunsOutOfTimeGoesOnWaitingWhenRepeated(t *testing.T) {
	// A BOM that takes longer than any scan waits.
	fake := blackducktest.New(t, blackducktest.WithProcessing(0, 1_000_000))
	fake.SetFindings(zlib)

	t.Run("by its own timeout", func(t *testing.T) {
		scanner := connected(t, fake, blackduck.WithScanTimeout(200*time.Millisecond))
		for range 2 {
			report, err := scanner.Scan(t.Context(), request(t, digest))
			require.ErrorIs(t, err, context.DeadlineExceeded, "which the service answers as a timeout")
			require.ErrorContains(t, err, "the scan ran out of time (scan timeout 200ms)")
			require.ErrorContains(t, err, "black duck is building the BOM of the import")
			require.Nil(t, report)
		}
		require.Len(t, fake.Imports(), 1, "the repeated scan found the import and imported nothing")
	})

	t.Run("by the deadline of its caller", func(t *testing.T) {
		scanner := connected(t, fake)
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()
		_, err := scanner.Scan(ctx, request(t, digest))
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Len(t, fake.Imports(), 1)
	})

	t.Run("a caller that goes away ends the scan", func(t *testing.T) {
		scanner := connected(t, fake)
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(100*time.Millisecond, cancel)
		_, err := scanner.Scan(ctx, request(t, digest))
		require.ErrorIs(t, err, context.Canceled)
	})
}

func TestScanWhenBlackDuckTurnsRequestsAway(t *testing.T) {
	fake := blackducktest.New(t)
	fake.SetFindings(zlib)

	t.Run("for a moment: the scan waits and goes on", func(t *testing.T) {
		scanner := connected(t, fake)
		fake.RejectNext(1, http.StatusTooManyRequests, "1")
		report, err := scanner.Scan(t.Context(), request(t, digest))
		require.NoError(t, err)
		require.Len(t, byID(t, report), 1)
		require.Equal(t, 1, fake.Rejected())
	})

	t.Run("for longer than the scan has: the scanner is busy", func(t *testing.T) {
		scanner := connected(t, fake, blackduck.WithScanTimeout(5*time.Second))
		// Without a Retry-After header the wait is half a minute.
		fake.RejectNext(1, http.StatusServiceUnavailable, "")
		report, err := scanner.Scan(t.Context(), request(t, digest))
		require.ErrorIs(t, err, scan.ErrBusy, "which the service answers 429: the caller repeats the scan later")
		require.Nil(t, report)
	})
}

func TestScannerLosesAndRegainsItsConnection(t *testing.T) {
	fake := blackducktest.New(t)
	fake.SetFindings(zlib)

	t.Run("a scanner that is not connected scans nothing", func(t *testing.T) {
		scanner := newScanner(t, fake)
		_, err := scanner.Scan(t.Context(), request(t, digest))
		require.ErrorIs(t, err, scan.ErrNotReady)
		_, _, err = scanner.Changes(t.Context(), "")
		require.ErrorIs(t, err, scan.ErrNotReady)
		require.Empty(t, fake.Requests())
	})

	t.Run("a refused api token is why the scanner is not ready", func(t *testing.T) {
		fake.SetAPIToken("another")
		t.Cleanup(func() { fake.SetAPIToken(fake.APIToken) })
		scanner := newScanner(t, fake)
		require.ErrorIs(t, scanner.Connect(t.Context()), blackduck.ErrUnauthorized)
		_, err := scanner.Capabilities(t.Context())
		require.ErrorIs(t, err, scan.ErrNotReady)
		require.ErrorContains(t, err, "black duck refuses the api token")
		require.ErrorContains(t, err, "status 401")
	})

	t.Run("a server that cannot be reached for a moment does not make a ready scanner unready", func(t *testing.T) {
		scanner := connected(t, fake)
		fake.RejectNext(1, http.StatusInternalServerError, "")
		require.Error(t, scanner.Connect(t.Context()))
		_, err := scanner.Capabilities(t.Context())
		require.NoError(t, err)
	})

	t.Run("Run connects, and connects again when a scan finds the token refused", func(t *testing.T) {
		fake.SetAPIToken("another")
		scanner := newScanner(t, fake)
		blackduck.SetReconnectPace(scanner, time.Millisecond, 5*time.Millisecond, time.Hour)

		ctx, stop := context.WithCancel(t.Context())
		ended := make(chan error, 1)
		go func() { ended <- scanner.Run(ctx) }()
		t.Cleanup(func() {
			stop()
			select {
			case err := <-ended:
				assert.NoError(t, err, "Run ends without an error when it is stopped")
			case <-time.After(30 * time.Second):
				assert.Fail(t, "Run did not end")
			}
		})
		ready := func() bool {
			_, err := scanner.Capabilities(t.Context())
			return err == nil
		}

		require.Never(t, ready, 50*time.Millisecond, 5*time.Millisecond, "the token is refused")
		fake.SetAPIToken(fake.APIToken)
		require.Eventually(t, ready, 30*time.Second, time.Millisecond, "Run tries again until the token is accepted")

		// The token is revoked while the scanner is ready: the next scan finds out.
		fake.SetAPIToken("another")
		_, err := scanner.Scan(t.Context(), request(t, digest))
		require.ErrorIs(t, err, scan.ErrNotReady, "which the service answers 503: the caller repeats the scan later")
		require.ErrorIs(t, err, blackduck.ErrUnauthorized)
		require.False(t, ready(), "the scanner says so from now on")

		fake.SetAPIToken(fake.APIToken)
		require.Eventually(t, ready, 30*time.Second, time.Millisecond, "woken by the scan, Run connects again")
		report, err := scanner.Scan(t.Context(), request(t, digest))
		require.NoError(t, err)
		require.Len(t, byID(t, report), 1)
	})
}

func TestScanAndChangesThroughTheService(t *testing.T) {
	fake := blackducktest.New(t)
	fake.SetFindings(openssl, zlib, busybox)
	scanner := connected(t, fake)

	server := httptest.NewServer(service.NewHandler(scanner, 2, t.TempDir()))
	t.Cleanup(server.Close)
	client, err := service.NewClient(server.URL, httpClient(t))
	require.NoError(t, err)

	declared, err := client.Capabilities(t.Context())
	require.NoError(t, err)
	require.Equal(t, "blackduck", declared.Name)
	require.True(t, declared.ChangeFeed)
	require.True(t, declared.Writeback)

	req := request(t, digest)
	report, accepted, err := client.Scan(t.Context(), req)
	require.NoError(t, err, "the handler and the client both check the report against the contract")
	require.Nil(t, accepted, "the scanner answers when it is done")
	require.NoError(t, service.ValidateReport(report, &req.Target, declared.FindingTypes))
	require.Equal(t, blackducktest.DefaultVersion, report.ScannerVersion)

	findings := byID(t, report)
	require.Len(t, findings, 3)
	for id, finding := range findings {
		require.NotNil(t, finding.Assessment, "%s: the remediation crosses the wire", id)
		require.Equal(t, "NEW", finding.Assessment.Status)
		require.True(t, finding.Assessment.Automated)
		require.False(t, finding.Assessment.UpdatedAt.IsZero())
		require.JSONEq(t, `"NEW"`, rawMember(t, finding.Assessment.Raw, "remediationStatus"))
	}

	digests, cursor, err := client.Changes(t.Context(), "")
	require.NoError(t, err)
	require.Empty(t, digests)
	require.NotEmpty(t, cursor)

	fake.AddFinding(project, digestHex, blackducktest.Finding{Component: "zlib", Version: "1.2.11", ID: "CVE-2022-37434", BaseScore: new(9.8), Severity: "CRITICAL"})
	digests, next, err := client.Changes(t.Context(), cursor)
	require.NoError(t, err)
	require.Equal(t, []string{digest}, digests)
	require.NotEqual(t, cursor, next)

	t.Run("a target black duck is not given is refused before it is uploaded", func(t *testing.T) {
		layout := scan.Target{Kind: scan.TargetKindOCILayout, Parts: []scan.Part{{Content: scantest.NewFixtures(t).Layout}}}
		_, _, err := client.Scan(t.Context(), scan.Request{Resource: req.Resource, Target: layout})
		var failure *service.Error
		require.ErrorAs(t, err, &failure)
		require.Equal(t, http.StatusUnprocessableEntity, failure.Status)
	})
}

func TestNewFromConfig(t *testing.T) {
	fake := blackducktest.New(t)
	fake.SetFindings(zlib)
	cfg := &blackduckv1alpha1.Config{
		URL:                      fake.URL,
		ProjectName:              "scans",
		PollInterval:             typesv1.NewDuration(time.Millisecond),
		ScanTimeout:              typesv1.NewDuration(30 * time.Second),
		FeedOverlap:              typesv1.NewDuration(0),
		RateLimit:                &blackduckv1alpha1.RateLimit{RequestsPerSecond: 1000, Burst: 100},
		AutomatedCommentPatterns: []string{},
		SystemUsers:              []string{},
		Report:                   blackduckv1alpha1.ReportNone,
		ReportTimeout:            typesv1.NewDuration(time.Second),
		Justifications:           map[string]string{"NOT_AFFECTED": "NO_CODE"},
	}

	scanner, err := blackduck.NewFromConfig(cfg, fake.APIToken, httpClient(t))
	require.NoError(t, err)
	require.NoError(t, scanner.Connect(t.Context()))
	report, err := scanner.Scan(t.Context(), request(t, digest))
	require.NoError(t, err)
	require.Equal(t, []string{digestHex}, fake.Versions("scans"), "the project of the configuration")
	require.Equal(t, "scans/"+digestHex, fake.Imports()[0].ScanName)
	require.Empty(t, fake.Reports(), "the configuration asks for no report")
	require.NotContains(t, report.Details, blackduck.DetailReport)
	require.NotContains(t, report.Details, blackduck.DetailReportFallback, "a report nobody asked for is not missed")

	finding := report.Results[0].Vulnerabilities[0]
	results, err := scanner.WriteAssessments(t.Context(), request(t, digest).Resource, []scan.AssessmentDecision{{
		Type: scan.FindingTypeVulnerability, Data: findingData(t, finding), Status: "NOT_AFFECTED", Comment: "[ODG] decided",
	}})
	require.NoError(t, err)
	require.Equal(t, []scan.AssessmentResult{{Outcome: scan.AssessmentWritten}}, results)
	require.Equal(t, "NO_CODE", fake.Updates()[0].Justification, "the justification of the configuration")

	t.Run("the report of the configuration", func(t *testing.T) {
		cfg := *cfg
		cfg.Report = blackduckv1alpha1.ReportCycloneDX14
		scanner, err := blackduck.NewFromConfig(&cfg, fake.APIToken, httpClient(t))
		require.NoError(t, err)
		require.NoError(t, scanner.Connect(t.Context()))
		report, err := scanner.Scan(t.Context(), request(t, digest))
		require.NoError(t, err)
		require.Equal(t, blackduck.ReportCycloneDX14, report.Details[blackduck.DetailReport])
		require.Equal(t, blackduck.ReportCycloneDX14, fake.Reports()[0].Kind)
	})

	t.Run("the defaults of a configuration that was looked up", func(t *testing.T) {
		scanner, err := blackduck.NewFromConfig(&blackduckv1alpha1.Config{URL: fake.URL}, fake.APIToken, httpClient(t))
		require.NoError(t, err)
		require.NotNil(t, scanner)
	})

	t.Run("an invalid configuration", func(t *testing.T) {
		_, err := blackduck.NewFromConfig(nil, fake.APIToken, httpClient(t))
		require.ErrorContains(t, err, "no configuration")
		_, err = blackduck.NewFromConfig(&blackduckv1alpha1.Config{}, fake.APIToken, httpClient(t))
		require.ErrorContains(t, err, "url is required")
		_, err = blackduck.NewFromConfig(&blackduckv1alpha1.Config{URL: fake.URL, AutomatedCommentPatterns: []string{"("}}, fake.APIToken, httpClient(t))
		require.ErrorContains(t, err, "automatedCommentPatterns[0]")
		_, err = blackduck.NewFromConfig(&blackduckv1alpha1.Config{URL: fake.URL}, "", httpClient(t))
		require.ErrorContains(t, err, "no api token")
	})
}
