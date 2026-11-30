package trivy

import (
	"io"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/clitool"
	"ocm.software/open-component-model/bindings/go/scan/internal/benchdata"
	"ocm.software/open-component-model/bindings/go/scan/ocilayout"
)

const (
	// layoutPlatforms and layoutLayerMiB are the layout of benchmark B7: 1 GiB of layers.
	layoutPlatforms = 4
	layoutLayerMiB  = 256
)

// benchLayout writes the layout of benchmark B7 into a file and returns it as a blob
// with its size. With -short the layers are 8 MiB each.
func benchLayout(b *testing.B) (blob.ReadOnlyBlob, int64) {
	b.Helper()
	layerMiB := layoutLayerMiB
	if testing.Short() {
		layerMiB = 8
	}
	path := filepath.Join(b.TempDir(), "layout.tar")
	file, err := os.Create(path)
	if err != nil {
		b.Fatal(err)
	}
	if _, err := benchdata.OCILayout(file, layoutPlatforms, layerMiB); err != nil {
		b.Fatal(err)
	}
	if err := file.Close(); err != nil {
		b.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		b.Fatal(err)
	}
	return blob.ReadOnlyBlobFunc(func() (io.ReadCloser, error) { return os.Open(path) }), info.Size()
}

// BenchmarkLayout is benchmark B7: what the driver does with a multi-platform OCI layout
// around its runs of trivy, which is a fake here. The layout has 4 platforms with a
// layer of 256 MiB each.
//
//   - extract: the layout tar unpacked into a directory, once per scan.
//   - select: the layout narrowed to one image, once per platform.
//   - scan: a whole scan, with a trivy that takes no time.
//
// Budget: extraction at least 200 MB/s, at most 8 MiB allocated per scan whatever the
// size of the layout, at most 1 ms to narrow the layout to a platform.
func BenchmarkLayout(b *testing.B) {
	content, size := benchLayout(b)

	b.Run("extract", func(b *testing.B) {
		parent := b.TempDir()
		b.SetBytes(size)
		b.ReportAllocs()
		for i := 0; b.Loop(); i++ {
			dir := filepath.Join(parent, strconv.Itoa(i))
			if err := ocilayout.Extract(b.Context(), content, dir); err != nil {
				b.Fatal(err)
			}
			b.StopTimer()
			if err := os.RemoveAll(dir); err != nil {
				b.Fatal(err)
			}
			b.StartTimer()
		}
	})

	b.Run("select", func(b *testing.B) {
		units, cleanup, err := clitool.Units(b.Context(), scan.Target{
			Kind: scan.TargetKindOCILayout, Parts: []scan.Part{{Content: content}},
		}, b.TempDir())
		defer cleanup()
		if err != nil {
			b.Fatal(err)
		}
		if len(units) != layoutPlatforms {
			b.Fatalf("got %d units, want %d", len(units), layoutPlatforms)
		}
		b.ReportAllocs()
		i := 0
		for b.Loop() {
			// One operation is one platform: the index is rewritten for its image.
			if err := units[i%len(units)].Activate(); err != nil {
				b.Fatal(err)
			}
			i++
		}
	})

	b.Run("scan", func(b *testing.B) {
		cacheDir := b.TempDir()
		for dir, file := range map[string]string{"db": "trivy.db", "java-db": "trivy-java.db"} {
			if err := writeFakeDB(cacheDir, dir, file, fakeBuilt, time.Now()); err != nil {
				b.Fatal(err)
			}
		}
		b.Setenv(fakeMode, "1")
		scanner := New(WithBinary(os.Args[0]), WithCacheDir(cacheDir), WithTempDir(b.TempDir()))
		if err := scanner.LoadDB(b.Context()); err != nil {
			b.Fatal(err)
		}
		request := scan.Request{
			Resource: resource,
			Target:   scan.Target{Kind: scan.TargetKindOCILayout, Parts: []scan.Part{{Content: content}}},
		}

		b.SetBytes(size)
		b.ReportAllocs()
		for b.Loop() {
			report, err := scanner.Scan(b.Context(), request)
			if err != nil {
				b.Fatal(err)
			}
			if len(report.Results) != layoutPlatforms {
				b.Fatalf("got %d results, want %d", len(report.Results), layoutPlatforms)
			}
		}
	})
}
