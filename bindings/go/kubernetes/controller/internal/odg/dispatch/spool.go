package dispatch

import (
	"context"
	"errors"
	"fmt"
	"os"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/blob/filesystem"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/scan"
)

// spool is a scan source that keeps what it downloads in files below a directory of the
// process instead of in memory: the content of an artifact is held on disk while the
// scanner works on it, which may take minutes, and is read from there for the upload.
//
// It belongs to the work on one task and is not used concurrently. remove deletes what
// it wrote.
type spool struct {
	source scan.Source
	// root is the temporary directory of the process.
	root string
	// dir is the directory of this spool below root, created with the first download.
	dir string
}

var _ scan.Source = (*spool)(nil)

// Download downloads the content of a resource into a file and returns the file.
func (s *spool) Download(ctx context.Context, res *descriptor.Resource) (blob.ReadOnlyBlob, error) {
	content, err := s.source.Download(ctx, res)
	if err != nil {
		return nil, err
	}
	if content == nil {
		return nil, nil
	}
	if s.dir == "" {
		if s.dir, err = os.MkdirTemp(s.root, "task-"); err != nil {
			return nil, fmt.Errorf("spooling the content of resource %q: %w", res.Name, err)
		}
	}
	file, err := os.CreateTemp(s.dir, "content-")
	if err != nil {
		return nil, fmt.Errorf("spooling the content of resource %q: %w", res.Name, err)
	}
	reader, err := content.ReadCloser()
	if err == nil {
		_, err = blob.CopyReader(file, reader)
		err = errors.Join(err, reader.Close())
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return nil, fmt.Errorf("spooling the content of resource %q: %w", res.Name, err)
	}
	spooled, err := filesystem.GetBlobFromOSPath(file.Name())
	if err != nil {
		return nil, fmt.Errorf("spooling the content of resource %q: %w", res.Name, err)
	}
	if aware, ok := content.(blob.MediaTypeAware); ok {
		if mediaType, known := aware.MediaType(); known {
			spooled.SetMediaType(mediaType)
		}
	}
	return spooled, nil
}

// SBOMs returns the SBOMs of the source: documents, which are small and stay in memory.
func (s *spool) SBOMs(ctx context.Context, res *descriptor.Resource) ([]repository.SBOM, error) {
	return s.source.SBOMs(ctx, res)
}

// remove deletes what was spooled.
func (s *spool) remove() {
	if s.dir != "" {
		_ = os.RemoveAll(s.dir)
		s.dir = ""
	}
}
