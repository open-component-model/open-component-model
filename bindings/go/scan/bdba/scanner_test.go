package bdba_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"maps"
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
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/bdba"
	"ocm.software/open-component-model/bindings/go/scan/bdba/bdbatest"
	bdbav1alpha1 "ocm.software/open-component-model/bindings/go/scan/bdba/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/scan/blackduck"
	"ocm.software/open-component-model/bindings/go/scan/cyclonedx"
	"ocm.software/open-component-model/bindings/go/scan/scantest"
	"ocm.software/open-component-model/bindings/go/scan/service"
)

// scantestHex is the digest of the artifact the conformance suite scans.
const scantestHex = "5ca27e57ca27e57ca27e57ca27e57ca27e57ca27e57ca27e57ca27e57ca27e57"

func TestScannerKeepsTheScannerContract(t *testing.T) {
	scantest.Run(t, func(t *testing.T) scan.Scanner {
		t.Helper()
		fake := bdbatest.New(t)
		fake.SetComponents(openssl, zlib, busybox, musl)
		// An sbom target stands for an artifact that was scanned before. The checks
		// that begin with one need BDBA to hold the artifact; the others upload it.
		if name := t.Name(); strings.HasSuffix(name, "/sbom_target") || strings.HasSuffix(name, "/service_round_trip") {
			fake.AddProduct("image_amd64", attributes(scantestHex, amd64), openssl, zlib, busybox, musl)
			fake.AddProduct("image_arm64", attributes(scantestHex, arm64), openssl, zlib)
		}
		return connected(t, fake)
	}, scantest.NewFixtures(t))
}

func TestCapabilities(t *testing.T) {
	fake := bdbatest.New(t)
	scanner := newScanner(t, fake)

	_, err := scanner.Capabilities(t.Context())
	require.ErrorIs(t, err, bdba.ErrNotReady, "not ready before the first connection")
	require.ErrorIs(t, err, scan.ErrNotReady)
	require.ErrorContains(t, err, "it has not reached bdba with its api token yet")

	require.NoError(t, scanner.Connect(t.Context()))
	requests := len(fake.Requests())
	for range 3 {
		declared, err := scanner.Capabilities(t.Context())
		require.NoError(t, err)
		require.Equal(t, scan.Capabilities{
			Name:          "bdba",
			FindingTypes:  []scan.FindingType{scan.FindingTypeVulnerability, scan.FindingTypeLicense},
			ResourceTypes: []string{"blob", "directoryTree", "executable", "ociArtifact", "ociImage"},
			TargetKinds:   []scan.TargetKind{scan.TargetKindSBOM, scan.TargetKindOCILayout, scan.TargetKindArchive, scan.TargetKindFile},
			Writeback:     true,
		}, declared)
		require.False(t, declared.SBOMOnly(), "bdba is given content")
		require.False(t, declared.AcceptsResourceType("sbom"), "a document is nothing bdba analyses")
	}
	require.Len(t, fake.Requests(), requests, "the capabilities are answered from what the connection found: no request")
}

// members returns the names and contents of the members of a tar.
func members(t *testing.T, archive []byte) (names []string, contents [][]byte) {
	t.Helper()
	reader := tar.NewReader(bytes.NewReader(archive))
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return names, contents
		}
		require.NoError(t, err)
		content, err := io.ReadAll(reader)
		require.NoError(t, err)
		names = append(names, header.Name)
		contents = append(contents, content)
	}
}

func TestFirstScanUploadsEveryPlatformAndWaitsUntilBDBAHasAnalysedThem(t *testing.T) {
	fake := bdbatest.New(t, bdbatest.WithProcessing(3))
	fake.SetComponents(openssl, zlib)
	scanner := connected(t, fake)
	target, description := layout(t, 2)

	report, err := scanner.Scan(t.Context(), request(digest, target))
	require.NoError(t, err)

	uploads := fake.Uploads()
	require.Len(t, uploads, 2, "one product per platform; the attestation manifest is none")
	for i, platform := range []string{amd64, arm64} {
		upload := uploads[i]
		require.Equal(t, "image_1.0.0_"+strings.ReplaceAll(platform, "/", "_")+"_0123456789ab", upload.Name, "the name says what the upload is, for people")
		require.Equal(t, fake.Group, upload.Group)
		require.Equal(t, map[string]string{
			bdba.CustomDataDigest:   digestHex,
			bdba.CustomDataPlatform: platform,
			"COMPONENT_NAME":        "example.org/app",
			"RESOURCE_NAME":         "image",
			"RESOURCE_VERSION":      "1.0.0",
			"RESOURCE_TYPE":         "ociImage",
		}, upload.CustomData, "found again by digest and platform")

		// What is uploaded for an image: a tar of its layers, named by their digests.
		names, contents := members(t, upload.Content)
		require.Len(t, names, 1, "the generated image has one layer; config and manifest are not uploaded")
		sum := sha256.Sum256(contents[0])
		require.Equal(t, "sha256:"+hex.EncodeToString(sum[:])+".tar", names[0], "a layer is named by its digest and uploaded as it is")
		_, files := members(t, contents[0])
		require.Contains(t, string(files[0]), "VERSION_ID="+platform, "the layer of the image of this platform")
	}

	require.Equal(t, scan.TargetKindOCILayout, report.Target)
	require.Empty(t, report.ScannerVersion, "bdba does not tell its version")
	require.True(t, report.DBUpdatedAt.IsZero())
	require.Equal(t, map[string]string{
		bdba.DetailProducts:   "1001,1002",
		bdba.DetailUploaded:   "2",
		bdba.DetailHistorical: "2",
	}, report.Details)
	require.Len(t, report.Results, 2)
	for i, platform := range []string{amd64, arm64} {
		result := report.Results[i]
		require.Equal(t, platform, result.Platform)
		require.Equal(t, description.Images[i].Digest, result.Digest, "the manifest digest of the image of the platform")
		require.Len(t, result.Vulnerabilities, 2, "the components are there only when the analysis is done: the scan waited")
		require.Len(t, result.Other, 2)
		require.NotNil(t, result.SBOM, "the document bdba exports stands for the artifact when it is scanned again")
		require.Equal(t, scan.SBOMFormatCycloneDX, result.SBOM.Format)
		require.Contains(t, string(result.SBOM.Document), `"name":"Black Duck Binary Analysis"`, "the document of bdba, not one the scanner wrote")
		require.Contains(t, string(result.SBOM.Document), `"specVersion":"1.6"`)
		require.NotContains(t, string(result.SBOM.Document), `"vulnerabilities"`, "without its vulnerabilities")
		statements, err := cyclonedx.ParseLicenses(bytes.NewReader(result.SBOM.Document))
		require.NoError(t, err, "the inventory is a CycloneDX document")
		require.Equal(t, []cyclonedx.PackageLicense{
			{Name: "openssl", Version: "1.1.1k", Expression: "OpenSSL"},
			{Name: "zlib", Version: "1.2.11", Expression: "Zlib"},
		}, statements)
	}
	require.GreaterOrEqual(t, fake.Count(http.MethodGet, "/api/product/"), 8, "asked until both analyses were done")
	require.Len(t, fake.Reports(), 4, "two reports per product: the product and its triages")
	for _, made := range fake.Reports() {
		require.Equal(t, 1, made.Downloads, "report %d", made.ID)
		require.True(t, made.Deleted, "report %d is deleted once it is read", made.ID)
	}

	t.Run("a second scan of the same digest uploads nothing and reads", func(t *testing.T) {
		again, err := scanner.Scan(t.Context(), request(digest, target))
		require.NoError(t, err)
		require.Len(t, fake.Uploads(), 2)
		require.Equal(t, map[string]string{bdba.DetailProducts: "1001,1002", bdba.DetailHistorical: "2"}, again.Details)
		require.Len(t, again.Results, 2)
		for i := range again.Results {
			require.Equal(t, report.Results[i].Vulnerabilities, again.Results[i].Vulnerabilities)
			require.Equal(t, report.Results[i].Other, again.Results[i].Other)
			require.NotNil(t, again.Results[i].SBOM)
		}
		require.Len(t, fake.Reports(), 8, "a fresh export at every scan")
	})

	t.Run("an sbom target has the products read again, in the order of its parts", func(t *testing.T) {
		rematch, err := scan.SBOMTarget(report.Results)
		require.NoError(t, err)
		// The other way round than the content scan reported them.
		rematch.Parts[0], rematch.Parts[1] = rematch.Parts[1], rematch.Parts[0]
		gets := fake.Count(http.MethodGet, "/api/product/")
		reports := len(fake.Reports())

		reread, err := scanner.Scan(t.Context(), request(digest, rematch))
		require.NoError(t, err)
		require.Len(t, fake.Uploads(), 2, "nothing is uploaded for an sbom target")
		require.Equal(t, 2, fake.Count(http.MethodGet, "/api/product/")-gets, "one question per product")
		require.Len(t, fake.Reports(), reports+4, "and a fresh export of each")
		require.Equal(t, scan.TargetKindSBOM, reread.Target)
		require.Equal(t, map[string]string{bdba.DetailProducts: "1002,1001", bdba.DetailHistorical: "2"}, reread.Details)
		require.Len(t, reread.Results, 2)
		for i, content := range []scan.PlatformResult{report.Results[1], report.Results[0]} {
			result := reread.Results[i]
			require.Equal(t, content.Platform, result.Platform)
			require.Empty(t, result.Digest)
			require.Nil(t, result.SBOM, "the result of an sbom target has no sbom")
			require.Equal(t, content.Vulnerabilities, result.Vulnerabilities)
			require.Equal(t, content.Other, result.Other)
		}
	})

	t.Run("what bdba learns in between is in the next reading", func(t *testing.T) {
		fake.SetProductComponents(1002, openssl, zlib, busybox)
		reread, err := scanner.Scan(t.Context(), request(digest, sboms(amd64, arm64)))
		require.NoError(t, err)
		require.Len(t, reread.Results[0].Vulnerabilities, 2)
		require.Len(t, reread.Results[1].Vulnerabilities, 3, "the product of the second platform changed")
		require.Equal(t, "1", reread.Details[bdba.DetailUnknownVersions])
	})

	t.Run("another digest is other products", func(t *testing.T) {
		other, err := scanner.Scan(t.Context(), request("sha256:"+otherHex, target))
		require.NoError(t, err)
		require.Len(t, fake.Uploads(), 4)
		require.Equal(t, "1003,1004", other.Details[bdba.DetailProducts])
		require.Len(t, fake.Products(map[string]string{bdba.CustomDataDigest: otherHex}), 2)
	})
}

func TestFindings(t *testing.T) {
	tests := []struct {
		name string
		// exported says that the findings are read from the CycloneDX export of bdba;
		// they are read from its own format otherwise.
		exported bool
		server   []bdbatest.Option
	}{
		{name: "from the export of bdba", exported: true},
		{name: "from the format of bdba itself, on a server without the export", server: []bdbatest.Option{bdbatest.WithoutAPIv2()}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake := bdbatest.New(t, tc.server...)
			fake.SetComponents(openssl, zlib, busybox, musl,
				// Listed twice: reported once.
				zlib,
			)
			scanner := connected(t, fake)

			report, err := scanner.Scan(t.Context(), request(digest, file(scan.TargetKindFile, "an executable")))
			require.NoError(t, err)
			require.Len(t, report.Results, 1)
			result := report.Results[0]
			require.Empty(t, result.Platform)
			require.Empty(t, result.Digest)

			// What the shared reader makes of a rating: the severity it names and its
			// source. The format of bdba itself has neither.
			rated := func(severity string) (string, string) {
				if tc.exported {
					return severity, "NVD"
				}
				return "", bdba.RatingSource
			}
			critical, source := rated("CRITICAL")
			high, _ := rated("HIGH")
			// Only a CVSS v2 score. The shared reader takes the score of the rating
			// there is; from the format of bdba itself the finding has no score but
			// the severity the v2 score means.
			var scoreV2 *float64
			if tc.exported {
				scoreV2 = new(6.8)
			}

			findings := byCVE(t, result)
			require.Len(t, findings, 3)
			for id, want := range map[string]scan.VulnerabilityFinding{
				"CVE-2021-3711": {
					PackageName: "openssl", PackageVersion: "1.1.1k", CVE: "CVE-2021-3711",
					CVSSScore: new(9.8), CVSSVector: vectorCritical, Severity: critical, RatingSource: source,
					Summary: "A buffer overflow in the SM2 decryption.", URLs: []string{"https://nvd.nist.gov/vuln/detail/CVE-2021-3711"},
				},
				// The vector says its version: the finding carries it without.
				"CVE-2018-25032": {
					PackageName: "zlib", PackageVersion: "1.2.11", CVE: "CVE-2018-25032",
					CVSSScore: new(7.5), CVSSVector: "AV:N/AC:L/PR:N/UI:N/S:U/C:N/I:N/A:H", Severity: high, RatingSource: source,
					Summary: "Memory corruption when deflating.", URLs: []string{"https://nvd.nist.gov/vuln/detail/CVE-2018-25032"},
				},
				// No version: the literal the Black Duck scanner reports such a component with.
				"CVE-2011-2716": {
					PackageName: "busybox", PackageVersion: blackduck.UnknownVersion, CVE: "CVE-2011-2716",
					CVSSScore: scoreV2, Severity: "MEDIUM", RatingSource: source,
					Summary: "The DHCP client does not sanitise host names.", URLs: []string{"https://nvd.nist.gov/vuln/detail/CVE-2011-2716"},
				},
			} {
				got := findings[id]
				require.NotNil(t, got.Assessment, "%s: every vulnerability says how it is triaged in bdba", id)
				require.Equal(t, &scan.SourceAssessment{Status: bdba.StatusUntriaged, Automated: true, Raw: []byte(`{"triage":[]}`)}, got.Assessment, id)
				got.Assessment = nil
				require.Equal(t, want, got, id)
			}
			require.Equal(t, []string{"busybox|unknown|CVE-2011-2716", "openssl|1.1.1k|CVE-2021-3711", "zlib|1.2.11|CVE-2018-25032"},
				[]string{result.Vulnerabilities[0].Key(), result.Vulnerabilities[1].Key(), result.Vulnerabilities[2].Key()}, "sorted by key")

			require.Equal(t, []string{
				`{"package_name":"busybox","package_version":null,"license":{"name":"GPL-2.0-only"}}`,
				`{"package_name":"busybox","package_version":null,"license":{"name":"GPL-2.0-or-later"}}`,
				`{"package_name":"openssl","package_version":"1.1.1k","license":{"name":"OpenSSL"}}`,
				`{"package_name":"zlib","package_version":"1.2.11","license":{"name":"Zlib"}}`,
			}, licences(t, result), "the shape the licence scanner reports; a component without a licence has no finding")

			details := map[string]string{
				bdba.DetailProducts:               "1001",
				bdba.DetailUploaded:               "1",
				bdba.DetailHistorical:             "1",
				bdba.DetailWithoutID:              "1",
				bdba.DetailUnknownVersions:        "1",
				bdba.DetailDuplicates:             "2",
				scan.DetailUnratedVulnerabilities: "1",
			}
			require.NotNil(t, result.SBOM)
			if tc.exported {
				require.Contains(t, string(result.SBOM.Document), `"serialNumber"`, "the document of bdba")
				require.Len(t, fake.Reports(), 2, "the product and its triages")
			} else {
				details[bdba.DetailWithoutExport] = "1"
				require.Contains(t, string(result.SBOM.Document), `"specVersion":"1.5"`, "bdba exports none: the inventory the scanner writes")
				require.Equal(t, 1, fake.Count(http.MethodPost, "/api-v2/products/1001/report"), "asked once, for the product; not for its triages after that")
			}
			require.NotContains(t, string(result.SBOM.Document), `"vulnerabilities"`)
			require.Equal(t, details, report.Details, "what is left out is counted: nothing is dropped silently")

			t.Run("a score of before CVSS v3", func(t *testing.T) {
				scores := bdbatest.Component{Name: "old", Version: "1", Vulnerabilities: []bdbatest.Vulnerability{
					{CVE: "CVE-2009-0001", CVSS2: 3.9},
					{CVE: "CVE-2009-0002", CVSS2: 4.0},
					{CVE: "CVE-2009-0003", CVSS2: 6.9},
					{CVE: "CVE-2009-0004", CVSS2: 7.0},
					{CVE: "CVE-2009-0005", CVSS2: 10},
					// Nothing that is a score.
					{CVE: "CVE-2009-0006", CVSS2: 11, CVSS3: 12},
				}}
				fake.SetComponents(scores)
				report, err := scanner.Scan(t.Context(), request("sha256:"+otherHex, file(scan.TargetKindFile, "another one")))
				require.NoError(t, err)
				severities := map[string]string{}
				for id, finding := range byCVE(t, report.Results[0]) {
					require.Equal(t, tc.exported, finding.CVSSScore != nil, id)
					require.Empty(t, finding.CVSSVector, id)
					severities[id] = finding.Severity
				}
				require.Equal(t, map[string]string{
					"CVE-2009-0001": "LOW", "CVE-2009-0002": "MEDIUM", "CVE-2009-0003": "MEDIUM", "CVE-2009-0004": "HIGH", "CVE-2009-0005": "HIGH",
				}, severities)
				require.Equal(t, "1", report.Details[scan.DetailUnratedVulnerabilities])
			})
		})
	}
}

func TestAssessments(t *testing.T) {
	tests := []struct {
		name string
		// analysed says that bdba exports an analysis for a triaged vulnerability: it
		// is in the raw form of the assessment then. The status is the reason literal
		// of the triage on every server.
		analysed bool
		server   []bdbatest.Option
		// details is what the details of a report say bdba did not export;
		// onceTriaged says that they say so only once there is a triage.
		details     map[string]string
		onceTriaged bool
	}{
		{name: "from the report of triages", analysed: true},
		{
			name: "from the analyses in the report of the product", analysed: true,
			server:  []bdbatest.Option{bdbatest.WithAnalysisInExport(), bdbatest.WithoutTriageReport()},
			details: map[string]string{bdba.DetailWithoutTriageExport: "1"},
		},
		{
			name:    "on a server without the report of triages",
			server:  []bdbatest.Option{bdbatest.WithoutTriageReport()},
			details: map[string]string{bdba.DetailWithoutTriageExport: "1"},
		},
		{
			name:    "with a report of triages that points into the other report",
			server:  []bdbatest.Option{bdbatest.WithDetachedTriageReport()},
			details: map[string]string{bdba.DetailWithoutTriageExport: "1"}, onceTriaged: true,
		},
		{
			name:    "on a server without the export",
			server:  []bdbatest.Option{bdbatest.WithoutAPIv2()},
			details: map[string]string{bdba.DetailWithoutExport: "1"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// A clock that the tests set.
			now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
			fake := bdbatest.New(t, append([]bdbatest.Option{bdbatest.WithClock(func() time.Time { return now })}, tc.server...)...)
			fake.SetComponents(openssl, zlib)
			scanner := connected(t, fake)
			target := file(scan.TargetKindArchive, "an archive")
			triaged := false

			assessments := func(t *testing.T, scanner *bdba.Scanner) map[string]*scan.SourceAssessment {
				t.Helper()
				report, err := scanner.Scan(t.Context(), request(digest, target))
				require.NoError(t, err)
				delete(report.Details, bdba.DetailProducts)
				delete(report.Details, bdba.DetailUploaded)
				delete(report.Details, bdba.DetailHistorical)
				want := map[string]string{}
				if triaged || !tc.onceTriaged {
					maps.Copy(want, tc.details)
				}
				require.Equal(t, want, report.Details, "the details say what bdba did not export")
				found := map[string]*scan.SourceAssessment{}
				for id, finding := range byCVE(t, report.Results[0]) {
					found[id] = finding.Assessment
				}
				return found
			}
			untriaged := &scan.SourceAssessment{Status: "", Automated: true, Raw: []byte(`{"triage":[]}`)}

			found := assessments(t, scanner)
			require.Equal(t, map[string]*scan.SourceAssessment{"CVE-2021-3711": untriaged, "CVE-2018-25032": untriaged}, found,
				"nobody triaged anything: the status says so, and it is no decision of a person")

			t.Run("the triage of a person", func(t *testing.T) {
				now = now.Add(time.Hour)
				triaged = true
				fake.Triage(1001, "openssl", "CVE-2021-3711", bdbatest.Triage{Reason: "OT", Description: "we do not use SM2", By: "jane@example.com", Justification: "code_not_reachable"})

				found := assessments(t, scanner)
				got := found["CVE-2021-3711"]
				require.Equal(t, "OT", got.Status, "the reason literal of the triage, whatever bdba exports as its analysis")
				require.Equal(t, "we do not use SM2", got.Comment)
				require.False(t, got.Automated)
				require.Equal(t, now, got.UpdatedAt, "the export says no time: it is the one bdba records in its own format, where an instant without a zone is UTC")
				triages := `"triage":[{"id":1,"vuln_id":"CVE-2021-3711","component":"openssl","vendor":null,"codetype":"NA","version":"1.1.1k",
					"modified":"2026-12-01T10:00:00.000000","scope":"R","reason":"OT","description":"we do not use SM2",
					"user":{"id":7,"email":"jane@example.com","firstname":"","lastname":"","username":"jane@example.com"}}]`
				if tc.analysed {
					require.JSONEq(t, `{"analysis":{"state":"not_affected","justification":"code_not_reachable","detail":"we do not use SM2"},`+triages+`}`, string(got.Raw),
						"the analysis bdba exports, and the triages as it sent them in its own format")
				} else {
					require.JSONEq(t, `{`+triages+`}`, string(got.Raw), "the triages as bdba sent them")
				}
				require.Equal(t, untriaged, found["CVE-2018-25032"], "a triage is about one vulnerability")
			})

			t.Run("of several triages the one changed last counts", func(t *testing.T) {
				now = now.Add(time.Hour)
				fake.Triage(1001, "openssl", "CVE-2021-3711", bdbatest.Triage{Reason: "VP", Description: "patched downstream", Scope: "FN"})

				got := assessments(t, scanner)["CVE-2021-3711"]
				require.Equal(t, "VP", got.Status)
				require.Equal(t, "patched downstream", got.Comment)
				require.Equal(t, now, got.UpdatedAt)
				require.Contains(t, string(got.Raw), `"reason":"OT"`, "the raw form holds them all")
				require.Contains(t, string(got.Raw), `"reason":"VP"`)
				require.Equal(t, tc.analysed, strings.Contains(string(got.Raw), `"response":["update"]`), "and what the analysis says is done about it")
			})

			t.Run("what open delivery gear wrote is no decision of a person", func(t *testing.T) {
				now = now.Add(time.Hour)
				fake.Triage(1001, "zlib", "CVE-2018-25032", bdbatest.Triage{Reason: "OT", Description: "[ODG] not reachable (rescoring 7f3c)"})

				got := assessments(t, scanner)["CVE-2018-25032"]
				require.Equal(t, "OT", got.Status)
				require.True(t, got.Automated)

				// Whatever the patterns are set to.
				none := connected(t, fake, bdba.WithAutomatedComments())
				require.True(t, assessments(t, none)["CVE-2018-25032"].Automated)
			})

			t.Run("what the former extension triaged on its own is automated unless configured otherwise", func(t *testing.T) {
				now = now.Add(time.Hour)
				fake.Triage(1001, "zlib", "CVE-2018-25032", bdbatest.Triage{Reason: "OT", Description: "auto-assessed as irrelevant based on cve-categorisation"})
				require.True(t, assessments(t, scanner)["CVE-2018-25032"].Automated)

				none := connected(t, fake, bdba.WithAutomatedComments())
				require.False(t, assessments(t, none)["CVE-2018-25032"].Automated)

				own := connected(t, fake, bdba.WithAutomatedComments(regexp.MustCompile(`(?i)^auto-`)))
				require.True(t, assessments(t, own)["CVE-2018-25032"].Automated)
			})

			t.Run("a triage that says the vulnerability does not count is reported, not dropped", func(t *testing.T) {
				now = now.Add(time.Hour)
				fake.Triage(1001, "zlib", "CVE-2018-25032", bdbatest.Triage{Reason: "FP", Description: "another zlib"})
				got := assessments(t, scanner)["CVE-2018-25032"]
				require.NotNil(t, got, "the finding is there, with what bdba says about it")
				require.Equal(t, "FP", got.Status)
			})

			t.Run("a triage that is removed in bdba is seen as removed", func(t *testing.T) {
				fake.Untriage(1001, "openssl", "CVE-2021-3711")
				require.Equal(t, untriaged, assessments(t, scanner)["CVE-2021-3711"])
			})
			require.Len(t, fake.Uploads(), 1)
		})
	}
}

func TestScanOfAnSBOMTargetOfSomethingBDBADoesNotHold(t *testing.T) {
	fake := bdbatest.New(t)
	fake.SetComponents(zlib)
	scanner := connected(t, fake)

	// BDBA never analysed the artifact: SBOMs of it are nothing BDBA scans.
	_, err := scanner.Scan(t.Context(), request(digest, sboms(amd64, arm64)))
	require.ErrorIs(t, err, bdba.ErrNoProduct)
	require.ErrorIs(t, err, scan.ErrUnsupported, "the service records the scan as skipped: nothing is wrong with bdba")
	require.ErrorContains(t, err, "sha256:"+digestHex)

	// One platform is there, the other is not: something was lost, and there is no
	// partial report.
	fake.AddProduct("image", attributes(digestHex, amd64), zlib)
	_, err = scanner.Scan(t.Context(), request(digest, sboms(amd64, arm64)))
	require.ErrorIs(t, err, bdba.ErrNoProduct)
	require.NotErrorIs(t, err, scan.ErrUnsupported, "a failure")
	require.ErrorContains(t, err, "(linux/arm64)")

	// A product whose platform merely begins alike is not the product.
	fake.AddProduct("image", attributes(digestHex, "linux/arm64/v8"), zlib)
	_, err = scanner.Scan(t.Context(), request(digest, sboms(amd64, arm64)))
	require.ErrorIs(t, err, bdba.ErrNoProduct)
	require.NotErrorIs(t, err, scan.ErrUnsupported)

	report, err := scanner.Scan(t.Context(), request(digest, sboms(amd64)))
	require.NoError(t, err)
	require.Len(t, report.Results, 1)
	require.Empty(t, fake.Uploads())
}

func TestScanThatRunsOutOfTimeGoesOnWaitingWhenRepeated(t *testing.T) {
	// BDBA takes longer than any scan may: its analyses end when the test says so.
	fake := bdbatest.New(t, bdbatest.WithProcessing(1<<30))
	fake.SetComponents(zlib)
	// A scanner that never waits: the pause before it asks BDBA again is longer than a
	// scan may take, so a scan that finds BDBA busy runs out of time at once, whatever
	// the clock does. The timeout itself only has to leave room for the uploads.
	impatient := connected(t, fake, bdba.WithScanTimeout(4*time.Second), bdba.WithPollInterval(time.Hour))
	target, _ := layout(t, 2)

	_, err := impatient.Scan(t.Context(), request(digest, target))
	require.ErrorIs(t, err, context.DeadlineExceeded, "the service answers it as timed out")
	require.ErrorContains(t, err, "the scan ran out of time (scan timeout 4s)")
	require.ErrorContains(t, err, "bdba is analysing product 100", "the error says what was waited for")
	require.Len(t, fake.Uploads(), 2, "everything was uploaded before the wait began")

	_, err = impatient.Scan(t.Context(), request(digest, target))
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "bdba is analysing product 100")
	require.Len(t, fake.Uploads(), 2, "the repeated scan finds the products and uploads nothing")

	// BDBA is done. The scan that is repeated now has all the time it needs: what is
	// pinned is that it finds the products, not how fast it reads them.
	fake.FinishAnalyses()
	patient := connected(t, fake)
	report, err := patient.Scan(t.Context(), request(digest, target))
	require.NoError(t, err)
	require.Len(t, fake.Uploads(), 2)
	require.Equal(t, map[string]string{bdba.DetailProducts: "1001,1002"}, report.Details)
}

func TestScanWhenBDBARefusesTheToken(t *testing.T) {
	fake := bdbatest.New(t)
	fake.SetComponents(zlib)
	scanner := connected(t, fake)
	target := file(scan.TargetKindFile, "content")
	_, err := scanner.Scan(t.Context(), request(digest, target))
	require.NoError(t, err)

	fake.SetAPIToken("another")
	_, err = scanner.Scan(t.Context(), request(digest, target))
	require.ErrorIs(t, err, bdba.ErrNotReady, "the service answers 503: the scan is repeated when the token works again")
	require.ErrorIs(t, err, scan.ErrNotReady)
	require.ErrorIs(t, err, bdba.ErrUnauthorized)
	var refused *bdba.APIError
	require.ErrorAs(t, err, &refused)
	require.Equal(t, http.StatusUnauthorized, refused.Status)

	_, err = scanner.Capabilities(t.Context())
	require.ErrorIs(t, err, bdba.ErrNotReady, "a refused token makes the scanner not ready")
	requests := len(fake.Requests())
	_, err = scanner.Scan(t.Context(), request(digest, target))
	require.ErrorIs(t, err, bdba.ErrNotReady)
	require.Len(t, fake.Requests(), requests, "a scanner that is not ready asks nothing")

	fake.SetAPIToken(fake.APIToken)
	require.NoError(t, scanner.Connect(t.Context()))
	_, err = scanner.Scan(t.Context(), request(digest, target))
	require.NoError(t, err)
	require.Len(t, fake.Uploads(), 1)
}

func TestConnect(t *testing.T) {
	t.Run("a token bdba refuses", func(t *testing.T) {
		fake := bdbatest.New(t)
		fake.SetAPIToken("another")
		scanner := newScanner(t, fake)
		err := scanner.Connect(t.Context())
		require.ErrorIs(t, err, bdba.ErrUnauthorized)
		_, err = scanner.Capabilities(t.Context())
		require.ErrorIs(t, err, bdba.ErrNotReady)
		require.ErrorContains(t, err, "bdba refuses the api token")
	})

	t.Run("a group the token has no access to", func(t *testing.T) {
		fake := bdbatest.New(t)
		client, err := bdba.NewClient(fake.URL, fake.APIToken, httpClient(t))
		require.NoError(t, err)
		scanner := bdba.New(client, fake.Group+1)
		err = scanner.Connect(t.Context())
		require.True(t, bdba.IsNotFound(err), "%v", err)
		_, err = scanner.Capabilities(t.Context())
		require.ErrorIs(t, err, bdba.ErrNotReady)
		require.ErrorContains(t, err, "listing the products of group 43")
	})

	t.Run("a scanner that is ready stays ready when bdba cannot be reached for a moment", func(t *testing.T) {
		fake := bdbatest.New(t)
		scanner := connected(t, fake)
		fake.RejectNext(1, http.StatusInternalServerError, "")
		require.Error(t, scanner.Connect(t.Context()))
		_, err := scanner.Capabilities(t.Context())
		require.NoError(t, err)
	})
}

func TestScannerLosesAndRegainsItsConnection(t *testing.T) {
	fake := bdbatest.New(t)
	fake.SetComponents(zlib)
	fake.SetAPIToken("another")
	scanner := newScanner(t, fake)
	bdba.SetReconnectPace(scanner, time.Millisecond, 5*time.Millisecond, time.Hour)

	ctx, stop := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	go func() { ended <- scanner.Run(ctx) }()
	t.Cleanup(func() {
		stop()
		select {
		case err := <-ended:
			assert.NoError(t, err)
		case <-time.After(30 * time.Second):
			assert.Fail(t, "Run did not end")
		}
	})
	ready := func() bool {
		_, err := scanner.Capabilities(t.Context())
		return err == nil
	}

	require.Eventually(t, func() bool { return fake.Count(http.MethodGet, "/api/apps/") >= 3 }, 30*time.Second, time.Millisecond, "a refused connection is tried again")
	require.False(t, ready())

	fake.SetAPIToken(fake.APIToken)
	require.Eventually(t, ready, 30*time.Second, time.Millisecond)

	// The token is revoked while the scanner runs: a scan notices, and Run connects
	// again without waiting for the hour to pass.
	fake.SetAPIToken("another")
	_, err := scanner.Scan(t.Context(), request(digest, file(scan.TargetKindFile, "content")))
	require.ErrorIs(t, err, bdba.ErrNotReady)
	fake.SetAPIToken(fake.APIToken)
	require.Eventually(t, ready, 30*time.Second, time.Millisecond)
}

func TestScanWhenBDBATurnsRequestsAway(t *testing.T) {
	t.Run("an upload is sent again after the time bdba names", func(t *testing.T) {
		fake := bdbatest.New(t)
		fake.SetComponents(zlib)
		scanner := connected(t, fake)
		target, _ := layout(t, 1)

		fake.RejectNextUploads(1, http.StatusTooManyRequests, "1")
		started := time.Now()
		report, err := scanner.Scan(t.Context(), request(digest, target))
		require.NoError(t, err)
		require.GreaterOrEqual(t, time.Since(started), time.Second, "waited as asked")
		require.Equal(t, 1, fake.Rejected())
		uploads := fake.Uploads()
		require.Len(t, uploads, 1, "one product: the upload that was turned away became none")
		names, _ := members(t, uploads[0].Content)
		require.Len(t, names, 1, "the content was streamed a second time, whole")
		require.Len(t, report.Results, 1)
	})

	t.Run("a wait the scan has no time for makes the scanner busy", func(t *testing.T) {
		fake := bdbatest.New(t)
		fake.SetComponents(zlib)
		scanner := connected(t, fake)

		fake.RejectNext(1, http.StatusServiceUnavailable, "3600")
		_, err := scanner.Scan(t.Context(), request(digest, file(scan.TargetKindFile, "content")))
		require.ErrorIs(t, err, scan.ErrBusy, "the service answers 429: the scan is repeated later, without counting as an attempt")
		require.ErrorContains(t, err, "bdba asks to wait 1h0m0s")
		_, err = scanner.Capabilities(t.Context())
		require.NoError(t, err, "busy is not unready")
	})
}

func TestScanOfSomethingBDBAFailsToAnalyse(t *testing.T) {
	fake := bdbatest.New(t)
	fake.SetComponents(zlib)
	fake.AnalysesEndIn(bdbatest.StatusFailed, "Unsupported file format")
	scanner := connected(t, fake)
	target, _ := layout(t, 2)

	_, err := scanner.Scan(t.Context(), request(digest, target))
	require.ErrorContains(t, err, "bdba failed to analyse product 1001 (linux/amd64): Unsupported file format")
	require.NotErrorIs(t, err, context.DeadlineExceeded)
	require.Len(t, fake.Uploads(), 2)

	t.Run("without content there is nothing to try again with", func(t *testing.T) {
		_, err := scanner.Scan(t.Context(), request(digest, sboms(amd64, arm64)))
		require.ErrorContains(t, err, "bdba failed to analyse product 1001 (linux/amd64): Unsupported file format")
		require.Len(t, fake.Uploads(), 2)
	})

	t.Run("with content the failed products are uploaded again", func(t *testing.T) {
		fake.AnalysesEndIn(bdbatest.StatusReady, "")
		report, err := scanner.Scan(t.Context(), request(digest, target))
		require.NoError(t, err)
		require.Len(t, fake.Uploads(), 4)
		require.Equal(t, "1003,1004", report.Details[bdba.DetailProducts])
		require.Equal(t, "2", report.Details[bdba.DetailUploaded])

		// The failed products are still there: the ones uploaded last count.
		require.Len(t, fake.Products(map[string]string{bdba.CustomDataDigest: digestHex}), 4)
		reread, err := scanner.Scan(t.Context(), request(digest, sboms(amd64, arm64)))
		require.NoError(t, err)
		require.Equal(t, "1003,1004", reread.Details[bdba.DetailProducts])
	})

	t.Run("an upload bdba finds nothing to analyse in", func(t *testing.T) {
		_, err := scanner.Scan(t.Context(), request("sha256:"+otherHex, file(scan.TargetKindFile, "")))
		require.ErrorContains(t, err, "bdba analysed nothing of product 1005: the upload has 0 bytes, of which 0 were analysed")
	})
}

func TestStaleProducts(t *testing.T) {
	fake := bdbatest.New(t, bdbatest.WithProcessing(2))
	fake.SetComponents(zlib)
	scanner := connected(t, fake)
	target, _ := layout(t, 2)
	_, err := scanner.Scan(t.Context(), request(digest, target))
	require.NoError(t, err)

	// BDBA changes how it analyses, and what it finds with it.
	fake.SetComponents(zlib, openssl)
	fake.MarkStale(1001, true)
	fake.MarkStale(1002, false)

	report, err := scanner.Scan(t.Context(), request(digest, sboms(amd64, arm64)))
	require.NoError(t, err)
	require.Equal(t, 1, fake.Count(http.MethodPost, "/api/product/1001/rescan"), "bdba still has the content of the first: it is analysed again")
	require.Zero(t, fake.Count(http.MethodPost, "/api/product/1002/rescan"), "and not of the second")
	require.Equal(t, map[string]string{
		bdba.DetailProducts:   "1001,1002",
		bdba.DetailRescanned:  "1",
		bdba.DetailStale:      "1",
		bdba.DetailHistorical: "1",
	}, report.Details)
	require.Len(t, report.Results[0].Vulnerabilities, 2, "the result of the new analysis, which the scan waited for")
	require.Len(t, report.Results[1].Vulnerabilities, 1, "the stale result as it is")
	require.Len(t, fake.Uploads(), 2)

	again, err := scanner.Scan(t.Context(), request(digest, sboms(amd64, arm64)))
	require.NoError(t, err)
	require.Equal(t, 1, fake.Count(http.MethodPost, "/api/product/1001/rescan"), "it is not stale any more")
	require.Empty(t, again.Details[bdba.DetailRescanned])
}

func TestArchivesAndFilesAreUploadedAsTheyAre(t *testing.T) {
	for _, kind := range []scan.TargetKind{scan.TargetKindArchive, scan.TargetKindFile} {
		t.Run(string(kind), func(t *testing.T) {
			fake := bdbatest.New(t)
			fake.SetComponents(zlib)
			scanner := connected(t, fake)
			content := strings.Repeat("what was sent to be scanned\n", 4096)

			report, err := scanner.Scan(t.Context(), request(digest, file(kind, content)))
			require.NoError(t, err)
			uploads := fake.Uploads()
			require.Len(t, uploads, 1)
			require.Equal(t, content, string(uploads[0].Content))
			require.Equal(t, "image_1.0.0_0123456789ab", uploads[0].Name)
			require.Equal(t, bdba.NoPlatform, uploads[0].CustomData[bdba.CustomDataPlatform], "bdba removes an attribute that is set to nothing")
			require.Equal(t, kind, report.Target)
			require.Len(t, report.Results, 1)
			require.NotNil(t, report.Results[0].SBOM)

			rematch, err := scan.SBOMTarget(report.Results)
			require.NoError(t, err)
			reread, err := scanner.Scan(t.Context(), request(digest, rematch))
			require.NoError(t, err)
			require.Equal(t, report.Results[0].Vulnerabilities, reread.Results[0].Vulnerabilities)
			require.Len(t, fake.Uploads(), 1)
		})
	}
}

func TestScanRefusesWhatItCannotScan(t *testing.T) {
	fake := bdbatest.New(t)
	scanner := connected(t, fake)
	requests := len(fake.Requests())
	twoParts := file(scan.TargetKindFile, "a")
	twoParts.Parts = append(twoParts.Parts, twoParts.Parts[0])

	tests := []struct {
		name        string
		req         scan.Request
		unsupported bool
		wantErr     string
	}{
		{name: "a kind that does not exist", req: request(digest, scan.Target{Kind: "container"}), unsupported: true, wantErr: `target kind "container"`},
		{name: "no digest", req: request("", file(scan.TargetKindFile, "a")), unsupported: true, wantErr: "bdba keeps an artifact by its sha256 digest"},
		{name: "a digest of another algorithm", req: request("sha512:"+strings.Repeat("ab", 64), file(scan.TargetKindFile, "a")), unsupported: true, wantErr: "sha256"},
		{name: "the digest of an upload", req: request("upload:"+digestHex, file(scan.TargetKindFile, "a")), unsupported: true, wantErr: "sha256"},
		{name: "no parts", req: request(digest, scan.Target{Kind: scan.TargetKindSBOM}), wantErr: "sbom target has no parts"},
		{name: "two files", req: request(digest, twoParts), wantErr: "file target has 2 parts, exactly one is expected"},
		{name: "a part without content", req: request(digest, scan.Target{Kind: scan.TargetKindArchive, Parts: []scan.Part{{}}}), wantErr: "has no content"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			report, err := scanner.Scan(t.Context(), tc.req)
			require.ErrorContains(t, err, tc.wantErr)
			require.Equal(t, tc.unsupported, errors.Is(err, scan.ErrUnsupported))
			require.Nil(t, report)
		})
	}
	require.Len(t, fake.Requests(), requests, "bdba is not asked about any of them")

	t.Run("something that is no oci layout", func(t *testing.T) {
		target := file(scan.TargetKindOCILayout, "not a tar")
		_, err := scanner.Scan(t.Context(), request(digest, target))
		require.ErrorContains(t, err, "lay out oci layout")
		require.Empty(t, fake.Uploads())
	})
}

func TestProductNames(t *testing.T) {
	tests := []struct {
		name     string
		resource scan.Resource
		platform string
		want     string
	}{
		{name: "an image", resource: scan.Resource{Name: "image", Version: "1.0.0"}, platform: "linux/arm/v7", want: "image_1.0.0_linux_arm_v7_0123456789ab"},
		{name: "no platform", resource: scan.Resource{Name: "tool", Version: "2"}, want: "tool_2_0123456789ab"},
		{name: "nothing that names the resource", want: "0123456789ab"},
		{name: "what a file name does not take", resource: scan.Resource{Name: "a/b c+d", Version: "1.0.0+build:7"}, want: "a_b_c_d_1.0.0_build_7_0123456789ab"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, bdba.ProductName(tc.resource, digestHex, tc.platform))
		})
	}

	t.Run("a name bdba would not take is cut at its beginning", func(t *testing.T) {
		long := bdba.ProductName(scan.Resource{Name: strings.Repeat("n", 300), Version: "1.0.0"}, digestHex, amd64)
		require.Len(t, long, bdba.MaxFileName)
		require.True(t, strings.HasSuffix(long, "_0123456789ab"), "what tells products apart stays")

		fake := bdbatest.New(t)
		scanner := connected(t, fake)
		req := request(digest, file(scan.TargetKindFile, "content"))
		req.Resource.Name = strings.Repeat("n", 300)
		_, err := scanner.Scan(t.Context(), req)
		require.NoError(t, err, "bdba answers a longer name with 500")
	})

	t.Run("what a header cannot carry is not sent", func(t *testing.T) {
		fake := bdbatest.New(t)
		scanner := connected(t, fake)
		req := request(digest, file(scan.TargetKindFile, "content"))
		req.Resource.Name, req.Resource.ComponentName = "größe", "example.org/app\r\nGroup: 1"
		_, err := scanner.Scan(t.Context(), req)
		require.NoError(t, err)
		require.Equal(t, map[string]string{
			bdba.CustomDataDigest:   digestHex,
			bdba.CustomDataPlatform: bdba.NoPlatform,
			"RESOURCE_VERSION":      "1.0.0",
			"RESOURCE_TYPE":         "ociImage",
		}, fake.Uploads()[0].CustomData, "only the digest and the platform identify a product")
		require.Equal(t, "gr__e_1.0.0_0123456789ab", fake.Uploads()[0].Name)
	})
}

func TestTwoImagesOfOnePlatform(t *testing.T) {
	// The products of a digest are told apart by their platform.
	fake := bdbatest.New(t)
	scanner := connected(t, fake)
	target := sboms(amd64, amd64)
	fake.AddProduct("image", attributes(digestHex, amd64), zlib)
	report, err := scanner.Scan(t.Context(), request(digest, target))
	require.NoError(t, err, "two documents of one platform are read from the one product")
	require.Len(t, report.Results, 2)
	require.Len(t, fake.Reports(), 2, "and the product is exported once")
}

func TestServersThatSpellTheirAnswersDifferently(t *testing.T) {
	fake := bdbatest.New(t, bdbatest.WithSnakeCaseNames(), bdbatest.WithProcessing(1))
	fake.SetComponents(openssl)
	scanner := connected(t, fake)
	target := file(scan.TargetKindFile, "content")

	report, err := scanner.Scan(t.Context(), request(digest, target))
	require.NoError(t, err)
	require.Equal(t, new(9.8), byCVE(t, report.Results[0])["CVE-2021-3711"].CVSSScore, "a score that is a number")

	fake.MarkStale(1001, true)
	report, err = scanner.Scan(t.Context(), request(digest, sboms("")))
	require.NoError(t, err)
	require.Equal(t, "1", report.Details[bdba.DetailRescanned], `"rescan_possible" is read like "rescan-possible"`)

	fake.AnalysesEndIn(bdbatest.StatusFailed, "No space left")
	_, err = scanner.Scan(t.Context(), request("sha256:"+otherHex, target))
	require.ErrorContains(t, err, "No space left", `"fail_reason" is read like "fail-reason"`)
}

func TestScanThroughTheService(t *testing.T) {
	fake := bdbatest.New(t)
	fake.SetComponents(openssl, busybox)
	scanner := connected(t, fake)

	server := httptest.NewServer(service.NewHandler(scanner, 1, t.TempDir()))
	t.Cleanup(server.Close)
	client, err := service.NewClient(server.URL, httpClient(t))
	require.NoError(t, err)
	target, _ := layout(t, 2)

	report, accepted, err := client.Scan(t.Context(), request(digest, target))
	require.NoError(t, err, "the report is valid by the scanner contract")
	require.Nil(t, accepted, "the scanner waits for bdba inside the scan")
	require.Len(t, report.Results, 2)

	fake.Triage(1001, "openssl", "CVE-2021-3711", bdbatest.Triage{Reason: "OT", Description: "not used"})
	rematch, err := scan.SBOMTarget(report.Results)
	require.NoError(t, err)
	reread, _, err := client.Scan(t.Context(), request(digest, rematch))
	require.NoError(t, err)
	assessment := byCVE(t, reread.Results[0])["CVE-2021-3711"].Assessment
	require.NotNil(t, assessment, "assessments cross the wire")
	require.Equal(t, "OT", assessment.Status, "the reason literal of the triage")
	require.Equal(t, "not used", assessment.Comment)
	require.False(t, assessment.Automated)
	untriaged := byCVE(t, reread.Results[1])["CVE-2021-3711"].Assessment
	require.NotNil(t, untriaged, "an assessment with an empty status crosses it as well")
	require.Empty(t, untriaged.Status)
	require.True(t, untriaged.Automated)

	t.Run("sboms of an artifact bdba never analysed are a skipped scan", func(t *testing.T) {
		_, _, err := client.Scan(t.Context(), request("sha256:"+otherHex, sboms(amd64)))
		var refused *service.Error
		require.ErrorAs(t, err, &refused)
		require.Equal(t, http.StatusUnprocessableEntity, refused.Status)
		require.Contains(t, refused.Message, "bdba holds no analysis of the artifact")
	})

	t.Run("a platform bdba has lost is a failed scan", func(t *testing.T) {
		_, _, err := client.Scan(t.Context(), request(digest, sboms(amd64, "linux/riscv64")))
		var failure *service.Error
		require.ErrorAs(t, err, &failure)
		require.Equal(t, http.StatusInternalServerError, failure.Status)
		require.Contains(t, failure.Message, "(linux/riscv64)")
	})
}

func TestNewFromConfig(t *testing.T) {
	fake := bdbatest.New(t, bdbatest.WithProcessing(3))
	fake.SetComponents(zlib)
	cfg := &bdbav1alpha1.Config{
		URL:                      fake.URL,
		Group:                    fake.Group,
		PollInterval:             typesv1.NewDuration(time.Millisecond),
		ScanTimeout:              typesv1.NewDuration(30 * time.Second),
		RateLimit:                &bdbav1alpha1.RateLimit{RequestsPerSecond: 1000, Burst: 1000},
		AutomatedCommentPatterns: []string{"^bot:"},
	}
	scanner, err := bdba.NewFromConfig(cfg, fake.APIToken, httpClient(t), scratch(t))
	require.NoError(t, err)
	require.NoError(t, scanner.Connect(t.Context()))

	target, _ := layout(t, 1)
	_, err = scanner.Scan(t.Context(), request(digest, target))
	require.NoError(t, err)
	fake.Triage(1001, "zlib", "CVE-2018-25032", bdbatest.Triage{Reason: "OT", Description: "bot: unreachable"})
	report, err := scanner.Scan(t.Context(), request(digest, sboms(amd64)))
	require.NoError(t, err)
	require.True(t, report.Results[0].Vulnerabilities[0].Assessment.Automated, "the patterns of the configuration are used")

	_, err = bdba.NewFromConfig(nil, fake.APIToken, httpClient(t), "")
	require.ErrorContains(t, err, "no configuration")
	_, err = bdba.NewFromConfig(&bdbav1alpha1.Config{URL: fake.URL}, fake.APIToken, httpClient(t), "")
	require.ErrorContains(t, err, "group is required")
	_, err = bdba.NewFromConfig(cfg, "", httpClient(t), "")
	require.ErrorContains(t, err, "no api token")
}

// TestDriverLinksNoTestServer pins that the driver does not import the BDBA server for
// tests, nor anything else that is made for tests: only test files do.
func TestDriverLinksNoTestServer(t *testing.T) {
	output, err := exec.CommandContext(t.Context(), "go", "list", "-deps", ".").Output()
	require.NoError(t, err)
	for dependency := range strings.Lines(string(output)) {
		dependency = strings.TrimSpace(dependency)
		for _, forTests := range []string{"/bdbatest", "/scantest", "/benchdata", "net/http/httptest", "github.com/stretchr/testify"} {
			require.NotContains(t, dependency, forTests, "the driver links %s", dependency)
		}
		require.NotEqual(t, "testing", dependency, "the driver links the testing package")
	}
}
