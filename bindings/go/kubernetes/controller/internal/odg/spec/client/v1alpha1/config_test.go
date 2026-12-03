package v1alpha1_test

import (
	"encoding/json/v2"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	typesv1 "ocm.software/open-component-model/bindings/go/configuration/types/v1"
	clientspec "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/client/v1alpha1"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// configType is the type a merged configuration carries.
var configType = runtime.NewVersionedType("odg.client.config.ocm.software", "v1alpha1")

func lookup(t *testing.T, yaml string) (*clientspec.Config, error) {
	t.Helper()
	var generic genericv1.Config
	require.NoError(t, genericv1.Scheme.Decode(strings.NewReader(yaml), &generic))
	return clientspec.LookupConfig(&generic)
}

// reports is the openReports section with the given settings.
func reports(enabled bool, maxResults int) *clientspec.OpenReports {
	return &clientspec.OpenReports{Enabled: &enabled, MaxResultsPerReport: maxResults}
}

// defaults is the controller section of a configuration that sets none of it.
func defaults() *clientspec.Controller {
	return &clientspec.Controller{
		Concurrency:  4,
		RateLimit:    &clientspec.RateLimit{QPS: 10, Burst: 100},
		PollInterval: typesv1.NewDuration(30 * time.Second),
		OpenReports:  reports(true, 500),
	}
}

func TestLookupConfig(t *testing.T) {
	t.Run("without an entry there is no client", func(t *testing.T) {
		_, err := clientspec.LookupConfig(nil)
		require.ErrorIs(t, err, clientspec.ErrNotConfigured)

		_, err = lookup(t, `
type: generic.config.ocm.software/v1
configurations:
  - type: http.config.ocm.software/v1alpha1
`)
		require.ErrorIs(t, err, clientspec.ErrNotConfigured)
	})

	tests := []struct {
		name string
		yaml string
		want clientspec.Config
	}{
		{
			name: "the required settings alone, with every default",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: odg.client.config.ocm.software/v1alpha1
    endpoint: http://ocm-k8s-toolkit-odg:80
    clusterID: prod-eu-1
`,
			want: clientspec.Config{Endpoint: "http://ocm-k8s-toolkit-odg:80", ClusterID: "prod-eu-1", Controller: defaults()},
		},
		{
			name: "everything set, with the unversioned type",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: odg.client.config.ocm.software
    endpoint: https://odg.example.org/
    clusterID: a
    controller:
      concurrency: 8
      rateLimit:
        qps: 0.5
        burst: 3
      pollInterval: 5s
      openReports:
        enabled: false
        maxResultsPerReport: 1000
`,
			want: clientspec.Config{
				Endpoint: "https://odg.example.org/", ClusterID: "a",
				Controller: &clientspec.Controller{
					Concurrency:  8,
					RateLimit:    &clientspec.RateLimit{QPS: 0.5, Burst: 3},
					PollInterval: typesv1.NewDuration(5 * time.Second),
					OpenReports:  reports(false, 1000),
				},
			},
		},
		{
			name: "the last configured value wins, setting by setting",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: odg.client.config.ocm.software/v1alpha1
    endpoint: http://first:80
    controller:
      concurrency: 2
      rateLimit:
        qps: 1
        burst: 2
      openReports:
        enabled: false
        maxResultsPerReport: 100
  - type: odg.client.config.ocm.software/v1alpha1
    clusterID: kind
    controller:
      rateLimit:
        burst: 7
      pollInterval: 1m
      openReports:
        enabled: true
  - type: odg.client.config.ocm.software/v1alpha1
    endpoint: http://last:8082
    controller:
      openReports:
        maxResultsPerReport: 250
`,
			want: clientspec.Config{
				Endpoint: "http://last:8082", ClusterID: "kind",
				Controller: &clientspec.Controller{
					Concurrency:  2,
					RateLimit:    &clientspec.RateLimit{QPS: 1, Burst: 7},
					PollInterval: typesv1.NewDuration(time.Minute),
					OpenReports:  reports(true, 250),
				},
			},
		},
		{
			name: "reports that are turned off stay off when a later entry says nothing about them",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: odg.client.config.ocm.software/v1alpha1
    endpoint: http://odg:80
    clusterID: kind
    controller:
      openReports:
        enabled: false
  - type: odg.client.config.ocm.software/v1alpha1
    controller:
      openReports: {}
`,
			want: clientspec.Config{
				Endpoint: "http://odg:80", ClusterID: "kind",
				Controller: &clientspec.Controller{
					Concurrency:  4,
					RateLimit:    &clientspec.RateLimit{QPS: 10, Burst: 100},
					PollInterval: typesv1.NewDuration(30 * time.Second),
					OpenReports:  reports(false, 500),
				},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			cfg, err := lookup(t, tc.yaml)
			r.NoError(err)
			tc.want.Type = configType
			r.Equal(&tc.want, cfg)
			r.NoError(cfg.Validate(), "what LookupConfig returns is valid")
		})
	}
}

func TestLookupConfigRejects(t *testing.T) {
	entry := func(body string) string {
		return "type: generic.config.ocm.software/v1\nconfigurations:\n  - type: odg.client.config.ocm.software/v1alpha1\n" + body
	}
	tests := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{name: "no endpoint", yaml: entry("    clusterID: kind\n"), wantErr: "endpoint is required"},
		{name: "no cluster id", yaml: entry("    endpoint: http://odg:80\n"), wantErr: "clusterID is required"},
		{name: "endpoint without scheme", yaml: entry("    endpoint: odg:80\n    clusterID: kind\n"), wantErr: `invalid endpoint "odg:80": must be an http:// or https:// URL`},
		{name: "endpoint without host", yaml: entry("    endpoint: http:///api\n    clusterID: kind\n"), wantErr: "the URL has no host"},
		{name: "endpoint with a query", yaml: entry("    endpoint: http://odg:80?x=1\n    clusterID: kind\n"), wantErr: "must not have a user, a query or a fragment"},
		{name: "cluster id with a dot", yaml: entry("    endpoint: http://odg:80\n    clusterID: prod.eu\n"), wantErr: `invalid clusterID "prod.eu"`},
		{name: "cluster id in upper case", yaml: entry("    endpoint: http://odg:80\n    clusterID: Prod\n"), wantErr: `invalid clusterID "Prod"`},
		{name: "cluster id too long", yaml: entry("    endpoint: http://odg:80\n    clusterID: " + strings.Repeat("a", 64) + "\n"), wantErr: "invalid clusterID"},
		{name: "negative concurrency", yaml: entry("    endpoint: http://odg:80\n    clusterID: kind\n    controller:\n      concurrency: -1\n"), wantErr: "controller.concurrency"},
		{name: "negative qps", yaml: entry("    endpoint: http://odg:80\n    clusterID: kind\n    controller:\n      rateLimit:\n        qps: -0.1\n"), wantErr: "controller.rateLimit.qps"},
		{name: "negative burst", yaml: entry("    endpoint: http://odg:80\n    clusterID: kind\n    controller:\n      rateLimit:\n        burst: -5\n"), wantErr: "controller.rateLimit.burst"},
		{name: "poll interval of zero", yaml: entry("    endpoint: http://odg:80\n    clusterID: kind\n    controller:\n      pollInterval: 0s\n"), wantErr: "controller.pollInterval"},
		{name: "negative poll interval", yaml: entry("    endpoint: http://odg:80\n    clusterID: kind\n    controller:\n      pollInterval: -1s\n"), wantErr: "controller.pollInterval"},
		{name: "negative results per report", yaml: entry("    endpoint: http://odg:80\n    clusterID: kind\n    controller:\n      openReports:\n        maxResultsPerReport: -1\n"), wantErr: "invalid value for controller.openReports.maxResultsPerReport: -1, must be 1 to 1000 (0 means the default of 500)"},
		{name: "more results per report than an object should hold", yaml: entry("    endpoint: http://odg:80\n    clusterID: kind\n    controller:\n      openReports:\n        maxResultsPerReport: 1001\n"), wantErr: "controller.openReports.maxResultsPerReport: 1001"},
		{
			name:    "an invalid entry is rejected although a later one would replace its value",
			yaml:    entry("    endpoint: ftp://odg\n") + "  - type: odg.client.config.ocm.software/v1alpha1\n    endpoint: http://odg:80\n    clusterID: kind\n",
			wantErr: `invalid endpoint "ftp://odg"`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := lookup(t, tc.yaml)
			require.ErrorContains(t, err, tc.wantErr)
			require.NotErrorIs(t, err, clientspec.ErrNotConfigured)
		})
	}
}

func TestValidateReportsEverything(t *testing.T) {
	err := (&clientspec.Config{Controller: &clientspec.Controller{Concurrency: -1, OpenReports: &clientspec.OpenReports{MaxResultsPerReport: -2}}}).Validate()
	require.ErrorContains(t, err, "endpoint is required")
	require.ErrorContains(t, err, "clusterID is required")
	require.ErrorContains(t, err, "controller.concurrency")
	require.ErrorContains(t, err, "controller.openReports.maxResultsPerReport")
}

func TestMerge(t *testing.T) {
	r := require.New(t)

	r.Equal(&clientspec.Config{Type: configType}, clientspec.Merge(), "nothing merged is the empty configuration")
	r.Equal(&clientspec.Config{Type: configType}, clientspec.Merge(nil, nil))

	first := &clientspec.Config{
		Endpoint: "http://odg:80", ClusterID: "kind",
		Controller: &clientspec.Controller{PollInterval: typesv1.NewDuration(time.Second), OpenReports: reports(false, 0)},
	}
	merged := clientspec.Merge(first, &clientspec.Config{
		Controller: &clientspec.Controller{Concurrency: 3, OpenReports: &clientspec.OpenReports{MaxResultsPerReport: 50}},
	})
	r.Equal(&clientspec.Config{
		Type: configType, Endpoint: "http://odg:80", ClusterID: "kind",
		Controller: &clientspec.Controller{Concurrency: 3, PollInterval: typesv1.NewDuration(time.Second), OpenReports: reports(false, 50)},
	}, merged)

	// The result shares nothing with what was merged.
	*merged.Controller.PollInterval = typesv1.Duration(time.Hour)
	r.Equal(typesv1.Duration(time.Second), *first.Controller.PollInterval)
	*merged.Controller.OpenReports.Enabled = true
	r.False(*first.Controller.OpenReports.Enabled)
}

func TestURL(t *testing.T) {
	require.Equal(t, "https://odg.example.org/base", (&clientspec.Config{Endpoint: "https://odg.example.org/base//"}).URL())
	require.Equal(t, "http://odg:80", (&clientspec.Config{Endpoint: "http://odg:80"}).URL())
}

func keys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for key := range m {
		out = append(out, key)
	}
	return out
}

func TestSchema(t *testing.T) {
	var schema map[string]any
	require.NoError(t, json.Unmarshal(clientspec.Config{}.JSONSchema(), &schema))
	properties, ok := schema["properties"].(map[string]any)
	require.True(t, ok)
	require.ElementsMatch(t, []string{"type", "endpoint", "clusterID", "controller"}, keys(properties))
}
