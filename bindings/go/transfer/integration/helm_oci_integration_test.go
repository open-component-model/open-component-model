package integration_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	godigest "github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
	helmregistry "helm.sh/helm/v4/pkg/registry"

	"ocm.software/open-component-model/bindings/go/credentials"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	descriptorv2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	helmdigest "ocm.software/open-component-model/bindings/go/helm/digest"
	helmresource "ocm.software/open-component-model/bindings/go/helm/repository/resource"
	helmaccess "ocm.software/open-component-model/bindings/go/helm/spec/access"
	helmaccessv1 "ocm.software/open-component-model/bindings/go/helm/spec/access/v1"
	"ocm.software/open-component-model/bindings/go/oci/repository/provider"
	ctfrepospec "ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/ctf"
	"ocm.software/open-component-model/bindings/go/oci/tar"
	"ocm.software/open-component-model/bindings/go/repository/integrity"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/transfer"
	transferv1alpha1 "ocm.software/open-component-model/bindings/go/transfer/v1alpha1/spec"
)

// Test_Integration_Transfer_HelmOCIChart_KeepsDigest checks that a chart pushed with Helm to
// an OCI registry is copied into the target as it is stored: the digest the digest processor
// recorded at `add cv` stays valid for the copy. The registry only accepts credentials that
// are configured for the helm repository path, as a helm download asks for them.
func Test_Integration_Transfer_HelmOCIChart_KeepsDigest(t *testing.T) {
	t.Parallel()
	r := require.New(t)
	ctx := t.Context()

	addr, user, password := startRegistry(t)
	tgz, err := os.ReadFile(filepath.Join("..", "..", "helm", "testdata", "provenance", "mychart-0.1.0.tgz"))
	r.NoError(err)
	prov, err := os.ReadFile(filepath.Join("..", "..", "helm", "testdata", "provenance", "mychart-0.1.0.tgz.prov"))
	r.NoError(err)

	// Push with Helm: its manifest carries a creation date of its own, which a repack would change.
	helmClient, err := helmregistry.NewClient(helmregistry.ClientOptBasicAuth(user, password), helmregistry.ClientOptPlainHTTP())
	r.NoError(err)
	pushed, err := helmClient.Push(tgz, addr+"/charts/mychart:0.1.0", helmregistry.PushOptProvData(prov))
	r.NoError(err)
	sourceManifest := godigest.Digest(pushed.Manifest.Digest)

	helmRepository := "oci://" + addr + "/charts"
	hostname, port, ok := strings.Cut(addr, ":")
	r.True(ok)
	helmIdentity := runtime.Identity{
		runtime.IdentityAttributeType:     "OCIRegistry",
		runtime.IdentityAttributeScheme:   "oci",
		runtime.IdentityAttributeHostname: hostname,
		runtime.IdentityAttributePort:     port,
		runtime.IdentityAttributePath:     "charts",
	}
	credResolver := credentials.NewStaticCredentialsResolver(map[string]map[string]string{
		helmIdentity.String(): {"username": user, "password": password},
	})
	helmCreds, err := credResolver.Resolve(ctx, helmIdentity)
	r.NoError(err)

	// Record the digest as `ocm add cv` does.
	resource := &descriptor.Resource{
		ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: "mychart", Version: "0.1.0"}},
		Type:        "helmChart",
		Relation:    descriptor.ExternalRelation,
		Access: &helmaccessv1.Helm{
			Type:           runtime.NewVersionedType(helmaccessv1.LegacyType, helmaccessv1.LegacyTypeVersion),
			HelmRepository: helmRepository,
			HelmChart:      "mychart:0.1.0",
		},
	}
	resource, err = helmdigest.NewDigestProcessor(t.TempDir(), helmdigest.WithHTTPConfig(plainHTTPConfig())).
		ProcessResourceDigest(ctx, resource, helmCreds)
	r.NoError(err)
	r.Equal(descriptor.OCIArtifactDigestV1, resource.Digest.NormalisationAlgorithm)
	r.Equal(sourceManifest.Encoded(), resource.Digest.Value)
	rawAccess := &runtime.Raw{}
	r.NoError(helmaccess.Scheme.Convert(resource.Access, rawAccess))
	resource.Access = rawAccess

	componentName, componentVersion := "ocm.software/helm-oci-copy-test", "1.0.0"
	sourceCTFPath := t.TempDir()
	sourceRepo := createCTFRepository(t, sourceCTFPath)
	r.NoError(sourceRepo.AddComponentVersion(ctx, &descriptor.Descriptor{
		Meta: descriptor.Meta{Version: "v2"},
		Component: descriptor.Component{
			ComponentMeta: descriptor.ComponentMeta{ObjectMeta: descriptor.ObjectMeta{Name: componentName, Version: componentVersion}},
			Provider:      descriptor.Provider{Name: "test-provider"},
			Resources:     []descriptor.Resource{*resource},
		},
	}))

	targetCTFPath := t.TempDir()
	tgd, err := transfer.BuildGraphDefinition(ctx,
		&transferv1alpha1.Config{},
		[]transferv1alpha1.UploaderConfig{&transferv1alpha1.LocalBlobUploaderConfig{}},
		transfer.Mapping{
			Components: []transfer.ComponentID{{Component: componentName, Version: componentVersion}},
			Target: &ctfrepospec.Repository{
				Type:       runtime.Type{Name: ctfrepospec.Type, Version: ctfrepospec.Version},
				FilePath:   targetCTFPath,
				AccessMode: "readwrite|create",
			},
			Resolver: transfer.NewRepositoryResolver(sourceRepo, &ctfrepospec.Repository{
				Type:     runtime.Type{Name: ctfrepospec.Type, Version: ctfrepospec.Version},
				FilePath: sourceCTFPath,
			}),
		},
	)
	r.NoError(err)

	repoProvider := provider.NewComponentVersionRepositoryProvider(provider.WithTempDir(t.TempDir()), provider.WithHTTPConfig(plainHTTPConfig()))
	b := transfer.NewDefaultBuilder(repoProvider, helmresource.NewResourceRepository(nil), credResolver, transfer.WithHTTPConfig(plainHTTPConfig()))
	graph, err := b.BuildAndCheck(tgd)
	r.NoError(err)
	r.NoError(graph.Process(ctx))

	targetRepo := createCTFRepository(t, targetCTFPath)
	got, err := targetRepo.GetComponentVersion(ctx, componentName, componentVersion)
	r.NoError(err)
	r.Len(got.Component.Resources, 1)
	gotResource := got.Component.Resources[0]
	r.Equal(resource.Digest, gotResource.Digest, "the recorded digest is kept")
	r.Equal(descriptorv2.LocalBlobAccessType, gotResource.Access.GetType().Name)
	for _, l := range gotResource.Labels {
		r.NotEqual(helmaccessv1.LabelOCICreated, l.Name, "a copied oci:// chart gets no creation date label")
	}

	stored, _, err := targetRepo.GetLocalResource(ctx, componentName, componentVersion, gotResource.ToIdentity())
	r.NoError(err)
	store, err := tar.ReadOCILayout(ctx, stored)
	r.NoError(err)
	t.Cleanup(func() { _ = store.Close() })
	roots := store.MainArtifacts(ctx)
	r.Len(roots, 1)
	r.Equal(sourceManifest, roots[0].Digest)
	r.NoError(integrity.VerifyOCIArtifact(ctx, gotResource.Digest, roots[0].Digest))
}
