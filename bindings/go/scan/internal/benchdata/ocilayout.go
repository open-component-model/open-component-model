package benchdata

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/json/v2"
	"fmt"
	"io"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"

	"ocm.software/open-component-model/bindings/go/oci/spec/layout"
	"ocm.software/open-component-model/bindings/go/runtime"
)

const (
	// mediaTypeInToto is the media type of an attestation layer.
	mediaTypeInToto = "application/vnd.in-toto+json"
	// predicateTypeSPDX is the predicate type of an SPDX attestation.
	predicateTypeSPDX = "https://spdx.dev/Document"
)

// layoutPlatforms are the platforms of a generated layout, in index order.
var layoutPlatforms = [...]ociImageSpecV1.Platform{
	{OS: "linux", Architecture: "amd64"},
	{OS: "linux", Architecture: "arm64"},
	{OS: "linux", Architecture: "arm", Variant: "v7"},
	{OS: "linux", Architecture: "ppc64le"},
	{OS: "linux", Architecture: "s390x"},
	{OS: "linux", Architecture: "riscv64"},
	{OS: "linux", Architecture: "386"},
	{OS: "linux", Architecture: "arm", Variant: "v6"},
}

// MaxPlatforms is the largest number of platforms OCILayout generates.
const MaxPlatforms = len(layoutPlatforms)

// Image is one image of a generated OCI layout.
type Image struct {
	// Platform is the platform of the image as "os/arch[/variant]".
	Platform string
	// Digest is the digest of the image manifest.
	Digest string
}

// Layout describes a generated OCI layout.
type Layout struct {
	// MediaType is the media type of the generated tar.
	MediaType string
	// Index is the digest of the image index that index.json refers to.
	Index string
	// Images are the images of that index, in index order.
	Images []Image
	// Attestations are the digests of the attestation manifests of that index.
	Attestations []string
}

// OCILayout writes an OCI image layout as an uncompressed tar to w, in the shape
// "docker buildx build --sbom=true -o type=oci" produces: index.json refers to one image
// index, which lists one image manifest per platform and one attestation manifest (an
// in-toto SPDX statement about the first image, platform unknown/unknown).
//
// Every image has one uncompressed tar layer of its own holding layerMiB MiB of
// pseudo-random bytes. Nothing but small documents is kept in memory.
func OCILayout(w io.Writer, platforms, layerMiB int) (Layout, error) {
	if platforms < 1 || platforms > MaxPlatforms {
		return Layout{}, fmt.Errorf("platforms must be between 1 and %d, got %d", MaxPlatforms, platforms)
	}
	if layerMiB < 0 {
		return Layout{}, fmt.Errorf("layerMiB must not be negative, got %d", layerMiB)
	}

	var (
		blobs  []blob
		index  = ociImageSpecV1.Index{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ociImageSpecV1.MediaTypeImageIndex}
		result = Layout{MediaType: layout.MediaTypeOCIImageLayoutTarV1}
	)
	for i := range platforms {
		platform := layoutPlatforms[i]

		// The layer is generated twice: now for its digest and size, later into the tar.
		hash, size := sha256.New(), counter(0)
		if err := writeLayer(io.MultiWriter(hash, &size), i, layerMiB); err != nil {
			return Layout{}, err
		}
		layer := ociImageSpecV1.Descriptor{
			MediaType: ociImageSpecV1.MediaTypeImageLayer,
			Digest:    digest.NewDigestFromBytes(digest.SHA256, hash.Sum(nil)),
			Size:      int64(size),
		}
		blobs = append(blobs, blob{descriptor: layer, layer: i, layerMiB: layerMiB})

		config, err := add(&blobs, ociImageSpecV1.MediaTypeImageConfig, ociImageSpecV1.Image{
			Platform: platform,
			RootFS:   ociImageSpecV1.RootFS{Type: "layers", DiffIDs: []digest.Digest{layer.Digest}},
		})
		if err != nil {
			return Layout{}, err
		}
		manifest, err := add(&blobs, ociImageSpecV1.MediaTypeImageManifest, ociImageSpecV1.Manifest{
			Versioned: specs.Versioned{SchemaVersion: 2},
			MediaType: ociImageSpecV1.MediaTypeImageManifest,
			Config:    config,
			Layers:    []ociImageSpecV1.Descriptor{layer},
		})
		if err != nil {
			return Layout{}, err
		}
		manifest.Platform = &platform
		index.Manifests = append(index.Manifests, manifest)
		result.Images = append(result.Images, Image{Platform: platformString(platform), Digest: manifest.Digest.String()})
	}

	attestation, err := addAttestation(&blobs, index.Manifests[0].Digest)
	if err != nil {
		return Layout{}, err
	}
	index.Manifests = append(index.Manifests, attestation)
	result.Attestations = []string{attestation.Digest.String()}

	nested, err := add(&blobs, ociImageSpecV1.MediaTypeImageIndex, index)
	if err != nil {
		return Layout{}, err
	}
	result.Index = nested.Digest.String()

	top, err := json.Marshal(ociImageSpecV1.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ociImageSpecV1.MediaTypeImageIndex,
		Manifests: []ociImageSpecV1.Descriptor{nested},
	}, runtime.JSONOptions)
	if err != nil {
		return Layout{}, err
	}

	tw := tar.NewWriter(w)
	if err := writeFile(tw, ociImageSpecV1.ImageLayoutFile, []byte(`{"imageLayoutVersion":"`+ociImageSpecV1.ImageLayoutVersion+`"}`)); err != nil {
		return Layout{}, err
	}
	if err := writeFile(tw, ociImageSpecV1.ImageIndexFile, top); err != nil {
		return Layout{}, err
	}
	for _, dir := range []string{"blobs/", "blobs/sha256/"} {
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: dir, Mode: 0o755, ModTime: time.Unix(0, 0)}); err != nil {
			return Layout{}, err
		}
	}
	for _, b := range blobs {
		name := "blobs/sha256/" + b.descriptor.Digest.Encoded()
		if b.data != nil {
			if err := writeFile(tw, name, b.data); err != nil {
				return Layout{}, err
			}
			continue
		}
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644, Size: b.descriptor.Size, ModTime: time.Unix(0, 0)}); err != nil {
			return Layout{}, err
		}
		if err := writeLayer(tw, b.layer, b.layerMiB); err != nil {
			return Layout{}, err
		}
	}
	if err := tw.Close(); err != nil {
		return Layout{}, err
	}
	return result, nil
}

// blob is a blob of a generated layout: a document held in data, or a layer that is
// generated when it is written.
type blob struct {
	descriptor ociImageSpecV1.Descriptor
	data       []byte
	layer      int
	layerMiB   int
}

// counter counts the bytes written to it.
type counter int64

func (c *counter) Write(p []byte) (int, error) {
	*c += counter(len(p))
	return len(p), nil
}

// add marshals document, adds it to blobs and returns its descriptor.
func add(blobs *[]blob, mediaType string, document any) (ociImageSpecV1.Descriptor, error) {
	data, err := json.Marshal(document, runtime.JSONOptions)
	if err != nil {
		return ociImageSpecV1.Descriptor{}, err
	}
	sum := sha256.Sum256(data)
	descriptor := ociImageSpecV1.Descriptor{
		MediaType: mediaType,
		Digest:    digest.NewDigestFromBytes(digest.SHA256, sum[:]),
		Size:      int64(len(data)),
	}
	*blobs = append(*blobs, blob{descriptor: descriptor, data: data})
	return descriptor, nil
}

// addAttestation adds an attestation manifest about the image manifest subject and
// returns its descriptor as an image index lists it.
func addAttestation(blobs *[]blob, subject digest.Digest) (ociImageSpecV1.Descriptor, error) {
	type digestSet struct {
		SHA256 string `json:"sha256"`
	}
	type statementSubject struct {
		Name   string    `json:"name"`
		Digest digestSet `json:"digest"`
	}
	type spdxPackage struct {
		SPDXID      string `json:"SPDXID"`
		Name        string `json:"name"`
		VersionInfo string `json:"versionInfo"`
	}
	type spdxDocument struct {
		SPDXVersion string        `json:"spdxVersion"`
		SPDXID      string        `json:"SPDXID"`
		Name        string        `json:"name"`
		Packages    []spdxPackage `json:"packages"`
	}
	statement, err := add(blobs, mediaTypeInToto, struct {
		Type          string             `json:"_type"`
		PredicateType string             `json:"predicateType"`
		Subject       []statementSubject `json:"subject"`
		Predicate     spdxDocument       `json:"predicate"`
	}{
		Type:          "https://in-toto.io/Statement/v0.1",
		PredicateType: predicateTypeSPDX,
		Subject:       []statementSubject{{Name: "benchdata", Digest: digestSet{SHA256: subject.Encoded()}}},
		Predicate: spdxDocument{
			SPDXVersion: "SPDX-2.3",
			SPDXID:      "SPDXRef-DOCUMENT",
			Name:        "benchdata",
			Packages:    []spdxPackage{{SPDXID: "SPDXRef-Package-0", Name: "package-0", VersionInfo: "1.0.0-r0"}},
		},
	})
	if err != nil {
		return ociImageSpecV1.Descriptor{}, err
	}
	statement.Annotations = map[string]string{"in-toto.io/predicate-type": predicateTypeSPDX}

	unknown := ociImageSpecV1.Platform{OS: "unknown", Architecture: "unknown"}
	config, err := add(blobs, ociImageSpecV1.MediaTypeImageConfig, ociImageSpecV1.Image{
		Platform: unknown,
		RootFS:   ociImageSpecV1.RootFS{Type: "layers", DiffIDs: []digest.Digest{statement.Digest}},
	})
	if err != nil {
		return ociImageSpecV1.Descriptor{}, err
	}
	manifest, err := add(blobs, ociImageSpecV1.MediaTypeImageManifest, ociImageSpecV1.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ociImageSpecV1.MediaTypeImageManifest,
		Config:    config,
		Layers:    []ociImageSpecV1.Descriptor{statement},
	})
	if err != nil {
		return ociImageSpecV1.Descriptor{}, err
	}
	manifest.Platform = &unknown
	manifest.Annotations = map[string]string{
		"vnd.docker.reference.type":   "attestation-manifest",
		"vnd.docker.reference.digest": subject.String(),
	}
	return manifest, nil
}

// writeLayer writes the layer of the platform with the given index: a tar holding a small
// text file and layerMiB MiB of pseudo-random bytes. It writes the same bytes every time.
func writeLayer(w io.Writer, platform, layerMiB int) error {
	tw := tar.NewWriter(w)
	release := "ID=benchdata\nVERSION_ID=" + platformString(layoutPlatforms[platform]) + "\n"
	if err := writeFile(tw, "etc/os-release", []byte(release)); err != nil {
		return err
	}
	if layerMiB > 0 {
		size := int64(layerMiB) << 20
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "data.bin", Mode: 0o644, Size: size, ModTime: time.Unix(0, 0)}); err != nil {
			return err
		}
		// Every platform gets a sequence of its own, so that no two layers are equal.
		rng := newPRNG(seed)
		for range platform {
			rng.state = rng.next()
		}
		if _, err := io.CopyN(tw, rng, size); err != nil {
			return err
		}
	}
	return tw.Close()
}

func writeFile(tw *tar.Writer, name string, data []byte) error {
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644, Size: int64(len(data)), ModTime: time.Unix(0, 0)}); err != nil {
		return err
	}
	_, err := tw.Write(data)
	return err
}

func platformString(p ociImageSpecV1.Platform) string {
	s := p.OS + "/" + p.Architecture
	if p.Variant != "" {
		s += "/" + p.Variant
	}
	return s
}
