package spdx_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan/cyclonedx"
	"ocm.software/open-component-model/bindings/go/scan/spdx"
)

// TestParseLicenses_RealOutput reads an SBOM attestation of buildkit (syft v1.51.0),
// reduced to some of its packages: every package has NOASSERTION as concluded licence
// and states its licence as declared, or not at all.
func TestParseLicenses_RealOutput(t *testing.T) {
	file, err := os.Open(filepath.Join("testdata", "buildkit-built-amd64.spdx.json"))
	require.NoError(t, err)
	defer func() { require.NoError(t, file.Close()) }()

	got, err := spdx.ParseLicenses(file)
	require.NoError(t, err)
	require.Equal(t, []cyclonedx.PackageLicense{
		{Name: "alpine-baselayout", Version: "3.2.0-r18", Expression: "GPL-2.0-only"},
		{Name: "ca-certificates-bundle", Version: "20191127-r7", Expression: "(MPL-2.0 AND MIT)"},
		// A licence that is no SPDX licence is defined by the document and referred to.
		{Name: "django", Version: "2.0", Expression: "LicenseRef-BSD"},
		{Name: "libretls", Version: "3.3.4-r2", Expression: "ISC AND (BSD-3-Clause OR MIT)"},
		{Name: "musl-utils", Version: "1.2.2-r7", Expression: "LicenseRef-BSD AND GPL-2.0-or-later AND MIT"},
		{Name: "zlib", Version: "1.2.11-r3", Expression: "Zlib"},
		// The package for the document itself and one without a declared licence say
		// nothing.
		{Name: "xz-libs", Version: "5.8.1-r0", Expression: "0BSD OR GPL-2.0-or-later OR LGPL-2.1-or-later"},
	}, got)
}

func TestParseLicenses(t *testing.T) {
	tests := []struct {
		name string
		doc  string
		want []cyclonedx.PackageLicense
	}{
		{
			name: "the declared licence where nothing is concluded",
			doc:  `{"spdxVersion": "SPDX-2.3", "packages": [{"name": "a", "versionInfo": "1.0", "licenseConcluded": "NOASSERTION", "licenseDeclared": "BSD-3-Clause"}]}`,
			want: []cyclonedx.PackageLicense{{Name: "a", Version: "1.0", Expression: "BSD-3-Clause"}},
		},
		{
			name: "the concluded licence wins over the declared one",
			doc:  `{"spdxVersion": "SPDX-2.3", "packages": [{"name": "a", "versionInfo": "1.0", "licenseConcluded": "MIT", "licenseDeclared": "MIT OR GPL-2.0-only"}]}`,
			want: []cyclonedx.PackageLicense{{Name: "a", Version: "1.0", Expression: "MIT"}},
		},
		{
			name: "a concluded licence that says nothing leaves the declared one",
			doc: `{"packages": [
				{"name": "none", "licenseConcluded": "NONE", "licenseDeclared": "ISC"},
				{"name": "empty", "licenseConcluded": "", "licenseDeclared": "ISC"},
				{"name": "null", "licenseConcluded": null, "licenseDeclared": "ISC"},
				{"name": "absent", "licenseDeclared": "ISC"}
			], "spdxVersion": "SPDX-2.2"}`,
			want: []cyclonedx.PackageLicense{
				{Name: "none", Expression: "ISC"},
				{Name: "empty", Expression: "ISC"},
				{Name: "null", Expression: "ISC"},
				{Name: "absent", Expression: "ISC"},
			},
		},
		{
			name: "packages that state no licence are left out",
			doc: `{"spdxVersion": "SPDX-2.3", "packages": [
				{"name": "a", "licenseConcluded": "NOASSERTION", "licenseDeclared": "NOASSERTION"},
				{"name": "b", "licenseConcluded": "NOASSERTION", "licenseDeclared": "NONE"},
				{"name": "c", "licenseConcluded": "NONE"},
				{"name": "d", "licenseDeclared": null},
				{"name": "e"},
				{"versionInfo": "1.0", "licenseDeclared": "MIT"}
			]}`,
			want: nil,
		},
		{
			name: "a document without packages",
			doc:  `{"spdxVersion": "SPDX-2.3", "name": "sbom", "files": []}`,
			want: nil,
		},
		{
			name: "packages that are null",
			doc:  `{"spdxVersion": "SPDX-2.3", "packages": null}`,
			want: nil,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := spdx.ParseLicenses(strings.NewReader(tc.doc))
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestParseLicenses_Errors(t *testing.T) {
	tests := []struct {
		name    string
		doc     string
		wantErr string
		notSPDX bool
	}{
		{name: "a CycloneDX document", doc: `{"bomFormat": "CycloneDX", "components": []}`, wantErr: "not an spdx document: it has no spdxVersion", notSPDX: true},
		{name: "an in-toto statement around an SPDX document", doc: `{"_type": "https://in-toto.io/Statement/v0.1", "predicate": {"spdxVersion": "SPDX-2.3"}}`, wantErr: "not an spdx document", notSPDX: true},
		{name: "an empty object", doc: `{}`, wantErr: "not an spdx document", notSPDX: true},
		{name: "an spdxVersion that is no string", doc: `{"spdxVersion": 2.3}`, wantErr: "failed to read spdx spdxVersion"},
		{name: "not an object", doc: `"SPDX-2.3"`, wantErr: "not a JSON object"},
		{name: "not JSON", doc: `SPDXVersion: SPDX-2.3`, wantErr: "failed to read spdx document"},
		{name: "empty", doc: ``, wantErr: "failed to read spdx document"},
		{name: "cut off", doc: `{"spdxVersion": "SPDX-2.3", "packages": [{"name": "a"`, wantErr: "failed to read spdx packages"},
		{name: "packages that are no array", doc: `{"spdxVersion": "SPDX-2.3", "packages": {}}`, wantErr: "failed to read spdx packages: expected an array"},
		{name: "a licence that is no string", doc: `{"spdxVersion": "SPDX-2.3", "packages": [{"name": "a", "licenseDeclared": ["MIT"]}]}`, wantErr: "failed to read spdx packages"},
		{name: "data after the document", doc: `{"spdxVersion": "SPDX-2.3"} {}`, wantErr: "unexpected data after the document"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := spdx.ParseLicenses(strings.NewReader(tc.doc))
			require.ErrorContains(t, err, tc.wantErr)
			require.Nil(t, got)
			if tc.notSPDX {
				require.ErrorIs(t, err, spdx.ErrNotSPDX)
			} else {
				require.NotErrorIs(t, err, spdx.ErrNotSPDX, "a broken document is not taken for another format")
			}
		})
	}
}
