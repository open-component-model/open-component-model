package ocilayout

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/content"

	ocitar "ocm.software/open-component-model/bindings/go/oci/tar"
	"ocm.software/open-component-model/bindings/go/repository"
	"ocm.software/open-component-model/bindings/go/runtime"
)

const (
	// maxDocumentSize bounds the index, manifest and config documents read from a layout.
	// Registries accept manifests of 4 MiB.
	maxDocumentSize = 16 << 20

	// mediaTypeDockerManifestList is the Docker form of an image index.
	mediaTypeDockerManifestList = "application/vnd.docker.distribution.manifest.list.v2+json"

	// Buildkit lists an attestation manifest in the image index, with the platform
	// unknown/unknown and this annotation.
	annotationReferenceType = "vnd.docker.reference.type"
	attestationManifest     = "attestation-manifest"
	unknownPlatform         = "unknown"

	selectedIndexFile = ociImageSpecV1.ImageIndexFile + ".selected"
)

// Image is one image of an OCI image layout.
type Image struct {
	// Platform is the platform of the image as "os/arch[/variant]": that of its
	// descriptor, else that of its image config, else "".
	Platform string
	// Digest is the digest of the image manifest.
	Digest string
	// Descriptor is the descriptor of the image manifest as the layout lists it.
	Descriptor ociImageSpecV1.Descriptor
}

// Images returns the images of the layout extracted to dir, sorted by platform.
//
// index.json names what the layout is about: one artifact, chosen as the oci binding
// chooses it when index.json lists more than one entry (an entry per tag of the same
// artifact, an index together with its children). When that artifact is an image
// index, as for a multi-platform image, its entries are the images; otherwise the
// entries of index.json are. Attestation manifests are not images. An image whose
// manifest is not in the layout is an error, as is a layout without an image.
func Images(dir string) (images []Image, err error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open oci layout: %w", err)
	}
	defer func() { err = errors.Join(err, root.Close()) }()

	var index ociImageSpecV1.Index
	if err := readDocument(root, ociImageSpecV1.ImageIndexFile, &index); err != nil {
		return nil, fmt.Errorf("read oci layout: %w", err)
	}
	entries := topLevel(root, index.Manifests)
	if len(entries) == 1 && isIndex(entries[0]) {
		var nested ociImageSpecV1.Index
		if err := readBlob(root, entries[0].Digest, &nested); err != nil {
			return nil, fmt.Errorf("read image index of oci layout: %w", err)
		}
		entries = nested.Manifests
	}

	for _, entry := range entries {
		if isAttestation(entry) {
			continue
		}
		if isIndex(entry) {
			return nil, fmt.Errorf("oci layout lists image index %s beside other entries: what to scan is ambiguous", entry.Digest)
		}
		file, err := blobFile(entry.Digest)
		if err != nil {
			return nil, fmt.Errorf("read oci layout: %w", err)
		}
		if _, err := root.Stat(file); err != nil {
			return nil, fmt.Errorf("image manifest %s is not in the oci layout: %w", entry.Digest, err)
		}
		images = append(images, Image{Platform: platform(root, entry), Digest: entry.Digest.String(), Descriptor: entry})
	}
	if len(images) == 0 {
		return nil, errors.New("oci layout contains no image manifest")
	}
	slices.SortStableFunc(images, func(a, b Image) int { return cmp.Compare(a.Platform, b.Platform) })
	return images, nil
}

// Select narrows the layout in dir to img: index.json becomes an image index that
// lists only img's descriptor. All blobs stay in place, so another image can be
// selected afterwards; [Images] then only returns the selected one.
func Select(dir string, img Image) (err error) {
	data, err := json.Marshal(ociImageSpecV1.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ociImageSpecV1.MediaTypeImageIndex,
		Manifests: []ociImageSpecV1.Descriptor{img.Descriptor},
	}, runtime.JSONOptions)
	if err != nil {
		return fmt.Errorf("select image %s: %w", img.Digest, err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("select image %s: %w", img.Digest, err)
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	// A tool that fails half way must not have read half an index.
	if err := root.WriteFile(selectedIndexFile, data, 0o644); err != nil {
		return fmt.Errorf("select image %s: %w", img.Digest, err)
	}
	if err := root.Rename(selectedIndexFile, ociImageSpecV1.ImageIndexFile); err != nil {
		return fmt.Errorf("select image %s: %w", img.Digest, err)
	}
	return nil
}

// topLevel returns the entries of index.json the layout is about.
func topLevel(root *os.Root, entries []ociImageSpecV1.Descriptor) []ociImageSpecV1.Descriptor {
	// index.json lists an artifact once per name it was tagged with.
	seen := make(map[digest.Digest]struct{}, len(entries))
	distinct := make([]ociImageSpecV1.Descriptor, 0, len(entries))
	for _, entry := range entries {
		if _, ok := seen[entry.Digest]; !ok {
			seen[entry.Digest] = struct{}{}
			distinct = append(distinct, entry)
		}
	}
	if len(distinct) < 2 {
		return distinct
	}
	fetcher := content.FetcherFunc(func(_ context.Context, target ociImageSpecV1.Descriptor) (io.ReadCloser, error) {
		file, err := blobFile(target.Digest)
		if err != nil {
			return nil, err
		}
		return root.Open(file)
	})
	return ocitar.TopLevelArtifacts(context.Background(), fetcher, distinct)
}

func isIndex(d ociImageSpecV1.Descriptor) bool {
	return d.MediaType == ociImageSpecV1.MediaTypeImageIndex || d.MediaType == mediaTypeDockerManifestList
}

func isAttestation(d ociImageSpecV1.Descriptor) bool {
	if d.Annotations[annotationReferenceType] == attestationManifest {
		return true
	}
	return d.Platform != nil && d.Platform.OS == unknownPlatform && d.Platform.Architecture == unknownPlatform
}

// platform returns the platform of the image manifest d: its descriptor's, else its
// image config's, else "".
func platform(root *os.Root, d ociImageSpecV1.Descriptor) string {
	if d.Platform != nil && (d.Platform.OS != "" || d.Platform.Architecture != "") {
		return platformString(*d.Platform)
	}
	var manifest ociImageSpecV1.Manifest
	if err := readBlob(root, d.Digest, &manifest); err != nil {
		return ""
	}
	var config ociImageSpecV1.Image
	if err := readBlob(root, manifest.Config.Digest, &config); err != nil {
		return ""
	}
	return platformString(config.Platform)
}

func platformString(p ociImageSpecV1.Platform) string {
	return repository.Platform{OS: p.OS, Architecture: p.Architecture, Variant: p.Variant}.String()
}

// blobFile returns the path of a blob in a layout. The digest comes from a document of
// the layout and is validated: it becomes part of a path.
func blobFile(d digest.Digest) (string, error) {
	if err := d.Validate(); err != nil {
		return "", fmt.Errorf("digest %q: %w", d, err)
	}
	return filepath.Join(ociImageSpecV1.ImageBlobsDir, d.Algorithm().String(), d.Encoded()), nil
}

func readBlob(root *os.Root, d digest.Digest, document any) error {
	file, err := blobFile(d)
	if err != nil {
		return err
	}
	return readDocument(root, file, document)
}

func readDocument(root *os.Root, name string, document any) (err error) {
	file, err := root.Open(name)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	data, err := io.ReadAll(io.LimitReader(file, maxDocumentSize+1))
	if err != nil {
		return err
	}
	if len(data) > maxDocumentSize {
		return fmt.Errorf("%s is larger than %d bytes", name, maxDocumentSize)
	}
	if err := json.Unmarshal(data, document); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}
