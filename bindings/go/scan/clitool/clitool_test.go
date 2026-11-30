package clitool

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/blob"
	"ocm.software/open-component-model/bindings/go/blob/direct"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/internal/benchdata"
	"ocm.software/open-component-model/bindings/go/scan/ocilayout"
)

// helperMode makes the test binary act as a command-line tool, see TestMain.
const helperMode = "CLITOOL_TEST_HELPER"

func TestMain(m *testing.M) {
	switch os.Getenv(helperMode) {
	case "":
		os.Exit(m.Run())
	case "echo":
		_, _ = os.Stdout.WriteString(strings.Join(os.Args[1:], " ") + "|" + os.Getenv("CLITOOL_TEST_VALUE") + "|" + os.Getenv("CLITOOL_TEST_INHERITED"))
	case "fail":
		_, _ = os.Stdout.WriteString("half a document")
		_, _ = os.Stderr.WriteString("FATAL\tdatabase is corrupted\n")
		os.Exit(3)
	case "noisy":
		_, _ = os.Stderr.WriteString(strings.Repeat("warning: something\n", 1000) + "FATAL\tthe reason\n")
		os.Exit(1)
	case "large":
		_, _ = os.Stdout.Write(bytes.Repeat([]byte("0123456789abcdef"), 1<<16))
	case "sleep":
		_, _ = os.Stderr.WriteString("started\n")
		time.Sleep(time.Minute)
	}
	os.Exit(0)
}

// tool returns the environment that makes the test binary run as a tool in mode.
func tool(mode string) (binary string, env []string) {
	return os.Args[0], []string{helperMode + "=" + mode}
}

func layoutBlob(t *testing.T, platforms int) (blob.ReadOnlyBlob, benchdata.Layout) {
	t.Helper()
	var archive bytes.Buffer
	description, err := benchdata.OCILayout(&archive, platforms, 0)
	require.NoError(t, err)
	return direct.NewFromBytes(archive.Bytes(), direct.WithMediaType(description.MediaType)), description
}

func archiveBlob(t *testing.T, compress bool, files map[string]string) blob.ReadOnlyBlob {
	t.Helper()
	var buffer bytes.Buffer
	writer := tar.NewWriter(&buffer)
	for name, content := range files {
		require.NoError(t, writer.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644, Size: int64(len(content))}))
		_, err := writer.Write([]byte(content))
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())
	if !compress {
		return direct.NewFromBytes(buffer.Bytes(), direct.WithMediaType("application/x-tar"))
	}
	var compressed bytes.Buffer
	zipper := gzip.NewWriter(&compressed)
	_, err := zipper.Write(buffer.Bytes())
	require.NoError(t, err)
	require.NoError(t, zipper.Close())
	return direct.NewFromBytes(compressed.Bytes(), direct.WithMediaType("application/x-tar+gzip"))
}

func requireEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestUnitsOfSBOMs(t *testing.T) {
	tempDir := t.TempDir()
	units, cleanup, err := Units(t.Context(), scan.Target{Kind: scan.TargetKindSBOM, Parts: []scan.Part{
		{Platform: "linux/arm64", Content: direct.NewFromBytes([]byte(`{"bomFormat":"CycloneDX","serialNumber":"arm64"}`))},
		{Platform: "linux/amd64", Content: direct.NewFromBytes([]byte(`{"spdxVersion":"SPDX-2.3"}`))},
		{Content: direct.NewFromBytes([]byte(`{}`))},
	}}, tempDir)
	require.NoError(t, err)
	require.Len(t, units, 3)

	// One file per part, in part order: results are reported in that order.
	for i, want := range []struct{ platform, content string }{
		{"linux/arm64", `{"bomFormat":"CycloneDX","serialNumber":"arm64"}`},
		{"linux/amd64", `{"spdxVersion":"SPDX-2.3"}`},
		{"", `{}`},
	} {
		require.Equal(t, scan.TargetKindSBOM, units[i].Kind)
		require.Equal(t, want.platform, units[i].Platform)
		require.Empty(t, units[i].Digest)
		require.NoError(t, units[i].Activate())
		data, err := os.ReadFile(units[i].Path)
		require.NoError(t, err)
		require.Equal(t, want.content, string(data))
		require.Equal(t, ".json", filepath.Ext(units[i].Path))
	}
	require.NotEqual(t, units[0].Path, units[1].Path)

	cleanup()
	requireEmpty(t, tempDir)
	cleanup()
}

func TestUnitsOfAnOCILayout(t *testing.T) {
	tempDir := t.TempDir()
	content, description := layoutBlob(t, 3)
	units, cleanup, err := Units(t.Context(), scan.Target{Kind: scan.TargetKindOCILayout, Parts: []scan.Part{{Content: content}}}, tempDir)
	require.NoError(t, err)
	defer cleanup()

	// One unit per image, sorted by platform; index order is amd64, arm64, arm/v7.
	require.Len(t, units, 3)
	for i, image := range []benchdata.Image{description.Images[0], description.Images[2], description.Images[1]} {
		require.Equal(t, scan.TargetKindOCILayout, units[i].Kind)
		require.Equal(t, image.Platform, units[i].Platform)
		require.Equal(t, image.Digest, units[i].Digest)
		require.Equal(t, units[0].Path, units[i].Path, "the images share the unpacked layout")
	}

	// Activate narrows the layout to the unit's image, in any order.
	for _, i := range []int{2, 0, 1, 0} {
		require.NoError(t, units[i].Activate())
		images, err := ocilayout.Images(units[i].Path)
		require.NoError(t, err)
		require.Len(t, images, 1)
		require.Equal(t, units[i].Digest, images[0].Digest)
		require.Equal(t, units[i].Platform, images[0].Platform)
	}

	cleanup()
	requireEmpty(t, tempDir)
}

func TestUnitsOfAnArchive(t *testing.T) {
	for _, compress := range []bool{false, true} {
		tempDir := t.TempDir()
		content := archiveBlob(t, compress, map[string]string{
			"lib/apk/db/installed": "P:musl\n",
			"usr/bin/tool":         "#!/bin/sh\n",
		})
		units, cleanup, err := Units(t.Context(), scan.Target{Kind: scan.TargetKindArchive, Parts: []scan.Part{{Content: content}}}, tempDir)
		require.NoError(t, err)
		require.Len(t, units, 1)
		require.Equal(t, scan.TargetKindArchive, units[0].Kind)
		require.Empty(t, units[0].Platform)
		require.Empty(t, units[0].Digest)
		require.NoError(t, units[0].Activate())

		data, err := os.ReadFile(filepath.Join(units[0].Path, "lib", "apk", "db", "installed"))
		require.NoError(t, err)
		require.Equal(t, "P:musl\n", string(data))
		require.FileExists(t, filepath.Join(units[0].Path, "usr", "bin", "tool"))

		cleanup()
		requireEmpty(t, tempDir)
	}
}

func TestUnitsBoundWhatIsUnpacked(t *testing.T) {
	layoutContent, _ := layoutBlob(t, 2)
	tests := []struct {
		name   string
		target scan.Target
	}{
		{"archive", scan.Target{Kind: scan.TargetKindArchive, Parts: []scan.Part{{
			Content: archiveBlob(t, true, map[string]string{"zeros": strings.Repeat("\x00", 1<<20)}),
		}}}},
		{"oci layout", scan.Target{Kind: scan.TargetKindOCILayout, Parts: []scan.Part{{Content: layoutContent}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tempDir := t.TempDir()
			units, cleanup, err := Units(t.Context(), tt.target, tempDir, ocilayout.WithMaxBytes(100))
			var tooLarge *ocilayout.TooLargeError
			require.ErrorAs(t, err, &tooLarge)
			require.Nil(t, units)
			cleanup()
			requireEmpty(t, tempDir)

			units, cleanup, err = Units(t.Context(), tt.target, tempDir, ocilayout.WithMaxBytes(1<<30))
			require.NoError(t, err)
			require.NotEmpty(t, units)
			cleanup()
		})
	}
}

func TestUnitsOfAFile(t *testing.T) {
	tempDir := t.TempDir()
	content := bytes.Repeat([]byte{0x7f, 'E', 'L', 'F'}, 100_000)
	units, cleanup, err := Units(t.Context(), scan.Target{Kind: scan.TargetKindFile, Parts: []scan.Part{{Content: direct.NewFromBytes(content)}}}, tempDir)
	require.NoError(t, err)
	require.Len(t, units, 1)
	require.Equal(t, scan.TargetKindFile, units[0].Kind)
	require.NoError(t, units[0].Activate())

	data, err := os.ReadFile(units[0].Path)
	require.NoError(t, err)
	require.Equal(t, content, data)

	cleanup()
	requireEmpty(t, tempDir)
}

func TestUnitsErrors(t *testing.T) {
	content := direct.NewFromBytes([]byte("{}"))
	broken := errors.New("content is gone")
	unreadable := blob.ReadOnlyBlobFunc(func() (io.ReadCloser, error) { return nil, broken })
	layoutWithoutImages := archiveBlob(t, false, map[string]string{"index.json": `{"schemaVersion":2,"manifests":[]}`})

	tests := []struct {
		name        string
		target      scan.Target
		wantIs      error
		wantMessage string
	}{
		{"unknown kind", scan.Target{Kind: "directory", Parts: []scan.Part{{Content: content}}}, scan.ErrUnsupported, `target kind "directory"`},
		{"no kind", scan.Target{Parts: []scan.Part{{Content: content}}}, scan.ErrUnsupported, ""},
		{"no parts", scan.Target{Kind: scan.TargetKindSBOM}, nil, "sbom target has no parts"},
		{"two layouts", scan.Target{Kind: scan.TargetKindOCILayout, Parts: []scan.Part{{Content: content}, {Content: content}}}, nil, "oci_layout target has 2 parts, exactly one is expected"},
		{"two archives", scan.Target{Kind: scan.TargetKindArchive, Parts: []scan.Part{{Content: content}, {Content: content}}}, nil, "exactly one is expected"},
		{"two files", scan.Target{Kind: scan.TargetKindFile, Parts: []scan.Part{{Content: content}, {Content: content}}}, nil, "exactly one is expected"},
		{"part without content", scan.Target{Kind: scan.TargetKindSBOM, Parts: []scan.Part{{Content: content}, {}}}, nil, "part 1 of the sbom target has no content"},
		{"unreadable sbom", scan.Target{Kind: scan.TargetKindSBOM, Parts: []scan.Part{{Content: content}, {Content: unreadable}}}, broken, "lay out sbom part 1"},
		{"unreadable file", scan.Target{Kind: scan.TargetKindFile, Parts: []scan.Part{{Content: unreadable}}}, broken, "lay out file"},
		{"unreadable layout", scan.Target{Kind: scan.TargetKindOCILayout, Parts: []scan.Part{{Content: unreadable}}}, broken, "lay out oci layout"},
		{"unreadable archive", scan.Target{Kind: scan.TargetKindArchive, Parts: []scan.Part{{Content: unreadable}}}, broken, "lay out archive"},
		{"layout that is no tar", scan.Target{Kind: scan.TargetKindOCILayout, Parts: []scan.Part{{Content: direct.NewFromBytes(bytes.Repeat([]byte("x"), 2048))}}}, nil, "lay out oci layout"},
		{"layout without images", scan.Target{Kind: scan.TargetKindOCILayout, Parts: []scan.Part{{Content: layoutWithoutImages}}}, nil, "oci layout contains no image manifest"},
		{"archive that leaves its directory", scan.Target{Kind: scan.TargetKindArchive, Parts: []scan.Part{{Content: archiveBlob(t, false, map[string]string{"../evil": "x"})}}}, nil, "leaves the archive"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tempDir := t.TempDir()
			units, cleanup, err := Units(t.Context(), tt.target, tempDir)
			require.Error(t, err)
			if tt.wantIs != nil {
				require.ErrorIs(t, err, tt.wantIs)
			}
			require.ErrorContains(t, err, tt.wantMessage)
			require.Nil(t, units)
			require.NotNil(t, cleanup, "cleanup can always be deferred")
			requireEmpty(t, tempDir)
			cleanup()
		})
	}

	t.Run("cancelled", func(t *testing.T) {
		tempDir := t.TempDir()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		for _, kind := range []scan.TargetKind{scan.TargetKindSBOM, scan.TargetKindFile, scan.TargetKindArchive, scan.TargetKindOCILayout} {
			layoutContent, _ := layoutBlob(t, 1)
			_, _, err := Units(ctx, scan.Target{Kind: kind, Parts: []scan.Part{{Content: layoutContent}}}, tempDir)
			require.ErrorIs(t, err, context.Canceled, kind)
		}
		requireEmpty(t, tempDir)
	})
	t.Run("temp dir is missing", func(t *testing.T) {
		_, cleanup, err := Units(t.Context(), scan.Target{Kind: scan.TargetKindFile, Parts: []scan.Part{{Content: content}}}, filepath.Join(t.TempDir(), "missing"))
		require.Error(t, err)
		cleanup()
	})
}

func TestRun(t *testing.T) {
	t.Setenv("CLITOOL_TEST_INHERITED", "inherited")

	t.Run("output, arguments and environment", func(t *testing.T) {
		binary, env := tool("echo")
		stdout, err := Run(t.Context(), time.Minute, append(env, "CLITOOL_TEST_VALUE=value"), binary, "image", "--input", "a path")
		require.NoError(t, err)
		require.Equal(t, "image --input a path|value|inherited", string(stdout))
	})
	t.Run("no timeout", func(t *testing.T) {
		binary, env := tool("echo")
		stdout, err := Run(t.Context(), 0, env, binary)
		require.NoError(t, err)
		require.Equal(t, "||inherited", string(stdout))
	})
	t.Run("large output", func(t *testing.T) {
		binary, env := tool("large")
		stdout, err := Run(t.Context(), time.Minute, env, binary)
		require.NoError(t, err)
		require.Len(t, stdout, 1<<20)
	})
	t.Run("exit status", func(t *testing.T) {
		binary, env := tool("fail")
		stdout, err := Run(t.Context(), time.Minute, env, binary)
		require.Nil(t, stdout, "the output of a failed tool is not a result")
		var toolErr *scan.ToolError
		require.ErrorAs(t, err, &toolErr)
		require.Equal(t, "FATAL\tdatabase is corrupted", toolErr.Stderr)
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit)
		require.Equal(t, 3, exit.ExitCode())
		require.NotErrorIs(t, err, context.DeadlineExceeded)
	})
	t.Run("only the end of the error output is kept", func(t *testing.T) {
		binary, env := tool("noisy")
		_, err := Run(t.Context(), time.Minute, env, binary)
		var toolErr *scan.ToolError
		require.ErrorAs(t, err, &toolErr)
		require.LessOrEqual(t, len(toolErr.Stderr), scan.MaxToolErrorOutput)
		require.True(t, strings.HasSuffix(toolErr.Stderr, "FATAL\tthe reason"), toolErr.Stderr)
	})
	t.Run("timeout", func(t *testing.T) {
		binary, env := tool("sleep")
		started := time.Now()
		_, err := Run(t.Context(), 300*time.Millisecond, env, binary)
		require.Less(t, time.Since(started), 30*time.Second)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		var toolErr *scan.ToolError
		require.ErrorAs(t, err, &toolErr)
		require.Equal(t, "started", toolErr.Stderr)
	})
	t.Run("cancelled", func(t *testing.T) {
		binary, env := tool("sleep")
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(300*time.Millisecond, cancel)
		started := time.Now()
		_, err := Run(ctx, time.Minute, env, binary)
		require.Less(t, time.Since(started), 30*time.Second)
		require.ErrorIs(t, err, context.Canceled)
		var toolErr *scan.ToolError
		require.ErrorAs(t, err, &toolErr)
	})
	t.Run("tool that does not exist", func(t *testing.T) {
		_, err := Run(t.Context(), time.Minute, nil, "clitool-test-no-such-tool")
		require.ErrorIs(t, err, exec.ErrNotFound)
		var toolErr *scan.ToolError
		require.NotErrorAs(t, err, &toolErr, "a tool that never ran did not fail")
		require.ErrorContains(t, err, "start clitool-test-no-such-tool")
	})
}

func TestTailKeepsTheEnd(t *testing.T) {
	end := tail{limit: 8}
	for _, chunk := range []string{"0123", "4567", "89ab", "cdef", "gh", "", "ijklmnopqrstuvwxyz"} {
		n, err := end.Write([]byte(chunk))
		require.NoError(t, err)
		require.Equal(t, len(chunk), n)
		require.LessOrEqual(t, len(end.data), 16)
	}
	require.True(t, bytes.HasSuffix(end.data, []byte("stuvwxyz")))
}

func TestCycloneDXResult(t *testing.T) {
	const components, perComponent = 1000, 0.2
	document := benchdata.CycloneDX(components, perComponent)
	// The generator leaves every 97th vulnerability without anything to rate it by.
	wantUnrated := benchdata.Vulnerabilities(components, perComponent) / benchdata.UnratedEvery
	require.Positive(t, wantUnrated)

	t.Run("image of a layout", func(t *testing.T) {
		unit := Unit{Kind: scan.TargetKindOCILayout, Platform: "linux/arm64", Digest: "sha256:abc", Path: "/layout"}
		result, unrated, err := CycloneDXResult(unit, document)
		require.NoError(t, err)
		require.Equal(t, wantUnrated, unrated)
		require.Equal(t, "linux/arm64", result.Platform, "the platform is the unit's, never the tool's")
		require.Equal(t, "sha256:abc", result.Digest)
		require.NotEmpty(t, result.Vulnerabilities)
		require.Empty(t, result.Other)

		// The document without its vulnerabilities is the inventory of the image.
		require.NotNil(t, result.SBOM)
		require.Equal(t, scan.SBOMFormatCycloneDX, result.SBOM.Format)
		require.Contains(t, string(result.SBOM.Document), `"components"`)
		require.NotContains(t, string(result.SBOM.Document), `"vulnerabilities"`)
		require.Less(t, len(result.SBOM.Document), len(document))

		// Matching that inventory again gives no findings but stays a valid document.
		again, unrated, err := CycloneDXResult(Unit{Kind: scan.TargetKindSBOM}, result.SBOM.Document)
		require.NoError(t, err)
		require.Zero(t, unrated)
		require.Empty(t, again.Vulnerabilities)
	})
	for _, kind := range []scan.TargetKind{scan.TargetKindArchive, scan.TargetKindFile} {
		t.Run(string(kind), func(t *testing.T) {
			result, _, err := CycloneDXResult(Unit{Kind: kind}, document)
			require.NoError(t, err)
			require.NotNil(t, result.SBOM)
			require.Empty(t, result.Platform)
		})
	}
	t.Run("sbom", func(t *testing.T) {
		result, unrated, err := CycloneDXResult(Unit{Kind: scan.TargetKindSBOM, Platform: "linux/amd64"}, document)
		require.NoError(t, err)
		require.Equal(t, wantUnrated, unrated)
		require.Equal(t, "linux/amd64", result.Platform)
		require.NotEmpty(t, result.Vulnerabilities)
		require.Nil(t, result.SBOM, "the caller already has the SBOM it sent")
	})
	t.Run("output that is no document", func(t *testing.T) {
		_, _, err := CycloneDXResult(Unit{Kind: scan.TargetKindOCILayout, Platform: "linux/amd64"}, []byte("2026-11-27 INFO scanning"))
		require.ErrorContains(t, err, "output for oci_layout linux/amd64")
		_, _, err = CycloneDXResult(Unit{Kind: scan.TargetKindFile}, nil)
		require.ErrorContains(t, err, "output for file")
	})
}

// A tool may resolve a relative path against something other than the working
// directory, so units have absolute paths also when they are laid out under a relative
// directory.
func TestUnitsHaveAbsolutePaths(t *testing.T) {
	layoutContent, _ := layoutBlob(t, 2)
	targets := []scan.Target{
		{Kind: scan.TargetKindSBOM, Parts: []scan.Part{{Content: direct.NewFromBytes([]byte(`{}`))}, {Content: direct.NewFromBytes([]byte(`{}`))}}},
		{Kind: scan.TargetKindOCILayout, Parts: []scan.Part{{Content: layoutContent}}},
		{Kind: scan.TargetKindArchive, Parts: []scan.Part{{Content: archiveBlob(t, false, map[string]string{"bin/tool": "tool"})}}},
		{Kind: scan.TargetKindFile, Parts: []scan.Part{{Content: direct.NewFromBytes([]byte("tool"))}}},
	}

	base := t.TempDir()
	t.Chdir(base)
	require.NoError(t, os.Mkdir("work", 0o750))
	for _, target := range targets {
		t.Run(string(target.Kind), func(t *testing.T) {
			units, cleanup, err := Units(t.Context(), target, "work")
			require.NoError(t, err)
			require.NotEmpty(t, units)
			for _, unit := range units {
				require.True(t, filepath.IsAbs(unit.Path), unit.Path)
				require.NoError(t, unit.Activate())
				_, err := os.Stat(unit.Path)
				require.NoError(t, err)
			}
			cleanup()
			requireEmpty(t, filepath.Join(base, "work"))
		})
	}
}
