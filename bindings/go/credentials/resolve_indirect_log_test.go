package credentials_test

import (
	"bytes"
	"context"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/credentials"
	credentialruntime "ocm.software/open-component-model/bindings/go/credentials/spec/config/runtime"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// A repository config can hold credentials inline (e.g. DockerConfig/v1 auths).
// The JSON handler serializes values instead of calling String(), so only the
// type may be logged. Not parallel: it swaps the default slog logger.
func TestResolveViaRepositoryDoesNotLogTheConfig(t *testing.T) {
	r := require.New(t)
	const secret = "S3CR3T-canary"

	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	repoType := runtime.NewVersionedType("DockerConfig", "v1")
	g, err := credentials.ToGraph(t.Context(), &credentialruntime.Config{
		Repositories: []credentialruntime.RepositoryConfigEntry{{Repository: &runtime.Raw{
			Type: repoType,
			Data: []byte(`{"type":"DockerConfig/v1","dockerConfig":"{\"auths\":{\"ghcr.io\":{\"auth\":\"` + secret + `\"}}}"}`),
		}}},
	}, credentials.Options{
		CredentialRepositoryTypeScheme: runtime.NewScheme(runtime.WithAllowUnknown()),
		RepositoryPluginProvider: credentials.GetRepositoryPluginFn(func(context.Context, runtime.Typed) (credentials.RepositoryPlugin, error) {
			return RepositoryPlugin{
				RepositoryIdentityFunc: func(runtime.Typed) (runtime.Identity, error) { return runtime.Identity{}, nil },
				ResolveFunc: func(context.Context, runtime.Typed, runtime.Identity, runtime.Typed) (runtime.Typed, error) {
					return nil, credentials.ErrNotFound
				},
			}, nil
		}),
	})
	r.NoError(err)

	_, _ = g.Resolve(t.Context(), runtime.Identity{runtime.IdentityAttributeType: "OCIRepository", "hostname": "ghcr.io"})
	r.Contains(logs.String(), "Resolving credentials via repository")
	r.Contains(logs.String(), repoType.String())
	r.NotContains(logs.String(), secret)
}
