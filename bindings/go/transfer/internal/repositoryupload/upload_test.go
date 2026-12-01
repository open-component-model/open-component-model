package repositoryupload

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	descriptorv2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/transfer/internal/repositoryupload/client"
	"ocm.software/open-component-model/bindings/go/transfer/internal/repositoryupload/uploadtest"
	uploadv1alpha1 "ocm.software/open-component-model/bindings/go/transfer/transformation/spec/v1alpha1"
)

func TestPoll(t *testing.T) {
	errTry := errors.New("try failed")
	tests := []struct {
		name      string
		doneAt    int // call that reports done; 0 never
		failAt    int // call that fails; 0 never
		cancel    bool
		wantDone  bool
		wantCalls int
		wantErr   error
	}{
		{name: "done on the third try", doneAt: 3, wantDone: true, wantCalls: 3},
		{name: "never done", wantCalls: PollAttempts},
		{name: "a failing try ends polling", failAt: 2, wantCalls: 2, wantErr: errTry},
		{name: "a cancelled context ends polling", cancel: true, wantCalls: 1, wantErr: context.Canceled},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			interval := time.Microsecond
			if tc.cancel {
				cancel()
				interval = time.Hour
			}
			calls := 0
			done, err := Poll(ctx, interval, func() (bool, error) {
				calls++
				if calls == tc.failAt {
					return false, errTry
				}
				return calls == tc.doneAt, nil
			})
			r.ErrorIs(err, tc.wantErr)
			r.Equal(tc.wantDone, done)
			r.Equal(tc.wantCalls, calls)
		})
	}
}

// chartOnlyBackend returns a chartOnlyStore for every upload.
type chartOnlyBackend struct{}

func (chartOnlyBackend) Name() string { return "stub" }

func (chartOnlyBackend) CredentialURLs(*uploadv1alpha1.RepositoryUploadSpec) (string, string, error) {
	return "https://repo.example.com/helm", "https://repo.example.com", nil
}

func (chartOnlyBackend) Store(context.Context, *client.Client, *uploadv1alpha1.RepositoryUploadSpec, *descriptor.Resource, time.Duration) (Store, error) {
	return chartOnlyStore{}, nil
}

// chartOnlyStore takes charts but is no ProvenanceStore, so it cannot store a .prov.
type chartOnlyStore struct{}

func (chartOnlyStore) Chart() bool { return true }

func (chartOnlyStore) URL() string {
	return "https://user:secret@repo.example.com/helm/mychart-0.1.0.tgz"
}

func (chartOnlyStore) Stored(context.Context, digest.Digest) (bool, error) { return false, nil }

func (chartOnlyStore) Put(_ context.Context, content blob.ReadOnlyBlob, _ string, _ digest.Digest) (digest.Digest, error) {
	rc, err := content.ReadCloser()
	if err != nil {
		return "", err
	}
	defer func() { _ = rc.Close() }()
	return digest.FromReader(rc)
}

func (chartOnlyStore) Discard(context.Context, digest.Digest) error { return nil }

func (chartOnlyStore) Publish(context.Context, digest.Digest, string) (runtime.Typed, error) {
	return FileAccess("https://repo.example.com/helm/mychart-0.1.0.tgz", "application/gzip"), nil
}

func TestUploadFailsForAChartStoreWithoutProvenance(t *testing.T) {
	r := require.New(t)
	chartTGZ, err := os.ReadFile("../../../helm/testdata/mychart-0.1.0.tgz")
	r.NoError(err)
	spec := &uploadv1alpha1.RepositoryUploadSpec{
		Resource: &descriptorv2.Resource{
			ElementMeta: descriptorv2.ElementMeta{Name: "mychart", Version: "0.1.0"},
			Type:        "helmChart",
			Relation:    descriptorv2.ExternalRelation,
			Access:      &runtime.Raw{Type: runtime.NewVersionedType("Wget", "v1"), Data: []byte(`{"type":"Wget/v1","url":"https://example.com/content"}`)},
		},
		ComponentVersion: &uploadv1alpha1.RepositoryUploadComponentVersion{Component: "ocm.software/test", Version: "1.0.0"},
		URL:              "https://repo.example.com",
		Repository:       "helm",
	}
	u := &Uploader{
		ResourceRepository: &uploadtest.StubResourceRepository{Content: uploadtest.HelmDownload(t, chartTGZ, []byte("provenance"))},
	}

	_, err = u.Upload(t.Context(), spec, chartOnlyBackend{})
	r.EqualError(err, "failed uploading the provenance file of resource name=mychart,version=0.1.0: the store at https://repo.example.com/helm/mychart-0.1.0.tgz cannot store a provenance file")
}
