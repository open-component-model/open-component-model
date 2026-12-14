package conformance

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	godigest "github.com/opencontainers/go-digest"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"ocm.software/open-component-model/bindings/go/blob/inmemory"
	"ocm.software/open-component-model/bindings/go/ctf"
	ctfv1 "ocm.software/open-component-model/bindings/go/ctf/index/v1"
	componentconfig "ocm.software/open-component-model/bindings/go/oci/spec/config/component"
)

const ocmv1Version = "1.0.0-RC1"

type ocmv1Descriptor struct {
	Component struct {
		Name      string `json:"name"`
		Version   string `json:"version"`
		Resources []struct {
			Name   string         `json:"name"`
			Digest map[string]any `json:"digest"`
			Access map[string]any `json:"access"`
		} `json:"resources"`
	} `json:"component"`
	Signatures []struct {
		Name      string         `json:"name"`
		Digest    map[string]any `json:"digest"`
		Signature map[string]any `json:"signature"`
	} `json:"signatures"`
}

func newCompatibilityConfig(t *testing.T) string {
	t.Helper()
	r := require.New(t)

	if os.Getenv("OCM_V1_BIN") == "" || os.Getenv("OCM_V2_BIN") == "" {
		t.Skip("run through task conformance/compatibility:run with both CLI binaries")
	}

	path := filepath.Join(t.TempDir(), "config.yaml")
	r.NoError(os.WriteFile(path, []byte("type: generic.config.ocm.software/v1\nconfigurations: []\n"), 0o600))
	return path
}

func runOCMv2Command(t *testing.T, configPath string, arguments ...string) []byte {
	t.Helper()
	r := require.New(t)
	binary := os.Getenv("OCM_V2_BIN")
	command := exec.CommandContext(t.Context(), binary, append(arguments, "--config", configPath, "--loglevel", "error")...)
	output, err := command.CombinedOutput()
	r.NoError(err, "%s", output)

	return output
}

func readCompatDescriptor(t *testing.T, configPath, reference string) ocmv1Descriptor {
	t.Helper()
	r := require.New(t)
	output := runOCMv2Command(t, configPath, "get", "cv", reference, "-o", "json")
	var descriptors []ocmv1Descriptor
	r.NoError(json.Unmarshal(output, &descriptors))
	r.Len(descriptors, 1)

	return descriptors[0]
}

func runCompatibilityTool(t *testing.T, binary string, arguments ...string) []byte {
	t.Helper()
	command := exec.CommandContext(t.Context(), binary, arguments...)
	output, err := command.CombinedOutput()
	require.NoError(t, err, "%s %v: %s", binary, arguments, output)

	return output
}

// rewriteCompatDescriptor mutates the component descriptor YAML of the tagged
// artifact in an OCM v1 CTF and republishes the layer, config, manifest, and index.
func rewriteCompatDescriptor(t *testing.T, ctfPath, tag string, mutate func(document map[string]any, rawYAML []byte)) {
	t.Helper()
	r := require.New(t)
	ctx := t.Context()

	archive, err := ctf.OpenCTFFromOSPath(ctfPath, ctf.O_RDWR)
	r.NoError(err)

	index, err := archive.GetIndex(ctx)
	r.NoError(err)
	artifacts := index.GetArtifacts()
	tagged := -1
	for i, artifact := range artifacts {
		if artifact.Tag == tag {
			tagged = i
		}
	}
	r.GreaterOrEqual(tagged, 0, "no artifact tagged %s in %v", tag, artifacts)

	manifest := readCompatJSONBlob[ociImageSpecV1.Manifest](t, archive, artifacts[tagged].Digest)
	layerIndex := -1
	for i, layer := range manifest.Layers {
		if strings.Contains(layer.MediaType, "component-descriptor") {
			layerIndex = i
			break
		}
	}
	r.GreaterOrEqual(layerIndex, 0, "no component descriptor layer in %v", manifest.Layers)

	name, descriptorYAML := readCompatDescriptorTar(t, archive, manifest.Layers[layerIndex].Digest.String())
	var document map[string]any
	r.NoError(yaml.Unmarshal(descriptorYAML, &document))
	mutate(document, descriptorYAML)
	rewritten, err := yaml.Marshal(document)
	r.NoError(err)

	layerData := compatDescriptorTar(t, name, rewritten)
	r.NoError(archive.SaveBlob(ctx, inmemory.New(bytes.NewReader(layerData))))
	manifest.Layers[layerIndex].Digest = godigest.FromBytes(layerData)
	manifest.Layers[layerIndex].Size = int64(len(layerData))

	// The OCM component config points at the descriptor layer, so it must move with it.
	configData, configDescriptor, err := componentconfig.New(manifest.Layers[layerIndex])
	r.NoError(err)
	r.NoError(archive.SaveBlob(ctx, inmemory.New(bytes.NewReader(configData))))
	manifest.Config = configDescriptor

	manifestData, err := json.Marshal(manifest)
	r.NoError(err)
	r.NoError(archive.SaveBlob(ctx, inmemory.New(bytes.NewReader(manifestData))))

	artifacts[tagged].Digest = godigest.FromBytes(manifestData).String()
	rewrittenIndex := ctfv1.NewIndex()
	for _, artifact := range artifacts {
		rewrittenIndex.AddArtifact(artifact)
	}
	r.NoError(archive.SetIndex(ctx, rewrittenIndex))
}

func readCompatJSONBlob[T any](t *testing.T, archive ctf.CTF, digest string) T {
	t.Helper()
	r := require.New(t)

	blob, err := archive.GetBlob(t.Context(), digest)
	r.NoError(err)
	reader, err := blob.ReadCloser()
	r.NoError(err)
	t.Cleanup(func() { r.NoError(reader.Close()) })
	data, err := io.ReadAll(reader)
	r.NoError(err)

	var decoded T
	r.NoError(json.Unmarshal(data, &decoded))

	return decoded
}

// readCompatDescriptorTar returns the name and the content of the single file in the component
// descriptor layer, which OCM v1 stores as a tar archive.
func readCompatDescriptorTar(t *testing.T, archive ctf.CTF, digest string) (string, []byte) {
	t.Helper()
	r := require.New(t)

	blob, err := archive.GetBlob(t.Context(), digest)
	r.NoError(err)
	reader, err := blob.ReadCloser()
	r.NoError(err)
	t.Cleanup(func() { r.NoError(reader.Close()) })

	tarReader := tar.NewReader(reader)
	for {
		header, err := tarReader.Next()
		if err == io.EOF {
			break
		}
		r.NoError(err)
		if header.Typeflag != tar.TypeReg {
			continue
		}
		data, err := io.ReadAll(tarReader)
		r.NoError(err)

		return header.Name, data
	}
	r.Fail("no component descriptor file in layer " + digest)

	return "", nil
}

func compatDescriptorTar(t *testing.T, name string, data []byte) []byte {
	t.Helper()
	r := require.New(t)

	var buffer bytes.Buffer
	writer := tar.NewWriter(&buffer)
	r.NoError(writer.WriteHeader(&tar.Header{
		Typeflag: tar.TypeReg,
		Name:     name,
		Mode:     0o644,
		Size:     int64(len(data)),
	}))
	_, err := writer.Write(data)
	r.NoError(err)
	r.NoError(writer.Close())

	return buffer.Bytes()
}
