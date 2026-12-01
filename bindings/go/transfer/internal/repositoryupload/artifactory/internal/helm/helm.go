// Package helm uploads charts into Artifactory Helm repositories.
package helm

import (
	"context"

	"github.com/opencontainers/go-digest"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/transfer/internal/repositoryupload"
	"ocm.software/open-component-model/bindings/go/transfer/internal/repositoryupload/artifactory/internal/api"
	"ocm.software/open-component-model/bindings/go/transfer/internal/repositoryupload/chart"
	"ocm.software/open-component-model/bindings/go/transfer/internal/repositoryupload/client"
)

// Store deploys the chart to its file and publishes the chart name and version Artifactory
// records as properties when it indexes the chart. The .prov of the chart is deployed to prov.
type Store struct {
	*api.File
	prov    *api.File
	helmURL string
}

var (
	_ repositoryupload.Store           = (*Store)(nil)
	_ repositoryupload.ProvenanceStore = (*Store)(nil)
)

// New returns the store deploying the chart to file and its .prov to prov of the repository with
// Helm API helmURL.
func New(file, prov *api.File, helmURL string) *Store {
	return &Store{File: file, prov: prov, helmURL: helmURL}
}

// PutProvenance deploys prov unless its file already holds it. The file has the owner
// properties of the chart, so it is never deployed over a file of another resource.
func (s *Store) PutProvenance(ctx context.Context, prov blob.ReadOnlyBlob, known digest.Digest) error {
	stored, err := s.prov.Stored(ctx, known)
	if err != nil || stored {
		return err
	}
	_, err = s.prov.Put(ctx, prov, provMediaType, known)
	return err
}

// provMediaType is the content type of a deployed .prov, an OpenPGP clear-signed message.
const provMediaType = "application/pgp-signature"

func (s *Store) Chart() bool { return true }

func (s *Store) Publish(ctx context.Context, _ digest.Digest, _ string) (runtime.Typed, error) {
	name, version, found, err := s.Package(ctx, "chart.name", "chart.version")
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, &repositoryupload.NotRecognizedError{Kind: "a helm chart", Reason: "artifactory recorded no chart name and version for " + client.RedactURL(s.URL())}
	}
	return chart.Access("artifactory", s.helmURL, name, version, client.RedactURL(s.URL()))
}
