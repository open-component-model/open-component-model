package trivy

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"

	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/clitool"
	"ocm.software/open-component-model/bindings/go/scan/fetch"
	"ocm.software/open-component-model/bindings/go/scan/ocilayout"
)

const (
	// layerCachesDir is the directory below the cache directory that holds the caches
	// of analysed layers, one per scan that runs at the same time.
	layerCachesDir = "layers"
	// analysedDir is where trivy keeps what it found in the layers it analysed, below
	// the cache directory it is run with.
	analysedDir = "fanal"
	// knownDir holds one empty file per layer the cache of analysed layers beside it
	// holds the analysis of.
	knownDir = "known"
)

// layerMissingOutput is what the error output of trivy contains when it wants to read
// a layer of a layout that is not there: the cache of analysed layers did not have the
// layer after all. Verified with Trivy 0.76.2:
//
//	failed to analyze layer (sha256:…): unable to get uncompressed layer sha256:…:
//	failed to get the layer content (sha256:…): lstat …/blobs/sha256/…: no such file or directory
const layerMissingOutput = "failed to get the layer content"

// WithFetcher makes the scanner fetch content itself: it declares the target kind
// reference and scans what a reference names. A reference by URL is fetched by f and
// scanned like content that was sent. For an OCI reference the scanner fetches the
// image through f, which checks everything against its digest, and keeps what trivy
// found in each layer in a cache of analysed layers below the cache directory
// ([WithCacheDir]): a layer it has analysed is neither downloaded nor analysed again,
// in this scan or a later one. See [WithLayerCacheMaxBytes] for how the cache is
// bounded.
//
// Trivy does not pull the image itself, although it can. Its own pull does not notice
// a layer whose content differs from the digest its manifest names when the size is
// right (found with Trivy 0.76.2), and it would need the token of the reference in its
// environment. Fetched this way the token never leaves this process.
//
// A layer goes into the cache under the digest of its unpacked content (its diff ID)
// as the image config names it. That digest is checked for every layer that is
// fetched, before trivy sees it: otherwise an image could name the diff ID of somebody
// else's layer for content of its own and make the cache remember the wrong things
// about that layer, for every image that has it. An image with a layer that cannot be
// checked (zstd compression) is scanned without the cache, like content that was sent.
func WithFetcher(f *fetch.Fetcher) Option {
	return func(s *Scanner) { s.fetcher = f }
}

// WithLayerCacheMaxBytes bounds a cache of analysed layers ([WithFetcher]). There is
// one cache per scan that runs at the same time, because trivy locks its cache for the
// length of a run: a cache that has grown beyond the bound is emptied before the next
// scan uses it. Default: 256 MiB.
func WithLayerCacheMaxBytes(n int64) Option {
	return func(s *Scanner) {
		if n > 0 {
			s.layerCaches.maxBytes = n
		}
	}
}

// layerCaches hands out the caches of analysed layers: directories below the cache
// directory of the scanner, each used by one scan at a time.
type layerCaches struct {
	maxBytes int64

	mu   sync.Mutex
	busy []bool
}

// acquire returns the number of a cache nobody uses: the lowest, so that few scans at
// a time keep using the caches that know most.
func (c *layerCaches) acquire() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	for slot, busy := range c.busy {
		if !busy {
			c.busy[slot] = true
			return slot
		}
	}
	c.busy = append(c.busy, true)
	return len(c.busy) - 1
}

func (c *layerCaches) release(slot int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.busy[slot] = false
}

// layerCache is one cache of analysed layers, while a scan uses it: a cache directory
// for trivy that holds the databases of the scanner by links, what trivy found in the
// layers it analysed, and the record of which layers those are.
type layerCache struct {
	// dir is the cache directory trivy is run with.
	dir string
}

// open makes the cache of a slot ready for a scan: its directory with links to the
// databases, emptied when what it holds has grown beyond the bound.
//
// The links are relative, to the directories a refresh replaces: a scan sees the
// databases that are in place when its run of trivy opens them, as every scan does.
func (c *layerCaches) open(ctx context.Context, cacheDir string, slot int) (*layerCache, error) {
	cache := &layerCache{dir: filepath.Join(cacheDir, layerCachesDir, strconv.Itoa(slot))}
	if err := os.MkdirAll(cache.dir, 0o750); err != nil {
		return nil, err
	}
	for _, db := range []string{vulnerabilityDB.dir, javaDB.dir} {
		link := filepath.Join(cache.dir, db)
		if _, err := os.Lstat(link); err == nil {
			continue
		}
		if err := os.Symlink(filepath.Join("..", "..", db), link); err != nil {
			return nil, err
		}
	}
	size, err := dirSize(cache.dir)
	if err != nil {
		return nil, err
	}
	if size > c.maxBytes {
		slog.InfoContext(ctx, "the cache of analysed layers has grown beyond its bound and is emptied",
			"path", cache.dir, "bytes", size, "bound", c.maxBytes)
		if err := cache.forget(); err != nil {
			return nil, err
		}
	}
	return cache, nil
}

// forget empties the cache: what trivy found in layers, and the record of the layers.
func (c *layerCache) forget() error {
	return errors.Join(os.RemoveAll(filepath.Join(c.dir, knownDir)), os.RemoveAll(filepath.Join(c.dir, analysedDir)))
}

// marker returns the file that records that the cache holds the analysis of a layer.
// It names the layer by both of its digests: the one it is fetched by and the one its
// analysis is kept under. A layer some image config names another diff ID for is
// another layer here, and is fetched and checked.
func (c *layerCache) marker(layer ocilayout.LayerID) string {
	return filepath.Join(c.dir, knownDir, layer.Descriptor.Digest.Encoded()+"-"+layer.DiffID.Encoded())
}

// knows reports whether the cache holds the analysis of a layer.
func (c *layerCache) knows(layer ocilayout.LayerID) bool {
	_, err := os.Stat(c.marker(layer))
	return err == nil
}

// remember records that the cache holds the analysis of layers: trivy has analysed
// them in a run that succeeded.
func (c *layerCache) remember(layers []ocilayout.LayerID) error {
	if err := os.MkdirAll(filepath.Join(c.dir, knownDir), 0o750); err != nil {
		return err
	}
	for _, layer := range layers {
		if err := os.WriteFile(c.marker(layer), nil, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// dirSize returns the size of the regular files below dir, zero for a directory that is
// not there. Links are not followed: the databases a cache directory links to are not
// part of it.
func dirSize(dir string) (int64, error) {
	var size int64
	err := filepath.WalkDir(dir, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type().IsRegular() {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			size += info.Size()
		}
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	return size, err
}

// fetched is the image layout of an OCI reference while its images are scanned.
type fetched struct {
	artifact *fetch.Artifact
	// layout is the directory of the layout.
	layout string
	// cache is the cache of analysed layers the runs use; nil when the images are
	// scanned without one.
	cache *layerCache
	// layers are the layers of each image, by the digest of its manifest.
	layers map[string][]ocilayout.LayerID
	// left are the layers that were not fetched because the cache knows them.
	left []ociImageSpecV1.Descriptor
}

// referenceUnits fetches the image an OCI reference names and returns its units, one
// per image of the artifact as for a layout that was sent, with what their runs share.
//
// With a cache of analysed layers, the layers it knows are left out of the fetch, and
// every layer that is fetched is checked against its diff ID. Without one (no cache
// directory, no links on this file system, a layer that cannot be checked) every layer
// is fetched and the images are scanned like a layout that was sent.
func (s *Scanner) referenceUnits(ctx context.Context, ref *scan.Reference) ([]clitool.Unit, *fetched, func(), error) {
	// What is to be undone, last first; undone here when the units cannot be made.
	var undo []func()
	cleanup := func() {
		for _, step := range slices.Backward(undo) {
			step()
		}
	}
	fail := func(err error) ([]clitool.Unit, *fetched, func(), error) {
		cleanup()
		return nil, nil, func() {}, fmt.Errorf("trivy: %w", err)
	}

	dir, err := os.MkdirTemp(s.tempDir, "trivy-reference-")
	if err != nil {
		return fail(err)
	}
	undo = append(undo, func() { _ = os.RemoveAll(dir) })

	shared := &fetched{layout: filepath.Join(dir, "layout"), layers: make(map[string][]ocilayout.LayerID)}
	artifact, err := s.fetcher.Open(ctx, *ref, shared.layout)
	if err != nil {
		return fail(err)
	}
	shared.artifact = artifact
	undo = append(undo, func() { _ = artifact.Close() })

	units, err := clitool.LayoutUnits(shared.layout)
	if err != nil {
		return fail(fmt.Errorf("%w: fetch %s: %w", scan.ErrFetch, ref, err))
	}
	for _, unit := range units {
		layers, err := ocilayout.LayerIDs(shared.layout, unit.Digest)
		if err != nil {
			return fail(fmt.Errorf("%w: fetch %s: %w", scan.ErrFetch, ref, err))
		}
		shared.layers[unit.Digest] = layers
	}

	if s.cacheDir != "" {
		slot := s.layerCaches.acquire()
		undo = append(undo, func() { s.layerCaches.release(slot) })
		if shared.cache, err = s.layerCaches.open(ctx, s.cacheDir, slot); err != nil {
			// Without links, for example: the images are scanned without the cache.
			slog.WarnContext(ctx, "the cache of analysed layers cannot be used; every layer of the image is fetched and analysed",
				"path", filepath.Join(s.cacheDir, layerCachesDir, strconv.Itoa(slot)), "error", err.Error())
			shared.cache = nil
		}
	}
	if err := s.fetchLayers(ctx, shared); err != nil {
		return fail(err)
	}
	return units, shared, cleanup, nil
}

// fetchLayers fetches the layers of the images the cache of analysed layers does not
// know, and checks each of them against its diff ID. When one cannot be checked the
// cache is given up for this scan and every layer is fetched.
func (s *Scanner) fetchLayers(ctx context.Context, shared *fetched) error {
	if shared.cache == nil {
		return shared.artifact.Fetch(ctx, shared.artifact.Layers()...)
	}
	// A layer is left out only when the cache knows it for every image that has it.
	wanted := make(map[string]ocilayout.LayerID)
	for _, layers := range shared.layers {
		for _, layer := range layers {
			if !shared.cache.knows(layer) {
				wanted[layer.Descriptor.Digest.String()] = layer
			}
		}
	}
	var needed []ociImageSpecV1.Descriptor
	shared.left = nil
	for _, layer := range shared.artifact.Layers() {
		if _, ok := wanted[layer.Digest.String()]; ok {
			needed = append(needed, layer)
		} else {
			shared.left = append(shared.left, layer)
		}
	}
	if err := shared.artifact.Fetch(ctx, needed...); err != nil {
		return err
	}
	for _, layers := range shared.layers {
		for _, layer := range layers {
			if _, ok := wanted[layer.Descriptor.Digest.String()]; !ok {
				continue
			}
			err := ocilayout.VerifyDiffID(ctx, shared.layout, layer)
			var mismatch *ocilayout.MismatchError
			switch {
			case errors.Is(err, ocilayout.ErrUnknownCompression):
				slog.InfoContext(ctx, "a layer of the image cannot be checked against its diff id; the image is scanned without the cache of analysed layers",
					"layer", layer.Descriptor.Digest.String(), "reason", err.Error())
				return s.withoutCache(ctx, shared)
			case errors.As(err, &mismatch):
				return fmt.Errorf("%w: layer %s of the image is not the layer its image config names: %w",
					fetch.ErrDigestMismatch, layer.Descriptor.Digest, err)
			case err != nil:
				return err
			}
		}
	}
	return nil
}

// withoutCache gives the cache of analysed layers up for this scan: the layers that
// were left out are fetched, and the images are scanned like a layout that was sent.
func (s *Scanner) withoutCache(ctx context.Context, shared *fetched) error {
	shared.cache = nil
	left := shared.left
	shared.left = nil
	return shared.artifact.Fetch(ctx, left...)
}

// layoutArgs returns the arguments of the run of trivy that scans an image of a fetched
// layout with the cache of analysed layers: the arguments of a run on a layout that
// was sent, with the cache on disk in the directory of this scan instead of one in
// memory.
func (s *Scanner) layoutArgs(unit clitool.Unit, cache *layerCache) []string {
	args := []string{
		"image",
		"--format", "cyclonedx",
		"--scanners", "vuln",
		"--skip-db-update",
		"--skip-java-db-update",
		"--quiet",
	}
	args = append(args, commonArgs(s.timeout, cache.dir)...)
	return append(args, "--input", unit.Path)
}

// scanFetched runs trivy on an image of a fetched layout. With a cache of analysed
// layers the layers the run analysed are recorded when it succeeded. When trivy asks
// for a layer that was left out because the cache was thought to know it, the cache
// does not: it lost the layer, or a new version of trivy keeps layers differently. The
// cache is emptied then, the layers that were left out are fetched and checked, and
// the image is scanned once more.
func (s *Scanner) scanFetched(ctx context.Context, unit clitool.Unit, shared *fetched) ([]byte, error) {
	if shared.cache == nil {
		return s.run(ctx, s.timeout, s.scanArgs(unit)...)
	}
	args := s.layoutArgs(unit, shared.cache)
	stdout, err := s.run(ctx, s.timeout, args...)
	var failed *scan.ToolError
	if errors.As(err, &failed) && strings.Contains(failed.Stderr, layerMissingOutput) && len(shared.left) > 0 {
		slog.WarnContext(ctx, "the cache of analysed layers does not hold a layer it was thought to hold; it is emptied and the layer is fetched",
			"path", shared.cache.dir)
		if err := shared.cache.forget(); err != nil {
			return nil, err
		}
		if err := s.fetchLayers(ctx, shared); err != nil {
			return nil, err
		}
		if shared.cache == nil {
			return s.scanFetched(ctx, unit, shared)
		}
		stdout, err = s.run(ctx, s.timeout, args...)
	}
	if err != nil {
		return nil, err
	}
	if err := shared.cache.remember(shared.layers[unit.Digest]); err != nil {
		// The analysis is there; only the next scan does not know and fetches again.
		slog.WarnContext(ctx, "the layers of a scanned image could not be recorded as analysed", "path", shared.cache.dir, "error", err.Error())
	}
	return stdout, nil
}
