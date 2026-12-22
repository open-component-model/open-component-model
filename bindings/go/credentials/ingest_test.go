package credentials_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/credentials"
	credentialruntime "ocm.software/open-component-model/bindings/go/credentials/spec/config/runtime"
	v1 "ocm.software/open-component-model/bindings/go/credentials/spec/config/v1"
	"ocm.software/open-component-model/bindings/go/runtime"
)

type ingestTestCredentials struct {
	Type     runtime.Type `json:"type"`
	Username string       `json:"username,omitempty"`
	Password string       `json:"password,omitempty"`
}

func (c *ingestTestCredentials) GetType() runtime.Type  { return c.Type }
func (c *ingestTestCredentials) SetType(t runtime.Type) { c.Type = t }
func (c *ingestTestCredentials) DeepCopyTyped() runtime.Typed {
	cp := *c
	return &cp
}

func (c *ingestTestCredentials) Validate() error {
	if c.Password != "" && c.Username == "" {
		return errors.New("password is set but username is empty")
	}
	if c.Username == "" {
		return errors.New("no authentication material")
	}
	return nil
}

var ingestTestCredentialsType = runtime.NewVersionedType("IngestTestCredentials", "v1")

type staticCredentialTypeSchemeProvider struct {
	scheme *runtime.Scheme
}

func (p staticCredentialTypeSchemeProvider) GetCredentialTypeScheme() *runtime.Scheme {
	return p.scheme
}

func ingestTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, scheme.RegisterWithAlias(&ingestTestCredentials{}, ingestTestCredentialsType))
	return scheme
}

func consumerWithCredentials(creds ...runtime.Typed) credentialruntime.Consumer {
	return credentialruntime.Consumer{
		Identities: []runtime.Identity{{
			runtime.IdentityAttributeType: "Wget",
			"hostname":                    "localhost",
			"port":                        "8080",
			"scheme":                      "http",
		}},
		Credentials: creds,
	}
}

func TestIngestTypedCredentialStrictDecoding(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()

	config := &credentialruntime.Config{
		Consumers: []credentialruntime.Consumer{
			consumerWithCredentials(&runtime.Raw{
				Type: ingestTestCredentialsType,
				Data: []byte(`{"type":"IngestTestCredentials/v1","properties":{"username":"alice","password":"secret"}}`),
			}),
		},
	}

	_, err := credentials.ToGraph(ctx, config, credentials.Options{
		CredentialTypeSchemeProvider: staticCredentialTypeSchemeProvider{scheme: ingestTestScheme(t)},
	})
	r.Error(err)
	r.Contains(err.Error(), `unknown object member name "properties"`)
	r.Contains(err.Error(), ingestTestCredentialsType.String())
	r.Contains(err.Error(), "localhost", "error should identify the consumer identity")
}

func TestIngestTypedCredentialValidation(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()

	config := &credentialruntime.Config{
		Consumers: []credentialruntime.Consumer{
			consumerWithCredentials(&runtime.Raw{
				Type: ingestTestCredentialsType,
				Data: []byte(`{"type":"IngestTestCredentials/v1","password":"secret"}`),
			}),
		},
	}

	_, err := credentials.ToGraph(ctx, config, credentials.Options{
		CredentialTypeSchemeProvider: staticCredentialTypeSchemeProvider{scheme: ingestTestScheme(t)},
	})
	r.Error(err)
	r.Contains(err.Error(), "password is set but username is empty")
	r.Contains(err.Error(), ingestTestCredentialsType.String())
}

func TestIngestTypedCredentialWellFormed(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()

	identity := runtime.Identity{
		runtime.IdentityAttributeType: "Wget",
		"hostname":                    "localhost",
		"port":                        "8080",
		"scheme":                      "http",
	}
	config := &credentialruntime.Config{
		Consumers: []credentialruntime.Consumer{
			consumerWithCredentials(&runtime.Raw{
				Type: ingestTestCredentialsType,
				Data: []byte(`{"type":"IngestTestCredentials/v1","username":"alice","password":"secret"}`),
			}),
		},
	}

	graph, err := credentials.ToGraph(ctx, config, credentials.Options{
		CredentialTypeSchemeProvider: staticCredentialTypeSchemeProvider{scheme: ingestTestScheme(t)},
	})
	r.NoError(err)

	resolved, err := graph.Resolve(ctx, identity)
	r.NoError(err)
	creds, ok := resolved.(*ingestTestCredentials)
	r.True(ok, "expected *ingestTestCredentials, got %T", resolved)
	r.Equal("alice", creds.Username)
	r.Equal("secret", creds.Password)
}

func TestIngestDirectCredentialsWithArbitraryProperties(t *testing.T) {
	r := require.New(t)
	ctx := t.Context()

	identity := runtime.Identity{
		runtime.IdentityAttributeType: "Wget",
		"hostname":                    "localhost",
		"port":                        "8080",
		"scheme":                      "http",
	}
	config := &credentialruntime.Config{
		Consumers: []credentialruntime.Consumer{
			consumerWithCredentials(&runtime.Raw{
				Type: runtime.NewVersionedType(v1.CredentialsType, v1.Version),
				Data: []byte(`{"type":"Credentials/v1","properties":{"username":"alice","password":"secret","anything-goes":"yes"}}`),
			}),
		},
	}

	graph, err := credentials.ToGraph(ctx, config, credentials.Options{
		CredentialTypeSchemeProvider: staticCredentialTypeSchemeProvider{scheme: ingestTestScheme(t)},
	})
	r.NoError(err)

	resolved, err := graph.Resolve(ctx, identity)
	r.NoError(err)
	creds, ok := resolved.(*v1.DirectCredentials)
	r.True(ok, "expected *v1.DirectCredentials, got %T", resolved)
	r.Equal("alice", creds.Properties["username"])
	r.Equal("yes", creds.Properties["anything-goes"])
}

// exampleConsumerIdentity is a local consumer-identity type used to exercise alias
// canonicalization in the credential graph without importing a concrete identity
// from another binding (disallowed by the layering rules, see golangci.yml
// depguard). Its canonical+alias shape mirrors a real identity type.
type exampleConsumerIdentity struct {
	Type runtime.Type `json:"type"`
}

func (e *exampleConsumerIdentity) GetType() runtime.Type        { return e.Type }
func (e *exampleConsumerIdentity) SetType(t runtime.Type)       { e.Type = t }
func (e *exampleConsumerIdentity) DeepCopyTyped() runtime.Typed { cp := *e; return &cp }

func TestIngestConsumerIdentityAliasCanonicalization(t *testing.T) {
	ctx := t.Context()

	identityScheme := runtime.NewScheme()
	identityScheme.MustRegisterWithAlias(&exampleConsumerIdentity{},
		runtime.NewVersionedType("Example", "v1"),
		runtime.NewUnversionedType("Example"),
		runtime.NewVersionedType("Alias", "v1"),
		runtime.NewUnversionedType("Alias"),
		runtime.NewVersionedType("alias", "v1"),
		runtime.NewUnversionedType("alias"),
	)

	for _, tc := range []struct {
		name         string
		consumerType string
		lookupType   string
	}{
		{"canonical consumer matches", "Example", "Example"},
		{"Alias matches", "Alias", "Example"},
		{"lowercase alias matches", "alias", "Example"},
		{"versioned Alias matches", "Alias/v1", "Example"},
		{"versioned consumer matches", "Example/v1", "Example"},
		{"unversioned consumer matches versioned lookup", "Example", "Example/v1"},
		{"alias consumer matches versioned lookup", "Alias/v1", "Example/v1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)

			config := &credentialruntime.Config{
				Consumers: []credentialruntime.Consumer{
					{
						Identities: []runtime.Identity{{
							runtime.IdentityAttributeType: tc.consumerType,
							"hostname":                    "localhost",
							"port":                        "8080",
							"scheme":                      "http",
						}},
						Credentials: []runtime.Typed{&v1.DirectCredentials{
							Type:       runtime.NewVersionedType(v1.CredentialsType, v1.Version),
							Properties: map[string]string{"username": "alice"},
						}},
					},
				},
			}

			graph, err := credentials.ToGraph(ctx, config, credentials.Options{
				ConsumerIdentityTypeScheme: identityScheme,
			})
			r.NoError(err)

			resolved, err := graph.Resolve(ctx, runtime.Identity{
				runtime.IdentityAttributeType: tc.lookupType,
				"hostname":                    "localhost",
				"port":                        "8080",
				"scheme":                      "http",
			})
			r.NoError(err)
			dc, ok := resolved.(*v1.DirectCredentials)
			r.True(ok, "expected *v1.DirectCredentials, got %T", resolved)
			r.Equal("alice", dc.Properties["username"])
		})
	}

	t.Run("without scheme an alias entry is not canonicalized", func(t *testing.T) {
		r := require.New(t)

		config := &credentialruntime.Config{
			Consumers: []credentialruntime.Consumer{
				{
					Identities: []runtime.Identity{{
						runtime.IdentityAttributeType: "Alias",
						"hostname":                    "localhost",
					}},
					Credentials: []runtime.Typed{&v1.DirectCredentials{
						Type:       runtime.NewVersionedType(v1.CredentialsType, v1.Version),
						Properties: map[string]string{"username": "alice"},
					}},
				},
			},
		}

		graph, err := credentials.ToGraph(ctx, config, credentials.Options{})
		r.NoError(err)

		_, err = graph.Resolve(ctx, runtime.Identity{
			runtime.IdentityAttributeType: "Example",
			"hostname":                    "localhost",
		})
		r.ErrorIs(err, credentials.ErrNotFound)
	})

	t.Run("credential plugin matches canonicalized entry and receives original lookup identity", func(t *testing.T) {
		r := require.New(t)

		pluginType := runtime.NewVersionedType("CustomPlugin", "v1")
		var receivedIdentities []runtime.Identity
		plugin := &recordingCredentialPlugin{
			consumerID: runtime.Identity{
				runtime.IdentityAttributeType: pluginType.String(),
				"instance":                    "default",
			},
			resolveFn: func(_ context.Context, identity runtime.Identity, _ runtime.Typed) (runtime.Typed, error) {
				receivedIdentities = append(receivedIdentities, identity.Clone())
				return &v1.DirectCredentials{
					Type:       runtime.NewVersionedType(v1.CredentialsType, v1.Version),
					Properties: map[string]string{"token": "from-plugin", "type": identity[runtime.IdentityAttributeType]},
				}, nil
			},
		}

		config := &credentialruntime.Config{
			Consumers: []credentialruntime.Consumer{
				{
					Identities: []runtime.Identity{{
						runtime.IdentityAttributeType: "Alias/v1",
						"hostname":                    "localhost",
					}},
					Credentials: []runtime.Typed{&runtime.Raw{
						Type: pluginType,
						Data: []byte(`{"type":"CustomPlugin/v1"}`),
					}},
				},
			},
		}

		graph, err := credentials.ToGraph(ctx, config, credentials.Options{
			ConsumerIdentityTypeScheme: identityScheme,
			CredentialPluginProvider: credentials.GetCredentialPluginFn(
				func(context.Context, runtime.Typed) (credentials.CredentialPlugin, error) {
					return plugin, nil
				},
			),
		})
		r.NoError(err)

		lookupV1 := runtime.Identity{
			runtime.IdentityAttributeType: "Example/v1",
			"hostname":                    "localhost",
		}
		resolved, err := graph.Resolve(ctx, lookupV1)
		r.NoError(err)
		dc, ok := resolved.(*v1.DirectCredentials)
		r.True(ok, "expected *v1.DirectCredentials, got %T", resolved)
		r.Equal("from-plugin", dc.Properties["token"])
		r.Equal("Example/v1", dc.Properties["type"])

		// A repeated lookup for the same versioned identity should hit the cache.
		resolvedAgain, err := graph.Resolve(ctx, lookupV1)
		r.NoError(err)
		r.Equal(resolved, resolvedAgain)
		r.Len(receivedIdentities, 1)
		r.Equal(lookupV1, receivedIdentities[0])

		// A different requesting spelling must not reuse the cached result for Example/v1.
		lookupAlias := runtime.Identity{
			runtime.IdentityAttributeType: "Alias/v1",
			"hostname":                    "localhost",
		}
		resolvedAlias, err := graph.Resolve(ctx, lookupAlias)
		r.NoError(err)
		dcAlias, ok := resolvedAlias.(*v1.DirectCredentials)
		r.True(ok, "expected *v1.DirectCredentials, got %T", resolvedAlias)
		r.Equal("Alias/v1", dcAlias.Properties["type"])
		r.Len(receivedIdentities, 2)
		r.Equal(lookupAlias, receivedIdentities[1])
	})

	t.Run("repository plugin prefers exact lookup type and falls back to canonical type without altering identity", func(t *testing.T) {
		repoType := runtime.NewVersionedType("TestRepo", "v1")
		repoScheme := runtime.NewScheme()
		require.NoError(t, repoScheme.RegisterWithAlias(&runtime.Raw{}, repoType))

		config := &credentialruntime.Config{
			Repositories: []credentialruntime.RepositoryConfigEntry{
				{
					Repository: &runtime.Raw{
						Type: repoType,
						Data: []byte(`{"type":"TestRepo/v1"}`),
					},
				},
			},
		}

		t.Run("exact versioned registration still matches", func(t *testing.T) {
			r := require.New(t)
			var receivedIdentity runtime.Identity
			repoPlugin := &recordingRepositoryPlugin{
				resolveFn: func(_ context.Context, _ runtime.Typed, identity runtime.Identity, _ runtime.Typed) (runtime.Typed, error) {
					receivedIdentity = identity.Clone()
					return &v1.DirectCredentials{
						Type:       runtime.NewVersionedType(v1.CredentialsType, v1.Version),
						Properties: map[string]string{"token": "exact-match"},
					}, nil
				},
			}

			graph, err := credentials.ToGraph(ctx, config, credentials.Options{
				ConsumerIdentityTypeScheme:     identityScheme,
				CredentialRepositoryTypeScheme: repoScheme,
				RepositoryPluginProvider: credentials.GetRepositoryPluginFn(
					func(_ context.Context, typed runtime.Typed) (credentials.RepositoryPlugin, error) {
						if typed.GetType() == runtime.NewVersionedType("Example", "v1") {
							return repoPlugin, nil
						}
						return nil, errors.New("not registered")
					},
				),
			})
			r.NoError(err)

			resolved, err := graph.Resolve(ctx, runtime.Identity{
				runtime.IdentityAttributeType: "Example/v1",
				"hostname":                    "localhost",
			})
			r.NoError(err)
			dc, ok := resolved.(*v1.DirectCredentials)
			r.True(ok, "expected *v1.DirectCredentials, got %T", resolved)
			r.Equal("exact-match", dc.Properties["token"])
			r.Equal(runtime.Identity{
				runtime.IdentityAttributeType: "Example/v1",
				"hostname":                    "localhost",
			}, receivedIdentity)
		})

		t.Run("canonical fallback finds unversioned registration while preserving original identity", func(t *testing.T) {
			r := require.New(t)
			var receivedIdentity runtime.Identity
			repoPlugin := &recordingRepositoryPlugin{
				resolveFn: func(_ context.Context, _ runtime.Typed, identity runtime.Identity, _ runtime.Typed) (runtime.Typed, error) {
					receivedIdentity = identity.Clone()
					return &v1.DirectCredentials{
						Type:       runtime.NewVersionedType(v1.CredentialsType, v1.Version),
						Properties: map[string]string{"token": "canonical-fallback"},
					}, nil
				},
			}

			graph, err := credentials.ToGraph(ctx, config, credentials.Options{
				ConsumerIdentityTypeScheme:     identityScheme,
				CredentialRepositoryTypeScheme: repoScheme,
				RepositoryPluginProvider: credentials.GetRepositoryPluginFn(
					func(_ context.Context, typed runtime.Typed) (credentials.RepositoryPlugin, error) {
						if typed.GetType() == runtime.NewUnversionedType("Example") {
							return repoPlugin, nil
						}
						return nil, errors.New("not registered")
					},
				),
			})
			r.NoError(err)

			resolved, err := graph.Resolve(ctx, runtime.Identity{
				runtime.IdentityAttributeType: "Alias/v1",
				"hostname":                    "localhost",
			})
			r.NoError(err)
			dc, ok := resolved.(*v1.DirectCredentials)
			r.True(ok, "expected *v1.DirectCredentials, got %T", resolved)
			r.Equal("canonical-fallback", dc.Properties["token"])
			r.Equal(runtime.Identity{
				runtime.IdentityAttributeType: "Alias/v1",
				"hostname":                    "localhost",
			}, receivedIdentity)
		})
	})
}

type recordingRepositoryPlugin struct {
	resolveFn func(context.Context, runtime.Typed, runtime.Identity, runtime.Typed) (runtime.Typed, error)
}

func (p *recordingRepositoryPlugin) ConsumerIdentityForConfig(context.Context, runtime.Typed) (runtime.Identity, error) {
	return nil, errors.New("no config credentials")
}

func (p *recordingRepositoryPlugin) Resolve(ctx context.Context, cfg runtime.Typed, identity runtime.Identity, creds runtime.Typed) (runtime.Typed, error) {
	return p.resolveFn(ctx, cfg, identity, creds)
}

type recordingCredentialPlugin struct {
	consumerID runtime.Identity
	resolveFn  func(context.Context, runtime.Identity, runtime.Typed) (runtime.Typed, error)
}

func (p *recordingCredentialPlugin) GetConsumerIdentity(context.Context, runtime.Typed) (runtime.Identity, error) {
	return p.consumerID, nil
}

func (p *recordingCredentialPlugin) Resolve(ctx context.Context, identity runtime.Identity, creds runtime.Typed) (runtime.Typed, error) {
	return p.resolveFn(ctx, identity, creds)
}

type failingIdentityCredentialPlugin struct{}

func (failingIdentityCredentialPlugin) GetConsumerIdentity(context.Context, runtime.Typed) (runtime.Identity, error) {
	return nil, errors.New("identity lookup failed")
}

func (failingIdentityCredentialPlugin) Resolve(context.Context, runtime.Identity, runtime.Typed) (runtime.Typed, error) {
	return nil, errors.New("not implemented")
}

// Credentials are *runtime.Raw whose String() returns the full payload; ingestion
// errors must name the credential type only.
func TestIngestPluginCredentialErrorDoesNotLeakCredential(t *testing.T) {
	r := require.New(t)

	const secret = "S3CR3T-canary"
	pluginType := runtime.NewVersionedType("HashiCorpVault", "v1")
	config := &credentialruntime.Config{
		Consumers: []credentialruntime.Consumer{
			consumerWithCredentials(&runtime.Raw{
				Type: pluginType,
				Data: []byte(`{"type":"HashiCorpVault/v1","secretId":"` + secret + `"}`),
			}),
		},
	}

	_, err := credentials.ToGraph(t.Context(), config, credentials.Options{
		CredentialPluginProvider: credentials.GetCredentialPluginFn(
			func(context.Context, runtime.Typed) (credentials.CredentialPlugin, error) {
				return failingIdentityCredentialPlugin{}, nil
			},
		),
	})
	r.Error(err)
	r.Contains(err.Error(), pluginType.String())
	r.NotContains(err.Error(), secret)
}
