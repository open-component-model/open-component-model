package ocilayout

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/opencontainers/go-digest"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
)

// Layer is one layer of an image of an unpacked OCI layout.
type Layer struct {
	// Digest is the digest of the layer blob as the manifest names it, "<alg>:<hex>".
	Digest string
	// MediaType is the media type of the layer as the manifest names it.
	MediaType string
	// Size is the size of the layer blob in bytes as the manifest names it.
	Size int64
	// Path is the file of the layer blob inside the layout: absolute when the directory
	// of the layout is given as an absolute path.
	Path string
}

// Layers returns the layers of an image of the layout unpacked at dir, in the order of
// its manifest. manifest is the digest of the image manifest, as [Image] carries it.
//
// The layers are what the manifest lists; its configuration is none of them. Images
// that share a layer name it by the same digest, and it is one file in the layout. A
// driver that reads the files of an image, instead of handing the layout to a tool,
// unpacks each layer with [Extract]: every layer by itself, so that a file a later layer
// removes is still found in the layer that ships it.
//
// A manifest that is not in the layout, a manifest that names no layers and a layer
// whose blob is not in the layout are errors.
func Layers(dir, manifest string) (layers []Layer, err error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open oci layout: %w", err)
	}
	defer func() { err = errors.Join(err, root.Close()) }()

	var document ociImageSpecV1.Manifest
	if err := readBlob(root, digest.Digest(manifest), &document); err != nil {
		return nil, fmt.Errorf("read image manifest %s of oci layout: %w", manifest, err)
	}
	if len(document.Layers) == 0 {
		return nil, fmt.Errorf("image manifest %s names no layers", manifest)
	}
	layers = make([]Layer, 0, len(document.Layers))
	for _, layer := range document.Layers {
		file, err := blobFile(layer.Digest)
		if err != nil {
			return nil, fmt.Errorf("layer of image manifest %s: %w", manifest, err)
		}
		if _, err := root.Stat(file); err != nil {
			return nil, fmt.Errorf("layer %s of image manifest %s is not in the oci layout: %w", layer.Digest, manifest, err)
		}
		layers = append(layers, Layer{
			Digest:    layer.Digest.String(),
			MediaType: layer.MediaType,
			Size:      layer.Size,
			Path:      filepath.Join(dir, file),
		})
	}
	return layers, nil
}
