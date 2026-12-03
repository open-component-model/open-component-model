package v1alpha1_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	typesv1 "ocm.software/open-component-model/bindings/go/configuration/types/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
	scanspec "ocm.software/open-component-model/bindings/go/scan/spec/config/v1alpha1"
)

// configType is the type a merged configuration carries.
var configType = runtime.NewVersionedType("scan.config.ocm.software", "v1alpha1")

func lookup(t *testing.T, yaml string) (*scanspec.Config, error) {
	t.Helper()
	var generic genericv1.Config
	require.NoError(t, genericv1.Scheme.Decode(strings.NewReader(yaml), &generic))
	return scanspec.LookupConfig(&generic)
}

// defaults is what LookupConfig returns without any configuration.
func defaults() *scanspec.Config {
	return &scanspec.Config{
		Type:               configType,
		ResolveConcurrency: 2,
		ResolveInterval:    typesv1.NewDuration(time.Hour),
		HostRateLimit:      &scanspec.RateLimit{RequestsPerSecond: 5, Burst: 20},
		LeaseDuration:      typesv1.NewDuration(5 * time.Minute),
		MaxAttempts:        5,
	}
}

func TestLookupConfig(t *testing.T) {
	t.Run("nil config gives the defaults", func(t *testing.T) {
		r := require.New(t)
		cfg, err := scanspec.LookupConfig(nil)
		r.NoError(err)
		r.Equal(defaults(), cfg)
	})

	tests := []struct {
		name string
		yaml string
		want func(*scanspec.Config)
	}{
		{
			name: "no entry gives the defaults, without scanners",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: http.config.ocm.software/v1alpha1
`,
			want: func(*scanspec.Config) {},
		},
		{
			name: "an empty entry gives the defaults",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: scan.config.ocm.software/v1alpha1
`,
			want: func(*scanspec.Config) {},
		},
		{
			name: "a scanner gets the scanner defaults",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: scan.config.ocm.software
    scanners:
      - name: trivy
        endpoint: http://trivy-scanner:8080
`,
			want: func(c *scanspec.Config) {
				c.Scanners = []scanspec.Scanner{{
					Name:           "trivy",
					Endpoint:       "http://trivy-scanner:8080",
					Concurrency:    4,
					Timeout:        typesv1.NewDuration(15 * time.Minute),
					ResyncInterval: typesv1.NewDuration(0),
				}}
			},
		},
		{
			name: "everything configured",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: scan.config.ocm.software/v1alpha1
    scanners:
      - name: trivy
        endpoint: https://trivy.example.org
        concurrency: 8
        timeout: 30m
      - name: blackduck
        endpoint: http://blackduck-scanner:8080
        concurrency: 2
        timeout: 1h
        sbomFrom: trivy
        resyncInterval: 24h
        writeback: true
    resolveConcurrency: 6
    resolveInterval: 30m
    hostRateLimit: { requestsPerSecond: 0.5, burst: 3 }
    leaseDuration: 90s
    maxAttempts: 9
`,
			want: func(c *scanspec.Config) {
				c.Scanners = []scanspec.Scanner{
					{Name: "trivy", Endpoint: "https://trivy.example.org", Concurrency: 8, Timeout: typesv1.NewDuration(30 * time.Minute), ResyncInterval: typesv1.NewDuration(0)},
					{Name: "blackduck", Endpoint: "http://blackduck-scanner:8080", Concurrency: 2, Timeout: typesv1.NewDuration(time.Hour), SBOMFrom: "trivy", ResyncInterval: typesv1.NewDuration(24 * time.Hour), Writeback: true},
				}
				c.ResolveConcurrency = 6
				c.ResolveInterval = typesv1.NewDuration(30 * time.Minute)
				c.HostRateLimit = &scanspec.RateLimit{RequestsPerSecond: 0.5, Burst: 3}
				c.LeaseDuration = typesv1.NewDuration(90 * time.Second)
				c.MaxAttempts = 9
			},
		},
		{
			name: "later entries win: scanners by name as a whole, settings one by one",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: scan.config.ocm.software/v1alpha1
    scanners:
      - name: trivy
        endpoint: http://old:8080
        concurrency: 8
        timeout: 30m
      - name: grype
        endpoint: http://grype:8080
    resolveConcurrency: 6
    resolveInterval: 30m
    hostRateLimit: { requestsPerSecond: 9, burst: 9 }
    maxAttempts: 9
  - type: scan.config.ocm.software/v1alpha1
    scanners:
      - name: license
        endpoint: http://license:8080
        sbomFrom: trivy
      - name: trivy
        endpoint: http://new:8080
    resolveInterval: 2h
    hostRateLimit: { burst: 40 }
    leaseDuration: 1m
`,
			want: func(c *scanspec.Config) {
				c.Scanners = []scanspec.Scanner{
					// Replaced as a whole: the concurrency and timeout of the earlier entry are gone.
					{Name: "trivy", Endpoint: "http://new:8080", Concurrency: 4, Timeout: typesv1.NewDuration(15 * time.Minute), ResyncInterval: typesv1.NewDuration(0)},
					{Name: "grype", Endpoint: "http://grype:8080", Concurrency: 4, Timeout: typesv1.NewDuration(15 * time.Minute), ResyncInterval: typesv1.NewDuration(0)},
					{Name: "license", Endpoint: "http://license:8080", Concurrency: 4, Timeout: typesv1.NewDuration(15 * time.Minute), SBOMFrom: "trivy", ResyncInterval: typesv1.NewDuration(0)},
				}
				c.ResolveConcurrency = 6
				c.ResolveInterval = typesv1.NewDuration(2 * time.Hour)
				c.HostRateLimit = &scanspec.RateLimit{RequestsPerSecond: 9, Burst: 40}
				c.LeaseDuration = typesv1.NewDuration(time.Minute)
				c.MaxAttempts = 9
			},
		},
		{
			name: "sbomFrom may name a scanner of another entry",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: scan.config.ocm.software/v1alpha1
    scanners:
      - name: license
        endpoint: http://license:8080
        sbomFrom: trivy
  - type: scan.config.ocm.software/v1alpha1
    scanners:
      - name: trivy
        endpoint: http://trivy:8080
`,
			want: func(c *scanspec.Config) {
				c.Scanners = []scanspec.Scanner{
					{Name: "license", Endpoint: "http://license:8080", Concurrency: 4, Timeout: typesv1.NewDuration(15 * time.Minute), SBOMFrom: "trivy", ResyncInterval: typesv1.NewDuration(0)},
					{Name: "trivy", Endpoint: "http://trivy:8080", Concurrency: 4, Timeout: typesv1.NewDuration(15 * time.Minute), ResyncInterval: typesv1.NewDuration(0)},
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)

			cfg, err := lookup(t, tt.yaml)
			r.NoError(err)
			want := defaults()
			tt.want(want)
			r.Equal(want, cfg)
		})
	}
}

func TestLookupConfig_Invalid(t *testing.T) {
	scanner := func(fields string) string {
		return `
type: generic.config.ocm.software/v1
configurations:
  - type: scan.config.ocm.software/v1alpha1
    scanners:
      - ` + fields + `
`
	}
	config := func(fields string) string {
		return `
type: generic.config.ocm.software/v1
configurations:
  - type: scan.config.ocm.software/v1alpha1
    ` + fields + `
`
	}

	tests := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{name: "scanner without name", yaml: scanner(`{endpoint: "http://a:8080"}`), wantErr: `scanners[0]: invalid scanner name ""`},
		{name: "scanner name with upper case", yaml: scanner(`{name: Trivy, endpoint: "http://a:8080"}`), wantErr: `invalid scanner name "Trivy": must be a DNS-1123 label`},
		{name: "scanner name with a dot", yaml: scanner(`{name: trivy.v2, endpoint: "http://a:8080"}`), wantErr: `invalid scanner name "trivy.v2"`},
		{name: "scanner name ending with a dash", yaml: scanner(`{name: trivy-, endpoint: "http://a:8080"}`), wantErr: `invalid scanner name "trivy-"`},
		{name: "scanner name of 64 characters", yaml: scanner(`{name: ` + strings.Repeat("a", 64) + `, endpoint: "http://a:8080"}`), wantErr: `invalid scanner name`},
		{name: "scanner without endpoint that is asked something", yaml: scanner(`{name: codescan, concurrency: 2}`), wantErr: `scanner "codescan": a scanner without endpoint only pushes reports and is never asked`},
		{name: "scanner without endpoint that writes back", yaml: scanner(`{name: codescan, writeback: true}`), wantErr: `concurrency, timeout, sbomFrom, resyncInterval and writeback cannot be set for it`},
		{name: "sbomFrom names a scanner without endpoint", yaml: config(`scanners: [{name: codescan}, {name: license, endpoint: "http://a:8080", sbomFrom: codescan}]`), wantErr: `names a scanner without endpoint`},
		{name: "endpoint without scheme", yaml: scanner(`{name: trivy, endpoint: "trivy:8080"}`), wantErr: `invalid endpoint "trivy:8080"`},
		{name: "endpoint with another scheme", yaml: scanner(`{name: trivy, endpoint: "grpc://trivy:8080"}`), wantErr: `invalid endpoint "grpc://trivy:8080"`},
		{name: "endpoint without host", yaml: scanner(`{name: trivy, endpoint: "http:///v1"}`), wantErr: `invalid endpoint "http:///v1"`},
		{name: "negative concurrency", yaml: scanner(`{name: trivy, endpoint: "http://a:8080", concurrency: -1}`), wantErr: `invalid value for concurrency: -1, must not be negative (0 means the default of 4)`},
		{name: "timeout of zero", yaml: scanner(`{name: trivy, endpoint: "http://a:8080", timeout: 0s}`), wantErr: `invalid value for timeout: 0s, must be positive`},
		{name: "negative timeout", yaml: scanner(`{name: trivy, endpoint: "http://a:8080", timeout: -1m}`), wantErr: `invalid value for timeout: -1m0s, must be positive`},
		{name: "negative resync interval", yaml: scanner(`{name: trivy, endpoint: "http://a:8080", resyncInterval: -1h}`), wantErr: `invalid value for resyncInterval: -1h0m0s, must be zero or positive`},
		{name: "sbomFrom names the scanner itself", yaml: scanner(`{name: trivy, endpoint: "http://a:8080", sbomFrom: trivy}`), wantErr: `scanner "trivy": sbomFrom must name another scanner`},
		{name: "sbomFrom names no configured scanner", yaml: scanner(`{name: license, endpoint: "http://a:8080", sbomFrom: trivy}`), wantErr: `sbomFrom "trivy" of scanner "license" is not a configured scanner`},
		{
			name:    "sbomFrom names a scanner that has an sbomFrom itself",
			yaml:    config(`scanners: [{name: trivy, endpoint: "http://a:8080"}, {name: license, endpoint: "http://b:8080", sbomFrom: trivy}, {name: blackduck, endpoint: "http://c:8080", sbomFrom: license}]`),
			wantErr: `scanners[2]: sbomFrom "license" of scanner "blackduck" names a scanner that has an sbomFrom itself ("trivy")`,
		},
		{
			name:    "sbomFrom cycle",
			yaml:    config(`scanners: [{name: a, endpoint: "http://a:8080", sbomFrom: b}, {name: b, endpoint: "http://b:8080", sbomFrom: a}]`),
			wantErr: `scanners[0]: sbomFrom "b" of scanner "a" names a scanner that has an sbomFrom itself ("a")`,
		},
		{
			name:    "duplicate scanner name within an entry",
			yaml:    config(`scanners: [{name: trivy, endpoint: "http://a:8080"}, {name: trivy, endpoint: "http://b:8080"}]`),
			wantErr: `scanners[1]: duplicate scanner name "trivy"`,
		},
		{name: "negative resolve concurrency", yaml: config(`resolveConcurrency: -2`), wantErr: `invalid value for resolveConcurrency: -2`},
		{name: "resolve interval of zero", yaml: config(`resolveInterval: 0s`), wantErr: `invalid value for resolveInterval: 0s, must be positive`},
		{name: "negative lease duration", yaml: config(`leaseDuration: -5m`), wantErr: `invalid value for leaseDuration: -5m0s, must be positive`},
		{name: "negative max attempts", yaml: config(`maxAttempts: -1`), wantErr: `invalid value for maxAttempts: -1`},
		{name: "negative rate", yaml: config(`hostRateLimit: {requestsPerSecond: -1}`), wantErr: `invalid value for hostRateLimit.requestsPerSecond: -1`},
		{name: "negative burst", yaml: config(`hostRateLimit: {burst: -1}`), wantErr: `invalid value for hostRateLimit.burst: -1`},
		{name: "a duration that is none", yaml: config(`leaseDuration: soon`), wantErr: `failed to decode scan config`},
		{
			name: "an invalid entry is rejected even when a later one replaces its scanner",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: scan.config.ocm.software/v1alpha1
    scanners:
      - name: trivy
        endpoint: nowhere
  - type: scan.config.ocm.software/v1alpha1
    scanners:
      - name: trivy
        endpoint: http://trivy:8080
`,
			wantErr: `invalid endpoint "nowhere"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := require.New(t)

			cfg, err := lookup(t, tt.yaml)
			r.ErrorContains(err, tt.wantErr)
			r.Nil(cfg)
		})
	}

	t.Run("every problem is reported at once", func(t *testing.T) {
		r := require.New(t)
		_, err := lookup(t, config(`scanners: [{name: a, endpoint: x, concurrency: -1}, {name: B, endpoint: "http://b"}]
    maxAttempts: -1`))
		r.ErrorContains(err, `invalid endpoint "x"`)
		r.ErrorContains(err, "invalid value for concurrency")
		r.ErrorContains(err, `invalid scanner name "B"`)
		r.ErrorContains(err, "invalid value for maxAttempts")
	})
}

func TestConfig_Validate(t *testing.T) {
	r := require.New(t)

	valid := &scanspec.Config{Scanners: []scanspec.Scanner{
		{Name: "trivy", Endpoint: "http://trivy:8080"},
		{Name: "license-1", Endpoint: "https://license.example.org/base", SBOMFrom: "trivy"},
		{Name: strings.Repeat("a", 63), Endpoint: "http://[::1]:8080"},
	}}
	r.NoError(valid.Validate())
	r.NoError((&scanspec.Config{}).Validate())

	dangling := &scanspec.Config{Scanners: []scanspec.Scanner{{Name: "license", Endpoint: "http://license:8080", SBOMFrom: "trivy"}}}
	r.ErrorContains(dangling.Validate(), `sbomFrom "trivy" of scanner "license" is not a configured scanner`)
}

func TestMerge(t *testing.T) {
	r := require.New(t)

	first := &scanspec.Config{
		Scanners:      []scanspec.Scanner{{Name: "trivy", Endpoint: "http://a", Concurrency: 8}},
		MaxAttempts:   3,
		LeaseDuration: typesv1.NewDuration(time.Minute),
		HostRateLimit: &scanspec.RateLimit{RequestsPerSecond: 1, Burst: 2},
	}
	second := &scanspec.Config{
		Scanners:           []scanspec.Scanner{{Name: "grype", Endpoint: "http://g"}, {Name: "trivy", Endpoint: "http://b"}},
		ResolveConcurrency: 7,
		HostRateLimit:      &scanspec.RateLimit{Burst: 9},
	}

	merged := scanspec.Merge(first, nil, second)
	r.Equal(&scanspec.Config{
		Type:               configType,
		Scanners:           []scanspec.Scanner{{Name: "trivy", Endpoint: "http://b"}, {Name: "grype", Endpoint: "http://g"}},
		ResolveConcurrency: 7,
		MaxAttempts:        3,
		LeaseDuration:      typesv1.NewDuration(time.Minute),
		HostRateLimit:      &scanspec.RateLimit{RequestsPerSecond: 1, Burst: 9},
	}, merged, "merge applies no defaults")

	r.Equal([]scanspec.Scanner{{Name: "trivy", Endpoint: "http://a", Concurrency: 8}}, first.Scanners, "inputs are not changed")
	r.Equal(&scanspec.RateLimit{RequestsPerSecond: 1, Burst: 2}, first.HostRateLimit, "inputs are not changed")

	r.Equal(&scanspec.Config{Type: configType}, scanspec.Merge())
}

func TestConfig_Scanner(t *testing.T) {
	r := require.New(t)

	cfg := &scanspec.Config{Scanners: []scanspec.Scanner{{Name: "trivy", Endpoint: "http://a"}, {Name: "grype", Endpoint: "http://b"}}}
	s, ok := cfg.Scanner("grype")
	r.True(ok)
	r.Equal("http://b", s.Endpoint)

	_, ok = cfg.Scanner("license")
	r.False(ok)

	var none *scanspec.Config
	_, ok = none.Scanner("trivy")
	r.False(ok)
}
