package credentials_test

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/credentials"
	credentialruntime "ocm.software/open-component-model/bindings/go/credentials/spec/config/runtime"
	v1 "ocm.software/open-component-model/bindings/go/credentials/spec/config/v1"
	"ocm.software/open-component-model/bindings/go/dag"
	"ocm.software/open-component-model/bindings/go/runtime"
)

type CredentialPlugin struct {
	ConsumerIdentityTypeAttributes map[runtime.Type]map[string]func(v any) (string, string)
	CredentialFunc                 func(ctx context.Context, identity runtime.Identity, credentials runtime.Typed) (runtime.Typed, error)
}

func (p CredentialPlugin) GetConsumerIdentity(_ context.Context, typed runtime.Typed) (runtime.Identity, error) {
	attrs, ok := p.ConsumerIdentityTypeAttributes[typed.GetType()]
	if !ok {
		return nil, fmt.Errorf("unsupported credential type %v", typed.GetType())
	}

	data, err := json.Marshal(typed, runtime.JSONOptions)
	if err != nil {
		return nil, err
	}

	mm := make(map[string]interface{})
	if err := json.Unmarshal(data, &mm); err != nil {
		return nil, err
	}

	identity := make(runtime.Identity)
	identity[runtime.IdentityAttributeType] = typed.GetType().String()
	for k, attr := range attrs {
		if val, ok := mm[k]; ok {
			newKey, newVal := attr(val)
			identity[newKey] = newVal
		}
	}

	return identity, nil
}

func (p CredentialPlugin) Resolve(ctx context.Context, identity runtime.Identity, credentials runtime.Typed) (runtime.Typed, error) {
	if p.CredentialFunc == nil {
		return nil, fmt.Errorf("no credential function for %v", identity)
	}
	return p.CredentialFunc(ctx, identity, credentials)
}

type RepositoryPlugin struct {
	RepositoryIdentityFunc func(config runtime.Typed) (runtime.Identity, error)
	ResolveFunc            func(ctx context.Context, cfg runtime.Typed, identity runtime.Identity, credentials runtime.Typed) (runtime.Typed, error)
}

func (s RepositoryPlugin) GetCredentialRepositoryScheme() *runtime.Scheme {
	return runtime.NewScheme()
}

func (s RepositoryPlugin) ConsumerIdentityForConfig(_ context.Context, config runtime.Typed) (runtime.Identity, error) {
	return s.RepositoryIdentityFunc(config)
}

func (s RepositoryPlugin) Resolve(ctx context.Context, cfg runtime.Typed, identity runtime.Identity, credentials runtime.Typed) (runtime.Typed, error) {
	return s.ResolveFunc(ctx, cfg, identity, credentials)
}

const testYAML = `
type: credentials.config.ocm.software
repositories:
- repository:
    type: DockerConfig/v1
    dockerConfigFile: "~/.docker/config.json"
    propagateConsumerIdentity: true
- repository:
    type: HashiCorpVault
    serverURL: "https://repository.vault.com/"
consumers:
  - identity:
      type: AWSSecretsManager
      secretId: "vault-access-creds"
    credentials:
      - type: Credentials/v1
        properties:
          roleid: "my-role-id"

  - identity:
      type: HashiCorpVault
      hostname: "myvault.example.com"
    credentials:
      - type: AWSSecretsManager
        secretId: "vault-access-creds"
  - identity:
      type: HashiCorpVault
      hostname: "other.vault.com"
    credentials:
      - type: HashiCorpVault
        serverURL: "https://myvault.example.com/"
        mountPath: "my-engine/my-engine-root"
        path: "my/path/to/my/secret"
        credentialsName: "my-secret-name"

  - identity:
      type: OCIRegistry
      hostname: "docker.io"
    credentials:
      - type: HashiCorpVault
        serverURL: "https://other.vault.com/"
        mountPath: "kv/oci"
        path: "oci/secret/docker"
        credentialsName: "docker-credentials"

  - identity:
      type: HashiCorpVault
      hostname: "repository.vault.com"
    credentials:
      - type: Credentials/v1
        properties:
          role_id: "repository.vault.com-role"
          secret_id: "repository.vault.com-secret"

  - identity:
      type: OCIRegistry
      hostname: "quay.io"
      path: "some-owner/*"
    credentials:
      - type: Credentials/v1
        properties:
          username: some-owner
          password: abc
`

const invalidRecursionYAML = testYAML + `
  - identity:
      type: AWSSecretsManager
      secretId: "recursive-creds"
    credentials:
      - type: AWSSecretsManager
        secretId: "recursive-creds"
`

func GetGraph(tb testing.TB, yaml string) (credentials.Resolver, error) {
	tb.Helper()
	r := require.New(tb)
	scheme := runtime.NewScheme()
	v1.MustRegister(scheme)

	split := strings.Split(yaml, "---")
	var configs []*credentialruntime.Config
	for _, yaml := range split {
		var configv1 v1.Config
		r.NoError(scheme.Decode(strings.NewReader(yaml), &configv1))
		configs = append(configs, credentialruntime.ConvertFromV1(&configv1))
	}

	config := credentialruntime.Merge(configs...)

	getPluginRepositoryFn := func(ctx context.Context, repoType runtime.Typed) (credentials.RepositoryPlugin, error) {
		switch repoType.GetType().String() {
		case "OCIRegistry":
			return RepositoryPlugin{
				RepositoryIdentityFunc: func(config runtime.Typed) (runtime.Identity, error) {
					var mm map[string]interface{}
					if err := json.Unmarshal(config.(*runtime.Raw).Data, &mm); err != nil {
						return nil, err
					}

					file, ok := mm["dockerConfigFile"]
					if !ok {
						return nil, fmt.Errorf("missing dockerConfigFile in config")
					}

					return runtime.Identity{
						runtime.IdentityAttributeType: runtime.NewVersionedType("DockerConfig", "v1").String(),
						"dockerConfigFile":            file.(string),
					}, nil
				},
				ResolveFunc: func(ctx context.Context, config runtime.Typed, identity runtime.Identity, credentials runtime.Typed) (runtime.Typed, error) {
					switch identity["hostname"] {
					case "quay.io":
						return &v1.DirectCredentials{
							Type: runtime.NewVersionedType(v1.CredentialsType, v1.Version),
							Properties: map[string]string{
								"username": "test1",
								"password": "bar",
							},
						}, nil
					case "notfound.io":
						return nil, nil
					default:
						return nil, fmt.Errorf("failed access")
					}
				},
			}, nil
		case "ErrorRegistry":
			return RepositoryPlugin{
				RepositoryIdentityFunc: func(config runtime.Typed) (runtime.Identity, error) {
					return runtime.Identity{
						runtime.IdentityAttributeType: "ErrorRegistry",
					}, nil
				},
				ResolveFunc: func(ctx context.Context, config runtime.Typed, identity runtime.Identity, credentials runtime.Typed) (runtime.Typed, error) {
					return nil, fmt.Errorf("some internal plugin error")
				},
			}, nil
		case credentials.AnyConsumerIdentityType.String():
			return RepositoryPlugin{
				RepositoryIdentityFunc: func(config runtime.Typed) (runtime.Identity, error) {
					var mm map[string]interface{}
					if err := json.Unmarshal(config.(*runtime.Raw).Data, &mm); err != nil {
						return nil, err
					}
					serverURL := mm["serverURL"]
					if serverURL == nil {
						return nil, fmt.Errorf("missing serverURL in config")
					}
					purl, err := url.Parse(serverURL.(string))
					if err != nil {
						return nil, err
					}
					return runtime.Identity{
						runtime.IdentityAttributeType:     "HashiCorpVault",
						runtime.IdentityAttributeHostname: purl.Hostname(),
					}, nil
				},
				ResolveFunc: func(_ context.Context, config runtime.Typed, identity runtime.Identity, credentials runtime.Typed) (runtime.Typed, error) {
					var mm map[string]interface{}
					_ = json.Unmarshal(config.(*runtime.Raw).Data, &mm)

					dc, _ := credentials.(*v1.DirectCredentials)
					if dc == nil || dc.Properties["role_id"] != "repository.vault.com-role" || dc.Properties["secret_id"] != "repository.vault.com-secret" {
						return nil, fmt.Errorf("failed access")
					}
					if identity["hostname"] != "some-hostname.com" {
						return nil, fmt.Errorf("failed access")
					}

					return &v1.DirectCredentials{
						Type: runtime.NewVersionedType(v1.CredentialsType, v1.Version),
						Properties: map[string]string{
							"something-from-vault-repo": "some-value-from-vault",
						},
					}, nil
				},
			}, nil
		default:
			return nil, fmt.Errorf("unsupported repository type %q", repoType)
		}
	}

	getCredentialPluginsFn := func(ctx context.Context, repoType runtime.Typed) (credentials.CredentialPlugin, error) {
		switch repoType.GetType() {
		case runtime.NewUnversionedType("RecursionTest"):
			return CredentialPlugin{
				ConsumerIdentityTypeAttributes: map[runtime.Type]map[string]func(v any) (string, string){
					runtime.NewUnversionedType("RecursionTest"): {
						"path": func(v any) (string, string) {
							return "path", v.(string)
						},
					},
				},
			}, nil
		case runtime.NewUnversionedType("AWSSecretsManager"):
			return CredentialPlugin{
				ConsumerIdentityTypeAttributes: map[runtime.Type]map[string]func(v any) (string, string){
					runtime.NewUnversionedType("AWSSecretsManager"): {
						"secretId": func(v any) (string, string) {
							return "secretId", v.(string)
						},
					},
				},
				CredentialFunc: func(ctx context.Context, identity runtime.Identity, credentials runtime.Typed) (runtime.Typed, error) {
					if identity[runtime.IdentityAttributeHostname] != "myvault.example.com" {
						return nil, fmt.Errorf("no secret for consumer: %v", identity)
					}
					dc, _ := credentials.(*v1.DirectCredentials)
					if dc == nil || dc.Properties["roleid"] != "my-role-id" {
						return nil, fmt.Errorf("failed access")
					}
					return &v1.DirectCredentials{
						Type: runtime.NewVersionedType(v1.CredentialsType, v1.Version),
						Properties: map[string]string{
							"role_id":   "myvault.example.com-role",
							"secret_id": "myvault.example.com-secret",
						},
					}, nil
				},
			}, nil
		case runtime.NewUnversionedType("HashiCorpVault"):
			// Extract vault host from the typed credential.
			// During resolution this is a runtime.Identity with "hostname" field.
			// During ingestion this is a *runtime.Raw with "serverURL" field.
			var vaultHost string
			if id, ok := repoType.(runtime.Identity); ok {
				vaultHost = id[runtime.IdentityAttributeHostname]
			} else if data, err := json.Marshal(repoType, runtime.JSONOptions); err == nil {
				var mm map[string]any
				_ = json.Unmarshal(data, &mm)
				if surl, ok := mm["serverURL"].(string); ok {
					parsedURL, _ := url.Parse(surl)
					vaultHost = parsedURL.Hostname()
				}
			}

			return CredentialPlugin{
				ConsumerIdentityTypeAttributes: map[runtime.Type]map[string]func(v any) (string, string){
					runtime.NewUnversionedType("HashiCorpVault"): {
						"serverURL": func(v any) (string, string) {
							parsedURL, _ := url.Parse(v.(string))
							return runtime.IdentityAttributeHostname, parsedURL.Hostname()
						},
					},
				},
				CredentialFunc: func(ctx context.Context, identity runtime.Identity, credentials runtime.Typed) (runtime.Typed, error) {
					credsType := runtime.NewVersionedType(v1.CredentialsType, v1.Version)
					dc, _ := credentials.(*v1.DirectCredentials)
					switch vaultHost {
					case "myvault.example.com":
						if dc == nil || dc.Properties["role_id"] != "myvault.example.com-role" || dc.Properties["secret_id"] != "myvault.example.com-secret" {
							return nil, fmt.Errorf("failed access")
						}
						if identity[runtime.IdentityAttributeHostname] != "other.vault.com" {
							return nil, fmt.Errorf("no secret for consumer: %v", identity)
						}
						return &v1.DirectCredentials{
							Type: credsType,
							Properties: map[string]string{
								"role_id":   "other.vault.com-role",
								"secret_id": "other.vault.com-secret",
							},
						}, nil
					case "other.vault.com":
						if dc == nil || dc.Properties["role_id"] != "other.vault.com-role" || dc.Properties["secret_id"] != "other.vault.com-secret" {
							return nil, fmt.Errorf("failed access")
						}
						if identity[runtime.IdentityAttributeHostname] != "docker.io" {
							return nil, fmt.Errorf("no secret for consumer: %v", identity)
						}
						return &v1.DirectCredentials{
							Type: credsType,
							Properties: map[string]string{
								"username": "foo",
								"password": "bar",
							},
						}, nil
					}

					return &v1.DirectCredentials{
						Type: credsType,
						Properties: map[string]string{
							"vaultSecret": "vault-secret-for-https://" + identity["hostname"] + "/",
						},
					}, nil
				},
			}, nil
		}

		return nil, fmt.Errorf("unsupported repository type %q", repoType)
	}

	graph, err := credentials.ToGraph(tb.Context(), config, credentials.Options{
		RepositoryPluginProvider:       credentials.GetRepositoryPluginFn(getPluginRepositoryFn),
		CredentialPluginProvider:       credentials.GetCredentialPluginFn(getCredentialPluginsFn),
		CredentialRepositoryTypeScheme: runtime.NewScheme(runtime.WithAllowUnknown()),
	})
	if err != nil {
		return nil, err
	}
	return graph, nil
}

// TestResolveCredentials ensures credentials are correctly resolved
func TestResolveCredentials(t *testing.T) {
	for _, tc := range []struct {
		name        string
		yaml        string
		identity    runtime.Identity
		expected    map[string]string
		expectedErr require.ErrorAssertionFunc
	}{
		{
			"direct graph resolution",
			testYAML,
			runtime.Identity{
				"type":     "OCIRegistry",
				"hostname": "docker.io",
			},
			map[string]string{
				"username": "foo",
				"password": "bar",
			},
			require.NoError,
		},
		{
			// A scheme-less "host:443" OCI reference yields a lookup identity with
			// an explicit port 443 and no scheme. It must still resolve against a
			// hostname-only consumer entry, just like a scheme-qualified request.
			"oci lookup with explicit standard port 443 resolves hostname-only entry",
			testYAML,
			runtime.Identity{
				"type":     "OCIRegistry",
				"hostname": "docker.io",
				"port":     "443",
			},
			map[string]string{
				"username": "foo",
				"password": "bar",
			},
			require.NoError,
		},
		{
			"docker config based resolution",
			testYAML,
			runtime.Identity{
				"type":     "OCIRegistry",
				"hostname": "quay.io",
			},
			map[string]string{
				"username": "test1",
				"password": "bar",
			},
			require.NoError,
		},
		{
			"indirect resolution through repository",
			testYAML,
			runtime.Identity{
				"type":     "SomeCatchAllType",
				"hostname": "some-hostname.com",
			},
			map[string]string{
				"something-from-vault-repo": "some-value-from-vault",
			},
			require.NoError,
		},
		{
			"indirect resolution through repository",
			testYAML,
			runtime.Identity{
				"type":     "OCIRegistry",
				"hostname": "quay.io",
				"path":     "some-owner/some-repo",
			},
			map[string]string{
				"username": "some-owner",
				"password": "abc",
			},
			require.NoError,
		},
		{
			"credential resolution not found handling",
			testYAML,
			runtime.Identity{
				"type":     "OCIRegistry",
				"hostname": "notfound.io",
				"path":     "another-owner/another-repo",
			},
			map[string]string{
				"username": "some-owner",
				"password": "abc",
			},
			func(t require.TestingT, err error, i ...interface{}) {
				require.Error(t, err)
				require.ErrorIs(t, err, credentials.ErrNotFound)
			},
		},
		{
			"plugin resolution error handling",
			testYAML,
			runtime.Identity{
				"type":     "ErrorRegistry",
				"hostname": "quay.io",
				"path":     "some-owner/some-repo",
			},
			map[string]string{
				"username": "some-owner",
				"password": "abc",
			},
			func(t require.TestingT, err error, i ...interface{}) {
				require.Error(t, err)
				require.ErrorIs(t, err, credentials.ErrUnknown)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			graph, err := GetGraph(t, tc.yaml)
			r.NoError(err)
			typed, err := graph.Resolve(t.Context(), tc.identity)
			tc.expectedErr(t, err)
			if err != nil {
				return
			}
			dc, ok := typed.(*v1.DirectCredentials)
			r.True(ok, "expected *v1.DirectCredentials, got %T", typed)
			r.Equal(tc.expected, dc.Properties)
		})
	}
}

// TestResolveOverlappingEntriesPrefersFirstConfigEntry verifies that when a
// path-bearing lookup matches both a hostname-only entry and a path-scoped entry,
// resolution returns the credentials of the first entry in the config, in both
// declaration orders and on every run. Previously the first match in Go map order won,
// so the result changed between runs.
func TestResolveOverlappingEntriesPrefersFirstConfigEntry(t *testing.T) {
	const catchAll = `
  - identities:
      - type: OCIRegistry
        hostname: ghcr.io
    credentials:
      - type: Credentials/v1
        properties:
          username: catchall-user
`
	const orgScoped = `
  - identities:
      - type: OCIRegistry
        hostname: ghcr.io
        path: my-org/*
    credentials:
      - type: Credentials/v1
        properties:
          username: org-user
`
	const header = `
type: credentials.config.ocm.software
consumers:`
	lookup := runtime.Identity{
		"type":     "OCIRegistry",
		"hostname": "ghcr.io",
		"path":     "my-org/repo",
	}

	for _, tc := range []struct {
		name string
		yaml string
		want string
	}{
		{"path-scoped entry first", header + orgScoped + catchAll, "org-user"},
		{"hostname-only entry first", header + catchAll + orgScoped, "catchall-user"},
		// The repeated hostname-only identity is ignored, so the path-scoped entry is first.
		{"repeated identity keeps its first position", header + orgScoped + catchAll + catchAll, "org-user"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A fresh graph per run gives a fresh map iteration order.
			for range 50 {
				graph, err := GetGraph(t, tc.yaml)
				require.NoError(t, err)
				typed, err := graph.Resolve(t.Context(), lookup)
				require.NoError(t, err)
				dc, ok := typed.(*v1.DirectCredentials)
				require.True(t, ok, "expected *v1.DirectCredentials, got %T", typed)
				require.Equal(t, tc.want, dc.Properties["username"])
			}
		})
	}
}

// TestResolveOverlappingHostAndPortEntriesLoad pins that a config with a
// hostname-only consumer entry plus the same host scoped to port 443 still
// builds a graph (no DAG cycle) and resolves credentials. The one-directional
// well-known-port scheme inference in IdentityMatchesURL must not make the two
// entries match each other both ways. Where a lookup matches both entries, the first
// entry in the config wins.
func TestResolveOverlappingHostAndPortEntriesLoad(t *testing.T) {
	const overlapYAML = `
type: credentials.config.ocm.software
consumers:
  - identity:
      type: OCIRegistry
      hostname: ghcr.io
    credentials:
      - type: Credentials/v1
        properties:
          username: broad
          password: abc
  - identity:
      type: OCIRegistry
      hostname: ghcr.io
      port: "443"
    credentials:
      - type: Credentials/v1
        properties:
          username: specific
          password: xyz
`
	// Same two entries, declared in the opposite order, to pin that the single
	// cyclic-only edge forms regardless of insertion order (no cycle either way).
	const overlapYAMLReversed = `
type: credentials.config.ocm.software
consumers:
  - identity:
      type: OCIRegistry
      hostname: ghcr.io
      port: "443"
    credentials:
      - type: Credentials/v1
        properties:
          username: specific
          password: xyz
  - identity:
      type: OCIRegistry
      hostname: ghcr.io
    credentials:
      - type: Credentials/v1
        properties:
          username: broad
          password: abc
`
	// Port 80 variant, to pin that the http default behaves like the https one.
	const overlapYAMLPort80 = `
type: credentials.config.ocm.software
consumers:
  - identity:
      type: OCIRegistry
      hostname: registry.local
    credentials:
      - type: Credentials/v1
        properties:
          username: broad
          password: abc
  - identity:
      type: OCIRegistry
      hostname: registry.local
      port: "80"
    credentials:
      - type: Credentials/v1
        properties:
          username: specific
          password: xyz
`
	props := func(t *testing.T, typed runtime.Typed, err error) map[string]string {
		t.Helper()
		require.NoError(t, err)
		dc, ok := typed.(*v1.DirectCredentials)
		require.True(t, ok, "expected *v1.DirectCredentials, got %T", typed)
		return dc.Properties
	}

	hostLookup := runtime.Identity{"type": "OCIRegistry", "hostname": "ghcr.io", "port": "443"}
	broad := map[string]string{"username": "broad", "password": "abc"}
	specific := map[string]string{"username": "specific", "password": "xyz"}

	t.Run("loads and resolves, both insertion orders", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			yaml        string
			wantHost443 map[string]string
		}{
			// A scheme-less host:443 lookup matches both entries (the hostname-only
			// entry via well-known-port inference), so the first entry wins.
			{"host first", overlapYAML, broad},
			{"port first", overlapYAMLReversed, specific},
		} {
			t.Run(tc.name, func(t *testing.T) {
				r := require.New(t)
				graph, err := GetGraph(t, tc.yaml)
				r.NoError(err, "overlapping hostname-only and port-scoped entries must not form a cycle")

				typed, err := graph.Resolve(t.Context(), hostLookup)
				r.Equal(tc.wantHost443, props(t, typed, err))

				// A port-less lookup matches only the hostname-only entry: an entry
				// with port 443 and no scheme does not match a request without a port.
				typed, err = graph.Resolve(t.Context(), runtime.Identity{
					"type": "OCIRegistry", "hostname": "ghcr.io",
				})
				r.Equal(broad, props(t, typed, err))
			})
		}
	})

	t.Run("port 80 overlap loads and resolves", func(t *testing.T) {
		r := require.New(t)
		graph, err := GetGraph(t, overlapYAMLPort80)
		r.NoError(err)
		// Both entries match registry.local:80; the hostname-only entry is first.
		typed, err := graph.Resolve(t.Context(), runtime.Identity{
			"type": "OCIRegistry", "hostname": "registry.local", "port": "80",
		})
		r.Equal(broad, props(t, typed, err))
	})

	t.Run("path-bearing lookup resolves the first overlapping entry", func(t *testing.T) {
		r := require.New(t)
		pathLookup := runtime.Identity{
			"type": "OCIRegistry", "hostname": "ghcr.io", "port": "443", "path": "some-org",
		}
		for _, tc := range []struct {
			yaml string
			want map[string]string
		}{
			{overlapYAML, broad},
			{overlapYAMLReversed, specific},
		} {
			graph, err := GetGraph(t, tc.yaml)
			r.NoError(err)
			typed, err := graph.Resolve(t.Context(), pathLookup)
			r.Equal(tc.want, props(t, typed, err))
		}
	})
}

func TestResolveTypedCredentials(t *testing.T) {
	for _, tc := range []struct {
		name        string
		yaml        string
		identity    runtime.Identity
		expectedErr require.ErrorAssertionFunc
		validate    func(t *testing.T, typed runtime.Typed)
	}{
		{
			name: "returns DirectCredentials with properties",
			yaml: testYAML,
			identity: runtime.Identity{
				"type":     "OCIRegistry",
				"hostname": "docker.io",
			},
			expectedErr: require.NoError,
			validate: func(t *testing.T, typed runtime.Typed) {
				t.Helper()
				direct, ok := typed.(*v1.DirectCredentials)
				require.True(t, ok, "expected *v1.DirectCredentials, got %T", typed)
				require.Equal(t, "foo", direct.Properties["username"])
				require.Equal(t, "bar", direct.Properties["password"])
			},
		},
		{
			name: "not found returns error",
			yaml: testYAML,
			identity: runtime.Identity{
				"type":     "OCIRegistry",
				"hostname": "notfound.io",
				"path":     "another-owner/another-repo",
			},
			expectedErr: func(t require.TestingT, err error, i ...interface{}) {
				require.Error(t, err)
				require.ErrorIs(t, err, credentials.ErrNotFound)
			},
			validate: func(t *testing.T, typed runtime.Typed) {
				t.Helper()
			},
		},
		{
			name: "missing identity type returns error",
			yaml: testYAML,
			identity: runtime.Identity{
				"hostname": "docker.io",
			},
			expectedErr: func(t require.TestingT, err error, i ...interface{}) {
				require.Error(t, err)
				require.ErrorIs(t, err, credentials.ErrUnknown)
			},
			validate: func(t *testing.T, typed runtime.Typed) {
				t.Helper()
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			graph, err := GetGraph(t, tc.yaml)
			require.NoError(t, err)
			typed, err := graph.Resolve(t.Context(), tc.identity)
			tc.expectedErr(t, err)
			if err != nil {
				return
			}
			tc.validate(t, typed)
		})
	}
}

func TestGraphRendering(t *testing.T) {
	for _, tc := range []struct {
		name        string
		yaml        string
		expectedErr string
	}{
		{
			"direct graph resolution",
			testYAML,
			"",
		},
		{
			"recursive resolution through repository",
			invalidRecursionYAML,
			dag.ErrSelfReference.Error(),
		},
		{
			"recursive resolution through indirect graph dependency",
			`
type: credentials.config.ocm.software
consumers:
  - identity:
      type: RecursionTest
      path: "recursive/path/a"
    credentials:
      - type: RecursionTest
        path: "recursive/path/b"
  - identity:
      type: RecursionTest
      path: "recursive/path/b"
    credentials:
      - type: RecursionTest
        path: "recursive/path/a"
`,
			"adding an edge from path=recursive/path/b,type=RecursionTest to path=recursive/path/a,type=RecursionTest would create a cycle",
		},
		{
			"recursive resolution through indirect graph dependency (resolved via path matching)",
			`
type: credentials.config.ocm.software
consumers:
  - identity:
      type: RecursionTest
      path: "recursive/path/a"
    credentials:
      - type: RecursionTest
        path: "recursive/path/b"
  - identity:
      type: RecursionTest
      path: "recursive/path/b"
    credentials:
      - type: RecursionTest
        path: "recursive/path/*"
`,
			"adding an edge from path=recursive/path/b,type=RecursionTest to path=recursive/path/*,type=RecursionTest would create a cycle",
		},
		{
			"recursive resolution through multiple edges leads to successful merged resolution",
			`
type: credentials.config.ocm.software
consumers:
  - identity:
      type: RecursionTest
      path: "recursive/path/abc"
    credentials:
      - type: RecursionTest
        path: "recursive/path/a"
      - type: RecursionTest
        path: "recursive/path/b"
  - identity:
      type: RecursionTest
      path: "recursive/path/a"
    credentials:
      - type: Credentials/v1
        properties:
          username: "abc"
  - identity:
      type: RecursionTest
      path: "recursive/path/b"
    credentials:
      - type: Credentials/v1
        properties:
          password: "def"
`,
			"",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			_, err := GetGraph(t, tc.yaml)
			if tc.expectedErr != "" {
				r.Errorf(err, "Expected error")
				r.ErrorContains(err, tc.expectedErr)
			} else {
				r.NoError(err, "Failed to get graph")
			}
		})
	}
}

func TestResolutionErrors(t *testing.T) {
	id := runtime.Identity{
		"type": "not exists",
	}

	r := require.New(t)
	g, err := credentials.ToGraph(t.Context(), &credentialruntime.Config{}, credentials.Options{})
	require.NoError(t, err)
	creds, err := g.Resolve(t.Context(), id)
	r.Empty(creds)
	r.Error(err)
	r.ErrorIs(err, credentials.ErrNoDirectCredentials)
	r.ErrorContains(err, fmt.Sprintf("failed to resolve credentials for identity %q: credentials not found", id.String()))
	r.ErrorContains(err, "failed to match any node: no direct credentials found in graph")

	g, err = credentials.ToGraph(t.Context(), &credentialruntime.Config{}, credentials.Options{
		RepositoryPluginProvider: credentials.GetRepositoryPluginFn(func(ctx context.Context, repoType runtime.Typed) (credentials.RepositoryPlugin, error) {
			return RepositoryPlugin{
				RepositoryIdentityFunc: func(config runtime.Typed) (runtime.Identity, error) {
					return runtime.Identity{}, nil
				},
			}, nil
		}),
	})
	r.NoError(err)
	creds, err = g.Resolve(t.Context(), id)
	r.Empty(creds)
	r.Error(err)
	r.ErrorIs(err, credentials.ErrNoIndirectCredentials)
	r.ErrorContains(err, fmt.Sprintf("failed to resolve credentials for identity %q: credentials not found", id.String()))
	r.ErrorContains(err, "no indirect credentials found in graph")
}

// TestResolvePluginConsumerOverlappingDirectConsumer checks that a plugin-backed consumer
// still resolves when its path pattern also matches another consumer's path, which links
// the two nodes with a cyclic-only edge.
func TestResolvePluginConsumerOverlappingDirectConsumer(t *testing.T) {
	credsType := runtime.NewVersionedType(v1.CredentialsType, v1.Version)
	refType := runtime.NewVersionedType("VaultRef", "v1")

	for _, path := range []string{"org/*", "org/**"} {
		t.Run(path, func(t *testing.T) {
			r := require.New(t)

			plugin := CredentialPlugin{
				ConsumerIdentityTypeAttributes: map[runtime.Type]map[string]func(v any) (string, string){
					refType: {"vault": func(v any) (string, string) { return runtime.IdentityAttributeHostname, v.(string) }},
				},
				CredentialFunc: func(context.Context, runtime.Identity, runtime.Typed) (runtime.Typed, error) {
					return &v1.DirectCredentials{Type: credsType, Properties: map[string]string{"username": "from-plugin"}}, nil
				},
			}

			graph, err := credentials.ToGraph(t.Context(), &credentialruntime.Config{Consumers: []credentialruntime.Consumer{
				{
					Identities:  []runtime.Identity{{runtime.IdentityAttributeType: "Vault", runtime.IdentityAttributeHostname: "vault.example.com"}},
					Credentials: []runtime.Typed{&v1.DirectCredentials{Type: credsType, Properties: map[string]string{"token": "vault-token"}}},
				},
				{
					Identities:  []runtime.Identity{{runtime.IdentityAttributeType: "OCIRegistry", runtime.IdentityAttributeHostname: "ghcr.io", runtime.IdentityAttributePath: path}},
					Credentials: []runtime.Typed{&runtime.Raw{Type: refType, Data: []byte(`{"type":"VaultRef/v1","vault":"vault.example.com"}`)}},
				},
				{
					Identities:  []runtime.Identity{{runtime.IdentityAttributeType: "OCIRegistry", runtime.IdentityAttributeHostname: "ghcr.io", runtime.IdentityAttributePath: "org/team/repo"}},
					Credentials: []runtime.Typed{&v1.DirectCredentials{Type: credsType, Properties: map[string]string{"username": "direct"}}},
				},
				{
					Identities:  []runtime.Identity{{runtime.IdentityAttributeType: "OCIRegistry", runtime.IdentityAttributeHostname: "ghcr.io", runtime.IdentityAttributePath: "org/repo"}},
					Credentials: []runtime.Typed{&v1.DirectCredentials{Type: credsType, Properties: map[string]string{"username": "direct"}}},
				},
			}}, credentials.Options{
				CredentialPluginProvider: credentials.GetCredentialPluginFn(func(_ context.Context, typed runtime.Typed) (credentials.CredentialPlugin, error) {
					switch typed.GetType().Name {
					case "VaultRef", "Vault":
						return plugin, nil
					default:
						return nil, fmt.Errorf("no credential plugin for %s", typed.GetType())
					}
				}),
			})
			r.NoError(err)

			resolved, err := graph.Resolve(t.Context(), runtime.Identity{
				runtime.IdentityAttributeType:     "OCIRegistry",
				runtime.IdentityAttributeHostname: "ghcr.io",
				runtime.IdentityAttributePath:     "org/other",
			})
			r.NoError(err)
			r.Equal("from-plugin", resolved.(*v1.DirectCredentials).Properties["username"])
		})
	}
}

// TestResolveOverlappingPluginAndDirectConsumersUseConfigOrder checks that the config
// position, not the ingest phase, orders overlapping matches. Direct-credential
// consumers enter the graph before plugin-based consumers, so insertion order alone
// would always favour the direct consumer.
func TestResolveOverlappingPluginAndDirectConsumersUseConfigOrder(t *testing.T) {
	credsType := runtime.NewVersionedType(v1.CredentialsType, v1.Version)
	refType := runtime.NewVersionedType("VaultRef", "v1")

	plugin := CredentialPlugin{
		ConsumerIdentityTypeAttributes: map[runtime.Type]map[string]func(v any) (string, string){
			refType: {"vault": func(v any) (string, string) { return runtime.IdentityAttributeHostname, v.(string) }},
		},
		CredentialFunc: func(context.Context, runtime.Identity, runtime.Typed) (runtime.Typed, error) {
			return &v1.DirectCredentials{Type: credsType, Properties: map[string]string{"username": "from-plugin"}}, nil
		},
	}
	vault := credentialruntime.Consumer{
		Identities:  []runtime.Identity{{runtime.IdentityAttributeType: "Vault", runtime.IdentityAttributeHostname: "vault.example.com"}},
		Credentials: []runtime.Typed{&v1.DirectCredentials{Type: credsType, Properties: map[string]string{"token": "vault-token"}}},
	}
	pluginBased := credentialruntime.Consumer{
		Identities:  []runtime.Identity{{runtime.IdentityAttributeType: "OCIRegistry", runtime.IdentityAttributeHostname: "ghcr.io", runtime.IdentityAttributePath: "org/*"}},
		Credentials: []runtime.Typed{&runtime.Raw{Type: refType, Data: []byte(`{"type":"VaultRef/v1","vault":"vault.example.com"}`)}},
	}
	direct := credentialruntime.Consumer{
		Identities:  []runtime.Identity{{runtime.IdentityAttributeType: "OCIRegistry", runtime.IdentityAttributeHostname: "ghcr.io", runtime.IdentityAttributePath: "org/r*"}},
		Credentials: []runtime.Typed{&v1.DirectCredentials{Type: credsType, Properties: map[string]string{"username": "direct"}}},
	}

	for _, tc := range []struct {
		name      string
		consumers []credentialruntime.Consumer
		want      string
	}{
		{"plugin-based consumer first", []credentialruntime.Consumer{vault, pluginBased, direct}, "from-plugin"},
		{"direct consumer first", []credentialruntime.Consumer{vault, direct, pluginBased}, "direct"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			for range 50 {
				graph, err := credentials.ToGraph(t.Context(), &credentialruntime.Config{Consumers: tc.consumers}, credentials.Options{
					CredentialPluginProvider: credentials.GetCredentialPluginFn(func(_ context.Context, typed runtime.Typed) (credentials.CredentialPlugin, error) {
						switch typed.GetType().Name {
						case "VaultRef", "Vault":
							return plugin, nil
						default:
							return nil, fmt.Errorf("no credential plugin for %s", typed.GetType())
						}
					}),
				})
				r.NoError(err)

				resolved, err := graph.Resolve(t.Context(), runtime.Identity{
					runtime.IdentityAttributeType:     "OCIRegistry",
					runtime.IdentityAttributeHostname: "ghcr.io",
					runtime.IdentityAttributePath:     "org/repo",
				})
				r.NoError(err)
				r.Equal(tc.want, resolved.(*v1.DirectCredentials).Properties["username"])
			}
		})
	}
}

// TestResolveLaterConfigOverridesEarlierConfig checks that merging prepends the
// consumers of a config that loads later, so they win over the consumers of an earlier
// config, both for the same identity and for overlapping identities.
func TestResolveLaterConfigOverridesEarlierConfig(t *testing.T) {
	const catchAll = `
type: credentials.config.ocm.software
consumers:
  - identities:
      - type: OCIRegistry
        hostname: ghcr.io
    credentials:
      - type: Credentials/v1
        properties:
          username: %s
`
	const orgScoped = `
type: credentials.config.ocm.software
consumers:
  - identities:
      - type: OCIRegistry
        hostname: ghcr.io
        path: my-org/*
    credentials:
      - type: Credentials/v1
        properties:
          username: org-user
`
	lookup := runtime.Identity{"type": "OCIRegistry", "hostname": "ghcr.io", "path": "my-org/repo"}

	for _, tc := range []struct {
		name string
		yaml string
		want string
	}{
		{"same identity", fmt.Sprintf(catchAll, "global-user") + "---" + fmt.Sprintf(catchAll, "project-user"), "project-user"},
		{"later config overlaps", orgScoped + "---" + fmt.Sprintf(catchAll, "project-user"), "project-user"},
		{"earlier config overlaps", fmt.Sprintf(catchAll, "global-user") + "---" + orgScoped, "org-user"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			graph, err := GetGraph(t, tc.yaml)
			require.NoError(t, err)
			typed, err := graph.Resolve(t.Context(), lookup)
			require.NoError(t, err)
			dc, ok := typed.(*v1.DirectCredentials)
			require.True(t, ok, "expected *v1.DirectCredentials, got %T", typed)
			require.Equal(t, tc.want, dc.Properties["username"])
		})
	}
}

// TestResolveDuplicateIdentityUsesFirstEntry checks that a later consumer entry for an
// identity that an earlier entry already configures is ignored, whether the entries use
// direct or plugin-based credentials.
func TestResolveDuplicateIdentityUsesFirstEntry(t *testing.T) {
	credsType := runtime.NewVersionedType(v1.CredentialsType, v1.Version)
	refType := runtime.NewVersionedType("VaultRef", "v1")
	identity := runtime.Identity{runtime.IdentityAttributeType: "OCIRegistry", runtime.IdentityAttributeHostname: "ghcr.io"}

	plugin := CredentialPlugin{
		ConsumerIdentityTypeAttributes: map[runtime.Type]map[string]func(v any) (string, string){
			refType: {"vault": func(v any) (string, string) { return runtime.IdentityAttributeHostname, v.(string) }},
		},
		CredentialFunc: func(context.Context, runtime.Identity, runtime.Typed) (runtime.Typed, error) {
			return &v1.DirectCredentials{Type: credsType, Properties: map[string]string{"username": "from-plugin"}}, nil
		},
	}
	pluginBased := credentialruntime.Consumer{
		Identities:  []runtime.Identity{identity},
		Credentials: []runtime.Typed{&runtime.Raw{Type: refType, Data: []byte(`{"type":"VaultRef/v1","vault":"vault.example.com"}`)}},
	}
	direct := func(username string) credentialruntime.Consumer {
		return credentialruntime.Consumer{
			Identities:  []runtime.Identity{identity},
			Credentials: []runtime.Typed{&v1.DirectCredentials{Type: credsType, Properties: map[string]string{"username": username}}},
		}
	}

	for _, tc := range []struct {
		name      string
		consumers []credentialruntime.Consumer
		want      string
	}{
		{"direct then direct", []credentialruntime.Consumer{direct("first"), direct("second")}, "first"},
		{"plugin then direct", []credentialruntime.Consumer{pluginBased, direct("second")}, "from-plugin"},
		{"direct then plugin", []credentialruntime.Consumer{direct("first"), pluginBased}, "first"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			graph, err := credentials.ToGraph(t.Context(), &credentialruntime.Config{Consumers: tc.consumers}, credentials.Options{
				CredentialPluginProvider: credentials.GetCredentialPluginFn(func(context.Context, runtime.Typed) (credentials.CredentialPlugin, error) {
					return plugin, nil
				}),
			})
			r.NoError(err)
			resolved, err := graph.Resolve(t.Context(), identity)
			r.NoError(err)
			r.Equal(tc.want, resolved.(*v1.DirectCredentials).Properties["username"])
		})
	}
}

// TestResolvePluginEdgeFollowsTargetVertex checks that a plugin edge resolves the
// credentials of its target vertex, even if an earlier consumer entry also matches the
// target identity. Here the hostname-only Vault entry matches the port-scoped plugin
// identity through well-known-port inference and comes first in the config.
func TestResolvePluginEdgeFollowsTargetVertex(t *testing.T) {
	credsType := runtime.NewVersionedType(v1.CredentialsType, v1.Version)
	refType := runtime.NewVersionedType("VaultRef", "v1")

	var gotToken string
	plugin := CredentialPlugin{
		ConsumerIdentityTypeAttributes: map[runtime.Type]map[string]func(v any) (string, string){
			refType: {
				"vault": func(v any) (string, string) { return runtime.IdentityAttributeHostname, v.(string) },
				"port":  func(v any) (string, string) { return runtime.IdentityAttributePort, v.(string) },
			},
		},
		CredentialFunc: func(_ context.Context, _ runtime.Identity, creds runtime.Typed) (runtime.Typed, error) {
			if dc, ok := creds.(*v1.DirectCredentials); ok {
				gotToken = dc.Properties["token"]
			}
			return &v1.DirectCredentials{Type: credsType, Properties: map[string]string{"username": "from-plugin"}}, nil
		},
	}
	vaultIdentity := func(port bool) runtime.Identity {
		id := runtime.Identity{runtime.IdentityAttributeType: refType.String(), runtime.IdentityAttributeHostname: "vault.example.com"}
		if port {
			id[runtime.IdentityAttributePort] = "443"
		}
		return id
	}
	token := func(value string) []runtime.Typed {
		return []runtime.Typed{&v1.DirectCredentials{Type: credsType, Properties: map[string]string{"token": value}}}
	}

	graph, err := credentials.ToGraph(t.Context(), &credentialruntime.Config{Consumers: []credentialruntime.Consumer{
		{Identities: []runtime.Identity{vaultIdentity(false)}, Credentials: token("hostname-only-token")},
		{
			Identities:  []runtime.Identity{{runtime.IdentityAttributeType: "OCIRegistry", runtime.IdentityAttributeHostname: "ghcr.io"}},
			Credentials: []runtime.Typed{&runtime.Raw{Type: refType, Data: []byte(`{"type":"VaultRef/v1","vault":"vault.example.com","port":"443"}`)}},
		},
		{Identities: []runtime.Identity{vaultIdentity(true)}, Credentials: token("target-token")},
	}}, credentials.Options{
		CredentialPluginProvider: credentials.GetCredentialPluginFn(func(context.Context, runtime.Typed) (credentials.CredentialPlugin, error) {
			return plugin, nil
		}),
	})
	require.NoError(t, err)

	// Guard the premise: a direct lookup of the target identity selects the earlier
	// hostname-only entry, so only traversal by vertex ID reaches the target.
	direct, err := graph.Resolve(t.Context(), vaultIdentity(true))
	require.NoError(t, err)
	require.Equal(t, "hostname-only-token", direct.(*v1.DirectCredentials).Properties["token"])

	resolved, err := graph.Resolve(t.Context(), runtime.Identity{runtime.IdentityAttributeType: "OCIRegistry", runtime.IdentityAttributeHostname: "ghcr.io"})
	require.NoError(t, err)
	require.Equal(t, "from-plugin", resolved.(*v1.DirectCredentials).Properties["username"])
	require.Equal(t, "target-token", gotToken)
}

// TestResolveNestedPathEntriesUseConfigOrder covers nested path globs for the same
// host: both "my-org/*/*" and "my-org/team/*" match "my-org/team/repo". OCM v1 picked
// the longest prefix; here the first entry in the config wins, in both orders.
func TestResolveNestedPathEntriesUseConfigOrder(t *testing.T) {
	const entry = `
  - identities:
      - type: OCIRegistry
        hostname: ghcr.io
        path: %s
    credentials:
      - type: Credentials/v1
        properties:
          username: %s
`
	const header = `
type: credentials.config.ocm.software
consumers:`
	org := fmt.Sprintf(entry, `"my-org/*/*"`, "org-user")
	team := fmt.Sprintf(entry, `"my-org/team/*"`, "team-user")
	lookup := runtime.Identity{"type": "OCIRegistry", "hostname": "ghcr.io", "path": "my-org/team/repo"}

	for _, tc := range []struct {
		name string
		yaml string
		want string
	}{
		{"team entry first", header + team + org, "team-user"},
		{"org entry first", header + org + team, "org-user"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for range 50 {
				graph, err := GetGraph(t, tc.yaml)
				require.NoError(t, err)
				typed, err := graph.Resolve(t.Context(), lookup)
				require.NoError(t, err)
				dc, ok := typed.(*v1.DirectCredentials)
				require.True(t, ok, "expected *v1.DirectCredentials, got %T", typed)
				require.Equal(t, tc.want, dc.Properties["username"])
			}
		})
	}
}

// vaultTokenPlugin returns a credential plugin for VaultRef/v1 credentials. The plugin
// identity takes its hostname and port from the "vault" and "port" fields, and the
// resolved credentials report the token the plugin received in "seen".
func vaultTokenPlugin() (CredentialPlugin, runtime.Type, runtime.Type) {
	credsType := runtime.NewVersionedType(v1.CredentialsType, v1.Version)
	refType := runtime.NewVersionedType("VaultRef", "v1")
	return CredentialPlugin{
		ConsumerIdentityTypeAttributes: map[runtime.Type]map[string]func(v any) (string, string){
			refType: {
				"vault": func(v any) (string, string) { return runtime.IdentityAttributeHostname, v.(string) },
				"port":  func(v any) (string, string) { return runtime.IdentityAttributePort, v.(string) },
			},
		},
		CredentialFunc: func(_ context.Context, _ runtime.Identity, creds runtime.Typed) (runtime.Typed, error) {
			seen := ""
			if dc, ok := creds.(*v1.DirectCredentials); ok {
				seen = dc.Properties["token"]
			}
			return &v1.DirectCredentials{Type: credsType, Properties: map[string]string{"username": "from-plugin", "seen": seen}}, nil
		},
	}, credsType, refType
}

func vaultPluginOptions(plugin CredentialPlugin) credentials.Options {
	return credentials.Options{
		CredentialPluginProvider: credentials.GetCredentialPluginFn(func(context.Context, runtime.Typed) (credentials.CredentialPlugin, error) {
			return plugin, nil
		}),
	}
}

// TestResolvePluginEdgeTargetWithoutEntryGetsNoCredentials checks that a plugin edge
// follows its target vertex and does not search for a matching entry. The port-scoped
// target has no consumer entry of its own, so the plugin receives no credentials, even
// though a direct lookup of the target selects the hostname-only Vault entry through
// well-known-port inference.
func TestResolvePluginEdgeTargetWithoutEntryGetsNoCredentials(t *testing.T) {
	r := require.New(t)
	plugin, credsType, refType := vaultTokenPlugin()
	target := runtime.Identity{runtime.IdentityAttributeType: refType.String(), runtime.IdentityAttributeHostname: "vault.example.com", runtime.IdentityAttributePort: "443"}

	graph, err := credentials.ToGraph(t.Context(), &credentialruntime.Config{Consumers: []credentialruntime.Consumer{
		{
			Identities:  []runtime.Identity{{runtime.IdentityAttributeType: refType.String(), runtime.IdentityAttributeHostname: "vault.example.com"}},
			Credentials: []runtime.Typed{&v1.DirectCredentials{Type: credsType, Properties: map[string]string{"token": "hostname-token"}}},
		},
		{
			Identities:  []runtime.Identity{{runtime.IdentityAttributeType: "OCIRegistry", runtime.IdentityAttributeHostname: "ghcr.io"}},
			Credentials: []runtime.Typed{&runtime.Raw{Type: refType, Data: []byte(`{"type":"VaultRef/v1","vault":"vault.example.com","port":"443"}`)}},
		},
	}}, vaultPluginOptions(plugin))
	r.NoError(err)

	direct, err := graph.Resolve(t.Context(), target)
	r.NoError(err)
	r.Equal("hostname-token", direct.(*v1.DirectCredentials).Properties["token"])

	resolved, err := graph.Resolve(t.Context(), runtime.Identity{runtime.IdentityAttributeType: "OCIRegistry", runtime.IdentityAttributeHostname: "ghcr.io"})
	r.NoError(err)
	r.Empty(resolved.(*v1.DirectCredentials).Properties["seen"])
}

// TestResolveDoesNotOverwriteConfiguredCredentials checks that resolving an identity
// through an earlier plugin-backed entry does not replace the configured credentials
// of the consumer entry whose identity equals the request. A plugin edge that targets
// that consumer must still receive its configured token.
func TestResolveDoesNotOverwriteConfiguredCredentials(t *testing.T) {
	r := require.New(t)
	plugin, credsType, refType := vaultTokenPlugin()
	configured := runtime.Identity{runtime.IdentityAttributeType: refType.String(), runtime.IdentityAttributeHostname: "vault.example.com", runtime.IdentityAttributePort: "443"}

	graph, err := credentials.ToGraph(t.Context(), &credentialruntime.Config{Consumers: []credentialruntime.Consumer{
		// Hostname-only and plugin-backed: matches the configured identity and comes first.
		{
			Identities:  []runtime.Identity{{runtime.IdentityAttributeType: refType.String(), runtime.IdentityAttributeHostname: "vault.example.com"}},
			Credentials: []runtime.Typed{&runtime.Raw{Type: refType, Data: []byte(`{"type":"VaultRef/v1","vault":"other.example.com"}`)}},
		},
		{
			Identities:  []runtime.Identity{configured},
			Credentials: []runtime.Typed{&v1.DirectCredentials{Type: credsType, Properties: map[string]string{"token": "configured-token"}}},
		},
		{
			Identities:  []runtime.Identity{{runtime.IdentityAttributeType: "OCIRegistry", runtime.IdentityAttributeHostname: "ghcr.io"}},
			Credentials: []runtime.Typed{&runtime.Raw{Type: refType, Data: []byte(`{"type":"VaultRef/v1","vault":"vault.example.com","port":"443"}`)}},
		},
	}}, vaultPluginOptions(plugin))
	r.NoError(err)

	// The first entry wins for a direct lookup of the configured identity.
	direct, err := graph.Resolve(t.Context(), configured)
	r.NoError(err)
	r.Equal("from-plugin", direct.(*v1.DirectCredentials).Properties["username"])

	// The plugin edge targets the configured entry by vertex ID and must see its token.
	resolved, err := graph.Resolve(t.Context(), runtime.Identity{runtime.IdentityAttributeType: "OCIRegistry", runtime.IdentityAttributeHostname: "ghcr.io"})
	r.NoError(err)
	r.Equal("configured-token", resolved.(*v1.DirectCredentials).Properties["seen"])
}

// TestResolvePluginResultIsNotReusedForOtherIdentities checks that a plugin result
// cached for a consumer's own identity is not returned for a different request that
// selects the same consumer entry. The plugin receives the requesting identity, so its
// result for one identity is not valid for another.
func TestResolvePluginResultIsNotReusedForOtherIdentities(t *testing.T) {
	r := require.New(t)
	credsType := runtime.NewVersionedType(v1.CredentialsType, v1.Version)
	refType := runtime.NewVersionedType("VaultRef", "v1")
	plugin := CredentialPlugin{
		ConsumerIdentityTypeAttributes: map[runtime.Type]map[string]func(v any) (string, string){
			refType: {"vault": func(v any) (string, string) { return runtime.IdentityAttributeHostname, v.(string) }},
		},
		CredentialFunc: func(_ context.Context, identity runtime.Identity, _ runtime.Typed) (runtime.Typed, error) {
			return &v1.DirectCredentials{Type: credsType, Properties: map[string]string{"for": identity.String()}}, nil
		},
	}
	consumer := runtime.Identity{runtime.IdentityAttributeType: "OCIRegistry", runtime.IdentityAttributeHostname: "ghcr.io"}

	graph, err := credentials.ToGraph(t.Context(), &credentialruntime.Config{Consumers: []credentialruntime.Consumer{{
		Identities:  []runtime.Identity{consumer},
		Credentials: []runtime.Typed{&runtime.Raw{Type: refType, Data: []byte(`{"type":"VaultRef/v1","vault":"vault.example.com"}`)}},
	}}}, vaultPluginOptions(plugin))
	r.NoError(err)

	other := runtime.Identity{runtime.IdentityAttributeType: "OCIRegistry", runtime.IdentityAttributeHostname: "ghcr.io", runtime.IdentityAttributePath: "my-org/repo"}
	for _, lookup := range []runtime.Identity{consumer, other, consumer, other} {
		resolved, err := graph.Resolve(t.Context(), lookup)
		r.NoError(err)
		r.Equal(lookup.String(), resolved.(*v1.DirectCredentials).Properties["for"])
	}
}

// TestResolveSkipsEntryWithoutCredentials checks that an entry without credentials does
// not take its identity away from a later entry that has credentials for it.
func TestResolveSkipsEntryWithoutCredentials(t *testing.T) {
	r := require.New(t)
	identity := runtime.Identity{runtime.IdentityAttributeType: "OCIRegistry", runtime.IdentityAttributeHostname: "ghcr.io"}

	graph, err := credentials.ToGraph(t.Context(), &credentialruntime.Config{Consumers: []credentialruntime.Consumer{
		{Identities: []runtime.Identity{identity}},
		{
			Identities:  []runtime.Identity{identity},
			Credentials: []runtime.Typed{&v1.DirectCredentials{Type: runtime.NewVersionedType(v1.CredentialsType, v1.Version), Properties: map[string]string{"username": "configured"}}},
		},
	}}, credentials.Options{})
	r.NoError(err)

	resolved, err := graph.Resolve(t.Context(), identity)
	r.NoError(err)
	r.Equal("configured", resolved.(*v1.DirectCredentials).Properties["username"])
}
