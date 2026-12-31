package v1alpha1

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestComponentSpec_EffectiveVersion(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		spec    ComponentSpec
		want    VersionSelector
		wantErr string
	}{
		{
			name: "version constraint only",
			spec: ComponentSpec{
				Version: &VersionSelector{Constraint: ">=2024.03.15"},
			},
			want: VersionSelector{Constraint: ">=2024.03.15"},
		},
		{
			name: "version constraint and filter",
			spec: ComponentSpec{
				Version: &VersionSelector{Constraint: ">=1.0.0", Filter: `^1\.2\..*`},
			},
			want: VersionSelector{Constraint: ">=1.0.0", Filter: `^1\.2\..*`},
		},
		{
			name: "version alias only",
			spec: ComponentSpec{
				Version: &VersionSelector{Alias: "prod"},
			},
			want: VersionSelector{Alias: "prod"},
		},
		{
			name: "version alias with allowed OCI tag characters",
			spec: ComponentSpec{
				Version: &VersionSelector{Alias: "_release-candidate.1"},
			},
			want: VersionSelector{Alias: "_release-candidate.1"},
		},
		{
			name: "version alias at max OCI tag length",
			spec: ComponentSpec{
				Version: &VersionSelector{Alias: strings.Repeat("a", 128)},
			},
			want: VersionSelector{Alias: strings.Repeat("a", 128)},
		},
		{
			name: "deprecated semver translated",
			spec: ComponentSpec{
				Semver: ">=1.0.0", //nolint:staticcheck // testing deprecated field translation
			},
			want: VersionSelector{Constraint: ">=1.0.0"},
		},
		{
			name: "deprecated semver and semverFilter translated",
			spec: ComponentSpec{
				Semver:       ">=1.0.0", //nolint:staticcheck // testing deprecated field translation
				SemverFilter: `^1\.`,    //nolint:staticcheck // testing deprecated field translation
			},
			want: VersionSelector{Constraint: ">=1.0.0", Filter: `^1\.`},
		},
		{
			name: "both version and semver rejected",
			spec: ComponentSpec{
				Version: &VersionSelector{Constraint: ">=1.0.0"},
				Semver:  ">=1.0.0", //nolint:staticcheck // testing mutual exclusion
			},
			wantErr: "mutually exclusive",
		},
		{
			name: "version alias with deprecated semver rejected",
			spec: ComponentSpec{
				Version: &VersionSelector{Alias: "prod"},
				Semver:  ">=1.0.0", //nolint:staticcheck // testing mutual exclusion
			},
			wantErr: "mutually exclusive",
		},
		{
			name: "version with deprecated semverFilter rejected",
			spec: ComponentSpec{
				Version:      &VersionSelector{Constraint: ">=1.0.0"},
				SemverFilter: `^1\.`, //nolint:staticcheck // testing mutual exclusion
			},
			wantErr: "semverFilter cannot be used with spec.version",
		},
		{
			name: "both constraint and alias rejected",
			spec: ComponentSpec{
				Version: &VersionSelector{Constraint: ">=1.0.0", Alias: "prod"},
			},
			wantErr: "spec.version.constraint and spec.version.alias are mutually exclusive",
		},
		{
			name: "alias with filter rejected",
			spec: ComponentSpec{
				Version: &VersionSelector{Alias: "prod", Filter: `^1\.`},
			},
			wantErr: "spec.version.filter can only be set together with spec.version.constraint",
		},
		{
			name: "invalid OCI tag alias starting with dash rejected",
			spec: ComponentSpec{
				Version: &VersionSelector{Alias: "-prod"},
			},
			wantErr: "not a valid OCI tag",
		},
		{
			name: "invalid OCI tag alias containing plus rejected",
			spec: ComponentSpec{
				Version: &VersionSelector{Alias: "prod+1"},
			},
			wantErr: "not a valid OCI tag",
		},
		{
			name: "invalid OCI tag alias containing slash rejected",
			spec: ComponentSpec{
				Version: &VersionSelector{Alias: "env/prod"},
			},
			wantErr: "not a valid OCI tag",
		},
		{
			name: "invalid OCI tag alias exceeding 128 chars rejected",
			spec: ComponentSpec{
				Version: &VersionSelector{Alias: strings.Repeat("a", 129)},
			},
			wantErr: "not a valid OCI tag",
		},
		{
			name: "empty version selector rejected",
			spec: ComponentSpec{
				Version: &VersionSelector{},
			},
			wantErr: "exactly one of spec.version.constraint or spec.version.alias must be specified",
		},
		{
			name:    "neither version nor semver rejected",
			spec:    ComponentSpec{},
			wantErr: "exactly one of spec.version or spec.semver must be specified",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := require.New(t)
			got, err := tt.spec.EffectiveVersion()
			if tt.wantErr != "" {
				r.ErrorContains(err, tt.wantErr)
				return
			}
			r.NoError(err)
			r.Equal(tt.want, got)
		})
	}
}
