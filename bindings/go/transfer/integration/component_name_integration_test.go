package integration_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/oci"
	"ocm.software/open-component-model/bindings/go/oci/repository/provider"
	ociresource "ocm.software/open-component-model/bindings/go/oci/repository/resource"
	urlresolver "ocm.software/open-component-model/bindings/go/oci/resolver/url"
	ctfrepospec "ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/ctf"
	ocirepospec "ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/oci"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/transfer"
)

// Test_Integration_TransferDigitLedComponentNames_CTFToOCI covers the generated transformation
// schemas as well as both stores: each of them validates the component name on this path.
func Test_Integration_TransferDigitLedComponentNames_CTFToOCI(t *testing.T) {
	t.Parallel()
	r := require.New(t)
	ctx := t.Context()

	registryAddr, user, password := startRegistry(t)

	const version = "1.0.0"
	names := []string{"1password.com/cli", "acme.org/1", "acme.org/1foo", "acme.org/v1/2"}

	sourceCTFPath := t.TempDir()
	ctfRepo := createCTFRepository(t, sourceCTFPath)
	components := make([]transfer.ComponentID, 0, len(names))
	for _, name := range names {
		addComponentWithResources(t, ctfRepo, name, version, map[string][]byte{"test-resource": []byte(name)})
		components = append(components, transfer.ComponentID{Component: name, Version: version})
	}

	sourceSpec := &ctfrepospec.Repository{
		Type:     runtime.Type{Name: ctfrepospec.Type, Version: ctfrepospec.Version},
		FilePath: sourceCTFPath,
	}
	targetSpec := &ocirepospec.Repository{
		Type:    runtime.Type{Name: ocirepospec.Type, Version: "v1"},
		BaseUrl: fmt.Sprintf("http://%s", registryAddr),
	}

	tgd, err := transfer.BuildGraphDefinition(ctx, nil, nil,
		transfer.Mapping{
			Components: components,
			Target:     targetSpec,
			Resolver:   transfer.NewRepositoryResolver(ctfRepo, sourceSpec),
		},
	)
	r.NoError(err)

	credResolver := newCredResolver(t, registryCreds{registryAddr, user, password})
	repoProvider := provider.NewComponentVersionRepositoryProvider(provider.WithTempDir(t.TempDir()), provider.WithHTTPConfig(plainHTTPConfig()))
	resourceRepo := ociresource.NewResourceRepository(nil, ociresource.WithHTTPConfig(plainHTTPConfig()))
	b := transfer.NewDefaultBuilder(repoProvider, resourceRepo, credResolver, transfer.WithHTTPConfig(plainHTTPConfig()))
	graph, err := b.BuildAndCheck(tgd)
	r.NoError(err)
	r.NoError(graph.Process(ctx))

	urlRes, err := urlresolver.New(
		urlresolver.WithBaseURL(registryAddr),
		urlresolver.WithPlainHTTP(true),
		urlresolver.WithBaseClient(createAuthClient(registryAddr, user, password)),
	)
	r.NoError(err)
	targetRepo, err := oci.NewRepository(oci.WithResolver(urlRes), oci.WithTempDir(t.TempDir()))
	r.NoError(err)

	for _, name := range names {
		got, err := targetRepo.GetComponentVersion(ctx, name, version)
		r.NoError(err, "should find %s in target registry", name)
		r.Equal(name, got.Component.Name)
		r.Equal(version, got.Component.Version)
		r.Len(got.Component.Resources, 1)
		r.Equal("test-resource", got.Component.Resources[0].Name)
	}
}
