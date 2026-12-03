package bdba

import (
	"archive/tar"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/oras-project/oras-go/v3/content/oci"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/ocilayout"
)

// unit is one thing BDBA keeps as a product: one image of an OCI layout, an archive or
// a file, or, for an sbom target, the product an earlier scan made of one of those.
type unit struct {
	// platform is the platform of an image or of an SBOM document as
	// "os/arch[/variant]", "" when there is none.
	platform string
	// digest is the manifest digest of an image, "" for every other unit.
	digest string
	// content opens what BDBA is given for the unit, once per attempt to upload it. It
	// is nil for a unit of an sbom target: there is nothing to give.
	content func() (io.ReadCloser, error)
}

// units returns what BDBA keeps as products for a target, in the order results are
// reported in, and a function that removes what was laid out for them. cleanup is never
// nil and may be called more than once.
//
//   - sbom: one unit per part, in part order. The documents are not read.
//   - oci_layout: the layout unpacked once under the temporary directory; one unit per
//     image, sorted by platform, attestation manifests left out.
//   - archive, file: one unit, the content as it is.
func (s *Scanner) units(ctx context.Context, target scan.Target) (units []unit, cleanup func(), err error) {
	nothing := func() {}
	switch target.Kind {
	case scan.TargetKindSBOM:
		for _, part := range target.Parts {
			units = append(units, unit{platform: part.Platform})
		}
		return units, nothing, nil
	case scan.TargetKindOCILayout:
		return s.layoutUnits(ctx, target.Parts[0])
	default:
		part := target.Parts[0]
		return []unit{{platform: part.Platform, content: part.Content.ReadCloser}}, nothing, nil
	}
}

// layoutUnits unpacks an OCI layout and returns one unit per image.
//
// What BDBA is given for an image is what the former Open Delivery Gear gave it: a tar
// with the layers of the image as its members, in the order of the manifest, each
// under the name "<digest>.tar" and as it is in the registry, compressed or not. The
// config and the manifest are not part of it. BDBA unpacks archives within archives
// and so sees the file system of the image, layer by layer.
func (s *Scanner) layoutUnits(ctx context.Context, part scan.Part) (units []unit, cleanup func(), err error) {
	nothing := func() {}
	dir, err := os.MkdirTemp(s.tempDir, "bdba-layout-")
	if err != nil {
		return nil, nothing, fmt.Errorf("lay out oci layout: %w", err)
	}
	remove := func() { _ = os.RemoveAll(dir) }
	defer func() {
		if err != nil {
			remove()
			units, cleanup = nil, nothing
		}
	}()

	if err := ocilayout.Extract(ctx, part.Content, dir); err != nil {
		return nil, nil, fmt.Errorf("lay out oci layout: %w", err)
	}
	images, err := ocilayout.Images(dir)
	if err != nil {
		return nil, nil, fmt.Errorf("lay out oci layout: %w", err)
	}
	store, err := oci.NewFromFS(ctx, os.DirFS(dir))
	if err != nil {
		return nil, nil, fmt.Errorf("read oci layout: %w", err)
	}
	for _, image := range images {
		layers, err := layersOf(ctx, store, image.Descriptor)
		if err != nil {
			return nil, nil, fmt.Errorf("image %s%s: %w", image.Digest, onPlatform(image.Platform), err)
		}
		units = append(units, unit{
			platform: image.Platform,
			digest:   image.Digest,
			content: func() (io.ReadCloser, error) {
				return layerTar(ctx, store, layers), nil
			},
		})
	}
	return units, remove, nil
}

// layersOf returns the layers of an image, in the order of its manifest.
func layersOf(ctx context.Context, store content.Fetcher, image ociImageSpecV1.Descriptor) ([]ociImageSpecV1.Descriptor, error) {
	document, err := content.FetchAll(ctx, store, image)
	if err != nil {
		return nil, fmt.Errorf("read image manifest: %w", err)
	}
	var manifest ociImageSpecV1.Manifest
	if err := json.Unmarshal(document, &manifest); err != nil {
		return nil, fmt.Errorf("read image manifest: %w", err)
	}
	for _, layer := range manifest.Layers {
		if err := layer.Digest.Validate(); err != nil {
			return nil, fmt.Errorf("image manifest names a layer by the digest %q: %w", layer.Digest, err)
		}
		if layer.Size < 0 {
			return nil, fmt.Errorf("image manifest gives layer %s the size %d", layer.Digest, layer.Size)
		}
	}
	return manifest.Layers, nil
}

// layerSuffix ends the name of a layer in the tar BDBA is given.
const layerSuffix = ".tar"

// layerTar returns a tar stream with the given layers as its members. Nothing is kept
// in memory: the stream is written as it is read. Closing it ends the writing.
func layerTar(ctx context.Context, store content.Fetcher, layers []ociImageSpecV1.Descriptor) io.ReadCloser {
	reader, writer := io.Pipe()
	stream := &tarStream{reader: reader, written: make(chan struct{})}
	go func() {
		defer close(stream.written)
		archive := tar.NewWriter(writer)
		err := writeLayers(ctx, archive, store, layers)
		if err == nil {
			err = archive.Close()
		}
		// A nil error ends the stream for its reader.
		_ = writer.CloseWithError(err)
	}()
	return stream
}

func writeLayers(ctx context.Context, archive *tar.Writer, store content.Fetcher, layers []ociImageSpecV1.Descriptor) error {
	for _, layer := range layers {
		header := &tar.Header{
			Typeflag: tar.TypeReg,
			Name:     layer.Digest.String() + layerSuffix,
			Mode:     0o644,
			Size:     layer.Size,
		}
		if err := archive.WriteHeader(header); err != nil {
			return fmt.Errorf("layer %s: %w", layer.Digest, err)
		}
		if err := copyLayer(ctx, archive, store, layer); err != nil {
			return fmt.Errorf("layer %s: %w", layer.Digest, err)
		}
	}
	return nil
}

func copyLayer(ctx context.Context, archive io.Writer, store content.Fetcher, layer ociImageSpecV1.Descriptor) (err error) {
	blob, err := store.Fetch(ctx, layer)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, blob.Close()) }()
	// The tar writer refuses more bytes than the header named and, when the next
	// member begins, fewer.
	_, err = io.Copy(archive, contextReader{ctx: ctx, reader: blob})
	return err
}

// tarStream is the reading end of a tar that is being written.
type tarStream struct {
	reader  *io.PipeReader
	written chan struct{}
}

func (t *tarStream) Read(p []byte) (int, error) { return t.reader.Read(p) }

// Close ends the stream and returns when nothing is written to it any more: what it is
// written from can be removed then.
func (t *tarStream) Close() error {
	err := t.reader.Close()
	<-t.written
	return err
}

// contextReader fails once its context is done, so that a long copy ends with it.
type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}

func onPlatform(platform string) string {
	if platform == "" {
		return ""
	}
	return " (" + platform + ")"
}

// The custom data attributes of a product of the scanner.
const (
	// CustomDataDigest is the attribute that holds the hexadecimal part of the sha256
	// digest of the artifact a product belongs to. It and [CustomDataPlatform] are what
	// a product is found again by.
	CustomDataDigest = "ODG_DIGEST"
	// CustomDataPlatform is the attribute that holds the platform of the artifact a
	// product is the analysis of, as "os/arch[/variant]", and [NoPlatform] for content
	// without one.
	CustomDataPlatform = "ODG_PLATFORM"
	// NoPlatform is the value of [CustomDataPlatform] for content without a platform:
	// BDBA removes an attribute that is set to nothing.
	NoPlatform = "none"

	// The attributes that say, for people who look at a product in BDBA, which resource
	// of which component the upload was made for. An artifact can be used by many;
	// these name the one whose scan uploaded it. The names are those the former Open
	// Delivery Gear used.
	customDataComponentName   = "COMPONENT_NAME"
	customDataResourceName    = "RESOURCE_NAME"
	customDataResourceVersion = "RESOURCE_VERSION"
	customDataResourceType    = "RESOURCE_TYPE"
)

// platformValue returns the value of [CustomDataPlatform] for a platform.
func platformValue(platform string) string {
	if platform == "" {
		return NoPlatform
	}
	return platform
}

// customData returns the custom data of the product for one platform of the artifact
// with the given digest. Only the digest and the platform identify the product; what
// names the resource is left out when BDBA could not be sent it.
func customData(resource scan.Resource, hex, platform string) map[string]string {
	attributes := map[string]string{
		CustomDataDigest:   hex,
		CustomDataPlatform: platformValue(platform),
	}
	for name, value := range map[string]string{
		customDataComponentName:   resource.ComponentName,
		customDataResourceName:    resource.Name,
		customDataResourceVersion: resource.Version,
		customDataResourceType:    resource.Type,
	} {
		if value != "" && validAttribute(name, value) {
			attributes[name] = value
		}
	}
	return attributes
}

// shortDigest is the number of characters of a digest a product name ends with.
const shortDigest = 12

// productName returns the file name a unit is uploaded under, which is the name of the
// product in BDBA: "<resource name>_<resource version>_<platform>_<digest, shortened>",
// with everything but letters, digits, dots and dashes written as an underscore, and
// its beginning cut so that it is not longer than BDBA takes. The name is for people;
// a product is found again by its custom data.
func productName(resource scan.Resource, hex, platform string) string {
	var readable []string
	for _, part := range [...]string{resource.Name, resource.Version, platform} {
		if part = sanitise(part); part != "" {
			readable = append(readable, part)
		}
	}
	suffix := hex[:min(shortDigest, len(hex))]
	prefix := strings.Join(readable, "_")
	if room := MaxFileName - len(suffix) - 1; len(prefix) > room {
		prefix = prefix[:room]
	}
	if prefix == "" {
		return suffix
	}
	return prefix + "_" + suffix
}

// sanitise writes everything but letters, digits, dots and dashes as an underscore.
func sanitise(value string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-':
			return r
		default:
			return '_'
		}
	}, value)
}
