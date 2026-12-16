package credentials_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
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
	}{
		{"canonical consumer matches", "Example"},
		{"Alias matches", "Alias"},
		{"lowercase alias matches", "alias"},
		{"versioned Alias matches", "Alias/v1"},
		{"versioned consumer matches", "Example/v1"},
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
				runtime.IdentityAttributeType: "Example",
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
}

// identityPlugin is a credential plugin that answers every identity lookup with id and err.
type identityPlugin struct {
	id  runtime.Identity
	err error
}

func (p identityPlugin) GetConsumerIdentity(context.Context, runtime.Typed) (runtime.Identity, error) {
	return p.id, p.err
}

func (p identityPlugin) Resolve(context.Context, runtime.Identity, runtime.Typed) (runtime.Typed, error) {
	return nil, errors.New("not resolvable")
}

func TestIngestPluginErrorsDoNotPrintCredential(t *testing.T) {
	credential := &runtime.Raw{
		Type: runtime.NewVersionedType("Vault", "v1"),
		Data: []byte(`{"type":"Vault/v1","token":"s3cr3t"}`),
	}

	for _, tc := range []struct {
		name   string
		want   string
		plugin identityPlugin
	}{
		{"identity lookup fails", `credential of type "Vault/v1"`, identityPlugin{err: errors.New("vault is unreachable")}},
		{"identity closes a cycle", "would create a cycle", identityPlugin{id: runtime.Identity{
			runtime.IdentityAttributeType: "Wget",
			"hostname":                    "localhost",
			"port":                        "8080",
			"scheme":                      "http",
			"path":                        "*",
		}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)

			_, err := credentials.ToGraph(t.Context(), &credentialruntime.Config{
				Consumers: []credentialruntime.Consumer{consumerWithCredentials(credential)},
			}, credentials.Options{
				CredentialPluginProvider: credentials.GetCredentialPluginFn(func(context.Context, runtime.Typed) (credentials.CredentialPlugin, error) {
					return tc.plugin, nil
				}),
			})

			r.Error(err)
			r.NotContains(err.Error(), "s3cr3t")
			r.Contains(err.Error(), tc.want)
		})
	}
}

func TestResolveViaRepositoryDoesNotLogConfig(t *testing.T) {
	r := require.New(t)

	var logs bytes.Buffer
	defaultLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(defaultLogger) })

	graph, err := credentials.ToGraph(t.Context(), &credentialruntime.Config{
		Repositories: []credentialruntime.RepositoryConfigEntry{{Repository: &runtime.Raw{
			Type: runtime.NewVersionedType("Vault", "v1"),
			Data: []byte(`{"type":"Vault/v1","token":"s3cr3t"}`),
		}}},
	}, credentials.Options{
		CredentialRepositoryTypeScheme: runtime.NewScheme(runtime.WithAllowUnknown()),
		RepositoryPluginProvider: credentials.GetRepositoryPluginFn(func(context.Context, runtime.Typed) (credentials.RepositoryPlugin, error) {
			return RepositoryPlugin{
				RepositoryIdentityFunc: func(runtime.Typed) (runtime.Identity, error) {
					return nil, errors.New("no identity")
				},
				ResolveFunc: func(context.Context, runtime.Typed, runtime.Identity, runtime.Typed) (runtime.Typed, error) {
					return nil, errors.New("not resolvable")
				},
			}, nil
		}),
	})
	r.NoError(err)

	_, err = graph.Resolve(t.Context(), runtime.Identity{runtime.IdentityAttributeType: "Wget", "hostname": "localhost"})
	r.Error(err)
	r.Contains(logs.String(), "Resolving credentials via repository")
	r.Contains(logs.String(), "Vault/v1")
	r.NotContains(logs.String(), "s3cr3t")
}
