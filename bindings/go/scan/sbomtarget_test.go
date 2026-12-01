package scan_test

import (
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/scan"
)

func readPart(t *testing.T, part scan.Part) string {
	t.Helper()
	reader, err := part.Content.ReadCloser()
	require.NoError(t, err)
	defer reader.Close()
	data, err := io.ReadAll(reader)
	require.NoError(t, err)
	return string(data)
}

func TestNewSBOMPart(t *testing.T) {
	tests := []struct {
		name          string
		platform      string
		sbom          scan.SBOM
		wantMediaType string
		wantErr       string
	}{
		{
			name:          "cyclonedx of a platform",
			platform:      "linux/arm64",
			sbom:          scan.SBOM{Format: scan.SBOMFormatCycloneDX, Document: []byte(`{"bomFormat":"CycloneDX"}`)},
			wantMediaType: repository.MediaTypeCycloneDXJSON,
		},
		{
			name:          "spdx without platform",
			sbom:          scan.SBOM{Format: scan.SBOMFormatSPDX, Document: []byte(`{"spdxVersion":"SPDX-2.3"}`)},
			wantMediaType: repository.MediaTypeSPDXJSON,
		},
		{
			name:     "unknown format",
			platform: "linux/arm64",
			sbom:     scan.SBOM{Format: "syft", Document: []byte(`{}`)},
			wantErr:  `unknown sbom format "syft" for linux/arm64`,
		},
		{
			name:    "no document",
			sbom:    scan.SBOM{Format: scan.SBOMFormatCycloneDX},
			wantErr: "sbom has no document",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			part, err := scan.NewSBOMPart(tt.platform, tt.sbom)
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.platform, part.Platform)
			require.Equal(t, tt.wantMediaType, part.MediaType)
			require.Equal(t, string(tt.sbom.Document), readPart(t, part))
			mediaType, known := part.Content.(blob.MediaTypeAware).MediaType()
			require.True(t, known)
			require.Equal(t, tt.wantMediaType, mediaType, "the content knows its media type")
			// The content can be read more than once: a scan may be repeated.
			require.Equal(t, string(tt.sbom.Document), readPart(t, part))
		})
	}
}

func TestSBOMTarget(t *testing.T) {
	cyclonedx := &scan.SBOM{Format: scan.SBOMFormatCycloneDX, Document: []byte(`{"bomFormat":"CycloneDX"}`)}
	spdx := &scan.SBOM{Format: scan.SBOMFormatSPDX, Document: []byte(`{"spdxVersion":"SPDX-2.3"}`)}

	t.Run("one part per result, ordered by platform", func(t *testing.T) {
		r := require.New(t)
		target, err := scan.SBOMTarget([]scan.PlatformResult{
			{Platform: "linux/arm64", SBOM: spdx, Vulnerabilities: []scan.VulnerabilityFinding{{CVE: "CVE-1"}}},
			{Platform: "linux/amd64", SBOM: cyclonedx},
		})
		r.NoError(err)
		r.Equal(scan.TargetKindSBOM, target.Kind)
		r.Len(target.Parts, 2)
		r.Equal("linux/amd64", target.Parts[0].Platform)
		r.Equal(repository.MediaTypeCycloneDXJSON, target.Parts[0].MediaType)
		r.JSONEq(`{"bomFormat":"CycloneDX"}`, readPart(t, target.Parts[0]))
		r.Equal("linux/arm64", target.Parts[1].Platform)
		r.Equal(repository.MediaTypeSPDXJSON, target.Parts[1].MediaType)
		r.JSONEq(`{"spdxVersion":"SPDX-2.3"}`, readPart(t, target.Parts[1]))
	})

	t.Run("content without platforms", func(t *testing.T) {
		target, err := scan.SBOMTarget([]scan.PlatformResult{{SBOM: cyclonedx}})
		require.NoError(t, err)
		require.Len(t, target.Parts, 1)
		require.Empty(t, target.Parts[0].Platform)
	})

	t.Run("a result without sbom", func(t *testing.T) {
		_, err := scan.SBOMTarget([]scan.PlatformResult{{Platform: "linux/amd64", SBOM: cyclonedx}, {Platform: "linux/arm64"}})
		require.ErrorIs(t, err, scan.ErrSBOMNotAvailable)
		require.ErrorContains(t, err, "the scan returned none for linux/arm64")
	})

	t.Run("no results", func(t *testing.T) {
		_, err := scan.SBOMTarget(nil)
		require.ErrorIs(t, err, scan.ErrSBOMNotAvailable)
	})

	t.Run("an sbom that cannot be scanned is not an sbom that is missing", func(t *testing.T) {
		_, err := scan.SBOMTarget([]scan.PlatformResult{{Platform: "linux/amd64", SBOM: &scan.SBOM{Format: "syft", Document: []byte(`{}`)}}})
		require.ErrorContains(t, err, `unknown sbom format "syft"`)
		require.NotErrorIs(t, err, scan.ErrSBOMNotAvailable)
	})
}
