package cyclonedx_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan/cyclonedx"
)

// statements returns the licence statements of the package name.
func statements(all []cyclonedx.PackageLicense, name string) []cyclonedx.PackageLicense {
	var matching []cyclonedx.PackageLicense
	for _, statement := range all {
		if statement.Name == name {
			matching = append(matching, statement)
		}
	}
	return matching
}

// TestParseLicenses_RealOutput reads the licences out of output of Trivy 0.76.2 and
// Grype v0.122.1. The two write the same licences differently: Trivy one entry per
// licence id, Grype one expression.
func TestParseLicenses_RealOutput(t *testing.T) {
	tests := []struct {
		name       string
		fixture    string
		statements int
		want       map[string][]string
	}{
		{
			name:       "trivy, alpine 3.15.0: licence ids, several per package",
			fixture:    "trivy-alpine-3.15.0-amd64.cdx.json",
			statements: 20,
			want: map[string][]string{
				"alpine-baselayout":      {"GPL-2.0-only"},
				"ca-certificates-bundle": {"MPL-2.0", "MIT"},
				"libretls":               {"ISC", "BSD-3-Clause", "MIT"},
				"musl-utils":             {"MIT", "BSD-3-Clause", "GPL-2.0-or-later"},
			},
		},
		{
			name:       "grype, alpine 3.15.0: expressions, and a name that is no SPDX id",
			fixture:    "grype-alpine-3.15.0-amd64.cdx.json",
			statements: 16,
			want: map[string][]string{
				"alpine-baselayout":      {"GPL-2.0-only"},
				"ca-certificates-bundle": {"MPL-2.0 AND MIT"},
				"libretls":               {"ISC AND (BSD-3-Clause OR MIT)"},
				"musl-utils":             {"GPL-2.0-or-later", "MIT", "BSD"},
			},
		},
		{
			name:       "trivy, debian package with names beside ids",
			fixture:    "trivy-zot-2.1.23-arm64.cdx.json",
			statements: 32,
			want:       nil,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			got, err := cyclonedx.ParseLicenses(bytes.NewReader(fixture(t, tc.fixture)))
			r.NoError(err)
			r.Len(got, tc.statements)
			for _, statement := range got {
				r.NotEmpty(statement.Name)
				r.NotEmpty(statement.Version)
				r.NotEmpty(statement.Expression)
			}
			for name, want := range tc.want {
				var expressions []string
				for _, statement := range statements(got, name) {
					expressions = append(expressions, statement.Expression)
				}
				r.Equal(want, expressions, name)
			}
		})
	}

	t.Run("names are kept as they are written", func(t *testing.T) {
		got, err := cyclonedx.ParseLicenses(bytes.NewReader(fixture(t, "trivy-zot-2.1.23-arm64.cdx.json")))
		require.NoError(t, err)
		require.Contains(t, got, cyclonedx.PackageLicense{Name: "libc6", Version: "2.41-12+deb13u4", Expression: "GPL-2.0-or-later WITH link-exception"})
		require.Contains(t, got, cyclonedx.PackageLicense{Name: "libc6", Version: "2.41-12+deb13u4", Expression: "public-domain"})
	})
}

func TestParseLicenses_Structure(t *testing.T) {
	tests := []struct {
		name string
		doc  string
		want []cyclonedx.PackageLicense
	}{
		{
			name: "a licence id, a licence name and an expression",
			doc: `{"bomFormat": "CycloneDX", "components": [{"name": "app", "version": "1.0", "licenses": [
				{"license": {"id": "MIT"}},
				{"license": {"name": "Proprietary, see LICENSE"}},
				{"expression": "(Apache-2.0 OR GPL-2.0-only)"}
			]}]}`,
			want: []cyclonedx.PackageLicense{
				{Name: "app", Version: "1.0", Expression: "MIT"},
				{Name: "app", Version: "1.0", Expression: "Proprietary, see LICENSE"},
				{Name: "app", Version: "1.0", Expression: "(Apache-2.0 OR GPL-2.0-only)"},
			},
		},
		{
			name: "the id wins over the name, the name over the expression",
			doc: `{"bomFormat": "CycloneDX", "components": [{"name": "app", "version": "1.0", "licenses": [
				{"license": {"id": "MIT", "name": "MIT License"}, "expression": "MIT OR X11"},
				{"license": {"name": "MIT License"}, "expression": "MIT OR X11"}
			]}]}`,
			want: []cyclonedx.PackageLicense{
				{Name: "app", Version: "1.0", Expression: "MIT"},
				{Name: "app", Version: "1.0", Expression: "MIT License"},
			},
		},
		{
			name: "nested components and the component the document is about",
			doc: `{"components": [{"name": "outer", "version": "1", "licenses": [{"license": {"id": "MIT"}}], "components": [
					{"name": "inner", "version": "2", "licenses": [{"license": {"id": "ISC"}}], "components": [
						{"name": "innermost", "licenses": [{"license": {"id": "0BSD"}}]}]}]}],
				"metadata": {"component": {"name": "product", "version": "3", "licenses": [{"expression": "MIT AND ISC"}],
					"components": [{"name": "part", "version": "4", "licenses": [{"license": {"id": "Zlib"}}]}]}},
				"bomFormat": "CycloneDX"}`,
			want: []cyclonedx.PackageLicense{
				{Name: "outer", Version: "1", Expression: "MIT"},
				{Name: "inner", Version: "2", Expression: "ISC"},
				{Name: "innermost", Expression: "0BSD"},
				{Name: "product", Version: "3", Expression: "MIT AND ISC"},
				{Name: "part", Version: "4", Expression: "Zlib"},
			},
		},
		{
			name: "what says nothing is left out",
			doc: `{"bomFormat": "CycloneDX", "components": [
				{"name": "without licenses", "version": "1"},
				{"name": "with none", "version": "1", "licenses": []},
				{"name": "with null", "version": "1", "licenses": null},
				{"name": "with an empty entry", "version": "1", "licenses": [{}, {"license": {}}, {"license": {"url": "https://example.org/LICENSE"}}]},
				{"version": "1", "licenses": [{"license": {"id": "MIT"}}]},
				{"name": "", "version": "1", "licenses": [{"license": {"id": "MIT"}}], "components": [
					{"name": "inside a nameless one", "version": "1", "licenses": [{"license": {"id": "MIT"}}]}]}
			]}`,
			want: []cyclonedx.PackageLicense{{Name: "inside a nameless one", Version: "1", Expression: "MIT"}},
		},
		{
			name: "a document without components",
			doc:  `{"bomFormat": "CycloneDX", "specVersion": "1.7", "metadata": {"timestamp": "2026-01-01T00:00:00Z"}}`,
			want: nil,
		},
		{
			name: "components that are null",
			doc:  `{"bomFormat": "CycloneDX", "components": null, "metadata": null}`,
			want: nil,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := cyclonedx.ParseLicenses(strings.NewReader(tc.doc))
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestParseLicenses_Errors(t *testing.T) {
	tests := []struct {
		name         string
		doc          string
		wantErr      string
		notCycloneDX bool
	}{
		{name: "an SPDX document", doc: `{"spdxVersion": "SPDX-2.3", "packages": [{"name": "a", "licenseDeclared": "MIT"}]}`, wantErr: `not a cyclonedx document: bomFormat is ""`, notCycloneDX: true},
		{name: "an empty object", doc: `{}`, wantErr: "not a cyclonedx document", notCycloneDX: true},
		{name: "another bomFormat", doc: `{"bomFormat": "SPDX", "components": []}`, wantErr: `bomFormat is "SPDX"`, notCycloneDX: true},
		{name: "a bomFormat that is no string", doc: `{"bomFormat": 1}`, wantErr: "failed to read cyclonedx bomFormat"},
		{name: "not an object", doc: `[]`, wantErr: "not a JSON object"},
		{name: "not JSON", doc: `<bom/>`, wantErr: "failed to read cyclonedx document"},
		{name: "empty", doc: ``, wantErr: "failed to read cyclonedx document"},
		{name: "cut off", doc: `{"bomFormat": "CycloneDX", "components": [{"name": "a"`, wantErr: "failed to read cyclonedx components"},
		{name: "components that are no array", doc: `{"bomFormat": "CycloneDX", "components": {}}`, wantErr: "failed to read cyclonedx components: expected an array"},
		{name: "licenses that are no array", doc: `{"bomFormat": "CycloneDX", "components": [{"name": "a", "licenses": "MIT"}]}`, wantErr: "failed to read cyclonedx components"},
		{name: "data after the document", doc: `{"bomFormat": "CycloneDX"} {}`, wantErr: "unexpected data after the document"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := cyclonedx.ParseLicenses(strings.NewReader(tc.doc))
			require.ErrorContains(t, err, tc.wantErr)
			require.Nil(t, got)
			if tc.notCycloneDX {
				require.ErrorIs(t, err, cyclonedx.ErrNotCycloneDX)
			} else {
				require.NotErrorIs(t, err, cyclonedx.ErrNotCycloneDX, "a broken document is not taken for another format")
			}
		})
	}
}
