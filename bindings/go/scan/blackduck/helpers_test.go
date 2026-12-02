package blackduck_test

import (
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob/direct"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/blackduck"
	"ocm.software/open-component-model/bindings/go/scan/blackduck/blackducktest"
	"ocm.software/open-component-model/bindings/go/scan/scantest"
)

const (
	// project is the name of the Black Duck project of the scanners under test.
	project = "odg"
	// digestHex is the artifact the tests scan, as the version of that project.
	digestHex = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	digest    = "sha256:" + digestHex
	// otherHex is another artifact.
	otherHex = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
)

// The vulnerabilities the Black Duck of most tests knows.
var (
	openssl = blackducktest.Finding{
		Component: "OpenSSL", Version: "1.1.1k", OriginID: "openssl/1.1.1k", PackageURL: "pkg:generic/openssl@1.1.1k",
		ID: "BDSA-2021-3475", Related: "CVE-2021-3711", OverallScore: new(8.4), BaseScore: new(9.8), Severity: "HIGH",
		Description: "A buffer overflow in the SM2 decryption.",
	}
	zlib = blackducktest.Finding{
		Component: "zlib", Version: "1.2.11", OriginID: "zlib/1.2.11",
		ID: "CVE-2018-25032", BaseScore: new(7.5), Severity: "HIGH",
		Description: "Memory corruption when deflating.",
	}
	busybox = blackducktest.Finding{
		Component: "BusyBox", Version: "1.33.1", OriginID: "busybox/1.33.1",
		ID: "CVE-2021-42374", Severity: "medium",
		Description: "An out-of-bounds read in unlzma.",
	}
)

// httpClient returns a client whose connections end with the test.
func httpClient(t *testing.T) *http.Client {
	t.Helper()
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Timeout: time.Minute}
}

// newClient returns a client of the fake server.
func newClient(t *testing.T, fake *blackducktest.Server, opts ...blackduck.ClientOption) *blackduck.Client {
	t.Helper()
	client, err := blackduck.NewClient(fake.URL, fake.APIToken, httpClient(t), opts...)
	require.NoError(t, err)
	return client
}

// newScanner returns a scanner for the fake server that does not wait long for
// anything. It is not connected.
func newScanner(t *testing.T, fake *blackducktest.Server, opts ...blackduck.Option) *blackduck.Scanner {
	t.Helper()
	return blackduck.New(newClient(t, fake), append([]blackduck.Option{
		blackduck.WithPollInterval(time.Millisecond),
		blackduck.WithScanTimeout(30 * time.Second),
	}, opts...)...)
}

// connected returns a scanner for the fake server that is ready.
func connected(t *testing.T, fake *blackducktest.Server, opts ...blackduck.Option) *blackduck.Scanner {
	t.Helper()
	scanner := newScanner(t, fake, opts...)
	require.NoError(t, scanner.Connect(t.Context()))
	return scanner
}

// sbomTarget returns the SBOMs of two platforms of an artifact.
func sbomTarget(t *testing.T) scan.Target {
	t.Helper()
	return scan.Target{Kind: scan.TargetKindSBOM, Parts: scantest.NewFixtures(t).SBOMParts}
}

// request returns a request to scan the SBOMs of the artifact with the given digest.
func request(t *testing.T, digest string) scan.Request {
	t.Helper()
	return scan.Request{
		Resource: scan.Resource{
			ComponentName: "example.org/app", ComponentVersion: "1.0.0",
			Name: "image", Version: "1.0.0", Type: "ociImage", Digest: digest,
		},
		Target: sbomTarget(t),
	}
}

// documents returns the documents of the parts of a target.
func documents(t *testing.T, target scan.Target) [][]byte {
	t.Helper()
	read := make([][]byte, 0, len(target.Parts))
	for _, part := range target.Parts {
		reader, err := part.Content.ReadCloser()
		require.NoError(t, err)
		document, err := io.ReadAll(reader)
		require.NoError(t, err)
		require.NoError(t, reader.Close())
		read = append(read, document)
	}
	return read
}

// part returns an SBOM part with the given content.
func part(platform, mediaType, content string) scan.Part {
	return scan.Part{
		Platform:  platform,
		MediaType: mediaType,
		Content:   direct.NewFromBytes([]byte(content), direct.WithMediaType(mediaType)),
	}
}

// cycloneDX is the media type of the SBOMs the scanner is given.
const cycloneDX = repository.MediaTypeCycloneDXJSON

// byID returns the findings of a report by the id of their vulnerability.
func byID(t *testing.T, report *scan.Report) map[string]scan.VulnerabilityFinding {
	t.Helper()
	require.NotNil(t, report)
	require.Len(t, report.Results, 1, "black duck attributes nothing to platforms: one result for all")
	require.Empty(t, report.Results[0].Platform)
	findings := map[string]scan.VulnerabilityFinding{}
	for _, finding := range report.Results[0].Vulnerabilities {
		require.NotContains(t, findings, finding.CVE)
		findings[finding.CVE] = finding
	}
	return findings
}
