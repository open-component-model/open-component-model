package ocilayout

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// MaxDocumentSize is the largest index, manifest or config document this package reads
// from a layout, and with it the largest a [Writer] is to be given as one. Registries
// accept manifests of 4 MiB.
const MaxDocumentSize = maxDocumentSize

// MismatchError is the error of [Writer.WriteBlob] for content that is not what its
// descriptor names: it has another digest or another size. Nothing of it is kept.
type MismatchError struct {
	// Digest is the digest the descriptor names, Got the digest of the content; Got
	// is empty when the content ended early or went on beyond its size.
	Digest, Got string
	// Size is the size the descriptor names, GotSize how much content there was, as
	// far as it was read.
	Size, GotSize int64
}

func (e *MismatchError) Error() string {
	if e.Got == "" {
		return fmt.Sprintf("content named %s is not %d bytes long (read %d)", e.Digest, e.Size, e.GotSize)
	}
	return fmt.Sprintf("content named %s has digest %s", e.Digest, e.Got)
}

// Writer writes an OCI image layout into a directory, blob by blob: the form [Extract]
// unpacks a layout to, made of content that arrives piece by piece, for example from a
// registry. What it has written is read with [Images] and [Layers], narrowed with
// [Select] and handed to tools like an unpacked layout.
//
// A Writer is not safe for concurrent use.
type Writer struct {
	dir  string
	root *os.Root
}

// Create starts a layout in the directory dir, which is created when missing.
func Create(dir string) (_ *Writer, err error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("create oci layout: %w", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("create oci layout: %w", err)
	}
	defer func() {
		if err != nil {
			_ = root.Close()
		}
	}()
	marker, err := json.Marshal(ociImageSpecV1.ImageLayout{Version: ociImageSpecV1.ImageLayoutVersion}, runtime.JSONOptions)
	if err != nil {
		return nil, fmt.Errorf("create oci layout: %w", err)
	}
	if err := root.WriteFile(ociImageSpecV1.ImageLayoutFile, marker, 0o644); err != nil {
		return nil, fmt.Errorf("create oci layout: %w", err)
	}
	return &Writer{dir: dir, root: root}, nil
}

// Close releases the directory. The layout stays.
func (w *Writer) Close() error {
	return w.root.Close()
}

// Has reports whether the layout holds the blob with the given digest.
func (w *Writer) Has(d digest.Digest) bool {
	file, err := blobFile(d)
	if err != nil {
		return false
	}
	_, err = w.root.Stat(file)
	return err == nil
}

// WriteBlob stores content as the blob desc names. The content is read up to the size
// of desc and checked while it is written: content with another digest, shorter or
// longer than desc says fails with a [*MismatchError], and nothing of it stays in the
// layout. A blob the layout holds already is not written again; content is not read
// then.
func (w *Writer) WriteBlob(desc ociImageSpecV1.Descriptor, content io.Reader) (err error) {
	file, err := blobFile(desc.Digest)
	if err != nil {
		return fmt.Errorf("write blob: %w", err)
	}
	if w.Has(desc.Digest) {
		return nil
	}
	if err := w.root.MkdirAll(filepath.Dir(file), 0o750); err != nil {
		return fmt.Errorf("write blob %s: %w", desc.Digest, err)
	}
	partial := file + ".partial"
	out, err := w.root.OpenFile(partial, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("write blob %s: %w", desc.Digest, err)
	}
	defer func() {
		if err != nil {
			_ = w.root.Remove(partial)
		}
	}()

	digester := desc.Digest.Algorithm().Digester()
	// One byte more than the descriptor names is asked for: content that goes on is
	// not what the descriptor names, however its beginning hashes.
	written, err := blob.CopyReader(io.MultiWriter(out, digester.Hash()), io.LimitReader(content, desc.Size+1))
	if err = errors.Join(err, out.Close()); err != nil {
		return fmt.Errorf("write blob %s: %w", desc.Digest, err)
	}
	switch got := digester.Digest(); {
	case written != desc.Size:
		return &MismatchError{Digest: desc.Digest.String(), Size: desc.Size, GotSize: written}
	case got != desc.Digest:
		return &MismatchError{Digest: desc.Digest.String(), Got: got.String(), Size: desc.Size, GotSize: written}
	}
	if err := w.root.Rename(partial, file); err != nil {
		return fmt.Errorf("write blob %s: %w", desc.Digest, err)
	}
	return nil
}

// Document reads a blob of the layout that is a JSON document, an index, a manifest or
// an image config, into document.
func (w *Writer) Document(d digest.Digest, document any) error {
	return readBlob(w.root, d, document)
}

// SetRoot makes desc what the layout is about: index.json lists it and nothing else.
// desc names an image index or an image manifest the layout holds.
func (w *Writer) SetRoot(desc ociImageSpecV1.Descriptor) error {
	if !w.Has(desc.Digest) {
		return fmt.Errorf("set root of oci layout: %s is not in the layout", desc.Digest)
	}
	data, err := json.Marshal(ociImageSpecV1.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ociImageSpecV1.MediaTypeImageIndex,
		Manifests: []ociImageSpecV1.Descriptor{desc},
	}, runtime.JSONOptions)
	if err != nil {
		return fmt.Errorf("set root of oci layout: %w", err)
	}
	if err := w.root.WriteFile(ociImageSpecV1.ImageIndexFile, data, 0o644); err != nil {
		return fmt.Errorf("set root of oci layout: %w", err)
	}
	return nil
}

// IsIndex reports whether a descriptor names an image index, in the OCI or the Docker
// form.
func IsIndex(d ociImageSpecV1.Descriptor) bool {
	return isIndex(d)
}

// IsAttestation reports whether an entry of an image index is an attestation manifest
// rather than an image: buildkit lists them beside the images they attest.
func IsAttestation(d ociImageSpecV1.Descriptor) bool {
	return isAttestation(d)
}
