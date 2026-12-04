package clitool

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/ocilayout"
)

// Unit is one thing a tool is run on: an SBOM document, one image of an OCI layout, an
// unpacked archive or a file. A scan has one result per unit.
type Unit struct {
	// Kind is the kind of the target the unit comes from.
	Kind scan.TargetKind
	// Platform is the platform of an SBOM document or of an image as "os/arch[/variant]",
	// "" when there is none.
	Platform string
	// Digest is the manifest digest of an image, "" for every other unit.
	Digest string
	// Path is what the tool is pointed at: a file for an sbom and a file unit, a
	// directory for an oci_layout and an archive unit. The images of one layout share
	// one directory. Path is absolute, whatever the directory the target was laid out
	// under: given a relative path, a tool may resolve it against something other than
	// the working directory of this process.
	Path string
	// Activate prepares Path for the unit and is called right before the tool runs on
	// it: it narrows a layout to the unit's image. It does nothing for other units, and
	// is never nil. Units of one layout cannot be scanned at the same time.
	Activate func() error
}

// Units lays the target t out in a new directory under tempDir ("" is the system's) and
// returns the units to run a tool on, in the order results are reported in. The paths
// of the units are absolute, also when tempDir is not:
//
//   - sbom: one file per part, in part order.
//   - oci_layout: the layout unpacked once; one unit per image, sorted by platform,
//     attestation manifests left out.
//   - archive: the unpacked archive as one directory. Its files have the permission
//     bits the archive gives them (see [ocilayout.Extract]): a program that was packed
//     without an executable bit stays without one.
//   - file: the file, marked executable for its owner. A file target is most often one
//     program, and nothing of the resource says whether it is one; tools that take the
//     inventory of programs look only at files with an executable bit (Trivy), and
//     would report a program without it as scanned, with nothing in it. The file is
//     never run: the bit is a statement to the tool, and costs nothing for a file that
//     is no program.
//
// cleanup removes everything Units created and is never nil; after an error there is
// nothing left to remove. The error matches [scan.ErrUnsupported] for a kind Units does
// not know, and for a reference target: its content is not here. The fetch package of
// this library fetches it and returns its units.
//
// Layouts and archives are unpacked by [ocilayout.Extract], with opts: links and special
// files are left out, and [ocilayout.WithMaxBytes] bounds what a layout or an archive
// may unpack to. sbom and file parts are stored as they are and are not bounded by it.
func Units(ctx context.Context, t scan.Target, tempDir string, opts ...ocilayout.ExtractOption) (units []Unit, cleanup func(), err error) {
	nothing := func() {}
	switch {
	case !t.Kind.Valid():
		return nil, nothing, fmt.Errorf("%w: target kind %q", scan.ErrUnsupported, t.Kind)
	case t.Kind == scan.TargetKindReference:
		return nil, nothing, fmt.Errorf("%w: the content of a %s target has to be fetched before it is laid out", scan.ErrUnsupported, t.Kind)
	case len(t.Parts) == 0:
		return nil, nothing, fmt.Errorf("%s target has no parts", t.Kind)
	case t.Kind != scan.TargetKindSBOM && len(t.Parts) != 1:
		return nil, nothing, fmt.Errorf("%s target has %d parts, exactly one is expected", t.Kind, len(t.Parts))
	}
	for i, part := range t.Parts {
		if part.Content == nil {
			return nil, nothing, fmt.Errorf("part %d of the %s target has no content", i, t.Kind)
		}
	}

	created, err := os.MkdirTemp(tempDir, "scan-units-")
	if err != nil {
		return nil, nothing, fmt.Errorf("lay out %s target: %w", t.Kind, err)
	}
	dir, err := filepath.Abs(created)
	if err != nil {
		_ = os.RemoveAll(created)
		return nil, nothing, fmt.Errorf("lay out %s target: %w", t.Kind, err)
	}
	remove := func() { _ = os.RemoveAll(dir) }
	defer func() {
		if err != nil {
			remove()
			units, cleanup = nil, nothing
		}
	}()

	inactive := func() error { return nil }
	switch t.Kind {
	case scan.TargetKindSBOM:
		for i, part := range t.Parts {
			path := filepath.Join(dir, "sbom-"+strconv.Itoa(i)+".json")
			if err := writeFile(ctx, path, part.Content, documentMode); err != nil {
				return nil, nil, fmt.Errorf("lay out sbom part %d: %w", i, err)
			}
			units = append(units, Unit{Kind: t.Kind, Platform: part.Platform, Path: path, Activate: inactive})
		}
	case scan.TargetKindOCILayout:
		path := filepath.Join(dir, "layout")
		if err := ocilayout.Extract(ctx, t.Parts[0].Content, path, opts...); err != nil {
			return nil, nil, fmt.Errorf("lay out oci layout: %w", err)
		}
		if units, err = LayoutUnits(path); err != nil {
			return nil, nil, fmt.Errorf("lay out oci layout: %w", err)
		}
	case scan.TargetKindArchive:
		path := filepath.Join(dir, "archive")
		if err := ocilayout.Extract(ctx, t.Parts[0].Content, path, opts...); err != nil {
			return nil, nil, fmt.Errorf("lay out archive: %w", err)
		}
		units = []Unit{{Kind: t.Kind, Platform: t.Parts[0].Platform, Path: path, Activate: inactive}}
	case scan.TargetKindFile:
		path := filepath.Join(dir, "content")
		if err := writeFile(ctx, path, t.Parts[0].Content, programMode); err != nil {
			return nil, nil, fmt.Errorf("lay out file: %w", err)
		}
		units = []Unit{{Kind: t.Kind, Platform: t.Parts[0].Platform, Path: path, Activate: inactive}}
	}
	return units, remove, nil
}

// LayoutUnits returns the units of an OCI image layout that is unpacked at the
// directory path, or was written there by an [ocilayout.Writer]: one unit of kind
// oci_layout per image, sorted by platform, attestation manifests left out. The units
// share the directory; path is expected to be absolute.
func LayoutUnits(path string) ([]Unit, error) {
	images, err := ocilayout.Images(path)
	if err != nil {
		return nil, err
	}
	units := make([]Unit, 0, len(images))
	for _, image := range images {
		units = append(units, Unit{
			Kind:     scan.TargetKindOCILayout,
			Platform: image.Platform,
			Digest:   image.Digest,
			Path:     path,
			Activate: func() error { return ocilayout.Select(path, image) },
		})
	}
	return units, nil
}

// The modes of the files Units writes. Both are for the owner alone.
const (
	// documentMode is the mode of an SBOM document: it is read.
	documentMode os.FileMode = 0o600
	// programMode is the mode of the file of a file target: read, and marked as what a
	// tool may take for a program. Nothing here executes the file.
	programMode os.FileMode = 0o500
)

// writeFile writes content to the new file path and leaves it with mode.
func writeFile(ctx context.Context, path string, content blob.ReadOnlyBlob, mode os.FileMode) (err error) {
	source, err := content.ReadCloser()
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, source.Close()) }()

	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	file, err := root.OpenFile(filepath.Base(path), os.O_WRONLY|os.O_CREATE|os.O_EXCL, documentMode)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()

	if _, err = blob.CopyReader(file, contextReader{ctx: ctx, reader: source}); err != nil {
		return err
	}
	if mode == documentMode {
		return nil
	}
	// Set on the written file rather than asked for at its creation: a creation mode
	// is cut by the umask of the process.
	return file.Chmod(mode)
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
