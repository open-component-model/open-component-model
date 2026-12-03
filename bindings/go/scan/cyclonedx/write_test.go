package cyclonedx_test

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan/cyclonedx"
)

// writtenBOM is a BOM with everything this package writes.
func writtenBOM() *cyclonedx.BOM {
	issued := time.Date(2026, 12, 3, 10, 0, 0, 0, time.FixedZone("CET", 3600))
	return &cyclonedx.BOM{
		Timestamp:  issued,
		Tools:      []cyclonedx.Component{{Type: cyclonedx.ComponentTypeApplication, Name: "trivy", Version: "0.76.2"}},
		Subject:    &cyclonedx.Component{Type: cyclonedx.ComponentTypeApplication, BOMRef: "app:1.0.0", Name: "app", Version: "1.0.0"},
		Properties: []cyclonedx.Property{{Name: "example:policy", Value: "abc"}},
		Components: []cyclonedx.Component{{
			Type: cyclonedx.ComponentTypeContainer, BOMRef: "app:1.0.0/image", Name: "image", Version: "1.0.0",
			PURL:   "pkg:oci/image@sha256%3Aabc",
			Hashes: []cyclonedx.Hash{{Algorithm: "SHA-256", Content: "abc"}},
			Components: []cyclonedx.Component{
				{
					Type: cyclonedx.ComponentTypeLibrary, BOMRef: "app:1.0.0/image#pkg:apk/alpine/openssl@3.0.1", Name: "openssl", Version: "3.0.1",
					PURL:     "pkg:apk/alpine/openssl@3.0.1",
					Licenses: []cyclonedx.License{{Name: "Apache-2.0", Properties: []cyclonedx.Property{{Name: "example:severity", Value: "OK"}}}},
				},
				{Type: cyclonedx.ComponentTypeLibrary, BOMRef: "app:1.0.0/image#zlib", Name: "zlib"},
			},
		}},
		Vulnerabilities: []cyclonedx.Vulnerability{
			{
				ID:         "CVE-2024-0001",
				Source:     &cyclonedx.Source{Name: "NVD", URL: "https://nvd.nist.gov/vuln/detail/CVE-2024-0001"},
				References: []cyclonedx.Reference{{ID: "GHSA-aaaa-bbbb-cccc", Source: cyclonedx.Source{Name: "GITHUB"}}, {ID: "XYZ-1"}},
				Ratings: []cyclonedx.Rating{{
					Source: &cyclonedx.Source{Name: "nvd"}, Score: new(9.8), Severity: cyclonedx.SeverityCritical,
					Method: cyclonedx.MethodCVSSv31, Vector: "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H",
				}},
				Description:    "Buffer overflow.",
				Recommendation: "Upgrade to 3.0.8",
				Advisories:     []cyclonedx.Advisory{{URL: "https://example.org/advisory/1"}},
				Analysis: &cyclonedx.Analysis{
					State: cyclonedx.AnalysisNotAffected, Justification: "code_not_reachable", Response: []string{"will_not_fix"},
					Detail: "never called", FirstIssued: issued, LastUpdated: issued.Add(time.Hour),
				},
				Affects:    []cyclonedx.Affect{{Ref: "app:1.0.0/image#pkg:apk/alpine/openssl@3.0.1"}},
				Properties: []cyclonedx.Property{{Name: "example:due-date", Value: "2027-01-01"}},
			},
			{
				// A score of 0 is a score, and is written.
				ID:      "CVE-2024-0002",
				Ratings: []cyclonedx.Rating{{Score: new(0.0), Severity: cyclonedx.SeverityNone}},
				Affects: []cyclonedx.Affect{{Ref: "app:1.0.0/image#zlib"}},
			},
		},
	}
}

const wantBOM = `{
  "$schema": "http://cyclonedx.org/schema/bom-1.6.schema.json",
  "bomFormat": "CycloneDX",
  "specVersion": "1.6",
  "serialNumber": "urn:uuid:11111111-2222-8333-8444-555555555555",
  "version": 1,
  "metadata": {
    "timestamp": "2026-12-03T09:00:00Z",
    "tools": {
      "components": [
        {
          "type": "application",
          "name": "trivy",
          "version": "0.76.2"
        }
      ]
    },
    "component": {
      "type": "application",
      "bom-ref": "app:1.0.0",
      "name": "app",
      "version": "1.0.0"
    },
    "properties": [
      {
        "name": "example:policy",
        "value": "abc"
      }
    ]
  },
  "components": [
    {
      "type": "container",
      "bom-ref": "app:1.0.0/image",
      "name": "image",
      "version": "1.0.0",
      "hashes": [
        {
          "alg": "SHA-256",
          "content": "abc"
        }
      ],
      "purl": "pkg:oci/image@sha256%3Aabc",
      "components": [
        {
          "type": "library",
          "bom-ref": "app:1.0.0/image#pkg:apk/alpine/openssl@3.0.1",
          "name": "openssl",
          "version": "3.0.1",
          "licenses": [
            {
              "license": {
                "name": "Apache-2.0",
                "properties": [
                  {
                    "name": "example:severity",
                    "value": "OK"
                  }
                ]
              }
            }
          ],
          "purl": "pkg:apk/alpine/openssl@3.0.1"
        },
        {
          "type": "library",
          "bom-ref": "app:1.0.0/image#zlib",
          "name": "zlib"
        }
      ]
    }
  ],
  "vulnerabilities": [
    {
      "id": "CVE-2024-0001",
      "source": {
        "name": "NVD",
        "url": "https://nvd.nist.gov/vuln/detail/CVE-2024-0001"
      },
      "references": [
        {
          "id": "GHSA-aaaa-bbbb-cccc",
          "source": {
            "name": "GITHUB"
          }
        },
        {
          "id": "XYZ-1",
          "source": {}
        }
      ],
      "ratings": [
        {
          "source": {
            "name": "nvd"
          },
          "score": 9.8,
          "severity": "critical",
          "method": "CVSSv31",
          "vector": "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H"
        }
      ],
      "description": "Buffer overflow.",
      "recommendation": "Upgrade to 3.0.8",
      "advisories": [
        {
          "url": "https://example.org/advisory/1"
        }
      ],
      "analysis": {
        "state": "not_affected",
        "justification": "code_not_reachable",
        "response": [
          "will_not_fix"
        ],
        "detail": "never called",
        "firstIssued": "2026-12-03T10:00:00+01:00",
        "lastUpdated": "2026-12-03T11:00:00+01:00"
      },
      "affects": [
        {
          "ref": "app:1.0.0/image#pkg:apk/alpine/openssl@3.0.1"
        }
      ],
      "properties": [
        {
          "name": "example:due-date",
          "value": "2027-01-01"
        }
      ]
    },
    {
      "id": "CVE-2024-0002",
      "ratings": [
        {
          "score": 0,
          "severity": "none"
        }
      ],
      "affects": [
        {
          "ref": "app:1.0.0/image#zlib"
        }
      ]
    }
  ]
}
`

func TestBOMWrite(t *testing.T) {
	bom := writtenBOM()
	bom.SerialNumber = "urn:uuid:11111111-2222-8333-8444-555555555555"
	var out bytes.Buffer
	require.NoError(t, bom.Write(&out))
	// Line by line: the order of the members and the indentation are part of what is
	// promised, which comparing the documents as JSON would not see.
	assert.Equal(t, strings.Split(wantBOM, "\n"), strings.Split(out.String(), "\n"))
}

// TestBOMWriteIsReadBack: the reader of this package reads what the writer writes.
func TestBOMWriteIsReadBack(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, writtenBOM().Write(&out))

	findings, skipped, err := cyclonedx.ParseVulnerabilitiesWithAnalysis(bytes.NewReader(out.Bytes()), cyclonedx.AllowMissingVersions())
	require.NoError(t, err)
	assert.Zero(t, skipped)
	require.Len(t, findings, 2)

	first := findings[0]
	assert.Equal(t, "openssl", first.PackageName)
	assert.Equal(t, "3.0.1", first.PackageVersion)
	assert.Equal(t, "pkg:apk/alpine/openssl@3.0.1", first.PURL)
	assert.Equal(t, "CVE-2024-0001", first.CVE)
	assert.Equal(t, []string{"GHSA-aaaa-bbbb-cccc", "XYZ-1"}, first.Aliases)
	assert.InDelta(t, 9.8, *first.CVSSScore, 0)
	assert.Equal(t, "AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H", first.CVSSVector)
	assert.Equal(t, "CRITICAL", first.Severity)
	assert.Equal(t, "nvd", first.RatingSource)
	assert.Equal(t, "Buffer overflow.", first.Summary)
	assert.Equal(t, "Upgrade to 3.0.8", first.Recommendation)
	assert.Equal(t, []string{"https://example.org/advisory/1", "https://nvd.nist.gov/vuln/detail/CVE-2024-0001"}, first.URLs)
	want := writtenBOM().Vulnerabilities[0].Analysis
	require.NotNil(t, first.Analysis)
	assert.Equal(t, want.State, first.Analysis.State)
	assert.Equal(t, want.Justification, first.Analysis.Justification)
	assert.Equal(t, want.Response, first.Analysis.Response)
	assert.Equal(t, want.Detail, first.Analysis.Detail)
	assert.True(t, want.FirstIssued.Equal(first.Analysis.FirstIssued))
	assert.True(t, want.LastUpdated.Equal(first.Analysis.LastUpdated))

	second := findings[1]
	assert.Equal(t, "zlib", second.PackageName)
	assert.Empty(t, second.PackageVersion)
	require.NotNil(t, second.CVSSScore)
	assert.Zero(t, *second.CVSSScore)
	assert.Nil(t, second.Analysis)

	// A package is part of the component it is nested in.
	for _, finding := range findings {
		assert.Equal(t, &cyclonedx.Component{BOMRef: "app:1.0.0/image", Name: "image", Version: "1.0.0", PURL: "pkg:oci/image@sha256%3Aabc"}, finding.Within)
	}
}

func TestBOMSerialNumber(t *testing.T) {
	serialOf := func(change func(*cyclonedx.BOM)) string {
		bom := writtenBOM()
		change(bom)
		var out bytes.Buffer
		require.NoError(t, bom.Write(&out))
		header, ok := cyclonedx.ReadHeader(out.Bytes())
		require.True(t, ok)
		require.Regexp(t, `^urn:uuid:[0-9a-f]{8}-[0-9a-f]{4}-8[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`, header.SerialNumber)
		return header.SerialNumber
	}
	same := serialOf(func(*cyclonedx.BOM) {})
	assert.Equal(t, same, serialOf(func(*cyclonedx.BOM) {}), "the same content has the same serial number")
	assert.NotEqual(t, same, serialOf(func(b *cyclonedx.BOM) { b.Vulnerabilities[0].Analysis.Detail = "changed" }))
	assert.NotEqual(t, same, serialOf(func(b *cyclonedx.BOM) { b.Timestamp = b.Timestamp.Add(time.Second) }))
}

func TestBOMWriteMinimal(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, (&cyclonedx.BOM{SerialNumber: "urn:uuid:11111111-2222-8333-8444-555555555555", Version: 3}).Write(&out))
	assert.JSONEq(t, `{
		"$schema": "http://cyclonedx.org/schema/bom-1.6.schema.json", "bomFormat": "CycloneDX", "specVersion": "1.6",
		"serialNumber": "urn:uuid:11111111-2222-8333-8444-555555555555", "version": 3
	}`, out.String(), "what is empty is left out, not written as null")

	var none *cyclonedx.BOM
	require.Error(t, none.Write(&out))
}

func TestBOMValidate(t *testing.T) {
	tests := []struct {
		name    string
		change  func(*cyclonedx.BOM)
		wantErr string
	}{
		{name: "valid", change: func(*cyclonedx.BOM) {}},
		{
			name:    "a bom-ref used twice",
			change:  func(b *cyclonedx.BOM) { b.Components[0].Components[1].BOMRef = b.Components[0].Components[0].BOMRef },
			wantErr: `components[0].components[1] "zlib": the bom-ref "app:1.0.0/image#pkg:apk/alpine/openssl@3.0.1" is used more than once`,
		},
		{
			name:    "the bom-ref of what the document is about, used again",
			change:  func(b *cyclonedx.BOM) { b.Components[0].BOMRef = b.Subject.BOMRef },
			wantErr: `the bom-ref "app:1.0.0" is used more than once`,
		},
		{
			name:    "a component without a name",
			change:  func(b *cyclonedx.BOM) { b.Components[0].Name = "" },
			wantErr: "components[0] has no name",
		},
		{
			name:    "a component without a type",
			change:  func(b *cyclonedx.BOM) { b.Components[0].Components[0].Type = "" },
			wantErr: `components[0].components[0] "openssl" has no type`,
		},
		{
			name:    "a tool without a name",
			change:  func(b *cyclonedx.BOM) { b.Tools[0].Name = "" },
			wantErr: "metadata.tools.components[0] has no name or no type",
		},
		{
			name:    "a vulnerability without an id",
			change:  func(b *cyclonedx.BOM) { b.Vulnerabilities[1].ID = "" },
			wantErr: "vulnerabilities[1] has no id",
		},
		{
			name:    "a vulnerability that affects nothing of the document",
			change:  func(b *cyclonedx.BOM) { b.Vulnerabilities[0].Affects[0].Ref = "elsewhere" },
			wantErr: `vulnerabilities[0] (CVE-2024-0001) affects "elsewhere", which is no component of the document`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bom := writtenBOM()
			tt.change(bom)
			err := bom.Validate()
			var out bytes.Buffer
			writeErr := bom.Write(&out)
			if tt.wantErr == "" {
				require.NoError(t, err)
				require.NoError(t, writeErr)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
			require.ErrorContains(t, writeErr, "invalid cyclonedx document: ")
			assert.Zero(t, out.Len(), "nothing is written of a document that is not valid")
		})
	}
}

func TestReadHeader(t *testing.T) {
	header, ok := cyclonedx.ReadHeader([]byte(`{
		"bomFormat": "CycloneDX", "specVersion": "1.5", "serialNumber": "urn:uuid:1", "version": 4,
		"metadata": {"timestamp": "2026-12-03T10:00:00Z"}, "components": [{"name": "a"}]
	}`))
	require.True(t, ok)
	assert.Equal(t, cyclonedx.Header{
		SpecVersion: "1.5", SerialNumber: "urn:uuid:1", Version: 4, Timestamp: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC),
	}, header)

	// A document that says it is CycloneDX is one, whatever else is wrong with it.
	header, ok = cyclonedx.ReadHeader([]byte(`{"bomFormat": "CycloneDX", "version": "one", "metadata": [], "serialNumber": 7}`))
	require.True(t, ok)
	assert.Equal(t, cyclonedx.Header{}, header)

	for name, doc := range map[string]string{
		"another format":     `{"bomFormat": "SPDX"}`,
		"no format":          `{"specVersion": "1.6"}`,
		"a format of a kind": `{"bomFormat": 1}`,
		"a list":             `[{"bomFormat": "CycloneDX"}]`,
		"not JSON":           `bomFormat: CycloneDX`,
		"broken JSON":        `{"bomFormat": "CycloneDX"`,
		"nothing":            ``,
	} {
		_, ok := cyclonedx.ReadHeader([]byte(doc))
		assert.False(t, ok, name)
	}
}

// TestWithin: what a finding is part of is the component around its package, else what
// the document is about.
func TestWithin(t *testing.T) {
	const doc = `{
		"bomFormat": "CycloneDX", "specVersion": "1.6",
		"metadata": {"component": {"bom-ref": "root", "name": "product", "version": "2", "purl": "pkg:generic/product@2",
			"components": [{"bom-ref": "in-root", "name": "bundled", "version": "1"}]}},
		"components": [
			{"bom-ref": "top", "name": "top", "version": "1"},
			{"bom-ref": "image", "name": "image", "version": "1", "purl": "pkg:oci/image@sha256%3Aabc", "components": [
				{"bom-ref": "nested", "name": "nested", "version": "1"},
				{"name": "unnamed-layer", "components": [{"bom-ref": "deep", "name": "deep", "version": "1"}]}
			]}
		],
		"vulnerabilities": [{"id": "CVE-1", "ratings": [{"severity": "high"}],
			"affects": [{"ref": "top"}, {"ref": "nested"}, {"ref": "deep"}, {"ref": "in-root"}, {"ref": "root"}, {"ref": "image"}]}]
	}`
	findings, _, err := cyclonedx.ParseVulnerabilitiesWithAnalysis(strings.NewReader(doc))
	require.NoError(t, err)
	root := &cyclonedx.Component{BOMRef: "root", Name: "product", Version: "2", PURL: "pkg:generic/product@2"}
	image := &cyclonedx.Component{BOMRef: "image", Name: "image", Version: "1", PURL: "pkg:oci/image@sha256%3Aabc"}
	within := map[string]*cyclonedx.Component{}
	for _, finding := range findings {
		within[finding.PackageName] = finding.Within
	}
	assert.Equal(t, map[string]*cyclonedx.Component{
		"top":     root,
		"nested":  image,
		"deep":    image, // the nearest component around it that can be named
		"bundled": root,
		"product": nil, // what the document is about is part of nothing
		"image":   root,
	}, within)

	// Without anything the document is about, a component at the top is part of nothing.
	findings, _, err = cyclonedx.ParseVulnerabilitiesWithAnalysis(strings.NewReader(`{
		"components": [{"bom-ref": "top", "name": "top", "version": "1"}],
		"vulnerabilities": [{"id": "CVE-1", "ratings": [{"severity": "high"}], "affects": [{"ref": "top"}]}]
	}`))
	require.NoError(t, err)
	require.Len(t, findings, 1)
	assert.Nil(t, findings[0].Within)
}
