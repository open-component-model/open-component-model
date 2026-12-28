package v1alpha1

import (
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
			name: "version with deprecated semverFilter rejected",
			spec: ComponentSpec{
				Version:      &VersionSelector{Constraint: ">=1.0.0"},
				SemverFilter: `^1\.`, //nolint:staticcheck // testing mutual exclusion
			},
			wantErr: "semverFilter cannot be used with spec.version",
		},
		{
			name: "empty version selector rejected",
			spec: ComponentSpec{
				Version: &VersionSelector{},
			},
			wantErr: "spec.version.constraint must be specified",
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
			got, err := tt.spec.EffectiveVersion()
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}
