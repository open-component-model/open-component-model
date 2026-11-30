package ocilayout

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/content/oci"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/blob/direct"
	"ocm.software/open-component-model/bindings/go/oci/spec/annotations"
	"ocm.software/open-component-model/bindings/go/oci/spec/layout"
	ocitar "ocm.software/open-component-model/bindings/go/oci/tar"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan/internal/benchdata"
)

// generated returns a layout tar in the shape buildx writes (index.json -> image index ->
// one image per platform and one attestation manifest) and its description.
func generated(t *testing.T, platforms int) ([]byte, benchdata.Layout) {
	t.Helper()
	var archive bytes.Buffer
	description, err := benchdata.OCILayout(&archive, platforms, 0)
	require.NoError(t, err)
	return archive.Bytes(), description
}

// extracted extracts a generated layout into a new directory.
func extracted(t *testing.T, platforms int) (string, benchdata.Layout) {
	t.Helper()
	archive, description := generated(t, platforms)
	dir := filepath.Join(t.TempDir(), "layout")
	require.NoError(t, Extract(t.Context(), direct.NewFromBytes(archive), dir))
	return dir, description
}

func readIndex(t *testing.T, dir string) ociImageSpecV1.Index {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, ociImageSpecV1.ImageIndexFile))
	require.NoError(t, err)
	var index ociImageSpecV1.Index
	require.NoError(t, json.Unmarshal(data, &index))
	return index
}

func writeIndex(t *testing.T, dir string, manifests ...ociImageSpecV1.Descriptor) {
	t.Helper()
	data, err := json.Marshal(ociImageSpecV1.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ociImageSpecV1.MediaTypeImageIndex,
		Manifests: manifests,
	}, ocmruntime.JSONOptions)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, ociImageSpecV1.ImageIndexFile), data, 0o644))
}

// nestedIndex returns the image index a generated layout's index.json refers to.
func nestedIndex(t *testing.T, dir string, description benchdata.Layout) ociImageSpecV1.Index {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "blobs", "sha256", digest.Digest(description.Index).Encoded()))
	require.NoError(t, err)
	var index ociImageSpecV1.Index
	require.NoError(t, json.Unmarshal(data, &index))
	return index
}

func summary(images []Image) [][2]string {
	out := make([][2]string, len(images))
	for i, image := range images {
		out[i] = [2]string{image.Platform, image.Digest}
	}
	return out
}

func expected(description benchdata.Layout, order ...int) [][2]string {
	out := make([][2]string, len(order))
	for i, index := range order {
		out[i] = [2]string{description.Images[index].Platform, description.Images[index].Digest}
	}
	return out
}

func TestImagesOfANestedIndex(t *testing.T) {
	dir, description := extracted(t, 2)
	require.Len(t, description.Attestations, 1)

	images, err := Images(dir)
	require.NoError(t, err)
	require.Equal(t, [][2]string{
		{"linux/amd64", description.Images[0].Digest},
		{"linux/arm64", description.Images[1].Digest},
	}, summary(images), "one image per platform, the attestation manifest is none")
	for _, image := range images {
		require.Equal(t, image.Digest, image.Descriptor.Digest.String())
		require.Equal(t, ociImageSpecV1.MediaTypeImageManifest, image.Descriptor.MediaType)
		require.NotNil(t, image.Descriptor.Platform)
	}
}

func TestImagesAreSortedByPlatform(t *testing.T) {
	dir, description := extracted(t, 4)
	images, err := Images(dir)
	require.NoError(t, err)
	// Index order is amd64, arm64, arm/v7, ppc64le.
	require.Equal(t, expected(description, 0, 2, 1, 3), summary(images))
	require.Equal(t, "linux/arm/v7", images[1].Platform)
}

func TestImagesOfAFlatIndex(t *testing.T) {
	dir, description := extracted(t, 2)
	// index.json lists the manifests itself, attestation manifest included.
	writeIndex(t, dir, nestedIndex(t, dir, description).Manifests...)

	images, err := Images(dir)
	require.NoError(t, err)
	require.Equal(t, expected(description, 0, 1), summary(images))
}

func TestImagesOfASingleManifest(t *testing.T) {
	dir, description := extracted(t, 2)
	manifest := nestedIndex(t, dir, description).Manifests[1]

	t.Run("platform of the image config", func(t *testing.T) {
		manifest.Platform = nil
		writeIndex(t, dir, manifest)
		images, err := Images(dir)
		require.NoError(t, err)
		require.Equal(t, expected(description, 1), summary(images))
	})
	t.Run("no platform anywhere", func(t *testing.T) {
		// The attestation manifest's config names unknown/unknown; a manifest whose
		// config cannot be read has no platform at all.
		data, err := os.ReadFile(filepath.Join(dir, "blobs", "sha256", manifest.Digest.Encoded()))
		require.NoError(t, err)
		var content ociImageSpecV1.Manifest
		require.NoError(t, json.Unmarshal(data, &content))
		require.NoError(t, os.Remove(filepath.Join(dir, "blobs", "sha256", content.Config.Digest.Encoded())))

		images, err := Images(dir)
		require.NoError(t, err)
		require.Equal(t, [][2]string{{"", manifest.Digest.String()}}, summary(images))
	})
}

func TestImagesOfALayoutTheOCIBindingWrote(t *testing.T) {
	// A resource downloaded through the oci binding arrives as a gzip-compressed layout
	// whose index.json lists the requested artifact once per name, marked as root.
	source, description := extracted(t, 2)
	store, err := oci.NewFromFS(t.Context(), os.DirFS(source))
	require.NoError(t, err)
	root := readIndex(t, source).Manifests[0]
	downloaded, err := ocitar.CopyToOCILayoutInMemory(t.Context(), store, root, ocitar.CopyToOCILayoutOptions{
		Tags:    []string{"1.0.0"},
		TempDir: t.TempDir(),
	})
	require.NoError(t, err)
	mediaType, _ := downloaded.MediaType()
	require.Equal(t, layout.MediaTypeOCIImageLayoutTarGzipV1, mediaType)

	dir := filepath.Join(t.TempDir(), "layout")
	require.NoError(t, Extract(t.Context(), downloaded, dir))
	// index.json lists the requested index, marked, and every manifest below it.
	index := readIndex(t, dir)
	require.Greater(t, len(index.Manifests), 1)
	var marked []digest.Digest
	for _, manifest := range index.Manifests {
		if manifest.Annotations[annotations.OCMLayoutRoot] == "true" {
			marked = append(marked, manifest.Digest)
		}
	}
	require.Equal(t, []digest.Digest{root.Digest}, marked)

	images, err := Images(dir)
	require.NoError(t, err)
	require.Equal(t, expected(description, 0, 1), summary(images))
}

func TestImagesOfAnIndexListedWithItsChildren(t *testing.T) {
	dir, description := extracted(t, 2)
	root := readIndex(t, dir).Manifests[0]
	children := nestedIndex(t, dir, description).Manifests
	writeIndex(t, dir, append([]ociImageSpecV1.Descriptor{children[1], root}, children[0], children[2])...)

	images, err := Images(dir)
	require.NoError(t, err)
	require.Equal(t, expected(description, 0, 1), summary(images))
}

func TestImagesErrors(t *testing.T) {
	t.Run("no layout", func(t *testing.T) {
		_, err := Images(filepath.Join(t.TempDir(), "missing"))
		require.ErrorContains(t, err, "open oci layout")
	})
	t.Run("no index.json", func(t *testing.T) {
		_, err := Images(t.TempDir())
		require.ErrorContains(t, err, "read oci layout")
	})
	t.Run("index.json is not JSON", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "index.json"), []byte("<html>"), 0o644))
		_, err := Images(dir)
		require.ErrorContains(t, err, "index.json")
	})
	t.Run("empty index", func(t *testing.T) {
		dir := t.TempDir()
		writeIndex(t, dir)
		_, err := Images(dir)
		require.EqualError(t, err, "oci layout contains no image manifest")
	})
	t.Run("only attestation manifests", func(t *testing.T) {
		dir, description := extracted(t, 1)
		writeIndex(t, dir, nestedIndex(t, dir, description).Manifests[1])
		_, err := Images(dir)
		require.EqualError(t, err, "oci layout contains no image manifest")
	})
	t.Run("image index is missing", func(t *testing.T) {
		dir, description := extracted(t, 1)
		require.NoError(t, os.Remove(filepath.Join(dir, "blobs", "sha256", digest.Digest(description.Index).Encoded())))
		_, err := Images(dir)
		require.ErrorContains(t, err, "read image index of oci layout")
	})
	t.Run("image manifest is missing", func(t *testing.T) {
		// What "docker save" writes for the platforms the daemon does not hold.
		dir, description := extracted(t, 2)
		require.NoError(t, os.Remove(filepath.Join(dir, "blobs", "sha256", digest.Digest(description.Images[1].Digest).Encoded())))
		_, err := Images(dir)
		require.ErrorContains(t, err, "image manifest "+description.Images[1].Digest+" is not in the oci layout")
	})
	t.Run("two unrelated image indexes", func(t *testing.T) {
		dir, _ := extracted(t, 2)
		other, _ := extracted(t, 3)
		first, second := readIndex(t, dir).Manifests[0], readIndex(t, other).Manifests[0]
		// Blobs are content-addressed: the two layouts are merged by copying what is missing.
		blobs, err := os.ReadDir(filepath.Join(other, "blobs", "sha256"))
		require.NoError(t, err)
		for _, blob := range blobs {
			data, err := os.ReadFile(filepath.Join(other, "blobs", "sha256", blob.Name()))
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "blobs", "sha256", blob.Name()), data, 0o644))
		}
		writeIndex(t, dir, first, second)
		_, err = Images(dir)
		require.ErrorContains(t, err, "what to scan is ambiguous")
	})
	t.Run("digest that is a path", func(t *testing.T) {
		outside := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(outside, "secret"), []byte(`{"manifests":[]}`), 0o644))
		dir := filepath.Join(outside, "layout")
		require.NoError(t, os.MkdirAll(filepath.Join(dir, "blobs", "sha256"), 0o755))
		for _, mediaType := range []string{ociImageSpecV1.MediaTypeImageIndex, ociImageSpecV1.MediaTypeImageManifest} {
			writeIndex(t, dir, ociImageSpecV1.Descriptor{MediaType: mediaType, Digest: "sha256:../../../secret"})
			_, err := Images(dir)
			require.ErrorContains(t, err, "digest")
		}
	})
}

func TestSelect(t *testing.T) {
	dir, description := extracted(t, 2)
	images, err := Images(dir)
	require.NoError(t, err)
	require.Len(t, images, 2)

	// Every image can be selected, in any order: the blobs stay in place.
	for _, selected := range []int{1, 0, 1} {
		require.NoError(t, Select(dir, images[selected]))

		index := readIndex(t, dir)
		require.Equal(t, ociImageSpecV1.MediaTypeImageIndex, index.MediaType)
		require.Equal(t, 2, index.SchemaVersion)
		require.Equal(t, []ociImageSpecV1.Descriptor{images[selected].Descriptor}, index.Manifests)

		narrowed, err := Images(dir)
		require.NoError(t, err)
		require.Equal(t, expected(description, selected), summary(narrowed))

		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		names := make([]string, len(entries))
		for i, entry := range entries {
			names[i] = entry.Name()
		}
		require.ElementsMatch(t, []string{"blobs", "index.json", "oci-layout"}, names, "nothing is left behind")
	}

	require.Error(t, Select(filepath.Join(dir, "missing"), images[0]))
}

type entry struct {
	header  tar.Header
	content string
}

func archive(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := tar.NewWriter(&buffer)
	for _, e := range entries {
		header := e.header
		if header.Typeflag == 0 {
			header.Typeflag = tar.TypeReg
		}
		if header.Mode == 0 {
			header.Mode = 0o644
		}
		header.Size = int64(len(e.content))
		require.NoError(t, writer.WriteHeader(&header))
		_, err := writer.Write([]byte(e.content))
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())
	return buffer.Bytes()
}

func gzipped(t *testing.T, data []byte) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := gzip.NewWriter(&buffer)
	_, err := writer.Write(data)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	return buffer.Bytes()
}

func TestExtract(t *testing.T) {
	content := archive(t,
		entry{header: tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755}},
		entry{header: tar.Header{Name: "./oci-layout"}, content: "{}"},
		entry{header: tar.Header{Name: "blobs/", Typeflag: tar.TypeDir, Mode: 0o755}},
		entry{header: tar.Header{Name: "blobs/sha256/abc"}, content: "blob"},
		entry{header: tar.Header{Name: "no/directory/entry/file"}, content: "deep"},
		entry{header: tar.Header{Name: "bin/tool", Mode: 0o4777}, content: "#!"},
		entry{header: tar.Header{Name: "blobs/sha256/abc"}, content: "blob again"},
	)
	tests := []struct {
		name string
		blob blob.ReadOnlyBlob
	}{
		{"tar", direct.NewFromBytes(content)},
		{"tar with media type", direct.NewFromBytes(content, direct.WithMediaType(layout.MediaTypeOCIImageLayoutTarV1))},
		{"gzip named by the media type", direct.NewFromBytes(gzipped(t, content), direct.WithMediaType(layout.MediaTypeOCIImageLayoutTarGzipV1))},
		{"gzip the media type does not name", direct.NewFromBytes(gzipped(t, content), direct.WithMediaType("application/x-tar"))},
		{"gzip without media type", blob.ReadOnlyBlobFunc(func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(gzipped(t, content))), nil
		})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "not", "yet", "there")
			require.NoError(t, Extract(t.Context(), tt.blob, dir))

			for name, want := range map[string]string{
				"oci-layout":              "{}",
				"blobs/sha256/abc":        "blob again",
				"no/directory/entry/file": "deep",
				"bin/tool":                "#!",
			} {
				got, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(name)))
				require.NoError(t, err)
				require.Equal(t, want, string(got), name)
			}
			if runtime.GOOS != "windows" {
				info, err := os.Stat(filepath.Join(dir, "bin", "tool"))
				require.NoError(t, err)
				require.Equal(t, os.FileMode(0o755), info.Mode(), "permission bits are kept, setuid and world-writable are not")
			}
		})
	}
}

func TestExtractRejectsNamesThatLeaveTheDirectory(t *testing.T) {
	names := []string{"../evil", "a/../../evil", "a/../b", "/etc/evil", "..", "a/..", ""}
	if runtime.GOOS == "windows" {
		names = append(names, `C:\evil`, `..\evil`, `a\..\..\evil`, "NUL")
	}
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			dir := filepath.Join(parent, "layout")
			// The entries before the offending one are extracted, nothing else is.
			content := archive(t,
				entry{header: tar.Header{Name: "ok"}, content: "ok"},
				entry{header: tar.Header{Name: name}, content: "evil"},
				entry{header: tar.Header{Name: "after"}, content: "after"},
			)
			require.Error(t, Extract(t.Context(), direct.NewFromBytes(content), dir))

			entries, err := os.ReadDir(parent)
			require.NoError(t, err)
			require.Len(t, entries, 1, "nothing is written beside the directory")
			entries, err = os.ReadDir(dir)
			require.NoError(t, err)
			require.Len(t, entries, 1)
			require.Equal(t, "ok", entries[0].Name())
		})
	}
}

func TestExtractSkipsLinksAndSpecialFiles(t *testing.T) {
	parent := t.TempDir()
	outside := filepath.Join(parent, "outside")
	require.NoError(t, os.Mkdir(outside, 0o755))
	dir := filepath.Join(parent, "layout")

	content := archive(t,
		entry{header: tar.Header{Name: "escape", Typeflag: tar.TypeSymlink, Linkname: outside}},
		entry{header: tar.Header{Name: "escape/file"}, content: "through the link"},
		entry{header: tar.Header{Name: "relative", Typeflag: tar.TypeSymlink, Linkname: "../outside"}},
		entry{header: tar.Header{Name: "relative/file"}, content: "through the link"},
		entry{header: tar.Header{Name: "target"}, content: "target"},
		entry{header: tar.Header{Name: "hard", Typeflag: tar.TypeLink, Linkname: "target"}},
		entry{header: tar.Header{Name: "device", Typeflag: tar.TypeChar}},
		entry{header: tar.Header{Name: "pipe", Typeflag: tar.TypeFifo}},
	)
	require.NoError(t, Extract(t.Context(), direct.NewFromBytes(content), dir))

	entries, err := os.ReadDir(outside)
	require.NoError(t, err)
	require.Empty(t, entries, "nothing is written through a link")

	// What would have been a link is the directory of the file "below" it.
	for _, name := range []string{"escape", "relative"} {
		info, err := os.Lstat(filepath.Join(dir, name))
		require.NoError(t, err)
		require.True(t, info.IsDir(), name)
	}
	for _, name := range []string{"hard", "device", "pipe"} {
		require.NoFileExists(t, filepath.Join(dir, name))
	}
	require.FileExists(t, filepath.Join(dir, "target"))
}

func TestExtractDoesNotFollowALinkThatIsAlreadyThere(t *testing.T) {
	parent := t.TempDir()
	outside := filepath.Join(parent, "outside")
	require.NoError(t, os.Mkdir(outside, 0o755))
	dir := filepath.Join(parent, "layout")
	require.NoError(t, os.Mkdir(dir, 0o755))
	if err := os.Symlink(outside, filepath.Join(dir, "blobs")); err != nil {
		t.Skipf("symbolic links cannot be created here: %v", err)
	}

	content := archive(t, entry{header: tar.Header{Name: "blobs/file"}, content: "x"})
	require.Error(t, Extract(t.Context(), direct.NewFromBytes(content), dir))
	entries, err := os.ReadDir(outside)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestExtractErrors(t *testing.T) {
	valid := archive(t, entry{header: tar.Header{Name: "file"}, content: strings.Repeat("content", 1000)})

	t.Run("not a tar", func(t *testing.T) {
		err := Extract(t.Context(), direct.NewFromBytes(bytes.Repeat([]byte("not a tar "), 100)), t.TempDir())
		require.ErrorContains(t, err, "extract tar")
	})
	t.Run("truncated tar", func(t *testing.T) {
		err := Extract(t.Context(), direct.NewFromBytes(valid[:2000]), t.TempDir())
		require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	})
	t.Run("truncated gzip", func(t *testing.T) {
		compressed := gzipped(t, valid)
		err := Extract(t.Context(), direct.NewFromBytes(compressed[:len(compressed)-12]), t.TempDir())
		require.Error(t, err)
	})
	t.Run("blob cannot be read", func(t *testing.T) {
		err := Extract(t.Context(), blob.ReadOnlyBlobFunc(func() (io.ReadCloser, error) { return nil, io.ErrClosedPipe }), t.TempDir())
		require.ErrorIs(t, err, io.ErrClosedPipe)
	})
	t.Run("cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		dir := t.TempDir()
		err := Extract(ctx, direct.NewFromBytes(valid), dir)
		require.ErrorIs(t, err, context.Canceled)
		require.NoFileExists(t, filepath.Join(dir, "file"))
	})
	t.Run("file where a directory is", func(t *testing.T) {
		content := archive(t,
			entry{header: tar.Header{Name: "a/b"}, content: "x"},
			entry{header: tar.Header{Name: "a"}, content: "x"},
		)
		require.Error(t, Extract(t.Context(), direct.NewFromBytes(content), t.TempDir()))
	})
	t.Run("empty", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, Extract(t.Context(), direct.NewFromBytes(nil), dir))
		_, err := Images(dir)
		require.Error(t, err)
	})
}

// TestRealLayout runs against a layout tar that is not part of the repository, for
// example real "docker buildx build -o type=oci" output. ODG_OCI_LAYOUT names the file;
// the test expects the two platforms linux/amd64 and linux/arm64.
func TestRealLayout(t *testing.T) {
	path := os.Getenv("ODG_OCI_LAYOUT")
	if path == "" {
		t.Skip("ODG_OCI_LAYOUT is not set")
	}
	dir := filepath.Join(t.TempDir(), "layout")
	require.NoError(t, Extract(t.Context(), blob.ReadOnlyBlobFunc(func() (io.ReadCloser, error) { return os.Open(path) }), dir))

	images, err := Images(dir)
	require.NoError(t, err)
	require.Len(t, images, 2)
	require.Equal(t, "linux/amd64", images[0].Platform)
	require.Equal(t, "linux/arm64", images[1].Platform)
	for _, image := range images {
		t.Logf("%s %s", image.Platform, image.Digest)
		require.NoError(t, digest.Digest(image.Digest).Validate())
		require.NoError(t, Select(dir, image))
		require.Equal(t, []ociImageSpecV1.Descriptor{image.Descriptor}, readIndex(t, dir).Manifests)
	}
}

func TestExtractWithMaxBytes(t *testing.T) {
	// 3000 bytes of file content that compress to almost nothing.
	content := archive(t,
		entry{header: tar.Header{Name: "dir/", Typeflag: tar.TypeDir, Mode: 0o755}},
		entry{header: tar.Header{Name: "dir/a"}, content: strings.Repeat("a", 1000)},
		entry{header: tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "dir/a"}},
		entry{header: tar.Header{Name: "b"}, content: strings.Repeat("b", 2000)},
	)
	compressed := gzipped(t, content)
	require.Less(t, len(compressed), 1000)

	for _, limit := range []int64{0, 3000, 1 << 30} {
		require.NoError(t, Extract(t.Context(), direct.NewFromBytes(compressed), t.TempDir(), WithMaxBytes(limit)), limit)
	}
	for _, limit := range []int64{1, 999, 1000, 2999} {
		dir := t.TempDir()
		err := Extract(t.Context(), direct.NewFromBytes(compressed), dir, WithMaxBytes(limit))
		var tooLarge *TooLargeError
		require.ErrorAs(t, err, &tooLarge, limit)
		require.Equal(t, limit, tooLarge.Limit)
		require.ErrorContains(t, err, fmt.Sprintf("archive unpacks to more than %d bytes", limit))

		// Nothing of the entry that goes over the limit is written.
		var written int64
		require.NoError(t, filepath.WalkDir(dir, func(_ string, entry os.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			info, err := entry.Info()
			written += info.Size()
			return err
		}))
		require.LessOrEqual(t, written, limit)
	}
}
