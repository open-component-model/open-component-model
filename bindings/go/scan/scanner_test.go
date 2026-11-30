package scan_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/scan"
)

func TestParseMode(t *testing.T) {
	tests := []struct {
		in      string
		want    scan.Mode
		wantErr bool
	}{
		{in: "", want: scan.ModeBinary},
		{in: "binary", want: scan.ModeBinary},
		{in: "sbom", want: scan.ModeSBOM},
		{in: "sbom_with_binary_fallback", want: scan.ModeSBOMWithBinaryFallback},
		{in: "Binary", wantErr: true},
		{in: "sbom-with-binary-fallback", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			r := require.New(t)
			got, err := scan.ParseMode(tt.in)
			if tt.wantErr {
				r.ErrorContains(err, "unknown scan mode")
				r.Empty(got)
				return
			}
			r.NoError(err)
			r.Equal(tt.want, got)
		})
	}

	require.Equal(t, scan.ModeBinary, scan.DefaultMode, "the default mode is a user decision")
}

func TestTargetKind_Valid(t *testing.T) {
	r := require.New(t)
	// The literals are part of the scanner contract.
	for _, kind := range []scan.TargetKind{"sbom", "oci_layout", "archive", "file"} {
		r.True(kind.Valid(), kind)
	}
	r.Equal(
		[]scan.TargetKind{"sbom", "oci_layout", "archive", "file"},
		[]scan.TargetKind{scan.TargetKindSBOM, scan.TargetKindOCILayout, scan.TargetKindArchive, scan.TargetKindFile},
	)
	r.False(scan.TargetKind("").Valid())
	r.False(scan.TargetKind("image").Valid())
}

func TestCapabilities(t *testing.T) {
	tests := []struct {
		name         string
		capabilities scan.Capabilities
		targets      map[scan.TargetKind]bool
		types        map[string]bool
		sbomOnly     bool
	}{
		{
			name:    "nothing declared accepts anything",
			targets: map[scan.TargetKind]bool{scan.TargetKindSBOM: true, scan.TargetKindOCILayout: true, scan.TargetKindFile: true},
			types:   map[string]bool{"ociImage": true, "helmChart": true},
		},
		{
			name: "declared kinds and types",
			capabilities: scan.Capabilities{
				TargetKinds:   []scan.TargetKind{scan.TargetKindSBOM, scan.TargetKindOCILayout},
				ResourceTypes: []string{"ociImage", "sbom"},
			},
			targets: map[scan.TargetKind]bool{scan.TargetKindSBOM: true, scan.TargetKindOCILayout: true, scan.TargetKindArchive: false, scan.TargetKindFile: false},
			types:   map[string]bool{"ociImage": true, "sbom": true, "helmChart": false, "": false},
		},
		{
			name:         "a scanner that only matches sboms",
			capabilities: scan.Capabilities{TargetKinds: []scan.TargetKind{scan.TargetKindSBOM}},
			targets:      map[scan.TargetKind]bool{scan.TargetKindSBOM: true, scan.TargetKindOCILayout: false},
			types:        map[string]bool{"ociImage": true},
			sbomOnly:     true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)
			for kind, want := range tt.targets {
				r.Equal(want, tt.capabilities.AcceptsTarget(kind), kind)
			}
			for resourceType, want := range tt.types {
				r.Equal(want, tt.capabilities.AcceptsResourceType(resourceType), resourceType)
			}
			r.Equal(tt.sbomOnly, tt.capabilities.SBOMOnly())
		})
	}
}

func TestSBOMMediaType(t *testing.T) {
	require.Equal(t, repository.MediaTypeCycloneDXJSON, scan.SBOM{Format: scan.SBOMFormatCycloneDX}.MediaType())
	require.Equal(t, repository.MediaTypeSPDXJSON, scan.SBOM{Format: scan.SBOMFormatSPDX}.MediaType())
	require.Empty(t, scan.SBOM{Format: "syft"}.MediaType())
	require.Empty(t, scan.SBOM{}.MediaType())
	require.Equal(t, "unrated_vulnerabilities", scan.DetailUnratedVulnerabilities, "the key is part of stored scan details")
}

// The list is what the scanners that take content declare, and what resources are
// selected by.
func TestContentResourceTypes(t *testing.T) {
	types := scan.ContentResourceTypes()
	require.Equal(t, []string{"blob", "directoryTree", "executable", "ociArtifact", "ociImage", "sbom"}, types)

	// Every call gives a slice of its own.
	types[0] = "changed"
	require.Equal(t, "blob", scan.ContentResourceTypes()[0])

	declared := scan.Capabilities{ResourceTypes: scan.ContentResourceTypes()}
	require.True(t, declared.AcceptsResourceType("ociImage"))
	require.False(t, declared.AcceptsResourceType("helmChart"))
}
