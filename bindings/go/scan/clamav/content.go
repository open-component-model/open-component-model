package clamav

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"ocm.software/open-component-model/bindings/go/blob/filesystem"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/clitool"
	"ocm.software/open-component-model/bindings/go/scan/ocilayout"
)

// root is something clamscan is pointed at: the directory of an unpacked layer or
// archive, or a single file. Several results share a root when their images share the
// layer.
type root struct {
	// path is the directory or the file, absolute.
	path string
	// dir is whether path is a directory.
	dir bool
	// context is the digest of the layer the root holds, "" for an archive and a file.
	context string
	// files, bytes and empty count the regular files below path, their sizes and those
	// of them without content.
	files, bytes, empty int64
	// rar are the RAR archives among the files, by their paths; they are only looked
	// for when clamscan does not unpack them.
	rar []string
	// findings are what clamscan reported for the files of the root, ordered by file
	// and signature.
	findings []finding
}

// finding is one signature ClamAV reported for one file.
type finding struct {
	filename  string
	digest    string
	size      int64
	signature string
}

// laidOut is a target laid out for clamscan.
type laidOut struct {
	// roots are what clamscan is pointed at, each once.
	roots []*root
	// units are the results of the report, in its order, each with the roots whose
	// findings are its findings.
	units []laidUnit
	// files and bytes count the regular files of all roots.
	files, bytes int64
}

type laidUnit struct {
	platform string
	digest   string
	roots    []*root
}

// layOut turns the units of a target into what clamscan is pointed at. An image of an
// OCI layout becomes one root per layer, unpacked below work; a layer that images share
// becomes one root. An archive and a file are the root the unit already is. With
// findRAR the RAR archives among the files are noted.
func layOut(ctx context.Context, units []clitool.Unit, work string, findRAR bool) (*laidOut, error) {
	laid := &laidOut{}
	var (
		byDigest = map[string]*root{}
		layers   []ocilayout.Layer
	)
	for _, unit := range units {
		entry := laidUnit{platform: unit.Platform, digest: unit.Digest}
		switch unit.Kind {
		case scan.TargetKindOCILayout:
			listed, err := ocilayout.Layers(unit.Path, unit.Digest)
			if err != nil {
				return nil, err
			}
			for _, layer := range listed {
				r, known := byDigest[layer.Digest]
				if !known {
					r = &root{context: layer.Digest}
					byDigest[layer.Digest] = r
					laid.roots = append(laid.roots, r)
					layers = append(layers, layer)
				}
				// A manifest may list a layer more than once.
				if !slices.Contains(entry.roots, r) {
					entry.roots = append(entry.roots, r)
				}
			}
		case scan.TargetKindArchive:
			r := &root{path: unit.Path, dir: true}
			laid.roots = append(laid.roots, r)
			entry.roots = []*root{r}
		default:
			r := &root{path: unit.Path}
			laid.roots = append(laid.roots, r)
			entry.roots = []*root{r}
		}
		laid.units = append(laid.units, entry)
	}

	// The layers of every image are listed before the first is unpacked: the blob of an
	// unpacked layer is removed, and listing the layers of an image needs their blobs.
	for i, layer := range layers {
		r := byDigest[layer.Digest]
		if !isTar(layer.MediaType) {
			// Not an archive the scanner unpacks: ClamAV gets the blob as the file it is.
			r.path = layer.Path
			continue
		}
		content, err := filesystem.GetBlobFromOSPath(layer.Path)
		if err != nil {
			return nil, fmt.Errorf("unpack layer %s: %w", layer.Digest, err)
		}
		dir := filepath.Join(work, "layers", strconv.Itoa(i))
		if err := ocilayout.Extract(ctx, content, dir); err != nil {
			// Also a layer in a compression that cannot be unpacked: handing its blob to
			// ClamAV instead would report content clean that was never read.
			return nil, fmt.Errorf("unpack layer %s (%s): %w", layer.Digest, layer.MediaType, err)
		}
		// The unpacked files take the place of the blob, instead of room beside it.
		_ = os.Remove(layer.Path)
		r.path, r.dir = dir, true
	}

	for _, r := range laid.roots {
		if err := r.count(findRAR); err != nil {
			return nil, err
		}
		laid.files += r.files
		laid.bytes += r.bytes
	}
	return laid, nil
}

// isTar reports whether a layer of the media type is a tar archive, compressed or not.
func isTar(mediaType string) bool {
	return strings.Contains(strings.ToLower(mediaType), "tar")
}

// count counts the regular files of the root, and with findRAR notes which of them are
// RAR archives. Only regular files are there to count: links and special files are not
// unpacked.
func (r *root) count(findRAR bool) error {
	add := func(path string, info fs.FileInfo) error {
		r.files++
		r.bytes += info.Size()
		if info.Size() == 0 {
			r.empty++
		}
		if !findRAR || info.Size() < int64(len(rarMagic)) {
			return nil
		}
		archive, err := isRAR(path)
		if err != nil {
			return err
		}
		if archive {
			r.rar = append(r.rar, path)
		}
		return nil
	}
	if !r.dir {
		info, err := os.Lstat(r.path)
		if err != nil {
			return err
		}
		return add(r.path, info)
	}
	return filepath.WalkDir(r.path, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		return add(path, info)
	})
}

// rarMagic starts a RAR archive of every version of the format.
const rarMagic = "Rar!\x1a\x07"

// isRAR reports whether the file at path starts as a RAR archive does. That is how
// ClamAV recognises one, too. An archive that is part of another file is not seen
// this way: one inside of another archive, or one appended to an executable that
// unpacks itself.
func isRAR(path string) (_ bool, err error) {
	file, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	head := make([]byte, len(rarMagic))
	if _, err := io.ReadFull(file, head); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
			return false, nil
		}
		return false, err
	}
	return string(head) == rarMagic, nil
}

// owner returns the root a path of the report of clamscan lies in and the name of the
// file inside of it, slash-separated; "" for the file a root is. It reports false for a
// path that is in none of the roots.
func owner(roots []*root, path string) (*root, string, bool) {
	for _, r := range roots {
		if !r.dir {
			if path == r.path {
				return r, "", true
			}
			continue
		}
		if name, inside := strings.CutPrefix(path, r.path+string(filepath.Separator)); inside && name != "" {
			return r, filepath.ToSlash(name), true
		}
	}
	return nil, "", false
}

// measure returns the SHA-256 digest and the size of the regular file at path.
func measure(path string) (digest string, size int64, err error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", 0, err
	}
	if !info.Mode().IsRegular() {
		return "", 0, fmt.Errorf("%s is not a regular file", path)
	}
	file, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	hash := sha256.New()
	size, err = io.Copy(hash, file)
	if err != nil {
		return "", 0, err
	}
	return "sha256:" + hex.EncodeToString(hash.Sum(nil)), size, nil
}

// malware is the data of a finding, in the shape of Open Delivery Gear's malware
// findings. Nothing in it changes from one scan of the same content to the next.
type malware struct {
	Finding     malwareDetails `json:"finding"`
	OctetsCount int64          `json:"octets_count"`
	Severity    string         `json:"severity"`
}

// malwareDetails are what identifies a malware finding: content digest, file name and
// signature are its key.
type malwareDetails struct {
	Filename      string `json:"filename"`
	ContentDigest string `json:"content_digest"`
	Malware       string `json:"malware"`
	Context       string `json:"context,omitempty"`
}

// results returns the results of the report: for every unit the findings of its roots,
// in the order of the roots, each file and signature once.
func (l *laidOut) results(found *outcome) ([]scan.PlatformResult, error) {
	for _, r := range l.roots {
		r.findings = found.findings[r]
	}
	results := make([]scan.PlatformResult, 0, len(l.units))
	for _, unit := range l.units {
		result := scan.PlatformResult{Platform: unit.platform, Digest: unit.digest}
		seen := map[malwareDetails]struct{}{}
		for _, r := range unit.roots {
			for _, f := range r.findings {
				details := malwareDetails{
					// A name is whatever bytes the archive has; JSON takes text only.
					Filename:      strings.ToValidUTF8(f.filename, "\uFFFD"),
					ContentDigest: f.digest,
					Malware:       f.signature,
				}
				if details.Filename == "" {
					// The root is the file itself: it has no name but its digest.
					details.Filename = f.digest
				}
				// The same file under the same name in two layers is one finding: the
				// layer is not part of what identifies it.
				if _, twice := seen[details]; twice {
					continue
				}
				seen[details] = struct{}{}
				details.Context = r.context
				data, err := json.Marshal(malware{Finding: details, OctetsCount: f.size, Severity: severity(f.signature)}, runtime.JSONOptions)
				if err != nil {
					return nil, fmt.Errorf("finding %s in %s: %w", f.signature, f.filename, err)
				}
				result.Other = append(result.Other, scan.Finding{Type: FindingTypeMalware, Data: jsontext.Value(data)})
			}
		}
		results = append(results, result)
	}
	return results, nil
}
