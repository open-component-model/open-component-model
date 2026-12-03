package bdba_test

import (
	"bytes"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob/direct"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/bdba"
	"ocm.software/open-component-model/bindings/go/scan/bdba/bdbatest"
	"ocm.software/open-component-model/bindings/go/scan/internal/benchdata"
)

const (
	// digestHex is the artifact the tests scan.
	digestHex = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	digest    = "sha256:" + digestHex
	// otherHex is another artifact.
	otherHex = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"

	amd64 = "linux/amd64"
	arm64 = "linux/arm64"

	vectorCritical = "AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H"
)

// What the BDBA of most tests finds in an upload.
var (
	// A component with a vulnerability that has both scores and a vector, and one that
	// affects other versions only.
	openssl = bdbatest.Component{
		Name: "openssl", Version: "1.1.1k", Licenses: []string{"OpenSSL"},
		Vulnerabilities: []bdbatest.Vulnerability{
			{CVE: "CVE-2021-3711", CVSS2: 7.5, CVSS3: 9.8, Vector3: vectorCritical, Summary: "A buffer overflow in the SM2 decryption."},
			{CVE: "CVE-2014-0160", CVSS2: 5.0, CVSS3: 7.5, Summary: "Heartbleed.", Historical: true},
		},
	}
	// A vector that names its version.
	zlib = bdbatest.Component{
		Name: "zlib", Version: "1.2.11", Licenses: []string{"Zlib"},
		Vulnerabilities: []bdbatest.Vulnerability{
			{CVE: "CVE-2018-25032", CVSS2: 5.0, CVSS3: 7.5, Vector3: "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:N/I:N/A:H", Summary: "Memory corruption when deflating."},
		},
	}
	// No version, two licences, and a vulnerability from before CVSS v3.
	busybox = bdbatest.Component{
		Name: "busybox", Licenses: []string{"GPL-2.0-only", "GPL-2.0-or-later"},
		Vulnerabilities: []bdbatest.Vulnerability{
			{CVE: "CVE-2011-2716", CVSS2: 6.8, Summary: "The DHCP client does not sanitise host names."},
		},
	}
	// No licence; one vulnerability without any score, one without an id.
	musl = bdbatest.Component{
		Name: "musl", Version: "1.2.2",
		Vulnerabilities: []bdbatest.Vulnerability{
			{CVE: "CVE-2024-0100"},
			{CVSS3: 5.0},
		},
	}
)

// resource is the usage the tests scan on behalf of.
func resource(digest string) scan.Resource {
	return scan.Resource{
		ComponentName: "example.org/app", ComponentVersion: "1.0.0",
		Name: "image", Version: "1.0.0", Type: "ociImage", Digest: digest,
	}
}

// httpClient returns a client whose connections end with the test.
func httpClient(t *testing.T) *http.Client {
	t.Helper()
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Timeout: time.Minute}
}

// newClient returns a client of the fake server.
func newClient(t *testing.T, fake *bdbatest.Server, opts ...bdba.ClientOption) *bdba.Client {
	t.Helper()
	client, err := bdba.NewClient(fake.URL, fake.APIToken, httpClient(t), opts...)
	require.NoError(t, err)
	return client
}

// scratch is where the scanners of a test unpack layouts.
func scratch(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Cleanup(func() {
		left, err := os.ReadDir(dir)
		if err == nil && len(left) > 0 {
			t.Errorf("a scan left %d entries in its temporary directory, the first is %s", len(left), left[0].Name())
		}
	})
	return dir
}

// newScanner returns a scanner for the fake server that does not wait long for
// anything. It is not connected.
func newScanner(t *testing.T, fake *bdbatest.Server, opts ...bdba.Option) *bdba.Scanner {
	t.Helper()
	return bdba.New(newClient(t, fake), fake.Group, append([]bdba.Option{
		bdba.WithPollInterval(time.Millisecond),
		bdba.WithScanTimeout(30 * time.Second),
		bdba.WithTempDir(scratch(t)),
	}, opts...)...)
}

// connected returns a scanner for the fake server that is ready.
func connected(t *testing.T, fake *bdbatest.Server, opts ...bdba.Option) *bdba.Scanner {
	t.Helper()
	scanner := newScanner(t, fake, opts...)
	require.NoError(t, scanner.Connect(t.Context()))
	return scanner
}

// layout returns an OCI layout with images for the first platforms of the generated
// layouts (linux/amd64, linux/arm64, …) and one attestation manifest, and its
// description.
func layout(t *testing.T, platforms int) (scan.Target, benchdata.Layout) {
	t.Helper()
	var archive bytes.Buffer
	description, err := benchdata.OCILayout(&archive, platforms, 0)
	require.NoError(t, err)
	content := direct.NewFromBytes(archive.Bytes(), direct.WithMediaType(description.MediaType))
	return scan.Target{Kind: scan.TargetKindOCILayout, Parts: []scan.Part{{MediaType: description.MediaType, Content: content}}}, description
}

// file returns a target of the kind file or archive with the given content.
func file(kind scan.TargetKind, content string) scan.Target {
	return scan.Target{Kind: kind, Parts: []scan.Part{{Content: direct.NewFromBytes([]byte(content))}}}
}

// sboms returns an sbom target with one part per platform. BDBA is not given the
// documents; they say nothing.
func sboms(platforms ...string) scan.Target {
	target := scan.Target{Kind: scan.TargetKindSBOM}
	for _, platform := range platforms {
		target.Parts = append(target.Parts, scan.Part{
			Platform:  platform,
			MediaType: repository.MediaTypeCycloneDXJSON,
			Content:   direct.NewFromBytes([]byte(`{"bomFormat":"CycloneDX","specVersion":"1.5","version":1}`), direct.WithMediaType(repository.MediaTypeCycloneDXJSON)),
		})
	}
	return target
}

// request returns a request to scan a target as the artifact with the given digest.
func request(digest string, target scan.Target) scan.Request {
	return scan.Request{Resource: resource(digest), Target: target}
}

// attributes returns the custom data a product of the artifact with the given digest
// is found by.
func attributes(hex, platform string) map[string]string {
	return map[string]string{bdba.CustomDataDigest: hex, bdba.CustomDataPlatform: platform}
}

// byCVE returns the vulnerabilities of a result by their id.
func byCVE(t *testing.T, result scan.PlatformResult) map[string]scan.VulnerabilityFinding {
	t.Helper()
	findings := map[string]scan.VulnerabilityFinding{}
	for _, finding := range result.Vulnerabilities {
		require.NotContains(t, findings, finding.CVE)
		findings[finding.CVE] = finding
	}
	return findings
}

// licences returns the data of the licence findings of a result.
func licences(t *testing.T, result scan.PlatformResult) []string {
	t.Helper()
	var data []string
	for _, finding := range result.Other {
		require.Equal(t, scan.FindingTypeLicense, finding.Type)
		data = append(data, string(finding.Data))
	}
	return data
}
