package v1alpha1_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	typesv1 "ocm.software/open-component-model/bindings/go/configuration/types/v1"
	odgspec "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/runtime"
	serverspec "ocm.software/open-component-model/bindings/go/scan/spec/server/v1alpha1"
)

// configType is the type a merged configuration carries.
var configType = runtime.NewVersionedType("odg.config.ocm.software", "v1alpha1")

func lookup(t *testing.T, yaml string) (*odgspec.Config, error) {
	t.Helper()
	var generic genericv1.Config
	require.NoError(t, genericv1.Scheme.Decode(strings.NewReader(yaml), &generic))
	return odgspec.LookupConfig(&generic)
}

// minimal is the smallest configuration a process without the api role can run with.
const minimal = `
type: generic.config.ocm.software/v1
configurations:
  - type: odg.config.ocm.software/v1alpha1
    roles: [scheduler]
    database:
      host: odg-postgres
      name: odg
`

// minimalDefaults is what LookupConfig returns for minimal.
func minimalDefaults() *odgspec.Config {
	return &odgspec.Config{
		Type:  configType,
		Roles: []odgspec.Role{odgspec.RoleScheduler},
		Server: &odgspec.Server{
			BindAddress:   ":8082",
			ShutdownGrace: typesv1.NewDuration(25 * time.Second),
		},
		Database:  &odgspec.Database{Host: "odg-postgres", Port: 5432, Name: "odg", SSLMode: "require", MaxConns: 16},
		Auth:      &odgspec.Auth{Disabled: new(false), SessionMaxAge: typesv1.NewDuration(24 * time.Hour)},
		Retention: &odgspec.Retention{Scans: typesv1.NewDuration(0), Events: typesv1.NewDuration(0), Evidence: typesv1.NewDuration(0)},
	}
}

func TestLookupConfig(t *testing.T) {
	t.Run("a process cannot run without the configuration", func(t *testing.T) {
		_, err := odgspec.LookupConfig(nil)
		require.ErrorIs(t, err, odgspec.ErrNotConfigured)

		_, err = lookup(t, `
type: generic.config.ocm.software/v1
configurations:
  - type: http.config.ocm.software/v1alpha1
`)
		require.ErrorIs(t, err, odgspec.ErrNotConfigured)
	})

	tests := []struct {
		name string
		yaml string
		want func(*odgspec.Config)
	}{
		{name: "what is not configured has its default", yaml: minimal, want: func(*odgspec.Config) {}},
		{
			name: "the unversioned type is accepted, and without roles a process runs all of them",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: odg.config.ocm.software
    server:
      baseURL: http://localhost:8082
    database:
      host: odg-postgres
      name: odg
    auth:
      disabled: true
`,
			want: func(c *odgspec.Config) {
				c.Roles = []odgspec.Role{odgspec.RoleAPI, odgspec.RoleScheduler, odgspec.RoleDispatcher}
				c.Server.BaseURL = "http://localhost:8082"
				c.Auth.Disabled = new(true)
			},
		},
		{
			name: "every setting",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: odg.config.ocm.software/v1alpha1
    roles: [api, dispatcher]
    server:
      bindAddress: 127.0.0.1:9443
      baseURL: https://odg.example.org/
      allowedOrigins: [https://ui.example.org]
      tls: {certFile: tls.crt, keyFile: tls.key}
      shutdownGrace: 1m
    database:
      host: db.example.org
      port: 6432
      name: gear
      sslMode: verify-full
      maxConns: 4
    auth:
      disabled: false
      sessionKeys: [current, previous]
      sessionMaxAge: 8h
      oidc:
        - name: corp
          issuer: https://idp.example.org/realms/corp
          clientID: odg
          audiences: [odg, odg-ci]
          scopes: [openid, groups]
          roleBindings:
            - subjects: [{type: oidc-sub, name: "ci-.*"}]
              roles: [writer, scanner]
              tenants: ["prod/.*", ""]
            - subjects: [{type: oidc-sub, name: ".*"}]
              roles: [reader]
        - name: dev
          issuer: http://localhost:5556/dex
          clientID: odg-dev
    retention:
      scans: 2160h
      events: 8760h
      evidence: 4320h
    tenants:
      - pattern: "prod/team-a"
        repositories: [ghcr.io/acme, "*.pkg.dev/acme-prod", "REGISTRY.example.org:5000"]
      - pattern: "sandbox/.*"
        repositories: []
      - pattern: ""
        repositories: ["*"]
`,
			want: func(c *odgspec.Config) {
				c.Roles = []odgspec.Role{odgspec.RoleAPI, odgspec.RoleDispatcher}
				c.Server = &odgspec.Server{
					BindAddress:    "127.0.0.1:9443",
					BaseURL:        "https://odg.example.org/",
					AllowedOrigins: []string{"https://ui.example.org"},
					TLS:            &serverspec.TLS{CertFile: "tls.crt", KeyFile: "tls.key"},
					ShutdownGrace:  typesv1.NewDuration(time.Minute),
				}
				c.Database = &odgspec.Database{Host: "db.example.org", Port: 6432, Name: "gear", SSLMode: "verify-full", MaxConns: 4}
				c.Auth = &odgspec.Auth{
					Disabled:      new(false),
					SessionKeys:   []string{"current", "previous"},
					SessionMaxAge: typesv1.NewDuration(8 * time.Hour),
					OIDC: []odgspec.OIDCProvider{
						{
							Name: "corp", Issuer: "https://idp.example.org/realms/corp", ClientID: "odg",
							Audiences: []string{"odg", "odg-ci"}, Scopes: []string{"openid", "groups"},
							RoleBindings: []odgspec.RoleBinding{
								{Subjects: []odgspec.Subject{{Type: "oidc-sub", Name: "ci-.*"}}, Roles: []string{"writer", "scanner"}, Tenants: []string{"prod/.*", ""}},
								{Subjects: []odgspec.Subject{{Type: "oidc-sub", Name: ".*"}}, Roles: []string{"reader"}, Tenants: []string{".*"}},
							},
						},
						{
							Name: "dev", Issuer: "http://localhost:5556/dex", ClientID: "odg-dev",
							Audiences: []string{"odg-dev"}, Scopes: []string{"openid", "email", "profile"},
						},
					},
				}
				c.Retention = &odgspec.Retention{
					Scans: typesv1.NewDuration(2160 * time.Hour), Events: typesv1.NewDuration(8760 * time.Hour), Evidence: typesv1.NewDuration(4320 * time.Hour),
				}
				// The patterns stay as they are written; an empty list is kept, it allows nothing.
				c.Tenants = []odgspec.Tenant{
					{Pattern: "prod/team-a", Repositories: []string{"ghcr.io/acme", "*.pkg.dev/acme-prod", "REGISTRY.example.org:5000"}},
					{Pattern: "sandbox/.*", Repositories: []string{}},
					{Pattern: "", Repositories: []string{"*"}},
				}
			},
		},
		{
			name: "later entries win setting by setting, lists, tenants and providers as a whole",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: odg.config.ocm.software/v1alpha1
    roles: [api, scheduler]
    server:
      baseURL: https://odg.example.org
      allowedOrigins: [https://a.example.org, https://b.example.org]
      tls: {certFile: tls.crt}
    database:
      host: first
      name: odg
      maxConns: 8
    auth:
      disabled: true
      sessionKeys: [a, b]
      sessionMaxAge: 12h
      oidc:
        - name: corp
          issuer: https://old.example.org
          clientID: old
          scopes: [openid, old]
        - name: other
          issuer: https://other.example.org
          clientID: other
    retention:
      scans: 24h
      evidence: 72h
    tenants:
      - {pattern: "a/.*", repositories: [ghcr.io/a]}
      - {pattern: "b/.*", repositories: [ghcr.io/b]}
  - type: odg.config.ocm.software/v1alpha1
    roles: [dispatcher]
    server:
      bindAddress: ":9000"
      allowedOrigins: [https://c.example.org]
      tls: {keyFile: tls.key}
    database:
      host: second
      sslMode: disable
    auth:
      disabled: false
      sessionKeys: [c]
      oidc:
        - name: corp
          issuer: https://new.example.org
          clientID: new
    retention:
      events: 48h
    tenants:
      - {pattern: "c/.*", repositories: [ghcr.io/c]}
`,
			want: func(c *odgspec.Config) {
				c.Roles = []odgspec.Role{odgspec.RoleDispatcher}
				c.Server = &odgspec.Server{
					BindAddress:    ":9000",
					BaseURL:        "https://odg.example.org",
					AllowedOrigins: []string{"https://c.example.org"},
					TLS:            &serverspec.TLS{CertFile: "tls.crt", KeyFile: "tls.key"},
					ShutdownGrace:  typesv1.NewDuration(25 * time.Second),
				}
				c.Database = &odgspec.Database{Host: "second", Port: 5432, Name: "odg", SSLMode: "disable", MaxConns: 8}
				c.Auth = &odgspec.Auth{
					Disabled:      new(false),
					SessionKeys:   []string{"c"},
					SessionMaxAge: typesv1.NewDuration(12 * time.Hour),
					OIDC: []odgspec.OIDCProvider{
						{Name: "corp", Issuer: "https://new.example.org", ClientID: "new", Audiences: []string{"new"}, Scopes: []string{"openid", "email", "profile"}},
						{Name: "other", Issuer: "https://other.example.org", ClientID: "other", Audiences: []string{"other"}, Scopes: []string{"openid", "email", "profile"}},
					},
				}
				c.Retention = &odgspec.Retention{
					Scans: typesv1.NewDuration(24 * time.Hour), Events: typesv1.NewDuration(48 * time.Hour), Evidence: typesv1.NewDuration(72 * time.Hour),
				}
				c.Tenants = []odgspec.Tenant{{Pattern: "c/.*", Repositories: []string{"ghcr.io/c"}}}
			},
		},
		{
			name: "a base URL without tls for a service without authentication, which a later entry may say",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: odg.config.ocm.software/v1alpha1
    roles: [scheduler]
    server:
      baseURL: http://odg.example.org
    database:
      host: odg-postgres
      name: odg
  - type: odg.config.ocm.software/v1alpha1
    auth:
      disabled: true
`,
			want: func(c *odgspec.Config) {
				c.Server.BaseURL = "http://odg.example.org"
				c.Auth.Disabled = new(true)
			},
		},
		{
			name: "a base URL without tls on this machine",
			yaml: `
type: generic.config.ocm.software/v1
configurations:
  - type: odg.config.ocm.software/v1alpha1
    roles: [scheduler]
    server:
      baseURL: http://127.0.0.1:8082
    database:
      host: odg-postgres
      name: odg
`,
			want: func(c *odgspec.Config) {
				c.Server.BaseURL = "http://127.0.0.1:8082"
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := lookup(t, tc.yaml)
			require.NoError(t, err)
			want := minimalDefaults()
			tc.want(want)
			require.Equal(t, want, cfg)
		})
	}
}

func TestLookupConfigRejects(t *testing.T) {
	// entry returns a configuration with one entry made of the given settings.
	entry := func(settings string) string {
		return "type: generic.config.ocm.software/v1\nconfigurations:\n  - type: odg.config.ocm.software/v1alpha1\n" + settings
	}
	const database = "    database: {host: db, name: odg}\n"
	const scheduler = "    roles: [scheduler]\n"
	provider := func(settings string) string {
		return entry(scheduler + database + "    auth:\n      oidc:\n        - name: corp\n          issuer: https://idp.example.org\n          clientID: odg\n" + settings)
	}

	tests := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{name: "an unknown role", yaml: entry("    roles: [worker]\n" + database), wantErr: `roles[0]: unknown role "worker"`},
		{name: "a role named twice", yaml: entry("    roles: [api, api]\n" + database), wantErr: `roles[1]: role "api" is named twice`},
		{name: "no database host", yaml: entry(scheduler + "    database: {name: odg}\n"), wantErr: "database.host is required"},
		{name: "no database name", yaml: entry(scheduler + "    database: {host: db}\n"), wantErr: "database.name is required"},
		{name: "no database at all", yaml: entry(scheduler), wantErr: "database.host is required"},
		{name: "a port out of range", yaml: entry(scheduler + "    database: {host: db, name: odg, port: 70000}\n"), wantErr: "invalid value for database.port: 70000"},
		{name: "an unknown tls mode", yaml: entry(scheduler + "    database: {host: db, name: odg, sslMode: prefer}\n"), wantErr: `invalid value for database.sslMode: "prefer"`},
		{name: "a negative pool size", yaml: entry(scheduler + "    database: {host: db, name: odg, maxConns: -1}\n"), wantErr: "invalid value for database.maxConns: -1"},
		{
			name:    "the api role without a base url",
			yaml:    entry("    roles: [api]\n" + database + "    auth: {disabled: true}\n"),
			wantErr: `server.baseURL is required for the role "api"`,
		},
		{
			name:    "the api role with nobody who could log in",
			yaml:    entry("    roles: [api]\n" + database + "    server: {baseURL: https://odg.example.org}\n"),
			wantErr: `auth.oidc: the role "api" needs an OIDC provider`,
		},
		{
			name:    "a base url that is none",
			yaml:    entry(scheduler + database + "    server: {baseURL: odg.example.org}\n"),
			wantErr: `invalid server.baseURL "odg.example.org"`,
		},
		{
			name:    "an allowed origin with a path",
			yaml:    entry(scheduler + database + "    server: {allowedOrigins: [https://ui.example.org/app]}\n"),
			wantErr: `invalid server.allowedOrigins[0] "https://ui.example.org/app": an origin has no path`,
		},
		{
			name:    "half a key pair",
			yaml:    entry(scheduler + database + "    server: {tls: {certFile: tls.crt}}\n"),
			wantErr: "invalid server.tls: certFile and keyFile must be set together",
		},
		{
			name:    "a bind address without port",
			yaml:    entry(scheduler + database + "    server: {bindAddress: localhost}\n"),
			wantErr: `invalid server.bindAddress "localhost"`,
		},
		{
			name:    "a shutdown grace of zero",
			yaml:    entry(scheduler + database + "    server: {shutdownGrace: 0s}\n"),
			wantErr: "invalid value for server.shutdownGrace",
		},
		{
			name:    "a negative retention",
			yaml:    entry(scheduler + database + "    retention: {events: -1h}\n"),
			wantErr: "invalid value for retention.events: -1h0m0s",
		},
		{
			name:    "a negative retention of evidence",
			yaml:    entry(scheduler + database + "    retention: {evidence: -1h}\n"),
			wantErr: "invalid value for retention.evidence: -1h0m0s",
		},
		{
			name:    "an empty session key",
			yaml:    entry(scheduler + database + "    auth: {sessionKeys: [\"\"]}\n"),
			wantErr: "auth.sessionKeys[0]: the name is empty",
		},
		{
			name:    "a session key named twice",
			yaml:    entry(scheduler + database + "    auth: {sessionKeys: [a, a]}\n"),
			wantErr: `auth.sessionKeys[1]: duplicate session key "a"`,
		},
		{
			name:    "a provider name that cannot be part of a URL",
			yaml:    entry(scheduler + database + "    auth:\n      oidc:\n        - name: Corp IdP\n          issuer: https://idp.example.org\n          clientID: odg\n"),
			wantErr: `auth.oidc[0]: invalid provider name "Corp IdP"`,
		},
		{
			name: "two providers of one name in one entry",
			yaml: entry(scheduler + database + "    auth:\n      oidc:\n" +
				"        - {name: corp, issuer: https://a.example.org, clientID: odg}\n" +
				"        - {name: corp, issuer: https://b.example.org, clientID: odg}\n"),
			wantErr: `auth.oidc[1]: duplicate provider name "corp"`,
		},
		{
			name:    "an issuer without tls on another machine",
			yaml:    entry(scheduler + database + "    auth:\n      oidc:\n        - {name: corp, issuer: http://idp.example.org, clientID: odg}\n"),
			wantErr: `invalid issuer "http://idp.example.org": must be an https:// URL unless the host is localhost or 127.0.0.1`,
		},
		{
			name:    "a provider without client id",
			yaml:    entry(scheduler + database + "    auth:\n      oidc:\n        - {name: corp, issuer: https://idp.example.org}\n"),
			wantErr: `provider "corp": clientID is required`,
		},
		{
			name:    "a subject of an unknown type",
			yaml:    provider("          roleBindings:\n            - subjects: [{type: github-user, name: octocat}]\n              roles: [reader]\n"),
			wantErr: `roleBindings[0]: subjects[0]: invalid type "github-user", must be "oidc-sub"`,
		},
		{
			name:    "a subject that is no regular expression",
			yaml:    provider("          roleBindings:\n            - subjects: [{type: oidc-sub, name: \"(\"}]\n              roles: [reader]\n"),
			wantErr: `subjects[0]: invalid name "("`,
		},
		{
			name:    "an unknown role in a binding",
			yaml:    provider("          roleBindings:\n            - subjects: [{type: oidc-sub, name: \".*\"}]\n              roles: [owner]\n"),
			wantErr: `roles[0]: unknown role "owner"`,
		},
		{
			name:    "a binding without subjects and roles",
			yaml:    provider("          roleBindings:\n            - tenants: [\".*\"]\n"),
			wantErr: "subjects: at least one subject is required",
		},
		{
			name:    "a tenant that is no regular expression",
			yaml:    provider("          roleBindings:\n            - subjects: [{type: oidc-sub, name: \".*\"}]\n              roles: [reader]\n              tenants: [\"[\"]\n"),
			wantErr: `tenants[0]: invalid pattern "["`,
		},
		{
			name:    "a subject whose pattern would not match as a whole",
			yaml:    provider("          roleBindings:\n            - subjects: [{type: oidc-sub, name: \"a)|(b\"}]\n              roles: [reader]\n"),
			wantErr: `subjects[0]: invalid name "a)|(b"`,
		},
		{
			name:    "a tenant whose pattern would not match as a whole",
			yaml:    provider("          roleBindings:\n            - subjects: [{type: oidc-sub, name: \".*\"}]\n              roles: [reader]\n              tenants: [\"a)|(b\"]\n"),
			wantErr: `tenants[0]: invalid pattern "a)|(b"`,
		},
		{
			name:    "a session that is too short",
			yaml:    entry(scheduler + database + "    auth: {sessionMaxAge: 4m59s}\n"),
			wantErr: "invalid value for auth.sessionMaxAge: 4m59s, must be between 5m0s and 4380h0m0s",
		},
		{
			name:    "a session that outlives its refresh token",
			yaml:    entry(scheduler + database + "    auth: {sessionMaxAge: 4381h}\n"),
			wantErr: "invalid value for auth.sessionMaxAge: 4381h0m0s, must be between 5m0s and 4380h0m0s",
		},
		{
			name:    "a base URL without tls on another machine while users log in",
			yaml:    entry(scheduler + database + "    server: {baseURL: \"http://odg.example.org\"}\n"),
			wantErr: `invalid server.baseURL "http://odg.example.org": must be an https:// URL unless the host is localhost or 127.0.0.1 or authentication is off`,
		},
		{
			name:    "a base URL without tls on another machine with authentication turned on explicitly",
			yaml:    entry(scheduler + database + "    server: {baseURL: \"http://10.0.0.5:8082\"}\n    auth: {disabled: false}\n"),
			wantErr: `invalid server.baseURL "http://10.0.0.5:8082": must be an https:// URL`,
		},
		{
			name: "a provider that has the base URL of the service as its issuer",
			yaml: entry(scheduler + database + "    server: {baseURL: \"https://odg.example.org/\"}\n    auth:\n      oidc:\n" +
				"        - {name: idp, issuer: \"https://idp.example.org\", clientID: odg}\n" +
				"        - {name: self, issuer: \"https://ODG.example.org:443\", clientID: odg}\n"),
			wantErr: `auth.oidc[1]: provider "self" has the base URL of the service (server.baseURL) as its issuer`,
		},
		{
			name: "two providers with one issuer",
			yaml: entry(scheduler + database + "    auth:\n      oidc:\n" +
				"        - {name: users, issuer: \"https://idp.example.org/realm\", clientID: odg}\n" +
				"        - {name: other, issuer: \"https://other.example.org\", clientID: odg}\n" +
				"        - {name: machines, issuer: \"https://idp.example.org/realm/\", clientID: odg-ci}\n"),
			wantErr: `auth.oidc[2]: providers "users" and "machines" have the same issuer "https://idp.example.org/realm/"`,
		},
		{
			name: "two providers with one issuer, from two entries",
			yaml: entry(scheduler+database+"    auth:\n      oidc:\n        - {name: users, issuer: \"https://idp.example.org\", clientID: odg}\n") +
				"  - type: odg.config.ocm.software/v1alpha1\n    auth:\n      oidc:\n        - {name: machines, issuer: \"https://idp.example.org\", clientID: odg-ci}\n",
			wantErr: `auth.oidc[1]: providers "users" and "machines" have the same issuer`,
		},
		{
			name:    "a tenant pattern that is no regular expression",
			yaml:    entry(scheduler + database + "    tenants:\n      - {pattern: \".*\", repositories: [ghcr.io]}\n      - {pattern: \"a)|(b\", repositories: [ghcr.io]}\n"),
			wantErr: `tenants[1]: invalid pattern "a)|(b"`,
		},
		{
			name:    "tenants without repositories",
			yaml:    entry(scheduler + database + "    tenants:\n      - pattern: \"team-a\"\n"),
			wantErr: "tenants[0]: repositories is required",
		},
		{
			name:    "a repository with a scheme",
			yaml:    entry(scheduler + database + "    tenants:\n      - {pattern: \"team-a\", repositories: [ghcr.io, \"https://ghcr.io/acme\"]}\n"),
			wantErr: `tenants[0]: repositories[1]: invalid location pattern "https://ghcr.io/acme": a location is written without a scheme`,
		},
		{
			name:    "a repository that is a regular expression",
			yaml:    entry(scheduler + database + "    tenants:\n      - {pattern: \"team-a\", repositories: [\"ghcr\\\\.io/(acme|other)/.*\"]}\n"),
			wantErr: `tenants[0]: repositories[0]: invalid location pattern "ghcr\\.io/(acme|other)/.*"`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := lookup(t, tc.yaml)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestValidateReportsEveryError(t *testing.T) {
	err := (&odgspec.Config{
		Roles:    []odgspec.Role{"worker"},
		Database: &odgspec.Database{Port: -1},
	}).Validate()
	require.ErrorContains(t, err, `unknown role "worker"`)
	require.ErrorContains(t, err, "database.host is required")
	require.ErrorContains(t, err, "database.name is required")
	require.ErrorContains(t, err, "invalid value for database.port: -1")
}

func TestMergeDoesNotShareWithItsInput(t *testing.T) {
	first := &odgspec.Config{
		Auth: &odgspec.Auth{
			SessionMaxAge: typesv1.NewDuration(time.Hour),
			OIDC: []odgspec.OIDCProvider{{
				Name: "corp", Issuer: "https://idp.example.org", ClientID: "odg",
				RoleBindings: []odgspec.RoleBinding{{Subjects: []odgspec.Subject{{Type: "oidc-sub", Name: ".*"}}, Roles: []string{"reader"}}},
			}},
		},
		Tenants: []odgspec.Tenant{{Pattern: "team-a", Repositories: []string{"ghcr.io/acme"}}},
	}
	merged := odgspec.Merge(first)
	merged.Auth.OIDC[0].RoleBindings[0].Tenants = []string{"a/.*"}
	require.Empty(t, first.Auth.OIDC[0].RoleBindings[0].Tenants)

	*merged.Auth.SessionMaxAge = typesv1.Duration(time.Minute)
	require.Equal(t, typesv1.NewDuration(time.Hour), first.Auth.SessionMaxAge)

	merged.Tenants[0].Repositories[0] = "*"
	require.Equal(t, []string{"ghcr.io/acme"}, first.Tenants[0].Repositories)
}

func TestAccessors(t *testing.T) {
	t.Run("roles", func(t *testing.T) {
		var none *odgspec.Config
		require.False(t, none.HasRole(odgspec.RoleAPI))
		require.True(t, (&odgspec.Config{}).HasRole(odgspec.RoleDispatcher), "without roles a process runs all of them")
		only := &odgspec.Config{Roles: []odgspec.Role{odgspec.RoleScheduler}}
		require.True(t, only.HasRole(odgspec.RoleScheduler))
		require.False(t, only.HasRole(odgspec.RoleAPI))
	})

	t.Run("authentication", func(t *testing.T) {
		var none *odgspec.Auth
		require.False(t, none.IsDisabled())
		require.False(t, (&odgspec.Auth{}).IsDisabled())
		require.True(t, (&odgspec.Auth{Disabled: new(true)}).IsDisabled())

		auth := &odgspec.Auth{OIDC: []odgspec.OIDCProvider{{Name: "corp", ClientID: "odg"}}}
		found, ok := auth.Provider("corp")
		require.True(t, ok)
		require.Equal(t, "odg", found.ClientID)
		_, ok = auth.Provider("other")
		require.False(t, ok)
		_, ok = none.Provider("corp")
		require.False(t, ok)
	})

	t.Run("base url", func(t *testing.T) {
		var none *odgspec.Server
		require.Empty(t, none.URL())
		require.Equal(t, "https://odg.example.org", (&odgspec.Server{BaseURL: "https://odg.example.org//"}).URL())
	})

	t.Run("patterns match as a whole", func(t *testing.T) {
		pattern, err := odgspec.CompilePattern("prod|test")
		require.NoError(t, err)
		require.True(t, pattern.MatchString("prod"))
		require.True(t, pattern.MatchString("test"))
		require.False(t, pattern.MatchString("prod/eu"))
		require.False(t, pattern.MatchString("my-test"))

		everything, err := odgspec.CompilePattern(".*")
		require.NoError(t, err)
		require.True(t, everything.MatchString(""), "what belongs to no tenant is matched as the empty name")

		// Wrapped for the match as a whole, the parentheses of this one would close and
		// open again: it would match everything that starts with "a".
		_, err = odgspec.CompilePattern("a)|(b")
		require.Error(t, err)
		_, err = odgspec.CompilePattern(`\Qa`)
		require.Error(t, err, "a quote that runs to the end would swallow the end of the match")
	})
}
