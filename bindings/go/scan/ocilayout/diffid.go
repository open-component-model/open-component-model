package ocilayout

import (
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/opencontainers/go-digest"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"

	"ocm.software/open-component-model/bindings/go/blob"
)

// ErrUnknownCompression is matched by the error of [VerifyDiffID] for a layer that is
// compressed in a way this package does not unpack (zstd): whether it has its diff ID
// cannot be said.
var ErrUnknownCompression = errors.New("the layer is compressed in a way that is not unpacked here")

// LayerID is a layer of an image as its manifest and its image config name it.
type LayerID struct {
	// Descriptor is the descriptor of the layer blob in the manifest: its digest is
	// that of the layer as it is stored and transferred, usually compressed.
	Descriptor ociImageSpecV1.Descriptor
	// DiffID is the digest of the layer unpacked, the tar itself, as the image config
	// names it ("rootfs.diff_ids"). Tools that keep what they know about a layer keep it
	// under this digest.
	DiffID digest.Digest
}

// LayerIDs returns the layers of an image of the layout at dir, in the order of its
// manifest, each with the diff ID its image config names for it. manifest is the
// digest of the image manifest, as [Image] carries it. The manifest and the config are
// read from the layout; the layers need not be in it.
//
// An image whose config names another number of diff IDs than its manifest names
// layers is an error, as is a diff ID that is no digest.
func LayerIDs(dir, manifest string) (layers []LayerID, err error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open oci layout: %w", err)
	}
	defer func() { err = errors.Join(err, root.Close()) }()

	var document ociImageSpecV1.Manifest
	if err := readBlob(root, digest.Digest(manifest), &document); err != nil {
		return nil, fmt.Errorf("read image manifest %s of oci layout: %w", manifest, err)
	}
	var config ociImageSpecV1.Image
	if err := readBlob(root, document.Config.Digest, &config); err != nil {
		return nil, fmt.Errorf("read image config of manifest %s: %w", manifest, err)
	}
	if len(config.RootFS.DiffIDs) != len(document.Layers) {
		return nil, fmt.Errorf("image manifest %s names %d layers, its config %d diff ids", manifest, len(document.Layers), len(config.RootFS.DiffIDs))
	}
	layers = make([]LayerID, 0, len(document.Layers))
	for i, layer := range document.Layers {
		diffID := config.RootFS.DiffIDs[i]
		if err := diffID.Validate(); err != nil {
			return nil, fmt.Errorf("config of image manifest %s names diff id %q: %w", manifest, diffID, err)
		}
		if err := layer.Digest.Validate(); err != nil {
			return nil, fmt.Errorf("image manifest %s names digest %q: %w", manifest, layer.Digest, err)
		}
		layers = append(layers, LayerID{Descriptor: layer, DiffID: diffID})
	}
	return layers, nil
}

// VerifyDiffID checks that a layer of the layout at dir, unpacked, has the diff ID its
// image config names for it: it reads the layer blob once, through gzip when it is
// gzip-compressed, and compares the digest of what comes out.
//
// A layer with another diff ID fails with a [*MismatchError]. It matters to a tool that
// keeps what it knows about a layer under its diff ID: an image whose config names the
// diff ID of somebody else's layer for content of its own would otherwise have that
// tool remember the wrong things about the other layer. The error matches
// [ErrUnknownCompression] for a layer this package does not unpack, and nothing is
// said about its diff ID then.
func VerifyDiffID(ctx context.Context, dir string, layer LayerID) (err error) {
	file, err := blobFile(layer.Descriptor.Digest)
	if err != nil {
		return fmt.Errorf("verify layer: %w", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("open oci layout: %w", err)
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	source, err := root.Open(file)
	if err != nil {
		return fmt.Errorf("verify layer %s: %w", layer.Descriptor.Digest, err)
	}
	defer func() { err = errors.Join(err, source.Close()) }()

	buffered := bufio.NewReaderSize(contextReader{ctx: ctx, reader: source}, blob.DefaultArchiveBlobBufferSize)
	var content io.Reader = buffered
	switch magic, _ := buffered.Peek(4); {
	case len(magic) >= 2 && magic[0] == 0x1f && magic[1] == 0x8b:
		unzipped, err := gzip.NewReader(buffered)
		if err != nil {
			return fmt.Errorf("verify layer %s: %w", layer.Descriptor.Digest, err)
		}
		defer func() { err = errors.Join(err, unzipped.Close()) }()
		content = unzipped
	case len(magic) == 4 && magic[0] == 0x28 && magic[1] == 0xb5 && magic[2] == 0x2f && magic[3] == 0xfd:
		return fmt.Errorf("%w: layer %s is zstd-compressed", ErrUnknownCompression, layer.Descriptor.Digest)
	}
	digester := layer.DiffID.Algorithm().Digester()
	read, err := io.Copy(digester.Hash(), content)
	if err != nil {
		return fmt.Errorf("verify layer %s: %w", layer.Descriptor.Digest, err)
	}
	if got := digester.Digest(); got != layer.DiffID {
		return &MismatchError{Digest: layer.DiffID.String(), Got: got.String(), GotSize: read}
	}
	return nil
}
