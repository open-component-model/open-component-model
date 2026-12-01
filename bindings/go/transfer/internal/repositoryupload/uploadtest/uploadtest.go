// Package uploadtest provides test doubles for the repository uploader tests.
package uploadtest

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/blob/inmemory"
	"ocm.software/open-component-model/bindings/go/credentials"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	descriptorv2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	helmaccessv1 "ocm.software/open-component-model/bindings/go/helm/spec/access/v1"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/runtime"
)

var (
	_ repository.ResourceRepository                 = (*StubResourceRepository)(nil)
	_ repository.ComponentVersionRepository         = (*StubComponentVersionRepository)(nil)
	_ repository.ComponentVersionRepositoryProvider = (*StubRepositoryProvider)(nil)
	_ credentials.Resolver                          = StubCredentials(nil)
)

// StubResourceRepository downloads every resource as Content with MediaType and derives no source
// credential identity. Its other methods are not implemented and panic.
type StubResourceRepository struct {
	repository.ResourceRepository
	Content   []byte
	MediaType string
}

func (s *StubResourceRepository) GetResourceCredentialConsumerIdentity(context.Context, *descriptor.Resource) (runtime.Identity, error) {
	return nil, nil
}

func (s *StubResourceRepository) DownloadResource(context.Context, *descriptor.Resource, runtime.Typed) (blob.ReadOnlyBlob, error) {
	return inmemory.New(bytes.NewReader(s.Content), inmemory.WithSize(int64(len(s.Content))), inmemory.WithMediaType(s.MediaType)), nil
}

// StubCredentials resolves the credentials of a consumer identity by its type attribute.
type StubCredentials map[string]runtime.Typed

func (c StubCredentials) Resolve(_ context.Context, id runtime.Identity) (runtime.Typed, error) {
	if cred, ok := c[id["type"]]; ok {
		return cred, nil
	}
	return nil, credentials.ErrNotFound
}

// StubComponentVersionRepository serves Content as every local resource and records the last
// request in Component, Version and Identity. Its other methods are not implemented and panic.
type StubComponentVersionRepository struct {
	repository.ComponentVersionRepository
	Content            []byte
	Component, Version string
	Identity           runtime.Identity
}

func (s *StubComponentVersionRepository) GetLocalResource(_ context.Context, component, version string, identity runtime.Identity) (blob.ReadOnlyBlob, *descriptor.Resource, error) {
	s.Component, s.Version, s.Identity = component, version, identity
	return inmemory.New(bytes.NewReader(s.Content), inmemory.WithSize(int64(len(s.Content)))), nil, nil
}

// StubRepositoryProvider returns Repository for every repository specification and derives no
// credential consumer identity. Its other methods are not implemented and panic.
type StubRepositoryProvider struct {
	repository.ComponentVersionRepositoryProvider
	Repository repository.ComponentVersionRepository
}

func (p *StubRepositoryProvider) GetComponentVersionRepositoryCredentialConsumerIdentity(context.Context, runtime.Typed) (runtime.Identity, error) {
	return nil, errors.New("no credential consumer identity")
}

func (p *StubRepositoryProvider) GetComponentVersionRepository(context.Context, runtime.Typed, runtime.Typed) (repository.ComponentVersionRepository, error) {
	return p.Repository, nil
}

// OCICreated is the creation date the OCI digest of a [HelmHTTPSource] is built with.
const OCICreated = `"2026-11-30T22:15:04Z"`

// HelmHTTPSource makes the resource a chart in an HTTP Helm repository with a digest of
// normalisation and value and the helmv1.LabelOCICreated label of [OCICreatedLabels].
func HelmHTTPSource(normalisation, value string) func(*descriptorv2.Resource) {
	return func(res *descriptorv2.Resource) {
		res.Access = &runtime.Raw{
			Type: runtime.NewVersionedType(helmaccessv1.Type, helmaccessv1.Version),
			Data: []byte(`{"type":"Helm/v1","helmRepository":"https://charts.example.com","helmChart":"mychart:0.1.0"}`),
		}
		res.Digest = &descriptorv2.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: normalisation, Value: value}
		res.Labels = OCICreatedLabels()
	}
}

// OCICreatedLabels returns the labels of a [HelmHTTPSource].
func OCICreatedLabels() []descriptorv2.Label {
	return []descriptorv2.Label{{Name: helmaccessv1.LabelOCICreated, Value: []byte(OCICreated)}}
}

// HelmDownload returns the tar the helm resource repository downloads: chart as
// mychart-0.1.0.tgz, followed by prov as mychart-0.1.0.tgz.prov.
func HelmDownload(t *testing.T, chart, prov []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, f := range []struct {
		name string
		data []byte
	}{{"mychart-0.1.0.tgz", chart}, {"mychart-0.1.0.tgz.prov", prov}} {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: f.name, Size: int64(len(f.data)), Mode: 0o644, Typeflag: tar.TypeReg}))
		_, err := tw.Write(f.data)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	return buf.Bytes()
}
