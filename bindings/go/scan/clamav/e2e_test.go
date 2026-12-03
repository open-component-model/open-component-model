package clamav

import (
	"encoding/json/v2"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/service"
)

// The test with the real ClamAV runs only when asked for:
//
//	ODG_CLAMAV_E2E=1               run it
//	ODG_CLAMAV_BINARY              clamscan executable (default: clamscan on PATH)
//	ODG_CLAMAV_FRESHCLAM           freshclam executable (default: freshclam on PATH)
//	ODG_CLAMAV_CACHE_DIR           cache directory; a database in it is updated, not
//	                               downloaded again (default: a new directory, which
//	                               downloads the whole database)
//	ODG_CLAMAV_MIRROR              where the database is downloaded from
//	ODG_CLAMAV_ENDPOINT            instead of all of the above: the URL of a running
//	                               ClamAV scanner service, which is scanned through
//	ODG_CLAMAV_MAX_FILE_SIZE       the file size limit the scanner (or the service) runs
//	                               with; with it a file above the limit is part of
//	                               the content and has to be reported as not scanned
//
// What it scans is made here, at run time: no file of the repository holds a test
// virus. The antivirus test string is put together from its two halves.
const (
	testStringHead = `X5O!P%@AP[4\PZX54(P^)7CC)7}$EICAR-STAN`
	testStringTail = `DARD-ANTIVIRUS-TEST-FILE!$H+H*`
)

// realFinding is the data of a finding as the scanner reports it.
type realFinding struct {
	Finding struct {
		Filename      string `json:"filename"`
		ContentDigest string `json:"content_digest"`
		Malware       string `json:"malware"`
		Context       string `json:"context"`
	} `json:"finding"`
	OctetsCount int64  `json:"octets_count"`
	Severity    string `json:"severity"`
}

func realFindings(t *testing.T, result scan.PlatformResult) []realFinding {
	t.Helper()
	findings := make([]realFinding, 0, len(result.Other))
	for _, entry := range result.Other {
		require.Equal(t, FindingTypeMalware, entry.Type)
		var finding realFinding
		require.NoError(t, json.Unmarshal(entry.Data, &finding))
		findings = append(findings, finding)
	}
	return findings
}

// byFile returns the findings of a file.
func byFile(findings []realFinding, filename string) []realFinding {
	var matching []realFinding
	for _, finding := range findings {
		if finding.Finding.Filename == filename {
			matching = append(matching, finding)
		}
	}
	return matching
}

func TestRealClamAV(t *testing.T) {
	if os.Getenv("ODG_CLAMAV_E2E") != "1" {
		t.Skip("set ODG_CLAMAV_E2E=1 to scan with the real ClamAV")
	}
	var maxFileSize int64
	if value := os.Getenv("ODG_CLAMAV_MAX_FILE_SIZE"); value != "" {
		var err error
		maxFileSize, err = strconv.ParseInt(value, 10, 64)
		require.NoError(t, err)
	}

	var scanner scan.Scanner
	if endpoint := os.Getenv("ODG_CLAMAV_ENDPOINT"); endpoint != "" {
		client, err := service.NewClient(endpoint, &http.Client{Timeout: 30 * time.Minute})
		require.NoError(t, err)
		scanner = service.NewRemote(client)
	} else {
		cacheDir := os.Getenv("ODG_CLAMAV_CACHE_DIR")
		if cacheDir == "" {
			cacheDir = t.TempDir()
		}
		local := New(
			WithBinary(os.Getenv("ODG_CLAMAV_BINARY")), WithFreshclamBinary(os.Getenv("ODG_CLAMAV_FRESHCLAM")),
			WithCacheDir(cacheDir), WithTempDir(t.TempDir()), WithDBMirror(os.Getenv("ODG_CLAMAV_MIRROR")),
			WithLimits(Limits{MaxFileSize: maxFileSize}),
		)
		_, err := local.Capabilities(t.Context())
		require.ErrorIs(t, err, ErrNotReady)
		started := time.Now()
		require.NoError(t, local.RefreshDB(t.Context()))
		current := local.database.Load()
		t.Logf("database ready after %s: ClamAV %s, signatures %d of %s, unpacks RAR: %t",
			time.Since(started).Round(time.Millisecond), current.version, current.signatures, current.published.Format(time.RFC3339), current.rar)
		started = time.Now()
		require.NoError(t, local.RefreshDB(t.Context()))
		t.Logf("second refresh, nothing new: %s", time.Since(started).Round(time.Millisecond))
		scanner = local
	}

	declared, err := scanner.Capabilities(t.Context())
	require.NoError(t, err)
	require.Equal(t, Name, declared.Name)
	require.NotEmpty(t, declared.Version)
	require.True(t, declared.DBUpdatedAt.IsZero())
	require.Equal(t, []scan.FindingType{FindingTypeMalware}, declared.FindingTypes)

	testString := testStringHead + testStringTail
	isTest := regexp.MustCompile(`(?i)eicar`)
	nested := gzipOf(t, tarOf(t, map[string]string{"inner/one.com": testString, "inner/two.txt": "clean\n"}))
	deep := strings.Repeat("d/", 30) + "sample.com"
	rar := rarMagic + "\x01\x00" + strings.Repeat("filler ", 100)

	base := gzipLayer(t, map[string]string{
		"etc/os-release":      "ID=test\n",
		"opt/test/sample.com": testString,
		"opt/test/empty":      "",
	})
	arm64Files := map[string]string{"srv/nested.tgz": string(nested), deep: testString, "srv/packed.rar": rar}
	if maxFileSize > 0 {
		arm64Files["srv/big.bin"] = strings.Repeat("0123456789abcdef", int(maxFileSize/16)+1)
	}
	arm64 := tarLayer(t, arm64Files)
	amd64 := tarLayer(t, map[string]string{"usr/bin/app": "amd64\n"})
	target, _ := layoutTarget(t,
		testImage{os: "linux", architecture: "amd64", layers: []testLayer{base, amd64}},
		testImage{os: "linux", architecture: "arm64", layers: []testLayer{base, arm64}},
	)

	started := time.Now()
	report, err := scanner.Scan(t.Context(), request(target))
	require.NoError(t, err)
	t.Logf("layout scanned in %s: %v", time.Since(started).Round(time.Millisecond), report.Details)
	require.Len(t, report.Results, 2)
	require.Equal(t, "linux/amd64", report.Results[0].Platform)
	require.Equal(t, "linux/arm64", report.Results[1].Platform)

	// The file of the shared layer is reported for both platforms, and nothing else
	// for the platform whose own layer is clean.
	for _, result := range report.Results {
		findings := byFile(realFindings(t, result), "opt/test/sample.com")
		require.NotEmpty(t, findings, "%s: %v", result.Platform, realFindings(t, result))
		for _, finding := range findings {
			require.Regexp(t, isTest, finding.Finding.Malware)
			require.Equal(t, digestOf([]byte(testString)), finding.Finding.ContentDigest)
			require.Equal(t, base.digest(), finding.Finding.Context)
			require.Equal(t, int64(len(testString)), finding.OctetsCount)
			require.Equal(t, SeverityFound, finding.Severity)
		}
	}
	amd64Findings, arm64Findings := realFindings(t, report.Results[0]), realFindings(t, report.Results[1])
	require.Len(t, byFile(amd64Findings, "opt/test/sample.com"), len(amd64Findings))
	for _, finding := range arm64Findings {
		t.Logf("linux/arm64: %s: %s (%s)", finding.Finding.Filename, finding.Finding.Malware, finding.Severity)
	}

	// An archive inside of a layer is unpacked by ClamAV: the finding names the archive.
	inArchive := byFile(arm64Findings, "srv/nested.tgz")
	require.NotEmpty(t, inArchive)
	require.Regexp(t, isTest, inArchive[0].Finding.Malware)
	require.Equal(t, digestOf(nested), inArchive[0].Finding.ContentDigest)
	require.Equal(t, arm64.digest(), inArchive[0].Finding.Context)
	// A file thirty directories down is found.
	require.NotEmpty(t, byFile(arm64Findings, deep))

	notScanned := 0
	// A RAR archive is unpacked or reported, never passed over.
	packed := byFile(arm64Findings, "srv/packed.rar")
	if report.Details[DetailRARNotUnpacked] == "0" {
		require.Empty(t, packed)
	} else {
		require.Equal(t, "1", report.Details[DetailRARNotUnpacked])
		require.Len(t, packed, 1)
		require.Equal(t, SignatureRARNotUnpacked, packed[0].Finding.Malware)
		require.Equal(t, SeverityScannerLimitation, packed[0].Severity)
		notScanned++
	}
	if maxFileSize > 0 {
		big := byFile(arm64Findings, "srv/big.bin")
		require.Len(t, big, 1)
		require.Equal(t, "Heuristics.Limits.Exceeded.MaxFileSize", big[0].Finding.Malware)
		require.Equal(t, SeverityScannerLimitation, big[0].Severity)
		notScanned++
	}
	require.Equal(t, strconv.Itoa(notScanned), report.Details[DetailFilesNotScanned])
	require.Equal(t, "3", report.Details[DetailInfectedFiles])
	require.Equal(t, strconv.Itoa(4+len(arm64Files)-notScanned), report.Details[DetailFilesScanned])

	version, err := strconv.Atoi(report.Details[DetailSignatureVersion])
	require.NoError(t, err)
	require.Positive(t, version)
	published, err := time.Parse(time.RFC3339, report.Details[DetailSignatureTime])
	require.NoError(t, err)
	require.WithinDuration(t, time.Now(), published, 7*24*time.Hour)
	signatures, err := strconv.Atoi(report.Details[DetailSignatures])
	require.NoError(t, err)
	require.Greater(t, signatures, 1_000_000)

	t.Run("clean archive", func(t *testing.T) {
		report, err := scanner.Scan(t.Context(), request(archiveTarget(t, map[string]string{"a/b.txt": "clean\n", "c.txt": "clean too\n"})))
		require.NoError(t, err)
		require.Len(t, report.Results, 1)
		require.Empty(t, report.Results[0].Other)
		require.Equal(t, "2", report.Details[DetailFilesScanned])
		require.Equal(t, "0", report.Details[DetailInfectedFiles])
	})
	t.Run("file", func(t *testing.T) {
		report, err := scanner.Scan(t.Context(), request(fileTarget(testString)))
		require.NoError(t, err)
		findings := realFindings(t, report.Results[0])
		require.NotEmpty(t, findings)
		require.Equal(t, digestOf([]byte(testString)), findings[0].Finding.Filename)
		require.Empty(t, findings[0].Finding.Context)
	})
}
