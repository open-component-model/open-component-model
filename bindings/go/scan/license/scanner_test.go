package license_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/blob/direct"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/cyclonedx"
	"ocm.software/open-component-model/bindings/go/scan/license"
	"ocm.software/open-component-model/bindings/go/scan/scantest"
	"ocm.software/open-component-model/bindings/go/scan/spdx"
)

var resource = scan.Resource{ComponentName: "example.org/app", ComponentVersion: "1.0.0", Name: "image", Version: "1.0.0", Type: "ociImage"}

func fixture(t *testing.T, name string) blob.ReadOnlyBlob {
	t.Helper()
	content, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	return direct.NewFromBytes(content)
}

func sbom(parts ...scan.Part) scan.Request {
	return scan.Request{Resource: resource, Target: scan.Target{Kind: scan.TargetKindSBOM, Parts: parts}}
}

// licence is the data of a licence finding. It is the shape the triage library reads:
// its observation key is package_name|package_version|license.name, and its policy
// categorises a licence finding by license.name.
type licence struct {
	PackageName    string  `json:"package_name"`
	PackageVersion *string `json:"package_version"`
	License        struct {
		Name string `json:"name"`
	} `json:"license"`
}

// found returns the findings of a result as "package@version: licence", in order.
func found(t *testing.T, result scan.PlatformResult) []string {
	t.Helper()
	require.Empty(t, result.Vulnerabilities)
	require.Nil(t, result.SBOM, "the result of an sbom has no sbom")
	require.Empty(t, result.Digest)
	lines := make([]string, 0, len(result.Other))
	for _, finding := range result.Other {
		require.Equal(t, scan.FindingTypeLicense, finding.Type)
		require.Nil(t, finding.Assessment)
		var data licence
		require.NoError(t, json.Unmarshal(finding.Data, &data, json.RejectUnknownMembers(true)), "the data has exactly the members of a licence finding")
		require.NotEmpty(t, data.PackageName)
		require.NotEmpty(t, data.License.Name)
		line := data.PackageName
		if data.PackageVersion != nil {
			require.NotEmpty(t, *data.PackageVersion)
			line += "@" + *data.PackageVersion
		}
		lines = append(lines, line+": "+data.License.Name)
	}
	return lines
}

func TestConformance(t *testing.T) {
	scantest.Run(t, func(t *testing.T) scan.Scanner {
		t.Helper()
		return license.New()
	}, scantest.NewFixtures(t))
}

func TestCapabilities(t *testing.T) {
	capabilities, err := license.New().Capabilities(t.Context())
	require.NoError(t, err)
	require.Equal(t, scan.Capabilities{
		Name:         "license",
		FindingTypes: []scan.FindingType{"finding/license"},
		TargetKinds:  []scan.TargetKind{scan.TargetKindSBOM},
	}, capabilities)
	require.True(t, capabilities.SBOMOnly(), "the scanner never gets content")
	require.True(t, capabilities.DBUpdatedAt.IsZero(), "nothing makes the licences of an artifact change")
	require.True(t, capabilities.AcceptsResourceType("anything"))
}

// A licence id and an expression of two licences on one component are three findings.
func TestScanCycloneDX(t *testing.T) {
	r := require.New(t)
	report, err := license.New().Scan(t.Context(), sbom(scan.Part{
		Platform:  "linux/amd64",
		MediaType: repository.MediaTypeCycloneDXJSON,
		Content:   fixture(t, "handcrafted.cdx.json"),
	}))
	r.NoError(err)
	r.Equal(scan.TargetKindSBOM, report.Target)
	r.True(report.DBUpdatedAt.IsZero())
	r.False(report.StartedAt.IsZero())
	r.False(report.FinishedAt.Before(report.StartedAt))
	r.Empty(report.Details)
	r.Len(report.Results, 1)
	r.Equal("linux/amd64", report.Results[0].Platform)
	r.Equal([]string{
		"dual@2.1.0: MIT",
		"dual@2.1.0: Apache-2.0",
		"dual@2.1.0: GPL-2.0-only",
	}, found(t, report.Results[0]))

	// The data is the legacy shape of a licence finding, member for member.
	r.JSONEq(`{"package_name": "dual", "package_version": "2.1.0", "license": {"name": "MIT"}}`, string(report.Results[0].Other[0].Data))
}

// A package whose concluded licence is NOASSERTION and whose declared licence is
// BSD-3-Clause is one finding.
func TestScanSPDX(t *testing.T) {
	r := require.New(t)
	report, err := license.New().Scan(t.Context(), sbom(scan.Part{
		MediaType: repository.MediaTypeSPDXJSON,
		Content:   fixture(t, "handcrafted.spdx.json"),
	}))
	r.NoError(err)
	r.Len(report.Results, 1)
	r.Empty(report.Results[0].Platform)
	r.Equal([]string{"libedit@20230828.3.1-r4: BSD-3-Clause"}, found(t, report.Results[0]))
}

// TestScanRealSBOMs scans an inventory Trivy 0.76.2 took of alpine 3.15.0 and an SBOM
// attestation of buildkit, both reduced.
func TestScanRealSBOMs(t *testing.T) {
	r := require.New(t)
	report, err := license.New().Scan(t.Context(), sbom(
		scan.Part{Platform: "linux/amd64", MediaType: repository.MediaTypeCycloneDXJSON, Content: fixture(t, "trivy-alpine-3.15.0-amd64.cdx.json")},
		scan.Part{Platform: "linux/arm64", MediaType: repository.MediaTypeSPDXJSON, Content: fixture(t, "buildkit-built-amd64.spdx.json")},
	))
	r.NoError(err)
	r.Len(report.Results, 2)

	r.Equal("linux/amd64", report.Results[0].Platform)
	r.Equal([]string{
		"alpine-baselayout@3.2.0-r18: GPL-2.0-only",
		"alpine-keys@2.4-r1: MIT",
		"apk-tools@2.12.7-r3: GPL-2.0-only",
		"busybox@1.34.1-r3: GPL-2.0-only",
		"ca-certificates-bundle@20191127-r7: MPL-2.0",
		"ca-certificates-bundle@20191127-r7: MIT",
		"libc-utils@0.7.2-r3: BSD-2-Clause",
		"libc-utils@0.7.2-r3: BSD-3-Clause",
		"libcrypto1.1@1.1.1l-r7: OpenSSL",
		"libretls@3.3.4-r2: ISC",
		"libretls@3.3.4-r2: BSD-3-Clause",
		"libretls@3.3.4-r2: MIT",
		"libssl1.1@1.1.1l-r7: OpenSSL",
		"musl-utils@1.2.2-r7: MIT",
		"musl-utils@1.2.2-r7: BSD-3-Clause",
		"musl-utils@1.2.2-r7: GPL-2.0-or-later",
		"musl@1.2.2-r7: MIT",
		"scanelf@1.3.3-r0: GPL-2.0-only",
		"ssl_client@1.34.1-r3: GPL-2.0-only",
		"zlib@1.2.11-r3: Zlib",
	}, found(t, report.Results[0]))

	// The same packages as buildkit's syft states them: expressions, and a licence the
	// document defines itself.
	r.Equal("linux/arm64", report.Results[1].Platform)
	r.Equal([]string{
		"alpine-baselayout@3.2.0-r18: GPL-2.0-only",
		"ca-certificates-bundle@20191127-r7: MPL-2.0",
		"ca-certificates-bundle@20191127-r7: MIT",
		"django@2.0: LicenseRef-BSD",
		"libretls@3.3.4-r2: ISC",
		"libretls@3.3.4-r2: BSD-3-Clause",
		"libretls@3.3.4-r2: MIT",
		"musl-utils@1.2.2-r7: LicenseRef-BSD",
		"musl-utils@1.2.2-r7: GPL-2.0-or-later",
		"musl-utils@1.2.2-r7: MIT",
		"zlib@1.2.11-r3: Zlib",
		"xz-libs@5.8.1-r0: 0BSD",
		"xz-libs@5.8.1-r0: GPL-2.0-or-later",
		"xz-libs@5.8.1-r0: LGPL-2.1-or-later",
	}, found(t, report.Results[1]))
}

func TestScanFindings(t *testing.T) {
	tests := []struct {
		name string
		doc  string
		want []string
	}{
		{
			name: "a licence named twice for a package is one finding",
			doc: `{"bomFormat": "CycloneDX", "components": [{"name": "a", "version": "1", "licenses": [
				{"license": {"id": "MIT"}}, {"license": {"id": "MIT"}}, {"expression": "(MPL-2.0 AND MIT) AND (MPL-2.0 AND MIT)"}]}]}`,
			want: []string{"a@1: MIT", "a@1: MPL-2.0"},
		},
		{
			name: "the same licence of two packages, and of two versions of a package, are findings of their own",
			doc: `{"bomFormat": "CycloneDX", "components": [
				{"name": "a", "version": "1", "licenses": [{"license": {"id": "MIT"}}]},
				{"name": "a", "version": "2", "licenses": [{"license": {"id": "MIT"}}]},
				{"name": "b", "version": "1", "licenses": [{"license": {"id": "MIT"}}]},
				{"name": "a", "version": "1", "licenses": [{"license": {"id": "MIT"}}]}]}`,
			want: []string{"a@1: MIT", "a@2: MIT", "b@1: MIT"},
		},
		{
			name: "a package without a version has a null package_version",
			doc:  `{"bomFormat": "CycloneDX", "components": [{"name": "a", "licenses": [{"license": {"id": "MIT"}}]}]}`,
			want: []string{"a: MIT"},
		},
		{
			name: "operators in any case, exceptions, and what groups",
			doc: `{"bomFormat": "CycloneDX", "components": [{"name": "a", "version": "1", "licenses": [
				{"expression": "GPL-2.0-or-later WITH Classpath-exception-2.0"},
				{"expression": "ISC and(BSD-3-Clause or  Zlib)"},
				{"expression": "((LGPL-2.1-only))"}]}]}`,
			want: []string{"a@1: GPL-2.0-or-later", "a@1: Classpath-exception-2.0", "a@1: ISC", "a@1: BSD-3-Clause", "a@1: Zlib", "a@1: LGPL-2.1-only"},
		},
		{
			name: "a name of several words stays one licence",
			doc: `{"bomFormat": "CycloneDX", "components": [{"name": "a", "version": "1", "licenses": [
				{"license": {"name": "Apache License, Version 2.0"}},
				{"license": {"name": "BSD AND GPL-2.0-or-later AND MIT"}},
				{"license": {"name": "GPL-2+-with-link-exception"}}]}]}`,
			want: []string{"a@1: Apache License, Version 2.0", "a@1: BSD", "a@1: GPL-2.0-or-later", "a@1: MIT", "a@1: GPL-2+-with-link-exception"},
		},
		{
			name: "what names no licence is no finding",
			doc: `{"bomFormat": "CycloneDX", "components": [{"name": "a", "version": "1", "licenses": [
				{"license": {"name": "NOASSERTION"}}, {"license": {"name": "NONE"}}, {"license": {"name": "AND"}},
				{"expression": "()"}, {"expression": "NOASSERTION OR MIT"}]}]}`,
			want: []string{"a@1: MIT"},
		},
		{
			name: "an inventory without licences has a result without findings",
			doc:  `{"bomFormat": "CycloneDX", "components": [{"name": "a", "version": "1"}]}`,
			want: []string{},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			report, err := license.New().Scan(t.Context(), sbom(scan.Part{
				MediaType: repository.MediaTypeCycloneDXJSON,
				Content:   direct.NewFromBytes([]byte(tc.doc)),
			}))
			require.NoError(t, err)
			require.Len(t, report.Results, 1, "a report is never without results")
			require.Equal(t, tc.want, found(t, report.Results[0]))
		})
	}
}

func TestScanReadsADocumentAsItsMediaTypeSays(t *testing.T) {
	const (
		cyclonedxDocument = `{"bomFormat": "CycloneDX", "components": [{"name": "a", "version": "1", "licenses": [{"license": {"id": "MIT"}}]}]}`
		spdxDocument      = `{"spdxVersion": "SPDX-2.3", "packages": [{"name": "b", "versionInfo": "2", "licenseDeclared": "ISC"}]}`
	)
	tests := []struct {
		name      string
		mediaType string
		doc       string
		want      []string
		wantErr   string
		wantIs    error
	}{
		{name: "CycloneDX", mediaType: "application/vnd.cyclonedx+json", doc: cyclonedxDocument, want: []string{"a@1: MIT"}},
		{name: "CycloneDX with its version", mediaType: "application/vnd.cyclonedx+json; version=1.6", doc: cyclonedxDocument, want: []string{"a@1: MIT"}},
		{name: "SPDX", mediaType: "application/spdx+json", doc: spdxDocument, want: []string{"b@2: ISC"}},
		{name: "no media type, CycloneDX", doc: cyclonedxDocument, want: []string{"a@1: MIT"}},
		{name: "no media type, SPDX", doc: spdxDocument, want: []string{"b@2: ISC"}},
		{name: "a general media type, CycloneDX", mediaType: "application/json", doc: cyclonedxDocument, want: []string{"a@1: MIT"}},
		{name: "a general media type, SPDX", mediaType: "application/octet-stream", doc: spdxDocument, want: []string{"b@2: ISC"}},
		{name: "a media type that is none, SPDX", mediaType: "spdx;;", doc: spdxDocument, want: []string{"b@2: ISC"}},
		{
			name: "SPDX under the media type of CycloneDX", mediaType: "application/vnd.cyclonedx+json", doc: spdxDocument,
			wantErr: "license: sbom part 0 (linux/amd64): not a cyclonedx document", wantIs: cyclonedx.ErrNotCycloneDX,
		},
		{
			name: "CycloneDX under the media type of SPDX", mediaType: "application/spdx+json", doc: cyclonedxDocument,
			wantErr: "not an spdx document", wantIs: spdx.ErrNotSPDX,
		},
		{
			name: "no media type, neither format", doc: `{"_type": "https://in-toto.io/Statement/v0.1", "predicate": {}}`,
			wantErr: `media type "": the document is neither CycloneDX nor SPDX JSON`,
		},
		{name: "no media type, broken CycloneDX", doc: `{"bomFormat": "CycloneDX", "components": {}}`, wantErr: "failed to read cyclonedx components"},
		{name: "no media type, broken SPDX", doc: `{"spdxVersion": "SPDX-2.3", "packages": {}}`, wantErr: "failed to read spdx packages"},
		{name: "no media type, no JSON", doc: `<bom/>`, wantErr: "failed to read cyclonedx document"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			report, err := license.New().Scan(t.Context(), sbom(scan.Part{
				Platform:  "linux/amd64",
				MediaType: tc.mediaType,
				Content:   direct.NewFromBytes([]byte(tc.doc)),
			}))
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Nil(t, report, "there are no partial reports")
				if tc.wantIs != nil {
					require.ErrorIs(t, err, tc.wantIs)
				}
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, found(t, report.Results[0]))
		})
	}
}

func TestScanRefusesWhatIsNoSBOM(t *testing.T) {
	for _, kind := range []scan.TargetKind{scan.TargetKindOCILayout, scan.TargetKindArchive, scan.TargetKindFile, "container", ""} {
		report, err := license.New().Scan(t.Context(), scan.Request{
			Resource: resource,
			Target:   scan.Target{Kind: kind, Parts: []scan.Part{{Content: direct.NewFromBytes([]byte("content"))}}},
		})
		require.ErrorIs(t, err, scan.ErrUnsupported, kind)
		require.Nil(t, report)
	}
}

// unreadable is content that cannot be opened.
type unreadable struct{}

func (unreadable) ReadCloser() (io.ReadCloser, error) { return nil, errors.New("gone") }

func TestScanFailures(t *testing.T) {
	good := scan.Part{Platform: "linux/amd64", Content: fixture(t, "handcrafted.cdx.json")}

	t.Run("a target without parts", func(t *testing.T) {
		report, err := license.New().Scan(t.Context(), sbom())
		require.ErrorContains(t, err, "sbom target has no parts")
		require.Nil(t, report)
	})

	t.Run("a part without content", func(t *testing.T) {
		report, err := license.New().Scan(t.Context(), sbom(good, scan.Part{Platform: "linux/arm64"}))
		require.ErrorContains(t, err, "license: sbom part 1 (linux/arm64): no content")
		require.Nil(t, report)
	})

	t.Run("content that cannot be read", func(t *testing.T) {
		report, err := license.New().Scan(t.Context(), sbom(good, scan.Part{Content: unreadable{}}))
		require.ErrorContains(t, err, "license: sbom part 1: gone")
		require.Nil(t, report)
	})

	t.Run("a context that is done", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		report, err := license.New().Scan(ctx, sbom(good))
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, report)
	})
}
